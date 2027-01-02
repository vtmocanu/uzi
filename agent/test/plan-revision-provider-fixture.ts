// Fake only the provider boundary: both planning drivers and RunRunner stay real.
import { PassThrough } from "node:stream";
import { spawn } from "node:child_process";
import type { SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import { SdkExecutor, type SdkExecutorOptions, type SdkQueryFn } from "../src/sdk-executor.js";
import { CodexExecutor, type CodexExecutorDeps } from "../src/codex/codex-executor.js";
import { selectCodexBinding } from "../src/codex/select.js";
import type { CodexNotification, CodexTransport } from "../src/codex/transport.js";
import { client, homeDir } from "./runner-harness.js";
import { nullLogger } from "./helpers.js";

/** `hang` (Claude only): the turn announces its session, then stays open until the executor aborts it, as a turn
 *  still running when the run's wall (a `wall` pause) fires. It never plans, so the executor sees a trip, not a result. */
export type Frame = { plan: string; waitFor?: Promise<unknown> } | { ask: true } | { failure: true } | { done: true } | { prose: string } | { hang: true };
export interface Start { prompt: string; resume?: string; threadId?: string }

/** Resolve once `signal` aborts (at once when it already has). A ref'd interval keeps the event loop alive meanwhile,
 *  so an unref'd watchdog timer in the code under test still fires. */
function untilAborted(signal: AbortSignal): Promise<void> {
  return new Promise<void>(resolve => {
    if (signal.aborted) return resolve();
    const keepAlive = setInterval(() => {}, 1_000);
    signal.addEventListener("abort", () => { clearInterval(keepAlive); resolve(); }, { once: true });
  });
}

export function providerFixture(harness: "claude" | "codex", script: (n: number) => Frame, sessionless = false,
  options: { subscription?: boolean; deps?: Partial<CodexExecutorDeps>; executorOptions?: Partial<SdkExecutorOptions> } = {}) {
  const starts: Start[] = [];
  const credential = options.subscription
    ? { auth_mode: "subscription" as const, access_token: "fixture-key", capability: "fixture-cap",
      generation: 1, chatgpt_account_id: "fixture-account", chatgpt_plan_type: null }
    : { auth_mode: "api_key" as const, access_token: "fixture-key", capability: "fixture-cap" };
  const frame = () => script(starts.length);
  if (harness === "claude") {
    const queryFn: SdkQueryFn = params => (async function* () {
      let prompt = "";
      for await (const p of params.prompt) prompt += JSON.stringify((p as { message: { content: unknown } }).message.content);
      starts.push({ prompt, resume: params.options.resume });
      const f = frame();
      const session_id = sessionless ? undefined : `session-${starts.length}`;
      if ("hang" in f) {
        yield { type: "assistant", session_id, message: { content: [{ type: "text", text: "still planning" }] } } as unknown as SDKMessage;
        await untilAborted(params.options.abortController!.signal);
      } else if ("failure" in f) {
        yield { type: "result", subtype: "success", is_error: true, api_error_status: 429,
          terminal_reason: "api_error", result: "API Error: 429", session_id } as SDKMessage;
      } else {
        yield { type: "assistant", session_id, message: { content: [{ type: "tool_use", id: `tool-${starts.length}`,
          name: "ask" in f ? "mcp__uzi__ask_user" : "mcp__uzi__submit_plan",
          input: "ask" in f ? { questions: [{ question: "Which target?", header: "Target" }] } : { plan_md: "plan" in f ? f.plan : "" } }] } } as unknown as SDKMessage;
        yield { type: "result", subtype: "success", is_error: false, num_turns: 1, session_id } as SDKMessage;
      }
    })();
    return { starts, credential, executor: new SdkExecutor(nullLogger(), homeDir, {
      queryFn, emptyTurnBackoffBaseMs: 1, emptyTurnMaxRetries: 1,
      installDeps: async () => ({ results: [], truncated: false }),
      ...options.executorOptions,
    }) };
  }
  const transport = new RevisionTransport(starts, frame);
  const selected = selectCodexBinding({ codex: credential });
  if (selected.kind !== "codex") throw new Error("fixture credential selection failed");
  client.releaseCodex = async () => ({ ...credential, access_token: "fixture-key" });
  const deps: CodexExecutorDeps = {
    transientRetryMax: 1, transientBackoffBaseMs: 1,
    idleMs: 10000, wallMs: 20000, boundaryDeadlineMs: 1000,
    installDeps: async () => ({ results: [], truncated: false }),
    launchProviderRoot: async () => ({ transport, supervisorPid: 1234,
      root: { kind: "provider", reap: async () => ({ ok: true }), dispose: async () => {} } }),
    rootStartTime: () => 1,
    spawnCommand: async () => ({ code: 0, stdout: JSON.stringify({ uzi_envprobe: 1, proc: "ok", home: "ok", tmp: "ok" }), stderr: "" }),
    wireFileop: () => ({ client: { op: async () => ({ ok: true }) }, dispose: async () => {} }),
    launchEffectRoot: async () => ({
      started: { event: "started", supervisorPid: 200, childPid: 201, subreaper: true,
        nondumpable: true, uid: 10003, liveCapsZero: true, capBoundingSet: "0xc0", noNewPrivs: true },
      supervisorPid: 200,
      transport: { stdin: new PassThrough(), stdout: new PassThrough(), stderr: new PassThrough() },
      snapshot: async () => ({ event: "snapshot", id: 1, processes: [] }),
      observe: async () => ({ event: "observe", id: 1, state: "unavailable", reason: "unreadable" }),
      waitChild: async () => ({ event: "child_exit", code: 0 }),
      dispose: async () => ({ clean: true, event: { event: "dispose", id: 1, state: "drained", authority: "ECHILD+__WALL" } }),
      failed: undefined, whenFailed: new Promise<Error>(() => {}),
    }),
    sessionStore: { adopt: async () => ({ files: 0 }), inspect: async () => "absent",
      remove: async () => {}, persist: async () => ({ files: 0, bytes: 0 }) },
  };
  return { starts, credential, executor: new CodexExecutor(nullLogger(), homeDir, {
    binding: selected.binding, client, commandSandbox: "off",
    provider: { name: "openai", baseUrl: "http://127.0.0.1:9/v1", envKey: "OPENAI_API_KEY", model: "gpt-6-astra" },
  }, { ...deps, ...options.deps }) };
}

/** Run real Git against the fixture through the Codex boundary while leaving fileop inert.
 * Use with deferred teardown when RunRunner still has durability work after the executor returns. */
export function gitSpawningEffectRoot(): NonNullable<CodexExecutorDeps["launchEffectRoot"]> {
  return async (spec) => {
    const split = spec.command.endsWith("uzi-codex-command-sandbox") ? spec.args.indexOf("--") : -1;
    const command = split >= 0 ? spec.args[split + 1]! : spec.command;
    const args = split >= 0 ? spec.args.slice(split + 2) : spec.args;
    const fileop = command.includes("fileop");
    const child = fileop ? undefined : spawn(command, args, { cwd: spec.cwd, env: spec.env, stdio: ["pipe", "pipe", "pipe"] });
    const terminal = child ? new Promise<{ code: number }>((resolve, reject) => {
      child.once("error", reject);
      child.once("exit", (code) => resolve({ code: code ?? 1 }));
    }) : Promise.resolve({ code: 0 });
    return {
      started: { event: "started", supervisorPid: 200, childPid: 201, subreaper: true,
        nondumpable: true, uid: 10003, liveCapsZero: true, capBoundingSet: "0xc0", noNewPrivs: true },
      supervisorPid: 200,
      transport: { stdin: child?.stdin ?? new PassThrough(), stdout: child?.stdout ?? new PassThrough(), stderr: child?.stderr ?? new PassThrough() },
      snapshot: async () => ({ event: "snapshot", id: 1, processes: [] }),
      observe: async () => ({ event: "observe", id: 1, state: "unavailable", reason: "unreadable" }),
      waitChild: async () => ({ event: "child_exit", ...(await terminal) }),
      dispose: async () => {
        if (child && child.exitCode === null) child.kill("SIGKILL");
        await terminal;
        return { clean: true, event: { event: "dispose", id: 1, state: "drained", authority: "ECHILD+__WALL" } };
      },
      failed: undefined, whenFailed: new Promise<Error>(() => {}),
    };
  };
}


class RevisionTransport implements CodexTransport {
  private queue: CodexNotification[] = [];
  private waiter?: (value: IteratorResult<CodexNotification>) => void;
  constructor(private readonly starts: Start[], private readonly frame: () => Frame) {}
  private push(value: CodexNotification): void {
    if (this.waiter) { const resolve = this.waiter; this.waiter = undefined; resolve({ value, done: false }); }
    else this.queue.push(value);
  }
  request<T>(method: string, params?: unknown): Promise<T> {
    const p = params as { type?: string; model?: string; threadId?: string; input?: { text?: string }[] };
    let result: unknown = {};
    if (method === "initialize") result = { userAgent: "codex/0.153.2", codexHome: "/owned/codex", platformFamily: "unix", platformOs: "linux" };
    if (method === "account/login/start") result = { type: p.type };
    if (method === "thread/start" || method === "thread/resume") result = { thread: { id: "th-revision" }, model: p.model };
    if (method === "turn/start") {
      this.starts.push({ prompt: p.input?.[0]?.text ?? "", threadId: p.threadId });
      const n = this.starts.length;
      if (n === 1) this.push({ kind: "thread_started", method: "thread/started", threadId: "th-revision", params: { thread: { id: "th-revision" } } });
      this.push({ kind: "turn_started", method: "turn/started", threadId: "th-revision", turnId: "tn-revision",
        params: { threadId: "th-revision", turn: { id: "tn-revision" } } });
      const f = this.frame();
      if ("hang" in f) throw new Error("the hang frame is Claude-only: this fake Codex transport has no turn to abort");
      const deliver = (): void => {
        const status = "failure" in f ? "failed" : "completed";
        if ("prose" in f) this.push({ kind: "activity", method: "item/completed",
          params: { threadId: "th-revision", item: { type: "agentMessage", text: f.prose } } });
        if (!("failure" in f) && !("prose" in f)) this.push({ kind: "activity", method: "item/tool/call", requestId: n,
          params: { threadId: "th-revision", turnId: "tn-revision", callId: `call-${n}`,
            tool: "ask" in f ? "ask_user" : "done" in f ? "signal_done" : "submit_plan",
            arguments: "ask" in f ? { questions: [{ question: "Which target?", header: "Target" }] } : "plan" in f ? { plan_md: f.plan } : {} } });
        this.push({ kind: "turn_completed", method: "turn/completed", threadId: "th-revision", turnId: "tn-revision", status,
          params: { threadId: "th-revision", turn: { id: "tn-revision", status,
            ...(status === "failed" ? { error: { codexErrorInfo: { httpConnectionFailed: { httpStatusCode: 429 } } } } : {}) } } });
      };
      // A real child/advice failure boundary can settle before the fake provider
      // emits the lead's next candidate, without holding turn/start's reply.
      if ("waitFor" in f && f.waitFor) void f.waitFor.then(deliver);
      else deliver();
      result = { turn: { id: "tn-revision" } };
    }
    return Promise.resolve(result as T);
  }
  installServerRequestInterceptor(): () => void { return () => {}; }
  notify(): void {}
  respond(): void {}
  notifications(): AsyncIterableIterator<CodexNotification> {
    return {
      next: () => this.queue.length ? Promise.resolve({ value: this.queue.shift()!, done: false })
        : new Promise(resolve => { this.waiter = resolve; }),
      [Symbol.asyncIterator]() { return this; },
    };
  }
  close(): Promise<void> {
    this.waiter?.({ value: undefined, done: true });
    this.waiter = undefined;
    return Promise.resolve();
  }
}
