import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { nullLogger, testGitCacheOptions } from "./helpers.js";
import { GitCache } from "../src/git.js";

// issue #5042 — the closing-directive reader, the unpublished-range proof, the rewrite-range
// helper and the commit object snapshot, over REAL repos.

const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" };
const IDENT = ["-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"];
const FAR = () => Date.now() + 60_000;

function git(cwd: string, ...args: string[]): string {
  return execFileSync("git", ["-C", cwd, ...args], { env: ENV, encoding: "utf8" }).trim();
}

function commit(repo: string, file: string, message: string): string {
  fs.writeFileSync(path.join(repo, file), `${message}\n${Math.random()}\n`);
  git(repo, "add", ".");
  git(repo, ...IDENT, "commit", "-m", message);
  return git(repo, "rev-parse", "HEAD");
}

let fx: Fixture;
let gc: GitCache;

beforeEach(() => {
  fx = makeFixture();
  gc = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
});
afterEach(() => fx.cleanup());

async function bareWith(branch: string): Promise<{ bare: string; tip: string }> {
  const bare = await gc.ensureClone(fx.originPath);
  execFileSync("git", ["-C", bare, "fetch", "--refmap=", "origin", `+refs/heads/${branch}:refs/uzi-test/${branch}`], { env: ENV });
  return { bare, tip: git(bare, "rev-parse", `refs/uzi-test/${branch}`) };
}

/** A branch `work` with three commits; returns them oldest first. */
function threeCommits(): string[] {
  git(fx.originPath, "checkout", "-b", "work");
  const a = commit(fx.originPath, "a.txt", "one\n\nCloses #7");
  const b = commit(fx.originPath, "b.txt", "two");
  const c = commit(fx.originPath, "c.txt", "three\n\nFixes #7");
  git(fx.originPath, "checkout", "main");
  return [a, b, c];
}

function craft(branch: string, header: string, msg: string): string {
  const parent = git(fx.originPath, "rev-parse", "main");
  const tree = git(fx.originPath, "rev-parse", "main^{tree}");
  const body = Buffer.from(`tree ${tree}\nparent ${parent}\nauthor t <t@t> 0 +0000\ncommitter t <t@t> 0 +0000\n${header}\n${msg}\n`);
  const sha = execFileSync("git", ["-C", fx.originPath, "hash-object", "-t", "commit", "-w", "--literally", "--stdin"],
    { env: ENV, input: body, encoding: "utf8" }).trim();
  git(fx.originPath, "update-ref", `refs/heads/${branch}`, sha);
  return sha;
}

describe("closingScanMessages", () => {
  it("reads only the range above the default and the resolvable excludes", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    assert.strictEqual(tip, c);
    const all = await gc.closingScanMessages(bare, tip, [], { deadlineAt: FAR() });
    assert.deepStrictEqual(all?.map((m) => m.sha), [c, b, a]);
    assert.ok(all![2]!.message.includes("Closes #7"));
    const rest = await gc.closingScanMessages(bare, tip, [a], { deadlineAt: FAR() });
    assert.deepStrictEqual(rest?.map((m) => m.sha), [c, b]);
  });

  it("drops excludes that are not 40-hex or do not resolve, widening the range", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const out = await gc.closingScanMessages(bare, tip, ["refs/heads/nope", "zz", "f".repeat(40), "", `${b}^`], { deadlineAt: FAR() });
    assert.deepStrictEqual(out?.map((m) => m.sha), [c, b, a]);
  });

  it("handles a divergent tip: an exclude not in the tip's history removes nothing", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    git(fx.originPath, "checkout", "-b", "other", "main");
    const o = commit(fx.originPath, "o.txt", "other work");
    git(fx.originPath, "checkout", "main");
    const { bare, tip } = await bareWith("work");
    execFileSync("git", ["-C", bare, "fetch", "--refmap=", "origin", "+refs/heads/other:refs/uzi-test/other"], { env: ENV });
    const out = await gc.closingScanMessages(bare, tip, [o], { deadlineAt: FAR() });
    assert.deepStrictEqual(out?.map((m) => m.sha), [c, b, a]);
  });

  it("returns [] for an empty range and null for an invalid tip", async () => {
    const bare = await gc.ensureClone(fx.originPath);
    const tip = git(bare, "rev-parse", "refs/remotes/origin/main");
    assert.deepStrictEqual(await gc.closingScanMessages(bare, tip, [], { deadlineAt: FAR() }), []);
    assert.strictEqual(await gc.closingScanMessages(bare, "refs/heads/main", [], { deadlineAt: FAR() }), null);
  });

  it("returns null for a non-UTF-8 encoding header and for a NUL in the object", async () => {
    craft("enc", "encoding UTF-16\n", "Fixes #12");
    const enc = await bareWith("enc");
    assert.strictEqual(await gc.closingScanMessages(enc.bare, enc.tip, [], { deadlineAt: FAR() }), null);
    const nul = craft("nul", "", "head\u0000Fixes #7");
    const n = await bareWith("nul");
    assert.strictEqual(n.tip, nul);
    assert.strictEqual(await gc.closingScanMessages(n.bare, n.tip, [], { deadlineAt: FAR() }), null);
  });

  it("returns null when the deadline has already passed", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    assert.strictEqual(await gc.closingScanMessages(bare, tip, [], { deadlineAt: Date.now() - 1 }), null);
  });

  it("rethrows an abort instead of returning null", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const ctl = new AbortController();
    ctl.abort(new Error("stop now"));
    await assert.rejects(gc.closingScanMessages(bare, tip, [], { deadlineAt: FAR(), signal: ctl.signal }), /stop now/);
  });

  it("aborting between raw commit reads rethrows", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const ctl = new AbortController();
    const original = Reflect.get(gc, "execScoped").bind(gc);
    Reflect.set(gc, "execScoped", async (command: string, args: string[], options: unknown) => {
      if (command === "git" && args.includes("cat-file")) ctl.abort(new Error("mid scan"));
      return original(command, args, options);
    });
    await assert.rejects(gc.closingScanMessages(bare, tip, [], { deadlineAt: FAR(), signal: ctl.signal }), /mid scan/);
  });

  it("keeps publishedCommitMessages on its exact range arguments", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const seen: string[][] = [];
    const original = Reflect.get(gc, "execScoped").bind(gc);
    Reflect.set(gc, "execScoped", async (command: string, args: string[], options: unknown) => {
      if (command === "git" && args.includes("log")) seen.push(args);
      return original(command, args, options);
    });
    assert.ok(await gc.publishedCommitMessages(bare, tip));
    assert.strictEqual(seen.length, 1);
    assert.ok(seen[0]!.includes(`refs/remotes/origin/main..${tip}`));
  });
});

describe("closingRewriteRange", () => {
  const budget = () => ({ deadlineAt: FAR() });

  it("is tip-only when the only hit is the tip", async () => {
    const [, , c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    assert.deepStrictEqual(await gc.closingRewriteRange(bare, tip, [c], budget()), { shape: "tip", commits: [c] });
  });

  it("is linear from the octopus merge base of the hits' first parents, oldest first", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const main = git(bare, "rev-parse", "refs/remotes/origin/main");
    const out = await gc.closingRewriteRange(bare, tip, [a, c], budget());
    assert.deepStrictEqual(out, { shape: "linear", base: main, commits: [a, b, c] });
  });

  it("rejects a root commit hit, a merge in the range and a hit outside the range", async () => {
    git(fx.originPath, "checkout", "--orphan", "rooty");
    git(fx.originPath, "rm", "-rf", "-q", ".");
    const root = commit(fx.originPath, "r.txt", "root Closes #7");
    commit(fx.originPath, "r2.txt", "second");
    git(fx.originPath, "checkout", "main");
    const r = await bareWith("rooty");
    assert.deepStrictEqual(await gc.closingRewriteRange(r.bare, r.tip, [root], budget()), { shape: "unsupported" });

    git(fx.originPath, "checkout", "-b", "m1", "main");
    const h = commit(fx.originPath, "h.txt", "hit Closes #7");
    git(fx.originPath, "checkout", "-b", "side", "main");
    commit(fx.originPath, "s.txt", "side");
    git(fx.originPath, "checkout", "m1");
    git(fx.originPath, ...IDENT, "merge", "--no-ff", "-m", "merge side", "side");
    git(fx.originPath, "checkout", "main");
    const m = await bareWith("m1");
    execFileSync("git", ["-C", m.bare, "fetch", "--refmap=", "origin", "+refs/heads/side:refs/uzi-test/side"], { env: ENV });
    assert.deepStrictEqual(await gc.closingRewriteRange(m.bare, m.tip, [h, m.tip], budget()), { shape: "unsupported" });

    const main = git(m.bare, "rev-parse", "refs/remotes/origin/main");
    assert.deepStrictEqual(await gc.closingRewriteRange(m.bare, m.tip, [h, main], budget()), { shape: "unsupported" });
  });
});

describe("unpublishedRangeProof", () => {
  // The test bare mirrors origin's `work` branch (as the tracking ref the caller excludes in prod).
  const EXCL = ["refs/uzi-test/*", "refs/remotes/origin/work", "refs/heads/work"];

  async function setup() {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const base = git(bare, "rev-parse", "refs/remotes/origin/main");
    return { a, b, c, bare, tip, base };
  }
  const prove = (bare: string, o: { tip: string; base: string; expected: string[]; uploadedTips?: string[]; bridgeFloor?: string; excludeRefs?: string[] }) =>
    gc.unpublishedRangeProof(bare, { uploadedTips: [], excludeRefs: EXCL, deadlineAt: FAR(), ...o });

  it("passes when nothing outside the excluded refs holds the range", async () => {
    const s = await setup();
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c] }), { ok: true });
  });

  it("fails with `uploaded` when an uploaded tip covers part of the range", async () => {
    const s = await setup();
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], uploadedTips: [s.b] }),
      { ok: false, reason: "uploaded" });
  });

  it("fails when another ref (not excluded) contains the commit", async () => {
    const s = await setup();
    git(s.bare, "update-ref", "refs/heads/elsewhere", s.b);
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c] }), { ok: false, reason: "uploaded" });
    // An excluded pattern for that ref makes it invisible again.
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], excludeRefs: [...EXCL, "refs/heads/elsewhere"] }),
      { ok: true });
  });

  it("fails closed when an uploaded tip or the bridge floor does not resolve", async () => {
    const s = await setup();
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], uploadedTips: ["e".repeat(40)] }),
      { ok: false, reason: "uploaded" });
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], bridgeFloor: "e".repeat(40) }),
      { ok: false, reason: "uploaded" });
  });

  it("names `bridge_retained` when only the bridge floor holds the commits back", async () => {
    const s = await setup();
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], bridgeFloor: s.b }),
      { ok: false, reason: "bridge_retained" });
  });

  it("is unverifiable when the deadline has passed", async () => {
    const s = await setup();
    assert.deepStrictEqual(await gc.unpublishedRangeProof(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c],
      uploadedTips: [], excludeRefs: EXCL, deadlineAt: Date.now() - 1 }), { ok: false, reason: "unverifiable" });
  });
});

describe("commitObjectSnapshot", () => {
  it("indexes the clone's commits, including alternates", async () => {
    const [a, , c] = threeCommits() as [string, string, string];
    const parent = path.join(fx.dataDir, "snap-parent");
    execFileSync("git", ["clone", "-q", "-b", "work", fx.originPath, parent], { env: ENV });
    const child = path.join(fx.dataDir, "snap-child");
    execFileSync("git", ["clone", "-q", "--shared", "--no-checkout", parent, child], { env: ENV });
    const own = git(child, "rev-parse", "HEAD");
    // A commit that exists only in the child's own object database.
    git(child, "checkout", "-q", "-b", "mine");
    const mine = commit(child, "m.txt", "child only");
    const idx = await gc.commitObjectSnapshot(child);
    assert.ok(idx);
    assert.ok(idx.has(a) && idx.has(c) && idx.has(own) && idx.has(mine), "own and alternate commits are present");
    assert.ok(!idx.has("a".repeat(40)));
    assert.ok(!idx.has("not-hex"));
    assert.ok(idx.size >= 4);
    // A tree object is not a commit.
    assert.ok(!idx.has(git(child, "rev-parse", "HEAD^{tree}")));
  });

  it("returns null when git fails", async () => {
    assert.strictEqual(await gc.commitObjectSnapshot(path.join(fx.dataDir, "no-such-clone")), null);
  });
});
