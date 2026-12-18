// PRD #1391 Run B M3b — the write-ahead terminal-report SEND path (D3/D4/D9/D11/D13).
//
// This module owns the CONSUMER half of the terminal-journal store: it journals a run-lane
// terminal outcome BEFORE the first network attempt, then drives it to a durable resolution over
// the /state endpoint. The store half (journalTerminal/readTerminalJournal/retire/staleRetire/
// markBlocked and the canonicaliser) lives in outbox.ts (M3a). The two entry points here:
//
//   journalAndResolveTerminal — the write-ahead helper each terminal SITE calls: canonicalise the
//   body ONCE, journal it (so the outcome is durable before it is first sent), then resolve it. On
//   `reserve_exhausted` (the terminal-sized reserve could not admit it) the outcome is sent
//   UNJOURNALED with an error log, never a silent drop (SC2). Issue #5162: that unjournaled send's ACK is
//   classified, not discarded. A refusal or an answer that does not confirm the run leaves the outcome
//   UNRESOLVED (typed code, one warning, the unjournaled selection held so no competing outcome is sent).
//
//   resolvePendingTerminal — the REUSABLE resolve primitive (M4 also calls it at boot): read the
//   journal, send the canonical bytes (adding the `messages_through_seq` fence ONLY when the api
//   advertised `terminal_fence`, D9), and classify the ack:
//     - 200, or a 409 whose returned status is terminal → settle admission and attempt retirement;
//       a custody guard may retain the journal and evidence after the server outcome settled;
//     - 409 stale_claim → local stale-retire (D11: increments stale_retired, NO server write,
//       NEVER rebinds to a newer generation);
//     - 409 messages_pending → run the gap-fill loop, then re-send;
//     - 409 gap_unrecoverable → mark the journal blocked (D13);
//     - 404 {error:"run not found for this worker",reason:"run_not_owned"} on the run's /state
//       path (issue #2950; first send AND gap-fill re-send) → mark the journal blocked
//       (`run_not_owned`): permanent for the generation, kept intact, never resent or retired;
//     - any other non-terminal 409 (running/claimed/paused/completion-permit mismatch) or an
//       unreadable body / send failure → KEEP the journal for a later resolve.
//
// The send itself is a caller-supplied closure (the run-lane reportState choke point at a run site;
// a direct client.reportState in the judge/review lanes and at M4 boot), so the same primitive
// serves every terminal producer without importing the runner.

import {
  isResponseBodyOverflow,
  isStrict404Body,
  isTerminalAckUnreadable,
  isTransientStatus,
  RequestError,
  stateAckEvidence,
  type TerminalRefusalCode,
  type WorkerClient,
  withUnjournaledTerminalAckScope,
} from "./client.js";
import { resolvePolicyOutcome, type CurrentPolicyAuthority } from "./policy-resolve.js";
import { WORKER_API_PREFIX } from "./protocol.js";
import type { Logger } from "./log.js";
import type { Outbox, ReportRetirementContext } from "./outbox.js";
import { canonicalizeTerminalBody } from "./outbox.js";
import type { MessageGapsResponse, OutgoingMessage, StateAck, StateRequest } from "./protocol.js";
import { KNOWN_RUN_STATUSES } from "./recovery.js";
import { errMessage } from "./util.js";

// Issue #5162: the typed unresolved-terminal error lives beside the other report errors in client.ts (this module
// imports client.ts, never the reverse); it is re-exported here so a terminal-report caller reads one module.
export { TerminalReportUnresolvedError, type TerminalRefusalCode } from "./client.js";

/** Terminal server statuses settle the outcome, while custody can still defer journal retirement. */
const TERMINAL_STATUSES: ReadonlySet<string> = new Set(["completed", "failed", "cancelled"]);

/** Issue #2950: the api's structured "this worker does not own the run" refusal of a /state
 *  report. Strict like `isRunOwnershipLost` (client.ts): a RequestError for POST 404 on exactly this
 *  run's /state path, a body read through EOF (`bodyEvidence.complete`) of at most 1024 raw bytes
 *  (`bodyEvidence.bytes`, measured before trimming; no evidence fails closed) that is a plain JSON object with EXACTLY the keys
 *  `error` and `reason`, the fixed values below. Anything else (plain 404, HTML, extra/renamed key,
 *  another run's path, another method, another status) is not this answer and keeps today's
 *  retry behaviour. */
function isRunNotOwnedStateRefusal(err: unknown, runId: string): boolean {
  return err instanceof RequestError && err.method === "POST" &&
    err.path === `${WORKER_API_PREFIX}/runs/${runId}/state` &&
    isStrict404Body(err, { error: "run not found for this worker", reason: "run_not_owned" });
}

/** Block the journal on the not-owned answer and log once. Never retires or deletes it. */
async function blockRunNotOwned(deps: TerminalOutboxDeps, runId: string, claimGeneration: number): Promise<void> {
  await deps.outbox.markTerminalBlocked(runId, claimGeneration, "run_not_owned");
  deps.log.warn("outbox: terminal journal blocked: the api reports this worker does not own the run; keeping the outcome for operator/owner resolution", {
    run_id: runId,
    claim_generation: claimGeneration,
    journal: `terminal-${claimGeneration}.json`,
  });
}

/** The fixed reason a gap-fill tombstone records (PRD #1391 Run B M3). Mirrors Run A's dropped-range
 *  tombstone shape (event:"message_dropped" + reason) so the browser renders it the same way and the
 *  stream stays contiguous, but names THIS cause — a hole from before the feature, or a dropped
 *  range — so an operator can tell the two apart. */
const GAP_FILL_REASON = "unrecoverable gap";

/** Chunk size for posting gap-fill tombstones — one tombstone per missing seq, batched so a wide gap
 *  never posts thousands of one-message requests. Well under MAX_BATCH_BYTES (tombstones are ~150 B,
 *  so 500 ≈ ~75 KiB), mirroring the outbox drainer's OUTBOX_DRAIN_CHUNK. */
const TOMBSTONE_CHUNK = 500;

/** The outbox + client + config the terminal send path needs. `client` is narrowed to the three
 *  methods used so a test can pass a tiny fake, and so the shape reads as exactly the dependency
 *  surface. */
export interface TerminalOutboxDeps {
  outbox: Outbox;
  client: Pick<WorkerClient, "hasFeature" | "getMessageGaps" | "postMessages"> & Partial<Pick<WorkerClient, "reportPolicyHold" | "supportsPolicyHold">>;
  /** config.gapFillMax — the total per-seq tombstone budget before a hole is declared unrecoverable. */
  gapFillMax: number;
  /** config.outboxTerminalMaxBytes — the per-record canonicaliser cap. */
  terminalMaxBytes: number;
  log: Logger;
}

/** The caller-supplied terminal send: the run-lane reportState choke point (which stamps
 *  claim_generation and drives recovery), or a direct client.reportState in the judge/review lanes.
 *  Returns the ack the resolve path classifies. */
export type SendTerminalState = (body: StateRequest, signal?: AbortSignal) => Promise<StateAck>;

/** Keep the shared store in every lane, including cached dependencies while disabled.
 * Arbitration belongs to journalTerminal, where an exact run's first writer is checked.
 * retainDisabledPolicy records capture purpose; policy capture has no send fallback. */
export function makeTerminalOutboxDeps(
  outbox: Outbox | undefined,
  client: TerminalOutboxDeps["client"],
  opts: { gapFillMax: number; terminalMaxBytes: number; log: Logger; retainDisabledPolicy?: boolean },
): TerminalOutboxDeps | undefined {
  if (!outbox) return undefined;
  return { outbox, client, gapFillMax: opts.gapFillMax, terminalMaxBytes: opts.terminalMaxBytes, log: opts.log };
}

/**
 * Journal a DIRECT-lane terminal report (judge/review) write-ahead then resolve it, or send it
 * un-journaled when no outbox is wired. The judge and review lanes report state DIRECTLY (not
 * through the RunRunner reportState choke point), so the send is `client.reportState(runId, body)`.
 * They journal their terminal STATE only, NEVER the verdict/review POST (D6) — the caller posts the
 * verdict separately, before this, and never through this path.
 *
 * Issue #5162: the result says whether the outcome was delivered. `handled` is a journaled outcome, a send the
 * api answered for this run (applied, a stale claim or source, an already-terminal run), or the un-wired `!deps`
 * send, which stays unclassified (it mirrors the no-outbox send, out of scope). Its `disposition` says which: only
 * `applied` is an api-confirmed transition by this send, and `journaled` keeps today's semantics. `unresolved` is a report the api received and
 * refused or answered without confirming this run, with the typed code; `outstanding` and `winner_unavailable`
 * are competing calls that neither installed nor sent. A caller must not log a success, settle anything or send
 * a competing outcome for any of the three non-`handled` kinds.
 */
export async function postTerminalState(
  deps: TerminalOutboxDeps | undefined,
  client: Pick<WorkerClient, "reportState">,
  args: { runId: string; claimGeneration: number; phase: string; messagesThroughSeq: number; body: StateRequest },
): Promise<TerminalPostResult> {
  const send: SendTerminalState = (b, sig) => client.reportState(args.runId, b, sig);
  if (!deps) {
    await send(args.body);
    return { kind: "handled", disposition: "journaled" };
  }
  return journalAndResolveTerminal(deps, {
    runId: args.runId,
    claimGeneration: args.claimGeneration,
    phase: args.phase,
    messagesThroughSeq: args.messagesThroughSeq,
    body: args.body,
    send,
  });
}

/** Issue #5162: how a `handled` terminal call was settled. Only `applied` is an api-confirmed transition by this
 *  send; `journaled` keeps today's semantics (a journaled outcome, or the un-wired `!deps` send); `stale_claim`,
 *  `stale_source` and `already_terminal` mean the api answered this run in another state, so this send's submitted
 *  transition is not confirmed (the api may have mapped it). */
export type TerminalDisposition = "applied" | "journaled" | "stale_claim" | "stale_source" | "already_terminal";

/** Issue #5162: what a write-ahead terminal call settled (see {@link postTerminalState}). */
export type TerminalPostResult =
  | { kind: "handled"; disposition: TerminalDisposition }
  | { kind: "unresolved"; refusal: TerminalRefusalCode }
  | { kind: "outstanding" }
  | { kind: "winner_unavailable" };

/** Issue #5162: how an unjournaled terminal send ended, for the reserve-exhausted path only. `applied`,
 *  `stale_claim`, `stale_source` and `already_terminal` are resolved (the api answered for this run); `unresolved`
 *  carries the typed refusal and keeps the outcome open. */
export type UnjournaledTerminalOutcome =
  | { kind: "applied" }
  | { kind: "stale_claim" }
  | { kind: "stale_source" }
  | { kind: "already_terminal"; status: string }
  | { kind: "unresolved"; refusal: TerminalRefusalCode };

const unresolved = (refusal: TerminalRefusalCode): UnjournaledTerminalOutcome => ({ kind: "unresolved", refusal });

/**
 * Issue #5162: classify the ACK of an UNJOURNALED terminal report, evaluated top to bottom. Free text and a bare
 * HTTP status prove nothing: only an answer that names THIS run confirms it. `ack.applied` alone cannot say, since
 * for a modelled ACK it is `status === 200`, so the 200 body's own `applied` field is read through
 * {@link stateAckEvidence}.
 *
 *  1. a 200 whose `applied` is present and not a boolean: `malformed_ack`; a 200 with `applied:false`: `not_applied`.
 *  2. a 200 (or the unmodelled 2xx, which carries no run id) must confirm the run: `run.id` equal, ignoring case, to
 *     `runId` and `run.status` in {@link KNOWN_RUN_STATUSES}, else `malformed_ack`; one that also carries a stale or
 *     `messages_pending` / `gap_unrecoverable` marker contradicts itself (`malformed_ack`); otherwise the status is
 *     compared with `submitted`: equal is `applied` (as is `cancelled` for a submitted `failed`, the api's mapping of
 *     an applied failed report on a stopped run), another terminal status is `already_terminal` (the run ended
 *     differently, so this send's transition is unconfirmed), and a non-terminal status is `not_applied`.
 *  3. a non-200 naming a foreign run is `malformed_ack`; `staleClaim` / `staleRevisionSource` resolve as
 *     `stale_claim` / `stale_source`; `messages_pending` / `gap_unrecoverable` stay unresolved with that code; a
 *     terminal status resolves as `already_terminal` only with this run's id (no id: `malformed_ack`); anything
 *     else (including the `{applied:false, status:undefined}` an unmodelled 4xx with terminal text returns) is
 *     `not_applied`.
 */
export function classifyUnjournaledTerminalAck(ack: StateAck, runId: string, submitted: string): UnjournaledTerminalOutcome {
  const evidence = stateAckEvidence(ack);
  if (evidence.malformedApplied) return unresolved("malformed_ack");
  if (evidence.explicitUnapplied) return unresolved("not_applied");
  const sameRun = typeof ack.runId === "string" && ack.runId.toLowerCase() === runId.toLowerCase();
  if (ack.applied) {
    if (!sameRun || ack.status === undefined || !KNOWN_RUN_STATUSES.has(ack.status)) return unresolved("malformed_ack");
    if (ack.staleClaim || ack.staleRevisionSource || ack.reason === "messages_pending" || ack.reason === "gap_unrecoverable")
      return unresolved("malformed_ack");
    if (ack.status === submitted) return { kind: "applied" };
    // The api applies a worker's `failed` as `cancelled` on a run whose stop_kind is cancelled or stopped
    // (workersvc Service.ReportState, the stop_kind switch before the agent_failure default: CancelRunByWorker and
    // CancelRunByWorkerSettlingCancel) and answers 200 with the re-read run, so that answer is an applied `failed`.
    if (submitted === "failed" && ack.status === "cancelled") return { kind: "applied" };
    // A 200 naming this run in another terminal status (the api answers a job `completed` with 200 `failed` when it
    // fails the run without a result) answers this run, but this send's submitted transition is not confirmed (the
    // api may have mapped it).
    if (TERMINAL_STATUSES.has(ack.status)) return { kind: "already_terminal", status: ack.status };
    return unresolved("not_applied");
  }
  if (ack.runId !== undefined && !sameRun) return unresolved("malformed_ack");
  if (ack.staleClaim) return { kind: "stale_claim" };
  if (ack.staleRevisionSource) return { kind: "stale_source" };
  if (ack.reason === "messages_pending" || ack.reason === "gap_unrecoverable") return unresolved(ack.reason);
  if (ack.status !== undefined && TERMINAL_STATUSES.has(ack.status))
    return sameRun ? { kind: "already_terminal", status: ack.status } : unresolved("malformed_ack");
  return unresolved("not_applied");
}

/**
 * Issue #5162: classify a THROWN unjournaled terminal send. Only a received refusal is classified; every other
 * throw (network loss, a timeout, an abort, a 5xx, 408 or 429 after the client's bounded retries, a status-0
 * transport `RequestError`) returns `undefined`, so today's fallback path runs for it.
 *  - a stale-claim 409 resolves as `stale_claim` (defensive: the client returns a `/state` 409 and never throws it);
 *  - the api's "run not owned" 404 stays unresolved as `not_applied`, as the journaled path keeps that case open;
 *  - any other 4xx that is not transient (408 and 429 are) is unresolved `not_applied`, `StateReportUnappliedError`
 *    included;
 *  - a response body that overflowed its cap, or a 200/409 answer whose body read was interrupted inside the
 *    {@link sendUnjournaledTerminal} scope, is a received but unreadable answer: unresolved `malformed_ack`.
 */
export function classifyThrownTerminalRefusal(err: unknown, runId: string): UnjournaledTerminalOutcome | undefined {
  if (isResponseBodyOverflow(err)) return unresolved("malformed_ack");
  if (isTerminalAckUnreadable(err)) return unresolved("malformed_ack");
  if (isStaleClaimRefusal(err)) return { kind: "stale_claim" };
  if (isRunNotOwnedStateRefusal(err, runId)) return unresolved("not_applied");
  if (err instanceof RequestError && err.status >= 400 && !isTransientStatus(err.status)) return unresolved("not_applied");
  return undefined;
}

/** Issue #5162: whether a classified unjournaled outcome lets the caller settle delivery-dependent custody. Only an
 *  applied report, or an already-terminal run whose status is the one submitted, does; a run that is terminal in
 *  another status (a `completed` answered by `cancelled`), a stale claim or source, and an unresolved refusal do not. */
export function unjournaledCustodyAllowed(outcome: UnjournaledTerminalOutcome, submitted: string): boolean {
  return outcome.kind === "applied" || (outcome.kind === "already_terminal" && outcome.status === submitted);
}

/** Issue #5162: the ONE warning an unresolved unjournaled terminal report logs. Fixed text and typed fields only:
 *  never a reason, a response body or an error message from the api, since any of them can echo a credential. */
export function warnUnjournaledTerminalUnresolved(
  log: Logger,
  fields: { runId: string; claimGeneration: number; status: string; refusal: TerminalRefusalCode },
): void {
  log.warn("outbox: unjournaled terminal report unresolved; holding the outcome and sending no competing one", {
    run_id: fields.runId,
    claim_generation: fields.claimGeneration,
    status: fields.status,
    refusal: fields.refusal,
  });
}

interface ResolveArgs {
  currentPolicyAuthority?: CurrentPolicyAuthority;
  runId: string;
  claimGeneration: number;
  send: SendTerminalState;
  signal?: AbortSignal;
  /**
   * Issue #1512 single-flight: what to do when another resolve for the same (runId, claimGeneration)
   * journal is already in flight on this outbox. "wait" (default) serialises behind it, then runs this
   * caller's own resolve (which re-reads the journal, so it is a no-op if the first one retired it).
   * "skip" returns at once (the heartbeat sweep and the drain-retire resolve: the in-flight owner is
   * already driving the journal, and the next heartbeat retries).
   */
  ifBusy?: "wait" | "skip";
  retirementContext?: ReportRetirementContext;
}

/** Issue #1512: the in-flight resolves, keyed by the outbox instance (shared by the Worker and every
 *  runner lane, and usable with duck-typed test fakes) and then by "runId NUL generation". */
const inFlightResolves = new WeakMap<object, Map<string, Promise<void>>>();

/**
 * Journal a run-lane terminal outcome WRITE-AHEAD, then resolve it. The site has already closed /
 * final-flushed its batcher (so `messagesThroughSeq` is the run's DURABLE emitted tail) and passes
 * the report body sans the fence — this canonicalises it ONCE (so the journal and the first send are
 * byte-identical), journals it, and resolves it. On `reserve_exhausted` the outcome is sent
 * UNJOURNALED as today, logged and never silently dropped (SC2).
 */
export async function journalAndResolveTerminal(
  deps: TerminalOutboxDeps,
  args: {
    runId: string;
    claimGeneration: number;
    /** The phase at journal time (what #1390's snapshot reports for a pending outcome after a restart). */
    phase: string;
    /** The run's last emitted seq after the final flush — the DURABLE tail, never a server value. */
    messagesThroughSeq: number;
    body: StateRequest;
    send: SendTerminalState;
    signal?: AbortSignal;
  },
): Promise<TerminalPostResult> {
  const { runId, claimGeneration, phase, messagesThroughSeq, body, send, signal } = args;
  // #1539: the write-ahead install and the send/resolve are now the two exported primitives
  // {@link installTerminalWriteAhead} / {@link sendUnjournaledTerminal} + {@link resolvePendingTerminal},
  // so a caller that must interleave work BETWEEN the install/deferral decision and any resolve (the
  // permanent-failure hook's abort-then-reap, RunRunner.journalAndSendTerminal) can. This helper keeps
  // the write-ahead flow for its direct callers (postTerminalState, the terminal-resolve tests):
  // install → resolvePendingTerminal, fallback → sendUnjournaledTerminal, or deferral without a send.
  // Issue #5162: every caller of this helper opts in to the unjournaled selection, so a competing call for the same
  // run and generation defers while this one's unjournaled send is outstanding or refused.
  const installed = await installTerminalWriteAhead(deps, {
    runId, claimGeneration, phase, messagesThroughSeq, body, selectUnjournaled: true,
  });
  if (!installed.journaled && "deferred" in installed)
    return installed.outstanding === true ? { kind: "outstanding" } : { kind: "winner_unavailable" };
  if (!installed.journaled) {
    // The selection (when the outbox recorded one) stays held only while the outcome is unresolved. A resolved
    // outcome releases it, and so does any throw this module cannot classify: that is today's transport-error
    // path, where the caller's fallback `failed` must be able to install and send as before.
    const selection = installed.selection;
    let keepSelection = false;
    try {
      const outcome = await sendAndClassifyUnjournaledTerminal(deps, installed.canonical, runId, messagesThroughSeq, send, signal);
      if (outcome.kind !== "unresolved") return { kind: "handled", disposition: outcome.kind };
      keepSelection = true;
      warnUnjournaledTerminalUnresolved(deps.log, {
        runId, claimGeneration, status: typeof body.status === "string" ? body.status : "unknown", refusal: outcome.refusal,
      });
      return { kind: "unresolved", refusal: outcome.refusal };
    } finally {
      if (selection !== undefined && !keepSelection) deps.outbox.releaseUnjournaledSelection(runId, claimGeneration, selection);
    }
  }
  await resolvePendingTerminal(deps, { runId, claimGeneration, send, signal });
  return { kind: "handled", disposition: "journaled" };
}

/** Send an unjournaled terminal and classify how it ended: a returned ACK through
 *  {@link classifyUnjournaledTerminalAck}, a thrown received refusal through {@link classifyThrownTerminalRefusal}.
 *  Any other throw propagates unchanged. */
async function sendAndClassifyUnjournaledTerminal(
  deps: TerminalOutboxDeps,
  canonical: Record<string, unknown>,
  runId: string,
  messagesThroughSeq: number,
  send: SendTerminalState,
  signal?: AbortSignal,
): Promise<UnjournaledTerminalOutcome> {
  let ack: StateAck;
  try {
    ack = await sendUnjournaledTerminal(deps, canonical, runId, messagesThroughSeq, send, signal);
  } catch (err) {
    const refused = classifyThrownTerminalRefusal(err, runId);
    if (refused === undefined) throw err;
    return refused;
  }
  return classifyUnjournaledTerminalAck(ack, runId, typeof canonical.status === "string" ? canonical.status : "");
}

/**
 * #1539: the INSTALL-DECISION half of the write-ahead terminal path, split out so a caller can run
 * work BETWEEN the install/deferral decision and any resolve (the permanent-failure hook aborts +
 * reaps the provider after this decision and before any send). Canonicalises the body ONCE (D-A1/D2:
 * the SAME bytes are journalled and sent, so the first send and any replay are byte-identical) and
 * journals it write-ahead.
 *
 * On success it emits the same `outbox: terminal journaled write-ahead` info line the e2e outbox
 * phase gates its api outage on, and returns `{journaled:true}`. On `reserve_exhausted` (the
 * terminal-sized reserve could not admit the journal) it emits the same SC2 error line and returns
 * `{journaled:false, canonical}` so the caller sends the canonical body UNJOURNALED via
 * {@link sendUnjournaledTerminal} — never a silent drop. An unavailable selected winner returns
 * `{journaled:false, deferred:true}` so callers preserve it without sending a competing outcome.
 *
 * Issue #5162: `selectUnjournaled` is the caller's opt-in to the unjournaled selection (see `Outbox`'s
 * `unjournaledSelections`). An opted-in `reserve_exhausted` install records the selection under the run lock and
 * returns its token as `selection` on the `{journaled:false, canonical}` result, so the caller keeps it while its
 * send is outstanding or unresolved and releases it otherwise; every other return carries none, and the selection
 * a deferral would have left is released here first. A call that meets a selection already held (an earlier
 * unjournaled terminal of the same run and generation, outstanding or refused) defers with `outstanding:true`, and
 * neither installs nor sends. Without the opt-in a reserve-exhausted install records nothing.
 */
export async function installTerminalWriteAhead(
  deps: TerminalOutboxDeps,
  args: {
    runId: string; claimGeneration: number; phase: string; messagesThroughSeq: number; body: StateRequest;
    selectUnjournaled?: true;
  },
): Promise<
  | { journaled: true }
  | { journaled: false; deferred: true; outstanding?: true }
  | { journaled: false; canonical: Record<string, unknown>; selection?: symbol }
> {
  const { outbox, terminalMaxBytes, log } = deps;
  const { runId, claimGeneration, phase, messagesThroughSeq, body } = args;
  const canonical = canonicalizeTerminalBody(body as unknown as Record<string, unknown>, terminalMaxBytes);
  const result = args.selectUnjournaled === true
    ? await outbox.journalTerminal(runId, claimGeneration, phase, messagesThroughSeq, canonical, "terminal", { selectUnjournaled: true })
    : await outbox.journalTerminal(runId, claimGeneration, phase, messagesThroughSeq, canonical);
  if (!result.journaled) {
    if (result.reason === "unjournaled_selection") {
      // An unjournaled terminal of this run and generation is outstanding or refused: this competing outcome neither
      // installs nor sends, and it takes no selection of its own.
      log.info("outbox: unjournaled terminal outstanding; deferring competing outcome", {});
      return { journaled: false, deferred: true, outstanding: true };
    }
    const selection = result.reason === "reserve_exhausted" ? result.selection : undefined;
    const release = (): void => {
      if (selection !== undefined) outbox.releaseUnjournaledSelection(runId, claimGeneration, selection);
    };
    let deferred: boolean;
    try {
      deferred = result.reason === "winner_unavailable" || await outbox.hasPendingPolicyOutcome(runId);
    } catch (err) {
      release();
      throw err;
    }
    if (deferred) {
      release();
      log.info("outbox: selected terminal winner unavailable; deferring outcome", {});
      return { journaled: false, deferred: true };
    }
    // reserve_exhausted (SC2): the terminal-sized reserve could not admit the journal. The caller
    // sends the canonical body UNJOURNALED, keeping today's semantics — the send's own retries apply
    // and a throw propagates to the executor catch (which finds NO journal and takes today's fallback).
    log.error("outbox: terminal journal reserve exhausted; sending outcome unjournaled (SC2)", {
      run_id: runId,
      claim_generation: claimGeneration,
      status: typeof canonical.status === "string" ? canonical.status : "unknown",
    });
    return selection === undefined ? { journaled: false, canonical } : { journaled: false, canonical, selection };
  }
  // The outcome is now DURABLE on disk (before its first send). Emitted on the success path so an
  // observer can tell the terminal has been journaled write-ahead — the e2e outbox phase (case 3/4/5)
  // gates its api outage on this line instead of a fixed sleep, holding the api down until the run has
  // actually reached AND journaled its terminal regardless of runner speed (`wait_terminal_lost`).
  log.info("outbox: terminal journaled write-ahead", {
    run_id: runId,
    claim_generation: claimGeneration,
    messages_through_seq: messagesThroughSeq,
    status: typeof canonical.status === "string" ? canonical.status : "unknown",
  });
  return { journaled: true };
}

/**
 * #1539: the UNJOURNALED-send half (the `reserve_exhausted` fallback of the write-ahead path):
 * send the already-canonical body with the fence when advertised. Byte-for-byte today's
 * `send(withTerminalFence(...))`, split out so both {@link journalAndResolveTerminal} and
 * RunRunner.journalAndSendTerminal reuse it. A throw propagates to the caller (the executor catch
 * finds NO journal and takes today's fallback). Issue #5162: it returns the raw ACK, which the caller
 * classifies ({@link classifyUnjournaledTerminalAck}); the base discarded it.
 */
export async function sendUnjournaledTerminal(
  deps: TerminalOutboxDeps,
  canonical: Record<string, unknown>,
  runId: string,
  messagesThroughSeq: number,
  send: SendTerminalState,
  signal?: AbortSignal,
): Promise<StateAck> {
  const body = withTerminalFence(deps, canonical, messagesThroughSeq);
  // Issue #5162: inside this scope the client turns an answered-but-unreadable ACK body into a
  // TerminalAckUnreadableError instead of re-POSTing, since the api may have applied the terminal.
  if (typeof canonical.status === "string")
    return withUnjournaledTerminalAckScope({ runId, status: canonical.status }, () => send(body, signal));
  return send(body, signal);
}

/**
 * The reusable resolve primitive: read the run's pending terminal journal, send its canonical bytes
 * (adding the fence only when the api advertised `terminal_fence`), and classify the ack (see the
 * module header). Never THROWS on an expected failure — a send that exhausts its retries or a
 * transport blip leaves the journal installed for a later resolve, so a run-lane terminal site never
 * falls through to a second `failed` once the write-ahead journal exists (fact 2, D5).
 *
 * @public — the boot-time resolve (M4) is its cross-module consumer: on startup the worker resolves
 * every pending terminal journal (send, retire/stale-retire/mark-blocked) BEFORE its claim loops
 * start, with a direct client.reportState send. Used within this file today by journalAndResolveTerminal
 * (the write-ahead path) and postTerminalState (the judge/review path).
 */
export async function resolvePendingTerminal(deps: TerminalOutboxDeps, args: ResolveArgs): Promise<void> {
  // Issue #1512: single-flight per journal. The heartbeat sweep, the drain-retire resolve, the boot
  // resolve, the live hook's re-drive and every lane's site can all reach the same journal; two
  // concurrent sends of one terminal would race each other's retire. The registry is process-local
  // and keyed by the outbox instance.
  let inFlight = inFlightResolves.get(deps.outbox);
  if (!inFlight) {
    inFlight = new Map();
    inFlightResolves.set(deps.outbox, inFlight);
  }
  const key = `${args.runId}\u0000${args.claimGeneration}`;
  for (let busy = inFlight.get(key); busy; busy = inFlight.get(key)) {
    if (args.ifBusy === "skip") return;
    await busy; // never rejects (see below); loop in case another waiter registered first
  }
  // No await between the last check and the registration, so exactly one caller becomes the owner.
  const run = resolvePendingTerminalOnce(deps, args);
  const settled = run.then(
    () => undefined,
    () => undefined,
  );
  inFlight.set(key, settled);
  try {
    await run;
  } finally {
    if (inFlight.get(key) === settled) inFlight.delete(key);
  }
}

async function resolvePendingTerminalOnce(deps: TerminalOutboxDeps, args: ResolveArgs): Promise<void> {
  const { outbox, log } = deps;
  const { runId, claimGeneration, send, signal } = args;
  await outbox.retryPendingPolicyJournal?.(runId, claimGeneration);
  const captured = typeof outbox.readTerminalJournalForRetirement === "function"
    ? await outbox.readTerminalJournalForRetirement(runId, claimGeneration, {
      ...args.retirementContext, signal: args.retirementContext?.signal ?? signal,
    }) : undefined;
  const journal = typeof outbox.readTerminalJournalForRetirement === "function"
    ? captured?.journal : await outbox.readTerminalJournal(runId, claimGeneration);
  if (captured) args = { ...args, retirementContext: captured.context };
  if (!journal) return; // already retired / never installed / unreadable — nothing to resolve
  if (journal.outcome_kind === "policy_hold") {
    await resolvePolicyOutcome(deps, args, journal);
    return;
  }
  if (journal.blocked) return; // permanently blocked (D13): owner-resolved, never auto-retried here
  let ack: StateAck;
  try {
    ack = await send(withTerminalFence(deps, journal.body, journal.messagesThroughSeq), signal);
  } catch (err) {
    if (isRunNotOwnedStateRefusal(err, runId)) {
      await blockRunNotOwned(deps, runId, claimGeneration);
      return;
    }
    // The send exhausted its bounded retries, hit a fatal 4xx we do not classify, or was aborted.
    // Leave the journal installed (the outcome is durable) for a later resolve, and do NOT rethrow.
    // Issue #4574: a bounded, credential-independent diagnostic. A resolve may run long after the lane
    // that journaled it exited (sweep, drain, boot) with no per-run redactor, and a response body can
    // echo a secret, so the response body is never logged here.
    log.warn("outbox: terminal report send failed; leaving the journal for a later resolve", {
      run_id: runId,
      claim_generation: claimGeneration,
      error: terminalSendFailureDiagnostic(err),
    });
    return;
  }
  if (ack.reason === "messages_pending") {
    await gapFillLoop(deps, args, journal.messagesThroughSeq, journal.body);
    return;
  }
  await actOnAck(deps, args, ack);
}

/** Admission bookkeeping is advisory: failure must never skip the existing retirement attempt. */
async function markServerSettledBestEffort(deps: TerminalOutboxDeps, args: ResolveArgs): Promise<void> {
  try {
    await deps.outbox.markTerminalServerSettled(args.runId, args.claimGeneration, args.retirementContext);
  } catch {
    deps.log.debug("outbox: server-settled observation failed; attempting retirement", {
      run_id: args.runId, claim_generation: args.claimGeneration,
    });
  }
}

/** Classify a terminal-report ack that is NOT `messages_pending` and act on it. Order matters:
 *  stale_claim outranks a terminal status (a superseded generation must local-retire, never write). */
async function actOnAck(deps: TerminalOutboxDeps, args: ResolveArgs, ack: StateAck): Promise<void> {
  const { outbox } = deps;
  const { runId, claimGeneration } = args;
  if (ack.applied) {
    // 200: the transition landed. Retire the journal (the outcome is the run's outcome now).
    await markServerSettledBestEffort(deps, args);
    await outbox.retireTerminal(runId, claimGeneration, args.retirementContext);
    return;
  }
  if (ack.staleClaim || ack.staleRevisionSource) {
    // An obsolete claim or source gate cannot authorize this terminal outcome.
    // Local-retire (D11) — increments
    // stale_retired, writes NOTHING to the server, and NEVER rebinds the outcome to a new generation.
    await outbox.staleRetireTerminal(runId, claimGeneration);
    return;
  }
  if (ack.reason === "gap_unrecoverable") {
    // 409 gap_unrecoverable: the hole below the fence exceeds the api's bound — mark blocked (D13).
    await outbox.markTerminalBlocked(runId, claimGeneration, "gap_unrecoverable");
    return;
  }
  if (ack.status !== undefined && TERMINAL_STATUSES.has(ack.status)) {
    // 409 whose returned status is terminal: the outcome already landed (a lost ack after a prior
    // commit, or a racing cancel). Stop advertising the exact outcome even if custody
    // retains the journal; this observation grants no deletion authority.
    await markServerSettledBestEffort(deps, args);
    await outbox.retireTerminal(runId, claimGeneration, args.retirementContext);
    return;
  }
  // Any other non-terminal 409 (running / claimed / paused / completion-permit mismatch) or an
  // unreadable body: KEEP the journal — a later resolve retries it (fact 5).
}

/**
 * The gap-fill loop (D3): while the terminal report is refused `messages_pending`, read the run's
 * missing seq ranges up to the fence, fill each with ONE per-seq "unrecoverable gap" tombstone
 * carrying the journal's claim generation (so a NEWER flight refuses it as stale_claim rather than
 * having it touched), then re-send. Bounded by `gapFillMax`; past the bound, or on `gap_unrecoverable`,
 * mark the journal blocked and stop (D13). A tombstone append refused stale_claim stale-retires the
 * journal and stops (D11).
 */
async function gapFillLoop(
  deps: TerminalOutboxDeps,
  args: ResolveArgs,
  fence: number,
  body: Record<string, unknown>,
): Promise<void> {
  const { outbox, client, gapFillMax, log } = deps;
  const { runId, claimGeneration, send, signal } = args;
  let filledTotal = 0;
  for (;;) {
    if (signal?.aborted) return; // aborted: leave the journal for a later resolve
    // N3 (data-loss race): a gap-fill tombstone declares a seq UNRECOVERABLE, so it must run ONLY
    // on a run whose message outbox is fully drained. If the drainer still holds undrained segments
    // for this run (spilled during the same outage that is only now recovering), those segments
    // cover seqs at/below the fence and the drainer WILL replay them — tombstoning here would race
    // the drainer and destroy recoverable messages (the very hole the api reported is transient,
    // closing as the drain lands). KEEP the journal and leave it for a later resolve after the drain
    // completes; per the PRD gap-fill is only for a run "whose outbox is fully drained and still
    // refused". Re-checked each pass so a drain that starts mid-loop stops the fill.
    if (outbox.hasUndrainedMessages(runId)) {
      log.info(
        "outbox: terminal messages_pending but the run still has UNDRAINED message segments; leaving the journal for after the drain (not tombstoning)",
        { run_id: runId },
      );
      return;
    }
    // Collect every currently-missing seq in [1..fence], paging by keyset cursor. The gaps shrink as
    // we fill, but the keyset walk runs over higher closers than what we fill, so one pass covers the
    // whole hole (the trailing gap max_present..fence is included via the api's sentinel).
    const seqs: number[] = [];
    let cursor = 0;
    let overBound = false;
    for (;;) {
      if (signal?.aborted) return;
      let page: MessageGapsResponse;
      try {
        page = await client.getMessageGaps(runId, claimGeneration, fence, undefined, cursor);
      } catch (err) {
        log.warn("outbox: message-gaps read failed during gap fill; leaving the journal", {
          run_id: runId,
          error: terminalSendFailureDiagnostic(err),
        });
        return;
      }
      for (const gap of page.gaps) {
        for (let seq = gap.first; seq <= gap.last; seq++) {
          if (filledTotal + seqs.length >= gapFillMax) {
            overBound = true;
            break;
          }
          seqs.push(seq);
        }
        if (overBound) break;
      }
      if (overBound || page.next_cursor === undefined) break;
      cursor = page.next_cursor;
    }
    if (overBound) {
      log.warn("outbox: gap fill would exceed WORKER_GAP_FILL_MAX; marking the terminal blocked", {
        run_id: runId,
        gap_fill_max: gapFillMax,
      });
      await outbox.markTerminalBlocked(runId, claimGeneration, "gap_unrecoverable");
      return;
    }
    const filledThisPass = seqs.length;
    for (let i = 0; i < seqs.length; i += TOMBSTONE_CHUNK) {
      const chunk = seqs.slice(i, i + TOMBSTONE_CHUNK).map((seq) => gapTombstone(seq));
      const outcome = await appendTombstones(deps, runId, chunk, claimGeneration, signal);
      if (outcome === "stale_claim") {
        // A newer flight owns the run — the fenced tombstone was refused. Local-retire (D11) and stop.
        log.warn("outbox: gap-fill tombstone refused as stale claim; stale-retiring the journal", {
          run_id: runId,
        });
        await outbox.staleRetireTerminal(runId, claimGeneration);
        return;
      }
      if (outcome === "error") return; // transient: leave the journal for a later resolve
      filledTotal += chunk.length;
    }
    // Re-send the terminal report now the gaps up to the fence are filled.
    let ack: StateAck;
    try {
      ack = await send(withTerminalFence(deps, body, fence), signal);
    } catch (err) {
      if (isRunNotOwnedStateRefusal(err, runId)) {
        await blockRunNotOwned(deps, runId, claimGeneration);
        return;
      }
      log.warn("outbox: terminal re-send failed after gap fill; leaving the journal", {
        run_id: runId,
        error: terminalSendFailureDiagnostic(err),
      });
      return;
    }
    if (ack.reason === "messages_pending") {
      // Still pending. If this pass filled NOTHING (no fillable gap, yet the fence is unsatisfied),
      // there is no progress to be made — mark blocked rather than spin forever.
      if (filledThisPass === 0) {
        log.warn("outbox: terminal still messages_pending with no fillable gap; marking blocked", {
          run_id: runId,
        });
        await outbox.markTerminalBlocked(runId, claimGeneration, "gap_unrecoverable");
        return;
      }
      continue; // re-read the (now smaller) gaps and fill again
    }
    await actOnAck(deps, args, ack);
    return;
  }
}

/** Post a chunk of gap-fill tombstones, carrying the journal's claim generation so a fenced api
 *  refuses them as `stale_claim` once a newer flight owns the run. Returns whether they landed, were
 *  stale-refused (a 409 whose body carries the stale_claim disposition), or hit a transient error. */
async function appendTombstones(
  deps: TerminalOutboxDeps,
  runId: string,
  msgs: OutgoingMessage[],
  claimGeneration: number,
  signal?: AbortSignal,
): Promise<"sent" | "stale_claim" | "error"> {
  try {
    await deps.client.postMessages(runId, msgs, claimGeneration, signal);
    return "sent";
  } catch (err) {
    // Nit: read the PARSED top-level `disposition` off the 409 body (the same key readRunAck reads
    // stale_claim from), never a fragile substring match on the raw JSON — a `"stale_claim"` literal
    // could otherwise appear inside an unrelated error/message field and be misclassified.
    if (isStaleClaimRefusal(err)) {
      return "stale_claim";
    }
    deps.log.warn("outbox: gap-fill tombstone append failed", { run_id: runId, error: errMessage(err) });
    return "error";
  }
}

/** Whether `err` is the api's stale-claim refusal: a 409 RequestError whose PARSED top-level
 *  `disposition` is "stale_claim" (the claim was released or superseded by a reclaim). Shared by
 *  the gap-fill tombstone append above and the judge/task-review advice posts (issue #1423), which
 *  abandon the superseded flight on it rather than fail the run. */
export function isStaleClaimRefusal(err: unknown): boolean {
  return err instanceof RequestError && err.status === 409 && has409Disposition(err.body, "stale_claim");
}

/** Parse a 409 RequestError body and report whether its TOP-LEVEL `disposition` equals `want`
 *  (mirrors readRunAck's `parsed?.disposition === "stale_claim"` read). Total-by-construction: a
 *  non-JSON or shapeless body answers false, so a malformed refusal is never misread as a stale
 *  claim. */
function has409Disposition(body: string, want: string): boolean {
  try {
    const parsed = JSON.parse(body) as { disposition?: unknown };
    return parsed?.disposition === want;
  } catch {
    return false;
  }
}

/** One per-seq "unrecoverable gap" tombstone (PRD #1391 Run B M3). Shape mirrors Run A's dropped
 *  tombstone so the browser renders it identically and the stream stays contiguous. */
function gapTombstone(seq: number): OutgoingMessage {
  return {
    seq,
    kind: "status",
    agent: "worker",
    payload: { text: `message unrecoverable: gap (seq ${seq})`, event: "message_dropped", reason: GAP_FILL_REASON },
  };
}

/** Add the `messages_through_seq` fence to a terminal body ONLY when the api advertised
 *  `terminal_fence` (D9): never send a fence to an api that would strict-decode it as an unknown
 *  field. The journalled body never carries the fence, so this is the single place it is added. */
function withTerminalFence(deps: TerminalOutboxDeps, body: Record<string, unknown>, fence: number): StateRequest {
  const out: StateRequest = { ...(body as unknown as StateRequest) };
  if (deps.client.hasFeature("terminal_fence")) out.messages_through_seq = fence;
  else delete out.messages_through_seq;
  return out;
}

/** Issue #4574: the terminal-send failure log line names the request and status, or only the error class,
 *  never a response body or free-form message text (which can echo a credential). */
function terminalSendFailureDiagnostic(err: unknown): string {
  if (err instanceof RequestError) return `${err.method} ${err.path} returned ${err.status}`;
  if (err instanceof Error) return err.name === "Error" ? "send failed" : `send failed (${err.name})`;
  return "send failed";
}
