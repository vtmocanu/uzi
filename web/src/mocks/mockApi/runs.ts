import {
  type AdminUsage,
  type AgentSelectionInput,
  type MilestoneResetOptions,
  type PolicyHoldResumeRequest,
  type CredentialEpoch,
  type CredentialOverride,
  type Harness,
  type RecoveryCustodyHold,
  type RecoveryCustodyHolds,
  type Run,
  type RunPriority,
  type RunStartBody,
  type RunInputKind,
  type RunListItem,
  type RunSummaryItem,
  type SelfUsage,
} from "../../lib/api";
import { changedMilestones } from "../../lib/milestoneReset";
import { ApiError } from "../../lib/apiError";
import { isCredentialSwitchRefusedLane } from "../../lib/credentialOverride";
import { credentialSwitchHold } from "../../lib/credentialSwitchHold";
import { diskWaitMode } from "../../lib/diskRecovery";
import { isListedRunKind } from "../../lib/runKind";
import { isTerminalRun } from "../../lib/runStatus";
import { CODEX_CURATED_MODELS, CODEX_ROLE_MODELS } from "../../lib/codexModels";
import {
  LIVE_RUN_ID,
  mockAdminCodexRateLimits,
  mockAdminRateLimits,
  mockMyCodexRateLimits,
  mockMyCodexRateLimitsByUser,
  mockMyRateLimitsByUser,
  mockMyTokenRateLimits,
  mockOtherRunOwners,
  mockRunInputs,
  mockSecrets,
  runListItem,
} from "../data";
import { ensureLive, handleInput, startNewRun } from "../engine";
import { remediationEvidenceById } from "../data/remediationEvidence";
import { overviewNextCrossCheckActive, overviewNextPendingQuestions } from "../data/overviewNext";
import { foreignCooldownRun } from "../runProgress";
import { getRun, nextRunId, patchRun, state } from "../store";
import { delay, mockScenario, requireSession } from "./shared";
import { LEAD_NAME_RE, templates } from "./agents";
import { appSettings, mockVaultRateFields, mockWeeklyWarningMarginPts } from "./settings";
import { visibleCodexAccounts, visibleTokenMeters } from "./secrets";
import { mockIssueProviderCandidates } from "./providers";

// Fixed at module load so refreshing usage does not reset the demo's elapsed clock.
const recencyDemoNow = Date.now();
function demoFailureRecency(hours: number, origin: string, completed: number) {
  return {
    last_failed_at: new Date(recencyDemoNow - hours * 3_600_000).toISOString(),
    last_failed_run_id: null,
    last_failed_origin: origin,
    last_failed_user_id: null,
    completed_since_last_failure: completed,
  };
}

const demoLinkedFailure = {
  ...demoFailureRecency(13.2, "workflow_scope_missing", 14),
  // Match the existing drill-in fixture's actual end time and failure reason.
  last_failed_at: getRun("c57b3989-105a-4e08-bf74-77ebc28e5a03")?.finished_at ?? new Date(recencyDemoNow - 13.2 * 3_600_000).toISOString(),
  last_failed_run_id: "c57b3989-105a-4e08-bf74-77ebc28e5a03",
};

// ?mock=remediation-evidence (issue #4976): the single-run read's #4918 evidence, keyed by run
// id rather than a request-time scenario check (the run list's links drop ?mock=; the ids are
// seeded only under the scenario). Like the server, it is served only while the run still holds
// the park the evidence pairs with: this fixture's active reason pairs with
// secret_remediation_active, so Cancel or any other detail drops it.
function remediationEvidenceFor(run: Run): Partial<Pick<Run, "recovery_wait_reason" | "recovery_wait_finding">> {
  const evidence = Object.prototype.hasOwnProperty.call(remediationEvidenceById, run.id) ? remediationEvidenceById[run.id] : undefined;
  if (!evidence) return {};
  if (run.status !== "recovery_wait" || run.recovery_wait_cause !== "retained_recovery_adoption_failed" ||
    run.recovery_wait_detail !== "secret_remediation_active") return {};
  return structuredClone(evidence);
}

function listRunsFor(): Run[] {
  return [...state.runs.values()].sort((a, b) => b.created_at.localeCompare(a.created_at));
}

// ── Custody recovery mock (PRD #1349 M6) ──────────────────────────────────────
// The `?mock=custody` scenario seeds a full spread of owner custody holds — every
// server-derived attention across several workers — so the Held work card and the Workers
// resolution surface can be seen and driven offline. Any other scenario reports zero open
// holds, so the alert self-hides and the existing demos stay clean.
//
// Discards are persisted in module-level sets so a hold/archive stays gone across the 10s
// polls (the surface re-fetches, and a mutation that reappeared would read as a no-op).
const discardedHolds = new Set<string>();
const discardedCaptures = new Set<string>();

// Hostile worker name (a ZWSP, an RTL override and an HTML-injection payload, all as \u
// ESCAPES — never raw bytes, so this source file carries no invisible characters) so the
// surface's stripUnsafeChars + React escaping are visible offline. It renders as sanitized,
// contiguous text with no <script> element.
const HOSTILE_WORKER_NAME = "ci\u200brunner\u202e<script>alert(1)</script>";

function seedCustodyHolds(): RecoveryCustodyHold[] {
  const t = (minsAgo: number) => new Date(Date.now() - minsAgo * 60_000).toISOString();
  const mk = (o: Partial<RecoveryCustodyHold> & Pick<RecoveryCustodyHold, "id" | "run_id" | "worker_id" | "attention">): RecoveryCustodyHold => ({
    generation: 1,
    state: o.attention === "released" || o.attention === "discarded" ? "released" : "open",
    inventory_guarded: false,
    has_available_capture: false,
    created_at: t(180),
    updated_at: t(20),
    ...o,
  });
  return [
    // Worker A — base(M): the full lifecycle on one worker.
    mk({ id: "hold-a4", run_id: "run-a4", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 4, attention: "active", counts_toward_admission: true, admission_reason: "stale_heartbeat" }),
    mk({ id: "hold-a3", run_id: "run-a3", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 3, attention: "capturing", capture_state: "uploading", counts_toward_admission: true, admission_reason: "run_not_live" }),
    mk({ id: "hold-a2", run_id: "run-a2", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 2, attention: "archive_ready", has_available_capture: true, capture_state: "available", counts_toward_admission: true, admission_reason: "terminal_run" }),
    // Its published checkpoint was superseded by a newer run on the same branch (PRD #1810):
    // the work now lives at the run's recovery ref.
    mk({ id: "hold-a1", run_id: "run-a1", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 1, attention: "source_only", checkpoint_ref: "refs/uzi-recovery/run-a1", checkpoint_tip: "3f9c2a7d41be08e6c5a9f1d27b4e3c8a90d6f512", checkpoint_state: "superseded", counts_toward_admission: true, admission_reason: "decision_needed" }),
    // A second open hold of run-a4 on the same worker: one admission unit covers both, so this
    // non-representative hold is grouped and never counts toward the limit.
    mk({ id: "hold-a4-grouped", run_id: "run-a4", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 5, attention: "active", counts_toward_admission: false, admission_reason: "same_run_group" }),
    // Worker B — jvm-worker: an actionable capture failure + a source-only hold.
    // Still at its branch checkpoint slot (PRD #1810); the long branch exercises phone wrapping.
    mk({ id: "hold-b2", run_id: "run-b2", worker_id: "wkr-jvm", worker_name: "jvm-worker", generation: 2, attention: "needs_action", capture_state: "needs_action", checkpoint_ref: "refs/uzi-checkpoints/agent/issue-1810-retain-published-checkpoints-across-supersession", checkpoint_tip: "b41e7d09a2c3f58e61d4a7b90c2e5f3a1d8b6c47", checkpoint_state: "retained", counts_toward_admission: true, admission_reason: "decision_needed" }),
    mk({ id: "hold-b1", run_id: "run-b1", worker_id: "wkr-jvm", worker_name: "jvm-worker", generation: 1, attention: "source_only", created_at: t(200), counts_toward_admission: true, admission_reason: "decision_needed" }),
    // Worker C — hostile name: a source-only decision + healthy protection.
    mk({ id: "hold-c2", run_id: "run-c2", worker_id: "wkr-ext", worker_name: HOSTILE_WORKER_NAME, generation: 2, attention: "active", counts_toward_admission: true, admission_reason: "earlier_generation" }),
    mk({ id: "hold-c1", run_id: "run-c1", worker_id: "wkr-ext", worker_name: HOSTILE_WORKER_NAME, generation: 1, attention: "source_only", counts_toward_admission: true, admission_reason: "decision_needed" }),
    // A resolved hold whose archive survives — released, exportable on the run.
    mk({ id: "hold-r1", run_id: "run-r1", worker_id: "wkr-base-m", worker_name: "base (M)", generation: 7, attention: "released", has_available_capture: true, capture_state: "available", released_at: t(5) }),
  ];
}

// The `?mock=overview-next` scenario's holds (PRD #3880): two decision holds on different runs
// with different ages (one Held work row, "2 decisions") plus two healthy active holds, so
// four are open against the default limit of 8 and nothing is blocked. The worker ids match
// no seeded worker, so deleting a mock worker is never blocked by these.
function seedOverviewNextHolds(): RecoveryCustodyHold[] {
  const t = (minsAgo: number) => new Date(Date.now() - minsAgo * 60_000).toISOString();
  const mk = (o: Partial<RecoveryCustodyHold> & Pick<RecoveryCustodyHold, "id" | "run_id" | "attention">): RecoveryCustodyHold => ({
    generation: 1,
    state: "open",
    worker_id: "wkr-ov-held",
    worker_name: "held-worker",
    inventory_guarded: false,
    has_available_capture: false,
    created_at: t(180),
    updated_at: t(20),
    counts_toward_admission: true,
    ...o,
  });
  return [
    mk({ id: "hold-ov-1", run_id: "a83c51f0-6d2e-4b7a-9c14-0e5f8a1d3b27", attention: "source_only", created_at: t(125), admission_reason: "decision_needed" }),
    mk({ id: "hold-ov-2", run_id: "5e7d09b4-1c3a-4f86-b2d7-9a40c6e18f35", attention: "needs_action", capture_state: "needs_action", created_at: t(45), admission_reason: "decision_needed" }),
    mk({ id: "hold-ov-3", run_id: "run-ov-active-1", attention: "active", admission_reason: "live_claim" }),
    mk({ id: "hold-ov-4", run_id: "run-ov-active-2", attention: "active", admission_reason: "live_claim" }),
  ];
}

// The `?mock=custody-run-bound` scenario: nine open, active holds of ONE run from one original
// worker. The server counts them as one admission unit (the rest are same_run_group), so the owner
// is far below the limit while the run's own open holds exceed it: the per-run bound.
function seedRunBoundHolds(): RecoveryCustodyHold[] {
  const t = (minsAgo: number) => new Date(Date.now() - minsAgo * 60_000).toISOString();
  return Array.from({ length: 9 }, (_, i): RecoveryCustodyHold => ({
    id: `hold-rb-${i + 1}`,
    run_id: "run-custody-run-bound",
    worker_id: "wkr-base-m",
    worker_name: "base (M)",
    generation: i + 1,
    state: "open",
    attention: "active",
    inventory_guarded: false,
    has_available_capture: false,
    created_at: t(180 - i),
    updated_at: t(20),
    counts_toward_admission: i === 0,
    admission_reason: i === 0 ? "earlier_generation" : "same_run_group",
  }));
}

function currentCustodyHolds(): RecoveryCustodyHold[] {
  const scenario = mockScenario();
  const seeds =
    scenario === "overview-next" ? seedOverviewNextHolds() : scenario === "custody" ? seedCustodyHolds() : scenario === "custody-run-bound" ? seedRunBoundHolds() : [];
  const survivors = seeds.filter((h) => !discardedHolds.has(h.id));
  // The server counts a run's group as one unit while any member survives, represented by the
  // oldest survivor (created_at, then id). Discarding the seeded representative promotes it.
  const result = survivors.map((h) => ({ ...h }));
  const runIds = new Set(seeds.map((h) => h.run_id));
  for (const runId of runIds) {
    const rep = seeds.find((h) => h.run_id === runId && h.counts_toward_admission === true);
    if (!rep) continue;
    const members = result.filter((h) => h.run_id === runId);
    if (members.length === 0 || members.some((h) => h.counts_toward_admission === true)) continue;
    const oldest = members.reduce((a, b) =>
      a.created_at < b.created_at || (a.created_at === b.created_at && a.id < b.id) ? a : b,
    );
    oldest.counts_toward_admission = true;
    oldest.admission_reason = rep.admission_reason;
  }
  return result;
}

function custodyResponse(): RecoveryCustodyHolds {
  const holds = currentCustodyHolds();
  const parsedLimit = Number.parseInt(appSettings.custody_hold_limit, 10);
  const custodyLimit = Number.isFinite(parsedLimit) ? parsedLimit : 8;
  const open = holds.filter((h) => h.state === "open");
  const decisionNeeded = open.filter(
    (h) => h.attention === "source_only" || h.attention === "needs_action",
  ).length;
  // Admission counts units (a grouped hold is uncounted), so the aggregate follows the counted holds.
  const counted = open.filter((h) => h.counts_toward_admission === true).length;
  return {
    aggregate: {
      open_holds: open.length,
      admission_counted_holds: counted,
      custody_hold_limit: custodyLimit,
      decision_needed: decisionNeeded,
      // Two queued code runs are wedged behind the owner limit in this scenario.
      // In custody-run-bound the one run is blocked while its own remaining open holds reach the limit.
      blocked_runs:
        counted >= custodyLimit
          ? 2
          : mockScenario() === "custody-run-bound" &&
              open.filter((h) => h.run_id === "run-custody-run-bound").length >= custodyLimit
            ? 1
            : 0,
    },
    holds,
  };
}

// ── Per-run credential override / switch demo (PRD #1247 M7) ──────────────────
// Four ?mock= scenarios overlay the credential fields onto ONE seeded run each, so the
// override / pending-switch / epoch-history surfaces AND the set-token warning are
// browsable offline; any other scenario leaves every run clean (the override badges
// self-hide on a null override). A run whose token was actually switched THIS session
// (setRunCredential below) is recorded here so the live mutation wins over the seed —
// which is what lets the "lingering-stamp" case prove no stale switch shows after apply.
const credentialSwitched = new Set<string>();

// Issue #3181: the server's ErrRunHoldSettling text, verbatim (api/internal/workersvc/credential_switch.go).
const CREDENTIAL_SWITCH_SETTLING_REFUSAL =
  "the worker is still finishing its own operations for this run; try Resume again shortly, or Cancel the run";

// Issue #4231: the server's ErrRunOwnerHeld text and runOwnerHeldLabels, verbatim
// (api/internal/workersvc/run_credential.go). The mock seeds no policy-held recovery_wait run,
// so only the recovery causes are mirrored.
const OWNER_HELD_REFUSAL =
  "this owner hold prevents switching the token; inspect the run's recovery options: Resume may re-hold it, Cancel ends the run";
const OWNER_HOLD_LABELS: Record<string, string> = {
  codex_account_unavailable: "codex account unavailable",
  worker_requeue_exhausted: "worker requeue exhausted",
  worker_memory_pressure: "worker memory pressure",
  retained_recovery_adoption_failed: "retained recovery adoption failed",
  retained_continuation_unwitnessed: "retained continuation unwitnessed",
  retained_recovery_exhausted: "retained recovery exhausted",
};

// One applied epoch, so the history list renders with a token label + reason + time.
const appliedEpochs = (): CredentialEpoch[] => [
  {
    claim_generation: 1,
    secret_id: "sec-default",
    label: "default",
    select_reason: "default",
    applied_at: new Date(Date.now() - 90 * 60_000).toISOString(),
  },
  {
    claim_generation: 2,
    secret_id: "sec-console-key",
    label: "console-key",
    select_reason: "override_pinned",
    applied_at: new Date(Date.now() - 20 * 60_000).toISOString(),
  },
];

function credentialOverlay(run: Run): Run {
  // A live set-token this session wins over the seeded scenario state (D-Step-A: the
  // server suppresses a stale/applied switch, so the DTO reads null once applied).
  if (credentialSwitched.has(run.id)) return run;
  switch (mockScenario()) {
    case "parked-with-alternative":
      // A limit_wait run whose `auto` override could move it to a fresh pooled token.
      if (run.id === "run-limit-wait")
        return {
          ...run,
          credential_override: { mode: "auto", label: null },
          credential_switch: null,
          credential_epochs: appliedEpochs().slice(0, 1),
        };
      return run;
    case "switch-on-running":
      // A running run with a switch REQUESTED but not yet applied — the pending badge.
      if (run.id === LIVE_RUN_ID)
        return {
          ...run,
          credential_override: { mode: "pinned", label: "console-key" },
          credential_switch: "requested",
          credential_epochs: appliedEpochs().slice(0, 1),
        };
      return run;
    case "released-awaiting-reclaim":
      // The held worker released its claim; the run awaits reclaim on the new token.
      if (run.id === LIVE_RUN_ID)
        return {
          ...run,
          credential_override: { mode: "pinned", label: "console-key" },
          credential_switch: "released",
          credential_epochs: appliedEpochs().slice(0, 1),
        };
      return run;
    case "warning":
      // The set-token path returns a D6 warning (below); seed an override so the surface
      // has something to show alongside it.
      if (run.id === LIVE_RUN_ID)
        return {
          ...run,
          credential_override: { mode: "auto", label: null },
          credential_switch: null,
          credential_epochs: appliedEpochs(),
        };
      return run;
    case "lingering-stamp":
      // The switch APPLIED: the override + epoch history stay, but credential_switch is
      // null — proving the UI shows NO stale pending badge once the DTO reports null.
      if (run.id === LIVE_RUN_ID)
        return {
          ...run,
          credential_override: { mode: "pinned", label: "console-key" },
          credential_switch: null,
          credential_epochs: appliedEpochs(),
        };
      return run;
    default:
      return run;
  }
}

// harnessOverlay (PRD #1429 M4a): the "codex-only" mock scenario flips every run's
// harness to codex, so the harness badge (RunsList/RunView) and the run's usage/cost
// context show Codex as this account's active harness end to end, offline. A no-op
// for every other scenario — every run keeps its seeded harness (mostly "claude";
// run-rework-capped is seeded "codex", PRD #1653 M4).
function harnessOverlay<T extends { harness: Harness }>(run: T): T {
  if (mockScenario() !== "codex-only") return run;
  return { ...run, harness: "codex" };
}

// overrideToRead maps the set-token WRITE body ({mode, secret_id?}) to the READ-side
// {mode, label} the run DTO carries; inherit clears it to null. A pinned token's label
// is resolved from the seeded secrets (null when the id is unknown, mirroring a deleted
// token's snapshot).
function overrideToRead(body: { mode: string; secret_id?: string }): CredentialOverride | null {
  if (body.mode === "inherit") return null;
  if (body.mode === "pinned")
    return { mode: "pinned", label: mockSecrets.find((s) => s.id === body.secret_id)?.label ?? null };
  return { mode: body.mode, label: null };
}

// Mirrors the real client's summary projection (Go RunSummaryItemDTO): drops the four
// detail-only keys at runtime so demo/test parity with ?view=summary holds.
function toSummary(item: RunListItem): RunSummaryItem {
  const {
    plan_md: _planMd,
    repo_agents: _repoAgents,
    issue_description: _issueDescription,
    preserved_patch: _preservedPatch,
    weekly_limit: weeklyLimit,
    ...summary
  } = item;
  // PRD #4123: the summary row carries only the compact weekly-limit projection.
  return weeklyLimit
    ? {
        ...summary,
        weekly_limit: {
          tier: weeklyLimit.tier,
          credential_key: weeklyLimit.credential_key,
          credential_label: weeklyLimit.credential_label,
        },
      }
    : summary;
}

// PRD #4040: the server sets `pending_question` only on the caller's own awaiting_input rows
// of GET /api/runs, from the newest question message. The mock reads a static per-run seed
// (overviewNextPendingQuestions); mockAdminListRuns never calls this.
function withPendingQuestion(item: RunListItem): RunListItem {
  const excerpt =
    item.status === "awaiting_input" && Object.prototype.hasOwnProperty.call(overviewNextPendingQuestions, item.id)
      ? overviewNextPendingQuestions[item.id]
      : undefined;
  return excerpt ? { ...item, pending_question: excerpt } : item;
}

// Issue #4082: both list endpoints carry the list-only `cross_check_active` on every row, null
// when no checker child is live. The mock reads a static seed under ?mock=overview-next only
// (overviewNextCrossCheckActive), so base fixtures it names stay null in every other scenario.
function withCrossCheckActive(item: RunListItem): RunListItem {
  const active =
    mockScenario() === "overview-next" && Object.prototype.hasOwnProperty.call(overviewNextCrossCheckActive, item.id)
      ? overviewNextCrossCheckActive[item.id]
      : null;
  return { ...item, cross_check_active: active };
}

// PRD #4123 module 6: margin 0 turns the early (near/at) weekly-limit blocks off, the way the
// server's weeklylimit loader does; a run parked on its weekly limit (a seven_day limit_wait or
// a weekly-reserve pause) keeps its park explanation whatever the margin.
function withWeeklyMargin<T extends { status: string; rate_limit_type?: string | null; hold_reason?: string | null; weekly_limit?: unknown }>(
  item: T,
): T {
  if (item.weekly_limit === undefined || mockWeeklyWarningMarginPts() > 0) return item;
  const parked =
    (item.status === "limit_wait" && item.rate_limit_type === "seven_day") ||
    (item.status === "paused" && item.hold_reason === "weekly_reserve");
  if (parked) return item;
  const { weekly_limit: _dropped, ...rest } = item;
  return rest as T;
}

// Overload order mirrors realApi.listRuns: summary first, legacy LAST.
function mockListRuns(params: {
  repoId?: string;
  issueIid?: number;
  passive?: boolean;
  view: "summary";
}): Promise<{ runs: RunSummaryItem[] }>;
function mockListRuns(params?: {
  repoId?: string;
  issueIid?: number;
  passive?: boolean;
}): Promise<{ runs: RunListItem[] }>;
function mockListRuns(params?: {
  repoId?: string;
  issueIid?: number;
  // Mirrors the real client's passive-poll flag (#331); the mock does no real
  // fetch, so the marker has no effect here beyond keeping the types compatible.
  passive?: boolean;
  view?: "summary";
}): Promise<{ runs: RunListItem[] | RunSummaryItem[] }> {
  const items = listRunsFor()
    .filter((r) => isListedRunKind(r.kind))
    // Caller-scoped, like the real ListRunsForUser: other demo users' runs
    // (mockOtherRunOwners) belong to the admin all-users list only.
    .filter((r) => !(r.id in mockOtherRunOwners))
    .filter((r) => (params?.repoId ? r.repo_id === params.repoId : true))
    .filter((r) => (params?.issueIid != null ? r.issue_iid === params.issueIid : true))
    .map((r) => withWeeklyMargin(withCrossCheckActive(withPendingQuestion(runListItem(harnessOverlay(r))))));
  return delay({ runs: params?.view === "summary" ? items.map(toSummary) : items });
}

function mockAdminListRuns(params: { view: "summary" }): Promise<{ runs: RunSummaryItem[] }>;
function mockAdminListRuns(): Promise<{ runs: RunListItem[] }>;
function mockAdminListRuns(params?: {
  view?: "summary";
}): Promise<{ runs: RunListItem[] | RunSummaryItem[] }> {
  const items = listRunsFor()
    .filter((r) => isListedRunKind(r.kind))
    .filter((r) => !["completed", "failed", "cancelled"].includes(r.status))
    // Owner attribution: the mock's owner column is mockOtherRunOwners; every
    // other run belongs to the session admin. Before this map existed, EVERY
    // row here was stamped with the session email — the demo factory list was
    // 100% "mine", the exact duplication amendment 2 removes.
    .map((r) => {
      const item = runListItem(r.id in mockOtherRunOwners ? foreignCooldownRun(r) : r, mockOtherRunOwners[r.id] ?? requireSession().email);
      if (r.id in mockOtherRunOwners) {
        delete item.account_cooldown_class;
        delete item.account_cooldown_eligible_at;
        delete item.codex_admission_class;
        delete item.codex_admission_eligible_at;
        if (item.queue_reason !== "maintenance") delete item.queue_reason;
        item.health_reason = null;
      }
      return withCrossCheckActive(item);
    });
  return delay({ runs: params?.view === "summary" ? items.map(toSummary) : items });
}

// PRD #3250: the mock's half of the create-time start-option checks, mirroring the Go
// handler's validateRunStartOptions and runOverrideModelHonorable (workersvc). Both halves
// iterate fixtures/run-start-options/cases.json (mockApi.runStartOptions.test.ts here), so
// the demo refuses exactly what the server refuses. Values are NOT trimmed.
const RUN_START_EFFORTS = ["low", "medium", "high", "xhigh", "max"];
const RUN_START_MODEL_MAX_BYTES = 100;

function runStartShapeError(start: RunStartBody): string {
  const { model, effort } = start;
  if (model !== undefined) {
    if (model === "" || /\s/u.test(model)) return "model must not contain whitespace; omit it to use your default";
    if (new TextEncoder().encode(model).length > RUN_START_MODEL_MAX_BYTES) {
      return `model must be at most ${RUN_START_MODEL_MAX_BYTES} characters`;
    }
    if (/[\p{Cc}\p{Cf}\uFFFD]/u.test(model)) return "model must not contain newlines or control characters";
  }
  if (effort !== undefined && !RUN_START_EFFORTS.includes(effort)) {
    return "effort must be one of low, medium, high, xhigh, max";
  }
  return "";
}

function runOverrideModelHonorable(harness: Harness, model: string): boolean {
  return harness === "codex" ? CODEX_CURATED_MODELS.includes(model) : !CODEX_ROLE_MODELS.includes(model);
}

function runStartModelRefusal(harness: Harness, model: string): string {
  if (harness === "codex") {
    const list = [...CODEX_CURATED_MODELS].sort().join(", ");
    return `${model} is not a model a Codex run can start with, and this run resolved to the codex harness; start it on the Claude harness or choose one of: ${list}`;
  }
  return `${model} cannot run on the Claude harness, and this run resolved to the claude harness; start it on the Codex harness or choose a Claude model`;
}

export const runsApi = {
  // ── Runs ────────────────────────────────────────────────────────────────────
  // Runs-in-progress count for the Runs nav badge (PRD #239). Counted LIVE from the
  // fixtures the same way the real endpoint counts rows: listed, non-terminal runs.
  runsInProgressCount: async () => {
    // Other users' runs are excluded exactly as the real /me/runs/in-progress-count
    // is caller-scoped — the badge counts YOUR queue, not the factory's.
    const count = [...state.runs.values()].filter(
      (r) =>
        !isTerminalRun(r.status) &&
        isListedRunKind(r.kind) &&
        !(r.id in mockOtherRunOwners),
    ).length;
    return delay({ count }, 40);
  },
  createRun: async (
    repoId: string,
    issueIid: number,
    // PRD #3250 M2: mirror the real client's start-option object (lib/startRun.ts's
    // runStartBody). An explicit harness is stamped verbatim (never overridden by the
    // scenario: D2's "explicit never falls back" holds even in the mock); omitted falls
    // through to the scenario's implicit resolution, mirroring D11 (the "codex-only"
    // scenario has no usable Claude, so it implicitly resolves codex, same as the real
    // server would). The credential override is stamped read-side ({mode,label}) so a demo
    // start-with-token is visible; model and effort are checked against the shared
    // fixtures/run-start-options cases and stamped with run_override sources.
    start: RunStartBody = {},
    force?: boolean,
  ) => {
    // The pre-forge shape step answers before any issue lookup, like the handler.
    const shapeError = runStartShapeError(start);
    if (shapeError) throw new ApiError(400, shapeError);
    const { credential_override: credentialOverride, harness: explicitHarness, model, effort, provider } = start;
    const named = provider !== undefined && provider !== "none";
    const gateway = named
      ? mockIssueProviderCandidates(explicitHarness, model, credentialOverride != null && credentialOverride.mode !== "inherit")
        .find((candidate) => candidate.id === provider)
      : undefined;
    if (named && !gateway) throw new ApiError(409, "The chosen provider is unavailable for this run");
    const harness: Harness = gateway?.engine ?? explicitHarness ?? (mockScenario() === "codex-only" ? "codex" : "claude");
    if (model !== undefined && !runOverrideModelHonorable(harness, model)) {
      throw new ApiError(422, runStartModelRefusal(harness, model), { code: "model_incompatible_with_harness", harness });
    }
    const b = state.boards.get(repoId);
    const card = b?.cards.find((c) => c.iid === issueIid);
    if (!b || !card) throw new ApiError(404, "issue not found");
    const active = [...state.runs.values()].some(
      (r) => r.repo_id === repoId && r.issue_iid === issueIid && !["completed", "failed", "cancelled"].includes(r.status),
    );
    if (active) throw new ApiError(409, "a run is already in progress for this issue");
    // issue #856: a completed prior run that still owns an open MR refuses a fresh
    // run (coded issue_has_open_mr), unless the caller passes force to override.
    if (!force) {
      const openMR = [...state.runs.values()].find(
        (r) =>
          r.repo_id === repoId &&
          r.issue_iid === issueIid &&
          r.kind === "issue" &&
          r.status === "completed" &&
          r.mr_iid != null &&
          r.mr_state === "opened",
      );
      if (openMR) {
        throw new ApiError(
          409,
          `issue #${issueIid} already has open MR !${openMR.mr_iid} — merge or close it, or leave review comments on the MR to iterate, before starting a new run`,
          { code: "issue_has_open_mr", mr_iid: openMR.mr_iid },
        );
      }
    }
    const now = new Date().toISOString();
    const run: Run = {
      harness_decision: null,
      id: nextRunId(),
      repo_id: repoId,
      forge_type: "gitlab",
      mr_web_url: null,
      issue_web_url: null,
      kind: "issue",
      issue_iid: issueIid,
      issue_title: card.title,
      issue_description: "See the linked PRD.",
      harness,
      ...(gateway ? { provider_choice: "named", provider_id: gateway.id, provider_name: gateway.name } : {}),
      ...(provider === "none" ? { provider_choice: "none" } : {}),
      title: null,
      resume_of_run_id: null,
      status: "queued",
      requeue_count: 0,
      iteration_count: 0,
      auto_approve: false,
      auto_approve_blocked_reasons: [],
      issue_input_reason: null,
      plan_cross_check_required: false,
      worker_id: null,
      branch: null,
      // PRD #3250: stamp only the supplied values; an absent setting leaves its pair null.
      model: model ?? null,
      model_source: model !== undefined ? "run_override" : null,
      effort: effort ?? null,
      effort_source: effort !== undefined ? "run_override" : null,
      override_subagent_model: false,
      mr_iid: null,
      mr_state: null,
      failure_reason: null,
      stop_kind: null,
      stop_reason: null,
      health: "ok",
      health_reason: null,
      health_since: null,
      pipeline_ref: null,
      pipeline_web_url: null,
      fix_verdict: null,
      plan_md: null,
      repo_agents: null,
      agent_source: null,
      agent_exclusions: null,
      own_agents: null,
      // PRD #122: a freshly synthesised run has no milestones yet — all null, so it
      // renders on the null-fallback path (the iteration badge, no checklist).
      milestones: null,
      milestones_completed: null,
      milestones_in_progress: null,
      milestones_candidate: null,
      budget_max_iterations: null,
      budget_wall_seconds: null,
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
      // PRD #1247 M7: stamp the read-side override the caller chose (null = inherit).
      credential_override: credentialOverride ? overrideToRead(credentialOverride) : null,
      credential_switch: null,
      credential_epochs: [],
      claimed_at: null,
      started_at: null,
      finished_at: null,
      created_at: now,
      updated_at: now,
      // Issue #1727: a new run enters its first status at creation.
      status_since: now,
    };
    state.runs.set(run.id, run);
    startNewRun(run.id);
    return delay({ run: { ...run } }, 350);
  },
  createCIFixRun: async (repoId: string, ref: string) => {
    if (!state.boards.get(repoId)) throw new ApiError(404, "repo not found");
    const active = [...state.runs.values()].some(
      (r) => r.repo_id === repoId && r.kind === "ci_fix" && r.pipeline_ref === ref && !["completed", "failed", "cancelled"].includes(r.status),
    );
    if (active) throw new ApiError(409, "an active CI-fix run already exists for this ref");
    const now = new Date().toISOString();
    const run: Run = {
      harness_decision: null,
      id: nextRunId(),
      repo_id: repoId,
      forge_type: "gitlab",
      mr_web_url: null,
      issue_web_url: null,
      kind: "ci_fix",
      issue_iid: null,
      issue_title: `Fix CI: ${ref} pipeline`,
      issue_description: `Diagnose and fix the failed pipeline for \`${ref}\`.`,
      harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
      title: null,
      resume_of_run_id: null,
      status: "queued",
      requeue_count: 0,
      iteration_count: 0,
      auto_approve: false,
      auto_approve_blocked_reasons: [],
      issue_input_reason: null,
      plan_cross_check_required: false,
      worker_id: null,
      branch: null,
      model: null,
      override_subagent_model: false,
      mr_iid: null,
      mr_state: null,
      failure_reason: null,
      stop_kind: null,
      stop_reason: null,
      health: "ok",
      health_reason: null,
      health_since: null,
      pipeline_ref: ref,
      pipeline_web_url: `https://gitlab.example.com/myorg/uzi/-/pipelines/4242`,
      fix_verdict: null,
      plan_md: null,
      repo_agents: null,
      agent_source: null,
      agent_exclusions: null,
      own_agents: null,
      // PRD #122: a freshly synthesised run has no milestones yet — all null, so it
      // renders on the null-fallback path (the iteration badge, no checklist).
      milestones: null,
      milestones_completed: null,
      milestones_in_progress: null,
      milestones_candidate: null,
      budget_max_iterations: null,
      budget_wall_seconds: null,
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
      created_at: now,
      updated_at: now,
      // Issue #1727: a new run enters its first status at creation.
      status_since: now,
    };
    state.runs.set(run.id, run);
    startNewRun(run.id);
    return delay({ run: { ...run } }, 350);
  },
  listRuns: mockListRuns,
  // PRD #40: token/cost usage. Static demo figures — enough to populate the
  // dashboard's "Your usage" and (admin) factory cards + per-user table.
  getUsage: async () =>
    delay<SelfUsage>({
      // PRD #1429 M1 (D7): aggregate cost status stays empty; the explicit counts carry
      // subscription/unreported truth for each window.
      lifetime: { input_tokens: 1_610_000, cache_read_tokens: 16_100_000, cache_creation_tokens: 240_000, output_tokens: 710_000, cost_usd: 27.01, cost_status: "" as const },
      last_7_days: { input_tokens: 280_000, cache_read_tokens: 2_800_000, cache_creation_tokens: 40_000, output_tokens: 120_000, cost_usd: 5.16, cost_status: "" as const },
      run_count: 23,
      // PRD #1293 failed-run outcomes. Internally consistent: finished === completed +
      // cancelled + plan_rejected + base_diverged + failed, and sum(fail_origins) === failed. finished is a
      // different population from run_count (D2): finished counts every non-chat run kind
      // (including reworks and CI fixes) and infra failures spend no tokens, so it need not
      // track the 23 primary work runs with usage. Mirrors the u-vlad row below ("you").
      // needs_landing (issue #1418) is the sub-cut of failed whose committed work is
      // human-landable (here the workflow-scope + push-secret failures); needs_landing <= failed.
      outcomes: {
        lifetime: {
          finished: 30, completed: 22, cancelled: 2, plan_rejected: 1, base_diverged: 0, failed: 5, needs_landing: 2,
          ...demoLinkedFailure, fail_origins: { agent_failure: 1, run_timeout: 1, workflow_scope_missing: 1, push_secret_blocked: 1, unknown: 1 },
        },
        last_7_days: {
          finished: 8, completed: 6, cancelled: 1, plan_rejected: 0, base_diverged: 0, failed: 1, needs_landing: 0,
          last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null, fail_origins: { agent_failure: 1 },
        },
      },
      // Eight legacy rows (two recent) lack estimates. One mixed unreported run
      // contributes its recorded $0.61 partial to both windows, matching u-vlad.
      lifetime_subscription_run_count: 8,
      lifetime_unreported_run_count: 1,
      last7_subscription_run_count: 2,
      last7_unreported_run_count: 1,
      // Mirrors the u-vlad row below ("you"): distinct PRs opened by non-chat runs.
      lifetime_pr_count: 18,
      last7_pr_count: 4,
    }),
  getAdminUsage: async () =>
    delay<AdminUsage>({
      factory: {
        lifetime: { input_tokens: 5_400_000, cache_read_tokens: 53_900_000, cache_creation_tokens: 900_000, output_tokens: 2_400_000, cost_usd: 88.76, cost_status: "" as const },
        last_7_days: { input_tokens: 900_000, cache_read_tokens: 9_100_000, cache_creation_tokens: 120_000, output_tokens: 410_000, cost_usd: 15.51, cost_status: "" as const },
        run_count: 79,
        // Factory lifetime outcomes are the sum of the four per-user rows below (finished 38 +
        // 30 + 21 + 8 = 97, failed 5 + 5 + 2 + 0 = 12, needs_landing 1 + 2 + 0 + 0 = 3); the
        // fail_origins likewise sum the per-user maps. last_7_days is a smaller window.
        outcomes: {
          lifetime: {
            finished: 97, completed: 78, cancelled: 5, plan_rejected: 2, base_diverged: 0, failed: 12, needs_landing: 3,
            ...demoLinkedFailure, completed_since_last_failure: 31, last_failed_user_id: "u-vlad", fail_origins: { agent_failure: 4, run_timeout: 2, worker_lost: 1, finalize_base_align_conflict: 1, workflow_scope_missing: 1, push_secret_blocked: 1, unknown: 2 },
          },
          last_7_days: {
            finished: 25, completed: 20, cancelled: 1, plan_rejected: 1, base_diverged: 0, failed: 3, needs_landing: 0,
            last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null, fail_origins: { agent_failure: 2, run_timeout: 1 },
          },
        },
        // Lifetime = 12 + 8 across the two users with legacy rows; last week = 3 + 2.
        lifetime_subscription_run_count: 20,
        lifetime_unreported_run_count: 1,
        last7_subscription_run_count: 5,
        last7_unreported_run_count: 1,
        // Distinct PRs: the sum of the four per-user counts below (24 + 18 + 14 + 5, 5 + 4 + 4 + 1).
        lifetime_pr_count: 61,
        last7_pr_count: 14,
      },
      users: [
        {
          user_id: "u-maria", email: "maria@example.com", usage: { input_tokens: 2_490_000, cache_read_tokens: 20_700_000, cache_creation_tokens: 400_000, output_tokens: 1_020_000, cost_usd: 37.83, cost_status: "metered" as const }, run_count: 31, outcomes: { finished: 38, completed: 30, cancelled: 2, plan_rejected: 1, base_diverged: 0, failed: 5, needs_landing: 1, ...demoFailureRecency(24, "agent_failure", 8), fail_origins: { agent_failure: 2, run_timeout: 1, finalize_base_align_conflict: 1, unknown: 1 } }, subscription_run_count: 12, unreported_run_count: 0,
          last_7_days: { input_tokens: 300000, cache_read_tokens: 3000000, cache_creation_tokens: 40000, output_tokens: 140000, cost_usd: 5.15, cost_status: "" as const },
          last7_run_count: 7,
          pr_count: 24,
          last7_pr_count: 5,
          harness_runs: { claude: 22, codex: 9 },
          last7_harness_runs: { claude: 5, codex: 2 },
          last7_subscription_run_count: 3,
          last7_unreported_run_count: 0,
          last7_outcomes: { finished: 9, completed: 7, cancelled: 0, plan_rejected: 1, base_diverged: 0, failed: 1, needs_landing: 0, fail_origins: {"agent_failure": 1}, last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null },
        },
        {
          user_id: "u-vlad", email: "vlad@example.com", usage: { input_tokens: 1_610_000, cache_read_tokens: 16_100_000, cache_creation_tokens: 240_000, output_tokens: 710_000, cost_usd: 27.01, cost_status: "metered" as const }, run_count: 23, outcomes: { finished: 30, completed: 22, cancelled: 2, plan_rejected: 1, base_diverged: 0, failed: 5, needs_landing: 2, ...demoLinkedFailure, fail_origins: { agent_failure: 1, run_timeout: 1, workflow_scope_missing: 1, push_secret_blocked: 1, unknown: 1 } }, subscription_run_count: 8, unreported_run_count: 1,
          last_7_days: { input_tokens: 280000, cache_read_tokens: 2800000, cache_creation_tokens: 40000, output_tokens: 120000, cost_usd: 5.16, cost_status: "" as const },
          last7_run_count: 6,
          pr_count: 18,
          last7_pr_count: 4,
          harness_runs: { claude: 15, codex: 8 },
          last7_harness_runs: { claude: 4, codex: 2 },
          last7_subscription_run_count: 2,
          last7_unreported_run_count: 1,
          last7_outcomes: { finished: 8, completed: 6, cancelled: 1, plan_rejected: 0, base_diverged: 0, failed: 1, needs_landing: 0, fail_origins: {"agent_failure": 1}, last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null },
        },
        {
          user_id: "u-andrei", email: "andrei@example.com", usage: { input_tokens: 1_010_000, cache_read_tokens: 13_600_000, cache_creation_tokens: 210_000, output_tokens: 550_000, cost_usd: 19.71, cost_status: "metered" as const }, run_count: 19, outcomes: { finished: 21, completed: 18, cancelled: 1, plan_rejected: 0, base_diverged: 0, failed: 2, needs_landing: 0, ...demoFailureRecency(72, "worker_lost", 3), fail_origins: { agent_failure: 1, worker_lost: 1 } }, subscription_run_count: 0, unreported_run_count: 0,
          last_7_days: { input_tokens: 260000, cache_read_tokens: 2800000, cache_creation_tokens: 30000, output_tokens: 120000, cost_usd: 4.7, cost_status: "" as const },
          last7_run_count: 6,
          pr_count: 14,
          last7_pr_count: 4,
          harness_runs: { claude: 12, codex: 7 },
          last7_harness_runs: { claude: 3, codex: 3 },
          last7_subscription_run_count: 0,
          last7_unreported_run_count: 0,
          last7_outcomes: { finished: 7, completed: 6, cancelled: 0, plan_rejected: 0, base_diverged: 0, failed: 1, needs_landing: 0, fail_origins: {"run_timeout": 1}, last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null },
        },
        {
          user_id: "u-dana", email: "dana@example.com", usage: { input_tokens: 290_000, cache_read_tokens: 3_500_000, cache_creation_tokens: 50_000, output_tokens: 120_000, cost_usd: 4.21, cost_status: "metered" as const }, run_count: 6, outcomes: { finished: 8, completed: 8, cancelled: 0, plan_rejected: 0, base_diverged: 0, failed: 0, needs_landing: 0, last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null, fail_origins: {} }, subscription_run_count: 0, unreported_run_count: 0,
          last_7_days: { input_tokens: 60000, cache_read_tokens: 500000, cache_creation_tokens: 10000, output_tokens: 30000, cost_usd: 0.5, cost_status: "" as const },
          last7_run_count: 1,
          pr_count: 5,
          last7_pr_count: 1,
          // Claude-only: the share bar is solid Claude, 100 / 0.
          harness_runs: { claude: 6, codex: 0 },
          last7_harness_runs: { claude: 1, codex: 0 },
          last7_subscription_run_count: 0,
          last7_unreported_run_count: 0,
          last7_outcomes: { finished: 1, completed: 1, cancelled: 0, plan_rejected: 0, base_diverged: 0, failed: 0, needs_landing: 0, fail_origins: {}, last_failed_at: null, last_failed_run_id: null, last_failed_origin: null, last_failed_user_id: null, completed_since_last_failure: null },
        },
      ],
      earliest_run: "2026-05-12T09:00:00Z",
    }),
  // ── Claude rate limits (PRD #53) ───────────────────────────────────────────
  // The caller's own reading follows the persona (a demo login as a seeded
  // non-admin shows danger / unavailable / no-token); the admin table covers every
  // row state. Percentages only — no token material ever appears here.
  getMyRateLimits: async () => {
    const me = requireSession();
    // PRD #1653: "codex-only" removes every Anthropic secret (codexOnlySecrets), so
    // there is no Claude token to meter either; the sidebar shows Codex accounts only.
    if (mockScenario() === "codex-only") return delay({ tokens: [] }, 60);
    // PRD #1732: a disabled token is omitted (an all-disabled user gets []), and a
    // just-enabled one reads `unavailable` until its fresh reading lands.
    return delay({ tokens: visibleTokenMeters(mockMyRateLimitsByUser[me.id] ?? mockMyTokenRateLimits, true) }, 60);
  },
  // PRD #1732 D9: the admin view shows no row and no count for a disabled credential.
  getAdminRateLimits: async () =>
    delay({ users: mockAdminRateLimits.map((u) => ({
      ...u,
      ...mockVaultRateFields(u.id),
      tokens: visibleTokenMeters(u.tokens),
    })) }, 60),
  // ── Codex per-account rate limits (PRD #1209 M3) ────────────────────────────
  // The caller's own Codex meters follow the persona (a demo login as a seeded
  // non-admin reaches pending / vault-locked / polling-off / no-subscription); the
  // admin table covers every renderable status. Labels/percentages only — no token,
  // login blob or provider id ever appears here.
  getMyCodexRateLimits: async () => {
    const me = requireSession();
    return delay({ accounts: visibleCodexAccounts(mockMyCodexRateLimitsByUser[me.id] ?? mockMyCodexRateLimits) }, 60);
  },
  getAdminCodexRateLimits: async () =>
    delay(
      {
        users: mockAdminCodexRateLimits
          .map((u) => ({
            ...u,
            ...mockVaultRateFields(u.id),
            accounts: visibleCodexAccounts(u.accounts, u.id),
          }))
          .filter((u) => u.accounts.length > 0),
      },
      60,
    ),
  getRun: async (id: string, reconciliationBeforeGateRevision?: number) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (id === LIVE_RUN_ID) ensureLive(id);
    // Mirror the server's run-detail read (PRD #37 M4-fix): own_agents is resolved
    // here from the owner's templates (lead stripped), so the plan gate's "My agent
    // templates" card has chips in mock mode without a separate fetch.
    const own_agents = templates
      .filter((t) => !LEAD_NAME_RE.test(t.name))
      .map((t) => ({ name: t.name, description: t.description }));
    // PRD #1247 M7: overlay the active credential-override demo scenario onto the run
    // (a no-op for the default/unknown scenario, and for a run switched this session).
    // PRD #1429 M4a: layered with the harness overlay, so a "codex-only" run also
    // reads harness=codex on the detail page.
    // An eval trial runs on its eval's frozen candidate harness, so the codex-only overlay
    // never rewrites it (the model would no longer match the harness).
    const base = credentialOverlay(id in mockOtherRunOwners ? foreignCooldownRun(run) : run);
    const decorated = withWeeklyMargin({ ...(run.kind === "eval_trial" ? base : harnessOverlay(base)) });
    if (id in mockOtherRunOwners) {
      delete decorated.account_cooldown_class;
      delete decorated.account_cooldown_eligible_at;
      decorated.health_reason = null;
    }
    const history = (decorated.milestone_reconciliations ?? []).filter(r =>
      reconciliationBeforeGateRevision === undefined || (typeof r.gate_revision === "number" && r.gate_revision < reconciliationBeforeGateRevision));
    const page = history.slice(0, 50);
    return delay({ run: { ...decorated, repo_path: runListItem(decorated).repo_path, usage: runListItem(decorated).usage, own_agents,
      milestone_reconciliations: page,
      milestone_reconciliations_next_before_gate_revision: history.length > page.length
        ? page[page.length - 1]?.gate_revision as number : undefined,
      ...remediationEvidenceFor(run),
    } }, 60);
  },
  // PRD #35: flip this run's usage-limit opt-in. Mirrors the server's guard — the
  // same NEGATIVE predicate the cancel path uses — so a terminal run is refused and
  // `limit_wait` is admitted for free.
  //
  // 🔴 IT MUST NOT TOUCH `status`. A parked run stays parked with its clock intact;
  // this changes what happens at the NEXT limit. A mock that helpfully un-parked the
  // run would teach the demo (and anyone testing against it) the one wrong thing
  // about this control.
  setRunWaitOnLimit: async (id: string, enabled: boolean) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (isTerminalRun(run.status)) throw new ApiError(409, "this run has already finished");
    patchRun(id, { wait_on_limit: enabled });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  // PRD #1247 M7: switch (or set) a run's Anthropic credential. Mirrors the server's
  // contract closely enough to drive the demo and hold the UI to it: a missing run 404s;
  // a terminal run 409s; a REFUSED lane (task_review / chat / judge / self_improve) 409s
  // — the same lanes the UI hides the control for, so a stray call still fails. On success
  // it writes the read-side override, marks the switch applied (credential_switch null,
  // like Step A once applied), records the id so the seed no longer overlays it, and
  // returns the updated run plus an OPTIONAL D6 warning for the `warning` scenario and for
  // an `auto` choice with no eligible pooled token.
  setRunCredential: async (id: string, body: { mode: string; secret_id?: string }) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (isTerminalRun(run.status)) throw new ApiError(409, "run has already finished");
    if (isCredentialSwitchRefusedLane(run))
      throw new ApiError(409, "this run's lane does not support switching its Anthropic token");
    // PRD #1429 D5/D9 (M4a review fix): a Codex run cannot carry an Anthropic-only override —
    // mirrors the server's ErrCredentialOverrideHarnessUnsupported 422, so a demo/test can
    // surface the harness-aware hiding (RunView/PlanPanel/SwitchTokenAction) rather than
    // masking a stray call with a false success.
    if (run.harness === "codex")
      throw new ApiError(422, "credential override unsupported on codex harness");
    // Issue #3181: the server refuses a switch while a settling hold's worker is live and
    // finishing (the case this mock models; the server also lifts that fence when the worker
    // is lost); an unsettled hold takes the override and requeues.
    const switchHold = credentialSwitchHold(run);
    if (switchHold === "settling") throw new ApiError(409, CREDENTIAL_SWITCH_SETTLING_REFUSAL);
    if (diskWaitMode(run) === "held")
      throw new ApiError(409, "data_volume_full held: use Resume before switching its token");
    // Issue #4231: mirrors the server's ErrRunOwnerHeld / RunOwnerHeldError for the
    // recovery_wait causes PromoteRecoveryWaitRunNow never promotes. Refuse, write nothing.
    const ownerHoldLabel = run.status === "recovery_wait" && run.recovery_wait_cause
      ? OWNER_HOLD_LABELS[run.recovery_wait_cause] : undefined;
    if (ownerHoldLabel) throw new ApiError(409, `${OWNER_HELD_REFUSAL} (hold: ${ownerHoldLabel})`);
    credentialSwitched.add(id);
    patchRun(id, {
      credential_override: overrideToRead(body),
      credential_switch: null,
      updated_at: new Date().toISOString(),
      ...(switchHold === "unsettled" ? { status: "queued" as const, hold_reason: null, status_since: new Date().toISOString() } : {}),
    });
    // This per-run owner action explicitly sets a token AND resumes a paused run.
    // Availability changes alone do not release an iteration hold.
    if (run.status === "paused" && run.hold_reason === "iteration_budget_exhausted") {
      const total = run.budget_total_seconds ??
        (run.budget_wall_seconds ?? 6 * 3600) + (run.budget_extension_seconds ?? 0) + (run.budget_finalize_seconds ?? 0);
      if (run.budget_used_seconds != null && total - run.budget_used_seconds <= 0)
        throw new ApiError(409, "credential switch: run state changed, retry");
      patchRun(id, { status: "queued", hold_reason: null, hold_context: null, status_since: new Date().toISOString() });
    }
    const updated = { ...getRun(id)! };
    const pooledEligible = mockSecrets.some((s) => s.kind === "anthropic_token" && s.auto_eligible);
    const warning =
      mockScenario() === "warning"
        ? "The chosen token was set, but a limit report suggests it may be throttled soon."
        : body.mode === "auto" && !pooledEligible
          ? "No token is currently eligible in your auto pool; the run will hold until one frees up."
          : "";
    return delay(warning ? { run: updated, warning } : { run: updated }, 120);
  },

  // PRD #841: set (or clear) a run's per-run MR-review-rework override. Mirrors the
  // server: owner-scoped (the demo caller owns every non-other-user run) and — unlike
  // setRunWaitOnLimit — NO terminal-status guard (D2), because the watcher acts after
  // the run completes, so the toggle stays live on a completed run whose MR is still
  // open. `null` clears back to inherit.
  setRunMrRework: async (id: string, enabled: boolean | null) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    patchRun(id, { mr_rework_enabled: enabled });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  // Issue #4617: set (or clear) a run's per-run CI-autofix override. The demo has no
  // sibling-run governance, so the hints are empty.
  setRunCiAutofix: async (id: string, enabled: boolean | null) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    patchRun(id, { ci_autofix_enabled: enabled });
    return delay(
      { run: { ...getRun(id)! }, ci_autofix_governing_run_id: null, ci_autofix_inflight_fix_run_ids: [] },
      80,
    );
  },

  // PRD #1202: start an ON-DEMAND MR-review-rework run for a run's open MR. Mirrors the
  // server's shape: 404 on an unknown run (the demo caller owns every non-other-user run,
  // so ownership is not modelled separately). On success it fabricates a NEW `mr_rework`
  // run DERIVED from the source run — a fresh id, folding onto the source's existing
  // branch + MR (like the automatic watcher's run), issue-LESS (CreateAutoMRReworkRun
  // leaves issue_iid NULL), trigger_source "manual", queued — with the guidance folded
  // into issue_description. It carries none of the source's automatic-loop guard readings
  // (a fresh manual run has spent zero automatic cycles). Persisted to the store so the
  // fabricated run is retrievable, then echoed back under { run }.
  startRunRework: async (id: string, guidance?: string) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    const now = new Date().toISOString();
    const g = (guidance ?? "").trim();
    const newRun: Run = {
      ...run,
      id: nextRunId(),
      kind: "mr_rework",
      auto_approve_blocked_reasons: [],
      issue_input_reason: null,
      trigger_source: "manual",
      status: "queued",
      issue_iid: null,
      issue_web_url: null,
      issue_description: g ? `On-demand MR rework.\n\nGuidance:\n${g}` : "On-demand MR rework.",
      harness: "claude", // PRD #1429 M1: runs.harness is now on RunDTO (NOT NULL, default claude).
      requeue_count: 0,
      iteration_count: 0,
      // A fresh manual rework has no automatic-loop guard readings of its own.
      mr_rework_auto_cycles: null,
      mr_rework_auto_cap: null,
      milestones: null,
      milestones_completed: null,
      milestones_in_progress: null,
      milestones_candidate: null,
      stop_kind: null,
      stop_reason: null,
      failure_reason: null,
      health: "ok",
      health_reason: null,
      health_since: null,
      plan_md: null,
      claimed_at: null,
      started_at: null,
      finished_at: null,
      created_at: now,
      updated_at: now,
      // Issue #1727: a new run enters its first status at creation.
      status_since: now,
    };
    state.runs.set(newRun.id, newRun);
    return delay({ run: { ...newRun } }, 80);
  },

  // ── Owner completion decisions (PRD #1227 M4) ─────────────────────────────────
  // Demo-mode stubs for the three owner/admin decisions on a completion-BLOCKED run. These do
  // NOT replicate every server validation arm — just enough to satisfy the api key-set parity
  // guard and drive the demo: the demo caller owns every non-other-user run so a missing run is
  // the only 404; a 409 on a run that is not completion-blocked; and — for partial/accept — a
  // 409 when the fenced contract_revision no longer matches, plus a new revision N+1 with the
  // deferred/accepted history appended. `continue` just un-parks the hold; it DROPS the guidance
  // arg (the mock has nowhere to record it), which also keeps the method assignable to realApi's
  // wider type with no unused arg.
  continueCompletionDecision: async (id: string) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (run.completion_phase !== "blocked")
      throw new ApiError(409, "run is not completion-blocked");
    patchRun(id, {
      status: "queued",
      completion_phase: "reworking",
      hold_reason: null,
      hold_context: null,
      updated_at: new Date().toISOString(),
    });
    return delay({ run: { ...getRun(id)! } }, 80);
  },
  partialCompletionDecision: async (
    id: string,
    keep: string[],
    reason: string,
    contractRevision: number,
  ) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (run.completion_phase !== "blocked")
      throw new ApiError(409, "run is not completion-blocked");
    if ((run.completion_revision ?? 0) !== contractRevision)
      throw new ApiError(409, "the contract revision has changed; re-read and re-decide");
    const keepSet = new Set(keep);
    const alreadyDeferred = new Set((run.completion_deferred ?? []).map((d) => d.milestone_id));
    const newRev = (run.completion_revision ?? 0) + 1;
    const removed = (run.milestones ?? [])
      .filter((m) => !alreadyDeferred.has(m.id) && !keepSet.has(m.id))
      .map((m) => ({ milestone_id: m.id, reason, revision: newRev }));
    if (removed.length === 0)
      throw new ApiError(400, "a partial decision must remove at least one milestone");
    patchRun(id, {
      status: "queued",
      completion_phase: "reworking",
      hold_reason: null,
      hold_context: null,
      completion_revision: newRev,
      completion_deferred: [...(run.completion_deferred ?? []), ...removed],
      updated_at: new Date().toISOString(),
    });
    return delay({ run: { ...getRun(id)! } }, 80);
  },
  acceptCompletionDecision: async (
    id: string,
    criteria: string[],
    reason: string,
    contractRevision: number,
  ) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (run.completion_phase !== "blocked")
      throw new ApiError(409, "run is not completion-blocked");
    if ((run.completion_revision ?? 0) !== contractRevision)
      throw new ApiError(409, "the contract revision has changed; re-read and re-decide");
    const newRev = (run.completion_revision ?? 0) + 1;
    const wanted = new Set(criteria);
    const added = (run.milestones ?? [])
      .filter((m) => wanted.has(`${m.id}.c1`))
      .map((m) => ({
        id: `${m.id}.c1`,
        milestone_id: m.id,
        text: m.title,
        reason,
        revision: newRev,
      }));
    if (added.length === 0) throw new ApiError(400, "no known criterion to accept");
    patchRun(id, {
      status: "queued",
      completion_phase: "reworking",
      hold_reason: null,
      hold_context: null,
      completion_revision: newRev,
      completion_accepted: [...(run.completion_accepted ?? []), ...added],
      updated_at: new Date().toISOString(),
    });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  // Issue #754: resume an auto-lane run parked at `pool_wait` right now. Mirrors the
  // server: owner-scoped (the demo caller owns every non-other-user run) and
  // pool_wait-ONLY — a 409 ("run is not waiting for a pooled token") on any other
  // status, including a run already resumed to `queued` (so a second click 409s, the
  // idempotent-ish contract the panel's inline "no longer waiting" note relies on).
  // On success the run moves to `queued`, which is what un-parks it.
  resumeRunNow: async (id: string) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (run.status !== "pool_wait")
      throw new ApiError(409, "run is not waiting for a pooled token");
    patchRun(id, { status: "queued", updated_at: new Date().toISOString() });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  // Issue #3607: the owner's choice on a Codex policy hold. Mirrors the server's fences:
  // the run must be paused on that hold, the mode must be one the episode offers, and
  // expected_episode_id must name the current episode; otherwise the 409 the panel shows.
  resumePolicyHold: async (id: string, body: PolicyHoldResumeRequest) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    const hold = run.policy_hold;
    if (run.status !== "paused" || run.hold_reason !== "codex_policy_hold" || !hold ||
      hold.outcome_id !== body.expected_episode_id || !(hold.resume_modes ?? []).includes(body.mode))
      throw new ApiError(409, "policy hold changed or does not match this mode; refresh the run and choose again");
    const now = new Date().toISOString();
    patchRun(id, { status: "queued", hold_reason: null, updated_at: now, status_since: now,
      policy_hold: { ...hold, resolved_at: now, resume_modes: [],
        pending_fresh: body.mode === "fresh_one_claim",
        continuation_mode: body.mode === "preserve" ? "same_conversation" : "fresh_from_saved_work" } });
    return delay({ run: { ...getRun(id)! } }, 120);
  },

  // PRD #1190: request a pause / withdraw one. Route through the engine's handleInput so
  // the mock enforces the SAME contract the web is built against (the 409s for a non-
  // running run and an unpausable kind, the boundary rule, the running → paused park).
  pauseRun: async (id: string, mode: "milestone" | "now") => {
    if (!getRun(id)) throw new ApiError(404, "run not found");
    const rejection = handleInput(id, "pause", mode);
    if (rejection) throw new ApiError(rejection.status, rejection.message);
    return delay({ server_side: false }, 120);
  },
  cancelPause: async (id: string) => {
    if (!getRun(id)) throw new ApiError(404, "run not found");
    const rejection = handleInput(id, "pause_cancel", "");
    if (rejection) throw new ApiError(rejection.status, rejection.message);
    return delay({ server_side: false }, 120);
  },

  // PRD #1190 (D14): resume a `paused` run via the widened /resume-now endpoint. Mirrors
  // ResumePausedRun — paused → queued (the mock has no budget clock to bank, but the
  // transition is what un-parks it). Also accepts pool_wait and the supported recovery
  // holds; a disk hold requires explicit NULL retry timing. Owner-scoped; a second click
  // after the run is queued gets a 409 naming its status.
  resumeRun: async (id: string) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (id.startsWith("run-memory-hold") && mockScenario() === "memory-hold-nonowner")
      throw new ApiError(404, "run not found");
    if (id.startsWith("run-forge-") && mockScenario() === "forge-hold-nonowner")
      throw new ApiError(404, "run not found");
    const forgeHeld = run.status === "recovery_wait" && run.recovery_wait_cause === "forge_unreachable" && run.recovery_retry_not_before === null;
    const memoryHeld = run.status === "recovery_wait" && run.recovery_wait_cause === "worker_memory_pressure";
    const spendLimitHeld = run.status === "recovery_wait" && run.recovery_wait_cause === "anthropic_spend_limit";
    const diskHeld = diskWaitMode(run) === "held";
    if (run.status !== "paused" && run.status !== "pool_wait" && !memoryHeld && !forgeHeld && !diskHeld && !spendLimitHeld)
      throw new ApiError(409, `run is ${run.status}`);
    const iterationHeld = run.status === "paused" && run.hold_reason === "iteration_budget_exhausted";
    const diskWallLimited = diskHeld && run.kind !== "chat" && run.kind !== "judge" &&
      run.interactive !== true && run.started_at != null;
    if (iterationHeld || diskWallLimited) {
      const total = run.budget_total_seconds ??
        (run.budget_wall_seconds ?? 6 * 3600) + (run.budget_extension_seconds ?? 0) + (run.budget_finalize_seconds ?? 0);
      if (run.budget_used_seconds != null && total - run.budget_used_seconds <= 0)
        throw new ApiError(409, `this run is out of time; extend it to resume: uzi run extend ${id} --by 2h`);
    }
    // Issue #3181: mirrors the server's ErrRunHoldSettling refusal; an unsettled hold resumes.
    const switchHold = credentialSwitchHold(run);
    if (switchHold === "settling") throw new ApiError(409, CREDENTIAL_SWITCH_SETTLING_REFUSAL);
    // PRD #3522: an owner resume of a reserve hold records the override until the next weekly
    // reset (the mock stands in with seven days).
    const reserveHeld = run.status === "paused" && run.hold_reason === "weekly_reserve";
    patchRun(id, { status: "queued", updated_at: new Date().toISOString(),
      ...(iterationHeld ? { hold_reason: null, hold_context: null, status_since: new Date().toISOString() } : {}),
      ...(reserveHeld
        ? { hold_reason: null, reserve_exempt_until: new Date(Date.now() + 7 * 24 * 3600 * 1000).toISOString() }
        : {}),
      // The held-only projection disappears on Resume; the API owns the fresh episode.
      ...(forgeHeld ? { recovery_wait_cause: null, recovery_retry_not_before: null,
        recovery_wait_phase: null, publication_hold_reason: undefined, publication_wait_started_at: undefined,
        health_reason: "Owner resumed one bounded forge attempt; origin cooldown and other admission limits may still block execution.",
      } : {}),
      ...(memoryHeld ? { memory_hold: undefined, recovery_wait_cause: null, recovery_retry_not_before: null } : {}),
      ...(spendLimitHeld ? { recovery_wait_cause: null, recovery_retry_not_before: null } : {}),
      ...(diskHeld ? { recovery_wait_cause: null, recovery_retry_not_before: null,
        recovery_wait_phase: null, health: "ok", health_reason: null, health_since: null } : {}),
      ...(switchHold === "unsettled" ? { hold_reason: null, status_since: new Date().toISOString() } : {}),
      ...(!diskHeld && run.hold_reason === "provider_unavailable" ? {
        provider_park_count: 0, provider_park_streak_started_at: null, can_stop_at_provider_hold: false,
      } : {}),
    });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  // PRD #320 M6: bump this run to the front of the queue, or clear that override.
  // Mirrors the server: owner-scoped (the demo caller owns every non-other-user run)
  // and QUEUED-ONLY (409 on a non-queued run, exactly like the real endpoint). Clearing
  // the override returns the run to its NATURAL class — "background" for the kinds that
  // demote (judge/self_improve), "normal" otherwise — since the mock has no live rank
  // machinery; the "restored" grace state is a seed, not something undo produces here.
  expediteRun: async (id: string, expedite: boolean) => {
    const run = getRun(id);
    if (!run) throw new ApiError(404, "run not found");
    if (run.status !== "queued") throw new ApiError(409, "run is not queued");
    const natural: RunPriority =
      run.kind === "self_improve" || run.kind === "judge" ? "background" : "normal";
    patchRun(id, { priority: expedite ? "expedited" : natural });
    return delay({ run: { ...getRun(id)! } }, 80);
  },

  getRunMessages: async (id: string, afterSeq = 0) => {
    const log = state.messages.get(id);
    if (!log) throw new ApiError(404, "run not found");
    return delay({ messages: log.filter((m) => m.seq > afterSeq).map((m) => ({ ...m })) }, 60);
  },
  // PRD #95 steer queue (M2 seeds demo data across delivery states so M3's
  // SteerQueueCard renders every chip). A run with no sample inputs returns an empty
  // queue; a missing run 404s (which the card treats as "no queue", never an error).
  getRunInputs: async (id: string) => {
    if (id.startsWith("run-forge-") && mockScenario() === "forge-hold-nonowner")
      throw new ApiError(404, "run not found");
    if (id.startsWith("run-memory-hold") && mockScenario() === "memory-hold-nonowner")
      throw new ApiError(404, "run not found");
    if (!getRun(id)) throw new ApiError(404, "run not found");
    const inputs = (mockRunInputs[id] ?? []).map((i) => ({ ...i }));
    return delay({ inputs }, 60);
  },
  // Fresh resume (issue #4628) demo: a run held at recovery_wait previews as available, any other run
  // as ineligible; a start succeeds. No selection or request id is validated.
  getFreshResumePreview: async (id: string) => {
    const r = getRun(id);
    if (!r) throw new ApiError(404, "run not found");
    if (r.status !== "recovery_wait") return delay({ status: "ineligible" as const, uncovered_generations: [], notes: [] }, 60);
    return delay({
      status: "available" as const, selection_token: "mock-selection-token",
      evidence_generation: 2, claim_generation: 3, kind: "checkpoint_ref" as const,
      checkpoint_ref: `refs/uzi-checkpoints/agent/issue-${r.issue_iid ?? 0}`,
      sha: "0123456789abcdef0123456789abcdef01234567", uncovered_generations: [3], notes: [],
    }, 60);
  },
  startFreshResume: async (id: string, body: { selection_token: string; request_id: string }) => {
    if (!getRun(id)) throw new ApiError(404, "run not found");
    return delay({
      id: "00000000-0000-0000-0000-00000000f001", run_id: id, request_id: body.request_id, state: "pending", replay: false,
      evidence_generation: 2, kind: "checkpoint_ref", sha: "0123456789abcdef0123456789abcdef01234567",
      admission_deadline: new Date(Date.now() + 5 * 60_000).toISOString(),
    }, 60);
  },
  // PRD #1296 M5 (D6/D7): the owner-scoped recovery aggregate. Demo mode shows a
  // realistic AVAILABLE archive for a failed run so the "Recovery archives" section
  // renders its committed-history + secret-review copy and the enabled download; every
  // other run reports the honest supported-but-empty aggregate (which renders nothing
  // unless the run actually failed). A missing run 404s, which the section treats as
  // "no recovery data".
  getRunArchives: async (id: string) => {
    const r = getRun(id);
    if (!r) throw new ApiError(404, "run not found");
    // An ordinary run's capture id is its position among the ordinary runs, so registering or dropping
    // eval trial runs never moves it; a trial run's is derived from its own id.
    const capId =
      r.kind === "eval_trial"
        ? `00000000-0000-0000-0001-${r.id.slice(-12)}`
        : `00000000-0000-0000-0000-${([...state.runs.values()].filter((x) => x.kind !== "eval_trial").map((x) => x.id).indexOf(id) + 1).toString(16).padStart(12, "0")}`;
    if (r.status === "failed" && !discardedCaptures.has(capId)) {
      return delay(
        {
          supported: true,
          legacy: false,
          has_open_hold: true,
          counts: {
            preparing: 0,
            uploading: 0,
            available: 1,
            needs_action: 0,
            expired: 0,
            discarded: 0,
          },
          archives: [
            {
              id: capId,
              run_id: id,
              hold_id: `${id}-hold1`,
              state: "available",
              source_sha: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
              attempted_head_sha: "f0e1d2c3b4a5968778695a4b3c2d1e0f01234567",
              byte_size: 4718592,
              checksum: "3f786850e387550fdab836ed7e6dc881de23001b3f786850e387550fdab836ed7e6d",
              prerequisite_closure: {
                state: "pinned", pin_ref: `refs/uzi-prereq/${capId}`,
                pin_tip: "1111111111111111111111111111111111111111",
                absence_unconfirmed: false, cleanup_exhausted: false,
                updated_at: new Date(Date.now() - 3_600_000).toISOString(),
              },
              prerequisite_shas: ["9988776655443322110099887766554433221100"],
              created_at: new Date(Date.now() - 3_600_000).toISOString(),
              expires_at: new Date(Date.now() + 6 * 86_400_000).toISOString(),
            },
          ],
        },
        60,
      );
    }
    return delay(
      {
        supported: true,
        legacy: false,
        has_open_hold: false,
        counts: {
          preparing: 0,
          uploading: 0,
          available: 0,
          needs_action: 0,
          expired: 0,
          discarded: 0,
        },
        archives: [],
      },
      60,
    );
  },
  // Issue #2545: one acknowledged held-work publication for the failed mock run
  // workflow-scope run; every other run has none.
  getRunHeldPublications: async (id: string) => {
    const r = getRun(id);
    if (!r) throw new ApiError(404, "run not found");
    const publications =
      id === "c57b3989-105a-4e08-bf74-77ebc28e5a03" && r.status === "failed"
        ? [
            {
              id: "pub-mock-1",
              run_id: id,
              generation: 1,
              ref: `refs/uzi-held/${id}/1`,
              tip: "7c1d90ab34e25f68a1b3c4d5e6f708192a3b4c5d",
              state: "acknowledged",
              created_at: new Date(Date.now() - 3_600_000).toISOString(),
              acknowledged_at: new Date(Date.now() - 3_000_000).toISOString(),
              expires_at: new Date(Date.now() + 6 * 86_400_000).toISOString(),
            },
          ]
        : [];
    return delay({ publications }, 80);
  },
  // PRD #1349 M6 (D7/D8): the owner-wide custody hold listing + aggregate the Held work card and
  // the Workers resolution surface read. Rich under ?mock=custody; empty otherwise so the
  // alert self-hides and the other demos stay clean.
  getRecoveryHolds: async () => delay(custodyResponse(), 80),
  // PRD #1296 / #1349 M6 (D7/D9): delete one recovery ARCHIVE artifact. Artifact cleanup
  // only — it does NOT disposition the parent hold. Persisted so the capture stays gone on
  // the run view's reload.
  discardRunArchive: async (runId: string, captureId: string) => {
    if (!getRun(runId)) throw new ApiError(404, "run not found");
    discardedCaptures.add(captureId);
    return delay({ discarded: true }, 80);
  },
  // PRD #1349 M5/M6 (D7/D9): discard one exact custody hold — the possible-only-copy source
  // disposition. Removes it from the owner listing so the surface reflects the discard on the
  // next poll. Mirrors the server: an unknown hold in the custody scenario 404s.
  discardHold: async (runId: string, holdId: string) => {
    const exists = currentCustodyHolds().some((h) => h.id === holdId && h.run_id === runId);
    if (!exists) throw new ApiError(404, "hold not found");
    discardedHolds.add(holdId);
    return delay({ discarded: true }, 80);
  },
  submitRunInput: async (
    id: string,
    kind: RunInputKind,
    body = "",
    selection?: AgentSelectionInput,
    overrideCapabilities?: boolean,
    _discardPendingOutcome?: boolean,
    expectedGateRevision?: number,
    reset?: MilestoneResetOptions,
  ) => {
    if (id.startsWith("run-memory-hold") && mockScenario() === "memory-hold-nonowner")
      throw new ApiError(404, "run not found");
    if (id.startsWith("run-forge-") && mockScenario() === "forge-hold-nonowner")
      throw new ApiError(404, "run not found");
    const current = getRun(id);
    if (!current) throw new ApiError(404, "run not found");
    // An eval's trial run is controlled through its eval: no owner input reaches it.
    if (current.kind === "eval_trial") {
      if (kind === "cancel" && isTerminalRun(current.status)) throw new ApiError(409, "run has already finished");
      const message = "this run is controlled through its eval; to stop it, cancel the eval";
      throw new ApiError(409, message, { error: message, reason: "eval_input_not_allowed" });
    }
    // The real endpoint also accepts Stop from CLI clients, outside the web input union.
    if ((kind as string) === "stop" && current.status === "paused" && current.hold_reason === "iteration_budget_exhausted")
      throw new ApiError(409, "Stop is unavailable for an iteration hold; Resume to keep working, or Cancel the run");
    // PRD #1795 D5: mirror the server's expected-revision contract. A revision on any kind
    // other than a plan verdict is a 400; a verdict bound to a revision the run no longer
    // shows (a different gate_revision, or no open gate at all) is the typed 409 with the
    // run's current revision, and nothing is applied.
    if (expectedGateRevision !== undefined) {
      if (kind !== "approve_plan" && kind !== "reject_plan" && kind !== "revise_plan") {
        throw new ApiError(400, "expected_gate_revision applies only to approve_plan, reject_plan and revise_plan");
      }
      const currentRevision = current.gate_revision ?? 0;
      if (current.status !== "awaiting_approval" || currentRevision !== expectedGateRevision) {
        const message = `the plan gate changed: this verdict was sent for revision ${expectedGateRevision}, the run is at revision ${currentRevision}`;
        throw new ApiError(409, message, {
          error: message,
          reason: "gate_revision_mismatch",
          current_gate_revision: currentRevision,
        });
      }
    }
    // UI demo consent checks only; worker checkpoint eligibility remains server-owned.
    if (kind === "approve_plan" && changedMilestones(current) && !reset) {
      throw new ApiError(409, "Milestone reset consent required", { reason: "milestone_reconciliation_required" });
    }
    if (reset && !current.reset_state_digest) {
      throw new ApiError(409, "Request a plan revision for a fresh checkpoint", { reason: "milestone_reconciliation_not_ready" });
    }
    if (reset && (kind !== "approve_plan" || reset.reconciliation.mode !== "reset" ||
      !changedMilestones(current) || !Array.isArray(current.milestones_candidate) ||
      !Number.isSafeInteger(expectedGateRevision) || (expectedGateRevision ?? 0) <= 0 ||
      !reset.reconciliation.reason.trim() ||
      reset.expected_reset_state_digest !== current.reset_state_digest ||
      reset.reconciliation.expected_completion_revision !== current.completion_revision)) {
      throw new ApiError(409, "Reset consent changed", { reason: "milestone_reconciliation_conflict" });
    }
    // PRD #88: the engine returns the refusals the real api answers with (a 409 for an
    // answer to a question that has moved on, a 400 for a malformed body) rather than
    // resolving 200 over a no-op. A mock that swallows a refusal is how a surface ends up
    // built against a laxer contract than the one that ships.
    const rejection = handleInput(id, kind, body);
    if (rejection) throw new ApiError(rejection.status, rejection.message);
    if (reset) {
      const before = { milestones_frozen: current.milestones, milestones_completed: current.milestones_completed,
        milestones_in_progress: current.milestones_in_progress, milestones_agents: current.milestones_agents,
        scope_ceiling: current.scope_ceiling, stop_kind: current.stop_kind, stop_reason: current.stop_reason,
        completion_contract: { accepted: current.completion_accepted, deferred: current.completion_deferred } };
      const after = { milestones_frozen: current.milestones_candidate, milestones_completed: [],
        milestones_in_progress: [], milestones_agents: [], scope_ceiling: null, stop_kind: null, stop_reason: null,
        completion_contract: { accepted: [], deferred: [] } };
      patchRun(id, { milestones: current.milestones_candidate, milestones_completed: [], milestones_in_progress: [],
        milestones_agents: [], scope_ceiling: null, stop_kind: null, stop_reason: null,
        completion_accepted: [], completion_deferred: [], completion_revision: current.completion_revision === null ? null : (current.completion_revision ?? 0) + 1,
        reset_state_digest: undefined,
        milestone_reconciliations: [{ gate_revision: expectedGateRevision, reason: reset.reconciliation.reason,
          created_at: new Date().toISOString(), before_state: before, after_state: after },
          ...(current.milestone_reconciliations ?? [])],
      });
    }
    // PRD #37: mirror the selection onto the run row so the mock's read-only
    // post-approval view has something to show.
    if (kind === "approve_plan" && selection) {
      patchRun(id, { agent_source: selection.source, agent_exclusions: selection.exclusions });
    }
    // PRD #84 M4 4c/4d: the "run without the capability" override clears the run's inferred
    // required_capabilities before approving, mirroring the server (the false-positive
    // correction). required_tools/size_class are display-only and untouched.
    if (kind === "approve_plan" && overrideCapabilities) {
      patchRun(id, { required_capabilities: [] });
    }
    return delay({ server_side: kind === "scope" }, 150);
  },

  adminListRuns: mockAdminListRuns,
};
