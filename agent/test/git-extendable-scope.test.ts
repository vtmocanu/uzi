// Issue #5142 (D10.4): withRecoveryOperation's extendableDeadline option, proved against REAL git children. A child
// that is alive when the deadline moves must survive the old deadline, and must stop (and be reaped) at the new one.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test, type TestContext } from "node:test";
import { EvalWall, parseWallDeadline } from "../src/eval-wall.js";
import { GitCache, RecoveryDeadlineExhaustedError, gitEnv } from "../src/git.js";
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

test("an extendable scope refuses to start a child once its live deadline has passed", linux, async t => {
  const dir = repository(t);
  const cache = new GitCache(dir, nullLogger());
  const wall = wallIn(150);
  const error = await cache.withRecoveryOperation(new AbortController().signal, wall.deadline, async () => {
    await wait(wall.deadline - Date.now() + 50);
    return holdGitChild(cache, dir);
  }, undefined, { extendableDeadline: wall }).then(() => undefined, failure => failure as unknown);
  assert.ok(error instanceof RecoveryDeadlineExhaustedError, `refused with ${String(error)}`);
});
