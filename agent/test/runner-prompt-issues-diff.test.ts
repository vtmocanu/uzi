import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { REASON_ISSUES_PROMPT_DIFF_NONEMPTY, REASON_ISSUES_PROMPT_DIFF_UNKNOWN } from "../src/runner.js";
import { api, fx, git, installHarness, runner, fakeGitlab } from "./runner-harness.js";
import {
  PROPOSAL,
  assertNoSummaryInMessages,
  assertUnverifiedBody,
  countPushes,
  failedWires,
  issuesClaim,
  promptClaim,
  summaryExecutor,
} from "./prompt-diff-unknown-fixture.js";
import {
  CONFIGURED_BRANCH,
  FALLBACK_CASES,
  afterFetchBack,
  assertNoPublication,
  countCheckpointPublications,
  hermeticGit,
  noCommitExecutor,
  runFallbackCase,
  trunkClaim,
  type FallbackRun,
} from "./prompt-default-ref-fixture.js";

installHarness();

// #5338: an issues-mode prompt run publishes nothing, so it may only complete after proving that its
// own final commit changed nothing against the configured default branch. Real git throughout.

const completions = (runId: string) =>
  api.states.filter((s) => s.runId === runId && s.body.status === "completed").map((s) => s.body);

/** One typed stop with `reason`, no completion (so no proposal is sent) and nothing published. */
function assertStopped(run: FallbackRun, reason: string): void {
  assertNoPublication(run);
  const failed = failedWires(run.claim.run_id);
  assert.equal(failed.length, 1, "exactly one failed report");
  assertUnverifiedBody(failed[0]!, true, reason);
  assert.equal(completions(run.claim.run_id).length, 0, "no completion, so no proposal to file");
  assertNoSummaryInMessages(run.claim.run_id);
}

/** Execute one issues-mode run with every publication counted. */
async function execute(claim: ReturnType<typeof issuesClaim>, executor = summaryExecutor(true)): Promise<FallbackRun> {
  const forge = fakeGitlab();
  const pushes = countPushes();
  const checkpoints = countCheckpointPublications();
  await runner(executor, forge.gitlab).execute(claim);
  return { claim, forge, pushes, checkpoints };
}

describe("issues-mode prompt run: the empty diff is proven on the run's final commit (#5338)", () => {
  for (const withProposal of [true, false]) {
    it(`a run that commits a change stops before push and merge request (${withProposal ? "with" : "without"} a proposal)`, async () => {
      const run = await execute(issuesClaim(), summaryExecutor(withProposal));
      assertStopped(run, REASON_ISSUES_PROMPT_DIFF_NONEMPTY);
    });
  }

  it("replacing the shared tracking ref with an empty one cannot hide the change", async () => {
    const hook = afterFetchBack(async ({ bare, trackingRef }) => {
      hermeticGit(bare, ["update-ref", trackingRef, hermeticGit(bare, ["rev-parse", "refs/remotes/origin/main"])]);
      assert.deepEqual(await git.changedFiles(bare, trackingRef), [], "the tracking-ref diff now reads empty");
    });
    const run = await execute(issuesClaim());
    assert.equal(hook.fired(), 1);
    assertStopped(run, REASON_ISSUES_PROMPT_DIFF_NONEMPTY);
  });

  it("an unreadable final commit stops, even when nothing was committed", async () => {
    const hook = afterFetchBack(() => {}, () => null);
    const run = await execute(issuesClaim(), noCommitExecutor);
    assert.equal(hook.fired(), 1);
    assertStopped(run, REASON_ISSUES_PROMPT_DIFF_UNKNOWN);
  });

  it("a claim without a default branch stops, even when nothing was committed", async () => {
    const run = await execute(issuesClaim({ repo: promptClaim().repo }), noCommitExecutor);
    assertStopped(run, REASON_ISSUES_PROMPT_DIFF_UNKNOWN);
  });

  it("nothing committed with the configured ref present completes report-only with the proposal", async () => {
    const run = await execute(trunkClaim(), noCommitExecutor);
    assertNoPublication(run);
    assert.equal(failedWires(run.claim.run_id).length, 0);
    const [completed] = completions(run.claim.run_id);
    assert.ok(completed);
    assert.equal(completed.report_only, true);
    assert.deepStrictEqual(completed.proposal, PROPOSAL);
  });

  it("nothing committed completes even when the default branch has moved on", async () => {
    const hook = afterFetchBack(({ bare }) => {
      // The configured ref advances past the run's base: the merge base is still the run's commit.
      const moved = hermeticGit(bare, ["-c", "user.name=t", "-c", "user.email=t@example.test", "commit-tree",
        "-p", `refs/remotes/origin/${CONFIGURED_BRANCH}`, "-m", "moved",
        hermeticGit(bare, ["mktree"])]);
      hermeticGit(bare, ["update-ref", `refs/remotes/origin/${CONFIGURED_BRANCH}`, moved]);
    });
    const run = await execute(trunkClaim(), noCommitExecutor);
    assert.equal(hook.fired(), 1);
    assert.equal(failedWires(run.claim.run_id).length, 0);
    assert.equal(completions(run.claim.run_id)[0]?.report_only, true);
  });
});

describe("issues-mode prompt run: a fallback ref cannot prove an empty diff (#5338)", () => {
  for (const c of FALLBACK_CASES) {
    it(`configured ref missing after fetch-back, ${c.name} points at the run's commit: typed stop`, async () => {
      assertStopped(await runFallbackCase(c), REASON_ISSUES_PROMPT_DIFF_UNKNOWN);
    });
  }

  it("an mr-mode run with the same refs behaves as before: the fallback diff reads empty, report-only", async () => {
    const originMain = FALLBACK_CASES.find((c) => c.name === "refs/remotes/origin/main")!;
    const run = await runFallbackCase(originMain, { claim: { config: { output_mode: "mr" } } });
    assertNoPublication(run);
    assert.equal(failedWires(run.claim.run_id).length, 0);
    const [completed] = completions(run.claim.run_id);
    assert.ok(completed);
    assert.equal(completed.report_only, true);
    assert.deepStrictEqual(completed.proposal, PROPOSAL);
  });
});

describe("GitCache.changedFilesFromConfiguredDefault (#5338)", () => {
  /** A worker bare of the fixture origin (one commit on main) and a commit on top of it. */
  async function scene(): Promise<{ bare: string; base: string; head: string }> {
    const bare = await git.ensureClone(fx.originPath);
    const base = hermeticGit(bare, ["rev-parse", "refs/remotes/origin/main"]);
    hermeticGit(fx.originPath, ["checkout", "-q", "-b", "work"]);
    hermeticGit(fx.originPath, ["commit", "-q", "--allow-empty", "-m", "empty"]);
    hermeticGit(fx.originPath, ["rm", "-q", "README.md"]);
    hermeticGit(fx.originPath, ["commit", "-q", "-m", "change"]);
    const head = hermeticGit(fx.originPath, ["rev-parse", "HEAD"]);
    hermeticGit(fx.originPath, ["checkout", "-q", "main"]);
    await git.ensureClone(fx.originPath);
    return { bare, base, head };
  }

  it("lists the changed files, and [] for the default branch's own commit", async () => {
    const { bare, base, head } = await scene();
    assert.deepEqual(await git.changedFilesFromConfiguredDefault(bare, "main", head), ["README.md"]);
    assert.deepEqual(await git.changedFilesFromConfiguredDefault(bare, "main", base), []);
  });

  it("answers null, never [], for a name or head it cannot prove", async () => {
    const { bare, base } = await scene();
    for (const name of [undefined, "", "HEAD", "-x", "ma*", "missing"])
      assert.equal(await git.changedFilesFromConfiguredDefault(bare, name, base), null, `name ${String(name)}`);
    for (const head of [null, "HEAD", "refs/remotes/origin/main", base.slice(0, 12), "0".repeat(40)])
      assert.equal(await git.changedFilesFromConfiguredDefault(bare, "main", head), null, `head ${String(head)}`);
    const unrelated = hermeticGit(bare, ["-c", "user.name=t", "-c", "user.email=t@example.test", "commit-tree",
      "-m", "unrelated", hermeticGit(bare, ["rev-parse", `${base}^{tree}`])]);
    assert.equal(await git.changedFilesFromConfiguredDefault(bare, "main", unrelated), null, "no common history");
  });

  it("answers null when two best common ancestors give different diffs", async () => {
    const { bare, base, head: changed } = await scene();
    const baseTree = hermeticGit(bare, ["rev-parse", `${base}^{tree}`]);
    const changedTree = hermeticGit(bare, ["rev-parse", `${changed}^{tree}`]);
    const commit = (tree: string, message: string, parents: string[]) =>
      hermeticGit(bare, ["-c", "user.name=t", "-c", "user.email=t@example.test",
        "commit-tree", tree, "-m", message, ...parents.flatMap(parent => ["-p", parent])]);

    // Both tips merge the same divergent branches independently. The run keeps
    // the changed side's tree, so a three-dot comparison can report no changes.
    const other = commit(baseTree, "other side", [base]);
    const main = commit(baseTree, "merge onto default", [changed, other]);
    const run = commit(changedTree, "merge onto run branch", [other, changed]);
    hermeticGit(bare, ["update-ref", "refs/remotes/origin/main", main]);

    assert.deepEqual(hermeticGit(bare, ["merge-base", "--all", main, run]).split("\n").sort(),
      [changed, other].sort());
    assert.equal(hermeticGit(bare, ["diff", "--name-only", changed, run]), "");
    assert.equal(hermeticGit(bare, ["diff", "--name-only", other, run]), "README.md");
    assert.equal(await git.changedFilesFromConfiguredDefault(bare, "main", run), null);
  });

  it("ignores replace refs and a config that hides submodule changes", async () => {
    const { bare, base, head } = await scene();
    hermeticGit(bare, ["replace", head, base]);
    assert.deepEqual(await git.changedFilesFromConfiguredDefault(bare, "main", head), ["README.md"]);
    hermeticGit(bare, ["replace", "-d", head]);

    hermeticGit(fx.originPath, ["checkout", "-q", "-b", "gitlink"]);
    hermeticGit(fx.originPath, ["update-index", "--add", "--cacheinfo", `160000,${base},sub`]);
    hermeticGit(fx.originPath, ["commit", "-q", "-m", "gitlink"]);
    const gitlink = hermeticGit(fx.originPath, ["rev-parse", "HEAD"]);
    hermeticGit(fx.originPath, ["checkout", "-q", "-f", "main"]);
    await git.ensureClone(fx.originPath);
    hermeticGit(bare, ["config", "diff.ignoreSubmodules", "all"]);
    assert.deepEqual(await git.changedFilesFromConfiguredDefault(bare, "main", gitlink), ["sub"]);
  });
});
