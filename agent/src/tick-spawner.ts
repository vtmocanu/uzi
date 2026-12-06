// issue #1597 M2 — the process spawner the MID-TURN checkpoint tick scopes GitCache to
// (`git.withBoundaryProcessSpawner`), plus the lock-file custody that goes with cancelling it.
//
// The tick runs git (fetch-back into the worker bare, pack-objects, owner-stamp `git config`,
// runner-uid rev-parse of the clone) WHILE the agent's turn is alive, so it must be cancellable to
// the process: a quiescing run, a shutdown or a preempting sink waits for EVERY tick child to have
// exited before it touches the clone or the bare. Each child is spawned in its OWN process group
// (`detached: true`); on the tick signal the group gets SIGTERM, then SIGKILL after a grace, and a
// child's `completed` resolves only once its WHOLE process group is gone, and rejects if group
// cleanup cannot be confirmed. A grandchild (a git subprocess) that outlives its leader is
// SIGKILLed after the grace. `settled()` finishes after bounded cleanup attempts for every child;
// groups still alive or unconfirmed are logged and listed by `survivors()`.
//
// Lock custody. git removes its own `*.lock` files on SIGTERM, but a child that survives SIGTERM
// and is SIGKILLed leaves them behind, and a leftover lock in the worker bare would fail every
// later fetch-back / publish / finalize. We delete such a lock ONLY on PROVEN ownership: before
// each spawn the candidate bare lock paths are snapshotted (presence + dev/ino); just before the
// SIGKILL, `/proc/<pid>/fd/*` is read for every live member of the child's process group, recording
// open `*.lock` files inside the bare with their dev/ino. After exit a lock is removed iff it was
// ABSENT in the pre-spawn snapshot AND held open by the child AND is still the same dev/ino at that
// path. Everything else — non-Linux, a /proc read failure, an inode mismatch, a lock the child never
// opened (a foreign process), a lock that pre-existed the spawn — is RETAINED and reported with its
// evidence. Nothing is ever deleted by age.
//
// Expect RETENTION to be the common outcome, not removal: real git holds a ref lock's fd only while
// it writes the new value, and closes it before the rename/commit step, so a git killed in the
// window after the close but before the rename leaves a lock NO live process holds open — which
// this module cannot prove was its child's, and therefore keeps. Removal needs the child to be
// killed while it still holds the fd (the tests model that with a holder process).

import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import fs from "node:fs/promises";
import path from "node:path";
import type { BoundaryProcessHandle, BoundaryProcessRequest } from "./harness.js";
import type { Logger } from "./log.js";
import { assertNoCredentialedGitWhileQuarantined } from "./residue-quarantine.js";
import { runnerCommand, uidSplitActive } from "./runner-uid.js";
import { WORKER_SPAWN_ENV, unmarkedSpawnEnv, workerSpawnEnv } from "./worker-spawn-mark.js";

/** A tick child's process group could not be confirmed gone: unsafe to continue or publish. */
export class TickSubprocessSurvivedError extends Error {
  constructor() {
    super("tick subprocess process group survived cleanup");
    this.name = "TickSubprocessSurvivedError";
  }
}

/** A tick child's process group that was still alive after its SIGKILL and the bounded wait. */
export interface SurvivingGroup {
  pgid: number;
  identity: BoundaryProcessRequest["identity"];
  /** True when the last SIGKILL to the group was CONFIRMED delivered (so a live member is stuck in
   *  the kernel and cannot start new work); false when delivery could not be confirmed. */
  killConfirmed: boolean;
}

/**
 * True while any member of process group `pgid` is alive. Fails SAFE: only a definite "no such
 * process" counts as gone. Directly, EPERM (a member runs as another uid) is alive; under the uid
 * split an identity-`command` group is probed as the runner uid, and a non-zero `kill -0` counts as
 * gone only when kill says so (a permission or any other failure counts as alive).
 */
export function processGroupAlive(pgid: number, identity: BoundaryProcessRequest["identity"], fixedHelper = false): boolean {
  if (identity === "command" && uidSplitActive()) {
    // Fixed observational helper: setpriv execs only the kill applet with group-only
    // argv. It cannot write trees, refs or config and receives no epoch EX descriptor.
    const w = runnerCommand(fixedHelper ? "/bin/kill" : "kill", ["-0", `-${pgid}`]);
    const r = spawnSync(w.command, w.args, { env: fixedHelper ? { PATH: "/usr/bin:/bin", LC_ALL: "C" } : workerSpawnEnv(), stdio: ["ignore", "ignore", "pipe"], encoding: "utf8", ...(fixedHelper ? { timeout: 1_000 } : {}) });
    if (fixedHelper) {
      // Only the fixed BusyBox applet diagnostic for this exact group proves
      // absence. Wrapper, timeout and launch failures remain unknown/alive.
      return !(r.error === undefined && r.status === 1 &&
        String(r.stderr ?? "").trim() === `kill: can't kill pid -${pgid}: No such process`);
    }
    return !killProbeSaysGone(r.status, String(r.stderr ?? ""));
  }
  try {
    process.kill(-pgid, 0);
    return true;
  } catch (e) {
    return (e as NodeJS.ErrnoException).code !== "ESRCH";
  }
}

/**
 * Send `sig` to process group `pgid` and report whether delivery is CONFIRMED: true when the kernel
 * accepted it, or the group is already gone (nothing left to signal). A permission failure, a
 * failed runner-uid wrapper or any other error is NOT a confirmed delivery (kill(2) sends nothing
 * on EPERM). Under the uid split an identity-`command` group is signalled as the runner uid.
 */
export function signalProcessGroup(
  pgid: number,
  identity: BoundaryProcessRequest["identity"],
  sig: "SIGTERM" | "SIGKILL",
): boolean {
  if (identity === "command" && uidSplitActive()) {
    const w = runnerCommand("kill", [sig === "SIGTERM" ? "-TERM" : "-KILL", `-${pgid}`]);
    const r = spawnSync(w.command, w.args, { env: workerSpawnEnv(), stdio: ["ignore", "ignore", "pipe"], encoding: "utf8" });
    return r.status === 0 || killProbeSaysGone(r.status, String(r.stderr ?? ""));
  }
  try {
    process.kill(-pgid, sig);
    return true;
  } catch (e) {
    if ((e as NodeJS.ErrnoException).code === "ESRCH") return true;
    try {
      process.kill(pgid, sig); // best effort on the leader; the group itself was not signalled
    } catch {
      /* already gone */
    }
    return false;
  }
}

/** A `kill -0 -<pgid>` result means the group is GONE only on a clean "no such process"; exit 0,
 *  a permission failure, a spawn failure (null status) or any other error all count as alive. */
export function killProbeSaysGone(status: number | null, stderr: string): boolean {
  return status !== 0 && status !== null && /no such process/i.test(stderr);
}

/** SIGTERM → SIGKILL grace for a cancelled tick child. */
const DEFAULT_KILL_GRACE_MS = 2_000;
/** How often a leader-less process group is probed for remaining members. */
const GROUP_POLL_MS = 25;
/** After the group SIGKILL, how long to wait for the kernel to reap the group before reporting it. */
const GROUP_KILL_WAIT_MS = 2_000;

/** Presence + identity of one candidate lock path at a point in time. */
export interface LockStat {
  present: boolean;
  dev?: number;
  ino?: number;
}

/** A lock file a cancelled child held open, read from `/proc/<pid>/fd` just before its SIGKILL. */
interface HeldLock {
  path: string;
  dev: number;
  ino: number;
  pid: number;
}

/** A lock left behind that the spawner did NOT remove, with the evidence an operator needs. */
export interface RetainedLock {
  /** Absolute path of the lock file. */
  path: string;
  dev?: number;
  ino?: number;
  size?: number;
  mtimeMs?: number;
  /** What the pre-spawn snapshot recorded for this path (undefined = not a snapshot candidate). */
  preSpawn?: LockStat;
  /** Why it was kept: `foreign` (never held open by the child), `preexisting`, `inode_mismatch`,
   *  `no_proc_evidence` (/proc unreadable / not Linux), `not_snapshotted`, `unlink_failed`. */
  reason: string;
  /** The child's command class, e.g. `git fetch` — never its full argv (no paths, no credentials). */
  argvClass: string;
}

export interface LockReconcileResult {
  removed: string[];
  retained: RetainedLock[];
}

/** Test-only seams. Production passes none. */
export interface TickSpawnerTestHooks {
  /** Rewrite a request before it is spawned (e.g. swap a `git fetch` for a SIGTERM-ignoring
   *  sleeper). The rewritten argv[0] must still be absolute. */
  rewrite?: (request: BoundaryProcessRequest) => BoundaryProcessRequest;
  /** Observe every spawned child (pid + the ORIGINAL argv). */
  onSpawn?: (pid: number, argv: readonly string[]) => void;
  /** Runs at the start of a reconcile that has work to do (a cancelled child to reconcile), after
   *  every such child exited — lets a test replace a lock file between exit and the re-check. */
  beforeReconcile?: () => Promise<void>;
  /** Override the process-group liveness probe (return undefined to use the real one). Lets a test
   *  model a group that survives SIGKILL, which no real test process can do. */
  groupAlive?: (pgid: number) => boolean | undefined;
  /** Override the group signal's delivery result (return undefined to signal for real). */
  signalGroup?: (pgid: number, sig: "SIGTERM" | "SIGKILL") => boolean | undefined;
}

export interface TickSpawnerOptions {
  /** The tick's cancellation signal: every live child is terminated when it aborts, and no new
   *  child can be spawned after it. */
  signal: AbortSignal;
  /** The worker bare the tick mutates; its candidate lock paths are snapshotted per spawn. */
  barePath?: string;
  /** The run branch (for the nested `refs/uzi-runner/<branch>.lock` candidate). */
  branch?: string;
  log?: Logger;
  killGraceMs?: number;
  hooks?: TickSpawnerTestHooks;
}

interface Tracked {
  pid: number;
  argvClass: string;
  identity: BoundaryProcessRequest["identity"];
  exited: Promise<void>;
  isExited: () => boolean;
  /** Resolves once no member of the child's process group is left (or the bounded wait gave up). */
  groupGone: Promise<void>;
  /** Set when members of the group were still alive when the bounded wait gave up. */
  survived: boolean;
  /** Whether the last SIGKILL to the group was confirmed delivered. */
  killConfirmed: boolean;
  /** Give up on a leader that did not exit after its SIGKILL: settle it now as a survivor. */
  abandon: () => void;
  snapshot: Map<string, LockStat> | undefined;
  /** Set once the child was signalled because of a cancellation. */
  signalled: boolean;
  /** Set when SIGKILL was needed; `held` is the /proc evidence (undefined = unreadable). */
  killed: boolean;
  held: HeldLock[] | undefined;
  reconciled: boolean;
}

/** `git -C <dir> -c k=v fetch …` → `git fetch`; anything else → its executable basename. */
export function argvClass(argv: readonly string[]): string {
  const exe = path.basename(argv[0] ?? "");
  if (exe !== "git") return exe;
  for (let i = 1; i < argv.length; i++) {
    const a = argv[i]!;
    if (a === "-C" || a === "-c") {
      i++;
      continue;
    }
    if (a.startsWith("-")) continue;
    return `git ${a}`;
  }
  return "git";
}

function abortError(): Error {
  const e = new Error("mid-turn checkpoint tick cancelled");
  e.name = "AbortError";
  return e;
}

async function statLock(p: string): Promise<LockStat> {
  try {
    const st = await fs.stat(p);
    return { present: true, dev: st.dev, ino: st.ino };
  } catch {
    return { present: false };
  }
}

/** The candidate lock paths inside a worker bare the tick's children could leave behind. */
async function candidateLockPaths(barePath: string, branch: string | undefined): Promise<string[]> {
  const out = [
    path.join(barePath, "packed-refs.lock"),
    path.join(barePath, "config.lock"),
    path.join(barePath, "shallow.lock"),
  ];
  // `refs/uzi-runner/<branch>.lock` — a branch with slashes nests (agent/issue-7 →
  // refs/uzi-runner/agent/issue-7.lock), which path.join reproduces.
  if (branch) out.push(path.join(barePath, "refs", "uzi-runner", `${branch}.lock`));
  try {
    for (const name of await fs.readdir(path.join(barePath, "objects", "info"))) {
      if (name.endsWith(".lock")) out.push(path.join(barePath, "objects", "info", name));
    }
  } catch {
    /* absent objects/info: no candidates there */
  }
  return out;
}

/** Every pid whose process group is `pgid` (Linux /proc). Throws when /proc is unreadable. */
async function groupMembers(pgid: number): Promise<number[]> {
  const pids: number[] = [];
  for (const name of await fs.readdir("/proc")) {
    if (!/^\d+$/.test(name)) continue;
    try {
      const stat = await fs.readFile(`/proc/${name}/stat`, "utf8");
      // Fields after the parenthesised comm: state ppid pgrp …
      const rest = stat.slice(stat.lastIndexOf(")") + 2).split(" ");
      if (Number(rest[2]) === pgid) pids.push(Number(name));
    } catch {
      /* raced exit */
    }
  }
  return pids;
}

/**
 * A {@link BoundaryProcessRequest}-compatible spawner for one mid-turn checkpoint tick. Identity
 * `command` reproduces what `runGitAsRunner` does OUTSIDE a boundary scope (inside one GitCache
 * skips the `runnerCommand` wrapper, so the spawner applies it); `worker_pat` spawns directly as
 * the worker. argv[0] must be absolute (GitCache resolves it via resolveBoundaryExecutable).
 */
export class TickSpawner {
  private readonly live = new Set<Tracked>();
  private readonly all: Tracked[] = [];
  private readonly killGraceMs: number;
  private bareReal: string | undefined;

  constructor(private readonly opts: TickSpawnerOptions) {
    this.killGraceMs = opts.killGraceMs ?? DEFAULT_KILL_GRACE_MS;
  }

  /** The spawner bound to the tick signal (hand this to `withBoundaryProcessSpawner`). */
  readonly spawn = (request: BoundaryProcessRequest): Promise<BoundaryProcessHandle> =>
    this.spawnWith(request, []);

  /** A spawner whose children ALSO die when `signal` aborts (a sub-deadline such as the 60s secret
   *  scan). Its children are tracked by, and settled with, this spawner. */
  scoped(signal: AbortSignal): (request: BoundaryProcessRequest) => Promise<BoundaryProcessHandle> {
    return (request) => this.spawnWith(request, [signal]);
  }

  /** Every pid spawned so far (for tests / evidence). */
  pids(): number[] {
    return this.all.map((t) => t.pid);
  }

  /** Resolves once every child spawned so far has exited AND its whole process group is gone (or
   *  was reported via {@link survivors} after the bounded wait). */
  async settled(): Promise<void> {
    while (this.live.size > 0) {
      await Promise.all([...this.live].map((t) => t.groupGone));
    }
  }

  /** Process groups that still had live members when the bounded wait gave up. Settlement does not
   *  wait for them forever, so the caller must treat them as blocking the sink. */
  survivors(): SurvivingGroup[] {
    return this.all
      .filter((t) => t.survived)
      .map((t) => ({ pgid: t.pid, identity: t.identity, killConfirmed: t.killConfirmed }));
  }

  /**
   * Issue #4258: the lock paths a signalled, not-yet-reconciled child could have left behind, for a
   * caller whose {@link reconcileLocks} could not run. NON-mutating: it unlinks nothing and marks no
   * child reconciled, so a later reconcile still has its full evidence. The caller stats each path.
   */
  async unreconciledLockCandidates(): Promise<string[]> {
    const bare = this.opts.barePath;
    if (!bare) return [];
    const pending = this.all.filter((t) => !t.reconciled && t.signalled);
    if (pending.length === 0) return [];
    this.bareReal ??= await fs.realpath(bare).catch(() => bare);
    const toReal = (p: string): string =>
      this.bareReal && p.startsWith(bare) ? path.join(this.bareReal, p.slice(bare.length)) : p;
    const out = new Set<string>((await candidateLockPaths(bare, this.opts.branch)).map(toReal));
    for (const t of pending) for (const h of t.held ?? []) out.add(h.path);
    return [...out];
  }

  /** True when any child had to be signalled by a cancellation (so lock reconcile is due). */
  cancelledAny(): boolean {
    return this.all.some((t) => t.signalled);
  }

  private async spawnWith(
    request: BoundaryProcessRequest,
    extraSignals: AbortSignal[],
  ): Promise<BoundaryProcessHandle> {
    const deadline = request.timeoutMs === undefined ? undefined : new AbortController();
    if (request.timeoutMs !== undefined && (!Number.isFinite(request.timeoutMs) || request.timeoutMs <= 0)) {
      throw new Error("tick subprocess timeout must be positive and finite");
    }
    const signals = [this.opts.signal, ...extraSignals, ...(deadline ? [deadline.signal] : [])];
    if (signals.some((s) => s.aborted)) throw abortError();
    if (!path.isAbsolute(request.argv[0] ?? "")) {
      throw new Error("tick subprocess executable is not a trusted absolute path");
    }
    const snapshot = this.opts.barePath ? await this.snapshotLocks() : undefined;
    // The snapshot is async: re-check so no child starts after a cancellation.
    if (signals.some((s) => s.aborted)) throw abortError();
    const req = this.opts.hooks?.rewrite ? this.opts.hooks.rewrite(request) : request;
    const [exe, ...args] = req.argv;
    // issue #1597 M2: identity `command` = the runner uid, exactly as runGitAsRunner applies it
    // outside a scope (setpriv under the uid split, a passthrough single-uid). worker_pat = this uid.
    const wrapped = req.identity === "command" ? runnerCommand(exe!, args) : { command: exe!, args };
    // issue #2213: the quarantine latch may have been set during the lock-snapshot await above;
    // synchronous, immediately before the spawn, keyed on the credential in the child's env.
    assertNoCredentialedGitWhileQuarantined(req.env);
    const child: ChildProcess = spawn(wrapped.command, wrapped.args, {
      cwd: req.cwd,
      // issue #1783 (R4): a tick child is the worker's own op (it runs only while holding the
      // sink gate); the mark keeps a concurrent quiescence reap from attributing it to the run.
      // A runner-uid (`command`) child keeps the mark decision its caller made: runGitAsRunner
      // leaves a git that can run clone-configured code UNMARKED, and the spawner must not
      // re-mark it (a plant would inherit the nonce).
      env: req.identity === "command" && req.env[WORKER_SPAWN_ENV] === undefined
        ? unmarkedSpawnEnv(req.env)
        : workerSpawnEnv(req.env),
      detached: true,
      stdio: ["pipe", "pipe", "pipe"],
    });
    let timedOut = false;
    let timeoutTimer: ReturnType<typeof setTimeout> | undefined;
    let exitedFlag = false;
    let resolveExit!: () => void;
    const exited = new Promise<void>((r) => (resolveExit = r));
    let resolveGroup!: () => void;
    const groupGone = new Promise<void>((r) => (resolveGroup = r));
    const tracked: Tracked = {
      pid: child.pid ?? -1,
      argvClass: argvClass(request.argv),
      identity: req.identity,
      exited,
      isExited: () => exitedFlag,
      groupGone,
      survived: false,
      killConfirmed: false,
      abandon: () => undefined, // replaced below, once the group-wait latch exists
      snapshot,
      signalled: false,
      killed: false,
      held: undefined,
      reconciled: false,
    };
    let groupFailure: unknown;
    let rejectPrimary!: (error: Error) => void;
    const primary = new Promise<{ code: number; signal?: string }>((resolve, reject) => {
      rejectPrimary = reject;
      // Settlement is the whole GROUP: wait (bounded) for any member that outlived the leader.
      // Started once, from whichever of 'error' / 'exit' comes first; a spawn failure has no group.
      let groupWaitStarted = false;
      const startGroupWait = (): void => {
        if (groupWaitStarted) return;
        groupWaitStarted = true;
        const wait = child.pid === undefined ? Promise.resolve() : this.awaitGroupGone(tracked);
        void wait.catch((error: unknown) => {
          groupFailure = error;
          // Unknown cleanup is still a survivor: settlement must not unblock a sink.
          tracked.survived = true;
        }).finally(() => {
          this.live.delete(tracked);
          resolveGroup();
        });
      };
      tracked.abandon = (): void => {
        if (groupWaitStarted) return;
        groupWaitStarted = true;
        tracked.survived = true;
        rejectPrimary(new TickSubprocessSurvivedError());
        this.live.delete(tracked);
        resolveGroup();
      };
      child.once("error", (err) => {
        exitedFlag = true;
        resolveExit();
        startGroupWait();
        reject(err);
      });
      child.once("exit", (code, sig) => {
        exitedFlag = true;
        resolveExit();
        if (timedOut) reject(new Error("tick subprocess timed out"));
        else resolve({ code: code ?? (sig ? 128 : 1), ...(sig ? { signal: sig } : {}) });
        startGroupWait();
      });
    });
    const completed = (async (): Promise<{ code: number; signal?: string }> => {
      let terminal: { code: number; signal?: string } | undefined;
      let failure: unknown;
      try { terminal = await primary; } catch (error) { failure = error; }
      await groupGone;
      if (tracked.survived) throw new TickSubprocessSurvivedError();
      if (groupFailure !== undefined) throw groupFailure;
      if (failure !== undefined) throw failure;
      return tracked.signalled ? { ...terminal!, code: terminal!.code || -1 } : terminal!;
    })();
    completed.catch(() => undefined);
    let cancelPromise: Promise<void> | undefined;
    const cancel = (): Promise<void> => cancelPromise ??= (async () => {
      if (this.live.has(tracked)) await this.terminate(tracked);
      await completed;
    })();
    if (child.pid === undefined) {
      // A spawn failure (ENOENT/EACCES): 'error' fires; nothing to track or kill.
      return { stdin: child.stdin, stdout: child.stdout, stderr: child.stderr, completed, cancel };
    }
    this.live.add(tracked);
    this.all.push(tracked);
    if (deadline) {
      timeoutTimer = setTimeout(() => {
        timedOut = true;
        deadline.abort();
      }, request.timeoutMs);
      void groupGone.then(() => clearTimeout(timeoutTimer));
    }
    this.opts.hooks?.onSpawn?.(child.pid, request.argv);
    for (const s of signals) {
      const onAbort = (): void => { void cancel().catch(() => undefined); };
      s.addEventListener("abort", onAbort, { once: true });
      void groupGone.then(() => s.removeEventListener("abort", onAbort));
      if (s.aborted) onAbort();
    }
    return { stdin: child.stdin, stdout: child.stdout, stderr: child.stderr, completed, cancel };
  }

  private async snapshotLocks(): Promise<Map<string, LockStat>> {
    const snap = new Map<string, LockStat>();
    const bare = this.opts.barePath!;
    for (const p of await candidateLockPaths(bare, this.opts.branch)) snap.set(p, await statLock(p));
    return snap;
  }

  private groupAlive(t: Tracked): boolean {
    return this.opts.hooks?.groupAlive?.(t.pid) ?? processGroupAlive(t.pid, t.identity);
  }

  /** After the leader exited: wait for its group to empty. Members still alive after the grace are
   *  SIGKILLed; a group still alive {@link GROUP_KILL_WAIT_MS} after that is logged and marked
   *  `survived` instead of blocking settlement forever. */
  private async awaitGroupGone(t: Tracked): Promise<void> {
    const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));
    const graceEnd = Date.now() + this.killGraceMs;
    while (this.groupAlive(t) && Date.now() < graceEnd) await sleep(GROUP_POLL_MS);
    if (!this.groupAlive(t)) return;
    t.killConfirmed = this.signalGroup(t, "SIGKILL");
    const killEnd = Date.now() + GROUP_KILL_WAIT_MS;
    while (this.groupAlive(t) && Date.now() < killEnd) await sleep(GROUP_POLL_MS);
    if (!this.groupAlive(t)) return;
    t.survived = true;
    this.opts.log?.warn("mid-turn checkpoint: a tick child's process group outlived its leader and a SIGKILL", {
      pid: t.pid,
      argv_class: t.argvClass,
    });
  }

  /** Signal the child's group; true when delivery is confirmed (see {@link signalProcessGroup}). The
   *  worker cannot signal a runner-uid process directly (EPERM), so under the uid split the group is
   *  signalled as the runner uid, the same way killRunnerGroup reaps the agent tree. */
  private signalGroup(t: Tracked, sig: "SIGTERM" | "SIGKILL"): boolean {
    return this.opts.hooks?.signalGroup?.(t.pid, sig) ?? signalProcessGroup(t.pid, t.identity, sig);
  }

  private async terminate(t: Tracked): Promise<void> {
    if (!this.live.has(t) || t.signalled) return;
    t.signalled = true;
    this.signalGroup(t, "SIGTERM");
    let timer: ReturnType<typeof setTimeout> | undefined;
    await Promise.race([
      t.exited,
      new Promise<void>((r) => {
        timer = setTimeout(r, this.killGraceMs);
      }),
    ]);
    clearTimeout(timer);
    if (t.isExited()) {
      // The leader is gone; reap any straggler still in its group (ESRCH is swallowed).
      this.signalGroup(t, "SIGKILL");
      return;
    }
    // Survived SIGTERM: record which bare lock files the group holds open BEFORE the SIGKILL, so
    // ownership can be PROVEN afterwards (the fds vanish with the process).
    t.killed = true;
    t.held = await this.readHeldLocks(t.pid);
    t.killConfirmed = this.signalGroup(t, "SIGKILL");
    // Bounded: a leader whose SIGKILL was not delivered (EPERM, a failed runner-uid wrapper) or
    // that is stuck in the kernel would otherwise hold settlement, and with it the sink gate,
    // forever. It is settled as a survivor instead, which keeps the sink blocked in the runner.
    let killTimer: ReturnType<typeof setTimeout> | undefined;
    await Promise.race([
      t.exited,
      new Promise<void>((r) => {
        killTimer = setTimeout(r, GROUP_KILL_WAIT_MS);
      }),
    ]);
    clearTimeout(killTimer);
    if (t.isExited()) return;
    this.opts.log?.warn("mid-turn checkpoint: a cancelled tick child's leader did not exit after its SIGKILL", {
      pid: t.pid,
      argv_class: t.argvClass,
      kill_confirmed: t.killConfirmed,
    });
    t.abandon();
  }

  private async readHeldLocks(pgid: number): Promise<HeldLock[] | undefined> {
    const bare = this.opts.barePath;
    if (!bare || process.platform !== "linux") return undefined;
    try {
      this.bareReal ??= await fs.realpath(bare);
      const held: HeldLock[] = [];
      const members = await groupMembers(pgid);
      if (!members.includes(pgid)) return undefined;
      for (const pid of members) {
        const fdDir = `/proc/${pid}/fd`;
        const fds = await fs.readdir(fdDir);
        for (const fd of fds) {
          let target: string;
          try {
            target = await fs.readlink(`${fdDir}/${fd}`);
          } catch {
            continue;
          }
          if (!target.endsWith(".lock")) continue;
          if (!target.startsWith(this.bareReal + path.sep)) continue;
          try {
            const st = await fs.stat(`${fdDir}/${fd}`);
            held.push({ path: target, dev: st.dev, ino: st.ino, pid });
          } catch {
            /* fd closed meanwhile */
          }
        }
      }
      return held;
    } catch (err) {
      this.opts.log?.warn("mid-turn checkpoint: could not read /proc for a cancelled child", {
        pid: pgid,
        error: err instanceof Error ? err.message : String(err),
      });
      return undefined;
    }
  }

  /**
   * Reconcile the bare's lock files after cancelled children exited. MUST be called while holding
   * the per-bare lock (GitCache.withLock / withBareLock) and after {@link settled}. Idempotent: each
   * child is reconciled once. Returns what was removed and what was retained (with evidence).
   */
  async reconcileLocks(): Promise<LockReconcileResult> {
    const result: LockReconcileResult = { removed: [], retained: [] };
    const bare = this.opts.barePath;
    if (!bare) return result;
    if (this.opts.hooks?.beforeReconcile && this.all.some((t) => !t.reconciled && t.signalled && t.isExited())) {
      await this.opts.hooks.beforeReconcile();
    }
    const seen = new Set<string>();
    for (const t of this.all) {
      if (t.reconciled || !t.signalled || !t.isExited()) continue;
      t.reconciled = true;
      const snapshot = t.snapshot ?? new Map<string, LockStat>();
      this.bareReal ??= await fs.realpath(bare).catch(() => bare);
      // Held paths are realpaths; snapshot keys are barePath-relative joins. Normalise to realpath.
      const toReal = (p: string): string =>
        this.bareReal && p.startsWith(bare) ? path.join(this.bareReal, p.slice(bare.length)) : p;
      const realSnapshot = new Map<string, LockStat>();
      for (const [p, v] of snapshot) realSnapshot.set(toReal(p), v);
      const nowCandidates = (await candidateLockPaths(bare, this.opts.branch)).map(toReal);
      const paths = new Set<string>([...nowCandidates, ...(t.held ?? []).map((h) => h.path)]);
      for (const p of paths) {
        if (seen.has(p)) continue;
        const now = await fs.stat(p).catch(() => undefined);
        if (!now) continue; // nothing left at this path
        seen.add(p);
        const pre = realSnapshot.get(p);
        const evidence = (reason: string): RetainedLock => ({
          path: p,
          dev: now.dev,
          ino: now.ino,
          size: now.size,
          mtimeMs: now.mtimeMs,
          preSpawn: pre,
          reason,
          argvClass: t.argvClass,
        });
        if (pre === undefined) {
          result.retained.push(evidence("not_snapshotted"));
          continue;
        }
        if (pre.present) {
          // It existed before this child started: not the child's, not a cancellation artefact.
          // Keep it AND report it — it blocks the sink whoever made it; the runner only treats the
          // sink as blocked while the file still exists.
          result.retained.push(evidence("preexisting"));
          continue;
        }
        if (!t.killed) {
          // The child exited on SIGTERM (git cleans its own locks then): a new lock here is foreign.
          result.retained.push(evidence("foreign"));
          continue;
        }
        if (t.held === undefined) {
          result.retained.push(evidence("no_proc_evidence"));
          continue;
        }
        const held = t.held.find((h) => h.path === p);
        if (!held) {
          result.retained.push(evidence("foreign"));
          continue;
        }
        if (held.dev !== now.dev || held.ino !== now.ino) {
          result.retained.push(evidence("inode_mismatch"));
          continue;
        }
        try {
          await fs.unlink(p);
          result.removed.push(p);
        } catch {
          result.retained.push(evidence("unlink_failed"));
        }
      }
    }
    return result;
  }
}
