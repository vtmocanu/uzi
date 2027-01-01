import { NO_SCAN_NEEDLES } from "./run-env-test-support.js";
import { CredentialSwitchSignal, SteeringChannel } from "../src/steering.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
import { AsyncLocalStorage } from "node:async_hooks";
import { Readable } from "node:stream";
import { makeScratchRoot } from "./fixture-repo.js";
import { it, type TestContext } from "node:test";
import { performance } from "node:perf_hooks";
import { startHeldRouteEmulator, EMULATED_PUBLICATION_ID, type HeldRouteEmulator } from "./held-route-emulator.js";
import type { ProcessQuiescence, QuiesceRunRequest, QuiesceRunOutcome } from "../src/run-quiescence.js";
import { RunRunner } from "../src/runner.js";
import { prepareFrozenHeld, type HeldGit } from "../src/frozen-held.js";
import { RequestError, type WorkerClient } from "../src/client.js";
import type { RecoveryExactHold, RecoveryFinalDisposition, RecoveryReserveRequest } from "../src/protocol.js";
import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { RecoveryCoordinator, canonicalJson, type FrozenOperationOptions, type InventorySourceBoundaryContext, type InventorySourceDiagnostic, type RecoveryArchiveClient, type RecoveryRecord, type RecoveryCoordinatorOptions, type RecoveryBundleProducer } from "../src/recovery.js";
import { createHash, createHmac, randomUUID } from "node:crypto";
import { GitCache, RecoveryBundleTooLargeError, type OwedCandidate, type PositiveOwedCandidateContext } from "../src/git.js";
import { nullLogger, passthroughInventorySection, testGitCacheOptions } from "./helpers.js";
import { buildRecoveryLiveTiming } from "../src/main.js";
import { Worker } from "../src/worker.js";
import type { Config } from "../src/config.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { ReviewRunner } from "../src/review-runner.js";
import { mkSweepOutbox } from "./worker-sweep-rig.js";

const H = "a".repeat(40);
const H2 = "b".repeat(40);

it("retained owner attention paces FINAL retries without repeated reason writes", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    const coordinator = f.make();
    const warnings: string[] = [];
    f.log.warn = message => { warnings.push(message); };
    f.state.finalError = new RequestError("POST", "/release", 403, JSON.stringify({ reason: "not_authorized" }));
    f.client.reconcileRecoveryCapture = async (run, id, request) => ({
      run_id: run, capture_id: id, generation: request.generation,
      outcome: "retained", reason: "capture_failure_requires_attention",
    });
    let writes = 0;
    const write = coordinator["writeRecordUnlocked"].bind(coordinator);
    Object.assign(coordinator, { writeRecordUnlocked: async (...args: Parameters<typeof write>) => {
      writes++; return write(...args);
    } });
    const initialFinals = f.finals.length;
    await coordinator.resumePending(undefined, [before]);
    const first = (await coordinator.inspect(before.runId))[0]!;
    assert.equal(first.reason, "capture_failure_requires_attention");
    const firstWrites = writes;
    await coordinator.resumePending(undefined, [first]);
    assert.equal(f.finals.length, initialFinals + 1, "same-clock pass must respect per-record backoff");
    assert.equal(writes, firstWrites);
    f.state.now += 60_000;
    await coordinator.resumePending(undefined, [first]);
    assert.equal(f.finals.length, initialFinals + 2, "due retry stays eligible");
    assert.equal(writes, firstWrites, "stable owner reason must not flip to refusal and back");
    assert.equal(warnings.filter(message => message === "recovery: inventory requires owner attention").length, 1);
    const after = (await coordinator.inspect(before.runId))[0]!;
    assert.equal(after.reason, first.reason);
    assert.deepEqual(after.finalRequest, before.finalRequest);
    assert.equal(after.finalAcknowledged, undefined);
    assert.equal(f.state.pinDeletes, 0);
  } finally { await f.close(); }
});

for (const [status, reason] of [[401, "hold_not_original_worker"],
  [403, "capture_failure_requires_attention"], [409, "capture_manifest_integrity_mismatch"]] as const) {
  it(`FINAL refusal ${status} preserves the reconciliation owner-attention reason`, async () => {
    const { f, before } = await pendingReceiptFixture();
    try {
      const warnings: Array<{ message: string; fields?: Record<string, unknown> }> = [];
      f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
      f.state.finalError = new RequestError("POST", "/release", status, JSON.stringify({ reason: "not_authorized" }));
      f.client.reconcileRecoveryCapture = async (run, id, request) => ({
        run_id: run, capture_id: id, generation: request.generation, outcome: "retained", reason,
      });
      const bundle = await fs.readFile(before.bundlePath!);
      await f.make().resumePending(undefined, [before]);
      const after = (await f.coordinator.inspect(before.runId))[0]!;
      assert.equal(after.reason, reason);
      assert.ok(warnings.some(warning => warning.message === "recovery: inventory requires owner attention" &&
        warning.fields?.reason === reason));
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(after.finalAcknowledged, undefined);
      assert.deepEqual(await fs.readFile(before.bundlePath!), bundle);
      assert.equal(f.state.pinDeletes, 0);
      assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

for (const gate of ["inactive", "feature", "coverage"] as const) {
  it(`advisory saved FINAL local ${gate} void preserves reason and immediate eligibility`, async () => {
    const { f, before } = await pendingReceiptFixture();
    try {
      const coordinator = f.make(true);
      if (gate === "inactive") f.state.status = "running";
      if (gate === "feature") f.state.feature = false;
      if (gate === "coverage") f.state.cloneReadable = false;
      const initial = f.finals.length;
      await coordinator.resumePending(undefined, [before]);
      const retained = (await coordinator.inspect(before.runId))[0]!;
      assert.deepEqual(retained, before, "local void must not rewrite the saved FINAL");
      assert.equal(f.finals.length, initial, "local gate must not send FINAL");
      assert.equal(coordinator["finalRetry"].size, 0, "local void must not create a retry delay");
      f.state.status = "failed"; f.state.feature = true; f.state.cloneReadable = true;
      await coordinator.resumePending(undefined, [retained]);
      assert.equal(f.finals.length, initial + 1, "gate clearing permits recovery at the same clock time");
      assert.equal((await coordinator.inspect(before.runId))[0]!.finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

it("advisory due FINAL retry local gate does not advance an existing delay", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    const coordinator = f.make();
    f.state.finalError = new RequestError("POST", "/release", 403, JSON.stringify({ reason: "not_authorized" }));
    await coordinator.resumePending(undefined, [before]);
    const retry = structuredClone(coordinator["finalRetry"].get(before.captureId));
    assert.ok(retry);
    const retained = (await coordinator.inspect(before.runId))[0]!;
    f.state.now = retry.nextAt;
    f.state.status = "running";
    await coordinator.resumePending(undefined, [retained]);
    assert.deepEqual(coordinator["finalRetry"].get(before.captureId), retry);
    assert.deepEqual((await coordinator.inspect(before.runId))[0], retained);
    assert.equal(f.finals.length, 2);
    f.state.status = "failed"; f.state.finalError = undefined;
    await coordinator.resumePending(undefined, [retained]);
    assert.equal(f.finals.length, 3, "clearing the gate does not owe another retry delay");
    assert.equal((await coordinator.inspect(before.runId))[0]!.finalAcknowledged, true);
  } finally { await f.close(); }
});

for (const answer of ["throw", "malformed", "available", "missing"] as const) {
  it(`advisory saved FINAL unknown reconciliation remains paced ${answer}`, async () => {
    const { f, before } = await pendingReceiptFixture();
    try {
      const coordinator = f.make();
      let reads = 0, reconciliations = 0;
      f.client.getRecoveryCaptureStatus = async () => { reads++; throw new Error("status unavailable"); };
      if (answer === "missing") delete f.client.reconcileRecoveryCapture;
      else f.client.reconcileRecoveryCapture = async (run, id, req) => {
        reconciliations++;
        if (answer === "throw") throw new Error("reconcile unavailable");
        return answer === "malformed" ? {} as never : {
          run_id: run, generation: req.generation, capture_id: id,
          outcome: "retained", reason: "capture_available",
        };
      };
      for (let pass = 0; pass < 2; pass++) await coordinator.resumePending(undefined, [before]);
      assert.equal(reads, 1, "unknown reconciliation must bound repeated status probes");
      assert.equal(reconciliations, answer === "missing" ? 0 : 1);
      assert.equal((await coordinator.inspect(before.runId))[0]!.reason, "final_retry_unknown");
      f.state.now += 60_000;
      await coordinator.resumePending();
      assert.equal(reads, 2, "unknown reconciliation remains eligible when due");
      assert.equal(f.finals.length, 1, "unhealthy capture never sends another FINAL");
    } finally { await f.close(); }
  });
}

it("advisory unchanged settled FINAL reason performs no journal write", async () => {
  const f = await v2FrozenFixture("ci_fix", true);
  try {
    f.state.finalError = new Error("save FINAL");
    await f.capture(f.record);
    const before = (await f.coordinator.inspect(f.context.runId))[0]!;
    const exact = await (f.client as RecoveryArchiveClient).getExactRecoveryHold!(before.runId, 7, before.exactHoldBinding!);
    await patchAuthenticated(f, before, {
      holdSettlement: closedExactFixture(before, exact!, "discarded"), reason: "inventory_hold_settled",
    });
    const coordinator = f.make(true);
    let writes = 0;
    const write = coordinator["writeRecordUnlocked"].bind(coordinator);
    Object.assign(coordinator, { writeRecordUnlocked: async (...args: Parameters<typeof write>) => {
      writes++; return write(...args);
    } });
    for (let pass = 0; pass < 3; pass++) await coordinator.resumePending();
    assert.equal(writes, 0, "unchanged settled reason is a diagnostic-only retention");
    assert.equal(f.finals.length, 1);
    assert.equal(f.state.pinDeletes, 0);
  } finally { await f.close(); }
});

it("advisory thrown finalization error bypasses pacing and keeps its diagnostic", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    const coordinator = f.make();
    const errors: unknown[] = [];
    f.log.warn = (_message, fields) => { if (fields?.error) errors.push(fields.error); };
    Object.assign(coordinator, {
      withInventorySourceBoundary: async () => { throw new Error("original finalization failure"); },
      writeRecordUnlocked: async () => { throw new Error("pacing masked original"); },
    });
    await coordinator.resumePending(undefined, [before]);
    assert.ok(errors.some(error => String(error).includes("original finalization failure")));
    assert.ok(!errors.some(error => String(error).includes("pacing masked original")));
    assert.equal(coordinator["finalRetry"].size, 0, "thrown finalization cannot schedule pacing");
    assert.deepEqual((await coordinator.inspect(before.runId))[0], before);
  } finally { await f.close(); }
});

it("advisory finalization budget exhaustion does not enter pacing", async () => {
  const { f, before } = await pendingReceiptFixture();
  let mono = 0, expired = false, lateReads = 0;
  const budget = new MaintenanceBudget(600_000, () => mono);
  try {
    const coordinator = f.make();
    const read = coordinator["readLatest"].bind(coordinator);
    Object.assign(coordinator, {
      withInventorySourceBoundary: async () => {
        expired = true; mono = 600_000; budget.check();
      },
      readLatest: async (...args: Parameters<typeof read>) => {
        if (expired) lateReads++;
        return read(...args);
      },
    });
    await assert.rejects(MaintenanceBudget.run(budget, () => coordinator.resumePending(undefined, [before])),
      error => error === budget.signal.reason);
    assert.equal(expired, true, "the budget expires inside finalization");
    assert.equal(lateReads, 0, "expired finalization must not enter pacing journal IO");
    assert.equal(coordinator["finalRetry"].size, 0);
    assert.deepEqual((await coordinator.inspect(before.runId))[0], before);
  } finally { budget.dispose(); await f.close(); }
});

// M1 repair assertions were observed red on the unchanged product baseline.
for (const status of [403, 409, 429, 503, "network"] as const) {
  it(`M1 R2987-05a binding-less immutable FINAL capped retry ${status}`, async t => {
    const { f, before } = await pendingReceiptFixture();
    const warnings: unknown[] = [];
    f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
    f.git.discoverOwedCandidates = async () => [];
    f.state.finalError = status === "network" ? new Error("network unavailable")
      : new RequestError("POST", "/api/worker/recovery/release", status,
        JSON.stringify({ error: "FINAL refused", ...(status === 403 || status === 409 ? { reason: "not_authorized" } : {}) }));
    const samples: Array<{ now: number; finals: number }> = [];
    try {
      assert.equal(before.exactHoldBinding, undefined);
      assert.ok(before.finalRequest);
      const start = f.state.now;
      // Probe before/at exponentially spaced deadlines, including the 15-minute cap.
      for (const elapsed of [0, 30_000, 60_000, 90_000, 180_000, 420_000, 900_000, 1_800_000, 2_700_000]) {
        f.state.now = start + elapsed;
        await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
        samples.push({ now: elapsed, finals: f.finals.length - 1 });
      }
      const after = (await f.coordinator.inspect(before.runId))[0]!;
      t.diagnostic(JSON.stringify({ status, samples, warnings, finalRequest: after.finalRequest,
        finalAcknowledged: after.finalAcknowledged, uploads: f.state.uploads, produced: f.state.produced }));
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(after.finalAcknowledged, undefined);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.state.produced, 1);
      assert.deepEqual(samples.map(s => s.finals), [1, 1, 2, 2, 3, 4, 5, 6, 7],
        "each refused saved FINAL backs off to a cap without suppressing future retries");
    } finally { await f.close(); }
  });
}

for (const status of [403, 409]) {
  it(`M1 R2987-05a structured FINAL diagnostic ${status}`, async t => {
    const { f, before } = await pendingReceiptFixture();
    try {
      const warnings: Array<{ message: string; fields?: Record<string, unknown> }> = [];
      f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
      f.git.discoverOwedCandidates = async () => [];
      const unsafe = "diagnostic-untrusted-body" + "\u001b[31m\n" + "x".repeat(24_000);
      f.state.finalError = new RequestError("POST", "/api/worker/recovery/release", status,
        JSON.stringify({ error: unsafe, reason: "not_authorized" }));
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      t.diagnostic(JSON.stringify({ status, capture: before.captureId,
        warnings: warnings.map(warning => ({ message: warning.message,
          fields: Object.keys(warning.fields ?? {}), size: JSON.stringify(warning).length })) }));
      assert.ok(warnings.some(w => w.fields?.reason === "not_authorized" &&
        w.fields?.capture_id === before.captureId && !w.fields?.error),
        "emit the bounded structured reason for this record rather than only raw RequestError text");
      for (const warning of warnings) {
        const serialized = JSON.stringify(warning);
        assert.ok(!serialized.includes("diagnostic-untrusted-body"), "no additional warning exposes response payload");
        assert.ok(serialized.length <= 4096, "each diagnostic has bounded output");
      }
    } finally { await f.close(); }
  });
}

it("M1 R2987-05a per-record refusal backoff permits a new healthy sibling", async t => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.git.discoverOwedCandidates = async () => [];
    f.state.finalError = new RequestError("POST", "/api/worker/recovery/release", 403,
      JSON.stringify({ error: "FINAL refused", reason: "not_authorized" }));
    const first = await f.freeze();
    assert.ok(first);
    await f.capture(first);
    const initial = f.finals.length;
    await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
    const second = await f.coordinator.freezeInventory({
      context: { ...f.context, runId: "run-2" }, currentSha: H, defaultBranch: "main",
    });
    assert.ok(second);
    await f.coordinator.captureAndUpload({ record: second, barePath: f.context.barePath, defaultBranch: "main" });
    const release = f.client.releaseRecoveryCustody;
    f.client.releaseRecoveryCustody = async (...args) => {
      if (args[0] === "run-2") {
        f.state.finalError = undefined;
        try { return await release(...args); }
        finally { f.state.finalError = new RequestError("POST", "/api/worker/recovery/release", 403,
          JSON.stringify({ reason: "not_authorized" })); }
      }
      return release(...args);
    };
    f.state.now += 30_000;
    await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
    const firstCalls = f.finals.filter(a => a[0] === "run-1").length - initial;
    const sibling = (await f.coordinator.inspect("run-2"))[0]!;
    t.diagnostic(JSON.stringify({ firstCalls, finals: f.finals, sibling }));
    assert.equal(sibling.finalAcknowledged, true, "refused peer does not delay a healthy new record");
    assert.equal(firstCalls, 1, "the refused record remains in its own 60-second delay");
  } finally { await f.close(); }
});

for (const closure of ["discarded", "different-receipt", "matching-receipt", "open", "unknown", "wrong-binding"] as const) {
  for (const health of ["healthy", "unhealthy", "throwing"] as const) {
    it(`M1 R2987-05b fresh bound archive closure ${closure} ${health}`, async t => {
      const f = await v2FrozenFixture("ci_fix", true);
      try {
        // ci_fix freezes the V2 authority but falls back to a self-contained archive.
        f.state.finalError = new Error("save FINAL without ACK");
        await f.capture(f.record);
        const before = (await f.coordinator.inspect(f.context.runId))[0]!;
        assert.equal(before.finalRequest?.disposition.kind, "archive");
        assert.equal(before.holdSettlement, undefined);
        const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
        const original = (await exact(before.runId, 7, before.exactHoldBinding!))!;
        const closed: RecoveryExactHold = { ...original, state: closure === "open" ? "open" : "released",
          release_evidence: "archive", final_receipt: before.finalRequest!.disposition };
        if (closure === "discarded") {
          closed.state = "discarded"; closed.release_evidence = "owner_discard"; delete closed.final_receipt;
        }
        if (closure === "different-receipt") {
          closed.release_evidence = "held_publication";
          closed.final_receipt = {
            kind: "held_publication", publication_id: "00000000-0000-4000-8000-000000000009",
            source_sha: before.sourceSha, coverage_digest: before.coverageDigest!,
          };
        }
        if (closure === "open") { delete closed.release_evidence; delete closed.final_receipt; }
        else { delete closed.live_worker_id; delete closed.live_run_id; }
        if (closure === "matching-receipt" || closure === "different-receipt") {
          f.committedReceipts.set(7, Object.freeze(structuredClone(closed.final_receipt!)) as Readonly<RecoveryFinalDisposition>);
          f.state.open = false;
        }
        if (closure === "wrong-binding") closed.hold_id = "00000000-0000-4000-8000-000000000099";
        let reads = 0;
        Object.assign(f.client, { getExactRecoveryHold: async () => { reads++; return closure === "unknown" ? undefined : closed; } });
        const status = f.client.getRecoveryCaptureStatus;
        f.client.getRecoveryCaptureStatus = async (...args) => {
          if (health === "throwing") { f.state.statusReads++; throw new Error("status unavailable"); }
          const response = await status(...args);
          return health === "unhealthy" ? { ...response, state: "needs_action", reason: "archive integrity check failed" } : response;
        };
        f.state.finalError = undefined;
        f.git.discoverOwedCandidates = async () => [];
        const costs = [];
        for (let pass = 0; pass < 3; pass++) {
          f.state.now += 900_000;
          await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
          costs.push({ coverage: f.aggregates.length, status: f.state.statusReads, exact: reads, finals: f.finals.length });
        }
        const after = (await f.coordinator.inspect(before.runId))[0]!;
        t.diagnostic(JSON.stringify({ closure, health, binding: before.exactHoldBinding, saved: before.finalRequest,
          observed: closed, persisted: after.holdSettlement, costs, ack: after.finalAcknowledged }));
        assert.deepEqual(after.finalRequest, before.finalRequest);
        if (closure === "unknown" || closure === "wrong-binding") assert.equal(after.holdSettlement, undefined);
        if (closure === "open" || closure === "unknown" || closure === "wrong-binding") {
          assert.equal(after.finalAcknowledged === true, health === "healthy");
        }
        if (closure === "discarded" || closure === "different-receipt") {
          assert.deepEqual(after.holdSettlement, closed, "persist fresh exact closure even if capture status is unusable");
          assert.equal(after.finalAcknowledged, undefined);
          assert.equal(f.finals.length, 1);
          assert.deepEqual(costs[2], costs[1], "settled different authority stops repeated coverage/status work");
        } else if (closure === "matching-receipt") {
          assert.equal(after.finalAcknowledged, true, "matching real receipt recovers the original ACK");
        }
      } finally { await f.close(); }
    });
  }
}

it("M1 C(skip) foreground capture rotates busy saved FINAL without waiting", async t => {
  const { f, before } = await pendingReceiptFixture();
  let release!: () => void, arrived!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  const started = new Promise<void>(resolve => { arrived = resolve; });
  let pause = true, reads = 0;
  f.git.discoverOwedCandidates = async () => [];
  const status = f.client.getRecoveryCaptureStatus;
  f.client.getRecoveryCaptureStatus = async (...args) => {
    reads++;
    if (pause) { pause = false; arrived(); await gate; }
    return status(...args);
  };
  const runner = new RunRunner(f.client as never, f.git as never,
    () => { throw new Error("no executor"); }, f.log, 20, "local-worker-fixture", { recovery: f.coordinator });
  const foreground = f.capture(before);
  try {
    await started;
    await runner.resumeLiveRecoveries(f.state.now);
    const during = (await f.coordinator.inspect(before.runId))[0]!;
    t.diagnostic(JSON.stringify({ reads, finals: f.finals.length,
      lastAttempt: [...f.coordinator["lastAttemptAt"]], nextPassAt: f.coordinator["nextPassAt"] }));
    assert.equal(reads, 1, "C(skip) does not enter the record while foreground capture owns C");
    assert.equal(during.finalAcknowledged, undefined);
    assert.equal(f.coordinator["lastAttemptAt"].get(before.captureId), f.state.now, "busy record rotates");
  } finally {
    release();
    await foreground;
    await f.close();
  }
});

it("M1 R2987-05c persisted different closure skips repeated coverage and status", async t => {
  const f = await v2FrozenFixture("ci_fix", true);
  try {
    f.state.finalError = new Error("save immutable archive FINAL");
    await f.capture(f.record);
    const before = (await f.coordinator.inspect(f.context.runId))[0]!;
    const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
    const closed = closedExactFixture(before, (await exact(before.runId, 7, before.exactHoldBinding!))!, "discarded");
    await patchAuthenticated(f, before, { holdSettlement: closed });
    f.git.discoverOwedCandidates = async () => [];
    const costs = [];
    for (let pass = 0; pass < 3; pass++) {
      f.state.now += 900_000;
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      costs.push({ coverage: f.aggregates.length, status: f.state.statusReads, finals: f.finals.length });
    }
    const after = (await f.coordinator.inspect(before.runId))[0]!;
    t.diagnostic(JSON.stringify({ binding: before.exactHoldBinding, saved: before.finalRequest, closed, costs }));
    assert.deepEqual(after.finalRequest, before.finalRequest);
    assert.equal(after.finalAcknowledged, undefined);
    assert.deepEqual(costs[2], costs[0], "persisted nonmatching closure must stop repeated expensive work");
  } finally { await f.close(); }
});


for (const [status, closure] of [[403, "discarded"], [409, "different-receipt"]] as const) {
  it(`M3 exact refusal survives heartbeat and restart ${status}`, async () => {
    const f = await v2FrozenFixture("ci_fix", true);
    try {
      f.state.finalError = new RequestError("POST", "/release", status, JSON.stringify({ reason: "not_authorized" }));
      await f.capture(f.record);
      const before = (await f.coordinator.inspect(f.context.runId))[0]!;
      const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
      const closed = closedExactFixture(before, (await exact(before.runId, 7, before.exactHoldBinding!))!, "discarded");
      if (closure === "different-receipt") {
        closed.state = "released"; closed.release_evidence = "held_publication";
        closed.final_receipt = { kind: "held_publication", publication_id: "00000000-0000-4000-8000-000000000009",
          source_sha: before.sourceSha, coverage_digest: before.coverageDigest! };
      }
      delete closed.live_run_id; delete closed.live_worker_id;
      if (closed.final_receipt === undefined) delete closed.final_receipt;
      let reads = 0;
      Object.assign(f.client, { getExactRecoveryHold: async () => { reads++; return closed; } });
      f.client.getRecoveryCaptureStatus = async () => { throw new Error("must stop before capture status"); };
      f.git.discoverOwedCandidates = async () => [];
      const costs = { produced: f.state.produced, uploads: f.state.uploads, reserves: f.reserves(), coverage: f.aggregates.length };
      const bundle = await fs.readFile(before.bundlePath!);
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const firstReads = reads;
      const restarted = f.make(true);
      await restarted.resumePending();
      f.state.now += 900_000;
      await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const after = (await restarted.inspect(before.runId))[0]!;
      assert.deepEqual(after.holdSettlement, closed);
      assert.equal(reads, firstReads, "authenticated persisted settlement needs no entry probe");
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.deepEqual(after.originalRoots, before.originalRoots);
      assert.equal(after.finalAcknowledged, undefined);
      assert.equal(after.reason, "inventory_hold_settled");
      assert.equal(f.finals.length, 1);
      assert.equal(f.state.pinDeletes, 0);
      assert.deepEqual(await fs.readFile(before.bundlePath!), bundle);
      assert.deepEqual({ produced: f.state.produced, uploads: f.state.uploads, reserves: f.reserves(), coverage: f.aggregates.length }, costs);
      assert.deepEqual(Object.keys(after).sort(), [...new Set([...Object.keys(before), "holdSettlement", "reason"])].sort(),
        "only existing journal fields change");
    } finally { await f.close(); }
  });
}

it("M3 binding-less restart retries once then paces repeated boot and live work", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    f.git.discoverOwedCandidates = async () => [];
    const warnings: unknown[] = [];
    f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
    f.state.finalError = new RequestError("POST", "/release", 403,
      JSON.stringify({ reason: "hostile-refusal-sentinel" + "\\u001b" + "x".repeat(24_000) }));
    const restarted = f.make();
    const initial = f.finals.length;
    await restarted.resumePending();
    const costs = [f.state.statusReads, f.aggregates.length, f.finals.length];
    await restarted.resumePending();
    await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
    assert.deepEqual([f.state.statusReads, f.aggregates.length, f.finals.length], costs);
    assert.equal(f.finals.length, initial + 1);
    let after = (await restarted.inspect(before.runId))[0]!;
    assert.equal(after.reason, "final_retry_refused");
    assert.equal(after.holdSettlement, undefined);
    assert.deepEqual(after.finalRequest, before.finalRequest);
    f.state.now += 60_000;
    await restarted.resumePending();
    assert.equal(f.finals.length, initial + 2);
    assert.equal(warnings.length, 1, "one warning per unchanged refusal transition");
    for (const warning of warnings) {
      assert.ok(!JSON.stringify(warning).includes("hostile-refusal-sentinel"));
      assert.ok(JSON.stringify(warning).length <= 4096);
    }
    const fresh = f.make();
    assert.deepEqual((await fresh.inspect(before.runId))[0], (await restarted.inspect(before.runId))[0],
      "reason remains MAC readable by an unchanged record parser");
    f.state.finalError = undefined;
    await fresh.resumePending();
    after = (await fresh.inspect(before.runId))[0]!;
    assert.equal(after.finalAcknowledged, true);
  } finally { await f.close(); }
});

it("M3 FINAL refusal and failed reconciliation log once per predicate transition", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    f.git.discoverOwedCandidates = async () => [];
    const warnings: Array<{ message: string; fields?: Record<string, unknown> }> = [];
    f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
    const hostile = "paired-refusal-secret-sentinel" + "\u001b[31m\n" + "x".repeat(24_000);
    f.state.finalError = new RequestError("POST", "/release", 403,
      JSON.stringify({ reason: "not_authorized", error: hostile }));
    let reconciliations = 0;
    f.client.reconcileRecoveryCapture = async () => { reconciliations++; throw new Error(hostile); };
    const restarted = f.make();
    const bundle = await fs.readFile(before.bundlePath!);
    const costs = { produced: f.state.produced, uploads: f.state.uploads, reserves: f.reserves() };
    const initialFinals = f.finals.length;
    await restarted.resumePending();
    assert.equal(f.finals.length, initialFinals + 1);
    assert.equal(reconciliations, 1);
    assert.deepEqual(warnings.map(w => w.fields?.refusing_predicate),
      ["final_retry_refused", "final_retry_unknown"], "distinct predicates each get their first diagnostic");
    for (const [elapsed, boot] of [[60_000, true], [180_000, false], [420_000, true]] as const) {
      f.state.now = 1000 + elapsed;
      if (boot) await restarted.resumePending();
      else await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      assert.equal(warnings.length, 2, "unchanged refusal/reconciliation pair adds no warnings");
    }
    assert.equal(f.finals.length, initialFinals + 4, "due boot/live attempts still retry FINAL");
    assert.equal(reconciliations, 4);
    f.state.finalError = new RequestError("POST", "/release", 409,
      JSON.stringify({ reason: "manifest_conflict", error: hostile }));
    f.state.now += 900_000;
    await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
    assert.equal(warnings.length, 3, "a changed protocol refusal emits a new diagnostic");
    assert.equal(warnings[2]!.fields?.reason, "manifest_conflict");
    assert.equal(warnings[2]!.fields?.refusal_code, 409);
    f.state.finalError = new RequestError("POST", "/release", 403,
      JSON.stringify({ reason: "not_authorized", error: hostile }));
    f.state.now += 900_000;
    await restarted.resumePending();
    assert.equal(warnings.length, 4, "returning to an earlier protocol refusal is a real transition");
    assert.equal(warnings[3]!.fields?.refusal_code, 403);
    const after = (await restarted.inspect(before.runId))[0]!;
    assert.equal(after.reason, "final_retry_unknown", "transport uncertainty stays retained");
    assert.equal(after.finalAcknowledged, undefined);
    assert.deepEqual(after.finalRequest, before.finalRequest);
    assert.deepEqual(after.originalRoots, before.originalRoots);
    assert.equal(after.serverCaptureId, before.serverCaptureId);
    assert.equal(after.reserveIdempotencyKey, before.reserveIdempotencyKey);
    assert.deepEqual(await fs.readFile(before.bundlePath!), bundle);
    assert.deepEqual({ produced: f.state.produced, uploads: f.state.uploads, reserves: f.reserves() }, costs);
    assert.equal(f.state.pinDeletes, 0);
    assert.equal(f.state.open, true);
    for (const warning of warnings) {
      assert.ok(!JSON.stringify(warning).includes("paired-refusal-secret-sentinel"));
      assert.ok(JSON.stringify(warning).length <= 4096);
    }
  } finally { await f.close(); }
});

for (const authority of ["unknown", "wrong-binding", "api-absent"] as const) {
  it(`M3 failed reconciliation remains retryable with ${authority} exact authority`, async () => {
    const f = await v2FrozenFixture("ci_fix", true);
    try {
      f.state.finalError = new Error("save FINAL");
      await f.capture(f.record);
      const before = (await f.coordinator.inspect(f.context.runId))[0]!;
      const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
      const original = (await exact(before.runId, 7, before.exactHoldBinding!))!;
      Object.assign(f.client, { getExactRecoveryHold: authority === "api-absent" ? undefined :
        async () => authority === "unknown" ? undefined : { ...original, hold_id: "00000000-0000-4000-8000-000000000099" } });
      const warnings: unknown[] = [];
      f.log.warn = (message, fields) => { warnings.push({ message, fields }); };
      const status = f.client.getRecoveryCaptureStatus;
      let reads = 0, reconciliations = 0;
      const hostile = "reconciliation-secret-sentinel" + "\\u001b[31m\\n" + "x".repeat(24_000);
      f.client.getRecoveryCaptureStatus = async () => { reads++; throw new Error(hostile); };
      f.client.reconcileRecoveryCapture = async () => { reconciliations++; throw new Error(hostile); };
      f.git.discoverOwedCandidates = async () => [];
      const restarted = f.make(true);
      await restarted.resumePending();
      const first = (await restarted.inspect(before.runId))[0]!;
      assert.equal(first.reason, "final_retry_unknown");
      assert.equal(first.holdSettlement, undefined);
      assert.equal(first.finalAcknowledged, undefined);
      await restarted.resumePending();
      assert.equal(reads, 1); assert.equal(reconciliations, 1);
      assert.equal(warnings.length, 1);
      for (const warning of warnings) {
        assert.ok(!JSON.stringify(warning).includes("reconciliation-secret-sentinel"));
        assert.ok(JSON.stringify(warning).length <= 4096);
      }
      f.state.now += 60_000;
      f.state.finalError = undefined;
      f.client.getRecoveryCaptureStatus = status;
      await restarted.resumePending();
      const after = (await restarted.inspect(before.runId))[0]!;
      assert.equal(after.finalAcknowledged, true);
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(after.holdSettlement, undefined);
      assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

it("M3 persisted matching receipt still observes cancellation budget before real ACK", async () => {
  const f = await v2FrozenFixture("ci_fix", true);
  let budget: MaintenanceBudget | undefined, factories = 0, finals = 0;
  try {
    f.state.finalError = new Error("save FINAL");
    await f.capture(f.record);
    const before = (await f.coordinator.inspect(f.context.runId))[0]!;
    const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
    const closed = { ...(await exact(before.runId, 7, before.exactHoldBinding!))!,
      state: "released" as const, release_evidence: "archive" as const,
      final_receipt: before.finalRequest!.disposition, run_status: "cancelled" as const };
    delete closed.live_run_id; delete closed.live_worker_id;
    await patchAuthenticated(f, before, { holdSettlement: closed });
    Object.assign(f.client, { getExactRecoveryHold: async () => closed });
    f.git.discoverOwedCandidates = async () => [];
    f.state.finalError = undefined;
    const release = f.client.releaseRecoveryCustody;
    f.client.releaseRecoveryCustody = async (...args) => {
      finals++;
      assert.ok(budget); assert.equal(MaintenanceBudget.current(), budget);
      assert.equal(args[4], budget.signal);
      assert.deepEqual(args[3], before.finalRequest!.disposition);
      return release(...args);
    };
    const restarted = f.make(true, undefined, undefined, { maintenanceBudget: () => {
      factories++; return budget = new MaintenanceBudget();
    } });
    await restarted.resumePending();
    assert.equal(factories, 1); assert.equal(finals, 1);
    assert.equal((await restarted.inspect(before.runId))[0]!.finalAcknowledged, true);
  } finally { budget?.dispose(); await f.close(); }
});

it("M3 changed immutable request and disappeared record reset local retry identity", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    f.git.discoverOwedCandidates = async () => [];
    f.state.finalError = new RequestError("POST", "/release", 409, JSON.stringify({ reason: "manifest_conflict" }));
    const restarted = f.make();
    await restarted.resumePending();
    const initial = f.finals.length;
    await restarted.resumePending();
    assert.equal(f.finals.length, initial, "unchanged request remains delayed");
    const changed = { ...before.finalRequest!, evidence: "archive" as const };
    await patchAuthenticated(f, before, { finalRequest: changed });
    await restarted.resumePending();
    assert.equal(f.finals.length, initial + 1, "different authenticated request gets its own first attempt");
    assert.deepEqual(f.finals.at(-1)![3], changed.disposition);
    assert.equal(f.finals.at(-1)![2], "archive");
    await restarted.resumePending();
    assert.equal(f.finals.length, initial + 1, "changed request establishes its own delay");
    const recordPath = path.join(f.root, "journal", before.runId, before.captureId + ".json");
    const saved = await fs.readFile(recordPath);
    await fs.unlink(recordPath);
    await restarted.resumePending();
    await fs.writeFile(recordPath, saved);
    await restarted.resumePending();
    assert.equal(f.finals.length, initial + 2, "an authoritative absent snapshot prunes process-local delay");
    assert.equal(f.state.uploads, 1); assert.equal(f.state.produced, 1);
    assert.equal(f.state.pinDeletes, 0);
  } finally { await f.close(); }
});

// V2 records retain original generation and preparation policy across worker drift.
async function v2FrozenFixture(kind: PositiveOwedCandidateContext["kind"] = "issue", receiptModel = false,
  runnerOptions: ConstructorParameters<typeof RunRunner>[6] = {}, providerKeyScan?: true) {
  const f = await fixture(true, os.tmpdir(), receiptModel, receiptModel ? "00000000-0000-4000-8000-000000000001" : "run-1", runnerOptions);
  const order: string[] = [];
  const holdId = "00000000-0000-4000-8000-000000000007";
  const repoId = "00000000-0000-4000-8000-000000000008";
  const publicationId = "00000000-0000-4000-8000-000000000009";
  let hold: "open" | "discarded" | "unknown" = "open";
  Object.assign(f.client, {
    hasHeldPublicationV2: () => true,
    listRecoveryHolds: async () => ({ run_id: f.context.runId, holds: [{
      hold_id: holdId, generation: 7, inventory_guarded: true, has_available_capture: false,
    }] }),
    getExactRecoveryHold: async () => hold === "unknown" ? undefined : ({
      run_id: f.context.runId, hold_id: holdId, repo_id: repoId, generation: 7, state: hold,
      original_worker_id: "original", original_worker_identity: "original", inventory_guarded: true,
      run_status: f.state.status, current_claim_generation: f.state.ownGeneration, claim_released: true,
      ...(hold === "open" ? { live_worker_id: "original", live_run_id: f.context.runId } : { release_evidence: "owner_discard" }),
    }),
    publishHeld: async (run: string, gen: number, tip: string, digest: string) => {
      order.push("held");
      assert.equal(gen, 7);
      const saved = (await f.coordinator.inspect(run)).find(r => r.generation === gen)!;
      assert.equal(tip, saved.sourceSha);
      assert.equal(digest, saved.coverageDigest);
      return { ok: true, body: { publication_id: publicationId, ref: `refs/uzi-held/${run}/${gen}`, tip, state: "created" } };
    },
  });
  Object.assign(f.git, {
    resolveCheckpointRange: async () => { order.push("range"); return { frozenRange: true }; },
    secretScanCheckpointRange: async (_bare: string, range: unknown) => {
      assert.deepEqual(range, { frozenRange: true }); order.push("scan");
      return { trusted: true, findings: [] };
    },
    rangeTouchesWorkflows: async () => { order.push("workflow"); return "clean"; },
    changedFilesNoRenames: async () => { order.push("ci"); return []; },
    checkpointPack: async (_bare: string, _branch: string, _overlay: unknown, range: unknown,
      _signal: unknown, tip: string) => {
      assert.deepEqual(range, { frozenRange: true }); order.push("pack");
      return { tipOid: tip, pack: Readable.from([Buffer.from("PACK")]), exited: Promise.resolve(0) };
    },
  });
  f.state.onProduce = () => order.push("archive");
  f.context.kind = kind;
  for (const candidate of f.state.candidates) for (const ctx of candidate.contexts) ctx.kind = kind;
  const record = await f.coordinator.freezeInventory({
    context: f.context, currentSha: H, defaultBranch: "main", repoId,
    heldPolicy: { version: 1, blocked: false, everKnown: false, flaggedCommits: [],
      ciGlobs: [".custom-ci/**"], extraFloors: [], ...(providerKeyScan ? { providerKeyScan } : {}) },
  });
  assert.ok(record);
  f.state.ownGeneration = 8;
  const operate = () => f.coordinator.operateFrozenInventory({
    record, barePath: f.context.barePath, defaultBranch: "main",
  });
  return { ...f, order, record, operate, setHold: (state: typeof hold) => { hold = state; } };
}

for (const initiallyUncertain of [false, true]) {
  it(`held restriction denial retains only prior create uncertainty (${initiallyUncertain})`, async () => {
    const f = await v2FrozenFixture();
    try {
      f.state.status = "failed";
      if (initiallyUncertain) await patchAuthenticated(f, f.record, { heldCreateUncertain: true });
      let denied = 0, probes = 0, creates = 0;
      Object.assign(f.git, { readRemediationRestrictionFacts: async () => {
        const current = (await f.coordinator.inspect(f.context.runId))[0]!;
        if (current.heldCreateUncertain) { denied++; throw new Error("restriction evidence unavailable"); }
        return { enrolled: false, blocked: false, roots: [], flaggedOIDs: [], fingerprint: "unenrolled" };
      } });
      Object.assign(f.client, { publishHeld: async (_run: string, _gen: number, _tip: string,
        _digest: string, pack: unknown) => {
        if (Buffer.isBuffer(pack) && pack.length === 0) probes++; else creates++;
        return { ok: false, reason: "pack_invalid", httpStatus: 400 };
      } });
      await f.operate();
      assert.ok(denied > 0, "the current restriction proof refuses the uncertain record");
      const after = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(after.heldCreateUncertain === true, initiallyUncertain);
      assert.equal(creates, 0, "restriction denial never invokes a held create");
      assert.equal(probes, initiallyUncertain ? 1 : 0);
      assert.equal(after.finalRequest, undefined, "denial grants no FINAL or release");
      f.state.now += 3_600_000;
      await f.operate();
      assert.equal(probes === 0, !initiallyUncertain, "a denied first create never causes a later reconciliation probe");
      assert.equal(creates, 0);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

function closedExactFixture(record: RecoveryRecord, exact: RecoveryExactHold, state: "released" | "discarded"): RecoveryExactHold {
  return { ...exact, state, live_worker_id: undefined, live_run_id: undefined,
    release_evidence: state === "discarded" ? "owner_discard" : "held_publication",
    final_receipt: state === "discarded" ? undefined : {
      kind: "held_publication", publication_id: "00000000-0000-4000-8000-000000000009",
      source_sha: record.sourceSha, coverage_digest: record.coverageDigest!,
    },
  };
}

for (const delivered of [false, true]) {
  it(`review G1 lost held create answer recovers on the same frozen identity delivered=${delivered}`, async () => {
    const f = await v2FrozenFixture();
    let calls = 0, creates = 0, invoked = false;
    const publish = Reflect.get(f.client, "publishHeld") as NonNullable<RecoveryArchiveClient["publishHeld"]>;
    Object.assign(f.client, { publishHeld: async (...args: Parameters<NonNullable<RecoveryArchiveClient["publishHeld"]>>) => {
      calls++;
      if (calls === 1) {
        if (delivered) { invoked = true; creates++; }
        throw new Error("connection lost");
      }
      // The existing API reconciles a committed invocation before reading the body.
      if (!invoked) {
        if (!(args[4] instanceof Buffer) || args[4].length === 0) return { ok: false, reason: "pack_invalid", httpStatus: 400 };
        invoked = true; creates++;
      }
      return publish(...args);
    } });
    try {
      await f.operate();
      const pending = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(pending.heldCreateUncertain, true);
      await f.operate();
      const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(saved.finalAcknowledged, true, "a request never delivered must not remain an empty-pack probe forever");
      assert.equal(saved.sourceSha, f.record.sourceSha);
      assert.equal(saved.coverageDigest, f.record.coverageDigest);
      assert.equal(saved.captureId, f.record.captureId);
      assert.equal(creates, 1, "the API invocation marker prevents a second remote create");
      assert.equal(f.state.produced, 0);
    } finally { await f.close(); }
  });
}

it("review G2 V1 rollback replays a lost held FINAL without exact observations or new preservation", async () => {
  const f = await v2FrozenFixture("issue", true);
  const release = f.client.releaseRecoveryCustody;
  let loseAnswer = true;
  Object.assign(f.client, { releaseRecoveryCustody: async (...args: Parameters<typeof release>) => {
    const ack = await release(...args);
    if (loseAnswer) { loseAnswer = false; throw new Error("FINAL answer lost"); }
    return ack;
  } });
  try {
    await f.operate();
    const pending = (await f.coordinator.inspect(f.context.runId))[0]!;
    assert.ok(pending.finalRequest);
    assert.equal(pending.finalAcknowledged, undefined);
    const original = structuredClone(pending.finalRequest);
    Object.assign(f.client, { hasHeldPublicationV2: () => false, getExactRecoveryHold: async () => undefined });
    await f.operate();
    assert.equal(f.finals.length, 2, "old API receipt replay precedes V2 observation eligibility");
    assert.deepEqual(f.finals[1]![3], original.disposition);
    assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalAcknowledged, true);
    assert.equal(f.order.filter(step => step === "held").length, 1);
    assert.equal(f.state.produced, 0);
  } finally { await f.close(); }
});

for (const representation of ["legacy", "reused", "failed-reuse", "rollback", "abort", "io"] as const) {
  it(`coverage reuse ${representation}: frozen re-proof preserves FINAL compatibility`, async t => {
    const f = await fixture();
    try {
      const data = path.join(f.root, "data"), bare = path.join(data, "repos", "repo.git");
      await fs.mkdir(path.dirname(bare), { recursive: true, mode: 0o700 });
      const env = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null",
        GIT_AUTHOR_NAME: "fixture", GIT_AUTHOR_EMAIL: "fixture@example.test",
        GIT_COMMITTER_NAME: "fixture", GIT_COMMITTER_EMAIL: "fixture@example.test" };
      const git = (args: string[], input?: string) => execFileSync("git", ["--git-dir", bare, ...args],
        { env, input, encoding: "utf8", stdio: "pipe" }).trim();
      execFileSync("git", ["init", "--bare", bare], { env, stdio: "pipe" });
      await fs.chmod(bare, 0o700);
      const blob = git(["hash-object", "-w", "--stdin"], "retained bytes\n");
      const tree = git(["mktree"], `100644 blob ${blob}\tRETAINED.txt\n`);
      const head = git(["commit-tree", tree, "-m", "retained work"]);
      git(["update-ref", "refs/remotes/origin/main", head]);
      f.context.barePath = bare;
      f.context.defaultIdentity = { ref: "refs/remotes/origin/main", sha: head };
      f.state.candidates = [{ sha: head, pinRef: `refs/owed/${head}`, contexts: [structuredClone(f.context)] }];
      f.state.ancestors = new Set([head]);
      const cache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
      const first = await cache.buildRecoveryCoverage(bare, { ...f.context, generation: 1 }, [head], head);
      const build = cache.buildRecoveryCoverage.bind(cache);
      Object.assign(f.git, { buildRecoveryCoverage: representation === "legacy"
        ? (...args: Parameters<typeof build>) => build(args[0], args[1], args[2], args[3])
        : build, readRecoveryCoverageClaim: cache.readRecoveryCoverageClaim.bind(cache) });
      const record = await f.coordinator.freezeInventory({ context: f.context,
        currentSha: first.sha, originalSourceSha: first.sha, defaultBranch: "main" });
      assert.ok(record);
      Object.assign(f.git, { buildRecoveryCoverage: build });
      assert.equal(record.sourceSha === first.sha, representation !== "legacy");
      const source = record.sourceSha, digest = record.coverageDigest!;
      const pin = `refs/uzi-coverage/${f.context.runId}/${f.context.generation}/${digest}`;
      for (const ref of git(["for-each-ref", "--format=%(refname)", "refs/uzi-coverage/"]).split("\n"))
        git(["update-ref", "-d", ref]);
      if (representation === "abort" || representation === "io") {
        git(["update-ref", pin, source]);
        const failure = representation === "abort" ? new DOMException("cancelled", "AbortError") :
          Object.assign(new Error("object read failed"), { code: "EIO" });
        t.mock.method(cache as unknown as { readMarkerWrapperGraph(): Promise<unknown> }, "readMarkerWrapperGraph",
          async () => { throw failure; });
        await assert.rejects(f.coordinator["frozenCoverageProven"](record), error => error === failure);
        assert.equal(git(["rev-parse", pin]), source, "operational failures do not mutate the frozen pin");
        assert.equal(f.finals.length, 0);
        return;
      }
      if (representation === "failed-reuse") {
        git(["update-ref", pin, source]);
        t.mock.method(cache as unknown as { reusableRecoveryCoverage(): Promise<boolean> }, "reusableRecoveryCoverage", async () => false);
        assert.equal(await f.coordinator["frozenCoverageProven"](record), false);
        assert.equal(git(["rev-parse", pin]), source, "failed required reuse must not overwrite an immutable inventory pin");
        await f.capture(record);
        assert.equal(f.finals.length, 0);
        return;
      }
      if (representation === "rollback") {
        Object.assign(f.git, { buildRecoveryCoverage:
          (...args: Parameters<typeof build>) => build(args[0], args[1], args[2], args[3]) });
        assert.equal(await f.coordinator["frozenCoverageProven"](record), false, "old worker cannot falsely prove a reused record");
        await f.capture(record);
        assert.equal(f.finals.length, 0);
        return;
      }
      assert.equal(await f.coordinator["frozenCoverageProven"](record), true);
      assert.equal(git(["rev-parse", pin]), source, "rebuilding after cleanup restores the exact frozen source");
      await f.capture(record);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.finals.length, 1);
      const stored = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(stored.finalAcknowledged, true);
      assert.equal(stored.sourceSha, source);
      assert.equal(stored.coverageDigest, digest);
      if (representation === "reused") {
        let submissions = 0;
        Object.assign(f.client, { proveRecoveryArchiveRedundancy: async () => { submissions++; throw new Error("no claim expected"); } });
        const budget = f.coordinator["startRedundancyBudget"]();
        const claims = await f.coordinator["buildRedundancyClaims"]([stored], f.context.generation, bare, budget);
        assert.deepEqual(claims, [], "the optional reader cannot attest an old message with the new inventory digest");
        await f.coordinator["submitRedundancyClaims"](claims, budget);
        assert.equal(submissions, 0);
      }
    } finally { await f.close(); }
  });
}

for (const shape of ["65 heads", "large commit", "non-UTF8 commit"] as const) {
  it(`review G3 archive FINAL accepts producer-valid coverage with ${shape}`, async () => {
    const f = await fixture();
    try {
      const data = path.join(f.root, "data");
      const bare = path.join(data, "repos", "repo.git");
      await fs.mkdir(path.dirname(bare), { recursive: true, mode: 0o700 });
      const gitEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !key.startsWith("GIT_")));
      Object.assign(gitEnv, { GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" });
      execFileSync("git", ["init", "--bare", bare], { env: gitEnv, stdio: "pipe", timeout: 10000 });
      const git = (args: string[], input?: Buffer | string) => execFileSync("git", ["--git-dir", bare, ...args],
        { env: gitEnv, input, encoding: "utf8", timeout: 10000 }).trim();
      const tree = git(["mktree"], "");
      const roots: string[] = [];
      for (let i = 0; i < (shape === "65 heads" ? 65 : 1); i++) {
        const message = shape === "large commit" ? Buffer.alloc(70 * 1024, 120) :
          shape === "non-UTF8 commit" ? Buffer.from([0xff, 0xfe, 0x0a]) : Buffer.from(`root ${i}\n`);
        const body = Buffer.concat([Buffer.from(`tree ${tree}\nauthor Fixture <fixture@example.com> 946684800 +0000\ncommitter Fixture <fixture@example.com> 946684800 +0000\n\n`), message]);
        roots.push(git(["hash-object", "-t", "commit", "-w", "--stdin"], body));
      }
      f.context.barePath = bare;
      f.context.defaultIdentity = { ref: "refs/remotes/origin/main", sha: roots[0]! };
      f.state.candidates = roots.map(sha => ({ sha, pinRef: `refs/owed/${sha}`, contexts: [structuredClone(f.context)] }));
      f.state.ancestors = new Set(roots);
      const cache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
      Object.assign(f.git, { buildRecoveryCoverage: cache.buildRecoveryCoverage.bind(cache),
        readRecoveryCoverageClaim: cache.readRecoveryCoverageClaim.bind(cache) });
      const record = await f.coordinator.freezeInventory({ context: f.context,
        currentSha: roots[0]!, originalSourceSha: roots[0]!, defaultBranch: "main" });
      assert.ok(record);
      assert.equal(await cache.readRecoveryCoverageClaim(bare, { sourceSha: record.sourceSha,
        fingerprint: record.coverageDigest!, roots: [...roots].sort(), currentSha: roots[0]! }), undefined,
      "optional redundancy proof intentionally refuses this producer-valid input");
      await f.capture(record);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.finals.length, 1, "optional redundancy limits must not block ordinary archive FINAL");
      assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

it("late cancellation releases queued capture before the holder and preserves FIFO", async () => {
  const f = await v2FrozenFixture();
  let release!: () => void, ready!: () => void;
  const held = new Promise<void>(resolve => { ready = resolve; });
  const enumerate = f.git.enumerateOwedCandidates!;
  let calls = 0;
  Object.assign(f.git, { enumerateOwedCandidates: async (...args: Parameters<typeof enumerate>) => {
    if (++calls === 1) { ready(); await new Promise<void>(resolve => { release = resolve; }); }
    return enumerate(...args);
  } });
  const input = { context: f.context, currentSha: H, defaultBranch: "main", locallyQuiescent: true };
  const holder = f.coordinator.freezeInventory(input);
  await held;
  let mono = 0, settled = false, expire!: () => void;
  let budget: MaintenanceBudget | undefined;
  const waiter = MaintenanceBudget.runAttempt("run-1:7", () => budget = new MaintenanceBudget(100, () => mono), () => {
    expire = AsyncLocalStorage.bind(() => { MaintenanceBudget.observeCancellation(); mono = 100; assert.throws(() => budget!.check()); });
    return f.coordinator.freezeInventory(input);
  });
  const result = waiter.then(() => { settled = true; }, () => { settled = true; });
  const sibling = f.coordinator.freezeInventory(input);
  try {
    await new Promise<void>(resolve => setImmediate(resolve));
    expire();
    await new Promise<void>(resolve => setImmediate(resolve));
    assert.equal(settled, true, "late cancellation must release queued capture waiter at its deadline");
    assert.equal(calls, 1, "sibling cannot overtake holder");
  } finally {
    release(); await Promise.all([holder, result, sibling]); budget?.dispose(); await f.close();
  }
  assert.equal(calls, 2, "expired callback never enumerates");
});

it("late cancellation releases queued journal pin without late mutation or FIFO overtake", async t => {
  const f = await fixture();
  let release!: () => void, ready!: () => void;
  const held = new Promise<void>(resolve => { ready = resolve; });
  const rename = fs.rename.bind(fs);
  let renames = 0;
  t.mock.method(fs, "rename", async (...args: Parameters<typeof rename>) => {
    if (++renames === 1) { ready(); await new Promise<void>(resolve => { release = resolve; }); }
    return rename(...args);
  });
  let observed!: () => void, observations = 0;
  const queued = new Promise<void>(resolve => { observed = resolve; });
  // The holder observes first (1). The waiter's and the sibling's journal reads finish in
  // either order, so the sibling waits for the waiter: expiry must find the waiter past its
  // read and queued on the lock, not still reading (#3220).
  let waiterObserved!: () => void;
  const waiterRead = new Promise<void>(resolve => { waiterObserved = resolve; });
  const writer = f.make(false, undefined, undefined, { maintenanceBudget: () => new MaintenanceBudget(),
    afterPinObserve: async () => {
      if (MaintenanceBudget.isAttempt("journal")) waiterObserved();
      else if (observations >= 1) await waiterRead;
      if (++observations === 3) observed();
    } });
  const pin = (sha: string) => writer.pin({ runId: "run-1", kind: "issue", branch: "task", sourceSha: sha });
  const holder = pin(H);
  await held;
  let mono = 0, outcome: "pending" | "fulfilled" | "rejected" = "pending", expire!: () => void;
  let budget: MaintenanceBudget | undefined;
  const waiter = MaintenanceBudget.runAttempt("journal", () => budget = new MaintenanceBudget(100, () => mono), () => {
    expire = AsyncLocalStorage.bind(() => { MaintenanceBudget.observeCancellation(); mono = 100; assert.throws(() => budget!.check()); });
    return pin(H2);
  });
  const result = waiter.then(() => { outcome = "fulfilled"; }, () => { outcome = "rejected"; });
  const sibling = pin("c".repeat(40));
  let drained: PromiseSettledResult<unknown>[] = [];
  try {
    try {
      await queued;
      await new Promise<void>(resolve => setImmediate(resolve));
      expire();
      await new Promise<void>(resolve => setImmediate(resolve));
      assert.equal(outcome, "rejected", "late journal waiter rejects while holder remains held");
      assert.equal(renames, 1);
    } finally {
      // Drain every pin before the fixture closes, even when one rejects.
      release();
      try { drained = await Promise.allSettled([holder, result, sibling]); } finally { budget?.dispose(); }
    }
    for (const settled of drained) if (settled.status === "rejected") throw settled.reason;
    assert.equal(renames, 2, "expired pin never writes");
    assert.deepEqual((await f.coordinator.inspect("run-1")).map(r => r.sourceSha).sort(), [H, "c".repeat(40)].sort());
  } finally { await f.close(); }
});

it("first cancellation inside freeze shares the flight budget through later maintenance", async () => {
  const f = await v2FrozenFixture();
  let mono = 0, observations = 0, builds = 0;
  const budget = new MaintenanceBudget(600_000, () => mono);
  const build = f.git.buildRecoveryCoverage!;
  Object.assign(f.client, { getRunOwnership: async () => ({
    status: "running", claim_generation: 8, inventory_guarded: true,
  }) });
  Object.assign(f.git, { buildRecoveryCoverage: async (...args: Parameters<typeof build>) => {
    assert.equal(MaintenanceBudget.current(), budget);
    builds++; mono += 200_000;
    return build(...args);
  } });
  f.state.status = "cancelled";
  try {
    const record = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", repoId: f.record.exactHoldBinding!.repoId,
      onCancellationObserved: () => { observations++; return budget; },
    });
    assert.ok(record);
    assert.equal(observations, 1);
    assert.equal(builds, 1);
    assert.equal(budget.remainingMs(), 400_000);
    mono = 600_000;
    assert.throws(() => MaintenanceBudget.run(budget, () => f.coordinator.operateFrozenInventory({
      record, barePath: f.context.barePath, defaultBranch: "main",
    })), /maintenance deadline/);
    assert.equal(f.order.includes("pack"), false);
    assert.equal(f.finals.length, 0);
  } finally { budget.dispose(); await f.close(); }
});

for (const mode of ["boot", "live"] as const) {
  it(`cancellation entry ${mode} reuses one exact attempt through Git and FINAL despite worker drift`, async () => {
    const f = await v2FrozenFixture();
    let mono = 0, factories = 0;
    const budget = new MaintenanceBudget(600_000, () => mono);
    const seen: string[] = [];
    const operationSignals: AbortSignal[] = [];
    const stage = (name: string) => {
      assert.equal(MaintenanceBudget.current(), budget);
      seen.push(name);
      mono += 50_000;
      f.state.now += seen.length % 2 ? 9_000_000 : -18_000_000;
    };
    const release = f.client.releaseRecoveryCustody;
    const pack = (f.git as unknown as HeldGit).checkpointPack!;
    Object.assign(f.git, {
      discoverOwedCandidates: async () => [],
      withRecoveryOperation: async (signal: AbortSignal, deadline: number, action: () => Promise<unknown>) => {
        assert.equal(deadline, Infinity);
        assert.equal(signal.aborted, false);
        // Pass ownership is installed before a cancellation observation creates its budget.
        if (MaintenanceBudget.current()) {
          stage("operation");
          operationSignals.push(signal);
        }
        return action();
      },
      checkpointPack: async (...args: Parameters<typeof pack>) => { stage("pack"); return pack(...args); },
    });
    Object.assign(f.client, {
      getRunOwnership: async () => { throw ownershipLost(); },
      releaseRecoveryCustody: async (...args: unknown[]) => {
        stage("FINAL");
        assert.ok(args[4] instanceof AbortSignal);
        assert.equal(args[4].aborted, false);
        operationSignals.push(args[4]);
        return release(...args);
      },
    });
    f.state.status = "cancelled";
    if (mode === "boot") f.state.ownGeneration = 7;
    const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => { factories++; return budget; } });
    try {
      if (mode === "boot") await coordinator.resumePending(undefined, [f.record]);
      else await coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: 1000 });
      assert.equal(factories, 1);
      assert.ok(seen.includes("pack")); assert.ok(seen.includes("FINAL"));
      assert.equal(f.order.includes("held"), true);
      mono = 600_000;
      assert.throws(() => budget.check(), /maintenance deadline/);
      assert.ok(operationSignals.length > 0);
      assert.ok(operationSignals.every(signal => signal.aborted), "all Git/FINAL signals retain the same attempt expiry");
    } finally { budget.dispose(); await f.close(); }
  });
}

it("cancellation entry expired boot queue is inert and a later pass gets a fresh attempt", async () => {
  const f = await v2FrozenFixture();
  let unblock!: () => void, entered!: () => void, scoped!: () => void;
  const blocked = new Promise<void>(resolve => { unblock = resolve; });
  const ready = new Promise<void>(resolve => { entered = resolve; });
  const active = new Promise<void>(resolve => { scoped = resolve; });
  let mono = 0, factories = 0;
  const budgets: MaintenanceBudget[] = [];
  const enumerate = f.git.enumerateOwedCandidates;
  Object.assign(f.git, {
    enumerateOwedCandidates: async () => { entered(); await blocked; return enumerate(); },
    withRecoveryOperation: async (_signal: AbortSignal, deadline: number, action: () => Promise<unknown>) => {
      assert.equal(deadline, Infinity);
      if (MaintenanceBudget.current()) scoped();
      return action();
    },
  });
  const holder = f.coordinator.freezeInventory({ context: f.context, currentSha: H, defaultBranch: "main" });
  await ready;
  f.state.status = "cancelled";
  const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
    factories++; const b = new MaintenanceBudget(600_000, () => mono); budgets.push(b); return b;
  } });
  try {
    const pending = coordinator.resumePending(undefined, [f.record]);
    await active;
    await new Promise<void>(resolve => setImmediate(resolve));
    mono = 600_000;
    assert.throws(() => budgets[0]!.check(), /maintenance deadline/);
    await assert.rejects(pending, /maintenance deadline/);
    assert.equal(f.order.includes("held"), false);
    assert.equal(f.finals.length, 0); assert.equal(f.state.pinDeletes, 0);
    unblock(); await holder;
    await coordinator.resumePending(undefined, [f.record]);
    assert.equal(factories, 2);
    assert.equal(f.order.includes("held"), true);
  } finally { unblock(); await holder; for (const b of budgets) b.dispose(); await f.close(); }
});

it("cancellation entry does not renew an expired inherited attempt", async () => {
  const f = await v2FrozenFixture();
  let mono = 0, factories = 0;
  const budget = new MaintenanceBudget(1, () => mono);
  const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => { factories++; return new MaintenanceBudget(); } });
  try {
    await MaintenanceBudget.run(budget, async () => {
      mono = 1;
      await assert.rejects(coordinator.resumePending(undefined, [f.record]), /maintenance deadline/);
    });
    assert.equal(factories, 0); assert.equal(f.order.length, 0);
  } finally { budget.dispose(); await f.close(); }
});

for (const mode of ["boot", "live"] as const) {
  it(`cancellation handoff ${mode} keeps cumulative expiry across materialization and repeated records`, async () => {
    const f = await v2FrozenFixture();
    let mono = 0, factories = 0;
    f.state.status = "cancelled";
    // Cancellation first appears in the inactive recheck, after the entry read was running.
    const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
    let reads = 0;
    Object.assign(f.client, { getExactRecoveryHold: async () => {
      const result = await exact("run-1", 7, f.record.exactHoldBinding!);
      return ++reads === 1 ? { ...result!, run_status: "running" } : result;
    } });
    const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
      factories++;
      return new MaintenanceBudget(600_000, () => mono);
    } });
    const materialize = coordinator.materializeBootInventory.bind(coordinator);
    Object.assign(coordinator, {
      materializeBootInventory: async (...args: Parameters<typeof materialize>) => {
        const records = await materialize(...args);
        mono = 600_000;
        return [...records, f.record];
      },
    });
    try {
      await coordinator.snapshotOwedInventory();
      if (mode === "boot") await assert.rejects(coordinator.resumePending(undefined, [f.record, f.record], true), /maintenance deadline/);
      else await coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: 1000 });
      assert.equal(factories, 1);
      assert.equal(f.order.includes("pack"), false);
      assert.equal(f.finals.length, 0);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

it("cancellation transition from running entry to exact terminal starts budget before new pack or FINAL", async () => {
  const f = await v2FrozenFixture();
  let mono = 0, factories = 0, reads = 0;
  const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
  Object.assign(f.client, {
    getExactRecoveryHold: async () => {
      f.state.status = ++reads === 1 ? "running" : "cancelled";
      return exact("run-1", 7, f.record.exactHoldBinding!);
    },
  });
  const range = (f.git as unknown as HeldGit).resolveCheckpointRange!;
  Object.assign(f.git, {
    resolveCheckpointRange: async (...args: Parameters<typeof range>) => {
      assert.ok(MaintenanceBudget.current(), "the first terminal read activates the existing continuation");
      const result = await range(...args);
      mono = 600_000;
      return result;
    },
  });
  const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
    factories++; return new MaintenanceBudget(600_000, () => mono);
  } });
  try {
    await assert.rejects(coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" }), /maintenance deadline/);
    assert.equal(factories, 1);
    assert.equal(f.order.includes("pack"), false);
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

it("maintenance expiry after held ACK journal completion cannot notify release or delete pins", async () => {
  const f = await v2FrozenFixture();
  let now = 0, released = 0;
  const budget = new MaintenanceBudget(600_000, () => now);
  const write = f.coordinator["writeRecordUnlocked"].bind(f.coordinator);
  Object.assign(f.coordinator, {
    onAuthoritativeGenerationReleased: () => { released++; },
    writeRecordUnlocked: async (...args: Parameters<typeof write>) => {
      await write(...args);
      if (args[0].finalAcknowledged) now = 600_000;
    },
  });
  try {
    await assert.rejects(MaintenanceBudget.run(budget, () => f.operate()), /maintenance deadline/);
    assert.equal(released, 0, "expiry after the join cannot create a cleanup hint");
    assert.equal(f.state.pinDeletes, 0);
  } finally { budget.dispose(); await f.close(); }
});

it("M3 remembered held scan finding survives restart and a later clean scan", async () => {
  const f = await v2FrozenFixture();
  try {
    f.state.failProduce = true;
    Object.assign(f.git, { secretScanCheckpointRange: async () => ({ trusted: true, findings: [{ commit: H }] }) });
    await f.operate();
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.heldPolicy?.blocked, true);
    Object.assign(f.git, { secretScanCheckpointRange: async () => ({ trusted: true, findings: [] }) });
    await f.make(true).resumePending(undefined, [f.record]);
    assert.equal(f.order.includes("held"), false);
  } finally { await f.close(); }
});

it("V1 deferred failed inventory without held policy archives the same frozen record", async () => {
  const f = await fixture(true);
  let heldCalls = 0;
  Object.assign(f.client, {
    hasHeldPublicationV2: () => false,
    publishHeld: async () => { heldCalls++; throw new Error("missing policy cannot authorize held publication"); },
  });
  // Include a second owed root so archiving only the current head cannot pass.
  f.state.candidates.push({ sha: H2, pinRef: "refs/owed/b", contexts: [structuredClone(f.context)] });
  f.state.ancestors.add(H2);
  try {
    const record = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main",
    });
    assert.ok(record);
    assert.equal(record.heldPolicy, undefined);
    assert.equal(f.state.produced, 0, "capture was deferred at freeze");
    const aggregates = structuredClone(f.aggregates);
    assert.deepEqual(aggregates, [[H, H2]]);
    const result = await f.coordinator.operateFrozenInventory({
      record, barePath: f.context.barePath, defaultBranch: "main",
    }, { foreground: true, terminal: { status: "failed" } });
    assert.equal(result.state, "uploaded");
    assert.equal(result.captureId, record.captureId);
    assert.equal(heldCalls, 0);
    assert.equal(f.state.produced, 1);
    assert.equal(f.state.uploads, 1);
    for (const roots of f.aggregates) assert.deepEqual(roots, aggregates[0], "coverage revalidation keeps every frozen root");
    assert.deepEqual(f.reserveKeys, [record.captureId]);
    assert.deepEqual(f.finals, [[record.runId, record.generation, undefined, {
      kind: "archive", capture_id: "server-1", source_sha: record.sourceSha,
      coverage_digest: record.coverageDigest,
    }]]);
    const [saved] = await f.coordinator.inspect(record.runId);
    assert.ok(saved);
    assert.equal(saved.captureId, record.captureId);
    assert.equal(saved.sourceSha, record.sourceSha);
    assert.equal(saved.coverageDigest, record.coverageDigest);
    assert.deepEqual(saved.originalRoots, record.originalRoots);
    assert.equal(saved.finalAcknowledged, true);
  } finally { await f.close(); }
});

for (const foreground of [false, true]) {
  it(`B exact terminal observation survives ownership drift foreground=${foreground}`, async () => {
    const f = await v2FrozenFixture();
    try {
      Object.assign(f.client, { getRunOwnership: async () => { throw ownershipLost(); } });
      const result = await f.coordinator.operateFrozenInventory({
        record: f.record, barePath: f.context.barePath, defaultBranch: "main",
      }, { foreground, terminal: foreground ? { status: "failed" } : undefined });
      assert.equal(result.held, "acked");
      assert.ok(f.order.includes("held"));
      assert.equal(f.state.produced, 0);
    } finally { await f.close(); }
  });
}

for (const invalid of ["generation", "status", "repo"] as const) {
  it(`B foreground refuses held publication on exact observation ${invalid} mismatch`, async () => {
    const f = await v2FrozenFixture();
    try {
      const observe = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
      Object.assign(f.client, { getExactRecoveryHold: async () => {
        const exact = await observe(f.record.runId, f.record.generation!, f.record.exactHoldBinding!);
        return { ...exact, ...(invalid === "generation" ? { generation: 8 } :
          invalid === "status" ? { run_status: "running" } : { repo_id: "foreign" }) };
      } });
      await f.coordinator.operateFrozenInventory({
        record: f.record, barePath: f.context.barePath, defaultBranch: "main",
      }, { foreground: true, terminal: { status: "failed" } });
      assert.equal(f.order.includes("held"), false);
    } finally { await f.close(); }
  });
}

for (const readback of ["created", "create_unknown", "refused", "pack_invalid", "mismatch", "settled"]) {
  it(`B unknown create restart readback ${readback} preserves the invocation fence`, async () => {
    const f = await v2FrozenFixture();
    try {
      let sends = 0, reads = 0;
      Object.assign(f.client, {
        publishHeld: async (run: string, gen: number, tip: string, digest: string, pack: Buffer) => {
          assert.equal(gen, f.record.generation);
          assert.equal(tip, f.record.sourceSha);
          assert.equal(digest, f.record.coverageDigest);
          if (pack.length) { sends++; throw new Error("lost create response"); }
          reads++;
          if (readback === "pack_invalid") return { ok: false, httpStatus: 400, reason: "pack_invalid" };
          return { ok: true, body: {
            publication_id: "00000000-0000-4000-8000-000000000009",
            ref: `refs/uzi-held/${run}/${gen}`,
            tip: readback === "mismatch" ? H2 : tip,
            state: readback === "mismatch" ? "created" : readback,
            ...(readback === "refused" ? { reason: "create_refused" } : {}),
          } };
        },
      });
      assert.equal((await f.operate()).held, "kept");
      assert.equal((await f.coordinator.inspect("run-1"))[0]?.heldCreateUncertain, true);
      const before = [...f.order];
      if (readback === "settled") f.setHold("discarded");
      const restarted = f.make(true);
      await restarted.resumePending(undefined, [f.record]);
      assert.equal(sends, readback === "pack_invalid" ? 2 : 1);
      assert.equal(reads, readback === "settled" ? 0 : 1);
      if (readback !== "pack_invalid") assert.deepEqual(f.order.filter(x => x !== "archive"), before);
      if (readback === "created") {
        assert.equal((f.finals[0]?.[3] as RecoveryFinalDisposition)?.kind, "held_publication");
      } else if (readback === "refused") {
        assert.equal(f.state.produced, 1);
      } else {
        assert.equal(f.state.produced, 0);
        assert.equal(f.finals.length, 0);
        assert.equal((await restarted.inspect("run-1"))[0]?.heldCreateUncertain, true);
      }
    } finally { await f.close(); }
  });
}


for (const hold of ["open", "discarded", "unknown"] as const) {
  it(`M4 saved held FINAL definitive refusal keeps archive fallback with hold ${hold}`, async () => {
    const f = await v2FrozenFixture();
    try {
      f.state.finalError = new Error("initial FINAL unavailable");
      await f.operate();
      const saved = (await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === f.record.captureId)!;
      assert.equal(saved.finalRequest?.disposition.kind, "held_publication");
      assert.equal(f.order.filter(x => x === "held").length, 1);
      f.state.finalError = undefined;
      const release = f.client.releaseRecoveryCustody;
      Object.assign(f.client, {
        releaseRecoveryCustody: async (...args: Parameters<typeof release>) => {
          if ((args[3] as RecoveryFinalDisposition | undefined)?.kind !== "held_publication") return release(...args);
          f.setHold(hold);
          return { run_id: args[0], generation: args[1], released: false, holds_released: 0,
            retained: true, reason: "held_publication_ref_missing" };
        },
        publishHeld: async () => {
          f.order.push("held");
          throw new TypeError("held retry transport unavailable");
        },
      });
      await f.make(true).resumePending(undefined, [saved]);
      assert.equal(f.state.produced, hold === "open" ? 1 : 0,
        "definitive FINAL refusal must reach archive fallback only while the exact hold is open");
      assert.equal(f.order.filter(x => x === "held").length, 1, "saved FINAL fallback must not republish held work");
      const after = (await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === saved.captureId)!;
      assert.equal(after.finalAcknowledged === true, hold === "open", "only the actual archive FINAL ACK grants release");
      if (hold === "open") {
        assert.equal(after.captureId, saved.captureId);
        assert.equal(after.sourceSha, saved.sourceSha);
        assert.equal(after.coverageDigest, saved.coverageDigest);
        assert.equal((f.finals.at(-1)?.[3] as RecoveryFinalDisposition)?.kind, "archive");
      } else {
        assert.equal(f.state.uploads, 0);
        assert.equal(f.state.pinDeletes, 0);
      }
    } finally { await f.close(); }
  });
}

for (const answer of ["refused", "invoked", "create_unknown", "503", "malformed"] as const) {
  it(`B V2 initial create ${answer} preserves protocol-specific fallback`, async () => {
    const f = await v2FrozenFixture();
    try {
      Object.assign(f.client, { publishHeld: async (run: string, gen: number, tip: string) => {
        if (answer === "503") return { ok: false, httpStatus: 503, reason: "forge_unavailable" };
        if (answer === "malformed") return { ok: false, reason: "malformed_response" };
        return { ok: true, body: {
          publication_id: "00000000-0000-4000-8000-000000000009",
          ref: `refs/uzi-held/${run}/${gen}`, tip, state: answer,
          ...(answer === "refused" ? { reason: "create_refused" } : {}),
        } };
      } });
      await f.operate();
      const saved = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(saved.captureId, f.record.captureId);
      assert.equal(saved.sourceSha, f.record.sourceSha);
      assert.equal(saved.coverageDigest, f.record.coverageDigest);
      assert.equal(f.state.produced, answer === "refused" ? 1 : 0);
      assert.equal(saved.heldCreateUncertain, answer !== "refused");
      if (answer === "refused") {
        assert.equal(saved.finalAcknowledged, true, "the complete archive fallback has its own authoritative FINAL");
        assert.equal((f.finals[0]?.[3] as RecoveryFinalDisposition)?.kind, "archive");
      } else {
        assert.notEqual(saved.finalAcknowledged, true);
        assert.equal(f.finals.length, 0, "uncertain create cannot mint FINAL or ACK");
      }
    } finally { await f.close(); }
  });
}

it("B throwing pack stream waits for controlled child exit", async () => {
  const f = await v2FrozenFixture();
  try {
    let release!: (code: number) => void;
    let failed!: () => void;
    const streamFailed = new Promise<void>(resolve => { failed = resolve; });
    const exited = new Promise<number>(resolve => { release = resolve; });
    const pack = new Readable({ read() { failed(); this.destroy(new Error("stream failed")); } });
    Object.assign(f.git, { checkpointPack: async () => ({ tipOid: H, pack, exited }) });
    let settled = false, cancelled = 0;
    Object.assign(f.git, { checkpointPack: async () => ({ tipOid: H, pack, exited, cancel: () => { cancelled++; } }) });
    const preparing = prepareFrozenHeld({ literals: [], git: f.git as unknown as HeldGit,
      barePath: f.context.barePath, branch: f.record.branch, sourceSha: H,
      policy: f.record.heldPolicy!, deadlineMs: 1000 });
    const checked = assert.rejects(preparing, /stream failed/).then(() => { settled = true; });
    await streamFailed;
    await new Promise<void>(resolve => setImmediate(resolve));
    assert.equal(settled, false);
    assert.equal(pack.destroyed, true);
    const stopRequested = cancelled;
    release(1);
    await checked;
    assert.equal(stopRequested, 1, "abandonment requests cancellation before waiting for close");
  } finally { await f.close(); }
});


for (const mode of ["boot", "live"] as const) {
  for (const refusal of ["none", "source proof", "unknown create", "FINAL refusal"] as const) {
    it(`M4 completed ISSUE current receipt earlier available thin NO receipt ${mode}/${refusal}`, async () => {
      const f = await v2FrozenFixture("issue", true);
      try {
        const runId = f.context.runId;
        f.state.status = "completed";
        f.state.thin = true;
        await f.capture(f.record);
        const earlier = (await f.coordinator.inspect(runId)).find(r => r.generation === 7)!;
        assert.equal(earlier.state, "uploaded");
        assert.equal(earlier.selfContained, false);
        assert.equal(earlier.completionReceipt, undefined);
        assert.equal(earlier.finalRequest, undefined);
        assert.equal(f.committedReceipts.size, 0);
        const captureBefore = structuredClone([...f.captures]);
        const bytes = await fs.readFile(earlier.bundlePath!);
        const listHolds = f.client.listRecoveryHolds;
        const uuid = "00000000-0000-4000-8000-000000000002";
        f.client.listRecoveryHolds = async () => ({ run_id: runId, holds: [
          { hold_id: uuid, generation: 8, inventory_guarded: true, has_available_capture: false },
          ...(await listHolds()).holds,
        ] });
        await f.coordinator.pin({ runId, generation: 8, kind: "issue", branch: "task",
          sourceSha: H2, inventoryGuarded: true });
        assert.equal(await f.coordinator.persistCompletionReceipt({
          hold_id: uuid, run_id: runId, owner_id: uuid, worker_id: uuid, generation: 8,
          final_head: H2, repo_id: f.record.exactHoldBinding!.repoId, connection_id: uuid,
          project_id: 1, forge_type: "github", base_url: "https://example.com",
          branch: "task", mr_iid: 1, observed_branch_head: H2,
        }), true);
        // The current receipt closed its own hold; only the predecessor remains open.
        f.client.listRecoveryHolds = listHolds;
        const current = (await f.coordinator.inspect(runId)).find(r => r.generation === 8)!;
        if (refusal === "source proof") f.state.sourceProofRefused = true;
        if (refusal === "unknown create") Object.assign(f.client, {
          publishHeld: async () => { f.order.push("held"); throw new Error("unknown create"); },
        });
        if (refusal === "FINAL refusal") f.state.finalError = new Error("FINAL unavailable");
        // Keep discovery focused on the existing immutable snapshot, as a boot journal replay does.
        Object.assign(f.git, { discoverOwedCandidates: async () => [] });
        const restarted = f.make(true);
        if (mode === "boot") await restarted.resumePending();
        else await restarted.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
        const records = await restarted.inspect(runId);
        assert.deepEqual(records.find(r => r.generation === 8), current, "current receipt remains byte-for-byte authority");
        const saved = records.find(r => r.captureId === earlier.captureId)!;
        assert.ok(saved);
        assert.equal(saved.sourceSha, earlier.sourceSha);
        assert.equal(saved.coverageDigest, earlier.coverageDigest);
        assert.equal(saved.completionReceipt, undefined, "current receipt never covers earlier generation");
        assert.deepEqual([...f.captures], captureBefore, "available thin manifest is frozen on the same record");
        assert.deepEqual(await fs.readFile(earlier.bundlePath!), bytes);
        assert.equal(f.reserves(), 1, "no replacement capture");
        assert.equal(f.state.produced, 1, "no extra archive");
        assert.equal(f.state.uploads, 1);
        if (refusal === "none") {
          assert.ok(f.order.includes("held"), "earlier generation must publish held despite current receipt");
          assert.equal(f.finals.length, 1);
          assert.equal(f.finals[0]![0], runId);
          assert.equal(f.finals[0]![1], 7, "FINAL targets exact earlier generation");
          assert.deepEqual(f.committedReceipts.get(7), {
            kind: "held_publication", publication_id: "00000000-0000-4000-8000-000000000009",
            source_sha: earlier.sourceSha, coverage_digest: earlier.coverageDigest,
          });
          assert.equal(saved.finalAcknowledged, true);
          assert.equal(f.state.open, false);
        } else {
          assert.equal(saved.finalAcknowledged, undefined, "refusal never fabricates ACK");
          assert.equal(f.committedReceipts.size, 0);
          assert.equal(f.state.open, true, "refusal keeps earlier custody");
          assert.equal(f.state.pinDeletes, 0);
          assert.equal(f.finals.length, refusal === "FINAL refusal" ? 1 : 0);
        }
      } finally { await f.close(); }
    });
  }
}

for (const kind of ["ci_fix", "prompt", "task"] as const) {
  it(`M4 completed independent ${kind} self-contained archive FINAL`, async () => {
    const f = await v2FrozenFixture(kind, true);
    try {
      f.state.status = "completed";
      await f.make(true).resumePending();
      assert.deepEqual(f.order, ["archive"]);
      assert.equal(f.finals.length, 1);
      assert.equal(f.finals[0]![1], 7);
      assert.equal(f.committedReceipts.get(7)?.kind, "archive");
      assert.equal(f.state.open, false);
    } finally { await f.close(); }
  });
}


for (const [kind, refusal] of [["ci_fix", "quota"], ["prompt", "oversize"], ["task", "thin"]] as const) {
  it(`M4 completed independent ${kind} ${refusal} falls back to exact held FINAL`, async () => {
    const f = await v2FrozenFixture(kind, true);
    try {
      f.state.status = "completed";
      if (refusal === "thin") f.state.thin = true;
      else f.state.reserveError = new RequestError("POST", "/reserve",
        refusal === "quota" ? 429 : 413, JSON.stringify({ reason: refusal }));
      await f.make(true).resumePending();
      assert.ok(f.order.indexOf("archive") < f.order.indexOf("held"));
      assert.equal(f.finals.length, 1);
      assert.equal(f.finals[0]![1], 7);
      assert.deepEqual(f.committedReceipts.get(7), {
        kind: "held_publication", publication_id: "00000000-0000-4000-8000-000000000009",
        source_sha: f.record.sourceSha, coverage_digest: f.record.coverageDigest,
      });
      assert.equal(f.state.open, false);
    } finally { await f.close(); }
  });
}

for (const refusal of ["empty roots without source proof", "unverified head"] as const) {
  it(`M4 completed earlier thin ${refusal} cannot manufacture empty proof or ACK`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "completed";
      f.state.thin = true;
      await f.capture(f.record);
      const before = (await f.coordinator.inspect(f.context.runId))[0]!;
      if (refusal === "empty roots without source proof") {
        f.state.candidates = [];
        f.state.sourceProofRefused = true;
      } else f.state.cloneReadable = false;
      await f.make(true).resumePending();
      const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(saved.captureId, before.captureId);
      assert.equal(saved.finalAcknowledged, undefined);
      assert.equal(f.finals.length, 0);
      assert.equal(f.order.includes("held"), false);
      assert.equal(f.state.open, true);
      assert.equal(f.state.pinDeletes, 0);
      assert.equal(f.state.produced, 1);
    } finally { await f.close(); }
  });
}

for (const providerKeyScan of [true, undefined] as const) {
  it(`persisted held policy restart ${providerKeyScan ? "provider marker" : "vendor control"} without RAM snapshot`, async () => {
    const f = await v2FrozenFixture("issue", true, {}, providerKeyScan);
    try {
      // A private archive is unscanned and may upload; it cannot replace held publication proof.
      f.state.thin = true;
      const candidates = structuredClone(f.state.candidates);
      const identity = (record: RecoveryRecord) => ({
        captureId: record.captureId, generation: record.generation, sourceSha: record.sourceSha,
        coverageDigest: record.coverageDigest, originalRoots: record.originalRoots,
        originalSourceSha: record.originalSourceSha, exactHoldBinding: record.exactHoldBinding,
      });
      const original = identity(f.record);
      const disk = () => fs.readFile(path.join(f.root, "journal", f.record.runId,
        f.record.captureId + ".json"), "utf8").then(bytes => JSON.parse(bytes) as RecoveryRecord);
      const restarted = f.make(true);
      const saved = (await restarted.inspect(f.record.runId))[0]!;
      assert.deepEqual(identity(saved), original);
      assert.deepEqual(identity(await disk()), original);
      assert.equal(saved.heldPolicy?.providerKeyScan, providerKeyScan);
      assert.equal((await disk()).heldPolicy?.providerKeyScan, providerKeyScan);
      if (!providerKeyScan) assert.equal(Object.hasOwn(saved.heldPolicy!, "providerKeyScan"), false);

      await restarted.resumePending();
      const after = (await restarted.inspect(f.record.runId))[0]!;
      assert.deepEqual(identity(after), original);
      if (providerKeyScan) {
        assert.deepEqual(f.order.filter(step => step !== "archive"), ["range"],
          "missing provider forms must stop before the vendor scan and publication");
        assert.equal(after.finalRequest, undefined);
        assert.equal(after.finalAcknowledged, undefined);
        assert.equal(f.finals.length, 0);
        assert.equal(f.state.pinDeletes, 0);
        assert.deepEqual(f.state.candidates, candidates);
        assert.equal(f.state.open, true);

        const second = f.make(true);
        await second.resumePending();
        const retained = (await second.inspect(f.record.runId))[0]!;
        assert.deepEqual(identity(retained), original);
        assert.deepEqual(identity(await disk()), original);
        assert.equal(retained.heldPolicy?.providerKeyScan, true);
        assert.equal((await disk()).heldPolicy?.providerKeyScan, true);
        assert.equal(retained.finalRequest, undefined);
        assert.equal(retained.finalAcknowledged, undefined);
        assert.deepEqual(f.order.filter(step => step !== "archive"), ["range", "range"]);
        assert.equal(f.finals.length, 0);
        assert.equal(f.state.pinDeletes, 0);
        assert.deepEqual(f.state.candidates, candidates);
        assert.equal(f.state.open, true);
      } else {
        assert.deepEqual(f.order.filter(step => step !== "archive"),
          ["range", "scan", "workflow", "ci", "pack", "held"]);
        assert.equal(f.finals.length, 1);
        assert.equal(f.finals[0]![1], original.generation);
        assert.equal((f.finals[0]![3] as RecoveryFinalDisposition).kind, "held_publication");
        assert.equal(after.finalRequest?.disposition.kind, "held_publication");
        assert.equal(after.finalAcknowledged, true);
        assert.equal(f.state.open, false);
      }
    } finally { await f.close(); }
  });
}

for (const status of ["failed", "cancelled", "completed"]) {
  for (const kind of ["issue", "ci_fix", "prompt", "task"] as const) {
    it(`M3 V2 live older generation ${status}/${kind} uses same frozen record and correct order`, async () => {
      const f = await v2FrozenFixture(kind);
      try {
        f.state.status = status;
        f.state.thin = true;
        await f.make(true).resumePending(undefined, [f.record]);
        assert.equal(f.order.includes("held"), true);
        assert.equal(f.order.includes("archive"), status === "completed");
        if (status === "completed") assert.ok(f.order.indexOf("archive") < f.order.indexOf("held"));
        assert.deepEqual(f.order.filter(x => x !== "archive"), ["range", "scan", "workflow", "ci", "pack", "held"]);
        assert.equal(f.finals[0]?.[1], 7);
        assert.equal((f.finals[0]?.[3] as RecoveryFinalDisposition)?.kind, "held_publication");
      } finally { await f.close(); }
    });
  }
}

for (const refusal of ["local oversize", "typed quota", "typed oversize", "raw 413", "unverified", "self contained"]) {
  it(`M3 completed archive fallback requires typed refusal or thin capture: ${refusal}`, async () => {
    const f = await v2FrozenFixture();
    try {
      f.state.status = "completed";
      if (refusal === "local oversize") f.state.oversized = true;
      if (refusal === "unverified") f.state.failProduce = true;
      if (refusal === "typed quota") f.state.reserveError = new RequestError("POST", "/reserve", 429,
        JSON.stringify({ reason: "quota" }));
      if (refusal === "typed oversize") f.state.reserveError = new RequestError("POST", "/reserve", 413,
        JSON.stringify({ reason: "oversize" }));
      if (refusal === "raw 413") f.state.reserveError = new RequestError("POST", "/reserve", 413, "too big");
      await f.operate();
      assert.equal(f.order.includes("held"), ["local oversize", "typed quota", "typed oversize"].includes(refusal));
      assert.equal(f.order[0], "archive");
      const saved = await f.coordinator.inspect("run-1");
      assert.ok(saved.length <= 1);
      for (const r of saved) assert.equal(r.captureId, f.record.captureId);
    } finally { await f.close(); }
  });
}

for (const stop of ["running", "unknown source", "changed coverage", "CI", "closed during scan", "unknown create", "legacy policy"]) {
  it(`M3 V2 held fails closed: ${stop}`, async () => {
    const f = await v2FrozenFixture();
    try {
      if (stop === "running") f.state.status = "running";
      if (stop === "unknown source") f.state.sourceRefused = true;
      if (stop === "changed coverage") f.state.candidates.push({ sha: H2, pinRef: "refs/new", contexts: [f.context] });
      if (stop === "CI") Object.assign(f.git, { changedFilesNoRenames: async () => [".custom-ci/build.yml"] });
      if (stop === "closed during scan") Object.assign(f.git, {
        secretScanCheckpointRange: async () => { f.setHold("discarded"); return { trusted: true, findings: [] }; },
      });
      if (stop === "unknown create") Object.assign(f.client, {
        publishHeld: async (_run: string, _gen: number, _tip: string, _digest: string, pack: Buffer) => {
          if (pack.length) f.order.push("held");
          throw new Error("lost create response");
        },
      });
      if (stop === "legacy policy") {
        // Fresh legacy fixture has no policy or exact binding and cannot become a weaker V2 producer.
        const legacy = await fixture();
        try {
          Object.assign(legacy.client, { hasHeldPublicationV2: () => true });
          const record = await legacy.freeze(); assert.ok(record);
          const result = await legacy.coordinator.operateFrozenInventory({
            record, barePath: legacy.context.barePath, defaultBranch: "main",
          });
          assert.equal(result.state, "uploaded", "missing held policy retains the existing guarded archive path");
          assert.equal(legacy.state.produced, 1);
        } finally { await legacy.close(); }
        return;
      }
      await f.operate();
      if (stop === "unknown create") {
        await f.operate();
        assert.equal(f.order.filter(x => x === "held").length, 1);
        assert.equal(f.state.produced, 0);
      } else assert.equal(f.order.includes("held"), false);
      if (stop === "closed during scan") assert.equal(f.state.produced, 0);
    } finally { await f.close(); }
  });
}

for (const closed of ["released", "discarded", "unknown"] as const) {
  it(`exact ${closed} hold stops held fallback and new archive without acknowledging FINAL`, async () => {
    const f = await fixture();
    try {
      const holdId = "00000000-0000-4000-8000-000000000007";
      const repoId = "00000000-0000-4000-8000-000000000008";
      let state: "open" | "released" | "discarded" | "unknown" = "open";
      Object.assign(f.client, {
        listRecoveryHolds: async () => ({ run_id: "run-1", holds: [{
          hold_id: holdId, generation: 7, inventory_guarded: true, has_available_capture: false,
        }] }),
        getExactRecoveryHold: async (_run: string, generation: number, expected: unknown) => {
          assert.equal(generation, 7);
          assert.deepEqual(expected, { holdId, repoId });
          return state === "unknown" ? undefined : {
            run_id: "run-1", hold_id: holdId, repo_id: repoId, generation: 7, state,
            original_worker_id: "original", original_worker_identity: "original",
            inventory_guarded: true, run_status: "failed", current_claim_generation: 8,
            claim_released: true,
            ...(state === "open" ? { live_worker_id: "original", live_run_id: "run-1" } : { release_evidence: state === "released" ? "archive" : "owner_discard", ...(state === "released" ? { final_receipt: { kind: "archive", capture_id: "00000000-0000-4000-8000-000000000010", source_sha: H2, coverage_digest: "c".repeat(64) } } : {}) }),
          };
        },
      });
      const record = await f.coordinator.freezeInventory({
        context: f.context, currentSha: H, defaultBranch: "main", repoId,
      });
      assert.ok(record);
      state = closed;
      assert.equal(await f.coordinator.releaseHeldPublication(record, "00000000-0000-4000-8000-000000000009"),
        closed === "unknown" ? "kept" : "settled");
      const outcome = await f.capture(record);
      assert.equal(outcome.held, closed === "unknown" ? "kept" : "settled");
      assert.equal(f.state.produced, 0);
      assert.equal(f.state.uploads, 0);
      assert.equal(f.finals.length, 0);
      const saved = (await f.coordinator.inspect("run-1"))[0]!;
      assert.deepEqual(saved.exactHoldBinding, { holdId, repoId });
      assert.equal(saved.finalAcknowledged, undefined);
      if (closed !== "unknown") assert.equal(saved.holdSettlement?.state, closed);
    } finally { await f.close(); }
  });
}


it("exact closed hold permits only the saved archive FINAL replay after ACK loss", async () => {
  const f = await fixture(false, os.tmpdir(), true);
  try {
    f.client.reconcileRecoveryCapture = async () => { throw new Error("reconciliation unavailable"); };
    const holdId = "00000000-0000-4000-8000-000000000007";
    const repoId = "00000000-0000-4000-8000-000000000008";
    Object.assign(f.client, {
      listRecoveryHolds: async () => ({ run_id: "run-1", holds: f.state.open ? [{
        hold_id: holdId, generation: 7, inventory_guarded: true, has_available_capture: false,
      }] : [] }),
      getExactRecoveryHold: async () => ({
        run_id: "run-1", hold_id: holdId, repo_id: repoId, generation: 7,
        state: f.state.open ? "open" : "released", inventory_guarded: true,
        original_worker_id: "original", original_worker_identity: "original",
        run_status: "failed", current_claim_generation: 7, claim_released: true,
        ...(f.state.open ? { live_worker_id: "original", live_run_id: "run-1" } :
          { release_evidence: "archive", final_receipt: structuredClone(f.committedReceipts.get(7)) }),
      }),
    });
    const record = await f.coordinator.freezeInventory({ context: f.context, currentSha: H, defaultBranch: "main", repoId });
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, undefined);
    f.state.loseAck = false;
    await f.make().resumePending();
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1], f.finals[0]);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
    assert.equal(f.reserves(), 1);
    assert.equal(f.state.uploads, 1);
  } finally { await f.close(); }
});

it("stub redrive wiring recaptures stale inventory and FINALs within the receipt window", async () => {
  const f = await fixture(true);
  try {
    f.state.finalError = new Error("API cut");
    f.state.sourceRefused = true;
    f.state.diagnostic = { check: "execution_tail_present" };
    const old = await f.freeze();
    assert.ok(old);
    await f.capture(old);
    f.state.sourceRefused = false;
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/new-work", contexts: [f.context] });
    f.state.ancestors.add(H2);
    const uploaded = (await f.coordinator.inspect("run-1"))[0]!;
    await f.coordinator.resumePending(undefined, [uploaded]);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.reason, "inventory_snapshot_changed");
    Object.assign(f.git, { recoveryRoot: path.join(f.root, "journal") });
    const runner = new RunRunner(f.client as never, f.git as never,
      () => { throw new Error("unreached executor"); }, f.log, 20, "local-worker-fixture", {
        now: () => f.state.now,
        recoveryLiveTiming: buildRecoveryLiveTiming("stub", f.log, { UZI_E2E_RECOVERY_FAST_REDRIVE: "1" }),
      });
    await runner.resumeLiveRecoveries(f.state.now);
    const recovery = (runner as unknown as { recovery: RecoveryCoordinator }).recovery;
    const fresh = (await recovery.inspect("run-1")).find(r => r.captureId !== old.captureId && r.state === "uploaded");
    assert.ok(fresh, "live discovery must recapture the changed inventory");
    assert.notEqual(fresh.coverageDigest, old.coverageDigest);
    assert.equal(fresh.finalAcknowledged, undefined, "cut still prevents FINAL");
    f.state.finalError = undefined;
    f.state.closeOnRelease = true;
    f.state.now += 5_000;
    await runner.resumeLiveRecoveries(f.state.now);
    assert.ok((await recovery.inspect("run-1")).some(r => r.captureId === fresh.captureId && r.finalAcknowledged),
      "next bounded pass must FINAL the fresh capture, not wait on production backoff");
    assert.equal(f.state.open, false);
    assert.equal(f.state.uploads, 2);
  } finally { await f.close(); }
});

for (const fast of [false, true]) {
it(`handoff receipt pacing preserves the uploaded task identity with cleanup backlog (${fast ? "stub clock" : "production clock"})`, async t => {
  const f = await fixture();
  try {
    const backlog = Array.from({ length: 20 }, (_, i) => `ack-${String(i).padStart(2, "0")}`);
    for (const runId of [...backlog, "fresh-task"]) {
      const context = { ...f.context, runId, kind: "task" as const };
      f.state.candidates = [{ sha: H, pinRef: `refs/owed/${runId}`, contexts: [context] }];
      const record = await f.coordinator.freezeInventory({ context, currentSha: H, defaultBranch: "main" });
      assert.ok(record);
      if (runId === "fresh-task") f.state.finalError = new Error("foreground tail withheld FINAL");
      await f.capture(record);
      if (runId !== "fresh-task") assert.ok((await f.coordinator.inspect(runId)).some(r => r.finalAcknowledged));
    }
    f.state.finalError = undefined;
    f.state.candidates = [];
    const timing = fast ? buildRecoveryLiveTiming("stub", f.log, { UZI_E2E_RECOVERY_FAST_REDRIVE: "1" }) : undefined;
    const live = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES, recoveryRoot: path.join(f.root, "journal"),
      workerToken: "local-worker-fixture", client: f.client as never, git: f.git as never,
      log: f.log, now: () => f.state.now, ...timing });
    const snapshot = live.snapshotBootRecords.bind(live);
    t.mock.method(live, "snapshotBootRecords", async () => (await snapshot())
      .sort((a, b) => Number(a.runId === "fresh-task") - Number(b.runId === "fresh-task")));
    const before = f.finals.length;
    const uploads = f.state.uploads;
    const started = f.state.now;
    const step = fast ? 1_000 : 30_000;
    const original = (await live.inspect("fresh-task")).find(r => r.coverageDigest)!;
    for (let pass = 0; pass < 5; pass++) {
      await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
      assert.equal(f.finals.length, before, `bounded queue still precedes this record at pass ${pass}`);
      f.state.now += step;
    }
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(f.finals.length, before + 1, "bounded passes eventually reach the unchanged archive");
    assert.equal(f.state.uploads, uploads);
    assert.equal(f.state.now - started, fast ? 5_000 : 150_000);
    const final = f.finals.at(-1)![3] as RecoveryFinalDisposition;
    assert.equal(final.kind, "archive");
    if (final.kind === "archive") {
      assert.equal(final.capture_id, original.serverCaptureId);
      assert.equal(final.source_sha, original.sourceSha);
      assert.equal(final.coverage_digest, original.coverageDigest);
    }
  } finally { await f.close(); }
});
}

it("pending-report ACK cleanup leaves every live-pass slot available for a fresh FINAL", async t => {
  const f = await fixture();
  try {
    const pending = new Set<string>();
    for (const runId of ["ack-1", "ack-2", "ack-3", "ack-4", "fresh"]) {
      const context = { ...f.context, runId };
      f.state.candidates = [{ sha: H, pinRef: `refs/owed/${runId}`, contexts: [context] }];
      await f.coordinator.pin({ runId, generation: 7, kind: "issue", branch: "task", sourceSha: H, inventoryGuarded: true });
      const record = await f.coordinator.freezeInventory({ context, currentSha: H, defaultBranch: "main" });
      assert.ok(record);
      if (runId === "fresh") f.state.finalError = new Error("FINAL transport unavailable");
      await f.capture(record);
      if (runId !== "fresh") {
        pending.add(runId);
        assert.ok((await f.coordinator.inspect(runId)).some(r => r.finalAcknowledged));
      }
    }
    f.state.finalError = undefined;
    f.state.candidates = [];
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
    const live = f.make(false, (runId, generation) => generation === 7 && pending.has(runId));
    // Pin the queue order independently of filesystem directory enumeration.
    // Every returned record still comes from the real authenticated journal reader.
    const snapshot = live.snapshotBootRecords.bind(live);
    t.mock.method(live, "snapshotBootRecords", async () => (await snapshot())
      .sort((a, b) => Number(a.runId === "fresh") - Number(b.runId === "fresh")));
    const before = f.finals.length;
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(f.finals.length, before + 1, "fresh FINAL must run in the first pass, ahead of four deferred ACKs");
    for (const runId of pending) assert.ok((await live.inspect(runId)).some(r => r.finalAcknowledged),
      "pending report retains its authenticated ACK");
    pending.clear();
    f.state.now += 30_000;
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    for (const runId of ["ack-1", "ack-2", "ack-3", "ack-4"]) assert.deepEqual(await live.inspect(runId), [],
      "report retirement makes deferred cleanup eligible again");
    assert.equal(f.finals.length, before + 1, "cleanup does not replay acknowledged FINALs");
  } finally { await f.close(); }
});

for (const failure of ["none", "bundle", "ack", "pins", "unreadable", "foreign", "uncovered", "attacker-path"] as const) {
  it(`M2 checked cleanup retains authority on ${failure} and retries without upload`, async t => {
    const f = await fixture();
    try {
      f.state.closeOnRelease = true;
      await f.coordinator.pin({ runId: "run-1", generation: 7, kind: "issue", branch: "task",
        sourceSha: H, inventoryGuarded: true });
      const record = await f.freeze();
      assert.ok(record);
      // Capture first with no helper: persisted ACK models a crash before local cleanup.
      await f.capture(record);
      const ack = (await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)!;
      assert.equal(ack.finalAcknowledged, true);
      assert.ok(ack.bundlePath);
      const journal = path.join(f.root, "journal", "run-1", ack.captureId + ".json");
      const saved = await fs.readFile(journal, "utf8");
      const roots = await f.coordinator.inspect("run-1");
      const source = roots.find(r => !r.coverageDigest)!;
      const sourceFile = path.join(f.root, "journal", "run-1", source.captureId + ".json");
      const sourceSaved = await fs.readFile(sourceFile, "utf8");
      const sign = async (file: string, payload: RecoveryRecord) => {
        const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
        const mac = createHmac("sha256", key).update(canonicalJson(payload)).digest("hex");
        await fs.writeFile(file, JSON.stringify({ ...payload, mac }));
      };
      if (failure === "unreadable") { await fs.unlink(sourceFile); await fs.mkdir(sourceFile); }
      if (failure === "foreign") await sign(sourceFile, { ...source, runId: "foreign" });
      if (failure === "uncovered") await sign(sourceFile, { ...source, sourceSha: H2 });
      const attacker = path.join(f.root, "attacker.bundle");
      if (failure === "attacker-path") {
        await fs.writeFile(attacker, "keep");
        await sign(journal, { ...ack, bundlePath: attacker });
      }
      let pins = 0, pinFailure = failure === "pins";
      Object.assign(f.git, { cleanupRecoveryGeneration: async () => {
        pins++;
        if (pinFailure) throw new Error("pin readback failed");
        return "removed";
      } });
      const originalUnlink = fs.unlink;
      let unlinkFailure = failure === "bundle" || failure === "ack";
      t.mock.method(fs, "unlink", async (file: Parameters<typeof fs.unlink>[0]) => {
        if (unlinkFailure && String(file) === (failure === "bundle" ? ack.bundlePath : journal))
          throw Object.assign(new Error("unlink failure"), { code: "EACCES" });
        return originalUnlink(file);
      });
      const reserves = f.reserves(), uploads = f.state.uploads, finals = f.finals.length;
      const restarted = f.make();
      await restarted.resumePending();
      if (failure !== "none") {
        assert.equal((await restarted.inspect("run-1")).find(r => r.captureId === ack.captureId)?.finalAcknowledged, true);
        assert.ok(await fs.stat(journal));
        if (["unreadable", "foreign", "uncovered", "attacker-path"].includes(failure)) assert.equal(pins, 0);
        if (failure === "unreadable") await fs.rmdir(sourceFile);
        if (["unreadable", "foreign", "uncovered"].includes(failure)) await fs.writeFile(sourceFile, sourceSaved);
        if (failure === "attacker-path") {
          assert.equal(await fs.readFile(attacker, "utf8"), "keep");
          await fs.writeFile(journal, saved);
        }
        pinFailure = false; unlinkFailure = false;
        f.state.now += 100_000;
        await restarted.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
      }
      assert.deepEqual(await restarted.inspect("run-1"), []);
      await assert.rejects(fs.stat(path.join(f.root, "journal", "run-1")), { code: "ENOENT" });
      assert.equal(f.reserves(), reserves);
      assert.equal(f.state.uploads, uploads);
      assert.equal(f.finals.length, finals);
    } finally { await f.close(); }
  });
}

for (const protection of ["quarantine", "execution", "during-pins"] as const) {
  it(`M2 ACK cleanup observes ${protection} source protection`, async () => {
    const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
    const f = await fixture();
    try {
      f.state.closeOnRelease = true;
      const record = await f.freeze();
      assert.ok(record);
      await f.capture(record);
      let executing = protection === "execution", calls = 0;
      Object.assign(f.git, { cleanupRecoveryGeneration: async () => {
        calls++;
        if (protection === "during-pins") executing = true;
        return "removed";
      } });
      const live = f.make();
      if (protection === "quarantine") latchResidueQuarantine({ cause: "cleanup fixture", site: "cleanup" }, nullLogger());
      await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => executing });
      assert.equal((await live.inspect("run-1"))[0]?.finalAcknowledged, true);
      const ack = (await live.inspect("run-1"))[0]!;
      assert.ok(await fs.stat(ack.bundlePath!));
      assert.equal(calls, protection === "during-pins" ? 1 : 0);
      resetResidueQuarantineForTests();
      executing = false;
      Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
      f.state.now += 100_000;
      await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => executing });
      assert.deepEqual(await live.inspect("run-1"), []);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.finals.length, 1);
    } finally { resetResidueQuarantineForTests(); await f.close(); }
  });
}

it("M2 multiple ACK cleanup keeps one covering authority through every source unlink", async t => {
  const f = await fixture();
  try {
    await f.coordinator.pin({ runId: "run-1", generation: 7, kind: "issue", branch: "task",
      sourceSha: H, inventoryGuarded: true });
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    const ack = (await f.coordinator.inspect("run-1")).find(r => r.finalAcknowledged)!;
    const copy = { ...ack, captureId: "second-ack",
      bundlePath: path.join(f.root, "journal", "run-1", "second-ack.bundle") };
    const dir = path.join(f.root, "journal", "run-1");
    const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
    await fs.writeFile(path.join(dir, copy.captureId + ".json"), JSON.stringify({ ...copy,
      mac: createHmac("sha256", key).update(canonicalJson(copy)).digest("hex") }));
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
    const unlink = fs.unlink;
    let failLast = true;
    const removed: string[] = [];
    t.mock.method(fs, "unlink", async (file: Parameters<typeof fs.unlink>[0]) => {
      if (String(file).endsWith(".json")) {
        const journals = await f.coordinator.inspect("run-1");
        assert.ok(journals.some(r => r.finalAcknowledged), "a covering ACK exists before every journal unlink");
        if (journals.length === 1 && failLast) throw new Error("last ACK unlink interruption");
        removed.push(String(file));
      }
      return unlink(file);
    });
    await assert.rejects(f.coordinator.forgetGeneration("run-1", 7), /last ACK unlink/);
    assert.equal((await f.coordinator.inspect("run-1")).length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
    assert.ok(!removed[0]!.endsWith(copy.captureId + ".json"), "non-ACK source journal goes first");
    failLast = false;
    await f.make().resumePending();
    assert.deepEqual(await f.coordinator.inspect("run-1"), []);
  } finally { await f.close(); }
});

it("M2 live ACK retry obeys pass cap and spacing without reserve or upload", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    let attempts = 0;
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => { attempts++; throw new Error("retry"); } });
    const live = f.make();
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(attempts, 1);
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(attempts, 1);
    f.state.now += 100_000;
    await live.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(attempts, 2);
    assert.equal(f.reserves(), 1);
    assert.equal(f.state.uploads, 1);
    assert.equal(f.finals.length, 1);
  } finally { await f.close(); }
});

it("M2 credential rejection still permits spaced local ACK cleanup", async () => {
  const f = await fixture();
  try {
    f.state.closeOnRelease = true;
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    f.state.open = true;
    f.state.holdGeneration = 8;
    f.state.ownGeneration = 8;
    const next = await f.coordinator.freezeInventory({
      context: { ...f.context, generation: 8 }, currentSha: H, defaultBranch: "main",
    });
    assert.ok(next);
    f.state.reserveError = new RequestError("POST", "/api/worker/recovery", 401, "unauthorized");
    await f.capture(next);
    const reserves = f.reserves(), uploads = f.state.uploads, finals = f.finals.length;
    let attempts = 0;
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => {
      attempts++;
      if (attempts === 1) throw new Error("local interruption");
      return "removed";
    } });
    const opts = { authenticatedAtMs: f.state.now, isExecuting: () => false };
    await f.coordinator.resumeLive(opts);
    assert.equal(attempts, 1, "same-age rejected credentials cannot block local ACKs");
    await f.coordinator.resumeLive(opts);
    assert.equal(attempts, 1, "local failure retains backoff");
    f.state.now += 100_000;
    await f.coordinator.resumeLive(opts);
    assert.equal(attempts, 2);
    assert.deepEqual((await f.coordinator.inspect("run-1")).map(r => r.generation), [8]);
    assert.equal(f.reserves(), reserves);
    assert.equal(f.state.uploads, uploads);
    assert.equal(f.finals.length, finals);
  } finally { await f.close(); }
});

it("M2 feature rollback cannot reopen an ACK-cleaned guarded journal", async () => {
  const f = await fixture();
  try {
    f.state.closeOnRelease = true;
    const record = await f.freeze();
    assert.ok(record);
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
    await f.capture(record);
    assert.deepEqual(await f.coordinator.inspect("run-1"), []);
    f.state.feature = false;
    const fresh = f.make();
    assert.equal(await fresh.pin({ runId: "run-1", generation: 7, kind: "issue",
      branch: "task", sourceSha: H, inventoryGuarded: true }), undefined);
    assert.deepEqual(await fresh.inspect("run-1"), []);
    assert.equal(f.reserves(), 1);
    assert.equal(f.state.uploads, 1);
  } finally { await f.close(); }
});

for (const closure of ["ACK", "discard"] as const) {
  it(`M2 delayed guarded pin cannot recreate a journal after ${closure}`, async () => {
    const f = await fixture();
    try {
      f.state.closeOnRelease = true;
      const record = await f.freeze();
      assert.ok(record);
      await f.capture(record);
      let entered!: () => void, release!: () => void;
      const enteredCleanup = new Promise<void>(resolve => { entered = resolve; });
      const finishCleanup = new Promise<void>(resolve => { release = resolve; });
      Object.assign(f.git, { cleanupRecoveryGeneration: async () => {
        entered();
        await finishCleanup;
        return "removed";
      } });
      const cleaning = f.coordinator.forgetGeneration("run-1", 7);
      await enteredCleanup;
      // This real writer queues behind the generation cycle and observes absence only
      // after cleanup. No persisted tombstone can rescue its creation re-check.
      const writer = f.make();
      const pinning = writer.pin({ runId: "run-1", generation: 7, kind: "issue",
        branch: "task", sourceSha: H, inventoryGuarded: true });
      release();
      await cleaning;
      assert.equal(await pinning, undefined);
      if (closure === "discard") {
        f.state.open = true;
        assert.ok(await writer.pin({ runId: "run-1", generation: 7, kind: "issue",
          branch: "task", sourceSha: H, inventoryGuarded: true }));
        // Owner discard grants no deletion authority, but closes fresh creation authority.
        f.state.open = false;
        await writer.forgetGeneration("run-1", 7);
        assert.equal((await writer.inspect("run-1")).length, 1);
      }
      await writer.snapshotOwedInventory();
      assert.deepEqual(await writer.materializeBootInventory(), []);
      assert.equal(f.reserves(), 1);
      assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

it("M2 successful persisted FINAL cleanup preserves sibling generations", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
    f.state.holdGeneration = 8;
    const sibling = await f.coordinator.pin({ runId: "run-1", generation: 8, kind: "issue", branch: "task",
      sourceSha: H2, inventoryGuarded: true });
    assert.ok(sibling);
    f.state.holdGeneration = 7;
    await f.capture(record);
    assert.deepEqual((await f.coordinator.inspect("run-1")).map(r => r.captureId), [sibling.captureId]);
    await assert.rejects(fs.stat(path.join(f.root, "journal", "run-1", record.captureId + ".bundle")), { code: "ENOENT" });
  } finally { await f.close(); }
});


it("review probe: a history of acknowledged generations does not cause exponential settlement work", async () => {
  const f = await fixture();
  try {
    f.state.closeOnRelease = true;
    const snapshot = await f.freeze();
    assert.ok(snapshot);
    await f.capture(snapshot);
    const template = (await f.coordinator.inspect("run-1"))[0]!;
    assert.equal(template.finalAcknowledged, true);
    const count = 12;
    const records = Array.from({ length: count }, (_, index) => ({
      ...structuredClone(template), captureId: `generation-${index + 1}`, generation: index + 1,
      coverageContext: { ...template.coverageContext!, generation: index + 1 },
    }));
    const inner = f.coordinator as unknown as {
      cleanupStateOf(records: RecoveryRecord[], generation: number): Promise<string>;
    };
    const cleanup = inner.cleanupStateOf.bind(inner);
    let calls = 0;
    inner.cleanupStateOf = (rs, generation) => { calls++; return cleanup(rs, generation); };
    assert.equal(await inner.cleanupStateOf(records, count), "acknowledged");
    assert.ok(calls <= count * count,
      `${calls} settlement evaluations for ${count} generations must not grow exponentially`);
  } finally { await f.close(); }
});

it("an initial guarded pin record does not stop a covering FINAL ACK from authorizing cleanup", async () => {
  const f = await fixture();
  try {
    f.state.closeOnRelease = true;
    await f.coordinator.pin({ runId: "run-1", generation: 7, kind: "issue", branch: "task", sourceSha: H, inventoryGuarded: true });
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal((await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)?.finalAcknowledged, true);
    assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "acknowledged");
  } finally { await f.close(); }
});

it("issue1924 an acknowledged older generation's source journal does not block a later FINAL", async () => {
  const f = await fixture();
  try {
    f.state.closeOnRelease = true;
    // Generation 5 archived its head H3 and was acknowledged; its unfrozen source journal stays on disk.
    const H3 = "c".repeat(40);
    f.state.ancestors.add(H3);
    f.state.holdGeneration = 5; f.state.ownGeneration = 8;
    const ctx5 = { ...f.context, generation: 5 };
    f.state.candidates = [{ sha: H3, pinRef: "refs/owed/a", contexts: [structuredClone(ctx5)] }];
    await f.coordinator.pin({ runId: "run-1", generation: 5, kind: "issue", branch: "task", sourceSha: H3, inventoryGuarded: true });
    const rec5 = await f.coordinator.freezeInventory({ context: ctx5, currentSha: H3, defaultBranch: "main" });
    assert.ok(rec5);
    await f.capture(rec5);
    assert.equal(await f.coordinator.inventoryCleanupState("run-1", 5), "acknowledged");
    // The run resumed as generation 7 and rewrote H3 away; H3 stays durable via the generation-5 archive.
    f.state.holdGeneration = 7; f.state.open = true; f.state.candidates = [];
    await f.coordinator.pin({ runId: "run-1", generation: 7, kind: "issue", branch: "task", sourceSha: H, inventoryGuarded: true });
    const rec7 = await f.coordinator.freezeInventory({ context: f.context, currentSha: H, defaultBranch: "main" });
    assert.ok(rec7);
    f.state.refused.set(H3, rec7.sourceSha); // the generation-7 archive does not contain H3
    await f.capture(rec7);
    assert.equal((await f.coordinator.inspect("run-1")).find(r => r.captureId === rec7.captureId)?.finalAcknowledged, true,
      "an older generation whose own FINAL is acknowledged must not block this generation's FINAL");
    assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "acknowledged",
      "a later FINAL accepted without the separately archived old head must authorize cleanup too");
  } finally { await f.close(); }
});

function ownershipLost() {
  return new RequestError("GET", "/api/worker/runs/" + "run-1/ownership", 404,
    JSON.stringify({ error: "run not found " + "for this worker" }), undefined, { complete: true, bytes: 41 });
}

it("issue1924 crossworker ownership404 archives all original roots under open hold", async () => {
  const f = await fixture();
  try {
    f.state.ownershipError = ownershipLost();
    const record = await f.freeze(H2);
    assert.ok(record);
    assert.deepEqual(record.originalRoots?.map(r => r.sha), [H]);
    assert.ok(f.aggregates.some(roots => roots.includes(H) && roots.includes(H2)));
    await f.capture(record);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
  } finally { await f.close(); }
});

for (const settled of [false, true]) {
  it(`issue1924 lost FINAL ACK foreign ownership404 closed hold exact replay settled=${settled}`, async () => {
    const f = await fixture();
    try {
      if (settled) { f.state.candidates = []; f.state.status = "completed"; }
      const record = settled ? await f.coordinator.freezeInventory({
        context: f.context, currentSha: H, defaultBranch: "main", settledEvidence: "publication",
      }) : await f.freeze();
      assert.ok(record);
      f.state.loseAck = true;
      await f.capture(record);
      assert.equal(f.finals.length, 1);
      const identity = (await f.coordinator.inspect("run-1"))[0]!.finalRequest;
      const reserves = f.reserves(), produced = f.state.produced;
      f.state.ownershipError = ownershipLost();
      f.state.loseAck = false;
      assert.equal(f.state.open, false);
      await f.make().resumePending(undefined, [record]);
      assert.equal(f.finals.length, 2);
      assert.deepEqual(f.finals[1], f.finals[0]);
      assert.deepEqual((await f.coordinator.inspect("run-1"))[0]!.finalRequest, identity);
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
      assert.equal(f.reserves(), reserves);
      assert.equal(f.state.produced, produced);
    } finally { await f.close(); }
  });
}

it("issue1924 ownership loss never mints publication or reopens closed hold", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.ownershipError = ownershipLost();
    assert.equal(await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main",
      settledEvidence: "publication", locallyQuiescent: true,
    }), undefined);
    f.state.open = false;
    assert.equal(await f.freeze(), undefined);
    assert.equal(f.reserves(), 0);
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

it("issue1924 invalid ownership route body network and HTTP failures never FINAL", async () => {
  for (const error of [
    new RequestError("GET", "/api/worker/runs/run-1/unknown", 404, ownershipLost().body),
    new RequestError("GET", ownershipLost().path, 404, '{"error":"unknown route"}'),
    new RequestError("GET", ownershipLost().path, 401, ownershipLost().body),
    new RequestError("GET", ownershipLost().path, 500, ownershipLost().body),
    new Error("network unavailable"),
  ]) {
    const f = await fixture();
    try {
      // Positive control: freeze while ownership is readable, so the record exists and the
      // FINAL boundary is reachable; only then does the injected error decide the outcome.
      const record = await f.freeze();
      assert.ok(record, "a frozen record exists before the error is injected");
      const reserves = f.reserves();
      f.state.ownershipError = error;
      // Drives the resume path, whose FINAL is gated by inactiveInventory (the ownership read).
      // captureAndUpload reaches the same gate through finalizeInventory, but it first uploads the
      // bundle (raising reserves), so asserting an unchanged reserve count would need resumePending
      // alone; both paths were checked to send no FINAL on each injected error.
      await f.make().resumePending(undefined, [record]).catch(() => undefined);
      assert.equal(f.finals.length, 0, "no FINAL is sent on an invalid ownership answer");
      assert.equal(f.reserves(), reserves);
      assert.notEqual((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
      assert.equal(f.state.open, true, "the hold stays open");
    } finally { await f.close(); }
  }
});

it("issue1924 a discovery that no longer returns a context drops it from the boot queue", async () => {
  const f = await fixture();
  try {
    await f.coordinator.snapshotOwedInventory();
    let holdReads = 0;
    Object.defineProperty(f.state, "open", { get: () => { holdReads++; return true; } });
    await f.coordinator.materializeBootInventory();
    const visited = holdReads;
    assert.ok(visited > 0, "the discovered context is visited");
    f.git.discoverOwedCandidates = async () => [];
    await f.coordinator.snapshotOwedInventory();
    await f.coordinator.materializeBootInventory();
    assert.equal(holdReads, visited, "a context whose pins are gone costs no further hold RPC");
  } finally { await f.close(); }
});

it("issue1924 a failed discovery keeps the queued contexts", async () => {
  const f = await fixture();
  try {
    await f.coordinator.snapshotOwedInventory();
    f.git.discoverOwedCandidates = async () => { throw new Error("unreadable refs"); };
    await assert.rejects(f.coordinator.snapshotOwedInventory());
    let holdReads = 0;
    Object.defineProperty(f.state, "open", { get: () => { holdReads++; return true; } });
    await f.coordinator.materializeBootInventory();
    assert.ok(holdReads > 0, "the retained context is still visited");
  } finally { await f.close(); }
});

it("issue1924 queue rotation survives repeated discovery so later contexts are not starved", async () => {
  const f = await fixture();
  try {
    const contexts = ["run-1", "run-2", "run-3"].map(runId => ({ ...f.context, runId }));
    f.git.discoverOwedCandidates = async () => contexts.map(context => ({
      context, candidates: structuredClone(f.state.candidates) }));
    const inner = f.coordinator as unknown as {
      liveMaxPerPass: number; client: { listRecoveryHolds(id: string): Promise<unknown> };
    };
    inner.liveMaxPerPass = 1;
    const visited: string[] = [];
    const list = inner.client.listRecoveryHolds.bind(inner.client);
    inner.client.listRecoveryHolds = async (id: string) => { visited.push(id); return list(id); };
    for (let pass = 0; pass < 3; pass++) {
      await f.coordinator.snapshotOwedInventory();
      await f.coordinator.materializeBootInventory();
    }
    assert.deepEqual([...new Set(visited)], ["run-1", "run-2", "run-3"]);
  } finally { await f.close(); }
});

it("issue1924 a symlinked ancestor of the recovery root still finalizes; a symlinked run directory does not", async () => {
  const outer = makeScratchRoot("inventory-link-");
  try {
    await fs.mkdir(path.join(outer, "real"));
    await fs.symlink(path.join(outer, "real"), path.join(outer, "link"), "dir");
    const f = await fixture(false, path.join(outer, "link"));
    try {
      const record = await f.freeze();
      assert.ok(record);
      await f.capture(record);
      assert.equal(f.finals.length, 1, "FINAL is sent although the data dir is reached through a symlink");
      assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "acknowledged");
      const runDir = path.join(f.root, "journal", "run-1");
      await fs.rename(runDir, runDir + "-moved");
      await fs.symlink(runDir + "-moved", runDir, "dir");
      await assert.rejects(f.coordinator.inventoryCleanupState("run-1", 7), /unsafe recovery directory/);
    } finally { await f.close(); }
  } finally { await fs.rm(outer, { recursive: true, force: true }); }
});

const sourceDiagnosticCauses = [
  "attribution_unreadable", "clone_ancestor_invalid", "clone_path_invalid",
  "clone_head_unreadable", "git_or_filesystem_error", "other",
] as const;

for (const cause of [...sourceDiagnosticCauses, undefined, "unknown/raw/error"]) {
  for (const actionTime of [false, true]) it(`#2507 fallback cause ${cause} actionTime=${actionTime} authenticates across restart`, async () => {
    const f = await fixture();
    try {
      const record = await f.freeze();
      assert.ok(record);
      let reads = 0;
      f.git.readInventoryCloneHeads = async () => ++reads === (actionTime ? 3 : 1)
        ? { kind: "unknown", cause } as never : { kind: "verified", heads: [], clones: [], foreignOwners: [] };
      const outcome = await f.capture(record);
      const normalized = sourceDiagnosticCauses.includes(cause as never) ? cause : "other";
      const reason = "inventory_source_not_quiescent:inventory_read_not_verified:" + normalized;
      assert.equal(outcome.reason, reason);
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(before.reason, reason);
      assert.equal(before.state, "uploaded");
      assert.equal(before.finalAcknowledged, undefined);
      assert.equal(f.state.open, true);
      assert.deepEqual(f.finals, []);
      assert.deepEqual(f.logs, [{ run_id: "run-1", generation: 7, capture_id: record.captureId,
        source_boundary_reason: "inventory_read_not_verified", inventory_read_cause: normalized }]);
      const restarted = f.make();
      assert.equal((await restarted.inspect("run-1"))[0]!.reason, reason, "fresh MAC-authenticated read");
      f.git.readInventoryCloneHeads = async () => ({ kind: "verified", heads: [], clones: [], foreignOwners: [] });
      await restarted.resumePending(undefined, [before]);
      const after = (await restarted.inspect("run-1"))[0]!;
      assert.equal(after.finalAcknowledged, true);
      assert.equal(after.reason, reason, "last failure survives success");
      for (const key of ["captureId", "serverCaptureId", "sourceSha", "checksum", "coverageDigest"] as const)
        assert.equal(after[key], before[key]);
      if (before.finalRequest) assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.reserves(), 1);
    } finally { await f.close(); }
  });
}

for (const original of [false, true]) for (const actionTime of [false, true]) {
  it(`#2507 boot refusal logs independently of writes original=${original} actionTime=${actionTime}`, async () => {
    const f = await fixture(true);
    try {
      if (original) await f.coordinator.pin({ runId: "run-1", generation: 7, kind: "issue",
        branch: "task", sourceSha: H, inventoryGuarded: true });
      await f.coordinator.snapshotOwedInventory();
      const before = await f.coordinator.inspect("run-1");
      f.state.diagnostic = { check: "inventory_read_not_verified", cause: "attribution_unreadable" };
      f.state.sourceRefused = !actionTime;
      f.state.sourceProofRefused = actionTime;
      assert.deepEqual(await f.coordinator.materializeBootInventory(), []);
      assert.deepEqual(f.logs, [{ run_id: "run-1", generation: 7,
        ...(original ? { capture_id: before[0]!.captureId } : {}),
        source_boundary_reason: "inventory_read_not_verified", inventory_read_cause: "attribution_unreadable" }]);
      const after = await f.make(true).inspect("run-1");
      if (original && !actionTime) {
        assert.equal(after[0]!.reason, "inventory_source_not_quiescent:inventory_read_not_verified:attribution_unreadable");
        assert.equal(after[0]!.captureId, before[0]!.captureId);
      } else assert.deepEqual(after, before, "outer passed or no original must not write");
      assert.deepEqual(f.finals, []);
    } finally { await f.close(); }
  });
}

for (const source of ["missing", "unknown", "malformed", "empty", "physical", "legacy"] as const) {
  it(`#2507 coordinator boundary ${source} preserves custody decisions`, async () => {
    const f = await fixture(source === "legacy");
    try {
      const record = await f.freeze();
      assert.ok(record);
      if (source === "missing") delete (f.git as { readInventoryCloneHeads?: unknown }).readInventoryCloneHeads;
      if (source === "unknown") f.state.cloneReadable = false;
      if (source === "malformed") f.git.readInventoryCloneHeads = async () => ({ kind: "verified", clones: [null] }) as never;
      if (source === "physical") f.git.readInventoryCloneHeads = async () => ({ kind: "verified", heads: [H],
        clones: [{ clonePath: "/fixture/clone", runId: "run-1", branch: "task" }], foreignOwners: [] }) as never;
      if (source === "legacy") f.state.sourceRefused = true;
      await f.capture(record);
      const retained = (await f.make().inspect("run-1"))[0]!;
      if (source === "empty") {
        assert.equal(retained.finalAcknowledged, true);
        assert.deepEqual(f.logs, []);
      } else {
        const check = source === "legacy" ? "inventory_source_not_quiescent" :
          source === "physical" || source === "malformed" ? "physical_sources_without_boundary" : "inventory_read_not_verified";
        assert.equal(retained.reason, source === "legacy" ? check : "inventory_source_not_quiescent:" + check +
          (check === "inventory_read_not_verified" ? ":other" : ""));
        assert.equal(f.logs[0]!.source_boundary_reason, check);
        assert.equal(f.finals.length, 0);
        assert.equal(f.state.open, true);
        assert.equal(retained.finalAcknowledged, undefined);
      }
    } finally { await f.close(); }
  });
}

for (const kind of ["issue", "mr_rework"] as const) for (const cause of sourceDiagnosticCauses)
  for (const finalRead of [false, true]) {
    it(`#2507 real runner to coordinator completed ${kind} cause=${cause} finalRead=${finalRead}`, async () => {
      const f = await fixture("runner");
      try {
        f.context.kind = kind;
        f.state.candidates[0]!.contexts = [structuredClone(f.context)];
        f.state.status = "completed";
        const record = await f.freeze();
        assert.ok(record);
        let reads = 0;
        f.git.readInventoryCloneHeads = async () => ++reads === (finalRead ? 2 : 1)
          ? { kind: "unknown", cause } : { kind: "verified", heads: [], clones: [], foreignOwners: [] };
        const outcome = await f.capture(record);
        const reason = "inventory_source_not_quiescent:inventory_read_not_verified:" + cause;
        assert.equal(outcome.reason, reason);
        const retained = (await f.make("runner").inspect("run-1"))[0]!;
        assert.equal(retained.reason, reason, "diagnostic survives authenticated restart");
        assert.equal(retained.kind, kind);
        assert.equal(retained.state, "uploaded");
        assert.equal(retained.finalAcknowledged, undefined);
        assert.equal(f.state.open, true);
        assert.deepEqual(f.finals, []);
        assert.deepEqual(f.logs, [{ run_id: "run-1", generation: 7, capture_id: record.captureId,
          source_boundary_reason: "inventory_read_not_verified", inventory_read_cause: cause }]);
        assert.equal(f.state.uploads, 1);
        assert.equal(f.reserves(), 1);
      } finally { await f.close(); }
    });
  }

// Independent literal oracle for the complete producer vocabulary (#3467).
const processCodes3467 = [
  "status_unreadable", "status_unparsable", "unreadable_unattributed", "unreadable_no_other_claim",
  "own_attempt", "live_attempt_conflict", "terminal_attempt", "unmarked_in_scope",
  "unattributed_in_scope", "exclusive_idle_identity_unreadable", "exclusive_idle_status_unreadable",
  "exclusive_idle_status_unparsable", "exclusive_idle_writer_present",
];
const private3467 = "private-detail-comm-cwd-argv-environment";
function process3467(reasons: unknown[], state: "unverified" | "survivors" = "unverified"): ProcessQuiescence {
  return { state, detail: private3467, killed: [987654321, 987654322],
    processes: reasons.map(reason => ({ pid: 987654323, uid: 987654324, comm: private3467,
      cwd: private3467, argv: private3467, environment: private3467, reason })) } as ProcessQuiescence;
}
const missing3467 = { quiescence_state: "missing", quiescence_process_counts: {}, killed: 0 };
const cases3467 = [
  { name: "unattributed", process: () => process3467(["unreadable_unattributed", "unreadable_unattributed"]),
    sibling: true, counts: { unreadable_unattributed: 2 }, state: "unverified", killed: 2 },
  { name: "survivors", process: () => process3467(["own_attempt", "terminal_attempt"], "survivors"),
    sibling: false, counts: { own_attempt: 1, terminal_attempt: 1 }, state: "survivors", killed: 2 },
  { name: "unknown composed non-string", process: () => process3467(["raw-malicious-reason", "own_attempt:kill_unconfirmed",
      { toString() { assert.fail("reason must never be coerced"); } }]),
    sibling: false, counts: { other: 3 }, state: "unverified", killed: 2 },
  { name: "missing", process: () => undefined, sibling: false, counts: {}, state: "missing", killed: 0 },
  { name: "throwing builder", process: () => {
      const result = process3467(["own_attempt"]);
      Object.defineProperty(result.processes[0], "reason", { get() { throw new Error(private3467); } });
      return result;
    }, sibling: true, counts: {}, state: "missing", killed: 0 },
  { name: "overflow repeats", process: () => process3467([...processCodes3467, "status_unreadable",
      "exclusive_idle_writer_present", "raw-malicious-reason"]), sibling: true,
    counts: { status_unreadable: 2, status_unparsable: 1, unreadable_unattributed: 1, unreadable_no_other_claim: 1,
      own_attempt: 1, live_attempt_conflict: 1, terminal_attempt: 1, unmarked_in_scope: 1, other: 7 },
    state: "unverified", killed: 2 },
  ...processCodes3467.map(code => ({ name: code, process: () => process3467([code]), sibling: false,
    counts: { [code]: 1 }, state: "unverified", killed: 2 })),
];
for (const after of [false, true]) for (const sample of cases3467) {
  it(`#3467 real runner coordinator bounded process fields ${sample.name} after=${after}`, async () => {
    const platform = Object.getOwnPropertyDescriptor(process, "platform")!;
    Object.defineProperty(process, "platform", { ...platform, value: "linux" });
    const trace: string[] = [], requests: QuiesceRunRequest[] = [];
    const f = await fixture("runner", path.resolve(import.meta.dirname, "../../.uzi/scratch"), false, "run-1", { quiesceRun: async request => {
      requests.push(request); trace.push(request.site!);
      const process = !after || request.site === "inventory_source:after_runner_git" ? sample.process() :
        { state: "quiescent", processes: [], killed: [], detail: "" };
      return { process, docker: { state: "not_wired", removed: [], detail: "" } } as QuiesceRunOutcome;
    } });
    try {
      const record = await f.freeze(); assert.ok(record);
      f.git.readInventoryCloneHeads = async () => {
        trace.push("inventory");
        return { kind: "verified", heads: [], clones: [{ clonePath: "/fixture/owned", branch: "task", runId: "run-1" }], foreignOwners: [] } as never;
      };
      f.git.worktreeStatus = async () => { trace.push("status"); return []; };
      const sibling = Promise.resolve();
      if (sample.sibling) f.runnerState().executionTails.set("sibling", sibling);
      const capturedLogs: Array<{ message: string; fields: unknown }> = [];
      f.log.warn = (message, fields) => { capturedLogs.push({ message, fields }); throw new Error(private3467); };
      const outcome = await f.capture(record);
      const check = after ? "process_not_quiescent_after_git" : "process_not_quiescent_before_git";
      const expected = { quiescence_state: sample.state, quiescence_process_counts: sample.counts,
        killed: sample.killed, other_claim_in_flight: sample.sibling };
      const serialized = JSON.stringify([f.producerDiagnostics, capturedLogs]);
      for (const forbidden of [private3467, "987654321", "987654322", "987654323", "987654324",
          "raw-malicious-reason", "own_attempt:kill_unconfirmed", '"detail"', '"comm"', '"cwd"', '"argv"', '"environment"'])
        assert.equal(serialized.includes(forbidden), false, "privacy: " + forbidden);
      // Assert producer data BEFORE coordinator normalization can hide a privacy/folding regression.
      assert.deepEqual(f.producerDiagnostics, [{ check, summary: expected }], "producer bounded schema and exact folding");
      assert.deepEqual(capturedLogs, [{ message: "recovery: inventory source boundary retained", fields: {
        run_id: "run-1", generation: 7, capture_id: record.captureId, source_boundary_reason: check, ...expected,
      } }], "coordinator logs all bounded process fields even when logger throws");
      assert.deepEqual(trace, after ? ["inventory", "inventory_source", "status", "inventory_source:after_runner_git"] :
        ["inventory", "inventory_source"], "sole quiesce seam and exact source proof trace");
      assert.deepEqual(requests.map(request => request.otherClaimInFlight), after ? [sample.sibling, sample.sibling] : [sample.sibling]);
      assert.deepEqual(f.boundaryResults, ["retained"]);
      assert.equal(f.boundaryActions(), 0);
      assert.equal(f.runnerState().inventoryReservations.size, 0);
      assert.equal(f.runnerState().executionTails.has("run-1"), false);
      assert.equal(f.runnerState().executionTails.get("sibling"), sample.sibling ? sibling : undefined);
      const reason = "inventory_source_not_quiescent:" + check;
      assert.equal(outcome.reason, reason);
      assert.equal((await f.make("runner").inspect("run-1"))[0]!.reason, reason, "MAC-authenticated restart reason");
      assert.deepEqual(f.finals, []); assert.equal(f.state.open, true);
    } finally { await f.close(); Object.defineProperty(process, "platform", platform); }
  });
}

for (const check of ["process_not_quiescent_before_git", "process_not_quiescent_after_git"] as const) {
  const valid = { quiescence_state: "survivors", quiescence_process_counts: { own_attempt: 2, other: 1, terminal_attempt: 0 },
    killed: 3, other_claim_in_flight: true };
  const malformed: Array<{ name: string; summary?: unknown; expected?: Record<string, unknown> }> = [
    { name: "legacy" },
    { name: "extra fields discarded", summary: { ...valid, detail: private3467, pid: 987654321, argv: private3467 },
      expected: { ...valid, quiescence_process_counts: { own_attempt: 2, other: 1 } } },
    ...["arbitrary", "__proto__", "constructor", "own_attempt:kill_unconfirmed"].map(key => ({ name: key,
      summary: { ...valid, quiescence_process_counts: { [key]: 1 } } })),
    ...["raw-state", undefined, {}, 1].map(state => ({ name: "state " + String(state), summary: { ...valid, quiescence_state: state } })),
    ...[NaN, Infinity, -1, 0.5, Number.MAX_SAFE_INTEGER + 1, "2"].flatMap(count => [
      { name: "count " + String(count), summary: { ...valid, quiescence_process_counts: { own_attempt: count } } },
      { name: "killed " + String(count), summary: { ...valid, killed: count } },
    ]),
    ...["true", 1, null, {}].map(value => ({ name: "boolean " + String(value), summary: { ...valid, other_claim_in_flight: value } })),
    { name: "excess buckets", summary: { ...valid, quiescence_process_counts: Object.fromEntries(processCodes3467.slice(0, 9).map(code => [code, 1])) } },
    { name: "throw after boolean", summary: Object.defineProperty({ other_claim_in_flight: true }, "quiescence_state",
      { get() { throw new Error(private3467); } }) },
  ];
  for (const sample of malformed) it(`#3467 coordinator independent summary validation ${check} ${sample.name}`, async () => {
    const f = await fixture(true, path.resolve(import.meta.dirname, "../../.uzi/scratch"));
    try {
      const record = await f.freeze(); assert.ok(record);
      f.state.sourceRefused = true;
      f.state.secondDiagnostic = { check: "boundary_exception" };
      f.state.diagnostic = { check, ...(sample.name === "legacy" ? {} : { summary: sample.summary }) } as InventorySourceDiagnostic;
      const bool = (sample.summary as { other_claim_in_flight?: unknown } | undefined)?.other_claim_in_flight;
      const expected = sample.expected ?? { ...missing3467, ...(typeof bool === "boolean" ? { other_claim_in_flight: bool } : {}) };
      const outcome = await f.capture(record);
      assert.deepEqual(f.logs, [{ run_id: "run-1", generation: 7, capture_id: record.captureId,
        source_boundary_reason: check, ...expected }], "independent coordinator safe schema");
      assert.equal(outcome.reason, "inventory_source_not_quiescent:" + check);
      assert.equal((await f.make().inspect("run-1"))[0]!.reason, outcome.reason);
      assert.deepEqual(f.finals, []); assert.equal(f.state.open, true);
    } finally { await f.close(); }
  });
  it(`#3467 throwing summary accessor preserves first check ${check}`, async () => {
    const f = await fixture(true, path.resolve(import.meta.dirname, "../../.uzi/scratch"));
    try {
      const record = await f.freeze(); assert.ok(record);
      f.state.sourceRefused = true;
      f.state.secondDiagnostic = { check: "boundary_exception" };
      f.state.diagnostic = Object.defineProperty({ check }, "summary", { get() { throw new Error(private3467); } });
      const outcome = await f.capture(record);
      assert.deepEqual(f.logs, [{ run_id: "run-1", generation: 7, capture_id: record.captureId,
        source_boundary_reason: check, ...missing3467 }]);
      assert.equal(outcome.reason, "inventory_source_not_quiescent:" + check);
      assert.equal((await f.make().inspect("run-1"))[0]!.reason, outcome.reason);
    } finally { await f.close(); }
  });
}

async function fixture(sourceBoundary: boolean | "runner" = false, rootParent = os.tmpdir(), receiptModel = false, runId = "run-1",
  runnerOptions: ConstructorParameters<typeof RunRunner>[6] = {}) {
  await fs.mkdir(rootParent, { recursive: true });
  const root = makeScratchRoot("inventory-", rootParent);
  const context: PositiveOwedCandidateContext = {
    runId, generation: 7, kind: "issue", branch: "task",
    barePath: path.join(root, "repo.git"),
    defaultIdentity: { ref: "refs/remotes/origin/main", sha: "d".repeat(40) },
  };
  const state = {
    candidates: [{ sha: H, pinRef: "refs/owed/a", contexts: [structuredClone(context)] }] as OwedCandidate[],
    status: "failed", ownGeneration: 7, ownGuarded: true, feature: true, open: true, expires: "2099-01-01T00:00:00Z",
    ownershipError: undefined as Error | undefined,
    loseAck: false, wrongAck: false, closeOnRelease: false, holdGeneration: 7, ancestors: new Set<string>([H]), refused: new Map<string, string>(), failProduce: false, now: 1000,
    reserveError: undefined as Error | undefined,
    finalError: undefined as Error | undefined,
    oversized: false, cloneHeads: [] as string[], cloneReadable: true,
    sourceRefused: false, sourceProofRefused: false, diagnostic: undefined as InventorySourceDiagnostic | undefined, secondDiagnostic: undefined as InventorySourceDiagnostic | undefined, cloneCause: undefined as string | undefined, uploads: 0, pinDeletes: 0, statusReads: 0, thin: false,
    produceWait: undefined as Promise<void> | undefined, produced: 0,
    onProduce: undefined as (() => void) | undefined,
    beforeFinalAck: undefined as (() => Promise<void>) | undefined,
  };
  const logs: Array<Record<string, unknown>> = [];
  const producerDiagnostics: InventorySourceDiagnostic[] = [];
  const boundaryResults: string[] = [];
  let boundaryActions = 0;
  let runnerState: { executionTails: Map<string, Promise<void>>; inventoryReservations: Set<string> } | undefined;
  const aggregates: string[][] = [];
  const finals: unknown[][] = [];
  let reserves = 0;
  const reserveKeys: string[] = [];
  const committedReceipts = new Map<number, Readonly<RecoveryFinalDisposition>>();
  const captures = new Map<string, {
    id: string; request: RecoveryReserveRequest; state?: string; expires?: string; reason?: string;
    manifest?: { checksum: string; byte_size: number };
  }>();
  const client = {
    hasFeature: () => state.feature,
    // PRD 4416 M2: the runner-built coordinator resolves scan needles through this route; the fixture run holds no secret variables.
    getRunEnvRedact: async () => ({ protected: false as const }),
    getRunOwnership: async () => {
      if (state.ownershipError) throw state.ownershipError;
      return { status: state.status, claim_generation: state.ownGeneration, inventory_guarded: state.ownGuarded };
    },
    listRecoveryHolds: async (runId = context.runId) => ({ run_id: runId, holds: state.open ? [{
      hold_id: "hold-7", generation: state.holdGeneration, inventory_guarded: true, has_available_capture: false,
    }] : [] }),
    reserveRecoveryCapture: async (_run: string, request: RecoveryReserveRequest) => {
      reserves++;
      reserveKeys.push(request.idempotency_key);
      if (state.reserveError) throw state.reserveError;
      let capture = captures.get(request.idempotency_key);
      if (!capture) {
        capture = { id: "server-" + (captures.size + 1), request: structuredClone(request),
          expires: receiptModel ? state.expires : undefined };
        captures.set(request.idempotency_key, capture);
      }
      return { capture_id: capture.id, state: "preparing" };
    },
    getRecoveryCaptureStatus: async (_run: string, id: string) => {
      state.statusReads++;
      const capture = [...captures.values()].find(c => c.id === id);
      assert.ok(capture);
      return {
        capture_id: id, state: capture.state ?? (capture.manifest ? "available" : "preparing"), manifest_bound: !!capture.manifest,
        checksum: capture.manifest?.checksum, byte_size: capture.manifest?.byte_size, expires_at: capture.expires ?? state.expires, reason: capture.reason,
      };
    },
    uploadRecoveryBundle: async (_run: string, id: string, m: { checksum: string; byte_size: number }, stream: AsyncIterable<unknown>) => {
      for await (const chunk of stream) assert.ok(chunk);
      const capture = [...captures.values()].find(c => c.id === id);
      assert.ok(capture);
      state.uploads++;
      capture.manifest = structuredClone(m);
      return { capture_id: id, state: "available", manifest_bound: true };
    },
    ...(receiptModel ? {
      reconcileRecoveryCapture: async (run: string, id: string, request: {
        generation: number; source_sha: string; coverage_digest: string; checksum: string; byte_size: number;
      }) => {
        const response = { run_id: run, generation: request.generation, capture_id: id };
        const receipt = committedReceipts.get(request.generation);
        if (receipt) return { ...response, outcome: "accepted", final_receipt: structuredClone(receipt) };
        const capture = [...captures.values()].find(c => c.id === id);
        assert.ok(capture);
        assert.equal(request.generation, capture.request.generation);
        assert.equal(request.source_sha, capture.request.source_sha);
        assert.equal(request.coverage_digest, capture.request.coverage_digest);
        if ((capture.manifest && (request.checksum !== capture.manifest.checksum || request.byte_size !== capture.manifest.byte_size))) {
          return { ...response, outcome: "retained", reason: "capture_manifest_integrity_mismatch" };
        }
        if (capture.state === "available" && !capture.manifest) return { ...response, outcome: "retained", reason: "available_capture_manifest_unbound" };
        if (capture.reason === "archive integrity check failed" ||
            (capture.state === "needs_action" && !["upload_retry_window_exhausted", "storage quota exceeded", "upload failed; retry available"].includes(capture.reason ?? "")) ||
            (["preparing", "uploading", "discarded", "available"].includes(capture.state ?? "") && !!capture.reason)) {
          return { ...response, outcome: "retained", reason: "capture_failure_requires_attention" };
        }
        if (state.open && (capture.state === "expired" || Date.parse(capture.expires ?? "") <= state.now ||
            ["preparing", "uploading", "discarded", "needs_action"].includes(capture.state ?? ""))) {
          capture.state = "expired";
          return { ...response, outcome: "replaceable" };
        }
        return { ...response, outcome: "retained", reason: "capture_available" };
      },
    } : {}),
    releaseRecoveryCustody: async (...args: unknown[]) => {
      finals.push(structuredClone(args));
      if (state.finalError) throw state.finalError;
      if (receiptModel) {
        const generation = args[1] as number;
        const disposition = args[3] as RecoveryFinalDisposition;
        const committed = committedReceipts.get(generation);
        if (committed) {
          assert.deepEqual(disposition, committed, "committed FINAL receipts cannot be replaced");
        } else if (disposition.kind === "held_publication") {
          const record = (await coordinator.inspect(runId)).find(r => r.generation === generation)!;
          assert.equal(disposition.source_sha, record.sourceSha);
          assert.equal(disposition.coverage_digest, record.coverageDigest);
          assert.equal(disposition.publication_id, "00000000-0000-4000-8000-000000000009");
          committedReceipts.set(generation, Object.freeze(structuredClone(disposition)));
          state.open = false;
        } else {
          assert.equal(disposition.kind, "archive");
          const capture = [...captures.values()].find(c => c.id === disposition.capture_id);
          assert.ok(capture);
          if (capture.state === "expired" || Date.parse(capture.expires ?? "") <= state.now) {
            throw new RequestError("POST", "/api/worker/runs/run-1/recovery/release", 409, "capture expired");
          }
          assert.equal(disposition.source_sha, capture.request.source_sha);
          assert.equal(disposition.coverage_digest, capture.request.coverage_digest);
          assert.ok(capture.manifest);
          await state.beforeFinalAck?.();
          committedReceipts.set(generation, Object.freeze(structuredClone(disposition)));
          state.open = false;
        }
      }
      if (state.loseAck) { state.open = false; throw new Error("ACK lost"); }
      if (state.closeOnRelease && !state.wrongAck) state.open = false; // opt-in: a real server closes the hold
      return { run_id: state.wrongAck ? "other-run" : args[0], generation: args[1] as number, released: true, holds_released: 1 };
    },
  };
  const git = {
    withInventorySourceLock: passthroughInventorySection,
    worktreeStatus: async () => [] as string[],
    recoverySettlementRoot: path.join(root, "settlement"),
    deleteRecoveryPin: async () => { state.pinDeletes++; state.candidates = []; },
    readInventoryCloneHeads: async () => state.cloneReadable
      ? ({ kind: "verified", heads: state.cloneHeads, clones: [], foreignOwners: [] }) : ({ kind: "unknown", cause: state.cloneCause }),
    ancestry: async (_bare: string, head: string, target?: string) =>
      state.ancestors.has(head) && state.refused.get(head) !== target ? "ancestor" : "unknown",
    enumerateOwedCandidates: async () => structuredClone(state.candidates),
    discoverOwedCandidates: async () => [{ context, candidates: structuredClone(state.candidates) }],
    resolveRecoveryBareDir: async () => context.barePath,
    buildRecoveryCoverage: async (_bare: string, _ctx: unknown, roots: string[], currentSha: string) => {
      aggregates.push(roots);
      const fingerprint = createHash("sha256").update(JSON.stringify({ roots: [...roots].sort(), currentSha })).digest("hex");
      return { sha: fingerprint.slice(0, 40), fingerprint };
    },
    fetchDefaultTip: async () => { throw new Error("guarded capture must be credential free"); },
    produceRecoveryBundle: async (_bare: string, opts: { outPath: string; sourceSha: string; forgeTip?: string; guardedDefaultBranch?: string }) => {
      state.produced++;
      state.onProduce?.();
      await state.produceWait;
      assert.equal(opts.forgeTip, undefined);
      if (state.oversized) throw new RecoveryBundleTooLargeError(100, 10);
      if (state.failProduce) throw new Error("bundle failure");
      assert.equal(opts.guardedDefaultBranch, "main");
      // Valid empty pack for the fake Git seam; the advertised source is exact.
      const pack = Buffer.concat([Buffer.from("PACK"), Buffer.from([0, 0, 0, 2, 0, 0, 0, 0])]);
      const bytes = Buffer.concat([Buffer.from(`# v2 git bundle\n${state.thin ? `-${H} retained dependency\n` : ""}${opts.sourceSha} refs/heads/recovered-source\n\n`),
        pack, createHash("sha1").update(pack).digest()]);
      await fs.writeFile(opts.outPath, bytes);
      return { bundlePath: opts.outPath, byteSize: bytes.length,
        checksum: createHash("sha256").update(bytes).digest("hex"),
        chunkCount: 1, prerequisiteShas: [], selfContained: true, alreadyPublished: false };
    },
  };
  const log = nullLogger();
  log.warn = (message, fields) => {
    if (message === "recovery: inventory source boundary retained") logs.push(fields!);
  };
  const make = (sourceBoundary: boolean | "runner" = false,
    pendingGenerationReport?: (runId: string, generation: number) => boolean,
    onAuthoritativeGenerationReleased?: (runId: string, generation: number) => void,
    testHooks?: { maintenanceBudget: () => MaintenanceBudget; afterPinObserve?: () => Promise<void> },
    timing: Pick<RecoveryCoordinatorOptions, "liveBackoffBaseMs" | "liveBackoffCapMs" | "liveMaxPerPass" | "isExecuting"> = {}) => {
    let physical: { withInventorySourceBoundary(context: InventorySourceBoundaryContext,
      action: (prove: () => Promise<boolean>) => Promise<void>): Promise<"passed" | "retained"> };
    const coordinator = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES,
    recoveryRoot: path.join(root, "journal"), workerToken: "local-worker-fixture",
    log, client: client as never, git: git as never, now: () => state.now, pendingGenerationReport, onAuthoritativeGenerationReleased, testHooks, ...timing,
    withInventorySourceBoundary: sourceBoundary === "runner" ? async (context, action) => {
      const result = await physical.withInventorySourceBoundary({ ...context, reportDiagnostic: diagnostic => {
        producerDiagnostics.push(diagnostic);
        return context.reportDiagnostic?.(diagnostic);
      } }, async prove => { boundaryActions++; await action(prove); });
      boundaryResults.push(result);
      return result;
    } : sourceBoundary ? async (context, action) => {
      if (state.sourceRefused) {
        if (state.diagnostic) context.reportDiagnostic?.(state.diagnostic);
        if (state.secondDiagnostic) context.reportDiagnostic?.(state.secondDiagnostic);
        return "retained";
      }
      await action(async () => {
        if (state.sourceRefused || state.sourceProofRefused) {
          if (state.diagnostic) context.reportDiagnostic?.(state.diagnostic);
          return false;
        }
        return true;
      });
      return "passed";
    } : undefined,
    });
    if (sourceBoundary === "runner") {
      const runner = new RunRunner(client as never, git as never,
        () => { throw new Error("unreached executor"); }, log, 20, undefined,
        { ...runnerOptions, recovery: coordinator });
      physical = runner as unknown as typeof physical;
      runnerState = runner as unknown as typeof runnerState;
    }
    return coordinator;
  };
  const coordinator = make(sourceBoundary);
  const freeze = (originalSourceSha = H) => coordinator.freezeInventory({
    context, currentSha: H, originalSourceSha, defaultBranch: "main",
  });
  const capture = (record: RecoveryRecord) => coordinator.captureAndUpload({
    record, barePath: context.barePath, defaultBranch: "main",
  });
  return { root, context, state, logs, aggregates, finals, coordinator, make, freeze, capture, git,
    captures, reserveKeys, committedReceipts, client, log, producerDiagnostics, boundaryResults,
    runnerState: () => runnerState!, boundaryActions: () => boundaryActions,
    reserves: () => reserves, close: () => fs.rm(root, { recursive: true, force: true }) };
}

async function pendingReceiptFixture(savedFinal = true) {
  const f = await fixture(false, os.tmpdir(), true);
  if (savedFinal) f.state.finalError = new Error("unaccepted FINAL");
  else f.state.expires = "1970-01-01T00:00:00Z";
  const record = await f.freeze();
  assert.ok(record);
  await f.capture(record);
  f.state.finalError = undefined;
  f.state.expires = "2099-01-01T00:00:00Z";
  const before = (await f.coordinator.inspect("run-1"))[0]!;
  return { f, before, capture: f.captures.get(f.reserveKeys[0]!)! };
}

for (const state of ["expired", "available", "preparing", "uploading", "discarded", "needs_action"]) {
  const reasons = state === "needs_action"
    ? ["upload_retry_window_exhausted", "storage quota exceeded", "upload failed; retry available"] : [undefined];
  for (const reason of reasons) for (const saved of [false, true]) {
    it(`issue2416 replacement allowlist ${state}/${reason} saved=${saved}`, async () => {
      const { f, before, capture } = await pendingReceiptFixture(saved);
      try {
        capture.state = state; capture.reason = reason; capture.expires = "1970-01-01T00:00:00Z";
        await f.make().resumePending(undefined, [before]);
        const after = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(after.finalAcknowledged, true);
        assert.equal(after.captureId, before.captureId);
        assert.equal(after.bundlePath, before.bundlePath);
        assert.equal(f.state.produced, 1);
        assert.equal(f.reserveKeys.length, 2);
        assert.equal(f.reserveKeys[0], before.captureId, "legacy reserve key fallback");
        assert.match(after.reserveIdempotencyKey!, /^[0-9a-f-]{36}$/);
      } finally { await f.close(); }
    });
  }
}

for (const variant of ["checksum", "size", "expired-checksum", "expired-size", "discarded-checksum", "discarded-size", "integrity", "unknown", "absent", "unbound"]) {
  for (const saved of [false, true]) for (const expired of [false, true]) {
    it(`issue2416 retained ${variant} saved=${saved} expired=${expired} keeps bytes and cleanup pending`, async () => {
      const { f, before, capture } = await pendingReceiptFixture(saved);
      try {
        capture.expires = expired ? "1970-01-01T00:00:00Z" : "2099-01-01T00:00:00Z";
        capture.state = variant.startsWith("expired") ? "expired" : variant.startsWith("discarded") ? "discarded" :
          ["integrity", "unknown", "absent"].includes(variant) ? "needs_action" : "available";
        if (variant.includes("checksum")) capture.manifest!.checksum = "0".repeat(64);
        if (variant.includes("size")) capture.manifest!.byte_size++;
        if (variant === "integrity") capture.reason = "archive integrity check failed";
        if (variant === "unknown") capture.reason = "unexpected failure";
        if (variant === "unbound") delete capture.manifest;
        const bytes = await fs.readFile(before.bundlePath!);
        const pins = structuredClone(f.state.candidates);
        const finals = f.finals.length;
        const remote = structuredClone([...f.captures]);
        const outcome = await f.capture(before);
        const reason = variant.includes("checksum") || variant.includes("size") ? "capture_manifest_integrity_mismatch" :
          variant === "unbound" ? "available_capture_manifest_unbound" : "capture_failure_requires_attention";
        assert.equal(outcome.reason, reason, "foreground outcome exposes bounded owner attention");
        const expected = { ...before, reason };
        assert.deepEqual((await f.coordinator.inspect("run-1"))[0], expected, "only bounded reason may change");
        assert.deepEqual([...f.captures], remote, "remote manifests and captures are untouched");
        assert.equal(f.state.uploads, 1);
        assert.equal(f.reserveKeys.length, 1);
        assert.equal(f.finals.length, finals);
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.equal(await f.make().inventoryCleanupState("run-1", 7), "pending");
        await f.make().forgetGeneration("run-1", 7);
        assert.deepEqual((await f.coordinator.inspect("run-1"))[0], expected);
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.deepEqual(f.state.candidates, pins);
        assert.equal(f.state.pinDeletes, 0, "forget must not invoke the pin deletion seam before ACK");
      } finally { await f.close(); }
    });
  }
}

for (const state of ["preparing", "uploading", "needs_action"]) {
  it(`issue2416 incomplete unbound ${state} explicitly replaces before expiry`, async () => {
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = state;
      capture.expires = "2099-01-01T00:00:00Z";
      capture.reason = state === "needs_action" ? "upload_retry_window_exhausted" : undefined;
      delete capture.manifest;
      await f.make().resumePending(undefined, [before]);
      assert.equal(f.reserveKeys.length, 2);
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

it("issue2416 replacement FINAL lost ACK preserves custody then exact accepted receipt avoids third key", async () => {
  const { f, before, capture } = await pendingReceiptFixture();
  try {
    capture.state = "expired";
    await patchAuthenticated(f, before, { recoveryPinBareDir: "repo.git" });
    const bytes = await fs.readFile(before.bundlePath!);
    const pins = structuredClone(f.state.candidates);
    const client = f.client as RecoveryArchiveClient;
    const reconcile = client.reconcileRecoveryCapture!;
    client.reconcileRecoveryCapture = async (...args) => {
      if (f.committedReceipts.has(7)) throw new Error("reconciliation temporarily unavailable after lost ACK");
      return reconcile(...args);
    };
    f.state.loseAck = true;
    await f.make().resumePending(undefined, [before]);
    const pending = (await f.coordinator.inspect("run-1"))[0]!;
    assert.ok(pending.finalRequest);
    assert.notDeepEqual(pending.finalRequest, before.finalRequest);
    assert.notEqual(pending.finalAcknowledged, true);
    assert.equal(await f.make().inventoryCleanupState("run-1", 7), "pending");
    await f.make().forgetGeneration("run-1", 7);
    assert.deepEqual((await f.make().inspect("run-1"))[0], pending);
    assert.deepEqual(await fs.readFile(pending.bundlePath!), bytes);
    assert.deepEqual(f.state.candidates, pins);
    assert.equal(f.state.pinDeletes, 0);
    assert.equal(f.reserveKeys.length, 2);
    const finals = f.finals.length;
    client.reconcileRecoveryCapture = reconcile;
    // Force reconciliation rather than a healthy status replay of FINAL.
    f.captures.get(pending.reserveIdempotencyKey!)!.state = "expired";
    await f.make().resumePending(undefined, [pending]);
    const accepted = (await f.make().inspect("run-1"))[0]!;
    assert.equal(accepted.finalAcknowledged, true);
    assert.deepEqual(accepted.finalRequest, pending.finalRequest);
    assert.equal(accepted.reserveIdempotencyKey, pending.reserveIdempotencyKey);
    assert.equal(f.reserveKeys.length, 2);
    assert.equal(f.finals.length, finals);
    assert.equal(await f.make().inventoryCleanupState("run-1", 7), "acknowledged");
  } finally { await f.close(); }
});

for (const newer of ["identity", "acknowledged"]) {
  it(`issue2416 stale replaceable response preserves newer ${newer} journal`, async () => {
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = "expired";
      const client = f.client as RecoveryArchiveClient;
      const reconcile = client.reconcileRecoveryCapture!;
      let latest: RecoveryRecord | undefined;
      client.reconcileRecoveryCapture = async (...args) => {
        const response = await reconcile(...args);
        const patch = newer === "acknowledged" ? { finalAcknowledged: true } : {
          serverCaptureId: "new-server-identity", reserveIdempotencyKey: "00000000-0000-4000-8000-000000000241",
          finalRequest: { disposition: { ...before.finalRequest!.disposition, capture_id: "new-server-identity" } },
        };
        await patchAuthenticated(f, before, patch);
        latest = (await f.make().inspect("run-1"))[0]!;
        return response;
      };
      await f.make().resumePending(undefined, [before]);
      assert.ok(latest);
      assert.deepEqual((await f.make().inspect("run-1"))[0], latest);
      assert.equal(f.reserveKeys.length, 1);
      assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

it("issue2416 retained manifest invalid reason is bounded and stale reason writes are refused", async () => {
  const { f, before, capture } = await pendingReceiptFixture();
  try {
    capture.state = "expired";
    const client = f.client as RecoveryArchiveClient;
    client.reconcileRecoveryCapture = async (run, id, req) => ({
      run_id: run, capture_id: id, generation: req.generation,
      outcome: "retained", reason: "capture_manifest_invalid",
    });
    assert.equal((await f.capture(before)).reason, "capture_manifest_invalid");
    const current = (await f.make().inspect("run-1"))[0]!;
    client.reconcileRecoveryCapture = async (run, id, req) => {
      await patchAuthenticated(f, current, { reserveIdempotencyKey: "00000000-0000-4000-8000-000000000241" });
      return { run_id: run, capture_id: id, generation: req.generation,
        outcome: "retained", reason: "capture_failure_requires_attention" };
    };
    await f.capture(current);
    const latest = (await f.make().inspect("run-1"))[0]!;
    assert.equal(latest.reason, "capture_manifest_invalid");
    assert.equal(latest.reserveIdempotencyKey, "00000000-0000-4000-8000-000000000241");
    assert.deepEqual(latest.finalRequest, before.finalRequest);
    assert.equal(f.reserveKeys.length, 1);
  } finally { await f.close(); }
});

for (const same of [true, false]) {
  it(`issue2416 accepted expired receipt exact=${same} never reserves`, async () => {
    const f = await fixture(false, os.tmpdir(), true);
    try {
      f.state.loseAck = true;
      const reconcile = f.client.reconcileRecoveryCapture;
      delete f.client.reconcileRecoveryCapture;
      const record = await f.freeze(); assert.ok(record);
      await f.capture(record);
      f.client.reconcileRecoveryCapture = reconcile;
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      f.captures.get(f.reserveKeys[0]!)!.state = "expired";
      f.captures.get(f.reserveKeys[0]!)!.manifest!.checksum = "0".repeat(64);
      if (!same) f.committedReceipts.set(7, { ...before.finalRequest!.disposition, source_sha: H2 });
      await f.make().resumePending(undefined, [before]);
      const after = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(after.finalAcknowledged === true, same);
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.reserveKeys.length, 1);
      assert.equal(f.finals.length, 1);
    } finally { await f.close(); }
  });
}

for (const mode of ["foreground", "boot", "live", "concurrent"]) {
  it(`issue2416 ${mode} replacement uses existing generation lock`, async () => {
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = "expired";
      const restarted = f.make();
      if (mode === "foreground") await f.capture(before);
      if (mode === "boot") await restarted.resumePending(undefined, [before]);
      if (mode === "live") await restarted.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
      if (mode === "concurrent") {
        let active = 0, maximum = 0;
        let entered!: () => void, release!: () => void;
        const entry = new Promise<void>(resolve => { entered = resolve; });
        const barrier = new Promise<void>(resolve => { release = resolve; });
        const timer = setTimeout(release, 2000);
        const upload = f.client.uploadRecoveryBundle;
        f.client.uploadRecoveryBundle = async (...args) => {
          active++; maximum = Math.max(maximum, active); entered();
          try { await barrier; return await upload(...args); } finally { active--; }
        };
        const first = f.capture(before);
        const tasks: Promise<unknown>[] = [first];
        try {
          await Promise.race([entry, new Promise<never>((_, reject) => {
            const timeout = setTimeout(() => reject(new Error("upload barrier not reached")), 3000);
            entry.finally(() => clearTimeout(timeout));
          })]);
          const siblings = [restarted.resumePending(undefined, [before]), f.capture(before)];
          tasks.push(...siblings);
          await new Promise<void>(resolve => setTimeout(resolve, 25));
          assert.equal(active, 1);
          release();
          await Promise.all([first, ...siblings]);
          assert.equal(maximum, 1, "concurrent boot/foreground uploads never overlap");
          assert.equal(active, 0);
        } finally { clearTimeout(timer); release(); await Promise.allSettled(tasks); }
      }
      assert.equal(f.reserveKeys.length, 2);
      assert.equal(f.state.uploads, 2);
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

it("issue2416 immediately unusable replacement is bounded to one reserve per pass", async () => {
  const { f, before, capture } = await pendingReceiptFixture();
  try {
    capture.state = "expired";
    f.state.expires = "1970-01-01T00:00:00Z";
    await f.make().resumePending(undefined, [before]);
    assert.equal(f.reserveKeys.length, 2);
    assert.equal(f.state.uploads, 2);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
    assert.equal(await f.make().inventoryCleanupState("run-1", 7), "pending");
  } finally { await f.close(); }
});

for (const lostAck of [true, false]) {
  it(`issue2416 persisted replacement key survives restart reserve failure lostAck=${lostAck}`, async () => {
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = "expired";
      await patchAuthenticated(f, before, { finalAcknowledged: false, recoveryPinBareDir: "repo.git" });
      const bytes = await fs.readFile(before.bundlePath!);
      const pins = structuredClone(f.state.candidates);
      const assertPending = async () => {
        assert.equal(await f.make().inventoryCleanupState("run-1", 7), "pending");
        const journal = await f.make().inspect("run-1");
        await f.make().forgetGeneration("run-1", 7);
        assert.deepEqual(await f.make().inspect("run-1"), journal);
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.deepEqual(f.state.candidates, pins);
        assert.equal(f.state.pinDeletes, 0);
      };
      const reserve = f.client.reserveRecoveryCapture;
      let fail = true;
      f.client.reserveRecoveryCapture = async (run, req) => {
        const persisted = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(persisted.reserveIdempotencyKey, req.idempotency_key);
        assert.equal(Object.hasOwn(persisted, "finalAcknowledged"), false);
        assert.equal(persisted.finalRequest, undefined);
        if (!fail) return reserve(run, req);
        if (lostAck) await reserve(run, req);
        else { f.reserveKeys.push(req.idempotency_key); }
        throw new RequestError("POST", "/archives/reserve", lostAck ? 500 : 507, "storage quota exceeded");
      };
      await f.make().resumePending(undefined, [before]);
      const pending = (await f.coordinator.inspect("run-1"))[0]!;
      assert.ok(pending.reserveIdempotencyKey);
      assert.equal(pending.serverCaptureId, undefined);
      await assertPending();
      await f.make().resumePending(undefined, [pending]);
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.reserveIdempotencyKey, pending.reserveIdempotencyKey);
      await assertPending();
      fail = false;
      await f.make().resumePending(undefined, [pending]);
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
      assert.deepEqual(new Set(f.reserveKeys.slice(1)), new Set([pending.reserveIdempotencyKey]));
      assert.equal(await f.make().inventoryCleanupState("run-1", 7), "acknowledged");
      // #2464: an acknowledged guarded generation is removed only through guarded cleanup.
      Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
      await f.make().forgetGeneration("run-1", 7);
      assert.deepEqual(await f.make().inspect("run-1"), []);
      await assert.rejects(fs.readFile(before.bundlePath!), { code: "ENOENT" });
    } finally { await f.close(); }
  });
}

it("issue2416 authenticated malformed reservation UUID and tampering are refused", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    await patchAuthenticated(f, before, { reserveIdempotencyKey: "invalid-uuid" });
    assert.deepEqual(await f.make().inspect("run-1"), []);
    await patchAuthenticated(f, before, { reserveIdempotencyKey: "00000000-0000-4000-8000-000000000241" });
    assert.equal((await f.make().inspect("run-1"))[0]!.reserveIdempotencyKey, "00000000-0000-4000-8000-000000000241");
    const file = path.join(f.root, "journal", before.runId, before.captureId + ".json");
    await fs.writeFile(file, (await fs.readFile(file, "utf8")).replace("000000000241", "000000000242"));
    assert.deepEqual(await f.make().inspect("run-1"), []);
  } finally { await f.close(); }
});

for (const variant of ["missing", "route", "auth", "transport", "run", "generation", "capture", "outcome", "receipt", "evidence", "reason", "integrity-contradiction", "status", "hold", "null", "array", "retained-unknown", "retained-receipt", "retained-evidence"]) {
  it(`issue2416 reconciliation fails closed for ${variant}`, async () => {
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = "expired";
      const client = f.client as RecoveryArchiveClient;
      const reconcile = client.reconcileRecoveryCapture!;
      if (variant === "missing") delete client.reconcileRecoveryCapture;
      else client.reconcileRecoveryCapture = async (run, id, req) => {
        if (["route", "auth", "transport"].includes(variant)) throw new RequestError("POST", "/archives/reconcile", variant === "route" ? 404 : variant === "auth" ? 401 : 500, "unavailable");
        if (variant === "null") return null as never;
        if (variant === "array") return [] as never;
        const result = await reconcile(run, id, req);
        if (variant.startsWith("retained-")) {
          result.outcome = "retained";
          result.reason = variant === "retained-unknown" ? "unbounded raw failure " + "x".repeat(2048) : "capture_manifest_invalid";
          if (variant === "retained-receipt") result.final_receipt = before.finalRequest!.disposition;
          if (variant === "retained-evidence") result.release_evidence = "archive";
        }
        if (variant === "run") result.run_id = "other";
        if (variant === "generation") result.generation++;
        if (variant === "capture") result.capture_id = "other";
        if (variant === "outcome") result.outcome = "unknown" as never;
        if (variant === "receipt") result.final_receipt = before.finalRequest!.disposition;
        if (variant === "evidence") result.release_evidence = "archive";
        if (variant === "reason") result.reason = "unknown";
        if (variant === "integrity-contradiction" || variant === "status") return { run_id: run, generation: req.generation, capture_id: id, outcome: "replaceable" };
        return result;
      };
      if (variant === "integrity-contradiction") capture.manifest!.checksum = "0".repeat(64);
      if (variant === "status") client.getRecoveryCaptureStatus = async () => ({ capture_id: "other", state: "expired", manifest_bound: true });
      if (variant === "hold") client.listRecoveryHolds = async () => { throw new Error("hold transport failed"); };
      const finals = f.finals.length;
      await f.make().resumePending(undefined, [before]);
      assert.deepEqual((await f.coordinator.inspect("run-1"))[0], { ...before, reason: "final_retry_unknown" });
      assert.equal(f.reserveKeys.length, 1);
      assert.equal(f.finals.length, finals);
    } finally { await f.close(); }
  });
}

for (const seam of ["reconcile", "retained-reconcile", "hold"]) {
  it(`issue2416 quarantine arriving during ${seam} prevents reset and replacement RPCs`, async () => {
    const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
    const { f, before, capture } = await pendingReceiptFixture();
    try {
      capture.state = "expired";
      const client = f.client as RecoveryArchiveClient;
      if (seam === "reconcile" || seam === "retained-reconcile") {
        const reconcile = client.reconcileRecoveryCapture!;
        client.reconcileRecoveryCapture = async (...args) => {
          const result = await reconcile(...args);
          latchResidueQuarantine({ cause: "fixture", site: "reconcile_return" }, nullLogger());
          return seam === "retained-reconcile" ? { ...result, outcome: "retained", reason: "capture_manifest_invalid" } : result;
        };
      } else {
        const hold = client.listRecoveryHolds;
        client.listRecoveryHolds = async (...args) => {
          const result = await hold(...args);
          latchResidueQuarantine({ cause: "fixture", site: "hold_return" }, nullLogger());
          return result;
        };
      }
      const finals = f.finals.length;
      await f.make().resumePending(undefined, [before]);
      assert.deepEqual((await f.coordinator.inspect("run-1"))[0], before);
      assert.equal(f.reserveKeys.length, 1);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.finals.length, finals);
    } finally { resetResidueQuarantineForTests(); await f.close(); }
  });
}

async function patchAuthenticated(f: Awaited<ReturnType<typeof fixture>>, record: RecoveryRecord, patch: Partial<RecoveryRecord>) {
  const file = path.join(f.root, "journal", record.runId, record.captureId + ".json");
  const envelope = JSON.parse(await fs.readFile(file, "utf8"));
  const { mac: _mac, ...payload } = envelope;
  Object.assign(payload, patch);
  const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
  await fs.writeFile(file, JSON.stringify({ ...payload, mac: createHmac("sha256", key).update(canonicalJson(payload)).digest("hex") }));
}

for (const savedFinal of [false, true]) {
  it(`issue2416 core expired ${savedFinal ? "saved-unaccepted FINAL" : "uploaded no FINAL"} reserves replacement and acknowledges stable journal`, async () => {
    const f = await fixture(false, os.tmpdir(), true);
    try {
      if (savedFinal) f.state.finalError = new Error("FINAL rejected before acceptance");
      else f.state.expires = "1970-01-01T00:00:00Z";
      const record = await f.freeze();
      assert.ok(record);
      await f.capture(record);
      const before = (await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)!;
      assert.equal(before.state, "uploaded");
      assert.equal(!!before.finalRequest, savedFinal);
      assert.notEqual(before.finalAcknowledged, true);
      assert.equal(f.committedReceipts.size, 0, "the original FINAL was never accepted");
      assert.equal(f.state.open, true);
      assert.equal(f.reserveKeys.length, 1);
      const oldKey = f.reserveKeys[0]!;
      const oldCapture = f.captures.get(oldKey)!;
      oldCapture.state = "expired";
      oldCapture.expires = "1970-01-01T00:00:00Z";
      f.state.expires = "2099-01-01T00:00:00Z";
      f.state.finalError = undefined;
      const pins = structuredClone(f.state.candidates);
      const bundle = await fs.readFile(before.bundlePath!);
      const savedIdentity = structuredClone(before.finalRequest);
      let ackBoundaryChecked = false;
      f.state.beforeFinalAck = async () => {
        const pending = (await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)!;
        assert.ok(pending, "the original source journal survives replacement");
        assert.notEqual(pending.finalAcknowledged, true);
        assert.equal(pending.bundlePath, before.bundlePath);
        assert.deepEqual(await fs.readFile(pending.bundlePath!), bundle, "bundle bytes survive until ACK");
        assert.deepEqual(f.state.candidates, pins, "owed pins survive until ACK");
        assert.deepEqual(pending.originalRoots, before.originalRoots);
        assert.equal(pending.sourceSha, before.sourceSha);
        assert.equal(pending.coverageDigest, before.coverageDigest);
        assert.equal(await f.make().inventoryCleanupState("run-1", 7), "pending");
        ackBoundaryChecked = true;
      };
      await f.make().resumePending(undefined, [before]);
      assert.ok(f.reserveKeys.length > 1, "expired unaccepted capture must reserve a replacement");
      assert.notEqual(f.reserveKeys[1], oldKey, "replacement uses a distinct server idempotency key");
      assert.equal(f.state.produced, 1, "replacement reuses the verified local bundle");
      assert.equal(f.state.uploads, 2);
      assert.ok(ackBoundaryChecked, "replacement reaches FINAL while local custody is retained");
      const after = (await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)!;
      assert.ok(after, "replacement preserves the stable journal captureId");
      assert.equal(after.finalAcknowledged, true);
      assert.notEqual(after.serverCaptureId, before.serverCaptureId);
      assert.equal(after.finalRequest?.disposition.capture_id, after.serverCaptureId);
      assert.deepEqual(before.finalRequest, savedIdentity, "the saved request snapshot remains immutable");
      assert.deepEqual(f.committedReceipts.get(7), after.finalRequest?.disposition);
      assert.equal(f.committedReceipts.size, 1);
      assert.equal(f.state.open, false);
      assert.equal(await f.make().inventoryCleanupState("run-1", 7), "acknowledged");
    } finally { await f.close(); }
  });
}

it("guarded boot failure does not block a sibling run", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.status = "completed";
    const first = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", settledEvidence: "publication",
    });
    const second = await f.coordinator.freezeInventory({
      context: { ...f.context, runId: "run-2" }, currentSha: H, defaultBranch: "main", settledEvidence: "publication",
    });
    assert.ok(first && second);
    const visited: string[] = [];
    f.git.enumerateOwedCandidates = async (_bare?: string, run?: string) => {
      visited.push(run!);
      if (run === "run-1") throw new Error("unreadable owed inventory");
      return [];
    };
    await assert.doesNotReject(f.coordinator.resumePending(undefined, [first, second]));
    assert.deepEqual(visited, ["run-1", "run-2"]);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-2"))[0]!.finalAcknowledged, true);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

it("issue2416 live FINAL success that forgets the generation reports uploaded, not record_removed", async () => {
  const f = await fixture(false, os.tmpdir(), true);
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.finalError = new Error("network unavailable");
    assert.equal((await f.capture(record)).reason, "upload_transient");
    const pending = (await f.coordinator.inspect("run-1"))[0]!;
    assert.equal(pending.state, "uploaded");
    assert.ok(pending.finalRequest);
    const outcomes: unknown[] = [];
    f.log.info = (message, fields) => {
      if (message === "recovery live re-drive") outcomes.push((fields as { outcome?: unknown }).outcome);
    };
    Object.assign(f.git, { cleanupRecoveryGeneration: async () => "removed" });
    f.state.finalError = undefined;
    f.state.now += 60_000;
    await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
    assert.equal(f.finals.length, 2, "the live pass replays the saved FINAL");
    assert.deepEqual(await f.coordinator.inspect("run-1"), [], "guarded cleanup removed the generation");
    await assert.rejects(fs.readFile(pending.bundlePath!), { code: "ENOENT" });
    assert.deepEqual(outcomes, ["uploaded"]);
  } finally { await f.close(); }
});

for (const variant of ["network", "5xx", "timeout", "generation_not_ended", "attention", "quota"] as const) {
  it(`issue2416 retained FINAL reconciliation preserves retry classification ${variant}`, async () => {
    const f = await fixture(false, os.tmpdir(), true);
    try {
      const warnings: string[] = [];
      f.log.warn = message => { warnings.push(message); };
      const record = await f.freeze();
      assert.ok(record);
      f.state.finalError = variant === "quota"
        ? new RequestError("POST", "/api/worker/runs/run-1/recovery/release", 507, JSON.stringify({ reason: "quota" }))
        : variant === "5xx"
        ? new RequestError("POST", "/api/worker/runs/run-1/recovery/release", 503, "service unavailable")
        : variant === "timeout" ? new DOMException("FINAL timed out", "TimeoutError")
        : new Error("network unavailable");
      const reason = variant === "generation_not_ended" ? "generation_not_ended"
        : variant === "attention" ? "capture_failure_requires_attention" : "capture_available";
      const reconcile = f.client.reconcileRecoveryCapture!;
      let reconciliations = 0;
      f.client.reconcileRecoveryCapture = async (run, id, request) => {
        reconciliations++;
        const response = await reconcile(run, id, request);
        assert.equal(response.outcome, "retained");
        assert.ok("reason" in response);
        assert.equal(response.reason, "capture_available");
        return { ...response, reason };
      };
      const outcome = await f.capture(record);
      assert.equal(reconciliations, 1, "the receipt endpoint is reached after FINAL fails");
      const expected = variant === "attention" ? reason : variant === "quota" ? "storage_quota_exceeded" : "upload_transient";
      assert.equal(outcome.reason, expected);
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(before.state, "uploaded");
      assert.ok(before.finalRequest);
      assert.equal(before.finalAcknowledged, undefined);
      assert.equal(before.reason, variant === "attention" ? reason : undefined);
      const capture = [...f.captures.values()][0]!;
      assert.ok(capture.manifest, "the retained capture has healthy available bytes");
      assert.ok(Date.parse(capture.expires!) > f.state.now);
      const bytes = await fs.readFile(before.bundlePath!);
      const pins = structuredClone(f.state.candidates);
      const assertPending = async () => {
        const current = (await f.coordinator.inspect("run-1"))[0]!;
        assert.deepEqual(current, before, "retries preserve the journal and exact FINAL identity");
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.deepEqual(f.state.candidates, pins);
        assert.equal(f.state.pinDeletes, 0);
        assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "pending");
        assert.equal(f.reserves(), 1);
        assert.equal(f.state.uploads, 1);
        assert.equal(f.state.produced, 1);
        assert.ok(f.finals.every(request => canonicalJson(request) === canonicalJson(f.finals[0])));
        assert.equal(warnings.includes("recovery: inventory requires owner attention"), variant === "attention");
      };
      const live = () => f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      await live();
      assert.equal(f.finals.length, 2, "first transient live pass reaches FINAL");
      await assertPending();
      if (variant === "attention") {
        f.state.now += 30_000;
        await live();
        assert.equal(f.finals.length, 2, "owner-attention retry respects its per-record delay");
        await assertPending();
        f.state.now += 30_000;
        await live();
        assert.equal(f.finals.length, 3, "owner-attention retry remains eligible when due");
        await assertPending();
      } else {
        f.state.now += 60_000 - 1;
        await live();
        assert.equal(f.finals.length, 2, "first transient delay is 60 seconds");
        f.state.now++;
        await live();
        assert.equal(f.finals.length, 3, "second transient live pass reaches FINAL");
        await assertPending();
        f.state.now += 120_000 - 1;
        await live();
        assert.equal(f.finals.length, 3, "second transient delay doubles to 120 seconds");
        f.state.now++;
        f.state.finalError = undefined;
        await live();
        assert.equal(f.finals.length, 4);
        const after = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(after.finalAcknowledged, true);
        assert.deepEqual(after.finalRequest, before.finalRequest);
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.deepEqual(f.state.candidates, pins);
        assert.equal(f.state.pinDeletes, 0);
      }
    } finally { await f.close(); }
  });
}

for (const phase of ["reserve-count", "upload"] as const) {
  it(`U1 guarded ${phase} quota retains source and bytes through live and restart refusals`, async () => {
    const f = await fixture();
    try {
      const quota = new RequestError("POST", "/api/worker/recovery", 507, JSON.stringify({ reason: "quota" }));
      let refused = true;
      let uploadAttempts = 0;
      const upload = f.client.uploadRecoveryBundle;
      f.client.uploadRecoveryBundle = async (run, id, manifest, stream) => {
        uploadAttempts++;
        if (refused && phase === "upload") {
          for await (const chunk of stream) assert.ok(chunk);
          throw quota;
        }
        return upload(run, id, manifest, stream);
      };
      if (phase === "reserve-count") f.state.reserveError = quota;
      const record = await f.freeze();
      assert.ok(record);
      assert.equal((await f.capture(record)).reason, "storage_quota_exceeded");
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(before.state, "needs_action");
      assert.equal(before.reason, "storage_quota_exceeded");
      assert.equal(before.serverCaptureId, phase === "reserve-count" ? undefined : "server-1");
      const bytes = await fs.readFile(before.bundlePath!);
      const pins = structuredClone(f.state.candidates);
      const retained = async (coordinator: RecoveryCoordinator) => {
        assert.deepEqual((await coordinator.inspect("run-1"))[0], before);
        assert.deepEqual(await fs.readFile(before.bundlePath!), bytes);
        assert.deepEqual(f.state.candidates, pins);
        assert.equal(f.state.produced, 1);
        assert.equal(f.state.pinDeletes, 0);
        assert.equal(f.finals.length, 0);
        assert.equal(await coordinator.inventoryCleanupState("run-1", 7), "pending");
      };
      const attempts = () => phase === "reserve-count" ? f.reserves() : uploadAttempts;
      const live = () => f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      await live();
      assert.equal(attempts(), 2, "guarded quota is eligible for live retry");
      await retained(f.coordinator);
      f.state.now += 60_000 - 1;
      await live();
      assert.equal(attempts(), 2, "quota keeps transient backoff");
      f.state.now++;
      await live();
      assert.equal(attempts(), 3);
      await retained(f.coordinator);
      f.state.now += 120_000 - 1;
      await live();
      assert.equal(attempts(), 3, "repeated quota doubles backoff");

      const restarted = f.make();
      await restarted.resumePending();
      assert.equal(attempts(), 4, "restart retries without reproducing");
      await retained(restarted);
      refused = false;
      f.state.reserveError = undefined;
      await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const after = (await restarted.inspect("run-1"))[0]!;
      assert.equal(after.state, "uploaded");
      assert.equal(after.reason, undefined);
      assert.equal(after.finalAcknowledged, true);
      assert.equal(after.serverCaptureId, "server-1");
      for (const key of ["captureId", "sourceSha", "bundlePath", "checksum", "byteSize", "chunkCount", "coverageDigest", "generation"] as const) {
        assert.equal(after[key], before[key], key);
      }
      assert.deepEqual(await fs.readFile(after.bundlePath!), bytes);
      assert.equal(f.state.produced, 1);
      assert.equal(f.captures.size, 1, "count refusals allocate no server capture");
      assert.equal(new Set(f.reserveKeys).size, 1, "every reserve reuses the original identity");
      assert.equal(f.finals.length, 1, "only successful upload permits FINAL");
    } finally { await f.close(); }
  });
}

for (const phase of ["capture", "FINAL"] as const) {
  for (const credential of [false, true]) {
    it(`guarded ${phase} ${credential ? "credential rejection" : "transient failure"} spaces live retries`, async () => {
      const f = await fixture();
      try {
        const record = await f.freeze();
        assert.ok(record);
        const error = credential
          ? new RequestError("POST", "/api/worker/recovery", 401, "unauthorized")
          : new Error("network unavailable");
        if (phase === "capture") f.state.reserveError = error;
        else f.state.finalError = error;
        const outcome = await f.capture(record);
        assert.equal(outcome.reason, credential ? "credential_rejected" : phase === "capture" ? "capture_error" : "upload_transient");
        const before = (await f.coordinator.inspect("run-1"))[0]!;
        await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now + 1 });
        const pending = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(pending.finalAcknowledged, undefined);
        if (phase === "FINAL") {
          assert.equal(pending.state, "uploaded");
          assert.deepEqual(pending.finalRequest, before.finalRequest);
        }
        const attempts = phase === "capture" ? f.reserves() : f.finals.length;
        f.state.now += 30_000;
        await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: credential ? 1000 : f.state.now });
        assert.equal(phase === "capture" ? f.reserves() : f.finals.length, attempts);
        f.state.now += 30_000;
        f.state.reserveError = undefined;
        f.state.finalError = undefined;
        await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
        const after = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(after.finalAcknowledged, true);
        if (phase === "FINAL") {
          assert.equal(before.state, "uploaded");
          assert.equal(after.state, "uploaded");
          assert.deepEqual(after.finalRequest, before.finalRequest);
          assert.ok(f.finals.every(request => canonicalJson(request) === canonicalJson(f.finals[0])));
          assert.equal(f.reserves(), 1);
        }
      } finally { await f.close(); }
    });
  }
}

it("final inventory ACK covers an earlier available aggregate without treating it as an adopted head", async () => {
  const f = await fixture();
  try {
    f.state.status = "running";
    const earlier = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", locallyQuiescent: true,
    });
    assert.ok(earlier);
    await f.capture(earlier);
    assert.equal(f.finals.length, 0, "an active generation cannot finalize its earlier archive");
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/b", contexts: [structuredClone(f.context)] });
    f.state.status = "failed";
    const covering = await f.freeze(H2);
    assert.ok(covering);
    assert.notEqual(covering.captureId, earlier.captureId);
    await f.capture(covering);
    const records = await f.coordinator.inspect(f.context.runId);
    const final = records.find(r => r.captureId === covering.captureId)!;
    assert.equal(final.finalAcknowledged, true);
    assert.notEqual(final.serverCaptureId, records.find(r => r.captureId === earlier.captureId)?.serverCaptureId);
    assert.equal(await f.coordinator.inventoryCleanupState(f.context.runId, f.context.generation), "acknowledged");
  } finally { await f.close(); }
});

it("exact disposition source absent from owed refs is included without invented production", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze(H2);
    assert.ok(record);
    assert.ok(f.aggregates.at(-1)?.includes(H2));
    assert.equal(record.originalSourceSha, H2);
    assert.deepEqual(record.originalRoots?.map(r => r.sha), [H]);
    assert.equal((await f.coordinator.inspect("run-1")).length, 1);
  } finally { await f.close(); }
});

it("snapshot identity preserves producer context and creates a distinct immutable archive", async () => {
  const f = await fixture();
  try {
    const first = await f.freeze();
    assert.ok(first);
    assert.equal((await f.freeze())?.captureId, first.captureId);
    f.state.candidates[0]!.contexts[0]!.branch = "original-producer-branch";
    const next = await f.freeze();
    assert.ok(next);
    assert.notEqual(next.captureId, first.captureId);
    const records = await f.coordinator.inspect("run-1");
    assert.equal(records.length, 2);
    assert.deepEqual(records.find(r => r.captureId === first.captureId)?.originalRoots, first.originalRoots);
  } finally { await f.close(); }
});

it("boot uses a new exact source fingerprint when owed roots stayed unchanged", async () => {
  const f = await fixture();
  try {
    f.state.expires = "invalid";
    const old = await f.freeze();
    assert.ok(old);
    await f.capture(old);
    const before = (await f.coordinator.inspect("run-1")).find(r => r.captureId === old.captureId)!;
    await f.coordinator.pin({
      runId: "run-1", generation: 7, inventoryGuarded: true,
      sourceSha: H2, kind: "issue", branch: "task",
    });
    const restarted = f.make();
    await restarted.snapshotOwedInventory();
    const reconstructed = await restarted.materializeBootInventory();
    assert.equal(reconstructed.length, 1);
    assert.notEqual(reconstructed[0]!.captureId, old.captureId);
    assert.equal(reconstructed[0]!.originalSourceSha, H2);
    assert.equal(reconstructed[0]!.inventoryCurrentSha, H2);
    assert.notEqual(reconstructed[0]!.coverageDigest, old.coverageDigest);
    assert.deepEqual((await restarted.inspect("run-1")).find(r => r.captureId === old.captureId), before);
    assert.ok(f.aggregates.some(roots => roots.includes(H) && roots.includes(H2)));
  } finally { await f.close(); }
});

it("an original-source pin never rewrites a frozen aggregate in the same real generation", async () => {
  const f = await fixture();
  try {
    const frozen = await f.freeze();
    assert.ok(frozen);
    const before = structuredClone(frozen);
    const original = await f.coordinator.pin({
      runId: "run-1", generation: 7, inventoryGuarded: true,
      sourceSha: H2, kind: "issue", branch: "task",
    });
    assert.ok(original);
    assert.notEqual(original.captureId, frozen.captureId);
    assert.equal(original.sourceSha, H2);
    const records = await f.coordinator.inspect("run-1");
    assert.equal(records.length, 2);
    assert.deepEqual(records.find(record => record.captureId === frozen.captureId), before);
    assert.equal((await f.freeze())?.captureId, frozen.captureId);
  } finally { await f.close(); }
});

it("exact-generation clone-only source journal blocks older uploaded FINAL after restart", async () => {
  const f = await fixture();
  try {
    f.state.expires = "invalid";
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    await f.coordinator.pin({
      runId: "run-1", generation: 7, inventoryGuarded: true,
      sourceSha: H2, kind: "issue", branch: "task",
    });
    f.state.expires = "2099-01-01T00:00:00Z";
    await f.make().resumePending(undefined, [record]);
    assert.deepEqual(f.finals, []);
    assert.equal(f.state.open, true);
  } finally { await f.close(); }
});

it("positively later-generation source does not invalidate an ACK-lost receipt", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    await f.coordinator.pin({
      runId: "run-1", generation: 8, inventoryGuarded: true,
      sourceSha: H2, kind: "issue", branch: "task",
    });
    f.state.candidates[0]!.contexts.push({ ...f.context, generation: 8 });
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/later",
      contexts: [{ ...f.context, generation: 8 }] });
    f.state.cloneHeads = [H2];
    f.state.ownGeneration = 8;
    f.state.loseAck = false;
    await f.make().resumePending(undefined, [record]);
    assert.equal(f.finals.length, 2);
    assert.equal((await f.coordinator.inspect("run-1")).find(r => r.captureId === record.captureId)?.finalAcknowledged, true);
  } finally { await f.close(); }
});

it("retained clone blocks settled FINAL and unreadable clone evidence never means empty", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    const record = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", settledEvidence: "forge_no_output",
    });
    assert.ok(record);
    f.state.cloneReadable = false;
    await f.capture(record);
    assert.deepEqual(f.finals, []);
    f.state.cloneReadable = true;
    f.state.cloneHeads = [H2];
    await f.make().resumePending(undefined, [record]);
    assert.deepEqual(f.finals, []);
    assert.equal(f.state.open, true);
  } finally { await f.close(); }
});

it("ACK-lost archive receipt stays immutable when a new unattributed clone head appears", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    const before = (await f.coordinator.inspect("run-1"))[0]!.finalRequest;
    assert.ok(before);
    f.state.cloneHeads = [H2];
    f.state.loseAck = false;
    await f.make().resumePending(undefined, [record]);
    assert.equal(f.finals.length, 1);
    const pending = (await f.coordinator.inspect("run-1"))[0]!;
    assert.deepEqual(pending.finalRequest, before);
    assert.equal(pending.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

it("closed hold cannot reserve and active generation cannot send final RPC", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.open = false;
    await f.capture(record);
    assert.equal(f.reserves(), 0);
    assert.deepEqual(f.finals, []);
  } finally { await f.close(); }
});

it("malformed expiry never closes a guarded hold", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.expires = "not-a-date";
    await f.capture(record);
    assert.deepEqual(f.finals, []);
    assert.equal(f.reserves(), 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.state, "uploaded");
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalRequest, undefined);
  } finally { await f.close(); }
});

it("discovery with no journal survives active API until a later spaced live pass", async () => {
  const f = await fixture();
  try {
    f.state.status = "running";
    await f.coordinator.snapshotOwedInventory();
    assert.deepEqual(await f.coordinator.materializeBootInventory(), []);
    f.state.status = "failed";
    await f.coordinator.resumeLive({ authenticatedAtMs: 1000, isExecuting: () => false });
    assert.equal((await f.coordinator.inspect("run-1")).length, 1);
    assert.equal(f.reserves(), 1);
  } finally { await f.close(); }
});


it("active API permits local reaped freeze but refuses final RPC until the generation ends", async () => {
  const f = await fixture();
  try {
    f.state.status = "running";
    assert.equal(await f.freeze(), undefined);
    const record = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", locallyQuiescent: true,
    });
    assert.ok(record);
    assert.equal((await f.capture(record)).state, "uploaded");
    assert.equal(f.reserves(), 1);
    assert.deepEqual(f.finals, []);
    f.state.status = "failed";
    await f.coordinator.resumePending(undefined, [record]);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
  } finally { await f.close(); }
});

it("earlier uploaded archive cannot release added roots; a new snapshot preserves it", async () => {
  const f = await fixture();
  try {
    f.state.expires = "invalid";
    const first = await f.freeze();
    assert.ok(first);
    assert.equal((await f.capture(first)).state, "uploaded");
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/b", contexts: [f.context] });
    f.state.expires = "2099-01-01T00:00:00Z";
    await f.coordinator.resumePending(undefined, [first]);
    assert.deepEqual(f.finals, []);
    const next = await f.freeze();
    assert.ok(next);
    assert.notEqual(first.captureId, next.captureId);
    const old = (await f.coordinator.inspect("run-1")).find(r => r.captureId === first.captureId)!;
    assert.equal(old.sourceSha, first.sourceSha);
    assert.equal(old.coverageDigest, first.coverageDigest);
    assert.equal(old.finalRequest, undefined);
  } finally { await f.close(); }
});

it("lost final ACK replays exact uploaded request after restart with closed hold; wrong ACK retains", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.loseAck = true;
    assert.equal((await f.capture(record)).state, "uploaded");
    assert.equal(f.finals.length, 1);
    const pending = (await f.coordinator.inspect("run-1"))[0]!;
    assert.ok(pending.finalRequest);
    assert.equal(pending.finalAcknowledged, undefined);
    f.state.loseAck = false;
    f.state.wrongAck = true;
    const restarted = f.make();
    const snapshot = await restarted.snapshotBootRecords();
    assert.equal(snapshot.length, 1);
    await restarted.resumePending(undefined, snapshot);
    assert.deepEqual(f.finals[1], f.finals[0]);
    assert.equal((await restarted.inspect("run-1"))[0]?.finalAcknowledged, undefined);
    f.state.wrongAck = false;
    await restarted.resumePending(undefined, snapshot);
    assert.equal(f.finals.length, 2, "immediate retry after a wrong ACK remains paced");
    assert.equal((await restarted.inspect("run-1"))[0]?.finalAcknowledged, undefined);
    f.state.now += 60_000;
    await restarted.resumePending(undefined, snapshot);
    assert.deepEqual(f.finals[2], f.finals[0]);
    assert.equal((await restarted.inspect("run-1"))[0]?.finalAcknowledged, true);
    assert.equal(f.reserves(), 1);
  } finally { await f.close(); }
});

it("settled ACK loss retries the same request after its exact hold closes", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.status = "completed";
    const record = await f.coordinator.freezeInventory({
      context: f.context, currentSha: H, defaultBranch: "main", settledEvidence: "publication",
    });
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    assert.equal(f.finals.length, 1);
    assert.equal(f.state.open, false);
    f.state.loseAck = false;
    const restarted = f.make();
    await restarted.resumePending();
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1], f.finals[0]);
    assert.equal((await restarted.inspect("run-1"))[0]?.finalAcknowledged, true);
    assert.equal(f.reserves(), 0);
  } finally { await f.close(); }
});

it("confirmed containment removes owed pins without changing an uploaded final archive retry", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    const identity = (await f.coordinator.inspect("run-1"))[0]!.finalRequest;
    f.state.candidates = []; // Git reconcile removed only remotely confirmed roots.
    f.state.loseAck = false;
    const restarted = f.make();
    await restarted.resumePending();
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1], f.finals[0]);
    const acknowledged = (await restarted.inspect("run-1"))[0]!;
    assert.deepEqual(acknowledged.finalRequest, identity);
    assert.equal(acknowledged.finalAcknowledged, true);
    assert.deepEqual(acknowledged.originalRoots, record.originalRoots);
    assert.equal(f.reserves(), 1);
  } finally { await f.close(); }
});

it("a later active unguarded claim still proves the original guarded generation ended", async () => {
  const f = await fixture();
  try {
    f.state.ownGeneration = 8;
    f.state.ownGuarded = false;
    f.state.status = "running";
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.finalAcknowledged, true);
  } finally { await f.close(); }
});

it("new roots after durable final request fail closed without replacing its identity", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.loseAck = true;
    await f.capture(record);
    const before = (await f.coordinator.inspect("run-1"))[0]!.finalRequest;
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/b", contexts: [f.context] });
    f.state.open = true;
    assert.equal(await f.freeze(), undefined);
    await f.coordinator.resumePending(undefined, [record]);
    const pending = (await f.coordinator.inspect("run-1"))[0]!;
    assert.deepEqual(pending.finalRequest, before);
    assert.equal(pending.reason, "inventory_quiescence_breach");
    assert.equal(f.finals.length, 1);
  } finally { await f.close(); }
});

it("feature loss blocks reserve and pending final retry without stripping coverage", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.feature = false;
    await f.capture(record);
    assert.equal(f.reserves(), 0);
    assert.deepEqual(f.finals, []);
    f.state.feature = true;
    f.state.loseAck = true;
    await f.capture(record);
    f.state.feature = false;
    await f.coordinator.resumePending(undefined, [record]);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.coverageDigest, record.coverageDigest);
  } finally { await f.close(); }
});

it("failed capture retains exact inventory and hold without final RPC", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.failProduce = true;
    assert.equal((await f.capture(record)).state, "needs_action");
    const retained = (await f.coordinator.inspect("run-1"))[0]!;
    assert.deepEqual(retained.originalRoots, record.originalRoots);
    assert.equal(retained.reason, "bundle_failed");
    await f.coordinator.forgetGeneration("run-1", 7);
    assert.equal((await f.coordinator.inspect("run-1")).length, 1);
    assert.equal(f.reserves(), 0);
    assert.deepEqual(f.finals, []);
  } finally { await f.close(); }
});

it("MAC tampering and authenticated malformed producer context never become empty settlement", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    const file = path.join(f.root, "journal", "run-1", record.captureId + ".json");
    const saved = await fs.readFile(file, "utf8");
    const tampered = JSON.parse(saved);
    tampered.originalRoots[0].contexts[0].branch = "tampered";
    await fs.writeFile(file, JSON.stringify(tampered));
    assert.deepEqual(await f.coordinator.inspect("run-1"), []);
    const malformed = JSON.parse(saved);
    malformed.originalRoots[0].contexts[0].kind = "invented-kind";
    const { mac: _oldMac, ...payload } = malformed;
    const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
    malformed.mac = createHmac("sha256", key).update(canonicalJson(payload)).digest("hex");
    await fs.writeFile(file, JSON.stringify(malformed));
    await f.coordinator.resumePending(undefined, [record]);
    assert.deepEqual(await f.coordinator.inspect("run-1"), []);
    assert.deepEqual(f.finals, []);
  } finally { await f.close(); }
});

it("foreground, boot, live and forget serialize the whole generation without nested lock", async () => {
  const f = await fixture();
  let unblock!: () => void;
  try {
    const first = await f.freeze();
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/b", contexts: [f.context] });
    const second = await f.freeze();
    assert.ok(first);
    assert.ok(second);
    f.state.produceWait = new Promise<void>(resolve => { unblock = resolve; });
    const started = new Promise<void>(resolve => { f.state.onProduce = resolve; });
    const foreground = f.capture(first);
    await started;
    const boot = f.coordinator.resumePending(undefined, [second]);
    await f.coordinator.resumeLive({ authenticatedAtMs: 1000, isExecuting: () => false });
    const forget = f.coordinator.forgetGeneration("run-1", 7);
    assert.equal(f.state.produced, 1);
    unblock();
    await Promise.all([foreground, boot, forget]);
    assert.equal(f.state.produced, 2);
    assert.equal(f.finals.length, 1);
    assert.equal((await f.coordinator.inspect("run-1")).length, 2);
  } finally { unblock?.(); await f.close(); }
});


it("oversized capture keeps the guarded source and never reserves or finalizes", async () => {
  const f = await fixture();
  try {
    const record = await f.freeze();
    assert.ok(record);
    f.state.oversized = true;
    assert.equal((await f.capture(record)).reason, "oversized");
    assert.equal((await f.coordinator.inspect("run-1"))[0]?.coverageDigest, record.coverageDigest);
    assert.equal(f.reserves(), 0);
    assert.deepEqual(f.finals, []);
  } finally { await f.close(); }
});

it("permanent oversized inventory is retained without repeated boot or live production", async () => {
  const f = await fixture();
  try {
    f.state.oversized = true;
    const record = await f.freeze();
    assert.ok(record);
    assert.equal((await f.capture(record)).reason, "oversized");
    const restarted = f.make();
    await restarted.resumePending();
    f.state.now += 100_000;
    await restarted.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: () => false });
    assert.equal(f.state.produced, 1);
    assert.equal(f.reserves(), 0);
    assert.deepEqual(f.finals, []);
    assert.equal((await restarted.inspect("run-1"))[0]?.reason, "oversized");
  } finally { await f.close(); }
});

it("real aggregate bundle imports H and exact disposition H2 with current tree and original production intact", async () => {
  const root = makeScratchRoot("inventory-git-");
  const gitEnv = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null",
    GIT_TERMINAL_PROMPT: "0" };
  const git = (cwd: string, args: string[]) =>
    execFileSync("git", ["-C", cwd, ...args], { env: gitEnv, encoding: "utf8", timeout: 10000 }).trim();
  try {
    const data = path.join(root, "data");
    const repos = path.join(data, "repos");
    const bare = path.join(repos, "repo.git");
    await fs.mkdir(repos, { recursive: true, mode: 0o700 });
    execFileSync("git", ["init", "--bare", bare], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    const work = path.join(root, "work");
    await fs.mkdir(work);
    execFileSync("git", ["init", "-b", "main", work], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    git(work, ["config", "user.name", "fixture"]);
    git(work, ["config", "user.email", "fixture@uzi.local"]);
    git(work, ["config", "commit.gpgsign", "false"]);
    await fs.writeFile(path.join(work, "work.txt"), "base");
    git(work, ["add", "work.txt"]);
    git(work, ["commit", "-m", "base"]);
    const base = git(work, ["rev-parse", "HEAD"]);
    await fs.writeFile(path.join(work, "work.txt"), "original H");
    git(work, ["commit", "-am", "H"]);
    const h = git(work, ["rev-parse", "HEAD"]);
    git(work, ["checkout", "--detach", base]);
    await fs.writeFile(path.join(work, "work.txt"), "current H2");
    git(work, ["commit", "-am", "H2"]);
    const h2 = git(work, ["rev-parse", "HEAD"]);
    git(work, ["push", bare, h + ":refs/heads/producer", h2 + ":refs/heads/current"]);
    const cache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
    const producer: PositiveOwedCandidateContext = {
      runId: "run-real", generation: 1, kind: "issue", branch: "producer", barePath: bare,
      defaultIdentity: { ref: "refs/remotes/origin/main", sha: base },
    };
    assert.equal((await cache.updateTrackingRef(bare, producer.branch, h, { context: producer })).kind, "updated");
    assert.equal((await cache.committedTrackingOwnership(bare, producer.branch, producer.runId, h, 1)).kind, "owned");
    const context = { ...producer, generation: 7, branch: "current" };
    const coordinator = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES,
      recoveryRoot: path.join(data, "recovery"), workerToken: "local-worker-fixture", log: nullLogger(),
      git: cache,
      client: {
        hasFeature: () => true,
        getRunOwnership: async () => ({ status: "failed", claim_generation: 7, inventory_guarded: true }),
        listRecoveryHolds: async () => ({ run_id: "run-real", holds: [{
          hold_id: "hold-real", generation: 7, inventory_guarded: true, has_available_capture: false,
        }] }),
      } as never,
    });
    const record = await coordinator.freezeInventory({
      context, currentSha: h2, originalSourceSha: h2, defaultBranch: "main",
    });
    assert.ok(record);
    assert.deepEqual(record.originalRoots?.map(r => r.sha), [h]);
    assert.equal(record.originalRoots?.[0]?.contexts[0]?.generation, 1);
    assert.equal(record.originalRoots?.[0]?.contexts[0]?.branch, "producer");
    const bundle = await cache.produceRecoveryBundle(bare, {
      sourceSha: record.sourceSha, outPath: path.join(root, "aggregate.bundle"), forgeTip: undefined,
    });
    assert.equal(bundle.selfContained, true);
    const imported = path.join(root, "import.git");
    execFileSync("git", ["init", "--bare", imported], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    git(imported, ["bundle", "unbundle", bundle.bundlePath]);
    for (const sha of [h, h2]) {
      assert.equal(git(imported, ["cat-file", "-t", sha]), "commit");
      git(imported, ["merge-base", "--is-ancestor", sha, record.sourceSha]);
    }
    assert.equal(git(imported, ["rev-parse", record.sourceSha + "^{tree}"]),
      git(imported, ["rev-parse", h2 + "^{tree}"]));
    assert.deepEqual((await cache.enumerateOwedCandidates(bare, "run-real")).map(c => c.sha), [h]);
  } finally { await fs.rm(root, { recursive: true, force: true }); }
});

it("restart from persisted divergent owed refs without a journal uploads an importable inventory", async () => {
  const root = makeScratchRoot("inventory-git-");
  const gitEnv = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null",
    GIT_TERMINAL_PROMPT: "0" };
  const git = (cwd: string, args: string[]) =>
    execFileSync("git", ["-C", cwd, ...args], { env: gitEnv, encoding: "utf8", timeout: 10000 }).trim();
  try {
    const data = path.join(root, "data");
    const repos = path.join(data, "repos");
    const bare = path.join(repos, "repo.git");
    await fs.mkdir(repos, { recursive: true, mode: 0o700 });
    execFileSync("git", ["init", "--bare", bare], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    const work = path.join(root, "work");
    await fs.mkdir(work);
    execFileSync("git", ["init", "-b", "main", work], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    git(work, ["config", "user.name", "fixture"]);
    git(work, ["config", "user.email", "fixture@uzi.local"]);
    git(work, ["config", "commit.gpgsign", "false"]);
    await fs.writeFile(path.join(work, "work.txt"), "base");
    git(work, ["add", "work.txt"]);
    git(work, ["commit", "-m", "base"]);
    const base = git(work, ["rev-parse", "HEAD"]);
    await fs.writeFile(path.join(work, "work.txt"), "original H");
    git(work, ["commit", "-am", "H"]);
    const h = git(work, ["rev-parse", "HEAD"]);
    git(work, ["checkout", "--detach", base]);
    await fs.writeFile(path.join(work, "work.txt"), "current H2");
    git(work, ["commit", "-am", "H2"]);
    const h2 = git(work, ["rev-parse", "HEAD"]);
    git(work, ["push", bare, h + ":refs/heads/producer", h2 + ":refs/heads/current"]);
    const cache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
    const producer: PositiveOwedCandidateContext = {
      runId: "run-real", generation: 1, kind: "issue", branch: "producer", barePath: bare,
      defaultIdentity: { ref: "refs/remotes/origin/main", sha: base },
    };
    assert.equal((await cache.updateTrackingRef(bare, producer.branch, h, { context: producer })).kind, "updated");
    assert.equal((await cache.committedTrackingOwnership(bare, producer.branch, producer.runId, h, 1)).kind, "owned");
    const current: PositiveOwedCandidateContext = { ...producer, branch: "current" };
    assert.equal((await cache.updateTrackingRef(bare, current.branch, h2, { context: current })).kind, "updated");
    assert.equal((await cache.committedTrackingOwnership(bare, current.branch, current.runId, h2, 1)).kind, "owned");
    const recoveryRoot = path.join(data, "recovery");
    assert.equal(await fs.stat(recoveryRoot).then(() => true, () => false), false, "crash precedes any journal");
    // No cache or coordinator RAM crosses the restart boundary.
    const restartedCache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
    restartedCache.fetchDefaultTip = async () => { throw new Error("restart capture must not use a PAT"); };
    let open = true, reserves = 0, uploads = 0, finals = 0;
    const serverId = "00000000-0000-4000-8000-000000001945";
    let manifest: { checksum: string; byte_size: number } | undefined;
    let uploaded = Buffer.alloc(0);
    const coordinator = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES,
      recoveryRoot, workerToken: "local-worker-fixture", log: nullLogger(), git: restartedCache,
      client: {
        hasFeature: (name: string) => name === "recovery_inventory_v1",
        getRunOwnership: async () => ({ status: "failed", claim_generation: 1, inventory_guarded: true }),
        listRecoveryHolds: async (runId: string) => {
          assert.equal(runId, producer.runId);
          return { run_id: runId, holds: open ? [{
            hold_id: "persisted-hold", generation: 1, inventory_guarded: true, has_available_capture: false,
          }] : [] };
        },
        reserveRecoveryCapture: async (runId: string) => {
          assert.equal(runId, producer.runId);
          assert.equal(open, true);
          assert.equal(++reserves, 1, "one bounded reservation");
          return { capture_id: serverId, state: "preparing" };
        },
        uploadRecoveryBundle: async (runId: string, id: string,
          m: { checksum: string; byte_size: number }, stream: AsyncIterable<Uint8Array>) => {
          assert.equal(runId, producer.runId);
          assert.equal(id, serverId);
          assert.equal(open, true);
          const chunks: Buffer[] = [];
          for await (const chunk of stream) chunks.push(Buffer.from(chunk));
          uploaded = Buffer.concat(chunks);
          assert.equal(uploaded.length, m.byte_size);
          assert.equal(createHash("sha256").update(uploaded).digest("hex"), m.checksum);
          manifest = m;
          uploads++;
          return { capture_id: serverId, state: "available", manifest_bound: true };
        },
        getRecoveryCaptureStatus: async () => ({
          capture_id: serverId, state: manifest ? "available" : "preparing", manifest_bound: !!manifest,
          checksum: manifest?.checksum, byte_size: manifest?.byte_size, expires_at: "2099-01-01T00:00:00Z",
        }),
        releaseRecoveryCustody: async (runId: string, generation: number) => {
          assert.equal(runId, producer.runId);
          assert.equal(generation, 1);
          assert.equal(uploads, 1);
          assert.equal(open, true);
          finals++;
          open = false;
          return { run_id: runId, generation, released: true, holds_released: 1 };
        },
      } as never,
    });
    assert.deepEqual(await coordinator.snapshotBootRecords(), []);
    await coordinator.snapshotOwedInventory();
    const records = await coordinator.materializeBootInventory();
    assert.equal(records.length, 1);
    const record = records[0]!;
    assert.deepEqual(record.originalRoots?.map(r => r.sha).sort(), [h, h2].sort());
    assert.deepEqual(record.originalRoots?.find(r => r.sha === h)?.contexts, [producer]);
    assert.deepEqual(record.originalRoots?.find(r => r.sha === h2)?.contexts, [current]);
    await coordinator.resumeLive({ authenticatedAtMs: Date.now(), isExecuting: () => false });
    assert.equal(reserves, 1);
    assert.equal(uploads, 1);
    assert.equal(finals, 1);
    assert.deepEqual(await coordinator.inspect(producer.runId), []);
    await assert.rejects(fs.stat(path.join(recoveryRoot, producer.runId)), { code: "ENOENT" });
    assert.equal(git(bare, ["for-each-ref", "--format=%(refname)", "refs/uzi-coverage/", "refs/uzi-recovery-pin/", "refs/uzi-owed/"]), "");
    assert.deepEqual(await restartedCache.enumerateOwedCandidates(bare, producer.runId), []);
    const freshCache = new GitCache(data, nullLogger(), undefined, testGitCacheOptions());
    assert.equal((await freshCache.committedTrackingOwnership(bare, producer.branch, producer.runId, h, 1)).kind, "owned",
      "archive cleanup preserves receipt identity and does not retire publication proof");
    await coordinator.snapshotOwedInventory();
    assert.deepEqual(await coordinator.materializeBootInventory(), [], "retained contexts never reopen closed holds");
    assert.equal(reserves, 1);
    assert.equal(uploads, 1);
    const bundlePath = path.join(root, "download.bundle");
    await fs.writeFile(bundlePath, uploaded);
    const imported = path.join(root, "import");
    execFileSync("git", ["init", imported], { env: gitEnv, stdio: "pipe", timeout: 10000 });
    git(imported, ["bundle", "unbundle", bundlePath]);
    for (const [sha, contents] of [[h, "original H"], [h2, "current H2"]]) {
      assert.equal(git(imported, ["cat-file", "-t", sha!]), "commit");
      git(imported, ["merge-base", "--is-ancestor", sha!, record.sourceSha]);
      git(imported, ["checkout", "--detach", sha!]);
      assert.equal(await fs.readFile(path.join(imported, "work.txt"), "utf8"), contents);
    }
    assert.equal(git(imported, ["rev-parse", record.sourceSha + "^{tree}"]),
      git(imported, ["rev-parse", record.originalSourceSha + "^{tree}"]));
  } finally { await fs.rm(root, { recursive: true, force: true }); }
});

it("a guarded journal never uses the legacy release RPC after feature loss", async () => {
  const root = makeScratchRoot("inventory-");
  const calls: unknown[] = [];
  let feature = true;
  const coordinator = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES,
    recoveryRoot: root, workerToken: "local-worker-fixture", log: nullLogger(),
    client: {
      hasFeature: () => feature,
      releaseRecoveryCustody: async (...args: unknown[]) => {
        calls.push(args);
        return { run_id: "run-1", released: true, holds_released: 1, generation: 7 };
      },
      listRecoveryHolds: async () => ({ run_id: "run-1", holds: [
        { hold_id: "hold-7", generation: 7, inventory_guarded: true, has_available_capture: false },
      ] }),
    } as never,
    git: {} as never,
  });
  try {
    await coordinator.pin({
      runId: "run-1", generation: 7, sourceSha: "a".repeat(40),
      kind: "issue", branch: "task", inventoryGuarded: true,
    });
    feature = false;
    await coordinator.release("run-1", 7, "publication");
    assert.deepEqual(calls, []);
    assert.equal((await coordinator.inspect("run-1")).length, 1);
  } finally { await fs.rm(root, { recursive: true, force: true }); }
});


const diagnosticRetryReasons = [
  "inventory_source_not_quiescent", "inventory_source_not_quiescent:inventory_read_not_verified",
  ...["execution_tail_present", "boundary_exception", "non_linux_host", "live_attempt_path",
    "process_not_quiescent_before_git", "process_not_quiescent_after_git", "worktree_status_dirty",
    "worktree_status_unreadable", "source_identity_changed", "physical_sources_without_boundary"]
    .map(check => "inventory_source_not_quiescent:" + check),
  ...sourceDiagnosticCauses.map(cause => "inventory_source_not_quiescent:inventory_read_not_verified:" + cause),
];
const unknownDiagnosticReasons = [
  "inventory_source_not_quiescent:invented",
  "inventory_source_not_quiescent:worktree_status_dirty:extra",
  "inventory_source_not_quiescent:inventory_read_not_verified:invented",
  "inventory_source_not_quiescent:inventory_read_not_verified:other:extra",
];

async function authenticateDiagnosticRecord(f: Awaited<ReturnType<typeof fixture>>, record: RecoveryRecord, state: string, reason: string) {
  const file = path.join(f.root, "journal", "run-1", record.captureId + ".json");
  const saved = JSON.parse(await fs.readFile(file, "utf8"));
  const { mac: _oldMac, ...payload } = { ...saved, state, reason };
  const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
  const mac = createHmac("sha256", key).update(canonicalJson(payload)).digest("hex");
  await fs.writeFile(file, JSON.stringify({ ...payload, mac }));
}

for (const reason of [...diagnosticRetryReasons, ...unknownDiagnosticReasons]) {
  it(`#2507 needs_action exact retry allowlist ${reason}`, async () => {
    const f = await fixture(true);
    try {
      const record = await f.freeze();
      assert.ok(record);
      f.state.finalError = new Error("ACK unavailable");
      await f.capture(record);
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      await authenticateDiagnosticRecord(f, before, "needs_action", reason);
      delete (f.git as { discoverOwedCandidates?: unknown }).discoverOwedCandidates;
      f.state.finalError = undefined;
      f.state.sourceRefused = true;
      f.state.diagnostic = { check: "worktree_status_dirty" };
      const restarted = f.make(true);
      await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const after = (await restarted.inspect("run-1"))[0]!;
      const eligible = diagnosticRetryReasons.includes(reason);
      assert.equal(after.reason, eligible ? "inventory_source_not_quiescent:worktree_status_dirty" : reason);
      assert.equal(after.finalAcknowledged, undefined);
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.logs.length, eligible ? 1 : 0);
      assert.equal(f.state.open, true);
      assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

for (const reason of unknownDiagnosticReasons) {
  it(`#2507 uploaded unknown suffix still eligible without transient backoff ${reason}`, async () => {
    const f = await fixture();
    try {
      const record = await f.freeze();
      assert.ok(record);
      f.state.expires = "invalid";
      await f.capture(record);
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      await authenticateDiagnosticRecord(f, before, "uploaded", reason);
      delete (f.git as { discoverOwedCandidates?: unknown }).discoverOwedCandidates;
      const restarted = f.make();
      for (let i = 0; i < 2; i++) {
        await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
        f.state.now += 30_000;
      }
      f.state.expires = "2099-01-01T00:00:00Z";
      await restarted.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const after = (await restarted.inspect("run-1"))[0]!;
      assert.equal(after.finalAcknowledged, true, "unknown reason does not grow transient backoff");
      assert.equal(after.reason, reason);
      assert.equal(after.captureId, before.captureId);
      assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

for (const pendingFinal of [false, true]) for (const cause of [undefined, ...sourceDiagnosticCauses]) {
  it(`source refusal repeats backoff without replacing uploaded identity pendingFINAL=${pendingFinal} cause=${cause}`, async () => {
    const f = await fixture(true);
    try {
      const record = await f.freeze();
      assert.ok(record);
      if (pendingFinal) {
        f.state.finalError = new Error("ACK unavailable");
        await f.capture(record);
      } else {
        f.state.onProduce = () => { f.state.sourceRefused = true; };
        await f.capture(record);
      }
      f.state.sourceRefused = true;
      if (cause) f.state.diagnostic = { check: "inventory_read_not_verified", cause };
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      const identity = (r: RecoveryRecord) => [r.captureId, r.serverCaptureId, r.sourceSha,
        r.coverageDigest, r.checksum, r.finalRequest];
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const first = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(first.reason, cause ? "inventory_source_not_quiescent:inventory_read_not_verified:" + cause : "inventory_source_not_quiescent");
      assert.equal(first.state, "uploaded");
      assert.deepEqual(identity(first), identity(before));
      f.state.now += 30_000;
      f.state.sourceRefused = false;
      f.state.finalError = undefined;
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
      f.state.sourceRefused = true;
      f.state.now += 30_000;
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      f.state.now += 60_000;
      f.state.sourceRefused = false;
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
      f.state.now += 60_000;
      await f.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
      const after = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(after.finalAcknowledged, true);
      assert.equal(after.captureId, before.captureId);
      assert.equal(after.serverCaptureId, before.serverCaptureId);
      if (pendingFinal) assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.reserves(), 1);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.state.produced, 1);
      assert.equal(f.state.open, true);
    } finally { await f.close(); }
  });
}

it("physical clones fail closed without runner boundary even when heads are covered", async () => {
  const f = await fixture();
  try {
    f.git.readInventoryCloneHeads = async () => ({ kind: "verified", heads: [H],
      clones: [{ clonePath: "/retained/task", branch: "task", runId: "run-1" }], foreignOwners: [] }) as never;
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal(f.finals.length, 0);
    assert.equal(f.state.open, true);
    const retained = (await f.coordinator.inspect("run-1"))[0]!;
    assert.equal(retained.state, "uploaded", "available bytes remain uploaded while FINAL is refused");
    assert.equal(retained.reason, "inventory_source_not_quiescent:physical_sources_without_boundary");
    assert.equal(retained.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

// issue #2213 / #1924: the guarded FINAL release is a custody release, so a latched worker must not send it.
type ClientSeam = Record<string, (...args: unknown[]) => Promise<unknown>>;
const clientOf = (f: Awaited<ReturnType<typeof fixture>>): ClientSeam =>
  (f.coordinator as unknown as { client: ClientSeam }).client;

it("issue2213 a quarantine latched before finalization holds the guarded FINAL and keeps the evidence", async () => {
  const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
  const f = await fixture();
  try {
    const client = clientOf(f);
    const upload = client.uploadRecoveryBundle!.bind(client);
    client.uploadRecoveryBundle = async (...args) => {
      const result = await upload(...args);
      latchResidueQuarantine({ cause: "review fixture", site: "after_upload" }, nullLogger());
      return result;
    };
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal(f.finals.length, 0, "no guarded release while quarantine is latched");
    const [kept] = await f.coordinator.inspect("run-1");
    assert.notEqual(kept?.finalAcknowledged, true);
    assert.equal(kept?.state, "uploaded");
    resetResidueQuarantineForTests();
    await f.capture(kept!);
    assert.equal(f.finals.length, 1, "the retained evidence finalizes once unlatched");
  } finally { resetResidueQuarantineForTests(); await f.close(); }
});

it("issue2213 a quarantine during the final status read prevents the guarded FINAL", async () => {
  const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
  const f = await fixture();
  try {
    const client = clientOf(f);
    const status = client.getRecoveryCaptureStatus!.bind(client);
    client.getRecoveryCaptureStatus = async (...args) => {
      const result = await status(...args);
      latchResidueQuarantine({ cause: "review fixture", site: "final_status_read" }, nullLogger());
      return result;
    };
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal(f.finals.length, 0, "no new guarded release while quarantine is latched");
    const [kept] = await f.coordinator.inspect("run-1");
    assert.equal(kept?.finalRequest, undefined, "no FINAL identity is journaled after the latch");
  } finally { resetResidueQuarantineForTests(); await f.close(); }
});

it("issue2213 a quarantine during the FINAL ACK keeps the journal unacknowledged and the bundle local", async () => {
  const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
  const f = await fixture();
  try {
    const client = clientOf(f);
    const release = client.releaseRecoveryCustody!.bind(client);
    client.releaseRecoveryCustody = async (...args) => {
      const result = await release(...args);
      latchResidueQuarantine({ cause: "review fixture", site: "final_ack" }, nullLogger());
      return result;
    };
    const released: string[] = [];
    (f.coordinator as unknown as { onAuthoritativeGenerationReleased?: (run: string, g: number) => void })
      .onAuthoritativeGenerationReleased = run => { released.push(run); };
    const record = await f.freeze();
    assert.ok(record);
    await f.capture(record);
    assert.equal(f.finals.length, 1, "the release was already in flight");
    const [kept] = await f.coordinator.inspect("run-1");
    assert.notEqual(kept?.finalAcknowledged, true, "a latched worker does not journal the ACK");
    assert.deepEqual(released, []);
    await fs.access(kept!.bundlePath!);
  } finally { resetResidueQuarantineForTests(); await f.close(); }
});

for (const uploadFails of [false, true]) {
  it(`guarded thin retained bytes retry without FINAL or reproduction uploadFails=${uploadFails}`, async () => {
    const f = await fixture();
    try {
      f.state.thin = true;
      const record = await f.freeze(); assert.ok(record);
      if (uploadFails) f.state.reserveError = new Error("network unavailable");
      await f.capture(record);
      const before = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(before.selfContained, false);
      assert.deepEqual(before.prerequisiteShas, [H]);
      const bytes = await fs.readFile(before.bundlePath!);
      const produced = f.state.produced;
      f.state.reserveError = undefined;
      await f.make().resumePending(undefined, [before]);
      const uploaded = (await f.coordinator.inspect("run-1"))[0]!;
      assert.equal(uploaded.state, "uploaded");
      assert.equal(uploaded.captureId, before.captureId);
      assert.equal(uploaded.checksum, before.checksum);
      assert.deepEqual(uploaded.prerequisiteShas, before.prerequisiteShas);
      const statusReads = f.state.statusReads;
      await f.capture(uploaded);
      await f.make().resumePending(undefined, [uploaded]);
      assert.equal(f.state.statusReads, statusReads, "thin FINAL never polls status");
      assert.equal(f.finals.length, 0);
      assert.equal(f.state.produced, produced);
      assert.deepEqual(await fs.readFile(uploaded.bundlePath!), bytes);
      assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "pending");
      await f.coordinator.forgetGeneration("run-1", 7);
      assert.equal((await f.coordinator.inspect("run-1")).length, 1);
      assert.equal(f.state.open, true);
    } finally { await f.close(); }
  });
}
for (const corruption of ["missing", "source", "ref", "dependencies", "oversized-header", "metadata"] as const) {
  it(`guarded queued archive FINAL refuses retained evidence ${corruption}`, async () => {
    const f = await fixture();
    try {
      f.state.loseAck = true;
      const record = await f.freeze(); assert.ok(record);
      await f.capture(record);
      const queued = (await f.coordinator.inspect("run-1"))[0]!;
      assert.ok(queued.finalRequest); assert.equal(f.finals.length, 1);
      if (corruption === "missing") await fs.rm(queued.bundlePath!);
      else if (corruption === "metadata") {
        const inner = f.coordinator as unknown as { writeExistingRecord(r: RecoveryRecord, fn: (r: RecoveryRecord) => RecoveryRecord): Promise<RecoveryRecord> };
        await inner.writeExistingRecord(queued, cur => ({ ...cur, selfContained: undefined, prerequisiteShas: undefined }));
      } else {
        const header = corruption === "source" ? `${H} refs/heads/recovered-source`
          : corruption === "ref" ? `${queued.sourceSha} refs/heads/other`
          : corruption === "dependencies" ? `-${H} prerequisite\n${queued.sourceSha} refs/heads/recovered-source`
          : "x".repeat(20 * 1024);
        await fs.writeFile(queued.bundlePath!, `# v2 git bundle\n${header}\n\nPACK`);
      }
      f.state.loseAck = false;
      await f.make().resumePending(undefined, [queued]);
      assert.equal(f.finals.length, 1);
      assert.notEqual((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
      assert.equal(await f.coordinator.inventoryCleanupState("run-1", 7), "pending");
    } finally { await f.close(); }
  });
}

it("maintenance late valid FINAL ACK cannot authorize cleanup and saved FINAL retry shares ambient budget", async () => {
  const { f, before } = await pendingReceiptFixture();
  let now = 0, released = 0;
  const budget = new MaintenanceBudget(600_000, () => now);
  const original = f.client.releaseRecoveryCustody;
  const reserves = f.reserves(), uploads = f.state.uploads;
  let settle!: () => void, entered!: () => void;
  const arrived = new Promise<void>(r => { entered = r; });
  const wait = new Promise<void>(r => { settle = r; });
  Object.assign(f.client, { releaseRecoveryCustody: async (...args: unknown[]) => {
    const passBudget = MaintenanceBudget.current();
    assert.ok(passBudget);
    assert.notEqual(passBudget, budget, "the pass inherits the caller clock without sharing cancellation");
    assert.ok(passBudget.remainingMs() <= budget.remainingMs());
    assert.ok(args[4] instanceof AbortSignal);
    entered(); await wait;
    assert.equal(passBudget.signal.aborted, true);
    assert.equal(args[4].aborted, true);
    return original(...args.slice(0, 4));
  } });
  const restarted = f.make(false, undefined, () => { released++; });
  try {
    let settled = false;
    const pending = MaintenanceBudget.run(budget, () => restarted.resumePending(undefined, [before]))
      .finally(() => { settled = true; });
    await Promise.race([arrived, pending]);
    now = 600_000; assert.throws(() => budget.check());
    await new Promise<void>(r => setImmediate(r));
    assert.equal(settled, false, "the pass joins actual RPC settlement after deadline");
    settle();
    await assert.rejects(pending, /maintenance deadline/);
    const kept = (await restarted.inspect("run-1"))[0]!;
    assert.notEqual(kept.finalAcknowledged, true);
    assert.deepEqual(kept.finalRequest, before.finalRequest);
    assert.equal(released, 0);
    assert.equal(f.state.pinDeletes, 0);
    assert.equal(f.reserves(), reserves); assert.equal(f.state.uploads, uploads);
    assert.throws(() => MaintenanceBudget.run(budget, () => f.make().resumePending(undefined, [kept])), /maintenance deadline/);
  } finally { settle(); budget.dispose(); await f.close(); }
});

it("late capture cancellation after three running exact reads activates once before production", async () => {
  const f = await v2FrozenFixture();
  let mono = 0, factories = 0, reads = 0, produced = false;
  let budget: MaintenanceBudget | undefined;
  const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
  Object.assign(f.client, { getExactRecoveryHold: async () => {
    f.state.status = ++reads <= 3 ? "running" : "cancelled";
    return exact("run-1", 7, f.record.exactHoldBinding!);
  } });
  f.state.onProduce = () => {
    produced = true;
    assert.equal(MaintenanceBudget.current(), budget);
    assert.ok(budget);
    mono = 600_000;
  };
  const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
    factories++; return budget = new MaintenanceBudget(600_000, () => mono);
  } });
  try {
    await assert.rejects(coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" }), /maintenance deadline/);
    assert.equal(produced, true);
    assert.equal(factories, 1);
    assert.equal(f.finals.length, 0);
    assert.equal(f.state.pinDeletes, 0);
  } finally { budget?.dispose(); await f.close(); }
});

for (const state of ["released", "discarded"] as const) it(`late closed ${state} cancellation activates before settlement journal`, async () => {
  const f = await v2FrozenFixture();
  let reads = 0, factories = 0, writes = 0;
  let budget: MaintenanceBudget | undefined;
  const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
  Object.assign(f.client, { getExactRecoveryHold: async () => {
    const result = await exact("run-1", 7, f.record.exactHoldBinding!);
    return { ...closedExactFixture(f.record, result!, state), run_status: ++reads === 1 ? "running" : "cancelled" };
  } });
  const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
    factories++; return budget = new MaintenanceBudget();
  } });
  const write = coordinator["writeExistingRecord"].bind(coordinator);
  Object.assign(coordinator, { writeExistingRecord: async (...args: Parameters<typeof write>) => {
    writes++; assert.ok(budget); assert.equal(MaintenanceBudget.current(), budget);
    return write(...args);
  } });
  try {
    await coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" });
    assert.equal(factories, 1); assert.ok(writes > 0);
    assert.equal(f.finals.length, 0); assert.deepEqual(f.order, []);
  } finally { budget?.dispose(); await f.close(); }
});

it("late cancellation during saved archive FINAL replay keeps identical bytes and rejects a late ACK", async () => {
  const { f, before } = await pendingReceiptFixture();
  let reads = 0, factories = 0, mono = 0;
  let budget: MaintenanceBudget | undefined;
  const reserves = f.reserves(), produced = f.state.produced, uploads = f.state.uploads;
  const release = f.client.releaseRecoveryCustody;
  Object.assign(f.client, {
    getRunOwnership: async () => ({
      status: ++reads === 1 ? "running" : "cancelled", claim_generation: 7, inventory_guarded: true,
    }),
    releaseRecoveryCustody: async (...args: unknown[]) => {
      assert.ok(budget);
      assert.equal(MaintenanceBudget.current(), budget);
      assert.equal(args[4], budget.signal);
      assert.deepEqual(args[3], before.finalRequest!.disposition);
      return release(...args);
    },
  });
  f.state.beforeFinalAck = async () => { mono = 600_000; };
  const coordinator = f.make(false, undefined, undefined, { maintenanceBudget: () => {
    factories++; return budget = new MaintenanceBudget(600_000, () => mono);
  } });
  try {
    await assert.rejects(coordinator.resumePending(undefined, [before]), /maintenance deadline/);
    assert.equal(factories, 1);
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1]![3], before.finalRequest!.disposition);
    const kept = (await coordinator.inspect("run-1"))[0]!;
    assert.notEqual(kept.finalAcknowledged, true);
    assert.deepEqual(kept.finalRequest, before.finalRequest);
    assert.equal(f.reserves(), reserves); assert.equal(f.state.produced, produced); assert.equal(f.state.uploads, uploads);
    assert.equal(f.state.pinDeletes, 0);
  } finally { budget?.dispose(); await f.close(); }
});

for (const state of ["released", "discarded"] as const) {
  it(`freeze refuses a newly closed ${state} exact hold before coverage or replacement FINAL`, async () => {
    const f = await v2FrozenFixture();
    let builds = 0;
    const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
    Object.assign(f.client, {
      getRunOwnership: async () => ({ status: "running", claim_generation: 8, inventory_guarded: true }),
      getExactRecoveryHold: async () => closedExactFixture(f.record, (await exact("run-1", 7, f.record.exactHoldBinding!))!, state),
    });
    Object.assign(f.git, { buildRecoveryCoverage: async () => { builds++; throw new Error("must not freeze settled custody"); } });
    const before = await f.coordinator.inspect("run-1");
    try {
      const record = await f.coordinator.freezeInventory({
        context: f.context, currentSha: H, defaultBranch: "main", repoId: f.record.exactHoldBinding!.repoId,
      });
      assert.equal(record, undefined);
      assert.equal(builds, 0);
      assert.deepEqual(await f.coordinator.inspect("run-1"), before);
      assert.equal(f.finals.length, 0);
    } finally { await f.close(); }
  });
}

for (const entry of ["frozen", "capture"] as const) {
  it(`late ${entry} observation uses the flight-owned budget without starting a second window`, async () => {
    const f = await v2FrozenFixture();
    let mono = 0, reads = 0, callbacks = 0, internalFactories = 0;
    const budget = new MaintenanceBudget(600_000, () => mono);
    const exact = (f.client as RecoveryArchiveClient).getExactRecoveryHold!;
    Object.assign(f.client, { getExactRecoveryHold: async () => {
      f.state.status = ++reads <= (entry === "frozen" ? 3 : 1) ? "running" : "cancelled";
      return exact("run-1", 7, f.record.exactHoldBinding!);
    } });
    f.state.onProduce = () => {
      assert.equal(MaintenanceBudget.current(), budget);
      mono = 600_000;
    };
    const coordinator = f.make(true, undefined, undefined, { maintenanceBudget: () => {
      internalFactories++; return new MaintenanceBudget();
    } });
    const input = {
      record: f.record, barePath: f.context.barePath, defaultBranch: "main",
      onCancellationObserved: () => { callbacks++; return budget; },
    };
    try {
      await assert.rejects(entry === "frozen" ? coordinator.operateFrozenInventory(input) : coordinator.captureAndUpload(input), /maintenance deadline/);
      assert.equal(callbacks, 1); assert.equal(internalFactories, 0);
      assert.equal(budget.remainingMs(), 0);
      assert.throws(() => MaintenanceBudget.run(budget, () => coordinator.operateFrozenInventory(input)), /maintenance deadline/);
      assert.equal(callbacks, 1);
      assert.equal(f.finals.length, 0); assert.equal(f.state.uploads, 0); assert.equal(f.state.pinDeletes, 0);
    } finally { budget.dispose(); await f.close(); }
  });
}

// ---- issue3152: "recovery: re-drive exit" diagnostics -------------------------------------------------

type Issue3152Fixture = Awaited<ReturnType<typeof fixture>>;
type ExitLine = { path: string; reason: string; field?: string; run_id: string; generation: number; capture_id: string };
const ISSUE3152_MESSAGE = "recovery: re-drive exit";
const ISSUE3152_NEVER = 3_600_000;

function issue3152Lines(f: Issue3152Fixture): ExitLine[] {
  const lines: ExitLine[] = [];
  const info = f.log.info;
  f.log.info = (message, fields) => {
    if (message === ISSUE3152_MESSAGE) lines.push(structuredClone(fields) as unknown as ExitLine);
    else info.call(f.log, message, fields);
  };
  return lines;
}

async function issue3152LivePasses(f: Issue3152Fixture, c: RecoveryCoordinator, passes: number, isExecuting: () => boolean = () => false) {
  for (let i = 0; i < passes; i++) {
    f.state.now += ISSUE3152_NEVER;
    await c.resumeLive({ isExecuting, authenticatedAtMs: f.state.now });
  }
}

function issue3152Assert(lines: ExitLine[], from: number, expected: { path: string; reason: string; field?: string }, rec: RecoveryRecord) {
  // A pass may also retire a separately reconstructed capture; keep this assertion
  // scoped to the identity whose exit transition and fixed field set it exercises.
  const fresh = lines.slice(from).filter(line => line.capture_id === rec.captureId);
  assert.equal(fresh.length, 1, `exactly one line, got ${JSON.stringify(fresh)}`);
  const line = fresh[0]!;
  assert.deepEqual(Object.keys(line).sort(), [...(expected.field ? ["field"] : []), "capture_id", "generation", "path", "reason", "run_id"].sort());
  assert.deepEqual(line, { ...expected, run_id: rec.runId, generation: rec.generation, capture_id: rec.captureId });
}

const issue3152Frozen = async (f: Issue3152Fixture, c: RecoveryCoordinator = f.coordinator) => {
  const rec = await c.freezeInventory({ context: f.context, currentSha: H, defaultBranch: "main" });
  assert.ok(rec);
  return rec;
};

/** Make `rec` carry a saved (unaccepted) FINAL by letting the release fail once, then restore the fake. */
async function issue3152SaveFinal(f: Issue3152Fixture, rec: RecoveryRecord): Promise<RecoveryRecord> {
  f.state.finalError = new Error("FINAL rejected before acceptance");
  await f.capture(rec);
  f.state.finalError = undefined;
  const saved = (await f.coordinator.inspect(rec.runId)).find(r => r.captureId === rec.captureId)!;
  assert.ok(saved.finalRequest);
  return saved;
}

function issue3152Backoff(c: RecoveryCoordinator, saved: RecoveryRecord) {
  (c as any).finalRetry.set(saved.captureId, { identity: (c as any).finalRetryIdentity(saved), failures: 1, nextAt: Number.MAX_SAFE_INTEGER });
}

{
  type Arrange = (f: Issue3152Fixture, c: RecoveryCoordinator, rec: RecoveryRecord, world: { executing: boolean }) => Promise<void> | void;
  const cases: Array<{ name: string; reason: string; field?: string; arrange: Arrange; pending?: boolean }> = [
    { name: "executing", reason: "executing", arrange: (_f, _c, _r, w) => { w.executing = true; } },
    { name: "not_live_candidate", reason: "not_live_candidate",
      arrange: (f, _c, r) => patchAuthenticated(f, r, { reason: "inventory_snapshot_changed", state: "needs_action" }) },
    { name: "final_retry_backoff", reason: "final_retry_backoff", arrange: async (f, c, r) => {
      issue3152Backoff(c, await issue3152SaveFinal(f, r));
    } },
    { name: "credentials_blocked", reason: "credentials_blocked", arrange: (_f, c) => { (c as any).credentialBlockedAt = Number.MAX_SAFE_INTEGER; } },
    { name: "inventory_feature", reason: "inventory_not_inactive", field: "inventory_feature", arrange: f => { f.state.feature = false; } },
    { name: "ownership_unsupported", reason: "inventory_not_inactive", field: "ownership_unsupported",
      arrange: f => { delete (f.client as { getRunOwnership?: unknown }).getRunOwnership; } },
    { name: "ownership_lookup_failed", reason: "inventory_not_inactive", field: "ownership_lookup_failed",
      arrange: f => { f.state.ownershipError = new Error("ownership unavailable"); } },
    { name: "ownership_lost_no_hold", reason: "inventory_not_inactive", field: "ownership_lost_no_hold", arrange: f => {
      const body = JSON.stringify({ error: "run not found for this worker" });
      f.state.ownershipError = new RequestError("GET", "/api/worker/runs/run-1/ownership", 404, body, undefined,
        { complete: true, bytes: Buffer.byteLength(body) });
      f.state.open = false;
    } },
    { name: "claim_generation", reason: "inventory_not_inactive", field: "claim_generation", arrange: f => { f.state.ownGeneration = 6; } },
    { name: "inventory_guarded", reason: "inventory_not_inactive", field: "inventory_guarded", arrange: f => { f.state.ownGuarded = false; } },
    { name: "status", reason: "inventory_not_inactive", field: "status", arrange: f => { f.state.status = "running"; } },
    { name: "bare_unresolved", reason: "bare_unresolved", arrange: f => { f.git.resolveRecoveryBareDir = async () => undefined as never; } },
  ];
  for (const c of cases) {
    it(`issue3152 live re-drive exit ${c.name} is logged once per change with a fixed field set`, async () => {
      const f = await fixture();
      try {
        const lines = issue3152Lines(f);
        const rec = await issue3152Frozen(f);
        const world = { executing: false };
        const live = (n: number) => issue3152LivePasses(f, f.coordinator, n, () => world.executing);
        // A first, different reason so this case is also a reason change.
        const first = c.name === "executing" ? "credentials_blocked" : "executing";
        if (first === "executing") world.executing = true; else (f.coordinator as any).credentialBlockedAt = Number.MAX_SAFE_INTEGER;
        await live(3);
        issue3152Assert(lines, 0, { path: "live", reason: first }, rec);
        world.executing = false; (f.coordinator as any).credentialBlockedAt = undefined;
        const before = lines.length;
        await c.arrange(f, f.coordinator, rec, world);
        const finalsBefore = f.finals.length;
        await live(3);
        issue3152Assert(lines, before, { path: "live", reason: c.reason, ...(c.field ? { field: c.field } : {}) }, rec);
        if (c.name === "not_live_candidate") {
          // The invalidated identity stays excluded; reconstruction may now settle
          // an independently proven fresh archive for the same generation (#3561).
          const old = (await f.coordinator.inspect(rec.runId)).find(r => r.captureId === rec.captureId)!;
          assert.ok(old);
          assert.equal(old.reason, "inventory_snapshot_changed");
          assert.equal(old.finalRequest, undefined);
          assert.ok(f.finals.length - finalsBefore <= 1, "reconstruction can settle at most one fresh archive");
          for (const call of f.finals.slice(finalsBefore)) {
            const disposition = call[3] as RecoveryFinalDisposition;
            assert.equal(disposition.kind, "archive");
            assert.notEqual((disposition as { capture_id: string }).capture_id, old.serverCaptureId);
          }
        } else assert.equal(f.finals.length, finalsBefore, "an exit never reaches FINAL");
      } finally { await f.close(); }
    });
  }
}

it("issue3152 pending_generation_report is logged once for an ACKed guarded record", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const c = f.make(false, () => true);
    const rec = await issue3152Frozen(f, c);
    await c.captureAndUpload({ record: rec, barePath: f.context.barePath, defaultBranch: "main" });
    const acked = (await c.inspect(rec.runId))[0];
    assert.equal(acked?.finalAcknowledged, true, "the ACKed record is retained while its report is pending");
    await issue3152LivePasses(f, c, 3);
    issue3152Assert(lines, 0, { path: "live", reason: "pending_generation_report" }, rec);
  } finally { await f.close(); }
});

it("issue3152 credentials_blocked is logged once for a guarded record skipped after a credential failure in the pass", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.status = "completed";
    const lines = issue3152Lines(f);
    const first = await issue3152Frozen(f);
    const second = await f.coordinator.freezeInventory({
      context: { ...f.context, runId: "run-2" }, currentSha: H, defaultBranch: "main",
    });
    assert.ok(second);
    f.state.finalError = new RequestError("POST", "/api/worker/runs/run-1/recovery/release", 401, "unauthorized");
    await issue3152LivePasses(f, f.coordinator, 1);
    const skipped = lines.filter(l => l.reason === "credentials_blocked");
    assert.equal(skipped.length, 1, JSON.stringify(lines));
    assert.equal(skipped[0]!.path, "live");
    assert.ok([first.captureId, second.captureId].includes(skipped[0]!.capture_id));
    assert.equal(f.finals.length, 1, "the second record never reached FINAL");
  } finally { await f.close(); }
});

it("issue3152 live_pass_cap is logged once per dropped record across passes", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.status = "completed";
    const lines = issue3152Lines(f);
    const a = await issue3152Frozen(f);
    const b = await f.coordinator.freezeInventory({ context: { ...f.context, runId: "run-2" }, currentSha: H, defaultBranch: "main" });
    assert.ok(b);
    (f.coordinator as any).liveMaxPerPass = 1;
    (f.coordinator as any).liveStep = async () => "ok";
    await issue3152LivePasses(f, f.coordinator, 4);
    const capped = lines.filter(l => l.reason === "live_pass_cap");
    assert.equal(capped.length, 1, JSON.stringify(lines));
    assert.ok([a.captureId, b.captureId].includes(capped[0]!.capture_id));
    assert.equal(capped[0]!.path, "live");
  } finally { await f.close(); }
});

it("issue3152 cycle_busy is logged once while another capture holds the record cycle", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    let release!: () => void;
    f.state.produceWait = new Promise<void>(resolve => { release = resolve; });
    const entered = new Promise<void>(resolve => { f.state.onProduce = resolve; });
    const held = f.capture(rec);
    await entered;
    f.git.discoverOwedCandidates = undefined as never;
    await issue3152LivePasses(f, f.coordinator, 3);
    issue3152Assert(lines, 0, { path: "live", reason: "cycle_busy" }, rec);
    release();
    await held;
  } finally { await f.close(); }
});

it("issue3152 boot path logs record_unavailable and final_retry_backoff with the boot label", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    // Snapshot still ready, current record in retry backoff: the pendingStep re-check.
    const saved = await issue3152SaveFinal(f, rec);
    const c = f.make();
    // The snapshot check clears a retry whose identity differs, so the backoff lands between the
    // snapshot check and pendingStep's re-read of the record.
    const read = (c as any).readRecord.bind(c);
    (c as any).readRecord = async (...args: unknown[]) => { issue3152Backoff(c, saved); return read(...args); };
    const stale = { ...saved, finalRequest: undefined } as RecoveryRecord;
    for (let i = 0; i < 3; i++) await c.resumePending(undefined, [stale]);
    issue3152Assert(lines, 0, { path: "boot", reason: "final_retry_backoff" }, rec);
    // Boot snapshot check: the snapshot itself is in backoff.
    const before = lines.length;
    const c4 = f.make();
    const read4 = (c4 as any).readRecord.bind(c4);
    (c4 as any).readRecord = async (...args: unknown[]) => { issue3152Backoff(c4, saved); return read4(...args); };
    await (c4 as any).pendingStep(stale, undefined, "terminal_source");
    assert.equal(lines.length, before + 1);
    assert.equal(lines[before]!.path, "terminal_source");
    const c2 = f.make();
    issue3152Backoff(c2, saved);
    const mark = lines.length;
    for (let i = 0; i < 3; i++) await c2.resumePending(undefined, [saved]);
    issue3152Assert(lines, mark, { path: "boot", reason: "final_retry_backoff" }, rec);
    // The record vanishes between the snapshot and the re-read.
    await fs.rm(path.join(f.root, "journal", rec.runId, rec.captureId + ".json"));
    const c3 = f.make();
    const gone = lines.length;
    for (let i = 0; i < 3; i++) await c3.resumePending(undefined, [stale]);
    issue3152Assert(lines, gone, { path: "boot", reason: "record_unavailable" }, rec);
  } finally { await f.close(); }
});

{
  const early: Array<{ name: string; reason: string; field?: string;
    arrange: (f: Issue3152Fixture, c: RecoveryCoordinator, rec: RecoveryRecord) => Promise<RecoveryRecord> | RecoveryRecord }> = [
    { name: "executing", reason: "executing", arrange: (_f, c, r) => { (c as any).isExecuting = () => true; return r; } },
    { name: "not_live_candidate", reason: "not_live_candidate",
      arrange: (_f, _c, r) => ({ ...r, state: "needs_action", reason: "inventory_snapshot_changed" } as RecoveryRecord) },
    // Only a record that is no longer guarded can be a live candidate without a coverage digest; the
    // guard is the caller's, so this code is a defensive exit reached by calling resumeInventory directly.
    { name: "no_coverage_digest", reason: "no_coverage_digest", arrange: (_f, _c, r) => ({ ...r, inventoryGuarded: false, state: "bundled",
      bundlePath: "bundle", byteSize: 1, checksum: "c", chunkCount: 1, coverageDigest: undefined } as RecoveryRecord) },
    { name: "final_retry_backoff", reason: "final_retry_backoff", arrange: async (f, c, r) => {
      const saved = await issue3152SaveFinal(f, r); issue3152Backoff(c, saved); return saved;
    } },
    { name: "generation", reason: "inventory_not_inactive", field: "generation", arrange: (_f, _c, r) => ({ ...r, generation: 0 }) },
    { name: "bare_dir_missing", reason: "bare_dir_missing", arrange: (_f, _c, r) => ({ ...r, bareDir: undefined }) },
  ];
  for (const e of early) {
    // These exits are unreachable through livePass (its filter takes them first) and through the boot
    // sweep (pendingStep re-checks first); resumeInventory is the smallest seam that reaches them.
    it(`issue3152 resumeInventory early exit ${e.name} is logged once across repeated calls`, async () => {
      const f = await fixture();
      try {
        const lines = issue3152Lines(f);
        const rec = await issue3152Frozen(f);
        const record = await e.arrange(f, f.coordinator, rec);
        const finalsBefore = f.finals.length;
        const from = lines.length;
        for (let i = 0; i < 3; i++) await (f.coordinator as any).resumeInventory(record, undefined, undefined, "live");
        issue3152Assert(lines, from, { path: "live", reason: e.reason, ...(e.field ? { field: e.field } : {}) }, record);
        assert.equal(f.finals.length, finalsBefore);
      } finally { await f.close(); }
    });
  }
}

it("issue3152 inventory_not_inactive reports field executing when the run starts executing after the early check", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    let calls = 0;
    (f.coordinator as any).isExecuting = () => ++calls > 1;
    for (let i = 0; i < 3; i++) { calls = 0; await (f.coordinator as any).resumeInventory(rec, undefined, undefined, "live"); }
    issue3152Assert(lines, 0, { path: "live", reason: "inventory_not_inactive", field: "executing" }, rec);
  } finally { await f.close(); }
});

it("issue3152 a pass that reaches frozenOperationCycle logs no re-drive exit and a later exit is a new transition", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    const world = { executing: true };
    await issue3152LivePasses(f, f.coordinator, 2, () => world.executing);
    assert.equal(lines.length, 1);
    world.executing = false;
    let cycles = 0;
    const real = (f.coordinator as any).frozenOperationCycle.bind(f.coordinator);
    (f.coordinator as any).frozenOperationCycle = async (...args: unknown[]) => { cycles++; return real(...args); };
    await issue3152LivePasses(f, f.coordinator, 1, () => world.executing);
    assert.equal(cycles, 1, "the pass reached frozenOperationCycle");
    assert.equal(lines.length, 1, "no exit line on the progressing pass");
    assert.equal((f.coordinator as any).redriveExitLogged.size, 0, "progress clears the stored reason");
    void rec;
  } finally { await f.close(); }
});

it("issue3152 the dedup map is bounded, evicts the oldest and prunes removed captures", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    const c = f.coordinator as any;
    const note = (n: number) => c.noteRedriveExit("live", { ...rec, captureId: `cap-${n}` }, "executing");
    for (let n = 0; n < 300; n++) note(n);
    assert.equal(c.redriveExitLogged.size, 256);
    assert.equal(lines.length, 300);
    note(299);
    assert.equal(lines.length, 300, "a retained key does not re-emit");
    note(0);
    assert.equal(lines.length, 301, "an evicted key re-emits");
    assert.equal(c.redriveExitLogged.size, 256);
    // A live pass drops entries whose capture left the journal; the real record's entry survives.
    c.noteRedriveExit("live", rec, "executing");
    await issue3152LivePasses(f, f.coordinator, 1, () => true);
    assert.deepEqual([...c.redriveExitLogged.values()].map((e: { captureId: string }) => e.captureId), [rec.captureId]);
  } finally { await f.close(); }
});

it("issue3152 two guarded records sharing a run and generation each log at most once", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const pinned = await issue3152Frozen(f);
    const sibling = { ...pinned, captureId: "sibling-capture" } as RecoveryRecord;
    const file = path.join(f.root, "journal", pinned.runId, sibling.captureId + ".json");
    const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
    const { mac: _m, ...payload } = JSON.parse(await fs.readFile(path.join(f.root, "journal", pinned.runId, pinned.captureId + ".json"), "utf8"));
    const body = { ...payload, captureId: sibling.captureId };
    await fs.writeFile(file, JSON.stringify({ ...body, mac: createHmac("sha256", key).update(canonicalJson(body)).digest("hex") }));
    (f.coordinator as any).isExecuting = () => true;
    await issue3152LivePasses(f, f.coordinator, 4, () => true);
    const byCapture = new Map<string, number>();
    for (const l of lines) byCapture.set(l.capture_id, (byCapture.get(l.capture_id) ?? 0) + 1);
    assert.deepEqual([...byCapture.keys()].sort(), [pinned.captureId, sibling.captureId].sort());
    for (const [capture, count] of byCapture) assert.equal(count, 1, `capture ${capture} logged ${count} times`);
  } finally { await f.close(); }
});

it("issue3152 boot sweep reports a resumeInventory outcome through the restart sweep line", async () => {
  const f = await fixture();
  try {
    const rec = await issue3152Frozen(f);
    const sweeps: Array<Record<string, unknown>> = [];
    const info = f.log.info;
    f.log.info = (message, fields) => {
      if (message === "recovery restart sweep") sweeps.push(structuredClone(fields) as Record<string, unknown>);
      else info.call(f.log, message, fields);
    };
    const c = f.make();
    (c as any).resumeInventory = async () => ({ state: "needs_action", reason: "upload_transient" });
    await c.resumePending(undefined, [rec]);
    assert.deepEqual(sweeps, [{ run_id: rec.runId, generation: rec.generation, outcome: "needs_action", reason: "upload_transient" }]);
  } finally { await f.close(); }
});

it("issue3152 the in-lock liveStep re-check logs its exit once on the live path", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    // Not executing when the pass filters, executing by the time liveStep re-checks under the lock.
    const c = f.coordinator as any;
    const realStep = c.liveStep.bind(c);
    let inLock = false;
    c.liveStep = async (...args: unknown[]) => { inLock = true; try { return await realStep(...args); } finally { inLock = false; } };
    await issue3152LivePasses(f, c, 3, () => inLock);
    issue3152Assert(lines, 0, { path: "live", reason: "executing" }, rec);
  } finally { await f.close(); }
});

it("issue3152 a saved FINAL replay clears the logged exit so the same exit logs again", async () => {
  const f = await fixture();
  try {
    const lines = issue3152Lines(f);
    const rec = await issue3152Frozen(f);
    const saved = await issue3152SaveFinal(f, rec);
    const c = f.coordinator as any;
    c.isExecuting = () => true;
    for (let i = 0; i < 3; i++) await c.resumeInventory(saved, undefined, undefined, "live");
    assert.equal(lines.length, 1);
    // A pass that replays the saved FINAL (and fails again, keeping the saved request).
    c.isExecuting = () => false;
    f.state.finalError = new Error("FINAL rejected again");
    const finalsBefore = f.finals.length;
    await c.resumeInventory(saved, undefined, undefined, "live");
    assert.ok(f.finals.length > finalsBefore, "the pass replayed the saved FINAL");
    assert.equal(lines.length, 1, "the replay itself logs no exit");
    f.state.finalError = undefined;
    c.finalRetry.clear();
    c.isExecuting = () => true;
    for (let i = 0; i < 3; i++) await c.resumeInventory(saved, undefined, undefined, "live");
    assert.equal(lines.length, 2, "the same exit after a FINAL replay is a new transition");
    assert.deepEqual(lines[1], lines[0]);
  } finally { await f.close(); }
});

it("issue3152 live_pass_cap is not logged for dropped records that are not inventory-guarded", async () => {
  const f = await fixture();
  try {
    f.state.candidates = [];
    f.state.status = "completed";
    const lines = issue3152Lines(f);
    const a = await issue3152Frozen(f);
    const b = await f.coordinator.freezeInventory({ context: { ...f.context, runId: "run-2" }, currentSha: H, defaultBranch: "main" });
    assert.ok(b);
    // Legacy (unguarded) bundled records, served from memory: a journaled unguarded record cannot keep the guarded-only fields.
    const legacy = [a, b].map(r => ({ ...r, inventoryGuarded: false, coverageDigest: undefined, state: "bundled",
      bundlePath: "bundle", byteSize: 1, checksum: "c", chunkCount: 1 }) as RecoveryRecord);
    // Unguarded records that FAIL the live filter: one whose run is executing, one that is already uploaded.
    legacy.push({ ...legacy[0]!, runId: "run-exec", captureId: "cap-exec" } as RecoveryRecord);
    legacy.push({ ...legacy[0]!, captureId: "cap-uploaded", state: "uploaded" } as RecoveryRecord);
    const c = f.coordinator as any;
    c.liveMaxPerPass = 1;
    c.snapshotBootRecords = async () => legacy;
    let steps = 0;
    c.liveStep = async () => { steps++; return "ok"; };
    await issue3152LivePasses(f, c, 3, (runId?: string) => runId === "run-exec");
    assert.equal(steps, 3, "the cap admitted exactly one record per pass, so the other was dropped");
    assert.deepEqual(lines, []);
  } finally { await f.close(); }
});

for (const key of [undefined, "uzi/task/11111111-1111-4111-8111-111111111111"]) {
  it("task checkpoint held policy rejects an unbound or foreign key at freeze and journal reload: " + key, async () => {
    const runId = "22222222-2222-4222-8222-222222222222";
    const f = await fixture(true, os.tmpdir(), false, runId);
    try {
      f.context.kind = "task";
      for (const candidate of f.state.candidates) for (const context of candidate.contexts) context.kind = "task";
      const policy = { version: 1 as const, blocked: false, everKnown: false, flaggedCommits: [],
        ciGlobs: null, confirmedTip: H, checkpointKey: key, extraFloors: [] };
      const refused = await f.coordinator.freezeInventory({
        context: f.context, currentSha: H, defaultBranch: "main", heldPolicy: policy,
      });
      assert.ok(refused);
      assert.equal(refused.heldPolicy, undefined, "invalid confirmation cannot become a persisted scan floor");
      const authorized = { ...policy, checkpointKey: "uzi/task/22222222-2222-4222-8222-222222222222" };
      await patchAuthenticated(f, refused, { heldPolicy: authorized });
      assert.deepEqual((await f.make().inspect(runId))[0]?.heldPolicy, authorized,
        "the exact run key survives an authenticated journal reload without changing branch identity");
      await patchAuthenticated(f, refused, { heldPolicy: policy });
      assert.deepEqual(await f.make().inspect(runId), [],
        "a valid journal MAC cannot authorize another task key or an unbound confirmed tip");
    } finally { await f.close(); }
  });
}

// #3544: diagnostics describe existing refusals without changing custody decisions.
function issue3544Lines(f: Awaited<ReturnType<typeof fixture>>) {
  const lines: Array<Record<string, unknown>> = [];
  f.log.info = (message, fields) => {
    if (message === "recovery: inventory reconstruction") lines.push(structuredClone(fields!));
  };
  return lines;
}

for (const branch of ["source_ancestry_unproven", "root_context_uncovered"] as const) {
  it(`#3544 coverage refusal identifies ${branch}`, async () => {
    const f = await fixture(true);
    try {
      const lines = issue3544Lines(f);
      f.state.sourceRefused = true;
      const old = await f.freeze(); assert.ok(old);
      await f.capture(old);
      f.state.sourceRefused = false;
      if (branch === "source_ancestry_unproven") f.state.cloneHeads = [H2];
      else {
        f.state.candidates.push({ sha: H2, pinRef: "refs/owed/PRIVATE-CONTEXT", contexts: [f.context] });
        f.state.ancestors.add(H2);
      }
      await f.coordinator.resumePending(undefined, [(await f.coordinator.inspect("run-1"))[0]!]);
      assert.equal((await f.coordinator.inspect("run-1"))[0]?.reason, "inventory_snapshot_changed");
      assert.deepEqual(lines, [{ path: "boot", reason: branch, run_id: "run-1", generation: 7, capture_id: old.captureId }]);
      assert.equal(f.finals.length, 0);
      assert.equal(JSON.stringify(lines).includes("PRIVATE-CONTEXT"), false);
    } finally { await f.close(); }
  });
}

it("#3561 reconstruction replaces an invalidated match and reuses its eligible replacement", async () => {
  const f = await fixture(true);
  try {
    const lines = issue3544Lines(f);
    await f.coordinator.snapshotOwedInventory();
    const [old] = await f.coordinator.materializeBootInventory(); assert.ok(old);
    assert.equal(lines.at(-1)?.reason, "snapshot_created");
    await f.coordinator.materializeBootInventory();
    assert.equal(lines.at(-1)?.reason, "matching_snapshot_reused");
    const count = lines.length;
    await f.coordinator.materializeBootInventory();
    assert.equal(lines.length, count, "unchanged matching outcome is not logged every pass");
    f.state.sourceRefused = true;
    await f.capture(old);
    f.state.sourceRefused = false;
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/temporary", contexts: [f.context] });
    f.state.ancestors.add(H2);
    await f.coordinator.resumePending(undefined, [(await f.coordinator.inspect("run-1"))[0]!]);
    f.state.candidates.pop(); // synthetic characterization only; real-source test below accounts for pins
    const oldBytes = await fs.readFile(issue3561File(f, old));
    const [fresh] = await f.coordinator.materializeBootInventory();
    assert.ok(fresh);
    assert.notEqual(fresh.captureId, old.captureId, "a positively re-proven invalidated match needs a fresh identity");
    assert.equal(lines.at(-1)?.reason, "snapshot_created");
    assert.equal(fresh.reason, undefined);
    const [same] = await f.coordinator.materializeBootInventory();
    assert.equal(same?.captureId, fresh.captureId, "repeat reconstruction reuses the eligible replacement");
    assert.equal(lines.at(-1)?.reason, "matching_snapshot_reused");
    assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes);
    assert.equal(f.finals.length, 0);
    assert.equal(f.state.pinDeletes, 0);
  } finally { await f.close(); }
});

for (const mode of ["generation", "kind", "executing", "inventory_feature", "hold_unavailable", "ownership_unsupported", "provenance_unavailable", "inventory_not_inactive", "nonpreferred_context", "current_source_missing", "source_boundary_retained", "source_proof_unavailable"] as const) {
  it(`#3544 reconstruction refusal identifies ${mode}`, async () => {
    const f = await fixture(true);
    try {
      const lines = issue3544Lines(f);
      let context = f.context;
      if (mode === "generation") context = { ...context, generation: null } as unknown as PositiveOwedCandidateContext;
      if (mode === "kind") context = { ...context, kind: null } as unknown as PositiveOwedCandidateContext;
      if (mode === "executing") (f.coordinator as any).isExecuting = () => true;
      if (mode === "inventory_feature") f.state.feature = false;
      if (mode === "hold_unavailable") f.state.open = false;
      if (mode === "ownership_unsupported") delete (f.client as any).getRunOwnership;
      if (mode === "provenance_unavailable") {
        await fs.mkdir(path.join(f.root, "journal", "run-1"), { recursive: true });
        await fs.writeFile(path.join(f.root, "journal", "run-1", "untrusted.json"), '{"private":"PRIVATE-PROVENANCE"}');
      }
      if (mode === "inventory_not_inactive") f.state.status = "running";
      if (mode === "nonpreferred_context") { await f.freeze(); context = { ...context, branch: "other" }; }
      if (mode === "current_source_missing") f.state.candidates = [];
      if (mode === "source_boundary_retained") f.state.sourceRefused = true;
      if (mode === "source_proof_unavailable") f.state.sourceProofRefused = true;
      f.git.discoverOwedCandidates = async () => [{ context, candidates: structuredClone(f.state.candidates) }];
      await f.coordinator.snapshotOwedInventory();
      assert.deepEqual(await f.coordinator.materializeBootInventory(), []);
      assert.equal(lines.at(-1)?.reason, mode);
      const count = lines.length;
      await f.coordinator.materializeBootInventory();
      assert.equal(lines.length, count);
      assert.equal(f.finals.length, 0); assert.equal(f.state.pinDeletes, 0);
      assert.equal(JSON.stringify(lines).includes("PRIVATE-PROVENANCE"), false);
      for (const line of lines) assert.ok(Object.keys(line).every(k => ["path", "reason", "run_id", "generation", "capture_id"].includes(k)));
    } finally { await f.close(); }
  });
}

it("#3544 reconstruction diagnostics remain bounded and throwing logs do not alter snapshots", async () => {
  const f = await fixture();
  try {
    const lines = issue3544Lines(f);
    const c = f.coordinator as any;
    for (let n = 0; n < 300; n++) c.noteRedriveExit("boot", { runId: `run-${n}`, generation: 7, captureId: "" }, "current_source_missing", undefined, true);
    assert.equal((c.inventoryDiagnosticLogged ?? c.redriveExitLogged).size, 256);
    assert.equal(lines.length, 300);
    c.noteRedriveExit("boot", { runId: "run-299", generation: 7, captureId: "" }, "current_source_missing", undefined, true);
    assert.equal(lines.length, 300);
    f.log.info = () => { throw new Error("PRIVATE-LOGGER"); };
    await f.coordinator.snapshotOwedInventory();
    const [record] = await f.coordinator.materializeBootInventory();
    assert.ok(record);
    assert.equal(record.reason, undefined);
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

for (const publish of [false, true]) {
  it(`#3561 real GitCache heartbeat reconstruction after ${publish ? "confirmed publication restores the fingerprint" : "changed inventory stays owed"}`, async () => {
    const f = await fixture(true, os.tmpdir(), true);
    const env = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" };
    const git = (cwd: string, args: string[], input?: string) => execFileSync("git", ["-C", cwd, ...args],
      { env, input, encoding: "utf8", timeout: 10000 }).trim();
    try {
      const data = path.join(f.root, "real-data"), bare = path.join(data, "repos", "repo.git"), remote = path.join(f.root, "published.git");
      await fs.mkdir(path.dirname(bare), { recursive: true });
      for (const dir of [bare, remote]) execFileSync("git", ["init", "--bare", dir], { env, stdio: "pipe", timeout: 10000 });
      const tree = git(bare, ["mktree"], "");
      const commit = (message: string, parent?: string) => git(bare, ["hash-object", "-t", "commit", "-w", "--stdin"],
        `tree ${tree}\n${parent ? `parent ${parent}\n` : ""}author Fixture <fixture@example.com> 946684800 +0000\ncommitter Fixture <fixture@example.com> 946684800 +0000\n\n${message}\n`);
      const base = commit("base"), h = commit("original", base), h2 = commit("transient head", h);
      git(bare, ["update-ref", "refs/remotes/origin/main", base]);
      Object.assign(f.context, { barePath: bare, defaultIdentity: { ref: "refs/remotes/origin/main", sha: base } });
      const bind = (cache: GitCache) => Object.assign(f.git, {
        enumerateOwedCandidates: cache.enumerateOwedCandidates.bind(cache),
        discoverOwedCandidates: cache.discoverOwedCandidates.bind(cache),
        buildRecoveryCoverage: cache.buildRecoveryCoverage.bind(cache),
        readInventoryCloneHeads: cache.readInventoryCloneHeads.bind(cache),
        committedTrackingOwnership: cache.committedTrackingOwnership.bind(cache),
        ancestry: cache.ancestry.bind(cache),
        produceRecoveryBundle: cache.produceRecoveryBundle.bind(cache),
      });
      let cache = new GitCache(data, f.log, undefined, testGitCacheOptions());
      bind(cache);
      const earlier = { ...f.context, runId: "earlier-context", generation: 6, branch: "earlier" };
      assert.equal((await cache.updateTrackingRef(bare, earlier.branch, h, { context: earlier })).kind, "updated");
      assert.deepEqual((await cache.enumerateOwedCandidates(bare, earlier.runId)).map(r => r.sha), [h]);
      git(bare, ["push", remote, `${h}:refs/heads/published`]);
      const confirmed = git(bare, ["ls-remote", remote, "refs/heads/published"]).split(/\s+/)[0]!;
      assert.equal(confirmed, h);
      assert.equal((await cache.updateTrackingRef(bare, f.context.branch, h, { context: f.context, remotelyConfirmedSha: confirmed })).kind, "updated");
      assert.deepEqual(await cache.enumerateOwedCandidates(bare, "run-1"), []);
      f.state.status = "running";
      const old = await f.coordinator.freezeInventory({ context: f.context, currentSha: h, defaultBranch: "main", locallyQuiescent: true });
      assert.ok(old);
      f.state.sourceRefused = true;
      await f.capture(old);
      assert.equal(f.state.uploads, 1);
      // A running claim may rewrite and then restore H. GitCache must retain the displaced H2.
      assert.equal((await cache.updateTrackingRef(bare, f.context.branch, h2, { context: f.context, remotelyConfirmedSha: h })).kind, "updated");
      assert.equal((await cache.updateTrackingRef(bare, f.context.branch, h, { context: f.context, remotelyConfirmedSha: h })).kind, "updated");
      const owed = await cache.enumerateOwedCandidates(bare, "run-1");
      assert.deepEqual(owed.map(r => r.sha), [h2]);
      f.state.status = "cancelled"; f.state.sourceRefused = false;
      await f.coordinator.resumePending(undefined, [(await f.coordinator.inspect("run-1"))[0]!]);
      assert.equal((await f.coordinator.inspect("run-1"))[0]?.reason, "inventory_snapshot_changed");
      if (publish) {
        // Real independent publication and the existing positive-confirmation reconciler,
        // never a raw pin deletion or a fake enumeration omitting H2.
        git(bare, ["push", remote, `${h2}:refs/heads/published`]);
        const tip = git(bare, ["ls-remote", remote, "refs/heads/published"]).split(/\s+/)[0]!;
        assert.equal(tip, h2);
        await cache.reconcileOwedCandidates(bare, "run-1", tip);
        assert.deepEqual(await cache.enumerateOwedCandidates(bare, "run-1"), []);
        assert.equal(git(remote, ["cat-file", "-t", h2]), "commit", "the displaced source survives independent publication");
      }
      // A new cache and coordinator read the persisted Git metadata and authenticated journals.
      cache = new GitCache(data, f.log, undefined, testGitCacheOptions()); bind(cache);
      const restarted = f.make(true);
      const runner = new RunRunner(f.client as never, f.git as never,
        () => { throw new Error("unreached executor"); }, f.log, 20, "local-worker-fixture", { recovery: restarted });
      const lines = issue3544Lines(f);
      // The earlier context comes from real persisted owed metadata, not an injected listing.
      assert.deepEqual((await cache.enumerateOwedCandidates(bare, earlier.runId)).map(r => r.sha), [h]);
      const list = f.client.listRecoveryHolds.bind(f.client);
      (f.client as any).listRecoveryHolds = async (id: string) => id === "earlier-context" ? { run_id: id, holds: [] } : list(id);
      (restarted as any).liveMaxPerPass = 1;
      f.state.closeOnRelease = true;
      const oldBytes = await fs.readFile(issue3561File(f, old));
      let inspectedBeforeAck = false;
      f.state.beforeFinalAck = async () => {
        assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes, "historical refusal and signed bytes survive until settlement");
        inspectedBeforeAck = true;
      };
      const visits: Array<{ pass: number; reason: unknown }> = [];
      for (let pass = 0; pass < 4; pass++) {
        const from = lines.length;
        f.state.now += 3_600_000;
        await runner.resumeLiveRecoveries(f.state.now);
        visits.push(...lines.slice(from).map(l => ({ pass, reason: l.reason })));
      }
      // Settlement assertions precede diagnostics so the baseline red identifies liveness.
      assert.equal(f.finals.length, 1, "reconstruction must obtain one exact archive FINAL ACK");
      assert.equal(f.state.open, false, "the exact fixture hold must settle");
      const records = await restarted.inspect("run-1");
      const fresh = records.find(r => r.captureId !== old.captureId);
      assert.ok(fresh?.finalAcknowledged, "the eligible replacement receives the ACK");
      assert.equal(inspectedBeforeAck, true);
      assert.deepEqual(visits.slice(0, 2), [
        { pass: 0, reason: "hold_unavailable" },
        { pass: 1, reason: "snapshot_created" },
      ], "the earlier context rotates before the target, rather than starving it");
      assert.ok(lines.some(l => l.path === "live" && l.reason === "snapshot_created" && l.capture_id === fresh.captureId));
      assert.equal(f.state.pinDeletes, 0, "diagnostics never retire source records");
      assert.deepEqual((await cache.enumerateOwedCandidates(bare, earlier.runId)).map(r => r.sha), [h], "the sibling source remains protected");
    } finally { await f.close(); }
  });
}

it("#3544 reconstruction keeps the pending immutable FINAL identity instead of replacing it", async () => {
  const f = await fixture();
  try {
    const old = await f.freeze(); assert.ok(old);
    f.state.finalError = new Error("API unavailable");
    await f.capture(old);
    const saved = (await f.coordinator.inspect("run-1"))[0]!;
    assert.ok(saved.finalRequest);
    f.state.candidates.push({ sha: H2, pinRef: "refs/owed/new", contexts: [f.context] });
    f.state.ancestors.add(H2);
    const lines = issue3544Lines(f);
    await f.coordinator.snapshotOwedInventory();
    assert.deepEqual(await f.coordinator.materializeBootInventory(), []);
    assert.equal(lines.at(-1)?.reason, "pending_final");
    assert.equal(lines.at(-1)?.capture_id, old.captureId);
    assert.deepEqual((await f.coordinator.inspect("run-1"))[0]!.finalRequest, saved.finalRequest);
    assert.equal(f.state.uploads, 1);
    assert.equal(f.finals.length, 1);
  } finally { await f.close(); }
});

it("#3544 reconstruction retains a pending held-publication identity before freezing", async () => {
  const f = await v2FrozenFixture();
  try {
    f.state.finalError = new Error("FINAL unavailable");
    await f.operate();
    const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
    assert.equal(saved.finalRequest?.disposition.kind, "held_publication");
    const lines = issue3544Lines(f);
    await f.coordinator.snapshotOwedInventory();
    assert.deepEqual(await f.coordinator.materializeBootInventory(), []);
    assert.equal(lines.at(-1)?.reason, "pending_held_final");
    assert.deepEqual((await f.coordinator.inspect(f.context.runId))[0]!.finalRequest, saved.finalRequest);
    assert.equal(f.state.produced, 0);
  } finally { await f.close(); }
});

it("#3544 unchanged reconstruction refusals stay deduplicated across live passes without a capture", async () => {
  const f = await fixture();
  try {
    const lines = issue3544Lines(f);
    f.state.status = "running";
    await issue3152LivePasses(f, f.coordinator, 3);
    assert.deepEqual(lines, [{ path: "live", reason: "inventory_not_inactive", run_id: "run-1", generation: 7 }]);
    assert.equal(f.state.uploads, 0);
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

type Issue3561Fixture = Awaited<ReturnType<typeof fixture>>;
const issue3561File = (f: Issue3561Fixture, r: Pick<RecoveryRecord, "runId" | "captureId">) => path.join(f.root, "journal", r.runId, r.captureId + ".json");

// Represent independently persisted capture identities, then authenticate them through
// the production reader. No source inventory or release authority is fabricated here.
async function issue3561Sibling(f: Issue3561Fixture, record: RecoveryRecord, patch: Partial<RecoveryRecord> = {}) {
  const { mac: _mac, ...payload } = JSON.parse(await fs.readFile(issue3561File(f, record), "utf8"));
  const body = { ...payload, captureId: randomUUID(), ...patch };
  const key = createHmac("sha256", "local-worker-fixture").update("uzi-recovery-journal-v1").digest();
  await fs.writeFile(issue3561File(f, body), JSON.stringify({ ...body, mac: createHmac("sha256", key).update(canonicalJson(body)).digest("hex") }));
  const read = (await f.coordinator.inspect(body.runId)).find(r => r.captureId === body.captureId);
  assert.ok(read, "sibling fixture must pass the real MAC and shape reader");
  return read;
}

async function issue3561Invalidated(f: Issue3561Fixture) {
  f.state.sourceRefused = true;
  const old = await f.freeze(); assert.ok(old);
  await f.capture(old);
  await patchAuthenticated(f, old, { reason: "inventory_snapshot_changed" });
  f.state.sourceRefused = false;
  return (await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === old.captureId)!;
}

for (const proof of ["unproven", "unavailable"] as const) {
  it(`#3561 ${proof} ancestry retains the invalidated match without stamping signed bytes`, async () => {
    const f = await fixture(true);
    try {
      const old = await issue3561Invalidated(f), before = await fs.readFile(issue3561File(f, old));
      if (proof === "unproven") f.state.cloneHeads = [H2]; else f.state.cloneReadable = false;
      let writes = 0;
      const c = f.coordinator as any;
      const write = c.writeExistingRecord.bind(c);
      c.writeExistingRecord = (...args: any[]) => {
        if (args[0].captureId === old.captureId) { writes++; throw new Error("ancestry selection attempted a journal write"); }
        return write(...args);
      };
      const same = await f.freeze();
      assert.equal(same?.captureId, old.captureId);
      assert.deepEqual(await fs.readFile(issue3561File(f, old)), before);
      assert.equal(writes, 0); assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1);
    } finally { await f.close(); }
  });
}

for (const blocked of ["clone", "earlier journal"] as const) {
  it(`#3561 stable uncovered ${blocked} creates no new records bundles uploads or FINALs across restart`, async () => {
    const f = await fixture(true);
    try {
      const old = await issue3561Invalidated(f);
      if (blocked === "clone") f.state.cloneHeads = [H2];
      else {
        const holds = f.client.listRecoveryHolds.bind(f.client);
        f.client.listRecoveryHolds = async (...args: Parameters<typeof holds>) => {
          const view = await holds(...args);
          return { ...view, holds: [...view.holds, { hold_id: "hold-6", generation: 6, inventory_guarded: true, has_available_capture: false }] };
        };
        assert.ok(await f.coordinator.pin({ runId: "run-1", generation: 6, kind: "issue", branch: "earlier", sourceSha: H2, inventoryGuarded: true }),
          "the exact earlier hold must permit a real authenticated source journal");
      }
      const before = await fs.readFile(issue3561File(f, old));
      const count = (await f.coordinator.inspect("run-1")).length;
      let c = f.coordinator;
      for (let pass = 0; pass < 6; pass++) {
        if (pass === 3) c = f.make(true);
        f.state.now += 3_600_000;
        await c.resumeLive({ isExecuting: () => false, authenticatedAtMs: f.state.now });
        assert.equal((await c.inspect("run-1")).length, count, `pass ${pass}: no replacement under unchanged incomplete coverage`);
        assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1); assert.equal(f.reserves(), 1); assert.equal(f.finals.length, 0);
        assert.equal(f.state.open, true); assert.equal(f.state.pinDeletes, 0);
        assert.deepEqual(await fs.readFile(issue3561File(f, old)), before);
      }
    } finally { await f.close(); }
  });
}

for (const excluded of ["unauthenticated", "producer", "unknown origin", "not invalidated", "quiescence breach", "saved FINAL", "FINAL ACK", "completion receipt"] as const) {
  it(`#3561 replacement eligibility excludes ${excluded}`, async () => {
    const runId = "11111111-1111-4111-8111-111111111111";
    const f = await fixture(true, os.tmpdir(), false, runId);
    try {
      let old = await f.freeze(); assert.ok(old);
      if (excluded === "saved FINAL" || excluded === "FINAL ACK") {
        old = await issue3152SaveFinal(f, old);
      }
      await patchAuthenticated(f, old, { reason: excluded === "not invalidated" ? undefined : excluded === "quiescence breach" ? "inventory_quiescence_breach" : "inventory_snapshot_changed",
        ...(excluded === "FINAL ACK" ? { finalAcknowledged: true } : {}) });
      if (excluded === "completion receipt") {
        const receipt = JSON.parse(await fs.readFile(new URL("../../fixtures/completed-publication/state-ack.json", import.meta.url), "utf8")).ack.completed_publication_receipt;
        await patchAuthenticated(f, old, { completionReceipt: { ...receipt, run_id: runId, generation: 7, branch: f.context.branch, final_head: H, observed_branch_head: H } });
      }
      if (excluded === "producer" || excluded === "unknown origin") {
        const next = await issue3561Sibling(f, old, { captureId: excluded === "producer" ? "maintenance-v1-00000000-0000-4000-8000-000000000001" : "maintenance-invalid" });
        await fs.unlink(issue3561File(f, old)); old = next;
      }
      if (excluded === "unauthenticated") {
        const file = issue3561File(f, old), raw = JSON.parse(await fs.readFile(file, "utf8"));
        await fs.writeFile(file, JSON.stringify({ ...raw, mac: "0".repeat(64) }));
      }
      const before = await fs.readFile(issue3561File(f, old));
      const counts = [f.state.produced, f.state.uploads, f.reserves(), f.finals.length];
      const same = excluded === "producer"
        ? await (f.coordinator as any).producerPermit.run({ captureIds: new Set([old.captureId]), live: () => true }, () => f.freeze())
        : await f.freeze();
      if (excluded === "unauthenticated" || excluded === "unknown origin") assert.equal(same, undefined);
      else assert.equal(same?.captureId, old.captureId);
      assert.deepEqual(await fs.readFile(issue3561File(f, old)), before);
      assert.deepEqual([f.state.produced, f.state.uploads, f.reserves(), f.finals.length], counts);
    } finally { await f.close(); }
  });
}

for (const order of ["invalidated first", "eligible first"] as const) {
  it(`#3561 mixed records preserve eligible precedence and pending FINAL veto: ${order}`, async () => {
    const f = await fixture(true);
    try {
      const old = await issue3561Invalidated(f);
      const eligible = await issue3561Sibling(f, old, { reason: undefined, state: "pinned", bundlePath: undefined, byteSize: undefined, checksum: undefined, serverCaptureId: undefined });
      const pending = await f.coordinator.freezeInventory({ context: f.context, currentSha: H2, originalSourceSha: H2, defaultBranch: "main" }); assert.ok(pending);
      f.state.ancestors.add(H2);
      const saved = await issue3152SaveFinal(f, pending);
      const savedBytes = await fs.readFile(issue3561File(f, saved));
      const c = f.coordinator as any, read = c.newReconstructionRecords.bind(c);
      c.newReconstructionRecords = async (...args: any[]) => {
        const rows: RecoveryRecord[] | undefined = await read(...args);
        if (!rows) return rows;
        const ids = order === "invalidated first" ? [old.captureId, eligible.captureId, saved.captureId] : [eligible.captureId, old.captureId, saved.captureId];
        return [...rows].sort((a, b) => ids.indexOf(a.captureId) - ids.indexOf(b.captureId));
      };
      const count = (await f.coordinator.inspect("run-1")).length;
      const costs = [f.state.produced, f.state.uploads, f.reserves(), f.finals.length];
      assert.equal((await f.freeze())?.captureId, eligible.captureId, "existing eligible match precedes invalidated candidates and the allocation veto");
      assert.deepEqual([f.state.produced, f.state.uploads, f.reserves(), f.finals.length], costs);
      await fs.unlink(issue3561File(f, eligible));
      assert.equal(await f.freeze(), undefined, "a distinct pending FINAL vetoes fresh allocation when no eligible match remains");
      assert.equal((await f.coordinator.inspect("run-1")).length, count - 1);
      assert.deepEqual(await fs.readFile(issue3561File(f, saved)), savedBytes);
      assert.deepEqual([f.state.produced, f.state.uploads, f.reserves(), f.finals.length], costs);
    } finally { await f.close(); }
  });
}

it("#3561 stale uploaded archive cannot mint a twin FINAL after fresh reconstruction", async () => {
  const f = await fixture(true, os.tmpdir(), true);
  try {
    const old = await issue3561Invalidated(f);
    const fresh = await issue3561Sibling(f, old, { reason: undefined, state: "pinned", bundlePath: undefined, byteSize: undefined, checksum: undefined, serverCaptureId: undefined });
    f.state.sourceRefused = true; await f.capture(fresh); f.state.sourceRefused = false;
    const ready = (await f.coordinator.inspect("run-1")).find(r => r.captureId === fresh.captureId)!;
    assert.notEqual(ready.serverCaptureId, old.serverCaptureId);
    const oldBytes = await fs.readFile(issue3561File(f, old)), bundle = await fs.readFile(old.bundlePath!);
    await (f.coordinator as any).finalizeInventory(old);
    assert.equal(f.finals.length, 0, "an invalidated old reference must not mint the twin archive FINAL");
    assert.equal(f.state.open, true);
    assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes);
    assert.deepEqual(await fs.readFile(old.bundlePath!), bundle);
    await (f.coordinator as any).finalizeInventory(ready);
    assert.equal(f.finals.length, 1);
    assert.equal(f.state.open, false);
    assert.equal((await f.coordinator.inspect("run-1")).find(r => r.captureId === ready.captureId)?.finalAcknowledged, true);
  } finally { await f.close(); }
});

for (const kind of ["saved FINAL", "FINAL ACK", "completion receipt", "non-invalidated"] as const) {
  it(`#3561 archive mint guard preserves ${kind} handling`, async () => {
    const f = await fixture(true, os.tmpdir(), false, "11111111-1111-4111-8111-111111111111");
    try {
      f.state.sourceRefused = true; const r = await f.freeze(); assert.ok(r); await f.capture(r); f.state.sourceRefused = false;
      let record = (await f.coordinator.inspect(f.context.runId))[0]!;
      if (kind !== "non-invalidated") {
        record = await issue3152SaveFinal(f, record);
        await patchAuthenticated(f, record, { reason: "inventory_snapshot_changed", ...(kind === "FINAL ACK" || kind === "completion receipt" ? { finalAcknowledged: true } : {}) });
        record = (await f.coordinator.inspect(f.context.runId))[0]!;
      }
      if (kind === "completion receipt") {
        const receipt = JSON.parse(await fs.readFile(new URL("../../fixtures/completed-publication/state-ack.json", import.meta.url), "utf8")).ack.completed_publication_receipt;
        await patchAuthenticated(f, record, { completionReceipt: { ...receipt, run_id: f.context.runId, generation: 7, branch: f.context.branch, final_head: H, observed_branch_head: H } });
        record = (await f.coordinator.inspect(f.context.runId))[0]!;
      }
      const before = f.finals.length, request = structuredClone(record.finalRequest);
      await (f.coordinator as any).finalizeInventory(record);
      assert.equal(f.finals.length, before + (kind === "FINAL ACK" || kind === "completion receipt" ? 0 : 1));
      if (request) assert.deepEqual((await f.coordinator.inspect(f.context.runId))[0]?.finalRequest, request);
    } finally { await f.close(); }
  });
}

it("#3561 generation cycle serializes concurrent replacement before source reads", async () => {
  const f = await fixture(true);
  let release!: () => void;
  let first: Promise<RecoveryRecord | undefined> | undefined, second: Promise<RecoveryRecord | undefined> | undefined;
  try {
    const old = await issue3561Invalidated(f);
    let entered!: () => void;
    const ready = new Promise<void>(resolve => { entered = resolve; });
    const gate = new Promise<void>(resolve => { release = resolve; });
    const enumerate = f.git.enumerateOwedCandidates.bind(f.git);
    let reads = 0;
    f.git.enumerateOwedCandidates = async (...args: Parameters<typeof enumerate>) => {
      if (++reads === 1) { entered(); await gate; }
      return enumerate(...args);
    };
    const c = f.coordinator as any, cycleKey = c.cycleKey.bind(c);
    const reconstruction = c.newReconstructionRecords.bind(c);
    let attempts = 0;
    c.newReconstructionRecords = (...args: any[]) => { attempts++; return reconstruction(...args); };
    let keyReads = 0, secondAtCycle!: () => void;
    const queued = new Promise<void>(resolve => { secondAtCycle = resolve; });
    c.cycleKey = async (...args: any[]) => {
      const key = await cycleKey(...args);
      if (++keyReads === 2) secondAtCycle();
      return key;
    };
    first = f.freeze(); await ready;
    second = f.freeze(); await queued;
    await new Promise<void>(resolve => setImmediate(resolve));
    assert.equal(attempts, 1, "second attempt cannot enter reconstruction before the held generation cycle");
    assert.equal(reads, 1, "second attempt cannot overtake the held generation cycle");
    release();
    const [a, b] = await Promise.all([first, second]);
    assert.ok(a && b);
    assert.notEqual(a.captureId, old.captureId, "healthy replacement obtains a fresh identity");
    assert.equal(a.captureId, b.captureId);
    assert.equal((await f.coordinator.inspect("run-1")).length, 2);
  } finally { release?.(); await Promise.allSettled([first, second]); await f.close(); }
});

it("#3561 journal ownership prevents replacement writes until its holder releases", async () => {
  const f = await fixture(true);
  let release!: () => void;
  let held: Promise<void> | undefined, replacing: Promise<RecoveryRecord | undefined> | undefined;
  try {
    const old = await issue3561Invalidated(f), c = f.coordinator as any;
    let entered!: () => void, built!: () => void;
    const ready = new Promise<void>(resolve => { entered = resolve; });
    const gate = new Promise<void>(resolve => { release = resolve; });
    const coverageReady = new Promise<void>(resolve => { built = resolve; });
    held = c.withJournalLock("run-1", async () => { entered(); await gate; }); await ready;
    const coverage = f.git.buildRecoveryCoverage.bind(f.git);
    f.git.buildRecoveryCoverage = async (...args: Parameters<typeof coverage>) => { const value = await coverage(...args); built(); return value; };
    let writes = 0;
    const write = c.writeRecordUnlocked.bind(c);
    c.writeRecordUnlocked = async (...args: any[]) => { writes++; return write(...args); };
    const lock = c.withJournalLock.bind(c);
    let selectionEntered = false, selectionAtLock!: () => void;
    const queued = new Promise<void>(resolve => { selectionAtLock = resolve; });
    c.withJournalLock = (run: string, action: () => Promise<unknown>, ...rest: unknown[]) => {
      const waiting = lock(run, async () => { selectionEntered = true; return action(); }, ...rest);
      selectionAtLock();
      return waiting;
    };
    replacing = f.freeze(); await coverageReady; await queued;
    await new Promise<void>(resolve => setImmediate(resolve));
    assert.equal(selectionEntered, false, "journal waiter cannot enter selection before the current holder");
    assert.equal(writes, 0, "journal waiter cannot write before the current holder");
    release(); await held;
    const fresh = await replacing;
    assert.ok(fresh);
    assert.notEqual(fresh.captureId, old.captureId);
    assert.equal(writes, 1);
  } finally { release?.(); await Promise.allSettled([held, replacing]); await f.close(); }
});

// These route tests simulate upstream transport/quiescence facts, but execute both
// production callers, the real freezeInventory, and the real downstream capture.
async function issue3561RunnerCase(route: "terminal settlement" | "retained capture", proof: "verified" | "unproven", staleReference = false) {
  const f = await fixture(true);
  const budget = new MaintenanceBudget(60_000, () => 0);
  try {
    f.context.branch = "agent/issue-3561";
    for (const candidate of f.state.candidates) candidate.contexts = [f.context];
    const old = await issue3561Invalidated(f), oldBytes = await fs.readFile(issue3561File(f, old));
    if (proof === "unproven") f.state.cloneHeads = [H2];
    const signal = new AbortController().signal;
    const downstream: string[] = [], captureIds: string[] = [], closureMints: unknown[] = [], budgets: Array<MaintenanceBudget | undefined> = [];
    let staleMinted = 0, staleFresh: RecoveryRecord | undefined, routeError: unknown;
    Object.assign(f.client, { hasHeldPublicationV2: () => false });
    Object.assign(f.git, {
      retainCurrentOwedCandidate: async () => ({ kind: "updated", candidateSha: H, retainedShas: [] }),
      refusalReleaseGate: async () => ({ kind: "none" }),
      withRecoveryOperation: async (_signal: AbortSignal, _deadline: number, action: (signal: AbortSignal) => Promise<unknown>, inherited?: MaintenanceBudget) =>
        inherited ? MaintenanceBudget.run(inherited, () => action(inherited.signal)) : action(signal),
      reserveRecoveryIteration: async () => ({ attempts: 1, deadline: Date.now() + 60_000, backoffMs: 0, claimGeneration: 7 }),
      ensureClone: async () => f.context.barePath,
      revParse: async () => H,
    });
    const runner = new RunRunner(f.client as never, f.git as never, () => { throw new Error("no model in route test"); },
      f.log, 20, "local-worker-fixture", { recovery: f.coordinator });
    const r = runner as any;
    const flight: any = {
      iterationParkState: "none" as const,
      runId: f.context.runId, claimGeneration: 7, runKind: "issue", inventoryGuarded: true,
      barePath: f.context.barePath, branch: f.context.branch, worktreePath: path.join(f.root, "kept-clone"),
      owedContext: Promise.resolve(f.context), owedAnnounced: { heads: new Set(), archived: new Set() },
      inventoryArchiveNotices: new Set(), ciConfigGuardGlobs: [], publishedRealTips: [],
      runLog: f.log, executor: { sandboxesCommands: false }, cancel: new AbortController(),
      cancellationBudget: budget, preserveRecoveryClone: true, preserveSession: true,
      steering: Object.assign(new SteeringChannel({} as WorkerClient, f.context.runId, 1, nullLogger(), new AbortController()), {
        lifecycleSignal: () => signal, terminalLifecycleSignal: () => signal, claimFence: () => undefined,
        isCancelled: () => false, pendingCredentialSwitch: () => undefined }),
      batcher: { emit() {} },
    };
    await fs.mkdir(flight.worktreePath); await fs.writeFile(path.join(flight.worktreePath, "source.txt"), "kept source");
    const claim: any = { run_id: f.context.runId, kind: "issue", claim_generation: 7, issue_iid: 3561, inventory_guarded: true,
      repo: { id: "00000000-0000-4000-8000-000000000008", default_branch: "main", clone_url: "https://fixture.invalid/repo" }, secrets: {} };
    // Observe actual downstream arguments; do not substitute a freeze result.
    const captureFrozen = r.captureFrozenInventory.bind(r);
    r.captureFrozenInventory = async (...args: any[]) => { downstream.push(args[2].captureId); return captureFrozen(...args); };
    const freeze = f.coordinator.freezeInventory.bind(f.coordinator);
    Object.assign(f.coordinator, { freezeInventory: async (...args: Parameters<typeof freeze>) => {
      budgets.push(MaintenanceBudget.current()); return freeze(...args);
    } });
    const capture = f.coordinator.captureAndUpload.bind(f.coordinator);
    const stop = new CredentialSwitchSignal();
    Object.assign(f.coordinator, { captureAndUpload: async (...args: Parameters<typeof capture>) => {
      captureIds.push(args[0].record.captureId);
      closureMints.push(args[0].closureMint);
      assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes, "freeze selection must not stamp or clear the old record");
      let value: Awaited<ReturnType<typeof capture>> | undefined;
      try {
        if (staleReference) {
          f.state.status = "failed";
          // Freeze returned the retained old identity. Before its actual capture
          // starts, another eligible capture exists; this caller still holds old.
          f.state.cloneHeads = [];
          const fresh = await issue3561Sibling(f, old, { reason: undefined, state: "pinned", bundlePath: undefined,
            byteSize: undefined, checksum: undefined, serverCaptureId: undefined });
          const c = f.coordinator as any, read = c.newReconstructionRecords.bind(c);
          c.newReconstructionRecords = async (...values: any[]) => {
            const rows: RecoveryRecord[] | undefined = await read(...values);
            return rows && [...rows].sort((a, b) => Number(b.captureId === fresh.captureId) - Number(a.captureId === fresh.captureId));
          };
          assert.equal((await f.freeze())?.captureId, fresh.captureId, "independent eligible reconstruction works on the unmodified baseline too");
          f.state.sourceRefused = true;
          await capture({ record: fresh, barePath: f.context.barePath, defaultBranch: "main" });
          f.state.sourceRefused = false;
          staleFresh = (await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === fresh.captureId)!;
        }
        // The running retained source may become terminal between its last check and capture.
        f.state.status = "failed";
        const before = f.finals.length;
        value = await capture(...args);
        if (staleReference) {
          staleMinted = f.finals.length - before;
          if (staleMinted === 0) {
            assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes);
            f.state.closeOnRelease = true;
            await (f.coordinator as any).finalizeInventory(staleFresh!);
          }
        }
      } catch (error) {
        routeError = error;
        if (route !== "retained capture") throw error;
      }
      if (route === "retained capture") throw stop; // stop before unrelated successor/model work
      return value!;
    } });
    if (route === "terminal settlement") {
      await r.settleGuardedInventory(claim, flight, H, undefined, undefined, true);
    } else {
      f.state.status = "running";
      r.runFreeCapture = async (_claim: unknown, _flight: unknown, _deadline: number, _signal: AbortSignal, action: (held: unknown) => Promise<unknown>) =>
        ({ kind: "observed_empty", value: await action({ signal }) });
      r.assertHeldFreeCapture = () => {};
      r.quiesceRun = async () => ({ blocked: false });
      r.preflightDataVolume = async () => {};
      r.checkWorkerResidueBeforeFetch = async () => {};
      r.captureRecoveryRestorePoint = async () => ({ verified: true, published: false });
      await assert.rejects(MaintenanceBudget.run(budget, () => r.recoverRetainedClaim(claim, flight, "issue-3561",
        { runId: f.context.runId, clonePath: flight.worktreePath, attemptId: "predecessor" })), error => error === stop);
    }
    assert.equal(routeError, undefined, "downstream setup and actual capture must succeed before the controlled stop");
    assert.equal(captureIds.length, 1, "the actual route must reach downstream archive capture");
    // #3727 M3: the retained-claim caller passes its restricted grant; the terminal-settlement caller (captureFrozenInventory) denies.
    assert.deepEqual(closureMints, [route === "retained capture" ? "retained_claim" : "deny"]);
    if (staleReference) assert.equal(staleMinted, 0, "runner stale old reference must not mint a twin archive FINAL");
    if (route === "terminal settlement") assert.deepEqual(downstream, captureIds);
    if (proof === "verified") assert.notEqual(captureIds[0], old.captureId, "runner must drive the eligible fresh identity");
    else assert.equal(captureIds[0], old.captureId, "unproven ancestry keeps the retained identity");
    assert.ok(budgets.length > 0); assert.ok(budgets.every(b => b === budget));
    assert.equal(flight.cancellationBudget, budget, "new ancestry work does not renew the existing allowance");
    assert.equal(flight.preserveRecoveryClone, true);
    assert.equal(await fs.readFile(path.join(flight.worktreePath, "source.txt"), "utf8"), "kept source");
    // Existing finalization may persist its refusal again on the retained path.
    // The no-write selection assertion above precedes that downstream operation.
    if (proof === "verified" || staleReference) assert.deepEqual(await fs.readFile(issue3561File(f, old)), oldBytes);
    else {
      assert.equal((await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === old.captureId)?.reason, "inventory_snapshot_changed");
      assert.equal(f.finals.length, 0); assert.equal(f.state.uploads, 1);
    }
    if (staleReference) {
      assert.equal(f.finals.length, 1);
      assert.equal(f.state.open, false);
      assert.equal((await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === staleFresh?.captureId)?.finalAcknowledged, true);
    }
  } finally { budget.dispose(); await f.close(); }
}

for (const route of ["terminal settlement", "retained capture"] as const) {
  for (const proof of ["verified", "unproven"] as const) {
    it(`#3561 runner ${route} passes the ${proof === "verified" ? "fresh" : "retained"} identity from real freeze to downstream capture`,
      () => issue3561RunnerCase(route, proof));
  }
  it(`#3561 runner ${route} blocks a stale archive mint while the fresh capture settles`,
    () => issue3561RunnerCase(route, "unproven", true));
}


// #3614: actual queue/capture paths, with interface facts and an event-driven clock.
function issue3614Gate() {
  let resolve!: () => void;
  const promise = new Promise<void>(r => { resolve = r; });
  return { promise, resolve };
}

for (const setup of ["materialization-first", "saved-only compatibility"] as const) {
  it(`#3614 heartbeat queue settles within 120s after ${setup} boot invalidation`, async () => {
    const f = await fixture(true, os.tmpdir(), true);
    let peerGate: ReturnType<typeof issue3614Gate> | undefined;
    let pending: Promise<void> | undefined;
    try {
      f.state.sourceRefused = true;
      const old = await f.freeze(); assert.ok(old); await f.capture(old);
      f.state.sourceRefused = false;
      let executing = true;
      const timing = buildRecoveryLiveTiming("stub", f.log, { UZI_E2E_RECOVERY_FAST_REDRIVE: "1" });
      assert.deepEqual(timing, { liveBackoffBaseMs: 1000, liveBackoffCapMs: 5000 });
      const c = f.make(true, undefined, undefined, undefined, { ...timing, liveMaxPerPass: 4, isExecuting: () => executing });
      const contexts = [f.context, ...Array.from({ length: 51 }, (_, i) => ({ ...f.context, runId: `z3614-${String(i).padStart(3, "0")}` }))];
      const calls: Array<{ run: string; at: number }> = [];
      const holds = f.client.listRecoveryHolds.bind(f.client);
      Object.assign(f.client, { listRecoveryHolds: async (run: string) => {
        calls.push({ run, at: f.state.now });
        if (run === f.context.runId || run === "peer3614") return { ...await holds(run), run_id: run };
        return { run_id: run, holds: [] };
      } });
      const enumerate = f.git.enumerateOwedCandidates.bind(f.git);
      Object.assign(f.git, {
        enumerateOwedCandidates: async (_bare: string, run: string) => run === "peer3614" ? [] : enumerate(),
        discoverOwedCandidates: async () => contexts.map(context => ({ context, candidates: context === f.context ? structuredClone(f.state.candidates) : [] })),
      });
      const lines = issue3544Lines(f);
      const changeRoots = () => {
        executing = false;
        f.state.ancestors.add(H2);
        f.state.candidates.push({ sha: H2, pinRef: "refs/owed/late3614", contexts: [f.context] });
      };
      const materialize = c.materializeBootInventory.bind(c);
      let boot = true;
      Object.assign(c, { materializeBootInventory: async (...args: Parameters<typeof materialize>) => {
        const value = await materialize(...args);
        if (boot && setup === "materialization-first") changeRoots();
        return value;
      } });
      await c.snapshotOwedInventory();
      assert.equal((c as any).bootOwed.length, 52, "real discovery supplies all retained contexts");
      await c.resumePending(undefined, await c.snapshotBootRecords(), true);
      boot = false;
      if (setup === "saved-only compatibility") {
        changeRoots();
        await c.resumePending(undefined, await c.snapshotBootRecords(), false);
      }
      const queue = (c as any).bootOwed as Array<{ context: PositiveOwedCandidateContext }>;
      assert.equal(queue.length, 52);
      assert.equal(queue.findIndex(e => canonicalJson(e.context) === canonicalJson(f.context)), 48, "boot rotated target behind exactly 48 contexts");
      assert.ok(lines.some(l => l.reason === "root_context_uncovered" && l.capture_id === old.captureId), "actual boot FINAL coverage must invalidate the old archive");
      const invalid = (await c.inspect(f.context.runId)).find(r => r.captureId === old.captureId)!;
      assert.equal(invalid.reason, "inventory_snapshot_changed");
      const before = await fs.readFile(issue3561File(f, invalid));

      // An independent saved FINAL supplies real owned I/O in every live pass.
      // Its retry is deliberately unresolved, so a covering target must bypass
      // the discovery backlog rather than benefit from an empty instantaneous pass.
      const peerContext = { ...f.context, runId: "peer3614", branch: "peer3614" };
      const peer = await c.freezeInventory({ context: peerContext, currentSha: H, defaultBranch: "main", locallyQuiescent: true });
      assert.ok(peer);
      f.state.finalError = new Error("save independent peer FINAL");
      await c.captureAndUpload({ record: peer, barePath: f.context.barePath, defaultBranch: "main" });
      f.state.finalError = undefined;
      assert.ok((await c.inspect("peer3614"))[0]?.finalRequest);
      const release = f.client.releaseRecoveryCustody.bind(f.client);
      let peerWaits = 0, peerEntered = issue3614Gate();
      Object.assign(f.client, { releaseRecoveryCustody: async (...args: Parameters<typeof release>) => {
        if (args[0] !== "peer3614") return release(...args);
        peerWaits++;
        peerGate = issue3614Gate();
        peerEntered.resolve();
        await peerGate.promise;
        throw new Error("independent peer transport remains unavailable");
      } });
      f.state.closeOnRelease = true;
      let checkedBeforeAck = false;
      f.state.beforeFinalAck = async () => {
        assert.deepEqual(await fs.readFile(issue3561File(f, invalid)), before, "old signed refusal remains protected until settlement");
        checkedBeforeAck = true;
      };
      const runner = new RunRunner(f.client as never, f.git as never, () => { throw new Error("no model in queue regression"); },
        f.log, 20, "local-worker-fixture", { recovery: c });
      const start = f.state.now;
      const initialCalls = calls.length;
      const starts: number[] = [];
      const live = c.resumeLive.bind(c);
      Object.assign(c, { resumeLive: async (...args: Parameters<typeof live>) => {
        if ((c as any).passes.size === 0 && f.state.now >= (c as any).nextPassAt) starts.push(f.state.now - start);
        return live(...args);
      } });
      for (let elapsed = 5000; elapsed <= 120000; elapsed += 5000) {
        f.state.now = start + elapsed;
        peerEntered = issue3614Gate();
        pending = runner.resumeLiveRecoveries(f.state.now);
        await Promise.race([pending, peerEntered.promise]);
        if (peerGate) {
          const held = peerGate;
          const callCount = calls.length;
          for (let tick = 0; tick < 2; tick++) {
            elapsed += 5000;
            f.state.now = start + elapsed;
            await runner.resumeLiveRecoveries(f.state.now);
            assert.equal(calls.length, callCount, "heartbeat while pass is owned cannot start another discovery");
          }
          held.resolve();
          peerGate = undefined;
        }
        await pending;
        if (f.finals.some(row => row[0] === f.context.runId)) break;
      }
      const targetCalls = calls.slice(initialCalls).filter(e => e.run === f.context.runId);
      assert.ok(peerWaits >= 1, "controlled I/O is exercised by actual retained-peer processing");
      assert.ok(starts.every((at, i) => i === 0 || at - starts[i - 1]! === 15000), "completed-pass starts model the observed 15-second cadence");
      assert.ok(targetCalls.length > 0, "target reconstruction must be revisited by 120 seconds");
      assert.equal(f.finals.filter(row => row[0] === f.context.runId).length, 1, "target requires one exact covering FINAL ACK by 120 seconds");
      assert.equal(f.state.open, false);
      assert.equal(checkedBeforeAck, true);
      assert.equal(starts.length, 1, "priority must settle the ready target in the first live pass; the single interval is explicit");
      assert.equal(f.state.now - start, 15000, "the settling pass includes the controlled ten-second I/O and heartbeat tick");
      assert.ok((await c.inspect(f.context.runId)).some(r => r.captureId !== invalid.captureId && r.finalAcknowledged));
    } finally { peerGate?.resolve(); await pending; await f.close(); }
  });
}

type Issue3614Row = { context: PositiveOwedCandidateContext; record?: RecoveryRecord };
async function issue3614Queue(priorityCount = 1, normalCount = 40, cap = 4) {
  const f = await fixture(true);
  const seed = await issue3561Invalidated(f);
  const normal: Issue3614Row[] = Array.from({ length: normalCount }, (_, i) => ({ context: { ...f.context, runId: `cold3614-${String(i).padStart(3, "0")}` } }));
  const priority: Issue3614Row[] = [];
  for (let i = 0; i < priorityCount; i++) {
    const context = { ...f.context, runId: `11111111-1111-4111-8111-${String(i + 1).padStart(12, "0")}` };
    await fs.mkdir(path.join(f.root, "journal", context.runId));
    const record = await issue3561Sibling(f, seed, { runId: context.runId, coverageContext: context,
      originalRoots: seed.originalRoots!.map(root => ({ ...root, contexts: root.contexts.map(ctx => ({ ...ctx, runId: context.runId })) })) });
    priority.push({ context, record });
  }
  const rows = [...normal, ...priority];
  const holds = f.client.listRecoveryHolds.bind(f.client);
  let inMaterialize = false;
  let passCalls: string[] = [];
  const batches: string[][] = [], requests: number[] = [];
  Object.assign(f.client, { listRecoveryHolds: async (run: string) => {
    if (inMaterialize) passCalls.push(run);
    return { ...await holds(run), holds: rows.some(r => r.record && r.context.runId === run) ? (await holds(run)).holds : [] };
  } });
  const mappedCandidates = (runId: string) => structuredClone(f.state.candidates).map(root => ({ ...root,
    contexts: root.contexts.map(ctx => ({ ...ctx, runId })) }));
  Object.assign(f.git, {
    enumerateOwedCandidates: async (_bare: string, run: string) => mappedCandidates(run),
    discoverOwedCandidates: async () => rows.map(r => ({ context: r.context, candidates: mappedCandidates(r.context.runId) })),
  });
  f.state.cloneHeads = [H2]; // actual shared ancestry returns unproven; no new captures
  let coordinatorExecuting = (_run: string) => false, passExecuting = (_run: string) => false;
  const c = f.make(true, () => true, undefined, undefined, { ...buildRecoveryLiveTiming("stub", f.log, { UZI_E2E_RECOVERY_FAST_REDRIVE: "1" }),
    liveMaxPerPass: cap, isExecuting: run => coordinatorExecuting(run) });
  const materialize = c.materializeBootInventory.bind(c);
  Object.assign(c, { materializeBootInventory: async (...args: Parameters<typeof materialize>) => {
    inMaterialize = true; passCalls = [];
    try { return await materialize(...args); }
    finally {
      const queue = (c as any).bootOwed as Array<{ context: PositiveOwedCandidateContext }>;
      batches.push(queue.slice(-Math.min(cap, queue.length)).map(e => e.context.runId));
      requests.push(new Set(passCalls).size);
      inMaterialize = false;
    }
  } });
  const visit = async () => {
    const priorBatches = batches.length;
    f.state.now += 5000;
    await c.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: run => passExecuting(run) });
    const ids = ((c as any).bootOwed as Array<{ context: PositiveOwedCandidateContext }>).map(e => canonicalJson(e.context));
    assert.deepEqual([...ids].sort(), rows.map(r => canonicalJson(r.context)).sort(), "selection must preserve queue membership and multiplicity for preferred-context derivation");
    if (batches.length === priorBatches) return [];
    assert.ok(requests.at(-1)! <= cap, "materialization request opportunities stay within the context cap");
    assert.equal(new Set(batches.at(-1)).size, batches.at(-1)!.length, "selected context appears once per pass");
    return batches.at(-1)!;
  };
  return { f, c, rows, normal, priority, batches, requests, visit, inMaterialization: () => inMaterialize,
    executing: (which: "coordinator" | "pass", predicate: (run: string) => boolean) => {
      if (which === "coordinator") coordinatorExecuting = predicate; else passExecuting = predicate;
    } };
}

it("#3614 priority and FIFO opportunities remain bounded with five refusing targets", async () => {
  const q = await issue3614Queue(5, 40);
  try {
    const seen = new Map<string, number>();
    for (let pass = 1; pass <= 15; pass++) {
      for (const run of await q.visit()) if (!seen.has(run)) seen.set(run, pass);
      if (pass === 5) for (const row of q.priority) assert.ok((seen.get(row.context.runId) ?? Infinity) <= 5, "continuously priority-eligible target is visited within P completed passes");
    }
    for (const row of q.normal) assert.ok((seen.get(row.context.runId) ?? Infinity) <= 15, "FIFO survivor progresses within ceil(N/(cap-1)) passes");
    assert.equal(q.f.state.produced, 1); assert.equal(q.f.state.uploads, 1);
  } finally { await q.f.close(); }
});

for (const excluded of ["none", "successor", "quota successor", "saved FINAL", "FINAL ACK", "receipt", "producer", "canonical context", "coordinator execution", "pass execution", "unreadable sibling"] as const) {
  it(`#3614 priority ordering qualification: ${excluded}`, async () => {
    const q = await issue3614Queue();
    try {
      const hot = q.priority[0]!, record = hot.record!;
      if (excluded === "successor" || excluded === "quota successor") {
        // Keep R2 stalled before a new coverage decision; a real invalidation of
        // R2 would legitimately make the whole generation replaceable again.
        q.f.state.sourceRefused = true;
        await issue3561Sibling(q.f, record, { reason: excluded === "quota successor" ? "storage_quota_exceeded" : undefined,
          state: excluded === "quota successor" ? "needs_action" : "pinned" });
        q.f.state.candidates.push({ sha: H2, pinRef: "refs/owed/later", contexts: [hot.context] });
      }
      if (excluded === "saved FINAL") await patchAuthenticated(q.f, record, { finalRequest: { disposition: {
        kind: "archive", capture_id: record.serverCaptureId!, source_sha: record.sourceSha, coverage_digest: record.coverageDigest! } } });
      if (excluded === "FINAL ACK") await patchAuthenticated(q.f, record, { finalAcknowledged: true,
        finalRequest: { disposition: { kind: "archive", capture_id: record.serverCaptureId!,
          source_sha: record.sourceSha, coverage_digest: record.coverageDigest! } } });
      if (excluded === "receipt") {
        // Receipt alone must exclude priority, without relying on an ACK flag.
        const receipt = JSON.parse(await fs.readFile(new URL("../../fixtures/completed-publication/state-ack.json", import.meta.url), "utf8")).ack.completed_publication_receipt;
        await patchAuthenticated(q.f, record, { completionReceipt: { ...receipt, run_id: record.runId,
          generation: record.generation!, branch: record.branch!, final_head: H, observed_branch_head: H } });
      }
      if (excluded === "producer") {
        const producer = await issue3561Sibling(q.f, record, { captureId: "maintenance-v1-00000000-0000-4000-8000-000000003614" });
        await fs.unlink(issue3561File(q.f, record)); hot.record = producer;
      }
      if (excluded === "canonical context") await patchAuthenticated(q.f, record, {
        branch: "other3614", coverageContext: { ...hot.context, branch: "other3614" },
      });
      if (excluded === "coordinator execution" || excluded === "pass execution") q.executing(excluded === "coordinator execution" ? "coordinator" : "pass", run => run === hot.context.runId);
      if (excluded === "unreadable sibling") {
        const sibling = await issue3561Sibling(q.f, record, { reason: undefined });
        const file = issue3561File(q.f, sibling), raw = JSON.parse(await fs.readFile(file, "utf8"));
        await fs.writeFile(file, JSON.stringify({ ...raw, mac: "0".repeat(64) }));
      }
      const validated = (await q.f.coordinator.inspect(hot.context.runId)).find(r => r.captureId === hot.record!.captureId);
      assert.ok(validated, "the ordering control itself must pass the authenticated shape reader");
      if (excluded === "FINAL ACK") assert.equal(validated.finalAcknowledged, true);
      if (excluded === "saved FINAL" || excluded === "FINAL ACK") assert.ok(validated.finalRequest);
      if (excluded === "receipt") assert.ok(validated.completionReceipt);
      const run = () => q.visit();
      const batch = excluded === "producer"
        ? await (q.c as any).producerPermit.run({ captureIds: new Set([hot.record!.captureId]), live: () => true }, run)
        : await run();
      assert.equal(batch[0], excluded === "none" ? hot.context.runId : q.normal[0]!.context.runId,
        "only a complete ordinary invalidated generation receives the priority opportunity");
      if (excluded === "successor" || excluded === "quota successor") {
        for (let i = 0; i < 2; i++) await q.visit();
        assert.ok(q.batches.every(b => !b.includes(hot.context.runId)), "old invalidation cannot keep boosting a generation after R2 exists");
      }
    } finally { await q.f.close(); }
  });
}

it("#3614 cap one and appended survivors keep normal FIFO order", async () => {
  const q = await issue3614Queue(1, 4, 1);
  try {
    const first = (await q.visit())[0]; assert.equal(first, q.normal[0]!.context.runId);
    const removed = q.rows.splice(1, 1)[0]!;
    const added = { context: { ...q.f.context, runId: "new3614" } };
    q.rows.push(added);
    const seen: string[] = [];
    for (let i = 0; i < q.rows.length; i++) seen.push(...await q.visit());
    assert.ok(!seen.includes(removed.context.runId));
    assert.ok(seen.indexOf(q.normal[2]!.context.runId) < seen.indexOf(added.context.runId), "new arrival cannot overtake a retained survivor");
    assert.equal(new Set(seen).size, q.rows.length);
  } finally { await q.f.close(); }
});

it("#3614 ordinary contexts without an invalidated target retain cap-four FIFO", async () => {
  const q = await issue3614Queue(1, 12);
  try {
    await patchAuthenticated(q.f, q.priority[0]!.record!, { reason: undefined });
    q.f.state.sourceRefused = true;
    for (let pass = 0; pass < 3; pass++) assert.deepEqual(await q.visit(), q.normal.slice(pass * 4, pass * 4 + 4).map(r => r.context.runId));
  } finally { await q.f.close(); }
});

for (const blocked of ["credentials", "feature", "discovery", "boot", "cap one", "throwing hint"] as const) {
  it(`#3614 hint read guard and FIFO fallback: ${blocked}`, async () => {
    const q = await issue3614Queue(1, 8, blocked === "cap one" ? 1 : 4);
    try {
      await q.c.snapshotOwedInventory(); // blocked passes must retain an existing queue
      let reads = 0;
      const warnings: string[] = [], warn = q.f.log.warn;
      q.f.log.warn = (message, fields) => { warnings.push(message); warn.call(q.f.log, message, fields); };
      const c = q.c as any, read = c.newReconstructionRecords.bind(c);
      c.newReconstructionRecords = async (...args: any[]) => {
        if (!q.inMaterialization()) {
          reads++;
          if (blocked === "throwing hint") throw new Error("hint I/O unavailable");
        }
        return read(...args);
      };
      if (blocked === "credentials") c.credentialBlockedAt = q.f.state.now + 1_000_000;
      if (blocked === "feature") q.f.state.feature = false;
      if (blocked === "discovery") delete (q.f.git as any).discoverOwedCandidates;
      if (blocked === "boot") {
        await q.c.snapshotOwedInventory();
        await q.c.resumePending(undefined, await q.c.snapshotBootRecords(), true);
      } else await q.visit();
      assert.equal(reads, blocked === "throwing hint" ? 1 : 0, "only a guarded materializing live pass may sample hints");
      if (blocked === "throwing hint") {
        assert.equal(warnings.filter(m => m === "recovery: inventory priority hint unavailable; FIFO").length, 1, "one observable fallback warning per pass");
        assert.deepEqual(q.batches[0], q.normal.slice(0, 4).map(r => r.context.runId), "hint failure still materializes the plain FIFO batch");
        assert.equal(c.nextPassAt, q.f.state.now + 1000, "hint failure alone does not grow production retry delay");
      }
    } finally { await q.f.close(); }
  });
}

it("#3614 hint reuses one complete view across contexts of a run", async () => {
  const q = await issue3614Queue(1, 6);
  try {
    q.rows.push({ context: { ...q.priority[0]!.context, branch: "other3614" } });
    const c = q.c as any, read = c.newReconstructionRecords.bind(c);
    const counts = new Map<string, number>();
    c.newReconstructionRecords = async (...args: any[]) => {
      if (!q.inMaterialization()) counts.set(args[0], (counts.get(args[0]) ?? 0) + 1);
      return read(...args);
    };
    await q.visit();
    assert.equal(counts.size, 7);
    assert.ok([...counts.values()].every(n => n === 1), "duplicate discovered contexts reuse a run's complete hint view");
  } finally { await q.f.close(); }
});

for (const change of ["successor", "saved FINAL", "execution"] as const) {
  it(`#3614 fresh materialization rechecks a stale priority hint: ${change}`, async () => {
    const q = await issue3614Queue(1, 8);
    try {
      const hot = q.priority[0]!, old = hot.record!;
      const materialize = q.c.materializeBootInventory.bind(q.c);
      let injected = false;
      Object.assign(q.c, { materializeBootInventory: async (...args: Parameters<typeof materialize>) => {
        assert.equal(injected, false); injected = true;
        // The hint was sampled, but ordinary state changes before the entry's
        // existing checked reader. No source/effect guard is replaced here.
        if (change === "successor") await issue3561Sibling(q.f, old, { reason: "inventory_quiescence_breach" });
        if (change === "saved FINAL") await patchAuthenticated(q.f, old, { finalRequest: { disposition: {
          kind: "archive", capture_id: old.serverCaptureId!, source_sha: old.sourceSha, coverage_digest: old.coverageDigest! } } });
        if (change === "execution") q.executing("pass", run => run === hot.context.runId);
        return materialize(...args);
      } });
      const before = q.f.aggregates.length;
      const selected = await q.visit();
      assert.equal(injected, true);
      assert.equal(selected[0], hot.context.runId, "a stale sampled hint may waste its one scheduling opportunity");
      assert.deepEqual(selected.slice(1), q.normal.slice(0, 3).map(r => r.context.runId), "a stale recheck leaves exactly cap-1 FIFO contexts to progress");
      assert.equal(q.f.aggregates.length, before, "fresh entry state must stop priority-only coverage construction");
      assert.equal(q.f.state.produced, 1); assert.equal(q.f.state.uploads, 1);
    } finally { await q.f.close(); }
  });
}

it("#3614 two continuously refusing priority contexts alternate", async () => {
  const q = await issue3614Queue(2, 20);
  try {
    assert.equal((await q.visit())[0], q.priority[0]!.context.runId);
    assert.equal((await q.visit())[0], q.priority[1]!.context.runId);
  } finally { await q.f.close(); }
});

for (const reason of ["budget", "abort"] as const) {
  it(`#3614 revoked hint ${reason} ends the pass before materialization`, async () => {
    const q = await issue3614Queue(1, 8);
    const controller = new AbortController();
    let mono = 0;
    const budget = new MaintenanceBudget(1000, () => mono);
    try {
      let reads = 0;
      const warnings: string[] = [], warn = q.f.log.warn;
      q.f.log.warn = (message, fields) => { warnings.push(message); warn.call(q.f.log, message, fields); };
      const c = q.c as any, read = c.newReconstructionRecords.bind(c);
      c.newReconstructionRecords = async (...args: any[]) => {
        reads++;
        if (reason === "budget") { mono = 1000; throw new Error("hint read failed after budget expiry"); }
        const records = await read(...args);
        controller.abort(new Error("hint owner stopped"));
        return records;
      };
      if (reason === "budget") await assert.rejects(MaintenanceBudget.run(budget, () => q.visit()), /maintenance deadline exhausted/);
      else await q.c.resumeLive({ authenticatedAtMs: q.f.state.now, isExecuting: () => false, signal: controller.signal });
      assert.equal(reads, 1, "revocation stops scanning further candidate runs");
      assert.equal(q.batches.length, 0, "a revoked hint cannot fall back into a materialization batch");
      assert.ok(!warnings.includes("recovery: inventory priority hint unavailable; FIFO"), "revocation is not an I/O fallback");
    } finally { budget.dispose(); await q.f.close(); }
  });
}

// ── #4609: characterization of the live inventory reconstruction queue ──────────────────────────
// Drives the real resumeLive -> livePass -> snapshotOwedInventory / inventoryPriorityContexts /
// materializeBootInventory path with a stub clock. Every number asserted below is the CURRENT
// behaviour measured on the base, not a statement of desired behaviour. Diagnostics are counted by
// wrapping the instance's noteInventoryDiagnostic, because the log line is deduplicated.
type Issue4609Pass = {
  n: number;
  batch: string[]; // the selected opportunities, in selection order
  priority: string[]; // run ids of the contexts the hint marked priority
  holdCalls: string[]; // every listRecoveryHolds call, in order
  ownershipCalls: string[]; // every getRunOwnership call, in order
  inactiveCalls: string[]; // every inactiveInventory call, in order
  reads: { skip: number; hint: number; materialize: number; other: number }; // newReconstructionRecords by phase
  discoveries: number;
  diagnostics: Array<{ run: string; reason: string }>;
  produced: number; // captures produced during this pass
  uploads: number;
};

async function issue4609Queue(opts: { retained: number; priority?: number; cap?: number; cloneHeads?: string[] }) {
  const cap = opts.cap ?? 4;
  const f = await fixture(true);
  const seed = opts.priority ? await issue3561Invalidated(f) : undefined;
  const retainedRows: Issue3614Row[] = Array.from({ length: opts.retained }, (_, i) => ({ context: { ...f.context, runId: `ret4609-${String(i).padStart(3, "0")}` } }));
  const priorityRows: Issue3614Row[] = [];
  for (let i = 0; i < (opts.priority ?? 0); i++) {
    const context = { ...f.context, runId: `11111111-1111-4111-8111-${String(i + 1).padStart(12, "0")}` };
    await fs.mkdir(path.join(f.root, "journal", context.runId));
    const record = await issue3561Sibling(f, seed!, { runId: context.runId, coverageContext: context,
      originalRoots: seed!.originalRoots!.map(root => ({ ...root, contexts: root.contexts.map(ctx => ({ ...ctx, runId: context.runId })) })) });
    priorityRows.push({ context, record });
  }
  const rows: Issue3614Row[] = [...retainedRows, ...priorityRows];
  const holdRuns = new Set<string>(); // runs whose open inventory-guarded hold is visible without a frozen record
  const holds = f.client.listRecoveryHolds.bind(f.client);
  let pass!: Issue4609Pass;
  let phase: "skip" | "hint" | "materialize" | "other" = "other";
  let completed = 0;
  Object.assign(f.client, { listRecoveryHolds: async (run: string) => {
    pass?.holdCalls.push(run);
    const served = holdRuns.has(run) || rows.some(r => r.record && r.context.runId === run);
    return { ...await holds(run), holds: served ? (await holds(run)).holds : [] };
  } });
  const ownership = f.client.getRunOwnership.bind(f.client);
  Object.assign(f.client, { getRunOwnership: async (run: string) => { pass?.ownershipCalls.push(run); return ownership(); } });
  const mappedCandidates = (runId: string) => structuredClone(f.state.candidates).map(root => ({ ...root,
    contexts: root.contexts.map(ctx => ({ ...ctx, runId })) }));
  Object.assign(f.git, {
    enumerateOwedCandidates: async (_bare: string, run: string) => mappedCandidates(run),
    discoverOwedCandidates: async () => { pass.discoveries++; return rows.map(r => ({ context: r.context, candidates: mappedCandidates(r.context.runId) })); },
  });
  f.state.cloneHeads = opts.cloneHeads ?? [H2];
  let coordinatorExecuting = (_run: string) => false, passExecuting = (_run: string) => false;
  const c = f.make(true, () => true, undefined, undefined, { ...buildRecoveryLiveTiming("stub", f.log, { UZI_E2E_RECOVERY_FAST_REDRIVE: "1" }),
    liveMaxPerPass: cap, isExecuting: run => coordinatorExecuting(run) });
  const any = c as any;
  const wrap = (name: string, around: (inner: (...a: any[]) => Promise<any>, args: any[]) => Promise<any>) => {
    const inner = any[name].bind(any);
    any[name] = (...args: any[]) => around(inner, args);
  };
  wrap("snapshotOwedInventory", async (inner, args) => { phase = "skip"; try { return await inner(...args); } finally { phase = "other"; } });
  wrap("inventoryPriorityContexts", async (inner, args) => {
    phase = "hint";
    try {
      const result: ReadonlySet<string> = await inner(...args);
      pass.priority = [...result].map(key => (JSON.parse(key) as { runId: string }).runId);
      return result;
    } finally { phase = "other"; }
  });
  wrap("materializeBootInventory", async (inner, args) => {
    phase = "materialize";
    try { return await inner(...args); }
    finally {
      phase = "other";
      const queue = any.bootOwed as Array<{ context: PositiveOwedCandidateContext }>;
      pass.batch = queue.slice(-Math.min(cap, queue.length)).map(e => e.context.runId);
    }
  });
  wrap("newReconstructionRecords", (inner, args) => { pass.reads[phase]++; return inner(...args); });
  wrap("inactiveInventory", (inner, args) => { pass.inactiveCalls.push(args[0].runId); return inner(...args); });
  wrap("noteInventoryDiagnostic", async (inner, args) => { pass.diagnostics.push({ run: args[0].runId, reason: args[1] }); return inner(...args); });
  wrap("livePass", async (inner, args) => { try { return await inner(...args); } finally { completed++; } });
  const visit = async (): Promise<Issue4609Pass> => {
    const before = { completed, produced: f.state.produced, uploads: f.state.uploads };
    pass = { n: before.completed + 1, batch: [], priority: [], holdCalls: [], ownershipCalls: [], inactiveCalls: [],
      reads: { skip: 0, hint: 0, materialize: 0, other: 0 }, discoveries: 0, diagnostics: [], produced: 0, uploads: 0 };
    f.state.now += 5000;
    await c.resumeLive({ authenticatedAtMs: f.state.now, isExecuting: run => passExecuting(run) });
    assert.equal(completed, before.completed + 1, "each visit completes exactly one live pass");
    pass.produced = f.state.produced - before.produced;
    pass.uploads = f.state.uploads - before.uploads;
    const ids = (any.bootOwed as Array<{ context: PositiveOwedCandidateContext }>).map(e => canonicalJson(e.context));
    assert.deepEqual([...ids].sort(), rows.map(r => canonicalJson(r.context)).sort(), "every owed context stays queued exactly once after every pass");
    return pass;
  };
  const retained = retainedRows.map(r => r.context.runId);
  const addRow = (runId: string, hold: boolean) => {
    rows.push({ context: { ...f.context, runId } });
    if (hold) holdRuns.add(runId);
  };
  return { f, c, rows, retained, priorityRows, visit, addRow, holdRuns,
    executing: (which: "coordinator" | "pass", predicate: (run: string) => boolean) => {
      if (which === "coordinator") coordinatorExecuting = predicate; else passExecuting = predicate;
    } };
}

const issue4609Reasons = (p: Issue4609Pass, run?: string) =>
  p.diagnostics.filter(d => run === undefined || d.run === run).map(d => d.reason);
const issue4609Count = (p: Issue4609Pass, reason: string) => p.diagnostics.filter(d => d.reason === reason).length;

it("#4609 first reconstruction waits behind retained no-hold contexts and is selected on pass 5", async () => {
  const q = await issue4609Queue({ retained: 12, cloneHeads: [] });
  try {
    const ret = (a: number, b: number) => q.retained.slice(a, b);
    const target = "target4609";
    const passes: Issue4609Pass[] = [await q.visit()];
    // Pass 1: only the retained no-hold contexts exist. Hint reads every distinct run once; cap 4 materialize.
    assert.deepEqual(passes[0]!.batch, ret(0, 4));
    assert.deepEqual(passes[0]!.reads, { skip: 0, hint: 12, materialize: 4, other: 0 });
    assert.equal(passes[0]!.discoveries, 1);
    assert.deepEqual(passes[0]!.holdCalls, ret(0, 4));
    q.addRow(target, true); // newly owed: open inventory-guarded hold, no frozen record
    for (let i = 0; i < 3; i++) passes.push(await q.visit());
    assert.deepEqual(passes.slice(1).map(p => p.batch), [ret(4, 8), ret(8, 12), ret(0, 4)]);
    for (const p of passes) {
      assert.deepEqual(p.priority, [], "a context without a frozen replaceable sibling never qualifies for the reserved slot");
      assert.deepEqual(issue4609Reasons(p), ["hold_unavailable", "hold_unavailable", "hold_unavailable", "hold_unavailable"]);
      assert.equal(new Set(p.holdCalls).size, 4);
      assert.equal(p.holdCalls.length, 4);
      assert.ok(!p.batch.includes(target), `target is not selected on pass ${p.n}`);
      assert.equal(p.produced, 0);
    }
    for (const p of passes.slice(1)) assert.deepEqual(p.reads, { skip: 0, hint: 13, materialize: 4, other: 0 }, `pass ${p.n} reads`);
    const spent = passes.reduce((n, p) => n + issue4609Count(p, "hold_unavailable"), 0);
    assert.equal(spent, 16, "hold_unavailable opportunities spent before the target's first selection");
    const fifth = await q.visit();
    passes.push(fifth);
    assert.equal(fifth.n, 5);
    assert.deepEqual(fifth.batch, [target, ...ret(4, 7)], "fresh arrivals queue behind retained survivors");
    assert.deepEqual(fifth.priority, []);
    // Proof used: a PRODUCED CAPTURE. On its selection pass the target passes the hold check, reaches
    // ownership and inactiveInventory, is frozen (snapshot_created) and captured/uploaded in that pass.
    assert.deepEqual(fifth.reads, { skip: 0, hint: 13, materialize: 6, other: 0 });
    assert.equal(issue4609Count(fifth, "hold_unavailable"), 3);
    assert.deepEqual(issue4609Reasons(fifth, target), ["snapshot_created"]);
    assert.equal(fifth.holdCalls.length, 14);
    assert.equal(new Set(fifth.holdCalls).size, 4);
    assert.equal(fifth.holdCalls.filter(r => r === target).length, 11);
    assert.equal(fifth.ownershipCalls.length, 10);
    assert.ok(fifth.ownershipCalls.every(r => r === target));
    assert.equal(fifth.inactiveCalls.length, 6);
    assert.ok(fifth.inactiveCalls.every(r => r === target));
    assert.equal(fifth.produced, 1);
    assert.equal(fifth.uploads, 1);
    assert.equal(passes.findIndex(p => p.batch.includes(target)) + 1, 5);
  } finally { await q.f.close(); }
});

it("#4609 an invalidated replaceable target takes the reserved slot on pass 1 while cap-1 slots stay FIFO", async () => {
  const q = await issue4609Queue({ retained: 12, priority: 1 });
  try {
    const target = q.priorityRows[0]!.context.runId;
    const ret = (a: number, b: number) => q.retained.slice(a, b);
    const passes: Issue4609Pass[] = [];
    for (let i = 0; i < 5; i++) passes.push(await q.visit());
    assert.deepEqual(passes.map(p => p.batch), [
      [target, ...ret(0, 3)], [target, ...ret(3, 6)], [target, ...ret(6, 9)], [target, ...ret(9, 12)], [target, ...ret(0, 3)],
    ]);
    for (const p of passes) {
      assert.deepEqual(p.priority, [target]);
      assert.deepEqual(p.reads, { skip: 0, hint: 13, materialize: 6, other: 0 }, `pass ${p.n} reads`);
      assert.equal(p.produced, 0, "no new capture while ancestry stays unproven");
      assert.equal(p.uploads, 0);
      assert.equal(p.holdCalls.length, 5);
      assert.equal(new Set(p.holdCalls).size, 4);
      assert.equal(p.ownershipCalls.length, 4);
      assert.ok(p.ownershipCalls.every(r => r === target), "priority target is past the hold check on every pass");
      assert.equal(p.inactiveCalls.length, 3);
      assert.deepEqual(issue4609Reasons(p, target), ["invalidated_snapshot_reused"]);
      assert.equal(issue4609Count(p, "hold_unavailable"), 3);
    }
  } finally { await q.f.close(); }
});

it("#4609 FIFO visits every retained context within ceil(N/cap) passes, ceil(N/(cap-1)) with a priority target", async () => {
  for (const withPriority of [false, true]) {
    const q = await issue4609Queue({ retained: 12, priority: withPriority ? 1 : 0 });
    try {
      const bound = withPriority ? Math.ceil(12 / 3) : Math.ceil(12 / 4);
      const firstSeen = new Map<string, number>();
      const visits = new Map<string, number>();
      for (let n = 1; n <= bound; n++) {
        const p = await q.visit();
        for (const run of p.batch) { if (!firstSeen.has(run)) firstSeen.set(run, n); visits.set(run, (visits.get(run) ?? 0) + 1); }
        assert.equal(issue4609Count(p, "hold_unavailable"), p.batch.filter(r => q.retained.includes(r)).length);
      }
      assert.deepEqual(q.retained.filter(r => !firstSeen.has(r)), [], "every retained context is visited within the bound");
      assert.deepEqual(q.retained.map(r => visits.get(r)), q.retained.map(() => 1), "each retained context is visited exactly once in the bound");
      assert.equal(bound, withPriority ? 4 : 3);
    } finally { await q.f.close(); }
  }
});

it("#4609 a late context stays queued while its hold is unavailable and passes the hold check one rotation after it appears", async () => {
  const q = await issue4609Queue({ retained: 12, cloneHeads: [] });
  try {
    const late = "late4609";
    q.addRow(late, false); // last in discovery order, hold not yet visible
    const passes: Issue4609Pass[] = [];
    for (let i = 0; i < 7; i++) passes.push(await q.visit());
    const ret = (a: number, b: number) => q.retained.slice(a, b);
    assert.deepEqual(passes.map(p => p.batch), [
      ret(0, 4), ret(4, 8), ret(8, 12), [late, ...ret(0, 3)], ret(3, 7), ret(7, 11), [ret(11, 12)[0]!, late, ...ret(0, 2)],
    ]);
    const lateSelections = passes.filter(p => p.batch.includes(late)).map(p => p.n);
    assert.deepEqual(lateSelections, [4, 7], "late context is selected once per full rotation of 13 contexts at cap 4");
    for (const n of lateSelections) {
      const p = passes[n - 1]!;
      assert.deepEqual(issue4609Reasons(p, late), ["hold_unavailable"]);
      assert.ok(p.holdCalls.includes(late), "each selection re-lists holds; no cross-pass negative cache");
      assert.ok(!p.ownershipCalls.includes(late));
    }
    q.holdRuns.add(late); // the hold appears after pass 7
    const next: Issue4609Pass[] = [];
    for (let i = 0; i < 4; i++) next.push(await q.visit());
    const selected = next.filter(p => p.batch.includes(late));
    assert.equal(selected.length, 1, "exactly one selection within one rotation after the hold appears");
    const p = selected[0]!;
    assert.equal(p.n, 10);
    assert.ok(p.holdCalls.includes(late));
    assert.ok(p.ownershipCalls.includes(late) && p.inactiveCalls.includes(late), "late context passes the hold check and reaches inactiveInventory");
    assert.deepEqual(issue4609Reasons(p, late), ["snapshot_created"]);
    assert.deepEqual(p.reads, { skip: 0, hint: 13, materialize: 6, other: 0 });
    assert.equal(p.holdCalls.length, 14);
    assert.equal(new Set(p.holdCalls).size, 4);
    assert.equal(p.ownershipCalls.length, 10);
    assert.equal(p.inactiveCalls.length, 6);
    assert.equal(p.produced, 1);
    assert.equal(p.uploads, 1);
    for (const earlier of passes) assert.deepEqual(earlier.reads, { skip: 0, hint: 13, materialize: 4, other: 0 });
  } finally { await q.f.close(); }
});

for (const where of ["coordinator", "pass"] as const) {
  it(`#4609 a ${where}-executing target spends its slot, rotates, and is reselected once inactive`, async () => {
    const q = await issue4609Queue({ retained: 8, cloneHeads: [] });
    try {
      const target = "exec4609";
      q.rows.unshift({ context: { ...q.f.context, runId: target } });
      q.holdRuns.add(target);
      q.executing(where, run => run === target);
      const ret = (a: number, b: number) => q.retained.slice(a, b);
      const p1 = await q.visit();
      assert.deepEqual(p1.batch, [target, ...ret(0, 3)]);
      assert.equal(issue4609Reasons(p1, target)[0], "executing");
      assert.deepEqual(issue4609Reasons(p1, target), ["executing"], "slot spent on the executing diagnostic alone");
      assert.ok(!p1.holdCalls.includes(target), "the executing gate precedes every hold RPC");
      assert.deepEqual(p1.reads, { skip: 0, hint: 9, materialize: 3, other: 0 }, "executing short-circuits before the provenance read");
      assert.equal(p1.holdCalls.length, 3);
      const p2 = await q.visit();
      assert.deepEqual(p2.batch, ret(3, 7));
      assert.ok(!p2.batch.includes(target), "the executing entry rotated behind its siblings");
      q.executing(where, () => false); // becomes inactive
      const p3 = await q.visit();
      assert.deepEqual(p3.batch, [ret(7, 8)[0], target, ret(0, 1)[0], ret(1, 2)[0]]);
      assert.ok(!issue4609Reasons(p3, target).includes("executing"), "the reselected target passes the executing gate");
      assert.ok(p3.holdCalls.includes(target) && p3.ownershipCalls.includes(target) && p3.inactiveCalls.includes(target));
      assert.deepEqual(issue4609Reasons(p3, target), ["snapshot_created"]);
      assert.deepEqual(p3.reads, { skip: 0, hint: 9, materialize: 6, other: 0 });
      assert.equal(p3.holdCalls.length, 14);
      assert.equal(p3.ownershipCalls.length, 10);
      assert.equal(p3.inactiveCalls.length, 6);
      assert.equal(p3.produced, 1);
      assert.equal(p3.uploads, 1);
    } finally { await q.f.close(); }
  });
}

// inventory_not_inactive: a running run makes inactiveInventory refuse; the entry rotates and is
// reselected once the run is no longer running.
it("#4609 a running target reports inventory_not_inactive, rotates, and passes inactiveInventory once failed", async () => {
  const q = await issue4609Queue({ retained: 8, cloneHeads: [] });
  try {
    const target = "running4609";
    q.rows.unshift({ context: { ...q.f.context, runId: target } });
    q.holdRuns.add(target);
    q.f.state.status = "running";
    const ret = (a: number, b: number) => q.retained.slice(a, b);
    const p1 = await q.visit();
    assert.deepEqual(p1.batch, [target, ...ret(0, 3)]);
    assert.deepEqual(issue4609Reasons(p1, target), ["inventory_not_inactive"]);
    assert.deepEqual(p1.reads, { skip: 0, hint: 9, materialize: 4, other: 0 });
    assert.equal(p1.ownershipCalls.length, 2);
    assert.equal(p1.inactiveCalls.length, 1);
    const p2 = await q.visit();
    assert.deepEqual(p2.batch, ret(3, 7));
    q.f.state.status = "failed";
    const p3 = await q.visit();
    assert.deepEqual(p3.batch, [ret(7, 8)[0], target, ret(0, 1)[0], ret(1, 2)[0]]);
    assert.deepEqual(issue4609Reasons(p3, target), ["snapshot_created"]);
    assert.equal(p3.inactiveCalls.length, 6);
    assert.equal(p3.produced, 1);
  } finally { await q.f.close(); }
});

// ── #3727 C2 M3: release a thin archive FINAL on a pinned prerequisite closure ───────────────────
const CLOSURE_FEATURE_NAME = "recovery_prerequisite_closure_v1";

type ClosureOverride = ((status: { checksum?: string }) => unknown) | "absent";

/** A thin-capture harness over the real coordinator with a controllable closure status and feature view. */
function closureHarness(f: Awaited<ReturnType<typeof fixture>>, opts: { features?: string[]; heldV2?: boolean } = {}) {
  f.state.thin = true;
  const h = {
    closureFeature: true,
    closure: ((s: { checksum?: string }) => ({ state: "pinned", prerequisite_shas: [H], checksum: s.checksum })) as ClosureOverride,
    closureReads: 0,
  };
  const status = f.client.getRecoveryCaptureStatus;
  Object.assign(f.client, {
    hasFeature: (name: string) => name === CLOSURE_FEATURE_NAME ? h.closureFeature : f.state.feature,
    getRecoveryCaptureStatus: async (run: string, id: string) => {
      const s = await status(run, id);
      if (h.closure === "absent") return s;
      h.closureReads++;
      return { ...s, prerequisite_closure: h.closure(s) };
    },
    ...(opts.heldV2 ? { hasHeldPublicationV2: () => true } : {}),
    ...(opts.features ? { protocolFeatures: opts.features } : {}),
  });
  return h;
}

async function closureFrozen(opts: { features?: string[]; heldV2?: boolean; options?: FrozenOperationOptions } = {}) {
  const f = await fixture(true);
  const h = closureHarness(f, opts);
  const record = await f.freeze();
  assert.ok(record);
  const operate = (options?: Parameters<RecoveryCoordinator["operateFrozenInventory"]>[1]) =>
    f.coordinator.operateFrozenInventory({ record, barePath: f.context.barePath, defaultBranch: "main" }, options);
  const saved = async () => (await f.coordinator.inspect("run-1"))[0]!;
  return { f, h, record, operate, saved };
}

const CLOSURE_ONLY = [CLOSURE_FEATURE_NAME, "recovery_inventory_v1"];

/** Restriction facts are independent of the fake's positive coverage/closure proofs. */
function closureRestrictions(f: Awaited<ReturnType<typeof fixture>>, target: string) {
  const state = { enrolled: true, blocked: false, unavailable: false,
    relation: "divergent" as "ancestor" | "divergent" | "unknown",
    roots: [H2], flaggedOIDs: [H2], reads: 0 };
  const ancestry = f.git.ancestry;
  Object.assign(f.git, {
    readRemediationRestrictionFacts: async (bare: string, branch: string, run: string, source?: unknown) => {
      state.reads++;
      assert.equal(bare, f.context.barePath);
      assert.equal(branch, f.context.branch);
      assert.equal(run, f.context.runId);
      assert.equal(source, undefined, "custody must not select or bind a live source");
      if (state.unavailable) throw new Error("proof unavailable");
      return { enrolled: state.enrolled, blocked: state.blocked,
        roots: [...state.roots], flaggedOIDs: [...state.flaggedOIDs],
        fingerprint: JSON.stringify([state.enrolled, state.blocked, state.roots, state.flaggedOIDs]) };
    },
    // Explicit adapter for this in-memory producer fake; production GitCache owns B.
    withRemediationRestrictionFacts: async (_bare: string, _branch: string, _run: string,
      consume: (facts: Awaited<ReturnType<GitCache["readRemediationRestrictionFacts"]>>) => Promise<unknown>) =>
      consume(await (f.git as Pick<RecoveryBundleProducer, "readRemediationRestrictionFacts" | "withRemediationRestrictionFacts">).readRemediationRestrictionFacts!(_bare, _branch, _run)),
    ancestry: async (bare: string, root: string, tip: string) => {
      if (root === H2) {
        assert.equal(tip, target, "negative roots are checked against captured C");
        return state.relation;
      }
      return ancestry(bare, root, tip);
    },
  });
  return state;
}

for (const override of [false, true]) {
  for (const denial of ["flagged", "excluded", "unknown", "unavailable", "after preparation"] as const) {
    it(`M2 C2 held transport denies ${denial}, prepare override=${override}`, async () => {
      const f = await v2FrozenFixture("issue", true);
      try {
        f.state.status = "failed";
        closureHarness(f, { features: [] });
        const negative = closureRestrictions(f, f.record.sourceSha);
        if (denial === "flagged" || denial === "excluded") negative.relation = "ancestor";
        if (denial === "excluded") negative.flaggedOIDs = [];
        if (denial === "unknown") negative.relation = "unknown";
        if (denial === "unavailable") negative.unavailable = true;
        let preparations = 0;
        const pack = Reflect.get(f.git, "checkpointPack") as HeldGit["checkpointPack"];
        Object.assign(f.git, { checkpointPack: async (...args: Parameters<typeof pack>) => {
          preparations++;
          const result = await pack(...args);
          if (denial === "after preparation") negative.relation = "ancestor";
          return result;
        } });
        await f.coordinator.operateFrozenInventory({
          record: f.record, barePath: f.context.barePath, defaultBranch: "main",
        }, override ? { prepare: async () => {
          preparations++;
          if (denial === "after preparation") negative.relation = "ancestor";
          return { pack: Buffer.from("PACK") };
        } } : {});
        assert.equal(preparations, denial === "after preparation" ? 1 : 0);
        assert.equal(f.order.includes("held"), false, "no actual C transport");
        const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
        assert.equal(saved.state, "uploaded", "denial preserves private archive capture/upload");
        assert.equal(f.state.uploads, 1);
        assert.equal(f.finals.length, 0, "negative refusal grants no archive closure");
        assert.equal(saved.finalRequest, undefined);
        assert.equal(f.state.pinDeletes, 0);
      } finally { await f.close(); }
    });
  }
}

it("M2 C2 held preparation rereads restrictions after scanning before packing", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "failed";
    closureHarness(f, { features: [] });
    const negative = closureRestrictions(f, f.record.sourceSha);
    const scan = Reflect.get(f.git, "secretScanCheckpointRange") as HeldGit["secretScanCheckpointRange"];
    Object.assign(f.git, { secretScanCheckpointRange: async (...args: Parameters<typeof scan>) => {
      const result = await scan(...args);
      negative.relation = "ancestor";
      return result;
    } });
    await f.operate();
    assert.equal(f.order.includes("pack"), false);
    assert.equal(f.order.includes("held"), false);
    assert.equal(f.state.uploads, 1, "private preservation remains available");
    assert.equal(f.finals.length, 0);
    assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalRequest, undefined);
  } finally { await f.close(); }
});

for (const answer of ["created", "pack_invalid"] as const) {
  it(`M2 C2 restricted uncertain held invocation remains readback-only: ${answer}`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "failed";
      await patchAuthenticated(f, f.record, { heldCreateUncertain: true });
      const negative = closureRestrictions(f, f.record.sourceSha);
      negative.relation = "ancestor";
      let probes = 0, preparations = 0;
      Object.assign(f.client, { publishHeld: async (run: string, gen: number, tip: string, _digest: string, pack: Buffer) => {
        probes++;
        assert.equal(pack.length, 0, "existing invocation reconciliation may only read back");
        return answer === "pack_invalid" ? { ok: false, reason: "pack_invalid", httpStatus: 400 } : {
          ok: true, body: { publication_id: "00000000-0000-4000-8000-000000000009",
            ref: `refs/uzi-held/${run}/${gen}`, tip, state: "created" },
        };
      } });
      await f.coordinator.operateFrozenInventory({
        record: f.record, barePath: f.context.barePath, defaultBranch: "main",
      }, { prepare: async () => { preparations++; return { pack: Buffer.from("PACK") }; } });
      const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(probes, 1);
      assert.equal(preparations, 0);
      assert.equal(f.finals.length, 0);
      assert.equal(saved.finalRequest, undefined);
      assert.equal(saved.finalAcknowledged, undefined);
      assert.equal(saved.heldCreateUncertain, true);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

for (const refusal of ["flagged", "excluded", "unknown", "blocked", "unavailable", "missing ancestry"] as const) {
  for (const lane of ["mint", "retained_claim", "restart replay"] as const) {
    it(`M2 C2 restrictions hold ${lane}: ${refusal}, despite independently pinned closure`, async () => {
      const { f, record, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
      try {
        if (lane === "restart replay") {
          f.state.finalError = new Error("save request");
          await operate();
          f.state.finalError = undefined;
        }
        const before = await saved();
        const finals = f.finals.length;
        const negative = closureRestrictions(f, record.sourceSha);
        if (refusal === "flagged" || refusal === "excluded") negative.relation = "ancestor";
        if (refusal === "excluded") negative.flaggedOIDs = [];
        if (refusal === "unknown") negative.relation = "unknown";
        if (refusal === "blocked") negative.blocked = true;
        if (refusal === "unavailable") negative.unavailable = true;
        if (refusal === "missing ancestry") Object.assign(f.git, { ancestry: undefined });
        if (lane === "restart replay") await f.make(true).resumePending();
        else if (lane === "retained_claim") await f.coordinator.captureAndUpload({
          record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim",
        });
        else await operate();
        const after = await saved();
        assert.equal(after.state, "uploaded", "private preservation remains available");
        assert.equal(f.state.uploads, 1);
        assert.equal(f.finals.length, finals, "no release");
        assert.equal(after.finalAcknowledged, undefined);
        assert.deepEqual(after.finalRequest, before.finalRequest, "saved request is immutable while held");
        assert.equal(f.state.pinDeletes, 0);
        assert.ok(negative.reads > 0);
      } finally { await f.close(); }
    });
  }
}

it("M2 C2 retained_claim grant does not survive capture waits as restriction authority", async () => {
  const { f, record, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    const negative = closureRestrictions(f, record.sourceSha);
    f.state.onProduce = () => { negative.blocked = true; };
    await f.coordinator.captureAndUpload({
      record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim",
    });
    assert.equal(f.state.uploads, 1);
    assert.equal(f.finals.length, 0);
    assert.equal((await saved()).finalRequest, undefined);
  } finally { await f.close(); }
});

for (const lane of ["mint", "replay", "ACK"] as const) {
  it(`M2 C2 held publication ${lane} uses the same captured-C restriction check`, async () => {
    const { f, record, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    const publication = "00000000-0000-4000-8000-000000000009";
    try {
      const negative = closureRestrictions(f, record.sourceSha);
      if (lane === "replay") {
        f.state.finalError = new Error("save held request");
        await f.coordinator.releaseHeldPublication(record, publication);
        f.state.finalError = undefined;
        assert.equal((await saved()).finalRequest?.disposition.kind, "held_publication");
      }
      const before = await saved();
      const finals = f.finals.length;
      if (lane === "ACK") {
        const release = f.client.releaseRecoveryCustody;
        f.client.releaseRecoveryCustody = async (...args) => {
          const result = await release(...args); negative.blocked = true; return result;
        };
      } else negative.relation = "ancestor";
      assert.equal(await f.coordinator.releaseHeldPublication(record, publication), "kept");
      const after = await saved();
      assert.equal(after.finalAcknowledged, undefined);
      assert.equal(f.finals.length, finals + (lane === "ACK" ? 1 : 0));
      if (lane !== "ACK") assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

it("M2 C2 requires divergent evidence for every excluded root and rechecks after ancestry", async () => {
  const { f, record, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    const negative = closureRestrictions(f, record.sourceSha);
    negative.roots = [H2, H];
    negative.flaggedOIDs = [];
    await operate();
    assert.equal(f.finals.length, 0, "one divergent root cannot excuse an ancestor sibling");
    negative.roots = [H2];
    const ancestry = f.git.ancestry;
    f.git.ancestry = async (...args) => {
      const result = await ancestry(...args);
      if (args[1] === H2) negative.blocked = true;
      return result;
    };
    await operate();
    assert.equal(f.finals.length, 0, "durable facts changed while ancestry was pending");
    assert.equal((await saved()).finalRequest, undefined);
    assert.equal(f.state.uploads, 1);
  } finally { await f.close(); }
});

it("M2 C2 held divergent control still requires its independent publication policy", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "failed";
    const negative = closureRestrictions(f, f.record.sourceSha);
    await f.operate();
    assert.equal(f.order.filter(step => step === "held").length, 1);
    assert.equal((f.finals[0]![3] as RecoveryFinalDisposition).kind, "held_publication");
    assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalAcknowledged, true);
    assert.ok(negative.reads > 0);
  } finally { await f.close(); }
});

it("M2 C2 restriction query rejects a changed authenticated capture snapshot", async () => {
  const { f, record, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "deny" });
    closureRestrictions(f, record.sourceSha);
    const ancestry = f.git.ancestry;
    let changed = false;
    f.git.ancestry = async (...args) => {
      const result = await ancestry(...args);
      if (args[1] === H2 && !changed) {
        changed = true;
        await patchAuthenticated(f, await saved(), { reason: "inventory_snapshot_changed" });
      }
      return result;
    };
    await operate();
    assert.equal(changed, true);
    assert.equal(f.finals.length, 0);
    assert.equal((await saved()).finalRequest, undefined);
    assert.equal((await saved()).reason, "inventory_snapshot_changed");
  } finally { await f.close(); }
});

for (const deny of [false, true]) {
  it(`M2 C2 accepted reconciliation independently gates ACK: deny=${deny}`, async () => {
    const { f, operate, saved, record } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      f.state.finalError = new Error("save FINAL");
      await operate();
      const before = await saved();
      assert.ok(before.finalRequest);
      f.state.finalError = undefined;
      f.state.wrongAck = true;
      const negative = closureRestrictions(f, record.sourceSha);
      let reconciled = false;
      f.client.reconcileRecoveryCapture = async (run, id, request) => {
        reconciled = true;
        negative.blocked = deny;
        return { run_id: run, capture_id: id, generation: request.generation,
          outcome: "accepted", final_receipt: before.finalRequest!.disposition,
          release_evidence: before.finalRequest!.evidence };
      };
      await operate();
      const after = await saved();
      assert.equal(reconciled, true);
      assert.equal(after.finalAcknowledged === true, !deny);
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(f.state.pinDeletes, 0);
    } finally { await f.close(); }
  });
}

for (const enrolled of [true, false]) {
  it(`M2 C2 restriction evidence supplies no grant but permits independently authorized mint: enrolled=${enrolled}`, async () => {
    const { f, record, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      const negative = closureRestrictions(f, record.sourceSha);
      negative.enrolled = enrolled;
      await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "deny" });
      assert.equal(f.finals.length, 0);
      await operate();
      assert.equal(f.finals.length, 1);
      assert.equal((await saved()).finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

for (const wait of ["status", "release", "reconciliation"] as const) {
  it(`M2 C2 reauthenticates restrictions after ${wait} wait`, async () => {
    const { f, record, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      const negative = closureRestrictions(f, record.sourceSha);
      if (wait === "status") {
        const status = f.client.getRecoveryCaptureStatus;
        f.client.getRecoveryCaptureStatus = async (...args) => {
          const result = await status(...args); negative.blocked = true; return result;
        };
      } else if (wait === "release") {
        const release = f.client.releaseRecoveryCustody;
        f.client.releaseRecoveryCustody = async (...args) => {
          const result = await release(...args); negative.blocked = true; return result;
        };
      } else {
        f.state.wrongAck = true;
        f.client.reconcileRecoveryCapture = async (run, id, request) => {
          const savedRequest = (await saved()).finalRequest!;
          negative.blocked = true;
          return { run_id: run, capture_id: id, generation: request.generation,
            outcome: "accepted", final_receipt: savedRequest.disposition };
        };
      }
      await operate();
      const after = await saved();
      assert.equal(after.finalAcknowledged, undefined);
      assert.equal(f.state.pinDeletes, 0);
      assert.equal(f.state.uploads, 1);
      if (wait === "status") {
        assert.equal(after.finalRequest, undefined);
        assert.equal(f.finals.length, 0);
      } else {
        assert.ok(after.finalRequest);
        const before = structuredClone(after.finalRequest);
        await f.make(true).resumePending();
        assert.deepEqual((await saved()).finalRequest, before);
        assert.equal(f.finals.length, 1, "no replay after durable restrictions change");
      }
    } finally { await f.close(); }
  });
}

for (const [name, setup, minted] of [
  ["grant 2: foreground push_secret_blocked", { features: [] as string[], options: { foreground: true, terminal: { status: "failed" as const, fail_origin: "push_secret_blocked" } } }, true],
  ["grant 2: foreground worker_residue_blocked", { features: [] as string[], options: { foreground: true, terminal: { status: "failed" as const, fail_origin: "worker_residue_blocked" } } }, true],
  ["grant 4: closure-only feature snapshot", { features: CLOSURE_ONLY }, true],
  ["grant 1: v2 missing held metadata", { features: [] as string[], heldV2: true }, true],
  ["unknown eligibility denies (no snapshot, no proof)", { features: undefined }, false],
  ["empty or cleared snapshot denies", { features: [] as string[] }, false],
  ["snapshot without the closure feature denies", { features: ["recovery_inventory_v1"] }, false],
  ["snapshot naming held_v1 denies", { features: [...CLOSURE_ONLY, "recovery_held_publication_v1"] }, false],
  ["snapshot naming held_v2 denies", { features: [...CLOSURE_ONLY, "recovery_held_publication_v2"] }, false],
  ["foreground failure without a blocking fail_origin denies", { features: [] as string[], options: { foreground: true, terminal: { status: "failed" as const } } }, false],
] as const) {
  it(`#3727 M3 mint grant matrix: ${name}`, async () => {
    const { f, operate, saved } = await closureFrozen(setup as unknown as Parameters<typeof closureFrozen>[0]);
    try {
      await operate("options" in setup ? setup.options : undefined);
      const record = await saved();
      assert.equal(record.state, "uploaded");
      assert.equal(record.selfContained, false);
      if (minted) {
        assert.equal(f.finals.length, 1);
        assert.equal((f.finals[0]![3] as RecoveryFinalDisposition).kind, "archive");
        assert.equal(record.finalAcknowledged, true);
        assert.equal(f.state.produced, 1, "no re-upload of the captured bytes");
        assert.equal(f.state.uploads, 1);
      } else {
        assert.equal(f.finals.length, 0);
        assert.equal(record.finalRequest, undefined);
        assert.equal(record.finalAcknowledged, undefined);
      }
    } finally { await f.close(); }
  });
}

it("#3727 M3 default deny: ordinary captureAndUpload never mints, even with every fact present", async () => {
  const { f, record } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "deny" });
    await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main" });
    assert.equal(f.finals.length, 0);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalRequest, undefined);
  } finally { await f.close(); }
});

for (const [name, closure, feature] of [
  ["closure object absent", "absent" as const, true],
  ["closure pending", () => ({ state: "pending" }), true],
  ["closure refused", () => ({ state: "refused", reason: "pin_refused" }), true],
  ["pinned with a foreign checksum", () => ({ state: "pinned", prerequisite_shas: [H], checksum: "c".repeat(64) }), true],
  ["pinned with other prerequisites", () => ({ state: "pinned", prerequisite_shas: [H2], checksum: undefined }), true],
  ["pinned with an unknown field", () => ({ state: "pinned", prerequisite_shas: [H], extra: true }), true],
  ["pinned with a reason", () => ({ state: "pinned", reason: "pin_unknown", prerequisite_shas: [H] }), true],
  ["malformed closure", () => "pinned", true],
  ["closure feature dropped", undefined, false],
] as const) {
  it(`#3727 M3 mint needs the exact pinned status: ${name}`, async () => {
    const { f, h, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      if (closure !== undefined) h.closure = typeof closure === "function"
        ? (s => { const v = (closure as (status: { checksum?: string }) => unknown)(s) as Record<string, unknown>; return typeof v === "object" && "checksum" in v && v.checksum === undefined ? { ...v, checksum: s.checksum } : v; })
        : closure;
      h.closureFeature = feature;
      await operate();
      assert.equal(f.finals.length, 0);
      assert.equal((await saved()).finalRequest, undefined);
    } finally { await f.close(); }
  });
}

it("#3727 M3 a held-eligible completed thin capture does not pre-empt held, and a same-pass held fallback mints later", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "completed";
    f.state.thin = true;
    const h = closureHarness(f, { features: CLOSURE_ONLY });
    // Held succeeds: the archive was only captured; exactly one held FINAL, no archive mint.
    await f.operate();
    assert.equal(f.finals.length, 1);
    assert.equal((f.finals[0]![3] as RecoveryFinalDisposition).kind, "held_publication");
    assert.equal(h.closureReads, 0, "a held-eligible completed run never reads closure status for a mint");
  } finally { await f.close(); }

  const g = await v2FrozenFixture("issue", true);
  try {
    g.state.status = "completed";
    closureHarness(g, { features: CLOSURE_ONLY });
    Object.assign(g.client, { publishHeld: async (_r: string, _g: number, tip: string) => ({ ok: true,
      body: { publication_id: "00000000-0000-4000-8000-000000000009", ref: `refs/uzi-held/${g.context.runId}/7`, tip, state: "refused", reason: "create_refused" } }) });
    await g.operate();
    assert.equal(g.finals.length, 1);
    assert.equal((g.finals[0]![3] as RecoveryFinalDisposition).kind, "archive", "fallback mints the thin archive FINAL");
    assert.equal(g.order.filter(x => x === "archive").length, 1);
    assert.equal(g.state.uploads, 1);
  } finally { await g.close(); }
});

for (const [name, publishHeld] of [
  ["malformed answer", async () => ({ ok: false, reason: "malformed_response" })],
  ["thrown transport error", async () => { throw new Error("connection lost"); }],
] as const) {
  it(`#3727 M3 a v2 publishHeld ${name} is an uncertain create: kept, no FINAL`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "failed";
      closureHarness(f, { features: [] });
      Object.assign(f.client, { publishHeld });
      await f.operate();
      const record = (await f.coordinator.inspect(f.context.runId))[0]!;
      assert.equal(record.heldCreateUncertain, true);
      assert.equal(f.finals.length, 0, "uncertain create keeps held authority and mints nothing");
    } finally { await f.close(); }
  });
}

it("#3727 M3 grant 2 from a new exact observation of a non-terminal run; an unreadable observation never grants", async () => {
  for (const readable of [true, false]) {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "paused";
      closureHarness(f, { features: [] });
      if (!readable) Object.assign(f.client, { getExactRecoveryHold: async () => { throw new Error("observation unavailable"); } });
      await f.operate();
      assert.equal(f.finals.length, readable ? 1 : 0, `readable=${readable}`);
    } finally { await f.close(); }
  }
});

it("#3727 M3 retained claim evaluates only grants 1 and 4, and execution still blocks the mint", async () => {
  for (const [name, features, executing, minted] of [
    ["executing, grant 4 present", CLOSURE_ONLY, true, false],
    ["not executing, grant 4 present", CLOSURE_ONLY, false, true],
    ["not executing, no grant", [] as string[], false, false],
  ] as const) {
    const f = await fixture(true);
    try {
      closureHarness(f, { features });
      const c = f.make(true, undefined, undefined, undefined, { isExecuting: () => executing });
      const record = await f.freeze();
      assert.ok(record);
      const outcome = await c.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim" });
      const saved = (await c.inspect("run-1"))[0]!;
      assert.equal(f.finals.length, minted ? 1 : 0, name);
      assert.equal(saved.state, "uploaded", name);
      assert.equal(saved.finalAcknowledged === true, minted, `${name} ${outcome.state}`);
      assert.equal(f.state.uploads, 1, name);
    } finally { await f.close(); }
  }
});

it("#3727 M3 composed: a retained claim captures during execution, then the ordinary frozen pass finalizes the same capture", async () => {
  const f = await fixture(true);
  try {
    closureHarness(f, { features: CLOSURE_ONLY });
    let executing = true;
    const c = f.make(true, undefined, undefined, undefined, { isExecuting: () => executing });
    const record = await f.freeze();
    assert.ok(record);
    // (1) Execution: capture and upload happen, but no FINAL is minted or sent.
    await c.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim" });
    const captured = (await c.inspect("run-1"))[0]!;
    assert.equal(captured.state, "uploaded");
    assert.equal(f.finals.length, 0, "no FINAL during execution");
    assert.equal(captured.finalRequest, undefined);
    assert.equal(captured.finalAcknowledged, undefined);
    assert.ok(captured.captureId);
    assert.equal(captured.selfContained, false);
    const producedBefore = f.state.produced;
    const uploadsBefore = f.state.uploads;
    assert.equal(producedBefore, 1);
    assert.equal(uploadsBefore, 1);
    // (2) The generation ends; the ordinary frozen pass finalizes the same server capture.
    executing = false;
    await c.operateFrozenInventory({ record, barePath: f.context.barePath, defaultBranch: "main" });
    const after = (await c.inspect("run-1"))[0]!;
    assert.equal(f.finals.length, 1);
    assert.equal((f.finals[0]![3] as RecoveryFinalDisposition).kind, "archive");
    assert.equal(after.captureId, captured.captureId, "the same server capture is finalized");
    // (3) The FINAL is acknowledged with no re-capture or re-upload.
    assert.equal(after.finalAcknowledged, true);
    assert.equal(f.state.produced, producedBefore);
    assert.equal(f.state.uploads, uploadsBefore);
  } finally { await f.close(); }
});

it("#3727 M3 a retained-claim capture that is not executing and held-v2 metadata is missing mints (grant 1)", async () => {
  const f = await fixture(true);
  try {
    closureHarness(f, { features: [], heldV2: true });
    const record = await f.freeze();
    assert.ok(record);
    await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim" });
    assert.equal(f.finals.length, 1);
  } finally { await f.close(); }
});

it("#3727 M3 lost thin ACK replays the saved identity with no new capture or upload once the closure status and the capability are gone", async () => {
  const { f, h, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    f.state.finalError = new Error("ACK lost");
    await operate();
    const first = await saved();
    assert.equal(f.finals.length, 1);
    assert.ok(first.finalRequest);
    assert.notEqual(first.finalAcknowledged, true);
    const request = structuredClone(first.finalRequest);
    // The saved FINAL needs none of: the closure status, the capability or the knob.
    h.closure = "absent"; h.closureFeature = false;
    Object.assign(f.client, { protocolFeatures: [] });
    f.state.finalError = undefined;
    await f.make(true).resumePending(undefined, [first]);
    const after = await saved();
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1]![3], f.finals[0]![3], "the same identity is replayed");
    assert.deepEqual(after.finalRequest, request);
    assert.equal(after.finalAcknowledged, true);
    assert.equal(after.captureId, first.captureId);
    assert.equal(f.state.produced, 1);
    assert.equal(f.state.uploads, 1);
    assert.equal(JSON.stringify(after).includes("closure"), false, "the grant is never journaled");
  } finally { await f.close(); }
});

it("#3727 thin journal survives feature rollback and roll-forward, with an optional actual pre-C2 reader", async t => {
  const { f, h, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    f.state.finalError = new Error("ACK lost");
    await operate();
    const first = await saved();
    assert.ok(first.finalRequest);
    assert.equal(first.finalAcknowledged, undefined);
    const recordPath = path.join(f.root, "journal", first.runId, first.captureId + ".json");
    const journal = await fs.readFile(recordPath);
    const bundle = await fs.readFile(first.bundlePath!);
    const requests = f.finals.length;
    h.closureFeature = false;
    h.closure = "absent";
    Object.assign(f.client, { protocolFeatures: [] });

    // This opt-in executes an unmodified released module from a detached checkout.
    // Ordinary CI still pins the MAC/persistence and API-feature rollback contract;
    // the named owner compatibility run supplies the actual historical reader.
    const modulePath = process.env.UZI_RECOVERY_COMPAT_READER;
    if (modulePath) {
      const { RecoveryCoordinator: OldCoordinator } = await import(pathToFileURL(modulePath).href);
      const old = new OldCoordinator({
        recoveryRoot: path.join(f.root, "journal"), workerToken: "local-worker-fixture",
        client: f.client, git: f.git, log: f.log, now: () => f.state.now,
        withInventorySourceBoundary: f.coordinator["withInventorySourceBoundary"],
      });
      assert.deepEqual(await old.inspect(first.runId), [first], "released reader must authenticate the unchanged journal");
      await old.resumePending();
      assert.equal(f.finals.length, requests, "pre-C2 reader cannot replay or mint the thin FINAL");
      assert.equal(f.state.pinDeletes, 0, "downgrade grants no pin cleanup");
      assert.deepEqual(await fs.readFile(recordPath), journal, "downgrade must not rewrite the journal");
      assert.deepEqual(await fs.readFile(first.bundlePath!), bundle);
      const bad = JSON.parse(journal.toString());
      bad.reason = "tampered without a new MAC";
      await fs.writeFile(recordPath, JSON.stringify(bad));
      assert.deepEqual(await old.inspect(first.runId), [], "old-reader positive must not bypass MAC validation");
      assert.deepEqual(await fs.readFile(first.bundlePath!), bundle);
      await fs.writeFile(recordPath, journal);
      t.diagnostic("actual pre-C2 reader authenticated the new journal, retained it, and rejected a MAC mutation");
    } else {
      t.diagnostic("actual historical reader not invoked; set UZI_RECOVERY_COMPAT_READER for the owner compatibility proof");
    }
    assert.deepEqual((await f.make(true).inspect(first.runId))[0], first);
    assert.deepEqual(await fs.readFile(recordPath), journal);
    f.state.finalError = undefined;
    await f.make(true).resumePending();
    const after = await saved();
    assert.deepEqual(after.finalRequest, first.finalRequest);
    assert.equal(after.finalAcknowledged, true, "roll-forward replays and records the original ACK");
    assert.equal(f.finals.length, requests + 1);
    assert.equal(f.state.produced, 1);
    assert.equal(f.state.uploads, 1);
    assert.deepEqual(await fs.readFile(first.bundlePath!), bundle);
  } finally { await f.close(); }
});

it("#3727 retained-claim grant 4 denies an unresolved held create even with a closure-only snapshot", async () => {
  const f = await fixture(true);
  try {
    closureHarness(f, { features: CLOSURE_ONLY });
    const record = await f.freeze();
    assert.ok(record);
    await patchAuthenticated(f, record, { heldCreateUncertain: true });
    const input = { record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim" as const };
    assert.equal(await f.coordinator["retainedClaimMint"](input), "deny", "uncertain creation denies both retained-claim grantors");
    await f.coordinator.captureAndUpload(input);
    const after = (await f.coordinator.inspect(record.runId))[0]!;
    assert.equal(after.heldCreateUncertain, true);
    assert.equal(after.finalRequest, undefined);
    assert.equal(after.finalAcknowledged, undefined);
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

it("#3727 an unaccepted expired thin FINAL replaces after a validated replaceable response, then mints under a fresh grant", async () => {
  const f = await fixture(true, os.tmpdir(), true);
  try {
    closureHarness(f, { features: CLOSURE_ONLY });
    const record = await f.freeze();
    assert.ok(record);
    f.state.finalError = new Error("unaccepted FINAL");
    await f.coordinator.operateFrozenInventory({ record, barePath: f.context.barePath, defaultBranch: "main" });
    const before = (await f.coordinator.inspect("run-1"))[0]!;
    assert.ok(before.finalRequest);
    const old = f.captures.get(f.reserveKeys[0]!)!;
    old.state = "expired";
    old.expires = "1970-01-01T00:00:00Z";
    const bundle = await fs.readFile(before.bundlePath!);
    let replaceableObserved = false;
    const reconcile = f.client.reconcileRecoveryCapture!;
    Object.assign(f.client, { reconcileRecoveryCapture: async (...args: Parameters<typeof reconcile>) => {
      const out = await reconcile(...args);
      if (out.outcome === "replaceable") {
        replaceableObserved = true;
      }
      return out;
    } });
    const getStatus = f.client.getRecoveryCaptureStatus;
    Object.assign(f.client, { getRecoveryCaptureStatus: async (run: string, id: string) => {
      assert.equal(replaceableObserved, true, "saved replay must not query status before the validated replaceable response");
      return getStatus(run, id);
    } });
    f.state.finalError = undefined;
    await f.make(true).resumePending();
    const replaced = (await f.coordinator.inspect("run-1"))[0]!;
    assert.equal(replaceableObserved, true);
    assert.equal(replaced.captureId, before.captureId);
    assert.notEqual(replaced.serverCaptureId, before.serverCaptureId);
    assert.equal(f.state.produced, 1);
    assert.equal(f.state.uploads, 2);
    assert.deepEqual(await fs.readFile(replaced.bundlePath!), bundle);
    // The ordinary frozen pass can evaluate grant 4 after replacement; the
    // fence is not itself authority and never reuses the old server identity.
    if (!replaced.finalAcknowledged) {
      await f.coordinator.operateFrozenInventory({ record: replaced, barePath: f.context.barePath, defaultBranch: "main" });
    }
    const after = (await f.coordinator.inspect("run-1"))[0]!;
    assert.equal(after.finalAcknowledged, true);
    assert.equal(after.finalRequest?.disposition.capture_id, replaced.serverCaptureId);
    assert.equal(f.state.uploads, 2);
  } finally { await f.close(); }
});

for (const response of ["retained", "malformed", "timeout"] as const) {
  it(`#3727 thin replacement refusal ${response} preserves the saved request and bytes`, async () => {
    const { f, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      f.state.finalError = new Error("not accepted");
      await operate();
      const before = await saved();
      const bundle = await fs.readFile(before.bundlePath!);
      Object.assign(f.client, { reconcileRecoveryCapture: async (run: string, id: string, req: { generation: number }) => {
        if (response === "timeout") throw new Error("timeout");
        return { run_id: run, capture_id: id, generation: req.generation,
          outcome: response === "retained" ? "retained" : "replaceable",
          ...(response === "retained" ? { reason: "capture_available" } : { final_receipt: {} }) };
      } });
      await f.make(true).resumePending();
      const after = await saved();
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(after.serverCaptureId, before.serverCaptureId);
      assert.equal(after.finalAcknowledged, undefined);
      assert.equal(f.state.uploads, 1);
      assert.equal(f.state.produced, 1);
      assert.deepEqual(await fs.readFile(after.bundlePath!), bundle);
    } finally { await f.close(); }
  });
}

for (const status of ["expired", "discarded", "read failure"] as const) {
  it(`#3727 saved thin FINAL sends first when capture status is ${status}`, async () => {
    const { f, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      f.state.finalError = new Error("ACK lost");
      await operate();
      const before = await saved();
      assert.ok(before.finalRequest);
      const getStatus = f.client.getRecoveryCaptureStatus;
      let reconciles = 0;
      let statusReads = 0;
      Object.assign(f.client, {
        getRecoveryCaptureStatus: async (run: string, id: string) => {
          statusReads++;
          if (status === "read failure") throw new Error("capture status unavailable");
          return { ...await getStatus(run, id), state: status, expires_at: "1970-01-01T00:00:00Z" };
        },
        reconcileRecoveryCapture: async () => { reconciles++; throw new Error("reconcile unavailable"); },
      });
      f.state.finalError = undefined;
      await f.make(true).resumePending();
      const after = await saved();
      assert.equal(f.finals.length, 2, "saved request must send before reconciliation, despite diagnostic status failure");
      assert.deepEqual(after.finalRequest, before.finalRequest);
      assert.equal(after.finalAcknowledged, true);
      assert.equal(reconciles, 0, "a successful replay ACK needs no reconciliation");
      assert.equal(statusReads, 0, "a diagnostic status lookup cannot delay or exhaust the saved replay's budget");
      assert.equal(f.state.uploads, 1);
      assert.equal(f.state.produced, 1);
    } finally { await f.close(); }
  });
}

for (const mutation of ["other prerequisite", "other source", "self-contained", "unreadable"] as const) {
  it(`#3727 M3 saved thin FINAL with a ${mutation} bundle header sends nothing and rewrites nothing`, async () => {
    const { f, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      f.state.finalError = new Error("ACK lost");
      await operate();
      const first = await saved();
      assert.equal(f.finals.length, 1);
      const bytes = await fs.readFile(first.bundlePath!);
      const text = bytes.toString("latin1");
      const mutated = mutation === "other prerequisite" ? text.replace(`-${H} `, `-${H2} `)
        : mutation === "other source" ? text.replace(`${first.sourceSha} refs`, `${H2} refs`)
        : mutation === "self-contained" ? text.replace(`-${H} retained dependency\n`, "")
        : "garbage";
      await fs.writeFile(first.bundlePath!, Buffer.from(mutated, "latin1"));
      f.state.finalError = undefined;
      f.state.now += 3_600_000;
      await f.make(true).resumePending(undefined, [first]);
      assert.equal(f.finals.length, 1);
      assert.deepEqual(await saved(), first);
    } finally { await f.close(); }
  });
}

it("#3727 M3 a saved thin FINAL replays through the first frozen branch under every deny (explicit deny mints nothing new)", async () => {
  const { f, operate, saved } = await closureFrozen({ features: CLOSURE_ONLY });
  try {
    f.state.finalError = new Error("ACK lost");
    await operate();
    const first = await saved();
    f.state.finalError = undefined;
    f.state.now += 3_600_000;
    await operate();
    assert.equal(f.finals.length, 2);
    assert.deepEqual(f.finals[1]![3], f.finals[0]![3]);
    assert.equal((await saved()).finalAcknowledged, true);
    assert.equal((await saved()).captureId, first.captureId);
  } finally { await f.close(); }
});

// ── #3727 C2 M3 rework: attested fallbacks only, one archive step per pass, origin, deny sites ─────
type V2Fixture = Awaited<ReturnType<typeof v2FrozenFixture>>;
const archiveFinals = (f: { finals: unknown[][] }) =>
  f.finals.filter(x => (x[3] as RecoveryFinalDisposition | undefined)?.kind === "archive").length;
const createRefused = (g: V2Fixture) => async (_run: string, _gen: number, tip: string) => ({ ok: true,
  body: { publication_id: "00000000-0000-4000-8000-000000000009", ref: `refs/uzi-held/${g.context.runId}/7`, tip,
    state: "refused", reason: "create_refused" } });

for (const status of ["completed", "failed"] as const) {
  for (const [name, tweak] of [
    ["the range resolver throws a transient error", { resolveCheckpointRange: async () => { throw new Error("transient"); } }],
    ["the range is unresolved", { resolveCheckpointRange: async () => null }],
    ["the scan is untrusted", { secretScanCheckpointRange: async () => ({ trusted: false, findings: [] }) }],
    ["the workflow check is unknown", { rangeTouchesWorkflows: async () => "unknown" }],
    ["preparation is unavailable", { checkpointPack: undefined }],
    ["the CI-config path list is unknown (a git failure)", { changedFilesNoRenames: async () => null }],
  ] as const) {
    it(`#3727 M3 grant 3 never mints on an unknown preparation result (${status}, ${name})`, async () => {
      const f = await v2FrozenFixture("issue", true);
      try {
        f.state.status = status;
        closureHarness(f, { features: CLOSURE_ONLY });
        Object.assign(f.git, tweak);
        await f.operate();
        const saved = (await f.coordinator.inspect(f.context.runId))[0]!;
        assert.equal(f.finals.length, 0, "no FINAL of any kind, hence no ACK");
        assert.equal(saved.finalRequest, undefined);
        assert.equal(saved.finalAcknowledged, undefined);
        assert.equal(f.order.includes("held"), false);
      } finally { await f.close(); }
    });
  }
}

for (const [name, tweak] of [
  ["secret_found", { secretScanCheckpointRange: async () => ({ trusted: true, findings: [{ rule: "fixture" }] }) }],
  ["workflow_change", { rangeTouchesWorkflows: async () => "touches" }],
  ["ci_config_guard", { changedFilesNoRenames: async () => [".custom-ci/a.yml"] }],
] as const) {
  it(`#3727 M3 grant 3 mints once on the deterministic local refusal ${name}`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "completed";
      closureHarness(f, { features: CLOSURE_ONLY });
      Object.assign(f.git, tweak);
      await f.operate();
      assert.equal(archiveFinals(f), 1);
      assert.equal(f.order.includes("held"), false);
      assert.equal(f.state.produced, 1);
      assert.equal(f.state.uploads, 1);
      assert.equal((await f.coordinator.inspect(f.context.runId))[0]?.finalAcknowledged, true);
    } finally { await f.close(); }
  });
}

for (const [name, response, minted] of [
  ["HTTP 500", { ok: false, reason: "http_error", httpStatus: 500 }, false],
  ["timeout without a status", { ok: false, reason: "timeout" }, false],
  ["malformed response", { ok: false, reason: "malformed_response" }, false],
  ["thrown error", "throw", false],
  ["HTTP 404 not-owned answer", { ok: false, reason: "http_404", httpStatus: 404 }, false],
  ["create_refused answer", "create_refused", true],
] as const) {
  it(`#3727 M3 v1 lane: a ${name} from publishHeld ${minted ? "is an attested fallback and mints" : "mints nothing"}`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      closureHarness(f, { features: [] });
      Object.assign(f.client, { hasHeldPublicationV2: () => false, publishHeld: response === "throw"
        ? async () => { throw new Error("connection lost"); }
        : response === "create_refused" ? createRefused(f) : async () => response });
      await f.coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" },
        { foreground: true, terminal: { status: "failed" } });
      assert.equal(archiveFinals(f), minted ? 1 : 0);
      assert.equal(f.state.produced, 1, "the archive is captured exactly once either way");
      if (!minted) assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalRequest, undefined);
    } finally { await f.close(); }
  });
}

// B2: only a bounded, non-transient HeldRefusal reason on 409/413/422 attests a fallback.
const HELD_REFUSAL_CASES: Array<[string, number]> = [
  ["not_failed", 409], ["excluded_origin", 409], ["generation_mismatch", 409], ["identity_changed", 409],
  ["hold_missing", 409], ["ci_config_guard", 409], ["unsupported", 422],
  ["pack_invalid", 422], ["tip_missing", 422], ["pack_too_large", 413],
];
const TRANSIENT_HELD_ANSWERS: Array<[string, { ok: false; reason: string; httpStatus: number }]> = [
  ["429 busy", { ok: false, reason: "busy", httpStatus: 429 }],
  ["409 busy", { ok: false, reason: "busy", httpStatus: 409 }],
  ["408 upload timeout", { ok: false, reason: "http_408", httpStatus: 408 }],
  ["400 body read", { ok: false, reason: "http_400", httpStatus: 400 }],
  ["401 auth race", { ok: false, reason: "http_401", httpStatus: 401 }],
  ["404 run not owned", { ok: false, reason: "http_404", httpStatus: 404 }],
  ["503 forge_unavailable", { ok: false, reason: "forge_unavailable", httpStatus: 503 }],
  ["409 with an unlisted reason", { ok: false, reason: "something_new", httpStatus: 409 }],
  ["500 carrying an allowlisted reason", { ok: false, reason: "ci_config_guard", httpStatus: 500 }],
  ["400 carrying an allowlisted reason", { ok: false, reason: "pack_invalid", httpStatus: 400 }],
];
for (const lane of ["v1", "v2"] as const) {
  const run = async (f: V2Fixture, answer: unknown) => {
    Object.assign(f.client, { publishHeld: async () => answer });
    if (lane === "v1") {
      Object.assign(f.client, { hasHeldPublicationV2: () => false });
      await f.coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" },
        { foreground: true, terminal: { status: "failed" } });
    } else await f.operate();
  };
  for (const [name, answer] of TRANSIENT_HELD_ANSWERS) {
    it(`#3727 M3 ${lane} lane: a transient or unlisted held answer (${name}) mints nothing`, async () => {
      const f = await v2FrozenFixture("issue", true);
      try {
        f.state.status = "failed";
        closureHarness(f, { features: lane === "v1" ? [] : CLOSURE_ONLY });
        await run(f, answer);
        assert.equal(archiveFinals(f), 0);
        assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.finalRequest, undefined);
      } finally { await f.close(); }
    });
  }
  for (const [reason, httpStatus] of HELD_REFUSAL_CASES) {
    it(`#3727 M3 ${lane} lane: the server-stated refusal ${reason} (HTTP ${httpStatus}) mints once`, async () => {
      const f = await v2FrozenFixture("issue", true);
      try {
        f.state.status = "failed";
        closureHarness(f, { features: lane === "v1" ? [] : CLOSURE_ONLY });
        await run(f, { ok: false, reason, httpStatus });
        assert.equal(archiveFinals(f), 1);
        assert.equal(f.state.produced, 1);
      } finally { await f.close(); }
    });
  }
}

it("#3727 M3 a deterministic local refusal followed by a failed proof no longer attests (v1 lane mints nothing)", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "failed";
    closureHarness(f, { features: [] });
    Object.assign(f.client, { hasHeldPublicationV2: () => false });
    let armed = false;
    const enumerate = (f.git as unknown as { enumerateOwedCandidates: (...a: unknown[]) => Promise<unknown> }).enumerateOwedCandidates;
    Object.assign(f.git, {
      secretScanCheckpointRange: async () => { armed = true; return { trusted: true, findings: [{ rule: "fixture" }] }; },
      enumerateOwedCandidates: async (...args: unknown[]) => {
        if (armed) { armed = false; throw new Error("proof failed after the refusal"); }
        return enumerate.apply(f.git, args);
      },
    });
    await f.coordinator.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" },
      { foreground: true, terminal: { status: "failed" } });
    assert.equal(armed, false, "the proof was reached and threw");
    assert.equal(archiveFinals(f), 0);
  } finally { await f.close(); }
});

it("#3727 M3 grant 3 does not repeat an archive step that already failed in the same pass", async () => {
  for (const [name, arrange, check] of [
    ["oversize bundle", (f: V2Fixture) => { f.state.oversized = true; }, (f: V2Fixture) => assert.equal(f.state.produced, 1, "produced once")],
    ["typed quota refusal", (f: V2Fixture) => { f.state.reserveError = new RequestError("POST", "/reserve", 429, JSON.stringify({ reason: "quota" })); },
      (f: V2Fixture) => assert.equal(f.reserves(), 1, "reserved once")],
  ] as const) {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "completed";
      closureHarness(f, { features: CLOSURE_ONLY });
      arrange(f);
      Object.assign(f.client, { publishHeld: createRefused(f) });
      await f.operate();
      check(f);
      assert.equal(f.finals.length, 0, name);
    } finally { await f.close(); }
  }
  // An uploaded thin capture without a FINAL (the earlier archive step only stopped short of the mint) mints once.
  const g = await v2FrozenFixture("issue", true);
  try {
    g.state.status = "completed";
    closureHarness(g, { features: CLOSURE_ONLY });
    Object.assign(g.client, { publishHeld: createRefused(g) });
    await g.operate();
    assert.equal(archiveFinals(g), 1);
    assert.equal(g.state.produced, 1);
    assert.equal(g.reserves(), 1);
    assert.equal(g.state.uploads, 1);
  } finally { await g.close(); }
});

const PRODUCER_ID = "maintenance-v1-00000000-0000-4000-8000-000000000001";
for (const [name, id, permit] of [
  ["ordinary control", undefined, undefined],
  ["producer-form id", PRODUCER_ID, undefined],
  ["producer-form id inside its live permit", PRODUCER_ID, true],
  ["producer-form id after the producer slot ended", PRODUCER_ID, false],
  ["malformed id", "maintenance-invalid", undefined],
  ["truncated reserved prefix", "maintenan", undefined],
] as const) {
  it(`#3727 M3 mint requirement 3, local origin: ${name}`, async () => {
    const { f, operate, saved } = await closureFrozen({ features: [] });
    try {
      await operate();
      const first = await saved();
      assert.equal(first.state, "uploaded");
      assert.equal(f.finals.length, 0);
      let target = first;
      if (id) { target = await issue3561Sibling(f, first, { captureId: id }); await fs.unlink(issue3561File(f, first)); }
      Object.assign(f.client, { protocolFeatures: CLOSURE_ONLY });
      const run = () => f.coordinator.captureAndUpload({ record: target, barePath: f.context.barePath, defaultBranch: "main", closureMint: "retained_claim" });
      if (permit === undefined) await run();
      else await (f.coordinator as unknown as { producerPermit: { run<T>(p: unknown, a: () => Promise<T>): Promise<T> } })
        .producerPermit.run({ captureIds: new Set([id]), live: () => permit }, run);
      assert.equal(f.finals.length, id === undefined ? 1 : 0);
    } finally { await f.close(); }
  });
}

for (const [name, mutate, minted] of [
  ["unchanged control", async () => {}, true],
  ["pack bytes changed under an intact header", async (file: string) => {
    const bytes = await fs.readFile(file); bytes[bytes.length - 1] = bytes[bytes.length - 1]! ^ 0xff; await fs.writeFile(file, bytes);
  }, false],
  ["bytes appended", async (file: string) => { await fs.appendFile(file, "x"); }, false],
] as const) {
  it(`#3727 M3 mint requirement 4, verifiedLocalCapture: ${name}`, async () => {
    const { f, operate, saved } = await closureFrozen({ features: [] });
    try {
      await operate();
      const first = await saved();
      assert.equal(first.state, "uploaded");
      await mutate(first.bundlePath!);
      Object.assign(f.client, { protocolFeatures: CLOSURE_ONLY });
      await operate();
      assert.equal(f.finals.length, minted ? 1 : 0);
    } finally { await f.close(); }
  });
}

for (const state of ["unsupported", "pending", "refused", "lost"] as const) {
  it(`#3727 M3 mint requirement 6: state ${state} with matching prerequisites and checksum, no reason, never mints`, async () => {
    const { f, h, operate } = await closureFrozen({ features: CLOSURE_ONLY });
    try {
      h.closure = s => ({ state, prerequisite_shas: [H], checksum: s.checksum });
      await operate();
      assert.equal(f.finals.length, 0);
    } finally { await f.close(); }
  });
}

it("#3727 M3 grant 3 sub-paths: an attested held-FINAL fallback and an uncertain create_refused grant; a bare 400 fallback and kept deny", async () => {
  type Mode = { held: "lost" | "400" | "ref_missing" | "ok" };
  const release400 = (f: V2Fixture, mode: Mode) => {
    const release = f.client.releaseRecoveryCustody as (...a: unknown[]) => Promise<unknown>;
    Object.assign(f.client, { releaseRecoveryCustody: async (...args: unknown[]) => {
      if ((args[3] as RecoveryFinalDisposition).kind === "held_publication") {
        f.finals.push(structuredClone(args));
        if (mode.held === "lost") throw new Error("FINAL answer lost");
        if (mode.held === "400") throw new RequestError("POST", "/release", 400, "unknown kind");
        if (mode.held === "ref_missing") return { run_id: f.context.runId, generation: args[1], released: false,
          holds_released: 0, retained: true, reason: "held_publication_ref_missing" };
      }
      return release(...args);
    } });
  };
  // created, then the release is definitively refused (ref missing, a HELD_FINAL_FALLBACK_REASONS member): minted.
  const a = await v2FrozenFixture("issue", true);
  try {
    a.state.status = "failed";
    closureHarness(a, { features: [] });
    release400(a, { held: "ref_missing" });
    await a.operate();
    assert.equal(archiveFinals(a), 1, "created then attested fallback");
  } finally { await a.close(); }
  // created, then a bare 400 (indistinguishable from a body-read or proxy 400): falls back, mints nothing.
  const a400 = await v2FrozenFixture("issue", true);
  try {
    a400.state.status = "failed";
    closureHarness(a400, { features: [] });
    release400(a400, { held: "400" });
    await a400.operate();
    assert.equal(archiveFinals(a400), 0, "created then unattested 400 fallback");
    assert.equal(a400.state.produced, 1, "the archive is still captured");
  } finally { await a400.close(); }
  // replayed held FINAL: an attested fallback mints; a bare 400 fallback and one that stays kept do not.
  for (const outcome of ["ref_missing", "400", "lost"] as const) {
    const b = await v2FrozenFixture("issue", true);
    try {
      b.state.status = "failed";
      closureHarness(b, { features: [] });
      const mode: Mode = { held: "lost" };
      release400(b, mode);
      await b.operate();
      assert.equal(archiveFinals(b), 0);
      assert.equal((await b.coordinator.inspect(b.context.runId))[0]!.finalRequest?.disposition.kind, "held_publication");
      mode.held = outcome;
      b.state.now += 3_600_000;
      await b.operate();
      assert.equal(archiveFinals(b), outcome === "ref_missing" ? 1 : 0, `replayed held ${outcome}`);
    } finally { await b.close(); }
  }
  // uncertain create, then the probe says "created" and the release is refused (ref missing): mints once;
  // with a bare 400 it mints nothing.
  for (const mode of ["ref_missing", "400"] as const) {
  const g = await v2FrozenFixture("issue", true);
  try {
    g.state.status = "failed";
    closureHarness(g, { features: [] });
    release400(g, { held: mode });
    let calls = 0;
    Object.assign(g.client, { publishHeld: async (run: string, gen: number, tip: string) => {
      if (++calls === 1) throw new Error("connection lost");
      return { ok: true, body: { publication_id: "00000000-0000-4000-8000-000000000009", ref: `refs/uzi-held/${run}/${gen}`, tip, state: "created" } };
    } });
    await g.operate();
    assert.equal((await g.coordinator.inspect(g.context.runId))[0]!.heldCreateUncertain, true);
    assert.equal(archiveFinals(g), 0);
    await g.operate();
    assert.equal(archiveFinals(g), mode === "ref_missing" ? 1 : 0, `uncertain create resolved to created, then release ${mode}`);
  } finally { await g.close(); }
  }
  // heldCreateUncertain, then create_refused: grants; any other answer keeps.
  for (const answer of ["create_refused", "pack_invalid", "other"] as const) {
    const c = await v2FrozenFixture("issue", true);
    try {
      c.state.status = "failed";
      closureHarness(c, { features: [] });
      let calls = 0;
      Object.assign(c.client, { publishHeld: async (run: string, gen: number, tip: string) => {
        if (++calls === 1) throw new Error("connection lost");
        if (answer === "create_refused") return createRefused(c)(run, gen, tip);
        if (answer === "pack_invalid") return { ok: false, reason: "pack_invalid", httpStatus: 400 };
        return { ok: true, body: { publication_id: "00000000-0000-4000-8000-000000000009", ref: `refs/uzi-held/${run}/${gen}`, tip, state: "pending" } };
      } });
      await c.operate();
      assert.equal((await c.coordinator.inspect(c.context.runId))[0]!.heldCreateUncertain, true);
      assert.equal(archiveFinals(c), 0);
      await c.operate();
      assert.equal(archiveFinals(c), answer === "create_refused" ? 1 : 0, `uncertain create answered ${answer}`);
    } finally { await c.close(); }
  }
});

// #5338: a lost first answer can hide an `excluded_origin` refusal; the probe that reads it back must
// archive, and no other refusal may.
for (const [name, answer, archived] of [
  ["excluded_origin", { ok: false, reason: "excluded_origin", httpStatus: 409 }, true],
  ["not_failed", { ok: false, reason: "not_failed", httpStatus: 409 }, false],
  ["generation_mismatch", { ok: false, reason: "generation_mismatch", httpStatus: 409 }, false],
  ["hold_missing", { ok: false, reason: "hold_missing", httpStatus: 409 }, false],
  ["excluded_origin on HTTP 500", { ok: false, reason: "excluded_origin", httpStatus: 500 }, false],
  ["excluded_origin without a status", { ok: false, reason: "excluded_origin" }, false],
] as const) {
  it(`#5338 a lost held answer then ${name} ${archived ? "archives the work" : "keeps it"}`, async () => {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "failed";
      closureHarness(f, { features: [] });
      let calls = 0;
      Object.assign(f.client, { publishHeld: async () => {
        if (++calls === 1) throw new Error("connection lost");
        return answer;
      } });
      await f.operate();
      assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.heldCreateUncertain, true);
      assert.equal(archiveFinals(f), 0);
      await f.operate();
      assert.equal(calls, 2, "the second pass only reads the create back");
      assert.equal(archiveFinals(f), archived ? 1 : 0);
      const saved = (await f.coordinator.inspect(f.context.runId))[0];
      if (archived) {
        assert.equal(f.state.uploads, 1, "the work reached the private archive");
        assert.equal(saved?.finalAcknowledged, true);
        assert.notEqual(saved?.heldCreateUncertain, true);
      } else {
        assert.equal(saved?.heldCreateUncertain, true, "the create stays unresolved");
        assert.equal(saved?.finalRequest, undefined);
      }
    } finally { await f.close(); }
  });
}

it("#3727 M3 grant 2: a non-code-publishing run kind grants, an unknown run_status does not", async () => {
  const a = await v2FrozenFixture("chat", true);
  try {
    a.state.status = "completed";
    closureHarness(a, { features: [] });
    await a.operate();
    assert.equal(archiveFinals(a), 1, "chat is not a code-publishing kind");
    assert.equal(a.order.includes("held"), false);
  } finally { await a.close(); }
  const b = await v2FrozenFixture("issue", true);
  try {
    b.state.status = "teleporting";
    closureHarness(b, { features: [] });
    await b.operate();
    assert.equal(b.finals.length, 0);
    assert.equal((await b.coordinator.inspect(b.context.runId))[0]!.state, "uploaded", "the capture itself still happens");
  } finally { await b.close(); }
});

it("#3727 M3 grant 1: an uncertain create with missing v2 metadata is kept, a certain one mints", async () => {
  for (const uncertain of [true, false]) {
    const f = await v2FrozenFixture("issue", true);
    try {
      f.state.status = "failed";
      closureHarness(f, { features: [] });
      await patchAuthenticated(f, f.record, { heldPolicy: undefined, ...(uncertain ? { heldCreateUncertain: true } : {}) });
      Object.assign(f.client, { publishHeld: async () => ({ ok: false, reason: "pack_invalid", httpStatus: 400 }) });
      await f.operate();
      assert.equal(archiveFinals(f), uncertain ? 0 : 1, `uncertain=${uncertain}`);
      if (uncertain) assert.equal(f.state.produced, 0);
    } finally { await f.close(); }
  }
});

it("#3727 M3 deny site: new production disallowed (saved-evidence-only) never mints, even with every grant fact", async () => {
  for (const savedOnly of [false, true]) {
    const { f, operate } = await closureFrozen({ features: [] });
    try {
      await operate();
      Object.assign(f.client, { protocolFeatures: CLOSURE_ONLY });
      const store = f.coordinator as unknown as { savedEvidenceOnly: { run<T>(s: unknown, a: () => Promise<T>): Promise<T> } };
      if (savedOnly) await store.savedEvidenceOnly.run({ signal: new AbortController().signal, entries: 0, bytes: 0, exhausted: false }, operate);
      else await operate();
      assert.equal(f.finals.length, savedOnly ? 0 : 1, `savedOnly=${savedOnly}`);
    } finally { await f.close(); }
  }
});

it("#3727 M3 deny site: resumeInventory's archive fallback after a refused held FINAL captures but never mints", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "failed";
    closureHarness(f, { features: CLOSURE_ONLY });
    const release = f.client.releaseRecoveryCustody as (...a: unknown[]) => Promise<unknown>;
    let mode: "lost" | "400" = "lost";
    Object.assign(f.client, { releaseRecoveryCustody: async (...args: unknown[]) => {
      if ((args[3] as RecoveryFinalDisposition).kind === "held_publication") {
        f.finals.push(structuredClone(args));
        throw mode === "lost" ? new Error("FINAL answer lost") : new RequestError("POST", "/release", 400, "unknown kind");
      }
      return release(...args);
    } });
    await f.operate();
    const pending = (await f.coordinator.inspect(f.context.runId))[0]!;
    assert.equal(pending.finalRequest?.disposition.kind, "held_publication");
    mode = "400";
    f.state.now += 3_600_000;
    await f.make(true).resumePending(undefined, [pending]);
    const after = (await f.coordinator.inspect(f.context.runId))[0]!;
    assert.equal(after.finalRequest, undefined);
    assert.equal(after.state, "uploaded", "the archive fallback captured");
    assert.equal(archiveFinals(f), 0, "and minted nothing");
  } finally { await f.close(); }
});

it("#3727 M3 deny site: the no-held-attempt exit (no publishHeld) captures but never mints", async () => {
  const f = await v2FrozenFixture("issue", true);
  try {
    f.state.status = "failed";
    closureHarness(f, { features: CLOSURE_ONLY });
    Object.assign(f.client, { publishHeld: undefined });
    await f.operate();
    assert.equal((await f.coordinator.inspect(f.context.runId))[0]!.state, "uploaded");
    assert.equal(f.finals.length, 0);
  } finally { await f.close(); }
});

function restrictionBarrier() {
  let release!: () => void;
  const promise = new Promise<void>(resolve => { release = resolve; });
  return { promise, release };
}

async function restrictionWriteFixture(lane: "mint" | "ACK" = "mint") {
  const setup = await closureFrozen({ features: CLOSURE_ONLY });
  const { f, record, operate, saved } = setup;
  if (lane === "ACK") {
    f.state.finalError = new Error("save request");
    await operate();
  } else {
    await f.coordinator.captureAndUpload({ record, barePath: f.context.barePath, defaultBranch: "main", closureMint: "deny" });
  }
  const negative = closureRestrictions(f, record.sourceSha), before = await saved();
  const write = () => f.coordinator["writeRestrictionCheckedRecord"](before, cur => lane === "ACK"
    ? { ...cur, finalAcknowledged: true }
    : { ...cur, finalRequest: { disposition: { kind: "archive", capture_id: cur.serverCaptureId!,
      source_sha: cur.sourceSha, coverage_digest: cur.coverageDigest! } } });
  return { ...setup, negative, before, write };
}

for (const lane of ["mint", "ACK"] as const) {
  it(`M2 C2 journal wait consumes current negative evidence for ${lane}`, async () => {
    const { f, record, negative, before, write, saved } = await restrictionWriteFixture(lane);
    const entered = restrictionBarrier(), release = restrictionBarrier(), queued = restrictionBarrier();
    const lock = f.coordinator["withJournalLock"].bind(f.coordinator);
    const holder = lock(record.runId, async () => { entered.release(); await release.promise; });
    await entered.promise;
    Object.assign(f.coordinator, { withJournalLock: (...args: Parameters<typeof lock>) => {
      queued.release(); return lock(...args);
    } });
    const pending = write();
    try {
      await queued.promise;
      negative.blocked = true;
    } finally { release.release(); await holder; }
    try {
      await pending;
      assert.deepEqual(await saved(), before, "unchanged capture bytes cannot excuse newly blocked restrictions");
    } finally { await f.close(); }
  });
}

it("M2 C2 bare wait reads current negative evidence after J acquisition", async () => {
  const { f, before, negative, write, saved } = await restrictionWriteFixture();
  const cache = new GitCache(f.root, nullLogger(), undefined, testGitCacheOptions());
  const entered = restrictionBarrier(), release = restrictionBarrier(), queued = restrictionBarrier();
  const holder = cache.withBareLock(f.context.barePath, async () => { entered.release(); await release.promise; });
  await entered.promise;
  const consume = (f.git as Pick<RecoveryBundleProducer, "readRemediationRestrictionFacts" | "withRemediationRestrictionFacts">).withRemediationRestrictionFacts!;
  Object.assign(f.git, { withRemediationRestrictionFacts: (...args: Parameters<typeof consume>) => {
    queued.release(); return cache.withBareLock(f.context.barePath, () => consume(...args));
  } });
  const pending = write();
  try {
    await queued.promise;
    negative.blocked = true;
  } finally { release.release(); await holder; }
  try {
    await pending;
    assert.deepEqual(await saved(), before);
  } finally { await f.close(); }
});

it("M2 C2 B excludes negative writers through journal completion and existing J->B cleanup drains", async () => {
  const { f, write, saved } = await restrictionWriteFixture("ACK");
  const cache = new GitCache(f.root, nullLogger(), undefined, testGitCacheOptions());
  const consume = (f.git as Pick<RecoveryBundleProducer, "readRemediationRestrictionFacts" | "withRemediationRestrictionFacts">).withRemediationRestrictionFacts!;
  Object.assign(f.git, { withRemediationRestrictionFacts: (...args: Parameters<typeof consume>) =>
    cache.withBareLock(f.context.barePath, () => consume(...args)) });
  const entered = restrictionBarrier(), release = restrictionBarrier();
  const persist = f.coordinator["writeRecordUnlocked"].bind(f.coordinator);
  Object.assign(f.coordinator, { writeRecordUnlocked: async (...args: Parameters<typeof persist>) => {
    entered.release(); await release.promise; await persist(...args);
  } });
  const pending = write();
  await entered.promise;
  let negativeWriter = false, cleanup = false;
  const sibling = cache.withBareLock(f.context.barePath, async () => { negativeWriter = true; });
  Object.assign(f.git, { cleanupRecoveryGeneration: async () =>
    cache.withBareLock(f.context.barePath, async () => { cleanup = true; return "retained"; }) });
  const retirement = f.coordinator["forgetGenerationWithinCycle"](f.context.runId, f.context.generation);
  try {
    await new Promise<void>(resolve => setImmediate(resolve));
    assert.equal(negativeWriter, false);
    assert.equal(cleanup, false);
  } finally { release.release(); }
  try {
    await Promise.all([pending, sibling, retirement]);
    assert.ok((await saved()).finalRequest);
    assert.equal(negativeWriter, true);
    assert.equal(cleanup, true);
  } finally { await f.close(); }
});

for (const stop of ["abort", "deadline"] as const) {
  it(`M2 C2 ${stop} during bare consumption prevents late journal writes`, async () => {
    const { f, before, write, saved } = await restrictionWriteFixture();
    const entered = restrictionBarrier(), release = restrictionBarrier();
    const consume = (f.git as Pick<RecoveryBundleProducer, "readRemediationRestrictionFacts" | "withRemediationRestrictionFacts">).withRemediationRestrictionFacts!;
    Object.assign(f.git, { withRemediationRestrictionFacts: async (...args: Parameters<typeof consume>) => {
      entered.release(); await release.promise; return consume(...args);
    } });
    let mono = 0;
    const budget = new MaintenanceBudget(1000, () => mono), controller = new AbortController();
    const pending = MaintenanceBudget.runOwned(controller.signal, () => MaintenanceBudget.run(budget, write));
    const rejected = assert.rejects(pending, stop === "abort" ? /owner stopped/ : /maintenance deadline/);
    try {
      await entered.promise;
      if (stop === "abort") controller.abort(new Error("owner stopped"));
      else mono = 1000;
    } finally { release.release(); }
    try {
      await rejected;
      assert.deepEqual(await saved(), before);
    } finally { budget.dispose(); await f.close(); }
  });
}

for (const refusal of ["unknown", "persistence", "missing-callback"] as const) {
  it(`M2 C2 atomic write holds on ${refusal}`, async () => {
    const { f, negative, before, write, saved } = await restrictionWriteFixture();
    try {
      if (refusal === "unknown") negative.relation = "unknown";
      if (refusal === "persistence") negative.unavailable = true;
      if (refusal === "missing-callback") delete (f.git as Pick<RecoveryBundleProducer, "readRemediationRestrictionFacts" | "withRemediationRestrictionFacts">).withRemediationRestrictionFacts;
      await write();
      assert.deepEqual(await saved(), before);
    } finally { await f.close(); }
  });
}

it("M2 C2 atomic journal persistence error propagates and releases J and B", async () => {
  const { f, before, write, saved } = await restrictionWriteFixture();
  const persist = f.coordinator["writeRecordUnlocked"].bind(f.coordinator);
  Object.assign(f.coordinator, { writeRecordUnlocked: async () => { throw new Error("journal unavailable"); } });
  try {
    await assert.rejects(write(), /journal unavailable/);
    assert.deepEqual(await saved(), before);
    Object.assign(f.coordinator, { writeRecordUnlocked: persist });
    await write();
    assert.ok((await saved()).finalRequest);
  } finally { await f.close(); }
});

// ── Issue #4140: the held POST is not bound by the held-preparation clock ─────────────────────
// A completed ci_fix record is re-driven through the REAL WorkerClient.publishHeld over a real socket
// to an emulated route (held-route-emulator.ts). The preparation clock is scaled by a forward-only
// performance.now offset (MaintenanceBudget's default clock), advanced inside the fixture's last
// preparation step so the current budget has R_4140 left; the emulated API then takes
// D_4140 = 4 R to answer. No production seam is used.
const R_4140 = 1000, D_4140 = 4000;

/** Forward-only offset on MaintenanceBudget's default clock; undone by the test context at test end. */
function scaledClock4140(t: TestContext) {
  const real = performance.now.bind(performance);
  let offset = 0;
  t.mock.method(performance, "now", () => real() + offset);
  return { advance(ms: number) { assert.ok(ms >= 0, "the scaled clock only moves forward"); offset += ms; } };
}

async function held4140(t: TestContext, opts: { status?: string; thin?: boolean } = {}) {
  const kind: PositiveOwedCandidateContext["kind"] = "ci_fix";
  const emu = await startHeldRouteEmulator();
  const f = await v2FrozenFixture(kind, true);
  t.after(async () => { await emu.close(); await f.close(); });
  f.state.status = opts.status ?? "completed";
  f.state.thin = opts.thin ?? true;
  // The incident is the CURRENT generation: the exact hold's current_claim_generation equals the frozen
  // record's generation (v2FrozenFixture defaults ownGeneration to a superseded 8 against the record's 7).
  f.state.ownGeneration = 7;
  const real = emu.client;
  Object.assign(f.client, { publishHeld: (...args: Parameters<typeof real.publishHeld>) => real.publishHeld(...args) });
  let leaveMs: number | undefined;
  let clock: ReturnType<typeof scaledClock4140> | undefined;
  const pack = Reflect.get(f.git, "checkpointPack") as (...args: unknown[]) => Promise<unknown>;
  Object.assign(f.git, { checkpointPack: async (...args: unknown[]) => {
    if (leaveMs !== undefined && clock) {
      const budget = MaintenanceBudget.current();
      assert.ok(budget, "held preparation runs under a MaintenanceBudget");
      const left = budget.remainingMs();
      if (left > leaveMs) clock.advance(left - leaveMs);
    }
    return pack(...args);
  } });
  return {
    f, emu,
    /** From now on, the last preparation step leaves the current budget `ms` of its clock. */
    scaleClock(ms: number) { clock ??= scaledClock4140(t); leaveMs = ms; },
    record: async () => (await f.coordinator.inspect(f.context.runId)).find(r => r.captureId === f.record.captureId),
  };
}
type Held4140 = Awaited<ReturnType<typeof held4140>>;

const forgeUnavailable = { kind: "status", status: 503, reason: "forge_unavailable" } as const;
const heldKind = (final: unknown[] | undefined) => (final?.[3] as RecoveryFinalDisposition | undefined)?.kind;

function closedEarly4140(emu: HeldRouteEmulator): string {
  return emu.closedBeforeAnswer().map(r => `request ${r.seq} (${r.empty ? "probe" : "create"}) closed ${r.closedBeforeAnswer!.elapsedMs} ms after its full body, unanswered`).join("; ");
}

it("#4140 R1 an interrupted preparation then a slow healthy API completes one create, read-back, held FINAL and ack", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  const runId = f.context.runId;

  // Pass 1: the runner source boundary refuses (an execution tail is present). Nothing is sent.
  const boundary = f.make("runner");
  f.runnerState().executionTails.set(runId, new Promise<void>(() => undefined));
  await boundary.operateFrozenInventory({ record: f.record, barePath: f.context.barePath, defaultBranch: "main" });
  assert.ok(f.logs.some(l => l.source_boundary_reason === "execution_tail_present"), "the boundary reported execution_tail_present");
  assert.equal(emu.requests.length, 0, "a refused boundary sends nothing");
  // The archive-first thin capture of a completed run is independent of the source boundary; its FINAL is not.
  assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1); assert.equal(f.finals.length, 0);
  assert.equal((await h.record())?.heldCreateUncertain, undefined);
  f.runnerState().executionTails.delete(runId);

  // Pass 2: the API's preparation is interrupted before any invocation (503 forge_unavailable, no marker).
  emu.mode = forgeUnavailable;
  const second = await f.operate();
  assert.equal(second.held, "kept");
  const afterSecond = (await h.record())!;
  assert.equal(afterSecond.heldCreateUncertain, true, "an unanswered-by-created V2 create stays uncertain");
  assert.equal(afterSecond.finalRequest, undefined, "no held FINAL");
  assert.equal(f.finals.length, 0, "no thin archive FINAL is minted for an uncertain create");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status]), [[false, 503]]);
  assert.equal(emu.markers.size, 0);
  const producedAfterSecond = f.state.produced, uploadsAfterSecond = f.state.uploads;
  assert.equal(producedAfterSecond, 1); assert.equal(uploadsAfterSecond, 1);

  // Pass 3: the remote is healthy but the API takes D = 4R to prepare; preparation has R of its clock left.
  emu.mode = { kind: "created" };
  emu.prepareDelayMs = D_4140;
  h.scaleClock(R_4140);
  const thirdResult = await settled4140(() => f.operate());
  await emu.idle();

  // The regression: the POST must not be cancelled by the preparation clock while the API is still working.
  assert.deepEqual(emu.closedBeforeAnswer(), [],
    `closedBeforeAnswer: the held create request was closed early (preparation budget leaked onto the POST): ${closedEarly4140(emu)}${"error" in thirdResult ? `; the pass then threw: ${String(thirdResult.error)}` : ""}`);
  assert.ok("ok" in thirdResult, "the pass completes instead of throwing");
  assert.equal(thirdResult.ok.held, "acked");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status]), [[false, 503], [true, 422], [false, 200]],
    "one 503 create, one empty probe (pack_invalid), exactly one full create");
  assert.equal(emu.createsReachingMarker(), 1);
  assert.equal(emu.markers.size, 1);
  const creates = emu.requests.filter(r => !r.empty);
  assert.equal(creates[0]!.packSha256, creates[1]!.packSha256, "the same frozen pack bytes are sent again");
  for (const r of emu.requests) {
    assert.equal(r.tip, f.record.sourceSha); assert.equal(r.generation, 7); assert.equal(r.coverage, f.record.coverageDigest);
  }
  assert.equal(f.state.produced, producedAfterSecond, "no extra archive capture");
  assert.equal(f.state.uploads, uploadsAfterSecond, "no extra archive upload");
  assert.equal(f.finals.length, 1);
  assert.equal(heldKind(f.finals[0]), "held_publication");
  assert.deepEqual(f.committedReceipts.get(7), {
    kind: "held_publication", publication_id: EMULATED_PUBLICATION_ID,
    source_sha: f.record.sourceSha, coverage_digest: f.record.coverageDigest,
  });
  assert.equal(f.state.open, false, "the exact hold was acknowledged");
  const saved = await h.record();
  assert.ok(saved === undefined || (saved.finalAcknowledged === true && saved.heldCreateUncertain !== true));
});

it("#4140 m3 a completed journal for a held-guarded generation is re-sent while the hold is open, then retires once the held FINAL is acknowledged", async t => {
  // Real: Worker.sweepPendingTerminals, Outbox, RunRunner.protectRecoveryTerminalDeps / recoveryInventoryPending,
  // RecoveryCoordinator and the frozen held publication (operateFrozenInventory -> publishHeld -> held_publication
  // FINAL). Faked: the server (fixture client). The completed body has no persisted completion receipt.
  const { outbox, root } = await mkSweepOutbox();
  t.after(() => fs.rm(root, { recursive: true, force: true }));
  const f = await v2FrozenFixture("ci_fix", true, { outbox });
  t.after(() => f.close());
  f.state.status = "completed";
  f.state.thin = true;
  f.state.ownGeneration = 7;
  const runId = f.context.runId;
  const reportsSent: string[] = [];
  const authorityReads: number[] = [];
  const retiredNotices: number[] = [];
  Object.assign(f.client, {
    // The server answers the replayed report as already completed (the 409-terminal shape).
    reportState: async (run: string) => { reportsSent.push(run); return { applied: false, status: "completed" }; },
    // A pending-state authority requires every exact hold discarded; this hold is open, then released by the
    // held publication FINAL (which acknowledges the record, so authority is not consulted afterwards).
    hasRecoveryRetirementAuthority: async (_run: string, generation: number) => { authorityReads.push(generation); return false; },
    capturePublicationCompletionRetirement: () => ({}),
    releaseRetiredPublicationCompletion: (_run: string, generation: number) => { retiredNotices.push(generation); },
  });
  const boundary = f.make("runner");
  const runner = f.runnerState() as unknown as RunRunner;
  assert.equal(outbox.hasPendingTerminal(runId, 7), false);
  assert.equal((await outbox.journalTerminal(runId, 7, "finalize", 0, { status: "completed", claim_generation: 7 })).journaled, true);
  assert.equal(await boundary.hasPersistedCompletionReceipt(runId, 7), false, "the completed body has no persisted completion receipt");
  const journalFile = path.join(root, "outbox", runId, "terminal-7.json");
  const journalBytes = () => fs.readFile(journalFile);
  const original = await journalBytes();

  const worker = new Worker({ maxConcurrentRuns: 1, pollIntervalMs: 0, httpTimeoutMs: 1000,
    gapFillMax: 100, outboxTerminalMaxBytes: 64 * 1024 } as Config,
    f.client as unknown as WorkerClient, runner, {} as ChatRunner, {} as JudgeRunner, {} as ReviewRunner, nullLogger(),
    () => ({ ok: true, missing: [] }), outbox, new Map(), undefined) as unknown as {
      sweepPendingTerminals(signal?: AbortSignal): Promise<void>;
    };

  // The exact guarded hold is open: every heartbeat sweep re-sends, and the journal stays pending and unchanged.
  for (let sweep = 1; sweep <= 3; sweep++) {
    await worker.sweepPendingTerminals();
    assert.equal(reportsSent.length, sweep, "each sweep re-sends the completed report once");
    assert.equal(outbox.hasPendingTerminal(runId, 7), true);
    assert.deepEqual(await journalBytes(), original, "journal bytes are unchanged");
    assert.equal(await runner.recoveryInventoryPending(runId, 7), true, "the open guarded hold forbids retirement");
    assert.equal(f.state.open, true);
    assert.equal(f.finals.length, 0);
    assert.equal(f.state.pinDeletes, 0);
  }
  assert.ok(authorityReads.length > 0, "the real custody-authority check was consulted and refused");
  assert.deepEqual(retiredNotices, [], "nothing was retired, so no retirement was announced");

  // The held publication settles the hold: held_publication FINAL, exact-hold ack.
  const settled = await f.operate();
  assert.equal(settled.held, "acked");
  assert.equal(f.finals.length, 1);
  assert.equal(heldKind(f.finals[0]), "held_publication");
  assert.equal(f.state.open, false, "the exact hold was released");
  assert.equal((await f.coordinator.inspect(runId))[0]!.finalAcknowledged, true);
  assert.equal(await runner.recoveryInventoryPending(runId, 7), false, "the acknowledged generation no longer pends");
  assert.equal(outbox.hasPendingTerminal(runId, 7), true, "FINAL alone does not retire the journal");

  // The next sweep re-sends one last time and retires the journal; the redundant report loop then ends.
  const beforeRetire = reportsSent.length;
  await worker.sweepPendingTerminals();
  assert.equal(reportsSent.length, beforeRetire + 1, "the retiring sweep sends the report one last time");
  assert.equal(outbox.hasPendingTerminal(runId, 7), false);
  assert.deepEqual(outbox.listPendingTerminals(), []);
  assert.deepEqual(retiredNotices, [7], "the authorized retirement is announced exactly once");
  for (let sweep = 0; sweep < 3; sweep++) await worker.sweepPendingTerminals();
  assert.equal(reportsSent.length, beforeRetire + 1, "no further reports after retirement");
  assert.equal(f.finals.length, 1, "no second FINAL");
});

/** Run an operation that may either settle or reject; the control pins which one. */
async function settled4140<T>(action: () => Promise<T>): Promise<{ ok: T } | { error: unknown }> {
  return action().then(ok => ({ ok }), error => ({ error }));
}

async function expectKeptUncertain4140(h: Held4140, expectedClosed = 1) {
  const { f, emu } = h;
  await emu.idle();
  const saved = (await h.record())!;
  assert.equal(saved.heldCreateUncertain, true, "custody and uncertainty are kept");
  assert.equal(saved.finalRequest, undefined);
  assert.equal(saved.finalAcknowledged, undefined);
  assert.equal(f.finals.length, 0, "no FINAL of any kind");
  assert.equal(emu.closedBeforeAnswer().length, expectedClosed);
  assert.equal(emu.markers.size, 0, "an aborted create never reached the API's invocation point");
  assert.equal(f.state.open, true);
}

it("#4140 C1 a persistent API outage keeps custody and uncertainty and mints nothing", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  emu.mode = forgeUnavailable;
  for (let pass = 0; pass < 3; pass++) assert.equal((await f.operate()).held, "kept");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status]),
    [[false, 503], [true, 422], [false, 503], [true, 422], [false, 503]]);
  await expectKeptUncertain4140(h, 0);
  assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1);
});

it("#4140 C4 an empty probe answered forge_unavailable keeps uncertainty and sends no create", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  emu.mode = forgeUnavailable;
  await f.operate();
  emu.emptyWithoutMarker = { status: 503, reason: "forge_unavailable" };
  assert.equal((await f.operate()).held, "kept");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status]), [[false, 503], [true, 503]]);
  await expectKeptUncertain4140(h, 0);
  assert.equal(f.state.produced, 1);
});

it("#4140 C2a a genuinely shorter inherited budget still aborts the held POST", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  emu.mode = { kind: "created" };
  emu.prepareDelayMs = 6000;
  // The injected clock never moves: only the budget's own timer (1500 ms) ends it, and it is the budget that
  // is genuinely inherited from the caller, so it must reach the POST.
  const mono = 0;
  const budget = new MaintenanceBudget(1500, () => mono);
  try {
    const result = await settled4140(() => MaintenanceBudget.run(budget, () => f.operate()));
    assert.ok("error" in result, "the inherited deadline ends the pass");
  } finally { budget.dispose(); }
  await expectKeptUncertain4140(h);
  assert.ok(emu.closedBeforeAnswer()[0]!.closedBeforeAnswer!.elapsedMs < 5000, "closed by the inherited budget, not by the API answering");
});

it("#4140 C2b an aborted caller signal ends the held POST", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  const caller = new AbortController();
  emu.mode = { kind: "created" };
  emu.prepareDelayMs = 6000;
  emu.onBodyComplete = () => caller.abort();
  const outcome = await f.coordinator.operateFrozenInventory({
    record: f.record, barePath: f.context.barePath, defaultBranch: "main", signal: caller.signal,
  });
  assert.equal(outcome.held, "kept");
  await expectKeptUncertain4140(h);
  assert.ok(emu.closedBeforeAnswer()[0]!.closedBeforeAnswer!.elapsedMs < 5000);
});

it("#4140 C2c an owned-pass abort ends the held POST", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  const owned = new AbortController();
  emu.mode = { kind: "created" };
  emu.prepareDelayMs = 6000;
  emu.onBodyComplete = () => owned.abort();
  const result = await settled4140(() => MaintenanceBudget.runOwned(owned.signal, () => f.operate()));
  if ("ok" in result) assert.equal(result.ok.held, "kept");
  await expectKeptUncertain4140(h);
  assert.ok(emu.closedBeforeAnswer()[0]!.closedBeforeAnswer!.elapsedMs < 5000);
});

it("#4140 C3 a lost reply after an applied create reconciles on the next pass with one create", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  emu.mode = { kind: "lost_reply" };
  assert.equal((await f.operate()).held, "kept");
  assert.equal((await h.record())!.heldCreateUncertain, true);
  assert.equal(emu.markers.size, 1, "the create applied before the reply was lost");
  assert.equal(f.finals.length, 0);
  const second = await f.operate();
  assert.equal(second.held, "acked");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status, r.answered?.state]),
    [[false, undefined, undefined], [true, 200, "created"]], "the probe read the marker back; no second create");
  assert.equal(emu.createsReachingMarker(), 1);
  assert.equal(f.finals.length, 1);
  assert.equal(heldKind(f.finals[0]), "held_publication");
  assert.equal(f.state.produced, 1); assert.equal(f.state.uploads, 1);
  assert.equal(f.state.open, false);
});

it("#4140 C5 a stated ci_config_guard refusal clears this pass's uncertainty and is attested", async t => {
  const h = await held4140(t, { status: "failed", thin: false });
  const { f, emu } = h;
  emu.mode = { kind: "status", status: 409, reason: "ci_config_guard" };
  await f.operate();
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status, r.answered?.reason]), [[false, 409, "ci_config_guard"]]);
  assert.notEqual((await h.record())?.heldCreateUncertain, true, "the stated refusal clears the uncertainty set for this send");
  assert.equal(emu.markers.size, 0);
  assert.equal(f.finals.length, 1, "attested: the archive fallback mints its FINAL");
  assert.equal(heldKind(f.finals[0]), "archive");
});

it("#4140 C5 a stated ci_config_guard refusal never clears an earlier uncertainty", async t => {
  const h = await held4140(t);
  const { f, emu } = h;
  await patchAuthenticated(f, f.record, { heldCreateUncertain: true });
  emu.mode = { kind: "status", status: 409, reason: "ci_config_guard" };
  assert.equal((await f.operate()).held, "kept");
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status, r.answered?.reason]),
    [[true, 422, "pack_invalid"], [false, 409, "ci_config_guard"]]);
  await expectKeptUncertain4140(h, 0);
  assert.equal(f.state.produced, 0);
});

it("#4140 C5 a validated 200 create_refused on the full create clears uncertainty and is attested", async t => {
  const h = await held4140(t, { status: "failed", thin: false });
  const { f, emu } = h;
  emu.mode = { kind: "refused" };
  await f.operate();
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status, r.answered?.state, r.answered?.reason]),
    [[false, 200, "refused", "create_refused"]]);
  assert.notEqual((await h.record())?.heldCreateUncertain, true);
  assert.equal(f.finals.length, 1);
  assert.equal(heldKind(f.finals[0]), "archive");
});

it("#4140 C5 a validated 200 create_refused read back by the probe clears uncertainty and is attested", async t => {
  const h = await held4140(t, { status: "failed", thin: false });
  const { f, emu } = h;
  await patchAuthenticated(f, f.record, { heldCreateUncertain: true });
  emu.seedMarker(f.context.runId, 7, "refused");
  await f.operate();
  assert.deepEqual(emu.requests.map(r => [r.empty, r.answered?.status, r.answered?.state]), [[true, 200, "refused"]]);
  assert.notEqual((await h.record())?.heldCreateUncertain, true);
  assert.equal(emu.createsReachingMarker(), 0);
  assert.equal(f.finals.length, 1);
  assert.equal(heldKind(f.finals[0]), "archive");
});

// issue #4481 review: the seal awaits git I/O, so a residue latch that lands during it must stop the POST.
for (const lane of ["archive", "held_publication"] as const) {
  it(`#4481 a residue latch landing during the refusal seal sends no ${lane} FINAL`, async () => {
    const { latchResidueQuarantine, resetResidueQuarantineForTests } = await import("../src/residue-quarantine.js");
    try {
      if (lane === "archive") {
        const { f, before } = await pendingReceiptFixture();
        try {
          Object.assign(f.git, {
            refusalReleaseGate: async () => ({ kind: "none" }),
            sealRefusalRelease: async () => {
              latchResidueQuarantine({ cause: "fixture", site: "cleanup" }, nullLogger());
              return "sealed";
            },
          });
          const finals = f.finals.length;
          await f.make().resumePending(undefined, [before]);
          assert.equal(f.finals.length, finals, "no release POST once the worker is latched");
          resetResidueQuarantineForTests();
          const after = (await f.coordinator.inspect("run-1"))[0]!;
          assert.equal(after.finalAcknowledged, undefined);
          assert.deepEqual(after.finalRequest, before.finalRequest);
        } finally { await f.close(); }
      } else {
        const { f, record, saved } = await closureFrozen({ features: CLOSURE_ONLY });
        try {
          closureRestrictions(f, record.sourceSha);
          const publication = "00000000-0000-4000-8000-000000000009";
          f.state.finalError = new Error("save held request");
          await f.coordinator.releaseHeldPublication(record, publication);
          f.state.finalError = undefined;
          assert.equal((await saved()).finalRequest?.disposition.kind, "held_publication");
          Object.assign(f.git, {
            refusalReleaseGate: async () => ({ kind: "none" }),
            sealRefusalRelease: async () => {
              latchResidueQuarantine({ cause: "fixture", site: "cleanup" }, nullLogger());
              return "sealed";
            },
          });
          const finals = f.finals.length;
          assert.equal(await f.coordinator.releaseHeldPublication(record, publication), "kept");
          assert.equal(f.finals.length, finals, "no held release POST once the worker is latched");
          assert.equal((await saved()).finalAcknowledged, undefined);
        } finally { await f.close(); }
      }
    } finally { resetResidueQuarantineForTests(); }
  });
}

// issue #4481 review: an exact already-accepted saved FINAL is recovered before the (ineligible) refusal gate.
const INELIGIBLE_GATE = { refusalReleaseGate: async () => ({ kind: "ineligible", reason: "refusal history incomplete" }) };
const HOLD_ID = "00000000-0000-4000-8000-000000000007";
const REPO_ID = "00000000-0000-4000-8000-000000000008";

it("#4481 an accepted saved archive FINAL is acknowledged without a POST while the refusal gate is ineligible", async () => {
  const { f, before } = await pendingReceiptFixture();
  try {
    Object.assign(f.git, INELIGIBLE_GATE);
    f.committedReceipts.set(before.generation!, Object.freeze(structuredClone(before.finalRequest!.disposition)));
    const reconcile = f.client.reconcileRecoveryCapture!;
    let reconciles = 0;
    f.client.reconcileRecoveryCapture = async (...args) => { reconciles++; return reconcile(...args); };
    const finals = f.finals.length;
    await f.make().resumePending(undefined, [before]);
    assert.equal(reconciles, 1);
    assert.equal(f.finals.length, finals, "nothing is POSTed");
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
  } finally { await f.close(); }
});

for (const answer of ["different receipt", "retained", "replaceable"] as const) {
  it(`#4481 a ${answer} reconcile answer under an ineligible gate keeps the record untouched and POSTs nothing`, async () => {
    const { f, before } = await pendingReceiptFixture();
    try {
      Object.assign(f.git, INELIGIBLE_GATE);
      let reconciles = 0;
      f.client.reconcileRecoveryCapture = async (run, id, request) => {
        reconciles++;
        const base = { run_id: run, capture_id: id, generation: request.generation };
        if (answer === "retained") return { ...base, outcome: "retained", reason: "capture_failure_requires_attention" };
        if (answer === "replaceable") return { ...base, outcome: "replaceable" };
        return { ...base, outcome: "accepted", final_receipt: { ...before.finalRequest!.disposition, source_sha: H2 } } as never;
      };
      const finals = f.finals.length;
      await f.make().resumePending(undefined, [before]);
      assert.equal(reconciles, 1, "the accepted-only recovery asked once");
      assert.equal(f.finals.length, finals);
      assert.deepEqual((await f.coordinator.inspect("run-1"))[0], before, "no reason, hold reopen or rewrite");
    } finally { await f.close(); }
  });
}

it("#4481 without a saved FINAL an ineligible gate stays gated and asks nothing", async () => {
  const { f, before } = await pendingReceiptFixture(false);
  try {
    assert.equal(before.finalRequest, undefined);
    Object.assign(f.git, INELIGIBLE_GATE);
    let reconciles = 0;
    const reconcile = f.client.reconcileRecoveryCapture!;
    f.client.reconcileRecoveryCapture = async (...args) => { reconciles++; return reconcile(...args); };
    const finals = f.finals.length;
    await f.make().resumePending(undefined, [before]);
    assert.equal(reconciles, 0);
    assert.equal(f.finals.length, finals);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

for (const kind of ["held_publication", "settled"] as const) {
  for (const observed of ["exact receipt", "different receipt", "open"] as const) {
    it(`#4481 a saved ${kind} FINAL with ${observed} observed hold under an ineligible gate`, async () => {
      const { f, before } = await pendingReceiptFixture();
      try {
        const disposition = kind === "held_publication"
          ? { kind, publication_id: "00000000-0000-4000-8000-000000000009", source_sha: before.sourceSha, coverage_digest: before.coverageDigest! }
          : { kind, coverage_digest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" };
        const evidence = kind === "settled" ? "publication" : undefined;
        await patchAuthenticated(f, before, { finalRequest: { disposition, ...(evidence ? { evidence } : {}) } as never,
          exactHoldBinding: { holdId: HOLD_ID, repoId: REPO_ID },
          ...(kind === "settled" ? { originalRoots: [], coverageDigest: disposition.coverage_digest } : {}) });
        const record = (await f.coordinator.inspect("run-1"))[0]!;
        Object.assign(f.git, INELIGIBLE_GATE);
        Object.assign(f.client, {
          getExactRecoveryHold: async () => ({
            run_id: "run-1", hold_id: HOLD_ID, repo_id: REPO_ID, generation: 7,
            state: observed === "open" ? "open" : "released",
            original_worker_id: "original", original_worker_identity: "original", inventory_guarded: true,
            run_status: "failed", current_claim_generation: 7, claim_released: true,
            ...(observed === "open" ? { live_worker_id: "original", live_run_id: "run-1" } : {
              release_evidence: evidence ?? "archive",
              final_receipt: observed === "exact receipt" ? structuredClone(disposition) : { ...disposition, coverage_digest: "e".repeat(64) },
            }),
          }),
        });
        const finals = f.finals.length;
        await f.make().resumePending(undefined, [record]);
        assert.equal(f.finals.length, finals, "nothing is POSTed");
        const after = (await f.coordinator.inspect("run-1"))[0]!;
        assert.equal(after.finalAcknowledged, observed === "exact receipt" ? true : undefined);
        assert.deepEqual(after.finalRequest, record.finalRequest);
      } finally { await f.close(); }
    });
  }
}

// issue #4481 m3 review: the settled/held lane of the accepted-FINAL recovery drives recoverAcceptedFinalBeforeGate directly,
// because every other way of reaching it is stopped upstream (settledRefusesWork / finalHoldAllowsReplay) before the lane.
async function settledLaneFixture(receiptDigest = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855") {
  const { f, before } = await pendingReceiptFixture();
  const disposition = { kind: "settled" as const, coverage_digest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" };
  const settlement = {
    run_id: "run-1", hold_id: HOLD_ID, repo_id: REPO_ID, generation: 7, state: "released",
    original_worker_id: "original", original_worker_identity: "original", inventory_guarded: true,
    run_status: "failed", current_claim_generation: 7, claim_released: true,
    release_evidence: "publication", final_receipt: { ...disposition, coverage_digest: receiptDigest },
  };
  // The record already carries the observed settlement (heldOperationState returns "settled" for it without a receipt check).
  await patchAuthenticated(f, before, { finalRequest: { disposition, evidence: "publication" } as never,
    exactHoldBinding: { holdId: HOLD_ID, repoId: REPO_ID }, holdSettlement: settlement as never,
    originalRoots: [], coverageDigest: disposition.coverage_digest });
  const record = (await f.coordinator.inspect("run-1"))[0]!;
  Object.assign(f.git, INELIGIBLE_GATE);
  const rec = f.make();
  const lane = (prove: () => Promise<boolean>) =>
    (Reflect.get(rec, "recoverAcceptedFinalBeforeGate") as (r: RecoveryRecord, p: () => Promise<boolean>) => Promise<unknown>).call(rec, record, prove);
  return { f, rec, lane };
}

it("#4481 settled lane control: the exact settled receipt and a proven-inactive run are acknowledged without a POST", async () => {
  const { f, lane } = await settledLaneFixture();
  try {
    const finals = f.finals.length;
    assert.equal(await lane(async () => true), "acked");
    assert.equal(f.finals.length, finals);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, true);
  } finally { await f.close(); }
});

it("#4481 settled lane: a settlement carrying a different receipt than the saved FINAL is not acknowledged", async () => {
  const { f, lane } = await settledLaneFixture("e".repeat(64));
  try {
    const finals = f.finals.length;
    assert.equal(await lane(async () => true), undefined);
    assert.equal(f.finals.length, finals);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

it("#4481 settled lane: an unproven source is not acknowledged", async () => {
  const { f, lane } = await settledLaneFixture();
  try {
    assert.equal(await lane(async () => false), undefined);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
  } finally { await f.close(); }
});

it("#4481 settled lane: an active run is not acknowledged", async () => {
  const { f, rec, lane } = await settledLaneFixture();
  try {
    Reflect.set(rec, "inactiveInventory", async () => false);
    assert.equal(await lane(async () => true), undefined);
    assert.equal((await f.coordinator.inspect("run-1"))[0]!.finalAcknowledged, undefined);
  } finally { await f.close(); }
});
