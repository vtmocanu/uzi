// Issue #4158: the client's single-send branch for the retained handoff's two flagged reports.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { WorkerClient, RetainedHandoffSendError } from "../src/client.js";
import { RUN_REGISTRATION_EVIDENCE_FEATURE, CHECKPOINT_PUBLICATION_WITHHELD_FEATURE } from "../src/protocol.js";
import { retainedHandoffReport, type RetainedHandoffClaim } from "../src/retained-handoff.js";
import { nullLogger } from "./helpers.js";

const fixture = (JSON.parse(readFileSync(new URL("../../fixtures/retained-gate-handoff/wire-report.json", import.meta.url), "utf8")) as
  { cases: { claim: RetainedHandoffClaim }[] }).cases;
const FEATURES = ["claim_generation_fence", "gate_revision_v1", RUN_REGISTRATION_EVIDENCE_FEATURE, CHECKPOINT_PUBLICATION_WITHHELD_FEATURE];
const RUN = "22222222-2222-4222-8222-222222222222";

type Reply = { status: number; body: unknown } | "reset";

async function make(replies: Reply[]) {
  const wires: Record<string, unknown>[] = [];
  const transport: typeof fetch = async (url, init) => {
    if (String(url).endsWith("/register")) {
      return new Response(JSON.stringify({ worker_id: "11111111-1111-4111-8111-111111111111", register_nonce: "nonce-1", protocol_features: FEATURES }));
    }
    wires.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
    const reply = replies.shift();
    assert.ok(reply, "unexpected additional request");
    if (reply === "reset") throw new TypeError("fetch failed");
    return new Response(JSON.stringify(reply.body), { status: reply.status });
  };
  const c = new WorkerClient("http://fixture.invalid", "fixture", "test", nullLogger(), { fetch: transport, sleep: async () => {}, terminalRetrySchedule: [] });
  await c.register("fixture", "base", 1, undefined, ["credential_switch_v1"], undefined, 0);
  return { c, wires };
}
const applied = (status: string) => ({ status: 200, body: { run: { id: RUN, status }, gate_revision: 2 } });
const s2 = { status: "running" as const, claim_generation: 3, require_no_switch_pending: true as const };
const s3 = () => retainedHandoffReport(fixture[0]!.claim)! as unknown as Record<string, unknown> & { status: "awaiting_approval" };

describe("retained handoff single send", () => {
  it("S2 sends exactly its keys, with no witness or publication, and leaves the witness state alone", async () => {
    const { c, wires } = await make([applied("running")]);
    const ack = await c.reportState(RUN, { ...s2, session_id: "sess" });
    assert.equal(ack.applied, true);
    assert.deepEqual(wires, [{ status: "running", claim_generation: 3, require_no_switch_pending: true, session_id: "sess" }]);
    assert.equal(c.sourceEndDeclinedRegistration(RUN, 3), undefined, "no witness was recorded");
    // The generic path still consumes its epoch afterwards: nothing was spent by the S2 send.
    const { c: c2, wires: w2 } = await make([applied("running")]);
    await c2.reportState(RUN, { status: "running", claim_generation: 3 }, undefined, { registrationEpoch: 7 });
    assert.deepEqual((w2[0]!.registration_evidence as Record<string, unknown>).registration_epoch, 7);
  });

  it("S3 sends exactly the builder's body", async () => {
    const { c, wires } = await make([applied("awaiting_approval")]);
    const body = s3();
    await c.reportState(RUN, body as never, undefined, { retainedHandoffSessionId: "sess-handoff" });
    assert.deepEqual(wires, [JSON.parse(JSON.stringify(body))]);
  });

  it("refuses an epoch or publication option before any request", async () => {
    const { c, wires } = await make([]);
    for (const opts of [{ registrationEpoch: 1 }, { checkpointPublication: { state: "cleared" as const, report_seq: 1 } }]) {
      await assert.rejects(c.reportState(RUN, s2, undefined, opts), RetainedHandoffSendError);
      await assert.rejects(c.reportState(RUN, s3() as never, undefined, opts), RetainedHandoffSendError);
    }
    assert.equal(wires.length, 0);
  });

  it("refuses an off-allowlist key set or flag combination before any request", async () => {
    const { c, wires } = await make([]);
    const bad: Record<string, unknown>[] = [
      { ...s2, registration_evidence: {} }, { ...s2, checkpoint_publication: {} }, { ...s2, plan_md: "x" },
      { ...s2, claim_generation: 0 }, { ...s2, status: "awaiting_approval" }, { ...s2, session_id: "" },
      { ...s2, require_claimed_source: true }, { status: "running", claim_generation: 3, require_no_switch_pending: false },
      { ...s3(), adopt_gate_revision: 2 }, { ...s3(), require_no_switch_pending: true },
      { ...s3(), extra: 1 }, { ...s3(), session_id: undefined }, { ...s3(), milestones: "x" },
    ];
    for (const b of bad) await assert.rejects(c.reportState(RUN, b as never), RetainedHandoffSendError, JSON.stringify(b));
    const { presentation_id: _drop, ...noPresentation } = s3();
    await assert.rejects(c.reportState(RUN, noPresentation as never), RetainedHandoffSendError);
    assert.equal(wires.length, 0);
  });

  it("refuses an S3 session differing from the builder's before any request", async () => {
    const { c, wires } = await make([]);
    await assert.rejects(c.reportState(RUN, s3() as never, undefined, { retainedHandoffSessionId: "other" }), RetainedHandoffSendError);
    assert.equal(wires.length, 0);
  });

  it("a strict-decode 400 is one request and a typed error, never a stripped resend", async () => {
    for (const body of [s2, s3()]) {
      const { c, wires } = await make([{ status: 400, body: { error: "invalid request body" } }]);
      await assert.rejects(c.reportState(RUN, body as never), (err: unknown) => {
        assert.ok(err instanceof RetainedHandoffSendError);
        assert.equal(err.status, 400);
        return true;
      });
      assert.equal(wires.length, 1);
    }
    const { c, wires } = await make([{ status: 400, body: { error: "retained_handoff_shape" } }]);
    await assert.rejects(c.reportState(RUN, s2), (err: unknown) => err instanceof RetainedHandoffSendError && err.status === 400);
    assert.equal(wires.length, 1);
  });

  it("409 carries its typed reason; a generic refusal carries none", async () => {
    for (const [reason, body] of [["switch_pending", s2], ["retained_handoff_refused", s3()], [undefined, s2]] as const) {
      const { c, wires } = await make([{ status: 409, body: { run: { id: RUN, status: "claimed" }, ...(reason ? { reason } : {}) } }]);
      await assert.rejects(c.reportState(RUN, body as never), (err: unknown) => {
        assert.ok(err instanceof RetainedHandoffSendError);
        assert.equal(err.status, 409);
        assert.equal(err.reason, reason);
        assert.equal(err.ack?.applied, false);
        assert.equal(err.ack?.status, "claimed");
        return true;
      });
      assert.equal(wires.length, 1);
    }
  });

  it("an applied ACK with no readable status is a typed error", async () => {
    const { c } = await make([{ status: 200, body: { run: {} } }]);
    await assert.rejects(c.reportState(RUN, s2), RetainedHandoffSendError);
  });

  it("an applied ACK is returned for the runner to check", async () => {
    const { c } = await make([applied("claimed")]);
    const ack = await c.reportState(RUN, s2);
    assert.equal(ack.status, "claimed");
    assert.equal(ack.gateRevision, 2);
  });
});
