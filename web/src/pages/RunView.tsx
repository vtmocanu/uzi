// Run-page prototype: current work lives with the milestone rows. Terminal
// states get a hero banner: the MR link is the run's entire output and must
// not hide in chrome. The breadcrumb keeps PRD #12's in-app board / issue links.

import { FreshResumeSection } from "../components/FreshResumeSection";
import { freshResumeEligible } from "../lib/freshResumeText";
import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useParams } from "react-router-dom";
import {
  api,
  ApiError,
  gateRevisionMismatchCurrent,
  isPlanExpiredRefusal,
  isOutcomePendingConfirmation,
  preferForgeUrl,
  isTerminalRun,
  type Repo,
  type AgentSource,
  type Run,
  type Worker,
} from "../lib/api";
import { useAuth, useOptionalAuth } from "../auth/AuthContext";
import { mergeRequestUrl } from "../lib/forgeUrls";
import { errorMessage } from "../lib/apiError";
import { changedMilestones } from "../lib/milestoneReset";
import { MilestoneResetHistory } from "./runView/MilestoneResetHistory";
import { canToggleWaitOnLimit, formatCountdown, isProviderGatewayLimit, providerGatewayLimitDetail, providerGatewayLimitHeadline, runWindowLabel, usageLimitPhrase } from "../lib/limitWait";
import {
  budgetRightLabel,
  extendBudgetView,
  extendEnabled,
  formatBudgetDuration,
  formatLocalTime,
} from "../lib/budget";
import { ExtendTimePopover } from "../components/ExtendTimePopover";
import { canReworkNow, canToggleMrRework, effectiveMrRework } from "../lib/mrRework";
import { canToggleCiAutofix, effectiveCiAutofix } from "../lib/ciAutofix";
import { repoAgentFolder } from "../lib/repoAgentFolder";
import { stripUnsafeChars } from "../lib/safeText";
import { leadConfigView, leadConfigViewInput } from "../lib/leadConfig";
import { useDemoMode } from "../lib/demoMode";
import { maskRepoPath } from "../lib/demoMask";
import { sanitizeLabel } from "../lib/sanitizeLabel";
import { useNow } from "../lib/useNow";
import { useMaintenance } from "../lib/useMaintenance";
import { ForgeOriginStatus } from "../components/ForgeOriginStatus";
import { forgeWaitMode, forgeWaitLabel, forgeWaitPhase, publicationHoldCopy } from "../lib/forgeCooldown";
import { diskWaitMode, diskWaitLabel, diskWaitDescription } from "../lib/diskRecovery";
import { credentialSwitchHold } from "../lib/credentialSwitchHold";
import { isCredentialSwitchRefusedLane } from "../lib/credentialOverride";
import {
  effectiveRunStatus,
  parkLabel,
  formatElapsed,
  healthFlagLabel,
  isMaintenanceQueued,
  maintenanceQueueText,
  isReserveQueued,
  isReserveHeldPause,
  reserveQueueText,
  RESERVE_RESUME_CONFIRM,
  codexAdmissionText,
  accountCooldownText,
  displayHealthReason,
  healthHint,
  queuedBlockerPrecedesCodexAdmission,
  isStoppedRun,
  isRejectedRun,
  isNonCompletionHold,
  completionPanelEarlyReturn,
  completionPanelHeld,
  milestoneBadge,
  mrChipState,
  mrChipSuffix,
  mrChipTitle,
  shadowSignal,
  shouldShowHealthFlag,
  sourceEndDeclinedCopy,
} from "../lib/runBadge";
import { latestActivity } from "../lib/runActivity";
import { stageForMessages } from "../lib/runStage";
import { PlainMarkdownExcerpt } from "../components/PlainMarkdownExcerpt";
import { RunProgressCard, runProgressCardVisible } from "../components/RunProgressCard";
import { WeeklyLimitBanner, weeklyLimitParked } from "../components/WeeklyLimitBanner";
import { forgeNounLower, forgeNounSentence, mrAbbrev, mrRefSymbol } from "../lib/forgeNoun";
import { pauseOrigin, type PauseOrigin } from "../lib/pauseOrigin";
import { useRunStream } from "../lib/useRunStream";
import { deriveRunUsage, hasSideUsage } from "../lib/runUsage";
import { statusSinceIso } from "../lib/statusSince";
import { firstStartIso } from "../lib/runDuration";
import { CIFixRunHeader } from "../components/CIFixRunHeader";
import { RecoveryArchivesPanel } from "../components/RecoveryArchives";
import { HeldPublicationPanel } from "../components/HeldPublicationPanel";
import { SalvagePanel } from "../components/SalvagePanel";
import { RunIssueRef } from "../components/RunIssueRef";
import { RunHarnessDecision } from "../components/RunHarnessDecision";
import { RunCreatedIssues } from "../components/RunCreatedIssues";
import { RunCredential } from "../components/RunCredential";
import { HarnessBadge } from "../components/HarnessBadge";
import {
  CredentialEpochList,
  RunCredentialOverride,
  SwitchTokenAction,
} from "../components/RunCredentialOverride";
import { CredentialDisabledPanel, isCredentialDisabledHold } from "../components/CredentialDisabledPanel";
import { CredentialsResetPanel, isCredentialsResetHold } from "../components/CredentialsResetPanel";
import { CredentialSwitchHoldPanel } from "../components/CredentialSwitchHoldPanel";
import { RunPriorityBadge } from "../components/RunPriorityBadge";
import { formatDuration } from "../components/RunEvent";
import { RunUsagePanel, RunUsageTailBlock } from "../components/RunUsage";
import { RunParkDiskFacts } from "../components/RunParkDiskFacts";
import { ActivityFeed } from "../components/ActivityFeed";
import { RunControls, SteerQueueCard } from "../components/SteerQueueCard";
import { QuestionPanel, UnreadableQuestion } from "../components/QuestionPanel";
import { deriveOpenQuestion } from "../lib/runQuestion";
import { PlanCrossCheck } from "../components/PlanCrossCheck";
import { CheckerActivitySummary } from "../components/CheckerActivitySummary";
import { CodeCrossCheck } from "../components/CodeCrossCheck";
import { Markdown } from "../components/Markdown";
import { JobResultPanel } from "./runView/JobResultPanel";
import { PolicyHoldPanel, isPolicyHeld } from "./runView/PolicyHoldPanel";
import { Alert, Badge, Button, Card, PageHeader, StatusPill, cx, type BadgeTone } from "../components/ui";
import { Modal } from "../components/Modal";
import { summaryCollapse } from "../lib/prefs";
import { ExternalLinkIcon } from "../components/icons";
import { gateMismatchMessage, PLAN_EXPIRED_MESSAGE, PlanPanel, SeededPlanPanel, type GateMismatch } from "./runView/PlanPanel";
import { CapabilitySources } from "./runView/CapabilitySources";
import { InjectedEnvSection } from "./runView/InjectedEnvSection";
import { RemediationEvidence } from "./runView/RemediationEvidence";
import { FullPlanPanel } from "./runView/FullPlanPanel";
import { CompletionPending } from "./runView/CompletionPending";
import { SemanticDrift } from "./runView/SemanticDrift";
import { JudgePanel } from "./runView/JudgePanel";
import { CompletionDecisionPanel } from "./runView/CompletionDecisionPanel";
import { DeliveredCard, hasDeliveredSection } from "./runView/DeliveredCard";

// The Plan cluster moved to ./runView/PlanPanel; re-exported so external importers
// and tests stay byte-identical.
export { PlanPanel, SeededPlanPanel, derivePlanRevision } from "./runView/PlanPanel";

// The Judge cluster moved to ./runView/JudgePanel; re-exported so external importers
// (Judge.tsx's TriageSummary) and tests stay byte-identical.
export { JudgePanel, JUDGE_POLL_MAX_TRIES, TriageSummary } from "./runView/JudgePanel";

// PRD #1227 M4: the owner completion-decision surface, an exported component re-exported here
// (mirroring CompletionStatePanel's exported shape) so its tests can import it from ./RunView.
export { CompletionDecisionPanel } from "./runView/CompletionDecisionPanel";

function RunSettingsDisclosure({ children }: { children: ReactNode }) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const close = () => {
    setOpen(false);
    trigger.current?.focus();
  };
  return (
    <div className="relative" onKeyDown={(event) => {
      if (event.key === "Escape" && open) {
        event.preventDefault();
        event.stopPropagation();
        close();
      }
    }}>
      <button ref={trigger} type="button"
        className="whitespace-nowrap rounded-md border border-edge px-3 py-1.5 text-sm text-muted"
        onKeyDown={(event) => {
          if (event.key === "Enter" || event.key === " ") {
            event.preventDefault();
            if (open) close();
            else setOpen(true);
          }
        }} aria-expanded={open}
        aria-controls="run-settings" onClick={() => open ? close() : setOpen(true)}>
        Run settings ▾
      </button>
      <div id="run-settings" hidden={!open}
        className={cx("absolute left-0 z-20 mt-2 w-[min(32rem,85vw)] gap-4 lg:left-auto lg:right-0 rounded-lg border border-edge bg-surface p-4 shadow-xl", open ? "grid" : "hidden")}>
        {children}
      </div>
    </div>
  );
}

// LiveElapsed ticks a wall-clock timer for a still-running run.
function LiveElapsed({ since }: { since: string }) {
  const now = useNow(1000);
  const start = new Date(since).getTime();
  if (!Number.isFinite(start)) return null;
  return <span className="text-xs tabular-nums text-faint">{formatDuration(now - start)}</span>;
}

// PRD #1189: the running run's elapsed text, budget-aware. When the run carries a wall-clock
// budget (budget_total_seconds non-null) it reads `3h 48m / 8h` — the left side the paused-aware
// active time aged client-side (see budget.ts, "one clock"), the right side the frozen budget
// plus `+<ext>` once extended (`8h+2h`, never `10h`). It is focusable with a dotted underline so
// the deadline detail opens on focus/tap as well as hover, not only through the title. A
// null-budget kind (chat/judge/interactive) or an older api (rollout skew) falls back to today's
// plain elapsed.
function RunBudgetElapsed({ run }: { run: Run }) {
  const now = useNow(1000);
  const view = extendBudgetView(run, now);
  if (!view) {
    // Plain elapsed, spanning from the first start (firstStartIso) for a null-budget kind or an older api.
    const since = firstStartIso(run);
    return since ? <LiveElapsed since={since} /> : null;
  }
  const deadline = formatLocalTime(view.deadlineIso);
  const tip =
    `Budget ${budgetRightLabel(view)}. Paused time does not count.` +
    (deadline ? ` Times out ${deadline}.` : "");
  // A `title` on a focusable generic element becomes its accessible NAME, which would announce
  // the budget/deadline but SWALLOW the visible "used" figure. An explicit aria-label restores
  // it: the used value alongside the budget and the deadline, so a screen-reader user hears the
  // same three facts a sighted one reads.
  const label =
    `Used ${formatBudgetDuration(view.usedSec)} of ${budgetRightLabel(view)} budget.` +
    (deadline ? ` Times out ${deadline}.` : "") +
    " Paused time does not count.";
  return (
    <span
      tabIndex={0}
      title={tip}
      aria-label={label}
      className="cursor-help text-xs tabular-nums text-faint underline decoration-dotted decoration-faint underline-offset-2 outline-hidden focus-visible:text-fg focus-visible:outline-2 focus-visible:outline-brand focus-visible:outline-offset-2"
    >
      {formatBudgetDuration(view.usedSec)} <span className="text-faint">/ {budgetRightLabel(view)}</span>
    </span>
  );
}

// PRD #3244: the lead agent's configuration chip. Focusable so the sources open on focus/tap, not
// only hover; the explicit aria-label restores the visible chip text that a bare `title` would
// swallow from the accessible name (the RunBudgetElapsed pattern). Renders nothing for a run
// outside the lead lane.
function LeadConfigChip({ run }: { run: Run }) {
  const view = leadConfigView(leadConfigViewInput(run));
  if (!view.chip) return null;
  // The pre-claim form is muted, as in the mockup: nothing is resolved until a worker claims it.
  const { preClaim } = view;
  return (
    <span
      tabIndex={0}
      title={view.lines.join("\n")}
      aria-label={`${view.chip}. ${view.lines.join(". ")}`}
      className={cx(
        "inline-flex cursor-help items-center whitespace-nowrap rounded-md border border-neutral-border bg-neutral-surface px-1.5 py-0.5 text-[11px] font-medium outline-hidden focus-visible:outline-2 focus-visible:outline-brand focus-visible:outline-offset-2",
        preClaim ? "text-faint" : "text-neutral-fg",
      )}
    >
      {view.chip}
    </span>
  );
}

// ParkedElapsed shows a parked run's elapsed. The clock is stopped, so it is a STATIC span, not a
// ticker: the frozen used time over the budget, then how much of the budget remains when the run
// resumes (the deadline itself is omitted — it moves with the pause). A run with no wall budget
// keeps today's plain "· clock stopped" line, measured from the first start to when the hold landed
// (status_since, issue #1727, with the updated_at fallback; the same instant PausedPanel shows).
function ParkedElapsed({ run }: { run: Run }) {
  if (!run.started_at) return null;
  const view = extendBudgetView({ ...run, status: "paused" }, Date.now());
  if (!view) {
    // Issue #2004: the no-budget line is a plain wall span, so it anchors on the first start.
    // The `?? run.started_at` only narrows the type: firstStartIso already falls back to it.
    return (
      <span className="text-xs tabular-nums text-faint">
        {formatDuration(Date.parse(statusSinceIso(run)) - Date.parse(firstStartIso(run) ?? run.started_at))} · clock stopped
      </span>
    );
  }
  return (
    <span className="text-xs tabular-nums text-faint">
      {formatBudgetDuration(view.usedSec)}{" "}
      <span className="text-faint">
        / {budgetRightLabel(view)} · {formatBudgetDuration(view.remainingSec)} left when resumed · clock stopped
      </span>
    </span>
  );
}

// PRD #1189: the near-timeout panel, modelled on LimitWaitPanel — a full-width warn card
// rendered under the header while the near-timeout ("slow") flag is up. It states what will
// happen and when, that committed work is safe (the checkpoint sentence, omitted when
// checkpoint_tip_at is null), and offers the one action row: Extend (owner, when the cap allows)
// and Stop. A non-owner sees inert text, never a button that 404s.
//
// Exported like the sibling park panels so its copy and gating are reachable without mounting
// the whole page.
export function NearTimeoutPanel({
  run,
  busy,
  canSteer = true,
  onExtend,
  onStop,
}: {
  run: Run;
  busy: boolean;
  canSteer?: boolean;
  onExtend: (seconds: number) => void | Promise<boolean | void>;
  onStop: () => void;
}) {
  const now = useNow(1000);
  // Only while the near-timeout flag is actually up (the same gate the header action uses).
  if (!(shouldShowHealthFlag(run.health, run.status) && run.health === "slow")) return null;
  const view = extendBudgetView(run, now);
  // No budget on the wire (rollout skew): the flag chip in the header still shows, but this
  // panel has nothing quantitative to say, so it stays out of the way.
  if (!view) return null;

  const deadline = formatLocalTime(view.deadlineIso);
  const checkpoint = checkpointSentence(run, now);
  const showExtend = canSteer && extendEnabled(run);

  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <p role="status" className="text-sm font-semibold text-warn">
            <span aria-hidden="true">⚠ </span>
            This run is close to its time limit
          </p>
          <p className="mt-0.5 text-xs text-muted">
            It has used <span className="tabular-nums text-fg">{formatBudgetDuration(view.usedSec)}</span> of its{" "}
            {budgetRightLabel(view)} budget and will be stopped
            {deadline ? (
              <>
                {" "}
                at <span className="tabular-nums text-fg">{deadline}</span>
              </>
            ) : null}{" "}
            unless you extend it.
          </p>
          {checkpoint && <p className="mt-1.5 text-xs text-muted">{checkpoint}</p>}
        </div>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          {canSteer ? (
            <>
              {showExtend && (
                <ExtendTimePopover run={run} busy={busy} onSubmit={onExtend} triggerVariant="primary" />
              )}
              <Button variant="danger" size="sm" disabled={busy} onClick={onStop}>
                Stop run
              </Button>
            </>
          ) : (
            <span className="text-xs text-muted">Only the run's owner can extend or stop it.</span>
          )}
        </div>
      </div>
    </div>
  );
}

// checkpointSentence renders the near-timeout panel's "committed work is safe" line from
// checkpoint_tip_at (a timestamp; there is no checkpoint-sha field on the DTO) and the branch.
// Returns null when checkpoint_tip_at is absent — the sentence is then omitted entirely.
function checkpointSentence(run: Run, nowMs: number): string | null {
  if (!run.checkpoint_tip_at) return null;
  const t = Date.parse(run.checkpoint_tip_at);
  if (!Number.isFinite(t)) return null;
  const age = formatElapsed(nowMs - t);
  const where = run.branch ? ` (${stripUnsafeChars(run.branch)})` : "";
  return `Work already committed is safe: the last checkpoint was pushed ${age} ago${where}.`;
}

// HealthFlag renders the run-health warn chip in the header (PRD #47
// Decision 10): `⚠ <label> · stuck for Xm — <reason>`. The run view is owner/admin
// only; optional health_reason is shown when available. It ticks the
// "stuck for Xm" coarsely (30s) since a stalled run emits no messages to force a
// re-render. The near-timeout flag ("slow", PRD #1170) instead counts DOWN to the run's
// deadline_at (`· 1h 5m left`, or `· stopping` past it), falling back to "stuck for Xm"
// when deadline_at is absent (rollout skew). The VISIBLE pill renders only for a flagged, flaggable run; the sr-only
// live region beside it is ALWAYS mounted (empty otherwise) — see the note at its
// render for why the announcement cannot ride the pill itself (#185).
/**
 * The stuck/health pill. Exported for the same reason RunHeading and RunCompletedLine are:
 * `RunView` needs routing, a live stream and a dozen API mocks to mount, and `health_reason`
 * renders only in this branch — so without this the strip below could not be asserted.
 */
export function HealthFlag({ run }: { run: Run }) {
  const now = useNow(30_000);
  const maintenanceReason = useMaintenance().status?.reason;
  // PRD #3454: maintenance mode holding this queued run back takes precedence over every
  // health flag (the detector may still say waiting_worker). A calm info line, no "stuck
  // for" clock: the wait is the admin's drain, not a fault.
  const maintenance = isMaintenanceQueued(run);
  // PRD #3522: the weekly usage reserve is the same kind of deliberate wait (maintenance wins;
  // the reserve outranks Codex account admission, as in the server's health ladder).
  const reserve = !maintenance && isReserveQueued(run);
  const admission = codexAdmissionText(run, now);
  const primaryAdmission = !maintenance && !reserve && !queuedBlockerPrecedesCodexAdmission(run) ? admission : null;
  const cooldown = accountCooldownText(run, now);
  const reason = displayHealthReason(run);
  const hint = healthHint(run);
  const show = !maintenance && !reserve && !primaryAdmission && shouldShowHealthFlag(run.health, run.status);
  const queueAdvice = !maintenance && !reserve && !primaryAdmission && !show && run.status === "queued" ? reason : null;
  const since = run.health_since ? Date.parse(run.health_since) : NaN;
  // Near timeout ("slow", PRD #1170) counts DOWN to run.deadline_at instead of the
  // since-flagged "stuck for Xm" every other flag keeps: `· 1h 5m left`, or `· stopping`
  // once it has passed. When deadline_at is absent (a pre-#1170 api pod, rollout skew) it
  // falls back to "stuck for Xm" — deadline_at never leaks into another flag's suffix.
  const nearTimeout = run.health === "slow" && run.deadline_at != null;
  const countdown = nearTimeout ? formatCountdown(run.deadline_at ?? null, now) : null;
  const suffix = nearTimeout
    ? countdown
      ? ` · ${countdown} left`
      : " · stopping"
    : Number.isFinite(since)
      ? ` · stuck for ${formatElapsed(now - since)}`
      : "";
  const stuck = show ? suffix : "";
  // What the live region announces — the flag's short label, once, when it arrives.
  // DELIBERATELY NOT the ticking "stuck for Xm": that changes every 30s and would make
  // the region re-announce on every tick, the same countdown-in-a-live-region hostility
  // the park panel's role="status" note warns about. The stuck time and reason stay in
  // the visible pill, which no screen reader is listening to.
  const announce = maintenance
    ? maintenanceQueueText(maintenanceReason)
    : reserve
      ? reserveQueueText(run.reserve_hold_reason)
      : cooldown ?? primaryAdmission ?? (show
        ? (healthFlagLabel(run.health) ?? "")
        : queueAdvice ?? "");
  return (
    <>
      {queueAdvice && <span className="text-xs text-warn">{queueAdvice}</span>}
      {cooldown && <span className="text-xs text-info">{cooldown}</span>}
      {primaryAdmission && (
        <span data-queue-reason={run.queue_reason} className="text-xs text-info">{primaryAdmission}</span>
      )}
      {maintenance && (
        <span
          title={admission ?? undefined}
          data-queue-reason="maintenance"
          className="inline-flex items-center gap-1 rounded-full border border-info/40 bg-info/10 px-2 py-0.5 text-[11px] font-medium text-info"
        >
          {maintenanceQueueText(maintenanceReason)}
        </span>
      )}
      {reserve && (
        <span
          data-queue-reason="weekly_reserve"
          className="inline-flex items-center gap-1 rounded-full border border-info/40 bg-info/10 px-2 py-0.5 text-[11px] font-medium text-info"
        >
          {reserveQueueText(run.reserve_hold_reason)}
        </span>
      )}
      {show && (
        // A PLAIN (non-live) span: the sr-only region below owns the announcement.
        // role="status" used to sit HERE, and that was the bug the comment denied — a
        // live region mounted in the same tick as its first message is silent, because
        // assistive tech announces CHANGES to a region that already existed (#185;
        // Board.tsx S5). This pill mounts together with the flag, so it never announced.
        // The reason is inline; the tooltip keeps any independently active admission detail.
        <span title={admission ?? undefined} className="inline-flex items-center gap-1 rounded-full border border-warn/40 bg-warn/10 px-2 py-0.5 text-[11px] font-medium text-warn">
          ⚠ {healthFlagLabel(run.health)}
          {stuck}
          {/* A single display cell, including server-composed manual attribution. */}
          {reason && <span className="font-normal"> — {reason}</span>}
        </span>
      )}
      {/* Issue #4257: the fixed owner hint for a withheld run, from the web's own copy. */}
      {show && hint && <span data-health-hint className="text-xs text-muted">{hint}</span>}
      {/* ALWAYS MOUNTED, empty until a flag arrives — mirrors RunView's parkAnnounce
          region and Board.tsx's S5 pattern. This is what actually announces the flag: a
          region that already exists narrates its next content change, where one mounted
          together with its first message stays silent. */}
      <span className="sr-only" role="status" aria-live="polite">
        {announce}
      </span>
    </>
  );
}

function isPolicyPending(run: Run): boolean {
  return !isTerminalRun(run.status) && run.outcome_pending?.reason === "codex_policy_hold_pending";
}

function policyBlocksContinuation(run: Run): boolean {
  return isPolicyHeld(run) || isPolicyPending(run);
}

// CompletionStatePanel shows bounded server completion fields, with untrusted text
// sanitized at the render boundary. A hold's context describes same-worker custody,
// never durability across workers. Policy cases have their own presentation.
export function CompletionStatePanel({ run }: { run: Run }) {
  if (policyBlocksContinuation(run)) return null;
  // A non-completion hold (NON_COMPLETION_HOLDS: credential, provider, token-switch,
  // base-attestation, repo-agent source, iteration, run-override ...) is not a completion state;
  // its own badge, panel and announcement cover it.
  if (completionPanelEarlyReturn(run)) return null;
  const phase = run.completion_phase ?? "";
  const held = completionPanelHeld(run);
  if (phase === "" && !held) return null;
  const unmet = run.completion_unmet ?? [];
  const attempts = run.completion_attempts ?? 0;
  return (
    <Card className="p-4">
      <h2 className="text-sm font-semibold text-fg">Completion state</h2>
      <p className="mt-1 text-xs text-muted">
        Structural completion attempts:{" "}
        <span className="font-mono tabular-nums text-fg">{attempts}</span>
      </p>
      {unmet.length > 0 && (
        <div className="mt-3">
          <h3 className="text-xs font-medium text-muted">Unmet milestones</h3>
          <ul className="mt-1.5 space-y-1">
            {unmet.map((id) => (
              <li key={id} className="font-mono text-sm text-fg">
                {stripUnsafeChars(id)}
              </li>
            ))}
          </ul>
        </div>
      )}
      {run.hold_context && (
        <p className="mt-3 rounded border border-warn/40 bg-warn/10 p-2 text-xs text-warn">
          Hold context:{" "}
          <span className="font-mono">{stripUnsafeChars(run.hold_context)}</span>. This
          completion hold is available on the same worker only — it is not durable across
          workers.
        </p>
      )}
    </Card>
  );
}

// PRD #362 M4: one delta's kind → its badge tone, glyph and label. added is a green +,
// changed a blue ~, dropped a red − — so the three read apart by shape AND colour, not
// colour alone (Decision 6 wants them "visually distinct"). An unexpected kind (the server
// validates the enum on persist, Decision 6, so this should not happen) falls back to a
// neutral bullet rather than crashing the list.
const DELTA_KIND: Record<string, { tone: BadgeTone; glyph: string; label: string }> = {
  added: { tone: "ok", glyph: "+", label: "added" },
  changed: { tone: "info", glyph: "~", label: "changed" },
  dropped: { tone: "danger", glyph: "−", label: "dropped" },
};

/**
 * PRD #362 M4 (Decisions 2/6/9/10): the run-summary cards — the intent summary ("what this
 * run will implement"), the plan summary (labelled proposed/approved from run status,
 * Decision 2 — never regenerated), and the plan's deltas from the original ask (Decision 6).
 * PRD #1798 M7 adds the "Delivered" section (runView/DeliveredCard): the run's published PR
 * description, rendered as plain text only, under the same collapse, or just the last
 * description-write outcome note when nothing was ever published.
 *
 * Rendered ONLY once there is something to show: an intent or plan summary, or a Delivered
 * section (hasDeliveredSection). Until then this returns null and the issue-title header
 * (RunHeading) stands as the fallback (Decision 1's accepted consequence, and the
 * seeded/pre-approved intent-only shape of Decision 5). Live update rides the existing
 * useRunStream: M1 emits a run-updated WS frame on summary persist, so refreshRun re-reads
 * the DTO and this re-renders with no code here.
 *
 * The whole section is collapsible and the choice is remembered PER RUN for 7 days via
 * summaryCollapse; the default is expanded at the gate and collapsed afterwards. All summary text is UNTRUSTED — model
 * output over an attacker-influenceable issue/PRD/plan. The intent and plan paragraphs
 * render through the shared hardened <Markdown> sink (issue #423, revising the "rendered as
 * text (web)" clause of Decision 10) — the same untrusted-LLM trust boundary the judge
 * summary_md already crosses: stripUnsafeChars runs BEFORE the parse (bidi/zero-width gone,
 * even inside fenced code) and there is NO rehype-raw, so raw HTML stays inert text. The
 * deltas stay escaped plain text through stripUnsafeChars: they render inline next to a
 * badge and <Markdown>'s block-level docs-prose <p> would break that tight layout. The rest
 * of Decision 10 holds — the runner is still tool-less (untrusted text drives no action) and
 * the CLI still routes every summary string through cellText (plain). report_md (a different
 * surface, issue #279) remains escaped plain text; see its own comment below.
 *
 * Exported for a direct render test: RunView itself needs routing, a live stream and a dozen
 * API mocks to mount, so the card states could not otherwise be asserted.
 */
export function RunSummary({ run }: { run: Run }) {
  // The explicit per-run preference wins over the state-dependent default.
  const [collapsed, setCollapsed] = useState(() => summaryCollapse.getCollapsed(run.id) ?? run.status !== "awaiting_approval");
  useEffect(() => {
    setCollapsed(summaryCollapse.getCollapsed(run.id) ?? run.status !== "awaiting_approval");
  }, [run.id, run.status]);

  const intent = typeof run.summary_intent === "string" ? run.summary_intent.trim() : "";
  const plan = typeof run.summary_plan === "string" ? run.summary_plan.trim() : "";
  // Decision 6 (tolerate-on-read): anything that is not an array is treated as no-deltas,
  // never a crash. The server already coerces malformed jsonb to null (M1); this is the
  // defensive second line for a hand-built or future-shaped value reaching the renderer.
  const deltas = Array.isArray(run.summary_deltas) ? run.summary_deltas : [];
  const hasIntent = intent !== "";
  const hasPlan = plan !== "";
  // PRD #1798 M7: the published PR description ("Delivered") rides the same card and collapse.
  // False for a description with nothing in it and no outcome note, so no bare heading shows.
  const hasDelivered = hasDeliveredSection(run);

  // Nothing to show yet — the issue-title header stands (Decision 1/5).
  if (!hasIntent && !hasPlan && !hasDelivered) return null;

  const toggle = () => {
    const next = !collapsed;
    setCollapsed(next);
    summaryCollapse.setCollapsed(run.id, next);
  };

  // Decision 2: label derived from run status, never regenerated. "Proposed" at the gate,
  // "Approved" once the run is past it (a plan summary present on any non-gate status).
  const planLabel = run.status === "awaiting_approval" ? "Proposed plan" : "Approved plan";

  return (
    <Card className="space-y-4 p-4">
      <div className="flex items-center justify-between gap-2">
        <div className="min-w-0"><h2 className="text-sm font-semibold text-fg">Run summary</h2>
          {collapsed && <p className="mt-1 truncate text-xs text-muted"><PlainMarkdownExcerpt content={intent} /></p>}</div>
        <button
          type="button"
          onClick={toggle}
          aria-expanded={!collapsed}
          className="text-xs font-medium text-muted transition-colors hover:text-fg"
        >
          {collapsed ? "Expand" : "Collapse"}
        </button>
      </div>

      {!collapsed && (
        <div className="space-y-4">
          {hasIntent && (
            <section className="space-y-1">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-faint">
                What this run will implement
              </h3>
              <div className="judge-prose">
                <Markdown content={intent} />
              </div>
            </section>
          )}

          {hasPlan && (
            <section className="space-y-2">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-faint">{planLabel}</h3>
              <div className="judge-prose">
                <Markdown content={plan} />
              </div>

              {/* Decision 6: the plan's deltas from the original ask, or a plain
                  "no deviations" line when the plan matches it (empty array or null). */}
              {deltas.length === 0 ? (
                <p className="text-sm italic text-faint">No deviations — the plan matches the original ask</p>
              ) : (
                <ul className="space-y-1.5">
                  {deltas.map((d, i) => {
                    const kind = DELTA_KIND[d?.kind] ?? { tone: "neutral" as BadgeTone, glyph: "•", label: "note" };
                    return (
                      <li key={`${i}-${kind.label}`} className="flex items-start gap-2 text-sm">
                        <Badge tone={kind.tone} title={kind.label}>
                          <span aria-hidden="true">{kind.glyph}</span> {kind.label}
                        </Badge>
                        <span className="min-w-0 flex-1 whitespace-pre-wrap text-muted">
                          {stripUnsafeChars(typeof d?.text === "string" ? d.text : "")}
                        </span>
                      </li>
                    );
                  })}
                </ul>
              )}
            </section>
          )}

          {hasDelivered && <DeliveredCard run={run} />}
        </div>
      )}
    </Card>
  );
}

// capitalise fronts the window clause when it stands as its own sentence. The clause
// is built lower-case because its other use is mid-sentence ("sooner than the 5-hour
// window reopens …"), and one string serving both readings beats two near-identical
// ones that can drift apart.
function capitalise(s: string): string {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

/**
 * PRD #35: the usage-limit surface — the resume countdown while a run is parked, and
 * the per-run opt-in for the NEXT limit. One component for both because they are one
 * decision from the user's side, and splitting them would put the toggle in two
 * places depending on status.
 *
 * 🔴 THE TOGGLE DOES NOT UN-PARK A RUN, and the label has to survive being read in a
 * hurry by someone whose run is stuck. Flipping it off while parked changes what
 * happens at the NEXT limit; this park keeps its clock, and the way out of it is
 * Stop. That is why the checkbox says "future" in its own words rather than relying
 * on the section heading, and why it does not move or disappear when the run parks.
 *
 * Weight scales with state on purpose: parked, it is a warn box carrying the one
 * fact the user came for; otherwise it is a single faint line, because a control for
 * a limit nobody has hit yet must not outrank the run.
 *
 * Exported for the same reason HealthFlag and RunCompletedLine are — RunView needs
 * routing, a live stream and a dozen API mocks to mount, so the countdown and the
 * inertness rule would otherwise only be reachable through the whole page.
 */
export function LimitWaitPanel({
  run,
  busy,
  canSteer = true,
  onToggle,
  onStop,
  onResume,
}: {
  run: Run;
  busy: boolean;
  // False for a NON-OWNER viewer. Mirrors PlanPanel/QuestionPanel (MR !149): POST is
  // user-scoped, so a non-owner admin — who can legitimately open this owner-or-admin
  // run view — must not be shown a Stop or a wait-on-limit toggle that 404s. Both
  // controls are HIDDEN (not greyed) and replaced by inert text, because a disabled
  // control still invites a click and then refuses it. Defaults true so an owner is
  // never gated by an absent prop.
  canSteer?: boolean;
  onToggle: (enabled: boolean) => void;
  // web-ux F1: the panel carries its OWN Stop, rather than pointing at the one in the
  // steer card 596px below it. The old copy's "Stop it if you would rather not wait"
  // was the faintest text on the page (4.56 contrast) and named a control the user
  // then had to hunt for past the whole activity feed.
  onStop: () => void;
  // PRD #4320: owner Resume of a provider gateway-limit park (the only limit_wait the server lets
  // its owner resume). Omitted by the settings-disclosure mount, which never shows a parked run.
  onResume?: () => void;
}) {
  const parked = run.status === "limit_wait";
  // Only while parked: off the park there is no clock, and a 1s interval running
  // for the life of every run view is pure waste. 1s (not HealthFlag's 30s)
  // because the countdown drops to seconds in its last minute, which is exactly
  // when someone is watching it.
  const now = useNow(parked ? 1000 : null);

  // Terminal: no future limit to have an opinion about, and the server would no-op
  // the write anyway. Nothing renders at all — not a disabled checkbox, which would
  // only invite the question of why it is there.
  if (!canToggleWaitOnLimit(run.status)) return null;

  // Non-owner (#183): the setting is the owner's to change, so render its CURRENT state
  // as inert text rather than a disabled checkbox — the affordance-that-lies rule the
  // canSteer prop exists for, mirroring QuestionPanel's inert non-owner options.
  const toggle = canSteer ? (
    <label className="flex items-center gap-2 text-xs">
      <input
        type="checkbox"
        // h-4 w-4, matching Settings and every other checkbox in the app. This PRD
        // introduced the only h-3.5 in the codebase (web-ux nit).
        className="h-4 w-4 accent-brand"
        checked={run.wait_on_limit}
        disabled={busy}
        onChange={(e) => onToggle(e.target.checked)}
      />
      <span className={parked ? "text-fg" : "text-muted"}>
        Wait out future usage limits on this run
      </span>
    </label>
  ) : (
    <span className={cx("text-xs", parked ? "text-fg" : "text-muted")}>
      {run.wait_on_limit
        ? "Waiting out future usage limits on this run — only its owner can change this."
        : "Not waiting out future usage limits on this run — only its owner can change this."}
    </span>
  );

  if (!parked) return <div className="px-1">{toggle}</div>;

  // 🔴 THE COUNTDOWN READS retry_not_before, NEVER limit_resets_at. They are
  // different instants and the gap is not an offset: retry_not_before carries
  // jitter, is clamped, is cross-checked against the owner's own rate-limit gauge,
  // and is pool-aware — a user with a second credential that still has headroom is
  // promoted EARLIER than the dead credential's window reopens. limit_resets_at is
  // context ("which window, and when does it roll over"), which is why it renders as
  // a separate clause rather than as the number the user is waiting on.
  const countdown = formatCountdown(run.retry_not_before, now);
  const windowName = runWindowLabel(run.rate_limit_type);
  const resetsMs = run.limit_resets_at ? Date.parse(run.limit_resets_at) : NaN;
  const retryMs = run.retry_not_before ? Date.parse(run.retry_not_before) : NaN;
  const hasReset = Number.isFinite(resetsMs);

  // web-ux F4: rendered plainly, the two numbers read as a contradiction — "resumes in
  // 1h 36m" beside a window that reopens 57 minutes LATER. The code is right and the
  // gap is the pool-aware stamp doing its job, but nothing on the panel said so, and a
  // user who spots it concludes one of the numbers is wrong.
  //
  // Detected from the VALUES, not assumed: the ordering can go either way. The stamp
  // starts at max(worker reset, gauge reset), so jitter and the cross-check push it
  // LATER, while an alternative credential with headroom pulls it EARLIER. Only the
  // earlier case is surprising, so only it gets the clause.
  //
  // The wording claims the RULE, not the cause: retry_not_before means "the earliest
  // moment this user could spend anything", which is exactly "as soon as one of your
  // tokens can pay for it". Naming a second credential specifically would be a guess —
  // the DTO carries no field saying which leg of the computation won.
  const resumesEarly = hasReset && Number.isFinite(retryMs) && retryMs < resetsMs;
  const gateway = isProviderGatewayLimit(run.rate_limit_type);

  // Seconds on a multi-hour horizon are noise (web-ux nit): toLocaleString() renders
  // "01:37:11" for an instant that is only known to within a poll interval anyway.
  const resetText = hasReset
    ? new Date(resetsMs).toLocaleString(undefined, {
        dateStyle: "medium",
        timeStyle: "short",
      })
    : null;

  // Kept as SEPARATE clauses rather than one joined string: the window clause has to
  // sit inside the "sooner than …" sentence when the run resumes early, and the
  // attempt has to stay outside it. Joining them with " · " first put "attempt 2"
  // between "reopens <date>" and "because uzi resumes…", splitting one sentence
  // around an unrelated fact.
  const windowClause = windowName && resetText ? `the ${windowName} reopens ${resetText}` : windowName;
  // "attempt 1" is noise on a first park; the count only becomes information once the
  // run has been round more than once, which is also when the retry budget starts to
  // matter. The CAP is deliberately not on RunDTO (one server constant does not belong
  // on every row of a list response), so this is "attempt N", not "attempt N of M".
  const attemptClause = run.limit_wait_count > 1 ? `Attempt ${run.limit_wait_count}.` : null;

  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          {/* role="status" announces the PARK when this panel mounts — the heading
              below, not the countdown, which sits in a sibling <p> outside this live
              region and is deliberately NOT announced: a per-second countdown inside
              a live region would interrupt a screen reader every second, which is
              hostile. The park's arrival is separately narrated by ActivityFeed's own
              polite region when the limit_wait message lands.
              (This comment previously claimed the countdown was announced here. It
              was never true — the behaviour is correct and the comment was the bug,
              which is the kind that stops the next person from checking.) */}
          <p role="status" className="text-sm font-semibold text-warn">
            <span aria-hidden="true">⏸ </span>
            {gateway ? providerGatewayLimitHeadline() : `Paused on ${usageLimitPhrase(run.harness)}`}
          </p>
          <p className="mt-0.5 text-xs text-muted">
            {gateway ? (
              <>
                {providerGatewayLimitDetail(run.retry_not_before, now)}
                {attemptClause && ` ${attemptClause}`}
              </>
            ) : countdown ? (
              <>
                Resumes in <span className="tabular-nums text-fg">{countdown}</span>
                {resumesEarly && windowClause ? (
                  <> — sooner than {windowClause}, because uzi resumes as soon as any of your tokens can pay for it.</>
                ) : (
                  <>.{windowClause && ` ${capitalise(windowClause)}.`}</>
                )}
              </>
            ) : (
              // Past retry_not_before: the promotion pass runs on a ticker, so the
              // run is waiting on the next sweep rather than overdue. Counting up
              // into a negative would read as a fault where there is none.
              <>Resuming shortly.{windowClause && ` ${capitalise(windowClause)}.`}</>
            )}
            {!gateway && attemptClause && ` ${attemptClause}`}
          </p>
          {/* Keep the recovery limits legible alongside the Stop control. */}
          <p className="mt-1.5 text-xs text-muted">
            A successful recovery restores saved work. If saving the latest changes failed,
            recovery on another worker may be incomplete.
          </p>
          {/* PRD #1809 M6: checkpoint durability and the run's size on its worker. */}
          <RunParkDiskFacts run={run} />
        </div>
        {/* A ROW, not a column. As a column with items-end it wrapped under the prose
            at ordinary widths and left the Stop button stranded mid-panel with the
            checkbox orphaned beneath it — the two controls read as unrelated. Side by
            side they wrap as one unit and stay legible from 390px up. */}
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          {toggle}
          {gateway && canSteer && onResume && (
            <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
          )}
          {/* Non-owner (#183): no live Stop — inert text stating who can, never a greyed
              button that 404s. Mirrors the PlanPanel/QuestionPanel non-owner branches. */}
          {canSteer ? (
            <Button variant="danger" size="sm" disabled={busy} onClick={onStop}>
              Stop run
            </Button>
          ) : (
            <span className="text-xs text-muted">Only the run's owner can stop it.</span>
          )}
        </div>
      </div>
    </div>
  );
}

// PRD #1202: the guidance textarea's byte cap, mirroring the server's 8 KiB limit. Counted
// in BYTES (a multibyte char costs >1) so the client-side refusal matches the server's,
// never letting a body the server will 400 through as "under the limit".
const MAX_GUIDANCE_BYTES = 8192;

// PRD #1190: the pending-pause chip's text. "· now" for an immediate pause; "· after M<N>"
// on a milestone-structured run (N = pause_after_count + 1, the milestone the request waits
// to see complete); "· after the current step" on a milestone mode request against a run
// with no frozen list (milestone mode then parks at the next turn boundary).
// PRD #3522: a "reserve" request is filed by the weekly usage reserve, not the owner, and
// names itself ("· weekly usage reserve · after M<N>"), matching the CLI's suffix.
export function pauseRequestedLabel(run: Run): string {
  if (run.pause_mode === "now") return "Pause requested · now";
  const source = run.pause_mode === "reserve" ? " · weekly usage reserve" : "";
  const hasMilestones = milestoneBadge(run) != null;
  if (!hasMilestones) return `Pause requested${source} · after the current step`;
  const n = (run.pause_after_count ?? 0) + 1;
  return `Pause requested${source} · after M${n}`;
}

// confirmReserveResume gates an owner Resume of a run the weekly usage reserve parked: the
// resume records an override until the next weekly reset, so the owner confirms first. Any
// other run resumes without a prompt.
function confirmReserveResume(run: Run): boolean {
  return !isReserveHeldPause(run) || window.confirm(RESERVE_RESUME_CONFIRM);
}

// ReserveExemptLine states the owner's override of the weekly usage reserve while it lasts.
export function ReserveExemptLine({ run }: { run: Run }) {
  const until = run.reserve_exempt_until ? Date.parse(run.reserve_exempt_until) : NaN;
  // The server never clears the stamp on a finished run, so the line is for live runs only.
  if (isTerminalRun(run.status) || !Number.isFinite(until) || until <= Date.now()) return null;
  return (
    <span className="text-xs text-muted" data-reserve-exempt="true">
      Weekly usage reserve overridden until{" "}
      {new Date(until).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" })}
    </span>
  );
}

// checkpointLine renders the PausedPanel's "the checkpoint is safe" sentence from the
// run's milestone progress and branch — the fields the DTO actually carries (there is no
// checkpoint-sha field). "Milestone N is finished and its checkpoint is pushed (<branch>)."
// on a milestone run past its first; a branch-only sentence otherwise.
function checkpointLine(run: Run): string {
  const mb = milestoneBadge(run);
  const where = run.branch ? ` (${stripUnsafeChars(run.branch)})` : "";
  if (mb && mb.reported && mb.done > 0) {
    return `Milestone ${mb.done} is finished and its checkpoint is pushed${where}.`;
  }
  return `The last checkpoint is pushed${where}.`;
}

/**
 * PRD #1190 + #1189: the paused-run panel, modelled on LimitWaitPanel — a full-width parked
 * card rendered under `run.status === "paused"`. It says: the checkpoint is safe, how much of
 * the budget remains when you resume (PRD #1189), that nothing runs or is spent while it
 * waits, what happens on resume (behind a disclosure), and offers the action row (Resume,
 * Extend when the cap allows, Stop). Extend stays available while paused (PRD #1189 D4: the
 * extension is inert until the run resumes, but an owner may want to grant it now); the
 * budget-remaining sentence and the Extend action landed here with #1189.
 *
 * The "remains when you resume" figure comes from the frozen budget_wall_seconds + extension −
 * budget_used_seconds, NOT budget_total_seconds — which is null while paused because the
 * deadline moves (see budget.ts). A run with no wall budget simply omits the sentence.
 *
 * Non-owner (canSteer=false): the live controls are replaced by inert text (never a button
 * that 404s), the same rule LimitWaitPanel/QuestionPanel follow.
 */
export function PausedPanel({
  run,
  origin = "",
  busy,
  canSteer = true,
  onResume,
  onStop,
  onExtend,
}: {
  run: Run;
  origin?: PauseOrigin;
  busy: boolean;
  canSteer?: boolean;
  onResume: () => void;
  onStop: () => void;
  // PRD #1189: grant more time while paused. Optional so a caller that does not wire it (or a
  // run whose cap is 0/unknown, gated by extendEnabled below) simply shows no Extend.
  onExtend?: (seconds: number) => void | Promise<boolean | void>;
}) {
  // A completion hold (hold_reason='completion_blocked') also sits in `paused` but
  // recovers via the continue-decision path, not a plain resume — so it is excluded
  // here; the informational CompletionStatePanel + the "Completion blocked" StatusPill
  // cover it.
  // PRD #1732: a credential_disabled hold is server-parked and resumes on Enable, not on a
  // plain Resume; CredentialDisabledPanel covers it.
  if (
    run.status !== "paused" ||
    policyBlocksContinuation(run) ||
    run.hold_reason === "completion_blocked" ||
    // Every non-completion hold has its own panel or Resume gating (NON_COMPLETION_HOLDS).
    isNonCompletionHold(run.hold_reason)
  )
    return null;

  // The pause landed when the run entered the state: status_since (issue #1727), falling back to
  // updated_at only when it is absent/null/unparseable (updated_at moves on unrelated writes such
  // as an extend). Rendered as a local wall-clock time ("11:02"), matching the mock heading.
  const pausedMs = Date.parse(statusSinceIso(run));
  const pausedAt = Number.isFinite(pausedMs)
    ? new Date(pausedMs).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
    : null;

  // PRD #1189: "N of the M budget remains when you resume" — from the frozen budget, not the
  // (null-while-paused) deadline. Omitted for a run with no wall budget.
  const view = extendBudgetView(run, Date.now());
  const showExtend = canSteer && !!onExtend && extendEnabled(run);

  return (
    <div className="rounded-xl border border-info/40 bg-info/10 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          {/* PRD #1190: NO role="status" here. A live region that MOUNTS with its first
              message is typically silent to assistive tech (Board.tsx S5; the parkAnnounce
              note above), so the paused arrival is announced by RunView's persistent
              parkAnnounce region instead — putting role="status" here too would duplicate it. */}
          <p className="text-sm font-semibold text-info">
            <span aria-hidden="true">‖ </span>
            {origin === "lead_park" ? "Paused by the run's lead" : origin === "owner" ? "Paused by you" : "Paused"}{pausedAt ? ` at ${pausedAt}` : ""}
          </p>
          <p className="mt-0.5 text-xs text-muted">{checkpointLine(run)}</p>
          {view && (
            <p className="mt-1.5 text-xs text-muted">
              <span className="tabular-nums text-fg">{formatBudgetDuration(view.remainingSec)}</span> of the{" "}
              {budgetRightLabel(view)} budget remains when you resume.
            </p>
          )}
          <p className="mt-1.5 text-xs text-muted">
            Nothing runs and nothing is spent while it waits.
          </p>
          {isReserveHeldPause(run) && (
            <p className="mt-1.5 text-xs text-muted" data-hold-reason="weekly_reserve">
              Held by your weekly usage reserve. It resumes automatically when usage drops below the
              threshold. Resuming now overrides the reserve until the next weekly reset.
            </p>
          )}
          {/* PRD #1809 M6: checkpoint durability and the run's size on its worker. */}
          <RunParkDiskFacts run={run} />
          {/* Worker / re-planning mechanics live behind a disclosure so the panel stays
              four sentences by default (mock note 7). */}
          <details className="mt-1.5 text-xs text-muted">
            <summary className="cursor-pointer select-none text-fg">What happens on resume</summary>
            <p className="mt-1">
              If the same worker is still alive, the session continues where it stopped. If the
              worker was replaced, the branch is recovered from the checkpoint and the remaining
              milestones are re-planned from the approved plan.
            </p>
          </details>
        </div>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          {/* Non-owner (mirrors LimitWaitPanel): no live Resume/Extend/Stop, inert text stating
              who can, never a greyed button that 404s. */}
          {canSteer ? (
            <>
              <Button size="sm" disabled={busy} onClick={() => { if (confirmReserveResume(run)) onResume(); }}>
                ▶ Resume
              </Button>
              {showExtend && onExtend && (
                <ExtendTimePopover run={run} busy={busy} onSubmit={onExtend} triggerVariant="secondary" />
              )}
              <Button variant="danger" size="sm" disabled={busy} onClick={onStop}>
                Stop run
              </Button>
            </>
          ) : (
            <span className="text-xs text-muted">Only the run's owner can resume or stop it.</span>
          )}
        </div>
      </div>
    </div>
  );
}

/**
 * Issue #4617: the per-run "automatically fix CI failures" panel. A checkbox showing the
 * EFFECTIVE value (run override ?? owner default ?? on) plus, once the run carries an
 * explicit override, a "Reset to default" button that sends null. Owner-only
 * (canSteer=false renders nothing) and limited to runs that own a fixable branch
 * (canToggleCiAutofix). The write and its result are LOCAL to the panel: the server may
 * answer that another run governs the branch, or that CI fixes already in flight keep their
 * own setting, and those are states shown inline, as are errors, never the page banner.
 * `onChanged` lets the page refresh the run after a successful write.
 */
export function CiAutofixPanel({
  run,
  busy,
  canSteer = true,
  userDefault,
  onChanged,
}: {
  run: Run;
  busy: boolean;
  canSteer?: boolean;
  userDefault: boolean | null;
  onChanged?: () => void | Promise<unknown>;
}) {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [governingId, setGoverningId] = useState<string | null>(null);
  const [inflightIds, setInflightIds] = useState<string[]>([]);

  if (!canSteer) return null;
  if (!canToggleCiAutofix(run)) return null;
  const effective = effectiveCiAutofix(run, userDefault);
  const overridden = run.ci_autofix_enabled != null;
  const disabled = busy || saving;

  const save = async (enabled: boolean | null) => {
    setError("");
    setGoverningId(null);
    setInflightIds([]);
    setSaving(true);
    try {
      const res = await api.setRunCiAutofix(run.id, enabled);
      setGoverningId(res.ci_autofix_governing_run_id ?? null);
      setInflightIds(res.ci_autofix_inflight_fix_run_ids ?? []);
      await onChanged?.();
    } catch (e) {
      setError(errorMessage(e, "Could not update the CI autofix setting."));
    } finally {
      setSaving(false);
    }
  };

  const shortId = (id: string) => id.slice(0, 8);

  return (
    <div className="flex flex-col gap-2">
      <div className="flex items-center gap-3 px-1">
        <label className="flex items-center gap-2 text-xs">
          <input
            type="checkbox"
            className="h-4 w-4 accent-brand"
            checked={effective}
            disabled={disabled}
            onChange={(e) => save(e.target.checked)}
          />
          <span className="text-muted">Automatically fix CI failures on this branch</span>
        </label>
        {overridden && (
          <button
            type="button"
            className="text-xs font-medium text-muted transition-colors hover:text-fg disabled:opacity-50"
            disabled={disabled}
            onClick={() => save(null)}
          >
            Reset to default
          </button>
        )}
      </div>
      {error && (
        <p role="status" aria-live="polite" className="px-1 text-xs font-medium text-warn">
          {error}
        </p>
      )}
      {governingId && (
        <p role="status" className="px-1 text-xs text-muted">
          Run{" "}
          <Link to={`/runs/${governingId}`} className="underline hover:text-fg">
            {shortId(governingId)}
          </Link>{" "}
          governs automatic CI fixes on this branch; change it there.
        </p>
      )}
      {inflightIds.length > 0 && (
        <p role="status" className="px-1 text-xs text-muted">
          CI fixes in flight on this branch keep their own setting:{" "}
          {inflightIds.map((id, i) => (
            <span key={id}>
              {i > 0 && ", "}
              <Link to={`/runs/${id}`} className="underline hover:text-fg">
                {shortId(id)}
              </Link>
            </span>
          ))}
          ; cancel them or set it on them too.
        </p>
      )}
    </div>
  );
}

/**
 * PRD #841 + #1202: the per-run MR-review-rework panel. Two stacked affordances:
 *
 * 1. The "auto-rework this MR's review comments" toggle (PRD #841). Mirrors the
 *    LimitWaitPanel checkbox block, with two deliberate divergences (D2/D3):
 *    - Visibility is gated by canToggleMrRework(run) — a reworkable-KIND run (issue /
 *      prompt / self_improve, widened by PRD #908) whose MR is null or `opened` — NOT by
 *      a non-terminal status. The watcher acts AFTER the run completes, so the toggle
 *      stays live on a completed run whose MR is still open and disappears only once the
 *      MR merges/closes.
 *    - A non-owner (canSteer=false) sees NOTHING (returns null), not the inert
 *      current-state text LimitWaitPanel shows: this is a post-completion preference with
 *      no "when does it resume" fact a viewer needs, so there is nothing to render inert.
 *    The checkbox reflects the EFFECTIVE value (run override ?? owner default ?? on); a
 *    click sends the explicit boolean. The setting is tri-state (inherit/on/off), so a run
 *    carrying an EXPLICIT override (true/false, not null) also shows a "Reset to default"
 *    button that sends null, returning the run to live inheritance of the owner default.
 *
 * 2. PRD #1202: the OWNER-ONLY past-cap surface, below the toggle. A muted line reports
 *    the automatic loop's guard readings ("Automatic rework: N of M cycles used", with
 *    "· stopped" once N >= M) whenever the server populated them (owner-only fields). And
 *    a "Rework now" affordance — shown when canReworkNow(run) — that discloses an optional
 *    guidance textarea (counted against MAX_GUIDANCE_BYTES) and POSTs api.startRunRework to
 *    start an on-demand rework past the automatic cap. Its busy/note are LOCAL (like
 *    PoolWaitPanel), and every server response — a 409 "already running" / "nothing new",
 *    a 404, a success link — renders INLINE here, never through the page-level error banner:
 *    those are states, not failures.
 *
 * Exported like LimitWaitPanel so the gate + copy are testable without mounting the page.
 */
export function MrReworkPanel({
  run,
  busy,
  canSteer = true,
  userDefault,
  onToggle,
}: {
  run: Run;
  busy: boolean;
  canSteer?: boolean;
  // UserSettings.mr_rework_enabled: the owner's global default (null = never overrode
  // the default-ON state). Only the run's own null-override falls through to it.
  userDefault: boolean | null;
  // null clears the run override back to inherit (the account default); true/false set it.
  onToggle: (enabled: boolean | null) => void;
}) {
  // On-demand rework (PRD #1202) local state — self-contained like PoolWaitPanel, so a
  // 409 ("already running" / "nothing new") lands as an inline note, not the page banner.
  // Declared BEFORE the early returns to satisfy the Rules of Hooks.
  const [reworkOpen, setReworkOpen] = useState(false);
  const [guidance, setGuidance] = useState("");
  const [reworkBusy, setReworkBusy] = useState(false);
  const [reworkNote, setReworkNote] = useState("");
  const [startedRunId, setStartedRunId] = useState<string | null>(null);

  // Hidden for a non-owner and once the MR is merged/closed (or a non-reworkable kind).
  if (!canSteer) return null;
  if (!canToggleMrRework(run)) return null;
  const effective = effectiveMrRework(run, userDefault);
  // An explicit per-run override (true/false) is distinct from inherit (null/undefined);
  // only then is there something to reset back to the account default.
  const overridden = run.mr_rework_enabled != null;

  // Owner-only automatic-loop guard readings (the server nulls these for a non-owner). The
  // denominator is read defensively (`?? 0`) so a populated cycles count with an absent cap
  // still renders rather than "N of undefined".
  const cycles = run.mr_rework_auto_cycles;
  const cap = run.mr_rework_auto_cap ?? 0;
  const stopped = cycles != null && cycles >= cap;

  const showRework = canReworkNow(run);
  const guidanceBytes = new TextEncoder().encode(guidance).length;
  const overCap = guidanceBytes > MAX_GUIDANCE_BYTES;

  const startRework = async () => {
    setStartedRunId(null);
    setReworkNote("");
    setReworkBusy(true);
    try {
      const { run: newRun } = await api.startRunRework(run.id, guidance.trim());
      setStartedRunId(newRun.id);
      setReworkOpen(false);
      setGuidance("");
    } catch (e) {
      // Every failure code here is a STATE (409 already running / nothing new, 404 foreign
      // run, 400 bad guidance, 502 forge read) — surface the server's message inline, never
      // through the page-level error banner.
      setReworkNote(errorMessage(e, "Could not start the rework run."));
    } finally {
      setReworkBusy(false);
    }
  };

  return (
    <div className="flex flex-col gap-2">
      <div className="flex items-center gap-3 px-1">
        <label className="flex items-center gap-2 text-xs">
          <input
            type="checkbox"
            className="h-4 w-4 accent-brand"
            checked={effective}
            disabled={busy}
            onChange={(e) => onToggle(e.target.checked)}
          />
          <span className="text-muted">Auto-rework this MR&apos;s review comments</span>
        </label>
        {overridden && (
          <button
            type="button"
            className="text-xs font-medium text-muted transition-colors hover:text-fg disabled:opacity-50"
            disabled={busy}
            onClick={() => onToggle(null)}
          >
            Reset to default
          </button>
        )}
      </div>

      {/* PRD #1202: the automatic-loop guard reading (owner-only fields). Rendered only
          when the server populated the cycles count; "· stopped" once the cap is reached. */}
      {cycles != null && (
        <p className="px-1 text-xs text-muted">
          Automatic rework: {cycles} of {cap} cycles used{stopped ? " · stopped" : ""}
        </p>
      )}

      {/* PRD #1202: the on-demand "Rework now" affordance — start a rework past the
          automatic cap. Owner-only (this whole panel is), and only for a completed run
          whose MR is still open (canReworkNow). */}
      {showRework && (
        <div className="px-1">
          {!reworkOpen ? (
            <button
              type="button"
              className="text-xs font-medium text-brand transition-colors hover:text-brand-hover disabled:opacity-50"
              onClick={() => {
                setReworkNote("");
                setReworkOpen(true);
              }}
            >
              Rework now
            </button>
          ) : (
            <div className="flex flex-col gap-1.5">
              <label className="flex flex-col gap-1 text-xs text-muted" htmlFor="mr-rework-guidance">
                <span>Guidance (optional)</span>
                <textarea
                  id="mr-rework-guidance"
                  className="min-h-[4.5rem] w-full rounded-lg border border-edge bg-raised px-2 py-1.5 text-xs text-fg focus:border-brand focus:outline-none"
                  value={guidance}
                  disabled={reworkBusy}
                  onChange={(e) => setGuidance(e.target.value)}
                  placeholder="Optional steering for this rework (e.g. focus on the review comments about error handling)."
                />
              </label>
              <p className={cx("text-[11px]", overCap ? "font-medium text-danger" : "text-muted")}>
                {guidanceBytes.toLocaleString()} / {MAX_GUIDANCE_BYTES.toLocaleString()} bytes
                {overCap ? " · too long" : ""}
              </p>
              <div className="flex items-center gap-2">
                <Button
                  variant="primary"
                  size="sm"
                  disabled={reworkBusy || overCap}
                  onClick={startRework}
                >
                  Start rework
                </Button>
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={reworkBusy}
                  onClick={() => {
                    setReworkOpen(false);
                    setGuidance("");
                    setReworkNote("");
                  }}
                >
                  Cancel
                </Button>
              </div>
            </div>
          )}
          {/* Inline result/error note — success links to the new run; a failure shows the
              server's message. Never the page-level banner (these are states). */}
          {startedRunId ? (
            <p role="status" className="mt-1.5 text-xs font-medium text-ok">
              Rework run started.{" "}
              <Link to={`/runs/${startedRunId}`} className="underline hover:text-fg">
                Open the rework run
              </Link>
            </p>
          ) : reworkNote ? (
            <p role="status" aria-live="polite" className="mt-1.5 text-xs font-medium text-warn">
              {reworkNote}
            </p>
          ) : null}
        </div>
      )}
    </div>
  );
}

/**
 * Issue #754: the pool-empty hold panel + its Resume-now control — the analogue of
 * LimitWaitPanel for `pool_wait`.
 *
 * An `auto`-lane run parks at `pool_wait` when the owner's Anthropic token pool is
 * genuinely EMPTY. It is NOT a usage-limit park, so — unlike LimitWaitPanel — it
 * shows NO reset countdown: there is no reset. It resumes automatically the instant
 * a token is opted into the pool; "Resume now" (POST /runs/{id}/resume-now) skips
 * that wait and moves the run to `queued`, after which the WS/refetch re-renders and
 * this panel unmounts.
 *
 * Self-contained busy + inline message rather than RunView's shared act()/busy,
 * because the 409 ("run is not waiting for a pooled token") case wants a gentle
 * inline note on the panel, distinct from the page-level actionErr banner: a token
 * pooled — or the run resumed elsewhere — between render and click is not a failure.
 *
 * Kept as a named component so its pool-specific behavior stays isolated from RunView.
 */
function PoolWaitPanel({
  run,
  canSteer = true,
  onResumed,
}: {
  run: Run;
  // False for a NON-OWNER viewer (mirrors LimitWaitPanel): resume is owner-scoped
  // (the server 404s a non-owner), so a non-owner admin who can open this run view
  // sees inert text rather than a button that 404s.
  canSteer?: boolean;
  // Re-read the run after a resume so the view reflects `queued` even if no WS frame
  // lands first (mirrors the expedite/wait-on-limit refetch pattern).
  onResumed: () => void | Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState("");
  const { id: viewedRunId } = useParams<{ id: string }>();
  const ownership = useRef({ viewedRunId, runId: run.id });
  ownership.current = { viewedRunId, runId: run.id };
  const resumeAction = useRef<object | null>(null);
  useEffect(() => {
    setBusy(false);
    setNote("");
    return () => { resumeAction.current = null; };
  }, [viewedRunId]);

  // Only for a run actually parked on the pool. Every other status (including
  // terminal) renders nothing — there is no future-pool opt-in to offer.
  if (run.status !== "pool_wait") return null;

  const resume = async () => {
    if (run.id !== viewedRunId) return;
    const action = {};
    resumeAction.current = action;
    const requestRunId = run.id;
    const isCurrent = () => resumeAction.current === action &&
      ownership.current.viewedRunId === requestRunId && ownership.current.runId === requestRunId;
    setNote("");
    setBusy(true);
    try {
      await api.resumeRunNow(requestRunId);
      if (isCurrent()) await onResumed();
    } catch (e) {
      if (!isCurrent()) return;
      // 409: the run is no longer at pool_wait — already resumed to `queued`, or a
      // token was pooled between render and click. Say so gently and re-sync rather
      // than surfacing it as a failure.
      if (e instanceof ApiError && e.status === 409) {
        setNote("This run is no longer waiting.");
        await onResumed();
      } else {
        setNote(errorMessage(e, "Could not resume the run."));
      }
    } finally {
      if (isCurrent()) {
        resumeAction.current = null;
        setBusy(false);
      }
    }
  };

  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          {/* role="status" announces the hold when this panel mounts, mirroring
              LimitWaitPanel's heading. RunView's page-level parkAnnounce region also
              narrates pool_wait for a screen reader that arrives mid-stream. */}
          <p role="status" className="text-sm font-semibold text-warn">
            <span aria-hidden="true">⏸ </span>
            Waiting for a pooled token
          </p>
          <p className="mt-0.5 text-xs text-muted">
            This run is set to auto-select an Anthropic token, but the token pool is
            empty, so it is waiting. Add a token to the pool and it resumes
            automatically.
          </p>
          {/* No countdown, deliberately: a pool_wait hold has no reset window to
              count down to — resumption is event-driven (a token is pooled), not
              time-driven. */}
          <p className="mt-1.5 text-xs text-muted">
            The run continues when a token is available, using any saved work it can recover.
          </p>
          {/* Always mounted (sr-only when empty) so the 409 note is announced when it
              arrives — a region created in the same tick as its first content is
              typically silent to assistive tech (see RunView's parkAnnounce note). */}
          <p
            role="status"
            aria-live="polite"
            className={cx("text-xs font-medium text-warn", note ? "mt-1.5" : "sr-only")}
          >
            {note}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          {/* Non-owner: no live control — inert text, never a greyed button that 404s
              (mirrors LimitWaitPanel's non-owner Stop branch). */}
          {canSteer ? (
            <Button variant="secondary" size="sm" disabled={busy || run.id !== viewedRunId} onClick={resume}>
              Resume now
            </Button>
          ) : (
            <span className="text-xs text-muted">Only the run's owner can resume it.</span>
          )}
        </div>
      </div>
    </div>
  );
}

/**
 * PRD #1590 D6: the copy for a run held because its Codex subscription account cannot be
 * used (`recovery_wait_cause === "codex_account_unavailable"`), keyed on the server-derived
 * `codex_account_action`. The hold has NO timer — it lasts until the account recovers, the
 * owner logs in again, or the owner cancels — so none of these carries a retry time.
 * `label` is the run's own snapshotted alias label, already passed through sanitizeLabel;
 * it is rendered as a text child (React-escaped), never as markup. An unknown or null
 * action gets an honest generic line rather than a guess at a known one.
 *
 * `announce` is the sentence RunView's always-mounted sr-only region speaks. Every action
 * has its OWN sentence (label-free, so it never depends on the alias): the region only
 * narrates a content change, so two actions sharing one sentence would make a transition
 * such as verifying_login → resuming silent. `holding` is false only for resuming: the
 * account is usable again, so the "this hold does not expire" line no longer applies.
 */
function codexHoldCopy(
  action: string | null,
  label: string,
): { heading: ReactNode; body: string; announce: string; relogin: boolean; holding: boolean } {
  switch (action) {
    case "reconciling":
      return {
        heading: "Waiting: Codex account is reconciling",
        body: "The Codex account this run uses is repairing its login on its own. The run resumes automatically once it does, so no action is needed.",
        announce: "This run is waiting while its Codex account repairs its login. No action is needed.",
        relogin: false,
        holding: true,
      };
    case "relogin_required":
      return {
        heading: label ? (
          <>
            Waiting: re-log in Codex credential{" "}
            <span className="[overflow-wrap:anywhere]">“{label}”</span> to continue
          </>
        ) : (
          "Waiting: re-log in the run's Codex credential to continue"
        ),
        body: "The Codex login this run uses can no longer be refreshed. Log in again on the same credential with the same ChatGPT account and the run resumes on its own. Logging in with a different account fails the run instead.",
        announce: "This run is waiting for you to log in to its Codex credential again.",
        relogin: true,
        holding: true,
      };
    case "verifying_login":
      return {
        heading: "Waiting: verifying the new Codex login",
        body: "uzi is checking that the new login belongs to the same ChatGPT account. The run resumes as soon as it is verified.",
        announce: "This run is waiting while uzi verifies the new Codex login.",
        relogin: false,
        holding: true,
      };
    case "resuming":
      return {
        heading: "Resuming: Codex account available again",
        body: "The Codex account is usable again. The run goes back in the queue on the next sweep and picks up where it left off.",
        announce: "The Codex account is usable again. This run is resuming.",
        relogin: false,
        holding: false,
      };
    default:
      return {
        heading: "Waiting: Codex account unavailable",
        body: "The Codex account this run uses cannot be used right now. The run holds here until the account is usable again.",
        announce: "This run is waiting on its Codex account and will resume once the account is usable.",
        relogin: false,
        holding: true,
      };
  }
}

// Issue #4177: closed copy map for the adoption-failure detail classification.
const ADOPTION_DETAIL_COPY = {
  secret_remediation_active:
    "Resume is unavailable: the retained source is held under an active secret-scan remediation, so Resume cannot succeed unchanged. To recover the work, either export an available recovery archive (uzi run export <run-id> --output <path>), which may omit later work kept on the worker, or ask an operator to recover the retained work from worker storage. Before Cancel, check that the exported archive or the operator recovery contains the work you need. Cancel ends the run. After Cancel, remove every flagged value from the recovered work locally, including from every unpublished commit that would be pushed (not just the working tree), and verify the resulting history no longer contains any of them before publishing. Then continue from the clean result: push the cleaned branch, or start a new run. A new run for the same issue is refused while the held run is open.",
  remediation_proof_unknown:
    "The secret-scan remediation proof could not be verified, so a retry may help.",
} as const;

/**
 * Issue #1197: the transient-recovery park panel — the analogue of PoolWaitPanel for
 * `recovery_wait`, and deliberately COPY ONLY.
 *
 * A run parks at `recovery_wait` when a resumed model turn came back positively empty
 * (zero turns, no model activity) and the bounded in-process retries were exhausted. It
 * is NOT a usage-limit park and NOT a pooled-token hold, so — like PoolWaitPanel — it
 * shows NO reset countdown. Unlike PoolWaitPanel it also has NO "Resume now" control:
 * the retry cadence is a server-owned capped backoff with no resume-now verb, so the
 * only honest thing this panel does is explain the hold. It auto-resumes until the run
 * recovers or the owner cancels it (cancel is the separate Stop control, not offered
 * here — same rule as LimitWaitPanel's parked state).
 *
 * Forge parks distinguish an explicit NULL owner hold, a timed automatic retry (even
 * overdue), and missing timing from an older API. Counts are historical; cooldown advice
 * neither verifies recovery nor grants execution authority.
 *
 * PRD #1590 D6: when the cause is `codex_account_unavailable` the panel swaps in the
 * per-action Codex copy from codexHoldCopy instead, with no retry time or park count.
 *
 * Issue #1766: when the cause is `vault_locked` (a Codex credential refresh or release found
 * the run owner's vault locked) the panel renders VaultLockedParkBody: waiting for a vault
 * unlock. Explicit unlock queues existing parks promptly (#1792); `recovery_retry_not_before`
 * is the scheduled fallback, and a worker still picks up the queued run.
 *
 * PRD #1809 M5: when the cause is `data_volume_full` (the worker's data volume is full or nearly
 * full) DiskFullParkBody distinguishes an explicit-null owner hold from a finite scheduled
 * retry and unknown timing. The lifetime counted disk parks (`disk_park_count`) are retained.
 *
 * A null/other cause keeps the generic transient-interruption copy (issue #1197, widened
 * by issue #1088). The vault fallback and finite disk retry time are shown as local HH:MM.
 *
 * Exported like the sibling panels so its copy is reachable without mounting the page.
 */

function WorkerDecisionPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run;
  ownerProof: boolean;
  busy: boolean;
  onResume: () => void;
  onCancel: () => void;
}) {
  const adoptionFailed = run.recovery_wait_cause === "retained_recovery_adoption_failed";
  // Closed set: only known values change anything; null, absent or any other value
  // keeps the generic adoption-failure behaviour and the raw string is never rendered.
  const adoptionDetail = adoptionFailed ? run.recovery_wait_detail : null;
  const secretActive = adoptionDetail === "secret_remediation_active";
  const sourceEndDeclined = adoptionDetail === "source_end_declined";
  const proofUnknown = adoptionDetail === "remediation_proof_unknown";
  const resumeReasonId = useId();
  const idleStall = run.recovery_wait_cause === "codex_idle_stall";
  // Owner-only, no timer, never an integrity refusal: the claimed continuation flight was
  // never witnessed, so the server released the claim. Always held, even if a malformed
  // response carries a retry stamp.
  const unwitnessed = run.recovery_wait_cause === "retained_continuation_unwitnessed";
  const retained = adoptionFailed || unwitnessed || run.recovery_wait_cause === "retained_recovery_exhausted" || idleStall;
  const decisionName = idleStall ? "Codex idle stall" : "Retained recovery";
  const decisionHeld = adoptionFailed || unwitnessed || run.recovery_retry_not_before === null;
  const decisionRetrying = !adoptionFailed && !unwitnessed && typeof run.recovery_retry_not_before === "string" && Number.isFinite(Date.parse(run.recovery_retry_not_before));
  const retryMs = typeof run.recovery_retry_not_before === "string" ? Date.parse(run.recovery_retry_not_before) : NaN;
  const memoryHeld = run.recovery_wait_cause === "worker_memory_pressure";
  const memory = run.memory_hold;
  const recovery = run.worker_recovery;
  const evidence = recovery?.evidence;
  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4">
      <p className="text-sm font-semibold text-warn">{adoptionFailed ? "Integrity hold needs your decision" : unwitnessed ? "Unwitnessed continuation hold needs your decision" : retained ? decisionHeld ? `${decisionName} needs your decision`
        : decisionRetrying ? `${decisionName} retrying` : `${decisionName} timing unknown`
        : memoryHeld ? "Worker memory pressure — waiting for owner" : "Worker recovery needs your decision"}</p>
      <p className="mt-0.5 text-xs text-muted">
        {retained ? <>
          {adoptionFailed && "Integrity hold: retained adoption failed, a predecessor needs remediation review, or this release does not support the predecessor. The agent did not start. Local work and its custody are preserved. "}
          {unwitnessed && "The continuation was never confirmed to start, so the claim was released. Local work and its custody are kept. "}
          {decisionHeld
            ? secretActive ? "This hold has no scheduled retry. Only the run owner can Cancel."
              : "This hold has no scheduled retry. Only the run owner can Resume or Cancel."
            : decisionRetrying
              ? idleStall ? `Automatic retry is scheduled not before ${new Date(retryMs).toLocaleString()}; it may still be pending when due. Only the run owner can Resume now or Cancel.`
                : retryMs <= Date.now() ? "Automatic retry is due; the run will retry automatically. Only the run owner can Resume now or Cancel."
                : `The run will retry automatically after ${new Date(retryMs).toLocaleString()}. Only the run owner can Resume now or Cancel.`
              : "Retry timing is unavailable. This does not establish an owner hold or an automatic retry date."}
        </> : <>{memoryHeld
          ? "Memory interventions have stopped. Resume starts a fresh memory episode. Cancel ends this run."
          : "Automatic worker recovery has stopped. Only the run owner can resume or cancel this run. Resume requests one explicit attempt, even when the automatic recovery limit is zero. Resume requeues the run, but a run at its own custody hold limit is not claimed and takes no new hold until enough of its own holds are discarded or settled."}
        {memoryHeld && " Only the run owner can resume or cancel this run."}{" "}
        This hold has no scheduled retry. Credential changes, messages and capture expiry do not release it.</>}
      </p>
      {adoptionFailed && !secretActive && !sourceEndDeclined && <p className="mt-1.5 text-xs text-warn">
        Resume starts another recovery episode. If the underlying block persists, the run can hold again. Each new claim adds a custody hold. Resolve the cause before resuming.
        {proofUnknown && ` ${ADOPTION_DETAIL_COPY.remediation_proof_unknown}`}
      </p>}
      {sourceEndDeclined && <p className="mt-1.5 text-xs text-warn">{sourceEndDeclinedCopy}</p>}
      {secretActive && <p id={resumeReasonId} className="mt-1.5 text-xs text-warn">
        {ADOPTION_DETAIL_COPY.secret_remediation_active}
      </p>}
      {/* Issue #4918: diagnostics for the two remediation details only; a null detail,
          source_end_declined and every other cause keep their DOM unchanged. */}
      {(secretActive || proofUnknown) && <RemediationEvidence reason={run.recovery_wait_reason} finding={run.recovery_wait_finding} />}
      {idleStall && <p className="mt-1.5 text-xs text-muted">Resume starts a fresh wall and resets the idle-stall count. Cancel ends this run. Resume requests an attempt; success is not assured.</p>}
      {!retained && <p className="mt-1.5 text-xs text-muted">
        {memoryHeld
          ? `Memory interventions: used ${memory?.used ?? "unknown"}. Maximum: ${memory?.max ?? "unknown"}. Remaining: ${memory?.remaining ?? "unknown"}.`
          : recovery
            ? `Automatic recovery limit: ${recovery.automatic_requeue_limit}. Used: ${recovery.episode_used}. Remaining: ${recovery.episode_remaining}.`
            : "Automatic recovery limit, used and remaining: unknown."}
      </p>}
      {!retained && (memoryHeld
        ? memory && <p className="mt-1.5 text-xs text-muted">Memory episode: {memory.episode}.</p>
        : <>{recovery && <p className="mt-1.5 text-xs text-muted">Recovery episode: {recovery.episode}.</p>}
          <p className="mt-1.5 text-xs text-muted">Lifetime automatic requeues: {run.requeue_count}.</p></>)}
      {(memoryHeld || retained) && <p className="mt-1.5 text-xs text-muted">
        Retained source may remain on the assigned worker. Historical checkpoint or capture reports do not verify current availability or the latest local edits.
        An available archive can restore captured work only when its prerequisite commits are also present. Verify the bundle in the destination clone; uncaptured work is not guaranteed.
      </p>}
      {evidence ? (
        <>
          {evidence.checkpoint_tip && <p className="mt-1.5 text-xs text-muted">
            The server recorded checkpoint {evidence.checkpoint_tip} before this hold. Current availability and the latest local edits are not verified.
          </p>}
          {evidence.available_capture && <p className="mt-1.5 text-xs text-muted">
            A recovery capture was recorded as available at {evidence.recorded_at}. It may later expire or be discarded; it may not contain the latest local edits.
          </p>}
          {evidence.publication_uncertain && <p className="mt-1.5 text-xs text-muted">Publication is pending or uncertain.</p>}
          {evidence.capture_uncertain && <p className="mt-1.5 text-xs text-muted">Capture is pending or uncertain.</p>}
          {evidence.custody_uncertain && <p className="mt-1.5 text-xs text-muted">Retained source custody is uncertain.</p>}
          {(evidence.unknown || (!evidence.checkpoint_tip && !evidence.available_capture &&
            !evidence.publication_uncertain && !evidence.capture_uncertain && !evidence.custody_uncertain)) &&
            <p className="mt-1.5 text-xs text-muted">Server recovery evidence is incomplete.</p>}
        </>
      ) : <p className="mt-1.5 text-xs text-muted">Server recovery evidence is unavailable.</p>}
      {ownerProof ? (
        <div className="mt-3 flex gap-2">
          <Button size="sm" disabled={busy || secretActive} aria-describedby={secretActive ? resumeReasonId : undefined} onClick={onResume}>Resume</Button>
          <Button variant="ghost" size="sm" disabled={busy} onClick={onCancel}>Cancel</Button>
        </div>
      ) : <p className="mt-1.5 text-xs text-muted">Only the run owner can resume or cancel this hold.</p>}
      {ownerProof && freshResumeEligible(run) && <FreshResumeSection run={run} busy={busy} />}
    </div>
  );
}

function IterationHoldPanel({ run, ownerProof, busy, onResume, onCancel, onExtend }: {
  run: Run; ownerProof: boolean; busy: boolean;
  onResume: () => void; onCancel: () => void; onExtend: (seconds: number) => Promise<boolean>;
}) {
  if (run.status !== "paused" || run.hold_reason !== "iteration_budget_exhausted") return null;
  const budget = extendBudgetView(run, Date.now());
  const spent = budget !== null && budget.remainingSec <= 0;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Iteration limit reached</h2>
    <p className="mt-1 text-xs text-muted">The run is paused. No automatic retry is scheduled. Resume requests a fresh finite iteration allowance.</p>
    {budget !== null ? <p className="mt-1 text-xs text-muted">
      {spent ? "The remaining wall budget is spent. Extend time, then explicitly Resume."
        : `${formatBudgetDuration(budget.remainingSec)} of wall budget remains. Resume to continue working.`}
    </p> : <p className="mt-1 text-xs text-muted">Remaining wall budget is unavailable. The server checks whether Resume is allowed.</p>}
    <p className="mt-1 text-xs text-muted">{spent ? "Extend adds wall time and leaves the run paused. " : ""}Cancel ends the run.</p>
    {spent && !extendEnabled(run) && <p className="mt-1 text-xs text-muted">Time extensions are unavailable. Resume requires remaining wall budget.</p>}
    {ownerProof ? <div className="mt-3 flex flex-wrap gap-2">
      <Button size="sm" disabled={busy || spent} onClick={onResume}>Resume</Button>
      {spent && extendEnabled(run) && <ExtendTimePopover run={run} busy={busy} onSubmit={onExtend} />}
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">{spent ? "Only the confirmed run owner can Resume, Extend or Cancel." : "Only the confirmed run owner can Resume or Cancel."}</p>}
  </Card>;
}

function ProviderHoldPanel({ run, ownerProof, busy, onResume, onStop, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean;
  onResume: () => void; onStop: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "provider_unavailable") return null;
  const completed = new Set(run.milestones_completed ?? []);
  const done = (run.milestones ?? []).filter((m) => completed.has(m.id)).length;
  const unavailable = run.kind !== "issue" || !run.milestones?.length
    ? "Stop requires a milestone issue run."
    : done === 0 ? "Stop requires at least one completed milestone."
    : !run.can_stop_at_provider_hold ? "The server does not permit Stop for this hold."
    : null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Provider unavailable — waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">Automatic retries have stopped. No retry is scheduled. Resume starts a fresh attempt.</p>
    <p className="mt-1 text-xs text-muted">Retained work may remain on the assigned worker. An available archive can restore captured work only when its prerequisite commits are also present. Verify the bundle in the destination clone; uncaptured work is not guaranteed.</p>
    <p className="mt-1 text-xs text-muted">The worker claim and affinity are retained.{run.kind === "issue" ? " The issue remains locked to this run." : ""}</p>
    <p className="mt-1 text-xs text-muted">Provider parks: {run.provider_park_count}. Streak started: {run.provider_park_streak_started_at ?? "unknown"}.</p>
    <p className="mt-1 text-xs text-muted">Stop saves a scope ceiling at completed work, then resumes to finalize. Finalization may need the provider and park again.</p>
    {unavailable && <p className="mt-1 text-xs text-muted">{unavailable}</p>}
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" disabled={busy || unavailable !== null} onClick={onStop}>Stop completed work</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the confirmed run owner can Resume, Stop or Cancel.</p>}
  </Card>;
}

function RepoAgentSourceHoldPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean; onResume: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "repo_agent_source_unavailable") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Repo agents unreadable: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">The worker could not read the repository's agent definitions at the required revision. The agent was not started.</p>
    <p className="mt-1 text-xs text-muted">Check repository access and its default branch, then Resume when the revision is available, or Cancel. This run does not resume automatically.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can Resume or Cancel this hold.</p>}
  </Card>;
}

// Issue #3194: a --require-base run adopted its own retained work but no checkpoint attests that
// this content was produced on the planned base, so the worker did not start the agent. The work
// stays in custody. Nothing automatic leaves the hold and the server refuses Resume and extend,
// so the panel offers no such action: the owner recovers via the CLI or starts a successor.
function BaseAttestationHoldPanel({ run, ownerProof = false, busy = false, onCancel = () => {} }: {
  run: Run; ownerProof?: boolean; busy?: boolean; onCancel?: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "base_attestation_missing") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Base unverified: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">This run requires its planned base commit, but no checkpoint attests that the retained work was produced on it. The agent was not started. The work and its custody are kept.</p>
    <p className="mt-1 text-xs text-muted">Nothing resumes this run automatically, and Resume and Extend are not available for this hold.</p>
    <p className="mt-1 text-xs text-muted">Inspect custody with <code>uzi run recovery {run.id}</code>. Only if a verified available recovery archive exists, export it with <code>uzi run export {sanitizeLabel(run.id)} --output &lt;path&gt;</code>. Local-only work stays protected on its worker; a successor does not guarantee recovery of uncaptured edits. Discarding held custody stays a separate explicit action.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can cancel this hold.</p>}
  </Card>;
}

// Issue #3250: the run's chosen model or effort cannot run on its harness, so the agent never
// started. Resume re-checks at the next claim and parks again unless the choice has become
// available on that harness (e.g. a narrowing release was rolled back); otherwise the owner
// cancels and starts a new run with a different choice. No Stop (not a milestone issue run's
// completed scope) and no "session continues" claim.
function RunOverrideHoldPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean; onResume: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "run_override_unavailable") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Model choice unavailable: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">The model or effort chosen for this run cannot run on this harness. The agent was not started.</p>
    <p className="mt-1 text-xs text-muted">Resume retries only if the choice has become available on that harness. Otherwise, Cancel and start a new run with a different choice. This run does not resume automatically.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can Resume or Cancel this hold.</p>}
  </Card>;
}

// PRD #4540 M2: the organization-funded provider key this run is bound to is no longer granted to its
// owner, so the claim parked the run and the agent was not started. It never auto-promotes; once an admin
// restores access the owner's Resume re-queues it and the next claim decides again.
function ProviderNotGrantedHoldPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean; onResume: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "provider_not_granted") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Provider access revoked: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">Access to the organization-funded provider key this run uses was revoked. The agent was not started for this attempt.</p>
    <p className="mt-1 text-xs text-muted">Ask an admin for access, then Resume; the next claim checks access again and pauses the run again while it is still missing. Otherwise, Cancel the run. This run does not resume automatically.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can Resume or Cancel this hold.</p>}
  </Card>;
}

// PRD #4416 M2: a receipted secret variable version the run was given is missing or cannot be
// opened, so the run's output cannot be masked and the agent was not started. Resume re-attempts the
// claim and parks again while the version is still missing; otherwise the owner cancels.
function RunEnvHistoryHoldPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean; onResume: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "run_env_history_unavailable") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Variable history unavailable: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">The run is paused because a secret variable version it was given can no longer be read, so its output cannot be masked. The agent was not started for this attempt.</p>
    <p className="mt-1 text-xs text-muted">Resume retries once the variable history is restored; it pauses again while the version is still missing. Otherwise, Cancel the run. This run does not resume automatically.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can Resume or Cancel this hold.</p>}
  </Card>;
}

// Issue #3252: the runtime did not switch between the planning and implementation model or effort,
// so the worker parked the run rather than implement on the wrong model. Resume retries on a new
// claim; Cancel ends the run. This run does not resume automatically.
function PhaseSwitchHoldPanel({ run, ownerProof, busy, onResume, onCancel }: {
  run: Run; ownerProof: boolean; busy: boolean; onResume: () => void; onCancel: () => void;
}) {
  if (run.status !== "paused" || run.hold_reason !== "phase_switch_unavailable") return null;
  return <Card className="p-4">
    <h2 className="text-sm font-semibold text-warn">Planning switch unavailable: waiting for owner</h2>
    <p className="mt-1 text-xs text-muted">The runtime did not switch between the planning and implementation model or effort, so the run was parked.</p>
    <p className="mt-1 text-xs text-muted">Resume retries on a new claim. Otherwise, Cancel to end the run. This run does not resume automatically.</p>
    {ownerProof ? <div className="mt-3 flex gap-2">
      <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
      <Button size="sm" variant="danger" disabled={busy} onClick={onCancel}>Cancel</Button>
    </div> : <p className="mt-2 text-xs text-muted">Only the run owner can Resume or Cancel this hold.</p>}
  </Card>;
}

// The screen-reader sentence for a `publication:<mode>:<reason>` park key (parkAnnounce).
function publicationAnnounce(parkKey: string): string {
  const [, mode, ...rest] = parkKey.split(":");
  const reason = rest.join(":");
  const why = reason ? ` ${publicationHoldCopy(reason)}` : "";
  return mode === "held"
    ? `Publishing is held and needs your decision.${why} Only the run owner can Resume or Cancel. There is no scheduled retry. Resume starts a new publication-only attempt with no model work; it does not promise execution.`
    : mode === "timed"
      ? `Publishing is paused because the forge was unreachable.${why} It retries automatically after the scheduled time, including when already due; no model work runs.`
      : `Publishing is paused because the forge was unreachable.${why} Retry timing is unavailable. An owner hold or automatic retry date cannot be inferred.`;
}

/**
 * Issue #1324: the body of a publication-phase forge park. The run finished its work and
 * is publishing it; the forge was unreachable. Resume starts a new publication-only attempt
 * (no model work, no other budget). The forge park count is deliberately not shown: it is
 * the pre-clone forge budget, not a publication limit. Nothing here promises execution.
 */
function PublicationParkBody({ run, mode, retryAt, ownerProof, busy, onResume, onCancel }: {
  run: Run; mode: ReturnType<typeof forgeWaitMode>; retryAt: string | null;
  ownerProof: boolean; busy: boolean; onResume?: () => void; onCancel?: () => void;
}) {
  const now = useNow(mode === "timed" ? 1000 : null);
  const intent = run.publication_intent;
  const reason = run.publication_hold_reason;
  const startedMs = run.publication_wait_started_at ? Date.parse(run.publication_wait_started_at) : NaN;
  const limit = run.publication_wait_limit_seconds;
  const limitText = typeof limit === "number" && limit > 0 ? formatElapsed(limit * 1000) : null;
  const target = intent
    ? intent.mr_iid != null
      ? `${forgeNounSentence(run.forge_type)} ${mrRefSymbol(run.forge_type)}${intent.mr_iid}`
      : `Branch ${sanitizeLabel(intent.branch)}`
    : null;
  const held = mode === "held";
  return (
    <>
      <p className="mt-0.5 text-xs text-muted">
        {held
          ? "Publishing is on hold. This owner hold has no scheduled retry. Only the run owner can Resume or Cancel."
          : mode === "timed"
            ? "The forge was unreachable while publishing the finished work. Publication retries automatically after the scheduled time, including when already due; a due retry may still be waiting for admission."
            : "The forge was unreachable while publishing. Retry timing is unavailable; this does not establish an owner hold or an automatic retry date."}
      </p>
      {reason && <p className="mt-1.5 text-xs text-muted">{publicationHoldCopy(reason)}</p>}
      {mode === "timed" && retryAt && <p className="mt-1.5 text-xs text-muted">Retry at {retryAt}.</p>}
      {!held && (
        <p className="mt-1.5 text-xs text-muted">
          {Number.isFinite(startedMs)
            ? `Waiting ${formatElapsed(now - startedMs)} of ${limitText ? `a ${limitText} limit` : "no limit"}.`
            : limitText ? `Wait limit: ${limitText}. Wait start unavailable.` : "No wait limit. Wait start unavailable."}
        </p>
      )}
      {held && limitText && <p className="mt-1.5 text-xs text-muted">Wait limit: {limitText}.</p>}
      {target && <p className="mt-1.5 text-xs text-muted">Publishing to: {target}.</p>}
      {/* True only for a timed wait, a retry-exhausted hold and a forge-auth-rejected hold. The source-unavailable,
          custodian-unavailable and model-required holds contradict it, and an unknown or
          absent reason cannot establish it. */}
      {(mode === "timed" || reason === "publication_retry_exhausted" || reason === "publication_forge_auth_rejected") && (
        <p className="mt-1.5 text-xs text-muted">
          The work is kept on its worker. Publication resumes without running the model again.
        </p>
      )}
      {held && <>
        <p className="mt-1.5 text-xs text-muted">Resume starts a new publication-only attempt with no model work and no other budget; it does not promise execution. Admission limits may still block it. Cancel ends the run.</p>
        {run.health_reason && <p className="mt-1.5 text-xs text-muted">Admission: {displayHealthReason(run)}</p>}
        {ownerProof ? <div className="mt-3 flex flex-wrap gap-2">
          <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
          <Button size="sm" variant="ghost" disabled={busy} onClick={onCancel}>Cancel</Button>
        </div> : <p className="mt-1.5 text-xs text-muted">Only the confirmed run owner can Resume or Cancel.</p>}
      </>}
    </>
  );
}

// Issue #3767: a Claude run's Anthropic API key hit its spend limit. Owner-held, no timer, and
// nothing resumes it automatically. Resume re-queues and the next claim re-selects the
// credential through the run's own selection, which may pick the capped token again. Text
// only: nothing here renders provider-supplied content.
function SpendLimitPanel({ run, ownerProof, busy, onResume, onCancel, onSwitched }: {
  run: Run;
  ownerProof: boolean;
  busy: boolean;
  onResume: () => void;
  onCancel: () => void;
  onSwitched?: () => void;
}) {
  const canSwitch = !isCredentialSwitchRefusedLane(run) && run.harness !== "codex";
  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4" data-testid="spend-limit-panel">
      <p className="text-sm font-semibold text-warn">Anthropic API spend limit reached</p>
      <p className="mt-1 text-sm text-fg">
        Resume uses this run&apos;s current credential selection. If it still selects the capped token, raise the limit first.
        {canSwitch && <> To choose another token now, use Switch token or <code>uzi run set-token</code>.</>}
      </p>
      <p className="mt-1.5 text-xs text-muted">This hold has no scheduled retry.</p>
      {ownerProof ? (
        <div className="mt-3 flex flex-wrap items-start gap-2">
          <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
          {canSwitch && (
            <SwitchTokenAction run={run} canSteer={ownerProof} onSwitched={onSwitched} triggerLabel="Run with another token" />
          )}
          {canSwitch && (
            <Link
              to="/settings"
              className="inline-flex h-7 items-center rounded-lg px-2.5 text-xs font-medium text-muted hover:bg-raised hover:text-fg"
            >
              Manage tokens in Settings
            </Link>
          )}
          <Button variant="ghost" size="sm" disabled={busy} onClick={onCancel}>Cancel</Button>
        </div>
      ) : <p className="mt-1.5 text-xs text-muted">Only the run owner can resume or cancel this hold.</p>}
    </div>
  );
}

export function RecoveryWaitPanel({ run, ownerProof = false, busy = false, onResume = () => {}, onCancel = () => {}, onSwitched }: {
  run: Run;
  ownerProof?: boolean;
  busy?: boolean;
  onResume?: () => void;
  onCancel?: () => void;
  onSwitched?: () => void;
}) {
  // Only for a run actually recovering. Every other status (including terminal and the
  // sibling parks) renders nothing — PoolWaitPanel owns pool_wait, LimitWaitPanel owns
  // limit_wait, and this self-hides on both so mounting all three side by side is safe.
  if (run.status !== "recovery_wait") return null;
  if (run.recovery_wait_cause === "anthropic_spend_limit") {
    return <SpendLimitPanel run={run} ownerProof={ownerProof} busy={busy} onResume={onResume} onCancel={onCancel} onSwitched={onSwitched} />;
  }
  if (run.recovery_wait_cause === "worker_requeue_exhausted" || run.recovery_wait_cause === "worker_memory_pressure" || (run.recovery_wait_cause === "retained_recovery_exhausted" || run.recovery_wait_cause === "codex_idle_stall" || run.recovery_wait_cause === "retained_recovery_adoption_failed" || run.recovery_wait_cause === "retained_continuation_unwitnessed")) {
    return <WorkerDecisionPanel run={run} ownerProof={ownerProof} busy={busy} onResume={onResume} onCancel={onCancel} />;
  }

  // PRD #1392 M5: a forge-unreachable park gets forge-specific copy, and (PRD #1590 D6) a
  // codex_account_unavailable hold gets the Codex copy below. Every other cause (including
  // the null/untyped transient-interruption park, issue #1197/#1088) keeps the generic copy.
  const providerPark = run.recovery_wait_cause === "provider_outage";
  const forgePark = run.recovery_wait_cause === "forge_unreachable";
  const forgeMode = forgeWaitMode(run);
  const publicationPark = forgeWaitPhase(run) === "publication";
  // Issue #1766: a vault_locked park waits for the run owner's vault to be unlocked; it
  // explicit unlock queues it promptly, and the timer remains the fallback (#1792).
  const vaultPark = run.recovery_wait_cause === "vault_locked";
  const diskMode = diskWaitMode(run);
  const diskPark = diskMode !== null;
  // PRD #1590 D6: a Codex account hold has its own copy and, unlike the forge park, NO
  // retry time or park count — the hold has no timer, so nothing may count down.
  const codexHold =
    run.recovery_wait_cause === "codex_account_unavailable"
      ? codexHoldCopy(run.codex_account_action, sanitizeLabel(run.codex_secret_label ?? "").trim())
      : null;
  const retryMs = run.recovery_retry_not_before ? Date.parse(run.recovery_retry_not_before) : NaN;
  // Same wall-clock HH:MM idiom as the paused/limit surfaces on this page.
  const retryAt = Number.isFinite(retryMs)
    ? new Date(retryMs).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
    : null;
  // 0 means the cap is disabled — render "unlimited", never a real ceiling of zero.
  const parkLabel = `${run.forge_park_count} of ${run.forge_park_max === 0 ? "unlimited" : run.forge_park_max}`;

  return (
    <div className="rounded-xl border border-warn/40 bg-warn/10 p-4">
      <div className="min-w-0">
        {/* role="status" is the on-screen heading; it is NOT what a screen reader
            relies on here — this panel mounts in the same tick as its content, and a
            region created with its first content is typically silent to assistive tech
            (see RunView's parkAnnounce note). Like pool_wait (and UNLIKE limit_wait,
            which has an ActivityFeed run message to narrate it), recovery_wait has no
            message backup, so RunView's always-mounted page-level parkAnnounce region is
            what reliably announces the hold. */}
        <p role="status" className="text-sm font-semibold text-warn">
          <span aria-hidden="true">⏸ </span>
          {codexHold
            ? codexHold.heading
            : providerPark
              ? "Waiting for the provider"
            : forgePark
              ? forgeWaitLabel(run)
              : vaultPark
                ? "Waiting for vault unlock"
                : diskPark
                  ? diskWaitLabel(run)
                  : "Recovering and resuming automatically"}
        </p>
        {codexHold ? (
          <>
            <p className="mt-0.5 text-xs text-muted">{codexHold.body}</p>
            {codexHold.relogin && (
              <p className="mt-1.5 text-xs">
                <Link to="/settings" className="font-medium text-fg underline hover:text-brand">
                  Log in again in Settings
                </Link>
              </p>
            )}
            {codexHold.holding && (
              <p className="mt-1.5 text-xs text-muted">
                This hold does not expire. Cancel the run if you would rather not wait.
              </p>
            )}
          </>
        ) : providerPark ? (
          <p className="mt-1.5 text-xs text-muted">
            Provider outage: {run.provider_park_count} parks. Streak started: {run.provider_park_streak_started_at ?? "unknown"}.
            {" "}{retryAt ? `Next retry at ${retryAt}.` : "Next retry time unavailable."} Retries automatically. If a provider recovery bound is enabled and reached, the run enters an owner hold.
          </p>
        ) : forgePark && publicationPark ? (
          <PublicationParkBody run={run} mode={forgeMode} retryAt={retryAt} ownerProof={ownerProof} busy={busy} onResume={onResume} onCancel={onCancel} />
        ) : forgePark ? (
          <>
            <p className="mt-0.5 text-xs text-muted">
              {forgeMode === "held"
                ? "The finite automatic forge recovery allowance is exhausted. This owner hold has no scheduled retry. Only the run owner can Resume or Cancel."
                : forgeMode === "timed"
                  ? "The forge was unreachable. Retries automatically after the scheduled time, including when already due; a due retry may still be waiting for admission."
                  : "The forge was unreachable. Retry timing is unavailable; this does not establish an owner hold or an automatic retry date."}
            </p>
            {forgeWaitPhase(run) === "other" && <p className="mt-1.5 text-xs text-muted">Recovery phase: {sanitizeLabel(String(run.recovery_wait_phase))} (not recognised by this page).</p>}
            <p className="mt-1.5 text-xs text-muted">
              {retryAt ? `Retry at ${retryAt}. ` : ""}Forge parks: {parkLabel}. The count and allowance are unchanged by Resume.
            </p>
            {forgeMode === "held" && <>
              <p className="mt-1.5 text-xs text-muted">Resume permits one bounded ordinary attempt; it does not promise execution or reset counts, custody or grants. Origin cooldown, manual cordon, a custody limit of 1, saturated capacity, or this run being at its own custody hold limit (no claim, no hold) may still block admission. Resume requeues the run, but a run at its own custody hold limit is not claimed and takes no new hold until enough of its own holds are discarded or settled.</p>
              {run.health_reason && <p className="mt-1.5 text-xs text-muted">Admission: {displayHealthReason(run)}</p>}
              {ownerProof ? <div className="mt-3 flex flex-wrap gap-2">
                <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
                <Button size="sm" variant="ghost" disabled={busy} onClick={onCancel}>Cancel</Button>
              </div> : <p className="mt-1.5 text-xs text-muted">Only the confirmed run owner can Resume or Cancel.</p>}
            </>}
            <p className="mt-1.5 text-xs text-muted">
              Local-only work and custody remain protected. Export requires a verified available recovery archive; an old checkpoint does not prove that the latest local edits are recoverable elsewhere.
            </p>
          </>
        ) : vaultPark ? (
          <VaultLockedParkBody retryAt={retryAt} />
        ) : diskPark ? (
          <DiskFullParkBody run={run} retryAt={retryAt} ownerProof={ownerProof} busy={busy} onResume={onResume} onCancel={onCancel} />
        ) : (
          <>
            <p className="mt-0.5 text-xs text-muted">
              This run paused to recover from a transient interruption. It resumes on
              its own on a capped backoff — no action is needed. If it never recovers it holds
              here so you can cancel it.
            </p>
            {/* No countdown, deliberately: the retry instant is a server-owned backoff with
                no DTO field to count down to (distinct from limit_wait, which carries a reset
                window, and from pool_wait, which resumes on a pooled-token event). */}
          </>
        )}
        <p className="mt-1.5 text-xs text-muted">
          {forgePark
            ? "A worker heartbeat or an OK health flag does not verify forge reachability. Retry eligibility is not proof of recovery."
            : vaultPark
            ? "The run saved its work before parking; resume uses that recovery data."
            : diskPark
              ? // PRD #1809: a disk park frees space on the worker, so the generic "keeps its
                // branch and its history" line is not the claim to make. A first-claim park may
                // have no branch or checkpoint yet, so only what the run already has is kept,
                // plus the run's work the worker keeps until it resumes.
                "Any branch or pushed checkpoint the run already has is kept, and the worker keeps the run's work until it resumes."
              : "A successful recovery restores saved work. If saving the latest changes failed, recovery on another worker may be incomplete."}
        </p>
        {/* PRD #1809 M6: checkpoint durability and the run's size on its worker. */}
        <RunParkDiskFacts run={run} />
      </div>
    </div>
  );
}

/**
 * Issue #1766: the body of a `vault_locked` recovery park. The park comes from a Codex
 * credential refresh or release that found the run OWNER's vault locked. That owner's explicit
 * unlock queues existing parks promptly; `retryAt` (HH:MM, or null without a stamp) names
 * the timer fallback. A worker still picks up the queued run.
 *
 * The copy is owner-neutral ("the run owner's vault"), like codexHoldCopy's "the run's": an
 * admin may be reading another owner's run, and the Run DTO does not say who owns it. The
 * viewer's own vault state (useAuth().vaultUnlocked, the same signal VaultLockedBanner reads)
 * only decides whether to point at the banner: while the viewer's vault is locked the banner
 * is on screen, so the panel names it for the case where this is the viewer's run; once it is
 * unlocked the banner is gone and the panel only says when the run resumes.
 *
 * A separate component so useAuth runs only while this park is on screen.
 */
function VaultLockedParkBody({ retryAt }: { retryAt: string | null }) {
  const { vaultUnlocked, vaultMode } = useAuth();
  return (
    <>
      <p className="mt-0.5 text-xs text-muted">
        {`The run owner's vault was locked when this Codex run needed its credential. The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. Scheduled retry fallback${retryAt ? ` (${retryAt})` : ""}.`}
      </p>
      {vaultMode !== "unprotected" && !vaultUnlocked && (
        <p className="mt-1.5 text-xs text-muted">
          If this is your run, unlock your vault with the banner at the top of the page.
        </p>
      )}
    </>
  );
}

// The lifetime counted parks remain historical across an owner-authorized attempt.
function DiskFullParkBody({ run, retryAt, ownerProof, busy, onResume, onCancel }: {
  run: Run; retryAt: string | null; ownerProof: boolean; busy: boolean;
  onResume: () => void; onCancel: () => void;
}) {
  const mode = diskWaitMode(run);
  return (
    <>
      <p className="mt-0.5 text-xs text-muted">{diskWaitDescription(mode)}</p>
      <p className="mt-1.5 text-xs text-muted">
        {mode === "timed" && retryAt ? `Retry at ${retryAt}. ` : ""}
        Counted disk parks so far: {run.disk_park_count ?? 0}. Resume does not reset this count.
      </p>
      {mode === "held" && <>
        <p className="mt-1.5 text-xs text-muted">
          Resume permits one bounded ordinary attempt. Admission may refuse execution; there is no automatic retry of this owner action or loop waiting for capacity.
        </p>
        <p className="mt-1.5 text-xs text-muted">
          Unpublished local work may be lost with the worker or if recovery cannot restore it. A pushed checkpoint may not contain the latest local edits.
        </p>
        {run.health_reason && <p className="mt-1.5 text-xs text-muted">Admission: {displayHealthReason(run)}</p>}
        {ownerProof ? <div className="mt-3 flex flex-wrap gap-2">
          <Button size="sm" disabled={busy} onClick={onResume}>Resume</Button>
          <Button size="sm" variant="ghost" disabled={busy} onClick={onCancel}>Cancel</Button>
        </div> : <p className="mt-1.5 text-xs text-muted">Only the confirmed run owner can Resume or Cancel.</p>}
      </>}
    </>
  );
}

// outcomePendingReasonLabel maps the CLOSED blocked-outcome reason set (PRD #1391 M3, D13)
// to owner-facing text, in plain terms rather than the wire slug. The api already filters
// to this set, but an unrecognised value is rendered honestly (as itself) since the api is
// deployed separately from the web.
// PRD #1795 D5: how long a refused plan verdict holds the page busy for its refetch. Long
// enough for a normal GET; short enough that a hung one cannot lock the gate indefinitely.
const GATE_REFETCH_WAIT_MS = 5000;

// settleWithin waits for `p` or `ms`, whichever comes first. A rejection of `p` inside the
// window propagates; the timer is cleared either way.
async function settleWithin(p: Promise<unknown>, ms: number): Promise<void> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    await Promise.race([p, new Promise<void>((res) => (timer = setTimeout(res, ms)))]);
  } finally {
    clearTimeout(timer);
  }
}

// A refused plan verdict held for display (PRD #1795 D5). `settled` once its refetch landed or
// the wait ran out; `anchor` is the run's status and gate revision as displayed then.
type GateMismatchState = { runId: string; settled?: boolean; anchor?: { status: string; revision: number } } & GateMismatch;

function outcomePendingReasonLabel(reason: string): string {
  switch (reason) {
    case "completion_permit_mismatch":
      return "the run's completion could not be confirmed";
    case "gap_unrecoverable":
      return "some of the run's updates can't be recovered";
    case "reserve_exhausted":
      return "the worker ran out of room to hold the outcome";
    default:
      return reason;
  }
}

// These fields describe creation-time assessment, never current authorization.
function IssueInputHistory({ run }: { run: Run }) {
  const blocked = [...new Set(run.auto_approve_blocked_reasons ?? [])];
  const issueReason = run.issue_input_reason;
  if (blocked.length === 0 && !issueReason) return null;
  const blockedCopy = (reason: string) => {
    switch (reason) {
      case "author_not_eligible":
        return "Required repo access was missing for some issue input.";
      case "permission_unknown":
        return "Repo access couldn't be checked for some issue input.";
      default:
        return "Some issue input could not be verified for automatic approval.";
    }
  };
  const issueCopy = issueReason === "author_not_eligible"
    ? "At run creation, the issue author's repo access was below the required threshold."
    : issueReason === "permission_unknown"
      ? "At run creation, the issue author's repo access couldn't be checked."
      : "At run creation, the issue author's repo access could not be verified.";
  return (
    <section aria-label="Issue input at run creation" className="rounded-lg border border-info/40 bg-info/10 p-4 text-sm">
      {blocked.length > 0 && (
        <>
          <p className="font-medium">Scheduled automatic approval was disabled.</p>
          <ul className="mt-2 list-disc pl-5">
            {[...new Set(blocked.map(blockedCopy))].map((copy) => <li key={copy}>{copy}</li>)}
          </ul>
        </>
      )}
      {issueReason && <p className={blocked.length > 0 ? "mt-2" : undefined}>{issueCopy}</p>}
    </section>
  );
}

export function RunView() {
  const demo = useDemoMode();
  const { id = "" } = useParams();
  const currentRunIdRef = useRef(id);
  currentRunIdRef.current = id;
  const { run, messages, connected, error, submit, refreshRun, refreshRunPassive, inputs, canSteer: optimisticCanSteer, confirmedOwner, pauseOriginReady } = useRunStream(id);
  const repoPath = maskRepoPath(stripUnsafeChars(run?.repo_path ?? ""), demo);
  const workerExhausted = run?.status === "recovery_wait" && run.recovery_wait_cause === "worker_requeue_exhausted";
  // All page control surfaces share this gate, including the existing top Stop.
  // Provider, memory, retained recovery and worker exhaustion holds require confirmed ownership; other holds
  // retain their optimistic canSteer semantics.
  const providerHeld = run?.status === "paused" && run.hold_reason === "provider_unavailable";
  const memoryHeld = run?.status === "recovery_wait" && run.recovery_wait_cause === "worker_memory_pressure";
  // Issue #3181: the token-switch holds are owner decisions too (Resume / Cancel).
  const switchHeld = run != null && credentialSwitchHold(run) !== null;
  const retainedRecovery = run?.status === "recovery_wait" && (run.recovery_wait_cause === "retained_recovery_exhausted" || run.recovery_wait_cause === "codex_idle_stall" || run.recovery_wait_cause === "retained_recovery_adoption_failed" || run.recovery_wait_cause === "retained_continuation_unwitnessed");
  const policyHeld = run != null && isPolicyHeld(run);
  const policyPending = run != null && isPolicyPending(run);
  const policyBlocked = policyHeld || policyPending;
  const forgeHeld = run != null && forgeWaitMode(run) === "held";
  const diskHeld = run != null && diskWaitMode(run) === "held";
  const iterationHeld = run?.status === "paused" && run.hold_reason === "iteration_budget_exhausted";
  const spendLimitHeld = run?.status === "recovery_wait" && run.recovery_wait_cause === "anthropic_spend_limit";
  const ownerDecisionHold = policyBlocked || iterationHeld || forgeHeld || diskHeld || retainedRecovery || workerExhausted || memoryHeld || providerHeld || switchHeld || spendLimitHeld;
  const canSteer = optimisticCanSteer && (!ownerDecisionHold || confirmedOwner === true);
  const planCheckSeqs = useRef(new Map<string, number>());
  const planCheckRefresh = useRef<{ runId: string; busy: boolean; queued: boolean } | null>(null);
  useEffect(() => {
    planCheckRefresh.current = null;
    return () => { planCheckRefresh.current = null; };
  }, [id]);
  useEffect(() => {
    if (run?.id !== id) return;
    let latest = 0;
    for (const message of messages) {
      if (message.kind === "cross_check" &&
          (message.payload as { stage?: string } | null)?.stage === "plan") latest = Math.max(latest, message.seq);
    }
    if (latest <= (planCheckSeqs.current.get(id) ?? 0)) return;
    planCheckSeqs.current.set(id, latest);
    let state = planCheckRefresh.current;
    if (!state || state.runId !== id) {
      state = { runId: id, busy: false, queued: false };
      planCheckRefresh.current = state;
    }
    if (state.busy) { state.queued = true; return; }
    state.busy = true;
    const active = state;
    // Requests are bounded by newly observed sequence numbers, with no retries;
    // updates during a request share one follow-up. The read is passive (socket-driven,
    // so it never restores a vault keyslot) and retains refreshRun's request lifecycle
    // and generation fence. Navigation cancels queued follow-ups.
    const refresh = async () => {
      try { await refreshRunPassive(); } catch {
        // Best effort, as in useRunStream.refreshRun; a later new event can refresh.
      } finally {
        active.busy = false;
        if (active.queued && currentRunIdRef.current === id && planCheckRefresh.current === active) {
          active.queued = false;
          active.busy = true;
          void refresh();
        }
      }
    };
    void refresh();
  }, [id, run?.id, messages, refreshRunPassive]);
  const [incidentalSummary, setIncidentalSummary] = useState<{ runId: string; count: number } | null>(null);
  const findingsRunId = run?.id;
  const findingsTerminal = !!run && isTerminalRun(run.status);
  const summaryContext = useRef({ runId: findingsRunId, terminal: findingsTerminal });
  summaryContext.current = { runId: findingsRunId, terminal: findingsTerminal };
  const summaryRequest = useRef(0);
  const refreshIncidentalSummary = useCallback(() => {
    if (!findingsTerminal || !findingsRunId ||
        summaryContext.current.runId !== findingsRunId || !summaryContext.current.terminal) return;
    const request = ++summaryRequest.current;
    // Automatic (status-driven or post-mutation) read: passive, so it never restores
    // a vault keyslot (ADR-3508).
    api.listFindings("to_file", undefined, findingsRunId, true)
      .then(({ findings }) => {
        if (summaryRequest.current === request) {
          setIncidentalSummary({ runId: findingsRunId, count: findings.filter((f) => f.status === "open").length });
        }
      })
      .catch(() => {
        if (summaryRequest.current === request) setIncidentalSummary(null);
      });
  }, [findingsRunId, findingsTerminal]);
  useEffect(() => {
    setIncidentalSummary(null);
    refreshIncidentalSummary();
    const requestRef = summaryRequest;
    return () => { requestRef.current++; };
  }, [refreshIncidentalSummary]);
  const [repoWebUrl, setRepoWebUrl] = useState<string | null>(null);
  const [repo, setRepo] = useState<Repo | null>(null);
  const [workers, setWorkers] = useState<Worker[]>([]);
  const [actionErr, setActionErr] = useState("");
  // Issue #3181: the server's refusal of a Resume on a settling token-switch hold, bound to the
  // run that earned it. The panel shows it only while that run is still settling.
  const [switchRefusal, setSwitchRefusal] = useState<{ runId: string; message: string } | null>(null);
  useEffect(() => { setSwitchRefusal(null); }, [id]);
  // Any move of the hold (to unsettled, a resume, a cancel, or a later fresh settling hold)
  // retires the stored refusal: it answered one Resume on one settling hold, and must not
  // reappear beside a later one. A refetch that leaves the run settling keeps it.
  const switchHoldKey = run ? `${run.status}|${run.hold_reason ?? ""}` : "";
  useEffect(() => { setSwitchRefusal(null); }, [switchHoldKey]);
  const [busy, setBusy] = useState(false);
  const currentAction = useRef<{ runId: string } | null>(null);
  useEffect(() => {
    setBusy(false);
    setActionErr("");
    return () => {
      // Retire every action from this visit, including a return to the same run ID.
      currentAction.current = null;
    };
  }, [id]);
  const startAction = () => {
    const action = { runId: id };
    currentAction.current = action;
    setActionErr("");
    setBusy(true);
    return () => currentRunIdRef.current === action.runId && currentAction.current === action;
  };
  const finishAction = (isCurrent: () => boolean) => {
    if (!isCurrent()) return;
    currentAction.current = null;
    setBusy(false);
  };
  const resumeWorkerHold = async () => {
    if (!canSteer || !(forgeHeld || diskHeld || workerExhausted || memoryHeld || retainedRecovery || spendLimitHeld) || run?.id !== id || (diskHeld && currentAction.current !== null)) return;
    const requestRunId = id;
    const isCurrent = startAction();
    try {
      await api.resumeRun(requestRunId);
      if (isCurrent()) await refreshRun();
    } catch (e) {
      if (isCurrent()) setActionErr(errorMessage(e, "Action failed"));
    } finally {
      finishAction(isCurrent);
    }
  };
  // PRD #841: the owner's global MR-rework default, for the per-run checkbox's effective
  // display when this run inherits (mr_rework_enabled null). Lives on UserSettings, not
  // the session User, so it is fetched here. Best-effort — a failed read leaves null,
  // which effectiveMrRework treats as the default-ON state.
  const [mrReworkDefault, setMrReworkDefault] = useState<boolean | null>(null);
  // Issue #4617: the owner's CI-autofix default. It rides the session user (User
  // .ci_autofix_enabled, not /me/settings); null = never overrode, which reads as ON.
  const ciAutofixDefault = useOptionalAuth()?.user?.ci_autofix_enabled ?? null;

  // Resolve the repo's web URL (for the MR link); the run itself does not carry
  // it. Best-effort — the MR iid is shown as text if the repo is not resolvable.
  // Issue #3391: the same fetch keeps the run's repo for the plan gate's capability hint and
  // Docker-allowlist line. Keyed on the repo id (not the run object) and cancelled on change, so a
  // late list for a previous run's repo can never land on the run now shown.
  const runRepoId = run?.repo_id;
  const repoIdRef = useRef(runRepoId);
  repoIdRef.current = runRepoId;
  useEffect(() => {
    setRepo(null);
    setRepoWebUrl(null);
    // A repo-less run (a job, PRD #1908) has no repo and no MR to link.
    if (!runRepoId) return;
    let cancelled = false;
    api
      .listRepos()
      .then(({ repos }: { repos: Repo[] }) => {
        if (cancelled) return;
        const match = repos.find((r) => r.id === runRepoId) ?? null;
        setRepo(match);
        setRepoWebUrl(match?.web_url ?? null);
      })
      .catch(() => { if (!cancelled) setRepoWebUrl(null); });
    return () => { cancelled = true; };
  }, [runRepoId]);
  // The PATCH response omits the computed allowlist fields, so only the capability list is
  // merged into the held repo. Ignored when the viewer has moved to another repo meanwhile.
  const onRepoRequiredCapabilities = useCallback((repoId: string, caps: string[]) => {
    if (repoIdRef.current !== repoId) return;
    setRepo((prev) => (prev && prev.id === repoId ? { ...prev, required_capabilities: caps } : prev));
  }, []);
  const isAdmin = useOptionalAuth()?.user?.is_admin === true;

  // PRD #84 M4 4d: the workers list backs the plan-gate readiness summary — a required
  // capability is "met" when the run's ASSIGNED worker (run.worker_id) advertises it. Only
  // needed at the approval gate; best-effort (an empty list just renders every required cap
  // as unmet, which is the honest fail-closed reading). The Workers page owns the live poll;
  // this is a one-shot fetch when a run reaches the gate.
  useEffect(() => {
    if (run?.status !== "awaiting_approval") return;
    api
      // Status-driven (often by a socket update): passive, never restores a keyslot.
      .listWorkers(true)
      .then(({ workers }: { workers: Worker[] }) => setWorkers(workers))
      .catch(() => setWorkers([]));
  }, [run?.status]);

  // PRD #841: load the owner's MR-rework default only when the per-run checkbox will
  // actually show (owner viewing an issue run whose MR is still open) — the effective
  // display needs it only in the inherit case. Best-effort; a failed read stays null.
  const showMrRework = !!run && canSteer && canToggleMrRework(run);
  useEffect(() => {
    if (!showMrRework) return;
    api
      // Status-driven: passive, never restores a keyslot (ADR-3508).
      .getMySettings(true)
      .then(({ settings }) => setMrReworkDefault(settings.mr_rework_enabled ?? null))
      .catch(() => setMrReworkDefault(null));
  }, [showMrRework]);

  // Returns true when the action settled, false when it threw (the error is surfaced on the
  // page banner). Callers that must react to failure — the Extend chooser keeps itself open on a
  // false so the owner's pick is not lost — read this; the rest ignore it.
  const act = async (fn: (isCurrent: () => boolean) => Promise<unknown>): Promise<boolean> => {
    const isCurrent = startAction();
    try {
      await fn(isCurrent);
      return true;
    } catch (e) {
      if (isCurrent()) setActionErr(errorMessage(e, "Action failed"));
      return false;
    } finally {
      finishAction(isCurrent);
    }
  };

  // PRD #1795 D5: the plan-gate verdict path. A verdict bound to a revision the run no longer
  // shows is refused with a typed 409 and nothing is written. That is not a failure to show on
  // the page banner: the gate panel words the refusal (gateMismatchMessage), and the run is
  // refetched so the panel renders the plan now at the gate. The refetch is awaited inside
  // `act`, so `busy` stays up while it is in flight: a click in between cannot bind a verdict
  // to the refused revision still on screen. The wait is bounded (GATE_REFETCH_WAIT_MS) so a
  // hung GET cannot hold the page busy; past it, the page reads whatever the stream shows. A
  // new object per refusal re-arms the panel even when the revision repeats. Any other error
  // surfaces as before. Bound to the run that earned it, like the discard confirmation below.
  // Resolves true only when the verdict was accepted.
  const [gateMismatch, setGateMismatch] = useState<GateMismatchState | null>(null);
  useEffect(() => { setGateMismatch(null); }, [id]);
  const gateAct = async (expected: number | undefined, fn: () => Promise<unknown>): Promise<boolean> => {
    let accepted = false;
    await act(async (isCurrent) => {
      const requestRunId = id;
      setGateMismatch(null);
      try {
        await fn();
        if (isCurrent()) accepted = true;
      } catch (e) {
        const refusalReason = e instanceof ApiError && e.body && typeof e.body === "object" && "reason" in e.body
          ? e.body.reason : null;
        if (refusalReason === "milestone_reconciliation_required" || refusalReason === "milestone_reconciliation_conflict" ||
          refusalReason === "milestone_reconciliation_not_ready") {
          if (!isCurrent()) return;
          setActionErr(refusalReason === "milestone_reconciliation_not_ready"
            ? "Request a plan revision so the worker can attempt a fresh published checkpoint. If revisions are exhausted, cancel and start a new run. Approval was not retried."
            : "The milestone reset requires a fresh review. Review the refreshed run before opening a new confirmation. Approval was not retried.");
          await settleWithin(refreshRun(), GATE_REFETCH_WAIT_MS);
          return;
        }
        if (isPlanExpiredRefusal(e)) {
          // Issue #5068: the approval window expired and the run was cancelled; the decision
          // was not applied. Say so on the page banner (the gate panel unmounts once the
          // refetch shows the cancelled run) and refetch. No retry is offered.
          if (!isCurrent()) return;
          setActionErr(PLAN_EXPIRED_MESSAGE);
          await settleWithin(refreshRun(), GATE_REFETCH_WAIT_MS);
          return;
        }
        const current = gateRevisionMismatchCurrent(e);
        if (current === null) throw e;
        if (!isCurrent()) return;
        const refusal: GateMismatchState = { runId: requestRunId, current, expected };
        setGateMismatch(refusal);
        await settleWithin(refreshRun(), GATE_REFETCH_WAIT_MS);
        // The refetch has landed (or the wait ran out): the notice now anchors to the run as
        // displayed, below. Only this refusal is marked; a newer one is left alone.
        if (isCurrent()) setGateMismatch((m) => (m === refusal ? { ...m, settled: true } : m));
      }
    });
    return accepted;
  };
  const revisionMismatch = gateMismatch?.runId === id ? gateMismatch : null;
  const runGateRevision = run?.gate_revision ?? 0;
  const runStatus = run?.status;
  // A refusal whose gate has been superseded by a later one is stale: drop it so the panel
  // does not greet revision N+2 with a notice about N+1.
  useEffect(() => {
    if (gateMismatch && gateMismatch.current > 0 && runGateRevision > gateMismatch.current) setGateMismatch(null);
  }, [gateMismatch, runGateRevision]);
  // Once the refetch settles, the notice describes the run as it was then displayed (its
  // status and gate revision). Any later change to either retires it: the page-level "no longer
  // waiting" notice does not follow the run through its later states, and a refusal the rule
  // above cannot retire (current 0 names no revision to compare) ends at the next change too.
  useEffect(() => {
    if (!gateMismatch?.settled || runStatus === undefined) return;
    const anchor = gateMismatch.anchor;
    if (!anchor) {
      setGateMismatch({ ...gateMismatch, anchor: { status: runStatus, revision: runGateRevision } });
    } else if (anchor.status !== runStatus || anchor.revision !== runGateRevision) {
      setGateMismatch(null);
    }
  }, [gateMismatch, runStatus, runGateRevision]);

  // PRD #1391 Run B M3d (D13): the CENTRAL cancel path. ALL cancel entry points on this
  // page route through here so the held-outcome confirmation can never be skipped per-
  // button. The server refuses a cancel of a run whose worker holds a finished-but-
  // unlanded outcome with a typed 409 (isOutcomePendingConfirmation) unless the discard
  // bit is set; on that 409 we open the confirmation modal that NAMES what is lost instead
  // of surfacing the raw error, and the modal's confirm retries with discardPendingOutcome
  // true. Bind the confirmation to the run that earned it: React Router reuses this component
  // when only `:id` changes, and a late response from the old run must never authorize a discard
  // on the new one. Any other error surfaces on the page banner exactly as today.
  const [discardConfirmationRunId, setDiscardConfirmationRunId] = useState<string | null>(null);
  const confirmDiscardOutcome = discardConfirmationRunId === id;
  // A MODAL-LOCAL error for the discard-confirmation modal. A failure of the confirmed
  // discard retry must be shown INSIDE the modal: the page-level actionErr <Alert> renders
  // behind the modal's `fixed inset-0 z-50` overlay, so surfacing it there on a high-stakes
  // destructive flow leaves the owner looking at an open modal with no feedback. Cleared on a
  // fresh confirm attempt (below), when the modal closes, and whenever the route changes runs.
  const [discardOutcomeErr, setDiscardOutcomeErr] = useState("");
  useEffect(() => {
    setDiscardConfirmationRunId(null);
    setDiscardOutcomeErr("");
  }, [id]);
  const closeDiscardModal = () => {
    setDiscardConfirmationRunId(null);
    setDiscardOutcomeErr("");
  };
  const cancelRun = async (discardPendingOutcome = false): Promise<boolean> => {
    if ((ownerDecisionHold && !canSteer) || (diskHeld && (run?.id !== id || currentAction.current !== null))) return false;
    const requestRunId = id;
    const isCurrent = startAction();
    // A fresh attempt clears the modal-local error so a stale reason never lingers under a retry.
    setDiscardOutcomeErr("");
    try {
      await submit("cancel", "", undefined, undefined, discardPendingOutcome);
      if (isCurrent()) {
        setDiscardConfirmationRunId(null);
      }
      return true;
    } catch (e) {
      if (isOutcomePendingConfirmation(e)) {
        // A finished outcome is held on the worker — do not surface the raw 409; open the
        // modal that names the loss and offers the discarding retry, but only while this is
        // still the run whose cancel the server refused.
        if (isCurrent()) {
          setDiscardConfirmationRunId(requestRunId);
        }
        return false;
      }
      // A non-409 failure of the CONFIRMED discard retry (modal open) is shown inside the
      // modal — the page-level <Alert> is hidden behind the overlay — and the modal stays open
      // so the owner can retry or back out. Any other cancel entry point surfaces on the page.
      // Ignore a late response from a route we no longer render.
      if (isCurrent()) {
        if (discardPendingOutcome) {
          setDiscardOutcomeErr(errorMessage(e, "Action failed"));
        } else {
          setActionErr(errorMessage(e, "Action failed"));
        }
      }
      return false;
    } finally {
      finishAction(isCurrent);
    }
  };


  // PRD #40: usage derived client-side from the stream (Decision 5) — a pure
  // reduction re-run as messages grow, so it folds in live (Decision 9) with no
  // accumulator. Feeds the usage panel + the per-phase finish lines in the feed.
  // Pass the run's harness so deriveRunUsage honours the session_cumulative marker on
  // Claude runs and ignores it on Codex (ADR-1562), matching the server's fold.
  const usage = useMemo(() => deriveRunUsage(messages, { harness: run?.harness ?? null }), [messages, run?.harness]);

  // PRD #1064 M3 (D6): the "now" line for the milestone checklist, derived CLIENT-SIDE
  // from the live WS frames rather than the DTO, so it tracks the transcript without a
  // DTO re-read (the fold re-runs as messages grow, the same shape as `usage` above).
  // null for a terminal run: a finished run has no "now".
  // PRD #1190: a `paused` run is non-terminal but nothing runs while paused, so it has no
  // "live now" either — excluded here so the checklist does not render a green/pulsing strip
  // for a deliberately-stopped run. (limit_wait/pool_wait keep their strip — MilestoneNowStrip
  // renders those as the "waiting on rate limit" variant, which is left untouched.)
  const activity = useMemo(
    () => (run == null || isTerminalRun(run.status) || run.status === "paused" ? null : latestActivity(messages)),
    [messages, run],
  );

  // PRD #88: the open clarification question, derived from the feed by seq exactly as
  // derivePlanRevision derives the gate state — there is NO DTO field for it (D-L), so
  // web, Slack and the CLI all read the same rule off the same messages.
  const openQuestion = useMemo(() => deriveOpenQuestion(messages), [messages]);

  // A parked run is announced to assistive tech. Measured in the browser: without this a
  // screen-reader user reading the feed gets NO signal that the run stopped and is now
  // waiting on them — it just goes quiet until the 24h deadline fails it.
  //
  // The region is rendered UNCONDITIONALLY below and only its CONTENT changes here. That
  // is the whole fix and it is not the obvious shape: a region created in the same tick
  // as its first message is typically silent, because assistive tech announces CHANGES to
  // a region that already existed. Board.tsx's S5 note records this and calls it "the
  // worst kind of accessibility bug: the markup looks right". Putting role="status" on
  // the QuestionPanel itself — which mounts with the park — would have been exactly that.
  const [parkAnnounce, setParkAnnounce] = useState("");
  // PRD #1732: "Enabled X. The run resumes in a moment." after an Enable in the
  // credential_disabled panel. It rides this same always-mounted region because the panel
  // unmounts the moment the refetched run is no longer held, taking any region of its own
  // with it. It outlives the hold's own park key (which clears as the run resumes) and is
  // dropped when the run parks again.
  const [resumeAnnounce, setResumeAnnounce] = useState("");
  // Where focus goes after that Enable: the run's status, which is what just changed.
  const statusRef = useRef<HTMLSpanElement>(null);
  // PRD #517: BOTH needs-you parks announce, not just awaiting_input — awaiting_followup is
  // classified identically by needsHumanAttention and shows the same loud ring, so a
  // screen-reader user parking into it must get a signal too. A single stable KEY drives
  // the re-announce logic: awaiting_input keys on the question IDENTITY (a second question
  // re-announces while a re-render of the same park stays quiet, and an unusable/absent
  // question does not announce — the UnreadableQuestion branch owns that state), while
  // awaiting_followup is one stable park. The text is derived from the key in the effect.
  // NOTE this is PURELY the sr-only announcement; the QuestionPanel below stays
  // awaiting_input-only.
  const questionId = run?.status === "awaiting_input" ? (openQuestion?.question.questionId ?? "") : "";
  // Issue #754: a pool_wait park announces too — it is a non-terminal hold a
  // screen-reader user must be told about, exactly like the follow-up park. One
  // stable key ("pool_wait"), since a pool hold has no per-instance identity to
  // re-announce on the way awaiting_input keys on the question.
  // Issue #1197: recovery_wait announces here for the SAME reason as pool_wait — it
  // is a non-terminal recovery park with no ActivityFeed message backup (unlike
  // limit_wait, whose run message ActivityFeed's polite region narrates), so this
  // always-mounted region is its only reliable announcement. RecoveryWaitPanel mounts
  // in the same tick as its content, and a region created with its first content is
  // typically silent to assistive tech, so the panel's own role="status" cannot be
  // relied on. The recovery cause keys distinct holds, including exhaustion.
  // PRD #1190: a `paused` run announces too — a deliberate owner hold a screen-reader user
  // must be told about, just like the follow-up and pool_wait parks. One stable key
  // ("paused") since a pause has no per-instance identity to re-announce on. The persistent
  // region owns this so the announcement is not missed on mount — PausedPanel's heading
  // therefore drops its own role="status" to avoid a duplicate announcement.
  const parkKey = policyHeld ? "codex_policy_hold" : policyPending ? "codex_policy_hold_pending" :
    questionId !== ""
      ? `question:${questionId}`
      : run?.status === "awaiting_followup"
        ? "followup"
        : run?.status === "pool_wait"
          ? "pool_wait"
          : run?.status === "recovery_wait"
            ? // PRD #1590: a Codex account hold is not a self-resuming transient park, so
              // it keys on its action, and every action has its own sentence
              // (codexHoldCopy's `announce`), so each action change is re-announced.
              run.recovery_wait_cause === "codex_account_unavailable"
              ? `codex:${run.codex_account_action ?? ""}`
              : // Issue #1766: a vault_locked park is not a transient interruption; it
                // waits on the run owner's vault unlock, so it gets its own stable key and
                // an owner-neutral sentence (an admin may be reading another owner's run).
                run.recovery_wait_cause === "vault_locked"
                ? "vault_locked"
                : // PRD #1809 M5: a data_volume_full park waits on disk space, not a
                  // transient interruption. Timing mode changes re-announce the new state.
                  run.recovery_wait_cause === "data_volume_full"
                  ? `disk:${diskWaitMode(run)}`
                  : run.recovery_wait_cause === "forge_unreachable"
                    ? forgeWaitPhase(run) === "publication"
                      ? `publication:${forgeWaitMode(run)}:${run.publication_hold_reason ?? ""}`
                      : `forge:${forgeWaitMode(run)}`
                  : run.recovery_wait_cause === "provider_outage"
                    ? "provider_outage"
                  : run.recovery_wait_cause === "retained_recovery_adoption_failed"
                    ? // Issue #4177: the closed-set detail is part of the key so a detail change at
                      // the same cause re-announces; null or any other value adds no suffix.
                      `retained_recovery_adoption_failed${run.recovery_wait_detail === "source_end_declined" || run.recovery_wait_detail === "secret_remediation_active" || run.recovery_wait_detail === "remediation_proof_unknown" ? `:${run.recovery_wait_detail}` : ""}`
                  : (run.recovery_wait_cause === "retained_recovery_exhausted" || run.recovery_wait_cause === "codex_idle_stall" || run.recovery_wait_cause === "retained_continuation_unwitnessed")
                    ? effectiveRunStatus(run)
                  : run.recovery_wait_cause === "worker_requeue_exhausted"
                    ? "worker_requeue_exhausted"
                  : run.recovery_wait_cause === "worker_memory_pressure"
                    ? "worker_memory_pressure"
                  : run.recovery_wait_cause === "anthropic_spend_limit"
                    ? "anthropic_spend_limit"
                    : "recovery_wait"
            : run?.status === "paused" && run.hold_reason === "iteration_budget_exhausted"
              ? `iteration_budget_exhausted${extendBudgetView(run, Date.now())?.remainingSec === 0 ? ":spent" : ""}`
            : run?.status === "paused" && run.hold_reason === "provider_unavailable"
              ? "provider_unavailable"
            : run?.status === "paused" && run.hold_reason === "credential_disabled"
              ? "credential_disabled"
            : run?.status === "paused" && run.hold_reason === "credentials_reset"
              ? "credentials_reset"
            : run?.status === "paused" && run.hold_reason === "provider_destination_not_allowed"
              ? "provider_destination_not_allowed"
            : run?.status === "paused" && run.hold_reason === "provider_binding_stale"
              ? "provider_binding_stale"
            : run?.status === "paused" && run.hold_reason === "credential_switch_settling"
              ? "credential_switch_settling"
            : run?.status === "paused" && run.hold_reason === "credential_switch_unsettled"
              ? "credential_switch_unsettled"
            : run?.status === "paused" && run.hold_reason === "base_attestation_missing"
              ? "base_attestation_missing"
            : run?.status === "paused" && run.hold_reason === "repo_agent_source_unavailable"
              ? "repo_agent_source_unavailable"
            : run?.status === "paused" && run.hold_reason === "run_override_unavailable"
              ? "run_override_unavailable"
            : run?.status === "paused" && run.hold_reason === "run_env_history_unavailable"
              ? "run_env_history_unavailable"
            : run?.status === "paused" && run.hold_reason === "provider_not_granted"
              ? "provider_not_granted"
            : run?.status === "paused" && run.hold_reason === "phase_switch_unavailable"
              ? "phase_switch_unavailable"
            : run?.status === "paused"
              ? "paused"
            : "";
  useEffect(() => {
    if (parkKey === "") {
      setParkAnnounce("");
      return;
    }
    setResumeAnnounce("");
    setParkAnnounce(
      parkKey === "codex_policy_hold"
        ? "Codex policy hold. The owner can choose how to continue, or Cancel. Stop is not available for a policy hold."
        : parkKey === "codex_policy_hold_pending"
          ? "Policy report delivery pending. The server has not confirmed a policy hold. Continuation is blocked pending delivery."
        : parkKey === "followup"
        ? "The run is waiting for your next follow-up."
        : parkKey === "pool_wait"
          ? "The run is waiting for a pooled Anthropic token. Add a token to the pool and it resumes automatically."
          : parkKey === "retained_recovery_adoption_failed:secret_remediation_active"
            ? "Integrity hold: the retained source is held under an active secret-scan remediation. The agent did not start. Local work and its custody are preserved. Resume is unavailable. Only the run owner can Cancel. There is no scheduled retry."
          : parkKey === "retained_recovery_adoption_failed:source_end_declined"
            ? sourceEndDeclinedCopy
          : parkKey.startsWith("retained_recovery_adoption_failed")
            ? "Integrity hold: retained adoption failed, a predecessor needs remediation review, or this release does not support the predecessor. The agent did not start. Local work and its custody are preserved. Only the run owner can Resume or Cancel. There is no scheduled retry."
          : parkKey === "retained_continuation_unwitnessed"
            ? "The continuation was never confirmed to start, so the claim was released. Local work and its custody are kept. Only the run owner can Resume or Cancel. There is no scheduled retry."
          : parkKey === "codex_idle_stall_held"
            ? "Codex idle stall needs your decision. Only the run owner can Resume or Cancel. There is no scheduled retry. Resume starts a fresh wall and resets the idle-stall count; Cancel ends the run."
          : parkKey === "codex_idle_stall_retrying"
            ? "Codex idle stall has a scheduled retry, which may still be pending when due. Only the run owner can Resume now or Cancel. Resume starts a fresh wall and resets the idle-stall count; Cancel ends the run."
          : parkKey === "codex_idle_stall_unknown"
            ? "Codex idle stall timing is unavailable. An owner hold or automatic retry date cannot be inferred."
          : parkKey === "retained_recovery_held"
            ? "Retained recovery needs your decision. Only the run owner can Resume or Cancel. There is no scheduled retry."
          : parkKey === "retained_recovery_retrying"
            ? "Retained recovery will retry automatically after its scheduled time, including when already due. Only the run owner can Resume now or Cancel."
          : parkKey === "retained_recovery_unknown"
            ? "Retained recovery timing is unavailable. An owner hold or automatic retry date cannot be inferred."
          : parkKey === "worker_requeue_exhausted"
            ? "Worker recovery needs your decision. Only the run owner can resume or cancel this hold. There is no scheduled retry."
          : parkKey === "worker_memory_pressure"
            ? "Worker memory pressure. Only the run owner can resume or cancel this hold. Resume starts a fresh memory episode. There is no scheduled retry."
          : parkKey === "anthropic_spend_limit"
            ? "Anthropic API spend limit reached. Only the run owner can resume or cancel this hold. There is no scheduled retry. Resume uses this run's current credential selection."
          : parkKey === "provider_outage"
            ? "The provider is unavailable. Retries automatically. If a provider recovery bound is enabled and reached, the run enters an owner hold."
          : parkKey.startsWith("publication:")
            ? publicationAnnounce(parkKey)
          : parkKey === "forge:held"
            ? "Forge recovery needs your decision. Only the run owner can Resume or Cancel. There is no scheduled retry. Resume permits one bounded ordinary attempt without promising execution or resetting counts, custody or grants."
          : parkKey === "forge:timed"
            ? "Forge retry scheduled. Retries automatically after the scheduled time, including when already due. Admission may still block execution; forge recovery is unverified."
          : parkKey === "forge:unknown"
            ? "Forge retry timing is unavailable. An owner hold or automatic retry date cannot be inferred."
          : parkKey === "recovery_wait"
            ? "This run paused to recover from a transient interruption and will resume automatically."
            : parkKey === "vault_locked"
              ? "This run is waiting for vault unlock. The run owner's vault was locked when this Codex run needed its credential. The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. The scheduled retry remains the fallback."
            : parkKey.startsWith("disk:")
              ? diskWaitDescription(parkKey.slice(5) as ReturnType<typeof diskWaitMode>)
            : parkKey.startsWith("codex:")
              ? codexHoldCopy(parkKey.slice("codex:".length) || null, "").announce
            : parkKey === "credential_disabled"
              ? "The run is waiting because a credential it needs is disabled. Enable it and the run resumes automatically."
            : parkKey === "credentials_reset"
              ? "The run is waiting because your account's credentials were reset. Add a credential in Settings and the run resumes automatically."
            : parkKey === "provider_destination_not_allowed"
              ? "The operator no longer allows this run's provider URL. The run waits for the operator to allow the URL again and then continues by itself. Resume is not available; you can Cancel the run."
            : parkKey === "provider_binding_stale"
              ? "The run's provider or its key changed after the run was created, so it cannot continue. Resume is not available. Cancel the run and start a new one, which uses the current key."
            : parkKey === "base_attestation_missing"
              ? "The run is held because its retained work is not attested to the planned base commit. The agent was not started. Recover the work or start a successor run."
            : parkKey === "repo_agent_source_unavailable"
              ? "The repository's agent definitions could not be read. The agent was not started. Only the run owner can Resume when the revision is available, or Cancel. There is no automatic retry."
            : parkKey === "run_override_unavailable"
              ? "Model choice unavailable. The run's chosen model or effort cannot run on its harness. Resume retries only if the choice has become available on that harness; otherwise Cancel and start a new run with a different choice."
            : parkKey === "provider_not_granted"
              ? "Provider access revoked. The organization-funded provider key this run uses is no longer granted to you. Ask an admin for access, then Resume; otherwise Cancel the run. This run does not resume automatically."
            : parkKey === "run_env_history_unavailable"
              ? "Variable history unavailable. A secret variable version the run was given can no longer be read, so its output cannot be masked. Resume retries once the variable history is restored; otherwise Cancel the run."
            : parkKey === "phase_switch_unavailable"
              ? "Planning switch unavailable. The runtime did not switch between the planning and implementation model or effort. Resume retries on a new claim; otherwise Cancel to end the run."
            : parkKey === "iteration_budget_exhausted:spent"
              ? "Iteration limit reached. The remaining wall budget is spent. Extend time, then explicitly Resume, or Cancel. Extend leaves the run paused."
            : parkKey === "iteration_budget_exhausted"
              ? "Iteration limit reached. The run is paused and will not retry automatically. Only the owner can Resume or Cancel."
            : parkKey === "provider_unavailable"
              ? "Provider unavailable. Automatic retries have stopped; the run waits for its owner."
            : parkKey === "credential_switch_settling"
              ? "After a token switch, the worker is finishing its own operations for this run. Resume may be refused until the worker finishes its own operations; then try again, or Cancel the run."
            : parkKey === "credential_switch_unsettled"
              ? "Held after a token switch. Processes could not be proven stopped; work is kept on its worker. Resume to continue on the new token, or Cancel."
            : parkKey === "paused"
              ? "The run is paused. Resume it from this page or with the uzi run resume command."
            : "The agent is asking you a question. The run is parked until you answer.",
    );
  }, [parkKey]);

  if (!run) {
    return (
      <div className="space-y-4">
        <PageHeader backTo="/runs" backLabel="Runs" title="Run" />
        {error ? <Alert message={error} /> : <Card className="animate-pulse text-sm text-faint">Loading run…</Card>}
      </div>
    );
  }

  const terminal = isTerminalRun(run.status);
  // A deliberate stop (cancel, or a stop-shaped `failed`) is calm, never rose:
  // the header pill and the terminal banner both go neutral so they agree with
  // the board/RunsList treatment (isStoppedRun).
  const stopped = isStoppedRun(run.status, run.stop_kind);
  const rejected = isRejectedRun(run.status, run.fail_origin);
  // issue #1418: a `failed` run whose committed work is human-landable (server-derived
  // landing_state === "needs_landing") reads "needs landing" on the header pill instead of
  // "failed" — still danger-toned, distinct label. Stopped precedence wins first (a stopped
  // run rides completed/cancelled or a HUMAN stop_kind, never the failed+needs_landing shape),
  // matching the RunsList row derivation so one run reads one word on both surfaces.
  const pillStatus = stopped
    ? "stopped"
    : rejected
      ? "rejected"
      : run.status === "failed" && run.landing_state === "needs_landing"
        ? "needs_landing"
        : effectiveRunStatus(run);
  // MR state (PRD #33): a per-run frozen hint. It appends "merged"/"closed" to the
  // MR affordance and (for closed) drops the ok tone; open is unchanged.
  const mrState = mrChipState(run.mr_state);
  // The MR/PR link (PRD #65 D8): prefer the forge-supplied URL the worker persisted
  // (the forge's own canonical URL), guarded through isHttpsUrl by preferForgeUrl
  // before it becomes an anchor. A null (rows created before it landed) falls back to
  // a forge-aware reconstruction from the repo web url — the path segment is chosen per
  // forge (GitLab /-/merge_requests/, GitHub /pull/, Forgejo /pulls/) by mergeRequestUrl,
  // which keeps the isHttpsUrl guard.
  const mrUrl = preferForgeUrl(
    run.mr_web_url,
    run.mr_iid != null ? mergeRequestUrl(repoWebUrl, run.mr_iid, run.forge_type) : null,
  );
  const firstStart = firstStartIso(run);
  const duration =
    firstStart && run.finished_at
      ? formatDuration(new Date(run.finished_at).getTime() - new Date(firstStart).getTime())
      : null;
  // PRD #1167 M4: Shadow's per-run surface signal, rendered as data-live/data-attention
  // on the run header block (the titleNode wrapping the breadcrumb, title and status).
  // Inert on every other theme (only Shadow styles them); computed once per render.
  const shadow = shadowSignal(run);
  const currentActivity = activity ?? run.current_activity ?? null;
  const stage = run.status === "running" ? stageForMessages(messages) : null;
  const progressCardShown = runProgressCardVisible(run, currentActivity, usage);
  const settingsStates = [
    run.kind !== "job" && canToggleWaitOnLimit(run.status) && run.wait_on_limit ? "waits on limits" : "",
    canToggleMrRework(run) && !effectiveMrRework(run, mrReworkDefault) ? "auto-rework off" : "",
  ].filter(Boolean);

  return (
    <div className="space-y-5">
      <PageHeader
        actionsBesideTitle
        actions={<div className="relative flex flex-wrap items-center gap-2">
          <RunSettingsDisclosure>
            {!policyBlocked && !isCredentialDisabledHold(run) && !isCredentialsResetHold(run) && !(run.status === "awaiting_approval" && changedMilestones(run)) && (
              <SwitchTokenAction run={run} canSteer={canSteer} onSwitched={refreshRun} />
            )}
            <CredentialEpochList epochs={run.credential_epochs} />
            {!policyBlocked && run.kind !== "job" && run.status !== "limit_wait" && (
              <LimitWaitPanel run={run} busy={busy} canSteer={canSteer}
                onStop={() => cancelRun()}
                onToggle={(enabled) => act(async () => {
                  await api.setRunWaitOnLimit(run.id, enabled);
                  await refreshRun();
                })} />
            )}
            {!policyBlocked && <MrReworkPanel run={run} busy={busy} canSteer={canSteer} userDefault={mrReworkDefault}
              onToggle={(enabled) => act(async () => {
                await api.setRunMrRework(run.id, enabled);
                await refreshRun();
              })} />}
            {!policyBlocked && <CiAutofixPanel run={run} busy={busy} canSteer={canSteer} userDefault={ciAutofixDefault}
              onChanged={refreshRun} />}
          </RunSettingsDisclosure>
          {policyBlocked ? canSteer && <Button variant="danger" size="sm" disabled={busy} onClick={() => cancelRun()}>Cancel run</Button> : <RunControls run={run} busy={busy} canSteer={canSteer} terminal={terminal}
            onStop={() => cancelRun()} onPause={(mode) => act(async () => { await api.pauseRun(run.id, mode); await refreshRun(); })} />}
        </div>}
        titleNode={
          <div
            className="min-w-0 run-head"
            data-live={shadow === "live" ? "" : undefined}
            data-attention={shadow === "attention" ? "" : undefined}
          >
            {/* PRD #12: in-app board + issue links (the issue view is served
                by IssueView, not the forge). */}
            <nav className="mb-2 flex items-center gap-1.5 text-xs text-faint">
              <Link to="/runs" className="transition-colors hover:text-fg">
                Runs
              </Link>
              <span>/</span>
              {/* PRD #1908: a job run has no repo, so no board to link; its tail is "Job". */}
              {run.repo_id ? (
                <Link to={`/repos/${run.repo_id}/board`} title={repoPath || undefined} className="transition-colors hover:text-fg">
                  {repoPath.split("/").filter(Boolean).pop() || "Board"}
                </Link>
              ) : (
                <span className="text-muted">{run.kind === "job" ? "Job" : "No repository"}</span>
              )}
              {/* An issue run links its card; a ci_fix run (PRD #6) has no issue —
                  its breadcrumb tail is just "CI fix". */}
              {run.repo_id && run.kind !== "ci_fix" && run.issue_iid != null && (
                <>
                  <span>/</span>
                  <Link
                    to={`/repos/${run.repo_id}/issues/${run.issue_iid}`}
                    className="transition-colors hover:text-fg"
                  >
                    #{run.issue_iid}
                  </Link>
                </>
              )}
              {run.kind === "ci_fix" && (
                <>
                  <span>/</span>
                  <span className="text-muted">CI fix</span>
                </>
              )}
              <span>/</span>
              <span className="text-muted">Run</span>
            </nav>
            <RunHeading run={run} />
            <RunCreatedIssues issues={run.created_issues} />
            <div className="mt-2 flex flex-wrap items-center gap-2 text-sm">
              {/* A stopped run (cancel or stop-shaped failure) reads as a neutral
                  "stopped" pill — StatusPill's default tone — so it stays calm and
                  agrees with the board/RunsList. */}
              {/* Focus target after a credential Enable (PRD #1732): the held panel that
                  had focus unmounts, and the status is what changed. */}
              <span ref={statusRef} tabIndex={-1} className="rounded-md focus-visible:ring-2 focus-visible:ring-brand/60 focus:outline-none">
                {pillStatus === "provider_unavailable" || pillStatus === "provider_outage"
                  ? <Badge tone="warning" dot>{parkLabel(run)}</Badge>
                  : <StatusPill health={run.health} status={pillStatus} recovery_wait_cause={run.recovery_wait_cause} recovery_retry_not_before={run.recovery_retry_not_before} recovery_wait_phase={run.recovery_wait_phase} />}
              </span>
              {/* PRD #320 M6: the queue-priority pill + the owner's Expedite/undo action.
                  Both are QUEUED-ONLY (the pill self-hides on any other status; the action
                  is wrapped in the status guard) — the server is queued-only too (409). */}
              <RunPriorityBadge priority={run.priority} status={run.status} />
              {!policyBlocked && run.status === "queued" &&
                (canSteer ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    disabled={busy}
                    // Modelled on the wait-on-limit toggle: act() runs the owner-scoped
                    // mutation, then refreshRun() re-reads the run so the recomputed
                    // priority pill lands (no WS frame announces a priority change).
                    onClick={() =>
                      act(async () => {
                        await api.expediteRun(run.id, run.priority !== "expedited");
                        await refreshRun();
                      })
                    }
                  >
                    {run.priority === "expedited" ? "Undo expedite" : "Expedite"}
                  </Button>
                ) : (
                  // Non-owner (mirrors LimitWaitPanel's inert branch): show the state, no
                  // button that would 404 — expediting is the owner's to do.
                  <span className="text-xs text-muted">
                    {run.priority === "expedited"
                      ? "Expedited — only its owner can change this."
                      : "Only the run's owner can expedite it."}
                  </span>
                ))}
              {/* PRD #1190 (D14): the conditional Resume action on a paused run, modelled
                  on the queued-only Expedite above — a primary Button for the owner, inert
                  text for a non-owner (never a button that would 404). It self-hides on
                  every other status. */}
              {/* A completion hold (hold_reason='completion_blocked') also sits in
                  `paused` but recovers via the continue-decision path, not a plain
                  resume — so it is excluded here; the informational CompletionStatePanel
                  + the "Completion blocked" StatusPill cover it. */}
              {!policyBlocked && run.status === "paused" &&
                run.hold_reason !== "completion_blocked" &&
                // The non-completion holds (NON_COMPLETION_HOLDS) have their own panel (an
                // Enable, a credential add, the token-switch refusal inline) or are refused by
                // the server; run_override_unavailable has RunOverrideHoldPanel, provider_not_granted ProviderNotGrantedHoldPanel.
                !isNonCompletionHold(run.hold_reason) &&
                (canSteer ? (
                  <Button
                    size="sm"
                    disabled={busy}
                    onClick={() => {
                      if (!confirmReserveResume(run)) return;
                      void act(async (isCurrent) => {
                        await api.resumeRun(run.id);
                        if (isCurrent()) await refreshRun();
                      });
                    }}
                  >
                    ▶ Resume
                  </Button>
                ) : (
                  <span className="text-xs text-muted">Only the run's owner can resume it.</span>
                ))}
              {/* PRD #1247 M7: the owner's "Switch token" action, modelled on Resume above —
                  a primary control for the owner, inert text for a non-owner, and hidden
                  entirely for a refused lane (task_review / chat / judge / self_improve) or a
                  terminal run (those 409 server-side). It refreshes the run after a switch. */}
              {/* A credential_disabled hold offers the switch in its own panel, named for
                  what it does there ("Run with another token", PRD #1732 D16). */}
              {/* PRD #1190: the pending-pause chip. Shown whenever a request is pending
                  (pause_requested_at set) — including on a run overtaken by an involuntary
                  park, where the intent survives (D6). Info-toned and, unlike the status
                  pill, DELIBERATELY NOT pulsing (only one thing on the header pulses; the
                  chip must never carry animate-pulse). Its two actions are gated on
                  status === "running": the server accepts pause_cancel ONLY while running
                  (M1 review), so a parked run shows the chip with no actions rather than
                  offering a Cancel that would 409. */}
              {!policyBlocked && run.pause_requested_at && (
                <span className="inline-flex flex-wrap items-center gap-2">
                  <Badge tone="info">{pauseRequestedLabel(run)}</Badge>
                  {run.pause_mode === "reserve" && (
                    // PRD #3522: the reserve's request cannot be withdrawn (the server 409s a
                    // cancel), so no Cancel pause is offered; say how to get out of it instead.
                    <span className="text-xs text-muted" data-pause-source="weekly_reserve">
                      Set by your weekly usage reserve. Resume the run after it parks, or change the
                      threshold in Run defaults.
                    </span>
                  )}
                  {canSteer && run.status === "running" && (
                    <>
                      {run.pause_mode !== "reserve" && (
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={busy}
                          onClick={() =>
                            act(async () => {
                              await api.cancelPause(run.id);
                              await refreshRun();
                            })
                          }
                        >
                          Cancel pause
                        </Button>
                      )}
                      {run.pause_mode !== "now" && (
                        <Button
                          variant="secondary"
                          size="sm"
                          disabled={busy}
                          onClick={() =>
                            act(async () => {
                              await api.pauseRun(run.id, "now");
                              await refreshRun();
                            })
                          }
                        >
                          Pause now
                        </Button>
                      )}
                    </>
                  )}
                </span>
              )}
              <ReserveExemptLine run={run} />
              {run.auto_approve && (
                <Badge tone="brand" title="Autopilot: started from the label, plan auto-approved">
                  autopilot
                </Badge>
              )}
              {/* Neutral PRD-presence marker (PRD #764): a linked PRD file is optional
                  but still detected and implemented when present, so a run whose issue
                  has one shows a quiet "PRD" badge beside the autopilot badge. */}
              {run.has_prd_link && (
                <Badge tone="neutral" title="This run's issue links a PRD file">
                  PRD
                </Badge>
              )}
              {/* ci_fix runs (PRD #6): the failing-pipeline link (isHttpsUrl-guarded)
                  and the verdict chip, extracted for isolated testing. */}
              <CIFixRunHeader run={run} terminal={terminal} />
              {/* Run-health warn chip (PRD #47), in the header. */}
              <HealthFlag run={run} />
              {stage && !progressCardShown && <Badge tone="info">{stage}</Badge>}
              {/* PRD #1189: the conditional Extend action, the way Expedite appears only on a
                  queued run — shown ONLY while the near-timeout ("slow") flag is up, and only when
                  the admin cap allows extending (extendEnabled: a 0 or unknown cap hides it). Owner
                  gets the chooser; a non-owner gets inert text, never a button that 404s. */}
              {!policyBlocked && shouldShowHealthFlag(run.health, run.status) &&
                run.health === "slow" &&
                extendEnabled(run) &&
                (canSteer ? (
                  <ExtendTimePopover
                    run={run}
                    busy={busy}
                    onSubmit={(seconds) => act(() => submit("extend", String(seconds)))}
                  />
                ) : (
                  <span className="text-xs text-muted">Only the run's owner can extend it.</span>
                ))}
              {/* The live/offline WS indicator is only meaningful while the run is
                  active; a terminal run has no stream, so never show "completed • live".

                  PRD #35 (web-ux F2): a PARKED run is also excluded, and that is a
                  correctness fix rather than tidiness. `live` is drawn in the `ok`
                  tone — a green go-signal — so on a parked run it sat directly beside
                  the amber "limit wait" pill, telling the user two opposite things at
                  once. And it is not even a claim about the run: it reports the
                  WEBSOCKET, which is genuinely connected while nothing whatsoever
                  happens for hours.

                  This is Success Criterion 2 ("visibly waiting, never stalled")
                  failing from the other side: not a false alarm, a false all-clear.
                  `awaiting_approval` has the same shape and keeps the chip, because a
                  human gate is minutes and someone is expected to be looking; a park
                  is hours by design, which is what makes it different in kind.

                  PRD #517: `awaiting_followup` also KEEPS the chip — it is a needs-you
                  gate (the user is expected to send the next follow-up), the same kind
                  as awaiting_input, NOT the self-resuming clock park that limit_wait is.

                  Issue #754: `pool_wait` is excluded for the SAME reason as limit_wait —
                  it is a self-resuming hold (blocked on a pooled token, resumes on its
                  own hours later), so a green "live" chip beside its amber wait pill is
                  the same false all-clear.

                  Issue #1197 and PRD #1190: recovery_wait and paused are excluded too.
                  No work runs during either hold. Transient recovery retries after backoff;
                  exhaustion and paused wait for an owner decision. The needs-you
                  gates retain the connection chip. */}
              {!terminal &&
                run.status !== "limit_wait" &&
                run.status !== "pool_wait" &&
                run.status !== "recovery_wait" &&
                run.status !== "paused" && (
                <span
                  title={connected ? "Live" : "Reconnecting…"}
                  className={cx(
                    "inline-flex items-center gap-1 text-xs",
                    connected ? "text-ok" : "text-faint",
                  )}
                >
                  <span className={cx("h-1.5 w-1.5 rounded-full", connected ? "bg-ok" : "bg-faint")} />
                  {connected ? "live" : "offline"}
                </span>
              )}
              {/* PRD #1189: the running elapsed gains the budget (`3h 48m / 8h`, focusable,
                  deadline in the tooltip) when the run carries one; a null-budget kind keeps
                  today's plain elapsed. */}
              {run.status === "running" && run.started_at && <RunBudgetElapsed run={run} />}
              {/* PRD #1190/#1189: a parked run's elapsed is the STATIC active span with "· clock
                  stopped", not a live ticker. PRD #1189 adds the budget-remaining clause ("… left
                  when resumed") ahead of it when the run carries a wall budget. */}
              {["paused", "limit_wait", "pool_wait", "recovery_wait"].includes(run.status) && run.started_at && <ParkedElapsed run={run} />}
              {/* PRD #1429 M4a / #1653 D-W5: the run's actual harness, the same round
                  logo chip as the run list, on every run. Placed ahead of the
                  lead-config chip, since which harness executed the run is more fundamental
                  than which model and effort within it. */}
              <HarnessBadge harness={run.harness} />
              {/* PRD #3244: the lead agent's model and effort on every status, replacing the
                  PRD #300 schedule-model badge; pre-claim, claimed and unrecorded forms are
                  all produced by leadConfigView. */}
              <LeadConfigChip run={run} />
              {/* Which Anthropic credential this run spent (PRD #111 M1). Here in
                  the header rather than beside the usage panel because it must show
                  for every claimed run, and the usage panel only appears once a run
                  has reported usage. */}
              <RunCredential run={run} />
              <RunHarnessDecision run={run} />
              {/* Only a requested or released switch adds a second token chip. The
                  stored choice and applied history live in Run settings. */}
              {/* A provider run spends no Anthropic token and the server refuses credential switches on it. */}
              {!run.provider_id && (run.credential_switch === "requested" || run.credential_switch === "released") && (
                <RunCredentialOverride run={run} />
              )}
              {settingsStates.map(state => <Badge key={state} tone="neutral">{state}</Badge>)}
              {/* PRD #305: the frozen "apply model also to agents" flag, shown on EVERY
                  status (like the lead chip above) so a user can confirm a run applied its
                  model fleet-wide. Absent = pins won (today's default). */}
              {run.override_subagent_model && (
                <Badge
                  tone="neutral"
                  title="This run's model was applied to every subagent, overriding their own model pins"
                >
                  model on all agents
                </Badge>
              )}
            </div>
            {/* PRD #4123: the weekly-limit block sits directly under the chip row that
                carries <RunCredential>, since it is about that credential. Server-computed;
                absent unless the credential is parked on or near its weekly limit. */}
            <WeeklyLimitBanner block={run.weekly_limit} parked={weeklyLimitParked(run)} />
          </div>
        }
      />
      {error && <Alert message={error} />}
      {actionErr && <Alert message={actionErr} />}
      <CompletionPending run={run} />
      <SemanticDrift run={run} />
      {run.status !== "awaiting_approval" && (run.capability_provenance?.capabilities.length ?? 0) > 0 && (
        <section aria-label="Run capability sources" className="rounded-xl border border-edge bg-surface p-4">
          <h2 className="mb-2 text-sm font-semibold text-fg">Capability sources</h2>
          <CapabilitySources provenance={run.capability_provenance} />
        </section>
      )}
      <InjectedEnvSection vars={run.injected_env} />
      {/* PRD #1795 D5: a refused plan verdict whose refetch shows the run has left the gate.
          The panel that would word it has unmounted, so the page says it instead. */}
      {revisionMismatch && run.status !== "awaiting_approval" && (
        <Alert tone="info" message={gateMismatchMessage(revisionMismatch, false)} />
      )}


      {canSteer && confirmedOwner === true && <MilestoneResetHistory key={`reset-history-${run.id}`} run={run} />}
      {!policyBlocked && run.status === "awaiting_approval" && (
        <PlanPanel
          key={run.id}
          run={run}
          messages={messages}
          workers={workers}
          busy={busy}
          canSteer={canSteer}
          repo={repo && repo.id === run.repo_id ? repo : undefined}
          isAdmin={isAdmin}
          onRepoRequiredCapabilities={onRepoRequiredCapabilities}
          revisionMismatch={revisionMismatch}
          onApprove={(selection, overrideCapabilities, expectedGateRevision, semanticApproval) =>
            void gateAct(expectedGateRevision, () =>
              semanticApproval !== undefined
                ? submit("approve_plan", "", selection, overrideCapabilities, undefined, expectedGateRevision, undefined, semanticApproval)
                : submit("approve_plan", "", selection, overrideCapabilities, undefined, expectedGateRevision),
            )
          }
          onResetApprove={(selection, overrideCapabilities, expectedGateRevision, reset) =>
            gateAct(expectedGateRevision, () =>
              submit("approve_plan", "", selection, overrideCapabilities, undefined, expectedGateRevision, reset),
            )
          }
          onReject={(reason, expectedGateRevision) =>
            void gateAct(expectedGateRevision, () =>
              submit("reject_plan", reason, undefined, undefined, undefined, expectedGateRevision),
            )
          }
          onRequestChanges={(feedback, expectedGateRevision) =>
            gateAct(expectedGateRevision, () =>
              submit("revise_plan", feedback, undefined, undefined, undefined, expectedGateRevision),
            )
          }
          onCancel={() => cancelRun()}
        />
      )}


      {!policyBlocked && run.status === "awaiting_input" &&
        (openQuestion ? (
          <QuestionPanel
            open={openQuestion}
            busy={busy}
            canSteer={canSteer}
            onAnswer={(body) => act(() => submit("answer", body))}
            onCancel={canSteer ? () => cancelRun() : undefined}
          />
        ) : (
          // Parked, but the question is unusable — no question_id, or nothing renderable.
          // Previously this rendered NOTHING: the run sat at "needs your answer" with no
          // panel and no explanation until the deadline failed it, and an absent
          // affordance reads as "not loaded yet", so the reasonable response was to wait.
          <UnreadableQuestion
            busy={busy}
            onCancel={canSteer ? () => cancelRun() : undefined}
          />
        ))}


      {run.outcome_pending && (run.outcome_pending.reason !== "codex_policy_hold_pending" || policyPending) && (
        <div
          role="status"
          className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2.5 text-sm"
        >
          <p className="font-medium text-fg">
            {policyPending ? "Policy report delivery pending" : <>Outcome held on the worker: {outcomePendingReasonLabel(run.outcome_pending.reason)}</>}
          </p>
          <p className="mt-1 text-xs text-muted">
            {policyPending ? "The worker last reported a retained policy report. The server has not confirmed a policy hold. Continuation is blocked pending delivery." : "The run finished on its worker, but that outcome has not reached uzi yet."}
            {/* A terminal run's outcome is already resolved, so the stop-to-discard action no
                longer applies — drop the now-meaningless sentence rather than dangle it with no
                button (the resolve button below is gated out for a terminal run too). */}
            {!isTerminalRun(run.status) &&
              (canSteer
                ? policyPending ? " Cancelling discards the retained report — you will be asked to confirm." : " Stopping the run discards the held outcome — you will be asked to confirm."
                : policyPending ? " The run's owner can Cancel to discard the retained report." : " The run's owner can discard it by stopping the run.")}
          </p>
          {canSteer && !isTerminalRun(run.status) && (
            <div className="mt-2">
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => cancelRun()}>
                {policyPending ? "Cancel run…" : "Discard held outcome…"}
              </Button>
            </div>
          )}
        </div>
      )}


      <PolicyHoldPanel run={run} canSteer={canSteer} refreshRun={refreshRun} />
      {!policyBlocked && <CompletionDecisionPanel
        run={run}
        canSteer={canSteer}
        busy={busy}
        act={act}
        refreshRun={refreshRun}
      />}


      {!policyBlocked && <>
      <CredentialDisabledPanel
        run={run}
        canSteer={canSteer}
        onChanged={refreshRun}
        onEnabled={(label) => {
          setResumeAnnounce(`Enabled “${label}”. The run resumes in a moment.`);
          statusRef.current?.focus();
        }}
      />

      <CredentialsResetPanel run={run} canSteer={canSteer} />

      <IterationHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => act(async (isCurrent) => {
          if (!canSteer || run.id !== id) return;
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        })}
        onCancel={() => cancelRun()}
        onExtend={(seconds) => act(async (isCurrent) => {
          if (!canSteer || run.id !== id) return false;
          await submit("extend", String(seconds));
          if (isCurrent()) await refreshRun();
        })}
      />
      <ProviderHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => act(async (isCurrent) => {
          const requestRunId = run.id;
          await api.resumeRun(requestRunId);
          if (isCurrent()) await refreshRun();
        })}
        onCancel={() => cancelRun()}
        onStop={() => act(async (isCurrent) => {
          if (!canSteer || run.id !== id || !run.can_stop_at_provider_hold) return;
          const requestRunId = run.id;
          const completed = new Set(run.milestones_completed ?? []);
          const ceiling = (run.milestones ?? []).filter((m) => completed.has(m.id)).length;
          await api.submitRunInput(requestRunId, "scope", String(ceiling));
          if (!isCurrent()) return;
          try {
            await api.resumeRun(requestRunId);
          } catch (e) {
            if (!isCurrent()) return;
            const message = `Scope saved through milestone ${ceiling}; Resume outcome unconfirmed. ${errorMessage(e, "Action failed")}`;
            setActionErr(message);
            try {
              await refreshRun();
            } catch (refreshError) {
              if (isCurrent()) setActionErr(`${message} Current state unavailable. ${errorMessage(refreshError, "Refresh failed")}`);
            }
            return;
          }
          if (isCurrent()) await refreshRun();
        })}
      />
      <CredentialSwitchHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        refusal={switchRefusal?.runId === run.id ? switchRefusal.message : ""}
        onResume={() => act(async (isCurrent) => {
          const requestRunId = run.id;
          const wasSettling = credentialSwitchHold(run) === "settling";
          setSwitchRefusal(null);
          try {
            await api.resumeRun(requestRunId);
          } catch (e) {
            // Issue #3181: the server refuses Resume on a settling hold (409) while the worker
            // is live and finishing. Word it in the panel beside Resume, not the page banner,
            // and refetch: the hold may have moved on to unsettled meanwhile. Only a Resume
            // clicked on a settling hold is that refusal; any other 409 (an unsettled hold that
            // is no longer paused, say) is ordinary feedback for the page banner.
            if (!(wasSettling && e instanceof ApiError && e.status === 409)) throw e;
            if (!isCurrent()) return;
            setSwitchRefusal({ runId: requestRunId, message: errorMessage(e, "Resume refused") });
            await refreshRun();
            return;
          }
          if (isCurrent()) await refreshRun();
        })}
        onCancel={() => cancelRun()}
      />
      <BaseAttestationHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy} onCancel={() => cancelRun()} />
      <RepoAgentSourceHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => { void act(async (isCurrent) => {
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        }); }}
        onCancel={() => { void cancelRun(); }} />
      <RunOverrideHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => { void act(async (isCurrent) => {
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        }); }}
        onCancel={() => { void cancelRun(); }} />
      <ProviderNotGrantedHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => { void act(async (isCurrent) => {
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        }); }}
        onCancel={() => { void cancelRun(); }} />
      <RunEnvHistoryHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => { void act(async (isCurrent) => {
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        }); }}
        onCancel={() => { void cancelRun(); }} />
      <PhaseSwitchHoldPanel run={run} ownerProof={canSteer && run.id === id} busy={busy}
        onResume={() => { void act(async (isCurrent) => {
          await api.resumeRun(run.id);
          if (isCurrent()) await refreshRun();
        }); }}
        onCancel={() => { void cancelRun(); }} />
      <PausedPanel
        run={run}
        origin={pauseOrigin(run, messages, pauseOriginReady)}
        busy={busy}
        canSteer={canSteer}
        onResume={() =>
          act(async (isCurrent) => {
            await api.resumeRun(run.id);
            if (isCurrent()) await refreshRun();
          })
        }
        onStop={() => cancelRun()}
        onExtend={(seconds) => act(() => submit("extend", String(seconds)))}
      />


      <NearTimeoutPanel
        run={run}
        busy={busy}
        canSteer={canSteer}
        onExtend={(seconds) => act(() => submit("extend", String(seconds)))}
        onStop={() => cancelRun()}
      />


      <PoolWaitPanel run={run} canSteer={canSteer} onResumed={refreshRun} />
      <ForgeOriginStatus cooldown={run.forge_origin_cooldown} />
      <RecoveryWaitPanel
        run={run}
        ownerProof={canSteer && confirmedOwner === true}
        busy={busy}
        onResume={() => { void resumeWorkerHold(); }}
        onCancel={() => { void cancelRun(); }}
        onSwitched={refreshRun}
      />


{run.status === "limit_wait" && (<>           <LimitWaitPanel
            run={run}
            busy={busy}
            canSteer={canSteer}
            onStop={() => cancelRun()}
            onResume={() => act(async (isCurrent) => {
              const requestRunId = run.id;
              await api.resumeRun(requestRunId);
              if (isCurrent()) await refreshRun();
            })}
            onToggle={(enabled) =>
              act(async () => {
                await api.setRunWaitOnLimit(run.id, enabled);
                // The flag is not a status change, so no WS frame announces it — without
                // this refetch the checkbox would snap back to the stale run on the next
                // render, which reads as the write having failed.
                await refreshRun();
              })
            }
          />
 </>)}
      </>}
      <CompletionStatePanel run={run} />


      {run.status === "completed" && (
        <div className="rounded-xl border border-ok/40 bg-ok/10 p-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <p className="text-sm font-semibold text-ok">Run completed</p>
              <RunCompletedLine run={run} duration={duration} mrState={mrState} />
            </div>
            {mrUrl ? (
              <a href={mrUrl} target="_blank" rel="noreferrer">
                <Button>
                  Open {forgeNounLower(run.forge_type)} {mrRefSymbol(run.forge_type)}
                  {run.mr_iid}
                  {mrChipSuffix(mrState)} <ExternalLinkIcon />
                </Button>
              </a>
            ) : run.mr_iid != null ? (
              <Badge tone={mrState === "closed" ? "neutral" : "ok"} title={mrChipTitle(mrState, run.forge_type)}>
                {mrAbbrev(run.forge_type)}{" "}
                <span className={mrState === "closed" ? "line-through" : undefined}>
                  {mrRefSymbol(run.forge_type)}
                  {run.mr_iid}
                </span>
                {mrChipSuffix(mrState)}
              </Badge>
            ) : (
              // issue #279: a report-only run intentionally opened no MR — explain the
              // empty slot with a neutral chip, the way ci_fix not_code does.
              run.report_only && (
                <Badge
                  tone="neutral"
                  title="This run's deliverable is a report; it intentionally opened no merge request."
                >
                  report only
                </Badge>
              )
            )}
          </div>
        </div>
      )}


      {terminal && run.status !== "completed" && (
        <div
          className={cx(
            "rounded-xl border p-4",
            stopped || rejected ? "border-edge bg-raised/50" : "border-danger/40 bg-danger/10",
          )}
        >
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <p className={cx("text-sm font-semibold", stopped || rejected ? "text-fg" : "text-danger")}>
                Run {stopped ? "stopped" : rejected ? "rejected" : "failed"}
              </p>
              <RunFailureReason run={run} stopped={stopped} />
              <RunStopReason run={run} />
              {duration && <p className="mt-0.5 text-xs text-muted">Ran for {duration}.</p>}
            </div>
            {/* The MR link is the run's whole output; surface it even on a failed or
                stopped run, not just the completed hero (a calm secondary button). */}
            {mrUrl ? (
              <a href={mrUrl} target="_blank" rel="noreferrer">
                <Button variant="secondary">
                  Open {forgeNounLower(run.forge_type)} {mrRefSymbol(run.forge_type)}
                  {run.mr_iid}
                  {mrChipSuffix(mrState)} <ExternalLinkIcon />
                </Button>
              </a>
            ) : (
              run.mr_iid != null && (
                <Badge tone="neutral" title={mrChipTitle(mrState, run.forge_type)}>
                  {mrAbbrev(run.forge_type)}{" "}
                  <span className={mrState === "closed" ? "line-through" : undefined}>
                    {mrRefSymbol(run.forge_type)}
                    {run.mr_iid}
                  </span>
                  {mrChipSuffix(mrState)}
                </Badge>
              )
            )}
          </div>

          {/* PRD #377 M2: a GitHub run whose branch touched .github/workflows/** cannot be
              pushed by the bot's repo-only PAT, so it ends `failed` with the agent's diff
              preserved here. This is VALID work uzi can't auto-land — framed as "here's the
              diff to land as a human PR", NOT a crash. The authoritative next-step text lives
              in failure_reason (rendered above); this block is just the labelled diff.

              preserved_patch is UNTRUSTED worker/model-authored text, rendered as escaped
              plain text through stripUnsafeChars (same footing as report_md/failure_reason),
              never through <Markdown>. */}
          {run.preserved_patch != null && run.preserved_patch.trim() !== "" && (
            <div className="mt-3 space-y-2 border-t border-edge/60 pt-3">
              <p className="text-xs text-muted">
                This change is valid, but uzi&rsquo;s bot token can&rsquo;t push workflow files.
                Here&rsquo;s the diff to land as a human PR:
              </p>
              <pre className="max-h-96 overflow-auto rounded-md bg-raised/60 p-3 font-mono text-xs leading-relaxed text-fg whitespace-pre">
                {stripUnsafeChars(run.preserved_patch)}
              </pre>
            </div>
          )}
        </div>
      )}


      <IssueInputHistory run={run} />

      <RunProgressCard run={run} activity={currentActivity} usage={usage} stage={stage} />

      {/* PRD #88: ALWAYS MOUNTED, empty until a park announces itself — see the note at
          parkAnnounce for why the region cannot live inside QuestionPanel. sr-only
          because the visible panels already carry the message for everyone else. The
          effect fires after mount, so the region exists before its content changes even
          on a page load that arrives at an already-parked run. */}
      <div className="sr-only" role="status" aria-live="polite">
        {resumeAnnounce || parkAnnounce}
      </div>

      {/* PRD #1391 Run B M3d (D13): a finished outcome is held on the run's worker because
          the api could not land it. Surface it near the status so the owner knows why the
          run has not closed and can resolve it — Stop/cancel takes the discard confirmation
          path (cancelRun → the modal below). Self-hides when nothing is held. */}
      {/* PRD #1190: the paused-run panel. Self-hides on every status but `paused`. Resume
          hits the widened /resume-now (api.resumeRun) then refetches; Stop mirrors the
          limit-wait panel's own Stop (a cancel input). */}
      {/* PRD #1732 D14: the credential_disabled hold. Self-hides on every other state. */}
      {/* PRD #1189: the near-timeout panel — modelled on LimitWaitPanel, rendered under the
          header while the near-timeout ("slow") flag is up. It explains what will happen, when,
          and what is already safe, then offers Extend + Stop in one row. Self-hides otherwise. */}
      <RunSummary run={run} />
      {terminal && incidentalSummary?.runId === run.id && incidentalSummary.count > 0 && (
        <Card className="flex flex-wrap items-center justify-between gap-2 p-3 text-sm">
          <span>Incidental findings: {incidentalSummary.count} open</span>
          <Link className="text-brand hover:underline" to={`/findings?run=${encodeURIComponent(run.id)}`}>
            View findings
          </Link>
        </Card>
      )}

      {/* issue #279: a report-only run's deliverable is report_md. Render it right
          under the completed hero, above the retrospective.

          report_md is UNTRUSTED worker/model-authored text. It is DELIBERATELY rendered
          as escaped plain text (React's default + whitespace-pre-wrap), never through
          <Markdown> — the ingest scrub does NOT cover markdown/link injection, exactly as
          review.summary_md is rendered below. If this is ever switched to a markdown/HTML
          renderer, add sanitization first. See lib/safeText.ts. */}
      {run.status === "completed" &&
        run.report_only &&
        run.report_md != null &&
        run.report_md.trim() !== "" && (
          <Card className="space-y-2 p-4">
            <h2 className="text-xs font-semibold uppercase tracking-wider text-faint">Findings</h2>
            {/* Cap a long summary and scroll it, like SeededPlanPanel, so the Activity feed
                below stays reachable without a long page scroll. */}
            <p className="max-h-96 overflow-auto whitespace-pre-wrap text-sm text-muted">
              {stripUnsafeChars(run.report_md)}
            </p>
          </Card>
        )}

      {/* Durable run recovery (PRD #1296 M5, D6/D7). A TOP-LEVEL section, deliberately
          NOT nested in the failed-card conditional above and NOT gated on captures.length:
          the panel fetches its own owner-scoped summary and decides truthfully — from the
          aggregate — whether to render (a real archive, a still-preparing capture, or an
          honest legacy/unavailable note on a finalization-blocked run), rendering nothing
          for an ordinary run. Owner-only: a non-owner's 404 renders nothing. */}
      {/* PRD #1908 M7: a job run's deliverable (origin, inputs, report, findings). Placed
          under the outcome heroes so a finished job reads outcome, then result. Renders
          nothing for every other kind. */}
      <JobResultPanel run={run} />

      {(!(forgeHeld || diskHeld || workerExhausted || memoryHeld || retainedRecovery) || canSteer) && <RecoveryArchivesPanel run={run} />}

      {/* Checkpoint salvage (PRD #1867): the bounded archive copy of a failed run's last
          published checkpoint at refs/uzi-salvage/<run-id>. Renders only for a failed run
          whose detail read carries a salvage_state; nothing otherwise. */}
      <SalvagePanel run={run} />
      <HeldPublicationPanel run={run} />

      {/* Run retrospective (PRD #46 M4): the LLM judge's verdict + recommendations,
          shown once a run is finished. The panel fetches its own review and owns the
          re-run action; it renders nothing for a non-terminal or ineligible run. */}
      {terminal && <JudgePanel run={run} />}

      {run.status !== "awaiting_approval" && <PlanCrossCheck run={run} />}
      {run.kind === "cross_check" && <CheckerActivitySummary run={run} messages={messages} />}
      {confirmedOwner === true && <CodeCrossCheck run={run} />}

      {/* PRD #209 M5: a SEEDED run's plan. It never enters awaiting_approval, so the
          PlanPanel above never renders and run.plan_md has no home on the page. This is
          the read-only surface for it, shown in every state (queued through terminal).
          Gated on plan_source alone: it is "seeded" ONLY for a seeded run and never
          overlaps the gate — M1 flips plan_source back to 'agent' in the same UPDATE that
          rewrites plan_md if a seeded run ever fell through to awaiting_approval (the D8
          safety fix), so the two panels are disjoint by construction, not by a status
          guard bolted on here. */}
      {run.plan_source === "seeded" && <SeededPlanPanel run={run} />}
      {run.plan_source !== "seeded" &&
        run.status !== "awaiting_approval" &&
        typeof run.plan_md === "string" &&
        run.plan_md.trim() !== "" && (
          <FullPlanPanel key={run.id} plan={run.plan_md} messages={messages} />
        )}

      {/* PRD #88: the clarification park. Gated on BOTH the status and a derived open
          question: the status alone would render a composer with nothing to answer in
          the window before the `question` message replays (the worker flushes it first,
          but a reconnecting client can read the status back first), and the question
          alone would keep offering a composer after the run resumed. */}
      {/* Read-only record of which agents the run used, once a selection is made
          (at the gate or by an autopilot default). Shown for a live/terminal run;
          the picker above owns the awaiting_approval state. PRD #37 Decision 3(b). */}
      {run.status !== "awaiting_approval" && run.agent_source && (
        <AgentRosterSummary run={run} />
      )}
      {(usage.hasLiveTokens || usage.hasConfirmed || hasSideUsage(usage)) && (
        <Card className="p-4" >
          <div id="run-full-usage" />
          {/* PRD #1429 M4b (D7): the server-truthed per-run cost_status, distinct from
              the client-derived `usage` above — "" on a pre-M1 run reads defensively
              as cost-unavailable inside the panel, never as a complete $0. */}
          <RunUsagePanel usage={usage} costStatus={run.usage?.cost_status ?? ""} harness={run.harness} provider={!!run.provider_id} />
        </Card>
      )}

      {/* Issue #2014: the estimated tail of an interrupted session, its own block apart from the
          metered total. Not gated on the message-derived usage above: an interrupted run may
          have no result frame at all. Self-hides for the all-zero complete tail. */}
      <RunUsageTailBlock tail={run.usage_estimated_tail} />

      <Card className="p-4">
        <ActivityFeed
          messages={messages}
          run={run}
          runningLive={run.status === "running"}
          connected={connected}
          terminal={terminal}
          phaseUsageBySeq={usage.phaseUsageBySeq}
          onFindingMutation={refreshIncidentalSummary}
          // `?? null` tells ActivityFeed "the parent already derived; do not re-derive"
          // (PRD #516 / issue #553): null distinguishes "no reading" from "not computed".
          leadContext={usage.leadContext ?? null}
        />
      </Card>

      {/* Steer queue + composer (PRD #95). Rendered UNCONDITIONALLY — including for a
          terminal run — so the queue survives the run finishing (Decision 7/B1); the card
          gates the composer on !terminal internally. Its inputs are lifted into
          useRunStream, not held here or in the composer. */}
      <SteerQueueCard
        inputs={inputs}
        terminal={terminal}
        status={run.status}
        canSteer={canSteer && !policyBlocked}
        busy={busy}
        onSend={(text) => act(() => submit("follow_up", text))}
        run={run}
      />

      {/* PRD #1391 Run B M3d (D13): the discard-held-outcome confirmation. Opened when a
          cancel is refused with the typed 409 (cancelRun), so it covers EVERY cancel entry
          point at once. Confirm retries the cancel with discardPendingOutcome true; closing
          leaves the run untouched. */}
      {confirmDiscardOutcome && (
        <Modal
          label="Discard the held outcome?"
          onClose={closeDiscardModal}
          closeOnBackdrop={!busy}
        >
          <div className="my-8 w-full max-w-md overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
            <div className="border-b border-edge px-5 py-4">
              <h2 className="text-base font-semibold">Discard the held outcome?</h2>
            </div>
            <div className="space-y-3 px-5 py-5 text-sm text-muted">
              <p>
                {policyBlocked ? "Cancelling discards the retained policy report and cancels the run. This cannot be undone." : "This run finished on its worker, but its result never reached uzi. Discarding it cancels the run and throws that finished result away — this can’t be undone."}
              </p>
              {run.outcome_pending && (
                <p className="text-xs">
                  {policyPending ? "Policy report delivery is pending; the server has not confirmed a policy hold." : <>Held because {outcomePendingReasonLabel(run.outcome_pending.reason)}.</>}
                </p>
              )}
              {/* The confirmed retry's failure surfaces HERE, not on the page banner behind the
                  overlay. The modal stays open so the owner sees why and can retry or back out. */}
              {discardOutcomeErr && <p className="text-xs text-danger">{discardOutcomeErr}</p>}
            </div>
            <div className="flex items-center justify-end gap-2 border-t border-edge bg-ink/40 inset-panel px-5 py-3.5">
              <Button variant="ghost" size="sm" disabled={busy} onClick={closeDiscardModal}>
                Keep waiting
              </Button>
              <Button
                variant="dangerSolid"
                size="sm"
                disabled={busy || (ownerDecisionHold && !canSteer)}
                onClick={() => cancelRun(true)}
              >
                {busy ? "Discarding…" : "Discard and cancel"}
              </Button>
            </div>
          </div>
        </Modal>
      )}
    </div>
  );
}

// AgentRosterSummary: the read-only record of the locked-in selection, shown once
// a run is past the gate (PRD #37 Decision 3b). For a repo-source run it says so
// plainly, so a reader knows the internal review loop was repo-authored. Repo
// names/descriptions render as plain JSX text, never <Markdown>.
//
// PRD #209 M5: a SEEDED run carries agent_source="repo" from creation, so this card
// mounts immediately — but repo_agents stays null until the worker's post-checkout
// report lands the clone's roster. Rendering the definitive "used the repository's
// own agents" claim over an empty chip list would assert a roster the run does not
// yet have. So a SEEDED repo-source run with an empty roster shows a "roster pending"
// state instead. Keyed on plan_source==="seeded" (not on roster-emptiness alone): a
// normal repo-source run reports repo_agents before agent_source is even set, so its
// roster is never empty here — but keying on the seeded signal directly is more robust
// than inferring it from an empty roster, which has edges (e.g. a repo that reports []).
/**
 * The run header's title line. Extracted and exported for the same reason PlanPanel,
 * AgentRosterSummary and JudgePanel are: `RunView` itself needs routing, a live stream and
 * a dozen API mocks to mount, so an assertion about the heading could not otherwise be
 * written — and this line was the one #124 render site in the batch with no test at all
 * (dropping its strip left all 42 cases green).
 *
 * `issue_title` is the FORGE issue title: writable by anyone who can open an issue on the
 * target repo, so it is untrusted free text on the same footing as judge output. Display
 * only — nothing here is posted back or used as a key.
 */
/**
 * The completed-run hero's detail line. Exported for the same reason RunHeading is: `RunView`
 * needs routing, a live stream and a dozen API mocks to mount, so `run.branch` could not
 * otherwise be asserted — and an unverified strip is what this batch keeps finding.
 *
 * `run.branch` is WORKER-supplied and ingest stores it as `stripNULParam(req.Branch)` — NUL
 * only, no Cc/Cf — so it has the same profile as every other field this batch closed.
 */
/**
 * The failed/stopped hero's reason line, extracted so it can be asserted at all — it renders
 * in a different `RunView` branch from HealthFlag, so no single fixture reaches both.
 *
 * Issue #124, TEXT channel. `failure_reason` is worker-supplied, ingest is `stripNUL` +
 * truncate (`sanitizeFailureReason`), and `service.go` writes `err.Error()` straight in — so
 * a hostile repo can shape the error an agent fails with. This is the LARGER of the two
 * surfaces that carry it: a paragraph of body text, versus a tooltip you have to hover.
 */
export function RunFailureReason({ run, stopped }: { run: Run; stopped?: boolean }) {
  if (!run.failure_reason) return null;
  return (
    <p className={cx("mt-0.5 text-xs", stopped || isRejectedRun(run.status, run.fail_origin) ? "text-muted" : "text-danger/80")}>
      {stripUnsafeChars(run.failure_reason)}
    </p>
  );
}

/**
 * Optional operator cancel reason or server-composed stop diagnostics, shown in the
 * stopped/failed hero beside failure_reason. The owner/admin-scoped DTO keeps this private;
 * branch_moved diagnostics explain the proved advance and superseding tip. Untrusted text,
 * same channel as failure_reason — through stripUnsafeChars. Renders nothing when unset.
 */
export function RunStopReason({ run }: { run: Run }) {
  if (!run.stop_reason) return null;
  return (
    <p className="mt-0.5 text-xs text-muted">
      Reason: {stripUnsafeChars(run.stop_reason)}
    </p>
  );
}

export function RunCompletedLine({
  run,
  duration,
  mrState,
}: {
  run: Run;
  duration?: string | null;
  mrState?: string | null;
}) {
  return (
    <p className="mt-0.5 text-xs text-muted">
      {duration && <>Ran for {duration}. </>}
      {/* issue #279: a report-only run has no branch and no MR — name the deliverable so the
          hero is not a silently-empty "Run completed". It is mutually exclusive with the
          branch/MR clause (a report_only completion pushes neither), so this branch guards
          against a contradictory "Branch … Report only" line, and only promises "findings
          below" when there is actually a report_md to render below. */}
      {run.kind === "job" ? (
        // PRD #1908: a job pushes no branch and opens no merge request; its deliverable is
        // the result panel below.
        run.job?.result ? "Report and findings below." : null
      ) : run.report_only ? (
        <>
          Report only — no merge request
          {run.report_md != null && run.report_md.trim() !== "" ? "; findings below" : ""}.
        </>
      ) : (
        run.branch && (
          <>
            Branch <code className="rounded bg-raised px-1 py-0.5 text-fg">{stripUnsafeChars(run.branch)}</code>
            {run.mr_iid != null &&
              ` — ${forgeNounLower(run.forge_type)} ${mrState === "merged" ? "merged" : mrState === "closed" ? "closed" : "opened"}.`}
            {/* issue #150: the run's declared PRD-completion move. WORKER-DECLARED untrusted
                text, so it goes through stripUnsafeChars exactly like run.branch above. */}
            {run.prd_done_path && (
              <>
                {" · "}PRD moved to{" "}
                <code className="rounded bg-raised px-1 py-0.5 text-fg">{stripUnsafeChars(run.prd_done_path)}</code>
              </>
            )}
          </>
        )
      )}
    </p>
  );
}

export function RunHeading({ run }: { run: Run }) {
  return (
    <div className="flex flex-wrap items-center gap-x-2">
      {/* `text-fg` so the title consumes --fg: on Shadow's dark live header band the
          [data-live] remap sets --fg to ember-light (this h1 would otherwise inherit
          the light-theme dark page color and vanish, ~1.07:1). No visual change off
          the live band — text-fg is the normal foreground everywhere else. */}
      <h1 className="truncate text-xl font-semibold tracking-tight text-fg">{stripUnsafeChars(run.issue_title)}</h1>
      <RunIssueRef
        issueIid={run.issue_iid}
        issueKey={run.issue_key}
        issueWebUrl={run.issue_web_url}
        kind={run.kind}
        forgeType={run.forge_type}
        className="text-sm text-faint"
      />
    </div>
  );
}

export function AgentRosterSummary({ run }: { run: Run }) {
  const excluded = new Set(run.agent_exclusions ?? []);
  const roster = run.agent_source === "repo" ? (run.repo_agents ?? []) : (run.own_agents ?? []);
  // own_agents now carries the own-source roster on the detail read, so this lists
  // the actual agent names for either source (M4-fix) instead of nothing for own.
  const repoFolder = repoAgentFolder(run.repo_agents);
  const included = roster.filter((a) => !excluded.has(a.name)).map((a) => a.name);
  // PRD #209 M5: a seeded run whose repo roster has not been reported yet (before its
  // post-checkout report). Keyed on the seeded signal directly. Only the repo branch can
  // be pending — an own-source run with no templates is a legitimate lead-only run, not a
  // missing roster, so it keeps its definitive copy.
  const repoRosterPending =
    run.plan_source === "seeded" && run.agent_source === "repo" && roster.length === 0;
  const request = agentSourceRequestLine(run);
  return (
    <Card className="space-y-2 p-4">
      <h2 className="text-xs font-semibold uppercase tracking-wider text-faint">
        {repoRosterPending ? "Agents" : "Agents used"}
      </h2>
      {repoRosterPending ? (
        <p className="text-sm text-muted">
          This run uses the repository's own agents from{" "}
          <code className="rounded bg-raised px-1.5 py-0.5 font-mono text-xs text-fg">.claude/agents/</code> or{" "}
          <code className="rounded bg-raised px-1.5 py-0.5 font-mono text-xs text-fg">.codex/agents/</code>. The
          roster appears here once the worker checks out the repository.
        </p>
      ) : run.agent_source === "repo" ? (
        <p className="text-sm text-muted">
          This run used the repository's own agents from{" "}
          <code className="rounded bg-raised px-1.5 py-0.5 font-mono text-xs text-fg">{repoFolder}/</code> — its
          internal review was performed by repo-authored agents, not uzi's built-in reviewer.
        </p>
      ) : (
        <p className="text-sm text-muted">This run used your uzi agent templates.</p>
      )}
      {included.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {included.map((name) => (
            <span
              key={name}
              className="rounded-full border border-edge-strong bg-raised px-2.5 py-[3px] font-mono text-[11.5px] text-fg"
            >
              {name}
            </span>
          ))}
        </div>
      )}
      {excluded.size > 0 && <p className="text-xs text-faint">Excluded: {[...excluded].join(", ")}</p>}
      {request && <p className="text-xs text-faint">{request}</p>}
      {run.repo_agent_source_commit && (
        <p className="text-xs text-faint">
          Repo agents read at default-branch revision{" "}
          <code title={run.repo_agent_source_commit} className="font-mono">
            {run.repo_agent_source_commit.slice(0, 12)}
          </code>
        </p>
      )}
    </Card>
  );
}

const AGENT_SOURCE_RUN_LABELS: Record<AgentSource, string> = { own: "my templates", repo: "repo agents" };

function agentSourceRequestLine(
  run: Pick<Run, "agent_source" | "agent_source_requested" | "agent_source_requested_basis" | "plan_agent_source">,
): string | null {
  const requested = run.agent_source_requested;
  if (!requested || !run.agent_source) return null;
  const basis = run.agent_source_requested_basis === "repo_default" ? "repo default" : "this run";
  const planned = run.plan_agent_source;
  const parts: string[] = [];
  if (planned === requested) {
    parts.push(`Planned with: ${AGENT_SOURCE_RUN_LABELS[planned]} (${basis})`);
  } else {
    parts.push(`Requested: ${AGENT_SOURCE_RUN_LABELS[requested]} (${basis})`);
    parts.push(`Planned with: ${planned ? AGENT_SOURCE_RUN_LABELS[planned] : "—"}`);
  }
  const outcome = run.agent_source === requested ? "as requested" : "changed at approval";
  parts.push(`Implemented with: ${AGENT_SOURCE_RUN_LABELS[run.agent_source]} (${outcome})`);
  return parts.join(" · ");
}
