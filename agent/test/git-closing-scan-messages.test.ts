import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFile, execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { hermeticGitEnv, nullLogger, testGitCacheOptions } from "./helpers.js";
import { GitCache } from "../src/git.js";
import { GitBoundaryAbortError } from "../src/checkpoint-stop.js";
import { TickSubprocessSurvivedError } from "../src/tick-spawner.js";

// issue #5042 — the closing-directive reader and the pack floor, over REAL repos.

/** Drop every inline git config variable (GIT_CONFIG_COUNT, GIT_CONFIG_KEY_n, GIT_CONFIG_VALUE_n, GIT_CONFIG_PARAMETERS). */
function withoutInlineGitConfig(env: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  const out = { ...env };
  for (const key of Object.keys(out)) {
    if (key === "GIT_CONFIG_COUNT" || key === "GIT_CONFIG_PARAMETERS" || /^GIT_CONFIG_(KEY|VALUE)_\d+$/.test(key)) delete out[key];
  }
  return out;
}

const ENV = withoutInlineGitConfig({ ...hermeticGitEnv(), GIT_TERMINAL_PROMPT: "0" });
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

  /** Let the Nth raw commit read (cat-file) succeed for real, then run `after` before returning its output. */
  function afterLastRawRead(g: GitCache, total: number, after: () => Promise<void> | void): { reads: () => number } {
    let n = 0;
    const original = Reflect.get(g, "execScoped").bind(g);
    Reflect.set(g, "execScoped", async (command: string, args: string[], options: unknown) => {
      const out = await original(command, args, options);
      if (command === "git" && args.includes("cat-file") && ++n === total) await after();
      return out;
    });
    return { reads: () => n };
  }

  it("a deadline that passes during the LAST raw read returns null", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const deadlineAt = Date.now() + 3_000;
    const spy = afterLastRawRead(gc, 3, () => new Promise<void>((r) => setTimeout(r, Math.max(0, deadlineAt - Date.now()) + 20)));
    assert.strictEqual(await gc.closingScanMessages(bare, tip, [], { deadlineAt }), null);
    assert.strictEqual(spy.reads(), 3, "the final read ran and succeeded");
  });

  it("an abort during the LAST raw read rethrows", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const ctl = new AbortController();
    const spy = afterLastRawRead(gc, 3, () => ctl.abort(new Error("during last read")));
    await assert.rejects(gc.closingScanMessages(bare, tip, [], { deadlineAt: FAR(), signal: ctl.signal }), /during last read/);
    assert.strictEqual(spy.reads(), 3);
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

    it(`packFloorFor (${kind}) rethrows`, async () => {
      threeCommits();
      const { bare, tip } = await bareWith("work");
      failGitWhen(gc, "rev-parse", boundaryError(kind));
      await assert.rejects(gc.packFloorFor(bare, "work", tip, budget()), /boundary/);
    });
  }

  it("a GitBoundaryAbortError (the real hard class) is rethrown by both readers", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const hard = () => new GitBoundaryAbortError("checkpoint authority revoked");
    const mk = (needle: string) => {
      const g = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
      failGitWhen(g, needle, hard());
      return g;
    };
    await assert.rejects(mk("log").closingScanMessages(bare, tip, [], budget()), GitBoundaryAbortError);
    await assert.rejects(mk("rev-parse").packFloorFor(bare, "work", tip, budget()), GitBoundaryAbortError);
  });

  it("the spawner's real TickSubprocessSurvivedError (survived cleanup) is rethrown by both readers, not folded into null", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    const err = () => new TickSubprocessSurvivedError();
    assert.match(err().message, /tick subprocess process group survived cleanup/);
    for (const needle of ["log", "cat-file", "rev-parse"]) {
      const g = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
      failGitWhen(g, needle, err());
      await assert.rejects(g.closingScanMessages(bare, tip, [], budget()), TickSubprocessSurvivedError, needle);
    }
    const f = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
    failGitWhen(f, "rev-parse", err());
    await assert.rejects(f.packFloorFor(bare, "work", tip, budget()), TickSubprocessSurvivedError);
  });

  it("an ordinary git failure is still null (not a rethrow)", async () => {
    threeCommits();
    const { bare, tip } = await bareWith("work");
    failGitWhen(gc, "log", new Error("plain failure"));
    assert.strictEqual(await gc.closingScanMessages(bare, tip, [], budget()), null);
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

describe("ambient git location variables", () => {
  // The child runs this very file with GIT_DIR and GIT_INDEX_FILE aimed at a decoy repo. Every git call of the
  // tests and of the code under test must ignore them: the decoy's HEAD, index bytes and refs stay as they were.
  it("a fresh run of this file under a decoy GIT_DIR and GIT_INDEX_FILE exits 0 and leaves the decoy untouched", {
    skip: process.env.UZI_DECOY_CHILD === "1" ? "the child run skips the spawning test" : false,
    timeout: 300_000,
  }, async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "decoy-"));
    try {
      const decoy = path.join(root, "decoy");
      fs.mkdirSync(decoy);
      git(decoy, "init", "-q", "-b", "main");
      commit(decoy, "d.txt", "decoy one");
      git(decoy, "branch", "keep");
      const gitDir = path.join(decoy, ".git");
      const indexFile = path.join(gitDir, "index");
      const snapshot = () => ({
        head: fs.readFileSync(path.join(gitDir, "HEAD"), "utf8"),
        index: fs.readFileSync(indexFile).toString("hex"),
        refs: git(decoy, "for-each-ref", "--format=%(refname) %(objectname)"),
      });
      // An inline `core.worktree` aimed at a decoy worktree: any git call that honours it would write there.
      const decoyTree = path.join(root, "decoy-tree");
      fs.mkdirSync(decoyTree);
      fs.writeFileSync(path.join(decoyTree, "keep.txt"), "keep\n");
      const treeSnapshot = () => fs.readdirSync(decoyTree).sort().map((f) => `${f}:${fs.readFileSync(path.join(decoyTree, f), "utf8")}`);
      // Inline config can also reach git through a hooks path: a post-commit hook there writes into the decoy tree.
      const hooksDir = path.join(root, "decoy-hooks");
      fs.mkdirSync(hooksDir);
      fs.writeFileSync(path.join(hooksDir, "post-commit"), `#!/bin/sh\necho ran > "${decoyTree}/hook-ran"\n`, { mode: 0o755 });
      const treeBefore = treeSnapshot();
      const before = snapshot();
      const childTmp = path.join(root, "tmp");
      fs.mkdirSync(childTmp);
      const testFile = fileURLToPath(new URL("./git-closing-scan-messages.test.ts", import.meta.url));
      // A child `node --test` that inherits the parent runner's context runs inline and reports nothing of its own.
      const childEnv: NodeJS.ProcessEnv = { ...hermeticGitEnv(), GIT_DIR: gitDir, GIT_INDEX_FILE: indexFile, UZI_DECOY_CHILD: "1", TMPDIR: childTmp,
        GIT_CONFIG_COUNT: "2", GIT_CONFIG_KEY_0: "core.worktree", GIT_CONFIG_VALUE_0: decoyTree,
        GIT_CONFIG_KEY_1: "core.hooksPath", GIT_CONFIG_VALUE_1: hooksDir };
      delete childEnv.NODE_TEST_CONTEXT;
      const { code, output } = await new Promise<{ code: number | null; output: string }>((resolve) => {
        execFile("node", ["--import", "tsx", "--test", "--test-timeout=120000", testFile], {
          cwd: path.dirname(path.dirname(testFile)),
          env: childEnv,
          maxBuffer: 64 * 1024 * 1024,
        }, (err, stdout, stderr) => {
          const exit = err === null ? 0 : (err as { code?: number | string }).code;
          resolve({ code: typeof exit === "number" ? exit : null, output: `${stdout}\n${stderr}`.slice(-4000) });
        });
      });
      assert.match(output, /(?:ℹ|#) pass [1-9]\d*/, "the child ran the file's tests");
      assert.match(output, /(?:ℹ|#) fail 0/, output);
      assert.strictEqual(code, 0, output);
      assert.deepStrictEqual(snapshot(), before);
      assert.deepStrictEqual(treeSnapshot(), treeBefore, "no file was written into the decoy worktree");
    } finally {
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
});
