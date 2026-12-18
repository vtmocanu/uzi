import { afterEach, describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import type { Readable } from "node:stream";

import { RequestError, TerminalReportUnresolvedError } from "../src/client.js";
import { StubExecutor, type Executor, type ExecutorResult, type IterationParkOutcome, type RunContext } from "../src/executor.js";
import { Outbox, type RawWriteSeam } from "../src/outbox.js";
import { RetainedRecoveryStop, StaleClaimError, type RunnerOptions, type RunRunner } from "../src/runner.js";
import { TransientRecoveryError } from "../src/sdk-executor.js";
import type { QuiesceRunOutcome } from "../src/run-quiescence.js";
import type { Logger } from "../src/log.js";
import {
  BASE_ATTESTATION_HOLD_REASON, PHASE_SWITCH_HOLD_REASON, REPO_AGENT_SOURCE_HOLD_REASON,
  type ClaimResponse, type StateAck, type StateRequest,
} from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { FakeRecoveryClient, FakeRecoveryGit, makeRecoveryCoordinator } from "./codex-reap-fixture.js";
import { codexRig, commitInTree, drain, FakeCodexExecutor, installRecoveryRootCleanup } from "./runner-codex-sinks-fixture.js";
import { api, client, fakeGitlab, gitlabClaim, installHarness, runnerWith, simulateCommittedWork, worktreeDirFor } from "./runner-harness.js";

// Issue #5162: guard isolation. Each case injects the latch (`flight.terminalUnresolved`) with private access, as
// test/runner-terminal-journal.test.ts injects its flight state, so one guard is exercised without the classification
// that normally sets the latch. Each refusal case has a no-latch control where a wire, a send or a retirement is expected.

installHarness();
installRecoveryRootCleanup();

const GEN = 6;
const tmpRoots: string[] = [];
afterEach(async () => {
  mock.restoreAll();
  for (const r of tmpRoots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

const enospcTerminalWrite: RawWriteSeam = async (write, ctx) => {
  if (ctx.kind === "terminal") throw Object.assign(new Error("no space left on device"), { code: "ENOSPC" });
  await write();
};

const LATCH = { refusal: "not_applied" } as const;

interface Scene {
  run: RunRunner;
  outbox: Outbox;
  outboxRoot: string;
  claim: ClaimResponse;
  recoveryClient: FakeRecoveryClient;
}

async function scene(opts: { iid?: number; executor?: Executor; log?: Logger; runner?: Partial<RunnerOptions> } = {}): Promise<Scene> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-unjournaled-guards-"));
  tmpRoots.push(dir);
  const outboxRoot = path.join(dir, "outbox");
  const outbox = new Outbox({ root: outboxRoot, log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000, rawWrite: enospcTerminalWrite });
  await outbox.init();
  const recoveryClient = new FakeRecoveryClient();
  const recovery = makeRecoveryCoordinator(recoveryClient, new FakeRecoveryGit());
  tmpRoots.push(recovery.root);
  const claim = gitlabClaim(opts.iid ?? 9, { claim_generation: GEN });
  simulateCommittedWork();
  const executor = opts.executor ?? new StubExecutor(nullLogger());
  const run = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, opts.log ?? nullLogger(), {
    outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100, recovery: recovery.coord, ...opts.runner,
  });
  return { run, outbox, outboxRoot, claim, recoveryClient };
}

/** The flight fields journalAndSendTerminal and the finalize retirement read (the shape worker-completed-publication builds). */
function fakeFlight(s: Scene, latched: boolean) {
  return {
    iterationParkState: "none" as const,
    runId: s.claim.run_id, claimGeneration: GEN, inventoryGuarded: false, runKind: "issue",
    terminalResolved: false, completionSendAttempted: false,
    batcher: { currentSeq: () => 7 },
    runLog: nullLogger(), redactText: (text: string) => text, executor: {}, cancel: new AbortController(),
    reportState: async (_b: StateRequest): Promise<StateAck> => ({ applied: true, status: "failed" }),
    prepareTerminalInventory: async () => {},
    terminalUnresolved: latched ? { ...LATCH } : (undefined as { refusal: string; retainedAt?: string } | undefined),
  };
}

interface Privates {
  journalAndSendTerminal(f: unknown, phase: string, b: StateRequest, send: (b: StateRequest) => Promise<StateAck>, hook?: () => Promise<void>): Promise<unknown>;
  retireFinalizeRecord(f: unknown, site: string): Promise<void>;
  reportGenericFailure(c: ClaimResponse, f: unknown, e: unknown, o: { keepCustody: boolean }): Promise<void>;
  handlePermanentFailure(c: ClaimResponse, f: unknown, reason: string): Promise<void>;
}
const priv = (run: RunRunner): Privates => run as unknown as Privates;
const methods = (run: RunRunner): Record<string, (...a: unknown[]) => unknown> => run as unknown as Record<string, (...a: unknown[]) => unknown>;

const finalizeFile = (s: Scene): string => path.join(s.outboxRoot, s.claim.run_id, `finalize-${GEN}.json`);
const terminalFile = (s: Scene): string => path.join(s.outboxRoot, s.claim.run_id, `terminal-${GEN}.json`);
const failedBody: StateRequest = { status: "failed", failure_reason: "guard isolation" };

describe("the latch guards, each in isolation (issue #5162)", () => {
  it("7: the entry guard of journalAndSendTerminal throws and writes, hooks and sends nothing", async () => {
    const s = await scene();
    await s.outbox.journalFinalize(s.claim.run_id, GEN);
    const flight = fakeFlight(s, true);
    let sends = 0;
    let hooks = 0;
    await assert.rejects(
      priv(s.run).journalAndSendTerminal(flight, "running", failedBody, async () => { sends++; return { applied: true, status: "failed" }; },
        async () => { hooks++; }),
      TerminalReportUnresolvedError);
    assert.equal(sends, 0);
    assert.equal(hooks, 0, "no beforeResolve ran behind the latch");
    assert.equal(s.outbox.hasPendingTerminal(s.claim.run_id, GEN), false);
    assert.equal(s.outbox.hasUnjournaledSelection(s.claim.run_id, GEN), false, "no selection was recorded");
    assert.equal(fs.existsSync(terminalFile(s)), false, "no terminal file");
    assert.equal(flight.terminalResolved, false);
    assert.equal(fs.existsSync(finalizeFile(s)), true, "the finalize record is untouched");
  });

  it("7 (control): without the latch the same call installs the outcome and sends it", async () => {
    const s = await scene();
    const flight = fakeFlight(s, false);
    let sends = 0;
    await priv(s.run).journalAndSendTerminal(flight, "running", failedBody, async () => { sends++; return { applied: true, status: "failed" }; });
    assert.equal(sends, 1);
    assert.equal(flight.terminalResolved, true);
  });

  it("8: flight.reportState throws behind the latch and sends no wire", async () => {
    let seen: { latchedWire: number; controlWire: number } | undefined;
    let flight: { terminalUnresolved?: { refusal: string }; reportState(b: StateRequest): Promise<unknown> } | undefined;
    const s = await scene({
      executor: {
        run: async (ctx) => {
          const f = flight!;
          const before = api.stateWire.filter(x => x.runId === ctx.runId).length;
          f.terminalUnresolved = { ...LATCH };
          await assert.rejects(f.reportState({ status: "failed", failure_reason: "behind the latch" }), TerminalReportUnresolvedError);
          const latchedWire = api.stateWire.filter(x => x.runId === ctx.runId).length - before;
          f.terminalUnresolved = undefined;
          await f.reportState({ status: "running" });
          const controlWire = api.stateWire.filter(x => x.runId === ctx.runId).length - before - latchedWire;
          seen = { latchedWire, controlWire };
          return new StubExecutor(nullLogger()).run(ctx);
        },
      },
    });
    const register = methods(s.run)["registerEvidenceExecutor"]!.bind(s.run);
    mock.method(methods(s.run), "registerEvidenceExecutor", (f: unknown) => { flight ??= f as typeof flight; return register(f); });
    await s.run.execute(s.claim);
    assert.deepEqual(seen, { latchedWire: 0, controlWire: 1 }, "no wire behind the latch; the control report reaches the wire");
  });

  for (const latched of [true, false]) {
    // The client's dispatch guard would stop the wire of a latched report on its own, so the wire count cannot tell the
    // runner's own I1 check from the guard. The registration witness the report consumes before it is sent can.
    it(`8b: ${latched ? "a latched flight's running report throws before it consumes the registration witness" : "an unlatched running report consumes the registration witness (control)"}`, async () => {
      let seen: { epochAfter: unknown; wires: number } | undefined;
      let flight: { terminalUnresolved?: { refusal: string }; registrationEpoch?: number; reportState(b: StateRequest): Promise<unknown> } | undefined;
      const s = await scene({
        executor: {
          run: async (ctx) => {
            const f = flight!;
            const before = api.stateWire.filter(x => x.runId === ctx.runId).length;
            f.registrationEpoch = 7;
            if (latched) {
              f.terminalUnresolved = { ...LATCH };
              await assert.rejects(f.reportState({ status: "running" }), TerminalReportUnresolvedError);
            } else {
              await f.reportState({ status: "running" });
            }
            seen = { epochAfter: f.registrationEpoch, wires: api.stateWire.filter(x => x.runId === ctx.runId).length - before };
            f.terminalUnresolved = undefined;
            return new StubExecutor(nullLogger()).run(ctx);
          },
        },
      });
      const register = methods(s.run)["registerEvidenceExecutor"]!.bind(s.run);
      mock.method(methods(s.run), "registerEvidenceExecutor", (f: unknown) => { flight ??= f as typeof flight; return register(f); });
      await s.run.execute(s.claim);
      assert.deepEqual(seen, latched ? { epochAfter: 7, wires: 0 } : { epochAfter: undefined, wires: 1 },
        latched ? "no wire, and the registration witness is untouched" : "the witness rode the report and was consumed");
    });
  }

  for (const latchedDuring of [true, false]) {
    it(`9: an unjournaled send that ${latchedDuring ? "latches while it resolves keeps" : "leaves the flight unlatched retires"} the finalize record`, async () => {
      const s = await scene();
      api.setOwnershipStatus(s.claim.run_id, "completed", GEN, false);
      await s.outbox.journalFinalize(s.claim.run_id, GEN);
      const flight = fakeFlight(s, false);
      const outcome = priv(s.run).journalAndSendTerminal(flight, "running", failedBody, async () => {
        if (latchedDuring) flight.terminalUnresolved = { ...LATCH };
        return { applied: true, status: "failed" };
      });
      if (latchedDuring) {
        await assert.rejects(outcome, TerminalReportUnresolvedError, "the pre-latch guard stops the resolved latch");
        assert.equal(fs.existsSync(finalizeFile(s)), true, "the finalize record is kept");
        assert.equal(flight.terminalResolved, false, "the flight is never marked resolved behind a latch");
      } else {
        await outcome;
        assert.equal(fs.existsSync(finalizeFile(s)), false, "the finalize record is retired");
        assert.equal(flight.terminalResolved, true);
      }
    });
  }

  for (const latchedDuring of [true, false]) {
    it(`10: a latch that lands ${latchedDuring ? "during" : "after"} the recoveryInventoryPending wait ${latchedDuring ? "keeps" : "does not keep"} the finalize record`, async () => {
      const s = await scene();
      api.setOwnershipStatus(s.claim.run_id, "completed", GEN, false);
      await s.outbox.journalFinalize(s.claim.run_id, GEN);
      const flight = fakeFlight(s, false);
      const pending = methods(s.run)["recoveryInventoryPending"]!.bind(s.run);
      mock.method(methods(s.run), "recoveryInventoryPending", async (...a: unknown[]) => {
        const out = await pending(...a);
        if (latchedDuring) flight.terminalUnresolved = { ...LATCH };
        return out;
      });
      await priv(s.run).retireFinalizeRecord(flight, "guard_isolation");
      assert.equal(fs.existsSync(finalizeFile(s)), latchedDuring);
    });
  }

  it("13: reportGenericFailure behind the latch sends no failed and keeps the clone and custody", async () => {
    let seen: { wires: number; retained?: string; preserve?: boolean; keep?: boolean } | undefined;
    let flight: Record<string, unknown> | undefined;
    let scn: Scene | undefined;
    scn = await scene({
      executor: {
        run: async (ctx) => {
          const f = flight!;
          const before = api.stateWire.filter(x => x.runId === ctx.runId && x.body.status === "failed").length;
          f["terminalUnresolved"] = { ...LATCH };
          await priv(scn!.run).reportGenericFailure(scn!.claim, f, new Error("behind the latch"), { keepCustody: false });
          const latch = f["terminalUnresolved"] as { retainedAt?: string };
          seen = { wires: api.stateWire.filter(x => x.runId === ctx.runId && x.body.status === "failed").length - before,
            retained: latch.retainedAt, preserve: f["preserveRecoveryClone"] as boolean, keep: f["keepGuardedInventoryOpen"] as boolean };
          f["terminalUnresolved"] = undefined;
          return new StubExecutor(nullLogger()).run(ctx);
        },
      },
    });
    const register = methods(scn.run)["registerEvidenceExecutor"]!.bind(scn.run);
    mock.method(methods(scn.run), "registerEvidenceExecutor", (f: unknown) => { flight ??= f as typeof flight; return register(f); });
    await scn.run.execute(scn.claim);
    assert.deepEqual(seen, { wires: 0, retained: "generic_failure", preserve: true, keep: true });
  });

  it("14: handlePermanentFailure behind the latch sends nothing, aborts nothing and reserves no outcome", async () => {
    let seen: { wires: number; retained?: string; aborted: boolean; winner: unknown; terminalFile: boolean } | undefined;
    let flight: Record<string, unknown> | undefined;
    let scn: Scene | undefined;
    scn = await scene({
      executor: {
        run: async (ctx) => {
          const f = flight!;
          f["terminalUnresolved"] = { ...LATCH };
          await priv(scn!.run).handlePermanentFailure(scn!.claim, f, "message persistence failed permanently");
          const latch = f["terminalUnresolved"] as { retainedAt?: string };
          seen = {
            wires: api.stateWire.filter(x => x.runId === ctx.runId && x.body.status === "failed").length,
            retained: latch.retainedAt, aborted: (f["cancel"] as AbortController).signal.aborted, winner: f["terminalWinner"],
            terminalFile: fs.existsSync(terminalFile(scn!)),
          };
          f["terminalUnresolved"] = undefined;
          return new StubExecutor(nullLogger()).run(ctx);
        },
      },
    });
    const register = methods(scn.run)["registerEvidenceExecutor"]!.bind(scn.run);
    mock.method(methods(scn.run), "registerEvidenceExecutor", (f: unknown) => { flight ??= f as typeof flight; return register(f); });
    await scn.run.execute(scn.claim);
    assert.deepEqual(seen, { wires: 0, retained: "permanent_failure", aborted: false, winner: undefined, terminalFile: false });
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// Park, cancel and custody exits behind the latch (C6a, C6b, C6d, I3).
// ---------------------------------------------------------------------------------------------------------------------

/** The live flight, as these cases drive it through private access. */
interface LiveFlight {
  runId: string;
  claimGeneration: number;
  worktreePath: string;
  terminalUnresolved?: { refusal: string; retainedAt?: string };
  preserveRecoveryClone?: boolean;
  keepGuardedInventoryOpen?: boolean;
  iterationParkState?: string;
  parked?: boolean;
  iterationCancellationReport?: StateRequest;
  freshResume?: { claim: { id: string }; stage: "pre_receipt" | "receipted" | "abandoned" };
  reportState(body: StateRequest, signal?: AbortSignal, checked?: boolean | "semantic"): Promise<unknown>;
  steering: Record<string, (...a: unknown[]) => unknown>;
  batcher: { flush(...a: unknown[]): Promise<unknown> };
}

/** The first flight the run creates, captured at its evidence registration. */
function trackFlight(run: RunRunner): () => LiveFlight {
  let flight: LiveFlight | undefined;
  const register = methods(run)["registerEvidenceExecutor"]!.bind(run);
  mock.method(methods(run), "registerEvidenceExecutor", (f: unknown) => { flight ??= f as LiveFlight; return register(f); });
  return () => { assert.ok(flight, "the run created a flight"); return flight; };
}

const wiresOf = (runId: string, status: string): number => api.stateWire.filter(x => x.runId === runId && x.body.status === status).length;
const latch = (): { refusal: string } => ({ ...LATCH });

/** A run whose executor throws a transient recovery error, so the dispatch parks it (`recovery_wait`) through the real
 *  handleRecoveryExhausted. `atHandler` runs at the handler entry, on the live flight. */
async function parkFixture(opts: { log?: Logger; atHandler?: (flight: LiveFlight) => void } = {}): Promise<{
  s: Scene; flight: () => LiveFlight; handled: () => unknown; waits: () => number; runId: string;
}> {
  let flightOf!: () => LiveFlight;
  const s = await scene({
    ...(opts.log ? { log: opts.log } : {}),
    executor: { run: async () => { throw new TransientRecoveryError("transient fixture"); } },
    runner: { recoveryRetryMs: 1 },
  });
  flightOf = trackFlight(s.run);
  api.setOwnershipStatus(s.claim.run_id, "running", GEN);
  let handled: unknown = "unset";
  const handler = methods(s.run)["handleRecoveryExhausted"]!.bind(s.run);
  mock.method(methods(s.run), "handleRecoveryExhausted", async (...a: unknown[]) => {
    opts.atHandler?.(a[2] as LiveFlight);
    handled = await handler(...a);
    return handled;
  });
  const wait = methods(s.run)["waitRecoveryRetry"]!.bind(s.run);
  let waits = 0;
  mock.method(methods(s.run), "waitRecoveryRetry", (...a: unknown[]) => { waits++; return wait(...a); });
  return { s, flight: flightOf, handled: () => handled, waits: () => waits, runId: s.claim.run_id };
}

describe("the recovery park, cancel and custody exits behind the latch (issue #5162, C6, I3)", () => {
  it("11: a latch that lands while the park report waits retains at park_send and sends no recovery_wait", async () => {
    let armed = false;
    const p = await parkFixture({
      atHandler: flight => {
        const orig = flight.steering["awaitReceiptSettlement"]!.bind(flight.steering);
        flight.steering["awaitReceiptSettlement"] = async (...a: unknown[]) => {
          if (armed) { armed = false; flight.terminalUnresolved = latch(); }
          return orig(...a);
        };
        armed = true;
      },
    });
    await p.s.run.execute(p.s.claim);
    assert.equal(armed, false, "the latch landed inside the park report's receipt wait");
    assert.equal(p.handled(), false, "the park handler ended without parking");
    assert.equal(p.flight().terminalUnresolved?.retainedAt, "park_send");
    assert.equal(wiresOf(p.runId, "recovery_wait"), 0, "no recovery_wait wire");
    assert.equal(wiresOf(p.runId, "failed"), 0, "no failed wire");
    assert.equal(p.flight().preserveRecoveryClone, true);
    assert.equal(p.waits(), 0, "the park send was not retried");
    assert.equal(fs.existsSync(worktreeDirFor(9)), true, "the worktree is present");
  });

  it("11 (control): without the latch the park report is sent and the handler parks", async () => {
    const p = await parkFixture();
    await p.s.run.execute(p.s.claim);
    assert.equal(p.handled(), true);
    assert.equal(wiresOf(p.runId, "recovery_wait"), 1, "the park reached the wire");
    assert.equal(p.flight().terminalUnresolved, undefined);
  });

  for (const latched of [true, false]) {
    it(`12a: a park answered applied after ${latched ? "the latch lands settles no custody" : "no latch settles the generation (control)"}`, async () => {
      const p = await parkFixture();
      const held = api.holdStateAnswer(p.runId, b => b.status === "recovery_wait");
      const done = p.s.run.execute(p.s.claim);
      await held.entered;
      const client = p.s.recoveryClient;
      const before = { release: client.releaseCalls.length, reserve: client.reserveCalls.length, upload: client.uploadCalls.length };
      if (latched) p.flight().terminalUnresolved = latch();
      held.release("continue");
      await done;
      const after = { release: client.releaseCalls.length, reserve: client.reserveCalls.length, upload: client.uploadCalls.length };
      if (latched) {
        assert.equal(p.flight().terminalUnresolved?.retainedAt, "custody_settle");
        assert.deepEqual(after, before, "no custody release and no generation capture after the latch");
        assert.equal(p.flight().preserveRecoveryClone, true);
        assert.equal(fs.existsSync(worktreeDirFor(9)), true, "the worktree is present");
      } else {
        assert.ok(after.release + after.reserve + after.upload > before.release + before.reserve + before.upload,
          `the unlatched park settled the generation: ${JSON.stringify({ before, after })}`);
      }
    });
  }

  for (const latched of [true, false]) {
    it(`12b: a park answered with a terminal status ${latched ? "after the latch retains" : "without a latch releases (control)"} the source`, async () => {
      const p = await parkFixture();
      const reasons: string[] = [];
      const retain = methods(p.s.run)["retainStoppedSource"]!.bind(p.s.run);
      mock.method(methods(p.s.run), "retainStoppedSource", (...a: unknown[]) => { reasons.push(String(a[2])); return retain(...a); });
      const held = api.holdStateAnswer(p.runId, b => b.status === "recovery_wait");
      const done = p.s.run.execute(p.s.claim);
      await held.entered;
      if (latched) p.flight().terminalUnresolved = latch();
      held.release({ status: 200, body: JSON.stringify({ run: { id: p.runId, status: "failed" } }) });
      await done;
      const releases = reasons.filter(r => r === "recovery_park_ack_terminal");
      if (latched) {
        assert.deepEqual(releases, [], "retainStoppedSource is not called for the terminal park answer");
        assert.equal(p.flight().preserveRecoveryClone, true, "the clone stays kept");
        assert.equal(fs.existsSync(worktreeDirFor(9)), true, "the worktree is present");
      } else {
        assert.deepEqual(releases, ["recovery_park_ack_terminal"], "the unlatched exit asks for the coverage-based release");
      }
    });
  }

  it("15: the cancel arm behind the latch sends no failed report, retains at recovery_cancel and never retries", async () => {
    let inHandler = false;
    const p = await parkFixture({
      atHandler: flight => {
        inHandler = true;
        flight.steering["isCancelled"] = () => inHandler;
        flight.terminalUnresolved = latch();
      },
    });
    await p.s.run.execute(p.s.claim);
    assert.equal(p.handled(), false);
    const flight = p.flight();
    assert.equal(flight.terminalUnresolved?.retainedAt, "recovery_cancel");
    assert.equal(wiresOf(p.runId, "failed"), 0, "no failed wire behind the latch");
    assert.equal(wiresOf(p.runId, "recovery_wait"), 0, "no park wire either");
    assert.equal(p.waits(), 0, "the retry-wait seam was never entered");
    assert.equal(flight.preserveRecoveryClone, true);
  });

  it("15 (control): without the latch the same cancel arm reports the cancellation", async () => {
    let inHandler = false;
    const p = await parkFixture({
      atHandler: flight => {
        inHandler = true;
        flight.steering["isCancelled"] = () => inHandler;
      },
    });
    await p.s.run.execute(p.s.claim);
    assert.equal(p.handled(), false);
    assert.equal(wiresOf(p.runId, "failed"), 1, "the cancel report reached the wire");
    assert.equal(p.flight().terminalUnresolved, undefined);
  });
});

describe("C6d: a latched flight never consumes the deferred Codex terminal release (issue #5162)", () => {
  // `ineligible`: the unjournaled terminal was RESOLVED but fails the custody gate (a `failed` answered `completed`, a
  // stale claim), so the latch stays clear and `unjournaledCustodyIneligible` alone withholds the release.
  for (const mode of ["latched", "ineligible", "none"] as const) {
    const latched = mode !== "none";
    it(`16: ${mode === "latched" ? "a latch that lands during the held Codex disposal keeps the clone" : mode === "ineligible" ? "a custody-ineligible answer that lands during the held Codex disposal keeps the clone" : "a latch never set releases the covered clone (control)"}`, async () => {
      const rig = codexRig();
      const claim = gitlabClaim(285700 + (mode === "latched" ? 1 : mode === "ineligible" ? 2 : 0), { claim_generation: 3 });
      simulateCommittedWork();
      const entered = deferredPromise(), release = deferredPromise();
      let flight: { worktreePath: string; terminalUnresolved?: { refusal: string; retainedAt?: string }; unjournaledCustodyIneligible?: boolean;
        preserveRecoveryClone?: boolean } | undefined;
      const behavior: Executor["run"] = async ctx => {
        fs.writeFileSync(path.join(ctx.worktreePath, "TERMINAL.txt"), "captured bytes\n");
        api.overrideStateStatus(claim.run_id, "failed");
        throw new TransientRecoveryError("terminal release recovery");
      };
      const executor = new FakeCodexExecutor(rig.safety, behavior);
      const run = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, nullLogger(), { recoveryRetryMs: 1 });
      const retain = methods(run)["retainStoppedSource"]!.bind(run);
      const verdicts: unknown[] = [];
      mock.method(methods(run), "retainStoppedSource", async (...a: unknown[]) => {
        flight = a[0] as typeof flight;
        const verdict = await retain(...a);
        verdicts.push(verdict);
        return verdict;
      });
      const reserved = rig.registry.reserveLaunch("provider");
      assert.equal(reserved.kind, "reserved");
      if (reserved.kind === "reserved") rig.registry.registerRoot(reserved.reservation, {
        kind: "provider", reap: async () => ({ ok: true }),
        dispose: async () => { entered.resolve(); await release.promise; },
      });
      const done = run.execute(claim);
      await entered.promise;
      try {
        assert.ok(flight, "the handler supplied the flight at its release request");
        assert.deepEqual(verdicts, ["retained_local"], "the handler entry deferred the release (one call so far)");
        if (mode === "latched") flight.terminalUnresolved = latch();
        if (mode === "ineligible") flight.unjournaledCustodyIneligible = true;
      } finally { release.resolve(); }
      await done;
      assert.ok(flight);
      if (mode === "ineligible") assert.equal(flight.terminalUnresolved, undefined, "the ineligible answer never latches");
      if (latched) {
        assert.deepEqual(verdicts, ["retained_local"], "retainStoppedSource was not called again after the disposal");
        assert.equal(flight.preserveRecoveryClone, true);
        assert.equal(fs.existsSync(flight.worktreePath), true, "the clone is kept");
      } else {
        assert.deepEqual(verdicts, ["retained_local", "covered"], "the deferred release was consumed and covered the source");
        assert.equal(fs.existsSync(flight.worktreePath), false, "the covered clone is retired");
      }
    });
  }
});

function deferredPromise(): { promise: Promise<void>; resolve: () => void } {
  let resolve!: () => void;
  const promise = new Promise<void>(r => { resolve = r; });
  return { promise, resolve };
}

// ---------------------------------------------------------------------------------------------------------------------
// The seven park and hold dispatch sites (I1b, I1c): a latched flight dispatches no park or hold.
// ---------------------------------------------------------------------------------------------------------------------

const SITES = ["wall", "iteration", "pause", "completion", "phase", "base", "repo"] as const;
type Site = (typeof SITES)[number];

/** The client method each site calls, and the path it posts to. */
const CLIENT_METHOD: Record<Site, string> = {
  wall: "reportWallPark", iteration: "reportIterationPark", pause: "requestWorkerPause", completion: "requestCompletionHold",
  phase: "requestPhaseSwitchHold", base: "requestBaseAttestationHold", repo: "requestRepoAgentSourceHold",
};
const WIRE: Record<Site, RegExp> = {
  wall: /\/wall-park$/, iteration: /\/iteration-park$/, pause: /\/pause$/, completion: /\/completion\/hold$/,
  phase: /\/phase-switch-hold$/, base: /\/base-attestation-hold$/, repo: /\/repo-agent-source-hold$/,
};
const HOLD_REASON: Partial<Record<Site, string>> = { phase: PHASE_SWITCH_HOLD_REASON, base: BASE_ATTESTATION_HOLD_REASON, repo: REPO_AGENT_SOURCE_HOLD_REASON };
const SITE_CLAIM: Record<Site, Record<string, unknown>> = {
  wall: {}, iteration: { kind: "issue", config: { iteration_park_version: 1 } }, pause: { park_run_supported: true },
  completion: {}, base: {}, repo: {},
  phase: { plan_approved: true, plan_source: "seeded", plan_md: "# Seeded plan\n- do it", session_id: null },
};
const IMPLEMENT_HELD = {
  cause: "model_mismatch" as const, phase: "implement" as const,
  requested: { model: "sonnet", effort: "medium" }, observed: { model: "claude-opus-5-5", effort: "medium" },
};

/** Count the POSTs the client puts on the wire for `pattern`, below every runner and client seam. */
function wireCount(pattern: RegExp): () => number {
  let n = 0;
  const real = globalThis.fetch;
  mock.method(globalThis, "fetch", (input: Parameters<typeof fetch>[0], init?: RequestInit) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : (input as Request).url;
    if ((init?.method ?? "GET") === "POST" && pattern.test(new URL(url).pathname)) n++;
    return real(input, init);
  });
  return () => n;
}

/** Count the calls of a client method, passing each through to the real one. */
function callCount(method: string): () => number {
  let n = 0;
  const target = client as unknown as Record<string, (...a: unknown[]) => unknown>;
  const real = target[method]!.bind(client);
  mock.method(target, method, (...a: unknown[]) => { n++; return real(...a); });
  return () => n;
}

const latchFlight = (flight: LiveFlight): void => { flight.terminalUnresolved ??= latch(); };

interface SiteScene {
  run: RunRunner;
  claim: ClaimResponse;
  rec: ReturnType<typeof recordingLogger>;
  flight: () => LiveFlight;
  /** What the executor saw at the site: the call's outcome, the error it threw, and the ownership reads it spent. */
  seen: { outcome?: unknown; thrown?: unknown; ownershipReads?: number };
  waits: () => number;
}

/**
 * One real `execute(claim)` whose executor reaches `site` once. `latch` lands the latch at the last moment the
 * runner can still see it before the request: preset for the pause and the preflight holds, the batcher flush for
 * the wall park and the phase-switch hold, the capture-request settle for the iteration park and the completion hold.
 */
function siteScene(site: Site, opts: { latch: boolean; runner?: Partial<RunnerOptions> }): SiteScene {
  const rec = recordingLogger();
  const claim = gitlabClaim(51620 + SITES.indexOf(site), { claim_generation: 7, ...SITE_CLAIM[site] });
  const seen: SiteScene["seen"] = {};
  let flightRef: LiveFlight | undefined;
  const flight = (): LiveFlight => { assert.ok(flightRef, "the run created a flight"); return flightRef; };
  let flushArmed = false;
  const executor: Executor = {
    killAgentTree: () => { if (opts.latch && site === "phase") flushArmed = true; },
    run: async (ctx: RunContext): Promise<ExecutorResult> => {
      const f = flight();
      if (opts.latch && ["pause", "base", "repo"].includes(site)) latchFlight(f);
      if (opts.latch && site === "wall") flushArmed = true;
      if (site === "wall" || site === "phase") {
        const flush = f.batcher.flush.bind(f.batcher);
        f.batcher.flush = async (...a: unknown[]) => { if (flushArmed) latchFlight(f); return flush(...a); };
      }
      switch (site) {
        case "wall":
          commitInTree(ctx.worktreePath, "WORK.txt", "work before the wall\n");
          try { seen.outcome = await ctx.parkForWall!({ completedCount: 2, total: 3 }); } catch (e) { seen.thrown = e; throw e; }
          return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
        case "iteration": {
          commitInTree(ctx.worktreePath, "COMMITTED.txt", "committed iteration work\n");
          fs.writeFileSync(path.join(ctx.worktreePath, "DIRTY.txt"), "iteration work\n");
          const outcome = await ctx.parkForIteration!({ iterationCount: 10, maxIterations: 10 });
          seen.outcome = outcome;
          return { branch: ctx.branch, iterationParked: { outcome: outcome as IterationParkOutcome } };
        }
        case "pause":
          try { seen.outcome = await ctx.requestParkRun!({ completedCount: 1, total: 2 }); } catch (e) { seen.thrown = e; throw e; }
          return { branch: ctx.branch };
        case "completion": {
          commitInTree(ctx.worktreePath, "WORK.txt", "work before the hold\n");
          const held = await ctx.enterCompletionHold!("guard test", { allowDegradedCapture: true });
          seen.outcome = held;
          return held ? { branch: ctx.branch, completionHeld: { reason: "guard test" } } : { branch: ctx.branch };
        }
        case "phase":
          return { branch: ctx.branch, phaseSwitchHeld: IMPLEMENT_HELD };
        case "base":
        case "repo": {
          const before = api.ownershipRequests.length;
          const enter = methods(run)[site === "base" ? "enterBaseAttestationHold" : "enterRepoAgentSourceHold"]!;
          await enter.call(run, claim, f, site === "base" ? { message: "base not attested" } : { message: "source unavailable", commit: "abc" }, rec.logger);
          seen.ownershipReads = api.ownershipRequests.length - before;
          return { branch: ctx.branch, completionHeld: { reason: "preflight hold" } };
        }
      }
    },
  };
  const run = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, rec.logger, {
    checkpointIntervalMs: 0, recoveryRetryMs: 1, ...(site === "phase" ? { phaseSwitchHoldDeadlineMs: 3_000 } : {}), ...opts.runner,
  });
  const register = methods(run)["registerEvidenceExecutor"]!.bind(run);
  mock.method(methods(run), "registerEvidenceExecutor", (f: unknown) => { flightRef ??= f as LiveFlight; return register(f); });
  const settle = methods(run)["settleCaptureRequest"]!.bind(run);
  mock.method(methods(run), "settleCaptureRequest", async (...a: unknown[]) => {
    const out = await settle(...a);
    if (opts.latch && (site === "iteration" || site === "completion")) latchFlight(a[0] as LiveFlight);
    return out;
  });
  const wait = methods(run)["waitRecoveryRetry"]!.bind(run);
  let waits = 0;
  mock.method(methods(run), "waitRecoveryRetry", (...a: unknown[]) => { waits++; return wait(...a); });
  mock.method(client, "publishCheckpoint", async (_id: string, _tip: string, pack: Readable) => {
    await drain(pack);
    return { ok: true as const, body: { published: true, ref: "refs/uzi-checkpoints/site" } };
  });
  if (!opts.latch && site === "pause") api.parkRunGeneration = 99;
  if (!opts.latch && HOLD_REASON[site]) {
    // The api has no route for these holds: the 404 answers `unknown`, and the ownership read proves the hold.
    api.ownershipWire.set(claim.run_id, res => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ status: "paused", claim_generation: 7, claim_released: false, hold_reason: HOLD_REASON[site], cancellation_requested: false }));
    });
  }
  return { run, claim, rec, flight, seen, waits: () => waits };
}

const stateStatusesOf = (runId: string): string[] => api.states.filter(s => s.runId === runId).map(s => s.body.status!);
const hasLog = (rec: ReturnType<typeof recordingLogger>, text: string): boolean => JSON.stringify(rec.lines).includes(text);

describe("I1b: a latched flight dispatches no park or hold (issue #5162)", () => {
  it("19a: the wall park that latches during its batcher flush sends no wire and logs no uncertain response", async () => {
    const s = siteScene("wall", { latch: true });
    const wire = wireCount(WIRE.wall), calls = callCount("reportWallPark");
    await s.run.execute(s.claim);
    assert.ok(s.seen.thrown instanceof TerminalReportUnresolvedError, "the typed error reaches the executor");
    assert.equal(wire(), 0, "no wall-park wire");
    assert.equal(api.wallParkRequests.length, 0);
    assert.equal(calls(), 0, "the runner asked the client for nothing: the I1b check precedes the call");
    assert.equal(hasLog(s.rec, "wall park report response uncertain"), false, "never reconciled as an uncertain response");
    assert.equal(s.flight().terminalUnresolved?.retainedAt, "dispatch_entry");
    assert.deepEqual(stateStatusesOf(s.claim.run_id).filter(x => x === "failed"), []);
    assert.equal(fs.existsSync(worktreeDirFor(51620)), true, "the clone is retained");
  });

  it("19a (control): without the latch the wall park reaches the wire and parks", async () => {
    const s = siteScene("wall", { latch: false });
    await s.run.execute(s.claim);
    assert.equal(s.seen.outcome, "parked");
    assert.equal(api.wallParkRequests.length, 1);
  });

  it("19b: the iteration park that latches during its capture-request settle sends no wire and ends retained-stop", async () => {
    const s = siteScene("iteration", { latch: true });
    const wire = wireCount(WIRE.iteration), calls = callCount("reportIterationPark");
    await s.run.execute(s.claim);
    assert.equal(s.seen.outcome, "retained-stop");
    assert.equal(wire(), 0, "no iteration-park wire");
    assert.equal(api.iterationParkRequests.length, 0);
    assert.equal(calls(), 0, "the I1b check precedes the client call");
    assert.equal(s.flight().iterationParkState, "retained");
    assert.notEqual(s.flight().terminalUnresolved?.retainedAt, "dispatch_entry", "the sink ending keeps the dispatcher out");
    assert.equal(fs.existsSync(worktreeDirFor(51621)), true, "the clone is retained");
  });

  it("19b (control): without the latch the iteration park reaches the wire and parks", async () => {
    const s = siteScene("iteration", { latch: false });
    await s.run.execute(s.claim);
    assert.equal(s.seen.outcome, "parked");
    assert.equal(api.iterationParkRequests.length, 1);
  });

  it("19c: the pause behind a preset latch sends no wire and ends as a retained recovery stop", async () => {
    const s = siteScene("pause", { latch: true });
    api.parkRunGeneration = 7;
    const wire = wireCount(WIRE.pause), calls = callCount("requestWorkerPause");
    await s.run.execute(s.claim);
    assert.ok(s.seen.thrown instanceof RetainedRecoveryStop, `the pause ended as a retained stop, got ${String(s.seen.thrown)}`);
    assert.equal(wire(), 0, "no pause wire");
    assert.equal(api.workerPauseRequests.length, 0);
    assert.equal(calls(), 0, "the I1b check precedes the client call");
    assert.equal(fs.existsSync(worktreeDirFor(51622)), true, "the clone is retained");
  });

  it("19c (control): without the latch the pause request reaches the wire", async () => {
    const s = siteScene("pause", { latch: false });
    const wire = wireCount(WIRE.pause);
    await s.run.execute(s.claim);
    assert.equal(wire(), 1);
    assert.ok(s.seen.thrown instanceof StaleClaimError, "the fenced answer is the stale claim the fake models");
  });

  it("19d: the completion hold that latches during its capture-request settle sends no wire and ends unresolved", async () => {
    const s = siteScene("completion", { latch: true });
    const wire = wireCount(WIRE.completion), calls = callCount("requestCompletionHold");
    await s.run.execute(s.claim);
    assert.equal(s.seen.outcome, true, "the existing completion hold unresolved result");
    assert.equal(wire(), 0, "no completion/hold wire");
    assert.equal(api.completionHoldRequests.length, 0);
    assert.equal(calls(), 0, "the I1b check precedes the client call");
    assert.equal(s.flight().terminalUnresolved?.retainedAt, "hold_dispatch");
    assert.equal(hasLog(s.rec, "completion hold request ambiguous"), false, "not an ambiguous request");
    assert.equal(fs.existsSync(worktreeDirFor(51623)), true, "the clone is retained");
  });

  it("19d (control): without the latch the completion hold reaches the wire and holds", async () => {
    const s = siteScene("completion", { latch: false });
    await s.run.execute(s.claim);
    assert.equal(s.seen.outcome, true);
    assert.equal(api.completionHoldRequests.length, 1);
    assert.equal(s.flight().parked, true, "the confirmed hold parks the flight");
  });

  it("19e: the phase-switch hold that latches during its step-3 flush sends no wire and ends not confirmed", async () => {
    const s = siteScene("phase", { latch: true });
    const wire = wireCount(WIRE.phase), calls = callCount("requestPhaseSwitchHold");
    await s.run.execute(s.claim);
    assert.equal(wire(), 0, "no phase-switch-hold wire");
    assert.equal(calls(), 1, "the first post is not runner-gated; the client's dispatch guard refuses it");
    assert.equal(s.waits(), 0, "no backoff after the refusal");
    assert.equal(s.flight().terminalUnresolved?.retainedAt, "hold_dispatch");
    assert.equal(hasLog(s.rec, "phase switch hold not confirmed"), true, "the not-confirmed ending");
    assert.equal(hasLog(s.rec, "the run was cancelled while the hold was unconfirmed"), false, "never the cancel arm");
    assert.deepEqual(stateStatusesOf(s.claim.run_id).filter(x => x === "failed" || x === "cancelled"), [], "no cancel report");
    assert.equal(fs.existsSync(worktreeDirFor(51624)), true, "the clone is retained");
  });

  it("19e (control): without the latch the phase-switch hold reaches the wire and is held", async () => {
    const s = siteScene("phase", { latch: false });
    const wire = wireCount(WIRE.phase);
    await s.run.execute(s.claim);
    assert.equal(wire(), 1);
    assert.equal(s.flight().parked, true, "the ownership read proves the hold");
  });

  for (const latched of [true, false]) {
    // The hold's own cancel arm reports "run cancelled" through the generic terminal arm and releases the provisional
    // retention; a latched flight must never take it, whatever else the steering reports.
    it(`19e (cancelled): a phase-switch hold whose run is also cancelled ${latched ? "and latched takes the not-confirmed arm, never the cancel arm" : "without a latch takes the cancel arm (control)"}`, async () => {
      const s = siteScene("phase", { latch: latched });
      const enter = methods(s.run)["enterPhaseSwitchHold"]!.bind(s.run);
      mock.method(methods(s.run), "enterPhaseSwitchHold", (...a: unknown[]) => {
        (a[0] as LiveFlight).steering["isCancelled"] = () => true;
        return enter(...a);
      });
      const wire = wireCount(WIRE.phase);
      await s.run.execute(s.claim);
      const flight = s.flight();
      const runId = s.claim.run_id;
      assert.equal(wire(), 0, "the first post is skipped for a cancelled run and a latched flight sends none");
      const cancelArm = hasLog(s.rec, "the run was cancelled while the hold was unconfirmed");
      if (latched) {
        assert.equal(cancelArm, false, "never the cancel arm");
        assert.equal(hasLog(s.rec, "phase switch hold not confirmed"), true, "the not-confirmed ending");
        assert.equal(flight.terminalUnresolved?.retainedAt, "hold_dispatch", "the hold's own retention exit, not the later dispatch entry");
        assert.equal(wiresOf(runId, "failed"), 0, "no cancel report behind the latch");
        assert.equal(fs.existsSync(worktreeDirFor(51624)), true, "the clone is retained");
      } else {
        assert.equal(cancelArm, true, "the cancel arm");
        assert.equal(hasLog(s.rec, "phase switch hold not confirmed"), false);
        assert.equal(flight.terminalUnresolved, undefined);
        assert.equal(wiresOf(runId, "failed"), 1, "the generic terminal arm reports the cancellation");
      }
    });
  }

  for (const site of ["base", "repo"] as const) {
    it(`19f: the ${site === "base" ? "base-attestation" : "repo-agent-source"} hold behind a preset latch sends no wire, reads no ownership and waits for no backoff`, async () => {
      const s = siteScene(site, { latch: true });
      const wire = wireCount(WIRE[site]), calls = callCount(CLIENT_METHOD[site]);
      await s.run.execute(s.claim);
      assert.equal(wire(), 0, "no hold wire");
      assert.equal(calls(), 0, "the request closure answers unknown without a client call");
      assert.equal(s.seen.ownershipReads, 0, "no ownership read after the refusal");
      assert.equal(s.waits(), 0, "no backoff after the refusal");
      assert.equal(s.flight().terminalUnresolved?.retainedAt, "hold_dispatch");
      assert.equal(hasLog(s.rec, "preflight hold not confirmed"), true, "the not-confirmed ending");
      assert.equal(fs.existsSync(worktreeDirFor(51620 + SITES.indexOf(site))), true, "the clone is retained");
    });

    it(`19f (control): without the latch the ${site === "base" ? "base-attestation" : "repo-agent-source"} hold reaches the wire`, async () => {
      const s = siteScene(site, { latch: false });
      const wire = wireCount(WIRE[site]);
      await s.run.execute(s.claim);
      assert.equal(wire(), 1);
      assert.equal(s.flight().parked, true, "the ownership read proves the hold");
    });
  }
});

describe("I1c: the dispatch guard reaches the real dispatch (issue #5162)", () => {
  for (const latched of [true, false]) {
    it(`19g: a wall park answered with a strict-decode 400 after the latch ${latched ? "is not resent" : "is resent without the field (control)"}`, async () => {
      const s = siteScene("wall", { latch: false });
      const held = api.holdWallParkResponse();
      const done = s.run.execute(s.claim);
      await held.entered;
      if (latched) latchFlight(s.flight());
      held.release({ status: 400, body: JSON.stringify({ error: "invalid request body" }) });
      await done;
      if (latched) {
        assert.equal(api.wallParkRequests.length, 1, "exactly one wall-park wire: the strict-decode resend never left");
        assert.ok(s.seen.thrown instanceof TerminalReportUnresolvedError, "the typed error ends the park");
        assert.equal(s.flight().terminalUnresolved?.retainedAt, "dispatch_entry");
      } else {
        assert.equal(api.wallParkRequests.length, 2, "the fallback resent the park");
        assert.equal(s.seen.outcome, "parked");
      }
    });

    it(`19h: a failed report whose retry sleep ${latched ? "latches the flight is not retried" : "leaves it unlatched is retried (control)"}`, async () => {
      let flightOf!: () => LiveFlight;
      let sleeps = 0;
      let seen: { wires: number; thrown?: unknown } | undefined;
      const failedWires = (): number => api.stateWire.filter(x => x.body.status === "failed").length;
      const retryLogs: string[] = [];
      const clientLog = (client as unknown as { log: Logger }).log;
      const warn = clientLog.warn.bind(clientLog);
      mock.method(clientLog, "warn", (msg: string, ...rest: unknown[]) => { retryLogs.push(msg); return (warn as (...a: unknown[]) => void)(msg, ...rest); });
      const s = await scene({
        executor: {
          run: async () => {
            const f = flightOf();
            api.failStateNext(1);
            mock.method(client as unknown as Record<string, (...a: unknown[]) => unknown>, "sleep", async () => { sleeps++; if (latched) latchFlight(f); });
            const before = failedWires();
            let thrown: unknown;
            await f.reportState({ status: "failed", failure_reason: "retry sleep" }).catch((e: unknown) => { thrown = e; });
            seen = { wires: failedWires() - before, thrown };
            throw new Error("end of the retry-sleep fixture");
          },
        },
      });
      flightOf = trackFlight(s.run);
      await s.run.execute(s.claim);
      assert.ok(seen, "the executor reached the report");
      assert.equal(retryLogs.filter(m => m === "state report failed, retrying").length, 1, "one retry log: the one before the latching sleep");
      if (latched) {
        assert.equal(seen.wires, 1, "one wire: the retry never left");
        assert.ok(seen.thrown instanceof TerminalReportUnresolvedError, "the typed error ends the report");
        assert.equal(sleeps, 1, "no sleep after the refusal");
      } else {
        assert.equal(seen.wires, 2, "the retry was sent");
        assert.equal(seen.thrown, undefined);
        assert.equal(sleeps, 1);
      }
    });
  }
});

describe("19i: every park and hold site threads its dispatch guard to the client (issue #5162)", () => {
  /** What the client really answers to a guard refusal, per the client table: `unknown` for the iteration park and the
   *  holds that never throw, a status-0 transport failure for the pause, the typed error itself for the wall park
   *  and the completion hold. */
  const refusal = (site: Site, e: unknown): unknown => {
    if (site === "wall" || site === "completion") throw e;
    if (site === "pause") throw new RequestError("POST", "/pause", 0, "worker pause transport failed");
    if (site === "iteration") return { outcome: "unknown" };
    return { outcome: "unknown", detail: e instanceof Error ? e.message : String(e) };
  };
  const delivered: Record<Site, unknown> = {
    wall: { applied: true, status: "paused" }, iteration: { outcome: "parked" },
    pause: { applied: false, status: "running", staleClaim: true }, completion: { status: "paused" },
    phase: { outcome: "held", status: "paused" }, base: { outcome: "held", status: "paused" }, repo: { outcome: "held", status: "paused" },
  };

  for (const site of SITES) {
    for (const latched of [true, false]) {
      it(`19i: ${site} ${latched ? "latched between the runner check and the dispatch sends no transport call" : "unlatched reaches the transport (control)"}`, async () => {
        const s = siteScene(site, { latch: false });
        const guards: unknown[] = [];
        let transport = 0;
        mock.method(client as unknown as Record<string, (...a: unknown[]) => unknown>, CLIENT_METHOD[site], async (...a: unknown[]) => {
          const guard = (a.at(-1) as { dispatchGuard?: () => void } | undefined)?.dispatchGuard;
          guards.push(guard);
          // The deferred dispatch window: the latch lands after the runner's own check, before the transport.
          if (latched) latchFlight(s.flight());
          try { guard?.(); } catch (e) { return refusal(site, e); }
          transport++;
          return delivered[site];
        });
        await s.run.execute(s.claim);
        assert.equal(guards.length, 1, "the client was asked exactly once");
        assert.equal(typeof guards[0], "function", "the runner passed a dispatchGuard");
        const f = s.flight();
        if (!latched) {
          assert.equal(transport, 1, "unlatched, the transport is reached");
          if (site === "wall" || site === "iteration") assert.equal(s.seen.outcome, "parked");
          if (site === "pause") assert.ok(s.seen.thrown instanceof StaleClaimError);
          if (site === "completion") assert.equal(s.seen.outcome, true);
          if (site === "phase" || site === "base" || site === "repo" || site === "completion") assert.equal(f.parked, true);
          return;
        }
        assert.equal(transport, 0, "latched, no transport call");
        if (site === "wall") {
          assert.ok(s.seen.thrown instanceof TerminalReportUnresolvedError);
          assert.equal(f.terminalUnresolved?.retainedAt, "dispatch_entry");
        } else if (site === "iteration") {
          assert.equal(s.seen.outcome, "retained-stop");
          assert.equal(f.iterationParkState, "retained");
        } else if (site === "pause") {
          assert.ok(s.seen.thrown instanceof RetainedRecoveryStop);
        } else {
          assert.equal(f.terminalUnresolved?.retainedAt, "hold_dispatch");
        }
        assert.notEqual(f.parked, true, "no hold or park was confirmed");
      });
    }
  }
});

describe("19i (reportState): each client branch of flight.reportState threads its dispatch guard (issue #5162)", () => {
  type ReportBranch = {
    name: string;
    body: StateRequest;
    /** Marks the report on the flight as the branch needs it. */
    arm?: (flight: LiveFlight, body: StateRequest) => void;
    /** Recognises this branch's call among the client's other `reportState` calls. */
    matches: (body: StateRequest) => boolean;
    /** What the branch hands the client besides the guard, to prove the report took this branch. */
    marker: (options: Record<string, unknown>) => boolean;
  };
  const branches: ReportBranch[] = [
    {
      name: "retained handoff", body: { status: "running", require_no_switch_pending: true },
      matches: b => b.require_no_switch_pending === true,
      marker: o => o["iterationCancellation"] === undefined && o["registrationEpoch"] === undefined && o["checkpointPublication"] === undefined,
    },
    {
      name: "iteration cancellation", body: { status: "failed", failure_reason: "run cancelled" },
      arm: (flight, body) => { flight.iterationCancellationReport = body; },
      matches: b => b.status === "failed" && b.failure_reason === "run cancelled",
      marker: o => o["iterationCancellation"] === true,
    },
  ];

  for (const branch of branches) {
    for (const latched of [true, false]) {
      it(`19i: the ${branch.name} report ${latched ? "latched between the runner check and the dispatch sends no transport call" : "unlatched reaches the transport (control)"}`, async () => {
        let flightOf!: () => LiveFlight;
        const guards: unknown[] = [];
        const markers: boolean[] = [];
        let transport = 0;
        let thrown: unknown;
        let reported = false;
        const real = client.reportState.bind(client) as (...a: unknown[]) => Promise<unknown>;
        mock.method(client, "reportState", async (...a: unknown[]) => {
          const options = (a.at(-1) ?? {}) as Record<string, unknown> & { dispatchGuard?: () => void };
          if (!branch.matches(a[1] as StateRequest)) return real(...a);
          guards.push(options.dispatchGuard);
          markers.push(branch.marker(options));
          // The deferred dispatch window: the latch lands after the runner's own check, before the transport.
          if (latched) latchFlight(flightOf());
          options.dispatchGuard?.();
          transport++;
          return { applied: false, status: "running" };
        });
        const s = await scene({
          executor: {
            run: async (ctx) => {
              const f = flightOf();
              const body = { ...branch.body };
              branch.arm?.(f, body);
              try { await f.reportState(body); } catch (e) { thrown = e; }
              reported = true;
              f.iterationCancellationReport = undefined;
              f.terminalUnresolved = undefined;
              return new StubExecutor(nullLogger()).run(ctx);
            },
          },
        });
        flightOf = trackFlight(s.run);
        await s.run.execute(s.claim);
        assert.equal(reported, true, "the executor reached the report");
        assert.equal(guards.length, 1, "the client was asked exactly once");
        assert.equal(typeof guards[0], "function", "the runner passed a dispatchGuard");
        assert.deepEqual(markers, [true], "the report took the branch under test");
        if (latched) {
          assert.equal(transport, 0, "latched, no transport call");
          assert.ok(thrown instanceof TerminalReportUnresolvedError, `the typed error ends the report, got ${String(thrown)}`);
        } else {
          assert.equal(transport, 1, "unlatched, the transport is reached");
          assert.equal(thrown, undefined);
        }
      });
    }
  }
});

describe("dispatch_entry: the first latch check precedes every terminal-dispatch effect (issue #5162, C5)", () => {
  for (const latched of [true, false]) {
    // A flight that fails before the fresh-resume receipt abandons its transfer first (one POST), whatever else is
    // pending. A latched flight takes its retention exit before that, so no transfer is given back behind the latch.
    it(`C5: a failing flight at the fresh pre-receipt stage ${latched ? "latched abandons no transfer and retains at dispatch_entry" : "unlatched abandons its transfer (control)"}`, async () => {
      const abandons = mock.method(client, "abandonFreshResume", async () => undefined);
      let flightOf!: () => LiveFlight;
      const s = await scene({
        executor: {
          run: async () => {
            const f = flightOf();
            f.freshResume = { claim: { id: "fresh-5162" }, stage: "pre_receipt" };
            if (latched) f.terminalUnresolved = latch();
            throw new Error("executor failure at the pre-receipt stage");
          },
        },
      });
      flightOf = trackFlight(s.run);
      await s.run.execute(s.claim);
      const flight = flightOf();
      if (latched) {
        assert.equal(abandons.mock.callCount(), 0, "no abandon POST behind the latch");
        assert.equal(flight.freshResume?.stage, "pre_receipt", "the transfer was not touched");
        assert.equal(flight.terminalUnresolved?.retainedAt, "dispatch_entry");
        assert.equal(wiresOf(s.claim.run_id, "failed"), 0, "no failed report");
        assert.equal(flight.preserveRecoveryClone, true);
        assert.equal(fs.existsSync(worktreeDirFor(9)), true, "the clone is retained");
      } else {
        assert.equal(abandons.mock.callCount(), 1, "the unlatched flight gives its transfer back");
        assert.equal(flight.freshResume?.stage, "abandoned");
      }
    });
  }
});

// ---------------------------------------------------------------------------------------------------------------------
// inventory_prepare: the terminal inventory preparation of a latched flight (C5).
// ---------------------------------------------------------------------------------------------------------------------

/** The flight members the preparation reads and writes, through private access. */
interface PrepareFlight extends LiveFlight {
  terminalInventoryQuiesced: boolean;
  preserveSession?: boolean;
  prepareTerminalInventory(pending?: unknown): Promise<void>;
}

const QUIESCED: QuiesceRunOutcome = {
  process: { state: "quiescent", processes: [], killed: [], detail: "guard fixture positively quiescent" },
  docker: { state: "not_wired", removed: [], detail: "not wired" },
};

/** A step the test can hold: `pass` marks the step entered and waits for `release`. */
function stepGate(): { entered: Promise<void>; release: () => void; pass: () => Promise<void> } {
  const entered = deferredPromise();
  const released = deferredPromise();
  return { entered: entered.promise, release: released.resolve, pass: async () => { entered.resolve(); await released.promise; } };
}

type LatchAt = "entry" | "quiesce" | "transfer";

interface PrepareObservation {
  calls: { quiesce: number; transfer: number; settle: number };
  keep: boolean | undefined;
  preserve: boolean | undefined;
  quiesced: boolean;
  retainedAt: string | undefined;
  retentionLines: number;
}

/**
 * One real `execute(claim)` whose executor drives the flight's own `prepareTerminalInventory`, the call
 * `reportGenericFailure` makes before its own terminal install. The preparation's quiesce, transfer and guarded settle
 * are stubbed only while the call is armed (every other call passes through), and the step named by `latchAt` holds on
 * a gate while the latch lands, so the latch arrives while the preparation is awaiting, as the permanent-failure hook's
 * refused answer does. `latchAt` undefined is the no-latch control.
 */
async function prepareInventory(latchAt: LatchAt | undefined): Promise<PrepareObservation> {
  const rec = recordingLogger();
  const calls = { quiesce: 0, transfer: 0, settle: 0 };
  const gates = { quiesce: stepGate(), transfer: stepGate() };
  let armed = false;
  let flightOf!: () => LiveFlight;
  let observed: Omit<PrepareObservation, "retentionLines"> | undefined;
  // Set by the executor, read by the outer body: a throw inside the executor would be swallowed by the runner.
  let seamFailure: Error | undefined;
  const s = await scene({
    log: rec.logger,
    runner: { checkpointIntervalMs: 0 },
    executor: {
      run: async ctx => {
        const f = flightOf() as PrepareFlight;
        // A continuing switch generation: the terminal boundary closes the flag, so a close is observable.
        s.claim.inventory_guarded = true;
        f.keepGuardedInventoryOpen = true;
        if (latchAt === "entry") f.terminalUnresolved = latch();
        armed = true;
        const preparing = f.prepareTerminalInventory({ status: "failed", fail_origin: "agent_failure" });
        if (latchAt === "quiesce" || latchAt === "transfer") {
          const held = gates[latchAt];
          try {
            // A preparation that settles without entering the seam would leave `held.entered` pending forever.
            const won = await Promise.race([held.entered.then(() => "seam" as const), preparing.then(() => "prepared" as const, () => "prepared" as const)]);
            if (won === "seam") f.terminalUnresolved = latch();
            else seamFailure = new Error(`prepareTerminalInventory settled before the ${latchAt} seam`);
          } finally {
            held.release();
            await preparing.catch(() => undefined);
          }
        }
        await preparing;
        armed = false;
        observed = { calls: { ...calls }, keep: f.keepGuardedInventoryOpen, preserve: f.preserveRecoveryClone,
          quiesced: f.terminalInventoryQuiesced, retainedAt: f.terminalUnresolved?.retainedAt };
        // Hand the rest of the run back to an ordinary unlatched, unguarded flight.
        f.terminalUnresolved = undefined;
        f.keepGuardedInventoryOpen = false;
        f.preserveRecoveryClone = false;
        f.preserveSession = false;
        s.claim.inventory_guarded = false;
        return new StubExecutor(nullLogger()).run(ctx);
      },
    },
  });
  flightOf = trackFlight(s.run);
  const m = methods(s.run);
  const quiesce = m["quiesceRun"]!.bind(s.run);
  mock.method(m, "quiesceRun", async (...a: unknown[]) => {
    if (!armed || (a[2] as { site?: string }).site !== "terminal_retire") return quiesce(...a);
    calls.quiesce++;
    if (latchAt === "quiesce") await gates.quiesce.pass();
    return { outcome: QUIESCED, blocked: false };
  });
  const transfer = m["transferRestorePointToTrustedBare"]!.bind(s.run);
  mock.method(m, "transferRestorePointToTrustedBare", async (...a: unknown[]) => {
    if (!armed) return transfer(...a);
    calls.transfer++;
    if (latchAt === "transfer") await gates.transfer.pass();
    return "a".repeat(40);
  });
  const settle = m["settleGuardedInventory"]!.bind(s.run);
  mock.method(m, "settleGuardedInventory", async (...a: unknown[]) => {
    if (!armed) return settle(...a);
    calls.settle++;
    return undefined;
  });
  await s.run.execute(s.claim);
  assert.equal(seamFailure, undefined, seamFailure?.message);
  assert.ok(observed, "the executor ran the preparation");
  const retentionLines = (rec.lines as Array<Record<string, unknown>>)
    .filter(l => l["level"] === "info" && l["msg"] === "terminal report unresolved; retaining the clone and custody" && l["site"] === "inventory_prepare").length;
  return { ...observed, retentionLines };
}

describe("inventory_prepare: a latched flight's terminal inventory preparation keeps its guarded inventory open (issue #5162, C5)", () => {
  // The permanent-failure hook can latch a refused unjournaled terminal while reportGenericFailure's own preparation is
  // awaiting. Each check keeps the preparation from clearing keepGuardedInventoryOpen, transferring or freezing the
  // guarded inventory behind the latch.
  const EXPECTED: Record<LatchAt, { quiesce: number; transfer: number; quiesced: boolean }> = {
    entry: { quiesce: 0, transfer: 0, quiesced: false },
    quiesce: { quiesce: 1, transfer: 0, quiesced: false },
    transfer: { quiesce: 1, transfer: 1, quiesced: true },
  };
  const WHEN: Record<LatchAt, string> = {
    entry: "is set before the call",
    quiesce: "lands while the quiesce is held",
    transfer: "lands while the transfer is held",
  };
  for (const latchAt of ["entry", "quiesce", "transfer"] as const) {
    it(`inventory_prepare: a latch that ${WHEN[latchAt]} freezes no guarded inventory, keeps it open and retains at inventory_prepare`, async () => {
      const seen = await prepareInventory(latchAt);
      const want = EXPECTED[latchAt];
      assert.deepEqual(seen.calls, { quiesce: want.quiesce, transfer: want.transfer, settle: 0 }, "no step past the latch ran, and no guarded settle");
      assert.equal(seen.keep, true, "the guarded inventory stays open");
      assert.equal(seen.preserve, true, "the clone is preserved");
      assert.equal(seen.quiesced, want.quiesced, "the preparation was not marked quiesced behind the latch");
      assert.equal(seen.retainedAt, "inventory_prepare");
      assert.equal(seen.retentionLines, 1, "one info line names the inventory_prepare site");
    });
  }

  it("inventory_prepare: without the latch the preparation quiesces, transfers, freezes and closes the guarded inventory flag (control)", async () => {
    const seen = await prepareInventory(undefined);
    assert.deepEqual(seen.calls, { quiesce: 1, transfer: 1, settle: 1 }, "the unlatched preparation reached the guarded settle");
    assert.equal(seen.keep, false, "the terminal boundary closed the flag");
    assert.equal(seen.quiesced, true);
    assert.equal(seen.retainedAt, undefined);
    assert.equal(seen.retentionLines, 0, "no retention line without a latch");
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// custody_settle: the guarded settle of a flight whose latch lands after the preparation's own checks (C5).
// ---------------------------------------------------------------------------------------------------------------------

/**
 * The step of the real settleGuardedInventory a latch lands in. `undefined` is the no-latch control. `capture_bootstrap`
 * is the bootstrapRemediationRestrictions await inside the real captureFrozenInventory (it needs `realCapture`).
 */
type SettleLatchAt = "enumerate" | "default_branch" | "gate" | "freeze" | "capture_bootstrap";

interface SettleObservation {
  /** `capture` counts entries into captureFrozenInventory, whether it is a stub or the real method. */
  calls: { freeze: number; capture: number };
  /** The archive entry points the real captureFrozenInventory reaches; always zero while it is stubbed whole. */
  archive: { captureAndUpload: number; operateFrozenInventory: number };
  keep: boolean | undefined;
  preserve: boolean | undefined;
  retainedAt: string | undefined;
  retentionLines: number;
  heldDeferredCapture: string | undefined;
}

const FROZEN = { captureId: "cap-5162" };

/**
 * One real `execute(claim)` whose executor runs the flight's own `prepareTerminalInventory`, whose quiesce and transfer
 * are stubbed (armed calls only) so it reaches the REAL `settleGuardedInventory` and its `settleRemaining` body. Only the
 * settle's collaborators are touched: the owed-candidate enumeration, the default-branch lookup and the refusal gate hold
 * on a gate (then pass through to the real call), and `freezeInventory` and the archive capture are counted stubs. The
 * step named by `latchAt` holds while the latch lands, as the permanent-failure hook's refused answer does while
 * reportGenericFailure's preparation is awaiting. `latchAt` undefined is the no-latch control; `deferCapture` makes the
 * terminal held-eligible, so the settle freezes and remembers the record instead of capturing it. `realCapture` lets the
 * REAL captureFrozenInventory run on the frozen record (entries still counted) and stubs only the two archive entry points
 * it can reach, `recovery.captureAndUpload` and `recovery.operateFrozenInventory`, as counted stubs; the
 * `capture_bootstrap` step then holds the capture's OWN bootstrapRemediationRestrictions call (the settle's earlier call,
 * made before the freeze, passes through), so the latch lands inside the capture.
 */
async function settleInventory(
  latchAt: SettleLatchAt | undefined, opts: { deferCapture?: boolean; realCapture?: boolean } = {},
): Promise<SettleObservation> {
  assert.ok(latchAt !== "capture_bootstrap" || opts.realCapture === true, "capture_bootstrap needs the real capture");
  const rec = recordingLogger();
  const calls = { freeze: 0, capture: 0 };
  const archive = { captureAndUpload: 0, operateFrozenInventory: 0 };
  const gate = stepGate();
  let armed = false;
  let flightOf!: () => LiveFlight;
  let observed: Omit<SettleObservation, "retentionLines"> | undefined;
  // Set by the executor, read by the outer body: a throw inside the executor would be swallowed by the runner.
  let seamFailure: Error | undefined;
  const s = await scene({
    log: rec.logger,
    runner: { checkpointIntervalMs: 0 },
    executor: {
      run: async ctx => {
        const f = flightOf() as PrepareFlight & { heldDeferredCapture?: string; owedDefaultBranch?: string };
        // A continuing switch generation: the terminal boundary closes the flag, so a close is observable.
        s.claim.inventory_guarded = true;
        f.keepGuardedInventoryOpen = true;
        // The default-branch lookup only runs inside the settle when the claim names no default branch; the flight's
        // own memoized owed default branch keeps the earlier owed-context setup off that lookup.
        f.owedDefaultBranch = "main";
        s.claim.repo.default_branch = latchAt === "default_branch" ? "" : "main";
        armed = true;
        const preparing = f.prepareTerminalInventory();
        if (latchAt !== undefined) {
          try {
            // A preparation that settles without entering the seam would leave `gate.entered` pending forever.
            const won = await Promise.race([gate.entered.then(() => "seam" as const), preparing.then(() => "prepared" as const, () => "prepared" as const)]);
            if (won === "seam") f.terminalUnresolved = latch();
            else seamFailure = new Error(`prepareTerminalInventory settled before the ${latchAt} seam`);
          } finally {
            gate.release();
            await preparing.catch(() => undefined);
          }
        }
        await preparing;
        armed = false;
        observed = { calls: { ...calls }, archive: { ...archive }, keep: f.keepGuardedInventoryOpen, preserve: f.preserveRecoveryClone,
          retainedAt: f.terminalUnresolved?.retainedAt, heldDeferredCapture: f.heldDeferredCapture };
        // Hand the rest of the run back to an ordinary unlatched, unguarded flight.
        f.terminalUnresolved = undefined;
        f.keepGuardedInventoryOpen = false;
        f.preserveRecoveryClone = false;
        f.preserveSession = false;
        f.heldDeferredCapture = undefined;
        s.claim.inventory_guarded = false;
        return new StubExecutor(nullLogger()).run(ctx);
      },
    },
  });
  flightOf = trackFlight(s.run);
  const m = methods(s.run);
  const quiesce = m["quiesceRun"]!.bind(s.run);
  mock.method(m, "quiesceRun", async (...a: unknown[]) => {
    if (!armed || (a[2] as { site?: string }).site !== "terminal_retire") return quiesce(...a);
    return { outcome: QUIESCED, blocked: false };
  });
  const transfer = m["transferRestorePointToTrustedBare"]!.bind(s.run);
  mock.method(m, "transferRestorePointToTrustedBare", async (...a: unknown[]) => armed ? "a".repeat(40) : transfer(...a));
  if (opts.deferCapture === true) mock.method(m, "heldEligibleTerminal", () => true);
  // Hold the named step, then run the real collaborator.
  const holding = (target: Record<string, (...a: unknown[]) => unknown>, name: string, step: SettleLatchAt): void => {
    const real = target[name]!.bind(target);
    mock.method(target, name, async (...a: unknown[]) => {
      if (armed && latchAt === step) await gate.pass();
      return real(...a);
    });
  };
  const inner = s.run as unknown as { git: Record<string, (...a: unknown[]) => unknown>; recovery: Record<string, (...a: unknown[]) => unknown> };
  holding(inner.git, "enumerateOwedCandidates", "enumerate");
  holding(inner.git, "defaultBranchName", "default_branch");
  holding(m, "refusalGateInAuthority", "gate");
  mock.method(inner.recovery, "freezeInventory", async () => {
    calls.freeze++;
    if (latchAt === "freeze") await gate.pass();
    return FROZEN;
  });
  if (opts.realCapture === true) {
    const capture = m["captureFrozenInventory"]!.bind(s.run);
    mock.method(m, "captureFrozenInventory", (...a: unknown[]) => { calls.capture++; return capture(...a); });
    // The settle's own bootstrap (before the freeze) passes through; the one made inside the entered capture is held.
    const bootstrap = m["bootstrapRemediationRestrictions"]!.bind(s.run);
    mock.method(m, "bootstrapRemediationRestrictions", async (...a: unknown[]) => {
      if (armed && latchAt === "capture_bootstrap" && calls.freeze > 0 && calls.capture > 0) await gate.pass();
      return bootstrap(...a);
    });
    // A benign non-uploaded outcome: the capture tail only marks the clone preserved, with no cleanup or notice side effect.
    const outcome = (): unknown => ({ state: "needs_action", captureId: FROZEN.captureId, reason: "guard fixture" });
    mock.method(inner.recovery, "captureAndUpload", async () => { archive.captureAndUpload++; return outcome(); });
    mock.method(inner.recovery, "operateFrozenInventory", async () => { archive.operateFrozenInventory++; return outcome(); });
  } else mock.method(m, "captureFrozenInventory", async () => { calls.capture++; });
  await s.run.execute(s.claim);
  assert.equal(seamFailure, undefined, seamFailure?.message);
  assert.ok(observed, "the executor ran the preparation");
  const retentionLines = (rec.lines as Array<Record<string, unknown>>)
    .filter(l => l["level"] === "info" && l["msg"] === "terminal report unresolved; retaining the clone and custody" && l["site"] === "custody_settle").length;
  return { ...observed, retentionLines };
}

describe("custody_settle: a latch that lands inside the guarded settle freezes and captures nothing (issue #5162, C5)", () => {
  // The preparation's own checks (entry, after the quiesce, after the transfer) end before the guarded settle. In code order
  // the settle awaits the owed-candidate enumeration, the exact-generation recovery inspection, the committed tracking
  // ownership read, the refusal gate and the default-branch lookup before its freeze, so a refusal that lands in that window
  // is caught by the check just before the freeze; one that lands during the freeze itself is caught by the check just
  // before the capture; one that lands while the real capture awaits its own remediation-restriction bootstrap is caught by
  // the check inside the capture, before its archive upload or frozen-inventory operation.
  const HELD: Record<"enumerate" | "default_branch" | "gate", string> = {
    enumerate: "owed-candidate enumeration",
    default_branch: "default-branch lookup",
    gate: "refusal gate",
  };
  for (const latchAt of ["enumerate", "default_branch", "gate"] as const) {
    it(`custody_settle (freeze): a latch that lands while the ${HELD[latchAt]} is held never freezes or captures, keeps the guarded inventory open and retains at custody_settle`, async () => {
      const seen = await settleInventory(latchAt);
      assert.deepEqual(seen.calls, { freeze: 0, capture: 0 }, "neither the freeze nor the capture ran behind the latch");
      assert.equal(seen.keep, true, "the guarded inventory stays open");
      assert.equal(seen.preserve, true, "the clone is preserved");
      assert.equal(seen.retainedAt, "custody_settle");
      assert.equal(seen.retentionLines, 1, "one info line names the custody_settle site");
    });
  }

  it("custody_settle (freeze): a latch that lands while freezeInventory is held leaves the frozen record uncaptured, keeps the guarded inventory open and retains at custody_settle", async () => {
    const seen = await settleInventory("freeze");
    assert.deepEqual(seen.calls, { freeze: 1, capture: 0 }, "the freeze was already in flight; the capture never ran");
    assert.equal(seen.keep, true, "the guarded inventory stays open");
    assert.equal(seen.preserve, true, "the clone is preserved");
    assert.equal(seen.retainedAt, "custody_settle");
    assert.equal(seen.retentionLines, 1, "one info line names the custody_settle site");
  });

  it("custody_settle (freeze): a latch that lands while freezeInventory is held does not remember the frozen record for a deferred capture", async () => {
    const seen = await settleInventory("freeze", { deferCapture: true });
    assert.deepEqual(seen.calls, { freeze: 1, capture: 0 });
    assert.equal(seen.heldDeferredCapture, undefined, "the record is not remembered for the held-publication capture");
    assert.equal(seen.keep, true);
    assert.equal(seen.preserve, true);
    assert.equal(seen.retainedAt, "custody_settle");
  });

  it("custody_settle (capture): a latch that lands while the capture's own bootstrapRemediationRestrictions is held never reaches the archive upload or the frozen-inventory operation, keeps the guarded inventory open and retains at custody_settle", async () => {
    const seen = await settleInventory("capture_bootstrap", { realCapture: true });
    assert.deepEqual(seen.calls, { freeze: 1, capture: 1 }, "the freeze ran and the real capture was entered, then stopped inside it");
    assert.deepEqual(seen.archive, { captureAndUpload: 0, operateFrozenInventory: 0 }, "neither archive entry point ran behind the latch");
    assert.equal(seen.keep, true, "the guarded inventory stays open");
    assert.equal(seen.preserve, true, "the clone is preserved");
    assert.equal(seen.retainedAt, "custody_settle");
    assert.equal(seen.retentionLines, 1, "one info line names the custody_settle site");
  });

  it("custody_settle (capture): without the latch the real capture reaches the archive upload once and leaves the guarded inventory flag closed (control)", async () => {
    const seen = await settleInventory(undefined, { realCapture: true });
    assert.deepEqual(seen.calls, { freeze: 1, capture: 1 }, "the unlatched settle reached the freeze and entered the capture");
    assert.equal(seen.archive.captureAndUpload + seen.archive.operateFrozenInventory, 1, "exactly one archive entry point ran");
    assert.equal(seen.keep, false, "the terminal boundary closed the flag");
    assert.equal(seen.retainedAt, undefined);
    assert.equal(seen.retentionLines, 0, "no retention line without a latch");
  });

  it("custody_settle (freeze): without the latch the settle freezes, captures and leaves the guarded inventory flag closed (control)", async () => {
    const seen = await settleInventory(undefined);
    assert.deepEqual(seen.calls, { freeze: 1, capture: 1 }, "the unlatched settle reached the freeze and the capture");
    assert.equal(seen.keep, false, "the terminal boundary closed the flag");
    assert.equal(seen.retainedAt, undefined);
    assert.equal(seen.retentionLines, 0, "no retention line without a latch");
  });

  it("custody_settle (freeze): without the latch a held-eligible terminal freezes and remembers the record for the deferred capture (control)", async () => {
    const seen = await settleInventory(undefined, { deferCapture: true });
    assert.deepEqual(seen.calls, { freeze: 1, capture: 0 }, "the capture is deferred, not run");
    assert.equal(seen.heldDeferredCapture, FROZEN.captureId, "the frozen record is remembered for the held-publication capture");
    assert.equal(seen.retainedAt, undefined);
  });
});

// ---------------------------------------------------------------------------------------------------------------------
// custody_settle: the non-guarded settle re-checks the latch right before the archive capture (issue #5162).
// ---------------------------------------------------------------------------------------------------------------------

/**
 * One real `execute(claim)` whose executor calls the flight's own `settleRecoveryGeneration` on a claim that is not
 * inventory-guarded, so it takes the transfer, pin, bootstrap and `recovery.captureAndUpload` branch. The transfer and pin
 * are stubbed (armed calls only) and the bootstrap holds on a gate, the latest await before the capture, while the latch
 * lands (`latched`), or not (the control). The gate is released in `finally`.
 */
async function settleNonGuarded(latched: boolean): Promise<{ uploads: number; preserve: boolean | undefined; retainedAt: string | undefined }> {
  const gate = stepGate();
  let armed = false;
  let uploads = 0;
  let flightOf!: () => LiveFlight;
  let observed: { uploads: number; preserve: boolean | undefined; retainedAt: string | undefined } | undefined;
  const s = await scene({
    executor: {
      run: async ctx => {
        const f = flightOf() as LiveFlight & { barePath?: string };
        f.barePath = "/guard-fixture/bare.git";
        s.claim.inventory_guarded = false;
        s.claim.repo.default_branch = "main";
        armed = true;
        const settling = (methods(s.run)["settleRecoveryGeneration"]!.call(s.run, s.claim, f, nullLogger()) as Promise<void>);
        try {
          const outcome = await Promise.race([gate.entered.then(() => "seam" as const), settling.then(() => "settled" as const)]);
          if (latched && outcome === "seam") f.terminalUnresolved = latch();
        } finally { gate.release(); }
        await settling;
        armed = false;
        observed = { uploads, preserve: f.preserveRecoveryClone, retainedAt: f.terminalUnresolved?.retainedAt };
        f.terminalUnresolved = undefined;
        f.preserveRecoveryClone = false;
        f.keepGuardedInventoryOpen = false;
        return new StubExecutor(nullLogger()).run(ctx);
      },
    },
  });
  flightOf = trackFlight(s.run);
  const m = methods(s.run);
  mock.method(m, "transferRestorePointToTrustedBare", async () => "a".repeat(40));
  mock.method(m, "pinRecoveryGeneration", async () => ({ sourceSha: "a".repeat(40), runId: s.claim.run_id }));
  const bootstrap = m["bootstrapRemediationRestrictions"]!.bind(s.run);
  mock.method(m, "bootstrapRemediationRestrictions", async (...a: unknown[]) => {
    if (armed) await gate.pass();
    return bootstrap(...a);
  });
  const inner = s.run as unknown as { recovery: Record<string, (...a: unknown[]) => unknown> };
  mock.method(inner.recovery, "captureAndUpload", async () => { uploads++; return { state: "needs_action", reason: "guard fixture" }; });
  await s.run.execute(s.claim);
  assert.ok(observed, "the executor reached the settle and the bootstrap seam was entered (a skipped seam is a failure)");
  return observed;
}

describe("custody_settle (non-guarded): a latch that lands before the capture uploads nothing (issue #5162)", () => {
  it("a latch that lands while bootstrapRemediationRestrictions is held never reaches captureAndUpload, preserves the clone and retains at custody_settle", async () => {
    const seen = await settleNonGuarded(true);
    assert.equal(seen.uploads, 0, "no capture or upload behind the latch");
    assert.equal(seen.preserve, true, "the clone is preserved");
    assert.equal(seen.retainedAt, "custody_settle");
  });

  it("without the latch the same settle reaches captureAndUpload once (control)", async () => {
    const seen = await settleNonGuarded(false);
    assert.equal(seen.uploads, 1, "the unlatched settle captures");
    assert.equal(seen.retainedAt, undefined);
  });
});

describe("19i (gate state): the checked and semantic gate reports thread the dispatch guard through the real reportState closure (issue #5162)", () => {
  const lanes = [
    { name: "checked", flag: true as const, method: "reportPlanCrossCheckGateState" },
    { name: "semantic", flag: "semantic" as const, method: "reportSemanticPlanGateState" },
  ];
  for (const lane of lanes) {
    for (const latched of [true, false]) {
      it(`19i: the ${lane.name} gate report ${latched ? "latched between the runner check and the dispatch sends no transport call" : "unlatched reaches the transport (control)"}`, async () => {
        let flightOf!: () => LiveFlight;
        const guards: unknown[] = [];
        let transport = 0;
        let thrown: unknown;
        let reported = false;
        mock.method(client as unknown as Record<string, (...a: unknown[]) => unknown>, lane.method, async (...a: unknown[]) => {
          const opts = (a[3] ?? {}) as { dispatchGuard?: () => void };
          guards.push(opts.dispatchGuard);
          // The deferred dispatch window: the latch lands after the runner's own check, before the transport.
          if (latched) latchFlight(flightOf());
          opts.dispatchGuard?.();
          transport++;
          return { applied: false, status: "running" };
        });
        const s = await scene({
          executor: {
            run: async (ctx) => {
              const f = flightOf();
              try { await f.reportState({ status: "running", claim_generation: GEN } as StateRequest, undefined, lane.flag); } catch (e) { thrown = e; }
              reported = true;
              f.terminalUnresolved = undefined;
              return new StubExecutor(nullLogger()).run(ctx);
            },
          },
        });
        flightOf = trackFlight(s.run);
        await s.run.execute(s.claim);
        assert.equal(reported, true, "the executor reached the report");
        assert.equal(guards.length, 1, "the client was asked exactly once");
        assert.equal(typeof guards[0], "function", "the runner passed a dispatchGuard");
        if (latched) {
          assert.equal(transport, 0, "latched, no transport call");
          assert.ok(thrown instanceof TerminalReportUnresolvedError, `the typed error ends the report, got ${String(thrown)}`);
        } else {
          assert.equal(transport, 1, "unlatched, the transport is reached");
          assert.equal(thrown, undefined);
        }
      });
    }
  }
});

describe("terminal_withheld: a withheld flight with no clone still gets its attributed process reap (issue #5162)", () => {
  async function sitesFor(withheld: boolean): Promise<string[]> {
    let flightOf!: () => LiveFlight;
    const s = await scene({
      executor: {
        run: async ctx => {
          const f = flightOf() as unknown as Omit<LiveFlight, "worktreePath"> & { worktreePath?: string };
          // A flight that never seeded a clone (or whose clone path is gone) but is withheld.
          if (withheld) f.terminalUnresolved = latch();
          f.worktreePath = undefined;
          return new StubExecutor(nullLogger()).run(ctx);
        },
      },
    });
    flightOf = trackFlight(s.run);
    const sites: string[] = [];
    const m = methods(s.run);
    const quiesce = m["quiesceRun"]!.bind(s.run);
    mock.method(m, "quiesceRun", async (...a: unknown[]) => {
      sites.push((a[2] as { site: string }).site);
      return quiesce(...a);
    });
    await s.run.execute(s.claim);
    return sites;
  }

  it("a withheld flight without a worktreePath runs the terminal_withheld quiesce", async () => {
    assert.ok((await sitesFor(true)).includes("terminal_withheld"));
  });

  it("(control) an unwithheld flight without a worktreePath runs no terminal_withheld quiesce", async () => {
    assert.equal((await sitesFor(false)).includes("terminal_withheld"), false);
  });
});
