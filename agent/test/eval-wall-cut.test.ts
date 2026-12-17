// Issue #5142 (D10.6): the cuts of the extendable eval wall. A bound of artifact capture that fails records the armed
// deadline that bounded it; a failure is the wall's own only when it CARRIES such a cut by identity. These tests pin the
// wall's side of that contract (EvalWall.recordCut / carry / cutOf / latchCut / raisable, the acknowledgement hold and
// its sync points, and the poller's refusal rule after a cut), on an injected clock: nothing sleeps.
import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { EvalTrialError } from "../src/eval-trial.js";
import {
  EvalWall, EvalWallCutError, EvalWallPoller, parseWallDeadline,
  type EvalWallTimers, type EvalWallTransport,
} from "../src/eval-wall.js";

const T0 = Date.UTC(2030, 0, 1, 0, 0, 0);
const iso = (ms: number, subMs = "000") => new Date(ms).toISOString().replace("Z", `${subMs}Z`);
const D0 = T0 + 10_000;
const D1 = T0 + 20_000;
const D2 = T0 + 30_000;

/** A scheduler the test advances by hand. */
function fakeClock(start = T0) {
  let now = start;
  let next = 1;
  const pending = new Map<number, { at: number; callback: () => void }>();
  const timers: EvalWallTimers = {
    set(callback, ms) { const id = next++; pending.set(id, { at: now + ms, callback }); return id; },
    clear(handle) { pending.delete(handle as number); },
  };
  return {
    timers, now: () => now,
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

function wallAt(ms: number, extendable = true) {
  const clock = fakeClock();
  const wall = new EvalWall(parseWallDeadline(iso(ms, "123")) ?? assert.fail("fixture deadline must parse"),
    { extendable, timers: clock.timers, now: clock.now });
  return { wall, clock };
}

describe("EvalWall cuts", () => {
  test("a recorded cut is the typed wall_exceeded error and names the armed pair of its bound, text verbatim", () => {
    const { wall } = wallAt(D0);
    assert.equal(wall.extend(D1, iso(D1, "456")), "applied");
    const atOld = wall.recordCut("git_scope", D0);
    assert.ok(atOld instanceof EvalWallCutError);
    assert.ok(atOld instanceof EvalTrialError);
    assert.equal(atOld.message, "wall_exceeded");
    assert.equal(atOld.site, "git_scope");
    assert.equal(atOld.deadline.text, iso(D0, "123"), "a bound at the old deadline belongs to the old pair");
    assert.equal(wall.recordCut("quiesce", D1).deadline.text, iso(D1, "456"), "a bound at the new deadline belongs to the new pair");
    assert.equal(wall.recordCut("odd", D0 + 1).deadline.text, iso(D0, "123"), "a bound between pairs belongs to the newest one below it");
    assert.equal(wall.firstRecordedCut, atOld, "the first record is kept, for diagnostics");
  });

  test("a failure is the wall's only by identity: a message, a name or a fresh error of the same text carries nothing", () => {
    const { wall } = wallAt(D0);
    const cut = wall.recordCut("git_scope", D0);
    assert.equal(wall.cutOf(cut), cut);
    for (const impostor of [
      new EvalTrialError("wall_exceeded"), new Error("wall_exceeded"), { message: "wall_exceeded" }, "wall_exceeded", undefined, null, 7,
      Object.assign(new Error("boundary"), { name: "EvalWallCutError", site: "git_scope" }),
    ]) assert.equal(wall.cutOf(impostor), undefined, String(impostor));
    assert.equal(wall.cutOf(wall.error), undefined, "the wall's own error carries nothing until the wall has fired");
  });

  test("looks through cause, actionError and wallCut, and stops after a bounded depth", () => {
    const { wall } = wallAt(D0);
    const cut = wall.recordCut("quiesce", D0);
    assert.equal(wall.cutOf(new Error("x", { cause: cut })), cut);
    assert.equal(wall.cutOf(Object.assign(new Error("boundary"), { actionError: cut })), cut);
    assert.equal(wall.cutOf(Object.assign(new Error("boundary"), { wallCut: cut })), cut);
    assert.equal(wall.cutOf(Object.assign(new Error("boundary"), { wallCut: wall.error })), undefined, "an unfired wall's error is no cut");
    let deep: unknown = cut;
    for (let i = 0; i < 6; i++) deep = new Error("wrapper", { cause: deep });
    assert.equal(wall.cutOf(deep), undefined, "an unbounded chain is not followed");
    const cycle = new Error("cycle");
    (cycle as { cause?: unknown }).cause = cycle;
    assert.equal(wall.cutOf(cycle), undefined);
  });

  // A step ended at the bound that failed it; a failure that names several cuts (the boundary's own timer is at a later bound
  // than the one that stopped the step) is that step's, so the earliest cut it carries is the one that ended it.
  test("a failure naming several cuts returns the earliest, whichever field carries it", () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    wall.extend(D2, iso(D2));
    const early = wall.recordCut("child", D0);
    const middle = wall.recordCut("quiesce", D1);
    const late = wall.recordCut("timer", D2);
    class ChildTimeout extends Error {}
    const child = new ChildTimeout("the child's wait ended at its own bound");
    wall.carry(child, "child", D0);
    const failure = (fields: object) => Object.assign(new Error("boundary"), fields);
    assert.equal(wall.cutOf(failure({ wallCut: late, actionError: child })), wall.cutOf(child), "the boundary's later cut does not outrank the child's earlier one");
    assert.equal(wall.cutOf(failure({ wallCut: late, actionError: child }))?.deadline.text, iso(D0, "123"));
    assert.equal(wall.cutOf(failure({ wallCut: late, actionError: failure({ wallCut: early }) })), early);
    assert.equal(wall.cutOf(failure({ wallCut: early, actionError: failure({ wallCut: late }) })), early, "nor does field order decide it");
    assert.equal(wall.cutOf(failure({ wallCut: late, cause: failure({ actionError: middle }) })), middle, "a cause is looked at too");
    assert.equal(wall.cutOf(failure({ wallCut: late, actionError: middle, cause: early })), early, "all three fields are compared");
    assert.equal(wall.cutOf(failure({ wallCut: middle, actionError: late })), middle);
  });

  test("two cuts at one bound go to the first found, and cuts a sub-millisecond apart still order", () => {
    const { wall } = wallAt(D0);
    const first = wall.recordCut("a", D0);
    wall.extend(D0, iso(D0, "456"));
    const second = wall.recordCut("b", D0);
    assert.equal(first.deadline.ms, second.deadline.ms, "one millisecond");
    assert.notEqual(first.deadline.text, second.deadline.text);
    const failure = (fields: object) => Object.assign(new Error("boundary"), fields);
    assert.equal(wall.cutOf(failure({ wallCut: second, actionError: first })), first, "the earlier text of the same millisecond wins");
    assert.equal(wall.cutOf(failure({ wallCut: first, actionError: second })), first);
    const sameBound = wall.recordCut("c", D0);
    assert.equal(sameBound.deadline.text, second.deadline.text);
    assert.equal(wall.cutOf(failure({ wallCut: second, actionError: sameBound })), second, "a tie goes to the first found: wallCut, actionError, cause");
    assert.equal(wall.cutOf(failure({ actionError: sameBound, cause: second })), sameBound);
  });

  test("an earlier cut beyond the depth limit is not looked for, so the nearer later cut stands", () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    const early = wall.recordCut("child", D0);
    const late = wall.recordCut("timer", D1);
    let deep: unknown = early;
    for (let i = 0; i < 6; i++) deep = new Error("wrapper", { cause: deep });
    assert.equal(wall.cutOf(Object.assign(new Error("boundary"), { wallCut: late, actionError: deep })), late,
      "the earlier cut is beyond the depth limit, so only the later one is found");
  });

  test("carry makes someone else's typed error carry a cut without changing the error", () => {
    const { wall } = wallAt(D0);
    class ScopeExpired extends Error { constructor() { super("recovery deadline exhausted"); this.name = "ScopeExpired"; } }
    const error = new ScopeExpired();
    assert.equal(wall.cutOf(error), undefined);
    const cut = wall.carry(error, "git_scope", D0);
    assert.equal(wall.cutOf(error), cut);
    assert.equal(error.message, "recovery deadline exhausted");
    assert.ok(!(error instanceof EvalTrialError));
    assert.equal(wall.cutOf(new ScopeExpired()), undefined, "only the marked instance");
  });

  test("a recorded cut changes nothing by itself: no latch, no refusal, the acknowledgement and extension untouched", () => {
    const { wall } = wallAt(D0);
    wall.recordCut("quiesce", D0);
    assert.equal(wall.cutLatched, false);
    assert.equal(wall.stopDeadlineString, undefined);
    assert.equal(wall.expirySignal().aborted, false);
    assert.equal(wall.ackable.text, iso(D0, "123"));
    assert.equal(wall.extend(D1, iso(D1)), "applied", "a later delivery is still armed");
    assert.equal(wall.ackable.text, iso(D1));
  });

  test("the wall's own error carries the cut recorded by the first fire, and only that one", () => {
    const { wall, clock } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    clock.advanceTo(D1);
    assert.equal(wall.expirySignal().aborted, true);
    const cut = wall.cutOf(wall.error);
    assert.ok(cut instanceof EvalWallCutError);
    assert.equal(cut.site, "timer");
    assert.equal(cut.deadline.text, iso(D1, "456"));
    wall.fire("later", wall.recordCut("later", D0));
    assert.equal(wall.cutOf(wall.error), cut, "a second fire records nothing new");
  });

  test("latchCut at a cut earlier than the armed deadline stops there, acknowledges that pair and refuses everything later", () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1));
    wall.extend(D2, iso(D2));
    assert.equal(wall.ackable.text, iso(D0, "123"), "held: nothing past the old deadline is acknowledgeable");
    const cut = wall.recordCut("git_scope", D0);
    wall.latchCut(cut);
    assert.equal(wall.cutLatched, true);
    assert.equal(wall.stopDeadlineString, iso(D0, "123"), "the stop names the cut's own string, not the armed one");
    assert.equal(wall.ackable.text, iso(D0, "123"));
    assert.equal(wall.deadlineString, iso(D2), "the armed deadline itself is not rewritten");
    assert.equal(wall.expirySignal().aborted, true);
    assert.equal(wall.cutOf(wall.error), cut, "the abort reason carries the latched cut");
    assert.equal(wall.extend(D2 + 1000, iso(D2 + 1000)), "refused");
    wall.latchCut(wall.recordCut("other", D2));
    assert.equal(wall.stopDeadlineString, iso(D0, "123"), "the first latch wins");
    assert.equal(wall.cutOf(wall.error), cut);
  });

  test("a cut at the current deadline latches the current string: nothing is left pending behind it", () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    wall.latchCut(wall.recordCut("quiesce", D1));
    assert.equal(wall.stopDeadlineString, iso(D1, "456"));
    assert.equal(wall.ackable.text, iso(D1, "456"));
  });

  test("extensionSeen: set by a later delivery, applied or refused, never by an equal or earlier one or a cut", () => {
    const fresh = wallAt(D0).wall;
    assert.equal(fresh.extensionSeen, false);
    fresh.recordCut("quiesce", D0);
    assert.equal(fresh.extensionSeen, false, "a cut is not a delivery");
    assert.equal(fresh.extend(D0, iso(D0, "123")), "refused");
    assert.equal(fresh.extend(D0 - 1000, iso(D0 - 1000)), "refused");
    assert.equal(fresh.extensionSeen, false, "not later: nothing was extended");
    assert.equal(fresh.extend(D1, iso(D1)), "applied");
    assert.equal(fresh.extensionSeen, true);
    const refused = wallAt(D0, false).wall;
    assert.equal(refused.extend(D1, iso(D1)), "refused");
    assert.equal(refused.extensionSeen, true, "a refused later delivery is still an extension the report must settle");
  });

  // The timer of a later deadline can fire while a step that ended at its own earlier bound is still being cleaned up; the
  // failure that carries the step's cut reaches the caller only after that. These pin what the wall does with the plain stop
  // the timer latched first.
  test("a plain stop during a hold does not lift it: the acknowledgement stays at the confirmed deadline until the hold ends", () => {
    const { wall } = wallAt(D0);
    const release = wall.hold();
    wall.extend(D1, iso(D1, "456"));
    wall.fire("timer");
    assert.equal(wall.stopDeadlineString, iso(D1, "456"), "the stop is the armed deadline");
    assert.equal(wall.ackable.text, iso(D0, "123"), "but nothing past the confirmed deadline is acknowledgeable yet");
    assert.equal(wall.cutLatched, false);
    const expired = wallAt(D0).wall;
    expired.hold();
    expired.extend(D1, iso(D1, "456"));
    assert.equal(expired.latch("dispatch"), iso(D1, "456"));
    assert.equal(expired.ackable.text, iso(D0, "123"), "a latch without a timer is held back the same way");
    release();
    assert.equal(wall.ackable.text, iso(D1, "456"), "with no holder left a stopped wall acknowledges the deadline it stopped at");
  });

  test("a carried cut earlier than a plain stop replaces it: the stop and the acknowledgement name the cut's pair", () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1, "456"));
    wall.fire("timer");
    const cut = wall.recordCut("git_scope", D0);
    wall.latchCut(cut);
    assert.equal(wall.cutLatched, true);
    assert.equal(wall.stopDeadlineString, iso(D0, "123"), "the step ended at its own bound, before the timer of the later one");
    assert.equal(wall.latchSite, "git_scope");
    assert.equal(wall.ackable.text, iso(D0, "123"));
    assert.equal(wall.deadlineString, iso(D1, "456"), "the armed deadline itself is not rewritten");
    assert.equal(wall.extend(D2, iso(D2)), "refused");
    wall.latchCut(wall.recordCut("other", D1));
    assert.equal(wall.stopDeadlineString, iso(D0, "123"), "the first cut latched wins");
    assert.equal(wall.ackable.text, iso(D0, "123"));
  });

  test("a carried cut equal to a plain stop keeps the stop as it is and names the acknowledgement", () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1, "456"));
    wall.fire("timer");
    assert.equal(wall.ackable.text, iso(D0, "123"));
    wall.latchCut(wall.recordCut("quiesce", D1));
    assert.equal(wall.stopDeadlineString, iso(D1, "456"));
    assert.equal(wall.latchSite, "timer", "the stop did not move");
    assert.equal(wall.cutLatched, true);
    assert.equal(wall.ackable.text, iso(D1, "456"), "a step that ended at the deadline the wall stopped at honoured it");
  });

  test("a cut that is earlier than a plain stop by its sub-millisecond digits alone still replaces it", () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1, "456"));
    wall.fire("timer");
    // Date.parse cannot tell these two apart, so only the sub-millisecond comparison can order them.
    const earlierInTheMillisecond = parseWallDeadline(iso(D1, "123")) ?? assert.fail("fixture deadline must parse");
    assert.equal(earlierInTheMillisecond.ms, D1);
    wall.latchCut(new EvalWallCutError("quiesce", earlierInTheMillisecond));
    assert.equal(wall.stopDeadlineString, iso(D1, "123"));
    assert.equal(wall.ackable.text, iso(D1, "123"));
  });
});

describe("EvalWall raisable view", () => {
  test("current follows each applied extension, subscribe reports it, and the unsubscribe ends it", () => {
    const { wall } = wallAt(D0);
    const view = wall.raisable("finalize");
    const seen: number[] = [];
    const unsubscribe = view.subscribe(ms => seen.push(ms));
    assert.equal(view.current(), D0);
    wall.extend(D1, iso(D1));
    assert.equal(view.current(), D1);
    unsubscribe();
    wall.extend(D2, iso(D2));
    assert.deepEqual(seen, [D1], "a raise after the unsubscribe reaches nobody");
    assert.equal(view.current(), D2);
  });

  test("cut records a cut at its own site for the pair its bound belongs to", () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    const cut = wall.raisable("eval_artifact").cut(D0) as EvalWallCutError;
    assert.ok(cut instanceof EvalWallCutError);
    assert.equal(cut.site, "eval_artifact");
    assert.equal(cut.deadline.text, iso(D0, "123"));
    assert.equal(wall.cutOf(cut), cut);
  });
});

describe("EvalWall acknowledgement hold", () => {
  test("a held extension is armed at once but acknowledgeable only after a sync, and a sync never passes the armed deadline", () => {
    const { wall } = wallAt(D0);
    const release = wall.hold();
    wall.extend(D1, iso(D1));
    wall.extend(D2, iso(D2));
    assert.equal(wall.deadlineString, iso(D2));
    assert.equal(wall.ackable.text, iso(D0, "123"));
    wall.sync(D1);
    assert.equal(wall.ackable.text, iso(D1), "the newest pair at or below the synced instant");
    wall.sync(D2 + 99_000);
    assert.equal(wall.ackable.text, iso(D2), "capped at what is armed");
    release();
    wall.extend(D2 + 1000, iso(D2 + 1000));
    assert.equal(wall.ackable.text, iso(D2 + 1000), "after the release a new extension is acknowledgeable at once");
  });

  test("a sync does not move the acknowledgement backwards", () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1));
    wall.sync(D0 - 5000);
    assert.equal(wall.ackable.text, iso(D1));
  });
});

/** A transport the test scripts, recording polls and acknowledgements. */
function transportFor(initial: { deadlineAt: string; ackRequested: boolean } | undefined) {
  const state = {
    reply: initial,
    gate: undefined as Promise<void> | undefined,
    ackGate: undefined as Promise<void> | undefined,
    pollError: undefined as Error | undefined,
    polls: 0,
    acks: [] as Array<{ armedDeadlineAt: string; refusedDeadlineAt?: string }>,
  };
  const transport: EvalWallTransport = {
    supported: () => true,
    async poll() {
      state.polls++;
      if (state.gate) await state.gate;
      if (state.pollError) throw state.pollError;
      return state.reply;
    },
    async ack(request) {
      state.acks.push({ ...request });
      if (state.ackGate) await state.ackGate;
      return "acked";
    },
  };
  return { state, transport };
}

const settle = () => new Promise<void>(resolve => setImmediate(resolve));

const pollerFor = (wall: EvalWall, transport: EvalWallTransport) => new EvalWallPoller(wall, transport, { intervalMs: 1_000_000 });

describe("EvalWallPoller after a capture cut", () => {
  test("a delivery that is current but not honoured is refused against the cut's pair, armed or not", async () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1));
    wall.latchCut(wall.recordCut("git_scope", D0));
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    await pollerFor(wall, transport).tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123"), refusedDeadlineAt: iso(D1) }]);
  });

  test("a delivery that arrives after the cut is refused by the latch, with the same pair", async () => {
    const { wall } = wallAt(D0);
    wall.latchCut(wall.recordCut("quiesce", D0));
    const { state, transport } = transportFor({ deadlineAt: iso(D2), ackRequested: true });
    await pollerFor(wall, transport).tick();
    assert.equal(wall.deadlineString, iso(D0, "123"));
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123"), refusedDeadlineAt: iso(D2) }]);
  });

  test("a cut at the current deadline acknowledges it as applied: no refused key", async () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1, "456"));
    wall.latchCut(wall.recordCut("quiesce", D1));
    const { state, transport } = transportFor({ deadlineAt: iso(D1, "456"), ackRequested: true });
    await pollerFor(wall, transport).tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D1, "456") }]);
  });

  test("a plain stop at the current deadline during a hold is never acknowledged as armed there; the earlier cut that arrives after it refuses it", async () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1));
    wall.fire("timer");
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    const under = pollerFor(wall, transport);
    await under.tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }], "the hold still names the old deadline as armed, and refuses nothing");
    wall.latchCut(wall.recordCut("git_scope", D0));
    await under.tick();
    assert.deepEqual(state.acks, [
      { armedDeadlineAt: iso(D0, "123") },
      { armedDeadlineAt: iso(D0, "123"), refusedDeadlineAt: iso(D1) },
    ], "armed: the cut's own deadline; refused: the later one it stopped before");
  });

  // With no cut to name it, the end of the capture's hold is the only moment a stop that was held back can be acknowledged;
  // waiting for the next regular tick could let the report of that stop overtake it.
  test("the end of the hold on a stopped wall that no cut named acknowledges the deadline it stopped at at once", async () => {
    const { wall } = wallAt(D0);
    const release = wall.hold();
    wall.extend(D1, iso(D1));
    wall.fire("timer");
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    const under = pollerFor(wall, transport);
    under.start();
    try {
      await under.tick();
      assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }]);
      release();
      await settle();
      assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }, { armedDeadlineAt: iso(D1) }]);
    } finally {
      under.stop();
    }
  });

  test("only the release of the last of nested holds moves the acknowledgement; an inner or repeated release sends nothing", async () => {
    const { wall } = wallAt(D0);
    const outer = wall.hold();
    const inner = wall.hold();
    wall.extend(D1, iso(D1));
    wall.fire("timer");
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    const under = pollerFor(wall, transport);
    under.start();
    try {
      await under.tick();
      assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }]);
      const before = { polls: state.polls, acks: state.acks.length };
      inner();
      inner();
      await settle();
      assert.deepEqual({ polls: state.polls, acks: state.acks.length }, before, "a holder is still keeping the stop back");
      assert.equal(wall.ackable.text, iso(D0, "123"));
      outer();
      await settle();
      assert.deepEqual(state.acks.at(-1), { armedDeadlineAt: iso(D1) }, "the last release acknowledges the deadline the stop fixed");
    } finally {
      under.stop();
    }
  });

  test("the end of a hold that moves nothing sends nothing: the wall is not stopped, or a cut already named the acknowledgement", async () => {
    const running = wallAt(D0).wall;
    const releaseRunning = running.hold();
    running.extend(D1, iso(D1));
    const cut = wallAt(D0).wall;
    const releaseCut = cut.hold();
    cut.extend(D1, iso(D1));
    cut.latchCut(cut.recordCut("git_scope", D0));
    for (const [wall, release] of [[running, releaseRunning], [cut, releaseCut]] as const) {
      const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
      const under = pollerFor(wall, transport);
      under.start();
      try {
        await under.tick();
        const before = { polls: state.polls, acks: state.acks.length };
        release();
        await settle();
        assert.deepEqual({ polls: state.polls, acks: state.acks.length }, before);
      } finally {
        under.stop();
      }
    }
  });

  test("a plain stop at the current deadline, then a cut at that same deadline, is acknowledged as armed there", async () => {
    const { wall } = wallAt(D0);
    wall.hold();
    wall.extend(D1, iso(D1));
    wall.fire("timer");
    wall.latchCut(wall.recordCut("quiesce", D1));
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    await pollerFor(wall, transport).tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D1) }]);
  });
});

describe("EvalWallPoller.syncNow", () => {
  test("waits for the pass in flight, then runs a fresh one that claims what the caller synced meanwhile", async () => {
    const { wall } = wallAt(D0);
    const release = wall.hold();
    wall.extend(D1, iso(D1));
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    let open!: () => void;
    state.ackGate = new Promise<void>(resolve => { open = resolve; });
    const under = pollerFor(wall, transport);
    const inFlight = under.tick();
    await settle();
    assert.deepEqual(state.acks.map(ack => ack.armedDeadlineAt), [iso(D0, "123")], "the pass in flight claims only the old deadline");
    const sync = under.syncNow(5000);
    // The caller honours D1 while that acknowledgement is still on the wire.
    wall.sync(D1);
    release();
    open();
    await Promise.all([inFlight, sync]);
    assert.equal(state.polls, 2, "the in-flight pass, then one fresh pass");
    assert.deepEqual(state.acks.map(ack => ack.armedDeadlineAt), [iso(D0, "123"), iso(D1)],
      "the fresh pass claims the synced deadline");
  });

  test("the same acknowledgement is not repeated by a second sync", async () => {
    const { wall } = wallAt(D0);
    wall.extend(D1, iso(D1));
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    const under = pollerFor(wall, transport);
    await under.syncNow();
    await under.syncNow();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D1) }]);
  });

  test("is bounded by its timeout, never throws on a failing transport, and does nothing once stopped", async () => {
    const { wall } = wallAt(D0);
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    state.gate = new Promise<void>(() => { /* a poll that never answers */ });
    const under = pollerFor(wall, transport);
    const started = Date.now();
    await under.syncNow(25);
    assert.ok(Date.now() - started < 2000, "returned at its own bound");
    under.stop();
    const polls = state.polls;
    await under.syncNow(25);
    assert.equal(state.polls, polls, "a stopped poller polls nothing");

    const failing = transportFor(undefined);
    failing.state.pollError = new Error("api down");
    await pollerFor(wallAt(D0).wall, failing.transport).syncNow(25);
    assert.equal(failing.state.polls >= 1, true);
  });

  test("sends the acknowledgement the last delivery owes before it reads, so a read that fails cannot keep it back", async () => {
    const { wall } = wallAt(D0);
    const release = wall.hold();
    wall.extend(D1, iso(D1));
    const { state, transport } = transportFor({ deadlineAt: iso(D1), ackRequested: true });
    const under = pollerFor(wall, transport);
    await under.tick();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }], "answered at the confirmed deadline while the capture held it");
    // The capture has honoured D1 since, and the API is not answering reads.
    wall.sync(D1);
    release();
    state.pollError = new Error("api down");
    await under.syncNow();
    assert.deepEqual(state.acks, [{ armedDeadlineAt: iso(D0, "123") }, { armedDeadlineAt: iso(D1) }]);
    assert.equal(state.polls, 2, "the read was still attempted");
  });
});
