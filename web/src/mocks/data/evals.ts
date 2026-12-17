// Seed data for the mock eval API (PRD #4814). Plain objects only: mockApi/evals.ts turns each
// seed into the mutable in-memory model. Repos are real ids from data/forge.ts (repo-uzi,
// repo-atlas). The ids are stable route samples (`eval-running`, `eval-foreign`, ...) rather than
// UUIDs: the mock answers any unknown id with the same 404 the server gives a foreign one.

import type {
  EvalAdmissionSummary,
  EvalCandidate,
  EvalExpectedCheck,
  EvalReport,
  EvalReportGrade,
  EvalReviewer,
  EvalStatus,
  EvalTrial,
} from "../../lib/apiTypes";
import { minsAgo } from "./time";

/** The default branch head a draft freezes when the request names no base_sha. */
export const MOCK_EVAL_DEFAULT_BASE = "0123456789abcdef0123456789abcdef01234567";

/** Where a draft-PR eval publishes, per mock repo. */
export const MOCK_EVAL_TARGET_REF = "refs/heads/main";

const hex64 = (digit: string) => digit.repeat(64);

export const MOCK_EVAL_PATCH = [
  "diff --git a/retry.txt b/retry.txt",
  "--- a/retry.txt",
  "+++ b/retry.txt",
  "@@ -1 +1 @@",
  "-retry immediately",
  "+retry with backoff",
  "",
].join("\n");

/** The approved holdout image digests the mock instance starts with. */
export const mockHoldoutImageSeeds: string[] = [`sha256:${hex64("a")}`, `sha256:${hex64("b")}`];

/** A repo's publication policy as the server stores it. A repo with no row reads revision 0 with drafts on. */
export interface MockEvalPolicySeed {
  revision: number;
  draft_pr_enabled: boolean;
  expected_checks: EvalExpectedCheck[];
}

export const mockEvalPolicySeeds: Record<string, MockEvalPolicySeed> = {
  // repo-atlas opted out of draft pull requests and expects one check.
  "repo-atlas": { revision: 2, draft_pr_enabled: false, expected_checks: [{ app_id: 15368, name: "build" }] },
};

/** The stored capacity notice, and the sentence the server appends when answering a paired eval. */
export const MOCK_EVAL_CAPACITY_NOTICE = "Each trial uses an ordinary run slot at normal priority.";
export const MOCK_EVAL_PAIRED_CAPACITY_SENTENCE = "A paired round can hold two run slots at once.";

const leadReviewer: EvalReviewer = { harness: "claude", model: "claude-opus-4-7", effort: "high" };
const crossReviewer: EvalReviewer = { harness: "codex", model: "gpt-5.5", effort: "high" };

const mockEvalCandidates = (trialsA: number, trialsB: number): EvalCandidate[] => [
  { label: "a", harness: "claude", model: "claude-opus-4-7", effort: "high", trials: trialsA },
  { label: "b", harness: "codex", model: "gpt-5.5", effort: "high", trials: trialsB },
];

const REPO_PATHS: Record<string, string> = { "repo-uzi": "vtmocanu/uzi", "repo-atlas": "vtmocanu/atlas-api" };

/** The admission summary a seed freezes. cross toggles the second grading destination. */
function mockEvalSummary(opts: {
  repoId: string;
  candidates: EvalCandidate[];
  publication: "local" | "draft_pr";
  cross?: boolean;
  spend?: number | null;
  /** Admits each ordinal round's A and B trials together. */
  paired?: boolean;
}): EvalAdmissionSummary {
  const optedOut = mockEvalPolicySeeds[opts.repoId]?.draft_pr_enabled === false;
  const maxTrials = opts.candidates.reduce((n, c) => n + c.trials, 0);
  const pairwise = 2 * Math.min(opts.candidates[0].trials, opts.candidates[1].trials) * (opts.cross ? 2 : 1);
  return {
    publication:
      opts.publication === "draft_pr"
        ? {
            mode: "draft_pr",
            repo_id: opts.repoId,
            repository: REPO_PATHS[opts.repoId],
            policy_revision: mockEvalPolicySeeds[opts.repoId]?.revision ?? 0,
            audience: "private",
            target_ref: MOCK_EVAL_TARGET_REF,
            implicit_base: true,
            base_sha: MOCK_EVAL_DEFAULT_BASE,
            max_drafts: maxTrials,
            automation_notice:
              "Draft pull requests expose trial changes to the repository audience and trigger CI and installed apps and bots.",
            review_lifetime_seconds: 7 * 24 * 60 * 60,
          }
        : {
            mode: "local",
            reason: optedOut ? "repository_opted_out" : "local_requested",
            repo_id: opts.repoId,
            repository: REPO_PATHS[opts.repoId],
            policy_revision: mockEvalPolicySeeds[opts.repoId]?.revision ?? 0,
            implicit_base: true,
            max_drafts: 0,
          },
    max_iterations: 40,
    plan_max_revisions: 3,
    repo_devbox_opt_in: true,
    tool_packages: [],
    issue_digest: "9f2c1d7e5a3b48c0e6f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7",
    base_sha: MOCK_EVAL_DEFAULT_BASE,
    max_trials: maxTrials,
    trial_wall_seconds: 3600,
    estimated_spend_usd: opts.spend === undefined ? 12.4 : opts.spend,
    capacity_notice: opts.paired
      ? `${MOCK_EVAL_CAPACITY_NOTICE} ${MOCK_EVAL_PAIRED_CAPACITY_SENTENCE}`
      : MOCK_EVAL_CAPACITY_NOTICE,
    paired: opts.paired === true,
    spend_notice:
      "Only metered costs from prior trials and grades count. Subscription and unreported costs are unknown. The threshold provides no hard cost ceiling.",
    has_repo_env: false,
    candidates: opts.candidates.map((c) => ({ ...c })),
    grading: {
      lead_reviewer: { ...leadReviewer },
      endpoint: "https://api.anthropic.com",
      ...(opts.cross ? { cross_reviewer: { ...crossReviewer }, cross_endpoint: "https://api.openai.com" } : {}),
      rubric_version: 1,
      admission_notice:
        "If grade admission is disabled, trials can incur charges while their grades remain pending until admission opens. Pairwise grading requires an M3-capable API and worker fleet. Keep older binaries out of service while pairwise drafts or evals are active.",
      max_pairwise_runs: pairwise,
      max_runs: maxTrials * (opts.cross ? 2 : 1),
    },
  };
}

/** The trial fields a seed may set beyond its identity. */
export type MockTrialSeed = Pick<EvalTrial, "candidate" | "ordinal" | "status"> &
  Partial<Omit<EvalTrial, "id" | "candidate" | "ordinal" | "status" | "time_limit">> & {
    /** The run reached a terminal state (a run_id with this unset is still running). */
    runTerminal?: boolean;
    /** The usage settled, so the next trial may be admitted. */
    usageFinalized?: boolean;
    /** A running trial's first claim, which its wall limit counts from. */
    wallStartedAt?: string;
    /** Seconds of the wall the trial has used. Mock time never advances, so a control moves this. */
    wallElapsedSeconds?: number;
  };

export interface MockEvalSeed {
  id: string;
  /** false: another user's eval. Every owner route answers it 404, like an unknown id. */
  owned: boolean;
  comparison_fixture?: boolean;
  repo_id: string;
  issue_iid: number;
  /** The issue text the eval froze; every trial run of the eval shows it. */
  issue_title: string;
  issue_body: string;
  created_at: string;
  status: EvalStatus;
  revision: number;
  failure_reason?: string;
  finished_at?: string;
  summary: EvalAdmissionSummary;
  trials: MockTrialSeed[];
}

const notStarted = (candidate: string, ordinal: number): MockTrialSeed => ({
  candidate,
  ordinal,
  status: "not_started",
});

/** The run id of the seeded owned trials that have a run: `e7a1000a-0000-4000-8000-<suffix>`. */
const trialRunId = (suffix: number) => `e7a1000a-0000-4000-8000-${suffix.toString(16).padStart(12, "0")}`;

const settled = (candidate: string, ordinal: number, runId: string, extra: Partial<MockTrialSeed> = {}): MockTrialSeed => ({
  candidate,
  ordinal,
  status: "completed",
  run_id: runId,
  runTerminal: true,
  usageFinalized: true,
  queue_ms: 4_000,
  active_ms: 272_000,
  elapsed_ms: 301_000,
  limit_wait_count: 0,
  cost_status: "metered",
  cost_usd: 1.84,
  patch_size: MOCK_EVAL_PATCH.length,
  ...extra,
});

// The seeded owner holds exactly ONE non-terminal eval (eval-running). The server caps an owner at two
// non-terminal evals, so a second seeded active eval would leave the mock build's create flow one
// draft from refusal and a third would refuse every create. Draft and grading views are exercised
// through createEval and constructed views in tests instead.
export const mockEvalSeeds: MockEvalSeed[] = [
  {
    id: "eval-running",
    owned: true,
    repo_id: "repo-uzi",
    issue_iid: 4810,
    issue_title: "Show eval trial runs on the run detail page",
    issue_body: "Trial runs of an eval should resolve like any run, so the run page can open them.",
    created_at: minsAgo(22),
    status: "running",
    revision: 2,
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(2, 2), publication: "local" }),
    trials: [
      {
        candidate: "a", ordinal: 1, status: "running", run_id: trialRunId(1), queue_ms: 3_000, limit_wait_count: 0,
        wallStartedAt: minsAgo(20), wallElapsedSeconds: 1_200,
      },
      notStarted("b", 1),
      notStarted("a", 2),
      notStarted("b", 2),
    ],
  },
  {
    id: "eval-completed",
    owned: true,
    comparison_fixture: true,
    repo_id: "repo-uzi",
    issue_iid: 4801,
    issue_title: "Retry failed webhook deliveries with backoff",
    issue_body: "Failed webhook deliveries are retried at a fixed interval. Use exponential backoff with jitter.",
    created_at: minsAgo(60 * 5),
    status: "completed",
    revision: 3,
    finished_at: minsAgo(60 * 4),
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(2, 2), publication: "draft_pr", cross: true }),
    trials: [
      settled("a", 1, trialRunId(2), { limit_wait_count: 1 }),
      settled("b", 1, trialRunId(3), { status: "failed", patch_size: undefined, failure_reason: "eval_trial_failed" }),
      settled("a", 2, trialRunId(5), { cost_status: "unreported", cost_usd: undefined }),
      settled("b", 2, trialRunId(6)),
    ],
  },
  {
    id: "eval-cancelled",
    owned: true,
    repo_id: "repo-atlas",
    issue_iid: 290,
    issue_title: "Pagination cursor skips rows on equal timestamps",
    issue_body: "The list cursor drops rows that share a created_at value. Break ties on the id.",
    created_at: minsAgo(60 * 26),
    status: "cancelled",
    revision: 2,
    finished_at: minsAgo(60 * 25),
    // No cost history for a candidate: the estimate is unknown (null), never zero.
    summary: mockEvalSummary({ repoId: "repo-atlas", candidates: mockEvalCandidates(1, 1), publication: "local", spend: null }),
    trials: [
      settled("a", 1, trialRunId(4), { status: "cancelled", runTerminal: true, patch_size: undefined, failure_reason: "cancelled" }),
      // What a real cancel leaves on a trial that never started: not_started, reason cancelled, no run.
      { candidate: "b", ordinal: 1, status: "not_started", failure_reason: "cancelled" },
    ],
  },
  {
    id: "eval-failed",
    owned: true,
    repo_id: "repo-uzi",
    issue_iid: 4777,
    issue_title: "Config reload crashes an in-flight request",
    issue_body: "Reloading the config while a request is running panics. Swap the config atomically.",
    created_at: minsAgo(60 * 50),
    status: "failed",
    revision: 2,
    failure_reason: "configuration_invalidated",
    finished_at: minsAgo(60 * 49),
    // Paired: its one round admitted A and B together, and both failed the same way.
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(1, 1), publication: "local", paired: true }),
    trials: [
      { candidate: "a", ordinal: 1, status: "failed", failure_reason: "configuration_invalidated" },
      { candidate: "b", ordinal: 1, status: "failed", failure_reason: "configuration_invalidated" },
    ],
  },
  {
    id: "eval-completed-cursor",
    owned: true,
    comparison_fixture: true,
    repo_id: "repo-uzi",
    issue_iid: 4772,
    issue_title: "Resume pagination after a timeout",
    issue_body: "Preserve the last saved cursor when the next page fails.",
    created_at: minsAgo(60 * 55),
    status: "completed",
    revision: 3,
    finished_at: minsAgo(60 * 54),
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(2, 2), publication: "draft_pr", cross: true }),
    trials: [
      settled("a", 1, trialRunId(7), { active_ms: 360_000, elapsed_ms: 385_000 }),
      settled("b", 1, trialRunId(8), { status: "failed", patch_size: undefined, failure_reason: "eval_trial_failed", active_ms: 180_000 }),
      settled("a", 2, trialRunId(9), { cost_status: "unreported", cost_usd: undefined, active_ms: 360_000, elapsed_ms: 385_000 }),
      settled("b", 2, trialRunId(10), { active_ms: 180_000 }),
    ],
  },
  {
    id: "eval-completed-search",
    owned: true,
    comparison_fixture: true,
    repo_id: "repo-uzi",
    issue_iid: 4753,
    issue_title: "Handle empty search results",
    issue_body: "Show an empty results state when no issues match the query.",
    created_at: minsAgo(60 * 58),
    status: "completed",
    revision: 3,
    finished_at: minsAgo(60 * 57),
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(2, 2), publication: "draft_pr", cross: true }),
    trials: [
      settled("a", 1, trialRunId(11), { active_ms: 380_000, elapsed_ms: 400_000 }),
      settled("b", 1, trialRunId(12), { status: "failed", patch_size: undefined, failure_reason: "eval_trial_failed", active_ms: 190_000 }),
      settled("a", 2, trialRunId(13), { cost_status: "unreported", cost_usd: undefined, active_ms: 380_000, elapsed_ms: 400_000 }),
      settled("b", 2, trialRunId(14), { active_ms: 190_000 }),
    ],
  },
  {
    id: "eval-foreign",
    owned: false,
    repo_id: "repo-uzi",
    issue_iid: 4001,
    issue_title: "Evaluation issue owned by someone else",
    issue_body: "The issue text of an eval owned by another user.",
    created_at: minsAgo(40),
    status: "running",
    revision: 2,
    summary: mockEvalSummary({ repoId: "repo-uzi", candidates: mockEvalCandidates(1, 1), publication: "local" }),
    trials: [
      { candidate: "a", ordinal: 1, status: "running", run_id: "run-eval-foreign-a1" },
      notStarted("b", 1),
    ],
  },
];

export function mockCompletedEvalEvidence(evalId: string, trials: EvalTrial[], publicationId: string): Partial<EvalReport> {
  const [a1, b1, a2, b2] = trials;
  const usage = { input_tokens: 3_900, output_tokens: 435, cache_read_tokens: 850, cache_creation_tokens: 0, cost_status: "metered" } as const;
  const grade = (trial: EvalTrial, reviewer: "lead" | "cross", verdict: "pass" | "fail"): EvalReportGrade => ({
    trial_id: trial.id,
    reviewer,
    reviewer_shares_model: reviewer === (trial.candidate === "a" ? "lead" : "cross"),
    usage,
    cost_usd: 0.12,
    result: {
      rubric_version: 1,
      verdict,
      criteria: {
        solves_issue: { score: 5, evidence: "Retries use bounded backoff." },
        acceptance_criteria: { score: 4, evidence: "The receiver retries temporary failures." },
        correctness: { score: 4, evidence: "Successful deliveries are not retried." },
        tests: { score: verdict === "pass" ? 5 : 2, evidence: "Tests cover transient delivery failures." },
        scope_discipline: { score: 5, evidence: "The change stays in webhook delivery." },
        maintainability: { score: 4, evidence: "The existing retry helper is reused." },
      },
    },
  });
  const head = "b".repeat(40);
  return {
    trials: [
      { ...a1, disagree: false, holdout: { verdict: "pass", elapsed_ms: 6_700 }, model_verdict: "pass", joined_verdict: "pass" },
      b1,
      { ...a2, disagree: true, holdout: { verdict: "ungradable", reason: "verifier_unavailable" }, model_verdict: "fail", joined_verdict: "ungraded" },
      { ...b2, disagree: false, holdout: { verdict: "pass", elapsed_ms: 4_300 }, model_verdict: "pass", joined_verdict: "pass" },
    ],
    grades: [
      grade(a1, "lead", "pass"), grade(a1, "cross", "pass"),
      grade(a2, "lead", "pass"), grade(a2, "cross", "fail"),
      grade(b2, "lead", "pass"), grade(b2, "cross", "pass"),
    ],
    candidate_counts: [
      { label: "a", passes: 1, denominator: 1, infrastructure_failures: 0, ungraded: 1, all_trials_passed: "unavailable" },
      { label: "b", passes: 1, denominator: 2, infrastructure_failures: 0, all_trials_passed: "no" },
    ],
    preferences: [
      ...(["lead", "cross"] as const).map((reviewer) => ({
        ordinal: 1,
        reviewer,
        outcome: "one_sided",
        reason: "trial_failed",
        orders: [{ order: 1, skip_reason: "trial_failed" }, { order: 2, skip_reason: "trial_failed" }],
      })),
      {
        ordinal: 2, reviewer: "lead", outcome: "inconsistent",
        orders: [
          { order: 1, x_trial_id: a2.id, y_trial_id: b2.id, result: { rubric_version: 1, preference: "X" }, usage, cost_usd: 0.09 },
          { order: 2, x_trial_id: b2.id, y_trial_id: a2.id, result: { rubric_version: 1, preference: "X" }, usage, cost_usd: 0.09 },
        ],
      },
      {
        ordinal: 2, reviewer: "cross", outcome: "tie",
        orders: [
          { order: 1, x_trial_id: a2.id, y_trial_id: b2.id, result: { rubric_version: 1, preference: "tie" }, usage, cost_usd: 0.09 },
          { order: 2, x_trial_id: b2.id, y_trial_id: a2.id, result: { rubric_version: 1, preference: "tie" }, usage, cost_usd: 0.09 },
        ],
      },
    ],
    preference_tallies: [
      { reviewer: "lead", compared: 1, requested: 2, outcomes: { one_sided: 1, inconsistent: 1 } },
      { reviewer: "cross", compared: 1, requested: 2, outcomes: { one_sided: 1, tie: 1 } },
    ],
    publications: [
      {
        trial_id: a1.id,
        stage: "published",
        ci_on_live_target: {
          pr_id: 14001, pr_number: 298, repository_id: 8001,
          source_ref: `refs/heads/uzi/eval/${evalId}/${"a".repeat(32)}`,
          target_ref: MOCK_EVAL_TARGET_REF,
          head_sha: head,
          published_base_sha: MOCK_EVAL_DEFAULT_BASE,
          checks: [
            { app_id: 15368, name: "build", status: "passed", awaiting_observation: false, check_run_id: 40302, observed_at: minsAgo(240), observed_base_sha: MOCK_EVAL_DEFAULT_BASE },
            // A skipped check is exposed as ungraded by the owner report.
            { app_id: 15368, name: "optional browser tests", status: "ungraded", awaiting_observation: false, observed_at: minsAgo(240), observed_base_sha: MOCK_EVAL_DEFAULT_BASE },
          ],
        },
      },
      {
        trial_id: a2.id,
        stage: "manual_cleanup",
        reason: "draft_route_renamed",
        rename_cleanup: {
          publication_id: publicationId,
          source_ref: `refs/heads/uzi/eval/${evalId}/${"b".repeat(32)}`,
          repository_id: "8001",
          forge_origin: "https://github.com",
        },
      },
    ],
    publication_reservation_pending: false,
    publication_ci_notice: "CI on live target records observed check evidence. A target move and return between polls can go undetected. The tested merge SHA is unknown.",
  };
}
