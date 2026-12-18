import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import type { AddressInfo } from "node:net";
import { FakeApi } from "./fake-api.js";
import { makeClaim, nullLogger, recordingLogger } from "./helpers.js";
import { WorkerClient, RequestError, isTransient, isTransientStatus, codexDeferralReason, CodexRequestFailure, codexRefreshFailure,
  TerminalReportUnresolvedError, UnjournaledSelectionVeto, withReleaseDispatchGuard, stateAckEvidence, isResponseBodyOverflow, type PlanCrossCheckStateRequest } from "../src/client.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
import { MaintenanceResources } from "../src/recovery-maintenance.js";
import { MessageBatcher } from "../src/batcher.js";

const TOKEN = "worker-join-token-0123456789";

let api: FakeApi;
let baseUrl: string;

function newClient(): WorkerClient {
  return new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
    // Instant sleeps + a short schedule keep the retry tests fast.
    sleep: async () => {},
    terminalRetrySchedule: [1, 1, 1],
  });
}

beforeEach(async () => {
  api = new FakeApi(TOKEN);
  baseUrl = await api.listen();
});

afterEach(async () => {
  await api.close();
});

describe("park_run_v1 M2 client", () => {
  it("advertises the optional protocol and preserves optional claim support independently of phase", async () => {
    const client = newClient();
    await client.register("park-worker", undefined, 1, undefined, ["park_run_v1"]);
    const registration = api.registers[0];
    assert.ok(registration);
    assert.deepStrictEqual(registration.protocol_capabilities, ["park_run_v1"]);
    for (const phase of ["plan", "implement"] as const) {
      for (const supported of [undefined, false, true]) {
        api.enqueueClaim(makeClaim({ resume_phase: phase, ...(supported === undefined ? {} : { park_run_supported: supported }) }));
        const claim = await client.claimRun();
        assert.equal(claim?.park_run_supported === true, supported === true);
        if (supported === undefined) assert.equal(claim?.park_run_supported, undefined);
      }
    }
  });

  for (const [code, status, applied] of [[200, "running", true], [409, "awaiting_input", false], [409, "paused", false]] as const) {
    it(`returns authoritative pause acknowledgement on ${code}/${status}`, async (t) => {
      const requests: { url: string; init?: RequestInit }[] = [];
      t.mock.method(globalThis, "fetch", async (url: string, init?: RequestInit) => {
        requests.push({ url, init });
        return Response.json({ run: { status, hold_reason: "owner_pause" }, applied,
          ...(code === 409 ? { disposition: "stale_claim", reason: "stale_claim" } : {}) }, { status: code });
      });
      const ack = await newClient().requestWorkerPause("run/1", 7);
      assert.equal(ack.status, status);
      assert.equal(ack.applied, applied);
      assert.equal(ack.holdReason, "owner_pause");
      assert.equal(ack.staleClaim, code === 409 ? true : undefined);
      assert.equal(ack.reason, code === 409 ? "stale_claim" : undefined);
      assert.equal(requests.length, 1);
      const request = requests[0];
      assert.ok(request);
      assert.equal(request.url, baseUrl + "/api/worker/runs/run%2F1/pause");
      assert.equal(request.init?.method, "POST");
      assert.deepStrictEqual(JSON.parse(String(request.init?.body)), { claim_generation: 7 });
      assert.ok(request.init?.signal);
    });
  }

  it("uses the response applied field rather than inferring acceptance from HTTP status", async (t) => {
    t.mock.method(globalThis, "fetch", async () => Response.json({ run: { status: "running" }, applied: false }));
    assert.equal((await newClient().requestWorkerPause("run-1", 7)).applied, false);
  });

  for (const route of ["pause", "guarded question"] as const) {
    it(`bounds actual streamed ${route} ACK bytes despite a misleading Content-Length`, async (t) => {
      let sends = 0;
      let bytes = 0;
      let cancelled = false;
      const cap = 6 * 1024 * 1024;
      const chunkSize = 64 * 1024;
      t.mock.method(globalThis, "fetch", async () => {
        sends++;
        const prefix = new TextEncoder().encode(JSON.stringify({
          run: { status: route === "pause" ? "running" : "awaiting_input" }, applied: true,
        }));
        const stream = new ReadableStream<Uint8Array>({
          pull(controller) {
            if (bytes === 0) { bytes += prefix.length; controller.enqueue(prefix); return; }
            if (bytes > 8 * 1024 * 1024) { controller.close(); return; }
            bytes += chunkSize;
            controller.enqueue(new Uint8Array(chunkSize).fill(32));
          },
          cancel() { cancelled = true; },
        }, { highWaterMark: 0 });
        return new Response(stream, { headers: { "Content-Length": "1" } });
      });
      const client = newClient();
      await assert.rejects(route === "pause"
        ? client.requestWorkerPause("run-1", 7)
        : client.reportState("run-1", {
          status: "awaiting_input", claim_generation: 7, require_running: true, open_question_id: "q-1",
        }));
      assert.equal(sends, 1, "overflow must not replay the mutation");
      assert.equal(cancelled, true);
      assert.ok(bytes <= cap + chunkSize, `consumed ${bytes} bytes`);
    });
  }

  it("rejects invalid generations before any pause or guarded state request", async (t) => {
    let sends = 0;
    t.mock.method(globalThis, "fetch", async () => { sends++; return Response.json({}); });
    const client = newClient();
    for (const generation of [0, -1, 1.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
      await assert.rejects(client.requestWorkerPause("run-1", generation));
      await assert.rejects(client.reportState("run-1", {
        status: "awaiting_input", claim_generation: generation, require_running: true,
      }));
    }
    await assert.rejects(client.reportState("run-1", { status: "awaiting_input", require_running: true }));
    await assert.rejects(client.reportState("run-1", { status: "running", claim_generation: 7, require_running: true }));
    assert.equal(sends, 0);
  });

  for (const code of [400, 404, 501]) {
    it(`throws RequestError without a generationless retry on pause HTTP ${code}`, async (t) => {
      let sends = 0;
      t.mock.method(globalThis, "fetch", async () => {
        sends++;
        return Response.json({ error: 'json: unknown field "claim_generation"' }, { status: code });
      });
      await assert.rejects(newClient().requestWorkerPause("run-1", 7),
        (err: unknown) => err instanceof RequestError && err.status === code);
      assert.equal(sends, 1);
    });
  }

  it("throws RequestError on pause transport failure without retrying", async (t) => {
    let sends = 0;
    t.mock.method(globalThis, "fetch", async () => { sends++; throw new TypeError("fetch failed"); });
    await assert.rejects(newClient().requestWorkerPause("run-1", 7), RequestError);
    assert.equal(sends, 1);
  });

  it("bounds a stalled pause transport by the existing HTTP timeout", async (t) => {
    let sends = 0;
    t.mock.method(globalThis, "fetch", async (_url: string, init?: RequestInit) => {
      sends++;
      const signal = init?.signal;
      assert.ok(signal);
      await new Promise<void>((_resolve, reject) => {
        signal.addEventListener("abort", () => reject(signal.reason), { once: true });
      });
      return Response.json({});
    });
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), { httpTimeoutMs: 10 });
    // Keep a referenced timer while the production deadline (unref'd by Node) is tested.
    const keeper = setTimeout(() => {}, 1000);
    try {
      await assert.rejects(client.requestWorkerPause("run-1", 7), RequestError);
      assert.equal(sends, 1);
    } finally {
      clearTimeout(keeper);
    }
  });

  for (const body of ["invalid json", JSON.stringify({ run: { status: "running" } }), JSON.stringify({ applied: true })]) {
    it(`rejects unreadable or incomplete pause acknowledgement: ${body}`, async (t) => {
      t.mock.method(globalThis, "fetch", async () => new Response(body));
      await assert.rejects(newClient().requestWorkerPause("run-1", 7), RequestError);
    });
  }

  it("passes cancellation through the bounded pause transport", async (t) => {
    const abort = new AbortController();
    t.mock.method(globalThis, "fetch", async (_url: string, init?: RequestInit) => {
      assert.ok(init?.signal);
      abort.abort();
      assert.equal(init.signal.aborted, true);
      init.signal.throwIfAborted();
      return Response.json({});
    });
    await assert.rejects(newClient().requestWorkerPause("run-1", 7, abort.signal), RequestError);
  });

  it("never strips the guard or generation after an old server strict-decode 400", async (t) => {
    const bodies: unknown[] = [];
    t.mock.method(globalThis, "fetch", async (_url: string, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)));
      return Response.json({ error: 'json: unknown field "claim_generation"' }, { status: 400 });
    });
    const body = { status: "awaiting_input" as const, claim_generation: 7, require_running: true, open_question_id: "q-1" };
    await assert.rejects(newClient().reportState("run-1", body), RequestError);
    assert.deepStrictEqual(bodies, [body]);
  });

  it("returns the authoritative acknowledgement for a guarded question write", async (t) => {
    t.mock.method(globalThis, "fetch", async (_url: string, init?: RequestInit) => {
      assert.deepStrictEqual(JSON.parse(String(init?.body)),
        { status: "awaiting_input", claim_generation: 7, require_running: true });
      return Response.json({ run: { status: "paused" } }, { status: 409 });
    });
    const ack = await newClient().reportState("run-1", { status: "awaiting_input", claim_generation: 7, require_running: true });
    assert.equal(ack.status, "paused");
    assert.equal(ack.applied, false);
  });
});

describe("register / heartbeat / claim", () => {
  it("registers with name + version and Bearer auth", async () => {
    const res = await newClient().register("vlad-laptop");
    assert.ok(res.worker_id);
    assert.deepStrictEqual(api.registers, [{ name: "vlad-laptop", version: "0.1.0-test", authorized: true }]);
    assert.strictEqual(api.unauthorized, 0);
  });

  it("sends the template when the image declares one (PRD #18)", async () => {
    await newClient().register("vlad-laptop", "jvm");
    assert.deepStrictEqual(api.registers, [
      { name: "vlad-laptop", version: "0.1.0-test", template: "jvm", authorized: true },
    ]);
  });

  it("omits the template field when none is set", async () => {
    await newClient().register("vlad-laptop", undefined);
    const rec = api.registers[0];
    assert.ok(rec);
    // No `template` key at all, so an older image's register wire shape is intact.
    assert.strictEqual(rec.template, undefined);
    assert.ok(!("template" in rec));
  });

  it("sends capabilities when the worker has a daemon wired (PRD #83 Q1)", async () => {
    await newClient().register("vlad-laptop", "base", 1, ["docker"]);
    const rec = api.registers[0];
    assert.ok(rec);
    assert.deepStrictEqual(rec.capabilities, ["docker"]);
  });

  it("omits the capabilities field when none are reported (empty or undefined)", async () => {
    // Both an empty array and undefined must produce the SAME byte-identical wire as a
    // pre-#83 worker: no `capabilities` key at all (only send when non-empty).
    await newClient().register("vlad-laptop", "base", 1, []);
    await newClient().register("vlad-laptop", "base", 1, undefined);
    for (const rec of api.registers) {
      assert.strictEqual(rec.capabilities, undefined);
    }
  });

  it("sends protocol_capabilities when the image implements a protocol (PRD #1226 M1)", async () => {
    await newClient().register("vlad-laptop", "base", 1, ["docker"], ["completion_interlock_v1"]);
    const rec = api.registers[0];
    assert.ok(rec);
    assert.deepStrictEqual(rec.protocol_capabilities, ["completion_interlock_v1"]);
    // The scheduler capabilities travel in their own field, unaffected.
    assert.deepStrictEqual(rec.capabilities, ["docker"]);
  });

  it("omits protocol_capabilities when none are reported (empty or undefined)", async () => {
    // An older image sends no protocol_capabilities key — the register wire stays
    // byte-identical (only send when non-empty), mirroring `capabilities`.
    await newClient().register("vlad-laptop", "base", 1, undefined, []);
    await newClient().register("vlad-laptop", "base", 1, undefined, undefined);
    for (const rec of api.registers) {
      assert.strictEqual(rec.protocol_capabilities, undefined);
    }
  });

  // PRD #1392 M2 (D7): register() captures the api's advertised protocol_features onto
  // client.protocolFeatures so the runner can pick a capability-aware forge-park degradation.
  // The parse is Array.isArray(res.protocol_features) ? .filter(string) : [] — an older api
  // (no field) and any malformed value both default to the safe [] ("no features").
  it("captures the advertised protocol_features onto client.protocolFeatures (D7)", async () => {
    api.setRegisterProtocolFeatures(["recovery_park_cause", "recovery_release_exact_echo"]);
    const client = newClient();
    await client.register("vlad-laptop");
    assert.deepStrictEqual(client.protocolFeatures, [
      "recovery_park_cause",
      "recovery_release_exact_echo",
    ]);
  });

  it("defaults protocolFeatures to [] when an older api returns only {worker_id} (D7)", async () => {
    // The fake omits the field entirely unless configured, exactly like a pre-#1392 api.
    const client = newClient();
    const res = await client.register("vlad-laptop");
    assert.ok(res.worker_id);
    assert.deepStrictEqual(client.protocolFeatures, [], "no field ⇒ the safe empty negotiation");
  });

  it("guards a non-array protocol_features to [] (D7)", async () => {
    api.setRegisterProtocolFeatures("recovery_park_cause"); // a string, not an array
    const client = newClient();
    await client.register("vlad-laptop");
    assert.deepStrictEqual(client.protocolFeatures, [], "a non-array value is never trusted");
  });

  it("filters out non-string entries from protocol_features (D7)", async () => {
    api.setRegisterProtocolFeatures(["recovery_park_cause", 42, null, "recovery_release_exact_echo"]);
    const client = newClient();
    await client.register("vlad-laptop");
    assert.deepStrictEqual(
      client.protocolFeatures,
      ["recovery_park_cause", "recovery_release_exact_echo"],
      "only the string tokens survive the filter",
    );
  });

  it("rejects a wrong token with 401", async () => {
    const bad = new WorkerClient(baseUrl, "nope", "0.1.0-test", nullLogger());
    await assert.rejects(bad.heartbeat(), RequestError);
    assert.strictEqual(api.unauthorized, 1);
  });

  it("heartbeats", async () => {
    await newClient().heartbeat();
    assert.strictEqual(api.heartbeats, 1);
  });

  it("returns the claim on 200 and null on 204", async () => {
    const claim = makeClaim({ issue_iid: 42 });
    api.enqueueClaim(claim);
    const client = newClient();

    const got = await client.claimRun();
    assert.strictEqual(got?.run_id, claim.run_id);
    assert.strictEqual(got?.issue_iid, 42);
    assert.strictEqual(got?.secrets.forge_pat, claim.secrets.forge_pat);

    assert.strictEqual(await client.claimRun(), null);
  });
});

describe("Codex credential bridge", () => {
  it("preserves server-owned subscription authority on release and refresh", async () => {
    const client = newClient();
    const expected = { authMode: "subscription", chatgptAccountId: "verified-account", minimumGeneration: 3 } as const;
    const released = await client.releaseCodex("subscription-run", { capability: "1.cap" }, expected);
    assert.deepStrictEqual(released, {
      auth_mode: "subscription",
      access_token: "subscription-access",
      generation: 3,
      chatgpt_account_id: "verified-account",
      chatgpt_plan_type: null,
    });

    const operationId = "2a515338-32ef-4cb0-88db-b702b9402f21";
    const refreshed = await client.refreshCodex("subscription-run", {
      capability: "1.cap",
      operation_id: operationId,
      observed_generation: 3,
    }, { authMode: "subscription", chatgptAccountId: "verified-account" });
    assert.deepStrictEqual(refreshed, {
      auth_mode: "subscription",
      access_token: "subscription-access",
      generation: 4,
      chatgpt_account_id: "verified-account",
      chatgpt_plan_type: null,
      outcome: "advanced",
    });
    assert.equal(api.codexRequests.at(-1)?.body.operation_id, operationId);
  });

  it("keeps API-key release structurally free of subscription metadata", async () => {
    const released = await newClient().releaseCodex(
      "api-key",
      { capability: "1.cap" },
      { authMode: "api_key" },
    );
    assert.deepStrictEqual(released, { auth_mode: "api_key", access_token: "api-key-access" });
    assert.ok(!("generation" in released));
    assert.ok(!("chatgpt_account_id" in released));
    assert.ok(!("chatgpt_plan_type" in released));
  });

  it("uses the shorter Codex HTTP budget instead of the general worker timeout", async () => {
    api.delayCodexResponses(100);
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      httpTimeoutMs: 1_000,
      codexHTTPTimeoutMs: 20,
    });
    await assert.rejects(
      client.releaseCodex(
        "subscription-run",
        { capability: "1.cap" },
        { authMode: "subscription", chatgptAccountId: "verified-account", minimumGeneration: 3 },
      ),
    );
  });

  it("bounds the decisions memo read and save at 10s, not the general worker timeout", async () => {
    api.decisionsMemo.get = { status: 200, body: { enabled: true } };
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), { httpTimeoutMs: 7_777 });
    const timeouts: number[] = [];
    const orig = AbortSignal.timeout.bind(AbortSignal);
    AbortSignal.timeout = (ms: number) => {
      timeouts.push(ms);
      return orig(ms);
    };
    try {
      await client.getDecisionsMemo("run-1", 3);
      await client.saveDecisionsMemo("run-1", 3, "memo");
    } finally {
      AbortSignal.timeout = orig;
    }
    assert.deepStrictEqual(timeouts, [10_000, 10_000]);
  });

  it("recordLeadConfig classifies a refusal by the body's reason code, not its prose error", async () => {
    const client = newClient();
    const body = { claim_generation: 1 } as unknown as Parameters<WorkerClient["recordLeadConfig"]>[1];
    api.leadConfig.queue.push({ status: 204 }, { status: 409, reason: "claim_not_current" }, { status: 404 });
    assert.deepStrictEqual(await client.recordLeadConfig("run-1", body), { kind: "ok" });
    assert.deepStrictEqual(await client.recordLeadConfig("run-1", body), { kind: "http", status: 409, error: "claim_not_current" });
    assert.deepStrictEqual(await client.recordLeadConfig("run-1", body), { kind: "http", status: 404 });
  });

  it("combines caller cancellation with the fixed Codex deadline", async () => {
    api.delayCodexResponses(100);
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      codexHTTPTimeoutMs: 1_000,
    });
    const abort = new AbortController();
    abort.abort();
    await assert.rejects(
      client.releaseCodex(
        "subscription-run",
        { capability: "1.cap" },
        { authMode: "subscription", chatgptAccountId: "verified-account", minimumGeneration: 3 },
        abort.signal,
      ),
    );
  });

  it("applies the fixed Codex timeout to refresh", async () => {
    api.delayCodexResponses(100);
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      httpTimeoutMs: 1_000,
      codexHTTPTimeoutMs: 20,
    });
    await assert.rejects(
      client.refreshCodex(
        "subscription-run",
        {
          capability: "1.cap",
          operation_id: "2a515338-32ef-4cb0-88db-b702b9402f21",
          observed_generation: 3,
        },
        { authMode: "subscription", chatgptAccountId: "verified-account" },
      ),
    );
  });

  it("combines caller cancellation with the refresh timeout", async () => {
    api.delayCodexResponses(100);
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      codexHTTPTimeoutMs: 1_000,
    });
    const abort = new AbortController();
    abort.abort();
    await assert.rejects(
      client.refreshCodex(
        "subscription-run",
        {
          capability: "1.cap",
          operation_id: "2a515338-32ef-4cb0-88db-b702b9402f21",
          observed_generation: 3,
        },
        { authMode: "subscription", chatgptAccountId: "verified-account" },
        abort.signal,
      ),
    );
  });

  it("rejects release responses that disagree with the immutable binding", async () => {
    const client = newClient();
    const subscription = {
      authMode: "subscription",
      chatgptAccountId: "verified-account",
      minimumGeneration: 3,
    } as const;
    const invalidSubscription = [
      { auth_mode: "api_key", access_token: "wrong-mode" },
      { auth_mode: "subscription", access_token: "x", generation: 3, chatgpt_account_id: "other", chatgpt_plan_type: null },
      { auth_mode: "subscription", access_token: "x", generation: 2, chatgpt_account_id: "verified-account", chatgpt_plan_type: null },
      { auth_mode: "subscription", access_token: "x", generation: 3.5, chatgpt_account_id: "verified-account", chatgpt_plan_type: null },
      { auth_mode: "subscription", access_token: "x", generation: 3, chatgpt_account_id: "verified-account", chatgpt_plan_type: "plus" },
      { auth_mode: "subscription", access_token: "x", generation: 3, chatgpt_account_id: "verified-account", chatgpt_plan_type: null, extra: true },
    ];
    for (const body of invalidSubscription) {
      api.overrideNextCodexResponse(body);
      await assert.rejects(
        client.releaseCodex("subscription-run", { capability: "1.cap" }, subscription),
        /invalid codex credential response/,
      );
    }

    api.overrideNextCodexResponse({
      auth_mode: "api_key",
      access_token: "x",
      generation: 0,
      chatgpt_account_id: null,
      chatgpt_plan_type: null,
    });
    await assert.rejects(
      client.releaseCodex("api-key", { capability: "1.cap" }, { authMode: "api_key" }),
      /invalid codex credential response/,
    );
  });

  it("rejects stale or open-ended refresh responses", async () => {
    const client = newClient();
    const req = {
      capability: "1.cap",
      operation_id: "2a515338-32ef-4cb0-88db-b702b9402f21",
      observed_generation: 3,
    };
    const expected = { authMode: "subscription", chatgptAccountId: "verified-account" } as const;
    const invalid = [
      { auth_mode: "subscription", access_token: "x", generation: 3, chatgpt_account_id: "verified-account", chatgpt_plan_type: null, outcome: "replayed" },
      { auth_mode: "subscription", access_token: "x", generation: 5, chatgpt_account_id: "verified-account", chatgpt_plan_type: null, outcome: "advanced" },
      { auth_mode: "subscription", access_token: "x", generation: 4, chatgpt_account_id: "other", chatgpt_plan_type: null, outcome: "advanced" },
      { auth_mode: "subscription", access_token: "x", generation: 4, chatgpt_account_id: "verified-account", chatgpt_plan_type: null, outcome: "unknown" },
      { auth_mode: "subscription", access_token: "x", generation: 4, chatgpt_account_id: "verified-account", chatgpt_plan_type: null, outcome: "advanced", extra: true },
    ];
    for (const body of invalid) {
      api.overrideNextCodexResponse(body);
      await assert.rejects(
        client.refreshCodex("subscription-run", req, expected),
        /invalid codex credential response/,
      );
    }

    api.overrideNextCodexResponse({
      auth_mode: "subscription",
      access_token: "x",
      generation: 5,
      chatgpt_account_id: "verified-account",
      chatgpt_plan_type: null,
      outcome: "reconciled",
    });
    const reconciled = await client.refreshCodex("subscription-run", req, expected);
    assert.equal(reconciled.generation, 5, "reconciliation may legitimately jump several generations");

    const callsBefore = api.codexRequests.length;
    await assert.rejects(
      client.refreshCodex(
        "subscription-run",
        { ...req, observed_generation: Number.MAX_SAFE_INTEGER },
        expected,
      ),
      /codex credential request failed: local/,
    );
    assert.equal(api.codexRequests.length, callsBefore, "unsafe observed generation is rejected before HTTP/provider work");
  });
});

describe("reportState", () => {
  it("posts a non-terminal state once", async () => {
    const client = newClient();
    await client.reportState("run-1", { status: "running" });
    assert.deepStrictEqual(api.states, [{ runId: "run-1", body: { status: "running" } }]);
    assert.strictEqual(api.stateAttempts, 1);
  });

  it("retries a non-terminal report through transient failures", async () => {
    api.failStateNext(2, 503);
    const client = newClient();
    await client.reportState("run-1", { status: "running" });
    // 2 injected failures + 1 success — same backoff path as terminal reports.
    assert.strictEqual(api.stateAttempts, 3);
    assert.deepStrictEqual(api.states, [{ runId: "run-1", body: { status: "running" } }]);
  });

  it("gives up on a permanent 4xx for a non-terminal report", async () => {
    api.failStateNext(1, 400);
    const client = newClient();
    await assert.rejects(client.reportState("run-1", { status: "running" }), RequestError);
    assert.strictEqual(api.stateAttempts, 1); // no retry on a permanent error
  });

  it("retries a terminal report through transient failures", async () => {
    api.failStateNext(2, 503);
    const client = newClient();
    await client.reportState("run-1", { status: "completed", branch: "agent/issue-1" });
    // 2 injected failures + 1 success.
    assert.strictEqual(api.stateAttempts, 3);
    assert.deepStrictEqual(api.states, [{ runId: "run-1", body: { status: "completed", branch: "agent/issue-1" } }]);
  });

  it("cancels a durability-boundary state report while it is in retry backoff", async () => {
    api.failStateNext(1, 503);
    let sleepStartedResolve!: () => void;
    const sleepStarted = new Promise<void>((resolve) => { sleepStartedResolve = resolve; });
    const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      sleep: async () => {
        sleepStartedResolve();
        await new Promise<void>(() => undefined);
      },
      terminalRetrySchedule: [5_000],
      httpTimeoutMs: 5_000,
    });
    const abort = new AbortController();
    const reporting = client.reportState("run-1", { status: "completed", branch: "agent/issue-1" }, abort.signal);
    await sleepStarted;
    abort.abort();

    await Promise.race([
      assert.rejects(reporting, (error: unknown) => error instanceof DOMException && error.name === "AbortError"),
      new Promise<never>((_, reject) =>
        setTimeout(() => reject(new Error("reportState abandoned its retry backoff")), 500).unref(),
      ),
    ]);
    assert.equal(api.stateAttempts, 1, "boundary cancellation prevented a second state write");
  });

  it("treats an already-terminal (409) terminal report as success", async () => {
    api.markAlreadyTerminal("run-1");
    const client = newClient();
    // The server rejected it as already-terminal, so nothing was recorded, yet
    // the client did not surface an error. It now also reports WHAT happened
    // instead of collapsing the outcome to undefined.
    const ack = await client.reportState("run-1", { status: "failed", failure_reason: "boom" });
    // completedCount rides every ACK now: the RunDTO's milestones_completed is null (a nil Go
    // slice, no progress reported), which readRunAck reads as the fresh completed count 0.
    assert.deepStrictEqual(ack, { applied: false, status: "cancelled", runId: "run-1", completedCount: 0 });
    assert.strictEqual(api.states.length, 0);
  });

  it("gives up on a permanent 4xx for a terminal report", async () => {
    api.failStateNext(1, 400);
    const client = newClient();
    await assert.rejects(client.reportState("run-1", { status: "completed", branch: "b" }), RequestError);
    assert.strictEqual(api.stateAttempts, 1); // no retry on a permanent error
  });
});

// PRD #35's park acknowledgement contract, at the transport level. The
// consequences (which filesystem paths survive a park) are asserted in M1's runner
// tests; what is pinned HERE is that reportState surfaces the server's real answer
// at all, since that is the input those decisions are made from.
describe("reportState acknowledgement (PRD #35)", () => {
  it("reports the parked status back when the server applied the park", async () => {
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "limit_wait", rate_limit_type: "five_hour" });
    // completedCount 0 rides the ACK: the parked RunDTO's milestones_completed is null (no
    // progress reported yet), which readRunAck reads as a fresh completed count of 0.
    assert.deepStrictEqual(ack, { applied: true, status: "limit_wait", runId: "run-1", completedCount: 0 });
  });

  // 🔴 THE DISCRIMINATING CASE. Everything else in this file passes against an
  // implementation that keys the park decision on `applied` instead of on `status`.
  //
  // The server DECLINED the park and failed the run — the designed outcome when the
  // retry budget is exhausted, when the RUN_LIMIT_MAX_PARK clamp is exceeded, or
  // when wait_on_limit is false and the report is coerced. It is a 200, because a
  // transition WAS applied; it was simply not the one that was asked for. So
  // `applied` is true here while the run is emphatically not parked, and a caller
  // reading `applied` would preserve the clone, the skills plugin dir and up to
  // ~170 MB of run HOME for a run that will never be claimed again.
  //
  // Budget exhaustion is the ordinary end of a run that keeps hitting limits, not an
  // error path, so this is the COMMON case rather than a corner of one.
  it("distinguishes a declined park from an applied one even though both answer 200", async () => {
    api.overrideStateStatus("run-1", "failed");
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "limit_wait", rate_limit_type: "five_hour" });
    assert.strictEqual(ack.applied, true, "the server applied a transition, just not the requested one");
    assert.notStrictEqual(ack.status, "limit_wait", "the run is NOT parked and the status must say so");
    assert.strictEqual(ack.status, "failed");
  });

  it("yields an undefined status rather than throwing when the body is unreadable", async () => {
    // An older server, a truncated body, a proxy that rewrote the response. Every
    // one of them must read as "not parked" rather than as a failed report: the
    // caller's rule is a positive test for one literal, so absent is already safe.
    api.sendRawState("run-1", 200, "not json at all");
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "limit_wait" });
    assert.deepStrictEqual(ack, { applied: true, status: undefined });
  });
});

// PRD #1189 M1 (D6): the server serves a run's TOTAL wall budget (frozen budget + owner
// extension) as budget_total_seconds on the running-report ACK's {run: RunDTO}. reportState must
// surface it onto the returned StateAck (as budgetTotalSeconds) so the sdk-executor can re-arm its
// hard wall upward for a run extended while already executing. sendRawState pins the exact wire body.
describe("reportState budget acknowledgement (PRD #1189 M1)", () => {
  it("surfaces the served budget_total_seconds onto the ACK as budgetTotalSeconds", async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running", budget_total_seconds: 36000 } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.strictEqual(ack.budgetTotalSeconds, 36000, "the served total wall reaches the caller off the ACK");
    assert.strictEqual(ack.status, "running");
    assert.strictEqual(ack.applied, true);
  });

  it("leaves budgetTotalSeconds absent when the server omits it (older api)", async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running" } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.strictEqual(ack.budgetTotalSeconds, undefined, "an older api that omits the field ⇒ absent on the ACK");
  });

  it("leaves budgetTotalSeconds absent when budget_total_seconds is null (no wall deadline)", async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running", budget_total_seconds: null } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.strictEqual(ack.budgetTotalSeconds, undefined, "null ⇒ absent, so the executor falls back to wallSeconds");
  });
});

// PRD #1247 M5 (INERT wire seam, M5b): the held-state credential-switch signal and the
// stale-claim disposition ride the /state ack body TOP-LEVEL, beside `run`, on both the 200
// ack and the ordinary not-applied 409. reportState folds them onto the StateAck via
// readRunAck. This is the transport-level proof; nothing acts on the fields yet (a LATER
// behavior unit does). Control flow is UNCHANGED — a stale-claim 409 is still `{applied:false}`.
describe("reportState held-state credential-switch seam (PRD #1247 M5)", () => {
  it("surfaces a top-level credential_switch on a 200 ack", async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running" }, credential_switch: { generation: 7 } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.deepStrictEqual(ack.credentialSwitch, { generation: 7 });
    assert.strictEqual(ack.staleClaim, undefined);
    assert.strictEqual(ack.status, "running");
    assert.strictEqual(ack.applied, true);
  });

  it("surfaces a top-level credential_switch on an ordinary not-applied 409 ack", async () => {
    api.sendRawState("run-1", 409, JSON.stringify({ run: { status: "running" }, credential_switch: { generation: 9 } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.deepStrictEqual(ack.credentialSwitch, { generation: 9 });
    assert.strictEqual(ack.applied, false, "a 409 stays not-applied — control flow is unchanged");
    assert.strictEqual(ack.staleClaim, undefined);
  });

  it("sets staleClaim on a 409 carrying disposition:stale_claim", async () => {
    api.sendRawState("run-1", 409, JSON.stringify({ run: { status: "cancelled" }, disposition: "stale_claim" }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.strictEqual(ack.staleClaim, true);
    assert.strictEqual(ack.applied, false, "a stale-claim 409 is STILL returned as {applied:false,...}");
    assert.strictEqual(ack.status, "cancelled");
    assert.strictEqual(ack.credentialSwitch, undefined);
  });

  it("leaves both fields absent when the ack carries neither (back-compat)", async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running" } }));
    const client = newClient();
    const ack = await client.reportState("run-1", { status: "running" });
    assert.strictEqual(ack.credentialSwitch, undefined);
    assert.strictEqual(ack.staleClaim, undefined);
  });
});

// PRD #1247 M5 (INERT seam): getInputs now returns { inputs, credentialSwitch? }. The shared
// FakeApi inputs route carries no credential_switch, so this pins the back-compat shape (the
// signal-present case is covered against a purpose-built server in credential-switch.test.ts).
describe("getInputs return shape (PRD #1247 M5)", () => {
  it("fences legacy polling with the original optional claim generation", async (t) => {
    const urls: string[] = [];
    t.mock.method(globalThis, "fetch", async (url: string) => {
      urls.push(url);
      return Response.json({ inputs: [] });
    });
    const client = newClient();
    await client.getInputs("run/inputs", 7);
    await client.getInputs("run/inputs");
    await client.getInputs("run/inputs", 0);
    assert.deepEqual(urls, [
      baseUrl + "/api/worker/runs/run%2Finputs/inputs?claim_generation=7",
      baseUrl + "/api/worker/runs/run%2Finputs/inputs",
      baseUrl + "/api/worker/runs/run%2Finputs/inputs",
    ]);
  });
  it("returns the inputs array with credentialSwitch undefined when the poll omits it", async () => {
    api.setInputs("run-inputs", [{ id: 1, kind: "follow_up", body: "hi" }]);
    const client = newClient();
    const res = await client.getInputs("run-inputs");
    assert.deepStrictEqual(res.inputs, [{ id: 1, kind: "follow_up", body: "hi" }]);
    assert.strictEqual(res.credentialSwitch, undefined);
  });
});

describe("input receipts", () => {
  beforeEach(() => {
    api.strictReceiptGenerations = true;
  });

  it("returns inactive on an old claim's ACK retry and replays to a new claim", async () => {
    const client = newClient();
    api.setInputClaimGeneration("switch-run", 7);
    api.setInputs("switch-run", [{ id: 7, kind: "follow_up", body: "handoff" }]);
    await client.ackInputs("switch-run", [7], 7);
    api.setInputClaimGeneration("switch-run", 8);
    const old = await client.ackInputs("switch-run", [7], 7);
    assert.strictEqual(old.active, false);
    assert.strictEqual(old.reason, "stale");
    assert.deepStrictEqual((await client.getInputs("switch-run")).inputs.map((r) => r.id), [7]);
    const next = await client.ackInputs("switch-run", [7], 8);
    assert.strictEqual(next.active, true);
    await client.applyInputs("switch-run", [7], 8);
    assert.deepStrictEqual((await client.getInputs("switch-run")).inputs, []);
  });

  it("replays GET until applied and retries lost ACK/applied replies with the same IDs", async () => {
    const client = newClient();
    api.setInputClaimGeneration("receipt-run", 7);
    api.setInputs("receipt-run", [
      { id: 7, kind: "follow_up", body: "first" },
      { id: 8, kind: "stop", body: null },
    ]);
    assert.deepStrictEqual((await client.getInputs("receipt-run")).inputs.map((r) => r.id), [7, 8]);
    api.loseNextInputReceiptReply("ack");
    await assert.rejects(client.ackInputs("receipt-run", [7, 8], 7));
    const ack = await client.ackInputs("receipt-run", [7, 8], 7);
    assert.strictEqual(ack.active, true);
    assert.deepStrictEqual(ack.inputs.map((r) => r.id), [7, 8]);
    api.loseNextInputReceiptReply("applied");
    await assert.rejects(client.applyInputs("receipt-run", [7, 8], 7));
    await client.applyInputs("receipt-run", [7, 8], 7);
    assert.deepStrictEqual((await client.getInputs("receipt-run")).inputs, []);
    assert.deepStrictEqual(api.inputReceiptCalls.map((c) => [c.kind, c.ids, c.generation]), [
      ["ack", [7, 8], 7], ["ack", [7, 8], 7],
      ["applied", [7, 8], 7], ["applied", [7, 8], 7],
    ]);
  });
});

// Issue #1604: POST /inputs/discarded settles a claim's own disposed approve_plan rows (disposition
// superseded): never counted as the human approval, and out of the replay list.
describe("discardInputs (issue #1604)", () => {
  beforeEach(() => {
    api.strictReceiptGenerations = true;
  });

  it("posts the ids and generation, and the discarded approve leaves the replay list without counting as approval", async () => {
    const client = newClient();
    api.setInputClaimGeneration("discard-run", 3);
    api.setInputs("discard-run", [{ id: 5, kind: "approve_plan", body: null }]);
    await client.ackInputs("discard-run", [5], 3);
    const receipt = await client.discardInputs("discard-run", [5], 3);
    assert.strictEqual(receipt.active, true);
    assert.deepStrictEqual(receipt.inputs.map((r) => r.id), [5]);
    assert.deepStrictEqual(api.inputReceiptCalls.at(-1), { runId: "discard-run", kind: "discarded", ids: [5], generation: 3 });
    assert.deepStrictEqual((await client.getInputs("discard-run")).inputs, [], "out of the replay list");
    assert.strictEqual(api.humanPlanApproved("discard-run"), false, "not the human approval");
    assert.strictEqual((await client.discardInputs("discard-run", [5], 3)).active, true, "idempotent");
  });

  it("maps a non-approve row to 400, a fenced claim to a typed 409, and an api without the route to 404", async () => {
    const client = newClient();
    api.setInputClaimGeneration("discard-run", 3);
    api.setInputs("discard-run", [{ id: 5, kind: "approve_plan", body: null }, { id: 6, kind: "reject_plan", body: "no" }]);
    await client.ackInputs("discard-run", [5, 6], 3);
    await assert.rejects(client.discardInputs("discard-run", [5, 6], 3), (err: unknown) => err instanceof RequestError && err.status === 400);
    api.setInputClaimGeneration("discard-run", 4);
    api.setInputFenceReason("discard-run", "released");
    await assert.rejects(
      client.discardInputs("discard-run", [5], 3),
      (err: unknown) => err instanceof RequestError && err.status === 409 && JSON.parse(err.body).reason === "released",
    );
    api.discardRouteMissing = true;
    await assert.rejects(client.discardInputs("discard-run", [5], 4), (err: unknown) => err instanceof RequestError && err.status === 404);
  });
});

// Issue #1660: the worker rehydrates its operator constraints from the run's already-consumed
// follow-ups on every claim; the read consumes nothing.
describe("getConsumedFollowUps (issue #1660)", () => {
  it("returns the follow-ups earlier /inputs polls drained, oldest first, and drains nothing", async () => {
    api.setInputs("run-fu", [
      { id: 3, kind: "follow_up", body: "first" },
      { id: 4, kind: "approve_plan", body: null },
      { id: 5, kind: "follow_up", body: "second" },
    ]);
    const client = newClient();
    assert.deepStrictEqual(await client.getConsumedFollowUps("run-fu"), [], "nothing consumed yet");
    await client.getInputs("run-fu");
    assert.deepStrictEqual(await client.getConsumedFollowUps("run-fu"), [], "GET is read only");
    api.setInputClaimGeneration("run-fu", 0);
    await client.ackInputs("run-fu", [3, 4, 5], 0);
    // Issue #1673: a received (ACKed) follow-up is already a constraint, applied or not.
    assert.deepStrictEqual((await client.getConsumedFollowUps("run-fu")).map((i) => i.id), [3, 5]);
    await client.applyInputs("run-fu", [3, 4, 5], 0);
    const got = await client.getConsumedFollowUps("run-fu");
    assert.deepStrictEqual(got.map((i) => [i.id, i.kind, i.body]), [
      [3, "follow_up", "first"],
      [5, "follow_up", "second"],
    ]);
    assert.deepStrictEqual(await client.getConsumedFollowUps("run-fu"), got, "a read is repeatable");
  });

  it("treats a 200 without an inputs array as an error, never as no follow-ups", async () => {
    const client = newClient();
    for (const body of [
      {},
      { inputs: null },
      { inputs: "x" },
      { inputs: {} },
      // Every row is validated, not just the array.
      { inputs: [{ id: 1, kind: "follow_up", body: "ok" }, { id: 2, kind: "follow_up", body: 42 }] },
      { inputs: [{ id: "3", kind: "follow_up", body: "ok" }] },
      { inputs: [{ id: 4, kind: "follow_up", body: "ok" }, null] },
      { inputs: [{ id: 1.5, kind: "follow_up", body: "ok" }] },
    ]) {
      api.overrideFollowUps("run-fu-bad", 200, body);
      await assert.rejects(client.getConsumedFollowUps("run-fu-bad"), /inputs/, JSON.stringify(body));
    }
  });
});

// Issue #1800: POST /inputs/included reports the follow-ups a prompt really carried, and GET
// /follow-ups rows carry the api's inclusion record.
describe("includeInputs (issue #1800)", () => {
  beforeEach(() => {
    api.strictReceiptGenerations = true;
  });

  it("posts the ids and generation to /inputs/included and returns the rows it newly stamped", async () => {
    const client = newClient();
    api.setInputClaimGeneration("incl-run", 4);
    api.setInputs("incl-run", [{ id: 5, kind: "follow_up", body: "a" }, { id: 6, kind: "follow_up", body: "b" }]);
    await client.ackInputs("incl-run", [5, 6], 4);
    const first = await client.includeInputs("incl-run", [5], 4);
    assert.strictEqual(first.active, true);
    assert.deepStrictEqual(first.inputs.map((r) => r.id), [5]);
    assert.deepStrictEqual(api.inclusionCalls.at(-1), { runId: "incl-run", ids: [5], generation: 4 });
    // Not an ack/applied-style equality check: re-sending 5 with 6 stamps only the new row.
    const second = await client.includeInputs("incl-run", [5, 6], 4);
    assert.deepStrictEqual(second.inputs.map((r) => r.id), [6]);
    const none = await client.includeInputs("incl-run", [5, 6], 4);
    assert.deepStrictEqual(none, { inputs: [], active: true }, "idempotent: nothing newly stamped");
  });

  it("maps a superseded claim to an inactive receipt and an api without the route to a 404", async () => {
    const client = newClient();
    api.setInputClaimGeneration("incl-run", 5);
    const stale = await client.includeInputs("incl-run", [5], 4);
    assert.strictEqual(stale.active, false);
    assert.strictEqual(stale.reason, "stale");
    api.inclusionRouteMissing = true;
    await assert.rejects(client.includeInputs("incl-run", [5], 5), (err: unknown) => err instanceof RequestError && err.status === 404);
  });
});

describe("getConsumedFollowUps inclusion fields (issue #1800)", () => {
  it("parses included_at and inclusion_reported, and reads a missing inclusion_reported as false", async () => {
    const client = newClient();
    api.overrideFollowUps("run-fu-incl", 200, {
      inputs: [
        { id: 1, kind: "follow_up", body: "old api row" },
        { id: 2, kind: "follow_up", body: "never included", inclusion_reported: true },
        { id: 3, kind: "follow_up", body: "included", inclusion_reported: true, included_at: "2026-10-01T00:00:00Z" },
      ],
    });
    const rows = await client.getConsumedFollowUps("run-fu-incl");
    assert.deepStrictEqual(
      rows.map((r) => [r.id, r.inclusion_reported, r.included_at]),
      [[1, false, undefined], [2, true, undefined], [3, true, "2026-10-01T00:00:00Z"]],
    );
  });

  it("drops a raw included_at null instead of leaking it past the string|undefined type", async () => {
    const client = newClient();
    api.overrideFollowUps("run-fu-incl-null", 200, {
      inputs: [{ id: 1, kind: "follow_up", body: "x", inclusion_reported: true, included_at: null }],
    });
    const [row] = await client.getConsumedFollowUps("run-fu-incl-null");
    assert.ok(!("included_at" in row!), "the key is absent, not null");
  });

  it("rejects a row whose inclusion fields have the wrong type", async () => {
    const client = newClient();
    for (const row of [
      { id: 1, kind: "follow_up", body: "x", included_at: 5 },
      { id: 1, kind: "follow_up", body: "x", inclusion_reported: "yes" },
    ]) {
      api.overrideFollowUps("run-fu-incl-bad", 200, { inputs: [row] });
      await assert.rejects(client.getConsumedFollowUps("run-fu-incl-bad"), /malformed inputs row/, JSON.stringify(row));
    }
  });
});

describe("MessageBatcher seq numbering", () => {
  it("continues gapless numbering from last_seq across flushes", async () => {
    const client = newClient();
    const runId = "run-seq";
    const batcher = new MessageBatcher(client, runId, 5, 60_000, nullLogger());

    batcher.emit({ kind: "status", payload: { i: 1 } });
    batcher.emit({ kind: "text", payload: { i: 2 } });
    batcher.emit({ kind: "text", payload: { i: 3 } });
    await batcher.flush();

    batcher.emit({ kind: "text", payload: { i: 4 } });
    batcher.emit({ kind: "text", payload: { i: 5 } });
    await batcher.close();

    const seqs = api.messages(runId).map((m) => m.seq);
    assert.deepStrictEqual(seqs, [6, 7, 8, 9, 10]);
  });

  it("re-sends a failed batch on the next flush, preserving order and gaps", async () => {
    api.failMessagesNext(1, 503); // first /messages POST fails
    const client = newClient();
    const runId = "run-retry";
    const batcher = new MessageBatcher(client, runId, 0, 60_000, nullLogger());

    batcher.emit({ kind: "text", payload: { i: 1 } });
    await batcher.flush(); // fails; seq 1 is put back at the head of the buffer
    assert.strictEqual(api.messages(runId).length, 0);

    batcher.emit({ kind: "text", payload: { i: 2 } });
    await batcher.close(); // succeeds; delivers [1, 2] in order

    assert.deepStrictEqual(api.messages(runId).map((m) => m.seq), [1, 2]);
  });
});

describe("MessageBatcher close race", () => {
  it("awaits an in-flight flush so a batch that fails mid-flight is not stranded", async () => {
    // Gate the first postMessages open so a flush is provably in flight when
    // close() runs; that first attempt then fails and re-buffers its batch.
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    let calls = 0;
    const fakeClient = {
      postMessages: async () => {
        calls += 1;
        if (calls === 1) {
          await gate;
          throw new Error("boom"); // in-flight flush fails after close() is called
        }
        // The drain retry from close() succeeds.
      },
    } as unknown as WorkerClient;

    const batcher = new MessageBatcher(fakeClient, "run-race", 0, 60_000, nullLogger());
    batcher.emit({ kind: "text", payload: { i: 1 } });

    const flushing = batcher.flush(); // starts, blocks on the gate
    const closing = batcher.close(); // runs while the flush is in flight
    release(); // let the in-flight flush fail and re-buffer seq 1
    await Promise.all([flushing, closing]);

    // Without awaiting the in-flight flush, close() would have returned before
    // the failure re-buffered and seq 1 would be lost (calls === 1).
    assert.strictEqual(calls, 2);
  });
});

describe("isTransient", () => {
  it("classifies retryable vs permanent", () => {
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 500, "")), true);
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 503, "")), true);
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 429, "")), true);
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 408, "")), true);
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 400, "")), false);
    assert.strictEqual(isTransient(new RequestError("POST", "/x", 404, "")), false);
    assert.strictEqual(isTransient(new Error("network down")), true);
  });
});

describe("isTransientStatus", () => {
  for (const [status, want] of [
    [500, true], [503, true], [529, true], [429, true], [408, true],
    [400, false], [401, false], [403, false], [404, false], [413, false],
  ] as const) {
    it(`${status} → ${want}`, () => {
      assert.strictEqual(isTransientStatus(status), want);
    });
  }
});

// Chat agent read surface (PRD #39 M3): the four worker-authenticated endpoints the
// uzi-tools MCP server calls. Verifies each hits the right path with the right query
// params, parses the wire shape, and that a foreign run id surfaces as 404.
describe("chat read surface (PRD #39 M3)", () => {
  it("listChatRuns hits /worker/chat/runs with ?limit and parses the runs", async () => {
    api.setChatRuns([
      {
        id: "r1", kind: "chat", status: "running", repo_path: null, issue_iid: null,
        title: "How does the plan gate work?", branch: null, mr_url: null, failure_reason: null,
        created_at: "2026-07-10T00:00:00Z", updated_at: "2026-07-10T00:00:00Z",
      },
    ]);
    const runs = await newClient().listChatRuns(25);
    assert.strictEqual(api.chatListLimits.at(-1), "25");
    assert.strictEqual(runs.length, 1);
    assert.strictEqual(runs[0]!.title, "How does the plan gate work?");
    assert.strictEqual(runs[0]!.repo_path, null);
  });

  it("listChatRuns omits ?limit when unset", async () => {
    api.setChatRuns([]);
    await newClient().listChatRuns();
    assert.strictEqual(api.chatListLimits.at(-1), null);
  });

  it("getChatRun parses the detail; a foreign/unknown id is 404", async () => {
    api.setChatRunDetail("r1", {
      id: "r1", kind: "issue", status: "failed", repo_path: "g/p", issue_iid: 57,
      title: "Fix login", branch: "agent/issue-57", mr_url: null, failure_reason: "tests failed",
      created_at: "2026-07-10T00:00:00Z", updated_at: "2026-07-10T00:00:00Z",
      mr_state: null, stop_kind: null, fix_verdict: null, iteration_count: 3, plan_md: "## Plan",
    });
    const d = await newClient().getChatRun("r1");
    assert.strictEqual(d.failure_reason, "tests failed");
    assert.strictEqual(d.iteration_count, 3);
    await assert.rejects(
      newClient().getChatRun("missing"),
      (e: unknown) => e instanceof RequestError && e.status === 404,
    );
  });

  it("getChatRunMessages passes after + limit and parses the page", async () => {
    api.setChatMessages("r1", [
      { seq: 4, kind: "text", agent: "lead", payload: { text: "working" }, created_at: "2026-07-10T00:00:00Z" },
    ]);
    const msgs = await newClient().getChatRunMessages("r1", 3, 100);
    const q = api.chatMessageQueries.at(-1)!;
    assert.strictEqual(q.runId, "r1");
    assert.strictEqual(q.after, "3");
    assert.strictEqual(q.limit, "100");
    assert.strictEqual(msgs[0]!.seq, 4);
  });

  it("createProposal POSTs to the run's proposals with repo_path and returns the pending proposal", async () => {
    const p = await newClient().createProposal("chat-1", {
      repo_path: "group/project", title: "Add dashboard", description: "please", labels: ["PRD"],
    });
    const req = api.proposalRequests.at(-1)!;
    assert.strictEqual(req.runId, "chat-1");
    assert.strictEqual(req.body.repo_path, "group/project");
    assert.strictEqual(p.status, "pending");
    assert.deepStrictEqual(p.labels, ["PRD"]);
  });
});

// PRD #1226 M4 (D5/D6) — the completion permit + hold client calls. These are load-bearing to the
// interlock's safety (the M4.2a reviewer flagged them as untested): the hold must read its status
// off BOTH a 200 AND a 409 without throwing (the worker keys its park order off the returned
// status), and a permit DENIAL is a 200 body (granted:false) the caller must not treat as an
// error. A self-contained inline stub server (not FakeApi) lets each test pin the exact HTTP status
// + body the client must tolerate.
describe("completion permit + hold client calls (PRD #1226 M4)", () => {
  interface Recorded {
    method?: string;
    path?: string;
    body: Record<string, unknown>;
  }
  async function stubServer(
    respond: (body: Record<string, unknown>) => { status: number; body: unknown },
  ): Promise<{ url: string; requests: Recorded[]; close: () => Promise<void> }> {
    const requests: Recorded[] = [];
    const server = http.createServer((req, res) => {
      let raw = "";
      req.on("data", (c) => (raw += String(c)));
      req.on("end", () => {
        const body = raw ? (JSON.parse(raw) as Record<string, unknown>) : {};
        requests.push({ method: req.method, path: req.url, body });
        const { status, body: respBody } = respond(body);
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end(JSON.stringify(respBody));
      });
    });
    await new Promise<void>((r) => server.listen(0, "127.0.0.1", () => r()));
    server.unref();
    const { port } = server.address() as AddressInfo;
    return {
      url: `http://127.0.0.1:${port}`,
      requests,
      close: () => new Promise<void>((r) => server.close(() => r())),
    };
  }
  function clientFor(url: string): WorkerClient {
    return new WorkerClient(url, TOKEN, "0.1.0-test", nullLogger(), {
      sleep: async () => {},
      terminalRetrySchedule: [1, 1, 1],
    });
  }

  it("requestCompletionHold reads status off a 200 body and sends the captured head", async () => {
    const srv = await stubServer(() => ({ status: 200, body: { run: { status: "paused" } } }));
    try {
      const out = await clientFor(srv.url).requestCompletionHold("run-1", { head: "deadbeef" });
      assert.deepStrictEqual(out, { status: "paused" }, "a landed hold reads status=paused");
      const req = srv.requests.at(-1)!;
      assert.strictEqual(req.method, "POST");
      assert.match(req.path ?? "", /\/api\/worker\/runs\/run-1\/completion\/hold$/);
      assert.strictEqual(req.body.head, "deadbeef", "the captured head H rides the request body");
    } finally {
      await srv.close();
    }
  });

  it("requestCompletionHold reads status off a 409 body WITHOUT throwing (hold refused, run retained)", async () => {
    // A 409 means the server refused the hold; it is NOT an error here — the worker reads the
    // returned status (not paused ⇒ retain the run) rather than the 409 throwing through postJSON.
    const srv = await stubServer(() => ({ status: 409, body: { run: { status: "running" } } }));
    try {
      const out = await clientFor(srv.url).requestCompletionHold("run-1", { head: "abc123" });
      assert.deepStrictEqual(out, { status: "running" }, "a 409 refusal returns the real status, no throw");
    } finally {
      await srv.close();
    }
  });

  it("requestCompletionPermit maps a granted 200 body to the permit", async () => {
    const srv = await stubServer(() => ({
      status: 200,
      body: {
        granted: true,
        permit: {
          id: "permit-1",
          contract_revision: 1,
          branch: "agent/issue-5",
          head: "cafef00d",
          issued_at: "2026-07-10T00:00:00Z",
          finding_ids: ["f1", "f2"],
          completion_scope: {},
        },
      },
    }));
    try {
      const out = await clientFor(srv.url).requestCompletionPermit("run-1", {
        contractRevision: 1,
        branch: "agent/issue-5",
        head: "cafef00d",
      });
      assert.strictEqual(out.granted, true);
      assert.ok(out.permit, "a granted decision carries the permit");
      assert.strictEqual(out.permit!.id, "permit-1");
      assert.strictEqual(out.permit!.contractRevision, 1);
      assert.deepStrictEqual(out.permit!.findingIds, ["f1", "f2"]);
      assert.deepStrictEqual(out.permit!.completionScope, {});
      const req = srv.requests.at(-1)!;
      assert.match(req.path ?? "", /\/api\/worker\/runs\/run-1\/completion\/permit$/);
      assert.strictEqual(req.body.contract_revision, 1, "the frozen revision rides the permit request");
      assert.strictEqual(req.body.head, "cafef00d");
    } finally {
      await srv.close();
    }
  });

  for (const scope of [
    { deferred: [{ milestone_id: "m2", title: "Deferred integration", reason: "Later" }] },
    { accepted: [{ id: "m2.c1", milestone_id: "m2", text: "Integration check", reason: "Waived" }] },
    {},
  ]) {
    it("issue3089 permit mapper preserves explicit scope " + JSON.stringify(scope), async () => {
      const srv = await stubServer(() => ({ status: 200, body: {
        granted: true, permit: {
          id: "p3089", contract_revision: 2, branch: "agent/issue-3089", head: "cafef00d",
          issued_at: "2026-10-17T00:00:00Z", finding_ids: [], completion_scope: scope,
        },
      } }));
      try {
        const out = await clientFor(srv.url).requestCompletionPermit("run-1", {
          contractRevision: 2, branch: "agent/issue-3089", head: "cafef00d",
        });
        assert.equal(out.granted, true);
        assert.deepEqual((out.permit as unknown as { completionScope?: unknown })?.completionScope, scope,
          "issue3089 raw permit scope survives WorkerClient mapping, including explicit empty scope");
      } finally { await srv.close(); }
    });
  }

  it("requestCompletionPermit maps a DENIED 200 body without throwing", async () => {
    // Every denial is a NON-TERMINAL 200 body (granted:false + deny_reason), never a 4xx — the
    // caller reworks/holds on the reason rather than treating it as a transport error.
    const srv = await stubServer(() => ({
      status: 200,
      body: { granted: false, deny_reason: "missing_milestones", unmet: ["m1", "m2"] },
    }));
    try {
      const out = await clientFor(srv.url).requestCompletionPermit("run-1", {
        contractRevision: 1,
        branch: "agent/issue-5",
        head: "cafef00d",
      });
      assert.strictEqual(out.granted, false, "a denial is granted:false, not a throw");
      assert.strictEqual(out.denyReason, "missing_milestones");
      assert.deepStrictEqual(out.unmet, ["m1", "m2"]);
      assert.strictEqual(out.permit, undefined, "a denial carries no permit");
    } finally {
      await srv.close();
    }
  });
});

describe("W1 account boundary deferral", () => {
  it("recognises only the typed RequestError 409 JSON object", () => {
    const body = JSON.stringify({ error: "private body", reason: "codex_account_unavailable" });
    assert.equal(codexDeferralReason(new RequestError("POST", "/x", 409, body)), "account_unavailable");
    for (const error of [
      new Error(body),
      new RequestError("POST", "/x", 400, body),
      new RequestError("POST", "/x", 500, body),
      new RequestError("POST", "/x", 409, "codex_account_unavailable"),
      new RequestError("POST", "/x", 409, JSON.stringify(["codex_account_unavailable"])),
      new RequestError("POST", "/x", 409, "null"),
      new RequestError("POST", "/x", 409, JSON.stringify({ reason: "account_unavailable" })),
      new RequestError("POST", "/x", 409, JSON.stringify({ error: "codex_account_unavailable" })),
    ]) assert.equal(codexDeferralReason(error), undefined);
  });
});

// Issue #1766: the typed 409 vault_locked reply on the Codex credential routes.
describe("codexDeferralReason", () => {
  const locked = JSON.stringify({ error: "codex credential vault is locked; retry after unlock", reason: "vault_locked" });
  it("returns vault_locked for a 409 RequestError whose JSON body carries reason vault_locked", () => {
    assert.equal(codexDeferralReason(new RequestError("POST", "/api/worker/runs/r/codex/refresh", 409, locked)), "vault_locked");
  });
  it("returns undefined for another 409 reason, a 500, a non-JSON body, a non-object body and a non-RequestError", () => {
    const cases: unknown[] = [
      new RequestError("POST", "/p", 409, JSON.stringify({ reason: "refresh_contended" })),
      new RequestError("POST", "/p", 409, JSON.stringify({ error: "vault_locked" })),
      new RequestError("POST", "/p", 500, locked),
      new RequestError("POST", "/p", 409, "vault_locked"),
      new RequestError("POST", "/p", 409, ""),
      new RequestError("POST", "/p", 409, JSON.stringify(["vault_locked"])),
      new RequestError("POST", "/p", 409, "null"),
      new Error(`POST /p returned 409: ${locked}`),
      { status: 409, body: locked },
      undefined,
    ];
    for (const err of cases) assert.equal(codexDeferralReason(err), undefined, String(err));
  });
});


describe("Codex success body byte cap (#2232 M1)", () => {
  const limit = 65_536;
  const expected = { authMode: "subscription", chatgptAccountId: "verified-account", minimumGeneration: 3 } as const;
  const req = { capability: "fixture-cap", operation_id: "fixture-operation", observed_generation: 3 };
  const encoder = new TextEncoder();

  for (const route of ["release", "refresh"] as const) {
    const envelope = {
      auth_mode: "subscription",
      access_token: "secret-canary-€😀",
      generation: 4,
      chatgpt_account_id: "verified-account",
      chatgpt_plan_type: null,
      ...(route === "refresh" ? { outcome: "advanced" } : {}),
    };
    const json = JSON.stringify(envelope);
    const prefix = encoder.encode(json + " ".repeat(limit - encoder.encode(json).byteLength));
    const request = (client = newClient(), signal?: AbortSignal) => route === "release"
      ? client.releaseCodex("subscription-run", req, expected, signal)
      : client.refreshCodex("subscription-run", req, expected, signal);
    const check = (kind: CodexRequestFailure["kind"]) => (err: unknown) => {
      assert.ok(err instanceof CodexRequestFailure);
      assert.equal(err.kind, kind);
      assert.equal(codexRefreshFailure(err), kind === "response" ? "refused" : kind === "parent_abort" ? "cancelled" : "ambiguous");
      assert.doesNotMatch(err.message + err.stack, /secret-canary|fixture-cap|fixture-operation|cleanup-canary/);
      assert.equal(err.cause, undefined);
      return true;
    };

    // Zero highWaterMark makes each pull a reader request, with no speculative prefetch.
    function controlled(chunks: Uint8Array[], cleanup?: "reject" | "throw", readFault = false) {
      const stats = { reads: 0, cancels: 0, releases: 0 };
      let index = 0;
      const stream = new ReadableStream<Uint8Array>({
        pull(controller) {
          if (index < chunks.length) controller.enqueue(chunks[index++]!);
          else if (readFault) controller.error(new Error("secret-canary"));
          else controller.close();
        },
      }, { highWaterMark: 0 });
      const getReader = stream.getReader.bind(stream);
      Object.defineProperty(stream, "getReader", { value: () => {
        const reader = getReader();
        const read = reader.read.bind(reader);
        const cancel = reader.cancel.bind(reader);
        const release = reader.releaseLock.bind(reader);
        reader.read = () => { stats.reads++; return read(); };
        reader.cancel = () => {
          stats.cancels++;
          if (cleanup === "throw") throw new Error("cleanup-canary");
          const result = cancel();
          return cleanup === "reject" ? result.then(() => { throw new Error("cleanup-canary"); }) : result;
        };
        reader.releaseLock = () => {
          stats.releases++;
          release();
          if (cleanup) throw new Error("cleanup-canary");
        };
        return reader;
      } });
      return { stream, stats };
    }

    for (const singleChunk of [true, false]) {
      for (const contentLength of [undefined, "1", "999999"]) {
        it(`${route} accepts exactly 65536 bytes through EOF (${singleChunk ? "single chunk" : "split UTF-8"}, Content-Length ${contentLength})`, async () => {
          const original = globalThis.fetch;
          // Split both multibyte codepoints across chunks; the byte cap includes whitespace.
          const euro = prefix.indexOf(0xe2);
          const emoji = prefix.indexOf(0xf0);
          const chunks = singleChunk ? [prefix] : [prefix.subarray(0, euro + 1), prefix.subarray(euro + 1, emoji + 2), prefix.subarray(emoji + 2)];
          const { stream, stats } = controlled(chunks);
          try {
            globalThis.fetch = async () => new Response(stream, {
              headers: contentLength === undefined ? {} : { "Content-Length": contentLength },
            });
            assert.deepStrictEqual(await request(), envelope);
            assert.equal(stats.reads, chunks.length + 1, "must read EOF at the exact limit");
            assert.equal(stats.releases, 1);
            assert.equal(stream.locked, false);
          } finally {
            globalThis.fetch = original;
          }
        });
      }
    }

    it(`${route} refuses a complete valid 65537-byte body`, async () => {
      const original = globalThis.fetch;
      const oversized = encoder.encode(json + " ".repeat(limit + 1 - encoder.encode(json).byteLength));
      assert.equal(oversized.byteLength, limit + 1);
      assert.deepStrictEqual(JSON.parse(new TextDecoder().decode(oversized)), envelope);
      const { stream, stats } = controlled([oversized]);
      try {
        globalThis.fetch = async () => new Response(stream);
        await assert.rejects(request(), check("response"));
        assert.deepStrictEqual(stats, { reads: 1, cancels: 1, releases: 1 });
        assert.equal(stream.locked, false);
      } finally {
        globalThis.fetch = original;
      }
    });

    for (const split of [false, true]) {
      for (const cleanup of [undefined, "reject", "throw"] as const) {
        it(`${route} refuses 65537 bytes (${split ? "valid prefix then byte" : "single chunk"}, cleanup ${cleanup})`, async () => {
          const original = globalThis.fetch;
          const oversized = encoder.encode(json + " ".repeat(limit + 1 - encoder.encode(json).byteLength));
          const chunks = split ? [prefix, encoder.encode(" "), encoder.encode("secret-canary-later")] : [oversized, encoder.encode("secret-canary-later")];
          const { stream, stats } = controlled(chunks, cleanup);
          try {
            globalThis.fetch = async () => new Response(stream, { headers: { "Content-Length": "1" } });
            await assert.rejects(request(), check("response"));
            assert.equal(stats.reads, split ? 2 : 1, "no request after the overflowing chunk");
            assert.equal(stats.cancels, 1);
            assert.equal(stats.releases, 1);
            assert.equal(stream.locked, false);
          } finally {
            globalThis.fetch = original;
          }
        });
      }
    }

    it(`${route} counts UTF-8 bytes rather than decoded characters`, async () => {
      const original = globalThis.fetch;
      const text = JSON.stringify({ ...envelope, access_token: "secret-canary-" + "€".repeat(22_000) });
      assert.ok(text.length < limit);
      const bytes = encoder.encode(text);
      assert.ok(bytes.byteLength > limit);
      const { stream, stats } = controlled([bytes.subarray(0, 100), bytes.subarray(100), encoder.encode("later")]);
      try {
        globalThis.fetch = async () => new Response(stream);
        await assert.rejects(request(), check("response"));
        assert.deepStrictEqual(stats, { reads: 2, cancels: 1, releases: 1 });
      } finally {
        globalThis.fetch = original;
      }
    });

    it(`${route} preserves transport on a partial-body read fault despite cleanup rejection`, async () => {
      const original = globalThis.fetch;
      const { stream, stats } = controlled([encoder.encode('{"access_token":"secret-canary')], "reject", true);
      try {
        globalThis.fetch = async () => new Response(stream);
        await assert.rejects(request(), check("transport"));
        assert.deepStrictEqual(stats, { reads: 2, cancels: 1, releases: 1 });
        assert.equal(stream.locked, false);
      } finally {
        globalThis.fetch = original;
      }
    });

    for (const body of [null, "", "secret-canary-malformed"]) {
      it(`${route} keeps ${body === null ? "missing" : body === "" ? "empty" : "malformed"} body classification`, async () => {
        const original = globalThis.fetch;
        try {
          globalThis.fetch = async () => new Response(body);
          await assert.rejects(request(), check(body ? "response" : "transport"));
        } finally {
          globalThis.fetch = original;
        }
      });
    }

    for (const cancellation of ["deadline", "parent", "both"] as const) {
      it(`${route} classifies ${cancellation} during a stalled partial success body`, async () => {
        const original = globalThis.fetch;
        const parent = new AbortController();
        let reads = 0;
        let stalled!: () => void;
        const reading = new Promise<void>((resolve) => { stalled = resolve; });
        let passedSignal: AbortSignal | undefined;
        let stream: ReadableStream<Uint8Array> | undefined;
        const client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
          codexHTTPTimeoutMs: cancellation === "parent" ? 1_000 : 40,
        });
        try {
          globalThis.fetch = async (_input, init) => {
            const signal = init?.signal;
            assert.ok(signal);
            passedSignal = signal;
            stream = new ReadableStream<Uint8Array>({
              start(controller) {
                signal.addEventListener("abort", () => {
                  if (cancellation === "both") parent.abort(new Error("secret-canary"));
                  controller.error(new Error("secret-canary"));
                }, { once: true });
              },
              pull(controller) {
                reads++;
                if (reads === 1) controller.enqueue(encoder.encode('{"access_token":"secret-canary'));
                else stalled();
              },
            }, { highWaterMark: 0 });
            return new Response(stream);
          };
          const result = request(client, parent.signal);
          const rejection = assert.rejects(result, check(cancellation === "deadline" ? "http_timeout" : "parent_abort"));
          await reading;
          assert.equal(passedSignal?.aborted, false, "headers and partial body arrive before cancellation");
          if (cancellation === "parent") parent.abort(new Error("secret-canary"));
          await rejection;
          assert.equal(passedSignal?.aborted, true);
          assert.equal(reads, 2);
          assert.equal(stream?.locked, false);
        } finally {
          globalThis.fetch = original;
        }
      });
    }
  }
});

describe("#2493 interrupted refusal body", () => {
  it("real HTTP interrupted409 release is definite while refresh is transport ambiguous", async () => {
    const api = new FakeApi("interrupted-body-worker");
    const url = await api.listen();
    const client = new WorkerClient(url, "interrupted-body-worker", "test", nullLogger());
    api.codexReleaseSequences.set("run", [{ status: 409, drop: true }]);
    api.codexRefreshSequences.set("run", [{ status: 409, drop: true }]);
    try {
      await assert.rejects(client.releaseCodex("run", { capability: "fixture-cap" }, { authMode: "api_key" }), err => {
        assert.ok(err instanceof RequestError);
        assert.equal(err.status, 409);
        assert.equal(err.body, "");
        assert.equal(codexDeferralReason(err), undefined);
        return true;
      });
      await assert.rejects(client.refreshCodex("run",
        { capability: "fixture-cap", operation_id: "op", observed_generation: 3 },
        { authMode: "subscription", chatgptAccountId: "verified-account" }), err => {
        assert.equal((err as { kind?: string }).kind, "transport");
        return true;
      });
      assert.deepEqual(api.codexRequests.map(r => r.operation), ["release", "refresh"]);
    } finally { await api.close(); }
  });

  it("received409 retains definite release refusal, refresh remains ambiguous", async () => {
    const original = globalThis.fetch;
    const client = newClient();
    let calls = 0;
    try {
      globalThis.fetch = async () => {
        calls++;
        return new Response(new ReadableStream({ start(c) { c.error(new Error("private-canary")); } }), { status: 409 });
      };
      await assert.rejects(client.releaseCodex("run", { capability: "fixture-cap" }, { authMode: "api_key" }), err => {
        assert.ok(err instanceof RequestError, "received409 release must remain RequestError");
        assert.equal(err.status, 409);
        assert.equal(err.body, "");
        assert.equal(codexDeferralReason(err), undefined);
        return true;
      });
      assert.equal(calls, 1, "one release attempt");
      await assert.rejects(client.refreshCodex("run", { capability: "fixture-cap", operation_id: "op", observed_generation: 3 },
        { authMode: "subscription", chatgptAccountId: "verified-account" }), err => {
        assert.ok(err instanceof CodexRequestFailure);
        assert.equal(err.kind, "transport");
        return true;
      });
    } finally { globalThis.fetch = original; }
  });
});

describe("M2 secret-free WorkerClient refresh failure classification", () => {
  it("distinguishes local and received malformed replies from transport and lost body", async () => {
    const original = globalThis.fetch;
    const client = newClient();
    const req = { capability: "fixture-cap", operation_id: "fixture-operation", observed_generation: 3 };
    const expected = { authMode: "subscription" as const, chatgptAccountId: "verified-account" };
    const check = (kind: string) => (err: unknown) => {
      assert.ok(err instanceof CodexRequestFailure);
      assert.equal(err.kind, kind);
      assert.doesNotMatch(err.message, /secret-canary|fixture-cap|fixture-operation/);
      assert.equal(err.cause, undefined);
      return true;
    };
    try {
      globalThis.fetch = async () => { throw new Error("secret-canary"); };
      await assert.rejects(client.refreshCodex("subscription-run", { ...req, observed_generation: -1 }, expected), check("local"));
      await assert.rejects(client.refreshCodex("subscription-run", req, expected), check("transport"));
      globalThis.fetch = async () => new Response(new ReadableStream({ start(c) { c.error(new Error("secret-canary")); } }));
      await assert.rejects(client.refreshCodex("subscription-run", req, expected), check("transport"));
      globalThis.fetch = async () => new Response("");
      await assert.rejects(client.refreshCodex("subscription-run", req, expected), check("transport"));
      const circular = { ...req } as typeof req & { self?: unknown };
      circular.self = circular;
      let sends = 0;
      globalThis.fetch = async () => { sends++; throw new Error("secret-canary"); };
      await assert.rejects(client.refreshCodex("subscription-run", circular, expected), check("local"));
      assert.equal(sends, 0);
      globalThis.fetch = async () => new Response("secret-canary");
      await assert.rejects(client.refreshCodex("subscription-run", req, expected), check("response"));
      const abort = new AbortController();
      abort.abort(new Error("secret-canary"));
      globalThis.fetch = async () => { throw new Error("secret-canary"); };
      await assert.rejects(client.refreshCodex("subscription-run", req, expected, abort.signal), check("parent_abort"));
    } finally {
      globalThis.fetch = original;
    }
  });
});

describe("M2 API refresh wire classification", () => {
  for (const [body, result] of [
    [{ error: "codex refresh is contended; retry" }, "contended"],
    [{ error: "codex credential is not available" }, "unavailable"],
    [{ error: "codex refresh is unavailable" }, "unavailable"],
    [{ reason: "refresh_contended" }, "refused"],
    [{ reason: "refresh_unknown" }, "refused"],
    [{ error: "codex refresh is contended; retry", extra: true }, "refused"],
    [{ error: "codex refresh is unavailable", extra: true }, "refused"],
  ] as const) {
    it(`classifies ${JSON.stringify(body)} as ${result}`, () => {
      assert.equal(codexRefreshFailure(new RequestError("POST", "/fixture", 409, JSON.stringify(body))), result);
    });
  }
});

describe("3282 state and wall refusal historical projections", () => {
  for (const count of [0, 1, -1, 0.5, Number.MAX_SAFE_INTEGER + 1]) it(`3282 validated count ${count} and used wall roundtrip`, async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: {
      status: "running", completion_attempts: count, budget_used_seconds: 23.5,
    } }));
    const c = newClient();
    const ack = await c.reportState("run-1", { status: "running" });
    const expected = Number.isSafeInteger(count) && count >= 0 ? count : undefined;
    assert.equal(ack.completionAttempts, expected);
    assert.equal(ack.budgetUsedSeconds, 23.5);
    api.setWallParkResponse("running", 409, { total: 100, used: 23.5, completionAttempts: count });
    const refusal = await c.reportWallPark("run-1", { head: "", published: false });
    assert.equal(refusal.completionAttempts, expected);
    assert.equal(refusal.budgetUsedSeconds, 23.5);
  });

  for (const used of [-1, null, "1"]) it(`3282 rejects invalid used time ${used}`, async () => {
    api.sendRawState("run-1", 200, JSON.stringify({ run: { status: "running", budget_used_seconds: used } }));
    assert.equal((await newClient().reportState("run-1", { status: "running" })).budgetUsedSeconds, undefined);
  });
});


it("3282 raw wall refusal preserves negative numeric used time", async () => {
  api.setWallParkResponse("running", 409, { total: 100, used: -1 });
  const refusal = await newClient().reportWallPark("run-1", { head: "", published: false });
  assert.equal(refusal.budgetUsedSeconds, -1);
});

// ── Issue #5162: the typed unresolved-terminal error, the ACK evidence and the dispatch guard ─────────
//
// A fake transport answers every request and counts the ones that reach it, so "zero transport calls"
// is the transport's own count, never an inference. Registration is answered by the same fake so each
// send branch sees the negotiated features it gates on.

const GUARD_RUN = "0a1b2c3d-1111-4222-8333-444455556666";
const GUARD_WORKER = "9f8e7d6c-1111-4222-8333-444455556666";
const GUARD_NONCE = "guard-nonce-1";
const GUARD_SHA = "a".repeat(40);
/** Every protocol feature a `reportState` send branch gates on, so one registration reaches all of them. */
const GUARD_FEATURES: readonly string[] = [
  "claim_generation_fence", "credential_switch_apply_v1", "codex_credential_switch_apply_v1", "credential_switch_hold",
  "refresh_publication_context_v1", "recovery_cause_codex_idle_stall_v1", "recovery_cause_retained_recovery_exhausted",
  "recovery_cause_anthropic_spend_limit", "worker_memory_pressure_v1", "clarification_revision_settlement_v1",
  "followup_finalize_admission_v1", "plan_approval_expiry_v1", "plan_revision_retry_v1",
];

interface GuardHarness {
  client: WorkerClient;
  calls: Array<{ path: string; body: Record<string, unknown> | null }>;
  sleeps: number[];
  lines: Array<{ level: string; msg: string }>;
}

async function guardHarness(opts: {
  answer?: (call: number, path: string) => Response | Promise<Response>;
  capabilities?: string[];
  features?: readonly string[];
  onSleep?: () => void;
} = {}): Promise<GuardHarness> {
  const calls: GuardHarness["calls"] = [];
  const sleeps: number[] = [];
  const { logger, lines } = recordingLogger();
  const client = new WorkerClient("http://guard.test", TOKEN, "0.1.0-test", logger, {
    fetch: (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const apiPath = new URL(String(input)).pathname;
      if (apiPath === "/api/worker/register")
        return Response.json({ worker_id: GUARD_WORKER, register_nonce: GUARD_NONCE, protocol_features: opts.features ?? GUARD_FEATURES });
      calls.push({ path: apiPath, body: init?.body === undefined ? null : JSON.parse(String(init.body)) as Record<string, unknown> });
      return opts.answer ? opts.answer(calls.length, apiPath) : Response.json({ run: { id: GUARD_RUN, status: "running" } });
    }) as typeof fetch,
    sleep: async (ms) => { sleeps.push(ms); opts.onSleep?.(); },
    terminalRetrySchedule: [1, 1, 1],
  });
  await client.register("guard-worker", undefined, 1, undefined, opts.capabilities);
  return { client, calls, sleeps, lines: lines as GuardHarness["lines"] };
}

const settleResult = <T>(pending: Promise<T>) =>
  pending.then((value): { value: T } => ({ value }), (error: unknown): { error: unknown } => ({ error }));

describe("issue #5162: the typed unresolved-terminal error", () => {
  it("carries fixed text and a typed code, is not a RequestError, and is never transient", () => {
    const err = new TerminalReportUnresolvedError("messages_pending");
    assert.equal(err.message, "terminal report refused; outcome unresolved");
    assert.equal(err.name, "TerminalReportUnresolvedError");
    assert.equal(err.refusal, "messages_pending");
    assert.equal(new TerminalReportUnresolvedError().refusal, undefined);
    assert.equal(err instanceof RequestError, false);
    assert.equal(isTransient(err), false, "a refused terminal is final: never retried or slept on");
  });
});

describe("issue #5162: what stateAckEvidence exposes about a /state acknowledgement", () => {
  const body = (extra: Record<string, unknown>) => ({ run: { id: GUARD_RUN, status: "completed" }, ...extra });
  for (const [name, answer, expected] of [
    ["a plain 200", () => Response.json(body({})), { applied: true, runId: GUARD_RUN, explicitUnapplied: false, malformedApplied: false }],
    ["a 200 carrying applied:false (ack.applied stays true: it is the HTTP status)",
      () => Response.json(body({ applied: false })), { applied: true, runId: GUARD_RUN, explicitUnapplied: true, malformedApplied: false }],
    ["a 200 whose applied is not a boolean", () => Response.json(body({ applied: "false" })),
      { applied: true, runId: GUARD_RUN, explicitUnapplied: false, malformedApplied: true }],
    ["a 200 whose applied is null", () => Response.json(body({ applied: null })),
      { applied: true, runId: GUARD_RUN, explicitUnapplied: false, malformedApplied: true }],
    ["a 409", () => Response.json(body({ applied: false }), { status: 409 }),
      { applied: false, runId: GUARD_RUN, explicitUnapplied: false, malformedApplied: false }],
    ["the unmodelled 2xx, which carries no run id", () => new Response(null, { status: 204 }),
      { applied: true, runId: undefined, explicitUnapplied: false, malformedApplied: false }],
  ] as const) {
    it(name, async () => {
      const h = await guardHarness({ answer: answer });
      const ack = await h.client.reportState(GUARD_RUN, { status: "completed", claim_generation: 3 });
      assert.deepEqual({ applied: ack.applied, runId: ack.runId, ...stateAckEvidence(ack) }, expected);
    });
  }

  it("isResponseBodyOverflow recognizes an overflowing acknowledgement and nothing else", async () => {
    const h = await guardHarness({ answer: () => Response.json({ run: { id: GUARD_RUN, status: "completed", issue_description: "x".repeat(6 * 1024 * 1024) } }) });
    const failure = await settleResult(h.client.reportState(GUARD_RUN, { status: "completed", claim_generation: 3 }));
    assert.ok("error" in failure);
    assert.equal(isResponseBodyOverflow(failure.error), true);
    assert.equal(isTransient(failure.error), false);
    assert.equal(isResponseBodyOverflow(new Error("response body exceeds 1 bytes")), false);
    assert.equal(isResponseBodyOverflow(new RequestError("POST", "/x", 500, "")), false);
    assert.equal(isResponseBodyOverflow(undefined), false);
  });
});

describe("issue #5162: a 4xx whose text says terminal", () => {
  it("is logged as an unapplied acknowledgement and still returned as {applied:false, status:undefined}", async () => {
    const h = await guardHarness({ answer: () => Response.json({ error: "run is already terminal" }, { status: 422 }) });
    const ack = await h.client.reportState(GUARD_RUN, { status: "failed", claim_generation: 3 });
    assert.deepEqual(ack, { applied: false, status: undefined });
    assert.equal(h.calls.length, 1, "free text is never retried");
    const messages = h.lines.map(l => l.msg);
    assert.ok(messages.includes("state report refused with terminal text; returning an unapplied acknowledgement"), messages.join(" | "));
    assert.equal(messages.some(m => m.includes("treating as success")), false, "free text never reads as success");
  });
});

describe("issue #5162: the recovery release dispatch guard", () => {
  it("UnjournaledSelectionVeto is never transient", () => {
    assert.equal(isTransient(new UnjournaledSelectionVeto()), false);
  });

  it("a guard that flips after its entry call stops a budgeted release before the deferred raceIO transport call", async (t) => {
    const h = await guardHarness();
    const budget = new MaintenanceBudget(600_000);
    t.after(() => budget.dispose());
    let invocations = 0;
    // The first (entry) call passes; the latch lands before the deferred raceIO callback runs its own call.
    const guard = (): void => { if (invocations++ >= 1) throw new UnjournaledSelectionVeto(); };
    const outcome = await MaintenanceBudget.run(budget, () =>
      settleResult(withReleaseDispatchGuard(guard, () => h.client.releaseRecoveryCustody(GUARD_RUN, 3))));
    assert.ok("error" in outcome && outcome.error instanceof UnjournaledSelectionVeto, JSON.stringify(outcome));
    assert.equal(invocations, 2, "the guard ran at entry and again in the deferred callback");
    assert.equal(h.calls.length, 0, "no transport call after the latch");
  });

  it("a guard that never flips lets the budgeted release through once", async (t) => {
    const h = await guardHarness({ answer: () => Response.json({ run_id: GUARD_RUN, generation: 3, released: true, holds_released: 1 }) });
    const budget = new MaintenanceBudget(600_000);
    t.after(() => budget.dispose());
    await MaintenanceBudget.run(budget, () =>
      withReleaseDispatchGuard(() => {}, () => h.client.releaseRecoveryCustody(GUARD_RUN, 3)));
    assert.equal(h.calls.length, 1);
  });
});

describe("issue #5162: the /state dispatch guard", () => {
  const failedBody = { status: "failed", claim_generation: 3 } as PlanCrossCheckStateRequest;

  it("a guard that flips after the call starts stops a budgeted send before the deferred raceIO transport call", async (t) => {
    const h = await guardHarness();
    const budget = new MaintenanceBudget(600_000);
    t.after(() => budget.dispose());
    const error = new TerminalReportUnresolvedError("not_applied");
    let latched = false;
    const outcome = await MaintenanceBudget.run(budget, async () => {
      const sending = h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } });
      // The call has started and `raceIO` has only scheduled its action; the latch lands in that interval.
      latched = true;
      return settleResult(sending);
    });
    assert.ok("error" in outcome && outcome.error === error, "the typed error, unchanged");
    assert.equal(h.calls.length, 0, "no transport call after the latch");
  });

  it("the same guard that never flips lets the budgeted send through once", async (t) => {
    const h = await guardHarness();
    const budget = new MaintenanceBudget(600_000);
    t.after(() => budget.dispose());
    await MaintenanceBudget.run(budget, () => h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => {} }));
    assert.equal(h.calls.length, 1);
  });

  it("a guard that already refuses stops a send with no budget before any transport call", async () => {
    const h = await guardHarness();
    const error = new TerminalReportUnresolvedError("messages_pending");
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { throw error; } }));
    assert.ok("error" in outcome && outcome.error === error);
    assert.equal(h.calls.length, 0);
  });

  it("a guard that stays open changes nothing on the wire without a budget", async () => {
    const guarded = await guardHarness();
    const plain = await guardHarness();
    await guarded.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => {} });
    await plain.client.reportState(GUARD_RUN, failedBody);
    assert.equal(plain.calls.length, 1);
    assert.deepEqual(guarded.calls, plain.calls);
  });

  const SEND_BRANCHES: Array<{ name: string; body: Record<string, unknown>; options?: Record<string, unknown>; capabilities?: string[] }> = [
    { name: "iteration cancellation", body: { status: "failed", failure_reason: "run cancelled", claim_generation: 3 }, options: { iterationCancellation: true } },
    { name: "credential switch uncertain", body: { status: "credential_switch_uncertain", claim_generation: 3, op_id: "op-1" } },
    { name: "Codex credential switch failed", body: { status: "credential_switch_failed", claim_generation: 3, op_id: "op-1" },
      capabilities: ["credential_switch_v1", "codex_credential_switch_v1"] },
    { name: "retained handoff", body: { status: "running", claim_generation: 3, require_no_switch_pending: true } },
    { name: "source publication", body: { status: "completed", claim_generation: 3, branch: "agent/issue-1", mr_iid: 7,
      source_publication: { version: 1, published_head: GUARD_SHA, non_closing: false } } },
    { name: "Codex idle park", body: { status: "recovery_wait", recovery_cause: "codex_idle_stall", claim_generation: 3, provider_progress_turns: 1 } },
    { name: "publication park", body: { status: "recovery_wait", recovery_cause: "forge_unreachable", recovery_phase: "publication",
      publication_surface: "git", publication_step: "push", claim_generation: 3 } },
    { name: "retained recovery park", body: { status: "recovery_wait", recovery_cause: "retained_recovery_exhausted", claim_generation: 3 } },
    { name: "spend limit park", body: { status: "recovery_wait", recovery_cause: "anthropic_spend_limit", claim_generation: 3 } },
    { name: "memory pressure park", body: { status: "recovery_wait", recovery_cause: "worker_memory_pressure", register_nonce: GUARD_NONCE,
      claim_generation: 3, memory_episode: 1 } },
    { name: "credential switch hold", body: { status: "credential_switch_held", claim_generation: 3 } },
    { name: "clarification settlement", body: { status: "clarification_settled", claim_generation: 3,
      clarification_settlement: { question_id: "q-1", revision_input_id: 2, gate_revision: 4 } } },
    { name: "follow-up finalize", body: { status: "followup_finalize", claim_generation: 3, followup_park_seq: 5 } },
    { name: "plan approval expiry", body: { status: "plan_approval_expired", claim_generation: 3, plan_approval_expiry: { gate_revision: 4 },
      messages_through_seq: 0 } },
    { name: "revision source", body: { status: "awaiting_approval", claim_generation: 3, expected_gate_revision: 4 } },
    { name: "guarded question", body: { status: "awaiting_input", claim_generation: 3, require_running: true, open_question_id: "q-1" } },
    { name: "default send", body: { status: "failed", claim_generation: 3 } },
  ];
  for (const branch of SEND_BRANCHES) {
    const send = (h: GuardHarness, dispatchGuard?: () => void) => h.client.reportState(GUARD_RUN, branch.body as unknown as PlanCrossCheckStateRequest,
      undefined, { ...branch.options, ...(dispatchGuard ? { dispatchGuard } : {}) });

    it(`${branch.name}: a refusing guard sends nothing and surfaces the typed error unchanged`, async () => {
      const h = await guardHarness({ capabilities: branch.capabilities });
      const error = new TerminalReportUnresolvedError("not_applied");
      let consulted = 0;
      const outcome = await settleResult(send(h, () => { consulted++; throw error; }));
      assert.ok("error" in outcome && outcome.error === error, "not rewrapped, retried or replaced");
      assert.ok(consulted >= 1);
      assert.equal(h.calls.length, 0);
    });

    it(`${branch.name}: without a refusing guard the same call reaches the transport once, byte-identical with or without a guard`, async () => {
      const plain = await guardHarness({ capabilities: branch.capabilities });
      const guarded = await guardHarness({ capabilities: branch.capabilities });
      await send(plain).catch(() => undefined);
      await send(guarded, () => {}).catch(() => undefined);
      assert.equal(plain.calls.length, 1, "the branch was entered and sent (a zero above is not vacuous)");
      assert.equal(plain.calls[0]?.body?.status, branch.body.status);
      assert.deepEqual(guarded.calls, plain.calls);
    });
  }

  it("every send variant of one report is guarded: a latch set after the strict-decode refusal stops the resend", async () => {
    let latched = false;
    const error = new TerminalReportUnresolvedError("not_applied");
    const h = await guardHarness({ capabilities: [], answer: () => { latched = true; return Response.json({ error: "invalid request body" }, { status: 400 }); } });
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } }));
    assert.ok("error" in outcome && outcome.error === error, "the typed error, not the refusal");
    assert.equal(h.calls.length, 1, "the generation-stripped resend never reaches the transport");
  });

  it("without a guard the strict-decode fallback still sends twice, the second without claim_generation", async () => {
    const h = await guardHarness({ capabilities: [], answer: (n) => n === 1
      ? Response.json({ error: "invalid request body" }, { status: 400 }) : Response.json({ run: { id: GUARD_RUN, status: "failed" } }) });
    await h.client.reportState(GUARD_RUN, failedBody);
    assert.equal(h.calls.length, 2);
    assert.equal(h.calls[0]?.body?.claim_generation, 3);
    assert.equal(h.calls[1]?.body?.claim_generation, undefined);
  });

  it("the evidence-free resend of an advisory-evidence report is guarded too", async () => {
    let latched = false;
    const error = new TerminalReportUnresolvedError("not_applied");
    const h = await guardHarness({ features: [...GUARD_FEATURES, "capability_inference_evidence_v1"],
      answer: () => { latched = true; return Response.json({ error: "invalid request body" }, { status: 400 }); } });
    const body = { status: "running", claim_generation: 3,
      capability_inference_evidence: { jvm: { triggers: [{ path: "pom.xml", reason: "jvm_manifest" }], truncated: false } } } as PlanCrossCheckStateRequest;
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, body, undefined, { dispatchGuard: () => { if (latched) throw error; } }));
    assert.ok("error" in outcome && outcome.error === error);
    assert.equal(h.calls.length, 1, "the compatibility variant never reaches the transport");
    assert.ok(h.calls[0]?.body && "capability_inference_evidence" in h.calls[0].body, "the first send carried the evidence");
  });

  it("the evidence-stripped resend of a retained recovery park is guarded too (control: unguarded, it resends once)", async () => {
    const body = { status: "recovery_wait", recovery_cause: "retained_recovery_exhausted", claim_generation: 3,
      recovery_detail_reason: "proof_unavailable" } as PlanCrossCheckStateRequest;
    const strict = () => Response.json({ error: "invalid request body" }, { status: 400 });

    let latched = false;
    const error = new TerminalReportUnresolvedError("not_applied");
    const h = await guardHarness({ answer: () => { latched = true; return strict(); } });
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, body, undefined, { dispatchGuard: () => { if (latched) throw error; } }));
    assert.ok("error" in outcome && outcome.error === error, "the typed error, not the decode refusal");
    assert.equal(h.calls.length, 1, "the evidence-stripped resend never reaches the transport");
    assert.equal(h.calls[0]?.body?.recovery_detail_reason, "proof_unavailable", "the first send carried the evidence");

    const control = await guardHarness({ answer: (n) => n === 1 ? strict() : Response.json({ run: { id: GUARD_RUN, status: "recovery_wait" } }) });
    await control.client.reportState(GUARD_RUN, body);
    assert.equal(control.calls.length, 2, "the resend is real, so the zero above is not vacuous");
    assert.equal(control.calls[1]?.body?.recovery_detail_reason, undefined);
  });

  it("a guard throw is not retried: no sleep and no retry log (control: a transient answer is retried without a guard)", async () => {
    const error = new TerminalReportUnresolvedError("not_applied");
    const refused = await guardHarness();
    const outcome = await settleResult(refused.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { throw error; } }));
    assert.ok("error" in outcome && outcome.error === error);
    assert.deepEqual(refused.sleeps, []);
    assert.equal(refused.lines.some(l => l.msg === "state report failed, retrying"), false);
    assert.equal(refused.calls.length, 0);

    const control = await guardHarness({ answer: (n) => n === 1 ? Response.json({ error: "down" }, { status: 503 }) : Response.json({ run: { id: GUARD_RUN, status: "failed" } }) });
    await control.client.reportState(GUARD_RUN, failedBody);
    assert.equal(control.calls.length, 2);
    assert.deepEqual(control.sleeps, [1]);
  });

  it("a latch set during the retry sleep of a transient answer stops the retry: one sleep, one retry log, one send", async () => {
    let latched = false;
    const error = new TerminalReportUnresolvedError("not_applied");
    const h = await guardHarness({ answer: () => Response.json({ error: "down" }, { status: 503 }), onSleep: () => { latched = true; } });
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } }));
    assert.ok("error" in outcome && outcome.error === error);
    assert.equal(h.calls.length, 1);
    assert.deepEqual(h.sleeps, [1], "the sleep before the guarded attempt is the only one");
    assert.equal(h.lines.filter(l => l.msg === "state report failed, retrying").length, 1, "no retry log follows the guard throw");
  });

  // An earlier attempt of the same call may have reached the api, so several branches rewrap a LATER definite
  // refusal as "outcome uncertain". The latch is not an api answer: it must surface as the typed error, and the
  // only wire is what was sent before it. Each control drops the guard to show the rewrap is real for that branch.
  const asBody = (body: Record<string, unknown>) => body as unknown as PlanCrossCheckStateRequest;
  const down = () => Response.json({ error: "down" }, { status: 503 });
  const strict = () => Response.json({ error: "invalid request body" }, { status: 400 });
  const advisory = { jvm: { triggers: [{ path: "pom.xml", reason: "jvm_manifest" }], truncated: false } };
  const withAdvisory = [...GUARD_FEATURES, "capability_inference_evidence_v1"];

  const AFTER_TRANSIENT_ANSWERS: Array<{ name: string; body: Record<string, unknown>; uncertain: RegExp }> = [
    { name: "spend limit park", body: { status: "recovery_wait", recovery_cause: "anthropic_spend_limit", claim_generation: 3 },
      uncertain: /^spend-limit park outcome uncertain$/ },
    { name: "plan approval expiry", body: { status: "plan_approval_expired", claim_generation: 3, plan_approval_expiry: { gate_revision: 4 }, messages_through_seq: 0 },
      uncertain: /^plan approval expiry outcome uncertain$/ },
  ];
  for (const branch of AFTER_TRANSIENT_ANSWERS) {
    it(`${branch.name}: a latch during the second retry sleep after two transient answers surfaces the typed error, not "outcome uncertain"`, async () => {
      const error = new TerminalReportUnresolvedError("not_applied");
      let latched = false;
      let sleeping = 0;
      const h = await guardHarness({ answer: down, onSleep: () => { if (++sleeping === 2) latched = true; } });
      const outcome = await settleResult(h.client.reportState(GUARD_RUN, asBody(branch.body), undefined, { dispatchGuard: () => { if (latched) throw error; } }));
      assert.ok("error" in outcome && outcome.error instanceof TerminalReportUnresolvedError && outcome.error === error, "the typed error, unchanged");
      assert.equal(h.calls.length, 2, "no wire after the latch");
      assert.deepEqual(h.sleeps, [1, 1]);
    });

    it(`${branch.name}: control: without a guard the same transient answers still end as "outcome uncertain" after the whole schedule`, async () => {
      const h = await guardHarness({ answer: down });
      const outcome = await settleResult(h.client.reportState(GUARD_RUN, asBody(branch.body)));
      assert.ok("error" in outcome && outcome.error instanceof Error && !(outcome.error instanceof TerminalReportUnresolvedError) &&
        branch.uncertain.test(outcome.error.message), "error" in outcome ? String(outcome.error) : "resolved");
      assert.ok("error" in outcome && (outcome.error as Error).cause instanceof RequestError);
      assert.equal(h.calls.length, 4);
    });
  }

  // One transient answer, then a strict-decode refusal (ambiguity plus a definite refusal), then the resend that
  // the refusal selects is stopped by a latch that landed when the refusal was answered.
  const REFUSED_THEN_RESEND: Array<{ name: string; body: Record<string, unknown>; uncertain: RegExp }> = [
    { name: "retained recovery park", body: { status: "recovery_wait", recovery_cause: "retained_recovery_exhausted", claim_generation: 3, recovery_detail_reason: "proof_unavailable" },
      uncertain: /^retained recovery park outcome uncertain$/ },
    { name: "Codex idle park", body: { status: "recovery_wait", recovery_cause: "codex_idle_stall", claim_generation: 3, provider_progress_turns: 1, capability_inference_evidence: advisory },
      uncertain: /^Codex idle park outcome uncertain$/ },
    { name: "publication park", body: { status: "recovery_wait", recovery_cause: "forge_unreachable", recovery_phase: "publication", publication_surface: "git",
      publication_step: "push", claim_generation: 3, capability_inference_evidence: advisory },
      uncertain: /^publication park outcome uncertain$/ },
  ];
  for (const branch of REFUSED_THEN_RESEND) {
    it(`${branch.name}: a latch landing with the strict-decode refusal that follows a transient answer surfaces the typed error, not "outcome uncertain"`, async () => {
      const error = new TerminalReportUnresolvedError("not_applied");
      let latched = false;
      const h = await guardHarness({ features: withAdvisory, answer: (n) => {
        if (n === 1) return down();
        latched = true;
        return strict();
      } });
      const outcome = await settleResult(h.client.reportState(GUARD_RUN, asBody(branch.body), undefined, { dispatchGuard: () => { if (latched) throw error; } }));
      assert.ok("error" in outcome && outcome.error instanceof TerminalReportUnresolvedError && outcome.error === error, "the typed error, unchanged");
      assert.equal(h.calls.length, 2, "the resend the refusal selects never reaches the transport");
      assert.deepEqual(h.sleeps, [1]);
    });

    it(`${branch.name}: control: without a guard the same answers still end as "outcome uncertain" after the resend`, async () => {
      const h = await guardHarness({ features: withAdvisory, answer: (n) => n === 1 ? down() : strict() });
      const outcome = await settleResult(h.client.reportState(GUARD_RUN, asBody(branch.body)));
      assert.ok("error" in outcome && outcome.error instanceof Error && !(outcome.error instanceof TerminalReportUnresolvedError) &&
        branch.uncertain.test(outcome.error.message), "error" in outcome ? String(outcome.error) : "resolved");
      assert.ok("error" in outcome && (outcome.error as Error).cause instanceof RequestError);
      assert.equal(h.calls.length, 3, "the resend is real, so the guarded run's two calls are not vacuous");
    });
  }

  it("a guard that already refuses is consulted before the rpcAttempts charge; one that flips later pays the charged unit and still sends nothing", async (t) => {
    const charged: string[] = [];
    const original = MaintenanceResources.consumeIfActive.bind(MaintenanceResources);
    t.mock.method(MaintenanceResources, "consumeIfActive", (resource: Parameters<typeof original>[0], amount: number) => {
      charged.push(resource);
      original(resource, amount);
    });
    const error = new TerminalReportUnresolvedError("not_applied");

    const refused = await guardHarness();
    charged.length = 0;
    const early = await settleResult(refused.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { throw error; } }));
    assert.ok("error" in early && early.error === error);
    assert.equal(refused.calls.length, 0);
    assert.deepEqual(charged.filter(r => r === "rpcAttempts"), [], "a refusal at entry charges nothing");

    const flipped = await guardHarness();
    const budget = new MaintenanceBudget(600_000);
    t.after(() => budget.dispose());
    charged.length = 0;
    let latched = false;
    const late = await MaintenanceBudget.run(budget, async () => {
      const pending = flipped.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } });
      latched = true;
      return settleResult(pending);
    });
    assert.ok("error" in late && late.error === error, "the deferred dispatch is refused with the typed error");
    assert.equal(flipped.calls.length, 0);
    assert.equal(charged.filter(r => r === "rpcAttempts").length, 1, "the unit charged before the latch is consumed, nothing more");
  });

  it("a latch that lands between the entry check and the unbudgeted dispatch still stops the send", async (t) => {
    const h = await guardHarness();
    const error = new TerminalReportUnresolvedError("not_applied");
    let latched = false;
    const original = MaintenanceResources.consumeIfActive.bind(MaintenanceResources);
    // The rpcAttempts charge is the only code that runs between the entry check and the transport call.
    t.mock.method(MaintenanceResources, "consumeIfActive", (resource: Parameters<typeof original>[0], amount: number) => {
      if (resource === "rpcAttempts") latched = true;
      original(resource, amount);
    });
    const outcome = await settleResult(h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } }));
    assert.ok("error" in outcome && outcome.error === error);
    assert.equal(h.calls.length, 0);
  });

  it("the same latch is honoured on the pass-owned dispatch", async (t) => {
    const h = await guardHarness();
    const error = new TerminalReportUnresolvedError("not_applied");
    let latched = false;
    const original = MaintenanceResources.consumeIfActive.bind(MaintenanceResources);
    t.mock.method(MaintenanceResources, "consumeIfActive", (resource: Parameters<typeof original>[0], amount: number) => {
      if (resource === "rpcAttempts") latched = true;
      original(resource, amount);
    });
    const outcome = await MaintenanceBudget.runOwned(new AbortController().signal, () =>
      settleResult(h.client.reportState(GUARD_RUN, failedBody, undefined, { dispatchGuard: () => { if (latched) throw error; } })));
    assert.ok("error" in outcome && outcome.error === error);
    assert.equal(h.calls.length, 0);
  });
});

describe("issue #5162: the dispatch guard on the gate-state variants", () => {
  const GATE_FEATURES = [...GUARD_FEATURES, "gate_revision_v1"];
  const DIGEST = "b".repeat(64);
  const GATES: Array<{ name: string; call: (c: WorkerClient, opts: { dispatchGuard?: () => void }) => Promise<unknown> }> = [
    { name: "checked plan state", call: (c, o) =>
      c.reportPlanCrossCheckGateState(GUARD_RUN, { status: "running", claim_generation: 3 } as PlanCrossCheckStateRequest, undefined, o) },
    { name: "semantic plan state", call: (c, o) =>
      c.reportSemanticPlanGateState(GUARD_RUN,
        { status: "running", claim_generation: 3, candidate_digest: DIGEST } as PlanCrossCheckStateRequest, undefined, o) },
  ];

  for (const g of GATES) {
    it(`${g.name}: a latch set during the transient-retry backoff stops the retry: the typed error, one request`, async () => {
      let latched = false;
      const error = new TerminalReportUnresolvedError("not_applied");
      const h = await guardHarness({
        features: GATE_FEATURES,
        answer: () => Response.json({ error: "down" }, { status: 503 }),
        onSleep: () => { latched = true; },
      });
      const outcome = await settleResult(g.call(h.client, { dispatchGuard: () => { if (latched) throw error; } }));
      assert.ok("error" in outcome && outcome.error === error, "the typed error, unchanged");
      assert.equal(h.calls.length, 1, "exactly one request reached the wire");
      assert.ok(h.sleeps.length >= 1, "the latch landed during a real backoff");
    });

    it(`${g.name}: a guard that already refuses dispatches nothing`, async () => {
      const error = new TerminalReportUnresolvedError("not_applied");
      const h = await guardHarness({ features: GATE_FEATURES });
      const outcome = await settleResult(g.call(h.client, { dispatchGuard: () => { throw error; } }));
      assert.ok("error" in outcome && outcome.error === error);
      assert.equal(h.calls.length, 0);
    });
  }
});

describe("issue #5162: the park and hold dispatch guard", () => {
  const STALE_FREE = { head: "abc123", claimGeneration: 3 };
  const HOLD_UNRESOLVED = { outcome: "unknown", detail: "terminal report refused; outcome unresolved" };
  type Opts = { dispatchGuard?: () => void };
  const CASES: Array<{
    name: string;
    call: (c: WorkerClient, opts: Opts) => Promise<unknown>;
    expect: (outcome: { value: unknown } | { error: unknown }, error: Error) => void;
    /** A VALID success body for this endpoint, and the exact result the client must decode from it. */
    answer: () => Response;
    success: unknown;
  }> = [
    { name: "wall park", call: (c, o) => c.reportWallPark(GUARD_RUN, { ...STALE_FREE, published: false }, undefined, o),
      expect: (r, e) => assert.ok("error" in r && r.error === e, "the typed error propagates"),
      answer: () => Response.json({ run: { id: GUARD_RUN, status: "running" } }), success: { applied: true, status: "running" } },
    { name: "completion hold", call: (c, o) => c.requestCompletionHold(GUARD_RUN, STALE_FREE, undefined, o),
      expect: (r, e) => assert.ok("error" in r && r.error === e, "the typed error propagates"),
      answer: () => Response.json({ run: { id: GUARD_RUN, status: "running" } }), success: { status: "running" } },
    { name: "iteration park", call: (c, o) => c.reportIterationPark(GUARD_RUN, { claim_generation: 3, iteration_count: 5, max_iterations: 5, head: "abc123", published: false }, undefined, o),
      expect: r => assert.deepEqual("value" in r ? r.value : r, { outcome: "unknown" }),
      answer: () => Response.json({ applied: true, status: "paused", hold_reason: "iteration_budget_exhausted", claim_generation: 3 }),
      success: { outcome: "parked" } },
    { name: "worker pause", call: (c, o) => c.requestWorkerPause(GUARD_RUN, 3, undefined, o),
      expect: r => assert.ok("error" in r && r.error instanceof RequestError && r.error.status === 0 && r.error.body === "worker pause transport failed"),
      answer: () => Response.json({ applied: true, run: { id: GUARD_RUN, status: "running" } }), success: { status: "running", applied: true } },
    { name: "phase-switch hold", call: (c, o) => c.requestPhaseSwitchHold(GUARD_RUN, { ...STALE_FREE, phase: "plan" }, undefined, o),
      expect: r => assert.deepEqual("value" in r ? r.value : r, HOLD_UNRESOLVED),
      answer: () => Response.json({ run: { id: GUARD_RUN, status: "paused", hold_reason: "phase_switch_unavailable" } }), success: { outcome: "held", status: "paused" } },
    { name: "base-attestation hold", call: (c, o) => c.requestBaseAttestationHold(GUARD_RUN, STALE_FREE, undefined, o),
      expect: r => assert.deepEqual("value" in r ? r.value : r, HOLD_UNRESOLVED),
      answer: () => Response.json({ run: { id: GUARD_RUN, status: "paused", hold_reason: "base_attestation_missing" } }), success: { outcome: "held", status: "paused" } },
    { name: "repo-agent-source hold", call: (c, o) => c.requestRepoAgentSourceHold(GUARD_RUN, { commit: "abc123", claimGeneration: 3 }, undefined, o),
      expect: r => assert.deepEqual("value" in r ? r.value : r, HOLD_UNRESOLVED),
      answer: () => Response.json({ run: { id: GUARD_RUN, status: "paused", hold_reason: "repo_agent_source_unavailable" } }), success: { outcome: "held", status: "paused" } },
  ];

  for (const c of CASES) {
    it(`${c.name}: a guard that flips after the call starts stops the deferred dispatch, with the method's own refusal shape`, async (t) => {
      const h = await guardHarness();
      const budget = new MaintenanceBudget(600_000);
      t.after(() => budget.dispose());
      const error = new TerminalReportUnresolvedError("not_applied");
      let latched = false;
      const outcome = await MaintenanceBudget.run(budget, async () => {
        const pending = c.call(h.client, { dispatchGuard: () => { if (latched) throw error; } });
        // `raceIO` has scheduled its action and nothing earlier awaits: the latch lands before it runs.
        latched = true;
        return settleResult(pending);
      });
      assert.equal(h.calls.length, 0, "zero transport calls");
      c.expect(outcome, error);
    });

    it(`${c.name}: without a latch the same budgeted call makes exactly one transport call`, async (t) => {
      const h = await guardHarness({ answer: c.answer });
      const budget = new MaintenanceBudget(600_000);
      t.after(() => budget.dispose());
      const outcome = await MaintenanceBudget.run(budget, () => settleResult(c.call(h.client, { dispatchGuard: () => {} })));
      assert.deepEqual(outcome, { value: c.success }, "the endpoint's exact success result");
      assert.equal(h.calls.length, 1);
    });

    it(`${c.name}: a guard that already refuses dispatches nothing without a budget`, async () => {
      const h = await guardHarness();
      const error = new TerminalReportUnresolvedError("not_applied");
      c.expect(await settleResult(c.call(h.client, { dispatchGuard: () => { throw error; } })), error);
      assert.equal(h.calls.length, 0);
    });

    it(`${c.name}: with no options the wire is the same single call`, async () => {
      const h = await guardHarness({ answer: c.answer });
      const outcome = await settleResult(c.call(h.client, {}));
      assert.deepEqual(outcome, { value: c.success }, "the endpoint's exact success result");
      assert.equal(h.calls.length, 1);
    });
  }
});
