// Pure, framework-free board-card run logic (PRD #12 M3): the badge taxonomy, the
// "cancelled is not failure" heuristic, the start-run gate input, and the run-view
// link gate. Kept out of Board.tsx so the mapping is unit-tested in isolation
// (see runBadge.test.ts), the same split the run stream uses (runStream.ts).

import type {
  LatestRun,
  Run,
  Milestone,
  MilestoneAgent,
  QueueReason,
  RunHealth,
  RunPriority,
  StopKind,
} from "./apiTypes";
import { forgeWaitLabel, forgeWaitMode, forgeWaitPhase } from "./forgeCooldown";
import { diskWaitLabel, diskWaitMode, diskWaitDescription } from "./diskRecovery";
import { isTerminalRun } from "./runStatus";
import { forgeNounSentence, forgeNounLower, forgePlatform } from "./forgeNoun";
import { formatCountdown } from "./limitWait";
import { stripDisplayCell, stripUnsafeChars } from "./safeText";

// Tones mirror StatusPill's RUN_STATUS_TONES (ui.tsx) so one status renders one
// color everywhere: queue (queued), neutral (stopped/idle), info
// (claimed/running), warning (awaiting, limit_wait), ok (completed), danger
// (failure). Since PRD #35 that mirror is asserted by a test rather than only
// claimed here — see the RUN_STATUS_TONES agreement case in runBadge.test.ts.
export type BadgeTone =
  "neutral" | "queue" | "warning" | "danger" | "info" | "ok" | "plan";

// RunBadge is a card's primary status pill. kind "mr" is the completed-with-MR
// chip (rendered as a link to the merge request), carrying the derived MR-state
// variant; kind "badge" is a plain pill.
export type RunBadge =
  | { kind: "mr"; mrIid: number; mrState: MrChipState }
  | {
      kind: "badge";
      label: string;
      tone: BadgeTone;
      pulse: boolean;
      title?: string;
      // wrap lets a sentence-length label (the maintenance wait) wrap instead of
      // overflowing a narrow card; absent keeps the usual one-line pill.
      wrap?: boolean;
    };

// MrChipState is the MR chip's display variant (PRD #33 Decision 2, a
// derived-status pattern): the single enum every chip surface renders from, so raw
// forge state strings never scatter through components.
export type MrChipState = "open" | "merged" | "closed";

// mrChipState collapses a run's frozen mr_state hint into that variant. Display-only:
// only merged/closed get distinct rendering; opened / locked / unknown / NULL are
// "open" — the chip exactly as before this change (success criterion 2). mr_state is
// frozen per run and can be stale on a superseded run (only a stale "closed"
// misleads; "merged" is terminal), so callers scope any freshness claim to the board
// card and every surface's chip title says "as of last sync".
export function mrChipState(mrState: string | null | undefined): MrChipState {
  if (mrState === "merged") return "merged";
  if (mrState === "closed") return "closed";
  return "open";
}

// mrChipSuffix is the state word a chip appends after its "!N" — "" for open (so the
// chip is unchanged, SC2), " merged" / " closed" otherwise. Shared by all five chip
// surfaces so the wording is defined once.
export function mrChipSuffix(state: MrChipState): string {
  return state === "open" ? "" : ` ${state}`;
}

// mrChipTitle is the chip's hover title. Both the noun and the destination platform
// are per-forge (PRD #65 D2): "Merge request … on GitLab" vs "Pull request … on
// Forgejo", so the open title keeps naming the platform (a GitLab card reads exactly
// as it did pre-#65) without ever saying "GitLab" on a Forgejo card. merged/closed
// scope the claim to "as of last sync" (Decision 1: mr_state is frozen per run and
// only best-effort fresh).
export function mrChipTitle(state: MrChipState, forgeType: string): string {
  const noun = forgeNounSentence(forgeType);
  if (state === "merged") return `${noun} merged (as of last sync)`;
  if (state === "closed") return `${noun} closed unmerged (as of last sync)`;
  return `Open the ${forgeNounLower(forgeType)} on ${forgePlatform(forgeType)}`;
}

// isStoppedRun folds the cancelled nuance (PRD §1): a deliberate human stop is not
// breakage, so the board and RunsList style it calm/neutral, never rose. It reads
// the server-stamped stop_kind (PRD #33), so a live-poller plan reject carrying the
// user's VERBATIM reason is recognised too — the exact case the old exact-string
// heuristic could not. It covers status `cancelled` (which the server-side cancel
// path also stamps stop_kind for) and status `failed` carrying a HUMAN stop_kind.
//
// "human" is load-bearing since PRD #108 M5 added `auto_stopped` — see
// HUMAN_STOP_KINDS below.
//
// The `failed` guard is load-bearing: on the live path stop_kind is stamped at
// verdict enqueue, while the run is still awaiting_approval/running, and a
// reject-then-approve race can even COMPLETE a run that carries a stop_kind. So a
// non-terminal or completed run is never styled "stopped" just because a verdict was
// once queued — only a `failed`/`cancelled` run is.
// HUMAN_STOP_KINDS is the set isStoppedRun's calm styling actually means (PRD #108
// M5). Enumerated rather than null-tested BECAUSE a null test silently absorbed
// "auto_stopped": that run is `failed` with a non-null stop_kind, so before this
// change it rendered as a calm neutral "stopped" pill everywhere and dropped out of
// favicon.ts's attention set — the exact opposite of what an auto-stop means.
//
// An auto-stop is uzi killing a run because it was broken. That is breakage and its
// owner needs to see it. Listing the members means the NEXT stop_kind added has to
// make this choice deliberately instead of inheriting it.
//
// PRD #517 M4 made that deliberate choice for `stopped`: it is DELIBERATELY EXCLUDED.
// A graceful run stop lands status="completed" (green success), not a `failed`/
// `cancelled` run, so it must not render as a calm "stopped by human" pill — and
// isStoppedRun only ever consults this set for a `failed` run anyway. Excluding it
// keeps a gracefully-stopped completed run reading as the success it is.
const HUMAN_STOP_KINDS: ReadonlySet<StopKind> = new Set<StopKind>([
  "cancelled",
  "plan_rejected",
]);

export function isStoppedRun(
  status: string,
  stopKind: StopKind | null | undefined,
): boolean {
  if (status === "cancelled") return true;
  if (status === "failed" && stopKind != null && HUMAN_STOP_KINDS.has(stopKind))
    return true;
  return false;
}

export function isRejectedRun(status: string, failOrigin: string | null | undefined): boolean {
  return status === "failed" && failOrigin === "base_diverged";
}

// isPlanningRun reports whether a run is in its pre-approval PLANNING phase (issue
// #321). It trusts the server-computed is_planning boolean and only treats it as
// planning while the run is still `running` (is_planning is meaningful only then;
// an absent value — rollout skew — reads as not-planning).
export function isPlanningRun(run: { status: string; is_planning?: boolean }): boolean {
  return run.status === "running" && run.is_planning === true;
}

// isRevisingRun reports whether a run is actively RE-PLANNING after a revise (issue
// #750). It trusts the server-computed is_revising boolean but only treats it as
// revising while the run is still `awaiting_approval` — mirroring isPlanningRun's
// status guard. This gate is load-bearing: the server flag is NOT status-gated (it can
// linger on a run whose status has since moved), so combining it with the status is what
// keeps a revising run out of the human-attention grouping while it re-plans, and returns
// it to needs-approval the moment the next `plan` lands (is_revising flips false
// server-side). An absent value — rollout skew — reads as not-revising (`=== true`).
export function isRevisingRun(run: { status: string; is_revising?: boolean }): boolean {
  return run.status === "awaiting_approval" && run.is_revising === true;
}

// NON_COMPLETION_HOLDS is the single source for the server holds that are NOT completion
// states: the run's hold_reason names why a `paused` run waits, and each of these has its own
// presentation (badge, panel, announcement) instead of the Completion state panel. Every
// consumer (the StatusPill tone/label maps, effectiveRunStatus, needsHumanAttention, the
// overview park table, RunView's completion-panel and Resume gating) reads this table via the
// predicates below; fixtures/hold-reasons/presentation.json pins tone, label and
// owner-resumability against the Go CLI's copy of the same set.
//   - ownerResumable: the owner can Resume (or otherwise retry) it; false means it resolves on
//     its own or by another action (Enable a credential, add one, recover the work, a policy
//     decision).
//   - attention: counts toward needsHumanAttention (a needs-you state).
//   - afterCompletionPhase: effectiveRunStatus overlays it AFTER the completion_phase switch,
//     so a live completion phase wins; false overlays it ahead of that switch.
// The remaining fields keep each pre-existing reason's per-surface behavior exactly as it was
// before the set existed (the sites disagreed on membership, so the differences are explicit):
//   - completionEarlyReturn: while paused, CompletionStatePanel renders nothing at all.
//   - heldDeny: whether CompletionStatePanel's "held" test excludes the reason: "always",
//     "paused" (only while status is paused, the token-switch holds) or "never".
//   - historyParkLabel: IssueView history rows print parkLabel for a paused run.
//   - ownerActionsLink: LastRun links "View owner actions" for a paused run.
export const NON_COMPLETION_HOLDS = {
  credential_disabled: { tone: "warning", label: "waiting: credential disabled", ownerResumable: false, attention: false, afterCompletionPhase: true, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  credentials_reset: { tone: "warning", label: "waiting: credentials were reset", ownerResumable: false, attention: false, afterCompletionPhase: true, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  // PRD #4320 module 5: a provider-bound run whose next claim was refused (D9). Neither is owner-resumable:
  // the destination hold re-queues by itself once the operator allows the URL again; the stale hold is final
  // (the provider or its key changed after the run was created), so the owner cancels and starts a new run.
  provider_destination_not_allowed: { tone: "warning", label: "provider URL not allowed: waiting", ownerResumable: false, attention: false, afterCompletionPhase: true, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  provider_binding_stale: { tone: "warning", label: "provider binding changed: start a new run", ownerResumable: false, attention: false, afterCompletionPhase: true, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  provider_unavailable: { tone: "warning", label: "provider unavailable: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "always", historyParkLabel: false, ownerActionsLink: true },
  codex_policy_hold: { tone: "warning", label: "Codex policy hold", ownerResumable: false, attention: true, afterCompletionPhase: false, completionEarlyReturn: false, heldDeny: "never", historyParkLabel: true, ownerActionsLink: false },
  base_attestation_missing: { tone: "warning", label: "base unverified: owner hold", ownerResumable: false, attention: true, afterCompletionPhase: false, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  repo_agent_source_unavailable: { tone: "warning", label: "repo agents unreadable: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: false, heldDeny: "always", historyParkLabel: false, ownerActionsLink: false },
  credential_switch_settling: { tone: "warning", label: "settling: token switch", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: false, heldDeny: "paused", historyParkLabel: false, ownerActionsLink: true },
  credential_switch_unsettled: { tone: "warning", label: "held: token switch", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: false, heldDeny: "paused", historyParkLabel: false, ownerActionsLink: true },
  iteration_budget_exhausted: { tone: "warning", label: "Iteration limit reached", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "never", historyParkLabel: false, ownerActionsLink: true },
  // Issue #3250: the run's chosen model or effort cannot run on its harness. RunOverrideHoldPanel owns
  // Resume and Cancel; Resume retries only if the choice has become available on that harness.
  run_override_unavailable: { tone: "warning", label: "model choice unavailable: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "always", historyParkLabel: true, ownerActionsLink: true },
  // PRD #4416 M2: a secret variable version the run was given is missing or cannot be opened, so its output
  // cannot be masked. RunEnvHistoryHoldPanel owns Resume (re-attempts the claim, parks again while the
  // version is still missing) and Cancel.
  run_env_history_unavailable: { tone: "warning", label: "variable history unavailable: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "always", historyParkLabel: true, ownerActionsLink: true },
  // PRD #4540 M2: an organization-funded provider key's grant to the run's owner was revoked, so the
  // claim parked the run. Never auto-promoted; ProviderNotGrantedHoldPanel owns Resume (once an admin
  // restores access; the next claim decides again) and Cancel.
  provider_not_granted: { tone: "warning", label: "provider access revoked: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "always", historyParkLabel: true, ownerActionsLink: true },
  // Issue #3252: the runtime did not switch between the planning and implementation model or effort.
  // PhaseSwitchHoldPanel owns Resume (retries on a new claim) and Cancel.
  phase_switch_unavailable: { tone: "warning", label: "planning switch unavailable: owner hold", ownerResumable: true, attention: true, afterCompletionPhase: false, completionEarlyReturn: true, heldDeny: "always", historyParkLabel: true, ownerActionsLink: true },
} as const;

type NonCompletionHold = keyof typeof NON_COMPLETION_HOLDS;

function holdEntry(reason: string | null | undefined) {
  return reason != null && Object.prototype.hasOwnProperty.call(NON_COMPLETION_HOLDS, reason)
    ? NON_COMPLETION_HOLDS[reason as NonCompletionHold]
    : null;
}

export function isNonCompletionHold(reason: string | null | undefined): boolean {
  return holdEntry(reason) !== null;
}

export function completionPanelEarlyReturn(run: { status: string; hold_reason?: string | null }): boolean {
  return run.status === "paused" && holdEntry(run.hold_reason)?.completionEarlyReturn === true;
}

// completionPanelHeld: CompletionStatePanel's "held" test, true for any hold_reason the panel
// itself explains (completion_blocked, budget_exhausted, weekly_reserve, unknown values).
export function completionPanelHeld(run: { status: string; hold_reason?: string | null }): boolean {
  if (run.hold_reason == null) return false;
  const deny = holdEntry(run.hold_reason)?.heldDeny ?? "never";
  return !(deny === "always" || (deny === "paused" && run.status === "paused"));
}

export function historyShowsParkLabel(run: { status: string; hold_reason?: string | null }): boolean {
  return run.status === "paused" && holdEntry(run.hold_reason)?.historyParkLabel === true;
}

export function offersOwnerActionsLink(run: { status: string; hold_reason?: string | null }): boolean {
  return run.status === "paused" && holdEntry(run.hold_reason)?.ownerActionsLink === true;
}

export function isOwnerResumableHold(reason: string | null | undefined): boolean {
  return holdEntry(reason)?.ownerResumable === true;
}

// The tone and label maps StatusPill spreads into RUN_STATUS_TONES / RUN_STATUS_LABELS.
export const NON_COMPLETION_HOLD_TONES: Record<string, { tone: BadgeTone }> = Object.fromEntries(
  Object.entries(NON_COMPLETION_HOLDS).map(([k, v]) => [k, { tone: v.tone }]),
);
const NON_COMPLETION_HOLD_LABELS = Object.fromEntries(
  Object.entries(NON_COMPLETION_HOLDS).map(([k, v]) => [k, v.label]),
) as { [K in NonCompletionHold]: string };
export const NON_COMPLETION_HOLD_LABEL_MAP: Record<string, string> = NON_COMPLETION_HOLD_LABELS;
export const NON_COMPLETION_HOLD_REASONS: string[] = Object.keys(NON_COMPLETION_HOLDS);

// PARK_LABELS is today's wording for each parked (held, not working) effective status:
// the single source runBadge's pills and the PRD #2602 progress cell's parked text both
// use, so the board badge and the progress cell can never name one park two ways. The
// paused pill prefixes its "‖" glyph at the call site; the progress cell prints the bare
// label as screen-reader text, since the pill beside it already shows the park. The
// non-completion hold labels come from NON_COMPLETION_HOLDS.
const PARK_LABELS = {
  limit_wait: "limit wait",
  pool_wait: "waiting for pool",
  recovery_wait: "recovery wait",
  codex_idle_stall_retrying: "Codex idle stall retrying",
  codex_idle_stall_held: "Codex idle stall needs decision",
  codex_idle_stall_unknown: "Codex idle stall timing unknown",
  retained_recovery_retrying: "retained recovery retrying",
  retained_recovery_held: "retained recovery needs decision",
  retained_recovery_adoption_failed: "retained recovery integrity hold",
  retained_recovery_unknown: "retained recovery timing unknown",
  retained_continuation_unwitnessed: "unwitnessed continuation hold",
  worker_requeue_exhausted: "recovery needs decision",
  worker_memory_pressure: "memory pressure: owner hold",
  anthropic_spend_limit: "spend limit: owner hold",
  paused: "paused",
  provider_outage: "waiting for provider",
  completion_blocked: "Completion blocked",
  ...NON_COMPLETION_HOLD_LABELS,
} as const;

// parkLabel names a parked run's hold in today's words (PRD #2602 rule 3: "surfaces keep
// today's park wording"). It folds through effectiveRunStatus so a credential or
// completion hold (raw status "paused") and an exhausted recovery read as they do on the
// status pill. An unlisted status falls back to its de-underscored enum, never "".
export function parkLabel(run: Parameters<typeof effectiveRunStatus>[0] & Pick<Run, "recovery_wait_detail">): string {
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "retained_recovery_adoption_failed" && run.recovery_wait_detail === "source_end_declined") return "source-use end declined";
  const disk = diskWaitLabel(run);
  if (disk) return disk;
  const forge = forgeWaitLabel(run);
  if (forge) return forge;
  const eff = effectiveRunStatus(run);
  if (isReserveHeldPause(run) && eff === "paused") return RESERVE_PAUSED_LABEL;
  return (PARK_LABELS as Record<string, string>)[eff] ?? eff.replace(/_/g, " ");
}

// effectiveRunStatus is the status a run should RENDER as: "planning" while it is in
// its planning phase, "revising" while it is re-planning after a revise, else its raw
// status. This is the single seam every status surface flows through so the planning and
// revising phases render consistently (board card, StatusPill, list rows, issue-view
// history) without any surface re-deriving. planning is status=running and revising is
// status=awaiting_approval, so the two are mutually exclusive — order does not matter,
// but each is checked explicitly against its own guard.
export function effectiveRunStatus(
  run: {
    status: string;
    is_planning?: boolean;
    is_revising?: boolean;
    completion_phase?: "checking" | "reworking" | "blocked" | "";
    hold_reason?: string | null;
    recovery_wait_cause?: string | null;
    recovery_retry_not_before?: string | null;
    recovery_wait_phase?: string | null;
  },
): string {
  // The applied policy hold takes precedence over a retained completion marker.
  // The non-completion holds (NON_COMPLETION_HOLDS) sit in raw "paused" (shared with the owner
  // pause), so each is overlaid to name what the run is actually waiting on: the policy hold,
  // the iteration and provider holds, the issue #3181 token-switch holds, the issue #3194
  // base-attestation hold, the repo-agent source hold and the issue #3250 run-override hold.
  // credential_disabled / credentials_reset overlay after the completion_phase switch below.
  const early = run.status === "paused" ? holdEntry(run.hold_reason) : null;
  if (early !== null && !early.afterCompletionPhase) return run.hold_reason as string;
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "provider_outage") return "provider_outage";
  if (isPlanningRun(run)) return "planning";
  if (isRevisingRun(run)) return "revising";
  // PRD #1226 M5 (D8): completion_phase is a SINGLE server-computed field — render it,
  // never re-derive it here (re-deriving would risk the web and CLI disagreeing). When it
  // is non-empty the run is in a live completion-interlock state, which OVERLAYS the raw
  // status: a `blocked` run's real status is "paused" (shared with the PRD #1190
  // owner-pause), so this check MUST precede the raw-status fallback below — otherwise a
  // completion-blocked hold would render as the owner "‖ paused" pill instead of
  // "Completion blocked". planning/revising stay AHEAD of it, matching their existing
  // order: they are pre-approval phases the server never co-emits with a completion phase.
  switch (run.completion_phase) {
    case "checking":
      return "completion_checking";
    case "reworking":
      return "completion_reworking";
    case "blocked":
      return "completion_blocked";
  }
  // PRD #1732 D14: a run the server parked because a credential it needs is disabled. Its
  // raw status is "paused" (shared with the owner pause), so it is overlaid here, like a
  // completion hold, to read "waiting: credential disabled" instead of "‖ paused". Only a
  // surface whose projection carries hold_reason can tell: the full Run (RunView/RunsList)
  // and the board card's LatestRun (the server's board projection sends hold_reason on every
  // card, so runBadge meets this key too).
  // PRD #3989 M3: credentials_reset (an admin reset deleted every credential) overlays the same way.
  if (early !== null && early.afterCompletionPhase) return run.hold_reason as string;
  // Integrity refusal is always owner-held, even if a malformed DTO carries a retry stamp.
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "retained_recovery_adoption_failed") return "retained_recovery_adoption_failed";
  // Owner-only, no timer: the claimed flight was never witnessed, so the server released the
  // claim. Always owner-held, even if a malformed DTO carries a retry stamp.
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "retained_continuation_unwitnessed") return "retained_continuation_unwitnessed";
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "retained_recovery_exhausted") {
    // Only explicit null means owner-held. Omitted or invalid timing stays unknown.
    if (run.recovery_retry_not_before === null) return "retained_recovery_held";
    if (typeof run.recovery_retry_not_before === "string" && Number.isFinite(Date.parse(run.recovery_retry_not_before))) {
      return "retained_recovery_retrying";
    }
    return "retained_recovery_unknown";
  }
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "codex_idle_stall") {
    // Only explicit null means owner-held. Omitted or invalid timing stays unknown.
    if (run.recovery_retry_not_before === null) return "codex_idle_stall_held";
    if (typeof run.recovery_retry_not_before === "string" && Number.isFinite(Date.parse(run.recovery_retry_not_before))) {
      return "codex_idle_stall_retrying";
    }
    return "codex_idle_stall_unknown";
  }
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "worker_requeue_exhausted") return "worker_requeue_exhausted";
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "worker_memory_pressure") return "worker_memory_pressure";
  if (run.status === "recovery_wait" && run.recovery_wait_cause === "anthropic_spend_limit") return "anthropic_spend_limit";
  return run.status;
}

// shadowSignal derives the Shadow theme's per-run surface signal (PRD #1167 M4):
// "live" when a machine is working, else "attention" for exactly the states PRD #1167
// enumerates, else null. attention = awaiting_approval, or a re-plan (revising), or a
// COMPLETED run in review with an open PR — matching PRD #1167's concrete list. It is
// NOT "any human decision": awaiting_input and awaiting_followup are deliberately NOT
// flagged here (they fall through to null), and neither is pool_wait. Shadow is the
// ONLY consumer — the app renders `data-live`/`data-attention` on the card/row/header
// of every theme, but only Shadow styles them (live → the ember-dark remap, attention
// → a rust left rail); on every other theme the attributes are inert, and returning
// null keeps them off.
//
// It flows through effectiveRunStatus so the derived planning/revising phases are
// handled the same as everywhere else: "planning" is a running run (machine working)
// → live, and "revising" is a run re-planning after a revise → attention, matching
// the calm-but-live badge those phases already get. A completed run is quiet EXCEPT
// while it is in review — mr_iid set AND the MR still open (mrChipState "open"); a
// merged/closed MR, and every queued/failed/cancelled/limit_wait/null run, are null.
export function shadowSignal(
  run:
    | {
        status: string;
        hold_reason?: string | null;
        is_planning?: boolean;
        is_revising?: boolean;
        health?: HealthFlaggable["health"];
        account_cooldown_class?: string | null;
        account_cooldown_eligible_at?: string | null;
        mr_iid?: number | null;
        mr_state?: string | null;
      }
    | null
    | undefined,
): "live" | "attention" | null {
  if (run == null || isAccountCooldownWaiting(run)) return null;
  const eff = effectiveRunStatus(run);
  if (eff === "claimed" || eff === "running" || eff === "planning") return "live";
  if (eff === "awaiting_approval" || eff === "revising" || eff === "iteration_budget_exhausted") return "attention";
  // "in review" is a COMPLETED run whose MR is still open. Gate on eff === "completed"
  // so a failed / cancelled / queued / limit_wait run that happens to carry an open MR
  // (e.g. a run that failed after opening its MR) stays quiet rather than lighting the
  // Shadow attention rail.
  if (eff === "completed" && run.mr_iid != null && mrChipState(run.mr_state) === "open") {
    return "attention";
  }
  return null;
}

// priorityBadge is the pure class→pill map for a run's queue priority (PRD #320 D8),
// the single source both the Runs list and the run view render from — the same split
// runStatusTone/healthBadge use, so the wording and tone live in one place. Tones come
// from the BadgeTone union above and follow its taxonomy: `background` is neutral (a
// run stepping back, muted grey), `expedited` is info (an emphasis pill for a run that
// jumped ahead), `restored` is warning (the fail-open rescued it from starvation — a
// "this waited past the grace" attention state). `restored` deliberately does NOT reuse
// `queue`: in the default (ember) theme --queue-* and --neutral-* alias the same
// muted/edge/raised tokens, so a queue-toned Restored pill would be pixel-identical to
// the neutral Deprioritized pill AND to the adjacent queued status pill — the three-way
// distinction only materialized in the mission theme. `warning` is a tinted tone,
// distinct from both in every theme.
//
// Returns null for `normal` AND for an ABSENT value (a pre-#320 api omits the field —
// api.ts: absent MUST read as normal), so an ordinary queued row stays quiet and no
// pill renders. The caller additionally gates on `status === "queued"`, since only a
// queued run ever carries a non-normal class.
export function priorityBadge(
  priority: RunPriority | undefined,
): { label: string; tone: BadgeTone; title: string } | null {
  switch (priority) {
    case "background":
      return {
        label: "Deprioritized",
        tone: "neutral",
        title: "Yielding to interactive runs — it waits while interactive work is queued.",
      };
    case "expedited":
      return {
        label: "Expedited",
        tone: "info",
        title: "Bumped to the front of the queue.",
      };
    case "restored":
      return {
        label: "Restored",
        tone: "warning",
        title: "No longer yielding — it waited past the background grace.",
      };
    default:
      // "normal" and undefined (absent → normal, api.ts): no pill.
      return null;
  }
}

// runStatusTone maps a run status to a list-row badge tone (a simpler view than
// runBadge, which also carries label/pulse/MR-chip). Same taxonomy as StatusPill
// and the board badge so one status is one color everywhere: a deliberate stop is
// calm neutral, awaiting-approval is amber, a genuine failure is rose, completed
// is green, claimed/running are sky. Shared by the issue-view history rows.
export function runStatusTone(
  status: string,
  stopKind: StopKind | null | undefined,
  failOrigin?: string | null,
): BadgeTone {
  if (status === "planning") return "plan";
  // issue #750: a run re-planning after a revise. Calm INFO tone (like claimed/running
  // and the run-view VersionChip's parked state), deliberately NOT the awaiting warn:
  // the run is not waiting on the human right now, the planner is reworking the plan.
  if (status === "revising") return "info";
  // PRD #1226 M5 (D8): the derived completion-interlock pseudo-statuses (from
  // effectiveRunStatus's completion_phase mapping). checking/reworking are live
  // structural completion work → calm INFO (like claimed/running); blocked is a hold the
  // owner must clear → WARN, never danger (it has not failed). Kept in step with
  // RUN_STATUS_TONES — the runBadge.test.ts tone-agreement loop asserts the two surfaces
  // print one colour per status.
  if (status === "completion_checking" || status === "completion_reworking") return "info";
  if (status === "completion_blocked") return "warning";
  // PRD #1732: held on a disabled credential. Warn like the other involuntary holds.
  // Every non-completion hold (NON_COMPLETION_HOLDS: the credential, provider, policy,
  // attestation, token-switch, iteration and run-override holds) wait on something outside the
  // run; warn, never danger.
  if (isNonCompletionHold(status)) return NON_COMPLETION_HOLDS[status as NonCompletionHold].tone;
  if (status === "provider_outage") return "warning";
  if (status === "awaiting_approval" || status === "awaiting_input")
    return "warning";
  // PRD #517: an interactive run parked awaiting the owner's next follow-up.
  // Warn, like the other parks — it is a needs-you state, not a failure.
  if (status === "awaiting_followup") return "warning";
  // PRD #35: a run parked on the owner's usage limit. Warn, like the
  // other "blocked on something outside the run" state — never danger: it has not
  // failed and it resumes by itself.
  if (status === "limit_wait") return "warning";
  // Issue #754: an auto-lane run parked on an empty token pool. Warn, like the
  // other "blocked on something outside the run" holds — never danger: it has not
  // failed and it resumes on its own when a token is pooled (or on demand).
  if (status === "pool_wait") return "warning";
  // Recovery holds use warning: transient recovery and worker exhaustion are
  // non-terminal, though exhaustion requires an owner decision.
  if (status === "retained_recovery_adoption_failed" || status === "retained_continuation_unwitnessed" || status === "codex_idle_stall_retrying" || status === "codex_idle_stall_held" || status === "codex_idle_stall_unknown" || status === "retained_recovery_retrying" || status === "retained_recovery_held" || status === "retained_recovery_unknown" || status === "recovery_wait" || status === "worker_requeue_exhausted" || status === "worker_memory_pressure" || status === "anthropic_spend_limit") return "warning";
  // PRD #1190: an ordinary paused run. INFO, not the warn the involuntary holds carry
  // (D11): a pause is a chosen hold, not something blocking the run. Kept in step with
  // RUN_STATUS_TONES.paused (the runBadge.test.ts tone-agreement loop asserts it).
  if (status === "paused") return "info";
  if (isStoppedRun(status, stopKind) || isRejectedRun(status, failOrigin)) return "neutral";
  if (status === "failed") return "danger";
  if (status === "completed") return "ok";
  if (status === "claimed" || status === "running") return "info";
  if (status === "queued") return "queue";
  return "neutral";
}

// formatElapsed renders a coarse duration for the running badge ("running 4m").
export function formatElapsed(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  return `${h}h ${m % 60}m`;
}

// HEALTH_FLAG_LABELS is the short word each run-health flag shows (PRD #47 Decision
// 10). "ok" is absent — a healthy run keeps its normal status badge.
const HEALTH_FLAG_LABELS: Record<Exclude<RunHealth, "ok">, string> = {
  stalled: "stalled",
  looping: "looping",
  // PRD #1170: the `slow` enum value survives (D1) but every human word changes — it
  // now means "near timeout" (has used most of its wall-clock budget while running).
  slow: "near timeout",
  waiting_worker: "waiting for worker",
  approval_idle: "needs approval",
  waiting_account_cooldown: "waiting for account cooldown",
  // Issue #4257: a running run whose checkpoint publication a secret-scan restriction withholds.
  publication_withheld: "publication withheld",
};

// The fixed owner hint for health "publication_withheld". The api does not send it: this is a
// mirrored copy of apitypes.HintCheckpointPublicationWithheld
// (api/internal/apitypes/checkpoint_publication.go); a test pins it to the literal.
export const PUBLICATION_WITHHELD_HINT =
  "an eligible finding reaches the lead at its next work-turn boundary, subject to the existing safety checks and the shared attempt cap; the done-point fallback remains subject to its safety checks and the same cap; `uzi run follow-up` can give the agent owner guidance";

// healthHint returns the fixed hint for a withheld run and null for every other health value.
export function healthHint(run: Pick<HealthFlaggable, "health">): string | null {
  return run.health === "publication_withheld" ? PUBLICATION_WITHHELD_HINT : null;
}

// HEALTH_FLAGGABLE_STATUSES mirrors the server's flaggable set: a health flag is
// only ever rendered while a run is in one of these (belt-and-braces with the
// server exit contract, Decision 3 — a terminal run must never show a stale ⚠).
//
// 🔴 `limit_wait` IS DELIBERATELY ABSENT AND MUST STAY ABSENT (PRD #35 §7.6). It
// looks like an omission because a parked run is non-terminal, which is exactly
// why this note is here. The server's ListActiveRunsForHealth is the same positive
// allowlist, so nothing ever re-examines a parked run; the fix for that is the park
// query CLEARING the health columns on entry, not making a park flaggable. The
// detector's signals (stalled / looping / near timeout) all describe a *running*
// agent, and a run that is waiting on a clock by design would trip every one of
// them. Adding the status here would put "⚠ stalled" on a run that is behaving
// exactly as intended — the false alarm this design exists to avoid.
const HEALTH_FLAGGABLE_STATUSES = new Set<string>([
  "queued",
  "running",
  "awaiting_approval",
]);

// healthFlagLabel is the short word for a flag, or null for "ok". Shared by the
// board badge and the run-view header so the wording is defined once.
export function healthFlagLabel(health: RunHealth): string | null {
  return health === "ok" ? null : HEALTH_FLAG_LABELS[health];
}

// isHealthFlaggableStatus reports whether a status can carry a rendered health flag.
export function isHealthFlaggableStatus(status: string): boolean {
  return HEALTH_FLAGGABLE_STATUSES.has(status);
}

// shouldShowHealthFlag is the single gate both surfaces use: a non-ok flag on a
// flaggable status.
export function shouldShowHealthFlag(
  health: RunHealth,
  status: string,
): boolean {
  return health !== "ok" && health !== "waiting_account_cooldown" && isHealthFlaggableStatus(status);
}

// HealthFlaggable is the minimal run shape the health badge reads — satisfied by
// the board's LatestRun AND the owner-scoped Run / RunListItem, so one taxonomy
// drives every surface (board card, run view, dashboard, runs list).
export type HealthFlaggable = {
  health: RunHealth;
  health_since: string | null;
  health_reason: string | null;
  status: string;
  // PRD #1170: the server-computed wall-clock deadline for a RUNNING run, or null when
  // the run's clock is not running (chat/judge/interactive, or not `running`). The
  // near-timeout flag ("slow") counts DOWN to it; optional for api/web rollout skew —
  // an older api pod omits it and the badge falls back to the since-flagged suffix.
  deadline_at?: string | null;
  // Optional read-time queue projection; absent fields establish no admission hold.
  queue_reason?: QueueReason | null;
  // PRD #3522: why the weekly usage reserve holds this queued run (queue_reason "weekly_reserve").
  reserve_hold_reason?: string | null;
  codex_admission_class?: string | null;
  codex_admission_eligible_at?: string | null;
  account_cooldown_class?: string | null;
  account_cooldown_eligible_at?: string | null;
};

const ADMISSION_PREFIXES = {
  rate_limit: "waiting: provider reported a rate limit; account admission eligible after ",
  overload: "waiting: provider reported overload; account admission eligible after ",
};

// Read-time fields alone establish a hold. Keep the server's timestamp (including
// per-run spread) verbatim: eligibility is not a promised start time.
export function codexAdmissionText(
  run: Pick<HealthFlaggable, "status" | "codex_admission_class" | "codex_admission_eligible_at">,
  nowMs: number,
): string | null {
  const cls = run.codex_admission_class;
  const at = run.codex_admission_eligible_at;
  if (run.status !== "queued" || (cls !== "rate_limit" && cls !== "overload") || !futureEligibility(at, nowMs)) return null;
  return ADMISSION_PREFIXES[cls] + at;
}

function futureEligibility(at: unknown, nowMs: number): at is string {
  if (typeof at !== "string" || !/^\d{4}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01])T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$/.test(at) ||
      !Number.isFinite(Date.parse(at)) || !(Date.parse(at) > nowMs)) return false;
  // Date.parse normalizes impossible calendar dates such as February 30.
  return new Date(`${at.slice(0, 10)}T00:00:00Z`).toISOString().slice(0, 10) === at.slice(0, 10);
}

// Eligibility is an earliest time, not evidence of a new dispatch. Retain quiet
// presentation until a fresh health result replaces the expected-wait state.
export function isAccountCooldownWaiting(run: { status: string; health?: string }): boolean {
  return run.health === "waiting_account_cooldown" &&
    ["claimed", "running", "awaiting_approval"].includes(run.status);
}

// Only positive, current server evidence establishes this expected active wait.
// Advice attached to an independent fault must never replace that fault.
export function accountCooldownText(
  run: Pick<HealthFlaggable, "status"> & Partial<Pick<HealthFlaggable, "health" | "account_cooldown_class" | "account_cooldown_eligible_at">>,
  nowMs: number,
): string | null {
  const cls = run.account_cooldown_class;
  const at = run.account_cooldown_eligible_at;
  if (!isAccountCooldownWaiting(run) ||
      (cls !== "rate_limit" && cls !== "overload") || !futureEligibility(at, nowMs)) return null;
  return `waiting for account cooldown · ${cls} · earliest eligibility ${at}`;
}

// Persisted provider copy may outlive eligibility or refer to another class. Never
// use that text to infer a class or keep displaying it after the read-time hold ends.
export function displayHealthReason(run: Pick<HealthFlaggable, "health_reason">): string | null {
  const reason = stripDisplayCell(run.health_reason);
  return reason.startsWith("waiting for account cooldown") || Object.values(ADMISSION_PREFIXES).some((prefix) => reason.startsWith(prefix))
    ? null : reason || null;
}

// reasonCustodyLimitUnavailable in api/internal/workersvc/health.go (issue #4423 points it to
// Admin → Workers, where the custody hold limit lives since #4212).
const CUSTODY_LIMIT_UNAVAILABLE =
  "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Workers settings";
// Legacy compatibility reader only: the pre-#4423 wording, which an older API can still send
// during a rolling upgrade. It must keep the same precedence as the current text.
const CUSTODY_LIMIT_UNAVAILABLE_LEGACY =
  "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Instance settings";

export function queuedBlockerPrecedesCodexAdmission(run: { status: string; health_reason?: string | null }): boolean {
  // Mirror the blockers before admission in queuedReasonWithEligibility (health.go).
  return run.status === "queued" && [
    "handoff setup has not finished",
    "your vault is locked, so this run can't start",
    "recovery custody capacity is full; retained holds still protect your work; resolve or discard a retained hold to free capacity",
    CUSTODY_LIMIT_UNAVAILABLE,
    CUSTODY_LIMIT_UNAVAILABLE_LEGACY,
    // apitypes.ReasonCustodyRunHoldBound (api/internal/apitypes/recovery.go).
    "this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start",
    "your Codex account is unavailable (quarantined or being re-linked), so this run can't start",
  ].includes(run.health_reason ?? "");
}

// isMaintenanceQueued reports whether instance maintenance mode, not a missing worker, is
// why this run waits. The server derives queue_reason from the same SQL function the claim
// uses, so it never lags; the status check is belt-and-braces for a stale frame.
export function isMaintenanceQueued(run: { status: string; queue_reason?: QueueReason | null }): boolean {
  return run.status === "queued" && run.queue_reason === "maintenance";
}

// maintenanceQueueText is the one sentence every surface uses for a maintenance-held run,
// with the admin's reason appended when the shared maintenance state carries one. The reason
// is admin-authored free text: reduced to one display cell here.
export function maintenanceQueueText(reason?: string | null): string {
  const clean = stripDisplayCell(reason).trim();
  return clean === ""
    ? "waiting: uzi is in maintenance mode"
    : `waiting: uzi is in maintenance mode (${clean})`;
}

// PRD #3522: the weekly usage reserve. A queued run it holds back carries
// queue_reason "weekly_reserve" plus the human reason in reserve_hold_reason; a run it parked
// is `paused` with hold_reason "weekly_reserve" (auto-released when usage drops below the
// threshold). Maintenance takes precedence over a reserve hold wherever both could apply.
const WEEKLY_RESERVE_HOLD = "weekly_reserve";
const RESERVE_PAUSED_LABEL = "paused: weekly usage reserve";

// RESERVE_RESUME_CONFIRM is the exact confirmation shown before an owner resumes a run the
// reserve parked: the resume records an override lasting until the next weekly reset.
export const RESERVE_RESUME_CONFIRM = "Resuming overrides your weekly usage reserve until the next weekly reset";

// isReserveQueued reports whether the weekly usage reserve (and not maintenance mode or a
// missing worker) is why this queued run waits.
export function isReserveQueued(run: { status: string; queue_reason?: QueueReason | null }): boolean {
  return run.status === "queued" && run.queue_reason === WEEKLY_RESERVE_HOLD;
}

// isReserveHeldPause reports a `paused` run parked by the weekly usage reserve.
export function isReserveHeldPause(run: { status: string; hold_reason?: string | null }): boolean {
  return run.status === "paused" && run.hold_reason === WEEKLY_RESERVE_HOLD;
}

// reserveQueueText is the one sentence for a reserve-held queued run. The reason is
// server-composed (it embeds usage figures) and reduced to one display cell; absent reads as
// the plain name of the hold.
export function reserveQueueText(reason?: string | null): string {
  const clean = stripDisplayCell(reason).trim();
  return `waiting: ${clean === "" ? "weekly usage reserve" : clean}`;
}

// healthSuffix is the trailing clause on a flagged run's pill. For the NEAR-TIMEOUT flag
// ("slow", PRD #1170) it counts DOWN to the run's server-computed deadline — `· 1h 5m
// left`, or `· stopping` once the deadline has passed (the sweeper runs on a ticker, so a
// passed deadline is a run waiting on the next tick, not a fault). When deadline_at is
// absent (a pre-#1170 api pod — rollout skew) it falls back to the since-flagged elapsed,
// which is the suffix every OTHER flag keeps unchanged ("stuck for Xm"). deadline_at must
// not leak into any flag but near-timeout: a stalled run near its budget still counts up.
function healthSuffix(run: HealthFlaggable, nowMs: number): string {
  if (run.health === "slow" && run.deadline_at != null) {
    const countdown = formatCountdown(run.deadline_at, nowMs);
    return countdown ? ` · ${countdown} left` : " · stopping";
  }
  return run.health_since
    ? ` · ${formatElapsed(nowMs - Date.parse(run.health_since))}`
    : "";
}

// healthBadge is the warn-variant pill for a flagged run (PRD #47): `⚠ <label> ·
// <suffix>` in the warn tone, keeping the pulse so it still reads as live. Returns null
// when the run is healthy or not in a flaggable status, so the caller falls through to
// the normal status badge. The suffix is a countdown to the deadline for near timeout
// (PRD #1170) and the since-flagged elapsed ("stuck for Xm", from health_since not
// created_at) for every other flag — see healthSuffix. title carries the owner-only
// reason when present (a non-owner's health_reason is null → no tooltip).
export function healthBadge(
  run: HealthFlaggable,
  nowMs: number,
  maintenanceReason?: string | null,
): RunBadge | null {
  // PRD #3454: a maintenance-held run is waiting ON PURPOSE. This takes precedence over
  // every health flag (the server's detector may still say waiting_worker): a calm INFO
  // pill, no pulse, no elapsed "stuck for" clock, since the wait is the admin's drain.
  // The visible label is the full PRD sentence (reason included), wrapping on a narrow
  // card; the title repeats it for a truncating surface.
  const admission = codexAdmissionText(run, nowMs);
  if (isMaintenanceQueued(run)) {
    const text = maintenanceQueueText(maintenanceReason);
    return {
      kind: "badge",
      label: text,
      tone: "info",
      pulse: false,
      title: admission ? `${text} · ${admission}` : text,
      wrap: true,
    };
  }
  // PRD #3522: the weekly usage reserve holds this queued run on purpose too (maintenance
  // already returned above). Same calm info pill; the text names the reserve, not a color.
  if (isReserveQueued(run)) {
    const text = reserveQueueText(run.reserve_hold_reason);
    return { kind: "badge", label: text, tone: "info", pulse: false, title: text, wrap: true };
  }
  if (admission && !queuedBlockerPrecedesCodexAdmission(run)) {
    return { kind: "badge", label: admission, title: admission, tone: "info", pulse: false, wrap: true };
  }
  const cooldown = accountCooldownText(run, nowMs);
  if (cooldown) return { kind: "badge", label: cooldown, title: cooldown, tone: "info", pulse: false, wrap: true };
  if (!shouldShowHealthFlag(run.health, run.status)) {
    const reason = run.status === "queued" ? displayHealthReason(run) : null;
    return reason ? { kind: "badge", label: reason, title: reason, tone: "queue", pulse: false, wrap: true } : null;
  }
  const label = healthFlagLabel(run.health);
  return {
    kind: "badge",
    label: `⚠ ${label}${healthSuffix(run, nowMs)}`,
    tone: "warning",
    pulse: true,
    title: [displayHealthReason(run), admission].filter(Boolean).join(" · ") || undefined,
  };
}

// Failure tooltips keep the multiline stripUnsafeChars boundary. Health reasons
// use stripDisplayCell in healthBadge, including manual cordon attribution. Both
// descriptors are display-only; raw DTO values remain unchanged.
function badgeTitle(reason: string | null | undefined): string | undefined {
  const clean = reason ? stripUnsafeChars(reason) : "";
  return clean === "" ? undefined : clean;
}

export const sourceEndDeclinedCopy = "An earlier flight declined source-use end. The agent did not start; local work and custody are protected. Resume with the unchanged worker registration is refused (409). A different worker registration only enables a guarded attempt; it does not establish that all retained sources are usable. Independently restore only from verified sources with prerequisite commits present; an archive may omit the latest work. Operator discard is separate and requires a verified backup. Only the run owner can Resume or Cancel. Cancel remains available. There is no scheduled retry.";

// runBadge maps a card's latest_run to its primary status pill. nowMs is passed in
// (not read from Date.now) so the running elapsed is deterministic under test.
export function runBadge(run: LatestRun & Partial<Pick<Run, "recovery_wait_detail" | "recovery_wait_cause" | "recovery_retry_not_before" | "recovery_wait_phase" | "worker_recovery" | "requeue_count" | "memory_hold">>, nowMs: number, maintenanceReason?: string | null): RunBadge {
  // The stopped signal wins over the raw status so a cancel-shaped `failed`
  // never renders as breakage.
  if (isStoppedRun(run.status, run.stop_kind)) {
    return { kind: "badge", label: "stopped", tone: "neutral", pulse: false };
  }
  if (isRejectedRun(run.status, run.fail_origin)) {
    return { kind: "badge", label: "rejected", tone: "neutral", pulse: false };
  }
  const diskMode = diskWaitMode(run);
  if (diskMode) return { kind: "badge", label: diskWaitLabel(run)!, tone: "warning", pulse: false,
    title: diskWaitDescription(diskMode) };
  const forgeMode = forgeWaitMode(run);
  if (forgeMode) {
    if (forgeWaitPhase(run) === "publication") {
      return { kind: "badge", label: forgeWaitLabel(run)!, tone: "warning", pulse: false,
        title: forgeMode === "held"
          ? "Publishing is held for the run owner. Resume starts a new publication-only attempt with no model work; Cancel ends the run."
          : forgeMode === "timed"
            ? "The forge was unreachable while publishing. Publication retries automatically after the scheduled time; no model work runs."
            : "Retry timing is unavailable; neither an owner hold nor an automatic retry date is established." };
    }
    return { kind: "badge", label: forgeWaitLabel(run)!, tone: "warning", pulse: false,
      title: forgeMode === "held"
        ? "Only the run owner can Resume or Cancel; no scheduled retry. Resume permits one bounded ordinary attempt, without promising execution or resetting counts, custody or grants."
        : forgeMode === "timed"
          ? "Retries automatically after the scheduled time, including when already due. Admission may still block execution; forge recovery is unverified."
          : "Retry timing is unavailable; neither an owner hold nor an automatic retry date is established." };
  }
  const eff = effectiveRunStatus(run);
  // A health flag overrides the normal status label while the run is alive but looks
  // stuck, looping, or near its timeout (PRD #47, #1170). Only fires for a flaggable status.
  //
  // issue #750: EXCEPT while a run is revising. A run re-planning after a revise keeps
  // raw status `awaiting_approval` (so it is still health-flaggable) even though
  // is_revising is true — and the sharp flag is `approval_idle`, whose label is literally
  // "needs approval". Letting that warn badge win would put "⚠ needs approval" back on a
  // card that #750 deliberately calmed: the attention strip, card ring, and favicon all
  // drop a revising run (it needs no human action during the ~90s replan), so the badge
  // must not shout for approval either. Suppress ALL health flags while revising — the
  // calm "revising" info badge is the more informative live-state, matching the strip/
  // ring/favicon dropping the run entirely. Non-revising runs are byte-identical (the
  // `eff !== "revising"` guard is a no-op unless the run is revising).
  const flagged = healthBadge(run, nowMs, maintenanceReason);
  if (flagged && (eff !== "revising" || accountCooldownText(run, nowMs))) return flagged;
  if (isAccountCooldownWaiting(run)) {
    return { kind: "badge", label: "waiting", tone: "info", pulse: false };
  }
  switch (eff) {
    case "queued":
      return { kind: "badge", label: "queued", tone: "queue", pulse: false };
    case "claimed":
      return { kind: "badge", label: "claimed", tone: "info", pulse: false };
    // issue #321: the pre-approval planning phase, derived by effectiveRunStatus
    // from the server's is_planning flag. Pulses like `running` — it IS live work,
    // just pre-approval — in the indigo `plan` tone.
    case "planning":
      return { kind: "badge", label: "planning", tone: "plan", pulse: true };
    // issue #750: a run re-planning after a revise, derived by effectiveRunStatus from
    // the server's is_revising flag (gated on status === awaiting_approval). Calm info
    // tone — matching the run-view VersionChip's parked/revising visual language — and
    // pulsing like `planning` because it IS live work (the planner is reworking). This
    // drops the run out of the awaiting-approval warn treatment while it re-plans; the
    // next `plan` flips is_revising false server-side and it returns to awaiting_approval.
    case "revising":
      return { kind: "badge", label: "revising", tone: "info", pulse: true };
    // PRD #1226 M5 (D8): the derived completion-interlock states, from effectiveRunStatus's
    // completion_phase mapping. checking/reworking are live structural completion work →
    // calm pulsing INFO; blocked is a hold the owner must clear → static WARN. The labels
    // are EXACTLY the words StatusPill prints (RUN_STATUS_LABELS), so the pill and the board
    // badge agree — the ui.test.tsx label-agreement loop over RUN_STATUS_TONES asserts it.
    case "completion_checking":
      return { kind: "badge", label: "Checking completion", tone: "info", pulse: true };
    case "completion_reworking":
      return {
        kind: "badge",
        label: "Reworking unmet milestones",
        tone: "info",
        pulse: true,
      };
    case "completion_blocked":
      return {
        kind: "badge",
        label: PARK_LABELS.completion_blocked,
        tone: "warning",
        pulse: false,
      };
    // PRD #1732 D14: held because a credential it needs is disabled. Static warn, like the
    // other holds; the label is StatusPill's RUN_STATUS_LABELS word, so the pill and the
    // board badge agree (asserted by the ui.test.tsx label-agreement loop).
    case "iteration_budget_exhausted":
      return { kind: "badge", label: PARK_LABELS.iteration_budget_exhausted, tone: "warning", pulse: false,
        title: "Iteration limit reached. Only the owner can Resume with a fresh finite iteration allowance, or Cancel. Extend time first only if the remaining wall budget is spent; Extend does not resume the run." };
    case "codex_policy_hold":
      return { kind: "badge", label: PARK_LABELS.codex_policy_hold, tone: "warning", pulse: false,
        title: "The run waits for its owner. Open the run to see why it is held and choose how to continue, or Cancel. Stop is not available for a policy hold." };
    case "provider_unavailable":
      return { kind: "badge", label: PARK_LABELS.provider_unavailable, tone: "warning", pulse: false,
        title: "Automatic provider retries have stopped. The run waits for its owner; open the run for Resume, Stop availability and Cancel." };
    // Issue #3181: the token-switch holds. Static warn like the other holds (the worker
    // finishing its own operations is not run progress, so no pulse); labels agree with
    // StatusPill. The settling title promises no completion: the server may lift its fence
    // because the worker was lost, not because it finished.
    case "credential_switch_settling":
      return { kind: "badge", label: PARK_LABELS.credential_switch_settling, tone: "warning", pulse: false,
        title: "After a token switch, the worker is finishing its own operations for this run. Resume may be refused until the worker finishes its own operations; then try again, or Cancel the run." };
    case "credential_switch_unsettled":
      return { kind: "badge", label: PARK_LABELS.credential_switch_unsettled, tone: "warning", pulse: false,
        title: "Processes could not be proven stopped; work is kept on its worker. Open the run to Resume on the new token, or Cancel." };
    case "base_attestation_missing":
      return { kind: "badge", label: PARK_LABELS.base_attestation_missing, tone: "warning", pulse: false,
        title: "The retained work is not attested to the planned base commit, so the agent was not started. Open the run to recover the work or start a successor." };
    case "repo_agent_source_unavailable":
      return { kind: "badge", label: PARK_LABELS.repo_agent_source_unavailable, tone: "warning", pulse: false,
        title: "The repo agents could not be read at the run's recorded default-branch revision, so the agent was not started. Open the run to Resume once the repository can be fetched, or Cancel." };
    case "run_override_unavailable":
      return { kind: "badge", label: PARK_LABELS.run_override_unavailable, tone: "warning", pulse: false,
        title: "The run's chosen model or effort cannot run on its harness. The run waits for its owner; open the run to Resume and retry, or Cancel." };
    case "provider_not_granted":
      return { kind: "badge", label: PARK_LABELS.provider_not_granted, tone: "warning", pulse: false,
        title: "Access to the organization-funded provider key this run uses was revoked. The run waits for its owner; ask an admin for access, then open the run to Resume, or Cancel." };
    case "run_env_history_unavailable":
      return { kind: "badge", label: PARK_LABELS.run_env_history_unavailable, tone: "warning", pulse: false,
        title: "A secret variable version this run was given can no longer be read, so its output cannot be masked. Open the run to Resume once the variable history is restored, or Cancel." };
    case "phase_switch_unavailable":
      return { kind: "badge", label: PARK_LABELS.phase_switch_unavailable, tone: "warning", pulse: false,
        title: "The runtime did not switch between the planning and implementation model or effort. The run waits for its owner; open the run to Resume and retry on a new claim, or Cancel." };
    case "provider_outage":
      return { kind: "badge", label: PARK_LABELS.provider_outage, tone: "warning", pulse: false,
        title: "Provider outage. Open the run for park count, streak start and next retry." };
    case "credential_disabled":
      return {
        kind: "badge",
        label: PARK_LABELS.credential_disabled,
        tone: "warning",
        pulse: false,
        title: "A credential this run needs is disabled. It resumes by itself when you enable it.",
      };
    case "credentials_reset":
      return {
        kind: "badge",
        label: PARK_LABELS.credentials_reset,
        tone: "warning",
        pulse: false,
        title: "An admin reset this account and its credentials were deleted. The run resumes by itself once you add a credential in Settings.",
      };
    case "provider_destination_not_allowed":
      return {
        kind: "badge",
        label: PARK_LABELS.provider_destination_not_allowed,
        tone: "warning",
        pulse: false,
        title: "The operator no longer allows this run's provider URL. The run resumes by itself once it is allowed again, or Cancel it.",
      };
    case "provider_binding_stale":
      return {
        kind: "badge",
        label: PARK_LABELS.provider_binding_stale,
        tone: "warning",
        pulse: false,
        title: "The provider or its key changed after this run was created, so it cannot continue. Cancel it and start a new run, which uses the current key.",
      };
    case "running":
      // The running elapsed moved OUT of the badge to the uniform per-card duration
      // token (issue #256 M4, Decision 4) — the board now renders `running <elapsed>`
      // via runDurationLabel, so a bare "running" badge here avoids doubling it.
      return { kind: "badge", label: "running", tone: "info", pulse: true };
    case "awaiting_approval":
      return {
        kind: "badge",
        label: "awaiting approval",
        tone: "warning",
        pulse: false,
      };
    // PRD #88. The default arm below would already produce a warning-toned "awaiting
    // input" via runStatusTone… except it does not: the default hardcodes `neutral`.
    // So this case is what stops a parked question rendering as a calm grey chip
    // indistinguishable from `cancelled`. The label says "answer" rather than echoing
    // the enum, because "awaiting input" reads as machine waiting for machine.
    case "awaiting_input":
      return {
        kind: "badge",
        label: "needs your answer",
        tone: "warning",
        pulse: false,
      };
    // PRD #517: an interactive task run parked awaiting the owner's next follow-up.
    // Its own copy, deliberately NOT awaiting_input's "needs your answer": this is
    // not an unanswered question but the run's turn-taking pause — it holds until
    // the user sends the next follow-up (and, unlike limit_wait, never self-resumes).
    // Warn-toned like the other parks; static, no countdown.
    case "awaiting_followup":
      return {
        kind: "badge",
        label: "awaiting follow-up",
        tone: "warning",
        pulse: false,
        title:
          "Waiting for your next follow-up. Send one to continue the run.",
      };
    // PRD #35: parked on the owner's usage limit. STATIC — no countdown
    // and no elapsed, unlike the running badge above. LatestRun is a deliberately
    // narrow board projection that carries neither retry_not_before nor
    // limit_resets_at, so the only honest thing this surface can say is THAT the run
    // is waiting; WHEN it resumes lives on the run view, which reads the full Run.
    // (Widening LatestRun to put a countdown on the card would also force a
    // Board.tsx prop change, which PRD #102 is rewriting in parallel.) The title is
    // therefore a fixed sentence, not an interpolation.
    case "limit_wait":
      return {
        kind: "badge",
        label: PARK_LABELS.limit_wait,
        tone: "warning",
        pulse: false,
        title:
          "Paused on a usage limit. It resumes on its own when the window reopens.",
      };
    // Issue #754: an auto-lane run parked because the owner's token pool is empty.
    // STATIC — no countdown and no elapsed: unlike limit_wait there is no reset
    // window, so the only honest thing the pill says is THAT it is waiting. The
    // label is "waiting for pool" (matching StatusPill's RUN_STATUS_LABELS), not
    // the bare enum. Resumes automatically when a token is pooled, so warn-toned,
    // never danger.
    case "pool_wait":
      return {
        kind: "badge",
        label: PARK_LABELS.pool_wait,
        tone: "warning",
        pulse: false,
        title:
          "Waiting for a pooled Anthropic token. It resumes automatically once one is added to the pool.",
      };
    case "retained_recovery_adoption_failed":
      return {
        kind: "badge", label: PARK_LABELS.retained_recovery_adoption_failed, tone: "warning", pulse: false,
        title: run.recovery_wait_detail === "source_end_declined" ? sourceEndDeclinedCopy : "Integrity hold: retained adoption failed, a predecessor needs remediation review, or this release does not support the predecessor. The agent did not start. Local work and its custody are preserved. Only the run owner can Resume or Cancel; there is no scheduled retry.",
      };
    case "retained_continuation_unwitnessed":
      return {
        kind: "badge", label: PARK_LABELS.retained_continuation_unwitnessed, tone: "warning", pulse: false,
        title: "The continuation was never confirmed to start, so the claim was released. Local work and its custody are kept. Only the run owner can Resume or Cancel; there is no scheduled retry.",
      };
    case "codex_idle_stall_retrying":
    case "codex_idle_stall_held":
    case "codex_idle_stall_unknown":
      return {
        kind: "badge", label: PARK_LABELS[eff], tone: "warning", pulse: false,
        title: (eff === "codex_idle_stall_held"
          ? "Codex idle stall needs an owner decision. There is no scheduled retry."
          : eff === "codex_idle_stall_retrying"
            ? "Codex idle stall has an automatic retry scheduled, which may still be pending when due."
            : "Codex idle stall timing is unavailable; an owner hold or retry date cannot be inferred.") +
          " Only the run owner can Resume or Cancel. Resume starts a fresh wall and resets the idle-stall count; Cancel ends the run.",
      };
    case "retained_recovery_retrying":
    case "retained_recovery_held":
    case "retained_recovery_unknown":
      return {
        kind: "badge", label: PARK_LABELS[eff], tone: "warning", pulse: false,
        title: eff === "retained_recovery_held"
          ? "Retained recovery needs an owner decision. Only the run owner can resume or cancel; there is no scheduled retry."
          : eff === "retained_recovery_retrying"
            ? "Retained recovery retries automatically after the scheduled time, including when that time is already due. Only the run owner can resume now or cancel."
            : "Retained recovery timing is unavailable. Open the run page for details; an owner hold cannot be inferred.",
      };
    // Exhaustion is an owner decision, with no timer or automatic resumption.
    case "worker_requeue_exhausted":
      return {
        kind: "badge",
        label: PARK_LABELS.worker_requeue_exhausted,
        tone: "warning",
        pulse: false,
        title: [
          "Automatic worker recovery has stopped. Only the run owner can resume or cancel; there is no scheduled retry.",
          run.worker_recovery
            ? `Automatic recovery limit: ${run.worker_recovery.automatic_requeue_limit}. Used: ${run.worker_recovery.episode_used}. Remaining: ${run.worker_recovery.episode_remaining}.`
            : "Automatic recovery limit, used and remaining: unknown.",
          `Lifetime automatic requeues: ${run.requeue_count ?? "unknown"}.`,
        ].join(" "),
      };
    case "worker_memory_pressure":
      return {
        kind: "badge",
        label: PARK_LABELS.worker_memory_pressure,
        tone: "warning",
        pulse: false,
        title: [
          "Memory interventions have stopped. Only the run owner can resume or cancel. Resume starts a fresh memory episode; there is no scheduled retry.",
          `Memory interventions: used ${run.memory_hold?.used ?? "unknown"}. Maximum: ${run.memory_hold?.max ?? "unknown"}. Remaining: ${run.memory_hold?.remaining ?? "unknown"}.`,
        ].join(" "),
      };
    case "anthropic_spend_limit":
      return {
        kind: "badge",
        label: PARK_LABELS.anthropic_spend_limit,
        tone: "warning",
        pulse: false,
        title:
          "The run's Anthropic API key hit its spend limit. Only the run owner can resume, switch token or cancel; there is no scheduled retry.",
      };
    // The board projection omits the cause; run details determine the available actions.
    case "recovery_wait":
      return {
        kind: "badge",
        label: PARK_LABELS.recovery_wait,
        tone: "warning",
        pulse: false,
        title:
          "Recovery is on hold. Open the run page for details and available actions.",
      };
    // PRD #1190: an ordinary paused run. Info-toned and STATIC (no elapsed on the badge —
    // the per-card duration token carries `paused <elapsed>` via runDurationLabel). The
    // "‖" glyph matches StatusPill's "‖ paused" label so one status prints one word on
    // both surfaces (ui.test.tsx label-agreement loop). Unlike the two self-resuming
    // holds this resumes ONLY on demand, so the title says how, not "resumes on its own".
    case "paused":
      // PRD #3522: parked by the weekly usage reserve. Releases itself when usage drops
      // below the threshold (or the threshold is cleared); Resume overrides it until reset.
      if (isReserveHeldPause(run)) {
        return {
          kind: "badge",
          label: `‖ ${RESERVE_PAUSED_LABEL}`,
          tone: "info",
          pulse: false,
          title:
            "Held by your weekly usage reserve. It resumes automatically when usage drops below the threshold. Resuming now overrides the reserve until the next weekly reset.",
        };
      }
      return {
        kind: "badge",
        label: `‖ ${PARK_LABELS.paused}`,
        tone: "info",
        pulse: false,
        title: "Paused. Resume it from the run page or with `uzi run resume`.",
      };
    case "failed":
      return {
        kind: "badge",
        label: "failed",
        tone: "danger",
        pulse: false,
        title: badgeTitle(run.failure_reason),
      };
    case "completed":
      // A completed run with an MR becomes a link chip (ok-accented), carrying the
      // derived MR-state variant so the board card can show merged/closed; without
      // an MR it must still be visible, so a plain ok "completed" badge stands in.
      if (run.mr_iid != null)
        return {
          kind: "mr",
          mrIid: run.mr_iid,
          mrState: mrChipState(run.mr_state),
        };
      return { kind: "badge", label: "completed", tone: "ok", pulse: false };
    default:
      return {
        kind: "badge",
        label: run.status.replace(/_/g, " "),
        tone: "neutral",
        pulse: false,
      };
  }
}

// MilestoneProgress is the compact done/total the milestone badge renders (PRD #122).
// PRD #265 M2: `reported` distinguishes "the lead reported no completion" (the
// milestones_completed column is null — nothing was reported mid-run and nothing was
// declared at completion) from a genuine "0 complete" (an empty-or-populated set was
// reported). A done run that simply never reported must not read as failure, so a null
// tracker renders as "not reported" (neutral), never a `0/N`.
export type MilestoneProgress = { done: number; total: number; reported: boolean };

// MilestoneCounted is the minimal run shape milestoneBadge reads: the FROZEN approved
// list (the denominator) and the ids reported complete. Satisfied by Run / RunListItem.
export type MilestoneCounted = {
  milestones?: Milestone[] | null;
  milestones_completed?: string[] | null;
};

// milestoneBadge folds a run into its `M{done}/{total}` badge input, or null when the
// run carries no frozen milestone list — the caller then falls back to the iteration
// badge, so a pre-#122 (or non-milestone) run renders exactly as before.
//
// `done` counts only completed ids that are MEMBERS of the frozen list. milestones_completed
// is a monotone union and can name an id no longer in the approved set (a milestone dropped
// after it was ticked); counting those would let the badge read e.g. M8/7. Clamping to
// frozen membership keeps the badge honest — done never exceeds total.
export function milestoneBadge(run: MilestoneCounted): MilestoneProgress | null {
  const frozen = run.milestones ?? [];
  if (frozen.length === 0) return null;
  // Count by iterating the FROZEN list and testing membership in the completed set,
  // NOT by reducing over milestones_completed. Both clamp to frozen membership, but
  // iterating frozen also makes `done` immune to a duplicate id in the completed set
  // (which would otherwise let the badge read M8/7): each frozen id is counted at most
  // once by construction. RunProgressCard uses this count as its single source.
  // PRD #265 M2: null (or absent) ⇒ nothing was ever reported; an array (even []) ⇒ a
  // real reported count. `?? []` still drives the `done` tally, but `reported` keeps the
  // null-vs-[] distinction the wire already carries (apitypes nil → JSON null) instead of
  // collapsing them, so the caller can render "not reported" apart from "0 complete".
  const reported = run.milestones_completed != null;
  const completed = new Set(run.milestones_completed ?? []);
  const done = frozen.reduce((n, m) => (completed.has(m.id) ? n + 1 : n), 0);
  return { done, total: frozen.length, reported };
}

// milestoneBadgeText renders the compact pill's label + tooltip from a MilestoneProgress,
// so the board (Overview/RunsList) stays in lockstep (PRD #265 M2). A
// reported run shows `M{done}/{total}`; an unreported one shows an en-dash numerator and
// says so in the tooltip, never a `0/N` that reads as failure on a done run.
//
// PRD #1064 M3: `inProgress` appends a `◐` in-progress marker to the label when the run
// has at least one milestone in progress — the same "something is happening now" signal
// the run-view row marks and the TUI carry. It defaults to false so every existing
// caller (and the not-in-progress case) renders exactly the pre-#1064 label.
export function milestoneBadgeText(
  p: MilestoneProgress,
  inProgress = false,
): { label: string; title: string } {
  const base = p.reported ? `M${p.done}/${p.total}` : `M–/${p.total}`;
  const title = p.reported
    ? "Milestones reported complete of the approved plan"
    : "No milestone completion reported for this run";
  return { label: inProgress ? `${base} ◐` : base, title };
}

// firstInProgressMilestoneId returns the FIRST frozen milestone id that is in progress,
// by frozen order — the D4 selection rule shared by every surface: when several ids are
// in progress only the first by frozen order is the one named / marked / attached to the
// "now" strip. null when nothing is in progress (or the run carries no frozen list). The
// frozen list is the source of order; milestones_in_progress is only a membership set.
export function firstInProgressMilestoneId(run: {
  milestones?: Milestone[] | null;
  milestones_in_progress?: string[] | null;
}): string | null {
  const frozen = run.milestones ?? [];
  const inProgress = new Set(run.milestones_in_progress ?? []);
  for (const m of frozen) {
    if (inProgress.has(m.id)) return m.id;
  }
  return null;
}

// effectiveMilestoneAgents returns the run's per-milestone agent attributions
// (milestones_agents) filtered to entries whose milestone id is CURRENTLY in progress AND NOT
// already completed — the PRD #1224 D6 read-time re-filter — in FROZEN milestone order
// (run.milestones is the source of order, never the milestones_agents array order). This is the
// D8 "effective attribution" trigger: ONLY a non-empty result activates per-milestone rendering;
// null / [] / stale-only (entries whose id is not in the live in-progress set) all yield [] and
// fall the surface back to the pre-#1224 render. A duplicate id keeps its first entry (the server
// validates uniqueness, so this is defensive).
//
// The completed re-filter mirrors the Go/TUI helper (api/cmd/uzi/tui_detail_rail.go
// effectiveMilestoneAgents, which likewise excludes `completed[ma.ID]`) and the render's OWN
// done-precedence: MilestoneRows marks a milestone ✓ done whenever its id is in
// milestones_completed, ahead of in-progress. The server validates milestones_completed and
// milestones_in_progress INDEPENDENTLY, so an id can be reported in BOTH — and a done milestone
// must never show a live "now working" strip. Excluding completed ids here keeps that suppression
// consistent across web and TUI/CLI.
export function effectiveMilestoneAgents(run: {
  milestones?: Milestone[] | null;
  milestones_in_progress?: string[] | null;
  milestones_completed?: string[] | null;
  milestones_agents?: MilestoneAgent[] | null;
}): MilestoneAgent[] {
  const frozen = run.milestones ?? [];
  const inProgress = new Set(run.milestones_in_progress ?? []);
  const completed = new Set(run.milestones_completed ?? []);
  const byId = new Map<string, MilestoneAgent>();
  for (const a of run.milestones_agents ?? []) {
    if (!byId.has(a.id)) byId.set(a.id, a);
  }
  const out: MilestoneAgent[] = [];
  for (const m of frozen) {
    if (!inProgress.has(m.id)) continue;
    if (completed.has(m.id)) continue;
    const a = byId.get(m.id);
    if (a) out.push(a);
  }
  return out;
}

// uniqueLiveMatchMilestoneId returns the milestone id of the SINGLE effective attribution
// whose declared agent byte-matches the live activity agent — the PRD #1224 D3 live-
// enrichment join. Returns null on ZERO or TWO-OR-MORE matches: a repeated role is ambiguous,
// so live tool/age is suppressed on ALL strips rather than guessed onto one. activityAgent is
// the current_activity.agent the strip would enrich from (null/undefined/"" never matches).
export function uniqueLiveMatchMilestoneId(
  effective: MilestoneAgent[],
  activityAgent: string | null | undefined,
): string | null {
  if (!activityAgent) return null;
  let match: string | null = null;
  for (const e of effective) {
    if (e.agent !== activityAgent) continue;
    if (match !== null) return null; // two-or-more → ambiguous, suppress on all
    match = e.id;
  }
  return match;
}

// hasActiveRun reports whether a card's latest run is still non-terminal. The
// start-run gate reads this instead of a separate listRuns fan-in (PRD §2).
export function hasActiveRun(run: LatestRun | null | undefined): boolean {
  return run != null && !isTerminalRun(run.status);
}

// activeRunInHistory is the issue view's start-run gate input (PRD §3): the board
// reads a card's single latest_run, but the issue view already has full run
// history, so it checks whether any run in that history is still non-terminal.
export function activeRunInHistory(runs: { status: string }[]): boolean {
  return runs.some((r) => !isTerminalRun(r.status));
}

// canOpenRunView gates the in-app run-view link: only the owner may open a run (a
// non-owner would 403 on GetRunByIDForUser), so the link renders only when the
// server flagged the latest run is_mine.
export function canOpenRunView(run: LatestRun | null | undefined): boolean {
  return run != null && run.is_mine;
}

// retryHint is the "×N" suffix shown when an issue has run more than once.
export function retryHint(runCount: number): string | null {
  return runCount > 1 ? `×${runCount}` : null;
}

// isAwaitingApproval flags a run that should raise the board's attention strip —
// a human is the blocker while a worker is held busy.
export function isAwaitingApproval(status: string): boolean {
  return status === "awaiting_approval";
}

// isAwaitingInput is its PRD #88 SIBLING, deliberately not a widening of it. The two
// human-in-the-loop reasons are a distinct run status precisely so a surface can tell
// "approve my plan" from "answer my question" (PRD Decision 3); folding them into one
// predicate would put back exactly what the status split removed, and the board strip
// would then tell a user to approve a plan that does not exist.
//
// What they SHARE is the treatment: same warn tone, same loud card ring, same strip
// (D-O #4). needsHumanAttention below is where that sharing is expressed, once.
export function isAwaitingInput(status: string): boolean {
  return status === "awaiting_input";
}

// isAwaitingFollowup is the PRD #517 THIRD sibling, mirroring the deliberate
// isAwaitingInput split rather than widening it. An interactive task run parked
// awaiting the user's next follow-up is a distinct "your-turn" state: it does not
// self-resume (unlike limit_wait) and it is not an unanswered question (unlike
// awaiting_input), so a surface can tell "send your next follow-up" from "answer my
// question". What it SHARES with the other parks is the treatment — warn tone, loud
// card ring, favicon dot — expressed once in needsHumanAttention below.
export function isAwaitingFollowup(status: string): boolean {
  return status === "awaiting_followup";
}

// needsHumanAttention is the union: a run parked on ANY human decision. Use it for
// presentation that is identical for both (the card ring, the favicon dot); use the two
// predicates above wherever the WORDING differs, which is anywhere a human reads it.
export function needsHumanAttention(status: string): boolean {
  return (
    isAwaitingApproval(status) ||
    isAwaitingInput(status) ||
    isAwaitingFollowup(status) ||
    status === "codex_idle_stall_held" ||
    status === "retained_recovery_held" ||
    status === "retained_recovery_adoption_failed" ||
    status === "retained_continuation_unwitnessed" ||
    status === "worker_requeue_exhausted" ||
    status === "worker_memory_pressure" ||
    status === "anthropic_spend_limit" ||
    holdEntry(status)?.attention === true
  );
}
