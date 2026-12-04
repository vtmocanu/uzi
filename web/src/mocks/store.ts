// In-memory store + event bus for mock mode. Mirrors the real system's one
// load-bearing rule: a message is PERSISTED first (appended to the run's log
// with the next gapless seq), then BROADCAST to any live mock sockets. The mock
// socket is therefore a live cache over this store, exactly like /api/ws is
// over Postgres, so useRunStream's replay/merge logic runs unmodified.

import type { Board, BoardPrefs, IssueProposal, LatestRun, Run, RunMessage, RunStatus, User, VaultMode, WsEvent } from "../lib/api";
import { seedUnifiedProgress } from "./data/unifiedProgress";
import { mockGatedCheckedMessages } from "./data/planCrossCheckGated";
import { overviewNextOtherRunOwners, overviewNextOwnAskingMessages, overviewNextRuns } from "./data/overviewNext";
import { remediationEvidenceRuns } from "./data/remediationEvidence";
import { deriveMockProgress, foreignCooldownRun } from "./runProgress";
import { issueKey } from "../lib/issueTrackerText";
import { mockScenario } from "./mockScenario";
import {
  mockAdmin,
  mockAwaitingMessages,
  mockBoards,
  mockBusyMessages,
  mockChatMessages,
  mockChatRuns,
  mockCrewMessages,
  mockCrewRuns,
  mockDegradedMessages,
  mockDoneMessages,
  mockFailedMessages,
  mockHistoryRuns,
  mockJobRuns,
  mockLaneMessages,
  mockLaneRuns,
  mockLimitWaitMessages,
  mockLiveMessages,
  mockLiveTokensMessages,
  mockOtherRunOwners,
  mockOtherUserRuns,
  mockProposals,
  mockRuns,
  mockSeededMessages,
  mockUnreadableQuestionMessages,
  issueTrackerScenario,
  mockLinkedBoard,
  mockLinkedMapping,
  mockLinkedRepo,
  mockLinkedRunId,
  mockLinkedRunIssue,
  mockUnmappedMapping,
  seedsLinkedRepo,
} from "./data";

export interface MockState {
  session: User | null;
  runs: Map<string, Run>;
  messages: Map<string, RunMessage[]>;
  boards: Map<string, Board>;
  // Per-user, per-repo board view preferences (PRD #196 M3), keyed by repo id. Mock
  // mode has a single session, so one map per repo is the whole per-account surface.
  // An absent entry is the pristine row { extra_labels: null, show_all: false } —
  // getBoardPrefs synthesizes it rather than seeding, so "never customised" and
  // "customised then emptied" stay distinguishable (Decision 9).
  boardPrefs: Map<string, BoardPrefs>;
  // Issue proposals from chat (PRD #39): keyed by proposal id, mutated by the
  // confirm/dismiss mock endpoints. The card in the transcript renders from its
  // run_message payload; this map is the authoritative status the actions update.
  proposals: Map<string, IssueProposal>;
  // Vault unlocked state (PRD #32). Starts unlocked so the demo is fully usable;
  // the Lock vault action flips it so the badge, banner, and "waiting for vault
  // unlock" run state are all browsable.
  vaultUnlocked: boolean;
  vaultMode: VaultMode;
  // Undefined uses the scenario's initial wrapper presence.
  vaultExists?: boolean;
}

// seedRun copies a fixture into the store with status_since defaulted to the fixture's own
// value, else its updated_at: the same backfill the issue #1727 migration applied to existing
// rows, so every stored run carries the field a current server always sends.
//
// PRD #2602: progress is derived the way the server's runToDTO derives it (runProgress.ts),
// unless the fixture pins one explicitly.
function seedRun(r: Run): Run {
  return {
    ...r,
    auto_approve_blocked_reasons: r.auto_approve_blocked_reasons ?? [],
    issue_input_reason: r.issue_input_reason ?? null,
    status_since: r.status_since ?? r.updated_at,
    progress: r.progress !== undefined ? r.progress : deriveMockProgress(r),
  };
}

function seed(): MockState {
  const runs = new Map<string, Run>();
  for (const r of mockRuns) runs.set(r.id, seedRun(r));
  // Chat conversations ride the same run + message maps (PRD #39).
  for (const r of mockChatRuns) runs.set(r.id, seedRun(r));
  // Crew-roster demo runs (PRD #95 M2): health-varied so every crew state renders.
  for (const r of mockCrewRuns) runs.set(r.id, seedRun(r));
  // PRD #99 instance-lane demo runs: the only fixtures carrying a non-null
  // agent_instance, so they are the only ones that render the By-agent lane view as
  // anything other than legacy role lanes.
  for (const r of mockLaneRuns) runs.set(r.id, seedRun(r));
  // Generated terminal history (ux-tweaks item 3): what makes the runs page's date
  // grouping + "Show 50 more" reveal exhibitable. The distinct a015de00 UUID prefix
  // cannot collide with a hand-written fixture id.
  for (const r of mockHistoryRuns) runs.set(r.id, seedRun(r));
  // Other users' active runs (ux-tweaks amendment 2): in state.runs so an admin can
  // open them, but owned by other demo users — mockApi excludes them from the
  // caller-scoped listRuns/runsInProgressCount via mockOtherRunOwners.
  for (const r of mockOtherUserRuns) runs.set(r.id, seedRun(r));
  // PRD #1908: repo-less job runs (queued + completed with a hostile result).
  for (const r of mockJobRuns) runs.set(r.id, seedRun(r));
  // ?mock=overview-next (PRD #3878): more other-user runs (attributed through the owner
  // column, so they stay out of the caller-scoped listRuns) and a duplicate-MR own run.
  // Seeded only under the scenario so no other mock test or scenario changes.
  if (mockScenario() === "overview-next") {
    Object.assign(mockOtherRunOwners, overviewNextOtherRunOwners);
    for (const r of overviewNextRuns) runs.set(r.id, seedRun(r));
    // #4082: run-seeded carries this scenario's live code check (overviewNextCrossCheckActive),
    // which the server reports only for a lead that requires a code cross-check.
    const seeded = runs.get("run-seeded");
    if (seeded) runs.set(seeded.id, { ...seeded, code_cross_check_required: true });
  }
  // ?mock=remediation-evidence (issue #4976): two own runs on the secret-remediation adoption
  // hold. Their evidence is overlaid by mockApi.getRun only, never stored on the run.
  const remediationEvidence = mockScenario() === "remediation-evidence";
  if (remediationEvidence) for (const r of remediationEvidenceRuns) runs.set(r.id, seedRun(r));
  const messages = new Map<string, RunMessage[]>();
  // An empty log, like run-pool-wait's, so the run page's message read does not 404.
  if (remediationEvidence) for (const r of remediationEvidenceRuns) messages.set(r.id, []);
  messages.set("run-crew", mockCrewMessages.map((m) => ({ ...m })));
  messages.set("run-lanes", mockLaneMessages.map((m) => ({ ...m })));
  messages.set("run-busy", mockBusyMessages.map((m) => ({ ...m })));
  // PRD #237: a running run mid-first-turn — per-call `usage` frames but no result frame,
  // so the usage panel's LIVE / in-flight token section renders before anything is billed.
  messages.set("run-live-tokens", mockLiveTokensMessages.map((m) => ({ ...m })));
  // Same stream, degraded health — see the run-stalled comment in data.ts.
  messages.set("run-stalled", mockBusyMessages.map((m) => ({ ...m })));
  messages.set("run-degraded", mockDegradedMessages.map((m) => ({ ...m })));
  messages.set("run-done", [...mockDoneMessages]);
  // closed-MR run is a completed run (its MR was later closed unmerged); reuse the
  // done stream so it also shows the run-view usage surfaces (PRD #40 web-ux).
  messages.set("c57b3989-105a-4e08-bf74-77ebc28e5a02", [...mockDoneMessages]);
  // run-ci-halted (PRD #1650 D3a) is a completed run too; the CI halt is board-card state,
  // not a feed row, so the done stream is enough to open its run view.
  messages.set("run-ci-halted", [...mockDoneMessages]);
  messages.set("run-awaiting", [...mockAwaitingMessages]);
  // PRD #3708: the gated runs. The checked run's feed carries its three candidates; the
  // in-progress run has no plan yet, so an empty log opens its view.
  messages.set("run-gated-checked", mockGatedCheckedMessages.map((m) => ({ ...m })));
  messages.set("run-gated-checking", []);
  // PRD #209 M5: the seeded-plan demo run. Its plan rides run.plan_md (SeededPlanPanel),
  // NOT a feed message, so this log carries none — see mockSeededMessages.
  messages.set("run-seeded", mockSeededMessages.map((m) => ({ ...m })));
  // PRD #88: the run parked on a question the UI cannot render. Seeded rather than
  // scripted, so the empty state is reachable by URL without walking the journey.
  messages.set("run-unreadable-question", [...mockUnreadableQuestionMessages]);
  messages.set("c57b3989-105a-4e08-bf74-77ebc28e5a01", [...mockFailedMessages]);
  // PRD #35: the only stream carrying `limit_wait` / `limit_hit` rows. The
  // degraded-countdown fixture shares it — the rows are the same shape and it exists
  // for the run-row states (expired stamp, 7-day window, suppressed attempt), not for
  // a different feed.
  messages.set("run-limit-wait", [...mockLimitWaitMessages]);
  messages.set("run-limit-wait-due", mockLimitWaitMessages.map((m) => ({ ...m })));
  // Issue #754: the pool-empty parked run. Empty log — a pool_wait hold carries no
  // usage-limit feed rows (it is not a usage-limit park), and an empty log opens the
  // run view without a 404 (getRunMessages 404s an unseeded id).
  messages.set("run-pool-wait", []);
  for (const r of mockRuns) {
    if (r.recovery_wait_cause === "worker_memory_pressure" || r.recovery_wait_cause === "anthropic_spend_limit") messages.set(r.id, []);
  }
  // PRD #1732: the runs held on credential_disabled. Empty logs, like the pool hold: the
  // hold carries no feed rows of its own, and an empty log opens the run view.
  messages.set("run-cred-disabled", []);
  messages.set("run-cred-disabled-codex", []);
  messages.set("run-cred-reset", []);
  // Issue #3181: the token-switch holds, empty logs for the same reason.
  messages.set("run-cred-switch-settling", []);
  messages.set("run-cred-switch-unsettled", []);
  // PRD #1064 M3: run-live opens on an in-progress milestone (milestones_in_progress:
  // ["hb-2"]); seed ONE tool_use frame so the run view's client-side latestActivity is
  // non-null and the "now" strip renders at open, not just the board/list current_activity
  // DTO. Copied so the script's appends never mutate the shared fixture.
  messages.set("run-live", mockLiveMessages.map((m) => ({ ...m })));
  messages.set("run-cancelled", []);
  messages.set("c57b3989-105a-4e08-bf74-77ebc28e5a04", []);
  // The never-judged control fixture (PRD #119): a terminal run with no review AND no
  // pending judge, so the run page's unchanged "hasn't been judged yet" empty state and
  // its live Run-judge button stay demoable — pool-tuning run used to be that fixture and now
  // carries a scheduled judge. An empty log rather than no entry: getRunMessages 404s on
  // an unseeded id, which the real API does not do for a run that exists.
  messages.set("run-unjudged", []);
  // PRD #3257 M2: the judge-skipped fixture, an empty log for the same reason.
  messages.set("run-judge-skipped", []);
  for (const s of ["claude", "codex", "unusable", "unmapped"]) messages.set(`run-judge-skipped-provider-${s}`, []);
  // Generated history runs reuse the done transcript (the closed-MR run precedent
  // above): opening one from the past list shows a full run view, not a 404 alert.
  // Shared row objects, same as closed-MR run — nothing mutates a seeded message.
  for (const r of mockHistoryRuns) messages.set(r.id, [...mockDoneMessages]);
  // Other users' runs: the running one shows the busy stream, the queued one an
  // empty log (a queued run has no transcript yet) — both open without a 404.
  messages.set("run-mira-embed", mockBusyMessages.map((m) => ({ ...m })));
  messages.set("run-andrei-queued", []);
  // ?mock=overview-next runs open without a 404 (empty logs).
  for (const r of overviewNextRuns) if (runs.has(r.id)) messages.set(r.id, []);
  // PRD #4040: the viewer's own asking run carries the question its excerpt quotes.
  if (runs.has("run-ov-own-asking")) messages.set("run-ov-own-asking", overviewNextOwnAskingMessages.map((m) => ({ ...m })));
  // Job runs: empty logs, so both open without a 404 (their deliverable is the result panel).
  for (const r of mockJobRuns) messages.set(r.id, []);
  for (const [id, log] of Object.entries(mockChatMessages)) messages.set(id, log.map((m) => ({ ...m })));
  seedUnifiedProgress(runs, messages);
  // ?mock=maintenance (PRD #3454): every queued fixture is held back by maintenance mode, as
  // the server derives queue_reason for a queued, never-claimed run while the pause is on.
  const maintenance = mockScenario() === "maintenance";
  if (maintenance) {
    for (const r of runs.values()) if (r.status === "queued") r.queue_reason = "maintenance";
  }
  // ?mock=weekly-reserve (PRD #3522): queued fixtures are held by the weekly usage reserve and
  // owner-paused fixtures read as parked by it (resuming one records the override).
  if (mockScenario() === "weekly-reserve") {
    for (const r of runs.values()) {
      if (r.status === "queued") {
        r.queue_reason = "weekly_reserve";
        r.reserve_hold_reason = "weekly usage reserve: 85% >= 80%";
      } else if (r.status === "paused" && !r.hold_reason) {
        r.hold_reason = "weekly_reserve";
      }
    }
  }
  // ?mock=account-cooldown: owner wait, foreign redaction and an independent wall warning.
  if (mockScenario() === "account-cooldown") {
    for (const id of ["run-live", "run-mira-embed", "run-stalled"]) {
      const r = runs.get(id);
      if (!r) continue;
      r.harness = "codex";
      r.model = null;
      r.health = id === "run-stalled" ? "slow" : "waiting_account_cooldown";
      r.account_cooldown_class = id === "run-live" ? "rate_limit" : "overload";
      r.account_cooldown_eligible_at = new Date(Date.now() + 300_037).toISOString();
      r.health_reason = id === "run-stalled" ? "near timeout" : "waiting for account cooldown";
      if (id === "run-stalled") r.deadline_at = new Date(Date.now() + 60_000).toISOString();
      r.progress = deriveMockProgress(r);
    }
  }
  // ?mock=overview-calm (PRD #3878): the viewer has active runs but nothing needs a decision,
  // so the default Overview's decision card stays hidden. Drop every own run that could list
  // as one: a plan/question wait, a parked run, a finished run with a pull request, or a run
  // whose weekly-limit block is warning tier. (The mock graph cannot import lib/overview, so
  // mockApi.overviewCalm.test.ts checks the result against overviewDecisions.)
  if (mockScenario() === "overview-calm") {
    const decisionStatus = new Set<string>([
      "awaiting_approval", "awaiting_input", "awaiting_followup",
      "paused", "limit_wait", "pool_wait", "recovery_wait",
    ]);
    for (const r of runs.values()) {
      if (r.id in mockOtherRunOwners) continue;
      // PRD #4123: a warning-tier weekly-limit block lists as a `limit` decision too.
      if (decisionStatus.has(r.status) || r.mr_iid != null || r.weekly_limit?.tier === "warning") runs.delete(r.id);
    }
  }
  const proposals = new Map<string, IssueProposal>();
  for (const p of mockProposals) proposals.set(p.id, { ...p });
  const boards = new Map<string, Board>();
  for (const [id, b] of Object.entries(mockBoards)) {
    boards.set(id, {
      ...b,
      columns: [...b.columns],
      cards: b.cards.map((c) => ({
        ...c,
        latest_run: c.latest_run ? {
          ...c.latest_run,
          auto_approve_blocked_reasons: c.latest_run.auto_approve_blocked_reasons ?? [],
          ...(maintenance && c.latest_run.status === "queued" ? { queue_reason: "maintenance" as const } : {}),
        } : null,
      })),
    });
  }
  // ?mock=issue-tracker-linked / issue-tracker-unmapped / issue-tracker-state-machine (PRD #4173 M8): the linked repo's
  // board with keyed cards placed by its State mapping, and one finished run on ATL-23
  // (a copy of run-done without its one-off fixtures), so the runs list and the issue page
  // show issue keys.
  const issueTracker = issueTrackerScenario(mockScenario());
  if (seedsLinkedRepo(issueTracker)) {
    const mapping = issueTracker === "issue-tracker-unmapped" ? mockUnmappedMapping : mockLinkedMapping;
    const linkedBoard = mockLinkedBoard(mockLinkedRepo, mapping);
    boards.set(mockLinkedRepo.id, linkedBoard);
    const done = runs.get("run-done");
    if (done) {
      const { completion_pending: _pending, semantic_drift: _drift, ...base } = done;
      const key = issueKey(mockLinkedRepo.issue_tracker_link?.project_short_name ?? "", mockLinkedRunIssue.n);
      const seeded = {
        ...base,
        id: mockLinkedRunId,
        repo_id: mockLinkedRepo.id,
        issue_iid: mockLinkedRunIssue.n,
        issue_key: key,
        issue_title: mockLinkedRunIssue.title,
        issue_description: "Uploads that fail on a weak signal should retry on their own.",
        branch: `agent/issue-${mockLinkedRunIssue.n}`,
        mr_web_url: `${mockLinkedRepo.web_url}/-/merge_requests/7`,
        mr_iid: 7,
        mr_state: "opened",
      };
      runs.set(mockLinkedRunId, seeded);
      messages.set(mockLinkedRunId, [...mockDoneMessages]);
      // The ATL-23 card shows that run, as the server's board does for an issue's latest run.
      const card = linkedBoard.cards.find((c) => c.iid === mockLinkedRunIssue.n);
      if (card) {
        card.latest_run = {
          id: seeded.id, status: seeded.status, mr_iid: seeded.mr_iid, mr_web_url: seeded.mr_web_url,
          mr_state: seeded.mr_state, failure_reason: seeded.failure_reason, fail_origin: seeded.fail_origin ?? null,
          stop_kind: seeded.stop_kind, stop_reason: seeded.stop_reason, health: seeded.health,
          health_reason: seeded.health_reason, health_since: seeded.health_since,
          owner_name: "Robin Diaz", worker_name: seeded.worker_name ?? null, is_mine: true, run_count: 1,
          first_started_at: seeded.first_started_at ?? null, finished_at: seeded.finished_at,
          auto_approve_blocked_reasons: [], created_at: seeded.created_at, updated_at: seeded.updated_at,
        };
      }
    }
  }
  if (mockScenario() === "account-cooldown") {
    for (const board of boards.values()) for (const card of board.cards) {
      const r = card.latest_run && runs.get(card.latest_run.id);
      if (!r?.account_cooldown_class || !card.latest_run) continue;
      const projected = card.latest_run.is_mine ? r : foreignCooldownRun(r);
      card.latest_run = { ...card.latest_run, health: projected.health, health_reason: null,
        ...(card.latest_run.is_mine ? { account_cooldown_class: r.account_cooldown_class,
          account_cooldown_eligible_at: r.account_cooldown_eligible_at } : {}) };
    }
  }
  // Auth is instant/fake in mock mode: the session starts signed in as admin so
  // the whole app is browsable with zero steps. Logout still works (and any
  // login/register signs straight back in).
  return {
    session: { ...mockAdmin },
    runs,
    messages,
    boards,
    boardPrefs: new Map<string, BoardPrefs>(),
    proposals,
    vaultUnlocked: true,
    vaultMode: "protected",
  };
}

export const state: MockState = seed();

// Material-only projection: policy remains owned by mockApi/settings.ts.
// Read on demand so store initialization never depends on a scenario or domain.
export function mockVaultMaterial(passwordless: boolean) {
  const mode = state.vaultMode;
  const exists = state.vaultExists ?? !passwordless;
  return {
    mode,
    exists,
    unlocked: mode === "protected" && exists && state.vaultUnlocked,
  };
}

// ── Event bus (one channel per run, like the WS hub) ─────────────────────────

type Listener = (frame: WsEvent) => void;
const listeners = new Map<string, Set<Listener>>();

export function subscribe(runId: string, fn: Listener): () => void {
  let set = listeners.get(runId);
  if (!set) {
    set = new Set();
    listeners.set(runId, set);
  }
  set.add(fn);
  return () => {
    set!.delete(fn);
  };
}

function broadcast(runId: string, frame: WsEvent) {
  for (const fn of listeners.get(runId) ?? []) fn(frame);
}

// ── Persist-first primitives ─────────────────────────────────────────────────

export function appendMessage(
  runId: string,
  kind: string,
  agent: string | null,
  payload: unknown,
  // PRD #99: optional so every existing caller keeps its NULL-instance behaviour,
  // but present so a mock broadcast CAN carry a lane identity. Without it the mock
  // socket could only ever append role-keyed frames, and the live path this PRD
  // cares about most — a new agent_instance opening a new lane mid-run — had no way
  // to be exercised in mock mode.
  attribution: { instance?: string | null; label?: string | null } = {},
): RunMessage {
  const log = state.messages.get(runId) ?? [];
  const msg: RunMessage = {
    seq: (log[log.length - 1]?.seq ?? 0) + 1,
    kind,
    agent,
    agent_instance: attribution.instance ?? null,
    agent_label: attribution.label ?? null,
    payload,
    created_at: new Date().toISOString(),
  };
  log.push(msg);
  state.messages.set(runId, log);
  broadcast(runId, { type: "message", ...msg });
  return msg;
}

// The LatestRun fields a board card MIRRORS from the run row. Enumerated rather than
// spread wholesale because LatestRun is a projection, not a subset: it carries derived
// fields (run_count, is_mine, owner_name, worker_name) that a run patch must never
// clobber, and Run carries a great deal a card has no business holding.
const CARD_MIRRORED_FIELDS = [
  "auto_approve_blocked_reasons",
  "status",
  // issue #321: the server-derived planning flag rides the card the same way status does,
  // so a scripted transition out of planning is reflected on the board card too.
  "is_planning",
  // issue #750/#2760: RunDTO carries is_revising too, so a scripted plan_revising / next
  // plan transition on the run is reflected on the board card like is_planning.
  "is_revising",
  "mr_iid",
  "mr_web_url",
  "mr_state",
  "failure_reason",
  "stop_kind",
  "fail_origin",
  "stop_reason",
  "health",
  "health_reason",
  "health_since",
  "deadline_at",
  // PRD #3454: the maintenance queue reason rides the card so the board badge agrees.
  "queue_reason",
  "account_cooldown_class",
  "account_cooldown_eligible_at",
  "codex_admission_class",
  "codex_admission_eligible_at",
  // PRD #1732 D14: the board projection sends hold_reason on every card, so a run parked
  // on (or released from) credential_disabled flips the card's badge along with its status.
  "hold_reason",
  "publication_hold_reason",
  // Issue #2004: the whole-run duration anchors the card carries.
  "first_started_at",
  "finished_at",
] as const;

// The other half of the partition: fields a card carries that a RUN PATCH must never
// write. `id` is the join key; `updated_at` is stamped by syncCards itself; the rest are
// projections the server computes for the board and that no run row holds.
const CARD_OWN_FIELDS = [
  "id",
  "updated_at",
  "owner_name",
  "worker_name",
  "is_mine",
  "run_count",
  "created_at",
] as const;

// 🔴 COMPILE-TIME EXHAUSTIVENESS, and it is the point of splitting the list in two.
//
// The two arrays above must PARTITION `keyof LatestRun`. Without this line the
// enumeration is correct only when written: a field added to LatestRun elsewhere
// produces NO conflict in a merge, NO type error, and NO failing test — the card simply
// stops mirroring it, silently. That is the same shape as an enumeration invalidated by
// something that moved in another file, which this repo has been bitten by before.
//
// If this stops compiling, LatestRun gained (or lost) a field: put it in exactly one of
// the two lists. Do NOT widen the type to make it build.
type UnpartitionedCardField = Exclude<
  keyof LatestRun,
  (typeof CARD_MIRRORED_FIELDS)[number] | (typeof CARD_OWN_FIELDS)[number]
>;
const _cardFieldsArePartitioned: UnpartitionedCardField extends never ? true : never = true;
void _cardFieldsArePartitioned;

// syncCards propagates a run patch onto any board card whose latest_run IS this run.
//
// 🔴 WITHOUT THIS THE DEMO CONTRADICTS ITSELF, measured in the browser: the board's
// attention strip read "1 run needs an answer" while the very card it linked to was
// badged "awaiting approval", because the strip comes from listRuns (live) and the card
// from the board fixture (frozen at seed). Not specific to PRD #88 — every scripted
// status transition has been invisible on the board since the mock was written; the
// clarification park is just the first one whose strip and card were on screen together
// to disagree out loud.
//
// It also makes the awaiting_input CARD reachable at all. The badge, the warn ring and
// needsHumanAttention are product code with unit tests, but the surface was un-driven
// end to end: no fixture seeds that status, so nothing but this sync can produce it.
function syncCards(runId: string, patch: Partial<Run>): void {
  for (const board of state.boards.values()) {
    for (const card of board.cards) {
      if (card.latest_run?.id !== runId) continue;
      const merged = { ...card.latest_run, updated_at: new Date().toISOString() };
      for (const key of CARD_MIRRORED_FIELDS) {
        if (key in patch) (merged as Record<string, unknown>)[key] = patch[key];
      }
      if (!merged.is_mine) {
        const run = state.runs.get(runId);
        if (run) {
          const projected = foreignCooldownRun(run);
          merged.health = projected.health;
        }
        delete merged.account_cooldown_class;
        delete merged.account_cooldown_eligible_at;
        delete merged.codex_admission_class;
        delete merged.codex_admission_eligible_at;
        delete merged.publication_hold_reason;
        if (merged.queue_reason !== "maintenance") delete merged.queue_reason;
        merged.health_reason = null;
      }
      card.latest_run = merged;
    }
  }
}

// Fields whose change asks the run view to RE-READ the run over REST, exactly as a real
// run-updated WS frame does (a "state" frame carries no authoritative data — it only
// triggers refreshRun; runStream.ts). A status change already qualifies; PRD #1064 M3
// adds the milestone + current_activity fields, because the run view's MilestoneRows
// (and its "now" strip) render from run.milestones / milestones_in_progress, which the
// mid-implement freeze mutates WITHOUT a status change. Without this broadcast that freeze
// updated the store but never reached the run view, so the strip never appeared live.
const RUN_VIEW_REFRESH_FIELDS: readonly (keyof Run)[] = [
  "status",
  "milestones",
  "milestones_completed",
  "milestones_in_progress",
  "current_activity",
];

export function patchRun(runId: string, patch: Partial<Run>): Run | undefined {
  const run = state.runs.get(runId);
  if (!run) return undefined;
  const now = new Date().toISOString();
  // Issue #1727: status_since moves only on a real status transition, to the same instant as
  // updated_at; any other write (an extend, a milestone freeze) keeps it, as the server does.
  // An explicit status_since in the patch wins.
  const statusChanged = "status" in patch && patch.status !== run.status;
  const next: Run = {
    ...run,
    ...patch,
    updated_at: now,
    status_since: "status_since" in patch ? patch.status_since : statusChanged ? now : run.status_since,
  };
  // PRD #2602: re-derive progress after every write (status, health, milestones and
  // planning all feed it), as every server RunDTO response does; an explicit patch wins.
  if (!("progress" in patch)) next.progress = deriveMockProgress(next);
  state.runs.set(runId, next);
  syncCards(runId, patch);
  // Broadcast a "state" frame when any refresh-worthy field actually changed. The frame
  // carries the CURRENT status (its value is ignored by the client, which re-reads over
  // REST) so a milestone-only patch still triggers the run view's refreshRun.
  const changed = RUN_VIEW_REFRESH_FIELDS.some((k) => k in patch && patch[k] !== run[k]);
  if (changed) {
    broadcast(runId, { type: "state", status: next.status as RunStatus });
  }
  return next;
}

export function getRun(runId: string): Run | undefined {
  return state.runs.get(runId);
}

// listMessages is a read-only view of a run's log. The engine derives from it rather
// than keeping a parallel counter, so a mock script folds the feed the same way the real
// UI does — the derivation IS the contract under test (PRD #88 D-L), and a second source
// of truth in the mock would be a place for the two to disagree.
export function listMessages(runId: string): readonly RunMessage[] {
  return state.messages.get(runId) ?? [];
}

let runCounter = 0;
export function nextRunId(): string {
  return `run-new-${++runCounter}`;
}

// ── Issue proposals (PRD #39) ────────────────────────────────────────────────

export function getProposal(id: string): IssueProposal | undefined {
  return state.proposals.get(id);
}

// putProposal upserts a proposal row (create on scheduleChatReply, mutate on
// confirm/dismiss). No broadcast — the card is driven by its run_message payload
// and the action's response, not a state frame.
export function putProposal(p: IssueProposal): IssueProposal {
  state.proposals.set(p.id, p);
  return p;
}

let proposalCounter = 0;
export function nextProposalId(): string {
  return `prop-new-${++proposalCounter}`;
}
