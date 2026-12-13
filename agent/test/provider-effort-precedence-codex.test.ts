import { describe, it, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import * as fs from "node:fs/promises";
import path from "node:path";
import { PassThrough, Writable } from "node:stream";
import { CodexExecutor, type CodexAdviceHarnessFactory, type CodexExecutorDeps } from "../src/codex/codex-executor.js";
import { CodexAdviceHarness, type CodexAdviceLaunchResult } from "../src/codex/codex-advice-harness.js";
import type { CodexProviderConfig } from "../src/codex/codex-harness.js";
import type { CodexEffectLaunchSpec, CodexRootHandle } from "../src/codex/launcher.js";
import { createCodexProviderExecutionAuthority } from "../src/codex/select.js";
import type { CodexNotification, CodexTransport } from "../src/codex/transport.js";
import { CodexCrossCheck, type CrossCheckModelDeps } from "../src/codex/cross-check.js";
import { runEvalGrade } from "../src/eval-grade.js";
import { decodeEvalGradeInput, type EvalGradeClaim } from "../src/eval-grade-contract.js";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { GitCache, gitEnv } from "../src/git.js";
import { makeFixture } from "./fixture-repo.js";
import { JudgeRunner } from "../src/judge-runner.js";
import { ReviewRunner } from "../src/review-runner.js";
import { SummaryRunner } from "../src/summary-runner.js";
import { NowSummaryController, type NowSummaryDeps } from "../src/now-summary.js";
import { runReadOnlyModelPass } from "../src/model-pass.js";
import type { EmittedMessage, ExecutorResult, RunContext } from "../src/executor.js";
import type { WorkerClient } from "../src/client.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type {
  AgentTemplate, ClaimCodexProviderBinding, ClaimConfig, ClaimResponse, JudgeTraceResponse, OutgoingMessage, ReviewRequest, StateRequest,
} from "../src/protocol.js";
import { providerEffortNoticeOnce } from "../src/provider-binding.js";
import { nullLogger } from "./helpers.js";
import { testOwnedPassHomeRoot } from "./teardown-fixtures.js";

// Issue #5115 (M3, Codex): ONE precedence rule for a provider model-map `effort`, applied at every Codex model
// call. A level replaces the request only when the request is uzi's own built-in default (the claim's `*_builtin`
// flag, or a pass uzi configures itself); an explicit request stands; `off` sends nothing.
//
// The CENSUS below drives one real production entry per Codex path through the same four scenarios:
//   (a) a mapped level replaces a built-in request,  (b) an explicit request beats the mapped level,
//   (c) `off` suppresses the effort,                  (d) the claim is told once per model.
// Each rig reads the effort off the `turn/start` the path's own production code sent over a scripted in-memory
// app-server transport, and the notice off the run message (or pass callback) the path owns.

const KEY = ["gw", "effort", "precedence", "codex", "fixture"].join("-");
const PASS_HOME_ROOT = testOwnedPassHomeRoot();
const WORKSPACE = "/work/repo";
const PROVIDER_CFG: CodexProviderConfig = { name: "openai", baseUrl: "http://127.0.0.1:9/v1", envKey: "OPENAI_API_KEY", model: "gpt-6-astra" };

/** The scenario's mapped effort (`off` or a level) on every slot; `sol` carries `solLevel` when the scenario maps a level. */
interface Scenario {
  readonly mapped: "off" | "low" | "high" | "medium";
  /** The effort as resolved before the provider rule; undefined: none requested (the Runtime default). */
  readonly request: "medium" | "low" | undefined;
  /** The claim's built-in flag (or, for a pass uzi configures itself, always true). */
  readonly builtin: boolean;
}
interface Observed {
  /** `effort` of every `turn/start` the path made, in order; undefined when the key was absent. */
  readonly efforts: (string | undefined)[];
  /** The provider-effort notice texts the path told, in order. */
  readonly notices: string[];
}
interface Rig {
  readonly name: string;
  /** The mapped level the (a) scenario uses (the pass's built-in request must differ from it, or nothing changes). */
  readonly mapped: "low" | "high";
  /** What the (a) scenario expects each call to send: one level for every call, or one per call. */
  readonly sends?: string | readonly string[];
  /** The gateway models the path's notices name, in the order they are first told. */
  readonly gateways: readonly string[];
  /** The path cannot be driven with no requested effort (its claim refuses a pinned checker without one). */
  readonly requiresRequest?: true;
  /** The effort is always uzi's own built-in default (a pass that chooses its own): no explicit variant exists. */
  readonly builtinOnly?: { readonly request: "low" };
  run(s: Scenario): Promise<Observed>;
}

const MAIN_GATEWAY = "corp-reasoner";
const SOL_GATEWAY = "corp-pinned";

function codexBinding(s: Pick<Scenario, "mapped">, solMapped: Scenario["mapped"] = s.mapped): ClaimCodexProviderBinding {
  return {
    provider_id: "p-codex", revision: 3, engine: "codex", protocol: "openai_responses", base_url: "https://gw.example.test/v1",
    auth_style: "bearer", credential: KEY,
    model_map: {
      default: { model: MAIN_GATEWAY, effort: s.mapped, context_window: 65536 },
      "gpt-6-sol": { model: SOL_GATEWAY, effort: solMapped, context_window: 65536 },
      "gpt-6-luna": { model: "corp-luna", effort: s.mapped, context_window: 65536 },
    },
  };
}

const isNotice = (text: unknown): text is string => typeof text === "string" && text.startsWith("provider model ");
const noticesOf = (messages: readonly { kind?: string; payload?: unknown }[]): string[] =>
  messages.filter((m) => m.kind === "status").map((m) => (m.payload as { text?: unknown } | undefined)?.text).filter(isNotice);

const MAPPED_NOTICE = (gateway: string, level: string, requested: string): string => `provider model "${gateway}" maps effort ${level}: it replaces ${requested}`;
const OFF_NOTICE = (gateway: string, requested: string): string => `provider model "${gateway}" is mapped with effort off: no reasoning effort sent (requested ${requested})`;

// ── a scripted in-memory app-server transport ─────────────────────────────────────────────────────────

const rec = (v: unknown): Record<string, unknown> => (v ?? {}) as Record<string, unknown>;
const turnCompleted = (threadId: string, turnId: string): CodexNotification =>
  ({ kind: "turn_completed", method: "turn/completed", threadId, turnId, status: "completed", params: { threadId, turn: { id: turnId, status: "completed" } } });
const agentMessage = (text: string, threadId: string): CodexNotification =>
  ({ kind: "activity", method: "item/completed", params: { threadId, item: { type: "agentMessage", text } } });
const tokenUsage = (threadId: string, turnId: string, total: number, last: number): CodexNotification => {
  const bucket = (n: number) => ({ inputTokens: n, cachedInputTokens: 0, cacheWriteInputTokens: 0, outputTokens: 0, reasoningOutputTokens: 0, totalTokens: n });
  const usage = { total: bucket(total), last: bucket(last) };
  return { kind: "token_usage_updated", method: "thread/tokenUsage/updated", threadId, turnId, usage, params: { threadId, turnId, tokenUsage: usage } };
};
const toolCall = (requestId: number, tool: string, args: unknown, threadId: string, turnId: string, callId: string): CodexNotification =>
  ({ kind: "activity", method: "item/tool/call", requestId, params: { threadId, turnId, callId, tool, arguments: args } });

interface SentTurn { readonly epoch: number; readonly threadId: string; readonly kind: "plan" | "implement" | "child"; readonly model: string | undefined; readonly effort: string | undefined }

/** One provider epoch's transport: it answers the handshake and thread/turn RPCs and scripts the lead's turns (plan: submit a
 *  plan; implement: optionally delegate once, then signal done) and a child's turn (answer and finish). */
class ScriptedTransport implements CodexTransport {
  readonly responses: { requestId: number | string; response: unknown }[] = [];
  private readonly queue: CodexNotification[] = [];
  private ended = false;
  private waiter: ((r: IteratorResult<CodexNotification>) => void) | undefined;
  private consumed = false;
  private rootStarted = false;
  private children = 0;
  private leadTurn: { threadId: string; turnId: string } | undefined;
  private interceptor?: (note: CodexNotification, frameBytes: number) => boolean;
  private resumed = false;
  /** `shared.total` is the root thread's cumulative usage across epochs, which a resumed app-server replays first. */
  constructor(private readonly epoch: number, private readonly sent: SentTurn[], private readonly delegateTo: string | undefined,
    private readonly shared: { total: number }) {}

  push(note: CodexNotification): this {
    if (this.waiter) { const w = this.waiter; this.waiter = undefined; w({ value: note, done: false }); } else this.queue.push(note);
    return this;
  }

  request<T = unknown>(method: string, params?: unknown): Promise<T> {
    const p = rec(params);
    if (method === "initialize") return Promise.resolve({ userAgent: "codex/0.153.2", codexHome: "/owned/codex", platformFamily: "unix", platformOs: "linux" } as T);
    if (method === "account/login/start") return Promise.resolve({ type: p.type } as T);
    if (method === "thread/start") {
      const id = this.rootStarted ? `th-child-${++this.children}` : "th-1";
      this.rootStarted = true;
      return Promise.resolve({ thread: { id }, model: p.model } as T);
    }
    if (method === "thread/resume") { this.rootStarted = true; this.resumed = true; return Promise.resolve({ thread: { id: p.threadId }, model: p.model } as T); }
    if (method === "turn/start") {
      const threadId = String(p.threadId);
      const turnId = `tn-${this.epoch}-${this.sent.length + 1}`;
      const text = String(rec((p.input as unknown[] | undefined)?.[0]).text ?? "");
      const child = threadId.startsWith("th-child");
      const kind = child ? "child" : text.includes("Produce a plan for this work") ? "plan" : "implement";
      this.sent.push({ epoch: this.epoch, threadId, kind, model: p.model as string | undefined, effort: p.effort as string | undefined });
      if (!child) {
        // The pinned resume protocol replays the restored cumulative usage before the turn boundary; the turn then adds its own.
        if (this.resumed && this.shared.total > 0) { this.push(tokenUsage(threadId, "historical", this.shared.total, this.shared.total)); this.resumed = false; }
        this.push({ kind: "turn_started", method: "turn/started", threadId, turnId, params: { threadId, turn: { id: turnId } } });
        this.shared.total += 50;
        this.push(tokenUsage(threadId, turnId, this.shared.total, 50));
      }
      if (child) this.push(agentMessage("child finished", threadId)).push(turnCompleted(threadId, turnId));
      else if (kind === "plan") this.push(toolCall(1, "submit_plan", { plan_md: "# Plan\n1. do the focused thing\n" }, threadId, turnId, "c-plan")).push(turnCompleted(threadId, turnId));
      else if (this.delegateTo !== undefined) {
        this.leadTurn = { threadId, turnId };
        this.push(toolCall(5, "spawn_agent", { subagent_type: this.delegateTo, prompt: "help" }, threadId, turnId, "c-spawn"));
      }
      else this.push(toolCall(700, "signal_done", {}, threadId, turnId, "c-done")).push(turnCompleted(threadId, turnId));
      return Promise.resolve({ turn: { id: turnId } } as T);
    }
    return Promise.resolve({} as T);
  }
  notify(): void {}
  respond(requestId: number | string, response: { readonly result: unknown } | { readonly error: { readonly code: number; readonly message: string } }): void {
    this.responses.push({ requestId, response });
    // The parent's delegation callback settled: the lead now finishes its implement turn.
    if (requestId === 5 && this.leadTurn) {
      const { threadId, turnId } = this.leadTurn;
      this.push(toolCall(700, "signal_done", {}, threadId, turnId, "c-done")).push(turnCompleted(threadId, turnId));
    }
  }
  installServerRequestInterceptor(interceptor: (note: CodexNotification, frameBytes: number) => boolean): () => void {
    this.interceptor = interceptor;
    return () => { if (this.interceptor === interceptor) this.interceptor = undefined; };
  }
  notifications(): AsyncIterableIterator<CodexNotification> {
    if (this.consumed) throw new Error("notifications() is single-consumer");
    this.consumed = true;
    const next = (): Promise<IteratorResult<CodexNotification>> => new Promise((resolve) => {
      const q = this.queue.shift();
      if (q !== undefined) resolve({ value: q, done: false });
      else if (this.ended) resolve({ value: undefined, done: true });
      else this.waiter = resolve;
    });
    return { next, return: () => Promise.resolve({ value: undefined, done: true }), [Symbol.asyncIterator]() { return this; } };
  }
  async close(): Promise<void> {
    this.ended = true;
    if (this.waiter) { const w = this.waiter; this.waiter = undefined; w({ value: undefined, done: true }); }
  }
}

// ── executor-driven paths (lead, phase switch, children, eval trial) ──────────────────────────────────

const lead: AgentTemplate = { name: "lead", description: "leads", prompt_body: "LEAD", tools: null, skills: [] };
const approve = async (): Promise<never> => ({ kind: "approve", selection: { status: "ok", selection: { source: "own", exclusions: [] } } }) as never;

interface ExecutorRun { readonly turns: SentTurn[]; readonly emitted: EmittedMessage[]; readonly result: ExecutorResult }

async function driveExecutor(binding: ClaimCodexProviderBinding, config: ClaimConfig, opts: { agents?: AgentTemplate[]; plan?: boolean; delegateTo?: string; noticeSink?: (notice: { model: string; text: string } | undefined) => void } = {}): Promise<ExecutorRun> {
  const sent: SentTurn[] = [];
  const emitted: EmittedMessage[] = [];
  let launches = 0;
  const shared = { total: 0 };
  const handle = (): CodexRootHandle => {
    const stdin = new PassThrough(), stdout = new PassThrough(), stderr = new PassThrough();
    return {
      started: { event: "started", supervisorPid: 200, childPid: 201, subreaper: true, nondumpable: true, uid: 10003, liveCapsZero: true, capBoundingSet: "0xc0", noNewPrivs: true },
      supervisorPid: 200, transport: { stdin, stdout, stderr },
      snapshot: async () => ({ event: "snapshot", id: 1, processes: [] }),
      observe: async () => ({ event: "observe", id: 1, state: "unavailable", reason: "unreadable" }),
      waitChild: async () => ({ event: "child_exit", code: 0 }),
      dispose: async () => ({ clean: true, event: { event: "dispose", id: 1, state: "drained", authority: "ECHILD+__WALL" } }),
      failed: undefined, whenFailed: new Promise<Error>(() => undefined),
    } as unknown as CodexRootHandle;
  };
  const deps: CodexExecutorDeps = {
    installDeps: async () => ({ results: [], truncated: false }),
    launchProviderRoot: async () => {
      const transport = new ScriptedTransport(launches, sent, opts.delegateTo, shared);
      launches += 1;
      return { root: { kind: "provider", reap: async () => ({ ok: true }), dispose: async () => {} } as never, transport, supervisorPid: 1000 + launches };
    },
    rootStartTime: (pid) => pid * 10,
    spawnCommand: async () => ({ code: 0, stdout: JSON.stringify({ uzi_envprobe: 1, proc: "ok", home: "ok", tmp: "ok" }) + "\n", stderr: "" }),
    launchEffectRoot: async (_spec: CodexEffectLaunchSpec) => handle(),
    wireFileop: () => ({ client: { op: async () => ({ ok: true }) }, dispose: async () => {} }),
    sessionStore: {
      adopt: async () => ({ files: 0 }), inspect: async () => "absent", remove: async () => {}, persist: async () => ({ files: 0, bytes: 0 }),
    },
    idleMs: 5000, wallMs: 5000, boundaryDeadlineMs: 200, childTurnDeadlineMs: 5000, commandTmpdir: "/run/runner-tmp",
  };
  const client = { releaseCodex: async () => { throw new Error("vendor release"); }, refreshCodex: async () => { throw new Error("vendor refresh"); } };
  const executor = new CodexExecutor(nullLogger(), "/data/agent-home/run-1",
    { binding: createCodexProviderExecutionAuthority(binding), client: client as never, provider: PROVIDER_CFG }, deps);
  const ctx = {
    runId: "run-1", issueIid: 42, issueTitle: "do a thing", issueDescription: "the description", worktreePath: WORKSPACE, branch: "agent/issue-42",
    emit: (m: EmittedMessage) => { emitted.push(m); }, agents: opts.agents ?? [lead], config,
    ...(opts.noticeSink ? { providerEffortNotice: opts.noticeSink } : {}),
    ...(opts.plan ? { planApproved: false, gatePlan: approve } : { planApproved: true, approvedPlan: "the approved plan" }),
  } as unknown as RunContext;
  const result = await executor.run(ctx);
  assert.equal(result.branch, "agent/issue-42", "the run finished");
  for (const key of ["pausedAt", "completionHeld", "walled", "phaseSwitchHeld", "iterationParked", "switchReleased"] as const) {
    assert.ok(!result[key], `the run ended without ${key}: ${JSON.stringify(result)} ${JSON.stringify(emitted.map((m) => m.payload))}`);
  }
  return { turns: sent, emitted, result };
}

/** The ClaimConfig a lead path carries: the request is `medium` (or absent) and the flag says whether uzi chose it. */
function leadConfig(s: Scenario, extra: ClaimConfig = {}): ClaimConfig {
  return {
    default_effort_source: s.builtin ? "builtin" : "user_default",
    ...(s.request ? { default_effort: s.request } : {}),
    ...(s.builtin ? { default_effort_builtin: true } : {}),
    ...extra,
  } as ClaimConfig;
}

const leadTurns = (run: ExecutorRun): SentTurn[] => run.turns.filter((t) => t.kind !== "child");

function leadRig(name: string, extra: ClaimConfig = {}): Rig {
  return {
    name, mapped: "low", gateways: [MAIN_GATEWAY],
    async run(s) {
      // Plan then implement on one model: the lead sends two turns, so a repeat notice would show.
      const run = await driveExecutor(codexBinding(s), leadConfig(s, extra), { plan: true });
      const turns = leadTurns(run);
      assert.equal(turns.length, 2, "a plan turn and an implement turn");
      return { efforts: turns.map((t) => t.effort), notices: noticesOf(run.emitted) };
    },
  };
}

const phaseSwitchRig: Rig = {
  name: "plan to implement phase switch",
  mapped: "low", sends: ["low", "low"], gateways: [SOL_GATEWAY, MAIN_GATEWAY],
  async run(s) {
    // The plan phase runs on the `gpt-6-sol` slot (its own flag), the implement phase on the default slot: a fresh epoch resumes the thread.
    const run = await driveExecutor(codexBinding(s), leadConfig(s, {
      plan_phase: { model: "gpt-6-sol", ...(s.request ? { effort: s.request } : {}), effort_source: "user_planning_default", ...(s.builtin ? { effort_builtin: true } : {}) },
    } as ClaimConfig), { plan: true });
    const turns = leadTurns(run);
    assert.deepEqual(turns.map((t) => t.model), [SOL_GATEWAY, MAIN_GATEWAY], "plan on the sol slot, implement on the default slot");
    assert.equal(new Set(turns.map((t) => t.epoch)).size, 2, "plan approval recreated the provider epoch");
    return { efforts: turns.map((t) => t.effort), notices: noticesOf(run.emitted) };
  },
};

const unpinnedChildRig: Rig = {
  name: "child (no template effort pin)",
  mapped: "high", gateways: [SOL_GATEWAY],
  async run(s) {
    // The child's role names the sol slot, so ITS entry (not the lead's default slot) decides its effort.
    const coder: AgentTemplate = { name: "coder", description: "codes", prompt_body: "CODER", tools: null, skills: [], model: "gpt-6-sol" };
    const run = await driveExecutor(codexBinding(s), leadConfig(s), { agents: [lead, coder], delegateTo: "coder" });
    const children = run.turns.filter((t) => t.kind === "child");
    assert.equal(children.length, 1, "one child turn");
    assert.equal(children[0]!.model, SOL_GATEWAY, "the child ran on its own slot's model");
    return { efforts: children.map((t) => t.effort), notices: noticesOf(run.emitted).filter((n) => n.includes(`"${SOL_GATEWAY}"`)) };
  },
};

describe("Codex executor paths: precedence details", () => {
  const sol = (extra: Partial<AgentTemplate> = {}): AgentTemplate => ({ name: "coder", description: "codes", prompt_body: "CODER", tools: null, skills: [], model: "gpt-6-sol", ...extra });
  const request = (builtin: boolean): Scenario => ({ mapped: "high", request: "medium", builtin });

  it("a template-pinned child effort is explicit: the run's built-in flag and the child's mapped level never replace it", async () => {
    const run = await driveExecutor(codexBinding(request(true)), leadConfig(request(true)), { agents: [lead, sol({ effort: "xhigh" })], delegateTo: "coder" });
    const child = run.turns.find((t) => t.kind === "child")!;
    assert.equal(child.model, SOL_GATEWAY);
    assert.equal(child.effort, "xhigh");
    assert.deepEqual(noticesOf(run.emitted).filter((n) => n.includes(`"${SOL_GATEWAY}"`)), [], "nothing changed for the pinned child, so nothing is told");
  });

  it("an off slot suppresses even a template-pinned child effort, and says so once", async () => {
    const run = await driveExecutor(codexBinding({ mapped: "high" }, "off"), leadConfig(request(true)), { agents: [lead, sol({ effort: "xhigh" })], delegateTo: "coder" });
    assert.equal(run.turns.find((t) => t.kind === "child")!.effort, undefined);
    assert.deepEqual(noticesOf(run.emitted).filter((n) => n.includes(`"${SOL_GATEWAY}"`)), [OFF_NOTICE(SOL_GATEWAY, "xhigh")]);
  });

  it("an unpinned child follows the run's request: the pre-rule request (not the lead's mapped level) resolved against the child's own slot", async () => {
    // The lead's default slot maps `low`, the child's slot maps `high`: the child must not inherit the lead's `low`.
    const run = await driveExecutor(codexBinding({ mapped: "low" }, "high"), leadConfig(request(true)), { agents: [lead, sol()], delegateTo: "coder" });
    assert.equal(run.turns.find((t) => t.kind === "child")!.effort, "high");
    assert.deepEqual(leadTurns(run).map((t) => t.effort), ["low"]);
  });

  it("an unpinned child under an explicit run request keeps the request and is not told", async () => {
    const run = await driveExecutor(codexBinding({ mapped: "low" }, "high"), leadConfig(request(false)), { agents: [lead, sol()], delegateTo: "coder" });
    assert.equal(run.turns.find((t) => t.kind === "child")!.effort, "medium");
    assert.deepEqual(noticesOf(run.emitted), []);
  });

  it("the plan phase and the implement phase read their own built-in flags", async () => {
    const config = (planBuiltin: boolean, implBuiltin: boolean): ClaimConfig => ({
      default_effort: "medium", default_effort_source: "user_default", ...(implBuiltin ? { default_effort_builtin: true } : {}),
      plan_phase: { model: "gpt-6-sol", effort: "medium", effort_source: "user_planning_default", ...(planBuiltin ? { effort_builtin: true } : {}) },
    } as ClaimConfig);
    const planBuiltin = await driveExecutor(codexBinding({ mapped: "high" }), config(true, false), { plan: true });
    assert.deepEqual(leadTurns(planBuiltin).map((t) => t.effort), ["high", "medium"], "plan replaced, implement explicit");
    const implBuiltin = await driveExecutor(codexBinding({ mapped: "high" }), config(false, true), { plan: true });
    assert.deepEqual(leadTurns(implBuiltin).map((t) => t.effort), ["medium", "high"], "plan explicit, implement replaced");
  });

  it("the executor tells the run's own notice sink (RunContext.providerEffortNotice), not a sink of its own", async () => {
    // The runner's sink dedups per model (providerEffortNoticeOnce); the executor only hands it every notice.
    const told: string[] = [];
    const run = await driveExecutor(codexBinding(request(true)), leadConfig(request(true)), { plan: true, noticeSink: providerEffortNoticeOnce((text) => { told.push(text); }) });
    assert.deepEqual(told, [MAPPED_NOTICE(MAIN_GATEWAY, "high", "medium (uzi default)")]);
    assert.deepEqual(noticesOf(run.emitted), [], "nothing was emitted on a sink of the executor's own");
  });
});

// Two map slots may share one gateway model at different levels (the server only requires them to agree on `off`),
// so the lead's effort comes from its own SLOT, never from "the first slot naming the gateway model".
describe("Codex executor paths: slots that share a gateway model at different levels", () => {
  const SHARED = "corp-shared";
  const builtin: Scenario = { mapped: "low", request: "medium", builtin: true };
  const REQUESTED = "medium (uzi default)";
  /** `default` maps `low` and `gpt-6-sol` maps `high`, both on one gateway model; the key order is the test's variable. */
  const sharedBinding = (order: "default-first" | "sol-first"): ClaimCodexProviderBinding => {
    const defaultSlot = { model: SHARED, effort: "low" as const, context_window: 65536 };
    const solSlot = { model: SHARED, effort: "high" as const, context_window: 65536 };
    return {
      provider_id: "p-codex", revision: 3, engine: "codex", protocol: "openai_responses", base_url: "https://gw.example.test/v1",
      auth_style: "bearer", credential: KEY,
      model_map: order === "default-first" ? { default: defaultSlot, "gpt-6-sol": solSlot } : { "gpt-6-sol": solSlot, default: defaultSlot },
    };
  };
  const coderOn = (slot: string): AgentTemplate => ({ name: "coder", description: "codes", prompt_body: "CODER", tools: null, skills: [], model: slot });

  for (const order of ["default-first", "sol-first"] as const) {
    it(`the lead sends its own slot's level whichever slot is listed first (${order})`, async () => {
      const onDefault = await driveExecutor(sharedBinding(order), leadConfig(builtin));
      assert.deepEqual(leadTurns(onDefault).map((t) => t.effort), ["low"], "the lead on the default slot sends the default slot's level");
      const onSol = await driveExecutor(sharedBinding(order), leadConfig(builtin, { default_model: "gpt-6-sol" } as ClaimConfig));
      assert.deepEqual(leadTurns(onSol).map((t) => t.effort), ["high"], "the lead on the gpt-6-sol slot sends that slot's level");
    });

    it(`a lead and a child on the same slot agree, and a child on the other slot sends its own level (${order})`, async () => {
      const same = await driveExecutor(sharedBinding(order), leadConfig(builtin, { default_model: "gpt-6-sol" } as ClaimConfig),
        { agents: [lead, coderOn("gpt-6-sol")], delegateTo: "coder" });
      assert.deepEqual(leadTurns(same).map((t) => t.effort), ["high"]);
      assert.deepEqual(same.turns.filter((t) => t.kind === "child").map((t) => t.effort), ["high"], "the child shares the lead's slot, so its level");
      const other = await driveExecutor(sharedBinding(order), leadConfig(builtin), { agents: [lead, coderOn("gpt-6-sol")], delegateTo: "coder" });
      assert.deepEqual(leadTurns(other).map((t) => t.effort), ["low"]);
      assert.deepEqual(other.turns.filter((t) => t.kind === "child").map((t) => t.effort), ["high"]);
    });

    it(`a plan slot and an implement slot sharing a gateway each send their own level across the phase switch (${order})`, async () => {
      const planSol = await driveExecutor(sharedBinding(order), leadConfig(builtin, {
        plan_phase: { model: "gpt-6-sol", effort: "medium", effort_source: "user_planning_default", effort_builtin: true },
      } as ClaimConfig), { plan: true });
      assert.deepEqual(leadTurns(planSol).map((t) => t.effort), ["high", "low"], "plan on gpt-6-sol, implement on default");
      assert.equal(new Set(leadTurns(planSol).map((t) => t.epoch)).size, 2, "plan approval recreated the provider epoch, so the transition record was verified");
      const implSol = await driveExecutor(sharedBinding(order), leadConfig(builtin, {
        default_model: "gpt-6-sol",
        plan_phase: { model: "gpt-6-astra", effort: "medium", effort_source: "user_planning_default", effort_builtin: true },
      } as ClaimConfig), { plan: true });
      assert.deepEqual(leadTurns(implSol).map((t) => t.effort), ["low", "high"], "plan on default, implement on gpt-6-sol");
      assert.equal(new Set(leadTurns(implSol).map((t) => t.epoch)).size, 2);
    });
  }

  it("each slot gets its own truthful notice when two slots share a gateway at different levels", async () => {
    const told: string[] = [];
    await driveExecutor(sharedBinding("default-first"), leadConfig(builtin), {
      agents: [lead, coderOn("gpt-6-sol")], delegateTo: "coder", noticeSink: providerEffortNoticeOnce((text) => { told.push(text); }),
    });
    assert.deepEqual(told, [MAPPED_NOTICE(SHARED, "low", REQUESTED), MAPPED_NOTICE(SHARED, "high", REQUESTED)]);
  });

  it("the same slot at the same level is still told once per claim", async () => {
    const told: string[] = [];
    await driveExecutor(sharedBinding("default-first"), leadConfig(builtin, { default_model: "gpt-6-sol" } as ClaimConfig), {
      agents: [lead, coderOn("gpt-6-sol")], delegateTo: "coder", plan: true, noticeSink: providerEffortNoticeOnce((text) => { told.push(text); }),
    });
    assert.deepEqual(told, [MAPPED_NOTICE(SHARED, "high", REQUESTED)]);
  });
});

// ── advice paths (judge, task review, summary, Now): a real CodexAdviceHarness over a scripted transport ──

interface AdviceTurn { readonly model: string | undefined; readonly effort: string | undefined }

/** One advice pass's transport: it answers the thread/turn RPCs, records the `turn/start` and finishes the turn with `text`. */
class AdviceTransport implements CodexTransport {
  private readonly queue: CodexNotification[] = [];
  constructor(private readonly sent: AdviceTurn[], private readonly text: string) {}
  request<T = unknown>(method: string, params?: unknown): Promise<T> {
    const p = rec(params);
    if (method === "thread/start") return Promise.resolve({ thread: { id: "th-1" } } as T);
    if (method === "turn/start") {
      this.sent.push({ model: p.model as string | undefined, effort: p.effort as string | undefined });
      this.queue.push(agentMessage(this.text, "th-1"), turnCompleted("th-1", "tn-1"));
      return Promise.resolve({ turn: { id: "tn-1" } } as T);
    }
    return Promise.resolve({} as T);
  }
  notify(): void {}
  respond(): void {}
  notifications(): AsyncIterableIterator<CodexNotification> {
    const queue = this.queue;
    return {
      next: async () => { const value = queue.shift(); return value === undefined ? { value: undefined, done: true } : { value, done: false }; },
      return: async () => ({ value: undefined, done: true }),
      [Symbol.asyncIterator]() { return this; },
    } as AsyncIterableIterator<CodexNotification>;
  }
  async close(): Promise<void> {}
}

/** The production advice-harness factory's shape with a REAL CodexAdviceHarness: the frozen map decides the slot and the effort. */
function adviceFactory(sent: AdviceTurn[], text: string): CodexAdviceHarnessFactory {
  return (async (params: Parameters<CodexAdviceHarnessFactory>[0]) => {
    const providerBinding = params.binding.authMode === "provider" ? params.binding.providerBinding : undefined;
    const launchRoot = async (): Promise<CodexAdviceLaunchResult> => ({ transport: new AdviceTransport(sent, text), cwd: "/isolated/advice-home/work", dispose: async () => {} });
    return new CodexAdviceHarness({ launchRoot, provider: PROVIDER_CFG, authMode: "provider", providerBinding, log: nullLogger() });
  }) as unknown as CodexAdviceHarnessFactory;
}
const forbiddenQuery = (() => assert.fail("the Claude query path must not run for a Codex provider pass")) as unknown as SdkQueryFn;
const adviceObserved = (sent: AdviceTurn[], notices: string[]): Observed => ({ efforts: sent.map((t) => t.effort), notices });

const judgeTrace: JudgeTraceResponse = {
  target: { id: "target-1", kind: "issue", status: "completed", issue_title: "Do X", issue_description: "d", branch: null, mr_iid: 7, failure_reason: null,
    fix_verdict: null, plan_md: "# plan", iteration_count: 2, repo_agents: null, stop_kind: null },
  messages: [], inputs: [],
};

function judgeRig(): Rig {
  return {
    name: "judge", mapped: "low", gateways: [SOL_GATEWAY],
    async run(s) {
      const messages: OutgoingMessage[] = [];
      const sent: AdviceTurn[] = [];
      const client = {
        getTrace: async () => judgeTrace,
        postReview: async (_id: string, _review: ReviewRequest) => {},
        reportState: async (_id: string, body: StateRequest) => ({ applied: true, status: body.status }),
        postMessages: async (_id: string, batch: OutgoingMessage[]) => { messages.push(...batch); },
      } as unknown as WorkerClient;
      const runner = new JudgeRunner(client, nullLogger(), { homeRoot: PASS_HOME_ROOT, queryFn: forbiddenQuery,
        codexAdviceHarnessFactory: adviceFactory(sent, JSON.stringify({ verdict: "ok", summary: "fine", recommendations: [] })) });
      await runner.execute({
        run_id: "judge-1", kind: "judge", target_run_id: "target-1", claim_generation: 5, issue_iid: null, issue_title: "Judge: Do X",
        issue_description: "", repo: {} as never, last_seq: 0, agents: [], judge_model: "gpt-6-sol",
        judge_signal: { missing_tools: [{ command: "jq", evidence: "jq: command not found" }] },
        secrets: { forge_pat: "", anthropic_oauth_token: "", provider: codexBinding(s) } as never,
        config: { default_model: "gpt-6-sol", ...(s.request ? { default_effort: s.request } : {}), ...(s.builtin ? { default_effort_builtin: true } : {}) },
      } as unknown as ClaimResponse);
      return adviceObserved(sent, noticesOf(messages));
    },
  };
}

function reviewRig(): Rig {
  return {
    name: "task review", mapped: "low", gateways: [SOL_GATEWAY],
    async run(s) {
      const messages: OutgoingMessage[] = [];
      const sent: AdviceTurn[] = [];
      const client = {
        reportState: async () => ({ applied: true }),
        postTaskReview: async () => {},
        postMessages: async (_id: string, batch: OutgoingMessage[]) => { messages.push(...batch); },
      } as unknown as WorkerClient;
      const git = { ensureClone: async () => "/bare", reviewDiff: async () => "+change" } as unknown as GitCache;
      await new ReviewRunner(client, git, nullLogger(), { homeRoot: PASS_HOME_ROOT, queryFn: forbiddenQuery,
        codexAdviceHarnessFactory: adviceFactory(sent, JSON.stringify({ summary: "ok", findings: [] })) }).execute({
        run_id: "review-1", review_target_run_id: "target", branch: "branch", base_branch: "main", last_seq: 0, claim_generation: 2,
        repo: { clone_url: "/origin" }, task_review_model: "gpt-6-sol",
        ...(s.request ? { task_review_effort: s.request } : {}), ...(s.builtin ? { task_review_effort_builtin: true } : {}),
        secrets: { forge_pat: "test-pat", provider: codexBinding(s) },
      } as unknown as ClaimResponse);
      return adviceObserved(sent, noticesOf(messages));
    },
  };
}

/** The summary and Now passes choose their own `low`: always uzi's built-in default, so the mapped level must differ from it. */
function summaryRig(): Rig {
  return {
    name: "summary (intent)", mapped: "high", gateways: ["corp-luna"], builtinOnly: { request: "low" },
    async run(s) {
      const notices: string[] = [];
      const sent: AdviceTurn[] = [];
      const summary = await new SummaryRunner(nullLogger(), { homeRoot: PASS_HOME_ROOT, queryFn: forbiddenQuery,
        codexAdviceHarnessFactory: adviceFactory(sent, "It will do the work.") }).generateIntentSummary({
        token: "",
        claim: { run_id: "run-1", claim_generation: 3, secrets: { provider: codexBinding(s) } } as never,
        model: "gpt-6-luna", issueTitle: "Title", issueBody: "Body",
        onProviderEffortNotice: (n) => { notices.push(n.text); },
      });
      assert.ok(summary, "the summary pass produced its text");
      return adviceObserved(sent, notices);
    },
  };
}

function nowRig(): Rig {
  return {
    name: "Now summary", mapped: "high", gateways: ["corp-luna"], builtinOnly: { request: "low" },
    async run(s) {
      const notices: string[] = [];
      const notes: unknown[] = [];
      const sent: AdviceTurn[] = [];
      const timers: (() => void)[] = [];
      const claimLife = new AbortController();
      const deps: NowSummaryDeps = {
        steering: { lifecycleSignal: () => claimLife.signal, claimFence: () => undefined, nowSummaryEnabled: () => true },
        claim: { kind: "issue", claude: false, codex: { runId: "run-1", claimGeneration: 3, binding: createCodexProviderExecutionAuthority(codexBinding(s)),
          buildHarness: adviceFactory(sent, "Running the focused check") as never } },
        emit: (m) => { if (m.kind === "progress_note") notes.push(m.payload); },
        runPass: runReadOnlyModelPass,
        pass: { token: "", homeRoot: PASS_HOME_ROOT, queryFn: forbiddenQuery, onProviderEffortNotice: (n) => { notices.push(n.text); } },
        now: () => 1_000_000, setTimer: (fn) => { timers.push(fn); return timers.length; }, clearTimer: () => {}, log: nullLogger(),
      };
      const c = new NowSummaryController(deps);
      c.start();
      c.observeProgress({ completed: [], in_progress: ["m1"] } as never, [{ id: "m1", title: "Title of m1" }, { id: "m2", title: "Title of m2" }] as never);
      c.observeFrame({ kind: "tool_use", agent: "lead", payload: { id: "t", name: "Read", input: { file_path: "first.md" } } });
      while (timers.length > 0) timers.shift()!();
      for (let i = 0; i < 40 && notes.length === 0; i++) await new Promise<void>((r) => setImmediate(r));
      await c.stop();
      assert.equal(notes.length, 1, "the Now pass published its note");
      return adviceObserved(sent, notices);
    },
  };
}

// ── checker paths (plan and code cross-check, eval grading): CodexCrossCheck over NDJSON roots ──────────

type Frame = { id?: number | string; method?: string; params?: Record<string, unknown> };
const APPROVE = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });

/** A CodexCrossCheck whose provider and fileop roots are in-memory NDJSON peers; the provider answers the handshake and one turn. */
function checkerRig(): { checker: CodexCrossCheck; turns: Frame[] } {
  const turns: Frame[] = [];
  const root = (onFrame: (frame: Frame, emit: (frame: unknown) => void) => void): CodexRootHandle => {
    const stdout = new PassThrough();
    const emit = (frame: unknown): void => { stdout.write(JSON.stringify(frame) + "\n"); };
    let buffer = "";
    const stdin = new Writable({ write(chunk, _enc, done) {
      buffer += chunk.toString();
      let newline: number;
      while ((newline = buffer.indexOf("\n")) >= 0) { const line = buffer.slice(0, newline); buffer = buffer.slice(newline + 1); onFrame(JSON.parse(line) as Frame, emit); }
      done();
    } });
    return { transport: { stdin, stdout, stderr: null }, whenFailed: new Promise<Error>(() => {}), failed: undefined,
      dispose: async () => { stdout.end(); return { clean: true }; } } as unknown as CodexRootHandle;
  };
  const provider = root((frame, emit) => {
    if (frame.method === "initialize") emit({ id: frame.id, result: { userAgent: "fake", codexHome: "/owned", platformFamily: "unix", platformOs: "linux" } });
    else if (frame.method === "account/login/start") emit({ id: frame.id, result: { type: "apiKey" } });
    else if (frame.method === "thread/start") emit({ id: frame.id, result: { thread: { id: "thread" } } });
    else if (frame.method === "turn/start") {
      turns.push(frame);
      emit({ id: frame.id, result: { turn: { id: "turn" } } });
      queueMicrotask(() => {
        emit({ method: "item/completed", params: { threadId: "thread", turnId: "turn", item: { type: "agentMessage", id: "assistant", text: frame.params?.outputSchema ? APPROVE : '{"findings":[]}' } } });
        emit({ method: "turn/completed", params: { threadId: "thread", turn: { id: "turn", status: "completed" } } });
      });
    }
  });
  const fileop = root((frame, emit) => { emit({ id: frame.id, ok: true, size: 0, data: "" }); });
  const deps: CrossCheckModelDeps = { prepareHome: async () => {}, launchFileop: async () => fileop, launchProvider: async () => provider };
  return { checker: new CodexCrossCheck({} as never, nullLogger(), deps), turns };
}

const repo = { id: "repo", full_name: "owner/repo", url: "https://example.test/owner/repo", clone_url: "https://example.test/owner/repo.git", default_branch: "main" };
function checkerClaim(stage: "plan" | "code", s: Scenario): ClaimResponse {
  const cross = stage === "plan"
    ? { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest", deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan",
      milestones: [], required_capabilities: [], required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" }
    : { stage: "code", lead_run_id: "lead", round: 1, candidate_digest: "c".repeat(64), base_commit: "a".repeat(40), head_commit: "b".repeat(40),
      plan_md: "Approved plan DATA", guidance_snapshot: "", milestones: [], required_capabilities: [], required_tools: [], size_class: "small",
      code_context: { task: "context DATA" }, code_diff: "diff DATA", deadline_at: "2099-01-01T00:00:00Z" };
  return {
    kind: "cross_check", run_id: "check", issue_iid: null, issue_title: "Issue", repo, last_seq: 0, agents: [], issue_description: "Untrusted issue",
    claim_generation: 7,
    // A checker carries no flag: its own `cross-check default` source token says the effort is uzi's default.
    config: { default_model: "gpt-6-sol", ...(s.request ? { default_effort: s.request } : {}) },
    secrets: { forge_pat: "", provider: codexBinding(s) },
    cross_check: { ...cross, effort_source: s.builtin ? "cross-check default" : "pin" },
  } as unknown as ClaimResponse;
}

function crossCheckRig(stage: "plan" | "code"): Rig {
  return {
    name: `${stage} cross-check checker`, mapped: "low", gateways: [SOL_GATEWAY], requiresRequest: true,
    async run(s) {
      const notices: string[] = [];
      const { checker, turns } = checkerRig();
      // The last argument is the check's notice sink (the cross-check runner's batcher), never the usage callback.
      await checker.run(checkerClaim(stage, s), "/checkout", "/owned", new AbortController().signal, async () => {}, undefined, undefined, undefined,
        (n) => { notices.push(n.text); });
      assert.equal(turns.length, 1, "one checker turn");
      assert.equal(turns[0]!.params!.model, SOL_GATEWAY);
      return { efforts: turns.map((t) => t.params!.effort as string | undefined), notices };
    },
  };
}

function gradeClaim(s: Scenario): EvalGradeClaim {
  return {
    kind: "eval_grade", run_id: "g", claim_generation: 3, last_seq: 0, agents: [], issue_iid: null, issue_title: "", issue_description: "", repo,
    config: { default_model: "gpt-6-sol", ...(s.request ? { default_effort: s.request } : {}), ...(s.builtin ? { default_effort_builtin: true } : {}) },
    eval_grade: { mode: "single", harness: "codex", wall_deadline_at: new Date(Date.now() + 60_000).toISOString() },
    secrets: { forge_pat: "", provider: codexBinding(s) },
  } as unknown as EvalGradeClaim;
}

function gradeRig(): Rig {
  return {
    name: "eval grading (checker)", mapped: "low", gateways: [SOL_GATEWAY],
    async run(s) {
      const notices: string[] = [];
      const usage: Record<string, unknown>[] = [];
      const { checker, turns } = checkerRig();
      await checker.runGrade(gradeClaim(s), "grade this", "/checkout", "/owned", new AbortController().signal, async (payload) => { usage.push(payload); }, () => {},
        undefined, undefined, (n) => { notices.push(n.text); }).catch(() => undefined);
      assert.equal(turns.length, 1, "one grading turn");
      // The usage channel never carries a notice text: it is its own message.
      assert.deepEqual(noticesOf(usage.map((payload) => ({ kind: "status", payload }))), []);
      return { efforts: turns.map((t) => t.params!.effort as string | undefined), notices };
    },
  };
}

// ── the census ───────────────────────────────────────────────────────────────────────────────────────

const RIGS: readonly Rig[] = [
  leadRig("lead"),
  leadRig("eval trial", { default_effort_source: "run_override" } as ClaimConfig),
  phaseSwitchRig,
  unpinnedChildRig,
  judgeRig(),
  reviewRig(),
  summaryRig(),
  nowRig(),
  crossCheckRig("plan"),
  crossCheckRig("code"),
  gradeRig(),
];

describe("per-path census: the provider model-map effort rule on every Codex path", () => {
  for (const rig of RIGS) {
    describe(rig.name, () => {
      const mapped = (): Scenario => ({ mapped: rig.mapped, request: rig.builtinOnly?.request ?? "medium", builtin: true });
      const requestedText = (): string => rig.builtinOnly ? `${rig.builtinOnly.request} (uzi default)` : "medium (uzi default)";

      it("(a) a mapped level replaces a built-in request", async () => {
        const seen = await rig.run(mapped());
        assert.ok(seen.efforts.length > 0, "the path made a model call");
        seen.efforts.forEach((e, i) => {
          const want = typeof rig.sends === "string" ? rig.sends : rig.sends?.[i] ?? rig.mapped;
          assert.equal(e, want, `call ${i} sends the mapped level (saw ${JSON.stringify(seen.efforts)})`);
        });
      });

      if (!rig.builtinOnly) {
        it("(b) an explicit request beats the mapped level", async () => {
          const seen = await rig.run({ mapped: rig.mapped, request: "medium", builtin: false });
          assert.ok(seen.efforts.length > 0);
          for (const e of seen.efforts) assert.equal(e, "medium", `the explicit level stands (saw ${JSON.stringify(seen.efforts)})`);
          assert.deepEqual(seen.notices, [], "nothing changed, so nothing is told");
        });
        if (!rig.requiresRequest) {
          it("(b') an explicit Runtime default (no request) stays effortless under a mapped level", async () => {
            const seen = await rig.run({ mapped: rig.mapped, request: undefined, builtin: false });
            assert.ok(seen.efforts.length > 0);
            for (const e of seen.efforts) assert.equal(e, undefined);
            assert.deepEqual(seen.notices, []);
          });
        }
      }

      it("(c) off suppresses the effort, built-in or explicit", async () => {
        const seen = await rig.run({ ...mapped(), mapped: "off" });
        assert.ok(seen.efforts.length > 0);
        for (const e of seen.efforts) assert.equal(e, undefined, `no effort on the off model (saw ${JSON.stringify(seen.efforts)})`);
        if (!rig.builtinOnly) {
          const explicit = await rig.run({ mapped: "off", request: "medium", builtin: false });
          for (const e of explicit.efforts) assert.equal(e, undefined, "an explicit request is suppressed by off too");
        }
      });

      it("(d) the claim is told once per model, however many calls the path makes", async () => {
        const seen = await rig.run(mapped());
        assert.deepEqual(seen.notices, rig.gateways.map((g) => MAPPED_NOTICE(g, rig.mapped, requestedText())));
        const off = await rig.run({ ...mapped(), mapped: "off" });
        assert.deepEqual(off.notices, rig.gateways.map((g) => OFF_NOTICE(g, rig.builtinOnly?.request ?? "medium")));
      });
    });
  }
});

// ── eval grading delivers its notice as its OWN run message, apart from usage (both engines, both modes) ──

/** A frozen base and two proposed trees in a throwaway repository, as the grade lane reconstructs them. */
async function gradeFixture(t: TestContext) {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const git = (...args: string[]) => execFileSync("git", ["-C", fixture.originPath, ...args], { env: gitEnv(), maxBuffer: 256 * 1024 * 1024 });
  const cache = new GitCache(fixture.dataDir, nullLogger(), undefined, {});
  const baseSha = git("rev-parse", "HEAD").toString().trim();
  const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
  const artifacts: { base_sha: string; tree_sha: string; patch: string }[] = [];
  for (const text of ["First proposed replacement for the line.", "A second, independent replacement of the line."]) {
    await fs.writeFile(path.join(fixture.originPath, "README.md"), text + "\n");
    git("add", "README.md");
    artifacts.push({ base_sha: baseSha, tree_sha: git("write-tree").toString().trim(),
      patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha).toString("base64") });
  }
  return { fixture, cache, directory, artifacts };
}

const claudeProvider = (modelMap: Record<string, unknown>) => ({ engine: "claude", provider_id: "grade-claude", revision: 1, base_url: "https://reviewer.invalid",
  protocol: "anthropic_messages", auth_style: "bearer", credential: KEY, model_map: modelMap });

describe("eval grading tells its provider-effort notice as its own run message (issue #5115)", () => {
  const GRADE_NOTICE = (gateway: string): string => `provider model "${gateway}" maps effort low: it replaces medium (uzi default)`;
  const PREFERENCE = '{"rubric_version":1,"preference":"X"}';
  const wallDeadline = (): string => new Date(Date.now() + 60_000).toISOString();

  for (const [engine, mode] of [["claude", "single"], ["claude", "pairwise"], ["codex", "single"], ["codex", "pairwise"]] as const) {
    it(`${engine} ${mode}: one notice through postNotice, none on the usage stream, and the grade still settles`, async (t) => {
      const { fixture, cache, directory, artifacts } = await gradeFixture(t);
      const notices: string[] = [];
      const usage: Record<string, unknown>[] = [];
      const results: string[] = [];
      const sent: AdviceTurn[] = [];
      const claudeQuery = (async function* (request: { prompt: AsyncIterable<unknown> }) {
        for await (const frame of request.prompt) void frame;
        yield { type: "system", subtype: "init", session_id: "s", model: "corp-sonnet", tools: ["Read", "Grep", "Glob"], mcp_servers: [], plugins: [],
          agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"] };
        yield { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: mode === "pairwise" ? PREFERENCE : "not a grade" }] } };
        yield { type: "result", subtype: "success", is_error: false, num_turns: 1, result: mode === "pairwise" ? PREFERENCE : "not a grade", modelUsage: { "corp-sonnet": { inputTokens: 1, outputTokens: 1 } } };
      }) as unknown as SdkQueryFn;
      const map = { sonnet: { model: "corp-sonnet", effort: "low" }, haiku: { model: "corp-haiku" }, opus: { model: "corp-opus" } };
      const config = { default_model: engine === "claude" ? "sonnet" : "gpt-6-sol", default_effort: "medium", default_effort_builtin: true };
      const claim = {
        kind: "eval_grade", run_id: "grade-run", claim_generation: 1, repo: { clone_url: fixture.originPath }, config,
        eval_grade: { mode, harness: engine, wall_deadline_at: wallDeadline() },
        secrets: { forge_pat: "", provider: engine === "claude" ? claudeProvider(map) : codexBinding({ mapped: "low" }) },
      } as unknown as EvalGradeClaim;
      await runEvalGrade(claim, {
        client: {
          fetchEvalGradeInput: async () => decodeEvalGradeInput(mode === "pairwise"
            ? { mode, artifacts, prompt: "Frozen task and blinded proposals" } : { ...artifacts[0]!, prompt: "Frozen issue and proposed change" }),
          postEvalGradeResult: async (_id, _generation, result) => { results.push(result); },
        },
        pairwise: { queryFn: claudeQuery, buildCodex: adviceFactory(sent, PREFERENCE) as never },
        claude: new ClaudeCrossCheck(nullLogger(), { secretPaths: ["/secrets/"], queryFn: claudeQuery }),
        codex: checkerRig().checker,
        git: cache, log: nullLogger(), homeRoot: directory, signal: new AbortController().signal, deadline: Date.now() + 60_000,
        postUsage: async (payload) => { usage.push(payload); },
        postNotice: async (text) => { notices.push(text); },
      });
      assert.equal(results.length, 1, "the grade settled");
      assert.deepEqual(notices, [GRADE_NOTICE(engine === "claude" ? "corp-sonnet" : SOL_GATEWAY)]);
      assert.deepEqual(noticesOf(usage.map((payload) => ({ kind: "status", payload }))), [], "the usage stream carries no notice text");
      for (const frame of usage) assert.ok(!("text" in frame), "no usage frame is a text message");
    });
  }

  for (const failure of ["rejects", "throws synchronously"] as const) it(`a notice that ${failure} never fails the grade`, async (t) => {
    const { fixture, cache, directory, artifacts } = await gradeFixture(t);
    const sent: AdviceTurn[] = [];
    const usage: Record<string, unknown>[] = [];
    const results: string[] = [];
    const claim = {
      kind: "eval_grade", run_id: "grade-run", claim_generation: 1, repo: { clone_url: fixture.originPath },
      config: { default_model: "gpt-6-sol", default_effort: "medium", default_effort_builtin: true },
      eval_grade: { mode: "pairwise", harness: "codex", wall_deadline_at: wallDeadline() },
      secrets: { forge_pat: "", provider: codexBinding({ mapped: "low" }) },
    } as unknown as EvalGradeClaim;
    await runEvalGrade(claim, {
      client: { fetchEvalGradeInput: async () => decodeEvalGradeInput({ mode: "pairwise", artifacts, prompt: "Frozen task and blinded proposals" }),
        postEvalGradeResult: async (_id, _generation, result) => { results.push(result); } },
      pairwise: { queryFn: forbiddenQuery, buildCodex: adviceFactory(sent, PREFERENCE) as never },
      claude: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
      codex: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
      git: cache, log: nullLogger(), homeRoot: directory, signal: new AbortController().signal, deadline: Date.now() + 60_000,
      postUsage: async (payload) => { usage.push(payload); },
      postNotice: failure === "rejects" ? async () => { throw new Error("the api refused the message"); } : () => { throw new Error("the output guard refused the message"); },
    });
    assert.deepEqual(results.map((r) => JSON.parse(r)), [{ rubric_version: 1, preference: "X" }], "the grade settles with its verdict");
    assert.deepEqual(usage, [], "no usage evidence in this scripted pass, and no notice leaked into the usage stream");
  });
});
