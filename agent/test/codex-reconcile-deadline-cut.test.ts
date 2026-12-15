// Issue #5142 (D10.6): the run-lane credential reconcile tells a raisable boundary deadline when ITS OWN deadline ended it.
// A refusal carries `deadlineExhausted` exactly when the clock reached the reconcile's deadline and nothing else (no
// signal, no checkpoint authority) had ended it; every other refusal, however late it is handled, names no deadline, and
// the `deferral` each refusal carries is unchanged. The reconcile is driven directly, with a fake credential client and a
// clock the test moves by hand: nothing sleeps.
import assert from "node:assert/strict";
import { describe, it, type TestContext } from "node:test";
import { CodexRequestFailure, RequestError } from "../src/client.js";
import { buildRunLaneReconcile } from "../src/codex/codex-executor.js";
import { createCodexProviderExecutionAuthority, selectCodexBinding, type CodexExecutionAuthority } from "../src/codex/select.js";
import type { ReconcileOutcome } from "../src/codex/safety.js";
import type { BoundaryRequest } from "../src/harness.js";
import { decodeProviderBinding } from "../src/provider-binding.js";
import type { ClaimCodexProviderBinding, CodexRefreshResponse } from "../src/protocol.js";

const T0 = 1_000_000;
const request = (deadlineMs: number, over: { readonly checkpointStop?: BoundaryRequest["checkpointStop"] } = {}): BoundaryRequest =>
  ({ boundary: "finalize", deadlineMs, ...over });

function vendor(mode: "subscription" | "api_key"): CodexExecutionAuthority {
  const selection = selectCodexBinding({ codex: {
    auth_mode: mode, access_token: "claim-tok", capability: "run-cap",
    ...(mode === "subscription" ? { generation: 3, chatgpt_account_id: "account-1", chatgpt_plan_type: null } : {}),
  } });
  if (selection.kind !== "codex") throw new Error("expected a codex selection");
  return selection.binding;
}

function provider(): CodexExecutionAuthority {
  const decoded = decodeProviderBinding({ provider: {
    provider_id: "provider-1", revision: 2, engine: "codex", protocol: "openai_responses",
    base_url: "https://gateway.example/v1", auth_style: "bearer",
    credential: "provider-fixture-key", model_map: { default: { model: "gateway-model", context_window: 32768 } },
  } });
  assert.equal(decoded?.engine, "codex");
  return createCodexProviderExecutionAuthority(decoded as ClaimCodexProviderBinding);
}

/** A clock the test moves; `Date.now` is what the reconcile reads when its request carries no checkpoint stop. */
function clockAt(t: TestContext, start = T0) {
  const clock = { now: start };
  t.mock.method(Date, "now", () => clock.now);
  return clock;
}

type Client = Parameters<typeof buildRunLaneReconcile>[1];
const client = (over: Partial<Client>): Client => ({
  releaseCodex: async () => assert.fail("no release expected"),
  refreshCodex: async () => assert.fail("no refresh expected"),
  ...over,
}) as Client;

const refreshed: CodexRefreshResponse = {
  auth_mode: "subscription", access_token: "fresh-token", generation: 4, chatgpt_account_id: "account-1", chatgpt_plan_type: null, outcome: "advanced",
};
const http = (status: number, body: unknown) => new RequestError("POST", "/private-coordinate", status, JSON.stringify(body));
const noToken = () => assert.fail("a refused reconcile registers no token");

/** The blocked outcome's fields, so one assertion names the whole refusal. */
function refusal(outcome: ReconcileOutcome) {
  assert.equal(outcome.kind, "blocked");
  return outcome.kind === "blocked"
    ? { deferral: outcome.deferral, deadlineExhausted: outcome.deadlineExhausted }
    : assert.fail("not blocked");
}

describe("the run-lane credential reconcile names its own deadline when that alone ended it", () => {
  it("a subscription refresh that returns after the deadline: refresh_unknown, and the deadline is named", async t => {
    const clock = clockAt(t);
    const reconcile = buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { clock.now = T0 + 150; return refreshed; },
    }), vendor("subscription"), noToken);
    const out = await reconcile(request(100), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: "refresh_unknown", deadlineExhausted: true });
  });

  it("a lost refresh reply that the deadline passed during: one send, refresh_unknown, and the deadline is named", async t => {
    const clock = clockAt(t);
    let sends = 0;
    const reconcile = buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { sends++; clock.now = T0 + 150; throw new CodexRequestFailure("transport"); },
    }), vendor("subscription"), noToken);
    const out = await reconcile(request(100), new AbortController().signal);
    assert.equal(sends, 1, "an elapsed deadline after an ambiguous send holds without a second send");
    assert.deepEqual(refusal(out), { deferral: "refresh_unknown", deadlineExhausted: true });
  });

  it("a deadline already spent before any exchange: nothing is sent, and the deadline is named", async t => {
    clockAt(t);
    const reconcile = buildRunLaneReconcile("run-1", client({}), vendor("subscription"), noToken);
    const out = await reconcile(request(0), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: true });
  });

  it("an api_key release that returns after the deadline: blocked without a deferral, and the deadline is named", async t => {
    const clock = clockAt(t);
    const reconcile = buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { clock.now = T0 + 150; return { access_token: "released-token" } as never; },
    }), vendor("api_key"), noToken);
    const out = await reconcile(request(100), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: true });
  });

  it("a provider binding handed no time: blocked, and the deadline is named", async t => {
    clockAt(t);
    const reconcile = buildRunLaneReconcile("run-1", client({}), provider(), noToken);
    const out = await reconcile(request(0), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: true });
  });
});

describe("the run-lane credential reconcile names no deadline for a refusal its own deadline did not decide", () => {
  it("a refusal before the deadline", async t => {
    clockAt(t);
    const subscription = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { throw http(403, { error: "refused" }); },
    }), vendor("subscription"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(subscription), { deferral: undefined, deadlineExhausted: undefined });
    const apiKey = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { throw http(500, { error: "release failed" }); },
    }), vendor("api_key"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(apiKey), { deferral: undefined, deadlineExhausted: undefined });
  });

  // Each of these is handled after the clock passed the deadline, and none was caused by it.
  const later = (clock: { now: number }) => { clock.now = T0 + 150; };

  it("a vault lock the exchange reported after the deadline passed", async t => {
    const clock = clockAt(t);
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); throw http(409, { reason: "vault_locked" }); },
    }), vendor("subscription"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: "vault_locked", deadlineExhausted: undefined });
  });

  it("a vault already known locked, with no time left", async t => {
    clockAt(t);
    const out = await buildRunLaneReconcile("run-1", client({}), vendor("subscription"), noToken, { value: 3 }, () => true)(
      request(0), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: "vault_locked", deadlineExhausted: undefined });
  });

  it("an unavailable account reported after the deadline passed", async t => {
    const clock = clockAt(t);
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); throw http(409, { reason: "codex_account_unavailable" }); },
    }), vendor("subscription"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: "account_unavailable", deadlineExhausted: undefined });
  });

  it("an HTTP refusal and a non-ambiguous failure reported after the deadline passed", async t => {
    const clock = clockAt(t);
    for (const failure of [http(403, { error: "refused" }), new CodexRequestFailure("local"), new Error("unclassified local failure")]) {
      clock.now = T0;
      const out = await buildRunLaneReconcile("run-1", client({
        refreshCodex: async () => { later(clock); throw failure; },
      }), vendor("subscription"), noToken)(request(100), new AbortController().signal);
      assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined }, String(failure));
    }
  });

  it("an api_key release that failed after the deadline passed", async t => {
    const clock = clockAt(t);
    const out = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { later(clock); throw http(500, { error: "release failed" }); },
    }), vendor("api_key"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("a lifecycle authority abort, with the deadline also spent", async t => {
    clockAt(t);
    const lifecycle = new AbortController();
    lifecycle.abort();
    for (const binding of [vendor("subscription"), vendor("api_key"), provider()]) {
      const out = await buildRunLaneReconcile("run-1", client({}), binding, noToken, undefined, undefined, lifecycle.signal)(
        request(0), new AbortController().signal);
      assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined }, binding.authMode);
    }
  });

  it("a cancelled exchange the boundary's signal ended, with the deadline also passed", async t => {
    const clock = clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); boundary.abort(); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a refresh reply that arrives after the boundary's signal aborted, with the deadline also passed", async t => {
    const clock = clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); boundary.abort(); return refreshed; },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a revoked checkpoint authority, with the deadline also spent", async t => {
    const clock = clockAt(t);
    const stop = { signal: new AbortController().signal, now: () => clock.now, authorityRevoked: () => true };
    const out = await buildRunLaneReconcile("run-1", client({}), vendor("subscription"), noToken)(
      request(0, { checkpointStop: stop as never }), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined });
  });
});
