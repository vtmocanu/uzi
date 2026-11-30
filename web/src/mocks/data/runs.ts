import type {
  Milestone,
  Run,
  RunLeadConfig,
} from "../../lib/api";
import { daysAgo, minsAgo, minsAhead, secsAgo } from "./time";
import { LIVE_RUN_ID } from "./boards";
import { SAMPLE_PLAN, SEEDED_PLAN } from "./plans";
import { demoTailEstimated, demoTailUnpriced } from "./runHistories";
import { gatedCrossCheckRuns } from "./planCrossCheckGated";

// ── Runs ─────────────────────────────────────────────────────────────────────

// PRD #122 milestone demo fixtures. The FROZEN list is the denominator; a running run
// carries some completed + one in-progress so the checklist and the M{done}/{total}
// badge advance in the live sim (engine.ts patches these alongside iteration_count).
// Titles are ordinary text here — the untrusted-render path is exercised by the app's
// stripUnsafeChars, not by hostile fixtures.
export const HEARTBEAT_MILESTONES: Milestone[] = [
  { id: "hb-1", title: "Add /metrics endpoint scaffolding" },
  { id: "hb-2", title: "Expose heartbeat freshness gauge" },
  { id: "hb-3", title: "Wire the collector to the worker registry" },
  { id: "hb-4", title: "Add a staleness alert threshold" },
  { id: "hb-5", title: "Document the metric and add a dashboard panel" },
];
// The candidate list at the plan gate (PRE-APPROVAL), shown only on run-awaiting.
const APPROVAL_NOTIFY_CANDIDATES: Milestone[] = [
  { id: "an-1", title: "Detect a plan parking at the approval gate" },
  { id: "an-2", title: "Render the notification email template" },
  { id: "an-3", title: "Deliver via the existing notifier, respecting mutes" },
];

// PRD #3244 lead_config demo fixtures. Rule 2 (run-queued: schedule pin, no rows), rule 3
// (run-done: claimed by a worker that recorded nothing, still showing the schedule pin) and
// rule 4 (pool-tuning run: a requested-only row, the observed side not reported yet).
const LEAD_CONFIG_NO_ROWS: RunLeadConfig = { applicable: true, claim_generation: 0, current: true, phases: [] };
const LEAD_CONFIG_OPUS_MEDIUM: RunLeadConfig = {
  applicable: true,
  claim_generation: 1,
  current: true,
  phases: [
    {
      phase: "implement",
      phase_entry: 1,
      seq: 1,
      harness: "claude",
      requested_model: "opus",
      requested_model_source: "user_default",
      requested_model_fixed_at: "claim",
      requested_effort: "medium",
      requested_effort_mode: "explicit",
      requested_effort_source: "builtin",
      requested_effort_fixed_at: "claim",
      observed_model: null,
      observed_model_evidence: null,
      observed_effort: null,
      observed_effort_evidence: null,
      truncated: false,
      reported_at: minsAgo(300),
    },
  ],
};

const LEAD_CONFIG_CODEX_OBSERVED: RunLeadConfig = {
  applicable: true,
  claim_generation: 1,
  current: true,
  phases: [
    {
      phase: "implement",
      phase_entry: 1,
      seq: 2,
      harness: "codex",
      requested_model: "gpt-6-astra",
      requested_model_source: "user_default",
      requested_model_fixed_at: "claim",
      requested_effort: null,
      requested_effort_mode: "runtime_default",
      requested_effort_source: "builtin",
      requested_effort_fixed_at: "claim",
      observed_model: "gpt-6-astra",
      observed_model_evidence: "codex_thread_response",
      observed_effort: "high",
      observed_effort_evidence: "codex_runtime_default",
      truncated: false,
      reported_at: minsAgo(200),
    },
  ],
};

export const mockRuns: Run[] = [
  {
    harness_decision: null,
    // run-queued is parked in the queue, not yet claimed by a worker: it renders
    // the "queued" status badge (PRD #21 SC3 — violet under mission, gray under
    // ember) on issue 26's board card and in the runs list.
    id: "run-queued",
    repo_id: "repo-uzi",
    issue_iid: 26,
    issue_title: "Board card badges for MR pipeline status",
    issue_description: "See prds/12-board-run-lifecycle.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "queued",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: null,
    branch: null,
    // PRD #3244 rule 2: a schedule-pinned model on a queued run reads "lead: fable · effort
    // resolves at claim".
    model: "fable",
    model_source: "schedule_pin",
    lead_config: LEAD_CONFIG_NO_ROWS,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/26",
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // Not claimed yet, so no credential was spent — both null (PRD #111 M1).
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: null,
    started_at: null,
    finished_at: null,
    // PRD #1189: a queued run is a non-terminal timed kind, so it is extendable (the column is
    // inert until it runs). Seed the extension fields so the mock extend path succeeds instead of
    // reading a missing cap as 0 (disabled) and returning a spurious 409.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    created_at: minsAgo(1),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // PRD #411: an issue-LESS run (kind "task", from `uzi handoff`) so the muted
    // kind chip renders in place of a "#<iid>" in mock mode, and the M4 tests have a
    // positive fixture for the issue-less branch. issue_iid + issue_web_url are null.
    id: "run-task-handoff",
    repo_id: "repo-uzi",
    issue_iid: null,
    issue_title: "Wire up worker heartbeat retry backoff",
    issue_description: "A handoff task run — repo + branch, no forge issue.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    // PRD #411: this issue-less task run is flagged stuck (health below) so it also
    // surfaces in the board needs-attention strip, exercising the kind-chip branch there.
    kind: "task",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/handoff-heartbeat",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "looping",
    health_reason: "No output for several minutes.",
    health_since: minsAgo(2),
    plan_md: null,
    // PRD #362: the run-summary card's intent-only shape. This running run carries an
    // intent but no plan summary (summary_plan/summary_deltas absent), so RunSummary
    // renders the "What this run will implement" section alone — no plan label, no
    // deltas list.
    summary_intent:
      "Make the worker heartbeat retry with exponential backoff so a brief api blip doesn't tear down an otherwise-healthy run.",
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(3),
    started_at: minsAgo(3),
    finished_at: null,
    created_at: minsAgo(3),
    updated_at: minsAgo(2),
  },
  {
    harness_decision: null,
    // PRD #700 M6: an mr_rework run, the "reworking" branch of the MR-review
    // watcher. It is issue-LESS — CreateAutoMRReworkRun leaves issue_iid NULL and
    // carries the human summary in issue_title/issue_description — so RunIssueRef
    // takes its issue-less branch and renders the "MR rework" kind chip (not a
    // forge #anchor). It folds the fixes onto the EXISTING branch and MR rather than
    // opening a new one, hence branch/mr_iid/mr_state are populated and status is
    // running. The per-MR cap is NOT a run status; a capped MR surfaces on the run view's
    // "cycles used · stopped" line (run-rework-capped, PRD #1202).
    id: "run-mr-rework",
    repo_id: "repo-uzi",
    issue_iid: null,
    issue_title: "MR review watcher: auto-rework review comments until merge",
    issue_description: "See prds/700-mr-review-watcher.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "mr_rework",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: "agent/issue-700",
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: true,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-700",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/merge_requests/57",
    issue_web_url: null,
    mr_iid: 57,
    mr_state: "opened",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-personal",
    anthropic_secret_label: "personal",
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(2),
    started_at: minsAgo(2),
    finished_at: null,
    created_at: minsAgo(2),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // PRD #320 M6 demo: a DEMOTED background run — a self_improve sweep yielding to
    // interactive work while it waits, so its "Deprioritized" pill and the owner's
    // Expedite control are visible on /runs in mock mode. Owned by the session (absent
    // from mockOtherRunOwners), so the action renders.
    id: "run-selfimprove-demoted",
    repo_id: "repo-uzi",
    issue_iid: null,
    issue_title: "Self-improve sweep: prune flaky tests",
    issue_description: "A background self-improvement run, deprioritized behind interactive work.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "self_improve",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "queued",
    priority: "background",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: true,
    plan_cross_check_required: false,
    worker_id: null,
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: null,
    started_at: null,
    finished_at: null,
    created_at: minsAgo(6),
    updated_at: minsAgo(4),
  },
  {
    // Creation-time overflow into Claude, before claim binds an Anthropic token.
    // Current gauges/settings may differ from this historical comparison.
    harness_decision: {
      preferred: "codex", chosen: "claude", reason: "overflow",
      preferred_score: 0, other_score: 65,
      preferred_measured: 37.5, other_measured: 65,
      preferred_held: true, other_held: false,
      preferred_weekly_reset_at: null, other_weekly_reset_at: null,
    },
    // PRD #320 M6 demo: an EXPEDITED interactive run the owner bumped to the front, so
    // its "Expedited" pill and the "Undo" control render. Owned by the session.
    id: "run-expedited",
    repo_id: "repo-uzi",
    issue_iid: 41,
    issue_title: "Hotfix: board card CI badge flickers on refetch",
    issue_description: "Bumped to the front of the queue by its owner.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "queued",
    priority: "expedited",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: null,
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/41",
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: null,
    started_at: null,
    finished_at: null,
    created_at: minsAgo(2),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // A repo-less judge meta-run (PRD #239 Decision 4). It is NON-terminal on
    // purpose: it exists so the Runs-badge parity test can prove the count EXCLUDES
    // kind "judge" — a judge run that could not be counted would pin nothing. It is
    // also why the mock listRuns filters kind "judge" (as the real ListRunsForUser
    // does), so this fixture never leaks onto the /runs page it must stay off.
    id: "run-judge-meta",
    repo_id: null,
    issue_iid: null,
    issue_title: "Judge meta-run (excluded from Runs count)",
    issue_description: "A repo-less judge run — off the /runs page and the Runs badge.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "judge",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(4),
    started_at: minsAgo(4),
    finished_at: null,
    created_at: minsAgo(5),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // PRD #4123 example 1: a RUNNING run on a pooled token ("nearly-spent", worker on auto)
    // whose weekly reading (88%, matching mockMyTokenRateLimits) is inside the default 15-point
    // warning margin. The owner's other token "ultra-key" has headroom but is not pooled, so the
    // server's block is warning tier with "pool it" and "switch this run" fixes. It shows the
    // early banner on the run page and a `limit` item on the Overview decision card; margin 0
    // (Settings → Run defaults) hides both.
    id: "run-weekly-near",
    repo_id: "repo-uzi",
    issue_iid: 63,
    issue_title: "Batch the forge label sync",
    issue_description: "Sync board labels in one forge call per repo instead of one per issue.",
    harness: "claude",
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-63",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-low",
    anthropic_secret_label: "nearly-spent",
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: 12,
    wait_on_limit: true,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    weekly_limit: {
      credential_label: "nearly-spent",
      credential_key: "anthropic:sec-low",
      harness: "claude",
      pct: 88,
      effective_limit: 100,
      resets_at: minsAhead(24 * 60),
      tier: "warning",
      reason: "headroom_outside_pool",
      alternative_label: "ultra-key",
      fix: [
        { kind: "pool_on", target_id: "sec-seven-only", target_label: "ultra-key", command: "uzi token pool --on --kind anthropic -- ultra-key" },
        { kind: "set_token", target_id: "sec-seven-only", target_label: "ultra-key", command: "uzi run set-token run-weekly-near -- ultra-key" },
      ],
      future_runs: [],
      wait: "waits",
    },
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(40),
    started_at: minsAgo(40),
    finished_at: null,
    created_at: minsAgo(42),
    updated_at: minsAgo(1),
  },
  {
    // Automatic default with both accounts qualified: Claude's weekly allowance resets sooner.
    harness_decision: {
      preferred: "claude", chosen: "claude", reason: "auto_soonest_reset",
      preferred_score: 80, other_score: 70,
      preferred_measured: 80, other_measured: 70,
      preferred_held: false, other_held: false,
      preferred_weekly_reset_at: minsAhead(2 * 24 * 60),
      other_weekly_reset_at: minsAhead(5 * 24 * 60),
    },
    id: LIVE_RUN_ID,
    repo_id: "repo-uzi",
    issue_iid: 24,
    issue_title: "Worker heartbeat metrics endpoint",
    issue_description: "Expose worker heartbeat freshness as a metrics endpoint. See prds/13-worker-metrics.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    // NB: run-live is overloaded as the live-stream + milestone-progress demo (frozen
    // milestones below, advanced by engine.ts), so it does NOT carry is_planning here —
    // a planning run is pre-approval and has no frozen milestones. The planning badge is
    // demonstrated on the milestone-free board card projection for iid 24 (see latestRun
    // above), the primary surface for the phase (issue #321). List/pill rendering of the
    // phase is covered by the ui.test.tsx / runBadge.test.ts unit tests.
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-24",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/24",
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: a milestone-structured run mid-flight. The live sim (engine.ts) advances
    // these alongside iteration_count, so the checklist and the M{done}/{total} badge move.
    milestones: HEARTBEAT_MILESTONES,
    milestones_completed: ["hb-1"],
    milestones_in_progress: ["hb-2"],
    milestones_candidate: null,
    // PRD #1064 M3: the server-derived "now" line the board card and runs-list row read
    // directly (the run view instead derives its own from the live frames). engine.ts
    // advances this alongside the milestone transitions and nulls it on completion, so
    // the line is demonstrable in mock mode without a stack.
    current_activity: {
      agent: "coder",
      agent_label: "Expose heartbeat freshness gauge",
      tool: "Edit",
      detail: "api/internal/handler/metrics.go",
      at: secsAgo(40),
      seq: 12,
    },
    budget_max_iterations: 12,
    budget_wall_seconds: 7200,
    // PRD #1189: the budget wire contract. This healthy running run shows `1m / 2h` in the
    // header elapsed (used aged off deadline_at); no extension yet, a 16h per-extension cap.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: 7200,
    budget_used_seconds: 60,
    // PRD #1170: a running run with a frozen wall-clock budget carries a server-computed
    // deadline (started_at + budget). ~2h out here (started 1m ago, 7200s budget). The
    // near-timeout badge counts down to it once the run is flagged; this run is healthy,
    // so no countdown renders, but the field rides the wire like the real DTO.
    deadline_at: minsAhead(119),
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    // M5: the headline case, and D20's own example — `console-key — auto, 62% headroom`.
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: 62,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(1),
    started_at: minsAgo(1),
    finished_at: null,
    created_at: minsAgo(2),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // run-awaiting is parked at the plan gate (PRD #12): it drives the board's
    // attention strip + loud card and renders the run view's plan-approval panel.
    id: "run-awaiting",
    repo_id: "repo-uzi",
    issue_iid: 21,
    issue_title: "Plan-approval notifications via email",
    issue_description: "Notify a run's owner when their plan is parked awaiting approval. See prds/9-approval-notify.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "awaiting_approval",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: true,
    plan_cross_check_gate_reason: "revise",
    plan_cross_check_summary: {
      round: 1, verdict: "revise", reason_class: "revise",
      findings: { summary: "## Checker findings\n\nKeep notification delivery idempotent.", items: [
        { file: "api/internal/notifier", severity: "warning", summary: "Avoid duplicate emails.", rationale: "A parked run may replay its approval transition." },
      ] },
      checker_run_id: null, checker_model: "gpt-6.1-sol", checker_effort: "high", checker_model_source: null, checker_effort_source: null,
      usage: { input_tokens: 300, output_tokens: 200, cache_read_tokens: 600, cache_creation_tokens: 100, cost_usd: 0.00291, cost_status: "metered" },
      historical: false,
    },
    worker_id: "w-laptop",
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    // PRD #411: a real forge issue URL so the board needs-attention strip's forge-link
    // branch (this awaiting_approval run) renders under VITE_UZI_MOCK=1.
    issue_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/21",
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    // PRD #362: the run-summary card's at-the-gate shape. This awaiting_approval run
    // carries intent + plan + deltas, so RunSummary renders the "Proposed plan" label
    // (status === "awaiting_approval") and a populated deltas list — the card is
    // otherwise unreachable in mock mode (RunView returns null with all three absent).
    summary_intent:
      "Notify a run's owner by email the moment their plan parks awaiting approval, so a gated run isn't left waiting on someone who never checks the board.",
    summary_plan:
      "Add an email notifier that fires on the queued → awaiting_approval transition, templated from the run's issue and proposed plan, gated behind a per-user opt-in and the admin SMTP settings. It hangs off the run state machine's existing approval hook and is covered by a unit test for the parked transition.",
    summary_deltas: [
      {
        kind: "added",
        text: "A per-user opt-in toggle — the original ask assumed email was always on, but owners share a board and not everyone wants the mail.",
      },
      {
        kind: "changed",
        text: "Fires on the parked transition via the existing state-machine hook rather than a new poller, reusing the approval path already in place.",
      },
      {
        kind: "dropped",
        text: "Deferred the Slack and webhook channels the issue mentioned in passing to a follow-up; this run ships email only.",
      },
    ],
    // PRD #37: this repo shipped .claude/agents/, so the plan gate shows State A
    // (repo agents detected, default source).
    repo_agents: [
      { name: "coder", description: "Implements features, fixes bugs, refactors code." },
      { name: "reviewer", description: "Reviews code changes for correctness and edge cases." },
      { name: "tester", description: "Exercises changes against representative inputs." },
      { name: "auditor", description: "Audits code for security vulnerabilities." },
      { name: "documenter", description: "Updates documentation only." },
      { name: "spec-keeper", description: "Keeps specs/ in sync with implementation." },
      { name: "fact-checker", description: "Adversarially verifies factual claims." },
      { name: "web-ux", description: "Validates web interfaces in a real browser." },
    ],
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: at the plan gate the milestones are NOT frozen yet — the candidate list
    // is what the panel surfaces (PRE-APPROVAL). milestones stays null so the badge and
    // checklist stay hidden until approval freezes the list.
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: APPROVAL_NOTIFY_CANDIDATES,
    // PRD #84 M4 4d: plan-time inference tagged this run as needing docker, so the plan
    // gate's readiness summary renders. Its assigned worker (w-laptop, external) advertises
    // NO capabilities, so `docker` shows UNMET (warn badge + remediation + the "run without
    // it" override) — the docker-blocked scenario. required_tools are display-only ("will be
    // provisioned"); size_class is the advisory estimate.
    required_capabilities: ["docker"],
    required_tools: ["node", "go"],
    size_class: "m",
    budget_max_iterations: 8,
    budget_wall_seconds: 5400,
    // PRD #1189: budget_total_seconds is null off `running` (a gated run has no live
    // deadline); the extension columns still ride the wire.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 540,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    // M5: an ordinary default, for contrast with the fallback above.
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(9),
    started_at: minsAgo(9),
    finished_at: null,
    created_at: minsAgo(10),
    updated_at: minsAgo(6),
  },
  {
    harness_decision: null,
    // run-seeded (PRD #209 M5): a run created WITH a user-authored plan (plan_source
    // "seeded"). It skips the Phase-1 planning turn and the approval gate, so it NEVER
    // enters awaiting_approval and PlanPanel never renders — SeededPlanPanel is the only
    // surface for its plan_md, which is otherwise unreachable on the run page. It also
    // exercises item 2: agent_source is "repo" from creation while repo_agents is still
    // null (the worker has not reported the clone's .claude/agents/ yet), which is the
    // roster-pending state AgentRosterSummary must show instead of an asserted empty
    // roster. Reachable at /runs/run-seeded.
    id: "run-seeded",
    repo_id: "repo-uzi",
    issue_iid: 34,
    issue_title: "Add a --since filter to `uzi run list`",
    issue_description:
      "Filter the runs list by age. Started from a plan authored locally in Claude Code (--plan-file).",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-34",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SEEDED_PLAN(),
    // The load-bearing field for M5: the run view keys the seeded-plan surface on this.
    plan_source: "seeded",
    // Repo source chosen at create time, but the clone's roster has not been reported
    // yet — the roster-pending state (PRD #209 M5 item 2).
    repo_agents: null,
    agent_source: "repo",
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(4),
    started_at: minsAgo(4),
    finished_at: null,
    created_at: minsAgo(5),
    updated_at: minsAgo(1),
  },
  {
    harness_decision: null,
    // run-unreadable-question is parked on a clarification question whose payload the
    // UI CANNOT render (PRD #88): the `question` message carries no `question_id`.
    //
    // It exists because the empty state was inferred from code and could not be produced
    // by the demo — which is the D-N complaint one surface over: a state nothing can
    // reach is a state nobody has looked at, and it is the state a user meets when a
    // worker is mid-rollout or a payload is truncated. The run cannot be answered (the
    // api rejects an answer that names no question) so the panel must say so rather than
    // rendering nothing until the 24h deadline fails the run.
    id: "run-unreadable-question",
    repo_id: "repo-uzi",
    issue_iid: 33,
    issue_title: "Cache the forge issue list between polls",
    issue_description: "Reduce forge calls on the board poll. See prds/33-issue-cache.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "awaiting_input",
    requeue_count: 0,
    iteration_count: 1,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    // PRD #35: this run is parked on a QUESTION, not on a usage limit. The two parks
    // are independent, so a clarification park carries no limit state at all.
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    plan_md: null,
    repo_agents: null,
    agent_source: "own",
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: a milestone-structured run parked on a clarification question, so the
    // checklist shows mid-flight progress next to the "needs your answer" park.
    milestones: [
      { id: "cache-1", title: "Add an in-memory issue cache keyed by repo + poll cursor" },
      { id: "cache-2", title: "Invalidate on the board webhook" },
      { id: "cache-3", title: "Expose a cache-hit metric" },
    ],
    milestones_completed: ["cache-1"],
    milestones_in_progress: ["cache-2"],
    milestones_candidate: null,
    budget_max_iterations: 6,
    budget_wall_seconds: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    claimed_at: minsAgo(20),
    started_at: minsAgo(20),
    finished_at: null,
    created_at: minsAgo(21),
    updated_at: minsAgo(14),
  },
  {
    harness_decision: null,
    // run-awaiting-followup is parked on a follow-up (PRD #517): the interactive run
    // finished the turn it was steered to and stopped to wait for its owner's NEXT
    // follow-up, holding its worker slot open the whole time. It is the ONLY
    // awaiting_followup fixture, so it is what makes the follow-up park reachable under
    // VITE_UZI_MOCK=1 — the board's follow-up attention strip, the run view's park
    // announcement, and SteerQueueCard's "Routed — resumes the run" chip render
    // nowhere without it.
    id: "run-awaiting-followup",
    repo_id: "repo-uzi",
    issue_iid: 25,
    issue_title: "Debounce the board poll while a drag is in flight",
    issue_description: "See prds/25-board-drag-poll.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "awaiting_followup",
    // Parked 1h12m ago: the Progress cell reads `waits on you · follow-up · 1h 12m` (#2836).
    status_since: minsAgo(72),
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: false,
    plan_cross_check_required: false,
    // The park holds its worker slot, so it still names a live worker (like the
    // awaiting_input sibling).
    worker_id: "w-laptop",
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/25",
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    // The server CLEARS health on park entry (a data.test.ts invariant pins this for
    // parked runs).
    health: "ok",
    health_reason: null,
    health_since: null,
    // PRD #517: a follow-up park is independent of the usage-limit park, so it carries
    // no limit state at all — same as the awaiting_input sibling.
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    plan_md: null,
    repo_agents: null,
    agent_source: "own",
    agent_exclusions: null,
    own_agents: null,
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: null,
    budget_max_iterations: 6,
    budget_wall_seconds: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    claimed_at: minsAgo(18),
    started_at: minsAgo(18),
    finished_at: null,
    created_at: minsAgo(19),
    updated_at: minsAgo(3),
  },
  {
    harness_decision: null,
    id: "run-done",
    // PRD #4416 M2: the variables its claim delivered (names, scope and the secret flag; never a value).
    injected_env: [
      { name: "DATABASE_URL", scope: "repo", secret: true },
      { name: "LOG_LEVEL", scope: "user", secret: false },
    ],
    repo_id: "repo-uzi",
    issue_iid: 18,
    issue_title: "Run view: fold tool results under their calls",
    issue_description: "See prds/11-run-view-ux.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    // PRD #1230 M4: unverified maintainer criteria published non-closing; every other mock run omits the field.
    completion_pending: {
      version: 1,
      contract_revision: 1,
      criteria: [{
        criterion_id: "c7", milestone_id: "m2", kind: "maintainer",
        text: "Release notes are approved by the maintainer.",
        reason: "Only a maintainer can approve the wording.",
        conditions: ["Release manager sign-off recorded"],
        verification_steps: ["Read the published release notes"],
        authorization_revision: 1, status: "unverified",
      }],
    },
    // PRD #1230 D5: a detector's drift record (owner-only); every other mock run omits the field.
    semantic_drift: {
      observations: [{
        phase: "publication", pushed_sha: "0123456789abcdef0123456789abcdef01234567",
        observed_at: minsAgo(5),
        issue: { source_id: "issue:18", frozen_hash: "a".repeat(64), observed_hash: "b".repeat(64), outcome: "changed" },
        prds: [{ source_id: "prd:prds/11-run-view-ux.md", frozen_hash: "c".repeat(64), outcome: "unknown", reason: "missing",
          ref: "0123456789abcdef0123456789abcdef01234567" }],
        links_added: [], links_removed: [],
      }],
      dropped: 0,
      contradiction: true,
    },
    status: "completed",
    requeue_count: 0,
    iteration_count: 2,
    auto_approve: true,
    plan_cross_check_required: true,
    plan_cross_check_summary: {
      round: 1, verdict: "approve", reason_class: "approve",
      findings: { summary: "## Earlier-plan checker findings\n\nThe earlier candidate covered the happy path.", items: null },
      checker_run_id: null, checker_model: "gpt-5.4", checker_effort: "medium", checker_model_source: null, checker_effort_source: null, usage: null, historical: true,
    },
    worker_id: "w-laptop",
    branch: "agent/issue-18",
    // PRD #300: a completed run whose schedule froze a per-run model, so the
    // run-detail header lead chip is exercisable in mock mode (the rest stay
    // null = inherited the owner's Worker default). PRD #3244 rule 3: claimed with no
    // recorded rows, so the chip reads "lead: not recorded" beside the schedule pin.
    model: "fable",
    model_source: "schedule_pin",
    lead_config: LEAD_CONFIG_NO_ROWS,
    override_subagent_model: true,
    forge_type: "gitlab",
    mr_web_url: "https://gitlab.example.com/myorg/uzi/-/merge_requests/42",
    issue_web_url: null,
    mr_iid: 42,
    mr_state: "merged",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: a COMPLETED milestone run — every milestone reported complete, so the
    // checklist reads M4/4 and the badge is a full count.
    milestones: [
      { id: "fold-1", title: "Group tool_result under its originating tool_use" },
      { id: "fold-2", title: "Collapse long results behind a disclosure" },
      { id: "fold-3", title: "Keep the running/live tail expanded" },
      { id: "fold-4", title: "Add a per-phase token line" },
    ],
    milestones_completed: ["fold-1", "fold-2", "fold-3", "fold-4"],
    milestones_in_progress: [],
    milestones_candidate: null,
    budget_max_iterations: 10,
    budget_wall_seconds: 7200,
    // PRD #1189: terminal run — budget_total_seconds null (no live deadline); used is the
    // final active span, and the extension columns ride the wire.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 13140,
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    // M5: D10's best-of-pool. Every pooled token was under the floor and the emptiest was
    // spent anyway — the run worked, and the pool is nearly exhausted.
    anthropic_select_reason: "best_of_pool",
    anthropic_headroom_pct: 8,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(220),
    started_at: minsAgo(219),
    finished_at: minsAgo(184),
    created_at: minsAgo(225),
    updated_at: minsAgo(184),
  },
  {
    harness_decision: null,
    // run-ci-halted (PRD #1650 D3a): a COMPLETED issue run whose MR is still open and whose
    // branch pipeline is red after automatic CI fixing gave up. It is issue 22's latest run
    // on the board, because the server reads the halt through the latest run's branch
    // (ci_autofix_attempts joined on repo + latest_run.branch); a halted card with no
    // latest run is a state the real board cannot produce.
    id: "run-ci-halted",
    repo_id: "repo-uzi",
    issue_iid: 22,
    issue_title: "Per-run cost budget with hard stop",
    issue_description: "See prds/22-run-cost-budget.md.",
    harness: "claude",
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "completed",
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: true,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-22",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: "https://gitlab.example.com/myorg/uzi/-/merge_requests/47",
    issue_web_url: null,
    mr_iid: 47,
    mr_state: "opened",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    budget_max_iterations: 10,
    budget_wall_seconds: 7200,
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 4020,
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(1750),
    started_at: minsAgo(1749),
    finished_at: minsAgo(1682),
    created_at: minsAgo(1752),
    updated_at: minsAgo(1682),
  },
  {
    harness_decision: null,
    // run-rework-capped (PRD #1202): a COMPLETED issue run whose MR is still OPEN and whose
    // AUTOMATIC rework loop has hit its cap (5 of 5 cycles). It exercises the run view's
    // past-cap panel: the "Automatic rework: 5 of 5 cycles used · stopped" line and the
    // on-demand "Rework now" affordance the owner uses to keep iterating past the cap.
    // It is also the default scenario's ONE Codex run (PRD #1653 M4), so the run list and
    // this run's page show the OpenAI harness chip among Claude runs; the codex-only
    // scenario still flips every run (harnessOverlay).
    id: "run-rework-capped",
    repo_id: "repo-uzi",
    issue_iid: 61,
    issue_title: "Board: virtualize the card list for very large boards",
    issue_description: "See prds/61-board-virtualization.md.",
    harness: "codex",
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "completed",
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: true,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-61",
    model: null,
    // PRD #3244 rule 4, observed side: Codex was sent no effort ("runtime default") and reported
    // its thread's configured effort, so the chip reads "runtime default: high".
    lead_config: LEAD_CONFIG_CODEX_OBSERVED,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: "https://gitlab.example.com/myorg/uzi/-/merge_requests/61",
    issue_web_url: null,
    mr_iid: 61,
    mr_state: "opened",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    // PRD #1202 D11: the owner-only automatic-rework guard readings. The automatic loop
    // spent all 5 of its 5 allowed cycles, so the past-cap line reads "· stopped".
    mr_rework_auto_cycles: 5,
    mr_rework_auto_cap: 5,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: null,
    budget_max_iterations: 10,
    budget_wall_seconds: 7200,
    // PRD #1189: terminal — no live deadline, so budget_total_seconds is null.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 8340,
    // A Codex run spends no Anthropic token, so no Anthropic credential is recorded.
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    // Issue #3719: created under codex_account_mode "auto" with every pooled login low on
    // headroom, so it bound the pooled `team-codex` as best of pool. The run page's
    // credential chip shows the reason, and links to Settings because it is worth reading.
    codex_secret_id: "sec-codex-team",
    codex_secret_label: "team-codex",
    codex_select_reason: "best_of_pool",
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(140),
    started_at: minsAgo(139),
    finished_at: minsAgo(96),
    created_at: minsAgo(145),
    updated_at: minsAgo(96),
  },
  {
    harness_decision: null,
    // run-report-only: a COMPLETED issue run that intentionally opened NO merge request
    // (issue #279). Its deliverable is report_md — the lead's server-scrubbed findings —
    // not a code change, so branch and mr_iid are null. This is the fixture that exercises
    // the "report only" hero chip, the RunCompletedLine deliverable clause, and the
    // Findings panel. report_md is UNTRUSTED text rendered as escaped plain text, so the
    // fixture leans on ordinary prose; the injection-payload case is a unit test, not a
    // hostile demo fixture.
    id: "run-report-only",
    repo_id: "repo-uzi",
    issue_iid: 44,
    issue_title: "Audit: are any queries missing the tenant scope?",
    issue_description: "Investigate and report; no code change expected.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    report_only: true,
    report_md:
      "Reviewed all 63 queries in queries/*.sql. Every tenant-scoped read filters on " +
      "owner_id or joins through a row that does; no unscoped read reaches a tenant table.\n\n" +
      "Two admin-only reports (AdminListRuns, admin rate-limits) read across tenants by " +
      "design and are gated at the handler. No code change required.",
    status: "completed",
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: null,
    budget_max_iterations: null,
    budget_wall_seconds: null,
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    anthropic_select_reason: "pinned",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(70),
    started_at: minsAgo(69),
    finished_at: minsAgo(58),
    created_at: minsAgo(75),
    updated_at: minsAgo(58),
  },
  {
    harness_decision: null,
    // run-unjudged: the NEVER-JUDGED fixture (PRD #119 follow-up). Terminal and
    // judge-eligible (kind "issue"), with NO seeded review and NO entry in
    // mockPendingJudges — the only combination that renders the run-review panel's
    // untouched empty state, "This run hasn't been judged yet.", beside an ENABLED
    // Run judge button.
    //
    // 🔴 IT EXISTS BECAUSE #119 CONSUMED THE FIXTURE THAT USED TO REACH IT. pool-tuning run
    // was the one terminal run with no review, and giving it a scheduled auto-judge
    // left run-done (review, settled), closed-MR run (review + running) and pool-tuning run
    // (no review + scheduled) — three of the panel's four states, with the fourth, the
    // control state the PRD promises is UNCHANGED, unreachable in the browser. The
    // regression is invisible to the suite, which mounts JudgePanel against stubbed
    // responses and never asks whether mock mode can still show the state.
    // Do not give this run a review or a pending judge; that is its whole job.
    //
    // The story is a run whose owner had the judge switched off when it finished: a
    // clean merged issue run, the ordinary shape, so the demo's enabled button sits
    // under a settled panel rather than a failure.
    id: "run-unjudged",
    repo_id: "repo-uzi",
    issue_iid: 15,
    issue_title: "Encrypt per-user Anthropic tokens at rest",
    issue_description: "See prds/15-token-encryption.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "completed",
    requeue_count: 0,
    iteration_count: 1,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-15",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: "https://gitlab.example.com/myorg/uzi/-/merge_requests/39",
    issue_web_url: null,
    mr_iid: 39,
    mr_state: "merged",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "default",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(515),
    // A resumed run: started_at was reset by a limit resume, first_started_at never is, so
    // the duration displays read the whole run (44m), not just the last leg (10m).
    first_started_at: minsAgo(514),
    started_at: minsAgo(480),
    finished_at: minsAgo(470),
    created_at: minsAgo(520),
    updated_at: minsAgo(470),
  },
  {
    harness_decision: null,
    // closed-MR run: a completed run whose MR was later closed unmerged (PRD #24). It
    // renders the muted, struck-through "!8 closed" chip in the runs list, the
    // dashboard, and on its board card.
    id: "c57b3989-105a-4e08-bf74-77ebc28e5a02",
    repo_id: "repo-uzi",
    issue_iid: 12,
    issue_title: "Retry the flaky worker heartbeat probe",
    issue_description: "See prds/12-board-run-lifecycle.md.",
    harness: "codex", // Legacy worker row: tokens recorded without a cost estimate.
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "completed",
    requeue_count: 0,
    iteration_count: 1,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-12",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: 8,
    mr_state: "closed",
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: SAMPLE_PLAN(),
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // The DELETED-token shape (PRD #111 M1): the FK nulled the id, the label
    // snapshot survived. This is the case the mock exists to make browsable —
    // the run still names the account it billed after the token is gone.
    anthropic_secret_id: null,
    anthropic_secret_label: "retired-key",
    // M5: a mode on a DELETED credential. The two are independent fields, so the chip
    // has to say both things at once.
    anthropic_select_reason: "pinned",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(305),
    started_at: minsAgo(304),
    finished_at: minsAgo(120),
    created_at: minsAgo(306),
    updated_at: minsAgo(120),
  },
  {
    harness_decision: null,
    id: "c57b3989-105a-4e08-bf74-77ebc28e5a01",
    // Committed recovery work is retained for manual landing in the normal demo.
    landing_state: "needs_landing",
    usage_estimated_tail: demoTailEstimated,
    repo_id: "repo-atlas",
    issue_iid: 7,
    issue_title: "Postgres connection pool tuning",
    issue_description: "See prds/3-pool-tuning.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "failed",
    requeue_count: 1,
    iteration_count: 4,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-ci",
    branch: "agent/issue-7",
    model: null,
    // PRD #3244 rule 4: a default-model Claude run (model null) whose claim fixed opus / medium.
    lead_config: LEAD_CONFIG_OPUS_MEDIUM,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: "run timed out after 2h0m0s (RUN_TIMEOUT)",
    // PRD #1867: a promoted salvage, so mock mode shows the Salvage panel's saved state
    // with the fetch command. The ref names this run's own id (the server builds it from the
    // run's UUID), because the panel shows the ref and the command
    // only for refs/uzi-salvage/<this run's id>.
    salvage_state: "promoted",
    salvage_ref: "refs/uzi-salvage/c57b3989-105a-4e08-bf74-77ebc28e5a01",
    salvage_tip: "9c41e07b2d5a8f3e61b0c7d94a2e5f18b3c6d0a7",
    salvage_expires_at: minsAhead(60 * 24 * 13),
    salvage_last_error: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: a run that FAILED mid-milestone — two done, one still in progress when
    // it timed out, so the checklist shows the incomplete state a failure leaves behind.
    milestones: [
      { id: "pool-1", title: "Add pool size + timeout config" },
      { id: "pool-2", title: "Wire pgxpool with the new limits" },
      { id: "pool-3", title: "Add a saturation metric" },
      { id: "pool-4", title: "Load-test and tune the defaults" },
    ],
    milestones_completed: ["pool-1", "pool-2"],
    milestones_in_progress: ["pool-3"],
    milestones_candidate: null,
    budget_max_iterations: 4,
    budget_wall_seconds: 7200,
    // PRD #1189: terminal (timed out) — budget_total_seconds null; used ran up to the budget.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 7200,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    // M5: the judge lane's own mode. Rendered `judge binding` and NOT `pinned`, which
    // would send a user to Settings → Workers for a binding that does not exist.
    anthropic_select_reason: "judge",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: daysAgo(1.2),
    started_at: daysAgo(1.2),
    finished_at: daysAgo(1.1),
    created_at: daysAgo(1.3),
    updated_at: daysAgo(1.1),
  },
  {
    harness_decision: null,
    // PRD #377 M2: a GitHub run whose branch touched .github/workflows/** — the bot's
    // repo-only PAT can't push workflow files, so uzi fails the run early with a typed
    // reason and PRESERVES the agent's diff (preserved_patch) for a human to land as a PR.
    // The diff is an in-memory synthetic string, NOT a real workflow file.
    id: "c57b3989-105a-4e08-bf74-77ebc28e5a03",
    repo_id: "repo-atlas",
    issue_iid: 9,
    issue_title: "Add a main-branch guard workflow",
    issue_description: "See prds/9-main-guard.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "failed",
    requeue_count: 0,
    iteration_count: 2,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-ci",
    branch: "agent/issue-9",
    model: null,
    override_subagent_model: false,
    forge_type: "github",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason:
      "The agent's change is valid but touches .github/workflows/main-guard.yml, which " +
      "uzi's bot token can't push (it is scoped to `repo`, not `workflow`, by design). " +
      "Land the preserved diff below as a human PR; see docs/github-bot-setup.md.",
    // PRD #1867: a salvage that gave up after its retry cap, carrying the bounded,
    // server-scrubbed forge error the panel shows as plain text.
    salvage_state: "failed",
    salvage_ref: null,
    salvage_tip: null,
    salvage_expires_at: null,
    salvage_last_error: "forge returned 503 Service Unavailable while creating the ref",
    preserved_patch:
      "diff --git a/.github/workflows/main-guard.yml b/.github/workflows/main-guard.yml\n" +
      "new file mode 100644\n" +
      "index 0000000..a1b2c3d\n" +
      "--- /dev/null\n" +
      "+++ b/.github/workflows/main-guard.yml\n" +
      "@@ -0,0 +1,12 @@\n" +
      "+name: main-guard\n" +
      "+on:\n" +
      "+  pull_request:\n" +
      "+    branches: [main]\n" +
      "+jobs:\n" +
      "+  guard:\n" +
      "+    runs-on: ubuntu-latest\n" +
      "+    steps:\n" +
      "+      - uses: actions/checkout@v4\n" +
      "+      - name: Block direct pushes\n" +
      "+        run: ./scripts/assert-not-direct-push.sh\n",
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: null,
    budget_max_iterations: 4,
    budget_wall_seconds: 7200,
    // PRD #1189: terminal (workflow-scope failure) — no live deadline, so total is null.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 5400,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "pinned",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: daysAgo(0.6),
    started_at: daysAgo(0.6),
    finished_at: daysAgo(0.55),
    created_at: daysAgo(0.62),
    updated_at: daysAgo(0.55),
  },
  {
    harness_decision: null,
    id: "run-cancelled",
    usage_estimated_tail: demoTailUnpriced,
    repo_id: "repo-atlas",
    issue_iid: 5,
    issue_title: "Healthcheck should ping the DB pool",
    issue_description: "See prds/2-health.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "cancelled",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: null,
    branch: null,
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: "cancelled",
    stop_reason: "wrong branch, restarting",
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    // M5: the FALLBACK state, and the mock's most important credential row. The worker
    // is set to auto and the run spent the default anyway because no pooled token had a
    // fresh reading — the one case where the user's configuration and what actually
    // happened differ, and the only one a browser pass can judge the amber chip against.
    anthropic_select_reason: "pool_stale",
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: null,
    started_at: null,
    finished_at: daysAgo(3),
    created_at: daysAgo(3.1),
    updated_at: daysAgo(3),
  },
  {
    harness_decision: null,
    // PRD #35: a run PARKED on an Anthropic usage limit — the only fixture whose
    // status is `limit_wait`, so it is the only one that renders the warn pill, the
    // resume countdown, and the per-run toggle in its parked form.
    //
    // Its two timestamps are deliberately in the FUTURE and deliberately NOT equal.
    // Everything else in this file is `minsAgo`, and a countdown seeded in the past
    // renders "Resuming shortly" — which is a real state, but not the one anybody
    // opens this fixture to look at.
    //
    // 🔴 retry_not_before is EARLIER than limit_resets_at, and that is the whole
    // point of the pair. It is not an offset or a fudge: the stamp is pool-aware, so
    // an owner whose second credential still has headroom is promoted before the
    // dead credential's window rolls over. A fixture with retry_not_before >=
    // limit_resets_at would let a countdown wired to the wrong field look right.
    id: "run-limit-wait",
    repo_id: "repo-uzi",
    issue_iid: 23,
    issue_title: "Stream run logs to the CLI with backpressure",
    issue_description: "See prds/23-cli-log-stream.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "limit_wait",
    requeue_count: 0,
    // The park does NOT bump requeue_count (that counts worker deaths); the run has
    // been round twice, which is what makes the "attempt 2" clause render.
    iteration_count: 2,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-24",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    // 🔴 `ok`, NOT a flag, and this is a fixture assertion rather than a default. The
    // park query CLEARS the health columns on entry precisely because the health
    // detector's allowlist never revisits a parked run, so a flag live at park time
    // would freeze for the whole park. A fixture carrying `stalled` here would
    // reproduce the bug that clearing exists to prevent, and it would look plausible.
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-default",
    anthropic_secret_label: "default",
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: 3,
    wait_on_limit: true,
    limit_resets_at: minsAhead(154),
    retry_not_before: minsAhead(97),
    limit_wait_count: 2,
    rate_limit_type: "five_hour",
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(140),
    started_at: minsAgo(139),
    finished_at: null,
    created_at: minsAgo(141),
    updated_at: minsAgo(6),
  },
  {
    harness_decision: null,
    // PRD #35, second parked run: the DEGRADED countdown states, which the first
    // fixture cannot reach. Added because the browser validator had to override
    // Date.now() inside the page to see them at all, and a state reachable only by
    // patching the clock is one that regresses silently.
    //
    // Three things differ from run-limit-wait, each unlocking a branch:
    //   * retry_not_before is in the PAST → "Resuming shortly" instead of a countdown.
    //     Real, not a broken fixture: the promotion pass runs on a ticker, so an
    //     expired stamp means "waiting for the next sweep".
    //   * the window is seven_day and days out → exercises formatCountdown's "Nd Nh"
    //     arm and the long-horizon reset text, where the two fixtures' 5-hour and
    //     7-day framing must not be swapped.
    //   * limit_wait_count is 1 → the SUPPRESSED "attempt" clause, the opposite of
    //     the first fixture's "attempt 2".
    //
    // Note retry_not_before is EARLIER than limit_resets_at here too, and by six days
    // rather than an hour — the pool-aware promotion at its most visible, and the case
    // where the "sooner than…" explanation earns its place.
    id: "run-limit-wait-due",
    repo_id: "repo-atlas",
    issue_iid: 9,
    issue_title: "Cache the tenant lookup in the auth middleware",
    issue_description: "See prds/9-tenant-cache.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "limit_wait",
    requeue_count: 0,
    iteration_count: 1,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-ci",
    branch: "agent/issue-9",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: 1,
    wait_on_limit: true,
    limit_resets_at: minsAhead(6 * 24 * 60),
    retry_not_before: minsAgo(3),
    limit_wait_count: 1,
    rate_limit_type: "seven_day",
    // PRD #4123: a seven_day park gets the server's weekly-limit block. Warning tier: the
    // owner's other token has headroom but is outside the auto-select pool, so the fix is
    // pooling it; switching this run directly is offered too.
    weekly_limit: {
      credential_label: "console-key",
      credential_key: "anthropic:sec-console",
      harness: "claude",
      pct: 100,
      effective_limit: 100,
      resets_at: minsAhead(6 * 24 * 60),
      tier: "warning",
      reason: "headroom_outside_pool",
      alternative_label: "ultra-key",
      fix: [
        { kind: "pool_on", target_id: "sec-seven-only", target_label: "ultra-key", command: "uzi token pool --on --kind anthropic -- ultra-key" },
        { kind: "set_token", target_id: "sec-seven-only", target_label: "ultra-key", command: "uzi run set-token run-limit-wait-due -- ultra-key" },
      ],
      future_runs: [],
      wait: "waits",
    },
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(300),
    started_at: minsAgo(299),
    finished_at: null,
    created_at: minsAgo(301),
    updated_at: minsAgo(3),
  },
  {
    harness_decision: null,
    // Issue #754: an `auto`-lane run parked because the owner's Anthropic token pool
    // is genuinely EMPTY. It is NOT a usage-limit park, and the fixture asserts that
    // difference deliberately:
    //   * NO countdown timestamps — limit_resets_at AND retry_not_before are null,
    //     because a pool hold has no reset window. The PoolWaitPanel shows an
    //     elapsed-waiting only, never a "resumes in" clock.
    //   * rate_limit_type is null and limit_wait_count is 0 — none of the
    //     usage-limit vocabulary applies to this hold.
    //   * anthropic_select_reason "auto" and anthropic_secret_id null — the run is
    //     set to auto-select but the pool has nothing to hand it, which is the whole
    //     reason it is waiting.
    // It drives the "Resume now" control (POST /runs/{id}/resume-now); resuming it
    // moves it to `queued` (mockApi.resumeRunNow).
    id: "run-pool-wait",
    repo_id: "repo-uzi",
    issue_iid: 28,
    issue_title: "Backfill run credential history for the audit log",
    issue_description: "See prds/28-credential-audit-log.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "pool_wait",
    requeue_count: 0,
    iteration_count: 1,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-ci",
    branch: "agent/issue-28",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // Auto-select with an empty pool: there is no credential to name, which is why
    // the run is parked at all.
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: null,
    wait_on_limit: true,
    // No reset window and no retry clock — this is not a usage-limit park.
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(50),
    started_at: minsAgo(49),
    finished_at: null,
    created_at: minsAgo(52),
    updated_at: minsAgo(9),
  },
  {
    harness_decision: null,
    // PRD #1190: a run its OWNER paused — the only fixture whose status is `paused`, so
    // the only one that renders the `‖ paused` info pill, the conditional Resume header
    // action, the "· clock stopped" elapsed, and the PausedPanel. It parked after
    // milestone 3 of 6 (mock frame C): the three pause-request columns are NULL (a landed
    // pause has consumed them), checkpoint_tip_at is set (the checkpoint it parked on), and
    // updated_at is when it paused, which the elapsed and panel heading read.
    id: "run-paused",
    repo_id: "repo-uzi",
    issue_iid: 33,
    issue_title: "One triage row for Judge, run page and Findings",
    issue_description: "See prds/33-triage-row.md.",
    harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
    kind: "issue",
    title: null,
    resume_of_run_id: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    status: "paused",
    requeue_count: 0,
    iteration_count: 3,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w-laptop",
    branch: "agent/issue-33",
    model: null,
    override_subagent_model: false,
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    // `ok` and cleared, like the limit_wait fixture: SetRunPaused resets the health
    // columns on entry, and the health detector's allowlist never revisits a paused run.
    health: "ok",
    health_reason: null,
    health_since: null,
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // 3 of 6 milestones done — the mock frame C shape.
    milestones: [
      { id: "tr-1", title: "Define the shared TriageRow shape" },
      { id: "tr-2", title: "Fold the Judge backlog onto it" },
      { id: "tr-3", title: "Fold the run page recommendations onto it" },
      { id: "tr-4", title: "Fold the Findings list onto it" },
      { id: "tr-5", title: "Shared bucket/severity ladder" },
      { id: "tr-6", title: "One rendering, three mounts" },
    ],
    milestones_completed: ["tr-1", "tr-2", "tr-3"],
    milestones_in_progress: null,
    milestones_candidate: null,
    // A landed pause has consumed the request columns; the checkpoint it parked on stays.
    pause_requested: false,
    pause_requested_at: null,
    pause_mode: null,
    pause_after_count: null,
    checkpoint_tip_at: minsAgo(160),
    budget_max_iterations: 12,
    budget_wall_seconds: 28800,
    // PRD #1189: paused with an 8h budget, 3h42m used → 4h18m remains when resumed (mock frame
    // C). budget_total_seconds is null while paused (the deadline moves); the paused elapsed and
    // panel derive "remains when you resume" from wall + extension − used instead.
    budget_extension_seconds: 0,
    budget_extension_cap_seconds: 57600,
    budget_total_seconds: null,
    budget_used_seconds: 13320,
    anthropic_secret_id: "sec-console",
    anthropic_secret_label: "console-key",
    anthropic_select_reason: "auto",
    anthropic_headroom_pct: 44,
    wait_on_limit: true,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: minsAgo(222),
    started_at: minsAgo(222),
    finished_at: null,
    created_at: minsAgo(223),
    // Paused 2h40m ago: status_since, which the run-list elapsed and the panel heading read
    // (issue #1727). updated_at is later on purpose: an unrelated write after the pause moved
    // it, so reading updated_at as the pause instant would show "paused 20m" and the wrong time.
    status_since: minsAgo(160),
    updated_at: minsAgo(20),
  },
];

mockRuns.push({
  ...mockRuns.find((r) => r.id === "c57b3989-105a-4e08-bf74-77ebc28e5a01")!,
  id: "c57b3989-105a-4e08-bf74-77ebc28e5a04", issue_iid: 10,
  issue_title: "Refresh pool metrics after base update",
  issue_description: "", branch: "agent/issue-10",
  fail_origin: "base_diverged",
  failure_reason: "The base branch changed; start a fresh run.",
  salvage_state: null, salvage_ref: null, salvage_tip: null, salvage_expires_at: null,
  usage_estimated_tail: null,
});

// PRD #3257 M2: the judge-skipped fixture. A terminal Claude issue run with no review and no
// pending judge, paired with a mockJudgeSkips row, so /runs/run-judge-skipped shows the run-review
// panel's skip notice. Derived from run-unjudged (whose own job is the never-judged state and
// must stay skip-free) so every other field stays realistic.
mockRuns.push({
  ...mockRuns.find((r) => r.id === "run-unjudged")!,
  id: "run-judge-skipped", issue_iid: 21,
  issue_title: "Rotate worker registration tokens on a schedule",
  issue_description: "", branch: "agent/issue-21",
  mr_web_url: "https://gitlab.example.com/myorg/uzi/-/merge_requests/44", mr_iid: 44,
});

// Provider-source judge skips (#4322), each paired with a mockJudgeSkips row of the same id.
for (const [suffix, iid] of [["claude", 3722], ["codex", 3723], ["unusable", 3724], ["unmapped", 3725]] as const) {
  mockRuns.push({
    ...mockRuns.find((r) => r.id === "run-judge-skipped")!,
    id: `run-judge-skipped-provider-${suffix}`, issue_iid: iid,
    issue_title: `Judge skipped on a model provider (${suffix})`,
    branch: `agent/issue-${iid}`,
    mr_web_url: `https://gitlab.example.com/myorg/uzi/-/merge_requests/${iid}`, mr_iid: iid,
  });
}

// PRD #3708: gated plan cross-check runs (checked before your review), from the parked gate.
mockRuns.push(...gatedCrossCheckRuns(mockRuns.find((r) => r.id === "run-awaiting")!));

// PRD #1732 D14: runs HELD on `credential_disabled` — server-parked (status `paused`,
// hold_reason set), resumed by the promoter on Enable, never by a plain Resume. Derived
// from the owner-paused fixture above so every other field stays realistic.
const pausedBase = mockRuns.find((r) => r.id === "run-paused")!;
// Memory owner holds: open /runs/run-memory-hold (or the unknown/source-only sibling).
// ?mock=memory-hold-nonowner makes owner controls unavailable for these fixtures.
for (const [id, max, sourceOnly] of [
  ["run-memory-hold", 2, false],
  ["run-memory-hold-unknown", null, false],
  ["run-memory-hold-source-only", 2, true],
] as const) {
  mockRuns.push({
    ...pausedBase, id, status: "recovery_wait", hold_reason: null,
    recovery_wait_cause: "worker_memory_pressure", recovery_retry_not_before: null,
    memory_hold: { episode: 4, used: 2, max, remaining: max === null ? null : 0 },
    checkpoint_contains_latest: true, requeue_count: 9,
    worker_recovery: {
      episode: 7, automatic_requeue_limit: 3, episode_used: 1, episode_remaining: 2,
      evidence: {
        checkpoint_tip: sourceOnly ? null : "abc123", available_capture: !sourceOnly,
        publication_uncertain: sourceOnly, capture_uncertain: sourceOnly,
        custody_uncertain: sourceOnly, unknown: sourceOnly, recorded_at: minsAgo(30),
      },
    },
  });
}
// Per-run custody bound: open /runs/run-custody-run-bound under ?mock=custody-run-bound. The
// literal is apitypes.ReasonCustodyRunHoldBound (api/internal/apitypes/recovery.go); the run's
// own open holds reach the limit while the owner's counted units stay below it.
mockRuns.push({
  ...pausedBase, id: "run-custody-run-bound", status: "queued", hold_reason: null,
  health: "ok", health_since: null,
  health_reason: "this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start",
});
// Issue #4257: a running run whose checkpoint publication is withheld by a secret-scan
// restriction: open /runs/run-publication-withheld. The reason literal is
// apitypes.ReasonCheckpointPublicationWithheld (api/internal/apitypes/checkpoint_publication.go);
// the hint is not on the wire and RunView renders it from lib/runBadge.ts.
mockRuns.push({
  ...mockRuns.find((r) => r.id === "run-live")!, id: "run-publication-withheld",
  health: "publication_withheld", health_since: minsAgo(12),
  health_reason: "checkpoint publication is withheld by a secret-scan restriction; new work stays on the worker until it is resolved",
});
// Issue #3767: a Claude run held on its Anthropic API key's spend limit. Owner-held (explicit
// null retry stamp); open /runs/run-spend-limit-hold.
mockRuns.push({
  ...pausedBase, id: "run-spend-limit-hold", status: "recovery_wait", hold_reason: null,
  recovery_wait_cause: "anthropic_spend_limit", recovery_retry_not_before: null,
});
mockRuns.push(
  { ...pausedBase, id: "run-iteration-hold", hold_reason: "iteration_budget_exhausted",
    budget_wall_seconds: null, budget_total_seconds: 3600, budget_used_seconds: 1800,
    budget_extension_seconds: 0, budget_extension_cap_seconds: 7200,
    completion_phase: "", completion_attempts: 0 },
  { ...pausedBase, id: "run-iteration-spent", hold_reason: "iteration_budget_exhausted",
    budget_wall_seconds: null, budget_total_seconds: 3600, budget_used_seconds: 3600,
    budget_extension_seconds: 0, budget_extension_cap_seconds: 7200,
    completion_phase: "", completion_attempts: 0 },
  { ...pausedBase, id: "run-provider-hold", hold_reason: "provider_unavailable",
    provider_park_count: 12, provider_park_streak_started_at: daysAgo(2),
    can_stop_at_provider_hold: true },
  // Issue #3194: a --require-base run held because its adopted work is not attested to the base.
  { ...pausedBase, id: "run-base-attestation-hold", hold_reason: "base_attestation_missing" },
  // Issue #3252: the runtime did not switch between the planning and implementation model or effort.
  { ...pausedBase, id: "run-phase-switch-hold", hold_reason: "phase_switch_unavailable" },
  { ...pausedBase, id: "run-provider-recovery", status: "recovery_wait", hold_reason: null,
    recovery_wait_cause: "provider_outage", provider_park_count: 3,
    provider_park_streak_started_at: minsAgo(90), recovery_retry_not_before: minsAhead(5) },
);
// PRD #3250 run-start choice shapes (lead-config display cases DC-P1 to DC-P3, DC-P6, DC-P8), built on
// the paused run (they share its issue); open /runs/<id> for the chip and its tooltip.
const startChoiceBase: Run = { ...pausedBase, status: "queued", hold_reason: null, lead_config: LEAD_CONFIG_NO_ROWS };
mockRuns.push(
  { ...startChoiceBase, id: "run-start-choice-both", model: "opus", model_source: "run_override",
    effort: "xhigh", effort_source: "run_override" },
  { ...startChoiceBase, id: "run-start-choice-effort", model: null, model_source: null,
    effort: "xhigh", effort_source: "run_override" },
  { ...startChoiceBase, id: "run-start-choice-model", model: "opus", model_source: "run_override",
    effort: null, effort_source: null },
  // DC-P6: the choice cannot run on this harness; held before any lead report.
  { ...startChoiceBase, id: "run-start-choice-hold", status: "paused", hold_reason: "run_override_unavailable",
    model: "opus", model_source: "run_override", effort: "xhigh", effort_source: "run_override" },
  // DC-P8: a legacy row, a model with a NULL source, reads as a schedule pin.
  { ...startChoiceBase, id: "run-start-choice-legacy", model: "opus", model_source: null,
    effort: null, effort_source: null },
);
// Forge recovery: NULL is an owner hold; omitted timing is older-API uncertainty.
for (const [id, status, retry] of [
  ["run-forge-hold", "recovery_wait", null],
  ["run-forge-timed", "recovery_wait", minsAhead(5)],
  ["run-forge-overdue", "recovery_wait", minsAgo(5)],
  ["run-forge-unknown", "recovery_wait", undefined],
  ["run-forge-queued", "queued", null],
] as const) {
  mockRuns.push({
    ...pausedBase, id, status, hold_reason: null,
    issue_title: "Recover forge access without losing retained work",
    recovery_wait_cause: status === "queued" ? null : "forge_unreachable",
    recovery_retry_not_before: retry,
    forge_park_count: 5, forge_park_max: 5,
    health: "ok",
    health_reason: status === "queued" ? "Origin cooldown: waiting for a bounded forge attempt; recovery unverified." : null,
    forge_origin_cooldown: id === "run-forge-unknown" ? undefined : {
      origin: "https://forge.example", cooled_until: minsAgo(1),
      half_open_run_id: "run-forge-queued", state: "legacy_serialized_until_upgrade",
      detail: "One active flight is checking this origin; recovery is unverified.",
    },
  });
}
// Issue #1324: publication-phase forge parks (the run finished its work; the forge was
// unreachable while publishing). Open /runs/run-forge-publication-timed (with a wait limit),
// -timed-nolimit (limit disabled), -hold (limit reached), -hold-custody / -hold-model / -hold-auth (other
// fixed blockers), or -hold-unknown (an unrecognised reason). The -branch fixture has no
// merge request yet. The forge park count is the pre-clone budget and stays out of these.
for (const [id, retry, reason, limit, mrIid] of [
  ["run-forge-publication-timed", minsAhead(5), undefined, 7200, 42],
  ["run-forge-publication-timed-nolimit", minsAhead(5), undefined, undefined, 42],
  ["run-forge-publication-branch", minsAhead(5), undefined, 7200, null],
  ["run-forge-publication-hold", null, "publication_retry_exhausted", 7200, 42],
  ["run-forge-publication-hold-custody", null, "publication_custodian_unavailable", 7200, 42],
  ["run-forge-publication-hold-model", null, "publication_model_required", undefined, null],
  ["run-forge-publication-hold-auth", null, "publication_forge_auth_rejected", 7200, 42],
  ["run-forge-publication-hold-unknown", null, "publication_future_reason", 7200, 42],
] as const) {
  mockRuns.push({
    ...pausedBase, id, status: "recovery_wait", hold_reason: null,
    issue_title: "Publish finished work once the forge is reachable",
    recovery_wait_cause: "forge_unreachable", recovery_wait_phase: "publication",
    recovery_retry_not_before: retry,
    forge_park_count: 0, forge_park_max: 5,
    health: "ok", health_reason: null,
    publication_wait_started_at: minsAgo(retry === null ? 125 : 20),
    publication_wait_limit_seconds: limit,
    publication_hold_reason: reason,
    publication_first_wait_at: minsAgo(130),
    publication_park_total: 3, publication_episode: 1,
    publication_intent: { branch: "agent/issue-1324", mr_iid: mrIid, original_head: "1a2b3c4d5e6f",
      candidate: "6f5e4d3c2b1a", state: "prepared", enrollment_seq: 1 },
  });
}
// Issue #3181: the token-switch holds. The owner switched each run to console-key; its
// processes could not be proven stopped. Open /runs/run-cred-switch-settling (the worker is
// still finishing its own operations for the run, the live-worker case: Resume and Switch token
// are offered and the mock refuses both with the server's 409 text, Cancel works) or
// /runs/run-cred-switch-unsettled (held for the owner: Resume requeues on console-key).
for (const [id, hold] of [
  ["run-cred-switch-settling", "credential_switch_settling"],
  ["run-cred-switch-unsettled", "credential_switch_unsettled"],
] as const) {
  mockRuns.push({
    ...pausedBase, id, hold_reason: hold,
    credential_override: { mode: "pinned", label: "console-key" },
    status_since: minsAgo(hold === "credential_switch_settling" ? 2 : 14),
    updated_at: minsAgo(hold === "credential_switch_settling" ? 2 : 14),
  });
}
mockRuns.push(
  {
    // A Claude issue run pinned (per-run override) to the disabled token old-laptop: the
    // panel offers "Enable old-laptop" AND "Run with another token" (the lane accepts an
    // override, D16).
    ...pausedBase,
    id: "run-cred-disabled",
    issue_iid: 187,
    issue_title: "Nightly dependency audit for the worker image",
    issue_description: "See prds/187-dependency-audit.md.",
    branch: "agent/issue-187",
    hold_reason: "credential_disabled",
    credential_override: { mode: "pinned", label: "old-laptop" },
    anthropic_secret_id: "sec-old-laptop",
    anthropic_secret_label: "old-laptop",
    // The server's reason for a per-run pin is run_pinned (selectReasonRunPinned).
    anthropic_select_reason: "run_pinned",
    anthropic_headroom_pct: null,
    milestones_completed: ["tr-1"],
    checkpoint_tip_at: minsAgo(41),
    budget_used_seconds: 2400,
    claimed_at: minsAgo(80),
    started_at: minsAgo(80),
    created_at: minsAgo(81),
    status_since: minsAgo(41),
    updated_at: minsAgo(41),
  },
  {
    // A Codex run created on the now-disabled alias team-codex-laptop: its frozen alias
    // waits (D6/D15), and a Codex run has no per-run token switch, so the panel offers
    // Enable only.
    ...pausedBase,
    id: "run-cred-disabled-codex",
    harness: "codex",
    issue_iid: 191,
    issue_title: "Trim the controller's reconcile log noise",
    issue_description: "See prds/191-reconcile-log-noise.md.",
    branch: "agent/issue-191",
    hold_reason: "credential_disabled",
    credential_override: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    codex_secret_id: "sec-codex-team-laptop",
    codex_secret_label: "team-codex-laptop",
    codex_select_reason: null,
    milestones_completed: [],
    checkpoint_tip_at: null,
    budget_used_seconds: 600,
    claimed_at: minsAgo(30),
    started_at: minsAgo(30),
    created_at: minsAgo(31),
    status_since: minsAgo(22),
    updated_at: minsAgo(22),
  },
  {
    // PRD #3989 M3: a Claude issue run parked after an admin reset deleted every credential.
    // No Resume (the server refuses it); it resumes once a credential is added in Settings.
    ...pausedBase,
    id: "run-cred-reset",
    issue_iid: 193,
    issue_title: "Document the worker image rebuild cadence",
    issue_description: "See prds/193-image-rebuild-cadence.md.",
    branch: "agent/issue-193",
    hold_reason: "credentials_reset",
    credential_override: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    milestones_completed: [],
    checkpoint_tip_at: null,
    budget_used_seconds: 300,
    claimed_at: minsAgo(25),
    started_at: minsAgo(25),
    created_at: minsAgo(26),
    status_since: minsAgo(9),
    updated_at: minsAgo(9),
  },
);
