import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import { StubExecutor, type Executor } from "../src/executor.js";
import type { ClaimResponse, StateRequest } from "../src/protocol.js";
import { makeClaim, nullLogger } from "./helpers.js";
import { api, fx, git } from "./runner-harness.js";
import type { FakeForge } from "./runner-harness.js";
import { PROMPT_PUBLICATION_UNVERIFIED, REASON_ISSUES_PROMPT_DIFF_UNKNOWN } from "../src/runner.js";

// Shared fixtures for the issues-mode prompt run whose empty diff is not proven (#5157, #5338): the
// diff cannot be computed or is not empty, so the worker must stop BEFORE any push or merge request
// and report a typed failure carrying the redacted summary.

/** The fixture forge PAT every promptClaim carries; the run's redactor must scrub it. */
export const FORGE_PAT = "fixture-forge-pat-000000";
export const SUMMARY_MARKER = "PROMPT-SUMMARY-MARKER";
export const SUMMARY = `${SUMMARY_MARKER} found a credential ${FORGE_PAT} in the config`;
/** What the worker must send: the summary with the PAT replaced by the redactor's marker. */
export const REDACTED_SUMMARY = `${SUMMARY_MARKER} found a credential ***REDACTED*** in the config`;
export const PROPOSAL = {
  title: "Proposal-title-marker",
  body: "Proposal-body-marker: replace the flaky clock with a deterministic one.",
};

export function promptClaim(overrides: Partial<ClaimResponse> = {}): ClaimResponse {
  return makeClaim({
    kind: "prompt",
    issue_iid: null,
    issue_title: "Hunt for flaky tests",
    issue_description: "Find flaky tests across the poller package.",
    repo: { id: "r1", url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath },
    last_seq: 0,
    secrets: { forge_pat: FORGE_PAT, anthropic_oauth_token: "dummy-oauth-do-not-scan" },
    ...overrides,
  });
}

/** An issues-mode claim. It names the configured default branch, which an issues-mode run's diff
 *  needs (#5338). */
export const issuesClaim = (overrides: Partial<ClaimResponse> = {}): ClaimResponse =>
  promptClaim({
    repo: { ...promptClaim().repo, default_branch: "main" },
    config: { output_mode: "issues" },
    ...overrides,
  });

/** A StubExecutor (a real commit, so the branch fetches back) that also returns the summary and,
 *  optionally, the structured proposal. */
export function summaryExecutor(withProposal: boolean, summary: string | null = SUMMARY): Executor {
  const stub = new StubExecutor(nullLogger());
  return {
    run: async (ctx) => {
      // The stub may carry its own summary; an absent one must be truly absent.
      const { summary: _stubSummary, ...rest } = await stub.run(ctx);
      return {
        ...rest,
        ...(summary === null ? {} : { summary }),
        ...(withProposal ? { proposal: PROPOSAL } : {}),
      };
    },
  };
}

/** Make an issues-mode run's diff unknown (changedFilesFromConfiguredDefault null); `onCall` runs
 *  first, so a test can arm a fault at exactly the moment the finalize decision is taken. */
export function unknownDiff(onCall?: () => void): void {
  git.changedFilesFromConfiguredDefault = (async () => {
    onCall?.();
    return null;
  }) as typeof git.changedFilesFromConfiguredDefault;
}

/** Make the tracking-ref diff unknown (changedFiles null), the read every other prompt run uses. */
export function unknownTrackingDiff(): void {
  git.changedFiles = (async () => null) as typeof git.changedFiles;
}

/** Wrap git.pushBranch with a counter; the real push still runs. */
export function countPushes(): { count: () => number } {
  let n = 0;
  const real = git.pushBranch.bind(git);
  git.pushBranch = (async (...a: Parameters<typeof git.pushBranch>) => {
    n++;
    return real(...a);
  }) as typeof git.pushBranch;
  return { count: () => n };
}

/** The refs the run's derived branch has on origin; empty when nothing was pushed. */
export function originRefs(runId: string): string {
  return execFileSync(
    "git",
    ["-C", fx.originPath, "for-each-ref", "--format=%(refname)", `refs/heads/uzi/prompt-${runId}`],
    { encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" } },
  ).trim();
}

/** Every /state report of this run with status failed, applied or refused, as it hit the wire. */
export const failedWires = (runId: string): StateRequest[] =>
  api.stateWire.filter((s) => s.runId === runId && s.body.status === "failed").map((s) => s.body);

/** Nothing was published: no push, no origin ref, no forge traffic at all. */
export function assertNothingPublished(runId: string, pushes: { count: () => number }, forge: FakeForge): void {
  assert.equal(pushes.count(), 0, "no branch was pushed");
  assert.equal(originRefs(runId), "", "no uzi/prompt-<run_id> ref exists on origin");
  assert.equal(forge.calls.length, 0, "no merge request was opened");
  assert.equal(forge.all.length, 0, "no forge request of any kind");
}

/** The failure body carries the typed origin, the fixed reason (the unknown-diff one unless
 *  `reason` says otherwise) and the redacted summary, and never a proposal. */
export function assertUnverifiedBody(
  body: StateRequest,
  expectSummary: boolean,
  reason: string = REASON_ISSUES_PROMPT_DIFF_UNKNOWN,
): void {
  assert.equal(body.status, "failed");
  assert.equal(body.fail_origin, PROMPT_PUBLICATION_UNVERIFIED);
  assert.equal(body.failure_reason, reason);
  if (expectSummary) assert.equal(body.report_md, REDACTED_SUMMARY);
  else assert.ok(!("report_md" in body), "no report_md when the agent produced no summary");
  assert.ok(!("proposal" in body), "no proposal key on the failure");
  assert.ok(!body.failure_reason?.includes(SUMMARY_MARKER));
  assert.ok(!body.failure_reason?.includes(PROPOSAL.title));
  assert.ok(!body.failure_reason?.includes(PROPOSAL.body));
}

/** No message the worker emitted carries the summary, the proposal or the PAT. */
export function assertNoSummaryInMessages(runId: string): void {
  const text = JSON.stringify(api.messages(runId));
  for (const needle of [SUMMARY_MARKER, PROPOSAL.title, PROPOSAL.body, FORGE_PAT]) {
    assert.ok(!text.includes(needle), `no emitted message carries ${needle}`);
  }
}

/** The worker's own status line announcing the stop; emitted immediately before the terminal report. */
export const STOP_STATUS_TEXT = "prompt run could not compute its diff";

/** The seq the api stored for the stop status line (fails when it never arrived). */
export function stopStatusSeq(runId: string): number {
  const m = api.messages(runId).find((x) => JSON.stringify(x).includes(STOP_STATUS_TEXT));
  assert.ok(m, "the stop status line reached the api");
  return m.seq;
}

/** The highest message seq the api received for the run (0 when none). */
export const lastMessageSeq = (runId: string): number =>
  api.messages(runId).reduce((m, x) => Math.max(m, x.seq), 0);
