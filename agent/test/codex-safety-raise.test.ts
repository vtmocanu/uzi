// Issue #5142 (D10.6): a Codex boundary whose deadline the owner raises while it runs. The boundary follows the live
// deadline in place (one timer, one permit, the same permit.signal), a step that already runs on a fixed bound keeps it,
// and a failure carries the cut of the bound that ended it, by identity, only when that bound is what ended it.
// Virtual time: Date and setTimeout are mocked and advanced by hand, so no test sleeps and none races suite load.
import assert from "node:assert/strict";
import { describe, it, type TestContext } from "node:test";
import { PassThrough } from "node:stream";
import { CodexRequestFailure } from "../src/client.js";
import { buildRunLaneReconcile, createRunLaneInstallerReconcile } from "../src/codex/codex-executor.js";
import {
  CodexBoundaryError, CodexExecutionSafetyImpl, createCodexExecutionSafety,
  type ArmBoundaryDeadline, type BoundarySeams, type ReconcileBeforeBoundary, type ReconcileOutcome,
} from "../src/codex/safety.js";
import { selectCodexBinding } from "../src/codex/select.js";
import { SupervisedChildExitTimeoutError } from "../src/codex/launcher.js";
import { ExecutionRegistry, newLocalExecutionEpoch, type ReapOutcome, type RegisteredRoot, type RootKind } from "../src/codex/registry.js";
import type { BoundaryPermit, BoundaryRequest, RaisableDeadline } from "../src/harness.js";
import { TrustedExecutionRefusal } from "../src/trusted-execution-refusal.js";

const settle = () => new Promise<void>(resolve => setImmediate(resolve));

function defer<T = void>(): { promise: Promise<T>; resolve: (value: T) => void } {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(res => { resolve = res; });
  return { promise, resolve };
}

/** A raisable deadline the test moves by hand; every cut a boundary reports is recorded and returned as a token. */
function liveDeadline(initial: number) {
  let current = initial;
  const listeners = new Set<(deadlineAt: number) => void>();
  const cuts: Array<{ bound: number }> = [];
  const view: RaisableDeadline = {
    current: () => current,
    subscribe: listener => { listeners.add(listener); return () => { listeners.delete(listener); }; },
    cut: bound => { const token = { bound }; cuts.push(token); return token; },
  };
  return {
    view, cuts,
    listeners: () => listeners.size,
    raise(to: number) { current = to; for (const listener of listeners) listener(to); },
  };
}

/** The cut a failure carries: the boundary error's own, or its action error's. */
function cutOf(error: unknown): unknown {
  const named = error as { wallCut?: unknown; actionError?: unknown };
  return named.wallCut ?? (named.actionError as { wallCut?: unknown } | undefined)?.wallCut;
}

const quiescentSeams = (epoch: number, over: Partial<BoundarySeams> = {}): BoundarySeams => ({
  quiesce: async () => ({ kind: "quiescent", epoch }),
  reap: async (_request, closedEpoch) => ({ kind: "observed_empty", evidence: "supervisor_echild", epoch: closedEpoch }),
  dispose: async () => ({ kind: "disposed" }),
  spawnRoot: async () => { throw new Error("no root is spawned here"); },
  ...over,
});

/** A boundary timer the test fires by hand, so the clock reads whatever the test has ticked to when it does. */
const handFiredTimer = () => {
  const timer: { fire?: () => void } = {};
  return { timer, armDeadline: ((_request, _ms, fire) => { timer.fire = fire; return () => { timer.fire = undefined; }; }) as ArmBoundaryDeadline };
};

const request = (live: RaisableDeadline | undefined, deadlineMs = 100): BoundaryRequest => ({
  boundary: "finalize", deadlineMs, ...(live ? { raisableDeadline: live } : {}),
});

function virtualSafety(t: TestContext, epoch: number, over: Partial<BoundarySeams> = {}, reconcile?: ReconcileBeforeBoundary) {
  t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
  const registry = new ExecutionRegistry(newLocalExecutionEpoch(epoch));
  return { registry, safety: new CodexExecutionSafetyImpl(registry, quiescentSeams(epoch, over), reconcile) };
}

class FakeRoot implements RegisteredRoot {
  constructor(readonly kind: RootKind, private readonly reapImpl: (d: number) => Promise<ReapOutcome> = async () => ({ ok: true })) {}
  reap(d: number): Promise<ReapOutcome> { return this.reapImpl(d); }
  async dispose(): Promise<void> {}
}

describe("a boundary follows a raised deadline in place", () => {
  it("re-arms its one timer, keeps the same permit.signal object, and runs past the old deadline", async t => {
    const { safety } = virtualSafety(t, 61);
    const live = liveDeadline(100);
    const entered = defer();
    const release = defer();
    let before: AbortSignal | undefined;
    let permitSeen: BoundaryPermit | undefined;
    const done = safety.withBoundary(request(live.view), async permit => {
      permitSeen = permit;
      before = permit.signal;
      entered.resolve();
      await release.promise;
      return "finished";
    });
    await entered.promise;
    assert.equal(live.listeners(), 1);
    live.raise(500);
    t.mock.timers.tick(150);
    assert.equal(permitSeen!.signal.aborted, false, "the old deadline passed without aborting the permit");
    assert.equal(permitSeen!.signal, before, "the permit signal is the same object after the raise");
    release.resolve();
    assert.equal(await done, "finished");
    assert.equal(live.cuts.length, 0, "nothing was cut");
    assert.equal(live.listeners(), 0, "the subscription ends with the boundary");
  });

  it("the raised deadline is still a hard one: it aborts the permit and the failure carries that bound's cut", async t => {
    const { safety } = virtualSafety(t, 62);
    const live = liveDeadline(100);
    const entered = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      entered.resolve();
      await new Promise<void>(resolve => permit.signal.addEventListener("abort", () => resolve(), { once: true }));
      throw permit.signal.reason ?? new Error("aborted");
    });
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "action");
      assert.deepEqual(live.cuts, [{ bound: 500 }], "one cut, at the raised deadline");
      assert.equal(error.wallCut, live.cuts[0], "the boundary error carries that exact cut");
      return true;
    });
    await entered.promise;
    live.raise(500);
    t.mock.timers.tick(499);
    await settle();
    t.mock.timers.tick(1);
    await checked;
  });

  it("without a raise the old deadline is the cut", async t => {
    const { safety } = virtualSafety(t, 63);
    const live = liveDeadline(100);
    const entered = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      entered.resolve();
      await new Promise<void>(resolve => permit.signal.addEventListener("abort", () => resolve(), { once: true }));
      throw permit.signal.reason ?? new Error("aborted");
    });
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.deepEqual(live.cuts, [{ bound: 100 }]);
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await entered.promise;
    t.mock.timers.tick(100);
    await checked;
  });

  it("a raise after the boundary returned, or after its own timer fired, moves nothing", async t => {
    const arms: Array<{ ms: number; cancelled: boolean }> = [];
    const { safety } = virtualSafety(t, 64, {
      armDeadline: (_request, ms, fire) => {
        const entry = { ms, cancelled: false };
        arms.push(entry);
        const timer = setTimeout(fire, ms);
        return () => { entry.cancelled = true; clearTimeout(timer); };
      },
    });
    const live = liveDeadline(100);
    await safety.withBoundary(request(live.view), async () => undefined);
    assert.equal(live.listeners(), 0);
    const armed = arms.length;
    live.raise(900);
    t.mock.timers.tick(1000);
    assert.equal(arms.length, armed, "a raise after the boundary returned arms nothing");

    const second = liveDeadline(100);
    const entered = defer();
    const aborted = defer();
    const done = safety.withBoundary(request(second.view), async permit => {
      entered.resolve();
      permit.signal.addEventListener("abort", () => aborted.resolve(), { once: true });
      await aborted.promise;
    });
    const checked = assert.rejects(done, CodexBoundaryError);
    await entered.promise;
    t.mock.timers.tick(100);
    await aborted.promise;
    const armedAfterFire = arms.length;
    second.raise(900);
    assert.equal(arms.length, armedAfterFire, "a raise after the timer fired re-arms nothing");
    await checked;
  });

  it("refuses a raisable deadline together with a checkpoint stop or a graceful shutdown checkpoint", async t => {
    const { safety } = virtualSafety(t, 65);
    const live = liveDeadline(100);
    const stop = { signal: new AbortController().signal, now: Date.now } as never;
    await assert.rejects(safety.withBoundary({ ...request(live.view), checkpointStop: stop }, async () => undefined), TrustedExecutionRefusal);
    const shutdown = { stopSignal: new AbortController().signal, deadlineAt: 1000 } as never;
    await assert.rejects(safety.withBoundary({ ...request(live.view), gracefulShutdownCheckpoint: shutdown }, async () => undefined), TrustedExecutionRefusal);
    assert.equal(live.listeners(), 0, "refused before anything subscribed");
  });
});

describe("a raise in each stage of the boundary", () => {
  it("queue wait: a deadline raised while the boundary queued is its entry deadline", async t => {
    const { safety } = virtualSafety(t, 66);
    const holdA = defer();
    const aEntered = defer();
    const a = safety.withBoundary({ boundary: "finalize", deadlineMs: 100_000 }, async () => { aEntered.resolve(); await holdA.promise; });
    await aEntered.promise;
    const live = liveDeadline(100);
    let ran = false;
    const b = safety.withBoundary(request(live.view), async () => { ran = true; });
    await settle();
    t.mock.timers.tick(150);
    live.raise(1000);
    holdA.resolve();
    await a;
    await b;
    assert.equal(ran, true, "past its old deadline while queued, it ran on the raised one");
    assert.equal(live.cuts.length, 0);
  });

  it("queue wait, control: without the raise the queued boundary expires before it starts", async t => {
    const { safety } = virtualSafety(t, 67);
    const holdA = defer();
    const aEntered = defer();
    const a = safety.withBoundary({ boundary: "finalize", deadlineMs: 100_000 }, async () => { aEntered.resolve(); await holdA.promise; });
    await aEntered.promise;
    const live = liveDeadline(100);
    const b = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(b, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.errors[0]?.message, "codex boundary expired in the acquisition queue");
      return true;
    });
    await settle();
    t.mock.timers.tick(150);
    holdA.resolve();
    await a;
    await checked;
  });

  it("quiesce wait: accepted work that settles after the old deadline ends the real registry wait clean", async t => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(68));
    const reservation = registry.reserveLaunch("provider");
    assert.equal(reservation.kind, "reserved");
    const safety = createCodexExecutionSafety(registry, async () => new FakeRoot("boundary_action"));
    const live = liveDeadline(100);
    let ran = false;
    const done = safety.withBoundary(request(live.view), async () => { ran = true; });
    await settle();
    t.mock.timers.tick(40);
    live.raise(500);
    t.mock.timers.tick(160);
    await settle();
    if (reservation.kind === "reserved") registry.cancelReservation(reservation.reservation);
    await done;
    assert.equal(ran, true);
    assert.equal(live.cuts.length, 0);
  });

  it("quiesce wait, control: the same work held past an unraised deadline is the wall's cut", async t => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(69));
    assert.equal(registry.reserveLaunch("provider").kind, "reserved");
    const safety = createCodexExecutionSafety(registry, async () => new FakeRoot("boundary_action"));
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.equal(error.wallCut, live.cuts[0]);
      assert.equal(live.cuts[0]?.bound, 100);
      return true;
    });
    await settle();
    t.mock.timers.tick(100);
    await checked;
  });

  it("quiesce incomplete for another reason is not the wall's: the raised deadline has not passed, so no cut is carried", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 70, {
      quiesce: async () => { await gate.promise; return { kind: "incomplete", errors: [{ category: "protocol", message: "a callback never settled" }] }; },
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.wallCut, undefined);
      return true;
    });
    await settle();
    live.raise(500);
    t.mock.timers.tick(150);
    gate.resolve();
    await checked;
  });

  it("reconcile ending before the old deadline: the boundary still runs on the raised deadline afterwards", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 71, {}, async () => { await gate.promise; return { kind: "ready" }; });
    const live = liveDeadline(100);
    const entered = defer();
    const release = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      entered.resolve();
      await release.promise;
      assert.equal(permit.signal.aborted, false);
      return "ok";
    });
    await settle();
    live.raise(500);
    t.mock.timers.tick(90);
    gate.resolve();
    await entered.promise;
    t.mock.timers.tick(200);
    release.resolve();
    assert.equal(await done, "ok");
    assert.equal(live.cuts.length, 0);
  });

  it("reconcile crossing the old deadline keeps its fixed bound: a refusal that names the deadline carries the OLD cut", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 72, {}, async () => {
      await gate.promise;
      return { kind: "blocked", errors: [{ category: "timeout", message: "did not settle before reconcile" }], deadlineExhausted: true };
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.deepEqual(live.cuts, [{ bound: 100 }], "the bound the reconcile ran on, not the raised one");
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    live.raise(500);
    t.mock.timers.tick(120);
    gate.resolve();
    await checked;
  });

  it("an unrelated reconcile refusal held until after the boundary's own timer recorded a cut carries no cut", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 73, {}, async () => {
      await gate.promise;
      return { kind: "blocked", errors: [{ category: "protocol", message: "dependency install did not settle" }] };
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(live.cuts.length, 1, "the timer did record a cut at the old deadline");
      assert.equal(error.wallCut, undefined, "but the refusal does not carry it: it is not what ended the step");
      return true;
    });
    await settle();
    t.mock.timers.tick(100);
    gate.resolve();
    await checked;
  });

  // The boundary's own timer aborts the signal the reconcile was handed with the cut it recorded as the reason. A reconcile
  // that ended because of that abort says so by that reason, and the failure then carries the cut by identity, wherever the
  // clock reads: the cut follows the abort, never the time.
  const blockedByAbort = (signal: AbortSignal): ReconcileOutcome => ({
    kind: "blocked", errors: [{ category: "authorization", message: "codex subscription boundary reconcile deferred: refresh outcome unknown" }],
    deferral: "refresh_unknown", abortReason: signal.reason,
  });
  /** A reconcile that waits for its signal to abort, then refuses naming the abort's reason. */
  const reconcileAbortedByBoundary: ReconcileBeforeBoundary = async (_request, signal) => {
    await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
    return blockedByAbort(signal);
  };
  it("a reconcile the boundary's own timer ended carries that timer's cut by identity, though the clock reads one millisecond before the bound", async t => {
    const { timer, armDeadline } = handFiredTimer();
    const { safety } = virtualSafety(t, 87, { armDeadline }, reconcileAbortedByBoundary);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(error.deferral, "refresh_unknown", "the refusal's own deferral is unchanged");
      assert.deepEqual(live.cuts, [{ bound: 100 }], "one cut, the bound the timer was armed for");
      assert.equal(error.wallCut, live.cuts[0], "the failure carries the timer's recorded cut itself");
      return true;
    });
    await settle();
    t.mock.timers.tick(99);
    timer.fire!();
    await checked;
  });

  it("a reconcile the boundary's own timer ended after a raise carries the cut of the raised bound the timer fired at", async t => {
    const { safety } = virtualSafety(t, 88, {}, reconcileAbortedByBoundary);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.deepEqual(live.cuts, [{ bound: 500 }], "the reconcile was not shortened by the raise: the timer's bound ended it");
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    t.mock.timers.tick(40);
    live.raise(500);
    t.mock.timers.tick(460);
    await checked;
  });

  it("a reconcile an abort of another reason ended, after the timer recorded a cut, carries no cut", async t => {
    const { timer, armDeadline } = handFiredTimer();
    const gate = defer();
    const unrelated = new Error("an abort that is not the timer's");
    const { safety } = virtualSafety(t, 89, { armDeadline }, async () => {
      await gate.promise;
      return { kind: "blocked", errors: [{ category: "authorization", message: "refused" }], abortReason: unrelated };
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(live.cuts.length, 1, "the timer did record a cut");
      assert.equal(error.wallCut, undefined, "the abort that ended the reconcile is not the timer's");
      return true;
    });
    await settle();
    t.mock.timers.tick(100);
    timer.fire!();
    gate.resolve();
    await checked;
  });

  it("a refusal that names no abort, handled after the timer fired with the clock one millisecond before the bound, carries no cut", async t => {
    const { timer, armDeadline } = handFiredTimer();
    const gate = defer();
    const { safety } = virtualSafety(t, 90, { armDeadline }, async () => {
      await gate.promise;
      return { kind: "blocked", errors: [{ category: "authorization", message: "codex subscription boundary reconcile failed" }] };
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(live.cuts.length, 1, "the timer did record a cut");
      assert.equal(error.wallCut, undefined, "the refusal did not name the abort, so it is not the timer's");
      return true;
    });
    await settle();
    t.mock.timers.tick(99);
    timer.fire!();
    gate.resolve();
    await checked;
  });

  it("a refusal that names an abort reason, with no timer cut recorded, carries no cut", async t => {
    const { safety } = virtualSafety(t, 91, {}, async () => ({
      kind: "blocked", errors: [{ category: "authorization", message: "refused" }], abortReason: new Error("an abort"),
    }));
    const live = liveDeadline(100);
    await assert.rejects(safety.withBoundary(request(live.view), async () => assert.fail("must not run")), (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.wallCut, undefined);
      return true;
    });
    assert.equal(live.cuts.length, 0, "nothing was cut");
  });

  it("a boundary with no raisable deadline records and carries nothing for an abort of its own timer", async t => {
    const { safety } = virtualSafety(t, 92, {}, reconcileAbortedByBoundary);
    const done = safety.withBoundary(request(undefined), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(error.wallCut, undefined);
      return true;
    });
    await settle();
    t.mock.timers.tick(100);
    await checked;
  });

  it("an unrelated quiesce failure held until after the boundary's own timer recorded a cut carries no cut", async t => {
    const gate = defer();
    let fireTimer: (() => void) | undefined;
    const { safety } = virtualSafety(t, 82, {
      quiesce: async () => { await gate.promise; return { kind: "incomplete", errors: [{ category: "protocol", message: "a callback never settled" }] }; },
      // The boundary's own timer is fired by hand, so the clock has not reached the bound when the quiesce ends.
      armDeadline: (_request, _ms, fire) => { fireTimer = fire; return () => { fireTimer = undefined; }; },
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.equal(live.cuts.length, 1, "the timer did record a cut at the old deadline");
      assert.equal(error.wallCut, undefined, "but the failure does not carry it: it is not what ended the step");
      return true;
    });
    await settle();
    fireTimer!();
    gate.resolve();
    await checked;
  });

  // The quiesce stage cuts on what the quiesce reports (`deadlineExpired`), never on what its clock reads when it returns.
  it("an incomplete quiesce that does not name the deadline carries no cut, though the clock already reads past the bound", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 83, {
      quiesce: async () => { await gate.promise; return { kind: "incomplete", errors: [{ category: "protocol", message: "the epoch was poisoned during the wait" }] }; },
      // The boundary's own timer never fires, so nothing but the quiesce result could name the deadline.
      armDeadline: () => () => undefined,
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.equal(error.wallCut, undefined, "the clock reads past the bound, but the quiesce did not end on it");
      assert.equal(live.cuts.length, 0, "no bound was recorded as failing a step");
      return true;
    });
    await settle();
    t.mock.timers.tick(150);
    gate.resolve();
    await checked;
  });

  it("an incomplete quiesce that names the deadline carries its cut, though the clock still reads one millisecond before the bound", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 84, {
      quiesce: async () => {
        await gate.promise;
        return { kind: "incomplete", errors: [{ category: "protocol", message: "a callback never settled" }], deadlineExpired: true };
      },
      armDeadline: () => () => undefined,
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.deepEqual(live.cuts, [{ bound: 100 }], "the live bound the quiesce ran on");
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    t.mock.timers.tick(99);
    gate.resolve();
    await checked;
  });

  /** A real registry and safety whose boundary timer never fires and whose clock the test sets; the registry's own wait timer is virtual. */
  function realQuiesce(t: TestContext, epoch: number) {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(epoch));
    assert.equal(registry.reserveLaunch("provider").kind, "reserved");
    const clock = { now: 0 };
    const safety = createCodexExecutionSafety(registry, async () => new FakeRoot("boundary_action"), undefined, undefined, undefined,
      () => () => undefined, () => clock.now);
    return { registry, safety, clock };
  }

  it("a real quiesce wait that ends on its own timer carries the cut even when the clock reads before the bound", async t => {
    const { safety, clock } = realQuiesce(t, 85);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.deepEqual(live.cuts, [{ bound: 100 }]);
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    clock.now = 99;
    t.mock.timers.tick(100);
    await checked;
  });

  it("a real quiesce wait the epoch's poison ended carries no cut even when the clock reads past the bound", async t => {
    const { registry, safety, clock } = realQuiesce(t, 86);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "quiesce");
      assert.equal(error.errors[0]?.message, "an unrelated fault during the wait");
      assert.equal(error.wallCut, undefined);
      assert.equal(live.cuts.length, 0);
      return true;
    });
    await settle();
    clock.now = 150;
    registry.poison({ category: "protocol", message: "an unrelated fault during the wait" });
    await checked;
  });

  it("reap ending before the old deadline: the action then runs past it on the raised deadline", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 74, {
      reap: async (_request, epoch) => { await gate.promise; return { kind: "observed_empty", evidence: "supervisor_echild", epoch }; },
    });
    const live = liveDeadline(100);
    const entered = defer();
    const release = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      entered.resolve();
      await release.promise;
      assert.equal(permit.signal.aborted, false);
      return "ok";
    });
    await settle();
    live.raise(500);
    t.mock.timers.tick(90);
    gate.resolve();
    await entered.promise;
    t.mock.timers.tick(300);
    release.resolve();
    assert.equal(await done, "ok");
  });

  it("reap incomplete before its bound for an unrelated reason carries no cut", async t => {
    const { safety } = virtualSafety(t, 76, {
      reap: async () => ({ kind: "incomplete", errors: [{ category: "tool", message: "a root did not reap" }] }),
    });
    const live = liveDeadline(100);
    await assert.rejects(safety.withBoundary(request(live.view), async () => assert.fail("must not run")), (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.wallCut, undefined);
      return true;
    });
    assert.equal(live.cuts.length, 0);
  });

  it("reap crossing the old deadline keeps its fixed bound: incomplete there carries the OLD cut", async t => {
    const gate = defer();
    const { safety } = virtualSafety(t, 75, {
      reap: async () => { await gate.promise; return { kind: "incomplete", errors: [{ category: "timeout", message: "reap timed out" }] }; },
    });
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reap");
      assert.deepEqual(live.cuts, [{ bound: 100 }]);
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    live.raise(500);
    t.mock.timers.tick(120);
    gate.resolve();
    await checked;
  });
});

describe("a boundary child follows the raised deadline only when it was launched after the raise", () => {
  const childRequest = { argv: ["/usr/bin/git", "status"], cwd: "/tmp", env: {}, identity: "worker_pat" as const };

  /** A real registry and safety whose child waits for its own deadline argument, in virtual time. The child's root reaps
   *  clean only on a positive budget, like a real reap that is handed none, and records each budget it was given. Its wait
   *  fails with the launcher's typed exit timeout at that deadline, as the real supervisor's does (`stopsAtDeadline: false`
   *  leaves it running past it), or earlier, for a reason of its own, when `fail` opens. `now` replaces the safety's clock. */
  function withChild(t: TestContext, epoch: number, over: { stopsAtDeadline?: boolean; now?: () => number } = {}) {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(epoch));
    const budgets: number[] = [];
    const reapBudgets: number[] = [];
    const release = defer();
    const fail = defer();
    const strictRoot = () => new FakeRoot("boundary_action", async deadlineMs => {
      reapBudgets.push(deadlineMs);
      return deadlineMs > 0 ? { ok: true } : { ok: false, error: { category: "timeout", message: "reap was given no budget" } };
    });
    const safety = createCodexExecutionSafety(registry, async () => new FakeRoot("boundary_action"), undefined, undefined,
      async (_request, deadlineMs) => ({
        root: strictRoot(),
        stdin: new PassThrough(), stdout: new PassThrough(), stderr: new PassThrough(),
        waitChild: async deadline => {
          budgets.push(deadlineMs);
          return Promise.race([
            release.promise.then(() => ({ code: 0 })),
            fail.promise.then((): { code: number } => { throw new Error("the child failed for its own reason"); }),
            new Promise<{ code: number }>((_resolve, reject) => {
              if (over.stopsAtDeadline !== false) setTimeout(() => reject(new SupervisedChildExitTimeoutError(deadline)), deadline);
            }),
          ]);
        },
      }), undefined, over.now);
    return { registry, safety, budgets, reapBudgets, release, fail };
  }

  it("a child launched after the raise gets the raised budget and runs to completion past the old deadline", async t => {
    const { safety, budgets, release } = withChild(t, 77);
    const live = liveDeadline(100);
    const entered = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      entered.resolve();
      await settle();
      const child = await safety.spawnBoundaryProcess(permit, { ...childRequest });
      await child.completed;
    });
    await entered.promise;
    live.raise(500);
    await settle();
    t.mock.timers.tick(200);
    release.resolve();
    await done;
    assert.ok(budgets[0]! > 100 && budgets[0]! <= 500, `launch budget ${budgets[0]} follows the raised deadline`);
    assert.equal(live.cuts.length, 0);
  });

  it("a child launched before the raise keeps its bound, and its failure there carries that bound's cut", async t => {
    const { safety, reapBudgets } = withChild(t, 78);
    const live = liveDeadline(100);
    const launched = defer();
    let failure: unknown;
    const done = safety.withBoundary(request(live.view), async permit => {
      const child = await safety.spawnBoundaryProcess(permit, { ...childRequest });
      launched.resolve();
      try { await child.completed; } catch (error) { failure = error; throw error; }
    });
    const checked = assert.rejects(done);
    await launched.promise;
    live.raise(500);
    await settle();
    t.mock.timers.tick(100);
    await checked;
    assert.deepEqual(live.cuts, [{ bound: 100 }], "the child's own bound, the one it was launched with");
    assert.ok(failure instanceof SupervisedChildExitTimeoutError, "the child's own typed timeout, not a cleanup failure that replaced it");
    assert.equal(cutOf(failure), live.cuts[0], "the child's failure carries the cut by identity");
    assert.deepEqual(reapBudgets, [400], "the child's reap ran on the raised deadline, not on the spent one");
  });

  // The cut follows the cause of the child's failure, never the time it is handled at.
  it("a child that fails for an unrelated reason after its bound passed carries no cut", async t => {
    const { safety, fail } = withChild(t, 80, { stopsAtDeadline: false });
    const live = liveDeadline(100);
    const launched = defer();
    let failure: unknown;
    const done = safety.withBoundary(request(live.view), async permit => {
      const child = await safety.spawnBoundaryProcess(permit, { ...childRequest });
      launched.resolve();
      try { await child.completed; } catch (error) { failure = error; throw error; }
    });
    const checked = assert.rejects(done);
    await launched.promise;
    live.raise(500);
    await settle();
    t.mock.timers.tick(150);
    fail.resolve();
    await checked;
    assert.match((failure as Error).message, /the child failed for its own reason/, "the child's own failure");
    assert.equal(cutOf(failure), undefined, "handled after the child's bound, but not what that bound ended");
    assert.equal(live.cuts.length, 0, "no cut was recorded for it");
  });

  it("a child stopped by the supervisor's typed timeout carries its bound's cut, though the safety's clock still reads before the bound", async t => {
    // The timeout's timer starts from the event loop's cached time, so it can fire before the clock reaches the bound.
    const { safety } = withChild(t, 81, { now: () => 0 });
    const live = liveDeadline(100);
    const launched = defer();
    let failure: unknown;
    const done = safety.withBoundary(request(live.view), async permit => {
      const child = await safety.spawnBoundaryProcess(permit, { ...childRequest });
      launched.resolve();
      try { await child.completed; } catch (error) { failure = error; throw error; }
    });
    const checked = assert.rejects(done);
    await launched.promise;
    live.raise(500);
    await settle();
    t.mock.timers.tick(100);
    await checked;
    assert.ok(failure instanceof SupervisedChildExitTimeoutError);
    assert.deepEqual(live.cuts, [{ bound: 100 }], "the child's own bound");
    assert.equal(cutOf(failure), live.cuts[0], "the typed timeout carries the cut by identity");
  });

  it("a child launched before the raise that exits after the old deadline is reaped on the raised one", async t => {
    const { safety, reapBudgets, release } = withChild(t, 79);
    const live = liveDeadline(100);
    const launched = defer();
    const done = safety.withBoundary(request(live.view), async permit => {
      const child = await safety.spawnBoundaryProcess(permit, { ...childRequest });
      launched.resolve();
      await child.completed;
    });
    await launched.promise;
    live.raise(500);
    await settle();
    t.mock.timers.tick(99);
    release.resolve();
    await done;
    assert.deepEqual(reapBudgets, [401], "99 ms in, the reap gets what is left of the raised deadline, not the 1 ms of the old one");
    assert.equal(live.cuts.length, 0);
  });
});

// The real run-lane reconcile and dependency install wait under a raisable boundary: the boundary's own timer reaches them
// only through the signal they are handed, and they answer by the reason of the abort that ended them.
describe("the real credential reconcile and install wait report the boundary's own timer by the abort's reason", () => {
  function codexBinding(mode: "subscription" | "api_key") {
    const selection = selectCodexBinding({ codex: {
      auth_mode: mode, access_token: "claim-tok", capability: "run-cap",
      ...(mode === "subscription" ? { generation: 3, chatgpt_account_id: "account-1", chatgpt_plan_type: null } : {}),
    } });
    if (selection.kind !== "codex") throw new Error("expected a codex selection");
    return selection.binding;
  }
  /** An exchange that waits for the signal it is handed, then rejects as the client does for a cancelled request. */
  const cancelledBy = (signal?: AbortSignal) => new Promise<never>((_resolve, reject) => {
    signal?.addEventListener("abort", () => reject(new CodexRequestFailure("parent_abort")), { once: true });
  });
  const noToken = () => assert.fail("a refused reconcile registers no token");
  type Client = Parameters<typeof buildRunLaneReconcile>[1];

  for (const mode of ["subscription", "api_key"] as const) {
    it(`${mode}: an exchange the timer's abort cancelled carries the timer's cut, though the clock reads one millisecond before the bound`, async t => {
      const { timer, armDeadline } = handFiredTimer();
      const client = {
        refreshCodex: async (_runId: string, _request: unknown, _expected: unknown, signal?: AbortSignal) => cancelledBy(signal),
        releaseCodex: async (_runId: string, _request: unknown, _expected: unknown, signal?: AbortSignal) => cancelledBy(signal),
      } as unknown as Client;
      const { safety } = virtualSafety(t, 93, { armDeadline }, buildRunLaneReconcile("run-1", client, codexBinding(mode), noToken));
      const live = liveDeadline(100);
      const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
      const checked = assert.rejects(done, (error: unknown) => {
        assert.ok(error instanceof CodexBoundaryError);
        assert.equal(error.stage, "reconcile");
        assert.deepEqual(live.cuts, [{ bound: 100 }]);
        assert.equal(error.wallCut, live.cuts[0]);
        return true;
      });
      await settle();
      t.mock.timers.tick(99);
      timer.fire!();
      await checked;
    });
  }

  it("an install wait the timer's abort ended carries the timer's cut, though the clock reads one millisecond before the bound", async t => {
    const { timer, armDeadline } = handFiredTimer();
    const installer = createRunLaneInstallerReconcile(new AbortController().signal, {
      runId: "run-1", client: {} as Client, binding: codexBinding("api_key"), registerToken: noToken,
    }, () => 0);
    installer.promise = new Promise(() => undefined);
    const { safety } = virtualSafety(t, 94, { armDeadline }, installer.reconcile);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.deepEqual(live.cuts, [{ bound: 100 }]);
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    t.mock.timers.tick(99);
    timer.fire!();
    await checked;
  });

  it("an install wait the lifecycle abort ended after the clock passed the deadline gives the wall no cut", async t => {
    const { armDeadline } = handFiredTimer();
    const lifecycle = new AbortController();
    const installer = createRunLaneInstallerReconcile(lifecycle.signal, {
      runId: "run-1", client: {} as Client, binding: codexBinding("api_key"), registerToken: noToken,
    }, () => 0);
    installer.promise = new Promise(() => undefined);
    const { safety } = virtualSafety(t, 95, { armDeadline }, installer.reconcile);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.equal(error.wallCut, undefined, "an authority abort is not the wall's, whatever the clock reads");
      assert.equal(live.cuts.length, 0, "no bound was recorded as failing the step");
      return true;
    });
    await settle();
    t.mock.timers.tick(150);
    lifecycle.abort();
    await checked;
  });

  it("an install wait that ran out of its own time carries the cut of the bound it ran on", async t => {
    const { armDeadline } = handFiredTimer();
    const installer = createRunLaneInstallerReconcile(new AbortController().signal, {
      runId: "run-1", client: {} as Client, binding: codexBinding("api_key"), registerToken: noToken,
    }, () => Date.now());
    installer.promise = new Promise(() => undefined);
    const { safety } = virtualSafety(t, 96, { armDeadline }, installer.reconcile);
    const live = liveDeadline(100);
    const done = safety.withBoundary(request(live.view), async () => assert.fail("must not run"));
    const checked = assert.rejects(done, (error: unknown) => {
      assert.ok(error instanceof CodexBoundaryError);
      assert.equal(error.stage, "reconcile");
      assert.deepEqual(live.cuts, [{ bound: 100 }]);
      assert.equal(error.wallCut, live.cuts[0]);
      return true;
    });
    await settle();
    t.mock.timers.tick(100);
    await checked;
  });
});
