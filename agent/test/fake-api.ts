import http from "node:http";
import { createHash, randomUUID } from "node:crypto";
import type { AddressInfo } from "node:net";
import { decodeCrossCheckClaim } from "../src/code-cross-check-contract.js";
import { selectCodexExecutionAuthority } from "../src/codex/select.js";
import type { FakePrDescApi, PrDescOp } from "./fake-pr-desc-api.js";
import type {
  ClaimResponse,
  CompletionPermitResponse,
  IterationParkRefusalReason,
  OutgoingMessage,
  RunOrphanClassificationResponse,
  StateRequest,
  UserInput,
  WorkerRunDetail,
  WorkerRunListItem,
  WorkerRunMessage,
} from "../src/protocol.js";
import { RunRunner } from "../src/runner.js";

/** Issue #4158: every listening fake learns each claim a RunRunner executes, so the api's
 *  cross-check running rule (opt-in, FakeApi.modelCrossCheckRunningRule) also applies to a claim a
 *  test hands straight to RunRunner.execute without going through the claim route or enqueueClaim. */
const liveFakeApis = new Set<FakeApi>();
const originalExecute = RunRunner.prototype.execute;
RunRunner.prototype.execute = function (this: RunRunner, claim: ClaimResponse): Promise<void> {
  for (const fake of liveFakeApis) fake.registerClaim(claim);
  return originalExecute.call(this, claim);
};

/** Issue #1673/#1604: the input receipt routes (POST /inputs/{ack,applied,discarded}). */
type ReceiptKind = "ack" | "applied" | "discarded";

interface RecordedRegister {
  name: string;
  version: string;
  /** The self-reported worker template (PRD #18), or undefined when the worker
   *  sends no `template` field (older image). */
  template?: string;
  /** The self-reported capability set (PRD #83 Q1), or undefined when the worker
   *  sends no `capabilities` field (no daemon wired / older image). */
  capabilities?: string[];
  /** The self-reported PROTOCOL capability set (PRD #1226 M1, D2), or undefined when
   *  the worker sends no `protocol_capabilities` field (an older image). */
  protocol_capabilities?: string[];
  authorized: boolean;
}

/** Issue #5162: how a held /state answer ends: "continue" falls through to the fake's normal handling (an applied
 *  answer unless another injection matches), "drop" destroys the connection, a raw answer is sent verbatim. */
type HeldStateAnswer = "continue" | "drop" | { status: number; body: string };

/**
 * In-process HTTP server that speaks the worker protocol (PRD §Worker
 * protocol). Records every request for assertions and supports failure
 * injection for the backoff / terminal-idempotency paths. Not a fake of the
 * real server's behavior beyond the wire contract the worker depends on.
 */
export class FakeApi {
  private readonly server: http.Server;
  /** Issue #2230: retain handler exceptions behind HTTP 500 for failure-only diagnostics. */
  readonly handlerExceptions: Array<{ method: string; path: string; error: string }> = [];

  /** Opt-in raw HTTP reply; callbacks can sequence replies using recorded requests. */
  publicationContextWire: ((request: { runId: string; body: Record<string, unknown> }) =>
    { status: number; body?: unknown; rawBody?: string } |
    Promise<{ status: number; body?: unknown; rawBody?: string }>) | undefined;
  readonly publicationContextRequests: Array<{ runId: string; body: Record<string, unknown> }> = [];
  /** Issue #1324: scripted reply for POST /publication-intent; unset answers 404, like an api that predates it.
   *  Return `"drop"` to destroy the connection AFTER the request was recorded (a lost ACK). */
  publicationIntentWire: ((request: { runId: string; body: Record<string, unknown> }) =>
    { status: number; body?: unknown } | "drop" | Promise<{ status: number; body?: unknown } | "drop">) | undefined;
  readonly publicationIntentRequests: Array<{ runId: string; body: Record<string, unknown> }> = [];

  // --- control -------------------------------------------------------------
  private readonly claimQueue: ClaimResponse[] = [];
  private readonly inputsByRun = new Map<string, UserInput[]>();
  private readonly ackedByRun = new Map<string, Set<number>>();
  private readonly appliedByRun = new Map<string, Set<number>>();
  private readonly receiptGeneration = new Map<string, number>();
  private readonly lostReceiptReplies = new Map<string, number>();
  private readonly seenInputIds = new Map<string, Set<number>>();
  private readonly receiptFenceReason = new Map<string, string>();
  private readonly failingReceipts = new Map<ReceiptKind, number>();
  private readonly failingReceiptReasons = new Map<ReceiptKind, string>();
  /** Runs whose credential switch becomes pending right after the next successful ACK. */
  private readonly switchAfterAck = new Set<string>();
  /** Runs with a pending switch: GET drains nothing (the server fence) and APPLIED is refused. */
  private readonly switchPendingRuns = new Set<string>();
  /** Issue #4201: the in-place-negotiated server DRAINS inputs (with receipts and the switch signal) while a switch
   *  is pending, and its ACK is accepted; APPLIED for non-revise rows is
   *  still refused 409 switch_pending until the stamp clears. Off: the v1 contract (GET drains nothing). */
  inPlaceInputDrain = false;
  private readonly delayedReceipts = new Map<ReceiptKind, number>();
  /** Issue #1604: a pending switch whose `credential_switch {generation}` signal rides every GET
   *  (the real server's transport). Absent keeps the #1673 shape: no signal on the GET. */
  private readonly switchSignalGeneration = new Map<string, number>();
  /** Issue #4201: the op id of a pending switch, riding the GET /inputs `credential_switch` signal. */
  private readonly switchOpIds = new Map<string, string>();
  /** Issue #4201: scripted outcomes of POST /runs/{id}/credential-switch/apply, consumed in order. */
  private readonly applyScripts = new Map<string, ApplyScript[]>();
  /** Issue #4201: ops the fake already applied (the real server is idempotent per op: a retry replays). */
  private readonly appliedOps = new Map<string, { token: string; ordinal: number; messageSeq: number }>();
  private readonly appliedOrdinal = new Map<string, number>();
  /** Issue #4201: every apply request, with the wire fields the server fences on. */
  readonly applyRequests: Array<{ runId: string; body: Record<string, unknown> }> = [];
  /** Issue #4201: every `credential_switch_uncertain` report. */
  readonly uncertainRequests: Array<{ runId: string; body: Record<string, unknown> }> = [];
  private readonly uncertainReplyDrops = new Map<string, number>();
  private readonly uncertainRefusals = new Set<string>();
  /** Issue #1604: the claim generation that ACKed each input id, per run, so the server's
   *  own-revise APPLIED exemption under switch_pending (D6) can be mirrored. */
  private readonly ackGenerationByRun = new Map<string, Map<number, number>>();
  /** Issue #1604: count-limited receipt failures (consumed before the persistent failInputReceipts). */
  private readonly failingReceiptsRemaining = new Map<ReceiptKind, { times: number; status: number }>();
  /** Issue #1604: receipts held BEFORE evaluation until the test releases them (a late receipt). */
  private readonly receiptHolds = new Map<ReceiptKind, Promise<void>[]>();
  /** Issue #1604: GET /inputs failure, delay and raw-body injection, per run. */
  private readonly inputGetFailures = new Map<string, { times: number; status: number }>();
  private readonly inputGetDelays = new Map<string, { times: number; ms: number; after: number }>();
  /** Test-only event barrier for one selected GET, after a requested read count. */
  private readonly inputGetHolds = new Map<string, { after: number; enter: () => void; released: Promise<void> }>();
  private readonly inputGetRaw = new Map<string, { times: number; body: unknown }>();
  /** Issue #1604: GET /inputs reads per run (answered or not), so a test can prove polling continued. */
  readonly inputGets = new Map<string, number>();
  /** GET response send attempts; a held GET has one more entry than send attempt. */
  readonly inputGetSendAttempts = new Map<string, number>();
  /** Issue #1604: /state reports this run drops (connection destroyed, nothing recorded). */
  private readonly droppedStates = new Map<string, { matches: (body: StateRequest) => boolean; beforeDrop?: Promise<void> }>();
  /** Issue #1604: the created_at of each recorded `plan` run_message, with its plan_md, per run. */
  private readonly planFramesByRun = new Map<string, Array<{ at: string; plan_md: unknown }>>();
  /** Issue #1604: runs.stop_kind as CreateStopVerdictInput stamps it (last write wins): a
   *  reject_plan input stamps 'plan_rejected', a cancel 'cancelled'. */
  private readonly stopKindByRun = new Map<string, string>();
  /** Issue #1604: a credential_switch signal for another claim generation that rides every GET
   *  WITHOUT fencing it (the rows still drain): a superseded claim's switch. */
  private readonly foreignSwitchSignal = new Map<string, number>();
  /** PRD #2603: the per-run `now_summary` value GET /inputs carries. A run with no entry omits the
   *  field, which the worker reads as OFF (an older api, or an early-return reply). */
  readonly nowSummary = new Map<string, boolean>();
  /** Issue #1604: stamp created_at on input rows as the real server does. Off by default so the
   *  wire-shape tests that deep-compare rows keep their exact fixtures; the #1604 interruption
   *  suite turns it on (resume_plan_at is compared against it). */
  stampInputCreatedAt = false;
  /** Issue #1604: omit the claim's resume_plan_at, as the server does when it cannot name the
   *  persisted plan's frame (a query error, a frame tombstoned above the batcher cap, a redaction
   *  mismatch between the frame and plan_md). */
  omitResumePlanAt = false;
  /** Issue #1604: the last issued timestamp, in nanoseconds (always a whole microsecond); every
   *  stamp is strictly later. */
  private lastStampNs = 0n;
  /** Issue #1604: the last recorded /state status per run, the fake's view of the run row. */
  private readonly lastRecordedStatus = new Map<string, string>();
  /** Issue #1604: mirror SetRunRecoveryWait's guard: a recovery_wait report applies only while the
   *  run is `running`; otherwise it is refused 409 with the run's real status. Off by default. */
  recoveryWaitRequiresRunning = false;
  /** Issue #1604: one ordered log of state records and receipt calls/replies, per request, so a test
   *  can pin the order of an APPLIED against the report that made it due. */
  readonly timeline: Array<
    | { type: "state"; runId: string; status: string; plan_md?: string }
    | { type: "receipt_call"; runId: string; kind: ReceiptKind; ids: number[]; generation: number }
    | { type: "receipt_reply"; runId: string; kind: ReceiptKind; ids: number[]; httpStatus: number }
  > = [];
  /** Issue #1673: receipt tests set this so a receipt for a run with no explicit claim
   *  generation fails loudly instead of being accepted as the only claim. */
  strictReceiptGenerations = false;
  /** Issue #1673: answer GET /inputs like an older api pod: consume on read, no receipt marker. */
  legacyConsumeOnRead = false;
  /** Issue #1604: answer POST /inputs/discarded with an untyped 404, like an api that predates it. */
  discardRouteMissing = false;
  /** Issue #1800: answer POST /inputs/included with an untyped 404, like an api that predates it. */
  inclusionRouteMissing = false;
  /** Issue #1800: answer POST /inputs/included like an api that does not own the run: a TYPED 404
   *  ({"error":"run not found","reason":"stale"}), unlike the untyped one of a missing route. */
  inclusionNotOwned = false;
  /** Issue #1800: fail the next `times` POST /inputs/included with this HTTP status. */
  failingInclusions: { status: number; times: number } | undefined = undefined;
  /** Issue #1800: when set, GET /follow-ups rows carry `inclusion_reported: true` and, once a row is
   *  included, `included_at`, as an api that tracks inclusion does. Off, rows are served as before. */
  inclusionTracking = false;
  /** Issue #1800: every POST /inputs/included the api received, in arrival order. */
  readonly inclusionCalls: Array<{ runId: string; ids: number[]; generation: number }> = [];
  private readonly includedByRun = new Map<string, Set<number>>();
  /** Issue #1800: whether POST /inputs/included stamped input `id` of `runId`. */
  isInputIncluded(runId: string, id: number): boolean {
    return this.includedByRun.get(runId)?.has(id) ?? false;
  }
  /** Issue #1604: the approve_plan rows settled through /inputs/discarded, per run. */
  private readonly discardedByRun = new Map<string, Set<number>>();
  /** Issue #1604: the most rows one GET /inputs returns (the server's ListReplayRunInputs LIMIT);
   *  unset returns every pending row. */
  inputPageSize: number | undefined = undefined;
  private nextSyntheticInputId = 1_000_000;
  readonly inputReceiptCalls: Array<{ runId: string; kind: ReceiptKind; ids: number[]; generation: number }> = [];
  /** Receipts answered 200, in reply order (a delayed reply lands here only once it is sent). */
  readonly inputReceiptReplies: Array<{ runId: string; kind: ReceiptKind }> = [];
  // Issue #1660: the follow_up inputs /inputs has already drained, per run, oldest first — what
  // the real server's GET /runs/{id}/follow-ups (ListConsumedFollowUpInputsForRun) returns.
  private readonly consumedFollowUpsByRun = new Map<string, UserInput[]>();
  /** Issue #1660: the number of GET /runs/{id}/follow-ups reads, per run. */
  readonly followUpReads = new Map<string, number>();
  /** Issue #1660: a raw (status, body) answer for GET /runs/{id}/follow-ups, overriding the
   *  drained-follow-ups default, so a test can model a persistent failure or a malformed 200. */
  private readonly followUpsOverride = new Map<string, { status: number; body: unknown }[]>();
  private stateFailRemaining = 0;
  private stateFailStatus = 503;
  // PRD #1247 fix round E: model an rc.5-shaped api that strict-decodes the unknown
  // claim_generation field on /state with the EXACT "invalid request body" 400.
  private strictDecodeStateRemaining = 0;
  private msgFailRemaining = 0;
  private msgFailStatus = 503;
  private readonly alreadyTerminal = new Set<string>();
  private readonly stateStatusOverride = new Map<string, string>();
  // #1539: runs whose 200 /state ACK OMITS run.status entirely (a "statusless" ack). The real
  // server can 200-ack a report without echoing a run status the client can branch on; the worker
  // then falls through to its next ownership read for the terminal signal. A test arms this to
  // reach handleRecoveryExhausted's terminal-ownership early-return settle branch, which a normal
  // status-bearing ack skips (it settles on the ack itself instead).
  private readonly omitStateAckStatusRuns = new Set<string>();
  // PRD #1190 M2: runs whose running-report ACK carries `pause_requested: true` (the
  // server-decided pause boundary). The real server sets it on the RunDTO the ACK wraps; the
  // worker reads it off the same body (readRunAck). A resumed run whose pause columns survived a
  // requeue answers true here WITHOUT any pause input being delivered.
  private readonly pauseRequestedRuns = new Set<string>();
  // PRD #1247 M5b (MINOR-7): runs whose /state ACK carries a TOP-LEVEL credential_switch signal
  // (the SECONDARY transport beside /inputs). The real server (workerStateAck) sets it when a
  // held-state switch is pending for the run's current claim; a test arms it to prove the state-ack
  // transport triggers the switch through the reportState closure, independent of /inputs.
  private readonly stateAckCredentialSwitch = new Map<string, number>();
  private readonly stateAckCredentialSwitchOnce = new Map<string, { generation: number; status: string }>();
  // Issue #1626: runs whose 200 /state ACK carries `run.completion_revision` (the RunDTO's frozen
  // completion-contract revision). The real server reports it once the contract froze (plan
  // approval / the autopilot plan report); the worker reads it off the same body (readRunAck) and
  // binds its completion permit to it when the claim carried no contract_revision.
  private readonly stateAckCompletionRevision = new Map<string, unknown>();
  private registeredWorkerId?: string;
  private readonly publicationState = new Map<string, { deferred: unknown; attempts: number }>();
  private readonly admittedAttempts = new Map<string, number>();
  /** Opt in to the real hold admission rule; only successful attempts increment it. */
  requireCompletionAttempt(runId: string, prior = 0): void {
    this.admittedAttempts.set(runId, prior);
    const state = this.publicationState.get(runId);
    if (state) state.attempts = prior;
  }
  setPublicationState(runId: string, deferred: unknown = [], revision: unknown = 1, attempts?: number): void {
    this.setStateAckCompletionRevision(runId, revision);
    const count = attempts ?? this.admittedAttempts.get(runId) ?? this.publicationState.get(runId)?.attempts ?? 0;
    if (this.admittedAttempts.has(runId)) this.admittedAttempts.set(runId, count);
    this.publicationState.set(runId, { deferred, attempts: count });
  }
  checkpointPublishHttpStatus = 404;
  stateAckWire?: (body: StateRequest, run: Record<string, unknown>) => { status: number; body: unknown } | undefined;
  completionAttemptHttpStatus = 200;
  completionAttemptDropReplies = 0;
  completionAttemptFailTimes = Infinity;
  // Issue #1514: the operator scope ceiling + completed ids the /state ACK's RunDTO carries.
  private readonly stateAckScope = new Map<string, { scope_ceiling: number; milestones_completed: string[] }>();
  private readonly stateRawOverride = new Map<
    string,
    { status: number; body: string }
  >();
  private readonly refuseAllStates = new Set<string>();
  // m2 (#1197): fail the FIRST /state report for a run that matches a predicate,
  // leaving every other report handled normally — so a test can knock out ONE
  // specific report (e.g. the autopilot running report carrying plan_md,
  // which persists plan_md via SetRunAutopilotPlan) without also 409ing the ordinary
  // heartbeats the way refuseAllStates does (which would stop the run reaching the
  // gate). Fires once (`fired`), so a retried transient status falls through to the
  // normal handler on the next attempt.
  private readonly stateFailWhen = new Map<
    string,
    {
      matchesState: (body: StateRequest) => boolean;
      httpStatus: number;
      error?: string;
      runStatus?: string;
      // PRD #1247 M5b: when set, a 409 refusal carries this TOP-LEVEL disposition (e.g.
      // "stale_claim"), the shape the server produces when a held-state switch released this
      // claim or a reclaim superseded it. readRunAck reads it into StateAck.staleClaim.
      disposition?: string;
      // PRD #1497 M2: when set, the 409 refusal's run DTO carries this hold_reason (e.g.
      // "budget_exhausted"), the shape the server produces on a SERVER-side wall park — paired with
      // runStatus:"paused" + disposition:"stale_claim" it drives the ServerWallParkedError path.
      holdReason?: string;
      // Issue #1626: when set, the 409 refusal's run DTO carries this completion_revision, so a test
      // can prove a STALE ack's revision is never adopted.
      completionRevision?: unknown;
      fired: boolean;
    }
  >();
  // issue #559 M3: the read-only ownership probe (GET /runs/{id}/ownership). A run
  // with no override answers 200 {status:"running"} — the "still ours, keep going"
  // default the skip path proceeds on. An override expresses a terminal status, a
  // 404 not-owned, or a transient 5xx.
  /** Opt-in M2 fixtures; legacy tests retain their original wire shape. */
  parkRunGeneration: number | undefined;
  /** Opt-in memory contract fixture; other registrations keep their legacy shape. */
  memoryRegisterNonce: string | undefined;
  private memoryWorkerId: string | undefined;
  readonly workerPauseRequests: Array<{ runId: string; generation: unknown }> = [];
  parkRunOwnership: { status: string; claim_generation: number; hold_reason: string | null; claim_released: boolean } | undefined;
  /** Per-run wire fixtures; absent entries preserve the legacy incomplete ownership DTO. */
  readonly completionHoldWire = new Map<string, (res: http.ServerResponse) => void>();
  readonly ownershipWire = new Map<string, (res: http.ServerResponse) => void>();
  /** Issue #3860: per-run `cancellation_requested` served on the default ownership bodies. An absent
   *  entry (the default) omits the field, as an older api does. Tests serving their own
   *  {@link ownershipWire} read this map themselves. */
  readonly cancellationRequested = new Map<string, unknown>();
  /** Issue #3974: opt in (off by default) to serving `cancellation_requested` on the default ownership
   *  bodies the way the server derives it: the run's stop kind is `cancelled` AND a cancel row of the
   *  run is still unapplied. An explicit {@link cancellationRequested} entry wins. */
  deriveCancellationRequested = false;
  readonly committedHoldOwnership = new Map<string, unknown>();
  guardedQuestionStatus: string | undefined;
  workerPauseRefused = false;
  workerPauseReason: string | undefined;
  guardedQuestionReason: string | undefined;
  private readonly ownershipByRun = new Map<
    string,
    { httpStatus: number; status?: string; generation?: number; inventoryGuarded?: boolean; holdReason?: string }
  >();
  // PRD #1733: runs whose typed provider-outage park (`recovery_cause: "provider_outage"`) is
  // acked with a different run status and/or hold_reason, e.g. paused + provider_unavailable.
  private readonly typedParkAck = new Map<string, { status: string; holdReason?: string }>();
  // PRD #1733: runs whose typed provider-outage reports are refused with a 400 carrying this error
  // text (an old api's strict-decode "invalid request body", or a new api's validation refusal).
  private readonly typedParkRefusal = new Map<string, { error: string; remaining: number }>();
  /** PRD #1733: every typed provider-outage report refused by {@link refuseTypedParkWith}. */
  readonly refusedTypedParks: StateRequest[] = [];
  // issue #1319: the owner-scoped orphan-classification read. Keyed by OWNER run id (the
  // fake trusts the test for the claimant/authz; the runner's predicate logic is what's under
  // test). No override for an owner => 404 (fail closed), matching the server's not-found.
  private readonly orphanByRun = new Map<string, { httpStatus: number; identity?: RunOrphanClassificationResponse }>();
  /** issue #4628: scripted answers of the fresh resume routes, and every call made to them. */
  freshResume: { authority?: boolean; seededRefusal?: string; abandonStatus?: number; bundle?: Buffer;
    /** The state route's answer; absent is the 404 of an unknown transfer. */
    state?: (frid: string, query: Record<string, string>) => { status: number; body: unknown } } = {};
  readonly freshResumeCalls: Array<{ route: string; runId: string; frid: string; body: Record<string, unknown>; query: Record<string, string> }> = [];
  private codexDelayMs = 0;
  private codexResponseOverride: unknown | undefined;

  /** Focused lead-side cross-check transport seam; absent keeps existing fake routes unchanged. */
  crossCheckHandler?: (request: { runId: string; method: string; body: Record<string, unknown> }) =>
    Promise<{ status: number; body: unknown; drop?: boolean }> | { status: number; body: unknown; drop?: boolean };
  /** Hold a pending status response until the owning client's HTTP request aborts. */
  holdCrossCheckStatusUntilAbort?: (runId: string) => boolean;
  abortedHeldCrossCheckStatuses = 0;
  crossCheckLatestHandler?: (request: { runId: string; generation: number }) =>
    Promise<{ status: number; body: unknown }> | { status: number; body: unknown };
  readonly crossCheckLatestRequests: { runId: string; generation: number }[] = [];
  readonly crossCheckRequests: { runId: string; method: string; body: Record<string, unknown> }[] = [];
  readonly crossCheckReplies: { runId: string; method: string; status: number; acceptedCandidate: boolean; dropped: boolean }[] = [];
  usageHandler?: () => { status: number; body: unknown };
  /** Focused receipt fixture: hold a message response until its request is aborted. */
  holdMessagesUntilAbort?: (runId: string, body: Record<string, unknown>) => boolean;
  abortedHeldMessages = 0;
  /** Focused latency fixture: wall-clock delay (ms) applied by the HTTP route before a messages batch is recorded.
   *  It is HTTP-only: acceptMessages never traverses it. */
  delayMessagesMs?: (runId: string, body: Record<string, unknown>) => number;
  delayedMessages = 0;
  readonly usageRequests: Record<string, unknown>[] = [];
  checkedTransport = false;
  private readonly checkedFencedRuns = new Set<string>();

  // --- records -------------------------------------------------------------
  readonly registers: RecordedRegister[] = [];
  heartbeats = 0;
  readonly heartbeatBodies: Record<string, unknown>[] = [];
  registerNonce: string | undefined;
  unauthorized = 0;
  stateAttempts = 0;
  readonly states: Array<{ runId: string; body: StateRequest }> = [];
  readonly repoAgentSourceByRun = new Map<string, string>();
  repoAgentSourceAckDelayMs = 0;
  planAgentSourceAckHold: Promise<void> | undefined;
  /** Issue #3859: every /state body as it arrived on the wire, including reports the fake then
   *  refuses (which `states` omits because the real server persists nothing for a refusal). */
  readonly stateWire: Array<{ runId: string; body: StateRequest }> = [];
  // PRD #1247 M5b: a GLOBAL, ordered log of the mutating requests as they land, so a test can pin
  // RELATIVE ORDER across the two endpoints the single `states`/`messageBatches` arrays cannot show
  // (e.g. that a message batch DRAINED before the credential_switch state report). Each accepted
  // /messages batch appends "messages"; each recorded /state report appends `state:<status>`.
  readonly requestLog: string[] = [];
  private readonly stateHooks = new Map<string, (body: StateRequest) => void>();

  // --- PRD #1795: gate revisions ------------------------------------------------------------
  /** Model a revision-allocating api's awaiting_approval report (PRD #1795 M1): a new
   *  presentation id allocates the next revision, the current id with an unchanged payload is an
   *  idempotent retry, a historical id / changed payload / stale adoption is refused 409 with a
   *  reason, and an id-less report allocates. The applied ACK carries top-level gate_revision.
   *  Off by default, so every existing test sees an older api's exact wire. */
  gateRevisions = false;
  /** Opt-in M2 source fencing and atomic revision publication receipts. */
  planRevisionRetries = false;
  private readonly revisionReceipts = new Map<string, { body: string; revision: number; inputId: number; superseded: number[] }>();
  private readonly supersededByRun = new Map<string, Set<number>>();
  isInputSuperseded(runId: string, id: number): boolean {
    return this.supersededByRun.get(runId)?.has(id) ?? false;
  }
  /** Stamp the approve/reject/revise rows set through setInputs/appendInputs like the api's M2
   *  verdict inserts: bound(revision) while the run is awaiting_approval at a revision above 0,
   *  no binding (legacy) at revision 0, unbound in any other status. A row that already carries
   *  gate_binding or gate_revision is left as the test wrote it. */
  stampGateBindings = false;
  /** RUN_GATE_REFUSAL_MAX (0 = unlimited): the refusal that would push a run's count past it
   *  fails the run (the 409 then carries run.status "failed"). Counted once per claim generation. */
  gateRefusalMax = 0;
  /** Every refused awaiting_approval report, in order. */
  readonly gateRefusals: Array<{ runId: string; reason: string; generation: number | undefined }> = [];
  private readonly gateByRun = new Map<string, FakeGate>();
  /** PRD #1795: one-shot unrecorded answers with a gate revision (see answerStateOnce). */
  private readonly stateAnswerOnce = new Map<
    string,
    { matches: (body: StateRequest) => boolean; httpStatus: number; runStatus: string; gateRevision: number; reason?: string }
  >();
  /** Reports matching a hook are persisted (recorded, revision allocated) and THEN held or dropped:
   *  "drop" destroys the connection after persistence (a lost ACK), a promise holds the ACK until it
   *  settles (the window between persistence and the response). One-shot. */
  private readonly afterPersistHooks = new Map<string, { matches: (body: StateRequest) => boolean; action: "drop" | Promise<void> }>();
  /** Issue #5162: one-shot held /state answers (see {@link holdStateAnswer}). */
  private readonly heldStateAnswers = new Map<string, {
    matches: (body: StateRequest) => boolean;
    enter: (body: StateRequest) => void;
    released: Promise<HeldStateAnswer>;
  }>();
  /** Issue #5162: the one-shot held wall-park answer (see {@link holdWallParkResponse}). */
  private heldWallPark: {
    enter: (body: Record<string, unknown>) => void;
    released: Promise<HeldStateAnswer>;
  } | undefined;
  // PRD #1247 M5b: the per-batch MessagesRequest wrapper as it landed (the runMatch handler
  // otherwise keeps only the flattened `messages[]`, discarding the top-level claim_generation
  // a capability worker stamps). Additive record; lets a runner test assert the batcher was
  // wired from the claim.
  readonly messageBatches: Array<{ runId: string; claim_generation?: number; count: number }> = [];
  private readonly messagesByRun = new Map<string, OutgoingMessage[]>();
  private readonly seenSeqByRun = new Map<string, Set<number>>();

  // --- chat read surface (PRD #39 M3) --------------------------------------
  private chatRunsList: WorkerRunListItem[] = [];
  private readonly chatRunDetails = new Map<string, WorkerRunDetail>();
  private readonly chatMessagesByRun = new Map<string, WorkerRunMessage[]>();
  readonly chatListLimits: (string | null)[] = [];
  readonly chatMessageQueries: Array<{
    runId: string;
    after: string | null;
    limit: string | null;
  }> = [];
  readonly proposalRequests: Array<{
    runId: string;
    body: Record<string, unknown>;
  }> = [];
  readonly codexReleaseSequences = new Map<string, Array<{ status: number; body?: unknown; drop?: boolean }>>();
  /** Refresh faults are separate from release faults so an epoch can authorize before losing a refresh reply. */
  readonly codexRefreshSequences = new Map<string, Array<{ status: number; body?: unknown; drop?: boolean }>>();
  readonly codexAuthModes = new Map<string, "subscription" | "api_key">();
  readonly codexRequests: Array<{
    runId: string;
    operation: "release" | "refresh";
    body: Record<string, unknown>;
  }> = [];
  // PRD #1226 M4 (D6): the completion-hold endpoint. Records each request (run + body) and
  // answers a configurable {run:{status}} at a configurable HTTP status — the worker keys its
  // park order off the RETURNED status (paused ⇒ held), reading it off both a 200 and a 409.
  readonly completionHoldRequests: Array<{
    runId: string;
    body: Record<string, unknown>;
  }> = [];
  private completionHoldStatus = "paused";
  private completionHoldHttpStatus = 200;
  // PRD #1497 M2: the wall-park endpoint. Records each request (run + body: head, published,
  // claim_generation) and answers a configurable {run:{status}} at a configurable HTTP status — the
  // worker keys its park order off the RETURNED status (paused ⇒ parked), reading it off both a 200
  // and a 409. A 404/5xx httpStatus makes the client THROW (an UNDELIVERABLE park, D17).
  readonly wallParkRequests: Array<{
    runId: string;
    body: Record<string, unknown>;
  }> = [];
  readonly iterationParkRequests: Array<{ runId: string; body: Record<string, unknown> }> = [];
  private iterationParkResponse: { httpStatus: number; body: Record<string, unknown> } | undefined;
  private iterationParkLoseFirstReply = false;
  private readonly iterationParkCommits = new Map<string, Record<string, unknown>>();
  private wallParkStatus = "paused";
  private wallParkHttpStatus = 200;
  /** Issue #5155: opt in to the api's row rule for the wall-park endpoint (see the handler): an applied park
   *  moves a `running` row to `paused` / `budget_exhausted`; any other row refuses and answers its own status. */
  modelWallParkRow = false;
  /** SetRunWallPark preserves the session stored by a state report. Claims may withhold it. */
  private readonly sessionByRun = new Map<string, string>();
  private readonly planningWallGeneration = new Map<string, number>();
  private readonly planningWallSessionProof = new Map<string, { generation: number; session: string }>();
  private wallParkLoseFirstReply = false;
  private wallParkCommitted = false;
  readonly ownershipRequests: string[] = [];
  // Issue #5068: the model of the `plan_approval_expired` report (feature plan_approval_expiry_v1). Every report is recorded in
  // `planExpiryRequests`; the answers are scripted per run (`scriptPlanExpiry`, the last repeats, none applies). An applied
  // one persists `cancelled` with the expiry's stop reason and provenance (`planExpiryOutcomes`), makes the ownership probe
  // answer `status: cancelled, plan_expired: true`, and makes GET /inputs answer `terminal_cancelled` with
  // `terminal_outcome: plan_expiry`, as the api's terminal does.
  readonly planExpiryRequests: { runId: string; body: StateRequest }[] = [];
  readonly planExpiryOutcomes = new Map<string, { status: "cancelled"; stopReason: string; terminalOutcome: "plan_expiry" }>();
  private readonly planExpiryScripts = new Map<string, PlanExpiryScript[]>();
  private readonly terminalCancelledInputs = new Map<string, { generation: number; outcome: string | undefined }>();
  // Issue #1600: the budget_total_seconds / budget_used_seconds the wall-park RunDTO carries.
  private wallParkBudget: { total?: number; used?: number; completionAttempts?: number } | undefined;
  // PRD #1226 M4 (D5): the completion-permit endpoint. Records each request (run + body) and answers
  // a configurable decision — a revision-bound grant by default, or {granted:false, deny_reason} — at a
  // configurable HTTP status (a non-200 models a transport/HTTP error the client THROWS on, distinct
  // from the granted:false denial which is a normal 200 body).
  readonly completionPermitRequests: Array<{
    runId: string;
    body: Record<string, unknown>;
  }> = [];
  /** Opt-in raw HTTP fixtures; exercise the real WorkerClient mapping, not a patched result. */
  completionPermitWire: ((body: Record<string, unknown>) => Record<string, unknown>) | undefined;
  completionAttemptWire: ((body: Record<string, unknown>) => Record<string, unknown>) | undefined;
  readonly completionAttemptRequests: Record<string, unknown>[] = [];
  completionPermitScope: NonNullable<CompletionPermitResponse["permit"]>["completion_scope"] = {};
  /** Value-level knobs (PRD #1232 M2): the server-authoritative unmet milestone ids the attempt
   *  reply carries (default none) and, on a permit denial, the `unmet` ids; plus the granted
   *  permit's id (default `permit-<runId>`). Unlike the *Wire hooks they leave the reply shape
   *  to the fake, so a wire-parity test can compare the fake's own bytes to a recorded fixture. */
  private completionAttemptUnmet: string[] = [];
  private completionPermitDenyUnmet: string[] | undefined;
  private completionPermitId: string | undefined;
  private completionPermitGranted = true;
  private completionPermitDenyReason: string | undefined;
  private completionPermitHttpStatus = 200;
  /** Leading permit requests answered with completionPermitHttpStatus before the normal answer
   *  (undefined = every request). Drives the outage-then-recovery retry path. */
  private completionPermitFailTimes: number | undefined;
  // PRD #1392 M2 (D7): the RAW `protocol_features` the register endpoint returns beside
  // worker_id. Left `undefined` ⇒ the response OMITS the field entirely (an older api that
  // returns only {worker_id}). Set to an arbitrary value (an array, a non-array, or an array
  // with non-string entries) so a test can drive register()'s Array.isArray + string-filter guard.
  private registerProtocolFeatures: unknown = undefined;

  /** Issue #5142: the eval-wall routes (GET and POST /runs/{id}/eval-wall) keep one ledger per run, modelled on the
   *  api's delivery rows: a delivery is `pending` until an acknowledgement's armed deadline reaches its target, and
   *  `failed` when the acknowledgement refuses a deadline at or beyond it. A run without a ledger answers 404. */
  private readonly evalWalls = new Map<string, FakeEvalWall>();
  /** Every eval-wall request in order, exactly as received (GET: the query; POST: the parsed body). */
  readonly evalWallRequests: Array<{ method: "GET" | "POST"; runId: string; query?: Record<string, string>; body?: Record<string, unknown> }> = [];
  /** The next GET answers (and POST answers) of the eval-wall routes use this status while it is set. */
  evalWallForcedStatus: number | undefined;

  /** PRD #1798 M6: the in-memory pr-description api (fake-pr-desc-api.ts); unset ⇒ the routes 404. */
  prDescription: FakePrDescApi | undefined;

  /** Issue #2083: the decisions-memo routes. `get` is the GET answer (unset ⇒ 404, like an api
   *  that predates the feature); `postStatus` is the POST status (204 = saved). Every call is
   *  recorded so a test can assert exactly what the worker read and saved. */
  decisionsMemo: { get?: { status: number; body: unknown }; postStatus: number } = { postStatus: 204 };
  interruptedCallsResponse?: { status: number; body: unknown };
  readonly interruptedCallsGets: Array<{ runId: string; generation: string | null; nonce: string | undefined }> = [];
  readonly decisionsMemoGets: Array<{ runId: string; claimGeneration: string | null }> = [];
  readonly decisionsMemoPosts: Array<{ runId: string; body: { claim_generation?: number; body?: string } }> = [];

  /** PRD #3244: the lead-config route. Every POST body is recorded in `leadConfigPosts`; the
   *  answer is the next entry of `leadConfig.queue` (consumed in order), else `leadConfig.fallback`
   *  (default 204 = stored). A non-204 status answers `{error, reason}` like httpx.ErrorReason when `reason` is set. */
  leadConfig: {
    queue: Array<{ status: number; reason?: string }>;
    fallback: { status: number; reason?: string };
  } = { queue: [], fallback: { status: 204 } };
  readonly leadConfigPosts: Array<{ runId: string; body: Record<string, unknown> }> = [];

  /** Issue #3251: the codex-catalog-default route. Every POST body is recorded; the answer is
   *  `codexCatalogDefault.status` (default 204 = stored). */
  codexCatalogDefault: { status: number } = { status: 204 };
  readonly codexCatalogDefaultPosts: Array<{ runId: string; body: Record<string, unknown> }> = [];

  constructor(private readonly token: string) {
    this.server = http.createServer((req, res) => {
      this.handle(req, res).catch((err) => {
        this.handlerExceptions.push({
          method: req.method ?? "<absent>",
          path: (req.url ?? "/").split("?", 1)[0]!,
          error: err instanceof Error ? err.stack ?? err.message : String(err),
        });
        res.writeHead(500);
        res.end(String(err));
      });
    });
  }

  async listen(): Promise<string> {
    // Reject on a bind failure (EPERM in a sandbox without loopback, EADDRINUSE) so the
    // caller's setup fails with the real error, not as an uncaught 'error' event
    // attributed to whichever test happens to be running.
    await new Promise<void>((resolve, reject) => {
      const onError = (err: Error): void => {
        this.server.off("listening", onListening);
        reject(err);
      };
      const onListening = (): void => {
        this.server.off("error", onError);
        resolve();
      };
      this.server.once("error", onError);
      this.server.once("listening", onListening);
      this.server.listen(0, "127.0.0.1");
    });
    // unref the listening handle so it never keeps the test PROCESS alive on its own.
    // Every test drives this server through an awaited client call, so the run's own
    // pending work holds the loop open while a test is in flight; once the tests
    // finish, the server must not be what keeps the file wrapper from draining.
    // Without this, node's server handle lingered after close() on musl/alpine (CI,
    // node:22-alpine, root) and the whole runner.test.ts file timed out at the
    // per-file --test-timeout — even though every subtest passed (a leaked-handle
    // hang, not a slow test). afterEach still close()s each server; this is the
    // belt-and-braces that makes draining deterministic across platforms.
    //
    // (runner.test.ts was split into runner-*.test.ts on 2026-08-03; the hazard
    // applies to each of those files, which all share this fake through
    // test/runner-harness.ts. On current node (24 in CI, v26.8 locally) the cap binds
    // each test, not the file, so a leaked handle is worse than it was: the file never
    // exits and --test-timeout does not end it (measured 2026-09-29: a passing test
    // that leaves a listening server open hangs its file until killed from outside).)
    this.server.unref();
    liveFakeApis.add(this);
    const { port } = this.server.address() as AddressInfo;
    return `http://127.0.0.1:${port}`;
  }

  async close(): Promise<void> {
    liveFakeApis.delete(this);
    await new Promise<void>((resolve, reject) =>
      this.server.close((err) => (err ? reject(err) : resolve())),
    );
  }

  /** Claims served on POST /runs/claim (200 responses only). */
  claimsServed = 0;
  /** Requeues modelled by {@link requeueRun}. */
  requeues = 0;

  /** A MODEL of the server's requeue of a run whose flight is missing: it re-offers the run at
   *  `nextGeneration` (the next claim) and counts one requeue. It does not reproduce the server's
   *  detection or timing; a test calls it when it decides the server would have requeued. */
  requeueRun(claim: ClaimResponse, nextGeneration: number): ClaimResponse {
    this.requeues++;
    const next = { ...claim, claim_generation: nextGeneration };
    // Under the opt-in running model the re-offered run is `claimed` until its first accepted
    // `running` report, as on the server; otherwise the fake keeps its historical `running`.
    this.setOwnershipStatus(claim.run_id, this.modelCrossCheckRunningRule ? "claimed" : "running", nextGeneration);
    this.enqueueClaim(next);
    return next;
  }

  /** Redispatches injected by {@link redispatchRun}. */
  redispatches = 0;

  /** A TEST-INJECTED redispatch: it re-offers the run at `nextGeneration` after a confirmed park, as
   *  a test's stand-in for any later claim. It is NOT automatic requeue accounting: a confirmed owner
   *  hold has no automatic retry, and this does not touch {@link requeues}. */
  redispatchRun(claim: ClaimResponse, nextGeneration: number): ClaimResponse {
    this.redispatches++;
    const next = { ...claim, claim_generation: nextGeneration };
    this.setOwnershipStatus(claim.run_id, this.modelCrossCheckRunningRule ? "claimed" : "running", nextGeneration);
    this.enqueueClaim(next);
    return next;
  }

  enqueueClaim(claim: ClaimResponse): void {
    this.receiptGeneration.set(claim.run_id, claim.claim_generation ?? 0);
    const prev = this.claimByRun.get(claim.run_id);
    this.registerClaim(claim);
    // A new claim generation re-offers the run as `claimed`; a repeat of the same generation keeps
    // a row status a test set explicitly (registerClaim defaults an unknown run to `claimed`).
    if (prev !== undefined && (claim.claim_generation ?? 0) > (prev.claim_generation ?? 0))
      this.rowStatusByRun.set(claim.run_id, "claimed");
    this.claimQueue.push(claim);
  }

  // --- cross-check running rule (issue #4158) ------------------------------------------------
  private readonly claimByRun = new Map<string, ClaimResponse>();
  /** The status the api's run row holds: the latest of a recorded report, a claim and
   *  setOwnershipStatus. */
  private readonly rowStatusByRun = new Map<string, string>();
  /** The plan_md the run row stores: the last plan an accepted awaiting_approval report carried. */
  private readonly storedPlanByRun = new Map<string, string>();

  /** Tell the fake which claim a run executes under, so the api's cross-check running rule (see
   *  {@link crossCheckRunningAdmitted}) applies to it. enqueueClaim, the claim route and every
   *  RunRunner.execute call (the module-level wrapper above) call it.
   *  Only with modelCrossCheckRunningRule on, and only a cross-check claim (gated, or required; an
   *  ordinary one too under modelOrdinaryRunningRule) is modelled; any other claim keeps the fake's
   *  accept-everything behaviour. */
  registerClaim(claim: ClaimResponse): void {
    // Keep the newest claim generation: RunRunner.execute registers before the runner's queued-
    // duplicate gate, so an older claim must not replace a newer one's lane.
    const prev = this.claimByRun.get(claim.run_id);
    if (prev !== undefined && (prev.claim_generation ?? 0) > (claim.claim_generation ?? 0)) return;
    this.claimByRun.set(claim.run_id, claim);
    // The row's auto_approve is monotone true -> false (SetRunAwaitingApproval clears it): the
    // first claim seeds it, a later claim may only turn it off.
    this.autoApproveByRun.set(claim.run_id, claim.auto_approve === true && this.autoApproveByRun.get(claim.run_id) !== false);
    if (typeof claim.plan_md === "string" && claim.plan_md !== "") {
      this.storedPlanByRun.set(claim.run_id, claim.plan_md);
      // A claim resuming a published gate (positive resume_gate_revision) carries the stored plan
      // as the presented payload when the fake holds no real gate for the run (gateRevisions off).
      const revision = claim.resume_gate_revision;
      if (typeof revision === "number" && revision > 0) this.presentedSeedByRun.set(claim.run_id, { plan: claim.plan_md, revision });
    }
    if (!this.rowStatusByRun.has(claim.run_id)) this.rowStatusByRun.set(claim.run_id, "claimed");
  }

  /** The run row's auto_approve as the cross-check rule reads it. */
  private readonly autoApproveByRun = new Map<string, boolean>();
  /** Presented payload seeded from a gate-resume claim, used until a real gate is recorded. */
  private readonly presentedSeedByRun = new Map<string, { plan: string; revision: number }>();
  /** Every `running` report the modelled cross-check rule refused, in order (status = the row's status). */
  readonly crossCheckRunningRefusals: { runId: string; status: string }[] = [];

  /** Overwrite the plan the run row stores without republishing the gate: the api state where
   *  plan_md no longer equals the presented gate payload. */
  setStoredPlan(runId: string, plan: string): void {
    this.storedPlanByRun.set(runId, plan);
  }

  /** Issue #4158: opt in to the api's SetRunRunning cross-check rule on the /state route (and to
   *  the server's `claimed` re-offer and running-ownership flip that go with it). Off by default:
   *  existing tests were written against an accept-all fake and are not yet migrated, so turning it
   *  on by default is left to the follow-up that retires the live-switch path (#4201). */
  modelCrossCheckRunningRule = false;

  // --- retained same-gate handoff (issue #4158) -----------------------------------------------------
  /** Opt in to the api's retained same-gate handoff: S2 (`running` with require_no_switch_pending) is refused 409
   *  `switch_pending` while a credential switch is stamped; S3 (`awaiting_approval` with require_claimed_source) is refused
   *  409 `retained_handoff_refused` unless the row is still `claimed` at the claim's generation (or it is the exact retry of
   *  the presentation already applied); an applied S3 flips the ownership row to `awaiting_approval`; the ownership probe
   *  carries claim_released / inventory_guarded / hold_reason / gate_revision; and the guarded-hold routes answer from
   *  {@link setGuardedHold}. Meant to be combined with modelCrossCheckRunningRule (S2's approval rule) and gateRevisions. */
  modelRetainedHandoff = false;

  // --- issue #4939: the approved-running confirmation ------------------------------------------------
  // The real api answers every APPLIED awaiting_approval and running report of a cross-checked run (gated and not auto, or
  // required) that carries claim_generation with the atomic reconciliation snapshot (workersvc/service.go). The fake does the
  // same from the claim the run executes under, and models the S2 `switch_pending` fence whether or not the whole handoff is
  // modelled. Every hook below is per run and one-shot unless it says otherwise.
  private readonly reconciliationOff = new Set<string>();
  private readonly synthGates = new Map<string, { revision: number; id: string; digest: string }>();
  private readonly runningAnswers = new Map<string, { times: number; answer: "destroy" | { status: number; body: unknown } }>();
  private readonly runningProofOverrides = new Map<string, { times: number; fields: Record<string, unknown> }>();
  private readonly runningStamps = new Map<string, { generation: number; opId: string }>();
  /** Every flagged S2 (`running` with require_no_switch_pending) that reached the api, whether or not the handoff is modelled. */
  readonly s2Arrivals: { runId: string; body: StateRequest }[] = [];
  /** Stop answering this run's applied acks with the reconciliation snapshot (an api that does not send it). */
  suppressReconciliation(runId: string, off = true): void {
    if (off) this.reconciliationOff.add(runId); else this.reconciliationOff.delete(runId);
  }
  /** Answer the next `times` S2 of the run with `answer` instead of processing it: a raw status and body (a string body is sent
   *  verbatim), or "destroy" to drop the connection. Nothing is recorded as applied. */
  forceNextRunningAnswer(runId: string, answer: "destroy" | { status: number; body: unknown }, times = 1): void {
    this.runningAnswers.set(runId, { times, answer });
  }
  /** Overwrite fields of the reconciliation on the next `times` APPLIED flagged-running (S2) acks (an undefined value removes the field). */
  overrideRunningReconciliation(runId: string, fields: Record<string, unknown>, times = 1): void {
    this.runningProofOverrides.set(runId, { times, fields });
  }
  /** Stamp a credential switch (carried on the ACK, as the api's workerStateAck does) right after the next applied S2. */
  stampAfterRunning(runId: string, generation: number, opId: string): void {
    this.runningStamps.set(runId, { generation, opId });
  }

  /** The reconciliation fields of an applied awaiting_approval/running ack of a cross-checked run, or undefined. Public so a test
   *  that scripts the ACK itself (stateAckWire) can carry the group the real api returns. */
  reconciliationFor(runId: string, body: StateRequest): Record<string, unknown> | undefined {
    const claim = this.claimByRun.get(runId);
    if (!claim || this.reconciliationOff.has(runId) || body.claim_generation === undefined) return undefined;
    if (body.status !== "awaiting_approval" && body.status !== "running") return undefined;
    // The api's service.go sends the reconciliation for any run that is PlanCrossCheckRequired or PlanCrossCheckGated.
    if (claim.plan_cross_check_gated !== true && claim.plan_cross_check_required !== true) return undefined;
    const real = this.gateByRun.get(runId);
    let gate: { revision: number; id?: string; digest?: string };
    if (real !== undefined && real.revision > 0) {
      gate = { revision: real.revision, ...(real.currentId !== null ? { id: real.currentId } : {}),
        digest: createHash("sha256").update(JSON.stringify(real.snapshot)).digest("hex") };
    } else {
      // No modelled gate (gateRevisions off): a presentation still gets a revision, id and digest, as the api's always do.
      let synth = this.synthGates.get(runId);
      if (body.status === "awaiting_approval") {
        synth = { revision: (synth?.revision ?? 0) + 1, id: body.presentation_id ?? randomUUID(),
          digest: createHash("sha256").update(body.plan_md ?? "").digest("hex") };
        this.synthGates.set(runId, synth);
      }
      gate = synth ?? { revision: 0 };
    }
    return {
      claim_generation: body.claim_generation, plan_cross_check_settled: true,
      lead_last_seq: Math.max(0, ...this.messages(runId).map((m) => m.seq)),
      current_plan_sha256: createHash("sha256").update(this.storedPlanByRun.get(runId) ?? "").digest("hex"),
      gate_revision: gate.revision,
      ...(gate.revision > 0 ? { gate_presentation_id: gate.id, gate_payload_digest: gate.digest } : {}),
    };
  }

  private readonly retainableGateRuns = new Set<string>();
  /** S1: mark the run's gate retainable, so {@link gateResumeFields} carries `resume_gate_retainable: true` (the server's
   *  proof). Only a worker advertising retained_gate_handoff_v1 receives it, which every test worker does. */
  markGateRetainable(runId: string, retainable = true): void {
    if (retainable) this.retainableGateRuns.add(runId);
    else this.retainableGateRuns.delete(runId);
  }
  /** Every S2/S3 request this fake answered, in order. */
  readonly handoffRequests: { runId: string; flag: "S2" | "S3"; body: StateRequest; outcome: "applied" | "refused"; reason?: string }[] = [];
  private readonly handoffRefusals = new Map<string, { flag: "S2" | "S3"; reason?: string; times: number; echo?: string }>();
  /** Refuse the next `times` S2/S3 request of the run with a 409 carrying `reason` (omitted = an UNTYPED generic refusal,
   *  like the api's owner-hold or stale-claim answers). */
  refuseHandoffNext(runId: string, flag: "S2" | "S3", reason?: string, times = 1, echo?: string): void {
    // `echo` makes the unapplied answer carry that run status (the ACK of a refused running that still reads running).
    this.handoffRefusals.set(runId, { flag, ...(reason === undefined ? {} : { reason }), times, ...(echo === undefined ? {} : { echo }) });
  }
  private readonly handoffOwnership = new Map<string, Record<string, unknown>>();
  /** Override fields of the ownership probe the modelled api adds (claim_released, inventory_guarded, hold_reason, gate_revision). */
  setHandoffOwnership(runId: string, fields: Record<string, unknown> | undefined): void {
    if (fields === undefined) this.handoffOwnership.delete(runId);
    else this.handoffOwnership.set(runId, fields);
  }
  /** The guarded hold the claim inserted at its generation, as the hold inventory and the exact read answer it. */
  private readonly guardedHolds = new Map<string, {
    holdId: string; repoId: string; generation: number;
    exact: Record<string, unknown>; listing?: Record<string, unknown>[]; failList?: number; failExact?: number; undefinedExact?: boolean;
  }>();
  /** Install the run's guarded hold. `exact` overrides fields of the exact read; `listing` replaces the inventory entirely. */
  setGuardedHold(runId: string, hold: { holdId: string; repoId: string; generation: number; exact?: Record<string, unknown>;
    listing?: Record<string, unknown>[]; failList?: number; failExact?: number; undefinedExact?: boolean }): void {
    this.guardedHolds.set(runId, { ...hold, exact: hold.exact ?? {} });
  }
  /** Every custody write (release, settle, settle-live) that reached the modelled api (opt-in with modelRetainedHandoff). */
  readonly custodyRequests: { runId: string; kind: "release" | "settle" | "settle-live"; body: Record<string, unknown> }[] = [];
  /** A modelled release commits server-side as an uncharged reset: the run's row becomes `queued`. */
  releaseCommitsReset = false;
  /** GET /recovery-holds requests (the inventory and the exact reads) the modelled hold routes answered. */
  readonly holdReads: { runId: string; generation?: number }[] = [];

  /** Issue #4158: with modelCrossCheckRunningRule on, also hold ORDINARY (non-cross-check) runs to the api's running rule too
   *  (their awaiting_approval arm needs any applied, non-superseded approve_plan). Off by default, so
   *  every other test keeps the fake's accept-everything behaviour for ordinary runs. */
  modelOrdinaryRunningRule = false;

  /** The run's cross-check model, or undefined when the run is not modelled. */
  private crossCheckModel(runId: string): CrossCheckModel | undefined {
    const claim = this.claimByRun.get(runId);
    if (!claim || !this.modelCrossCheckRunningRule) return undefined;
    const auto = this.autoApproveByRun.get(runId) === true;
    const lane: CrossCheckLane | undefined = claim.plan_cross_check_gated === true && !auto ? "gated"
      : claim.plan_cross_check_required === true ? (auto ? "required_auto" : "required")
      : this.modelOrdinaryRunningRule ? "ordinary" : undefined;
    if (lane === undefined) return undefined;
    const gate = this.gateByRun.get(runId);
    const seed = this.presentedSeedByRun.get(runId);
    const real = gate !== undefined && gate.revision > 0;
    return {
      lane,
      plan: this.storedPlanByRun.get(runId),
      presentedPlan: real ? gate.snapshot.plan_md : seed?.plan,
      gateRevision: real ? gate.revision : seed?.revision ?? 0,
    };
  }

  /** The run's approve_plan rows as the api's guard reads them. */
  private crossCheckApprovals(runId: string): CrossCheckApproval[] {
    const applied = this.appliedByRun.get(runId);
    return (this.inputsByRun.get(runId) ?? []).filter((row) => row.kind === "approve_plan").map((row) => ({
      applied: applied?.has(row.id) ?? false,
      superseded: this.isDiscarded(runId, row.id) || this.isInputSuperseded(runId, row.id),
      bound: row.gate_binding === "bound",
      gateRevision: row.gate_revision,
    }));
  }

  /** The run's current row status when a `running` report must be refused, else undefined. */
  private crossCheckRunningRefusal(runId: string): string | undefined {
    const model = this.crossCheckModel(runId);
    if (!model) return undefined;
    const status = this.rowStatusByRun.get(runId) ?? "claimed";
    // SetRunRunning moves only a live source row (or keeps a running one); paused, queued and the
    // other non-source statuses are refused whatever the approval state.
    if (status !== "running" && !RUNNING_REPORT_SOURCES.has(status)) return status;
    return crossCheckRunningAdmitted(model, this.crossCheckApprovals(runId), status) ? undefined : status;
  }

  /** Make the next `times` /state calls fail with `status` before succeeding. */
  failStateNext(times: number, status = 503): void {
    this.stateFailRemaining = times;
    this.stateFailStatus = status;
  }

  /** PRD #1247 fix round E: make the next `times` /state calls answer the EXACT strict-decode 400
   *  ("invalid request body") a rolled-back api produces for the unknown claim_generation field,
   *  then succeed — so a runner test can prove reportState's strip-and-retry survives an rc.5-shaped
   *  decoder. Distinct from failStateNext (whose {error:"injected failure"} body is NOT strict-decode
   *  shaped, so isStrictDecodeError is false and the client would not strip). */
  failStateStrictDecodeNext(times: number): void {
    this.strictDecodeStateRemaining = times;
  }

  /** Make the next `times` /messages calls fail with `status` before succeeding. */
  failMessagesNext(times: number, status = 503): void {
    this.msgFailRemaining = times;
    this.msgFailStatus = status;
  }

  /** Make /state answer 409 for this run's terminal reports (already finalized). */
  markAlreadyTerminal(runId: string): void {
    this.alreadyTerminal.add(runId);
  }

  /**
   * Make /state answer 200 while reporting a DIFFERENT status than the one asked
   * for — the shape the real server produces when it declines a park on one of its
   * designed paths (retry budget exhausted, RUN_LIMIT_MAX_PARK clamp exceeded, or
   * the wait_on_limit=false coercion) and fails the run instead.
   *
   * This is the case an `applied`-keyed implementation gets wrong, because the
   * server applied a transition — just not the requested one — so `applied` is
   * true (PRD #35's park acknowledgement contract). Without this hook the fake can
   * only express "applied" and "409", and a test suite built on those two passes
   * against the broken implementation.
   */
  overrideStateStatus(runId: string, status: string): void {
    this.stateStatusOverride.set(runId, status);
  }

  /** #1539: 200-ack this run's /state reports WITHOUT a run.status field (a statusless ack), so the
   *  client's StateAck.status is undefined and a terminal report's ack-terminal branch is skipped —
   *  the worker falls through to its next ownership read for the terminal signal. */
  omitStateAckStatus(runId: string, omit = true): void {
    if (omit) this.omitStateAckStatusRuns.add(runId);
    else this.omitStateAckStatusRuns.delete(runId);
  }

  /** Answer /state for this run with a verbatim body — for the malformed and
   *  older-server shapes a JSON-typed helper cannot express. */
  sendRawState(runId: string, status: number, body: string): void {
    this.stateRawOverride.set(runId, { status, body });
  }

  /** Refuse EVERY /state report for this run with a 409, whatever its status.
   *  markAlreadyTerminal only fires for terminal reports, so it cannot express a
   *  non-terminal report (limit_wait) racing a server-side cancel — which is
   *  precisely the case PRD #35's park has to survive. */
  /** Refuse every NON-running /state report for this run with a 409 carrying `status:"cancelled"`
   *  (the run moved on under the worker). The initial `running` report still SUCCEEDS, so the run
   *  reaches its park path (recovery_wait / limit_wait) where the refusal is the point — and so the
   *  PRD #1391 Run B M4 phaseClone guard (which stops on a running report refused with a TERMINAL
   *  status) does not short-circuit before the park path under test. */
  refuseStateWith409(runId: string): void {
    this.refuseAllStates.add(runId);
  }

  /**
   * m2 (#1197): make the FIRST /state report for `runId` whose body matches `match`
   * fail, then handle every subsequent report normally. Targets ONE specific report
   * (unlike refuseStateWith409, which refuses every report). Two shapes:
   *  - a 409 (the default) carrying `{ run: { status: runStatus } }` models the run
   *    moving on concurrently — the client reads it as `{ applied: false, status }`.
   *  - any other 4xx (e.g. 400) models a transport/refusal the client throws on
   *    (isTransient/isAlreadyTerminal both false → RequestError propagates).
   */
  failStateWhen(
    runId: string,
    matchesState: (body: StateRequest) => boolean,
    opts: {
      httpStatus?: number;
      error?: string;
      runStatus?: string;
      disposition?: string;
      holdReason?: string;
      completionRevision?: unknown;
    } = {},
  ): void {
    this.stateFailWhen.set(runId, {
      matchesState,
      httpStatus: opts.httpStatus ?? 409,
      error: opts.error,
      runStatus: opts.runStatus,
      disposition: opts.disposition,
      holdReason: opts.holdReason,
      completionRevision: opts.completionRevision,
      fired: false,
    });
  }

  // issue #3181: the server's credential-switch hold, minimally. A hold applies to a run that is
  // running at the reported generation, pauses it with hold_reason credential_switch_settling, and
  // an owner Resume is refused until the settled acknowledgement moves it to credential_switch_unsettled.
  private readonly switchHolds = new Map<string, { state: "settling" | "unsettled"; generation: number }>();
  /** Every hold / hold-settled report received, with the wire fields the server fences on. */
  readonly holdRequests: Array<{ runId: string; status: string; claim_generation?: number; register_nonce?: string; op_id?: string }> = [];
  private readonly holdReplyDrops = new Map<string, number>();
  private holdRefusals = new Set<string>();

  /** Apply the next `count` reports with this status server-side, then drop the connection (a lost ACK). */
  dropHoldReplies(status: "credential_switch_held" | "credential_switch_hold_settled", count: number): void {
    this.holdReplyDrops.set(status, count);
  }

  /** Refuse (409, not applied) every report with this status until cleared. */
  refuseHold(status: "credential_switch_held" | "credential_switch_hold_settled", refuse = true): void {
    if (refuse) this.holdRefusals.add(status); else this.holdRefusals.delete(status);
  }

  /** The hold's state, or undefined when none is held. */
  holdState(runId: string): "settling" | "unsettled" | undefined {
    return this.switchHolds.get(runId)?.state;
  }

  /** An owner Resume: refused while the hold is settling; otherwise the run is running again at
   *  `nextGeneration` (the reclaim the resume leads to). */
  ownerResume(runId: string, nextGeneration: number): "resumed" | "refused" {
    const hold = this.switchHolds.get(runId);
    if (hold?.state === "settling") return "refused";
    this.switchHolds.delete(runId);
    this.setOwnershipStatus(runId, "running", nextGeneration);
    return "resumed";
  }

  /** Reports the fake refused with 409 credential_switch_release_retired (a negotiated registration's v1 release or op-less hold). */
  readonly retiredSwitchRefusals: Array<{ runId: string; status: string }> = [];

  private forcedApplyNegotiated = false;

  /** For a test whose client negotiates in-place apply without registering: the fake then behaves as the api does for it. */
  negotiateApply(): void {
    this.forcedApplyNegotiated = true;
  }

  /** The newest registration advertised credential_switch_in_place_v1, which the api stamps as negotiated. */
  private currentRegistrationNegotiatedApply(): boolean {
    return this.forcedApplyNegotiated ||
      (this.registers[this.registers.length - 1]?.protocol_capabilities?.includes("credential_switch_in_place_v1") ?? false);
  }

  private credentialSwitchHoldState(runId: string, body: StateRequest, res: http.ServerResponse): void {
    const send = (status: number, payload: unknown): void => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(payload));
    };
    this.holdRequests.push({
      runId, status: body.status,
      ...(body.claim_generation !== undefined ? { claim_generation: body.claim_generation } : {}),
      ...(body.register_nonce !== undefined ? { register_nonce: body.register_nonce } : {}),
      ...((body as { op_id?: string }).op_id !== undefined ? { op_id: (body as { op_id?: string }).op_id } : {}),
    });
    if (!body.register_nonce) return send(400, { error: "register_nonce is required" });
    const generation = body.claim_generation as number;
    const hold = this.switchHolds.get(runId);
    const own = this.ownershipByRun.get(runId);
    const held = body.status === "credential_switch_held";
    const runDto = (status: string, reason: string | null) => ({ id: runId, status, hold_reason: reason });
    let applied: "held" | "hold_settled" | undefined;
    if (!this.holdRefusals.has(body.status)) {
      if (held) {
        if (hold?.generation === generation && hold.state === "settling") applied = "held";
        else if (!hold && (own?.status ?? "running") === "running" && (own?.generation === undefined || own.generation === generation)) {
          this.switchHolds.set(runId, { state: "settling", generation });
          this.setOwnershipStatus(runId, "paused", generation, undefined, "credential_switch_settling");
          applied = "held";
        }
      } else if (hold?.generation === generation) {
        if (hold.state === "settling") {
          hold.state = "unsettled";
          this.setOwnershipStatus(runId, "paused", generation, undefined, "credential_switch_unsettled");
        }
        applied = "hold_settled";
      }
    }
    if (applied) this.states.push({ runId, body });
    const drops = this.holdReplyDrops.get(body.status) ?? 0;
    if (applied && drops > 0) {
      this.holdReplyDrops.set(body.status, drops - 1);
      res.destroy();
      return;
    }
    if (!applied) {
      const state = this.switchHolds.get(runId);
      return send(409, { error: "credential switch hold refused", run: state
        ? runDto("paused", state.state === "settling" ? "credential_switch_settling" : "credential_switch_unsettled")
        : runDto("running", null) });
    }
    const state = this.switchHolds.get(runId)!;
    send(200, { run: runDto("paused", state.state === "settling" ? "credential_switch_settling" : "credential_switch_unsettled"), disposition: applied });
  }

  /** Issue #1660: answer GET /runs/{id}/follow-ups with this status and body on every read. */
  overrideFollowUps(runId: string, status: number, body: unknown): void {
    this.followUpsOverride.set(runId, [{ status, body }]);
  }

  /** Issue #1660: answer successive GET /runs/{id}/follow-ups reads with these responses in
   *  order; the last one repeats. */
  overrideFollowUpsSequence(runId: string, responses: { status: number; body: unknown }[]): void {
    this.followUpsOverride.set(runId, [...responses]);
  }

  setInputs(runId: string, inputs: UserInput[]): void {
    // Issue #1673: a real row id is never reused, and receipts are keyed by id. Many older
    // fixtures send every input as id 1; a row whose id this run has already seen gets a fresh
    // one (also within one batch), so a later input is a new row rather than a replay.
    const seen = this.seenInputIds.get(runId) ?? new Set<number>();
    inputs = inputs.map((row) => {
      const fresh = seen.has(row.id) ? { ...row, id: this.nextSyntheticInputId++ } : row;
      seen.add(fresh.id);
      // Issue #1604: the server stamps created_at on insert, and CreateStopVerdictInput stamps
      // runs.stop_kind for a reject_plan or cancel in the same statement.
      if (fresh.kind === "reject_plan") this.stopKindByRun.set(runId, "plan_rejected");
      if (fresh.kind === "cancel") this.stopKindByRun.set(runId, "cancelled");
      const bound = this.stampBinding(runId, fresh);
      return this.stampInputCreatedAt && bound.created_at === undefined ? { ...bound, created_at: this.stamp() } : bound;
    });
    this.seenInputIds.set(runId, seen);
    this.inputsByRun.set(runId, inputs);
  }

  /** PRD #1795: the api's M2 binding for a verdict row inserted now (see stampGateBindings). */
  private stampBinding(runId: string, row: UserInput): UserInput {
    if (!this.stampGateBindings) return row;
    if (row.kind !== "approve_plan" && row.kind !== "reject_plan" && row.kind !== "revise_plan") return row;
    if (row.gate_binding !== undefined || row.gate_revision !== undefined) return row;
    const revision = this.gateByRun.get(runId)?.revision ?? 0;
    if (this.lastRecordedStatus.get(runId) !== "awaiting_approval") return { ...row, gate_binding: "unbound" };
    return revision > 0 ? { ...row, gate_binding: "bound", gate_revision: revision } : row;
  }

  /** Issue #1604: a server timestamp (RFC 3339, microsecond precision like Postgres' timestamptz,
   *  UTC), strictly increasing across the fake, like created_at on rows written in order. */
  private stamp(): string {
    let ns = BigInt(Date.now()) * 1_000_000n;
    if (ns <= this.lastStampNs) ns = this.lastStampNs + 1_000n;
    this.lastStampNs = ns;
    const iso = new Date(Number(ns / 1_000_000n)).toISOString();
    return `${iso.slice(0, 19)}.${((ns % 1_000_000_000n) / 1_000n).toString().padStart(6, "0")}Z`;
  }

  /** Issue #1604: the claim's resume_plan_at for this run: the created_at of the latest `plan`
   *  run_message that carries the persisted plan (the last applied awaiting_approval report's
   *  plan_md); undefined with none, or while omitResumePlanAt is set. */
  resumePlanAt(runId: string): string | undefined {
    if (this.omitResumePlanAt) return undefined;
    const frames = this.planFramesByRun.get(runId) ?? [];
    const persisted = this.states.filter((s) => s.runId === runId && s.body.status === "awaiting_approval").at(-1)?.body.plan_md;
    const matching = persisted === undefined ? [] : frames.filter((f) => f.plan_md === persisted);
    // Like the server (LatestPersistedPlanFrameAtForRun): only a frame matching the persisted
    // plan counts; with none the field is omitted, never the latest frame.
    return matching.at(-1)?.at;
  }

  /** Issue #1604: a credential_switch signal for `generation` rides every GET without fencing it
   *  (undefined withdraws it). */
  signalForeignCredentialSwitch(runId: string, generation: number | undefined): void {
    if (generation === undefined) this.foreignSwitchSignal.delete(runId);
    else this.foreignSwitchSignal.set(runId, generation);
  }

  setInputClaimGeneration(runId: string, generation: number): void {
    this.receiptGeneration.set(runId, generation);
  }

  /** Why the run's claim is inactive once its generation moves on (default "stale"). */
  setInputFenceReason(runId: string, reason: "switch_pending" | "released" | "stale"): void {
    this.receiptFenceReason.set(runId, reason);
  }

  /** Answer every `kind` receipt with `status` (undefined restores normal replies). */
  failInputReceipts(kind: ReceiptKind, status: number | undefined, reason?: string): void {
    if (status === undefined) this.failingReceipts.delete(kind);
    else this.failingReceipts.set(kind, status);
    if (reason === undefined) this.failingReceiptReasons.delete(kind);
    else this.failingReceiptReasons.set(kind, reason);
  }

  /** Hold every `kind` receipt reply for `ms` before answering (0 restores immediate replies). */
  delayInputReceipts(kind: ReceiptKind, ms: number): void {
    this.delayedReceipts.set(kind, ms);
  }

  /** Issue #1673: a credential switch becomes pending right after this run's next successful
   *  ACK, so the routed batch's APPLIED is refused with 409 reason switch_pending, and GET, fenced
   *  like the server's ConsumeInputs, returns no rows. No switch signal rides the GET, so only the
   *  APPLIED refusal can reveal the switch. */
  pendSwitchAfterNextAck(runId: string, signalGeneration?: number): void {
    this.switchAfterAck.add(runId);
    if (signalGeneration !== undefined) this.switchSignalGeneration.set(runId, signalGeneration);
  }

  /** Issue #1604: a credential switch is pending NOW for the claim at `generation`: GET drains nothing
   *  and carries `credential_switch {generation}` (the server's transport), and APPLIED is refused
   *  switch_pending except for the claim's own ACKed revise_plan rows (D6). The worker's
   *  credential_switch (or credential_switch_failed) report clears it, as the server's release does. */
  requestCredentialSwitch(runId: string, generation: number, opId?: string): void {
    this.switchPendingRuns.add(runId);
    this.switchSignalGeneration.set(runId, generation);
    if (opId !== undefined) this.switchOpIds.set(runId, opId);
  }

  /** Issue #4201: script the next apply outcomes for this run (consumed in order). An empty queue
   *  answers like an api without the route (chi's text/plain 404). */
  scriptApply(runId: string, ...steps: ApplyScript[]): void {
    this.applyScripts.set(runId, [...(this.applyScripts.get(runId) ?? []), ...steps]);
  }

  /** Issue #4201: apply the next `count` uncertain reports server-side, then drop the connection (a lost ACK). */
  dropUncertainReplies(runId: string, count: number): void {
    this.uncertainReplyDrops.set(runId, count);
  }

  /** Issue #4201: refuse (409, not applied) every uncertain report for this run until cleared. */
  refuseUncertain(runId: string, refuse = true): void {
    if (refuse) this.uncertainRefusals.add(runId); else this.uncertainRefusals.delete(runId);
  }

  /** Issue #4201: the server's apply of one op: appends the `credential_switch` feed frame at
   *  max(seq)+1 and clears the pending switch; a repeat of the same op replays the same answer. */
  private applySwitch(runId: string, opId: string, token: string): { token: string; ordinal: number; messageSeq: number; replay: boolean } {
    const prior = this.appliedOps.get(opId);
    if (prior) return { ...prior, replay: true };
    const list = this.messagesByRun.get(runId) ?? [];
    const seen = this.seenSeqByRun.get(runId) ?? new Set<number>();
    const messageSeq = Math.max(0, ...list.map((m) => m.seq)) + 1;
    seen.add(messageSeq);
    list.push({ seq: messageSeq, kind: "credential_switch", payload: { op_id: opId } } as unknown as OutgoingMessage);
    this.messagesByRun.set(runId, list);
    this.seenSeqByRun.set(runId, seen);
    const ordinal = (this.appliedOrdinal.get(runId) ?? 0) + 1;
    this.appliedOrdinal.set(runId, ordinal);
    const applied = { token, ordinal, messageSeq };
    this.appliedOps.set(opId, applied);
    this.switchPendingRuns.delete(runId);
    this.switchSignalGeneration.delete(runId);
    this.switchOpIds.delete(runId);
    return { ...applied, replay: false };
  }

  private handleApply(res: http.ServerResponse, runId: string, json: Record<string, unknown>): void {
    this.applyRequests.push({ runId, body: structuredClone(json) });
    this.requestLog.push("apply");
    const opId = String(json.op_id ?? "");
    const step = this.appliedOps.has(opId) ? undefined : this.applyScripts.get(runId)?.shift();
    const replyJson = (status: number, body: unknown): void => send(res, status, body);
    if (this.appliedOps.has(opId) && !step) {
      const a = this.applySwitch(runId, opId, "");
      return replyJson(200, { outcome: "applied", token: a.token, ordinal: a.ordinal, message_seq: a.messageSeq, replay: true });
    }
    if (!step || step.outcome === "route_absent") {
      res.writeHead(404, { "Content-Type": "text/plain; charset=utf-8" });
      res.end("404 page not found\n");
      return;
    }
    switch (step.outcome) {
      case "applied": {
        const a = this.applySwitch(runId, opId, step.token);
        if (step.replyLost) { res.destroy(); return; }
        return replyJson(200, { outcome: "applied", token: a.token, ordinal: a.ordinal, message_seq: a.messageSeq, replay: a.replay });
      }
      case "superseded":
        if (step.newOpId !== undefined) this.switchOpIds.set(runId, step.newOpId);
        return replyJson(200, { outcome: "superseded" });
      case "not_applied": return replyJson(200, { outcome: "not_applied", reason: step.reason ?? "no_pending_switch" });
      case "refused_committed": return replyJson(200, { outcome: "refused_committed", reason: step.reason ?? "already_committed" });
      case "fenced": return replyJson(404, { error: "run not found for this worker" });
      case "garbage": return replyJson(500, { error: "boom" });
    }
  }

  private credentialSwitchUncertainState(runId: string, body: StateRequest, res: http.ServerResponse): void {
    const raw = structuredClone(body) as unknown as Record<string, unknown>;
    this.uncertainRequests.push({ runId, body: raw });
    if (typeof raw.op_id !== "string" || raw.op_id === "") return send(res, 400, { error: "invalid request body" });
    // As the api: a missing registration nonce on an op-carrying report changes nothing and is a not-applied 409.
    if (!body.register_nonce) return send(res, 409, { applied: false, run: { id: runId, status: "running", hold_reason: null } });
    if (this.uncertainRefusals.has(runId)) return send(res, 409, { applied: false, run: { id: runId, status: "running", hold_reason: null } });
    this.states.push({ runId, body });
    this.requestLog.push("state:credential_switch_uncertain");
    this.setOwnershipStatus(runId, "paused", body.claim_generation as number);
    const drops = this.uncertainReplyDrops.get(runId) ?? 0;
    if (drops > 0) {
      this.uncertainReplyDrops.set(runId, drops - 1);
      res.destroy();
      return;
    }
    send(res, 200, { run: { id: runId, status: "paused", hold_reason: null }, disposition: "uncertain" });
  }

  /** Issue #1604: drop every /state report for this run matching `matches` (the connection is
   *  destroyed before anything is recorded), modelling a worker that dies before the report lands.
   *  An optional hold delays destruction of matching requests without committing them.
   *  Returns a function that stops dropping future requests; already matched requests still drop. */
  dropStatesWhen(runId: string, matches: (body: StateRequest) => boolean, beforeDrop?: Promise<void>): () => void {
    const drop = { matches, beforeDrop };
    this.droppedStates.set(runId, drop);
    return () => {
      if (this.droppedStates.get(runId) === drop) this.droppedStates.delete(runId);
    };
  }

  /** PRD #1795: persist the next /state report for this run matching `matches`, then (instead of
   *  answering at once) destroy the connection ("drop": a lost ACK the client retries) or hold the
   *  answer until `hold` settles (a verdict created in that window is stamped against the
   *  just-persisted gate). One-shot. The dropStatesWhen hook drops BEFORE anything is recorded. */
  afterPersistState(runId: string, matches: (body: StateRequest) => boolean, action: "drop" | Promise<void>): void {
    this.afterPersistHooks.set(runId, { matches, action });
  }

  /** Issue #5162: hold the next /state report for this run matching `matches` BEFORE the fake evaluates it (the wire
   *  record already holds it, nothing else is applied), until `release` is called. `entered` resolves with the held
   *  body once it arrived; `release` ends the hold with `"continue"` (the default: the fake's normal handling, so an
   *  applied answer unless `dropStatesWhen` or another injection matches), `"drop"` (the connection is destroyed) or
   *  a raw `{status, body}` answer sent verbatim. One-shot: the worker's retries of the same report are not held. */
  holdStateAnswer(
    runId: string,
    matches: (body: StateRequest) => boolean,
  ): { entered: Promise<StateRequest>; release: (answer?: HeldStateAnswer) => void } {
    let enter!: (body: StateRequest) => void;
    let free!: (answer: HeldStateAnswer) => void;
    const entered = new Promise<StateRequest>(resolve => { enter = resolve; });
    const released = new Promise<HeldStateAnswer>(resolve => { free = resolve; });
    this.heldStateAnswers.set(runId, { matches, enter, released });
    return { entered, release: (answer = "continue") => free(answer) };
  }

  /** Issue #5162: hold the next wall-park POST (any run) after it is recorded in `wallParkRequests`, until `release` is
   *  called. `entered` resolves with the held request body; `release` ends the hold with `"continue"` (the fake's
   *  normal wall-park answer), `"drop"` (the connection is destroyed) or a raw `{status, body}` answer sent verbatim.
   *  One-shot: the client's own retry or strict-decode resend of the same park is not held, and a request the
   *  client never sends is never recorded. The fixed wall-park answer below is untouched. */
  holdWallParkResponse(): { entered: Promise<Record<string, unknown>>; release: (answer?: HeldStateAnswer) => void } {
    let enter!: (body: Record<string, unknown>) => void;
    let free!: (answer: HeldStateAnswer) => void;
    const entered = new Promise<Record<string, unknown>>(resolve => { enter = resolve; });
    const released = new Promise<HeldStateAnswer>(resolve => { free = resolve; });
    this.heldWallPark = { enter, released };
    return { entered, release: (answer = "continue") => free(answer) };
  }

  /** PRD #1795: answer the next /state report for this run matching `matches` with `httpStatus`
   *  and a `{run: {status: runStatus}, gate_revision}` body WITHOUT recording it or touching the
   *  modelled gate: an ACK that carries a gate revision yet does not say the gate was published (a
   *  409, or a 200 whose run is not awaiting_approval). One-shot; `matches` runs when the report
   *  arrives, so a test can create rows at exactly that moment. */
  answerStateOnce(
    runId: string,
    matches: (body: StateRequest) => boolean,
    answer: { httpStatus: number; runStatus: string; gateRevision: number; reason?: string },
  ): void {
    this.stateAnswerOnce.set(runId, { matches, ...answer });
  }

  /** PRD #1795: seed the run's gate as an api would hold it before this worker's claim (a gate an
   *  earlier worker published). `presentationId` null is an id-less gate (an old worker, or a gate
   *  published before the migration); `historical` ids are recorded as earlier presentations. */
  seedGate(runId: string, gate: { revision: number; presentationId: string | null; payload: FakeGatePayload; historical?: string[] }): void {
    const presentations = new Map<string, number>();
    (gate.historical ?? []).forEach((id, i) => presentations.set(id, i + 1));
    if (gate.presentationId !== null) presentations.set(gate.presentationId, gate.revision);
    this.gateByRun.set(runId, {
      revision: gate.revision,
      currentId: gate.presentationId,
      presentations,
      snapshot: normalizePayload(gate.payload, undefined),
      countedGeneration: undefined,
      refusals: 0,
    });
  }

  /** PRD #1795: the run's current gate revision and presentation id (0 / null before any gate). */
  gateOf(runId: string): { revision: number; presentationId: string | null } {
    const g = this.gateByRun.get(runId);
    return { revision: g?.revision ?? 0, presentationId: g?.currentId ?? null };
  }

  /** PRD #1795: the gate-resume claim fields the api assembles for an awaiting_approval resume:
   *  the current revision and id, and the requirement half of the IMMUTABLE presented snapshot. */
  gateResumeFields(runId: string): Partial<ClaimResponse> {
    const g = this.gateByRun.get(runId);
    if (!g || g.revision <= 0) return {};
    return {
      resume_gate_revision: g.revision,
      ...(this.retainableGateRuns.has(runId) ? { resume_gate_retainable: true } : {}),
      ...(g.currentId !== null ? { resume_gate_presentation_id: g.currentId } : {}),
      resume_gate_presented: {
        required_capabilities: g.snapshot.required_capabilities,
        required_tools: g.snapshot.required_tools,
        ...(g.snapshot.size_class !== undefined ? { size_class: g.snapshot.size_class } : {}),
      },
    };
  }

  /** Issue #1604: withdraw a pending switch (the owner's re-request cleared server-side). */
  clearCredentialSwitch(runId: string): void {
    this.switchPendingRuns.delete(runId);
    this.switchAfterAck.delete(runId);
    this.switchSignalGeneration.delete(runId);
  }

  /** Issue #1604: append rows to the run's input queue (a real server keeps unapplied rows), with
   *  setInputs' fresh-id rule. */
  appendInputs(runId: string, inputs: UserInput[]): void {
    const existing = this.inputsByRun.get(runId) ?? [];
    this.setInputs(runId, inputs);
    this.inputsByRun.set(runId, [...existing, ...(this.inputsByRun.get(runId) ?? [])]);
  }

  /** Issue #1604: the run's input rows as the server holds them (applied or not). */
  inputRows(runId: string): UserInput[] {
    return [...(this.inputsByRun.get(runId) ?? [])];
  }

  /** Issue #3860: input rows the server still holds as pending (not yet applied/consumed). */
  pendingInputRows(runId: string): UserInput[] {
    const applied = this.appliedByRun.get(runId) ?? new Set<number>();
    return (this.inputsByRun.get(runId) ?? []).filter(r => !applied.has(r.id));
  }

  /** Issue #3974: the derived `cancellation_requested`: stop_kind 'cancelled' with an unapplied cancel row. */
  private cancelStillPending(runId: string): boolean {
    return this.stopKindByRun.get(runId) === "cancelled" &&
      this.pendingInputRows(runId).some((row) => row.kind === "cancel");
  }

  isAcked(runId: string, id: number): boolean {
    return this.ackedByRun.get(runId)?.has(id) ?? false;
  }

  isApplied(runId: string, id: number): boolean {
    return this.appliedByRun.get(runId)?.has(id) ?? false;
  }

  /** Issue #1604: GetRunClaimContext's human_plan_approved: ANY applied approve_plan row of the run,
   *  whichever plan it was sent against. The claim's plan_approved is true when it is (the service
   *  ORs it with auto_approve), and resumePhaseFor then answers "implementing". */
  humanPlanApproved(runId: string): boolean {
    const applied = this.appliedByRun.get(runId);
    const discarded = this.discardedByRun.get(runId);
    return (this.inputsByRun.get(runId) ?? []).some(
      (row) => row.kind === "approve_plan" && (applied?.has(row.id) ?? false) && !(discarded?.has(row.id) ?? false),
    );
  }

  /** Issue #1604: the row was settled through POST /inputs/discarded (disposition 'superseded'). */
  isDiscarded(runId: string, id: number): boolean {
    return this.discardedByRun.get(runId)?.has(id) ?? false;
  }

  /** Issue #1604: answer the next `times` `kind` receipts with `status`, then normally. */
  failInputReceiptsTimes(kind: ReceiptKind, times: number, status = 503): void {
    this.failingReceiptsRemaining.set(kind, { times, status });
  }

  /** Issue #1604: hold the next `kind` receipt before the fake evaluates it (claim generation and
   *  row state are read only once released), modelling a receipt that lands late. */
  holdNextInputReceipt(kind: ReceiptKind): () => void {
    let release!: () => void;
    const held = new Promise<void>((r) => (release = r));
    const holds = this.receiptHolds.get(kind) ?? [];
    holds.push(held);
    this.receiptHolds.set(kind, holds);
    return release;
  }

  /** Issue #1604: answer the next `times` GET /inputs for this run with `status` (Infinity = every
   *  read). A 5xx is transient to the worker. */
  failInputGets(runId: string, times: number, status = 503): void {
    this.inputGetFailures.set(runId, { times, status });
  }

  /** Issue #1604: hold the next `times` GET /inputs for this run `ms` before answering, once the
   *  run has had more than `afterReads` reads in all. */
  delayInputGets(runId: string, ms: number, times = 1, afterReads = 0): void {
    this.inputGetDelays.set(runId, { times, ms, after: afterReads });
  }

  /** Hold one GET until the test has observed its entry and released it. */
  holdNextInputGet(runId: string, afterReads = 0): { entered: Promise<void>; release: () => void } {
    let enter!: () => void;
    let release!: () => void;
    const entered = new Promise<void>((resolve) => { enter = resolve; });
    const released = new Promise<void>((resolve) => { release = resolve; });
    this.inputGetHolds.set(runId, { after: afterReads, enter, released });
    return { entered, release };
  }

  /** Issue #1604: answer the next `times` GET /inputs with this 200 body verbatim (a malformed body
   *  is a definitive protocol failure). */
  rawInputGets(runId: string, body: unknown, times = Infinity): void {
    this.inputGetRaw.set(runId, { times, body });
  }

  loseNextInputReceiptReply(kind: ReceiptKind): void {
    this.lostReceiptReplies.set(kind, (this.lostReceiptReplies.get(kind) ?? 0) + 1);
  }

  /** PRD #1247 M5b (MINOR-7): arm a TOP-LEVEL credential_switch signal on every /state ACK for a
   *  run, WITHOUT delivering it through /inputs — so a test can prove the state-ack transport trips
   *  the switch on its own. */
  armStateAckCredentialSwitch(runId: string, generation: number): void {
    this.stateAckCredentialSwitch.set(runId, generation);
  }

  /** Issue #2945: like armStateAckCredentialSwitch, but the signal rides only the NEXT `status` report's
   *  ACK for this run and is then disarmed (a switch that lands on one report, not every one). */
  armStateAckCredentialSwitchOnce(runId: string, generation: number, status: string): void {
    this.stateAckCredentialSwitchOnce.set(runId, { generation, status });
  }

  /** issue #559 M3: answer the ownership probe for this run with 200 {status}. Use a
   *  terminal status (completed/failed/cancelled) to drive the skip-path terminal throw.
   *  PRD #1391 Run B M4: an optional `generation` rides the 200 as `claim_generation`, so a test
   *  can model the queued-duplicate router seeing a DIFFERENT generation own the run. */
  setOwnershipStatus(runId: string, status: string, generation?: number, inventoryGuarded?: boolean, holdReason?: string): void {
    this.rowStatusByRun.set(runId, status);
    this.ownershipByRun.set(runId, {
      httpStatus: 200,
      status,
      generation,
      ...(inventoryGuarded !== undefined ? { inventoryGuarded } : {}),
      ...(holdReason !== undefined ? { holdReason } : {}),
    });
  }

  /** Issue #5155: the session id the run row stores (see sessionByRun), undefined when no report stored one. */
  sessionOf(runId: string): string | undefined {
    return this.sessionByRun.get(runId);
  }

  /** Issue #5155: the hold_reason of the run row the ownership model holds (set by an applied wall park). */
  holdReasonOf(runId: string): string | undefined {
    return this.ownershipByRun.get(runId)?.holdReason;
  }

  /** Issue #5155: settle the run's pending `wall` pause inputs, as SetRunWallPark and ExtendAndResumeWallPark do in
   *  their consumed_wall CTEs (api/internal/store/queries/runtime.sql): only a `pause` row whose body is exactly
   *  `wall`, and only one not yet applied. Both statements also clear pause_mode, which is why a pending pause is
   *  derived from the unapplied rows (see claimFromState) and kept in no field of its own. */
  private settleWallInputs(runId: string): void {
    const applied = this.appliedByRun.get(runId) ?? new Set<number>();
    for (const row of this.inputsByRun.get(runId) ?? []) if (row.kind === "pause" && row.body === "wall") applied.add(row.id);
    this.appliedByRun.set(runId, applied);
  }

  /** Issue #5155: the owner's Extend on a `budget_exhausted` wall park, as ExtendAndResumeWallPark applies it: the
   *  parked row (paused, hold_reason budget_exhausted) becomes `queued` with its hold cleared and the pending `wall`
   *  input settled. It refuses (here: throws) any other row, as the statement matches no row. The extension's budget
   *  arithmetic is not modelled: the park reply's totals come from setWallParkResponse. */
  extendRun(runId: string): void {
    const owned = this.ownershipByRun.get(runId);
    if (owned?.httpStatus !== 200 || owned.status !== "paused" || owned.holdReason !== "budget_exhausted")
      throw new Error(`extendRun: run ${runId} is not a budget_exhausted wall park (status ${owned?.status}, hold ${owned?.holdReason})`);
    const claim = this.claimByRun.get(runId);
    const generation = owned.generation ?? claim?.claim_generation;
    // ExtendAndResumeWallPark stamps the old generation for unfinished Claude planning.
    // The row keeps its session and any proof from earlier reports.
    if (claim && generation !== undefined && claim.kind !== "cross_check" &&
        selectCodexExecutionAuthority(claim.secrets).kind !== "codex" &&
        !(this.storedPlanByRun.get(runId)?.trim() && this.wallPlanApproved(claim))) {
      this.planningWallGeneration.set(runId, generation);
    }
    this.setOwnershipStatus(runId, "queued", generation);
    this.settleWallInputs(runId);
  }

  private wallPlanApproved(claim: ClaimResponse): boolean {
    const runId = claim.run_id;
    if (this.autoApproveByRun.get(runId) || claim.plan_source === "seeded") return true;
    const gate = this.gateByRun.get(runId);
    const seed = this.presentedSeedByRun.get(runId);
    const revision = gate?.revision ?? seed?.revision;
    const presented = gate?.snapshot.plan_md ?? seed?.plan;
    const bound = claim.plan_cross_check_required || claim.plan_cross_check_gated;
    return this.crossCheckApprovals(runId).some((approval) => approval.applied && !approval.superseded &&
      (!bound || (revision !== undefined && approval.bound && approval.gateRevision === revision &&
        presented === this.storedPlanByRun.get(runId))));
  }

  /** Issue #5155: re-offer a queued wall resume at the next claim generation, including message
   *  and pause-input state. The fresh flag is derived at claim time, as in assembleClaim and
   *  planningWallNeedsFreshSession in workersvc. */
  claimFromState(base: ClaimResponse, overrides: Partial<ClaimResponse> = {}): ClaimResponse {
    const runId = base.run_id;
    const owned = this.ownershipByRun.get(runId);
    if (owned?.httpStatus !== 200 || owned.status !== "queued")
      throw new Error(`claimFromState: run ${runId} is not queued (status ${owned?.status})`);
    const { pause_pending: _pending, pause_mode: _mode, session_id: _session, planning_wall_fresh: _fresh, resume_phase: _phase, ...rest } = base;
    const applied = this.appliedByRun.get(runId) ?? new Set<number>();
    const pause = (this.inputsByRun.get(runId) ?? []).filter((row) => row.kind === "pause" && !applied.has(row.id)).at(-1);
    const session = this.sessionByRun.get(runId);
    const wall = this.planningWallGeneration.get(runId);
    const proof = this.planningWallSessionProof.get(runId);
    const fresh = wall !== undefined && (proof === undefined || proof.generation <= wall || proof.session !== session);
    const plan = this.storedPlanByRun.get(runId) ?? null;
    const approved = this.wallPlanApproved(base);
    // resumePhaseFor reads the stored session before assembleClaim suppresses delivery.
    const phase = base.open_question_id?.trim() ? "awaiting_input"
      : plan?.trim() && approved ? "implementing"
      : plan?.trim() && session?.trim() ? "awaiting_approval" : undefined;
    const generation = (owned.generation ?? base.claim_generation ?? 0) + 1;
    this.receiptGeneration.set(runId, generation);
    this.setOwnershipStatus(runId, "claimed", generation);
    return {
      ...rest,
      claim_generation: generation,
      plan_md: plan,
      plan_source: base.plan_source ?? "agent",
      plan_approved: approved,
      auto_approve: this.autoApproveByRun.get(runId) ?? false,
      ...(phase === undefined ? {} : { resume_phase: phase }),
      last_seq: Math.max(0, ...this.messages(runId).map((m) => m.seq)),
      ...(fresh ? { session_id: null, planning_wall_fresh: true } : { session_id: session ?? null }),
      ...(pause !== undefined ? { pause_pending: true, pause_mode: pause.body ?? "milestone" } : {}),
      ...overrides,
    };
  }

  /** PRD #1733: ack this run's typed provider-outage park with `status` (and `hold_reason`), e.g.
   *  the api's `paused` + `provider_unavailable` hold. Other reports are acked as usual. */
  ackTypedParkAs(runId: string, status: string, holdReason?: string): void {
    this.typedParkAck.set(runId, { status, ...(holdReason !== undefined ? { holdReason } : {}) });
  }

  /** PRD #1733: refuse every typed provider-outage report for this run with a 400 whose body is
   *  `{error}`: "invalid request body" models an api that strict-decodes `productive_turns`, "state
   *  must be one of ..." a current api's validation refusal. The untyped park is accepted. Refuses
   *  the first `times` typed reports, then accepts. */
  refuseTypedParkWith(runId: string, error: string, times = Number.POSITIVE_INFINITY): void {
    this.typedParkRefusal.set(runId, { error, remaining: times });
  }

  /** issue #559 M3: answer the ownership probe with 404 — the DEFINITIVE not-owned
   *  (reclaimed) signal that makes the skip path throw REASON_FOLLOWUP_NOT_PARKED. */
  setOwnershipNotOwned(runId: string): void {
    this.ownershipByRun.set(runId, { httpStatus: 404 });
  }

  /** issue #559 M3: answer the ownership probe with a TRANSIENT error (default 503) —
   *  neither a 404 nor a terminal status, so the skip path logs and PROCEEDS. */
  failOwnership(runId: string, httpStatus = 503): void {
    this.ownershipByRun.set(runId, { httpStatus });
  }

  /** issue #1319: answer the orphan-classification read for OWNER runId with 200 + identity. */
  setOrphanClassification(ownerRunId: string, identity: RunOrphanClassificationResponse): void {
    this.orphanByRun.set(ownerRunId, { httpStatus: 200, identity });
  }
  /** issue #1319: answer with 404 (owner not in this owner+repo scope) — the fail-closed signal. */
  setOrphanNotFound(ownerRunId: string): void {
    this.orphanByRun.set(ownerRunId, { httpStatus: 404 });
  }
  /** issue #1319: answer with a TRANSIENT transport error (default 503). */
  failOrphanClassification(ownerRunId: string, httpStatus = 503): void {
    this.orphanByRun.set(ownerRunId, { httpStatus });
  }

  /** PRD #1190 M2: make this run's running-report ACK carry `pause_requested: true` — the
   *  server-decided pause boundary the worker's loop-top pause branch honours. Set (or clear)
   *  it to drive a run into the pause-park path with no pause input delivered, exactly as a
   *  resumed run whose pause columns survived a requeue would. */
  setPauseRequestedAck(runId: string, requested = true): void {
    if (requested) this.pauseRequestedRuns.add(runId);
    else this.pauseRequestedRuns.delete(runId);
  }

  /** Issue #1626: make this run's 200 /state ACKs carry `run.completion_revision: rev` (the RunDTO's
   *  frozen completion-contract revision). Any value is passed through verbatim so a test can also
   *  model a malformed one. */
  setStateAckCompletionRevision(runId: string, rev: unknown): void {
    this.stateAckCompletionRevision.set(runId, rev);
  }

  /** Issue #1514: make this run's 200 /state ACKs carry `run.scope_ceiling` and
   *  `run.milestones_completed`, as the api serves them after a scope directive. */
  setStateAckScope(runId: string, scope: { scope_ceiling: number; milestones_completed: string[] }): void {
    this.stateAckScope.set(runId, scope);
  }

  /** Issue #5142: opens the eval-wall ledger of a run at `deadlineAt` (the claim's own deadline string) and
   *  generation. The routes fence on the generation and on `this.registerNonce`, answering 409 `stale_claim`. */
  openEvalWall(runId: string, deadlineAt: string, claimGeneration = 1): void {
    this.evalWalls.set(runId, { current: deadlineAt, claimGeneration, rows: [] });
  }

  /** Issue #5142: the owner extends the trial: the api's current deadline becomes `targetAt` and one delivery is
   *  `pending` until the worker acknowledges it. */
  deliverEvalWall(runId: string, targetAt: string): void {
    const wall = this.evalWalls.get(runId);
    if (!wall) throw new Error(`no eval wall ledger for ${runId}`);
    wall.rows.push({ target: targetAt, state: "pending" });
    wall.current = targetAt;
  }

  /** Issue #5142: the api serves `deadlineAt` as the trial's current deadline WITHOUT opening a delivery (nothing is
   *  pending, so no acknowledgement is requested). A real api only ever moves the deadline later; this is how a test
   *  puts an equal or an earlier deadline on the wire to prove the worker does not follow it. */
  serveEvalWallDeadline(runId: string, deadlineAt: string): void {
    const wall = this.evalWalls.get(runId);
    if (!wall) throw new Error(`no eval wall ledger for ${runId}`);
    wall.current = deadlineAt;
  }

  /** Issue #5142: the delivery states, oldest first, as the api's ledger holds them. */
  evalWallRows(runId: string): ReadonlyArray<{ target: string; state: "pending" | "applied" | "failed" }> {
    return (this.evalWalls.get(runId)?.rows ?? []).map(row => ({ ...row }));
  }

  private evalWallRoute(method: "GET" | "POST", runId: string, url: URL, json: Record<string, unknown>, res: http.ServerResponse): void {
    const query = Object.fromEntries(url.searchParams);
    this.evalWallRequests.push(method === "GET" ? { method, runId, query } : { method, runId, body: structuredClone(json) });
    this.requestLog.push(`eval-wall:${method.toLowerCase()}`);
    if (this.evalWallForcedStatus !== undefined) return send(res, this.evalWallForcedStatus, { error: "fake: forced status" });
    const wall = this.evalWalls.get(runId);
    if (!wall) return send(res, 404, { error: "not found" });
    const generationRaw = method === "GET" ? query.claim_generation : json.claim_generation;
    const nonce = method === "GET" ? query.register_nonce : json.register_nonce;
    if (generationRaw === undefined) return send(res, 400, { error: "claim_generation is required", reason: "claim_generation_required" });
    if (Number(generationRaw) !== wall.claimGeneration || (this.registerNonce !== undefined && nonce !== this.registerNonce))
      return send(res, 409, { error: "stale claim", reason: "stale_claim" });
    if (method === "GET") {
      return send(res, 200, {
        deadline_at: wall.current, claim_generation: wall.claimGeneration,
        ack_requested: wall.rows.some(row => row.state === "pending"),
      });
    }
    const allowed = ["claim_generation", "register_nonce", "armed_deadline_at", "refused_deadline_at"];
    const armedText = json.armed_deadline_at;
    const refusedText = json.refused_deadline_at;
    const armed = typeof armedText === "string" ? instantNanos(armedText) : undefined;
    const refused = typeof refusedText === "string" ? instantNanos(refusedText) : undefined;
    if (Object.keys(json).some(key => !allowed.includes(key)))
      return send(res, 400, { error: "invalid request body" });
    if (armed === undefined || (refusedText !== undefined && refused === undefined))
      return send(res, 400, { error: "invalid deadline", reason: "invalid_deadline" });
    if (armed > instantNanos(wall.current)!)
      return send(res, 400, { error: "armed deadline is later than the current one", reason: "deadline_later_than_current" });
    if (refused !== undefined && refused <= armed)
      return send(res, 400, { error: "refused deadline is not after the armed one", reason: "refused_not_after_armed" });
    for (const row of wall.rows) {
      if (row.state !== "pending") continue;
      const target = instantNanos(row.target)!;
      if (target <= armed) row.state = "applied";
      else if (refused !== undefined && target <= refused) row.state = "failed";
    }
    sendEmpty(res, 204);
  }

  /** PRD #1392 M2 (D7): set the raw `protocol_features` the register endpoint returns beside
   *  worker_id. Never called ⇒ the field is omitted (an older api). Accepts an arbitrary value
   *  (a non-array / non-string entries) so a test can exercise register()'s parsing guard. */
  setRegisterProtocolFeatures(features: unknown): void {
    this.registerProtocolFeatures = features;
  }

  /** Issue #5068: script the answers to this run's `plan_approval_expired` reports, in order; the last one repeats. */
  scriptPlanExpiry(runId: string, ...answers: PlanExpiryScript[]): void {
    this.planExpiryScripts.set(runId, [...answers]);
  }

  /** Issue #5068: make GET /inputs answer `terminal_cancelled` for this run's claim generation, with the given
   *  `terminal_outcome` (omitted when undefined, as an older api's owner-cancel reply is). */
  armTerminalCancelledInputs(runId: string, generation: number, outcome?: string): void {
    this.terminalCancelledInputs.set(runId, { generation, outcome });
  }

  /** Issue #5068: whether the run's plan approval expired (the ownership probe's `plan_expired`). */
  planExpired(runId: string): boolean {
    return this.planExpiryOutcomes.has(runId);
  }

  private nextPlanExpiryScript(runId: string): PlanExpiryScript {
    const script = this.planExpiryScripts.get(runId);
    if (!script || script.length === 0) return "apply";
    return script.length > 1 ? script.shift()! : script[0]!;
  }

  private planApprovalExpiredState(runId: string, body: StateRequest, res: http.ServerResponse): void {
    this.planExpiryRequests.push({ runId, body: structuredClone(body) });
    this.requestLog.push("state:plan_approval_expired");
    const answer = this.nextPlanExpiryScript(runId);
    const awaiting = { id: runId, worker_id: this.registeredWorkerId, status: "awaiting_approval" };
    if (answer === "drop") { res.destroy(); return; }
    if (answer === "stale") return send(res, 409, { run: { ...awaiting, status: "running" }, disposition: "stale_claim" });
    if (answer === "bad_request") return send(res, 400, { error: "state must be one of running, awaiting_approval, awaiting_input, awaiting_followup, limit_wait, recovery_wait, paused, pause_failed, credential_switch, credential_switch_failed, credential_switch_held, credential_switch_hold_settled, credential_switch_uncertain, clarification_settled, followup_finalize, completed, failed" });
    if (typeof answer === "object" && "refuse" in answer)
      return send(res, 409, { run: awaiting, applied: false, reason: answer.refuse });
    if (typeof answer === "object" && "fence" in answer) return send(res, 409, { run: awaiting, reason: answer.fence });
    // Applied (or replayed): the run ends cancelled with the expiry's stop reason and provenance.
    this.planExpiryOutcomes.set(runId, { status: "cancelled", stopReason: "plan approval timed out", terminalOutcome: "plan_expiry" });
    this.states.push({ runId, body });
    this.lastRecordedStatus.set(runId, "cancelled");
    this.rowStatusByRun.set(runId, "cancelled");
    this.timeline.push({ type: "state", runId, status: "cancelled" });
    const owned = this.ownershipByRun.get(runId);
    if (owned?.httpStatus === 200) this.ownershipByRun.set(runId, { ...owned, status: "cancelled" });
    if (body.claim_generation !== undefined) this.terminalCancelledInputs.set(runId, { generation: body.claim_generation, outcome: "plan_expiry" });
    return send(res, 200, {
      run: { id: runId, worker_id: this.registeredWorkerId, status: "cancelled" },
      applied: true,
      disposition: "plan_approval_expired",
      terminal_outcome: "plan_expiry",
    });
  }

  /** PRD #1226 M4 (D6): set the {run:{status}} the completion-hold endpoint answers, and the HTTP
   *  status it answers with (default 200; 409 models a refusal the client must NOT throw on). */
  setCompletionHoldResponse(status: string, httpStatus = 200): void {
    this.completionHoldStatus = status;
    this.completionHoldHttpStatus = httpStatus;
  }

  /** PRD #1497 M2: set the {run:{status}} the wall-park endpoint answers, and the HTTP status it
   *  answers with (default 200/"paused" = a landed park; 409 with a non-"paused" status models a
   *  REFUSED park the client must NOT throw on; a 404/5xx models an UNDELIVERABLE report the client
   *  THROWS on, D17). */
  /** Flat iteration disposition; an omitted generation echoes the request's fence. */
  setIterationParkResponse(body: Record<string, unknown>, httpStatus = 200): void {
    this.iterationParkResponse = { body, httpStatus };
  }

  setIterationParkRefusal(reason: IterationParkRefusalReason, status = "running", claimGeneration?: number): void {
    this.setIterationParkResponse({
      applied: false, status, hold_reason: "", reason,
      ...(claimGeneration === undefined ? {} : { claim_generation: claimGeneration }),
    }, 409);
  }

  commitIterationParkThenLoseFirstReply(): void {
    this.iterationParkLoseFirstReply = true;
    this.iterationParkCommits.clear();
  }

  setWallParkResponse(status: string, httpStatus = 200, budget?: { total?: number; used?: number; completionAttempts?: number }): void {
    this.wallParkStatus = status;
    this.wallParkHttpStatus = httpStatus;
    this.wallParkBudget = budget;
  }

  /** Commit the first park, lose its reply, then answer the identical retry as already paused. */
  commitWallParkThenLoseFirstReply(): void {
    this.wallParkLoseFirstReply = true;
    this.wallParkCommitted = false;
  }

  /** PRD #1226 M4 (D5): set the completion-permit decision. `granted:true` is the issued permit;
   *  `granted:false` (with an optional `denyReason`) is the NON-TERMINAL denial (a 200 body the
   *  client does NOT throw on); `httpStatus` other than 200 models a transport/HTTP error the client
   *  DOES throw on. */
  setCompletionPermitResponse(
    granted: boolean,
    opts: { denyReason?: string; httpStatus?: number; failTimes?: number } = {},
  ): void {
    this.completionPermitGranted = granted;
    this.completionPermitDenyReason = opts.denyReason;
    this.completionPermitHttpStatus = opts.httpStatus ?? 200;
    this.completionPermitFailTimes = opts.failTimes;
  }

  /** Value-level: the unmet milestone ids the next completion-attempt replies carry. */
  setCompletionAttemptUnmet(ids: string[]): void {
    this.completionAttemptUnmet = [...ids];
  }

  /** Value-level: the `unmet` ids a denied permit reply carries (omitted when never set). */
  setCompletionPermitDenyUnmet(ids: string[]): void {
    this.completionPermitDenyUnmet = [...ids];
  }

  /** Value-level: the id a granted permit carries (default `permit-<runId>`). */
  setCompletionPermitId(id: string): void {
    this.completionPermitId = id;
  }

  /** Observe each /state report as it lands, so a test can react to a value the
   *  WORKER minted rather than one the test guessed. PRD #88 needs this: the answer
   *  to a clarification must name the question id the runner generated at the park,
   *  and that id is only knowable from the report itself. */
  onState(runId: string, fn: (body: StateRequest) => void): void {
    this.stateHooks.set(runId, fn);
  }

  setChatRuns(runs: WorkerRunListItem[]): void {
    this.chatRunsList = runs;
  }
  setChatRunDetail(id: string, detail: WorkerRunDetail): void {
    this.chatRunDetails.set(id, detail);
  }
  setChatMessages(id: string, msgs: WorkerRunMessage[]): void {
    this.chatMessagesByRun.set(id, msgs);
  }

  delayCodexResponses(ms: number): void {
    this.codexDelayMs = ms;
  }

  overrideNextCodexResponse(body: unknown): void {
    this.codexResponseOverride = body;
  }

  messages(runId: string): OutgoingMessage[] {
    return this.messagesByRun.get(runId) ?? [];
  }

  // --- routing -------------------------------------------------------------
  private async handle(
    req: http.IncomingMessage,
    res: http.ServerResponse,
  ): Promise<void> {
    if (req.headers.authorization !== `Bearer ${this.token}`) {
      this.unauthorized++;
      return send(res, 401, { error: "unauthorized" });
    }
    const url = new URL(req.url ?? "/", "http://fake");
    const p = url.pathname;
    const body = await readBody(req);
    // The checkpoint broker streams a Git pack, not JSON. This fake has no publisher:
    // preserve the ordinary missing-route answer instead of throwing on the PACK header.
    if (req.method === "POST" && /^\/api\/worker\/runs\/[^/]+\/publish$/.test(p))
      return send(res, this.checkpointPublishHttpStatus, {
        error: this.checkpointPublishHttpStatus === 404 ? "not found" : "checkpoint unavailable",
        path: p,
      });
    const json: Record<string, unknown> = body ? JSON.parse(body) : {};

    if (req.method === "POST" && p === "/api/worker/register") {
      const rec: RecordedRegister = {
        name: String(json.name),
        version: String(json.version),
        authorized: true,
      };
      // Only record the key when the worker actually sent one, so an old-style
      // {name,version} register stays byte-for-byte that shape (PRD #18).
      if (json.template !== undefined) rec.template = String(json.template);
      // Capabilities (PRD #83 Q1): recorded only when present, so a daemon-less worker's
      // register wire stays byte-identical. Mirrors the api's accept-and-ignore.
      if (json.capabilities !== undefined)
        rec.capabilities = (json.capabilities as unknown[]).map(String);
      // Protocol capabilities (PRD #1226 M1, D2): recorded only when present, so an old
      // image's register wire stays byte-identical. Mirrors the api's Filter-and-store.
      if (json.protocol_capabilities !== undefined)
        rec.protocol_capabilities = (json.protocol_capabilities as unknown[]).map(String);
      this.registers.push(rec);
      // PRD #1392 M2 (D7): the api advertises its protocol features here. Omit the field unless a
      // test configured one, so an unconfigured register wire stays byte-identical to an older api.
      this.registeredWorkerId = randomUUID();
      const registerBody: Record<string, unknown> = { worker_id: this.registeredWorkerId };
      if (this.memoryRegisterNonce) {
        this.memoryWorkerId = registerBody.worker_id as string;
        registerBody.register_nonce = this.memoryRegisterNonce;
      }
      if (this.registerProtocolFeatures !== undefined)
        registerBody.protocol_features = this.registerProtocolFeatures;
      if (this.registerNonce !== undefined) registerBody.register_nonce = this.registerNonce;
      return send(res, 200, registerBody);
    }
    if (req.method === "POST" && p === "/api/worker/heartbeat") {
      this.heartbeats++;
      this.heartbeatBodies.push(json);
      return send(res, 200, {});
    }
    if (req.method === "POST" && p === "/api/worker/runs/claim") {
      const claim = this.claimQueue.shift();
      if (!claim) return sendEmpty(res, 204);
      this.claimsServed++;
      this.registerClaim(claim);
      return send(res, 200, claim);
    }

    const evalWallMatch = /^\/api\/worker\/runs\/([^/]+)\/eval-wall$/.exec(p);
    if ((req.method === "GET" || req.method === "POST") && evalWallMatch)
      return this.evalWallRoute(req.method, evalWallMatch[1] as string, url, json, res);

    const codexMatch = /^\/api\/worker\/runs\/([^/]+)\/codex\/(release|refresh)$/.exec(p);
    if (req.method === "POST" && codexMatch) {
      const runId = codexMatch[1] as string;
      const operation = codexMatch[2] as "release" | "refresh";
      this.codexRequests.push({ runId, operation, body: json });
      if (this.codexDelayMs > 0) {
        await new Promise<void>((resolve) => setTimeout(resolve, this.codexDelayMs));
      }
      if (this.codexResponseOverride !== undefined) {
        const override = this.codexResponseOverride;
        this.codexResponseOverride = undefined;
        return send(res, 200, override);
      }
      const releaseReply = (operation === "release" ? this.codexReleaseSequences : this.codexRefreshSequences).get(runId)?.shift();
      if (releaseReply) {
        if (releaseReply.drop) {
          res.writeHead(releaseReply.status, { "Content-Type": "application/json", "Content-Length": "1000" });
          res.flushHeaders();
          res.write("{");
          setImmediate(() => res.destroy());
          return;
        }
        return send(res, releaseReply.status, releaseReply.body ?? {});
      }
      if (operation === "release" && (runId === "api-key" || this.codexAuthModes.get(runId) === "api_key")) {
        return send(res, 200, { auth_mode: "api_key", access_token: "api-key-access" });
      }
      const observed = json.observed_generation;
      if (
        operation === "refresh"
        && (typeof observed !== "number" || !Number.isSafeInteger(observed) || observed < 0)
      ) {
        return send(res, 400, { error: "invalid observed_generation" });
      }
      let generation = 3;
      if (operation === "refresh") generation = observed as number + 1;
      return send(res, 200, {
        auth_mode: "subscription",
        access_token: "subscription-access",
        generation,
        chatgpt_account_id: "verified-account",
        chatgpt_plan_type: null,
        ...(operation === "refresh" ? { outcome: "advanced" } : {}),
      });
    }

    // Chat read surface (PRD #39 M3), user-scoped server-side. Records query params
    // and proposal bodies for assertions.
    if (req.method === "GET" && p === "/api/worker/chat/runs") {
      this.chatListLimits.push(url.searchParams.get("limit"));
      return send(res, 200, { runs: this.chatRunsList });
    }
    const chatMsgs = /^\/api\/worker\/chat\/runs\/([^/]+)\/messages$/.exec(p);
    if (req.method === "GET" && chatMsgs) {
      const id = chatMsgs[1] as string;
      this.chatMessageQueries.push({
        runId: id,
        after: url.searchParams.get("after"),
        limit: url.searchParams.get("limit"),
      });
      return send(res, 200, { messages: this.chatMessagesByRun.get(id) ?? [] });
    }
    const chatDetail = /^\/api\/worker\/chat\/runs\/([^/]+)$/.exec(p);
    if (req.method === "GET" && chatDetail) {
      const detail = this.chatRunDetails.get(chatDetail[1] as string);
      if (!detail) return send(res, 404, { error: "run not found" });
      return send(res, 200, { run: detail });
    }
    const propMatch = /^\/api\/worker\/runs\/([^/]+)\/proposals$/.exec(p);
    if (req.method === "POST" && propMatch) {
      const runId = propMatch[1] as string;
      this.proposalRequests.push({ runId, body: json });
      const labels = Array.isArray(json.labels)
        ? (json.labels as string[])
        : [];
      return send(res, 201, {
        proposal: {
          id: "prop-1",
          run_id: runId,
          title: String(json.title ?? ""),
          description: String(json.description ?? ""),
          labels,
          status: "pending",
          created_at: "2026-07-10T00:00:00Z",
        },
      });
    }

    // Issue #1800: POST /inputs/included stamps the follow_up rows a prompt really carried. Fenced on
    // the claim generation only; rows not yet ACKed, not follow_up, or already included are skipped.
    const includedMatch = /^\/api\/worker\/runs\/([^/]+)\/inputs\/included$/.exec(p);
    if (req.method === "POST" && includedMatch) {
      const runId = includedMatch[1]!;
      const ids = json.ids as number[];
      const generation = json.claim_generation as number;
      this.inclusionCalls.push({ runId, ids: [...ids], generation });
      if (this.inclusionRouteMissing) return send(res, 404, { error: "not found" });
      if (this.inclusionNotOwned) return send(res, 404, { error: "run not found", reason: "stale" });
      const failing = this.failingInclusions;
      if (failing && failing.times > 0) {
        failing.times--;
        return send(res, failing.status, { error: "fake: inclusion failure" });
      }
      const current = this.receiptGeneration.get(runId);
      if (current !== undefined && generation !== current)
        return send(res, 200, { inputs: [], active: false, reason: "stale" });
      const rows = this.inputsByRun.get(runId) ?? [];
      const acked = this.ackedByRun.get(runId) ?? new Set<number>();
      const included = this.includedByRun.get(runId) ?? new Set<number>();
      const stamped = rows.filter((row) => ids.includes(row.id) && row.kind === "follow_up" && acked.has(row.id) && !included.has(row.id));
      for (const row of stamped) included.add(row.id);
      this.includedByRun.set(runId, included);
      return send(res, 200, { inputs: stamped.map((row) => ({ id: row.id, kind: row.kind })), active: true });
    }

    const receiptMatch = /^\/api\/worker\/runs\/([^/]+)\/inputs\/(ack|applied|discarded)$/.exec(p);
    if (req.method === "POST" && receiptMatch) {
      const runId = receiptMatch[1]!;
      const kind = receiptMatch[2] as ReceiptKind;
      const ids = json.ids as number[];
      const generation = json.claim_generation as number;
      this.inputReceiptCalls.push({ runId, kind, ids: [...ids], generation });
      this.timeline.push({ type: "receipt_call", runId, kind, ids: [...(Array.isArray(ids) ? ids : [])], generation });
      const hold = this.receiptHolds.get(kind)?.shift();
      if (hold) await hold;
      const sendReceipt = (status: number, payload: unknown): void => {
        this.timeline.push({ type: "receipt_reply", runId, kind, ids: [...(Array.isArray(ids) ? ids : [])], httpStatus: status });
        send(res, status, payload);
      };
      // Issue #1604: an api that predates POST /inputs/discarded answers an untyped 404 (no route).
      if (kind === "discarded" && this.discardRouteMissing) return sendReceipt(404, { error: "not found" });
      // A run whose claim generation the test never set (it ran a claim without enqueueClaim)
      // accepts any generation, as that claim is the only one, unless the test asked for strict
      // generations: then an unset one is a fixture error, so a fencing regression cannot hide.
      const current = this.receiptGeneration.get(runId);
      if (current === undefined && this.strictReceiptGenerations)
        return sendReceipt(500, { error: `fake: no claim generation set for run ${runId}` });
      const active = current === undefined || generation === current;
      // The claim's inactive reason, as the server names it (switch_pending | released | stale).
      const reason = active ? undefined : (this.receiptFenceReason.get(runId) ?? "stale");
      const rows = this.inputsByRun.get(runId) ?? [];
      // Issue #1604 (D6): while a switch is pending, the server still accepts APPLIED for the claim's
      // OWN ACKed revise_plan rows (the revision was persisted before the release); anything else
      // is refused switch_pending.
      const ackGens = this.ackGenerationByRun.get(runId);
      const ownReviseOnly =
        active && Array.isArray(ids) && ids.length > 0 &&
        ids.every((id) => rows.some((row) => row.id === id && row.kind === "revise_plan") && ackGens?.get(id) === generation);
      // The in-place-negotiated server (inPlaceInputDrain) accepts the ACK of what it drained, but still refuses APPLIED
      // while the stamp is pending: an applied row leaves replay, so it waits until the switch has settled in place.
      if (kind === "applied" && this.switchPendingRuns.has(runId) && !ownReviseOnly)
        return sendReceipt(409, { error: "input receipt conflicts with claim", reason: "switch_pending" });
      const delay = this.delayedReceipts.get(kind) ?? 0;
      if (delay > 0) await new Promise((r) => setTimeout(r, delay));
      const limited = this.failingReceiptsRemaining.get(kind);
      if (limited && limited.times > 0) {
        limited.times--;
        return sendReceipt(limited.status, { error: "fake: receipt failure" });
      }
      const failing = this.failingReceipts.get(kind);
      if (failing !== undefined)
        return sendReceipt(failing, { error: "fake: receipt failure", reason: this.failingReceiptReasons.get(kind) });
      const acked = this.ackedByRun.get(runId) ?? new Set<number>();
      const applied = this.appliedByRun.get(runId) ?? new Set<number>();
      if (!Array.isArray(ids) || ids.length === 0 || ids.some((id) => !rows.some((row) => row.id === id)))
        return sendReceipt(400, { error: "invalid input ids" });
      // Issue #1604: the discarded route settles approve_plan rows only; any other kind is a 400.
      if (kind === "discarded" && ids.some((id) => rows.find((row) => row.id === id)?.kind !== "approve_plan"))
        return sendReceipt(400, { error: "only approve_plan inputs can be discarded" });
      if (kind === "ack" && !active && ids.some((id) => !acked.has(id)))
        return sendReceipt(409, { error: "inactive claim", reason });
      // Like the server: a retried applied for rows already applied succeeds even after the
      // claim was fenced; an unapplied row needs the active claim.
      if (kind !== "ack" && ids.some((id) => !acked.has(id) || (!active && !applied.has(id))))
        return sendReceipt(409, { error: "inactive or unacked", reason: reason ?? "" });
      if (kind === "ack") {
        for (const id of ids) acked.add(id);
        this.ackedByRun.set(runId, acked);
        if (active) {
          const gens = this.ackGenerationByRun.get(runId) ?? new Map<number, number>();
          for (const id of ids) if (!gens.has(id) || !applied.has(id)) gens.set(id, generation);
          this.ackGenerationByRun.set(runId, gens);
        }
        if (this.switchAfterAck.delete(runId)) this.switchPendingRuns.add(runId);
        // GET /follow-ups returns RECEIVED follow-ups, applied or not (ListConsumedFollowUpInputsForRun).
        const consumed = this.consumedFollowUpsByRun.get(runId) ?? [];
        for (const row of rows.filter((row) => ids.includes(row.id) && row.kind === "follow_up"))
          if (!consumed.some((old) => old.id === row.id)) consumed.push(row);
        consumed.sort((a, b) => a.id - b.id);
        this.consumedFollowUpsByRun.set(runId, consumed);
      } else {
        // Issue #1604: a discarded approve is applied with disposition 'superseded' (idempotent: a
        // row a gate took and applied keeps its human-approval disposition).
        if (kind === "discarded") {
          const discarded = this.discardedByRun.get(runId) ?? new Set<number>();
          for (const id of ids) if (!applied.has(id)) discarded.add(id);
          this.discardedByRun.set(runId, discarded);
        }
        for (const id of ids) applied.add(id);
        this.appliedByRun.set(runId, applied);
      }
      const remaining = this.lostReceiptReplies.get(kind) ?? 0;
      if (remaining > 0) {
        this.lostReceiptReplies.set(kind, remaining - 1);
        this.timeline.push({ type: "receipt_reply", runId, kind, ids: [...ids], httpStatus: 0 });
        res.destroy();
        return;
      }
      this.inputReceiptReplies.push({ runId, kind });
      return sendReceipt(200, { inputs: rows.filter((row) => ids.includes(row.id)).sort((a, b) => a.id - b.id), active, reason });
    }

    if (req.method === "POST" && /^\/api\/worker\/runs\/[^/]+\/usage$/.test(p) && this.usageHandler) {
      this.usageRequests.push(json);
      const answer = this.usageHandler();
      return send(res, answer.status, answer.body);
    }

    const latestMatch = /^\/api\/worker\/runs\/([^/]+)\/cross-checks\/plan\/latest$/.exec(p);
    if (req.method === "GET" && latestMatch) {
      const request = { runId: latestMatch[1]!, generation: Number(url.searchParams.get("claim_generation")) };
      this.crossCheckLatestRequests.push(request);
      const answer = this.crossCheckLatestHandler ? await this.crossCheckLatestHandler(request) :
        { status: 200, body: { result: "no_row", round: 0, candidate_generation: 0,
          automatic_revision_limit: 0, automatic_rounds_enabled: false, next_round: 1,
          next_round_eligible: true, fallback_reason: "" } };
      return send(res, answer.status, answer.body);
    }
    const crossCheckMatch = /^\/api\/worker\/runs\/([^/]+)\/cross-checks(?:\/plan\/[1-5])?$/.exec(p);
    if (crossCheckMatch && this.crossCheckHandler) {
      const request = { runId: crossCheckMatch[1]!, method: req.method ?? "", body: json };
      this.crossCheckRequests.push(request);
      const reply = (status: number, body: unknown, drop = false): void => {
        this.crossCheckReplies.push({ ...request, status, dropped: drop,
          acceptedCandidate: request.method === "POST" && status === 200 &&
            (body as { result?: string } | null)?.result === "candidate" });
        if (drop) res.destroy();
        else {
          const snapshot = body as { result?: string; candidate?: Record<string, unknown>;
            candidate_digest?: string; round?: number; deadline_at?: string } | null;
          if (status === 200 && (request.method === "POST" || request.method === "GET") &&
              snapshot?.result === "candidate" && snapshot.candidate?.candidate_identity_version === "semantic_v1" &&
              (snapshot.candidate.stage === undefined || snapshot.candidate.stage === "plan")) {
            try {
              decodeCrossCheckClaim({ ...snapshot.candidate, stage: "plan", lead_run_id: request.runId,
                candidate_digest: snapshot.candidate_digest, round: snapshot.round, deadline_at: snapshot.deadline_at });
              res.setHeader("X-Uzi-Candidate-Identity-Version", "semantic_v1");
            } catch {
              // Leave malformed fixtures unmarked so the HTTP client rejects them.
            }
          }
          send(res, status, body);
        }
      };
      if (request.method === "POST" && this.checkedFencedRuns.has(request.runId))
        return reply(409, { reason: "cross_check_refused" });
      if (request.method === "GET" && this.holdCrossCheckStatusUntilAbort?.(request.runId)) {
        await new Promise<void>((resolve) => res.once("close", resolve));
        this.abortedHeldCrossCheckStatuses++;
        return;
      }
      const answer = await this.crossCheckHandler(request);
      // A request held across the applied forced gate is fenced under that same row lock.
      if (request.method === "POST" && this.checkedFencedRuns.has(request.runId))
        return reply(409, { reason: "cross_check_refused" });
      return reply(answer.status, answer.body, answer.drop);
    }

    const applyMatch = /^\/api\/worker\/runs\/([^/]+)\/credential-switch\/apply$/.exec(p);
    if (req.method === "POST" && applyMatch) return this.handleApply(res, applyMatch[1] as string, json);

    const runMatch =
      /^\/api\/worker\/runs\/([^/]+)\/(messages|state|inputs)$/.exec(p);
    if (runMatch) {
      const runId = runMatch[1] as string;
      const kind = runMatch[2] as string;
      if (req.method === "POST" && kind === "messages") {
        if (this.holdMessagesUntilAbort?.(runId, json)) {
          await new Promise<void>((resolve) => res.once("close", resolve));
          this.abortedHeldMessages++;
          return;
        }
        const delayMs = this.delayMessagesMs?.(runId, json) ?? 0;
        if (delayMs > 0) {
          this.delayedMessages++;
          await new Promise<void>((resolve) => setTimeout(resolve, delayMs));
        }
        return this.handleMessages(res, runId, json);
      }
      if (req.method === "POST" && kind === "state")
        return this.handleState(res, runId, json);
      if (req.method === "GET" && kind === "inputs") {
        this.inputGets.set(runId, (this.inputGets.get(runId) ?? 0) + 1);
        const sendInputs = (status: number, body: unknown): void => {
          this.inputGetSendAttempts.set(runId, (this.inputGetSendAttempts.get(runId) ?? 0) + 1);
          send(res, status, body);
        };
        const hold = this.inputGetHolds.get(runId);
        if (hold && (this.inputGets.get(runId) ?? 0) > hold.after) {
          this.inputGetHolds.delete(runId);
          hold.enter();
          await hold.released;
        }
        // Issue #1604: delivery-failure injection (delay, transient status, raw body), consumed per read.
        const delay = this.inputGetDelays.get(runId);
        if (delay && delay.times > 0 && (this.inputGets.get(runId) ?? 0) > delay.after) {
          delay.times--;
          await new Promise((r) => setTimeout(r, delay.ms));
        }
        const failure = this.inputGetFailures.get(runId);
        if (failure && failure.times > 0) {
          failure.times--;
          return sendInputs(failure.status, { error: "fake: input GET failure" });
        }
        const raw = this.inputGetRaw.get(runId);
        if (raw && raw.times > 0) {
          raw.times--;
          return sendInputs(200, raw.body);
        }
        // Issue #5068: a cancelled run's /inputs reply names the terminal and (beside it) its provenance.
        const terminal = this.terminalCancelledInputs.get(runId);
        if (terminal) return sendInputs(200, {
          inputs: [], receipts: true, terminal_cancelled: { run_id: runId, generation: terminal.generation },
          ...(terminal.outcome !== undefined ? { terminal_outcome: terminal.outcome } : {}),
        });
        const rows = this.inputsByRun.get(runId) ?? [];
        const applied = this.appliedByRun.get(runId) ?? new Set<number>();
        const switchPending = this.switchPendingRuns.has(runId);
        const pending = (switchPending && !this.inPlaceInputDrain
          ? []
          : rows.filter((row) => !applied.has(row.id)).sort((a, b) => a.id - b.id)
        ).slice(0, this.inputPageSize ?? Infinity);
        if (this.legacyConsumeOnRead) {
          // An older api pod: consume on read (mark applied now) and send no receipt marker.
          for (const row of pending) applied.add(row.id);
          this.appliedByRun.set(runId, applied);
          return sendInputs(200, { inputs: pending });
        }
        const signal = switchPending ? this.switchSignalGeneration.get(runId) : this.foreignSwitchSignal.get(runId);
        return sendInputs(200, {
          inputs: pending,
          receipts: true,
          ...(signal !== undefined ? { credential_switch: { generation: signal, ...(switchPending && this.switchOpIds.has(runId) ? { op_id: this.switchOpIds.get(runId) } : {}) } } : {}),
          ...(this.nowSummary.has(runId) ? { now_summary: this.nowSummary.get(runId) } : {}),
        });
      }
    }

    // Issue #1660: the read-only rehydrate of a run's already-consumed follow-ups.
    const followUpsMatch = /^\/api\/worker\/runs\/([^/]+)\/follow-ups$/.exec(p);
    if (req.method === "GET" && followUpsMatch) {
      const runId = followUpsMatch[1] as string;
      this.followUpReads.set(runId, (this.followUpReads.get(runId) ?? 0) + 1);
      const queue = this.followUpsOverride.get(runId);
      if (queue && queue.length > 0) {
        const next = queue.length > 1 ? queue.shift()! : queue[0]!;
        return send(res, next.status, next.body);
      }
      const consumed = this.consumedFollowUpsByRun.get(runId) ?? [];
      if (!this.inclusionTracking) return send(res, 200, { inputs: consumed });
      const included = this.includedByRun.get(runId) ?? new Set<number>();
      return send(res, 200, {
        inputs: consumed.map((row) => ({
          ...row,
          inclusion_reported: true,
          ...(included.has(row.id) ? { included_at: "2026-10-01T00:00:00Z" } : {}),
        })),
      });
    }

    const pauseRunMatch = /^\/api\/worker\/runs\/([^/]+)\/pause$/.exec(p);
    if (req.method === "POST" && pauseRunMatch && this.parkRunGeneration !== undefined) {
      const runId = pauseRunMatch[1]!;
      this.workerPauseRequests.push({ runId, generation: json.claim_generation });
      return send(res, json.claim_generation === this.parkRunGeneration && !this.workerPauseRefused ? 200 : 409, {
        applied: json.claim_generation === this.parkRunGeneration && !this.workerPauseRefused,
        ...(this.workerPauseReason ? { reason: this.workerPauseReason } : {}),
        run: { status: "running", hold_reason: null },
        ...(json.claim_generation !== this.parkRunGeneration ? { disposition: "stale_claim" } : {}),
      });
    }
    // issue #559 M3: the read-only ownership probe. Not part of the runMatch
    // alternation above (it is a GET-only read of a distinct segment), so it is
    // routed here. No override ⇒ 200 {status:"running"} (still ours, keep going).
    // PRD 4416 M2: the run-env redact maintenance read; a run holding no secret variables answers protected:false.
    if (req.method === "GET" && /^\/api\/worker\/runs\/[^/]+\/run-env-redact$/.test(p)) return send(res, 200, { protected: false });
    // Issue #4158 (opt-in, modelRetainedHandoff): the maintenance writes a custody fence must keep off the wire. Each is
    // recorded; a release answers an exact-generation release, and `releaseCommitsReset` models a release that committed
    // server-side by resetting the run's row to `queued` (the uncharged reset an already-sent lower-generation leg causes).
    const custodyWrite = /^\/api\/worker\/runs\/([^/]+)\/(archives\/release|recovery-holds\/([^/]+)\/(settle|settle-live))$/.exec(p);
    if (req.method === "POST" && custodyWrite && this.modelRetainedHandoff) {
      const runId = custodyWrite[1]!;
      const kind = custodyWrite[2] === "archives/release" ? "release" : custodyWrite[4] === "settle" ? "settle" : "settle-live";
      this.custodyRequests.push({ runId, kind, body: structuredClone(json) });
      if (kind === "release") {
        if (this.releaseCommitsReset) this.setOwnershipStatus(runId, "queued", this.ownershipByRun.get(runId)?.generation);
        return send(res, 200, { run_id: runId, released: true, holds_released: 1, retained: false, generation: json.generation });
      }
      return send(res, 200, { run_id: runId, hold_id: custodyWrite[3], outcome: "retained", reason: "not_eligible" });
    }
    const holdsMatch = /^\/api\/worker\/runs\/([^/]+)\/recovery-holds$/.exec(p);
    if (req.method === "GET" && holdsMatch && this.guardedHolds.has(holdsMatch[1] as string)) {
      const runId = holdsMatch[1] as string;
      const hold = this.guardedHolds.get(runId)!;
      const wanted = new URL(req.url ?? "", "http://fake.invalid").searchParams.get("generation");
      this.holdReads.push({ runId, ...(wanted === null ? {} : { generation: Number(wanted) }) });
      const status = this.ownershipByRun.get(runId)?.status ?? this.rowStatusByRun.get(runId) ?? "claimed";
      if (wanted === null) {
        if (hold.failList !== undefined && hold.failList > 0) { hold.failList--; return send(res, 500, { error: "injected hold inventory failure" }); }
        return send(res, 200, { run_id: runId, holds: hold.listing ?? [{
          hold_id: hold.holdId, generation: hold.generation, inventory_guarded: true, has_available_capture: false }] });
      }
      if (hold.failExact !== undefined && hold.failExact > 0) { hold.failExact--; return send(res, 500, { error: "injected exact hold failure" }); }
      if (hold.undefinedExact === true) return send(res, 200, { run_id: runId });
      return send(res, 200, { run_id: runId, exact_hold: {
        run_id: runId, hold_id: hold.holdId, generation: hold.generation, repo_id: hold.repoId,
        original_worker_id: this.registeredWorkerId, original_worker_identity: "fake-worker-identity",
        live_worker_id: this.registeredWorkerId, live_run_id: runId, inventory_guarded: true, state: "open",
        run_status: status, current_claim_generation: hold.generation, claim_released: false, ...hold.exact } });
    }
    const ownMatch = /^\/api\/worker\/runs\/([^/]+)\/ownership$/.exec(p);
    if (req.method === "GET" && ownMatch) {
      const runId = ownMatch[1] as string;
      this.ownershipRequests.push(runId);
      const wire = this.ownershipWire.get(runId);
      if (wire) return wire(res);
      if (this.committedHoldOwnership.has(runId))
        return send(res, 200, this.committedHoldOwnership.get(runId));
      if (this.parkRunOwnership) return send(res, 200, this.parkRunOwnership);
      const o = this.ownershipByRun.get(runId);
      const cr = this.cancellationRequested.has(runId) ? { cancellation_requested: this.cancellationRequested.get(runId) }
        : this.deriveCancellationRequested ? {
          cancellation_requested: this.cancelStillPending(runId),
          // The server names the claim the answer is about; a probe only trusts a positive one.
          claim_generation: o?.generation ?? this.receiptGeneration.get(runId), claim_released: false,
        } : {};
      // Issue #5068: the ownership probe's `plan_expired`, true once an expiry applied.
      const pe = this.planExpiryOutcomes.has(runId) ? { plan_expired: true } : {};
      if (this.planRevisionRetries && (!o || o.httpStatus === 200)) return send(res, 200, {
        status: o?.status ?? this.lastRecordedStatus.get(runId) ?? "running",
        claim_generation: o?.generation ?? this.receiptGeneration.get(runId),
        gate_revision: this.gateByRun.get(runId)?.revision ?? 0,
        claim_released: false,
        ...cr,
        ...pe,
      });
      if (!o) return send(res, 200, { status: this.planExpiryOutcomes.has(runId) ? "cancelled" : "running", ...cr, ...pe });
      if (o.httpStatus !== 200)
        return send(res, o.httpStatus, { error: "run not found for this worker" });
      // PRD #1391 Run B M4: claim_generation is additive on the probe body; include it only when the
      // test set one, so the default (issue #559) shape stays {status} for unrelated tests.
      const body: Record<string, unknown> = { status: o.status ?? "running" };
      if (o.generation !== undefined) body.claim_generation = o.generation;
      if (o.inventoryGuarded !== undefined) body.inventory_guarded = o.inventoryGuarded;
      if (o.holdReason !== undefined) body.hold_reason = o.holdReason;
      if (this.modelRetainedHandoff) {
        // The modelled api always sends these on the probe (handler/worker_protocol.go).
        const gate = this.gateByRun.get(runId);
        Object.assign(body, {
          claim_released: false, inventory_guarded: o.inventoryGuarded ?? true, hold_reason: o.holdReason ?? null,
          gate_revision: gate !== undefined && gate.revision > 0 ? gate.revision : this.presentedSeedByRun.get(runId)?.revision ?? 0,
          ...this.handoffOwnership.get(runId),
        });
      }
      Object.assign(body, cr, pe);
      return send(res, 200, body);
    }

    // issue #1319: the owner-scoped orphan-classification read. The `owner` query param is
    // the OWNER run id; the path segment is the CLAIMANT (authz anchor, trusted by the fake).
    const orphanMatch = /^\/api\/worker\/runs\/([^/]+)\/orphan-classification$/.exec(p);
    if (req.method === "GET" && orphanMatch) {
      const owner = url.searchParams.get("owner");
      const o = owner ? this.orphanByRun.get(owner) : undefined;
      // No override, an explicit 404, or a missing owner param => 404 (fail closed).
      if (!o || o.httpStatus === 404) return send(res, 404, { error: "run not found for this worker" });
      if (o.httpStatus !== 200 || !o.identity) return send(res, o.httpStatus, { error: "injected orphan failure" });
      return send(res, 200, o.identity);
    }

    // issue #4628: the destination worker's fresh resume routes. Every call is recorded; `freshResume` scripts the answers.
    const freshMatch = /^\/api\/worker\/runs\/([^/]+)\/fresh-resume\/([^/]+)\/(bundle|abandon|seeded|state)$/.exec(p);
    if (freshMatch) {
      const route = freshMatch[3] as "bundle" | "abandon" | "seeded" | "state";
      const record = { route, runId: freshMatch[1]!, frid: freshMatch[2]!, body: json, query: Object.fromEntries(url.searchParams) };
      this.freshResumeCalls.push(record);
      const scripted = this.freshResume;
      if (route === "abandon") return send(res, scripted.abandonStatus ?? 200, scripted.abandonStatus && scripted.abandonStatus >= 400
        ? { error: "refused", reason: "fresh_resume_not_claimed" } : { id: record.frid, state: "refused" });
      if (route === "seeded") {
        if (scripted.seededRefusal) return send(res, 409, { error: "refused", reason: scripted.seededRefusal });
        return send(res, 200, { state: "seeded", seeded_at: "2026-01-01T00:00:00Z", destination_attempt_id: record.body.attempt_id ?? null,
          seeded_generation: record.body.claim_generation ?? null, current_authority: scripted.authority !== false });
      }
      if (route === "state") {
        const answer = scripted.state?.(record.frid, record.query);
        if (answer) return send(res, answer.status, answer.body);
        return send(res, 404, { error: "fresh resume transfer not found", reason: "fresh_resume_not_found" });
      }
      res.writeHead(200, { "Content-Type": "application/octet-stream" });
      res.end(scripted.bundle ?? Buffer.alloc(0));
      return;
    }

    const publicationIntentMatch = /^\/api\/worker\/runs\/([^/]+)\/publication-intent$/.exec(p);
    if (req.method === "POST" && publicationIntentMatch) {
      const request = { runId: publicationIntentMatch[1]!, body: json };
      this.publicationIntentRequests.push(request);
      const reply = await this.publicationIntentWire?.(request);
      if (reply === "drop") {
        res.destroy();
        return;
      }
      if (!reply) return send(res, 404, { error: "not found" });
      return send(res, reply.status, reply.body ?? {});
    }

    const publicationContextMatch = /^\/api\/worker\/runs\/([^/]+)\/publication-context$/.exec(p);
    if (req.method === "POST" && publicationContextMatch) {
      const request = { runId: publicationContextMatch[1]!, body: json };
      this.publicationContextRequests.push(request);
      const reply = await this.publicationContextWire?.(request);
      if (!reply) return send(res, 503, { error: "publication context unavailable" });
      if (reply.rawBody !== undefined) {
        res.writeHead(reply.status, { "Content-Type": "application/json" });
        res.end(reply.rawBody);
        return;
      }
      return send(res, reply.status, reply.body);
    }

    const interruptedMatch = /^\/api\/worker\/runs\/([^/]+)\/interrupted-calls$/.exec(p);
    if (req.method === "GET" && interruptedMatch) {
      this.interruptedCallsGets.push({
        runId: interruptedMatch[1]!, generation: url.searchParams.get("claim_generation"),
        nonce: req.headers["x-worker-register-nonce"] as string | undefined,
      });
      const response = this.interruptedCallsResponse;
      return send(res, response?.status ?? 404, response?.body ?? {});
    }

    // Issue #2083: the decisions-memo routes.
    const decisionsMatch = /^\/api\/worker\/runs\/([^/]+)\/decisions-memo$/.exec(p);
    if (decisionsMatch) {
      const runId = decisionsMatch[1] as string;
      if (req.method === "GET") {
        this.decisionsMemoGets.push({ runId, claimGeneration: url.searchParams.get("claim_generation") });
        const g = this.decisionsMemo.get;
        if (!g) return send(res, 404, { error: "not found" });
        return send(res, g.status, g.body);
      }
      if (req.method === "POST") {
        this.decisionsMemoPosts.push({ runId, body: json as { claim_generation?: number; body?: string } });
        if (this.decisionsMemo.postStatus === 204) return sendEmpty(res, 204);
        return send(res, this.decisionsMemo.postStatus, { error: "decisions_memo_rejected" });
      }
    }

    // PRD #3244: the lead-config route.
    const leadConfigMatch = /^\/api\/worker\/runs\/([^/]+)\/lead-config$/.exec(p);
    if (leadConfigMatch && req.method === "POST") {
      this.leadConfigPosts.push({ runId: leadConfigMatch[1] as string, body: json as Record<string, unknown> });
      const answer = this.leadConfig.queue.shift() ?? this.leadConfig.fallback;
      if (answer.status === 204) return sendEmpty(res, 204);
      return send(res, answer.status, answer.reason ? { error: "fake lead-config refusal", reason: answer.reason } : {});
    }

    // Issue #3251: the Codex catalog default route.
    const catalogDefaultMatch = /^\/api\/worker\/runs\/([^/]+)\/codex-catalog-default$/.exec(p);
    if (catalogDefaultMatch && req.method === "POST") {
      this.codexCatalogDefaultPosts.push({ runId: catalogDefaultMatch[1] as string, body: json as Record<string, unknown> });
      if (this.codexCatalogDefault.status === 204) return sendEmpty(res, 204);
      return send(res, this.codexCatalogDefault.status, { error: "fake codex-catalog-default refusal" });
    }

    // PRD #1798 M6: the pr-description routes, answered by an in-memory model when a test installs
    // one (prDescription); without one they fall through to the 404 below, like an older api.
    const prDescMatch = /^\/api\/worker\/runs\/([^/]+)\/pr-description\/(stage|bind|lookup|ack)$/.exec(p);
    if (req.method === "POST" && prDescMatch && this.prDescription) {
      const out = this.prDescription.handle(prDescMatch[2] as PrDescOp, prDescMatch[1] as string, json);
      return send(res, out.status, out.body);
    }

    // PRD #1226 M4 (D5): the completion-permit endpoint. Records the request and answers the
    // configured decision. A non-200 httpStatus models a transport/HTTP error (the client throws);
    // otherwise {granted} rides a 200, with deny_reason on a denial.
    const attemptMatch = /^\/api\/worker\/runs\/([^/]+)\/completion\/attempt$/.exec(p);
    if (req.method === "POST" && attemptMatch) {
      const runId = attemptMatch[1]!;
      this.completionAttemptRequests.push(json);
      if (this.completionAttemptRequests.length <= this.completionAttemptFailTimes && this.completionAttemptHttpStatus !== 200)
        return send(res, this.completionAttemptHttpStatus, { error: this.completionAttemptHttpStatus === 409 ? "run is not in a live claimed state for this worker" : "injected attempt failure" });
      const count = (this.admittedAttempts.get(runId) ?? this.publicationState.get(runId)?.attempts ?? 0) + 1;
      const reply = this.completionAttemptWire?.(json) ?? { unmet: this.completionAttemptUnmet, attempt_count: count };
      this.admittedAttempts.set(runId, count);
      const state = this.publicationState.get(runId);
      if (state) state.attempts = count;
      if (this.completionAttemptDropReplies > 0) {
        this.completionAttemptDropReplies--;
        res.destroy();
        return;
      }
      return send(res, 200, reply);
    }

    const permitMatch = /^\/api\/worker\/runs\/([^/]+)\/completion\/permit$/.exec(p);
    if (req.method === "POST" && permitMatch) {
      const runId = permitMatch[1] as string;
      this.completionPermitRequests.push({ runId, body: json });
      const failing =
        this.completionPermitFailTimes === undefined ||
        this.completionPermitRequests.length <= this.completionPermitFailTimes;
      if (this.completionPermitHttpStatus !== 200 && failing) {
        return send(res, this.completionPermitHttpStatus, { error: "injected permit failure" });
      }
      if (this.completionPermitWire) return send(res, 200, this.completionPermitWire(json));
      const body: Record<string, unknown> = { granted: this.completionPermitGranted };
      if (this.completionPermitGranted) body.permit = {
        id: this.completionPermitId ?? `permit-${runId}`, contract_revision: json.contract_revision,
        branch: json.branch, head: json.head, issued_at: "2026-10-17T00:00:00Z", finding_ids: [],
        ...(this.completionPermitScope !== undefined ? { completion_scope: this.completionPermitScope } : {}),
      };
      if (!this.completionPermitGranted && this.completionPermitDenyReason !== undefined) {
        body["deny_reason"] = this.completionPermitDenyReason;
      }
      if (!this.completionPermitGranted && this.completionPermitDenyUnmet !== undefined) {
        body["unmet"] = this.completionPermitDenyUnmet;
      }
      return send(res, 200, body);
    }

    // PRD #1226 M4 (D6): the completion-hold endpoint. Records the request and answers the
    // configured {run:{status}} at the configured HTTP status (200 landed / 409 refused).
    const holdMatch = /^\/api\/worker\/runs\/([^/]+)\/completion\/hold$/.exec(p);
    if (req.method === "POST" && holdMatch) {
      const runId = holdMatch[1] as string;
      this.completionHoldRequests.push({ runId, body: json });
      if (this.admittedAttempts.has(runId) && this.admittedAttempts.get(runId)! < 1)
        return send(res, 409, { run: { id: runId, status: "running" } });
      const wire = this.completionHoldWire.get(runId);
      if (wire) return wire(res);
      return send(res, this.completionHoldHttpStatus, {
        run: { id: runId, status: this.completionHoldStatus },
      });
    }

    // Iteration parks use a flat, generation-bound disposition. A lost reply leaves
    // the committed ownership visible and the duplicate request gets its original ACK.
    const iterationParkMatch = /^\/api\/worker\/runs\/([^/]+)\/iteration-park$/.exec(p);
    if (req.method === "POST" && iterationParkMatch) {
      const runId = iterationParkMatch[1] as string;
      this.iterationParkRequests.push({ runId, body: json });
      const key = `${runId}:${String(json.claim_generation)}`;
      const committed = this.iterationParkCommits.get(key);
      if (committed) return send(res, 200, committed);
      const ack: Record<string, unknown> = {
        claim_generation: json.claim_generation,
        ...(this.iterationParkResponse?.body ?? {
          applied: true, status: "paused", hold_reason: "iteration_budget_exhausted",
        }),
      };
      if ((this.iterationParkResponse?.httpStatus ?? 200) === 200 && ack.applied === true &&
          ack.status === "paused" && ack.claim_generation === json.claim_generation &&
          ack.hold_reason === "iteration_budget_exhausted") {
        this.setOwnershipStatus(runId, "paused", json.claim_generation as number);
      }
      if (this.iterationParkLoseFirstReply) {
        this.iterationParkLoseFirstReply = false;
        this.iterationParkCommits.set(key, ack);
        req.socket.destroy();
        return;
      }
      return send(res, this.iterationParkResponse?.httpStatus ?? 200, ack);
    }

    // Wall parks retain their separate, legacy nested RunDTO protocol.
    const wallParkMatch = /^\/api\/worker\/runs\/([^/]+)\/wall-park$/.exec(p);
    if (req.method === "POST" && wallParkMatch) {
      const runId = wallParkMatch[1] as string;
      this.wallParkRequests.push({ runId, body: json });
      const heldPark = this.heldWallPark;
      if (heldPark) {
        this.heldWallPark = undefined;
        heldPark.enter(structuredClone(json));
        const answer = await heldPark.released;
        if (answer === "drop") {
          res.destroy();
          return;
        }
        if (answer !== "continue") {
          res.writeHead(answer.status, { "Content-Type": "application/json" });
          res.end(answer.body);
          return;
        }
      }
      if (this.wallParkLoseFirstReply && !this.wallParkCommitted) {
        this.wallParkCommitted = true;
        this.setOwnershipStatus(runId, "paused", json.claim_generation as number);
        req.socket.destroy();
        return;
      }
      if (this.wallParkCommitted) return send(res, 200, { run: { id: runId, status: "paused" } });
      // Issue #5155 (opt-in, modelWallParkRow): the api's SetRunWallPark applies only to a `running` row, so a
      // run held at claimed, awaiting_approval or any other status refuses the park and answers the row's own
      // status, while an applied park moves the row to `paused` with the budget_exhausted hold. An already
      // paused row answers 200/paused (idempotent). Off by default: the scripted answers below stand.
      if (this.modelWallParkRow) {
        const rowStatus = this.ownershipByRun.get(runId)?.status ?? this.rowStatusByRun.get(runId) ?? "claimed";
        if (rowStatus === "paused") return send(res, 200, { run: { id: runId, status: "paused" } });
        if (rowStatus !== "running") return send(res, 409, { run: { id: runId, status: rowStatus } });
        const generation = this.ownershipByRun.get(runId)?.generation ?? this.claimByRun.get(runId)?.claim_generation;
        this.setOwnershipStatus(runId, "paused", generation, undefined, "budget_exhausted");
        // SetRunWallPark also settles the run's pending `wall` pause input (its consumed_wall CTE) and clears
        // pause_mode, so the next claim is neither handed the stale request nor seeded with it.
        this.settleWallInputs(runId);
        return send(res, 200, { run: { id: runId, status: "paused" } });
      }
      if (this.wallParkHttpStatus !== 200 && this.wallParkHttpStatus !== 409) {
        return send(res, this.wallParkHttpStatus, { error: "run not found for this worker" });
      }
      const run: Record<string, unknown> = { id: runId, status: this.wallParkStatus };
      if (this.wallParkBudget?.total !== undefined) run.budget_total_seconds = this.wallParkBudget.total;
      if (this.wallParkBudget?.used !== undefined) run.budget_used_seconds = this.wallParkBudget.used;
      if (this.wallParkBudget?.completionAttempts !== undefined) run.completion_attempts = this.wallParkBudget.completionAttempts;
      return send(res, this.wallParkHttpStatus, { run });
    }

    return send(res, 404, { error: "not found", path: p });
  }

  /**
   * In-process acceptance of a messages batch: the same recording (failure injection, seq dedupe,
   * generation bookkeeping) the HTTP route applies, without a loopback request. A rejected batch throws,
   * as a non-2xx response would. The caller supplies the real messages; nothing is manufactured here.
   */
  acceptMessages(runId: string, body: { messages: OutgoingMessage[]; claim_generation?: number }): number {
    const result = this.recordMessages(runId, body as unknown as Record<string, unknown>);
    if (result.status !== 200) throw new Error(`fake api rejected messages: HTTP ${result.status}`);
    return (result.body as { accepted: number }).accepted;
  }

  private handleMessages(
    res: http.ServerResponse,
    runId: string,
    json: Record<string, unknown>,
  ): void {
    const result = this.recordMessages(runId, json);
    send(res, result.status, result.body);
  }

  private recordMessages(
    runId: string,
    json: Record<string, unknown>,
  ): { status: number; body: unknown } {
    if (this.msgFailRemaining > 0) {
      this.msgFailRemaining--;
      return { status: this.msgFailStatus, body: { error: "injected failure" } };
    }
    const incoming = (json.messages ?? []) as OutgoingMessage[];
    // PRD #1247 M5b: record the wrapper as it arrived, so a test can assert claim_generation was
    // stamped (or omitted). Only when the batch has messages — an empty post is a client no-op.
    if (incoming.length > 0) {
      this.requestLog.push("messages");
      this.messageBatches.push({
        runId,
        claim_generation:
          typeof json.claim_generation === "number" ? json.claim_generation : undefined,
        count: incoming.length,
      });
    }
    const list = this.messagesByRun.get(runId) ?? [];
    const seen = this.seenSeqByRun.get(runId) ?? new Set<number>();
    for (const m of incoming) {
      if (seen.has(m.seq)) continue; // server is idempotent on (run_id, seq)
      seen.add(m.seq);
      list.push(m);
      if (m.kind === "plan") {
        const frames = this.planFramesByRun.get(runId) ?? [];
        frames.push({ at: this.stamp(), plan_md: (m.payload as { plan_md?: unknown } | undefined)?.plan_md });
        this.planFramesByRun.set(runId, frames);
      }
    }
    this.messagesByRun.set(runId, list);
    this.seenSeqByRun.set(runId, seen);
    return { status: 200, body: { accepted: incoming.length } };
  }

  /** Classify on a copy: source-fenced reports must pass their checks before allocation,
   *  adoption or counter resets become visible (issue #3395; api's gate_revision.go). */
  private classifyGate(runId: string, body: StateRequest): { gate: FakeGate; revision: number } | { gate: FakeGate; refused: string } {
    const current = this.gateByRun.get(runId);
    const gate: FakeGate = current ? { ...current, presentations: new Map(current.presentations) } : {
      revision: 0,
      currentId: null,
      presentations: new Map(),
      snapshot: normalizePayload({}, undefined),
      countedGeneration: undefined,
      refusals: 0,
    };
    const effective = normalizePayload(body, gate.snapshot);
    const same = JSON.stringify(effective) === JSON.stringify(gate.snapshot);
    const id = body.presentation_id;
    const accept = (): { gate: FakeGate; revision: number } => {
      gate.refusals = 0;
      gate.countedGeneration = undefined;
      return { gate, revision: gate.revision };
    };
    if (body.adopt_gate_revision !== undefined) {
      if (id === undefined || gate.revision <= 0 || gate.revision !== body.adopt_gate_revision || gate.currentId !== null || !same) {
        // A retry after a lost adoption ACK is a current-id retry.
        if (id !== undefined && id === gate.currentId && same) return accept();
        return { gate, refused: "gate_adoption_stale" };
      }
      gate.currentId = id;
      gate.presentations.set(id, gate.revision);
      return accept();
    }
    if (id !== undefined && id === gate.currentId) return same ? accept() : { gate, refused: "gate_presentation_conflict" };
    if (id !== undefined && gate.presentations.has(id)) return { gate, refused: "gate_presentation_historical" };
    gate.revision++;
    gate.currentId = id ?? null;
    if (id !== undefined) gate.presentations.set(id, gate.revision);
    gate.snapshot = effective;
    return accept();
  }

  private async handleState(
    res: http.ServerResponse,
    runId: string,
    json: Record<string, unknown>,
  ): Promise<void> {
    this.stateAttempts++;
    this.stateWire.push({ runId, body: structuredClone(json) as unknown as StateRequest });
    const held = this.heldStateAnswers.get(runId);
    if (held?.matches(json as unknown as StateRequest)) {
      this.heldStateAnswers.delete(runId);
      held.enter(structuredClone(json) as unknown as StateRequest);
      const answer = await held.released;
      if (answer === "drop") {
        res.destroy();
        return;
      }
      if (answer !== "continue") {
        res.writeHead(answer.status, { "Content-Type": "application/json" });
        res.end(answer.body);
        return;
      }
    }
    if (this.strictDecodeStateRemaining > 0) {
      this.strictDecodeStateRemaining--;
      // The exact 400 shape httpx.DecodeJSON (DisallowUnknownFields) produces for an unknown field.
      return send(res, 400, { error: "invalid request body" });
    }
    if (this.stateFailRemaining > 0) {
      this.stateFailRemaining--;
      return send(res, this.stateFailStatus, { error: "injected failure" });
    }
    const raw = this.stateRawOverride.get(runId);
    if (raw) {
      res.writeHead(raw.status, { "Content-Type": "application/json" });
      res.end(raw.body);
      return;
    }
    const body = { ...json } as unknown as StateRequest;
    // Mirror worker state decoding: PostgreSQL plans persist without NUL bytes.
    // worker_messages_poison_livedb_test.go exercises this server contract.
    if (body.plan_md !== undefined) body.plan_md = body.plan_md.replaceAll("\u0000", "");
    const wallGeneration = this.planningWallGeneration.get(runId);
    const owned = this.ownershipByRun.get(runId);
    if (this.modelWallParkRow && owned?.generation !== undefined) {
      // SetStateReport's claim-generation fence and ownerHoldRefusesReport's queued
      // planning-wall fence run before the gate can classify a late presentation.
      if (body.claim_generation !== undefined && body.claim_generation !== owned.generation)
        return send(res, 409, { disposition: "stale_claim", run: { id: runId, status: owned.status } });
      if (owned.status === "paused" && this.holdReasonOf(runId) === "budget_exhausted" &&
          (body.status === "awaiting_approval" || body.status === "awaiting_input"))
        return send(res, 409, {
          ...(body.require_running ? { applied: false } : {}),
          run: { id: runId, status: owned.status, hold_reason: "budget_exhausted" },
        });
      if (owned.status === "queued" && (body.status === "running" ||
          (wallGeneration === owned.generation && (body.status === "awaiting_approval" || body.status === "awaiting_input"))))
        return send(res, 409, { applied: false, run: { id: runId, status: owned.status } });
    }
    if ((body.status as string) === "credential_switch_uncertain")
      return this.credentialSwitchUncertainState(runId, body, res);
    if (body.status === "plan_approval_expired") return this.planApprovalExpiredState(runId, body, res);
    // Mirrors the api (issue #4201 m3a): a registration that negotiated in-place apply never releases a
    // claim for a switch, and an op-less credential_switch_held is refused too. Nothing is recorded.
    if (this.currentRegistrationNegotiatedApply() &&
        (body.status === "credential_switch" ||
         (body.status === "credential_switch_held" && (body as { op_id?: string }).op_id === undefined))) {
      this.retiredSwitchRefusals.push({ runId, status: body.status });
      return send(res, 409, { error: "credential switch release is retired for an in-place apply worker", reason: "credential_switch_release_retired" });
    }
    if (body.status === "credential_switch_held" || body.status === "credential_switch_hold_settled")
      return this.credentialSwitchHoldState(runId, body, res);
    const typedRefusal = this.typedParkRefusal.get(runId);
    if (typedRefusal !== undefined && typedRefusal.remaining > 0 && body.recovery_cause === "provider_outage") {
      typedRefusal.remaining--;
      this.refusedTypedParks.push(body);
      return send(res, 400, { error: typedRefusal.error });
    }
    if (body.require_running === true && this.parkRunGeneration !== undefined &&
        (json.claim_generation !== this.parkRunGeneration || this.guardedQuestionStatus !== undefined)) {
      return send(res, 409, {
        applied: false,
        run: { status: this.guardedQuestionStatus ?? "running", hold_reason: null },
        ...(this.guardedQuestionReason ? { reason: this.guardedQuestionReason } : {}),
        ...(json.claim_generation !== this.parkRunGeneration ? { disposition: "stale_claim" } : {}),
      });
    }
    const drop = this.droppedStates.get(runId);
    if (drop?.matches(body)) {
      if (drop.beforeDrop !== undefined) await drop.beforeDrop;
      res.destroy();
      return;
    }
    // The run moved on under the worker: refuse the PARK report (recovery_wait / limit_wait / a
    // terminal report) with a 409 carrying the run's real (cancelled) status. The initial `running`
    // report is left to SUCCEED — modelling the realistic sequence (the run was running, then got
    // cancelled concurrently, and only the later park report is refused), which is also what keeps
    // PRD #1391 Run B M4's phaseClone first-running-ack guard from stopping the flight before the
    // park path this refusal is exercising.
    if (this.refuseAllStates.has(runId) && body.status !== "running") {
      return send(res, 409, {
        error: "run already terminal",
        run: { id: runId, status: "cancelled" },
      });
    }
    const answer = this.stateAnswerOnce.get(runId);
    if (answer && answer.matches(body)) {
      this.stateAnswerOnce.delete(runId);
      return send(res, answer.httpStatus, {
        gate_revision: answer.gateRevision, run: { id: runId, status: answer.runStatus },
        ...(answer.reason ? { reason: answer.reason } : {}),
      });
    }
    // m2 (#1197): a per-run predicate can knock out ONE matching report (see
    // failStateWhen). Checked BEFORE recording, so a refused report is not applied —
    // matching the real server, which does not persist a report it declines.
    const when = this.stateFailWhen.get(runId);
    // This is a typed test predicate, not String.match or a dynamic regex.
    // Name verified against CodeQL js/regex-injection's false match, 2026-09-08.
    if (when && !when.fired && when.matchesState(body)) {
      when.fired = true;
      if (when.httpStatus === 409) {
        return send(res, 409, {
          error: "run already moved on",
          run: {
            id: runId,
            status: when.runStatus ?? "cancelled",
            // PRD #1497 M2: a SERVER-side wall park's run DTO carries hold_reason:"budget_exhausted"
            // beside status:"paused"; the reportState closure reads the pair (+ disposition) to throw
            // ServerWallParkedError. Absent unless armed, so existing stale_claim tests are unchanged.
            ...(when.holdReason ? { hold_reason: when.holdReason } : {}),
            ...(when.completionRevision !== undefined ? { completion_revision: when.completionRevision } : {}),
          },
          // PRD #1247 M5b: a stale_claim (or other) disposition rides TOP-LEVEL when armed.
          ...(when.disposition ? { disposition: when.disposition } : {}),
        });
      }
      return send(res, when.httpStatus, { error: when.error ?? "injected state failure" });
    }
    const terminal = body.status === "completed" || body.status === "failed";
    // Both answers carry `{"run": {...}}` because BOTH real handlers do
    // (handler/worker_protocol.go, the 409 at :483 and the 200 at :486). This fake
    // used to answer `{}` and `{"error": ...}`, which was harmless while the client
    // discarded the body and became a lie the moment PRD #35 made the run's real
    // status load-bearing — the exact "two lenient fakes" drift the claim wire
    // contract exists to prevent, one endpoint over.
    if (terminal && this.alreadyTerminal.has(runId)) {
      return send(res, 409, {
        error: "run already terminal",
        run: { id: runId, status: "cancelled" },
      });
    }
    // Issue #1604: SetRunRecoveryWait applies only to a `running` run (opt-in).
    const lastStatus = this.lastRecordedStatus.get(runId);
    if (
      this.recoveryWaitRequiresRunning &&
      body.status === "recovery_wait" &&
      lastStatus !== undefined &&
      lastStatus !== "running" &&
      lastStatus !== "recovery_wait"
    ) {
      return send(res, 409, { error: "run is not running", run: { id: runId, status: lastStatus } });
    }
    // Issue #4939: the flagged S2 on its own (no handoff modelled): a scripted answer, then the api's switch fence.
    const s2 = body.require_no_switch_pending === true && body.require_claimed_source === undefined;
    if (s2) {
      this.s2Arrivals.push({ runId, body: structuredClone(body) });
      const forced = this.runningAnswers.get(runId);
      if (forced !== undefined && forced.times > 0) {
        forced.times--;
        if (forced.answer === "destroy") { res.destroy(); return; }
        const raw = forced.answer.body;
        res.writeHead(forced.answer.status, { "Content-Type": "application/json" });
        res.end(typeof raw === "string" ? raw : JSON.stringify(raw));
        return;
      }
      if (!this.modelRetainedHandoff && this.switchPendingRuns.has(runId))
        return send(res, 409, { run: { id: runId, status: this.rowStatusByRun.get(runId) ?? "claimed", hold_reason: null }, reason: "switch_pending" });
    }
    // Issue #4158 (opt-in, modelRetainedHandoff): the two flagged handoff reports.
    const handoffFlag = !this.modelRetainedHandoff ? undefined
      : body.require_no_switch_pending === true ? "S2" as const : body.require_claimed_source === true ? "S3" as const : undefined;
    if (handoffFlag !== undefined) {
      const rowStatus = this.rowStatusByRun.get(runId) ?? "claimed";
      const refuse = (reason?: string, echo?: string) => {
        this.handoffRequests.push({ runId, flag: handoffFlag, body: structuredClone(body), outcome: "refused", ...(reason === undefined ? {} : { reason }) });
        return send(res, 409, { ...(echo === undefined ? {} : { applied: false }), run: { id: runId, status: echo ?? rowStatus, hold_reason: null }, ...(reason === undefined ? {} : { reason }) });
      };
      const forced = this.handoffRefusals.get(runId);
      if (forced !== undefined && forced.flag === handoffFlag && forced.times > 0) { forced.times--; return refuse(forced.reason, forced.echo); }
      if (handoffFlag === "S2" && this.switchPendingRuns.has(runId)) return refuse("switch_pending");
      if (handoffFlag === "S3") {
        // Both arms (a `claimed` source and the exact retry from `awaiting_approval`) require the claim generation and
        // the gate's presentation id, as the api's admitRetainedHandoff (workersvc/retained_handoff.go) does.
        const owned = this.ownershipByRun.get(runId);
        const exact = owned?.generation === body.claim_generation && this.gateByRun.get(runId)?.currentId === body.presentation_id;
        if (!exact || (rowStatus !== "claimed" && rowStatus !== "awaiting_approval")) return refuse("retained_handoff_refused");
      }
    }
    // Issue #4158 (opt-in, modelCrossCheckRunningRule): the api's SetRunRunning refuses a running
    // report for a human-gated cross-check run that holds a stored plan unless a bound approval for
    // the current gate revision applied.
    if (body.status === "running") {
      const refusedAt = this.crossCheckRunningRefusal(runId);
      if (refusedAt !== undefined) this.crossCheckRunningRefusals.push({ runId, status: refusedAt });
      if (refusedAt !== undefined) return send(res, 409, { error: "running report refused", run: { id: runId, status: refusedAt } });
    }
    const receipt = this.revisionReceipts.get(runId);
    const receiptReplay = this.planRevisionRetries && receipt !== undefined &&
      receipt.body === JSON.stringify(body) &&
      this.gateByRun.get(runId)?.currentId === body.presentation_id &&
      this.gateByRun.get(runId)?.revision === receipt.revision;
    // PRD #1795 M1: classify an awaiting_approval report under the modelled run-row lock, before
    // anything is recorded: a refusal publishes nothing.
    let gateRevision: number | undefined;
    let acceptedGate: FakeGate | undefined;
    let echoesGate = false;
    if (this.gateRevisions && body.status === "awaiting_approval") {
      if ((body.presentation_id !== undefined || body.adopt_gate_revision !== undefined) && body.claim_generation === undefined)
        return send(res, 400, { error: "presentation_id and adopt_gate_revision require claim_generation", reason: "claim_generation_required" });
      const verdict = this.classifyGate(runId, body);
      if ("refused" in verdict) {
        const gate = verdict.gate;
        this.gateRefusals.push({ runId, reason: verdict.refused, generation: body.claim_generation });
        let status = lastStatus ?? "running";
        if (gate.countedGeneration !== body.claim_generation) {
          gate.countedGeneration = body.claim_generation;
          gate.refusals++;
          if (this.gateRefusalMax > 0 && gate.refusals > this.gateRefusalMax) {
            status = "failed";
            this.lastRecordedStatus.set(runId, "failed");
          }
        }
        this.gateByRun.set(runId, gate);
        const reason = this.planRevisionRetries && body.expected_gate_revision !== undefined
          ? "stale_revision_source" : verdict.refused;
        return send(res, 409, { run: { id: runId, status }, reason });
      }
      gateRevision = verdict.revision;
      acceptedGate = verdict.gate;
      echoesGate = gateRevision === this.gateByRun.get(runId)?.revision;
    }
    // The api's SetRunState (workersvc/service.go): an expected_gate_revision on a run whose stop_kind is not 'cancelled'
    // is not applied on a non-admissible status (gateReportAdmissible), and a failed report carrying it is not applied
    // unless stop_kind is 'plan_rejected'.
    if (body.expected_gate_revision !== undefined && this.stopKindByRun.get(runId) !== "cancelled") {
      const notApplied = () => send(res, 409, { applied: false, run: { id: runId, status: lastStatus ?? "running", hold_reason: null } });
      if (lastStatus !== undefined && ["completed", "failed", "cancelled", "limit_wait", "pool_wait", "recovery_wait", "paused"].includes(lastStatus))
        return notApplied();
      if (body.status === "failed" && this.stopKindByRun.get(runId) !== "plan_rejected") return notApplied();
    }
    if (this.planRevisionRetries && body.expected_gate_revision !== undefined &&
        body.expected_gate_revision !== this.gateByRun.get(runId)?.revision && !receiptReplay) {
      return send(res, 409, { reason: "stale_revision_source", run: { id: runId, status: lastStatus ?? "running" } });
    }
    if (acceptedGate) this.gateByRun.set(runId, acceptedGate);
    if (this.planRevisionRetries && gateRevision !== undefined && body.revision_input_id !== undefined) {
      const superseded = body.superseded_revision_input_ids ?? [];
      const applied = this.appliedByRun.get(runId) ?? new Set<number>();
      applied.add(body.revision_input_id);
      for (const id of superseded) applied.add(id);
      this.appliedByRun.set(runId, applied);
      const retired = this.supersededByRun.get(runId) ?? new Set<number>();
      for (const id of superseded) retired.add(id);
      this.supersededByRun.set(runId, retired);
      this.revisionReceipts.set(runId, {
        body: JSON.stringify(body), revision: gateRevision, inputId: body.revision_input_id, superseded: [...superseded],
      });
    }
    if (body.repo_agent_source_commit !== undefined) {
      if (this.repoAgentSourceAckDelayMs > 0) await new Promise((r) => setTimeout(r, this.repoAgentSourceAckDelayMs));
      const stored = this.repoAgentSourceByRun.get(runId);
      if (stored !== undefined && stored !== body.repo_agent_source_commit) {
        return send(res, 409, { error: "the run already records a different repo-agent source revision", reason: "repo_agent_source_conflict" });
      }
      this.repoAgentSourceByRun.set(runId, body.repo_agent_source_commit);
    }
    if (body.plan_agent_source !== undefined && this.planAgentSourceAckHold) await this.planAgentSourceAckHold;
    if (this.checkedTransport && body.status === "awaiting_approval") this.checkedFencedRuns.add(runId);
    // Issue #4201: an op-carrying credential_switch_failed report without the registration nonce changes nothing and gets
    // the ordinary not-applied 409.
    if (body.status === "credential_switch_failed" && (body as { op_id?: unknown }).op_id !== undefined && !(body as { register_nonce?: unknown }).register_nonce)
      return send(res, 409, { applied: false, run: { id: runId, status: "running", hold_reason: null } });
    this.states.push({ runId, body });
    this.requestLog.push(`state:${body.status}`);
    this.lastRecordedStatus.set(runId, body.status);
    // Issue #4939: a give-up report clears the stamp and leaves the row in the status it held (the api's SetRunCredentialSwitchFailed).
    if (body.status !== "credential_switch_failed") this.rowStatusByRun.set(runId, body.status);
    const session = typeof body.session_id === "string" ? body.session_id.replaceAll("\u0000", "") : undefined;
    if ((body.status === "running" || body.status === "awaiting_approval" || body.status === "awaiting_input") && session) {
      this.sessionByRun.set(runId, session);
      // SetRunRunning, SetRunAwaitingApproval and SetRunAwaitingInput prove only the
      // explicit session in the exact current generation, strictly after the marker.
      // SetStateReport excludes retained/adopted gate presentations from that proof.
      const generation = body.claim_generation;
      if (!echoesGate && wallGeneration !== undefined && generation !== undefined &&
          generation === owned?.generation && generation > wallGeneration) {
        this.planningWallSessionProof.set(runId, { generation, session });
      }
    }
    if (handoffFlag !== undefined) {
      this.handoffRequests.push({ runId, flag: handoffFlag, body: structuredClone(body), outcome: "applied" });
      // The api's flip: an applied S3 moves the ownership row to awaiting_approval at its generation.
      const owned = this.ownershipByRun.get(runId);
      if (handoffFlag === "S3" && owned?.httpStatus === 200) this.ownershipByRun.set(runId, { ...owned, status: "awaiting_approval" });
    }
    if (body.status === "awaiting_approval" && typeof body.plan_md === "string" && body.plan_md !== "")
      this.storedPlanByRun.set(runId, body.plan_md);
    // SetRunAwaitingApproval clears auto_approve on every accepted park (PRD #71 M5 safety fix).
    if (body.status === "awaiting_approval") this.autoApproveByRun.set(runId, false);
    if (body.status === "running") {
      const owned = this.ownershipByRun.get(runId);
      // SetRunRunning only moves a live row (claimed or a wait-for-human status); it refuses terminal,
      // paused, queued, limit_wait, pool_wait and recovery_wait rows, so those keep their status.
      if (this.modelCrossCheckRunningRule && owned?.httpStatus === 200 && owned.status !== undefined &&
        RUNNING_REPORT_SOURCES.has(owned.status))
        this.ownershipByRun.set(runId, { ...owned, status: "running" });
      // Issue #5155 (opt-in, modelWallParkRow): the one source the wall-park model needs, `claimed` -> `running`
      // (SetRunRunning). An `awaiting_approval` row is deliberately left alone: the api lets only a running report
      // after a consumed approval move it, and this model carries no approval.
      else if (this.modelWallParkRow && owned?.httpStatus === 200 && owned.status === "claimed")
        this.ownershipByRun.set(runId, { ...owned, status: "running" });
    }
    // Issue #4917 (opt-in, modelCrossCheckRunningRule): an ACCEPTED awaiting_approval report moves the
    // row the ownership probe reads to awaiting_approval, as the running flip above does for running.
    // Only the statuses listed here are modelled; no claim is made about any status the api refuses.
    if (body.status === "awaiting_approval" && this.modelCrossCheckRunningRule) {
      const owned = this.ownershipByRun.get(runId);
      if (owned?.httpStatus === 200 && owned.status !== undefined && AWAITING_APPROVAL_REPORT_SOURCES.has(owned.status))
        this.ownershipByRun.set(runId, { ...owned, status: "awaiting_approval" });
    }
    this.timeline.push({ type: "state", runId, status: body.status, ...(body.plan_md !== undefined ? { plan_md: body.plan_md } : {}) });
    // Issue #1604: the server's release (or give-up clear) ends a pending switch.
    // A release also fences the released claim: its later receipts are refused as `released`.
    if (body.status === "credential_switch" || body.status === "credential_switch_failed") {
      this.switchPendingRuns.delete(runId);
      this.switchSignalGeneration.delete(runId);
    }
    if (body.status === "credential_switch") {
      const gen = this.receiptGeneration.get(runId);
      if (gen !== undefined) this.receiptGeneration.set(runId, gen + 1);
      this.receiptFenceReason.set(runId, "released");
    }
    // Issue #1604 (D1b): like SetRunFailedPlanRejected, a `failed` transition on a run whose
    // stop_kind is 'plan_rejected' (stamped when a reject_plan input was enqueued) settles the
    // run's unapplied reject_plan rows with the transition. The worker's fail_origin plays no part:
    // the server ignores it there. Reached only when the report is recorded (it applies).
    if (body.status === "failed" && this.stopKindByRun.get(runId) === "plan_rejected") {
      const applied = this.appliedByRun.get(runId) ?? new Set<number>();
      for (const row of this.inputsByRun.get(runId) ?? []) if (row.kind === "reject_plan") applied.add(row.id);
      this.appliedByRun.set(runId, applied);
    }
    this.stateHooks.get(runId)?.(body);
    // PRD #1795: persisted; now lose or hold the answer if a test armed it.
    const after = this.afterPersistHooks.get(runId);
    if (after && after.matches(body)) {
      this.afterPersistHooks.delete(runId);
      if (after.action === "drop") {
        res.destroy();
        return;
      }
      await after.action;
    }
    if (this.stateAckWire) {
      const state = this.publicationState.get(runId);
      const answer = this.stateAckWire(body, {
        id: runId, worker_id: this.registeredWorkerId, status: body.status,
        ...(state ? { completion_revision: this.stateAckCompletionRevision.get(runId), completion_deferred: state.deferred, completion_attempts: state.attempts } : {}),
      });
      if (answer) return send(res, answer.status, answer.body);
    }
    // Issue #4939: the reconciliation snapshot (and a synthesized revision when no gate is modelled), then a scripted proof change
    // and a stamp that lands right after this applied S2.
    const reconciliation = this.reconciliationFor(runId, body);
    if (reconciliation !== undefined && s2) {
      const override = this.runningProofOverrides.get(runId);
      if (override !== undefined && override.times > 0) {
        override.times--;
        for (const [key, value] of Object.entries(override.fields)) if (value === undefined) delete reconciliation[key]; else reconciliation[key] = value;
      }
    }
    const stamp = s2 ? this.runningStamps.get(runId) : undefined;
    if (stamp !== undefined) {
      this.runningStamps.delete(runId);
      this.requestCredentialSwitch(runId, stamp.generation, stamp.opId);
    }
    send(res, 200, {
      ...reconciliation,
      ...(reconciliation !== undefined && gateRevision === undefined && body.status === "awaiting_approval" && typeof reconciliation.gate_revision === "number" && reconciliation.gate_revision > 0
        ? { gate_revision: reconciliation.gate_revision } : {}),
      ...(stamp !== undefined ? { credential_switch: { generation: stamp.generation, op_id: stamp.opId } } : {}),
      ...(this.checkedTransport && body.status === "awaiting_approval" ? {
        claim_generation: body.claim_generation, plan_cross_check_settled: true,
        lead_last_seq: Math.max(0, ...this.messages(runId).map((m) => m.seq)),
        current_plan_sha256: createHash("sha256").update(body.plan_md ?? "").digest("hex"),
        gate_presentation_id: body.presentation_id,
        gate_payload_digest: createHash("sha256").update(JSON.stringify(this.gateByRun.get(runId)?.snapshot)).digest("hex"),
      } : {}),
      // PRD #1795 M1 (decision 5): the revision this report was answered with, top-level.
      ...(gateRevision !== undefined ? { gate_revision: gateRevision } : {}),
      ...(this.planRevisionRetries && gateRevision !== undefined && body.revision_input_id !== undefined ? {
        revision_input_id: body.revision_input_id,
        superseded_revision_input_ids: body.superseded_revision_input_ids ?? [],
      } : {}),
      run: {
        id: runId,
        worker_id: this.registeredWorkerId,
        ...(this.repoAgentSourceByRun.has(runId) ? { repo_agent_source_commit: this.repoAgentSourceByRun.get(runId) } : {}),
        ...(body.recovery_cause === "worker_memory_pressure" && this.memoryWorkerId &&
            body.register_nonce === this.memoryRegisterNonce ? {
          worker_id: this.memoryWorkerId, recovery_wait_cause: body.recovery_cause,
          memory_hold: { episode: body.memory_episode },
        } : {}),
        ...(this.publicationState.has(runId) ? {
          completion_deferred: this.publicationState.get(runId)!.deferred,
          completion_attempts: this.publicationState.get(runId)!.attempts,
        } : {}),
        // #1539: a statusless ack OMITS run.status entirely (undefined, not "") so readRunAck leaves
        // StateAck.status undefined — the client cannot branch on it and falls through to ownership.
        ...(this.omitStateAckStatusRuns.has(runId)
          ? {}
          : {
              status:
                (body.recovery_cause === "provider_outage" ? this.typedParkAck.get(runId)?.status : undefined) ??
                this.stateStatusOverride.get(runId) ??
                // Issue #3240: as the server does, pause_failed clears the pending pause and answers
                // with the run's own status, which stays running.
                (body.status === "pause_failed" ? "running" : body.status),
            }),
        ...(body.recovery_cause === "provider_outage" && this.typedParkAck.get(runId)?.holdReason !== undefined
          ? { hold_reason: this.typedParkAck.get(runId)!.holdReason }
          : {}),
        // PRD #1190 M2: the server-decided pause boundary rides the RunDTO the ACK wraps. Only
        // present when a test armed it; otherwise absent (the worker reads it as "no pause").
        ...(this.pauseRequestedRuns.has(runId) ? { pause_requested: true } : {}),
        ...(this.stateAckScope.has(runId) ? this.stateAckScope.get(runId) : {}),
        // Issue #1626: the frozen completion-contract revision, only when a test armed it.
        ...(this.stateAckCompletionRevision.has(runId)
          ? { completion_revision: this.stateAckCompletionRevision.get(runId) }
          : {}),
      },
      // PRD #1247 M5b (BLOCKING-2): mirror the real server — an APPLIED credential_switch RELEASE
      // (a 200) carries disposition:"released", which the worker reads to accept the release
      // regardless of the run's returned status (a fresh 'queued' OR an idempotent-after-reclaim
      // 'running' set via overrideStateStatus). enterCredentialSwitch keys off this, not status.
      ...(body.status === "credential_switch" ? { disposition: "released" } : {}),
      // PRD #1247 M5b (MINOR-7): the TOP-LEVEL credential_switch signal the reportState closure feeds
      // to the steering channel (armStateAckCredentialSwitch). Present on the ordinary report acks,
      // not the credential_switch release report itself (which already carries disposition:released).
      ...(this.stateAckCredentialSwitch.has(runId) && body.status !== "credential_switch"
        ? { credential_switch: { generation: this.stateAckCredentialSwitch.get(runId)! } }
        : {}),
      ...this.takeOnceStateAckSwitch(runId, body.status),
    });
  }

  private takeOnceStateAckSwitch(runId: string, status: string): { credential_switch?: { generation: number } } {
    const armed = this.stateAckCredentialSwitchOnce.get(runId);
    if (!armed || armed.status !== status) return {};
    this.stateAckCredentialSwitchOnce.delete(runId);
    return { credential_switch: { generation: armed.generation } };
  }
}

/** Issue #5068: one scripted answer of a `plan_approval_expired` report. `apply` ends the run cancelled; `{refuse}` is the
 *  409 `{applied:false, reason}`; `{fence}` the terminal message fence's own 409 (`messages_pending`, `gap_unrecoverable`);
 *  `stale` the stale_claim disposition; `bad_request` the generic 400 of an api pod that does not know the state;
 *  `drop` loses the connection (the worker cannot tell it from a failure). */
export type PlanExpiryScript =
  | "apply" | "stale" | "bad_request" | "drop"
  | { refuse: "verdict_pending" | "owner_verdict" | "gate_changed" | "expiry_refused" }
  | { fence: "messages_pending" | "gap_unrecoverable" };

/** Issue #4201: one scripted answer of POST /runs/{id}/credential-switch/apply. `replyLost` applies the
 *  op server-side and then drops the connection (the worker cannot tell it from a failure). */
export type ApplyScript =
  | { outcome: "applied"; token: string; replyLost?: boolean }
  | { outcome: "superseded"; newOpId?: string }
  | { outcome: "not_applied"; reason?: string }
  | { outcome: "refused_committed"; reason?: string }
  | { outcome: "fenced" }
  | { outcome: "route_absent" }
  | { outcome: "garbage" };

/** Row statuses the api's SetRunRunning moves to `running` (runtime.sql). */
const RUNNING_REPORT_SOURCES = new Set(["claimed", "awaiting_approval", "awaiting_input", "awaiting_followup"]);

/** Row statuses the fake moves to `awaiting_approval` when it accepts an awaiting_approval report
 *  (issue #4917, under modelCrossCheckRunningRule). */
const AWAITING_APPROVAL_REPORT_SOURCES = new Set(["claimed", "running", "queued", "awaiting_input", "awaiting_followup", "awaiting_approval"]);

/** The cross-check lanes of the running rule. `gated` and `required` are the human-gated lanes
 *  (required without auto_approve); `required_auto` and `ordinary` exist so the rule can be stated
 *  for every lane the shared fixture names. */
export type CrossCheckLane = "gated" | "required" | "required_auto" | "ordinary";

/** What the api's run row holds that the running rule reads. */
export interface CrossCheckModel {
  lane: CrossCheckLane;
  /** The stored plan_md; undefined or "" = no plan stored yet. */
  plan: string | undefined;
  /** plan_md of the presented gate payload; undefined = nothing presented. */
  presentedPlan: string | undefined;
  /** The run's current gate revision. */
  gateRevision: number;
}

/** One approve_plan input row. */
export interface CrossCheckApproval {
  applied: boolean;
  /** Settled with disposition 'superseded' (a discarded or revise-superseded approve). */
  superseded: boolean;
  bound: boolean;
  gateRevision: number | undefined;
}

/** The api's SetRunRunning guard for a `running` report on a run row in `status`
 *  (api/internal/store/queries/runtime.sql). A human-gated cross-check run (gated, or required
 *  without auto_approve) that holds a plan must have a presented payload equal to that plan and an
 *  applied, non-superseded approve_plan bound to the CURRENT gate revision, in every status. An
 *  ordinary run needs, only in awaiting_approval, any applied non-superseded approve; an
 *  auto-approved required run is never admitted out of awaiting_approval. The pre-plan running
 *  report of a human-gated run is admitted (outside awaiting_approval).
 *
 *  Approximation: the fake compares only the plan_md of the presented payload. The SQL also compares
 *  milestones, required_tools and size_class (and its pre-plan milestones clause for an auto-approved
 *  required run or a gated run); none of those is modelled here. `required_auto` is the row while auto_approve is
 *  still true; the fake moves a run out of it when it accepts an awaiting_approval report. */
export function crossCheckRunningAdmitted(model: CrossCheckModel, approvals: CrossCheckApproval[], status: string): boolean {
  const live = approvals.filter((a) => a.applied && !a.superseded);
  if (model.lane === "ordinary") return status !== "awaiting_approval" || live.length > 0;
  if (model.lane === "required_auto") return status !== "awaiting_approval";
  if ((model.plan ?? "") === "") return status !== "awaiting_approval";
  return model.presentedPlan === model.plan && live.some((a) => a.bound && a.gateRevision === model.gateRevision);
}

/** PRD #1795: the approval-relevant payload of a gate presentation (plan_changed_files excluded). */
export interface FakeGatePayload {
  plan_md?: string;
  milestones?: unknown;
  required_capabilities?: string[] | null;
  required_tools?: string[] | null;
  size_class?: string;
}

interface NormalizedGatePayload {
  plan_md: string;
  milestones: unknown;
  required_capabilities: string[];
  required_tools: string[];
  size_class: string | undefined;
}

interface FakeGate {
  revision: number;
  currentId: string | null;
  presentations: Map<string, number>;
  snapshot: NormalizedGatePayload;
  countedGeneration: number | undefined;
  refusals: number;
}

/** The effective presented payload: each field the report carries, else the previous snapshot's
 *  (the fields the api's persist query keeps when a report omits them). */
function normalizePayload(p: FakeGatePayload, prev: NormalizedGatePayload | undefined): NormalizedGatePayload {
  const sorted = (v: string[] | null | undefined, fallback: string[]): string[] => (v ? [...v].sort() : fallback);
  return {
    plan_md: p.plan_md ?? prev?.plan_md ?? "",
    milestones: p.milestones ?? prev?.milestones ?? null,
    required_capabilities: sorted(p.required_capabilities, prev?.required_capabilities ?? []),
    required_tools: sorted(p.required_tools, prev?.required_tools ?? []),
    size_class: p.size_class ?? prev?.size_class,
  };
}

function readBody(req: http.IncomingMessage): Promise<string> {
  return new Promise((resolve, reject) => {
    let data = "";
    req.on("data", (chunk) => (data += chunk));
    req.on("end", () => resolve(data));
    req.on("error", reject);
  });
}

/** Issue #5142: one run's eval-wall ledger (see FakeApi.openEvalWall). */
interface FakeEvalWall {
  current: string;
  claimGeneration: number;
  rows: Array<{ target: string; state: "pending" | "applied" | "failed" }>;
}

/** Nanoseconds since the epoch of an RFC3339 UTC instant, compared exactly (an instant the string cannot name is
 *  undefined). Independent of the worker's own parsing on purpose: the api compares instants, never milliseconds. */
function instantNanos(text: string): bigint | undefined {
  const match = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(text);
  if (!match) return undefined;
  const seconds = Date.parse(`${match[1]}Z`);
  if (!Number.isFinite(seconds)) return undefined;
  return BigInt(seconds) * 1_000_000n + BigInt((match[2] ?? "").padEnd(9, "0"));
}

function send(res: http.ServerResponse, status: number, body: unknown): void {
  const payload = JSON.stringify(body);
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(payload);
}

function sendEmpty(res: http.ServerResponse, status: number): void {
  res.writeHead(status);
  res.end();
}
