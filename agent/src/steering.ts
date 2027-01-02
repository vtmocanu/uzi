// The steering channel (PRD #4 §Workflow: plan gate, follow-ups, cancel).
//
// One run has one poller of the read-only `GET /inputs`. It holds each batch until
// ACK, routing and applied receipt settle, then reads again. It routes by kind:
//
//   approve_plan / reject_plan  → resolves the plan-gate verdict the executor awaits
//                                 (issue #1604: on a receipted read an approve is applied only
//                                 once a gate takes it; one disposed of as stale or superseded
//                                 is settled through /inputs/discarded, which the server never
//                                 counts as approval, or left unapplied by an api without that
//                                 route. A reject is applied only with the run's plan_rejected
//                                 `failed` transition, server-side. Residual: an older api's
//                                 consume-on-read GET has already applied every row it returns,
//                                 so a stale approve read that way stays recorded as approval;
//                                 the worker ignores it here and says so on the feed)
//   revise_plan                 → (PRD #41) enqueues the user's feedback for a plan
//                                 revision round and wakes the gate; the executor runs
//                                 a fresh plan turn and gates again (issue #1604: the
//                                 revise is applied only once its revised plan is
//                                 persisted, so an interruption before that replays it)
//   cancel                      → aborts the run's AbortController (the SDK executor's
//                                 watchdog trips on ctx.signal → the turn ends with
//                                 "run cancelled") AND resolves any pending verdict
//   follow_up                   → queued FIFO, injected into the NEXT loop turn via
//                                 SDK session resume (bottega's model — no mid-turn
//                                 injection)
//
// The verdict is buffered if it arrives before the executor reaches the gate, so
// there is no lost-wakeup race between "post awaiting_approval" and "await verdict".
//
// PRD #41 plan revision (Decisions 2 & 3): the gate can be re-entered N times (one per
// revision round) under a SINGLE approval budget. Every buffered verdict and queued
// revise carries the GATE EPOCH it arrived under — the monotonic counter the gate bumps
// (bumpEpoch) at each awaiting_approval (re-)report. awaitGateEvent(epoch) applies only
// events stamped at that epoch (cancel is epoch-exempt), so a verdict written against a
// stale plan version is discarded with a feed notice rather than acting on the wrong
// plan. A current-epoch revise beats a current-epoch approve/reject, so a batched
// [revise, approve] yields one revision round and a fresh gate — never an approve of the
// pre-feedback plan.
//
// PRD #1795: on a human-gated claim a verdict row carrying the api's gate binding is matched by
// REVISION instead: a bound(N) verdict acts only at the gate whose applied awaiting_approval ACK
// confirmed revision N (setGateRevision), bypassing the epoch and the #1604 replay cutoff; an
// unbound approve (sent while no gate was visible) is disposed of; an unbound reject or revise and
// every legacy row keep the epoch rules above; a malformed binding fails closed.

import { RequestError, type InputReceipt, type PlanCrossCheckFindings, type WorkerClient } from "./client.js";
import type { FollowUpOutcome } from "./executor.js";
import type { GracefulShutdownCheckpoint } from "./harness.js";
import { InclusionReporter } from "./inclusion-reporter.js";
import type { Logger } from "./log.js";
import { parseAgentSelection, type AgentSelectionParse, type Milestone, type UserInput } from "./protocol.js";
import { errMessage, sleep } from "./util.js";

type CanonicalPlanApproval = {
  plan: string;
  milestones: Milestone[];
  candidate_digest: string;
  claimGeneration: number;
};

/** The outcome of the plan-approval gate. On approve, `selection` is the parsed
 *  `approve_plan` body (PRD #37): the executor resolves it against the run's
 *  detected roster (absent → run default; malformed → own, never repo). A `revise`
 *  (PRD #41) carries revision feedback and re-enters the gate. External steering
 *  constructs only the human variant; automatic provenance is worker-only and has
 *  no input receipt to settle (approve/reject/cancel are terminal; revise is not). */
export type PlanVerdict =
  | { kind: "approve"; approval?: "human"; selection: AgentSelectionParse;
      /** Presented canonical candidate, carried only after the human gate approves it. */
      canonical?: CanonicalPlanApproval }
  | {
      kind: "approve";
      approval: "cross_check";
      /** Worker-local, best-effort advice; never part of the canonical bundle. */
      findings?: PlanCrossCheckFindings | null;
      selection: AgentSelectionParse;
      /** One server-normalized candidate, delivered only after exact approval and durable applied ACK.
       * Consumers must adopt plan and milestones together; no local candidate fallback. */
      canonical: CanonicalPlanApproval;
    }
  | {
      kind: "approve";
      /** Not an approval: the checker still asked for changes after its last round, and the server
       * permits an issues-mode run to implement the stored plan. Worker-local, never sent; it
       * passes the gate so that the executor starts implementing. */
      approval: "cross_check_exhausted";
      /** The last round's findings are never given to the author. */
      findings?: never;
      selection: AgentSelectionParse;
      canonical: CanonicalPlanApproval;
    }
  | { kind: "reject"; reason: string; sourceGateRevision?: number;
      /** Issue #5068: set only by the worker's own plan-approval expiry once the server ended the run
       *  `cancelled` (terminal_outcome plan_expiry). The reject is then a local unwind: the run's
       *  terminal state is already persisted, so no terminal report follows. `gateRevision` is the
       *  gate the expiry was applied against. */
      expiry?: { gateRevision: number } }
  | { kind: "cancel" }
  | { kind: "revise"; automatic?: false; feedback: string; inputId?: number; sourceGateRevision?: number }
  | { kind: "revise"; automatic: true; feedback: string; round: number;
      items?: PlanCrossCheckFindings["items"]; inputId?: never };

/** The resolution of an ask_user park (PRD #88 M1). `cancel` is the same abort the
 *  plan gate sees; it is question-identity-exempt and always wins. */
export type AnswerVerdict =
  { kind: "answer"; answers: string[] } | { kind: "cancel" };

export interface SteeringOptions {
  /** Observe authenticated cancellation before synchronous model/lifecycle abort listeners. */
  onCancel?: () => void;
  /** Issue #5068: the server answered /inputs with terminal_cancelled whose terminal_outcome is
   *  plan_expiry. Called instead of `onCancel`, so the runner records the server-driven provenance
   *  without observing an owner cancellation. */
  onPlanExpiry?: () => void;
  /** Injectable sleep so tests can drive the poll loop deterministically. */
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  /** PRD #41: emit a short feed notice (as a worker `status` message) when a verdict
   *  or revision is DISCARDED for being stamped against a stale plan version. Injected
   *  by the runner (wired to the batcher) so the channel never reaches into runner
   *  internals; optional so tests can omit it. */
  notify?: (text: string) => void;
  /** PRD #517 M3: injectable clock so the interactive follow-up park's idle window is
   *  provable without real time (mirrors ChatSteeringOptions.now). Default Date.now. */
  now?: () => number;
  /** PRD #1247 M5b: the claim-lane generation THIS claim holds. A `credential_switch {generation}`
   *  signal on an /inputs poll is acted on ONLY when its generation === this value — a signal for a
   *  superseded (already-reclaimed) claim is ignored. Absent ⇒ 0, which no real fenced claim uses,
   *  so a channel constructed without it never trips a switch (the behaviour of every test and
   *  chat path that omits it). Threaded from the flight by the runner. */
  claimGeneration?: number;
  /** Issue #1673: how long a routed batch may wait for its applied receipt on the active claim
   *  before the channel gives up (default ACTIVE_APPLY_DEADLINE_MS). Injectable for tests. */
  receiptDeadlineMs?: number;
  /** Issue #1604: the server's GET /inputs page size (default REPLAY_PAGE_LIMIT). Injectable so a
   *  test can match a FakeApi inputPageSize. */
  replayPageLimit?: number;
  /** Issue #3974: the bound on the one cancel probe a poll makes while a credential switch is
   *  withheld (default WITHHELD_SWITCH_CANCEL_PROBE_MS). Injectable for tests. */
  withheldSwitchCancelProbeMs?: number;
}

/** Issue #3974: default bound for the withheld-switch cancel probe. */
const WITHHELD_SWITCH_CANCEL_PROBE_MS = 5000;

/** Feed notices for events discarded because they were written against a plan version
 *  that has since been revised (PRD #41 Decision 3). */
const STALE_APPROVE_NOTICE =
  "Approval ignored — the plan changed; re-send if you still want it.";
const STALE_REJECT_NOTICE =
  "Rejection ignored — the plan changed; re-send if you still want it.";
const STALE_REVISE_NOTICE =
  "Feedback ignored — it was written against an older plan version; re-send it.";
/** Issue #1604: a replayed gate verdict created before the plan this claim offers was shown (the
 *  claim's resume_plan_at). The plan may not have changed at all (it can be re-presented
 *  unchanged), so the epoch notices would be false. */
const REPLAY_STALE_VERDICT_NOTICE =
  "A plan verdict sent before this plan was shown was ignored — re-send it if you still want it.";
const REPLAY_STALE_REVISE_NOTICE =
  "Plan feedback sent before this plan was shown was ignored — re-send it if you still want it.";
/** Issue #1604: a replayed approve or reject on a claim that cannot say when its plan was shown (no
 *  usable resume_plan_at). It may well have been sent for this very plan, so the replay notice's
 *  "before this plan was shown" could be false; only that its plan is unknown is certain. */
const REPLAY_UNJUDGED_NOTICE =
  "Could not confirm which plan this verdict was for — it was ignored; re-send it if you still want it.";
/** Issue #1604: a stale approve an older api consumed on read (no receipts). The server applied it
 *  when it returned it, so it already counts as the human approval and cannot be withdrawn. No
 *  timing is claimed: on an unjudged claim (the usual legacy case) when it was sent is unknown. */
const LEGACY_RECORDED_APPROVE_NOTICE =
  "A plan approval was already recorded by the server and could not be withdrawn — cancel the run if it should not proceed.";
/** Issue #1604: a revise or reject that arrives once an approve was taken can never act; re-sending
 *  it would be ignored the same way, so the notice names the one input that still stops the run. */
const APPROVED_REVISE_NOTICE =
  "The plan is already approved — this revision request was ignored; cancel the run to stop it.";
const APPROVED_REJECT_NOTICE =
  "The plan is already approved — this rejection was ignored; cancel the run to stop it.";
/** Issue #1604: a gate verdict that arrives after the gate closed on a reject, a timeout or a cancel. */
const GATE_CLOSED_NOTICE = "The plan gate has already closed — this plan verdict was ignored.";
/** PRD #88: an answer naming a question that is no longer the open one. The common
 *  cause is benign — a Slack reply to question N arriving after the lead asked N+1. */
const STALE_ANSWER_NOTICE =
  "Answer ignored — it was written against an earlier question; re-send it.";

/**
 * Parse an `answer` input body (PRD #88 M1): JSON `{ question_id, answers }`.
 *
 * Rejects rather than defaulting, deliberately unlike parseAgentSelection's
 * fallback-to-`own`. There, a fallback picks a genuinely safe default. Here the
 * payload's entire job is to say WHICH question is being answered, so an
 * unidentifiable answer has no safe reading — accepting one would resolve whatever
 * question happened to be open with text written for a different one.
 */
function parseAnswerBody(
  body: string | null | undefined,
): { answers: string[]; questionId: string } | undefined {
  if (!body || !body.trim()) return undefined;
  let raw: unknown;
  try {
    raw = JSON.parse(body);
  } catch {
    return undefined;
  }
  if (!raw || typeof raw !== "object") return undefined;
  const rec = raw as Record<string, unknown>;
  const questionId =
    typeof rec["question_id"] === "string" ? rec["question_id"].trim() : "";
  if (questionId === "") return undefined;
  const rawAnswers = rec["answers"];
  const answers = Array.isArray(rawAnswers)
    ? rawAnswers.filter((a): a is string => typeof a === "string")
    : [];
  return { answers, questionId };
}

/**
 * PRD #1190 M2: the abort reason a `now` pause uses to drop the in-flight turn. DISTINCT
 * from the steering cancel (which aborts with the default AbortError and makes the executor
 * throw Error(REASON_CANCELLED) → a `failed`/`cancelled` terminal): a pause-now must PARK the
 * run, not fail it. `route("pause","now")` aborts the shared controller WITH this as the abort
 * reason; the executor's cancel listener reads `signal.reason instanceof PauseNowSignal` and
 * trips the turn so driveTurn throws a fresh PauseNowSignal, which the implement loop's turn
 * catch takes to the pause-park path instead of the terminal cancel/failure path.
 *
 * Modeled on LimitReachedError (exported; constructed here, `instanceof`-tested and thrown in
 * sdk-executor.ts, and `instanceof`-tested in runner.ts) so it crosses files and knip sees a
 * live consumer of the export.
 */
/** A handle on a counted credential-switch hold (SteeringChannel.holdCredentialSwitch). */
export interface CredentialSwitchHold {
  /** Whether a switch generation is latched on the channel. */
  latched(): boolean;
  /** Close once (a second close is a no-op). At depth 0, `service: true` trips a latched switch
   *  synchronously; `service: false` discards the latch. */
  close(opts: { service: boolean }): void;
  /** Resolves once a matching switch latches under this hold (an /inputs switch, a report-ACK
   *  credentialSwitch, or a receipt refusal). Fresh per handle; already resolved when a latch
   *  exists as the handle opens. Never rejects; a close without a latch leaves it pending. */
  whenLatched(): Promise<void>;
}

/** The sticky pause mode (see SteeringChannel.getPauseMode): an owner `milestone`/`now` pause, the
 *  sweep's `wall` park (PRD #1497), the worker-local `disk` stop (PRD #1809 D4), or none. */
/** What can revoke the checkpoint-authority controller (SteeringChannel.revokedBy). */
type StopRevoker = "switch" | "fence" | "shutdown" | "disk" | "cancel" | "terminal";

/** Settled switch op ids remembered for the late-poll guard. */
const SETTLED_OPS_MAX = 16;

export type PauseMode = "milestone" | "now" | "wall" | "disk" | null;

export class PauseNowSignal extends Error {
  constructor() {
    super("run paused (now)");
    this.name = "PauseNowSignal";
  }
}

/**
 * PRD #1247 M5b: the abort/interrupt a held-state CREDENTIAL SWITCH uses to release the claim.
 * A pending switch for THIS claim's generation is delivered on an /inputs poll
 * (`credential_switch {generation}`); the poll loop trips the shared controller with this as the
 * abort reason (so the executor's cancel listener maps it to REASON_CREDENTIAL_SWITCH → a fresh
 * CredentialSwitchSignal from tripError, DISTINCT from both the cancel path and the pause path),
 * invokes the re-armable onCredentialSwitch interrupt, AND rejects any parked gate/answer/
 * follow-up waiter with this error so a run idling at the plan gate / a question / a follow-up
 * (no live SDK turn to abort) is released too. It reaches executeClaim's catch chain, which enters
 * the two-phase local release (enterCredentialSwitch) instead of failing the run — the claim is
 * handed back to the server for a reclaim on the newly-chosen token.
 *
 * Modeled on PauseNowSignal (exported; constructed here, `instanceof`-tested and thrown in
 * sdk-executor.ts, and `instanceof`-tested in runner.ts) so it crosses files and knip sees a live
 * consumer of the export.
 */
export class CredentialSwitchSignal extends Error {
  constructor() {
    super("run released for a credential switch");
    this.name = "CredentialSwitchSignal";
  }
}

/** Issue #1604: why a gate verdict is disposed of: written against an earlier gate epoch of this
 *  claim; created before the plan this resumed claim offers was shown; replayed on a claim that
 *  cannot say when that was (unjudged); arrived after the gate closed; or replaced in the buffer by
 *  a newer verdict at the same epoch. */
type StaleWhy = "epoch" | "replay" | "unjudged" | "closed" | "superseded" | "unbound" | "malformed";

/**
 * PRD #1795 (D3): the gate binding a verdict row carries.
 *  - `bound`: stamped with the gate revision the human saw; taken ONLY at the gate whose confirmed
 *    revision equals it, whatever the epoch or the replay cutoff says.
 *  - `unbound`: sent while no gate was visible. An unbound approve can never act on a human-gated
 *    claim (disposed of on arrival); an unbound reject or revise keeps the legacy handling (A2).
 *  - `legacy`: no binding recorded (an older api, a pre-migration row): today's epoch and
 *    replay-cutoff handling, unchanged.
 *  - `malformed`: any other shape. Fails closed: never treated as legacy.
 */
type GateBinding =
  | { kind: "legacy" }
  | { kind: "unbound" }
  | { kind: "bound"; revision: number }
  | { kind: "malformed" };

const LEGACY_BINDING: GateBinding = { kind: "legacy" };

/** PRD #1795 (D3): read a row's binding, fail closed. Only a row with NEITHER key is legacy; an
 *  unknown `gate_binding`, `bound` without a positive integer revision, or a revision without
 *  `bound` (including an `unbound` row carrying one, or an explicit null) is malformed. */
function parseGateBinding(row: { gate_binding?: unknown; gate_revision?: unknown }): GateBinding {
  const hasBinding = row.gate_binding !== undefined;
  const hasRevision = row.gate_revision !== undefined;
  if (!hasBinding && !hasRevision) return LEGACY_BINDING;
  if (row.gate_binding === "unbound" && !hasRevision) return { kind: "unbound" };
  const rev = row.gate_revision;
  if (row.gate_binding === "bound" && typeof rev === "number" && Number.isSafeInteger(rev) && rev > 0)
    return { kind: "bound", revision: rev };
  return { kind: "malformed" };
}

/** PRD #1795: an approve sent while no plan was awaiting approval (an unbound approve on a
 *  human-gated claim). It can never act on a gate presented later (B5). */
const UNBOUND_APPROVE_NOTICE =
  "Approval ignored — it was sent while no plan was awaiting approval; approve the plan once it is shown.";
/** PRD #1795: a verdict whose gate binding cannot be read. Never treated as legacy. */
const MALFORMED_BINDING_NOTICE =
  "A plan verdict with an unreadable gate binding was ignored — re-send it if you still want it.";

/** Issue #1604: a notice for a buffered reject replaced by a newer verdict at the same gate epoch. */
const SUPERSEDED_REJECT_NOTICE = "an earlier plan rejection was superseded by a newer verdict";
/** Issue #1604: the status line a resumed claim emits once while the inputs sent before the
 *  release cannot be read (the plan is not offered until they are). */
const DELIVERY_WAIT_NOTICE =
  "waiting to read plan-gate inputs sent before the claim was released — the plan is not offered for approval until they are read";
/** Issue #1604: consecutive transient GET/ACK failures before DELIVERY_WAIT_NOTICE. */
const DELIVERY_NOTICE_AFTER = 3;
/** Issue #1604: the reason the runner's plan-approval timeout rejects the gate with. */
export const PLAN_APPROVAL_TIMEOUT_REASON = "plan approval timed out";

/** Issue #1604: an RFC 3339 timestamp (up to nanosecond precision, `Z` or a numeric offset) as
 *  integer nanoseconds since the epoch, or undefined when it does not parse. Date.parse alone keeps
 *  only milliseconds, which would tie two instants the server orders apart. */
function rfc3339Nanos(value: string | null | undefined): bigint | undefined {
  if (typeof value !== "string") return undefined;
  const m = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/i.exec(value.trim());
  if (!m) return undefined;
  const seconds = Date.parse(`${m[1]}${m[3]!.toUpperCase()}`);
  if (Number.isNaN(seconds)) return undefined;
  return BigInt(seconds) * 1_000_000n + BigInt((m[2] ?? "").padEnd(9, "0"));
}

/** Issue #1604: the first read of a resumed claim's inputs could not complete. `definitive` is a
 *  protocol failure (an invalid body, a non-fence 4xx on an active claim); otherwise the bounded
 *  transient retry gave up. The runner fails the run on the first and parks it on the second. */
export class GateInputDeliveryError extends Error {
  constructor(readonly definitive: boolean, message: string) {
    super(message);
    this.name = "GateInputDeliveryError";
  }
}

/** Issue #1604: a 200 whose body is not a valid input list or receipt. */
class InvalidInputResponse extends Error {
  constructor(message: string) {
    super(message);
    this.name = "InvalidInputResponse";
  }
}

/** Issue #1673: the most ids one /inputs/ack or /inputs/applied accepts (validInputIDs). */
const MAX_INPUT_BATCH = 1000;
/** Issue #1604: the most rows one receipted GET /inputs returns, the LIMIT of
 *  api/internal/store/queries/runtime.sql ListReplayRunInputs. A page this full may have unread
 *  rows behind it, so only a shorter page can complete initial delivery. Pinned to the server by
 *  api/internal/store/replay_page_limit_test.go. */
const REPLAY_PAGE_LIMIT = 1000;
/** Issue #1673: applied attempts a stopping channel makes for a routed batch before it leaves
 *  the batch to the next claim (which replays it: at-least-once across claims). */
const STOP_APPLY_ATTEMPTS = 3;
/** Issue #1673: consecutive failed applied attempts on an ACTIVE claim before the channel gives
 *  up. A state report waits on the applied receipt, so an unbounded retry would hold it forever. */
const ACTIVE_APPLY_ATTEMPTS = 30;
/** Issue #1673: the same bound in elapsed time, from routing. An applied request can itself take
 *  a full HTTP timeout, so the attempt count alone could hold a report for many minutes. */
const ACTIVE_APPLY_DEADLINE_MS = 60_000;

/** Issue #1673: the applied receipt for a routed batch could not be confirmed. State reports
 *  waiting on it and parked gates reject with this error so the runner can report failure.
 *  The source rows stay unapplied for a later claim to replay. */
class InputReceiptError extends Error {
  /** `definitive`: the api refused the APPLIED, so it will never land. Otherwise (a deadline or attempt-bound give-up) the
   *  outcome is uncertain: the APPLIED may still commit. */
  constructor(message: string, readonly definitive: boolean) {
    super(message);
    this.name = "InputReceiptError";
  }
}

/** Issue #1673: a receipt said this claim was released or superseded (or the run is terminal).
 *  The old flight ends; runner state reports check the local fence on entry and after waiting
 *  for receipt settlement. */
class ClaimFencedSignal extends Error {
  constructor(readonly reason: string) {
    super(`input claim is no longer active (${reason})`);
    this.name = "ClaimFencedSignal";
  }
}

/** Issue #1673: the claim fence a failed receipt names: a 409's `reason` ("" for a row-state
 *  conflict), a typed 404's `reason` ("stale": the run is not this worker's), undefined for
 *  anything else. Only the new route's typed body fences a claim: an untyped 404 (an api pod that
 *  predates the route, mid-roll) is an availability error and is retried. */
function receiptFenceReason(err: unknown): string | undefined {
  if (!(err instanceof RequestError) || (err.status !== 409 && err.status !== 404)) return undefined;
  let reason: unknown;
  try {
    reason = (JSON.parse(err.body) as { reason?: unknown }).reason;
  } catch {
    reason = undefined;
  }
  if (err.status === 404) return reason === "stale" ? "stale" : undefined;
  return typeof reason === "string" ? reason : "";
}

/** Issue #1673: a state report was interrupted (cancel, pause, switch or its own abort) while a
 *  routed input's applied receipt was still uncertain. Thrown instead of letting the report go
 *  out, since the server's guard would not yet see the input as applied. */
class ReceiptWaitInterrupted extends Error {
  constructor(readonly interruption: unknown) {
    super(`state report interrupted while an operator input's applied receipt was uncertain: ${errMessage(interruption)}`);
    this.name = "ReceiptWaitInterrupted";
  }
}

/** A 4xx that no retry of the same ids can fix. 404/405 (a route an older api pod lacks), 408
 *  and 429 are availability errors and retry like a 5xx. */
function definitiveReceiptError(err: unknown): boolean {
  return err instanceof RequestError && err.status >= 400 && err.status < 500 &&
    ![404, 405, 408, 429].includes(err.status);
}

/** A fenced claim ends the old flight, except a pending credential switch, whose own signal
 *  (on the next GET) releases the claim, and which may yet fail and leave the claim active. */
function endsFlight(reason: string | undefined): boolean {
  return reason === "released" || reason === "stale";
}

/** Issue #1673: a receipt response is trusted only when every row is well formed and the ids
 *  are exactly the held batch; anything else is retried like a lost reply. */
function validInput(input: unknown): input is UserInput {
  if (!input || typeof input !== "object") return false;
  const row = input as Partial<UserInput>;
  return Number.isSafeInteger(row.id) && row.id! > 0 && typeof row.kind === "string" &&
    (row.body === undefined || row.body === null || typeof row.body === "string");
}

function validBatch(inputs: unknown): inputs is UserInput[] {
  return Array.isArray(inputs) && inputs.every(validInput) &&
    new Set(inputs.map((input) => input.id)).size === inputs.length;
}

function validReceipt(receipt: InputReceipt | null | undefined, ids: number[]): boolean {
  if (typeof receipt?.active !== "boolean" || !validBatch(receipt.inputs) || receipt.inputs.length !== ids.length)
    return false;
  const expected = new Set(ids);
  return receipt.inputs.every((input) => expected.delete(input.id)) && expected.size === 0;
}

/** Cap on the total size of one batch of owner follow-ups delivered in a single turn. Matches the
 *  server's answer-submission limit (maxAnswerBodyRunes × maxAnswerCount in
 *  api/internal/workersvc/service.go). Counted in Unicode code points (followUpRunes) over the trimmed
 *  bodies as queued; the fence markup the prompt adds is excluded. A standalone TS constant: no
 *  cross-language sharing. */
export const MAX_FOLLOW_UP_BATCH_RUNES = 40000;

/** Code points in `body`: the one counting rule for the follow-up batch cap, for the steering
 *  channel and any executor-side batch fill (UTF-16 length would double-count astral characters). */
export function followUpRunes(body: string): number {
  return [...body].length;
}

/** Issue #3149: cap on the number of earlier owner follow-ups a reviewed-plan resume replays. The
 *  rune budget (MAX_FOLLOW_UP_BATCH_RUNES) counts body text only, so without an entry cap 40000
 *  one-character follow-ups would read "complete" yet render about 11M characters of per-entry
 *  framing. With the 40000-rune body budget this bounds the rendered history at roughly body budget
 *  + 100 x per-entry framing; chosen above the ~40 binding follow-ups in the #3149 incident run. */
export const MAX_PRIOR_OWNER_HISTORY_ENTRIES = 100;

/** Issue #3149: what a claim knows about the owner follow-ups earlier claims consumed. */
export type PriorOwnerHistory =
  | { status: "complete"; entries: readonly { id: number; body: string }[] }
  | { status: "unavailable" }
  | { status: "over_bound" };

/** Issue #5065: whether the history POSITIVELY shows that no earlier owner follow-up was ever consumed. An
 *  unavailable or over-bound history, or a non-empty one, is false (fail closed). */
export function ownerHistoryProvenEmpty(history: PriorOwnerHistory): boolean {
  return history.status === "complete" && history.entries.length === 0;
}

export class SteeringChannel {
  private stopped = false;
  private loop: Promise<void> | undefined;
  /** Issue #5068: quiesce() asks the poll loop to park between ticks. `parkedNow` is true while it is parked;
   *  `parkWake` releases it (resume() or stop()); `quiesceWaiters` are the callers waiting for the park. */
  private quiesceRequested = false;
  private parkedNow = false;
  private parkWake: (() => void) | undefined;
  private readonly quiesceWaiters: (() => void)[] = [];
  /** Set once pollLoop() has exited for good (a terminal lifecycle abort or shutdown breaks it without stop()). */
  private loopEnded = false;
  private readonly followUps: { id: number; body: string }[] = [];
  /** Issue #1660: the run's operator constraints, oldest first: the follow-ups earlier claims
   *  consumed (seedOperatorConstraints, from GET /follow-ups, before start), then every
   *  follow-up this claim receives (recorded on route, after an active ACK receipt). Never shifted, so the lead's FIFO delivery (followUps) is untouched and each
   *  later subagent dispatch gets the whole set (the Agent guard reads it via
   *  operatorConstraints). All follow-ups, not a subset: the operator has no way to tag a
   *  safety constraint today. */
  private readonly receivedFollowUps: { id: number; body: string }[] = [];
  /** Issue #1660: ids seeded from earlier claims, so a row the live drain also returns is
   *  recorded once. */
  private readonly seededFollowUpIds = new Set<number>();
  /** IDs queued for the lead on this claim; replayed ACK responses route once. */
  private readonly leadQueuedIds = new Set<number>();
  /** Issue #1673: every input id this channel has routed. A batch replayed on the same claim
   *  (its applied receipt was given up) is ACKed and applied again but never routed twice. */
  private readonly routedIds = new Set<number>();
  /** Issue #1660: set when the claim-time reload of earlier follow-ups failed. The earlier
   *  constraints are then unknown, so operatorConstraints reports null and the Agent guard
   *  denies every dispatch for this claim. */
  private operatorConstraintsLost = false;
  /** Issue #3149: the earlier-claim owner follow-ups that were consumed and need no re-delivery,
   *  recorded once by recordPriorOwnerHistory; undefined until then. */
  private priorHistory: { status: "complete"; entries: { id: number; body: string }[] } | { status: "over_bound" } | undefined;
  /** Issue #1673: the one input batch in flight. No newer GET replaces it until its ACK and
   *  applied receipts settle: "ack" retries the same ids, "routed" is serviced by the waiters
   *  on the tick that routed it, "applied" retries the applied receipt without rerouting. */
  private held: { ids: number[]; phase: "ack" | "routed" | "applied"; hasFollowUp: boolean; heldAt: number; routedAt?: number } | undefined;
  /** Consecutive failed ACK attempts for the held batch; bounded like the applied receipt. */
  private ackFailures = 0;
  /** Applied attempts made since stop(); bounded by STOP_APPLY_ATTEMPTS. */
  private stopApplyAttempts = 0;
  /** Consecutive failed applied attempts on the active claim; bounded by ACTIVE_APPLY_ATTEMPTS. */
  private applyFailures = 0;
  /** Set once the applied receipt is given up on an active claim; every later wait throws it. */
  private receiptFailure: InputReceiptError | undefined;
  /** Why the flight ended from this channel (a given-up receipt or a fenced claim): a park
   *  armed after that rejects at once instead of waiting on a poll loop that has stopped. */
  private flightEnded: Error | undefined;
  private readonly receiptWaiters: Array<{ resolve: () => void; reject: (err: Error) => void; switchOutcome: boolean }> = [];
  private readonly receiptDeadlineMs: number;
  /** Why this flight was fenced (released | stale), once it was; the runner then stops quietly. */
  private fence: string | undefined;
  /** Which request the poll loop is making, so a failure is attributed to the right lane. */
  private requestStage: "get" | "ack" | "applied" = "get";

  // --- Issue #1604: plan-gate input receipts --------------------------------------------------
  // A receipted approve_plan, reject_plan or revise_plan input id is tracked apart from the generic
  // `held` batch (whose applied request never carries it), in exactly one of these states:
  //  (i)   awaitingGateIds: awaiting its result. A buffered approve not yet taken by a gate; a revise
  //        queued or taken whose revised plan is not yet confirmed persisted; every actionable
  //        reject, buffered or taken (a taken reject is settled by the server with the
  //        plan_rejected `failed` transition, never by the worker). Holds no state report.
  //  (ii)  ready: final, due an APPLIED of its own (an approve a gate TOOK, settleRevision after
  //        persistence, a stale or superseded reject or revise, an empty revise). Holds every state
  //        report until it lands.
  //  (iii) readyInFlight: that APPLIED request is out.
  //  (iv)  disposedApproves: an approve disposed of without being taken (stale, superseded, or
  //        after the gate closed). NEVER sent to /inputs/applied: the server reads an applied
  //        approve_plan as the human approval of the persisted plan (GetRunClaimContext's
  //        human_plan_approved), so an applied stale approve would let a later claim implement a
  //        plan no human approved. It is settled through /inputs/discarded instead (the discard
  //        lane), which applies it with disposition 'superseded': never counted as approval, and
  //        out of the replay list, so disposed approves cannot starve the capped list. Against an
  //        api without that route (404) it stays unapplied and a later claim disposes of it again.
  //  (v)   parkedReady: final ids whose APPLIED a pending credential switch refused; back to (ii)
  //        when the switch gives up (rearmCredentialSwitch), else left for the next claim.
  // An interruption while an id is in (i), (iv) or (v) leaves it unapplied, so the next claim
  // replays it.
  private readonly awaitingGateIds = new Set<number>();
  /** Server-settled revision receipts remembered only for this flight. */
  private readonly persistedRevisionIds = new Set<number>();
  private readonly disposedApproves = new Set<number>();
  /** The discard lane: disposed approve ids awaiting POST /inputs/discarded, the lane's loop, and
   *  its bounded-retry state. Nothing waits on it: a discard that cannot land leaves the row
   *  unapplied, which is safe (the next claim disposes of it again). */
  private discardQueue: number[] = [];
  private readonly discardedIds = new Set<number>();
  private discardLane: Promise<void> | undefined;
  private discardFailures = 0;
  private discardFirstFailureAt: number | undefined;
  private discardStopAttempts = 0;
  /** Set once the api answers the route with an untyped 404 (it predates it): discards stop. */
  private discardUnsupported = false;
  private readonly parkedReady: number[] = [];
  /** Retained same-gate handoff (#4158): the server's receipt for each ready-lane APPLIED, recorded only on a
   *  validated success reply (never on a refusal, give-up or fence). Read through handoffApproveOutcome. */
  private readonly gateReceipts = new Map<number, { active: boolean }>();
  /** Approves taken by takeHandoffApprove and not yet committed or released (state i, off the buffer). */
  private readonly handoffTaken = new Map<number, { verdict: PlanVerdict; epoch: number; binding: GateBinding; id?: number }>();
  /** The approve ids a gate took as its verdict: the report that follows (running) needs them
   *  applied, so a pending switch refusing their APPLIED releases the claim instead. */
  private readonly takenApproveIds = new Set<number>();
  /** Set while a taken approve's APPLIED is parked under a pending switch (see takenApproveIds). */
  private approveRefusedBySwitch = false;
  private ready: { ids: number[]; readyAt: number } | undefined;
  private readyInFlight = false;
  /** The ready lane's own loop: one APPLIED in flight at a time, on its own cadence, so a slow
   *  ACK or APPLIED of the held batch never delays it. */
  private readyLane: Promise<void> | undefined;
  private readyFailures = 0;
  private readyStopAttempts = 0;
  /** The kind of every receipted input this claim routed as revise_plan (queued, empty, or disposed
   *  on arrival alike). The server accepts an APPLIED under a pending switch only for a batch whose
   *  rows are all revise_plan (by kind), so the ready lane never mixes a revise with another kind. */
  private readonly reviseIds = new Set<number>();
  /** Set on a resumed claim with an unapproved persisted plan (claim.resume_plan_at): a gate verdict
   *  created strictly before it was written against an earlier plan, so it is stale on arrival. */
  private replayCutoff: bigint | undefined;
  /** Set on a resumed claim with an unapproved persisted plan whose resume_plan_at is absent or
   *  unparseable: no replayed approve or reject can be judged, so each is stale on arrival until
   *  the replayed backlog is drained (initial delivery complete) AND this claim has shown its first
   *  gate (bumpEpoch). Fail closed. */
  private replayUnjudged = false;
  /** This claim has shown a gate (bumpEpoch ran at least once). */
  private firstGateShown = false;
  /** The terminal verdict kind that closed the gate (closeGate): no later verdict can act. */
  private closedBy: PlanVerdict["kind"] | undefined;

  // --- Issue #1604: the first read of a resumed claim's inputs ---------------------------------
  /** Set once the replayed backlog is drained: a GET succeeded (not fenced by a switch pending for
   *  this claim) that returned a page shorter than the server's cap and no row beyond the ids this
   *  claim already routed or tracks. One successful batch is not enough: the server's replay read
   *  is capped, so a verdict can lie past the first batch, and a full page of rows this claim
   *  tracks but cannot settle (disposed approves whose discard has not landed) hides the rows
   *  behind it. */
  private delivered = false;
  private readonly replayPageLimit: number;
  /** Issue #3974: bound for the withheld-switch cancel probe. */
  private readonly withheldSwitchCancelProbeMs: number;
  /** Issue #3974: sticky. An owner cancel was committed while a credential switch was withheld
   *  (hold or revision-turn defer); the runner must not enter the switch for this flight. */
  private withheldSwitchCancelCommitted = false;
  /** Issue #3974: aborted by stop() so an in-flight withheld-switch cancel probe returns promptly. */
  private readonly probeStop = new AbortController();
  /** Consecutive reads of a full page with nothing new while no lane can clear it, and when the
   *  first was: bounded like a failed read (deliveryFailures), then initial delivery gives up. */
  private deliveryStalls = 0;
  private deliveryFirstStallAt: number | undefined;
  /** The runner guards this claim's first read (a resumed, unapproved claim with a plan). */
  private deliveryGuarded = false;
  private deliveryFailures = 0;
  private deliveryFirstFailureAt: number | undefined;
  private deliveryNotified = false;
  /** Why the first read ended without delivery (sticky). */
  private deliveryOutcome: GateInputDeliveryError | undefined;
  private deliveryWaiter: { resolve: () => void; reject: (err: Error) => void } | undefined;

  /** Issue #1673: resolves once no routed input awaits its applied receipt. The runner holds
   *  every non-terminal state report behind it, so the server's resume guards (which count only
   *  APPLIED inputs) see the follow-up, verdict or answer that caused the report. Rejects with
   *  InputReceiptError once the receipt is given up, so no guarded report goes out as if the
   *  input were applied. */
  async awaitReceiptSettlement(signal?: AbortSignal, opts?: { switchOutcome?: boolean }): Promise<void> {
    if (this.receiptFailure) throw this.receiptFailure;
    if (!this.receiptPending()) return;
    // Abort-aware: a cancel, pause or switch trip (the shared controller) or the report's own
    // signal ends the wait by REJECTING, so the report does not go out without the applied receipt
    // its server guard needs. Only the explicit `failed` path skips this wait (the runner).
    // The shared controller aborts ONCE and stays aborted: a declined `now` park restarts the turn
    // and a given-up credential switch continues in place, so its `aborted` flag says nothing about
    // this report. React to it only when it aborts DURING the wait (a listener on an already-aborted
    // signal never fires); a sticky cancel is the one earlier abort that still refuses the report.
    if (signal?.aborted) throw new ReceiptWaitInterrupted(signal.reason);
    if (this.cancelled) throw new ReceiptWaitInterrupted(this.cancel.signal.reason);
    const signals = [this.cancel.signal, signal].filter((s): s is AbortSignal => s !== undefined && !s.aborted);
    const count = this.pendingReceiptCount();
    await new Promise<void>((resolve, reject) => {
      const done = (): void => {
        clearTimeout(timer);
        for (const s of signals) s.removeEventListener("abort", onAbort);
      };
      const waiter = {
        resolve: () => { done(); resolve(); },
        reject: (err: Error) => { done(); reject(err); },
        switchOutcome: opts?.switchOutcome === true,
      };
      const onAbort = (): void => {
        const i = this.receiptWaiters.indexOf(waiter);
        if (i >= 0) this.receiptWaiters.splice(i, 1);
        waiter.reject(new ReceiptWaitInterrupted(signals.find((s) => s.aborted)?.reason));
      };
      // Deadline-bound even while an applied request is still in flight (a slow or hung reply).
      const timer = setTimeout(() => {
        if (this.receiptPending())
          this.failReceipts(new InputReceiptError(
            `could not confirm ${count} applied operator input(s) within ${this.receiptDeadlineMs} ms`, false,
          ));
      }, this.receiptRemainingMs());
      timer.unref?.();
      for (const s of signals) s.addEventListener("abort", onAbort, { once: true });
      this.receiptWaiters.push(waiter);
    });
  }

  /** Set once any inputs poll of this flight answered without the receipts marker (an api that consumes rows on read).
   *  A gate approve it routed carries no receipt id and was already consumed server-side: the retained handoff must stop. */
  private legacyInputsSeen = false;
  sawLegacyInputs(): boolean {
    return this.legacyInputsSeen;
  }

  /** Issue #5068: set once an inputs poll of this flight answered WITH the receipts marker. Together with
   *  `!sawLegacyInputs()` it is the positive evidence that this claim negotiated input receipts. */
  private receiptsSeen = false;
  sawReceiptInputs(): boolean {
    return this.receiptsSeen;
  }

  /** Why this flight was fenced by a receipt (released | stale), or undefined. */
  claimFence(): string | undefined {
    return this.fence;
  }

  /** PRD #2603: the run's effective Now-summary setting from the newest successful /inputs poll.
   *  False until a poll says true, and false again the moment one omits it. */
  private nowSummary = false;
  /** The last value handed to the onNowSummaryChange callback (PRD #2603). */
  private notifiedNowSummary = false;
  private nowSummaryChangeCb: (() => void) | undefined;

  nowSummaryEnabled(): boolean {
    return this.nowSummary;
  }

  /** The earliest live anchor: the held batch's routing, or the ready lane's first ready id. Works
   *  while `held` is undefined. */
  private receiptRemainingMs(): number {
    const anchors: number[] = [];
    if (this.held && this.held.phase !== "ack" && this.held.routedAt !== undefined) anchors.push(this.held.routedAt);
    if (this.ready) anchors.push(this.ready.readyAt);
    let earliest = Infinity;
    for (const anchor of anchors) earliest = Math.min(earliest, anchor);
    const since = anchors.length > 0 ? earliest : this.now();
    return Math.max(0, this.receiptDeadlineMs - (this.now() - since));
  }

  private receiptOverdue(): boolean {
    return this.receiptRemainingMs() === 0;
  }

  /** True while a routed batch or a ready gate input awaits its applied receipt. */
  private receiptPending(): boolean {
    return (this.held !== undefined && this.held.phase !== "ack") || this.ready !== undefined || this.readyInFlight;
  }

  private pendingReceiptCount(): number {
    return (this.held && this.held.phase !== "ack" ? this.held.ids.length : 0) + (this.ready?.ids.length ?? 0);
  }

  /** Resolve the reports waiting on receipts, but only once nothing at all is pending. */
  private settleWaiters(): void {
    if (this.receiptPending()) return;
    for (const w of this.receiptWaiters.splice(0)) w.resolve();
  }

  /** Issue #4201: an in-place switch refused an applied receipt and its ids were parked until the switch settles. A
   *  parked id no longer counts as pending, so a waiting report would otherwise resolve with its input unapplied (a
   *  `running` report would then be refused by the server's question guard). Only the switch's own outcome reports
   *  (credential_switch_failed, _held, _uncertain, and the v1 release) may go on; every other waiter is rejected into
   *  the switch path. Needed because a give-up leaves the cancel controller spent, so a second switch's trip cannot
   *  abort the waiters the way an applied settle's fresh controller does. */
  private rejectNonSwitchWaiters(): void {
    const own: typeof this.receiptWaiters = [];
    for (const w of this.receiptWaiters.splice(0)) {
      if (w.switchOutcome) own.push(w); else w.reject(new CredentialSwitchSignal());
    }
    for (const w of own) this.receiptWaiters.push(w);
  }

  /** Issue #4806: instances of the switch signal created by a RECEIPT failure while a defer window was open
   *  (see isDeferredReceiptSignal). A trip's own signal (maybeTripCredentialSwitch) is never tagged. */
  private readonly deferredReceiptSignals = new WeakSet<CredentialSwitchSignal>();

  /** A fresh switch signal for a receipt failure; tagged when a defer window is open at creation. */
  private receiptSwitchSignal(): CredentialSwitchSignal {
    const signal = new CredentialSwitchSignal();
    if (this.switchDeferDepth > 0) this.deferredReceiptSignals.add(signal);
    return signal;
  }

  /** Issue #4806: true when `signal` is a CredentialSwitchSignal that a receipt failure created while a defer
   *  window was open, i.e. a switch that surfaced outside every runThroughSwitch site. */
  isDeferredReceiptSignal(signal: unknown): boolean {
    return signal instanceof CredentialSwitchSignal && this.deferredReceiptSignals.has(signal);
  }

  private releaseHeld(): void {
    this.held = undefined;
    this.applyFailures = 0;
    this.ackFailures = 0;
    this.settleWaiters();
  }

  /** Drop the held batch and reject the reports waiting on it, without making the failure
   *  sticky: later reports, with nothing pending, go out. */
  private rejectHeld(err: Error): void {
    this.held = undefined;
    this.applyFailures = 0;
    this.ackFailures = 0;
    for (const w of this.receiptWaiters.splice(0)) w.reject(err);
  }

  /** Give up the applied receipt on an active claim: stop execution and fail server-visibly.
   *  An unconfirmed receipt is not a server fence. Rows stay unapplied for a later claim. */
  private failReceipts(err: InputReceiptError): void {
    this.log.error("steering: giving up the applied receipt; failing the run", { run_id: this.runId, error: err.message });
    this.receiptFailure = err;
    this.flightEnded = err;
    this.held = undefined;
    this.ready = undefined;
    this.stopped = true;
    this.releaseQuiesce();
    this.abortLifecycle(err);
    for (const w of this.receiptWaiters.splice(0)) w.reject(err);
    this.rejectParkedWaiters(err);
  }

  /** End a fenced flight and route nothing more. Receipt waiters are released; runner state
   *  reports check the local fence on entry and again after receipt settlement. */
  private endFencedFlight(reason: string, planExpiry = false): void {
    this.log.warn("steering: input receipt claim is fenced; ending this flight", { run_id: this.runId, reason, ...(planExpiry ? { terminal_outcome: "plan_expiry" } : {}) });
    const signal = new ClaimFencedSignal(reason);
    this.fence = reason;
    this.revokeStop("fence", signal);
    this.flightEnded = signal;
    this.ready = undefined;
    this.releaseHeld();
    // A fenced flight owes nothing more: an APPLIED still in flight is let go with the rest.
    for (const w of this.receiptWaiters.splice(0)) w.resolve();
    this.stopped = true;
    this.releaseQuiesce();
    try {
      // This exact server cancellation starts the same maintenance clock as an input cancel.
      // Install the fence first: observing cancellation grants no report or custody authority.
      // Issue #5068: a plan-expiry terminal is server-driven, not an owner cancel: the runner only
      // records its provenance, and nothing here marks this channel cancelled.
      if (reason === "terminal_cancelled") { if (planExpiry) this.onPlanExpiry?.(); else this.onCancel?.(); }
    } finally {
      try { this.abortCancel(signal); }
      finally {
        this.abortLifecycle(signal);
        this.rejectParkedWaiters(signal);
      }
    }
  }

  /** Issue #1673: a failed receipt request. A fence reason ends the flight or drops the batch;
   *  any other 4xx drops it; a retryable failure of the applied receipt counts toward the
   *  active-claim bound. */
  private onReceiptFailure(err: unknown): void {
    if (!this.held) return;
    const reason = receiptFenceReason(err);
    if (endsFlight(reason)) return this.endFencedFlight(reason!);
    if (reason !== undefined || definitiveReceiptError(err)) {
      // After routing, a definitive refusal (a row-state conflict and the like) means the applied
      // receipt will never land: fail the waiting reports like a give-up instead of releasing
      // them unapplied. A pending switch still just drops the batch; its own path releases the claim.
      if (this.held.phase !== "ack") {
        const refused = new InputReceiptError(
          `the applied receipt for ${this.held.ids.length} routed operator input(s) was refused: ${errMessage(err)}`, true,
        );
        if (reason === "switch_pending" && this.holdActive()) {
          // Hold: latch, keep the batch unapplied (rearm returns it to the ready lane), reject nobody.
          for (const id of this.held.ids) if (!this.heldForSwitch.includes(id)) this.heldForSwitch.push(id);
          this.maybeTripCredentialSwitch(this.claimGeneration);
          this.releaseHeld();
          return;
        }
        if (reason === "switch_pending" && this.inPlaceSwitchContext()) {
          // In place: the claim stays and the apply or give-up settles the switch. Keep the batch unapplied (APPLIED
          // removes a row from replay), reject nobody and trip nothing. While the switch is pending the ids wait in
          // heldForSwitch (settleCredentialSwitch returns them to the ready lane); once it is settled they are ready
          // for the next poll's APPLIED.
          if (this.pendingSwitch !== undefined) {
            for (const id of this.held.ids) if (!this.heldForSwitch.includes(id)) this.heldForSwitch.push(id);
            this.rejectNonSwitchWaiters();
          } else this.markReady([...this.held.ids]);
          this.releaseHeld();
          return;
        }
        // A pending switch (no hold): take the EXISTING credential-switch path, never a generic
        // failure. The reports waiting now reject with a CredentialSwitchSignal (so the
        // executor/runner enter the switch release, which never reports `failed`), the batch is
        // dropped for the next claim to replay, and the switch is tripped as the GET's signal would.
        // The failure is not sticky, so the release report, finding nothing pending, goes out.
        if (reason === "switch_pending") {
          this.rejectHeld(this.receiptSwitchSignal());
          this.maybeTripCredentialSwitch(this.claimGeneration);
          return;
        }
        return this.failReceipts(refused);
      }
      return this.releaseHeld();
    }
    if (this.held.phase === "ack") {
      // Nothing is routed yet, so giving up only drops the batch: it blocks no report, but it
      // would block every newer GET. The next GET reads the rows again.
      const acks = ++this.ackFailures;
      if (acks >= ACTIVE_APPLY_ATTEMPTS || this.now() - this.held.heldAt >= this.receiptDeadlineMs) {
        this.log.warn("steering: giving up the ACK of a held batch; the next GET reads it again", {
          run_id: this.runId,
          attempts: acks,
          error: errMessage(err),
        });
        this.releaseHeld();
      }
      return;
    }
    if (this.held.phase !== "applied" || this.stopped) return;
    const attempts = ++this.applyFailures;
    if (attempts >= ACTIVE_APPLY_ATTEMPTS || this.receiptOverdue())
      this.failReceipts(new InputReceiptError(
        `could not confirm ${this.held.ids.length} applied operator input(s) after ${attempts} attempts: ${errMessage(err)}`, false,
      ));
  }

  // --- Issue #1604: plan-gate input receipts --------------------------------------------------

  /** An id this channel tracks as a plan-gate input receipt (awaiting, ready or in flight). Such an
   *  id is never ACKed again, re-routed, or applied with a held batch. */
  private isGateReceiptId(id: number): boolean {
    return this.persistedRevisionIds.has(id) || this.awaitingGateIds.has(id) || (this.ready?.ids.includes(id) ?? false) ||
      this.disposedApproves.has(id) || this.parkedReady.includes(id) || this.heldForSwitch.includes(id);
  }

  /** Move ids to the ready lane (state ii) and make sure the lane is running. */
  private markReady(ids: number[]): void {
    const fresh = ids.filter((id) => !(this.ready?.ids.includes(id) ?? false));
    for (const id of fresh) this.awaitingGateIds.delete(id);
    if (fresh.length === 0) return;
    if (this.ready) { for (const id of fresh) this.ready.ids.push(id); }
    else this.ready = { ids: fresh, readyAt: this.now() };
    this.kickReady();
  }

  /** Retire only receipts confirmed by the atomic revised-plan persistence ACK.
   * No APPLIED is sent: predecessor supersession is not successful plan production.
   */
  retirePersistedRevision(id: number, supersededIds: readonly number[]): void {
    for (const settled of [id, ...supersededIds]) {
      this.awaitingGateIds.delete(settled);
      this.persistedRevisionIds.add(settled);
    }
    for (let i = this.reviseQueue.length - 1; i >= 0; i--) {
      const queuedId = this.reviseQueue[i]!.id;
      if (queuedId !== undefined && this.persistedRevisionIds.has(queuedId)) this.reviseQueue.splice(i, 1);
    }
  }

  /**
   * Issue #1604 (D2): the revised plan a revise produced is confirmed persisted (its
   * awaiting_approval report was applied), so the revise is final: it becomes due its APPLIED.
   * An id this channel is not holding in state (i) is ignored.
   */
  settleRevision(id: number): void {
    if (!this.awaitingGateIds.has(id)) return;
    this.markReady([id]);
  }

  /**
   * Issue #1604: a resumed claim with an unapproved persisted plan carries when that plan was last
   * shown (claim.resume_plan_at). The gate epoch restarts at 0 on every claim, so a replayed
   * approve, reject or revise written against an EARLIER plan would otherwise match this claim's
   * gate. Every gate verdict created strictly before `at` is stale: it is disposed of with the replay
   * notice and never acts (a reject or revise is applied on its own; an approve never is).
   *
   * A known cutoff also fails closed on a verdict whose created_at is absent or does not parse: its
   * age cannot be compared, so it is stale.
   *
   * Fail closed: the server omits the field when it cannot name the frame (a query error, a plan
   * frame tombstoned above the batcher cap, a redaction mismatch), and an unparseable value is no
   * better. Then no replayed approve or reject can be judged: every one this claim reads before its
   * replayed backlog is drained and its first gate is shown is stale (with the unjudged notice). A
   * replayed revise is still taken: feedback written against an older plan may revise the current
   * one, and the revised plan is still gated for a human. Returns whether the cutoff is known: the
   * runner bumps this claim's first gate when it is not, so an approve or reject read before that
   * gate cannot settle it either. Call before start().
   */
  setReplayCutoff(at: string | undefined): boolean {
    const cutoff = at === undefined ? undefined : rfc3339Nanos(at);
    if (cutoff === undefined) {
      this.log.warn("steering: the claim does not say when its plan was shown; replayed plan verdicts are stale", {
        run_id: this.runId,
        resume_plan_at: at ?? null,
      });
      this.replayUnjudged = true;
      return false;
    }
    this.replayCutoff = cutoff;
    return true;
  }

  /**
   * Issue #1604: the gate resolved terminally with `kind` (an approve, a reject, the approval
   * timeout or a cancel). A revise still queued or a verdict still buffered can no longer act, and
   * one routed later never will: each is final at once, disposed of with the closed-gate notice (a
   * reject or revise applied on its own, an approve never), so none waits forever for a result that
   * cannot come.
   */
  closeGate(kind: PlanVerdict["kind"]): void {
    if (this.closedBy !== undefined) return;
    this.closedBy = kind;
    for (const r of this.reviseQueue.splice(0)) this.disposeStale("revise_plan", r.id, "closed");
    const buffered = this.bufferedVerdict;
    if (buffered) {
      this.bufferedVerdict = undefined;
      this.disposeStale(buffered.verdict.kind === "reject" ? "reject_plan" : "approve_plan", buffered.id, "closed");
    }
    const takenApproves = Array.from(this.handoffTaken.values());
    this.handoffTaken.clear();
    for (const taken of takenApproves) this.disposeStale("approve_plan", taken.id, "closed");
  }

  /** The notice for a gate verdict disposed of for `why`, or undefined for none. `receipted` is false
   *  for an older api's consume-on-read row, which the server applied when it returned it. */
  private staleNotice(kind: "approve_plan" | "reject_plan" | "revise_plan", why: StaleWhy, receipted: boolean): string | undefined {
    // An approve already applied server-side stays recorded as the approval: say so, and name the
    // one input that still stops the run, instead of a notice implying it was withdrawn.
    if (
      !receipted && kind === "approve_plan" &&
      (why === "epoch" || why === "replay" || why === "unjudged" || why === "unbound" || why === "malformed")
    )
      return LEGACY_RECORDED_APPROVE_NOTICE;
    switch (why) {
      case "epoch":
        return kind === "approve_plan" ? STALE_APPROVE_NOTICE : kind === "reject_plan" ? STALE_REJECT_NOTICE : STALE_REVISE_NOTICE;
      case "replay":
        return kind === "revise_plan" ? REPLAY_STALE_REVISE_NOTICE : REPLAY_STALE_VERDICT_NOTICE;
      case "unjudged":
        return REPLAY_UNJUDGED_NOTICE;
      case "closed":
        if (this.closedBy !== "approve") return GATE_CLOSED_NOTICE;
        // A second approve after the approve that closed the gate changes nothing worth a line.
        return kind === "revise_plan" ? APPROVED_REVISE_NOTICE : kind === "reject_plan" ? APPROVED_REJECT_NOTICE : undefined;
      case "superseded":
        return kind === "reject_plan" ? SUPERSEDED_REJECT_NOTICE : undefined;
      case "unbound":
        return UNBOUND_APPROVE_NOTICE;
      case "malformed":
        return MALFORMED_BINDING_NOTICE;
    }
  }

  /** A gate verdict that can no longer act: its notice, then a receipted reject or revise is final
   *  (applied on its own) and a receipted approve is disposed of, never applied, and discarded
   *  (state iv). `id` is undefined for an older api's consume-on-read row (no receipt). */
  private disposeStale(kind: "approve_plan" | "reject_plan" | "revise_plan", id: number | undefined, why: StaleWhy): void {
    const notice = this.staleNotice(kind, why, id !== undefined);
    if (notice) this.notify?.(notice);
    if (id === undefined) return;
    if (kind === "approve_plan") {
      this.awaitingGateIds.delete(id);
      this.disposedApproves.add(id);
      this.queueDiscard(id);
    } else this.markReady([id]);
  }

  /** True when a routed gate verdict is final on arrival (it was disposed of): any verdict after the
   *  gate closed; one created before the resumed claim's plan was shown (or with no comparable
   *  created_at); or, when the claim cannot say when that was, an approve or reject read before the
   *  replayed backlog is drained and this claim has shown its first gate.
   *
   *  PRD #1795, on a human-gated claim only: a malformed binding is disposed of (never legacy); an
   *  unbound approve is disposed of (it can never act on a later gate, B5), while an unbound reject
   *  or revise takes the legacy checks below (A2); a bound verdict bypasses the replay checks
   *  (revision matching decides it; the closed gate and a cancel still win) and is disposed of here
   *  only when it is already known stale: older than the confirmed revision, or than a bound
   *  verdict already buffered. */
  private disposedOnArrival(
    kind: "approve_plan" | "reject_plan" | "revise_plan",
    id: number,
    receipted: boolean,
    createdAt: string | undefined,
    binding: GateBinding,
  ): boolean {
    let why: StaleWhy | undefined;
    const b = this.effectiveBinding(binding);
    if (this.closedBy !== undefined) why = "closed";
    else if (b.kind === "malformed") why = "malformed";
    else if (b.kind === "unbound" && kind === "approve_plan") why = "unbound";
    else if (b.kind === "bound") {
      const buffered = this.bufferedVerdict ? this.effectiveBinding(this.bufferedVerdict.binding) : undefined;
      if (
        (this.confirmedGateRevision !== undefined && b.revision < this.confirmedGateRevision) ||
        (kind !== "revise_plan" && buffered?.kind === "bound" && b.revision < buffered.revision)
      )
        why = "epoch";
    } else if (this.replayUnjudged && kind !== "revise_plan") why = "unjudged";
    else if (this.replayCutoff !== undefined) {
      // Fail closed: a created_at that is absent or does not parse cannot be compared with the
      // cutoff, so the verdict is treated as older than the persisted plan.
      const at = rfc3339Nanos(createdAt);
      if (at === undefined || at < this.replayCutoff) why = "replay";
    }
    if (why === undefined) return false;
    this.disposeStale(kind, receipted ? id : undefined, why);
    return true;
  }

  // --- Issue #1604: the discard lane ----------------------------------------------------------

  /** Queue a disposed approve for POST /inputs/discarded (idempotent). */
  private queueDiscard(id: number): void {
    if (this.discardUnsupported || this.discardedIds.has(id) || this.discardQueue.includes(id)) return;
    this.discardQueue.push(id);
    this.kickDiscard();
  }

  private kickDiscard(): void {
    if (this.discardLane || this.discardQueue.length === 0 || this.flightEnded || this.discardUnsupported) return;
    this.discardLane = this.discardLoop().finally(() => {
      this.discardLane = undefined;
      // Ids disposed of as the loop was finishing get a fresh lane (never after a stop give-up).
      if (!this.stopped) this.kickDiscard();
    });
  }

  /** The discard lane: one POST /inputs/discarded in flight at a time, retried on the poll cadence
   *  with a bounded attempt count and deadline (as the applied receipt), bounded again at stop. A
   *  give-up leaves the rows unapplied, today's safe fallback. */
  private async discardLoop(): Promise<void> {
    while (this.discardQueue.length > 0 && !this.flightEnded && !this.discardUnsupported) {
      if (this.stopped) {
        if (this.discardStopAttempts >= STOP_APPLY_ATTEMPTS) {
          this.log.warn("steering: giving up discarding disposed plan approvals at stop; they stay unapplied", {
            run_id: this.runId,
            count: this.discardQueue.length,
          });
          this.discardQueue = [];
          return;
        }
        this.discardStopAttempts++;
      }
      const ids = this.discardQueue.slice(0, MAX_INPUT_BATCH);
      try {
        const receipt = await this.client.discardInputs(this.runId, ids, this.claimGeneration);
        if (this.fence !== undefined) return;
        if (!validReceipt(receipt, ids)) throw new InvalidInputResponse("invalid input discarded response");
        this.discardFailures = 0;
        this.discardFirstFailureAt = undefined;
        for (const id of ids) this.discardedIds.add(id);
        this.discardQueue = this.discardQueue.filter((id) => !ids.includes(id));
        if (!receipt.active && endsFlight(receipt.reason)) {
          this.endFencedFlight(receipt.reason!);
          return;
        }
        continue;
      } catch (err) {
        if (this.fence !== undefined) return;
        if (this.onDiscardFailure(err, ids) === "stop") return;
      }
      await this.sleepFn(this.pollMs);
    }
  }

  /** A failed discard: an untyped 404 (an api without the route) falls back to leaving the rows
   *  unapplied, logged once; a fence ends the flight as the applied receipt's does; any other
   *  definitive refusal drops those ids (left unapplied); a transient failure is retried, bounded. */
  private onDiscardFailure(err: unknown, ids: number[]): "stop" | "retry" {
    const reason = receiptFenceReason(err);
    if (endsFlight(reason)) {
      this.endFencedFlight(reason!);
      return "stop";
    }
    if (err instanceof RequestError && err.status === 404 && reason === undefined) {
      this.discardUnsupported = true;
      this.discardQueue = [];
      this.log.warn("steering: the api cannot discard disposed plan approvals (no /inputs/discarded); they stay unapplied", {
        run_id: this.runId,
      });
      return "stop";
    }
    const dropped = reason !== undefined && reason !== "switch_pending" ? true : definitiveReceiptError(err);
    if (!dropped) {
      const attempts = ++this.discardFailures;
      this.discardFirstFailureAt ??= this.now();
      if (!this.stopped && attempts < ACTIVE_APPLY_ATTEMPTS && this.now() - this.discardFirstFailureAt < this.receiptDeadlineMs) {
        this.log.warn("steering: discarding disposed plan approvals failed; retrying", { run_id: this.runId, error: errMessage(err) });
        return "retry";
      }
      if (this.stopped) return "retry"; // the stop bound in discardLoop ends it
    }
    this.log.warn("steering: could not discard disposed plan approvals; they stay unapplied", {
      run_id: this.runId,
      count: ids.length,
      error: errMessage(err),
    });
    this.discardQueue = this.discardQueue.filter((id) => !ids.includes(id));
    this.discardFailures = 0;
    this.discardFirstFailureAt = undefined;
    return "retry";
  }

  private kickReady(): void {
    if (this.readyLane || !this.ready || this.flightEnded) return;
    this.readyLane = this.readyLoop().finally(() => {
      this.readyLane = undefined;
      // Ids that turned ready as the loop was finishing get a fresh lane.
      if (this.ready && !this.flightEnded) this.kickReady();
    });
  }

  /** The ready lane: APPLIED for the ready gate inputs, retried on the poll cadence with its own
   *  bounded attempt count and a deadline anchored at readyAt; bounded again once stopping. */
  private async readyLoop(): Promise<void> {
    while (this.ready && !this.flightEnded) {
      if (this.stopped) {
        if (this.readyStopAttempts >= STOP_APPLY_ATTEMPTS) {
          this.log.warn("steering: giving up a gate input's applied receipt at stop; the next claim replays it", {
            run_id: this.runId,
          });
          this.ready = undefined;
          this.settleWaiters();
          return;
        }
        this.readyStopAttempts++;
      }
      // Revises first and never mixed with other kinds: under a pending switch the server accepts
      // an APPLIED only for a batch of the claim's own revises.
      const revises = this.ready.ids.filter((id) => this.reviseIds.has(id));
      const ids = (revises.length > 0 ? revises : this.ready.ids).slice(0, MAX_INPUT_BATCH);
      const reviseBatch = revises.length > 0;
      this.readyInFlight = true;
      let next: "stop" | "retry" | "continue";
      try {
        const receipt = await this.client.applyInputs(this.runId, ids, this.claimGeneration);
        this.readyInFlight = false;
        if (this.fence !== undefined) return;
        if (!validReceipt(receipt, ids)) throw new InvalidInputResponse("invalid input applied response");
        this.readyFailures = 0;
        if (this.ready) {
          this.ready.ids = this.ready.ids.filter((id) => !ids.includes(id));
          if (this.ready.ids.length === 0) this.ready = undefined;
        }
        for (const id of ids) this.gateReceipts.set(id, { active: receipt.active });
        if (!receipt.active && endsFlight(receipt.reason)) {
          this.endFencedFlight(receipt.reason!);
          return;
        }
        this.settleWaiters();
        continue;
      } catch (err) {
        this.readyInFlight = false;
        if (this.fence !== undefined) return;
        next = this.onReadyFailure(err, ids, reviseBatch);
        this.log.warn("steering: a gate input's applied receipt failed", { run_id: this.runId, error: errMessage(err) });
      }
      if (next === "stop") return;
      if (next === "retry") await this.sleepFn(this.pollMs);
    }
  }

  /** A failed ready-lane APPLIED, with the held path's semantics: stop the lane, retry the same ids
   *  after the poll interval, or continue at once with the ids still ready. */
  private onReadyFailure(err: unknown, ids: number[], reviseBatch: boolean): "stop" | "retry" | "continue" {
    const count = ids.length;
    const reason = receiptFenceReason(err);
    if (endsFlight(reason)) {
      this.endFencedFlight(reason!);
      return "stop";
    }
    if (reason === "switch_pending" && this.inPlaceSwitchContext()) {
      // In place (see inPlaceSwitchContext): reject nobody, trip nothing. A still-pending switch parks the ids (the
      // settle returns them to the ready lane); a settled one keeps them ready and retries after the poll interval.
      this.log.warn("steering: an in-place switch refused an applied receipt; keeping the inputs unapplied until it settles", {
        run_id: this.runId,
        count,
      });
      if (this.pendingSwitch !== undefined) {
        this.parkReady(ids);
        if (ids.some((id) => this.takenApproveIds.has(id))) this.approveRefusedBySwitch = true;
        this.rejectNonSwitchWaiters();
        this.settleWaiters();
        return "continue";
      }
      this.settleWaiters();
      return "retry";
    }
    if (reason === "switch_pending" && !reviseBatch) {
      // Only a revise batch is accepted under a pending switch. Park these ids (state v): a switch
      // that gives up (rearmCredentialSwitch) moves them back to the ready lane, a release leaves
      // them unapplied for the next claim (which disposes of or replays them again). A stale or
      // superseded verdict is final but not urgent: the reports waiting on it go, so the switch's
      // own release report is not held or failed by it. A TAKEN approve is urgent: the report after
      // it needs it applied, so that report takes the credential-switch path, as on the held path.
      this.log.warn("steering: a switch is pending; parking final plan-gate inputs until it resolves", {
        run_id: this.runId,
        count,
      });
      this.parkReady(ids);
      // During a hold: latch and settle, rejecting nobody.
      if (this.holdActive()) {
        // Never reject during a hold. A taken approve stays parked and becomes urgent only once the
        // switch is actually pending (maybeTripCredentialSwitch derives it from the parked ids).
        this.maybeTripCredentialSwitch(this.claimGeneration);
        this.settleWaiters();
      } else if (ids.some((id) => this.takenApproveIds.has(id))) {
        this.approveRefusedBySwitch = true;
        for (const w of this.receiptWaiters.splice(0)) w.reject(this.receiptSwitchSignal());
        this.maybeTripCredentialSwitch(this.claimGeneration);
      } else this.settleWaiters();
      return "continue";
    }
    if (reason === "switch_pending" && this.holdActive()) {
      // Hold: latch, park the ids, settle, reject nobody. A taken approve is recorded and becomes
      // urgent only once the switch is actually pending (maybeTripCredentialSwitch).
      if (this.ready) {
        this.parkReady([...this.ready.ids]);
      }
      this.maybeTripCredentialSwitch(this.claimGeneration);
      this.settleWaiters();
      return "stop";
    }
    if (reason === "switch_pending") {
      // As on the held path: the reports waiting reject with the switch signal, the ids are parked
      // (for the next claim to replay, or the ready lane again if the switch gives up), and the
      // switch trips.
      if (this.ready) this.parkReady([...this.ready.ids]);
      if (this.parkedReady.some((id) => this.takenApproveIds.has(id))) this.approveRefusedBySwitch = true;
      for (const w of this.receiptWaiters.splice(0)) w.reject(this.receiptSwitchSignal());
      this.maybeTripCredentialSwitch(this.claimGeneration);
      return "stop";
    }
    if (reason !== undefined || definitiveReceiptError(err)) {
      this.failReceipts(new InputReceiptError(
        `the applied receipt for ${count} operator input(s) (plan-gate) was refused: ${errMessage(err)}`, true,
      ));
      return "stop";
    }
    if (this.stopped) return "retry";
    const attempts = ++this.readyFailures;
    if (attempts >= ACTIVE_APPLY_ATTEMPTS || this.now() - (this.ready?.readyAt ?? this.now()) >= this.receiptDeadlineMs) {
      this.failReceipts(new InputReceiptError(
        `could not confirm ${count} applied operator input(s) (plan-gate) after ${attempts} attempts: ${errMessage(err)}`, false,
      ));
      return "stop";
    }
    return "retry";
  }

  /** Issue #4201: whether a switch_pending refusal of an APPLIED belongs to an IN-PLACE switch: the pending switch carries
   *  an op id, or this flight already settled an in-place op at the current claim generation (a late refusal that raced
   *  the stamp clear). The switch signal of an in-place switch always arrives with its op id through the GET or ack, so
   *  such a refusal must neither reject the waiting reports (that would turn an in-place give-up into a retained stop)
   *  nor trip a switch (a phantom op-less one would take the v1 release). v1 (no op id, nothing settled) is unchanged. */
  private inPlaceSwitchContext(): boolean {
    return this.pendingSwitch?.opId !== undefined || this.inPlaceSettledGeneration === this.claimGeneration;
  }

  /** Move ready ids to the parked set (state v). */
  private parkReady(ids: number[]): void {
    if (this.ready) {
      this.ready.ids = this.ready.ids.filter((id) => !ids.includes(id));
      if (this.ready.ids.length === 0) this.ready = undefined;
    }
    for (const id of ids) if (!this.parkedReady.includes(id)) this.parkedReady.push(id);
  }

  /** Issue #1604: a taken approve's APPLIED was refused by a pending switch and not yet re-armed. The
   *  runner refuses every report but the switch's own (and `failed`) with the switch signal while
   *  this holds: the server would not see the run approved. */
  approveRefusedBySwitchPending(): boolean {
    return this.approveRefusedBySwitch;
  }

  /** A routed batch moves to its applied receipt without the plan-gate inputs this channel tracks
   *  on their own; a batch left with nothing to apply is released with no request. */
  private enterApplied(): void {
    const held = this.held!;
    held.ids = held.ids.filter((id) => !this.isGateReceiptId(id));
    if (held.ids.length === 0) return this.releaseHeld();
    held.phase = "applied";
  }

  // --- Issue #1604: the first read of a resumed claim's inputs ---------------------------------

  /** The runner guards this claim's first read: transient failures then earn the waiting status
   *  line even before the executor asks (the poll starts well before the gate). Call before start. */
  guardInitialDelivery(): void {
    this.deliveryGuarded = true;
  }

  private markDelivered(): void {
    if (this.delivered) return;
    this.delivered = true;
    this.endUnjudgedWindow();
    const w = this.deliveryWaiter;
    this.deliveryWaiter = undefined;
    w?.resolve();
  }

  /** The unjudged window ends only once the replayed backlog is drained AND a gate was shown: a
   *  verdict read after both was sent against a plan this claim offered. */
  private endUnjudgedWindow(): void {
    if (this.delivered && this.firstGateShown) this.replayUnjudged = false;
  }

  /** A full page with nothing new before delivery: the rows behind it stay unread until this
   *  claim's own tracked rows leave the replay list. While a discard or APPLIED can still clear
   *  them, wait. Once none can (the discard gave up or the api lacks the route), the stall is
   *  bounded like a failed read, then the read gives up (transient): the runner parks the run for
   *  recovery, and the next claim reads the list afresh. */
  private noteDeliveryStall(rows: number): void {
    if (this.delivered || this.deliveryOutcome) return;
    if ((this.discardQueue.length > 0 && !this.discardUnsupported) || this.ready) {
      this.deliveryStalls = 0;
      this.deliveryFirstStallAt = undefined;
      return;
    }
    this.deliveryStalls++;
    this.deliveryFirstStallAt ??= this.now();
    if (
      this.deliveryStalls >= 2 * ACTIVE_APPLY_ATTEMPTS ||
      this.now() - this.deliveryFirstStallAt >= 2 * this.receiptDeadlineMs
    )
      this.endDelivery(new GateInputDeliveryError(
        false,
        `the first ${rows} replayed input(s) are plan-gate inputs this claim could not settle; the inputs behind them cannot be read`,
      ));
  }

  private endDelivery(err: GateInputDeliveryError): void {
    this.deliveryOutcome = err;
    this.log.warn("steering: the first read of the claim's inputs ended without delivery", {
      run_id: this.runId,
      definitive: err.definitive,
      error: err.message,
    });
    const w = this.deliveryWaiter;
    this.deliveryWaiter = undefined;
    w?.reject(err);
  }

  private noteDeliveryWait(): void {
    if (this.deliveryNotified || this.deliveryFailures < DELIVERY_NOTICE_AFTER) return;
    if (!this.deliveryGuarded && !this.deliveryWaiter) return;
    this.deliveryNotified = true;
    this.notify?.(DELIVERY_WAIT_NOTICE);
  }

  /** A GET or ACK failed before the first delivery. */
  private onDeliveryFailure(err: unknown): void {
    if (this.delivered || this.deliveryOutcome || this.requestStage === "applied") return;
    const fence = receiptFenceReason(err);
    if (endsFlight(fence)) return; // endFencedFlight ends the flight quietly
    // An ACK refused with a fence reason that does not end the flight (a pending switch, or a 409
    // row-state conflict with an empty reason) drops the batch and re-reads it, like any transient
    // failure; only a non-fence 4xx (an invalid request) is definitive.
    const definitive =
      err instanceof InvalidInputResponse ||
      (this.requestStage === "get" && definitiveReceiptError(err)) ||
      (this.requestStage === "ack" && fence === undefined && definitiveReceiptError(err));
    if (definitive) return this.endDelivery(new GateInputDeliveryError(true, errMessage(err)));
    this.deliveryFailures++;
    this.deliveryFirstFailureAt ??= this.now();
    this.noteDeliveryWait();
    // The bound: the ACK give-up's own bound, then the applied deadline again, in attempts or time.
    if (
      this.deliveryFailures >= 2 * ACTIVE_APPLY_ATTEMPTS ||
      this.now() - this.deliveryFirstFailureAt >= 2 * this.receiptDeadlineMs
    )
      this.endDelivery(new GateInputDeliveryError(
        false,
        `could not read the claim's inputs after ${this.deliveryFailures} attempts: ${errMessage(err)}`,
      ));
  }

  /**
   * Issue #1604 (D3): resolve once the inputs sent before this claim was taken are read — the
   * replayed backlog is drained (see `delivered`): every batch was ACKed on the active claim and
   * routed, and a later GET returned nothing new. Rejects with a
   * GateInputDeliveryError when the read gives up (definitive, or the bounded transient retry), a
   * CredentialSwitchSignal when a switch trips, and the fence signal when the claim is lost. A
   * cancel, already seen or routed while this waits, resolves it (route sets the sticky flag before
   * it aborts the shared controller, so the abort listener sees the cancel), and the gate event it
   * leaves is the cancel. Any other abort rejects with its reason. Never falls back to the gate.
   */
  awaitInitialDelivery(signal?: AbortSignal): Promise<void> {
    if (this.cancelled || this.delivered) return Promise.resolve();
    if (this.deliveryOutcome) return Promise.reject(this.deliveryOutcome);
    if (this.flightEnded) return Promise.reject(this.flightEnded);
    if (this.pendingSwitch !== undefined) return Promise.reject(new CredentialSwitchSignal());
    return new Promise<void>((resolve, reject) => {
      const done = (): void => {
        signal?.removeEventListener("abort", onAbort);
      };
      const onAbort = (): void => {
        // A pause is not a reason to stop waiting; a switch or fence rejects through
        // rejectParkedWaiters as well, whichever runs first.
        if (signal?.reason instanceof PauseNowSignal) return;
        if (this.deliveryWaiter !== waiter) return;
        this.deliveryWaiter = undefined;
        if (this.cancelled) waiter.resolve();
        else waiter.reject(signal?.reason instanceof Error ? signal.reason : new Error("run cancelled"));
      };
      const waiter = {
        resolve: () => { done(); resolve(); },
        reject: (err: Error) => { done(); reject(err); },
      };
      this.deliveryWaiter = waiter;
      if (signal && !signal.aborted) signal.addEventListener("abort", onAbort);
      this.noteDeliveryWait();
    });
  }

  /**
   * Issue #1604 (D3): the gate event a resumed claim acts on before offering any plan, in
   * precedence: a sticky cancel, a current-epoch revise, a buffered current-epoch reject. An
   * approve stays buffered for the re-presented gate. Undefined when nothing is pending. PRD #1795:
   * a bound revise or reject acts here only when bound to the revision the runner seeded from the
   * claim (an SDK same-gate reclaim); otherwise it waits for a gate that confirms its revision.
   */
  takeResumedGateEvent(): PlanVerdict | undefined {
    if (this.cancelled) return { kind: "cancel" };
    const epoch = this.gateEpoch;
    const revise = this.takeRevise(epoch);
    if (revise) return revise;
    const buffered = this.bufferedVerdict;
    if (buffered?.verdict.kind === "reject" && this.gateMatch(buffered.binding, epoch, buffered.epoch) === "take") {
      this.bufferedVerdict = undefined;
      return this.withSourceRevision(buffered.verdict, buffered.binding);
    }
    return undefined;
  }

  /** issue #559 M2: the highest `follow_up` input id this channel has already handed to the
   *  executor — via pullFollowUp/pullFollowUps or awaitFollowUp/serviceFollowUp. This is the wake-guard
   *  watermark the runner reports at the interactive park (open_followup_id). Buffering a
   *  follow-up (route → push) does NOT advance it; only DELIVERY (takeFollowUp shift) does,
   *  which is what makes it race-free across the park report's DB round-trip: the value is
   *  stable while the report is in flight because the follow-up waiter is armed only AFTER
   *  the report returns. Monotone (Math.max). */
  private lastDeliveredFollowUpIdValue = 0;
  /** PRD #1416 M2: a WORKER-AUTHORITATIVE safety steer, entirely separate from the follow-up
   *  machinery. It originates IN-PROCESS (the runner's divergence detection arms it via
   *  pushSafetySteer), NOT from a server input — so it is deliberately NOT wired into route(),
   *  does NOT carry a server input id, does NOT advance the follow-up wake-guard watermark
   *  (lastDeliveredFollowUpIdValue), and is NOT consulted by hasPendingFollowUpOutcome() or
   *  awaitFollowUp() (D3). Both executors drain it with priority at their loop top and render it
   *  as worker guidance (NOT untrusted <follow_up> user text). Single slot, latest-wins: a later
   *  arm overwrites an unconsumed one (the body is regenerated from the current tip, so the newest
   *  is the truthful one). undefined ⇒ nothing armed. */
  private safetySteer: string | undefined;
  /** The current gate epoch (PRD #41): bumped at each awaiting_approval (re-)report.
   *  Every buffered verdict / queued revise is stamped with the epoch it arrived at, so
   *  a verdict written against a superseded plan version is detectable. Starts at 0 so a
   *  gate that never bumps (backward-compat awaitVerdict) still matches epoch-0 inputs. */
  private gateEpoch = 0;
  /** An approve/reject that arrived before the executor asked for one (no lost wakeup),
   *  stamped with the epoch it landed under. Latest-wins if several land before a read. */
  private bufferedVerdict: { verdict: PlanVerdict; epoch: number; binding: GateBinding; id?: number } | undefined;
  /** PRD #1795 (decision 6): the gate revision THIS gate's applied awaiting_approval ACK confirmed,
   *  or undefined when none is. Cleared at gatePlan entry (before the report) and whenever a revise
   *  is taken; set only from the gate's own applied ACK (or, on an SDK same-gate reclaim, seeded
   *  from the claim before the re-presentation). A bound verdict acts only on an exact match, so a
   *  declined or refused report never authorizes a plan. */
  private confirmedGateRevision: number | undefined;
  /** PRD #1795 (decision 9): whether this claim's plan gate waits on a human (not autopilot). The
   *  bound/unbound handling applies only then; otherwise every binding reads as legacy. */
  private humanGated = false;
  /** Cancel is sticky and epoch-exempt: once seen it always wins, at any epoch. Also read by the
   *  executor's loop-top cancel re-check (PRD #1190 rework, via ctx.cancelRequested → isCancelled):
   *  a cancel that arrives AFTER the shared abort controller was already spent by a declined
   *  `now`-park cannot re-fire the turn abort (an AbortController fires once and its once-listener
   *  is gone), so the implement loop re-reads this durable flag each iteration and takes the
   *  terminal cancel path. Before the rework such a late cancel was silently dropped. */
  private cancelled = false;
  /** PRD #517 M4: a graceful `stop` is sticky. Once seen it ends an interactive park with
   *  { kind:"ended", reason:"stopped" }, serviced AHEAD of a buffered follow-up (an explicit
   *  stop wins over a queued turn). DISTINCT from `this.stopped` (~:112), which means "the
   *  poll loop should stop" — reusing that would kill the poll loop before the park resolves. */
  private stopRequested = false;
  /** PRD #1190 M2: the sticky owner-requested pause mode, or null when none is pending. Set by
   *  a `pause` input (route), cleared by `pause_cancel`, and seeded from the claim on a resume
   *  (seedPauseRequested). Sticky like stopRequested (~:137): it survives across turns until the
   *  worker parks or the owner withdraws it. The actual park BOUNDARY is decided server-side
   *  (the running-report ACK's pause_requested); this flag RECORDS the pending mode so the
   *  executor can honour a seeded/steered pause at its FIRST loop boundary as an ACK-independent
   *  fallback (getPauseMode → ctx.pauseModeRequested, PRD #1190 rework N1). The immediate turn-drop
   *  of a `now` pause is done by the abort + the re-armable interrupt in route(), NOT by this flag.
   *  DISTINCT slot from stopRequested — a stop and a pause are independent.
   *
   *  PRD #1497 M2: `wall` joins the union — the SYSTEM-authored pause the sweep files when a run
   *  reaches its wall-clock limit (a `pause` input whose body is "wall"). It aborts the in-flight
   *  turn exactly like `now` (route below), but it is STICKY-STICKY: `pause_cancel` cannot clear it
   *  (only the owner extending — cleared via clearWallMode after a REFUSED wall_park — or the park
   *  landing does), because it is the server's involuntary park, not an owner request the owner may
   *  withdraw. The mode is read via getPauseMode()/ctx.pauseModeRequested(); the PauseNowSignal that
   *  drops the turn carries NO mode, so the executor branches on getPauseMode() to route a `wall`
   *  abort to the capture-first wall park instead of handlePausePark.
   *
   *  PRD #1809 D4: `disk` joins the union — the WORKER-LOCAL stop the hard disk-pressure layer
   *  requests (requestDiskStop, never an input and never seeded from a claim). It drops the turn
   *  exactly like `now`/`wall`, and the executor routes it (getPauseMode() === "disk") to the
   *  data_volume_full disk park. It is not an owner pause: it never sets the run paused, a
   *  `pause_cancel` cannot clear it, and a later owner `pause` input does not replace it (the park
   *  it leads to already ends the flight; a pending owner pause is re-seeded from the claim on the
   *  resume). */
  private pauseMode: PauseMode = null;
  /** Open deferOwnerPauseNow windows (nesting-safe counter). */
  private ownerPauseDeferrals = 0;
  /** An owner `now` pause was recorded (not acted on) inside a deferral window. Only a live routed
   *  `pause` sets it; a claim-seeded pause never does. */
  private deferredPauseNow = false;
  /** PRD #1190 rework (N2): a RE-ARMABLE interrupt the executor registers (via ctx.onPauseNow) so a
   *  `now` pause can drop the in-flight turn EVERY time — not only the first. The shared cancel
   *  AbortController fires 'abort' exactly once, so a SECOND `now` after a declined park (which
   *  already aborted it) cannot re-fire it; this callback is invoked on every `now` pause instead,
   *  and the executor's trip() is first-wins-per-turn, so re-calling it after the loop cleared the
   *  prior trip re-arms the drop. The shared-controller abort is KEPT alongside it as the
   *  pre-registration safety net for the very first `now` (before the executor registers this). */
  private pauseNowInterrupt: (() => void) | undefined;
  /** The tick's abort generation. Unlike the executor's shared cancel signal, a declined park
   *  can replace this controller so a later tick may run. */
  private lifecycle = new AbortController();
  private readonly terminalLifecycle = new AbortController();
  private lifecycleEnded = false;

  lifecycleSignal(): AbortSignal {
    return this.lifecycle.signal;
  }

  terminalLifecycleSignal(): AbortSignal {
    return this.terminalLifecycle.signal;
  }

  /** The checkpoint-authority controller. Replaceable (not readonly): an applied in-place switch whose
   *  ONLY revoker was the switch itself re-arms it (settleCredentialSwitch). Readers must fetch
   *  checkpointAuthoritySignal() at use time and never cache the signal. */
  private shutdownStop = new AbortController();
  /** Every cause that has revoked shutdownStop. A re-arm happens only when this is exactly {"switch"}. */
  private readonly revokedBy = new Set<StopRevoker>();

  private revokeStop(cause: StopRevoker, reason?: unknown): void {
    this.revokedBy.add(cause);
    if (!this.shutdownStop.signal.aborted) this.shutdownStop.abort(reason);
  }

  /** Revocation fence also fires for disk/switch delivery after a cooperative pause. */
  checkpointAuthoritySignal(): AbortSignal {
    return this.shutdownStop.signal;
  }

  private shutdownCheckpoint?: GracefulShutdownCheckpoint;

  workerShutdownCheckpoint(): GracefulShutdownCheckpoint | undefined {
    return this.shutdownCheckpoint;
  }

  /** issue #3780: read-only. True only while nothing has revoked this flight's authority to finish a
   *  stranded tracking-ownership update: no terminal lifecycle, shutdown, flight end, receipt failure,
   *  cancel, claim fence, pending credential switch, disk pause or shutdown checkpoint. A cooperative
   *  PauseNow (terminal=false) leaves it true; a later terminal abort turns it false. */
  ownershipRepairAuthority(): boolean {
    return !this.lifecycleEnded && !this.terminalLifecycle.signal.aborted && !this.shutdownStop.signal.aborted &&
      this.flightEnded === undefined && this.receiptFailure === undefined && !this.cancelled &&
      this.fence === undefined && this.pendingSwitch === undefined && this.pauseMode !== "disk" &&
      this.shutdownCheckpoint === undefined;
  }

  /** Stop execution with existing reasons while preserving the shutdown sink's separate stop signal. */
  workerShutdown(deadlineAt: number): GracefulShutdownCheckpoint {
    if (this.shutdownCheckpoint) return this.shutdownCheckpoint;
    // The checkpoint captures this controller's signal, so a shutdown keeps it for good even when it
    // has not been aborted yet: it is never re-armed.
    this.revokedBy.add("shutdown");
    if (this.lifecycleEnded || this.terminalLifecycle.signal.aborted || this.cancelled ||
        this.flightEnded || this.pendingSwitch !== undefined || this.pauseMode === "disk" ||
        (this.cancel.signal.aborted &&
          !(this.cancel.signal.reason instanceof PauseNowSignal) &&
          !this.isSettledSwitchSignal(this.cancel.signal.reason))) this.revokeStop("shutdown");
    this.shutdownCheckpoint = Object.freeze({ stopSignal: this.shutdownStop.signal, deadlineAt });
    this.abortCancel();
    this.terminalLifecycle.abort();
    this.lifecycleEnded = true;
    this.lifecycle.abort();
    return this.shutdownCheckpoint;
  }

  abortLifecycle(reason?: unknown, terminal = true): void {
    if (terminal || reason instanceof CredentialSwitchSignal) this.revokeStop(terminal ? "terminal" : "switch", reason);
    if (terminal && !(reason instanceof PauseNowSignal)) this.terminalLifecycle.abort(reason);
    if (terminal) this.lifecycleEnded = true;
    if (!this.lifecycle.signal.aborted) this.lifecycle.abort(reason);
  }

  /** Called after a gated park refusal or a confirmed switch give-up. Terminal interruptions stay sticky. */
  rearmLifecycle(): void {
    if (
      this.lifecycle.signal.aborted &&
      !this.lifecycleEnded &&
      (this.lifecycle.signal.reason instanceof PauseNowSignal ||
        this.lifecycle.signal.reason instanceof CredentialSwitchSignal) &&
      !this.cancelled && !this.flightEnded && this.pendingSwitch === undefined &&
      this.pauseMode !== "disk"
    ) this.lifecycle = new AbortController();
  }
  /** PRD #1247 M5b: the generation of a held-state credential switch pending for THIS claim, or
   *  undefined when none is pending. Set ONCE by maybeTripCredentialSwitch on the first matching
   *  `credential_switch` poll (idempotent — every later tick with the same pending switch is a
   *  no-op), read by the runner (pendingCredentialSwitch) so enterCredentialSwitch knows which
   *  generation it is releasing. Never reset within a flight: the flight ends (release or give-up)
   *  the moment it is set. */
  private pendingSwitch: { generation: number; opId?: string; targetSecretId?: string } | undefined;
  /** Issue #4201: ops already settled (applied, gave up or cleared), last SETTLED_OPS_MAX. A late poll
   *  that still carries one (it raced the apply commit) is ignored. */
  private readonly settledOps = new Set<string>();
  /** Issue #4201: the claim generation at which this flight last settled an in-place op (applied, gave up or cleared).
   *  settledOps alone has no generation; with pendingSwitch it tells a late receipt refusal that the switch is an
   *  in-place one, so it is never turned into a phantom op-less switch. */
  private inPlaceSettledGeneration: number | undefined;
  /** CredentialSwitchSignal abort reasons whose switch settled: the signal is spent, not a stop. */
  private readonly settledSwitchSignals = new WeakSet<object>();
  private readonly cancelReplacedListeners = new Set<(signal: AbortSignal) => void>();
  /** The first stop reason that reached the shared cancel controller while a pending switch was
   *  outstanding and a switch signal had spent it (abortCancel); an applied settle replays it onto the fresh controller (issue #4201 review BN1). */
  private deferredCancelAbort: { reason: unknown } | undefined;
  private latchedSwitchOpId: string | undefined;
  private latchedSwitchTargetSecretId: string | undefined;
  /** PRD #1247 M5b (MAJOR-6 rework): while > 0, a matching credential_switch signal is DEFERRED —
   *  maybeTripCredentialSwitch returns WITHOUT setting pendingSwitch and WITHOUT aborting,
   *  so the signal (which rides every poll) is honored at the NEXT trip point after the window ends.
   *  The executor opens this window around a plan-REVISION planning turn, whose new plan is not yet
   *  persisted. Since issue #1604 a release mid-turn is recoverable (the revise stays unapplied until
   *  its revised plan is persisted, so the reclaim reads it before offering any plan and revises the
   *  submitted plan), but it would spend the revision turn twice. Deferring lets the switch trip at
   *  the following gate wait instead, AFTER gatePlan has persisted the revised plan and settled the
   *  revise (awaitGateEvent rejects at once when the switch tripped before it parked). A COUNTER
   *  (not a bool) so nested/re-entrant windows compose. */
  private switchDeferDepth = 0;
  /** Counted hold (holdCredentialSwitch), separate from switchDeferDepth: while > 0 a matching
   *  switch only latches its generation; nothing is aborted, pending is not set, no waiter is
   *  rejected. Serviced synchronously by the last handle's close({ service: true }). */
  private switchHoldDepth = 0;
  private latchedSwitchGeneration: number | undefined;
  /** Resolvers of the open holds' whenLatched promises, fired by the hold branch of maybeTripCredentialSwitch. */
  private readonly latchResolvers = new Set<() => void>();
  /** Ids of a routed batch whose APPLIED a switch refused during a hold: kept unapplied (a release
   *  leaves them for the next claim) and returned to the ready lane by rearmCredentialSwitch. */
  private readonly heldForSwitch: number[] = [];
  /** PRD #1247 M5b: a RE-ARMABLE interrupt the executor registers (via ctx.onCredentialSwitch),
   *  the exact analog of pauseNowInterrupt — invoked on the matching switch so a switch drops the
   *  in-flight turn even after the shared cancel controller has already fired once (an
   *  AbortController fires 'abort' only once). The executor's callback trips the current turn with
   *  REASON_CREDENTIAL_SWITCH. */
  private credentialSwitchInterrupt: (() => void) | undefined;
  /** FIFO queue of revision feedback (PRD #41), each stamped with its arrival epoch. */
  private readonly reviseQueue: { feedback: string; epoch: number; binding: GateBinding; id?: number }[] = [];
  /** The gate waiter parked on awaitGateEvent, with the epoch it is waiting for. `reject` releases
   *  it with a CredentialSwitchSignal when a held-state switch trips (PRD #1247 M5b): a run idling
   *  at the plan gate has no live SDK turn to abort, so the waiter itself must reject. */
  private gateWaiter:
    { epoch: number; recovery?: { sourceRevision: number; afterInputId: number }; resolve: (v: PlanVerdict) => void; reject: (err: Error) => void } | undefined;
  /** An answer that arrived before the executor asked for one (no lost wakeup),
   *  stamped with the QUESTION ID it named. Latest-wins if several land before a read.
   *
   *  Deliberately a SEPARATE slot from bufferedVerdict, and the waiter below is a
   *  separate slot from gateWaiter (PRD #88). The plan gate and a mid-run question are
   *  mutually exclusive today, but M4 puts a pre-run ask_user adjacent to the plan
   *  gate, and one shared slot would then have two owners. Nothing about the answer
   *  path touches gateEpoch either: Runner.gatePlan decides "first gate does not bump"
   *  from its own gatedRuns set rather than from the epoch value, so a question that
   *  bumped the gate epoch would shift the first plan gate off epoch 0 while that set
   *  still said "first gate", and a verdict already queued when the gate opened would
   *  go stale. */
  private answerBuffer: { answers: string[]; questionId: string } | undefined;
  /** The answer waiter parked on awaitAnswer, with the question id it is waiting for. `reject`
   *  releases it with a CredentialSwitchSignal when a held-state switch trips (PRD #1247 M5b). */
  private answerWaiter:
    { questionId: string; resolve: (v: AnswerVerdict) => void; reject: (err: Error) => void } | undefined;
  /** PRD #517 M3: the interactive-task follow-up park waiter (single outstanding), with
   *  the idle bound and the clock reading it armed at. A DISTINCT slot from gateWaiter /
   *  answerWaiter for the same reason those are distinct (one shared slot would have two
   *  owners): an interactive task parks HERE between turns, never at the plan gate or an
   *  ask_user question, so the three are mutually exclusive and each owns its own slot. */
  private followUpWaiter:
    | { resolve: (o: FollowUpOutcome) => void; reject: (err: Error) => void; idleMs: number; parkedAt: number }
    | undefined;
  private readonly sleepFn: (ms: number, signal?: AbortSignal) => Promise<void>;
  private readonly notify: ((text: string) => void) | undefined;
  private readonly onCancel: (() => void) | undefined;
  private readonly onPlanExpiry: (() => void) | undefined;
  /** PRD #517 M3: clock the follow-up park's idle window measures against. */
  private readonly now: () => number;
  /** PRD #1247 M5b: the claim-lane generation this channel guards a credential switch against. */
  private readonly claimGeneration: number;
  /** Issue #1800: receipts for follow-ups an executor really put into a prompt. */
  private readonly inclusions: InclusionReporter;

  constructor(
    private readonly client: WorkerClient,
    private readonly runId: string,
    private readonly pollMs: number,
    private readonly log: Logger,
    /** Aborted when a `cancel` input arrives; wired to the executor's ctx.signal. Replaced (not
     *  readonly) by an applied in-place switch: see cancelSignal(). */
    private cancel: AbortController,
    opts: SteeringOptions = {},
  ) {
    this.sleepFn = opts.sleep ?? sleep;
    this.notify = opts.notify;
    this.onCancel = opts.onCancel;
    this.onPlanExpiry = opts.onPlanExpiry;
    this.now = opts.now ?? Date.now;
    this.claimGeneration = opts.claimGeneration ?? 0;
    this.inclusions = new InclusionReporter(client, runId, this.claimGeneration, log);
    this.receiptDeadlineMs = opts.receiptDeadlineMs ?? ACTIVE_APPLY_DEADLINE_MS;
    this.replayPageLimit = opts.replayPageLimit ?? REPLAY_PAGE_LIMIT;
    this.withheldSwitchCancelProbeMs = opts.withheldSwitchCancelProbeMs ?? WITHHELD_SWITCH_CANCEL_PROBE_MS;
  }

  /** Seed the sticky `stop` state at construction time (issue #552 M3), before the poll
   *  loop starts. A graceful `uzi run stop` is stamped durably as runs.stop_kind='stopped'
   *  (PRD #517 M4) but the steering input may already have been applied, so a worker
   *  that dies before winding the park down loses the in-memory flag and the input never
   *  re-delivers. The claim re-delivers the durable fact as `stop_pending`; seeding it here
   *  reconstructs the same state a live `stop` input would have set (~:454), so the next
   *  interactive park resolves { kind:"ended", reason:"stopped" } immediately instead of
   *  waiting out the idle timeout. Idempotent with a later live `stop` input. */
  seedStopRequested(): void {
    this.stopRequested = true;
  }

  /** Seed the sticky pause state at construction time (PRD #1190 M2), before the poll loop
   *  starts — the direct analog of seedStopRequested. A pause request lives durably in the
   *  runs.pause_* columns and survives every requeue, but the steering input that carried it is
   *  applied on a prior claim, so a resumed worker's fresh channel starts pauseMode=null. The claim
   *  re-delivers the durable fact (pause_pending + pause_mode); seeding it here reconstructs the
   *  same state a live `pause` input would have set. The executor then reads this seeded mode at
   *  its FIRST loop boundary (ctx.pauseModeRequested → getPauseMode) and honours it as an initial
   *  pause request there, so a resumed pause PARKS at its first boundary as an ACK-INDEPENDENT
   *  fallback — a real safety net if the running-report ACK's pause_requested regresses (an
   *  older/buggy server). In the normal case the ACK also re-fires pause_requested, so the seed is
   *  redundant; making it load-bearing means a resumed pause no longer depends solely on the ACK.
   *  (It PARKS at the boundary; it does not abort a turn — there is no in-flight turn at a loop
   *  boundary. The immediate turn-drop of a live `now` pause is route()'s job.) Only seeds a
   *  recognised mode; ignores a garbage value (leaves pauseMode null). Idempotent with a later
   *  live `pause` input. */
  seedPauseRequested(mode: string | undefined): void {
    // PRD #1497 M2: `wall` is seeded too — a run re-claimed with pause_pending + pause_mode='wall'
    // (its worker died with the sweep's wall request pending, or it was resumed after a server-side
    // park) parks at its FIRST loop boundary before spending a turn (the executor reads getPauseMode
    // → routes to the wall seam), an ACK-independent fallback beside the running-report's pauseRequested.
    if (mode === "milestone" || mode === "now" || mode === "wall") this.pauseMode = mode;
  }

  /** The sticky owner-requested pause mode, or null when none is pending (PRD #1190 M2). Read in
   *  PRODUCTION by the executor at its first loop boundary (via the runner's ctx.pauseModeRequested
   *  wiring) so a seeded/steered pause parks even if the running-report ACK's pauseRequested
   *  regressed — see seedPauseRequested. Also read by the M2 tests. */
  getPauseMode(): PauseMode {
    return this.pauseMode;
  }

  /** Open a window in which a routed owner `now` pause is only recorded (no cancel abort, no
   *  lifecycle abort, no interrupt). Nesting-safe; the returned release is idempotent. Used around
   *  retained re-claim recovery so a pause delivered mid-recovery cannot stop the run before the
   *  runner settles it as a checkpointed pause. */
  deferOwnerPauseNow(): () => void {
    this.ownerPauseDeferrals++;
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.ownerPauseDeferrals--;
    };
  }

  /** True when an owner `now` pause was recorded inside a deferral window and is still pending. */
  deferredPauseNowPending(): boolean {
    return this.deferredPauseNow && this.pauseMode === "now";
  }

  /**
   * PRD #1809 D4: the hard disk-pressure layer's local entry point, beside {@link route}. Records
   * the sticky `disk` mode, then drops the in-flight turn exactly as a `now`/`wall` pause does: the
   * shared cancel controller aborted with a PauseNowSignal (the pre-registration safety net), and
   * the re-armable pause-now interrupt (which also trips a turn that starts after the controller
   * was spent). The executor reads getPauseMode() on the resulting PauseNowSignal and takes the
   * disk park, never an owner pause park. Idempotent.
   */
  requestDiskStop(): void {
    if (this.pauseMode === "disk") return;
    this.pauseMode = "disk";
    this.revokeStop("disk");
    const signal = new PauseNowSignal();
    this.abortCancel(signal);
    this.abortLifecycle(signal);
    this.pauseNowInterrupt?.();
  }

  /** PRD #1497 M2: clear a STICKY `wall` pause mode. Called by the executor after a REFUSED
   *  wall_park (the server answered a non-`paused` status because the owner extended in the
   *  request-then-park window): the run continues, so the sticky wall mode must be cleared or the
   *  next loop boundary would route to the wall seam again. Deliberately clears ONLY when the mode
   *  is `wall` — a concurrent owner `now`/`milestone` pause set after the wall was refused must
   *  survive. Idempotent; a no-op when no wall is pending. */
  clearWallMode(): void {
    if (this.pauseMode === "wall") this.pauseMode = null;
  }

  /** True once a `cancel` input has been seen (sticky, PRD #1190 rework N2). The executor reads it
   *  at each loop boundary (ctx.cancelRequested) so a cancel that arrives after the shared abort
   *  controller was already consumed by a `now` pause is still honored — the controller cannot
   *  re-fire, so this sticky flag is the durable record the loop re-checks. */
  isCancelled(): boolean {
    return this.cancelled;
  }

  /** Record authenticated API cancellation without routing an input or notifying onCancel.
   * The runner installs its maintenance budget before aborting model/lifecycle listeners. */
  markCancelled(): void {
    this.cancelled = true;
    this.revokeStop("cancel");
  }

  /** One bounded input observation for a refused capture disposition. Receipt-mode
   * reads keep ACK/routing ownership with the poller and verify cancellation ownership.
   * Legacy GET already consumed its rows, so route them here with the normal dedupe.
   * The caller supplies the existing capture signal; this adds no retry loop. */
  async observePendingCancellation(signal: AbortSignal): Promise<void> {
    if (!Number.isSafeInteger(this.claimGeneration) || this.claimGeneration <= 0 ||
        this.fence !== undefined || this.terminalLifecycle.signal.aborted) return;
    const reply = await this.client.getInputs(this.runId, this.claimGeneration, signal, 64 * 1024);
    signal.throwIfAborted();
    if (this.fence !== undefined || this.terminalLifecycle.signal.aborted || reply.staleObservation ||
        reply.terminalCancelled || !validBatch(reply.inputs)) return;
    if (!reply.receipts) {
      this.legacyInputsSeen = true;
      // Legacy GET already consumed this batch. Preserve its normal FIFO routing
      // and metadata; it has no receipt ACK/APPLIED phase to replay it later.
      for (const input of reply.inputs) {
        if (this.routedIds.has(input.id)) continue;
        this.routedIds.add(input.id);
        this.route(input.kind, input.body ?? undefined, input.id, false, input.created_at, parseGateBinding(input));
      }
      return;
    }
    if (!reply.inputs.some(input => input.kind === "cancel")) return;
    // Receipt-mode GET is read-only and does not fence its generation. Recheck the
    // existing ownership seam after reading; generation is monotonic, and reports
    // remain fenced server-side if ownership changes again after this observation.
    const owner = await this.client.getRunOwnership(this.runId, signal);
    signal.throwIfAborted();
    if (this.fence === undefined && !this.terminalLifecycle.signal.aborted &&
        owner.status === "running" && owner.claim_generation === this.claimGeneration &&
        owner.claim_released === false) this.markCancelled();
  }

  /** One bounded, NON-COMMITTING, read-only probe for the held-predecessor seam: a single
   * ownership read, never an input read (an older api consumes inputs on read, so reading them here
   * could lose a cancel). `cancel` only when the server reports `cancellation_requested === true` for
   * a row that is positively this claim generation, unreleased and in an accepted status; anything
   * else, including a field an older api does not serve, is `unknown`. It never calls markCancelled
   * and never routes: the caller commits only after its own safety re-check. */
  async readCancellationRequested(
    signal: AbortSignal, acceptedStatuses: readonly string[],
  ): Promise<"cancel" | "unknown"> {
    const blocked = (): boolean => this.fence !== undefined || this.terminalLifecycle.signal.aborted;
    if (!Number.isSafeInteger(this.claimGeneration) || this.claimGeneration <= 0 || blocked()) return "unknown";
    const owner = await this.client.getRunOwnership(this.runId, signal);
    signal.throwIfAborted();
    return owner.cancellation_requested === true && acceptedStatuses.includes(owner.status) &&
      owner.claim_generation === this.claimGeneration && owner.claim_released === false && !blocked()
      ? "cancel" : "unknown";
  }

  /** Register the re-armable pause-now interrupt (see pauseNowInterrupt, PRD #1190 rework N2).
   *  Last-wins; the runner wires it to the executor's per-run trip so a `now` pause drops the
   *  current turn even after the shared abort controller has been spent by an earlier `now`. */
  onPauseNow(cb: () => void): void {
    this.pauseNowInterrupt = cb;
  }

  /** PRD #2603: register a callback fired when a poll changes the Now-summary setting. Last-wins.
   *  It runs after the tick's inputs are routed, in its own try/catch, so a throw never skips
   *  routing or counts as an input-poll failure. */
  onNowSummaryChange(cb: () => void): void {
    this.nowSummaryChangeCb = cb;
  }

  /** Register the re-armable credential-switch interrupt (see credentialSwitchInterrupt, PRD #1247
   *  M5b). Last-wins; the runner wires it to the executor's per-run trip so a held-state switch
   *  drops the current turn even after the shared abort controller has been spent. */
  onCredentialSwitch(cb: () => void): void {
    this.credentialSwitchInterrupt = cb;
  }

  /** PRD #1247 M5b: the generation of a held-state credential switch pending for THIS claim, or
   *  undefined when none is pending. Read by the runner's CredentialSwitchSignal catch arm so
   *  enterCredentialSwitch knows which generation it is releasing (it equals this claim's
   *  generation by construction — maybeTripCredentialSwitch fires only on a generation match). */
  pendingCredentialSwitch(): number | undefined {
    return this.pendingSwitch?.generation;
  }

  /** Issue #4201: the pending switch's generation, op id and optional server target (the op id is absent
   *  on a v1 server's signal), or undefined when none is pending. */
  pendingCredentialSwitchOp(): { generation: number; opId?: string; targetSecretId?: string } | undefined {
    return this.pendingSwitch ? { ...this.pendingSwitch } : undefined;
  }

  /** Issue #4201: the lifecycle (cancel) signal steering currently aborts. After an applied in-place
   *  switch it is a fresh signal; read it at use time and never cache it. */
  cancelSignal(): AbortSignal {
    return this.cancel.signal;
  }

  /** Issue #4201: `cb` runs with the fresh signal each time an applied switch replaces the cancel
   *  controller, so the runner can re-wire whatever listened to the spent one. Returns an unsubscribe. */
  onCancelSignalReplaced(cb: (signal: AbortSignal) => void): () => void {
    this.cancelReplacedListeners.add(cb);
    return () => { this.cancelReplacedListeners.delete(cb); };
  }

  /** Issue #4201: whether `reason` is the abort reason of a switch that has settled in place, so a
   *  guard that treats a spent shared cancel controller as a stop can leave it out. */
  isSettledSwitchSignal(reason: unknown): boolean {
    return typeof reason === "object" && reason !== null && this.settledSwitchSignals.has(reason);
  }

  /** Issue #3974: true once an owner cancel was committed while a credential switch was withheld.
   *  The runner reads it at its switch choke points and takes the cancelled route instead. */
  cancelCommittedUnderWithheldSwitch(): boolean {
    return this.withheldSwitchCancelCommitted;
  }

  /** Issue #3974: the predicate under which the api withholds every input row behind a switch
   *  signal, so a queued owner cancel cannot reach this worker through GET inputs. It applies to workers
   *  whose /inputs do not drain under a pending switch. An in-place-negotiated Claude worker with input
   *  receipts keeps draining (api inPlaceSwitchDrains); only its APPLIED receipts are fenced (own revise_plan batches
   *  and retries of already-applied rows excepted; see api receiptInactiveReason). */
  private withheldSwitchCancelEligible(generation: number | undefined): boolean {
    return generation === this.claimGeneration && this.pendingSwitch === undefined &&
      (this.holdActive() || this.switchDeferDepth > 0) && !this.cancelled && this.fence === undefined &&
      !this.terminalLifecycle.signal.aborted;
  }

  /** The cancel effects shared by the `cancel` input and the withheld-switch cancel commit. */
  private commitCancel(): void {
    // Sticky BEFORE the abort: the abort's listeners run synchronously and read it (a parked
    // delivery waiter resolves on a cancel instead of rejecting with the AbortError).
    this.markCancelled();
    try { this.onCancel?.(); }
    finally {
      try { this.abortCancel(); }
      finally { this.abortLifecycle(); }
    }
  }

  /** Issue #3974: while a switch is withheld the api serves no input rows, so an owner Cancel never
   *  arrives. Each poll makes one bounded, non-committing ownership probe (one probe per poll, not a
   *  single probe per flight); commit the cancel only on a positive answer after a synchronous
   *  re-check. Any failure is "unknown": nothing committed, no delivery/receipt failure counted. */
  private async probeWithheldSwitchCancel(generation: number): Promise<void> {
    const reasons: AbortSignal[] = [
      AbortSignal.timeout(this.withheldSwitchCancelProbeMs),
      this.terminalLifecycle.signal, this.lifecycle.signal, this.probeStop.signal,
    ];
    // A PauseNow aborts this.cancel with a PauseNowSignal AND aborts this.lifecycle (abortLifecycle
    // with terminal=false), so the lifecycle signal above already ends probes until rearmLifecycle
    // replaces it. Leaving the spent PauseNow cancel signal out only keeps it from ending the probes
    // made after that rearm; any other cancel.signal abort ends the probe.
    if (!(this.cancel.signal.aborted && this.cancel.signal.reason instanceof PauseNowSignal)) {
      reasons.push(this.cancel.signal);
    }
    let verdict: "cancel" | "unknown" = "unknown";
    try {
      verdict = await this.readCancellationRequested(
        AbortSignal.any(reasons), ["running", "claimed", "awaiting_approval", "awaiting_input"]);
    } catch (err) {
      this.log.warn("steering: withheld-switch cancel probe did not complete", {
        run_id: this.runId, error: errMessage(err),
      });
      return;
    }
    // Re-check synchronously: state may have moved while the probe was in flight.
    if (verdict !== "cancel" || !this.withheldSwitchCancelEligible(generation)) return;
    this.withheldSwitchCancelCommitted = true;
    this.log.info("steering: owner cancel observed while a credential switch is withheld", { run_id: this.runId });
    this.commitCancel();
  }

  /** PRD #1247 M5b (BLOCKING-3 rework): re-arm the credential-switch trip after a give-up whose
   *  stamp-clear the server POSITIVELY confirmed. Clears pendingSwitch so a LATER
   *  same-generation switch signal — a re-request the owner makes on the STILL-OPEN claim, whose
   *  generation is pinned to claim_generation for the claim's lifetime — can trip again. Without
   *  it the once-only guard in maybeTripCredentialSwitch permanently drops every subsequent signal
   *  for that claim. Call it ONLY after a CONFIRMED clear on a give-up-continue, never on a
   *  retain-and-stop (where the server stamp may still be pending). */
  rearmCredentialSwitch(): void {
    this.pendingSwitch = undefined;
    // Issue #1604: the claim stays active and the switch is cleared, so the plan-gate inputs a
    // pending switch refused are due their APPLIED again.
    this.approveRefusedBySwitch = false;
    if (this.parkedReady.length > 0) this.markReady(this.parkedReady.splice(0));
    if (this.heldForSwitch.length > 0) this.markReady(this.heldForSwitch.splice(0));
  }

  /** Issue #4201: the in-place rearm. Records `opId` as settled (so a late poll that still carries it
   *  is ignored), clears the pending switch and runs rearmCredentialSwitch's body. On "applied" only,
   *  and only when the switch was the SOLE revoker of the checkpoint authority, a fresh controller
   *  replaces the revoked one; a fence, shutdown, disk stop, cancel or terminal abort keeps it revoked.
   *  rearmLifecycle stays the runner's call after the sink. */
  settleCredentialSwitch(opId: string, outcome: "applied" | "gave_up" | "cleared"): void {
    this.settledOps.delete(opId);
    this.settledOps.add(opId);
    while (this.settledOps.size > SETTLED_OPS_MAX) {
      const oldest = this.settledOps.values().next().value as string;
      this.settledOps.delete(oldest);
    }
    // A delayed settlement may remember its op, but cannot clear a replacement.
    if (this.pendingSwitch !== undefined && this.pendingSwitch.opId !== opId) return;
    this.inPlaceSettledGeneration = this.claimGeneration;
    const spent = this.cancel.signal;
    const spentBySwitch = spent.aborted && spent.reason instanceof CredentialSwitchSignal;
    if (spentBySwitch) this.settledSwitchSignals.add(spent.reason);
    this.rearmCredentialSwitch();
    // An AbortController cannot be reset, so every `!cancel.signal.aborted` guard (fence, disk stop,
    // cancel, pause now/wall, a later switch trip) would silently drop its reason on the spent one.
    // Replace it, then tell the runner so it follows the new signal (cancelSignal()).
    // A stop that landed while the spent controller carried the pending switch (a cancel, fence, disk
    // stop, shutdown or a newer switch) was deferred by abortCancel; it aborts the fresh controller at
    // once, so replacing the controller never erases it (issue #4201 review BN1).
    const deferred = this.deferredCancelAbort;
    this.deferredCancelAbort = undefined;
    let replaced = false;
    if (spentBySwitch && outcome === "applied") {
      this.cancel = new AbortController();
      if (deferred) this.cancel.abort(deferred.reason);
      replaced = true;
    }
    if (outcome === "applied" && this.revokedBy.size === 1 && this.revokedBy.has("switch")) {
      this.shutdownStop = new AbortController();
      this.revokedBy.clear();
    }
    // Notify last, each listener isolated: a throwing listener must not skip the re-arm above or the
    // listeners after it.
    if (replaced) {
      for (const cb of this.cancelReplacedListeners) {
        try { cb(this.cancel.signal); } catch { /* a listener failure is the listener's own */ }
      }
    }
  }

  /** Abort the shared cancel controller with `reason`. While a switch is pending and the controller is
   *  already spent by a CredentialSwitchSignal (this switch's, or an earlier settled one's), the first
   *  non-switch reason is kept, and an applied settle aborts the fresh controller with it
   *  (settleCredentialSwitch). Any settle clears it. */
  private abortCancel(reason?: unknown): void {
    const s = this.cancel.signal;
    if (!s.aborted) {
      this.cancel.abort(reason);
      return;
    }
    // Any switch signal counts, settled or not: a second switch that trips on a controller still spent
    // by an earlier (settled) op's signal is pending, and its applied settle replaces the controller.
    // The trip's own signal is not a stop to replay.
    if (this.pendingSwitch !== undefined && s.reason instanceof CredentialSwitchSignal &&
        !(reason instanceof CredentialSwitchSignal) && this.deferredCancelAbort === undefined) this.deferredCancelAbort = { reason };
  }

  /** A hold changes behaviour only while no switch is pending: with one pending, every path runs as
   *  it does without a hold. */
  private holdActive(): boolean {
    return this.switchHoldDepth > 0 && this.pendingSwitch === undefined;
  }

  /** Whether a switch hold (holdCredentialSwitch) is open on this channel. Production never calls it: the
   *  channel's own decisions read holdActive(), which also requires that no switch is pending. This is a
   *  read-only view of the hold depth kept for tests (runner-credential-switch-cross-check, steering,
   *  steering-withheld-switch-cancel) to observe that a hold is open. */
  credentialSwitchHoldOpen(): boolean {
    return this.switchHoldDepth > 0;
  }

  /** Open a counted hold: a matching credential switch is latched, not tripped, until the last
   *  handle closes. Close with `service: true` at a verified release (trips synchronously if a
   *  generation is latched), or `service: false` to discard the latch (the stamp rides every poll,
   *  so a later poll trips normally). Each handle closes at most once.
   *  Boundary: `service: false` leaves parked / heldForSwitch ids where they are; they wait for the
   *  stamp's next poll trip (and a later give-up rearm) or for the next claim. */
  holdCredentialSwitch(): CredentialSwitchHold {
    this.switchHoldDepth++;
    let closed = false;
    let resolveLatch!: () => void;
    const latchPromise = new Promise<void>((resolve) => { resolveLatch = resolve; });
    if (this.latchedSwitchGeneration !== undefined) resolveLatch();
    else this.latchResolvers.add(resolveLatch);
    return {
      latched: () => this.latchedSwitchGeneration !== undefined,
      whenLatched: () => latchPromise,
      close: ({ service }) => {
        if (closed) return;
        closed = true;
        this.latchResolvers.delete(resolveLatch);
        this.switchHoldDepth--;
        if (this.switchHoldDepth > 0) return;
        const generation = this.latchedSwitchGeneration;
        const opId = this.latchedSwitchOpId;
        const targetSecretId = this.latchedSwitchTargetSecretId;
        this.latchedSwitchGeneration = undefined;
        this.latchedSwitchOpId = undefined;
        this.latchedSwitchTargetSecretId = undefined;
        if (service && generation !== undefined) this.maybeTripCredentialSwitch(generation, opId, targetSecretId);
      },
    };
  }

  /** PRD #1247 M5b (MINOR-7): the PUBLIC entry the runner's reportState closure calls to feed the
   *  state-ack's credential_switch signal into the SAME trigger the /inputs poll uses. It reuses
   *  maybeTripCredentialSwitch's guards verbatim — the generation match, the once-only idempotency,
   *  and the defer window — so the two transports compose (a switch trips at most once, whichever the
   *  ack or a poll observes first) and a failing /inputs poll can no longer disable the advertised
   *  secondary transport. */
  tripCredentialSwitch(generation: number, opId?: string, targetSecretId?: string): void {
    this.maybeTripCredentialSwitch(generation, opId, targetSecretId);
  }

  /** PRD #1247 M5b (MAJOR-6): open a defer window — a matching credential_switch signal is held
   *  (not tripped, not aborting) until the window closes. Used around a plan-REVISION planning turn
   *  so a switch releases the claim only after gatePlan has persisted the revised plan (a release
   *  before that is replayed since issue #1604, at the cost of a second revision turn).
   *  Counted, so a defer window that itself nests one composes; balanced by endCredentialSwitchDefer.
   *  For a bound human revision (#4806) the window spans the revision turn, its ask_user sub-park and the
   *  revised gate's checkpoint and publication, up to the applied awaiting_approval ACK. A trip that arrives
   *  once the window closes lands at the gate's verdict wait. */
  beginCredentialSwitchDefer(): void {
    this.switchDeferDepth++;
  }

  /** PRD #1247 M5b (MAJOR-6): close a defer window opened by beginCredentialSwitchDefer. The pending
   *  signal is NOT re-tripped here — it rides every poll, so the next poll after the window closes
   *  trips it, by which point the revised plan is persisted. When that poll lands before the gate
   *  waiter is armed, the gate wait rejects at once (issue #1604), so the release is never lost.
   *  For a bound human revision (#4806) the window closes only after the applied awaiting_approval ACK,
   *  so a trip that arrives after the close lands at the gate's verdict wait. */
  endCredentialSwitchDefer(): void {
    if (this.switchDeferDepth > 0) this.switchDeferDepth--;
  }

  /** Start the poll loop (idempotent). Runs until stop(). */
  start(): void {
    if (this.loop) return;
    this.loop = this.pollLoop().finally(() => { this.loopEnded = true; this.releaseQuiesce(); });
  }

  /**
   * Issue #5068: park the poll loop between ticks and resolve once it is parked, i.e. once any in-flight held
   * batch has finished its GET, ACK, route and applied receipt. It parks only with no batch held, so a verdict
   * routed during the final cycle is buffered (takeBufferedGateEvent) when this resolves. Unlike stop() it is
   * reversible: probeStop, the ready and discard lanes and the inclusion reporter stay alive, and resume()
   * rearms the loop. Resolves at once for a channel whose loop is not running; throws the error that ended the
   * flight (a claim fence or a given-up receipt), so the caller takes the existing stop route.
   */
  async quiesce(): Promise<void> {
    if (this.flightEnded) throw this.flightEnded;
    if (!this.loop || this.stopped || this.loopEnded) return;
    this.quiesceRequested = true;
    if (!this.parkedNow) await new Promise<void>((resolve) => { this.quiesceWaiters.push(resolve); });
    if (this.flightEnded) throw this.flightEnded;
  }

  /** Issue #5068: rearm a loop parked by quiesce(). A no-op for a loop that is not parked or requested. */
  resume(): void {
    this.quiesceRequested = false;
    const wake = this.parkWake;
    this.parkWake = undefined;
    wake?.();
  }

  /** Release every quiesce() caller and a parked loop: the loop is exiting or the channel is stopping. */
  private releaseQuiesce(): void {
    this.quiesceRequested = false;
    const wake = this.parkWake;
    this.parkWake = undefined;
    wake?.();
    for (const resolve of this.quiesceWaiters.splice(0)) resolve();
  }

  /** The loop's park point: only with no batch held, so a request waits out a held batch's receipts. */
  private async parkIfQuiesced(): Promise<void> {
    this.parkedNow = true;
    try {
      for (const resolve of this.quiesceWaiters.splice(0)) resolve();
      await new Promise<void>((resolve) => { this.parkWake = resolve; });
    } finally {
      this.parkedNow = false;
    }
  }

  /** Issue #5068: the gate event already buffered for `epoch`, taken exactly as a parked waiter would take it
   *  (a sticky cancel, a revise, then an approve or reject), or undefined. Used once a quiesce settled. */
  takeBufferedGateEvent(epoch: number): PlanVerdict | undefined {
    return this.takeGateEvent(epoch);
  }

  /** Stop polling and await the loop's exit. */
  async stop(): Promise<void> {
    this.stopped = true;
    this.probeStop.abort();
    this.releaseQuiesce();
    if (this.loop) await this.loop;
    // Issue #1604: a ready gate input gets its bounded stop attempts too; one still awaiting its
    // result (state i) stays unapplied for the next claim.
    this.kickReady();
    if (this.readyLane) await this.readyLane;
    // Disposed approves get their bounded stop attempts at a discard too.
    this.kickDiscard();
    if (this.discardLane) await this.discardLane;
    // Issue #1800: the final turn's inclusion receipt is marked after the run's last report, so
    // it is drained here (bounded) rather than left to a poll tick that may never come.
    await this.inclusions.drain();
  }

  /** The current gate epoch — the plan version verdicts/revises are stamped against.
   *  The runner awaits this at each round; a buffered event at a LOWER epoch is stale. */
  currentEpoch(): number {
    return this.gateEpoch;
  }

  /**
   * Advance to a new revision round (PRD #41): increment the epoch and return it. The
   * runner's gatePlan calls this AT THE awaiting_approval RE-report — immediately AFTER
   * reporting the next plan version and before it awaits the new round — NOT when the
   * revise is dequeued. The revision planning turn runs BETWEEN rounds; bumping when the
   * revise is taken would leave that whole window at the new epoch, so an approve clicked
   * mid-revision would be accepted at the v2 gate (a plan no human saw). Bumping at the
   * re-report stamps such a mid-revision approve at the PRIOR epoch, so it goes stale.
   * The FIRST round is not bumped (epoch 0), so a verdict already sitting in the consume-
   * on-read /inputs queue when the gate opens still applies to the initial plan. Issue #1604:
   * except on a resumed claim that does not re-present its persisted plan (a "" re-plan, a
   * resumed revise, an executor that never re-presents) or whose replayed verdicts cannot be judged
   * (no usable resume_plan_at): the runner marks the run gated up front,
   * so that first gate bumps too and a replayed verdict aimed at the persisted plan goes stale. The
   * executor drives the revision loop through ctx.gatePlan:
   *
   *   let v = await gatePlan(planMd);          // runner: awaitGateEvent at current epoch
   *   while (v.kind === "revise") {            // feedback → run a fresh plan turn
   *     const newPlan = await revise(v.feedback);
   *     v = await gatePlan(newPlan);           // runner bumps the epoch at the v2 re-report
   *   }
   */
  bumpEpoch(): number {
    // Issue #1604: this claim's first gate is shown. Once the replayed backlog is drained as well, a
    // verdict read from then on was sent against a plan this claim offered (see setReplayCutoff's
    // fail-closed mode); a verdict still in the backlog when the gate was shown was not.
    this.firstGateShown = true;
    this.endUnjudgedWindow();
    return ++this.gateEpoch;
  }

  /**
   * Resolve once the next actionable gate event for `epoch` is known (PRD #41). If one
   * already arrived it resolves immediately (buffered). Precedence, evaluated together:
   *   - a sticky `cancel` is epoch-exempt and always wins immediately;
   *   - a CURRENT-epoch revise beats a buffered current-epoch approve/reject (so a
   *     batched [revise, approve] yields the revision round, never the stale approve);
   *   - a current-epoch approve/reject applies when no current-epoch revise is pending;
   *   - PRIOR-epoch approve/reject/revise are discarded with a feed notice (they were
   *     written against a plan version that has since been revised).
   * Only one gate is awaited at a time (one plan turn is in flight per run).
   */
  awaitGateEvent(epoch: number, signal?: AbortSignal): Promise<PlanVerdict> {
    return this.waitGateEvent(epoch, signal);
  }

  /** Recovery takes only an exact source-bound replacement or rejection, or sticky cancel.
   * Approvals, follow-ups and rows with unknown/stale bindings remain untouched.
   */
  awaitRevisionRecoveryEvent(sourceRevision: number, afterInputId: number, signal?: AbortSignal): Promise<PlanVerdict> {
    if (!Number.isSafeInteger(sourceRevision) || sourceRevision <= 0 ||
        !Number.isSafeInteger(afterInputId) || afterInputId <= 0)
      return Promise.reject(new Error("invalid revision recovery identity"));
    return this.waitGateEvent(this.gateEpoch, signal, { sourceRevision, afterInputId });
  }

  private waitGateEvent(epoch: number, signal?: AbortSignal,
    recovery?: { sourceRevision: number; afterInputId: number }): Promise<PlanVerdict> {
    if (signal?.aborted) return Promise.reject(signal.reason instanceof Error ? signal.reason : new Error("gate wait aborted"));
    // Issue #1673: the poll loop has stopped for good, so a new park would never be serviced. Checked
    // first: an event taken now would mark inputs ready with no lane left to apply them.
    if (this.flightEnded) return Promise.reject(this.flightEnded);
    if (this.gateWaiter && (recovery || this.gateWaiter.recovery))
      return Promise.reject(new Error("gate waiter already active"));
    const v = recovery ? this.takeRevisionRecoveryEvent(recovery.sourceRevision, recovery.afterInputId) : this.takeGateEvent(epoch);
    if (v) return Promise.resolve(v);
    // Issue #1604: a switch that tripped with no waiter parked (a switch deferred across a revision
    // turn trips as soon as the window closes, before this gate wait is armed) releases the claim
    // here, so the idempotency guard can never swallow it.
    if (this.pendingSwitch !== undefined) return Promise.reject(new CredentialSwitchSignal());
    return new Promise<PlanVerdict>((resolve, reject) => {
      const done = (): void => {
        signal?.removeEventListener("abort", onAbort);
        if (this.gateWaiter === waiter) this.gateWaiter = undefined;
      };
      const waiter = {
        epoch,
        recovery,
        resolve: (v: PlanVerdict): void => { done(); resolve(v); },
        reject: (err: Error): void => { done(); reject(err); },
      };
      const onAbort = (): void => waiter.reject(signal?.reason instanceof Error ? signal.reason : new Error("gate wait aborted"));
      this.gateWaiter = waiter;
      signal?.addEventListener("abort", onAbort, { once: true });
      if (signal?.aborted) onAbort();
    });
  }

  /** Backward-compat entry: await a verdict at the CURRENT epoch (PRD #41). A caller
   *  that never bumps (epoch 0) matches epoch-0 inputs, preserving pre-revision
   *  behaviour for callers that only ever gate once. */
  awaitVerdict(): Promise<PlanVerdict> {
    return this.awaitGateEvent(this.gateEpoch);
  }

  /**
   * Resolve once the answer to question `questionId` is known (PRD #88 M1). If one
   * already arrived it resolves immediately (buffered — the lost-wakeup case is real
   * here, because the poll loop may ACK and route the
   * answer between the park being decided and this being called).
   *
   * Keyed on the question's IDENTITY, not on an epoch or an arrival ordinal, and that
   * is the whole point rather than a detail. A worker death re-queues the run; the
   * resumed worker re-parks on the same question with the same id, so an answer the
   * user submitted before the death still matches and is honoured. Every
   * when-based alternative rejects it — silently, and through an event the user
   * neither caused nor can see.
   */
  awaitAnswer(questionId: string): Promise<AnswerVerdict> {
    const v = this.takeAnswerEvent(questionId);
    if (v) return Promise.resolve(v);
    // Issue #1673: the poll loop has stopped for good, so a new park would never be serviced.
    if (this.flightEnded) return Promise.reject(this.flightEnded);
    // Issue #1604: see awaitGateEvent — a switch that tripped with no waiter parked.
    if (this.pendingSwitch !== undefined) return Promise.reject(new CredentialSwitchSignal());
    return new Promise<AnswerVerdict>((resolve, reject) => {
      this.answerWaiter = { questionId, resolve, reject };
    });
  }

  /** Consume the answer for `questionId` if one is due, discarding a buffered answer
   *  that names a different question (with a feed notice). */
  private takeAnswerEvent(questionId: string): AnswerVerdict | undefined {
    // Cancel is sticky and question-exempt, exactly as it is for the plan gate.
    if (this.cancelled) return { kind: "cancel" };
    if (this.answerBuffer) {
      const { answers, questionId: qid } = this.answerBuffer;
      this.answerBuffer = undefined;
      if (qid === questionId) return { kind: "answer", answers };
      this.notify?.(STALE_ANSWER_NOTICE);
    }
    return undefined;
  }

  /** After routing an input, deliver to a parked answer waiter if one is now due. */
  private serviceAnswer(): void {
    if (!this.answerWaiter) return;
    const v = this.takeAnswerEvent(this.answerWaiter.questionId);
    if (!v) return;
    const w = this.answerWaiter;
    this.answerWaiter = undefined;
    w.resolve(v);
  }

  /** Shift the oldest buffered follow-up and advance the last-delivered watermark to its id
   *  (issue #559 M2). The SINGLE delivery site: every place that hands a follow-up to the
   *  executor routes through here so none can forget to advance the watermark — the same
   *  sibling-clear hazard the SQL wake-guard comments guard against. Monotone via Math.max. */
  private takeFollowUp(): { id: number; body: string } | undefined {
    const f = this.followUps.shift();
    if (f)
      this.lastDeliveredFollowUpIdValue = Math.max(
        this.lastDeliveredFollowUpIdValue,
        f.id,
      );
    return f;
  }

  /** issue #559 M2: the highest `follow_up` input id already delivered to the executor —
   *  the wake-guard watermark the runner reports as `open_followup_id` on the interactive
   *  park. Named to avoid colliding with the `lastDeliveredFollowUpIdValue` field. */
  getLastDeliveredFollowUpId(): number {
    return this.lastDeliveredFollowUpIdValue;
  }

  /** Issue #1660: the run's operator constraints, every follow-up received so far in arrival
   *  order, or null when the earlier ones could not be loaded this claim. A copy, so a caller
   *  cannot rewrite the record. */
  operatorConstraints(): readonly string[] | null {
    if (this.operatorConstraintsLost) return null;
    return this.receivedFollowUps.map((f) => f.body);
  }

  /** Issue #1660: the claim-time reload failed; report the constraints unavailable (null). */
  markOperatorConstraintsUnavailable(): void {
    this.operatorConstraintsLost = true;
  }

  /** Issue #1660: seed the constraints earlier claims consumed (GET /follow-ups, already in id
   *  order), before start(). follow_up only, blanks skipped, ahead of anything received live, and
   *  de-duplicated by input id. They are constraints only: the lead is NOT re-delivered them. */
  seedOperatorConstraints(inputs: readonly UserInput[]): void {
    // Atomic: build the whole batch first and touch channel state only once it is complete, so
    // a row that throws leaves nothing half-seeded for a retry to skip as already known.
    const known = new Set([...this.seededFollowUpIds, ...this.receivedFollowUps.map((f) => f.id)]);
    const seeded: { id: number; body: string }[] = [];
    for (const input of inputs) {
      const body = input.body?.trim();
      if (input.kind !== "follow_up" || !body || known.has(input.id)) continue;
      known.add(input.id);
      seeded.push({ id: input.id, body });
    }
    for (const f of seeded) this.seededFollowUpIds.add(f.id);
    for (let i = seeded.length - 1; i >= 0; i--) this.receivedFollowUps.unshift(seeded[i]!);
  }

  /** Dequeue the oldest un-consumed follow-up, or undefined if none. The id travels with the body
   *  so the executor can report the follow-up included (markFollowUpIncluded) once a prompt that
   *  carried it has really started. Retained as the channel's single-entry API (the steering unit
   *  tests use it); executors take batches via pullFollowUps. */
  pullFollowUp(): { id: number; body: string } | undefined {
    return this.takeFollowUp();
  }

  /** Dequeue all pending follow-ups, oldest first, up to `remainingRunes` code points in total
   *  (followUpRunes over the trimmed, queued bodies). An oversized entry never blocks the queue:
   *  when it heads the queue and `batchEmpty` is true (the caller has nothing in the batch yet)
   *  it is taken alone; otherwise it, and everything after it, waits for the next turn (the
   *  longest-prefix precedent in agent/src/batcher.ts). Every take goes through takeFollowUp, so
   *  the delivered watermark covers only the ids actually returned. */
  pullFollowUps(remainingRunes: number, batchEmpty: boolean): { id: number; body: string }[] {
    const taken: { id: number; body: string }[] = [];
    let remaining = remainingRunes;
    for (;;) {
      const head = this.followUps[0];
      if (!head) break;
      const runes = followUpRunes(head.body);
      if (runes <= remaining) {
        taken.push(this.takeFollowUp()!);
        remaining -= runes;
      } else {
        if (batchEmpty && taken.length === 0) taken.push(this.takeFollowUp()!);
        break;
      }
    }
    return taken;
  }

  /** Issue #1800: the executor put follow-up `id` into a prompt whose turn reached the model. Queues an inclusion
   *  receipt (POST /inputs/included), sent on the next poll tick and drained at stop. Idempotent
   *  per id; a failed send is retried, an api without the route is silently dropped. */
  markFollowUpIncluded(id: number): void {
    this.inclusions.mark(id);
  }

  /** Issue #1800: re-queue the owner follow-ups an earlier claim consumed but the api never saw
   *  included (GET /follow-ups rows with inclusion_reported and no included_at), oldest first, for
   *  the lead to deliver again. Call before start(). Non-blank follow_up rows only; an id already
   *  queued (or later routed live) is not queued twice. Only rows from an api that tracks inclusion
   *  qualify: against an older api nothing is re-queued, as before. */
  requeueUnincludedFollowUps(inputs: readonly UserInput[]): void {
    const rows = inputs
      .filter((i) => i.kind === "follow_up" && i.inclusion_reported === true && !i.included_at && !!i.body?.trim())
      .sort((a, b) => a.id - b.id);
    for (const input of rows) {
      if (this.leadQueuedIds.has(input.id)) continue;
      this.leadQueuedIds.add(input.id);
      this.followUps.push({ id: input.id, body: input.body!.trim() });
    }
  }

  /** Issue #3149: snapshot the owner follow-ups earlier claims consumed (GET /follow-ups), for a
   *  reviewed-plan resume that starts a fresh session. Call once, after requeueUnincludedFollowUps:
   *  rows that requeue re-delivers to the lead are excluded (they arrive live), so what remains is
   *  the consumed-and-included history. Non-blank follow_up rows only, trimmed, id order, one per
   *  id. The bound is checked over the WHOLE snapshot; an over-bound history is recorded as such,
   *  never as a truncated list. Only the first call records; later calls are ignored. */
  recordPriorOwnerHistory(inputs: readonly UserInput[]): void {
    if (this.priorHistory) return;
    const byId = new Map<number, string>();
    for (const i of [...inputs].sort((a, b) => a.id - b.id)) {
      const body = i.body?.trim();
      if (i.kind !== "follow_up" || !body || byId.has(i.id)) continue;
      if (i.inclusion_reported === true && !i.included_at) continue; // requeued for the lead instead
      byId.set(i.id, body);
    }
    const entries = [...byId].map(([id, body]) => ({ id, body }));
    // The body budget reuses the per-turn owner-text budget (MAX_FOLLOW_UP_BATCH_RUNES), so the first
    // turn can carry up to about twice that when a live batch rides along. A history over either
    // bound is never truncated: it is recorded "over_bound" and the caller falls back to the human
    // plan gate instead of replaying a partial record as if it were complete.
    const runes = entries.reduce((n, e) => n + followUpRunes(e.body), 0);
    this.priorHistory =
      runes > MAX_FOLLOW_UP_BATCH_RUNES || entries.length > MAX_PRIOR_OWNER_HISTORY_ENTRIES
        ? { status: "over_bound" }
        : { status: "complete", entries };
  }

  /** Issue #3149: the recorded history, "unavailable" when the claim-time reload failed or was
   *  never recorded. Copies, so a caller cannot rewrite the record. */
  priorOwnerHistory(): PriorOwnerHistory {
    if (this.operatorConstraintsLost || !this.priorHistory) return { status: "unavailable" };
    if (this.priorHistory.status === "over_bound") return { status: "over_bound" };
    return { status: "complete", entries: this.priorHistory.entries.map((e) => ({ ...e })) };
  }

  /** Issue #3149: true when follow-up `id` reaches the lead live on this claim (queued by the live
   *  drain or re-queued by requeueUnincludedFollowUps), so a history replay must not repeat it. */
  isLiveDeliveryId(id: number): boolean {
    return this.leadQueuedIds.has(id) || this.routedIds.has(id);
  }

  /** PRD #1416 M2: arm (set/replace) the worker-authoritative safety steer. Called IN-PROCESS by
   *  the runner's divergence detection, never from route(). Latest-wins: a later arm overwrites an
   *  unconsumed one — the body is regenerated from the current tip, so the newest is the truthful
   *  one. Deliberately touches NONE of the follow-up machinery (no watermark advance, no wake
   *  guard), so it can never be mistaken for a server follow-up (D3). */
  pushSafetySteer(text: string): void {
    this.safetySteer = text;
  }

  /** PRD #1416 M2: consume the worker-authoritative safety steer — return it and clear the slot,
   *  so it is delivered exactly once per arm. Both executors call this at their loop top ahead of
   *  pullFollowUps, so the steer is rendered before any follow-up. undefined ⇒ none armed. */
  pullSafetySteer(): string | undefined {
    const steer = this.safetySteer;
    this.safetySteer = undefined;
    return steer;
  }

  /**
   * True when awaitFollowUp would resolve SYNCHRONOUSLY — a cancel or stop is pending, or a
   * follow-up is already buffered from mid-turn — i.e. the run is NOT actually going idle.
   *
   * issue #552 M1: the interactive park calls this BEFORE reporting `awaiting_followup`. That
   * report stamps the open_followup_id wake-guard watermark to MAX(consumed follow_up id); a
   * follow-up consumed MID-TURN (by the poll loop, while the agent worked) is already consumed
   * but NOT yet applied, so folding it into the watermark would make its own wake `running`
   * report fail the `id > watermark` guard and strand a live run at awaiting_followup. When an
   * outcome is already in hand the park is skipped and the outcome serviced directly, so the
   * watermark is stamped only when the run genuinely idles (MAX(consumed) == last APPLIED).
   * Mirrors awaitFollowUp's own precedence (cancelled → stop → buffered follow-up) as a
   * read-only peek that consumes nothing.
   */
  hasPendingFollowUpOutcome(): boolean {
    return this.cancelled || this.stopRequested || this.followUps.length > 0;
  }

  /**
   * Park until the next follow-up for an INTERACTIVE task run (PRD #517 M3), or until the
   * park ENDS: idle after `idleMs` with no follow-up, or a cancel. Modeled on
   * ChatSteering.awaitFollowUp + serviceWaiter (route-then-service, drain-after-arm, single
   * outstanding park, channel-owned idle clock) — NOT on pullFollowUp. The waiter resolves
   * ONLY from serviceFollowUp, called by pollLoop AFTER the entire ACK batch routes.
   * The runner awaits awaitReceiptSettlement before reporting `running`, so the applied
   * receipt settles before the server's wake guard is checked.
   *
   * DRAIN-AFTER-ARM: a follow-up already buffered when this is called (it arrived in the
   * window between the executor deciding to break and arming the waiter) is returned
   * immediately, so a follow-up that races the park boundary is never lost — the drop-on-idle
   * race.
   *
   * Single outstanding park only: the executor parks exactly once per `signal_done`, and an
   * interactive park is mutually exclusive with the plan gate / an ask_user question. A
   * double-arm is a programming error, not a runtime condition — throw rather than silently
   * clobber the earlier waiter.
   */
  awaitFollowUp(idleMs: number): Promise<FollowUpOutcome> {
    if (this.followUpWaiter)
      throw new Error("steering: awaitFollowUp is already parked (double-arm)");
    // Cancel is sticky and always wins immediately, exactly as it does for the plan gate
    // and the answer waiter.
    if (this.cancelled)
      return Promise.resolve<FollowUpOutcome>({
        kind: "ended",
        reason: "cancelled",
      });
    // PRD #517 M4: a `stop` input resolves { kind:"ended", reason:"stopped" } and is serviced
    // AHEAD of a buffered follow-up (an explicit stop wins over a queued turn, Decision 5).
    // Precedence: cancelled (above) → stop (here) → buffered follow-up → idle.
    if (this.stopRequested)
      return Promise.resolve<FollowUpOutcome>({
        kind: "ended",
        reason: "stopped",
      });
    if (this.followUps.length) {
      const f = this.takeFollowUp()!;
      return Promise.resolve<FollowUpOutcome>({
        kind: "followup",
        id: f.id,
        body: f.body,
      });
    }
    // Issue #1673: the poll loop has stopped for good, so a new park would never be serviced.
    if (this.flightEnded) return Promise.reject(this.flightEnded);
    // Issue #1604: see awaitGateEvent — a switch that tripped with no waiter parked.
    if (this.pendingSwitch !== undefined) return Promise.reject(new CredentialSwitchSignal());
    return new Promise<FollowUpOutcome>((resolve, reject) => {
      this.followUpWaiter = { resolve, reject, idleMs, parkedAt: this.now() };
    });
  }

  /** After routing an input batch, deliver to a parked follow-up waiter if one is now due
   *  (PRD #517 M3). Precedence: a cancel ends it (`cancelled`); a pending `stop` ends it with
   *  reason "stopped" AHEAD of the follow-up drain below (PRD #517 M4, Decision 5); then a
   *  buffered follow-up; then idle once `idleMs` has elapsed since it armed. Same route-THEN-
   *  service discipline as serviceGate / serviceAnswer / ChatSteering.serviceWaiter — resolving
   *  from here (post-route) delivers the full ACK batch before apply starts. */
  private serviceFollowUp(): void {
    const w = this.followUpWaiter;
    if (!w) return;
    if (this.cancelled) {
      this.followUpWaiter = undefined;
      w.resolve({ kind: "ended", reason: "cancelled" });
      return;
    }
    // PRD #517 M4: resolve { kind:"ended", reason:"stopped" } here — BEFORE the follow-up
    // drain — when a `stop` input is pending, so an explicit stop wins over a queued turn.
    // Precedence: cancelled (above) → stop (here) → buffered follow-up → idle.
    if (this.stopRequested) {
      this.followUpWaiter = undefined;
      w.resolve({ kind: "ended", reason: "stopped" });
      return;
    }
    if (this.followUps.length) {
      const f = this.takeFollowUp()!;
      this.followUpWaiter = undefined;
      w.resolve({ kind: "followup", id: f.id, body: f.body });
      return;
    }
    if (!this.held?.hasFollowUp && this.now() - w.parkedAt >= w.idleMs) {
      this.followUpWaiter = undefined;
      w.resolve({ kind: "ended", reason: "idle" });
    }
  }

  /** Consume the next actionable gate event for `epoch`, applying the precedence rule
   *  and discarding stale events (with a feed notice) as a side effect. Returns the
   *  verdict to deliver, or undefined when nothing is (yet) actionable. */
  private takeGateEvent(epoch: number): PlanVerdict | undefined {
    // Cancel is epoch-exempt and sticky — it always wins, at any epoch.
    if (this.cancelled) return { kind: "cancel" };
    // A current-epoch revise beats a buffered current-epoch approve/reject.
    const revise = this.takeRevise(epoch);
    if (revise) return revise;
    // A buffered approve/reject: apply it at its own epoch (a bound one at its own revision), else
    // discard as stale. PRD #1795: a bound verdict for a revision not yet confirmed stays buffered.
    if (this.bufferedVerdict) {
      const { verdict, epoch: e, id, binding } = this.bufferedVerdict;
      const match = this.gateMatch(binding, epoch, e);
      if (match === "wait") return undefined;
      this.bufferedVerdict = undefined;
      if (match === "take") {
        // A taken reject stays awaiting its result: the server settles it with the failed
        // transition. A taken approve is final: it is applied on its own, and the report after it
        // waits for that (issue #1604: the only approve ever applied is one a gate took).
        if (verdict.kind === "approve" && id !== undefined) {
          this.takenApproveIds.add(id);
          this.markReady([id]);
        }
        return this.withSourceRevision(verdict, binding);
      }
      // Verdict-specific notice so the feed reads correctly for either kind. Issue #1604: a stale
      // reject is final and applied on its own; a stale approve is never applied.
      this.disposeStale(verdict.kind === "reject" ? "reject_plan" : "approve_plan", id, "epoch");
    }
    return undefined;
  }

  /** Drop the stale (prior-epoch) revises, FIFO, noting each (each is then final and applied on its
   *  own), and take the first current-epoch revise, if any. PRD #1795: a bound revise is stale below
   *  the confirmed revision, taken at it, and stays queued (skipped, not dropped) above it or while
   *  nothing is confirmed. A taken revise stays awaiting its result until settleRevision, and taking
   *  it clears the confirmed revision: the plan it answers is about to be replaced. */
  private takeRevise(epoch: number): PlanVerdict | undefined {
    for (let i = 0; i < this.reviseQueue.length; ) {
      const r = this.reviseQueue[i]!;
      const match = this.gateMatch(r.binding, epoch, r.epoch);
      if (match === "wait") {
        i++;
        continue;
      }
      this.reviseQueue.splice(i, 1);
      if (match === "stale") {
        this.disposeStale("revise_plan", r.id, "epoch");
        continue;
      }
      const verdict = this.withSourceRevision({ kind: "revise", feedback: r.feedback, ...(r.id === undefined ? {} : { inputId: r.id }) }, r.binding);
      this.confirmedGateRevision = undefined;
      return verdict;
    }
    return undefined;
  }

  private withSourceRevision(verdict: PlanVerdict, binding: GateBinding): PlanVerdict {
    const b = this.effectiveBinding(binding);
    return b.kind === "bound" && (verdict.kind === "reject" || (verdict.kind === "revise" && !verdict.automatic))
      ? { ...verdict, sourceGateRevision: b.revision } : verdict;
  }

  /** Non-lead admission checks peek; only the lead consumes its verdict. */
  takeRevisionRecoveryEvent(sourceRevision: number, afterInputId: number, consume = true): PlanVerdict | undefined {
    if (this.cancelled) return { kind: "cancel" };
    const index = this.reviseQueue.findIndex((r) => {
      const b = this.effectiveBinding(r.binding);
      return b.kind === "bound" && b.revision === sourceRevision &&
        r.id !== undefined && Number.isSafeInteger(r.id) && r.id > afterInputId && !!r.feedback.trim();
    });
    if (index >= 0) {
      const r = this.reviseQueue[index]!;
      if (consume) {
        this.reviseQueue.splice(index, 1);
        this.confirmedGateRevision = undefined;
      }
      return { kind: "revise", feedback: r.feedback, inputId: r.id, sourceGateRevision: sourceRevision };
    }
    return this.takeRevisionRecoveryControl(sourceRevision, consume);
  }

  private readonly revisionDispatchObservers = new Set<() => void>();

  /** Input delivery (approve, reject, revise, cancel, follow-up) wakes its observer once per poll tick, after the
   *  batch routes, without adding another API poller. */
  observeGateInputs(check: () => void): () => void {
    this.revisionDispatchObservers.add(check);
    return () => this.revisionDispatchObservers.delete(check);
  }

  // --- Retained same-gate handoff (#4158): non-consuming probes and a deferred approve commit ---------------------

  /** Whether a revise bound to the current gate is queued. Consumes nothing and disposes nothing. */
  hasCurrentRevise(): boolean {
    return this.reviseQueue.some((r) => this.gateMatch(r.binding, this.gateEpoch, r.epoch) === "take");
  }

  /** The next event bound to the current gate at `revision`, without consuming it: cancel, then a current revise,
   *  then a takeable buffered approve (numeric receipt id) or reject. */
  peekHandoffEvent(revision: number): { kind: "cancel" | "reject" | "revise" | "approve" } | undefined {
    if (this.cancelled) return { kind: "cancel" };
    const bound = (binding: GateBinding): boolean => {
      const b = this.effectiveBinding(binding);
      return b.kind === "bound" && b.revision === revision;
    };
    // A revise bound to another revision is not this gate's; an unbound current-epoch revise is (takeRevise honours it).
    if (
      this.reviseQueue.some((r) => {
        const b = this.effectiveBinding(r.binding);
        return (b.kind !== "bound" || b.revision === revision) && this.gateMatch(r.binding, this.gateEpoch, r.epoch) === "take";
      })
    )
      return { kind: "revise" };
    const buffered = this.bufferedVerdict;
    if (buffered && bound(buffered.binding) && this.gateMatch(buffered.binding, this.gateEpoch, buffered.epoch) === "take") {
      if (buffered.verdict.kind === "reject") return { kind: "reject" };
      if (buffered.verdict.kind === "approve" && buffered.id !== undefined && Number.isSafeInteger(buffered.id)) return { kind: "approve" };
    }
    return undefined;
  }

  /** Take the buffered approve for the current gate WITHOUT making it ready: it stays in state (i), taken but not
   *  applied, until commitHandoffApprove or releaseHandoffApprove. Only an approve with a numeric receipt id that
   *  gateMatch takes qualifies (a legacy no-id approve never does); anything else stays buffered for the ordinary
   *  paths. Synchronous, so take, check and commit can run in one tick. */
  takeHandoffApprove(): { id: number; verdict: PlanVerdict } | undefined {
    if (this.hasCurrentRevise()) return undefined;
    const buffered = this.bufferedVerdict;
    if (!buffered || buffered.verdict.kind !== "approve") return undefined;
    const { id, binding, epoch } = buffered;
    if (id === undefined || !Number.isSafeInteger(id)) return undefined;
    if (this.gateMatch(binding, this.gateEpoch, epoch) !== "take") return undefined;
    this.bufferedVerdict = undefined;
    this.handoffTaken.set(id, buffered);
    return { id, verdict: this.withSourceRevision(buffered.verdict, binding) };
  }

  /** Commit a taken approve: exactly what takeGateEvent does on a take, deferred. */
  commitHandoffApprove(id: number): void {
    if (!this.handoffTaken.delete(id)) return;
    this.takenApproveIds.add(id);
    this.markReady([id]);
  }

  /** Put back an approve taken but not committed, as the buffered verdict with its original epoch and binding, so
   *  it is neither applied nor lost. A verdict that arrived meanwhile supersedes it through the usual disposal. */
  releaseHandoffApprove(id: number): void {
    const taken = this.handoffTaken.get(id);
    if (!taken) return;
    this.handoffTaken.delete(id);
    if (this.bufferedVerdict) {
      // A newer verdict arrived while the approve was taken: it speaks, and the older approve is final.
      this.disposeStale("approve_plan", taken.id, "superseded");
      return;
    }
    this.bufferedVerdict = taken;
  }

  /** Whether a committed approve was durably applied, to be read after awaitReceiptSettlement (settlement alone is
   *  no proof: a give-up, a fence or a switch refusal settle the waiters too). "active": the server answered the
   *  APPLIED with active:true and nothing since fenced, failed, parked or held it. "inactive": it answered
   *  active:false (a durable lost reply). Everything else is "uncertain". */
  handoffApproveOutcome(id: number): "active" | "inactive" | "uncertain" {
    const receipt = this.gateReceipts.get(id);
    if (!receipt) return "uncertain";
    // A fenced or failed flight proves nothing, whatever the recorded reply said (a fence reply is itself
    // recorded active:false).
    if (this.fence !== undefined || this.flightEnded !== undefined || this.receiptFailure !== undefined) return "uncertain";
    if (!receipt.active) return "inactive";
    if (
      this.parkedReady.includes(id) || this.heldForSwitch.includes(id) ||
      (this.held?.ids.includes(id) ?? false) || (this.ready?.ids.includes(id) ?? false)
    ) return "uncertain";
    return "active";
  }

  /** Backoff takes cancel/reject without a replacement; dispatch proofs only peek. */
  takeRevisionRecoveryControl(sourceRevision: number, consume = true): PlanVerdict | undefined {
    if (this.cancelled) return { kind: "cancel" };
    const buffered = this.bufferedVerdict;
    if (buffered?.verdict.kind === "reject") {
      const b = this.effectiveBinding(buffered.binding);
      if (b.kind === "bound" && b.revision === sourceRevision) {
        if (consume) this.bufferedVerdict = undefined;
        return { ...buffered.verdict, sourceGateRevision: sourceRevision };
      }
    }
    return undefined;
  }

  /** PRD #1795 (decision 9): the binding as this claim applies it. Only a human-gated claim does
   *  bound/unbound handling; for any other every row reads as legacy. */
  private effectiveBinding(binding: GateBinding): GateBinding {
    return this.humanGated ? binding : LEGACY_BINDING;
  }

  /** PRD #1795: whether a buffered or queued verdict stamped at `entryEpoch` with `binding` acts at
   *  the gate awaited at `epoch`. A bound verdict matches the confirmed revision EXACTLY: equal is
   *  taken, lower is stale, higher (or nothing confirmed yet, the window between persistence and
   *  the ACK) waits. Every other binding keeps the epoch rule. */
  private gateMatch(binding: GateBinding, epoch: number, entryEpoch: number): "take" | "wait" | "stale" {
    const b = this.effectiveBinding(binding);
    if (b.kind === "bound") {
      const confirmed = this.confirmedGateRevision;
      if (confirmed === undefined || b.revision > confirmed) return "wait";
      return b.revision === confirmed ? "take" : "stale";
    }
    return entryEpoch === epoch ? "take" : "stale";
  }

  /**
   * PRD #1795 (decision 6): the gate's applied awaiting_approval ACK confirmed revision `rev`, so a
   * verdict bound to exactly `rev` may now act (and one bound below it is stale). The runner calls
   * it only from that ACK, or on an SDK same-gate reclaim with the claim's resume_gate_revision
   * before the re-presentation (so a pending bound reject or revise acts first).
   */
  setGateRevision(rev: number): void {
    this.confirmedGateRevision = rev;
  }

  /** PRD #1795 (decision 6): no revision is confirmed. The runner calls it at gatePlan entry,
   *  before the report, so a declined, failed or refused report confirms nothing. */
  clearGateRevision(): void {
    this.confirmedGateRevision = undefined;
  }

  /**
   * PRD #1795 (decision 9): whether this claim's plan gate waits on a human. The runner sets it on
   * the claim (not autopilot) and again at a gate forced to a human (a CI-config ci_fix plan). A
   * claim turning human-gated disposes of what it would have disposed of on arrival: a buffered
   * unbound approve and any malformed verdict.
   */
  setHumanGated(humanGated: boolean): void {
    const became = humanGated && !this.humanGated;
    this.humanGated = humanGated;
    if (!became) return;
    const buffered = this.bufferedVerdict;
    if (buffered && (buffered.binding.kind === "malformed" || (buffered.binding.kind === "unbound" && buffered.verdict.kind === "approve"))) {
      this.bufferedVerdict = undefined;
      this.disposeStale(buffered.verdict.kind === "reject" ? "reject_plan" : "approve_plan", buffered.id, buffered.binding.kind);
    }
    for (let i = 0; i < this.reviseQueue.length; ) {
      const r = this.reviseQueue[i]!;
      if (r.binding.kind !== "malformed") {
        i++;
        continue;
      }
      this.reviseQueue.splice(i, 1);
      this.disposeStale("revise_plan", r.id, "malformed");
    }
  }

  /** Issue #1604: a buffered verdict replaced by a newer one is final: a reject is applied with a
   *  notice, an approve is disposed of silently (the newer verdict speaks) and never applied. */
  private supersedeBuffered(): void {
    const buffered = this.bufferedVerdict;
    if (!buffered) return;
    this.bufferedVerdict = undefined;
    this.disposeStale(
      buffered.verdict.kind === "reject" ? "reject_plan" : "approve_plan",
      buffered.id,
      this.gateMatch(buffered.binding, this.gateEpoch, buffered.epoch) === "stale" ? "epoch" : "superseded",
    );
  }

  /** After routing an input, deliver to a parked gate waiter if one is now due. */
  private serviceGate(): void {
    if (!this.gateWaiter) return;
    const { recovery, epoch } = this.gateWaiter;
    const v = recovery ? this.takeRevisionRecoveryEvent(recovery.sourceRevision, recovery.afterInputId) : this.takeGateEvent(epoch);
    if (!v) return;
    const w = this.gateWaiter;
    this.gateWaiter = undefined;
    w.resolve(v);
  }

  /**
   * PRD #1247 M5b: act on a `credential_switch {generation}` signal surfaced by an /inputs poll.
   *
   * ONLY when the generation matches THIS claim's (`this.claimGeneration`): a signal carrying a
   * DIFFERENT generation targets a superseded claim (the run was already reclaimed under a newer
   * generation) and MUST be ignored — acting on it would release a claim that is not this flight's.
   * IDEMPOTENT: fires exactly once per pending switch (the `pendingSwitch` guard), so the
   * continuous idle poll does not re-abort every tick.
   *
   * On a match it does three things, covering every shape a held-state run can be in when the
   * switch lands:
   *   1. records the pending switch (read later by the runner's release state machine);
   *   2. trips the shared cancel controller with a CredentialSwitchSignal reason (the mid-turn
   *      case — the executor's cancel listener maps the reason to REASON_CREDENTIAL_SWITCH) and
   *      invokes the re-armable interrupt (a turn that outlived a spent controller);
   *   3. rejects any parked gate/answer/follow-up waiter with a CredentialSwitchSignal (the idle
   *      case — a run at the plan gate / a question / a follow-up park has NO live SDK turn to
   *      abort, so the awaited promise itself must reject to release the flight).
   */
  private maybeTripCredentialSwitch(generation: number, opId?: string, targetSecretId?: string): void {
    // Issue #3974: an owner cancel was committed under a withheld switch; never enter the switch.
    if (this.withheldSwitchCancelCommitted) return;
    if (generation !== this.claimGeneration) return; // a stale signal for a superseded claim
    // Issue #4201: a signal for an op that already settled (it raced the apply commit) is spent.
    if (opId !== undefined && this.settledOps.has(opId)) return;
    // Issue #4201: any new signal for this generation (deferred or not) ends the window in which a switch_pending
    // refusal can still be a settled op's stale stamp; from here a refusal belongs to the new switch.
    this.inPlaceSettledGeneration = undefined;
    // A switch hold (holdCredentialSwitch): latch the generation and return BEFORE anything is
    // aborted, so the flight looks exactly like one that has not yet polled the stamp. The hold's
    // service-close replays this call at depth 0.
    if (this.holdActive()) {
      const sameOp = this.latchedSwitchGeneration === generation && this.latchedSwitchOpId === opId;
      this.latchedSwitchGeneration = generation;
      this.latchedSwitchOpId = opId;
      if (!sameOp || this.latchedSwitchTargetSecretId === undefined)
        this.latchedSwitchTargetSecretId = targetSecretId;
      for (const resolve of this.latchResolvers) resolve();
      this.latchResolvers.clear();
      return;
    }
    this.revokeStop("switch", new CredentialSwitchSignal());
    // PRD #1247 M5b (MAJOR-6): inside a defer window, DEFER — do NOT set pendingSwitch and do NOT abort.
    // For a bound human revision (#4806) the window spans the revision turn, its ask_user sub-park and the
    // revised gate's checkpoint and publication, up to the applied awaiting_approval ACK. The signal rides
    // every poll, so a trip that arrives once the window closes lands at the gate's verdict wait, by which
    // point the revised plan is persisted.
    if (this.switchDeferDepth > 0) return;
    if (this.pendingSwitch !== undefined) {
      // Already tripped once — idempotent. A NEWER op while one is pending replaces the pending op id
      // (what a `superseded` apply waits for) without aborting again (#4095).
      if (opId !== undefined && opId !== this.pendingSwitch.opId) this.pendingSwitch = { generation, opId, ...(targetSecretId !== undefined ? { targetSecretId } : {}) };
      else if (opId !== undefined && this.pendingSwitch.targetSecretId === undefined && targetSecretId !== undefined)
        this.pendingSwitch = { ...this.pendingSwitch, targetSecretId };
      return;
    }
    this.pendingSwitch = { generation, ...(opId !== undefined ? { opId } : {}),
      ...(targetSecretId !== undefined ? { targetSecretId } : {}) };
    // A taken approve refused during a hold becomes urgent only now that the switch is pending.
    if (this.parkedReady.some((id) => this.takenApproveIds.has(id)) ||
        this.heldForSwitch.some((id) => this.takenApproveIds.has(id))) this.approveRefusedBySwitch = true;
    // Mid-turn: trip the shared controller (guarded on !aborted so we don't double-abort a
    // controller a cancel/pause already spent) and the re-armable interrupt, exactly like a `now`
    // pause. The abort reason is a CredentialSwitchSignal so the executor's cancel listener routes
    // it to REASON_CREDENTIAL_SWITCH, not REASON_CANCELLED.
    const signal = new CredentialSwitchSignal();
    this.abortCancel(signal);
    // A confirmed give-up can continue on this claim; the runner rearms after marker cleanup.
    this.abortLifecycle(signal, false);
    this.credentialSwitchInterrupt?.();
    // Idle at a waiter: reject it so a gate/question/follow-up park (no live turn) is released.
    this.rejectParkedWaiters(new CredentialSwitchSignal());
  }

  /** Reject every parked gate/answer/follow-up waiter with `err`. */
  private rejectParkedWaiters(err: Error): void {
    if (this.gateWaiter) {
      const w = this.gateWaiter;
      this.gateWaiter = undefined;
      w.reject(err);
    }
    if (this.answerWaiter) {
      const w = this.answerWaiter;
      this.answerWaiter = undefined;
      w.reject(err);
    }
    if (this.followUpWaiter) {
      const w = this.followUpWaiter;
      this.followUpWaiter = undefined;
      w.reject(err);
    }
    if (this.deliveryWaiter) {
      const w = this.deliveryWaiter;
      this.deliveryWaiter = undefined;
      w.reject(err);
    }
  }

  /** Route one input. `receipted` is false for an older api pod's consume-on-read reply, whose
   *  rows are already applied server-side: no plan-gate receipt is tracked for them. */
  private route(
    kind: string,
    body: string | null | undefined,
    id: number,
    receipted: boolean,
    createdAt: string | undefined,
    binding: GateBinding = LEGACY_BINDING,
  ): void {
    // Issue #1604: every receipted revise_plan by kind, whatever becomes of it (see reviseIds).
    if (receipted && kind === "revise_plan") this.reviseIds.add(id);
    // Issue #1604: a gate verdict written against an earlier plan than the resumed claim's, or any
    // verdict after the gate closed, is disposed of on arrival and never acts. PRD #1795: so is a
    // malformed binding and an unbound approve on a human-gated claim.
    if (
      (kind === "approve_plan" || kind === "reject_plan" || (kind === "revise_plan" && !!body?.trim())) &&
      this.disposedOnArrival(kind, id, receipted, createdAt, binding)
    )
      return;
    switch (kind) {
      case "approve_plan":
        // The body carries the JSON-encoded agent selection (PRD #37). Parse it
        // here; the executor resolves it against the detected roster. A malformed
        // body parses to `invalid`, which the executor sends to `own`, never repo.
        // Issue #1604: it awaits a gate (state i) and is applied only if a gate takes it.
        this.supersedeBuffered();
        this.bufferedVerdict = {
          verdict: { kind: "approve", selection: parseAgentSelection(body) },
          epoch: this.gateEpoch,
          binding,
          ...(receipted ? { id } : {}),
        };
        if (receipted) this.awaitingGateIds.add(id);
        break;
      case "reject_plan":
        // Issue #1604: an actionable reject awaits its result (the plan_rejected `failed`
        // transition, which settles it server-side); it is never applied with its batch.
        this.supersedeBuffered();
        this.bufferedVerdict = {
          verdict: { kind: "reject", reason: body?.trim() || "plan rejected" },
          epoch: this.gateEpoch,
          binding,
          ...(receipted ? { id } : {}),
        };
        if (receipted) this.awaitingGateIds.add(id);
        break;
      case "revise_plan":
        // PRD #41: enqueue the feedback for a revision round. Empty feedback is ignored
        // (like follow_up). The gate is serviced once per poll batch (pollLoop), AFTER all
        // inputs route, so precedence (a current-epoch revise beats a buffered approve) is
        // applied across the WHOLE batch — a [approve, revise] batch yields the revision
        // round, not a silent drop of the trailing revise.
        // Issue #1604: a queued revise awaits its result (its revised plan persisted) and is
        // never applied with its batch; an empty one is final at once and applied on its own.
        if (body && body.trim()) {
          this.reviseQueue.push({
            feedback: body.trim(),
            epoch: this.gateEpoch,
            binding,
            ...(receipted ? { id } : {}),
          });
          if (receipted) this.awaitingGateIds.add(id);
        } else {
          this.log.warn("steering: ignoring an empty revise_plan", { run_id: this.runId });
          if (receipted) this.markReady([id]);
        }
        break;
      case "cancel":
        this.commitCancel();
        break;
      case "stop":
        // PRD #517 M4: a graceful wind-down of an interactive task. Sticky, like cancel, but
        // it does NOT abort ctx.signal — the current turn finishes and the park resolves
        // { kind:"ended", reason:"stopped" }, which sdk-executor finalizes normally (push +
        // MR iff open_mr → completed). serviceFollowUp/awaitFollowUp check this AHEAD of the
        // follow-up drain so an explicit stop beats a queued follow-up (Decision 5).
        this.stopRequested = true;
        break;
      case "pause": {
        // PRD #1190 M2: an owner-requested pause. The body is the mode; default to "milestone"
        // for an absent/garbage body (the safe, non-destructive mode). Set the sticky flag, and
        // for "now" ALSO drop the in-flight turn — the server decides the milestone boundary
        // (the running-report ACK) but cannot drop a turn, so only the worker can. Two mechanisms,
        // both invoked for "now" (PRD #1190 rework N2):
        //  - the shared cancel controller, aborted with a PauseNowSignal reason (DISTINCT from
        //    cancel, which uses the default AbortError) so the executor's cancel listener trips the
        //    turn as a pause, not a cancel. Guarded on !aborted so a `now` after a `cancel` does
        //    not double-abort (cancel already won, and it is terminal). This is the pre-registration
        //    safety net for the very FIRST `now` (before the executor registers the interrupt).
        //  - the re-armable pauseNowInterrupt, invoked on EVERY `now`. The shared controller fires
        //    'abort' exactly once, so a SECOND `now` after a declined park (which already aborted
        //    it) cannot re-fire it; the interrupt trips the executor's current turn each time, so
        //    the second `now` still drops the (restarted) turn instead of degrading to a
        //    milestone-boundary park. Before the rework a second `now` silently degraded.
        //
        // PRD #1497 M2: `wall` (the sweep's system-authored wall-clock park) is treated EXACTLY
        // like `now` for the turn-drop mechanism — it must abort the in-flight turn so the run parks
        // in seconds rather than at the next milestone (D3). The mode recorded is `wall`, which the
        // executor reads (getPauseMode) to route the abort to the capture-first wall park seam
        // instead of handlePausePark. Any non-"now"/"wall" body is the safe "milestone" default.
        const trimmed = body?.trim();
        const mode = trimmed === "now" ? "now" : trimmed === "wall" ? "wall" : "milestone";
        // PRD #1809 D4: a worker-local disk stop already dropping this flight's turn keeps its
        // route to the disk park; the owner's pause stays pending server-side for the resume.
        if (this.pauseMode === "disk") break;
        // Retained re-claim recovery window (deferOwnerPauseNow): an owner `now` is only RECORDED
        // so recovery is not torn down; the runner settles it through the ordinary pause park once
        // recovery has returned. `wall` is system-authored and keeps its immediate drop, and a
        // pending `wall` is never overwritten by a deferred `now`.
        if (mode === "now" && this.ownerPauseDeferrals > 0 && this.pauseMode !== "wall") {
          this.pauseMode = mode;
          this.deferredPauseNow = true;
          break;
        }
        this.pauseMode = mode;
        if (mode === "now" || mode === "wall") {
          const signal = new PauseNowSignal();
          this.abortCancel(signal);
          this.abortLifecycle(signal, false);
          this.pauseNowInterrupt?.();
        }
        break;
      }
      case "pause_cancel":
        // PRD #1190 M2: withdraw a pending pause. Clears the sticky flag; the server clears its
        // own columns via CancelPauseInput. Does NOT un-abort a turn already dropped by a prior
        // `now` (an AbortController cannot be reset) — a pause_cancel after a `now` is a rare
        // race the server's boundary ACK settles.
        //
        // PRD #1497 M2: an owner `pause_cancel` CANNOT clear a `wall` park — the server's
        // involuntary wall park is not an owner request the owner may withdraw (the M1 server-side
        // CancelPauseInput has the matching `pause_mode IS DISTINCT FROM 'wall'` guard, so the
        // columns stay set too). Only clearWallMode (a refused wall_park) or the park landing clears
        // it. A `wall` mode therefore SURVIVES a pause_cancel here.
        // PRD #1809 D4: nor can it clear a worker-local `disk` stop, which is not an owner pause.
        if (this.pauseMode !== "wall" && this.pauseMode !== "disk") {
          this.pauseMode = null;
          this.deferredPauseNow = false;
        }
        break;
      case "follow_up":
        // issue #559 M2: carry the input id alongside the body so a delivery (takeFollowUp)
        // can advance the wake-guard watermark. The other kinds ignore the id.
        if (body && body.trim()) {
          // An ACK retry may replay this row; queue it once.
          if (!this.leadQueuedIds.has(id)) {
            this.leadQueuedIds.add(id);
            this.followUps.push({ id, body: body.trim() });
          }
          if (!this.seededFollowUpIds.has(id) && !this.receivedFollowUps.some((f) => f.id === id))
            this.receivedFollowUps.push({ id, body: body.trim() });
        }
        break;
      case "answer": {
        // PRD #88. Reaching the default arm instead would DESTROY the answer: /inputs
        // is receipt based, so this row is ACKed before routing. There would be no error, no retry, and no
        // symptom other than a run that appears to have been ignored by its user.
        //
        // The body is the JSON the API validated and re-encoded (it never stores the
        // client's raw text), so a parse failure here means a wire-shape mismatch
        // rather than user input — log it and drop, the same way a malformed
        // approve_plan selection degrades rather than throwing inside the poll loop.
        const parsed = parseAnswerBody(body);
        if (!parsed) {
          this.log.warn("steering: ignoring malformed answer body", {
            run_id: this.runId,
          });
          break;
        }
        this.answerBuffer = parsed;
        break;
      }
      default:
        this.log.warn("steering: ignoring unknown input kind", { kind });
    }
  }

  /** Issue #1673: one receipt step for the held batch. ACK first; route an active ACK's rows
   *  once, in id order; the applied receipt goes out on a later tick, after the waiters were
   *  serviced. A failed request keeps the batch and retries the same ids. */
  private async advanceHeld(): Promise<void> {
    const held = this.held!;
    if (held.phase === "applied") {
      this.requestStage = "applied";
      const receipt = await this.client.applyInputs(this.runId, held.ids, this.claimGeneration);
      if (this.fence !== undefined || (this.terminalLifecycle.signal.aborted && !this.cancelled)) return;
      if (!validReceipt(receipt, held.ids)) throw new InvalidInputResponse("invalid input applied response");
      // Settled either way: active, or already applied before the claim was fenced, in which
      // case a released or superseded claim still ends this flight.
      if (!receipt.active && endsFlight(receipt.reason)) return this.endFencedFlight(receipt.reason!);
      this.releaseHeld();
      return;
    }
    if (held.phase !== "ack") return;
    this.requestStage = "ack";
    const receipt = await this.client.ackInputs(this.runId, held.ids, this.claimGeneration);
    if (this.fence !== undefined || (this.terminalLifecycle.signal.aborted && !this.cancelled)) return;
    if (!validReceipt(receipt, held.ids)) throw new InvalidInputResponse("invalid input ACK response");
    if (!receipt.active) {
      // Route nothing; the rows belong to the next claim. A released or superseded claim ends
      // this flight. A pending credential switch keeps polling, so its signal still trips (a
      // local cancel would report the run cancelled mid-switch) and a failed switch resumes.
      if (endsFlight(receipt.reason ?? "stale")) return this.endFencedFlight(receipt.reason ?? "stale");
      this.log.warn("steering: input receipt claim has a switch pending; leaving the batch to the next claim", {
        run_id: this.runId,
        count: held.ids.length,
      });
      this.releaseHeld();
      return;
    }
    for (const input of [...receipt.inputs].sort((a, b) => a.id - b.id)) {
      if (this.routedIds.has(input.id)) continue;
      this.routedIds.add(input.id);
      this.route(input.kind, input.body ?? undefined, input.id, true, input.created_at, parseGateBinding(input));
    }
    held.phase = "routed";
    held.routedAt = this.now();
  }

  private async pollLoop(): Promise<void> {
    while (!this.stopped || this.held) {
      // Issue #5068: the park point of quiesce(), between ticks and with no batch held.
      // Not awaited unless a park was asked for, so an ordinary tick keeps its synchronous start.
      if (this.quiesceRequested && !this.held && !this.stopped) { await this.parkIfQuiesced(); continue; }
      if (this.stopped && this.held) {
        // Stopping: an unrouted batch is simply left for the next claim; a routed one gets a
        // bounded number of applied attempts, never an unbounded wait on a failing API.
        if (this.held.phase === "ack" || this.stopApplyAttempts >= STOP_APPLY_ATTEMPTS) {
          if (this.held.phase !== "ack")
            this.log.warn("steering: giving up the applied receipt at stop; the next claim replays it", {
              run_id: this.runId,
            });
          this.releaseHeld();
          break;
        }
        if (this.held.phase === "routed") {
          // Issue #1604: never the plan-gate inputs tracked on their own.
          this.enterApplied();
          if (!this.held) break;
        }
        this.held.phase = "applied";
        this.stopApplyAttempts++;
      }
      try {
        if (!this.held && !this.stopped) {
          // Shutdown must not restart observation when an already-running sleep ends.
          // Leave pending receipt settlement on its existing path above.
          if (this.shutdownCheckpoint) break;
          this.requestStage = "get";
          const { inputs: read, staleObservation, terminalCancelled, terminalOutcome, credentialSwitch, receipts, nowSummary } = await this.client.getInputs(this.runId, this.claimGeneration);
          if (this.fence !== undefined || this.terminalLifecycle.signal.aborted) break;
          if (staleObservation) { await this.sleepFn(this.pollMs); continue; }
          if (terminalCancelled?.run_id === this.runId && Number.isSafeInteger(this.claimGeneration) && this.claimGeneration > 0 &&
            terminalCancelled.generation === this.claimGeneration) {
            this.endFencedFlight("terminal_cancelled", terminalOutcome === "plan_expiry");
            break;
          }
          if (!validBatch(read)) throw new InvalidInputResponse("invalid input GET response");
          // PRD #2603: the newest poll's Now-summary setting; absent ⇒ off.
          this.nowSummary = nowSummary === true;
          if (receipts) this.receiptsSeen = true;
          // Issue #1604: a plan-gate input awaiting its result stays unapplied, so every GET
          // returns it again; it is neither re-ACKed nor re-routed.
          const inputs = receipts ? read.filter((input) => !this.isGateReceiptId(input.id)) : read;
          // Issue #1604: rows this claim has not routed yet. A read with none drains the backlog.
          const fresh = inputs.filter((input) => !this.routedIds.has(input.id)).length;
          if (!receipts) {
            this.legacyInputsSeen = true;
            // Issue #1673: no receipt marker, so an older api pod consumed these on read; nothing
            // replays them. Route them now, in the server's FIFO order, with no ACK or APPLIED.
            for (const input of inputs) {
              if (this.routedIds.has(input.id)) continue;
              this.routedIds.add(input.id);
              this.route(input.kind, input.body ?? undefined, input.id, false, input.created_at, parseGateBinding(input));
            }
          } else if (inputs.length) {
            const batch = inputs.slice(0, MAX_INPUT_BATCH);
            this.held = {
              ids: batch.map((input) => input.id),
              phase: "ack",
              hasFollowUp: batch.some((input) => input.kind === "follow_up" && !!input.body?.trim()),
              heldAt: this.now(),
            };
          }
          // PRD #1247 M5b: the credential-switch signal rides EVERY inputs response (incl. an
          // empty one). It is not an input row — it is the server's "a switch is pending for the
          // current claim" fact — and acting on it releases the claim.
          if (credentialSwitch) this.maybeTripCredentialSwitch(credentialSwitch.generation, credentialSwitch.op_id, credentialSwitch.target_secret_id);
          else this.inPlaceSettledGeneration = undefined; // no stamp is pending any more: a refusal cannot be a stale one
          // Issue #3974: a withheld switch hides every input row, cancel included; one probe per poll.
          if (credentialSwitch && this.withheldSwitchCancelEligible(credentialSwitch.generation)) {
            await this.probeWithheldSwitchCancel(credentialSwitch.generation);
          }
          // Issue #1604: a short read (under the server's cap) that returns nothing this claim has
          // not already routed completes initial delivery: the replayed backlog is drained. A full
          // page may hide rows behind it, even when every row on it is one this claim tracks, so
          // it never does (see noteDeliveryStall). Not under a switch pending for THIS claim, whose
          // fenced GET drains nothing: those rows belong to the next claim. A signal for another
          // generation (a superseded claim) fences nothing here.
          const pageFull = read.length >= this.replayPageLimit;
          if (fresh === 0 && credentialSwitch?.generation !== this.claimGeneration) {
            if (!pageFull) this.markDelivered();
            else this.noteDeliveryStall(read.length);
          } else {
            this.deliveryStalls = 0;
            this.deliveryFirstStallAt = undefined;
          }
        }
        if (this.held) await this.advanceHeld();
      } catch (err) {
        if (this.fence !== undefined) break;
        // Issue #1673: a fenced claim ends the flight; any other 4xx is definitive for these ids
        // (drop the batch, the server replays whatever is unapplied); a failing applied receipt
        // on the active claim is bounded.
        this.onDeliveryFailure(err);
        this.onReceiptFailure(err);
        // The loop continues on a failure (HTTP >=400 / timeout) — but only the request is
        // skipped, not the service step below. PRD #517 M5: serviceFollowUp()
        // evaluates the interactive park's idle clock and is called ONLY from this loop, so
        // if the service step lived inside this try a PERSISTENT run-scoped getInputs outage
        // (a 500 on ConsumeInputs, a not-owned 404 flip) concurrent with a healthy worker
        // heartbeat would starve the idle finalize forever — pinning the park at
        // awaiting_followup as a permanent zombie the heartbeat-keyed stale-worker requeue
        // never sees. Log and fall through; the service step runs regardless.
        this.log.warn("steering: input poll failed", {
          run_id: this.runId,
          error: errMessage(err),
        });
      }
      if (this.fence !== undefined) break;
      // PRD #2603: tell the Now-summary controller a poll flipped its setting, only after this
      // tick's routing, and never as an input-poll failure.
      if (this.nowSummary !== this.notifiedNowSummary) {
        this.notifiedNowSummary = this.nowSummary;
        try {
          this.nowSummaryChangeCb?.();
        } catch (e) {
          this.log.warn("steering: now summary change callback failed", { run_id: this.runId, error: errMessage(e) });
        }
      }
      // Service the parked waiters on EVERY tick, OUTSIDE the try above, so a getInputs
      // failure cannot starve them (PRD #517 M5). serviceGate/serviceAnswer/serviceFollowUp
      // operate PURELY on in-memory state — the buffered verdict/answer/follow-up, the
      // sticky cancel/stop flags, and the channel-owned idle clock — never on the getInputs
      // result, so running them on a failed tick is safe and delivers nothing NEW: a
      // follow-up (and a verdict/answer/cancel/stop) still only ENTERS via route() from a
      // SUCCESSFUL batch, so follow-up/stop/cancel delivery semantics are unchanged. What a
      // failed tick still evaluates is the idle bound (serviceFollowUp) and any event
      // already buffered by a prior successful batch. (This mirrors ChatSteering.pollLoop,
      // which likewise services its waiter after the catch.)
      //
      // Route the WHOLE batch, THEN service once: whatever landed may now satisfy a parked
      // gate. Servicing per-input would let an approve at the head of a [approve, revise]
      // batch resolve the gate before the revise routes — the revise would then sit
      // un-consumed (a silent drop that still burned a server cap slot). One service call
      // per batch evaluates full precedence (revise beats approve) once.
      for (const check of this.revisionDispatchObservers) check();
      this.serviceGate();
      // Same batch-then-service-once position, for the same reason (PRD #88): an
      // answer that lands in this batch may satisfy a parked question.
      this.serviceAnswer();
      // PRD #517 M3: same position, same reason — a follow-up that lands in this batch may
      // satisfy a parked interactive-task waiter. The wake guard needs it APPLIED before the
      // resulting `running` report, which the runner holds behind awaitReceiptSettlement. Also
      // re-evaluated every idle tick so a park with no follow-up ends on its idle bound —
      // including on a tick where getInputs threw (PRD #517 M5).
      this.serviceFollowUp();
      // Issue #1800: report follow-ups an executor has put into a prompt. Its own request, never
      // thrown: a failing api cannot disturb the input poll.
      await this.inclusions.flush();
      if (this.fence !== undefined) break;
      // Issue #1673: the applied receipt starts on the next tick with these same ids, after
      // every waiter has seen the routed batch. A failed reply retries without GET or route.
      // Issue #1604: without the plan-gate inputs tracked on their own (a batch with nothing else
      // is released with no request).
      if (this.held?.phase === "routed") this.enterApplied();
      if (this.stopped && !this.held) break;
      await this.sleepFn(this.pollMs);
    }
  }
}

/** What the chat park loop should do next: answer a message, idle-complete, or end
 *  (an explicit End chat, or worker shutdown). */
export type ChatInput =
  { kind: "message"; text: string; id: number } | { kind: "idle" } | { kind: "ended" };

/** The input source a ChatRunner parks on between turns (PRD #39 Decision 2). The
 *  real one is ChatSteering; tests inject a fake that yields scripted ChatInputs. */
export interface ChatInputSource {
  start(): void;
  stop(): Promise<void>;
  awaitFollowUp(idleMs: number): Promise<ChatInput>;
  /** Issue #1800: the message carrying input `id` reached a model turn; report it included. */
  markFollowUpIncluded?(id: number): void;
  /** True when a receipt definitively fences this claim's old worker. */
  claimLost?(): boolean;
  /** Issue #1673: set when a routed message's applied receipt was given up; the chat must end
   *  failed with this reason, since nothing requeues a chat and completing would drop it. */
  unconfirmedInput?(): string | undefined;
}

export interface ChatSteeringOptions {
  /** Injectable sleep so tests drive the poll loop deterministically. */
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  /** Injectable clock so the idle window is provable without real time. */
  now?: () => number;
  /** PRD #1906 M4: a lane with no conversation (the isolated research run) takes no
   *  follow_up. When set, each routed follow_up body is handed here INSTEAD of being
   *  buffered for awaitFollowUp, so the lane can say visibly that it was not applied.
   *  Unset (every chat), follow_ups are buffered exactly as before. */
  onFollowUp?: (text: string) => void;
}

/**
 * The chat steering channel (PRD #39 Decision 2). Like SteeringChannel it is the
 * SOLE poller of the read-only `GET /inputs`, but a chat only ever sees two
 * input kinds: `follow_up` (a user turn — including the seeded first message) and
 * `cancel` (End chat). It also OWNS the idle clock, and that ownership is the
 * load-bearing fix for the drop-on-idle race (team task #8):
 *
 *   The poll loop consumes inputs, buffers any follow_up, and THEN — in the SAME
 *   iteration, after routing — services the parked waiter, delivering a buffered
 *   message before it ever tests idle. There is no separate idle timer that could
 *   fire in the window between an ACK and the worker buffering a follow_up. A message that races the
 *   idle tick is delivered before the applied request starts.
 *
 * A `cancel` aborts the shared controller (which is the executor's ctx.signal), so
 * End chat also aborts a turn in flight, not just a parked wait.
 */
/** The server has fenced this chat claim; its old worker must not report a terminal state. */
/** Issue #1673: why a chat ends failed when its message's applied receipt cannot be confirmed. */
const UNCONFIRMED_CHAT_REASON = "could not confirm your message was applied; please resend it";

class ChatClaimLostError extends Error {
  constructor() {
    super("chat claim is no longer active");
    this.name = "ChatClaimLostError";
  }
}

export class ChatSteering implements ChatInputSource {
  private stopped = false;
  private lost = false;
  private loop: Promise<void> | undefined;
  private readonly followUps: { id: number; text: string }[] = [];
  /** Issue #1800: receipts for messages whose turn reached the model (a seeded first message included). */
  private readonly inclusions: InclusionReporter;
  /** Issue #1673: the one input batch in flight, as in SteeringChannel ("ack" retries the ACK,
   *  "applied" retries the applied receipt without rerouting). */
  private held: { ids: number[]; phase: "ack" | "applied" } | undefined;
  /** Every input id routed on this claim, so a replayed batch never routes twice. */
  private readonly routedIds = new Set<number>();
  private stopApplyAttempts = 0;
  private applyFailures = 0;
  private unconfirmed: string | undefined;
  private waiter:
    | { resolve: (i: ChatInput) => void; idleMs: number; parkedAt: number }
    | undefined;
  private readonly sleepFn: (ms: number, signal?: AbortSignal) => Promise<void>;
  private readonly now: () => number;
  private readonly onFollowUp: ((text: string) => void) | undefined;

  constructor(
    private readonly client: WorkerClient,
    private readonly runId: string,
    private readonly pollMs: number,
    private readonly log: Logger,
    /** Aborted when a `cancel` (End chat) input arrives; this IS the executor's
     *  ctx.signal, so a cancel also aborts a turn in flight. */
    private readonly cancel: AbortController,
    opts: ChatSteeringOptions = {},
    private readonly claimGeneration = 0,
  ) {
    this.sleepFn = opts.sleep ?? sleep;
    this.now = opts.now ?? Date.now;
    this.onFollowUp = opts.onFollowUp;
    this.inclusions = new InclusionReporter(client, runId, claimGeneration, log);
  }

  claimLost(): boolean {
    return this.lost;
  }

  start(): void {
    if (this.loop) return;
    this.loop = this.pollLoop();
  }

  async stop(): Promise<void> {
    this.stopped = true;
    this.settle({ kind: "ended" });
    if (this.loop) await this.loop;
    // Issue #1800: the last turn's receipt is marked after the poll loop may have exited.
    await this.inclusions.drain();
  }

  /** Issue #1800: the message carrying input `id` reached a model turn. Queues an inclusion
   *  receipt, sent on the next poll tick and drained at stop; idempotent per id. */
  markFollowUpIncluded(id: number): void {
    this.inclusions.mark(id);
  }

  /**
   * Park until the next user message, or idle after `idleMs` with no message, or end
   * (cancel/stop). A follow_up already buffered (consumed during the previous turn)
   * is returned immediately. Only one park is outstanding at a time — the executor
   * parks exactly once per turn.
   */
  awaitFollowUp(idleMs: number): Promise<ChatInput> {
    if (this.cancel.signal.aborted || this.stopped)
      return Promise.resolve<ChatInput>({ kind: "ended" });
    if (this.followUps.length) {
      const f = this.followUps.shift()!;
      return Promise.resolve<ChatInput>({ kind: "message", text: f.text, id: f.id });
    }
    return new Promise<ChatInput>((resolve) => {
      this.waiter = { resolve, idleMs, parkedAt: this.now() };
    });
  }

  private settle(i: ChatInput): void {
    const w = this.waiter;
    if (!w) return;
    this.waiter = undefined;
    w.resolve(i);
  }

  private route(kind: string, body: string | null | undefined, id: number): void {
    switch (kind) {
      case "follow_up":
        if (!body || !body.trim()) break;
        if (this.onFollowUp) this.onFollowUp(body.trim());
        else this.followUps.push({ id, text: body.trim() });
        break;
      case "cancel":
        if (!this.cancel.signal.aborted) this.cancel.abort();
        break;
      default:
        // approve_plan / reject_plan never occur for a chat (no plan gate).
        this.log.warn("chat steering: ignoring unexpected input kind", {
          kind,
        });
    }
  }

  /** After each poll+route, decide what a parked waiter gets: cancel/stop wins, then
   *  a buffered message, then idle — so a just-consumed follow_up is always delivered
   *  before idle can complete the chat. */
  private serviceWaiter(): void {
    if (!this.waiter) return;
    if (this.cancel.signal.aborted || this.stopped)
      return this.settle({ kind: "ended" });
    if (this.followUps.length) {
      const f = this.followUps.shift()!;
      return this.settle({ kind: "message", text: f.text, id: f.id });
    }
    if (!this.held && this.now() - this.waiter.parkedAt >= this.waiter.idleMs)
      this.settle({ kind: "idle" });
  }

  /** The server fenced this chat claim (inactive receipt, or a 404/409): route nothing more,
   *  end the chat, and let ChatRunner skip its terminal report. */
  /** A routed message's applied receipt was given up. No worker path requeues a chat (the chat
   *  claim takes only queued runs, and the missing-snapshot requeue skips chat), so a silent stop
   *  would leave the run `running` until the idle sweep completes it with the message lost. End the
   *  chat VISIBLY instead: ChatRunner reports it failed with this reason. */
  private giveUpUnconfirmed(): void {
    this.log.error("chat steering: giving up a routed message's applied receipt; failing the chat", { run_id: this.runId });
    this.unconfirmed = UNCONFIRMED_CHAT_REASON;
    this.held = undefined;
    this.applyFailures = 0;
    this.stopped = true;
    if (!this.cancel.signal.aborted) this.cancel.abort(new Error(UNCONFIRMED_CHAT_REASON));
  }

  unconfirmedInput(): string | undefined {
    return this.unconfirmed;
  }

  private loseClaim(): void {
    this.held = undefined;
    this.lost = true;
    this.stopped = true;
    if (!this.cancel.signal.aborted) this.cancel.abort(new ChatClaimLostError());
  }

  private async pollLoop(): Promise<void> {
    while (!this.stopped || this.held) {
      if ((this.stopped || this.cancel.signal.aborted) && this.held) {
        // Same bounded drain as SteeringChannel: an unrouted batch is left for the next claim.
        if (this.held.phase === "ack") {
          this.held = undefined;
          break;
        }
        if (this.stopApplyAttempts >= STOP_APPLY_ATTEMPTS) {
          this.giveUpUnconfirmed();
          break;
        }
        this.stopApplyAttempts++;
      }
      try {
        if (!this.held && !this.stopped && !this.cancel.signal.aborted) {
          // Chat does not consume the non-chat terminalCancelled control.
          const { inputs, receipts, staleObservation } = await this.client.getInputs(this.runId, this.claimGeneration);
          if (staleObservation) { await this.sleepFn(this.pollMs); continue; }
          if (!validBatch(inputs)) throw new Error("invalid input GET response");
          if (!receipts) {
            // Issue #1673: a consume-on-read reply (an older api pod): route now, no receipts.
            for (const input of inputs) {
              if (this.routedIds.has(input.id)) continue;
              this.routedIds.add(input.id);
              this.route(input.kind, input.body ?? undefined, input.id);
            }
          } else if (inputs.length) this.held = { ids: inputs.slice(0, MAX_INPUT_BATCH).map((input) => input.id), phase: "ack" };
        }
        if (this.held?.phase === "ack") {
          const receipt = await this.client.ackInputs(this.runId, this.held.ids, this.claimGeneration);
          if (!validReceipt(receipt, this.held.ids)) throw new Error("invalid input ACK response");
          if (!receipt.active) {
            // A chat has no credential switch; any inactive claim is another worker's.
            this.loseClaim();
          } else {
            for (const input of [...receipt.inputs].sort((a, b) => a.id - b.id)) {
              if (this.routedIds.has(input.id)) continue;
              this.routedIds.add(input.id);
              this.route(input.kind, input.body ?? undefined, input.id);
            }
            // The waiter is serviced below; the applied receipt goes out on the next tick.
            this.held.phase = "applied";
            this.applyFailures = 0;
          }
        } else if (this.held?.phase === "applied") {
          const receipt = await this.client.applyInputs(this.runId, this.held.ids, this.claimGeneration);
          if (!validReceipt(receipt, this.held.ids)) throw new Error("invalid input applied response");
          // Settled. An inactive claim (already applied, then released) is another worker's now:
          // this chat flight must not report completion.
          if (!receipt.active) this.loseClaim();
          this.held = undefined;
          this.applyFailures = 0;
        }
      } catch (err) {
        const reason = receiptFenceReason(err);
        if (this.held && (endsFlight(reason) || reason === "switch_pending")) this.loseClaim();
        else if (this.held && (reason !== undefined || definitiveReceiptError(err)))
          this.held = undefined;
        else if (this.held?.phase === "ack" && ++this.applyFailures >= ACTIVE_APPLY_ATTEMPTS) {
          // Nothing routed yet: drop the batch so newer GETs flow; the next GET reads it again.
          this.held = undefined;
          this.applyFailures = 0;
        } else if (this.held?.phase === "applied" && ++this.applyFailures >= ACTIVE_APPLY_ATTEMPTS) {
          this.giveUpUnconfirmed();
        }
        this.log.warn("chat steering: input poll failed", {
          run_id: this.runId,
          error: errMessage(err),
        });
      }
      // Route THEN service: a follow_up in the ACK is available before applied
      // starts on the next tick. Held IDs prevent another GET while it is uncertain.
      this.serviceWaiter();
      // Issue #1800: report messages a turn has started on; its own request, never thrown.
      await this.inclusions.flush();
      // Cancellation stops fresh GETs but cannot abandon a held receipt.
      if ((this.stopped || this.cancel.signal.aborted) && !this.held) break;
      // Wake early on a cancel only when nothing is held; a held receipt keeps its poll pace.
      await this.sleepFn(this.pollMs, this.held ? undefined : this.cancel.signal);
    }
    this.settle({ kind: "ended" });
  }
}
