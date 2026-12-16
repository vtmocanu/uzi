// Issue #5142 (D10.6): the run-lane credential reconcile tells a raisable boundary deadline what ended it, and only what did.
// A refusal carries `deadlineExhausted` exactly when the clock reached the reconcile's deadline and nothing else (no
// signal, no checkpoint authority, no spent maintenance budget) had ended it; it carries `abortReason` (the reason of the
// abort of the signal it was handed) exactly when that abort is what refused it. Every other refusal, however late it is
// handled, names neither, and the `deferral` each refusal carries is unchanged. The credential reconcile is driven
// directly, with a fake credential client and a clock the test moves by hand; the dependency install wait runs on mock
// timers and its own hand-moved clock: nothing sleeps.
import assert from "node:assert/strict";
import { describe, it, type TestContext } from "node:test";
import { CodexRequestFailure, RequestError } from "../src/client.js";
import { buildRunLaneReconcile, createRunLaneInstallerReconcile } from "../src/codex/codex-executor.js";
import { createCodexProviderExecutionAuthority, selectCodexBinding, type CodexExecutionAuthority } from "../src/codex/select.js";
import type { ReconcileOutcome } from "../src/codex/safety.js";
import type { BoundaryRequest } from "../src/harness.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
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

/** The blocked outcome's fields, so one assertion names the whole refusal. A refusal read through this one names no abort. */
function refusal(outcome: ReconcileOutcome) {
  assert.equal(outcome.kind, "blocked");
  if (outcome.kind !== "blocked") return assert.fail("not blocked");
  assert.equal("abortReason" in outcome, false, "a refusal no abort ended names no abort reason");
  return { deferral: outcome.deferral, deadlineExhausted: outcome.deadlineExhausted };
}

/** The same fields for a refusal an abort ended: it carries that abort's reason, by identity, and names no deadline. */
function abortedRefusal(outcome: ReconcileOutcome, reason: unknown) {
  assert.equal(outcome.kind, "blocked");
  if (outcome.kind !== "blocked") return assert.fail("not blocked");
  assert.equal(outcome.abortReason, reason, "the refusal carries the reason of the abort that ended it, by identity");
  return { deferral: outcome.deferral, deadlineExhausted: outcome.deadlineExhausted };
}

/** A cut-shaped token: what a boundary's own timer aborts with, so an identity match cannot be a coincidence of shape. */
const cutToken = () => ({ cut: "boundary timer" });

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

  it("a revoked checkpoint authority, with the deadline also spent", async t => {
    const clock = clockAt(t);
    const stop = { signal: new AbortController().signal, now: () => clock.now, authorityRevoked: () => true };
    const out = await buildRunLaneReconcile("run-1", client({}), vendor("subscription"), noToken)(
      request(0, { checkpointStop: stop as never }), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined });
  });

  // The maintenance budget of a graceful shutdown ran out on its own clock (its abort timer has not fired, so no signal is
  // aborted), with the reconcile's own deadline also reached: the budget ended it, so the deadline is not named.
  /** A graceful-shutdown reconcile handed no time, run inside a maintenance budget whose clock the test moves by hand. */
  async function shutdownReconcile(spent: boolean): Promise<ReconcileOutcome> {
    const budgetClock = { now: 0 };
    const budget = new MaintenanceBudget(600_000, () => budgetClock.now);
    try {
      return await MaintenanceBudget.run(budget, async () => {
        if (spent) budgetClock.now = 600_000;
        assert.equal(MaintenanceBudget.current()?.remainingMs() === 0, spent);
        assert.equal(MaintenanceBudget.signal()?.aborted, false, "the budget's own abort timer has not fired");
        const shutdown: BoundaryRequest = {
          boundary: "shutdown", deadlineMs: 0,
          gracefulShutdownCheckpoint: { stopSignal: new AbortController().signal, deadlineAt: T0 + 1_000_000 },
        };
        return buildRunLaneReconcile("run-1", client({}), vendor("subscription"), noToken)(shutdown, new AbortController().signal);
      });
    } finally {
      budget.dispose();
    }
  }

  it("control: a graceful-shutdown reconcile handed no time, its maintenance budget not spent, names the deadline", async t => {
    clockAt(t);
    assert.deepEqual(refusal(await shutdownReconcile(false)), { deferral: undefined, deadlineExhausted: true });
  });

  it("a graceful-shutdown reconcile whose maintenance budget ran out too: the budget ended it, so no deadline is named", async t => {
    clockAt(t);
    assert.deepEqual(refusal(await shutdownReconcile(true)), { deferral: undefined, deadlineExhausted: undefined });
  });
});

describe("the run-lane credential reconcile names the abort that ended it, by its reason", () => {
  // Each of these is a refusal the abort of the signal the boundary handed the reconcile decided, with the deadline also
  // passed: the reconcile does not name the deadline, it carries the abort's reason (what a boundary compares with the cut
  // its own timer aborted with).
  const later = (clock: { now: number }) => { clock.now = T0 + 150; };

  it("a cancelled exchange the boundary's signal ended, with the deadline also passed", async t => {
    const clock = clockAt(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); boundary.abort(reason); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a cancelled exchange the boundary's signal ended, with the clock still before the deadline", async t => {
    clockAt(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { boundary.abort(reason); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a refresh reply that arrives after the boundary's signal aborted, with the deadline also passed", async t => {
    const clock = clockAt(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { later(clock); boundary.abort(reason); return refreshed; },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a signal the boundary had already aborted when the reconcile began: nothing is sent", async t => {
    clockAt(t);
    const reason = cutToken();
    for (const binding of [vendor("subscription"), vendor("api_key"), provider()]) {
      const boundary = new AbortController();
      boundary.abort(reason);
      const out = await buildRunLaneReconcile("run-1", client({}), binding, noToken)(request(100), boundary.signal);
      assert.deepEqual(abortedRefusal(out, reason), { deferral: undefined, deadlineExhausted: undefined }, binding.authMode);
    }
  });

  it("an api_key release the boundary's signal cancelled, and one whose reply arrived after it aborted", async t => {
    const clock = clockAt(t);
    const cancelled = new AbortController();
    const reason = cutToken();
    const out = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { later(clock); cancelled.abort(reason); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("api_key"), noToken)(request(100), cancelled.signal);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: undefined, deadlineExhausted: undefined });

    const late = new AbortController();
    const lateReason = cutToken();
    const reply = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { late.abort(lateReason); return { access_token: "released-token" } as never; },
    }), vendor("api_key"), noToken)(request(100), late.signal);
    assert.deepEqual(abortedRefusal(reply, lateReason), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("the abort's own reason is carried, whatever it is: an abort with no reason carries the signal's default", async t => {
    clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { boundary.abort(); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(abortedRefusal(out, boundary.signal.reason), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("a lifecycle abort carries no reason even when a boundary signal also aborts: authority is not the wall's", async t => {
    clockAt(t);
    const lifecycle = new AbortController();
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { lifecycle.abort(); boundary.abort(cutToken()); throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken, undefined, undefined, lifecycle.signal)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined });
  });
});

describe("the run-lane credential reconcile names no abort for a refusal that only finds the signal aborted afterwards", () => {
  // Each of these failed for its own reason; the boundary's signal aborts around it. Time and event order are not evidence.
  const aborting = (boundary: AbortController) => { boundary.abort(cutToken()); };

  it("a vault lock the exchange reported as the signal aborted", async t => {
    clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { aborting(boundary); throw http(409, { reason: "vault_locked" }); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: "vault_locked", deadlineExhausted: undefined });
    const apiKey = new AbortController();
    const release = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { aborting(apiKey); throw http(409, { reason: "vault_locked" }); },
    }), vendor("api_key"), noToken)(request(100), apiKey.signal);
    assert.deepEqual(refusal(release), { deferral: "vault_locked", deadlineExhausted: undefined });
  });

  it("an unavailable account the exchange reported as the signal aborted", async t => {
    clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { aborting(boundary); throw http(409, { reason: "codex_account_unavailable" }); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: "account_unavailable", deadlineExhausted: undefined });
  });

  it("an HTTP refusal and a non-ambiguous failure reported as the signal aborted", async t => {
    clockAt(t);
    for (const failure of [http(403, { error: "refused" }), new CodexRequestFailure("local"), new Error("unclassified local failure")]) {
      const boundary = new AbortController();
      const out = await buildRunLaneReconcile("run-1", client({
        refreshCodex: async () => { aborting(boundary); throw failure; },
      }), vendor("subscription"), noToken)(request(100), boundary.signal);
      assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined }, String(failure));
    }
  });

  it("an ambiguous failure the signal aborted after: held as refresh_unknown, and the abort is not named", async t => {
    clockAt(t);
    const boundary = new AbortController();
    const out = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { aborting(boundary); throw new CodexRequestFailure("transport"); },
    }), vendor("subscription"), noToken)(request(100), boundary.signal);
    assert.deepEqual(refusal(out), { deferral: "refresh_unknown", deadlineExhausted: undefined });
  });

  it("an api_key release that failed for its own reason as the signal aborted", async t => {
    clockAt(t);
    for (const failure of [http(500, { error: "release failed" }), new CodexRequestFailure("response"), new Error("unclassified")]) {
      const boundary = new AbortController();
      const out = await buildRunLaneReconcile("run-1", client({
        releaseCodex: async () => { aborting(boundary); throw failure; },
      }), vendor("api_key"), noToken)(request(100), boundary.signal);
      assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined }, String(failure));
    }
  });

  it("a cancellation the client reports for a signal that is not aborted names no abort", async t => {
    clockAt(t);
    const subscription = await buildRunLaneReconcile("run-1", client({
      refreshCodex: async () => { throw new CodexRequestFailure("parent_abort"); },
    }), vendor("subscription"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(subscription), { deferral: "refresh_unknown", deadlineExhausted: undefined });
    const apiKey = await buildRunLaneReconcile("run-1", client({
      releaseCodex: async () => { throw new CodexRequestFailure("parent_abort"); },
    }), vendor("api_key"), noToken)(request(100), new AbortController().signal);
    assert.deepEqual(refusal(apiKey), { deferral: undefined, deadlineExhausted: undefined });
  });
});

/**
 * The dependency install wait of the boundary reconcile (`createRunLaneInstallerReconcile`): an install that never settles,
 * a timer on its own monotonic clock (`perf`) that the test moves apart from the wall clock (`clock`, which `Date.now`
 * reads), and a lifecycle signal. `tick` runs the mock timers; the join's timer fires only when `perf` has reached it.
 */
function installerWait(t: TestContext) {
  const clock = { now: T0 };
  const perf = { now: 0 };
  t.mock.method(Date, "now", () => clock.now);
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const lifecycle = new AbortController();
  const installer = createRunLaneInstallerReconcile(lifecycle.signal, {
    runId: "run-1", client: client({}), binding: vendor("api_key"), registerToken: noToken,
  }, () => perf.now);
  let rejectInstall!: (error: Error) => void;
  let resolveInstall!: () => void;
  installer.promise = new Promise((resolve, reject) => {
    resolveInstall = () => resolve({ results: [], truncated: false } as never);
    rejectInstall = reject;
  });
  /** Starts the join the credential reconcile begins with and answers its outcome. */
  const reconcile = (boundary: AbortSignal, deadlineMs = 100) => installer.reconcile(request(deadlineMs), boundary);
  return {
    clock, perf, lifecycle, installer, reconcile, rejectInstall, resolveInstall,
    /** Moves the join's own timer to `ms` after it began and lets it fire. */
    elapse(ms: number) { perf.now = ms; t.mock.timers.tick(ms); },
  };
}

const flush = () => new Promise<void>(resolve => setImmediate(resolve));

describe("the dependency install wait names its own deadline only when that alone ended it", () => {
  it("the wait's timer ending it names the deadline, though the wall clock still reads a millisecond before it", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.clock.now = T0 + 99;
    wait.elapse(100);
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: true });
  });

  it("the wait's timer ending it names the deadline when the wall clock is also past it", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.clock.now = T0 + 150;
    wait.elapse(100);
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: true });
  });

  it("a deadline already spent when the wait began names it", async t => {
    const wait = installerWait(t);
    assert.deepEqual(refusal(await wait.reconcile(new AbortController().signal, 0)), { deferral: undefined, deadlineExhausted: true });
  });

  it("an install that finishes after the time was spent names the deadline", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.clock.now = T0 + 150;
    wait.resolveInstall();
    const refused = await out;
    assert.deepEqual(refusal(refused), { deferral: undefined, deadlineExhausted: true });
    assert.equal(refused.kind === "blocked" && refused.errors[0]?.message, "codex dependency install did not settle before reconcile",
      "the install join itself refused it: an install that finishes after its time is not settled, and no credential work followed");
  });

  it("the lifecycle signal aborting the wait after the wall clock passed the deadline names no deadline and no abort", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.clock.now = T0 + 150;
    wait.lifecycle.abort();
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: undefined });
  });

  // The wait's timer and an authority abort land in the same turn: the timer resolved the join first, but the abort is already
  // standing when the refusal is built, and an authority abort is never the wall's.
  it("the wait's timer ending it in the same turn as a lifecycle abort names no deadline", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.elapse(100);
    wait.lifecycle.abort();
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("the wait's timer ending it in the same turn as an abort of the boundary's signal names no deadline", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const out = wait.reconcile(boundary.signal);
    await flush();
    wait.elapse(100);
    boundary.abort(cutToken());
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("an install that failed after the wall clock passed the deadline names neither the deadline nor an abort", async t => {
    const wait = installerWait(t);
    const out = wait.reconcile(new AbortController().signal);
    await flush();
    wait.clock.now = T0 + 150;
    wait.rejectInstall(new Error("install failed"));
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: undefined });
  });

});

describe("the dependency install wait of a graceful shutdown and its maintenance budget", () => {
  /** A graceful-shutdown install wait handed no time, run inside a maintenance budget whose clock the test moves by hand. */
  async function shutdownWait(t: TestContext, spent: boolean): Promise<ReconcileOutcome> {
    const wait = installerWait(t);
    const budgetClock = { now: 0 };
    const budget = new MaintenanceBudget(600_000, () => budgetClock.now);
    try {
      return await MaintenanceBudget.run(budget, async () => {
        // The budget's clock runs out; its own abort timer has not fired, so no signal is aborted.
        if (spent) budgetClock.now = 600_000;
        assert.equal(MaintenanceBudget.current()?.remainingMs() === 0, spent);
        assert.equal(MaintenanceBudget.signal()?.aborted, false);
        const shutdown: BoundaryRequest = {
          boundary: "shutdown", deadlineMs: 0,
          gracefulShutdownCheckpoint: { stopSignal: new AbortController().signal, deadlineAt: T0 + 1_000_000 },
        };
        return wait.installer.reconcile(shutdown, new AbortController().signal);
      });
    } finally {
      budget.dispose();
    }
  }

  it("control: a wait handed no time, its maintenance budget not spent, names the deadline", async t => {
    assert.deepEqual(refusal(await shutdownWait(t, false)), { deferral: undefined, deadlineExhausted: true });
  });

  it("a wait whose maintenance budget ran out too: the budget ended it, so no deadline is named", async t => {
    assert.deepEqual(refusal(await shutdownWait(t, true)), { deferral: undefined, deadlineExhausted: undefined });
  });

  const shutdownOf = (stop: AbortSignal, deadlineMs = 0): BoundaryRequest => ({
    boundary: "shutdown", deadlineMs, gracefulShutdownCheckpoint: { stopSignal: stop, deadlineAt: T0 + 1_000_000 },
  });

  // A boundary hands the reconcile a signal that follows the stop and the maintenance budget. The first test below hands a
  // fresh signal that follows neither, which is not what a boundary does: it pins only what the reconcile does with such a
  // signal. The second hands one that follows the stop, as the boundary's does.
  it("a shutdown whose stop authority had already aborted, handed a signal that does not follow the stop, refuses before waiting naming neither an abort nor the deadline", async t => {
    const wait = installerWait(t);
    const stop = new AbortController();
    stop.abort();
    const out = await wait.installer.reconcile(shutdownOf(stop.signal), new AbortController().signal);
    assert.deepEqual(refusal(out), { deferral: undefined, deadlineExhausted: undefined });
    assert.equal(out.kind === "blocked" && out.errors[0]?.message, "codex dependency install reconcile refused: lifecycle cancelled");
  });

  it("a shutdown whose stop authority had already aborted, handed a signal that follows the stop as the boundary's does, refuses before waiting naming the stop's abort", async t => {
    const wait = installerWait(t);
    const stop = new AbortController();
    const reason = cutToken();
    stop.abort(reason);
    const handed = AbortSignal.any([new AbortController().signal, stop.signal]);
    const out = await wait.installer.reconcile(shutdownOf(stop.signal), handed);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: undefined, deadlineExhausted: undefined });
    assert.equal(out.kind === "blocked" && out.errors[0]?.message, "codex dependency install reconcile refused: lifecycle cancelled");
  });

  it("a shutdown whose handed signal had already aborted on the boundary's own abort carries that signal's reason, and no deadline", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    boundary.abort(reason);
    const out = await wait.installer.reconcile(shutdownOf(new AbortController().signal, 100), boundary.signal);
    assert.deepEqual(abortedRefusal(out, reason), { deferral: undefined, deadlineExhausted: undefined });
  });
});

describe("the dependency install wait names the abort that ended it, by its reason", () => {
  it("the boundary's signal aborting the wait carries the abort's reason, and no deadline though the clock is past it", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = wait.reconcile(boundary.signal);
    await flush();
    wait.clock.now = T0 + 150;
    boundary.abort(reason);
    assert.deepEqual(abortedRefusal(await out, reason), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("a boundary signal that was already aborted when the wait began carries its reason", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    boundary.abort(reason);
    assert.deepEqual(abortedRefusal(await wait.reconcile(boundary.signal), reason), { deferral: undefined, deadlineExhausted: undefined });
  });

  // The wait's signal reports the first abort of everything it follows, so the reconcile names an abort only when the one that
  // ended the wait is the boundary's own signal's.
  it("the boundary's signal aborting after a lifecycle abort ended the wait: the lifecycle's abort ended it, so no reason is named", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const out = wait.reconcile(boundary.signal);
    await flush();
    wait.lifecycle.abort();
    boundary.abort(cutToken());
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("a lifecycle abort after the boundary's signal aborted: the boundary's abort ended the wait, so its reason is named", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = wait.reconcile(boundary.signal);
    await flush();
    boundary.abort(reason);
    wait.lifecycle.abort();
    assert.deepEqual(abortedRefusal(await out, reason), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("a signal aborted with its deadline's timer also due names the abort when the abort came first", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    const out = wait.reconcile(boundary.signal);
    await flush();
    boundary.abort(reason);
    wait.elapse(100);
    assert.deepEqual(abortedRefusal(await out, reason), { deferral: undefined, deadlineExhausted: undefined });
  });
});

// A checkpoint stop whose signal has already aborted ends the first join at once. The cleanup join that follows ignores that
// signal (cleanup grants no credential authority) and is ended by the boundary's own signal or by the original deadline, so
// its refusal is read against the signal the cleanup join waited on, never against the first join's.
describe("the dependency install wait's cleanup join after a checkpoint stop", () => {
  const stopped = (): BoundaryRequest["checkpointStop"] => {
    const stop = new AbortController();
    stop.abort(new Error("soft stop"));
    return { signal: stop.signal } as never;
  };

  it("the boundary's own abort ending the cleanup join carries the boundary's reason, not the checkpoint stop's", async t => {
    const wait = installerWait(t);
    const boundary = new AbortController();
    const reason = cutToken();
    let ended = false;
    const out = wait.installer.reconcile(request(100, { checkpointStop: stopped() }), boundary.signal).then(outcome => {
      ended = true;
      return outcome;
    });
    await flush();
    assert.equal(ended, false, "the checkpoint stop's abort did not end the cleanup join");
    boundary.abort(reason);
    assert.deepEqual(abortedRefusal(await out, reason), { deferral: undefined, deadlineExhausted: undefined });
  });

  it("the cleanup join's own deadline names the deadline, though the checkpoint stop's signal is aborted", async t => {
    const wait = installerWait(t);
    const out = wait.installer.reconcile(request(100, { checkpointStop: stopped() }), new AbortController().signal);
    await flush();
    wait.elapse(100);
    assert.deepEqual(refusal(await out), { deferral: undefined, deadlineExhausted: true });
  });
});

describe("the dependency install join answers a boolean to its other callers", () => {
  const far = () => Date.now() + 60_000;

  const ready = { results: [], truncated: false } as never;

  it("settled is true; a failed install, an abort and an elapsed deadline are false", async t => {
    const wait = installerWait(t);
    const { installer } = wait;
    installer.promise = Promise.resolve(ready);
    assert.equal(await installer.settle(far(), new AbortController().signal), true, "an install that finished in time");

    installer.promise = Promise.reject(new Error("install failed"));
    assert.equal(await installer.settle(far(), new AbortController().signal), false, "an install that failed");

    installer.promise = new Promise(() => undefined);
    const aborted = new AbortController();
    aborted.abort();
    assert.equal(await installer.settle(far(), aborted.signal), false, "a join handed an aborted signal");
    assert.equal(await installer.settle(Date.now(), new AbortController().signal), false, "a join with no time left");

    const timed = installer.settle(Date.now() + 100, new AbortController().signal);
    await flush();
    wait.elapse(100);
    assert.equal(await timed, false, "a join whose timer fired");

    const midway = new AbortController();
    const interrupted = installer.settle(far(), midway.signal);
    await flush();
    midway.abort();
    assert.equal(await interrupted, false, "a join whose signal aborted while it waited");
  });

  it("an unbounded join and one with no install answer the ownership proof", async t => {
    const wait = installerWait(t);
    wait.installer.promise = Promise.resolve(ready);
    assert.equal(await wait.installer.settle(), true);
    wait.installer.promise = undefined;
    assert.equal(await wait.installer.settle(), true);
    const unproven = createRunLaneInstallerReconcile(new AbortController().signal, {
      runId: "run-1", client: client({}), binding: vendor("api_key"), registerToken: noToken,
    }, undefined, undefined, () => false);
    assert.equal(await unproven.settle(), false, "no install, ownership not proven");
    unproven.promise = Promise.resolve(ready);
    assert.equal(await unproven.settle(), false, "an unbounded join, ownership not proven");
    assert.equal(await unproven.settle(far(), new AbortController().signal), false, "a bounded join, ownership not proven");
  });
});
