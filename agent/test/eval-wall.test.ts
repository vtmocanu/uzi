// Issue #5142: the extendable eval wall (EvalWall), its poller, and the client routes it talks through.
// Every clock here is injected: nothing sleeps, and no test waits on the 3 s production poll interval.
import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { RequestError, WorkerClient } from "../src/client.js";
import { EvalTrialError } from "../src/eval-trial.js";
import { validateEvalOutputGuard, withEvalOutputGuard } from "../src/eval-output-guard.js";
import type { EvalGradeClaim } from "../src/eval-grade-contract.js";
import {
  EVAL_WALL_EXTEND_FEATURE, EvalWall, EvalWallPoller, parseWallDeadline,
  type EvalWallTimers, type EvalWallTransport,
} from "../src/eval-wall.js";
import { nullLogger } from "./helpers.js";

const T0 = Date.UTC(2030, 0, 1, 0, 0, 0);
/** A deadline whose sub-millisecond digits Date.parse drops: the byte-exact echo tests hang on this string. */
const EXACT = "2030-01-01T00:00:05.123456Z";
const EXACT_MS = Date.UTC(2030, 0, 1, 0, 0, 5, 123);

/** A scheduler the test advances by hand. `now` and the timers share one clock. */
function fakeClock(start = T0) {
  let now = start;
  let next = 1;
  const pending = new Map<number, { at: number; callback: () => void }>();
  const timers: EvalWallTimers = {
    set(callback, ms) {
      const id = next++;
      pending.set(id, { at: now + ms, callback });
      return id;
    },
    clear(handle) { pending.delete(handle as number); },
  };
  return {
    timers, now: () => now, pending: () => pending.size,
    /** Moves the clock to `to`, running every timer that falls due on the way in order. */
    advanceTo(to: number) {
      for (;;) {
        const due = [...pending.entries()].filter(([, timer]) => timer.at <= to).sort((a, b) => a[1].at - b[1].at)[0];
        if (!due) break;
        pending.delete(due[0]);
        now = Math.max(now, due[1].at);
        due[1].callback();
      }
      now = to;
    },
  };
}

function wallAt(ms: number, text: string, extendable: boolean, clock = fakeClock()) {
  const wall = new EvalWall(parseWallDeadline(text) ?? assert.fail("fixture deadline must parse"),
    { extendable, timers: clock.timers, now: clock.now });
  assert.equal(wall.deadline, ms);
  return { wall, clock };
}

const iso = (ms: number) => new Date(ms).toISOString();

/** setTimeout's largest delay: no wall is ever armed further out than this in one go. */
const HORIZON = 2_147_483_647;

describe("EvalWall", () => {
  test("keeps the claim's deadline string verbatim and fires at it, latching that exact string", () => {
    const { wall, clock } = wallAt(EXACT_MS, EXACT, true);
    assert.equal(wall.deadlineString, EXACT);
    assert.equal(wall.ackable.text, EXACT);
    assert.equal(wall.stopDeadlineString, undefined);
    clock.advanceTo(EXACT_MS - 1);
    assert.equal(wall.expirySignal().aborted, false);
    clock.advanceTo(EXACT_MS);
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.expirySignal().reason, wall.error);
    assert.ok(wall.error instanceof EvalTrialError);
    assert.equal(wall.error.message, "wall_exceeded");
    assert.equal(wall.stopDeadlineString, EXACT);
  });

  test("an applied extension re-arms the one timer, and the stop names the extended string", () => {
    const { wall, clock } = wallAt(EXACT_MS, EXACT, true);
    const later = iso(EXACT_MS + 60_000);
    assert.equal(wall.extend(EXACT_MS + 60_000, later), "applied");
    assert.equal(clock.pending(), 1, "re-arming replaces the timer instead of adding a second one");
    clock.advanceTo(EXACT_MS + 59_999);
    assert.equal(wall.expirySignal().aborted, false, "the old deadline passed without stopping the wall");
    clock.advanceTo(EXACT_MS + 60_000);
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.stopDeadlineString, later);
    assert.equal(wall.deadlineString, later);
  });

  test("orders deadlines inside one millisecond and echoes the string byte for byte", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    const sameMsLater = "2030-01-01T00:00:05.123457Z";
    assert.equal(Date.parse(sameMsLater), EXACT_MS, "Date.parse cannot tell these apart");
    assert.equal(wall.extend(EXACT_MS, "2030-01-01T00:00:05.123456Z"), "refused", "the same instant is not later");
    assert.equal(wall.extend(EXACT_MS, "2030-01-01T00:00:05.123455Z"), "refused", "an earlier instant in the same millisecond");
    assert.equal(wall.extend(EXACT_MS, sameMsLater), "applied");
    assert.equal(wall.deadlineString, sameMsLater);
    assert.notEqual(wall.deadlineString, new Date(EXACT_MS).toISOString());
  });

  test("refuses every extension that cannot move the wall", () => {
    const later = (ms: number) => [EXACT_MS + ms, iso(EXACT_MS + ms)] as const;
    const refused = (label: string, wall: EvalWall, ms: number, text: string) => {
      assert.equal(wall.extend(ms, text), "refused", label);
      assert.equal(wall.deadlineString, EXACT, `${label}: nothing changed`);
      assert.equal(wall.deadline, EXACT_MS, `${label}: nothing changed`);
    };
    refused("not extendable", wallAt(EXACT_MS, EXACT, false).wall, ...later(1000));
    refused("earlier", wallAt(EXACT_MS, EXACT, true).wall, ...later(-1000));
    refused("not a number", wallAt(EXACT_MS, EXACT, true).wall, Number.NaN, "later");
    const sealed = wallAt(EXACT_MS, EXACT, true).wall;
    sealed.seal();
    refused("sealed", sealed, ...later(1000));
    const fired = wallAt(EXACT_MS, EXACT, true);
    fired.clock.advanceTo(EXACT_MS);
    refused("fired", fired.wall, ...later(1000));
  });

  test("an extension is refused, and the stop latched, once the clock has reached the deadline even though no timer ran", () => {
    // Event-loop lag: the deadline passed, the wall's timer callback has not been scheduled yet. Timers here never fire.
    let nowMs = EXACT_MS - 1;
    const never: EvalWallTimers = { set: () => 0, clear: () => {} };
    const lagging = () => new EvalWall(parseWallDeadline(EXACT)!, { extendable: true, timers: never, now: () => nowMs });
    const later = iso(EXACT_MS + 60_000);

    assert.equal(lagging().extend(EXACT_MS + 60_000, later), "applied", "control: one millisecond before the deadline it is applied");

    const wall = lagging();
    nowMs = EXACT_MS;
    assert.equal(wall.stopDeadlineString, undefined);
    assert.equal(wall.extend(EXACT_MS + 60_000, later), "refused");
    assert.equal(wall.deadlineString, EXACT, "the armed deadline did not move");
    assert.equal(wall.stopDeadlineString, EXACT, "the refusal latched the stop at the deadline that passed");
    assert.equal(wall.latchSite, "expired");
    assert.equal(wall.expirySignal().aborted, false, "only the timer or fire() aborts; the clock decided");
    assert.equal(wall.extensionSeen, true);
    assert.equal(wall.ackable.text, EXACT);
    nowMs = EXACT_MS - 1;
    assert.equal(wall.extend(EXACT_MS + 120_000, iso(EXACT_MS + 120_000)), "refused", "latched for good");
  });

  test("an extension more than the timer horizon ahead is refused, at the horizon it is applied", () => {
    const { wall, clock } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const refusedAt = (ahead: number) => {
      assert.equal(wall.extend(T0 + ahead, iso(T0 + ahead)), "refused", `${ahead} ms ahead`);
      assert.equal(wall.deadline, T0 + 1000, "nothing changed");
      assert.equal(clock.pending(), 1, "no second timer was armed");
    };
    // The tail below the 1 s chunk slack is where an over-horizon wall would fire early: 500 ms is inside it.
    refusedAt(HORIZON + 500);
    refusedAt(HORIZON + 1);
    assert.equal(wall.stopDeadlineString, undefined, "a refused horizon is not a stop");
    assert.equal(wall.extend(T0 + HORIZON, iso(T0 + HORIZON)), "applied", "exactly the horizon ahead is allowed");
    clock.advanceTo(T0 + HORIZON - 1);
    assert.equal(wall.expirySignal().aborted, false);
    clock.advanceTo(T0 + HORIZON);
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.stopDeadlineString, iso(T0 + HORIZON));
  });

  test("a synchronous expired() that returns true latches the stop string, and a later delivery is refused", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    assert.equal(wall.expired(EXACT_MS - 1), false);
    assert.equal(wall.stopDeadlineString, undefined, "an unexpired check latches nothing");
    assert.equal(wall.expired(EXACT_MS), true);
    assert.equal(wall.stopDeadlineString, EXACT);
    assert.equal(wall.extend(EXACT_MS + 1000, iso(EXACT_MS + 1000)), "refused", "the stop was decided before this arrived");
    assert.equal(wall.stopDeadlineString, EXACT);
    assert.equal(wall.expirySignal().aborted, false, "expired() decides a stop; only the timer or fire() aborts");
    wall.fire("test");
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.stopDeadlineString, EXACT);
  });

  test("latch() fixes the stop before an await and the first latch wins", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    assert.equal(wall.latch("dispatch"), EXACT);
    assert.equal(wall.latchSite, "dispatch");
    assert.equal(wall.extend(EXACT_MS + 1000, iso(EXACT_MS + 1000)), "refused");
    assert.equal(wall.latch("report"), EXACT);
    assert.equal(wall.latchSite, "dispatch");
  });

  test("a sealed wall still stops at its deadline and names it", () => {
    const { wall, clock } = wallAt(EXACT_MS, EXACT, true);
    wall.seal();
    clock.advanceTo(EXACT_MS);
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.stopDeadlineString, EXACT);
  });

  test("ackable follows the armed deadline unless a holder keeps it back until sync() confirms it", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    const first = iso(EXACT_MS + 1000);
    const second = iso(EXACT_MS + 2000);
    assert.equal(wall.extend(EXACT_MS + 1000, first), "applied");
    assert.equal(wall.ackable.text, first, "no holder: acknowledged at once");
    const release = wall.hold();
    assert.equal(wall.extend(EXACT_MS + 2000, second), "applied");
    assert.equal(wall.deadlineString, second);
    assert.equal(wall.ackable.text, first, "held back: armed but not yet honoured everywhere");
    wall.sync(EXACT_MS + 1500);
    assert.equal(wall.ackable.text, first, "sync below the newest pair does not claim it");
    wall.sync(EXACT_MS + 2000);
    assert.equal(wall.ackable.text, second);
    release();
    release();
    assert.equal(wall.extend(EXACT_MS + 3000, iso(EXACT_MS + 3000)), "applied");
    assert.equal(wall.ackable.text, iso(EXACT_MS + 3000), "released: automatic again");
  });

  test("after a stop the ackable deadline is the armed one the stop names", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    const release = wall.hold();
    const later = iso(EXACT_MS + 1000);
    wall.extend(EXACT_MS + 1000, later);
    release();
    assert.equal(wall.ackable.text, EXACT);
    wall.latch("test");
    assert.equal(wall.ackable.text, later);
    assert.equal(wall.stopDeadlineString, later);
  });

  test("notifies subscribers of each applied pair, and a throwing subscriber cannot veto the move", () => {
    const { wall } = wallAt(EXACT_MS, EXACT, true);
    const seen: string[] = [];
    wall.subscribe(() => { throw new Error("listener failure"); });
    const off = wall.subscribe(pair => seen.push(pair.text));
    assert.equal(wall.extend(EXACT_MS + 1000, iso(EXACT_MS + 1000)), "applied");
    off();
    assert.equal(wall.extend(EXACT_MS + 2000, iso(EXACT_MS + 2000)), "applied");
    assert.equal(wall.extend(EXACT_MS, EXACT), "refused");
    assert.deepEqual(seen, [iso(EXACT_MS + 1000)]);
  });

  test("a claim deadline beyond the 32-bit timer horizon is armed in chunks and fires only at the deadline, tail included", () => {
    for (const beyond of [5_000, 500, 1]) {
      const far = T0 + HORIZON + beyond;
      const { wall, clock } = wallAt(far, iso(far), true);
      clock.advanceTo(T0 + HORIZON);
      assert.equal(wall.expirySignal().aborted, false, `a chunk boundary is not an expiry (${beyond} ms beyond)`);
      assert.equal(clock.pending(), 1);
      clock.advanceTo(far - 1);
      assert.equal(wall.expirySignal().aborted, false, `still armed one millisecond early (${beyond} ms beyond)`);
      clock.advanceTo(far);
      assert.equal(wall.expirySignal().aborted, true);
      assert.equal(wall.stopDeadlineString, iso(far));
    }
  });

  test("dispose() stops the timer without stopping the wall", () => {
    const { wall, clock } = wallAt(EXACT_MS, EXACT, true);
    wall.dispose();
    assert.equal(clock.pending(), 0);
    clock.advanceTo(EXACT_MS + 1000);
    assert.equal(wall.expirySignal().aborted, false);
    assert.equal(wall.stopDeadlineString, undefined);
  });
});

describe("parseWallDeadline", () => {
  test("keeps the text and parses only instants", () => {
    assert.deepEqual(parseWallDeadline(EXACT), { ms: EXACT_MS, text: EXACT, subMs: 456_000 });
    assert.equal(parseWallDeadline("2030-01-01T00:00:05Z")?.subMs, 0);
    assert.equal(parseWallDeadline("2030-01-01T00:00:05.5Z")?.subMs, 0);
    assert.equal(parseWallDeadline("soon"), undefined);
  });
});

/** A transport the test scripts; `polls` and `acks` record exactly what the poller sent. */
function scriptedTransport(initial: { deadlineAt: string; ackRequested: boolean } | undefined) {
  const state = {
    supported: true,
    reply: initial as { deadlineAt: string; ackRequested: boolean } | undefined,
    pollGate: undefined as Promise<void> | undefined,
    /** A read that never answers by itself and ends only when its own signal aborts, as a real request does. */
    pollHangsUntilAborted: false,
    ackError: undefined as Error | undefined,
    pollError: undefined as Error | undefined,
    polls: [] as AbortSignal[],
    acks: [] as Array<{ armedDeadlineAt: string; refusedDeadlineAt?: string }>,
    ackSignals: [] as AbortSignal[],
    ackOutcome: "acked" as "acked" | "stale",
  };
  const transport: EvalWallTransport = {
    supported: () => state.supported,
    async poll(signal) {
      state.polls.push(signal);
      if (state.pollGate) await state.pollGate;
      if (state.pollHangsUntilAborted) {
        await new Promise<never>((_resolve, reject) => {
          if (signal.aborted) reject(signal.reason);
          else signal.addEventListener("abort", () => reject(signal.reason), { once: true });
        });
      }
      if (state.pollError) throw state.pollError;
      return state.reply;
    },
    async ack(request, signal) {
      if (state.ackError) throw state.ackError;
      state.acks.push({ ...request });
      state.ackSignals.push(signal);
      return state.ackOutcome;
    },
  };
  return { state, transport };
}

describe("EvalWallPoller", () => {
  const poller = (wall: EvalWall, transport: EvalWallTransport, warn?: (message: string, fields: Record<string, unknown>) => void) =>
    new EvalWallPoller(wall, transport, { intervalMs: 1_000_000, ...(warn ? { warn } : {}) });

  test("arms a delivered deadline and acknowledges it with the API's exact string", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    await poller(wall, transport).tick();
    assert.equal(wall.deadlineString, EXACT);
    assert.equal(wall.deadline, EXACT_MS);
    assert.deepEqual(state.acks, [{ armedDeadlineAt: EXACT }], "no refused key on an applied delivery");
    assert.ok(!("refusedDeadlineAt" in state.acks[0]!));
  });

  test("a claim that is not extendable refuses the delivery, acknowledging its own deadline and the refused one", async () => {
    const own = iso(T0 + 1000);
    const { wall } = wallAt(T0 + 1000, own, false);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    await poller(wall, transport).tick();
    assert.equal(wall.deadlineString, own);
    assert.deepEqual(state.acks, [{ armedDeadlineAt: own, refusedDeadlineAt: EXACT }]);
  });

  test("a delivery after expired() returned true is refused against the latched deadline", async () => {
    const own = iso(T0 + 1000);
    const { wall } = wallAt(T0 + 1000, own, true);
    assert.equal(wall.expired(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    await poller(wall, transport).tick();
    assert.equal(wall.deadlineString, own);
    assert.equal(wall.stopDeadlineString, own);
    assert.deepEqual(state.acks, [{ armedDeadlineAt: own, refusedDeadlineAt: EXACT }]);
  });

  test("a delivery that lands after the stop is latched, before the report is sent, leaves the stop string alone", async () => {
    const own = iso(T0 + 1000);
    const { wall } = wallAt(T0 + 1000, own, true);
    const { state, transport } = scriptedTransport(undefined);
    const pollerUnderTest = poller(wall, transport);
    const stop = wall.latch("dispatch");
    let release!: () => void;
    state.pollGate = new Promise<void>(resolve => { release = resolve; });
    state.reply = { deadlineAt: EXACT, ackRequested: true };
    const pass = pollerUnderTest.tick();
    release();
    await pass;
    assert.equal(wall.stopDeadlineString, stop);
    assert.equal(wall.deadlineString, own);
    assert.deepEqual(state.acks, [{ armedDeadlineAt: own, refusedDeadlineAt: EXACT }]);
  });

  test("a held deadline is acknowledged only up to what is ackable, without a refusal", async () => {
    const own = iso(T0 + 1000);
    const { wall } = wallAt(T0 + 1000, own, true);
    wall.hold();
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    await poller(wall, transport).tick();
    assert.equal(wall.deadlineString, EXACT, "armed");
    assert.deepEqual(state.acks, [{ armedDeadlineAt: own }], "but only the confirmed deadline is claimed");
  });

  test("answers an acknowledgement request for a deadline it already armed, once", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    const under = poller(wall, transport);
    await under.tick();
    await under.tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: EXACT }], "the same recorded answer is not repeated every tick");
  });

  test("retries a failed acknowledgement on the next tick and logs the failure once", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    const warnings: string[] = [];
    const under = poller(wall, transport, (message, fields) => warnings.push(`${message} ${String(fields.error)}`));
    state.ackError = new Error("503 unavailable");
    await under.tick();
    await under.tick();
    assert.equal(warnings.length, 1, "one line per distinct failure");
    assert.deepEqual(state.acks, []);
    state.ackError = undefined;
    await under.tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: EXACT }]);
  });

  test("does not acknowledge when the api asks for nothing, and does not arm a deadline that is not later", async () => {
    const own = iso(T0 + 1000);
    const { wall } = wallAt(T0 + 1000, own, true);
    const { state, transport } = scriptedTransport({ deadlineAt: iso(T0 + 500), ackRequested: false });
    await poller(wall, transport).tick();
    assert.equal(wall.deadlineString, own);
    assert.deepEqual(state.acks, []);
    state.reply = { deadlineAt: "garbage", ackRequested: true };
    await poller(wall, transport).tick();
    assert.deepEqual(state.acks, [], "an unparseable deadline is never acknowledged");
  });

  test("a later delivery, applied or refused, is answered whether or not the api asked for an acknowledgement", async () => {
    const own = iso(T0 + 1000);
    const applied = wallAt(T0 + 1000, own, true).wall;
    const appliedWire = scriptedTransport({ deadlineAt: EXACT, ackRequested: false });
    await poller(applied, appliedWire.transport).tick();
    assert.equal(applied.deadlineString, EXACT);
    assert.deepEqual(appliedWire.state.acks, [{ armedDeadlineAt: EXACT }]);

    const refused = wallAt(T0 + 1000, own, false).wall;
    const refusedWire = scriptedTransport({ deadlineAt: EXACT, ackRequested: false });
    await poller(refused, refusedWire.transport).tick();
    assert.deepEqual(refusedWire.state.acks, [{ armedDeadlineAt: own, refusedDeadlineAt: EXACT }]);

    // A delivery that is not later and was not asked about stays unanswered.
    const equal = wallAt(T0 + 1000, own, true).wall;
    const equalWire = scriptedTransport({ deadlineAt: own, ackRequested: false });
    await poller(equal, equalWire.transport).tick();
    assert.deepEqual(equalWire.state.acks, []);
  });

  test("keeps one request in flight and reads the feature gate on every tick", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: iso(T0 + 1000), ackRequested: false });
    let release!: () => void;
    state.pollGate = new Promise<void>(resolve => { release = resolve; });
    const under = poller(wall, transport);
    const first = under.tick();
    const second = under.tick();
    assert.equal(first, second, "the pass in flight is shared");
    release();
    await first;
    assert.equal(state.polls.length, 1);
    state.pollGate = undefined;
    state.supported = false;
    await under.tick();
    assert.equal(state.polls.length, 1, "without the feature nothing is polled");
    state.supported = true;
    await under.tick();
    assert.equal(state.polls.length, 2);
  });

  test("stop() aborts the request in flight and ends the ticking", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
    let release!: () => void;
    state.pollGate = new Promise<void>(resolve => { release = resolve; });
    const under = poller(wall, transport);
    const pass = under.tick();
    assert.equal(state.polls[0]?.aborted, false);
    under.stop();
    assert.equal(state.polls[0]?.aborted, true);
    release();
    await pass;
    assert.equal(wall.deadlineString, iso(T0 + 1000), "a reply that lands after stop() is dropped");
    assert.deepEqual(state.acks, []);
    await under.tick();
    assert.equal(state.polls.length, 1);
  });

  describe("a sync point", () => {
    /** A held wall whose first delivery was answered at the old deadline. `confirm` is the capture honouring it since. */
    async function answeredHeld(warn?: (message: string, fields: Record<string, unknown>) => void) {
      const own = iso(T0 + 1000);
      const { wall } = wallAt(T0 + 1000, own, true);
      wall.hold();
      const rig = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
      const under = poller(wall, rig.transport, warn);
      await under.tick();
      assert.deepEqual(rig.state.acks, [{ armedDeadlineAt: own }], "answered at the deadline the hold names");
      const confirm = () => {
        wall.sync(EXACT_MS);
        assert.equal(wall.ackable.text, EXACT, "the capture has honoured the delivery");
      };
      return { wall, under, own, confirm, ...rig };
    }

    test("sends the acknowledgement it owes before it reads, and aborts, not abandons, a read that hangs when its budget ends", async () => {
      const warnings: string[] = [];
      const { under, state, confirm } = await answeredHeld((message, fields) => warnings.push(`${message} ${String(fields.error)}`));
      // A regular pass is stuck in its read, and so is every read after it; the capture confirms the delivery meanwhile.
      state.pollHangsUntilAborted = true;
      const regular = under.tick();
      assert.equal(state.polls.length, 2);
      assert.equal(state.polls[1]?.aborted, false);
      confirm();
      const started = Date.now();
      await under.syncNow(80);
      const elapsed = Date.now() - started;
      assert.deepEqual(state.acks.at(-1), { armedDeadlineAt: EXACT }, "the owed acknowledgement went out although no read ever answers");
      assert.equal(state.polls.length, 3, "the regular read, then the sync's own");
      assert.ok(state.polls.slice(1).every(signal => signal.aborted), "every read of the sync point is aborted by the time it returns");
      assert.ok(elapsed >= 60 && elapsed < 1500, `returned at its own budget (${elapsed} ms)`);
      await regular;
      assert.deepEqual(warnings, [], "ending a read is not a failure to report");
    });

    test("cancels a regular pass in flight instead of waiting its read out, so the sync keeps its budget", async () => {
      const { under, state, confirm } = await answeredHeld();
      state.pollHangsUntilAborted = true;
      const regular = under.tick();
      confirm();
      const sync = under.syncNow(60_000);
      assert.equal(state.polls[1]?.aborted, true, "the regular read was cancelled the moment the sync began");
      // The sync's own read answers as soon as it is made.
      state.pollHangsUntilAborted = false;
      state.reply = { deadlineAt: EXACT, ackRequested: false };
      const started = Date.now();
      await sync;
      await regular;
      assert.ok(Date.now() - started < 1500, "the sync ran on its budget, not behind the regular read");
      assert.deepEqual(state.acks.at(-1), { armedDeadlineAt: EXACT });
      assert.equal(state.polls.length, 3);
      assert.equal(state.polls[2]?.aborted, true, "ended with the sync that made it");
    });

    test("one request is in flight at a time: the sync starts no request while the cancelled one is still settling", async () => {
      const { under, state, confirm } = await answeredHeld();
      let finish!: () => void;
      state.pollGate = new Promise<void>(resolve => { finish = resolve; });
      const regular = under.tick();
      confirm();
      const sync = under.syncNow(60_000);
      await new Promise<void>(resolve => setImmediate(resolve));
      assert.equal(state.polls.length, 2, "a transport slow to honour the abort still has the only request open");
      assert.equal(state.acks.length, 1);
      state.pollGate = undefined;
      finish();
      await Promise.all([regular, sync]);
      assert.deepEqual(state.acks.at(-1), { armedDeadlineAt: EXACT });
      assert.equal(state.polls.length, 3);
    });

    test("stop() ends a sync at once and aborts its requests", async () => {
      const { under, state } = await answeredHeld();
      state.pollHangsUntilAborted = true;
      const sync = under.syncNow(60_000);
      assert.equal(state.polls.length, 2);
      assert.equal(state.polls[1]?.aborted, false);
      const started = Date.now();
      under.stop();
      assert.equal(state.polls[1]?.aborted, true);
      await sync;
      assert.ok(Date.now() - started < 1500, "returned without waiting for the budget");
    });

    test("a flush that fails does not stop the read, and is logged once", async () => {
      const warnings: string[] = [];
      const { wall, under, state, confirm } = await answeredHeld((message, fields) => warnings.push(`${message} ${String(fields.error)}`));
      confirm();
      const later = iso(EXACT_MS + 60_000);
      state.reply = { deadlineAt: later, ackRequested: true };
      state.ackError = new Error("503 unavailable");
      await under.syncNow();
      assert.equal(wall.deadlineString, later, "the later deadline was still read and armed");
      assert.equal(warnings.length, 1, `one line for a failure that repeats within the pass: ${JSON.stringify(warnings)}`);
      await under.tick();
      assert.equal(warnings.length, 1, "and not again on the next pass");
    });

    test("an acknowledgement the API answered is not sent again, even when it answered that the claim is stale", async () => {
      for (const outcome of ["acked", "stale"] as const) {
        const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
        const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
        state.ackOutcome = outcome;
        const under = poller(wall, transport);
        await under.tick();
        await under.tick();
        await under.syncNow();
        assert.deepEqual(state.acks, [{ armedDeadlineAt: EXACT }], outcome);
      }
    });

    test("a failed acknowledgement is retried by the next pass before it reads", async () => {
      const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
      const { state, transport } = scriptedTransport({ deadlineAt: EXACT, ackRequested: true });
      const under = poller(wall, transport);
      state.ackError = new Error("503 unavailable");
      await under.tick();
      assert.deepEqual(state.acks, []);
      state.ackError = undefined;
      state.pollError = new Error("api down");
      await under.tick();
      assert.deepEqual(state.acks, [{ armedDeadlineAt: EXACT }], "retried although the read failed");
    });
  });

  test("the interval ticks on its own, unref'd, and stops with stop()", async () => {
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const { state, transport } = scriptedTransport({ deadlineAt: iso(T0 + 1000), ackRequested: false });
    const under = new EvalWallPoller(wall, transport, { intervalMs: 5 });
    under.start();
    under.start();
    await new Promise<void>(resolve => {
      const check = setInterval(() => { if (state.polls.length >= 2) { clearInterval(check); resolve(); } }, 2);
    });
    under.stop();
    const after = state.polls.length;
    await new Promise<void>(resolve => setTimeout(resolve, 30));
    assert.equal(state.polls.length, after);
  });
});

/** A client whose transport answers the eval-wall routes by hand. */
function clientWith(handler: (url: URL, init: RequestInit) => Response | Promise<Response>, features: string[] = [EVAL_WALL_EXTEND_FEATURE, "claim_generation_fence"]) {
  const calls: Array<{ method: string; url: URL; body: string | undefined; redirect: RequestInit["redirect"] }> = [];
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      const target = new URL(String(url));
      if (target.pathname.endsWith("/register")) return Response.json({ worker_id: "worker", protocol_features: features });
      calls.push({ method: String(init?.method), url: target, body: typeof init?.body === "string" ? init.body : undefined, redirect: init?.redirect });
      return handler(target, init ?? {});
    },
  });
  return { client, calls, register: () => client.register("worker", "base", 1) };
}

const runId = "b7659d3e-4f0b-4bd7-b0f3-d881ccf82d3b";
const nonce = "n".repeat(43);

describe("WorkerClient eval-wall routes", () => {
  test("getEvalWall sends nothing without the feature, and returns the API's string verbatim with it", async () => {
    const { client, calls, register } = clientWith(() => Response.json(
      { deadline_at: EXACT, claim_generation: 3, ack_requested: true }), []);
    await register();
    assert.equal(await client.getEvalWall(runId, { claimGeneration: 3, registerNonce: nonce }), undefined);
    assert.equal(calls.length, 0);

    const featured = clientWith(() => Response.json({ deadline_at: EXACT, claim_generation: 3, ack_requested: true }));
    await featured.register();
    assert.deepEqual(await featured.client.getEvalWall(runId, { claimGeneration: 3, registerNonce: nonce }),
      { deadlineAt: EXACT, ackRequested: true });
    assert.equal(featured.calls[0]?.method, "GET");
    assert.equal(featured.calls[0]?.url.pathname, `/api/worker/runs/${runId}/eval-wall`);
    assert.equal(featured.calls[0]?.url.search, `?claim_generation=3&register_nonce=${nonce}`);
  });

  test("getEvalWall ignores any 404 and any 409, and throws on every other refusal without the nonce in the message", async () => {
    let reply = Response.json({ error: "stale claim", reason: "stale_claim" }, { status: 409 });
    const { client, register } = clientWith(() => reply);
    await register();
    const claim = { claimGeneration: 3, registerNonce: nonce };
    assert.equal(await client.getEvalWall(runId, claim), undefined);
    reply = Response.json({ error: "other conflict", reason: "something_else" }, { status: 409 });
    assert.equal(await client.getEvalWall(runId, claim), undefined, "a 409 is ignored whatever its reason");
    reply = Response.json({ error: "not found" }, { status: 404 });
    assert.equal(await client.getEvalWall(runId, claim), undefined, "a 404 is ignored");
    reply = new Response("gone", { status: 404 });
    assert.equal(await client.getEvalWall(runId, claim), undefined, "a 404 without a JSON body too");
    reply = Response.json({ error: "claim_generation is required", reason: "claim_generation_required" }, { status: 400 });
    await assert.rejects(client.getEvalWall(runId, claim), (error: unknown) => {
      assert.ok(error instanceof RequestError);
      assert.equal(error.status, 400);
      assert.ok(!error.message.includes(nonce) && !error.path.includes(nonce), "the nonce stays out of the error");
      return true;
    });
    reply = Response.json({ error: "unavailable" }, { status: 503 });
    await assert.rejects(client.getEvalWall(runId, claim), RequestError);
    for (const malformed of [
      { deadline_at: "", claim_generation: 3, ack_requested: true },
      { deadline_at: EXACT, claim_generation: 4, ack_requested: true },
      { deadline_at: EXACT, claim_generation: 3, ack_requested: "yes" },
      { claim_generation: 3, ack_requested: true },
    ]) {
      reply = Response.json(malformed);
      await assert.rejects(client.getEvalWall(runId, claim), /invalid eval wall response/);
    }
  });

  test("the poller says nothing about a 404 or a 409, and still warns once about any other failed poll", async () => {
    let reply = Response.json({ error: "not found" }, { status: 404 });
    const { client, register } = clientWith(() => reply.clone());
    await register();
    const wire = { claimGeneration: 3, registerNonce: nonce };
    const transport: EvalWallTransport = {
      supported: () => client.hasFeature(EVAL_WALL_EXTEND_FEATURE),
      poll: signal => client.getEvalWall(runId, wire, signal),
      ack: (request, signal) => client.ackEvalWall(runId, { ...wire, ...request }, signal),
    };
    const { wall } = wallAt(T0 + 1000, iso(T0 + 1000), true);
    const warnings: string[] = [];
    const under = new EvalWallPoller(wall, transport, { intervalMs: 1_000_000, warn: (message, fields) => warnings.push(`${message} ${String(fields.error)}`) });
    await under.tick();
    reply = Response.json({ error: "other conflict", reason: "something_else" }, { status: 409 });
    await under.tick();
    reply = Response.json({ error: "stale claim", reason: "stale_claim" }, { status: 409 });
    await under.tick();
    assert.deepEqual(warnings, [], "nothing to deliver is not a failure");
    assert.equal(wall.deadlineString, iso(T0 + 1000));
    reply = Response.json({ error: "unavailable" }, { status: 503 });
    await under.tick();
    await under.tick();
    assert.equal(warnings.length, 1, `any other failure is still reported, once: ${JSON.stringify(warnings)}`);
  });

  test("ackEvalWall posts exactly the contract's body and maps its answers", async () => {
    let reply = new Response(null, { status: 204 });
    const { client, calls, register } = clientWith(() => reply);
    await register();
    const base = { claimGeneration: 3, registerNonce: nonce, armedDeadlineAt: EXACT };
    assert.equal(await client.ackEvalWall(runId, base), "acked");
    assert.equal(calls[0]?.method, "POST");
    assert.equal(calls[0]?.url.pathname, `/api/worker/runs/${runId}/eval-wall`);
    assert.equal(calls[0]?.body,
      `{"claim_generation":3,"register_nonce":"${nonce}","armed_deadline_at":"${EXACT}"}`);
    reply = new Response(null, { status: 204 });
    await client.ackEvalWall(runId, { ...base, refusedDeadlineAt: "2030-01-01T00:00:09.000001Z" });
    assert.equal(calls[1]?.body,
      `{"claim_generation":3,"register_nonce":"${nonce}","armed_deadline_at":"${EXACT}","refused_deadline_at":"2030-01-01T00:00:09.000001Z"}`);
    reply = Response.json({ error: "stale claim", reason: "stale_claim" }, { status: 409 });
    assert.equal(await client.ackEvalWall(runId, base), "stale");
    for (const reason of ["invalid_deadline", "deadline_later_than_current", "refused_not_after_armed"]) {
      reply = Response.json({ error: reason, reason }, { status: 400 });
      await assert.rejects(client.ackEvalWall(runId, base), RequestError);
    }
  });

  test("a marked trial's eval-wall requests are plain JSON outside the output guard", async () => {
    const key = ["u0026eva", "l-fixtur", "e-suffix"].join("");
    // The claim whose wall this is: an eval TRIAL (an eval grade has no extendable wall), marked for the output guard.
    const marked = {
      kind: "eval_trial", run_id: runId, claim_generation: 3, organization_output_guard_required: true,
      repo: { clone_url: "https://forge.invalid/repo" },
      secrets: { forge_pat: "", provider: { provider_id: "fixture-provider", revision: 1, engine: "codex", protocol: "openai_responses",
        base_url: "https://gateway.invalid", auth_style: "bearer", credential: key, model_map: { default: { model: "fixture-model" } } } },
      eval_trial: { base_sha: "0".repeat(40), wall_deadline_at: iso(Date.now() + 10_000), wall_extendable: true },
    } as EvalGradeClaim;
    assert.equal(marked.kind, "eval_trial");
    assert.equal(marked.eval_grade, undefined);
    assert.ok(validateEvalOutputGuard(marked));
    const reply = (url: URL) => url.search !== ""
      ? Response.json({ deadline_at: EXACT, claim_generation: 3, ack_requested: true })
      : new Response(null, { status: 204 });
    const { client, calls, register } = clientWith(url => reply(url));
    await register();
    await withEvalOutputGuard(marked, key, async () => {
      assert.deepEqual(await client.getEvalWall(runId, { claimGeneration: 3, registerNonce: nonce }),
        { deadlineAt: EXACT, ackRequested: true });
      assert.equal(await client.ackEvalWall(runId, { claimGeneration: 3, registerNonce: nonce, armedDeadlineAt: EXACT }), "acked");
    });
    assert.equal(calls.length, 2);
    assert.equal(calls[1]?.body, `{"claim_generation":3,"register_nonce":"${nonce}","armed_deadline_at":"${EXACT}"}`);
    for (const call of calls) assert.notEqual(call.redirect, "error", "the guard's redirect refusal belongs to the guarded sinks only");
  });
});

describe("WorkerClient eval_wall_stopped_at on a wall report", () => {
  const stopped = { status: "failed", failure_reason: "wall_exceeded", claim_generation: 3, eval_wall_stopped_at: EXACT } as const;

  test("is sent verbatim when the api advertises the feature and stripped when it does not", async () => {
    const featured = clientWith(() => new Response(null, { status: 204 }));
    await featured.register();
    await featured.client.reportState(runId, { ...stopped });
    assert.equal(JSON.parse(featured.calls[0]!.body!).eval_wall_stopped_at, EXACT);
    assert.ok(featured.calls[0]!.body!.includes(`"eval_wall_stopped_at":"${EXACT}"`));

    const older = clientWith(() => new Response(null, { status: 204 }), []);
    await older.register();
    await older.client.reportState(runId, { ...stopped });
    assert.ok(!("eval_wall_stopped_at" in JSON.parse(older.calls[0]!.body!)));
  });

  test("a strict-decode refusal strips only that field, resends once, and stops negotiating the feature", async () => {
    const rig = clientWith(() => rig.calls.length === 1
      ? Response.json({ error: "invalid request body" }, { status: 400 })
      : new Response(null, { status: 204 }));
    await rig.register();
    await rig.client.reportState(runId, { ...stopped });
    assert.equal(rig.calls.length, 2);
    const [first, second] = rig.calls.map(call => JSON.parse(call.body!) as Record<string, unknown>);
    assert.equal(first!.eval_wall_stopped_at, EXACT);
    assert.ok(!("eval_wall_stopped_at" in second!));
    assert.equal(second!.claim_generation, 3, "the claim fence is kept");
    assert.equal(second!.failure_reason, "wall_exceeded");
    assert.equal(rig.client.hasFeature(EVAL_WALL_EXTEND_FEATURE), false);
    assert.equal(await rig.client.getEvalWall(runId, { claimGeneration: 3, registerNonce: nonce }), undefined);
    assert.equal(rig.calls.length, 2, "the dropped feature is no longer polled");
  });

  test("the dropped feature is not sticky: the next heartbeat that advertises it brings it back", async () => {
    const rig = clientWith(url => {
      if (url.pathname.endsWith("/heartbeat")) return Response.json({ protocol_features: [EVAL_WALL_EXTEND_FEATURE, "claim_generation_fence"] });
      return rig.calls.filter(call => call.url.pathname.endsWith("/state")).length === 1
        ? Response.json({ error: "invalid request body" }, { status: 400 })
        : new Response(null, { status: 204 });
    });
    await rig.register();
    await rig.client.reportState(runId, { ...stopped });
    assert.equal(rig.client.hasFeature(EVAL_WALL_EXTEND_FEATURE), false, "dropped by the refusal");
    await rig.client.heartbeat();
    assert.equal(rig.client.hasFeature(EVAL_WALL_EXTEND_FEATURE), true, "advertised again by the heartbeat");
  });

  test("a refusal of the resend propagates and the field is never sent again", async () => {
    const rig = clientWith(() => Response.json({ error: "invalid request body" }, { status: 400 }));
    await rig.register();
    await assert.rejects(rig.client.reportState(runId, { ...stopped }), RequestError);
    const bodies = rig.calls.map(call => JSON.parse(call.body!) as Record<string, unknown>);
    assert.ok(bodies.length >= 2);
    assert.equal(bodies[0]!.eval_wall_stopped_at, EXACT);
    assert.equal(bodies[1]!.claim_generation, 3, "the strip alone keeps the fence");
    for (const body of bodies.slice(1)) assert.ok(!("eval_wall_stopped_at" in body));
  });
});
