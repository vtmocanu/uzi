import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { describe, test } from "node:test";
import { WorkerClient } from "../src/client.js";
import { EVAL_ARTIFACT_LIMIT, EvalTrialError, validateEvalClaim } from "../src/eval-trial.js";
import { LeadConfigReporter } from "../src/lead-config-report.js";
import { LimitReachedError } from "../src/limit.js";
import { GitCache, gitBasicCredential, gitEnv } from "../src/git.js";
import type { ClaimResponse } from "../src/protocol.js";
import { deriveCloneKey } from "../src/run-kind.js";
import { makeFixture } from "./fixture-repo.js";
import { noProofReseed, nullLogger } from "./helpers.js";
import { api, fakeGitlab, fx, git, gitlabClaim, installHarness, runner } from "./runner-harness.js";

const runId = "b7659d3e-4f0b-4bd7-b0f3-d881ccf82d3b";

test("eval claim validation fails closed before ordinary delivery can use eval credentials", () => {
  const claim = {
    kind: "eval_trial",
    run_id: runId,
    claim_generation: 1,
    repo: { clone_url: "https://example.invalid/repo" },
    eval_trial: { base_sha: "a".repeat(40), wall_deadline_at: new Date(Date.now() + 60_000).toISOString() },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
    auto_approve: true,
  } as ClaimResponse;
  assert.doesNotThrow(() => validateEvalClaim(claim));
  for (const overrides of [
    { kind: "issue" },
    { secrets: { forge_pat: "delivery-fixture", forge_fetch_pat: "fetch-only-fixture" } },
    { secrets: { forge_pat: "" } },
    { eval_trial: undefined },
    { claim_generation: 2 },
    { checkpoint_tip: "b".repeat(40) },
  ] satisfies Partial<ClaimResponse>[]) {
    assert.throws(() => validateEvalClaim({ ...claim, ...overrides }), /eval.*claim|claim.*eval/);
  }
});

test("eval clone pins the requested commit and captures pending binary work without a forge write", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const git = (dir: string, args: string[], input?: Buffer) =>
    execFileSync("git", ["-C", dir, ...args], { env: gitEnv(), input }).toString().trim();
  const { originPath, dataDir } = fixture;
  const base = git(originPath, ["rev-parse", "HEAD"]);
  git(originPath, ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
    "commit", "--allow-empty", "-m", "Advanced default"]);
  const originHead = git(originPath, ["rev-parse", "HEAD"]);
  const cache = new GitCache(dataDir, nullLogger());
  const pat = "fetch-only-fixture";
  const bare = await cache.ensureEvalBase(originPath, base, pat);
  const { branch, slug } = deriveCloneKey({ kind: "eval_trial", runId })!;
  const clone = await cache.runnerCloneForBranch(bare, branch, slug, noProofReseed, runId, false,
    undefined, undefined, { selfContained: true, checkpointKey: null, evalBase: base });
  assert.equal(git(clone.path, ["rev-parse", "HEAD"]), base);
  assert.ok(!fs.readFileSync(path.join(clone.path, ".git/config"), "utf8").includes(pat));
  assert.ok(!fs.readFileSync(path.join(bare, "config"), "utf8").includes(pat));
  const scratch = path.join(clone.path, ".uzi/scratch");
  fs.mkdirSync(scratch, { recursive: true });
  fs.writeFileSync(path.join(scratch, "worker-private"), "ignore this");
  fs.writeFileSync(path.join(clone.path, "binary"), Buffer.from([0, 255, 200, 0]));
  const artifact = await cache.captureEvalArtifact(clone.path, base, [pat]);
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /GIT binary patch/);
  assert.doesNotMatch(artifact.patch.toString(), /worker-private/);
  assert.equal(artifact.pack.subarray(0, 4).toString(), "PACK");
  assert.equal(git(clone.path, ["cat-file", "commit", artifact.neutral]),
    `tree ${artifact.tree}\nparent ${base}\nauthor Uzi Eval <eval@uzi.invalid> 0 +0000\ncommitter Uzi Eval <eval@uzi.invalid> 0 +0000\n\nEval artifact`);
  assert.equal(git(originPath, ["rev-parse", "HEAD"]), originHead);
  assert.equal(git(originPath, ["for-each-ref", "--format=%(refname)"]), "refs/heads/main");

  fs.writeFileSync(path.join(clone.path, "binary"), randomBytes(EVAL_ARTIFACT_LIMIT + 65536));
  const oversized = await cache.captureEvalArtifact(clone.path, base, [pat]);
  assert.ok("patchSize" in oversized);
  assert.ok(oversized.patchSize > EVAL_ARTIFACT_LIMIT);

  fs.truncateSync(path.join(clone.path, "binary"), 65 * 1024 * 1024);
  const objectsBefore = git(clone.path, ["count-objects"]);
  await assert.rejects(cache.captureEvalArtifact(clone.path, base, [pat]), /staging input budget/);
  assert.equal(git(clone.path, ["count-objects"]), objectsBefore);
  assert.ok(!fs.readdirSync(path.join(clone.path, ".git")).some(name => name.startsWith("uzi-eval-index-")));
});

test("eval artifact captures Git clean bytes and leaves a CRLF checkout unchanged", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString();
  fs.writeFileSync(path.join(repo, ".gitattributes"), "*.txt text eol=crlf\n");
  const file = path.join(repo, "converted.txt");
  fs.writeFileSync(file, "first\n");
  git(["add", ".gitattributes", "converted.txt"]);
  git(["commit", "-qm", "Track CRLF checkout"]);
  fs.unlinkSync(file);
  git(["checkout", "--", "converted.txt"]);
  assert.equal(fs.readFileSync(file, "utf8"), "first\r\n");
  const base = git(["rev-parse", "HEAD"]).trim();
  const cache = new GitCache(fixture.dataDir, nullLogger());

  const unchanged = await cache.captureEvalArtifact(repo, base, []);
  assert.ok("patch" in unchanged);
  assert.equal(unchanged.tree, git(["rev-parse", "HEAD^{tree}"]).trim());
  assert.equal(unchanged.patch.length, 0);
  fs.appendFileSync(file, "second\r\n");
  const changed = await cache.captureEvalArtifact(repo, base, []);
  assert.ok("patch" in changed);
  assert.equal(git(["show", `${changed.tree}:converted.txt`]), "first\nsecond\n");
  assert.equal(git(["diff", "--cached", "--name-only"]), "");

  fs.appendFileSync(path.join(repo, ".gitattributes"), "*.txt filter=fixture\n");
  git(["config", "filter.fixture.smudge", "false"]);
  const unconfigured = await cache.captureEvalArtifact(repo, base, []);
  assert.ok("patch" in unconfigured);
  assert.equal(git(["show", `${unconfigured.tree}:converted.txt`]), "first\nsecond\n");

  for (const [key, value] of [["clean", "false"], ["process", "false"], ["required", "true"]] as const) {
    git(["config", `filter.fixture.${key}`, value]);
    await assert.rejects(cache.captureEvalArtifact(repo, base, []), /unsupported eval clean filter/);
    git(["config", "--unset", `filter.fixture.${key}`]);
  }
});

test("eval artifact honors info attributes and escapes bidi in the conversion path log", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString().trim();
  const name = "converted-\u202e.txt";
  fs.writeFileSync(path.join(repo, ".gitattributes"), "*.txt -text\n");
  fs.writeFileSync(path.join(repo, ".git/info/attributes"), "*.txt text\n");
  fs.writeFileSync(path.join(repo, name), "first\r\n");
  const loggedArgs: string[] = [];
  const logger = nullLogger();
  logger.debug = (_message, fields) => {
    if (Array.isArray(fields?.args)) loggedArgs.push(...fields.args);
  };
  const cache = new GitCache(fixture.dataDir, logger);
  const artifact = await cache.captureEvalArtifact(repo, git(["rev-parse", "HEAD"]), []);
  assert.ok("patch" in artifact);
  assert.equal(execFileSync("git", ["-C", repo, "show", `${artifact.tree}:${name}`], { env: gitEnv() }).toString(), "first\n");
  assert.ok(loggedArgs.includes("--path=converted-\\u202e.txt"));
  assert.ok(loggedArgs.every(arg => !arg.includes("\u202e")));

  const process = cache as unknown as {
    execScoped(command: string, args: string[], ...rest: unknown[]): Promise<unknown>;
  };
  const execute = process.execScoped.bind(process);
  t.mock.method(process, "execScoped", (command: string, args: string[], ...rest: unknown[]) => {
    if (args.includes(`--path=${name}`)) {
      return Promise.reject(Object.assign(new Error(`Git timed out reading ${name}`), { code: null }));
    }
    return execute(command, args, ...rest);
  });
  await assert.rejects(cache.captureEvalArtifact(repo, git(["rev-parse", "HEAD"]), []), error =>
    error instanceof Error && error.message.includes("\\u202e") && !error.message.includes("\u202e"));
});

test("eval artifact charges large unchanged blobs to a shared verification budget", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString().trim();
  const large = path.join(repo, "large");
  fs.closeSync(fs.openSync(large, "w"));
  fs.truncateSync(large, 65 * 1024 * 1024);
  git(["add", "large"]);
  git(["commit", "-qm", "Track large blob"]);
  const base = git(["rev-parse", "HEAD"]);
  const cache = new GitCache(fixture.dataDir, nullLogger());
  fs.writeFileSync(path.join(repo, "small"), "candidate change\n");
  const artifact = await cache.captureEvalArtifact(repo, base, []);
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /candidate change/);
  assert.doesNotMatch(artifact.patch.toString(), /a\/large/);

  const fd = fs.openSync(large, "r+");
  try { fs.writeSync(fd, Buffer.from("x"), 0, 1, 0); }
  finally { fs.closeSync(fd); }
  const objects = git(["count-objects"]);
  await assert.rejects(cache.captureEvalArtifact(repo, base, []), /staging input budget/);
  assert.equal(git(["count-objects"]), objects);

  const restored = fs.openSync(large, "r+");
  try { fs.writeSync(restored, Buffer.alloc(1), 0, 1, 0); }
  finally { fs.closeSync(restored); }
  const second = path.join(repo, "second");
  fs.writeFileSync(second, "");
  fs.truncateSync(second, 64 * 1024 * 1024);
  git(["add", "second"]);
  git(["commit", "-qm", "Track a second large blob"]);
  const nextBase = git(["rev-parse", "HEAD"]);
  await assert.rejects(cache.captureEvalArtifact(repo, nextBase, []), /verification budget/);
  fs.writeFileSync(path.join(repo, ".git/info/attributes"), "second ident\n");
  await assert.rejects(cache.captureEvalArtifact(repo, nextBase, []), /verification budget/);
});

test("eval artifact rejects an oversized parent path set before opening a staging index", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[], input?: string) => execFileSync("git", ["-C", repo, ...args],
    { env: gitEnv(), input }).toString().trim();
  const blob = git(["hash-object", "-w", "--stdin"], "fixture\n");
  const entries = Array.from({ length: 8193 }, (_, i) => `100644 blob ${blob}\tfile-${i}\n`).join("");
  const tree = git(["mktree"], entries);
  const base = git(["commit-tree", tree, "-m", "Oversized parent"]);
  git(["update-ref", "HEAD", base]);
  const commands: string[][] = [];
  const logger = nullLogger();
  logger.debug = (_message, fields) => {
    if (Array.isArray(fields?.args)) commands.push(fields.args);
  };
  const cache = new GitCache(fixture.dataDir, logger);
  await assert.rejects(cache.captureEvalArtifact(repo, base, []), /staging path budget/);
  assert.ok(commands.some(args => args.includes("ls-tree")));
  assert.ok(commands.every(args => !args.includes("read-tree")));
});

test("eval artifact upload retries identical bytes and sends size-only oversize", async () => {
  const calls: Request[] = [];
  const client = new WorkerClient("https://example.invalid/api", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      calls.push(new Request(url, init));
      if (calls.length === 1) throw new TypeError("lost reply");
      return new Response(null, { status: 204 });
    },
  });
  const patch = Buffer.from("patch");
  const pack = Buffer.from([0, 255]);
  const base = "a".repeat(40);
  const head = "b".repeat(40);
  const tree = "c".repeat(40);
  const neutral = "d".repeat(40);
  const signal = new AbortController().signal;
  await client.uploadEvalArtifact(runId, 1, { patch, pack, base, head, tree, neutral }, signal);
  await client.uploadEvalArtifact(runId, 1, { patchSize: EVAL_ARTIFACT_LIMIT + 1, packSize: pack.length }, signal);
  assert.equal(calls.length, 3);
  for (const call of calls.slice(0, 2)) {
    assert.equal(call.method, "POST");
    assert.ok(call.url.endsWith(`/runs/${runId}/eval-artifact`));
    assert.equal(call.headers.get("X-Eval-Claim-Generation"), "1");
    assert.equal(call.headers.get("X-Eval-Base-Sha"), base);
    assert.equal(call.headers.get("X-Eval-Head-Sha"), head);
    assert.equal(call.headers.get("X-Eval-Tree-Sha"), tree);
    assert.equal(call.headers.get("X-Eval-Neutral-Sha"), neutral);
    assert.equal(call.headers.get("X-Eval-Patch-Size"), String(patch.length));
    assert.equal(call.headers.get("X-Eval-Pack-Size"), String(pack.length));
    assert.deepEqual(Buffer.from(await call.arrayBuffer()), Buffer.concat([patch, pack]));
  }
  const [,, overflow] = calls;
  assert.equal(overflow!.headers.get("X-Eval-Outcome"), "diff_too_large");
  assert.equal(overflow!.headers.get("X-Eval-Patch-Size"), String(EVAL_ARTIFACT_LIMIT + 1));
  assert.equal(overflow!.headers.get("X-Eval-Base-Sha"), null);
  assert.equal(overflow!.body, null);
});

describe("eval worker delivery", () => {
  const requests: Request[] = [];
  let refuseMessages = false;
  let onArtifactRequest: (() => void) | undefined;
  let leadConfigResponse: ((call: Request) => Promise<Response>) | undefined;
  installHarness({
    fetch: async (url, init) => {
      const call = new Request(url, init);
      requests.push(call);
      const path = new URL(call.url).pathname;
      if (path.endsWith("/lead-config") && leadConfigResponse) return leadConfigResponse(call);
      if (path.endsWith("/eval-artifact")) {
        onArtifactRequest?.();
        return new Response(null, { status: 204 });
      }
      if (refuseMessages && path.endsWith("/messages")) return new Response(null, { status: 503 });
      return fetch(url, init);
    },
  });
  const trialClaim = (base: string, deadlineMs = 45_000) => gitlabClaim(1, {
    kind: "eval_trial",
    issue_iid: null,
    claim_generation: 1,
    auto_approve: true,
    plan_approved: true,
    eval_trial: { base_sha: base, wall_deadline_at: new Date(Date.now() + deadlineMs).toISOString() },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
  });
  const inspectGit = (dir: string, ...args: string[]) =>
    execFileSync("git", ["-C", dir, ...args], { env: gitEnv(), encoding: "utf8" }).trim();

  const traceGit = async (run: () => Promise<void>): Promise<string[][]> => {
    const trace = path.join(fx.dataDir, "eval-git-trace.jsonl");
    const config = path.join(fx.dataDir, "eval-trace.gitconfig");
    fs.writeFileSync(config, `[trace2]\n\teventTarget = ${JSON.stringify(trace)}\n`);
    const previous = process.env.GIT_CONFIG_GLOBAL;
    process.env.GIT_CONFIG_GLOBAL = config;
    try {
      await run();
    } finally {
      if (previous === undefined) delete process.env.GIT_CONFIG_GLOBAL;
      else process.env.GIT_CONFIG_GLOBAL = previous;
    }
    return fs.readFileSync(trace, "utf8").trim().split("\n")
      .map(line => JSON.parse(line) as { event: string; argv?: string[] })
      .filter(event => event.event === "start").map(event => event.argv!);
  };

  const forgeGitCalls = (argv: string[][]) => argv.filter(args =>
    args.includes("fetch") || args.includes("ls-remote") || args.includes("push") || args.includes("send-pack") ||
    (args.includes("remote") && args.includes("set-head")) ||
    (args.includes("clone") && args.includes(fx.originPath))).map(args => args.slice(1));
  const pinnedFetch = (bare: string, base: string) =>
    ["-C", bare, "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules",
      "--no-write-fetch-head", "--refmap=", "--", fx.originPath, base];

  for (const cacheState of ["cold", "warm miss", "warm hit"] as const) {
    test(`eval caller uses only the pinned base on a ${cacheState}`, async () => {
      if (cacheState !== "cold") await git.ensureClone(fx.originPath);
      if (cacheState === "warm miss") inspectGit(fx.originPath, "commit", "--allow-empty", "-m", "New eval base");
      const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
      inspectGit(fx.originPath, "commit", "--allow-empty", "-m", "New default tip");
      const newer = inspectGit(fx.originPath, "rev-parse", "HEAD");
      inspectGit(fx.originPath, "tag", "unrelated");
      inspectGit(fx.originPath, "update-ref", "refs/uzi-checkpoints/unrelated", newer);

      const bare = git.barePathFor(fx.originPath);
      const refs = ["for-each-ref", "--format=%(refname) %(objectname)"];
      const before = cacheState === "cold" ? "" : inspectGit(bare, ...refs);
      const fetchHead = path.join(bare, "FETCH_HEAD");
      const beforeFetchHead = fs.existsSync(fetchHead) ? fs.readFileSync(fetchHead, "utf8") : undefined;
      if (cacheState === "warm hit") fs.renameSync(fx.originPath, fx.originPath + "-offline");

      // Trace actual Git argv without intercepting the worker's subprocess or transport.
      let checkedOut: string | undefined;
      const argv = await traceGit(() => runner({
        async run(ctx) {
          checkedOut = inspectGit(ctx.worktreePath, "rev-parse", "HEAD");
          assert.equal(inspectGit(ctx.worktreePath, "remote", "get-url", "origin"), bare);
          return { branch: ctx.branch };
        },
      }, fakeGitlab().gitlab).execute(trialClaim(base)));
      assert.equal(checkedOut, base);
      assert.ok(argv.some(args => args.includes("clone") && args.includes(bare)), "trace includes the local runner clone");
      assert.deepEqual(forgeGitCalls(argv), cacheState === "warm hit" ? [] : [pinnedFetch(bare, base)]);
      assert.equal(inspectGit(bare, ...refs), before);
      assert.equal(fs.existsSync(fetchHead) ? fs.readFileSync(fetchHead, "utf8") : undefined, beforeFetchHead);
    });
  }

  test("eval trial refuses a base holding a submodule gitlink before the executor starts", async t => {
    const blob = inspectGit(fx.originPath, "rev-parse", "HEAD:README.md");
    const gitlink = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const tree = execFileSync("git", ["-C", fx.originPath, "mktree"], {
      env: gitEnv(), encoding: "utf8", input: `100644 blob ${blob}\tREADME.md\n160000 commit ${gitlink}\tsub\n`,
    }).trim();
    const base = inspectGit(fx.originPath, "commit-tree", tree, "-p", gitlink, "-m", "Base with a gitlink");
    inspectGit(fx.originPath, "update-ref", "refs/heads/main", base);
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "unsupported_base");
    assert.equal(await git.evalBaseSupported(fx.originPath, gitlink), true);
  });

  test("eval wall deadline expires while waiting for the bare cache lock", async t => {
    const bare = git.barePathFor(fx.originPath);
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    let markHeld!: () => void;
    let release!: () => void;
    const held = new Promise<void>(resolve => { markHeld = resolve; });
    const released = new Promise<void>(resolve => { release = resolve; });
    const holder = git.withBareLock(bare, async () => {
      markHeld();
      await released;
    });
    await held;
    const prepare = t.mock.method(git, "ensureEvalBase");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base, 2_000);
    try {
      await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
      assert.equal(prepare.mock.callCount(), 1);
      assert.equal(execute.mock.callCount(), 0);
      const states = api.states.filter(state => state.runId === claim.run_id);
      assert.equal(states.at(-1)?.body.failure_reason, "wall_exceeded");
    } finally {
      release();
      await holder;
    }
    await git.withBareLock(bare, async () => {
      assert.equal(fs.existsSync(bare), false, "the expired waiter must not initialize the cache");
    });
  });

  for (const [alias, resolved, evidence] of [
    ["sonnet", "claude-sonnet-fixture", "claude_init"],
    ["gpt-6-sol", "gpt-6-sol-fixture", "codex_thread_response"],
  ] as const) {
    test(`eval artifact waits for the delayed ${evidence} observation`, async t => {
      requests.length = 0;
      const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
      const claim = trialClaim(base);
      claim.config = { ...claim.config, default_effort_source: "run_override", default_model: alias };
      let release!: () => void;
      const delayed = new Promise<void>(resolve => { release = resolve; });
      let atFence!: () => void;
      const fence = new Promise<void>(resolve => { atFence = resolve; });
      const observations: Array<Record<string, unknown>> = [];
      const artifactAfterAcknowledgement: boolean[] = [];
      let acknowledged = false;
      onArtifactRequest = () => { artifactAfterAcknowledgement.push(acknowledged); };
      leadConfigResponse = async call => {
        const row = await call.json() as Record<string, unknown>;
        if (row.observed_model !== null) {
          observations.push(row);
          await delayed;
          acknowledged = true;
        }
        return new Response(null, { status: 204 });
      };
      t.after(() => { leadConfigResponse = undefined; onArtifactRequest = undefined; });
      const awaitPending = LeadConfigReporter.prototype.awaitPending;
      t.mock.method(LeadConfigReporter.prototype, "awaitPending", async function (this: LeadConfigReporter, signal: AbortSignal) {
        atFence();
        await awaitPending.call(this, signal);
      });
      const run = runner({
        async run(ctx) {
          assert.ok(ctx.leadConfig);
          const request = {
            model: alias, modelSource: "run_override", effortMode: "runtime_default", effortSource: "builtin",
          } as const;
          const stale = await ctx.leadConfig.enterPhase("implement", request);
          await ctx.leadConfig.enterPhase("plan", request);
          const entry = await ctx.leadConfig.enterPhase("implement", request);
          ctx.leadConfig.observe(stale, {
            model: "stale", modelEvidence: evidence, effort: null, effortEvidence: null,
          });
          ctx.leadConfig.observe(entry, {
            model: resolved, modelEvidence: evidence, effort: null, effortEvidence: null,
          });
          fs.writeFileSync(path.join(ctx.worktreePath, "observed.txt"), "trial work\n");
          return { branch: ctx.branch };
        },
      }, fakeGitlab().gitlab).execute(claim);
      try {
        await Promise.race([fence, run.then(() => assert.fail("trial finished before the observation fence"))]);
        await new Promise<void>(resolve => setImmediate(resolve));
        assert.equal(requests.some(call => new URL(call.url).pathname.endsWith("/eval-artifact")), false);
      } finally {
        release();
        await run;
      }
      assert.deepEqual(artifactAfterAcknowledgement, [true]);
      assert.equal(observations.length, 1);
      assert.equal(observations[0]?.claim_generation, 1);
      assert.equal(observations[0]?.requested_model, alias);
      assert.equal(observations[0]?.observed_model, resolved);
      assert.equal(observations[0]?.observed_model_evidence, evidence);
      assert.equal(requests.filter(call => new URL(call.url).pathname.endsWith("/eval-artifact")).length, 1);
    });
  }

  for (const outcome of ["direct publish", "artifact", "credential", "credential_path", "scan_error", "limit_wait", "limit_wall", "unacknowledged", "question", "pause", "shutdown", "approval_blocked", "expired"] as const) {
    test(`keeps the forge silent on ${outcome}`, async t => {
      requests.length = 0;
      refuseMessages = outcome === "unacknowledged";
      t.after(() => { refuseMessages = false; });
      const base = execFileSync("git", ["-C", fx.originPath, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();
      const claim = gitlabClaim(1, {
        kind: "eval_trial",
        issue_iid: null,
        claim_generation: 1,
        auto_approve: outcome !== "approval_blocked",
        plan_approved: true,
        eval_trial: { base_sha: base, wall_deadline_at: new Date(Date.now() + (outcome === "expired" ? -1000 : outcome === "limit_wall" ? 3000 : 45_000)).toISOString() },
        secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
      });
      if (outcome === "scan_error") t.mock.method(git, "scanObjectsForRunEnv", async () => ({ trusted: false, reason: "fixture" }));
      const forge = fakeGitlab();
      let executed = false;
      let waited = false;
      const trialRunner = runner({
        async run(ctx) {
          executed = true;
          if (outcome === "artifact") {
            const pat = claim.secrets.forge_fetch_pat!;
            const basic = gitBasicCredential(pat, claim.secrets.forge_username);
            const entries = fs.readdirSync(ctx.worktreePath, { recursive: true, withFileTypes: true });
            assert.ok(entries.some(entry => entry.name === "README.md"));
            assert.ok(entries.some(entry => entry.name === "config" && entry.parentPath === path.join(ctx.worktreePath, ".git")));
            for (const entry of entries) {
              assert.ok(!entry.name.includes(pat) && !entry.name.includes(basic));
              if (entry.isFile()) {
                const bytes = fs.readFileSync(path.join(entry.parentPath, entry.name));
                assert.ok(!bytes.includes(pat) && !bytes.includes(basic), "credential in workspace file");
              }
            }
          }
          fs.writeFileSync(path.join(ctx.worktreePath, "eval.txt"), "trial work\n");
          assert.ok(!JSON.stringify(ctx).includes(claim.secrets.forge_fetch_pat!));
          assert.equal(ctx.claimGeneration, 1);
          if (outcome === "credential" || outcome === "credential_path") {
            const secret = claim.secrets.forge_fetch_pat!;
            const name = outcome === "credential_path" ? secret : "candidate.bin";
            const data = outcome === "credential" ? Buffer.concat([Buffer.from([0, 255]), Buffer.from(secret)]) : "fixture";
            fs.writeFileSync(path.join(ctx.worktreePath, name), data);
          }
          if (outcome === "limit_wait" || outcome === "limit_wall") {
            assert.ok(ctx.waitForEvalLimit);
            const reset = Date.now() + (outcome === "limit_wall" ? 60_000 : 250);
            await ctx.waitForEvalLimit(new LimitReachedError({ resetsAtMs: reset, rateLimitType: "five_hour" }));
            waited = true;
            assert.equal(fs.readFileSync(path.join(ctx.worktreePath, "eval.txt"), "utf8"), "trial work\n");
          }
          await ctx.checkpoint?.({ reap: false });
          if (outcome === "question") await ctx.askUser?.([{ question: "Proceed?", header: "Proceed" }]);
          if (outcome === "pause") await ctx.parkForPause?.({ completedCount: 0 });
          if (outcome === "shutdown") trialRunner.shutdown();
          return { branch: ctx.branch };
        },
      }, forge.gitlab);
      let directPublish: Promise<void> | undefined;
      let directRequestCount = 0;
      if (outcome === "direct publish") {
        const phases = trialRunner as unknown as {
          phasePreflightHandoff(claim: ClaimResponse, flight: unknown, ...args: unknown[]): Promise<unknown>;
          phasePublish(claim: ClaimResponse, flight: unknown): Promise<void>;
        };
        const handoff = phases.phasePreflightHandoff.bind(phases);
        t.mock.method(phases, "phasePreflightHandoff", async (c: ClaimResponse, flight: unknown, ...args: unknown[]) => {
          const result = await handoff(c, flight, ...args);
          assert.equal(c.secrets.forge_pat, "");
          const before = requests.length;
          // Eval execute normally goes straight from handoff to artifact capture.
          directPublish = phases.phasePublish(c, flight).finally(() => {
            directRequestCount = requests.length - before;
          });
          await directPublish;
          return result;
        });
      }
      if (outcome === "direct publish" || outcome === "pause" || outcome === "shutdown") {
        const argv = await traceGit(() => trialRunner.execute(claim));
        assert.deepEqual(forgeGitCalls(argv), [pinnedFetch(git.barePathFor(fx.originPath), base)]);
      } else {
        await trialRunner.execute(claim);
      }
      if (outcome === "direct publish") {
        assert.ok(directPublish, "the prepared trial reached phasePublish");
        await assert.rejects(directPublish, (error: unknown) =>
          error instanceof EvalTrialError && error.message === "eval_trial_failed");
        assert.equal(directRequestCount, 0);
      }
      const preflightStop = outcome === "approval_blocked" || outcome === "expired";
      assert.equal(executed, !preflightStop);
      assert.equal(waited, outcome === "limit_wait");
      if (outcome === "limit_wait" || outcome === "limit_wall") {
        assert.equal(api.messages(claim.run_id).filter(message => message.kind === "limit_wait").length, 1);
      }
      assert.deepEqual(forge.all, []);
      const paths = requests.map(call => new URL(call.url).pathname);
      assert.ok(paths.every(url => !/\/(forge|publish|held-publication|publication-context|terminal-preservation|memory|decisions-memo|pr-description)(\/|$)/.test(url)));
      const uploads = paths.filter(url => url.endsWith("/eval-artifact"));
      const states = api.states.filter(state => state.runId === claim.run_id).map(state => state.body);
      assert.equal(states.some(state => state.status === "running"), !preflightStop);
      if (outcome === "artifact" || outcome === "limit_wait") {
        assert.equal(uploads.length, 1, JSON.stringify(states.at(-1)));
        assert.ok(states.every(state => state.status === undefined || state.status === "running"));
      } else {
        assert.deepEqual(uploads, []);
        assert.ok(states.every(state => state.status === undefined || state.status === "running" || state.status === "failed"));
        const reason = outcome === "unacknowledged" ? "eval_usage_unacknowledged" :
          outcome === "question" ? "needs_human: question" :
          outcome === "shutdown" ? "infra_failure: worker_lost" :
          outcome === "approval_blocked" ? "needs_human: approval_blocked" :
          outcome === "expired" || outcome === "limit_wall" ? "wall_exceeded" :
          outcome === "credential" || outcome === "credential_path" || outcome === "scan_error" ? "artifact_capture" : "eval_trial_failed";
        assert.equal(states.at(-1)?.failure_reason, reason);
      }
    });
  }
});
