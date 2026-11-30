import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { BoundaryProcessHandle, BoundaryProcessRequest } from "../src/harness.js";
import { TickSpawner, argvClass, killProbeSaysGone, processGroupAlive } from "../src/tick-spawner.js";
import { WORKER_SPAWN_ENV, workerSpawnEnv, workerSpawnNonce } from "../src/worker-spawn-mark.js";
import { realProcfsSkip } from "./real-procfs.js";

// issue #1597 M2 — the mid-turn checkpoint tick's spawner: own process group per child, SIGTERM
// then SIGKILL after a grace, `completed` after whole-group cleanup, settled(), and PROVEN-ownership lock
// custody (pre-spawn snapshot + /proc fd evidence + dev/ino re-check). Real child processes.

const NODE = process.execPath;
let dir: string;
let bare: string;

beforeEach(() => {
  dir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-tick-spawner-"));
  bare = path.join(dir, "bare.git");
  fs.mkdirSync(path.join(bare, "refs", "uzi-runner", "agent"), { recursive: true });
  fs.mkdirSync(path.join(bare, "objects", "info"), { recursive: true });
});

afterEach(() => {
  fs.rmSync(dir, { recursive: true, force: true });
});

function script(name: string, body: string): string {
  const p = path.join(dir, `${name}.cjs`);
  fs.writeFileSync(p, body);
  return p;
}

function req(argv: string[], identity: BoundaryProcessRequest["identity"] = "worker_pat"): BoundaryProcessRequest {
  return { argv, cwd: dir, env: { PATH: process.env.PATH }, identity };
}

function alive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch (e) {
    assert.equal((e as NodeJS.ErrnoException).code, "ESRCH");
    return false;
  }
}

/** Resolve once the child printed `ready` on stdout. */
function ready(h: BoundaryProcessHandle): Promise<void> {
  return new Promise((resolve) => {
    let buf = "";
    h.stdout!.on("data", (c: Buffer) => {
      buf += String(c);
      if (buf.includes("ready")) resolve();
    });
  });
}

/** A child that ignores SIGTERM, optionally creates+holds `lock` (O_EXCL), then idles. */
function stubborn(lock?: string): string {
  return script(
    `stubborn-${Math.random().toString(36).slice(2)}`,
    `const fs = require("fs");
process.on("SIGTERM", () => {});
${lock ? `fs.openSync(${JSON.stringify(lock)}, "wx");` : ""}
process.stdout.write("ready\\n");
setInterval(() => {}, 1000);
`,
  );
}

describe("TickSpawner (issue #1597 M2)", () => {
  it("runs a child to completion; completed carries the exit code and settled() resolves", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal });
    const h = await sp.spawn(req([NODE, "-e", "process.exit(3)"]));
    assert.deepEqual(await h.completed, { code: 3 });
    await sp.settled();
    assert.equal(sp.cancelledAny(), false);
  });

  it("a child killed by a signal completes with code 128 and the signal name (issue #4838 exit evidence)", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal });
    const h = await sp.spawn(req([NODE, "-e", "process.kill(process.pid, 'SIGTERM'); setInterval(() => {}, 1000);"]));
    assert.deepEqual(await h.completed, { code: 128, signal: "SIGTERM" });
    await sp.settled();
    assert.equal(sp.cancelledAny(), false);
  });

  it("cancel is child-only, idempotent, and waits for group cleanup", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 50 });
    const sibling = await sp.spawn(req([NODE, stubborn()]));
    const child = await sp.spawn(req([NODE, leaderWithStubbornGrandchild()]));
    await ready(sibling);
    const grandchild = await grandchildOf(child);
    try {
      const first = child.cancel();
      assert.strictEqual(child.cancel(), first);
      await first;
      assert.notEqual((await child.completed).code, 0);
      assert.equal(alive(grandchild), false);
      assert.equal(alive(sp.pids()[0]!), true);
      assert.equal(ac.signal.aborted, false);
      await child.cancel();
    } finally {
      await sibling.cancel();
    }
  });

  it("cancel stops a grandchild after its leader exited", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 5_000 });
    const child = await sp.spawn(req([NODE, leaderWithStubbornGrandchild(100)]));
    const grandchild = await grandchildOf(child);
    await new Promise((resolve) => setTimeout(resolve, 200));
    let finished = false;
    void child.completed.then(() => { finished = true; });
    assert.equal(finished, false);
    await child.cancel();
    assert.equal(alive(grandchild), false);
    await child.cancel();
  });

  it("an ENOENT handle supports cancellation and preserves the spawn failure", async () => {
    const sp = new TickSpawner({ signal: new AbortController().signal });
    const child = await sp.spawn(req([path.join(dir, "missing")]));
    await assert.rejects(child.completed, /ENOENT/);
    await assert.rejects(child.cancel(), /ENOENT/);
  });

  it("identity `command` runs through runnerCommand (a passthrough single-uid) in the given cwd", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal });
    const h = await sp.spawn(req([NODE, "-e", "process.stdout.write(process.cwd())"], "command"));
    let out = "";
    h.stdout!.on("data", (c: Buffer) => (out += String(c)));
    assert.deepEqual(await h.completed, { code: 0 });
    assert.equal(fs.realpathSync(out), fs.realpathSync(dir));
  });

  it("issue #1783: a runner-uid child keeps its caller's mark decision; a worker_pat child is always marked", async () => {
    const markOf = async (identity: BoundaryProcessRequest["identity"], env: NodeJS.ProcessEnv): Promise<string> => {
      const ac = new AbortController();
      const sp = new TickSpawner({ signal: ac.signal });
      const h = await sp.spawn({ ...req([NODE, "-e", `process.stdout.write(process.env.${WORKER_SPAWN_ENV} ?? "none")`], identity), env });
      let out = "";
      h.stdout!.on("data", (c: Buffer) => (out += String(c)));
      assert.deepEqual(await h.completed, { code: 0 });
      return out;
    };
    // runGitAsRunner leaves a clone-config-running git (status/add/commit) UNMARKED: re-marking it
    // here would hand a planted filter the nonce.
    assert.equal(await markOf("command", { PATH: process.env.PATH }), "none");
    assert.equal(await markOf("command", workerSpawnEnv({ PATH: process.env.PATH })), workerSpawnNonce());
    assert.equal(await markOf("worker_pat", { PATH: process.env.PATH }), workerSpawnNonce());
  });

  it("rejects a relative executable and refuses to spawn after the signal aborted", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal });
    await assert.rejects(sp.spawn(req(["node", "-e", "1"])), /absolute/);
    ac.abort();
    await assert.rejects(sp.spawn(req([NODE, "-e", "1"])), (e: Error) => e.name === "AbortError");
  });

  it("SIGTERM ends a cooperative child; its grandchild in the same group dies too", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 5_000 });
    const parent = script(
      "parent",
      `const { spawn } = require("child_process");
const c = spawn(${JSON.stringify(NODE)}, ["-e", "setInterval(() => {}, 1000)"], { stdio: "ignore" });
process.stdout.write("ready " + c.pid + "\\n");
setInterval(() => {}, 1000);
`,
    );
    const h = await sp.spawn(req([NODE, parent]));
    let out = "";
    h.stdout!.on("data", (c: Buffer) => (out += String(c)));
    await ready(h);
    const grandchild = Number(/ready (\d+)/.exec(out)![1]);
    const [pid] = sp.pids();
    ac.abort();
    await h.completed;
    await sp.settled();
    assert.equal(alive(pid!), false, "the child is gone");
    // settled() covers the whole group: the grandchild is already gone, no polling needed.
    assert.equal(alive(grandchild), false, "the grandchild in the child's process group is gone");
    assert.equal(sp.cancelledAny(), true);
    assert.deepEqual(sp.survivors(), []);
  });

  /** A leader that spawns a SIGTERM-IGNORING grandchild in its own group, prints `ready <pid>`,
   *  then exits on SIGTERM (default handler) or, with `exitAfterMs`, on its own. */
  function leaderWithStubbornGrandchild(exitAfterMs?: number): string {
    return script(
      `leader-${Math.random().toString(36).slice(2)}`,
      `const { spawn } = require("child_process");
const c = spawn(${JSON.stringify(NODE)}, ["-e", "process.on('SIGTERM', () => {}); setInterval(() => {}, 1000)"], { stdio: "ignore" });
process.stdout.write("ready " + c.pid + "\\n");
${exitAfterMs === undefined ? "setInterval(() => {}, 1000);" : `setTimeout(() => process.exit(0), ${exitAfterMs});`}
`,
    );
  }

  async function grandchildOf(h: BoundaryProcessHandle): Promise<number> {
    let out = "";
    h.stdout!.on("data", (c: Buffer) => (out += String(c)));
    await ready(h);
    return Number(/ready (\d+)/.exec(out)![1]);
  }

  it("cancelled: settled() waits until a SIGTERM-ignoring grandchild outliving its leader is gone", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, leaderWithStubbornGrandchild()]));
    const grandchild = await grandchildOf(h);
    ac.abort();
    await h.completed; // includes the SIGKILL cleanup of the group after its leader exits
    await sp.settled();
    assert.equal(alive(grandchild), false, "settled() did not resolve while the grandchild lived");
    assert.deepEqual(sp.survivors(), []);
  });

  it("not cancelled: a grandchild left behind by a leader that exited normally is reaped before settled()", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, leaderWithStubbornGrandchild(100)]));
    const grandchild = await grandchildOf(h);
    assert.deepEqual(await h.completed, { code: 0 }, "completion includes group cleanup");
    await sp.settled();
    assert.equal(alive(grandchild), false, "settled() did not resolve while the grandchild lived");
    assert.equal(sp.cancelledAny(), false);
  });

  it("escalates to SIGKILL after the grace for a SIGTERM-ignoring child; completion includes group cleanup", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, stubborn()]));
    await ready(h);
    const [pid] = sp.pids();
    const t0 = Date.now();
    ac.abort();
    const { code } = await h.completed;
    assert.ok(Date.now() - t0 >= 150, "it survived SIGTERM for the grace");
    assert.equal(code, 128, "killed by a signal");
    assert.equal(alive(pid!), false);
    await sp.settled();
  });

  it("a scoped sub-signal kills only via that deadline, and settled() covers scoped children", async () => {
    const ac = new AbortController();
    const sub = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 200 });
    const h = await sp.scoped(sub.signal)(req([NODE, stubborn()]));
    await ready(h);
    sub.abort();
    await h.completed;
    await sp.settled();
    assert.equal(ac.signal.aborted, false);
    assert.equal(alive(sp.pids()[0]!), false);
  });

  it("a child deadline terminates and reaps its owned process group", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, killGraceMs: 50 });
    const h = await sp.spawn({ ...req([NODE, stubborn()]), timeoutMs: 500 });
    await ready(h);
    await assert.rejects(h.completed, /timed out/);
    await sp.settled();
    assert.equal(alive(sp.pids()[0]!), false);
    assert.equal(ac.signal.aborted, false);
  });

  it("cleanup probe failure remains a blocking survivor after settlement", async () => {
    const sp = new TickSpawner({
      signal: new AbortController().signal,
      hooks: { groupAlive: () => { throw new Error("group probe failed"); } },
    });
    const h = await sp.spawn(req([NODE, "-e", "process.exit(0)"]));
    await assert.rejects(h.completed);
    await sp.settled();
    assert.deepEqual(sp.survivors(), [{ pgid: sp.pids()[0], identity: "worker_pat", killConfirmed: false }]);
    await assert.rejects(h.cancel());
  });

  it("a group that survives SIGKILL past the bounded wait is reported by survivors(); settled() still resolves", async () => {
    const ac = new AbortController();
    let forceAlive = true;
    const sp = new TickSpawner({
      signal: ac.signal,
      killGraceMs: 100,
      hooks: { groupAlive: () => (forceAlive ? true : undefined) },
    });
    const h = await sp.spawn(req([NODE, "-e", "process.exit(0)"]));
    await assert.rejects(h.completed, /survived cleanup/);
    await assert.rejects(h.cancel(), /survived cleanup/);
    await sp.settled();
    assert.deepEqual(sp.survivors(), [{ pgid: sp.pids()[0], identity: "worker_pat", killConfirmed: true }]);
    forceAlive = false;
  });

  it("a leader whose SIGKILL is not delivered does not hang settled(): it is reported as an unconfirmed survivor", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({
      signal: ac.signal,
      killGraceMs: 100,
      hooks: { signalGroup: () => false }, // no signal is ever delivered (models EPERM)
    });
    const h = await sp.spawn(req([NODE, stubborn()]));
    await ready(h);
    const [pid] = sp.pids();
    try {
      ac.abort();
      const outcome = await Promise.race([
        sp.settled().then(() => "settled"),
        new Promise((r) => setTimeout(() => r("hung"), 10_000)),
      ]);
      assert.equal(outcome, "settled", "settled() must be bounded when the leader cannot be killed");
      assert.equal(alive(pid!), true, "the leader really is still alive");
      assert.deepEqual(sp.survivors(), [{ pgid: pid, identity: "worker_pat", killConfirmed: false }]);
    } finally {
      process.kill(-pid!, "SIGKILL");
      await assert.rejects(h.completed, /survived cleanup/);
    }
  });

  it("processGroupAlive: a live group is alive, an exited one is gone", async () => {
    const c = spawn(NODE, ["-e", "setInterval(() => {}, 1000)"], { detached: true, stdio: "ignore" });
    try {
      assert.equal(processGroupAlive(c.pid!, "worker_pat"), true);
    } finally {
      process.kill(-c.pid!, "SIGKILL");
    }
    await new Promise((r) => c.once("exit", r));
    const deadline = Date.now() + 3_000;
    while (processGroupAlive(c.pid!, "worker_pat") && Date.now() < deadline) await new Promise((r) => setTimeout(r, 20));
    assert.equal(processGroupAlive(c.pid!, "worker_pat"), false);
  });

  it("killProbeSaysGone: only a clean 'No such process' means gone; a permission or spawn failure is alive", () => {
    assert.equal(killProbeSaysGone(1, "kill: (-4242): No such process\n"), true);
    assert.equal(killProbeSaysGone(0, ""), false);
    assert.equal(killProbeSaysGone(1, "kill: (-4242): Operation not permitted\n"), false);
    assert.equal(killProbeSaysGone(null, ""), false);
    assert.equal(killProbeSaysGone(1, ""), false);
  });

  it("argvClass names the git subcommand without paths or config values", () => {
    assert.equal(argvClass(["/usr/bin/git", "-C", "/b", "-c", "protocol.file.allow=user", "fetch", "--no-tags", "x"]), "git fetch");
    assert.equal(argvClass(["/usr/bin/git", "-C", "/b", "pack-objects", "--revs"]), "git pack-objects");
    assert.equal(argvClass(["/usr/local/bin/gitleaks", "git", "/b"]), "gitleaks");
  });
});

/** Proven-ownership removal and the `foreign` / `inode_mismatch` reasons need the /proc fd
 *  evidence tick-spawner.ts reads only on Linux; elsewhere every such lock is retained as
 *  `no_proc_evidence` by design, so those cases do not apply. On Linux the proof needs the real
 *  proc root, so a sandbox that denies enumerating it skips through the shared detector (issue #1863). */
const needsProc = (label: string): string | false =>
  process.platform !== "linux"
    ? "lock-ownership proof reads /proc (Linux only); non-Linux retains every lock as no_proc_evidence by design"
    : realProcfsSkip(`TickSpawner lock custody: ${label}`);

describe("TickSpawner lock custody (issue #1597 M2)", () => {
  const branch = "agent/issue-7";
  const trackingLock = (): string => path.join(bare, "refs", "uzi-runner", "agent", "issue-7.lock");

  it("proven-owned: a SIGKILLed child's held lock (absent pre-spawn, same inode) is removed", { skip: needsProc("proven-owned") }, async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, barePath: bare, branch, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, stubborn(trackingLock())]));
    await ready(h);
    ac.abort();
    await h.completed;
    await sp.settled();
    assert.ok(fs.existsSync(trackingLock()), "SIGKILL left the lock behind");
    const res = await sp.reconcileLocks();
    assert.deepEqual(res.retained, []);
    assert.deepEqual(res.removed, [fs.realpathSync(path.dirname(trackingLock())) + "/issue-7.lock"]);
    assert.equal(fs.existsSync(trackingLock()), false);
    // Idempotent.
    assert.deepEqual(await sp.reconcileLocks(), { removed: [], retained: [] });
  });

  it("foreign: a lock another process created during the cancellation is RETAINED with evidence", { skip: needsProc("foreign") }, async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, barePath: bare, branch, killGraceMs: 300 });
    const h = await sp.spawn(req([NODE, stubborn()]));
    await ready(h);
    ac.abort();
    // A SEPARATE process creates packed-refs.lock while the child is being cancelled.
    const foreign: ChildProcess = spawn(NODE, [
      "-e",
      `require("fs").writeFileSync(${JSON.stringify(path.join(bare, "packed-refs.lock"))}, "x", { flag: "wx" })`,
    ]);
    await new Promise((r) => foreign.once("exit", r));
    await h.completed;
    await sp.settled();
    const res = await sp.reconcileLocks();
    assert.deepEqual(res.removed, []);
    assert.equal(res.retained.length, 1);
    assert.equal(res.retained[0]!.reason, "foreign");
    assert.equal(res.retained[0]!.argvClass, "node");
    assert.deepEqual(res.retained[0]!.preSpawn, { present: false });
    assert.equal(typeof res.retained[0]!.ino, "number");
    assert.ok(fs.existsSync(path.join(bare, "packed-refs.lock")), "never deleted");
  });

  it("replaced: the child held the lock but the path now has a different inode — RETAINED", { skip: needsProc("replaced") }, async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, barePath: bare, branch, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, stubborn(trackingLock())]));
    await ready(h);
    ac.abort();
    await h.completed;
    await sp.settled();
    // Replace the file at the same path (new inode) before reconcile.
    const tmp = trackingLock() + ".new";
    fs.writeFileSync(tmp, "other");
    fs.renameSync(tmp, trackingLock());
    const res = await sp.reconcileLocks();
    assert.deepEqual(res.removed, []);
    assert.equal(res.retained[0]?.reason, "inode_mismatch");
    assert.ok(fs.existsSync(trackingLock()));
  });

  it("preexisting: a lock present before the spawn is never removed", async () => {
    fs.writeFileSync(path.join(bare, "config.lock"), "old");
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, barePath: bare, branch, killGraceMs: 200 });
    const h = await sp.spawn(req([NODE, stubborn()]));
    await ready(h);
    ac.abort();
    await h.completed;
    await sp.settled();
    const res = await sp.reconcileLocks();
    assert.deepEqual(res.removed, []);
    assert.equal(res.retained[0]?.reason, "preexisting");
    assert.ok(fs.existsSync(path.join(bare, "config.lock")));
  });

  it("no cancellation: reconcile is a no-op even when a lock appeared", async () => {
    const ac = new AbortController();
    const sp = new TickSpawner({ signal: ac.signal, barePath: bare, branch });
    const h = await sp.spawn(req([NODE, "-e", `require("fs").writeFileSync(${JSON.stringify(path.join(bare, "shallow.lock"))}, "")`]));
    await h.completed;
    assert.deepEqual(await sp.reconcileLocks(), { removed: [], retained: [] });
    assert.ok(fs.existsSync(path.join(bare, "shallow.lock")));
  });
});
