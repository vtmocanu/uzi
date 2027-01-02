import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { Worker } from "../src/worker.js";
import { CODEX_PHASE_MODELS_CAPABILITY } from "../src/lead-config-report.js";
import fs from "node:fs";
import { createHash } from "node:crypto";
import { probeCodexRuntime, CODEX_PROBE_EXPECTATION } from "../src/codex/codex-runtime-probe.js";
import { resolveCodexHarnessAvailability } from "../src/codex/codex-capability.js";
import path from "node:path";
import os from "node:os";
import { Outbox } from "../src/outbox.js";
import type { Executor, RunContext } from "../src/executor.js";
import { api, client, fx, gitlabClaim, fakeGitlab, runnerWith, installHarness, deferred, worktreeDirFor } from "./runner-harness.js";
import { commitInTree } from "./runner-codex-sinks-fixture.js";
import { nullLogger } from "./helpers.js";
import type { Config } from "../src/config.js";
import type { WorkerClient } from "../src/client.js";
import { RequestError } from "../src/client.js";
import type { RunRunner } from "../src/runner.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { JobRunner } from "../src/job-runner.js";
import type { ReviewRunner } from "../src/review-runner.js";
import type { ClaimResponse, ChatClaimResponse, WorkerStats } from "../src/protocol.js";
import { CODEX_COMPLETION_INTERLOCK_CAPABILITY, CODEX_CUSTOM_MODEL_CAPABILITY, CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY, CODEX_RUNTIME_V3_CAPABILITY, CODEX_RUNTIME_V4_CAPABILITY } from "../src/codex/codex-runtime-probe.js";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import { StatsCollector } from "../src/stats.js";
import { recordingLogger } from "./helpers.js";

// These run-lane / chat-lane tests never claim a judge run, so a no-op JudgeRunner
// stub satisfies the Worker constructor (the judge lane has its own test file).
const noJudge = { execute: async () => {} } as unknown as JudgeRunner;

// Likewise a no-op ReviewRunner: these tests never claim a diff-review run (a `task`
// claim with review_target_run_id set); the review lane has its own test file.
const noReview = { execute: async () => {} } as unknown as ReviewRunner;

// PRD #1296 M3: after registering, worker.run() calls runner.resumePendingRecoveries()
// once (the restart-safe recovery sweep). The stub RunRunners below are cast from partial
// literals, so this no-op field keeps that call from throwing on a fake that only defines
// `execute`. It never asserts anything — the resume sweep has its own coverage in the
// recovery-coordinator / producer tests.
const noResumeRecoveries = { resumePendingRecoveries: async () => {} };

// PRD #92 M3: the real boot toolchain preflight would fail on this (non-image) test host
// (no /opt/uzi-toolchain, no baked go/gcc on PATH), so the concurrency/semaphore tests
// inject a passing preflight; the dedicated preflight-gate test below drives a failing one.
const okPreflight = () => ({ ok: true, missing: [] as string[] });

// The worker runs the RUN lane and the CHAT lane as two independent, concurrent
// claim loops (PRD #39 Decision 4). This proves they actually run at the same time
// (not one-after-the-other) while sharing the Logger and WorkerClient — the
// concurrency the audit signs off on. Scrubbing correctness itself is covered by
// the log/redact suites; here the point is safe concurrent use of the collaborators.

const tick = (ms = 2): Promise<void> => new Promise((r) => setTimeout(r, ms));

function fakeConfig(over: Partial<Config> = {}): Config {
  return {
    workerName: "w1",
    workerTemplate: "base",
    pollIntervalMs: 1,
    heartbeatIntervalMs: 5,
    chatPollMs: 1,
    chatSessions: 1,
    maxConcurrentRuns: 1,
    dockerWiring: {},
    ...over,
  } as unknown as Config;
}

/** A runRunner whose execute parks each run until `release` aborts (runs carry no
 *  shutdown signal, so a test controls completion out-of-band). Records peak
 *  concurrency and per-run start/end so the slot semaphore is observable. */
function parkingRunRunner(release: AbortSignal, hooks: {
  onStart?: (claim: ClaimResponse) => void;
  onEnd?: (claim: ClaimResponse) => void;
} = {}): { runner: RunRunner; peak: () => number; active: () => number } {
  let active = 0;
  let peak = 0;
  const runner = {
    ...noResumeRecoveries,
    execute: async (claim: ClaimResponse) => {
      active++;
      peak = Math.max(peak, active);
      hooks.onStart?.(claim);
      await new Promise<void>((r) => {
        if (release.aborted) return r();
        release.addEventListener("abort", () => r(), { once: true });
      });
      active--;
      hooks.onEnd?.(claim);
    },
  } as unknown as RunRunner;
  return { runner, peak: () => peak, active: () => active };
}

/** A client whose run lane always has another queued run (unique ids) and whose
 *  chat lane is idle. Counts claimRun calls so a test can prove no claim is made
 *  while at capacity. */
function endlessRunClient(): { client: WorkerClient; claimCalls: () => number } {
  let claimCalls = 0;
  const client = {
    register: async () => ({}),
    heartbeat: async () => {},
    claimRun: async (): Promise<ClaimResponse | null> => {
      claimCalls++;
      return { run_id: `run-${claimCalls}` } as unknown as ClaimResponse;
    },
    claimChat: async (): Promise<ChatClaimResponse | null> => null,
  } as unknown as WorkerClient;
  return { client, claimCalls: () => claimCalls };
}

describe("M2 serial Worker real completion custody", () => {
  installHarness();

  it("M2 serial frees capacity one after unresolved hold and omits it from real heartbeat leases", async (t) => {
    const first = gitlabClaim(28161, {
      claim_generation: 7, config: { completion_contract_version: 1, contract_revision: 1 },
    });
    const second = gitlabClaim(28162, { claim_generation: 8 });
    api.setRegisterProtocolFeatures(["active_run_snapshot", "heartbeat_outbox", "claim_generation_fence"]);
    api.registerNonce = "33333333-0000-4000-8000-000000000003";
    api.setCompletionPermitResponse(false);
    api.completionHoldWire.set(first.run_id, (res) => { res.writeHead(200); res.end(""); });
    api.ownershipWire.set(first.run_id, (res) => {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({
        status: "running", claim_generation: 7, hold_reason: null, claim_released: false,
      }));
    });
    const outbox = new Outbox({
      root: path.join(fx.dataDir, "outbox"), log: nullLogger(),
      runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
      retentionMs: 7 * 86_400_000,
    });
    await outbox.init();
    const registry = new ActiveRunRegistry(() => outbox.listPendingTerminals(),
      () => client.workerOutboxMaxPending);
    const remove = t.mock.method(registry, "remove");
    const secondStarted = deferred();
    const releaseSecond = deferred();
    let firstSignal: AbortSignal | undefined;
    let firstHeld: boolean | undefined;
    let finalizeBytes!: Buffer;
    const finalizePath = path.join(fx.dataDir, "outbox", first.run_id, "finalize-7.json");
    let secondExecuting = false;
    const factory = (runId: string) => ({
      executor: {
        run: async (ctx: RunContext) => {
          if (runId === first.run_id) {
            firstSignal = ctx.signal;
            commitInTree(ctx.worktreePath, "M2-worker.txt", "retained work\n");
            assert.equal((await outbox.journalFinalize(first.run_id, 7)).written, true);
            finalizeBytes = fs.readFileSync(finalizePath);
            firstHeld = await ctx.enterCompletionHold!("M2 worker unresolved completion");
            return { branch: ctx.branch, completionHeld: { reason: "M2 worker unresolved completion" } };
          }
          secondExecuting = true;
          secondStarted.resolve();
          await releaseSecond.promise;
          return { branch: ctx.branch, pausedAt: { completedCount: 0, total: 1 } };
        },
      } as Executor,
    });
    const { gitlab } = fakeGitlab();
    const run = runnerWith(factory, gitlab, undefined, undefined, {
      outbox, activeRuns: registry, completionHoldReconcileTimeoutMs: 5_000,
    });
    const controller = new AbortController();
    const worker = new Worker(fakeConfig({ dataDir: fx.dataDir, heartbeatIntervalMs: 10, chatSessions: 0 }),
      client, run, { execute: async () => {} } as unknown as ChatRunner,
      noJudge, noReview, nullLogger(), okPreflight, outbox, undefined, registry,
      undefined, undefined, undefined, undefined,
      (dataDir) => new StatsCollector({ dataDir, processRss: () => 64 * 1024 * 1024 }));
    api.enqueueClaim(first);
    api.enqueueClaim(second);
    const done = worker.run(controller.signal);
    // A test timeout does not unwind the body's finally; this cleanup still stops the worker.
    t.after(async () => {
      controller.abort();
      releaseSecond.resolve();
      await done.catch(() => {});
    });
    try {
      // Event-driven readiness: a worker that exits first fails at once; --test-timeout bounds a hang.
      await Promise.race([secondStarted.promise, done.then(() => { throw new Error("worker exited before the second claim"); })]);
      assert.ok(secondExecuting, "the second real executor begins with capacity one");
      assert.equal(firstHeld, true, "the first executor retained unresolved completion custody");
      assert.equal(run.isExecuting(first.run_id), false, "the first execute has settled");
      assert.deepEqual(fs.readFileSync(finalizePath), finalizeBytes, "existing finalize evidence survives execute settlement");
      assert.equal(registry.has(first.run_id), false);
      assert.ok(remove.mock.calls.some((call) => call.arguments[0] === first.run_id), JSON.stringify({ first: first.run_id, removed: remove.mock.calls.map((call) => call.arguments), states: api.states }));
      assert.equal(registry.has(second.run_id), true);
      assert.equal(api.completionHoldRequests.length, 1);
      assert.equal(api.completionHoldRequests[0]!.body.claim_generation, 7);
      assert.match(String(api.completionHoldRequests[0]!.body.head), /^[a-f0-9]{40}$/);
      assert.ok(api.ownershipRequests.includes(first.run_id), "the real reconciliation read reached the network");
      assert.ok(fs.existsSync(worktreeDirFor(28161)));
      assert.deepEqual(outbox.listPendingTerminals(), []);
      assert.deepEqual(outbox.listPendingFinalizes(), [{ run_id: first.run_id, claim_generation: 7 }],
        "local finalize evidence is distinct from a terminal journal");
      await outbox.drainRun(first.run_id, async (messages, generation) => {
        await client.postMessages(first.run_id, messages, generation);
      });
      assert.equal(outbox.depthFor(first.run_id)?.pendingMessages ?? 0, 0);
      assert.equal(outbox.depthFor(first.run_id)?.pendingTerminal ?? 0, 0);
      const afterDrain = api.heartbeatBodies.length;
      for (let i = 0; i < 500 && api.heartbeatBodies.length === afterDrain; i++) await tick(10);
      const heartbeat = api.heartbeatBodies[afterDrain];
      assert.ok(heartbeat, "a subsequent production heartbeat reached FakeApi");
      const snapshot = heartbeat.active_snapshot as {
        register_nonce: string; active: Array<{ run_id: string; terminal_pending: boolean }>;
        pending_overflow: boolean;
      };
      assert.equal(snapshot.register_nonce, api.registerNonce);
      assert.ok(snapshot.active.some((entry) => entry.run_id === second.run_id));
      assert.ok(snapshot.active.every((entry) => entry.run_id !== first.run_id && !entry.terminal_pending));
      assert.equal(snapshot.pending_overflow, false);
      assert.ok(!((heartbeat.outbox ?? []) as Array<{ run_id: string }>).some((entry) => entry.run_id === first.run_id));
      run.shutdown();
      assert.equal(firstSignal?.aborted, false, "shutdown cannot abort the removed first flight");
      assert.ok(!api.states.some((s) => s.runId === first.run_id && ["failed", "completed", "cancelled"].includes(s.body.status)));
    } finally {
      controller.abort();
      releaseSecond.resolve();
      await done;
    }
  });
});

describe("Worker — concurrent run + chat lanes (Decision 4)", () => {
  it("executes a run and a chat session concurrently, sharing logger + client", async () => {
    const controller = new AbortController();
    const events: string[] = [];
    let ranRun = false;
    let ranChat = false;

    // The run's execute parks on a gate the chat's execute releases: if the two lanes
    // were sequential (the run fully before the chat), the run would deadlock here.
    let releaseRun!: () => void;
    const runGate = new Promise<void>((r) => (releaseRun = r));

    let gaveRun = false;
    let gaveChat = false;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (gaveRun) return null;
        gaveRun = true;
        return { run_id: "run-1" } as unknown as ClaimResponse;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => {
        if (gaveChat) return null;
        gaveChat = true;
        return { run_id: "chat-1" } as unknown as ChatClaimResponse;
      },
    } as unknown as WorkerClient;

    const { logger } = recordingLogger(); // shared across both lanes
    const runRunner = {
      ...noResumeRecoveries,
      execute: async () => {
        events.push("run:start");
        logger.addSecret("run-secret-000000"); // concurrent shared-registry mutation
        await runGate; // wait for the chat lane to prove it is running
        ranRun = true;
        events.push("run:end");
      },
    } as unknown as RunRunner;
    const chatRunner = {
      execute: async () => {
        events.push("chat:start");
        logger.addSecret("chat-secret-000000");
        ranChat = true;
        releaseRun();
        events.push("chat:end");
      },
    } as unknown as ChatRunner;

    const worker = new Worker(fakeConfig(), client, runRunner, chatRunner, noJudge,
      noReview, logger, okPreflight);
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && !(ranRun && ranChat); i++) await tick();
    controller.abort();
    await done;

    assert.ok(ranRun && ranChat, "both lanes executed");
    assert.ok(
      events.indexOf("chat:start") < events.indexOf("run:end"),
      "the chat session started before the run finished — the lanes ran concurrently",
    );
  });

  it("honors WORKER_CHAT_SESSIONS as the concurrent chat ceiling", async () => {
    const controller = new AbortController();
    let peak = 0;
    let active = 0;
    let claimed = 0;

    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async () => null, // run lane idle
      claimChat: async (): Promise<ChatClaimResponse | null> => {
        claimed++;
        return { run_id: `chat-${claimed}` } as unknown as ChatClaimResponse; // always more available
      },
    } as unknown as WorkerClient;

    // Each chat blocks until the worker shuts down (as a real parked chat would),
    // so the slots stay full and the ceiling is observable.
    const chatRunner = {
      execute: async (_claim: ChatClaimResponse, signal?: AbortSignal) => {
        active++;
        peak = Math.max(peak, active);
        await new Promise<void>((r) => {
          if (signal?.aborted) return r();
          signal?.addEventListener("abort", () => r(), { once: true });
        });
        active--;
      },
    } as unknown as ChatRunner;
    const runRunner = { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner;

    const worker = new Worker(fakeConfig({ chatSessions: 2 }), client, runRunner, chatRunner, noJudge,
      noReview, recordingLogger().logger, okPreflight);
    const done = worker.run(controller.signal);
    for (let i = 0; i < 300 && active < 2; i++) await tick();
    // Give the loop extra ticks to (wrongly) over-fill if the ceiling were not honored.
    for (let i = 0; i < 20; i++) await tick();
    assert.strictEqual(peak, 2, "never more than WORKER_CHAT_SESSIONS chats run at once");
    controller.abort(); // shutdown aborts the parked chats → clean drain
    await done;
  });
});

// The heartbeat loop self-reports container stats (PRD #49 M1): each tick collects a
// sample and passes it to client.heartbeat. On this (non-Linux) test host the cgroup
// files are absent, so the collector uses its process fallback — enough to prove the
// wiring: the heartbeat receives a well-formed WorkerStats.
describe("Worker — heartbeat carries a resource sample (PRD #49 M1)", () => {
  it("passes a collected WorkerStats to client.heartbeat", async () => {
    const controller = new AbortController();
    const seen: (WorkerStats | undefined)[] = [];
    const client = {
      register: async () => ({}),
      heartbeat: async (stats?: WorkerStats) => {
        seen.push(stats);
      },
      claimRun: async (): Promise<ClaimResponse | null> => null,
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;

    // issue #1863: the RSS read is stubbed (the default reads the proc filesystem, which the
    // Landlock test sandbox denies); the rest of the collector is the real one.
    const worker = new Worker(fakeConfig(), client, { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner, {} as unknown as ChatRunner, noJudge,
      noReview, recordingLogger().logger, okPreflight, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
      (dataDir) => new StatsCollector({ dataDir, processRss: () => 64 * 1024 * 1024 }));
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && seen.length === 0; i++) await tick();
    controller.abort();
    await done;

    const stats = seen.find((s) => s !== undefined);
    assert.ok(stats, "the heartbeat received a stats sample");
    assert.ok(stats.source === "cgroup" || stats.source === "process", "source is a valid enum");
    assert.ok(Number.isFinite(stats.mem_bytes) && stats.mem_bytes >= 0, "mem_bytes is a non-negative number");
  });
});

// The RUN lane's slot semaphore (PRD #42 M2, Decision 1): the loop executes up to
// WORKER_MAX_CONCURRENT_RUNS runs as tracked promises, slot-before-claim, releasing
// a slot only when its run settles. These are worker-level unit tests with a faked
// RunRunner — the real plan-gate/executor path is covered in runner-plan-gate.test.ts
// and its sibling runner-*.test.ts files (split out of runner.test.ts 2026-08-03); here
// the subject is purely the semaphore (cap, backoff, release, drain).
describe("Worker — RUN lane slot semaphore (PRD #42 M2)", () => {
  it("runs up to WORKER_MAX_CONCURRENT_RUNS concurrently, logs at capacity, and does not claim while full", async () => {
    const controller = new AbortController();
    const release = new AbortController();
    const { client, claimCalls } = endlessRunClient();
    const { runner, peak, active } = parkingRunRunner(release.signal);
    const { logger, lines } = recordingLogger();

    // chatRunner unused: the chat lane always claims null here, so execute is never called.
    const worker = new Worker(fakeConfig({ maxConcurrentRuns: 2 }), client, runner, {} as unknown as ChatRunner, noJudge,
      noReview, logger, okPreflight);
    const done = worker.run(controller.signal);

    for (let i = 0; i < 500 && active() < 2; i++) await tick();
    // Extra polls: if the cap were not honored the loop would keep claiming and
    // over-fill; slot-before-claim stops claimRun at exactly the cap.
    for (let i = 0; i < 40; i++) await tick();

    assert.strictEqual(peak(), 2, "never more than WORKER_MAX_CONCURRENT_RUNS runs at once");
    assert.strictEqual(claimCalls(), 2, "no claim is made while every slot is full (slot-before-claim)");
    assert.ok(
      lines.some((l) => (l as { msg?: string }).msg === "run lane at capacity, deferring claim"),
      "an at-capacity line is logged for saturation observability",
    );

    release.abort(); // let both parked runs finish
    controller.abort();
    await done;
  });

  it("at the default cap of 1 runs the lane serially with no at-capacity log (identical to pre-#42)", async () => {
    const controller = new AbortController();
    const release = new AbortController();
    const order: string[] = [];
    let served = 0;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (served >= 2) return null;
        served++;
        return { run_id: `run-${served}` } as unknown as ClaimResponse;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
    const { runner, peak } = parkingRunRunner(release.signal, {
      onStart: (c) => order.push(`start:${c.run_id}`),
      onEnd: (c) => order.push(`end:${c.run_id}`),
    });
    const { logger, lines } = recordingLogger();

    const worker = new Worker(fakeConfig({ maxConcurrentRuns: 1 }), client, runner, {} as unknown as ChatRunner, noJudge,
      noReview, logger, okPreflight);
    const done = worker.run(controller.signal);

    // run-1 parks holding the only slot; run-2 must NOT start until run-1 frees it.
    for (let i = 0; i < 200 && order.length < 1; i++) await tick();
    for (let i = 0; i < 40; i++) await tick();
    assert.deepStrictEqual(order, ["start:run-1"], "run-2 does not start while the single slot is held");
    assert.strictEqual(peak(), 1, "cap 1 never runs two runs at once");

    release.abort(); // run-1 finishes → run-2 takes the freed slot
    for (let i = 0; i < 300 && order.length < 4; i++) await tick();
    assert.deepStrictEqual(
      order,
      ["start:run-1", "end:run-1", "start:run-2", "end:run-2"],
      "runs execute strictly serially at cap 1",
    );
    assert.ok(
      !lines.some((l) => (l as { msg?: string }).msg === "run lane at capacity, deferring claim"),
      "the default cap logs no at-capacity line (output identical to pre-#42)",
    );

    controller.abort();
    await done;
  });

  it("releases the slot after a claim error and after an execute throw", async () => {
    const controller = new AbortController();
    const executed: string[] = [];
    // Claim sequence: a claim error (no slot taken), then a run whose execute throws
    // (its slot must release), then a run that must still find a free slot.
    const steps: Array<() => ClaimResponse | null> = [
      () => { throw new Error("claim boom"); },
      () => ({ run_id: "throws" }) as unknown as ClaimResponse,
      () => ({ run_id: "ok" }) as unknown as ClaimResponse,
    ];
    let i = 0;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        const step = steps[i++];
        return step ? step() : null;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
    const runner = {
      ...noResumeRecoveries,
      execute: async (claim: ClaimResponse) => {
        executed.push(claim.run_id);
        if (claim.run_id === "throws") throw new Error("execute boom");
      },
    } as unknown as RunRunner;

    const worker = new Worker(
      fakeConfig({ maxConcurrentRuns: 1 }),
      client,
      runner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      okPreflight,
    );
    const done = worker.run(controller.signal);
    for (let n = 0; n < 300 && !executed.includes("ok"); n++) await tick();
    controller.abort();
    await done;

    assert.deepStrictEqual(
      executed,
      ["throws", "ok"],
      "the slot frees after a claim error and after an execute throw, so the next run executes",
    );
  });

  it("holds a slot across a parked (plan-gated) run while a sibling run completes on another slot", async () => {
    const controller = new AbortController();
    const gate = new AbortController(); // releases the plan-gated run-1
    const order: string[] = [];
    let served = 0;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (served >= 2) return null;
        served++;
        return { run_id: `run-${served}` } as unknown as ClaimResponse;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
    // run-1 parks inside execute (as it would at awaiting_approval, Decision 2);
    // run-2 runs to completion on the second slot alongside it.
    let run2Done = false;
    const runner = {
      ...noResumeRecoveries,
      execute: async (claim: ClaimResponse) => {
        order.push(`start:${claim.run_id}`);
        if (claim.run_id === "run-1") {
          await new Promise<void>((r) => {
            if (gate.signal.aborted) return r();
            gate.signal.addEventListener("abort", () => r(), { once: true });
          });
        } else {
          run2Done = true;
        }
        order.push(`end:${claim.run_id}`);
      },
    } as unknown as RunRunner;

    const worker = new Worker(
      fakeConfig({ maxConcurrentRuns: 2 }),
      client,
      runner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      okPreflight,
    );
    const done = worker.run(controller.signal);

    for (let i = 0; i < 300 && !run2Done; i++) await tick();
    assert.ok(run2Done, "the second slot executed a run while run-1 was parked at the gate");
    assert.ok(
      order.includes("end:run-2") && !order.includes("end:run-1"),
      "run-1 still holds its slot (parked); run-2 finished alongside it",
    );

    gate.abort(); // approve/finish run-1
    controller.abort();
    await done;
  });

  it("drains all in-flight runs on shutdown before run() resolves", async () => {
    const controller = new AbortController();
    const release = new AbortController();
    const { client } = endlessRunClient();
    const ended: string[] = [];
    const { runner, active } = parkingRunRunner(release.signal, { onEnd: (c) => ended.push(c.run_id) });

    const worker = new Worker(
      fakeConfig({ maxConcurrentRuns: 3 }),
      client,
      runner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      okPreflight,
    );
    const done = worker.run(controller.signal);
    let resolved = false;
    void done.then(() => {
      resolved = true;
    });

    for (let i = 0; i < 500 && active() < 3; i++) await tick();
    assert.strictEqual(active(), 3, "three runs are in flight");

    controller.abort(); // begin shutdown; the three runs are still parked
    for (let i = 0; i < 40; i++) await tick();
    assert.strictEqual(resolved, false, "run() does not resolve while in-flight runs are still draining");

    release.abort(); // let every in-flight run finish
    await done;
    assert.strictEqual(resolved, true);
    assert.strictEqual(ended.length, 3, "every in-flight run drained");
    assert.strictEqual(active(), 0);
  });
});

// PRD #1390 M3 (blocker 7) — the claim loop's belt-and-braces duplicate-claim assertion.
// The server-side pre-claim dedupe is the real guard; the worker keeps a LOUD assertion
// only. When a claim returns a run this worker is ALREADY executing (present in the shared
// ActiveRunRegistry the runners write), the loop logs at ERROR with a fixed, greppable
// message and does NOT execute it — no second executionTails attempt, no slot, no custody
// hold — while still claiming and executing a DIFFERENT id normally. This is ADDITIVE: the
// Set<Promise> semaphore and the shutdown drain are untouched.
describe("Worker — duplicate-claim assertion (PRD #1390 M3, blocker 7)", () => {
  it("refuses to double-execute a claim whose run_id is already live, logs LOUD, and still executes a different id", async () => {
    const controller = new AbortController();
    const executed: string[] = [];
    // The worker is already executing "dup-1" (a runner registered it at its generation).
    const activeRuns = new ActiveRunRegistry();
    activeRuns.add("dup-1", 3);

    // Only the fresh ordinary claim may reach the runner.
    const claims: Array<ClaimResponse | null> = [
      { run_id: "dup-1" } as unknown as ClaimResponse,
      { run_id: "holdout", kind: "eval_holdout" } as ClaimResponse,
      { run_id: "fresh-2" } as unknown as ClaimResponse,
    ];
    let i = 0;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      // buildActiveSnapshot() consults hasFeature once activeRuns is wired; the snapshot's
      // negotiation is not what this test exercises, so leave the feature off (no snapshot
      // on the claim). The subject is the claim loop's registry assertion.
      hasFeature: () => false,
      claimRun: async (): Promise<ClaimResponse | null> => claims[i++] ?? null,
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;

    const runner = {
      ...noResumeRecoveries,
      execute: async (claim: ClaimResponse) => {
        executed.push(claim.run_id);
      },
    } as unknown as RunRunner;
    const { logger, lines } = recordingLogger();

    const worker = new Worker(
      fakeConfig(),
      client,
      runner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      logger,
      okPreflight,
      undefined, // outbox
      undefined, // rearm
      activeRuns,
    );
    const done = worker.run(controller.signal);
    for (let n = 0; n < 500 && !executed.includes("fresh-2"); n++) await tick();
    controller.abort();
    await done;

    assert.ok(!executed.includes("dup-1"), "the already-live run was NOT executed (no double-execute)");
    assert.deepStrictEqual(executed, ["fresh-2"], "only the fresh ordinary claim executed");
    assert.ok(
      lines.some(
        (l) =>
          (l as { level?: string }).level === "error" &&
          (l as { msg?: string }).msg ===
            "claim returned a run this worker is already executing; refusing to double-execute" &&
          (l as { run_id?: string }).run_id === "dup-1",
      ),
      "the refusal is logged LOUD (error) with the fixed greppable message and the run_id",
    );
  });
});

// PRD #92 M3: the boot toolchain preflight is a fail-loud REGISTRATION gate. A worker
// whose /nix store is missing the baked toolchain (a stale seed after an image roll)
// must THROW at run() start — before it ever calls client.register — so the pod surfaces
// the error to an operator instead of retrying forever or emitting silent 127s mid-run.
describe("Worker — boot toolchain preflight gate (PRD #92 M3)", () => {
  it("throws before register when the preflight fails, naming the missing tools", async () => {
    const controller = new AbortController();
    let registered = false;
    const client = {
      register: async () => {
        registered = true;
        return {};
      },
      heartbeat: async () => {},
      claimRun: async () => null,
      claimChat: async () => null,
    } as unknown as WorkerClient;

    const failing = () => ({ ok: false, missing: ["go", "gcc", "/opt/uzi-toolchain"] });
    const worker = new Worker(
      fakeConfig(),
      client,
      { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      failing,
    );

    await assert.rejects(
      () => worker.run(controller.signal),
      /toolchain preflight failed: missing go, gcc, \/opt\/uzi-toolchain/,
      "run() rejects with a message naming the missing tools",
    );
    assert.strictEqual(registered, false, "register is NEVER called when the preflight fails");
  });

  it("registers normally when the preflight passes", async () => {
    const controller = new AbortController();
    let registered = false;
    const client = {
      register: async () => {
        registered = true;
        return {};
      },
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => null,
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;

    const worker = new Worker(
      fakeConfig(),
      client,
      { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      okPreflight,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 300 && !registered; i++) await tick();
    assert.strictEqual(registered, true, "a passing preflight lets registration proceed");
    controller.abort();
    await done;
  });
});

// Issue #109: registerWithRetry classifies its failures. A 401/403 is a PERMANENT auth
// rejection of the worker join token (rotated or invalid) — retrying can never clear it,
// so it must FAIL LOUD (throw → main.ts fatal handler, exit 1). Every other error
// (network, timeout, 5xx, 408/429, any other status) keeps retrying with the capped backoff.
describe("Worker — register auth-rejection classification (issue #109)", () => {
  for (const status of [401, 403]) {
    it(`throws immediately on a ${status} auth rejection with no retry`, async () => {
      const controller = new AbortController();
      let calls = 0;
      const client = {
        register: async () => {
          calls++;
          throw new RequestError("POST", "/worker/register", status, "unauthorized");
        },
        heartbeat: async () => {},
        claimRun: async () => null,
        claimChat: async () => null,
      } as unknown as WorkerClient;

      const worker = new Worker(
        fakeConfig(),
        client,
        { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
        {} as unknown as ChatRunner,
        noJudge,
      noReview,
        recordingLogger().logger,
        okPreflight,
      );

      await assert.rejects(
        () => worker.run(controller.signal),
        (err: unknown) => err instanceof RequestError && err.status === status,
        `run() rejects with the ${status} RequestError`,
      );
      assert.strictEqual(calls, 1, `register is called exactly once (no retry) on ${status}`);
    });
  }

  it("retries a transient 5xx with backoff, then succeeds", async () => {
    const controller = new AbortController();
    let calls = 0;
    const { logger, lines } = recordingLogger();
    const client = {
      register: async () => {
        calls++;
        if (calls <= 2) throw new RequestError("POST", "/worker/register", 503, "unavailable");
        return {};
      },
      heartbeat: async () => {},
      claimRun: async () => null,
      claimChat: async () => null,
    } as unknown as WorkerClient;

    const worker = new Worker(
      fakeConfig(),
      client,
      { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      logger,
      okPreflight,
    );

    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && calls < 3; i++) await tick();
    assert.strictEqual(calls, 3, "register retried past the transient 5xx and succeeded on the 3rd call");
    assert.ok(
      lines.some((l) => (l as { msg?: string }).msg === "register failed, retrying"),
      "the transient retry path emitted a 'register failed, retrying' warn line",
    );
    controller.abort();
    await done;
  });

  it("retries a plain network error with backoff, then succeeds", async () => {
    const controller = new AbortController();
    let calls = 0;
    const { logger, lines } = recordingLogger();
    const client = {
      register: async () => {
        calls++;
        if (calls <= 2) throw new Error("ECONNREFUSED");
        return {};
      },
      heartbeat: async () => {},
      claimRun: async () => null,
      claimChat: async () => null,
    } as unknown as WorkerClient;

    const worker = new Worker(
      fakeConfig(),
      client,
      { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      logger,
      okPreflight,
    );

    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && calls < 3; i++) await tick();
    assert.strictEqual(calls, 3, "register retried past the network error and succeeded on the 3rd call");
    assert.ok(
      lines.some((l) => (l as { msg?: string }).msg === "register failed, retrying"),
      "the network-error retry path emitted a 'register failed, retrying' warn line",
    );
    controller.abort();
    await done;
  });
});

// PRD #400 M4b — dispatch routing: a `task`-kind claim carrying review_target_run_id is
// a diff-review claim and must route to the ReviewRunner, NOT the normal task executor
// (RunRunner). A plain task claim (no review target) still routes to the RunRunner.
describe("Worker — diff-review dispatch (PRD #400 M4b)", () => {
  it("routes a review_target_run_id claim to the ReviewRunner, not the RunRunner", async () => {
    const controller = new AbortController();
    const routed: string[] = [];
    let gave = false;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (gave) return null;
        gave = true;
        return { run_id: "rev-1", kind: "task", review_target_run_id: "target-9" } as unknown as ClaimResponse;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;

    const runRunner = { ...noResumeRecoveries, execute: async () => { routed.push("runner"); } } as unknown as RunRunner;
    const judgeRunner = { execute: async () => { routed.push("judge"); } } as unknown as JudgeRunner;
    const reviewRunner = { execute: async (c: ClaimResponse) => { routed.push(`review:${c.review_target_run_id}`); } } as unknown as ReviewRunner;

    const worker = new Worker(fakeConfig(), client, runRunner, {} as unknown as ChatRunner, judgeRunner, reviewRunner, recordingLogger().logger, okPreflight);
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && routed.length === 0; i++) await tick();
    controller.abort();
    await done;

    assert.deepStrictEqual(routed, ["review:target-9"], "the review claim went to the ReviewRunner only");
    assert.ok(!routed.includes("runner"), "the RunRunner was not called for a review claim");
    assert.ok(!routed.includes("judge"), "the JudgeRunner was not called for a review claim");
  });

  it("routes a plain task claim (no review target) to the RunRunner", async () => {
    const controller = new AbortController();
    const routed: string[] = [];
    let gave = false;
    const client = {
      register: async () => ({}),
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (gave) return null;
        gave = true;
        return { run_id: "task-1", kind: "task" } as unknown as ClaimResponse;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;

    const runRunner = { ...noResumeRecoveries, execute: async () => { routed.push("runner"); } } as unknown as RunRunner;
    const reviewRunner = { execute: async () => { routed.push("review"); } } as unknown as ReviewRunner;

    const worker = new Worker(fakeConfig(), client, runRunner, {} as unknown as ChatRunner, noJudge, reviewRunner, recordingLogger().logger, okPreflight);
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && routed.length === 0; i++) await tick();
    controller.abort();
    await done;

    assert.deepStrictEqual(routed, ["runner"], "a plain task claim went to the RunRunner");
  });
});

// PRD #1908 M4 — a `job`-kind claim routes to the JobRunner (never the RunRunner or JudgeRunner),
// and the worker advertises the job_runner_v1 protocol capability unconditionally.
describe("Worker — job dispatch and capability (PRD #1908 M4)", () => {
  function jobClient(claim: ClaimResponse, onRegister?: (caps: string[] | undefined) => void): WorkerClient {
    let gave = false;
    return {
      register: async (_n: string, _t: string, _m: number, _c?: string[], protocolCapabilities?: string[]) => {
        onRegister?.(protocolCapabilities);
        return {};
      },
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => {
        if (gave) return null;
        gave = true;
        return claim;
      },
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
  }

  it("routes a kind=job claim to the JobRunner only", async () => {
    const controller = new AbortController();
    const routed: string[] = [];
    const client = jobClient({ run_id: "job-1", kind: "job" } as unknown as ClaimResponse);
    const runRunner = { ...noResumeRecoveries, execute: async () => { routed.push("runner"); } } as unknown as RunRunner;
    const judgeRunner = { execute: async () => { routed.push("judge"); } } as unknown as JudgeRunner;
    const jobRunner = { execute: async (c: ClaimResponse) => { routed.push(`job:${c.run_id}`); } } as unknown as JobRunner;
    const worker = new Worker(
      fakeConfig(), client, runRunner, {} as unknown as ChatRunner, judgeRunner, noReview,
      recordingLogger().logger, okPreflight,
      undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
      jobRunner,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && routed.length === 0; i++) await tick();
    controller.abort();
    await done;
    assert.deepStrictEqual(routed, ["job:job-1"], "the job claim went to the JobRunner only");
  });

  it("still routes a judge claim to the JudgeRunner when a JobRunner is wired", async () => {
    const controller = new AbortController();
    const routed: string[] = [];
    const client = jobClient({ run_id: "j-1", kind: "judge" } as unknown as ClaimResponse);
    const judgeRunner = { execute: async () => { routed.push("judge"); } } as unknown as JudgeRunner;
    const jobRunner = { execute: async () => { routed.push("job"); } } as unknown as JobRunner;
    const worker = new Worker(
      fakeConfig(), client, { ...noResumeRecoveries, execute: async () => { routed.push("runner"); } } as unknown as RunRunner,
      {} as unknown as ChatRunner, judgeRunner, noReview, recordingLogger().logger, okPreflight,
      undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
      jobRunner,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 500 && routed.length === 0; i++) await tick();
    controller.abort();
    await done;
    assert.deepStrictEqual(routed, ["judge"]);
  });

  it("advertises job_runner_v1 unconditionally, even with a non-advertising codex result", async () => {
    const controller = new AbortController();
    let caps: string[] | undefined;
    const client = jobClient({ run_id: "x", kind: "task" } as unknown as ClaimResponse, (c) => { caps = c; });
    const worker = new Worker(
      fakeConfig({ codexHarness: { advertise: false, degraded: false, landlock: "unavailable", reason: "off" } }),
      client, { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner, {} as unknown as ChatRunner,
      noJudge, noReview, recordingLogger().logger, okPreflight,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 300 && caps === undefined; i++) await tick();
    controller.abort();
    await done;
    assert.ok(caps?.includes("task_checkpoint_coordinates_v1"), "task checkpoint consumer capability is on the register wire");
    assert.ok(caps?.includes("job_runner_v1"), "job_runner_v1 is on the register wire");
    assert.ok(caps?.includes("job_files_v1"), "job_files_v1 (PRD #1909 M1 rollout gate) is on the register wire next to job_runner_v1");
    assert.ok(caps?.includes("eval_trial_v1"), "forge-silent eval delivery is advertised on registration");
    assert.ok(caps?.includes("eval_trial_reclaim_v1"), "eval trial re-delivery is advertised on registration");
    assert.ok(caps?.includes("eval_wall_extend_v1"), "the extendable eval wall (issue #5142) is advertised on registration");
    assert.ok(caps?.includes("cross_check_v1"), "cross_check_v1 is advertised even when Codex is unavailable on this worker");
    assert.ok(caps?.includes("cross_check_pins_v1"), "cross-check pins are advertised independently of Codex availability");
    assert.ok(caps?.includes("template_effort_v1"), "template effort pins (issue #3258) are advertised independently of Codex availability");
    assert.ok(caps?.includes("cross_check_codex_lead_v1"), "the Claude checker capability is advertised independently of Codex availability");
    assert.ok(caps?.includes("cross_check_gated_v1"), "the gated plan cross-check capability (PRD #3708 M2) is advertised independently of Codex availability");
    assert.ok(caps?.includes("cross_check_semantic_plan_v1") && caps?.includes("completion_semantic_publication_v1"), "the dormant semantic capabilities are advertised independently of Codex availability");
    assert.ok(caps?.includes("ci_config_guard_v1"), "ci_config_guard_v1 (issue #2865) is advertised unconditionally, even when Codex is unavailable");
    assert.ok(caps?.includes("repo_agent_source_v1"), "repo_agent_source_v1 (issue #3913) is advertised unconditionally");
    assert.equal(caps?.includes("ci_artifacts_v1"), process.platform === "linux", "artifact capability requires the descriptor-backed consumer");
  });
});

// PRD #1332 D3 (M5A / C2), refined by PRD #1493 M3 — the worker advertises the
// `codex_harness_v1` PROTOCOL capability IFF the HONEST combined availability result
// (resolved once, carried on config.codexHarness) says to. That result combines the
// receipt probe, the uid split and the Landlock probe with the sandbox mode; a false or
// absent result leaves the always-present protocol capabilities unchanged, so a
// stripped/split-less/Landlock-less worker keeps serving Claude. The server silently
// filters the string until the vocabulary-admission unit lands — this test pins the
// WORKER side: what it puts on the wire, and only that. The combining logic itself
// (resolveCodexHarnessAvailability / probeLandlockAvailability) is unit-tested in
// codex-runtime-probe.test.ts.
describe("Worker — codex_harness_v1 conditional advertisement (PRD #1332 D3 / #1493 M3)", () => {
  // The always-present protocol caps, in advertisement order. One token per line keeps the
  // expectation readable and off gitleaks' generic-api-key heuristic, which flagged the
  // single-line form.
  const ALWAYS_PRESENT_PROTOCOL_CAPS = [
    "task_checkpoint_coordinates_v1",
    "completion_interlock_v1",
    "recovery_archive_v1",
    "recovery_archive_v2",
    "recovery_inventory_v1",
    "recovery_completed_publication_v1",
    "forge_clone_success_v1",
    "forge_api_success_v1",
    "recovery_held_publication_v1",
    "recovery_held_publication_v2",
    "recovery_bindingless_closed_v1",
    "recovery_prerequisite_closure_v1",
    "recovery_run_open_holds_v1",
    "credential_switch_v1",
    "credential_switch_in_place_v1",
    "codex_credential_switch_v1",
    "codex_switch_stopped_v1",
    "milestone_reconciliation_claim_v1",
    "codex_refresh_recovery_v1",
    "codex_account_park_v1",
    "wall_park_v1",
    "planning_wall_fresh_v1",
    "issues_mode_proceed_v1",
    "park_run_v1",
    "input_receipts_v1",
    "input_inclusion_v1",
    "gate_revision_v1",
    "retained_gate_handoff_v1",
    "advice_claim_fence_v1",
    "job_runner_v1",
    "job_files_v1",
    "eval_trial_v1",
    "eval_trial_reclaim_v1",
    "eval_wall_extend_v1",
    "cross_check_v1",
    "cross_check_rounds_v1",
    "cross_check_pins_v1",
    "template_effort_v1",
    "task_review_settings_v1",
    "cross_check_codex_lead_v1",
    "cross_check_gated_v1",
    "cross_check_semantic_plan_v1",
    "cross_check_owner_steering_v1",
    "completion_semantic_publication_v1",
    "ci_config_guard_v1",
    "repo_agent_source_v1",
    "agent_source_request_v1",
    "issue_key_v1",
    "claude_phase_models_v1",
    "claude_provider_v1",
    "claude_provider_judge_v1",
    "claude_provider_job_v1",
    "provider_model_effort_v1",
    ...(process.platform === "linux" ? ["ci_artifacts_v1"] : []),
  ];
  // #4007 slice B is production-dark: its capability is never advertised in any permutation below.
  const TERMINAL_PRESERVATION_CAP = "recovery_terminal_preservation_v1";
  // A client whose register() captures the protocol-capabilities argument (5th param) so a
  // test can assert exactly what the worker advertised, then idles both claim lanes.
  function capturingClient(): { client: WorkerClient; captured: () => string[] | undefined } {
    let captured: string[] | undefined;
    const client = {
      register: async (
        _name: string,
        _template: string,
        _maxRuns: number,
        capabilities?: string[],
        protocolCapabilities?: string[],
      ) => {
        assert.ok(!capabilities?.includes("codex_refresh_recovery_v1"), "refresh recovery is not a scheduler capability");
        captured = protocolCapabilities;
        return {};
      },
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => null,
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
    return { client, captured: () => captured };
  }

  async function advertisedCapabilities(config: Config): Promise<string[] | undefined> {
    const controller = new AbortController();
    const { client, captured } = capturingClient();
    const worker = new Worker(
      config,
      client,
      { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner,
      {} as unknown as ChatRunner,
      noJudge,
      noReview,
      recordingLogger().logger,
      okPreflight,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 300 && captured() === undefined; i++) await tick();
    controller.abort();
    await done;
    assert.ok(!captured()?.includes(TERMINAL_PRESERVATION_CAP), `${TERMINAL_PRESERVATION_CAP} must never be advertised (#4007 slice B is production-dark)`);
    return captured();
  }

  it("registers v1/v2/v3/v4 together only after receipt and isolation proof", async () => {
    const prefix = fs.mkdtempSync(path.join(os.tmpdir(), "m2-worker-receipt-"));
    try {
      const version = CODEX_PROBE_EXPECTATION.version;
      const versionRoot = path.join(prefix, version);
      // Tiny synthetic member contents; archive digest binds the receipt, not these bytes.
      const names = ["bin/codex", "bin/codex-code-mode-host", "codex-package.json", "codex-path/rg", "codex-resources/bwrap"];
      const members = names.map(member => {
        const abs = path.join(versionRoot, member);
        fs.mkdirSync(path.dirname(abs), { recursive: true });
        fs.writeFileSync(abs, member);
        fs.chmodSync(abs, 0o755);
        return { member, path: abs, mode: "755", sha256: createHash("sha256").update(member).digest("hex") };
      });
      const valid = { schemaVersion: 1, codexVersion: version, targetArch: "amd64",
        muslTarget: "x86_64-unknown-linux-musl", lockDigest: CODEX_PROBE_EXPECTATION.lockDigest.amd64,
        prefix, versionRoot, members };
      const faults = ["valid", "stale169", "json", "schema", "digest", "missing", "duplicate", "unexpected", "arch", "musl", "uid", "landlock", "landlock-error"] as const;
      // Thirteen serial cases; failure stops this proof and cleanup always removes our fixture.
      for (const fault of faults) {
        const receipt = structuredClone(valid);
        if (fault === "stale169") receipt.codexVersion = "0.169.0";
        if (fault === "schema") receipt.schemaVersion = 2;
        if (fault === "digest") receipt.lockDigest = "0".repeat(64);
        if (fault === "missing") receipt.members.pop();
        if (fault === "duplicate") receipt.members[4] = receipt.members[0]!;
        if (fault === "unexpected") receipt.members[4]!.member = "extra";
        if (fault === "arch") receipt.targetArch = "arm64";
        if (fault === "musl") receipt.muslTarget = "aarch64-unknown-linux-musl";
        fs.writeFileSync(path.join(prefix, `${version}.receipt.json`), fault === "json" ? "{" : JSON.stringify(receipt));
        const probed = await probeCodexRuntime({ prefix, arch: "amd64" });
        const codexHarness = resolveCodexHarnessAvailability({
          receiptCapable: probed.capable, receiptReason: probed.reason,
          uidSplit: fault !== "uid", mode: "required",
          landlock: fault === "landlock" ? "unavailable" : fault === "landlock-error" ? "error" : "available",
        });
        const caps = await advertisedCapabilities(fakeConfig({ codexHarness }));
        for (const cap of [CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY, CODEX_RUNTIME_V3_CAPABILITY, CODEX_RUNTIME_V4_CAPABILITY]) {
          assert.equal(caps?.includes(cap), fault === "valid", `${fault}: ${cap}`);
        }
      }
    } finally {
      fs.rmSync(prefix, { recursive: true, force: true });
    }
  });

  it("appends codex_harness_v1 when the combined availability result advertises", async () => {
    const caps = await advertisedCapabilities(
      fakeConfig({ codexHarness: { advertise: true, degraded: false, landlock: "available" } }),
    );
    assert.deepStrictEqual(
      caps,
      [...ALWAYS_PRESENT_PROTOCOL_CAPS, CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY, CODEX_RUNTIME_V3_CAPABILITY, CODEX_RUNTIME_V4_CAPABILITY, CODEX_COMPLETION_INTERLOCK_CAPABILITY, CODEX_CUSTOM_MODEL_CAPABILITY, CODEX_PHASE_MODELS_CAPABILITY, "codex_provider_v1", "codex_provider_judge_v1", "codex_provider_operator_v1", "pending_outcome_scoped_claim_v1"],
      "an advertising result appends codex_harness_v1 then codex_custom_model_v1 (PRD #1551 D6) after the always-present protocol caps (v2 by PRD #1349 M1, credential_switch_v1 by PRD #1247 M5b, wall_park_v1 by PRD #1497 M2)",
    );
  });

  it("still appends codex_harness_v1 when advertising DEGRADED (best-effort, no Landlock)", async () => {
    const caps = await advertisedCapabilities(
      fakeConfig({ codexHarness: { advertise: true, degraded: true, landlock: "unavailable" } }),
    );
    assert.ok(caps?.includes(CODEX_RUNTIME_V2_CAPABILITY));
    assert.ok(caps?.includes(CODEX_RUNTIME_V3_CAPABILITY));
    assert.ok(caps?.includes(CODEX_RUNTIME_V4_CAPABILITY));
    assert.ok(
      caps?.includes(CODEX_HARNESS_CAPABILITY),
      "a degraded best-effort worker still advertises codex_harness_v1 (it can run Codex, unconfined)",
    );
  });

  it("omits codex_harness_v1 when the combined result does not advertise, keeping the others", async () => {
    const caps = await advertisedCapabilities(
      fakeConfig({ codexHarness: { advertise: false, degraded: false, landlock: "unavailable", reason: "landlock unavailable and command sandbox mode is required" } }),
    );
    assert.deepStrictEqual(
      caps,
      [...ALWAYS_PRESENT_PROTOCOL_CAPS, "pending_outcome_scoped_claim_v1"],
      "a non-advertising result leaves the always-present protocol caps unchanged (Claude service intact)",
    );
    assert.ok(!caps?.includes(CODEX_HARNESS_CAPABILITY), "codex_harness_v1 is absent when not advertising");
    assert.ok(!caps?.includes(CODEX_COMPLETION_INTERLOCK_CAPABILITY));
  });

  it("omits codex_harness_v1 when the result is absent (defensive optional chaining)", async () => {
    // fakeConfig() sets no codexHarness, so config.codexHarness is undefined — the `?.` guard
    // must degrade to "not advertising" rather than throw inside the registration loop.
    const caps = await advertisedCapabilities(fakeConfig());
    assert.deepStrictEqual(
      caps,
      [...ALWAYS_PRESENT_PROTOCOL_CAPS, "pending_outcome_scoped_claim_v1"],
      "an absent availability result advertises only the always-present protocol caps",
    );
  });

  it("advertises run_env_v1 and run_env_v2 only under the uid split", async () => {
    const prior = process.env.UZI_UID_SPLIT;
    try {
      process.env.UZI_UID_SPLIT = "1";
      const on = await advertisedCapabilities(fakeConfig());
      assert.ok(on?.includes("run_env_v1"), "v1 advertised with the split active");
      assert.ok(on?.includes("run_env_v2"), "v2 advertised with the split active");
      delete process.env.UZI_UID_SPLIT;
      const off = await advertisedCapabilities(fakeConfig());
      assert.ok(!off?.includes("run_env_v1"), "v1 not advertised without the split");
      assert.ok(!off?.includes("run_env_v2"), "v2 not advertised without the split");
    } finally {
      if (prior === undefined) delete process.env.UZI_UID_SPLIT;
      else process.env.UZI_UID_SPLIT = prior;
    }
  });

  it("advertises codex_refresh_recovery_v1 without API protocol_features or Codex availability requirements", async () => {
    for (const advertise of [true, false]) {
      const caps = await advertisedCapabilities(
        fakeConfig({ codexHarness: { advertise, degraded: false, landlock: advertise ? "available" : "unavailable" } }),
      );
      assert.ok(caps?.includes("completion_interlock_v1"), "completion_interlock_v1 always present");
      assert.ok(caps?.includes("recovery_archive_v1"), "recovery_archive_v1 always present");
      assert.ok(caps?.includes("recovery_archive_v2"), "recovery_archive_v2 always present (PRD #1349 M1)");
      assert.ok(caps?.includes("credential_switch_v1"), "credential_switch_v1 always present (PRD #1247 M5b)");
      assert.ok(caps?.includes("credential_switch_in_place_v1"), "credential_switch_in_place_v1 always present (issue #4201): this image applies a pending Claude credential switch in place");
      assert.ok(caps?.includes("input_receipts_v1"), "the api drains /inputs during a pending switch only for a worker with both input_receipts_v1 and the in-place capability");
      assert.ok(caps?.includes("codex_account_park_v1"), "W7 account park is advertised on registration");
      assert.ok(caps?.includes("codex_refresh_recovery_v1"), "refresh recovery is advertised even when register returns no protocol_features");
      assert.ok(caps?.includes("wall_park_v1"), "wall_park_v1 always present (PRD #1497 M2)");
      assert.ok(caps?.includes("planning_wall_fresh_v1"), "planning_wall_fresh_v1 always present (issue #5207): the api refuses a planning_wall_fresh claim to a worker without it");
      assert.ok(caps?.includes("issues_mode_proceed_v1"), "issues_mode_proceed_v1 always present (issue #5338): without it the api never permits an exhausted plan check to proceed");
      assert.ok(caps?.includes("advice_claim_fence_v1"), "advice_claim_fence_v1 always present (issue #1423)");
    }
  });

  // PRD #1551 (D6): codex_custom_model_v1 is advertised IFF codex_harness_v1 is — this
  // build's renderer always carries the custom-root passthrough, so the two ride the same
  // advertise gate. Discriminating: mutating the worker.ts push to omit the custom cap
  // fails the advertising case; pushing it unconditionally fails the non-advertising case.
  it("advertises the current runtime only with honest Codex availability", async () => {
    for (const advertise of [true, false]) {
      const caps = await advertisedCapabilities(fakeConfig({ codexHarness: { advertise, degraded: false, landlock: "available" } }));
      assert.equal(caps?.includes(CODEX_RUNTIME_V2_CAPABILITY), advertise);
      assert.equal(caps?.includes(CODEX_PHASE_MODELS_CAPABILITY), advertise);
    }
  });

  it("advertises codex_custom_model_v1 exactly when codex_harness_v1 is advertised (PRD #1551 D6)", async () => {
    const advertising = await advertisedCapabilities(
      fakeConfig({ codexHarness: { advertise: true, degraded: false, landlock: "available" } }),
    );
    assert.ok(advertising?.includes(CODEX_HARNESS_CAPABILITY), "harness cap present when advertising");
    assert.ok(advertising?.includes(CODEX_COMPLETION_INTERLOCK_CAPABILITY));
    assert.ok(
      advertising?.includes(CODEX_CUSTOM_MODEL_CAPABILITY),
      "codex_custom_model_v1 present exactly when codex_harness_v1 is",
    );

    const notAdvertising = await advertisedCapabilities(
      fakeConfig({ codexHarness: { advertise: false, degraded: false, landlock: "unavailable" } }),
    );
    assert.ok(!notAdvertising?.includes(CODEX_HARNESS_CAPABILITY), "harness cap absent when not advertising");
    assert.ok(!notAdvertising?.includes(CODEX_COMPLETION_INTERLOCK_CAPABILITY));
    assert.ok(
      !notAdvertising?.includes(CODEX_CUSTOM_MODEL_CAPABILITY),
      "codex_custom_model_v1 absent when codex_harness_v1 is",
    );

    const absent = await advertisedCapabilities(fakeConfig());
    assert.ok(
      !absent?.includes(CODEX_CUSTOM_MODEL_CAPABILITY),
      "codex_custom_model_v1 absent when the availability result is absent",
    );
  });
});

it("routes cross-check before review and ordinary runners in an ordinary slot and drains cancellation", async () => {
 const controller = new AbortController();
 const calls: string[] = [];
 let claimCount = 0;
 let started!: () => void;
 const begin = new Promise<void>((resolve) => { started = resolve; });
 const client = {
  register: async () => ({}), heartbeat: async () => {},
  claimChat: async () => null,
  claimRun: async () => {
   claimCount++;
   return claimCount === 1 ? { run_id: "check", kind: "cross_check", review_target_run_id: "lead" } : null;
  },
 } as unknown as WorkerClient;
 const runner = { ...noResumeRecoveries, execute: async () => { calls.push("ordinary"); } } as unknown as RunRunner;
 const review = { execute: async () => { calls.push("review"); } } as unknown as ReviewRunner;
 const { logger } = recordingLogger();
 const worker = new Worker(fakeConfig(), client, runner, {} as ChatRunner, noJudge, review,
  logger, okPreflight, undefined, undefined, undefined, undefined, undefined, undefined,
  undefined, undefined, undefined, undefined, undefined, undefined, {
   execute: async (_claim, signal) => {
    calls.push("checker");
    started();
    await new Promise<void>((resolve) => signal!.addEventListener("abort", () => resolve(), { once: true }));
    calls.push("drained");
   },
  });
 const done = worker.run(controller.signal);
 try {
  await begin;
  await tick(20);
  assert.equal(claimCount, 1, "checker occupies the only ordinary slot");
 } finally { controller.abort(); await done; }
 assert.deepEqual(calls, ["checker", "drained"]);
});
