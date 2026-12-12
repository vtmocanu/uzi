import { assertNoTtlOverrides } from "./codex-no-ttl-overrides.js";
import { assertNoNativeServers } from "./codex-no-native-servers.js";
import { acquireCodexOperationScope, codexOperationAuthorityIdentity } from "../src/codex-operation-scope.js";
import { AdmissionClock, flushUntil } from "./operation-admission-clock.js";
import type { CodexOperationRequest } from "../src/protocol.js";
import { describe, it } from "node:test";
import { ownedSummaryHarnesses } from "../src/codex/summary-ownership.js";
import assert from "node:assert/strict";

import {
  CodexAdviceHarness,
  CodexAdviceError,
  type CodexAdviceHarnessOptions,
  type CodexAdviceLaunchResult,
  type CodexAdviceLaunchSpec,
  type LaunchAdviceRootSeam,
} from "../src/codex/codex-advice-harness.js";
import type { CodexProviderConfig } from "../src/codex/codex-harness.js";
import type { AdviceRequest, AdviceResultPolicy } from "../src/harness.js";
import { CodexTransportError, type CodexNotification, type CodexTransport } from "../src/codex/transport.js";
import type { CodexAdviceHarnessFactory } from "../src/codex/codex-executor.js";
import type { Logger } from "../src/log.js";
import { runReadOnlyModelPass } from "../src/model-pass.js";
import { RequestError } from "../src/client.js";
import { SummaryRunner, type IntentSummaryInput } from "../src/summary-runner.js";
import { testOwnedPassHomeRoot } from "./teardown-fixtures.js";
import { CodexAdviceCredentialBridge, CODEX_PRODUCTION_PROVIDER, makeCodexAdviceHarness, makeProductionCodexAdviceHarnessFactory } from "../src/codex/codex-executor.js";
import { selectCodexBinding } from "../src/codex/select.js";
import type { AdviceUsageSnapshot } from "../src/harness.js";
import {
  CODEX_PROVIDER_FIRST_RESPONSE_MS,
  createCodexAppServerAuth,
  type CodexAppServerAuthSession,
} from "../src/codex/appserver-auth.js";

// PRD #1171 (M3, milestone 3) — the Codex TOOL-LESS, isolated advice pass, driven with an
// in-memory transport and scripted app-server frames (NO real Codex process). Every
// external effect is an injected seam; there is NO registry and NO broker in this lane, so
// the model has NO tool surface (the advice ceiling).

const provider: CodexProviderConfig = {
  name: "openai",
  baseUrl: "http://127.0.0.1:9/v1",
  envKey: "OPENAI_API_KEY",
  model: "gpt-6-astra",
};

const noopLog: Logger = {
  debug() {},
  info() {},
  warn() {},
  error() {},
  addSecret() {},
  removeSecret() {},
  child() {
    return noopLog;
  },
};

function defaultResponder(method: string): unknown {
  if (method === "thread/start") return { thread: { id: "th-1" } };
  if (method === "turn/start") return { turn: { id: "tn-1" } };
  return {};
}

function authResponder(method: string, params: unknown): unknown {
  if (method === "initialize") {
    return { userAgent: "codex/0.153.2", codexHome: "/owned/codex", platformFamily: "unix", platformOs: "linux" };
  }
  if (method === "account/login/start") {
    return { type: (params as { type?: unknown } | undefined)?.type };
  }
  return defaultResponder(method);
}

/** A scriptable in-memory {@link CodexTransport}: request/respond/notify calls are
 *  captured, requests answer from an injected responder, and `notifications()` drains a
 *  queue the test pre-loads via {@link FakeTransport.push} / {@link FakeTransport.end}. */
class FakeTransport implements CodexTransport {
  requests: { method: string; params: unknown }[] = [];
  responses: { requestId: number | string; response: unknown }[] = [];
  notifies: { method: string; params: unknown }[] = [];
  closes = 0;

  private readonly queue: CodexNotification[] = [];
  private ended = false;
  private waiter: ((r: IteratorResult<CodexNotification>) => void) | undefined;
  private consumed = false;
  private closedFlag = false;
  private interceptor?: (note: CodexNotification, frameBytes: number) => boolean;
  onRespond?: (requestId: number | string, response: unknown) => void;
  onClose?: () => void;

  constructor(private readonly responder: (method: string, params: unknown) => unknown = defaultResponder) {}

  push(note: CodexNotification): this {
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      w({ value: note, done: false });
    } else {
      this.queue.push(note);
    }
    return this;
  }

  emitServerRequest(note: CodexNotification): boolean {
    const requestId = note.kind === "activity" ? note.requestId : undefined;
    const frameBytes = Buffer.byteLength(JSON.stringify({ id: requestId, method: note.method, params: note.params }), "utf8");
    if (this.interceptor?.(note, frameBytes)) return true;
    this.push(note);
    return false;
  }

  end(): this {
    this.ended = true;
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      w({ value: undefined, done: true });
    }
    return this;
  }

  request<T = unknown>(method: string, params?: unknown): Promise<T> {
    this.requests.push({ method, params });
    return Promise.resolve(this.responder(method, params) as T);
  }

  notify(method: string, params?: unknown): void {
    this.notifies.push({ method, params });
  }

  respond(
    requestId: number | string,
    response: { readonly result: unknown } | { readonly error: { readonly code: number; readonly message: string } },
  ): void {
    // Mirror the real transport's closed-guard: a respond after close throws, so a refuse
    // that races a torn-down transport exercises refuseServerRequest's guard.
    if (this.closedFlag) throw new Error("codex transport is closed");
    this.responses.push({ requestId, response });
    this.onRespond?.(requestId, response);
  }

  installServerRequestInterceptor(interceptor: (note: CodexNotification, frameBytes: number) => boolean): () => void {
    if (this.interceptor !== undefined) throw new Error("interceptor already installed");
    this.interceptor = interceptor;
    return () => {
      if (this.interceptor === interceptor) this.interceptor = undefined;
    };
  }

  notifications(): AsyncIterableIterator<CodexNotification> {
    if (this.consumed) throw new Error("notifications() is single-consumer");
    this.consumed = true;
    const next = (): Promise<IteratorResult<CodexNotification>> =>
      new Promise((resolve) => {
        const q = this.queue.shift();
        if (q !== undefined) {
          resolve({ value: q, done: false });
          return;
        }
        if (this.ended) {
          resolve({ value: undefined, done: true });
          return;
        }
        this.waiter = resolve;
      });
    return {
      next,
      return: () => Promise.resolve({ value: undefined, done: true }),
      [Symbol.asyncIterator]() {
        return this;
      },
    };
  }

  close(): Promise<void> {
    this.closes += 1;
    this.closedFlag = true;
    this.onClose?.();
    return Promise.resolve();
  }
}

// --- notification builders (the app-server wire vocabulary, per the M0 fixtures) -----

function threadStarted(threadId = "th-1"): CodexNotification {
  return { kind: "thread_started", method: "thread/started", threadId, params: { thread: { id: threadId } } };
}

function turnStarted(threadId = "th-1", turnId = "tn-1"): CodexNotification {
  return { kind: "turn_started", method: "turn/started", threadId, turnId, params: { threadId, turn: { id: turnId } } };
}

function turnCompleted(status = "completed", usage?: unknown, threadId = "th-1", turnId = "tn-1"): CodexNotification {
  const turn: Record<string, unknown> = { id: turnId, status };
  if (usage !== undefined) turn.usage = usage;
  return { kind: "turn_completed", method: "turn/completed", threadId, turnId, status, params: { threadId, turn } };
}

function agentMessage(text: string, threadId = "th-1"): CodexNotification {
  return { kind: "activity", method: "item/completed", params: { threadId, item: { type: "agentMessage", text } } };
}

/** PRD #1534: a decoded provider `ErrorNotification` (method "error"), bound to the ACTIVE
 *  advice turn. The advice FakeTransport's defaultResponder assigns thread id "th-1" and turn
 *  id "tn-1", so these defaults match the active identity the harness binds on. The pushed note
 *  is the typed shape the transport hands the harness; `params.error` mirrors the raw provider
 *  payload (codexErrorInfo + any extra raw fields), read through the same path as production. */
function codexError(
  codexErrorInfo: unknown,
  opts: { willRetry?: boolean; extraError?: Record<string, unknown>; threadId?: string; turnId?: string } = {},
): CodexNotification {
  const willRetry = opts.willRetry ?? false;
  const threadId = opts.threadId ?? "th-1";
  const turnId = opts.turnId ?? "tn-1";
  const error: Record<string, unknown> = { codexErrorInfo, ...opts.extraError };
  return { kind: "codex_error", method: "error", threadId, turnId, willRetry, params: { error, willRetry, threadId, turnId } };
}

/** A failed `turn/completed` carrying a terminal `turn.error.codexErrorInfo` FALLBACK — the
 *  base `turnCompleted` builder never sets `turn.error`, so this hand-builds the note. */
function turnCompletedWithError(codexErrorInfo: unknown, threadId = "th-1", turnId = "tn-1"): CodexNotification {
  return {
    kind: "turn_completed",
    method: "turn/completed",
    threadId,
    turnId,
    status: "failed",
    params: { threadId, turn: { id: turnId, status: "failed", error: { codexErrorInfo } } },
  };
}

function toolCall(requestId: number, tool: string, args: unknown, threadId = "th-1"): CodexNotification {
  return {
    kind: "activity",
    method: "item/tool/call",
    requestId,
    params: { threadId, turnId: "tn-1", callId: "c1", tool, arguments: args, namespace: null },
  };
}

// --- request + harness builders -----------------------------------------------------

function makeAdviceRequest(overrides: Partial<AdviceRequest> = {}): AdviceRequest {
  return {
    label: "review",
    systemPrompt: "you are the reviewer",
    prompt: "review this",
    model: "gpt-6-astra",
    output: { kind: "text" },
    signal: new AbortController().signal,
    timeoutMs: 5000,
    ...overrides,
  };
}

/** A policy that never throws — records the terminal context so a test can inspect it. */
function recordingPolicy(): { policy: AdviceResultPolicy; seen: { isError: boolean }[] } {
  const seen: { isError: boolean }[] = [];
  return { policy: { onTerminal: (_t, ctx) => seen.push({ isError: ctx.isError }) }, seen };
}

const noThrowPolicy: AdviceResultPolicy = { onTerminal: () => {} };

interface Bits {
  harness: CodexAdviceHarness;
  transport: FakeTransport;
  launchSpecs: CodexAdviceLaunchSpec[];
  disposeCalls: () => number;
}

function makeHarness(
  opts: {
    operationScope?: CodexAdviceHarnessOptions["operationScope"];
    admissionReporter?: import("../src/codex/admission-signal.js").CodexAdmissionReporter;
    transport?: FakeTransport;
    credentialValue?: string;
    cwd?: string;
    provider?: CodexProviderConfig;
    appServerAuth?: CodexAppServerAuthSession;
    dispose?: () => Promise<void>;
    disposeThrows?: boolean;
    log?: Logger;
    authMode?: "subscription" | "api_key" | "provider";
    now?: () => Date;
  } = {},
): Bits {
  const transport = opts.transport ?? new FakeTransport();
  const launchSpecs: CodexAdviceLaunchSpec[] = [];
  let disposeCalls = 0;
  const launchRoot: LaunchAdviceRootSeam = async (spec): Promise<CodexAdviceLaunchResult> => {
    launchSpecs.push(spec);
    return {
      transport,
      cwd: opts.cwd ?? "/isolated/advice-home/work",
      dispose: async () => {
        disposeCalls += 1;
        await opts.dispose?.();
        if (opts.disposeThrows) throw new Error("dispose boom");
      },
    };
  };
  const harness = new CodexAdviceHarness({
    admissionReporter: opts.admissionReporter,
    operationScope: opts.operationScope,
    launchRoot,
    provider: opts.provider ?? provider,
    appServerAuth: opts.appServerAuth,
    credentialValue: opts.credentialValue,
    ...(opts.authMode ? { authMode: opts.authMode } : {}),
    ...(opts.now ? { now: opts.now } : {}),
    log: opts.log ?? noopLog,
  });
  return { harness, transport, launchSpecs, disposeCalls: () => disposeCalls };
}

describe("CodexAdviceHarness: initial provider response deadline", () => {
  for (const control of ["timeout", "native", "cancel", "response", "late", "terminal", "outer"] as const) {
    it(`handles ${control} after ACK`, async t => {
      t.mock.timers.enable({ apis: ["setTimeout"] });
      const bits = makeHarness({ authMode: control === "native" ? "api_key" : "provider" });
      const controller = new AbortController();
      let failure: unknown;
      let settled = false;
      // "outer": the advice request's own timeout is earlier than the provider allowance.
      const timeoutMs = control === "outer" ? 60_000 : 10 * CODEX_PROVIDER_FIRST_RESPONSE_MS;
      const pending = bits.harness.run(makeAdviceRequest({ signal: controller.signal, timeoutMs }), noThrowPolicy)
        .catch(error => { failure = error; }).finally(() => { settled = true; });
      const flush = async (): Promise<void> => { for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve)); };
      try {
        await flush();
        assert.ok(bits.transport.requests.some(r => r.method === "turn/start"));
        if (control === "cancel") controller.abort();
        if (control === "response") bits.transport.push({ kind: "activity", method: "item/agentMessage/delta",
          params: { threadId: "th-1", turnId: "tn-1", delta: "hello" } });
        if (control === "terminal") bits.transport.push(turnCompleted());
        await flush();
        // Past the 10 s local setup budget: a silent provider is still within its own allowance.
        t.mock.timers.tick(11_000);
        await flush();
        if (control === "late") bits.transport.push({ kind: "activity", method: "item/agentMessage/delta",
          params: { threadId: "th-1", turnId: "tn-1", delta: "late" } });
        await flush();
        if (control === "timeout" || control === "outer") assert.equal(settled, false, "setup budget does not bound the first response");
        t.mock.timers.tick(CODEX_PROVIDER_FIRST_RESPONSE_MS);
        await flush();
        if (control === "timeout") {
          assert.equal(settled, true);
          assert.ok(failure instanceof CodexTransportError);
          assert.equal(failure.failure.category, "timeout");
          assert.equal(failure.failure.message, "codex provider initial response deadline exceeded");
          assert.equal(bits.transport.closes > 0, true);
          assert.equal(bits.disposeCalls(), 1);
        } else if (control === "outer") {
          assert.equal(settled, true);
          assert.ok(!(failure instanceof CodexTransportError), "the earlier advice timeout keeps its own outcome");
          assert.match(String((failure as Error)?.message), /model call exceeded 60000ms/);
        } else if (control !== "cancel") {
          assert.equal(failure, undefined);
          assert.equal(settled, control === "terminal");
          if (!settled) { bits.transport.push(turnCompleted()); await pending; assert.equal(failure, undefined); }
        } else {
          assert.equal(settled, true);
          assert.ok(!(failure instanceof CodexTransportError));
        }
      } finally { controller.abort(); await pending; }
    });
  }
});

// --- tests --------------------------------------------------------------------------

describe("admission observation on advice dispatch", () => {
  it("allocates before turn/start and reports retry/final errors without changing final cause", async t => {
    const { CodexAdmissionReporter } = await import("../src/codex/admission-signal.js");
    const sent: import("../src/codex/admission-signal.js").AdmissionSignal[] = [];
    const reporter = new CodexAdmissionReporter(7, () => true, async body => { sent.push(body); return 204; });
    let attemptId: string | undefined;
    const begin = reporter.begin.bind(reporter);
    t.mock.method(reporter, "begin", (thread: string) => {
      const attempt = begin(thread); attemptId = attempt.id; return attempt;
    });
    const transport = new FakeTransport(method => {
      if (method === "turn/start") assert.match(attemptId!, /^[0-9a-f-]{36}$/);
      return defaultResponder(method);
    });
    const { harness } = makeHarness({ transport, admissionReporter: reporter });
    transport.push(codexError("unauthorized"))
      .push(codexError("rateLimitExceeded", { willRetry: true }))
      .push(turnCompletedWithError("serverOverloaded")).end();
    try {
      const result = await harness.run(makeAdviceRequest(), noThrowPolicy);
      await new Promise<void>(resolve => setImmediate(resolve));
      assert.deepEqual(sent.map(b => b.class), ["rate_limit", "overload"]);
      assert.ok(sent.every(b => b.attempt_id === attemptId));
      assert.ok(result.end.kind === "terminal");
      assert.equal(result.end.terminal.failure?.materialize().failure.category, "authentication");
    } finally { reporter.seal(true); }
  });
});

describe("CodexAdviceHarness: kind + a text advice pass", () => {
  it("advertises kind codex", () => {
    assert.equal(makeHarness().harness.kind, "codex");
  });

  it("authenticates before thread/model work and admits only the narrow refresh bridge", async () => {
    const transport = new FakeTransport(authResponder);
    const appServerAuth = createCodexAppServerAuth({
      mode: "subscription",
      initial: { accessToken: "initial-access", accountId: "server-account" },
      bridge: {
        refresh: async () => ({ accessToken: "next-access", accountId: "server-account" }),
      },
    });
    const bits = makeHarness({ transport, appServerAuth });
    transport
      .push(threadStarted())
      .push({
        kind: "activity",
        method: "account/chatgptAuthTokens/refresh",
        requestId: 44,
        params: { reason: "unauthorized", previousAccountId: null },
      })
      .push(agentMessage("ok"))
      .push(turnCompleted("completed"))
      .end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

    assert.equal(result.text, "ok");
    assert.deepEqual(transport.requests.map((request) => request.method), [
      "initialize",
      "account/login/start",
      "thread/start",
      "turn/start",
    ]);
    assert.deepEqual(transport.notifies, [{ method: "initialized", params: undefined }]);
    assert.deepEqual(transport.responses, [{
      requestId: 44,
      response: {
        result: { accessToken: "next-access", chatgptAccountId: "server-account", chatgptPlanType: null },
      },
    }]);
  });

  it("pumps auth while turn/start is pending instead of deadlocking advice setup", async () => {
    let resolveTurn!: (value: unknown) => void;
    let transport!: FakeTransport;
    transport = new FakeTransport((method, params) => {
      if (method === "turn/start") {
        const pending = new Promise<unknown>((resolve) => {
          resolveTurn = resolve;
        });
        transport.emitServerRequest({
          kind: "activity",
          method: "account/chatgptAuthTokens/refresh",
          requestId: 45,
          params: { reason: "unauthorized", previousAccountId: null },
        });
        return pending;
      }
      return authResponder(method, params);
    });
    transport.onRespond = (requestId) => {
      if (requestId === 45) resolveTurn({ turn: { id: "tn-1" } });
    };
    const appServerAuth = createCodexAppServerAuth({
      mode: "subscription",
      initial: { accessToken: "initial-access", accountId: "server-account" },
      bridge: {
        refresh: async () => ({ accessToken: "next-access", accountId: "server-account" }),
      },
    });
    const bits = makeHarness({ transport, appServerAuth });
    transport.push(threadStarted()).push(agentMessage("ok")).push(turnCompleted("completed")).end();

    const result = await bits.harness.run(makeAdviceRequest({ timeoutMs: 500 }), noThrowPolicy);

    assert.equal(result.text, "ok");
    assert.equal(transport.responses.some((response) => response.requestId === 45), true);
  });

  it("withholds a same-chunk advice terminal until intercepted auth settles", async () => {
    let releaseRefresh!: (value: { accessToken: string; accountId: string }) => void;
    const heldRefresh = new Promise<{ accessToken: string; accountId: string }>((resolve) => {
      releaseRefresh = resolve;
    });
    let transport!: FakeTransport;
    transport = new FakeTransport((method, params) => {
      if (method === "turn/start") {
        queueMicrotask(() => {
          transport.emitServerRequest({
            kind: "activity",
            method: "account/chatgptAuthTokens/refresh",
            requestId: 46,
            params: { reason: "unauthorized", previousAccountId: null },
          });
          transport.push(turnCompleted("completed"));
        });
      }
      return authResponder(method, params);
    });
    const appServerAuth = createCodexAppServerAuth({
      mode: "subscription",
      initial: { accessToken: "initial-access", accountId: "server-account" },
      bridge: { refresh: () => heldRefresh },
    });
    const bits = makeHarness({ transport, appServerAuth });
    transport.push(threadStarted()).push(agentMessage("ok"));

    let settled = false;
    const resultPromise = bits.harness.run(makeAdviceRequest({ timeoutMs: 500 }), noThrowPolicy).finally(() => {
      settled = true;
    });
    await new Promise<void>((resolve) => setImmediate(resolve));
    assert.equal(settled, false, "advice terminal remains withheld while refresh is held");

    releaseRefresh({ accessToken: "next-access", accountId: "server-account" });
    const result = await resultPromise;
    assert.equal(result.text, "ok");
    assert.equal(transport.responses.some((response) => response.requestId === 46), true);
  });

  it("rejects simultaneous env credential and app-server auth", () => {
    const appServerAuth = createCodexAppServerAuth({ mode: "api_key", apiKey: "test-key" });
    assert.throws(
      () => makeHarness({ appServerAuth, credentialValue: "other-key" }),
      /conflicting authentication inputs/,
    );
  });

  for (const type of ["agentMessage", "assistantMessage", "agent_message"]) {
    it(`#2239 filters async question text for ${type}`, async () => {
      const bits = makeHarness();
      bits.transport.push(threadStarted()).push({
        kind: "activity", method: "item/completed",
        params: { threadId: "th-1", item: { type, text: "Choose validation",
          delivery: "async", questions: [{ title: "Which validation?", options: ["Focused", "Defer"] }] } },
      }).push({
        kind: "activity", method: "item/completed",
        params: { threadId: "th-1", item: { type, text: '{"verdict":' } },
      }).push({
        kind: "activity", method: "item/completed",
        params: { threadId: "th-1", item: { type, text: '"approve"}', delivery: "sync" } },
      }).push(turnCompleted("completed")).end();
      const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
      assert.equal(result.text, '{"verdict":"approve"}');
      assert.deepEqual(JSON.parse(result.text), { verdict: "approve" });
      assert.equal(result.end.kind, "terminal");
      assert.deepEqual(bits.transport.responses, []);
      assert.equal(bits.disposeCalls(), 1);
    });

    it(`#2239 preserves non-async delivery text unchanged and in order for ${type}`, async () => {
      const bits = makeHarness();
      bits.transport.push(threadStarted()).push({
        kind: "activity", method: "item/completed",
        params: { threadId: "th-1", item: { type, text: " absent " } },
      });
      for (const delivery of ["sync", "Async", "", null, false, 0]) {
        bits.transport.push({
          kind: "activity", method: "item/completed",
          params: { threadId: "th-1", item: { type, text: `[${JSON.stringify(delivery)}]\n`, delivery } },
        });
      }
      bits.transport.push(turnCompleted("completed")).end();
      const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
      assert.equal(result.text, ' absent ["sync"]\n["Async"]\n[""]\n[null]\n[false]\n[0]\n');
      assert.equal(result.end.kind, "terminal");
      assert.deepEqual(bits.transport.responses, []);
      assert.equal(bits.disposeCalls(), 1);
    });
  }

  it("accumulates assistant text and returns the terminal with turn-basis usage", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(turnStarted())
      .push(agentMessage("hello "))
      .push(agentMessage("world"))
      .push(turnCompleted("completed", { total_tokens: 12 }))
      .end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    assert.equal(result.text, "hello world");
    assert.equal(result.end.kind, "terminal");
    if (result.end.kind === "terminal") assert.equal(result.end.terminal.outcome, "success");
    // Usage basis "turn" (Codex declares turn usage; harness-contract.md §Accounting).
    assert.deepEqual(result.usage, { basis: "turn", tokens: {}, wire: { usage: { total_tokens: 12 } } });
    assert.equal(bits.disposeCalls(), 1, "the isolated HOME is disposed after settlement");
  });

  it("does not return a successful result before an already-started root disposal settles", async () => {
    let releaseDispose!: () => void;
    let markDisposeStarted!: () => void;
    let markFinalCleanupDrain!: () => void;
    let drains = 0;
    const disposeGate = new Promise<void>((resolve) => { releaseDispose = resolve; });
    const disposeStarted = new Promise<void>((resolve) => { markDisposeStarted = resolve; });
    const finalCleanupDrain = new Promise<void>((resolve) => { markFinalCleanupDrain = resolve; });
    const appServerAuth: CodexAppServerAuthSession = {
      mode: "api_key",
      authenticate: async () => {},
      handleServerRequest: async () => false,
      suspendRefreshAdmission: () => { throw new Error("unexpected auth suspension"); },
      settleReapedAuth: async () => {},
      closeAdmissionAndCancel: () => {},
      drainInterceptedRequests: async () => {
        drains += 1;
        if (drains === 2) markFinalCleanupDrain();
      },
    };
    const bits = makeHarness({
      appServerAuth,
      dispose: async () => {
        markDisposeStarted();
        await disposeGate;
      },
    });
    bits.transport
      .push(threadStarted())
      .push(turnStarted())
      .push(agentMessage("ok"))
      .push(turnCompleted("completed"))
      .end();

    let runSettled = false;
    const run = bits.harness.run(makeAdviceRequest(), noThrowPolicy).finally(() => {
      runSettled = true;
    });
    await disposeStarted;
    await finalCleanupDrain;
    await new Promise<void>((resolve) => setImmediate(resolve));
    assert.equal(runSettled, false, "run waits for the in-flight root disposer");

    releaseDispose();
    const result = await run;
    assert.equal(result.text, "ok");
    assert.equal(runSettled, true);
    assert.equal(bits.disposeCalls(), 1, "the root disposer runs exactly once");
  });

  it("no TTL overrides: turn/start carries the rendered prompt + model + effort", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnCompleted("completed")).end();
    await bits.harness.run(makeAdviceRequest({ effort: "high", prompt: "please review" }), noThrowPolicy);

    const start = bits.transport.requests.find((r) => r.method === "turn/start");
    assert.ok(start);
    assert.equal(bits.transport.requests.filter(r => r.method === "turn/start").length, 1);
    assertNoTtlOverrides(start.params, "advice turn full params");
    const threads = bits.transport.requests.filter(r => r.method === "thread/start");
    assert.equal(threads.length, 1);
    assert.equal((threads[0]!.params as Record<string, unknown>).model, "gpt-6-astra");
    assertNoTtlOverrides(threads[0]!.params, "advice start full params");
    const params = start.params as Record<string, unknown>;
    assert.deepEqual(params.environments, [], "the advice turn disables native execution environments");
    assert.deepEqual(params.input, [{ type: "text", text: "please review" }]);
    assert.equal(params.model, "gpt-6-astra");
    assert.equal(params.effort, "high");
    assert.equal(params.modelReasoningEffort, undefined, "only the actual app-server wire key is sent");
  });

  // PRD #3247 preservation (passes on the pre-change tree): no effort on the request, no wire key.
  it("turn/start omits the effort key when the request has no effort", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnCompleted("completed")).end();
    await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

    const start = bits.transport.requests.find((r) => r.method === "turn/start");
    assert.ok(start);
    assert.equal(Object.hasOwn(start.params as Record<string, unknown>, "effort"), false);
  });
});

describe("CodexAdviceHarness: policy timing", () => {
  it("invokes policy.onTerminal SYNCHRONOUSLY before iterator closure and HOME cleanup", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(agentMessage("hi"))
      .push(turnCompleted("completed", { total_tokens: 4 }))
      .push(agentMessage("MUST NOT BE READ")) // a trailing note must NOT be consumed
      .end();

    const order: string[] = [];
    const policy: AdviceResultPolicy = {
      onTerminal: (terminal, ctx) => {
        order.push("policy");
        // Ordering: the policy runs BEFORE the iterator/transport closes and BEFORE the
        // isolated HOME is disposed (mirror ClaudeAdviceHarness).
        assert.equal(bits.transport.closes, 0, "policy runs before iterator/transport closure");
        assert.equal(bits.disposeCalls(), 0, "policy runs before HOME cleanup");
        assert.equal(ctx.isError, false);
        assert.equal(terminal.outcome, "success");
      },
    };

    const result = await bits.harness.run(makeAdviceRequest(), policy);
    assert.deepEqual(order, ["policy"]);
    assert.equal(result.text, "hi", "the trailing post-terminal message was NOT consumed");
    assert.ok(bits.transport.closes >= 1, "the iterator/transport is closed after the policy");
    assert.equal(bits.disposeCalls(), 1, "the HOME is disposed after the policy");
  });

  it("a FAILED terminal → the policy sees isError; a non-throwing policy returns end:terminal(failed)", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnCompleted("failed")).end();
    const { policy, seen } = recordingPolicy();

    const result = await bits.harness.run(makeAdviceRequest(), policy);
    assert.deepEqual(seen, [{ isError: true }]);
    assert.equal(result.end.kind, "terminal");
    if (result.end.kind === "terminal") {
      assert.equal(result.end.terminal.outcome, "failed");
      // The deferred failure materializes the generic terminal exception, no invented category.
      const thrown = result.end.terminal.failure!.materialize();
      assert.equal(thrown.failure.category, "unknown");
      assert.match(thrown.failure.message, /codex advice turn failed: failed/);
    }
  });

  it("a THROWING policy (the default's shape) propagates out of run(), and the HOME is still disposed", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnCompleted("failed")).end();
    const policy: AdviceResultPolicy = {
      onTerminal: (_t, ctx) => {
        if (ctx.isError) throw new Error("review model call returned an error result");
      },
    };

    await assert.rejects(bits.harness.run(makeAdviceRequest(), policy), /review model call returned an error result/);
    assert.equal(bits.disposeCalls(), 1, "a policy throw does not skip HOME disposal");
  });
});

describe("CodexAdviceHarness: the advice ceiling without worker callbacks", () => {
  it("offers NO worker tool surface: a server→client request is refused fail-closed and runs nothing", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(toolCall(7, "Bash", { command: "rm -rf /" }))
      .push(turnCompleted("completed"))
      .end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    // There is no broker to route to: the request is answered with a JSON-RPC method error
    // and NO effect runs. That is the ceiling — the harness has no callback registry at all.
    assert.equal(bits.transport.responses.length, 1);
    const reply = bits.transport.responses[0]!;
    assert.equal(reply.requestId, 7);
    const response = reply.response as { error?: { code?: number; message?: string } };
    assert.ok(response.error, "the tool call was refused, never executed");
    assert.equal(response.error.code, -32601);
    assert.equal(response.error.message, "codex advice is tool-less");
    assert.equal(result.end.kind, "terminal");
  });

  it("#1566 refuses currentTime/read with the existing advice error", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push({
      kind: "activity", method: "currentTime/read", requestId: 18,
      params: { threadId: "th-1" },
    }).push(turnCompleted("completed")).end();
    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    assert.deepEqual(bits.transport.responses, [{
      requestId: 18,
      response: { error: { code: -32601, message: "codex advice is tool-less" } },
    }]);
    assert.equal(result.end.kind, "terminal");
  });

  it("thread/start pins untrusted project + doc_max 0, disables effectful native tools/agents/MCP, and never a hook-trust bypass", async () => {
    for (let invocation = 0; invocation < 2; invocation++) {
      const bits = makeHarness({ cwd: "/isolated/advice/proj" });
      bits.transport.push(threadStarted()).push(turnCompleted("completed")).end();
      await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

      const start = bits.transport.requests.find((r) => r.method === "thread/start");
      assert.ok(start);
      const params = start.params as Record<string, unknown>;
      const config = params.config as Record<string, unknown>;
      assert.equal(bits.transport.requests.filter(r => r.method === "thread/start").length, 1);
      assert.equal(params.model, "gpt-6-astra");
      assertNoTtlOverrides(params, "advice guarded start full params");
      assertNoNativeServers(config);
      assert.equal(params.ephemeral, true);
      assert.equal(bits.transport.requests.some(r => r.method === "thread/resume"), false);
      assert.equal(config.project_doc_max_bytes, 0);
      assert.equal(config.web_search, "disabled");
      assert.deepEqual((config.projects as Record<string, unknown>)["/isolated/advice/proj"], {
        trust_level: "untrusted",
      });
      const features = config.features as Record<string, boolean>;
      assert.equal(Object.hasOwn(features, "remote_models"), false, "the removed compatibility key is omitted");
      assert.deepEqual(
        Object.keys(features).sort(),
        [
          "apply_patch_freeform",
          "apps",
          "code_mode",
          "code_mode_host",
          "code_mode_only",
          "code_mode_prewarm",
          "enable_request_compression",
          "goals",
          "hooks",
          "multi_agent",
          "multi_agent_v2",
          "plugins",
          "shell_snapshot",
          "shell_snapshot_v2",
          "shell_tool",
          "sleep_tool",
          "unified_exec",
          "view_image",
        ],
        "the complete characterized feature ceiling stays explicit",
      );
      assert.deepEqual(
        Object.entries(features).filter(([, enabled]) => enabled !== false),
        [],
        "every declared advice feature is disabled",
      );
      assert.equal((config.agents as Record<string, unknown>).enabled, false);
      assert.equal(params.approvalPolicy, "never");
      assert.deepEqual(params.environments, [], "no native execution environment is attached");
      assert.deepEqual(params.dynamicTools, [], "advice receives no worker callback tools");
      assert.equal(params.developerInstructions, "you are the reviewer");
      assert.equal(params.instructions, undefined, "the ignored legacy field is never sent");
      // No hook-trust bypass anywhere in the start params.
      assert.ok(!JSON.stringify(params).includes("bypass_hook_trust"));
      assert.ok(!JSON.stringify(params).includes("dangerously-bypass-hook-trust"));
    }
  });

  it("REJECTS a request carrying run-tool surface (agents) — the ceiling, enforced at runtime", async () => {
    const bits = makeHarness();
    const req = { ...makeAdviceRequest(), agents: {} } as unknown as AdviceRequest;
    await assert.rejects(bits.harness.run(req, noThrowPolicy), /advice ceiling/);
    assert.equal(bits.launchSpecs.length, 0, "nothing was launched for a ceiling-violating request");
  });

  it("construction does NOT accept a broker / agents / registry / run workspace (type-level)", () => {
    // A compile-time guardrail: if CodexAdviceHarnessOptions ever grew one of these keys,
    // the corresponding alias below becomes `never` and this tuple assignment fails tsc.
    type NoBroker = "broker" extends keyof CodexAdviceHarnessOptions ? never : true;
    type NoAgents = "agents" extends keyof CodexAdviceHarnessOptions ? never : true;
    type NoRegistry = "registry" extends keyof CodexAdviceHarnessOptions ? never : true;
    type NoWorkspace = "workspace" extends keyof CodexAdviceHarnessOptions ? never : true;
    type NoTools = "tools" extends keyof CodexAdviceHarnessOptions ? never : true;
    const checks: [NoBroker, NoAgents, NoRegistry, NoWorkspace, NoTools] = [true, true, true, true, true];
    assert.deepEqual(checks, [true, true, true, true, true]);
  });
});

describe("CodexAdviceHarness: credential isolation", () => {
  it("forwards the credential to the launch spec ONLY, never into a thread/turn param", async () => {
    const CRED = "sk-super-secret-advice-credential-value";
    const captured: Array<{ message: string; fields?: Record<string, unknown> }> = [];
    const record = (message: string, fields?: Record<string, unknown>): void => {
      captured.push({ message, fields });
    };
    const log: Logger = {
      debug: record,
      info: record,
      warn: record,
      error: record,
      addSecret() {},
      removeSecret() {},
      child() {
        return this;
      },
    };
    const bits = makeHarness({ credentialValue: CRED, log });
    bits.transport.push(threadStarted()).push(turnCompleted("completed")).end();
    await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

    // The narrow provider-auth bridge reaches the launcher env (via the spec) ...
    assert.equal(bits.launchSpecs.length, 1);
    assert.equal(bits.launchSpecs[0]!.credentialValue, CRED);
    // ... but NO thread/start or turn/start param carries it (never model-visible).
    for (const r of bits.transport.requests) {
      assert.ok(!JSON.stringify(r.params).includes(CRED), `${r.method} params must not carry the credential`);
    }
    assert.ok(
      !JSON.stringify(captured).includes(CRED),
      "no captured log message or metadata carries the credential",
    );
  });
});

describe("CodexAdviceHarness: timeout + grace + fail-closed setup", () => {
  it("timeout breaks a pending-login plus intercepted-refresh ownership cycle", async () => {
    let rejectLogin!: (error: Error) => void;
    let markRefreshEmitted!: () => void;
    const refreshEmitted = new Promise<void>((resolve) => {
      markRefreshEmitted = resolve;
    });
    let bridgeCalls = 0;
    let transport!: FakeTransport;
    transport = new FakeTransport((method, params) => {
      if (method === "account/login/start") {
        queueMicrotask(() => {
          transport.emitServerRequest({
            kind: "activity",
            method: "account/chatgptAuthTokens/refresh",
            requestId: 47,
            params: { reason: "unauthorized", previousAccountId: null },
          });
          markRefreshEmitted();
        });
        return new Promise<never>((_resolve, reject) => {
          rejectLogin = reject;
        });
      }
      return authResponder(method, params);
    });
    transport.onClose = () => rejectLogin(new Error("transport closed"));
    const appServerAuth = createCodexAppServerAuth({
      mode: "subscription",
      initial: { accessToken: "initial-access", accountId: "server-account" },
      bridge: {
        refresh: async () => {
          bridgeCalls += 1;
          return { accessToken: "unused", accountId: "unused" };
        },
      },
    });
    const bits = makeHarness({ transport, appServerAuth });
    const run = bits.harness.run(makeAdviceRequest({ timeoutMs: 50, graceMs: 100 }), noThrowPolicy);
    await refreshEmitted;

    await assert.rejects(run, /review model call exceeded 50ms/);
    await appServerAuth.drainInterceptedRequests();

    assert.equal(bridgeCalls, 0);
    assert.ok(transport.closes >= 1);
    assert.equal(bits.disposeCalls(), 1);
  });

  it("timeout ABORTS + rejects with the exact label/timeout message, returns NO partial text, and disposes HOME", async () => {
    const bits = makeHarness();
    // thread/start + turn/start answer, then a partial message, then the stream blocks with
    // NO terminal → the wall-clock timeout fires.
    bits.transport.push(threadStarted()).push(agentMessage("partial answer")); // no terminal, no end()

    const req = makeAdviceRequest({ label: "judge", timeoutMs: 25, graceMs: 10 });
    await assert.rejects(bits.harness.run(req, noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof Error);
      // The EXACT label/timeout message (mirror the Claude advice format).
      assert.equal((err as Error).message, "judge model call exceeded 25ms");
      return true;
    });
    assert.equal(bits.disposeCalls(), 1, "the isolated HOME is disposed after settlement/grace");
  });

  it("owned summary preserves the primary failure while joining every failing cleanup", async () => {
    const primary = new Error("original model failure");
    const steps: string[] = [];
    let drains = 0;
    let disposing!: () => void, release!: () => void;
    const entered = new Promise<void>(resolve => { disposing = resolve; });
    const held = new Promise<void>(resolve => { release = resolve; });
    const bits = makeHarness({
      appServerAuth: {
        mode: "subscription",
        authenticate: async () => {},
        handleServerRequest: async () => false,
      suspendRefreshAdmission: () => { throw new Error("unexpected auth suspension"); },
      settleReapedAuth: async () => {},
        closeAdmissionAndCancel() { steps.push("cancel"); throw new Error("cancel failed"); },
        drainInterceptedRequests: async () => {
          if (++drains === 1) return;
          steps.push("drain"); throw new Error("drain failed");
        },
      },
      dispose: async () => { steps.push("dispose"); disposing(); await held; throw new Error("dispose failed"); },
    });
    let poisoned = false, returned = false;
    ownedSummaryHarnesses.set(bits.harness, () => { poisoned = true; });
    bits.transport.push(turnCompleted());
    const running = bits.harness.run(makeAdviceRequest({ label: "summary" }), { onTerminal: () => { throw primary; } });
    const outcome = running.then(() => { returned = true; return undefined; }, error => { returned = true; return error; });
    try {
      await entered;
      assert.equal(returned, false, "full disposal remains joined after other cleanup failures");
      assert.equal(poisoned, true, "cleanup failure records independent ownership evidence");
      assert.deepEqual(steps, ["cancel", "drain", "dispose"]);
      assert.equal(bits.transport.closes, 2, "both transport cleanup attempts run");
      release();
      assert.equal(await outcome, primary, "cleanup must preserve the exact primary error object");
      assert.equal(bits.disposeCalls(), 1);
    } finally { release(); await outcome; }
  });

  it("disposes the advice root when authentication draining fails", async () => {
    const appServerAuth: CodexAppServerAuthSession = {
      mode: "subscription",
      authenticate: async () => {},
      handleServerRequest: async () => false,
      suspendRefreshAdmission: () => { throw new Error("unexpected auth suspension"); },
      settleReapedAuth: async () => {},
      drainInterceptedRequests: async () => { throw new Error("auth drain failed"); },
      closeAdmissionAndCancel() {},
    };
    const bits = makeHarness({ appServerAuth });
    bits.transport.push(threadStarted()).push(turnCompleted("completed")).end();

    await assert.rejects(bits.harness.run(makeAdviceRequest(), noThrowPolicy), /auth drain failed/);
    assert.equal(bits.disposeCalls(), 1, "auth drain failure cannot skip root cleanup");
  });

  it("does not let a cleanup-only auth drain failure replace a successful advice result", async () => {
    let drains = 0;
    const appServerAuth: CodexAppServerAuthSession = {
      mode: "subscription",
      authenticate: async () => {},
      handleServerRequest: async () => false,
      suspendRefreshAdmission: () => { throw new Error("unexpected auth suspension"); },
      settleReapedAuth: async () => {},
      drainInterceptedRequests: async () => {
        drains += 1;
        if (drains > 1) throw new Error("cleanup drain failed");
      },
      closeAdmissionAndCancel() {},
    };
    const bits = makeHarness({ appServerAuth });
    bits.transport.push(threadStarted()).push(agentMessage("kept result")).push(turnCompleted("completed")).end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

    assert.equal(result.text, "kept result");
    assert.equal(drains, 2, "the terminal drain succeeded before the cleanup-only drain failed");
    assert.equal(bits.disposeCalls(), 1);
  });

  it("does not let an auth cleanup failure replace the exact timeout rejection", async () => {
    const appServerAuth: CodexAppServerAuthSession = {
      mode: "subscription",
      authenticate: async () => {},
      handleServerRequest: async () => false,
      suspendRefreshAdmission: () => { throw new Error("unexpected auth suspension"); },
      settleReapedAuth: async () => {},
      drainInterceptedRequests: async () => { throw new Error("cleanup drain failed"); },
      closeAdmissionAndCancel() {},
    };
    const bits = makeHarness({ appServerAuth });
    bits.transport.push(threadStarted()).push(agentMessage("partial"));

    await assert.rejects(
      bits.harness.run(makeAdviceRequest({ label: "review", timeoutMs: 25, graceMs: 10 }), noThrowPolicy),
      /review model call exceeded 25ms/,
    );
    assert.equal(bits.disposeCalls(), 1);
  });

  it("an unexpected EOF (no terminal) rejects with a protocol error and still disposes the HOME", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnStarted()).end(); // ends before turn/completed

    await assert.rejects(bits.harness.run(makeAdviceRequest(), noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof CodexAdviceError);
      assert.equal(err.failure.category, "protocol");
      assert.match(err.message, /ended before turn completion/);
      return true;
    });
    assert.equal(bits.disposeCalls(), 1);
  });

  it("a thread/start with no id rejects (protocol) and disposes the HOME", async () => {
    const transport = new FakeTransport((method) => (method === "thread/start" ? {} : defaultResponder(method)));
    const bits = makeHarness({ transport });

    await assert.rejects(bits.harness.run(makeAdviceRequest(), noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof CodexAdviceError);
      assert.match(err.message, /thread\/start returned no thread id/);
      return true;
    });
    assert.equal(bits.disposeCalls(), 1);
  });

  it("a launch failure rejects and disposes NOTHING (the launcher owns its partial cleanup)", async () => {
    const boom = new Error("launch failed");
    let launchCalls = 0;
    let disposeAttempts = 0;
    const launchRoot: LaunchAdviceRootSeam = async () => {
      launchCalls += 1;
      throw boom;
    };
    const harness = new CodexAdviceHarness({ launchRoot, provider, log: noopLog });
    await assert.rejects(harness.run(makeAdviceRequest(), noThrowPolicy), (e: unknown) => e === boom);
    assert.equal(launchCalls, 1, "the failing launch seam was exercised");
    assert.equal(disposeAttempts, 0, "no disposer exists when launch never returns a root");
  });

  it("a HOME cleanup failure NEVER replaces the primary result (a dispose throw is swallowed + warned)", async () => {
    const warns: string[] = [];
    const log: Logger = { ...noopLog, warn: (m: string) => warns.push(m) };
    const bits = makeHarness({ disposeThrows: true, log });
    bits.transport.push(threadStarted()).push(agentMessage("ok")).push(turnCompleted("completed")).end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    assert.equal(result.text, "ok", "the primary result stands despite the cleanup failure");
    assert.equal(result.end.kind, "terminal");
    assert.ok(warns.some((w) => /cleanup failed/.test(w)), "the cleanup failure is warned, not thrown");
  });
});

describe("CodexAdviceHarness: accumulated advice text is bounded (fail-closed)", () => {
  it("many large chunks with NO terminal REJECT with the bounded overflow error PROMPTLY, and the HOME is still disposed", async () => {
    const bits = makeHarness();
    // Feed near-cap assistant chunks with NO terminal and NO end(). The transport's
    // per-frame (4 MiB) and inbound-queue (64 MiB) ceilings bound only momentary buffering:
    // because consume() drains notes one at a time, the running `text` would otherwise grow
    // UNBOUNDED (100+ MiB) and OOM the worker. The byte cap must FAIL CLOSED long before the
    // wall-clock timeout. One 2 MiB string is shared across the notes (references, not
    // copies), so the test's own footprint stays small.
    const chunk = "x".repeat(2 * 1024 * 1024); // 2 MiB per frame
    bits.transport.push(threadStarted()).push(turnStarted());
    for (let i = 0; i < 6; i += 1) bits.transport.push(agentMessage(chunk)); // > 8 MiB total, no terminal

    // A wall-clock timeout well above the (near-instant) in-loop cap trip: if the cap
    // regressed, the harness would instead block on the drained queue until this timeout —
    // which the type/message + promptness assertions below both catch.
    const req = makeAdviceRequest({ label: "judge", timeoutMs: 5000, graceMs: 10 });
    const start = Date.now();
    await assert.rejects(bits.harness.run(req, noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof CodexAdviceError);
      // Mirrors the transport's own {category:"transport"} inbound overflow discipline.
      assert.equal(err.failure.category, "transport");
      assert.match(err.message, /exceeded the maximum size/);
      return true;
    });
    // PROMPTLY: the cap fired IN-LOOP, not at the 5000ms wall-clock timeout — proof it does
    // not accumulate toward OOM and does not wait out the timeout window.
    assert.ok(Date.now() - start < 2000, "the overflow rejects promptly, not at the wall-clock timeout");
    assert.equal(bits.disposeCalls(), 1, "the isolated HOME is disposed after the overflow");
  });

  it("accumulated text just UNDER the cap still returns normally (the cap does not fire on a genuine response)", async () => {
    const bits = makeHarness();
    // A single ~1 MiB assistant message is well under the 8 MiB ceiling: a normal advice
    // response must accumulate and return, proving the bound is a ceiling, not a throttle.
    const body = "y".repeat(1024 * 1024);
    bits.transport
      .push(threadStarted())
      .push(turnStarted())
      .push(agentMessage(body))
      .push(turnCompleted("completed", { total_tokens: 3 }))
      .end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    assert.equal(result.text, body);
    assert.equal(result.end.kind, "terminal");
    assert.equal(bits.disposeCalls(), 1);
  });
});

describe("CodexAdviceHarness: output schema is fail-closed", () => {
  it("a {kind:'json'} output is REFUSED fail-closed (no silent unenforced text, nothing launched)", async () => {
    let launched = 0;
    const launchRoot: LaunchAdviceRootSeam = async () => {
      launched += 1;
      return { transport: new FakeTransport(), cwd: "/x", dispose: async () => {} };
    };
    const harness = new CodexAdviceHarness({ launchRoot, provider, log: noopLog });
    const req = makeAdviceRequest({ output: { kind: "json", schema: { type: "object" } } });

    await assert.rejects(harness.run(req, noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof CodexAdviceError);
      assert.equal(err.failure.category, "protocol");
      assert.match(err.message, /native outputSchema enforcement is unmeasured/);
      return true;
    });
    assert.equal(launched, 0, "a refused json request launches nothing");
  });
});

describe("CodexAdviceHarness: terminal fields are normalized (no raw provider leakage)", () => {
  it("routes decodeTerminal through the shared normalizers: no secret error/usage, bounded numeric usage, closed subtype", async () => {
    // Assemble the secret at RUNTIME so no literal appears in source (the scanner sees none).
    const secret = ["sk", "live", "DEADBEEF", "advice", "TOKEN"].join("_");
    // A raw provider status OUTSIDE the closed allowlist → must collapse to the "unknown" token.
    const rawStatus = ["provider", "weird", "status"].join("-");
    // A big non-numeric nested blob to prove the WHOLE raw usage object is never retained.
    const blob = "z".repeat(256 * 1024);
    const usage = {
      total_tokens: 42, // numeric ≥ 0 → kept
      input_tokens: 7, // numeric ≥ 0 → kept
      api_key: secret, // secret-shaped STRING field → dropped
      nested: { blob }, // huge nested OBJECT → dropped
    };
    const terminalNote: CodexNotification = {
      kind: "turn_completed",
      method: "turn/completed",
      threadId: "th-1",
      turnId: "tn-1",
      status: rawStatus,
      params: { threadId: "th-1", turn: { id: "tn-1", status: rawStatus, error: secret, usage } },
    };

    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(turnStarted())
      .push(agentMessage("verdict"))
      .push(terminalNote)
      .end();

    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);

    assert.equal(result.end.kind, "terminal");
    if (result.end.kind === "terminal") {
      const t = result.end.terminal;
      // subtype is a CLOSED token for an unknown raw status (never the raw provider string).
      assert.equal(t.subtype, "unknown");
      assert.equal(t.outcome, "failed");
      // errors are provider-text-free: the raw, secret-bearing turn.error is NEVER echoed.
      assert.deepEqual(t.errors, ["codex turn ended with status: unknown"]);
      // the materialized failure message is based on the CLOSED subtype, not the raw status.
      const thrown = t.failure!.materialize();
      assert.match(thrown.failure.message, /codex advice turn failed: unknown/);
      assert.ok(!thrown.failure.message.includes(rawStatus), "the raw status never rides the failure message");
    }
    // usage.wire.usage is a bounded numeric-only subset — the string + nested blob are dropped.
    assert.deepEqual(result.usage, {
      basis: "turn",
      tokens: {},
      wire: { usage: { total_tokens: 42, input_tokens: 7 } },
    });

    // Nothing secret-bearing or oversize survives ANYWHERE in the returned result.
    const serialized = JSON.stringify(result);
    assert.ok(!serialized.includes(secret), "the secret-bearing provider error/field never leaks out");
    assert.ok(!serialized.includes("zzzz"), "the huge nested usage blob is never retained");
    assert.ok(!serialized.includes(rawStatus), "the raw provider status is never echoed");
  });
});

describe("CodexAdviceHarness: provider error classification folds into the advice terminal (PRD #1534)", () => {
  /** Run a scripted advice pass to its terminal and return the decoded {@link HarnessTerminal}.
   *  The non-throwing policy keeps a FAILED terminal a value rather than a throw. */
  async function terminalOf(bits: Bits) {
    const result = await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
    assert.equal(result.end.kind, "terminal");
    if (result.end.kind !== "terminal") throw new Error("expected a terminal advice result");
    return result.end.terminal;
  }

  for (const tag of ["cyberPolicy", "misalignmentPolicyViolation"] as const) {
    it(`classifies ${tag} with the shared policy_refusal category`, async () => {
      const bits = makeHarness();
      bits.transport.push(threadStarted()).push(codexError(tag)).push(turnCompleted("failed")).end();
      const terminal = await terminalOf(bits);
      const thrown = terminal.failure!.materialize();
      assert.equal(thrown.failure.category, "policy_refusal");
      assert.deepEqual(terminal.errors, [`codex turn ended with status: failed (${tag})`]);
      assert.equal(terminal.policyRefusal, undefined, "advice carries category without run provenance");
    });
  }

  it("captures a non-retrying scalar codex_error and folds it into the advice terminal (errors + message + category)", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(codexError("unauthorized"))
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed (unauthorized)"]);
    // Assert on `.failure.message` — `original` is typed `unknown` (the pattern the advice tests use).
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed \(unauthorized\)/);
    assert.equal(thrown.failure.category, "authentication");
  });

  it("carries a TAGGED classification with a bounded http status into the message/errors/category", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(codexError({ httpConnectionFailed: { httpStatusCode: 503 } }))
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed (httpConnectionFailed; http 503)"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed \(httpConnectionFailed; http 503\)/);
    assert.equal(thrown.failure.category, "transport");
  });

  it("IGNORES a willRetry:true codex_error (byte-identical to no notification)", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(codexError("unauthorized", { willRetry: true }))
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed$/);
    assert.equal(thrown.failure.category, "unknown");
  });

  it("IGNORES a codex_error bound to a STALE turn id (the identity gate is load-bearing)", async () => {
    // A codex_error carrying the active thread but a STALE turnId must NOT latch onto the
    // active advice turn — else a prior/foreign turn's error mislabels this one's failure.
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(codexError("unauthorized", { turnId: "stale-turn" }))
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed$/);
    assert.equal(thrown.failure.category, "unknown");
  });

  it("IGNORES a codex_error bound to a FOREIGN thread id (the identity gate is load-bearing)", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      .push(codexError("unauthorized", { threadId: "foreign-thread" }))
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed$/);
    assert.equal(thrown.failure.category, "unknown");
  });

  it("FALLS BACK to the terminal turn.error.codexErrorInfo when there is no codex_error notification", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(turnCompletedWithError("usageLimitExceeded")).end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed (usageLimitExceeded)"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed \(usageLimitExceeded\)/);
    assert.equal(thrown.failure.category, "rate_limit");
  });

  it("PRECEDENCE: a recognized terminal turn.error WINS over an UNRECOGNIZED notification classification", async () => {
    const bits = makeHarness();
    bits.transport
      .push(threadStarted())
      // The notification's codexErrorInfo is unrecognized → classification "unknown", which
      // must NOT mask the terminal's recognized "unauthorized".
      .push(codexError("totallyMadeUp"))
      .push(turnCompletedWithError("unauthorized"))
      .end();

    const terminal = await terminalOf(bits);
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed (unauthorized)"]);
    const thrown = terminal.failure!.materialize();
    assert.match(thrown.failure.message, /codex advice turn failed: failed \(unauthorized\)/);
    assert.ok(!thrown.failure.message.includes("unknown"), "the notification's 'unknown' never surfaces");
    assert.equal(thrown.failure.category, "authentication");
  });

  it("NO-LEAK: a secret-shaped message/additionalDetails on the error frame never reaches the advice terminal", async () => {
    const bits = makeHarness();
    // Assembled at runtime so no secret-shaped literal sits in the source (scanner-safe).
    const secretMsg = ["sk", "codexadvice", "MUSTNOTLEAK7777"].join("-");
    const secretDetails = ["sk", "detail", "ALSOHIDDEN4242"].join("-");
    bits.transport
      .push(threadStarted())
      .push(
        codexError(["madeUp", "provider", "tag"].join("-"), {
          extraError: { message: secretMsg, additionalDetails: secretDetails },
        }),
      )
      .push(turnCompleted("failed"))
      .end();

    const terminal = await terminalOf(bits);
    // The unrecognized codexErrorInfo collapses to the fixed "unknown" token; no raw text.
    assert.deepEqual(terminal.errors, ["codex turn ended with status: failed (unknown)"]);
    assert.equal(terminal.subtype, "failed");
    const thrown = terminal.failure!.materialize();
    for (const s of [secretMsg, secretDetails]) {
      assert.ok(!terminal.errors.join(" ").includes(s), "no secret leaked into errors");
      assert.ok(!terminal.subtype.includes(s), "no secret leaked into subtype");
      assert.ok(!thrown.failure.message.includes(s), "no secret leaked into the failure message");
    }
  });
});

describe("CodexAdviceHarness: launch is deadline-bound and disposed exactly once (finding 4)", () => {
  it("the injected launchRoot receives a signal that becomes aborted on the wall-clock timeout", async () => {
    const bits = makeHarness();
    // thread/start answers, a partial message, then the stream blocks with NO terminal and NO
    // end() → the wall-clock timeout fires and must abort the launch signal too.
    bits.transport.push(threadStarted()).push(agentMessage("partial"));

    const req = makeAdviceRequest({ label: "judge", timeoutMs: 25, graceMs: 10 });
    await assert.rejects(bits.harness.run(req, noThrowPolicy), /judge model call exceeded 25ms/);

    assert.equal(bits.launchSpecs.length, 1);
    const spec = bits.launchSpecs[0]!;
    assert.ok(spec.signal, "the launch spec carries an abort signal");
    assert.equal(spec.signal!.aborted, true, "the wall-clock timeout aborts the launch signal");
  });

  it("late-dispose: a launch that finishes AFTER the settlement grace is still disposed EXACTLY once", async () => {
    let disposeCalls = 0;
    // A transport that NEVER completes (no terminal, no end): once the slow launch resolves
    // past the timeout/grace, consume finds the signal already aborted and unwinds.
    const transport = new FakeTransport();
    const timeoutMs = 25;
    const graceMs = 10;
    const launchDelayMs = 120; // resolves well AFTER timeoutMs + graceMs

    const launchRoot: LaunchAdviceRootSeam = (_spec) =>
      new Promise<CodexAdviceLaunchResult>((resolve) => {
        const t = setTimeout(() => {
          resolve({
            transport,
            cwd: "/isolated/advice/late",
            dispose: async () => {
              disposeCalls += 1;
            },
          });
        }, launchDelayMs);
        t.unref?.();
      });
    const harness = new CodexAdviceHarness({ launchRoot, provider, log: noopLog });
    const req = makeAdviceRequest({ label: "judge", timeoutMs, graceMs });

    await assert.rejects(harness.run(req, noThrowPolicy), (err: unknown) => {
      assert.ok(err instanceof Error);
      assert.equal((err as Error).message, `judge model call exceeded ${timeoutMs}ms`);
      return true;
    });
    // The finally already ran while the launch was still pending (disposeSeam undefined), so
    // nothing has been disposed yet — the old code would leak the root here forever.
    assert.equal(disposeCalls, 0, "nothing is disposed while the slow launch is still pending");

    // Wait past the launch delay for the late disposer (work.then → disposeOnce) to run.
    await new Promise((r) => setTimeout(r, launchDelayMs + 80));
    assert.equal(disposeCalls, 1, "the late-resolving launch root is disposed EXACTLY once");
  });
});

// --- PRD #2603 M2: gpt-6-luna and per-call usage ---------------------------------------

function bdown(inputTokens: number, outputTokens: number, cachedInputTokens = 0) {
  return { inputTokens, cachedInputTokens, cacheWriteInputTokens: 0, outputTokens, reasoningOutputTokens: 0, totalTokens: inputTokens + outputTokens };
}

function tokenUsage(total: ReturnType<typeof bdown>, last: ReturnType<typeof bdown>, threadId = "th-1", turnId = "tn-1"): CodexNotification {
  return {
    kind: "token_usage_updated",
    method: "thread/tokenUsage/updated",
    threadId,
    turnId,
    usage: { total, last, pricingEvidenceComplete: true },
    params: { threadId, turnId },
  };
}

const FIXED_NOW = () => new Date("2026-10-10T00:00:00Z");
const LUNA = "gpt-6-luna";

describe("CodexAdviceHarness: gpt-6-luna is in the contract (no fallback)", () => {
  it("sends gpt-6-luna to the launcher, thread/start and turn/start unchanged", async () => {
    const bits = makeHarness();
    bits.transport.push(threadStarted()).push(agentMessage("ok")).push(turnCompleted("completed")).end();
    await bits.harness.run(makeAdviceRequest({ model: LUNA, effort: "low" }), noThrowPolicy);
    assert.equal(bits.launchSpecs[0]!.model, LUNA);
    const thread = bits.transport.requests.find((r) => r.method === "thread/start")!.params as { model?: string };
    const turn = bits.transport.requests.find((r) => r.method === "turn/start")!.params as { model?: string; effort?: string };
    assert.equal(thread.model, LUNA);
    assert.equal(turn.model, LUNA);
    assert.equal(turn.effort, "low");
  });
});

describe("#2878 M2 advice direct writer", () => {
  for (const shape of ["equal", "reset", "advancing regression"] as const) {
    it(`${shape === "advancing regression" ? "regression" : "compatibility"} advice ${shape} retains proved counters`, async () => {
      const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
      const seen: AdviceUsageSnapshot[] = [];
      const total = shape === "equal" ? bdown(1110, 210)
        : shape === "reset" ? bdown(10, 2) : bdown(1120, 210);
      bits.transport.push(threadStarted())
        .push(tokenUsage(bdown(1100, 220), bdown(1100, 220)))
        .push(tokenUsage(total, bdown(10, 2)))
        .push(agentMessage("ok")).push(turnCompleted("completed")).end();
      await bits.harness.run(makeAdviceRequest({ model: LUNA, usageObserver: u => seen.push(u) }), noThrowPolicy);
      assert.deepEqual(seen.at(-1)?.[LUNA], {
        inputTokens: 1100, outputTokens: 220, cacheReadInputTokens: 0, cacheCreationInputTokens: 0,
        costStatus: shape === "advancing regression" ? "unreported" : "metered",
        ...(shape === "advancing regression" ? {} : { costUSD: 0.00022 }),
      }, "advice writer preserves counters and downgrades only an advancing regression");
    });
  }
});

describe("CodexAdviceHarness: usage observer", () => {
  it("reports the reconciled per-model tokens and table cost after every accepted note, ignoring duplicate, stale and foreign notes", async () => {
    const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
    const seen: AdviceUsageSnapshot[] = [];
    bits.transport
      .push(threadStarted())
      .push(tokenUsage(bdown(100, 10), bdown(100, 10)))
      .push(tokenUsage(bdown(100, 10), bdown(100, 10))) // duplicate
      .push(tokenUsage(bdown(250, 30, 50), bdown(150, 20, 50)))
      .push(tokenUsage(bdown(100, 10), bdown(100, 10))) // stale (lower cumulative)
      .push(tokenUsage(bdown(9_000, 900), bdown(9_000, 900), "th-foreign"))
      .push(agentMessage("Running the gate"))
      .push(turnCompleted("completed"))
      .end();
    const result = await bits.harness.run(makeAdviceRequest({ model: LUNA, usageObserver: (u) => seen.push(u) }), noThrowPolicy);
    assert.equal(result.text, "Running the gate");
    const last = seen.at(-1)![LUNA]!;
    // total 250 input of which 50 cached: 200 uncached; output 30.
    assert.equal(last.inputTokens, 200);
    assert.equal(last.cacheReadInputTokens, 50);
    assert.equal(last.cacheCreationInputTokens, 0);
    assert.equal(last.outputTokens, 30);
    assert.equal(last.costStatus, "metered");
    // luna low tier per response: (100 * 0.10 + 10 * 0.50) + (100 * 0.10 + 50 * 0.01 + 20 * 0.50) = 15 + 20.5 µ$.
    assert.ok(Math.abs(last.costUSD! - 0.0000355) < 1e-12, `cost ${last.costUSD}`);
    assert.equal(seen[0]![LUNA]!.outputTokens, 10);
    assert.ok(seen.every((s) => Object.keys(s).join() === LUNA), "only the call's own model, never the foreign thread's");
  });

  it("without an auth mode the tokens are reported with an unreported cost", async () => {
    const bits = makeHarness();
    const seen: AdviceUsageSnapshot[] = [];
    bits.transport.push(threadStarted()).push(tokenUsage(bdown(10, 2), bdown(10, 2))).push(agentMessage("x")).push(turnCompleted("completed")).end();
    await bits.harness.run(makeAdviceRequest({ model: LUNA, usageObserver: (u) => seen.push(u) }), noThrowPolicy);
    assert.deepEqual(seen.at(-1)![LUNA], { inputTokens: 10, outputTokens: 2, cacheReadInputTokens: 0, cacheCreationInputTokens: 0, costStatus: "unreported" });
  });

  it("a fresh accountant per call: a second call never inherits the first call's usage", async () => {
    const run = async (): Promise<AdviceUsageSnapshot> => {
      const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
      let snap: AdviceUsageSnapshot = {};
      bits.transport.push(threadStarted()).push(tokenUsage(bdown(40, 4), bdown(40, 4))).push(agentMessage("x")).push(turnCompleted("completed")).end();
      await bits.harness.run(makeAdviceRequest({ model: LUNA, usageObserver: (u) => (snap = u) }), noThrowPolicy);
      return snap;
    };
    assert.deepEqual(await run(), await run());
  });
});

describe("runReadOnlyModelPass on the Codex harness: usage delivered once", () => {
  const baseOpts = (bits: Bits, over: Partial<Parameters<typeof runReadOnlyModelPass>[0]> = {}): Parameters<typeof runReadOnlyModelPass>[0] => ({
    model: LUNA,
    systemPrompt: "s",
    prompt: "p",
    homeRoot: "/tmp",
    homePrefix: "uzi-now-",
    label: "now",
    timeoutMs: 5000,
    graceMs: 20,
    queryFn: (() => {
      throw new Error("no Claude SDK on the Codex path");
    }) as never,
    denyReason: "x",
    log: noopLog,
    codex: { runId: "run-1", binding: {} as never, buildHarness: async () => bits.harness },
    ...over,
  });

  it("settles with the reconciled usage exactly once (duplicate and stale notes uncounted)", async () => {
    const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
    bits.transport
      .push(threadStarted())
      .push(tokenUsage(bdown(100, 10), bdown(100, 10)))
      .push(tokenUsage(bdown(100, 10), bdown(100, 10)))
      .push(tokenUsage(bdown(50, 5), bdown(50, 5)))
      .push(agentMessage("Running the gate"))
      .push(turnCompleted("completed"))
      .end();
    const got: AdviceUsageSnapshot[] = [];
    const text = await runReadOnlyModelPass(baseOpts(bits, { onUsage: (u) => got.push(u) }));
    assert.equal(text, "Running the gate");
    assert.equal(got.length, 1);
    assert.equal(got[0]![LUNA]!.inputTokens, 100);
    assert.equal(got[0]![LUNA]!.outputTokens, 10);
    assert.ok(Math.abs(got[0]![LUNA]!.costUSD! - 0.000015) < 1e-12);
  });

  it("abort after a token notification posts the reconciled tokens and cost once, without a terminal frame", async () => {
    const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
    const ctrl = new AbortController();
    const got: AdviceUsageSnapshot[] = [];
    bits.transport.push(threadStarted()).push(tokenUsage(bdown(100, 10), bdown(100, 10)));
    const p = runReadOnlyModelPass(baseOpts(bits, { signal: ctrl.signal, onUsage: (u) => got.push(u) }));
    // Let the harness consume the note, then abort while the stream is waiting for more.
    for (let i = 0; i < 50; i++) await new Promise<void>((r) => setImmediate(r));
    ctrl.abort();
    await assert.rejects(p, /aborted/);
    assert.equal(got.length, 1);
    assert.equal(got[0]![LUNA]!.inputTokens, 100);
    assert.equal(got[0]![LUNA]!.costStatus, "metered");
    assert.ok(Math.abs(got[0]![LUNA]!.costUSD! - 0.000015) < 1e-12);
  });

  it("abort with no token notification reports no tokens and no cost", async () => {
    const bits = makeHarness({ authMode: "api_key", now: FIXED_NOW });
    const ctrl = new AbortController();
    const got: AdviceUsageSnapshot[] = [];
    bits.transport.push(threadStarted());
    const p = runReadOnlyModelPass(baseOpts(bits, { signal: ctrl.signal, onUsage: (u) => got.push(u) }));
    for (let i = 0; i < 50; i++) await new Promise<void>((r) => setImmediate(r));
    ctrl.abort();
    await assert.rejects(p, /aborted/);
    assert.deepEqual(got, []);
  });
});

describe("makeCodexAdviceHarness: refresh deny (PRD #2603, the Now summary shares the run's credential)", () => {
  const SUB = { auth_mode: "subscription", access_token: "claim-tok", capability: "run-cap", generation: 3, chatgpt_account_id: "verified-account", chatgpt_plan_type: null };

  async function runWithRefreshRequest(refresh: "deny" | undefined, releasedEvalGrade = false): Promise<{ releaseCalls: number; refreshCalls: number; replied: "error" | "result" | "none" }> {
    const selection = selectCodexBinding({ codex: SUB });
    if (selection.kind !== "codex") throw new Error("expected a codex binding");
    let releaseCalls = 0;
    let refreshCalls = 0;
    const client = {
      releaseCodex: async () => {
        releaseCalls++;
        return { auth_mode: "subscription", access_token: "released-tok", generation: 3, chatgpt_account_id: "verified-account" };
      },
      refreshCodex: async () => {
        refreshCalls++;
        return { access_token: "refreshed-tok", generation: 4, chatgpt_account_id: "verified-account", outcome: "advanced" };
      },
    };
    const transport = new FakeTransport(authResponder);
    const bridge = new CodexAdviceCredentialBridge("run-1", client as never, selection.binding, releasedEvalGrade);
    const harness = await makeCodexAdviceHarness(
      bridge,
      CODEX_PRODUCTION_PROVIDER,
      async () => ({ transport, cwd: "/isolated/work", dispose: async () => {} }),
      noopLog,
      undefined,
      refresh,
    );
    transport
      .push(threadStarted())
      .push({ kind: "activity", method: "account/chatgptAuthTokens/refresh", requestId: 44, params: { reason: "unauthorized", previousAccountId: null } })
      .push(agentMessage("ok"))
      .push(turnCompleted("completed"))
      .end();
    try {
      await harness.run(makeAdviceRequest({ model: LUNA }), noThrowPolicy);
    } catch {
      /* a poisoned auth owner may also fail the call; the reply below is what is asserted */
    }
    const reply = transport.responses.find((r) => r.requestId === 44)?.response as { error?: unknown; result?: unknown } | undefined;
    return { releaseCalls, refreshCalls, replied: reply === undefined ? "none" : reply.error !== undefined ? "error" : "result" };
  }

  it("never calls refreshCodex when denied: codex gets an error reply instead of the run's generation advancing", async () => {
    assert.deepEqual(await runWithRefreshRequest("deny"), { releaseCalls: 1, refreshCalls: 0, replied: "error" });
  });

  it("control: without the deny the same request refreshes through the client", async () => {
    assert.deepEqual(await runWithRefreshRequest(undefined), { releaseCalls: 1, refreshCalls: 1, replied: "result" });
  });

  it("pairwise reuses its claim-fenced credentials and sends no ordinary release or refresh", async () => {
    assert.deepEqual(await runWithRefreshRequest("deny", true), { releaseCalls: 0, refreshCalls: 0, replied: "error" });
  });
});


it("M3 actual advice dispatch shares the flight schedule but requires its own admit without blocking the root", async () => {
  const clock = new AdmissionClock();
  const reads: CodexOperationRequest[] = [];
  let badges = 0;
  const client = {
    hasFeature: () => true, codexOperationNegotiation: 1,
    retainCodexOperationFlight: () => () => {},
    checkCodexOperationAdmission: async (_id: string, r: CodexOperationRequest) => {
      reads.push(r);
      return reads.length === 1 ? { decision: "wait" as const, ...r, class: "overload" as const,
        episode_id: "00000000-0000-4000-8000-000000000091",
        server_now: new Date(0).toISOString(), eligible_at: new Date(1000).toISOString() }
        : { decision: "admit" as const, operation_id: r.operation_id, claim_generation: r.claim_generation };
    },
  };
  const flight = acquireCodexOperationScope(client, "run", 7, { now: () => clock.now, sleep: clock.sleep },
    () => { badges++; return () => { badges--; }; });
  const bits = makeHarness({ operationScope: () => {
    const scope = acquireCodexOperationScope(client, "run", 7);
    return { prepare: (signal, check) => scope.prepare("advice", signal, check), close: scope.close };
  } });
  bits.transport.push(agentMessage("ok")).push(turnCompleted()).end();
  const done = bits.harness.run(makeAdviceRequest(), noThrowPolicy);
  try {
    await flushUntil(() => clock.sleepers.size === 1);
    assert.equal(bits.transport.requests.some(r => r.method === "turn/start"), false);
    assert.equal(badges, 0, "optional advice cannot label the working root blocked");
    const sibling = flight.prepare("child", new AbortController().signal, () => {});
    clock.advance(1000);
    await Promise.all([done, sibling]);
    assert.deepEqual(reads.map(r => r.kind), ["advice", "advice", "child"]);
    assert.equal(new Set(reads.map(r => r.operation_id)).size, 2);
    assert.equal(bits.transport.requests.filter(r => r.method === "turn/start").length, 1);
    assert.equal(bits.disposeCalls(), 1);
  } finally { flight.close(); }
});

it("M3 actual advice retries an invalidated final permit and retains its whole-call timeout", async () => {
  let preparations = 0;
  let closed = 0;
  const bits = makeHarness({ operationScope: () => ({
    prepare: async () => { const n = ++preparations; return () => n > 1; },
    close: () => { closed++; },
  }) });
  bits.transport.push(agentMessage("ok")).push(turnCompleted()).end();
  await bits.harness.run(makeAdviceRequest(), noThrowPolicy);
  assert.equal(preparations, 2);
  assert.equal(bits.transport.requests.filter(r => r.method === "turn/start").length, 1);
  assert.equal(closed, 1);
  const held = makeHarness({ operationScope: () => ({
    prepare: (signal) => new Promise((_, reject) => {
      signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    }), close: () => { closed++; },
  }) });
  await assert.rejects(held.harness.run(makeAdviceRequest({ timeoutMs: 30 }), noThrowPolicy),
    /review model call exceeded 30ms/);
  assert.equal(held.transport.requests.some(r => r.method === "turn/start"), false);
  assert.equal(held.disposeCalls(), 1);
  assert.equal(closed, 2);
});

// This table drives callers through the production factory/auth/harness, not a
// factory returning a precomputed successful AdviceResult.
for (const family of ["judge", "review", "intent", "plan", "delivery", "now"] as const) {
  for (const cancel of [false, true]) {
    it(`M3 actual advice caller ${family} ${cancel ? "cancels" : "admits"} through the production subscription factory`, async () => {
      const fs = await import("node:fs/promises");
      const { fileURLToPath } = await import("node:url");
      const { JudgeRunner } = await import("../src/judge-runner.js");
      const { ReviewRunner } = await import("../src/review-runner.js");
      const { SummaryRunner } = await import("../src/summary-runner.js");
      const { ActiveRunRegistry } = await import("../src/active-run-registry.js");
      const { NowSummaryController, nowSummaryCodexClaim } = await import("../src/now-summary.js");
      await fs.mkdir(new URL("../../.uzi/scratch/", import.meta.url), { recursive: true });
      const homeRoot = await fs.mkdtemp(fileURLToPath(new URL("../../.uzi/scratch/m3-advice-", import.meta.url)));
      const clock = new AdmissionClock();
      const reads: CodexOperationRequest[] = [];
      const owner = new AbortController();
      const registry = new ActiveRunRegistry();
      let releases = 0;
      let retained = 0;
      let posted: unknown;
      const codex = { auth_mode: "subscription" as const, access_token: "claim-token", capability: "cap", generation: 3,
        chatgpt_account_id: "verified-account", chatgpt_plan_type: null };
      const claim = { run_id: "run", claim_generation: 7, kind: family === "judge" ? "judge" : "task", target_run_id: "target",
        review_target_run_id: "target", branch: "topic", last_seq: 0, judge_model: "gpt-6-astra", agents: [],
        repo: { clone_url: "https://example.test/repo.git", default_branch: "main" }, secrets: { forge_pat: "", codex } } as unknown as import("../src/protocol.js").ClaimResponse;
      const client = {
        hasFeature: () => true, codexOperationNegotiation: 1,
        retainCodexOperationFlight: () => { retained++; return () => { retained--; }; },
        checkCodexOperationAdmission: async (_id: string, r: CodexOperationRequest) => {
          reads.push(r);
          return reads.length === 1 ? { decision: "wait" as const, ...r, class: "overload" as const,
            episode_id: "00000000-0000-4000-8000-000000000091",
            server_now: new Date(0).toISOString(), eligible_at: new Date(1000).toISOString() }
            : { decision: "admit" as const, operation_id: r.operation_id, claim_generation: r.claim_generation };
        },
        releaseCodex: async () => { releases++; return { auth_mode: "subscription", access_token: "released-token", generation: 3, chatgpt_account_id: "verified-account" }; },
        getTrace: async () => ({ target: { id: "target", kind: "issue", status: "completed", issue_title: "Work", issue_description: "Work" }, messages: [], inputs: [] }),
        reportState: async () => ({ applied: true }), postMessages: async () => {},
        postReview: async (_id: string, value: unknown) => { posted = value; },
        postTaskReview: async (_id: string, value: unknown) => { posted = value; },
      } as unknown as import("../src/client.js").WorkerClient;
      const scope = acquireCodexOperationScope(client, "run", 7, { now: () => clock.now, sleep: clock.sleep },
        undefined, undefined, undefined, codexOperationAuthorityIdentity(codex.capability));
      const output = family === "judge" ? { verdict: "ok", summary: "Reviewed", recommendations: [] }
        : family === "review" ? { status: "complete", summary: "Reviewed", findings: [] }
        : family === "plan" ? { summary: "Planned", deltas: [] }
        : { summary: "Delivered", changes: [], scope_notes: [], review_pointers: [] };
      const transport = new FakeTransport(authResponder);
      transport.push(agentMessage(family === "intent" || family === "now" ? "Implement the change" : JSON.stringify(output))).push(turnCompleted()).end();
      const factory = makeProductionCodexAdviceHarnessFactory(client, noopLog, homeRoot, {
        launchRoot: async () => ({ transport, cwd: homeRoot, dispose: async () => {} }),
      });
      const options = { homeRoot, activeRuns: registry, modelTimeoutMs: 5000, codexAdviceHarnessFactory: factory };
      const summary = new SummaryRunner(noopLog, options);
      const input = { claim, token: "", model: "", issueTitle: "Work", issueBody: "Work", signal: owner.signal };
      const runNow = async (): Promise<string | undefined> => {
        let pass: Promise<string> | undefined;
        const controller = new NowSummaryController({
          steering: { lifecycleSignal: () => owner.signal, claimFence: () => undefined, nowSummaryEnabled: () => true },
          claim: { kind: "issue", claude: false, ...nowSummaryCodexClaim("run", codex, factory, 7) },
          emit() {}, runPass: opts => { pass = runReadOnlyModelPass(opts); return pass; },
          pass: { homeRoot, queryFn: (async () => { throw new Error("unexpected Claude call"); }) as never },
          now: Date.now, setTimer: (fn, ms) => setTimeout(fn, ms), clearTimer: timer => clearTimeout(timer as NodeJS.Timeout), log: noopLog,
        });
        controller.start();
        controller.observeProgress({ in_progress: ["m1"], completed: [] }, [{ id: "m1", title: "Work" }]);
        controller.observeFrame({ kind: "tool_use", agent: "lead", payload: { id: "tool", name: "Read", input: { file_path: "a.ts" } } });
        try {
          await flushUntil(() => pass !== undefined);
          return await pass?.catch(() => undefined);
        } finally { await controller.stop(); }
      };
      const invoke = () => family === "now" ? runNow() : family === "judge" ? new JudgeRunner(client, noopLog, options).execute(claim, owner.signal)
        : family === "review" ? new ReviewRunner(client, { ensureClone: async () => "bare", reviewDiff: async () => "diff" } as never, noopLog, options).execute(claim, owner.signal)
        : family === "intent" ? summary.generateIntentSummary(input)
        : family === "plan" ? summary.generatePlanSummary({ ...input, planMd: "Plan" })
        : summary.generateDeliverySummary({ claim, deadlineMs: Date.now() + 5000, signal: owner.signal,
          context: { issue: "Work", prd: null, plan: null, previous: null, claims: null, commits: "", paths: "", diff: "", bytes: 4,
            truncated: { issue: false, prd: false, plan: false, previous: false, claims: false, commits: false, paths: false, diff: false } } });
      const done = invoke();
      try {
        await flushUntil(() => clock.sleepers.size === 1);
        assert.equal(releases, 1, "credential release remains usable before admission");
        assert.equal(transport.requests.some(r => r.method === "turn/start"), false);
        const snapshot = registry.build().active[0];
        if (family === "judge" || family === "review") {
          assert.equal(snapshot?.account_cooldown?.kind, "advice");
        } else assert.equal(snapshot, undefined, "optional advice never registers a blocked root");
        if (cancel) owner.abort(); else clock.advance(1000);
        const result = await done;
        assert.equal(transport.requests.filter(r => r.method === "turn/start").length, cancel ? 0 : 1);
        assert.equal(reads.length, cancel ? 1 : 2);
        assert.equal(reads[0]?.kind, "advice");
        assert.equal(reads[0]?.claim_generation, 7);
        if (!cancel && reads[1]) assert.equal(reads[0]?.operation_id, reads[1].operation_id);
        if (!cancel && (family === "judge" || family === "review")) assert.equal((posted as { summary: string }).summary, "Reviewed");
        if (!cancel && family !== "judge" && family !== "review") assert.ok(result);
        assert.equal(registry.size, 0);
      } finally {
        owner.abort();
        await done;
        scope.close();
        assert.equal(retained, 0);
        assert.deepEqual(await fs.readdir(homeRoot), [], "model-pass cleaned its HOME");
        await fs.rm(homeRoot, { recursive: true });
      }
    });
  }
}

it("M3 actual advice built before root closure cannot acquire a fresh unbound scope at dispatch", async () => {
  let reads = 0;
  const codex = { auth_mode: "subscription", access_token: "claim-token", capability: "cap", generation: 3,
    chatgpt_account_id: "verified-account", chatgpt_plan_type: null };
  const selection = selectCodexBinding({ codex });
  assert.equal(selection.kind, "codex");
  if (selection.kind !== "codex") return;
  const client = {
    hasFeature: () => true, codexOperationNegotiation: 1,
    releaseCodex: async () => ({ auth_mode: "subscription", access_token: "released-token", generation: 3, chatgpt_account_id: "verified-account" }),
    checkCodexOperationAdmission: async () => { reads++; throw new Error("unexpected read"); },
  } as unknown as import("../src/client.js").WorkerClient;
  const root = acquireCodexOperationScope(client, "run", 7, {}, undefined, undefined, undefined,
    codexOperationAuthorityIdentity(codex.capability));
  root.bind(async () => () => true);
  const transport = new FakeTransport(authResponder);
  transport.push(agentMessage("ok")).push(turnCompleted()).end();
  const factory = makeProductionCodexAdviceHarnessFactory(client, noopLog, "/unused", {
    launchRoot: async () => ({ transport, cwd: "/isolated", dispose: async () => {} }),
  });
  const harness = await factory({ runId: "run", claimGeneration: 7, binding: selection.binding });
  root.close();
  await assert.rejects(harness.run(makeAdviceRequest(), noThrowPolicy), /owner closed/);
  assert.equal(reads, 0);
  assert.equal(transport.requests.some(r => r.method === "turn/start"), false);
});

it("M3 advice inventory names every worker send sink and model-pass caller", async () => {
  const fs = await import("node:fs/promises");
  const src = new URL("../src/", import.meta.url);
  const paths = (await fs.readdir(src, { recursive: true })).filter(p => p.endsWith(".ts"));
  const sinks: string[] = [];
  const callers: string[] = [];
  for (const path of paths) {
    const source = await fs.readFile(new URL(path, src), "utf8");
    if (/\b(?:transport!?\.request|harness\.requestOnTransport|startupRequest)<[^;]+?>\("turn\/start"/.test(source)) sinks.push(path);
    if (/\b(?:await|return) runReadOnlyModelPass\(/.test(source)) callers.push(path);
  }
  assert.deepEqual(sinks.sort(), ["codex/codex-advice-harness.ts", "codex/codex-executor.ts", "codex/codex-harness.ts", "codex/cross-check.ts"]);
  assert.deepEqual(callers.sort(), ["eval-grade.ts", "judge-runner.ts", "plan-contract-review.ts", "pr-description-eval-cli.ts", "review-runner.ts", "summary-runner.ts"]);
  const inventory = await fs.readFile(new URL("codex-operation-scope.ts", src), "utf8");
  for (const family of ["JudgeRunner", "ReviewRunner", "SummaryRunner", "NowSummaryController", "CrossCheckRunner", "coverage", "replay", "evaluator", "compaction", "continuations", "retries"]) {
    assert.ok(inventory.includes(family), `inventory omits ${family}`);
  }
});

// Issue #3248 M3: the summary-skip classification, driven end to end through the real advice
// harness (fake transport) and the production factory, at the SummaryRunner seam.
describe("Codex summary skip reasons (#3248 M3)", () => {
  const root = testOwnedPassHomeRoot();
  const SUB = { auth_mode: "subscription", access_token: "claim-tok", capability: "run-cap", generation: 3, chatgpt_account_id: "verified-account", chatgpt_plan_type: null };
  const refreshFrame = (): CodexNotification => ({
    kind: "activity", method: "account/chatgptAuthTokens/refresh", requestId: 44,
    params: { reason: "unauthorized", previousAccountId: null },
  });
  const conflict = (reason: string) => new RequestError("POST", "/api/worker/runs/run-skip/codex/release", 409, JSON.stringify({ reason }));

  interface Drive {
    release?: (ctl: AbortController) => Promise<never>;
    feed?: (t: FakeTransport) => void;
    timeoutMs?: number;
  }
  async function drive(pass: "intent" | "plan", d: Drive) {
    const selection = selectCodexBinding({ codex: SUB });
    assert.equal(selection.kind, "codex");
    const ctl = new AbortController();
    let releases = 0;
    let refreshCalls = 0;
    let builds = 0;
    let claude = 0;
    const client = {
      releaseCodex: async () => {
        releases++;
        if (d.release) return d.release(ctl);
        return { auth_mode: "subscription", access_token: "released-tok", generation: 3, chatgpt_account_id: "verified-account" };
      },
      refreshCodex: async () => {
        refreshCalls++;
        return { access_token: "refreshed-tok", generation: 4, chatgpt_account_id: "verified-account", outcome: "advanced" };
      },
    } as unknown as import("../src/client.js").WorkerClient;
    const transport = new FakeTransport(authResponder);
    d.feed?.(transport);
    const inner = makeProductionCodexAdviceHarnessFactory(client, noopLog, root, {
      launchRoot: async () => ({ transport, cwd: root, dispose: async () => {} }),
    });
    const factory: CodexAdviceHarnessFactory = (params) => { builds++; return inner(params); };
    const runner = new SummaryRunner(noopLog, {
      homeRoot: root,
      modelTimeoutMs: d.timeoutMs ?? 5000,
      queryFn: (() => { claude++; throw new Error("unexpected Claude"); }) as never,
      codexAdviceHarnessFactory: factory,
    });
    const reasons: string[] = [];
    const input: IntentSummaryInput = {
      token: "", model: "", issueTitle: "t", issueBody: "b", signal: ctl.signal,
      claim: { run_id: "run-skip", secrets: { codex: SUB } },
      onSkip: (reason) => { reasons.push(reason); },
    };
    const out = pass === "intent" ? await runner.generateIntentSummary(input) : await runner.generatePlanSummary({ ...input, planMd: "# plan" });
    return { out, reasons, builds, releases, refreshCalls, claude };
  }
  const settled = (r: Awaited<ReturnType<typeof drive>>, reasons: string[]) => {
    assert.equal(r.out, null);
    assert.deepEqual(r.reasons, reasons);
    assert.equal(r.claude, 0, "no Claude call");
    assert.equal(r.refreshCalls, 0, "no refresh, so the credential generation never advances");
    assert.equal(r.builds, 1, "one factory build, no second attempt");
  };

  for (const pass of ["intent", "plan"] as const) {
    describe(pass, () => {
      it("a denied refresh reports refresh_denied", async () => {
        settled(await drive(pass, { feed: (t) => t.push(threadStarted()).push(refreshFrame()).push(turnCompleted("failed")).end() }), ["refresh_denied"]);
      });
      it("a denied refresh the call survives writes the summary and no note", async () => {
        const r = await drive(pass, { feed: (t) => t.push(threadStarted()).push(refreshFrame()).push(agentMessage(pass === "intent" ? "ok" : JSON.stringify({ summary: "ok", deltas: [] }))).push(turnCompleted("completed")).end() });
        assert.notEqual(r.out, null);
        assert.deepEqual(r.reasons, []);
        assert.equal(r.refreshCalls, 0);
      });
      it("a typed 409 vault_locked release reports vault_locked", async () => {
        const r = await drive(pass, { release: () => Promise.reject(conflict("vault_locked")) });
        settled(r, ["vault_locked"]);
        assert.equal(r.releases, 1);
      });
      it("a typed 409 vault_locked release reports vault_locked even when the timeout is inside the deadline slack", async () => {
        const r = await drive(pass, { timeoutMs: 20, release: () => Promise.reject(conflict("vault_locked")) });
        settled(r, ["vault_locked"]);
      });
      it("a typed 409 codex_account_unavailable release reports account_unavailable", async () => {
        settled(await drive(pass, { release: () => Promise.reject(conflict("codex_account_unavailable")) }), ["account_unavailable"]);
      });
      it("an authentication error terminal reports credential_rejected", async () => {
        settled(await drive(pass, { feed: (t) => t.push(threadStarted()).push(codexError("unauthorized")).push(turnCompleted("failed")).end() }), ["credential_rejected"]);
      });
      it("a denied refresh followed by an authentication terminal reports refresh_denied exactly once", async () => {
        settled(await drive(pass, {
          feed: (t) => t.push(threadStarted()).push(refreshFrame()).push(codexError("unauthorized")).push(turnCompleted("failed")).end(),
        }), ["refresh_denied"]);
      });

      const silent: [string, Drive][] = [
        ["a transport TypeError on release", { release: () => Promise.reject(new TypeError("fetch failed")) }],
        ["a 5xx release error", { release: () => Promise.reject(new RequestError("POST", "/release", 503, "{}")) }],
        ["a 409 with an unknown reason", { release: () => Promise.reject(conflict("something_else")) }],
        ["an abort during release", { release: (ctl) => { ctl.abort(); return Promise.reject(new DOMException("aborted", "AbortError")); } }],
        ["an abort during release even with a typed deferral body", { release: (ctl) => { ctl.abort(); return Promise.reject(conflict("vault_locked")); } }],
        ["a provider policy refusal terminal", { feed: (t) => t.push(threadStarted()).push(codexError("cyberPolicy")).push(turnCompleted("failed")).end() }],
        ["a model error terminal", { feed: (t) => t.push(threadStarted()).push(codexError("contextWindowExceeded")).push(turnCompleted("failed")).end() }],
        ["empty output", { feed: (t) => t.push(threadStarted()).push(agentMessage(" ")).push(turnCompleted("completed")).end() }],
        ["a wall-clock timeout", { timeoutMs: 100, feed: (t) => t.push(threadStarted()) }],
      ];
      for (const [name, d] of silent) {
        it(`${name} stays silent`, async () => {
          settled(await drive(pass, d), []);
        });
      }
    });
  }
});

describe("provider advice foundation", () => {
  it("executes the production factory with frozen routing, managed login and unpriced usage", async () => {
    const { createCodexProviderExecutionAuthority } = await import("../src/codex/select.js");
    const { createHash } = await import("node:crypto");
    const binding = createCodexProviderExecutionAuthority({
      provider_id: "advice-gateway", revision: 3, engine: "codex", protocol: "openai_responses",
      base_url: "https://gateway.example/v1", auth_style: "bearer", credential: "advice-fixture-key",
      model_map: { default: { model: "gpt-6-luna", context_window: 64000 }, "gpt-6-luna": { model: "mapped-mini", context_window: 32000 } },
    });
    for (const [requested, slot, model, context] of [
      ["gpt-6-luna", "gpt-6-luna", "mapped-mini", 32000],
      ["internal-vendor-default", "default", "gpt-6-luna", 64000],
    ] as const) {
      let disposed = 0;
      const specs: CodexAdviceLaunchSpec[] = [];
      const transport = new FakeTransport(authResponder);
      transport.push(tokenUsage(bdown(100, 20), bdown(100, 20))).push(agentMessage("provider answer")).push(turnCompleted()).end();
      const client = new Proxy({}, { get: (_target, name) => { throw new Error("vendor call: " + String(name)); } });
      const factory = makeProductionCodexAdviceHarnessFactory(client as never, noopLog, "/unused", {
        launchRoot: async spec => { specs.push(spec); return { transport, cwd: "/isolated", dispose: async () => { disposed++; } }; },
      });
      const harness = await factory({ runId: "provider-advice", binding });
      let usage: AdviceUsageSnapshot | undefined;
      const result = await harness.run(makeAdviceRequest({ model: requested, usageObserver: u => { usage = u; } }), noThrowPolicy);
      assert.equal(result.text, "provider answer");
      assert.equal(disposed, 1);
      assert.equal(specs[0]!.providerBinding, binding.providerBinding);
      assert.ok(Object.isFrozen(specs[0]!.providerBinding));
      assert.equal(specs[0]!.providerSlot, slot);
      assert.equal(specs[0]!.model, model);
      const identity = "uzi-provider-" + createHash("sha256").update(JSON.stringify(["advice-gateway", 3])).digest("hex");
      assert.equal(specs[0]!.provider.name, identity);
      assert.equal(specs[0]!.provider.baseUrl, binding.providerBinding.base_url);
      assert.equal(specs[0]!.credentialValue, undefined);
      assert.deepEqual(transport.requests.find(r => r.method === "account/login/start")?.params,
        { type: "apiKey", apiKey: "advice-fixture-key" });
      const thread = transport.requests.find(r => r.method === "thread/start")!.params as Record<string, unknown>;
      assert.equal(thread.model, model);
      assert.equal(thread.modelProvider, identity);
      assert.deepEqual(thread.environments, []);
      assert.deepEqual(thread.dynamicTools, []);
      assert.equal((thread.config as Record<string, unknown>).model_context_window, context);
      assert.equal(usage?.[model]?.inputTokens, 100);
      assert.equal(usage?.[model]?.outputTokens, 20);
      assert.equal(usage?.[model]?.costStatus, "unreported");
      assert.equal(usage?.[model]?.costUSD, undefined);
    }
  });

  it("redacts encoded provider text, usage member collisions and thrown errors with a minimal logger", async () => {
    const { createCodexProviderExecutionAuthority } = await import("../src/codex/select.js");
    const { providerKeyForms } = await import("../src/redact.js");
    const key = 'provider-advice/<&"fixture';
    const binding = createCodexProviderExecutionAuthority({
      provider_id: "redact-advice", revision: 1, engine: "codex", protocol: "openai_responses",
      base_url: "https://gateway.example/v1", auth_style: "bearer", credential: key,
      model_map: { default: { model: "mapped" } },
    });
    const forms = providerKeyForms(key);
    let observed: AdviceUsageSnapshot | undefined;
    const options = {
      provider: binding.providerBinding, label: "summary", prompt: "p", systemPrompt: "s",
      homeRoot: "/unused", homePrefix: "unused-", timeoutMs: 5000, denyReason: "denied", log: noopLog,
      queryFn: (() => { throw new Error("Claude must not run"); }) as never,
      onUsage: (u: AdviceUsageSnapshot) => { observed = u; },
      codex: { runId: "provider", binding, buildHarness: (async () => ({
        run: async (request: AdviceRequest) => {
          request.usageObserver?.(Object.fromEntries(forms.map(form => [form, { inputTokens: 2, outputTokens: 1, cacheReadInputTokens: 0, cacheCreationInputTokens: 0, costStatus: "unreported" as const }])));
          return { text: forms.join(" | ") };
        },
      })) as never },
    };
    const text = await runReadOnlyModelPass(options);
    for (const form of forms) {
      assert.equal(text.includes(form), false);
      assert.equal(JSON.stringify(observed).includes(form), false);
    }
    assert.equal(Object.values(observed!)[0]!.inputTokens, forms.length * 2);
    for (const form of forms) {
      options.codex.buildHarness = (async () => { throw new Error(form, { cause: { [form]: form } }); }) as never;
      await assert.rejects(runReadOnlyModelPass(options), (error: unknown) => {
        assert.ok(error instanceof Error);
        assert.equal(error.message.includes(form), false);
        assert.equal(JSON.stringify(error.cause).includes(form), false);
        return true;
      });
    }
  });
});

// Issue #4323: the task-review model is uzi-selected, never an explicit owner pin, so on a provider
// claim it resolves through its own map key when present and the `default` slot otherwise. The
// configured review effort passes through unchanged.
describe("provider task review: model resolution and effort (issue #4323)", () => {
  const reviewClaim = (model: string | undefined, effort: string | undefined) => ({
    run_id: "review-run", claim_generation: 3, kind: "task", review_target_run_id: "target", branch: "topic",
    last_seq: 0, agents: [], repo: { clone_url: "https://example.test/repo.git", default_branch: "main" },
    ...(model !== undefined ? { task_review_model: model } : {}),
    ...(effort !== undefined ? { task_review_effort: effort } : {}),
    secrets: { forge_pat: "", provider: {
      provider_id: "review-gateway", revision: 1, engine: "codex", protocol: "openai_responses",
      base_url: "https://gateway.example/v1", auth_style: "bearer", credential: "review-fixture-key-0123456789",
      model_map: { default: { model: "corp-default" }, "gpt-6.1-sol": { model: "corp-sol" } },
    } },
  }) as unknown as import("../src/protocol.js").ClaimResponse;

  for (const [label, model, effort, wire] of [
    ["a mapped review model uses its own key", "gpt-6.1-sol", "high", "corp-sol"],
    ["an unmapped review model uses the default slot", "gpt-6-luna", "low", "corp-default"],
    ["no configured review model uses the built-in model through the default slot", undefined, undefined, "corp-default"],
  ] as const) {
    it(label, async () => {
      const fs = await import("node:fs/promises");
      const { fileURLToPath } = await import("node:url");
      const { ReviewRunner } = await import("../src/review-runner.js");
      await fs.mkdir(new URL("../../.uzi/scratch/", import.meta.url), { recursive: true });
      const homeRoot = await fs.mkdtemp(fileURLToPath(new URL("../../.uzi/scratch/p4323-review-", import.meta.url)));
      let posted: { status?: string; summary?: string } | undefined;
      const failures: unknown[] = [];
      const client = {
        hasFeature: () => false,
        reportState: async (_id: string, body: { status: string }) => { if (body.status === "failed") failures.push(body); return { applied: true }; },
        postMessages: async () => {},
        postTaskReview: async (_id: string, value: unknown) => { posted = value as typeof posted; },
      } as unknown as import("../src/client.js").WorkerClient;
      const transport = new FakeTransport(authResponder);
      transport.push(agentMessage(JSON.stringify({ status: "complete", summary: "Reviewed", findings: [] }))).push(turnCompleted()).end();
      const specs: CodexAdviceLaunchSpec[] = [];
      const factory = makeProductionCodexAdviceHarnessFactory(client, noopLog, homeRoot, {
        launchRoot: async spec => { specs.push(spec); return { transport, cwd: homeRoot, dispose: async () => {} }; },
      });
      try {
        await new ReviewRunner(client, { ensureClone: async () => "bare", reviewDiff: async () => "diff" } as never, noopLog,
          { homeRoot, modelTimeoutMs: 5000, codexAdviceHarnessFactory: factory }).execute(reviewClaim(model, effort));
        assert.equal(posted?.summary, "Reviewed", JSON.stringify(failures));
        const thread = transport.requests.find(r => r.method === "thread/start")!.params as { model?: string };
        const turn = transport.requests.find(r => r.method === "turn/start")!.params as { model?: string; effort?: string };
        assert.equal(thread.model, wire);
        assert.equal(turn.model, wire);
        if (effort === undefined) assert.equal(Object.hasOwn(turn, "effort"), false);
        else assert.equal(turn.effort, effort);
      } finally {
        await fs.rm(homeRoot, { recursive: true, force: true });
      }
    });
  }
});

// Issue #5115: a provider map entry mapped with effort off sends no turn/start effort on the advice sink
// (judge, task review, summary, now and eval grading all run through it); a level entry still sends it.
describe("provider advice effort off (issue #5115)", () => {
  for (const [requested, slot, model, effort] of [
    ["internal-vendor-default", "default", "corp-off", undefined],
    ["gpt-6-luna", "gpt-6-luna", "corp-level", "high"],
  ] as const) {
    it(`the ${slot} slot sends ${effort === undefined ? "no effort" : `effort ${effort}`} for a request carrying high`, async () => {
      const { createCodexProviderExecutionAuthority } = await import("../src/codex/select.js");
      const binding = createCodexProviderExecutionAuthority({
        provider_id: "advice-effort", revision: 1, engine: "codex", protocol: "openai_responses",
        base_url: "https://gateway.example/v1", auth_style: "bearer", credential: "advice-fixture-key",
        model_map: { default: { model: "corp-off", effort: "off" }, "gpt-6-luna": { model: "corp-level", effort: "high" } },
      });
      const transport = new FakeTransport(authResponder);
      transport.push(agentMessage("answer")).push(turnCompleted()).end();
      const client = new Proxy({}, { get: (_target, name) => { throw new Error("vendor call: " + String(name)); } });
      const factory = makeProductionCodexAdviceHarnessFactory(client as never, noopLog, "/unused", {
        launchRoot: async () => ({ transport, cwd: "/isolated", dispose: async () => {} }),
      });
      const harness = await factory({ runId: "provider-advice-effort", binding });
      await harness.run(makeAdviceRequest({ model: requested, effort: "high" }), noThrowPolicy);
      const turn = transport.requests.find(r => r.method === "turn/start")!.params as { model?: string; effort?: string };
      assert.equal(turn.model, model, slot);
      assert.equal(Object.hasOwn(turn, "effort"), effort !== undefined, slot);
      if (effort !== undefined) assert.equal(turn.effort, effort);
    });
  }
});
