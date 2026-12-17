import { afterEach, describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import { TerminalReportUnresolvedError } from "../src/client.js";
import { StubExecutor, type Executor } from "../src/executor.js";
import { Outbox, type RawWriteSeam } from "../src/outbox.js";
import type { RunRunner } from "../src/runner.js";
import type { ClaimResponse, StateAck, StateRequest } from "../src/protocol.js";
import { nullLogger } from "./helpers.js";
import { FakeRecoveryClient, FakeRecoveryGit, makeRecoveryCoordinator } from "./codex-reap-fixture.js";
import { api, fakeGitlab, gitlabClaim, installHarness, runnerWith, simulateCommittedWork } from "./runner-harness.js";

// Issue #5162: guard isolation. Each case injects the latch (`flight.terminalUnresolved`) with private access, as
// test/runner-terminal-journal.test.ts injects its flight state, so one guard is exercised without the classification
// that normally sets the latch. Each refusal case has a no-latch control where a wire, a send or a retirement is expected.

installHarness();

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
}

async function scene(opts: { iid?: number; executor?: Executor } = {}): Promise<Scene> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-unjournaled-guards-"));
  tmpRoots.push(dir);
  const outboxRoot = path.join(dir, "outbox");
  const outbox = new Outbox({ root: outboxRoot, log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000, rawWrite: enospcTerminalWrite });
  await outbox.init();
  const recovery = makeRecoveryCoordinator(new FakeRecoveryClient(), new FakeRecoveryGit());
  tmpRoots.push(recovery.root);
  const claim = gitlabClaim(opts.iid ?? 9, { claim_generation: GEN });
  simulateCommittedWork();
  const executor = opts.executor ?? new StubExecutor(nullLogger());
  const run = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, nullLogger(), {
    outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100, recovery: recovery.coord,
  });
  return { run, outbox, outboxRoot, claim };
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
