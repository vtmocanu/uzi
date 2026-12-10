import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { Options as SdkOptions, SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import type { EmittedMessage, RunContext } from "../src/executor.js";
import type { PlanVerdict } from "../src/steering.js";
import { CredentialSwitchSignal, PauseNowSignal } from "../src/steering.js";
import { nonexistentWorktreeFactory, nullLogger } from "./helpers.js";
import { m3Calls } from "./m3-recovery-fixture.js";
import { honouredSettings } from "./phase-settings-fake.js";
import { PhaseSwitchUnverifiedError } from "../src/phase-switch-unverified.js";
import type { ClaimConfig } from "../src/protocol.js";

// PRD #1247 M5b — the SdkExecutor half of a held-state credential switch, driven directly (the
// pause-honor.test.ts harness shape): a switch that lands MID-TURN must abort the in-flight SDK
// turn so driveTurn throws a CredentialSwitchSignal, and that signal must PROPAGATE out of run()
// (the implement loop's turn catch does NOT swallow it, unlike a PauseNowSignal which it parks) so
// the runner's release state machine can take it. Two trip mechanisms, both exercised:
//   1. the shared abort controller aborted WITH a CredentialSwitchSignal reason (onSignal maps it),
//   2. the re-armable ctx.onCredentialSwitch interrupt (a switch that lands after the controller
//      was already spent) — mirrors ctx.onPauseNow.

const OAUTH = "dummy-oauth-token-do-not-scan-0000";
const FAKE_PAT = "dummy-forge-pat-do-not-scan-1111";
const FAKE_JOIN_TOKEN = "dummy-join-token-do-not-scan-2222";

const nonexistentWorktree = nonexistentWorktreeFactory("uzi-switch-sdk");

function barrier<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

function submitPlan(plan: string, sessionId = "sess-1"): SDKMessage {
  return {
    type: "assistant",
    session_id: sessionId,
    message: { content: [{ type: "tool_use", id: "t1", name: "mcp__uzi__submit_plan", input: { plan_md: plan } }] },
  } as unknown as SDKMessage;
}
function resultSuccess(sessionId = "sess-1"): SDKMessage {
  return { type: "result", subtype: "success", is_error: false, num_turns: 1, session_id: sessionId } as unknown as SDKMessage;
}

type Script = SDKMessage[] | ((signal: AbortSignal) => AsyncIterable<unknown>);

function fakeTurns(scripts: Script[]): { queryFn: SdkQueryFn; turnCount: () => number } {
  let i = 0;
  let count = 0;
  const queryFn: SdkQueryFn = (params) => {
    const script = scripts[Math.min(i, scripts.length - 1)]!;
    i++;
    count++;
    return (async function* () {
      for await (const _ of params.prompt) {
        /* drain */
      }
      const s = typeof script === "function" ? script(params.options.abortController!.signal) : script;
      if (Array.isArray(s)) for (const m of s) yield m;
      else yield* s as AsyncIterable<SDKMessage>;
    })();
  };
  return { queryFn, turnCount: () => count };
}

/** A turn that hangs until its signal aborts — a genuinely in-flight turn to interrupt. */
function hangUntilAbort(signal: AbortSignal): AsyncIterable<unknown> {
  return {
    // eslint-disable-next-line require-yield
    async *[Symbol.asyncIterator]() {
      await new Promise<void>((resolve) => {
        if (signal.aborted) return resolve();
        const keepAlive = setInterval(() => {}, 1_000);
        signal.addEventListener("abort", () => {
          clearInterval(keepAlive);
          resolve();
        }, { once: true });
      });
    },
  };
}

function makeCtx(overrides: Partial<RunContext> = {}): { ctx: RunContext; emits: EmittedMessage[] } {
  const emits: EmittedMessage[] = [];
  const verdict: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
  const ctx: RunContext = {
    runId: "r-switch",
    issueIid: 9,
    issueTitle: "Fix thing",
    issueDescription: "please implement",
    worktreePath: nonexistentWorktree(),
    branch: "agent/issue-9",
    emit: (m) => emits.push(m),
    oauthToken: OAUTH,
    agents: [],
    config: null,
    sessionId: null,
    gatePlan: async () => verdict,
    pullFollowUps: () => [],
    checkpoint: async () => {},
    reportIteration: async () => undefined,
    ...overrides,
  };
  return { ctx, emits };
}

let homeDir: string;
let saved: Record<string, string | undefined>;

beforeEach(() => {
  homeDir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-switch-sdk-home-"));
  saved = { UZI_WORKER_TOKEN: process.env.UZI_WORKER_TOKEN, UZI_FORGE_PAT: process.env.UZI_FORGE_PAT };
  process.env.UZI_WORKER_TOKEN = FAKE_JOIN_TOKEN;
  process.env.UZI_FORGE_PAT = FAKE_PAT;
});

afterEach(() => {
  fs.rmSync(homeDir, { recursive: true, force: true });
  for (const [k, v] of Object.entries(saved)) {
    if (v === undefined) delete process.env[k];
    else process.env[k] = v;
  }
});

describe("SdkExecutor — credential switch mid-turn (PRD #1247 M5b)", () => {
  it("propagates a CredentialSwitchSignal out of run() when the shared controller aborts with that reason mid-turn", async () => {
    // Plan turn, then an implement turn that HANGS until aborted. At iteration 1 the shared
    // controller is aborted WITH a CredentialSwitchSignal (what steering does) — onSignal maps the
    // reason to REASON_CREDENTIAL_SWITCH, driveTurn throws a CredentialSwitchSignal, and the turn
    // catch RE-THROWS it (it neither parks like a pause nor fails like a cancel).
    const { queryFn } = fakeTurns([
      [submitPlan("# Plan"), resultSuccess()],
      (signal) => hangUntilAbort(signal),
    ]);
    const cancel = new AbortController();
    const { ctx } = makeCtx({
      signal: cancel.signal,
      reportIteration: async (n) => {
        if (n === 1) cancel.abort(new CredentialSwitchSignal());
        return undefined;
      },
    });
    await assert.rejects(
      new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx),
      (e) => e instanceof CredentialSwitchSignal,
      "the mid-turn switch propagates as a CredentialSwitchSignal (never a cancel/failed, never a park)",
    );
  });

  it("propagates a CredentialSwitchSignal via the re-armable onCredentialSwitch interrupt (controller already spent)", async () => {
    // No controller abort here — the switch arrives through the re-armable interrupt the executor
    // registers (ctx.onCredentialSwitch), which trips the current turn with REASON_CREDENTIAL_SWITCH.
    // This is the path that fires when the shared controller has already been consumed.
    const { queryFn } = fakeTurns([
      [submitPlan("# Plan"), resultSuccess()],
      (signal) => hangUntilAbort(signal),
    ]);
    let switchCb: (() => void) | undefined;
    const localAbort = new AbortController();
    const { ctx } = makeCtx({
      // The turn hangs on THIS signal; the interrupt's trip aborts the turn's own abort controller,
      // not this one, so we release the hang manually right after tripping.
      signal: localAbort.signal,
      onCredentialSwitch: (cb) => {
        switchCb = cb;
      },
      reportIteration: async (n) => {
        if (n === 1) {
          switchCb?.(); // trip via the re-armable interrupt (REASON_CREDENTIAL_SWITCH)
          localAbort.abort(); // release the hanging turn so driveTurn reaches its trip guard
        }
        return undefined;
      },
    });
    await assert.rejects(
      new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx),
      (e) => e instanceof CredentialSwitchSignal,
      "the re-armable interrupt trips the turn as a credential switch",
    );
  });
});

// PRD #1247 M5b (data-integrity fix) — the executor now handles the switch IN PLACE via
// ctx.attemptCredentialSwitch instead of always propagating it. A "released" outcome ends the run
// with switchReleased surfaced (the runner skips finalize); a "gave_up" outcome CONTINUES the run on
// the OLD token (a restarted turn, or a re-presented gate/question/follow-up wait). Driven directly
// with a fake attemptCredentialSwitch so the dispatch is provable with no runner and no steering.

/** An implement/done turn: a text frame plus signal_done, then a success result. */
function doneTurn(sessionId = "sess-1"): SDKMessage[] {
  return [
    {
      type: "assistant",
      session_id: sessionId,
      message: {
        content: [
          { type: "text", text: "done implementing" },
          { type: "tool_use", id: "d", name: "mcp__uzi__signal_done", input: {} },
        ],
      },
    } as unknown as SDKMessage,
    resultSuccess(sessionId),
  ];
}

describe("SdkExecutor — sticky terminal cancellation", () => {
  for (const interruption of ["switch", "pause"] as const) {
    it(`interrupts a live provider turn after a declined ${interruption} spent the shared listener`, { timeout: 10_000 }, async (t) => {
      const shared = new AbortController();
      const terminal = new AbortController();
      const resumed = barrier<AbortSignal>();
      t.after(() => terminal.abort());
      let recoveries = 0;
      const { queryFn, turnCount } = fakeTurns([
        [submitPlan("# Plan"), resultSuccess()],
        (signal) => {
          shared.abort(interruption === "switch" ? new CredentialSwitchSignal() : new PauseNowSignal());
          return hangUntilAbort(signal);
        },
        (signal) => {
          resumed.resolve(signal);
          return hangUntilAbort(signal);
        },
      ]);
      const { ctx } = makeCtx({
        signal: shared.signal,
        terminalLifecycleSignal: terminal.signal,
        attemptCredentialSwitch: async () => { recoveries++; return "gave_up"; },
        parkForPause: async () => { recoveries++; return false; },
      });
      const rejected = assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run cancelled/);
      const currentSignal = await resumed.promise;
      assert.equal(shared.signal.aborted, true, "the shared once-listener has already fired");
      assert.equal(currentSignal.aborted, false, "recovery started a genuinely live SDK turn");
      assert.equal(recoveries, 1);
      terminal.abort();
      assert.equal(currentSignal.aborted, true, "the stable signal aborts the current provider controller");
      await rejected;
      assert.equal(turnCount(), 3, "no turn starts after terminal cancellation");
    });
  }

  for (const phase of ["planning", "implementation"] as const) {
    for (const terminalKind of ["signal", "claim fence"] as const) {
      it(`does not restart ${phase} after terminal ${terminalKind} during awaited switch settlement`, { timeout: 10_000 }, async () => {
        const shared = new AbortController();
        const terminal = new AbortController();
        const settling = barrier<void>();
        const cleanup = barrier<"gave_up">();
        let fenced = false;
        let attempts = 0;
        const interrupted: Script = (signal) => {
          shared.abort(new CredentialSwitchSignal());
          return hangUntilAbort(signal);
        };
        const scripts: Script[] = phase === "planning"
          ? [interrupted, [submitPlan("# Plan"), resultSuccess()], doneTurn()]
          : [[submitPlan("# Plan"), resultSuccess()], interrupted, doneTurn()];
        const { queryFn, turnCount } = fakeTurns(scripts);
        const { ctx } = makeCtx({
          signal: shared.signal,
          ...(terminalKind === "signal" ? { terminalLifecycleSignal: terminal.signal } : {}),
          claimFenced: () => fenced,
          attemptCredentialSwitch: async () => {
            attempts++;
            settling.resolve();
            return cleanup.promise;
          },
        });
        const rejected = assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run cancelled/);
        await settling.promise;
        const before = turnCount();
        assert.equal(shared.signal.reason instanceof CredentialSwitchSignal, true);
        // The switch owns the first trip. Terminal arrives while marker cleanup is still awaited.
        if (terminalKind === "signal") terminal.abort();
        else fenced = true;
        assert.equal(turnCount(), before);
        cleanup.resolve("gave_up");
        await rejected;
        assert.equal(attempts, 1, "the earlier switch reached settlement");
        assert.equal(turnCount(), phase === "planning" ? 1 : 2, "recovery must not start another provider turn");
      });
    }
  }

  it("does not restart implementation when terminal arrives during a declined pause refusal", { timeout: 10_000 }, async () => {
    const shared = new AbortController();
    const terminal = new AbortController();
    const refusing = barrier<void>();
    const refusal = barrier<boolean>();
    let parks = 0;
    const { queryFn, turnCount } = fakeTurns([
      [submitPlan("# Plan"), resultSuccess()],
      (signal) => {
        shared.abort(new PauseNowSignal());
        return hangUntilAbort(signal);
      },
      doneTurn(),
    ]);
    const { ctx } = makeCtx({
      signal: shared.signal,
      terminalLifecycleSignal: terminal.signal,
      parkForPause: async () => {
        parks++;
        refusing.resolve();
        return refusal.promise;
      },
    });
    const rejected = assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run cancelled/);
    await refusing.promise;
    terminal.abort();
    refusal.resolve(false);
    await rejected;
    assert.equal(parks, 1, "the earlier pause won its trip and reached the refusal barrier");
    assert.equal(turnCount(), 2, "no provider turn starts after the refusal settles");
  });

  it("rejects an already-aborted stable signal before starting a provider turn", async () => {
    const terminal = new AbortController();
    terminal.abort();
    const { queryFn, turnCount } = fakeTurns([doneTurn()]);
    const { ctx } = makeCtx({ terminalLifecycleSignal: terminal.signal });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run cancelled/);
    assert.equal(turnCount(), 0);
  });

  it("rejects an already-fenced claim without a terminal signal", async () => {
    const { queryFn, turnCount } = fakeTurns([doneTurn()]);
    const { ctx } = makeCtx({ claimFenced: () => true });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /run cancelled/);
    assert.equal(turnCount(), 0);
  });

  for (const setupError of [false, true]) {
    it(`removes the stable listener on ${setupError ? "phaseSetup error" : "normal completion"}`, async (t) => {
      const terminal = new AbortController();
      const add = t.mock.method(terminal.signal, "addEventListener");
      const remove = t.mock.method(terminal.signal, "removeEventListener");
      const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
      const { ctx } = makeCtx({
        terminalLifecycleSignal: terminal.signal,
        ...(setupError ? { oauthToken: "" } : {}),
      });
      const run = new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      if (setupError) await assert.rejects(run, /OAuth/i);
      else await run;
      assert.equal(add.mock.callCount(), 1);
      assert.equal(remove.mock.callCount(), 1);
      assert.equal(add.mock.calls[0]!.arguments[0], "abort");
      assert.equal(remove.mock.calls[0]!.arguments[1], add.mock.calls[0]!.arguments[1], "remove the exact installed callback");
    });
  }
});

describe("SdkExecutor — credential switch handled IN PLACE (PRD #1247 M5b data-integrity fix)", () => {
  it("RUNNING switch → attemptCredentialSwitch 'released' → run() ENDS with switchReleased, no throw", async () => {
    // Plan turn, then the implement turn is tripped at iteration 1 by aborting the shared controller
    // with a CredentialSwitchSignal reason. The turn catch calls attemptCredentialSwitch → "released"
    // and BREAKS the loop, so run() RESOLVES (never rejects) with switchReleased latched.
    const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()]]);
    const cancel = new AbortController();
    let attempts = 0;
    const { ctx } = makeCtx({
      signal: cancel.signal,
      attemptCredentialSwitch: async () => {
        attempts++;
        return "released";
      },
      reportIteration: async (n) => {
        if (n === 1) cancel.abort(new CredentialSwitchSignal());
        return undefined;
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, true, "the release is surfaced so the runner skips finalize");
    assert.strictEqual(attempts, 1, "the switch was handled in place exactly once");
  });

  it("RUNNING switch → attemptCredentialSwitch 'gave_up' → the loop CONTINUES on the old token and completes normally", async () => {
    // The iteration-1 implement turn is tripped by the switch; attemptCredentialSwitch returns
    // "gave_up", so the turn catch clears the trip and CONTINUES. The next iteration drives the done
    // turn and the run completes NORMALLY — no throw, and switchReleased is NOT surfaced (the run kept
    // executing rather than being released).
    const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    const cancel = new AbortController();
    let attempts = 0;
    const { ctx } = makeCtx({
      signal: cancel.signal,
      attemptCredentialSwitch: async () => {
        attempts++;
        return "gave_up";
      },
      reportIteration: async (n) => {
        if (n === 1) cancel.abort(new CredentialSwitchSignal());
        return undefined;
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined, "a give-up does NOT surface switchReleased — the run continued");
    assert.strictEqual(attempts, 1, "the switch was attempted once, in place");
  });

  it("HELD plan gate switch → 'gave_up' → RE-PRESENTS the gate on the old token, then a real approve completes the run", async () => {
    // The gate waiter rejects with a CredentialSwitchSignal (a run idling at the plan gate). The gate
    // wait's switch handling attempts the switch → "gave_up" → runThroughSwitch re-runs ctx.gatePlan
    // (re-present the gate). The SECOND gatePlan returns approve, so the run proceeds to implement and
    // completes — proving the gate stayed live on the old token after the give-up.
    const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let gateCalls = 0;
    let attempts = 0;
    const { ctx } = makeCtx({
      gatePlan: async () => {
        gateCalls++;
        if (gateCalls === 1) throw new CredentialSwitchSignal();
        return { kind: "approve", selection: { status: "absent" } };
      },
      attemptCredentialSwitch: async () => {
        attempts++;
        return "gave_up";
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined, "a gate give-up does NOT release — it re-waits");
    assert.strictEqual(gateCalls, 2, "the gate was RE-PRESENTED after the give-up");
    assert.strictEqual(attempts, 1, "the switch was attempted once at the gate");
  });

  it("HELD plan gate switch → 'released' → run() ENDS with switchReleased and NO implement turn runs", async () => {
    // A switch at the gate that RELEASES: phasePlanGate returns early with switchReleased, so run()
    // resolves without ever entering the implement loop (the reclaim re-presents this plan on the new
    // token). The done turn is scripted but must never be consumed.
    const { queryFn, turnCount } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let attempts = 0;
    const { ctx } = makeCtx({
      gatePlan: async () => {
        throw new CredentialSwitchSignal();
      },
      attemptCredentialSwitch: async () => {
        attempts++;
        return "released";
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, true, "a gate release is surfaced so the runner skips finalize");
    assert.strictEqual(attempts, 1, "the switch was attempted once at the gate");
    assert.strictEqual(turnCount(), 1, "only the plan turn ran — the release ended the run before implementing");
  });

  it("interactive follow-up wait switch → 'released' → run() ENDS with switchReleased", async () => {
    // An interactive task run parks at awaitFollowUp on a clean signal_done. The follow-up waiter
    // rejects with a CredentialSwitchSignal; the wait's switch handling attempts the switch →
    // "released" → the loop breaks with switchReleased surfaced.
    const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let attempts = 0;
    let followUpCalls = 0;
    const { ctx } = makeCtx({
      interactive: true,
      awaitFollowUp: async () => {
        followUpCalls++;
        throw new CredentialSwitchSignal();
      },
      attemptCredentialSwitch: async () => {
        attempts++;
        return "released";
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, true, "the follow-up-wait release is surfaced");
    assert.strictEqual(attempts, 1, "the switch was attempted once at the follow-up wait");
    assert.strictEqual(followUpCalls, 1, "the follow-up wait was entered once before the release");
  });

  it("interactive follow-up wait switch → 'gave_up' → RE-PARKS the wait on the old token, then a normal idle end completes", async () => {
    // The follow-up waiter rejects with a switch; attemptCredentialSwitch → "gave_up" → runThroughSwitch
    // re-parks the wait. The SECOND awaitFollowUp resolves with a normal idle end, so the run finalizes
    // normally (no release, no throw) — the audit flagged this waiter as previously untested.
    const { queryFn } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let attempts = 0;
    let followUpCalls = 0;
    const { ctx } = makeCtx({
      interactive: true,
      awaitFollowUp: async () => {
        followUpCalls++;
        if (followUpCalls === 1) throw new CredentialSwitchSignal();
        return { kind: "ended", reason: "idle" };
      },
      attemptCredentialSwitch: async () => {
        attempts++;
        return "gave_up";
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined, "a follow-up give-up does NOT release — it re-parks");
    assert.strictEqual(attempts, 1, "the switch was attempted once at the follow-up wait");
    assert.strictEqual(followUpCalls, 2, "the follow-up wait was RE-PARKED on the old token after the give-up");
  });
});

describe("SdkExecutor — credential switch during the plan source report (PRD #3914 M3)", () => {
  const revisingGate = () => {
    let gateCalls = 0;
    return {
      calls: () => gateCalls,
      gatePlan: async (): Promise<PlanVerdict> => {
        gateCalls++;
        return gateCalls === 1
          ? { kind: "revise", feedback: "tighten it" } as PlanVerdict
          : { kind: "approve", selection: { status: "absent" } };
      },
    };
  };
  const resumedAtGate = { planApproved: false, resumePhase: "awaiting_approval", approvedPlan: "# Submitted plan" } as const;

  it("PRD #3914 M3: a switch during the first plan source report gives up in place, retries the report, then plans", async () => {
    const { queryFn, turnCount } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let reports = 0;
    let attempts = 0;
    let turnsAtRetry = -1;
    const { ctx } = makeCtx({
      reportPlanAgentSource: async () => {
        reports++;
        if (reports === 1) throw new CredentialSwitchSignal();
        turnsAtRetry = turnCount();
      },
      attemptCredentialSwitch: async () => { attempts++; return "gave_up"; },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined);
    assert.strictEqual(attempts, 1, "the switch was attempted once, in place");
    assert.strictEqual(reports, 2, "the interrupted report was retried after the give-up");
    assert.strictEqual(turnsAtRetry, 0, "the retry ran before any provider turn");
    assert.strictEqual(turnCount(), 2, "planning and implementation both ran");
  });

  it("PRD #3914 M3: a switch during the first plan source report that releases starts no provider turn", async () => {
    const { queryFn, turnCount } = fakeTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    let reports = 0;
    let attempts = 0;
    const { ctx } = makeCtx({
      reportPlanAgentSource: async () => { reports++; throw new CredentialSwitchSignal(); },
      attemptCredentialSwitch: async () => { attempts++; return "released"; },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, true);
    assert.strictEqual(attempts, 1);
    assert.strictEqual(reports, 1);
    assert.strictEqual(turnCount(), 0, "no provider turn started after the release");
  });

  it("PRD #3914 M3: a switch during the revision's plan source report gives up in place and the revision stays deferred", async () => {
    const { queryFn, turnCount } = fakeTurns([[submitPlan("# Revised plan"), resultSuccess()], doneTurn()]);
    const gate = revisingGate();
    let reports = 0;
    let attempts = 0;
    let deferred = 0;
    let reportsInDefer = 0;
    let depth = 0;
    const { ctx } = makeCtx({
      ...resumedAtGate,
      gatePlan: gate.gatePlan,
      reportPlanAgentSource: async () => {
        reports++;
        if (depth > 0) reportsInDefer++;
        if (reports === 1) throw new CredentialSwitchSignal();
      },
      attemptCredentialSwitch: async () => { attempts++; return "gave_up"; },
      deferCredentialSwitch: async (fn) => {
        deferred++;
        depth++;
        try { return await fn(); } finally { depth--; }
      },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined);
    assert.strictEqual(attempts, 1, "the switch was attempted once, in place");
    assert.strictEqual(reports, 2, "the interrupted report was retried after the give-up");
    assert.strictEqual(reportsInDefer, 0, "the report runs before the deferred revision turn");
    assert.strictEqual(deferred, 1, "the revision turn still runs with the switch deferred");
    assert.strictEqual(gate.calls(), 2, "the revised plan was gated and approved");
    assert.strictEqual(turnCount(), 2, "the revision turn and implementation both ran");
  });

  it("PRD #3914 M3: a switch during the revision's plan source report that releases starts no provider turn", async () => {
    const { queryFn, turnCount } = fakeTurns([[submitPlan("# Revised plan"), resultSuccess()], doneTurn()]);
    const gate = revisingGate();
    let attempts = 0;
    let deferred = 0;
    const { ctx } = makeCtx({
      ...resumedAtGate,
      gatePlan: gate.gatePlan,
      reportPlanAgentSource: async () => { throw new CredentialSwitchSignal(); },
      attemptCredentialSwitch: async () => { attempts++; return "released"; },
      deferCredentialSwitch: async (fn) => { deferred++; return fn(); },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, true);
    assert.strictEqual(attempts, 1);
    assert.strictEqual(deferred, 0, "no revision turn was entered");
    assert.strictEqual(turnCount(), 0, "no provider turn started after the release");
  });
});

// Issue #4201 m2c: an "applied" hook outcome continues the run in place at EVERY executor site, exactly as a
// give-up does, but on the new token: the wait re-runs (or the turn restarts with the same resumeId and cwd)
// and the next provider turn spawns with the published credential in the shared env.
describe("SdkExecutor — an applied in-place credential switch (issue #4201)", () => {
  const NEW_OAUTH = "dummy-new-oauth-token-do-not-scan-9999";
  const askUserTurn = (): SDKMessage => ({
    type: "assistant",
    session_id: "sess-1",
    message: { content: [{ type: "tool_use", id: "ta", name: "mcp__uzi__ask_user", input: { questions: [{ question: "Which db?" }] } }] },
  } as unknown as SDKMessage);

  const parkRunTurn = (): SDKMessage => ({
    type: "assistant",
    session_id: "sess-1",
    message: { content: [{ type: "tool_use", id: "tp", name: "mcp__uzi__park_run", input: {} }] },
  } as unknown as SDKMessage);

  function recordingTurns(scripts: Script[]): { queryFn: SdkQueryFn; turns: Array<{ token: string | undefined; resume: string | undefined; cwd: string | undefined }> } {
    const turns: Array<{ token: string | undefined; resume: string | undefined; cwd: string | undefined }> = [];
    const { queryFn: inner } = fakeTurns(scripts);
    const queryFn: SdkQueryFn = (params) => {
      const env = params.options.env as Record<string, string | undefined>;
      turns.push({ token: env.CLAUDE_CODE_OAUTH_TOKEN, resume: params.options.resume, cwd: params.options.cwd });
      return inner(params);
    };
    return { queryFn, turns };
  }

  /** The runner's half, in miniature: publish the new credential, then answer "applied". */
  function applying() {
    const calls: Array<{ site: string; laneSettled: boolean }> = [];
    const credential = { token: OAUTH, ordinal: 0 };
    const overrides: Partial<RunContext> = {
      credential: () => ({ ...credential }),
      attemptCredentialSwitch: async (opts) => {
        calls.push({ site: opts?.site ?? "none", laneSettled: opts?.laneSettled ?? false });
        credential.token = NEW_OAUTH;
        credential.ordinal = 1;
        return "applied";
      },
    };
    return { calls, overrides };
  }
  const approve: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
  const revise = { kind: "revise", feedback: "tighten it" } as PlanVerdict;
  const resumedAtGate = { planApproved: false, resumePhase: "awaiting_approval", approvedPlan: "# Submitted plan" } as const;

  const cases: Array<{ site: string; build: () => { scripts: Script[]; ctx: Partial<RunContext>; settles: () => boolean; firstNewTurn: number } }> = [
    {
      site: "gate_resumed",
      build: () => {
        let n = 0;
        return {
          scripts: [doneTurn()],
          ctx: { ...resumedAtGate, takeResumedGateEvent: async () => { if (++n === 1) throw new CredentialSwitchSignal(); return undefined; } },
          settles: () => n === 2, firstNewTurn: 0,
        };
      },
    },
    {
      site: "plan_turn",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], doneTurn()],
          ctx: { reportPlanAgentSource: async () => { if (++n === 1) throw new CredentialSwitchSignal(); } },
          settles: () => n === 2, firstNewTurn: 0,
        };
      },
    },
    {
      site: "plan_gate",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], doneTurn()],
          ctx: { gatePlan: async () => { if (++n === 1) throw new CredentialSwitchSignal(); return approve; } },
          settles: () => n === 2, firstNewTurn: 1,
        };
      },
    },
    {
      site: "plan_gate_exhausted",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], doneTurn()],
          ctx: {
            config: { plan_max_revisions: 0 } as never,
            gatePlan: async () => { n++; if (n === 1) return revise; if (n === 2) throw new CredentialSwitchSignal(); return approve; },
          },
          settles: () => n === 3, firstNewTurn: 1,
        };
      },
    },
    {
      site: "plan_source",
      build: () => {
        let reports = 0;
        let gates = 0;
        return {
          scripts: [[submitPlan("# Revised plan"), resultSuccess()], doneTurn()],
          ctx: {
            ...resumedAtGate,
            gatePlan: async () => (++gates === 1 ? revise : approve),
            reportPlanAgentSource: async () => { if (++reports === 1) throw new CredentialSwitchSignal(); },
            deferCredentialSwitch: async (fn) => fn(),
          },
          settles: () => reports === 2, firstNewTurn: 0,
        };
      },
    },
    {
      site: "plan_gate_revision",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], [submitPlan("# Plan v2"), resultSuccess()], doneTurn()],
          ctx: {
            gatePlan: async () => { n++; if (n === 1) return revise; if (n === 2) throw new CredentialSwitchSignal(); return approve; },
            deferCredentialSwitch: async (fn) => fn(),
          },
          settles: () => n === 3, firstNewTurn: 2,
        };
      },
    },
    {
      site: "ask_user",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], [askUserTurn(), resultSuccess()], doneTurn()],
          ctx: { askUser: async () => { if (++n === 1) throw new CredentialSwitchSignal(); return { kind: "answer", answers: ["postgres"] }; } },
          settles: () => n === 2, firstNewTurn: 2,
        };
      },
    },
    {
      site: "follow_up",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], doneTurn(), doneTurn()],
          ctx: {
            interactive: true,
            awaitFollowUp: async () => {
              n++;
              if (n === 1) throw new CredentialSwitchSignal();
              if (n === 2) return { kind: "followup", id: 1, body: "one more thing" };
              return { kind: "ended", reason: "idle" };
            },
          },
          settles: () => n === 3, firstNewTurn: 2,
        };
      },
    },
    {
      // The lead's park_run signal re-enters the owner question; a switch landing there re-asks it in place.
      site: "question_reentry",
      build: () => {
        let n = 0;
        return {
          scripts: [[submitPlan("# Plan"), resultSuccess()], [parkRunTurn(), resultSuccess()], doneTurn()],
          ctx: {
            parkRunSupported: true,
            requestParkRun: async () => {
              if (++n === 1) throw new CredentialSwitchSignal();
              return { kind: "answer", answers: ["keep going"] };
            },
          },
          settles: () => n === 2, firstNewTurn: 2,
        };
      },
    },
  ];

  for (const c of cases) {
    it(`${c.site}: the wait re-runs and the next provider turn spawns on the new token`, async () => {
      const built = c.build();
      const { queryFn, turns } = recordingTurns(built.scripts);
      const hook = applying();
      const { ctx } = makeCtx({ ...built.ctx, ...hook.overrides });
      const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
      assert.strictEqual(result.switchReleased, undefined, "an apply never releases");
      assert.deepEqual(hook.calls, [{ site: c.site, laneSettled: true }], "the hook is told the site and that the lane is settled");
      assert.ok(built.settles(), "the interrupted wait ran again after the apply");
      assert.strictEqual(ctx.oauthToken, NEW_OAUTH, "ctx.oauthToken follows the published credential");
      assert.ok(turns.length > c.build().firstNewTurn, `a provider turn followed the apply: ${JSON.stringify(turns)}`);
      assert.ok(turns.slice(0, built.firstNewTurn).every((t) => t.token === OAUTH), "turns before the apply used the old token");
      assert.ok(turns.slice(built.firstNewTurn).every((t) => t.token === NEW_OAUTH), `turns after the apply use the new token: ${JSON.stringify(turns)}`);
      assert.strictEqual(new Set(turns.map((t) => t.cwd)).size, 1, "one cwd for every turn");
    });
  }

  it("implement_ready: the iteration-park readiness step re-runs after an apply, then parks on the new credential", async (t) => {
    // The readiness step is the callback runThroughSwitch wraps just before an iteration park; the switch lands
    // inside it (identified by the stack, since nothing else names that step).
    let fired = 0;
    const real = SdkExecutor.prototype.closeAndSettlePlanSummary;
    t.mock.method(SdkExecutor.prototype, "closeAndSettlePlanSummary", async function (this: SdkExecutor) {
      if (fired === 0 && new Error().stack?.includes("parkIteration")) { fired++; throw new CredentialSwitchSignal(); }
      return real.call(this);
    });
    const { queryFn, turns } = recordingTurns([[submitPlan("# Plan"), resultSuccess()], [resultSuccess()]]);
    const hook = applying();
    let parked = 0;
    const { ctx } = makeCtx({
      ...hook.overrides,
      kind: "issue",
      config: { max_iterations: 1, iteration_park_version: 1 },
      reportIteration: async () => ({ completionAttempts: 0 }),
      parkForIteration: async () => { parked++; return "parked"; },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(fired, 1, "the switch landed in the readiness step");
    assert.deepEqual(hook.calls, [{ site: "implement_ready", laneSettled: true }]);
    assert.strictEqual(result.switchReleased, undefined, "an apply never releases");
    assert.strictEqual(parked, 1, "the park ran after the apply");
    assert.deepEqual(result.iterationParked, { outcome: "parked" });
    assert.strictEqual(ctx.oauthToken, NEW_OAUTH, "the context follows the published credential");
    assert.ok(turns.every((x) => x.token === OAUTH), "no provider turn ran after the apply");
  });

  it("implement_turn: the aborted turn restarts in place with the same resumeId and cwd on the new token", async () => {
    const { queryFn, turns } = recordingTurns([[submitPlan("# Plan"), resultSuccess()], doneTurn()]);
    const cancel = new AbortController();
    const hook = applying();
    const { ctx } = makeCtx({
      ...hook.overrides,
      signal: cancel.signal,
      reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
    });
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
    assert.strictEqual(result.switchReleased, undefined);
    assert.deepEqual(hook.calls, [{ site: "implement_turn", laneSettled: true }]);
    const last = turns.at(-1)!;
    assert.strictEqual(last.token, NEW_OAUTH, "the restarted turn spawns on the new token");
    assert.ok(turns.slice(0, -1).every((t) => t.token === OAUTH));
    assert.strictEqual(new Set(turns.map((t) => t.cwd)).size, 1);
    assert.ok(last.resume === undefined || last.resume === "sess-1", "the restart continues the same session");
  });

  // Issue #4201 m2d: resume refusal after an applied in-place switch. The restarted turn resumes the same
  // session on the new credential; the new credential's account can refuse it.
  describe("resume refusal after an applied switch", () => {
    const initFrame = (session: string): SDKMessage =>
      ({ type: "system", subtype: "init", session_id: session, model: "m" }) as unknown as SDKMessage;
    /** A stream that fails before yielding any event (the CLI's pre-model resolution failure). */
    const failingStream = (message: string): AsyncIterable<SDKMessage> => ({
      [Symbol.asyncIterator]: () => ({ next: async () => { throw new Error(message); } }),
    });
    const refusal = (emits: EmittedMessage[]) =>
      emits.filter((e) => e.kind === "status" && (e.payload as { event?: string }).event === "resume_lineage_break");

    /** Issue #5065: the CLI's local refusal to resume a session whose transcript it never saved, as the
     *  pinned SDK yields it (probed offline): a RESULT frame, the first and only frame of the query, with no
     *  `api_error_status` and no `terminal_reason` key. `overrides` perturb one field per negative case. */
    const refusalFrame = (requestedId: string, overrides: Record<string, unknown> = {}): SDKMessage => ({
      type: "result",
      subtype: "error_during_execution",
      duration_ms: 0,
      duration_api_ms: 0,
      is_error: true,
      num_turns: 0,
      stop_reason: null,
      session_id: requestedId,
      total_cost_usd: 0,
      usage: {
        output_tokens_details: { thinking_tokens: 0 },
        input_tokens: 0,
        cache_creation_input_tokens: 0,
        cache_read_input_tokens: 0,
        output_tokens: 0,
        server_tool_use: { web_search_requests: 0, web_fetch_requests: 0 },
        service_tier: "standard",
        cache_creation: { ephemeral_1h_input_tokens: 0, ephemeral_5m_input_tokens: 0 },
        inference_geo: "",
        iterations: [],
        speed: "standard",
        fallback_credit: null,
      },
      modelUsage: {},
      permission_denials: [],
      uuid: "refusal-frame-fixture",
      errors: [`No conversation found with session ID: ${requestedId}`],
      result_index: 0,
      ...overrides,
    }) as unknown as SDKMessage;
    const textTurn = (session = "sess-1"): SDKMessage =>
      ({ type: "assistant", session_id: session, message: { content: [{ type: "text", text: "working" }] } }) as unknown as SDKMessage;
    const REFUSED_MESSAGE = "agent run failed: error_during_execution";
    /** A failure that left as the plain Error it always was (runner.ts untypedExecutionFailure checks this). */
    const assertPlainRefusal = (outcome: unknown): void => {
      assert.ok(outcome instanceof Error, String(outcome));
      assert.strictEqual(Object.getPrototypeOf(outcome), Error.prototype, "never the typed wrapper");
      assert.strictEqual(outcome.message, REFUSED_MESSAGE);
    };

    /** A turn script that records the prompt text its attempt was dispatched with. */
    function withPrompts(scripts: Script[], prompts: string[]): SdkQueryFn {
      let i = 0;
      return (params) => {
        const script = scripts[Math.min(i, scripts.length - 1)]!;
        i++;
        return (async function* () {
          let text = "";
          for await (const m of params.prompt) text += JSON.stringify(m);
          prompts.push(text);
          const out = typeof script === "function" ? script(params.options.abortController!.signal) : script;
          if (Array.isArray(out)) for (const m of out) yield m;
          else yield* out as AsyncIterable<SDKMessage>;
        })();
      };
    }

    /** `withPrompts` that also records each query's token, resume and cwd, like `recordingTurns`. */
    function recordingWithPrompts(scripts: Script[]) {
      const prompts: string[] = [];
      const turns: Array<{ token: string | undefined; resume: string | undefined; cwd: string | undefined }> = [];
      const inner = withPrompts(scripts, prompts);
      const queryFn: SdkQueryFn = (params) => {
        const env = params.options.env as Record<string, string | undefined>;
        turns.push({ token: env.CLAUDE_CODE_OAUTH_TOKEN, resume: params.options.resume, cwd: params.options.cwd });
        return inner(params);
      };
      return { queryFn, turns, prompts };
    }

    /** Plan turn, then the switch trips the first implement turn (reportIteration), the hook applies, and
     *  `restart` scripts the turn the restart runs; `after` scripts the turns that follow it. */
    async function drive(restart: Script, ...after: Script[]) {
      return driveWith({}, restart, ...after);
    }

    /** Issue #5065: `drive` with ctx overrides, a chosen plan text, and `before` turns that run, without the
     *  switch, ahead of the tripped one (the switch then trips at implement iteration `before.length + 1`).
     *  The run's own plan turn born the session ("sess-1"), and the runner read an empty owner history. */
    async function driveWith(
      opts: { ctx?: Partial<RunContext>; plan?: string; before?: Script[] },
      restart: Script,
      ...after: Script[]
    ) {
      const before = opts.before ?? [];
      const { queryFn, turns, prompts } = recordingWithPrompts([
        [initFrame("sess-1"), submitPlan(opts.plan ?? "# Plan"), resultSuccess()], ...before, restart, ...after,
      ]);
      const cancel = new AbortController();
      const hook = applying();
      const { ctx, emits } = makeCtx({
        ...hook.overrides,
        ownerHistoryEmpty: true,
        signal: cancel.signal,
        reportIteration: async (n) => { if (n === before.length + 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        ...opts.ctx,
      });
      const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
      return { turns, emits, outcome, prompts };
    }

    it("(a) an init session that is not the resumed one emits one lineage break and continues in the same cwd", async () => {
      const r = await drive([initFrame("fresh-sess"), ...doneTurn("fresh-sess")]);
      assert.strictEqual(r.outcome, undefined);
      const restart = r.turns.at(-1)!;
      assert.strictEqual(restart.token, NEW_OAUTH);
      assert.strictEqual(restart.resume, "sess-1", "the restart asked to resume the switch's session");
      const events = refusal(r.emits);
      assert.strictEqual(events.length, 1, "exactly one lineage break");
      assert.strictEqual((events[0]!.payload as { reason?: string }).reason, "credential_switch_resume_refused");
      assert.strictEqual(new Set(r.turns.map((t) => t.cwd)).size, 1, "the cwd is unchanged");
      assert.strictEqual(events[0]!.credentialEpochOrdinal, 1, "attributed to the new epoch");
    });

    it("a resumed init that matches emits no lineage break", async () => {
      const r = await drive([initFrame("sess-1"), ...doneTurn("sess-1")]);
      assert.strictEqual(r.outcome, undefined);
      assert.strictEqual(refusal(r.emits).length, 0);
    });

    it("(b) an allowlisted transcript-incompatibility with no model evidence restarts once with resume unset", async () => {
      let calls = 0;
      const failing: Script = () => {
        calls++;
        // The first restart attempt fails before any model event; the retry runs the done turn.
        if (calls === 1) return failingStream("No conversation found with session ID: sess-1");
        return (async function* () { for (const m of doneTurn("fresh-2")) yield m; })();
      };
      const r = await drive(failing);
      assert.strictEqual(r.outcome, undefined, String(r.outcome));
      const resumes = r.turns.slice(1).map((t) => t.resume);
      assert.strictEqual(resumes[0], "sess-1");
      assert.strictEqual(resumes[1], undefined, "the one restart runs with resume unset");
      assert.strictEqual(r.turns.length, 3);
      assert.strictEqual(new Set(r.turns.map((t) => t.cwd)).size, 1, "same cwd");
      assert.strictEqual(refusal(r.emits).length, 1);
      assert.strictEqual((refusal(r.emits)[0]!.payload as { reason?: string }).reason, "credential_switch_resume_refused");
    });

    /** A seeded resume parked at the plan gate whose first implement dispatch carries the interrupted-calls note.
     *  The switch trips at the resumed gate and the hook applies, so the implement turn that follows is a new
     *  ordinary turn (not an in-place restart) that resumes the session on the new credential. */
    function seededCtx(extra: Partial<RunContext> = {}) {
      const hook = applying();
      let n = 0;
      return makeCtx({
        ...hook.overrides,
        seeded: true, planApproved: false, resumePhase: "awaiting_approval", approvedPlan: "# Submitted plan", sessionId: "sess-1",
        takeResumedGateEvent: async () => { if (++n === 1) throw new CredentialSwitchSignal(); return undefined; },
        interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
        config: { max_iterations: 5 },
        getInterruptedCalls: () => m3Calls(),
        ...extra,
      } as Partial<RunContext>);
    }

    // The interrupted-calls note rides the first ordinary implement dispatch; this run's own plan turn born the
    // session, so the refused first dispatch is rebuilt (issue #5065) and the restart re-sends the note.
    it("N3: the fresh-session restart re-sends the interrupted-calls note the refused attempt appended", async () => {
      let calls = 0;
      const refusedThenDone: Script = () => {
        calls++;
        if (calls === 1) return failingStream("No conversation found with session ID: sess-1");
        return (async function* () { for (const m of doneTurn("fresh-2")) yield m; })();
      };
      const r = await driveWith({
        ctx: {
          interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
          config: { max_iterations: 5 },
          getInterruptedCalls: () => m3Calls(),
        },
      }, refusedThenDone);
      assert.strictEqual(r.outcome, undefined, String(r.outcome));
      assert.strictEqual(r.prompts.length, 3, "the plan turn, the refused attempt and its one restart");
      assert.match(r.prompts[1]!, /interrupted_calls_/, "the refused attempt carried the note");
      assert.match(r.prompts[2]!, /could not be resumed after a credential switch/, "the restart is the fresh-session restart");
      assert.match(r.prompts[2]!, /interrupted_calls_/, "the restart carries the note again");
      assert.strictEqual(refusal(r.emits).length, 1);
    });

    // Issue #5065 (owner-approved behaviour change): a session inherited from an earlier claim may carry context
    // this execution never saw, so its refused resume is not rebuilt: the run fails as before the restart existed.
    it("R12: a refused resume of an inherited session fails closed, with no fresh query and no lineage break", async () => {
      const prompts: string[] = [];
      const { ctx, emits } = seededCtx({ ownerHistoryEmpty: true });
      const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn: withPrompts([[refusalFrame("sess-1")]], prompts) }).run(ctx).then(() => undefined, (e: unknown) => e);
      assertPlainRefusal(outcome);
      assert.strictEqual(prompts.length, 1, "the refused attempt only: no fresh query");
      assert.strictEqual(refusal(emits).length, 0);
    });

    it("a seeded run's own first implement session, refused after a switch, restarts with the seeded plan restated", async () => {
      const SEEDED = "# Seeded plan SEEDED-BODY-5065";
      const { queryFn, turns, prompts } = recordingWithPrompts([
        [initFrame("sess-a"), textTurn("sess-a"), resultSuccess("sess-a")],
        [refusalFrame("sess-a")],
        doneTurn("fresh-2"),
      ]);
      const cancel = new AbortController();
      const hook = applying();
      const { ctx, emits } = makeCtx({
        ...hook.overrides, ownerHistoryEmpty: true, seeded: true, planApproved: true, approvedPlan: SEEDED,
        signal: cancel.signal, config: { max_iterations: 5 },
        reportIteration: async (n) => { if (n === 2) cancel.abort(new CredentialSwitchSignal()); return undefined; },
      });
      const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
      assert.strictEqual(outcome, undefined, String(outcome));
      assert.strictEqual(turns.length, 3);
      assert.strictEqual(turns[2]!.resume, undefined);
      assert.match(prompts[0]!, /SEEDED-BODY-5065/, "the first turn, with no session, carried the plan");
      assert.doesNotMatch(prompts[1]!, /SEEDED-BODY-5065/, "the resumed turn did not");
      assert.match(prompts[2]!, /SEEDED-BODY-5065/, "the rebuilt restart restates the seeded plan");
      assert.match(prompts[2]!, /you supplied for this run/, "the seeded framing, not the plan-gate framing");
      assert.doesNotMatch(prompts[2]!, /approved at the plan gate/);
      assert.strictEqual(refusal(emits).length, 1);
    });

    it("N4: a first post-switch turn with no resume spends the flag; a later fresh init is not labelled a refusal", async () => {
      const turn = (session: string, done: boolean): Script => [
        initFrame(session),
        ...(done ? doneTurn(session) : [
          { type: "assistant", session_id: session, message: { content: [{ type: "text", text: "still working" }] } } as unknown as SDKMessage,
          resultSuccess(session),
        ]),
      ];
      const { queryFn, turns } = recordingTurns([turn("sess-a", false), turn("sess-b-fresh", true)]);
      const { ctx, emits } = seededCtx({ sessionId: null });
      const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx).then(() => undefined, (e: unknown) => e);
      assert.strictEqual(outcome, undefined, String(outcome));
      assert.strictEqual(turns[0]!.resume, undefined, "the first post-switch turn had nothing to resume");
      assert.strictEqual(turns[1]!.resume, "sess-a", "a later turn resumes, and its fresh init is unrelated to the switch");
      assert.strictEqual(refusal(emits).length, 0, "no credential_switch_resume_refused label on an unrelated fresh init");
    });

    it("N4: two fresh init frames in the one post-switch turn emit one lineage break, and a following refused resume adds none", async () => {
      const calls: Script = () => (async function* () {
        yield initFrame("fresh-1");
        yield initFrame("fresh-2");
        throw new Error("No conversation found with session ID: sess-1");
      })();
      const { queryFn } = recordingTurns([[initFrame("sess-1"), submitPlan("# Plan"), resultSuccess()], calls, doneTurn("fresh-3")]);
      const cancel = new AbortController();
      const hook = applying();
      const { ctx, emits } = makeCtx({
        ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
        reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
      });
      const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx).then(() => undefined, (e: unknown) => e);
      assert.strictEqual(outcome, undefined, String(outcome));
      assert.strictEqual(refusal(emits).length, 1, "at most one lineage break per applied switch");
    });

    it("the same error after model evidence takes the ordinary path (the run fails, no restart)", async () => {
      const r = await drive([textTurn(), refusalFrame("sess-1")]);
      assertPlainRefusal(r.outcome);
      assert.strictEqual(r.turns.length, 2, "no fresh-session restart");
      assert.strictEqual(refusal(r.emits).length, 0);
    });

    // The legacy thrown-error path keeps its own model-evidence guard (the frame variant above is rejected
    // earlier, by the first-raw-frame rule), so this case pins `lastTurnModelEvidence === false`.
    it("the same thrown error after model evidence takes the ordinary path (the run fails, no restart)", async () => {
      const failing: Script = () => (async function* () {
        yield { type: "assistant", session_id: "sess-1", message: { content: [{ type: "text", text: "working" }] } } as unknown as SDKMessage;
        throw new Error("No conversation found with session ID: sess-1");
      })();
      const r = await drive(failing);
      assert.match(String(r.outcome), /No conversation found/);
      assert.strictEqual(r.turns.length, 2, "no fresh-session restart");
      assert.strictEqual(refusal(r.emits).length, 0);
    });

    // Issue #5065: the refusal arrives as a result frame, not a thrown error.
    describe("a resume refusal result frame (issue #5065)", () => {
      it("implement phase: the first refused resume restarts once with resume unset, in the same cwd, on the new token", async () => {
        const r = await drive([refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 3, "plan, the refused resume, one fresh restart");
        assert.strictEqual(r.turns[1]!.resume, "sess-1", "the restart asked to resume the switch's session");
        assert.strictEqual(r.turns[2]!.resume, undefined, "the one restart runs with resume unset");
        assert.strictEqual(r.turns[1]!.token, NEW_OAUTH);
        assert.strictEqual(r.turns[2]!.token, NEW_OAUTH);
        assert.strictEqual(new Set(r.turns.map((t) => t.cwd)).size, 1, "same cwd");
        const events = refusal(r.emits);
        assert.strictEqual(events.length, 1, "exactly one lineage break");
        assert.strictEqual((events[0]!.payload as { reason?: string }).reason, "credential_switch_resume_refused");
        assert.strictEqual(events[0]!.credentialEpochOrdinal, 1);
        assert.match(r.prompts[2]!, /could not be resumed after a credential switch/);
        assert.match(r.prompts[2]!, /the approved plan is restated below/, "the implement wording");
        assert.doesNotMatch(r.prompts[2]!, /re-read the plan/, "the plan is restated, not left to be re-read");
        assert.match(r.prompts[2]!, /<plan>/, "the rebuilt prompt carries the plan block");
        assert.doesNotMatch(r.prompts[2]!, /before planning/);
        assert.doesNotMatch(r.prompts[1]!, /could not be resumed/, "only the restart carries the note");
      });

      it("plan phase: a switch before any model frame, then a refused resume, restarts fresh with the planning wording", async () => {
        const cancel = new AbortController();
        const hook = applying();
        const planTrip: Script = (signal) => (async function* () {
          yield initFrame("S");
          cancel.abort(new CredentialSwitchSignal());
          yield* hangUntilAbort(signal) as AsyncIterable<SDKMessage>;
        })();
        const { queryFn, turns, prompts } = recordingWithPrompts([
          planTrip,
          [refusalFrame("S")],
          [initFrame("S2"), submitPlan("# Plan", "S2"), resultSuccess("S2")],
          doneTurn("S2"),
        ]);
        const { ctx, emits } = makeCtx({ ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        assert.strictEqual(outcome, undefined, String(outcome));
        assert.deepEqual(hook.calls, [{ site: "plan_turn", laneSettled: true }]);
        assert.strictEqual(turns.length, 4, "the tripped plan turn, the refused resume, one fresh plan restart, implement");
        assert.strictEqual(turns[0]!.resume, undefined);
        assert.strictEqual(turns[1]!.resume, "S", "the restarted plan turn resumes the session it had started");
        assert.strictEqual(turns[2]!.resume, undefined, "exactly one restart without resume");
        assert.strictEqual(turns[1]!.token, NEW_OAUTH);
        assert.strictEqual(turns[2]!.token, NEW_OAUTH);
        assert.strictEqual(new Set(turns.map((t) => t.cwd)).size, 1, "same cwd");
        const events = refusal(emits);
        assert.strictEqual(events.length, 1, "exactly one lineage break");
        assert.strictEqual(events[0]!.credentialEpochOrdinal, 1);
        assert.match(prompts[2]!, /re-read the task and the current state of the repository before planning/);
        assert.doesNotMatch(prompts[2]!, /re-read the plan/, "no plan exists to re-read yet");
      });

      it("an api-error frame carrying the phrase (529) is a transient provider error: retried, no lineage break, no fresh restart", async () => {
        const apiError = (status: number): SDKMessage => ({
          type: "result", subtype: "success", is_error: true, api_error_status: status, terminal_reason: "api_error",
          result: "No conversation found with session ID: sess-1", errors: [], num_turns: 0, session_id: "sess-1",
        }) as unknown as SDKMessage;
        const r = await drive([apiError(529)], doneTurn("sess-1"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 3, "plan, the 529 attempt, its transient retry");
        assert.strictEqual(r.turns[2]!.resume, "sess-1", "the retry keeps the session lineage");
        assert.strictEqual(refusal(r.emits).length, 0, "no resume_lineage_break");
        assert.ok(r.emits.some((e) => e.kind === "status" && /transient error \(529\)/.test(String((e.payload as { text?: string }).text))));
        const fail = await drive([apiError(400)], doneTurn("sess-1"));
        assert.match(String(fail.outcome), /^Error: provider error: 400 No conversation found/, "a permanent api error fails as before");
        assert.strictEqual(fail.turns.length, 2, "no restart");
        assert.strictEqual(refusal(fail.emits).length, 0);
      });

      it("a second refusal (the restart has no resume) fails the run as the plain Error, with no fourth query", async () => {
        const r = await drive([refusalFrame("sess-1")], [refusalFrame("sess-9")]);
        assert.strictEqual(r.turns.length, 3, "plan, the refused resume, the fresh restart: no fourth");
        assertPlainRefusal(r.outcome);
        assert.strictEqual(refusal(r.emits).length, 1, "only the first refusal spends the restart");
      });

      // Each of these is NOT the refusal shape: the run fails exactly as it did before, as a plain Error.
      const notRefusals: Array<[string, Script]> = [
        ["after model activity (an assistant frame first)", [textTurn(), refusalFrame("sess-1")]],
        ["after a stream_event partial", [{ type: "stream_event", session_id: "sess-1", event: { type: "message_start" } } as unknown as SDKMessage, refusalFrame("sess-1")]],
        ["after an init frame", [initFrame("sess-1"), refusalFrame("sess-1")]],
        ["with num_turns 1", [refusalFrame("sess-1", { num_turns: 1 })]],
        ["with mixed errors", [refusalFrame("sess-1", { errors: ["No conversation found with session ID: sess-1", "something else"] })]],
        ["naming a different session id", [refusalFrame("sess-1", { errors: ["No conversation found with session ID: other-sess"] })]],
        ["with positive usage", [refusalFrame("sess-1", { usage: { input_tokens: 3, output_tokens: 0 } })]],
      ];
      for (const [name, script] of notRefusals) {
        it(`a refusal-looking frame ${name} takes the ordinary path`, async () => {
          const r = await drive(script, doneTurn("fresh-2"));
          assertPlainRefusal(r.outcome);
          assert.strictEqual(r.turns.length, 2, "no fresh-session restart");
          assert.strictEqual(refusal(r.emits).length, 0);
        });
      }

      it("the frame on a turn that is not the first after the switch takes the ordinary path", async () => {
        const r = await drive([initFrame("sess-1"), textTurn(), resultSuccess("sess-1")], [refusalFrame("sess-1")]);
        assertPlainRefusal(r.outcome);
        assert.strictEqual(r.turns.length, 3, "plan, the first post-switch turn, the refused later turn");
        assert.strictEqual(r.turns[2]!.resume, "sess-1");
        assert.strictEqual(refusal(r.emits).length, 0);
      });
    });

    // Issue #5065, the issue's own order: a planning-model run (`config.plan_phase`) whose plan turn is
    // tripped by the switch before any model frame. The resumed plan turn's settings barrier is the first
    // thing the refused query meets: the CLI rejects `getSettings`, then queues the refusal result frame.
    describe("a planning-model run whose resumed plan turn is refused (issue #5065)", () => {
      const PHASE_CONFIG: ClaimConfig = {
        default_model: "sonnet", default_model_source: "user_default",
        default_effort: "medium", default_effort_source: "user_default",
        plan_phase: { model: "opus", effort: "high", model_source: "user_planning_default", effort_source: "user_planning_default" },
      };

      interface BarrierSpec {
        script?: Script;
        /** The query CLI-refuses to resume this id: `getSettings` rejects, then the refusal frame arrives. */
        refusalOf?: string;
        /** What `getSettings` reports for a normal query's options (default: the runtime honoured them). */
        applied?: (options: SdkOptions) => { model?: string; effort?: string };
      }
      interface BarrierTurn {
        token: string | undefined;
        resume: string | undefined;
        cwd: string | undefined;
        reads: number;
        settingsAt?: number;
        promptAt?: number;
      }
      /** Queries that read the prompt eagerly (as the pinned SDK does) and stamp, in one shared order, when
       *  `getSettings` was called and when a prompt message was consumed. */
      function barrierQueries(specs: BarrierSpec[]) {
        const turns: BarrierTurn[] = [];
        let seq = 0;
        let i = 0;
        const queryFn: SdkQueryFn = (params) => {
          const spec = specs[Math.min(i, specs.length - 1)]!;
          i++;
          const env = params.options.env as Record<string, string | undefined>;
          const turn: BarrierTurn = { token: env.CLAUDE_CODE_OAUTH_TOKEN, resume: params.options.resume, cwd: params.options.cwd, reads: 0 };
          turns.push(turn);
          const started = (async () => {
            for await (const _ of params.prompt) {
              if (turn.promptAt === undefined) turn.promptAt = ++seq;
            }
          })();
          if (spec.refusalOf !== undefined) {
            const id = spec.refusalOf;
            return {
              [Symbol.asyncIterator]: () => ({
                next: async () => {
                  turn.reads++;
                  if (turn.reads === 1) return { done: false, value: refusalFrame(id) };
                  throw new Error("the query throws after its refusal frame");
                },
                return: async () => ({ done: true, value: undefined }),
              }),
              getSettings: async () => {
                turn.settingsAt = ++seq;
                throw new Error(`Claude Code returned an error result: No conversation found with session ID: ${id}`);
              },
            } as unknown as ReturnType<SdkQueryFn>;
          }
          const script = spec.script ?? [];
          const gen = (async function* () {
            await started;
            const out = typeof script === "function" ? script(params.options.abortController!.signal) : script;
            if (Array.isArray(out)) for (const m of out) yield m;
            else yield* out as AsyncIterable<SDKMessage>;
          })();
          (gen as unknown as Record<string, unknown>)["getSettings"] = async () => {
            turn.settingsAt = ++seq;
            return { applied: (spec.applied ?? honouredSettings)(params.options) };
          };
          return gen;
        };
        return { queryFn, turns };
      }

      /** The switch trips the first plan turn after its init frame, before any model frame. */
      const planTrip = (cancel: AbortController): Script => (signal) => (async function* () {
        yield initFrame("S");
        cancel.abort(new CredentialSwitchSignal());
        yield* hangUntilAbort(signal) as AsyncIterable<SDKMessage>;
      })();
      // The shared `initFrame` names model "m", which a verified phase would rightly call a contradiction.
      const freshPlan: Script = [
        { type: "system", subtype: "init", session_id: "S2" } as unknown as SDKMessage,
        submitPlan("# Plan", "S2"),
        resultSuccess("S2"),
      ];

      async function drivePlan(specs: BarrierSpec[], extra: Partial<RunContext> = {}) {
        const cancel = new AbortController();
        const hook = applying();
        let gates = 0;
        const { queryFn, turns } = barrierQueries([{ script: planTrip(cancel) }, ...specs]);
        const { ctx, emits } = makeCtx({
          ...hook.overrides,
          ownerHistoryEmpty: true,
          ...extra,
          config: PHASE_CONFIG,
          signal: cancel.signal,
          gatePlan: async () => { gates++; return { kind: "approve", selection: { status: "absent" } } as PlanVerdict; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        return { turns, emits, outcome, gates: () => gates };
      }

      it("the refused resume never gets a prompt; one verified fresh restart does, on the new token", async () => {
        const r = await drivePlan([
          { refusalOf: "S" },
          { script: freshPlan },
          { script: doneTurn("S2") },
        ]);
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 4, "the tripped plan turn, the refused resume, one fresh restart, implement");
        const [, refused, fresh] = r.turns;
        assert.strictEqual(refused!.resume, "S");
        assert.strictEqual(refused!.promptAt, undefined, "the refused query never received a prompt");
        assert.strictEqual(refused!.reads, 1, "exactly one read of the refused query after the rejection");
        assert.strictEqual(fresh!.resume, undefined, "exactly one restart without resume");
        assert.ok(fresh!.settingsAt !== undefined, "the fresh query's settings were read");
        assert.ok(fresh!.promptAt !== undefined, "the fresh query received its prompt");
        assert.ok(fresh!.settingsAt! < fresh!.promptAt!, "the fresh query's settings were verified before its prompt");
        assert.strictEqual(refused!.token, NEW_OAUTH);
        assert.strictEqual(fresh!.token, NEW_OAUTH);
        assert.strictEqual(new Set(r.turns.map((t) => t.cwd)).size, 1, "same cwd");
        assert.strictEqual(r.gates(), 1, "the plan gate is reached");
        const events = refusal(r.emits);
        assert.strictEqual(events.length, 1, "exactly one lineage break");
        assert.strictEqual(events[0]!.credentialEpochOrdinal, 1);
      });

      it("a fresh restart whose settings do not match holds before its prompt, with no third query", async () => {
        const r = await drivePlan([
          { refusalOf: "S" },
          { script: freshPlan, applied: () => ({ model: "claude-sonnet-5-5", effort: "high" }) },
          { script: doneTurn("S2") },
        ]);
        assert.ok(r.outcome instanceof PhaseSwitchUnverifiedError, String(r.outcome));
        assert.strictEqual(r.outcome.cause, "model_mismatch");
        assert.strictEqual(r.turns.length, 3, "the tripped plan turn, the refused resume, the fresh restart: no more");
        const fresh = r.turns[2]!;
        assert.strictEqual(fresh.resume, undefined);
        assert.ok(fresh.settingsAt !== undefined, "getSettings was called on the fresh query");
        assert.strictEqual(fresh.promptAt, undefined, "no prompt reached the fresh query");
        assert.strictEqual(r.turns[1]!.promptAt, undefined);
        assert.strictEqual(r.gates(), 0, "the plan gate is never reached");
        assert.strictEqual(refusal(r.emits).length, 1, "the one restart was spent");
      });

      it("a refused resume whose barrier had already passed still makes the fresh restart verify its own settings", async () => {
        // The resumed query answers getSettings (verdict recorded), gets the prompt, then yields the refusal frame.
        const r = await drivePlan([
          { script: [refusalFrame("S")] },
          { script: freshPlan },
          { script: doneTurn("S2") },
        ]);
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        const [, refused, fresh] = r.turns;
        assert.strictEqual(refused!.resume, "S");
        assert.ok(refused!.settingsAt !== undefined, "the resumed query passed its own barrier");
        assert.strictEqual(fresh!.resume, undefined, "one restart without resume");
        assert.ok(fresh!.settingsAt !== undefined, "an earlier query's verdict does not excuse the fresh restart");
        assert.ok(fresh!.settingsAt! < fresh!.promptAt!, "verified before its prompt");
        assert.strictEqual(r.gates(), 1);
      });

      it("a verified fresh restart that ends with no events is re-driven verified again", async () => {
        const r = await drivePlan([
          { refusalOf: "S" },
          { script: [] },
          { script: freshPlan },
          { script: doneTurn("S2") },
        ]);
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        const [, , emptyFresh, redrive] = r.turns;
        assert.strictEqual(emptyFresh!.resume, undefined);
        assert.ok(emptyFresh!.settingsAt !== undefined && emptyFresh!.settingsAt < emptyFresh!.promptAt!, "the fresh restart was verified");
        assert.strictEqual(redrive!.resume, undefined, "the event-free re-drive is another fresh query");
        assert.ok(redrive!.settingsAt !== undefined, "a verdict without an established session does not end the forced verification");
        assert.ok(redrive!.settingsAt! < redrive!.promptAt!, "verified before its prompt");
        assert.strictEqual(r.gates(), 1);
      });

      it("once the verified fresh restart has a session, later turns of the phase are not forced to verify", async () => {
        const cancel = new AbortController();
        const hook = applying();
        let gates = 0;
        const { queryFn, turns } = barrierQueries([
          { script: planTrip(cancel) },
          { refusalOf: "S" },
          { script: freshPlan },
          { script: freshPlan },
          { script: doneTurn("S2") },
        ]);
        const { ctx } = makeCtx({
          ...hook.overrides,
          ownerHistoryEmpty: true,
          config: PHASE_CONFIG,
          signal: cancel.signal,
          gatePlan: async () => {
            gates++;
            return (gates === 1 ? { kind: "revise", feedback: "tighten it" } : { kind: "approve", selection: { status: "absent" } }) as PlanVerdict;
          },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        assert.strictEqual(outcome, undefined, String(outcome));
        const [, , fresh, revision] = turns;
        assert.ok(fresh!.settingsAt !== undefined, "the fresh restart was verified");
        assert.strictEqual(revision!.resume, "S2", "the revision resumes the fresh restart's session");
        assert.strictEqual(revision!.settingsAt, undefined, "the force ended with the verified, established fresh session");
        assert.strictEqual(gates, 2);
      });

      it("a phase verified before the switch still makes the fresh restart verify: a mismatch holds before its prompt", async () => {
        // Implement turn 1 passes its barrier (the implement phase is now verified). The switch trips before turn 2
        // is dispatched. The post-switch resume of S skips the barrier (the phase is already verified) and is
        // refused. The fresh restart is a new query with no verdict of its own, so it must still verify.
        const cancel = new AbortController();
        const hook = applying();
        const initS = { type: "system", subtype: "init", session_id: "S" } as unknown as SDKMessage;
        const freshImpl: Script = [
          { type: "system", subtype: "init", session_id: "S2" } as unknown as SDKMessage,
          ...doneTurn("S2"),
        ];
        const { queryFn, turns } = barrierQueries([
          { script: [initS, submitPlan("# Plan", "S"), resultSuccess("S")] },
          { script: [initS, resultSuccess("S")] },
          { script: [refusalFrame("S")] },
          { script: freshImpl, applied: () => ({ model: "claude-opus-5-5", effort: "high" }) },
          { script: doneTurn("S2") },
        ]);
        const { ctx } = makeCtx({
          ...hook.overrides,
          ownerHistoryEmpty: true,
          config: PHASE_CONFIG,
          signal: cancel.signal,
          reportIteration: async (n) => { if (n === 2) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        });
        const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx);
        const [, impl1, refused, fresh] = turns;
        assert.ok(impl1!.settingsAt !== undefined && impl1!.settingsAt < impl1!.promptAt!, "implement turn 1 passed its barrier before the switch");
        assert.strictEqual(refused!.resume, "S");
        assert.strictEqual(refused!.token, NEW_OAUTH);
        assert.strictEqual(refused!.settingsAt, undefined, "the post-switch resume skipped the barrier: the phase was already verified");
        assert.strictEqual(result.phaseSwitchHeld?.cause, "model_mismatch", "the implement phase holds on the mismatch");
        assert.strictEqual(result.phaseSwitchHeld?.phase, "implement");
        assert.strictEqual(fresh!.resume, undefined, "one restart without resume");
        assert.ok(fresh!.settingsAt !== undefined, "the fresh restart's settings were read");
        assert.strictEqual(fresh!.promptAt, undefined, "no prompt reached the mismatched fresh restart");
        assert.strictEqual(turns.length, 4, "no further query");
      });

      it("R4: a barrier-probed refusal whose context cannot be rebuilt holds the phase, with no fresh query and no lineage break", async () => {
        const r = await drivePlan([
          { refusalOf: "S" },
          { script: freshPlan },
          { script: doneTurn("S2") },
        ], { ownerHistoryEmpty: false });
        assert.ok(r.outcome instanceof PhaseSwitchUnverifiedError, String(r.outcome));
        assert.strictEqual(r.turns.length, 2, "the tripped plan turn and the refused resume: no fresh query");
        assert.strictEqual(r.turns[1]!.promptAt, undefined, "the refused query never received a prompt");
        assert.strictEqual(refusal(r.emits).length, 0, "no resume_lineage_break");
        assert.strictEqual(r.gates(), 0, "the plan gate is never reached");
        assert.ok(r.emits.some((e) => e.kind === "status" && /cannot be rebuilt safely/.test(String((e.payload as { text?: string }).text))));
      });

      it("a resume that no switch armed keeps today's hold: the rejected barrier is never read past", async () => {
        const { queryFn, turns } = barrierQueries([{ refusalOf: "sess-1" }, { script: freshPlan }]);
        const { ctx } = makeCtx({ config: PHASE_CONFIG, sessionId: "sess-1" });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        assert.ok(outcome instanceof PhaseSwitchUnverifiedError, String(outcome));
        assert.strictEqual(outcome.cause, "malformed");
        assert.strictEqual(turns.length, 1, "no restart");
        assert.strictEqual(turns[0]!.reads, 0, "no frame was read");
        assert.strictEqual(turns[0]!.promptAt, undefined);
      });
    });

    // Issue #5065: the fresh session after a refused resume has no plan and no transcript, so the turn is rebuilt
    // as a session-less one, and where that cannot be proven safe the refusal fails as it did before the restart.
    describe("the fresh restart rebuilds the refused turn, or fails closed (issue #5065)", () => {
      const PLAN_TOKEN = "PLAN-BODY-TOKEN-5065";
      const work = (): Script => [textTurn(), resultSuccess()];
      const statusTexts = (emits: EmittedMessage[]): string[] =>
        emits.filter((e) => e.kind === "status").map((e) => String((e.payload as { text?: string }).text));
      const declined = (r: { outcome: unknown; turns: unknown[]; emits: EmittedMessage[] }, queries: number): void => {
        assertPlainRefusal(r.outcome);
        assert.strictEqual(r.turns.length, queries, "no fresh-session query was started");
        assert.strictEqual(refusal(r.emits).length, 0, "no resume_lineage_break");
        assert.ok(statusTexts(r.emits).some((t) => /cannot be rebuilt safely; not starting a fresh session/.test(t)), "the decline is named in the feed");
      };

      it("R1: the restart's prompt restates the approved plan the resumed prompt left to the lost session", async () => {
        const r = await driveWith({ plan: `# Plan\n${PLAN_TOKEN}` }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 3);
        assert.doesNotMatch(r.prompts[1]!, new RegExp(PLAN_TOKEN), "the resumed turn did not carry the plan");
        assert.match(r.prompts[2]!, new RegExp(PLAN_TOKEN), "the restart does");
        assert.match(r.prompts[2]!, /approved at the plan gate/);
        assert.match(r.prompts[2]!, /could not be resumed after a credential switch/);
        assert.strictEqual(r.prompts[2]!.split(PLAN_TOKEN).length - 1, 1, "the plan body appears once");
        assert.strictEqual(refusal(r.emits).length, 1);
      });

      it("C1: the ordinary resumed prompt is byte-identical to a run with no switch", async () => {
        const { queryFn, prompts } = recordingWithPrompts([[initFrame("sess-1"), submitPlan(`# Plan\n${PLAN_TOKEN}`), resultSuccess()], doneTurn("sess-1")]);
        const { ctx } = makeCtx({ ownerHistoryEmpty: true });
        await new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx);
        const r = await driveWith({ plan: `# Plan\n${PLAN_TOKEN}` }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(prompts.length, 2);
        assert.strictEqual(r.prompts[1], prompts[1], "the switch changes nothing about the resumed turn's prompt");
      });

      for (const value of [false, undefined] as const) {
        it(`R3: an owner history that is ${value === false ? "non-empty or incomplete" : "unreported"} fails closed`, async () => {
          const r = await driveWith({ ctx: { ownerHistoryEmpty: value } }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
          declined(r, 2);
        });
      }

      it("R5: an owner completion scope on the claim fails closed", async () => {
        const r = await driveWith({
          ctx: { config: { max_iterations: 5, completion_scope: { deferred: [{ milestone_id: "m1", title: "t", reason: "r" }] } } },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        declined(r, 2);
      });

      it("R6: a safety steer an earlier turn delivered that does not ride the refused turn fails closed", async () => {
        let pulls = 0;
        const r = await driveWith({
          before: [work()],
          ctx: { config: { max_iterations: 5 }, pullSafetySteer: () => (pulls++ === 0 ? "STEER-TOKEN-ONE" : undefined) },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /STEER-TOKEN-ONE/, "the earlier turn delivered it");
        declined(r, 3);
      });

      it("R6: an owner follow-up batch an earlier turn delivered that does not ride the refused turn fails closed", async () => {
        let pulls = 0;
        const r = await driveWith({
          before: [work()],
          ctx: { config: { max_iterations: 5 }, pullFollowUps: () => (pulls++ === 0 ? [{ id: 1, body: "OWNER-TOKEN-ONE" }] : []) },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /OWNER-TOKEN-ONE/, "the earlier turn delivered it");
        declined(r, 3);
      });

      // Mutation A1: the delivered entries are bare texts. A worker safety steer an earlier turn delivered has a
      // different authority from an owner follow-up whose body happens to equal it.
      it("A1: an earlier safety steer whose text equals an owner follow-up riding the refused turn fails closed", async () => {
        let steers = 0;
        let pulls = 0;
        const r = await driveWith({
          before: [work()],
          ctx: {
            config: { max_iterations: 5 },
            pullSafetySteer: () => (steers++ === 0 ? "SAME-BODY-TOKEN" : undefined),
            pullFollowUps: () => (pulls++ === 1 ? [{ id: 3, body: "SAME-BODY-TOKEN" }] : []),
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /SAME-BODY-TOKEN/, "the earlier turn delivered it as a steer");
        assert.match(r.prompts[2]!, /SAME-BODY-TOKEN/, "the refused turn carries it as an owner follow-up");
        declined(r, 3);
      });

      // Mutation A3: owner entries keyed by body alone. Two owner inputs with the same text are two instructions (the
      // lost transcript carried both), so a later one riding the refused turn does not stand in for the earlier one.
      it("A3: an earlier owner follow-up whose text equals a different owner follow-up riding the refused turn fails closed", async () => {
        let pulls = 0;
        const r = await driveWith({
          before: [work()],
          ctx: {
            config: { max_iterations: 5 },
            pullFollowUps: () => (pulls++ === 0 ? [{ id: 1, body: "SAME-OWNER-TOKEN" }] : pulls === 2 ? [{ id: 2, body: "SAME-OWNER-TOKEN" }] : []),
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /SAME-OWNER-TOKEN/, "the earlier turn delivered id 1");
        assert.match(r.prompts[2]!, /SAME-OWNER-TOKEN/, "the refused turn carries id 2 with the same text");
        declined(r, 3);
      });

      it("C2: the same owner follow-up riding the earlier turn and the refused turn again does not block the restart", async () => {
        const r = await driveWith({
          plan: `# Plan\n${PLAN_TOKEN}`,
          before: [work()],
          ctx: { config: { max_iterations: 5 }, pullFollowUps: () => [{ id: 1, body: "OWNER-TOKEN-SAME" }] },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 4);
        assert.match(r.prompts[3]!, new RegExp(PLAN_TOKEN));
        assert.match(r.prompts[3]!, /OWNER-TOKEN-SAME/);
        assert.strictEqual(refusal(r.emits).length, 1);
      });

      it("C2: a text that rides both the earlier turn and the refused turn again does not block the restart", async () => {
        const r = await driveWith({
          plan: `# Plan\n${PLAN_TOKEN}`,
          before: [work()],
          ctx: { config: { max_iterations: 5 }, pullSafetySteer: () => "STEER-TOKEN-SAME" },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 4);
        assert.match(r.prompts[3]!, new RegExp(PLAN_TOKEN));
        assert.match(r.prompts[3]!, /STEER-TOKEN-SAME/);
        assert.strictEqual(refusal(r.emits).length, 1);
      });

      it("P1: a live owner follow-up riding the refused turn renders after the restated plan", async () => {
        let pulls = 0;
        const r = await driveWith({
          plan: `# Plan\n${PLAN_TOKEN}`,
          ctx: { pullFollowUps: () => (pulls++ === 0 ? [{ id: 7, body: "OWNER-LIVE-TOKEN" }] : []) },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        const p = r.prompts[2]!;
        assert.ok(p.indexOf(PLAN_TOKEN) >= 0 && p.indexOf("OWNER-LIVE-TOKEN") > p.indexOf(PLAN_TOKEN), "follow-up after the plan");
        assert.strictEqual(p.split("OWNER-LIVE-TOKEN").length - 1, 1, "delivered once");
      });

      it("C3: a cross-checked contract keeps its checked context and the plan body appears once", async () => {
        const canonical = { plan: "server canonical contract CANON-TOKEN", milestones: [], candidate_digest: "a".repeat(64), claimGeneration: 7 };
        const r = await driveWith({
          ctx: {
            claimGeneration: 7,
            gatePlan: async () => ({ kind: "approve", approval: "cross_check", selection: { status: "absent" }, canonical }) as never,
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        const count = (p: string) => p.split("CANON-TOKEN").length - 1;
        assert.strictEqual(count(r.prompts[1]!), 1, "the resumed turn repeats the checked contract");
        assert.strictEqual(count(r.prompts[2]!), 1, "the restart keeps it, once");
        assert.doesNotMatch(r.prompts[2]!, /approved at the plan gate/);
      });

      /** The plan turn asks a question, the owner answers, the plan follows; then the switch trips implement. */
      it("R7: a planning clarification answer in this execution fails the implement restart closed", async () => {
        const ask: Script = [initFrame("sess-1"), {
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "ta", name: "mcp__uzi__ask_user", input: { questions: [{ question: "Which db?" }] } }] },
        } as unknown as SDKMessage, resultSuccess()];
        const { queryFn, turns, prompts } = recordingWithPrompts([ask, [submitPlan("# Plan"), resultSuccess()], [refusalFrame("sess-1")], doneTurn("fresh-2")]);
        const cancel = new AbortController();
        const hook = applying();
        const { ctx, emits } = makeCtx({
          ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
          askUser: async () => ({ kind: "answer", answers: ["postgres"] }),
          reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        declined({ outcome, turns, emits }, 3);
        assert.strictEqual(prompts.length, 3);
      });

      it("R8: a planning clarification answer fails a refused plan-phase resume closed", async () => {
        const ask: Script = [initFrame("sess-1"), {
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "ta", name: "mcp__uzi__ask_user", input: { questions: [{ question: "Which db?" }] } }] },
        } as unknown as SDKMessage, resultSuccess()];
        const { queryFn, turns } = recordingWithPrompts([ask, [refusalFrame("sess-1")], [submitPlan("# Plan"), resultSuccess()], doneTurn("fresh-2")]);
        const cancel = new AbortController();
        const hook = applying();
        const { ctx, emits } = makeCtx({
          ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
          // The switch lands as the answer is delivered: the plan restart resumes the session after an answer.
          askUser: async () => { cancel.abort(new CredentialSwitchSignal()); return { kind: "answer", answers: ["postgres"] }; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        declined({ outcome, turns, emits }, 2);
      });

      it("R11: plan-missing owner guidance in this execution fails the implement restart closed", async () => {
        const prose: Script = [initFrame("sess-1"), textTurn(), resultSuccess()];
        const { queryFn, turns, prompts } = recordingWithPrompts([
          prose, prose, [submitPlan("# Plan"), resultSuccess()], [refusalFrame("sess-1")], doneTurn("fresh-2"),
        ]);
        const cancel = new AbortController();
        const hook = applying();
        const { ctx, emits } = makeCtx({
          ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
          askPlanMissing: async () => ({ kind: "answer", answers: ["use approach B"] }),
          reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        assert.match(prompts[2]!, /use approach B/, "the guidance turn ran");
        declined({ outcome, turns, emits }, 4);
      });

      describe("a refused plan revision", () => {
        const DRAFT = "DRAFT-PLAN-TOKEN";
        const FEEDBACK = "FEEDBACK-TOKEN";
        const humanRevise = { kind: "revise", feedback: FEEDBACK } as PlanVerdict;
        const autoRevise = { kind: "revise", automatic: true, feedback: FEEDBACK, round: 1, items: [] } as PlanVerdict;

        /** The plan turn submits DRAFT; a switch lands at the first gate wait and applies; the re-run gate asks to
         *  revise; the revision turn is the first after the switch, resumes sess-1 and is refused. */
        async function driveRevision(first: PlanVerdict | Array<PlanVerdict | "switch">, extra: Partial<RunContext>, ...scripts: Script[]) {
          const steps = Array.isArray(first) ? first : ["switch" as const, first];
          const { queryFn, turns, prompts } = recordingWithPrompts([
            [initFrame("sess-1"), submitPlan(`# Plan ${DRAFT}`), resultSuccess()], ...scripts,
          ]);
          const hook = applying();
          let gates = 0;
          const { ctx, emits } = makeCtx({
            ...hook.overrides, ownerHistoryEmpty: true, ...extra,
            deferCredentialSwitch: async (fn) => fn(),
            gatePlan: async () => {
              gates++;
              const step = steps[gates - 1];
              if (step === "switch") throw new CredentialSwitchSignal();
              return (step ?? { kind: "approve", selection: { status: "absent" } }) as PlanVerdict;
            },
          });
          const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
          return { turns, emits, outcome, prompts };
        }
        const revised: Script = [initFrame("fresh-2"), submitPlan("# Plan v2", "fresh-2"), resultSuccess("fresh-2")];

        it("R2: a human revision restarts on the planning prompt with the submitted draft and the feedback", async () => {
          const r = await driveRevision(humanRevise, {}, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          assert.strictEqual(r.outcome, undefined, String(r.outcome));
          assert.strictEqual(r.turns[2]!.resume, undefined, "one restart without resume");
          assert.match(r.prompts[1]!, new RegExp(FEEDBACK), "the resumed revision carried the feedback");
          assert.doesNotMatch(r.prompts[1]!, new RegExp(DRAFT), "and relied on the session for the draft");
          assert.match(r.prompts[2]!, new RegExp(DRAFT), "the restart embeds the submitted draft");
          assert.match(r.prompts[2]!, new RegExp(FEEDBACK));
          assert.match(r.prompts[2]!, /Fix thing/, "and is the full planning prompt");
          assert.match(r.prompts[2]!, /could not be resumed after a credential switch/);
          assert.strictEqual(refusal(r.emits).length, 1);
        });

        it("R2: an automatic revision restarts with its fenced advice and the draft", async () => {
          const r = await driveRevision(autoRevise, {}, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          assert.strictEqual(r.outcome, undefined, String(r.outcome));
          assert.strictEqual(r.turns[2]!.resume, undefined);
          assert.match(r.prompts[2]!, /An automated checker suggested revisions/);
          assert.match(r.prompts[2]!, new RegExp(FEEDBACK));
          assert.match(r.prompts[2]!, new RegExp(DRAFT));
          assert.match(r.prompts[2]!, /Fix thing/);
        });

        it("R10: a revision with a non-empty owner claim history fails closed", async () => {
          const r = await driveRevision(humanRevise, { ownerHistoryEmpty: false }, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          declined(r, 2);
        });

        // A resumed revision turn that succeeds; the switch lands before the SECOND revision, which is the refused one.
        const revisedResumed: Script = [initFrame("sess-1"), submitPlan("# Plan v2", "sess-1"), resultSuccess("sess-1")];

        // Mutation F: `recordDeliveredTexts(state, [revisionEntry])` -> `[]`. The owner history is positively empty, so
        // only the delivered-entry check can reject: the first revision's feedback is absent from the second's.
        it("R10: a refused second human revision fails closed when the first revision's feedback does not ride it", async () => {
          const second = { kind: "revise", feedback: "FEEDBACK-TWO-TOKEN" } as PlanVerdict;
          const r = await driveRevision([{ kind: "revise", feedback: "FEEDBACK-ONE-TOKEN" } as PlanVerdict, "switch", second], {},
            revisedResumed, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          assert.match(r.prompts[1]!, /FEEDBACK-ONE-TOKEN/, "the first revision delivered its feedback");
          assert.match(r.prompts[2]!, /FEEDBACK-TWO-TOKEN/, "the refused turn carried the second");
          declined(r, 3);
        });

        // Mutation A2: the revision entry drops `JSON.stringify(revisionItems)`. Same summary, different items.
        it("A2: a refused second automatic revision with the same summary but different items fails closed", async () => {
          const withItems = {
            ...autoRevise,
            round: 2,
            items: [{ file: "a.ts", severity: "error", summary: "ITEM-S", rationale: "ITEM-R" }],
          } as PlanVerdict;
          const r = await driveRevision([autoRevise, "switch", withItems], {}, revisedResumed, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          assert.match(r.prompts[2]!, /ITEM-S/, "the refused turn carried the new items");
          declined(r, 3);
        });

        it("A2 control: an identical second automatic revision restarts on the rebuilt prompt", async () => {
          const r = await driveRevision([autoRevise, "switch", { ...autoRevise, round: 2 } as PlanVerdict], {}, revisedResumed, [refusalFrame("sess-1")], revised, doneTurn("fresh-2"));
          assert.strictEqual(r.outcome, undefined, String(r.outcome));
          assert.strictEqual(r.turns[3]!.resume, undefined, "the restart runs without resume");
        });
      });

      it("R12: an inherited session fails closed even with an empty owner history", async () => {
        const r = await driveWith({ ctx: { sessionId: "sess-1" } }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        declined(r, 2);
      });

      // Mutation B: the replay gate `replay && interruptedNoteDelivered !== "" && turnInterruptedNote === ""` is
      // dropped. The first implement dispatch appended the note, the switch interrupted it before any model evidence,
      // and the replay's hook (calls getter invalidated by the re-arm) appended nothing.
      it("B: a first-turn in-place replay that lost the interrupted-calls note fails a refused resume closed", async () => {
        const cancel = new AbortController();
        let switched = false;
        const interrupt: Script = (signal) => { switched = true; cancel.abort(new CredentialSwitchSignal()); return hangUntilAbort(signal); };
        const r = await driveWith({
          before: [interrupt],
          ctx: {
            config: { max_iterations: 5 },
            signal: cancel.signal,
            getInterruptedCalls: () => (switched ? undefined : m3Calls()),
            reportIteration: async () => undefined,
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /interrupted_calls_/, "the original dispatch carried the note");
        assert.doesNotMatch(r.prompts[2]!, /interrupted_calls_/, "the replay did not");
        declined(r, 3);
      });

      // Mutation B3: the positive replay exemption `interruptedContextDelivered && !(replay && firstOrdinaryOwner)` is
      // dropped to `= interruptedContextDelivered`. The first implement dispatch carried the interrupted snapshot, a
      // switch interrupted it before model evidence, and the replay (the first ordinary owner of that context) is
      // refused: the replay re-delivers the snapshot itself, so the fresh restart is allowed and carries it.
      it("B3: a refused resume of the first-turn replay that carried the snapshot restarts once with the snapshot note", async () => {
        const cancel = new AbortController();
        const interrupt: Script = (signal) => { cancel.abort(new CredentialSwitchSignal()); return hangUntilAbort(signal); };
        const r = await driveWith({
          plan: `# Plan\n${PLAN_TOKEN}`,
          before: [interrupt],
          ctx: {
            interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
            config: { max_iterations: 5 },
            signal: cancel.signal,
            reportIteration: async () => undefined,
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.strictEqual(r.turns.length, 4, "plan, interrupted turn, refused replay, one fresh restart");
        assert.match(r.prompts[2]!, /unvalidated interrupted snapshot/, "the replay carried the snapshot");
        assert.strictEqual(r.turns[3]!.resume, undefined, "the restart resumes nothing");
        assert.match(r.prompts[3]!, /unvalidated interrupted snapshot/, "the restart re-delivers the snapshot note");
        assert.match(r.prompts[3]!, new RegExp(PLAN_TOKEN), "the restart restates the plan");
        assert.strictEqual(refusal(r.emits).length, 1);
      });

      // D(i): an owner clarification answered on an earlier implement turn (ask_user), then a later refusal.
      it("D1: an implement clarification answer on an earlier turn fails a later refused resume closed", async () => {
        const ask: Script = [{
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "ta", name: "mcp__uzi__ask_user", input: { questions: [{ question: "Which db?" }] } }] },
        } as unknown as SDKMessage, resultSuccess()];
        // The answered turn reuses iteration 1, so the switch trips at the next iteration (2).
        const cancel = new AbortController();
        const r = await driveWith({
          before: [ask, work()],
          ctx: {
            config: { max_iterations: 8 },
            signal: cancel.signal,
            askUser: async () => ({ kind: "answer", answers: ["ANSWER-D1-TOKEN"] }),
            reportIteration: async (n) => { if (n === 2) cancel.abort(new CredentialSwitchSignal()); return undefined; },
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.ok(r.prompts.some((p) => /ANSWER-D1-TOKEN/.test(p)), "the answer reached an earlier turn");
        declined(r, 4);
      });

      // Mutation B2: the replay exemption `!replay` of the interrupted-context latch applies to a replay of a LATER
      // first-implement turn. Turn J carried the snapshot and asked; the answer turn reuses iteration 1 without the
      // snapshot, a switch interrupts it before model evidence, and the replay's refused resume must fail closed.
      it("B2: a replay of the ask_user answer turn after the snapshot turn fails a refused resume closed", async () => {
        const ask: Script = [{
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "ta", name: "mcp__uzi__ask_user", input: { questions: [{ question: "Which db?" }] } }] },
        } as unknown as SDKMessage, resultSuccess()];
        const cancel = new AbortController();
        const interrupt: Script = (signal) => { cancel.abort(new CredentialSwitchSignal()); return hangUntilAbort(signal); };
        const r = await driveWith({
          before: [ask, interrupt],
          ctx: {
            interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
            config: { max_iterations: 5 },
            signal: cancel.signal,
            askUser: async () => ({ kind: "answer", answers: ["ANSWER-B2-TOKEN"] }),
            reportIteration: async () => undefined,
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.ok(r.prompts.some((p) => /ANSWER-B2-TOKEN/.test(p)), "the answer reached the interrupted turn");
        declined(r, 4);
      });

      // R7 (implement park): the switch lands while the lead's park_run question waits (question_reentry). The re-asked
      // answer rides the refused turn as bare answers: the question is not restated, so the fresh session cannot be
      // handed it and the rebuild fails closed.
      it("R7b: a refused resume of the turn after an implement park re-entry fails closed", async () => {
        let n = 0;
        const r = await driveWith({
          ctx: {
            config: { max_iterations: 5 },
            parkRunSupported: true,
            requestParkRun: async () => {
              if (++n === 1) throw new CredentialSwitchSignal();
              return { kind: "answer", answers: ["PARK-ANSWER-TOKEN"] };
            },
            reportIteration: async () => undefined,
          },
          before: [[parkRunTurn(), resultSuccess()]],
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        declined(r, 3);
      });

      // R12 (preapproved): an ordinary, non-seeded preapproved run that inherited a session from an earlier claim.
      it("R12b: an inherited session on a non-seeded preapproved run fails a refused implement resume closed", async () => {
        const { queryFn, turns } = recordingWithPrompts([[refusalFrame("sess-1")], doneTurn("fresh-2")]);
        const cancel = new AbortController();
        const hook = applying();
        const { ctx, emits } = makeCtx({
          ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
          planApproved: true, approvedPlan: "# Approved plan", sessionId: "sess-1", seeded: false,
          reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        declined({ outcome, turns, emits }, 1);
      });

      // Mutation N1: the builder keeps rebuilding a later turn without the interrupted-owner context.
      it("N1: interrupted-owner context dispatched on an earlier turn fails a later turn's rebuild closed", async () => {
        const r = await driveWith({
          before: [work()],
          ctx: {
            interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
            config: { max_iterations: 5 },
            getInterruptedCalls: () => m3Calls(),
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /interrupted_calls_/, "the earlier turn carried the note");
        declined(r, 3);
      });

      // Mutation N1b: the builder re-queries the calls getter, which the lifecycle re-arm of an applied switch
      // invalidates (it returns undefined afterwards), so a note delivered before the switch is no longer seen.
      it("N1b: an interrupted-calls note delivered before the switch fails the rebuild closed after the getter is invalidated", async () => {
        const cancel = new AbortController();
        let switched = false;
        const r = await driveWith({
          before: [work()],
          ctx: {
            config: { max_iterations: 5 },
            signal: cancel.signal,
            getInterruptedCalls: () => (switched ? undefined : m3Calls()),
            reportIteration: async (n) => {
              if (n === 2) { switched = true; cancel.abort(new CredentialSwitchSignal()); }
              return undefined;
            },
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /interrupted_calls_/, "the earlier turn carried the note");
        declined(r, 3);
      });

      // Mutation N1c: the latch records only the calls note, so interrupted-work context delivered through the
      // snapshot alone (no calls getter at all) is forgotten and a later turn's rebuild restarts.
      it("N1c: an interrupted snapshot delivered without a calls note fails a later turn's rebuild closed", async () => {
        const r = await driveWith({
          before: [work()],
          ctx: {
            interruptedSnapshot: { base: "interrupted", interruptedEdits: false, commits: 0 },
            config: { max_iterations: 5 },
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.doesNotMatch(r.prompts[1]!, /interrupted_calls_/, "no calls note rode the earlier turn");
        declined(r, 3);
      });

      // Mutation F: dropping `reworkForTurn?.answered` from the builder's fail-closed line. The answered rework's
      // text rides the refused turn itself, so only that line stops the rebuild restating the superseded contract.
      // (`drive.approvedContractSuperseded` alone is unreachable here: a later turn is stopped by the earlier-text
      // check, and the claimed-scope case by hasClaimedOwnerCompletionScope.)
      it("F: a refusal of the answered completion-rework turn fails closed instead of restating the superseded contract", async () => {
        const milestones = [{ id: "m2", title: "M2-TITLE" }];
        const canonical = { plan: "server canonical contract CANON-TOKEN", milestones, candidate_digest: "a".repeat(64), claimGeneration: 7 };
        const cancel = new AbortController();
        const askDone: Script = [{
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "d", name: "mcp__uzi__signal_done", input: { owner_decision_requested: { reason: "Need scope decision" } } }] },
        } as unknown as SDKMessage, resultSuccess()];
        let attempts = 0;
        let iterations = 0;
        const r = await driveWith({
          before: [askDone],
          ctx: {
            kind: "issue", completionInterlock: true, claimGeneration: 7, frozenMilestones: milestones,
            config: { max_iterations: 8 },
            signal: cancel.signal,
            gatePlan: async () => ({ kind: "approve", approval: "cross_check", selection: { status: "absent" }, canonical }) as never,
            recordCompletionAttempt: async () => ({ unmet: ["m2"], attemptCount: ++attempts }),
            askCompletionQuestion: async () => ({ outcome: "continue", guidance: "OWNER-GUIDANCE-F" }),
            reportIteration: async () => { if (++iterations === 2) cancel.abort(new CredentialSwitchSignal()); return undefined; },
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.match(r.prompts[1]!, /CANON-TOKEN/, "the first implement turn repeated the checked contract");
        declined(r, 3);
      });

      // D(ii): the owner's guidance on an answered completion rework reached an EARLIER turn of a contract that is
      // not repeated (no cross-check), and the refusal lands on the turn after it.
      it("D2: an answered completion rework on an earlier turn fails a later refused resume closed", async () => {
        const milestones = [{ id: "m2", title: "M2-TITLE" }];
        const cancel = new AbortController();
        const askDone: Script = [{
          type: "assistant", session_id: "sess-1",
          message: { content: [{ type: "tool_use", id: "d", name: "mcp__uzi__signal_done", input: { owner_decision_requested: { reason: "Need scope decision" } } }] },
        } as unknown as SDKMessage, resultSuccess()];
        let attempts = 0;
        const r = await driveWith({
          before: [askDone, work()],
          ctx: {
            kind: "issue", completionInterlock: true, frozenMilestones: milestones,
            config: { max_iterations: 8 },
            signal: cancel.signal,
            recordCompletionAttempt: async () => ({ unmet: ["m2"], attemptCount: ++attempts }),
            askCompletionQuestion: async () => ({ outcome: "continue", guidance: "OWNER-GUIDANCE-D2" }),
            // Iteration 2 is the answered rework turn; the switch trips at the one after it.
            reportIteration: async (n) => { if (n === 3) cancel.abort(new CredentialSwitchSignal()); return undefined; },
          },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.ok(r.prompts.some((p) => /OWNER-GUIDANCE-D2/.test(p)), "the guidance reached an earlier turn");
        declined(r, 4);
      });

      // Mutation H: `recordDeliveredTexts(state, [feedback])` -> `[]`.
      it("H: a human plan revision's feedback delivered earlier fails a refused implement resume closed", async () => {
        const cancel = new AbortController();
        const hook = applying();
        let gates = 0;
        const { queryFn, turns, prompts } = recordingWithPrompts([
          [initFrame("sess-1"), submitPlan(`# Plan ${PLAN_TOKEN}`), resultSuccess()],
          [submitPlan("# Plan v2"), resultSuccess()],
          [refusalFrame("sess-1")],
          doneTurn("fresh-2"),
        ]);
        const { ctx, emits } = makeCtx({
          ...hook.overrides, ownerHistoryEmpty: true, signal: cancel.signal,
          gatePlan: async () => {
            gates++;
            return (gates === 1 ? { kind: "revise", feedback: "FEEDBACK-H-TOKEN" } : { kind: "approve", selection: { status: "absent" } }) as PlanVerdict;
          },
          reportIteration: async (n) => { if (n === 1) cancel.abort(new CredentialSwitchSignal()); return undefined; },
        });
        const outcome = await new SdkExecutor(nullLogger(), homeDir, { queryFn, emptyTurnBackoffBaseMs: 0 }).run(ctx).then(() => undefined, (e: unknown) => e);
        assert.match(prompts[1]!, /FEEDBACK-H-TOKEN/, "the revision delivered the feedback");
        declined({ outcome, turns, emits }, 3);
      });

      describe("a decisions memo the plan prompt already placed", () => {
        const MEMO = "MEMO-TOKEN-5065";
        const injected = (emits: EmittedMessage[]): number => statusTexts(emits).filter((t) => /decisions memo injected/.test(t)).length;
        const memoCount = (p: string): number => p.split(MEMO).length - 1;

        // Mutation E: the rebuilt prompt carries the memo and announces it, once more than the plan prompt did.
        it("E: the rebuilt prompt carries the memo and its placement is announced", async () => {
          const r = await driveWith({ ctx: { decisionsMemo: MEMO } }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
          assert.strictEqual(r.outcome, undefined, String(r.outcome));
          assert.strictEqual(memoCount(r.prompts[0]!), 1, "the plan prompt placed it");
          assert.strictEqual(memoCount(r.prompts[1]!), 0, "the resumed turn did not");
          assert.strictEqual(memoCount(r.prompts[2]!), 1, "the rebuilt restart carries it once");
          assert.strictEqual(injected(r.emits), 2, "the plan placement and the rebuilt restart's");
        });

        // Mutation G: dropping the try/catch around `sessionlessPrompt?.()`. The announce emit is the one natural
        // throw path inside the builder (the second memo announcement throws).
        it("G: a builder that throws leaves the original refusal, with no fresh query", async () => {
          const seen: EmittedMessage[] = [];
          let announces = 0;
          const r = await driveWith({
            ctx: {
              decisionsMemo: MEMO,
              emit: (m) => {
                seen.push(m);
                if (m.kind === "status" && /decisions memo injected/.test(String((m.payload as { text?: string }).text)) && ++announces === 2) {
                  throw new Error("announce failed");
                }
              },
            },
          }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
          declined({ outcome: r.outcome, turns: r.turns, emits: seen }, 2);
          assert.strictEqual(announces, 2, "the builder was reached");
        });
      });

      // Mutation L: `wipRecovered: firstImplementTurn ? ctx.wipRecovered : undefined` -> `ctx.wipRecovered`.
      it("L: a later turn's rebuild does not restate the WIP-recovered note", async () => {
        const r = await driveWith({
          before: [work()],
          ctx: { wipRecovered: true, resumed: true, config: { max_iterations: 5 } },
        }, [refusalFrame("sess-1")], doneTurn("fresh-2"));
        assert.strictEqual(r.outcome, undefined, String(r.outcome));
        assert.match(r.prompts[1]!, /UNCOMMITTED changes recovered/, "the first turn carried the note");
        assert.doesNotMatch(r.prompts[3]!, /UNCOMMITTED changes recovered/);
        assert.match(r.prompts[3]!, /could not be resumed after a credential switch/, "it is the rebuilt restart");
      });
    });

    it("another failure with no model evidence (auth) is not a refusal", async () => {
      const failing: Script = () => failingStream("401 Unauthorized: invalid x-api-key");
      const r = await drive(failing);
      assert.match(String(r.outcome), /401/);
      assert.strictEqual(r.turns.length, 2);
      assert.strictEqual(refusal(r.emits).length, 0);
    });
  });

  it("laneSettled is false when ONLY the guarded lane is poisoned (its quiesce succeeds)", async (t) => {
    const { ClaudeCommandLane } = await import("../src/claude-command/lane.js");
    const cancel = new AbortController();
    t.mock.method(ClaudeCommandLane.prototype, "quiesce", async () => undefined);
    t.mock.getter(ClaudeCommandLane.prototype, "poisoned", () => true);
    const { queryFn } = fakeTurns([
      [submitPlan("# Plan"), resultSuccess()],
      (signal) => { cancel.abort(new CredentialSwitchSignal()); return hangUntilAbort(signal); },
      doneTurn(),
    ]);
    const opts: Array<{ site: string; laneSettled: boolean; signal?: unknown } | undefined> = [];
    const commands = { protect: () => ({}), unprotect: () => true };
    const { ctx } = makeCtx({
      signal: cancel.signal,
      capturedMemory: () => ({ commands, context: {}, flight: {}, lifecycleRevision: 1 }) as never,
      attemptCredentialSwitch: async (o) => { opts.push(o); throw new Error("stop here"); },
    });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /stop here|unconfirmed/);
    // Issue #4806: the caught switch signal rides the hook options (the runner tells a deferred receipt signal by it).
    assert.deepEqual(opts.map((o) => [o?.site, o?.laneSettled, o?.signal instanceof CredentialSwitchSignal]), [["implement_turn", false, true]]);
  });

  it("laneSettled is false when the guarded lane's quiesce failed after the switch trip took the carrier", async (t) => {
    const { ClaudeCommandLane, GuardedCommandUnconfirmedError } = await import("../src/claude-command/lane.js");
    const cancel = new AbortController();
    // Only the turn the switch interrupted fails its join; the plan turn before it joins cleanly.
    t.mock.method(ClaudeCommandLane.prototype, "quiesce", async () => {
      if (cancel.signal.aborted) throw new GuardedCommandUnconfirmedError("fixture unconfirmed");
    });
    const { queryFn } = fakeTurns([
      [submitPlan("# Plan"), resultSuccess()],
      // The switch lands while the implement turn is live; its join then fails.
      (signal) => { cancel.abort(new CredentialSwitchSignal()); return hangUntilAbort(signal); },
      doneTurn(),
    ]);
    const opts: Array<{ site: string; laneSettled: boolean; signal?: unknown } | undefined> = [];
    const commands = { protect: () => ({}), unprotect: () => true };
    const { ctx } = makeCtx({
      signal: cancel.signal,
      capturedMemory: () => ({ commands, context: {}, flight: {}, lifecycleRevision: 1 }) as never,
      // The switch trip is held first, so the lane failure never becomes the turn's error: the hook sees it.
      attemptCredentialSwitch: async (o) => { opts.push(o); throw new Error("stop here"); },
    });
    await assert.rejects(new SdkExecutor(nullLogger(), homeDir, { queryFn }).run(ctx), /stop here|unconfirmed/);
    // Issue #4806: the caught switch signal rides the hook options (the runner tells a deferred receipt signal by it).
    assert.deepEqual(opts.map((o) => [o?.site, o?.laneSettled, o?.signal instanceof CredentialSwitchSignal]), [["implement_turn", false, true]]);
  });
});
