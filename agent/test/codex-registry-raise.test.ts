// Issue #5142 (D10.6): the registry's quiesce wait follows a raised boundary deadline. Accepted work (a launch
// reservation, here) that settles after the old deadline but before the raised one must still end the wait clean; the
// subscription lives exactly as long as the wait. Virtual time: setTimeout and Date are mocked, nothing sleeps.
import assert from "node:assert/strict";
import { describe, it, type TestContext } from "node:test";
import {
  ExecutionRegistry, newLocalExecutionEpoch, type QuiesceDeadlineRaise, type RegistryQuiescence,
} from "../src/codex/registry.js";

const settle = () => new Promise<void>(resolve => setImmediate(resolve));

/** A raisable view with the registry's two seams: the live remaining time and the raises. */
function raiseView(now: () => number, initial: number) {
  let deadline = initial;
  const listeners = new Set<(deadlineAt: number) => void>();
  const view: QuiesceDeadlineRaise = {
    subscribe: listener => { listeners.add(listener); return () => { listeners.delete(listener); }; },
    remainingMs: () => Math.max(0, deadline - now()),
  };
  return {
    view,
    listeners: () => listeners.size,
    raise(to: number) { deadline = to; for (const listener of listeners) listener(to); },
  };
}

function reserved(registry: ExecutionRegistry) {
  const result = registry.reserveLaunch("provider");
  assert.equal(result.kind, "reserved");
  return result.kind === "reserved" ? result.reservation : assert.fail("not reserved");
}

describe("ExecutionRegistry.quiesceChildren follows a raised deadline", () => {
  it("work that settles after the old deadline but before the raised one ends the wait quiescent", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(51));
    const reservation = reserved(registry);
    const raise = raiseView(Date.now, 60);
    const waiting = registry.quiesceChildren(60, raise.view);
    await settle();
    assert.equal(raise.listeners(), 1, "the wait follows the deadline");
    t.mock.timers.tick(30);
    raise.raise(500);
    t.mock.timers.tick(150);
    await settle();
    registry.cancelReservation(reservation);
    const result = await waiting;
    assert.equal(result.kind, "quiescent", "the old deadline passed without ending the wait");
    assert.equal(raise.listeners(), 0, "the subscription ends with the wait");
    assert.equal(registry.isPoisoned(), false);
  });

  it("without a raise the same wait ends incomplete at the old deadline and poisons", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(52));
    reserved(registry);
    const raise = raiseView(Date.now, 60);
    const waiting = registry.quiesceChildren(60, raise.view);
    await settle();
    t.mock.timers.tick(60);
    const result = await waiting;
    assert.equal(result.kind, "incomplete");
    assert.equal(registry.isPoisoned(), true);
    assert.equal(raise.listeners(), 0, "a timed-out wait leaves nothing subscribed");
  });

  it("a raise that still ends before the work settles times out at the raised deadline", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(53));
    reserved(registry);
    const raise = raiseView(Date.now, 60);
    const waiting = registry.quiesceChildren(60, raise.view);
    await settle();
    raise.raise(200);
    t.mock.timers.tick(199);
    await settle();
    let settled = false;
    void waiting.then(() => { settled = true; });
    await settle();
    assert.equal(settled, false, "one millisecond before the raised deadline the wait is still open");
    t.mock.timers.tick(1);
    assert.equal((await waiting).kind, "incomplete");
  });

  it("a raise after the wait resolved reaches nobody: the next boundary's wait keeps its own deadline", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(54));
    const reservation = reserved(registry);
    const raise = raiseView(Date.now, 60);
    const waiting = registry.quiesceChildren(60, raise.view);
    await settle();
    registry.cancelReservation(reservation);
    assert.equal((await waiting).kind, "quiescent");
    assert.equal(raise.listeners(), 0);
    raise.raise(900);
    t.mock.timers.tick(1000);
    assert.equal(registry.isPoisoned(), false, "no stray timer from the finished wait fired");
  });

  it("a settled wait never arms a timer at all, with or without a raise", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(55));
    const raise = raiseView(Date.now, 60);
    assert.equal((await registry.quiesceChildren(60, raise.view)).kind, "quiescent");
    assert.equal(raise.listeners(), 0, "nothing was waiting, so nothing subscribed");
  });
});

// A caller whose deadline can be raised cuts a quiesce only when the deadline is what ended it. An incomplete result says
// so with `deadlineExpired`, set only where the wait ran out on its own timer (or was handed no time), never for a
// disposed registry, a poisoned epoch, or a re-quiesce of a closed one.
const expiredMarker = (result: RegistryQuiescence): true | undefined => {
  assert.equal(result.kind, "incomplete");
  return result.kind === "incomplete" ? result.deadlineExpired : undefined;
};

describe("ExecutionRegistry.quiesceChildren marks an incomplete result its deadline ended", () => {
  it("work still unsettled when the wait's own timer fires carries the marker", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(56));
    reserved(registry);
    const waiting = registry.quiesceChildren(60);
    await settle();
    t.mock.timers.tick(60);
    const result = await waiting;
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), true);
  });

  it("the same holds after a raise re-armed the wait: the raised deadline's timer ends it with the marker", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(57));
    reserved(registry);
    const raise = raiseView(Date.now, 60);
    const waiting = registry.quiesceChildren(60, raise.view);
    await settle();
    t.mock.timers.tick(30);
    raise.raise(200);
    t.mock.timers.tick(169);
    await settle();
    t.mock.timers.tick(1);
    const result = await waiting;
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), true);
  });

  it("a wait handed no time with work unsettled carries the marker: there was no budget to wait in", async () => {
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(58));
    reserved(registry);
    const result = await registry.quiesceChildren(0);
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), true);
  });

  it("an epoch poisoned during the wait carries none, however close the deadline is", async (t: TestContext) => {
    t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: 0 });
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(59));
    reserved(registry);
    const waiting = registry.quiesceChildren(60);
    await settle();
    t.mock.timers.tick(59);
    registry.poison({ category: "protocol", message: "a fault during the wait" });
    const result = await waiting;
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), undefined);
  });

  it("an epoch poisoned before the wait began carries none", async () => {
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(60));
    reserved(registry);
    registry.poison({ category: "protocol", message: "a fault before the wait" });
    const result = await registry.quiesceChildren(0);
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), undefined);
  });

  it("a disposed registry carries none", async () => {
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(61));
    assert.equal((await registry.quiesceChildren(10)).kind, "quiescent");
    assert.equal((await registry.reapProcesses(10, registry.epoch())).kind, "observed_empty");
    assert.equal((await registry.disposeTools(10)).kind, "disposed");
    assert.equal(registry.state(), "disposed");
    const result = await registry.quiesceChildren(0);
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), undefined);
  });

  it("a re-quiesce of a closed registry whose boundary action never settled carries none", async () => {
    const registry = new ExecutionRegistry(newLocalExecutionEpoch(62));
    assert.equal((await registry.quiesceChildren(10)).kind, "quiescent");
    assert.equal(registry.reserveLaunch("boundary_action").kind, "reserved");
    const result = await registry.quiesceChildren(0);
    assert.equal(result.kind, "incomplete");
    assert.equal(expiredMarker(result), undefined);
  });
});
