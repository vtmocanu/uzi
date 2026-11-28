import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { describe, test } from "node:test";
import { WorkerClient } from "../src/client.js";
import { EVAL_ARTIFACT_LIMIT, validateEvalClaim } from "../src/eval-trial.js";
import { GitCache, gitEnv } from "../src/git.js";
import type { ClaimResponse } from "../src/protocol.js";
import { deriveCloneKey } from "../src/run-kind.js";
import { makeFixture } from "./fixture-repo.js";
import { noProofReseed, nullLogger } from "./helpers.js";
import { api, fakeGitlab, fx, gitlabClaim, installHarness, runner } from "./runner-harness.js";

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
  const bare = await cache.ensureClone(originPath, pat, undefined, undefined, undefined, undefined, { mirrorCheckpoints: false });
  assert.ok(await cache.ensureCommitPresent(bare, base, originPath, pat));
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
  const artifact = await cache.captureEvalArtifact(clone.path, base);
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /GIT binary patch/);
  assert.doesNotMatch(artifact.patch.toString(), /worker-private/);
  assert.equal(artifact.pack.subarray(0, 4).toString(), "PACK");
  assert.equal(git(clone.path, ["cat-file", "commit", artifact.neutral]),
    `tree ${artifact.tree}\nparent ${base}\nauthor Uzi Eval <eval@uzi.invalid> 0 +0000\ncommitter Uzi Eval <eval@uzi.invalid> 0 +0000\n\nEval artifact`);
  assert.equal(git(originPath, ["rev-parse", "HEAD"]), originHead);
  assert.equal(git(originPath, ["for-each-ref", "--format=%(refname)"]), "refs/heads/main");

  fs.writeFileSync(path.join(clone.path, "binary"), randomBytes(EVAL_ARTIFACT_LIMIT + 65536));
  const oversized = await cache.captureEvalArtifact(clone.path, base);
  assert.ok("patchSize" in oversized);
  assert.ok(oversized.patchSize > EVAL_ARTIFACT_LIMIT);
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
  installHarness({
    fetch: async (url, init) => {
      const call = new Request(url, init);
      requests.push(call);
      if (new URL(call.url).pathname.endsWith("/eval-artifact")) return new Response(null, { status: 204 });
      return fetch(url, init);
    },
  });
  for (const outcome of ["artifact", "question", "pause", "shutdown", "approval_blocked", "expired"] as const) {
    test(`keeps the forge silent on ${outcome}`, async () => {
      requests.length = 0;
      const base = execFileSync("git", ["-C", fx.originPath, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();
      const claim = gitlabClaim(1, {
        kind: "eval_trial",
        issue_iid: null,
        claim_generation: 1,
        auto_approve: outcome !== "approval_blocked",
        plan_approved: true,
        eval_trial: { base_sha: base, wall_deadline_at: new Date(Date.now() + (outcome === "expired" ? -1000 : 45_000)).toISOString() },
        secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
      });
      const forge = fakeGitlab();
      let executed = false;
      const trialRunner = runner({
        async run(ctx) {
          executed = true;
          fs.writeFileSync(path.join(ctx.worktreePath, "eval.txt"), "trial work\n");
          await ctx.checkpoint?.({ reap: false });
          if (outcome === "question") await ctx.askUser?.([{ question: "Proceed?", header: "Proceed" }]);
          if (outcome === "pause") await ctx.parkForPause?.({ completedCount: 0 });
          if (outcome === "shutdown") trialRunner.shutdown();
          return { branch: ctx.branch };
        },
      }, forge.gitlab);
      await trialRunner.execute(claim);
      const preflightStop = outcome === "approval_blocked" || outcome === "expired";
      assert.equal(executed, !preflightStop);
      assert.deepEqual(forge.all, []);
      const paths = requests.map(call => new URL(call.url).pathname);
      assert.ok(paths.every(url => !/\/(forge|publish|held-publication|publication-context|terminal-preservation|memory|decisions-memo|pr-description)(\/|$)/.test(url)));
      const uploads = paths.filter(url => url.endsWith("/eval-artifact"));
      const states = api.states.filter(state => state.runId === claim.run_id).map(state => state.body);
      assert.equal(states.some(state => state.status === "running"), !preflightStop);
      if (outcome === "artifact") {
        assert.equal(uploads.length, 1, JSON.stringify(states.at(-1)));
        assert.ok(states.every(state => state.status === undefined || state.status === "running"));
      } else {
        assert.deepEqual(uploads, []);
        assert.ok(states.every(state => state.status === undefined || state.status === "running" || state.status === "failed"));
        const reason = outcome === "question" ? "needs_human: question" :
          outcome === "shutdown" ? "infra_failure: worker_lost" :
          outcome === "approval_blocked" ? "needs_human: approval_blocked" :
          outcome === "expired" ? "wall_exceeded" : "eval_trial_failed";
        assert.equal(states.at(-1)?.failure_reason, reason);
      }
    });
  }
});
