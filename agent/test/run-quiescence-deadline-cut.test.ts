// Issue #5142 (D10.6): which gate-deadline verdicts a caller whose deadline later moved may run again. A verdict that ended
// only because the gate deadline passed and lists no process carries `deadlineCut`; anything that names a process, or
// ended for another reason, does not (so no evidence is ever discarded by a re-run). Fake process tables and injected
// clocks: nothing sleeps. The runner's use of the marker is in run-quiescence-live-deadline.test.ts.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { PassThrough } from "node:stream";
import type { ChildProcess } from "node:child_process";
import {
  LiveAttemptRegistry, quiesceRunAttempt, reapProcesses, reapRunProcesses,
  type ProcTable, type QuiesceRunRequest, type ScanRequest,
} from "../src/run-quiescence.js";

const RUNNER = 10002;
const CLONE = "/data/runner/github.com+o+r/issue-17";
const KEY = "github.com+o+r/issue-17";
const SELF = 900;

function errno(code: string): Error { return Object.assign(new Error(code), { code }); }
function fakeTable(procs: Record<number, { uid: number; cwd: string }>, onRead: () => void = () => undefined): ProcTable {
  const get = (pid: number) => { const p = procs[pid]; if (!p) throw errno("ENOENT"); return p; };
  return {
    listPids: () => { onRead(); return Object.keys(procs).map(Number); },
    readStatus: pid => { const p = get(pid); onRead(); return `Name:\tproc${pid}\nState:\tS (sleeping)\nUid:\t${p.uid}\t${p.uid}\t${p.uid}\t${p.uid}\n`; },
    readEnviron: pid => { get(pid); onRead(); return ""; },
    readCwd: pid => { const p = get(pid); onRead(); return p.cwd; },
    readStat: pid => { get(pid); onRead(); return `${pid} (proc ${pid}) S 1 ${pid} ${pid} ${"0 ".repeat(15)}1000 0 0`; },
  };
}
function fakeReq(extra: Partial<ScanRequest> = {}): ScanRequest {
  return { mode: "own", targetUid: RUNNER, targetKey: KEY, targetPaths: [CLONE], ownMarker: "run-17:own",
    liveMarkers: [], liveRoots: [], workerNonce: "nonce", ...extra };
}

describe("reapProcesses (in-process): the gate-deadline verdict", () => {
  it("a deadline that passed before the first scan is a cut that lists nothing", async () => {
    const r = await reapProcesses(fakeReq(), { table: fakeTable({}), selfPid: SELF, now: () => 10, sleep: async () => undefined, kill: () => undefined, deadlineAt: 10 });
    assert.equal(r.state, "unverified");
    assert.equal(r.detail, "process proof deadline");
    assert.deepEqual(r.processes, []);
    assert.equal(r.deadlineCut, true);
  });

  it("a deadline crossed in the middle of the first scan is a cut: that scan completed nothing", async () => {
    let clock = 0;
    const base = fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } });
    const table: ProcTable = { ...base, readStatus: pid => { const out = base.readStatus(pid); clock += 1000; return out; } };
    const r = await reapProcesses(fakeReq(), { table, selfPid: SELF, now: () => clock, sleep: async ms => { clock += ms; }, kill: () => undefined, deadlineAt: 500 });
    assert.equal(r.state, "unverified");
    assert.equal(r.detail, "process proof deadline");
    assert.deepEqual(r.processes, []);
    assert.equal(r.deadlineCut, true);
  });

  it("an unrelated table failure is not a cut", async () => {
    const table: ProcTable = { ...fakeTable({}), listPids: () => { throw errno("EACCES"); } };
    const r = await reapProcesses(fakeReq(), { table, selfPid: SELF, deadlineAt: 500, now: () => 0 });
    assert.equal(r.detail, "process table unreadable: EACCES");
    assert.equal(r.deadlineCut, undefined);
  });

  // Only a read the gate deadline refuses is kept from replacing a failure the scan already met; of two ordinary failures the
  // later one is still the verdict's detail, as it was before a gate deadline could refuse a read.
  it("of two ordinary failures one scan meets, the later one is the verdict's detail, and neither is a deadline cut", async () => {
    const table: ProcTable = {
      ...fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }),
      readEnviron: () => { throw errno("EACCES"); },
      readCwd: () => { throw errno("EIO"); },
    };
    const r = await reapProcesses(fakeReq(), { table, selfPid: SELF, now: () => 0, sleep: async () => undefined, kill: () => undefined, deadlineAt: 1_000_000 });
    assert.equal(r.state, "unverified");
    assert.match(r.detail ?? "", /EIO/, "the later failure replaces the earlier one");
    assert.equal(r.deadlineCut, undefined);
  });

  it("a complete scan that listed an unreadable, unattributed process keeps it when the deadline ends the reap, and is no cut", async () => {
    let t = 0;
    const killed: number[] = [];
    const table: ProcTable = { ...fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }), readEnviron: () => { throw errno("EACCES"); } };
    const r = await reapProcesses(fakeReq({ deadlineAt: 1_000_000 }), { table, selfPid: SELF, excludeAllDescendants: true,
      now: () => t, sleep: async ms => { t += ms; }, kill: pid => { killed.push(pid); }, deadlineAt: 250, deadlineMs: 10_000 });
    assert.equal(r.state, "unverified");
    assert.equal(r.detail, "process proof deadline", "the gate deadline is what ended the reap");
    assert.deepEqual(r.processes.map(p => p.reason), ["unreadable_unattributed"], "the evidence of the last complete scan is kept");
    assert.equal(r.deadlineCut, undefined, "a verdict that names a process is never re-runnable");
    assert.deepEqual(killed, [], "an unattributed process is never signalled");
  });

  it("a kill candidate that persists until the deadline names no process in the verdict: a later run resumes the reap, so it is a cut", async () => {
    let t = 0;
    const r = await reapProcesses(fakeReq(), { table: fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }), selfPid: SELF,
      excludeAllDescendants: true, now: () => t, sleep: async ms => { t += ms; }, kill: () => undefined, deadlineAt: 250 });
    assert.equal(r.state, "unverified");
    assert.equal(r.detail, "process proof deadline");
    assert.deepEqual(r.processes, []);
    assert.equal(r.deadlineCut, true);
  });

  it("control: a clean reap with a deadline in reach carries no marker", async () => {
    const procs: Record<number, { uid: number; cwd: string }> = { 2000: { uid: RUNNER, cwd: CLONE } };
    let t = 0;
    const r = await reapProcesses(fakeReq(), { table: fakeTable(procs), selfPid: SELF, now: () => t, sleep: async ms => { t += ms; },
      kill: pid => { delete procs[pid]; }, deadlineAt: 1_000_000 });
    assert.equal(r.state, "quiescent");
    assert.equal(r.deadlineCut, undefined);
  });
});

const quiescent = JSON.stringify({ state: "quiescent", processes: [], killed: [], detail: "reaped 0 process(es)" });
const survivors = JSON.stringify({ state: "survivors", killed: [], detail: "1 in-scope process(es) survive the reap",
  processes: [{ pid: 70, uid: 1, comm: "c", cwd: CLONE, reason: "terminal_attempt:kill_unconfirmed" }] });
const sleep = (ms: number): Promise<void> => new Promise(resolve => setTimeout(resolve, ms));
function fakeChild(): ChildProcess & EventEmitter {
  return Object.assign(new EventEmitter(), { pid: undefined, stdout: new PassThrough(), stderr: new PassThrough(), stdin: new PassThrough() }) as unknown as ChildProcess & EventEmitter;
}

describe("reapRunProcesses (the uid-split helper path): the gate-deadline verdict", () => {
  it("a deadline already passed at entry is a cut", async () => {
    const r = await reapRunProcesses(fakeReq(), { viaHelper: true, deadlineAt: Date.now() - 1,
      helperTmp: { make: () => "/private", remove: () => undefined }, spawnHelper: () => { throw new Error("unexpected"); } });
    assert.equal(r.state, "unverified");
    assert.equal(r.deadlineCut, true);
    assert.deepEqual(r.processes, []);
  });

  it("setup that crosses the deadline is a cut", async () => {
    const r = await reapRunProcesses(fakeReq(), { viaHelper: true, deadlineAt: Date.now() + 100,
      helperTmp: { make: async () => { await sleep(200); return "/private"; }, remove: async () => undefined },
      spawnHelper: () => { throw new Error("unexpected"); } });
    assert.equal(r.deadlineCut, true);
  });

  it("a helper stopped at the gate deadline is a cut; one stopped by its own shorter timeout is not", async () => {
    const run = async (deadlineMs: number, helperTimeoutMs: number, waitMs: number) => {
      const child = fakeChild();
      const pending = reapRunProcesses(fakeReq(), { viaHelper: true, deadlineAt: Date.now() + deadlineMs, helperTimeoutMs,
        helperTmp: { make: () => "/private", remove: () => undefined }, spawnHelper: () => child });
      await sleep(waitMs);
      child.emit("close", null, "SIGKILL");
      return pending;
    };
    const atGate = await run(120, 10_000, 270);
    assert.equal(atGate.state, "unverified");
    assert.match(atGate.detail, /timed out/);
    assert.equal(atGate.deadlineCut, true);
    const ownTimeout = await run(5_000, 60, 250);
    assert.equal(ownTimeout.state, "unverified");
    assert.match(ownTimeout.detail, /timed out/);
    assert.equal(ownTimeout.deadlineCut, undefined, "the helper's own timeout ended it, not the gate");
  });

  it("a quiescent verdict withdrawn at the deadline is a cut; a survivors verdict withdrawn there is not", async () => {
    const run = async (verdict: string) => {
      const child = fakeChild();
      const pending = reapRunProcesses(fakeReq({ observeOnly: true }), { viaHelper: true, deadlineAt: Date.now() + 120,
        helperTmp: { make: () => "/private", remove: async () => { await sleep(250); } }, spawnHelper: () => child });
      await sleep(10);
      (child.stdout as unknown as PassThrough).write(`${verdict}\n`);
      child.emit("close", 0, null);
      return pending;
    };
    const withdrawn = await run(quiescent);
    assert.equal(withdrawn.state, "unverified");
    assert.equal(withdrawn.detail, "gate checkpoint deadline exhausted");
    assert.equal(withdrawn.deadlineCut, true);
    const named = await run(survivors);
    assert.equal(named.state, "unverified");
    assert.equal(named.detail, "gate checkpoint deadline exhausted");
    assert.equal(named.deadlineCut, undefined, "the helper reported a process: the withdrawal must not read as a clock-only cut");
  });

  it("a timely verdict is returned as the helper gave it", async () => {
    const child = fakeChild();
    const pending = reapRunProcesses(fakeReq(), { viaHelper: true, deadlineAt: Date.now() + 5_000,
      helperTmp: { make: () => "/private", remove: () => undefined }, spawnHelper: () => child });
    await sleep(10);
    (child.stdout as unknown as PassThrough).write(`${quiescent}\n`);
    child.emit("close", 0, null);
    const r = await pending;
    assert.equal(r.state, "quiescent");
    assert.equal(r.deadlineCut, undefined);
  });

  it("the helper cannot supply the marker: it is dropped from whatever it sends", async () => {
    const child = fakeChild();
    const pending = reapRunProcesses(fakeReq(), { viaHelper: true, deadlineAt: Date.now() + 5_000,
      helperTmp: { make: () => "/private", remove: () => undefined }, spawnHelper: () => child });
    await sleep(10);
    (child.stdout as unknown as PassThrough).write(`${JSON.stringify({ state: "unverified", processes: [], killed: [], detail: "x", deadlineCut: true })}\n`);
    child.emit("close", 0, null);
    const r = await pending;
    assert.equal(r.deadlineCut, undefined);
  });
});

const quiesceReq = (extra: Partial<QuiesceRunRequest>): QuiesceRunRequest => ({
  mode: "own", attempt: undefined, cloneKey: KEY, targetPaths: [CLONE], processes: false, dockerHost: undefined,
  registry: new LiveAttemptRegistry(), ...extra });

describe("quiesceRunAttempt: the process verdict the Docker deadline withdraws", () => {
  it("a quiescent proof withdrawn because the deadline passed before Docker is a cut", async () => {
    const table = fakeTable({}, () => { Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 120); });
    const r = await quiesceRunAttempt(quiesceReq({ processes: true, dockerHost: "tcp://127.0.0.1:1", deadlineAt: Date.now() + 60 }),
      { reap: { table, selfPid: SELF, now: () => 0, sleep: async () => undefined, kill: () => undefined }, targetUid: RUNNER });
    assert.equal(r.process?.state, "unverified");
    assert.match(r.process?.detail ?? "", /deadline/);
    assert.equal(r.process?.deadlineCut, true);
    assert.deepEqual(r.process?.processes, []);
  });

  it("control: a proof that was not quiescent keeps its own verdict and no marker", async () => {
    const table: ProcTable = { ...fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }), readEnviron: () => { throw errno("EACCES"); } };
    const r = await quiesceRunAttempt(quiesceReq({ processes: true, deadlineAt: Date.now() + 60_000 }),
      { reap: { table, selfPid: SELF, now: () => 0, sleep: async () => undefined, kill: () => undefined }, targetUid: RUNNER });
    assert.equal(r.process?.state, "unverified");
    assert.equal(r.process?.deadlineCut, undefined);
  });

  // The capture's scan carries no deadline of its own (only an observe-only or helperDeadline scan does), so a per-PID
  // EACCES is a table failure. A later read of the same scan that reaches the gate deadline must not take its place: the
  // pass ended on the access failure, which a re-run as a wall cut would discard.
  it("a per-PID access failure is kept when a later read of the same scan reaches the gate deadline: not a cut", async () => {
    const deadlineAt = Date.now() + 60_000;
    let clock = 0;
    const table: ProcTable = {
      ...fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }),
      // The clock reaches the gate deadline as the read fails: the scan's next read is the one the deadline refuses.
      readEnviron: () => { clock = deadlineAt; throw errno("EACCES"); },
    };
    const r = await quiesceRunAttempt(quiesceReq({ processes: true, deadlineAt }),
      { reap: { table, selfPid: SELF, now: () => clock, sleep: async () => undefined, kill: () => undefined }, targetUid: RUNNER });
    assert.equal(r.process?.state, "unverified");
    assert.match(r.process?.detail ?? "", /EACCES/, "the access failure is the verdict's detail");
    assert.equal(r.process?.deadlineCut, undefined, "a pass that ended on an access failure is final, not a deadline cut");
  });

  it("control: the same scan with no access failure, cut by the gate deadline alone, is still a cut", async () => {
    const deadlineAt = Date.now() + 60_000;
    let clock = 0;
    const table: ProcTable = {
      ...fakeTable({ 2000: { uid: RUNNER, cwd: CLONE } }),
      readEnviron: () => { clock = deadlineAt; return ""; },
    };
    const r = await quiesceRunAttempt(quiesceReq({ processes: true, deadlineAt }),
      { reap: { table, selfPid: SELF, now: () => clock, sleep: async () => undefined, kill: () => undefined }, targetUid: RUNNER });
    assert.equal(r.process?.state, "unverified");
    assert.equal(r.process?.detail, "process proof deadline");
    assert.equal(r.process?.deadlineCut, true);
  });
});
