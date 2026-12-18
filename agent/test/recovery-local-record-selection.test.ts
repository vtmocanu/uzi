import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { afterEach, test } from "node:test";
import { UnjournaledSelectionVeto, currentReleaseDispatchGuard } from "../src/client.js";
import { canonicalizeTerminalBody } from "../src/outbox.js";
import type { RecoveryRecord } from "../src/recovery.js";
import type { SettlementRecord } from "../src/recovery-settlement.js";
import type { PredecessorSettler, SettlementJournal } from "../src/recovery-settlement.js";
import { RUN, allRefs, id, createWorld, type GenInfo, type World } from "./fixtures/recovery-local-record-e2e-world.js";

// Issue #5162 (review item 6): a held unjournaled selection vetoes every autonomous cleanup, but not an operation that
// carries exact, binding-checked closed-hold authority (an accepted operator resolve, a predecessor settlement answered
// `released` for the same hold). Real RunRunner, real Outbox, real RecoveryCoordinator and real Git; only the api client
// is a recorded fake.

const worlds: World[] = [];
afterEach(async () => { for (const w of worlds.splice(0)) await w.stop(); });
async function world(gens: Array<{ generation: number; kind: "ack" | "replay" | "caseB" }>): Promise<World> {
  const w = await createWorld({ gens, sharedOwedPin: false, otherRun: false, outbox: true });
  worlds.push(w);
  return w;
}
const linuxOnly = { skip: process.platform === "linux" ? false : "Linux only: the production source proof refuses non_linux_host" };

const sig = () => ({ requestSignal: new AbortController().signal, shutdownSignal: new AbortController().signal, deadlineAt: Date.now() + 60_000 });
const describeRun = (w: World) => w.coordinator.describeLocalRecords(RUN, sig());
const resolveGen = (w: World, generation: number, confirm: string, action?: "case_b") =>
  w.coordinator.resolveLocalRecord({ runId: RUN, generation, confirm, ...(action ? { action } : {}), ...sig() });
async function digestOf(w: World, generation: number): Promise<{ classification: string; digest: string | undefined }> {
  const d = await describeRun(w);
  assert.equal(d.kind, "described", JSON.stringify(d));
  const g = d.kind === "described" ? d.generations.find(x => x.generation === generation) : undefined;
  assert.ok(g, JSON.stringify(d));
  return { classification: g.classification, digest: g.digest };
}

/** Hold the unjournaled selection for (RUN, generation): an over-cap terminal body cannot be journaled. */
async function select(w: World, generation: number): Promise<void> {
  const oversized = canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: "y".repeat(1_400_000) }, 1 << 22);
  const res = await w.outbox!.journalTerminal(RUN, generation, "running", 0, oversized, "terminal", { selectUnjournaled: true });
  assert.equal(res.journaled, false);
  assert.equal(w.outbox!.hasUnjournaledSelection(RUN, generation), true);
  // The selection alone: no finalize record and no journal for the generation.
  assert.equal(w.outbox!.finalizeRecordIdentity(RUN, generation), undefined);
  assert.equal(w.outbox!.hasPendingTerminal(RUN, generation), false);
}

const recoveryDir = (w: World): string => path.join(w.dir, "recovery", RUN);
// The records only: the vetoed cleanup's pending-report branch releases the redundant bundle bytes by design.
const filesOf = (w: World, g: GenInfo): string[] => !fs.existsSync(recoveryDir(w)) ? [] :
  fs.readdirSync(recoveryDir(w)).filter(n => n.startsWith(g.record.captureId + ".") && n.endsWith(".json")).map(n => path.join(recoveryDir(w), n));
const refsOf = (w: World, g: GenInfo): string[] => allRefs(w.bare).filter(l =>
  l.startsWith(`refs/uzi-coverage/${g.runId}/${g.generation}/`) || l.startsWith(`refs/uzi-recovery-pin/${g.runId}/${g.generation} `));

/** The generation's source is intact: its refs and every record file. */
function assertKept(w: World, g: GenInfo, refs: string[], files: string[], what: string): void {
  assert.ok(refs.length >= 2, "fixture has coverage and recovery pins");
  assert.deepEqual(refsOf(w, g), refs, `${what}: refs kept`);
  assert.deepEqual(filesOf(w, g), files, `${what}: records kept`);
}
async function liveCompetingInstallDefers(w: World, generation: number): Promise<void> {
  assert.equal(w.outbox!.hasUnjournaledSelection(RUN, generation), true, "the selection is still held");
  assert.deepEqual(await w.outbox!.journalTerminal(RUN, generation, "running", 0, { status: "failed" }),
    { journaled: false, reason: "unjournaled_selection" }, "a competing install still defers");
}

test("operator Case A (acknowledged): a held selection with an exact released hold is cleaned up; the live pass and a bare forget keep the source", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const g = w.gens.get(7)!;
  await select(w, 7);
  const refs = refsOf(w, g), files = filesOf(w, g);
  assert.ok(files.length >= 1);

  // describe is read-only and builds no authority: the selection keeps vetoing the live pass and a bare forget.
  const { classification, digest } = await digestOf(w, 7);
  assert.equal(classification, "case_a_ack");
  assert.match(digest ?? "", /^[0-9a-f]{64}$/);
  await w.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: Date.now() });
  assertKept(w, g, refs, files, "after describe and a live pass");
  await w.coordinator.forgetGeneration(RUN, 7);
  assertKept(w, g, refs, files, "after a forget without authority");
  // An authority for another generation or run sets nothing aside.
  await w.coordinator.forgetGeneration(RUN, 7, { runId: RUN, generation: 8, holdId: g.holdId });
  await w.coordinator.forgetGeneration(RUN, 7, { runId: id(999), generation: 7, holdId: g.holdId });
  assertKept(w, g, refs, files, "after a forget with another operation's authority");

  // The vetoed passes released the redundant bundle bytes, so the descriptor is read again before confirming.
  const again = await digestOf(w, 7);
  assert.equal(again.classification, "case_a_ack");
  const result = await resolveGen(w, 7, again.digest!);
  assert.equal(result.kind, "retired", JSON.stringify(result));
  assert.deepEqual(refsOf(w, g), [], "the coverage ref and the recovery pin are removed");
  assert.deepEqual(filesOf(w, g), [], "the records are removed");
  assert.equal(w.client.posts.length, 0, "the acknowledged generation posts nothing");
  await liveCompetingInstallDefers(w, 7);
});

test("operator Case A replay: a held selection ends retired, not partial, after exactly one release POST", linuxOnly, async () => {
  const w = await world([{ generation: 8, kind: "replay" }]);
  const g = w.gens.get(8)!;
  await select(w, 8);
  const refs = refsOf(w, g);
  const { classification, digest } = await digestOf(w, 8);
  assert.equal(classification, "case_a_replay");
  const result = await resolveGen(w, 8, digest!);
  assert.equal(result.kind, "retired", JSON.stringify(result));
  assert.equal(w.client.posts.length, 1, "exactly one release POST");
  assert.ok(refs.length >= 2);
  assert.deepEqual(refsOf(w, g), []);
  assert.deepEqual(filesOf(w, g), []);
  await liveCompetingInstallDefers(w, 8);
});

test("an open hold refuses the resolve: no authority is built, the selection keeps vetoing, nothing is removed", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const g = w.gens.get(7)!;
  await select(w, 7);
  const refs = refsOf(w, g), files = filesOf(w, g);
  const { digest } = await digestOf(w, 7);
  g.open = true;
  g.exact = { ...g.exact!, state: "open" };
  const refused = await resolveGen(w, 7, digest!);
  assert.equal(refused.kind, "refused", JSON.stringify(refused));
  assertKept(w, g, refs, files, "after the refused resolve");
  g.open = false;
  g.exact = { ...g.exact, state: "released" };
  await w.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: Date.now() });
  await w.coordinator.forgetGeneration(RUN, 7);
  assertKept(w, g, refs, files, "a later live pass and forget still see the selection");
  await liveCompetingInstallDefers(w, 7);
});

test("a bindingless record builds no authority: the resolve is refused and the source stays under the selection", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const g = w.gens.get(7)!;
  await select(w, 7);
  const refs = refsOf(w, g), files = filesOf(w, g);
  await w.coordinator["writeExistingRecord"](g.record, (cur: RecoveryRecord) => {
    const { exactHoldBinding: _binding, ...rest } = cur;
    return rest as RecoveryRecord;
  });
  const { classification, digest } = await digestOf(w, 7);
  assert.equal(classification, "binding_missing");
  const refused = await resolveGen(w, 7, digest ?? "a".repeat(64));
  assert.equal(refused.kind, "refused", JSON.stringify(refused));
  await w.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: Date.now() });
  assert.deepEqual(refsOf(w, g), refs);
  assert.equal(filesOf(w, g).length, files.length, "the records stay");
  await liveCompetingInstallDefers(w, 7);
});

test("predecessor settlement: a `released` answer for the same hold cleans the held generation; a mismatched answer does not", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const g = w.gens.get(7)!;
  await select(w, 7);
  const refs = refsOf(w, g), files = filesOf(w, g);
  const settler = w.runner["settler"] as PredecessorSettler;
  const journal = w.runner["settlement"] as SettlementJournal;
  const record: SettlementRecord = { version: 1, runId: RUN, holdId: g.holdId, predecessorGeneration: 7, successorGeneration: 8,
    sourceSha: g.head, sourceCaptureId: g.record.captureId, adoptedSha: g.head, seededFrom: "tracking", branch: "agent/issue-2700",
    barePath: w.bare, createdAt: Date.now(), state: "pending_settle", pushedSha: g.head, disposition: "publication", attempts: 0 };
  assert.equal(await journal.put(record), true);
  const client = w.client as unknown as { settleRecoveryHold: (runId: string, holdId: string) => Promise<unknown> };

  // Control: the api answers `released` for a DIFFERENT hold: nothing is cleaned and no authority exists.
  client.settleRecoveryHold = async runId => ({ run_id: runId, hold_id: id(998), outcome: "released" });
  assert.notEqual(await settler.settleOne(record), "released");
  assertKept(w, g, refs, files, "after a mismatched answer");

  client.settleRecoveryHold = async (runId, holdId) => ({ run_id: runId, hold_id: holdId, outcome: "released" });
  assert.equal(await settler.settleOne((await journal.get(RUN, g.holdId))!), "released");
  assert.deepEqual(refsOf(w, g), [], "the recovery pin and the coverage ref are removed");
  assert.deepEqual(filesOf(w, g), [], "the predecessor's journal is removed");
  assert.ok(!(await journal.get(RUN, g.holdId)), "the settlement record goes last");
  await liveCompetingInstallDefers(w, 7);
});

/** Every "re-drive exit" reason the coordinator logs from here on. */
function captureExits(w: World): string[] {
  const reasons: string[] = [];
  w.coordinator["log"].info = (message, fields) => {
    if (message === "recovery: re-drive exit") reasons.push(String((fields as Record<string, unknown>).reason));
  };
  return reasons;
}
const liveNow = (w: World) => w.coordinator.resumeLive({ isExecuting: () => false, authenticatedAtMs: Date.now() });

test("a guarded record WITHOUT a FINAL ACK stays pending while a selection is held: no release POST; with no selection the same setup releases once", linuxOnly, async () => {
  const control = await world([{ generation: 8, kind: "replay" }]);
  assert.equal(control.gens.get(8)!.record.finalAcknowledged, undefined, "the fixture record has no FINAL ACK");
  await liveNow(control);
  assert.equal(control.client.posts.length, 1, "control: exactly one release POST without a selection");

  const w = await world([{ generation: 8, kind: "replay" }]);
  const g = w.gens.get(8)!;
  assert.equal(g.record.finalAcknowledged, undefined);
  const exits = captureExits(w);
  await select(w, 8);
  await liveNow(w);
  assert.equal(w.client.posts.length, 0, "the live pass makes no release call");
  assert.ok(exits.includes("pending_generation_report"), JSON.stringify(exits));
  const after = (await w.coordinator.inspect(RUN)).find(r => r.generation === 8)!;
  assert.equal(after.finalAcknowledged, undefined);
  assert.deepEqual(after.finalRequest, g.record.finalRequest, "the saved FINAL is untouched");
});

test("a selection that becomes held after the early check is refused at the dispatch guard: no POST, no retainFinal, no attempt charge", linuxOnly, async () => {
  const w = await world([{ generation: 8, kind: "replay" }]);
  const g = w.gens.get(8)!;
  let held = false;
  Object.assign(w.coordinator, { unjournaledSelectionHeld: () => held });
  let received: (() => void) | undefined, thrown: unknown, beforeFlip: unknown = "unset";
  w.client.releaseRecoveryCustody = async () => {
    // Reaching the client means the coordinator's synchronous pre-check passed.
    received = currentReleaseDispatchGuard();
    try { received?.(); beforeFlip = undefined; } catch (err) { beforeFlip = err; }
    held = true; // the selection lands after every awaited proof
    try { received?.(); } catch (err) { thrown = err; throw err; }
    w.client.posts.push({ runId: RUN, generation: 8, evidence: undefined, disposition: undefined });
    return { run_id: RUN, generation: 8, released: true, holds_released: 1 };
  };
  await liveNow(w);
  assert.equal(typeof received, "function", "the release runs inside a dispatch guard scope");
  assert.equal(beforeFlip, undefined, "the guard passes while no selection is held");
  assert.equal((thrown as Error | undefined)?.name, "UnjournaledSelectionVeto");
  assert.ok(thrown instanceof UnjournaledSelectionVeto);
  assert.equal(w.client.posts.length, 0, "no POST");
  const after = (await w.coordinator.inspect(RUN)).find(r => r.generation === 8)!;
  assert.deepEqual(after.finalRequest, g.record.finalRequest, "the saved FINAL is unchanged");
  assert.equal(after.reason, g.record.reason, "no retry or failure reason is written");
  assert.equal(after.finalAcknowledged, undefined);
  assert.equal(w.coordinator["finalRetry"].size, 0, "no attempt is charged");
});

/** Rewrite the generation's saved FINAL into a held_publication request over the same exact released hold. */
async function asHeldPublication(w: World, generation: number): Promise<RecoveryRecord> {
  const g = w.gens.get(generation)!;
  const disposition = { kind: "held_publication" as const, publication_id: "51620000-0000-4000-8000-0000000000a1",
    source_sha: g.record.sourceSha, coverage_digest: g.record.coverageDigest! };
  const patched = await w.coordinator["writeExistingRecord"](g.record, cur => ({ ...cur, finalRequest: { disposition } }));
  g.exact = { ...g.exact!, state: "released", final_receipt: disposition } as typeof g.exact;
  return patched;
}

test("held_publication: a selection that becomes held after the early check is refused at the dispatch guard: no POST, no retainFinal, no attempt charge", linuxOnly, async () => {
  const w = await world([{ generation: 8, kind: "replay" }]);
  const before = await asHeldPublication(w, 8);
  let held = false;
  Object.assign(w.coordinator, { unjournaledSelectionHeld: () => held });
  let received: (() => void) | undefined, thrown: unknown, entered = 0;
  w.client.releaseRecoveryCustody = async () => {
    entered++; // reaching the client means the synchronous pre-check passed
    received = currentReleaseDispatchGuard();
    held = true; // the selection lands after every awaited proof
    try { received?.(); } catch (err) { thrown = err; throw err; }
    w.client.posts.push({ runId: RUN, generation: 8, evidence: undefined, disposition: undefined });
    return { run_id: RUN, generation: 8, released: true, holds_released: 1 };
  };
  await liveNow(w);
  assert.equal(entered, 1, "the held release reached the transport");
  assert.ok(thrown instanceof UnjournaledSelectionVeto, "the dispatch guard vetoed");
  assert.equal(w.client.posts.length, 0, "no POST");
  const after = (await w.coordinator.inspect(RUN)).find(r => r.generation === 8)!;
  assert.deepEqual(after.finalRequest, before.finalRequest, "the saved held FINAL is unchanged");
  assert.equal(after.finalRequest?.disposition.kind, "held_publication");
  assert.equal(after.reason, before.reason, "no retry or failure reason is written");
  assert.equal(after.finalAcknowledged, undefined);
  assert.equal(w.coordinator["finalRetry"].size, 0, "no attempt is charged");
});

test("held_publication: a selection held after the live filter but before the release is refused at the early check: no release call, no POST, no attempt charge", linuxOnly, async () => {
  const w = await world([{ generation: 8, kind: "replay" }]);
  const before = await asHeldPublication(w, 8);
  let held = false, flipped = 0, calls = 0;
  Object.assign(w.coordinator, { unjournaledSelectionHeld: () => held });
  // The live filter has passed; the selection lands as the last awaited proof (the refusal seal) resolves, before the synchronous early check.
  const seal = w.coordinator["refusalSealAllows"].bind(w.coordinator);
  Object.assign(w.coordinator, { refusalSealAllows: async (...args: Parameters<typeof seal>) => { const ok = await seal(...args); flipped++; held = true; return ok; } });
  w.client.releaseRecoveryCustody = async () => { calls++; throw new Error("the release must not be called"); };
  await liveNow(w);
  assert.ok(flipped >= 1, "the selection landed during the awaited proofs");
  assert.equal(calls, 0, "the release is never called");
  assert.equal(w.client.posts.length, 0, "no POST");
  const after = (await w.coordinator.inspect(RUN)).find(r => r.generation === 8)!;
  assert.deepEqual(after.finalRequest, before.finalRequest, "the saved held FINAL is unchanged");
  assert.equal(after.reason, before.reason, "no retry or failure reason is written");
  assert.equal(after.finalAcknowledged, undefined);
  assert.equal(w.coordinator["finalRetry"].size, 0, "no attempt is charged");
});

test("the unadopted-generation settle returns retained with no hold read, release or retry sleep while a selection is held", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const gen = 99;
  const barePath = path.join(w.dir, "no-such-bare");
  const open = { runId: RUN, generation: gen, holdId: id(990), open: true } as unknown as GenInfo;
  w.client.gens.set(w.client.key(RUN, gen), open);
  Object.assign(w.coordinator, { unadoptedSettleRetryDelaysMs: [60_000] });
  let reads = 0;
  const listHolds = w.client.listRecoveryHolds.bind(w.client);
  w.client.listRecoveryHolds = async runId => { reads++; return listHolds(runId); };

  await select(w, gen);
  const started = Date.now();
  assert.equal(await w.coordinator.settleUnadoptedGuardedGeneration({ runId: RUN, generation: gen, barePath }), "retained");
  assert.equal(reads, 0, "no hold read");
  assert.equal(w.client.posts.length, 0, "no release call");
  assert.ok(Date.now() - started < 30_000, "no retry sleep");
});

test("the unadopted-generation settle: a selection that lands after the hold read vetoes at the dispatch guard, retained with no retry", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const gen = 99;
  w.client.gens.set(w.client.key(RUN, gen), { runId: RUN, generation: gen, holdId: id(990), open: true } as unknown as GenInfo);
  Object.assign(w.coordinator, { unadoptedSettleRetryDelaysMs: [60_000] });
  let held = false;
  Object.assign(w.coordinator, { unjournaledSelectionHeld: () => held });
  let releases = 0, guardSeen: unknown;
  w.client.releaseRecoveryCustody = async () => {
    releases++;
    held = true;
    try { currentReleaseDispatchGuard()?.(); } catch (err) { guardSeen = err; throw err; }
    w.client.posts.push({ runId: RUN, generation: gen, evidence: undefined, disposition: undefined });
    return { run_id: RUN, generation: gen, released: true, holds_released: 1 };
  };
  const started = Date.now();
  assert.equal(await w.coordinator.settleUnadoptedGuardedGeneration({ runId: RUN, generation: gen, barePath: path.join(w.dir, "no-such-bare") }), "retained");
  assert.ok(guardSeen instanceof UnjournaledSelectionVeto);
  assert.equal(releases, 1, "no retry");
  assert.equal(w.client.posts.length, 0);
  assert.ok(Date.now() - started < 30_000, "no retry sleep");
});

test("combined: the finalize record retires on a settled observation while the selection is held, then the Case A cleanup runs and a competing install still defers", linuxOnly, async () => {
  const w = await world([{ generation: 7, kind: "ack" }]);
  const g = w.gens.get(7)!;
  assert.deepEqual(await w.outbox!.journalFinalize(RUN, 7), { written: true });
  const identity = w.outbox!.finalizeRecordIdentity(RUN, 7)!;
  const oversized = canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: "y".repeat(1_400_000) }, 1 << 22);
  assert.equal((await w.outbox!.journalTerminal(RUN, 7, "running", 0, oversized, "terminal", { selectUnjournaled: true })).journaled, false);
  const refs = refsOf(w, g), files = filesOf(w, g);

  // The finalize record still reads as pending while it exists: the verdict refuses before any hold read.
  assert.equal((await digestOf(w, 7)).classification, "pending_generation_report");
  assert.equal(await w.outbox!.retireFinalizeIfEligible(RUN, 7, () => true, new AbortController().signal, identity), false, "retained");
  assert.equal(await w.outbox!.retireFinalizeIfEligible(RUN, 7, () => true, new AbortController().signal, identity, false, undefined,
    { selectionSettled: () => true }), true, "retired on a fresh terminal proof");
  assert.equal(w.outbox!.hasUnjournaledSelection(RUN, 7), true);
  assertKept(w, g, refs, files, "retiring the finalize record touches no recovery state");

  const { classification, digest } = await digestOf(w, 7);
  assert.equal(classification, "case_a_ack");
  assert.equal((await resolveGen(w, 7, digest!)).kind, "retired");
  assert.deepEqual(refsOf(w, g), []);
  await liveCompetingInstallDefers(w, 7);
});
