import { afterEach, beforeEach, describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import { StubExecutor, type Executor } from "../src/executor.js";
import { Outbox, type RawWriteSeam } from "../src/outbox.js";
import { RecoveryCoordinator } from "../src/recovery.js";
import type { RunRunner, RunnerOptions } from "../src/runner.js";
import type { ClaimResponse, StateRequest } from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { DataVolumeGuard } from "../src/disk-full.js";
import type { DiskGovernor } from "../src/cache-cap.js";
import { FakeRecoveryClient, FakeRecoveryGit, makeRecoveryCoordinator } from "./codex-reap-fixture.js";
import { RequestError } from "../src/client.js";
import { quiesceRunAttempt, type QuiesceRunOutcome, type QuiesceRunRequest } from "../src/run-quiescence.js";
import { SettlementJournal, type RecoverySettleClient, type SettlementRecord } from "../src/recovery-settlement.js";
import { resolvePendingTerminal } from "../src/terminal-resolve.js";
import { codexRig, commitInTree, FakeCodexExecutor, installRecoveryRootCleanup } from "./runner-codex-sinks-fixture.js";
import { FULL, QUIESCENT, ROOMY, parks } from "./runner-terminal-disk-deferral-fixture.js";
import { randomUUID } from "node:crypto";
import { api, client, fakeGitlab, fx, git, homeDir, gitlabClaim, installHarness, runnerWith, simulateCommittedWork, worktreeDirFor } from "./runner-harness.js";

// Issue #5162: a refused unjournaled (reserve-exhausted) terminal report is never treated as delivered. Every case here
// drives the real `execute(claim)` and the real `flight.reportState`, with the outbox's terminal writes failing ENOSPC
// so the terminal outcome takes the reserve-exhausted unjournaled send. Refusal cases are red on the base by assertion;
// controls (applied, stale claim, stale source, a dropped connection) are green on both.

installHarness();
installRecoveryRootCleanup();

const GEN = 4;
const tmpRoots: string[] = [];

/** Every park or hold POST the client put on the wire, below every runner and client seam, in arrival order. */
const PARK_WIRE = /\/runs\/([^/]+)\/(wall-park|iteration-park|pause|completion\/hold|phase-switch-hold|base-attestation-hold|repo-agent-source-hold)$/;
let parkPosts: Array<{ runId: string; endpoint: string }> = [];
/** Armed by a case: the first /state POST of this body status reaches the fake api (which records it) and the client gets
 *  back its HTTP status with a body stream that errors on first read, a real body-read interruption after the headers. */
let interruptStateAnswer: { status: string; httpStatus: number } | undefined;
const STATE_WIRE = /\/runs\/[^/]+\/state$/;
beforeEach(() => {
  parkPosts = [];
  interruptStateAnswer = undefined;
  const real = globalThis.fetch;
  mock.method(globalThis, "fetch", async (input: Parameters<typeof fetch>[0], init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : (input as Request).url;
    const pathname = new URL(url).pathname;
    const isPost = (init?.method ?? "GET") === "POST";
    const match = isPost ? PARK_WIRE.exec(pathname) : null;
    if (match) parkPosts.push({ runId: decodeURIComponent(match[1]!), endpoint: match[2]! });
    const res = await real(input, init);
    if (isPost && interruptStateAnswer !== undefined && STATE_WIRE.test(pathname) && typeof init?.body === "string" &&
        (JSON.parse(init.body) as StateRequest).status === interruptStateAnswer.status) {
      const { httpStatus } = interruptStateAnswer;
      interruptStateAnswer = undefined;
      await res.arrayBuffer();
      return new Response(new ReadableStream({ pull(c) { c.error(new Error("socket reset")); } }, { highWaterMark: 0 }), { status: httpStatus });
    }
    return res;
  });
});
afterEach(async () => {
  mock.restoreAll();
  for (const r of tmpRoots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

/** Fails every terminal write with ENOSPC (the store stays enabled), so the journal reports reserve_exhausted. */
const enospcTerminalWrite: RawWriteSeam = async (write, ctx) => {
  if (ctx.kind === "terminal") throw Object.assign(new Error("no space left on device"), { code: "ENOSPC" });
  await write();
};

type OutboxOptions = ConstructorParameters<typeof Outbox>[0];

async function mkOutbox(rawWrite: RawWriteSeam | null): Promise<{ outbox: Outbox; root: string; options: OutboxOptions }> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-unjournaled-refusal-"));
  tmpRoots.push(dir);
  const root = path.join(dir, "outbox");
  const options: OutboxOptions = { root, log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000, ...(rawWrite ? { rawWrite } : {}) };
  const outbox = new Outbox(options);
  await outbox.init();
  return { outbox, root, options };
}

/** The flight fields these cases read, through private access. */
interface FlightView {
  runId: string;
  claimGeneration: number;
  terminalResolved: boolean;
  completionSendAttempted: boolean;
  preserveRecoveryClone?: boolean;
  keepGuardedInventoryOpen?: boolean;
  heldTerminal?: unknown;
  terminalUnresolved?: { refusal: string; retainedAt?: string };
  unjournaledCustodyIneligible?: boolean;
  batcher: { trip(reason: string, lastSeq: number): void; awaitPermanentFailureSettled(): Promise<void> };
  prepareTerminalInventory: (...args: unknown[]) => Promise<void>;
  steering: { isCancelled(): boolean };
  cancel: AbortController;
  reportState(body: StateRequest, signal?: AbortSignal): Promise<unknown>;
}

interface Rig {
  run: RunRunner;
  outbox: Outbox;
  outboxRoot: string;
  outboxOptions: OutboxOptions;
  claim: ClaimResponse;
  coord: RecoveryCoordinator;
  lines: Array<Record<string, unknown>>;
  /** The flight the run created (captured at its first registration). */
  flight: () => FlightView;
  calls: { settleAfterCompletion: number; settleRun: number; settleRecoveryGeneration: number; settleUnadoptedGuardedClaim: number;
    release: number; prepare: number; prepareWhileLatched: number; tripCredentialSwitch: number };
  /** The `completed` / `failed` reports as they hit the wire (applied or refused). */
  wires: (status: string) => StateRequest[];
  /** The status of every /state wire of the run in arrival order, refused ones included. */
  stateSequence: () => Array<string | undefined>;
  /** The endpoint of every park or hold wire of the run in arrival order. */
  parkWires: () => string[];
  warnings: () => Array<Record<string, unknown>>;
  /** Every retention exit that was entered, in order (the flight records only the first in `retainedAt`). */
  sites: string[];
}

const WARNING = "outbox: unjournaled terminal report unresolved; holding the outcome and sending no competing one";

interface RigOptions {
  iid?: number;
  generation?: number;
  executor?: Executor;
  rawWrite?: RawWriteSeam | undefined;
  claim?: Partial<ClaimResponse>;
  /** "fake" (default) injects a coordinator over fakes; "own" lets the runner build its own, which carries the runner's
   *  `pendingGenerationReport` predicate. */
  recovery?: "fake" | "own";
  runner?: Partial<RunnerOptions>;
  /** The worker join token: with `recovery: "own"` it keys the runner's coordinator, which is then enabled. */
  joinToken?: string;
  /** The per-run HOME the executor factory reports (the terminal-disk deferral needs one). */
  home?: string;
  log?: ReturnType<typeof recordingLogger>;
}

async function buildRig(opts: RigOptions = {}): Promise<Rig> {
  const { gitlab } = fakeGitlab();
  const { outbox, root, options: outboxOptions } = await mkOutbox("rawWrite" in opts ? (opts.rawWrite ?? null) : enospcTerminalWrite);
  const injected = opts.recovery === "own" ? undefined : makeRecoveryCoordinator(new FakeRecoveryClient(), new FakeRecoveryGit());
  if (injected) tmpRoots.push(injected.root);
  const { logger, lines: recorded } = opts.log ?? recordingLogger();
  const lines = recorded as Array<Record<string, unknown>>;
  const claim = gitlabClaim(opts.iid ?? 7, { claim_generation: opts.generation ?? GEN, ...opts.claim });
  simulateCommittedWork();
  // The api's ownership read answers as it would once the report applied (an unguarded completed claim), so a retirement
  // the guards must refuse is observable: an applied report retires the finalize record, a refused one must not.
  api.setOwnershipStatus(claim.run_id, "completed", opts.generation ?? GEN, false);
  const executor = opts.executor ?? new StubExecutor(nullLogger());
  const run = runnerWith(() => ({ executor, ...(opts.home ? { homeDir: opts.home } : {}) }), gitlab, opts.joinToken, logger, {
    outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100, ...(injected ? { recovery: injected.coord } : {}), ...opts.runner,
  });
  const calls = { settleAfterCompletion: 0, settleRun: 0, settleRecoveryGeneration: 0, settleUnadoptedGuardedClaim: 0,
    release: 0, prepare: 0, prepareWhileLatched: 0, tripCredentialSwitch: 0 };
  const priv = run as unknown as Record<string, (...a: unknown[]) => unknown> & { settler: Record<string, (...a: unknown[]) => unknown> };
  let captured: FlightView | undefined;
  const register = priv["registerEvidenceExecutor"]!.bind(run);
  mock.method(priv, "registerEvidenceExecutor", (f: FlightView) => {
    if (captured === undefined) {
      captured = f;
      const prepare = f.prepareTerminalInventory.bind(f);
      f.prepareTerminalInventory = async (...a: unknown[]) => {
        calls.prepare++;
        if (f.terminalUnresolved !== undefined) calls.prepareWhileLatched++;
        return prepare(...a);
      };
      const steering = f.steering as unknown as Record<string, (...a: unknown[]) => unknown>;
      const trip = steering["tripCredentialSwitch"]!.bind(steering);
      steering["tripCredentialSwitch"] = (...a: unknown[]) => { calls.tripCredentialSwitch++; return trip(...a); };
    }
    return register(f);
  });
  for (const name of ["settleAfterCompletion", "settleRecoveryGeneration", "settleUnadoptedGuardedClaim"] as const) {
    const real = priv[name]!.bind(run);
    mock.method(priv, name, (...a: unknown[]) => { calls[name]++; return real(...a); });
  }
  const sites: string[] = [];
  // The retention seam exists only where the latch does: on a tree without it the file still loads, so every refusal case
  // fails by assertion there rather than at setup, and `sites` simply stays empty.
  const retain = priv["retainUnresolvedTerminal"]?.bind(run);
  if (retain !== undefined) {
    mock.method(priv, "retainUnresolvedTerminal", (f: FlightView, site: string) => {
      if (f.terminalUnresolved !== undefined) sites.push(site);
      return retain(f, site);
    });
  }
  const settleRun = priv.settler["settleRun"]!.bind(priv.settler);
  mock.method(priv.settler, "settleRun", (...a: unknown[]) => { calls.settleRun++; return settleRun(...a); });
  const coord = (injected?.coord ?? (priv as unknown as { recovery: RecoveryCoordinator }).recovery);
  const release = coord.release.bind(coord);
  mock.method(coord, "release", (...a: Parameters<typeof coord.release>) => { calls.release++; return release(...a); });
  return {
    run, outbox, outboxRoot: root, outboxOptions, claim, coord, lines, calls, sites,
    flight: () => { assert.ok(captured, "the run created a flight"); return captured; },
    wires: (status) => api.stateWire.filter(s => s.runId === claim.run_id && s.body.status === status).map(s => s.body),
    stateSequence: () => api.stateWire.filter(s => s.runId === claim.run_id).map(s => s.body.status),
    parkWires: () => parkPosts.filter(p => p.runId === claim.run_id).map(p => p.endpoint),
    warnings: () => lines.filter(l => l["msg"] === WARNING),
  };
}

/** Every file under the outbox root, concatenated: the durable records a refusal could leak into. */
function outboxText(root: string): string {
  const out: string[] = [];
  const walk = (dir: string): void => {
    if (!fs.existsSync(dir)) return;
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      const p = path.join(dir, e.name);
      if (e.isDirectory()) walk(p); else out.push(fs.readFileSync(p, "utf8"));
    }
  };
  walk(root);
  return out.join("\n");
}

/** A sentinel carried by every free-text field of a refusal; it must appear in no record the worker keeps. */
const SENTINEL = "SENTINEL-" + "refusal-text-do-not-record";

function assertNoSentinel(r: Rig, sentinel = SENTINEL): void {
  assert.equal(JSON.stringify(r.lines).includes(sentinel), false, "no log record carries the api's text");
  assert.equal(outboxText(r.outboxRoot).includes(sentinel), false, "no outbox record carries the api's text");
  assert.equal(JSON.stringify(api.messages(r.claim.run_id)).includes(sentinel), false, "no emitted message carries the api's text");
}

/**
 * The shared refusal expectations of a `completed` the api received and left unresolved. `completedWires` is the exact
 * number of `completed` reports that reached the wire (the client's strip-and-retry of a strict-decode 400 sends two).
 * The wire sequence is pinned: no /state wire of any status and no park or hold wire follows the last refused
 * `completed`, so a re-sent `completed`, a `failed`, a `running` or a park after the refusal is red.
 */
async function assertRetainedRefusal(r: Rig, refusal: string, completedWires = 1): Promise<void> {
  const flight = r.flight();
  assert.equal(r.wires("failed").length, 0, "no competing failed");
  const sequence = r.stateSequence();
  assert.equal(sequence.filter(status => status === "completed").length, completedWires,
    `exactly ${completedWires} completed report(s) reached the wire`);
  assert.deepEqual(sequence.slice(sequence.lastIndexOf("completed") + 1), [],
    "no /state wire of any status follows the last refused completed");
  assert.deepEqual(r.parkWires(), [], "no park or hold wire");
  assert.equal(flight.terminalResolved, false, "an unresolved refusal never latches the flight resolved");
  assert.equal(flight.terminalUnresolved?.refusal, refusal);
  assert.ok(flight.terminalUnresolved?.retainedAt !== undefined, "a retention exit recorded its site");
  assert.equal(flight.keepGuardedInventoryOpen, true, "the guarded inventory stays open");
  assert.equal(flight.preserveRecoveryClone, true, "the clone is preserved");
  assert.equal(r.outbox.listPendingFinalizes().some(p => p.run_id === r.claim.run_id && p.claim_generation === GEN), true,
    "the finalize record is kept");
  assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the worktree is present");
  assert.equal(r.calls.settleAfterCompletion, 0, "no post-completion settlement");
  assert.equal(r.calls.settleRun, 0, "no settleRun");
  assert.equal(r.calls.settleRecoveryGeneration, 0, "no generation settlement");
  assert.equal(r.calls.release, 0, "no recovery release");
  assert.equal(r.calls.prepareWhileLatched, 0, "no inventory preparation after the latch");
  const warnings = r.warnings();
  assert.equal(warnings.length, 1, "exactly one warning");
  assert.equal(warnings[0]!["refusal"], refusal);
  assert.equal(warnings[0]!["status"], "completed");
}

const completedAnswer = (b: StateRequest): boolean => b.status === "completed";

/**
 * A disk governor that numbers every status report the flight sends and records the ACK the flight hands back for it.
 * `flight.reportState` calls `statusRequested` before the send and `statusAcked` only after it has classified the
 * answer, so the ACK of a send that is in `acked` was accepted as an answer. A plain object rather than a `DiskGovernor`:
 * the real one numbers a send only for a registered run, so its numbers could not tell two sends apart here. It carries
 * the members the runner calls on an enabled governor.
 */
function spyDiskGovernor(): {
  governor: DiskGovernor;
  requested: Array<{ status: string; seq: number }>;
  acked: Array<{ seq: number; status: string | undefined }>;
} {
  const requested: Array<{ status: string; seq: number }> = [];
  const acked: Array<{ seq: number; status: string | undefined }> = [];
  let seq = 0;
  const governor = {
    enabled: true,
    statusRequested: (_runId: string, status: string): number => { requested.push({ status, seq: ++seq }); return seq; },
    statusAcked: (_runId: string, sent: number, status: string | undefined): void => { acked.push({ seq: sent, status }); },
    register: () => undefined, unregister: () => undefined, enterRun: () => undefined, leftLoop: () => undefined,
    boundary: async () => undefined, effectiveHardThreshold: () => Number.NaN,
  } as unknown as DiskGovernor;
  return { governor, requested, acked };
}

/** One-shot raw answers for the next matching /state reports, in order (the first request is answered with the first). */
function answerSequence(runId: string, matches: (b: StateRequest) => boolean, answers: Array<{ status: number; body: string }>): void {
  const arm = (i: number): void => {
    if (i >= answers.length) return;
    const held = api.holdStateAnswer(runId, matches);
    void held.entered.then(() => arm(i + 1));
    held.release(answers[i]!);
  };
  arm(0);
}

const raw = (status: number, body: unknown): { status: number; body: string } => ({ status, body: JSON.stringify(body) });

/** The shared expectations of a run whose completed report resolved: no latch, no warning, the settlement ran. */
function assertResolved(r: Rig): void {
  const flight = r.flight();
  assert.equal(flight.terminalUnresolved, undefined, "no latch");
  assert.equal(r.warnings().length, 0, "no warning");
  assert.equal(r.wires("failed").length, 0, "no failed report");
}

describe("a refused unjournaled completed report is never delivered (issue #5162)", () => {
  it("1: a 409 messages_pending is retained: no failed, no settlement, finalize and worktree kept", async () => {
    const r = await buildRig();
    api.answerStateOnce(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "messages_pending" });
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "messages_pending");
    assert.equal(r.flight().terminalUnresolved?.retainedAt, "dispatch_entry", "the dispatch entry guard is the first retention exit");
  });

  it("1 (applied control): the same run resolves, settles and retires its finalize record", async () => {
    const r = await buildRig();
    await r.run.execute(r.claim);
    assertResolved(r);
    assert.equal(r.flight().terminalResolved, true);
    assert.equal(r.calls.settleAfterCompletion, 1, "the post-completion settlement ran");
    assert.equal(r.outbox.listPendingFinalizes().some(p => p.run_id === r.claim.run_id), false, "the finalize record is retired");
  });

  for (const refused of [true, false]) {
    // The deferred (publication) completion: a guarded claim, the completed-publication feature and a final head make the
    // send eligible, so the reserve branch's `finally` would prepare the completion fallback unless the latch forbids it.
    it(`1 (deferred${refused ? "" : ", applied control"}): a guarded publication completed ${refused ? "that is refused prepares no completion fallback" : "that is applied prepares the completion fallback once"}`, async () => {
      const r = await buildRig({ claim: { inventory_guarded: true } });
      client.protocolFeatures = ["claim_generation_fence", "recovery_completed_publication_v1"];
      const fallbacks = mock.method(methods(r.run), "prepareCompletionFallback");
      if (refused) api.answerStateOnce(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "messages_pending" });
      await r.run.execute(r.claim);
      const sent = r.wires("completed");
      assert.ok(sent.length >= 1, "the completed report reached the wire");
      assert.match(String((sent[0] as { completion_final_head?: unknown }).completion_final_head), /^[0-9a-f]{40}$/,
        "the send carried a final head, so it was the publication completion");
      if (refused) {
        await assertRetainedRefusal(r, "messages_pending");
        assert.equal(fallbacks.mock.callCount(), 0, "no completion fallback behind the latch");
      } else {
        assertResolved(r);
        assert.equal(fallbacks.mock.callCount(), 1, "the unlatched deferred send prepares the completion fallback");
      }
    });
  }

  it("1b: a thrown 422 whose text carries a sentinel is retained and the sentinel appears in no record", async () => {
    const r = await buildRig();
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 422, error: SENTINEL });
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied");
    assertNoSentinel(r);
  });

  it("1c: a 409 gap_unrecoverable is retained with its own code", async () => {
    const r = await buildRig();
    api.answerStateOnce(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "gap_unrecoverable" });
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "gap_unrecoverable");
  });

  it("1d: a 200 with applied:false and completed is not a delivery", async () => {
    const r = await buildRig();
    answerSequence(r.claim.run_id, completedAnswer, [raw(200, { applied: false, run: { id: r.claim.run_id, status: "completed" } })]);
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied");
  });

  it("1e: two decode refusals (the Unit 2 shape) send two completed wires, no failed, and one not_applied warning", async () => {
    const r = await buildRig();
    client.protocolFeatures = ["claim_generation_fence"];
    const decode = raw(400, { error: "invalid request body" });
    answerSequence(r.claim.run_id, completedAnswer, [decode, decode]);
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied", 2);
  });

  it("1f: sentinels in reason, error, disposition and run.status appear in no record", async () => {
    const r = await buildRig();
    api.holdStateAnswer(r.claim.run_id, completedAnswer).release(raw(409, {
      error: SENTINEL, reason: SENTINEL, disposition: SENTINEL, run: { id: r.claim.run_id, status: SENTINEL },
    }));
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied");
    assertNoSentinel(r);
  });

  it("1g: a 200 applied:false carrying stale_claim, cancelled and a credential switch drives no stale teardown, switch, cancellation or disk status ACK", async () => {
    const disk = spyDiskGovernor();
    const r = await buildRig({ runner: { diskGovernor: disk.governor } });
    answerSequence(r.claim.run_id, completedAnswer, [raw(200, {
      applied: false, disposition: "stale_claim", run: { id: r.claim.run_id, status: "cancelled" },
      credential_switch: { generation: GEN + 1, op_id: "op-5162" },
    })]);
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied");
    assert.equal(r.calls.tripCredentialSwitch, 0, "the unconfirmed credential switch signal is not acted on");
    assert.equal(r.flight().steering.isCancelled(), false, "the unconfirmed cancelled status is not observed as a cancellation");
    assert.equal(r.lines.some(l => String(l["msg"]).includes("(stale_claim); stopping this flight")), false, "no stale-claim teardown");
    // The unapplied answer is classified before any consumer: the disk governor's statusAcked, which runs after the
    // classification, never sees the completed send. The earlier reports' ACKs prove the spy is live in this run.
    const completed = disk.requested.filter(q => q.status === "completed").map(q => q.seq);
    assert.equal(completed.length, 1, "the completed send passed the governor's request side");
    assert.deepEqual(disk.acked.filter(a => completed.includes(a.seq)), [], "the unapplied answer never reached statusAcked");
    assert.ok(disk.acked.some(a => a.status === "running"), "the running reports' ACKs reached statusAcked");
  });

  it("1g (control): an applied completed reaches the disk governor's statusAcked with its own send number", async () => {
    const disk = spyDiskGovernor();
    const r = await buildRig({ runner: { diskGovernor: disk.governor } });
    await r.run.execute(r.claim);
    assertResolved(r);
    const completed = disk.requested.filter(q => q.status === "completed").map(q => q.seq);
    assert.equal(completed.length, 1, "the completed send passed the governor's request side");
    const acks = disk.acked.filter(a => completed.includes(a.seq));
    assert.equal(acks.length, 1, "the applied answer reached statusAcked once");
    assert.equal(acks[0]!.status, "completed");
  });

  for (const [name, answer] of [
    ["an empty run object", (): unknown => ({ run: {} })],
    ["a foreign run id", (): unknown => ({ run: { id: "00000000-0000-4000-8000-000000000bad", status: "completed" } })],
  ] as const) {
    it(`1h: a raw 200 with ${name} is an unresolved malformed_ack`, async () => {
      const r = await buildRig();
      answerSequence(r.claim.run_id, completedAnswer, [raw(200, answer())]);
      await r.run.execute(r.claim);
      await assertRetainedRefusal(r, "malformed_ack");
    });
  }

  it("1h (control): a raw 200 naming this run and a known status resolves", async () => {
    const r = await buildRig();
    answerSequence(r.claim.run_id, completedAnswer, [raw(200, { run: { id: r.claim.run_id, status: "completed" } })]);
    await r.run.execute(r.claim);
    assertResolved(r);
    assert.equal(r.flight().terminalResolved, true);
  });

  it("2: a refused generic failed is retained at generic_failure_send with no second failed and no unreported-failure record", async () => {
    const r = await buildRig({ executor: { run: async () => { throw new Error("agent boom"); } } });
    api.failStateWhen(r.claim.run_id, b => b.status === "failed", { httpStatus: 422, error: SENTINEL });
    await r.run.execute(r.claim);
    const flight = r.flight();
    assert.equal(r.wires("failed").length, 1, "exactly one failed wire");
    assert.equal(flight.terminalUnresolved?.refusal, "not_applied");
    assert.equal(flight.terminalUnresolved?.retainedAt, "generic_failure_send");
    assert.equal(r.lines.some(l => String(l["msg"]).includes("could not report failed state")), false);
    assert.equal(r.warnings().length, 1);
    assert.equal(r.warnings()[0]!["status"], "failed");
    assert.equal(r.calls.settleRecoveryGeneration, 0, "no generation settlement behind the refused failed");
    assertNoSentinel(r);
  });

  it("5: a completed answered by a 409 cancelled settles nothing and records no held terminal", async () => {
    const r = await buildRig();
    mock.method(client, "hasHeldPublicationV2", () => true);
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "cancelled" });
    await r.run.execute(r.claim);
    const flight = r.flight();
    assert.equal(flight.terminalUnresolved, undefined, "an answer naming this run's terminal status is resolved, not unresolved");
    // A custody-ineligible answer is no held terminal: the held-publication selection never reads it as delivered.
    assert.equal(flight.heldTerminal, undefined, "a completed answered by cancelled records no held terminal");
    assert.equal(r.calls.settleAfterCompletion, 0, "a completed answered by cancelled grants no completion custody");
    assert.equal(r.calls.settleRun, 0);
    assert.equal(r.wires("failed").length, 0);
  });

  it("5 (applied control): the same completed applied settles", async () => {
    const r = await buildRig();
    await r.run.execute(r.claim);
    assert.equal(r.calls.settleAfterCompletion, 1);
    assert.equal(r.flight().heldTerminal, undefined);
  });

  for (const answered of ["cancelled", "applied"] as const) {
    // The deferred publish closure of a Codex run settles through its own gate, apart from the inline one above.
    it(`5 (deferred${answered === "applied" ? ", applied control" : ""}): a Codex completed ${answered === "cancelled" ? "answered by a 409 cancelled settles nothing" : "applied settles"}`, async () => {
      const rig = codexRig();
      const exec = new FakeCodexExecutor(rig.safety, async (ctx) => {
        commitInTree(ctx.worktreePath, "DEFERRED.txt", "work for the deferred publish\n");
        return { branch: ctx.branch };
      }, undefined, rig.capture);
      const r = await buildRig({ recovery: "own", iid: 1221, executor: exec });
      if (answered === "cancelled") {
        mock.method(client, "hasHeldPublicationV2", () => true);
        api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "cancelled" });
      }
      await r.run.execute(r.claim);
      assert.ok(r.wires("completed").length >= 1, "the deferred completed reached the wire");
      assert.equal(r.flight().terminalUnresolved, undefined, "an answer naming this run's terminal status is resolved, not unresolved");
      if (answered === "cancelled") {
        assert.equal(r.calls.settleAfterCompletion, 0, "a completed answered by cancelled grants no completion custody");
        assert.equal(r.calls.settleRun, 0);
        assert.equal(r.flight().heldTerminal, undefined, "a custody-ineligible answer records no held terminal");
      } else {
        assert.equal(r.calls.settleAfterCompletion, 1, "an applied deferred completed settles");
      }
      assert.equal(r.wires("failed").length, 0);
    });
  }

  it("6: a stale claim ends without a latch, a warning or a failed report", async () => {
    const r = await buildRig();
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", disposition: "stale_claim" });
    await r.run.execute(r.claim);
    assertResolved(r);
  });

  it("6: a stale revision source ends without a latch, a warning or a failed report", async () => {
    const r = await buildRig();
    api.answerStateOnce(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "stale_revision_source" });
    await r.run.execute(r.claim);
    assertResolved(r);
  });

  it("6: a connection dropped on every retry is not a refusal: the fallback failed is sent once as at base", async () => {
    const r = await buildRig();
    api.dropStatesWhen(r.claim.run_id, completedAnswer);
    await r.run.execute(r.claim);
    const flight = r.flight();
    assert.equal(flight.terminalUnresolved, undefined, "a transport loss is not a received refusal");
    assert.equal(r.warnings().length, 0);
    assert.equal(r.wires("failed").length, 1, "the fallback failed reaches the wire once");
  });

  it("6b: a thrown 409 stale-claim RequestError ends exactly like the returned stale claim", async () => {
    const r = await buildRig();
    const real = client.reportState.bind(client);
    mock.method(client, "reportState", (async (id: string, body: StateRequest, ...rest: unknown[]) => {
      if (body.status === "completed")
        throw new RequestError("POST", `/api/worker/v1/runs/${id}/state`, 409, JSON.stringify({ disposition: "stale_claim" }));
      return (real as (...a: unknown[]) => unknown)(id, body, ...rest);
    }) as typeof client.reportState);
    await r.run.execute(r.claim);
    assertResolved(r);
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// Selection authority (I4): a held unjournaled selection is an unresolved terminal outcome no journal records.
// ---------------------------------------------------------------------------------------------------------------------

type AnyFn = (...a: unknown[]) => unknown;
interface Priv {
  handlePermanentFailure(claim: ClaimResponse, flight: FlightView, reason: string): Promise<void>;
  reportGenericFailure(claim: ClaimResponse, flight: FlightView, err: unknown, opts: { keepCustody: boolean }): Promise<void>;
  gateQueuedDuplicate(claim: ClaimResponse): Promise<boolean>;
  recovery: {
    pendingGenerationReport?: (runId: string, generation: number) => boolean;
    unjournaledSelectionHeld?: (runId: string, generation: number) => boolean;
  };
}
const privOf = (run: RunRunner): Priv => run as unknown as Priv;
const methods = (run: RunRunner): Record<string, AnyFn> => run as unknown as Record<string, AnyFn>;

async function until(cond: () => boolean, what: string, ms = 8000): Promise<void> {
  const end = Date.now() + ms;
  while (!cond() && Date.now() < end) await new Promise(resolve => setTimeout(resolve, 5));
  assert.equal(cond(), true, `timed out waiting for ${what}`);
}

const failedAnswer = (b: StateRequest): boolean => b.status === "failed";
const messagesPending = (runId: string): { status: number; body: string } => raw(409, { run: { id: runId, status: "running" }, reason: "messages_pending" });
const failedBody: Record<string, unknown> = { status: "failed", failure_reason: "competing failure" };

describe("the unjournaled selection is the single authority for the generation's terminal outcome (issue #5162, I4)", () => {
  it("17a: a competing failed meets outstanding while the completed is held; a refusal latches and the selection survives a fresh outbox", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const held = api.holdStateAnswer(runId, completedAnswer);
    const done = r.run.execute(r.claim);
    try {
      await held.entered;
      const flight = r.flight();
      const reaps: unknown[][] = [];
      const realReap = methods(r.run)["reapRecoveryProviderForSettle"]!.bind(r.run);
      mock.method(methods(r.run), "reapRecoveryProviderForSettle", (...a: unknown[]) => { reaps.push(a); return realReap(...a); });
      await privOf(r.run).handlePermanentFailure(r.claim, flight, "competing permanent failure");
      await privOf(r.run).reportGenericFailure(r.claim, flight, new Error("competing failure"), { keepCustody: true });
      assert.equal(r.wires("failed").length, 0, "the competing outcomes sent nothing");
      assert.equal(fs.existsSync(path.join(r.outboxRoot, runId, `terminal-${GEN}.json`)), false, "no terminal file was written");
      assert.equal(r.outbox.hasPendingTerminal(runId, GEN), false);
      assert.equal(flight.terminalResolved, false, "only the holder resolves the flight");
      assert.equal(flight.cancel.signal.aborted, false, "the held send was not aborted by the competing hook");
      assert.equal(reaps.length, 0, "the competing hook reaped nothing");
      assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true);
      assert.equal(privOf(r.run).recovery.unjournaledSelectionHeld?.(runId, GEN), true, "the coordinator reads the held selection");
      assert.equal(privOf(r.run).recovery.pendingGenerationReport?.(runId, GEN), true, "the generation reads as pending while its finalize record is kept");
    } finally { held.release(messagesPending(runId)); }
    await done;
    const flight = r.flight();
    assert.equal(flight.terminalUnresolved?.refusal, "messages_pending");
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(await r.outbox.journalTerminal(runId, GEN, "running", 0, failedBody), { journaled: false, reason: "unjournaled_selection" },
      "a later install of the generation is refused while the selection is kept");
    const fresh = new Outbox(r.outboxOptions);
    await fresh.init();
    assert.deepEqual(fresh.listPendingTerminals(), [], "nothing durable lists the refused outcome after a restart");
    let sends = 0;
    await resolvePendingTerminal({ outbox: r.outbox, client, gapFillMax: 100, terminalMaxBytes: 1 << 20, log: nullLogger() }, {
      runId, claimGeneration: GEN, send: async () => { sends++; return { applied: true }; },
    });
    assert.equal(sends, 0, "no resolver sends the refused outcome");
  });

  it("17a (selection alone): with the finalize record retired only by a settled observation, the held selection alone is the separate unjournaledSelectionHeld read", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const held = api.holdStateAnswer(runId, completedAnswer);
    const done = r.run.execute(r.claim);
    try {
      await held.entered;
      assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true, "the selection is held while the answer is outstanding");
      assert.equal(await r.outbox.retireFinalize(runId, GEN), false, "a held selection retains the finalize record on a plain retirement");
      assert.equal(await r.outbox.retireFinalize(runId, GEN, undefined, { selectionSettled: () => true }), true, "a settled observation retires it for the case");
      assert.equal(r.outbox.listPendingFinalizes().some(p => p.run_id === runId && p.claim_generation === GEN), false);
      assert.equal(r.outbox.hasPendingTerminal(runId, GEN), false, "no journal records the held outcome");
      assert.equal(privOf(r.run).recovery.pendingGenerationReport?.(runId, GEN), false, "the selection is no longer folded into pendingGenerationReport");
      assert.equal(privOf(r.run).recovery.unjournaledSelectionHeld?.(runId, GEN), true, "the held selection alone reads through unjournaledSelectionHeld");
    } finally { held.release("continue"); }
    await done;
    assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false, "the applied answer released the selection");
    assert.equal(privOf(r.run).recovery.unjournaledSelectionHeld?.(runId, GEN), false, "control: with the selection released it reads as settled");
    assert.equal(privOf(r.run).recovery.pendingGenerationReport?.(runId, GEN), false);
  });

  it("17b (held): the unjournaled completed holds the selection while its answer is outstanding", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const held = api.holdStateAnswer(runId, completedAnswer);
    const done = r.run.execute(r.claim);
    try {
      await held.entered;
      assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true, "held while the answer is outstanding");
    } finally { held.release("continue"); }
    await done;
  });

  it("17b (control): an applied answer releases the selection and resolves the flight", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const held = api.holdStateAnswer(runId, completedAnswer);
    const done = r.run.execute(r.claim);
    await held.entered;
    held.release("continue");
    await done;
    assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false);
    assert.equal(r.flight().terminalResolved, true);
    assertResolved(r);
  });

  it("17c (control): a connection dropped on every retry releases the selection; the fallback failed installs and sends once", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    api.dropStatesWhen(runId, completedAnswer);
    await r.run.execute(r.claim);
    assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false);
    assert.equal(r.flight().terminalUnresolved, undefined);
    assert.equal(r.wires("failed").length, 1, "one fallback failed, as at base");
  });

  it("17d: after the latch a same-generation queued duplicate ends in the gate with no probe, execution or wire", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    api.answerStateOnce(runId, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "messages_pending" });
    await r.run.execute(r.claim);
    assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true);
    const probes = mock.method(client, "getRunOwnership");
    const executed = mock.method(methods(r.run), "executeClaim");
    const wires = api.stateWire.length;
    assert.equal(await privOf(r.run).gateQueuedDuplicate(r.claim), false);
    assert.equal(probes.mock.callCount(), 0, "no ownership probe");
    assert.equal(executed.mock.callCount(), 0, "no execution");
    assert.equal(api.stateWire.length, wires, "no wire");
    const ended = r.lines.filter(l => l["msg"] === "queued duplicate claim ended without executing (ownership probe)");
    assert.equal(ended.length, 1);
    assert.equal(ended[0]!["reason"], "an unresolved unjournaled terminal outcome is held");
    // Control: with no selection the same gate probes the api and lets a claimed or running row proceed.
    const control = await buildRig({ recovery: "own", iid: 8 });
    api.setOwnershipStatus(control.claim.run_id, "running", GEN);
    assert.equal(await privOf(control.run).gateQueuedDuplicate(control.claim), true);
    assert.equal(probes.mock.callCount(), 1, "the probe ran for the run holding no selection");
  });

  it("20: a latched flight that is shutting down still publishes its shutdown checkpoint and sends no state or park report", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const checkpoints = mock.method(methods(r.run), "publishCheckpointOutcome");
    const held = api.holdStateAnswer(runId, completedAnswer);
    const done = r.run.execute(r.claim);
    await held.entered;
    const wiresBefore = api.stateWire.filter(s => s.runId === runId).length;
    r.run.shutdown();
    held.release(messagesPending(runId));
    await done;
    const flight = r.flight();
    assert.equal(flight.terminalUnresolved?.retainedAt, "dispatch_entry");
    assert.ok(checkpoints.mock.callCount() >= 1, "the shutdown checkpoint publication was attempted");
    const after = api.stateWire.filter(s => s.runId === runId).slice(wiresBefore).map(s => s.body.status);
    assert.deepEqual(after, [], "no state or park report followed the refusal");
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// Non-delivery (H2-1): a completion that neither installed nor sent logs no success and settles nothing.
// ---------------------------------------------------------------------------------------------------------------------

const MESSAGE_TRANSPORT_FAILURE = "could not journal/report the message-transport failure";

interface CompletionObserver {
  results: Array<{ status: unknown; result: unknown }>;
  retireSites: string[];
  completionResult(): unknown;
}

/** Records every journalAndSendTerminal result and finalize retirement site, and runs `atGate` once, at the persistence
 *  gate of the first `completed` report (after admission, before the completion installs). */
function observeCompletion(r: Rig, atGate: (flight: FlightView) => Promise<void>): CompletionObserver {
  const m = methods(r.run);
  const results: CompletionObserver["results"] = [];
  const retireSites: string[] = [];
  const journal = m["journalAndSendTerminal"]!.bind(r.run);
  mock.method(m, "journalAndSendTerminal", async (...a: unknown[]) => {
    const result = await journal(...a);
    results.push({ status: (a[2] as StateRequest).status, result });
    return result;
  });
  const retire = m["retireFinalizeRecord"]!.bind(r.run);
  mock.method(m, "retireFinalizeRecord", (...a: unknown[]) => { retireSites.push(String(a[1])); return retire(...a); });
  const persist = m["persistSettlementPushedHead"]!.bind(r.run);
  let gated = false;
  mock.method(m, "persistSettlementPushedHead", async (...a: unknown[]) => {
    if (!gated && (a[2] as StateRequest).status === "completed") {
      gated = true;
      await atGate(a[1] as FlightView);
    }
    return persist(...a);
  });
  return { results, retireSites, completionResult: () => results.find(x => x.status === "completed")?.result };
}

function assertNoCompletionEffects(r: Rig, obs: CompletionObserver): void {
  assert.equal(r.wires("completed").length, 0, "no completed wire");
  assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
  assert.equal(r.calls.settleAfterCompletion, 0, "no post-completion settlement");
  assert.equal(obs.retireSites.some(s => s === "unjournaled_terminal_sent" || s === "completion_ack_observed"), false,
    "no completion-path finalize retirement");
}

const POLICY_OUTCOME = {
  outcome_id: "22222222-2222-4222-8222-222222222222", source_generation: GEN, claim_generation: GEN,
  detail: "refused", cause: "refused", continuation_mode: "same_conversation", published: false,
  tag: "cyberPolicy", phase: "implementation", correlation_id: "pr-" + "b".repeat(32) + "-1", session_id: "original-session",
} as const;

describe("a completion that neither installed nor sent delivers nothing (issue #5162, H2-1)", () => {
  for (const variant of ["dropped", "applied"] as const) {
    it(`17f: the hook holds the selection with its failed answer held; the completion is outstanding (holder ${variant})`, async () => {
      const r = await buildRig({ recovery: "own" });
      const runId = r.claim.run_id;
      const failedHeld = api.holdStateAnswer(runId, failedAnswer);
      let hook: Promise<void> | undefined;
      const obs = observeCompletion(r, async (flight) => {
        hook = privOf(r.run).handlePermanentFailure(r.claim, flight, "message persistence failed permanently");
        await failedHeld.entered;
      });
      const done = r.run.execute(r.claim);
      try {
        await until(() => obs.completionResult() !== undefined, "the completion call to return");
        assert.equal(obs.completionResult(), "outstanding");
        assertNoCompletionEffects(r, obs);
        assert.notEqual(r.flight().completionSendAttempted, true, "no completion send was attempted");
        assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true, "the hook still holds the selection");
        assert.equal(r.wires("failed").length, 1, "exactly the hook's failed is on the wire");
      } finally {
        if (variant === "dropped") api.dropStatesWhen(runId, failedAnswer);
        failedHeld.release("continue");
      }
      await done;
      await hook;
      assert.equal(r.wires("completed").length, 0, "the completion is never sent afterwards");
      assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false, "the selection is released");
      assert.equal(r.flight().terminalUnresolved, undefined, "no latch");
      assert.equal(r.outbox.hasPendingTerminal(runId, GEN), false, "no terminal journal");
      if (variant === "dropped") {
        assert.equal(r.lines.some(l => l["msg"] === MESSAGE_TRANSPORT_FAILURE), true, "the hook's base transport-error record");
        assert.equal(r.outbox.listPendingFinalizes().some(p => p.run_id === runId && p.claim_generation === GEN), true,
          "recovery stays available through the finalize record");
      } else {
        assert.equal(r.flight().terminalResolved, true, "the holder resolved the flight");
        assert.equal(r.wires("failed").length, 1, "one failed, the hook's");
      }
    });
  }

  for (const variant of ["dropped", "applied"] as const) {
    it(`17g: the deferred publish closure of a Codex run delivers nothing while the hook holds the selection (holder ${variant})`, async () => {
      const rig = codexRig();
      const exec = new FakeCodexExecutor(rig.safety, async (ctx) => {
        commitInTree(ctx.worktreePath, "DEFERRED.txt", "work for the deferred publish\n");
        return { branch: ctx.branch };
      }, undefined, rig.capture);
      const r = await buildRig({ recovery: "own", iid: 1221, executor: exec });
      const runId = r.claim.run_id;
      const failedHeld = api.holdStateAnswer(runId, failedAnswer);
      // The hook is not awaited by the deferred closure, so the test owns its promise: the selection is released by
      // the hook's own tail, which may still be running when `execute` returns.
      let hook: Promise<void> | undefined;
      const obs = observeCompletion(r, async (flight) => {
        hook = privOf(r.run).handlePermanentFailure(r.claim, flight, "message persistence failed permanently");
        await failedHeld.entered;
      });
      const done = r.run.execute(r.claim);
      try {
        try {
          await until(() => obs.completionResult() !== undefined, "the deferred completion call to return");
          assert.equal(obs.completionResult(), "outstanding");
          assertNoCompletionEffects(r, obs);
        } finally {
          if (variant === "dropped") api.dropStatesWhen(runId, failedAnswer);
          failedHeld.release("continue");
        }
        await done;
        await hook;
        assert.equal(r.wires("completed").length, 0, "the completion is never sent afterwards");
        assert.equal(r.lines.some(l => l["msg"] === "run completed"), false);
        assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false, "the selection is released");
      } finally {
        // A failed assertion above must not strand the run or the hook past this test's teardown.
        failedHeld.release("continue");
        await Promise.allSettled([done, hook]);
      }
    });
  }

  it("17g (winner_unavailable): the deferred publish closure of a Codex run meeting a pending policy outcome logs no success and settles nothing", async () => {
    const rig = codexRig();
    const exec = new FakeCodexExecutor(rig.safety, async (ctx) => {
      commitInTree(ctx.worktreePath, "DEFERRED.txt", "work for the deferred publish\n");
      return { branch: ctx.branch };
    }, undefined, rig.capture);
    const r = await buildRig({ recovery: "own", iid: 1221, executor: exec });
    const runId = r.claim.run_id;
    const obs = observeCompletion(r, async () => { await r.outbox.journalPolicyHold(runId, { ...POLICY_OUTCOME }); });
    await r.run.execute(r.claim);
    assert.equal(obs.completionResult(), "winner_unavailable", "the deferred completion was deferred for the pending policy outcome");
    assertNoCompletionEffects(r, obs);
  });

  for (const variant of ["refused", "applied"] as const) {
    it(`17h: a generic failure that trips the hook meets outstanding and settles nothing while the hook's failed is held (${variant})`, async () => {
      const r = await buildRig({ recovery: "own" });
      const runId = r.claim.run_id;
      const m = methods(r.run);
      // The rig's runner-owned coordinator holds no recovery key, so the real reap answers false at its recovery-enabled
      // guard and neither the hook's nor the loser's `reaped` would be true. The scenario needs a confirmed reap (the
      // hook records it on the flight, and the loser reuses it or reaps itself), so the reap seam answers true.
      mock.method(m, "reapRecoveryProviderForSettle", async () => true);
      // A finalize-bound failure: the finalize record is journaled before phasePublish, which then throws.
      mock.method(m, "phasePublish", async () => { throw new Error("finalize boom"); });
      // One permanent 403 for the next message send, armed right after the diagnostic frame is queued: the generic
      // failure's own batcher close then trips the hook.
      const emit = m["emitWorkerDiagnostic"]!.bind(r.run);
      mock.method(m, "emitWorkerDiagnostic", (...a: unknown[]) => {
        const out = emit(...a);
        if (a[1] === "error") api.failMessagesNext(1, 403);
        return out;
      });
      let genericSettled = false;
      const generic = m["reportGenericFailure"]!.bind(r.run);
      mock.method(m, "reportGenericFailure", async (...a: unknown[]) => {
        try { return await generic(...a); } finally { genericSettled = true; }
      });
      const failedHeld = api.holdStateAnswer(runId, failedAnswer);
      let executed = false;
      const done = r.run.execute(r.claim).finally(() => { executed = true; });
      try {
        await failedHeld.entered;
        await until(() => genericSettled, "the generic failure to return");
        const flight = r.flight();
        assert.equal(r.wires("failed").length, 1, "exactly one failed wire, the hook's");
        assert.equal(r.calls.settleRecoveryGeneration, 0, "no generation settlement while held");
        assert.equal(r.calls.settleUnadoptedGuardedClaim, 0, "no unadopted-claim settlement while held");
        // Two preparations, one each: the hook's own, before its held send, and the loser's, which only a confirmed reap
        // reaches. A single one would be the hook's alone, so the loser's `reaped` would not be proved.
        assert.equal(r.calls.prepare, 2, "the loser reached its terminal inventory preparation after the hook's, so its reap confirmed");
        assert.equal(flight.preserveRecoveryClone, true);
        assert.equal(r.outbox.listPendingFinalizes().some(p => p.run_id === runId && p.claim_generation === GEN), true, "the finalize record is kept");
        assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), true);
        assert.equal(privOf(r.run).recovery.unjournaledSelectionHeld?.(runId, GEN), true);
        assert.equal(privOf(r.run).recovery.pendingGenerationReport?.(runId, GEN), true, "the kept finalize record reads as pending");
        assert.equal(executed, false, "execute is still joined on the hook");
      } finally {
        failedHeld.release(variant === "refused" ? messagesPending(runId) : "continue");
      }
      await done;
      assert.equal(r.wires("failed").length, 1, "still the hook's failed only");
      assert.equal(r.calls.settleRecoveryGeneration, 0, "settlement is left to the existing recovery path");
      assert.equal(r.calls.settleUnadoptedGuardedClaim, 0);
      assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the worktree is present");
      if (variant === "refused") {
        assert.equal(r.flight().terminalUnresolved?.refusal, "messages_pending");
        assert.equal(r.flight().terminalUnresolved?.retainedAt, "permanent_failure");
        assert.equal(r.lines.some(l => l["msg"] === MESSAGE_TRANSPORT_FAILURE), false, "no unreported-failure record");
      } else {
        assert.equal(r.outbox.hasUnjournaledSelection(runId, GEN), false, "the selection is released");
        assert.equal(r.flight().terminalResolved, true, "the holder resolved the flight");
        assert.equal(privOf(r.run).recovery.unjournaledSelectionHeld?.(runId, GEN), false);
        assert.equal(privOf(r.run).recovery.pendingGenerationReport?.(runId, GEN), false);
      }
    });
  }

  for (const timing of ["generic join", "occupancy read"] as const) {
    // An opaque executor rejection on a full data volume would park `recovery_wait` (the terminal-disk deferral). The hook's
    // failed, refused while that rejection is dispatched, latches the flight: neither the park nor the generic failure
    // may follow it, and the flight keeps its clone and custody.
    it(`${timing === "generic join" ? "3" : "4"}: a hook refusal during the ${timing} then a full-volume executor rejection parks nothing and settles nothing`, async () => {
      let full = false;
      let readHook: (() => Promise<void>) | undefined;
      let occupancyRead = false;
      let rejectHook: ((flight: FlightView) => Promise<void>) | undefined;
      let rig!: Rig;
      const guard = new DataVolumeGuard({
        dataDir: fx.dataDir,
        statfs: () => (full ? FULL : ROOMY),
        stat: async () => {
          const hook = full ? readHook : undefined;
          readHook = undefined;
          await hook?.();
          return { dev: 7 };
        },
        reclaim: async () => {},
      });
      client.protocolFeatures = ["recovery_cause_data_volume_full", "claim_generation_fence"];
      const runId = randomUUID();
      const home = path.join(homeDir, runId);
      const executor: Executor = {
        run: async () => {
          fs.mkdirSync(home, { recursive: true });
          full = true;
          api.setOwnershipStatus(rig.claim.run_id, "running", GEN);
          await rejectHook?.(rig.flight());
          throw new Error("opaque executor failure");
        },
      };
      const r = await buildRig({ recovery: "own", executor, home, claim: { run_id: runId },
        runner: { dataVolume: guard, recoveryRetryMs: 1, quiesceRun: async () => QUIESCENT } });
      rig = r;
      const failedHeld = api.holdStateAnswer(runId, failedAnswer);
      const trip = (flight: FlightView): void => flight.batcher.trip("message persistence failed permanently", 1);
      if (timing === "generic join") {
        // The hook is tripped before the rejection and answers only once the dispatch joins it.
        rejectHook = async (flight) => {
          trip(flight);
          await failedHeld.entered;
          const real = flight.batcher.awaitPermanentFailureSettled.bind(flight.batcher);
          flight.batcher.awaitPermanentFailureSettled = async () => { failedHeld.release(messagesPending(runId)); return real(); };
        };
      } else {
        // The hook is tripped and refused while the occupancy read of the full volume is in progress.
        readHook = async () => {
          occupancyRead = true;
          const flight = r.flight();
          trip(flight);
          await failedHeld.entered;
          failedHeld.release(messagesPending(runId));
          await until(() => flight.terminalUnresolved !== undefined, "the hook's refusal to latch");
        };
      }
      try {
        await r.run.execute(r.claim);
      } finally { failedHeld.release("continue"); }
      const flight = r.flight();
      assert.equal(flight.terminalUnresolved?.refusal, "messages_pending");
      assert.equal(parks().length, 0, "no recovery_wait park behind the refused failed");
      assert.equal(r.wires("failed").length, 1, "the hook's failed is the only terminal report");
      assert.equal(r.lines.some(l => l["msg"] === MESSAGE_TRANSPORT_FAILURE), false, "no unreported-failure record");
      assert.equal(r.calls.settleRecoveryGeneration, 0, "no custody settlement");
      assert.equal(r.calls.settleUnadoptedGuardedClaim, 0);
      assert.equal(r.calls.release, 0, "no recovery release");
      assert.equal(flight.preserveRecoveryClone, true);
      assert.equal(flight.keepGuardedInventoryOpen, true);
      assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the worktree is present");
      if (timing === "occupancy read") assert.equal(occupancyRead, true, "the terminal-disk occupancy read of the full volume ran");
      if (timing === "generic join")
        assert.ok(r.sites.includes("dispatch_generic"), `the dispatch retained at the generic join; sites ${JSON.stringify(r.sites)}`);
    });
  }

  it("17i: a completion meeting a pending policy outcome defers: no wire, success log or settlement; the flight resolves and finalize stays", async () => {
    const r = await buildRig({ recovery: "own" });
    const runId = r.claim.run_id;
    const obs = observeCompletion(r, async () => { await r.outbox.journalPolicyHold(runId, { ...POLICY_OUTCOME }); });
    await r.run.execute(r.claim);
    assert.equal(obs.completionResult(), "winner_unavailable");
    assertNoCompletionEffects(r, obs);
    assert.equal(r.flight().terminalResolved, true, "the deferral latches the flight resolved, as at base");
    assert.equal(fs.existsSync(path.join(r.outboxRoot, runId, `finalize-${GEN}.json`)), true, "the finalize record is kept");
    assert.equal(r.wires("failed").length, 0);
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// C7: the retained-successor retirement and evidence readiness never act on a latched flight, even when an earlier
// applied send had set `terminalResolved`.
// ---------------------------------------------------------------------------------------------------------------------

interface SuccessorFlight extends FlightView {
  completedRetainedSuccessor?: unknown;
  attemptId?: string;
  parked?: boolean;
  archiveAccepted?: boolean;
}

type RetireArgs = Parameters<typeof git.retireRunnerClone>;

/**
 * A Claude flight at its teardown holding a completed retained successor, as the real retained-episode flow leaves it:
 * `completedRetainedSuccessor` and `attemptId` set, an `inventory_guarded` claim, `inventoryCleanupState` answering
 * `acknowledged` and an unblocked quiesce. Only the retained-successor retirement is observed: a `verified_successor`
 * `retireRunnerClone` is recorded and answered without moving anything, so the clone path stays inspectable.
 */
async function successorRig(opts: {
  /** The latch lands on this call of `inventoryCleanupState` (1 = the first read, 2 = the read after the quiesce). */
  latchOnRead?: 1 | 2;
  /** The latch is already set when the successor fixture is installed at the teardown. */
  latchAtEntry?: boolean;
  /** The `completed` answer: absent = applied (an earlier applied send set `terminalResolved`). */
  refuse?: boolean;
  /** Issue #5162: the `completed` is answered by a 409 `cancelled`: resolved, but custody-ineligible (no latch). */
  answeredCancelled?: boolean;
  /** The custody-ineligible flag lands on this call of `inventoryCleanupState` (1 = the first read, 2 = after the quiesce). */
  ineligibleOnRead?: 1 | 2;
} = {}) {
  const r = await buildRig({ claim: { inventory_guarded: true }, runner: { quiesceRun: async () => QUIESCENT } });
  if (opts.answeredCancelled) api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "cancelled" });
  if (opts.refuse) api.answerStateOnce(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "messages_pending" });
  const flightOf = (): SuccessorFlight => r.flight() as SuccessorFlight;
  const retires: RetireArgs[] = [];
  const retire = git.retireRunnerClone.bind(git);
  mock.method(git, "retireRunnerClone", async (...args: RetireArgs) => {
    retires.push(args);
    if (args[4]?.dispositionClass === "verified_successor") return undefined as never;
    return retire(...args);
  });
  let installed = false;
  let reads = 0;
  const state = r.coord.inventoryCleanupState.bind(r.coord);
  mock.method(r.coord, "inventoryCleanupState", async (...a: Parameters<typeof state>) => {
    if (!installed) return state(...a);
    reads++;
    if (opts.latchOnRead === reads) flightOf().terminalUnresolved ??= { refusal: "not_applied" };
    if (opts.ineligibleOnRead === reads) flightOf().unjournaledCustodyIneligible = true;
    return "acknowledged" as const;
  });
  const retain = git.retainCurrentOwedCandidate.bind(git);
  mock.method(git, "retainCurrentOwedCandidate", async (...a: Parameters<typeof retain>) => {
    const out = await retain(...a);
    // The teardown call: by then the completed report was answered (applied: resolved; refused: latched).
    const answered = r.flight().terminalResolved || r.flight().terminalUnresolved !== undefined;
    if (!installed && answered) {
      installed = true;
      const f = flightOf();
      f.completedRetainedSuccessor = { fixture: "completed retained successor" };
      f.attemptId = "attempt-fixture";
      if (opts.latchAtEntry) f.terminalUnresolved ??= { refusal: "not_applied" };
    }
    return out;
  });
  const successorRetires = (): RetireArgs[] => retires.filter(a => a[4]?.dispositionClass === "verified_successor");
  return { r, flightOf, retires, successorRetires, reads: () => reads, installed: () => installed };
}

describe("the retained-successor retirement behind the latch (issue #5162, C7)", () => {
  it("18 (control): an applied completed retires the verified successor", async () => {
    const s = await successorRig();
    await s.r.run.execute(s.r.claim);
    assert.equal(s.installed(), true, "the successor fixture reached the teardown");
    assert.equal(s.r.flight().terminalResolved, true);
    assert.equal(s.successorRetires().length, 1, "the retained successor is retired");
  });

  it("18 (open callback): the retirement hands git a live open callback that closes once the flight latches", async () => {
    const s = await successorRig();
    await s.r.run.execute(s.r.claim);
    assert.equal(s.installed(), true, "the successor fixture reached the teardown");
    assert.equal(s.successorRetires().length, 1, "the retained successor is retired");
    const open = s.successorRetires()[0]![4]!.verifiedSuccessor!.open;
    assert.equal(typeof open, "function", "the runner forwards its latch to git");
    assert.equal(open!(), true, "open while the flight is unlatched");
    s.flightOf().terminalUnresolved = { refusal: "not_applied" };
    assert.equal(open!(), false, "closed once the flight latches");
  });

  it("18: a refused completed leaves the retained successor unretired and the clone in place", async () => {
    const s = await successorRig({ refuse: true });
    await s.r.run.execute(s.r.claim);
    assert.equal(s.installed(), true, "the successor fixture reached the teardown");
    assert.equal(s.r.flight().terminalUnresolved?.refusal, "messages_pending");
    assert.equal(s.successorRetires().length, 0, "no verified-successor retirement");
    assert.equal(s.reads(), 0, "no FINAL read");
    assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the clone is present");
  });

  for (const read of [1, 2] as const) {
    it(`18b: a latch that lands during the ${read === 1 ? "first" : "post-quiesce"} FINAL read, after an earlier applied send, retires nothing`, async () => {
      const s = await successorRig({ latchOnRead: read });
      await s.r.run.execute(s.r.claim);
      assert.equal(s.r.flight().terminalResolved, true, "an earlier applied send resolved the flight");
      assert.equal(s.r.flight().terminalUnresolved !== undefined, true, "the latch landed during the read");
      assert.ok(s.reads() >= read, "the FINAL read the latch landed in ran");
      assert.equal(s.successorRetires().length, 0, "no verified-successor retirement");
    });
  }

  it("18b: a latch already set when the teardown reaches the successor block retires nothing and reads no FINAL state", async () => {
    const s = await successorRig({ latchAtEntry: true });
    await s.r.run.execute(s.r.claim);
    assert.equal(s.r.flight().terminalResolved, true);
    assert.equal(s.reads(), 0, "no FINAL read behind the latch");
    assert.equal(s.successorRetires().length, 0, "no verified-successor retirement");
  });

  // Issue #5162: a RESOLVED but custody-ineligible terminal (a completed answered `cancelled`) leaves the latch clear, so
  // only the custody-withheld read stops the retirement.
  it("18c: a completed answered cancelled (resolved, custody-ineligible) leaves the retained successor unretired and the clone in place", async () => {
    const s = await successorRig({ answeredCancelled: true });
    await s.r.run.execute(s.r.claim);
    assert.equal(s.installed(), true, "the successor fixture reached the teardown");
    assert.equal(s.r.flight().terminalUnresolved, undefined, "resolved, not latched");
    assert.equal(s.r.flight().unjournaledCustodyIneligible, true, "the answer is custody-ineligible");
    assert.equal(s.successorRetires().length, 0, "no verified-successor retirement");
    assert.equal(s.reads(), 0, "no FINAL read");
    assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the clone is present");
  });

  for (const read of [1, 2] as const) {
    it(`18c: the custody-ineligible flag that lands during the ${read === 1 ? "first" : "post-quiesce"} FINAL read, after an applied send, retires nothing`, async () => {
      const s = await successorRig({ ineligibleOnRead: read });
      await s.r.run.execute(s.r.claim);
      assert.equal(s.r.flight().terminalResolved, true, "an earlier applied send resolved the flight");
      assert.equal(s.r.flight().unjournaledCustodyIneligible, true, "the flag landed during the read");
      assert.ok(s.reads() >= read, "the FINAL read the flag landed in ran");
      assert.equal(s.successorRetires().length, 0, "no verified-successor retirement");
      assert.equal(fs.existsSync(worktreeDirFor(7)), true, "the clone is present");
    });
  }

  it("18c (open callback): the retirement's open callback also closes once the flight turns custody-ineligible", async () => {
    const s = await successorRig();
    await s.r.run.execute(s.r.claim);
    const open = s.successorRetires()[0]![4]!.verifiedSuccessor!.open;
    assert.equal(open!(), true, "open while custody is not withheld");
    s.flightOf().unjournaledCustodyIneligible = true;
    assert.equal(open!(), false, "closed once the flight is custody-ineligible");
  });
});

describe("evidence readiness behind the latch (issue #5162, C7)", () => {
  for (const latched of [true, false]) {
    it(`21: an earlier applied send with ${latched ? "a later latch settles the evidence not ready and replays nothing" : "no latch settles it ready and replays (control)"}`, async () => {
      const r = await buildRig();
      const m = methods(r.run);
      const seen: boolean[] = [];
      const execute = m["executeClaim"]!.bind(r.run);
      mock.method(m, "executeClaim", (...a: unknown[]) => {
        const settled = a[3] as ((ready: boolean) => void) | undefined;
        a[3] = (ready: boolean) => { seen.push(ready); settled?.(ready); };
        return execute(...a);
      });
      let replays = 0;
      mock.method(r.coord as unknown as Record<string, AnyFn>, "resumeTerminalEvidence", async () => { replays++; });
      const register = m["registerEvidenceExecutor"]!.bind(r.run);
      mock.method(m, "registerEvidenceExecutor", (f: SuccessorFlight) => { f.archiveAccepted = true; return register(f); });
      // Every other readiness input holds at the end of the teardown; the latch lands after the applied send.
      const endSource = m["endFlightSourceUse"]!.bind(r.run);
      mock.method(m, "endFlightSourceUse", async (...a: unknown[]) => {
        const f = a[0] as SuccessorFlight & { evidenceJoinsConfirmed?: boolean };
        f.evidenceJoinsConfirmed = true;
        if (latched) f.terminalUnresolved = { refusal: "not_applied" };
        return endSource(...a);
      });
      await r.run.execute(r.claim);
      assert.equal(r.flight().terminalResolved, true, "an earlier applied send resolved the flight");
      await new Promise(resolve => setTimeout(resolve, 20));
      assert.deepEqual(seen, [!latched], "the readiness the runner reported");
      assert.equal(replays, latched ? 0 : 1, "saved-evidence replay runs only for ready evidence");
    });
  }
});

// ── a completed report the api answered for this run without applying it (issue #5162, m1) ──────────────────
// A resolved-but-unconfirmed answer (a stale claim, a 200 or 409 naming another terminal status) sends no `failed`
// and logs the one "resolved without confirmation" line instead of the success line. A 200 naming a non-terminal
// status stays unresolved.

const UNCONFIRMED = "run completion report resolved without confirmation";

/** Spies on the consumers that act on a terminal ACK's `applied`: the settlement observation, the publication-record
 *  discard, the credential-switch ledger cleanup, and the return value of journalAndSendTerminal. */
function custodyProbe(r: Rig): { settleApplied: Array<boolean | undefined>; discardApplied: Array<boolean | undefined>; ledgerCleanups: () => number; returned: unknown[] } {
  const m = methods(r.run);
  const settleApplied: Array<boolean | undefined> = [];
  const discardApplied: Array<boolean | undefined> = [];
  const returned: unknown[] = [];
  const observe = m["observeSettlementTerminalAck"]!.bind(r.run);
  mock.method(m, "observeSettlementTerminalAck", (...a: unknown[]) => {
    if ((a[2] as StateRequest).status === "completed") settleApplied.push((a[3] as { applied?: boolean }).applied);
    return observe(...a);
  });
  const discard = m["discardPublicationRecordsOnTerminalAck"]!.bind(r.run);
  mock.method(m, "discardPublicationRecordsOnTerminalAck", (...a: unknown[]) => {
    if ((a[1] as StateRequest).status === "completed") discardApplied.push((a[2] as { applied?: boolean }).applied);
    return discard(...a);
  });
  const send = m["journalAndSendTerminal"]!.bind(r.run);
  mock.method(m, "journalAndSendTerminal", async (...a: unknown[]) => {
    const out = await send(...a);
    if ((a[2] as StateRequest).status === "completed") returned.push(out);
    return out;
  });
  const ledger = (r.run as unknown as { credentialSwitchLedger?: { cleanup: AnyFn } }).credentialSwitchLedger;
  assert.ok(ledger, "the rig wired a credential-switch ledger stub");
  const cleanup = mock.method(ledger, "cleanup", async () => undefined);
  return { settleApplied, discardApplied, returned, ledgerCleanups: () => cleanup.mock.callCount() };
}

const ledgerStub = { cleanup: async (): Promise<void> => undefined, pruneGenerationsBelow: async (): Promise<void> => undefined };
const unconfirmedRig = (opts: RigOptions = {}): Promise<Rig> =>
  buildRig({ ...opts, runner: { ...opts.runner, credentialSwitchLedger: ledgerStub as never } });

const unconfirmedLines = (r: Rig): Array<Record<string, unknown>> => r.lines.filter(l => l["msg"] === UNCONFIRMED);

describe("a completed report answered for this run without applying it logs no success (issue #5162, m1)", () => {
  it("m1a: a same-run 200 running for a completed latches not_applied and retains the finalize record", async () => {
    const r = await buildRig();
    answerSequence(r.claim.run_id, completedAnswer, [raw(200, { run: { id: r.claim.run_id, status: "running" } })]);
    await r.run.execute(r.claim);
    await assertRetainedRefusal(r, "not_applied");
    assert.equal(unconfirmedLines(r).length, 0, "an unresolved answer logs the warning, not the unconfirmed line");
  });

  it("m1b: a same-run 200 failed for a completed sends no failed, logs the unconfirmed line, and grants no custody or settlement", async () => {
    const r = await unconfirmedRig();
    const probe = custodyProbe(r);
    answerSequence(r.claim.run_id, completedAnswer, [raw(200, { run: { id: r.claim.run_id, status: "failed" } })]);
    await r.run.execute(r.claim);
    assert.equal(r.wires("failed").length, 0, "no competing failed");
    assert.equal(r.wires("completed").length, 1);
    assert.equal(r.flight().terminalUnresolved, undefined, "an answer naming this run is resolved");
    assert.equal(r.flight().terminalResolved, true, "the flight is resolved, so no failed fallback follows");
    assert.deepEqual(probe.returned, ["resolved_unconfirmed"]);
    const unconfirmed = unconfirmedLines(r);
    assert.equal(unconfirmed.length, 1, "exactly one unconfirmed line");
    assert.deepEqual([unconfirmed[0]!["run_id"], unconfirmed[0]!["claim_generation"], unconfirmed[0]!["disposition"]], [r.claim.run_id, GEN, "already_terminal"]);
    assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
    assert.equal(r.calls.settleAfterCompletion, 0, "settlement is blocked");
    assert.deepEqual(probe.settleApplied, [], "a custody-ineligible answer never reaches the settlement observation");
    assert.ok(probe.discardApplied.length > 0 && probe.discardApplied.every(a => a === false), "publication records are not discarded");
    assert.equal(probe.ledgerCleanups(), 0, "the credential ledger is not cleaned up");
  });

  it("m1b (applied control): the same completed applied logs the success line and acts on the real answer", async () => {
    const r = await unconfirmedRig();
    const probe = custodyProbe(r);
    await r.run.execute(r.claim);
    assert.deepEqual(probe.returned, [undefined]);
    assert.equal(unconfirmedLines(r).length, 0);
    assert.equal(r.lines.some(l => l["msg"] === "run completed"), true);
    assert.equal(r.calls.settleAfterCompletion, 1);
    assert.deepEqual(probe.settleApplied, [true]);
    assert.ok(probe.discardApplied.includes(true), "an applied answer reaches the publication-record discard as applied");
    assert.equal(probe.ledgerCleanups(), 1);
  });

  it("m1c: the same 200 failed at the fresh pre-receipt stage is not read as a refusal: no abandon, the transfer is untouched", async () => {
    const abandons = mock.method(client, "abandonFreshResume", async () => undefined);
    let rig!: Rig;
    const stub = new StubExecutor(nullLogger());
    rig = await unconfirmedRig({
      executor: { run: async (...a: Parameters<Executor["run"]>) => {
        (rig.flight() as unknown as { freshResume?: unknown }).freshResume = { claim: { id: "fresh-5162" }, stage: "pre_receipt" };
        return stub.run(...a);
      } } as unknown as Executor,
    });
    const probe = custodyProbe(rig);
    answerSequence(rig.claim.run_id, completedAnswer, [raw(200, { run: { id: rig.claim.run_id, status: "failed" } })]);
    await rig.run.execute(rig.claim);
    assert.equal(abandons.mock.callCount(), 0, "the real ACK (applied) never trips the fresh pre-receipt refusal");
    assert.equal((rig.flight() as unknown as { freshResume?: { stage: string } }).freshResume?.stage, "pre_receipt");
    assert.deepEqual(probe.returned, ["resolved_unconfirmed"]);
    assert.equal(rig.flight().terminalResolved, true);
    assert.equal(rig.wires("failed").length, 0);
    assert.equal(unconfirmedLines(rig).length, 1);
  });

  it("m1d: a stale-claim 409 logs the unconfirmed line with its disposition and sends no failed", async () => {
    const r = await buildRig();
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", disposition: "stale_claim" });
    await r.run.execute(r.claim);
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(unconfirmedLines(r).map(l => l["disposition"]), ["stale_claim"]);
    assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
  });

  it("m1e: an already-terminal 409 in the submitted status logs the unconfirmed line yet still settles (control)", async () => {
    const r = await buildRig();
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "completed" });
    await r.run.execute(r.claim);
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(unconfirmedLines(r).map(l => l["disposition"]), ["already_terminal"]);
    assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
    assert.equal(r.calls.settleAfterCompletion, 1, "custody is governed by the matching status, so the settlement runs");
  });

  it("m1f: a report-only completion answered by a stale-claim 409 logs the unconfirmed line and not the report-only success", async () => {
    const r = await buildRig({ executor: { run: async (ctx: { branch: string }) => ({ branch: ctx.branch, reportOnly: true, summary: "findings" }) } as unknown as Executor });
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", disposition: "stale_claim" });
    await r.run.execute(r.claim);
    const completed = r.wires("completed");
    assert.equal(completed.length, 1);
    assert.equal((completed[0] as { report_only?: boolean }).report_only, true, "the report-only branch ran");
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(unconfirmedLines(r).map(l => l["disposition"]), ["stale_claim"]);
    assert.equal(r.lines.some(l => l["msg"] === "run completed report-only (no MR)"), false, "no report-only success log");
  });

  it("m1g: a ci_fix not_code completion answered by a stale-claim 409 logs the unconfirmed line and not the not_code success", async () => {
    const r = await buildRig({
      claim: { kind: "ci_fix" },
      executor: { run: async (ctx: { branch: string }) => ({ branch: ctx.branch, fixVerdict: "not_code" }) } as unknown as Executor,
    });
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "running", disposition: "stale_claim" });
    await r.run.execute(r.claim);
    const completed = r.wires("completed");
    assert.equal(completed.length, 1);
    assert.equal((completed[0] as { fix_verdict?: string }).fix_verdict, "not_code", "the not_code branch ran");
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(unconfirmedLines(r).map(l => l["disposition"]), ["stale_claim"]);
    assert.equal(r.lines.some(l => l["msg"] === "ci_fix run completed with not_code verdict"), false, "no not_code success log");
  });

  it("m1h: the committed-completion closure of a Codex run answered by an already-terminal 409 completed logs the unconfirmed line and still settles", async () => {
    const rig = codexRig();
    const exec = new FakeCodexExecutor(rig.safety, async (ctx) => {
      commitInTree(ctx.worktreePath, "DEFERRED.txt", "work for the deferred publish\n");
      return { branch: ctx.branch };
    }, undefined, rig.capture);
    const r = await buildRig({ recovery: "own", iid: 1221, executor: exec });
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "completed" });
    await r.run.execute(r.claim);
    assert.ok(r.wires("completed").length >= 1, "the deferred completed reached the wire");
    assert.equal(r.wires("failed").length, 0);
    assert.deepEqual(unconfirmedLines(r).map(l => l["disposition"]), ["already_terminal"]);
    assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
    assert.equal(r.calls.settleAfterCompletion, 1, "the matching terminal status keeps custody, so the closure settles");
  });

  it("m1i: a reserve-exhausted failed answered by a 200 cancelled (the api's mapping on a stopped run) is applied: no latch, custody and discards proceed", async () => {
    const r = await unconfirmedRig({ executor: { run: async () => { throw new Error("agent boom"); } } });
    const m = methods(r.run);
    const discardApplied: Array<boolean | undefined> = [];
    const discard = m["discardPublicationRecordsOnTerminalAck"]!.bind(r.run);
    mock.method(m, "discardPublicationRecordsOnTerminalAck", (...a: unknown[]) => {
      if ((a[1] as StateRequest).status === "failed") discardApplied.push((a[2] as { applied?: boolean }).applied);
      return discard(...a);
    });
    const ledger = (r.run as unknown as { credentialSwitchLedger?: { cleanup: AnyFn } }).credentialSwitchLedger;
    assert.ok(ledger, "the rig wired a credential-switch ledger stub");
    const cleanup = mock.method(ledger, "cleanup", async () => undefined);
    answerSequence(r.claim.run_id, failedAnswer, [raw(200, { run: { id: r.claim.run_id, status: "cancelled" } })]);
    await r.run.execute(r.claim);
    const flight = r.flight();
    assert.equal(r.wires("failed").length, 1, "exactly one failed wire");
    assert.equal(flight.terminalUnresolved, undefined, "no latch");
    assert.equal(flight.terminalResolved, true, "the flight is resolved");
    assert.equal(r.warnings().length, 0, "no warning");
    assert.equal(unconfirmedLines(r).length, 0, "an applied failed logs no unconfirmed line");
    assert.equal(r.calls.settleRecoveryGeneration, 1, "generation custody settles as at base");
    assert.ok(discardApplied.length > 0 && discardApplied.every(a => a === true), "the publication-record discard reads an applied answer");
    assert.equal(cleanup.mock.callCount(), 1, "the credential ledger is cleaned up");
  });
});

// ── a RESOLVED but custody-ineligible unjournaled terminal withholds custody (issue #5162, m2) ──────────────
// The latch stays clear for an answer that names this run, yet a `failed` answered `completed`, a `completed` answered
// `cancelled` and a stale claim apply nothing the flight submitted: no settle, release, retirement or fallback follows.

interface Withheld {
  /** Every quiesce the flight asked for, in order, with the clone path the flight held at the call. */
  quiesces: Array<{ site: string; forceProcessScan: boolean | undefined; clone: string | undefined; process: string | undefined; docker: string | undefined }>;
  /** Interleaved quiesce sites and `attempt-removed` markers, in call order. */
  order: string[];
  custody: { settleGuardedInventory: number; retireRunnerClone: number; forgetGeneration: number; deleteRecoveryPin: number; release: number };
  observed: { settlementObserver: number };
  /** Every readiness the run reported for its evidence (the executeClaim settle callback). */
  readiness: boolean[];
  /** Markers the run registered in, and removed from, the live-attempt registry. */
  attempts: { added: string[]; removed: string[] };
  /** Calls into the transfer of the clone's restore point to the trusted bare (an owner-cancel custody mutation). */
  transfers: number;
  /** The registry itself, to read what it still holds after the run. */
  liveRegistry: { others(marker: string | undefined): unknown[] };
}

/** The runner options that wire a fake Docker daemon: the quiesce seam runs the real process proof and answers the
 *  Docker half as a completed (unconfirmed-clean) teardown, recording each site that asked for one. */
function dockerWiring(): { runner: Partial<RunnerOptions>; teardowns: string[] } {
  const teardowns: string[] = [];
  const quiesceRun = async (req: QuiesceRunRequest): Promise<QuiesceRunOutcome> => {
    const out = await quiesceRunAttempt({ ...req, dockerHost: undefined });
    if (req.dockerHost === undefined) return out;
    teardowns.push(req.site ?? "");
    return { ...out, docker: { state: "docker_unconfirmed", removed: [], detail: "fake 5162 teardown" } };
  };
  return { runner: { dockerHost: "unix:///fake-5162-docker.sock", quiesceRun }, teardowns };
}

const PUSHED_HOLD = "aaaaaaaa-0000-4000-8000-000000005162";

/** A settlement journal and counting settle client for the runner, and the `pushed` predecessor record seeded through it
 *  once the run id exists. A completion ACK observed on the journal would promote the record to `pending_settle`. */
function settlementWiring(): {
  runner: Partial<RunnerOptions>; settleCalls: string[];
  seed: (r: Rig) => Promise<SettlementRecord>; read: (r: Rig) => Promise<SettlementRecord[]>;
} {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "runner-unjournaled-settlement-"));
  tmpRoots.push(root);
  const journal = new SettlementJournal({ root, workerToken: "settlement-worker-join-token-0123456789", log: nullLogger() });
  const settleCalls: string[] = [];
  const settleClient: RecoverySettleClient = {
    settleRecoveryHold: async (_runId, holdId) => { settleCalls.push(holdId); throw new Error("a withheld terminal must not settle a hold"); },
  };
  return {
    runner: { settlement: journal, settleClient }, settleCalls,
    seed: async r => {
      const rec: SettlementRecord = {
        version: 1, runId: r.claim.run_id, holdId: PUSHED_HOLD, predecessorGeneration: GEN - 1, successorGeneration: GEN,
        sourceSha: "1".repeat(40), sourceCaptureId: "cap-5162", adoptedSha: "2".repeat(40), seededFrom: "tracking",
        branch: "agent/issue-7", barePath: "/nonexistent", createdAt: 1, state: "pushed", pushedSha: "3".repeat(40),
        disposition: "publication", attempts: 0,
      };
      assert.equal(await journal.put(rec), true, "the pushed record was persisted");
      return rec;
    },
    read: r => journal.listRun(r.claim.run_id),
  };
}

/** Spies below every custody consumer and on the quiesce seam (calling through), without changing any behaviour. */
function withholdSpies(r: Rig): Withheld {
  const out: Withheld = {
    quiesces: [], order: [], observed: { settlementObserver: 0 }, readiness: [], attempts: { added: [], removed: [] }, transfers: 0,
    liveRegistry: (r.run as unknown as { liveAttempts: Withheld["liveRegistry"] }).liveAttempts,
    custody: { settleGuardedInventory: 0, retireRunnerClone: 0, forgetGeneration: 0, deleteRecoveryPin: 0, release: 0 },
  };
  const m = methods(r.run);
  const quiesce = m["quiesceRun"]!.bind(r.run);
  mock.method(m, "quiesceRun", async (...a: unknown[]) => {
    const opts = a[2] as { site: string; forceProcessScan?: boolean };
    const flight = a[0] as { worktreePath?: string };
    const res = await quiesce(...a) as { outcome: { process?: { state?: string }; docker?: { state?: string } } };
    out.quiesces.push({ site: opts.site, forceProcessScan: opts.forceProcessScan, clone: flight.worktreePath,
      process: res.outcome.process?.state, docker: res.outcome.docker?.state });
    out.order.push(opts.site);
    return res;
  });
  const execute = m["executeClaim"]!.bind(r.run);
  mock.method(m, "executeClaim", (...a: unknown[]) => {
    const settled = a[3] as ((ready: boolean) => void) | undefined;
    a[3] = (ready: boolean) => { out.readiness.push(ready); settled?.(ready); };
    return execute(...a);
  });
  const live = (r.run as unknown as { liveAttempts: { add: AnyFn; remove: AnyFn } }).liveAttempts;
  const add = live.add.bind(live);
  mock.method(live, "add", (...a: unknown[]) => { out.attempts.added.push((a[0] as { marker: string }).marker); return add(...a); });
  const remove = live.remove.bind(live);
  mock.method(live, "remove", (...a: unknown[]) => { out.order.push("attempt-removed"); out.attempts.removed.push(a[0] as string); return remove(...a); });
  const transfer = m["transferRestorePointToTrustedBare"]!.bind(r.run);
  mock.method(m, "transferRestorePointToTrustedBare", (...a: unknown[]) => { out.transfers++; return transfer(...a); });
  const settleInventory = m["settleGuardedInventory"]!.bind(r.run);
  mock.method(m, "settleGuardedInventory", (...a: unknown[]) => { out.custody.settleGuardedInventory++; return settleInventory(...a); });
  const retire = git.retireRunnerClone.bind(git);
  mock.method(git, "retireRunnerClone", (...a: Parameters<typeof retire>) => { out.custody.retireRunnerClone++; return retire(...a); });
  const pin = git.deleteRecoveryPin.bind(git);
  mock.method(git, "deleteRecoveryPin", (...a: Parameters<typeof pin>) => { out.custody.deleteRecoveryPin++; return pin(...a); });
  const forget = r.coord.forgetGeneration.bind(r.coord);
  mock.method(r.coord, "forgetGeneration", (...a: Parameters<typeof forget>) => { out.custody.forgetGeneration++; return forget(...a); });
  const releaseWire = client.releaseRecoveryCustody.bind(client);
  mock.method(client, "releaseRecoveryCustody", (...a: Parameters<typeof releaseWire>) => { out.custody.release++; return releaseWire(...a); });
  const observe = m["observeSettlementTerminalAck"]!.bind(r.run);
  mock.method(m, "observeSettlementTerminalAck", (...a: unknown[]) => { out.observed.settlementObserver++; return observe(...a); });
  return out;
}

/** The shared expectations of a flight whose terminal was answered without confirming custody. */
function assertCustodyWithheld(r: Rig, w: Withheld, clone: string = worktreeDirFor(7)): void {
  const flight = r.flight();
  assert.equal(flight.terminalUnresolved, undefined, "resolved: the latch stays clear");
  assert.equal(flight.unjournaledCustodyIneligible, true, "the answer is custody-ineligible");
  assert.equal(flight.preserveRecoveryClone, true, "the clone is preserved");
  assert.equal(flight.keepGuardedInventoryOpen, true, "the guarded inventory stays open");
  assert.equal(fs.existsSync(clone), true, "the worktree is present");
  assert.equal(r.calls.settleAfterCompletion, 0, "no post-completion settlement");
  assert.equal(r.calls.settleRecoveryGeneration, 0, "no generation settlement");
  assert.equal(r.calls.release, 0, "no recovery release");
  assert.deepEqual(w.custody, { settleGuardedInventory: 0, retireRunnerClone: 0, forgetGeneration: 0, deleteRecoveryPin: 0, release: 0 },
    "no custody action of any kind");
  assert.equal(r.lines.some(l => l["msg"] === "run completed"), false, "no success log");
  assert.equal(r.lines.filter(l => l["msg"] === "terminal answered without confirming custody; retaining the clone and custody").length, 1,
    "exactly one retention line");
}

const NO_CUSTODY_ANSWER = (r: Rig): { status: number; body: string } => raw(200, { run: { id: r.claim.run_id, status: "completed" } });

/**
 * The permanent-failure hook's own unjournaled `failed`, held at the wire while the competing generic failure meets the
 * selection, on a Codex-bound code run with a deferred held record installed (`heldDeferredCapture`) and an owner
 * cancellation delivered before the answer. The held-publication v2 capability is negotiated, so an applied terminal answer
 * reaches `settleHeldDeferred` through the owner-cancel disposition; the precondition is asserted, not assumed.
 */
async function hookWithDeferredHeldRecord(answerOf: (r: Rig) => { status: number; body: string }):
  Promise<{ r: Rig; w: Withheld; heldDeferred: ReturnType<typeof mock.method> }> {
  const features = ["recovery_inventory_v1", "recovery_held_publication_v1", "recovery_held_publication_v2"];
  api.setRegisterProtocolFeatures(features);
  await client.register("m2b", undefined, undefined, undefined, ["recovery_held_publication_v2"]);
  const r = await unconfirmedRig({ recovery: "own", joinToken: "m2b-worker-join-token-0123456789" });
  r.claim.secrets.codex = { auth_mode: "api_key", access_token: "fixture-key", capability: "fixture-capability" };
  const runId = r.claim.run_id;
  const m = methods(r.run);
  // The same finalize-bound generic failure that trips the hook as in 17h; the reap seam answers true so only the
  // custody gate, not an unconfirmed reap, can be what stops the settle.
  mock.method(m, "reapRecoveryProviderForSettle", async () => true);
  mock.method(m, "phasePublish", async () => { throw new Error("finalize boom"); });
  const emit = m["emitWorkerDiagnostic"]!.bind(r.run);
  mock.method(m, "emitWorkerDiagnostic", (...a: unknown[]) => {
    const out = emit(...a);
    if (a[1] === "error") api.failMessagesNext(1, 403);
    return out;
  });
  const heldDeferred = mock.method(m, "settleHeldDeferred");
  const w = withholdSpies(r);
  let genericSettled = false;
  const generic = m["reportGenericFailure"]!.bind(r.run);
  mock.method(m, "reportGenericFailure", async (...a: unknown[]) => {
    try { return await generic(...a); } finally { genericSettled = true; }
  });
  const failedHeld = api.holdStateAnswer(runId, failedAnswer);
  const done = r.run.execute(r.claim);
  try {
    await failedHeld.entered;
    await until(() => genericSettled, "the competing generic failure to meet the held selection");
    assert.equal(r.wires("failed").length, 1, "the competing failed sent nothing while the hook's is held");
    const flight = r.flight();
    (flight as unknown as { heldDeferredCapture?: string }).heldDeferredCapture = "cap-5162-deferred";
    m["observeCancellation"]!(flight);
    assert.equal(flight.steering.isCancelled(), true, "the owner cancellation was delivered");
    assert.equal(m["isCredentialFreeOwnerCancel"]!(r.claim, flight), true, "the owner-cancel disposition is reachable for this flight");
  } finally { failedHeld.release(answerOf(r)); }
  await done;
  return { r, w, heldDeferred };
}

describe("a resolved but custody-ineligible unjournaled terminal withholds custody (issue #5162, m2)", () => {
  it("m2a: a reserve-exhausted failed answered 200 completed keeps the clone and inventory, settles nothing and observes no settlement", async () => {
    const sw = settlementWiring();
    const r = await unconfirmedRig({ executor: { run: async () => { throw new Error("agent boom"); } }, runner: sw.runner });
    const seeded = await sw.seed(r);
    const w = withholdSpies(r);
    answerSequence(r.claim.run_id, failedAnswer, [NO_CUSTODY_ANSWER(r)]);
    await r.run.execute(r.claim);
    assert.equal(r.wires("failed").length, 1, "exactly one failed wire");
    assertCustodyWithheld(r, w);
    assert.equal(w.observed.settlementObserver, 0, "the settlement journal never observes the unconfirmed terminal");
    assert.equal(r.warnings().length, 0, "resolved: no unresolved warning");
    // Base promotes a `pushed` record on any ACK naming `completed`; an unconfirmed answer must leave it untouched.
    assert.deepEqual(await sw.read(r), [seeded], "the seeded pushed record is byte-for-byte unchanged (still `pushed`)");
    assert.deepEqual(sw.settleCalls, [], "no settle was sent for the predecessor hold");
  });

  it("m2a (control): a failed answered 200 failed (custody-eligible) still settles generation custody", async () => {
    const sw = settlementWiring();
    const r = await unconfirmedRig({ executor: { run: async () => { throw new Error("agent boom"); } }, runner: sw.runner });
    const seeded = await sw.seed(r);
    const w = withholdSpies(r);
    answerSequence(r.claim.run_id, failedAnswer, [raw(200, { run: { id: r.claim.run_id, status: "failed" } })]);
    await r.run.execute(r.claim);
    const [after] = await sw.read(r);
    assert.equal(after?.state, "terminal", "the same seeded record is moved by an applied failed (it is observable by the journal)");
    assert.notDeepEqual(after, seeded);
    assert.equal(r.flight().unjournaledCustodyIneligible, undefined, "a 200 failed answer to a submitted failed is applied, hence custody-eligible");
    assert.equal(r.calls.settleRecoveryGeneration, 1, "generation custody settles");
    assert.ok(w.observed.settlementObserver >= 1, "the settlement journal observes it");
  });

  it("m2b: the permanent-failure hook's own unjournaled failed answered 200 completed settles nothing", async () => {
    const { r, w, heldDeferred } = await hookWithDeferredHeldRecord(NO_CUSTODY_ANSWER);
    assert.equal(r.wires("failed").length, 1, "one failed, the hook's");
    assert.equal(r.wires("completed").length, 0);
    assertCustodyWithheld(r, w);
    assert.equal(heldDeferred.mock.callCount(), 0, "no held-deferred settlement, though a deferred record is installed and an owner cancel is observed");
    assert.equal(w.transfers, 0, "no owner-cancel transfer of the restore point to the trusted bare");
    assert.equal(w.observed.settlementObserver, 0);
    assert.equal(r.calls.settleRun, 0);
    assert.equal(r.calls.settleUnadoptedGuardedClaim, 0, "no unadopted-claim settlement");
  });

  it("m2b (control): the same deferred record and owner cancel, with the hook's failed answered 200 failed, reaches settleHeldDeferred", async () => {
    const { r, heldDeferred } = await hookWithDeferredHeldRecord(rig => raw(200, { run: { id: rig.claim.run_id, status: "failed" } }));
    assert.equal(r.flight().unjournaledCustodyIneligible, undefined, "an applied failed is custody-eligible");
    assert.ok(heldDeferred.mock.callCount() >= 1, "the fixture is capable of reaching settleHeldDeferred once the answer is applied");
  });

  it("m2c: a deferred completion answered with a thrown stale claim settles nothing and prepares no completion fallback", async () => {
    const r = await unconfirmedRig({ claim: { inventory_guarded: true } });
    client.protocolFeatures = ["claim_generation_fence", "recovery_completed_publication_v1"];
    const fallbacks = mock.method(methods(r.run), "prepareCompletionFallback");
    const w = withholdSpies(r);
    const real = client.reportState.bind(client);
    let completedSends = 0;
    mock.method(client, "reportState", (async (id: string, body: StateRequest, ...rest: unknown[]) => {
      if (body.status === "completed") {
        completedSends++;
        throw new RequestError("POST", `/api/worker/v1/runs/${id}/state`, 409, JSON.stringify({ disposition: "stale_claim" }));
      }
      return (real as (...a: unknown[]) => unknown)(id, body, ...rest);
    }) as typeof client.reportState);
    await r.run.execute(r.claim);
    assert.ok(completedSends >= 1, "the completed report was actually sent (and answered with the thrown stale claim)");
    assert.equal(fallbacks.mock.callCount(), 0, "no completion fallback");
    assert.equal(r.flight().unjournaledCustodyIneligible, true, "the thrown stale claim is custody-ineligible");
    assert.equal(r.calls.settleAfterCompletion, 0, "no post-completion settlement");
    assert.equal(r.calls.settleRecoveryGeneration, 0);
    assert.deepEqual(w.custody, { settleGuardedInventory: 0, retireRunnerClone: 0, forgetGeneration: 0, deleteRecoveryPin: 0, release: 0 });
    assert.equal(r.flight().keepGuardedInventoryOpen, true, "the guarded inventory stays open");
  });

  it("m2d: a deferred reserve-exhausted completion answered cancelled prepares no completion fallback and keeps the inventory open", async () => {
    const r = await unconfirmedRig({ claim: { inventory_guarded: true } });
    client.protocolFeatures = ["claim_generation_fence", "recovery_completed_publication_v1"];
    const fallbacks = mock.method(methods(r.run), "prepareCompletionFallback");
    const w = withholdSpies(r);
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "cancelled" });
    await r.run.execute(r.claim);
    assert.ok(r.wires("completed").length >= 1, "the completed reached the wire");
    assert.equal(fallbacks.mock.callCount(), 0, "no completion fallback");
    assertCustodyWithheld(r, w);
  });

  it("m2e (control): the deferred completion applied still prepares the completion fallback once", async () => {
    const r = await unconfirmedRig({ claim: { inventory_guarded: true } });
    client.protocolFeatures = ["claim_generation_fence", "recovery_completed_publication_v1"];
    const fallbacks = mock.method(methods(r.run), "prepareCompletionFallback");
    await r.run.execute(r.claim);
    assert.equal(fallbacks.mock.callCount(), 1);
    assert.equal(r.flight().unjournaledCustodyIneligible, undefined);
  });

  // The real unwind: `execute(claim)` resolves, the withheld flight still reaps its run-owned processes and Docker residue
  // (the terminal_retire quiesce is skipped with the clone), leaves the live-attempt ledger afterwards, and mutates no custody.
  const assertUnwound = (r: Rig, w: Withheld, teardowns: string[], answeredFailed: boolean): void => {
    const q = w.quiesces.filter(x => x.site === "terminal_withheld" || x.site === "owner_cancel");
    assert.ok(q.length >= 1, `the cleanup quiesce ran; sites ${JSON.stringify(w.order)}`);
    // A Docker-wired runner seeds per-attempt clone paths, so the retained clone is the one the quiesce was invoked on.
    const clone = q[0]!.clone;
    assert.ok(clone !== undefined && path.dirname(clone) === path.dirname(worktreeDirFor(7)), `the quiesce was invoked on a retained clone of this repo; ${clone}`);
    assertCustodyWithheld(r, w, clone);
    assert.equal(q[0]!.forceProcessScan, true, "the quiesce forces the process scan");
    // The runner runs the process proof only on Linux (runner.ts quiesceRun `processes`), so elsewhere there is no outcome.
    assert.equal(q[0]!.process, process.platform === "linux" ? "quiescent" : undefined,
      "the cleanup quiesce proved the run's processes quiescent");
    assert.equal(q[0]!.docker, "docker_unconfirmed", "the Docker teardown was wired and completed cleanly (not not_wired, not docker_error)");
    assert.ok(teardowns.includes(q[0]!.site), `the Docker teardown ran at the cleanup quiesce; teardowns ${JSON.stringify(teardowns)}`);
    assert.equal(w.quiesces.some(x => x.site === "terminal_retire"), false, "no terminal_retire quiesce for a withheld flight");
    // The attempt was registered (unconditionally) and is gone from the live-attempt ledger after the quiesce.
    assert.ok(w.attempts.added.length >= 1, "the run registered a live attempt");
    assert.deepEqual([...w.attempts.removed].sort(), [...w.attempts.added].sort(), "every registered attempt marker was removed");
    assert.deepEqual(w.liveRegistry.others(undefined), [], "liveAttempts no longer holds the attempt");
    const removedAt = w.order.indexOf("attempt-removed");
    assert.ok(removedAt >= 0, `the attempt left the ledger; ${JSON.stringify(w.order)}`);
    assert.ok(w.order.indexOf(q[0]!.site) < removedAt, `the attempt left the ledger after the quiesce; ${JSON.stringify(w.order)}`);
    assert.equal(w.transfers, 0, "no restore-point transfer to the trusted bare");
    assert.equal(r.wires(answeredFailed ? "failed" : "completed").length, 1, "no second terminal report wire");
    assert.equal(r.wires(answeredFailed ? "completed" : "failed").length, 0, "no competing terminal report");
    // The evidence readiness callback fired and reported false, never true.
    assert.ok(w.readiness.length >= 1, "the readiness callback was invoked");
    assert.deepEqual(w.readiness.filter(ready => ready), [], "the evidence is never reported ready");
    assert.equal(w.readiness.at(-1), false, "the final readiness is false");
  };

  it("m2g1: an owner cancel overlapping an unjournaled completed answered cancelled unwinds with a cleanup quiesce and no custody action", async () => {
    const docker = dockerWiring();
    const r = await unconfirmedRig({ runner: docker.runner });
    const w = withholdSpies(r);
    api.failStateWhen(r.claim.run_id, completedAnswer, { httpStatus: 409, runStatus: "cancelled" });
    await r.run.execute(r.claim);
    assert.equal(r.flight().steering.isCancelled(), true, "the cancelled answer was observed as the owner cancel");
    assertUnwound(r, w, docker.teardowns, false);
  });

  it("m2g2: a failed answered 200 completed, then an owner cancel, unwinds with a cleanup quiesce and no custody action", async () => {
    const docker = dockerWiring();
    const r = await unconfirmedRig({ executor: { run: async () => { throw new Error("agent boom"); } }, runner: docker.runner });
    const w = withholdSpies(r);
    const failedHeld = api.holdStateAnswer(r.claim.run_id, failedAnswer);
    const done = r.run.execute(r.claim);
    await failedHeld.entered;
    methods(r.run)["observeCancellation"]!(r.flight());
    failedHeld.release(NO_CUSTODY_ANSWER(r));
    await done;
    assert.equal(r.flight().steering.isCancelled(), true, "the owner cancel overlapped the answer");
    assertUnwound(r, w, docker.teardowns, true);
  });

  it("m2g (control): an applied completed unwinds through the ordinary terminal_retire quiesce and no terminal_withheld one", async () => {
    const r = await unconfirmedRig();
    const w = withholdSpies(r);
    await r.run.execute(r.claim);
    assert.equal(w.quiesces.some(x => x.site === "terminal_withheld"), false);
    assert.equal(r.flight().unjournaledCustodyIneligible, undefined);
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// An answered but unreadable terminal ACK through the runner's reserve-exhausted call site and the real client.
// ---------------------------------------------------------------------------------------------------------------------

describe("the runner's unjournaled terminal send classifies an interrupted ACK body (issue #5162)", () => {
  for (const httpStatus of [200, 409]) {
    for (const status of ["completed", "failed"] as const) {
      it(`${status} answered ${httpStatus} with an interrupted body: one POST, malformed_ack, selection held, no fallback, no retirement`, async () => {
        const r = await buildRig(status === "failed" ? { executor: { run: async () => { throw new Error("agent boom"); } } } : {});
        // A retry would be visible: the client would re-POST immediately on a transient read error.
        (client as unknown as { terminalRetrySchedule: number[] }).terminalRetrySchedule = [0, 0];
        interruptStateAnswer = { status, httpStatus };
        const obs = observeCompletion(r, async () => undefined);
        await r.run.execute(r.claim);
        const flight = r.flight();
        const sequence = r.stateSequence();
        assert.equal(sequence.filter(s => s === status).length, 1, "the interrupted terminal was POSTed exactly once, never re-sent");
        assert.equal(sequence.filter(s => s === "completed" || s === "failed").length, 1, "no other terminal status reached the wire");
        assert.equal(r.wires(status === "completed" ? "failed" : "completed").length, 0, "no fallback or competing terminal");
        assert.equal(flight.terminalUnresolved?.refusal, "malformed_ack");
        assert.equal(flight.terminalResolved, false);
        assert.equal(r.outbox.hasUnjournaledSelection(r.claim.run_id, GEN), true, "the unjournaled selection is still held");
        assert.equal(obs.retireSites.includes("unjournaled_terminal_sent"), false, "no finalize retirement as sent");
        assert.equal(r.calls.settleAfterCompletion, 0);
        assert.equal(r.warnings().length, 1);
        assert.equal(r.warnings()[0]!["refusal"], "malformed_ack");
        assert.equal(r.warnings()[0]!["status"], status);
      });
    }
  }
});
