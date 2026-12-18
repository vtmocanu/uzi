import { describe, it } from "node:test";
import { Outbox } from "../src/outbox.js";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";
import net from "node:net";
import { execFileSync } from "node:child_process";
import { GitCache, ForeignCaptureBlockedError, CapturePathMismatchError } from "../src/git.js";
import { latchResidueQuarantine, resetResidueQuarantineForTests } from "../src/residue-quarantine.js";
import type { Logger } from "../src/log.js";
import { RequestError } from "../src/client.js";
import { type ExecutorFactory } from "../src/runner.js";
import { Hash, randomUUID } from "node:crypto";
import { formatAttemptId } from "../src/attempt-path.js";
import type { AttemptSeedOptions } from "../src/git.js";
import type { QuiesceRunOutcome, QuiesceRunRequest } from "../src/run-quiescence.js";
import { nullLogger, noProofReseed } from "./helpers.js";
import {
  api,
  client,
  fakeGitlab,
  fx,
  git,
  gitlabClaim,
  homeDir,
  installHarness,
  runnerWith,
  worktreeDirFor,
} from "./runner-harness.js";
import { listenUnix, shortUnixSocket } from "./unix-socket.js";

// issue #1315 — atomic runner-clone RELEASE (retireRunnerClone). The terminal cleanup
// bug was non-atomic: a recursive `fs.rm` racing a `git maintenance`/`fsmonitor` daemon
// threw ENOTEMPTY, the journal-clear never ran, and a later foreign run wedged forever.
// The fix renames the clone to a worker-only holding location (rename(2) beats the race)
// and only THEN clears the journal. These tests pin the guard classification, the
// runner's owner-probe-and-dispose, and every fail-closed edge of retireRunnerClone.

installHarness();

describe("verified successor retirement", () => {
  function command(repo: string, ...args: string[]): string {
    return execFileSync("git", ["-C", repo, ...args], { env: GIT_ENV, encoding: "utf8", stdio: "pipe" }).trim();
  }

  async function seedCompleted(predecessorCount = 2) {
    const owner = randomUUID(), key = "issue-2512", branch = "agent/issue-2512";
    const bare = await git.ensureClone(fx.originPath);
    fs.chmodSync(path.dirname(bare), 0o700);
    fs.chmodSync(bare, 0o700);
    const initial = await git.createOrAttachRunnerClone(bare, 2512, noProofReseed, owner);
    await git.markRecoveryCapture(bare, initial.path, branch, owner);
    fs.writeFileSync(path.join(initial.path, "predecessor.txt"), "original dirty bytes\n");
    const tip = command(initial.path, "rev-parse", "HEAD");
    let source: import("../src/recovery-progress.js").RecoverySource = { runId: owner, clonePath: initial.path };
    const bytes = new Map([[initial.path, "original dirty bytes\n"]]);
    // Real completed adoptions exercise retention of the entire predecessor set.
    for (let n = 1; n <= predecessorCount; n++) {
      const reservation = await git.reserveRecoveryIteration(bare, branch, key, source, 1);
      await git.recordRecoveryCapture(bare, branch, key, source, reservation.attempts, tip);
      const attemptId = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 2, n.toString(16).padStart(16, "0"));
      const successor = await git.prepareRecoverySuccessor(bare, branch, key, source, reservation.attempts, attemptId);
      source = await git.completeRecoveryEpisode(bare, branch, key,
        { runId: owner, clonePath: successor.path, attemptId },
        { settled: true, processedEvents: 1, attemptId });
      const dirty = n === predecessorCount ? "successor bytes\n" : `intermediate ${n} dirty bytes\n`;
      bytes.set(successor.path, dirty);
      fs.writeFileSync(path.join(successor.path, "predecessor.txt"), dirty);
    }
    const expected = JSON.parse(command(bare, "config", "--get", `uzi-recovery.${branch}.clone`)) as import("../src/git.js").RecoveryJournalEntry;
    assert.equal(expected.retainedSources!.length, predecessorCount);
    const ownership = new Map(expected.retainedSources!.map(src => {
      const st = fs.statSync(src.clonePath);
      return [src.clonePath, { uid: st.uid, gid: st.gid }];
    }));
    const opts = { discard: true, attemptId: expected.attemptId!,
      verifiedSuccessor: { key, generation: 2, expected, acknowledged: async () => true } };
    const ledger = () => command(bare, "config", "--get-all", `uzi-attempts.${branch}.entry`).split("\n")
      .map(raw => JSON.parse(raw) as { attemptId: string; state: string; clonePath: string });
    return { bare, branch, key, owner, expected, opts, ledger, tip, bytes, ownership,
      pin: `refs/uzi-recovery-episode/${owner}/${tip}`,
      retire: () => git.retireRunnerClone(bare, expected.clonePath, branch, owner, opts) };
  }

  it("process proof revoked during FINAL acknowledgement retains the successor and journal", async () => {
    const s = await seedCompleted();
    let live = true;
    const entered = proofEvent();
    const release = proofEvent();
    s.opts.verifiedSuccessor.acknowledged = async () => { entered.resolve(); await release.promise; return true; };
    const retirement = git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, {
      ...s.opts, processProof: () => live,
    });
    const rejected = assert.rejects(retirement, /process proof revoked/);
    await entered.promise;
    live = false;
    release.resolve();
    await rejected;
    assert.equal(fs.readFileSync(path.join(s.expected.clonePath, "predecessor.txt"), "utf8"), "successor bytes\n");
    assert.deepEqual(JSON.parse(command(s.bare, "config", "--get", `uzi-recovery.${s.branch}.clone`)), s.expected);
  });

  for (const exdev of [false, true]) for (const failedRestore of [false, true]) for (const seam of ["postmove checkSuccessor acknowledgement", "final acknowledgement", "final physical check"] as const) {
    if (failedRestore && seam !== "postmove checkSuccessor acknowledgement") continue;
    it(`normal verified successor revocation at ${seam} restores move-time anchor EXDEV=${exdev} failedRestore=${failedRestore}`, async (t) => {
      const s = await seedCompleted();
      let live = true, injected = false, movedTo: string | undefined, moveJournal = "", moveLedger = "";
      const moves: string[][] = [], disposals: string[] = [];
      const raw = (key: string) => command(s.bare, "config", "--get-all", key);
      const journalKey = `uzi-recovery.${s.branch}.clone`, ledgerKey = `uzi-attempts.${s.branch}.entry`;
      const rename = fsp.rename.bind(fsp), rm = fsp.rm.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        const from = String(args[0]), to = String(args[1]);
        if (from === s.expected.clonePath && exdev && path.dirname(to) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        if (from === s.expected.clonePath) { moveJournal = raw(journalKey); moveLedger = raw(ledgerKey); }
        if (failedRestore && from === movedTo && to === s.expected.clonePath)
          throw Object.assign(new Error("restore denied"), { code: "EACCES" });
        await rename(...args);
        if (from === s.expected.clonePath) movedTo = to;
        if (from === s.expected.clonePath || to === s.expected.clonePath) moves.push([from, to]);
      });
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (args[1]?.recursive) disposals.push(String(args[0]));
        return rm(...args);
      });
      const revoke = () => {
        assert.ok(movedTo);
        assert.equal(fs.existsSync(s.expected.clonePath), false, "canonical is actually absent at revocation");
        injected = true; live = false;
      };
      let postmoveAcknowledgements = 0;
      s.opts.verifiedSuccessor.acknowledged = async () => {
        if (movedTo && !injected && ++postmoveAcknowledgements === (seam === "postmove checkSuccessor acknowledgement" ? 1 : 2)) {
          if (seam !== "final physical check") { await Promise.resolve(); revoke(); }
        }
        return true;
      };
      const physical = git.hasPhysicalTerminalProtection.bind(git);
      t.mock.method(git, "hasPhysicalTerminalProtection", async (owner: string) => {
        const result = await physical(owner);
        if (seam === "final physical check" && postmoveAcknowledgements === 2 && !injected) revoke();
        return result;
      });
      await assert.rejects(git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, {
        ...s.opts, processProof: () => live,
      }), /process proof revoked/);
      assert.equal(injected, true);
      assert.ok(movedTo);
      if (failedRestore) {
        assert.deepEqual(moves, [[s.expected.clonePath, movedTo]]);
        assert.equal(fs.existsSync(s.expected.clonePath), false);
        assert.equal(fs.readFileSync(path.join(movedTo, "predecessor.txt"), "utf8"), "successor bytes\n");
        assert.equal(command(movedTo, "rev-parse", "HEAD"), s.tip);
        const held = JSON.parse(raw(journalKey)) as import("../src/git.js").RecoveryJournalEntry;
        const before = JSON.parse(moveJournal) as import("../src/git.js").RecoveryJournalEntry;
        assert.equal(held.clonePath, before.clonePath, "predecessor anchor stays in place");
        assert.deepEqual(held.retainedSources?.slice(0, -1), before.retainedSources);
        assert.equal(held.retainedSources?.at(-1)?.clonePath, movedTo);
        const fresh = new GitCache(fx.dataDir, nullLogger());
        const inventory = await fresh.inspectRetainedSources({ barePath: s.bare, isLivePath: () => false });
        assert.ok(inventory.sources.some(r => r.sources.some(p => p.clonePath === movedTo)),
          "fresh inspection discovers holding source alongside its retained predecessors");
        for (const predecessor of s.expected.retainedSources!)
          assert.equal(fs.readFileSync(path.join(predecessor.clonePath, "predecessor.txt"), "utf8"), s.bytes.get(predecessor.clonePath));
        assert.equal(command(s.bare, "rev-parse", s.pin), s.tip);
        assert.equal(raw(ledgerKey), moveLedger);
        assert.deepEqual(disposals, []);
        return;
      }
      assert.deepEqual(moves, [[s.expected.clonePath, movedTo], [movedTo, s.expected.clonePath]]);
      assert.equal(raw(journalKey), moveJournal, "restore the exact predecessor anchor at move time");
      assert.equal(raw(ledgerKey), moveLedger, "restore every raw ledger value in order");
      assert.equal(fs.readFileSync(path.join(s.expected.clonePath, "predecessor.txt"), "utf8"), "successor bytes\n");
      assert.equal(command(s.expected.clonePath, "rev-parse", "HEAD"), s.tip);
      assert.deepEqual(disposals, []);
      await assertPredecessors(s, true);
    });
  }

  // Issue #5162 (C7), 18c: a Claude-harness retire carries no `processProof`; the verified successor's own `open` callback
  // is observed at every mutation boundary and takes the same revocation rollback. Each closing seam, with and without a
  // cross-device move, leaves the clone back at its canonical path, the anchored journal and the ledger as at the move,
  // and nothing disposed; the control keeps `open` true and retires.
  for (const exdev of [false, true]) {
    for (const seam of ["post-ack ledger read", "final acknowledgement", "ledger append", "fault after the move"] as const) {
      it(`18c: open closing at the ${seam} restores the clone, anchored journal and ledger EXDEV=${exdev}`, async (t) => {
        const s = await seedCompleted();
        let open = true, injected = false, movedTo: string | undefined, moveJournal = "", moveLedger = "";
        const moves: string[][] = [], disposals: string[] = [];
        const journalKey = `uzi-recovery.${s.branch}.clone`, ledgerKey = `uzi-attempts.${s.branch}.entry`;
        const raw = (key: string) => command(s.bare, "config", "--get-all", key);
        const rename = fsp.rename.bind(fsp), rm = fsp.rm.bind(fsp);
        t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
          const from = String(args[0]), to = String(args[1]);
          if (from === s.expected.clonePath && exdev && path.dirname(to) === holdingRoot())
            throw Object.assign(new Error("cross device"), { code: "EXDEV" });
          if (from === s.expected.clonePath) { moveJournal = raw(journalKey); moveLedger = raw(ledgerKey); }
          await rename(...args);
          if (from === s.expected.clonePath) movedTo = to;
          if (from === s.expected.clonePath || to === s.expected.clonePath) moves.push([from, to]);
        });
        t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
          if (args[1]?.recursive) disposals.push(String(args[0]));
          return rm(...args);
        });
        const close = (): void => {
          assert.ok(movedTo);
          assert.equal(fs.existsSync(s.expected.clonePath), false, "canonical is actually absent when the authority closes");
          injected = true; open = false;
        };
        let postmoveAcknowledgements = 0;
        s.opts.verifiedSuccessor.acknowledged = async () => {
          if (movedTo && !injected) {
            postmoveAcknowledgements++;
            if ((seam === "post-ack ledger read" && postmoveAcknowledgements === 1) ||
                (seam === "final acknowledgement" && postmoveAcknowledgements === 2)) { await Promise.resolve(); close(); }
          }
          return true;
        };
        (s.opts.verifiedSuccessor as { open?: () => boolean }).open = () => open;
        if (seam === "ledger append") {
          // A verified successor never clears the anchored journal, so the boundary after the move that writes is the
          // `retired` ledger append: the authority closes right after it lands.
          const seamed = git as unknown as { runGit: (...a: unknown[]) => Promise<unknown> };
          const runGit = seamed.runGit.bind(git);
          t.mock.method(seamed, "runGit", async (...a: unknown[]) => {
            const out = await runGit(...a);
            const args = a[1];
            if (!injected && movedTo && Array.isArray(args) && args[0] === "config" && args[2] === "--add" && args[3] === ledgerKey) close();
            return out;
          });
        }
        if (seam === "fault after the move") {
          const physical = git.hasPhysicalTerminalProtection.bind(git);
          t.mock.method(git, "hasPhysicalTerminalProtection", async (owner: string) => {
            if (movedTo && postmoveAcknowledgements >= 2 && !injected) { close(); throw new Error("injected protection read failure"); }
            return physical(owner);
          });
        }
        await assert.rejects(git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, { ...s.opts }),
          seam === "fault after the move" ? /injected protection read failure/ : /verified successor retirement authority closed/);
        assert.equal(injected, true, "the authority closed at the seam");
        assert.ok(movedTo);
        assert.deepEqual(moves, [[s.expected.clonePath, movedTo], [movedTo, s.expected.clonePath]], "moved out and back");
        assert.equal(raw(journalKey), moveJournal, "restore the exact anchored journal at move time");
        assert.equal(raw(ledgerKey), moveLedger, "restore every raw ledger value in order");
        assert.equal(fs.readFileSync(path.join(s.expected.clonePath, "predecessor.txt"), "utf8"), "successor bytes\n");
        assert.equal(command(s.expected.clonePath, "rev-parse", "HEAD"), s.tip);
        assert.deepEqual(disposals, [], "nothing is disposed");
        await assertPredecessors(s, true);
      });
    }

    it(`18c (control): an open callback that stays true retires the successor EXDEV=${exdev}`, async (t) => {
      const s = await seedCompleted();
      let checks = 0;
      (s.opts.verifiedSuccessor as { open?: () => boolean }).open = () => { checks++; return true; };
      const rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        if (exdev && String(args[0]) === s.expected.clonePath && path.dirname(String(args[1])) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        return rename(...args);
      });
      await git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, { ...s.opts });
      assert.ok(checks > 0, "open is observed at the mutation boundaries");
      assert.equal(fs.existsSync(s.expected.clonePath), false, "the successor is retired");
      const anchored = JSON.parse(command(s.bare, "config", "--get", `uzi-recovery.${s.branch}.clone`)) as import("../src/git.js").RecoveryJournalEntry;
      assert.equal(anchored.clonePath, s.expected.retainedSources![0]!.clonePath, "the journal stays anchored on the first predecessor");
      assert.equal(s.ledger().at(-1)!.state, "retired");
    });
  }

  type Seed = Awaited<ReturnType<typeof seedCompleted>>;
  async function assertPredecessors(s: Seed, anchored: boolean) {
    const fresh = new GitCache(fx.dataDir, nullLogger());
    const discovery = await fresh.discoverRetainedRecovery(fx.originPath, s.branch, s.key, s.owner);
    assert.ok(discovery, "fresh cache discovers retained custody");
    const identity = ({ runId, clonePath, attemptId, restoreTip }: import("../src/recovery-progress.js").RecoverySource) =>
      ({ runId, clonePath, ...(attemptId === undefined ? {} : { attemptId }), ...(restoreTip === undefined ? {} : { restoreTip }) });
    const sources = [discovery.journal, ...(discovery.journal.retainedSources ?? [])]
      .map(identity).filter((src, i, all) => all.findIndex(other => JSON.stringify(other) === JSON.stringify(src)) === i);
    if (anchored) {
      assert.equal(discovery.journal.clonePath, s.expected.retainedSources![0]!.clonePath);
      assert.deepEqual(sources, s.expected.retainedSources!.map(identity));
      const [first, second, third] = s.expected.retainedSources!;
      const persistedRetained = new Map([[1, [first!]], [2, [second!]], [3, [second!, third!]]])
        .get(s.expected.retainedSources!.length);
      assert.deepEqual(JSON.parse(command(s.bare, "config", "--get", `uzi-recovery.${s.branch}.clone`)),
        { ...first!, retainedSources: persistedRetained });
      assert.equal(Object.hasOwn(discovery.journal, "recovery"), false);
    } else assert.deepEqual(discovery.journal, s.expected);
    for (const predecessor of s.expected.retainedSources!) {
      assert.equal(fs.readFileSync(path.join(predecessor.clonePath, "predecessor.txt"), "utf8"),
        s.bytes.get(predecessor.clonePath));
      const st = fs.statSync(predecessor.clonePath);
      assert.deepEqual({ uid: st.uid, gid: st.gid }, s.ownership.get(predecessor.clonePath));
      if (predecessor.restoreTip) assert.equal(predecessor.restoreTip, s.tip);
      assert.equal(command(predecessor.clonePath, "rev-parse", "HEAD"), s.tip);
      assert.equal(await fresh.classifyOwnerClonePath(s.bare, s.branch, s.key, s.owner, predecessor.clonePath),
        predecessor.attemptId ? "attempt" : "canonical");
    }
    assert.equal(command(s.bare, "rev-parse", s.pin), s.tip);
  }

  for (const count of [1, 3]) for (const shape of ["recovery", "retainedSources", "both"] as const) {
    for (const helper of [false, true]) {
      it(`completion predecessor refusal count=${count} shape=${shape} helper=${helper}`, async (t) => {
        const s = await seedCompleted(count);
        const journal = { ...s.expected };
        if (shape !== "retainedSources") journal.recovery = { version: 1,
          source: s.expected.retainedSources![0]!, attempts: 1, startedAt: 0, deadline: 300000,
          backoffMs: 0, stage: "ready-for-model", restoreTip: s.tip,
          successor: { runId: s.owner, clonePath: s.expected.clonePath, attemptId: s.opts.attemptId, restoreTip: s.tip } };
        if (shape === "recovery") delete journal.retainedSources;
        command(s.bare, "config", `uzi-recovery.${s.branch}.clone`, JSON.stringify(journal));
        if (helper) {
          command(s.bare, "config", "--add", `uzi-attempts.${s.branch}.entry`, JSON.stringify({
            attemptId: s.opts.attemptId, runId: s.owner, clonePath: s.expected.clonePath, state: "retired" }));
          await fsp.rm(s.expected.clonePath, { recursive: true });
          assert.equal(fs.existsSync(s.expected.clonePath), false);
          assert.equal(s.ledger().at(-1)!.state, "retired");
        }
        const before = fs.readFileSync(path.join(s.bare, "config"));
        const descriptors = s.expected.retainedSources!.map(src => fs.statSync(src.clonePath));
        let moves = 0;
        const rename = fsp.rename.bind(fsp);
        t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => { moves++; return rename(...args); });
        if (helper) assert.equal(await git.completionSourceAlreadyRetired(s.bare, s.branch, s.owner,
          s.expected.clonePath, s.opts.attemptId), false);
        else await assert.rejects(git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, {
          discard: true, attemptId: s.opts.attemptId, completionSource: { expectedHead: s.tip, canDelete: () => true },
        }), /recovery sources require explicit verified disposition/);
        assert.equal(moves, 0);
        assert.deepEqual(fs.readFileSync(path.join(s.bare, "config")), before, "journal, ledger and descriptors are byte-identical");
        for (const [i, src] of s.expected.retainedSources!.entries()) {
          assert.equal(fs.readFileSync(path.join(src.clonePath, "predecessor.txt"), "utf8"), s.bytes.get(src.clonePath));
          assert.equal(fs.statSync(src.clonePath).ino, descriptors[i]!.ino);
        }
        if (!helper) assert.equal(fs.readFileSync(path.join(s.expected.clonePath, "predecessor.txt"), "utf8"), "successor bytes\n");
        assert.equal(command(s.bare, "rev-parse", s.pin), s.tip);
      });
    }
  }

  it("dual retirement authority refuses before mutation", async (t) => {
    const s = await seedCompleted();
    const before = fs.readFileSync(path.join(s.bare, "config"));
    let calls = 0;
    s.opts.verifiedSuccessor.acknowledged = async () => { calls++; return true; };
    t.mock.method(fsp, "rename", async () => { throw new Error("unexpected move"); });
    await assert.rejects(git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, {
      ...s.opts, completionSource: { expectedHead: s.tip, canDelete: () => true },
    }), /retirement authorities are mutually exclusive/);
    assert.equal(calls, 0);
    assert.deepEqual(fs.readFileSync(path.join(s.bare, "config")), before);
    await assertPredecessors(s, false);
  });

  // issue #4263 M2: the verified successor's EXDEV retire writes a retirement scratch binding (class verified_successor).
  function bindingSeams(t: import("node:test").TestContext, over: { step?: (step: string) => void; split?: boolean }): void {
    const seam = git as unknown as { retireBindingStepSeam?: unknown; retentionDeleteSeam?: unknown };
    const saved = { step: seam.retireBindingStepSeam, split: seam.retentionDeleteSeam };
    if (over.step) seam.retireBindingStepSeam = over.step;
    if (over.split !== undefined) seam.retentionDeleteSeam = { split: over.split };
    t.after(() => { seam.retireBindingStepSeam = saved.step; seam.retentionDeleteSeam = saved.split; });
    const rename = fsp.rename.bind(fsp);
    t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
      if (String(args[1]).startsWith(holdingRoot())) throw Object.assign(new Error("cross device"), { code: "EXDEV" });
      return rename(...args);
    });
  }
  const retireClassed = (s: Awaited<ReturnType<typeof seedCompleted>>) => git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner,
    { ...s.opts, dispositionClass: "verified_successor" });
  const retireBindings = (bare: string): string[] => {
    try { return command(bare, "config", "--local", "--get-regexp", "^uzi-retire-scratch\\.").split("\n").filter(Boolean); } catch { return []; }
  };

  for (const fault of ["intent-write", "intent-sync"] as const) {
    it(`verified successor ${fault} failure keeps the canonical successor, ledger and predecessors; no parent remains`, async (t) => {
      const s = await seedCompleted();
      bindingSeams(t, { step: step => { if (step === fault) throw new Error(`injected ${fault}`); } });
      const journalKey = `uzi-recovery.${s.branch}.clone`;
      const before = { ledger: s.ledger() };
      await assert.rejects(retireClassed(s), new RegExp(`injected ${fault}`));
      // The predecessor anchor is written before the move (and before the scratch parent exists), so the journal is the
      // anchored form, exactly as after any later pre-move failure; it was not cleared and names the first predecessor.
      const anchored = JSON.parse(command(s.bare, "config", "--get", journalKey)) as import("../src/git.js").RecoveryJournalEntry;
      assert.equal(anchored.clonePath, s.expected.retainedSources![0]!.clonePath);
      assert.deepEqual(s.ledger(), before.ledger);
      assert.equal(fs.readFileSync(path.join(s.expected.clonePath, "predecessor.txt"), "utf8"), "successor bytes\n");
      assert.deepEqual(fs.readdirSync(runnerRoot()).filter(n => n.startsWith(".retire-")), []);
      for (const src of s.expected.retainedSources!)
        assert.equal(fs.readFileSync(path.join(src.clonePath, "predecessor.txt"), "utf8"), s.bytes.get(src.clonePath));
    });
  }

  it("verified successor on a simulated split leaves its binding at intent and the parent in place", async (t) => {
    const s = await seedCompleted();
    bindingSeams(t, { split: true });
    await retireClassed(s);
    const rows = retireBindings(s.bare);
    assert.equal(rows.length, 1);
    const raw = rows[0]!.slice(rows[0]!.indexOf(" ") + 1);
    const parsed = JSON.parse(raw) as { class: string; phase: string; attemptId: string };
    assert.deepEqual([parsed.class, parsed.phase, parsed.attemptId], ["verified_successor", "intent", s.opts.attemptId]);
    assert.equal(fs.readdirSync(runnerRoot()).filter(n => n.startsWith(".retire-")).length, 1, "the parent is not disposed in process");
    assert.equal(s.ledger().at(-1)!.state, "retired");
  });

  // C-prime (#4263 [7]): the verified successor's split retire never writes `settled`.
  it("C-prime: a split verified_successor retire with a valid proof never reaches a settle step and stays intent", async (t) => {
    const s = await seedCompleted();
    const seen: string[] = [];
    bindingSeams(t, { split: true, step: step => { seen.push(String(step)); } });
    await retireClassed(s);
    assert.ok(seen.includes("config-sync"), "the retire ran to its last binding step");
    assert.deepEqual(seen.filter(n => n.startsWith("settle")), [], "no step whose name starts with settle");
    const rows = retireBindings(s.bare);
    assert.equal(rows.length, 1);
    const parsed = JSON.parse(rows[0]!.slice(rows[0]!.indexOf(" ") + 1)) as { phase: string };
    assert.equal(parsed.phase, "intent");
    assert.equal(fs.readdirSync(runnerRoot()).filter(n => n.startsWith(".retire-")).length, 1, "the parent is present");
  });

  for (const drift of ["journal", "ledger", "identity"] as const) {
    it(`mid-await ${drift} drift refuses verified successor before move`, async (t) => {
      const s = await seedCompleted();
      let changed = false, moves = 0;
      const rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => { moves++; return rename(...args); });
      s.opts.verifiedSuccessor.acknowledged = async () => {
        const current = JSON.parse(command(s.bare, "config", "--get", `uzi-recovery.${s.branch}.clone`)) as import("../src/git.js").RecoveryJournalEntry;
        // Drift on the final acknowledgement, after predecessor anchoring: earlier
        // checks cannot substitute for checkSuccessor revalidation after this await.
        if (!changed && current.clonePath === s.expected.retainedSources![0]!.clonePath) {
          changed = true;
          if (drift === "ledger") command(s.bare, "config", "--add", `uzi-attempts.${s.branch}.entry`,
            JSON.stringify({ attemptId: s.opts.attemptId, runId: s.owner, clonePath: s.expected.clonePath, state: "retired" }));
          else command(s.bare, "config", `uzi-recovery.${s.branch}.clone`, JSON.stringify(drift === "journal"
            ? { ...current, retainedSources: [] }
            : { ...current, runId: randomUUID() }));
        }
        return true;
      };
      await assert.rejects(s.retire(), /changed|identity/);
      assert.equal(changed, true);
      assert.equal(moves, 0);
      assert.ok(fs.existsSync(s.expected.clonePath));
      for (const src of s.expected.retainedSources!)
        assert.equal(fs.readFileSync(path.join(src.clonePath, "predecessor.txt"), "utf8"), s.bytes.get(src.clonePath));
      assert.equal(command(s.bare, "rev-parse", s.pin), s.tip);
    });
  }

  for (const exdev of [false, true]) {
    it(`verified successor releases bare lock during paused disposal EXDEV=${exdev}`, async (t) => {
      const s = await seedCompleted();
      let enter!: () => void, release!: () => void;
      const entered = new Promise<void>(resolve => { enter = resolve; });
      const barrier = new Promise<void>(resolve => { release = resolve; });
      const remove = fsp.rm.bind(fsp), rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        if (exdev && String(args[0]) === s.expected.clonePath && String(args[1]).startsWith(holdingRoot()))
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        return rename(...args);
      });
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (String(args[0]).startsWith(holdingRoot()) || path.basename(String(args[0])).startsWith(".retire-")) {
          enter(); await barrier;
        }
        return remove(...args);
      });
      const retiring = s.retire();
      let competitor: Promise<void> | undefined;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const bounded = <T,>(promise: Promise<T>) => Promise.race([promise, new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new Error("bare operation/disposal did not settle")), 5000);
      })]).finally(() => clearTimeout(timer));
      try {
        await bounded(entered);
        competitor = (async () => {
          assert.ok(await git.terminalRetainedSnapshot(s.bare, s.branch, s.key, s.expected.retainedSources![0]!));
        })();
        await bounded(competitor);
        assert.equal(fs.existsSync(s.expected.clonePath), false);
        release(); await bounded(retiring);
      } finally {
        release(); clearTimeout(timer);
        await bounded(Promise.allSettled([retiring, ...(competitor ? [competitor] : [])]));
      }
    });
  }

  for (const predecessorCount of [1, 2, 3]) for (const exdev of [false, true]) {
    it(`covering FINAL retires successor and ledger, preserving predecessors and pins (predecessors=${predecessorCount}, EXDEV=${exdev})`, async (t) => {
      const s = await seedCompleted(predecessorCount);
      const rename = fsp.rename.bind(fsp);
      let moves = 0;
      t.mock.method(fsp, "rename", async (...[from, to]: Parameters<typeof fsp.rename>) => {
        if (String(from) === s.expected.clonePath) {
          moves++;
          if (exdev && String(to).startsWith(holdingRoot())) throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        }
        return rename(from, to);
      });
      await s.retire();
      assert.equal(moves, exdev ? 2 : 1);
      assert.equal(fs.existsSync(s.expected.clonePath), false);
      assert.equal(s.ledger().filter(e => e.attemptId === s.opts.attemptId).at(-1)!.state, "retired");
      assert.equal(fs.readdirSync(holdingRoot()).length, 0);
      assert.equal(fs.readdirSync(runnerRoot()).filter(name => name.startsWith(".retire-")).length, 0);
      const primary = s.expected.retainedSources![0]!;
      const snapshot = await git.terminalRetainedSnapshot(s.bare, s.branch, s.key, primary);
      assert.ok(snapshot, "terminalRetainedSnapshot preserves completed predecessor custody");
      assert.deepEqual(snapshot.paths, s.expected.retainedSources!.map(src => src.clonePath));
      await assertPredecessors(s, true);

      api.setOwnershipNotOwned(s.owner);
      api.setOrphanClassification(s.owner, {
        status: "completed", repo_id: "r1", kind: "issue", issue_iid: 2512,
        branch: null, pipeline_ref: null, pipeline_id: null,
      });
      const claimant = randomUUID();
      const proofs: QuiesceRunRequest[] = [];
      let entered = false;
      let entryError: unknown;
      const factory: ExecutorFactory = () => ({
        homeDir: path.join(homeDir, claimant),
        executor: { run: async () => {
          entered = true;
          try {
            assert.equal(readJournal(s.bare, s.branch)?.runId, claimant);
            const protectedRecord = JSON.parse(command(s.bare, "config", "--get", `uzi-retained.${s.owner}.journal`));
            assert.deepEqual(protectedRecord, { version: 1, branch: s.branch, key: s.key, journal: JSON.parse(JSON.stringify(snapshot.journal)) });
            const activeInventory = await new GitCache(fx.dataDir, nullLogger()).readInventoryCloneHeads(s.bare, s.owner);
            assert.equal(activeInventory.kind, "verified");
            if (activeInventory.kind === "verified") {
              assert.deepEqual(activeInventory.heads, [s.tip]);
              assert.deepEqual(activeInventory.clones.map(src => src.clonePath), snapshot.paths);
            }
          } catch (error) {
            entryError = error;
            throw error;
          }
          throw new Error("stop at new model entry");
        } },
      });
      const runner = runnerWith(factory, fakeGitlab().gitlab, undefined, nullLogger(), {
        recoveryRetryMs: 5,
        quiesceRun: async req => {
          proofs.push(req);
          if (req.site === "orphan_reclaim") {
            assert.equal(s.ledger().filter(e => e.attemptId === s.opts.attemptId).at(-1)!.state, "retired");
          }
          return { process: { state: "quiescent", processes: [], killed: [], detail: "fixture proof" },
            docker: { state: "not_wired", removed: [], detail: "" } };
        },
      });
      await runner.execute(gitlabClaim(2512, { run_id: claimant }));
      assert.equal(entered, true, "new run enters after real runner canonical reclamation");
      assert.equal(entryError, undefined, "protected descriptor and fresh inventory survive newer active run");
      const reclaim = proofs.filter(req => req.site === "orphan_reclaim");
      assert.equal(reclaim.length, 1);
      assert.equal(reclaim[0]!.mode, "capture");
      assert.deepEqual(reclaim[0]!.targetPaths, snapshot.paths);
      const protectedRecord = JSON.parse(command(s.bare, "config", "--get", `uzi-retained.${s.owner}.journal`));
      assert.deepEqual(protectedRecord.journal, JSON.parse(JSON.stringify(snapshot.journal)));
      // A newer active owner cannot hide the old detached sources from a fresh inventory.
      const inventory = await new GitCache(fx.dataDir, nullLogger()).readInventoryCloneHeads(s.bare, s.owner);
      assert.equal(inventory.kind, "verified");
      if (inventory.kind === "verified") {
        assert.deepEqual(inventory.heads, [s.tip]);
        assert.deepEqual(inventory.clones.map(src => src.clonePath), snapshot.paths);
      }
      for (const predecessor of s.expected.retainedSources!) {
        assert.equal(fs.readFileSync(path.join(predecessor.clonePath, "predecessor.txt"), "utf8"), s.bytes.get(predecessor.clonePath));
        const st = fs.statSync(predecessor.clonePath);
        assert.deepEqual({ uid: st.uid, gid: st.gid }, s.ownership.get(predecessor.clonePath));
        assert.equal(command(predecessor.clonePath, "rev-parse", "HEAD"), s.tip);
      }
      assert.equal(command(s.bare, "rev-parse", s.pin), s.tip);
    });
  }

  for (const exdev of [false, true]) {
    it(`physical terminal custody during FINAL read retains moved successor (EXDEV=${exdev})`, async (t) => {
      const s = await seedCompleted();
      const outboxRoot = path.join(fx.dataDir, "terminal-race-outbox");
      const outbox = new Outbox({ root: outboxRoot, log: nullLogger(),
        runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 86_400_000 });
      await outbox.init();
      t.mock.method(git, "hasPhysicalTerminalProtection", (runId: string) => outbox.hasPhysicalTerminalProtection(runId));
      const rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...[from, to]: Parameters<typeof fsp.rename>) => {
        if (exdev && String(from) === s.expected.clonePath && String(to).startsWith(holdingRoot())) {
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        }
        return rename(from, to);
      });
      let injected = false;
      s.opts.verifiedSuccessor.acknowledged = async () => {
        if (s.ledger().filter(e => e.attemptId === s.opts.attemptId).at(-1)!.state === "retired") {
          fs.mkdirSync(path.join(outboxRoot, s.owner), { recursive: true, mode: 0o700 });
          fs.writeFileSync(path.join(outboxRoot, s.owner, "terminal-2.json"), "{}");
          injected = true;
        }
        return true;
      };
      await assert.rejects(s.retire(), /verified successor FINAL authority unavailable/);
      assert.equal(injected, true);
      assert.equal(await outbox.hasPhysicalTerminalProtection(s.owner), true);
      assert.equal(fs.existsSync(s.expected.clonePath), false);
      const held = fs.readdirSync(holdingRoot());
      assert.equal(held.length, exdev ? 0 : 1);
      if (!exdev) assert.equal(fs.readFileSync(path.join(holdingRoot(), held[0]!, "predecessor.txt"), "utf8"), "successor bytes\n");
      const scratches = fs.readdirSync(runnerRoot()).filter(name => name.startsWith(".retire-"));
      assert.equal(scratches.length, exdev ? 1 : 0);
      if (exdev) assert.equal(fs.readFileSync(path.join(runnerRoot(), scratches[0]!, "clone", "predecessor.txt"), "utf8"), "successor bytes\n");
      await assertPredecessors(s, true);
    });
  }

  for (const refusal of ["ordinary caller", "missing callback", "missing proof", "wrong generation", "changed identity", "changed predecessor set", "unsafe predecessor", "wrong ledger"] as const) {
    it(`${refusal} refuses successor retirement without a rename`, async (t) => {
      const s = await seedCompleted();
      let moves = 0;
      const rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...[from, to]: Parameters<typeof fsp.rename>) => { moves++; return rename(from, to); });
      if (refusal === "missing proof") s.opts.verifiedSuccessor.acknowledged = async () => false;
      if (refusal === "missing callback") Reflect.deleteProperty(s.opts.verifiedSuccessor, "acknowledged");
      if (refusal === "wrong generation") s.opts.verifiedSuccessor.generation = 3;
      if (refusal === "changed identity") s.opts.verifiedSuccessor.expected = { ...s.expected, attemptId: formatAttemptId(new Date(), 3, "1111111111111111") };
      if (refusal === "changed predecessor set") s.opts.verifiedSuccessor.expected = { ...s.expected, retainedSources: s.expected.retainedSources!.slice(1) };
      if (refusal === "unsafe predecessor") {
        const predecessor = s.expected.retainedSources![0]!.clonePath;
        fs.renameSync(predecessor, predecessor + ".saved");
        fs.symlinkSync(predecessor + ".saved", predecessor);
      }
      if (refusal === "wrong ledger") command(s.bare, "config", "--add", `uzi-attempts.${s.branch}.entry`,
        JSON.stringify({ attemptId: s.opts.attemptId, runId: s.owner, clonePath: s.expected.clonePath, state: "retired" }));
      await assert.rejects(refusal === "ordinary caller"
        ? git.retireRunnerClone(s.bare, s.expected.clonePath, s.branch, s.owner, { discard: true, attemptId: s.opts.attemptId })
        : s.retire());
      assert.equal(moves, 0);
      assert.ok(fs.existsSync(s.expected.clonePath));
      assert.deepEqual(JSON.parse(command(s.bare, "config", "--get", `uzi-recovery.${s.branch}.clone`)), s.expected);
    });
  }

  for (const crash of ["failed journal write", "durable reanchor before rename", "immediately after rename"] as const) {
    it(`${crash} leaves usable predecessors discoverable by a fresh GitCache`, async (t) => {
      const s = await seedCompleted();
      const fault = new Error(crash);
      let injected = false, synced = 0;
      if (crash === "failed journal write") {
        const internal = git as unknown as { writeRecovery(...args: unknown[]): Promise<void> };
        t.mock.method(internal, "writeRecovery", async () => { injected = true; throw fault; });
      } else {
        const open = fsp.open.bind(fsp);
        t.mock.method(fsp, "open", async (...args: Parameters<typeof fsp.open>) => {
          const handle = await open(...args);
          if ([s.bare, path.join(s.bare, "config")].includes(String(args[0]))) {
            const sync = handle.sync.bind(handle);
            t.mock.method(handle, "sync", async () => { await sync(); synced++; });
          }
          return handle;
        });
        const rename = fsp.rename.bind(fsp);
        t.mock.method(fsp, "rename", async (...[from, to]: Parameters<typeof fsp.rename>) => {
          if (String(from) !== s.expected.clonePath) return rename(from, to);
          assert.equal(synced, 2, "file and bare directory are synced before successor move");
          injected = true;
          if (crash === "immediately after rename") await rename(from, to);
          throw fault;
        });
      }
      await assert.rejects(s.retire(), error => error === fault);
      assert.equal(injected, true);
      assert.equal(fs.existsSync(s.expected.clonePath), crash !== "immediately after rename");
      assert.equal(s.ledger().filter(e => e.attemptId === s.opts.attemptId).at(-1)!.state, "live");
      await assertPredecessors(s, crash !== "failed journal write");
    });
  }

  for (const seam of ["journal write", "primary rename", "EXDEV scratch rename", "disposal"] as const) {
    for (const denial of ["authority", "quarantine"] as const) {
      it(`${denial} at ${seam} retains successor evidence`, async (t) => {
        const s = await seedCompleted();
        let allowed = true, injected = false, moves = 0;
        const deny = () => {
          injected = true;
          if (denial === "authority") allowed = false;
          else latchResidueQuarantine({ cause: "fixture", site: "terminal_retire", runId: s.owner }, nullLogger());
        };
        s.opts.verifiedSuccessor.acknowledged = async () => allowed;
        if (seam === "journal write") {
          const internal = git as unknown as { writeRecovery(...args: unknown[]): Promise<void> };
          const write = internal.writeRecovery.bind(git);
          t.mock.method(internal, "writeRecovery", async (...args: Parameters<typeof internal.writeRecovery>) => { deny(); return write(...args); });
        }
        if (seam === "primary rename") {
          const open = fsp.open.bind(fsp);
          t.mock.method(fsp, "open", async (...args: Parameters<typeof fsp.open>) => {
            const handle = await open(...args);
            if (String(args[0]) === s.bare) {
              const sync = handle.sync.bind(handle);
              t.mock.method(handle, "sync", async () => { await sync(); deny(); });
            }
            return handle;
          });
        }
        const rename = fsp.rename.bind(fsp);
        t.mock.method(fsp, "rename", async (...[from, to]: Parameters<typeof fsp.rename>) => {
          if (String(from) === s.expected.clonePath) {
            if (seam === "EXDEV scratch rename" && String(to).startsWith(holdingRoot())) {
              deny();
              throw Object.assign(new Error("cross device"), { code: "EXDEV" });
            }
            moves++;
          }
          return rename(from, to);
        });
        if (seam === "disposal") {
          const protection = git.hasPhysicalTerminalProtection.bind(git);
          t.mock.method(git, "hasPhysicalTerminalProtection", async (...args: Parameters<typeof git.hasPhysicalTerminalProtection>) => {
            if (s.ledger().filter(e => e.attemptId === s.opts.attemptId).at(-1)!.state === "retired") deny();
            return protection(...args);
          });
        }
        if (seam === "disposal" && denial === "quarantine") await s.retire();
        else await assert.rejects(s.retire());
        assert.equal(injected, true);
        assert.equal(moves, seam === "disposal" ? 1 : 0);
        assert.equal(fs.existsSync(s.expected.clonePath), seam !== "disposal");
        if (seam === "disposal") assert.equal(fs.readdirSync(holdingRoot()).length, 1);
        await assertPredecessors(s, seam !== "journal write");
      });
    }
  }
});


const GIT_ENV = {
  ...process.env,
  GIT_CONFIG_GLOBAL: "/dev/null",
  GIT_CONFIG_SYSTEM: "/dev/null",
  GIT_TERMINAL_PROMPT: "0",
};

/** Read the worker-owned recovery journal directly (bare git config). Returns undefined
 *  when the key is absent or was cleared to an empty value, mirroring readRecoveryCapture. */
function readJournal(bare: string, branch: string): { runId: string; clonePath: string } | undefined {
  let raw = "";
  try {
    raw = execFileSync("git", ["-C", bare, "config", "--local", "--get", `uzi-recovery.${branch}.clone`], {
      env: GIT_ENV,
      encoding: "utf8",
      stdio: "pipe",
    }).trim();
  } catch {
    return undefined; // git config exits 1 when the key is absent
  }
  if (!raw) return undefined;
  return JSON.parse(raw) as { runId: string; clonePath: string };
}

/** Inject racing/corrupt metadata without bypassing the guarded production writer. */
function writeFixtureJournal(bare: string, branch: string, runId: string, clonePath: string): void {
  execFileSync("git", ["-C", bare, "config", "--local", `uzi-recovery.${branch}.clone`,
    JSON.stringify({ runId, clonePath })], { env: GIT_ENV, stdio: "pipe" });
}

const holdingRoot = (): string => path.join(fx.dataDir, "runner-quarantine");
const runnerRoot = (): string => path.join(fx.dataDir, "runner");

/** Seed a clone at the branch's canonical path, drop an owner-only marker byte, and
 *  journal (ownerRunId, canonicalPath): a run whose terminal cleanup crashed mid-release
 *  and left the journal pointing at retained residue. */
async function seedResidue(
  iid: number,
  ownerRunId: string,
  marker: string,
): Promise<{ bare: string; branch: string; clonePath: string }> {
  const bare = await git.ensureClone(fx.originPath);
  const branch = `agent/issue-${iid}`;
  const clone = await git.createOrAttachRunnerClone(bare, iid, noProofReseed, ownerRunId);
  fs.writeFileSync(path.join(clone.path, marker), "owner-only bytes\n");
  await git.markRecoveryCapture(bare, clone.path, branch, ownerRunId);
  return { bare, branch, clonePath: clone.path };
}

/** Like seedResidue, but for a NON-issue clone keyed on an arbitrary branch+slug (the
 *  ci_fix / mr_rework shapes): seed the canonical clone for `branch` at `<runnerRoot>/…/<key>`,
 *  drop an owner-only marker, and journal (ownerRunId, canonicalPath). */
async function seedResidueForBranch(
  branch: string,
  key: string,
  ownerRunId: string,
  marker: string,
  checkpointKey?: string | null,
): Promise<{ bare: string; branch: string; clonePath: string }> {
  const bare = await git.ensureClone(fx.originPath);
  const clone = await git.runnerCloneForBranch(bare, branch, key, noProofReseed, ownerRunId,
    undefined, undefined, undefined, { checkpointKey });
  fs.writeFileSync(path.join(clone.path, marker), "owner-only bytes\n");
  await git.markRecoveryCapture(bare, clone.path, branch, ownerRunId);
  return { bare, branch, clonePath: clone.path };
}

function diagnosticLogger() {
  const events: Record<string, unknown>[] = [];
  const capture = (level: "info" | "warn"): Logger["info"] => (event, fields) => {
    if (!event.startsWith("orphan_")) return;
    assert.equal(level, event === "orphan_reclaim_succeeded" ? "info" : "warn");
    events.push({ ...fields });
  };
  const logger: Logger = { ...nullLogger(), info: capture("info"), warn: capture("warn") };
  return { logger, events };
}

function assertSafeEvents(events: Record<string, unknown>[], forbidden: string[] = []): void {
  assert.ok(events.length > 0);
  for (const event of events) {
    assert.deepEqual(Object.keys(event).sort(), ["claimant_id", "errno", "event", "owner_id", "path_fingerprint", "path_shape", "reason", "repo_id", "stage", ...(event.http_status === undefined ? [] : ["http_status"]),
      ...(event.retirement_subreason === undefined ? [] : ["retirement_subreason"])].sort());
    // issue #3645: the inner retirement failure carries a closed-set subreason.
    if (event.event === "orphan_retirement_failed") {
      assert.ok(["fenced_source", "pair_changed", "unknown"].includes(String(event.retirement_subreason)));
    }
    assert.match(String(event.path_fingerprint), /^[a-f0-9]{64}$/);
    assert.ok(JSON.stringify(event).length < 700);
    for (const value of forbidden) assert.ok(!JSON.stringify(event).includes(value));
  }
}

describe("missing-source canonical runner ordering", () => {
  for (const crossKind of [false, true]) {
    it(`missing-source canonical ${crossKind ? "cross-kind Case A" : "matching Case B"} reclaim`, async () => {
      const iid = 1451;
      const owner = randomUUID(), claimant = randomUUID();
      const { bare, branch, clonePath } = await seedResidue(iid, owner, "FOREIGN.txt");
      fs.rmSync(clonePath, { recursive: true });
      api.setOrphanClassification(owner, {
        status: "completed", repo_id: "r1", kind: "issue", issue_iid: iid,
        branch: null, pipeline_ref: null, pipeline_id: null,
      });
      const freshPath = git.runnerClonePath(bare, crossKind ? `agent-issue-${iid}` : `issue-${iid}`);
      let entered = false;
      const factory: ExecutorFactory = () => ({
        homeDir: path.join(homeDir, claimant),
        executor: { run: async ctx => {
          assert.equal(ctx.worktreePath, freshPath);
          assert.equal(fs.readFileSync(path.join(freshPath, "README.md"), "utf8"), "# fixture\n");
          assert.equal(fs.existsSync(path.join(freshPath, "FOREIGN.txt")), false);
          assert.deepEqual(readJournal(bare, branch), { runId: claimant, clonePath: freshPath });
          entered = true;
          throw new Error("stop after fresh seed");
        } },
      });
      const logs = diagnosticLogger();
      await runnerWith(factory, fakeGitlab().gitlab, undefined, logs.logger, { recoveryRetryMs: 5 })
        .execute(gitlabClaim(iid, { run_id: claimant, ...(crossKind ? { kind: "mr_rework", branch } : {}) }));
      assert.equal(entered, true, "fresh claimant executor reached");
      assertSafeEvents(logs.events);
      assert.ok(logs.events.some(e => e.event === "orphan_reclaim_succeeded" && e.owner_id === owner && e.claimant_id === claimant),
        "authoritative owner validation and disposition succeeded");
    });
    for (const status of ["nonterminal", "404", "503"] as const) {
      it(`missing-source canonical ${crossKind ? "cross-kind" : "matching"} ${status} refusal`, async t => {
        const iid = 1452;
        const owner = randomUUID(), claimant = randomUUID();
        const { bare, branch, clonePath } = await seedResidue(iid, owner, "FOREIGN.txt");
        // Plant a surviving same-branch retained source with supported coordinates.
        const siblingId = formatAttemptId(new Date(), 1, "0123456789abcdef");
        const sibling = `${clonePath}.attempt-${siblingId}`;
        fs.cpSync(clonePath, sibling, { recursive: true });
        const original = { runId: owner, clonePath, retainedSources: [{ runId: owner, clonePath: sibling, attemptId: siblingId }] };
        const command = (...args: string[]) => execFileSync("git", ["-C", bare, ...args], { env: GIT_ENV, encoding: "utf8" }).trim();
        command("config", `uzi-recovery.${branch}.clone`, JSON.stringify(original));
        command("config", `uzi-retained.${owner}.journal`, JSON.stringify({ version: 1, branch, key: `issue-${iid}`, journal: original }));
        const tip = command("rev-parse", "refs/remotes/origin/main");
        for (const family of ["uzi-recovery-episode", "uzi-owed"]) command("update-ref", `refs/${family}/${owner}/${tip}`, tip);
        fs.rmSync(clonePath, { recursive: true });
        if (status === "404") api.setOrphanNotFound(owner);
        else if (status === "503") api.failOrphanClassification(owner, 503);
        else api.setOrphanClassification(owner, {
          status: "running", repo_id: "r1", kind: "issue", issue_iid: iid,
          branch: null, pipeline_ref: null, pipeline_id: null,
        });
        const snapshot = () => [command("config", "--get-regexp", "^uzi-"),
          command("for-each-ref", "--format=%(refname) %(objectname)", "refs/uzi")];
        const before = snapshot();
        let seeds = 0, entered = false, releases = 0;
        const seed = git.runnerCloneForBranch.bind(git);
        t.mock.method(git, "runnerCloneForBranch", async (...args: Parameters<typeof seed>) => {
          const result = await seed(...args);
          seeds++;
          return result;
        });
        for (const method of ["releaseRecoveryCustody", "settleRecoveryHold", "settleRecoveryHoldLive"] as const) {
          t.mock.method(client, method, async () => { releases++; throw new Error("unexpected custody release"); });
        }
        const factory: ExecutorFactory = () => ({
          homeDir: path.join(homeDir, claimant),
          executor: { run: async () => { entered = true; throw new Error("unexpected executor"); } },
        });
        await runnerWith(factory, fakeGitlab().gitlab, undefined, nullLogger(), { recoveryRetryMs: 5 })
          .execute(gitlabClaim(iid, { run_id: claimant, ...(crossKind ? { kind: "mr_rework", branch } : {}) }));
        assert.equal(entered, false);
        assert.equal(seeds, 0);
        assert.equal(releases, 0);
        assert.deepEqual(snapshot(), before, "journal, descriptors and pins remain unchanged");
        assert.equal(fs.readFileSync(path.join(sibling, "FOREIGN.txt"), "utf8"), "owner-only bytes\n");
        assert.equal(fs.existsSync(clonePath), false);
        assert.equal(fs.existsSync(holdingRoot()), false);
        if (crossKind) assert.equal(fs.existsSync(git.runnerClonePath(bare, `agent-issue-${iid}`)), false);
      });
    }
  }
});

describe("1848 M1: moved terminal mr_rework custody", () => {
  const branch = "agent/issue-1810";
  const slug = "agent-issue-1810";
  const tracked = "1848-committed.txt";
  const marker = "1848-untracked.txt";
  const committed = "already published work\n";
  const dirty = "DIRTY tracked owner bytes\n";
  const untracked = "UNTRACKED owner bytes\n";

  function localGit(repo: string, ...args: string[]): string {
    return execFileSync("git", ["-C", repo, ...args], { env: GIT_ENV, encoding: "utf8", stdio: "pipe" });
  }

  function configValues(bare: string, key: string): string[] {
    try {
      return localGit(bare, "config", "--local", "--get-all", key).trim().split("\n");
    } catch (error) {
      assert.equal((error as { status?: number }).status, 1, "only an absent config key is empty");
      return [];
    }
  }

  function attemptOptions(attemptId: string): AttemptSeedOptions {
    return { attemptId, isLive: () => false, beforeSeed: async () => {} };
  }

  function ledger(bare: string): { attemptId: string; clonePath: string; runId: string; state: string }[] {
    return configValues(bare, `uzi-attempts.${branch}.entry`).map((raw) => JSON.parse(raw));
  }

  async function seed(attempt: boolean, status: "failed" | "completed", cloneSlug: string = slug) {
    const owner = randomUUID();
    const claimant = randomUUID();
    localGit(fx.originPath, "checkout", "-b", branch);
    fs.writeFileSync(path.join(fx.originPath, tracked), committed);
    localGit(fx.originPath, "add", tracked);
    localGit(fx.originPath, "commit", "-m", "fixture published MR work");
    const publishedHead = localGit(fx.originPath, "rev-parse", "HEAD").trim();
    localGit(fx.originPath, "checkout", "main");
    const bare = await git.ensureClone(fx.originPath);
    const attemptId = attempt ? formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef") : undefined;
    const clone = await git.runnerCloneForBranch(bare, branch, cloneSlug, noProofReseed, owner, false, undefined,
      attemptId ? attemptOptions(attemptId) : undefined);
    assert.equal(localGit(clone.path, "rev-parse", "HEAD").trim(), publishedHead);
    fs.writeFileSync(path.join(clone.path, tracked), dirty);
    fs.writeFileSync(path.join(clone.path, marker), untracked);
    await git.markRecoveryCapture(bare, clone.path, branch, owner, attemptId);
    // Worker A's ownership probe no longer sees the run moved to B. The owner-scoped
    // response supplies persisted MR identity; the real DB test covers the worker transitions.
    api.setOwnershipNotOwned(owner);
    api.setOrphanClassification(owner, {
      status, repo_id: "r1", kind: "mr_rework", issue_iid: null,
      branch: null, pipeline_ref: "agent/issue-1810", pipeline_id: null,
    });
    return { bare, owner, claimant, clonePath: clone.path, attemptId, publishedHead };
  }

  type Seed = Awaited<ReturnType<typeof seed>>;
  function assertBytes(dir: string, s: Seed): void {
    assert.equal(fs.readFileSync(path.join(dir, tracked), "utf8"), dirty);
    assert.equal(fs.readFileSync(path.join(dir, marker), "utf8"), untracked);
    assert.equal(localGit(dir, "rev-parse", "HEAD").trim(), s.publishedHead);
    assert.equal(localGit(dir, "show", `HEAD:${tracked}`), committed);
  }

  function heldPath(s: Seed): string {
    if (s.attemptId) return s.clonePath;
    const matches = fs.readdirSync(holdingRoot()).map((name) => path.join(holdingRoot(), name))
      .filter((dir) => fs.existsSync(path.join(dir, marker)));
    assert.equal(matches.length, 1, "one complete predecessor quarantine");
    return matches[0]!;
  }

  function execution(s: Seed, enabled: boolean, blocked?: "survivors" | "unverified", loggerOverride?: Logger) {
    const { gitlab } = fakeGitlab();
    const calls: QuiesceRunRequest[] = [];
    let entry: { clonePath: string; journal: ReturnType<typeof readJournal>; clean: string; contents: string; hasMarker: boolean; retainedPath: string; ledgerState: string | undefined } | undefined;
    let entryError: unknown;
    const factory: ExecutorFactory = () => ({
      homeDir: path.join(homeDir, s.claimant),
      executor: { run: async (ctx) => {
        // Check predecessor custody at model entry, before ordinary terminal cleanup.
        let retainedPath: string;
        try {
          retainedPath = heldPath(s);
          assertBytes(retainedPath, s);
        } catch (error) {
          entryError = error;
          throw error;
        }
        entry = {
          retainedPath, ledgerState: ledger(s.bare).filter((item) => item.attemptId === s.attemptId).at(-1)?.state,
          clonePath: ctx.worktreePath, journal: readJournal(s.bare, branch),
          clean: localGit(ctx.worktreePath, "status", "--porcelain"),
          contents: fs.readFileSync(path.join(ctx.worktreePath, tracked), "utf8"),
          hasMarker: fs.existsSync(path.join(ctx.worktreePath, marker)),
        };
        throw new Error("1848 stop at model entry");
      } },
    });
    const quiesceRun = async (req: QuiesceRunRequest): Promise<QuiesceRunOutcome> => {
      calls.push(req);
      return {
        process: { state: req.site === "orphan_reclaim" && blocked ? blocked : "quiescent", processes: [], killed: [], detail: "/private/owner-path\n1848 scripted proof" },
        docker: { state: "not_wired", removed: [], detail: "" },
      };
    };
    const logs = diagnosticLogger();
    const runner = runnerWith(factory, gitlab, undefined, loggerOverride ?? logs.logger, {
      recoveryRetryMs: 5, ...(enabled ? { dockerHost: "unix:///1848-scripted-only.sock", quiesceRun } : {}),
    });
    return { run: () => runner.execute(gitlabClaim(1810, { run_id: s.claimant, kind: "mr_rework", branch })),
      entry: () => entry, entryError: () => entryError, calls, events: logs.events, runner };
  }

  function assertEntry(s: Seed, e: ReturnType<typeof execution>, enabled: boolean, expectReclaimProof = true,
    expectedReason = s.attemptId ? "retained-in-place" : "quarantined"): void {
    if (expectReclaimProof) assertSafeEvents(e.events, [s.clonePath]);
    if (expectReclaimProof) assert.equal(e.events.filter((event) => event.event === "orphan_reclaim_succeeded").at(-1)?.reason,
      expectedReason);
    assert.equal(e.entryError(), undefined, "predecessor bytes survived through model entry");
    const entry = e.entry();
    assert.ok(entry, "successor model entered");
    if (s.attemptId) {
      assert.equal(entry.retainedPath, s.clonePath, "attempt retained in place at model entry");
      assert.equal(entry.ledgerState, "reclaimed");
    } else assert.ok(entry.retainedPath.startsWith(holdingRoot() + path.sep));
    assert.equal(entry.clean, "", "successor clone is clean before model work");
    assert.equal(entry.contents, committed);
    assert.equal(entry.hasMarker, false);
    assert.deepEqual(entry.journal, {
      runId: s.claimant, clonePath: entry.clonePath,
      ...(enabled ? { attemptId: path.basename(entry.clonePath).split(".attempt-")[1] } : {}),
    });
    const canonical = git.runnerClonePath(s.bare, slug);
    if (enabled) {
      assert.ok(entry.clonePath.startsWith(`${canonical}.attempt-`));
      assert.notEqual(entry.clonePath, s.clonePath);
      const proof = e.calls.filter((req) => req.site === "orphan_reclaim");
      assert.equal(proof.length, expectReclaimProof ? 1 : 0);
      if (expectReclaimProof) {
        assert.equal(proof[0]!.mode, "capture");
        assert.deepEqual(proof[0]!.targetPaths, [s.clonePath]);
      }
    } else assert.equal(entry.clonePath, canonical);
  }

  for (const row of [
    { status: "failed", attempt: false, enabled: false },
    { status: "completed", attempt: false, enabled: false },
    { status: "completed", attempt: false, enabled: true },
    { status: "failed", attempt: true, enabled: true },
  ] as const) {
    it(`1848 ${row.status} MR owner moved A→B: ${row.attempt ? "attempt" : "canonical"}, attempts=${row.enabled}`, async (t) => {
      const s = await seed(row.attempt, row.status);
      const rpcCalls: { method: string; runId: string; beforeEntry: boolean }[] = [];
      const e = execution(s, row.enabled);
      for (const method of ["releaseRecoveryCustody", "settleRecoveryHold", "settleRecoveryHoldLive"] as const) {
        const real = client[method].bind(client);
        t.mock.method(client, method, async (...args: Parameters<typeof real>) => {
          rpcCalls.push({ method, runId: args[0], beforeEntry: !e.entry() });
          return Reflect.apply(real, client, args);
        });
      }
      try {
        await e.run();
        assertEntry(s, e, row.enabled);
        assertBytes(heldPath(s), s);
        assert.deepEqual(rpcCalls.filter((call) => call.beforeEntry || call.runId === s.owner), [],
          "phaseClone never releases custody, including already-published predecessor work");
        if (row.attempt) {
          assert.equal(ledger(s.bare).filter((item) => item.attemptId === s.attemptId).at(-1)?.state, "reclaimed");
          const canonical = git.runnerClonePath(s.bare, slug);
          // Four newer abandoned entries exceed the diagnostic threshold; a later seed keeps their bytes.
          const abandoned: string[] = [];
          for (let i = 1; i <= 4; i++) {
            const id = formatAttemptId(new Date(`2026-02-0${i}T00:00:00Z`), 1, `000000000000000${i}`);
            const clonePath = `${canonical}.attempt-${id}`;
            abandoned.push(clonePath);
            fs.mkdirSync(clonePath);
            fs.writeFileSync(path.join(clonePath, marker), untracked);
            localGit(s.bare, "config", "--local", "--add", `uzi-attempts.${branch}.entry`,
              JSON.stringify({ attemptId: id, runId: randomUUID(), clonePath, state: "abandoned" }));
          }
          await git.runnerCloneForBranch(s.bare, branch, slug, noProofReseed, randomUUID(), false, undefined,
            attemptOptions(formatAttemptId(new Date("2026-03-01T00:00:00Z"), 1, "fedcba9876543210")));
          assertBytes(s.clonePath, s);
          assert.equal(ledger(s.bare).find((item) => item.attemptId === s.attemptId)?.state, "reclaimed");
          for (const clonePath of abandoned) {
            assert.equal(fs.readFileSync(path.join(clonePath, marker), "utf8"), untracked,
              "disabled automatic retention preserves every abandoned attempt");
            assert.equal(ledger(s.bare).filter((item) => item.clonePath === clonePath).at(-1)?.state, "abandoned");
          }
        }
      } finally { t.mock.restoreAll(); }
    });
  }

  for (const attempt of [false, true]) {
    for (const blocked of ["survivors", "unverified"] as const) {
      it(`1848 ${attempt ? "attempt" : "canonical"} orphan_reclaim ${blocked} preserves all custody`, async () => {
        const s = await seed(attempt, "completed");
        const journal = configValues(s.bare, `uzi-recovery.${branch}.clone`);
        const beforeLedger = configValues(s.bare, `uzi-attempts.${branch}.entry`);
        const e = execution(s, true, blocked);
        await e.run();
        assertSafeEvents(e.events, [s.clonePath, "/private/owner-path"]);
        assert.equal(e.events.at(-1)?.reason, "quiescence_blocked");
        assert.ok(!JSON.stringify(api.states).includes("/private/owner-path"));
        assert.equal(e.entry(), undefined);
        assert.deepEqual(configValues(s.bare, `uzi-recovery.${branch}.clone`), journal);
        assert.deepEqual(configValues(s.bare, `uzi-attempts.${branch}.entry`), beforeLedger);
        assertBytes(s.clonePath, s);
        const proof = e.calls.filter((req) => req.site === "orphan_reclaim");
        assert.equal(proof.length, 1);
        assert.equal(proof[0]!.mode, "capture");
        assert.deepEqual(proof[0]!.targetPaths, [s.clonePath]);
        assert.equal(api.states.filter((state) => state.runId === s.claimant && state.body.status === "failed")
          .at(-1)?.body.fail_origin, "worker_residue_blocked");
      });
    }
  }

  for (const stage of ["attempt-ledger", "attempt-journal", "canonical-journal"] as const) {
    it(`1848 ${stage} failure preserves protecting metadata and retries safely`, async () => {
      const s = await seed(stage !== "canonical-journal", "failed");
      const journal = configValues(s.bare, `uzi-recovery.${branch}.clone`);
      const beforeLedger = configValues(s.bare, `uzi-attempts.${branch}.entry`);
      type RunGit = (cwd: string | undefined, args: string[], ...rest: unknown[]) => Promise<string>;
      const seam = git as unknown as { runGit: RunGit };
      const real = seam.runGit;
      let injected = 0;
      seam.runGit = async (cwd, args, ...rest) => {
        const ledgerWrite = args[0] === "config" && args.includes("--add")
          && args.includes(`uzi-attempts.${branch}.entry`) && args.at(-1)?.includes('"state":"reclaimed"');
        const journalClear = args[0] === "config" && args.at(-2) === `uzi-recovery.${branch}.clone` && args.at(-1) === "";
        if (stage === "attempt-ledger" ? ledgerWrite : journalClear) {
          injected++;
          throw new Error(`1848 injected ${stage}`);
        }
        return Reflect.apply(real, git, [cwd, args, ...rest]);
      };
      const failed = execution(s, true);
      try { await failed.run(); } finally { seam.runGit = real; }
      assert.ok(injected > 0, "requested write failure was exercised");
      assertSafeEvents(failed.events, [s.clonePath]);
      assert.equal(failed.events.at(-1)?.stage, stage === "attempt-ledger" ? "attempt_ledger" : stage === "attempt-journal" ? "attempt_journal" : "retirement");
      if (stage === "canonical-journal") assert.equal(failed.events[0]?.stage, "journal_clear");
      assert.equal(failed.entry(), undefined);
      assert.deepEqual(configValues(s.bare, `uzi-recovery.${branch}.clone`), journal);
      if (stage === "attempt-ledger") {
        assert.deepEqual(configValues(s.bare, `uzi-attempts.${branch}.entry`), beforeLedger);
      } else if (stage === "attempt-journal") {
        assert.equal(ledger(s.bare).filter((item) => item.attemptId === s.attemptId).at(-1)?.state, "reclaimed");
      } else {
        assert.equal(fs.existsSync(s.clonePath), false, "post-rename failure already freed canonical layout");
      }
      const retained = heldPath(s);
      assertBytes(retained, s);
      const retry = execution(s, true);
      const clearedDuringClone: ReturnType<typeof readJournal>[] = [];
      seam.runGit = async (cwd, args, ...rest) => {
        if (!retry.entry() && args[0] === "config" && args.at(-2) === `uzi-recovery.${branch}.clone` && args.at(-1) === "") {
          clearedDuringClone.push(readJournal(s.bare, branch));
        }
        return Reflect.apply(real, git, [cwd, args, ...rest]);
      };
      try { await retry.run(); } finally { seam.runGit = real; }
      assert.ok(clearedDuringClone.every((capture) => capture?.runId !== s.claimant), "retry never clears successor custody during clone preparation");
      if (stage === "canonical-journal") {
        assertEntry(s, retry, true, true, "source-already-absent");
        assert.equal(fs.existsSync(s.clonePath), false, "no canonical source overwrite");
      } else {
        assertEntry(s, retry, true, true);
      }
      assertBytes(retained, s);
    });
  }
  for (const malformed of ["null", "missing-fields", "status-accessor", "repo-accessor", "object-kind", "unknown-kind", "missing-kind", "null-kind"] as const) {
    it(`1848 M2 malformed classification ${malformed} preserves fixed refusal`, async (t) => {
      // missing-kind / null-kind seed the canonical clone an ISSUE owner of this branch would have
      // (`issue-1810`), so a kind defaulted to "issue" passes every later predicate and reclaims.
      const kindless = malformed === "missing-kind" || malformed === "null-kind";
      const s = await seed(false, "completed", kindless ? "issue-1810" : slug);
      const leaked = s.clonePath + "\nprivate classification accessor";
      const value = malformed === "null" ? null : malformed === "missing-fields" ? {} :
        malformed === "missing-kind" ? { status: "completed", repo_id: "r1", issue_iid: 1810 } :
        malformed === "null-kind" ? { status: "completed", repo_id: "r1", issue_iid: 1810, kind: null } :
        malformed === "object-kind" || malformed === "unknown-kind" ? {
          status: "completed", repo_id: "r1",
          kind: malformed === "object-kind" ? { branch, slug } : "/private/unknown-kind",
        } : Object.defineProperty({ status: "completed", repo_id: "r1" },
          malformed === "status-accessor" ? "status" : "repo_id", { get: () => { throw new Error(leaked); } });
      t.mock.method(client, "getRunOrphanClassification", async () => value);
      const e = execution(s, false);
      await e.run();
      assert.equal(e.entry(), undefined);
      assertSafeEvents(e.events, [s.clonePath, leaked]);
      assert.equal(e.events.at(-1)?.stage, "identity");
      assert.equal(e.events.at(-1)?.reason, "malformed_identity");
      // The kindless fixture's journal names the issue-keyed path, so the claimant reaches the
      // reclaim through the path-mismatch arm; both original refusals are content-free.
      assert.equal(api.states.filter((state) => state.runId === s.claimant && state.body.status === "failed").at(-1)?.body.failure_reason,
        kindless ? "recovery journal points at a different clone path than this branch's computed clone"
          : "refusing to replace a retained clone owned by another run");
      assertBytes(s.clonePath, s);
      assert.deepEqual(readJournal(s.bare, branch), { runId: s.owner, clonePath: s.clonePath });
    });
  }

  // Even an unwired reclaim carries the claimant lifecycle while waiting for a journal read.
  function reclaim(e: ReturnType<typeof execution>, s: Seed, original: Error): Promise<void> {
    const seam = e.runner as unknown as {
      reclaimTerminalOrphan: (bare: string, claim: ReturnType<typeof gitlabClaim>, flight: object,
        clonePath: string, branch: string, owner: string, original: Error) => Promise<void>;
    };
    const controller = new AbortController();
    const flight = { cancel: controller, steering: {
      lifecycleSignal: () => controller.signal, terminalLifecycleSignal: () => controller.signal,
      claimFence: () => undefined, isCancelled: () => false,
    } };
    return seam.reclaimTerminalOrphan(s.bare,
      gitlabClaim(1810, { run_id: s.claimant, kind: "mr_rework", branch }), flight, s.clonePath, branch, s.owner, original);
  }

  for (const refusal of ["foreign", "path-mismatch"] as const) {
    for (const diagnosticFault of ["logger", "fingerprint"] as const) {
      it(`1848 M2 404 ${refusal} keeps exact original with ${diagnosticFault} failure`, async (t) => {
        const s = await seed(false, "completed");
        const original = refusal === "foreign"
          ? new ForeignCaptureBlockedError(s.clonePath, branch, s.owner)
          : new CapturePathMismatchError(s.clonePath, "/private/claimant", branch, s.owner);
        const error = new RequestError("GET", "/private/classification", 404, "private body");
        t.mock.method(client, "getRunOrphanClassification", async () => { throw error; });
        const logs = diagnosticLogger();
        const logger: Logger = { ...logs.logger, warn: (event, fields) => {
          logs.logger.warn(event, fields);
          if (diagnosticFault === "logger") throw new Error(s.clonePath);
        } };
        if (diagnosticFault === "fingerprint") {
          const update = Hash.prototype.update;
          t.mock.method(Hash.prototype, "update", function(this: Hash, ...args: Parameters<Hash["update"]>) {
            if (args[0] === s.clonePath) throw new Error(s.clonePath);
            return Reflect.apply(update, this, args) as Hash;
          });
        }
        await assert.rejects(reclaim(execution(s, false, undefined, logger), s, original), (error) => error === original);
        assertSafeEvents(logs.events, [s.clonePath, error.path, error.body]);
        assert.equal(logs.events.at(-1)?.http_status, 404);
        if (diagnosticFault === "fingerprint") assert.equal(logs.events.at(-1)?.path_fingerprint, "0".repeat(64));
        assertBytes(s.clonePath, s);
        assert.deepEqual(readJournal(s.bare, branch), { runId: s.owner, clonePath: s.clonePath });
      });
    }
  }

  it("1848 M2 runner reports source-already-absent success", async () => {
    const s = await seed(false, "completed");
    fs.rmSync(s.clonePath, { recursive: true });
    const e = execution(s, false);
    await reclaim(e, s, new ForeignCaptureBlockedError(s.clonePath, branch, s.owner));
    assertSafeEvents(e.events, [s.clonePath]);
    assert.equal(e.events.at(-1)?.event, "orphan_reclaim_succeeded");
    assert.equal(e.events.at(-1)?.reason, "source-already-absent");
    assert.equal(readJournal(s.bare, branch), undefined);
  });

  for (const fault of ["transport", "derive", "path", "quiescence"] as const) {
    it(`1848 M2 ${fault} exception is a safe original refusal`, async (t) => {
      const s = await seed(false, "completed");
      const secret = "glpat-" + "0123456789abcdefghij";
      const error = new Error(`/private/owner-path\n${secret}`);
      if (fault === "transport") t.mock.method(client, "getRunOrphanClassification", async () => { throw error; });
      if (fault === "derive") t.mock.method(client, "getRunOrphanClassification", async () => ({
        status: "completed", repo_id: "r1", kind: "mr_rework", pipeline_ref: 42,
      }));
      if (fault === "path") t.mock.method(git, "classifyOwnerClonePath", async () => { throw error; });
      const e = execution(s, true);
      if (fault === "quiescence") {
        // Stub at the approved quiesceRun seam, without depending on process attribution.
        const original = e.runner;
        t.mock.method(original as unknown as { quiesceRun: () => Promise<unknown> }, "quiesceRun", async () => { throw error; });
      }
      await e.run();
      assert.equal(e.entry(), undefined);
      assertSafeEvents(e.events, [s.clonePath, secret, "/private/owner-path"]);
      assert.equal(e.events.at(-1)?.reason, { transport: "transport_unknown", derive: "malformed_identity", path: "path_error", quiescence: "quiescence_error" }[fault]);
      assert.equal(api.states.filter((state) => state.runId === s.claimant && state.body.status === "failed").at(-1)?.body.failure_reason,
        "refusing to replace a retained clone owned by another run");
      assertBytes(s.clonePath, s);
      assert.deepEqual(readJournal(s.bare, branch), { runId: s.owner, clonePath: s.clonePath });
    });
  }

  it("1848 M2 logger and fingerprint failures cannot undo completed reclaim", async (t) => {
    const s = await seed(false, "completed");
    const realHashUpdate = Hash.prototype.update;
    t.mock.method(Hash.prototype, "update", function(this: Hash, ...args: Parameters<Hash["update"]>) {
      if (args[0] === s.clonePath) throw new Error("hash failed");
      return Reflect.apply(realHashUpdate, this, args) as Hash;
    });
    const logs = diagnosticLogger();
    const e = execution(s, true, undefined, { ...logs.logger, info: (event, fields) => {
      logs.logger.info(event, fields);
      if (event.startsWith("orphan_")) throw new Error("logger failed");
    } });
    await e.run();
    assert.ok(e.entry());
    assertBytes(heldPath(s), s);
    assertSafeEvents(logs.events, [s.clonePath]);
    assert.equal(logs.events.at(-1)?.reason, "quarantined");
    assert.equal(logs.events.at(-1)?.path_fingerprint, "0".repeat(64));
  });

  it("1848 M2 HTTP refusal contains only numeric status; throwing logger preserves refusal", async (t) => {
    const s = await seed(false, "completed");
    const error = new RequestError("GET", "/private/path", 503, "glpat-" + "0123456789abcdefghij");
    t.mock.method(client, "getRunOrphanClassification", async () => { throw error; });
    const e = execution(s, true);
    await e.run();
    assertSafeEvents(e.events, [error.body, error.path]);
    assert.equal(e.events.at(-1)?.http_status, 503);
    const logger = { ...nullLogger(), warn: () => { throw error; } };
    const failedStates = () => api.states.filter((state) => state.runId === s.claimant && state.body.status === "failed");
    const before = failedStates().length;
    const retry = execution(s, true, undefined, logger);
    await retry.run();
    assert.equal(failedStates().length, before + 1, "the retry reported its own refusal");
    assert.equal(failedStates().at(-1)?.body.failure_reason,
      "refusing to replace a retained clone owned by another run");
  });

});

describe("atomic runner-clone release (#1315) + owner-derived reclaim (#1319)", () => {
  it("Test 1 (Gap 1, Case A cross-kind): an mr_rework reclaims a TERMINAL issue owner's residue and reseeds at its own slug", async () => {
    const { gitlab } = fakeGitlab();
    const iid = 1401;
    const ownerRunId = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    const claimantRunId = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
    // An ISSUE owner seeded at `.../issue-N`, journaled under branch `agent/issue-N`.
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
    // The claimant is an mr_rework on the SAME branch → slug `agent-issue-N`, so the journal
    // path (`.../issue-N`) diverges from this claimant's computed clone → Case A.
    const freshPath = git.runnerClonePath(bare, `agent-issue-${iid}`);
    // branch NULL exercises the issue_iid-only derivation (the realistic pre-completion case).
    api.setOrphanClassification(ownerRunId, {
      status: "completed",
      repo_id: "r1",
      kind: "issue",
      issue_iid: iid,
      branch: null,
      pipeline_ref: null,
      pipeline_id: null,
    });

    let observed:
      | { worktree: string; freshExists: boolean; residueGone: boolean; journal: ReturnType<typeof readJournal>; quarantineHasResidue: boolean; oldGone: boolean }
      | undefined;
    const factory: ExecutorFactory = () => ({
      homeDir: path.join(homeDir, claimantRunId),
      executor: {
        run: async (ctx) => {
          const dirs = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()) : [];
          observed = {
            worktree: ctx.worktreePath,
            freshExists: fs.existsSync(ctx.worktreePath),
            residueGone: !fs.existsSync(path.join(ctx.worktreePath, "FOREIGN.txt")),
            journal: readJournal(bare, branch),
            quarantineHasResidue: dirs.some((d) => fs.existsSync(path.join(holdingRoot(), d, "FOREIGN.txt"))),
            oldGone: !fs.existsSync(clonePath),
          };
          throw new Error("stop after phaseClone reseed");
        },
      },
    });
    const runner = runnerWith(factory, gitlab, undefined, nullLogger(), { recoveryRetryMs: 5 });
    await runner.execute(gitlabClaim(iid, { run_id: claimantRunId, kind: "mr_rework", branch: `agent/issue-${iid}` }));

    assert.ok(observed, "executor.run was reached, so phaseClone reseeded");
    assert.equal(observed!.worktree, freshPath, "the reseed lands at the mr_rework slug `agent-issue-N`");
    assert.equal(observed!.freshExists, true);
    assert.equal(observed!.residueGone, true, "the fresh clone carries NONE of the owner residue bytes");
    assert.equal(observed!.oldGone, true, "the old `.../issue-N` was RENAMED into the quarantine");
    assert.equal(observed!.quarantineHasResidue, true, "the owner residue was RENAMED to a retained quarantine");
    assert.equal(observed!.journal?.runId, claimantRunId, "the journal is re-owned by the claimant");
    assert.equal(observed!.journal?.clonePath, freshPath, "the journal points at the fresh `agent-issue-N` clone");
  });

  it("Test 2 (Gap 2, Case B same-slug worker-move): reclaim succeeds via the NEW owner-scoped read despite an ownership 404", async () => {
    const { gitlab } = fakeGitlab();
    const iid = 1402;
    const ownerRunId = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
    const claimantRunId = "dddddddd-dddd-4ddd-8ddd-dddddddddddd";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
    // Simulate the worker move: the OLD worker-scoped ownership probe 404s (owner not on this
    // worker), but the NEW owner-scoped orphan-classification read is authoritative.
    api.setOwnershipNotOwned(ownerRunId);
    api.setOrphanClassification(ownerRunId, {
      status: "completed",
      repo_id: "r1",
      kind: "issue",
      issue_iid: iid,
      branch: null,
      pipeline_ref: null,
      pipeline_id: null,
    });

    let observed:
      | { worktree: string; freshExists: boolean; residueGone: boolean; journal: ReturnType<typeof readJournal>; quarantineHasResidue: boolean }
      | undefined;
    const factory: ExecutorFactory = () => ({
      homeDir: path.join(homeDir, claimantRunId),
      executor: {
        run: async (ctx) => {
          const dirs = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()) : [];
          observed = {
            worktree: ctx.worktreePath,
            freshExists: fs.existsSync(ctx.worktreePath),
            residueGone: !fs.existsSync(path.join(ctx.worktreePath, "FOREIGN.txt")),
            journal: readJournal(bare, branch),
            quarantineHasResidue: dirs.some((d) => fs.existsSync(path.join(holdingRoot(), d, "FOREIGN.txt"))),
          };
          throw new Error("stop after phaseClone reseed");
        },
      },
    });
    const runner = runnerWith(factory, gitlab, undefined, nullLogger(), { recoveryRetryMs: 5 });
    await runner.execute(gitlabClaim(iid, { run_id: claimantRunId }));

    assert.ok(observed, "executor.run was reached, so phaseClone reseeded via the owner-scoped read");
    assert.equal(observed!.worktree, clonePath, "the reseed lands at the canonical `.../issue-N`");
    assert.equal(observed!.freshExists, true);
    assert.equal(observed!.residueGone, true, "the fresh clone carries NONE of the owner residue bytes");
    assert.equal(observed!.quarantineHasResidue, true, "the residue was RENAMED to a retained quarantine");
    assert.equal(observed!.journal?.runId, claimantRunId, "the journal is re-owned by the claimant");
    assert.equal(observed!.journal?.clonePath, clonePath);
  });

  it("Test 2b (ci_fix pipeline_id arm, moved-worker default-branch reclaim end-to-end)", async () => {
    const { gitlab } = fakeGitlab();
    const pid = 5150;
    const ownerRunId = "e1111111-1111-4111-8111-111111111111";
    const claimantRunId = "e2222222-2222-4222-8222-222222222222";
    // A ci_fix owner on the default branch: branch `ci-fix/pipeline-5150`, slug `ci-fix-pipeline-5150`.
    const { bare, branch, clonePath } = await seedResidueForBranch(
      `ci-fix/pipeline-${pid}`,
      `ci-fix-pipeline-${pid}`,
      ownerRunId,
      "FOREIGN.txt",
    );
    // The owner-side deriveCloneKey reconstructs `ci-fix/pipeline-5150` from pipeline_id +
    // pipeline_ref + the claimant's default branch "main" → predicates (c)/(d) hold.
    api.setOrphanClassification(ownerRunId, {
      status: "failed",
      repo_id: "r1",
      kind: "ci_fix",
      issue_iid: null,
      branch: null,
      pipeline_ref: "main",
      pipeline_id: pid,
    });

    let observed:
      | { worktree: string; freshExists: boolean; residueGone: boolean; journal: ReturnType<typeof readJournal>; quarantineHasResidue: boolean }
      | undefined;
    const factory: ExecutorFactory = () => ({
      homeDir: path.join(homeDir, claimantRunId),
      executor: {
        run: async (ctx) => {
          const dirs = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()) : [];
          observed = {
            worktree: ctx.worktreePath,
            freshExists: fs.existsSync(ctx.worktreePath),
            residueGone: !fs.existsSync(path.join(ctx.worktreePath, "FOREIGN.txt")),
            journal: readJournal(bare, branch),
            quarantineHasResidue: dirs.some((d) => fs.existsSync(path.join(holdingRoot(), d, "FOREIGN.txt"))),
          };
          throw new Error("stop after phaseClone reseed");
        },
      },
    });
    const runner = runnerWith(factory, gitlab, undefined, nullLogger(), { recoveryRetryMs: 5 });
    await runner.execute(
      gitlabClaim(0, {
        run_id: claimantRunId,
        kind: "ci_fix",
        pipeline: { id: pid, ref: "main", sha: "0".repeat(40), web_url: "https://x/p", failed_jobs: [] },
        repo: { id: "r1", url: "https://x/r", clone_url: fx.originPath, default_branch: "main" },
      }),
    );

    assert.ok(observed, "executor.run was reached, so phaseClone reseeded");
    assert.equal(observed!.worktree, clonePath, "the reseed lands at the ci-fix slug `ci-fix-pipeline-5150`");
    assert.equal(observed!.freshExists, true);
    assert.equal(observed!.residueGone, true, "the fresh clone carries NONE of the owner residue bytes");
    assert.equal(observed!.quarantineHasResidue, true, "the residue was RENAMED to a retained quarantine");
    assert.equal(observed!.journal?.runId, claimantRunId, "the journal is re-owned by the claimant");
    assert.equal(observed!.journal?.clonePath, clonePath);
  });

  // Test 3 — fail closed, one row per predicate. Each row asserts: the model never starts,
  // retireRunnerClone is NEVER called, the run ends failed, the journal + seeded clone are
  // untouched, and no quarantine subtree is created.
  interface FailClosedRow {
    name: string;
    iid: number;
    /** Optional claim-field overrides merged into the claimant's `gitlabClaim`. Absent ⇒ a
     *  plain ISSUE claim on `iid` (the four original rows). A row sets this to make the
     *  claimant a different kind (e.g. a `task` run, whose slug is DECOUPLED from its branch)
     *  so a single predicate can be isolated. */
    claimOverrides?: Record<string, unknown>;
    /** Build the (bare, branch, residue, expected journal) fixture and set the fake's read.
     *  The claimant is an issue run on `iid`, so each row is Case A or Case B as noted. */
    setup: (ctx: {
      iid: number;
      ownerRunId: string;
    }) => Promise<{ bare: string; branch: string; residuePath: string; expectJournal: { runId: string; clonePath: string } }>;
  }

  const failClosedRows: FailClosedRow[] = [
    {
      name: "(b) wrong repo",
      iid: 1411,
      setup: async ({ iid, ownerRunId }) => {
        const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
        api.setOrphanClassification(ownerRunId, {
          status: "completed",
          repo_id: "r2",
          kind: "issue",
          issue_iid: iid,
          branch: null,
          pipeline_ref: null,
          pipeline_id: null,
        });
        return { bare, branch, residuePath: clonePath, expectJournal: { runId: ownerRunId, clonePath } };
      },
    },
    {
      name: "(c) wrong owner-derived branch",
      iid: 1412,
      setup: async ({ iid, ownerRunId }) => {
        const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
        api.setOrphanClassification(ownerRunId, {
          status: "completed",
          repo_id: "r1",
          kind: "issue",
          issue_iid: 9999, // → owner-derived branch `agent/issue-9999` ≠ journal branch
          branch: null,
          pipeline_ref: null,
          pipeline_id: null,
        });
        return { bare, branch, residuePath: clonePath, expectJournal: { runId: ownerRunId, clonePath } };
      },
    },
    {
      name: "(d) wrong in-tree journal path",
      iid: 1413,
      setup: async ({ iid, ownerRunId }) => {
        const bare = await git.ensureClone(fx.originPath);
        const branch = `agent/issue-${iid}`;
        // A DIFFERENT in-tree clone; journal THIS branch to point at it → Case A. (c) passes
        // (owner branch `agent/issue-N`), (d) fails (owner slug `issue-N` ≠ `.../issue-9470`).
        const other = await git.createOrAttachRunnerClone(bare, 9470, noProofReseed, ownerRunId);
        fs.writeFileSync(path.join(other.path, "FOREIGN.txt"), "owner-only bytes\n");
        await git.markRecoveryCapture(bare, other.path, branch, ownerRunId);
        api.setOrphanClassification(ownerRunId, {
          status: "completed",
          repo_id: "r1",
          kind: "issue",
          issue_iid: iid,
          branch: null,
          pipeline_ref: null,
          pipeline_id: null,
        });
        return { bare, branch, residuePath: other.path, expectJournal: { runId: ownerRunId, clonePath: other.path } };
      },
    },
    {
      name: "(malformed) insufficient identity",
      iid: 1414,
      setup: async ({ iid, ownerRunId }) => {
        const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
        // mr_rework with no branch (pipeline_ref null) → deriveCloneKey returns undefined.
        api.setOrphanClassification(ownerRunId, {
          status: "completed",
          repo_id: "r1",
          kind: "mr_rework",
          issue_iid: null,
          branch: null,
          pipeline_ref: null,
          pipeline_id: null,
        });
        return { bare, branch, residuePath: clonePath, expectJournal: { runId: ownerRunId, clonePath } };
      },
    },
    {
      // Isolates predicate (c) — it is the ONLY guard a `task` owner can trip here, because a
      // task's slug is `task-<runId>` (DECOUPLED from its branch), so a mismatched owner-derived
      // BRANCH still reproduces the journaled PATH: (d) passes, only (c) fires. (The issue-kind
      // "(c) wrong owner-derived branch" row above ALSO trips (d), since issue derives both from
      // issue_iid — deleting the (c) line leaves it green, but reddens THIS row.)
      name: "(c-isolated) task owner: branch mismatch but slug/path match",
      iid: 1415,
      claimOverrides: { kind: "task", branch: "uzi/task/foo" },
      setup: async ({ ownerRunId }) => {
        // Seed the OWNER's task clone at branch `uzi/task/foo`, slug `task-<ownerRunId>`: the
        // journal is keyed under `uzi/task/foo` and points at `.../task-<ownerRunId>`. The
        // claimant (a task on `uzi/task/foo`, slug `task-<claimantRunId>`) reads that journal
        // and computes a DIFFERENT path → Case A / CapturePathMismatchError.
        const { bare, branch, clonePath } = await seedResidueForBranch(
          "uzi/task/foo",
          `task-${ownerRunId}`,
          ownerRunId,
          "FOREIGN.txt",
          null, // An unenrolled task has no checkpoint key, as runnerCloneForClaim supplies.
        );
        // Owner-derived branch `uzi/task/DIFFERENT` ≠ journal branch `uzi/task/foo` → (c) FIRES,
        // but owner-derived slug `task-<ownerRunId>` reproduces the journaled path exactly → (d)
        // PASSES. This is the scenario predicate (c) exclusively guards.
        api.setOrphanClassification(ownerRunId, {
          status: "completed",
          repo_id: "r1",
          kind: "task",
          issue_iid: null,
          branch: "uzi/task/DIFFERENT",
          pipeline_ref: null,
          pipeline_id: null,
        });
        return { bare, branch, residuePath: clonePath, expectJournal: { runId: ownerRunId, clonePath } };
      },
    },
  ];

  for (const row of failClosedRows) {
    it(`Test 3: fail closed ${row.name} — no probe-driven reclaim, journal & clone untouched`, async () => {
      const { gitlab } = fakeGitlab();
      const ownerRunId = `f0000000-0000-4000-8000-00000000${row.iid}`;
      const claimantRunId = `f1000000-0000-4000-8000-00000000${row.iid}`;
      const { bare, branch, residuePath, expectJournal } = await row.setup({ iid: row.iid, ownerRunId });

      let retireCalls = 0;
      const origRetire = git.retireRunnerClone.bind(git);
      git.retireRunnerClone = async (b, c, br, r, o) => {
        retireCalls++;
        return origRetire(b, c, br, r, o);
      };
      let ran = false;
      const factory: ExecutorFactory = () => ({
        homeDir: path.join(homeDir, claimantRunId),
        executor: {
          run: async () => {
            ran = true;
            throw new Error("the model must never start on a fail-closed clone");
          },
        },
      });
      const logs = diagnosticLogger();
      const runner = runnerWith(factory, gitlab, undefined, logs.logger, { recoveryRetryMs: 5 });
      try {
        await runner.execute(gitlabClaim(row.iid, { run_id: claimantRunId, ...row.claimOverrides }));
      } finally {
        git.retireRunnerClone = origRetire;
      }

      assertSafeEvents(logs.events);
      assert.equal(logs.events.at(-1)?.event, "orphan_reclaim_refused");
      assert.equal(ran, false, "the model never starts");
      assert.equal(logs.events.at(-1)?.reason, row.iid === 1411 ? "repo_mismatch" : row.iid === 1413 ? "path_mismatch" : row.iid === 1414 ? "malformed_identity" : "branch_mismatch");
      assert.equal(retireCalls, 0, "retireRunnerClone is NEVER called on an unmet predicate");
      const failure = api.states.filter((s) => s.runId === claimantRunId && s.body.status === "failed").at(-1)?.body.failure_reason;
      assert.equal(failure, row.iid === 1413 || row.iid === 1415
        ? "recovery journal points at a different clone path than this branch's computed clone"
        : "refusing to replace a retained clone owned by another run");
      assert.ok(!String(failure).includes(residuePath), "failure_reason excludes the journaled worker path");
      assert.deepEqual(readJournal(bare, branch), expectJournal, "the journal is untouched");
      assert.equal(
        fs.readFileSync(path.join(residuePath, "FOREIGN.txt"), "utf8"),
        "owner-only bytes\n",
        "the seeded clone is untouched",
      );
      assert.equal(fs.existsSync(holdingRoot()), false, "no quarantine subtree is created");
    });
  }

  // Test 4 — fail closed on the probe itself. issue owner + claimant issue run (Case B).
  for (const scenario of ["non-terminal", "404", "transient"] as const) {
    it(`Test 4: fail closed on probe (${scenario}) — no reclaim, journal & clone untouched`, async () => {
      const { gitlab } = fakeGitlab();
      const n = scenario === "non-terminal" ? 1 : scenario === "404" ? 2 : 3;
      const iid = 1420 + n;
      const ownerRunId = `a3000000-0000-4000-8000-00000000000${n}`;
      const claimantRunId = `a4000000-0000-4000-8000-00000000000${n}`;
      const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "FOREIGN.txt");
      if (scenario === "non-terminal") {
        api.setOrphanClassification(ownerRunId, {
          status: "running",
          repo_id: "r1",
          kind: "issue",
          issue_iid: iid,
          branch: null,
          pipeline_ref: null,
          pipeline_id: null,
        });
      } else if (scenario === "404") {
        api.setOrphanNotFound(ownerRunId);
      } else {
        api.failOrphanClassification(ownerRunId, 503);
      }

      let retireCalls = 0;
      const origRetire = git.retireRunnerClone.bind(git);
      git.retireRunnerClone = async (b, c, br, r, o) => {
        retireCalls++;
        return origRetire(b, c, br, r, o);
      };
      let ran = false;
      const factory: ExecutorFactory = () => ({
        homeDir: path.join(homeDir, claimantRunId),
        executor: {
          run: async () => {
            ran = true;
            throw new Error("the model must never start on a fail-closed clone");
          },
        },
      });
      const logs = diagnosticLogger();
      const runner = runnerWith(factory, gitlab, undefined, logs.logger, { recoveryRetryMs: 5 });
      try {
        await runner.execute(gitlabClaim(iid, { run_id: claimantRunId }));
      } finally {
        git.retireRunnerClone = origRetire;
      }

      assertSafeEvents(logs.events);
      assert.equal(logs.events.at(-1)?.event, "orphan_reclaim_refused");
      assert.equal(ran, false, "the model never starts");
      assert.equal(logs.events.at(-1)?.reason, scenario === "non-terminal" ? "nonterminal_owner" : "http");
      assert.equal(logs.events.at(-1)?.http_status, scenario === "non-terminal" ? undefined : scenario === "404" ? 404 : 503);
      assert.equal(retireCalls, 0, "no reclaim on a non-terminal / 404 / transient probe");
      assert.ok(api.states.some((s) => s.body.status === "failed"), "the run fails closed");
      assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath }, "the journal is untouched");
      assert.equal(
        fs.readFileSync(path.join(clonePath, "FOREIGN.txt"), "utf8"),
        "owner-only bytes\n",
        "the canonical clone is untouched",
      );
      assert.equal(fs.existsSync(holdingRoot()), false, "no quarantine subtree is created");
    });
  }

  it("T4: the owner's terminal retire releases the canonical even when the trash delete fails", async () => {
    const iid = 1420;
    const ownerRunId = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "TRASH_ME.txt");
    const hRoot = holdingRoot();
    // Make ONLY the post-rename trash delete fail (targeted by path so no other fs.rm is
    // affected); this file's tests run in an isolated process, and we restore in finally.
    const origRm = fsp.rm.bind(fsp);
    (fsp as { rm: typeof fsp.rm }).rm = (async (p: fs.PathLike, opts?: Parameters<typeof origRm>[1]) => {
      if (String(p).startsWith(hRoot)) throw Object.assign(new Error("injected trash delete failure"), { code: "EPERM" });
      return origRm(p, opts);
    }) as typeof fsp.rm;
    try {
      await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true });
    } finally {
      (fsp as { rm: typeof fsp.rm }).rm = origRm;
    }

    // The RELEASE (atomic rename + journal clear) is durable regardless of disposal.
    assert.equal(fs.existsSync(clonePath), false, "the canonical is free (renamed away)");
    assert.equal(readJournal(bare, branch), undefined, "the (runId, clonePath) journal is cleared");
    // The isolated trash residue remains (the delete failed), and NOT at canonical.
    const dirs = fs.readdirSync(hRoot);
    assert.equal(dirs.length, 1, "the failed delete leaves exactly the one isolated trash dir");
    assert.equal(fs.readFileSync(path.join(hRoot, dirs[0]!, "TRASH_ME.txt"), "utf8"), "owner-only bytes\n");
    // A subsequent run seeds cleanly on the now-free branch.
    const reseeded = await git.createOrAttachRunnerClone(bare, iid, noProofReseed, "ffffffff-ffff-4fff-8fff-ffffffffffff");
    assert.equal(reseeded.path, clonePath);
    assert.equal(fs.existsSync(clonePath), true);
  });

  it("T5: a journal rewritten between the guard and retire makes retire move NOTHING", async () => {
    const iid = 1430;
    const ownerRunId = "11111111-1111-4111-8111-111111111111";
    const successorRunId = "22222222-2222-4222-8222-222222222222";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "SUCCESSOR.txt");
    // The lock gap: after the guard threw ForeignCaptureBlockedError(ownerRunId), a
    // successor re-journals the SAME canonical path under a DIFFERENT runId.
    writeFixtureJournal(bare, branch, successorRunId, clonePath);

    await assert.rejects(
      git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: false }),
      CapturePathMismatchError,
      "retire fails closed on a pre-rename pair mismatch",
    );

    assert.equal(fs.existsSync(clonePath), true, "the successor's clone is untouched");
    assert.equal(fs.readFileSync(path.join(clonePath, "SUCCESSOR.txt"), "utf8"), "owner-only bytes\n");
    assert.deepEqual(readJournal(bare, branch), { runId: successorRunId, clonePath }, "the successor journal is untouched");
    assert.equal(fs.existsSync(holdingRoot()), false, "nothing was moved to a quarantine");
  });

  it("T6: the quarantine is OUTSIDE runnerRoot and the holding subtree is mode 0700", async () => {
    const iid = 1440;
    const ownerRunId = "33333333-3333-4333-8333-333333333333";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "Q.txt");
    fs.writeFileSync(path.join(clonePath, ".uzi", "scratch", "gate-log.test"), "done");
    await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: false });
    assert.equal(fs.existsSync(path.join(clonePath, ".uzi", "scratch")), false, "quarantine removes scratch from the canonical clone path");

    const hRoot = holdingRoot();
    assert.equal(fs.existsSync(hRoot), true);
    assert.ok(
      !hRoot.startsWith(runnerRoot() + path.sep) && hRoot !== runnerRoot(),
      "the quarantine root is a SIBLING of runnerRoot, never under the runner-writable tree",
    );
    const mode = fs.statSync(hRoot).mode & 0o777;
    assert.equal(mode & 0o077, 0, "the holding subtree grants NOTHING to group/other");
    assert.equal(mode & 0o700, 0o700, "the owner holds rwx on the holding subtree (0700)");
    const dirs = fs.readdirSync(hRoot);
    assert.equal(dirs.length, 1, "the residue is retained (discard:false)");
    assert.equal(fs.existsSync(path.join(hRoot, dirs[0]!, "Q.txt")), true);
    assert.equal(fs.readFileSync(path.join(hRoot, dirs[0]!, ".uzi", "scratch", "gate-log.test"), "utf8"), "done");
  });

  it("settled retirement removes scratch with the discarded runner clone", async () => {
    const ownerRunId = "34343434-3434-4434-8434-343434343434";
    const { bare, branch, clonePath } = await seedResidue(1441, ownerRunId, "Q.txt");
    fs.writeFileSync(path.join(clonePath, ".uzi", "scratch", "gate-log.test"), "done");
    await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true });
    assert.equal(fs.existsSync(clonePath), false);
    assert.equal(readJournal(bare, branch), undefined);
    assert.deepEqual(fs.readdirSync(holdingRoot()), []);
  });

  it("issue #1783: a failed `retired` ledger append neither fails the retire nor leaks the holding copy", async () => {
    const ownerRunId = "35353535-3535-4535-8535-353535353535";
    const { bare, branch, clonePath } = await seedResidue(1442, ownerRunId, "Q.txt");
    type Append = (b: string, br: string, e: { state: string }) => Promise<void>;
    const target = git as unknown as { appendAttemptLedger: Append };
    const orig = target.appendAttemptLedger;
    let failed = 0;
    target.appendAttemptLedger = async function (this: unknown, b, br, e) {
      if (e.state === "retired") {
        failed++;
        throw new Error("injected ledger append failure");
      }
      return orig.call(this, b, br, e);
    };
    try {
      await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true, attemptId: "20260927T000000Z-g1-0123456789abcdef" });
    } finally {
      target.appendAttemptLedger = orig;
    }
    assert.equal(failed, 1, "the retired append was attempted and failed");
    assert.equal(fs.existsSync(clonePath), false, "the canonical is free");
    assert.equal(readJournal(bare, branch), undefined, "the journal is cleared");
    assert.deepEqual(fs.readdirSync(holdingRoot()), [], "step 6 still discarded the holding copy");
  });

  it("T7a: a missing SOURCE is treated as already-free (journal cleared, no throw)", async () => {
    const iid = 1450;
    const ownerRunId = "44444444-4444-4444-8444-444444444444";
    const bare = await git.ensureClone(fx.originPath);
    const branch = `agent/issue-${iid}`;
    const clonePath = worktreeDirFor(iid); // under runnerRoot, but NEVER created on disk
    await git.markRecoveryCapture(bare, clonePath, branch, ownerRunId);

    // rename ENOENT -> lstat(source) ENOENT -> canonical already free -> clear the journal.
    await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true });
    assert.equal(readJournal(bare, branch), undefined, "a confirmed-free canonical clears the journal");
  });

  it("T7b: a rename ENOENT with the source present surfaces as a real error (journal intact)", async () => {
    const iid = 1451;
    const ownerRunId = "55555555-5555-4555-8555-555555555555";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "KEEP.txt");
    // Simulate a rename ENOENT (a DESTINATION-parent problem) while the SOURCE is present.
    const origRename = fsp.rename.bind(fsp);
    (fsp as { rename: typeof fsp.rename }).rename = (async () => {
      throw Object.assign(new Error("simulated missing destination parent"), { code: "ENOENT" });
    }) as typeof fsp.rename;
    try {
      await assert.rejects(
        git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true }),
        /simulated missing destination parent/,
        "a rename ENOENT while the source is present is a REAL error, never treated as free",
      );
    } finally {
      (fsp as { rename: typeof fsp.rename }).rename = origRename;
    }
    assert.equal(fs.readFileSync(path.join(clonePath, "KEEP.txt"), "utf8"), "owner-only bytes\n", "the source is untouched");
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath }, "the journal is NOT cleared");
  });

  it("T8: a journaled clonePath OUTSIDE runnerRoot fails closed and moves nothing", async () => {
    const iid = 1460;
    const ownerRunId = "66666666-6666-4666-8666-666666666666";
    const bare = await git.ensureClone(fx.originPath);
    const branch = `agent/issue-${iid}`;
    // A journaled path OUTSIDE the runner-writable tree (a sibling under dataDir).
    const outside = path.join(fx.dataDir, "not-runner", "evil-clone");
    fs.mkdirSync(outside, { recursive: true });
    fs.writeFileSync(path.join(outside, "OUTSIDE.txt"), "outside bytes\n");
    await git.markRecoveryCapture(bare, outside, branch, ownerRunId);

    await assert.rejects(
      git.retireRunnerClone(bare, outside, branch, ownerRunId, { discard: true }),
      CapturePathMismatchError,
      "a path outside runnerRoot is never retired, whatever the journal claims",
    );
    assert.equal(fs.existsSync(outside), true, "the out-of-tree path is not moved");
    assert.equal(fs.readFileSync(path.join(outside, "OUTSIDE.txt"), "utf8"), "outside bytes\n");
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath: outside }, "the journal is untouched");
  });

  it("T1(git): the guard classifies same-run / same-path-foreign / different-path", async () => {
    const iid = 1480;
    const ownerRunId = "99999999-9999-4999-8999-999999999999";
    const foreignRunId = "aaaaaaaa-1111-4aaa-8aaa-aaaaaaaaaaaa";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "GUARD.txt");

    // Case C — same run: PendingRecoveryCaptureError.
    await assert.rejects(
      git.createOrAttachRunnerClone(bare, iid, noProofReseed, ownerRunId),
      (err: unknown) => {
        assert.equal((err as Error).name, "PendingRecoveryCaptureError");
        return true;
      },
      "same-run reseed must be captured first",
    );
    // Case B — same canonical path, foreign owner: ForeignCaptureBlockedError with fields.
    await assert.rejects(
      git.createOrAttachRunnerClone(bare, iid, noProofReseed, foreignRunId),
      (err: unknown) => {
        assert.ok(err instanceof ForeignCaptureBlockedError);
        assert.equal(err.ownerRunId, ownerRunId);
        assert.equal(err.clonePath, clonePath);
        assert.equal(err.branch, branch);
        return true;
      },
      "same-path foreign owner is the reclaimable case",
    );
    // Case A — a different clone key computes a different path: CapturePathMismatchError.
    await assert.rejects(
      git.runnerCloneForBranch(bare, branch, "different-kind-clone", noProofReseed, foreignRunId),
      (err: unknown) => {
        assert.ok(err instanceof CapturePathMismatchError);
        assert.equal(err.journaledPath, clonePath);
        assert.equal(err.branch, branch);
        // issue #1319: ownerRunId is now load-bearing — the runner's Case A reclaim probes it.
        assert.equal(err.ownerRunId, ownerRunId);
        return true;
      },
      "a different clone key is the runner's owner-derived reclaim case (#1319)",
    );
    // The journal is untouched by all three fail-closed classifications.
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath });
  });
});

// issue #1354 — retireRunnerClone's EXDEV fallback. On a docker-lane (dind) worker
// `/data/runner` (runnerRoot) is a separate emptyDir while `/data/runner-quarantine`
// (the retire destination) is on the `/data` PVC — DIFFERENT devices — so the step-4
// `fs.rename(clonePath, holdingDest)` returns EXDEV and the old catch (ENOENT-only)
// rethrew it, wedging the run in a re-park loop. The fix frees the canonical with an
// intra-device atomic rename into a scratch parent under runnerRoot (same device, never
// EXDEV, survives a daemon file-hold), preserving the #1315 invariant that the journaled
// canonical is freed ONLY by an atomic rename — never a direct recursive rm of residue.
//
// These tests faithfully model docker-lane by monkeypatching `fsp.rename` PATH-SELECTIVELY:
// a rename whose destination is under holdingRoot() (the PVC) throws EXDEV, while the
// intra-device scratch rename (destination under runnerRoot()) delegates to the real
// rename. `fsp.cp`/`fsp.rm` stay real unless a specific test needs otherwise. The existing
// #1315 tests (T4/T5/T6/T7a/T7b/T8) never patch rename, so their same-filesystem renames
// still succeed and never enter the EXDEV branch.
describe("retireRunnerClone EXDEV fallback (#1354)", () => {
  /** Model docker-lane: a rename whose DEST is under the PVC quarantine throws EXDEV, so the
   *  intra-device scratch rename (dest under runnerRoot) is the only one that can succeed.
   *  `onScratch`, when given, overrides the scratch rename (dest under `runnerRoot/.retire-`)
   *  so a test can make ONLY that rename fail. Returns a restore fn to call in a finally. */
  function stubDockerLaneRename(
    onScratch?: (from: fs.PathLike, to: fs.PathLike) => Promise<never>,
  ): () => void {
    const orig = fsp.rename.bind(fsp);
    (fsp as { rename: typeof fsp.rename }).rename = (async (from: fs.PathLike, to: fs.PathLike) => {
      const dest = String(to);
      if (dest.startsWith(holdingRoot())) {
        throw Object.assign(new Error("EXDEV: cross-device link not permitted"), { code: "EXDEV" });
      }
      if (onScratch && dest.startsWith(path.join(runnerRoot(), ".retire-"))) {
        return onScratch(from, to);
      }
      return orig(from, to);
    }) as typeof fsp.rename;
    return () => {
      (fsp as { rename: typeof fsp.rename }).rename = orig;
    };
  }

  const scratchDirs = (): string[] => fs.readdirSync(runnerRoot()).filter((d) => d.startsWith(".retire-"));

  async function bindAndMoveSocket(
    server: net.Server,
    clonePath: string,
    move: (from: string, to: string) => void,
    retire: () => Promise<void>,
  ): Promise<void> {
    const short = shortUnixSocket();
    let bound = false;
    try {
      await listenUnix(server, short.socket);
      bound = true;
      move(short.socket, path.join(clonePath, ".sock"));
      await retire();
    } finally {
      try {
        if (bound) {
          await new Promise<void>((resolve) => server.close(() => resolve()));
        }
      } finally {
        short.dispose();
      }
    }
  }

  it("T1354-a (discard EXDEV): the atomic rename frees the canonical past a FIFO + socket; no quarantine retained", async () => {
    const iid = 1470;
    const ownerRunId = "d1354001-0000-4000-8000-000000000001";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "DISCARD.txt");
    // A FIFO and a bound UNIX socket inside the clone — fs.cp throws on these, so the fact
    // the discard path frees the clone anyway proves it never copies (pure atomic rename,
    // which is exactly what tolerates the git fsmonitor socket on a real docker-lane clone).
    // Bind at a short path first, then move the live socket node into the clone: macOS caps UNIX
    // socket addresses at 104 bytes, while this fixture's intentionally nested clone path is longer.
    // Issue #2044: under a Codex run's TMPDIR even fx.dataDir is too long, so the short path comes
    // from shortUnixSocket.
    execFileSync("mkfifo", [path.join(clonePath, "worktree.fifo")]);
    const server = net.createServer();
    await bindAndMoveSocket(server, clonePath, fs.renameSync, async () => {
      const restore = stubDockerLaneRename();
      try {
        await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true });
      } finally {
        restore();
      }
    });

    assert.equal(fs.existsSync(clonePath), false, "the canonical is freed by the intra-device atomic rename");
    assert.equal(readJournal(bare, branch), undefined, "the journal is cleared once the rename frees the canonical");
    const q = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()) : [];
    assert.equal(q.length, 0, "the discard path retains NO quarantine subtree");
    assert.equal(scratchDirs().length, 0, "the intra-device scratch parent is disposed out of the lock");
  });

  it("T1354-a socket move failure preserves the error and closes the bound server", { timeout: 5000 }, async () => {
    const { clonePath } = await seedResidue(1477, "d1354007-0000-4000-8000-000000000007", "MOVE.txt");
    const server = net.createServer();
    const moveError = new Error("T1354-a socket move failed");
    let movedAfterBind = false;
    try {
      await assert.rejects(
        bindAndMoveSocket(server, clonePath, (from) => {
          movedAfterBind = server.listening && fs.existsSync(from);
          throw moveError;
        }, async () => {}),
        (error: unknown) => error === moveError,
      );
      assert.equal(movedAfterBind, true, "the move fails after the socket is bound");
      assert.equal(server.listening, false, "a failed socket move closes the bound server");
    } finally {
      if (server.listening) {
        await new Promise<void>((resolve) => server.close(() => resolve()));
      }
    }
  });

  it("T1354-a bind failure preserves the original listen error", { timeout: 5000 }, async () => {
    const server = net.createServer();
    const listenError = new Error("T1354-a socket bind failed");
    server.listen = (() => {
      queueMicrotask(() => server.emit("error", listenError));
      return server;
    }) as typeof server.listen;
    let moveCalled = false;
    await assert.rejects(
      bindAndMoveSocket(server, runnerRoot(), () => { moveCalled = true; }, async () => {}),
      (error: unknown) => error === listenError,
    );
    assert.equal(moveCalled, false, "a failed bind never attempts the move");
    assert.equal(server.listening, false, "a failed bind leaves the server unbound");
  });

  it("T1354-b (!discard EXDEV): copy-before-free keeps a symlink-faithful quarantine and skips the FIFO", async () => {
    const iid = 1471;
    const ownerRunId = "d1354002-0000-4000-8000-000000000002";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "KEEP.txt");
    // A symlink pointing OUTSIDE the clone tree, and a FIFO (fs.cp throws on a FIFO, so the
    // filter must skip it).
    const outsideTarget = path.join(fx.dataDir, "outside-target.txt");
    fs.writeFileSync(outsideTarget, "outside\n");
    fs.symlinkSync(outsideTarget, path.join(clonePath, "outlink"));
    execFileSync("mkfifo", [path.join(clonePath, "worktree.fifo")]);

    const restore = stubDockerLaneRename();
    try {
      await git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: false });
    } finally {
      restore();
    }

    assert.equal(fs.existsSync(clonePath), false, "the canonical is freed after the copy completes");
    assert.equal(readJournal(bare, branch), undefined, "the journal is cleared");
    const q = fs.readdirSync(holdingRoot());
    assert.equal(q.length, 1, "the quarantine subtree is RETAINED (discard:false)");
    const held = path.join(holdingRoot(), q[0]!);
    assert.equal(fs.readFileSync(path.join(held, "KEEP.txt"), "utf8"), "owner-only bytes\n", "the tree was copied");
    const copiedLink = path.join(held, "outlink");
    assert.equal(fs.lstatSync(copiedLink).isSymbolicLink(), true, "the symlink is copied AS a link, not dereferenced");
    assert.equal(fs.readlinkSync(copiedLink), outsideTarget, "the symlink target is preserved verbatim");
    assert.equal(fs.existsSync(path.join(held, "worktree.fifo")), false, "the FIFO is skipped by the filter");
    assert.equal(scratchDirs().length, 0, "the intra-device scratch parent is disposed out of the lock");
  });

  // T1354-c — the discriminating partial-rm-then-throw test. The scratch-disposal recursive
  // rm deletes an inner entry then THROWS, constructed so the top-level scratch dir stays
  // present. The forbidden mutant (a direct recursive rm of the journaled canonical BEFORE
  // the journal clear) would, under the same partial failure, leave the canonical
  // partial/present with a live journal → a permanent capture-guard wedge. Here we assert
  // that at the moment the rm throws the canonical is ALREADY gone (via the rename) and the
  // journal ALREADY cleared, that the fault targeted the SCRATCH (never clonePath), and that
  // a subsequent claim reseeds without any capture-guard error. Each claimant runs on its
  // OWN seeded fixture: a same-runId claim (Case C, would-be PendingRecoveryCaptureError) and
  // a different-runId claim (would-be ForeignCaptureBlockedError), for both discard values.
  async function partialDisposalNoWedge(o: {
    iid: number;
    ownerRunId: string;
    discard: boolean;
    claimantRunId: string;
  }): Promise<void> {
    const { bare, branch, clonePath } = await seedResidue(o.iid, o.ownerRunId, "MARK.txt");
    let rmFaultTarget: string | undefined;
    let cloneGoneAtFault: boolean | undefined;
    let journalClearedAtFault: boolean | undefined;

    const restoreRename = stubDockerLaneRename();
    const origRm = fsp.rm.bind(fsp);
    let injected = false;
    // Intercept the FIRST recursive rm of EITHER the scratch parent OR the canonical: the
    // correct code only ever recursively rm's the SCRATCH (the canonical was atomically
    // renamed away), whereas the forbidden mutant (a direct recursive rm of the journaled
    // canonical before the journal clear) would recursively rm clonePath here. Whatever the
    // target, delete ONE inner entry then THROW, leaving the top-level dir PRESENT — so the
    // mutant would leave the canonical partial/present with a live journal.
    (fsp as { rm: typeof fsp.rm }).rm = (async (p: fs.PathLike, opts?: Parameters<typeof origRm>[1]) => {
      const target = String(p);
      const matched = !injected && (target === clonePath || target.startsWith(path.join(runnerRoot(), ".retire-")));
      if (matched) {
        injected = true;
        rmFaultTarget = target;
        cloneGoneAtFault = !fs.existsSync(clonePath);
        journalClearedAtFault = readJournal(bare, branch) === undefined;
        const inner = fs.existsSync(target) ? fs.readdirSync(target) : [];
        if (inner.length > 0) await origRm(path.join(target, inner[0]!), { recursive: true, force: true });
        throw Object.assign(new Error("injected recursive-rm partial failure"), { code: "EIO" });
      }
      return origRm(p, opts);
    }) as typeof fsp.rm;

    try {
      // Disposal is out-of-lock and best-effort (.catch), so retire itself RESOLVES.
      await git.retireRunnerClone(bare, clonePath, branch, o.ownerRunId, { discard: o.discard });
    } finally {
      restoreRename();
      (fsp as { rm: typeof fsp.rm }).rm = origRm;
    }

    assert.ok(rmFaultTarget, "the scratch disposal rm was attempted");
    assert.ok(
      rmFaultTarget!.startsWith(path.join(runnerRoot(), ".retire-")),
      "the disposal fault target is the SCRATCH parent",
    );
    assert.notEqual(rmFaultTarget, clonePath, "the disposal NEVER recursively rm's the journaled canonical directly");
    assert.equal(cloneGoneAtFault, true, "at the moment the rm throws, the canonical is ALREADY freed (via the rename)");
    assert.equal(journalClearedAtFault, true, "at the moment the rm throws, the journal is ALREADY cleared");

    assert.equal(scratchDirs().length, 1, "the partial disposal left the top-level scratch dir present (harmless)");
    assert.equal(fs.existsSync(clonePath), false, "the canonical remains free after the failed disposal");
    assert.equal(readJournal(bare, branch), undefined, "the journal remains cleared after the failed disposal");
    if (!o.discard) {
      const q = fs.readdirSync(holdingRoot());
      assert.equal(q.length, 1, "!discard retains the COMPLETE quarantine copy despite the disposal failure");
      assert.equal(fs.readFileSync(path.join(holdingRoot(), q[0]!, "MARK.txt"), "utf8"), "owner-only bytes\n");
    }

    // The negative, broadened: the subsequent claim throws NONE of the capture-guard errors.
    const reseeded = await git
      .createOrAttachRunnerClone(bare, o.iid, noProofReseed, o.claimantRunId)
      .catch((err: unknown) => assert.fail(`the subsequent claim wedged: ${(err as Error).name}: ${(err as Error).message}`));
    assert.equal(reseeded.path, clonePath, "the reseed lands cleanly at the now-free canonical");
    assert.equal(fs.existsSync(clonePath), true, "the reseed recreated the canonical clone");
  }

  let caseN = 0;
  for (const discard of [true, false]) {
    for (const claimant of ["same-run", "different-run"] as const) {
      caseN++;
      const n = caseN;
      it(`T1354-c (discard=${discard}, ${claimant}): a partial scratch-disposal is survivable — no capture-guard wedge`, async () => {
        const iid = 1471 + n; // 1472..1475
        const ownerRunId = `d1354c${n}0-0000-4000-8000-000000000003`;
        const claimantRunId = claimant === "same-run" ? ownerRunId : `d1354c${n}1-0000-4000-8000-000000000004`;
        await partialDisposalNoWedge({ iid, ownerRunId, discard, claimantRunId });
      });
    }
  }

  for (const discard of [true, false]) {
    it(`T1354-d (discard=${discard}): a journal-clear failure AFTER the rename blocks reseeding with custody retained`, async () => {
      const iid = discard ? 1476 : 1477;
      const ownerRunId = `d1354d${discard ? "1" : "0"}0-0000-4000-8000-000000000006`;
      const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "MARK.txt");

      const restoreRename = stubDockerLaneRename();
      type RunGit = (cwd: string | undefined, args: string[], pat?: string, scope?: string, username?: string) => Promise<string>;
      const gitAny = git as unknown as { runGit: RunGit };
      const origRunGit = gitAny.runGit.bind(git);
      gitAny.runGit = (async (cwd, args, pat, scope, username) => {
        // The journal CLEAR is the only config write with an empty value; the --list reads
        // and markRecoveryCapture (a JSON value) pass through untouched.
        if (args[0] === "config" && args[3] === "") throw new Error("injected journal-clear failure");
        return origRunGit(cwd, args, pat, scope, username);
      }) as RunGit;

      try {
        await assert.rejects(
          git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard }),
          /injected journal-clear failure/,
          "the clear failure surfaces (the rename already freed the canonical)",
        );
      } finally {
        restoreRename();
        gitAny.runGit = origRunGit;
      }

      assert.equal(fs.existsSync(clonePath), false, "the canonical is gone: the rename freed it BEFORE the clear failed");
      assert.deepEqual(
        readJournal(bare, branch),
        { runId: ownerRunId, clonePath },
        "the journal is left STALE by the failed clear, still naming the now-gone canonical",
      );
      if (!discard) {
        const q = fs.readdirSync(holdingRoot());
        assert.equal(q.length, 1, "the already-complete PVC copy survives the clear failure (copied before the rename)");
        assert.equal(fs.readFileSync(path.join(holdingRoot(), q[0]!, "MARK.txt"), "utf8"), "owner-only bytes\n");
      }
      const retainedJournal = readJournal(bare, branch);
      const saved = [...scratchDirs().map(name => path.join(runnerRoot(), name, "clone")), ...(fs.existsSync(holdingRoot())
        ? fs.readdirSync(holdingRoot()).map(name => path.join(holdingRoot(), name)) : [])]
        .filter(dir => fs.existsSync(path.join(dir, "MARK.txt")));
      assert.ok(saved.length > 0, "renamed source or holding copy retains the only bytes");
      await assert.rejects(git.createOrAttachRunnerClone(bare, iid, noProofReseed, ownerRunId), /known recovery source is missing/);
      assert.equal(fs.existsSync(clonePath), false, "no replacement clone can enter a model");
      assert.deepEqual(readJournal(bare, branch), retainedJournal);
      for (const dir of saved) assert.equal(fs.readFileSync(path.join(dir, "MARK.txt"), "utf8"), "owner-only bytes\n");
    });
  }

  it("T1354-e (!discard EXDEV): a copy failure removes the incomplete quarantine; canonical + journal intact", async () => {
    const iid = 1478;
    const ownerRunId = "d1354005-0000-4000-8000-000000000005";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "KEEP.txt");
    const restoreRename = stubDockerLaneRename();
    const origCp = fsp.cp.bind(fsp);
    (fsp as { cp: typeof fsp.cp }).cp = (async () => {
      throw Object.assign(new Error("injected copy failure"), { code: "EIO" });
    }) as typeof fsp.cp;
    try {
      await assert.rejects(
        git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: false }),
        /injected copy failure/,
      );
    } finally {
      restoreRename();
      (fsp as { cp: typeof fsp.cp }).cp = origCp;
    }
    assert.equal(fs.existsSync(clonePath), true, "the canonical is intact (copy-before-free never freed it)");
    assert.equal(fs.readFileSync(path.join(clonePath, "KEEP.txt"), "utf8"), "owner-only bytes\n");
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath }, "the journal is intact");
    const q = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()) : [];
    assert.equal(q.length, 0, "the incomplete quarantine copy was removed on failure");
    assert.equal(scratchDirs().length, 0, "no scratch parent is created when the copy fails first");
  });

  it("T1354-f (!discard EXDEV): a post-copy scratch-rename failure RETAINS the completed quarantine; canonical + journal intact", async () => {
    const iid = 1479;
    const ownerRunId = "d1354006-0000-4000-8000-000000000006";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "KEEP.txt");
    // ONLY the intra-device scratch rename throws a real (non-ENOENT, source-present) error;
    // the copy into holdingDest completes first via the real fs.cp.
    const restoreRename = stubDockerLaneRename(async () => {
      throw Object.assign(new Error("injected scratch rename failure"), { code: "EACCES" });
    });
    try {
      await assert.rejects(
        git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: false }),
        /injected scratch rename failure/,
      );
    } finally {
      restoreRename();
    }
    assert.equal(fs.existsSync(clonePath), true, "the canonical is intact (the scratch rename failed before freeing it)");
    assert.equal(fs.readFileSync(path.join(clonePath, "KEEP.txt"), "utf8"), "owner-only bytes\n");
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath }, "the journal is intact");
    const q = fs.readdirSync(holdingRoot());
    assert.equal(q.length, 1, "the completed PVC copy is RETAINED, never deleted on a rename failure");
    assert.equal(fs.readFileSync(path.join(holdingRoot(), q[0]!, "KEEP.txt"), "utf8"), "owner-only bytes\n");
  });

  it("T1354-g: the scratch parent is created EXCLUSIVELY (non-recursive, mode 0700); a pre-planted path fails closed", async () => {
    const iid = 1480;
    const ownerRunId = "d1354007-0000-4000-8000-000000000007";
    const { bare, branch, clonePath } = await seedResidue(iid, ownerRunId, "KEEP.txt");
    const restoreRename = stubDockerLaneRename();
    const origMkdir = fsp.mkdir.bind(fsp);
    let scratchMode: number | undefined;
    let scratchRecursive: boolean | undefined;
    (fsp as { mkdir: typeof fsp.mkdir }).mkdir = (async (p: fs.PathLike, opts?: Parameters<typeof origMkdir>[1]) => {
      if (String(p).startsWith(path.join(runnerRoot(), ".retire-"))) {
        const o = (typeof opts === "object" && opts !== null ? opts : {}) as { mode?: number; recursive?: boolean };
        scratchMode = o.mode;
        scratchRecursive = o.recursive;
        // Model a pre-planted path / type-surprise: an exclusive (non-recursive) mkdir
        // throws EEXIST, so the retire fails closed rather than reusing a runner-planted dir.
        throw Object.assign(new Error("EEXIST: scratch parent already exists"), { code: "EEXIST" });
      }
      return origMkdir(p, opts);
    }) as typeof fsp.mkdir;
    try {
      await assert.rejects(
        git.retireRunnerClone(bare, clonePath, branch, ownerRunId, { discard: true }),
        /EEXIST/,
        "a pre-planted scratch parent makes the retire fail closed",
      );
    } finally {
      restoreRename();
      (fsp as { mkdir: typeof fsp.mkdir }).mkdir = origMkdir;
    }
    assert.equal(scratchMode, 0o700, "the scratch parent is created with mode 0700");
    assert.notEqual(scratchRecursive, true, "the scratch mkdir is NON-recursive (exclusive create — fails closed on EEXIST)");
    assert.equal(fs.existsSync(clonePath), true, "the canonical is intact after the fail-closed scratch mkdir");
    assert.equal(fs.readFileSync(path.join(clonePath, "KEEP.txt"), "utf8"), "owner-only bytes\n");
    assert.deepEqual(readJournal(bare, branch), { runId: ownerRunId, clonePath }, "the journal is intact");
  });
});

describe("1848 M2 local retirement disposition and stage diagnostics", () => {
  const owner = "12345678-1234-4234-8234-123456789abc";
  function diagnostics(logger: Logger) {
    return { logger, claimantId: "hostile\n" + "x".repeat(2000), ownerId: owner,
      repoId: "glpat-" + "0123456789abcdefghij", pathShape: "canonical" as const };
  }

  for (const stage of ["journal_read", "journal_validation", "containment", "holding_parent", "rename", "retained_copy", "intra_device_rename", "journal_clear"] as const) {
    it(`1848 M2 retirement failure at ${stage} retains original exception and custody`, async (t) => {
      const seeded = await seedResidue(1890, owner, "M2.txt");
      let clonePath = seeded.clonePath;
      if (stage === "containment") {
        clonePath = path.join(fx.dataDir, "outside-runner");
        fs.mkdirSync(clonePath);
        fs.writeFileSync(path.join(clonePath, "M2.txt"), "owner-only bytes\n");
        writeFixtureJournal(seeded.bare, seeded.branch, owner, clonePath);
      }
      const logs = diagnosticLogger();
      const fault = Object.assign(new Error("/private/path\n" + "glpat-" + "0123456789abcdefghij"), { code: stage === "rename" ? "ENOENT" : "EIO" });
      const readSeam = git as unknown as { readRecoveryCapture: (bare: string, branch: string) => Promise<{ runId: string; clonePath: string } | undefined> };
      const realRead = readSeam.readRecoveryCapture.bind(git);
      let reads = 0;
      if (stage === "journal_read" || stage === "journal_validation") {
        t.mock.method(readSeam, "readRecoveryCapture", async (...args: Parameters<typeof realRead>) => {
          if (++reads === 1) {
            if (stage === "journal_read") throw fault;
            return undefined;
          }
          return realRead(...args);
        });
      }
      const realMkdir = fsp.mkdir.bind(fsp);
      if (stage === "holding_parent") t.mock.method(fsp, "mkdir", async (...args: Parameters<typeof realMkdir>) => {
        if (String(args[0]) === holdingRoot()) throw fault;
        return realMkdir(...args);
      });
      const realRename = fsp.rename.bind(fsp);
      if (["rename", "retained_copy", "intra_device_rename"].includes(stage)) {
        t.mock.method(fsp, "rename", async (...args: Parameters<typeof realRename>) => {
          if (String(args[0]) === clonePath) {
            if (stage === "rename" || String(args[1]).startsWith(runnerRoot() + path.sep)) throw fault;
            throw Object.assign(new Error("cross-device"), { code: "EXDEV" });
          }
          return realRename(...args);
        });
      }
      if (stage === "retained_copy") t.mock.method(fsp, "cp", async () => { throw fault; });
      type RunGit = (cwd: string | undefined, args: string[]) => Promise<string>;
      const seam = git as unknown as { runGit: RunGit };
      const realRunGit = seam.runGit.bind(git);
      if (stage === "journal_clear") t.mock.method(seam, "runGit", async (cwd: string | undefined, args: string[]) => {
        if (args[0] === "config" && args.at(-1) === "") throw fault;
        return realRunGit(cwd, args);
      });
      let caught: unknown;
      try { await git.retireRunnerClone(seeded.bare, clonePath, seeded.branch, owner, { discard: false, orphanDiagnostics: diagnostics(logs.logger) }); }
      catch (error) { caught = error; }
      assert.ok(caught);
      if (stage === "journal_validation" || stage === "containment") assert.ok(caught instanceof CapturePathMismatchError);
      else assert.equal(caught, fault);
      assertSafeEvents(logs.events, [clonePath, fault.message]);
      assert.equal(logs.events.length, 1);
      assert.equal(logs.events[0]?.stage, stage);
      assert.equal(logs.events[0]?.claimant_id, "invalid");
      assert.equal(logs.events[0]?.repo_id, "invalid");
      assert.equal(logs.events[0]?.owner_id, owner);
      assert.deepEqual(readJournal(seeded.bare, seeded.branch), { runId: owner, clonePath });
      if (stage === "journal_clear") assert.equal(fs.existsSync(clonePath), false);
      else assert.equal(fs.readFileSync(path.join(clonePath, "M2.txt"), "utf8"), "owner-only bytes\n");
      const priorHeld = fs.existsSync(holdingRoot()) ? fs.readdirSync(holdingRoot()).map((name) => path.join(holdingRoot(), name)) : [];
      if (stage === "intra_device_rename" || stage === "journal_clear") {
        assert.equal(priorHeld.length, 1);
        assert.equal(fs.readFileSync(path.join(priorHeld[0]!, "M2.txt"), "utf8"), "owner-only bytes\n");
      }
      t.mock.restoreAll();
      if (stage === "containment") {
        // The refusal above left both fixtures untouched; restore canonical custody
        // before retrying a path that retirement is permitted to move.
        assert.equal(fs.readFileSync(path.join(seeded.clonePath, "M2.txt"), "utf8"), "owner-only bytes\n");
        writeFixtureJournal(seeded.bare, seeded.branch, owner, seeded.clonePath);
        clonePath = seeded.clonePath;
      }
      assert.equal(await git.retireRunnerClone(seeded.bare, clonePath, seeded.branch, owner, {
        discard: false, orphanDiagnostics: diagnostics(logs.logger),
      }), stage === "journal_clear" ? "source-already-absent" : "quarantined");
      assert.equal(readJournal(seeded.bare, seeded.branch), undefined);
      assert.equal(fs.existsSync(clonePath), false);
      const heldAfter = fs.readdirSync(holdingRoot()).map((name) => path.join(holdingRoot(), name));
      assert.ok(heldAfter.length > 0);
      for (const held of heldAfter) {
        assert.equal(fs.readFileSync(path.join(held, "M2.txt"), "utf8"), "owner-only bytes\n");
      }
      for (const held of priorHeld) assert.ok(heldAfter.includes(held), "retry retains prior complete holding bytes");
      if (stage === "journal_clear") assert.deepEqual(heldAfter, priorHeld);
      if (stage === "containment") {
        assert.equal(fs.readFileSync(path.join(fx.dataDir, "outside-runner", "M2.txt"), "utf8"), "owner-only bytes\n");
      }
    });
  }

  for (const crossDevice of [false, true]) {
    it(`1848 M2 completed retirement returns quarantined, cross-device=${crossDevice}`, async (t) => {
      const { bare, branch, clonePath } = await seedResidue(1891, owner, "M2.txt");
      const realRename = fsp.rename.bind(fsp);
      if (crossDevice) t.mock.method(fsp, "rename", async (...args: Parameters<typeof realRename>) => {
        if (String(args[1]).startsWith(holdingRoot())) throw Object.assign(new Error("cross-device"), { code: "EXDEV" });
        return realRename(...args);
      });
      assert.equal(await git.retireRunnerClone(bare, clonePath, branch, owner, { discard: false,
        orphanDiagnostics: diagnostics({ ...nullLogger(), info: () => { throw new Error("logger failed"); } }) }), "quarantined");
      assert.equal(fs.existsSync(clonePath), false);
      assert.equal(readJournal(bare, branch), undefined);
      const held = fs.readdirSync(holdingRoot());
      assert.equal(fs.readFileSync(path.join(holdingRoot(), held[0]!, "M2.txt"), "utf8"), "owner-only bytes\n");
    });
  }

  it("1848 M2 retirement never clears a successor journal written after the rename", async (t) => {
    const { bare, branch, clonePath } = await seedResidue(1894, owner, "M2.txt");
    const successor = randomUUID();
    const realRename = fsp.rename.bind(fsp);
    t.mock.method(fsp, "rename", async (...args: Parameters<typeof realRename>) => {
      await realRename(...args);
      if (String(args[0]) === clonePath) execFileSync("git", ["-C", bare, "config", "--local", `uzi-recovery.${branch}.clone`,
        JSON.stringify({ runId: successor, clonePath })], { env: GIT_ENV, stdio: "pipe" });
    });
    assert.equal(await git.retireRunnerClone(bare, clonePath, branch, owner, { discard: false }), "quarantined");
    assert.deepEqual(readJournal(bare, branch), { runId: successor, clonePath });
    const held = fs.readdirSync(holdingRoot());
    assert.equal(fs.readFileSync(path.join(holdingRoot(), held[0]!, "M2.txt"), "utf8"), "owner-only bytes\n");
  });

  it("1848 M2 confirmed source absence returns source-already-absent", async () => {
    const { bare, branch, clonePath } = await seedResidue(1892, owner, "M2.txt");
    fs.rmSync(clonePath, { recursive: true });
    assert.equal(await git.retireRunnerClone(bare, clonePath, branch, owner, { discard: false }), "source-already-absent");
    assert.equal(readJournal(bare, branch), undefined);
  });

  it("1848 M2 fingerprint and logger failures cannot replace the retirement exception", async (t) => {
    const { bare, branch, clonePath } = await seedResidue(1893, owner, "M2.txt");
    const fault = Object.assign(new Error("/private/path"), { code: "/private/secret-errno" });
    t.mock.method(fsp, "rename", async () => { throw fault; });
    const realHashUpdate = Hash.prototype.update;
    t.mock.method(Hash.prototype, "update", function(this: Hash, ...args: Parameters<Hash["update"]>) {
      if (args[0] === clonePath) throw new Error("hash failed");
      return Reflect.apply(realHashUpdate, this, args) as Hash;
    });
    const logs = diagnosticLogger();
    await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, { discard: false,
      orphanDiagnostics: { ...diagnostics(logs.logger), ownerId: "hostile\n" + "x".repeat(2000) } }), (error) => error === fault);
    assert.equal(logs.events[0]?.errno, "unknown");
    assert.equal(logs.events[0]?.owner_id, "invalid");
    assertSafeEvents(logs.events, [clonePath, "/private/secret-errno"]);
    assert.equal(logs.events[0]?.path_fingerprint, "0".repeat(64));
    await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, { discard: false,
      orphanDiagnostics: diagnostics({ ...nullLogger(), warn: () => { throw new Error("logger failed"); } }) }), (error) => error === fault);
  });
});


function proofEvent(): { promise: Promise<void>; resolve: () => void } {
  let resolve!: () => void;
  const promise = new Promise<void>(done => { resolve = done; });
  return { promise, resolve };
}

describe("M2 Git retirement process proof", () => {
  for (const phase of ["queued", "journal", "holding-parent", "scratch-parent", "retained-copy", "post-rename"] as const) {
    it(`revocation at ${phase} retains source bytes and journal`, async (t) => {
      const owner = randomUUID();
      const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
      const journal = readJournal(bare, branch);
      let live = true;
      const entered = proofEvent();
      const release = proofEvent();
      const pause = async () => { entered.resolve(); await release.promise; };
      let lock: Promise<void> | undefined;
      if (phase === "queued") {
        lock = git.withBareLock(bare, pause);
        await entered.promise;
      }
      if (phase === "journal" || phase === "post-rename") {
        const seam = git as unknown as { readRecoveryCapture: (b: string, br: string) => Promise<unknown> };
        const read = seam.readRecoveryCapture.bind(git);
        let reads = 0;
        t.mock.method(seam, "readRecoveryCapture", async (...args: Parameters<typeof read>) => {
          const value = await read(...args);
          if (++reads === (phase === "journal" ? 1 : 2)) await pause();
          return value;
        });
      }
      if (phase === "holding-parent" || phase === "scratch-parent") {
        const mkdir = fsp.mkdir.bind(fsp);
        t.mock.method(fsp, "mkdir", async (...args: Parameters<typeof fsp.mkdir>) => {
          const value = await mkdir(...args);
          if (phase === "holding-parent" ? String(args[0]) === holdingRoot() : path.basename(String(args[0])).startsWith(".retire-")) await pause();
          return value;
        });
      }
      if (phase === "scratch-parent" || phase === "retained-copy") {
        const rename = fsp.rename.bind(fsp);
        t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
          if (String(args[0]) === clonePath && path.dirname(String(args[1])) === holdingRoot())
            throw Object.assign(new Error("cross device"), { code: "EXDEV" });
          return rename(...args);
        });
      }
      if (phase === "retained-copy") {
        const cp = fsp.cp.bind(fsp);
        t.mock.method(fsp, "cp", async (...args: Parameters<typeof fsp.cp>) => { await cp(...args); await pause(); });
      }
      const retirement = git.retireRunnerClone(bare, clonePath, branch, owner, {
        discard: phase !== "retained-copy", processProof: () => live,
      });
      const rejected = assert.rejects(retirement, /process proof revoked/);
      await entered.promise;
      live = false;
      release.resolve();
      await lock;
      await rejected;
      assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
      assert.deepEqual(readJournal(bare, branch), journal);
    });
  }

  for (const sibling of [false, true]) {
    it(`early EXDEV rollback after process revocation cleans only empty scratch (sibling=${sibling})`, async (t) => {
      const owner = randomUUID();
      const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
      const journal = readJournal(bare, branch);
      const head = await git.worktreeHead(clonePath);
      assert.ok(head);
      let live = true;
      let movedTo: string | undefined;
      const moves: { from: string; to: string }[] = [];
      const disposals: string[] = [];
      const rename = fsp.rename.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        const from = String(args[0]), to = String(args[1]);
        if (from === clonePath && path.dirname(to) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        await rename(...args);
        moves.push({ from, to });
        if (from === clonePath) {
          movedTo = to;
          if (sibling) fs.writeFileSync(path.join(path.dirname(to), "sibling.txt"), "keep sibling bytes\n");
        }
      });
      const seam = git as unknown as { readRecoveryCapture: (b: string, br: string) => Promise<unknown> };
      const read = seam.readRecoveryCapture.bind(git);
      t.mock.method(seam, "readRecoveryCapture", async (...args: Parameters<typeof read>) => {
        const value = await read(...args);
        if (movedTo) {
          assert.equal(fs.existsSync(clonePath), false, "proof revocation follows the physical move");
          live = false;
        }
        return value;
      });
      const rm = fsp.rm.bind(fsp);
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (args[1]?.recursive) disposals.push(String(args[0]));
        return rm(...args);
      });
      await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, {
        discard: true, processProof: () => live,
      }), /process proof revoked/);
      assert.equal(live, false);
      assert.ok(movedTo);
      const scratch = path.dirname(movedTo);
      assert.equal(path.basename(movedTo), "clone");
      assert.match(path.basename(scratch), /^\.retire-/);
      assert.equal(path.dirname(scratch), runnerRoot());
      assert.deepEqual(moves, [{ from: clonePath, to: movedTo }, { from: movedTo, to: clonePath }]);
      assert.equal(fs.existsSync(movedTo), false);
      assert.equal(fs.existsSync(scratch), sibling);
      if (sibling) assert.equal(fs.readFileSync(path.join(scratch, "sibling.txt"), "utf8"), "keep sibling bytes\n");
      assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
      assert.equal(await git.worktreeHead(clonePath), head);
      assert.deepEqual(readJournal(bare, branch), journal);
      assert.equal(disposals.length, 0, "rollback never attempts recursive disposal");
    });
  }

  for (const exdev of [false, true]) for (const failedRestore of [false, true]) for (const seam of ["one-shot postmove proof exception", "actual journal-clear runGit await", "retired append settlement", "physical check", "beforeDestroy guard"] as const) {
    if (failedRestore && seam !== "actual journal-clear runGit await") continue;
    it(`normal attempt revocation at ${seam} restores raw metadata EXDEV=${exdev} failedRestore=${failedRestore}`, async (t) => {
      const owner = randomUUID(), branch = "agent/issue-2852";
      const bare = await git.ensureClone(fx.originPath);
      const attemptId = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef");
      const clone = await git.createOrAttachRunnerClone(bare, 2852, noProofReseed, owner, false, undefined,
        { attemptId, isLive: () => false, beforeSeed: async () => {} });
      const clonePath = clone.path;
      fs.writeFileSync(path.join(clonePath, "proof.txt"), "owner-only bytes\n");
      await git.markRecoveryCapture(bare, clonePath, branch, owner, attemptId);
      const command = (...args: string[]) => execFileSync("git", ["-C", bare, ...args],
        { env: GIT_ENV, encoding: "utf8", stdio: "pipe" });
      const journalKey = `uzi-recovery.${branch}.clone`, ledgerKey = `uzi-attempts.${branch}.entry`;
      // Noncanonical JSON whitespace and duplicate live values pin raw, ordered restoration.
      command("config", journalKey, JSON.stringify({ runId: owner, clonePath, attemptId }, null, 2));
      command("config", "--add", ledgerKey, JSON.stringify({ attemptId, runId: owner, clonePath, state: "live" }, null, 1));
      const journal = command("config", "--get", journalKey), ledger = command("config", "--get-all", ledgerKey);
      const head = await git.worktreeHead(clonePath);
      let live = true, injected = false, movedTo: string | undefined, physicalSettled = false;
      const moves: string[][] = [], disposals: string[] = [];
      const rename = fsp.rename.bind(fsp), rm = fsp.rm.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        const from = String(args[0]), to = String(args[1]);
        if (from === clonePath && exdev && path.dirname(to) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        if (failedRestore && from === movedTo && to === clonePath)
          throw Object.assign(new Error("restore denied"), { code: "EACCES" });
        await rename(...args);
        if (from === clonePath) movedTo = to;
        if (from === clonePath || to === clonePath) moves.push([from, to]);
      });
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (args[1]?.recursive) disposals.push(String(args[0]));
        return rm(...args);
      });
      const revoke = () => {
        assert.ok(movedTo);
        assert.equal(fs.existsSync(clonePath), false, "canonical is actually absent at revocation");
        assert.equal(fs.readFileSync(path.join(movedTo, "proof.txt"), "utf8"), "owner-only bytes\n");
        live = false; injected = true;
      };
      type RunGit = (cwd: string | undefined, args: string[]) => Promise<string>;
      const seamGit = git as unknown as { runGit: RunGit };
      const runGit = seamGit.runGit.bind(git);
      t.mock.method(seamGit, "runGit", async (cwd: string | undefined, args: string[]) => {
        const result = await runGit(cwd, args);
        if (!injected && movedTo && (
          (seam === "actual journal-clear runGit await" && args.at(-2) === journalKey && args.at(-1) === "") ||
          (seam === "retired append settlement" && args.includes("--add") && args.includes(ledgerKey) && args.at(-1)?.includes('"state":"retired"')))) {
          if (seam === "actual journal-clear runGit await") assert.equal(command("config", "--get", journalKey), "\n", "real clear executed before wrapper settles");
          revoke();
        }
        return result;
      });
      const physical = git.hasPhysicalTerminalProtection.bind(git);
      t.mock.method(git, "hasPhysicalTerminalProtection", async (run: string) => {
        const value = await physical(run);
        if (movedTo && !injected) {
          if (seam === "physical check") revoke();
          if (seam === "beforeDestroy guard") physicalSettled = true;
        }
        return value;
      });
      let finalProofChecks = 0;
      await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, {
        discard: true, attemptId, processProof: () => {
          if (seam === "one-shot postmove proof exception" && movedTo && !injected) {
            revoke();
            live = true; // Later observations cannot erase the thrown denial.
            throw new Error("process proof revoked: one-shot callback exception");
          }
          if (physicalSettled && !injected && ++finalProofChecks === 2) revoke();
          return live;
        },
      }), /process proof revoked/);
      assert.equal(injected, true);
      assert.ok(movedTo);
      if (failedRestore) {
        assert.deepEqual(moves, [[clonePath, movedTo]]);
        assert.equal(fs.existsSync(clonePath), false);
        assert.equal(fs.readFileSync(path.join(movedTo, "proof.txt"), "utf8"), "owner-only bytes\n");
        assert.equal(await git.worktreeHead(movedTo), head);
        const held = JSON.parse(command("config", "--get", journalKey)) as { clonePath: string };
        assert.equal(held.clonePath, movedTo, "journal names the actual retained source");
        const fresh = new GitCache(fx.dataDir, nullLogger());
        const inventory = await fresh.inspectRetainedSources({ barePath: bare, isLivePath: () => false });
        const record = inventory.sources.find(r => r.sources.some(s => s.clonePath === movedTo));
        assert.ok(record, "fresh retained-source inspection discovers the holding copy");
        assert.ok(record.consumers.includes("blocker:attribution_unknown"), "noncanonical residue grants no disposal authority");
      } else {
        assert.deepEqual(moves, [[clonePath, movedTo], [movedTo, clonePath]]);
        assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
        assert.equal(await git.worktreeHead(clonePath), head);
        assert.equal(command("config", "--get", journalKey), journal);
        const inventory = await git.readInventoryCloneHeads(bare, owner);
        assert.equal(inventory.kind, "verified", "canonical recovery attribution stays valid");
        if (inventory.kind === "verified") assert.ok(inventory.clones.some(c => c.clonePath === clonePath));
      }
      assert.equal(command("config", "--get-all", ledgerKey), ledger, "no retired entry; exact ordered raw baseline");
      assert.deepEqual(disposals, []);
    });
  }

  for (const exdev of [false, true]) for (const fault of ["write", "read", "conflict"] as const) for (const failedRestore of [false, true]) {
    if (failedRestore && fault !== "write") continue;
    it(`ledger repair failure ${fault} retains discoverable bytes EXDEV=${exdev} failedRestore=${failedRestore}`, async (t) => {
      const owner = randomUUID(), branch = "agent/issue-2852";
      const bare = await git.ensureClone(fx.originPath);
      const attemptId = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef");
      const clone = await git.createOrAttachRunnerClone(bare, 2852, noProofReseed, owner, false, undefined,
        { attemptId, isLive: () => false, beforeSeed: async () => {} });
      const clonePath = clone.path;
      fs.writeFileSync(path.join(clonePath, "proof.txt"), "owner-only bytes\n");
      await git.markRecoveryCapture(bare, clonePath, branch, owner, attemptId);
      const command = (...args: string[]) => execFileSync("git", ["-C", bare, ...args],
        { env: GIT_ENV, encoding: "utf8", stdio: "pipe" });
      const journalKey = `uzi-recovery.${branch}.clone`, ledgerKey = `uzi-attempts.${branch}.entry`;
      const before = JSON.parse(command("config", "--get", journalKey));
      const head = await git.worktreeHead(clonePath);
      let live = true, movedTo: string | undefined, settledLedger = "", unproven = 0, faults = 0;
      const moves: string[][] = [], disposals: string[] = [];
      const rename = fsp.rename.bind(fsp), rm = fsp.rm.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        const from = String(args[0]), to = String(args[1]);
        if (from === clonePath && exdev && path.dirname(to) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        if (failedRestore && from === movedTo && to === clonePath)
          throw Object.assign(new Error("restore denied"), { code: "EACCES" });
        await rename(...args);
        if (from === clonePath) movedTo = to;
        if (from === clonePath || to === clonePath) moves.push([from, to]);
      });
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (args[1]?.recursive) disposals.push(String(args[0]));
        return rm(...args);
      });
      const seam = git as unknown as {
        runGit: (cwd: string | undefined, args: string[]) => Promise<string>;
        rewriteLedgerAtomically: (bare: string, key: string, values: string[]) => Promise<void>;
        readAllAttemptLedgerRaw: (bare: string) => Promise<Array<[string, string]>>;
        log: Logger;
      };
      const warn = t.mock.method(seam.log, "warn", () => {});
      const runGit = seam.runGit.bind(git), readLedger = seam.readAllAttemptLedgerRaw.bind(git);
      t.mock.method(seam, "runGit", async (cwd: string | undefined, args: string[]) => {
        const result = await runGit(cwd, args);
        if (live && movedTo && args.includes("--add") && args.includes(ledgerKey) && args.at(-1)?.includes('"state":"retired"')) {
          assert.equal(command("config", "--get", journalKey), "\n", "raw journal really cleared");
          assert.equal(fs.existsSync(clonePath), false);
          assert.equal(await git.worktreeHead(movedTo), head);
          if (fault === "conflict") {
            command("config", "--add", ledgerKey, args.at(-1)!);
            faults++;
          }
          settledLedger = command("config", "--get-all", ledgerKey);
          live = false;
        }
        return result;
      });
      t.mock.method(seam, "rewriteLedgerAtomically", async () => { faults++; throw new Error("injected ledger write failure"); });
      t.mock.method(seam, "readAllAttemptLedgerRaw", async (barePath: string) => {
        if (!live && fault === "read") { faults++; throw new Error("injected ledger read failure"); }
        return readLedger(barePath);
      });
      await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, {
        discard: true, attemptId, processProof: () => live, onRetirementUnproven: () => { unproven++; },
      }), /process proof revoked/);
      assert.equal(live, false, "actual retired append settled before revocation");
      assert.equal(faults, 1);
      assert.ok(movedTo);
      const actualPath = failedRestore ? movedTo : clonePath;
      assert.deepEqual(moves, failedRestore ? [[clonePath, movedTo]] : [[clonePath, movedTo], [movedTo, clonePath]]);
      assert.equal(fs.existsSync(clonePath), !failedRestore);
      assert.equal(fs.readFileSync(path.join(actualPath, "proof.txt"), "utf8"), "owner-only bytes\n");
      assert.equal(await git.worktreeHead(actualPath), head);
      const restored = JSON.parse(command("config", "--get", journalKey));
      assert.equal(restored.runId, before.runId);
      assert.equal(restored.clonePath, actualPath);
      assert.equal(restored.attemptId, failedRestore ? undefined : attemptId);
      assert.ok(restored.retainedSources.some((src: { clonePath: string }) => src.clonePath === actualPath));
      assert.equal(command("config", "--get-all", ledgerKey), settledLedger, "fault leaves the actual retired append intact");
      const fresh = new GitCache(fx.dataDir, nullLogger());
      if (!failedRestore) assert.equal(await fresh.classifyOwnerClonePath(bare, branch, "issue-2852", owner, clonePath), "attempt");
      const inventory = await fresh.inspectRetainedSources({ barePath: bare, isLivePath: () => false });
      assert.equal(inventory.unreadable, 0);
      const record = inventory.sources.find(r => r.sources.some(src => src.clonePath === actualPath));
      assert.ok(record, "fresh inspection discovers live bytes despite the retired ledger");
      assert.equal(record.presence, "present");
      if (failedRestore) assert.ok(record.consumers.includes("blocker:attribution_unknown"), "holding residue grants no disposal authority");
      else {
        assert.equal(record.kind, "protected", "restored bytes require the existing protected-source protocol");
        assert.equal(record.sources.find(src => src.clonePath === clonePath)?.ledgerState, "retired");
      }
      assert.equal(record.disposition, undefined, "inspection without hold authority grants no disposal");
      assert.ok(unproven > 0);
      assert.ok(warn.mock.calls.some(c => c.arguments[0] === "retireRunnerClone: process revocation rollback ledger repair failed"));
      assert.deepEqual(disposals, []);
    });
  }

  for (const exdev of [false, true]) {
    it(`late quarantine retention warning preserves exact context EXDEV=${exdev}`, async (t) => {
      const owner = randomUUID();
      const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
      const seam = git as unknown as { log: Logger };
      const warn = t.mock.method(seam.log, "warn", () => {});
      const disposals: string[] = [];
      let movedTo: string | undefined;
      const rename = fsp.rename.bind(fsp), rm = fsp.rm.bind(fsp);
      t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
        if (String(args[0]) === clonePath && exdev && path.dirname(String(args[1])) === holdingRoot())
          throw Object.assign(new Error("cross device"), { code: "EXDEV" });
        await rename(...args);
        if (String(args[0]) === clonePath) movedTo = String(args[1]);
      });
      t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
        if (args[1]?.recursive) disposals.push(String(args[0]));
        return rm(...args);
      });
      const protection = git.hasPhysicalTerminalProtection.bind(git);
      t.mock.method(git, "hasPhysicalTerminalProtection", async (runId: string) => {
        if (!movedTo) return protection(runId);
        assert.equal(readJournal(bare, branch), undefined);
        latchResidueQuarantine({ cause: "late test latch", runId: owner, site: "test" }, nullLogger());
        return false;
      });
      assert.equal(await git.retireRunnerClone(bare, clonePath, branch, owner, { discard: true }), exdev ? "source-already-absent" : "quarantined");
      assert.ok(movedTo);
      assert.equal(fs.readFileSync(path.join(movedTo, "proof.txt"), "utf8"), "owner-only bytes\n");
      const call = warn.mock.calls.find(c => c.arguments[0] === "retireRunnerClone: worker residue quarantine latched after the journal clear; the holding/scratch dirs are retained, not disposed");
      assert.ok(call);
      assert.deepEqual(call.arguments[1], { run_id: owner, clone: clonePath,
        holding: exdev ? undefined : movedTo, scratch: exdev ? path.dirname(movedTo) : undefined });
      assert.deepEqual(disposals, []);
    });
  }

  it("failed direct holding removal warning preserves path", async (t) => {
    const owner = randomUUID();
    const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
    const seam = git as unknown as { log: Logger };
    const warn = t.mock.method(seam.log, "warn", () => {});
    const rm = fsp.rm.bind(fsp);
    let held: string | undefined;
    t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
      if (args[1]?.recursive && path.dirname(String(args[0])) === holdingRoot()) {
        held = String(args[0]);
        throw Object.assign(new Error("holding busy"), { code: "EACCES" });
      }
      return rm(...args);
    });
    assert.equal(await git.retireRunnerClone(bare, clonePath, branch, owner, { discard: true }), "quarantined");
    assert.ok(held);
    assert.equal(fs.readFileSync(path.join(held, "proof.txt"), "utf8"), "owner-only bytes\n");
    const call = warn.mock.calls.find(c => c.arguments[0] === "retireRunnerClone: holding dispose failed");
    assert.ok(call);
    assert.deepEqual(call.arguments[1], { path: held });
  });

  it("normal dispatched disposal settles despite postcallback lock failure", async (t) => {
    const owner = randomUUID(), branch = "agent/issue-2852";
    const bare = await git.ensureClone(fx.originPath);
    const clone = await git.createOrAttachRunnerClone(bare, 2852, noProofReseed, owner);
    await git.markRecoveryCapture(bare, clone.path, branch, owner);
    const entered = proofEvent(), release = proofEvent();
    let settled = false, returned = false;
    const rm = fsp.rm.bind(fsp);
    t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
      if (args[1]?.recursive && String(args[0]).startsWith(holdingRoot())) {
        entered.resolve(); await release.promise;
        await rm(...args); settled = true; return;
      }
      return rm(...args);
    });
    type WithLock = <T>(key: string, fn: () => Promise<T>) => Promise<T>;
    const seam = git as unknown as { withLock: WithLock };
    const withLock = seam.withLock.bind(git);
    t.mock.method(seam, "withLock", async <T,>(key: string, fn: () => Promise<T>): Promise<T> => {
      await withLock(key, fn);
      throw new Error("postcallback interruption");
    });
    const retirement = git.retireRunnerClone(bare, clone.path, branch, owner, { discard: true });
    const rejection = assert.rejects(retirement, /postcallback interruption/).then(() => { returned = true; });
    try {
      await entered.promise;
      await new Promise<void>(resolve => setImmediate(resolve));
      assert.equal(returned, false, "rejection waits for dispatched rm");
    } finally { release.resolve(); await rejection; }
    assert.equal(settled, true);
  });

  for (const revocation of ["sync", "microtask"] as const) {
    for (const exdev of [false, true]) {
      it(`completion post-move ${revocation} proof revocation restores attributed attempt (EXDEV=${exdev})`, async (t) => {
        const owner = randomUUID(), branch = "agent/issue-2852";
        const bare = await git.ensureClone(fx.originPath);
        const attemptId = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef");
        const clone = await git.createOrAttachRunnerClone(bare, 2852, noProofReseed, owner, false, undefined,
          { attemptId, isLive: () => false, beforeSeed: async () => {} });
        const clonePath = clone.path;
        const bytes = Buffer.from("owner-only bytes\n");
        fs.writeFileSync(path.join(clonePath, "proof.txt"), bytes);
        await git.markRecoveryCapture(bare, clonePath, branch, owner, attemptId);
        const command = (...args: string[]) => execFileSync("git", ["-C", bare, ...args],
          { env: GIT_ENV, encoding: "utf8", stdio: "pipe" });
        const journal = command("config", "--get", `uzi-recovery.${branch}.clone`);
        const readLedger = () => command("config", "--get-all", `uzi-attempts.${branch}.entry`);
        const ledger = readLedger();
        const entries = ledger.trim().split("\n").map(raw => JSON.parse(raw) as {
          attemptId: string; runId: string; clonePath: string; state: string;
        });
        assert.equal(entries.length, 1);
        assert.deepEqual(entries[0], { attemptId, runId: owner, clonePath, state: "live" });
        const head = await git.worktreeHead(clonePath);
        assert.ok(head);
        let live = true, armed = false, revokedAfterMove = false;
        let movedTo: string | undefined;
        const moves: { from: string; to: string }[] = [];
        const disposals: string[] = [];
        const rename = fsp.rename.bind(fsp);
        t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
          const from = String(args[0]), to = String(args[1]);
          if (exdev && from === clonePath && path.dirname(to) === holdingRoot())
            throw Object.assign(new Error("cross device"), { code: "EXDEV" });
          await rename(...args);
          moves.push({ from, to });
          if (from === clonePath) movedTo = to;
        });
        const rm = fsp.rm.bind(fsp);
        t.mock.method(fsp, "rm", async (...args: Parameters<typeof fsp.rm>) => {
          if (args[1]?.recursive) disposals.push(String(args[0]));
          return rm(...args);
        });
        const revoke = () => {
          assert.ok(movedTo, "proof revocation follows a successful physical move");
          assert.equal(fs.existsSync(clonePath), false, "canonical is absent when proof is revoked");
          assert.equal(fs.readFileSync(path.join(movedTo, "proof.txt")).equals(bytes), true,
            "holding/scratch contains the exact bytes when proof is revoked");
          revokedAfterMove = true;
          live = false;
        };
        await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, {
          discard: true, attemptId, processProof: () => live,
          completionSource: {
            expectedHead: head,
            canDelete: () => {
              if (!armed && movedTo && !fs.existsSync(clonePath)) {
                armed = true;
                if (revocation === "sync") revoke();
                else queueMicrotask(revoke);
                assert.equal(live, revocation === "microtask", "microtask revocation waits until canDelete returns");
              }
              return true;
            },
          },
        }), /process proof revoked/);
        assert.equal(armed, true, "post-move canDelete observation was reached");
        assert.equal(revokedAfterMove, true, "rejection was not an earlier fallback refusal");
        assert.ok(movedTo);
        if (exdev) {
          assert.equal(path.basename(movedTo), "clone");
          assert.match(path.basename(path.dirname(movedTo)), /^\.retire-/);
          assert.equal(path.dirname(path.dirname(movedTo)), runnerRoot());
        } else assert.equal(path.dirname(movedTo), holdingRoot());
        assert.equal(moves.length, 2, "one successful move and one actual rollback rename");
        assert.deepEqual(moves[0], { from: clonePath, to: movedTo });
        assert.deepEqual(moves[1], { from: movedTo, to: clonePath });
        assert.equal(fs.existsSync(movedTo), false);
        if (exdev) assert.equal(fs.existsSync(path.dirname(movedTo)), false, "empty EXDEV scratch parent is removed");
        assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt")).equals(bytes), true);
        assert.equal(await git.worktreeHead(clonePath), head);
        assert.equal(command("config", "--get", `uzi-recovery.${branch}.clone`) === journal, true,
          "entire recovery journal is unchanged");
        assert.equal(readLedger() === ledger, true, "entire live ledger is unchanged; no retirement appended");
        assert.equal(disposals.length, 0, "no successful-retirement recursive disposal was attempted");
      });
    }
  }

  it("no-bare removal rechecks the proof after pinned traversal awaits", async (t) => {
    const { clonePath } = await seedResidue(2852, randomUUID(), "proof.txt");
    let live = true;
    let checks = 0;
    const entered = proofEvent();
    const release = proofEvent();
    const open = fsp.open.bind(fsp);
    t.mock.method(fsp, "open", async (...args: Parameters<typeof fsp.open>) => {
      const handle = await open(...args);
      if (String(args[0]) === path.dirname(clonePath)) { entered.resolve(); await release.promise; }
      return handle;
    });
    const removal = git.removeRunnerClone(clonePath, undefined, { processProof: () => { checks++; return live; } });
    const rejected = assert.rejects(removal, /process proof revoked/);
    await entered.promise;
    live = false;
    release.resolve();
    await rejected;
    assert.ok(checks >= 2);
    assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
  });

  it("completion revocation during disposal protection restores source and keeps the journal", async (t) => {
    const owner = randomUUID();
    const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
    const journal = readJournal(bare, branch);
    const head = await git.worktreeHead(clonePath);
    assert.ok(head);
    let live = true;
    const entered = proofEvent();
    const release = proofEvent();
    const protection = git.hasPhysicalTerminalProtection.bind(git);
    t.mock.method(git, "hasPhysicalTerminalProtection", async (runId: string) => {
      const value = await protection(runId);
      if (!fs.existsSync(clonePath)) { entered.resolve(); await release.promise; }
      return value;
    });
    const retirement = git.retireRunnerClone(bare, clonePath, branch, owner, {
      discard: true, processProof: () => live, completionSource: { expectedHead: head, canDelete: () => true },
    });
    const rejected = assert.rejects(retirement, /process proof revoked/);
    await entered.promise;
    live = false;
    release.resolve();
    await rejected;
    assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
    assert.deepEqual(readJournal(bare, branch), journal);
  });

  it("a false proof prevents inspections and grants no authority when true", async (t) => {
    const { bare, branch, clonePath } = await seedResidue(2852, randomUUID(), "proof.txt");
    t.mock.method(git, "hasPhysicalTerminalProtection", async () => { throw new Error("unexpected inspection"); });
    await assert.rejects(git.removeRunnerClone(clonePath, "owner", { processProof: () => false }), /process proof revoked/);
    await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, "owner", { discard: true, processProof: () => false }), /process proof revoked/);
    await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, "wrong-owner", { discard: true, processProof: () => true }), CapturePathMismatchError);
  });
});

it("completion: a post-move throwing process proof restores the canonical clone and keeps the journal", async t => {
  const owner = randomUUID();
  const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
  const head = await git.worktreeHead(clonePath);
  assert.ok(head);
  const journal = readJournal(bare, branch);
  let movedTo: string | undefined;
  let thrown = false;
  const rename = fsp.rename.bind(fsp);
  t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
    await rename(...args);
    if (String(args[0]) === clonePath) movedTo = String(args[1]);
  });
  await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, {
    discard: true,
    completionSource: { expectedHead: head, canDelete: () => true },
    processProof: () => {
      if (movedTo && !thrown) {
        thrown = true;
        throw new Error("one-shot proof exception");
      }
      return true;
    },
  }), /one-shot proof exception/);
  assert.equal(thrown, true);
  assert.ok(movedTo);
  assert.equal(fs.existsSync(clonePath), true, "canonical clone must be restored after the exception");
  assert.equal(fs.existsSync(movedTo), false);
  assert.deepEqual(readJournal(bare, branch), journal);
});

it("normal: revocation during the quarantine rollback leaves the restored clone and journal intact", async t => {
  const owner = randomUUID();
  const { bare, branch, clonePath } = await seedResidue(2852, owner, "proof.txt");
  const journal = readJournal(bare, branch);
  t.after(() => resetResidueQuarantineForTests());
  let live = true, movedTo: string | undefined, revokedDuringRestore = false;
  const rename = fsp.rename.bind(fsp);
  t.mock.method(fsp, "rename", async (...args: Parameters<typeof fsp.rename>) => {
    const from = String(args[0]), to = String(args[1]);
    if (movedTo && from === movedTo && to === clonePath) {
      live = false;
      revokedDuringRestore = true;
    }
    await rename(...args);
    if (from === clonePath && !movedTo) {
      movedTo = to;
      latchResidueQuarantine({ cause: "rollback race test", runId: owner, site: "test" }, nullLogger());
    }
  });
  await assert.rejects(git.retireRunnerClone(bare, clonePath, branch, owner, { discard: true, processProof: () => live }));
  assert.ok(movedTo);
  assert.equal(revokedDuringRestore, true, "the proof was revoked while the quarantine rollback restored the clone");
  assert.equal(fs.readFileSync(path.join(clonePath, "proof.txt"), "utf8"), "owner-only bytes\n");
  assert.equal(fs.existsSync(movedTo), false);
  assert.deepEqual(readJournal(bare, branch), journal, "journal still names the restored canonical clone");
});

// issue #4263: a PARKED flight (owner pause park, no preserveRecoveryClone) that reaches the ordinary terminal retire must be
// classed owner_terminal_covered (a retirement scratch binding that never settles or reclaims), while a plain non-parked
// terminal flight keeps owner_terminal.
describe("ordinary terminal retire disposition class by park state (#4263)", () => {
  const LINUX_ONLY = process.platform !== "linux" ? "needs the Linux-only run-quiescence / stopped-source proof" : false;
  const quiesce = async (): Promise<QuiesceRunOutcome> => ({
    process: { state: "quiescent", processes: [], killed: [], detail: "" },
    docker: { state: "not_wired", removed: [], detail: "" },
  });

  for (const parked of [true, false]) {
    it(`${parked ? "a pause-parked" : "a non-parked failed"} flight retires as ${parked ? "owner_terminal_covered" : "owner_terminal"}`, { skip: LINUX_ONLY }, async t => {
      const iid = parked ? 4263 : 4264;
      const claim = gitlabClaim(iid, { claim_generation: 1 });
      const retireSpy = t.mock.method(git, "retireRunnerClone");
      t.mock.method(client, "publishCheckpoint", async (...args: Parameters<typeof client.publishCheckpoint>) => {
        for await (const chunk of args[2]) void chunk;
        return { ok: true, body: { published: true, ref: "refs/uzi-checkpoints/fixture" } };
      });
      const runner = runnerWith(() => ({
        homeDir: path.join(homeDir, claim.run_id),
        executor: {
          run: async ctx => {
            fs.writeFileSync(path.join(ctx.worktreePath, "work.txt"), "fresh work\n");
            if (!parked) throw new Error("terminal executor failure");
            const pausedAt = { completedCount: 0 };
            assert.equal(await ctx.parkForPause?.(pausedAt), true, "owner pause park accepted");
            return { branch: ctx.branch, pausedAt };
          },
        },
      }), fakeGitlab().gitlab, undefined, nullLogger(), { quiesceRun: quiesce });
      await runner.execute(claim);
      if (parked) assert.equal(api.states.some(s => s.body.status === "paused"), true, "the run parked");
      assert.deepEqual(retireSpy.mock.calls.map(c => (c.arguments[4] as { dispositionClass?: string }).dispositionClass),
        [parked ? "owner_terminal_covered" : "owner_terminal"]);
    });
  }
});
