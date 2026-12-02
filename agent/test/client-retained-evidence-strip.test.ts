// Issue #4918: the client side of the adoption-refusal park's display-only evidence. The two evidence fields are the
// NEWEST members of the retained park report, so an api that cannot decode them answers the strict-decode refusal
// (`{"error":"invalid request body"}`): the client strips ONLY them, remembers that for the registration, and resends
// once through the same attempt evidence, so an earlier ambiguous send still reads as an unresolved outcome.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { RequestError, WorkerClient } from "../src/client.js";
import type { StateRequest } from "../src/protocol.js";
import { nullLogger } from "./helpers.js";

const RUN = "11111111-1111-4111-8111-111111111111";
const NONCE = "register-nonce-1";
const FEATURES = [
  "claim_generation_fence", "recovery_cause_retained_recovery_adoption_failed",
  "recovery_detail_adoption_refusal_v1", "recovery_detail_evidence_v1",
];
const ok = JSON.stringify({ run: { id: RUN, status: "recovery_wait" }, applied: true });
const STRICT = '{"error":"invalid request body"}';

type Reply = "ok" | "strict" | "transport" | { status: number; body: string };

async function make(replies: Reply[]) {
  const wires: string[] = [];
  let registrations = 0;
  const transport: typeof fetch = async (url, init) => {
    if (String(url).endsWith("/register")) {
      registrations++;
      return new Response(JSON.stringify({
        worker_id: "22222222-2222-4222-8222-222222222222", register_nonce: NONCE, protocol_features: FEATURES,
      }));
    }
    wires.push(String(init?.body));
    const reply = replies.shift();
    assert.ok(reply, "unexpected additional request");
    if (reply === "transport") throw new TypeError("fetch failed");
    if (reply === "ok") return new Response(ok);
    if (reply === "strict") return new Response(STRICT, { status: 400 });
    return new Response(reply.body, { status: reply.status });
  };
  const c = new WorkerClient("http://fixture.invalid", "fixture", "test", nullLogger(), {
    fetch: transport, sleep: async () => {}, terminalRetrySchedule: [0],
  });
  await c.register("fixture", "base", 1, undefined, ["credential_switch_v1"], undefined, 0);
  return { c, wires, registrations: () => registrations };
}
const parsed = (wires: string[]) => wires.map(w => JSON.parse(w) as Record<string, unknown>);

const park = (evidence = true): StateRequest => ({
  status: "recovery_wait", recovery_cause: "retained_recovery_adoption_failed", claim_generation: 3,
  recovery_detail: "secret_remediation_active",
  ...(evidence ? {
    recovery_detail_reason: "restricted_root_reachable" as const,
    recovery_detail_finding: { commit: "0123456789ab", detector: "gitleaks_rule" as const, rule_id: "generic-api-key",
      attribution: "detector_commit" as const },
  } : {}),
});
const EVIDENCE_KEYS = ["recovery_detail_reason", "recovery_detail_finding"];

describe("retained park evidence: strict-decode rollback", () => {
  it("sends the evidence with the detail and the fence when the api accepts it", async () => {
    const { c, wires } = await make(["ok"]);
    await c.reportState(RUN, park());
    assert.equal(wires.length, 1);
    assert.deepEqual(parsed(wires)[0], { ...park() });
  });

  it("strips ONLY the two evidence fields on the exact refusal and resends once, keeping the detail and the fence", async () => {
    const { c, wires } = await make(["strict", "ok"]);
    await c.reportState(RUN, park());
    assert.equal(wires.length, 2, "one refused send and one resend");
    const [first, second] = parsed(wires);
    for (const key of EVIDENCE_KEYS) assert.ok(key in first!, key + " rode the first send");
    const expected = structuredClone(first!);
    for (const key of EVIDENCE_KEYS) delete expected[key];
    assert.deepEqual(second, expected, "the resend is the same report minus exactly the evidence fields");
    assert.equal(second!.recovery_detail, "secret_remediation_active");
    assert.equal(second!.claim_generation, 3);
    assert.equal(second!.recovery_cause, "retained_recovery_adoption_failed");
  });

  it("remembers the refusal for the registration, so a later park is sent without evidence at once, until re-register", async () => {
    const { c, wires, registrations } = await make(["strict", "ok", "ok", "ok"]);
    await c.reportState(RUN, park());
    await c.reportState(RUN, park());
    assert.equal(wires.length, 3, "the later park needed no refused send");
    for (const key of EVIDENCE_KEYS) assert.ok(!(key in parsed(wires)[2]!), "pre-stripped: " + key);
    assert.equal(parsed(wires)[2]!.recovery_detail, "secret_remediation_active");
    c.protocolFeatures = FEATURES;
    await c.register("fixture", "base", 1, undefined, ["credential_switch_v1"], undefined, 0);
    assert.equal(registrations(), 2);
    await c.reportState(RUN, park());
    for (const key of EVIDENCE_KEYS) assert.ok(key in parsed(wires)[3]!, "a new registration sends the evidence again: " + key);
  });

  it("a resend that is refused too propagates the refusal, and no third body is sent", async () => {
    const { c, wires } = await make(["strict", "strict"]);
    await assert.rejects(c.reportState(RUN, park()), (error: unknown) => {
      assert.ok(error instanceof RequestError && error.status === 400, String(error));
      return true;
    });
    assert.equal(wires.length, 2);
    for (const key of EVIDENCE_KEYS) assert.ok(!(key in parsed(wires)[1]!));
  });

  it("an ambiguous send, then a decode refusal, then a decode refusal reads as an unresolved outcome, not a refusal", async () => {
    const { c, wires } = await make(["transport", "strict", "strict"]);
    await assert.rejects(c.reportState(RUN, park()), (error: unknown) => {
      assert.ok(!(error instanceof RequestError), "a plain Error, never a definite refusal");
      assert.equal((error as Error).message, "retained recovery park outcome uncertain");
      assert.ok((error as Error).cause instanceof RequestError && ((error as Error).cause as RequestError).status === 400);
      return true;
    });
    assert.equal(wires.length, 3, "the ambiguous send, the refused send and exactly one stripped resend");
  });

  it("ambiguity arising INSIDE the stripped resend still reads as an unresolved outcome", async () => {
    const { c, wires } = await make(["strict", "transport", "strict"]);
    await assert.rejects(c.reportState(RUN, park()), (error: unknown) => {
      assert.ok(!(error instanceof RequestError), "a plain Error, never a definite refusal");
      assert.equal((error as Error).message, "retained recovery park outcome uncertain");
      return true;
    });
    assert.equal(wires.length, 3);
  });

  it("the register nonce rides the stripped resend unchanged", async () => {
    const { c, wires } = await make(["strict", "ok"]);
    await c.reportState(RUN, { ...park(), register_nonce: NONCE });
    const [first, second] = parsed(wires);
    assert.equal(first!.register_nonce, NONCE);
    assert.equal(second!.register_nonce, NONCE);
    for (const key of EVIDENCE_KEYS) assert.ok(!(key in second!));
  });

  it("the register nonce rides a later pre-stripped send unchanged", async () => {
    const { c, wires } = await make(["strict", "ok", "ok"]);
    await c.reportState(RUN, park());
    await c.reportState(RUN, { ...park(), register_nonce: NONCE });
    assert.equal(wires.length, 3, "the later park was pre-stripped, with no refused send");
    const later = parsed(wires)[2]!;
    for (const key of EVIDENCE_KEYS) assert.ok(!(key in later), "pre-stripped: " + key);
    assert.equal(later.register_nonce, NONCE);
    assert.equal(later.recovery_detail, "secret_remediation_active");
    assert.equal(later.claim_generation, 3);
  });

  for (const [name, reply] of [
    ["an unrelated 400", { status: 400, body: '{"error":"invalid plan"}' }],
    ["similar prose", { status: 400, body: '{"error":"invalid request body for this plan"}' }],
    ["a 404", { status: 404, body: '{"error":"run not found"}' }],
  ] as const) {
    it(`does not strip on ${name}`, async () => {
      const { c, wires } = await make([reply]);
      await assert.rejects(c.reportState(RUN, park()), (error: unknown) => error instanceof RequestError);
      assert.equal(wires.length, 1, "no resend");
    });
  }

  it("a park that carries no evidence is never resent on a decode refusal and does not arm the strip", async () => {
    const { c, wires } = await make(["strict", "ok"]);
    await assert.rejects(c.reportState(RUN, park(false)), (error: unknown) => error instanceof RequestError);
    assert.equal(wires.length, 1);
    await c.reportState(RUN, park());
    for (const key of EVIDENCE_KEYS) assert.ok(key in parsed(wires)[1]!, "the flag was not set by an evidence-free refusal");
  });
});
