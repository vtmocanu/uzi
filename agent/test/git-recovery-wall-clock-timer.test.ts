import test from "node:test";
import assert from "node:assert/strict";
import { GitCache, RecoveryDeadlineExhaustedError } from "../src/git.js";
import { nullLogger } from "./helpers.js";

// #5130: withRecoveryOperation's wall-clock-honouring deadline timer. The libuv timer runs on a monotonic ms clock
// and can fire while Date.now() still reads deadline-1; an opted-in top-level operation re-arms (within a fixed
// monotonic budget past its original due time) instead of aborting before Date.now() reaches the deadline.

const cache = () => new GitCache("/unused-wall-clock-timer-test", nullLogger());
const W = 1_000_000, M = 5_000;

type Timer = { callback: () => void; delay: unknown };

/** Fake Date.now, performance.now, setTimeout and clearTimeout; a timer is a plain record the test fires by hand. */
function clocks(t: any) {
  const state = { wall: W, mono: M };
  const timers: Timer[] = [];
  const cleared: unknown[] = [];
  t.mock.method(Date, "now", () => state.wall);
  t.mock.method(performance, "now", () => state.mono);
  const realSet = globalThis.setTimeout, realClear = globalThis.clearTimeout;
  // Only the deadline timers armed by src/git.ts are faked; the runner's own timers stay real.
  t.mock.method(globalThis, "setTimeout", (callback: () => void, delay?: number, ...rest: unknown[]) => {
    if (!/src[\\/]git\.ts/.test(new Error().stack ?? "")) return (realSet as any)(callback, delay, ...rest);
    const timer: Timer = { callback, delay }; timers.push(timer); return timer;
  });
  t.mock.method(globalThis, "clearTimeout", (handle: any) => {
    if (timers.includes(handle)) cleared.push(handle); else (realClear as any)(handle);
  });
  /** Runs the timer's callback with both clocks pinned. */
  const fire = (timer: Timer, wall: number, mono: number) => { state.wall = wall; state.mono = mono; timer.callback(); };
  const timer = (index: number): Timer => { const found = timers[index]; assert.ok(found, "timer #" + index + " was armed"); return found; };
  return { state, timers, cleared, fire, timer };
}

/** Opens an operation whose action stays pending until `settle`; returns its combined signal. */
function open(cacheInstance: GitCache, deadline: number, opts?: { wallClockDeadline?: boolean }) {
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  let signal!: AbortSignal;
  const done = cacheInstance.withRecoveryOperation(new AbortController().signal, deadline, async s => {
    signal = s;
    // Like a lock wait: rejects with the signal's reason once it aborts.
    await Promise.race([gate, new Promise<never>((_, reject) => s.addEventListener("abort", () => reject(s.reason), { once: true }))]);
  }, undefined, opts);
  return { get signal() { return signal; }, settle: async () => { release(); await done; }, done };
}

const D = W + 100;
const monoDue = M + 100;

test("an opted-in timer one wall millisecond short re-arms for 1 ms and does not abort", async t => {
  const c = clocks(t);
  const op = open(cache(), D, { wallClockDeadline: true });
  assert.equal(c.timer(0).delay, 100);
  c.fire(c.timer(0), D - 1, monoDue);
  assert.equal(op.signal.aborted, false);
  assert.equal(c.timers.length, 2);
  assert.equal(c.timer(1).delay, 1);
  await op.settle();
});

test("a timer without the opt-in aborts at once at deadline-1 (today's behaviour)", async t => {
  const c = clocks(t);
  const op = open(cache(), D);
  c.fire(c.timer(0), D - 1, monoDue);
  assert.equal(op.signal.aborted, true);
  assert.ok(op.signal.reason instanceof RecoveryDeadlineExhaustedError);
  assert.equal(c.timers.length, 1);
  await assert.rejects(op.done, /recovery deadline/);
});

test("a re-armed timer that finds the wall clock at the deadline aborts with the deadline error", async t => {
  const c = clocks(t);
  const op = open(cache(), D, { wallClockDeadline: true });
  c.fire(c.timer(0), D - 1, monoDue);
  c.fire(c.timer(1), D, monoDue + 1);
  assert.equal(op.signal.aborted, true);
  assert.ok(op.signal.reason instanceof RecoveryDeadlineExhaustedError);
  await assert.rejects(op.done, /recovery deadline/);
});

for (const [offset, expected, label] of [
  [45, 5, "monoDue+45 with the wall stepped back 10 s"],
  [45.5, 4, "monoDue+45.5 with the wall stepped back 10 s (whole-ms floor)"],
  [48.5, 1, "monoDue+48.5 with the wall short"],
  [-1, 10, "monoDue-1 (the 1 ms qualification slack)"],
] as const) {
  test("budgeted re-arm delay: " + label, async t => {
    const c = clocks(t);
    const op = open(cache(), D, { wallClockDeadline: true });
    const wall = offset === 45 || offset === 45.5 ? W - 10_000 : offset === -1 ? D - 10 : D - 50;
    c.fire(c.timer(0), wall, monoDue + offset);
    assert.equal(op.signal.aborted, false);
    assert.equal(c.timers.length, 2);
    assert.equal(c.timer(1).delay, expected);
    await op.settle();
  });
}

for (const [offset, label] of [[49.5, "monoDue+49.5 leaves under 1 ms of budget"], [50, "monoDue+50 leaves none"],
  [-2, "monoDue-2 is not yet due on the monotonic clock"]] as const) {
  test("immediate abort: " + label, async t => {
    const c = clocks(t);
    const op = open(cache(), D, { wallClockDeadline: true });
    c.fire(c.timer(0), D - 50, monoDue + offset);
    assert.equal(op.signal.aborted, true);
    assert.ok(op.signal.reason instanceof RecoveryDeadlineExhaustedError);
    assert.equal(c.timers.length, 1, "no re-arm");
    await assert.rejects(op.done, /recovery deadline/);
  });
}

test("a fractional deadline half a millisecond ahead re-arms for a whole millisecond", async t => {
  const c = clocks(t);
  const op = open(cache(), W + 0.5, { wallClockDeadline: true });
  assert.equal(c.timer(0).delay, 0.5);
  c.fire(c.timer(0), W, M + 0.5);
  assert.equal(op.signal.aborted, false);
  assert.equal(c.timer(1).delay, 1);
  c.state.wall = W - 5; // the post-action interruption check floors the remaining time, so settle with room to spare
  await op.settle();
});

test("monoDue is fixed at the first arm: 1 ms re-arms end at the budget, never extend it", async t => {
  const c = clocks(t);
  const op = open(cache(), D, { wallClockDeadline: true });
  let fired = 0;
  for (let k = 0; k <= 60 && !op.signal.aborted; k++) {
    // The wall clock is stepped back so it stays one millisecond short each time.
    c.fire(c.timer(c.timers.length - 1), D - 1, monoDue + k);
    fired++;
  }
  assert.equal(op.signal.aborted, true);
  assert.equal(fired, 51, "re-armed through monoDue+49, aborted at monoDue+50");
  assert.equal(c.timers.length, 51, "the original arm plus fifty re-arms");
  assert.ok(c.timers.slice(1).every(timer => timer.delay === 1));
  await assert.rejects(op.done, /recovery deadline/);
});

test("the opt-in is ignored under a parent operation: the nested timer aborts on its first early callback", async t => {
  const c = clocks(t);
  const git = cache();
  let nested!: ReturnType<typeof open>;
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  const outer = git.withRecoveryOperation(new AbortController().signal, D + 1000, async () => {
    nested = open(git, D, { wallClockDeadline: true });
    await gate;
  });
  assert.equal(c.timer(1).delay, 100);
  c.fire(c.timer(1), D - 1, monoDue);
  assert.equal(nested.signal.aborted, true);
  assert.equal(c.timers.length, 2, "no re-arm");
  await assert.rejects(nested.done, /recovery deadline/);
  release();
  await outer;
});

test("a nested operation with the same clamped deadline re-arms; a shorter nested deadline does not", async t => {
  const c = clocks(t);
  const git = cache();
  let same!: ReturnType<typeof open>, shorter!: ReturnType<typeof open>;
  let release!: () => void;
  const gate = new Promise<void>(resolve => { release = resolve; });
  const outer = git.withRecoveryOperation(new AbortController().signal, D, async () => {
    // The requested deadline is later than the parent's, so it clamps to the parent's and stays wall-clock-honouring.
    same = open(git, D + 500);
    shorter = open(git, D - 50);
    await gate;
  }, undefined, { wallClockDeadline: true });
  const outerTimer = c.timer(0), sameTimer = c.timer(1), shorterTimer = c.timer(2);
  assert.equal(sameTimer.delay, 100, "clamped to the parent's deadline");
  c.fire(sameTimer, D - 1, monoDue);
  assert.equal(same.signal.aborted, false);
  assert.equal(c.timers.length, 4);
  assert.equal(c.timer(3).delay, 1);
  c.fire(shorterTimer, D - 51, M + 50);
  assert.equal(shorter.signal.aborted, true, "a shorter deadline is not covered by the parent's guarantee");
  assert.equal(c.timers.length, 4, "no re-arm for it");
  assert.equal(outerTimer.delay, 100);
  await assert.rejects(shorter.done, /recovery deadline/);
  await same.settle();
  release();
  await outer;
});

test("settling after a re-arm clears the re-armed handle", async t => {
  const c = clocks(t);
  const op = open(cache(), D, { wallClockDeadline: true });
  c.fire(c.timer(0), D - 1, monoDue);
  await op.settle();
  assert.deepEqual(c.cleared, [c.timer(1)], "only the latest handle is cleared");
});
