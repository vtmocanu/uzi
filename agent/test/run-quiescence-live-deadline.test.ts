// Issue #5142 (D10.6): RunRunner.quiesceRun / quiesceOrBlockSink under a LIVE deadline (an eval trial's extendable wall).
// A pass runs under the deadline in force when it starts. When it ends only because that deadline passed (a verdict that
// lists no process, or an attributed reap that was only cut by the deadline) and the deadline has since moved, the proof
// runs again under the new one; nothing of the discarded pass (flags, warnings, the quarantine latch) is applied. A verdict
// that names a process, or ended for another reason, is final, and its latch stands. Real in-process reaps over fake
// process tables and injected clocks; nothing sleeps beyond a few tens of milliseconds.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type { RaisableDeadline } from "../src/harness.js";
import type { RunProcessReap } from "../src/run-procs.js";
import { residueQuarantine, RunResidueBlockedError } from "../src/residue-quarantine.js";
import { reapProcesses, type ProcTable, type QuiesceRunOutcome, type QuiesceRunRequest, type ScanRequest } from "../src/run-quiescence.js";
import { SinkGate } from "../src/sink-gate.js";
import { nullLogger } from "./helpers.js";
import { fakeGitlab, installHarness, runnerWith } from "./runner-harness.js";
import { resetResidueQuarantineAfterEach } from "./setup/hermetic-proc.js";

installHarness();
resetResidueQuarantineAfterEach();

const RUNNER = 10002;
const CLONE = "/data/runner/github.com+o+r/issue-1";
const KEY = "github.com+o+r/issue-1";
const DOCKER: QuiesceRunOutcome["docker"] = { state: "not_wired", removed: [], detail: "" };
const sleep = (ms: number): Promise<void> => new Promise(res => setTimeout(res, ms));

const quiescent = (): QuiesceRunOutcome => ({
  process: { state: "quiescent", processes: [], killed: [], detail: "scripted quiescent" }, docker: DOCKER,
});
/** The verdict a proof gives when only its gate deadline stopped it. */
const cutVerdict = (): QuiesceRunOutcome => ({
  process: { state: "unverified", processes: [], killed: [], detail: "gate checkpoint deadline exhausted", deadlineCut: true }, docker: DOCKER,
});

/** A raisable deadline the test moves by hand; every cut a proof reports is recorded and returned as a token. */
function liveDeadline(initial: number) {
  let current = initial;
  const listeners = new Set<(deadlineAt: number) => void>();
  const cuts: Array<{ bound: number }> = [];
  const view: RaisableDeadline = {
    current: () => current,
    subscribe: listener => { listeners.add(listener); return () => { listeners.delete(listener); }; },
    cut: bound => { const token = { bound }; cuts.push(token); return token; },
  };
  return { view, cuts, raise(to: number) { current = to; for (const listener of listeners) listener(to); } };
}

type Reap = RunProcessReap | { failure: string };
interface Rig {
  runner: unknown;
  flight: { runId: string; sinkGate: SinkGate; runLog: unknown; executor: unknown; evidenceJoinFailed?: boolean; worktreePath: string };
  executor: Record<string, unknown>;
  impl: Array<{ deadlineAt: number | undefined; site: string }>;
  reaps: Array<{ deadlineAt: number | undefined }>;
  quiesceRun: (opts: Record<string, unknown>) => Promise<{ outcome: QuiesceRunOutcome; blocked: boolean; wallCut?: unknown }>;
  quiesceOrBlockSink: (site: string, opts?: Record<string, unknown>) => Promise<void>;
}

function rig(opts: { impl?: (req: QuiesceRunRequest, call: number) => Promise<QuiesceRunOutcome> | QuiesceRunOutcome;
  reap?: (call: number, options: { deadlineAt?: number } | undefined) => Promise<Reap> | Reap } = {}): Rig {
  const impl: Rig["impl"] = [];
  const reaps: Rig["reaps"] = [];
  const executor: Record<string, unknown> = {
    closeAndSettlePlanSummary: async () => undefined,
    killAgentTree: () => undefined,
    reapAttributedProcesses: async (options?: { deadlineAt?: number }): Promise<Reap> => {
      reaps.push({ deadlineAt: options?.deadlineAt });
      return opts.reap ? opts.reap(reaps.length, options) : { killed: [], left: [], complete: true };
    },
  };
  const runner = runnerWith(() => ({ executor }) as never, fakeGitlab().gitlab, undefined, nullLogger(), {
    quiesceRun: async (req: QuiesceRunRequest) => {
      impl.push({ deadlineAt: req.deadlineAt, site: req.site ?? "" });
      return opts.impl ? opts.impl(req, impl.length) : quiescent();
    },
  });
  const flight = { runId: "run-live-1", sinkGate: new SinkGate(), runLog: nullLogger(), executor, evidenceJoinFailed: false, worktreePath: CLONE };
  const r = runner as unknown as {
    quiesceRun: (f: unknown, e: unknown, o: unknown) => Promise<{ outcome: QuiesceRunOutcome; blocked: boolean; wallCut?: unknown }>;
    quiesceOrBlockSink: (f: unknown, e: unknown, s: string, o?: unknown) => Promise<void>;
  };
  return {
    runner, flight, executor, impl, reaps,
    quiesceRun: o => r.quiesceRun(flight, executor, { mode: "own", site: "eval_artifact", ...o }),
    quiesceOrBlockSink: (s, o) => r.quiesceOrBlockSink(flight, executor, s, o),
  };
}

const D0 = Date.now() + 600_000;
const D1 = D0 + 600_000;

describe("a proof that ended only on its deadline runs again under the raised deadline", () => {
  it("quiesceImpl pass held across the old wall: the second pass gets the raised deadline and the result is the second pass's", async () => {
    const live = liveDeadline(D0);
    const t = rig({ impl: async (_req, call) => {
      if (call === 1) { live.raise(D1); return cutVerdict(); }
      return quiescent();
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.deepEqual(t.impl.map(call => call.deadlineAt), [D0, D1], "each pass runs under the deadline in force when it started");
    assert.equal(out.blocked, false);
    assert.equal(out.outcome.process?.state, "quiescent");
    assert.equal(out.wallCut, undefined);
    assert.equal(live.cuts.length, 0, "a pass that was run again is no cut");
    assert.equal(t.flight.evidenceJoinFailed, false, "nothing of the discarded pass was applied");
  });

  it("a cut with no raise is final: blocked, the cut is named, the marker never leaves the proof", async () => {
    const live = liveDeadline(D0);
    const t = rig({ impl: () => cutVerdict() });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.equal(t.impl.length, 1);
    assert.equal(out.blocked, true);
    assert.deepEqual(live.cuts, [{ bound: D0 }]);
    assert.equal(out.wallCut, live.cuts[0]);
    assert.equal(out.outcome.process?.state, "unverified");
    assert.equal(out.outcome.process?.detail, "gate checkpoint deadline exhausted");
    assert.equal("deadlineCut" in (out.outcome.process ?? {}), false);
    assert.equal(t.flight.evidenceJoinFailed, true);
  });

  it("a caller that follows no live deadline sees the verdict it always saw: no marker, no cut, no re-run", async () => {
    const t = rig({ impl: () => cutVerdict() });
    const out = await t.quiesceRun({ deadlineAt: D0 });
    assert.equal(t.impl.length, 1);
    assert.equal(out.blocked, true);
    assert.equal("wallCut" in out, false);
    assert.equal("deadlineCut" in (out.outcome.process ?? {}), false);
  });

  it("the deadline passing before the proof starts is a cut too: run again when the deadline moved, named when it did not", async () => {
    const live = liveDeadline(Date.now() - 1_000);
    const t = rig({ impl: () => quiescent() });
    live.raise(D1);
    const raised = await t.quiesceRun({ deadlineAt: Date.now() - 1_000, liveDeadline: live.view });
    assert.equal(raised.blocked, false, "the first pass started under the moved deadline");
    const stale = liveDeadline(Date.now() - 1_000);
    const t2 = rig();
    const named = await t2.quiesceRun({ deadlineAt: Date.now() - 1_000, liveDeadline: stale.view });
    assert.equal(named.blocked, true);
    assert.equal(t2.impl.length, 0, "no proof started past its deadline");
    assert.equal(named.wallCut, stale.cuts[0]);
    assert.equal(stale.cuts.length, 1);
  });

  it("a deadline that moves again while a pass is running is followed once per move", async () => {
    const live = liveDeadline(D0);
    const D2 = D1 + 600_000;
    const t = rig({ impl: async (_req, call) => {
      if (call === 1) { live.raise(D1); return cutVerdict(); }
      if (call === 2) { live.raise(D2); return cutVerdict(); }
      return quiescent();
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.deepEqual(t.impl.map(call => call.deadlineAt), [D0, D1, D2]);
    assert.equal(out.blocked, false);
  });
});

describe("the attributed reap held across the old deadline", () => {
  /** A reap that only the deadline cut short: it waits until its deadline has passed, then reports an unconfirmed join. */
  const heldReap = (live: ReturnType<typeof liveDeadline>, raiseTo: number) => async (call: number, options: { deadlineAt?: number } | undefined): Promise<Reap> => {
    if (call > 1) return { killed: [], left: [], complete: true };
    const wait = (options?.deadlineAt ?? 0) - Date.now();
    if (wait > 0) await sleep(wait + 5);
    live.raise(raiseTo);
    return { killed: [], left: [], complete: false };
  };

  it("an unconfirmed reap that only ran out of its deadline runs again under the raised one, with quiesceImpl started once", async () => {
    const d = Date.now() + 40;
    const live = liveDeadline(d);
    const t = rig({ reap: heldReap(live, D1) });
    const out = await t.quiesceRun({ deadlineAt: d, liveDeadline: live.view });
    assert.deepEqual(t.reaps.map(call => call.deadlineAt), [d, D1]);
    assert.equal(t.impl.length, 1, "the first pass never reached quiesceImpl: its deadline had passed");
    assert.equal(t.impl[0]!.deadlineAt, D1);
    assert.equal(out.blocked, false);
    assert.equal(live.cuts.length, 0);
  });

  const verdicts: Array<[string, Reap]> = [
    ["names a survivor", { killed: [], left: [4242], leftReasons: { 4242: "kill_failed" }, complete: false }],
    ["is incomplete for another reason too", { killed: [], left: [], complete: false, incompleteReasons: ["dir_read", "time_budget"] }],
    ["failed", { failure: "reap rejected" }],
  ];
  for (const [name, verdict] of verdicts) {
    it(`a reap that ${name} is a verdict about the run, not the clock: final, never run again, no cut`, async () => {
      const d = Date.now() + 40;
      const live = liveDeadline(d);
      const t = rig({ reap: async () => {
        await sleep(Math.max(0, d - Date.now()) + 5);
        live.raise(D1);
        if ("failure" in verdict) throw new Error(verdict.failure);
        return verdict;
      } });
      const out = await t.quiesceRun({ deadlineAt: d, liveDeadline: live.view });
      assert.equal(t.reaps.length, 1, "not run again although the deadline moved");
      assert.equal(t.impl.length, 0, "the proof never started past its deadline");
      assert.equal(out.blocked, true);
      assert.equal(out.wallCut, undefined, "no cut is named: the verdict is about the run");
      assert.equal(live.cuts.length, 0);
      assert.equal(t.flight.evidenceJoinFailed, true);
    });
  }

  it("a cut whose raised deadline has already passed is final, not run again: it names the bound it ended on", async () => {
    const d = Date.now() + 40;
    const live = liveDeadline(d);
    const t = rig({ reap: async () => {
      await sleep(Math.max(0, d - Date.now()) + 5);
      // Later than `d`, yet behind the clock: no deadline is left for a second pass to run under.
      live.raise(d + 1);
      return { killed: [], left: [], complete: false };
    } });
    const out = await t.quiesceRun({ deadlineAt: d, liveDeadline: live.view });
    assert.equal(t.reaps.length, 1, "not run again under a deadline that is already past");
    assert.equal(t.impl.length, 0);
    assert.equal(out.blocked, true);
    assert.deepEqual(live.cuts, [{ bound: d }], "one cut, at the bound the pass ended on");
    assert.equal(out.wallCut, live.cuts[0]);
  });

  it("a reap that is cut with no raise names the deadline it ended on, once", async () => {
    const d = Date.now() + 40;
    const live = liveDeadline(d);
    const t = rig({ reap: async () => { await sleep(Math.max(0, d - Date.now()) + 5); return { killed: [], left: [], complete: false }; } });
    const out = await t.quiesceRun({ deadlineAt: d, liveDeadline: live.view });
    assert.equal(out.blocked, true);
    assert.deepEqual(live.cuts, [{ bound: d }]);
    assert.equal(out.wallCut, live.cuts[0]);
    assert.equal(t.reaps.length, 1);
    assert.equal("deadlineCut" in (out.outcome.process ?? {}), false);
  });
});

describe("a pass that names a process is never run again, and its quarantine stands", () => {
  const eaccesTable = (procs: Record<number, { uid: number; cwd: string }>): ProcTable => {
    const get = (pid: number) => {
      const p = procs[pid];
      if (!p) throw Object.assign(new Error("ENOENT"), { code: "ENOENT" });
      return p;
    };
    return {
      listPids: () => Object.keys(procs).map(Number),
      readStatus: pid => { const p = get(pid); return `Name:\tproc${pid}\nState:\tS (sleeping)\nUid:\t${p.uid}\t${p.uid}\t${p.uid}\t${p.uid}\n`; },
      readEnviron: pid => { get(pid); throw Object.assign(new Error("EACCES"), { code: "EACCES" }); },
      readCwd: pid => get(pid).cwd,
      readStat: pid => { get(pid); return `${pid} (proc ${pid}) S 1 ${pid} ${pid} ${"0 ".repeat(15)}1000 0 0`; },
    };
  };
  // Per-PID attribution (the request's own deadlineAt) is what lists an unreadable process instead of failing the whole table.
  const scan = (): ScanRequest => ({ mode: "own", targetUid: RUNNER, targetKey: KEY, targetPaths: [CLONE], ownMarker: "run-1:own",
    liveMarkers: [], liveRoots: [], workerNonce: "nonce", deadlineAt: 1_000_000 });

  it("a real in-process reap that found a persistent unreadable, unattributed process before the old deadline: the process exits and the deadline moves after that pass, yet the worker is quarantined and nothing runs again", async () => {
    const procs: Record<number, { uid: number; cwd: string }> = { 4242: { uid: RUNNER, cwd: CLONE } };
    const live = liveDeadline(D0);
    const t = rig({ impl: async () => {
      let clock = 0;
      const process = await reapProcesses(scan(), { table: eaccesTable(procs), selfPid: 900, excludeAllDescendants: true,
        now: () => clock, sleep: async ms => { clock += ms; }, kill: () => undefined, deadlineAt: 250, deadlineMs: 10_000 });
      // After that pass: the process exits, and the owner's extension arrives.
      delete procs[4242];
      live.raise(D1);
      return { process, docker: DOCKER };
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.equal(t.impl.length, 1, "the pass named a process: not run again, though the deadline moved and the process is gone");
    assert.equal(out.blocked, true);
    assert.equal(out.wallCut, undefined);
    assert.equal(live.cuts.length, 0);
    assert.deepEqual(out.outcome.process?.processes.map(p => p.reason), ["unreadable_unattributed"]);
    assert.ok(residueQuarantine(), "the worker is quarantined");
  });

  it("a survivors pass that ended without any cut is not run again", async () => {
    const live = liveDeadline(D0);
    const t = rig({ impl: async () => {
      live.raise(D1);
      return { process: { state: "survivors", processes: [{ pid: 9, uid: RUNNER, comm: "x", cwd: CLONE, reason: "own_attempt:kill_unconfirmed" }],
        killed: [], detail: "1 in-scope process(es) survive the reap" }, docker: DOCKER };
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.equal(t.impl.length, 1);
    assert.equal(out.blocked, true);
    assert.equal(out.outcome.process?.state, "survivors");
    assert.equal(out.wallCut, undefined);
    assert.equal(residueQuarantine(), undefined, "no unattributed process: nothing to latch");
  });

  it("a mid-scan in-process cut runs again and leaves the worker unquarantined", async () => {
    const procs: Record<number, { uid: number; cwd: string }> = { 4242: { uid: RUNNER, cwd: CLONE } };
    const live = liveDeadline(D0);
    const t = rig({ impl: async (_req, call) => {
      let clock = 0;
      const base = eaccesTable(procs);
      if (call === 1) {
        // The first read of the first scan takes the whole budget; the deadline moves while it runs.
        const table: ProcTable = { ...base, readStatus: pid => { const out = base.readStatus(pid); clock += 1_000; live.raise(D1); return out; } };
        return { process: await reapProcesses(scan(), { table, selfPid: 900, excludeAllDescendants: true, now: () => clock, sleep: async ms => { clock += ms; },
          kill: () => undefined, deadlineAt: 500, deadlineMs: 10_000 }), docker: DOCKER };
      }
      delete procs[4242];
      return { process: await reapProcesses(scan(), { table: base, selfPid: 900, excludeAllDescendants: true, now: () => clock, sleep: async ms => { clock += ms; },
        kill: () => undefined, deadlineAt: 500, deadlineMs: 10_000 }), docker: DOCKER };
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view });
    assert.equal(t.impl.length, 2, "the first pass completed no scan, so it was run again");
    assert.equal(out.blocked, false);
    assert.equal(out.outcome.process?.state, "quiescent");
    assert.equal(residueQuarantine(), undefined, "no process was listed, so nothing latched");
  });

  it("a terminal-preservation pass (one that carries a stop) latches the same way", async () => {
    const live = liveDeadline(D0);
    const ctl = new AbortController();
    const t = rig({ impl: async () => {
      live.raise(D1);
      return { process: { state: "unverified", processes: [{ pid: 9, uid: RUNNER, comm: "x", cwd: CLONE, reason: "unreadable_unattributed" }],
        killed: [], detail: "runner-uid pid 9 could not be attributed" }, docker: DOCKER };
    } });
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view, stop: { signal: ctl.signal } });
    assert.equal(t.impl.length, 1);
    assert.equal(out.blocked, true);
    assert.ok(residueQuarantine());
  });
});

describe("a stop and the sink wrapper", () => {
  it("an aborted stop is final: no proof starts, the stop's own reason is the cut the caller reads, and nothing is run again", async () => {
    const live = liveDeadline(D0);
    const ctl = new AbortController();
    const reason = new Error("the wall expired");
    ctl.abort(reason);
    const t = rig();
    live.raise(D1);
    const out = await t.quiesceRun({ deadlineAt: D0, liveDeadline: live.view, stop: { signal: ctl.signal } });
    assert.equal(out.blocked, true);
    assert.equal(out.wallCut, reason);
    assert.equal(t.impl.length, 0);
    assert.equal(live.cuts.length, 0, "the stop, not the deadline, ended it");
  });

  it("without a live deadline a stop is reported as before: blocked, and no wallCut property", async () => {
    const ctl = new AbortController();
    ctl.abort(new Error("stopped"));
    const out = await rig().quiesceRun({ deadlineAt: D0, stop: { signal: ctl.signal } });
    assert.equal(out.blocked, true);
    assert.equal("wallCut" in out, false);
  });

  it("quiesceOrBlockSink forwards the live deadline and throws a residue error that carries the cut, only for a cut", async () => {
    const live = liveDeadline(D0);
    const t = rig({ impl: () => cutVerdict() });
    await assert.rejects(t.quiesceOrBlockSink("eval_artifact", { deadlineAt: D0, liveDeadline: live.view }), (error: unknown) => {
      assert.ok(error instanceof RunResidueBlockedError);
      assert.equal(error.wallCut, live.cuts[0]);
      assert.equal(live.cuts[0]?.bound, D0);
      return true;
    });
    const unrelated = rig({ impl: () => ({ process: { state: "unverified", processes: [], killed: [], detail: "quiescence failed: boom" }, docker: DOCKER }) });
    await assert.rejects(unrelated.quiesceOrBlockSink("eval_artifact", { deadlineAt: D0, liveDeadline: liveDeadline(D0).view }), (error: unknown) => {
      assert.ok(error instanceof RunResidueBlockedError);
      assert.equal(error.wallCut, undefined, "a verdict that is not the deadline's carries no cut");
      return true;
    });
  });

  it("quiesceOrBlockSink re-runs a cut under the moved deadline and then returns", async () => {
    const live = liveDeadline(D0);
    const t = rig({ impl: async (_req, call) => { if (call === 1) { live.raise(D1); return cutVerdict(); } return quiescent(); } });
    await t.quiesceOrBlockSink("eval_artifact", { deadlineAt: D0, liveDeadline: live.view });
    assert.equal(t.impl.length, 2);
  });
});
