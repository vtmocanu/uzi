// Issue #5162: a refused unjournaled terminal report is never treated as delivered.
//
// The classifier half: every row of the D-d table in `terminal-resolve.ts` (the ACK of the reserve-exhausted,
// UNJOURNALED terminal send), the thrown-refusal rows, the custody predicate, the fixed warning, and the
// `postTerminalState` results through a real `Outbox` forced to reserve exhaustion. ACKs are built through the REAL
// client seam (a `WorkerClient` over a fake `fetch` returning raw HTTP bodies) wherever the row depends on how the
// client lifts `run.id` / `run.status` or marks `applied`, so a fake ACK can never drift from what the client yields.

import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { setImmediate as delayTurn } from "node:timers/promises";

import {
  isResponseBodyOverflow, isTerminalAckUnreadable, RequestError, StateReportUnappliedError, TerminalAckUnreadableError,
  TerminalReportUnresolvedError as ClientTerminalError, WorkerClient, withUnjournaledTerminalAckScope,
} from "../src/client.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
import { Outbox } from "../src/outbox.js";
import type { StateAck, StateRequest } from "../src/protocol.js";
import { KNOWN_RUN_STATUSES } from "../src/recovery.js";
import {
  classifyThrownTerminalRefusal,
  classifyUnjournaledTerminalAck,
  journalAndResolveTerminal,
  makeTerminalOutboxDeps,
  postTerminalState,
  TerminalReportUnresolvedError,
  unjournaledCustodyAllowed,
  warnUnjournaledTerminalUnresolved,
  type TerminalOutboxDeps,
  type TerminalRefusalCode,
  type UnjournaledTerminalOutcome,
} from "../src/terminal-resolve.js";
import { makeClaim, nullLogger, recordingLogger, waitForTestEvent } from "./helpers.js";

const RUN = "0a1b2c3d-1111-4222-8333-444455556666";
const OTHER_RUN = "9f8e7d6c-aaaa-4bbb-8ccc-ddddeeee0000";
const THIRD_RUN = "5a5a5a5a-bbbb-4ccc-8ddd-eeeeffff1111";
const GEN = 3;
const FENCE = 7;
/** Assembled, not a token shape: stands in for server text a refusal might echo. It must not contain "terminal",
 *  which the client reads as free text meaning the run is already terminal. */
const SENTINEL = "leak-marker-" + "7f3a9c" + "-body-text";
const WARN_MSG = "outbox: unjournaled terminal report unresolved; holding the outcome and sending no competing one";
const OUTSTANDING_MSG = "outbox: unjournaled terminal outstanding; deferring competing outcome";

// ── the real client seam ───────────────────────────────────────────────────────────────────────────────────

interface Wire { path: string; body: Record<string, unknown> | null }
type Line = { level: string; msg: string; [key: string]: unknown };

function apiHarness(
  answer: (call: number, path: string, signal?: AbortSignal | null) => Response | Promise<Response>,
  opts: { features?: string[]; retrySchedule?: number[]; httpTimeoutMs?: number; beforeRecord?: () => Promise<void> } = {},
) {
  const wires: Wire[] = [];
  const { logger, lines } = recordingLogger();
  const client = new WorkerClient("http://ack.test", "join-token", "0.1.0-test", logger, {
    fetch: (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const apiPath = new URL(String(input)).pathname;
      if (opts.beforeRecord) await opts.beforeRecord(); // issue #5247: lets a test delay the first fetch before it is recorded
      wires.push({ path: apiPath, body: init?.body === undefined ? null : JSON.parse(String(init.body)) as Record<string, unknown> });
      return answer(wires.length, apiPath, init?.signal);
    }) as typeof fetch,
    ...(opts.httpTimeoutMs !== undefined ? { httpTimeoutMs: opts.httpTimeoutMs } : {}),
    sleep: async () => {},
    terminalRetrySchedule: opts.retrySchedule ?? [],
  });
  client.protocolFeatures = opts.features ?? ["claim_generation_fence", "terminal_fence"];
  return { client, wires, logger, lines: lines as Line[] };
}

type FirstWireOutcome =
  | { kind: "wire" }
  | { kind: "settled"; value?: unknown; error?: unknown }
  | { kind: "timeout" };

/** Issue #5247: an event-driven bounded wait for the first send to reach the wire. Every arm resolves to a tagged
 *  sentinel, so nothing rejects unhandled and a call that settles early or a timeout fails with a named assertion. */
async function awaitFirstWire(signal: Promise<void>, call: Promise<unknown>, ms: number, label: string): Promise<void> {
  let timer: NodeJS.Timeout | undefined;
  let outcome: FirstWireOutcome;
  try {
    outcome = await Promise.race([
      signal.then((): FirstWireOutcome => ({ kind: "wire" }), (error: unknown): FirstWireOutcome => ({ kind: "settled", error })),
      call.then((value): FirstWireOutcome => ({ kind: "settled", value }), (error: unknown): FirstWireOutcome => ({ kind: "settled", error })),
      new Promise<FirstWireOutcome>((resolve) => { timer = setTimeout(() => resolve({ kind: "timeout" }), ms); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
  if (outcome.kind === "wire") return;
  if (outcome.kind === "timeout") {
    throw new assert.AssertionError({ message: `${label}: first send not on the wire within ${ms} ms` });
  }
  const what = outcome.error !== undefined
    ? (outcome.error instanceof Error ? `${outcome.error.name}: ${outcome.error.message}` : String(outcome.error))
    : JSON.stringify(outcome.value);
  throw new assert.AssertionError({ message: `${label}: the call settled before the first send was on the wire: ${what}` });
}

/** Bounded join that never throws: waits for `p` to settle (either way) for at most `ms`. */
async function settleWithin(p: Promise<unknown>, ms: number): Promise<void> {
  let timer: NodeJS.Timeout | undefined;
  try {
    await Promise.race([
      p.then(() => undefined, () => undefined),
      new Promise<void>((resolve) => { timer = setTimeout(resolve, ms); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

const completedReport = { status: "completed", claim_generation: GEN } as StateRequest;
const respond = (status: number, body: unknown): Response =>
  typeof body === "string" ? new Response(body, { status }) : body === undefined ? new Response(null, { status }) : Response.json(body, { status });

/** The ACK the real client yields for one raw HTTP answer. */
async function ackOf(status: number, body: unknown): Promise<StateAck> {
  const h = apiHarness(() => respond(status, body));
  return h.client.reportState(RUN, completedReport);
}

/** What the real client throws for one raw HTTP answer (after its own bounded retries). */
async function thrownOf(status: number, body: unknown, retrySchedule: number[] = []): Promise<unknown> {
  const h = apiHarness(() => respond(status, body), { retrySchedule });
  const settled = await h.client.reportState(RUN, completedReport).then(
    (ack) => ({ ack }), (error: unknown) => ({ error }));
  assert.ok("error" in settled, "the client was expected to throw, got " + JSON.stringify(settled));
  return settled.error;
}

const confirming = (status = "completed", id = RUN, extra: Record<string, unknown> = {}) => ({ run: { id, status }, ...extra });

// ── D-d: the ACK rows, in table order ───────────────────────────────────────────────────────────────────

describe("issue #5162 D-d: classifying the ACK of an unjournaled terminal report", () => {
  const unresolved = (refusal: TerminalRefusalCode): UnjournaledTerminalOutcome => ({ kind: "unresolved", refusal });
  const cases: Array<[string, number, unknown, UnjournaledTerminalOutcome]> = [
    // row 1: a 200 whose `applied` is present and not a boolean, then a 200 with `applied:false`
    ["200 applied:\"false\" (a string) with the confirming shape", 200, confirming("completed", RUN, { applied: "false" }), unresolved("malformed_ack")],
    ["200 applied:null with the confirming shape", 200, confirming("completed", RUN, { applied: null }), unresolved("malformed_ack")],
    ["200 applied:0", 200, { applied: 0 }, unresolved("malformed_ack")],
    ["200 applied:false with the confirming (applied) shape", 200, confirming("completed", RUN, { applied: false }), unresolved("not_applied")],
    ["200 applied:false alone", 200, { applied: false }, unresolved("not_applied")],
    // row 3: a 200 without the confirming shape
    ["200 {}", 200, {}, unresolved("malformed_ack")],
    ["200 {\"error\":\"denied\"}", 200, { error: "denied" }, unresolved("malformed_ack")],
    ["200 {\"run\":\"x\"}", 200, { run: "x" }, unresolved("malformed_ack")],
    ["200 {\"run\":{}}", 200, { run: {} }, unresolved("malformed_ack")],
    ["200 with a run that has a status and no id", 200, { run: { status: "completed" } }, unresolved("malformed_ack")],
    ["200 with a non-string run.id", 200, { run: { id: 5, status: "completed" } }, unresolved("malformed_ack")],
    ["200 with a foreign run.id", 200, confirming("completed", OTHER_RUN), unresolved("malformed_ack")],
    ["200 with an empty run.status", 200, confirming(""), unresolved("malformed_ack")],
    ["200 with an unknown run.status", 200, confirming("bogus"), unresolved("malformed_ack")],
    ["200 with no run.status", 200, { run: { id: RUN } }, unresolved("malformed_ack")],
    ["200 with an empty body", 200, "", unresolved("malformed_ack")],
    ["200 with a JSON null body", 200, "null", unresolved("malformed_ack")],
    ["200 with an unparseable body", 200, "<html>", unresolved("malformed_ack")],
    // row 4: a 2xx other than 200 (the unmodelled ACK, which carries no run id)
    ["204 (the unmodelled ACK)", 204, undefined, unresolved("malformed_ack")],
    ["202 even with a confirming-looking body", 202, confirming(), unresolved("malformed_ack")],
    // row 5: a confirming 200 that also carries a contradicting marker
    ["confirming 200 that also says stale_claim", 200, confirming("completed", RUN, { disposition: "stale_claim" }), unresolved("malformed_ack")],
    ["confirming 200 that also says stale_revision_source", 200, confirming("completed", RUN, { reason: "stale_revision_source" }), unresolved("malformed_ack")],
    ["confirming 200 that also says messages_pending", 200, confirming("completed", RUN, { reason: "messages_pending" }), unresolved("malformed_ack")],
    ["confirming 200 that also says gap_unrecoverable", 200, confirming("completed", RUN, { reason: "gap_unrecoverable" }), unresolved("malformed_ack")],
    // row 6: the confirming 200
    ["confirming 200", 200, confirming(), { kind: "applied" }],
    ["confirming 200 with the id in another case", 200, confirming("completed", RUN.toUpperCase()), { kind: "applied" }],
    ["confirming 200 with another reason string", 200, confirming("completed", RUN, { reason: "custody_unsettled" }), { kind: "applied" }],
    ["confirming 200 with an explicit applied:true", 200, confirming("completed", RUN, { applied: true }), { kind: "applied" }],
    // row 7: a non-200 whose run.id is present and foreign (it outranks every later row)
    ["409 terminal status of a foreign run", 409, confirming("completed", OTHER_RUN), unresolved("malformed_ack")],
    ["409 stale claim of a foreign run", 409, confirming("running", OTHER_RUN, { disposition: "stale_claim" }), unresolved("malformed_ack")],
    ["409 messages_pending of a foreign run", 409, confirming("running", OTHER_RUN, { reason: "messages_pending" }), unresolved("malformed_ack")],
    // row 8: stale claim / stale source (resolved)
    ["409 stale claim", 409, confirming("cancelled", RUN, { disposition: "stale_claim" }), { kind: "stale_claim" }],
    ["409 stale claim without a run", 409, { disposition: "stale_claim" }, { kind: "stale_claim" }],
    ["409 stale revision source", 409, confirming("running", RUN, { reason: "stale_revision_source" }), { kind: "stale_source" }],
    ["409 stale claim also carrying messages_pending (stale outranks it)", 409, confirming("running", RUN, { disposition: "stale_claim", reason: "messages_pending" }), { kind: "stale_claim" }],
    // row 9: messages_pending / gap_unrecoverable (unresolved with that code)
    ["409 messages_pending", 409, confirming("running", RUN, { reason: "messages_pending" }), unresolved("messages_pending")],
    ["409 gap_unrecoverable", 409, confirming("running", RUN, { reason: "gap_unrecoverable" }), unresolved("gap_unrecoverable")],
    ["409 messages_pending without a run", 409, { reason: "messages_pending" }, unresolved("messages_pending")],
    ["409 messages_pending on a terminal status (the reason outranks the status)", 409, confirming("completed", RUN, { reason: "messages_pending" }), unresolved("messages_pending")],
    // row 10: a terminal status with this run's id (resolved)
    ["409 completed", 409, confirming("completed"), { kind: "already_terminal", status: "completed" }],
    ["409 failed", 409, confirming("failed"), { kind: "already_terminal", status: "failed" }],
    ["409 cancelled", 409, confirming("cancelled"), { kind: "already_terminal", status: "cancelled" }],
    ["409 cancelled with the id in another case", 409, confirming("cancelled", RUN.toUpperCase()), { kind: "already_terminal", status: "cancelled" }],
    // row 11: a terminal status with no run.id is not a confirmation
    ["409 terminal status without run.id", 409, { run: { status: "completed" } }, unresolved("malformed_ack")],
    ["409 terminal status with a non-string run.id", 409, { run: { id: 5, status: "completed" } }, unresolved("malformed_ack")],
    // row 12: any other non-200
    ["409 running", 409, confirming("running"), unresolved("not_applied")],
    ["409 {}", 409, {}, unresolved("not_applied")],
    ["409 with an unknown status", 409, confirming("bogus"), unresolved("not_applied")],
    ["409 with no body", 409, "", unresolved("not_applied")],
    ["a 4xx whose text says terminal (the client's {applied:false, status:undefined})", 422, { error: "run is already terminal" }, unresolved("not_applied")],
  ];
  for (const [name, status, body, expected] of cases) {
    it(name, async () => {
      const ack = await ackOf(status, body);
      assert.deepEqual(classifyUnjournaledTerminalAck(ack, RUN, "completed"), expected, JSON.stringify({ applied: ack.applied, runId: ack.runId, status: ack.status }));
    });
  }

  it("a same-run 200 cancelled is an applied failed (the api maps a stopped run's failed to cancelled) but not an applied completed", async () => {
    const failedCancelled = classifyUnjournaledTerminalAck(await ackOf(200, confirming("cancelled")), RUN, "failed");
    assert.deepEqual(failedCancelled, { kind: "applied" });
    assert.equal(unjournaledCustodyAllowed(failedCancelled, "failed"), true, "the applied mapping keeps custody settlement");
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(200, confirming("cancelled")), RUN, "completed"), { kind: "already_terminal", status: "cancelled" });
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(409, confirming("cancelled")), RUN, "failed"), { kind: "already_terminal", status: "cancelled" },
      "the 409 branch is unchanged");
  });

  it("a same-run 200 is read against the submitted status: equal applies, another terminal status is already_terminal, a non-terminal one is not applied", async () => {
    for (const status of KNOWN_RUN_STATUSES) {
      const expected = status === "completed" ? { kind: "applied" }
        : ["completed", "failed", "cancelled"].includes(status) ? { kind: "already_terminal", status } : unresolved("not_applied");
      assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(200, confirming(status)), RUN, "completed"), expected, status);
    }
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(200, confirming("running")), RUN, "completed"), unresolved("not_applied"),
      "a 200 running for a submitted completed is not an applied completion");
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(200, confirming("failed")), RUN, "completed"), { kind: "already_terminal", status: "failed" },
      "the api answers a job completed with a 200 failed when it failed the run without a result");
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(200, confirming("failed")), RUN, "failed"), { kind: "applied" });
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(409, confirming("completed")), RUN, "completed"), { kind: "already_terminal", status: "completed" });
    assert.deepEqual(classifyUnjournaledTerminalAck(await ackOf(409, confirming("running", RUN, { disposition: "stale_claim" })), RUN, "completed"), { kind: "stale_claim" });
  });

  it("rows are evaluated in order: a malformed applied outranks stale evidence, and a foreign id outranks a terminal status", () => {
    // Pure objects for combinations the client cannot produce from one body.
    assert.deepEqual(classifyUnjournaledTerminalAck({ applied: false, status: "completed", runId: 5 }, RUN, "completed"), { kind: "unresolved", refusal: "malformed_ack" },
      "a present run id that is not this run's (here a number) is foreign");
    assert.deepEqual(classifyUnjournaledTerminalAck({ applied: false, status: "completed", runId: RUN, staleClaim: true }, RUN, "completed"), { kind: "stale_claim" });
    assert.deepEqual(classifyUnjournaledTerminalAck({ applied: false, status: undefined }, RUN, "completed"), { kind: "unresolved", refusal: "not_applied" });
    assert.deepEqual(classifyUnjournaledTerminalAck({ staleClaim: true } as StateAck, RUN, "completed"), { kind: "stale_claim" },
      "an ACK that omits `applied` altogether is read as a refusal");
  });
});

// ── D-a: a thrown report ────────────────────────────────────────────────────────────────────────────────

describe("issue #5162 D-a: classifying a thrown unjournaled terminal report", () => {
  const stateApi = `/api/worker/runs/${RUN}/state`;
  const refused = (status: number, body = ""): RequestError => new RequestError("POST", stateApi, status, body);

  it("a received 4xx refusal is unresolved not_applied, through the real client", async () => {
    for (const status of [400, 401, 403, 404, 410, 413, 422]) {
      const err = await thrownOf(status, { error: "refused " + SENTINEL });
      assert.ok(err instanceof RequestError && err.status === status, String(status));
      assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "not_applied" }, String(status));
    }
  });

  it("the api's run-not-owned 404 stays unresolved not_applied (the journaled path keeps that case open)", async () => {
    const err = await thrownOf(404, { error: "run not found for this worker", reason: "run_not_owned" });
    assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "not_applied" });
  });

  it("a StateReportUnappliedError (a proven-unapplied strict-decode refusal) is unresolved not_applied", () => {
    const err = new StateReportUnappliedError(RUN, refused(400, JSON.stringify({ error: "invalid request body" })));
    assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "not_applied" });
  });

  it("a thrown stale-claim 409 resolves as stale_claim; a thrown 409 with another body does not", () => {
    assert.deepEqual(classifyThrownTerminalRefusal(refused(409, JSON.stringify({ disposition: "stale_claim" })), RUN), { kind: "stale_claim" });
    assert.deepEqual(classifyThrownTerminalRefusal(refused(409, JSON.stringify({ disposition: "other" })), RUN), { kind: "unresolved", refusal: "not_applied" });
    assert.deepEqual(classifyThrownTerminalRefusal(refused(409, "not json"), RUN), { kind: "unresolved", refusal: "not_applied" });
  });

  it("a response body that overflowed its cap is unresolved malformed_ack", async () => {
    const err = await thrownOf(200, { run: { id: RUN, status: "completed", issue_description: "x".repeat(6 * 1024 * 1024) } });
    assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "malformed_ack" });
  });

  it("every other throw is not classified, so today's path runs", async () => {
    // Transient statuses end as a RequestError only after the client's bounded retries.
    for (const status of [408, 429, 500, 503]) {
      const err = await thrownOf(status, { error: "busy" }, [1, 1]);
      assert.ok(err instanceof RequestError && err.status === status, String(status));
      assert.equal(classifyThrownTerminalRefusal(err, RUN), undefined, String(status));
    }
    const dropped = apiHarness(() => { throw new TypeError("fetch failed"); });
    const lost = await dropped.client.reportState(RUN, completedReport).then(() => undefined, (error: unknown) => error);
    assert.ok(lost !== undefined, "a dropped connection throws");
    assert.equal(classifyThrownTerminalRefusal(lost, RUN), undefined, "a dropped connection");
    assert.equal(classifyThrownTerminalRefusal(refused(0, "worker pause transport failed"), RUN), undefined, "status 0");
    for (const status of [200, 302, 399]) assert.equal(classifyThrownTerminalRefusal(refused(status), RUN), undefined, "below 400: " + status);
    assert.equal(classifyThrownTerminalRefusal(new Error("boom"), RUN), undefined);
    assert.equal(classifyThrownTerminalRefusal(new DOMException("aborted", "AbortError"), RUN), undefined);
    assert.equal(classifyThrownTerminalRefusal(new TerminalReportUnresolvedError("not_applied"), RUN), undefined, "the typed error itself is never reclassified");
    assert.equal(classifyThrownTerminalRefusal(undefined, RUN), undefined);
    assert.equal(classifyThrownTerminalRefusal("a string", RUN), undefined);
  });
});

// ── custody, the warning and the typed error ─────────────────────────────────────────────────────────────

describe("issue #5162: custody, the warning and the typed error", () => {
  it("unjournaledCustodyAllowed is true only for an applied report or the submitted status already terminal", () => {
    assert.equal(unjournaledCustodyAllowed({ kind: "applied" }, "completed"), true);
    assert.equal(unjournaledCustodyAllowed({ kind: "already_terminal", status: "completed" }, "completed"), true);
    assert.equal(unjournaledCustodyAllowed({ kind: "already_terminal", status: "failed" }, "failed"), true);
    assert.equal(unjournaledCustodyAllowed({ kind: "already_terminal", status: "cancelled" }, "completed"), false,
      "a completed report answered by a cancelled run gets no custody");
    assert.equal(unjournaledCustodyAllowed({ kind: "stale_claim" }, "completed"), false);
    assert.equal(unjournaledCustodyAllowed({ kind: "stale_source" }, "completed"), false);
    for (const refusal of ["messages_pending", "gap_unrecoverable", "not_applied", "malformed_ack"] as const)
      assert.equal(unjournaledCustodyAllowed({ kind: "unresolved", refusal }, "completed"), false, refusal);
  });

  it("the warning is one fixed message with typed fields and nothing from a response", () => {
    const { logger, lines } = recordingLogger();
    warnUnjournaledTerminalUnresolved(logger, { runId: RUN, claimGeneration: GEN, status: "completed", refusal: "messages_pending" });
    assert.deepEqual(lines, [{
      level: "warn", msg: WARN_MSG, run_id: RUN, claim_generation: GEN, status: "completed", refusal: "messages_pending",
    }]);
  });

  it("the typed error carries fixed text, its code and the same class the client defines", () => {
    const err = new TerminalReportUnresolvedError("gap_unrecoverable");
    assert.equal(err.message, "terminal report refused; outcome unresolved");
    assert.equal(err.name, "TerminalReportUnresolvedError");
    assert.equal(err.refusal, "gap_unrecoverable");
    assert.equal(TerminalReportUnresolvedError, ClientTerminalError, "terminal-resolve re-exports the client's class");
    assert.ok(!/push|reject|denied|hook|workflow|secret/i.test(err.message), "shares no token with the push-failure matchers");
  });
});

// ── a real Outbox forced to reserve exhaustion ────────────────────────────────────────────────────────────

const tmpDirs: string[] = [];
afterEach(async () => {
  for (const dir of tmpDirs.splice(0)) await fs.rm(dir, { recursive: true, force: true }).catch(() => undefined);
});

/** A real Outbox disabled at `init()`: its key file is unusable, so the store fails closed. Every terminal install
 *  then ends `reserve_exhausted`, the path that sends the outcome unjournaled. */
async function disabledOutbox(): Promise<Outbox> {
  const dir = await fs.mkdtemp(path.join(await fs.realpath(os.tmpdir()), "unjournaled-refusal-"));
  tmpDirs.push(dir);
  const options = { root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 1e6, maxBytes: 1e6, retentionMs: 86_400_000 };
  await new Outbox(options).init();
  await fs.writeFile(path.join(options.root, ".key"), "invalid");
  const outbox = new Outbox(options);
  await outbox.init();
  assert.equal(outbox.isDisabled(), true, "the store is disabled at init()");
  return outbox;
}

async function enabledOutbox(): Promise<Outbox> {
  const dir = await fs.mkdtemp(path.join(await fs.realpath(os.tmpdir()), "unjournaled-refusal-"));
  tmpDirs.push(dir);
  const outbox = new Outbox({ root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 86_400_000 });
  await outbox.init();
  assert.equal(outbox.isDisabled(), false);
  return outbox;
}

const failedReport = { status: "failed", failure_reason: "x", claim_generation: GEN } as StateRequest;
const post = (deps: TerminalOutboxDeps | undefined, h: { client: WorkerClient }, body: StateRequest, runId = RUN, generation = GEN) =>
  postTerminalState(deps, h.client, { runId, claimGeneration: generation, phase: "running", messagesThroughSeq: FENCE, body });
const depsOf = (outbox: Outbox, h: { client: WorkerClient; logger: ReturnType<typeof recordingLogger>["logger"] }): TerminalOutboxDeps => {
  const deps = makeTerminalOutboxDeps(outbox, h.client, { gapFillMax: 100, terminalMaxBytes: 1 << 20, log: h.logger });
  assert.ok(deps);
  return deps;
};
const warnings = (lines: Line[]) => lines.filter((l) => l.level === "warn" && l.msg === WARN_MSG);
const stateWires = (wires: Wire[]) => wires.filter((w) => w.path.endsWith("/state"));

describe("issue #5162: postTerminalState on the reserve-exhausted path", () => {
  it("applied control: handled, the selection is released, and the wire carries the status and the fence", async () => {
    const outbox = await disabledOutbox();
    const h = apiHarness(() => Response.json(confirming()));
    const deps = depsOf(outbox, h);
    assert.deepEqual(await post(deps, h, completedReport), { kind: "handled", disposition: "applied" });
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false);
    assert.deepEqual(stateWires(h.wires).map((w) => [w.body?.status, w.body?.messages_through_seq]), [["completed", FENCE]]);
    assert.equal(warnings(h.lines).length, 0);
    // The harness still answers 200 `completed`, which for a submitted `failed` is another terminal status.
    assert.deepEqual(await post(deps, h, failedReport), { kind: "handled", disposition: "already_terminal" }, "a released selection lets a later call send");
    assert.equal(stateWires(h.wires).length, 2);
  });

  for (const [name, status, body, refusal] of [
    ["409 messages_pending", 409, confirming("running", RUN, { reason: "messages_pending" }), "messages_pending"],
    ["409 gap_unrecoverable", 409, confirming("running", RUN, { reason: "gap_unrecoverable" }), "gap_unrecoverable"],
    ["a 200 with applied:false", 200, confirming("completed", RUN, { applied: false }), "not_applied"],
    ["a 200 with a non-boolean applied", 200, confirming("completed", RUN, { applied: "yes" }), "malformed_ack"],
    ["a 200 {\"error\":\"denied\"}", 200, { error: "denied" }, "malformed_ack"],
    ["a 200 {}", 200, {}, "malformed_ack"],
    ["a 200 {\"run\":{}}", 200, { run: {} }, "malformed_ack"],
    ["a 200 naming a foreign run", 200, confirming("completed", OTHER_RUN), "malformed_ack"],
    ["a 204", 204, undefined, "malformed_ack"],
    ["a 409 of a foreign run", 409, confirming("completed", OTHER_RUN), "malformed_ack"],
    ["a 409 terminal status without a run id", 409, { run: { status: "completed" } }, "malformed_ack"],
  ] as const) {
    it(`${name}: unresolved ${refusal}, one fixed warning, the selection held, no competing outcome sent`, async () => {
      const outbox = await disabledOutbox();
      const h = apiHarness(() => respond(status, body));
      const deps = depsOf(outbox, h);
      assert.deepEqual(await post(deps, h, completedReport), { kind: "unresolved", refusal });
      assert.deepEqual(warnings(h.lines).map((l) => ({ ...l })), [{
        level: "warn", msg: WARN_MSG, run_id: RUN, claim_generation: GEN, status: "completed", refusal,
      }]);
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true, "the refused outcome keeps the selection");
      // A competing `failed` for the same generation neither installs nor sends.
      assert.deepEqual(await post(deps, h, failedReport), { kind: "outstanding" });
      assert.equal(stateWires(h.wires).length, 1, "no second wire");
      assert.equal(h.lines.filter((l) => l.msg === OUTSTANDING_MSG).length, 1, "the deferral is one fixed info line");
      assert.equal(warnings(h.lines).length, 1, "the deferral warns nothing further");
      // Another generation and another run are independent (a third run, so a body naming OTHER_RUN stays foreign).
      assert.deepEqual((await post(deps, h, completedReport, RUN, GEN + 1)).kind, "unresolved");
      assert.deepEqual((await post(deps, h, completedReport, THIRD_RUN, GEN)).kind, "unresolved");
      assert.equal(stateWires(h.wires).length, 3);
    });
  }

  it("a thrown 422 whose body carries server text is unresolved not_applied and the text reaches no log record", async () => {
    const outbox = await disabledOutbox();
    const h = apiHarness(() => Response.json({ error: "refused " + SENTINEL, reason: SENTINEL }, { status: 422 }));
    const deps = depsOf(outbox, h);
    assert.deepEqual(await post(deps, h, completedReport), { kind: "unresolved", refusal: "not_applied" });
    assert.equal(warnings(h.lines).length, 1);
    assert.equal(JSON.stringify(h.lines).includes(SENTINEL), false, "no log record carries response text");
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true);
    assert.deepEqual(await post(deps, h, failedReport), { kind: "outstanding" });
    assert.equal(stateWires(h.wires).length, 1);
  });

  it("controls: stale claim, stale source and an already-terminal run are handled and release the selection", async () => {
    for (const [body, disposition] of [
      [confirming("cancelled", RUN, { disposition: "stale_claim" }), "stale_claim"],
      [confirming("running", RUN, { reason: "stale_revision_source" }), "stale_source"],
      [confirming("cancelled"), "already_terminal"],
    ] as const) {
      const outbox = await disabledOutbox();
      const h = apiHarness(() => Response.json(body, { status: 409 }));
      const deps = depsOf(outbox, h);
      assert.deepEqual(await post(deps, h, completedReport), { kind: "handled", disposition }, JSON.stringify(body));
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false);
      assert.equal(warnings(h.lines).length, 0);
      assert.deepEqual(await post(deps, h, failedReport).then((r) => r.kind), "handled");
      assert.equal(stateWires(h.wires).length, 2, "the released selection lets a later outcome send, as at base");
    }
  });

  it("a same-run 200 for another status: failed answering a completed is already_terminal, running answering it stays unresolved", async () => {
    const mismatched = apiHarness(() => Response.json(confirming("failed")));
    assert.deepEqual(await post(depsOf(await disabledOutbox(), mismatched), mismatched, completedReport), { kind: "handled", disposition: "already_terminal" });
    assert.equal(warnings(mismatched.lines).length, 0);
    const running = apiHarness(() => Response.json(confirming("running")));
    const outbox = await disabledOutbox();
    assert.deepEqual(await post(depsOf(outbox, running), running, completedReport), { kind: "unresolved", refusal: "not_applied" });
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true, "an unconfirmed running answer keeps the selection");
    assert.deepEqual(await post(depsOf(outbox, running), running, failedReport), { kind: "outstanding" });
  });

  it("control: a dropped connection throws unchanged, releases the selection, and the fallback failed installs and sends", async () => {
    const outbox = await disabledOutbox();
    let calls = 0;
    const h = apiHarness(() => {
      calls++;
      if (calls === 1) throw new TypeError("fetch failed");
      return Response.json(confirming("failed"));
    });
    const deps = depsOf(outbox, h);
    await assert.rejects(post(deps, h, completedReport), { name: "TypeError", message: "fetch failed" });
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false, "an unclassified throw releases the selection");
    assert.equal(warnings(h.lines).length, 0);
    assert.deepEqual((await post(deps, h, failedReport)).kind, "handled");
    assert.deepEqual(stateWires(h.wires).map((w) => w.body?.status), ["completed", "failed"], "the fallback failed was sent once");
  });

  it("control: a transient status that exhausts the client's retries throws and releases the selection", async () => {
    const outbox = await disabledOutbox();
    const h = apiHarness(() => Response.json({ error: "busy" }, { status: 503 }), { retrySchedule: [1, 1] });
    const deps = depsOf(outbox, h);
    await assert.rejects(post(deps, h, completedReport), (err: unknown) => err instanceof RequestError && err.status === 503);
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false);
    assert.equal(warnings(h.lines).length, 0);
  });

  it("a call that meets an outstanding unjournaled send returns outstanding without any wire, then the holder resolves", async () => {
    const outbox = await disabledOutbox();
    let release!: (response: Response) => void;
    const held = new Promise<Response>((resolve) => { release = resolve; });
    // Issue #5247: wait for the first wire by event, not by a fixed turn count; the first fetch is deliberately slowed.
    let markFirstWire!: () => void;
    const firstWireSeen = new Promise<void>((resolve) => { markFirstWire = resolve; });
    let fetches = 0;
    const beforeRecord = async (): Promise<void> => {
      if (++fetches === 1) for (let i = 0; i < 600; i++) await delayTurn();
    };
    const h = apiHarness((call) => {
      if (call === 1) { markFirstWire(); return held; }
      return Response.json(confirming("failed"));
    }, { beforeRecord });
    const deps = depsOf(outbox, h);
    const first = post(deps, h, completedReport);
    try {
      await awaitFirstWire(firstWireSeen, first, 10_000, "first send");
      assert.equal(h.wires.length, 1, "the first send is on the wire and its answer is held");
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true);
      assert.deepEqual(await post(deps, h, failedReport), { kind: "outstanding" });
      assert.equal(h.wires.length, 1, "no wire for the competing outcome");
      assert.equal(h.lines.filter((l) => l.msg === OUTSTANDING_MSG).length, 1);
      release(Response.json(confirming()));
      assert.deepEqual(await first, { kind: "handled", disposition: "applied" });
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false, "the applied holder releases the selection");
      assert.deepEqual((await post(deps, h, failedReport)).kind, "handled");
    } finally {
      release(Response.json(confirming()));
      await settleWithin(first, 5_000);
    }
  });

  it("control: a first send that never reaches the wire fails the bounded wait with zero wires and a bounded join", async () => {
    const outbox = await disabledOutbox();
    const firstWireSeen = new Promise<void>(() => {});
    let markFetchEntered!: () => void;
    const fetchEntered = new Promise<void>((resolve) => { markFetchEntered = resolve; });
    const h = apiHarness(() => Response.json(confirming()), {
      beforeRecord: () => { markFetchEntered(); return new Promise<void>(() => {}); },
    });
    const deps = depsOf(outbox, h);
    const first = post(deps, h, completedReport);
    first.catch(() => undefined); // observed below; never left as an unhandled rejection while we wait for fetch entry
    // The mock fetch must actually be entered (and stalled before recording) before the 50 ms bound starts, so the
    // control cannot pass on post()'s own pre-fetch work.
    await waitForTestEvent(fetchEntered, "zero-wire control: mock fetch entered", 10_000);
    await assert.rejects(awaitFirstWire(firstWireSeen, first, 50, "first send"), { message: "first send: first send not on the wire within 50 ms" });
    assert.equal(h.wires.length, 0);
    // `first` stays pending by design (its fetch never records); the join is bounded and never throws.
    await settleWithin(first, 50);
  });

  it("control: a call that settles before the first-wire signal fails the bounded wait naming the result", async () => {
    const outbox = await disabledOutbox();
    const firstWireSeen = new Promise<void>(() => {});
    const h = apiHarness(() => Response.json(confirming()));
    const deps = depsOf(outbox, h);
    const first = post(deps, h, completedReport);
    await assert.rejects(
      awaitFirstWire(firstWireSeen, first, 10_000, "first send"),
      (err: unknown) => err instanceof assert.AssertionError && err.message.includes('{"kind":"handled","disposition":"applied"}'),
    );
  });

  it("a pending policy outcome defers the call as winner_unavailable with no wire and no selection", async () => {
    const outbox = await disabledOutbox();
    const policy = await outbox.journalPolicyHold(RUN, {
      outcome_id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", source_generation: 1, claim_generation: 1,
      detail: "refused", cause: "refused", continuation_mode: "same_conversation", published: false,
      tag: "cyberPolicy", phase: "implementation", correlation_id: "pr-" + "a".repeat(32) + "-1",
    });
    assert.equal(policy.journaled, false);
    const h = apiHarness(() => Response.json(confirming()));
    const deps = depsOf(outbox, h);
    assert.deepEqual(await post(deps, h, completedReport), { kind: "winner_unavailable" });
    assert.equal(h.wires.length, 0);
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false);
    assert.equal(warnings(h.lines).length, 0);
    assert.equal(h.lines.filter((l) => l.msg === OUTSTANDING_MSG).length, 0, "this deferral is the existing winner-unavailable one");
    assert.ok(h.lines.some((l) => l.msg === "outbox: selected terminal winner unavailable; deferring outcome"));
  });

  it("journalAndResolveTerminal returns the same results for a direct caller", async () => {
    const outbox = await disabledOutbox();
    const h = apiHarness(() => Response.json(confirming("running", RUN, { reason: "messages_pending" }), { status: 409 }));
    const deps = depsOf(outbox, h);
    const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
    const result = await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send });
    assert.deepEqual(result, { kind: "unresolved", refusal: "messages_pending" });
  });

  it("the un-wired send (no outbox) stays unclassified: a refusal is handled, and a throw propagates", async () => {
    const refusing = apiHarness(() => Response.json(confirming("running", RUN, { reason: "messages_pending" }), { status: 409 }));
    assert.deepEqual(await post(undefined, refusing, completedReport), { kind: "handled", disposition: "journaled" });
    assert.equal(stateWires(refusing.wires).length, 1);
    assert.equal(warnings(refusing.lines).length, 0);
    const throwing = apiHarness(() => Response.json({ error: "refused" }, { status: 422 }));
    await assert.rejects(post(undefined, throwing, completedReport), (err: unknown) => err instanceof RequestError && err.status === 422);
  });

  it("the journaled path is unchanged: a durable journal is handled whatever the ACK, with no classification or selection", async () => {
    for (const body of [confirming("completed"), confirming("running", RUN, { reason: "gap_unrecoverable" })]) {
      const outbox = await enabledOutbox();
      const h = apiHarness(() => Response.json(body, { status: 409 }));
      const deps = depsOf(outbox, h);
      assert.deepEqual(await post(deps, h, completedReport), { kind: "handled", disposition: "journaled" }, JSON.stringify(body));
      assert.equal(warnings(h.lines).length, 0);
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false);
      assert.equal(stateWires(h.wires).length, 1);
    }
  });
});

// ── an answered terminal whose body read is interrupted ───────────────────────────────────────────────────

/** A response whose headers arrive and whose body stream then errors: the api answered, the answer is unreadable. */
const interrupted = (status = 200): Response =>
  new Response(new ReadableStream({ pull(controller) { controller.error(new Error("socket reset " + SENTINEL)); } }, { highWaterMark: 0 }), { status });

describe("issue #5162: an answered but unreadable terminal acknowledgement", () => {
  it("unjournaled path: one POST, unresolved malformed_ack, the selection held, and a competing failed is outstanding", async () => {
    for (const status of [200, 409]) {
      const outbox = await disabledOutbox();
      const h = apiHarness((call) => call === 1 ? interrupted(status) : Response.json(confirming()), { retrySchedule: [0, 0] });
      const deps = depsOf(outbox, h);
      const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
      const result = await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send });
      assert.deepEqual(result, { kind: "unresolved", refusal: "malformed_ack" }, String(status));
      assert.equal(stateWires(h.wires).length, 1, "the interrupted answer is never re-POSTed");
      assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true, "the selection is retained");
      assert.equal(JSON.stringify(h.lines).includes(SENTINEL), false, "no log record carries the read error text");
      const failedSend = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
      assert.deepEqual(
        await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: failedReport, send: failedSend }),
        { kind: "outstanding" });
      assert.equal(stateWires(h.wires).length, 1, "the competing failed sends nothing");
    }
  });

  it("a caller abort mid-body is classified: the send was received, so unresolved malformed_ack, the selection held, a competing failed outstanding", async () => {
    const outbox = await disabledOutbox();
    const controller = new AbortController();
    const h = apiHarness(() => new Response(new ReadableStream({ pull(c) { controller.abort(); c.error(new Error("aborted mid-body")); } }, { highWaterMark: 0 }), { status: 200 }),
      { retrySchedule: [0, 0] });
    const deps = depsOf(outbox, h);
    const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
    const result = await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send, signal: controller.signal });
    assert.deepEqual(result, { kind: "unresolved", refusal: "malformed_ack" });
    assert.equal(stateWires(h.wires).length, 1, "one POST");
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true, "the selection is retained");
    assert.deepEqual(
      await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: failedReport, send }),
      { kind: "outstanding" });
    assert.equal(stateWires(h.wires).length, 1, "the competing failed sends nothing");
  });

  it("a budget that expires mid-body, through journalAndResolveTerminal, is malformed_ack with the selection held", async () => {
    const outbox = await disabledOutbox();
    let t = 0;
    const budget = new MaintenanceBudget(1000, () => t);
    // The budget really expires (its signal aborts) while the body is being read.
    const h = apiHarness(() => new Response(new ReadableStream({
      pull(c) { t = 10_000_000; try { budget.check(); } catch (e) { c.error(e); } },
    }, { highWaterMark: 0 }), { status: 200 }), { retrySchedule: [0, 0] });
    const deps = depsOf(outbox, h);
    const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
    const result = await MaintenanceBudget.run(budget, () =>
      journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send }));
    assert.deepEqual(result, { kind: "unresolved", refusal: "malformed_ack" });
    assert.throws(() => budget.check(), "the budget really is exhausted");
    assert.equal(stateWires(h.wires).length, 1, "one POST");
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true, "the selection is retained");
  });

  it("an HTTP timeout mid-body with no caller signal is malformed_ack after one POST", async () => {
    const outbox = await disabledOutbox();
    const h = apiHarness((_call, _path, signal) => new Response(new ReadableStream({
      start(c) { signal?.addEventListener("abort", () => c.error(signal.reason), { once: true }); },
    }, { highWaterMark: 0 }), { status: 200 }), { retrySchedule: [0, 0], httpTimeoutMs: 50 });
    const deps = depsOf(outbox, h);
    const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
    const result = await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send });
    assert.deepEqual(result, { kind: "unresolved", refusal: "malformed_ack" });
    assert.equal(stateWires(h.wires).length, 1, "one POST");
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), true);
  });

  it("control: a failure before the headers propagates unclassified through journalAndResolveTerminal and releases the selection", async () => {
    const outbox = await disabledOutbox();
    let calls = 0;
    const h = apiHarness(() => { calls++; if (calls === 1) throw new TypeError("fetch failed"); return Response.json(confirming("failed")); });
    const deps = depsOf(outbox, h);
    const send = (body: StateRequest, signal?: AbortSignal) => h.client.reportState(RUN, body, signal);
    await assert.rejects(
      journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: completedReport, send }),
      { name: "TypeError", message: "fetch failed" });
    assert.equal(outbox.hasUnjournaledSelection(RUN, GEN), false, "the selection is released");
    assert.deepEqual(
      (await journalAndResolveTerminal(deps, { runId: RUN, claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: failedReport, send })).kind,
      "handled", "a competing install is no longer deferred as outstanding");
  });

  it("client contract: an outer budget check that throws cannot replace the unreadable classification", async () => {
    let t = 0;
    const budget = new MaintenanceBudget(1000, () => t);
    const h = apiHarness(() => new Response(new ReadableStream({ pull(c) { t = 10_000_000; c.error(new Error("socket reset")); } }, { highWaterMark: 0 }), { status: 200 }),
      { retrySchedule: [0, 0] });
    const err = await MaintenanceBudget.run(budget, () =>
      withUnjournaledTerminalAckScope({ runId: RUN, status: "completed" }, () => h.client.reportState(RUN, completedReport))
    ).then(() => undefined, (e: unknown) => e);
    assert.ok(err instanceof TerminalAckUnreadableError, String(err));
    assert.equal(stateWires(h.wires).length, 1);
    assert.throws(() => budget.check(), "the budget really is exhausted");
  });

  it("client contract: an outer budget check that throws cannot replace an overflowing answer's classification", async () => {
    let t = 0;
    const budget = new MaintenanceBudget(1000, () => t);
    // The budget expires in the cleanup after the overflow is detected, so the outer catch meets the overflow after expiry.
    const huge = new TextEncoder().encode(JSON.stringify({ run: { id: RUN, status: "completed", issue_description: "x".repeat(6 * 1024 * 1024) } }));
    const h = apiHarness(() => new Response(new ReadableStream({ pull(c) { c.enqueue(huge); }, cancel() { t = 10_000_000; } }, { highWaterMark: 0 }), { status: 200 }),
      { retrySchedule: [0, 0] });
    const err = await MaintenanceBudget.run(budget, () =>
      withUnjournaledTerminalAckScope({ runId: RUN, status: "completed" }, () => h.client.reportState(RUN, completedReport))
    ).then(() => undefined, (e: unknown) => e);
    assert.equal(isResponseBodyOverflow(err), true, String(err));
    assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "malformed_ack" });
    assert.equal(stateWires(h.wires).length, 1);
    assert.throws(() => budget.check(), "the budget really is exhausted");
  });

  it("control: the same interrupted-then-valid server on the journaled path re-POSTs", async () => {
    const outbox = await enabledOutbox();
    const h = apiHarness((call) => call === 1 ? interrupted() : Response.json(confirming()), { retrySchedule: [0, 0] });
    const deps = depsOf(outbox, h);
    assert.deepEqual(await post(deps, h, completedReport), { kind: "handled", disposition: "journaled" });
    assert.equal(stateWires(h.wires).length, 2);
  });

  it("control: outside the scope, or for another run or status, the interrupted read is retried as before", async () => {
    const scopes: Array<{ runId: string; status: string } | undefined> = [undefined, { runId: OTHER_RUN, status: "completed" }, { runId: RUN, status: "failed" }];
    for (const scope of scopes) {
      const h = apiHarness((call) => call === 1 ? interrupted() : Response.json(confirming()), { retrySchedule: [0, 0] });
      const run = () => h.client.reportState(RUN, completedReport);
      const ack = await (scope === undefined ? run() : withUnjournaledTerminalAckScope(scope, run));
      assert.equal(ack.applied, true);
      assert.equal(stateWires(h.wires).length, 2, JSON.stringify(scope));
    }
  });

  it("control: a connection dropped before the headers stays transient and unclassified inside the scope", async () => {
    const h = apiHarness((call) => { if (call === 1) throw new TypeError("fetch failed"); return Response.json(confirming()); }, { retrySchedule: [0, 0] });
    const ack = await withUnjournaledTerminalAckScope({ runId: RUN, status: "completed" }, () => h.client.reportState(RUN, completedReport));
    assert.equal(ack.applied, true);
    assert.equal(stateWires(h.wires).length, 2, "retried");
    const dropped = apiHarness(() => { throw new TypeError("fetch failed"); }, { retrySchedule: [0] });
    const err = await withUnjournaledTerminalAckScope({ runId: RUN, status: "completed" }, () => dropped.client.reportState(RUN, completedReport))
      .then(() => undefined, (e: unknown) => e);
    assert.ok(err instanceof TypeError && !isTerminalAckUnreadable(err));
    assert.equal(classifyThrownTerminalRefusal(err, RUN), undefined);
    assert.equal(stateWires(dropped.wires).length, 2);
  });

  it("an unreadable answer is classified malformed_ack and carries fixed text", () => {
    const err = new TerminalAckUnreadableError();
    assert.deepEqual(classifyThrownTerminalRefusal(err, RUN), { kind: "unresolved", refusal: "malformed_ack" });
    assert.equal(isTerminalAckUnreadable(err), true);
    assert.equal(isTerminalAckUnreadable(new Error("x")), false);
    assert.equal(err.message, "terminal acknowledgement received but unreadable");
  });
});

// ── Codex admission is unchanged ────────────────────────────────────────────────────────────────────────

describe("issue #5162: Codex admission is unchanged by the classification", () => {
  const feature = "codex_account_admission_signal_v1";
  const subscription = {
    auth_mode: "subscription" as const, access_token: "fixture-access", capability: "fixture-capability",
    generation: 3, chatgpt_account_id: "fixture-account", chatgpt_plan_type: null,
  };

  async function admissionFixture(stateAnswer: (body: Record<string, unknown>) => Response) {
    const claim = makeClaim({ kind: "issue", claim_generation: 7, secrets: { forge_pat: "fixture-pat", codex: subscription } });
    const atPost: Array<{ owned: boolean; closed: Array<[string, number]> }> = [];
    let client!: WorkerClient;
    const closedMarks = () => [...(client as unknown as { codexAdmissionClosed: Map<string, number> }).codexAdmissionClosed];
    client = new WorkerClient("https://api.invalid", "join-fixture", "test", nullLogger(), {
      terminalRetrySchedule: [], sleep: async () => {},
      fetch: (async (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
        const apiPath = String(url).replace("https://api.invalid", "");
        if (apiPath.startsWith("/api/worker/runs/claim")) return Response.json(claim);
        if (apiPath.endsWith("/codex/admission-signal")) return new Response(null, { status: 204 });
        const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        // What the client's admission bookkeeping looks like at the moment the POST reaches the transport.
        atPost.push({ owned: client.codexAdmissionReporter(claim.run_id, 7) !== undefined, closed: closedMarks() });
        return stateAnswer(body);
      }) as typeof fetch,
    });
    client.protocolFeatures = [feature, "claim_generation_fence"];
    await client.claimRun();
    assert.ok(client.codexAdmissionReporter(claim.run_id, 7), "the claim owns an admission generation");
    return { client, claim, atPost, closedMarks };
  }

  it("a terminal /state POST closes the generation before the transport call, and an unapplied 200 with stale and terminal fields changes nothing further", async () => {
    const f = await admissionFixture(() => Response.json({
      applied: false, disposition: "stale_claim", run: { id: "ignored", status: "cancelled" },
    }));
    const ack = await f.client.reportState(f.claim.run_id, { status: "completed", claim_generation: 7 });
    assert.equal(ack.applied, true, "a 200 is applied as far as the client's HTTP-level ACK goes");
    assert.deepEqual(f.atPost.map((p) => p.owned), [false], "closed by the POST itself, before the reply");
    assert.equal(f.atPost[0]!.closed.length, 1, "the generation was marked closed");
    assert.equal(f.client.codexAdmissionReporter(f.claim.run_id, 7), undefined);
    assert.deepEqual(f.closedMarks(), f.atPost[0]!.closed, "the reply leaves the closed marks exactly as the POST left them");
  });

  it("control: a non-terminal /state POST leaves the generation open", async () => {
    const f = await admissionFixture(() => Response.json({ run: { id: "ignored", status: "running" } }));
    await f.client.reportState(f.claim.run_id, { status: "running", claim_generation: 7 });
    assert.deepEqual(f.atPost.map((p) => p.owned), [true]);
    assert.ok(f.client.codexAdmissionReporter(f.claim.run_id, 7), "still owned after the reply");
    assert.deepEqual(f.closedMarks(), []);
  });
});
