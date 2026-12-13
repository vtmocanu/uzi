import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { Options as SdkOptions, SDKMessage, AgentDefinition } from "@anthropic-ai/claude-agent-sdk";
import { buildSdkOptions, ClaudeHarness, type ClaudeTurnConfig, type SettingsProbeTimers } from "../src/claude-harness.js";
import { buildChatSdkOptions, buildChatSystemPrompt, UZI_SRC_DIR } from "../src/chat-executor.js";
import { buildJobResultServer, buildJobSdkOptions, laneJobSurface } from "../src/job-runner.js";
import { buildClaudeCrossCheckOptions } from "../src/claude-cross-check.js";
import { ClaudeAdviceHarness } from "../src/claude-advice-harness.js";
import { applyProviderSubagentEffort, fillSubagentEffort, pinnedSubagentEfforts } from "../src/agents.js";
import { buildSdkEnv, PROTECTED_ENV_KEYS, type SdkCredential } from "../src/sdk-env.js";
import { decodeProviderBinding, providerEffortOff, sdkCredentialFromBinding } from "../src/provider-binding.js";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import { PhaseSwitchUnverifiedError, type PhaseSwitchCause } from "../src/phase-switch-unverified.js";
import type { RunTurnRequest } from "../src/harness.js";
import type { AgentTemplate, ClaimClaudeProviderBinding } from "../src/protocol.js";
import type { PlanVerdict } from "../src/steering.js";
import type { RunContext } from "../src/executor.js";
import { nonexistentWorktreeFactory, nullLogger } from "./helpers.js";

// Issue #5115 (M2, Claude): a provider model-map entry whose effort is "off" sends no effort on any
// call whose model resolves to it. This file pins each production mechanism in isolation (the env
// capability, the options choke points, subagent definitions, the phase-switch barrier); the real CLI's
// wire behaviour is proved in provider-effort-off.integration.test.ts.

const KEY = ["gw", "effort", "off", "unit", "words"].join("-");
const HOME = "/data/agent-home";
const nonexistentWorktree = nonexistentWorktreeFactory("uzi-effort-off");

/** The claim's `provider` block, as the api serialises it. */
function claimProvider(modelMap: Record<string, unknown>): Record<string, unknown> {
  return {
    provider_id: "p-1", revision: 3, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/anthropic",
    auth_style: "bearer", credential: KEY, model_map: modelMap,
  };
}
function decoded(modelMap: Record<string, unknown>): ClaimClaudeProviderBinding {
  const b = decodeProviderBinding({ provider: claimProvider(modelMap) });
  assert.ok(b && b.engine === "claude");
  return b;
}
function credentialOf(modelMap: Record<string, unknown>): Extract<SdkCredential, { kind: "provider" }> {
  const c = sdkCredentialFromBinding(decoded(modelMap));
  assert.equal(c.kind, "provider");
  return c as Extract<SdkCredential, { kind: "provider" }>;
}

const MAP = {
  opus: { model: "Corp-Opus", effort: "off" },
  sonnet: { model: "corp-sonnet", effort: "high" },
  haiku: { model: "corp-haiku" },
};

describe("CLAUDE_CODE_MODEL_CAPABILITIES (the env half of effort off)", () => {
  it("lists each off entry's lowercased gateway model once, and only those", () => {
    const env = buildSdkEnv(credentialOf({ ...MAP, fable: { model: "corp-opus", effort: "off" } }), HOME);
    assert.equal(env.CLAUDE_CODE_MODEL_CAPABILITIES, "corp-opus=-effort", "lowercased, deduplicated, no level entry");
    assert.equal(env.ANTHROPIC_DEFAULT_OPUS_MODEL, "Corp-Opus", "the model env keeps the gateway's own spelling");
  });

  it("covers the haiku slot, which also feeds ANTHROPIC_SMALL_FAST_MODEL", () => {
    const env = buildSdkEnv(credentialOf({ sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku", effort: "off" } }), HOME);
    assert.equal(env.ANTHROPIC_SMALL_FAST_MODEL, "corp-haiku");
    assert.equal(env.CLAUDE_CODE_MODEL_CAPABILITIES, "corp-haiku=-effort");
  });

  it("joins several entries with a semicolon", () => {
    const env = buildSdkEnv(credentialOf({
      opus: { model: "o", effort: "off" }, sonnet: { model: "s", effort: "off" }, haiku: { model: "h", effort: "low" },
    }), HOME);
    assert.deepEqual(env.CLAUDE_CODE_MODEL_CAPABILITIES?.split(";").sort(), ["o=-effort", "s=-effort"]);
  });

  it("is absent with no off entry (levels or no effort) and in OAuth mode", () => {
    const none = buildSdkEnv(credentialOf({ opus: { model: "o", effort: "max" }, sonnet: { model: "s" }, haiku: { model: "h", effort: "low" } }), HOME);
    assert.equal(none.CLAUDE_CODE_MODEL_CAPABILITIES, undefined);
    assert.equal(buildSdkEnv({ kind: "oauth", token: "oauth-fixture-not-a-token" }, HOME).CLAUDE_CODE_MODEL_CAPABILITIES, undefined);
  });

  it("is a protected key: a provisioned tool env can neither add nor replace it", () => {
    assert.ok(PROTECTED_ENV_KEYS.has("CLAUDE_CODE_MODEL_CAPABILITIES"));
    const hostile = { CLAUDE_CODE_MODEL_CAPABILITIES: "corp-opus=+effort;corp-sonnet=-effort" };
    assert.equal(buildSdkEnv(credentialOf({ sonnet: { model: "s" }, haiku: { model: "h" } }), HOME, hostile).CLAUDE_CODE_MODEL_CAPABILITIES, undefined);
    assert.equal(buildSdkEnv(credentialOf(MAP), HOME, hostile).CLAUDE_CODE_MODEL_CAPABILITIES, "corp-opus=-effort");
    assert.equal(buildSdkEnv({ kind: "oauth", token: "oauth-fixture-not-a-token" }, HOME, hostile).CLAUDE_CODE_MODEL_CAPABILITIES, undefined);
  });
});

describe("providerEffortOff resolves the model the SDK receives to a map entry", () => {
  const map = decoded(MAP).model_map;
  it("by alias key, by gateway id (case-insensitive) and for the default slot", () => {
    assert.equal(providerEffortOff(map, "opus"), true);
    assert.equal(providerEffortOff(map, "Corp-Opus"), true);
    assert.equal(providerEffortOff(map, "corp-opus"), true);
    assert.equal(providerEffortOff(map, "sonnet"), false, "sonnet is a level entry");
    assert.equal(providerEffortOff(map, "corp-haiku"), false, "no effort key");
    assert.equal(providerEffortOff(map, undefined), false, "an unset model is the sonnet slot");
    assert.equal(providerEffortOff(map, "inherit"), false);
    const sonnetOff = decoded({ ...MAP, sonnet: { model: "corp-sonnet", effort: "off" } }).model_map;
    assert.equal(providerEffortOff(sonnetOff, undefined), true);
    assert.equal(providerEffortOff(sonnetOff, ""), true);
    assert.equal(providerEffortOff(sonnetOff, "inherit"), true);
  });
  it("is false for an unmapped model and without a provider map", () => {
    assert.equal(providerEffortOff(map, "claude-opus-5-5"), false);
    assert.equal(providerEffortOff(undefined, "opus"), false);
  });
});

const baseConfig: ClaudeTurnConfig = {
  cwd: "/tmp/uzi-off", env: {}, skillsPluginPath: "/tmp/uzi-off-plugin", skills: [], systemPrompt: "sys", agents: {}, mcpServers: {}, preToolUse: [],
};

describe("no options.effort for a call whose model resolves to an off entry", () => {
  const providerModelMap = decoded(MAP).model_map;
  for (const [model, off] of [["opus", true], ["Corp-Opus", true], ["sonnet", false], ["corp-sonnet", false], ["haiku", false]] as const) {
    it(`run lane: ${model} ${off ? "sends none" : "keeps the requested level"}`, () => {
      const options = buildSdkOptions({ ...baseConfig, model, effort: "high", providerModelMap });
      assert.equal("effort" in options, !off);
      if (!off) assert.equal(options.effort, "high");
    });
  }
  it("run lane: a vendor config (no provider map) is unchanged", () => {
    assert.equal(buildSdkOptions({ ...baseConfig, model: "opus", effort: "high" }).effort, "high");
  });

  it("chat", () => {
    const build = (model: string) => buildChatSdkOptions({
      env: {}, systemPrompt: buildChatSystemPrompt(), cwd: UZI_SRC_DIR, log: nullLogger(), secretPaths: [], model, effort: "xhigh", providerModelMap,
    });
    assert.equal("effort" in build("opus"), false);
    assert.equal(build("sonnet").effort, "xhigh");
  });

  for (const lane of [false, true]) {
    it(`job (${lane ? "lane" : "plain"})`, () => {
      const rs = buildJobResultServer({});
      const build = (model: string) => buildJobSdkOptions({
        env: {}, systemPrompt: "s", workDir: "/data/jobs/run/work", log: nullLogger(), secretPaths: [], resultServer: rs.server, toolNames: rs.toolNames,
        model, effort: "low", providerModelMap,
        ...(lane ? { lane: { surface: laneJobSurface(undefined), gate: { passed: false }, fetchServer: {} as never } } : {}),
      });
      assert.equal("effort" in build("opus"), false);
      assert.equal(build("corp-sonnet").effort, "low");
    });
  }

  it("cross-check and grading checker", () => {
    const credential = credentialOf(MAP);
    const build = (model: string) => buildClaudeCrossCheckOptions({
      cwd: "/checkout", homeDir: HOME, credential, log: nullLogger(), secretPaths: [], gate: { passed: true }, brief: "b", model, effort: "high",
    });
    assert.equal("effort" in build("opus"), false);
    assert.equal(build("sonnet").effort, "high");
  });

  it("advice (summary, plan-contract coverage, review, judge, grading)", async () => {
    const seen: SdkOptions[] = [];
    const queryFn = ((params: { options: SdkOptions }) => {
      seen.push(params.options);
      return (async function* () { yield { type: "result", subtype: "success", is_error: false }; })();
    }) as unknown as SdkQueryFn;
    for (const model of ["opus", "sonnet"]) {
      const abort = new AbortController();
      await new ClaudeAdviceHarness({
        credential: credentialOf(MAP), homeDir: HOME, abort, queryFn, denyReason: "read-only", log: nullLogger(),
      }).run(
        { label: "review", systemPrompt: "s", prompt: "p", output: { kind: "text" }, signal: abort.signal, timeoutMs: 5000, model, effort: "high" },
        { onTerminal() {} },
      );
    }
    assert.equal("effort" in seen[0]!, false, "opus is off");
    assert.equal(seen[1]!.effort, "high", "sonnet keeps the requested level");
  });
});

describe("a subagent on an off entry carries no AgentDefinition effort", () => {
  const providerModelMap = decoded(MAP).model_map;
  const roster = (): Record<string, AgentDefinition> => ({
    inheriting: { description: "d", prompt: "p" },
    pinnedOff: { description: "d", prompt: "p", model: "opus", effort: "max" },
    onLevel: { description: "d", prompt: "p", model: "sonnet" },
    inheritKeyword: { description: "d", prompt: "p", model: "inherit" },
  });
  it("covers a pin, the lead's fill, and inherit/unset resolving to an off lead", () => {
    const filled = fillSubagentEffort(roster(), "high");
    applyProviderSubagentEffort(filled, pinnedSubagentEfforts(roster()), { model: "opus", effort: "high", builtin: false }, providerModelMap);
    assert.equal(filled.inheriting!.effort, undefined, "inherits the off lead");
    assert.equal(filled.inheritKeyword!.effort, undefined);
    assert.equal(filled.pinnedOff!.effort, undefined, "its own pin is dropped too");
    assert.equal(filled.onLevel!.effort, "high", "a subagent on a level entry keeps the fill");
  });
  it("an off subagent under a non-off lead is stripped; inheriting ones keep the fill", () => {
    const filled = fillSubagentEffort(roster(), "high");
    applyProviderSubagentEffort(filled, pinnedSubagentEfforts(roster()), { model: "sonnet", effort: "high", builtin: false }, providerModelMap);
    assert.equal(filled.inheriting!.effort, "high");
    assert.equal(filled.pinnedOff!.effort, undefined);
  });
});

describe("the phase-switch barrier expects no effort for an off model", () => {
  const config: ClaudeTurnConfig = baseConfig;
  const result = { type: "result", subtype: "success", result: "ok", is_error: false };
  const init = (extra: Record<string, unknown> = {}) => ({ type: "system", subtype: "init", session_id: "s1", ...extra });
  const timers: SettingsProbeTimers = { setTimeout: () => 1, clearTimeout: () => {} };

  async function drive(applied: Record<string, unknown>, frames: Record<string, unknown>[] = [init(), result]) {
    let consumed = 0;
    const queryFn = ((params: { prompt: AsyncIterable<unknown> }) => {
      const started = (async () => { const it = params.prompt[Symbol.asyncIterator](); if (!(await it.next()).done) consumed++; })();
      const gen = (async function* () { await started; if (consumed === 0) return; for (const f of frames) yield f; })();
      (gen as unknown as Record<string, unknown>)["getSettings"] = async () => ({ applied });
      return gen;
    }) as unknown as SdkQueryFn;
    const harness = new ClaudeHarness({
      queryFn, spawn: () => ({ pid: undefined }), kill: () => true, log: nullLogger(), contextUsageTimeoutMs: 2000, spawnedPids: new Set<number>(),
      homeDir: path.join(os.tmpdir(), "uzi-off-home-does-not-exist"), settingsProbe: { timers },
    });
    harness.prepareTurn(config, { pid: undefined });
    let verified = 0;
    const request: RunTurnRequest = {
      prompt: "p", systemPrompt: "sys", signal: new AbortController().signal, phase: "implement", agents: {}, leadSkills: [],
      verifyApplied: { model: "corp-opus", effortOff: true }, onPhaseVerified: () => { verified++; },
    };
    let error: unknown;
    try { for await (const _ of harness.startTurn(request).events) { /* drain */ } } catch (e) { error = e; }
    return { error, consumed, verified };
  }
  function assertHold(r: { error: unknown; consumed: number; verified: number }, cause: PhaseSwitchCause): PhaseSwitchUnverifiedError {
    assert.ok(r.error instanceof PhaseSwitchUnverifiedError, `expected a hold, got ${String(r.error)}`);
    assert.equal(r.error.cause, cause);
    return r.error;
  }

  it("admits applied.effort null and releases the prompt", async () => {
    const r = await drive({ model: "corp-opus", effort: null });
    assert.equal(r.error, undefined);
    assert.equal(r.consumed, 1);
    assert.equal(r.verified, 1);
  });
  it("holds, prompt never released, when the runtime still applies a level", async () => {
    const r = await drive({ model: "corp-opus", effort: "high" });
    const err = assertHold(r, "effort_mismatch");
    assert.equal(r.consumed, 0);
    assert.deepEqual(err.requested, { model: "corp-opus", effortOff: true }, "the recorded requested pair names effortOff, so the hold text can say no effort was expected");
    assert.deepEqual(err.observed, { model: "corp-opus", effort: "high" });
  });
  it("holds as malformed when the runtime reports no effort key at all (absence proves nothing)", async () => {
    const r = await drive({ model: "corp-opus" });
    assertHold(r, "malformed");
    assert.equal(r.consumed, 0);
  });
  it("still holds on a model mismatch first", async () => {
    assertHold(await drive({ model: "corp-sonnet", effort: null }), "model_mismatch");
  });
  it("an init frame that names no effort, or null, is not a contradiction; one that names a level is", async () => {
    assert.equal((await drive({ model: "corp-opus", effort: null }, [init(), result])).error, undefined);
    assert.equal((await drive({ model: "corp-opus", effort: null }, [init({ effort: null }), result])).error, undefined);
    const bad = await drive({ model: "corp-opus", effort: null }, [init({ effort: "high" }), result]);
    assertHold(bad, "effort_mismatch");
  });
});

describe("SdkExecutor on an off model: options, subagents and the phase-switch barrier", () => {
  const sessionResult = { type: "result", subtype: "success", is_error: false, num_turns: 1, session_id: "sess-1" } as unknown as SDKMessage;
  const submitPlan = { type: "assistant", session_id: "sess-1", message: { content: [{ type: "tool_use", id: "t1", name: "mcp__uzi__submit_plan", input: { plan_md: "plan" } }] } } as unknown as SDKMessage;
  const signalDone = { type: "assistant", session_id: "sess-1", message: { content: [{ type: "tool_use", id: "t2", name: "mcp__uzi__signal_done", input: {} }] } } as unknown as SDKMessage;
  let homeDir: string;
  beforeEach(() => { homeDir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-effort-off-")); });
  afterEach(() => { fs.rmSync(homeDir, { recursive: true, force: true }); });

  /** A runtime that honours what the options and the env capability list say, as the pinned CLI does. */
  function runtime(): { queryFn: SdkQueryFn; turns: SdkOptions[] } {
    const turns: SdkOptions[] = [];
    let i = 0;
    const scripts = [[submitPlan, sessionResult], [signalDone, sessionResult]];
    const queryFn: SdkQueryFn = (params) => {
      const script = scripts[Math.min(i++, scripts.length - 1)]!;
      turns.push(params.options);
      const q = (async function* () {
        for await (const _ of params.prompt) { /* drain */ }
        for (const m of script) yield m;
      })();
      const env = params.options.env ?? {};
      const mapped = ({ opus: env.ANTHROPIC_DEFAULT_OPUS_MODEL, sonnet: env.ANTHROPIC_DEFAULT_SONNET_MODEL } as Record<string, string | undefined>)[params.options.model ?? ""]
        ?? params.options.model;
      const capped = (env.CLAUDE_CODE_MODEL_CAPABILITIES ?? "").split(";").includes(`${(mapped ?? "").toLowerCase()}=-effort`);
      (q as unknown as Record<string, unknown>)["getSettings"] = async () => ({ applied: { model: mapped, effort: capped ? null : (params.options.effort ?? "high") } });
      return q;
    };
    return { queryFn, turns };
  }
  const lead: AgentTemplate = { name: "lead", description: "leads", prompt_body: "LEAD" };
  const coder: AgentTemplate = { name: "coder", description: "writes", prompt_body: "CODE", tools: ["Read", "Edit"], effort: "max" };
  const reviewer: AgentTemplate = { name: "reviewer", description: "reviews", prompt_body: "REV", model: "sonnet" };
  function ctxFor(config: RunContext["config"]): RunContext {
    const verdict: PlanVerdict = { kind: "approve", selection: { status: "absent" } };
    return {
      runId: "r-off", issueIid: 5, issueTitle: "Fix", issueDescription: "do it", worktreePath: nonexistentWorktree(), branch: "agent/issue-5",
      emit: () => {}, oauthToken: "", provider: decoded(MAP), agents: [lead, coder, reviewer], config, sessionId: null,
      gatePlan: async () => verdict, pullFollowUps: () => [], checkpoint: async () => {}, reportIteration: async () => undefined,
    };
  }

  it("an off lead sends no effort and its subagents carry none; a level model keeps both (control)", async () => {
    const off = runtime();
    await new SdkExecutor(nullLogger(), homeDir, { queryFn: off.queryFn }).run(ctxFor({ default_model: "opus", default_effort: "high" }));
    for (const turn of off.turns) {
      assert.equal("effort" in turn, false, "no options.effort on the off lead");
      assert.equal(turn.model, "opus");
      assert.equal(turn.agents?.coder?.effort, undefined, "an inheriting subagent with its own pin follows the off lead");
      assert.equal(turn.agents?.reviewer?.effort, "high", "a subagent on a level entry keeps the lead's fill");
    }
    const control = runtime();
    await new SdkExecutor(nullLogger(), homeDir, { queryFn: control.queryFn }).run(ctxFor({ default_model: "sonnet", default_effort: "high" }));
    for (const turn of control.turns) {
      assert.equal(turn.effort, "high");
      assert.equal(turn.agents?.coder?.effort, "max");
    }
  });

  it("a plan phase on an off model and an implement phase on a level model: each turn's barrier passes", async () => {
    const rt = runtime();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn: rt.queryFn }).run(ctxFor({
      default_model: "sonnet", default_model_source: "user_default", default_effort: "medium", default_effort_source: "user_default",
      plan_phase: { model: "opus", model_source: "user_planning_default", effort: "high", effort_source: "user_planning_default" },
    }));
    assert.equal(result.phaseSwitchHeld, undefined, "no phase-switch hold");
    assert.equal(rt.turns.length, 2);
    assert.equal(rt.turns[0]!.model, "opus");
    assert.equal("effort" in rt.turns[0]!, false, "the plan turn on the off model sends no effort");
    assert.equal(rt.turns[1]!.model, "sonnet");
    assert.equal(rt.turns[1]!.effort, "medium", "the implement turn on the level model carries the requested level");
  });

  it("a plan phase on a level model and an implement phase on an off model: the barrier admits the effortless implement turn", async () => {
    const rt = runtime();
    const result = await new SdkExecutor(nullLogger(), homeDir, { queryFn: rt.queryFn }).run(ctxFor({
      default_model: "opus", default_model_source: "user_default", default_effort: "high", default_effort_source: "user_default",
      plan_phase: { model: "sonnet", model_source: "user_planning_default", effort: "medium", effort_source: "user_planning_default" },
    }));
    assert.equal(result.phaseSwitchHeld, undefined, "the barrier admitted the effortless implement turn (no phase-switch hold)");
    assert.equal(rt.turns.length, 2);
    assert.equal(rt.turns[0]!.effort, "medium");
    assert.equal(rt.turns[1]!.model, "opus");
    assert.equal("effort" in rt.turns[1]!, false, "the implement turn on the off model sends no effort");
  });
});
