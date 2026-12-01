// Issue #4158 (retained same-gate handoff): the steering primitives the runner uses to re-present an
// unapproved gate at the same revision and take an owner approve under the in-place switch hold. These
// drive a real WorkerClient + SteeringChannel against FakeApi rows carrying the api's gate binding.
import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { FakeApi } from "./fake-api.js";
import { nullLogger } from "./helpers.js";
import { WorkerClient, type InputReceipt } from "../src/client.js";
import { SteeringChannel } from "../src/steering.js";
import type { UserInput } from "../src/protocol.js";

const TOKEN = "worker-join-token-0123456789";
const RUN = "retained-handoff-run";
const GEN = 4;
const REV = 2;
let api: FakeApi;
let baseUrl: string;
const channels: SteeringChannel[] = [];

beforeEach(async () => {
  api = new FakeApi(TOKEN);
  api.strictReceiptGenerations = true;
  api.setInputClaimGeneration(RUN, GEN);
  baseUrl = await api.listen();
});

afterEach(async () => {
  await Promise.all(channels.splice(0).map((ch) => ch.stop()));
  await api.close();
});

function harness(opts: { humanGated?: boolean; receiptDeadlineMs?: number; applyOverride?: (real: InputReceipt) => InputReceipt } = {}): SteeringChannel {
  const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
    sleep: async () => {},
    terminalRetrySchedule: [1, 1, 1],
  });
  const override = opts.applyOverride;
  if (override) {
    const apply = client.applyInputs.bind(client);
    client.applyInputs = async (runId, ids, gen) => override(await apply(runId, ids, gen));
  }
  const ch = new SteeringChannel(client, RUN, 1, nullLogger(), new AbortController(), { claimGeneration: GEN, ...(opts.receiptDeadlineMs === undefined ? {} : { receiptDeadlineMs: opts.receiptDeadlineMs }) });
  ch.setHumanGated(opts.humanGated ?? true);
  channels.push(ch);
  ch.start();
  return ch;
}

let nextId = 700;
function row(kind: UserInput["kind"], extra: Partial<UserInput> = {}, body: string | null = null): UserInput {
  return { id: nextId++, kind, body, ...extra };
}
const bound = (revision: number): Partial<UserInput> => ({ gate_binding: "bound", gate_revision: revision });

const tick = (ms = 2): Promise<void> => new Promise((r) => setTimeout(r, ms));

async function until(ready: () => boolean, what = "condition reached"): Promise<void> {
  for (let i = 0; i < 1000 && !ready(); i++) await tick();
  assert.ok(ready(), what);
}

async function deliver(...rows: UserInput[]): Promise<void> {
  api.appendInputs(RUN, rows);
  const ids = rows.map((r) => r.id);
  await until(() => ids.every((id) => api.inputReceiptCalls.some((c) => c.kind === "ack" && c.ids.includes(id))), "the rows were ACKed");
  await tick(20);
}

const applied = (): number[] => api.inputReceiptCalls.filter((c) => c.kind === "applied").flatMap((c) => c.ids);

/** Deliver one bound approve and return its id, with the gate confirmed at REV. */
async function boundApprove(ch: SteeringChannel): Promise<number> {
  ch.setGateRevision(REV);
  const approve = row("approve_plan", bound(REV));
  await deliver(approve);
  return approve.id;
}

/** Whether `p` is still pending after a short grace. */
async function pending(p: Promise<void>): Promise<boolean> {
  return Promise.race([p.then(() => false), tick(40).then(() => true)]);
}

describe("handoff peeks do not consume", () => {
  it("peekHandoffEvent and hasCurrentRevise leave a bound revise queued", async () => {
    const ch = harness();
    ch.setGateRevision(REV);
    const revise = row("revise_plan", bound(REV), "tighten");
    await deliver(revise);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "revise" });
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "revise" });
    assert.equal(ch.hasCurrentRevise(), true);
    assert.equal(ch.hasCurrentRevise(), true);
    assert.equal(ch.peekHandoffEvent(REV + 1), undefined, "another revision's gate sees nothing");
    assert.deepEqual(await ch.awaitGateEvent(ch.currentEpoch()), {
      kind: "revise", feedback: "tighten", inputId: revise.id, sourceGateRevision: REV,
    }, "the revise is still there for the ordinary taker");
    assert.deepEqual(applied(), []);
  });

  it("peekHandoffEvent reports a takeable approve twice and the take still works", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "approve" });
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "approve" });
    assert.equal(ch.hasCurrentRevise(), false);
    assert.equal(ch.takeHandoffApprove()?.id, id);
  });

  it("peekHandoffEvent reports a bound reject and ranks a revise above an approve", async () => {
    const ch = harness();
    ch.setGateRevision(REV);
    const reject = row("reject_plan", bound(REV), "no");
    await deliver(reject);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "reject" });
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "reject" });
    const revise = row("revise_plan", bound(REV), "also this");
    await deliver(revise);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "revise" });
  });
});

describe("takeHandoffApprove / commit / release", () => {
  it("takes without markReady: no APPLIED until commit, then commit sends it", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    const taken = ch.takeHandoffApprove();
    assert.equal(taken?.id, id);
    assert.equal(taken?.verdict.kind, "approve");
    assert.equal("canonical" in (taken?.verdict ?? {}), false, "no canonical field");
    await tick(40);
    assert.deepEqual(applied(), [], "a taken approve is not applied");
    assert.equal(ch.takeHandoffApprove(), undefined, "taken once");
    ch.commitHandoffApprove(id);
    await until(() => applied().includes(id), "commit sent the APPLIED");
    await ch.awaitReceiptSettlement();
    assert.equal(ch.handoffApproveOutcome(id), "active");
  });

  it("take, check and commit work in one synchronous tick", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    const taken = ch.takeHandoffApprove();
    const stillBuffered = ch.peekHandoffEvent(REV);
    ch.commitHandoffApprove(id);
    assert.equal(taken?.id, id);
    assert.equal(stillBuffered, undefined, "a taken approve is off the buffer");
    await until(() => applied().includes(id));
  });

  it("release puts the approve back unapplied, and a later take gets it again", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.releaseHandoffApprove(id);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "approve" });
    await tick(40);
    assert.deepEqual(applied(), [], "a released approve is neither applied nor lost");
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.commitHandoffApprove(id);
    await until(() => applied().includes(id));
  });

  it("release with a newer verdict buffered disposes the approve and keeps the newer verdict", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    const reject = row("reject_plan", bound(REV), "no");
    await deliver(reject);
    ch.releaseHandoffApprove(id);
    await until(() => api.isDiscarded(RUN, id), "the older approve was discarded as superseded");
    await tick(40);
    assert.deepEqual(applied(), [], "neither the approve nor the newer reject was applied by the release");
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "reject" });
    assert.equal(ch.takeHandoffApprove(), undefined, "the approve is not restored");
    const ev = await ch.awaitGateEvent(ch.currentEpoch());
    assert.equal(ev.kind, "reject");
    assert.equal(applied().includes(id), false, "approve never applied as an approval");
  });

  it("closeGate disposes a taken approve, and release and take after it are no-ops", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.closeGate("cancel");
    await until(() => api.isDiscarded(RUN, id), "the taken approve was disposed with the gate");
    ch.releaseHandoffApprove(id);
    assert.equal(ch.takeHandoffApprove(), undefined, "release did not resurrect it");
    ch.commitHandoffApprove(id);
    await tick(40);
    assert.deepEqual(applied(), [], "a closed gate never applies the approve");
  });

  it("an unbound current revise keeps precedence over an approve", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    const revise = row("revise_plan", { gate_binding: "unbound" }, "change it");
    await deliver(revise);
    assert.equal(ch.hasCurrentRevise(), true);
    assert.deepEqual(ch.peekHandoffEvent(REV), { kind: "revise" });
    assert.equal(ch.takeHandoffApprove(), undefined, "revise precedence: the approve is not taken");
    assert.equal((await ch.awaitGateEvent(ch.currentEpoch())).kind, "revise");
    assert.equal(applied().includes(id), false);
  });

  it("never takes a legacy no-id approve", async () => {
    api.legacyConsumeOnRead = true;
    const ch = harness({ humanGated: false });
    api.appendInputs(RUN, [row("approve_plan")]);
    await until(() => (api.inputGets.get(RUN) ?? 0) > 2, "the legacy row was polled");
    assert.equal(ch.takeHandoffApprove(), undefined);
    assert.equal(ch.peekHandoffEvent(REV), undefined);
  });

  it("leaves a stale approve to today's disposal", async () => {
    const ch = harness();
    ch.setGateRevision(REV + 1);
    const stale = row("approve_plan", bound(REV));
    await deliver(stale);
    assert.equal(ch.takeHandoffApprove(), undefined);
  });

  it("keeps takeGateEvent unchanged: a take marks ready and sends the APPLIED", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.equal((await ch.awaitGateEvent(ch.currentEpoch())).kind, "approve");
    await until(() => applied().includes(id), "takeGateEvent still applies on take");
  });
});

describe("handoffApproveOutcome", () => {
  async function commit(ch: SteeringChannel): Promise<number> {
    const id = await boundApprove(ch);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.commitHandoffApprove(id);
    return id;
  }

  it("is uncertain before any receipt", async () => {
    const ch = harness();
    const id = await boundApprove(ch);
    assert.equal(ch.handoffApproveOutcome(id), "uncertain");
  });

  it("is inactive for a 200 receipt with active:false", async () => {
    const ch = harness({ applyOverride: (real) => ({ ...real, active: false, reason: "switch_pending" }) });
    const id = await commit(ch);
    await ch.awaitReceiptSettlement();
    assert.equal(ch.handoffApproveOutcome(id), "inactive");
  });

  it("is uncertain when the receipt fenced the flight", async () => {
    const ch = harness({ applyOverride: (real) => ({ ...real, active: false, reason: "stale" }) });
    const id = await commit(ch);
    await until(() => ch.claimFence() !== undefined, "fenced");
    assert.equal(ch.handoffApproveOutcome(id), "uncertain");
  });

  it("is uncertain when the receipt was given up", async () => {
    api.failInputReceipts("applied", 400);
    const ch = harness();
    const id = await commit(ch);
    await assert.rejects(async () => {
      for (let i = 0; i < 200; i++) { await ch.awaitReceiptSettlement(); await tick(5); }
    });
    assert.equal(ch.handoffApproveOutcome(id), "uncertain");
  });

  it("is uncertain under an open hold when a pending switch refuses the APPLIED, though settlement resolves", async () => {
    const ch = harness();
    const hold = ch.holdCredentialSwitch();
    const id = await boundApprove(ch);
    api.requestCredentialSwitch(RUN, GEN);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.commitHandoffApprove(id);
    await ch.awaitReceiptSettlement();
    assert.equal(ch.handoffApproveOutcome(id), "uncertain");
    assert.equal(hold.latched(), true);
  });
});

describe("CredentialSwitchHold.whenLatched", () => {
  it("resolves on a poll-delivered switch", async () => {
    const ch = harness();
    const hold = ch.holdCredentialSwitch();
    assert.equal(await pending(hold.whenLatched()), true, "pending before the switch");
    api.requestCredentialSwitch(RUN, GEN);
    await hold.whenLatched();
    assert.equal(hold.latched(), true);
  });

  it("resolves on a report-ACK credentialSwitch", async () => {
    const ch = harness();
    const hold = ch.holdCredentialSwitch();
    assert.equal(await pending(hold.whenLatched()), true);
    ch.tripCredentialSwitch(GEN);
    await hold.whenLatched();
  });

  it("resolves on a receipt-refusal latch", async () => {
    const ch = harness();
    const hold = ch.holdCredentialSwitch();
    api.pendSwitchAfterNextAck(RUN); // no signal rides the GET: only the APPLIED refusal reveals the switch
    const id = await boundApprove(ch);
    assert.equal(await pending(hold.whenLatched()), true, "no latch yet");
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.commitHandoffApprove(id);
    await hold.whenLatched();
    assert.equal(hold.latched(), true);
  });

  it("is re-armed per hold and resolved at once when a latch already exists", async () => {
    const ch = harness();
    const first = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN);
    await first.whenLatched();
    const nested = ch.holdCredentialSwitch();
    await nested.whenLatched();
    nested.close({ service: false });
    first.close({ service: false });
    const second = ch.holdCredentialSwitch();
    assert.notEqual(second.whenLatched(), first.whenLatched());
    assert.equal(await pending(second.whenLatched()), true, "the new hold starts unlatched");
    ch.tripCredentialSwitch(GEN);
    await second.whenLatched();
  });
});

describe("InputReceiptError.definitive", () => {
  const give = async (ch: SteeringChannel): Promise<{ name?: string; definitive?: boolean }> => {
    const id = await boundApprove(ch);
    assert.equal(ch.takeHandoffApprove()?.id, id);
    ch.commitHandoffApprove(id);
    try { await ch.awaitReceiptSettlement(); } catch (err) { return err as { name?: string; definitive?: boolean }; }
    assert.fail("the receipt wait should have been given up");
  };

  it("a server refusal of the APPLIED is definitive", async () => {
    const ch = harness();
    api.failInputReceipts("applied", 400, "invalid");
    const err = await give(ch);
    assert.equal(err.name, "InputReceiptError");
    assert.equal(err.definitive, true);
  });

  it("a deadline give-up (the APPLIED never answered) is not definitive", async () => {
    const ch = harness({ receiptDeadlineMs: 150 });
    const release = api.holdNextInputReceipt("applied");
    const err = await give(ch);
    release();
    assert.equal(err.name, "InputReceiptError");
    assert.equal(err.definitive, false);
  });
});

describe("sawLegacyInputs", () => {
  it("is false on receipt-mode replies and true once a poll answers without the receipts marker", async () => {
    const ch = harness();
    await boundApprove(ch);
    assert.equal(ch.sawLegacyInputs(), false);
    api.legacyConsumeOnRead = true;
    await until(() => ch.sawLegacyInputs(), "the legacy reply was observed");
  });
});
