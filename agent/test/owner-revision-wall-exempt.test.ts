import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { it, type TestContext } from "node:test";
import type { SDKMessage, SDKUserMessage } from "@anthropic-ai/claude-agent-sdk";
import type { RunContext } from "../src/executor.js";
import { SdkExecutor, TransientRecoveryError, type SdkExecutorOptions, type SdkQueryFn } from "../src/sdk-executor.js";
import { PauseNowSignal, type PlanVerdict } from "../src/steering.js";
import { nonexistentWorktreeFactory, nullLogger } from "./helpers.js";
import { overflowClock } from "./overflow-clock.js";

const SOURCE = "# Submitted plan";
const REVISED = "# Revised plan";
const FEEDBACK = "Add a rollback procedure";
const REVISION: PlanVerdict = { kind: "revise", feedback: FEEDBACK, inputId: 41 };
const APPROVE: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
const WALL = { reason: "run exceeded its wall-clock timeout" };
const SESSION = "planning-session";
// The SDK normalizes positive seconds to whole milliseconds.
const ZERO_WALL_SECONDS = 0.0001;
const nonexistentWorktree = nonexistentWorktreeFactory("uzi-owner-revision-wall");

function assistant(content: unknown[]): SDKMessage {
  return { type: "assistant", session_id: SESSION, message: { content } } as unknown as SDKMessage;
}

function tool(name: string, input: object): SDKMessage {
  return assistant([{ type: "tool_use", id: name, name: `mcp__uzi__${name}`, input }]);
}

function success(numTurns = 1): SDKMessage {
  return { type: "result", subtype: "success", is_error: false, num_turns: numTurns, session_id: SESSION } as SDKMessage;
}

function plan(markdown: string): SDKMessage[] {
  return [tool("submit_plan", { plan_md: markdown }), success()];
}

const transient = {
  type: "result", subtype: "success", is_error: true, api_error_status: 429,
  terminal_reason: "api_error", result: "API Error: 429", session_id: SESSION,
} as SDKMessage;

type Turn = SDKMessage[] | ((params: Parameters<SdkQueryFn>[0]) => AsyncIterable<SDKMessage>);

function setup(t: TestContext, scripts: Turn[], options: Partial<SdkExecutorOptions> = {}) {
  const home = mkdtempSync(join(tmpdir(), "uzi-owner-revision-wall-home-"));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const starts: { prompt: string; resume: string | undefined }[] = [];
  const gates: { markdown: string; settles: number | undefined }[] = [];
  const events: string[] = [];
  const queryFn: SdkQueryFn = params => (async function* () {
    const script = scripts[starts.length];
    assert.ok(script, `unexpected provider turn ${starts.length + 1}`);
    let prompt = "";
    for await (const frame of params.prompt) prompt += JSON.stringify((frame as SDKUserMessage).message.content);
    starts.push({ prompt, resume: params.options.resume });
    yield* typeof script === "function" ? script(params) : script;
  })();
  const ctx: RunContext = {
    runId: "owner-revision-wall",
    issueIid: 5,
    issueTitle: "Fix login",
    issueDescription: "Implement the change",
    worktreePath: nonexistentWorktree(),
    branch: "agent/issue-5",
    emit: () => {},
    oauthToken: "fixture-oauth",
    agents: [],
    config: { run_timeout_seconds: ZERO_WALL_SECONDS, idle_timeout_seconds: 100 },
    approvedPlan: SOURCE,
    planApproved: false,
    resumePhase: "awaiting_approval",
    sessionId: SESSION,
    takeResumedGateEvent: async () => REVISION,
    gatePlan: async (markdown, _milestones, _persisted, settles) => {
      events.push(`gate:${markdown}`);
      gates.push({ markdown, settles });
      return APPROVE;
    },
    pullFollowUps: () => [],
    reportIteration: () => {},
    parkForWall: async () => {
      events.push("park");
      return "parked";
    },
  };
  return { executor: new SdkExecutor(nullLogger(), home, { queryFn, ...options }), ctx, events, gates, starts };
}

it("a reclaimed owner revision clarifies, recovers prose and retries at zero wall, settles, then parks at implementation", async t => {
  const backoffs: number[] = [];
  const prose = [assistant([{ type: "text", text: "I can describe the rollback." }]), success()];
  const { executor, ctx, events, gates, starts } = setup(t, [
    [tool("ask_user", { questions: [{ question: "Which target?", header: "Target" }] }), success()],
    prose,
    prose,
    [success(0)],
    [transient],
    [transient],
    plan(REVISED),
  ], {
    emptyTurnBackoffBaseMs: 10,
    emptyTurnMaxRetries: 2,
    emptyTurnSleep: async ms => { backoffs.push(ms); },
  });
  let admissions = 0;
  ctx.beforePlanRevisionTurn = async () => { admissions++; };
  ctx.askUser = async () => {
    events.push("answer");
    return { kind: "answer", answers: ["Use the staging database"] };
  };
  ctx.askPlanMissing = async () => {
    events.push("prose guidance");
    return { kind: "answer", answers: ["Use the rollback checklist"] };
  };
  ctx.retryPlanRevisionTurn = async cause => {
    assert.ok(cause instanceof TransientRecoveryError && cause.providerOrigin);
    assert.equal(starts.length, 6, "the owner retry follows the bounded in-process retries");
    events.push("revision retry");
  };
  ctx.onModelTurnSettled = async processed => {
    assert.ok(processed > 0);
    events.push(`settled:${starts.length}`);
  };

  assert.deepEqual((await executor.run(ctx)).walled, WALL);
  assert.deepEqual(gates, [{ markdown: REVISED, settles: 41 }]);
  assert.deepEqual(events, [
    "settled:1", "answer", "settled:2", "settled:3", "prose guidance",
    "revision retry", "settled:7", `gate:${REVISED}`, "park",
  ]);
  assert.equal(admissions, 5, "a fenced admission precedes each logical revision round");
  assert.deepEqual(backoffs, [10, 20], "an empty and a transient result both back off at zero wall");
  assert.deepEqual(starts.map(start => start.resume), Array(7).fill(SESSION));
  assert.match(starts[0]!.prompt, /Add a rollback procedure/);
  assert.match(starts[1]!.prompt, /Use the staging database/);
  assert.match(starts[4]!.prompt, /Use the rollback checklist/);
  assert.equal(starts[6]!.prompt, starts[3]!.prompt, "redrive retains the guided continuation");
});

for (const wall of ["zero", "positive"] as const) {
  it(`a ${wall} wall allows signal recovery without debiting the owner revision's reap or retry backoff`, async t => {
    const clock = overflowClock(t);
    const reap: string[] = [];
    const backoffs: number[] = [];
    const implementationArms: number[] = [];
    const deadPid = 900_041;
    const dies: Turn = params => (async function* () {
      params.options.spawnClaudeCodeProcess?.({
        command: "claude", args: [], env: {}, signal: params.options.abortController!.signal,
      });
      yield assistant([{ type: "text", text: "Preparing rollback" }]);
      throw Object.assign(new Error("Claude Code process terminated by signal SIGTERM"), {
        errorClass: "process_killed_by_signal", signal: "SIGTERM",
      });
    })();
    const revision: Turn[] = [[success(0)], dies, plan(REVISED)];
    // 1,000 ms total less the 100 ms of initial planning leaves 900 ms for implementation.
    const initial: Turn = async function* () {
      clock.move(100);
      yield* plan(SOURCE);
    };
    const implement: Turn = async function* (params) {
      implementationArms.push(...clock.pending().filter(timer => timer.delay <= 1_000).map(timer => timer.delay));
      clock.move(899);
      clock.deliver(delay => delay <= 1_000);
      assert.equal(params.options.abortController!.signal.aborted, false, "implementation has time left at 899 ms");
      clock.move(1);
      clock.deliver(delay => delay <= 1_000);
      assert.equal(params.options.abortController!.signal.aborted, true, "implementation trips at 900 ms");
      yield success();
    };
    const { executor, ctx, gates, starts } = setup(t,
      wall === "positive" ? [initial, ...revision, implement] : revision,
      {
        timeoutNow: clock.now,
        emptyTurnMaxRetries: 1,
        emptyTurnBackoffBaseMs: 10,
        emptyTurnSleep: async ms => { backoffs.push(ms); clock.move(30); },
        spawn: () => ({ pid: deadPid }),
        rootStartTime: () => 1,
        kill: () => { assert.fail("the confirmed dead CLI must not be killed again"); },
        killCliGroup: pgid => {
          assert.equal(pgid, deadPid);
          reap.push("kill");
          clock.move(40);
          return true;
        },
        cliGroupPresent: pgid => {
          assert.equal(pgid, deadPid);
          if (reap.length === 1) {
            reap.push("present");
            queueMicrotask(() => { clock.move(25); clock.deliver(delay => delay === 25); });
            return true;
          }
          reap.push("absent");
          return false;
        },
      },
    );
    if (wall === "positive") {
      ctx.config = { run_timeout_seconds: 1, idle_timeout_seconds: 100 };
      ctx.approvedPlan = undefined;
      ctx.resumePhase = undefined;
      ctx.sessionId = null;
      const gate = ctx.gatePlan!;
      ctx.gatePlan = async (...args) => args[0] === SOURCE ? REVISION : gate(...args);
    }

    assert.deepEqual((await executor.run(ctx)).walled, WALL);
    assert.deepEqual(gates, [{ markdown: REVISED, settles: 41 }]);
    assert.deepEqual(backoffs, [10]);
    assert.deepEqual(reap, ["kill", "present", "absent"]);
    const deadTurn = wall === "positive" ? 2 : 1;
    assert.equal(starts[deadTurn + 1]!.resume, SESSION);
    assert.equal(starts[deadTurn + 1]!.prompt, starts[deadTurn]!.prompt);
    assert.equal(starts.length, wall === "positive" ? 5 : 3);
    assert.deepEqual(implementationArms, wall === "positive" ? [900] : []);
  });
}

it("a server wall request parks an owner revision even when its local clock is exempt", async t => {
  const abort = new AbortController();
  const { executor, ctx, events, gates, starts } = setup(t, [async function* (params) {
    abort.abort(new PauseNowSignal());
    assert.equal(params.options.abortController!.signal.aborted, true);
    yield success();
  }]);
  ctx.signal = abort.signal;
  ctx.pauseModeRequested = () => abort.signal.aborted ? "wall" : null;

  assert.deepEqual((await executor.run(ctx)).walled, WALL);
  assert.equal(starts.length, 1);
  assert.deepEqual(events, ["park"]);
  assert.deepEqual(gates, [], "the interrupted revision remains unapplied");
});

it("a refused server wall park restores the charged budget for implementation while the revision stays exempt", async t => {
  const clock = overflowClock(t);
  const abort = new AbortController();
  const { executor, ctx, events, gates, starts } = setup(t, [
    async function* () {
      abort.abort(new PauseNowSignal());
      yield success();
    },
    async function* (params) {
      clock.move(3_000);
      clock.deliver(delay => delay === 2_000);
      if (params.options.abortController!.signal.aborted) return;
      yield* plan(REVISED);
    },
    async function* (params) {
      assert.deepEqual(clock.pending().filter(timer => timer.delay <= 5_000).map(timer => timer.delay), [2_000]);
      clock.move(2_000);
      clock.deliver(delay => delay === 2_000);
      assert.equal(params.options.abortController!.signal.aborted, true);
      yield success();
    },
  ], { timeoutNow: clock.now, redriveAllowanceMs: 0 });
  ctx.signal = abort.signal;
  let cleared = false;
  ctx.pauseModeRequested = () => abort.signal.aborted && !cleared ? "wall" : null;
  ctx.clearWallMode = () => { cleared = true; };
  ctx.parkForWall = async () => {
    events.push(cleared ? "park" : "refused");
    return cleared ? "parked" : "refused";
  };
  ctx.takeWallParkRefresh = () => ({ totalSeconds: 5, usedSeconds: 3 });
  ctx.reportIteration = async () => ({ totalWallSeconds: 5 });

  assert.deepEqual((await executor.run(ctx)).walled, WALL);
  assert.deepEqual(gates, [{ markdown: REVISED, settles: 41 }]);
  assert.deepEqual(events, ["refused", `gate:${REVISED}`, "park"]);
  assert.equal(starts.length, 3);
  assert.deepEqual(starts[0], starts[1], "the refused park redrives the same revision and session");
});
