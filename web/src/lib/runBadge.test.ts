import { describe, it, expect } from "vitest";
import {
  activeRunInHistory,
  canOpenRunView,
  effectiveRunStatus,
  formatElapsed,
  hasActiveRun,
  healthBadge,
  healthHint,
  isAccountCooldownWaiting,
  PUBLICATION_WITHHELD_HINT,
  codexAdmissionText,
  healthFlagLabel,
  isAwaitingApproval,
  isAwaitingFollowup,
  isAwaitingInput,
  isHealthFlaggableStatus,
  isNonCompletionHold,
  completionPanelEarlyReturn,
  completionPanelHeld,
  historyShowsParkLabel,
  offersOwnerActionsLink,
  NON_COMPLETION_HOLDS,
  isOwnerResumableHold,
  isMaintenanceQueued,
  isReserveQueued,
  reserveQueueText,
  maintenanceQueueText,
  isPlanningRun,
  isRevisingRun,
  isStoppedRun,
  isRejectedRun,
  milestoneBadge,
  milestoneBadgeText,
  mrChipState,
  mrChipSuffix,
  mrChipTitle,
  needsHumanAttention,
  parkLabel,
  priorityBadge,
  retryHint,
  runBadge,
  runStatusTone,
  queuedBlockerPrecedesCodexAdmission,
  shouldShowHealthFlag,
} from "./runBadge";
import boundFixture from "../../../fixtures/api-contract/run.custody_run_hold_bound.json";
import withheldFixture from "../../../fixtures/api-contract/run.checkpoint_publication_withheld.json";
import { RUN_STATUS_TONES } from "../components/ui";
import holdPresentation from "../../../fixtures/hold-reasons/presentation.json";
import { credentialSwitchHold } from "./credentialSwitchHold";
import { isTerminalRun, TERMINAL_RUN_STATUSES } from "./runStatus";
import type { LatestRun, Run, RunStatus, StopKind } from "./api";

it("preserves manual health attribution in a sanitized cell title without changing failure text", () => {
  const reason = "waiting for workers cordoned (manual): Ada\u001b[31m\u001b[0m (uuid) 2026-10-21T12:00:00Z\n\t\u001b]0;hidden\u0007<b>disk</b>\u202e 🚀";
  const flagged = run({ status: "queued", health: "waiting_worker", health_reason: reason });
  const b = healthBadge(flagged, 0);
  expect(b?.kind === "badge" && b.title).toBe(
    "waiting for workers cordoned (manual): Ada (uuid) 2026-10-21T12:00:00Z<b>disk</b> 🚀",
  );
  const card = runBadge(flagged, 0);
  expect(card.kind === "badge" && card.title).toBe(b?.kind === "badge" && b.title);
  const failure = runBadge(run({ status: "failed", failure_reason: "first\n\tsecond" }), 0);
  expect(failure.kind === "badge" && failure.title).toBe("first\n\tsecond");
  const hostile = healthBadge({ ...flagged, health_reason: {} as string }, 0);
  expect(hostile?.kind === "badge" && hostile.title).toBeUndefined();
});

it.each(["", "checking", "reworking", "blocked"] as const)("policy hold overrides retained completion %s without a retry promise", completion_phase => {
  const r = { ...run({ status: "paused", hold_reason: "codex_policy_hold" }), completion_phase };
  expect(effectiveRunStatus(r)).toBe("codex_policy_hold");
  expect(parkLabel(r)).toBe("Codex policy hold");
  expect(runBadge(r, 0)).toMatchObject({ kind: "badge", label: "Codex policy hold", tone: "warning", pulse: false });
  expect(runStatusTone("codex_policy_hold", null)).toBe("warning");
  expect(needsHumanAttention("codex_policy_hold")).toBe(true);
  const badge = runBadge(r, 0);
  expect(badge.kind === "badge" && badge.title).toContain("choose how to continue, or Cancel. Stop is not available for a policy hold");
  expect(badge.kind === "badge" && badge.title).not.toMatch(/retr|automatic/i);
});
it.each(["queued", "running", "completed", "failed", "cancelled"] as const)("old policy marker does not overlay %s", status => {
  expect(effectiveRunStatus(run({ status, hold_reason: "codex_policy_hold" }))).toBe(status);
});

it("provider hold badge uses projection hold reason without a retry promise", () => {
  const badge = runBadge(run({ status: "paused", hold_reason: "provider_unavailable" }), 0);
  expect(badge).toMatchObject({ label: "provider unavailable: owner hold", tone: "warning", pulse: false });
  expect(runStatusTone("provider_unavailable", null)).toBe("warning");
  expect(needsHumanAttention("provider_unavailable")).toBe(true);
  expect(needsHumanAttention("provider_outage")).toBe(false);
  expect(badge.kind === "badge" && badge.title).toContain("waits for its owner");
});
it.each([
  ["credential_switch_settling", "settling", "settling: token switch", /finishing its own operations for this run\. Resume may be refused until the worker finishes its own operations; then try again, or Cancel the run\./],
  ["credential_switch_unsettled", "unsettled", "held: token switch", /could not be proven stopped/],
] as const)("issue #3181 token-switch hold %s renders as its own owner-attention park", (hold, kind, label, title) => {
  const r = run({ status: "paused", hold_reason: hold });
  expect(credentialSwitchHold(r)).toBe(kind);
  expect(effectiveRunStatus(r)).toBe(hold);
  const badge = runBadge(r, 0);
  expect(badge).toMatchObject({ kind: "badge", label, tone: "warning", pulse: false });
  expect(badge.kind === "badge" && badge.title).toMatch(title);
  expect(runStatusTone(hold, null)).toBe("warning");
  expect(needsHumanAttention(hold)).toBe(true);
});
it("token-switch hold reasons overlay only a paused run", () => {
  for (const status of ["queued", "running", "recovery_wait"] as const) {
    const r = run({ status, hold_reason: "credential_switch_settling" });
    expect(credentialSwitchHold(r)).toBeNull();
    expect(effectiveRunStatus(r)).toBe(status);
  }
  expect(credentialSwitchHold(run({ status: "paused", hold_reason: null }))).toBeNull();
  expect(effectiveRunStatus(run({ status: "paused", hold_reason: null }))).toBe("paused");
});
it("base attestation hold badge is a warning owner hold, not a generic pause (issue #3194)", () => {
  const badge = runBadge(run({ status: "paused", hold_reason: "base_attestation_missing" }), 0);
  expect(badge).toMatchObject({ label: "base unverified: owner hold", tone: "warning", pulse: false });
  expect(effectiveRunStatus({ status: "paused", hold_reason: "base_attestation_missing" })).toBe("base_attestation_missing");
  expect(effectiveRunStatus({ status: "queued", hold_reason: "base_attestation_missing" })).toBe("queued");
  expect(runStatusTone("base_attestation_missing", null)).toBe("warning");
  expect(needsHumanAttention("base_attestation_missing")).toBe(true);
});
it("provider recovery badge only names provider when cause is available", () => {
  expect(runBadge({ ...run({ status: "recovery_wait" }), recovery_wait_cause: "provider_outage" }, 0))
    .toMatchObject({ label: "waiting for provider", pulse: false });
  expect(runBadge(run({ status: "recovery_wait" }), 0)).toMatchObject({ label: "recovery wait" });
});

it("iteration hold overrides completion phases and requests owner attention", () => {
  const held = { ...run({ status: "paused", hold_reason: "iteration_budget_exhausted" }), completion_phase: "blocked" as const };
  expect(effectiveRunStatus(held)).toBe("iteration_budget_exhausted");
  expect(parkLabel(held)).toBe("Iteration limit reached");
  expect(runBadge(held, 0)).toMatchObject({
    kind: "badge", label: "Iteration limit reached", tone: "warning", pulse: false,
  });
  expect(needsHumanAttention(effectiveRunStatus(held))).toBe(true);
  expect(runStatusTone(effectiveRunStatus(held), null)).toBe("warning");
  expect(effectiveRunStatus({ ...held, status: "completed", completion_phase: "" })).toBe("completed");
});

// run builds a LatestRun with sane defaults, overridable per test.
function run(over: Partial<LatestRun> = {}): LatestRun {
  return {
    id: "run-1",
    status: "queued",
    mr_iid: null,
    mr_web_url: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    owner_name: "Robin Diaz",
    worker_name: null,
    is_mine: true,
    run_count: 1,
    created_at: "2026-07-04T12:00:00Z",
    updated_at: "2026-07-04T12:00:00Z",
    ...over,
  };
}

const NOW = Date.parse("2026-07-04T12:04:00Z"); // 4m after the default created_at

describe("runBadge taxonomy", () => {
  it("queued → queue 'queued'", () => {
    expect(runBadge(run({ status: "queued" }), NOW)).toEqual({
      kind: "badge",
      label: "queued",
      tone: "queue",
      pulse: false,
    });
  });

  it("claimed → info 'claimed'", () => {
    const b = runBadge(run({ status: "claimed" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "claimed", tone: "info", pulse: false });
  });

  it("running → bare pulsing info badge (elapsed moved to the meta duration token, issue #256 M4)", () => {
    const b = runBadge(run({ status: "running", worker_name: "laptop" }), NOW);
    expect(b).toMatchObject({ kind: "badge", tone: "info", pulse: true });
    if (b.kind === "badge") expect(b.label).toBe("running");
  });

  it("awaiting_approval → amber (warning) badge", () => {
    const b = runBadge(run({ status: "awaiting_approval" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "awaiting approval", tone: "warning" });
  });

  it("failed → rose (danger) badge carrying the failure reason as a tooltip", () => {
    const b = runBadge(run({ status: "failed", failure_reason: "boom" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "failed", tone: "danger", title: "boom" });
  });

  it("cancelled → calm neutral 'stopped', never danger", () => {
    const b = runBadge(run({ status: "cancelled" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "stopped", tone: "neutral" });
  });

  it("failed with a server-stamped stop_kind → 'stopped', never danger", () => {
    const b = runBadge(run({ status: "failed", stop_kind: "cancelled" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "stopped", tone: "neutral" });
    // A live-poller plan reject carrying the user's VERBATIM reason: the string
    // heuristic could never catch this, stop_kind does (PRD #33 success criterion 1).
    const r = runBadge(
      run({ status: "failed", stop_kind: "plan_rejected", failure_reason: "this is the wrong approach entirely" }),
      NOW,
    );
    expect(r).toMatchObject({ kind: "badge", label: "stopped", tone: "neutral" });
  });

  it("completed with an MR → MR chip carrying the derived state (open by default)", () => {
    expect(runBadge(run({ status: "completed", mr_iid: 42 }), NOW)).toEqual({
      kind: "mr",
      mrIid: 42,
      mrState: "open",
    });
  });

  it("completed with a merged MR → MR chip carrying mrState 'merged'", () => {
    expect(runBadge(run({ status: "completed", mr_iid: 42, mr_state: "merged" }), NOW)).toEqual({
      kind: "mr",
      mrIid: 42,
      mrState: "merged",
    });
  });

  it("completed without an MR → plain ok 'completed' badge (never invisible)", () => {
    const b = runBadge(run({ status: "completed", mr_iid: null }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "completed", tone: "ok" });
  });

  // Decision 4 guards: a stop_kind stamped at verdict enqueue must not hijack a run
  // that is still running or that raced to completion.
  it("stamped stop_kind but still running → renders by status, not 'stopped'", () => {
    const b = runBadge(run({ status: "running", stop_kind: "cancelled" }), NOW);
    expect(b).toMatchObject({ kind: "badge", tone: "info", pulse: true });
    if (b.kind === "badge") expect(b.label).toBe("running");
  });

  it("stamped stop_kind but completed with an MR → MR chip (reject-then-approve race)", () => {
    expect(runBadge(run({ status: "completed", stop_kind: "plan_rejected", mr_iid: 42 }), NOW)).toEqual({
      kind: "mr",
      mrIid: 42,
      mrState: "open",
    });
  });

  // PRD #35. Note what this replaces: before the explicit arm, `limit_wait` fell to
  // runBadge's `default:` and rendered as a NEUTRAL GREY pill reading "limit wait" —
  // legible, and wrong twice over, since a parked run is neither idle nor
  // indistinguishable from a stopped one.
  it("limit_wait → warn 'limit wait', with a title that explains the wait", () => {
    const b = runBadge(run({ status: "limit_wait" }), NOW);
    expect(b).toMatchObject({ kind: "badge", label: "limit wait", tone: "warning", pulse: false });
    if (b.kind === "badge") expect(b.title).toMatch(/resumes on its own/i);
  });

  it("🔴 limit_wait's badge is STATIC — no countdown, no elapsed, on any input", () => {
    // The board's LatestRun projection carries neither retry_not_before nor
    // limit_resets_at, so there is nothing here to count down from. This is the test
    // that fails if someone widens LatestRun to put a countdown on the card — which
    // would also force a Board.tsx prop change, the one thing PRD #35's web work is
    // not allowed to do while PRD #102 rewrites that file.
    const early = runBadge(run({ status: "limit_wait", created_at: "2026-07-04T11:00:00Z" }), NOW);
    const late = runBadge(run({ status: "limit_wait", created_at: "2026-07-04T11:59:00Z" }), NOW);
    expect(early).toEqual(late);
    if (early.kind === "badge") expect(early.label).toBe("limit wait");
  });

  it("🔴 a parked run carrying a stale health flag renders 'limit wait', NOT '⚠ stalled'", () => {
    // The belt to the server's braces. The server clears health on park entry — it
    // has to, because its health detector's allowlist never revisits a parked run, so
    // a flag live at park time would freeze for days. This asserts the web does not
    // depend on that having worked: `limit_wait` is absent from
    // HEALTH_FLAGGABLE_STATUSES, so healthBadge returns null and the status wins.
    //
    // Getting this backwards is the concrete failure the design names: a run behaving
    // exactly as designed, sitting on the board under a red-flag "stalled" chip.
    const b = runBadge(
      run({ status: "limit_wait", health: "stalled", health_since: "2026-07-04T11:59:00Z" }),
      NOW,
    );
    expect(b).toMatchObject({ kind: "badge", label: "limit wait", tone: "warning" });
    expect(isHealthFlaggableStatus("limit_wait")).toBe(false);
    expect(shouldShowHealthFlag("stalled", "limit_wait")).toBe(false);
  });

  // Issue #754. Like limit_wait, pool_wait would otherwise fall to the `default:` arm
  // and render as a neutral grey "pool wait" pill — wrong for a non-terminal hold.
  it("pool_wait → warn 'waiting for pool', with a title that explains the wait", () => {
    const b = runBadge(run({ status: "pool_wait" }), NOW);
    expect(b).toMatchObject({
      kind: "badge",
      label: "waiting for pool",
      tone: "warning",
      pulse: false,
    });
    // NOT a usage-limit park: the title must speak of a pooled token, not a reset window.
    if (b.kind === "badge") {
      expect(b.title).toMatch(/pooled/i);
      expect(b.title).not.toMatch(/window reopens/i);
    }
  });

  it("🔴 pool_wait's badge is STATIC — no countdown, no elapsed, on any input", () => {
    // A pool hold has no reset window at all, so there is nothing to count down from.
    const early = runBadge(run({ status: "pool_wait", created_at: "2026-07-04T11:00:00Z" }), NOW);
    const late = runBadge(run({ status: "pool_wait", created_at: "2026-07-04T11:59:00Z" }), NOW);
    expect(early).toEqual(late);
    if (early.kind === "badge") expect(early.label).toBe("waiting for pool");
  });

  it("cause-less board recovery directs readers to run details without an automatic promise", () => {
    const badge = runBadge(run({ status: "recovery_wait" }), NOW);
    expect(badge).toMatchObject({
      kind: "badge", label: "recovery wait", tone: "warning", pulse: false,
      title: "Recovery is on hold. Open the run page for details and available actions.",
    });
  });

  it.each([0, 3])("worker exhaustion tooltip includes configured limit %s and charged counts", (limit) => {
    const recovery: Run["worker_recovery"] = {
      episode: 2, automatic_requeue_limit: limit, episode_used: limit, episode_remaining: 0, evidence: null,
    };
    const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "worker_requeue_exhausted",
      worker_recovery: recovery, requeue_count: 8 };
    const badge = runBadge(input, NOW);
    expect(badge).toMatchObject({ kind: "badge", label: "recovery needs decision", pulse: false });
    if (badge.kind !== "badge") throw new Error("Expected recovery badge");
    expect(badge.title).toContain(`Automatic recovery limit: ${limit}. Used: ${limit}. Remaining: 0.`);
    expect(badge.title).toContain("Lifetime automatic requeues: 8.");
    expect(badge.title).toContain("Only the run owner can resume or cancel");
    expect(runBadge(input, NOW + 3600000)).toEqual(badge);
  });

  it("worker exhaustion tooltip leaves absent metadata unknown", () => {
    const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "worker_requeue_exhausted" };
    const badge = runBadge(input, NOW);
    if (badge.kind !== "badge") throw new Error("Expected recovery badge");
    expect(badge.title).toContain("Automatic recovery limit, used and remaining: unknown.");
    expect(badge.title).toContain("Lifetime automatic requeues: unknown.");
  });

  // Issue #1197. Like the sibling parks, recovery_wait would otherwise fall to the
  // `default:` arm and render as a neutral grey "recovery wait" pill — wrong for a
  // non-terminal recovery hold.
  it("recovery_wait → warn 'recovery wait', with a title directing readers to details", () => {
    const b = runBadge(run({ status: "recovery_wait" }), NOW);
    expect(b).toMatchObject({
      kind: "badge",
      label: "recovery wait",
      tone: "warning",
      pulse: false,
    });
    // Cause-less board projections cannot determine whether owner action is required.
    if (b.kind === "badge") {
      expect(b.title).toMatch(/Open the run page for details/i);
      expect(b.title).not.toMatch(/resumes automatically/i);
      expect(b.title).not.toMatch(/window reopens/i);
      expect(b.title).not.toMatch(/pooled/i);
    }
  });

  it("🔴 recovery_wait's badge is STATIC — no countdown, no elapsed, on any input", () => {
    // The backoff instant is server-owned and carries no DTO field, so there is nothing
    // here to count down from.
    const early = runBadge(
      run({ status: "recovery_wait", created_at: "2026-07-04T11:00:00Z", updated_at: "2026-07-04T11:55:00Z" }),
      NOW,
    );
    const late = runBadge(
      run({ status: "recovery_wait", created_at: "2026-07-04T11:59:00Z", updated_at: "2026-07-04T12:30:00Z" }),
      NOW + 4 * 60 * 60 * 1000,
    );
    expect(early).toEqual(late);
    if (early.kind === "badge") expect(early.label).toBe("recovery wait");
  });

  it("🔴 recovery_wait is NOT health-flaggable — a parked run never shows '⚠ stalled'", () => {
    // Same reasoning as the limit_wait note in HEALTH_FLAGGABLE_STATUSES: a run backing
    // off to retry is behaving exactly as designed, so the stalled/looping detector must
    // not flag it. Absent from the set ⇒ healthBadge returns null and the status wins.
    expect(isHealthFlaggableStatus("recovery_wait")).toBe(false);
    expect(shouldShowHealthFlag("stalled", "recovery_wait")).toBe(false);
  });
});

// PRD #1190: an ordinary paused run. It falls to its own case (not the default arm, which
// would draw a neutral "paused" indistinguishable from cancelled) — an INFO-toned
// "‖ paused" badge carrying the same glyph StatusPill uses.
describe("paused (PRD #1190)", () => {
  it("paused → info '‖ paused' badge, static (no elapsed)", () => {
    const b = runBadge(run({ status: "paused" }), NOW);
    expect(b.kind).toBe("badge");
    if (b.kind !== "badge") throw new Error("paused must render a badge");
    expect(b.label).toBe("‖ paused");
    expect(b.tone).toBe("info");
    expect(b.pulse).toBe(false);
    expect(b.title).toBe("Paused. Resume it from the run page or with `uzi run resume`.");
    expect(b.title).not.toContain("owner");
  });

  it("its badge is STATIC — identical on any nowMs, like the other holds", () => {
    const early = runBadge(run({ status: "paused", created_at: "2026-07-04T11:00:00Z" }), NOW);
    const late = runBadge(run({ status: "paused", created_at: "2026-07-04T11:59:00Z" }), NOW);
    expect(early).toEqual(late);
  });

  // 🔴 paused is DELIBERATELY ABSENT from HEALTH_FLAGGABLE_STATUSES (like limit_wait): the
  // health detector's signals all describe a running agent, and a paused run does nothing
  // by design, so flagging it would put a false "⚠ stalled" on a run behaving as intended.
  it("is NOT health-flaggable — a paused run never shows a ⚠", () => {
    expect(isHealthFlaggableStatus("paused")).toBe(false);
    expect(shouldShowHealthFlag("stalled", "paused")).toBe(false);
    // A health flag on a paused run must not win over the status badge.
    const b = runBadge(
      run({ status: "paused", health: "stalled", health_since: "2026-07-04T11:59:00Z" }),
      NOW,
    );
    if (b.kind === "badge") expect(b.label).toBe("‖ paused");
  });

  // A non-terminal hold, the web twin of the worker's TERMINAL_RUN_STATUSES 🔴 note.
  it("is NOT terminal (isTerminalRun false, absent from TERMINAL_RUN_STATUSES)", () => {
    expect(isTerminalRun("paused")).toBe(false);
    expect(TERMINAL_RUN_STATUSES).not.toContain("paused");
  });
});

// issue #321 M3. The pre-approval PLANNING phase is wired onto every status surface via
// one effective-status seam. The web TRUSTS the server's is_planning boolean and never
// re-derives it — these pin that trust, and that planning is meaningful only while running.
describe("planning phase (issue #321)", () => {
  it("isPlanningRun: running + is_planning true ⇒ planning", () => {
    expect(isPlanningRun({ status: "running", is_planning: true })).toBe(true);
  });

  it("isPlanningRun: is_planning true but no longer running ⇒ NOT planning", () => {
    // is_planning is only meaningful while running: a completed run carrying a stale
    // true must not read as planning.
    expect(isPlanningRun({ status: "completed", is_planning: true })).toBe(false);
  });

  it("isPlanningRun: running but is_planning false/absent ⇒ NOT planning", () => {
    expect(isPlanningRun({ status: "running", is_planning: false })).toBe(false);
    // Absent (rollout skew) reads as not-planning — the `=== true` guard.
    expect(isPlanningRun({ status: "running" })).toBe(false);
  });

  it("effectiveRunStatus: 'planning' while planning, else the raw status", () => {
    expect(effectiveRunStatus({ status: "running", is_planning: true })).toBe("planning");
    // is_planning true but completed → its raw status, never "planning".
    expect(effectiveRunStatus({ status: "completed", is_planning: true })).toBe("completed");
    expect(effectiveRunStatus({ status: "running", is_planning: false })).toBe("running");
    expect(effectiveRunStatus({ status: "running" })).toBe("running");
  });

  it("runBadge: a running run with is_planning true → pulsing indigo 'planning' badge", () => {
    expect(runBadge(run({ status: "running", is_planning: true }), NOW)).toEqual({
      kind: "badge",
      label: "planning",
      tone: "plan",
      pulse: true,
    });
  });

  it("runBadge: the SAME run without is_planning still reads as 'running' (unchanged)", () => {
    // The planning wiring must not disturb an ordinary running run — is_planning
    // false OR absent both fall through to the existing running badge.
    const off = runBadge(run({ status: "running", is_planning: false }), NOW);
    expect(off).toMatchObject({ kind: "badge", label: "running", tone: "info", pulse: true });
    const absent = runBadge(run({ status: "running" }), NOW);
    expect(absent).toMatchObject({ kind: "badge", label: "running", tone: "info", pulse: true });
  });

  it("runStatusTone maps the effective 'planning' status to the indigo plan tone", () => {
    expect(runStatusTone("planning", null)).toBe("plan");
  });
});

// issue #750. A run re-planning after a revise keeps status === "awaiting_approval"
// server-side, but its derived is_revising flag flips it to the "revising" effective
// status so it drops out of the human-attention grouping while the planner reworks the
// plan. The web TRUSTS the server's is_revising boolean but — because the server does NOT
// status-gate it — combines it with status (isRevisingRun requires awaiting_approval),
// exactly mirroring isPlanningRun's running-guard. These pin that combination.
describe("revising phase (issue #750)", () => {
  it("isRevisingRun: awaiting_approval + is_revising true ⇒ revising", () => {
    expect(isRevisingRun({ status: "awaiting_approval", is_revising: true })).toBe(true);
  });

  it("isRevisingRun: is_revising true but NOT awaiting_approval ⇒ NOT revising", () => {
    // The server flag is not status-gated, so it can linger on a run whose status has
    // moved. A terminal/other status must never read as revising on the strength of it.
    expect(isRevisingRun({ status: "completed", is_revising: true })).toBe(false);
    expect(isRevisingRun({ status: "running", is_revising: true })).toBe(false);
    expect(isRevisingRun({ status: "failed", is_revising: true })).toBe(false);
  });

  it("isRevisingRun: awaiting_approval but is_revising false/absent ⇒ NOT revising", () => {
    expect(isRevisingRun({ status: "awaiting_approval", is_revising: false })).toBe(false);
    // Absent (rollout skew) reads as not-revising — the `=== true` guard.
    expect(isRevisingRun({ status: "awaiting_approval" })).toBe(false);
  });

  it("effectiveRunStatus: 'revising' while revising, else the raw status", () => {
    expect(effectiveRunStatus({ status: "awaiting_approval", is_revising: true })).toBe("revising");
    // is_revising true but not awaiting_approval → its raw status, never "revising".
    expect(effectiveRunStatus({ status: "completed", is_revising: true })).toBe("completed");
    // A plain awaiting_approval run (no revise in flight) stays awaiting_approval.
    expect(effectiveRunStatus({ status: "awaiting_approval", is_revising: false })).toBe("awaiting_approval");
    expect(effectiveRunStatus({ status: "awaiting_approval" })).toBe("awaiting_approval");
  });

  it("planning and revising are mutually exclusive (distinct status guards)", () => {
    // is_planning is only meaningful while running; is_revising only while
    // awaiting_approval. A run cannot be both, so effectiveRunStatus never has to choose.
    expect(effectiveRunStatus({ status: "running", is_planning: true, is_revising: true })).toBe("planning");
    expect(effectiveRunStatus({ status: "awaiting_approval", is_planning: true, is_revising: true })).toBe("revising");
  });

  it("runBadge: a revising run → pulsing info 'revising' badge (not the awaiting warn)", () => {
    expect(runBadge(run({ status: "awaiting_approval", is_revising: true }), NOW)).toEqual({
      kind: "badge",
      label: "revising",
      tone: "info",
      pulse: true,
    });
  });

  it("runBadge: a revising run carrying a health flag still reads 'revising', NOT '⚠ needs approval'", () => {
    // A run mid-revise keeps raw status `awaiting_approval` (so it stays health-flaggable)
    // while is_revising is true. If it ALSO carries a non-ok health flag — the sharp case is
    // `approval_idle`, whose label is literally "needs approval" — the health warn badge would
    // win the short-circuit before the effective-status switch and put "⚠ needs approval" back
    // on a card #750 deliberately calmed. Confirm healthBadge WOULD fire on this exact run
    // (proving the case is real, not vacuous), then that runBadge suppresses it while revising.
    const r = run({
      status: "awaiting_approval",
      is_revising: true,
      health: "approval_idle",
      health_since: "2026-07-04T12:03:00Z",
    });
    expect(healthBadge(r, NOW)).not.toBeNull(); // would fire without the #750 guard
    expect(runBadge(r, NOW)).toEqual({
      kind: "badge",
      label: "revising",
      tone: "info",
      pulse: true,
    });
  });

  it("runBadge: a NON-revising awaiting_approval run with the same health flag STILL shows the health warn", () => {
    // The control: the #750 guard is surgical — it suppresses the health badge only while
    // revising, never disabling health badges for an ordinary awaiting_approval run.
    const r = run({
      status: "awaiting_approval",
      is_revising: false,
      health: "approval_idle",
      health_since: "2026-07-04T12:03:00Z",
    });
    expect(runBadge(r, NOW)).toMatchObject({
      kind: "badge",
      label: "⚠ needs approval · 1m",
      tone: "warning",
      pulse: true,
    });
  });

  it("runBadge: the SAME run without is_revising still reads as 'awaiting approval'", () => {
    // The revising wiring must not disturb an ordinary awaiting_approval run — is_revising
    // false OR absent both fall through to the existing warn-toned awaiting badge.
    const off = runBadge(run({ status: "awaiting_approval", is_revising: false }), NOW);
    expect(off).toMatchObject({ kind: "badge", label: "awaiting approval", tone: "warning" });
    const absent = runBadge(run({ status: "awaiting_approval" }), NOW);
    expect(absent).toMatchObject({ kind: "badge", label: "awaiting approval", tone: "warning" });
  });

  it("runStatusTone maps the effective 'revising' status to the calm info tone", () => {
    expect(runStatusTone("revising", null)).toBe("info");
  });

  it("a revising run is NOT in the human-attention grouping (via effective status)", () => {
    // The board strip, card ring and favicon dot all classify from effectiveRunStatus.
    // isAwaitingApproval / needsHumanAttention on the EFFECTIVE status is what drops a
    // revising run out — the raw status would still read awaiting_approval.
    const revising = { status: "awaiting_approval", is_revising: true };
    expect(isAwaitingApproval(effectiveRunStatus(revising))).toBe(false);
    expect(needsHumanAttention(effectiveRunStatus(revising))).toBe(false);
    // Once the next plan lands (is_revising false), it returns to the grouping.
    const approved = { status: "awaiting_approval", is_revising: false };
    expect(isAwaitingApproval(effectiveRunStatus(approved))).toBe(true);
    expect(needsHumanAttention(effectiveRunStatus(approved))).toBe(true);
  });
});

describe("completion-interlock phase (PRD #1226 M5, D8)", () => {
  it("effectiveRunStatus maps each completion_phase to its pseudo-status", () => {
    // The phase is a SINGLE server-computed field the web renders directly (never
    // re-derives). Each of the three live phases maps to one pseudo-status key.
    expect(effectiveRunStatus({ status: "running", completion_phase: "checking" })).toBe(
      "completion_checking",
    );
    expect(effectiveRunStatus({ status: "running", completion_phase: "reworking" })).toBe(
      "completion_reworking",
    );
    expect(effectiveRunStatus({ status: "paused", completion_phase: "blocked" })).toBe(
      "completion_blocked",
    );
  });

  it("effectiveRunStatus: an empty/absent completion_phase falls through to the raw status", () => {
    // "" is a non-interlocked run (or one not in a live completion state) — it must render
    // exactly as today, and an absent field (api/web rollout skew) reads the same.
    expect(effectiveRunStatus({ status: "running", completion_phase: "" })).toBe("running");
    expect(effectiveRunStatus({ status: "paused", completion_phase: "" })).toBe("paused");
    expect(effectiveRunStatus({ status: "running" })).toBe("running");
  });

  it("completion_phase 'blocked' OVERRIDES the plain 'paused' rendering (precedence)", () => {
    // The load-bearing precedence: a completion-blocked run's REAL status is "paused"
    // (shared with the PRD #1190 owner-pause). Without the completion_phase overlay
    // winning, it would render as the owner "‖ paused" pill. The overlay must win so it
    // reads "Completion blocked".
    expect(effectiveRunStatus({ status: "paused", completion_phase: "blocked" })).toBe(
      "completion_blocked",
    );
    // A genuinely owner-paused run (no completion phase) still renders as "paused".
    expect(effectiveRunStatus({ status: "paused", completion_phase: "" })).toBe("paused");
    expect(effectiveRunStatus({ status: "paused" })).toBe("paused");
  });

  it("planning/revising stay AHEAD of the completion overlay (existing order preserved)", () => {
    // planning (running + is_planning) and revising (awaiting_approval + is_revising) are
    // pre-approval phases the server never co-emits with a completion phase. Keeping them
    // first matches their existing precedence; assert the order explicitly.
    expect(
      effectiveRunStatus({ status: "running", is_planning: true, completion_phase: "checking" }),
    ).toBe("planning");
    expect(
      effectiveRunStatus({
        status: "awaiting_approval",
        is_revising: true,
        completion_phase: "checking",
      }),
    ).toBe("revising");
  });

  it("runBadge renders each completion pseudo-status with its exact label + tone", () => {
    // The board's LatestRun projection deliberately does NOT carry completion_phase, so a
    // completion pseudo-status reaches runBadge only as the EFFECTIVE status string (the
    // run-view seam derives it from the full Run; the board card passes it through
    // effectiveRunStatus like every other status). Pass it via `status` — cast because it
    // is a derived pseudo-status, not a real runs.status value — exactly as the
    // ui.test.tsx label-agreement loop does for planning/revising.
    expect(runBadge(run({ status: "completion_checking" as RunStatus }), NOW)).toEqual({
      kind: "badge",
      label: "Checking completion",
      tone: "info",
      pulse: true,
    });
    expect(runBadge(run({ status: "completion_reworking" as RunStatus }), NOW)).toEqual({
      kind: "badge",
      label: "Reworking unmet milestones",
      tone: "info",
      pulse: true,
    });
    expect(runBadge(run({ status: "completion_blocked" as RunStatus }), NOW)).toEqual({
      kind: "badge",
      label: "Completion blocked",
      tone: "warning",
      pulse: false,
    });
  });

  it("runStatusTone maps the derived completion pseudo-statuses to their tones", () => {
    expect(runStatusTone("completion_checking", null)).toBe("info");
    expect(runStatusTone("completion_reworking", null)).toBe("info");
    // blocked → warn (an attention hold), never danger: the run has not failed.
    expect(runStatusTone("completion_blocked", null)).toBe("warning");
  });
});

// PRD #35. runBadge.ts's header has always CLAIMED its tones mirror StatusPill's
// RUN_STATUS_TONES "so one status renders one color everywhere". Until this, nothing
// enforced it: the two maps live in different files, neither imports the other, and a
// status added to one renders in a different colour on the other surface with no
// build error and no failing test. The mirror was a comment.
describe("RUN_STATUS_TONES ↔ runStatusTone agreement", () => {
  it("gives every status in the pill map the same tone on the board/list surface", () => {
    // needs_landing (issue #1418) is a StatusPill-ONLY pseudo-status: RunsList/RunView derive
    // it for the header/row pill from a `failed` run's landing_state, but the board card badge
    // and the issue-view history rows (runStatusTone) are out of #1418 scope, so runStatusTone
    // has no arm for it (it returns the neutral default). It therefore has no board/list
    // counterpart to agree with — excluded here rather than forcing a runStatusTone arm the
    // feature does not use. Its danger tone is pinned by the ui.test.tsx pill test instead.
    const PILL_ONLY = new Set(["needs_landing"]);
    for (const [status, cfg] of Object.entries(RUN_STATUS_TONES)) {
      if (PILL_ONLY.has(status)) continue;
      // stop_kind null: the "stopped" nuance is a runBadge-only overlay that
      // deliberately has no StatusPill counterpart (RunView passes the literal
      // "stopped", which is not a status at all), so it is out of scope here.
      expect([status, runStatusTone(status, null)]).toEqual([status, cfg.tone]);
    }
  });

  it("covers limit_wait specifically, on both surfaces", () => {
    // Named separately from the loop because the loop would still pass if BOTH maps
    // were missing the status — it iterates the pill map, so an absent key is an
    // absent assertion. This is the case that would have caught a limit_wait added to
    // only one of the two.
    expect(RUN_STATUS_TONES["limit_wait"]).toEqual({ tone: "warning" });
    expect(runStatusTone("limit_wait", null)).toBe("warning");
  });

  it("covers pool_wait specifically, on both surfaces (issue #754)", () => {
    // Same reasoning as limit_wait above: the loop iterates the pill map, so an absent
    // key is an absent assertion — this pins pool_wait to warning on BOTH the pill map
    // and the list-row tone so the two cannot drift.
    expect(RUN_STATUS_TONES["pool_wait"]).toEqual({ tone: "warning" });
    expect(runStatusTone("pool_wait", null)).toBe("warning");
  });

  it("covers recovery_wait specifically, on both surfaces (issue #1197)", () => {
    // Same reasoning as the sibling parks: the loop iterates the pill map, so an absent
    // key is an absent assertion — this pins recovery_wait to warning on BOTH the pill
    // map and the list-row tone so the two cannot drift.
    expect(RUN_STATUS_TONES["recovery_wait"]).toEqual({ tone: "warning" });
    expect(runStatusTone("recovery_wait", null)).toBe("warning");
  });

  it("covers paused specifically, on both surfaces (PRD #1190)", () => {
    // Same reasoning as limit_wait/pool_wait: the loop iterates the pill map, so an absent
    // key is an absent assertion. paused is INFO (a chosen hold), not the warn the
    // involuntary holds carry — pinned on both the pill map and the list-row tone so the
    // two cannot drift.
    expect(RUN_STATUS_TONES["paused"]).toEqual({ tone: "info" });
    expect(runStatusTone("paused", null)).toBe("info");
  });

  it("covers the completion-interlock states specifically, on both surfaces (PRD #1226 M5)", () => {
    // Same reasoning as the parks above: the loop iterates the pill map, so an absent key
    // is an absent assertion — this pins each completion pseudo-status to its tone on BOTH
    // the pill map and the list-row tone so the two cannot drift. checking/reworking are
    // info (live work); blocked is warn (an attention hold), never danger.
    expect(RUN_STATUS_TONES["completion_checking"]).toEqual({ tone: "info", pulse: true });
    expect(runStatusTone("completion_checking", null)).toBe("info");
    expect(RUN_STATUS_TONES["completion_reworking"]).toEqual({ tone: "info", pulse: true });
    expect(runStatusTone("completion_reworking", null)).toBe("info");
    expect(RUN_STATUS_TONES["completion_blocked"]).toEqual({ tone: "warning" });
    expect(runStatusTone("completion_blocked", null)).toBe("warning");
  });

  it("leaves the unknown-status fallback alone", () => {
    // Adding a key must not change how a status NOBODY has heard of behaves — an old
    // web build against a newer server still has to degrade to a neutral pill rather
    // than crash or borrow a neighbour's colour.
    expect(RUN_STATUS_TONES["nine_hour_experimental"]).toBeUndefined();
    expect(runStatusTone("nine_hour_experimental", null)).toBe("neutral");
  });
});

describe("runBadge health warn variant (PRD #47)", () => {
  // health_since is 1m before NOW; created_at is 4m before. The badge must count
  // from health_since ("stuck for Xm"), not created_at.
  const flagged = (over: Partial<LatestRun> = {}) =>
    run({ status: "running", health: "stalled", health_since: "2026-07-04T12:03:00Z", ...over });

  it("a flagged running run renders ⚠ <label> · <elapsed> in the warn tone, keeping the pulse", () => {
    expect(runBadge(flagged({ health_reason: "the agent stopped sending updates" }), NOW)).toEqual({
      kind: "badge",
      label: "⚠ stalled · 1m",
      tone: "warning",
      pulse: true,
      title: "the agent stopped sending updates",
    });
  });

  it("a long-tool-call stall renders the stalled badge with its reason (issue #2046)", () => {
    const reason = "a tool call has been in progress longer than the configured threshold";
    expect(runBadge(flagged({ health_reason: reason }), NOW)).toEqual({
      kind: "badge",
      label: "⚠ stalled · 1m",
      tone: "warning",
      pulse: true,
      title: reason,
    });
  });

  it("elapsed counts from health_since, not created_at", () => {
    // created_at 4m ago, health_since 1m ago → 1m, proving the source.
    const b = runBadge(flagged(), NOW);
    expect(b).toMatchObject({ label: "⚠ stalled · 1m" });
  });

  it("a non-owner (health_reason null) gets no tooltip", () => {
    const b = healthBadge(flagged({ health_reason: null }), NOW);
    if (b?.kind !== "badge") throw new Error("expected a badge");
    expect(b.title).toBeUndefined();
  });

  it("labels every flag", () => {
    expect(healthFlagLabel("stalled")).toBe("stalled");
    expect(healthFlagLabel("looping")).toBe("looping");
    // PRD #1170: the `slow` enum value survives (D1) but its human word is "near timeout".
    expect(healthFlagLabel("slow")).toBe("near timeout");
    expect(healthFlagLabel("waiting_worker")).toBe("waiting for worker");
    expect(healthFlagLabel("approval_idle")).toBe("needs approval");
    expect(healthFlagLabel("ok")).toBeNull();
  });

  // PRD #1170: the near-timeout flag ("slow") counts DOWN to deadline_at instead of the
  // since-flagged elapsed. NOW is 12:04:00Z; a deadline 1h05m out is 13:09:00Z.
  it("near timeout (slow) counts down to deadline_at: ⚠ near timeout · 1h 5m left", () => {
    const b = healthBadge(
      run({
        status: "running",
        health: "slow",
        // 3m before NOW — deliberately DIFFERENT from the 1h 5m countdown so the two
        // numbers can never coincide and mask a since-flagged fallback.
        health_since: "2026-07-04T12:01:00Z",
        deadline_at: "2026-07-04T13:09:00Z", // 1h 5m after NOW
      }),
      NOW,
    );
    expect(b).toMatchObject({ label: "⚠ near timeout · 1h 5m left", tone: "warning", pulse: true });
  });

  it("near timeout past its deadline reads ⚠ near timeout · stopping", () => {
    const b = healthBadge(
      run({
        status: "running",
        health: "slow",
        health_since: "2026-07-04T12:01:00Z",
        deadline_at: "2026-07-04T12:03:00Z", // 1m BEFORE NOW → the deadline has passed
      }),
      NOW,
    );
    expect(b).toMatchObject({ label: "⚠ near timeout · stopping" });
  });

  it("near timeout with no deadline_at falls back to the since-flagged suffix (rollout skew)", () => {
    const b = healthBadge(
      run({
        status: "running",
        health: "slow",
        health_since: "2026-07-04T12:03:00Z", // 1m before NOW
        // deadline_at absent — an older api pod that predates PRD #1170.
      }),
      NOW,
    );
    expect(b).toMatchObject({ label: "⚠ near timeout · 1m" });
  });

  it("deadline_at does NOT leak into another flag: stalled still counts up from health_since", () => {
    const b = healthBadge(
      run({
        status: "running",
        health: "stalled",
        health_since: "2026-07-04T12:03:00Z", // 1m before NOW
        deadline_at: "2026-07-04T13:09:00Z", // present, but must be ignored for stalled
      }),
      NOW,
    );
    expect(b).toMatchObject({ label: "⚠ stalled · 1m" });
  });

  it("a healthy run keeps its normal status badge (no ⚠)", () => {
    const b = runBadge(run({ status: "running", health: "ok" }), NOW);
    expect(b).toMatchObject({ label: "running", tone: "info" });
  });

  it("belt-and-braces: a terminal run never shows a stale flag", () => {
    // A completed run carrying a leftover flag must still render its completed/MR
    // badge, never ⚠ — the warn variant fires only for a flaggable status.
    expect(isHealthFlaggableStatus("completed")).toBe(false);
    expect(healthBadge(run({ status: "completed", health: "stalled", mr_iid: 9 }), NOW)).toBeNull();
    expect(runBadge(run({ status: "completed", health: "stalled", mr_iid: 9 }), NOW)).toEqual({
      kind: "mr",
      mrIid: 9,
      mrState: "open",
    });
  });

  it("shouldShowHealthFlag gates on both a non-ok flag and a flaggable status", () => {
    expect(shouldShowHealthFlag("stalled", "running")).toBe(true);
    expect(shouldShowHealthFlag("ok", "running")).toBe(false);
    expect(shouldShowHealthFlag("stalled", "completed")).toBe(false);
    expect(shouldShowHealthFlag("waiting_worker", "queued")).toBe(true);
    expect(shouldShowHealthFlag("approval_idle", "awaiting_approval")).toBe(true);
  });
});

describe("isStoppedRun (server-stamped stop_kind, terminal-guarded)", () => {
  it("true for cancelled status", () => {
    expect(isStoppedRun("cancelled", null)).toBe(true);
    expect(isStoppedRun("cancelled", "cancelled")).toBe(true);
  });
  it("true for failed carrying a stop_kind", () => {
    expect(isStoppedRun("failed", "cancelled")).toBe(true);
    expect(isStoppedRun("failed", "plan_rejected")).toBe(true);
  });
  it("false for a genuine failure (no stop_kind)", () => {
    expect(isStoppedRun("failed", null)).toBe(false);
  });
  // Decision 4 guard cases: on the live path stop_kind is stamped at verdict
  // enqueue, before the run is terminal — and a reject-then-approve race can even
  // complete a stamped run. The `failed`/`cancelled` guard keeps those honest.
  it("false for a NON-TERMINAL run even when a stop_kind was already stamped", () => {
    expect(isStoppedRun("awaiting_approval", "plan_rejected")).toBe(false);
    expect(isStoppedRun("running", "cancelled")).toBe(false);
  });
  it("false for a COMPLETED run that carries a stop_kind (reject-then-approve race)", () => {
    // Must NOT read as stopped — the run finished and should show its MR chip.
    expect(isStoppedRun("completed", "plan_rejected")).toBe(false);
  });

  // PRD #108 M5. The predicate used to be `stop_kind != null`, which silently
  // absorbed every future value — so an auto-stopped run (failed + a non-null
  // stop_kind) would have rendered as a calm neutral "stopped" pill across
  // RunsList / IssueView / RunView / the board AND dropped out of favicon.ts's
  // attention set. An auto-stop is uzi killing a run because it was BROKEN. It has
  // to look like breakage.
  //
  // TypeScript cannot catch this: stop_kind crosses a JSON decode boundary, so the
  // null test compiles perfectly against a value the union never listed. Only this
  // test stands between a new stop_kind and silently-calm breakage.
  it("false for auto_stopped — a server kill is breakage, not a deliberate stop", () => {
    expect(isStoppedRun("failed", "auto_stopped")).toBe(false);
  });
  it("still true for both HUMAN kinds, so the narrowing did not overreach", () => {
    // The positive control for the case above: if this pair ever goes false the
    // predicate has stopped recognising deliberate stops at all, and the
    // auto_stopped assertion would pass for entirely the wrong reason.
    expect(isStoppedRun("failed", "cancelled")).toBe(true);
    expect(isStoppedRun("failed", "plan_rejected")).toBe(true);
  });
});

describe("runStatusTone (list-row tone)", () => {
  it("awaiting_approval → warning", () => {
    expect(runStatusTone("awaiting_approval", null)).toBe("warning");
  });
  it("deliberate stops → neutral, never danger", () => {
    expect(runStatusTone("cancelled", null)).toBe("neutral");
    expect(runStatusTone("failed", "cancelled")).toBe("neutral");
    expect(runStatusTone("failed", "plan_rejected")).toBe("neutral");
  });
  it("a genuine failure (no stop_kind) → danger", () => {
    expect(runStatusTone("failed", null)).toBe("danger");
  });
  it("an auto-stopped run → danger, exactly like any other breakage (PRD #108 M5)", () => {
    // runStatusTone reads isStoppedRun, so this is the tone half of the same
    // narrowing: it must land on `danger` with the genuine failures, not on the
    // `neutral` the deliberate stops get.
    expect(runStatusTone("failed", "auto_stopped")).toBe("danger");
  });
  it("completed → ok, claimed/running → info, queued → queue (matches StatusPill)", () => {
    expect(runStatusTone("completed", null)).toBe("ok");
    expect(runStatusTone("claimed", null)).toBe("info");
    expect(runStatusTone("running", null)).toBe("info");
    expect(runStatusTone("queued", null)).toBe("queue");
  });
});

describe("mrChipState (derived MR-state variant, PRD #33)", () => {
  it("maps merged and closed to their own variant", () => {
    expect(mrChipState("merged")).toBe("merged");
    expect(mrChipState("closed")).toBe("closed");
  });
  it("treats opened / locked / unknown / null / undefined as 'open' (chip unchanged — SC2)", () => {
    expect(mrChipState("opened")).toBe("open");
    expect(mrChipState("locked")).toBe("open");
    expect(mrChipState("something-else")).toBe("open");
    expect(mrChipState(null)).toBe("open");
    expect(mrChipState(undefined)).toBe("open");
  });
});

describe("mrChipSuffix / mrChipTitle", () => {
  it("suffix is empty for open, the state word otherwise", () => {
    expect(mrChipSuffix("open")).toBe("");
    expect(mrChipSuffix("merged")).toBe(" merged");
    expect(mrChipSuffix("closed")).toBe(" closed");
  });
  it("title scopes merged/closed to 'as of last sync' with the per-forge noun + platform", () => {
    expect(mrChipTitle("merged", "gitlab")).toBe("Merge request merged (as of last sync)");
    expect(mrChipTitle("closed", "gitlab")).toBe("Merge request closed unmerged (as of last sync)");
    // GitLab open title is byte-identical to pre-#65 (dark-landing: names the platform).
    expect(mrChipTitle("open", "gitlab")).toBe("Open the merge request on GitLab");
    // Forgejo says "pull request" and names its own platform, never "GitLab".
    expect(mrChipTitle("merged", "forgejo")).toBe("Pull request merged (as of last sync)");
    expect(mrChipTitle("open", "forgejo")).toBe("Open the pull request on Forgejo");
  });
});

describe("retryHint (×N)", () => {
  it("is null for a single run", () => {
    expect(retryHint(1)).toBeNull();
    expect(retryHint(0)).toBeNull();
  });
  it("counts when the issue has run more than once", () => {
    expect(retryHint(2)).toBe("×2");
    expect(retryHint(5)).toBe("×5");
  });
});

describe("hasActiveRun (start-run gate input)", () => {
  it("is false when there is no run", () => {
    expect(hasActiveRun(null)).toBe(false);
    expect(hasActiveRun(undefined)).toBe(false);
  });
  it("is true for a non-terminal run (blocks a second start)", () => {
    for (const s of ["queued", "claimed", "running", "awaiting_approval"] as RunStatus[]) {
      expect(hasActiveRun(run({ status: s }))).toBe(true);
    }
  });
  it("is false for a terminal run (a new run may be started)", () => {
    for (const s of ["completed", "failed", "cancelled"] as RunStatus[]) {
      expect(hasActiveRun(run({ status: s }))).toBe(false);
    }
  });
});

describe("canOpenRunView (is_mine link gating)", () => {
  it("renders the run-view link only for the owner", () => {
    expect(canOpenRunView(run({ is_mine: true }))).toBe(true);
    expect(canOpenRunView(run({ is_mine: false }))).toBe(false);
  });
  it("is false when there is no run", () => {
    expect(canOpenRunView(null)).toBe(false);
  });
});

describe("formatElapsed", () => {
  it("seconds under a minute", () => {
    expect(formatElapsed(0)).toBe("0s");
    expect(formatElapsed(45_000)).toBe("45s");
  });
  it("minutes under an hour", () => {
    expect(formatElapsed(4 * 60_000)).toBe("4m");
    expect(formatElapsed(59 * 60_000)).toBe("59m");
  });
  it("hours and minutes", () => {
    expect(formatElapsed(90 * 60_000)).toBe("1h 30m");
  });
  it("never goes negative", () => {
    expect(formatElapsed(-5000)).toBe("0s");
  });
});

describe("isAwaitingApproval (attention strip filter)", () => {
  it("flags only awaiting_approval", () => {
    expect(isAwaitingApproval("awaiting_approval")).toBe(true);
    expect(isAwaitingApproval("running")).toBe(false);
  });

  // PRD #88. The two predicates must stay DISJOINT: the run status is split precisely
  // so a surface can tell "approve my plan" from "answer my question", and the board
  // strip names the action. Widening isAwaitingApproval to cover both would put back
  // exactly what the status split removed, and tell a user to approve a plan that does
  // not exist.
  it("does NOT absorb awaiting_input, and its sibling does not absorb approval", () => {
    expect(isAwaitingApproval("awaiting_input")).toBe(false);
    expect(isAwaitingInput("awaiting_input")).toBe(true);
    expect(isAwaitingInput("awaiting_approval")).toBe(false);
    expect(isAwaitingInput("running")).toBe(false);
  });
});

describe("milestoneBadge (M{done}/{total}, PRD #122)", () => {
  const ms = (n: number) => Array.from({ length: n }, (_, i) => ({ id: `m${i + 1}`, title: `Milestone ${i + 1}` }));

  it("returns null when there is no frozen milestone list (fall back to iteration badge)", () => {
    expect(milestoneBadge({ milestones: null, milestones_completed: null })).toBeNull();
    expect(milestoneBadge({ milestones: [], milestones_completed: ["m1"] })).toBeNull();
    // Missing keys entirely (a pre-#122 api pod omits them) reads as no milestones.
    expect(milestoneBadge({})).toBeNull();
  });

  it("a 3-of-7 run → { done: 3, total: 7, reported: true }", () => {
    expect(
      milestoneBadge({ milestones: ms(7), milestones_completed: ["m1", "m2", "m3"] }),
    ).toEqual({ done: 3, total: 7, reported: true });
  });

  it("completed ids not in the frozen list are CLAMPED, so done never exceeds total", () => {
    // milestones_completed is a monotone union: it can still name an id dropped from
    // the approved set. Counting it would read M8/7. Only frozen members count.
    expect(
      milestoneBadge({
        milestones: ms(7),
        milestones_completed: ["m1", "m2", "m3", "dropped-a", "dropped-b"],
      }),
    ).toEqual({ done: 3, total: 7, reported: true });
  });

  it("a null milestones_completed counts as zero done AND not reported (PRD #265 M2)", () => {
    // The whole point of #265: null (nothing reported) must be distinguishable from a
    // real 0-of-N so a done run that never reported does not read as failure.
    expect(milestoneBadge({ milestones: ms(4), milestones_completed: null })).toEqual({
      done: 0,
      total: 4,
      reported: false,
    });
  });

  it("an EMPTY reported set is 0 done but REPORTED — distinct from null (PRD #265 M2)", () => {
    expect(milestoneBadge({ milestones: ms(4), milestones_completed: [] })).toEqual({
      done: 0,
      total: 4,
      reported: true,
    });
  });

  it("a missing milestones_completed key reads as not reported", () => {
    expect(milestoneBadge({ milestones: ms(4) })).toEqual({ done: 0, total: 4, reported: false });
  });
});

describe("milestoneBadgeText (not-reported vs 0/N, PRD #265 M2)", () => {
  it("a reported run shows M{done}/{total} with the completion tooltip", () => {
    expect(milestoneBadgeText({ done: 3, total: 7, reported: true })).toEqual({
      label: "M3/7",
      title: "Milestones reported complete of the approved plan",
    });
  });

  it("a reported 0-of-N still shows M0/N (a genuine zero, not 'not reported')", () => {
    expect(milestoneBadgeText({ done: 0, total: 4, reported: true }).label).toBe("M0/4");
  });

  it("an unreported run shows M–/N and says 'not reported' in the tooltip, never a 0/N", () => {
    const t = milestoneBadgeText({ done: 0, total: 4, reported: false });
    expect(t.label).toBe("M–/4");
    expect(t.label).not.toContain("0");
    expect(t.title).toBe("No milestone completion reported for this run");
  });
});

// PRD #390 D5 / M4 guard. The two functions above are pinned in isolation; this threads
// milestoneBadge → milestoneBadgeText so the null-vs-[] distinction is asserted END TO END,
// on both the `reported` boolean AND the composed label. A regression that collapsed a null
// tracker into [] (a genuinely-unreported run reading as a failure-looking M0/N) — or the
// reverse — would keep each half locally plausible and only redden here. The tooltip wording
// must differ between the two states too: it is the only thing that tells them apart on hover.
describe("milestone progress null-vs-[] end to end (PRD #390 D5)", () => {
  const ms = (n: number) =>
    Array.from({ length: n }, (_, i) => ({ id: `m${i + 1}`, title: `Milestone ${i + 1}` }));

  it("a null tracker on a milestone-bearing run is NOT reported and composes to M–/N", () => {
    const p = milestoneBadge({ milestones: ms(5), milestones_completed: null });
    expect(p).not.toBeNull();
    expect(p!.reported).toBe(false);
    const text = milestoneBadgeText(p!);
    expect(text.label).toBe("M–/5");
    expect(text.label).not.toContain("0");
    expect(text.title).toBe("No milestone completion reported for this run");
  });

  it("an ABSENT milestones_completed key behaves exactly like null (M–/N, not reported)", () => {
    const p = milestoneBadge({ milestones: ms(5) });
    expect(p).not.toBeNull();
    expect(p!.reported).toBe(false);
    expect(milestoneBadgeText(p!).label).toBe("M–/5");
  });

  it("an empty reported set IS reported and composes to a genuine M0/N, distinct from neutral", () => {
    const reported = milestoneBadge({ milestones: ms(5), milestones_completed: [] });
    expect(reported).not.toBeNull();
    expect(reported!.reported).toBe(true);
    const text = milestoneBadgeText(reported!);
    expect(text.label).toBe("M0/5");
    expect(text.title).toBe("Milestones reported complete of the approved plan");
    // The neutral and the genuine-zero states must NOT share a tooltip — that is the whole
    // distinction D5 exists to preserve.
    const neutral = milestoneBadgeText(milestoneBadge({ milestones: ms(5), milestones_completed: null })!);
    expect(text.title).not.toBe(neutral.title);
    expect(text.label).not.toBe(neutral.label);
  });

  it("a single reported completion composes to M1/N and is reported", () => {
    const p = milestoneBadge({ milestones: ms(5), milestones_completed: ["m1"] });
    expect(p).not.toBeNull();
    expect(p!.reported).toBe(true);
    expect(milestoneBadgeText(p!).label).toBe("M1/5");
  });
});

describe("priorityBadge (queue priority → pill, PRD #320 D8)", () => {
  it("background → a neutral 'Deprioritized' pill explaining it yields", () => {
    const b = priorityBadge("background");
    expect(b).toMatchObject({ label: "Deprioritized", tone: "neutral" });
    expect(b?.title).toMatch(/yield/i);
  });

  it("expedited → an info 'Expedited' pill (bumped to the front)", () => {
    const b = priorityBadge("expedited");
    expect(b).toMatchObject({ label: "Expedited", tone: "info" });
    expect(b?.title).toMatch(/front of the queue/i);
  });

  it("restored → a warning-toned 'Restored' pill (past the grace)", () => {
    const b = priorityBadge("restored");
    expect(b).toMatchObject({ label: "Restored", tone: "warning" });
    expect(b?.title).toMatch(/no longer yielding/i);
  });

  // A normal run stays quiet — and, crucially, so does an ABSENT value: a pre-#320 api
  // omits the field, and api.ts pins "absent ⇒ normal", so both must map to no pill or a
  // rollout-skew row would sprout a spurious badge.
  it("normal → null (a normal row shows no pill)", () => {
    expect(priorityBadge("normal")).toBeNull();
  });

  it("undefined (absent ⇒ normal) → null", () => {
    expect(priorityBadge(undefined)).toBeNull();
  });
});

describe("needsHumanAttention (the shared treatment, PRD #88 D-O #4, PRD #517)", () => {
  it("is the union of the three human-blocked statuses and nothing else", () => {
    expect(needsHumanAttention("awaiting_approval")).toBe(true);
    expect(needsHumanAttention("awaiting_input")).toBe(true);
    // PRD #517: awaiting_followup is the third member. Mutation guard: dropping it
    // from needsHumanAttention makes this assert red (the card ring / favicon dot
    // would stop firing for a run parked on the user's next follow-up).
    expect(needsHumanAttention("awaiting_followup")).toBe(true);
    for (const s of ["queued", "claimed", "running", "completed", "failed", "cancelled", ""]) {
      expect(needsHumanAttention(s)).toBe(false);
    }
  });
});

describe("isAwaitingFollowup (PRD #517, the third human-in-the-loop sibling)", () => {
  it("matches only awaiting_followup, and the siblings do not absorb it", () => {
    expect(isAwaitingFollowup("awaiting_followup")).toBe(true);
    expect(isAwaitingFollowup("awaiting_input")).toBe(false);
    expect(isAwaitingFollowup("awaiting_approval")).toBe(false);
    expect(isAwaitingFollowup("running")).toBe(false);
    // The split is deliberate (mirrors isAwaitingInput): a follow-up park is not an
    // unanswered question, so neither existing predicate covers it.
    expect(isAwaitingApproval("awaiting_followup")).toBe(false);
    expect(isAwaitingInput("awaiting_followup")).toBe(false);
  });
});

describe("awaiting_followup presentation (PRD #517)", () => {
  it("gets the SAME warn tone as the other parks", () => {
    expect(runStatusTone("awaiting_followup", null)).toBe("warning");
    expect(runStatusTone("awaiting_followup", null)).toBe(
      runStatusTone("awaiting_approval", null),
    );
  });

  it("has its own badge case with distinct copy, not the neutral default", () => {
    // Mutation guard: removing the awaiting_followup arm from runBadge's switch drops
    // it to the default neutral chip (label "awaiting followup", tone neutral), which
    // this assert catches — it must be the warn "awaiting follow-up" pill, and its
    // label must NOT reuse awaiting_input's "needs your answer".
    const badge = runBadge(run({ status: "awaiting_followup" }), NOW);
    expect(badge).toEqual({
      kind: "badge",
      label: "awaiting follow-up",
      tone: "warning",
      pulse: false,
      title: "Waiting for your next follow-up. Send one to continue the run.",
    });
    if (badge.kind === "badge") {
      expect(badge.label).not.toBe("needs your answer");
    }
  });

  it("is NOT terminal (isTerminalRun false) — it is a non-terminal park", () => {
    expect(isTerminalRun("awaiting_followup")).toBe(false);
    expect(TERMINAL_RUN_STATUSES).not.toContain("awaiting_followup");
  });
});

describe("stop_kind='stopped' (PRD #517 M4, deliberate HUMAN_STOP_KINDS exclusion)", () => {
  it("type-checks as a StopKind and does NOT render as a calm 'stopped' pill", () => {
    // 'stopped' is a valid StopKind (compile-time: assigning it here fails to build
    // if the union omits it).
    const kind: StopKind = "stopped";
    // Mutation guard: adding 'stopped' to HUMAN_STOP_KINDS would make a `failed` run
    // carrying it style as a neutral "stopped" pill — this asserts it stays danger.
    expect(isStoppedRun("failed", kind)).toBe(false);
    expect(runStatusTone("failed", kind)).toBe("danger");
    // A gracefully-stopped run lands status=completed, which is the success it is.
    expect(runStatusTone("completed", kind)).toBe("ok");
  });
});

describe("stop_kind='branch_moved' (issue #1117, cancelled-status disposition)", () => {
  it.each(["ci_fix", "mr_rework"] as const)(
    "branch advance renders an actual neutral stopped badge for %s",
    (kind) => {
      const superseded = {
        ...run({
          status: "cancelled",
          stop_kind: "branch_moved",
          stop_reason: "superseded by a concurrent branch advance; further publication stopped. cause=remote_branch_advanced; superseding_tip=0123456789abcdef0123456789abcdef01234567",
          failure_reason: null,
        }),
        kind,
      };
      expect(runBadge(superseded, NOW)).toMatchObject({
        kind: "badge",
        label: "stopped",
        tone: "neutral",
        pulse: false,
      });
    },
  );

  it("type-checks as a StopKind and renders calm because it lands status='cancelled'", () => {
    // 'branch_moved' is a valid StopKind (compile-time: this assignment fails to build if
    // the union omits it).
    const kind: StopKind = "branch_moved";
    // The disposition lands status='cancelled'; isStoppedRun treats every cancelled run as a
    // calm "stopped" regardless of stop_kind, so a concurrent-writer supersession never reads
    // as breakage.
    expect(isStoppedRun("cancelled", kind)).toBe(true);
    expect(runStatusTone("cancelled", kind)).toBe("neutral");
  });
});

describe("awaiting_input presentation (PRD #88)", () => {
  it("gets the SAME warn tone as the plan gate", () => {
    expect(runStatusTone("awaiting_input", null)).toBe("warning");
    expect(runStatusTone("awaiting_input", null)).toBe(runStatusTone("awaiting_approval", null));
  });

  it("has its own badge case rather than falling to the neutral default", () => {
    // The default arm hardcodes `neutral`, so without an explicit case a parked question
    // would render as a calm grey chip indistinguishable from `cancelled` — despite
    // runStatusTone above saying warning. The two are separate code paths.
    const badge = runBadge(run({ status: "awaiting_input" }), NOW);
    expect(badge).toEqual({ kind: "badge", label: "needs your answer", tone: "warning", pulse: false });
  });
});

describe("activeRunInHistory (issue-view start-run gate)", () => {
  it("is true when any run in the history is still non-terminal", () => {
    expect(activeRunInHistory([{ status: "completed" }, { status: "running" }])).toBe(true);
    expect(activeRunInHistory([{ status: "awaiting_approval" }])).toBe(true);
    expect(activeRunInHistory([{ status: "queued" }])).toBe(true);
  });
  it("is false when every run is terminal", () => {
    expect(activeRunInHistory([{ status: "completed" }, { status: "failed" }, { status: "cancelled" }])).toBe(
      false,
    );
  });
  it("is false for an empty history (first run allowed)", () => {
    expect(activeRunInHistory([])).toBe(false);
  });
});

// Issue #124 for the badge TOOLTIP. `RunBadge.title` is rendered as a `title` ATTRIBUTE at
// five sites, and an attribute is a sink `container.textContent` cannot see — so every #124
// render test in this repo is structurally blind to it. Asserted on the descriptor, which is
// where the fix lives and where one assertion covers all five renderers.
describe("runBadge title — format characters (#124)", () => {
  /** `RunBadge` is a union and the `mr` variant carries no title, so narrow rather than
   *  cast — a cast here would hide a real regression if `failed` ever stopped being a badge. */
  const titleOf = (reason: string | null): string | undefined => {
    const b = runBadge({ status: "failed", failure_reason: reason } as never, Date.now());
    if (b.kind !== "badge") throw new Error(`expected a badge for a failed run, got ${b.kind}`);
    return b.title;
  };

  it("strips them from failure_reason, which is worker-supplied and unstripped at ingest", () => {
    const title = titleOf("the repo \u202Eapproved\u200B this");
    expect(title ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(title).toBe("the repo approved this");
  });

  it("leaves an ordinary reason byte-identical", () => {
    const reason = "exit status 1: go test ./... failed";
    expect(titleOf(reason)).toBe(reason);
  });

  it("covers the OTHER badgeTitle call site — healthBadge's arm (#124)", () => {
    // `badgeTitle` has TWO call sites: `runBadge(run.failure_reason)` and
    // `healthBadge(run.health_reason)`. Every other case in this describe builds through
    // `runBadge`, so reverting healthBadge's call alone left them all green — a call site
    // with no assertion, which is the same shape as a channel with no assertion.
    const b = healthBadge(
      { health: "stalled", status: "running", health_since: null, health_reason: "no output for \u202E20m\u200B" } as never,
      Date.now(),
    );
    // Narrowed rather than cast, like titleOf above: `RunBadge` is a union whose `mr`
    // variant has no title, and a cast would hide a real regression here.
    if (b === null || b.kind !== "badge") throw new Error(`expected a badge for a stalled run, got ${b?.kind}`);
    expect(b.title ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(b.title).toBe("no output for 20m");
  });

  it("keeps an absent reason absent rather than turning it into an empty tooltip", () => {
    // `title=""` renders a real (empty) tooltip box in some engines, so a reason that is
    // nothing but format characters must collapse to undefined, not to "".
    expect(titleOf(null)).toBeUndefined();
    expect(titleOf("\u202E\u200B")).toBeUndefined();
  });
});

// PRD #1732 D14: a run the server parked on a disabled credential shares raw status
// "paused" with the owner pause; hold_reason is what tells them apart, and it must render
// as the warn-toned "waiting: credential disabled", never the info "‖ paused".
describe("effectiveRunStatus — credential_disabled hold (PRD #1732)", () => {
  it("overlays a paused run held on credential_disabled", () => {
    expect(effectiveRunStatus({ status: "paused", hold_reason: "credential_disabled" })).toBe("credential_disabled");
    expect(runStatusTone("credential_disabled", null)).toBe("warning");
  });

  it("leaves an owner pause (no hold reason) and other holds alone", () => {
    expect(effectiveRunStatus({ status: "paused", hold_reason: null })).toBe("paused");
    expect(effectiveRunStatus({ status: "paused" })).toBe("paused");
    expect(effectiveRunStatus({ status: "queued", hold_reason: "credential_disabled" })).toBe("queued");
  });
});

// PRD #3989 M3: an account reset deleted every credential; the run parks until one is added.
describe("credentials_reset hold (PRD #3989)", () => {
  it("overlays a paused run held on credentials_reset with the warn badge", () => {
    expect(effectiveRunStatus({ status: "paused", hold_reason: "credentials_reset" })).toBe("credentials_reset");
    expect(runStatusTone("credentials_reset", null)).toBe("warning");
    expect(runBadge(run({ status: "paused", hold_reason: "credentials_reset" }), NOW)).toMatchObject({
      kind: "badge",
      label: "waiting: credentials were reset",
      tone: "warning",
      pulse: false,
    });
  });
});

// PRD #1732 D14, board shape: the board projection sends hold_reason on every card
// (latestRunDTO.HoldReason), so a card whose latest run is parked on a disabled credential
// arrives as a LatestRun with status "paused" + hold_reason "credential_disabled" and must
// render the warn "waiting: credential disabled" badge, not the owner "paused" pill.
describe("runBadge — board card held on a disabled credential (PRD #1732)", () => {
  it("renders the warn credential-disabled badge from a board-shaped LatestRun", () => {
    expect(runBadge(run({ status: "paused", hold_reason: "credential_disabled" }), NOW)).toEqual({
      kind: "badge",
      label: "waiting: credential disabled",
      tone: "warning",
      pulse: false,
      title: "A credential this run needs is disabled. It resumes by itself when you enable it.",
    });
  });

  it("keeps an owner pause (null hold_reason) off the credential badge", () => {
    expect(runBadge(run({ status: "paused", hold_reason: null }), NOW)).toMatchObject({
      kind: "badge",
      label: "‖ paused",
    });
  });
});

it("usage-limit provider regression #2360: board projection stays neutral", () => {
  expect(runBadge(run({ status: "limit_wait" }), NOW)).toMatchObject({
    kind: "badge", title: "Paused on a usage limit. It resumes on its own when the window reopens.",
  });
});


describe("base divergence rejection", () => {
  it("requires failed status and the typed origin", () => {
    expect(isRejectedRun("failed", "base_diverged")).toBe(true);
    for (const status of ["running", "cancelled", "completed", "awaiting_approval"]) {
      expect(isRejectedRun(status, "base_diverged")).toBe(false);
    }
    for (const origin of [null, undefined, "agent_failure", "plan_rejected"]) {
      expect(isRejectedRun("failed", origin)).toBe(false);
    }
  });
  it("uses neutral tone while ordinary failure remains danger", () => {
    expect(runStatusTone("failed", null, "base_diverged")).toBe("neutral");
    expect(runStatusTone("failed", null, "agent_failure")).toBe("danger");
    expect(runBadge(run({ status: "failed", fail_origin: "base_diverged" }), 0)).toMatchObject({ label: "rejected", tone: "neutral" });
    expect(runBadge(run({ status: "failed", fail_origin: "base_diverged", stop_kind: "plan_rejected" }), 0)).toMatchObject({ label: "stopped", tone: "neutral" });
  });
});

// PRD #3454: a queued run held back by instance maintenance mode reads as a deliberate wait,
// taking precedence over the generic waiting-for-worker flag the detector may still raise.
describe("maintenance queue reason", () => {
  const held = run({
    status: "queued",
    queue_reason: "maintenance",
    health: "waiting_worker",
    health_since: "2026-07-04T12:00:00Z",
    health_reason: "waiting for a worker to pick up this run",
  });

  it("takes precedence over waiting for worker on the board badge and the list pill", () => {
    const expected = {
      kind: "badge",
      label: "waiting: uzi is in maintenance mode",
      tone: "info",
      pulse: false,
      title: "waiting: uzi is in maintenance mode",
      wrap: true,
    };
    expect(runBadge(held, NOW)).toEqual(expected);
    expect(healthBadge(held, NOW)).toEqual(expected);
  });

  it("appends the admin's reason as one sanitized cell", () => {
    const b = runBadge(held, NOW, "Node pool upgrade\n\u202e<b>x</b>");
    expect(b.kind === "badge" && b.title).toBe("waiting: uzi is in maintenance mode (Node pool upgrade<b>x</b>)");
    // PRD acceptance example 1: the card's VISIBLE text is the full sentence, reason included.
    expect(b.kind === "badge" && b.label).toBe("waiting: uzi is in maintenance mode (Node pool upgrade<b>x</b>)");
    expect(maintenanceQueueText("  ")).toBe("waiting: uzi is in maintenance mode");
    expect(maintenanceQueueText(null)).toBe("waiting: uzi is in maintenance mode");
  });

  it("applies only to a queued run carrying the maintenance reason", () => {
    expect(isMaintenanceQueued(held)).toBe(true);
    expect(isMaintenanceQueued(run({ status: "queued" }))).toBe(false);
    expect(isMaintenanceQueued(run({ status: "queued", queue_reason: null }))).toBe(false);
    // A stale frame: the run was claimed, so the queue reason no longer applies.
    expect(isMaintenanceQueued(run({ status: "running", queue_reason: "maintenance" }))).toBe(false);
    const plain = runBadge(run({ status: "queued", health: "waiting_worker", health_since: "2026-07-04T12:00:00Z" }), NOW);
    expect(plain.kind === "badge" && plain.label).toBe("⚠ waiting for worker · 4m");
  });
});

describe("weekly usage reserve (PRD #3522)", () => {
  it("a reserve-held queued run reads as a calm waiting pill carrying the reason as text", () => {
    // The board's LatestRun does not carry reserve_hold_reason; the run view's Run does.
    const held = { ...run({ status: "queued", queue_reason: "weekly_reserve", health: "waiting_worker" }), reserve_hold_reason: "weekly usage reserve: 85% >= 80%" };
    expect(isReserveQueued(held)).toBe(true);
    expect(isMaintenanceQueued(held)).toBe(false);
    expect(runBadge(held, 0)).toMatchObject({
      kind: "badge",
      label: "waiting: weekly usage reserve: 85% >= 80%",
      tone: "info",
      pulse: false,
    });
  });
  it("falls back to the plain hold name, and a non-queued run is never reserve-queued", () => {
    expect(reserveQueueText(null)).toBe("waiting: weekly usage reserve");
    expect(reserveQueueText("\u202e")).toBe("waiting: weekly usage reserve");
    expect(isReserveQueued(run({ status: "running", queue_reason: "weekly_reserve" }))).toBe(false);
  });
  it("maintenance takes precedence over the reserve", () => {
    const both = { ...run({ status: "queued", queue_reason: "maintenance" }), reserve_hold_reason: "weekly usage reserve: 85% >= 80%" };
    const b = runBadge(both, 0);
    expect(b.kind === "badge" && b.label).toBe("waiting: uzi is in maintenance mode");
  });
  it("a run paused by the reserve gets its own pause chip and park label", () => {
    const r = run({ status: "paused", hold_reason: "weekly_reserve" });
    const b = runBadge(r, 0);
    expect(b).toMatchObject({ kind: "badge", label: "\u2016 paused: weekly usage reserve", tone: "info", pulse: false });
    expect(b.kind === "badge" && b.title).toMatch(/resumes automatically when usage drops below the threshold/);
    expect(b.kind === "badge" && b.title).toMatch(/overrides the reserve until the next weekly reset/);
    expect(parkLabel(r)).toBe("paused: weekly usage reserve");
    // positive control: an owner pause keeps the plain wording
    expect(runBadge(run({ status: "paused", hold_reason: null }), 0)).toMatchObject({ label: "\u2016 paused" });
    expect(parkLabel(run({ status: "paused", hold_reason: null }))).toBe("paused");
  });
});


describe("Codex admission read-time projection", () => {
  const at = "2026-07-04T12:05:37.123Z";
  const held = run({ status: "queued", health: "waiting_worker", queue_reason: "codex_rate_limit",
    codex_admission_class: "rate_limit", codex_admission_eligible_at: at });
  it.each([
    ["rate_limit", "a rate limit"], ["overload", "overload"],
  ] as const)("renders %s with the server's spread unchanged", (cls, words) => {
    const r = { ...held, codex_admission_class: cls };
    const text = `waiting: provider reported ${words}; account admission eligible after ${at}`;
    expect(codexAdmissionText(r, NOW)).toBe(text);
    expect(runBadge(r, NOW)).toMatchObject({ label: text, tone: "info", pulse: false });
    expect(healthBadge(r, NOW)).toMatchObject({ label: text });
  });
  it("clears at equality and in the past, including persisted provider copy", () => {
    const stale = { ...held, health_reason: `waiting: provider reported overload; account admission eligible after ${at}` };
    for (const now of [Date.parse(at), Date.parse(at) + 1]) {
      expect(codexAdmissionText(stale, now)).toBeNull();
      expect(healthBadge(stale, now)).toMatchObject({ label: "⚠ waiting for worker", title: undefined });
    }
  });
  it("never infers a hold from queue reason, silence, or raw health copy", () => {
    for (const patch of [
      { codex_admission_class: undefined }, { codex_admission_class: null },
      { codex_admission_class: "future_class" }, { codex_admission_eligible_at: undefined },
      { codex_admission_eligible_at: "invalid" }, { codex_admission_eligible_at: "2027-02-30T12:00:00Z" }, { codex_admission_eligible_at: "2027-01-01" },
      { status: "claimed" }, { status: "running" },
    ]) expect(codexAdmissionText({ ...held, ...patch }, NOW)).toBeNull();
    expect(codexAdmissionText({ status: "queued" }, NOW)).toBeNull();
    const raw = { ...held, codex_admission_class: undefined,
      health_reason: `waiting: provider reported overload; account admission eligible after ${at}` };
    expect(healthBadge(raw, NOW)).toMatchObject({ label: "⚠ waiting for worker", title: undefined });
  });
  it("preserves maintenance and account-unavailability priority with admission detail", () => {
    const text = `waiting: provider reported a rate limit; account admission eligible after ${at}`;
    expect(healthBadge({ ...held, queue_reason: "maintenance" }, NOW)).toMatchObject({
      label: "waiting: uzi is in maintenance mode", title: `waiting: uzi is in maintenance mode · ${text}`,
    });
    const reason = "your Codex account is unavailable (quarantined or being re-linked), so this run can't start";
    expect(healthBadge({ ...held, health_reason: reason }, NOW)).toMatchObject({
      label: "⚠ waiting for worker", title: `${reason} · ${text}`,
    });
  });
  it("treats the server's per-run custody hold bound reason (api-contract fixture) as a preceding blocker", () => {
    // The literal is apitypes.ReasonCustodyRunHoldBound; the fixture is checked against it by api/cmd/uzi TestCustodyRunHoldBoundFixtureRenders.
    const reason = "this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start";
    expect(boundFixture.health_reason).toBe(reason);
    expect(queuedBlockerPrecedesCodexAdmission({ status: boundFixture.status, health_reason: boundFixture.health_reason })).toBe(true);
  });
  it.each([
    "handoff setup has not finished",
    "your vault is locked, so this run can't start",
    "recovery custody capacity is full; retained holds still protect your work; resolve or discard a retained hold to free capacity",
    "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Workers settings",
    // Issue #4423: an older API still emits the legacy Admin → Instance wording during a rolling upgrade.
    "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Instance settings",
    "this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start",
  ])("preserves the higher-priority queued blocker %s", (reason) => {
    const text = codexAdmissionText(held, NOW);
    const r = { ...held, health_reason: reason };
    for (const badge of [healthBadge(r, NOW), runBadge(r, NOW)]) {
      expect(badge).toMatchObject({ label: "⚠ waiting for worker", title: `${reason} · ${text}`, tone: "warning" });
    }
  });
  it.each([
    ["current", "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Workers settings"],
    ["legacy (older API)", "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Instance settings"],
  ])("treats the %s custody-limit-unavailable reason as a preceding blocker (#4423)", (_label, reason) => {
    expect(queuedBlockerPrecedesCodexAdmission({ status: "queued", health_reason: reason })).toBe(true);
  });
  it("renders a redacted shared summary without inventing account detail", () => {
    expect(healthBadge(run({ status: "queued", health: "waiting_worker", health_reason: null }), NOW))
      .toMatchObject({ label: "⚠ waiting for worker", title: undefined });
  });
});

it.each([
  ["2099-01-01T00:00:00Z", "retained_recovery_retrying", "retained recovery retrying", false],
  ["2020-01-01T00:00:00Z", "retained_recovery_retrying", "retained recovery retrying", false],
  [null, "retained_recovery_held", "retained recovery needs decision", true],
  [undefined, "retained_recovery_unknown", "retained recovery timing unknown", false],
  ["invalid", "retained_recovery_unknown", "retained recovery timing unknown", false],
] as const)("retained recovery normalizes timing %s honestly", (stamp, status, label, attention) => {
  const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "retained_recovery_exhausted", recovery_retry_not_before: stamp };
  expect(effectiveRunStatus(input)).toBe(status);
  expect(parkLabel(input)).toBe(label);
  expect(needsHumanAttention(status)).toBe(attention);
  expect(runStatusTone(status, null)).toBe("warning");
  const badge = runBadge(input, NOW);
  expect(badge).toMatchObject({ label, tone: "warning", pulse: false });
  expect(badge.kind === "badge" && badge.title).not.toMatch(/requeues|episode|Used:|Remaining:/);
  expect(effectiveRunStatus({ ...input, status: "running" })).toBe("running");
});
it.each([null, undefined, "invalid", "2099-01-01T00:00:00Z", "2020-01-01T00:00:00Z"])("adoption refusal is owner-held regardless of retry timestamp %s", (stamp) => {
  const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "retained_recovery_adoption_failed", recovery_retry_not_before: stamp };
  const status = effectiveRunStatus(input);
  expect(status).toBe("retained_recovery_adoption_failed");
  expect(parkLabel(input)).toBe("retained recovery integrity hold");
  expect(needsHumanAttention(status)).toBe(true);
  expect(runStatusTone(status, null)).toBe("warning");
  const badge = runBadge(input, NOW);
  expect(badge).toMatchObject({ label: "retained recovery integrity hold", tone: "warning", pulse: false });
  expect(badge.kind === "badge" && badge.title).toMatch(/Integrity hold.*retained adoption failed, a predecessor needs remediation review, or this release does not support the predecessor/);
  expect(badge.kind === "badge" && badge.title).toMatch(/The agent did not start/);
  expect(badge.kind === "badge" && badge.title).toMatch(/local work and its custody are preserved/i);
  expect(badge.kind === "badge" && badge.title).toMatch(/owner can Resume or Cancel.*no scheduled retry/);
  expect(badge.kind === "badge" && badge.title).not.toMatch(/automatically|retrying in|retry in/);
  expect(effectiveRunStatus({ ...input, status: "running" })).toBe("running");
});
it.each([null, undefined, "invalid", "2099-01-01T00:00:00Z", "2020-01-01T00:00:00Z"])("unwitnessed continuation is owner-held regardless of retry timestamp %s", (stamp) => {
  const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "retained_continuation_unwitnessed", recovery_retry_not_before: stamp };
  const status = effectiveRunStatus(input);
  expect(status).toBe("retained_continuation_unwitnessed");
  expect(parkLabel(input)).toBe("unwitnessed continuation hold");
  expect(needsHumanAttention(status)).toBe(true);
  expect(runStatusTone(status, null)).toBe("warning");
  const badge = runBadge(input, NOW);
  expect(badge).toMatchObject({ label: "unwitnessed continuation hold", tone: "warning", pulse: false });
  expect(badge.kind === "badge" && badge.title).toMatch(/Local work and its custody are kept/);
  expect(badge.kind === "badge" && badge.title).toMatch(/owner can Resume or Cancel.*no scheduled retry/);
  expect(badge.kind === "badge" && badge.title).not.toMatch(/automatically|retrying in|retry in|integrity|quiescent|lost/i);
  expect(effectiveRunStatus({ ...input, status: "running" })).toBe("running");
});
it("omitted board cause and timing remain generic even if retry stamp is null", () => {
  expect(runBadge(run({ status: "recovery_wait" }), NOW)).toMatchObject({ label: "recovery wait" });
  expect(effectiveRunStatus({ status: "recovery_wait", recovery_retry_not_before: null })).toBe("recovery_wait");
  expect(effectiveRunStatus({ status: "recovery_wait", recovery_wait_cause: "retained_recovery_exhausted" })).toBe("retained_recovery_unknown");
});

it.each([
  ["2099-01-01T00:00:00Z", "codex_idle_stall_retrying", "Codex idle stall retrying", false],
  ["2020-01-01T00:00:00Z", "codex_idle_stall_retrying", "Codex idle stall retrying", false],
  [null, "codex_idle_stall_held", "Codex idle stall needs decision", true],
  [undefined, "codex_idle_stall_unknown", "Codex idle stall timing unknown", false],
  ["invalid", "codex_idle_stall_unknown", "Codex idle stall timing unknown", false],
] as const)("Codex idle stall normalizes timing %s honestly", (stamp, status, label, attention) => {
  const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "codex_idle_stall", recovery_retry_not_before: stamp };
  expect(effectiveRunStatus(input)).toBe(status);
  expect(parkLabel(input)).toBe(label);
  expect(needsHumanAttention(status)).toBe(attention);
  expect(runStatusTone(status, null)).toBe("warning");
  const badge = runBadge(input, NOW);
  expect(badge).toMatchObject({ label, tone: "warning", pulse: false });
  expect(badge.kind === "badge" && badge.title).not.toMatch(/requeues|episode|Used:|Remaining:/);
  expect(effectiveRunStatus({ ...input, status: "running" })).toBe("running");
});

describe("checkpoint publication withheld (issue #4257, api-contract fixture)", () => {
  // The literals are apitypes.ReasonCheckpointPublicationWithheld and
  // apitypes.HintCheckpointPublicationWithheld; api/cmd/uzi TestCheckpointPublicationWithheldFixtureRenders
  // checks the fixture against the Go constants.
  const reason = "checkpoint publication is withheld by a secret-scan restriction; new work stays on the worker until it is resolved";
  const hint = "an eligible finding reaches the lead at its next work-turn boundary, subject to the existing safety checks and the shared attempt cap; the done-point fallback remains subject to its safety checks and the same cap; `uzi run follow-up` can give the agent owner guidance";
  const withheld = run({ status: "running", health: "publication_withheld", health_reason: withheldFixture.health_reason, health_since: withheldFixture.health_since });

  it("labels the flag and keeps the fixture reason exact", () => {
    expect(withheldFixture.health).toBe("publication_withheld");
    expect(withheldFixture.health_reason).toBe(reason);
    expect(healthFlagLabel("publication_withheld")).toBe("publication withheld");
    expect(shouldShowHealthFlag("publication_withheld", "running")).toBe(true);
  });
  it("pins the mirrored hint literal and returns it only for this health", () => {
    expect(PUBLICATION_WITHHELD_HINT).toBe(hint);
    expect(healthHint(withheld)).toBe(hint);
    for (const h of ["ok", "stalled", "looping", "slow", "waiting_worker", "approval_idle", "waiting_account_cooldown"] as const) {
      expect(healthHint({ health: h })).toBeNull();
    }
  });
  it("renders a warning flag on a running run, not a waiting state", () => {
    const badge = healthBadge(withheld, NOW);
    expect(badge).toMatchObject({ kind: "badge", tone: "warning", title: reason });
    expect(badge && badge.kind === "badge" && badge.label).toMatch(/^⚠ publication withheld/);
    expect(isAccountCooldownWaiting(withheld)).toBe(false);
  });
});

// Issue #3250: the non-completion hold set is one table (NON_COMPLETION_HOLDS) pinned against
// fixtures/hold-reasons/presentation.json, which the Go CLI test reads too.
describe("non-completion holds (fixtures/hold-reasons/presentation.json)", () => {
  it("every fixture row agrees on predicates, tone, label and overlay", () => {
    let visited = 0;
    for (const c of holdPresentation) {
      visited++;
      expect([c.reason, isNonCompletionHold(c.reason)]).toEqual([c.reason, c.non_completion]);
      expect([c.reason, isOwnerResumableHold(c.reason)]).toEqual([c.reason, c.owner_resumable]);
      expect([c.reason, runStatusTone(c.reason, null)]).toEqual([c.reason, c.tone]);
      expect([c.reason, RUN_STATUS_TONES[c.reason]?.tone]).toEqual([c.reason, c.tone]);
      const held = { status: "paused", hold_reason: c.reason };
      expect([c.reason, effectiveRunStatus(held)]).toEqual([c.reason, c.reason]);
      expect([c.reason, parkLabel(held)]).toEqual([c.reason, c.web_label]);
      // Per-surface behavior of each pre-existing reason, pinned (the old sites disagreed on membership).
      expect([c.reason, completionPanelEarlyReturn(held)]).toEqual([c.reason, c.completion_panel_early_return]);
      expect([c.reason, historyShowsParkLabel(held)]).toEqual([c.reason, c.history_park_label]);
      expect([c.reason, offersOwnerActionsLink(held)]).toEqual([c.reason, c.owner_actions_link]);
      const heldPaused = completionPanelHeld(held);
      const heldQueued = completionPanelHeld({ status: "queued", hold_reason: c.reason });
      expect([c.reason, heldPaused, heldQueued]).toEqual([
        c.reason,
        c.completion_panel_held_deny === "never",
        c.completion_panel_held_deny !== "always",
      ]);
    }
    expect(visited).toBe(holdPresentation.length);
    expect(visited).toBeGreaterThan(0);
    // The table and the fixture name the same reasons, so neither can grow alone.
    expect(Object.keys(NON_COMPLETION_HOLDS).sort()).toEqual(holdPresentation.map((c) => c.reason).sort());
  });

  it("a hold_reason on a non-paused run is not overlaid, and unlisted holds are not in the set", () => {
    expect(effectiveRunStatus({ status: "running", hold_reason: "run_override_unavailable" })).toBe("running");
    for (const r of ["completion_blocked", "budget_exhausted", "weekly_reserve", "provider_outage", "", null, undefined]) {
      expect(isNonCompletionHold(r)).toBe(false);
      expect(isOwnerResumableHold(r)).toBe(false);
    }
  });

  it("run_override_unavailable is a static warning badge that needs the owner", () => {
    const b = runBadge(run({ status: "paused", hold_reason: "run_override_unavailable" }), NOW);
    expect(b).toMatchObject({
      kind: "badge",
      label: "model choice unavailable: owner hold",
      tone: "warning",
      pulse: false,
    });
    expect(needsHumanAttention("run_override_unavailable")).toBe(true);
    // The credential holds clear by Enable or a credential add, so they are not a needs-you state.
    expect(needsHumanAttention("credential_disabled")).toBe(false);
    expect(needsHumanAttention("credentials_reset")).toBe(false);
  });

  it("provider_not_granted is a static warning badge that needs the owner and is owner-resumable (PRD #4540)", () => {
    const b = runBadge(run({ status: "paused", hold_reason: "provider_not_granted" }), NOW);
    expect(b).toMatchObject({
      kind: "badge",
      label: "provider access revoked: owner hold",
      tone: "warning",
      pulse: false,
    });
    expect(needsHumanAttention("provider_not_granted")).toBe(true);
    expect(isOwnerResumableHold("provider_not_granted")).toBe(true);
    // The stale binding is final, so it stays non-resumable next to the new resumable hold.
    expect(isOwnerResumableHold("provider_binding_stale")).toBe(false);
  });

  it("phase_switch_unavailable is a static warning badge that needs the owner", () => {
    const b = runBadge(run({ status: "paused", hold_reason: "phase_switch_unavailable" }), NOW);
    expect(b).toMatchObject({
      kind: "badge",
      label: "planning switch unavailable: owner hold",
      tone: "warning",
      pulse: false,
    });
    expect(needsHumanAttention("phase_switch_unavailable")).toBe(true);
  });
});

it.each(["source_end_declined", "private-unknown-detail", null] as const)("board badge renders only closed source-end detail %s", detail => {
  const input = { ...run({ status: "recovery_wait" }), recovery_wait_cause: "retained_recovery_adoption_failed", recovery_wait_detail: detail, recovery_retry_not_before: "2099-01-01T00:00:00Z" };
  const badge = runBadge(input as unknown as Parameters<typeof runBadge>[0], NOW);
  expect(badge.kind).toBe("badge");
  if (badge.kind !== "badge") throw new Error("expected badge");
  expect(badge.pulse).toBe(false);
  if (detail === "source_end_declined") {
    expect(badge.title).toMatch(/earlier flight declined source-use end/);
    expect(badge.title).toMatch(/unchanged worker registration is refused \(409\)/);
    expect(badge.title).toMatch(/guarded attempt/);
    expect(badge.title).toMatch(/verified backup/);
  } else {
    expect(badge.title).toMatch(/retained adoption failed/);
    expect(badge.title).not.toContain("private-unknown-detail");
  }
  expect(badge.title).toMatch(/no scheduled retry/);
});
