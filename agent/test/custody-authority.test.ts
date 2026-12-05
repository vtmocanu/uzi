import assert from "node:assert/strict";
import test from "node:test";
import { CustodyAuthority, CustodyFenceRefusal, type CustodyEntry } from "../src/custody-authority.js";
import type { RecoveryExactHold } from "../src/protocol.js";

const RUN = "11111111-1111-4111-8111-111111111111";
const OTHER_RUN = "99999999-9999-4999-8999-999999999999";
const WORKER = "22222222-2222-4222-8222-222222222222";
const HOLD = "33333333-3333-4333-8333-333333333333";
const REPO = "44444444-4444-4444-8444-444444444444";
const NONCE = "nonce-a";
const EMPTY_DIGEST = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

const tokenA = Symbol("flight-a");
const tokenB = Symbol("flight-b");

function entry(over: Partial<CustodyEntry> = {}): CustodyEntry {
  return { runId: RUN, generation: 3, registrationToken: tokenA, registerNonce: NONCE, holdId: HOLD, repoId: REPO, ...over };
}

function open(over: Partial<RecoveryExactHold> = {}): RecoveryExactHold {
  return {
    run_id: RUN, hold_id: HOLD, generation: 3, repo_id: REPO, original_worker_id: WORKER,
    original_worker_identity: "original", live_worker_id: WORKER, live_run_id: RUN, inventory_guarded: true,
    state: "open", run_status: "completed", current_claim_generation: 3, claim_released: false, ...over,
  };
}

const releasedSettled = (over: Partial<RecoveryExactHold> = {}): RecoveryExactHold => {
  const base = open({
    state: "released", run_status: "completed", live_worker_id: undefined, live_run_id: undefined,
    release_evidence: "publication", final_receipt: { kind: "settled", coverage_digest: EMPTY_DIGEST },
  });
  delete base.live_worker_id;
  delete base.live_run_id;
  return { ...base, ...over };
};

const mergeDiscarded = (over: Partial<RecoveryExactHold> = {}): RecoveryExactHold => {
  const base = open({ state: "discarded", run_status: "completed", release_evidence: "merged_predecessor_discard" });
  delete base.live_worker_id;
  delete base.live_run_id;
  return { ...base, ...over };
};

function ack(over: Partial<Parameters<CustodyAuthority["liftOnRunningAck"]>[0]> = {}): Parameters<CustodyAuthority["liftOnRunningAck"]>[0] {
  return { runId: RUN, generation: 3, registrationToken: tokenA, registerNonce: NONCE,
    currentRegistryToken: tokenA, currentNonce: NONCE, ...over };
}

test("check: unprotected runs and requests without a run descriptor are never fenced", () => {
  const authority = new CustodyAuthority();
  authority.check({});
  authority.check({ runId: RUN });
  authority.check({ runId: RUN, targetGeneration: 1 });
  authority.protect(entry());
  authority.check({});
  authority.check({ targetGeneration: 1 });
  authority.check({ runId: OTHER_RUN, targetGeneration: 1 });
  authority.check({ runId: OTHER_RUN });
});

test("check: G and above pass; below, omitted, NaN, infinite and fractional targets are refused before any I/O", () => {
  const authority = new CustodyAuthority();
  authority.protect(entry());
  for (const target of [3, 4, 99]) authority.check({ runId: RUN, targetGeneration: target });
  for (const target of [1, 2, 0, -1, undefined, Number.NaN, Number.POSITIVE_INFINITY, 3.5]) {
    assert.throws(() => authority.check({ runId: RUN, targetGeneration: target }),
      (err: unknown) => err instanceof CustodyFenceRefusal && err.runId === RUN && err.protectedGeneration === 3 && Object.is(err.targetGeneration, target),
      `target ${String(target)}`);
  }
});

test("protect: replaces any prior entry with a new identity token; the old token is no longer current", () => {
  const authority = new CustodyAuthority();
  const first = authority.protect(entry());
  const second = authority.protect(entry({ generation: 4, registrationToken: tokenB }));
  assert.notEqual(first, second);
  assert.equal(authority.isCurrent(first), false);
  assert.equal(authority.isCurrent(second), true);
  assert.equal(authority.entry(RUN), second);
  assert.equal(authority.protectedEntries().length, 1);
  authority.check({ runId: RUN, targetGeneration: 4 });
  assert.throws(() => authority.check({ runId: RUN, targetGeneration: 3 }), CustodyFenceRefusal);
});

test("protect: a stale lower-generation bootstrap throws and leaves the installed entry untouched; an equal generation replaces", () => {
  const authority = new CustodyAuthority();
  const at5 = authority.protect(entry({ generation: 5 }));
  assert.throws(() => authority.protect(entry({ generation: 4, registrationToken: tokenB })), /downgrade/);
  assert.equal(authority.isCurrent(at5), true);
  assert.equal(authority.entry(RUN)!.entry.generation, 5);
  assert.throws(() => authority.check({ runId: RUN, targetGeneration: 4 }), CustodyFenceRefusal, "4 is still fenced");
  const again = authority.protect(entry({ generation: 5, registrationToken: tokenB }));
  assert.notEqual(again, at5, "equal generation keeps the new-token replacement");
  assert.equal(authority.isCurrent(again), true);
});

test("protect: refuses an entry without a positive generation, nonce, hold or repo", () => {
  const authority = new CustodyAuthority();
  for (const bad of [{ generation: 0 }, { generation: 1.5 }, { registerNonce: "" }, { holdId: "" }, { repoId: "" }, { runId: "" }]) {
    assert.throws(() => authority.protect(entry(bad)));
  }
  assert.equal(authority.isProtected(RUN), false);
});

test("running ACK, exact claim: lifts only for the protected token, generation and nonce, all current", () => {
  const authority = new CustodyAuthority();
  const token = authority.protect(entry());
  assert.equal(authority.liftOnRunningAck(ack({ registrationToken: tokenB, currentRegistryToken: tokenB })), false, "other flight, same generation");
  assert.equal(authority.liftOnRunningAck(ack({ registerNonce: "nonce-b", currentNonce: "nonce-b" })), false, "other nonce");
  assert.equal(authority.liftOnRunningAck(ack({ currentRegistryToken: tokenB })), false, "registry moved on");
  assert.equal(authority.liftOnRunningAck(ack({ currentNonce: "nonce-b" })), false, "re-registered");
  assert.equal(authority.liftOnRunningAck(ack({ registrationToken: undefined })), false);
  assert.equal(authority.liftOnRunningAck(ack({ registerNonce: undefined })), false);
  assert.equal(authority.isCurrent(token), true, "no negative lifted");
  assert.equal(authority.liftOnRunningAck(ack()), true);
  assert.equal(authority.isProtected(RUN), false);
  authority.check({ runId: RUN, targetGeneration: 1 });
});

test("running ACK, newer claim: lifts only for a higher generation whose token and nonce are the current ones", () => {
  const newer = (over = {}) => ack({ generation: 4, registrationToken: tokenB, currentRegistryToken: tokenB, ...over });
  const authority = new CustodyAuthority();
  authority.protect(entry());
  assert.equal(authority.liftOnRunningAck(newer({ currentRegistryToken: Symbol("other") })), false, "not the registry's current token");
  assert.equal(authority.liftOnRunningAck(newer({ currentNonce: "nonce-b" })), false, "not the current nonce");
  assert.equal(authority.liftOnRunningAck(newer({ registrationToken: tokenA, currentRegistryToken: tokenA })), false, "the protected flight cannot be its own successor");
  assert.equal(authority.isProtected(RUN), true);
  assert.equal(authority.liftOnRunningAck(newer()), true);
  assert.equal(authority.isProtected(RUN), false);
});

test("running ACK: an old callback never lifts a newer generation's entry; an unrelated run never lifts", () => {
  const authority = new CustodyAuthority();
  authority.protect(entry({ generation: 5 }));
  assert.equal(authority.liftOnRunningAck(ack({ generation: 3 })), false, "older generation callback");
  assert.equal(authority.liftOnRunningAck(ack({ generation: 4 })), false);
  assert.equal(authority.liftOnRunningAck(ack({ runId: OTHER_RUN, generation: 9, registrationToken: tokenB, currentRegistryToken: tokenB })), false, "unrelated flight");
  assert.equal(authority.isProtected(RUN), true);
  assert.equal(authority.liftOnRunningAck(ack({ generation: Number.NaN })), false);
});

test("running ACK after the entry was replaced lifts nothing it did not prove (new G needs its own ACK)", () => {
  const authority = new CustodyAuthority();
  authority.protect(entry());
  const replaced = authority.protect(entry({ generation: 6, registrationToken: tokenB }));
  assert.equal(authority.liftOnRunningAck(ack()), false, "the stale flight's ACK is older than the replaced entry");
  assert.equal(authority.isCurrent(replaced), true);
});

test("terminal lift: an open hold on a terminal run lifts; each terminal status counts", () => {
  for (const status of ["completed", "failed", "cancelled"]) {
    const authority = new CustodyAuthority();
    const token = authority.protect(entry());
    assert.equal(authority.liftOnTerminalObservation(token, open({ run_status: status, current_claim_generation: 4 })), true, status);
    assert.equal(authority.isProtected(RUN), false);
  }
});

test("terminal lift: a merge-discarded or released hold with a valid closed proof lifts on a terminal run", () => {
  for (const observation of [mergeDiscarded(), releasedSettled()]) {
    const authority = new CustodyAuthority();
    const token = authority.protect(entry());
    assert.equal(authority.liftOnTerminalObservation(token, observation), true, observation.state);
  }
});

test("terminal lift: closed proof on a still-live run never lifts (an owner discard can close an active hold)", () => {
  for (const status of ["running", "claimed", "awaiting_approval", "queued", "paused", "recovery_wait", "limit_wait"]) {
    for (const observation of [mergeDiscarded({ run_status: status }), releasedSettled({ run_status: status }),
      open({ run_status: status })]) {
      const authority = new CustodyAuthority();
      const token = authority.protect(entry());
      assert.equal(authority.liftOnTerminalObservation(token, observation), false, `${observation.state}/${status}`);
      assert.equal(authority.isCurrent(token), true);
    }
  }
});

test("terminal lift: an invalid closed proof, a lower claim generation or any identity mismatch keeps protection", () => {
  const cases: RecoveryExactHold[] = [
    releasedSettled({ release_evidence: "owner_discard" }),
    releasedSettled({ final_receipt: undefined }),
    open({ current_claim_generation: 2 }),
    open({ hold_id: "55555555-5555-4555-8555-555555555555" }),
    open({ repo_id: "55555555-5555-4555-8555-555555555555" }),
    open({ run_id: OTHER_RUN }),
    open({ generation: 2 }),
    open({ state: "weird" as RecoveryExactHold["state"] }),
  ];
  for (const observation of cases) {
    const authority = new CustodyAuthority();
    const token = authority.protect(entry());
    assert.equal(authority.liftOnTerminalObservation(token, observation), false, JSON.stringify(observation));
    assert.equal(authority.isCurrent(token), true);
  }
  const authority = new CustodyAuthority();
  const token = authority.protect(entry());
  assert.equal(authority.liftOnTerminalObservation(token, undefined), false, "an incomplete read");
  assert.equal(authority.isCurrent(token), true);
});

test("terminal lift: a stale token cannot lift a replaced entry", () => {
  const authority = new CustodyAuthority();
  const stale = authority.protect(entry());
  const current = authority.protect(entry({ generation: 4, registrationToken: tokenB }));
  assert.equal(authority.liftOnTerminalObservation(stale, open()), false);
  assert.equal(authority.isCurrent(current), true);
});

test("sweepTerminalLifts: one read per protected run, with the verified {holdId, repoId}; failed and incomplete reads keep protection", async () => {
  const authority = new CustodyAuthority();
  const run2 = "77777777-7777-4777-8777-777777777777";
  const run3 = "88888888-8888-4888-8888-888888888888";
  const t1 = authority.protect(entry());
  const t2 = authority.protect(entry({ runId: run2 }));
  const t3 = authority.protect(entry({ runId: run3 }));
  const reads: string[] = [];
  const lifted = await authority.sweepTerminalLifts(async (runId, generation, expected) => {
    reads.push(`${runId}/${generation}/${expected.holdId}/${expected.repoId}`);
    if (runId === RUN) return open({ run_id: runId });
    if (runId === run2) throw new Error("incomplete read");
    return undefined;
  });
  assert.equal(lifted, 1);
  assert.deepEqual(reads.sort(), [RUN, run2, run3].map(r => `${r}/3/${HOLD}/${REPO}`).sort());
  assert.equal(authority.isCurrent(t1), false);
  assert.equal(authority.isCurrent(t2), true);
  assert.equal(authority.isCurrent(t3), true);
});

test("sweepTerminalLifts: an entry replaced during the read is not lifted by the stale observation", async () => {
  const authority = new CustodyAuthority();
  authority.protect(entry());
  let replaced: ReturnType<CustodyAuthority["protect"]> | undefined;
  const lifted = await authority.sweepTerminalLifts(async () => {
    replaced = authority.protect(entry({ generation: 4, registrationToken: tokenB }));
    return open();
  });
  assert.equal(lifted, 0);
  assert.equal(authority.isCurrent(replaced!), true);
});

test("sweepTerminalLifts: an aborted sweep reads nothing", async () => {
  const authority = new CustodyAuthority();
  authority.protect(entry());
  const abort = new AbortController();
  abort.abort();
  let reads = 0;
  assert.equal(await authority.sweepTerminalLifts(async () => { reads++; return open(); }, abort.signal), 0);
  assert.equal(reads, 0);
});
