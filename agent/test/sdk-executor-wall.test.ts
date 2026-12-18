import { overflowClock, drain, NATIVE_LIMIT, REPRO_DELAY } from "./overflow-clock.js";
import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import type { RunContext, WallParkOutcome } from "../src/executor.js";
import type { PlanVerdict } from "../src/steering.js";
import { CredentialSwitchSignal, PauseNowSignal, SteeringChannel } from "../src/steering.js";
import type { WorkerClient } from "../src/client.js";
import { DiskParkSignal } from "../src/cache-cap.js";
import { EvalTrialError } from "../src/eval-trial.js";
import { nonexistentWorktreeFactory, nullLogger } from "./helpers.js";

/**
 * PRD #1497 M2 — the SdkExecutor (Claude harness) wall-park routing.
 *
 * A PRE-attempt REASON_WALL (the worker's own wall timer, before any completion attempt) takes the
 * capture-first wall park (ctx.parkForWall) instead of the legacy terminal throw — reportGenericFailure
 * is UNREACHABLE from a wall trip. A POST-attempt REASON_WALL still takes the completion hold
 * (D6/D14). A `wall` pause (a PauseNowSignal whose sticky mode is "wall") arriving AFTER the first
 * completion attempt routes to the completion hold FIRST and NEVER reaches the wall seam (D14). A
 * REFUSED wall park (the owner extended in the window) clears the sticky wall mode and restarts the
 * turn — both from the turn catch (after the turn aborted) and from the loop-top boundary.
 *
 * Harness mirrors sdk-executor-extend.test.ts (its helpers are not exported).
 */

function submitPlan(plan: string, sessionId = "sess-1"): SDKMessage {
  return {
    type: "assistant",
    session_id: sessionId,
    message: { content: [{ type: "tool_use", id: "t1", name: "mcp__uzi__submit_plan", input: { plan_md: plan } }] },
  } as unknown as SDKMessage;
}
function signalDone(sessionId = "sess-1", input: Record<string, unknown> = {}): SDKMessage {
  return {
    type: "assistant",
    session_id: sessionId,
    message: { content: [{ type: "tool_use", id: "t2", name: "mcp__uzi__signal_done", input }] },
  } as unknown as SDKMessage;
}
function resultSuccess(sessionId = "sess-1"): SDKMessage {
  return {
    type: "result",
    subtype: "success",
    is_error: false,
    num_turns: 1,
    session_id: sessionId,
  } as unknown as SDKMessage;
}

/** A turn script: a static message list, or a function driven with the turn's abort signal so it can
 *  fire a side effect (abort ctx.signal) and hang until the trip lands. */
type Script = SDKMessage[] | ((turnSignal: AbortSignal) => AsyncIterable<unknown>);

/** Hang until `signal` aborts (the trip's turn-abort), then return — driveTurn then throws its
 *  first-wins tripReason. A ref'd keep-alive holds the event loop open so an unref'd watchdog timer
 *  (the wall) still fires (same shape/reason as sdk-executor.test.ts's copy). */
function hangUntilAbort(signal: AbortSignal): AsyncIterable<unknown> {
  return {
    // NEVER YIELDING IS THE FIXTURE (oxlint eslint(require-yield)), same as sdk-executor.test.ts.
    // eslint-disable-next-line require-yield
    async *[Symbol.asyncIterator]() {
      await new Promise<void>((resolve) => {
        if (signal.aborted) return resolve();
        const keepAlive = setInterval(() => {}, 1_000);
        signal.addEventListener(
          "abort",
          () => {
            clearInterval(keepAlive);
            resolve();
          },
          { once: true },
        );
      });
    },
  };
}

/** A queryFn replaying one scripted stream per turn. Each turn optionally burns `sleeps[i]` (clamped)
 *  of REAL time in-turn (the window driveTurn arms the wall around), so a slow turn on a short wall
 *  trips REASON_WALL. */
function fakeTurns(
  scripts: Script[],
  sleeps: number[] = [],
): { queryFn: SdkQueryFn } {
  let i = 0;
  const queryFn: SdkQueryFn = (params) => {
    const script = scripts[Math.min(i, scripts.length - 1)]!;
    const sleepMs = sleeps.length ? sleeps[Math.min(i, sleeps.length - 1)]! : 0;
    i++;
    return (async function* () {
      for await (const _ of params.prompt) {
        /* drain */
      }
      if (sleepMs > 0) await new Promise((r) => setTimeout(r, sleepMs));
      if (typeof script === "function") {
        yield* script(params.options.abortController!.signal) as AsyncIterable<SDKMessage>;
      } else {
        for (const m of script) yield m;
      }
    })();
  };
  return { queryFn };
}

let homeDir: string;
let saved: Record<string, string | undefined>;
const nonexistentWorktree = nonexistentWorktreeFactory("uzi-wall");

interface Spies {
  parkForWallCalls: number;
  parkForWallOutcome: WallParkOutcome;
  enterCompletionHoldCalls: string[];
  clearWallModeCalls: number;
  mode: { value: "milestone" | "now" | "wall" | "disk" | null };
}

function makeCtx(overrides: Partial<RunContext> = {}): { ctx: RunContext; spies: Spies } {
  const approve: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
  const spies: Spies = {
    parkForWallCalls: 0,
    parkForWallOutcome: "parked",
    enterCompletionHoldCalls: [],
    clearWallModeCalls: 0,
    mode: { value: null },
  };
  const ctx: RunContext = {
    runId: "r1",
    issueIid: 5,
    issueTitle: "Fix login",
    issueDescription: "please implement",
    worktreePath: nonexistentWorktree(),
    branch: "agent/issue-5",
    emit: () => {},
    oauthToken: "dummy-oauth-token-do-not-scan-0000",
    agents: [],
    config: null,
    sessionId: null,
    onSessionId: () => {},
    gatePlan: async () => approve,
    pullFollowUps: () => [],
    reportIteration: () => {},
    checkpoint: async () => {},
    worktreeFingerprint: async () => "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\n",
    pauseModeRequested: () => spies.mode.value,
    clearWallMode: () => {
      spies.clearWallModeCalls++;
      spies.mode.value = null;
    },
    parkForWall: async () => {
      spies.parkForWallCalls++;
      return spies.parkForWallOutcome;
    },
    enterCompletionHold: async (reason: string) => {
      spies.enterCompletionHoldCalls.push(reason);
      return true;
    },
    ...overrides,
  };
  return { ctx, spies };
}

beforeEach(() => {
  homeDir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-wallhome-"));
  saved = { UZI_WORKER_TOKEN: process.env.UZI_WORKER_TOKEN, UZI_FORGE_PAT: process.env.UZI_FORGE_PAT };
  process.env.UZI_WORKER_TOKEN = "dummy-join-token-do-not-scan-2222";
  process.env.UZI_FORGE_PAT = "dummy-forge-pat-do-not-scan-1111";
});
afterEach(() => {
  fs.rmSync(homeDir, { recursive: true, force: true });
  for (const [k, v] of Object.entries(saved)) {
    if (v === undefined) delete process.env[k];
    else process.env[k] = v;
  }
});

describe("SDK overflow wall expiry M1", () => {
  for (const mode of ["finish", "cancel"] as const) it(
    `SDK oversized wall cleanup cancels rearmed chunk on ${mode}`, async t => {
      const clock = overflowClock(t);
      const controller = new AbortController();
      let turnSignal: AbortSignal | undefined;
      let rearmed = false;
      const queryFn: SdkQueryFn = params => (async function* () {
        for await (const _ of params.prompt) { /* drain */ }
        turnSignal = params.options.abortController!.signal;
        clock.move(NATIVE_LIMIT); clock.deliver(d => d >= NATIVE_LIMIT); await drain();
        rearmed = clock.pending().some(r => r.delay === REPRO_DELAY - NATIVE_LIMIT);
        if (mode === "cancel") controller.abort();
        else yield signalDone();
        yield resultSuccess();
      })();
      const { ctx, spies } = makeCtx({ planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
        signal: controller.signal, config: { run_timeout_seconds: REPRO_DELAY / 1000 } });
      const running = new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
      if (mode === "cancel") await assert.rejects(running, { message: "run cancelled" });
      else assert.equal((await running).walled, undefined);
      assert.equal(rearmed, true, "cleanup starts with a live second chunk");
      assert.equal(clock.pending().some(r => r.delay === REPRO_DELAY - NATIVE_LIMIT), false);
      const aborted = turnSignal!.aborted;
      const abortCalls = t.mock.method(AbortController.prototype, "abort");
      clock.move(REPRO_DELAY - NATIVE_LIMIT); clock.deliver(); await drain();
      assert.equal(abortCalls.mock.callCount(), 0, "old remainder cannot abort after cleanup");
      assert.equal(turnSignal!.aborted, aborted);
      assert.equal(spies.parkForWallCalls, 0, "cancel or finish cannot become a stale wall park");
      clock.assertSafe();
    },
  );
  it("SDK oversized wall rearms then parks once at full deadline", async t => {
    const clock = overflowClock(t);
    const queryFn: SdkQueryFn = params => (async function* () {
      for await (const _ of params.prompt) { /* drain */ }
      const signal = params.options.abortController!.signal;
      clock.move(NATIVE_LIMIT); clock.deliver(d => d >= NATIVE_LIMIT); await drain();
      assert.equal(signal.aborted, false, "first chunk is not the wall deadline");
      clock.move(98_999_353); clock.deliver(d => d === 98_999_354); await drain();
      assert.equal(signal.aborted, false);
      clock.move(1); clock.deliver(d => d === 98_999_354); await drain();
      assert.equal(signal.aborted, true, "full relative budget expires");
      yield resultSuccess();
    })();
    const { ctx, spies } = makeCtx({ planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
      config: { run_timeout_seconds: REPRO_DELAY / 1000 } });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
    assert.ok(result.walled);
    assert.equal(spies.parkForWallCalls, 1);
    clock.assertSafe();
    assert.ok(clock.requests.filter(r => r.delay === NATIVE_LIMIT || r.delay === 98_999_354).every(r => r.unrefs === 1));
  });
});

describe("SdkExecutor wall park (PRD #1497 M2)", () => {
  for (const outcome of ["parked", "undeliverable", "refused", "cancelled"] as const) {
    it(`wall park ${outcome} racing cancellation preserves its sink outcome`, async () => {
      let cancelled = false, parks = 0, dispatches = 0;
      const { ctx } = makeCtx({
        planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
        pauseModeRequested: () => "wall",
        cancelRequested: () => cancelled,
        parkForWall: async () => { parks++; cancelled = true; return outcome; },
      });
      const queryFn: SdkQueryFn = () => { dispatches++; throw new Error("unexpected provider dispatch"); };
      const running = new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      if (outcome === "parked" || outcome === "undeliverable")
        assert.deepEqual((await running).walled, { reason: "run exceeded its wall-clock timeout" });
      else await assert.rejects(running, { message: "run cancelled" });
      assert.equal(parks, 1);
      assert.equal(dispatches, 0);
    });
  }

  it("a PRE-attempt REASON_WALL takes the capture-first wall park, not a terminal failure", async () => {
    // Plan turn instant; the implement turn hangs until the wall timer aborts it (a 0.05s wall). No
    // signal_done, so completionAttempted is false — the pre-attempt path. parkForWall returns
    // "parked", so run() RESOLVES with walled set rather than throwing REASON_WALL.
    const { queryFn } = fakeTurns([
      [submitPlan("plan"), resultSuccess()],
      (signal) => hangUntilAbort(signal),
    ]);
    const { ctx, spies } = makeCtx({ config: { idle_timeout_seconds: 100, run_timeout_seconds: 0.05 } });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.deepStrictEqual(result.walled, { reason: "run exceeded its wall-clock timeout" }, "the run parked at the wall");
    assert.strictEqual(spies.parkForWallCalls, 1, "the pre-attempt wall trip routed to parkForWall");
    assert.strictEqual(spies.enterCompletionHoldCalls.length, 0, "a pre-attempt wall NEVER enters the completion hold");
  });

  it("a POST-attempt REASON_WALL still takes the completion hold (D6/D14)", async () => {
    // Plan (instant) → implement turn signals done → a completion attempt runs (completionAttempted
    // true, unmet non-empty → rework + continue) → the rework turn hangs until the 0.1s wall aborts
    // it. Post-attempt, so the WALL routes to the completion hold, NOT the wall seam.
    const { queryFn } = fakeTurns(
      [
        [submitPlan("plan"), resultSuccess()],
        [signalDone(), resultSuccess()],
        (signal) => hangUntilAbort(signal),
      ],
      [0, 0, 0],
    );
    const { ctx, spies } = makeCtx({
      config: { idle_timeout_seconds: 100, run_timeout_seconds: 0.08 },
      completionInterlock: true,
      recordCompletionAttempt: async () => ({ unmet: ["m1"], attemptCount: 1 }),
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.ok(result.completionHeld, "a post-attempt wall entered the completion hold");
    assert.strictEqual(spies.enterCompletionHoldCalls.length, 1, "enterCompletionHold was taken");
    assert.strictEqual(spies.parkForWallCalls, 0, "a post-attempt wall NEVER reaches the wall seam");
    assert.strictEqual(result.walled, undefined, "no wall park on a post-attempt wall");
  });

  it("D14: a `wall` pause arriving AFTER the first completion attempt routes to the completion hold, NOT the wall seam", async () => {
    // Turn 2 signals done → a completion attempt (completionAttempted true, unmet → rework). Turn 3
    // (the rework turn) is aborted by a `wall` PauseNowSignal: the PauseNowSignal arm sees mode 'wall'
    // AND completionAttempted true, so it routes to routeCompletionHold FIRST — the completion hold is
    // taken and NO wall_park (parkForWall) is reported.
    const runSignal = new AbortController();
    const spiesRef: { s?: Spies } = {};
    const { queryFn } = fakeTurns([
      [submitPlan("plan"), resultSuccess()],
      [signalDone(), resultSuccess()],
      (signal) => ({
        async *[Symbol.asyncIterator]() {
          // Fire the `wall` pause mid-turn: set the sticky mode and abort the run signal with a
          // PauseNowSignal, exactly as the steering channel's route('pause','wall') does.
          spiesRef.s!.mode.value = "wall";
          runSignal.abort(new PauseNowSignal());
          yield* hangUntilAbort(signal);
        },
      }),
    ]);
    const { ctx, spies } = makeCtx({
      signal: runSignal.signal,
      completionInterlock: true,
      recordCompletionAttempt: async () => ({ unmet: ["m1"], attemptCount: 1 }),
    });
    spiesRef.s = spies;
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.ok(result.completionHeld, "the wall pause after a completion attempt took the completion hold");
    assert.strictEqual(spies.enterCompletionHoldCalls.length, 1, "the completion-hold path (SetRunCompletionHold seam) was taken");
    assert.strictEqual(spies.parkForWallCalls, 0, "NO wall_park was reported — the completion hold wins the race");
    assert.strictEqual(result.walled, undefined, "the resulting hold is the completion hold, not a wall park");
  });

  it("a genuine `wall` PauseNowSignal with NO completion attempt PARKS through the turn catch (parked outcome)", async () => {
    // Turn 2 (the implement turn) is aborted by a `wall` PauseNowSignal — the sweep's system-authored
    // wall park delivered through the steering channel, NOT the wall timer. No completion attempt has
    // run (completionInterlock off), so the PauseNowSignal arm's `wall` branch reaches parkForWall
    // directly (it never routes to the completion hold). parkForWall returns "parked", so the run
    // latches `walled` and ends non-terminal. This proves the PARKED outcome through the PauseNowSignal
    // catch site, complementing the wall-TIMER PARKED case above.
    const runSignal = new AbortController();
    const spiesRef: { s?: Spies } = {};
    const { queryFn } = fakeTurns([
      [submitPlan("plan"), resultSuccess()],
      (signal) => ({
        async *[Symbol.asyncIterator]() {
          spiesRef.s!.mode.value = "wall";
          runSignal.abort(new PauseNowSignal());
          yield* hangUntilAbort(signal);
        },
      }),
    ]);
    const { ctx, spies } = makeCtx({ signal: runSignal.signal });
    spies.parkForWallOutcome = "parked";
    spiesRef.s = spies;
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.deepStrictEqual(
      result.walled,
      { reason: "run exceeded its wall-clock timeout" },
      "the `wall` PauseNowSignal parked the run through the catch site",
    );
    assert.strictEqual(spies.parkForWallCalls, 1, "the wall pause reached parkForWall");
    assert.strictEqual(spies.enterCompletionHoldCalls.length, 0, "a pre-attempt wall pause never enters the completion hold");
    assert.strictEqual(spies.clearWallModeCalls, 0, "a PARKED outcome does not clear the wall mode (only a refusal does)");
  });

  it("3282 a REFUSED wall park (turn catch) clears the sticky wall mode and restarts the turn (extension after the input aborted the turn)", async () => {
    // Turn 2 is aborted by a `wall` PauseNowSignal; parkForWall returns "refused" (the owner extended
    // in the window). The executor clears the sticky wall mode and restarts — turn 3 signals done.
    const runSignal = new AbortController();
    const spiesRef: { s?: Spies } = {};
    const { queryFn } = fakeTurns([
      [submitPlan("plan"), resultSuccess()],
      (signal) => ({
        async *[Symbol.asyncIterator]() {
          spiesRef.s!.mode.value = "wall";
          runSignal.abort(new PauseNowSignal());
          yield* hangUntilAbort(signal);
        },
      }),
      [signalDone(), resultSuccess()],
    ]);
    const { ctx, spies } = makeCtx({ signal: runSignal.signal,
      reportIteration: async () => ({ completionAttempts: 0 }),
      takeWallParkRefresh: () => ({ completionAttempts: 0 }),
    });
    spies.parkForWallOutcome = "refused";
    spiesRef.s = spies;
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(spies.parkForWallCalls, 1, "the wall park was attempted");
    assert.strictEqual(spies.clearWallModeCalls, 1, "a refused wall park clears the sticky wall mode");
    assert.strictEqual(result.walled, undefined, "a refused park does NOT park — the run continued");
    assert.strictEqual(result.branch, "agent/issue-5", "the restarted turn finished the run");
  });

  it("3282 a REFUSED wall park (loop-top boundary) clears the sticky wall mode and continues (extension before the input arrived)", async () => {
    // The loop starts with a seeded `wall` mode (pauseModeRequested → 'wall'), so the loop-top wall
    // branch fires before the first implement turn. parkForWall returns "refused" (the owner already
    // extended), so the executor clears the wall mode and falls through to run the turn (signal_done).
    const { queryFn } = fakeTurns([
      [submitPlan("plan"), resultSuccess()],
      [signalDone(), resultSuccess()],
    ]);
    const { ctx, spies } = makeCtx({
      reportIteration: async () => ({ completionAttempts: 0 }),
      takeWallParkRefresh: () => ({ completionAttempts: 0 }),
    });
    spies.mode.value = "wall"; // seeded on a re-claim; seedPauseFallback fires the loop-top branch
    spies.parkForWallOutcome = "refused";
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(spies.parkForWallCalls, 1, "the loop-top wall branch attempted the park");
    assert.strictEqual(spies.clearWallModeCalls, 1, "a refused loop-top wall park clears the sticky wall mode");
    assert.strictEqual(result.walled, undefined, "a refused park does NOT park");
    assert.strictEqual(result.branch, "agent/issue-5", "the run continued and finished");
  });
});

describe("3282 Claude historical completion wall routing", () => {
  for (const route of ["spent", "pending", "budget", "trip", "refusal", "refusal-extension", "extension", "iteration"] as const) {
    for (const accepted of (route === "extension" || route === "iteration" ? [true] : [true, false])) it(`3282 ${route} history without a flight attempt; hold ${accepted}`, async () => {
      let dispatches = 0, parks = 0, takes = 0, holds = 0;
      const cancelled = { value: false };
      const { ctx } = makeCtx({
        planApproved: true, approvedPlan: "approved", sessionId: "sess-1", completionInterlock: true, recordCompletionAttempt: async () => ({ unmet: [], attemptCount: 2 }),
        config: { max_iterations: 1, run_timeout_seconds: 0.02 },
        cancelRequested: () => cancelled.value,
        reportIteration: async () => route.startsWith("refusal") ? undefined : ({
          completionAttempts: 1, totalWallSeconds: route === "trip" ? 0.02 : 60,
          usedWallSeconds: route === "spent" ? 60 : 0,
          pauseRequested: route === "pending", budgetExhausted: route === "budget",
        }),
        pauseModeRequested: () => route === "pending" ? "wall" : null,
        enterCompletionHold: async (_reason, options) => {
          holds++;
          assert.equal(options?.allowDegradedCapture, true);
          return accepted;
        },
        parkForWall: async () => {
          assert.equal(++parks, 1, "3282 historical wall must not retry wall parking");
          return "refused";
        },
        takeWallParkRefresh: () => {
          takes++;
          return { completionAttempts: 1, totalSeconds: route === "refusal-extension" ? 120 : 60, usedSeconds: 60 };
        },
      });
      const queryFn: SdkQueryFn = params => {
        dispatches++;
        assert.ok(dispatches <= 1, "no model redrive after a historical wall");
        return (async function* () {
          for await (const _ of params.prompt) { /* drain */ }
          if (["trip", "refusal", "refusal-extension"].includes(route))
            yield* hangUntilAbort(params.options.abortController!.signal) as AsyncIterable<SDKMessage>;
          else if (route === "extension") yield signalDone();
          yield resultSuccess();
        })();
      };
      const running = new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      if (route === "iteration") {
        await assert.rejects(running, /iteration/);
        assert.equal(holds, 0, "history alone must not change iteration routing");
      } else {
        const result = await running;
        if (route === "extension") {
          assert.equal(holds, 0); assert.equal(result.completionHeld, undefined);
        } else {
          assert.ok(accepted ? result.completionHeld : result.walled);
          assert.equal(holds, 1);
        }
      }
      assert.equal(dispatches, ["spent", "pending", "budget"].includes(route) ? 0 : 1);
      assert.equal(parks, route.startsWith("refusal") ? 1 : 0);
      assert.equal(takes, parks, "refusal evidence is consumed once");
    });
  }

  it("3282 history survives zero and missing ACKs before a pending wall", async () => {
    let reports = 0, dispatches = 0, holds = 0;
    const { ctx } = makeCtx({
      planApproved: true, approvedPlan: "approved", sessionId: "sess-1", completionInterlock: true, recordCompletionAttempt: async () => ({ unmet: [], attemptCount: 2 }),
      config: { max_iterations: 5 },
      reportIteration: async () => {
        reports++;
        return reports === 1 ? { completionAttempts: 1 }
          : reports === 2 ? { completionAttempts: 0 } : { pauseRequested: true };
      },
      pauseModeRequested: () => reports >= 3 ? "wall" : null,
      enterCompletionHold: async () => { holds++; return true; },
    });
    const { queryFn } = fakeTurns([() => {
      dispatches++;
      return (async function* () { yield resultSuccess(); })();
    }]);
    assert.ok((await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx)).completionHeld);
    assert.equal(dispatches, 2); assert.equal(holds, 1);
  });

  it("3282 cancellation racing a resumed historical hold wins", async () => {
    let cancelled = false, holds = 0;
    let release!: () => void, entered!: () => void;
    const admitted = new Promise<void>(resolve => { entered = resolve; });
    const barrier = new Promise<void>(resolve => { release = resolve; });
    const { ctx } = makeCtx({
      planApproved: true, approvedPlan: "approved", sessionId: "sess-1", completionInterlock: true, recordCompletionAttempt: async () => ({ unmet: [], attemptCount: 2 }),
      reportIteration: async () => ({ completionAttempts: 1, budgetExhausted: true }),
      cancelRequested: () => cancelled,
      enterCompletionHold: async () => { holds++; entered(); await barrier; return true; },
    });
    const { queryFn } = fakeTurns([[signalDone(), resultSuccess()]]);
    const running = new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    let watchdog: NodeJS.Timeout | undefined;
    try {
      await Promise.race([admitted, running.then(() => {
        throw new Error("3282 run ended before historical hold admission");
      }), new Promise<never>((_, reject) => {
        watchdog = setTimeout(() => reject(new Error("3282 hold admission timed out")), 2000);
      })]);
      cancelled = true;
    } finally { clearTimeout(watchdog); release(); }
    await assert.rejects(running, /cancel/);
    assert.equal(holds, 1);
  });
});


describe("3282 Claude historical interruption regressions", () => {
  it("3282 historical-only idle remains an idle error without hold or wall park", async () => {
    const { ctx, spies } = makeCtx({ planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
      completionInterlock: true, config: { idle_timeout_seconds: 0.02, run_timeout_seconds: 5 },
      reportIteration: async () => ({ completionAttempts: 1 }),
    });
    const { queryFn } = fakeTurns([hangUntilAbort]);
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run stalled: no agent activity within the idle timeout/);
    assert.deepEqual(spies.enterCompletionHoldCalls, []);
    assert.equal(spies.parkForWallCalls, 0);
  });

  for (const accepted of [true, false]) it(`3282 wall PauseNowSignal during first implement turn uses history; hold ${accepted}`, async () => {
    const controller = new AbortController();
    let mode: "wall" | null = null;
    let dispatches = 0, holds = 0;
    const { ctx, spies } = makeCtx({ planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
      completionInterlock: true, signal: controller.signal,
      reportIteration: async () => ({ completionAttempts: 1 }),
      pauseModeRequested: () => mode,
      enterCompletionHold: async (_reason, options) => { holds++; assert.equal(options?.allowDegradedCapture, true); return accepted; },
    });
    const queryFn: SdkQueryFn = params => (async function* () {
      for await (const _ of params.prompt) { /* drain */ }
      dispatches++;
      assert.equal(dispatches, 1);
      mode = "wall";
      controller.abort(new PauseNowSignal());
      yield* hangUntilAbort(params.options.abortController!.signal) as AsyncIterable<SDKMessage>;
    })();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.ok(accepted ? result.completionHeld : result.walled);
    assert.equal(holds, 1); assert.equal(dispatches, 1);
    assert.equal(spies.parkForWallCalls, 0);
  });

  it("3282 owner now pause precedes historical budget exhaustion", async () => {
    let pauses = 0, dispatches = 0;
    const { ctx, spies } = makeCtx({ planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
      completionInterlock: true,
      reportIteration: async () => ({ completionAttempts: 1, budgetExhausted: true, pauseRequested: true }),
      pauseModeRequested: () => "now",
      parkForPause: async () => { pauses++; return true; },
    });
    const queryFn: SdkQueryFn = () => { dispatches++; throw new Error("owner pause must precede dispatch"); };
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.ok(result.pausedAt); assert.equal(pauses, 1); assert.equal(dispatches, 0);
    assert.deepEqual(spies.enterCompletionHoldCalls, []); assert.equal(spies.parkForWallCalls, 0);
  });
});


describe("3282 Claude lead-request refresh precedence", () => {
  for (const boundary of ["owner now", "final iteration"] as const) it(`3282 lead-request spent refresh preserves ${boundary} precedence`, async () => {
    let reports = 0, dispatches = 0, attempts = 0, pauses = 0, holds = 0;
    const reportIterations: number[] = [];
    const { ctx, spies } = makeCtx({
      kind: "issue", interactive: false,
      planApproved: true, approvedPlan: "approved", sessionId: "sess-1",
      completionInterlock: true,
      config: { max_iterations: boundary === "final iteration" ? 1 : 3, iteration_park_version: 1 },
      parkForIteration: async () => assert.fail("post-attempt dynamic bound must preserve existing routing"),
      reportIteration: async iteration => {
        reportIterations.push(iteration);
        reports++;
        assert.ok(reports <= 2, "only the loop ACK and lead-request refresh are allowed");
        return { completionAttempts: reports === 1 ? 0 : 1, totalWallSeconds: 60,
          usedWallSeconds: reports === 1 ? 0 : 60,
          pauseRequested: reports === 2 && boundary === "owner now" };
      },
      pauseModeRequested: () => reports >= 2 && boundary === "owner now" ? "now" : null,
      recordCompletionAttempt: async () => { attempts++; return { unmet: ["m2"], attemptCount: 1 }; },
      parkForPause: async () => { pauses++; return true; },
      enterCompletionHold: async (reason, options) => {
        holds++;
        assert.equal(boundary, "final iteration");
        assert.equal(reason, "run reached its milestone-scaled implement/review iteration budget without completing");
        assert.equal(options?.allowDegradedCapture, undefined);
        return true;
      },
    });
    const queryFn: SdkQueryFn = params => (async function* () {
      assert.equal(++dispatches, 1, "the refresh must stop before another provider turn");
      for await (const _ of params.prompt) { /* drain */ }
      yield signalDone("sess-1", { owner_decision_requested: { reason: "Need owner input" } });
      yield resultSuccess();
    })();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.equal(reports, 2); assert.deepEqual(reportIterations, [1, 1], "the second ACK must be the lead-request refresh, not a new loop iteration");
    assert.equal(dispatches, 1); assert.equal(attempts, 1);
    assert.equal(pauses, boundary === "owner now" ? 1 : 0);
    assert.equal(holds, boundary === "final iteration" ? 1 : 0);
    assert.equal(Boolean(result.pausedAt), boundary === "owner now");
    assert.equal(Boolean(result.completionHeld), boundary === "final iteration");
    assert.equal(result.walled, undefined); assert.equal(spies.parkForWallCalls, 0);
  });
});

describe("M3 finite allowance wall redrive", () => {
  it("M3 predispatch refused wall preserves allowance one for genuine work", async () => {
    const controller = new AbortController();
    let mode: "wall" | null = null;
    let boundaries = 0, dispatches = 0, walls = 0, parks = 0;
    const acks: number[] = [];
    const { ctx } = makeCtx({
      planApproved: true, approvedPlan: "Approved", sessionId: "sess-1", kind: "issue",
      config: { max_iterations: 1, iteration_park_version: 1 }, signal: controller.signal,
      reportIteration: async n => { acks.push(n); return { completionAttempts: 0 }; },
      pullSafetySteer: () => {
        if (++boundaries === 1) { mode = "wall"; controller.abort(new PauseNowSignal()); }
        return undefined;
      },
      pauseModeRequested: () => mode,
      parkForWall: async () => {
        walls++;
        assert.equal(dispatches, 0, "the dropped turn never reached the provider");
        return "refused";
      },
      clearWallMode: () => { mode = null; },
      takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 60, usedSeconds: 0 }),
      recordCompletionAttempt: async () => { assert.fail("no completion attempt"); },
      parkForIteration: async at => {
        parks++;
        assert.equal(dispatches, 1, "genuine work completed before parking");
        assert.deepEqual(at, { iterationCount: 1, maxIterations: 1 });
        return "parked";
      },
    });
    const queryFn: SdkQueryFn = params => (async function* () {
      for await (const _ of params.prompt) { /* drain */ }
      assert.equal(++dispatches, 1, "no extra dispatch");
      yield { type: "assistant", session_id: "sess-1", message: { content: [
        { type: "tool_use", id: "read-before-dispatch", name: "Read", input: { file_path: "a.txt" } },
      ] } } as unknown as SDKMessage;
      yield resultSuccess();
    })();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.equal(walls, 1); assert.equal(parks, 1); assert.equal(dispatches, 1);
    assert.deepEqual(acks, [1, 1]);
    assert.deepEqual(result.iterationParked, { outcome: "parked" });
    assert.equal(result.prSummary, undefined);
    assert.equal(result.completionHeld, undefined);
  });

  for (const outcome of ["parked", "refused"] as const) it(`M3 interrupted last iteration wall ${outcome} does not count uncompleted work`, async () => {
    const runSignal = new AbortController();
    let mode: "wall" | null = null, calls = 0, walls = 0, parks = 0;
    const acks: number[] = [];
    const { ctx } = makeCtx({
      planApproved: true, approvedPlan: "Approved", sessionId: "sess-1",
      config: { max_iterations: 1, iteration_park_version: 1 }, kind: "issue",
      signal: runSignal.signal,
      reportIteration: async n => { acks.push(n); return { completionAttempts: 0 }; },
      pauseModeRequested: () => mode,
      parkForWall: async () => { walls++; return outcome; },
      clearWallMode: () => { mode = null; },
      takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 60, usedSeconds: 0 }),
      parkForIteration: async at => { parks++; assert.deepEqual(at, { iterationCount: 1, maxIterations: 1 }); return "parked"; },
    });
    const queryFn: SdkQueryFn = params => (async function* () {
      for await (const _ of params.prompt) { /* drain */ }
      if (++calls === 1) {
        mode = "wall"; runSignal.abort(new PauseNowSignal());
        yield* hangUntilAbort(params.options.abortController!.signal) as AsyncIterable<SDKMessage>;
      } else {
        assert.equal(calls, 2, "only the genuinely completed redrive consumes the allowance");
        yield { type: "assistant", session_id: "sess-1", message: { content: [
          { type: "tool_use", id: "read-m3", name: "Read", input: { file_path: "a.txt" } },
        ] } } as unknown as SDKMessage;
        yield resultSuccess();
      }
    })();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.equal(walls, 1); assert.equal(calls, outcome === "refused" ? 2 : 1);
    assert.equal(parks, outcome === "refused" ? 1 : 0);
    assert.deepEqual(acks, outcome === "refused" ? [1, 1] : [1]);
    assert.deepEqual(result.iterationParked, outcome === "refused" ? { outcome: "parked" } : undefined);
    assert.equal(Boolean(result.walled), outcome === "parked");
  });
});

// ── Issue #5155: the planning phase parks at the wall ───────────────────────────────────────────────────
// The plan gate holds the run at `awaiting_approval`, never a wall-parkable `running`, so a planning wall
// trip used to be terminal. The planning turn now takes the capture-first wall park (ctx.parkForWall) like
// the implement loop, a REFUSED park re-drives the same prompt with the extension counted once, and a stop
// at the wall leaves run() as a `walled` / `completionHeld` result.

const WALL_REASON = "run exceeded its wall-clock timeout";
const APPROVE: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
type Clock = ReturnType<typeof overflowClock>;

function textFrame(sessionId: string, text = "thinking"): SDKMessage {
  return { type: "assistant", session_id: sessionId, message: { content: [{ type: "text", text }] } } as unknown as SDKMessage;
}

function apiError429(sessionId: string): SDKMessage {
  return {
    type: "result", subtype: "success", is_error: true, api_error_status: 429, result: "API Error: 429",
    terminal_reason: "api_error", session_id: sessionId,
  } as unknown as SDKMessage;
}

/** A turn that emits `frames`, then exhausts its armed wall: the mocked clock passes the wall's own delay,
 *  the wall timer fires and the turn's abort signal lands, as in production. */
function wallTrips(clock: Clock, wallMs: number, frames: SDKMessage[] = []): Script {
  return (signal) => ({
    async *[Symbol.asyncIterator]() {
      yield* frames;
      clock.move(wallMs); clock.deliver((d) => d === wallMs); await drain();
      yield* hangUntilAbort(signal);
    },
  });
}

interface RecordedTurn { resume?: string; prompt?: string }

/** fakeTurns that also records each turn's resumed session and its prompt text. */
function recordedTurns(scripts: Script[]): { queryFn: SdkQueryFn; turns: RecordedTurn[] } {
  const turns: RecordedTurn[] = [];
  let i = 0;
  const queryFn: SdkQueryFn = (params) => {
    const script = scripts[Math.min(i++, scripts.length - 1)]!;
    const turn: RecordedTurn = { resume: params.options.resume };
    turns.push(turn);
    return (async function* () {
      for await (const p of params.prompt) {
        const content = (p as { message?: { content?: unknown } }).message?.content;
        turn.prompt = typeof content === "string" ? content : JSON.stringify(content);
      }
      if (typeof script === "function") yield* script(params.options.abortController!.signal) as AsyncIterable<SDKMessage>;
      else for (const m of script) yield m;
    })();
  };
  return { queryFn, turns };
}

/** A real steering channel on claim generation 1: it latches a tripped credential switch exactly as the
 *  runner's channel does, with no poll loop running. */
function switchChannel(): SteeringChannel {
  return new SteeringChannel({} as WorkerClient, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: 1 });
}

/** The gate: returns `verdicts` in order (the last repeats) and records each presented plan. */
function gateOf(verdicts: PlanVerdict[], presented: string[]): RunContext["gatePlan"] {
  let i = 0;
  return async (plan: string) => {
    presented.push(plan);
    return verdicts[Math.min(i++, verdicts.length - 1)]!;
  };
}

describe("Issue #5155 the planning phase parks at the wall", () => {
  for (const outcome of ["parked", "undeliverable"] as const) it(`an exhausted first plan turn parks once and run() resolves walled (${outcome})`, async (t) => {
    const clock = overflowClock(t);
    const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000)]);
    const presented: string[] = [];
    const parks: Array<{ completedCount: number; total?: number }> = [];
    const { ctx, spies } = makeCtx({
      config: { run_timeout_seconds: 100 },
      gatePlan: gateOf([APPROVE], presented),
      parkForWall: async (at) => { parks.push(at); return outcome; },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
    assert.deepEqual(result.walled, { reason: WALL_REASON }, "the planning stop leaves run() as a walled result");
    assert.equal(result.completionHeld, undefined);
    assert.equal(result.laneUnsettled, undefined, "no guarded lane, nothing unsettled");
    assert.equal(result.branch, "agent/issue-5");
    assert.deepEqual(parks, [{ completedCount: 0 }], "exactly one park, before any milestone");
    assert.equal(turns.length, 1, "no re-drive after a park");
    assert.deepEqual(presented, [], "no plan reached the gate");
    assert.equal(spies.clearWallModeCalls, 0, "only a refusal clears the wall mode");
    assert.deepEqual(spies.enterCompletionHoldCalls, []);
    clock.assertSafe();
  });

  it("a cancelled park outcome raises the cancel instead of a stop", async (t) => {
    const clock = overflowClock(t);
    const { queryFn } = recordedTurns([wallTrips(clock, 100_000)]);
    const { ctx, spies } = makeCtx({ config: { run_timeout_seconds: 100 } });
    spies.parkForWallOutcome = "cancelled";
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx), { message: "run cancelled" });
    assert.equal(spies.parkForWallCalls, 1);
  });

  describe("a refused park re-drives and counts the extension once", () => {
    const cases = [
      { name: "the server's own remaining time", refresh: { completionAttempts: 0, totalSeconds: 200, usedSeconds: 150 }, allowance: undefined, armed: 50_000, armedCount: 2 },
      { name: "at least the default allowance", refresh: { completionAttempts: 0, totalSeconds: 200, usedSeconds: 199.5 }, allowance: undefined, armed: 5_000, armedCount: 2 },
      { name: "at least the configured allowance", refresh: { completionAttempts: 0, totalSeconds: 200, usedSeconds: 199.5 }, allowance: 7_000, armed: 7_000, armedCount: 2 },
      // No totals: the wall is at least one claim-time wall again (turns 1 and 2); the served total then lifts
      // the implementation turn on top of it, since there was no high-water mark to write back.
      { name: "a claim-time wall when the refusal carries no totals", refresh: { completionAttempts: 0 }, allowance: undefined, armed: 100_000, armedCount: 2 },
    ] as const;
    for (const c of cases) it(`re-arms ${c.name}`, async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([
        wallTrips(clock, 100_000, [textFrame("sess-new")]),
        [submitPlan("plan", "sess-new"), resultSuccess("sess-new")],
        [signalDone("sess-new"), resultSuccess("sess-new")],
      ]);
      const presented: string[] = [];
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        gatePlan: gateOf([APPROVE], presented),
        // The ACK implementation turn's report serves the same extension the refusal carried.
        reportIteration: async () => ({ totalWallSeconds: 200, completionAttempts: 0 }),
        takeWallParkRefresh: () => c.refresh,
      });
      spies.parkForWallOutcome = "refused";
      const result = await new SdkExecutor(nullLogger(), homeDir, {
        queryFn, timeoutNow: clock.now, ...(c.allowance === undefined ? {} : { redriveAllowanceMs: c.allowance }),
      }).run(ctx);
      assert.equal(result.walled, undefined, "a refusal is not a stop");
      assert.equal(result.branch, "agent/issue-5");
      assert.deepEqual(presented, ["plan"]);
      assert.deepEqual(turns.map((x) => x.resume), [undefined, "sess-new", "sess-new"],
        "the re-drive resumes the session the tripped turn established");
      assert.equal(turns[1]!.prompt, turns[0]!.prompt, "the same prompt is re-driven");
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(spies.clearWallModeCalls, 1, "a refusal clears the sticky wall mode");
      const armed = (ms: number) => clock.requests.filter((r) => r.delay === ms && r.unrefs === 1 && !r.interval).length;
      assert.equal(armed(c.armed), c.armedCount, `the re-driven plan turn is armed at ${c.armed} ms`);
      if ("totalSeconds" in c.refresh) {
        // The extension is lifted once: the implementation turn's served total (200 s) is the refusal's own
        // total, already written back to the high-water mark, so it lifts nothing again.
        assert.equal(armed(150_000) + armed(200_000), 0, "the same extension is not lifted a second time in implementation");
      }
      clock.assertSafe();
    });
  });

  describe("a newer control stops the re-drive after a refused park", () => {
    type Control = "cancel" | "fence" | "disk" | "now" | "switch";
    const expectations: Array<{ control: Control; check: (error: unknown) => boolean }> = [
      { control: "cancel", check: (e) => e instanceof Error && e.message === "run cancelled" },
      { control: "fence", check: (e) => e instanceof Error && e.message === "run cancelled" },
      { control: "disk", check: (e) => e instanceof DiskParkSignal },
      { control: "now", check: (e) => e instanceof PauseNowSignal },
      { control: "switch", check: (e) => e instanceof CredentialSwitchSignal },
    ];
    for (const { control, check } of expectations) it(`${control} raised while the park was being refused wins over the re-drive`, async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000), [submitPlan("plan"), resultSuccess()]]);
      let cancelled = false, fenced = false, switchPending = false;
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        cancelRequested: () => cancelled,
        claimFenced: () => fenced,
        credentialSwitchPending: () => switchPending,
        takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 200, usedSeconds: 100 }),
        // The control lands after the wall mode was cleared, the last point before the re-drive.
        clearWallMode: () => {
          spies.clearWallModeCalls++;
          spies.mode.value = control === "disk" ? "disk" : control === "now" ? "now" : null;
          cancelled = control === "cancel";
          fenced = control === "fence";
          switchPending = control === "switch";
        },
      });
      spies.parkForWallOutcome = "refused";
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx), check);
      assert.equal(turns.length, 1, "no provider turn after the control");
      assert.equal(spies.parkForWallCalls, 1);
    });

    for (const settled of ["applied", "gave_up"] as const) it(`a switch that already settled (${settled}) does not block the re-drive`, async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000), [submitPlan("plan"), resultSuccess()], [signalDone(), resultSuccess()]]);
      const channel = switchChannel();
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        credentialSwitchPending: () => channel.pendingCredentialSwitch() !== undefined,
        takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 200, usedSeconds: 100 }),
        parkForWall: async () => {
          spies.parkForWallCalls++;
          channel.tripCredentialSwitch(1, "op-1");
          assert.notEqual(channel.pendingCredentialSwitch(), undefined, "the switch is pending while the park is in flight");
          channel.settleCredentialSwitch("op-1", settled);
          return "refused";
        },
      });
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
      assert.equal(result.branch, "agent/issue-5");
      assert.equal(turns.length, 3, "the refusal re-drove the plan turn and the run implemented");
    });

    it("a switch still pending when the park is refused stops the re-drive", async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000), [submitPlan("plan"), resultSuccess()]]);
      const channel = switchChannel();
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        credentialSwitchPending: () => channel.pendingCredentialSwitch() !== undefined,
        takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 200, usedSeconds: 100 }),
        parkForWall: async () => {
          spies.parkForWallCalls++;
          channel.tripCredentialSwitch(1, "op-1");
          return "refused";
        },
      });
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx),
        (e: unknown) => e instanceof CredentialSwitchSignal);
      assert.equal(turns.length, 1);
    });

    it("a switch that arrives inside a revision's defer window does not block the re-drive and lands at the revised gate", async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        wallTrips(clock, 100_000),
        [submitPlan("revised", "sess-1"), resultSuccess("sess-1")],
      ]);
      const channel = switchChannel();
      const presented: string[] = [];
      const { ctx } = makeCtx({
        config: { run_timeout_seconds: 100 },
        credentialSwitchPending: () => channel.pendingCredentialSwitch() !== undefined,
        takeWallParkRefresh: () => ({ completionAttempts: 0, totalSeconds: 200, usedSeconds: 100 }),
        // The window the runner opens around a revision turn: a switch tripped inside it is held, not pending.
        deferCredentialSwitch: async (run) => {
          channel.beginCredentialSwitchDefer();
          try { return await run(); } finally { channel.endCredentialSwitchDefer(); }
        },
        parkForWall: async () => {
          channel.tripCredentialSwitch(1, "op-2");
          assert.equal(channel.pendingCredentialSwitch(), undefined, "inside the window the switch is deferred");
          return "refused";
        },
        gatePlan: async (plan) => {
          presented.push(plan);
          if (presented.length === 1) return { kind: "revise", feedback: "tighten step 2", automatic: true, round: 1 };
          // The window closed: the next poll trips the held switch, and the gate wait rejects with it.
          channel.tripCredentialSwitch(1, "op-2");
          if (channel.pendingCredentialSwitch() !== undefined) throw new CredentialSwitchSignal();
          return APPROVE;
        },
      });
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx),
        (e: unknown) => e instanceof CredentialSwitchSignal);
      assert.deepEqual(presented, ["plan", "revised"], "the revision was re-driven and its plan reached the gate before the switch");
      assert.equal(turns.length, 3);
    });
  });

  it("a wall trip with no park seam wired rethrows the wall error unchanged", async (t) => {
    const clock = overflowClock(t);
    const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000)]);
    const { ctx, spies } = makeCtx({ config: { run_timeout_seconds: 100 }, parkForWall: undefined });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx), { message: WALL_REASON });
    assert.equal(turns.length, 1);
    assert.equal(spies.clearWallModeCalls, 0);
  });

  it("an eval trial's wall error from the park seam propagates", async (t) => {
    const clock = overflowClock(t);
    const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000)]);
    const { ctx } = makeCtx({
      config: { run_timeout_seconds: 100 },
      parkForWall: async () => { throw new EvalTrialError("wall_exceeded"); },
    });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx),
      (e: unknown) => e instanceof EvalTrialError && e.message === "wall_exceeded");
    assert.equal(turns.length, 1);
  });

  describe("a refusal that proves earlier completion attempts takes the hold, never a re-drive", () => {
    for (const accepted of [true, false]) it(`the hold is ${accepted ? "accepted" : "refused by the sink"}`, async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000), [submitPlan("plan"), resultSuccess()]]);
      const holds: Array<{ reason: string; options?: { allowDegradedCapture?: boolean } }> = [];
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        completionInterlock: true,
        takeWallParkRefresh: () => ({ completionAttempts: 2, totalSeconds: 200, usedSeconds: 100 }),
        enterCompletionHold: async (reason, options) => { holds.push({ reason, options }); return accepted; },
      });
      spies.parkForWallOutcome = "refused";
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
      assert.deepEqual(holds, [{ reason: WALL_REASON, options: { allowDegradedCapture: true } }]);
      if (accepted) {
        assert.deepEqual(result.completionHeld, { reason: WALL_REASON });
        assert.equal(result.walled, undefined);
      } else {
        assert.deepEqual(result.walled, { reason: WALL_REASON }, "a hold the sink refuses ends walled, as the implement loop does");
        assert.equal(result.completionHeld, undefined);
      }
      assert.equal(turns.length, 1, "no re-drive");
      assert.equal(spies.clearWallModeCalls, 0, "the wall mode stays: the run stops at the wall");
    });

    it("without the completion interlock the same refusal re-drives", async (t) => {
      const clock = overflowClock(t);
      const { queryFn, turns } = recordedTurns([wallTrips(clock, 100_000), [submitPlan("plan"), resultSuccess()], [signalDone(), resultSuccess()]]);
      const { ctx, spies } = makeCtx({
        config: { run_timeout_seconds: 100 },
        takeWallParkRefresh: () => ({ completionAttempts: 2, totalSeconds: 200, usedSeconds: 100 }),
      });
      spies.parkForWallOutcome = "refused";
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, timeoutNow: clock.now }).run(ctx);
      assert.equal(result.completionHeld, undefined);
      assert.equal(turns.length, 3);
      assert.deepEqual(spies.enterCompletionHoldCalls, []);
    });
  });
});

describe("Issue #5155 a wall request reaches the park during planning", () => {
  /** The server-authored `wall` pause the steering channel delivers: the sticky mode and an abort of the
   *  run signal with a PauseNowSignal, as route('pause', 'wall') does. */
  function serverWall(spies: Spies, runSignal: AbortController): (signal: AbortSignal) => AsyncIterable<unknown> {
    return (signal) => ({
      async *[Symbol.asyncIterator]() {
        spies.mode.value = "wall";
        runSignal.abort(new PauseNowSignal());
        yield* hangUntilAbort(signal);
      },
    });
  }

  for (const outcome of ["parked", "refused"] as const) it(`a server wall pause that aborts the first plan turn reaches parkForWall (${outcome})`, async () => {
    const runSignal = new AbortController();
    const spiesRef: { s?: Spies } = {};
    const { queryFn, turns } = recordedTurns([
      (signal) => serverWall(spiesRef.s!, runSignal)(signal),
      [submitPlan("plan", "sess-new"), resultSuccess("sess-new")],
      [signalDone("sess-new"), resultSuccess("sess-new")],
    ]);
    const { ctx, spies } = makeCtx({
      signal: runSignal.signal,
      takeWallParkRefresh: () => ({ completionAttempts: 0 }),
    });
    spiesRef.s = spies;
    spies.parkForWallOutcome = outcome;
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.equal(spies.parkForWallCalls, 1);
    if (outcome === "parked") {
      assert.deepEqual(result.walled, { reason: WALL_REASON });
      assert.equal(turns.length, 1);
    } else {
      assert.equal(result.walled, undefined);
      assert.equal(spies.clearWallModeCalls, 1);
      assert.equal(turns.length, 3, "the refused park re-drove the plan turn and the run implemented");
    }
  });

  describe("a plan revision hook rejected by a wall request", () => {
    const humanRevise: PlanVerdict = { kind: "revise", feedback: "tighten step 2", inputId: 4 };

    for (const outcome of ["parked", "refused"] as const) it(`beforePlanRevisionTurn throwing the wall PauseNowSignal parks before any dispatch (${outcome})`, async () => {
      const { queryFn, turns } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        [submitPlan("revised", "sess-1"), resultSuccess("sess-1")],
        [signalDone("sess-1"), resultSuccess("sess-1")],
      ]);
      const presented: string[] = [];
      let hooks = 0, defersOpen = 0, defersReleased = 0;
      const { ctx, spies } = makeCtx({
        gatePlan: gateOf([humanRevise, APPROVE], presented),
        beforePlanRevisionTurn: async () => {
          // The production hook's own control check (PlanRevisionRecovery.checkControl) throws on a wall request.
          if (hooks++ === 0) { spies.mode.value = "wall"; throw new PauseNowSignal(); }
        },
        openCredentialSwitchDefer: () => { defersOpen++; return { release: () => { defersReleased++; } }; },
        takeWallParkRefresh: () => ({ completionAttempts: 0 }),
      });
      spies.parkForWallOutcome = outcome;
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(defersOpen, defersReleased, "the revision's defer window is closed whichever way the stop leaves");
      if (outcome === "parked") {
        assert.deepEqual(result.walled, { reason: WALL_REASON });
        assert.equal(turns.length, 1, "no revision turn was dispatched");
        assert.deepEqual(presented, ["plan"]);
        assert.equal(hooks, 1);
      } else {
        assert.equal(result.walled, undefined);
        assert.equal(hooks, 2, "the refused park re-entered the hook, which then admitted the turn");
        assert.deepEqual(presented, ["plan", "revised"]);
        assert.equal(spies.clearWallModeCalls, 1);
      }
    });

    it("a refused park after a retry-hook wall rejection re-enters the same hook with the same cause", async () => {
      const { queryFn, turns } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        [apiError429("failed-1")],
        [apiError429("failed-2")],
        [submitPlan("revised", "failed-2"), resultSuccess("failed-2")],
        [signalDone("failed-2"), resultSuccess("failed-2")],
      ]);
      const presented: string[] = [];
      const causes: unknown[] = [];
      const { ctx, spies } = makeCtx({
        gatePlan: gateOf([humanRevise, APPROVE], presented),
        beforePlanRevisionTurn: async () => {},
        retryPlanRevisionTurn: async (cause) => {
          causes.push(cause);
          if (causes.length === 1) { spies.mode.value = "wall"; throw new PauseNowSignal(); }
        },
        takeWallParkRefresh: () => ({ completionAttempts: 0 }),
      });
      spies.parkForWallOutcome = "refused";
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 1, emptyTurnMaxRetries: 1 }).run(ctx);
      assert.equal(result.walled, undefined);
      assert.equal(causes.length, 2, "the hook ran again after the refusal");
      assert.equal(causes[1], causes[0], "with the same transient cause, so its re-drive count and backoff are kept");
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(turns[3]!.resume, "failed-2", "the redrive resumes the failed turn's session");
      assert.deepEqual(presented, ["plan", "revised"]);
    });

    it("a parked retry-hook wall rejection stops the plan phase without re-entering the hook", async () => {
      const { queryFn } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        [apiError429("failed-1")],
        [apiError429("failed-2")],
      ]);
      let hooks = 0;
      const { ctx, spies } = makeCtx({
        gatePlan: gateOf([humanRevise], []),
        beforePlanRevisionTurn: async () => {},
        retryPlanRevisionTurn: async () => { hooks++; spies.mode.value = "wall"; throw new PauseNowSignal(); },
      });
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 1, emptyTurnMaxRetries: 1 }).run(ctx);
      assert.deepEqual(result.walled, { reason: WALL_REASON });
      assert.equal(hooks, 1);
      assert.equal(spies.parkForWallCalls, 1);
    });

    it("a non-wall rejection of a revision hook is rethrown unchanged and never parks", async () => {
      const boom = new Error("revision hook failed");
      const { queryFn } = recordedTurns([[submitPlan("plan", "sess-1"), resultSuccess("sess-1")]]);
      const { ctx, spies } = makeCtx({
        gatePlan: gateOf([humanRevise], []),
        beforePlanRevisionTurn: async () => { throw boom; },
      });
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), (e: unknown) => e === boom);
      assert.equal(spies.parkForWallCalls, 0);
    });

    it("a `now` pause rejecting the revision hook is rethrown unchanged and never parks", async () => {
      const { queryFn } = recordedTurns([[submitPlan("plan", "sess-1"), resultSuccess("sess-1")]]);
      const { ctx, spies } = makeCtx({
        gatePlan: gateOf([humanRevise], []),
        beforePlanRevisionTurn: async () => { spies.mode.value = "now"; throw new PauseNowSignal(); },
      });
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), PauseNowSignal);
      assert.equal(spies.parkForWallCalls, 0);
    });
  });

  describe("a wall request already pending when planning starts (seeded on a reclaim)", () => {
    it("parks before the first provider turn: zero queries, one park, walled", async () => {
      const { queryFn, turns } = recordedTurns([[submitPlan("plan"), resultSuccess()]]);
      const presented: string[] = [];
      const { ctx, spies } = makeCtx({ gatePlan: gateOf([APPROVE], presented) });
      spies.mode.value = "wall";
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      assert.deepEqual(result.walled, { reason: WALL_REASON });
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(turns.length, 0, "the provider was never asked");
      assert.deepEqual(presented, []);
    });

    it("a refused seeded park clears the mode and dispatches exactly one plan turn", async () => {
      const { queryFn, turns } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        [signalDone("sess-1"), resultSuccess("sess-1")],
      ]);
      const presented: string[] = [];
      const { ctx, spies } = makeCtx({ gatePlan: gateOf([APPROVE], presented), takeWallParkRefresh: () => ({ completionAttempts: 0 }) });
      spies.mode.value = "wall";
      spies.parkForWallOutcome = "refused";
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      assert.equal(result.walled, undefined);
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(spies.clearWallModeCalls, 1);
      assert.deepEqual(presented, ["plan"]);
      assert.equal(turns.length, 2, "one plan turn, then the implementation turn");
    });

    it("a refused seeded park yields to a newer `now` pause before any provider turn", async () => {
      const { queryFn, turns } = recordedTurns([[submitPlan("plan"), resultSuccess()]]);
      const { ctx, spies } = makeCtx({
        clearWallMode: () => { spies.clearWallModeCalls++; spies.mode.value = "now"; },
        takeWallParkRefresh: () => ({ completionAttempts: 0 }),
      });
      spies.mode.value = "wall";
      spies.parkForWallOutcome = "refused";
      await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), PauseNowSignal);
      assert.equal(turns.length, 0);
    });

    it("a seeded wall with no park seam dispatches as before", async () => {
      const { queryFn, turns } = recordedTurns([[submitPlan("plan"), resultSuccess()]]);
      const presented: string[] = [];
      const { ctx, spies } = makeCtx({ gatePlan: gateOf([APPROVE], presented), parkForWall: undefined });
      spies.mode.value = "wall";
      await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx).catch(() => undefined);
      assert.equal(turns.length >= 1, true, "the plan turn dispatched");
      assert.deepEqual(presented, ["plan"]);
    });

    it("an owner revision round with the seed parks before dispatching the revision turn", async () => {
      const { queryFn, turns } = recordedTurns([
        [submitPlan("plan", "sess-1"), resultSuccess("sess-1")],
        [submitPlan("revised", "sess-1"), resultSuccess("sess-1")],
      ]);
      const presented: string[] = [];
      const { ctx, spies } = makeCtx({
        // The wall request lands while the plan waits at the gate; the owner's revision then wakes the run.
        gatePlan: async (plan) => {
          presented.push(plan);
          spies.mode.value = "wall";
          return { kind: "revise", feedback: "tighten step 2", inputId: 4 };
        },
      });
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      assert.deepEqual(result.walled, { reason: WALL_REASON });
      assert.equal(spies.parkForWallCalls, 1);
      assert.equal(turns.length, 1, "the revision turn was never dispatched");
      assert.deepEqual(presented, ["plan"]);
    });
  });
});
