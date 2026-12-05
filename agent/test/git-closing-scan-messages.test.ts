import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { nullLogger, testGitCacheOptions } from "./helpers.js";
import { GitCache } from "../src/git.js";
import { GitBoundaryAbortError } from "../src/checkpoint-stop.js";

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
  execFileSync("git", ["-C", bare, "fetch", "--refmap=", "origin", `+refs/heads/${branch}:refs/uzi-owed/r1/${branch}`], { env: ENV });
  return { bare, tip: git(bare, "rev-parse", `refs/uzi-owed/r1/${branch}`) };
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
    assert.deepStrictEqual(await gc.closingRewriteRange(bare, tip, [c], budget()), { shape: "tip", base: git(bare, "rev-parse", `${c}^`), commits: [c] });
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

describe("closingRewriteRange tip shape", () => {
  const budget = () => ({ deadlineAt: FAR() });

  it("is unsupported for a root tip and for a merge tip", async () => {
    git(fx.originPath, "checkout", "--orphan", "rooty");
    git(fx.originPath, "rm", "-rf", "-q", ".");
    const root = commit(fx.originPath, "r.txt", "root Closes #7");
    git(fx.originPath, "checkout", "-b", "mrg", "main");
    commit(fx.originPath, "h.txt", "side one");
    git(fx.originPath, "checkout", "-b", "side", "main");
    commit(fx.originPath, "s.txt", "side two");
    git(fx.originPath, "checkout", "mrg");
    git(fx.originPath, ...IDENT, "merge", "--no-ff", "-m", "merge Closes #7", "side");
    git(fx.originPath, "checkout", "main");
    const r = await bareWith("rooty");
    assert.strictEqual(r.tip, root);
    assert.deepStrictEqual(await gc.closingRewriteRange(r.bare, r.tip, [root], budget()), { shape: "unsupported" });
    const m = await bareWith("mrg");
    assert.deepStrictEqual(await gc.closingRewriteRange(m.bare, m.tip, [m.tip], budget()), { shape: "unsupported" });
  });

  it("the tip shape's parent read is budgeted: null past the deadline, an abort is rethrown", async () => {
    const [, , c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    assert.strictEqual(await gc.closingRewriteRange(bare, tip, [c], { deadlineAt: Date.now() - 1 }), null);
    const ctl = new AbortController();
    ctl.abort(new Error("stop tip"));
    await assert.rejects(gc.closingRewriteRange(bare, tip, [c], { deadlineAt: FAR(), signal: ctl.signal }), /stop tip/);
  });
});

/** An error the checkpoint boundary classifies as a failure to preserve (no aborted signal anywhere). */
function boundaryError(kind: "hard" | "unsafe_cleanup" | "soft"): Error {
  return Object.assign(new Error(`boundary ${kind}`), { checkpointBoundary: kind });
}

/** Make every git call whose argv contains `needle` throw `err`; other calls run for real. */
function failGitWhen(gc: GitCache, needle: string, err: Error): { calls: string[][] } {
  const calls: string[][] = [];
  const original = Reflect.get(gc, "execScoped").bind(gc);
  Reflect.set(gc, "execScoped", async (command: string, args: string[], options: unknown) => {
    if (command === "git") calls.push(args);
    if (command === "git" && args.includes(needle)) throw err;
    return original(command, args, options);
  });
  return { calls };
}

describe("checkpoint-boundary errors are rethrown, never folded into a null or a failed proof", () => {
  const budget = () => ({ deadlineAt: FAR() });
  for (const kind of ["hard", "unsafe_cleanup", "soft"] as const) {
    it(`closingScanMessages (${kind}): at the log read and at an exclude read`, async () => {
      const [a] = threeCommits() as [string, string, string];
      const { bare, tip } = await bareWith("work");
      for (const needle of ["log", "cat-file", "rev-parse"]) {
        const gcN = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
        failGitWhen(gcN, needle, boundaryError(kind));
        await assert.rejects(gcN.closingScanMessages(bare, tip, [a], budget()), /boundary/, needle);
      }
    });

    it(`closingRewriteRange (${kind}): at the parents read, the merge-base and the listing`, async () => {
      const [a, , c] = threeCommits() as [string, string, string];
      const { bare, tip } = await bareWith("work");
      for (const needle of ["--parents", "merge-base", "--reverse"]) {
        const gcN = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
        failGitWhen(gcN, needle, boundaryError(kind));
        await assert.rejects(gcN.closingRewriteRange(bare, tip, [a, c], budget()), /boundary/, needle);
      }
    });

    it(`unpublishedRangeProof (${kind}): at the tip resolution and at the listing`, async () => {
      const [a, b, c] = threeCommits() as [string, string, string];
      const { bare, tip } = await bareWith("work");
      const base = git(bare, "rev-parse", "refs/remotes/origin/main");
      for (const needle of ["rev-parse", "rev-list"]) {
        const gcN = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
        failGitWhen(gcN, needle, boundaryError(kind));
        await assert.rejects(gcN.unpublishedRangeProof(bare, { tip, base, expected: [a, b, c], uploadedTips: [b],
          excludeRefs: ["refs/uzi-owed/r1/*"], runId: "r1", deadlineAt: FAR() }), /boundary/, needle);
      }
    });

    it(`packFloorFor (${kind}) rethrows`, async () => {
      threeCommits();
      const { bare, tip } = await bareWith("work");
      failGitWhen(gc, "rev-parse", boundaryError(kind));
      await assert.rejects(gc.packFloorFor(bare, "work", tip, budget()), /boundary/);
    });
  }

  it("a GitBoundaryAbortError (the real hard class) is rethrown by all four readers", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const base = git(bare, "rev-parse", "refs/remotes/origin/main");
    const hard = () => new GitBoundaryAbortError("checkpoint authority revoked");
    const mk = (needle: string) => {
      const g = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
      failGitWhen(g, needle, hard());
      return g;
    };
    await assert.rejects(mk("log").closingScanMessages(bare, tip, [], budget()), GitBoundaryAbortError);
    await assert.rejects(mk("--parents").closingRewriteRange(bare, tip, [a, c], budget()), GitBoundaryAbortError);
    await assert.rejects(mk("rev-list").unpublishedRangeProof(bare, { tip, base, expected: [a, b, c], uploadedTips: [],
      excludeRefs: ["refs/uzi-owed/r1/*"], runId: "r1", deadlineAt: FAR() }), GitBoundaryAbortError);
    await assert.rejects(mk("rev-parse").packFloorFor(bare, "work", tip, budget()), GitBoundaryAbortError);
  });

  it("an ordinary git failure is still null / unverifiable (not a rethrow)", async () => {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const base = git(bare, "rev-parse", "refs/remotes/origin/main");
    failGitWhen(gc, "log", new Error("plain failure"));
    assert.strictEqual(await gc.closingScanMessages(bare, tip, [], budget()), null);
    const g2 = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
    failGitWhen(g2, "rev-list", new Error("plain failure"));
    assert.deepStrictEqual(await g2.unpublishedRangeProof(bare, { tip, base, expected: [a, b, c], uploadedTips: [],
      excludeRefs: ["refs/uzi-owed/r1/*"], runId: "r1", deadlineAt: FAR() }), { ok: false, reason: "unverifiable" });
  });
});

describe("closingScanMessages / packFloorFor bound every git read by the deadline", () => {
  /** Record each git call's argv, env and timeout. */
  function spy(g: GitCache): Array<{ args: string[]; timeout: number; env: Record<string, string | undefined> }> {
    const seen: Array<{ args: string[]; timeout: number; env: Record<string, string | undefined> }> = [];
    const original = Reflect.get(g, "execScoped").bind(g);
    Reflect.set(g, "execScoped", async (command: string, args: string[], options: { timeout: number; env: Record<string, string | undefined> }) => {
      if (command === "git") seen.push({ args, timeout: options.timeout, env: options.env });
      return original(command, args, options);
    });
    return seen;
  }

  it("every git child (default branch, each exclude, log, raw reads) is hardened and capped at the time left", async () => {
    const [a] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    const seen = spy(gc);
    const deadlineAt = Date.now() + 20_000;
    const out = await gc.closingScanMessages(bare, tip, [a, "refs/heads/nope"], { deadlineAt });
    assert.ok(out);
    assert.ok(seen.length >= 5, `expected several git calls, saw ${seen.length}`);
    for (const c of seen) {
      assert.ok(c.args.includes("--no-replace-objects"), c.args.join(" "));
      assert.strictEqual(c.env.GIT_NO_REPLACE_OBJECTS, "1");
      assert.strictEqual(c.env.GIT_ALLOW_PROTOCOL, "none");
      assert.ok(c.timeout >= 1 && c.timeout <= 20_000, `${c.args.join(" ")} timeout ${c.timeout}`);
    }
    assert.ok(seen.some((c) => c.args.includes("symbolic-ref")), "the default-branch lookup is one of the budgeted reads");
  });

  it("packFloorFor: every read is bounded; origin branch, else merge base; null past the deadline", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const main = git(bare, "rev-parse", "refs/remotes/origin/main");
    const seen = spy(gc);
    const deadlineAt = Date.now() + 20_000;
    // Origin carries `work` in the test bare (a clone), so the origin branch wins.
    assert.strictEqual(await gc.packFloorFor(bare, "work", tip, { deadlineAt }), tip);
    // A branch origin does not carry falls back to the merge base with the default.
    assert.strictEqual(await gc.packFloorFor(bare, "unpublished-branch", tip, { deadlineAt }), main);
    for (const c of seen) assert.ok(c.timeout >= 1 && c.timeout <= 20_000 && c.args.includes("--no-replace-objects"), c.args.join(" "));
    assert.strictEqual(await gc.packFloorFor(bare, "work", tip, { deadlineAt: Date.now() - 1 }), null);
    assert.strictEqual(await gc.packFloorFor(bare, "work", "nothex", { deadlineAt }), null);
  });

  it("packFloorFor rethrows an abort", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const ctl = new AbortController();
    ctl.abort(new Error("stop floor"));
    await assert.rejects(gc.packFloorFor(bare, "work", tip, { deadlineAt: FAR(), signal: ctl.signal }), /stop floor/);
  });
});

describe("unpublishedRangeProof", () => {
  // The test bare mirrors origin's `work` branch (as the tracking ref the caller excludes in prod).
  const EXCL = ["refs/uzi-owed/r1/*"];

  async function setup() {
    const [a, b, c] = threeCommits() as [string, string, string];
    const { bare, tip } = await bareWith("work");
    // Only the run-scoped mirror holds the range: the clone's own copies of `work` are not excludable.
    for (const ref of ["refs/remotes/origin/work", "refs/heads/work"]) git(bare, "update-ref", "-d", ref);
    const base = git(bare, "rev-parse", "refs/remotes/origin/main");
    return { a, b, c, bare, tip, base };
  }
  const prove = (bare: string, o: { tip: string; base: string; expected: string[]; uploadedTips?: string[]; bridgeFloor?: string; excludeRefs?: string[]; trackingRef?: string }) =>
    gc.unpublishedRangeProof(bare, { uploadedTips: [], excludeRefs: EXCL, runId: "r1", deadlineAt: FAR(), ...o });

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
    git(s.bare, "update-ref", "refs/uzi-coverage/r1/elsewhere", s.b);
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c] }), { ok: false, reason: "uploaded" });
    // An excluded per-run pattern for that ref makes it invisible again.
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], excludeRefs: [...EXCL, "refs/uzi-coverage/r1/*"] }),
      { ok: true });
  });

  it("fails closed when an uploaded tip or the bridge floor does not resolve", async () => {
    const s = await setup();
    const base = { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c] };
    assert.deepStrictEqual(await prove(s.bare, { ...base, uploadedTips: ["e".repeat(40)] }), { ok: false, reason: "uploaded" });
    assert.deepStrictEqual(await prove(s.bare, { ...base, bridgeFloor: "e".repeat(40) }), { ok: false, reason: "uploaded" });
  });

  it("fails closed on an exclude pattern that is not the tracking ref or this run's per-run shape", async () => {
    const s = await setup();
    git(s.bare, "update-ref", "refs/heads/elsewhere", s.b);
    const base = { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c] };
    for (const bad of ["refs/heads/elsewhere", "refs/heads/*", "refs/*", "refs/uzi-*", "refs/uzi-owed/r1/../heads/*", "refs/uzi-x y", "*",
      "refs/uzi-checkpoints/*", "refs/uzi-owed/other/*", "refs/uzi-held/x", "refs/uzi-owed/r1/x", "refs/uzi-cross-check/r1/*", "refs/uzi-owed/r1/*/*"]) {
      assert.deepStrictEqual(await prove(s.bare, { ...base, excludeRefs: [...EXCL, bad] }), { ok: false, reason: "unverifiable" }, bad);
    }
    // The caller's own tracking ref is allowed by exact match only.
    git(s.bare, "update-ref", "-d", "refs/heads/elsewhere");
    git(s.bare, "update-ref", "refs/heads/work", s.c);
    assert.deepStrictEqual(await prove(s.bare, { ...base, excludeRefs: [...EXCL, "refs/heads/work"] }), { ok: false, reason: "unverifiable" });
    assert.deepStrictEqual(await prove(s.bare, { ...base, excludeRefs: [...EXCL, "refs/heads/work"], trackingRef: "refs/heads/work" }), { ok: true });
  });

  it("accepts the runner's real per-run exclude shapes", async () => {
    const s = await setup();
    const shapes = ["owed", "recovery-episode", "recovery-pin", "coverage", "settle", "archive", "incoming"]
      .map((ns) => `refs/uzi-${ns}/r1/*`).concat("refs/uzi-cross-check/r1");
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], excludeRefs: [...EXCL, ...shapes] }), { ok: true });
  });

  it("names `bridge_retained` when only the bridge floor holds the commits back", async () => {
    const s = await setup();
    assert.deepStrictEqual(await prove(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c], bridgeFloor: s.b }),
      { ok: false, reason: "bridge_retained" });
  });

  it("is unverifiable when the deadline has passed", async () => {
    const s = await setup();
    assert.deepStrictEqual(await gc.unpublishedRangeProof(s.bare, { tip: s.tip, base: s.base, expected: [s.a, s.b, s.c],
      uploadedTips: [], excludeRefs: EXCL, runId: "r1", deadlineAt: Date.now() - 1 }), { ok: false, reason: "unverifiable" });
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

  it("the type-annotated fallback (git without cat-file --filter) yields the same commit index and no tree or blob", async () => {
    const [a, , c] = threeCommits() as [string, string, string];
    const parent = path.join(fx.dataDir, "snap-fb-parent");
    execFileSync("git", ["clone", "-q", "-b", "work", fx.originPath, parent], { env: ENV });
    const child = path.join(fx.dataDir, "snap-fb-child");
    execFileSync("git", ["clone", "-q", "--shared", "--no-checkout", parent, child], { env: ENV });
    git(child, "checkout", "-q", "-b", "mine");
    const mine = commit(child, "m.txt", "child only");
    const filtered = await gc.commitObjectSnapshot(child);
    const fallback = await gc.commitObjectSnapshot(child, { skipFilterForm: true });
    assert.ok(filtered && fallback);
    assert.strictEqual(fallback.size, filtered.size);
    assert.ok(fallback.has(a) && fallback.has(c) && fallback.has(mine));
    assert.ok(!fallback.has(git(child, "rev-parse", "HEAD^{tree}")));
    assert.ok(!fallback.has(git(child, "rev-parse", "HEAD:m.txt")), "a blob is not a commit");
    assert.strictEqual(await gc.commitObjectSnapshot(path.join(fx.dataDir, "no-such-clone"), { skipFilterForm: true }), null);
  });

  it("returns null when git fails", async () => {
    assert.strictEqual(await gc.commitObjectSnapshot(path.join(fx.dataDir, "no-such-clone")), null);
  });
});
