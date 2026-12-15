// Issue #5142 (D10.4): withRecoveryOperation's extendableDeadline option, proved against REAL git children. A child
// that is alive when the deadline moves must survive the old deadline, and must stop (and be reaped) at the new one.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test, type TestContext } from "node:test";
import { EvalWall, EvalWallPoller, parseWallDeadline } from "../src/eval-wall.js";
import { GitCache, RecoveryDeadlineExhaustedError, gitEnv } from "../src/git.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
import { nullLogger } from "./helpers.js";

const linux = { skip: process.platform !== "linux" };
const iso = (ms: number) => new Date(ms).toISOString();
const wait = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms));

/** An extendable wall `offsetMs` from now. */
function wallIn(offsetMs: number, extendable = true): EvalWall {
  return new EvalWall(parseWallDeadline(iso(Date.now() + offsetMs))!, { extendable });
}

/** A fresh repository: the working directory of one held git child (its path is the child's identity). */
function repository(t: TestContext): string {
  const dir = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "uzi-extendable-scope-"));
  execFileSync("git", ["init", "-q", dir], { env: gitEnv() });
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

type Exec = { execScoped(command: string, args: string[], options: Record<string, unknown>): Promise<unknown> };

/** A real git child that blocks on its open stdin until something stops it. */
const holdGitChild = (cache: GitCache, dir: string) =>
  (cache as unknown as Exec).execScoped("git", ["-C", dir, "cat-file", "--batch"], { env: gitEnv() });

/** The pid of the held git child of `dir`, found by its command line. */
async function childOf(dir: string): Promise<number> {
  for (const deadline = Date.now() + 20_000; Date.now() < deadline; await wait(10)) {
    for (const entry of fs.readdirSync("/proc")) {
      if (!/^\d+$/.test(entry)) continue;
      try {
        const command = fs.readFileSync(`/proc/${entry}/cmdline`, "latin1");
        if (command.includes("cat-file\0--batch") && command.includes(`\0${dir}\0`)) return Number(entry);
      } catch {
        // The process ended between the listing and the read.
      }
    }
  }
  throw new Error(`no git child was held for ${dir}`);
}

const alive = (pid: number): boolean => {
  try { process.kill(pid, 0); return true; } catch { return false; }
};
const gone = (pid: number) => assert.equal(alive(pid), false, `pid ${pid} is still alive`);
const pending = async (promise: Promise<unknown>): Promise<boolean> =>
  await Promise.race([promise.then(() => false, () => false), wait(0).then(() => true)]);

test("an extendable scope keeps a running git child past the old deadline and stops it at the extended one", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(500);
  const oldDeadline = wall.deadline;
  const op = cache.withRecoveryOperation(new AbortController().signal, wall.deadline, () => holdGitChild(cache, dir),
    undefined, { extendableDeadline: wall });
  const outcome = op.then(() => undefined, error => error as unknown);
  const pid = await childOf(dir);
  const extended = Date.now() + 1500;
  assert.equal(wall.extend(extended, iso(extended)), "applied");
  await wait(oldDeadline - Date.now() + 250);
  assert.ok(Date.now() > oldDeadline, "the old deadline has passed");
  assert.equal(alive(pid), true, "the child outlived the old deadline");
  assert.equal(await pending(outcome), true, "so did the operation");
  const error = await outcome;
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `stopped with ${String(error)}`);
  assert.ok(Date.now() >= extended - 20, "stopped at the extended deadline, not earlier");
  gone(pid);
});

test("without an extension the same extendable scope stops the child at the wall's own deadline", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(400);
  const op = cache.withRecoveryOperation(new AbortController().signal, wall.deadline, () => holdGitChild(cache, dir),
    undefined, { extendableDeadline: wall });
  const outcome = op.then(() => undefined, error => error as unknown);
  const pid = await childOf(dir);
  const error = await outcome;
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `stopped with ${String(error)}`);
  assert.ok(Date.now() >= wall.deadline - 5);
  assert.equal(wall.stopDeadlineString, wall.deadlineString);
  gone(pid);
});

test("a plain scope still stops its child at the deadline it was given (control)", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const deadline = Date.now() + 400;
  const outcome = cache.withRecoveryOperation(new AbortController().signal, deadline, () => holdGitChild(cache, dir))
    .then(() => undefined, error => error as unknown);
  const pid = await childOf(dir);
  const error = await outcome;
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `stopped with ${String(error)}`);
  gone(pid);
});

test("a nested operation tighter than an extendable parent keeps its own timer and leaves the parent running", linux, async t => {
  const outer = repository(t);
  const inner = repository(t);
  const cache = new GitCache(outer, nullLogger());
  const wall = wallIn(500);
  const extended = Date.now() + 5_000;
  wall.extend(extended, iso(extended));
  let parentAbortedAtNestedStop: boolean | undefined;
  let nestedPid: number | undefined;
  const result = await cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async scope => {
    const nested = cache.withRecoveryOperation(new AbortController().signal, Date.now() + 250, () => holdGitChild(cache, inner))
      .then(() => undefined, error => error as unknown);
    nestedPid = await childOf(inner);
    const failure = await nested;
    parentAbortedAtNestedStop = scope.aborted;
    wall.dispose();
    return failure;
  }, undefined, { extendableDeadline: wall });
  assert.ok(result instanceof RecoveryDeadlineExhaustedError);
  assert.equal(parentAbortedAtNestedStop, false);
  gone(nestedPid!);
});

test("a nested operation that asks for no deadline of its own follows the parent's moved one", linux, async t => {
  const outer = repository(t);
  const inner = repository(t);
  const cache = new GitCache(outer, nullLogger());
  const wall = wallIn(500);
  const oldDeadline = wall.deadline;
  let nestedPid: number | undefined;
  let aliveAfterOld: boolean | undefined;
  const result = cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async () => {
    const nested = cache.withRecoveryOperation(new AbortController().signal, Infinity, () => holdGitChild(cache, inner));
    const nestedOutcome = nested.then(() => undefined, error => error as unknown);
    nestedPid = await childOf(inner);
    const extended = Date.now() + 1500;
    wall.extend(extended, iso(extended));
    await wait(oldDeadline - Date.now() + 250);
    aliveAfterOld = alive(nestedPid);
    return nestedOutcome;
  }, undefined, { extendableDeadline: wall });
  assert.ok(await result.catch(error => error as unknown) instanceof RecoveryDeadlineExhaustedError);
  assert.equal(aliveAfterOld, true);
  gone(nestedPid!);
});

/** Past a wall's deadline while its own timer has not run: the owner's timer is gone, so only the scope's own clock can refuse. */
const lagging = (wall: EvalWall, pastMs = 50) => { wall.dispose(); return wait(wall.deadline - Date.now() + pastMs); };

test("an extendable scope refuses to start a child once its live deadline has passed, with no help from the owner's timer", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(150);
  wall.dispose();
  // Were the check missing, the child would start and block on stdin; the bound turns that into a different failure.
  const error = await cache.withRecoveryOperation(AbortSignal.timeout(3_000), wall.deadline, async scope => {
    await wait(wall.deadline - Date.now() + 50);
    assert.equal(scope.aborted, false, "nothing aborted the scope: the spawn check is what is under test");
    return holdGitChild(cache, dir);
  }, undefined, { extendableDeadline: wall }).then(() => undefined, failure => failure as unknown);
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `refused with ${String(error)}`);
  assert.equal(wall.cutOf(error)?.site, "git_scope", "the refusal names the wall's cut");
});

test("an extendable scope started after its live deadline passed refuses at once and runs nothing", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(100);
  await lagging(wall);
  let ran = false;
  const error = await cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async () => { ran = true; },
    undefined, { extendableDeadline: wall }).then(() => undefined, failure => failure as unknown);
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `refused with ${String(error)}`);
  assert.equal(ran, false);
  assert.equal(wall.cutOf(error)?.site, "git_scope");
});

test("a scope that refused at the old deadline cannot be followed by an applied extension, even if the owner's timer never ran", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(150);
  const oldText = wall.deadlineString;
  wall.dispose();
  const error = await cache.withRecoveryOperation(AbortSignal.timeout(3_000), wall.deadline, async () => {
    await wait(wall.deadline - Date.now() + 50);
    return holdGitChild(cache, dir);
  }, undefined, { extendableDeadline: wall }).then(() => undefined, failure => failure as unknown);
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `refused with ${String(error)}`);
  // The poll that lands in that window: the api's later deadline, asking for an acknowledgement.
  const delivered = iso(Date.now() + 60_000);
  const acks: Array<{ armedDeadlineAt: string; refusedDeadlineAt?: string }> = [];
  await new EvalWallPoller(wall, {
    supported: () => true,
    poll: async () => ({ deadlineAt: delivered, ackRequested: true }),
    ack: async request => { acks.push({ ...request }); return "acked"; },
  }, { intervalMs: 1_000_000 }).tick();
  assert.equal(wall.deadlineString, oldText, "the old deadline was not moved past the scope that ended on it");
  assert.equal(wall.stopDeadlineString, oldText);
  assert.deepEqual(acks, [{ armedDeadlineAt: oldText, refusedDeadlineAt: delivered }]);
});

for (const [label, beyondMs] of [["at", 0], ["beyond", 700]] as const) {
  test(`a nested finite request ${label} the extendable parent's deadline keeps its own bound when the parent is extended`, linux, async t => {
    const outer = repository(t);
    const inner = repository(t);
    const cache = new GitCache(outer, nullLogger());
    const wall = wallIn(1000);
    t.after(() => wall.dispose());
    const ownBound = wall.deadline + beyondMs;
    const extended = Date.now() + 8_000;
    let nestedPid: number | undefined;
    let stoppedAt = 0;
    let parentAborted: boolean | undefined;
    const failure = await cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async scope => {
      const nested = cache.withRecoveryOperation(new AbortController().signal, ownBound, () => holdGitChild(cache, inner))
        .then(() => undefined, error => error as unknown);
      nestedPid = await childOf(inner);
      assert.equal(wall.extend(extended, iso(extended)), "applied");
      const outcome = await nested;
      stoppedAt = Date.now();
      parentAborted = scope.aborted;
      wall.dispose();
      return outcome;
    }, undefined, { extendableDeadline: wall });
    assert.ok(failure instanceof RecoveryDeadlineExhaustedError, `nested stopped with ${String(failure)}`);
    assert.ok(stoppedAt >= ownBound - 20, `stopped ${ownBound - stoppedAt} ms before its own bound`);
    assert.ok(stoppedAt < extended - 3_000, "stopped at its own bound, not at the parent's extended deadline");
    assert.equal(parentAborted, false, "the parent kept running");
    gone(nestedPid!);
  });
}

/** A nested finite request under an extendable parent: runs it holding one git child, and returns how it ended. */
async function nestedOutcome(t: TestContext, wall: EvalWall, ownBound: number, whileHeld: (nestedPid: number) => void = () => undefined) {
  const outer = repository(t);
  const inner = repository(t);
  const cache = new GitCache(outer, nullLogger());
  t.after(() => wall.dispose());
  let failure: unknown;
  let nestedPid: number | undefined;
  await cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async () => {
    const nested = cache.withRecoveryOperation(new AbortController().signal, ownBound, () => holdGitChild(cache, inner))
      .then(() => undefined, error => error as unknown);
    nestedPid = await childOf(inner);
    whileHeld(nestedPid);
    failure = await nested;
    wall.dispose();
  }, undefined, { extendableDeadline: wall }).catch(() => undefined);
  return { failure, pid: nestedPid! };
}

for (const [label, beyondMs] of [["at", 0], ["beyond", 300]] as const) {
  test(`a nested finite request ${label} the parent's deadline that ends on its own bound after the extension is no cut of the wall`, linux, async t => {
    const wall = wallIn(500);
    const extended = Date.now() + 8_000;
    const { failure, pid } = await nestedOutcome(t, wall, wall.deadline + beyondMs, () => {
      assert.equal(wall.extend(extended, iso(extended)), "applied");
    });
    assert.ok(failure instanceof RecoveryDeadlineExhaustedError, `nested stopped with ${String(failure)}`);
    assert.equal(wall.cutOf(failure), undefined, "its own bound is not the wall's, whatever pair the old deadline belongs to");
    assert.equal(wall.firstRecordedCut, undefined, "nothing was recorded as a cut of the wall");
    gone(pid);
  });
}

for (const [label, beyondMs] of [["at", 0], ["beyond", 60_000]] as const) {
  test(`control: a nested finite request ${label} the parent's deadline, with no extension, ends on the wall's own deadline: its cut`, linux, async t => {
    const wall = wallIn(400);
    const { failure, pid } = await nestedOutcome(t, wall, wall.deadline + beyondMs);
    assert.ok(failure instanceof RecoveryDeadlineExhaustedError, `nested stopped with ${String(failure)}`);
    const cut = wall.cutOf(failure);
    assert.equal(cut?.site, "git_scope");
    assert.equal(cut?.deadline.text, wall.deadlineString);
    gone(pid);
  });
}

test("control: a nested request beyond the extended deadline ends on that deadline, and the cut names the extended pair", linux, async t => {
  const wall = wallIn(400);
  const extended = Date.now() + 900;
  const { failure, pid } = await nestedOutcome(t, wall, wall.deadline + 60_000, () => {
    assert.equal(wall.extend(extended, iso(extended)), "applied");
  });
  assert.ok(failure instanceof RecoveryDeadlineExhaustedError, `nested stopped with ${String(failure)}`);
  assert.ok(Date.now() >= extended - 20, "stopped at the extended deadline, not the old one");
  const cut = wall.cutOf(failure);
  assert.equal(cut?.site, "git_scope");
  assert.equal(cut?.deadline.text, iso(extended));
  gone(pid);
});

for (const [label, ambient] of [["handed to the scope", false], ["ambient around the scope", true]] as const) {
  test(`a MaintenanceBudget ${label} keeps its own bound under an extendable scope that was extended`, linux, async t => {
    const dir = repository(t);
    const cache = new GitCache(dir, nullLogger());
    const wall = wallIn(1000);
    t.after(() => wall.dispose());
    const extended = Date.now() + 8_000;
    assert.equal(wall.extend(extended, iso(extended)), "applied");
    const budget = new MaintenanceBudget(500);
    const startedAt = Date.now();
    const operation = () => cache.withRecoveryOperation(new AbortController().signal, wall.deadline, () => holdGitChild(cache, dir),
      ambient ? undefined : budget, { extendableDeadline: wall });
    const outcome = (ambient ? MaintenanceBudget.run(budget, operation) : operation()).then(() => undefined, error => error as unknown);
    const pid = await childOf(dir);
    const error = await outcome;
    const elapsed = Date.now() - startedAt;
    assert.ok(budget.ownsExpiry(error), `stopped with ${String(error)}`);
    assert.equal(wall.cutOf(error), undefined, "the budget's own bound is not the wall's cut");
    assert.ok(elapsed >= 450 && elapsed < 4_000, `stopped after ${elapsed} ms: the budget's 500 ms, not the scope's extended 8 s`);
    gone(pid);
  });
}

test("recoveryRemaining is a finite native timeout under an extendable scope, never Infinity", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(60_000);
  t.after(() => wall.dispose());
  const internals = cache as unknown as {
    recoveryOperation(): Parameters<typeof remaining>[0];
  };
  const remaining = (operation: { signal: AbortSignal; deadline: number }): number =>
    (cache as unknown as { recoveryRemaining(operation: unknown): number }).recoveryRemaining(operation);
  const seen: Record<string, number> = {};
  const signal = new AbortController().signal;
  await cache.withRecoveryOperation(signal, wall.deadline, async () => {
    seen.top = remaining(internals.recoveryOperation()!);
    await cache.withRecoveryOperation(signal, Infinity, async () => { seen.nestedUnbounded = remaining(internals.recoveryOperation()!); });
    await cache.withRecoveryOperation(signal, wall.deadline + 120_000, async () => { seen.nestedFinite = remaining(internals.recoveryOperation()!); });
  }, undefined, { extendableDeadline: wall });
  for (const [where, value] of Object.entries(seen)) {
    assert.notEqual(value, Infinity, `${where}: an Infinity timeout is not a valid execFile timeout`);
    assert.ok(Number.isInteger(value) && value > 0 && value <= 2_147_483_647, `${where}: ${value}`);
  }
  assert.equal(Object.keys(seen).length, 3);
  assert.ok(seen.nestedFinite! <= 120_000 + 60_000, "a finite nested request still caps its child's native timeout");
});
