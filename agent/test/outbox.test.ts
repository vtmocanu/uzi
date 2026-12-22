import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import { constants as fsConstants, existsSync, statSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { createHmac } from "node:crypto";

import {
  Outbox,
  StaleClaimError,
  OUTBOX_RANGE_RESERVE_BYTES,
  canonicalizeTerminalBody,
  deriveTerminalReserveBytes,
  type RawWriteSeam,
  type TerminalBlockedReason,
} from "../src/outbox.js";
import type { OutgoingMessage, PolicyHoldRequest } from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";

// PRD #1391 Run A / M1 — the authenticated message-outbox STORE. Every test uses a
// fresh mkdtemp root and (where retention is involved) an injected clock, so no
// test depends on wall-clock time or another test's tree. The tests ARE the
// module's only consumer in Run A (M2 wires production), which is what keeps
// knip/deadcode green over its exports.

const DEFAULTS = { runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 7 * 86_400_000 };

const tmpRoots: string[] = [];

afterEach(async () => {
  for (const r of tmpRoots.splice(0)) await fs.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkRoot(): Promise<string> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), "outbox-"));
  tmpRoots.push(dir);
  return path.join(dir, "outbox");
}

type OutboxOverrides = Partial<{
  runMaxBytes: number;
  maxBytes: number;
  retentionMs: number;
  reserveBytes: number;
  now: () => number;
  rawWrite: RawWriteSeam;
  log: ReturnType<typeof recordingLogger>["logger"];
}>;

function makeOutbox(root: string, over: OutboxOverrides = {}): Outbox {
  return new Outbox({
    root,
    log: over.log ?? nullLogger(),
    runMaxBytes: over.runMaxBytes ?? DEFAULTS.runMaxBytes,
    maxBytes: over.maxBytes ?? DEFAULTS.maxBytes,
    retentionMs: over.retentionMs ?? DEFAULTS.retentionMs,
    ...(over.reserveBytes !== undefined ? { reserveBytes: over.reserveBytes } : {}),
    now: over.now,
    rawWrite: over.rawWrite,
  });
}

it("Unit 1: positive report absence requires both memory and canonical physical absence", async () => {
  const root = await mkRoot();
  const outbox = makeOutbox(root);
  await outbox.init();
  assert.equal(await outbox.confirmReportsAbsent("r1", 1), true);
  await outbox.journalFinalize("r1", 1);
  assert.equal(await outbox.confirmReportsAbsent("r1", 1), false);
  assert.equal(await outbox.retireFinalize("r1", 1), true);
  assert.equal(await outbox.retireFinalize("r1", 1), false, "no-op is no retirement event");
  assert.equal(await outbox.confirmReportsAbsent("r1", 1), true);
  await outbox.journalFinalize("r1", 1);
  await fs.rm(path.join(root, "r1", "finalize-1.json"));
  assert.equal(await outbox.retireFinalize("r1", 1), false, "absent file is no deletion");
  assert.equal(await outbox.confirmReportsAbsent("r1", 1), false, "unremoved memory stays unresolved");
});

for (const protection of ["terminal alias", "finalize alias", "run alias", "symlink", "unreadable", "overflow"] as const) {
  it("Unit 1: report absence fails closed on " + protection, async t => {
    const root = await mkRoot();
    const outbox = makeOutbox(root);
    await outbox.init();
    const run = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    await outbox.journalFinalize(run, 1);
    assert.equal(await outbox.retireFinalize(run, 1), true);
    const dir = path.join(root, run);
    if (protection === "terminal alias") await fs.writeFile(path.join(dir, "terminal-01.json"), "{}");
    if (protection === "finalize alias") await fs.writeFile(path.join(dir, "finalize-01.json"), "{}");
    if (protection === "run alias") await fs.rename(dir, path.join(root, run.toUpperCase()));
    if (protection === "symlink") await fs.symlink("missing", path.join(dir, "finalize-2.json"));
    if (protection === "unreadable") {
      const lstat = fs.lstat;
      t.mock.method(fs, "lstat", async (...args: Parameters<typeof fs.lstat>) => {
        if (String(args[0]) === dir) throw Object.assign(new Error("unreadable"), { code: "EIO" });
        return lstat(...args);
      });
    }
    if (protection === "overflow") {
      for (let n = 0; n < 256; n++) await fs.writeFile(path.join(dir, "other-" + n), "");
    }
    assert.equal(await outbox.confirmReportsAbsent(run, 1), false);
  });
}

it("Unit 1: failed finalize unlink retains pending identity for both retirement APIs", async t => {
  const root = await mkRoot();
  const outbox = makeOutbox(root);
  await outbox.init();
  await outbox.journalFinalize("r1", 1);
  const identity = outbox.finalizeRecordIdentity("r1", 1)!;
  t.mock.method(fs, "unlink", async () => { throw Object.assign(new Error("failed unlink"), { code: "EIO" }); });
  assert.equal(await outbox.retireFinalize("r1", 1), false);
  await assert.rejects(outbox.retireFinalizeIfEligible("r1", 1, () => true, new AbortController().signal, identity));
  assert.equal(outbox.finalizeRecordIdentity("r1", 1), identity);
  assert.equal(await outbox.confirmReportsAbsent("r1", 1), false);
});

function textMsg(seq: number, text: string): OutgoingMessage {
  return { seq, kind: "text", payload: { text } };
}

function collector(): { send: (m: OutgoingMessage[]) => Promise<void>; flat: () => OutgoingMessage[]; calls: () => number } {
  const batches: OutgoingMessage[][] = [];
  return {
    send: async (msgs) => {
      batches.push(msgs);
    },
    flat: () => batches.flat(),
    calls: () => batches.length,
  };
}

async function segFile(runDir: string): Promise<string> {
  const names = await fs.readdir(runDir);
  const seg = names.find((n) => n.startsWith("seg-") && n.endsWith(".json"));
  if (!seg) throw new Error(`expected a segment file in ${runDir}`);
  return path.join(runDir, seg);
}

/** Sum the on-disk bytes of a run's record files (the seg- and range- files).
 *  recordBytes in the store is set to the serialized length that is written
 *  verbatim, so this on-disk sum equals the store's byte accounting for the run. */
async function recordFileBytes(runDir: string): Promise<number> {
  const names = await fs.readdir(runDir);
  let total = 0;
  for (const n of names) {
    if (n.startsWith("seg-") || n.startsWith("range-")) total += statSync(path.join(runDir, n)).size;
  }
  return total;
}

/** Flip the first hex char of the record's MAC — keeps the JSON valid so the test
 *  exercises the MAC-mismatch path specifically, not the JSON-parse path. */
async function tamperMac(file: string): Promise<void> {
  const obj = JSON.parse(await fs.readFile(file, "utf8")) as { mac: string };
  obj.mac = (obj.mac[0] === "0" ? "1" : "0") + obj.mac.slice(1);
  await fs.writeFile(file, JSON.stringify(obj));
}

async function readManifest(root: string, runId: string): Promise<{ generation: number; records: unknown[] }> {
  return JSON.parse(await fs.readFile(path.join(root, runId, "manifest.json"), "utf8")) as {
    generation: number;
    records: unknown[];
  };
}

describe("Outbox M1 (PRD #1391 Run A)", () => {
  it("1. a write interrupted before its rename never corrupts the prior good state", async () => {
    // The crash-atomicity guarantee (temp -> fsync -> rename -> dir fsync): a write
    // that dies before the rename leaves the destination untouched and adopts no
    // partial file. The `rawWrite` seam INTERRUPTS the SECOND append's manifest
    // write partway (writes a truncated body to the target path, then throws before
    // the rename), then a fresh Outbox loads the same root.
    //
    // Mutation guard: if writeFileAtomic were folded to write straight to the
    // destination (no temp -> fsync -> rename), the interrupted write would leave
    // `manifest.json` itself half-written and unparseable, the run would fail to
    // load, and the prior good seq-1 record would be lost — so this test would fail.
    const root = await mkRoot();
    let manifestWrites = 0;
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "manifest") {
        manifestWrites++;
        if (manifestWrites === 2) {
          // Simulate the process dying mid-write: leave a truncated body at the
          // write's target path, then throw before writeFileAtomic can rename it.
          await fs.writeFile(ctx.path, '{"version":1,"runId":"r1","gen');
          throw new Error("simulated crash before rename");
        }
      }
      await write();
    };
    const a = makeOutbox(root, { rawWrite });
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "first")]); // fully lands (manifest write #1)
    // The second append's manifest write is interrupted; the call rejects.
    await assert.rejects(a.appendSegment("r1", 1, [textMsg(2, "second")]), /simulated crash/);

    // A fresh store over the same root must load the intact gen-1 manifest + seg-1,
    // never a partial file, and replay exactly the first message.
    const b = makeOutbox(root);
    await b.init();
    assert.equal(b.depthFor("r1")?.pendingMessages, 1, "only the committed record is pending");
    const c = collector();
    const res = await b.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => m.seq),
      [1],
      "the prior good segment is intact; the interrupted second write is not adopted",
    );
    assert.equal((c.flat()[0]?.payload as { text: string } | undefined)?.text, "first");
    assert.equal(c.flat()[0]?.kind, "text", "the record is the real message, not a partial-file tombstone");
  });

  it("2a. a valid manifest referencing a tampered segment yields per-seq gap tombstones", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "a"), textMsg(2, "b"), textMsg(3, "c")]);
    await tamperMac(await segFile(path.join(root, "r1")));

    const b = makeOutbox(root);
    await b.init();
    const c = collector();
    await b.drainRun("r1", c.send);
    const sent = c.flat();
    assert.deepEqual(
      sent.map((m) => m.seq),
      [1, 2, 3],
    );
    for (const m of sent) {
      assert.equal(m.kind, "status");
      assert.equal((m.payload as { event: string }).event, "message_dropped");
    }
  });

  it("2b. a tampered manifest is rejected and yields NO gap (a bad manifest proves nothing)", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r2", 1, [textMsg(1, "a"), textMsg(2, "b")]);
    await tamperMac(path.join(root, "r2", "manifest.json"));

    const { logger, lines } = recordingLogger();
    const b = makeOutbox(root, { log: logger });
    await b.init();
    const c = collector();
    const res = await b.drainRun("r2", c.send);
    assert.equal(c.calls(), 0, "send must never be called for a rejected manifest");
    assert.equal(res.staleRetired, 0);
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "warn" && l.msg.includes("MAC mismatch")),
    );
  });

  it("3. a symlinked run dir is refused (skipped, not followed)", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    // The real data lives at "r1-real" (its manifest's embedded runId matches its
    // directory name, so the runId-binding guard accepts it). "r1" is then a symlink
    // pointing at it, which init must refuse without following.
    await a.appendSegment("r1-real", 1, [textMsg(1, "real")]);
    await fs.symlink(path.join(root, "r1-real"), path.join(root, "r1"));

    const { logger, lines } = recordingLogger();
    const b = makeOutbox(root, { log: logger });
    await b.init();
    assert.ok(!b.runsWithPending().includes("r1"), "the symlink must be refused");
    assert.ok(b.runsWithPending().includes("r1-real"), "the real dir still loads");
    assert.equal(b.depthFor("r1"), undefined);
    const c = collector();
    await b.drainRun("r1", c.send);
    assert.equal(c.calls(), 0);
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "warn" && l.msg.includes("symlink")),
    );
  });

  it("3b. a symlinked root fails closed (disabled: writes no-op, drain replays nothing)", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "outbox-"));
    tmpRoots.push(dir);
    const real = path.join(dir, "outbox-real");
    await fs.mkdir(real, { recursive: true });
    const root = path.join(dir, "outbox");
    await fs.symlink(real, root); // the ROOT itself is a symlink (following it escapes /data)

    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { log: logger });
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "x")]);
    assert.deepEqual(o.runsWithPending(), [], "a symlinked root disables every write");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "error" && l.msg.includes("root is a symlink")),
    );
  });

  it("3c. a symlinked .key fails closed (disabled)", async () => {
    const root = await mkRoot();
    await fs.mkdir(root, { recursive: true });
    // A `.key` symlink is refused before it is ever read (lstat, never followed).
    await fs.symlink(path.join(root, "key-target-does-not-exist"), path.join(root, ".key"));

    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { log: logger });
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "x")]);
    assert.deepEqual(o.runsWithPending(), [], "a symlinked .key disables the store");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "error" && l.msg.includes(".key is a symlink")),
    );
  });

  it("4. quota replaces the oldest segment with a COMPACT range record → contiguous per-seq tombstones", async () => {
    const root = await mkRoot();
    // runMaxBytes = 1 forces eviction of the prior segment on every append.
    const o = makeOutbox(root, { runMaxBytes: 1 });
    await o.init();
    const big = "x".repeat(5000);
    await o.appendSegment("r1", 1, [textMsg(1, big)]);

    const runDir = path.join(root, "r1");
    // Capture the evicted segment's size + the run's accounted bytes before eviction.
    const segPath = await segFile(runDir);
    const segSize = statSync(segPath).size;
    assert.ok(segSize > 5000, "the segment embeds the 5000-byte message");
    const bytesBefore = await recordFileBytes(runDir);

    await o.appendSegment("r1", 1, [textMsg(2, "two")]);

    // Exactly one range record (evicted seg1) plus the surviving segment.
    const manifest = await readManifest(root, "r1");
    const kinds = (manifest.records as Array<{ kind: string; firstSeq: number; lastSeq: number }>).map((r) => r.kind);
    assert.deepEqual(kinds.sort(), ["range", "segment"]);
    assert.equal(o.depthFor("r1")?.pendingMessages, 2);

    // (a) The range record is COMPACT — it does not embed the evicted messages.
    // Mutation guard: if evictSegment wrote the original `messages` into the range
    // body, the range file would be ~segSize, not a few hundred bytes.
    const names = await fs.readdir(runDir);
    const rangeName = names.find((n) => n.startsWith("range-1-1-"));
    assert.ok(rangeName, "seg1 was evicted to a range record covering its exact range");
    const rangeSize = statSync(path.join(runDir, rangeName as string)).size;
    assert.ok(rangeSize < 1024, `the range record is well under 1 KiB (was ${rangeSize} bytes)`);
    assert.ok(rangeSize < segSize / 4, "the range record is far smaller than the evicted segment");
    assert.ok(!existsSync(segPath), "the evicted segment file was unlinked (D12: after the manifest install)");

    // (b) The run's accounted bytes dropped: the 5000-byte segment gave way to a
    // compact range + one small surviving segment.
    const bytesAfter = await recordFileBytes(runDir);
    assert.ok(bytesAfter < bytesBefore, `accounted bytes dropped after eviction (${bytesBefore} -> ${bytesAfter})`);

    const c = collector();
    await o.drainRun("r1", c.send);
    const sent = c.flat();
    assert.deepEqual(
      sent.map((m) => m.seq),
      [1, 2],
      "stream stays contiguous across the dropped range",
    );
    assert.equal(sent[0]?.kind, "status", "the dropped seq replays as a tombstone");
    assert.equal((sent[0]?.payload as { event: string } | undefined)?.event, "message_dropped");
    assert.equal(sent[1]?.kind, "text", "the surviving segment replays its real message");
  });

  it("4b. multiple consecutive evictions replay back-to-back range records as one contiguous stream", async () => {
    const root = await mkRoot();
    // runMaxBytes = 1 evicts the oldest surviving segment on every append, so after
    // four appends seqs 1-3 are all range records and only seq4 remains a segment.
    const o = makeOutbox(root, { runMaxBytes: 1 });
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "one")]);
    await o.appendSegment("r1", 1, [textMsg(2, "two")]);
    await o.appendSegment("r1", 1, [textMsg(3, "three")]);
    await o.appendSegment("r1", 1, [textMsg(4, "four")]);

    const manifest = await readManifest(root, "r1");
    const recs = (manifest.records as Array<{ kind: string; firstSeq: number }>).sort((a, b) => a.firstSeq - b.firstSeq);
    assert.deepEqual(
      recs.map((r) => r.kind),
      ["range", "range", "range", "segment"],
      "seqs 1-3 evicted to range records; seq4 survives",
    );

    const c = collector();
    const res = await o.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    const sent = c.flat();
    assert.deepEqual(
      sent.map((m) => m.seq),
      [1, 2, 3, 4],
      "the back-to-back range records replay as one contiguous per-seq tombstone stream",
    );
    assert.deepEqual(
      sent.map((m) => m.kind),
      ["status", "status", "status", "text"],
      "seqs 1-3 are tombstones; seq4 is the surviving real message",
    );
  });

  it("5. retention removes a fully-retired run past retentionMs, never one with undrained records", async () => {
    const root = await mkRoot();
    let clock = 1_000_000;
    const o = makeOutbox(root, { retentionMs: 1000, now: () => clock });
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "x")]);
    await o.appendSegment("r2", 1, [textMsg(1, "y")]); // r2 stays undrained forever

    // r1 has records → not removed even far past the window.
    await o.sweepRetention(clock + 10_000);
    assert.ok(o.runsWithPending().includes("r1"));

    // Drain r1 to empty, then age it off.
    const c = collector();
    const res = await o.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    await o.sweepRetention(clock + 1001);
    assert.equal(o.depthFor("r1"), undefined, "the fully-retired run aged off");

    // r2 never drained: retention must never remove it, however old.
    await o.sweepRetention(clock + 10_000_000);
    assert.ok(o.runsWithPending().includes("r2"), "an undrained run is never retention-removed");
  });

  it("6. the manifest generation and the .key survive a simulated restart", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "a")]);
    await a.appendSegment("r1", 1, [textMsg(2, "b")]);
    const keyBefore = await fs.readFile(path.join(root, ".key"));
    const genBefore = (await readManifest(root, "r1")).generation;
    assert.ok(genBefore >= 2, "generation advanced across appends");

    const b = makeOutbox(root);
    await b.init();
    const keyAfter = await fs.readFile(path.join(root, ".key"));
    assert.ok(keyBefore.equals(keyAfter), ".key was not re-minted on restart");
    assert.equal((await readManifest(root, "r1")).generation, genBefore, "init did not rewrite the manifest");

    // A restarted store can still replay what the first session wrote.
    const c = collector();
    const res = await b.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => m.seq),
      [1, 2],
    );
  });

  it("7. the key is token-independent: a second store over the same root reads the records with no token", async () => {
    const root = await mkRoot();
    // No token is passed to either constructor — the key lives in .key, not in any
    // join token, so token rotation can never strand records.
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 7, [textMsg(1, "kept")]);

    assert.equal((await fs.readFile(path.join(root, ".key"))).length, 32, ".key is a 32-byte worker-local secret");

    const b = makeOutbox(root);
    await b.init();
    const c = collector();
    await b.drainRun("r1", c.send);
    assert.equal((c.flat()[0]?.payload as { text: string } | undefined)?.text, "kept");
  });

  it("8. a missing .key with records present fails closed (disabled: replays nothing, append is a no-op)", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "a")]);
    await fs.rm(path.join(root, ".key"));

    const { logger, lines } = recordingLogger();
    const b = makeOutbox(root, { log: logger });
    await b.init();
    // Disabled: drain replays nothing and append is a no-op.
    const c = collector();
    await b.drainRun("r1", c.send);
    assert.equal(c.calls(), 0);
    await b.appendSegment("r1", 1, [textMsg(2, "b")]);
    assert.deepEqual(b.runsWithPending(), [], "disabled store tracks and writes nothing");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some(
        (l) => l.level === "error" && l.msg.includes("records present"),
      ),
    );
  });

  it("8b. a wrong-length .key fails closed (disabled: replays nothing, append is a no-op)", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "a")]);
    // Replace the 32-byte key with a wrong-length one: fail closed rather than mint
    // over it and orphan every existing MAC.
    await fs.writeFile(path.join(root, ".key"), Buffer.alloc(16), { mode: 0o600 });

    const { logger, lines } = recordingLogger();
    const b = makeOutbox(root, { log: logger });
    await b.init();
    const c = collector();
    await b.drainRun("r1", c.send);
    assert.equal(c.calls(), 0);
    await b.appendSegment("r1", 1, [textMsg(2, "b")]);
    assert.deepEqual(b.runsWithPending(), [], "disabled store tracks and writes nothing");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "error" && l.msg.includes("unreadable")),
    );
  });

  it("9. the reserve admits an appendRangeRecord on a full filesystem, then is replenished", async () => {
    const root = await mkRoot();
    const reservePath = path.join(root, ".reserve");
    // Seam: the FIRST range write hits ENOSPC (with the reserve still present);
    // the store must release the reserve to free space, so the RETRY range write
    // sees the reserve gone and succeeds. Every other write proceeds.
    let firstRangeWrite = true;
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "range") {
        if (firstRangeWrite) {
          firstRangeWrite = false;
          assert.ok(existsSync(reservePath), "reserve present when ENOSPC first hits");
          const err = new Error("no space left on device") as NodeJS.ErrnoException;
          err.code = "ENOSPC";
          throw err;
        }
        assert.ok(!existsSync(reservePath), "reserve released to admit the retry write");
      }
      await write();
    };
    const o = makeOutbox(root, { rawWrite });
    await o.init();
    assert.ok(existsSync(reservePath), "reserve preallocated at init");

    await o.appendRangeRecord("r1", 1, 5, 7);

    // The range record landed (3 seqs) despite the simulated full volume.
    assert.equal(o.depthFor("r1")?.pendingMessages, 3);
    const c = collector();
    await o.drainRun("r1", c.send);
    assert.deepEqual(
      c.flat().map((m) => m.seq),
      [5, 6, 7],
    );
    // The reserve was released to admit the write, then replenished.
    assert.ok(existsSync(reservePath), "reserve replenished after use");
    assert.equal(statSync(reservePath).size, OUTBOX_RANGE_RESERVE_BYTES);
  });

  it("10. spilledUnclean survives restart via uncleanRuns(), and clearSpillUnclean clears it", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.markSpillUnclean("r1");

    const b = makeOutbox(root);
    await b.init();
    assert.ok(b.uncleanRuns().includes("r1"), "a set spill-unclean flag is reported after restart");

    await b.clearSpillUnclean("r1");
    const d = makeOutbox(root);
    await d.init();
    assert.ok(!d.uncleanRuns().includes("r1"), "a cleared flag is not reported after restart");
  });

  it("11a. drainRun replays segments in ascending seq order and retires each on success", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "a")]);
    await o.appendSegment("r1", 1, [textMsg(2, "b")]);
    await o.appendSegment("r1", 1, [textMsg(3, "c")]);

    const c = collector();
    const res = await o.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => m.seq),
      [1, 2, 3],
    );
    assert.deepEqual(o.runsWithPending(), []);
  });

  it("11b. a StaleClaimError retires the record locally and counts staleRetired", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "a")]);
    await o.appendSegment("r1", 1, [textMsg(2, "b")]);
    await o.appendSegment("r1", 1, [textMsg(3, "c")]);

    let attempts = 0;
    const res = await o.drainRun("r1", async () => {
      attempts++;
      throw new StaleClaimError();
    });
    assert.equal(attempts, 3, "each pending record was attempted");
    assert.equal(res.retired, true, "all records retired locally");
    assert.equal(res.staleRetired, 3, "each stale-retired seq is counted");
    assert.deepEqual(o.runsWithPending(), [], "nothing left pending");
  });

  it("11c. a non-stale throw stops the drain and leaves the remaining records pending", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "a")]);
    await o.appendSegment("r1", 1, [textMsg(2, "b")]);
    await o.appendSegment("r1", 1, [textMsg(3, "c")]);

    let calls = 0;
    const res = await o.drainRun("r1", async () => {
      calls++;
      if (calls === 2) throw new Error("transient network");
    });
    assert.equal(res.retired, false);
    assert.equal(calls, 2, "the drain stopped at the failing record");
    assert.ok(o.runsWithPending().includes("r1"));
    assert.equal(o.depthFor("r1")?.pendingMessages, 2, "seq 1 retired; seqs 2 and 3 remain pending");
  });

  it("12. the worker-total quota evicts the GLOBALLY-oldest segment (by since) across runs", async () => {
    const root = await mkRoot();
    const msg = "z".repeat(4000); // each segment ~4.2 KiB
    let clock = 0;
    // runMaxBytes huge so only the worker-total quota binds; maxBytes admits two
    // segments but not three, so the third append evicts exactly one — the oldest.
    const o = makeOutbox(root, { runMaxBytes: 1 << 30, maxBytes: 10_000, now: () => clock });
    await o.init();
    // r2 is created FIRST (iterated first, so it is the initial "best") but is the
    // NEWER run; r1 is created second at an EARLIER `since`. The globally-oldest
    // pick must flip to r1 via the `since <` comparison, not insertion order.
    clock = 2000;
    await o.appendSegment("r2", 1, [textMsg(1, msg)]); // since 2000 (newer)
    clock = 1000;
    await o.appendSegment("r1", 1, [textMsg(1, msg)]); // since 1000 (older)
    clock = 3000;
    await o.appendSegment("r2", 1, [textMsg(2, msg)]); // trips the worker quota

    const m1 = await readManifest(root, "r1");
    assert.equal((m1.records[0] as { kind: string }).kind, "range", "the globally-oldest run (r1) was evicted");
    const m2 = await readManifest(root, "r2");
    assert.ok(
      (m2.records as Array<{ kind: string }>).every((r) => r.kind === "segment"),
      "the newer run's segments survive",
    );
  });

  it("12b. the globally-oldest tie-break falls to the smaller firstSeq at equal since", async () => {
    const root = await mkRoot();
    const msg = "z".repeat(4000);
    const clock = 5000; // both runs created at the SAME since → the tie-break is firstSeq
    const o = makeOutbox(root, { runMaxBytes: 1 << 30, maxBytes: 10_000, now: () => clock });
    await o.init();
    // rA (firstSeq 5) is iterated first as the initial "best"; rB (firstSeq 1) must
    // win the tie via `firstSeq < best.rec.firstSeq`.
    await o.appendSegment("rA", 1, [textMsg(5, msg)]);
    await o.appendSegment("rB", 1, [textMsg(1, msg)]);
    await o.appendSegment("rA", 1, [textMsg(6, msg)]); // trips the worker quota

    const mB = await readManifest(root, "rB");
    assert.equal((mB.records[0] as { kind: string }).kind, "range", "the smaller-firstSeq segment (rB seq1) was evicted");
    const mA = await readManifest(root, "rA");
    assert.ok(
      (mA.records as Array<{ kind: string }>).every((r) => r.kind === "segment"),
      "rA's segments survive the tie-break",
    );
  });

  it("H1. a non-bare runId cannot escape the root (retireRun/appendSegment refuse it)", async () => {
    const root = await mkRoot();
    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { log: logger });
    await o.init();

    // A sentinel OUTSIDE the root that a `../` escape would reach:
    // path.join(root, "../victim") resolves to a sibling of the outbox root.
    const outside = path.join(path.dirname(root), "victim");
    await fs.mkdir(outside, { recursive: true });
    await fs.writeFile(path.join(outside, "sentinel.txt"), "keep me");

    // retireRun's recursive delete must refuse the escaping component.
    await o.retireRun("../victim");
    assert.ok(existsSync(path.join(outside, "sentinel.txt")), "retireRun must not delete outside the root");

    // appendSegment must not write outside the root either.
    await o.appendSegment("../escape", 1, [textMsg(1, "nope")]);
    assert.ok(!existsSync(path.join(path.dirname(root), "escape")), "appendSegment must not write outside the root");
    assert.deepEqual(o.runsWithPending(), [], "no run is tracked for an escaping id");

    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some((l) => l.level === "warn" && l.msg.includes("runId")),
      "an escape attempt is logged",
    );
  });

  it("H2. concurrent appendSegment on the SAME run both persist (no lost generation)", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();

    // Without the per-run mutex both calls read the same manifest generation (empty
    // records), each installs `[...[], ownRef]`, and the later rename wins — losing
    // one record. The mutex serializes them, so both land.
    await Promise.all([
      o.appendSegment("r1", 1, [textMsg(1, "a")]),
      o.appendSegment("r1", 1, [textMsg(2, "b")]),
    ]);

    const manifest = await readManifest(root, "r1");
    assert.equal(manifest.records.length, 2, "both segments are listed (neither generation was lost)");
    assert.ok(manifest.generation >= 2, "each append advanced the generation");
    assert.equal(o.depthFor("r1")?.pendingMessages, 2);

    // A fresh store over the same root replays both, in seq order.
    const b = makeOutbox(root);
    await b.init();
    const c = collector();
    const res = await b.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => m.seq).sort((x, y) => x - y),
      [1, 2],
      "both records survived and drain in seq order",
    );
  });

  it("H3. a cross-run worker-quota eviction never mutates a BUSY victim's manifest (try-lock/defer)", async () => {
    // The cross-run hazard the M1 fix closes. The worker-total quota (maxBytes)
    // evicts the globally-oldest segment, which may belong to a DIFFERENT run B than
    // the appending run A. That eviction is a read-modify-write of B's manifest.json
    // generation. If B's OWN batcher is mid-append (holding B's per-run lock) the two
    // writers race on manifest.json and one generation is lost — B drops or reorders a
    // committed record. The fix takes a cross-run victim's lock NON-BLOCKING: a busy
    // victim is skipped and the eviction deferred (maxBytes is a SOFT target), so A
    // never touches B's manifest while B's lock is held.
    //
    // DISCRIMINATOR: while B's lock is held, A's append must create NO file in B's
    // directory. Under the unfixed code A's evictSegment(B) writes a range-*.json into
    // B's dir (and unlinks the evicted segment / rewrites B's manifest) regardless of
    // who wins the manifest race, so B's directory listing changes — and this test
    // fails. Under the fix the listing is untouched.
    const root = await mkRoot();
    const big = "x".repeat(5000); // each segment ~5.2 KiB
    const bDirName = "run-b";
    const bDir = path.join(root, bDirName);

    // Seam: once armed, pause ONLY run B's next manifest write (op_B, the slow
    // mutating op that will hold B's lock across A's append). B's initial append runs
    // BEFORE the gate is armed, and every other write — A's own writes, and on the
    // unfixed path A's eviction writes into B's dir — proceeds untouched.
    let armGate = false;
    let paused = false;
    let reachedOpBWrite!: () => void;
    const opBAtWrite = new Promise<void>((r) => {
      reachedOpBWrite = r;
    });
    let releaseOpB!: () => void;
    const opBGate = new Promise<void>((r) => {
      releaseOpB = r;
    });
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      const underB = ctx.path.includes(`${path.sep}${bDirName}${path.sep}`);
      if (armGate && !paused && ctx.kind === "manifest" && underB) {
        paused = true;
        reachedOpBWrite();
        await opBGate; // hold B's per-run lock until the test releases it
      }
      await write();
    };

    // runMaxBytes huge so only the worker-total quota binds; maxBytes admits ONE
    // segment but not two, so A's append trips the worker quota with B as the victim.
    const o = makeOutbox(root, { runMaxBytes: 1 << 30, maxBytes: 8000, rawWrite });
    await o.init();

    // B commits one big segment (fully) — the globally-oldest eviction target.
    await o.appendSegment(bDirName, 1, [textMsg(1, big)]);
    const bDirBefore = (await fs.readdir(bDir)).sort();
    const bGenBefore = (await readManifest(root, bDirName)).generation;

    // Start a slow mutating op on B that pauses at its manifest write, holding B's
    // per-run lock for the duration of A's append.
    armGate = true;
    const opB = o.markSpillUnclean(bDirName);
    await opBAtWrite;

    // A appends and trips the worker-total quota; B is the globally-oldest segment but
    // its lock is held, so the eviction must be deferred and B left untouched.
    await o.appendSegment("run-a", 1, [textMsg(1, big)]);

    // DISCRIMINATOR: A's cross-run eviction attempt wrote nothing into B's directory.
    const bDirDuring = (await fs.readdir(bDir)).sort();
    assert.deepEqual(
      bDirDuring,
      bDirBefore,
      "A must not mutate a busy victim's directory (cross-run eviction deferred)",
    );

    // Release B's slow op and let it finish cleanly.
    releaseOpB();
    await opB;

    // A's append succeeded despite the deferred eviction.
    assert.equal(o.depthFor("run-a")?.pendingMessages, 1, "A's append landed");

    // B lost no committed generation: exactly one mutation (op_B) advanced its
    // generation, its record set is intact, and its committed record replays as the
    // real message — never a dropped-range tombstone from a stolen eviction.
    const bManifestAfter = await readManifest(root, bDirName);
    assert.equal(bManifestAfter.generation, bGenBefore + 1, "B's generation advanced by exactly its own one mutation");
    assert.equal(bManifestAfter.records.length, 1, "B keeps its committed segment (no cross-run eviction)");
    assert.equal((bManifestAfter.records[0] as { kind: string }).kind, "segment", "B's record is still a real segment");

    const ca = collector();
    const resA = await o.drainRun("run-a", ca.send);
    assert.equal(resA.retired, true);
    assert.deepEqual(
      ca.flat().map((m) => m.seq),
      [1],
    );
    assert.equal(ca.flat()[0]?.kind, "text", "A's record replays as a real message");

    const cb = collector();
    const resB = await o.drainRun(bDirName, cb.send);
    assert.equal(resB.retired, true);
    assert.deepEqual(
      cb.flat().map((m) => m.seq),
      [1],
      "B's committed record replays contiguously",
    );
    assert.equal(cb.flat()[0]?.kind, "text", "B's record survived as the real message (no lost generation)");
    assert.equal((cb.flat()[0]?.payload as { text: string } | undefined)?.text, big);
  });

  it("H4. retention re-checks under the lock: a record appended during the sweep is NOT deleted", async () => {
    // The retention-sweep TOCTOU the M1 fix closes. sweepRetention decides a run is
    // removable (records empty, past retentionMs) OUTSIDE the per-run lock, collecting
    // a toRemove list, then deletes each UNDER the lock. Because the per-run mutex now
    // orders things deterministically, a legitimate appendSegment for that run that
    // wins the lock chain between the decision and the removal commits FIRST; the fix
    // re-checks emptiness + age under the lock and skips the run, so removeRun never
    // deletes the freshly-committed record.
    //
    // DISCRIMINATOR: while a paused appendSegment holds r1's lock (its manifest write
    // suspended, so r1's in-memory records are still empty), sweepRetention collects r1
    // and queues the removal BEHIND that lock. Releasing the paused write commits the
    // new record and frees the lock; the queued removal then runs. Under the UNFIXED
    // code removeRun deletes r1's whole subtree unconditionally, so the record is lost
    // (depthFor undefined, a fresh Outbox replays nothing) and this test fails. Under
    // the fix the re-check sees r1 tracked with one record and skips it, so it survives.
    const root = await mkRoot();
    const clock = 1_000_000;

    // Seam: once armed, pause r1's NEXT manifest write (the paused append that holds
    // r1's lock across the sweep). The seg-1 append and the drain-to-empty run BEFORE
    // the gate is armed, so their manifest writes proceed untouched.
    let armGate = false;
    let paused = false;
    let reachedAppendWrite!: () => void;
    const appendAtWrite = new Promise<void>((r) => {
      reachedAppendWrite = r;
    });
    let releaseAppend!: () => void;
    const appendGate = new Promise<void>((r) => {
      releaseAppend = r;
    });
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (armGate && !paused && ctx.kind === "manifest") {
        paused = true;
        reachedAppendWrite();
        await appendGate; // hold r1's per-run lock until the test releases it
      }
      await write();
    };

    const o = makeOutbox(root, { retentionMs: 1000, now: () => clock, rawWrite });
    await o.init();

    // r1 gets one record, then is drained empty and (via the sweep's `now`) aged past
    // retentionMs relative to its last write.
    await o.appendSegment("r1", 1, [textMsg(1, "first")]);
    const c0 = collector();
    const drained = await o.drainRun("r1", c0.send);
    assert.equal(drained.retired, true);
    assert.equal(o.depthFor("r1")?.pendingMessages, 0, "r1 is empty before the sweep");

    const sweepNow = clock + 5000; // well past retentionMs relative to r1's last write

    // Start (do not await) a legitimate appendSegment for a NEW record. It pauses at
    // its manifest write, holding r1's lock, so its record is not yet committed.
    armGate = true;
    const appendP = o.appendSegment("r1", 1, [textMsg(2, "second")]);
    await appendAtWrite;

    // sweepRetention collects r1 as empty (the paused append has not committed) — the
    // collection loop is synchronous, so it reads the still-empty in-memory manifest
    // before the append commits — then queues the removal behind r1's held lock.
    const sweepP = o.sweepRetention(sweepNow);

    // Release the paused append: it commits the new record and frees r1's lock; the
    // queued removal then runs and must re-check + SKIP, not delete.
    releaseAppend();
    await appendP;
    await sweepP;

    // The appended record SURVIVES: r1 is still tracked with one pending record.
    assert.equal(o.depthFor("r1")?.pendingMessages, 1, "the record appended during the sweep survives");

    // And a fresh Outbox over the same root replays it (r1's directory was NOT deleted).
    const b = makeOutbox(root, { retentionMs: 1000, now: () => clock });
    await b.init();
    const c = collector();
    const res = await b.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => m.seq),
      [2],
      "the just-appended record replays; r1 was not silently deleted",
    );
    assert.equal((c.flat()[0]?.payload as { text: string } | undefined)?.text, "second");
    assert.equal(c.flat()[0]?.kind, "text", "the survivor is the real message, not a tombstone");
  });

  it("13. a wide range record drains as BOUNDED chunks (≤ OUTBOX_DRAIN_CHUNK), contiguous per-seq, retired once", async () => {
    // A range record whose span far exceeds the drain chunk (a persistent
    // appendRangeRecord failure can let the pending range grow unboundedly). Replay
    // must emit BOUNDED, sequence-ordered chunks — never one huge tombstone array in a
    // single send() call. FAILS on the unfixed expandRecord, which materialises the
    // whole range and posts it as ONE oversized send.
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    const FIRST = 1;
    const LAST = 1200; // span > 2 * OUTBOX_DRAIN_CHUNK (500)
    const SPAN = LAST - FIRST + 1;
    await o.appendRangeRecord("r1", 1, FIRST, LAST);

    const batches: OutgoingMessage[][] = [];
    const res = await o.drainRun("r1", async (msgs) => {
      batches.push(msgs);
    });

    assert.equal(res.retired, true, "the record retires once every chunk lands");
    assert.ok(batches.length >= 3, `a wide range must split into multiple chunks (got ${batches.length})`);
    for (const b of batches) assert.ok(b.length <= 500, `each chunk is ≤ OUTBOX_DRAIN_CHUNK (got ${b.length})`);
    const flat = batches.flat();
    assert.equal(flat.length, SPAN, "one tombstone per seq over the whole range");
    assert.deepEqual(
      flat.map((m) => m.seq),
      Array.from({ length: SPAN }, (_, i) => FIRST + i),
      "the concatenation is contiguous ascending per-seq",
    );
    for (const m of flat) {
      assert.equal(m.kind, "status");
      assert.equal((m.payload as { event: string }).event, "message_dropped");
    }
    assert.deepEqual(o.runsWithPending(), [], "fully retired");
  });

  it("14. a wide range record whose send throws mid-drain stays PENDING and re-drains from the start", async () => {
    // A later chunk failing must leave the record pending (retired only after ALL
    // chunks land) and re-draining must re-send from the first seq — dedup on
    // (run_id, seq) absorbs the repeat. FAILS on the unfixed single-send expandRecord:
    // there is only one send call, so it cannot throw on a "later chunk" and the record
    // retires on the first pass.
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.appendRangeRecord("r1", 1, 1, 1200);

    let calls = 0;
    const res1 = await o.drainRun("r1", async () => {
      calls++;
      if (calls === 2) throw new Error("transient network");
    });
    assert.equal(res1.retired, false, "a throw on a later chunk leaves the record pending");
    assert.equal(calls, 2, "the drain stopped at the failing chunk");
    assert.ok(o.runsWithPending().includes("r1"), "the record is still pending");
    assert.equal(o.depthFor("r1")?.pendingMessages, 1200, "no partial retirement — the whole record remains");

    // Re-drain healthy: it re-sends from the START (the whole range replays again).
    const batches: OutgoingMessage[][] = [];
    const res2 = await o.drainRun("r1", async (msgs) => {
      batches.push(msgs);
    });
    assert.equal(res2.retired, true);
    const flat = batches.flat();
    assert.equal(flat[0]?.seq, 1, "re-drain restarts from the first seq");
    assert.equal(flat.length, 1200, "the whole range replays again");
  });

  it("15. a manifest copied into another run's directory (valid MAC, wrong embedded runId) is skipped", async () => {
    // Under the worker-local key a manifest copied from run A into run B's directory
    // still authenticates. loadRun must reject the cross-run manifest (the embedded
    // runId does not match the directory), or the drainer would post A's messages under
    // B's id. FAILS on the unfixed loadRun, which loads rB's records and replays them.
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("rA", 1, [textMsg(1, "a"), textMsg(2, "b")]);

    // Copy rA's whole directory (manifest + segment, both carrying embedded runId "rA"
    // and a valid MAC under the shared .key) into a directory named "rB".
    const src = path.join(root, "rA");
    const dst = path.join(root, "rB");
    await fs.mkdir(dst, { recursive: true });
    for (const name of await fs.readdir(src)) await fs.copyFile(path.join(src, name), path.join(dst, name));

    const { logger, lines } = recordingLogger();
    const b = makeOutbox(root, { log: logger });
    await b.init();

    assert.ok(b.runsWithPending().includes("rA"), "the genuine run still loads (its embedded runId matches)");
    assert.ok(!b.runsWithPending().includes("rB"), "the cross-run copy is skipped");
    assert.equal(b.depthFor("rB"), undefined, "no records loaded for the cross-run copy");
    const c = collector();
    const res = await b.drainRun("rB", c.send);
    assert.equal(c.calls(), 0, "nothing replays for the cross-run copy");
    assert.equal(res.retired, true, "an unknown/rejected run has nothing to replay");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some(
        (l) => l.level === "warn" && l.msg.includes("cross-run"),
      ),
      "the cross-run manifest is logged",
    );
  });

  it("15b. a genuine manifest referencing a segment file from ANOTHER run replays gap tombstones, not the foreign messages", async () => {
    // Defense in depth (readSegmentFile's runId bind): a genuine manifest (runId matches
    // the directory) whose referenced segment file was swapped for another run's
    // (valid MAC, embedded runId "rA") must NOT replay the foreign run's real payloads —
    // the segment is unrecoverable, so the manifest-proven range replays as gap
    // tombstones. FAILS on the unfixed readSegmentFile, which returns rA's messages.
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("rA", 1, [textMsg(1, "from-A-1"), textMsg(2, "from-A-2")]);
    await a.appendSegment("rB", 1, [textMsg(1, "from-B-1"), textMsg(2, "from-B-2")]);

    // Swap rB's segment file for rA's (same filename, valid MAC, embedded runId "rA");
    // rB's manifest stays genuine (runId "rB").
    const segName = "seg-1-2-v1.json";
    await fs.copyFile(path.join(root, "rA", segName), path.join(root, "rB", segName));

    const b = makeOutbox(root);
    await b.init();
    const c = collector();
    const res = await b.drainRun("rB", c.send);
    assert.equal(res.retired, true);
    const sent = c.flat();
    assert.deepEqual(
      sent.map((m) => m.seq),
      [1, 2],
      "the genuine manifest still proves the seq range",
    );
    for (const m of sent) {
      assert.equal(m.kind, "status", "a foreign-run segment is unrecoverable → gap tombstones");
      assert.equal((m.payload as { event: string }).event, "message_dropped");
    }
    assert.ok(
      sent.every((m) => !String((m.payload as { text?: string }).text ?? "").includes("from-A")),
      "the foreign run's real messages must never be replayed under this run",
    );
  });

  it("15c. a range file swapped for another run's (valid MAC, foreign runId) replays under generation 0, not the foreign generation", async () => {
    // Defense in depth (the range-record generation bind in replayRecord): a genuine
    // manifest (runId matches the directory) whose referenced RANGE file was swapped for
    // another run's (valid MAC, embedded runId "rA", generation 7) must NOT lend that
    // foreign generation to the replayed tombstones — a range file's runId mismatch falls
    // back to generation 0. The seq range still comes from the genuine manifest. FAILS on
    // the unfixed generation read, which trusts the foreign file's generation (7).
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendRangeRecord("rA", 7, 1, 3); // rA's range file: embedded runId "rA", generation 7
    await a.appendRangeRecord("rB", 9, 1, 3); // rB genuine: manifest runId "rB"

    // Swap rB's range file for rA's (same filename, valid MAC, embedded runId "rA");
    // rB's manifest stays genuine (runId "rB").
    const rangeName = (await fs.readdir(path.join(root, "rB"))).find(
      (n) => n.startsWith("range-") && n.endsWith(".json"),
    );
    assert.ok(rangeName, "rB has a range file");
    await fs.copyFile(path.join(root, "rA", rangeName), path.join(root, "rB", rangeName));

    const b = makeOutbox(root);
    await b.init();
    const gens: number[] = [];
    const seqs: number[] = [];
    const res = await b.drainRun("rB", async (msgs, gen) => {
      gens.push(gen);
      for (const m of msgs) seqs.push(m.seq);
    });
    assert.equal(res.retired, true);
    assert.deepEqual(seqs, [1, 2, 3], "the genuine manifest still proves the seq range as gap tombstones");
    assert.ok(gens.length > 0, "the record replayed");
    assert.ok(gens.every((g) => g === 0), "a foreign-run range file must not lend its generation; replay under 0");
  });

  it("15d. a segment file swapped for ANOTHER RANGE of the SAME run (valid MAC, matching runId) replays gap tombstones, not the foreign-range messages", async () => {
    // The MAC-key range bind in readSegmentFile: every record in a run shares one MAC
    // key, so a valid segment from a DIFFERENT range of the SAME run authenticates when
    // swapped in for another record's file (runId matches, MAC verifies) — the runId
    // bind of 15b does not catch this. Binding the body's firstSeq/lastSeq (and the
    // message bounds) to the manifest record's range is what blocks replaying foreign
    // messages or mis-advancing the cursor: the mismatched record replays as per-seq gap
    // tombstones over ITS manifest range. FAILS on the unfixed readSegmentFile, which
    // returns the swapped segment's messages (seqs 3,4) for the [1,2] record — seqs 1,2
    // vanish and 3,4 replay twice.
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("rS", 1, [textMsg(1, "one"), textMsg(2, "two")]);
    await a.appendSegment("rS", 1, [textMsg(3, "three"), textMsg(4, "four")]);

    // Swap the [1,2] record's file contents for the [3,4] segment's authenticated bytes.
    // The MAC stays valid (same run, same key) but the body's firstSeq/lastSeq (3/4) no
    // longer match the [1,2] manifest record's range.
    const runDir = path.join(root, "rS");
    const seg34 = await fs.readFile(path.join(runDir, "seg-3-4-v1.json"));
    await fs.writeFile(path.join(runDir, "seg-1-2-v1.json"), seg34);

    const b = makeOutbox(root);
    await b.init();
    const c = collector();
    const res = await b.drainRun("rS", c.send);
    assert.equal(res.retired, true, "the run fully retires");

    const sent = c.flat();
    const bySeq = new Map(sent.map((m) => [m.seq, m]));
    assert.deepEqual(
      [...bySeq.keys()].sort((x, y) => x - y),
      [1, 2, 3, 4],
      "the manifest ranges still prove a contiguous 1..4 stream (no vanished/duplicated seqs)",
    );
    // The mismatched [1,2] record replays as gap tombstones over ITS range, never the
    // foreign seqs' payloads.
    for (const s of [1, 2]) {
      const m = bySeq.get(s);
      assert.ok(m, `seq ${s} was replayed`);
      assert.equal(m.kind, "status", `seq ${s} is a gap tombstone`);
      const p = m.payload as { event?: string; text?: string };
      assert.equal(p.event, "message_dropped", `seq ${s} is a drop tombstone`);
      assert.ok(
        !String(p.text ?? "").includes("three"),
        "the foreign-range messages (three/four) must never replay under the [1,2] record",
      );
    }
    // The untouched [3,4] record replays its real messages exactly once.
    const m3 = bySeq.get(3);
    const m4 = bySeq.get(4);
    assert.ok(m3 && m4, "seqs 3 and 4 were replayed");
    assert.equal((m3.payload as { text?: string }).text, "three", "seq 3 is the real message");
    assert.equal((m4.payload as { text?: string }).text, "four", "seq 4 is the real message");
  });

  it("16. a root that cannot be created fails closed (init resolves, disabled; no throw at startup)", async () => {
    // init()'s first act is fs.mkdir(this.root). A throwing root creation (EACCES/EROFS/
    // ENOSPC, here forced by pre-creating the root path as a regular FILE so mkdir hits
    // EEXIST/ENOTDIR) must be caught, logged and disable the store — never reject, which
    // would abort worker startup at `await outbox.init()` in main.ts. FAILS on the unfixed
    // init(), whose unguarded mkdir rejects the promise.
    const root = await mkRoot();
    await fs.writeFile(root, "not a directory"); // now mkdir(root, {recursive:true}) throws
    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { log: logger });
    await assert.doesNotReject(o.init(), "init must resolve, never reject, when the root cannot be created");
    assert.equal(o.isDisabled(), true, "a root that cannot be created fails closed (disabled)");
    // Disabled → every later call is a safe no-op.
    await o.appendSegment("r1", 1, [textMsg(1, "x")]);
    assert.deepEqual(o.runsWithPending(), [], "a disabled store persists nothing");
    const c = collector();
    const res = await o.drainRun("r1", c.send);
    assert.equal(c.calls(), 0, "a disabled store replays nothing");
    assert.equal(res.retired, false, "drain on a disabled store retires nothing");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some(
        (l) => l.level === "error" && l.msg.includes("cannot create root"),
      ),
      "the failure is logged",
    );
  });

  it("H4b. ordinary reclaim still deletes an empty, aged run with no concurrent append", async () => {
    // The fix does not weaken the ordinary reclaim path: with no concurrent append the
    // under-lock re-check still finds the run empty and aged, so it IS removed.
    const root = await mkRoot();
    const clock = 1_000_000;
    const o = makeOutbox(root, { retentionMs: 1000, now: () => clock });
    await o.init();
    await o.appendSegment("r1", 1, [textMsg(1, "x")]);
    const c = collector();
    const res = await o.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.equal(o.depthFor("r1")?.pendingMessages, 0);

    await o.sweepRetention(clock + 5000);
    assert.equal(o.depthFor("r1"), undefined, "an empty, aged run with no concurrent append is reclaimed");
    assert.ok(!existsSync(path.join(root, "r1")), "its directory was deleted");
  });
});

// PRD #1391 M3 (Run B) — the terminal-journal STORE primitives, the canonicaliser, the
// terminal-sized reserve upgrade, and the reserve_exhausted fallback. Store-level only:
// there is no send-path consumer yet (that is M3b), so these tests are the module's only
// consumer of the new surface, which is what keeps knip/deadcode green over its exports.

async function terminalFileNames(runDir: string): Promise<string[]> {
  const names = await fs.readdir(runDir).catch(() => [] as string[]);
  return names.filter((n) => n.startsWith("terminal-") && n.endsWith(".json")).sort();
}

describe("Outbox startup terminal temp cleanup (#2308)", () => {
  const uuid = "12345678-abcd-4abc-8abc-123456789abc";
  const tempName = (gen: number) => `terminal-${gen}.json.${uuid}.tmp`;
  const body = () => canonicalizeTerminalBody({ status: "completed", report_md: "preserve me" }, 1 << 20);

  it("stale temp-only run loses protection on restart and can retire", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    const dir = path.join(root, "r1");
    await fs.mkdir(dir);
    const tmp = path.join(dir, tempName(0));
    await fs.writeFile(tmp, "interrupted write");
    assert.equal(await a.hasPhysicalTerminalProtection("r1"), true);
    const b = makeOutbox(root);
    await b.init();
    assert.equal(existsSync(tmp), false, "startup removes stale canonical terminal temp");
    assert.equal(await b.hasPhysicalTerminalProtection("r1"), false);
    await b.retireRun("r1");
    assert.equal(existsSync(dir), false);
  });

  it("preserves installed bytes and pending state while removing separate and hardlinked temps", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.journalTerminal("r1", 1, "reviewing", 0, body());
    const dir = path.join(root, "r1");
    const installed = path.join(dir, "terminal-1.json");
    const bytes = await fs.readFile(installed);
    await fs.link(installed, path.join(dir, tempName(1)));
    await fs.writeFile(path.join(dir, tempName(2)), "partial");
    const b = makeOutbox(root);
    await b.init();
    assert.deepEqual((await fs.readdir(dir)).sort(), ["terminal-1.json"]);
    assert.deepEqual(await fs.readFile(installed), bytes);
    assert.equal(b.listPendingTerminals().length, 1);
    assert.equal(b.hasPendingTerminal("r1", 1), true);
    assert.equal(await b.hasPhysicalTerminalProtection("r1"), true);
    await b.retireRun("r1");
    assert.deepEqual(await fs.readFile(installed), bytes);
  });

  it("preserves unknown and near matches, symlinks, directories and finalize temps", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    const dir = path.join(root, "r1");
    await fs.mkdir(dir);
    const names = [
      tempName(1).replace("terminal-1", "terminal-01"),
      tempName(1).replace("terminal-1", "terminal-9007199254740992"),
      tempName(1).replace(uuid, uuid.toUpperCase()),
      tempName(1).replace("-4abc-", "-3abc-"),
      tempName(1).replace("-8abc-", "-7abc-"),
      tempName(1) + ".extra",
      tempName(1).replace("terminal-", "finalize-"),
      "terminal-unknown.tmp",
    ];
    for (const name of names) await fs.writeFile(path.join(dir, name), "untouched");
    const target = path.join(root, "target");
    await fs.writeFile(target, "target bytes");
    await fs.symlink(target, path.join(dir, tempName(2)));
    await fs.mkdir(path.join(dir, tempName(3)));
    const b = makeOutbox(root);
    await b.init();
    assert.deepEqual((await fs.readdir(dir)).sort(), [...names, tempName(2), tempName(3)].sort());
    for (const name of names) assert.equal(await fs.readFile(path.join(dir, name), "utf8"), "untouched");
    assert.equal((await fs.lstat(path.join(dir, tempName(2)))).isSymbolicLink(), true);
    assert.equal((await fs.lstat(path.join(dir, tempName(3)))).isDirectory(), true);
    assert.equal(await fs.readFile(target, "utf8"), "target bytes");
    assert.equal(await b.hasPhysicalTerminalProtection("r1"), true);
  });

  it("cleans before the manifest-present key-missing early return", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "message")]);
    await a.journalTerminal("r1", 1, "reviewing", 1, body());
    const dir = path.join(root, "r1");
    const manifest = await fs.readFile(path.join(dir, "manifest.json"));
    const installed = await fs.readFile(path.join(dir, "terminal-1.json"));
    await fs.writeFile(path.join(dir, tempName(2)), "partial");
    await fs.unlink(path.join(root, ".key"));
    const b = makeOutbox(root);
    await b.init();
    assert.equal(existsSync(path.join(dir, tempName(2))), false);
    assert.equal(existsSync(path.join(root, ".key")), false);
    assert.deepEqual(await fs.readFile(path.join(dir, "manifest.json")), manifest);
    assert.deepEqual(await fs.readFile(path.join(dir, "terminal-1.json")), installed);
    assert.equal(b.listPendingTerminals().length, 1);
    assert.equal(b.listPendingTerminals()[0]?.outcome_kind, "unknown", "unreadable evidence stays snapshot-visible");
    assert.equal(await b.hasPendingPolicyOutcome("r1"), true);
    assert.equal(await b.hasPhysicalTerminalProtection("r1"), true);
    await b.retireRun("r1");
    assert.deepEqual(await fs.readFile(path.join(dir, "terminal-1.json")), installed);
  });

  for (const operation of ["readdir", "lstat", "unlink"] as const) {
    it(`best-effort ${operation} failure retains the temp and physical protection`, async () => {
      const root = await mkRoot();
      const a = makeOutbox(root);
      await a.init();
      const dir = path.join(root, "r1");
      await fs.mkdir(dir);
      const tmp = path.join(dir, tempName(1));
      await fs.writeFile(tmp, "partial");
      const { logger, lines } = recordingLogger();
      const b = makeOutbox(root, { log: logger });
      const original = fs[operation];
      let injected = false;
      const replacement = async (...args: unknown[]) => {
        if (String(args[0]) === (operation === "readdir" ? dir : tmp) && !injected) {
          injected = true;
          throw new Error("private filesystem detail");
        }
        return Reflect.apply(original, fs, args);
      };
      try {
        Object.defineProperty(fs, operation, { value: replacement, configurable: true, writable: true });
        await b.init();
      } finally {
        Object.defineProperty(fs, operation, { value: original, configurable: true, writable: true });
      }
      assert.equal(injected, true);
      assert.equal(existsSync(tmp), true);
      assert.equal(await b.hasPhysicalTerminalProtection("r1"), true);
      assert.ok(lines.some((line) => (line as { msg: string }).msg === "outbox: terminal temp startup cleanup failed"));
      assert.equal(JSON.stringify(lines).includes("private filesystem detail"), false);
    });
  }

  it("fsyncs earlier removals even when a later unlink fails", async () => {
    const root = await mkRoot();
    const a = makeOutbox(root);
    await a.init();
    const dir = path.join(root, "r1");
    await fs.mkdir(dir);
    for (const gen of [1, 2]) await fs.writeFile(path.join(dir, tempName(gen)), "partial");
    const originalUnlink = fs.unlink;
    const originalOpen = fs.open;
    let attempts = 0;
    let synced = false;
    try {
      fs.unlink = async (file) => {
        if (path.dirname(String(file)) === dir && ++attempts === 2) throw new Error("later failure");
        return originalUnlink(file);
      };
      fs.open = async (...args) => {
        const handle = await originalOpen(...args);
        if (String(args[0]) === dir) {
          const originalSync = handle.sync.bind(handle);
          handle.sync = async () => { synced = true; await originalSync(); };
        }
        return handle;
      };
      await makeOutbox(root).init();
    } finally {
      fs.unlink = originalUnlink;
      fs.open = originalOpen;
    }
    assert.equal(attempts, 2);
    assert.equal(synced, true, "successful earlier unlink gets a directory fsync");
    assert.equal((await fs.readdir(dir)).length, 1);
    assert.equal(await a.hasPhysicalTerminalProtection("r1"), true);
  });

  it("retirement waits for a live terminal temp to be installed", async () => {
    const root = await mkRoot();
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let reached!: (file: string) => void;
    const paused = new Promise<string>((resolve) => { reached = resolve; });
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      await write();
      if (ctx.kind === "terminal" && path.basename(ctx.path).startsWith("terminal-1.json.") && ctx.path.endsWith(".tmp")) {
        reached(ctx.path);
        await gate;
      }
    };
    const a = makeOutbox(root, { rawWrite });
    await a.init();
    const journal = a.journalTerminal("r1", 1, "reviewing", 0, body());
    let retirement: Promise<void> | undefined;
    try {
      const tmp = await paused;
      assert.equal(existsSync(tmp), true);
      assert.equal(existsSync(path.join(root, "r1", "terminal-1.json")), false);
      assert.equal(await a.hasPhysicalTerminalProtection("r1"), true);
      retirement = a.retireRun("r1");
    } finally {
      release();
      const [result] = await Promise.all([journal, retirement]);
      assert.deepEqual(result, { journaled: true, adopted: false });
    }
    assert.equal(a.hasPendingTerminal("r1", 1), true);
    assert.equal(await a.hasPhysicalTerminalProtection("r1"), true);
    assert.equal(existsSync(path.join(root, "r1", "terminal-1.json")), true);
  });
});

describe("Outbox M3 terminal-journal store (PRD #1391 Run B)", () => {
  it("T1. journalTerminal installs terminal-<gen>.json crash-atomically and lists it as pending", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();

    const body = canonicalizeTerminalBody({ status: "completed", branch: "agent/issue-9", report_md: "done" }, 1 << 20);
    const res = await o.journalTerminal("r1", 3, "reviewing", 42, body);
    assert.deepEqual(res, { journaled: true, adopted: false });

    // The journal file exists, keyed by generation, NOT in the message manifest.
    assert.deepEqual(await terminalFileNames(path.join(root, "r1")), ["terminal-3.json"]);
    assert.ok(!existsSync(path.join(root, "r1", "manifest.json")), "a terminal-only run writes no message manifest");

    // Depth + list surface the pending terminal, defaulting the message side to 0.
    const depth = o.depthFor("r1");
    assert.equal(depth?.pendingTerminal, 1);
    assert.equal(depth?.pendingMessages, 0);
    assert.equal(depth?.blockedReason, undefined, "an un-refused journal is not blocked");
    const pending = o.listPendingTerminals();
    assert.equal(pending.length, 1);
    assert.deepEqual(
      { run_id: pending[0]?.run_id, claim_generation: pending[0]?.claim_generation, phase: pending[0]?.phase, blocked: pending[0]?.blocked },
      { run_id: "r1", claim_generation: 3, phase: "reviewing", blocked: false },
    );
  });

  it("T2. no-replace install is first-writer-wins: a second outcome for one generation is adopted, not overwritten", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();

    const first = canonicalizeTerminalBody({ status: "completed", branch: "b1", report_md: "FIRST" }, 1 << 20);
    const r1 = await o.journalTerminal("r1", 5, "implementing", 10, first);
    assert.deepEqual(r1, { journaled: true, adopted: false });

    // A DIFFERENT outcome for the SAME generation (the permanent-failure hook racing a
    // completion, fact 1) must adopt the first durable winner, never clobber it (D4).
    const second = canonicalizeTerminalBody({ status: "failed", branch: "b2", report_md: "SECOND" }, 1 << 20);
    const r2 = await o.journalTerminal("r1", 5, "reviewing", 12, second);
    assert.deepEqual(r2, { journaled: true, adopted: true }, "the second install adopts the first winner");

    // The on-disk journal still holds the FIRST body.
    const raw = JSON.parse(await fs.readFile(path.join(root, "r1", "terminal-5.json"), "utf8")) as {
      body: { status: string; report_md: string };
      phase_at_journal: string;
    };
    assert.equal(raw.body.status, "completed", "the first outcome's status survives");
    assert.equal(raw.body.report_md, "FIRST", "the second outcome never overwrote the first body");
    assert.equal(raw.phase_at_journal, "implementing", "the first writer's metadata is preserved");
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1, "still exactly one pending terminal for the generation");
  });

  it("T3. a terminal on an exhausted reserve returns reserve_exhausted (unjournaled), never throws or drops silently", async () => {
    const root = await mkRoot();
    // Seam: EVERY terminal temp write hits ENOSPC, even after the reserve is released. So the
    // store cannot admit the journal at all — it must SIGNAL the caller, not throw or drop.
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "terminal") {
        const err = new Error("no space left on device") as NodeJS.ErrnoException;
        err.code = "ENOSPC";
        throw err;
      }
      await write();
    };
    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { rawWrite, log: logger });
    await o.init();

    const body = canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: "x" }, 1 << 20);
    const res = await o.journalTerminal("r1", 1, "reviewing", 5, body);
    assert.deepEqual(res, { journaled: false, reason: "reserve_exhausted" }, "the caller is told to send unjournaled");

    // Nothing was left on disk, nothing is tracked pending, and the error was LOGGED (never silent).
    assert.deepEqual(await terminalFileNames(path.join(root, "r1")), []);
    assert.equal(o.depthFor("r1"), undefined);
    assert.equal(o.listPendingTerminals().length, 0);
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some(
        (l) => l.level === "error" && l.msg.includes("reserve exhausted"),
      ),
      "the unjournaled fallback is logged as an error",
    );
  });

  it("T4. retireTerminal unlinks the journal and drops it from the pending set", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 2, "reviewing", 7, canonicalizeTerminalBody({ status: "completed" }, 1 << 20));
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1);

    assert.equal(await o.retireTerminal("r1", 2), true);
    assert.deepEqual(await terminalFileNames(path.join(root, "r1")), [], "the journal file was unlinked");
    assert.equal(o.depthFor("r1")?.pendingTerminal, 0);
    assert.equal(o.listPendingTerminals().length, 0);
  });

  for (const missingAt of ["inspection", "unlink"] as const) {
    it("M1: absent terminal at " + missingAt + " retires once and restores exact finalize eligibility", async t => {
      const root = await mkRoot();
      const o = makeOutbox(root);
      await o.init();
      await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
      await o.journalFinalize("r1", 2);
      const identity = o.finalizeRecordIdentity("r1", 2)!;
      const signal = new AbortController().signal;
      assert.deepEqual(o.listPendingFinalizes(), []);
      assert.equal(await o.retireFinalizeIfEligible("r1", 2, () => true, signal, identity), false);
      const file = path.join(root, "r1", "terminal-2.json");
      const unlink = fs.unlink.bind(fs);
      let attempts = 0;
      if (missingAt === "inspection") await unlink(file);
      t.mock.method(fs, "unlink", async (selected: Parameters<typeof unlink>[0]) => {
        if (String(selected) !== file) return unlink(selected);
        attempts++;
        await unlink(selected);
        throw Object.assign(new Error("removed by another actor"), { code: "ENOENT" });
      });
      assert.equal(await o.retireTerminal("r1", 2), true);
      assert.equal(attempts, missingAt === "inspection" ? 0 : 1);
      assert.equal(o.depthFor("r1")?.pendingTerminal, 0);
      assert.deepEqual(o.listPendingTerminals(), []);
      assert.deepEqual(o.listPendingFinalizes(), [{ run_id: "r1", claim_generation: 2 }]);
      assert.equal(o.finalizeRecordIdentity("r1", 2), identity);
      assert.equal(await o.retireTerminal("r1", 2), false, "repeated absence emits no retirement event");
      assert.equal(await o.retireTerminal("r1", 9), false, "never-installed absence emits no retirement event");
      assert.equal(await o.retireFinalizeIfEligible("r1", 2, () => true, signal, {}), false);
      assert.equal(await o.retireFinalizeIfEligible("r1", 2, () => true, signal, identity), true);
    });
  }

  for (const failure of ["empty root symlink", "broken root symlink", "root EACCES", "root EIO", "root file"] as const) {
    it("M1: ordinary retirement protects " + failure, async t => {
      const root = await mkRoot();
      const o = makeOutbox(root);
      await o.init();
      await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
      await o.journalFinalize("r1", 2);
      const identity = o.finalizeRecordIdentity("r1", 2)!;
      const pending = o.listPendingTerminals();
      const saved = path.join(path.dirname(root), "saved");
      const file = path.join(root, "r1", "terminal-2.json");
      const original = await fs.readFile(file);
      const finalize = await fs.readFile(path.join(root, "r1", "finalize-2.json"));
      let retainedRoot = root;
      if (failure === "root EACCES" || failure === "root EIO") {
        const lstat = fs.lstat.bind(fs);
        t.mock.method(fs, "lstat", async (...args: Parameters<typeof lstat>) => {
          if (String(args[0]) === root) throw Object.assign(new Error("root inspection failed"), {
            code: failure === "root EACCES" ? "EACCES" : "EIO",
          });
          return lstat(...args);
        });
      } else {
        await fs.rename(root, saved);
        retainedRoot = saved;
        if (failure === "root file") await fs.writeFile(root, "not a directory");
        else {
          const target = path.join(path.dirname(root), "target");
          if (failure === "empty root symlink") await fs.mkdir(target);
          await fs.symlink(target, root);
        }
      }
      const unlink = t.mock.method(fs, "unlink", async () => { throw new Error("unexpected unlink"); });
      assert.equal(await o.retireTerminal("r1", 2), false);
      assert.equal(unlink.mock.callCount(), 0);
      assert.equal(o.hasPendingTerminal("r1", 2), true);
      assert.deepEqual(o.listPendingTerminals(), pending);
      assert.equal(o.finalizeRecordIdentity("r1", 2), identity);
      assert.deepEqual(o.listPendingFinalizes(), []);
      assert.equal(await o.retireFinalizeIfEligible("r1", 2, () => true, new AbortController().signal, identity), false);
      assert.deepEqual(await fs.readFile(path.join(retainedRoot, "r1", "terminal-2.json")), original);
      assert.deepEqual(await fs.readFile(path.join(retainedRoot, "r1", "finalize-2.json")), finalize);
    });
  }

  for (const missing of ["root", "run directory"] as const) {
    it("M1: ordinary retirement accepts safe missing " + missing, async t => {
      const root = await mkRoot();
      const o = makeOutbox(root);
      await o.init();
      await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
      await o.journalFinalize("r1", 2);
      const identity = o.finalizeRecordIdentity("r1", 2)!;
      await fs.rm(missing === "root" ? root : path.join(root, "r1"), { recursive: true });
      const unlink = t.mock.method(fs, "unlink", async () => { throw new Error("unexpected unlink"); });
      assert.equal(await o.retireTerminal("r1", 2), true);
      assert.equal(unlink.mock.callCount(), 0);
      assert.equal(o.hasPendingTerminal("r1", 2), false);
      assert.equal(o.finalizeRecordIdentity("r1", 2), identity);
      assert.deepEqual(o.listPendingFinalizes(), [{ run_id: "r1", claim_generation: 2 }]);
      assert.equal(await o.retireTerminal("r1", 2), false);
    });
  }

  for (const failure of ["canonical-path ENOENT", "root swapped to an empty symlink mid-inspection"] as const) {
    it("M1: inspection ENOENT is not journal absence: " + failure, async t => {
      const root = await mkRoot();
      const o = makeOutbox(root);
      await o.init();
      await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
      const original = await fs.readFile(path.join(root, "r1", "terminal-2.json"));
      const saved = path.join(path.dirname(root), "saved");
      let retainedRoot = root;
      if (failure === "canonical-path ENOENT") {
        t.mock.method(o as unknown as { realpath: (file: string) => Promise<string> }, "realpath", async () => {
          throw Object.assign(new Error("canonical path unavailable"), { code: "ENOENT" });
        });
      } else {
        const lstat = fs.lstat.bind(fs);
        let rootLstats = 0;
        t.mock.method(fs, "lstat", async (...args: Parameters<typeof lstat>) => {
          // The second root lstat is inspection's; swap the root before it answers.
          if (String(args[0]) === root && ++rootLstats === 2) {
            await fs.rename(root, saved);
            const target = path.join(path.dirname(root), "target");
            await fs.mkdir(target);
            await fs.symlink(target, root);
          }
          return lstat(...args);
        });
        retainedRoot = saved;
      }
      assert.equal(await o.retireTerminal("r1", 2), false);
      assert.equal(o.hasPendingTerminal("r1", 2), true);
      assert.deepEqual(await fs.readFile(path.join(retainedRoot, "r1", "terminal-2.json")), original);
    });
  }

  it("M1: unlink ENOENT after the root is swapped for an empty symlink retains the entry", async t => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
    const file = path.join(root, "r1", "terminal-2.json");
    const original = await fs.readFile(file);
    const saved = path.join(path.dirname(root), "saved");
    const unlink = fs.unlink.bind(fs);
    t.mock.method(fs, "unlink", async (selected: Parameters<typeof unlink>[0]) => {
      if (String(selected) === file) {
        await fs.rename(root, saved);
        const target = path.join(path.dirname(root), "target");
        await fs.mkdir(target);
        await fs.symlink(target, root);
      }
      return unlink(selected);
    });
    assert.equal(await o.retireTerminal("r1", 2), false);
    assert.equal(o.hasPendingTerminal("r1", 2), true);
    assert.deepEqual(await fs.readFile(path.join(saved, "r1", "terminal-2.json")), original);
  });

  it("M1: retiring an absent generation retains sibling terminal finalize protection", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    for (const generation of [2, 3]) await o.journalTerminal("r1", generation, "reviewing", 7, { status: "completed" });
    await o.journalFinalize("r1", 2);
    const identity = o.finalizeRecordIdentity("r1", 2)!;
    await fs.unlink(path.join(root, "r1", "terminal-2.json"));
    assert.equal(await o.retireTerminal("r1", 2), true);
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1);
    assert.deepEqual(o.listPendingTerminals().map(entry => entry.claim_generation), [3]);
    assert.ok(await o.readTerminalJournal("r1", 3));
    assert.deepEqual(o.listPendingFinalizes(), []);
    assert.equal(await o.retireFinalizeIfEligible("r1", 2, () => true, new AbortController().signal, identity), false);
    assert.equal(o.finalizeRecordIdentity("r1", 2), identity);
  });

  for (const failure of ["directory", "EACCES", "EIO", "symlink", "run symlink", "noncanonical run", "malformed", "oversized", "key unavailable", "selected filename", "MAC"] as const) {
    it("M1: ordinary retirement protects " + failure, async t => {
      const root = await mkRoot();
      const o = makeOutbox(root);
      await o.init();
      await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
      await o.journalFinalize("r1", 2);
      const identity = o.finalizeRecordIdentity("r1", 2)!;
      const file = path.join(root, "r1", "terminal-2.json");
      const original = await fs.readFile(file);
      if (failure === "directory" || failure === "symlink") {
        await fs.unlink(file);
        if (failure === "directory") await fs.mkdir(file);
        else await fs.symlink(path.join(root, ".key"), file);
      }
      if (failure === "run symlink") {
        await fs.rename(path.join(root, "r1"), path.join(root, "moved"));
        await fs.symlink(path.join(root, "moved"), path.join(root, "r1"));
      }
      if (failure === "noncanonical run") t.mock.method(o as unknown as { realpath: (file: string) => Promise<string> }, "realpath", async () => root);
      if (failure === "malformed") await fs.writeFile(file, "{");
      if (failure === "oversized") await fs.writeFile(file, " ".repeat(2 << 20));
      if (failure === "key unavailable") t.mock.property(o as unknown as { key: Buffer | undefined }, "key", undefined);
      if (failure === "selected filename") {
        const state = Reflect.get(o, "runs") as Map<string, { terminals: Map<number, { fileName: string }> }>;
        t.mock.property(state.get("r1")!.terminals.get(2)!, "fileName", "../terminal-2.json");
      }
      if (failure === "MAC") {
        const changed = JSON.parse(original.toString());
        changed.body = { status: "failed" };
        await fs.writeFile(file, JSON.stringify(changed));
      }
      if (failure === "EACCES") {
        const open = fs.open.bind(fs);
        t.mock.method(fs, "open", async (...args: Parameters<typeof open>) => {
          if (String(args[0]) === file) throw Object.assign(new Error("read denied"), { code: "EACCES" });
          return open(...args);
        });
      }
      const unlink = fs.unlink.bind(fs);
      let attempts = 0;
      t.mock.method(fs, "unlink", async (selected: Parameters<typeof unlink>[0]) => {
        if (String(selected) !== file) return unlink(selected);
        attempts++;
        throw Object.assign(new Error("unlink denied"), { code: "EIO" });
      });
      assert.equal(await o.retireTerminal("r1", 2), false);
      assert.equal(attempts, failure === "EIO" ? 1 : 0);
      assert.equal(o.hasPendingTerminal("r1", 2), failure !== "MAC");
      assert.equal(o.finalizeRecordIdentity("r1", 2), identity);
      assert.equal(await o.hasPhysicalTerminalProtection("r1"), true);
      assert.ok(await fs.lstat(file));
      if (failure === "EIO" || failure === "EACCES" || failure === "key unavailable" || failure === "selected filename") {
        assert.deepEqual(await fs.readFile(file), original);
      }
    });
  }

  it("M1: invalid run IDs and generations never unlink or retire pending metadata", async t => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 2, "reviewing", 7, { status: "completed" });
    const pending = o.listPendingTerminals();
    const unlink = t.mock.method(fs, "unlink", async () => { throw new Error("unexpected unlink"); });
    assert.equal(await o.retireTerminal("../r1", 2), false);
    for (const generation of [-1, 1.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
      assert.equal(await o.retireTerminal("r1", generation), false);
    }
    assert.equal(unlink.mock.callCount(), 0);
    assert.deepEqual(o.listPendingTerminals(), pending);
  });

  it("T5. staleRetireTerminal unlinks the journal and increments the run's stale_retired counter, no server write", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 4, "implementing", 3, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));

    await o.staleRetireTerminal("r1", 4);
    assert.deepEqual(await terminalFileNames(path.join(root, "r1")), []);
    assert.equal(o.depthFor("r1")?.pendingTerminal, 0);
    assert.equal(o.depthFor("r1")?.staleRetired, 1, "the D11 stale-retired counter advanced by one");

    // The counter is durable (installManifest wrote a manifest for the terminal-only run).
    const b = makeOutbox(root);
    await b.init();
    assert.equal(b.depthFor("r1")?.staleRetired, 1, "stale_retired survives restart via the manifest");
  });

  it("T6. markTerminalBlocked sets blocked + a closed-vocab reason, surfaced on depth and after restart", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 8, "reviewing", 9, canonicalizeTerminalBody({ status: "completed" }, 1 << 20));

    const reason: TerminalBlockedReason = "completion_permit_mismatch";
    await o.markTerminalBlocked("r1", 8, reason);
    assert.equal(o.depthFor("r1")?.blockedReason, reason, "the blocked reason surfaces on the depth");
    const pending = o.listPendingTerminals();
    assert.equal(pending[0]?.blocked, true);
    assert.equal(pending[0]?.blocked_reason, reason);

    // The blocked state is durable and re-adopted at init.
    const b = makeOutbox(root);
    await b.init();
    assert.equal(b.depthFor("r1")?.blockedReason, reason, "blocked state survives restart");
    assert.equal(b.listPendingTerminals()[0]?.blocked, true);
  });

  // #5250 helpers: pause the next read of r1/terminal-8 inside inspection (the first realpath) and
  // report the heartbeat's pendingTerminal at that moment.
  const isTerm8 = (p: unknown): boolean => path.basename(String(p)).startsWith("terminal-8.json");
  async function pausedReadDepth(
    t: { mock: { method: (...a: never[]) => unknown } },
    o: Outbox,
  ): Promise<{ pending: number | undefined; read: Awaited<ReturnType<Outbox["readTerminalJournalForRetirement"]>> }> {
    const orig = (p: string): Promise<string> => fs.realpath(p);
    let entered!: () => void;
    const enteredP = new Promise<void>((r) => { entered = r; });
    let release!: () => void;
    const releaseP = new Promise<void>((r) => { release = r; });
    let first = true;
    (t.mock.method as unknown as (obj: object, name: string, impl: (p: string) => Promise<string>) => unknown)(
      o as unknown as object,
      "realpath",
      async (p: string) => {
        if (first) {
          first = false;
          entered();
          await releaseP;
        }
        return orig(p);
      },
    );
    const readP = o.readTerminalJournalForRetirement("r1", 8);
    // Bounded wait that never rejects: used to join the read after a failure without masking it.
    const settleWithin = async (p: Promise<unknown>, ms: number): Promise<void> => {
      let timer: NodeJS.Timeout | undefined;
      try {
        await Promise.race([p.then(() => undefined, () => undefined), new Promise<void>((r) => { timer = setTimeout(r, ms); })]);
      } finally {
        clearTimeout(timer);
      }
    };
    let pending: number | undefined;
    let failed = false;
    try {
      let timer: NodeJS.Timeout | undefined;
      const timeout = new Promise<never>((_, rej) => {
        timer = setTimeout(() => rej(new Error("realpath barrier was never entered within 2s")), 2000);
      });
      try {
        // A read that settles (or rejects) before reaching the barrier ends the wait at once:
        // its rejection propagates as the failure, and an early resolve is itself a failure.
        const outcome = await Promise.race([
          enteredP.then(() => "entered" as const),
          readP.then(() => "settled" as const),
          timeout,
        ]);
        if (outcome !== "entered") throw new Error("the read finished before reaching the realpath barrier");
      } finally {
        clearTimeout(timer);
      }
      pending = o.depthFor("r1")?.pendingTerminal;
    } catch (err) {
      failed = true;
      throw err;
    } finally {
      release();
      // On failure, join the read (bounded) so it cannot outlive the test, without masking the error.
      if (failed) await settleWithin(readP, 2000);
    }
    const read = await readP;
    return { pending, read };
  }

  it("T6e. #5250 a blocked journal counts once in the heartbeat during the next read", async (t) => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 8, "running", 9, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    const { pending, read } = await pausedReadDepth(t, o);
    assert.equal(pending, 1, "pendingTerminal during the paused read");
    assert.equal(read?.journal.blocked, true);
    assert.equal(read?.journal.blockedReason, "gap_unrecoverable", "the durable reason survives the rewrite");
    assert.equal(o.depthFor("r1")?.blockedReason, "gap_unrecoverable");
  });

  type MockT = { mock: { method: (...a: never[]) => unknown } };
  const mockFs = (t: MockT, name: "rename" | "open", impl: (...a: never[]) => unknown): void => {
    (t.mock.method as unknown as (o: object, n: string, i: unknown) => unknown)(fs, name, impl);
  };
  async function setup8(): Promise<{ root: string; o: Outbox; file: string }> {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    await o.journalTerminal("r1", 8, "running", 9, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    return { root, o, file: path.join(root, "r1", "terminal-8.json") };
  }
  /** One-shot rename mock for the terminal-8 temp->dst publication; `after` runs around the real rename. */
  function mockPublishRename(
    t: MockT,
    hook: (real: typeof fs.rename, src: string, dst: string) => Promise<void>,
  ): { count: () => number } {
    const real = fs.rename.bind(fs);
    let n = 0;
    let fired = false;
    mockFs(t, "rename", async (src: string, dst: string) => {
      if (path.basename(String(dst)) === "terminal-8.json" && String(src).endsWith(".tmp")) {
        n++;
        if (!fired) {
          fired = true;
          return hook(real, String(src), String(dst));
        }
      }
      return real(src, dst);
    });
    return { count: () => n };
  }
  const independentCopy = async (from: string, to: string): Promise<void> => {
    await fs.writeFile(to, await fs.readFile(from), { mode: 0o600 });
  };

  it("T6f. #5250 control: independent replacement after the block still counts twice", async (t) => {
    const { root, o, file } = await setup8();
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    const other = path.join(root, "r1", "independent.copy");
    await independentCopy(file, other);
    await fs.rename(other, file);
    const { pending, read } = await pausedReadDepth(t, o);
    assert.equal(pending, 2);
    assert.equal(read?.journal.blocked, true);
  });

  it("T6g. #5250 control: dst replaced after the real rename counts twice", async (t) => {
    const { root, o, file } = await setup8();
    mockPublishRename(t, async (real, src, dst) => {
      await real(src, dst);
      const other = path.join(root, "r1", "independent.copy");
      await independentCopy(file, other);
      await real(other, dst);
    });
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    const { pending } = await pausedReadDepth(t, o);
    assert.equal(pending, 2);
  });

  it("T6h. #5250 control: temp replaced by an independent inode before the rename counts twice", async (t) => {
    const { root, o } = await setup8();
    mockPublishRename(t, async (real, src, dst) => {
      const other = path.join(root, "r1", "independent.copy");
      await independentCopy(src, other);
      await real(other, src);
      await real(src, dst);
    });
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    const { pending } = await pausedReadDepth(t, o);
    assert.equal(pending, 2);
  });

  it("T6i. #5250 control: same inode, same length, different bytes counts twice", async (t) => {
    const { o, file } = await setup8();
    let before: bigint | undefined;
    let size: number | undefined;
    mockPublishRename(t, async (real, src, dst) => {
      await real(src, dst);
      const pre = await fs.stat(dst, { bigint: true });
      before = pre.ino;
      size = Number(pre.size);
      const fh = await fs.open(dst, "r+");
      try {
        const b = Buffer.alloc(1);
        await fh.read(b, 0, 1, 20);
        await fh.write(Buffer.from([b[0] === 0x7a ? 0x79 : 0x7a]), 0, 1, 20);
      } finally {
        await fh.close();
      }
      const st = await fs.stat(dst, { bigint: true });
      assert.equal(st.ino, before, "same inode after the in-place change");
      assert.equal(Number(st.size), size, "same length after the in-place change");
    });
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    assert.equal(Number((await fs.stat(file)).size), size);
    const { pending } = await pausedReadDepth(t, o);
    assert.equal(pending, 2);
  });

  it("T6j. #5250 fault: a verifier close rejection after publication does not fail the block", async (t) => {
    const { o } = await setup8();
    const realOpen = fs.open.bind(fs);
    let verifierCloseRejections = 0;
    mockFs(t, "open", async (p: unknown, flags: unknown, ...rest: unknown[]) => {
      const fh = await (realOpen as (...a: unknown[]) => Promise<Awaited<ReturnType<typeof fs.open>>>)(p, flags, ...rest);
      if (isTerm8(p) && String(p).endsWith(".tmp") && flags === (fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK)) {
        const close = fh.close.bind(fh);
        fh.close = async () => {
          await close();
          verifierCloseRejections += 1;
          throw new Error("verifier close failed");
        };
      }
      return fh;
    });
    const renames = mockPublishRename(t, async (real, src, dst) => real(src, dst));
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    assert.equal(verifierCloseRejections, 1, "the verifier close rejection was actually exercised");
    assert.equal(o.depthFor("r1")?.blockedReason, "gap_unrecoverable");
    assert.equal(renames.count(), 1);
    // The swallowed close does not discard the verified version: the next read counts once.
    const { pending, read } = await pausedReadDepth(t, o);
    assert.equal(pending, 1);
    assert.equal(read?.journal.blocked, true);
  });

  it("T6l. #5250 control: a change to the published inode between the verifier's stats caches nothing", async (t) => {
    const { o, file } = await setup8();
    const realOpen = fs.open.bind(fs);
    let tampered = 0;
    mockFs(t, "open", async (p: unknown, flags: unknown, ...rest: unknown[]) => {
      const fh = await (realOpen as (...a: unknown[]) => Promise<Awaited<ReturnType<typeof fs.open>>>)(p, flags, ...rest);
      if (isTerm8(p) && String(p).endsWith(".tmp") && flags === (fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK)) {
        const read = fh.read.bind(fh) as (...a: unknown[]) => Promise<{ bytesRead: number; buffer: Buffer }>;
        let done = false;
        (fh as unknown as { read: (...a: unknown[]) => Promise<unknown> }).read = async (...a: unknown[]) => {
          const r = await read(...a);
          if (!done) {
            // After the verifier's bytes are read (so they still match), change one byte of the
            // published inode in place and force a distinct mtime, so only the s1/s2 comparison
            // can notice the change regardless of the kernel's timestamp granularity.
            done = true;
            const w = await realOpen(file, "r+");
            try {
              const b = Buffer.alloc(1);
              await w.read(b, 0, 1, 20);
              await w.write(Buffer.from([b[0] === 0x7a ? 0x79 : 0x7a]), 0, 1, 20);
            } finally {
              await w.close();
            }
            await fs.utimes(file, new Date(1_000_000), new Date(1_000_000));
            tampered += 1;
          }
          return r;
        };
      }
      return fh;
    });
    await o.markTerminalBlocked("r1", 8, "gap_unrecoverable");
    assert.equal(tampered, 1, "the in-window change was actually applied");
    const { pending } = await pausedReadDepth(t, o);
    assert.equal(pending, 2);
  });

  it("T6k. #5250 fault: a writer close rejection before publication leaves the journal unblocked and no temp", async (t) => {
    const { root, o } = await setup8();
    const realOpen = fs.open.bind(fs);
    let verifierCloses = 0;
    mockFs(t, "open", async (p: unknown, flags: unknown, ...rest: unknown[]) => {
      const fh = await (realOpen as (...a: unknown[]) => Promise<Awaited<ReturnType<typeof fs.open>>>)(p, flags, ...rest);
      if (isTerm8(p) && String(p).endsWith(".tmp") && flags === (fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK)) {
        const close = fh.close.bind(fh);
        fh.close = async () => {
          verifierCloses += 1;
          await close();
        };
      }
      if (isTerm8(p) && String(p).endsWith(".tmp") && typeof flags === "number" && (flags & fsConstants.O_WRONLY)) {
        const close = fh.close.bind(fh);
        fh.close = async () => {
          await close();
          throw new Error("writer close failed");
        };
      }
      return fh;
    });
    const renames = mockPublishRename(t, async (real, src, dst) => real(src, dst));
    await assert.rejects(o.markTerminalBlocked("r1", 8, "gap_unrecoverable"), /writer close failed/);
    const names = await fs.readdir(path.join(root, "r1"));
    assert.deepEqual(names.filter((n) => n.endsWith(".tmp")), []);
    assert.equal(renames.count(), 0);
    assert.equal(verifierCloses, 1, "the pinned verifier is closed on the pre-publication error path");
    const journal = await o.readTerminalJournal("r1", 8);
    assert.ok(journal, "the pre-block journal still authenticates");
    assert.equal(journal.blocked, false);
  });

  it("T6c. issue #2950: run_not_owned and its body survive restart; an unknown raw blocked_reason stays blocked with no reason", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    const body = canonicalizeTerminalBody({ status: "failed", failure_reason: "boom" }, 1 << 20);
    await o.journalTerminal("r1", 8, "running", 9, body);
    await o.journalTerminal("r2", 8, "running", 9, body);
    await o.markTerminalBlocked("r1", 8, "run_not_owned");
    const before = await o.readTerminalJournal("r1", 8);

    // Forge a validly-sealed journal whose blocked_reason is outside the closed vocabulary.
    const file = path.join(root, "r2", "terminal-8.json");
    const rec = JSON.parse(await fs.readFile(file, "utf8")) as Record<string, unknown>;
    delete rec.mac;
    rec.blocked = true;
    rec.blocked_reason = "from_the_future";
    const canon = (v: unknown): string => {
      if (v === null || typeof v !== "object") return JSON.stringify(v) ?? "null";
      if (Array.isArray(v)) return `[${v.map(canon).join(",")}]`;
      const obj = v as Record<string, unknown>;
      return `{${Object.keys(obj).sort().filter((k) => obj[k] !== undefined).map((k) => `${JSON.stringify(k)}:${canon(obj[k])}`).join(",")}}`;
    };
    const key = await fs.readFile(path.join(root, ".key"));
    const mac = createHmac("sha256", key).update("uzi.outbox.terminal.v1").update(canon(rec)).digest("hex");
    await fs.writeFile(file, JSON.stringify({ ...rec, mac }));

    const b = makeOutbox(root);
    await b.init();
    const pending = new Map(b.listPendingTerminals().map((p) => [p.run_id, p]));
    assert.equal(pending.get("r1")?.blocked, true);
    assert.equal(pending.get("r1")?.blocked_reason, "run_not_owned");
    const after = await b.readTerminalJournal("r1", 8);
    assert.equal(after?.blockedReason, "run_not_owned");
    assert.deepEqual(after?.body, before?.body, "the outcome body survives intact");
    assert.equal(pending.get("r2")?.blocked, true, "an unknown reason still blocks");
    assert.equal(pending.get("r2")?.blocked_reason, undefined, "but carries no reason");
  });

  it("T6b. marking a terminal blocked releases the reserve on ENOSPC and persists across restart", async () => {
    const root = await mkRoot();
    const reservePath = path.join(root, ".reserve");
    let terminalFileWrites = 0;
    let retrySawReleasedReserve = false;
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "terminal" && path.basename(ctx.path).startsWith("terminal-8.json.")) {
        terminalFileWrites++;
        if (terminalFileWrites === 2) {
          assert.ok(existsSync(reservePath), "reserve is present when the blocked-state rewrite hits ENOSPC");
          const err = new Error("no space left on device") as NodeJS.ErrnoException;
          err.code = "ENOSPC";
          throw err;
        }
        if (terminalFileWrites === 3) {
          assert.ok(!existsSync(reservePath), "reserve is released before retrying the blocked-state rewrite");
          retrySawReleasedReserve = true;
        }
      }
      await write();
    };
    const o = makeOutbox(root, { rawWrite });
    await o.init();
    await o.journalTerminal("r1", 8, "reviewing", 9, canonicalizeTerminalBody({ status: "completed" }, 1 << 20));

    const reason: TerminalBlockedReason = "completion_permit_mismatch";
    await o.markTerminalBlocked("r1", 8, reason);

    assert.equal(retrySawReleasedReserve, true, "the blocked-state rewrite retried after releasing the reserve");
    assert.ok(existsSync(reservePath), "reserve replenishment was attempted after the retry");
    assert.equal(statSync(reservePath).size, OUTBOX_RANGE_RESERVE_BYTES, "the reserve was replenished to its configured size");
    assert.equal((await o.readTerminalJournal("r1", 8))?.blockedReason, reason, "the rewritten journal is blocked");

    const b = makeOutbox(root);
    await b.init();
    assert.equal(b.depthFor("r1")?.blockedReason, reason, "the reserve-backed blocked state survives restart");
    assert.equal(b.listPendingTerminals()[0]?.blocked, true);
  });

  it("T7. a pending terminal journal survives restart and blocks retention of an otherwise-empty run", async () => {
    const root = await mkRoot();
    const clock = 5_000_000;
    const a = makeOutbox(root, { retentionMs: 1000, now: () => clock });
    await a.init();
    await a.journalTerminal("r1", 1, "reviewing", 2, canonicalizeTerminalBody({ status: "completed" }, 1 << 20));

    // Restart: the journal is re-adopted from disk.
    const o = makeOutbox(root, { retentionMs: 1000, now: () => clock });
    await o.init();
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1, "the journal is re-adopted after restart");

    // Retention must NOT age off a run with a pending terminal, however old.
    await o.sweepRetention(clock + 10_000_000);
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1, "a pending terminal journal is never retention-removed");
    assert.ok(existsSync(path.join(root, "r1", "terminal-1.json")), "its journal file survives the sweep");

    // Once retired and aged, the empty run does age off.
    await o.retireTerminal("r1", 1);
    await o.sweepRetention(clock + 10_000_000);
    assert.equal(o.depthFor("r1"), undefined, "after the terminal retires, the empty run ages off");
  });

  it("T8. in-place upgrade from a Run A disk tree: key + message records readable, metadata defaults safely, .reserve GREW", async () => {
    const root = await mkRoot();
    // (a) Build a genuine Run A tree: default (64 KiB) reserve, an authenticated message-only
    // manifest, its .key, and a segment.
    const a = makeOutbox(root); // no reserveBytes → OUTBOX_RANGE_RESERVE_BYTES
    await a.init();
    await a.appendSegment("r1", 1, [textMsg(1, "hello"), textMsg(2, "world")]);
    assert.equal(statSync(path.join(root, ".reserve")).size, OUTBOX_RANGE_RESERVE_BYTES, "Run A reserve is 64 KiB");
    const keyBefore = await fs.readFile(path.join(root, ".key"));

    // (b) Re-open WITH terminal journaling enabled (a larger, terminal-derived reserve).
    const terminalReserve = 256 * 1024; // > 64 KiB; a modest stand-in for the ~5.25 MiB default
    const b = makeOutbox(root, { reserveBytes: terminalReserve });
    await b.init();

    // The worker-local key was not re-minted, and the message records stay readable.
    assert.ok(keyBefore.equals(await fs.readFile(path.join(root, ".key"))), ".key was not re-minted on upgrade");
    assert.equal(b.depthFor("r1")?.pendingMessages, 2, "the message records are still pending/readable");

    // Terminal/blocked metadata defaults safely on the pre-existing run.
    assert.equal(b.depthFor("r1")?.pendingTerminal, 0, "no terminal journal ⇒ pendingTerminal 0");
    assert.equal(b.depthFor("r1")?.blockedReason, undefined, "no blocked reason on a Run A tree");
    assert.equal(b.listPendingTerminals().length, 0);

    // The .reserve GREW to the configured terminal size.
    assert.equal(statSync(path.join(root, ".reserve")).size, terminalReserve, "the reserve grew to the terminal size");

    // And the messages actually replay under the upgraded store.
    const c = collector();
    const res = await b.drainRun("r1", c.send);
    assert.equal(res.retired, true);
    assert.deepEqual(
      c.flat().map((m) => (m.payload as { text: string }).text),
      ["hello", "world"],
      "the Run A messages replay intact after the in-place upgrade",
    );
  });

  it("T9. deriveTerminalReserveBytes is reserveTerminals * (terminalMaxBytes + one range-record slack)", async () => {
    // The reserve-size formula, from ONE source. At the defaults (4 × 1.25 MiB + 4 × 64 KiB) ≈ 5.25 MiB.
    const terminalMax = Math.round(1.25 * 1024 * 1024);
    assert.equal(
      deriveTerminalReserveBytes(4, terminalMax),
      4 * (terminalMax + OUTBOX_RANGE_RESERVE_BYTES),
    );
    assert.ok(
      deriveTerminalReserveBytes(4, terminalMax) > 5 * 1024 * 1024 &&
        deriveTerminalReserveBytes(4, terminalMax) < 5.5 * 1024 * 1024,
      "about 5.2 MiB at the defaults",
    );
  });

  it("T10. mkdir-ENOSPC fold-in: a terminal write-ahead on a full volume with an ABSENT run dir degrades to reserve_exhausted, NEVER throws", async () => {
    // The M3a review gap: the run-dir mkdir used to sit BEFORE the ENOSPC→reserve_exhausted handling,
    // so a full volume with no prior spill for the run THREW at the mkdir instead of degrading. The
    // fix routes the mkdir through the same reserve/ENOSPC seam as the record write. Here the seam
    // fails the mkdir (the run-dir path, never a .tmp) on EVERY attempt — even after the reserve is
    // released — so the store cannot even create the dir and must SIGNAL the caller, not throw.
    const root = await mkRoot();
    const runDir = path.join(root, "r1");
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "terminal" && ctx.path === runDir) {
        const err = new Error("no space left on device") as NodeJS.ErrnoException;
        err.code = "ENOSPC";
        throw err; // the mkdir step, always full
      }
      await write();
    };
    const { logger, lines } = recordingLogger();
    const o = makeOutbox(root, { rawWrite, log: logger });
    await o.init();
    assert.ok(!existsSync(runDir), "the run dir is absent before the write-ahead (no prior spill)");

    const body = canonicalizeTerminalBody({ status: "failed", failure_reason: "boom" }, 1 << 20);
    let threw = false;
    let res: Awaited<ReturnType<typeof o.journalTerminal>> | undefined;
    try {
      res = await o.journalTerminal("r1", 1, "reviewing", 5, body);
    } catch {
      threw = true;
    }
    assert.equal(threw, false, "journalTerminal must NOT throw when the mkdir hits ENOSPC");
    assert.deepEqual(res, { journaled: false, reason: "reserve_exhausted" }, "it degrades to reserve_exhausted");
    assert.equal(o.depthFor("r1"), undefined, "nothing is tracked pending");
    assert.ok(
      (lines as Array<{ level: string; msg: string }>).some(
        (l) => l.level === "error" && l.msg.includes("reserve exhausted"),
      ),
      "the unjournaled fallback is logged as an error (never a silent drop)",
    );
  });

  it("T11. mkdir-ENOSPC fold-in: releasing the reserve ADMITS the run-dir mkdir, so the journal still installs", async () => {
    // The complementary case: the mkdir hits ENOSPC ONCE (reserve present), the reserve release frees
    // the space, and the retry succeeds — so a full volume with headroom in the reserve still journals
    // the outcome durably rather than degrading.
    const root = await mkRoot();
    const runDir = path.join(root, "r1");
    let mkdirCalls = 0;
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (ctx.kind === "terminal" && ctx.path === runDir) {
        mkdirCalls++;
        if (mkdirCalls === 1) {
          const err = new Error("no space left on device") as NodeJS.ErrnoException;
          err.code = "ENOSPC";
          throw err; // first mkdir attempt: full
        }
      }
      await write(); // the retry (and the temp write) proceed
    };
    const o = makeOutbox(root, { rawWrite });
    await o.init();

    const body = canonicalizeTerminalBody({ status: "completed", branch: "b" }, 1 << 20);
    const res = await o.journalTerminal("r1", 2, "reviewing", 9, body);
    assert.deepEqual(res, { journaled: true, adopted: false }, "the reserve release admitted the mkdir; the journal installed");
    assert.ok(mkdirCalls >= 2, "the mkdir was retried after the reserve release");
    assert.deepEqual(await terminalFileNames(runDir), ["terminal-2.json"]);
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1);
  });

  it("T12. readTerminalJournal returns the durable canonical body + fence + phase, and undefined once retired / for an unknown gen", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    const body = canonicalizeTerminalBody({ status: "completed", branch: "agent/issue-9", report_md: "done" }, 1 << 20);
    await o.journalTerminal("r1", 3, "reviewing", 42, body);

    const j = await o.readTerminalJournal("r1", 3);
    assert.deepEqual(j?.body, body, "the canonical body is returned byte-for-byte for the send path");
    assert.equal(j?.messagesThroughSeq, 42, "the fence is the journalled durable tail");
    assert.equal(j?.phase, "reviewing");
    assert.equal(j?.blocked, false);

    assert.equal(await o.readTerminalJournal("r1", 999), undefined, "an unknown generation reads undefined");
    await o.retireTerminal("r1", 3);
    assert.equal(await o.readTerminalJournal("r1", 3), undefined, "a retired journal reads undefined");
  });
});

describe("Outbox terminal-resolve hold (#1539)", () => {
  it("H1. hold / isTerminalResolveHeld / release track one (runId, gen) pair independently", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();

    assert.equal(o.isTerminalResolveHeld("r1", 5), false, "unheld by default");
    o.holdTerminalResolve("r1", 5);
    assert.equal(o.isTerminalResolveHeld("r1", 5), true, "held after holdTerminalResolve");
    // The key is (runId, gen): a different gen / run is unaffected.
    assert.equal(o.isTerminalResolveHeld("r1", 6), false, "a different generation is not held");
    assert.equal(o.isTerminalResolveHeld("r2", 5), false, "a different run is not held");

    const res = o.releaseTerminalResolve("r1", 5);
    assert.deepEqual(res, { skipped: false }, "release with no recorded skip reports skipped:false");
    assert.equal(o.isTerminalResolveHeld("r1", 5), false, "no longer held after release");
  });

  it("H2. a recorded skip is reported by the NEXT release, once, and does not leak to a later cycle", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();

    o.holdTerminalResolve("r1", 5);
    o.noteHeldSkip("r1", 5); // the drainer skipped a held resolve
    const first = o.releaseTerminalResolve("r1", 5);
    assert.deepEqual(first, { skipped: true }, "the release reports the recorded skip");

    // A second hold/release cycle sees no leftover skip.
    o.holdTerminalResolve("r1", 5);
    const second = o.releaseTerminalResolve("r1", 5);
    assert.deepEqual(second, { skipped: false }, "the skip flag was consumed by the first release");
  });

  it("H3. a noteHeldSkip with no matching hold is a no-op the release still surfaces once", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    // A skip recorded without a prior hold (the release still consumes it exactly once).
    o.noteHeldSkip("r9", 2);
    assert.equal(o.isTerminalResolveHeld("r9", 2), false, "recording a skip does not imply a hold");
    assert.deepEqual(o.releaseTerminalResolve("r9", 2), { skipped: true }, "the release surfaces the recorded skip");
    assert.deepEqual(o.releaseTerminalResolve("r9", 2), { skipped: false }, "and only once");
  });
});

describe("canonicalizeTerminalBody (PRD #1391 Run B / M3, D-A1)", () => {
  it("C1. a max-shape terminal under the cap is byte-identical between two invocations (first-send vs journal)", async () => {
    // Every required field present, plus optionals sized well under a generous cap. The canonicaliser
    // is pure, so first-send and journal serialise byte-for-byte identically.
    const body: Record<string, unknown> = {
      status: "completed",
      claim_generation: 7,
      messages_through_seq: 128,
      branch: "agent/issue-1393",
      head: "0".repeat(40),
      mr_iid: 4321,
      mr_web_url: "https://forge.test/org/repo/-/merge_requests/4321",
      fail_origin: "agent_failure",
      report_md: "All three milestones landed.",
      session_id: "sess-abc-123",
      failure_reason: "n/a",
      preserved_patch: "diff --git a/x b/x\n+line\n",
      proposal: { title: "A follow-up", body: "Body text." },
      milestones_completed: ["m1", "m2", "m3"],
      milestones_in_progress: [],
    };
    const cap = 1 << 20; // 1 MiB — nothing is over cap here
    const first = canonicalizeTerminalBody(body, cap);
    const journal = canonicalizeTerminalBody(body, cap);
    assert.strictEqual(JSON.stringify(first), JSON.stringify(journal), "two invocations serialise byte-identically");
    assert.deepEqual(first, journal);

    // Every required field is present and byte-identical to the input (never touched).
    for (const k of ["status", "claim_generation", "messages_through_seq", "branch", "head", "mr_iid", "mr_web_url", "fail_origin"]) {
      assert.deepEqual(first[k], body[k], `required field ${k} is preserved verbatim`);
    }
    // Under-cap optionals survive too.
    assert.equal(first.report_md, body.report_md);
    assert.deepEqual(first.proposal, body.proposal);
    assert.deepEqual(first.milestones_completed, body.milestones_completed);
  });

  it("C2. the proposal is dropped WHOLE (not cut) when over cap; required fields are never dropped", async () => {
    const cap = 256; // tiny, so the large proposal is over cap
    const bigProposalBody = "P".repeat(4000);
    const body: Record<string, unknown> = {
      status: "completed",
      claim_generation: 2,
      branch: "agent/issue-1",
      head: "a".repeat(40),
      mr_iid: 1,
      fail_origin: "agent_failure",
      proposal: { title: "big", body: bigProposalBody },
    };
    const out = canonicalizeTerminalBody(body, cap);

    // Proposal is gone ENTIRELY — not a truncated fragment.
    assert.equal("proposal" in out, false, "the over-cap proposal is dropped whole");
    assert.ok(!JSON.stringify(out).includes("PPPP"), "no fragment of the proposal body survived (never byte-cut)");

    // Required fields survive at the tiny cap.
    for (const k of ["status", "claim_generation", "branch", "head", "mr_iid", "fail_origin"]) {
      assert.deepEqual(out[k], body[k], `required field ${k} is never dropped, even under a tiny cap`);
    }
  });

  it("C3. a secret straddling the preserved_patch cap is wholly kept or wholly cut, never split into a prefix", async () => {
    // Assemble a provider-token-shaped value from fragments joined at runtime, so no complete
    // token-shaped literal appears in tracked source (source-hygiene gate).
    const secret = ["glpat-", "AABBCCDDEEFFGG001122"].join("");
    // Whole diff lines. The secret's line sits AFTER the byte budget, so line-aligned truncation
    // must drop it entirely rather than keep a mid-secret prefix.
    const keptLines = ("+" + "K".repeat(40) + " KEEPLINE\n").repeat(60); // ~3.1 KiB of whole lines
    const secretLine = "+ token=" + secret + " trailing\n";
    const tailLines = ("+" + "T".repeat(40) + " TAILLINE\n").repeat(60);
    const patch = keptLines + secretLine + tailLines;

    // A cap that lands inside the secret line: a NAIVE byte cut would split the secret.
    const secretStart = keptLines.length + "+ token=".length;
    const cap = secretStart + 8; // mid-secret
    const naive = patch.slice(0, cap);
    assert.ok(naive.includes("glpat-") && !naive.includes(secret), "a naive byte cut WOULD split the secret");

    const out = canonicalizeTerminalBody({ status: "completed", preserved_patch: patch }, cap);
    const canon = out.preserved_patch as string;

    assert.ok(!canon.includes("glpat-"), "no fragment of the straddling secret survives the line-aligned truncation");
    assert.ok(!canon.includes(secret), "and the full secret is not present either (its line was wholly cut)");
    assert.ok(canon.includes("KEEPLINE"), "earlier whole lines are preserved");
    assert.ok(canon.includes("truncated"), "a visible truncation marker is present");
    assert.ok(Buffer.byteLength(JSON.stringify(canon), "utf8") <= cap, "the truncated field fits the cap");
    // Byte-identical between invocations (pure).
    assert.strictEqual(canon, canonicalizeTerminalBody({ status: "completed", preserved_patch: patch }, cap).preserved_patch);
  });

  it("C4. an over-cap optional string is dropped whole; an over-cap milestone entry is dropped per-entry", async () => {
    const cap = 128;
    const body: Record<string, unknown> = {
      status: "failed",
      claim_generation: 1,
      failure_reason: "F".repeat(4000), // over cap → dropped whole (never cut a credential)
      report_md: "short", // under cap → kept
      milestones_completed: ["ok", "X".repeat(4000), "also-ok"], // the huge entry is dropped
    };
    const out = canonicalizeTerminalBody(body, cap);
    assert.equal("failure_reason" in out, false, "the over-cap optional string is dropped whole");
    assert.equal(out.report_md, "short", "an under-cap optional string survives");
    assert.deepEqual(out.milestones_completed, ["ok", "also-ok"], "only the over-cap milestone entry is dropped");
    assert.equal(out.status, "failed", "the required status is untouched");
  });
});

describe("Outbox unjournaled terminal selection and retireFinalize eligibility (issue #5162)", () => {
  const OPT = { selectUnjournaled: true } as const;
  const completedBody = (text = "x") => canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: text }, 1 << 20);
  const failedBody = () => canonicalizeTerminalBody({ status: "failed", failure_reason: "boom" }, 1 << 20);
  const enospc = () => Object.assign(new Error("no space left on device"), { code: "ENOSPC" });
  const policyBody = (generation: number): PolicyHoldRequest => ({
    outcome_id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", source_generation: generation, claim_generation: generation,
    detail: "refused", cause: "refused", continuation_mode: "same_conversation", published: false,
    correlation_id: "pr-" + "a".repeat(32) + "-1", session_id: "session", tag: "cyberPolicy", phase: "implementation",
  });
  const tempOf = (generation: number, ctx: { path: string; kind: string }) =>
    ctx.kind === "terminal" && path.basename(ctx.path).startsWith(`terminal-${generation}.json.`) && ctx.path.endsWith(".tmp");

  /** A rawWrite seam that parks the install of one terminal generation at its temp write, holding that run's lock. */
  function lockHolder(generation: number, also?: RawWriteSeam) {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let reached!: () => void;
    const paused = new Promise<void>((resolve) => { reached = resolve; });
    const rawWrite: RawWriteSeam = async (write, ctx) => {
      if (tempOf(generation, ctx)) { await write(); reached(); await gate; return; }
      if (also) return also(write, ctx);
      await write();
    };
    return { rawWrite, paused, release };
  }

  /** Narrow a result to the opted-in `reserve_exhausted` shape and return its token. */
  function tokenOf(res: Awaited<ReturnType<Outbox["journalTerminal"]>>): symbol {
    assert.equal(res.journaled, false);
    assert.equal(res.reason, "reserve_exhausted");
    assert.ok("selection" in res && typeof res.selection === "symbol", "an opted-in exhausted result carries its selection token");
    return res.selection;
  }

  it("retireFinalize evaluates eligible under the run lock, right before the unlink", async () => {
    const root = await mkRoot();
    const holder = lockHolder(9);
    const o = makeOutbox(root, { rawWrite: holder.rawWrite });
    await o.init();
    await o.journalFinalize("r1", 1);
    const installing = o.journalTerminal("r1", 9, "reviewing", 0, completedBody());
    await holder.paused;

    let eligible = true;
    let consulted = 0;
    const retiring = o.retireFinalize("r1", 1, () => { consulted++; return eligible; });
    await new Promise<void>((resolve) => setImmediate(resolve));
    assert.equal(consulted, 0, "queued behind the lock holder: nothing is evaluated before the lock is owned");
    eligible = false; // flips while the call waits for the lock
    holder.release();
    assert.equal(await retiring, false, "an eligibility that flipped while waiting keeps the record");
    await installing;
    assert.equal(consulted, 1);
    assert.equal(existsSync(path.join(root, "r1", "finalize-1.json")), true, "the finalize file was not unlinked");
    assert.notEqual(o.finalizeRecordIdentity("r1", 1), undefined, "and it is still pending");

    assert.equal(await o.retireFinalize("r1", 1, () => false), false, "a false eligible keeps the record");
    assert.equal(existsSync(path.join(root, "r1", "finalize-1.json")), true);
    assert.equal(await o.retireFinalize("r1", 1, () => true), true, "control: an eligible record is retired");
    assert.equal(existsSync(path.join(root, "r1", "finalize-1.json")), false);
    assert.equal(o.finalizeRecordIdentity("r1", 1), undefined);
  });

  it("retireFinalize without eligible behaves as before, and never consults it for a record that is not pending", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    let consulted = 0;
    assert.equal(await o.retireFinalize("r1", 1, () => { consulted++; return true; }), false, "absent record");
    assert.equal(consulted, 0, "eligible is not evaluated when there is nothing to retire");
    await o.journalFinalize("r1", 1);
    assert.equal(await o.retireFinalize("r1", 1), true);
    assert.equal(existsSync(path.join(root, "r1", "finalize-1.json")), false);
  });

  it("the selection is recorded under the run lock: a queued install and a queued policy hold both defer, and nothing is written", async () => {
    // Baseline: how many generation-1 temp writes the exhausting install makes on its own (the first attempt and
    // the retry after the reserve release), so a competitor that reached the disk shows up as extra attempts.
    let baseline = 0;
    {
      const alone = makeOutbox(await mkRoot(), { rawWrite: async (write, ctx) => {
        if (tempOf(1, ctx)) { baseline++; throw enospc(); }
        await write();
      } });
      await alone.init();
      tokenOf(await alone.journalTerminal("r1", 1, "reviewing", 3, completedBody("A"), "terminal", OPT));
    }
    assert.ok(baseline >= 1);

    const root = await mkRoot();
    let failing = true;
    const writes: string[] = [];
    let temps = 0;
    const holder = lockHolder(9, async (write, ctx) => {
      writes.push(`${ctx.kind}:${path.basename(ctx.path)}`);
      if (tempOf(1, ctx)) temps++;
      if (failing && tempOf(1, ctx)) throw enospc();
      await write();
    });
    const o = makeOutbox(root, { rawWrite: holder.rawWrite });
    await o.init();
    const installing = o.journalTerminal("r1", 9, "reviewing", 0, completedBody("holder"));
    await holder.paused;

    // All four are queued behind the holder, in this order.
    const a = o.journalTerminal("r1", 1, "reviewing", 3, completedBody("A"), "terminal", OPT);
    const b = o.journalTerminal("r1", 1, "reviewing", 4, failedBody());
    const bOpted = o.journalTerminal("r1", 1, "reviewing", 4, failedBody(), "terminal", OPT);
    const hold = o.journalPolicyHold("r1", policyBody(1));
    holder.release();
    assert.deepEqual(await installing, { journaled: true, adopted: false });
    const token = tokenOf(await a);
    assert.deepEqual(await b, { journaled: false, reason: "unjournaled_selection" });
    assert.deepEqual(await bOpted, { journaled: false, reason: "unjournaled_selection" }, "an opted-in competitor defers too");
    assert.deepEqual(await hold, { journaled: false, reason: "winner_unavailable" }, "a policy hold sees the existing deferral");
    assert.equal(o.hasUnjournaledSelection("r1", 1), true);
    assert.equal(temps, baseline, "no competitor reached the disk: only the exhausting install attempted a generation-1 write");
    assert.deepEqual(await terminalFileNames(path.join(root, "r1")), ["terminal-9.json"]);
    assert.equal(o.hasPendingTerminal("r1", 1), false);
    assert.equal(o.depthFor("r1")?.pendingTerminal, 1, "no policy metadata was retained for the deferred hold");

    // The deferral is the selection, not the failure: with the volume healthy again it still holds.
    failing = false;
    writes.length = 0;
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 4, failedBody()), { journaled: false, reason: "unjournaled_selection" });
    assert.deepEqual(writes, [], "a deferred install does not touch the disk");

    // A foreign token, and the right token for another run or generation, release nothing.
    o.releaseUnjournaledSelection("r1", 1, Symbol("foreign"));
    o.releaseUnjournaledSelection("r1", 2, token);
    o.releaseUnjournaledSelection("r2", 1, token);
    assert.equal(o.hasUnjournaledSelection("r1", 1), true);
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 4, failedBody()), { journaled: false, reason: "unjournaled_selection" });

    // Another generation of the same run and the same generation of another run are unaffected.
    assert.deepEqual(await o.journalTerminal("r1", 2, "reviewing", 0, completedBody("gen2")), { journaled: true, adopted: false });
    assert.deepEqual(await o.journalTerminal("r2", 1, "reviewing", 0, completedBody("r2")), { journaled: true, adopted: false });
    assert.equal(o.hasUnjournaledSelection("r2", 1), false);

    // The right token releases it, idempotently, and a later install journals.
    o.releaseUnjournaledSelection("r1", 1, token);
    o.releaseUnjournaledSelection("r1", 1, token);
    assert.equal(o.hasUnjournaledSelection("r1", 1), false);
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 4, failedBody()), { journaled: true, adopted: false });
    const raw = JSON.parse(await fs.readFile(path.join(root, "r1", "terminal-1.json"), "utf8")) as { body: { status: string } };
    assert.equal(raw.body.status, "failed");
  });

  it("a released token cannot release a later selection for the same run and generation", async () => {
    const root = await mkRoot();
    const rawWrite: RawWriteSeam = async (write, ctx) => { if (ctx.kind === "terminal") throw enospc(); await write(); };
    const o = makeOutbox(root, { rawWrite });
    await o.init();
    const first = tokenOf(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody(), "terminal", OPT));
    o.releaseUnjournaledSelection("r1", 1, first);
    assert.equal(o.hasUnjournaledSelection("r1", 1), false);
    const second = tokenOf(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody(), "terminal", OPT));
    assert.notEqual(second, first);
    o.releaseUnjournaledSelection("r1", 1, first);
    assert.equal(o.hasUnjournaledSelection("r1", 1), true, "the stale token changes nothing");
    o.releaseUnjournaledSelection("r1", 1, second);
    assert.equal(o.hasUnjournaledSelection("r1", 1), false);
  });

  it("an existing journal winner is still adopted and records no selection, opted in or not", async () => {
    const root = await mkRoot();
    const o = makeOutbox(root);
    await o.init();
    assert.deepEqual(await o.journalTerminal("r1", 5, "implementing", 10, completedBody("FIRST")), { journaled: true, adopted: false });
    assert.deepEqual(await o.journalTerminal("r1", 5, "reviewing", 12, failedBody(), "terminal", OPT), { journaled: true, adopted: true });
    assert.deepEqual(await o.journalTerminal("r1", 5, "reviewing", 12, failedBody()), { journaled: true, adopted: true });
    assert.equal(o.hasUnjournaledSelection("r1", 5), false);
    const raw = JSON.parse(await fs.readFile(path.join(root, "r1", "terminal-5.json"), "utf8")) as { body: { report_md: string } };
    assert.equal(raw.body.report_md, "FIRST");
  });

  it("a caller that did not opt in records nothing: the result is the bare refusal and the next install is not deferred", async () => {
    const root = await mkRoot();
    let failing = true;
    const rawWrite: RawWriteSeam = async (write, ctx) => { if (failing && ctx.kind === "terminal") throw enospc(); await write(); };
    const o = makeOutbox(root, { rawWrite });
    await o.init();
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody()), { journaled: false, reason: "reserve_exhausted" });
    assert.equal(o.hasUnjournaledSelection("r1", 1), false);
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, failedBody()), { journaled: false, reason: "reserve_exhausted" },
      "a second unopted install is attempted again, not deferred");
    failing = false;
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, failedBody()), { journaled: true, adopted: false });
  });

  it("an opted-in policy hold that exhausts the reserve records nothing: only a terminal outcome is selected", async () => {
    const root = await mkRoot();
    const rawWrite: RawWriteSeam = async (write, ctx) => { if (ctx.kind === "terminal") throw enospc(); await write(); };
    const o = makeOutbox(root, { rawWrite });
    await o.init();
    const res = await o.journalTerminal("r1", 1, "implementation", 0, policyBody(1) as unknown as Record<string, unknown>, "policy_hold", OPT);
    assert.deepEqual(res, { journaled: false, reason: "reserve_exhausted" });
    assert.equal(o.hasUnjournaledSelection("r1", 1), false);
  });

  // Every `reserve_exhausted` path a terminal install can take returns the token for an opted-in caller, and from that
  // moment a competing install defers until the token is released.
  const ROWS: Array<{
    name: string;
    run?: string;
    generation?: number;
    build?: (root: string) => Outbox | Promise<Outbox>;
    after?: (o: Outbox, root: string) => Promise<void>;
    install?: () => Record<string, unknown>;
  }> = [
    { name: "an invalid run id", run: "a/b" },
    { name: "a negative generation", generation: -1 },
    { name: "a fractional generation", generation: 1.5 },
    { name: "ENOSPC on the temp write", build: (root) => makeOutbox(root, {
      rawWrite: async (write, ctx) => { if (tempOf(1, ctx)) throw enospc(); await write(); } }) },
    { name: "ENOSPC on the run directory mkdir", build: (root) => makeOutbox(root, {
      rawWrite: async (write, ctx) => { if (ctx.kind === "terminal" && ctx.path === path.join(root, "r1")) throw enospc(); await write(); } }) },
    { name: "a record over the terminal read cap", install: () => completedBody("y".repeat(OUTBOX_RANGE_RESERVE_BYTES + 4096)),
      build: (root) => new Outbox({ root, log: nullLogger(), runMaxBytes: DEFAULTS.runMaxBytes, maxBytes: DEFAULTS.maxBytes,
        retentionMs: DEFAULTS.retentionMs, terminalMaxBytes: 1 }) },
    { name: "a run directory that became a symlink under a tracked first writer", after: async (o, root) => {
      assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody("first")), { journaled: true, adopted: false });
      await fs.rename(path.join(root, "r1"), path.join(root, "elsewhere"));
      await fs.symlink(path.join(root, "elsewhere"), path.join(root, "r1"));
    } },
    { name: "a disabled store", build: async (root) => {
      await fs.writeFile(root, "not a directory");
      return makeOutbox(root);
    } },
    { name: "a first writer whose file fails its MAC", after: async (o, root) => {
      assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody("first")), { journaled: true, adopted: false });
      await tamperMac(path.join(root, "r1", "terminal-1.json"));
    } },
    { name: "a first writer whose file is malformed", after: async (o, root) => {
      assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody("first")), { journaled: true, adopted: false });
      await fs.writeFile(path.join(root, "r1", "terminal-1.json"), "not json");
    } },
    // The generation is absent at the opening arbitration read, so only the no-replace install can find the winner: a
    // first writer's file lands after this install's temp write, the link adopts it, and that file cannot be read back.
    { name: "an adopted first writer whose file is unreadable after the install", build: (root) => makeOutbox(root, {
      rawWrite: async (write, ctx) => {
        await write();
        if (tempOf(1, ctx)) await fs.writeFile(path.join(root, "r1", "terminal-1.json"), "not json");
      } }) },
  ];
  for (const row of ROWS) {
    it(`reserve_exhausted from ${row.name} returns the token and defers a competitor until it is released`, async () => {
      const root = await mkRoot();
      const o = await (row.build ?? makeOutbox)(root);
      await o.init();
      await row.after?.(o, root);
      const run = row.run ?? "r1";
      const generation = row.generation ?? 1;
      const token = tokenOf(await o.journalTerminal(run, generation, "reviewing", 0, row.install?.() ?? completedBody("mine"), "terminal", OPT));
      assert.equal(o.hasUnjournaledSelection(run, generation), true);
      assert.deepEqual(await o.journalTerminal(run, generation, "reviewing", 0, failedBody()), { journaled: false, reason: "unjournaled_selection" });
      o.releaseUnjournaledSelection(run, generation, token);
      assert.equal(o.hasUnjournaledSelection(run, generation), false);
      const again = await o.journalTerminal(run, generation, "reviewing", 0, failedBody());
      assert.ok(again.journaled || again.reason !== "unjournaled_selection", "released: the next install is attempted, not deferred");
    });
  }

  // Finalize-record retention while a selection is held (issue #5162 review: item 4).
  const finalizeFile = (root: string) => path.join(root, "r1", "finalize-1.json");
  /** A finalize record for r1 gen 1 plus a held selection for the same generation (the temp write is out of space). */
  async function heldWithFinalize(): Promise<{ root: string; o: Outbox; token: symbol }> {
    const root = await mkRoot();
    const o = makeOutbox(root, { rawWrite: async (write, ctx) => { if (tempOf(1, ctx)) throw enospc(); await write(); } });
    await o.init();
    await o.journalFinalize("r1", 1);
    const token = tokenOf(await o.journalTerminal("r1", 1, "reviewing", 0, completedBody("mine"), "terminal", OPT));
    assert.equal(o.hasUnjournaledSelection("r1", 1), true);
    return { root, o, token };
  }

  it("retireFinalize keeps the record while a selection is held, unless the holder's own token or a settled observation is passed; neither releases it", async () => {
    const { root, o, token } = await heldWithFinalize();
    assert.equal(await o.retireFinalize("r1", 1), false, "a held selection retains the finalize record");
    assert.equal(await o.retireFinalize("r1", 1, () => true), false);
    assert.equal(await o.retireFinalize("r1", 1, () => true, { holderSelection: Symbol("foreign") }), false, "a foreign token is no holder");
    assert.equal(await o.retireFinalize("r1", 1, () => true, { selectionSettled: () => false }), false);
    assert.equal(existsSync(finalizeFile(root)), true);
    assert.notEqual(o.finalizeRecordIdentity("r1", 1), undefined);

    assert.equal(await o.retireFinalize("r1", 1, () => true, { holderSelection: token }), true, "the holder's token retires it");
    assert.equal(existsSync(finalizeFile(root)), false);
    assert.equal(o.hasUnjournaledSelection("r1", 1), true, "the holder exception does not release the selection");
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, failedBody()), { journaled: false, reason: "unjournaled_selection" },
      "a competing install still defers after the retirement");
  });

  it("retireFinalize with a settled observation retires the record and leaves the selection held", async () => {
    const { root, o } = await heldWithFinalize();
    assert.equal(await o.retireFinalize("r1", 1, () => true, { selectionSettled: () => true }), true);
    assert.equal(existsSync(finalizeFile(root)), false);
    assert.equal(o.hasUnjournaledSelection("r1", 1), true);
    assert.deepEqual(await o.journalTerminal("r1", 1, "reviewing", 0, failedBody()), { journaled: false, reason: "unjournaled_selection" });
  });

  for (const reauthenticate of [false, true]) {
    it(`retireFinalizeIfEligible (reauthenticate=${reauthenticate}) keeps the record under a held selection and retires on a settled observation`, async () => {
      const { root, o } = await heldWithFinalize();
      const identity = o.finalizeRecordIdentity("r1", 1)!;
      const signal = new AbortController().signal;
      assert.equal(await o.retireFinalizeIfEligible("r1", 1, () => true, signal, identity, reauthenticate), false);
      assert.equal(await o.retireFinalizeIfEligible("r1", 1, () => true, signal, identity, reauthenticate, undefined,
        { selectionSettled: () => false }), false);
      assert.equal(existsSync(finalizeFile(root)), true);
      assert.equal(await o.retireFinalizeIfEligible("r1", 1, () => true, signal, identity, reauthenticate, undefined,
        { selectionSettled: () => true }), true);
      assert.equal(existsSync(finalizeFile(root)), false);
      assert.equal(o.hasUnjournaledSelection("r1", 1), true, "the settled exception does not release the selection");
    });
  }

  it("a selection recorded after the caller queued is refused at the unlink (the check is the last one under the lock)", async () => {
    const root = await mkRoot();
    const holder = lockHolder(9, async (write, ctx) => { if (tempOf(1, ctx)) throw enospc(); await write(); });
    const o = makeOutbox(root, { rawWrite: holder.rawWrite });
    await o.init();
    await o.journalFinalize("r1", 1);
    const identity = o.finalizeRecordIdentity("r1", 1)!;
    const installing = o.journalTerminal("r1", 9, "reviewing", 0, completedBody("holder"));
    await holder.paused;
    // Queue order behind the holder: the selecting install first, then the retirement that was decided before it.
    const selecting = o.journalTerminal("r1", 1, "reviewing", 0, completedBody("mine"), "terminal", OPT);
    const retiring = o.retireFinalizeIfEligible("r1", 1, () => true, new AbortController().signal, identity);
    assert.equal(o.hasUnjournaledSelection("r1", 1), false, "no selection yet when the retirement was requested");
    holder.release();
    await installing;
    tokenOf(await selecting);
    assert.equal(await retiring, false, "the selection recorded meanwhile retains the record");
    assert.equal(existsSync(finalizeFile(root)), true);
  });

  it("retireRun keeps the run directory and its finalize record while a selection is held; without one it deletes", async () => {
    const { root, o, token } = await heldWithFinalize();
    await o.retireRun("r1");
    assert.equal(existsSync(finalizeFile(root)), true, "the held selection keeps the finalize record");
    assert.notEqual(o.finalizeRecordIdentity("r1", 1), undefined);
    assert.equal(o.hasUnjournaledSelection("r1", 1), true);

    o.releaseUnjournaledSelection("r1", 1, token);
    await o.retireRun("r1");
    assert.equal(existsSync(path.join(root, "r1")), false, "control: with the selection released the run is removed");
    assert.equal(o.finalizeRecordIdentity("r1", 1), undefined);
  });

  it("retireRun for a run whose selection belongs to another run is unaffected", async () => {
    const { root, o } = await heldWithFinalize();
    await o.journalFinalize("r2", 1);
    await o.retireRun("r2");
    assert.equal(existsSync(path.join(root, "r2")), false);
    assert.equal(existsSync(finalizeFile(root)), true);
  });
});
