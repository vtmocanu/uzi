import type { WorkerClient, PlanCrossCheckResponse } from "./client.js";
import { EvalOutputGuardError } from "./eval-output-guard.js";
import { RequestError, isTransient } from "./client.js";
import type { Logger } from "./log.js";
import type { EmittedMessage } from "./executor.js";
import type { Outbox } from "./outbox.js";
import type { OutgoingMessage, StateAck, PlanCrossCheckReconciliation } from "./protocol.js";
import type { PayloadRedactor, TextRedactor } from "./redact.js";
import { clampUtf8Bytes } from "./decisions-memo.js";
import { emptyCounts, countsTotal, sanitizePayload, sanitizeText, type SanitizeCounts } from "./sanitize.js";
import { boundedWalk, PAYLOAD_WALK_LIMITS } from "./bounded-json.js";
import { makeProviderSerializationCheck } from "./provider-verdict-guard.js";
import { oldCumulativeFromModelUsage } from "./old-cumulative.js";
import { UsageRecorder } from "./usage-recorder.js";
import { errMessage, sleep } from "./util.js";

/**
 * Deliberately well below the api's own cap, whose counterpart is `maxBodyBytes =
 * 1 << 20` in `api/internal/httpx/respond.go`. That constant is unexported and the
 * api advertises it nowhere, so any number here is a DUPLICATE that can silently
 * drift — which is the argument for a conservative one: a cap this far under makes
 * the server's 413 a backstop the worker should essentially never reach, instead of
 * the mechanism it depends on.
 *
 * **Local accounting is primary; the 413 is the backstop, and it must stay that way
 * — "no 413" is NOT proof the body was under the cap.** `http.MaxBytesReader` fires
 * on the READ, not on the value, so if the decoder finishes the top-level value
 * before a read crosses the limit, an over-cap body can succeed rather than 413.
 * That is buffering-dependent in both directions and cannot be relied on either way.
 *
 * `MAX_BATCH_BYTES` is a SOFT grouping target: a flush takes the longest head
 * prefix that fits. `MAX_MESSAGE_BYTES` is the HARD limit, and the two are
 * deliberately far apart. A message between them is postable — it just goes in a
 * sub-batch of its own — so it must not be mangled; only a message above the hard
 * limit can never be delivered under any grouping.
 */
export const MAX_BATCH_BYTES = 512 * 1024;

/**
 * A single message above this can never be delivered: it does not fit the server's
 * 1 MiB cap even alone. Set just under that cap (not at the batch cap) so the
 * worker never truncates a message the SERVER would have accepted — that would be
 * a regression for a legitimately chatty tool result, and today's code delivers
 * those fine.
 */
export const MAX_MESSAGE_BYTES = 900 * 1024;

/** Ceiling on the retry delay. At 30s a wedged run polls at 0.03 Hz instead of the
 *  incident's ~2 Hz, so riding out even a long outage costs nothing. */
export const MAX_BACKOFF_MS = 30_000;

/** ±20%, so a fleet of workers that all broke at once does not retry in lockstep. */
const BACKOFF_JITTER = 0.2;

/** PRD #1391 M2: rearm materialises the in-memory dropped-range as network tombstones
 *  one bounded chunk at a time (never the whole range at once — a long outage can make
 *  it arbitrarily wide). Matches the outbox drainer's OUTBOX_DRAIN_CHUNK. */
const REARM_TOMBSTONE_CHUNK = 500;

/** `{"messages":[]}` plus a little slack for a future top-level field. */
const FRAMING_BYTES = 32;

/**
 * Posts one bisection may spend isolating a poisoned message. One-sided search
 * costs `ceil(log2 n)` — 8 for the incident's n = 239 — so 24 is a wide backstop,
 * not a working budget. Exhausting it with more than one candidate left trips the
 * breaker rather than searching on: an unbounded search is the bug being fixed.
 */
export const MAX_BISECT_POSTS = 24;

/**
 * How long an unbroken run of TRANSIENT failures may last before the breaker
 * trips. Deliberately generous, and it is a duration rather than a count.
 *
 * After the api's M2 lands, a 5xx on this route means a GENUINE transient — the
 * poison class returns 400 — so a tight `N=5` would fail healthy runs through an
 * ordinary api restart, which is Decision 4's mirror-image bug and exactly what
 * this PRD must not introduce. The hot loop is already dead from backoff alone
 * (0.03 Hz at the 30s cap), so waiting costs almost nothing and the breaker's real
 * job is the PERMANENT class: 401/403/404, a rejected tombstone, or an exhausted
 * bisect budget, all of which trip immediately.
 */
export const TRANSIENT_TRIP_MS = 10 * 60_000;

/**
 * How the batcher must react to a failed post. The whole point of PRD #108 is that
 * a status code is a retry CONTRACT, so this classification is the design.
 */
type Verdict =
  /** 5xx, 408, 429, or any transport failure — retry with backoff. */
  | "transient"
  /**
   * 413. The SIZE path, never the poison path: split and retry, do not spend
   * bisect budget, do not tombstone above size 1, and RESET the failure streak —
   * a batch that legitimately splits is progress, not a repeat failure, and
   * counting it would trip the breaker on a perfectly healthy run.
   */
  | "oversize"
  /** 400 and other 4xx — this batch can never succeed as-is. Bisect. */
  | "permanent"
  /** 401/403/404 — every message fails; bisecting only burns the budget proving it. */
  | "fatal";

/**
 * `isTransient` (`client.ts`) is `>= 500 || 408 || 429`, so 413 already falls out as
 * non-transient — but only by accident of not being in that set. It is pinned by an
 * explicit test rather than inherited, because the 413 arm depends on it.
 */
function classify(err: unknown): Verdict {
  if (err instanceof RequestError) {
    if (err.status === 413) return "oversize";
    if (err.status === 401 || err.status === 403 || err.status === 404) return "fatal";
    // PRD #1247 M5 (BLOCKING-4): a 409 carrying the stale_claim disposition means a held-state
    // switch RELEASED this claim or a reclaim SUPERSEDED it — EVERY message in the batch fences
    // out server-side (and so would every tombstone), so bisecting only burns budget. Treat it
    // like a fatal reject and stop delivering: the /state path already stops the superseded
    // flight, and this old flight's own terminal report is itself generation-fenced, so the trip
    // never actually fails the run (which the new flight now owns).
    if (err.status === 409 && err.body.includes('"stale_claim"')) return "fatal";
    if (isTransient(err)) return "transient";
    return "permanent";
  }
  return "transient";
}

/** How many attempts that make NO progress close() will buy before giving up. A
 *  sub-batch that lands is progress and does not consume one, so a large buffer
 *  still drains fully; only genuine failure counts against the bound. */
const CLOSE_MAX_FAILED_ATTEMPTS = 3;

/** A message plus its measured wire size. Measured once at emit() so a flush never
 *  re-serialises, and so the size survives the re-buffer on failure. */
interface Buffered {
  msg: OutgoingMessage;
  bytes: number;
  /**
   * True once this entry IS a worker-minted marker. Load-bearing against an
   * infinite loop: without it, a tombstone the api also rejects gets tombstoned
   * again, and again, forever — the very shape of bug this PRD exists to remove.
   * A rejected tombstone is the one true drop, and it trips the breaker.
   */
  tombstoned?: boolean;
  /**
   * Issue #4842: a worker-internal "optional" frame (a Codex usage checkpoint). Its delivery failure
   * never trips, spills or tombstones, and never starts the required failure clock. Never on the
   * wire or in the outbox (those carry `msg` only). {@link tombstone} rebuilds the item without it,
   * so a replacement marker is ordinary required traffic.
   */
  optional?: true;
}

/** What one message costs on the wire, measured the way client.ts sends it. */
function messageBytes(msg: OutgoingMessage): number {
  return Buffer.byteLength(JSON.stringify(msg), "utf8");
}

/** Why a message was replaced. `message_dropped` = the api rejected the payload;
 *  `message_truncated` = it was too large to be accepted at all. */
type TombstoneEvent = "message_dropped" | "message_truncated";

/**
 * Replace a message's payload in place, KEEPING its seq, with a small ASCII marker.
 *
 * **Tombstone, never drop** (PRD #108, overriding the PRD's own "drop only that
 * one"). `web/src/lib/runStream.ts` requires seq CONTIGUITY: `ingest` buffers any
 * `seq > lastSeq + 1` into `pending`, returns `gap: true`, and does not advance
 * `messages` or `lastSeq`. A permanently-missing seq therefore freezes the live run
 * view at the poison for the rest of the run while the browser re-requests a replay
 * the server can never satisfy — trading a server-side wedge for a client-side one.
 *
 * The marker rides as **`kind: "status"` with a `text` field**, and both halves are
 * load-bearing. `describeStatus` (`web/src/components/RunEvent.tsx`) checks `text`
 * FIRST and returns it verbatim, and falls back to `status: <event>` for an unknown
 * event — so the tombstone renders either way, and the run's history shows the loss
 * instead of hiding it. The ORIGINAL kind rides inside the payload, where it is
 * data rather than a routing decision.
 */
function tombstone(item: Buffered, event: TombstoneEvent, reason: string, redactText: TextRedactor): Buffered {
  // Already a tombstone → return it unchanged. A marker that is re-buffered and then
  // grouped with following messages can escape the `batch.length === 1` guard in
  // handleFailure and reach here a second time; re-tombstoning it would overwrite the
  // ORIGINAL kind/size (the only forensic content a tombstone carries) with this
  // marker's own — "status", a few hundred bytes — losing what was lost. Idempotent
  // by construction (PRD #108 B5).
  if (item.tombstoned) return item;
  const originalKind = item.msg.kind;
  const text =
    event === "message_dropped"
      ? `message dropped: ${reason} (kind ${originalKind}, ${item.bytes} bytes)`
      : `message too large to deliver: ${reason} (kind ${originalKind}, ${item.bytes} bytes)`;
  const msg: OutgoingMessage = {
    seq: item.msg.seq,
    kind: "status",
    // The text is worker-minted ASCII and cannot carry a secret, but it is scrubbed
    // anyway so a future edit that interpolates payload content cannot open a hole.
    payload: { text: redactText(text), event, reason, kind: originalKind, bytes: item.bytes },
  };
  // Carry the whole attribution triple, not just `agent`. Without agent_instance and
  // agent_label the marker leaves the subagent lane it belongs to (RunEvent groups on
  // agent_instance) and renders in the top-level stream — so the loss is shown, but
  // not where it happened. These are already scrubbed on the original frame at emit().
  if (item.msg.agent !== undefined) msg.agent = item.msg.agent;
  if (item.msg.agent_instance !== undefined) msg.agent_instance = item.msg.agent_instance;
  if (item.msg.agent_label !== undefined) msg.agent_label = item.msg.agent_label;
  // The marker takes the original's seq, so it stays in the original's credential epoch.
  if (item.msg.credential_epoch_ordinal !== undefined) msg.credential_epoch_ordinal = item.msg.credential_epoch_ordinal;
  return { msg, bytes: messageBytes(msg), tombstoned: true };
}

/** Injected by each runner so a breaker trip can be reported out of band. */
export interface PermanentFailureInfo {
  reason: string;
  lastSeq: number;
  dropped: number;
}

export interface MessageBatcherOptions {
  /** Issue #4201: whether `credential_switch_apply_v1` is negotiated with the api. Read at each emit;
   *  a frame's `credentialEpochOrdinal` reaches the wire only while this answers true AND the ordinal
   *  is above 0, so an older api never receives the field. Absent ⇒ never stamped. */
  credentialEpochsNegotiated?: () => boolean;
  /**
   * Called ONCE when the breaker trips. It must not travel through the batcher:
   * `concat` is order-preserving, so an emitted explanation queues behind the
   * poison and never lands, and after a trip nothing flushes at all. Each runner
   * wires this to its own `reportState`, which has bounded retries, 4xx-fatal
   * semantics and already-terminal-is-success.
   *
   * PRD #1391 Run B M3 (D5): the handler MAY be async. When it is, {@link MessageBatcher.trip}
   * captures its promise into {@link MessageBatcher.awaitPermanentFailureSettled} so the run lane
   * can AWAIT the handler's durable `failed` journal + abort before finalizing — a completion that
   * raced the permanent failure then cannot reverse the first durable winner. Chat keeps a
   * synchronous fire-and-forget handler (today's behaviour).
   */
  onPermanentFailure?: (info: PermanentFailureInfo) => void | Promise<void>;
  /**
   * PRD #1391 M2: the worker outbox to SPILL to after `transientTripMs` of unbroken
   * TRANSIENT failures, instead of tripping. Undefined ⇒ no store (should not happen
   * in prod) ⇒ fall back to today's `trip()`.
   */
  outbox?: Outbox;
  /**
   * The claim generation these messages were produced under (PRD #1391 D11). Stamped
   * on every spilled segment/range so replay can ride it under #1247's fence, and
   * passed to `postMessages` for the network flush/bisection paths (which send it on the
   * wire when a credential_switch_v1 capability worker stamps optimistically, or a
   * non-capability worker once the api advertises `claim_generation_fence`; see client.ts
   * `includeClaimGeneration`). Default 0.
   */
  generation?: number;
  /**
   * Override for `TRANSIENT_TRIP_MS` (PRD #1391 M2, WORKER_TRANSIENT_TRIP_MS), so the
   * e2e outage phase can lower the spill trip window. Default `TRANSIENT_TRIP_MS`.
   */
  transientTripMs?: number;
  /**
   * Hard cap on the in-memory buffer WHILE SPILLED (PRD #1391 M2,
   * WORKER_OUTBOX_SPILL_BUFFER_BYTES). A message that would exceed it is dropped and
   * folded into a pending range record. Default 2 MiB. Ignored when not spilled (the
   * buffer is unbounded as today).
   */
  spillBufferBytes?: number;
  /**
   * PRD #4322 D33: the forms of the provider key a provider-bound check holds (providerKeyForms(credential)). Set, emit()
   * is a final sink for that key: it bounds the message, builds its final envelope (sanitized, redacted, clamped,
   * stamped) once, and refuses the message when makeProviderSerializationCheck finds a form of the key in it: in one decoded
   * string or member name (the kind/agent/agent_instance/agent_label strings included), in the envelope's JSON.stringify, or in
   * that text with Go's HTML escapes written out. It reads one envelope, one string token at a time, under a placeholder seq; a key
   * that could be spelled across tokens (two batched messages, the api's field order, a real seq) is refused before the
   * check runs, by the caller (providerKeyShapeRefusal): this batcher does not apply that rule. The check runs AFTER the production
   * redaction on purpose: that redaction masks the forge PAT and other secrets without rescanning, so a value
   * `<other secret><suffix>` becomes `***REDACTED***<suffix>`, which can itself spell a key. A refused message consumes no seq and
   * reaches no debug record, hold, buffer, outbox or transport; one warning that carries no part of the message names the refusal.
   * Absent, emit() is unchanged.
   */
  providerKeyForms?: readonly string[];
  /** Called once for every message the provider guard refused, whether it was over the walk bound or carried a key form
   *  (the per-claim counter the runner fails the check on). Only meaningful with {@link providerKeyForms}. */
  onProviderRefusal?: () => void;
}

/**
 * Buffers run messages and flushes them in seq-numbered batches (PRD: 500ms),
 * continuing numbering from the claim's `last_seq` so a resuming worker never
 * collides seqs (→ no dropped messages, replayable stream).
 *
 * Delivery is best-effort but order-preserving and gapless-for-what-is-sent: a
 * failed batch is put back at the head of the buffer and retried on the next
 * flush, so the server (idempotent on (run_id, seq)) never sees a gap in what it
 * receives. The server persists every message before broadcasting, so this
 * channel is a liveness optimization, never the source of truth.
 *
 * PRD #108 M3 (steps 1-3 of the blocking order in Decision 4): the batch is
 * BOUNDED and SPLIT, and retries back off exponentially. Before this, `doFlush`
 * posted the entire buffer and, on failure, concatenated it back at the head while
 * new messages piled on behind — so a wedged run's body grew monotonically until
 * it crossed the server's 1 MiB cap, at which point the failure changed class from
 * 500 to a 400 no amount of waiting could clear (measured in
 * `batcher-poison.test.ts`: the crossing landed at 1,082,141 bytes).
 *
 * That growth is why "never retry a 4xx" must not ship on its own: a healthy run
 * merely riding out a transient outage would grow into a permanent 400 it never
 * earned, failing a run that was fine. Capping and splitting first removes the
 * growth, so the 4xx rule can later be applied to genuine poison only.
 */
interface TransportReservation {
  tail: number;
  state: "held" | "prepared" | "failed";
  abort: AbortController;
  held: { msg: Omit<OutgoingMessage, "seq">; bytes: number }[];
  bytes: number;
  outboxPending: Set<symbol>;
  preparing?: Promise<CandidateTransportPreparation>;
  submitted: boolean;
  ownedAttemptFailed?: boolean;
  failureReason?: CandidateTransportPreparation["reason"];
  /** Exact failed request prefix, even if later assigned frames follow it. */
  replay?: Buffered[];
}

/** Sequence reservation only; callers must establish the checked-route feature/fence first.
 * No checker approval or presentation authority is conveyed by this handle.
 */
export interface CandidateTransportPreparation {
  prepared: boolean;
  tail: number;
  reason?: "retryable" | "usage_unconfirmed" | "cancelled" | "overflow" | "outbox_unavailable" | "ownership_unknown";
  permanent?: boolean;
}
/** An event refused by a reservation that had already permanently failed. */
export class CandidateReservationRefusedError extends Error {
  constructor(readonly reason: CandidateTransportPreparation["reason"]) {
    super("candidate transport reservation refused an event");
    this.name = "CandidateReservationRefusedError";
  }
}

export interface CandidateTransportReservation {
  prepare(deadlineMs?: number, signal?: AbortSignal): Promise<CandidateTransportPreparation>;
  /** Latch synchronously before the first submit POST, including an ambiguous failure. */
  markSubmitted(): void;
  release(proof: PlanCrossCheckResponse): boolean;
  /** Transport authority only; the runner still owns the exact gate presentation. */
  releaseAppliedGate(ack: StateAck): boolean;
  cancel(): void;
}

/** What the batcher itself hands out: a reservation that an applied storage ACK can also release. */
export interface CandidateStorageReservation extends CandidateTransportReservation {
  /** For a run that stores its plan and carries on without a gate: only the applied `running`
   * report with its reconciliation cursor releases. */
  releaseAppliedStorage(ack: StateAck): boolean;
}

/** Why a credential-switch hold could not be prepared. */
export interface CredentialSwitchHoldPreparation {
  prepared: boolean;
  reason?: "cancelled" | "spilled" | "outbox_undrained" | "unflushed" | "usage_unconfirmed" | "unavailable" | "overflow";
}

/** Issue #4201: a counted-once hold on sequence assignment around an in-place credential switch.
 *  Modelled on {@link CandidateTransportReservation}, but it leaves the already-numbered buffer to
 *  flush normally: only NEW emits are held, unnumbered, until the apply's server seq is known. */
export interface CredentialSwitchHold {
  /** Flush what is already numbered and prove the transport is empty. Safe to repeat after a
   *  retryable failure; the hold stays open until released or cancelled. */
  prepare(deadlineMs?: number, signal?: AbortSignal): Promise<CredentialSwitchHoldPreparation>;
  /** After a successful apply: number the held frames from `messageSeq` + 1 (the server's apply
   *  frame already owns `messageSeq`). False, with the hold still open, when refused. */
  release(opts: { messageSeq: number }): boolean;
  /** Nothing was applied: number the held frames from the current tail and resume. */
  cancel(): void;
}

interface SwitchHoldState {
  state: "open" | "prepared" | "done";
  held: { msg: Omit<OutgoingMessage, "seq">; bytes: number; tombstoned: boolean }[];
  bytes: number;
}

/** Cap on the seqs {@link MessageBatcher.tombstonedSeqs} remembers. */
const MAX_TOMBSTONE_SEQS = 1024;

/** Issue #4842: the largest an optional frame may be on the wire (sanitized and redacted form). A
 *  larger one is dropped at emit() without consuming a seq. Small enough that the companion rule's
 *  extra bytes stay far under the server's 1 MiB cap. */
export const OPTIONAL_MAX_BYTES = 4 * 1024;

/** Widest signed-32-bit seq, used as the placeholder when measuring an optional frame before it is numbered. */
const PLACEHOLDER_SEQ = 0x7fffffff;

/**
 * PRD #4322 D33: whether a message fits ONE budget of PAYLOAD_WALK_LIMITS, answered before anything reads it more than the
 * walk does: its payload, then the kind/agent/agent_instance/agent_label strings against what the payload left of the node
 * and string budgets.
 */
function withinPayloadBound(msg: EmittedMessage): boolean {
  const walked = boundedWalk(msg.payload, PAYLOAD_WALK_LIMITS);
  if (!walked.ok) return false;
  const siblings = [msg.kind, msg.agent, msg.agentInstance, msg.agentLabel].filter((s) => s !== undefined);
  return boundedWalk(siblings, {
    maxDepth: 1,
    maxNodes: PAYLOAD_WALK_LIMITS.maxNodes - walked.nodes,
    maxStringUnits: PAYLOAD_WALK_LIMITS.maxStringUnits - walked.stringUnits,
  }).ok;
}

export class MessageBatcher {
  private reservation: TransportReservation | undefined;
  private switchHold: SwitchHoldState | undefined;
  private readonly credentialEpochsNegotiated: () => boolean;
  private buffer: Buffered[] = [];
  /** Consecutive FAILED flushes; drives the backoff delay and resets on any 2xx. */
  private consecutiveFailures = 0;
  /** When the current unbroken run of failures started, for the transient trip. */
  private failingSince: number | undefined;
  /** Terminal: the breaker tripped. Nothing flushes again. */
  private tripped = false;
  private tripReason: string | undefined;
  /** Cap on the NEXT prefix's message count, set when a 413 says to split. */
  private splitLimit: number | undefined;
  /** PRD #1391 M2: SPILLED mode — the flush target is the outbox, not the network.
   *  Entered after `transientTripMs` of unbroken transient failures (instead of
   *  tripping); left only by {@link rearm} once the outbox has drained. */
  private spilled = false;
  /** Issue #4842: sticky; set when the batcher first spills, never cleared by rearm. */
  private everSpilled = false;
  /** PRD #1391 M2: the [first,last] seq range of messages the spill buffer cap has
   *  dropped and not yet written as a range record. The next spill flush writes ONE
   *  durable range record covering it; {@link rearm} materialises any remainder as
   *  network tombstones so the re-armed stream stays contiguous. */
  private pendingRangeFirst: number | undefined;
  private pendingRangeLast: number | undefined;
  private readonly outbox: Outbox | undefined;
  private readonly generation: number;
  private readonly transientTripMs: number;
  private readonly spillBufferBytes: number;
  private permanentFailureHandler: ((info: PermanentFailureInfo) => void | Promise<void>) | undefined;
  /** PRD #1391 Run B M3 (D5): the promise the async permanent-failure handler returns, captured at
   *  {@link trip} so the executor can AWAIT the handler's durable `failed` journal + abort before it
   *  finalizes — the split-brain fix (a completion that races the permanent failure can never reverse
   *  the first durable winner). Undefined until the breaker trips; never rejects (trip guards it). */
  private permanentFailureSettled: Promise<void> | undefined;
  private seq: number;
  private readonly tombstoned = new Set<number>();
  private tombstoneOverflow = false;
  /** Issue #4842: seqs of optional frames replaced by a marker. Kept apart from {@link tombstoned}
   *  so a checkpoint's replacement never reads as lost required content (tombstonedSeqs() consumers). */
  private readonly optionalTombstoned = new Set<number>();
  private optionalTombstoneOverflow = false;
  /** Issue #4842: consecutive failures of POSTs that carried only optional frames. Drives backoff
   *  only (see nextDelayMs); never the breaker or the spill clock. */
  private optionalFailures = 0;
  /** Issue #4842: highest seq such that every seq up to it was acknowledged over the network. Starts
   *  at the claim's last_seq; advances only on a successful network post that is contiguous with it. */
  private delivered: number;
  /** Issue #4842: the batch of the network POST currently in flight (or being failure-handled). */
  private postingBatch: Buffered[] | undefined;
  /** Seqs written to the outbox (bounded like {@link tombstoned}). Never cleared: a retired
   *  segment does not prove the original payload arrived, since replay may tombstone it. */
  private readonly journalOnly = new Set<number>();
  private journalOnlyOverflow = false;
  private timer: NodeJS.Timeout | undefined;
  private flushing = false;
  private closed = false;
  /** The currently running flush, if any, so close() can await it. */
  private inFlight: Promise<void> | undefined;
  /** Cancels the current post even when a timer, rather than close(), started it. */
  private inFlightAbort: AbortController | undefined;
  /** Issue #5263: which target the current {@link inFlight} send writes to. */
  private inFlightKind: "network" | "spill" | undefined;
  /** Issue #5263: true from the current network send's first POST failure (set at the top of doFlush's catch)
   *  until a new send starts (cleared only in flushMessages). Send-scoped, not per POST, so an in-send retry
   *  never hides it: {@link flushJoined} stops on a failure of that send it entered after, even one whose retry
   *  is still in flight. */
  private postingFailed = false;
  /** Issue #5263: bumped each time {@link flushMessages} starts a send, so {@link flushJoined} can tell the send it
   *  selected from a later replacement. */
  private sendGen = 0;
  /** Issue #5263: {@link flushJoined} waiters, resolved by doFlush when their seq is acknowledged in a POST
   *  ("acked") or when a failure/the send's end makes the wait moot ("ended"). */
  private readonly ackWaiters = new Set<{ seq: number; resolve: (r: "acked" | "ended") => void }>();

  /** Issue #2014: the run's usage-tail sender. Executors record into it (RunContext.usage); this
   *  batcher is its single drain owner (flush and close). */
  readonly usage: UsageRecorder;

  /** Scrubs known secrets from every payload before it leaves the worker. */
  private readonly redact: PayloadRedactor;
  /**
   * Scrubs known secrets from the top-level STRING fields that ride beside the
   * payload. `redact` walks a payload object and never sees its siblings, so
   * without this an `agent_label` — free, model-authored prose (PRD #99) — would
   * reach Postgres, the /api/ws frame, the browser and `uzi run logs` unscrubbed.
   * That is precisely the class redact.ts exists for: the OAuth token lives in
   * the agent subprocess env as CLAUDE_CODE_OAUTH_TOKEN, and payload scrubbing is
   * the defense-in-depth net behind the guardrails' credential-read denial.
   */
  private readonly redactText: TextRedactor;
  /** PRD #4322 D33: the key check of a provider-bound batcher over one envelope (see {@link MessageBatcherOptions.providerKeyForms}). */
  private readonly providerCheck: ((envelope: unknown) => boolean) | undefined;
  private readonly onProviderRefusal: (() => void) | undefined;

  constructor(
    private readonly client: WorkerClient,
    private readonly runId: string,
    lastSeq: number,
    private readonly batchMs: number,
    private readonly log: Logger,
    redact?: PayloadRedactor,
    redactText?: TextRedactor,
    opts: MessageBatcherOptions = {},
  ) {
    this.seq = lastSeq;
    this.delivered = lastSeq;
    this.redact = redact ?? ((p) => p);
    this.redactText = redactText ?? ((s) => s);
    this.permanentFailureHandler = opts.onPermanentFailure;
    this.credentialEpochsNegotiated = opts.credentialEpochsNegotiated ?? (() => false);
    this.outbox = opts.outbox;
    this.generation = opts.generation ?? 0;
    this.transientTripMs = opts.transientTripMs ?? TRANSIENT_TRIP_MS;
    this.spillBufferBytes = opts.spillBufferBytes ?? 2 * 1024 * 1024;
    this.providerCheck = opts.providerKeyForms === undefined ? undefined : makeProviderSerializationCheck(opts.providerKeyForms);
    this.onProviderRefusal = opts.onProviderRefusal;
    this.usage = new UsageRecorder({ client, runId, claimGeneration: this.generation, log, redactText: this.redactText });
  }

  /** The newest session-cumulative `modelUsage` reading as an old_cumulative map (see
   *  oldCumulativeFromModelUsage); undefined before any such result frame and after a fresh session. */
  private sessionCumulative: Record<string, number> | undefined;

  /** The last known cumulative reading of the current session, for the in-place credential switch's
   *  apply. Informational only. */
  lastSessionCumulative(): Record<string, number> | undefined {
    return this.sessionCumulative === undefined ? undefined : { ...this.sessionCumulative };
  }

  private captureSessionCumulative(msg: EmittedMessage): void {
    const p = msg.payload;
    if (p["event"] === "init" && p["fresh_session"] === true) {
      // A new session starts a new cumulative count.
      this.sessionCumulative = undefined;
    } else if (p["event"] === "result" && p["usage_basis"] === "session_cumulative" &&
        (msg.kind === "status" || msg.kind === "error")) {
      this.sessionCumulative = oldCumulativeFromModelUsage(p["modelUsage"], this.log);
    }
  }

  /**
   * Issue #5263: {@link emit}, returning the seq the message was numbered under, or undefined when it consumed
   * none (closed, dropped optional, provider refusal) or was numbered later (held under a transport reservation
   * or a credential-switch hold). Callers pass the seq to {@link flushJoined}.
   */
  emitNumbered(msg: EmittedMessage): number | undefined {
    const before = this.seq;
    this.emit(msg);
    return this.seq === before + 1 ? this.seq : undefined;
  }

  emit(msg: EmittedMessage): void {
    if (this.closed) {
      // A post-close emit CANNOT be delivered — close() has already drained — but
      // it must not vanish silently. All three runner paths reach here: the success
      // path closes the batcher and then reports terminal state, and a throw from
      // that report lands in a catch that emits an `error` frame into the closed
      // batcher (`runner.ts`, and the same shape in `chat-runner.ts`). A silently
      // dropped error frame is precisely the class of failure this PRD exists to
      // remove, so say so. The information still reaches the product through
      // `reportState`'s `failure_reason`; what would be lost is the operator's
      // ability to see that it happened.
      this.log.warn("run message emitted after the batcher closed; not delivered", {
        run_id: this.runId,
        kind: msg.kind,
        agent: msg.agent,
      });
      return;
    }
    // PRD #4322 D33: a provider-bound batcher refuses a message BEFORE anything else happens to it, so a refusal
    // consumes no seq (the stream stays gapless), logs nothing of the message, and reaches no hold, buffer, outbox or
    // transport. The optional branch below runs after it, for a guarded batcher too: its own pre-clamp size probe is kept.
    let guarded: { out: OutgoingMessage; counts: SanitizeCounts } | undefined;
    if (this.providerCheck !== undefined) {
      guarded = this.providerEnvelope(msg, this.providerCheck);
      if (guarded === undefined) return;
    }
    // Issue #4842: an over-size optional frame is dropped BEFORE a seq is consumed, so the stream
    // stays gapless. Measured in its sanitized, redacted wire form with the widest placeholder seq.
    if (msg.optional === true) {
      const wireBytes = this.optionalWireBytes(msg);
      if (wireBytes > OPTIONAL_MAX_BYTES) {
        this.log.warn("optional run message too large; dropped without a seq", {
          run_id: this.runId,
          kind: msg.kind,
          agent: msg.agent,
          bytes: wireBytes,
          optional_max_bytes: OPTIONAL_MAX_BYTES,
        });
        return;
      }
      // At most one optional item is ever outstanding (buffered or in flight), and none while the
      // batcher is spilled or tripped: a dropped optional consumes no seq, so the stream stays gapless
      // and the optional class cannot grow the buffer past the spill cap during an outage. Not
      // gated on reservation/switchHold: held frames lose the optional flag and travel as required.
      if (this.tripped || this.spilled || this.optionalOutstanding()) {
        this.log.warn("optional run message dropped without a seq; another optional is outstanding or the batcher cannot take it", {
          run_id: this.runId,
          kind: msg.kind,
          agent: msg.agent,
          tripped: this.tripped,
          spilled: this.spilled,
        });
        return;
      }
    }
    this.captureSessionCumulative(msg);
    if (!this.reservation && !this.switchHold) this.seq += 1;
    // The final envelope: a guarded batcher built it above, with a placeholder seq, and it is the very object checked.
    let out: OutgoingMessage;
    let counts: SanitizeCounts;
    if (guarded !== undefined) {
      ({ out, counts } = guarded);
      out.seq = this.seq;
    } else {
      counts = emptyCounts();
      out = this.buildEnvelope(msg, this.seq, counts);
    }
    // Count and log every strip, so a NUL-emitting tool stays visible rather than
    // being silently laundered (PRD #108, Risk "sanitation hiding a real bug").
    if (countsTotal(counts) > 0) {
      this.log.warn("stripped codepoints Postgres cannot store from a run message", {
        run_id: this.runId,
        seq: this.seq,
        kind: msg.kind,
        nul: counts.nul,
        unpaired_surrogate: counts.surrogate,
      });
    }
    // PRD #108 M3: measure the wire size ONCE, here, so no flush re-serialises and
    // the size survives the re-buffer on failure. A message above the HARD cap can
    // never be delivered at any batch size, so it is tombstoned right here — which
    // deletes the unsplittable-oversize case from the flush state machine entirely.
    // A frame held under a reservation or a credential-switch hold loses its optional flag (held
    // frames carry no per-item flag): it is treated as required traffic, the conservative direction.
    let item: Buffered = { msg: out, bytes: messageBytes(out), ...(msg.optional === true ? { optional: true as const } : {}) };
    if (item.bytes > MAX_MESSAGE_BYTES) {
      this.log.warn("run message too large for the api to accept; replaced with a marker", {
        run_id: this.runId,
        seq: out.seq,
        kind: out.kind,
        bytes: item.bytes,
        max_message_bytes: MAX_MESSAGE_BYTES,
      });
      item = tombstone(item, "message_truncated", "the api cannot accept a message this large", this.redactText);
      // A held frame has no seq yet; releaseSwitchHold records its tombstone once it is numbered.
      if (!this.switchHold) this.recordTombstone(out.seq);
    }
    // Every outgoing run message passes through here — the single chokepoint for
    // dumping raw frames to the operator's `docker logs` at debug level (PRD #11
    // §4). Log the redacted payload (the child logger's SecretRegistry scrubs the
    // serialized line a second time); UZI_LOG_LEVEL=debug turns it on, info stays
    // terse. The browser never shows raw JSON — this is the debug surface.
    this.log.debug("run event", { seq: out.seq, kind: out.kind, agent: out.agent, payload: out.payload });
    if (this.reservation) {
      const r = this.reservation;
      // Reserve space for the eventual signed32-bit sequence without assigning it.
      const bytes = item.bytes + 10;
      if (r.state === "failed") throw new CandidateReservationRefusedError(r.failureReason);
      if (r.bytes + bytes > this.spillBufferBytes) {
        r.failureReason = "overflow";
        r.state = "failed";
        r.abort.abort();
        throw new Error("candidate transport reservation refused an event");
      }
      const { seq: _seq, ...held } = item.msg;
      r.held.push({ msg: held, bytes });
      r.bytes += bytes;
      return;
    }
    if (this.switchHold) {
      const h = this.switchHold;
      const bytes = item.bytes + 10; // room for the eventual signed32-bit seq
      if (h.bytes + bytes > this.spillBufferBytes) throw new Error("credential switch hold refused an event");
      const { seq: _seq, ...held } = item.msg;
      h.held.push({ msg: held, bytes, tombstoned: item.tombstoned === true });
      h.bytes += bytes;
      return;
    }
    // PRD #1391 M2: while SPILLED, cap the in-memory buffer. A message that would push
    // it over the cap is DROPPED and folded into a pending range record the next spill
    // flush writes durably (never a per-frame sync, never unbounded memory). The first
    // message is always kept (an empty buffer), mirroring takePrefix's exemption, so a
    // lone over-cap message is spilled rather than silently lost. When NOT spilled the
    // buffer stays unbounded exactly as today.
    if (this.spilled && this.buffer.length > 0 && this.bufferedBytes() + item.bytes > this.spillBufferBytes) {
      this.foldIntoPendingRange(out.seq);
      // The range later leaves undeliveredFromSeq (journaled as a loss record, or replaced by
      // network markers after rearm), so tombstone the seq now: it was never delivered.
      this.recordTombstone(out.seq);
      this.log.warn("spill buffer cap reached; dropped a message into a pending range record", {
        run_id: this.runId,
        seq: out.seq,
        cap_bytes: this.spillBufferBytes,
      });
      this.scheduleFlush();
      return;
    }
    this.buffer.push(item);
    if (item.optional !== true) {
      // Issue #4842: a required emission ends the optional backoff and replaces an armed
      // optional-only backoff timer with the normal cadence (a required frame must not wait out a
      // checkpoint's backoff). A required backoff (consecutiveFailures) stays.
      if (this.optionalFailures > 0 && this.consecutiveFailures === 0 && this.timer) {
        clearTimeout(this.timer);
        this.timer = undefined;
      }
      this.optionalFailures = 0;
    }
    this.scheduleFlush();
  }

  /**
   * The wire envelope of `msg` under `seq`: sanitized, redacted, clamped and stamped with its attribution. Both emit() paths
   * build it here; `counts` collects what sanitation stripped, for the caller to log once the message is accepted.
   */
  private buildEnvelope(msg: EmittedMessage, seq: number, counts: SanitizeCounts): OutgoingMessage {
    // SANITIZE BEFORE REDACT, and the order is a security property, not a style
    // choice. The redactors are exact-substring matchers (`redact.ts`), so a secret
    // carrying an embedded NUL does not match and survives redaction — and
    // stripping the NUL afterwards would then reconstitute it in the clear, in the
    // payload, on the wire and in the browser. Stripping first means the redactor
    // sees the same bytes the server will.
    const sanitized = sanitizePayload(msg.payload, counts);
    // `kind` and `agent` are worker-side vocabularies, not model output, but redaction
    // lives ONLY in the worker (the api never redacts), so an unscrubbed value reaches
    // Postgres, the /api/ws frame, the browser and `uzi run logs` in the clear. Scrub
    // both the same way agent_instance/agent_label are below — sanitize then redact —
    // so the treatment is symmetric and a future kind/agent source cannot re-open the
    // hole (PRD #108 B6). The kind cast is safe: kind is a closed vocabulary, so
    // scrubbing a legitimate value never changes it.
    const out: OutgoingMessage = {
      seq,
      kind: this.redactText(sanitizeText(msg.kind, counts)) as OutgoingMessage["kind"],
      payload: this.redact(sanitized),
    };
    // Clamp only after whole-input sanitation and redaction, so a secret crossing
    // the cutoff is matched in full. Classification uses the worker-authored event.
    if (msg.kind === "status" && msg.payload["event"] === "draft_plan_capture" && typeof out.payload["plan_md"] === "string") {
      const full = out.payload["plan_md"];
      out.payload["plan_md"] = clampUtf8Bytes(full, 32_768);
      out.payload["truncated"] = out.payload["plan_md"] !== full;
    }
    if (msg.credentialEpochOrdinal !== undefined && msg.credentialEpochOrdinal > 0 &&
        this.credentialEpochsNegotiated()) out.credential_epoch_ordinal = msg.credentialEpochOrdinal;
    if (msg.agent !== undefined) out.agent = this.redactText(sanitizeText(msg.agent, counts));
    // PRD #99: copied the same way as `agent` — present only when the frame had
    // them, so the API's pgText("") maps absence to SQL NULL rather than "".
    // Both go through redactText: they are top-level siblings of the payload, so
    // `redact` (which walks INSIDE a payload object) never touches them.
    // agent_label is the one that matters — free model-authored prose. An
    // SDK-minted `toolu_*` id cannot hold a secret, but it is scrubbed too so the
    // treatment is symmetric and a future id format cannot re-open the hole.
    // Same order for the siblings: `agent_label` is free model-authored prose and
    // Postgres `text` cannot hold a NUL any more than `jsonb` can, so a NUL here
    // wedges a run entirely outside a payload-only fix.
    if (msg.agentInstance !== undefined) out.agent_instance = this.redactText(sanitizeText(msg.agentInstance, counts));
    if (msg.agentLabel !== undefined) out.agent_label = this.redactText(sanitizeText(msg.agentLabel, counts));
    return out;
  }

  /**
   * PRD #4322 D33: a provider-bound batcher's gate on one message. The message is bounded first, so nothing sanitizes or
   * redacts a payload past the walk limits; its final envelope is then built ONCE (under a placeholder seq) and goes through
   * makeProviderSerializationCheck: each decoded string and member name of it (the kind/agent/agent_instance/agent_label strings
   * included), its JSON.stringify, and that text with Go's HTML escapes written out. The decoded check cannot see a key whose
   * spelling starts in an escape the serializer wrote (a backslash-n, a Go backslash-u0026), which only the serialization holds.
   * The raw halves read this one envelope's whole JSON.stringify, under a placeholder seq, so a key spanning a member name and its value
   * in it is read too. Only a spelling in a serialization the worker never sees (the real seq in place of the placeholder, two messages
   * in one POST, the api's field order, a jsonb reorder) is out of their reach, and the key-shape rule closes those: the runner refuses
   * such a key up front (providerKeyShapeRefusal). The checks follow the production redaction, which masks the PAT and the other secrets without
   * rescanning, so they see a key that redaction assembled. A pass returns that envelope for emit() to number and carry on with,
   * with no second sanitize or redact; a refusal returns undefined, tells the runner and logs nothing of the message.
   */
  private providerEnvelope(msg: EmittedMessage, check: (envelope: unknown) => boolean): { out: OutgoingMessage; counts: SanitizeCounts } | undefined {
    const refuse = (reason: "over_bound" | "key_form"): undefined => {
      this.log.warn("provider-bound run message refused; not delivered", { run_id: this.runId, reason });
      this.onProviderRefusal?.();
      return undefined;
    };
    if (!withinPayloadBound(msg)) return refuse("over_bound");
    const counts = emptyCounts();
    const out = this.buildEnvelope(msg, PLACEHOLDER_SEQ, counts);
    return check(out) ? refuse("key_form") : { out, counts };
  }

  /** Issue #4842: whether an optional item is still undelivered, buffered or in the POST in flight. */
  private optionalOutstanding(): boolean {
    return this.buffer.some((b) => b.optional === true) ||
      (this.postingBatch?.some((b) => b.optional === true) ?? false);
  }

  /** Issue #4842: the wire size of an optional frame, measured the way emit() builds it but with a
   *  placeholder seq and without consuming one. */
  private optionalWireBytes(msg: EmittedMessage): number {
    const counts = emptyCounts();
    const probe: OutgoingMessage = {
      seq: PLACEHOLDER_SEQ,
      kind: this.redactText(sanitizeText(msg.kind, counts)) as OutgoingMessage["kind"],
      payload: this.redact(sanitizePayload(msg.payload, counts)),
    };
    if (msg.credentialEpochOrdinal !== undefined && msg.credentialEpochOrdinal > 0 &&
        this.credentialEpochsNegotiated()) probe.credential_epoch_ordinal = msg.credentialEpochOrdinal;
    if (msg.agent !== undefined) probe.agent = this.redactText(sanitizeText(msg.agent, counts));
    if (msg.agentInstance !== undefined) probe.agent_instance = this.redactText(sanitizeText(msg.agentInstance, counts));
    if (msg.agentLabel !== undefined) probe.agent_label = this.redactText(sanitizeText(msg.agentLabel, counts));
    return messageBytes(probe);
  }

  /** Sum of the buffered messages' wire bytes (the spill-buffer-cap accounting). */
  private bufferedBytes(): number {
    let total = 0;
    for (const b of this.buffer) total += b.bytes;
    return total;
  }

  /** Extend the pending dropped-range to include `seq` (the spill-buffer-cap drop). */
  private foldIntoPendingRange(seq: number): void {
    if (this.pendingRangeFirst === undefined || this.pendingRangeLast === undefined) {
      this.pendingRangeFirst = seq;
      this.pendingRangeLast = seq;
      return;
    }
    if (seq < this.pendingRangeFirst) this.pendingRangeFirst = seq;
    if (seq > this.pendingRangeLast) this.pendingRangeLast = seq;
  }

  /** Whether a candidate transport reservation is installed. A cancelled (failed) reservation stays
   * installed for the batcher's lifetime: releaseReservation refuses it, and close()/trip() never
   * clear it. A credential-switch hold opened around a reservation therefore stays open for the
   * rest of the flight. Read-only. */
  hasCandidateReservation(): boolean {
    return this.reservation !== undefined;
  }

  /** Synchronously stop sequence assignment before a candidate submission.
   * Preparation owns no service loop. Its deadline bounds requests; one failed
   * ACK ends the attempt and retains the reservation and original replay.
   */
  reserveCandidateTransport(): CandidateStorageReservation {
    if (this.reservation || this.switchHold || this.closed || this.tripped ||
      !Number.isSafeInteger(this.generation) || this.generation <= 0 ||
      !Number.isInteger(this.seq) || this.seq < 0 || this.seq > 0x7fffffff)
      throw new Error("candidate transport cannot be reserved");
    const r: TransportReservation = {
      tail: this.seq, state: "held", abort: new AbortController(), held: [], bytes: 0, submitted: false,
      outboxPending: new Set(this.outbox?.pendingDeliveryIdentities(this.runId)),
    };
    this.reservation = r;
    if (this.timer) clearTimeout(this.timer);
    this.timer = undefined;
    return {
      prepare: (deadlineMs = 3000, signal) => {
        if (!Number.isSafeInteger(deadlineMs) || deadlineMs < 0)
          throw new RangeError("candidate transport deadline must be a nonnegative safe integer");
        if (this.reservation !== r || r.abort.signal.aborted || r.state === "failed")
          return Promise.resolve({ prepared: false, tail: r.tail, permanent: true, reason: r.failureReason ?? "cancelled" });
        if (!r.preparing && !r.abort.signal.aborted && this.reservation === r) {
          r.state = "held";
          r.preparing = this.prepareReservation(r, deadlineMs, signal);
          const attempt = r.preparing;
          void attempt.then((result) => { if (!result.prepared && r.preparing === attempt) r.preparing = undefined; });
        }
        return r.preparing ?? Promise.resolve({ prepared: false, tail: r.tail, permanent: true, reason: "cancelled" });
      },
      markSubmitted: () => { r.submitted = true; },
      cancel: () => { if (this.reservation === r) { r.state = "failed"; r.failureReason ??= "cancelled"; r.abort.abort(); } },
      release: (proof) => {
        const p = proof?.reconciliation;
        if (!p || proof.lead_last_seq !== p.leadLastSeq ||
          !((proof.result === "candidate" && proof.candidate_generation === this.generation &&
            ["approve", "revise", "block", "failed"].includes(proof.verdict)) ||
            (proof.result === "parked" && ["", "approve", "revise", "block", "failed"].includes(proof.verdict)) ||
            (proof.result === "no_row" && proof.reason_class === "no_candidate" && !r.submitted)))
          return false;
        return this.releaseReservation(r, p);
      },
      releaseAppliedGate: (ack) => {
        if (!ack?.applied || ack.status !== "awaiting_approval" || ack.staleClaim ||
            !ack.reconciliation || ack.reconciliation.gateRevision < 1) return false;
        const cursor = ack.reconciliation.leadLastSeq;
        if (!Number.isSafeInteger(cursor) || cursor < 0 || cursor > 0x7fffffff) return false;
        return this.releaseReservation(r, { ...ack.reconciliation,
          leadLastSeq: r.submitted ? cursor : Math.max(cursor, r.tail) });
      },
      releaseAppliedStorage: (ack) => {
        if (!ack?.applied || ack.status !== "running" || ack.staleClaim || !ack.reconciliation) return false;
        // releaseReservation checks the claim generation, the settled proof and the cursor bounds.
        return this.releaseReservation(r, ack.reconciliation);
      },
    };
  }

  /** Issue #4201: stop numbering new frames until an in-place credential switch resolves. Refused
   *  (throws) when a candidate reservation or another hold exists, or the batcher is closed or
   *  tripped. New emits are buffered unnumbered under the reservation byte cap (an emit past it
   *  throws, as a reservation's does). */
  holdForCredentialSwitch(): CredentialSwitchHold {
    if (this.reservation || this.switchHold || this.closed || this.tripped ||
        !Number.isInteger(this.seq) || this.seq < 0 || this.seq > 0x7fffffff)
      throw new Error("credential switch hold cannot be taken");
    const h: SwitchHoldState = { state: "open", held: [], bytes: 0 };
    this.switchHold = h;
    const live = (): boolean => this.switchHold === h && h.state !== "done";
    return {
      prepare: async (deadlineMs = 3000, signal) => {
        if (!Number.isSafeInteger(deadlineMs) || deadlineMs < 0)
          throw new RangeError("credential switch deadline must be a nonnegative safe integer");
        if (!live()) return { prepared: false, reason: "cancelled" };
        const expiry = AbortSignal.any([AbortSignal.timeout(Math.max(0, Math.min(deadlineMs, 30_000))),
          ...(signal ? [signal] : [])]);
        const refusal = await this.proveSwitchTransport(deadlineMs, expiry, live);
        if (refusal) return { prepared: false, reason: refusal };
        h.state = "prepared";
        return { prepared: true };
      },
      release: ({ messageSeq }) => {
        if (!live() || h.state !== "prepared" || this.closed || this.tripped ||
            this.reservation || this.buffer.length !== 0 || this.pendingRangeFirst !== undefined ||
            !Number.isSafeInteger(messageSeq) || messageSeq < this.seq || messageSeq > 0x7fffffff ||
            messageSeq + h.held.length > 0x7fffffff) return false;
        // The server's apply frame owns the seqs up to messageSeq; everything before the hold was
        // proven delivered by prepare(), so delivery is contiguous across it.
        if (this.delivered === this.seq) this.delivered = messageSeq;
        this.seq = messageSeq;
        this.endSwitchHold(h);
        return true;
      },
      cancel: () => { if (live()) this.endSwitchHold(h); },
    };
  }

  /** Number the held frames from the current tail, hand them to the buffer and end the hold. */
  private endSwitchHold(h: SwitchHoldState): void {
    for (const item of h.held) {
      const msg: OutgoingMessage = { ...item.msg, seq: ++this.seq };
      if (item.tombstoned) this.recordTombstone(msg.seq);
      this.buffer.push({ msg, bytes: messageBytes(msg), ...(item.tombstoned ? { tombstoned: true } : {}) });
    }
    h.held = [];
    h.state = "done";
    if (this.switchHold === h) this.switchHold = undefined;
    if (this.buffer.length) this.scheduleFlush();
  }

  /** The refusal reason, or undefined when everything numbered so far is delivered and the outbox
   *  and usage tail are empty. Flush attempts that make no progress are bounded. */
  private async proveSwitchTransport(
    deadlineMs: number, expiry: AbortSignal, live: () => boolean,
  ): Promise<CredentialSwitchHoldPreparation["reason"] | undefined> {
    const unavailable = (): boolean => expiry.aborted || !live() || this.closed || this.tripped ||
      this.reservation !== undefined || this.outbox?.isDisabled() === true;
    try {
      await this.inFlight;
      if (unavailable()) return live() ? "unavailable" : "cancelled";
      if (this.spilled) return "spilled";
      if (!await this.usage.drainConfirmed(Math.min(deadlineMs, 3000), expiry)) return "usage_unconfirmed";
      let failed = 0;
      while (this.buffer.length > 0 || this.pendingRangeFirst !== undefined) {
        if (unavailable()) return live() ? "unavailable" : "cancelled";
        if (this.spilled) return "spilled";
        const before = this.buffer.length + this.pendingRangeWidth();
        await this.flushMessages(expiry);
        await this.inFlight;
        if (this.buffer.length + this.pendingRangeWidth() < before) continue;
        if (++failed >= CLOSE_MAX_FAILED_ATTEMPTS) return "unflushed";
      }
      if (unavailable()) return live() ? "unavailable" : "cancelled";
      if (this.spilled) return "spilled";
      if (this.outbox?.hasUndrainedMessages(this.runId)) return "outbox_undrained";
      if (!await this.usage.drainConfirmed(Math.min(deadlineMs, 3000), expiry)) return "usage_unconfirmed";
      if (unavailable()) return live() ? "unavailable" : "cancelled";
      return undefined;
    } catch {
      return "unavailable";
    }
  }

  private releaseReservation(r: TransportReservation, p: PlanCrossCheckReconciliation): boolean {
    const tail = p.leadLastSeq;
    if (this.reservation !== r || r.state !== "prepared" || this.closed || this.tripped ||
        r.abort.signal.aborted || r.outboxPending.size !== 0 || r.replay ||
        this.buffer.length !== 0 || this.pendingRangeFirst !== undefined ||
        this.outbox?.isDisabled() || this.outbox?.hasUndrainedMessages(this.runId) ||
        this.usage.inactive || this.usage.hasUnconfirmedLoss ||
        p.claimGeneration !== this.generation || !Number.isSafeInteger(p.claimGeneration) || p.claimGeneration <= 0 ||
        p.planCrossCheckSettled !== true || !Number.isInteger(tail) ||
        tail < r.tail || tail > 0x7fffffff || tail + r.held.length > 0x7fffffff) return false;
    if (this.delivered === this.seq) this.delivered = tail; // the server's frames own the gap
    this.seq = tail;
    for (const item of r.held) {
      const msg = { ...item.msg, seq: ++this.seq };
      this.buffer.push({ msg, bytes: messageBytes(msg) });
    }
    this.reservation = undefined;
    this.spilled = false;
    this.consecutiveFailures = 0;
    this.failingSince = undefined;
    this.splitLimit = undefined;
    if (this.buffer.length) this.scheduleFlush();
    return true;
  }

  private async prepareReservation(
    r: TransportReservation,
    deadlineMs: number, signal?: AbortSignal,
  ): Promise<CandidateTransportPreparation> {
    const expiry = AbortSignal.any([r.abort.signal,
      AbortSignal.timeout(Math.max(0, Math.min(deadlineMs, 30_000))),
      ...(signal ? [signal] : [])]);
    let usageUnconfirmed = false;
    const failed = (): boolean => r.state === "failed";
    const abortOwned = (): void => { this.inFlightAbort?.abort(); };
    expiry.addEventListener("abort", abortOwned, { once: true });
    try {
      if (expiry.aborted) abortOwned();
      await this.inFlight;
      if (r.ownedAttemptFailed) {
        r.ownedAttemptFailed = false;
        throw new Error("owned request failed");
      }
      if (expiry.aborted || failed() || this.closed || this.tripped ||
        this.outbox?.isDisabled()) throw new Error("reservation unavailable");
      if (!await this.usage.drainConfirmed(Math.min(deadlineMs, 3000), expiry)) {
        usageUnconfirmed = true;
        throw new Error("usage not ACK-proven");
      }
      if (this.outbox) {
        const result = await this.outbox.drainRun(this.runId, async (msgs, generation) => {
          if (generation !== this.generation || msgs.some((m) => m.seq > r.tail)) {
            r.failureReason = "ownership_unknown";
            r.abort.abort();
            throw new Error("unproven durable generation/tail");
          }
          expiry.throwIfAborted();
          await this.client.postMessages(this.runId, msgs, generation, expiry);
        }, (identity) => { r.outboxPending.delete(identity); }, expiry);
        const remaining = new Set(this.outbox.pendingDeliveryIdentities(this.runId));
        if ([...r.outboxPending].some((identity) => !remaining.has(identity)) ||
          result.staleRetired !== 0) {
          r.failureReason = "ownership_unknown";
          r.abort.abort(); // External disappearance supplies no delivery receipt.
          throw new Error("outbox retirement not ACK-proven");
        }
        if (!result.retired || r.outboxPending.size !== 0 || this.outbox.isDisabled() ||
          this.outbox.hasUndrainedMessages(this.runId))
          throw new Error("outbox not ACK-proven");
      }
      // Existing ranges retain their assigned sequence and bounded tombstone replay.
      // Every prefix is sent once per preparation, with no poison replacement.
      while (this.buffer.length || this.pendingRangeFirst !== undefined) {
        if (expiry.aborted || failed() || this.closed) throw new Error("cancelled");
        if (!this.buffer.length) this.refillPendingRangeChunk();
        const batch = r.replay ?? this.takePrefix();
        if (r.replay) this.buffer.splice(0, batch.length);
        try {
          await this.client.postMessages(this.runId, batch.map((b) => b.msg), this.generation, expiry);
          r.replay = undefined;
          this.noteDelivered(batch.map((b) => b.msg));
        } catch (err) {
          r.replay = batch;
          this.buffer = batch.concat(this.buffer);
          throw err;
        }
      }
      if (!await this.usage.drainConfirmed(Math.min(deadlineMs, 3000), expiry)) {
        usageUnconfirmed = true;
        throw new Error("usage not ACK-proven");
      }
      if (expiry.aborted || failed() || this.closed || this.outbox?.isDisabled())
        throw new Error("cancelled or unavailable");
      r.state = "prepared";
      return { prepared: true, tail: r.tail };
    } catch {
      const permanent = r.abort.signal.aborted || this.closed || this.tripped ||
        this.outbox?.isDisabled() === true || this.usage.inactive || this.usage.hasUnconfirmedLoss;
      if (permanent) {
        r.state = "failed";
        r.failureReason ??= this.outbox?.isDisabled() ? "outbox_unavailable" :
          this.usage.inactive || this.usage.hasUnconfirmedLoss ? "usage_unconfirmed" : "cancelled";
        r.abort.abort();
      } else r.state = "held";
      return { prepared: false, tail: r.tail, permanent,
        reason: r.failureReason ?? (usageUnconfirmed ? "usage_unconfirmed" : "retryable") };
    } finally {
      expiry.removeEventListener("abort", abortOwned);
    }
  }

  /** Highest seq assigned so far (for pinning / diagnostics). */
  currentSeq(): number {
    return this.seq;
  }

  /** Lowest seq still buffered or in the pending range (neither delivered nor journaled), or
   *  undefined when nothing is waiting. After close() returns nothing is in flight. A spilled
   *  batcher's close journals its tail to the outbox, so those seqs read as handed off here even
   *  though a later outbox replay may still tombstone them. Read-only. */
  undeliveredFromSeq(): number | undefined {
    let lowest = this.pendingRangeFirst;
    for (const b of this.buffer) {
      if (lowest === undefined || b.msg.seq < lowest) lowest = b.msg.seq;
    }
    return lowest;
  }

  /** Issue #4842: highest seq through which every seq was acknowledged over the NETWORK, starting at
   *  the claim's `last_seq`. Advances on each successful network post (normal, bisect sub-batch,
   *  replacement marker, pending-range chunk) that is contiguous with it; never on outbox journaling.
   *  After a spill the journaled seqs are never acknowledged here, so it stops short of them for the
   *  rest of the flight. Read-only. */
  deliveredThroughSeq(): number {
    return this.delivered;
  }

  /** Issue #4842: lowest not-yet-delivered NON-optional seq across the in-flight batch, the buffer and
   *  the pending dropped-range (journaled seqs count as handed off, as in {@link undeliveredFromSeq}),
   *  or undefined. A replacement marker and a range tombstone are required traffic, so they count. */
  undeliveredRequiredFromSeq(): number | undefined {
    let lowest = this.pendingRangeFirst;
    for (const list of [this.postingBatch ?? [], this.buffer]) {
      for (const b of list) {
        if (b.optional === true) continue;
        if (lowest === undefined || b.msg.seq < lowest) lowest = b.msg.seq;
      }
    }
    return lowest;
  }

  /** Issue #4842: seqs of optional frames that were replaced by a marker. Bounded like
   *  {@link tombstonedSeqs} and entirely separate from it. Read-only. */
  optionalTombstonedSeqs(): { seqs: ReadonlySet<number>; overflow: boolean } {
    return { seqs: this.optionalTombstoned, overflow: this.optionalTombstoneOverflow };
  }

  private recordOptionalTombstone(seq: number): void {
    if (this.optionalTombstoned.has(seq)) return;
    if (this.optionalTombstoned.size >= MAX_TOMBSTONE_SEQS) {
      this.optionalTombstoneOverflow = true;
      return;
    }
    this.optionalTombstoned.add(seq);
  }

  /** Record a replaced item in the set its class belongs to: an optional original goes to the
   *  optional set, never to {@link tombstoned}. */
  private recordReplacement(item: Buffered): void {
    if (item.optional === true) this.recordOptionalTombstone(item.msg.seq);
    else this.recordTombstone(item.msg.seq);
  }

  /** Advance {@link deliveredThroughSeq} for an acknowledged network post of `msgs`, only when it is
   *  contiguous with (or overlaps) what is already delivered. */
  private noteDelivered(msgs: readonly { seq: number }[]): void {
    if (msgs.length === 0) return;
    const first = msgs[0]!.seq;
    const last = msgs[msgs.length - 1]!.seq;
    if (first <= this.delivered + 1 && last > this.delivered) this.delivered = last;
  }

  /** Seqs whose content was replaced by a tombstone (emit-time oversize, a single message the api
   *  rejected as too large (413), a permanently rejected single message, a bisected poison). Bounded: past {@link MAX_TOMBSTONE_SEQS} entries the set
   *  stops growing and `overflow` is set. Read-only. */
  tombstonedSeqs(): { seqs: ReadonlySet<number>; overflow: boolean } {
    return { seqs: this.tombstoned, overflow: this.tombstoneOverflow };
  }

  /** Seqs whose only delivery evidence is the outbox journal: written while spilled or by a
   *  spilled close. A later drain never removes them, because replay may deliver a tombstone in
   *  place of the original. Bounded: past {@link MAX_TOMBSTONE_SEQS} entries the set stops
   *  growing and `overflow` is set. Read-only. */
  journalOnlySeqs(): { seqs: ReadonlySet<number>; overflow: boolean } {
    return { seqs: this.journalOnly, overflow: this.journalOnlyOverflow };
  }

  private recordJournalOnly(msgs: readonly OutgoingMessage[]): void {
    for (const m of msgs) {
      if (this.journalOnly.has(m.seq)) continue;
      if (this.journalOnly.size >= MAX_TOMBSTONE_SEQS) { this.journalOnlyOverflow = true; return; }
      this.journalOnly.add(m.seq);
    }
  }

  private recordTombstone(seq: number): void {
    if (this.tombstoned.has(seq)) return;
    if (this.tombstoned.size >= MAX_TOMBSTONE_SEQS) {
      this.tombstoneOverflow = true;
      return;
    }
    this.tombstoned.add(seq);
  }

  /** True once the breaker has tripped and nothing more will be delivered. */
  isTripped(): boolean {
    return this.tripped;
  }

  /** True while the batcher is SPILLING to the outbox rather than the network (PRD
   *  #1391 M2). Observability for the drainer/tests; the flush target follows it. */
  isSpilled(): boolean {
    return this.spilled;
  }

  /** Issue #4842: whether the batcher has EVER spilled this flight (sticky across {@link rearm}). */
  hasEverSpilled(): boolean {
    return this.everSpilled;
  }

  /** Buffered-item count. Observability for the drainer/tests (mirrors {@link isSpilled}). */
  bufferedCount(): number {
    return this.buffer.length;
  }

  /**
   * PRD #1391 M2: return the flush target to the NETWORK after the per-worker drainer
   * has retired this run's spilled segments, and resume normal flushing. The single
   * re-arm trigger; the drainer calls it (via the shared re-arm registry) once
   * {@link Outbox.drainRun} reports the run fully retired. Any in-memory dropped range
   * not yet written to the outbox becomes network tombstones — but NOT all at once here:
   * rearm only flips to the network and schedules a flush, and the network flush loop
   * materialises the range one bounded chunk at a time ({@link refillPendingRangeChunk}),
   * so an arbitrarily wide range (a long outage can make it huge) never allocates one
   * giant array. The stream still ends up contiguous: the server is idempotent on
   * (run_id, seq) and the web client gap-buffers out-of-order seqs, so a tombstone
   * landing before a lower-or-later seq reassembles correctly. Idempotent and inert
   * after close.
   */
  rearm(): void {
    if (this.reservation || !this.spilled || this.closed) return;
    this.spilled = false;
    this.consecutiveFailures = 0;
    this.failingSince = undefined;
    this.log.info("message batcher re-armed to the network after the outbox drained", { run_id: this.runId });
    if (this.buffer.length > 0 || this.pendingRangeFirst !== undefined) this.scheduleFlush();
  }

  /** Materialise up to one bounded chunk of the in-memory pending dropped-range as
   *  per-seq network tombstones at the head of the buffer, advancing the range and
   *  clearing it once exhausted. Called from the network flush loop after rearm so an
   *  arbitrarily wide range never allocates one huge array. The seq stream stays
   *  contiguous: the server is idempotent on (run_id, seq) and the web client
   *  gap-buffers, so a tombstone landing before a later seq reassembles correctly. */
  private refillPendingRangeChunk(): void {
    if (this.pendingRangeFirst === undefined || this.pendingRangeLast === undefined) return;
    const start = this.pendingRangeFirst;
    const end = Math.min(start + REARM_TOMBSTONE_CHUNK - 1, this.pendingRangeLast);
    const items: Buffered[] = [];
    for (let seq = start; seq <= end; seq++) {
      const msg: OutgoingMessage = {
        seq,
        kind: "status",
        payload: {
          text: this.redactText(`message dropped: spill buffer full (seq ${seq})`),
          event: "message_dropped",
          reason: "spill buffer full",
        },
      };
      items.push({ msg, bytes: messageBytes(msg), tombstoned: true });
    }
    this.buffer = items.concat(this.buffer);
    if (end >= this.pendingRangeLast) {
      this.pendingRangeFirst = undefined;
      this.pendingRangeLast = undefined;
    } else {
      this.pendingRangeFirst = end + 1;
    }
  }

  /** Seq-count of the in-memory pending dropped-range (0 when none). */
  private pendingRangeWidth(): number {
    if (this.pendingRangeFirst === undefined || this.pendingRangeLast === undefined) return 0;
    return this.pendingRangeLast - this.pendingRangeFirst + 1;
  }

  /**
   * Wire the breaker's out-of-band report. A setter rather than a constructor
   * argument because both runners build their `reportState` closure AFTER the
   * batcher (it captures the session id the executor later observes), and
   * reordering that would be a bigger change than this one line.
   *
   * PRD #1391 Run B M3 (D5): the handler may be async — the run lane's handler journals `failed`
   * (awaiting its durable install), resolves it, and aborts the attempt, and {@link trip} captures
   * the returned promise into {@link awaitPermanentFailureSettled}. Chat passes a sync handler.
   */
  onPermanentFailureReport(handler: (info: PermanentFailureInfo) => void | Promise<void>): void {
    this.permanentFailureHandler = handler;
  }

  /**
   * PRD #1391 Run B M3 (D5): await the permanent-failure handler's settlement. Resolves immediately
   * when the breaker never tripped (the common path), and otherwise resolves once the async handler
   * has journaled its durable `failed` and aborted the attempt — so the run lane's finalize can
   * observe the abort ONLY AFTER the outcome is durable, and a racing completion cannot reverse the
   * first durable winner (the no-replace install in journalTerminal arbitrates, D4). Never rejects.
   */
  async awaitPermanentFailureSettled(): Promise<void> {
    await this.permanentFailureSettled;
  }

  /**
   * Delay before the next flush: `batchMs` while healthy, and after a failure
   * `batchMs * 2^n` capped at `MAX_BACKOFF_MS`, with ±20% jitter.
   *
   * This replaces the fixed sub-second cadence that made the incident a hot loop —
   * measured on the unfixed batcher, 62 posts in 400ms with a flat 6.49ms gap.
   */
  private nextDelayMs(): number {
    // Issue #4842: optional-only failures back off like required ones but are counted apart.
    const failures = Math.max(this.consecutiveFailures, this.optionalFailures);
    if (failures === 0) return this.batchMs;
    const backoff = Math.min(this.batchMs * 2 ** failures, MAX_BACKOFF_MS);
    const jitter = backoff * BACKOFF_JITTER * (Math.random() * 2 - 1);
    const delay = Math.max(0, Math.round(backoff + jitter));
    // Issue #4842: an optional-driven backoff never exceeds the cap even with jitter; the required
    // path keeps its existing (jittered past the cap) behaviour.
    return this.optionalFailures > this.consecutiveFailures ? Math.min(delay, MAX_BACKOFF_MS) : delay;
  }

  private scheduleFlush(): void {
    if (this.reservation || this.timer || this.closed) return;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      void this.flushMessages();
    }, this.nextDelayMs());
    // Don't keep the event loop alive just for a pending flush.
    this.timer.unref?.();
  }

  /**
   * The longest head PREFIX of the buffer that fits `MAX_BATCH_BYTES`, removed
   * from the buffer.
   *
   * The cap is a grouping target, not a hard limit: a single message larger than
   * it goes out ALONE rather than never, because it is under `MAX_MESSAGE_BYTES`
   * and the server will take it. Only the first message gets that exemption, so
   * one large message can never drag a whole batch over with it.
   *
   * Always a PREFIX, and sub-batches go out strictly sequentially in ascending
   * seq: reordering would deliver WS frames out of order and trip `runStream`'s
   * gap path, and concurrency would break the single-flight `inFlight` invariant
   * `close()` depends on.
   */
  private takePrefix(allowCompanion = false): Buffered[] {
    // A 413 means the local byte accounting under-counted, so the next prefix is
    // additionally capped by message COUNT until something lands.
    // Issue #4842 companion rule (network flush only): an optional head always travels with the
    // required frame behind it, exempt from the soft byte target (bounded by OPTIONAL_MAX_BYTES +
    // MAX_MESSAGE_BYTES, under the server cap) and from splitLimit when that is undefined or >= 2, so a
    // large required frame can never be starved behind a held checkpoint.
    const companion = allowCompanion && this.buffer.length >= 2 && this.buffer[0]!.optional === true &&
      this.buffer[1]!.optional !== true && (this.splitLimit === undefined || this.splitLimit >= 2);
    const limit = companion ? Math.max(this.splitLimit ?? this.buffer.length, 2) : (this.splitLimit ?? this.buffer.length);
    let total = FRAMING_BYTES;
    let n = 0;
    for (const item of this.buffer) {
      if (n >= limit) break;
      const next = total + item.bytes + 1; // +1 for the separating comma
      if (n > 0 && next > MAX_BATCH_BYTES && !(companion && n < 2)) break;
      total = next;
      n += 1;
    }
    return this.buffer.splice(0, n);
  }

  /**
   * Issue #2014 (ADR-2014 D3): the usage-tail drain comes FIRST at every explicit flush and at close,
   * so the usage of a leg lands before a claim-releasing state report that follows the flush. It
   * waits at most USAGE_DRAIN_DEADLINE_MS (less when `signal`, the durability boundary, fires
   * sooner), then abandons what is unsent and aborts the request; it never throws. The batch timer
   * calls {@link flushMessages} directly: the recorder has its own debounce.
   */
  async flush(signal?: AbortSignal): Promise<void> {
    if (this.reservation) return;
    await this.usage.drain(undefined, signal);
    await this.flushMessages(signal);
  }

  /**
   * Issue #5263: {@link flush}, then join an in-flight NETWORK send (typically the batch timer's) that is
   * carrying message `target`. Starts no send, retries nothing and forwards no abort to the request. One wait
   * only: it ends at the target's acknowledgment, at the first POST failure of that send (including one earlier
   * in that send, before entry), when that send ends, or on abort; it is never re-attached, so an in-send retry
   * (a 413 split, a marker replacement, a companion retry, a bisect) or a later owner never extends it. Each
   * POST is bounded by the client timeout. When the wait ends on a failure the caller may proceed before
   * `target` is delivered (accepted: the existing backoff, bisect and spill own the retry). The joinable send is
   * the one in flight at entry or, when none was, the first one started during the usage drain; once that send
   * has ended its replacement is never joined. The single-wait bound applies to the join only: the preliminary
   * flush() is unchanged, so when buffered work is eligible to flush and no send is active it still starts a send
   * and awaits it to its end, as the plain flush() this call replaces did.
   */
  async flushJoined(target: number, signal?: AbortSignal): Promise<void> {
    const joinable = this.flushing ? this.sendGen : this.sendGen + 1;
    await this.flush(signal);
    if (!this.flushing || this.sendGen !== joinable || this.inFlightKind !== "network" || this.spilled ||
        this.tripped || this.reservation || this.closed || this.postingFailed || signal?.aborted) return;
    const carried = (this.postingBatch?.some((b) => b.msg.seq === target) ?? false) ||
      this.buffer.some((b) => b.msg.seq === target);
    if (!carried) return;
    let waiter!: { seq: number; resolve: (r: "acked" | "ended") => void };
    let onAbort: (() => void) | undefined;
    await new Promise<"acked" | "ended">((resolve) => {
      waiter = { seq: target, resolve };
      this.ackWaiters.add(waiter);
      if (signal) {
        onAbort = (): void => resolve("ended");
        signal.addEventListener("abort", onAbort, { once: true });
      }
    }).finally(() => {
      this.ackWaiters.delete(waiter);
      if (onAbort) signal?.removeEventListener("abort", onAbort);
    });
  }

  private resolveWaiters(r: "acked" | "ended", batch?: readonly Buffered[]): void {
    for (const w of this.ackWaiters) {
      if (r === "acked" && !batch?.some((b) => b.msg.seq === w.seq)) continue;
      w.resolve(r);
    }
  }

  /** ACK-only memory boundary: join the owned send before deciding whether the tail landed.
   * Cancellation reaches the original request; its real settlement remains owned by this call.
   * One explicit flush attempt follows the join; failure leaves replay for the existing scheduler.
   */
  async flushOwned(signal: AbortSignal): Promise<boolean> {
    return this.flushOwnedBoundary(signal, true);
  }

  /** Join and acknowledge canonical messages independently of estimated usage tail. */
  async flushOwnedMessages(signal: AbortSignal): Promise<boolean> {
    return this.flushOwnedBoundary(signal, false);
  }

  private async flushOwnedBoundary(signal: AbortSignal, drainUsage: boolean): Promise<boolean> {
    const abortOwned = (): void => this.inFlightAbort?.abort(signal.reason);
    signal.addEventListener("abort", abortOwned, { once: true });
    try {
      if (signal.aborted) abortOwned();
      await this.inFlight;
      if (signal.aborted || this.reservation || this.closed || this.tripped || this.spilled ||
          this.outbox?.hasUndrainedMessages(this.runId)) return false;
      const usageConfirmed = !drainUsage || await this.usage.drainConfirmed(undefined, signal);
      if (!usageConfirmed || signal.aborted || this.reservation || this.closed ||
          this.tripped || this.spilled) return false;
      await this.flushMessages(signal);
      // A periodic send may have acquired ownership during the usage drain.
      await this.inFlight;
      return !signal.aborted && !this.inFlight && !this.reservation && !this.tripped &&
        !this.spilled && this.buffer.length === 0 && this.pendingRangeFirst === undefined &&
        !this.outbox?.hasUndrainedMessages(this.runId);
    } finally {
      signal.removeEventListener("abort", abortOwned);
    }
  }

  private async flushMessages(signal?: AbortSignal): Promise<void> {
    // A pending dropped-range is work in BOTH modes even with an empty buffer (PRD #1391
    // M2): SPILLED → doSpillFlush writes it durably; network → doFlush drains it as
    // bounded tombstone chunks.
    const hasWork = this.buffer.length > 0 || this.pendingRangeFirst !== undefined;
    if (this.reservation || this.flushing || !hasWork || this.tripped) return;
    this.flushing = true;
    const abort = new AbortController();
    const onAbort = (): void => abort.abort(signal?.reason);
    if (signal?.aborted) onAbort();
    else signal?.addEventListener("abort", onAbort, { once: true });
    this.inFlightAbort = abort;
    // Both targets share owned cancellation: an outbox write can queue behind
    // an independent drainer. Active writes still await their real settlement.
    this.postingFailed = false;
    this.sendGen += 1;
    this.inFlightKind = this.spilled ? "spill" : "network";
    const mine = this.spilled ? this.doSpillFlush(abort.signal) : this.doFlush(abort.signal);
    this.inFlight = mine;
    try {
      await mine;
    } finally {
      signal?.removeEventListener("abort", onAbort);
      if (this.inFlight === mine) {
        if (this.inFlightAbort === abort) this.inFlightAbort = undefined;
        this.inFlight = undefined;
        this.inFlightKind = undefined;
      }
    }
  }

  /**
   * Trip the breaker: stop retrying and report out of band, exactly once.
   *
   * The explanation must NOT be emitted — `concat` is order-preserving, so it would
   * queue behind the poison, and after a trip nothing flushes anyway. It goes to
   * the injected `onPermanentFailure`, which each runner wires to `reportState`.
   * `reportState` does no redaction of its own (`client.ts`), so the text is passed
   * through `redactText` here; `redact.ts` names `failure_reason` as exactly this
   * case, so the precedent is already in the file.
   */
  private trip(reason: string, lastSeq: number): void {
    if (this.tripped) return;
    this.tripped = true;
    if (this.reservation) {
      this.reservation.state = "failed";
      this.reservation.failureReason ??= "cancelled";
      this.reservation.abort.abort();
    }
    this.tripReason = reason;
    const dropped = this.buffer.length;
    const text = this.redactText(
      `message persistence failed permanently: ${reason}; ${dropped} buffered message(s) were not delivered. ` +
        `Work up to seq ${Math.max(0, lastSeq - 1)} is persisted. This is a message-transport failure, not an agent failure.`,
    );
    this.log.error("message batcher breaker tripped", {
      run_id: this.runId,
      reason,
      last_seq: lastSeq,
      dropped,
    });
    try {
      // PRD #1391 Run B M3 (D5): capture the handler's return into permanentFailureSettled so the
      // run lane can AWAIT its durable `failed` journal + abort before finalizing. A sync handler
      // returns void ⇒ Promise.resolve() settles immediately (today's behaviour). Swallow both a
      // synchronous throw and a rejected promise: a throwing handler must not take the batcher (or
      // the run) with it, and a caller awaiting permanentFailureSettled must never see a rejection.
      const ret = this.permanentFailureHandler?.({ reason: text, lastSeq, dropped });
      this.permanentFailureSettled = Promise.resolve(ret).catch((err) => {
        this.log.warn("permanent-failure handler rejected", { run_id: this.runId, error: errMessage(err) });
      });
    } catch (err) {
      // A throwing handler must not take the batcher (or the run) with it.
      this.log.warn("permanent-failure handler threw", { run_id: this.runId, error: errMessage(err) });
      this.permanentFailureSettled = Promise.resolve();
    }
  }

  /**
   * Isolate the single poisoned message in a batch the api permanently rejected,
   * tombstone it, and let everything else land.
   *
   * ONE-SIDED search, and that is what makes the PRD's "~8 round-trips for 239"
   * true. The candidate window `[lo, hi)` is known to contain a poison. Post its
   * left half:
   *
   *  - it FAILS permanently  → the poison is on the left; `hi = mid`. The right
   *    half was never posted and stays queued.
   *  - it SUCCEEDS           → those rows are now persisted and *confirmed clean*
   *    by a real 2xx; `lo = mid`.
   *
   * One post per level, the window strictly halves, so it terminates at size 1 in
   * `ceil(log2 n)` posts. (The two-sided variant posts both halves per level and
   * costs up to 16 for the same n — that is what made the PRD's number look wrong.)
   *
   * Returns the messages that still need delivering, in seq order.
   */
  private async bisect(batch: Buffered[], signal?: AbortSignal): Promise<{ remaining: Buffered[]; progressed: boolean }> {
    let lo = 0;
    let hi = batch.length;
    let posts = 0;
    let progressed = false;
    while (hi - lo > 1) {
      if (this.reservation) return { remaining: batch.slice(lo), progressed };
      if (posts >= MAX_BISECT_POSTS) {
        this.trip(
          `a poisoned message could not be isolated within ${MAX_BISECT_POSTS} posts`,
          batch[lo]!.msg.seq,
        );
        return { remaining: [], progressed };
      }
      const mid = lo + Math.floor((hi - lo) / 2);
      const half = batch.slice(lo, mid);
      posts += 1;
      try {
        await this.client.postMessages(
          this.runId,
          half.map((b) => b.msg),
          this.generation,
          signal,
        );
        lo = mid; // confirmed clean by a 2xx
        progressed = true; // a sub-batch was persisted
        this.noteDelivered(half.map((b) => b.msg));
      } catch (err) {
        const verdict = classify(err);
        const reserved = this.reservation as TransportReservation | undefined;
        if (reserved) {
          reserved.ownedAttemptFailed = true;
          reserved.replay = half;
          return { remaining: batch.slice(lo), progressed };
        }
        // Issue #4842: a half that carried only optional frames says nothing about the required
        // ones. A transient or fatal verdict abandons the search with the window handed back
        // untouched: never a trip, a tombstone or a narrowed poison window. A 413 or permanent
        // verdict replaces the optional item in place with the same-seq marker (required traffic)
        // before the requeue, so the required stream behind it can drain, and that replacement
        // counts as progress like an isolated poison.
        if (half.every((b) => b.optional === true)) {
          // A 413 or a permanent (400/422) verdict on the optional-only half: the checkpoint itself is
          // what the api refuses, so it is replaced in place by its same-seq marker, which lets the
          // required frames behind it drain. Transient and fatal keep the abandon shape.
          if (verdict === "oversize" || verdict === "permanent") {
            const replaced = this.replaceOptionalInPlace(batch, lo, mid);
            return { remaining: batch.slice(lo), progressed: progressed || replaced };
          }
          this.log.warn("bisection abandoned on an optional-only half failure; will retry", {
            run_id: this.runId,
            error: errMessage(err),
          });
          return { remaining: batch.slice(lo), progressed };
        }
        if (verdict === "oversize" && half[0]!.optional === true) {
          const replaced = this.replaceOptionalInPlace(batch, lo, mid);
          return { remaining: batch.slice(lo), progressed: progressed || replaced };
        }
        if (verdict === "fatal") {
          this.trip(`the api rejected the run's messages with ${errMessage(err)}`, batch[lo]!.msg.seq);
          return { remaining: [], progressed };
        }
        if (verdict === "transient") {
          // The search cannot conclude anything from a transient failure. Abandon
          // it and let the ordinary backed-off retry re-drive from the same head;
          // everything before `lo` is already persisted, so no work is repeated
          // that the server's (run_id, seq) idempotency does not absorb anyway.
          this.log.warn("bisection abandoned on a transient failure; will retry", {
            run_id: this.runId,
            error: errMessage(err),
          });
          return { remaining: batch.slice(lo), progressed };
        }
        if (verdict === "oversize") {
          // A 413 is a SIZE signal, NOT evidence about the payload — so it must not
          // narrow the poison window. `hi = mid` on a 413 would eventually tombstone
          // whatever seq lands at `lo`, which need not be the poison at all: measured,
          // it tombstoned a CLEAN seq and wrote "payload rejected by the api" — a false
          // statement — into the run's permanent history, worse than the loss itself.
          // Abandon the search exactly like a transient and hand the window back; the
          // OUTER oversize arm splits it, and everything before `lo` is already
          // persisted (PRD #108 B1).
          this.log.warn("bisection abandoned on an oversize (413) verdict; the outer arm will re-split", {
            run_id: this.runId,
            error: errMessage(err),
          });
          return { remaining: batch.slice(lo), progressed };
        }
        // Permanent: the poison is on the left.
        hi = mid;
      }
    }
    if (this.reservation) return { remaining: batch.slice(lo), progressed };
    if (hi - lo < 1) return { remaining: batch.slice(lo), progressed }; // nothing left to isolate

    // `batch[lo]` is the poison. Tombstone it under its OWN seq so the stream stays
    // contiguous, and post it alone.
    const poison = batch[lo]!;
    const marker = tombstone(poison, "message_dropped", "payload rejected by the api", this.redactText);
    this.recordReplacement(poison);
    this.log.warn("isolated a permanently-rejected message; replacing it with a tombstone", {
      run_id: this.runId,
      seq: poison.msg.seq,
      kind: poison.msg.kind,
      bytes: poison.bytes,
      bisect_posts: posts,
    });
    try {
      await this.client.postMessages(this.runId, [marker.msg], this.generation, signal);
      progressed = true; // the poison was isolated and tombstoned
      this.noteDelivered([marker.msg]);
      return { remaining: batch.slice(lo + 1), progressed };
    } catch (err) {
      const reserved = this.reservation as TransportReservation | undefined;
      if (reserved) {
        reserved.ownedAttemptFailed = true;
        reserved.replay = [marker];
        return { remaining: [marker, ...batch.slice(lo + 1)], progressed };
      }
      if (classify(err) === "transient") {
        // Keep the tombstone (not the original) queued: the payload is known bad.
        return { remaining: [marker, ...batch.slice(lo + 1)], progressed };
      }
      // A rejected TOMBSTONE is the only true drop, and it means something is wrong
      // beyond the payload — the marker is worker-minted ASCII.
      this.trip(`the api rejected even the worker's replacement marker for seq ${poison.msg.seq}`, poison.msg.seq);
      return { remaining: [], progressed };
    }
  }

  /** Issue #4842: replace every optional item of `batch[from, to)` in place with the existing
   *  same-seq replacement marker (non-optional, so ordinary required traffic) and record its seq in
   *  the optional set. Returns whether anything was replaced. */
  private replaceOptionalInPlace(batch: Buffered[], from: number, to: number): boolean {
    let replaced = false;
    for (let i = from; i < to; i++) {
      const item = batch[i]!;
      if (item.optional !== true) continue;
      this.recordOptionalTombstone(item.msg.seq);
      batch[i] = tombstone(item, "message_dropped", "usage checkpoint replaced after the api rejected it", this.redactText);
      this.log.warn("replaced an optional message with a marker after the api rejected its batch", {
        run_id: this.runId,
        seq: item.msg.seq,
        kind: item.msg.kind,
        bytes: item.bytes,
      });
      replaced = true;
    }
    // The marker is required traffic: post it alone so a required frame behind it can never share a
    // POST with it (a 400 on that pair would otherwise tombstone the required frame unprobed). A
    // successful post clears splitLimit in doFlush.
    if (replaced) this.splitLimit = 1;
    return replaced;
  }

  /**
   * Drain the buffer in byte-capped prefixes, one request in flight at a time,
   * stopping at the first failure (the rest stays buffered for the backed-off
   * retry).
   *
   * The loop keeps `flush()`'s contract — "get what is buffered onto the stream" —
   * intact now that one request may not cover the buffer. `runner.ts` relies on
   * exactly that when it flushes the plan before opening the approval gate. In the
   * ordinary case the buffer is far under the cap, this runs once, and the wire
   * behaviour is identical to before.
   */
  private async doFlush(signal?: AbortSignal): Promise<void> {
    try {
      while ((this.buffer.length > 0 || this.pendingRangeFirst !== undefined) && !this.tripped && !signal?.aborted && !this.reservation) {
        // Materialise the next bounded tombstone chunk only once the buffer has drained,
        // so each chunk is fully sent before the next is pulled (memory stays bounded to
        // one chunk and chunks stay ascending).
        if (this.buffer.length === 0 && this.pendingRangeFirst !== undefined) this.refillPendingRangeChunk();
        const batch = this.takePrefix(true);
        if (batch.length === 0) break;
        this.postingBatch = batch;
        try {
          await this.client.postMessages(
            this.runId,
            batch.map((b) => b.msg),
            this.generation,
            signal,
          );
          // Any success clears the backoff, the failure clock and the split limit.
          this.consecutiveFailures = 0;
          this.optionalFailures = 0;
          this.failingSince = undefined;
          this.splitLimit = undefined;
          this.postingBatch = undefined;
          this.noteDelivered(batch.map((b) => b.msg));
          this.resolveWaiters("acked", batch);
        } catch (err) {
          this.postingFailed = true;
          this.resolveWaiters("ended");
          try {
            if (signal?.aborted) {
              this.buffer = batch.concat(this.buffer);
              const reserved = this.reservation as TransportReservation | undefined;
              if (reserved) { reserved.ownedAttemptFailed = true; reserved.replay = batch; }
              break;
            }
            if (await this.handleFailure(batch, err, signal)) break;
          } finally {
            this.postingBatch = undefined;
          }
        }
      }
    } finally {
      this.flushing = false;
      this.resolveWaiters("ended");
      if ((this.buffer.length > 0 || this.pendingRangeFirst !== undefined) && !this.closed && !this.tripped)
        this.scheduleFlush();
    }
  }

  /** Issue #4842: whether a just-failed optional-only batch of `n` items (already re-buffered at the
   *  head) may be retried at once: a required frame sits right behind it and the companion rule will
   *  carry both. At most one immediate retry per required emission holds structurally: the retry is
   *  always a mixed [optional, required...] POST, so its failure is classified as a mixed batch and
   *  never re-enters the optional-only arm that grants the retry. */
  private canRetryOptionalWithRequired(n: number): boolean {
    const next = this.buffer[n];
    return next !== undefined && next.optional !== true &&
      (this.splitLimit === undefined || this.splitLimit >= 2);
  }

  /**
   * React to one failed sub-batch. Returns true when the flush loop should stop and
   * wait for the backed-off retry, false when it should keep going immediately.
   */
  private async handleFailure(batch: Buffered[], err: unknown, signal?: AbortSignal): Promise<boolean> {
    const verdict = classify(err);
    if (this.reservation) {
      this.buffer = batch.concat(this.buffer);
      // An already-owned ordinary request may finish after reservation. Do not
      // replace its payload or spill it on a failed response.
      this.reservation.ownedAttemptFailed = true;
      this.reservation.replay = batch;
      return true;
    }
    const lastSeq = batch[0]?.msg.seq ?? this.seq;
    if (err instanceof EvalOutputGuardError) {
      this.trip("eval output guard refused a message batch", lastSeq);
      return true;
    }

    // Issue #4842: classify by the batch that was actually POSTED, never the live buffer (a required
    // frame emitted while this POST was held must not make an optional-only failure read as required).
    // An optional-only failure, whatever its verdict, never trips, spills, tombstones or touches the
    // required failure clock: the batch goes back at the head.
    if (batch.length > 0 && batch.every((b) => b.optional === true)) {
      this.buffer = batch.concat(this.buffer);
      if (this.canRetryOptionalWithRequired(batch.length)) {
        // A required frame arrived behind the held checkpoint: one immediate retry, as one
        // [checkpoint, required...] POST (companion rule).
        this.log.warn("optional message post failed; retrying at once with the required frame behind it", {
          run_id: this.runId,
          error: errMessage(err),
        });
        return false;
      }
      this.optionalFailures += 1;
      this.log.warn("optional message post failed; holding it with backoff", {
        run_id: this.runId,
        optional_failures: this.optionalFailures,
        error: errMessage(err),
      });
      return true;
    }

    // A rejected TOMBSTONE is the one true drop. The marker is worker-minted ASCII
    // a few hundred bytes long, so if the api refuses even that, the problem is not
    // this payload and no further replacement can help. Checked FIRST, before any
    // arm that would replace it again: without this the batcher re-tombstones the
    // same seq forever — an infinite loop of exactly the shape this PRD removes.
    // (Found by a test that hung for 122 seconds, not by inspection.)
    if (verdict !== "transient" && batch.length === 1 && batch[0]?.tombstoned) {
      this.trip(`the api rejected even the worker's replacement marker for seq ${lastSeq}`, lastSeq);
      return true;
    }

    if (verdict === "fatal") {
      this.buffer = batch.concat(this.buffer);
      this.trip(`the api rejected the run's messages with ${errMessage(err)}`, lastSeq);
      return true;
    }

    if (verdict === "oversize") {
      if (batch.length > 1) {
        // SPLIT AND RETRY, never a poison verdict. And critically: this RESETS the
        // failure streak. A batch that legitimately splits is progress, so counting
        // it would read as "the same batch failed N times" and trip the breaker on
        // a perfectly healthy run — Decision 4's failure mode arriving through the
        // 413 door.
        // Issue #4842: a mixed batch (an optional checkpoint plus required frames) is replaced FIRST:
        // the checkpoint becomes its same-seq marker (required traffic), so under splitLimit the
        // required stream drains in order and no optional item can pin the head.
        const replacedOptional = this.replaceOptionalInPlace(batch, 0, batch.length);
        this.splitLimit = replacedOptional ? 1 : Math.max(1, Math.floor(batch.length / 2));
        this.buffer = batch.concat(this.buffer);
        this.consecutiveFailures = 0;
        this.failingSince = undefined;
        this.log.warn("api rejected the batch as too large; splitting and retrying", {
          run_id: this.runId,
          count: batch.length,
          next_max_count: this.splitLimit,
        });
        return false; // retry immediately, smaller
      }
      // A single message the api calls too large means the emit-time cap failed.
      const only = batch[0]!;
      this.log.error("api rejected a SINGLE message as too large; the emit-time cap did not catch it", {
        run_id: this.runId,
        seq: only.msg.seq,
        kind: only.msg.kind,
        bytes: only.bytes,
        max_message_bytes: MAX_MESSAGE_BYTES,
      });
      this.recordTombstone(only.msg.seq);
      this.buffer = [tombstone(only, "message_truncated", "the api rejected the message as too large", this.redactText), ...this.buffer];
      this.splitLimit = undefined;
      return false;
    }

    if (verdict === "permanent") {
      if (batch.length === 1) {
        const only = batch[0]!;
        this.log.warn("api permanently rejected a message; replacing it with a tombstone", {
          run_id: this.runId,
          seq: only.msg.seq,
          kind: only.msg.kind,
          error: errMessage(err),
        });
        this.recordTombstone(only.msg.seq);
        this.buffer = [tombstone(only, "message_dropped", "payload rejected by the api", this.redactText), ...this.buffer];
        return false;
      }
      const { remaining, progressed } = await this.bisect(batch, signal);
      this.buffer = remaining.concat(this.buffer);
      if (this.reservation || this.tripped) return true;
      if (!progressed) {
        // bisect abandoned on its FIRST probe (a transient or a 413) with nothing
        // persisted and nothing tombstoned. Treat it as the transient failure it is:
        // back off and keep the sustained-failure breaker clock running. Resetting the
        // accounting here — as the old code did — re-posted with no backoff and wiped
        // failingSince, reopening the PRD #108 retry storm through the bisect door.
        await this.noteTransientFailure(batch.length, lastSeq, err, signal);
        return true;
      }
      // Real progress: a sub-batch was persisted, or the poison was isolated and
      // tombstoned. Clear the streak and keep draining immediately.
      this.consecutiveFailures = 0;
      this.failingSince = undefined;
      return false;
    }

    // Transient. Put the batch back at the head so order + gaplessness hold. The
    // whole buffer no longer rides on one request, so this re-buffer can no longer
    // grow a body across the server's cap — the next attempt re-splits.
    this.buffer = batch.concat(this.buffer);
    await this.noteTransientFailure(batch.length, lastSeq, err, signal);
    return true;
  }

  /** Count one transient / no-progress failure toward the backed-off retry and the
   *  sustained-failure spill/trip. The caller has already re-buffered the batch. After
   *  `transientTripMs` of unbroken transient failure the batcher SPILLS to the outbox
   *  (PRD #1391 M2) instead of tripping; with no outbox it falls back to today's trip. */
  private async noteTransientFailure(count: number, lastSeq: number, err: unknown, signal?: AbortSignal): Promise<void> {
    this.consecutiveFailures += 1;
    const now = Date.now();
    this.failingSince ??= now;
    this.log.warn("message batch flush failed, will retry", {
      run_id: this.runId,
      count,
      consecutive_failures: this.consecutiveFailures,
      failing_for_ms: now - this.failingSince,
      error: errMessage(err),
    });
    if (this.failingSince !== undefined && now - this.failingSince >= this.transientTripMs) {
      // Spill ONLY to a usable store. A DISABLED outbox (failed closed at init) is not
      // a durable store: its writes are silent no-ops, so "spilling" to it would drop
      // the whole buffer with no trip and no report. Treat a missing OR disabled outbox
      // as "no durable store" and TRIP (surfacing the failure), exactly as today with
      // no outbox at all.
      if (this.outbox && !this.outbox.isDisabled()) {
        await this.enterSpill(lastSeq, signal);
      } else {
        this.trip(
          `the api has been unreachable or failing for ${Math.round((now - this.failingSince) / 1000)}s`,
          lastSeq,
        );
      }
    }
  }

  /**
   * PRD #1391 M2: switch the flush target from the network to the outbox after
   * `transientTripMs` of unbroken transient failure, instead of tripping the breaker
   * (so a transient outage of any length never produces a `failed` report). Marks the
   * run `spilled_unclean` so a crash before the tail is durable is admitted at
   * restart. If marking fails the store is unusable, so fall back to today's trip
   * rather than silently losing the tail.
   */
  private async enterSpill(lastSeq: number, signal?: AbortSignal): Promise<void> {
    if (this.spilled || this.tripped) return;
    // No durable store — absent, or failed closed at init (a disabled store's writes
    // are silent no-ops). Trip rather than pretend to spill into the void.
    if (!this.outbox || this.outbox.isDisabled()) {
      this.trip("the api has been unreachable and no usable outbox is available", lastSeq);
      return;
    }
    try {
      await this.outbox.markSpillUnclean(this.runId, signal);
    } catch (err) {
      if (signal?.aborted) return; // Cancelled acquisition leaves the assigned tail buffered.
      this.log.error("outbox: could not mark spill unclean; tripping instead of spilling", {
        run_id: this.runId,
        error: errMessage(err),
      });
      this.trip("the api has been unreachable and the outbox is unavailable", lastSeq);
      return;
    }
    this.spilled = true;
    this.everSpilled = true;
    this.consecutiveFailures = 0;
    this.failingSince = undefined;
    this.log.warn("message batcher entered spill mode: flushing to the outbox instead of the network", {
      run_id: this.runId,
      trip_ms: this.transientTripMs,
    });
  }

  /**
   * PRD #1391 M2: the SPILLED flush path. Writes any pending dropped-range as ONE
   * durable range record, then spills the buffer as byte-capped segments (each within
   * MAX_BATCH_BYTES so replay never 413s). A clean flush that empties both the buffer
   * and the pending range clears the failure clock and the `spilled_unclean` flag (the
   * tail is durable at that instant). One `appendSegment` is the durability point — no
   * per-frame sync.
   */
  private async doSpillFlush(signal?: AbortSignal): Promise<void> {
    try {
      const outbox = this.outbox;
      if (!outbox) return; // defensive: only ever reached while spilled, which requires an outbox
      // Re-mark unclean if any un-flushed data is present (a cheap no-op when already
      // set), so a crash mid-flush is surfaced at restart even after a prior clean
      // flush cleared the flag. A marker-write FAILURE must fail closed: proceeding to
      // write range/segments while the unclean flag could not be (re)set risks a crash
      // that restart reads as clean — a silent tail loss. Back off and retry instead.
      if (this.buffer.length > 0 || this.pendingRangeFirst !== undefined) {
        try {
          await outbox.markSpillUnclean(this.runId, signal);
        } catch (err) {
          if (this.spilled) {
            this.consecutiveFailures += 1;
            this.failingSince ??= Date.now();
          }
          this.log.warn("outbox spill mark-unclean failed; will retry", {
            run_id: this.runId,
            error: errMessage(err),
          });
          return; // preserve buffer + pending range; the finally reschedules
        }
      }
      // The pending dropped-range first, as one durable record (D2); reset only on success.
      if (this.pendingRangeFirst !== undefined && this.pendingRangeLast !== undefined) {
        const first = this.pendingRangeFirst;
        const last = this.pendingRangeLast;
        try {
          await outbox.appendRangeRecord(this.runId, this.generation, first, last,
            (identity) => { this.reservation?.outboxPending.add(identity); }, signal);
          this.pendingRangeFirst = undefined;
          this.pendingRangeLast = undefined;
        } catch (err) {
          // Advance the failure clock so nextDelayMs() backs off on a persistent
          // spill-write failure instead of retrying at the flat batchMs cadence.
          // Guarded on `spilled` so a rearm() during the await above (which clears
          // this state) is not re-dirtied.
          if (this.spilled) {
            this.consecutiveFailures += 1;
            this.failingSince ??= Date.now();
          }
          this.log.warn("outbox spill range-record write failed; will retry", {
            run_id: this.runId,
            error: errMessage(err),
          });
          return; // keep the pending range; the finally reschedules
        }
      }
      // `&& this.spilled` so a rearm() that flips the batcher back to the network
      // mid-flush (during an await above) stops us appending further segments to the
      // outbox — otherwise a late segment would be delivered out of order AFTER the
      // network has re-armed. The remaining buffer flushes over the network; the
      // finally below reschedules a (now network) flush for it.
      while (this.buffer.length > 0 && !this.closed && this.spilled && !this.reservation) {
        const batch = this.takePrefix();
        if (batch.length === 0) break;
        try {
          await outbox.appendSegment(
            this.runId,
            this.generation,
            batch.map((b) => b.msg),
            (identity) => { this.reservation?.outboxPending.add(identity); },
            signal,
          );
          this.recordJournalOnly(batch.map((b) => b.msg));
        } catch (err) {
          this.buffer = batch.concat(this.buffer);
          // Advance the failure clock so nextDelayMs() backs off on a persistent
          // spill-write failure instead of retrying at the flat batchMs cadence.
          // Guarded on `spilled` so a rearm() during the await above (which clears
          // this state) is not re-dirtied.
          if (this.spilled) {
            this.consecutiveFailures += 1;
            this.failingSince ??= Date.now();
          }
          this.log.warn("outbox spill segment write failed; will retry", {
            run_id: this.runId,
            error: errMessage(err),
          });
          break;
        }
      }
      if (this.buffer.length === 0 && this.pendingRangeFirst === undefined) {
        this.consecutiveFailures = 0;
        this.failingSince = undefined;
        await outbox.clearSpillUnclean(this.runId, signal).catch(() => undefined);
      }
    } finally {
      this.flushing = false;
      const more = this.buffer.length > 0 || this.pendingRangeFirst !== undefined;
      if (more && !this.closed) this.scheduleFlush();
    }
  }

  /** PRD #1391 M2: on close while SPILLED, spill the remaining buffer + pending range
   *  to the outbox (durable, replayed later by the drainer) and clear the unclean flag
   *  once the tail is on disk. A write failure leaves the flag set so restart admits
   *  the possible loss. */
  private async finalSpillOnClose(signal?: AbortSignal): Promise<boolean> {
    const outbox = this.outbox;
    if (!outbox || outbox.isDisabled()) return false;
    try {
      // Re-mark unclean BEFORE any close-time write, mirroring doSpillFlush's own
      // defensive re-mark at its top. A prior clean periodic doSpillFlush may have
      // already CLEARED the flag, so relying on it "still being set from enterSpill"
      // is unsound: without this, a failed appendRangeRecord/appendSegment below is
      // swallowed by the catch, the flag stays CLEAR, and restart's uncleanRuns()
      // omits the run — a SILENT tail loss the PRD forbids ("admitted and logged,
      // never inferred or fabricated"). Set the flag first; the clearSpillUnclean at
      // the end runs only on a fully-successful close. A marker-write FAILURE must
      // propagate to the outer catch BEFORE takePrefix() mutates the buffer, so the
      // "may be lost" warning reports the full, accurate dropped count and
      // clearSpillUnclean is skipped, so a flag already set stays set for restart;
      // when the failing write is the marker itself (a prior clean flush having
      // cleared the flag), an unwritable manifest can record nothing durably and the
      // loss is admitted by the "may be lost" log alone.
      if (this.buffer.length > 0 || this.pendingRangeFirst !== undefined) {
        await outbox.markSpillUnclean(this.runId, signal);
      }
      if (this.pendingRangeFirst !== undefined && this.pendingRangeLast !== undefined) {
        let committed = false;
        await outbox.appendRangeRecord(this.runId, this.generation, this.pendingRangeFirst, this.pendingRangeLast,
          (identity) => { committed = true; this.reservation?.outboxPending.add(identity); }, signal);
        if (!committed) throw new Error("outbox refused tail range");
        this.pendingRangeFirst = undefined;
        this.pendingRangeLast = undefined;
      }
      while (this.buffer.length > 0) {
        const batch = this.takePrefix();
        if (batch.length === 0) break;
        try {
          let committed = false;
          await outbox.appendSegment(
            this.runId,
            this.generation,
            batch.map((b) => b.msg),
            (identity) => { committed = true; this.reservation?.outboxPending.add(identity); },
            signal,
          );
          if (!committed) throw new Error("outbox refused tail segment");
          this.recordJournalOnly(batch.map((b) => b.msg));
        } catch (err) {
          this.buffer = batch.concat(this.buffer);
          throw err;
        }
      }
      await outbox.clearSpillUnclean(this.runId, signal);
      return !outbox.isDisabled();
    } catch (err) {
      this.log.warn("message batcher: spilling the tail to the outbox on close failed; it may be lost", {
        run_id: this.runId,
        dropped: this.buffer.length + this.pendingRangeWidth(),
        error: errMessage(err),
      });
      return false;
    }
  }

  /** Memory retention only: freeze admission and preserve the assigned tail regardless
   * of the network spill threshold. One attempt shares the caller's cleanup budget.
   * Abort and join the original send before examining the buffer; an uncooperative
   * send keeps this operation pending, even after expiry. No ACK is fabricated.
   */
  async preserveOwnedTail(signal: AbortSignal): Promise<boolean> {
    this.closed = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.inFlightAbort?.abort();
    await this.inFlight;
    if (signal.aborted || this.reservation) return false;
    return this.finalSpillOnClose(signal);
  }

  /** Stop accepting messages and drain the buffer with a few bounded retries.
   * A durability permit signal also cancels a timer-started in-flight post, so
   * close cannot outlive the owning boundary on an independent HTTP timeout. */
  async close(signal?: AbortSignal): Promise<void> {
    this.closed = true;
    // Issue #4201: a switch hold still open at close (a fence or option A stop) releases its frames at
    // the current tail, so they drain like any other buffered frame.
    if (this.switchHold) this.endSwitchHold(this.switchHold);
    if (this.reservation) {
      const r = this.reservation;
      r.state = "failed";
      r.failureReason ??= "cancelled";
      r.abort.abort();
      this.inFlightAbort?.abort();
      await this.inFlight;
      await r.preparing;
      await this.usage.drainConfirmed(0);
      this.usage.release();
      // These messages already own their original sequence numbers. Preserve
      // them for identical replay; the held events must never enter this writer.
      if (this.outbox && !this.outbox.isDisabled()) await this.finalSpillOnClose(signal);
      else if (this.buffer.length || this.pendingRangeFirst !== undefined)
        this.warnUndeliveredAtClose("candidate transport ended without a durable store");
      this.log.warn("closed with candidate transport reservation held", {
        run_id: this.runId, unassigned: r.held.length, assigned_tail: r.tail,
      });
      return;
    }
    await this.usage.drain(undefined, signal);
    // Past close nothing can be retried: stop the recorder so a failing api cannot keep it retrying.
    this.usage.release();
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    // A flush kicked off by the batch timer may be in flight; await it so a
    // failed flush re-buffers its batch before we decide what is left to drain
    // (otherwise close() could observe an empty buffer and return while the
    // in-flight flush later fails and strands those messages).
    const abortInFlight = (): void => this.inFlightAbort?.abort(signal?.reason);
    if (signal?.aborted) abortInFlight();
    else signal?.addEventListener("abort", abortInFlight, { once: true });
    try {
      if (this.inFlight) await this.inFlight;
    } finally {
      signal?.removeEventListener("abort", abortInFlight);
    }
    if (signal?.aborted) {
      this.warnUndeliveredAtClose("durability boundary deadline expired");
      return;
    }
    // PRD #1391 M2: a SPILLED batcher closes to the OUTBOX, not the network — spill the
    // remaining buffer + pending range so the per-worker drainer replays it later, and
    // clear the unclean flag once the tail is durable. Never a network drain here (the
    // api is unreachable, which is why we spilled).
    if (this.spilled) {
      await this.finalSpillOnClose(signal);
      return;
    }
    // A tripped breaker skips the drain entirely. The 3 attempts plus 600ms of
    // sleeps below exist to ride out a blip; a trip has already established that
    // this is not a blip, so buying three more futile round-trips only delays the
    // run's terminal report. The `await this.inFlight` above still runs first and
    // unconditionally — that guard is what stops close() observing an empty buffer
    // while a doomed flush is still airborne, and a trip does not make it less true.
    if (this.tripped) {
      if (this.buffer.length > 0 || this.pendingRangeFirst !== undefined) {
        this.log.warn("message batcher closed with undelivered messages", {
          run_id: this.runId,
          dropped: this.buffer.length + this.pendingRangeWidth(),
          trip_reason: this.tripReason,
          last_rejected_seq: this.buffer[0]?.msg.seq,
        });
      }
      return;
    }
    // Bounded by FAILED attempts, not by total attempts (PRD #108 M3). A flush now
    // posts only a byte-capped prefix, so a large buffer needs several successful
    // rounds to drain; counting those against the bound would strand messages that
    // were landing fine. Progress — the buffer shrank — is free and does not
    // consume an attempt; only an attempt that moved nothing does.
    let failed = 0;
    while (failed < CLOSE_MAX_FAILED_ATTEMPTS && (this.buffer.length > 0 || this.pendingRangeFirst !== undefined)) {
      if (signal?.aborted) break;
      const before = this.buffer.length + this.pendingRangeWidth();
      await this.flushMessages(signal);
      const remaining = this.buffer.length + this.pendingRangeWidth();
      if (remaining === 0) break;
      if (signal?.aborted) break;
      if (remaining < before) continue; // progress (buffer and/or range shrank); keep going
      failed += 1;
      await sleepUnlessAborted(200 * failed, signal);
    }
    if (this.buffer.length > 0 || this.pendingRangeFirst !== undefined)
      this.warnUndeliveredAtClose(signal?.aborted ? "durability boundary deadline expired" : undefined);
  }

  private warnUndeliveredAtClose(reason?: string): void {
    const dropped = this.buffer.length + this.pendingRangeWidth();
    if (dropped === 0) return;
    this.log.warn("message batcher closed with undelivered messages", {
      run_id: this.runId,
      dropped,
      ...(reason ? { reason } : {}),
    });
  }
}

/** Build a tombstone OutgoingMessage from a bare message (the outbox-replay drop
 *  path). Reuses {@link tombstone} — same idempotency + attribution copying — with an
 *  identity redactor, since a replayed drop marker is worker-minted ASCII and the
 *  per-run redactors are not in scope for the worker-level drainer. */
function tombstoneMessage(msg: OutgoingMessage, event: TombstoneEvent, reason: string): OutgoingMessage {
  return tombstone({ msg, bytes: messageBytes(msg) }, event, reason, (s) => s).msg;
}

/**
 * Deliver one replayed outbox record over the messages route with the SAME failure
 * taxonomy as the live batcher (PRD #1391 M2 drain / D2). A transient (5xx/408/429/
 * network) or fatal (401/403/404) error THROWS, so the per-worker drainer stops this
 * run and retries on the next heartbeat (the outbox leaves the record pending). A
 * permanent (400) or oversize (413) rejection SPLITS to isolate the offending
 * message: the poison is tombstoned and the rest still lands ("today's bisection
 * semantics against a segment"), and this resolves so the outbox retires the record.
 *
 * `generation` rides `postMessages`, which sends it on the wire when a
 * credential_switch_v1 capability worker stamps optimistically, or a non-capability
 * worker once the api advertises `claim_generation_fence`. A crash
 * mid-split leaves the record un-retired (the cursor is unchanged), so restart
 * re-drains the whole record — already-delivered seqs dedupe on (run_id, seq).
 */
export async function replaySegment(
  client: WorkerClient,
  runId: string,
  msgs: OutgoingMessage[],
  generation: number | undefined,
  log: Logger,
): Promise<void> {
  if (msgs.length === 0) return;
  try {
    await client.postMessages(runId, msgs, generation);
    return;
  } catch (err) {
    const verdict = classify(err);
    // Stop the drain on a transient/fatal error; the record stays pending for retry.
    if (verdict === "transient" || verdict === "fatal") throw err;
    if (msgs.length === 1) {
      const only = msgs[0]!;
      const event: TombstoneEvent = verdict === "oversize" ? "message_truncated" : "message_dropped";
      const reason =
        verdict === "oversize" ? "the api rejected the message as too large" : "payload rejected by the api";
      log.warn("outbox replay: tombstoning a rejected message and delivering the marker", {
        run_id: runId,
        seq: only.seq,
        kind: only.kind,
      });
      // Post the marker; if even the marker is refused it throws, stopping the drain
      // (the one true drop, surfaced via the run's pending depth) rather than looping.
      await client.postMessages(runId, [tombstoneMessage(only, event, reason)], generation);
      return;
    }
    const mid = Math.floor(msgs.length / 2);
    await replaySegment(client, runId, msgs.slice(0, mid), generation, log);
    await replaySegment(client, runId, msgs.slice(mid), generation, log);
  }
}

function sleepUnlessAborted(ms: number, signal: AbortSignal | undefined): Promise<void> {
  if (!signal) return sleep(ms);
  if (signal.aborted) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    timer.unref?.();
    const onAbort = (): void => {
      clearTimeout(timer);
      resolve();
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
}
