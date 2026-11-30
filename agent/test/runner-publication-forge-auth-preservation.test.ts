import { execFileSync } from "node:child_process";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, it } from "node:test";
import assert from "node:assert/strict";
import { StubExecutor, type Executor, type ExecutorResult, type RunContext } from "../src/executor.js";
import { Outbox } from "../src/outbox.js";
import { RunRunner } from "../src/runner.js";
import { RunResidueBlockedError } from "../src/residue-quarantine.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness } from "./runner-harness.js";
import { makeClaim, nullLogger } from "./helpers.js";
import { backendServer } from "./git-http-backend-server.js";

// Issue #4838 preservation: with an enrolled run, an outbox and the forge-auth hold advertised, every failure that
// is NOT a positively classified forge authentication challenge keeps today's outcome. These expectations hold on a
// tree without the hold as well, so they pin behaviour rather than the new code.

installHarness();

const REPO_ID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const GEN = 4;
const FEATURES = ["publication_resume_v1", "recovery_park_cause", "claim_generation_fence", "publication_hold_forge_auth_v1"];

const roots: string[] = [];
afterEach(async () => {
  for (const r of roots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkOutbox(): Promise<Outbox> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-forge-auth-pres-"));
  roots.push(dir);
  const outbox = new Outbox({
    root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
  });
  await outbox.init();
  return outbox;
}

function enrolledRunner(outbox: Outbox, executor: Executor = new StubExecutor(nullLogger()), extra: Record<string, unknown> = {}): RunRunner {
  client.protocolFeatures = FEATURES;
  api.publicationIntentWire = (req) => ({ status: 200, body: {
    enrollment_seq: (req.body.enrollment_seq as number | undefined) ?? 1,
    candidate_seq: (req.body.candidate_seq as number | undefined) ?? 1, state: "active",
  } });
  const r = new RunRunner(client, git, () => ({ executor }), nullLogger(), 20, undefined, {
    pollMs: 5, planApprovalTimeoutMs: 0, prDescriptionHeadLagMs: 0, recoveryRetryMs: 5,
    checkpointTestHooks: { retryBackoffMs: [0, 0] }, gitlab: fakeGitlab().gitlab, outbox, ...extra,
  });
  const seams = r as unknown as { forgeRetrySleep: (ms: number) => Promise<void>; publicationRetry: unknown };
  seams.forgeRetrySleep = async () => {};
  seams.publicationRetry = { retryDelaysMs: [0, 0, 0], sleep: async () => {} };
  return r;
}

const claimFor = (iid: number) => gitlabClaim(iid, {
  claim_generation: GEN, repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath, default_branch: "main" },
});
const states = (runId: string) => api.states.filter(s => s.runId === runId).map(s => s.body);
const failedOf = (runId: string) => states(runId).filter(b => b.status === "failed");
const parksOf = (runId: string) => states(runId).filter(b => b.status === "recovery_wait");

type ExecSeam = { execScoped(cmd: string, args: string[], ...rest: unknown[]): Promise<unknown> };
function failSub(sub: string, make: () => Error): void {
  const seam = git as unknown as ExecSeam;
  const real = seam.execScoped.bind(git);
  seam.execScoped = async (cmd, args, ...rest) => {
    if (cmd === "git" && args.includes(sub)) throw make();
    return real(cmd, args, ...rest);
  };
}
const exec = (stderr: string, code = 128) => () =>
  Object.assign(new Error("Command failed: git"), { code, stderr });

const FAKE_SHA = "0123456789abcdef0123456789abcdef01234567";
const rejected = (reason: string, remote = "") =>
  `To https://github.com/org/repo.git\n ! [remote rejected] ${FAKE_SHA} -> agent/issue-5500 (${reason})\n${remote}error: failed to push some refs to 'https://github.com/org/repo.git'\n`;

for (const [name, stderr, origin] of [
  ["a workflow-scope rejection", rejected("refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without workflow scope"), "workflow_scope_missing"],
  ["a GH013 secret rejection", rejected("push declined due to repository rule violations", "remote: error: GH013: Repository rule violations found for refs/heads/agent/issue-5500.\n"), "push_secret_blocked"],
  ["a 429 rate limit", "remote: rate limit exceeded\nfatal: unable to access 'https://forge.test/x.git/': The requested URL returned error: 429\n", undefined],
  ["a 403 refusal", "fatal: unable to access 'https://forge.test/x.git/': The requested URL returned error: 403\n", undefined],
  ["a bare terminal-prompts line", "fatal: terminal prompts disabled\n", undefined],
] as Array<[string, string, string | undefined]>) {
  it(`${name} at push keeps today's failure when the run is enrolled and the hold is advertised`, async () => {
    const claim = claimFor(5500);
    failSub("push", exec(stderr));
    await enrolledRunner(await mkOutbox()).execute(claim);
    assert.equal(parksOf(claim.run_id).length, 0, "no hold park");
    const failed = failedOf(claim.run_id);
    assert.equal(failed.length, 1);
    assert.equal(failed[0]!.fail_origin, origin);
    if (origin === undefined) assert.match(String(failed[0]!.failure_reason), /^git push origin [0-9a-f]{40}:refs\/heads\/agent\/issue-5500 failed: /);
  });
}

for (const [hop, iid] of [["ls-remote", 5501], ["push", 5502]] as const) {
  it(`a residue block at ${hop} keeps today's failure instead of holding`, async () => {
    const claim = claimFor(iid);
    const detail = "a surviving run process";
    let hits = 0;
    failSub(hop, () => { hits++; return new RunResidueBlockedError(detail); });
    await enrolledRunner(await mkOutbox()).execute(claim);
    assert.equal(hits, 1);
    assert.equal(parksOf(claim.run_id).length, 0);
    const failed = failedOf(claim.run_id);
    assert.equal(failed.length, 1);
    assert.ok(failed[0]!.failure_reason?.includes(detail), "the failure came from the injected residue block");
  });
}

for (const aborted of [true, false]) {
  it(`an exact push challenge ${aborted ? "under a deadline abort does not hold" : "without an abort holds"}`, async t => {
    const claim = claimFor(5503);
    const abort = new AbortController();
    const server = await backendServer(path.dirname(fx.originPath));
    try {
      const repoURL = `${server.origin}/${path.basename(fx.originPath)}`;
      const realPush = git.pushBranch.bind(git);
      git.pushBranch = async (bare, branch, pat, _repoURL, ...rest) => {
        execFileSync("git", ["-C", bare, "config", "remote.origin.url", repoURL]);
        return realPush(bare, branch, pat, repoURL, ...rest);
      };
      let pushes = 0;
      const challenge = exec(`fatal: could not read Username for '${server.origin}': terminal prompts disabled\n`);
      failSub("push", () => {
        pushes++;
        if (aborted) abort.abort();
        return challenge();
      });
      const r = enrolledRunner(await mkOutbox());
      const original = (Object.getPrototypeOf(r) as { phasePublish: (...a: unknown[]) => Promise<void> }).phasePublish;
      const mockMethod = t.mock.method.bind(t.mock) as unknown as (o: object, n: string, f: (...a: never[]) => unknown) => unknown;
      mockMethod(r, "phasePublish", (async (c: unknown, f: unknown, _signal: unknown, ...rest: unknown[]) =>
        original.call(r, c, f, abort.signal, ...rest)) as never);
      await r.execute(claim);
      assert.equal(pushes, 1, "the exact push challenge was injected");
      assert.deepEqual(parksOf(claim.run_id).map(park => park.publication_hold_reason),
        aborted ? [] : ["publication_forge_auth_rejected"]);
    } finally {
      await server.close();
    }
  });
}

it("history_rewritten keeps its typed failure when the run is enrolled and the hold is advertised", async () => {
  const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" };
  const IDENT = ["-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"];
  const gitIn = (dir: string, args: string[]) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8", env: ENV }).trim();
  const branch = "feature/hr-auth-preservation";
  gitIn(fx.originPath, ["checkout", "-b", branch]);
  fs.writeFileSync(path.join(fx.originPath, "PUBLISHED.md"), "published\n");
  gitIn(fx.originPath, ["add", "PUBLISHED.md"]);
  gitIn(fx.originPath, [...IDENT, "commit", "-m", "published commit"]);
  gitIn(fx.originPath, ["checkout", "main"]);
  (git as unknown as { bridgeToFloors: unknown }).bridgeToFloors = async () => ({ kind: "failed" });
  const executor: Executor = {
    run: async (ctx: RunContext): Promise<ExecutorResult> => {
      fs.writeFileSync(path.join(ctx.worktreePath, "REWRITE.md"), "rewrite\n");
      gitIn(ctx.worktreePath, ["add", "."]);
      gitIn(ctx.worktreePath, [...IDENT, "commit", "--amend", "--no-edit"]);
      return { branch: ctx.branch };
    },
  };
  const claim = makeClaim({
    kind: "task", issue_iid: null, issue_title: "Handoff", issue_description: "continue", branch, open_mr: false, claim_generation: GEN,
    repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath },
    last_seq: 0, secrets: { forge_pat: "fixture-forge-pat-000000", anthropic_oauth_token: "dummy-oauth-do-not-scan" },
  });
  await enrolledRunner(await mkOutbox(), executor).execute(claim);
  assert.equal(parksOf(claim.run_id).length, 0);
  assert.equal(failedOf(claim.run_id)[0]?.fail_origin, "history_rewritten");
});
