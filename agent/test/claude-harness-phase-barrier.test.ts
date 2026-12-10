import test from "node:test";
import assert from "node:assert/strict";
import os from "node:os";
import path from "node:path";

import { ClaudeHarness, type ClaudeTurnConfig, type SettingsProbeTimers } from "../src/claude-harness.js";
import type { RunTurnRequest } from "../src/harness.js";
import { PhaseSwitchUnverifiedError, type PhaseSwitchCause } from "../src/phase-switch-unverified.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { nullLogger } from "./helpers.js";

// PRD #3252 D8 (m4): the pre-prompt settings barrier of the Claude adapter, driven through the real
// ClaudeHarness with a fake query whose "CLI" pulls the prompt eagerly, as the pinned SDK does.

const config: ClaudeTurnConfig = {
  cwd: "/tmp/uzi-pb-test", env: {}, skillsPluginPath: "/tmp/uzi-pb-plugin",
  skills: [], systemPrompt: "sys", agents: {}, mcpServers: {}, preToolUse: [],
};
const result = { type: "result", subtype: "success", result: "ok", is_error: false };
const init = (extra: Record<string, unknown> = {}) => ({ type: "system", subtype: "init", session_id: "s1", ...extra });

function manualTimers() {
  const pending = new Map<number, () => void>();
  let next = 1;
  const timers: SettingsProbeTimers = {
    setTimeout: (fn) => { const id = next++; pending.set(id, fn); return id; },
    clearTimeout: (h) => { pending.delete(h as number); },
  };
  return { timers, fire: () => { for (const fn of pending.values()) fn(); }, pending };
}
const tick = async (n = 10) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };

interface Rig {
  messages: number;
  settingsCalls: number;
  aborted: () => boolean;
  verified: number;
  drive(): Promise<{ error?: unknown }>;
}

function rig(opts: {
  getSettings?: () => Promise<unknown>;
  frames?: Record<string, unknown>[];
  verify?: RunTurnRequest["verifyApplied"] | null;
  timers?: SettingsProbeTimers;
  signal?: AbortSignal;
}): Rig {
  const r = { messages: 0, settingsCalls: 0, verified: 0 } as Rig;
  let abort: AbortController | undefined;
  const queryFn = ((params: { prompt: AsyncIterable<unknown>; options: { abortController?: AbortController } }) => {
    abort = params.options.abortController;
    const started = (async () => {
      const it = params.prompt[Symbol.asyncIterator]();
      const first = await it.next();
      if (!first.done) r.messages++;
    })();
    const gen = (async function* () {
      await started;
      if (r.messages === 0) return;
      for (const f of opts.frames ?? [init(), result]) yield f;
    })();
    if (opts.getSettings) {
      (gen as unknown as Record<string, unknown>)["getSettings"] = () => { r.settingsCalls++; return opts.getSettings!(); };
    }
    return gen;
  }) as unknown as SdkQueryFn;
  const harness = new ClaudeHarness({
    queryFn, spawn: () => ({ pid: undefined }), kill: () => true, log: nullLogger(),
    contextUsageTimeoutMs: 2000, spawnedPids: new Set<number>(),
    homeDir: path.join(os.tmpdir(), "uzi-pb-home-does-not-exist"),
    settingsProbe: opts.timers ? { timers: opts.timers } : undefined,
  });
  harness.prepareTurn(config, { pid: undefined });
  r.aborted = () => abort?.signal.aborted === true;
  r.drive = async () => {
    const request: RunTurnRequest = {
      prompt: "p", systemPrompt: "sys", signal: opts.signal ?? new AbortController().signal,
      phase: "implement", agents: {}, leadSkills: [],
      ...(opts.verify === null ? {} : { verifyApplied: opts.verify ?? { model: "opus", effort: "high" } }),
      onPhaseVerified: () => { r.verified++; },
    };
    try {
      for await (const _ of harness.startTurn(request).events) { /* drain */ }
      return {};
    } catch (error) {
      return { error };
    }
  };
  return r;
}

const applied = (model: string | undefined, effort: string | undefined) =>
  async () => ({ applied: { ...(model !== undefined ? { model } : {}), ...(effort !== undefined ? { effort } : {}) } });

async function expectHold(r: Rig, cause: PhaseSwitchCause): Promise<PhaseSwitchUnverifiedError> {
  const { error } = await r.drive();
  assert.ok(error instanceof PhaseSwitchUnverifiedError, `expected PhaseSwitchUnverifiedError, got ${String(error)}`);
  assert.equal(error.cause, cause);
  await tick();
  assert.equal(r.messages, 0, "the prompt was never consumed");
  assert.equal(r.aborted(), true, "the query was aborted");
  assert.equal(r.verified, 0);
  return error;
}

test("the prompt is withheld until the verdict, then released exactly once", async () => {
  let answer!: (v: unknown) => void;
  const r = rig({ getSettings: () => new Promise((resolve) => { answer = resolve; }) });
  const done = r.drive();
  await tick();
  assert.equal(r.messages, 0, "no prompt consumed before the verdict");
  assert.equal(r.settingsCalls, 1);
  answer({ applied: { model: "claude-opus-5-5", effort: "high" } });
  assert.deepEqual(await done, {});
  assert.equal(r.messages, 1);
  assert.equal(r.verified, 1);
  assert.equal(r.settingsCalls, 1);
});

test("a model mismatch holds with the observed model and never releases the prompt", async () => {
  const err = await expectHold(rig({ getSettings: applied("claude-sonnet-5-5", "high") }), "model_mismatch");
  assert.deepEqual(err.requested, { model: "opus", effort: "high" });
  assert.deepEqual(err.observed, { model: "claude-sonnet-5-5", effort: "high" });
});

test("a third model is a model mismatch too", async () => {
  const err = await expectHold(rig({ getSettings: applied("claude-haiku-5-5", "high") }), "model_mismatch");
  assert.equal(err.observed.model, "claude-haiku-5-5");
});

test("an effort mismatch holds", async () => {
  const err = await expectHold(rig({ getSettings: applied("claude-opus-5-5", "medium") }), "effort_mismatch");
  assert.equal(err.observed.effort, "medium");
});

test("a runtime without getSettings is method_missing", async () => {
  await expectHold(rig({}), "method_missing");
});

test("a getSettings that never answers times out through the injected timer", async () => {
  const t = manualTimers();
  const r = rig({ getSettings: () => new Promise(() => {}), timers: t.timers });
  const done = r.drive();
  await tick();
  assert.equal(t.pending.size, 1);
  t.fire();
  const { error } = await done;
  assert.ok(error instanceof PhaseSwitchUnverifiedError);
  assert.equal(error.cause, "timeout");
  assert.equal(r.messages, 0);
});

test("malformed answers hold: no applied object, a rejected call, a missing field", async () => {
  await expectHold(rig({ getSettings: async () => ({}) }), "malformed");
  await expectHold(rig({ getSettings: async () => { throw new Error("boom"); } }), "malformed");
  await expectHold(rig({ getSettings: applied("claude-opus-5-5", undefined) }), "malformed");
  await expectHold(rig({ getSettings: applied(undefined, "high") }), "malformed");
});

test("a known alias absent from the characterized table has no expectation", async () => {
  const err = await expectHold(
    rig({ getSettings: applied("claude-opus-5-5", "high"), verify: { model: "opusplan", effort: "high" } }),
    "no_characterized_expectation",
  );
  assert.equal(err.requested.model, "opusplan");
});

test("a full custom id is expected verbatim", async () => {
  const ok = rig({ getSettings: applied("acme-model-1", "high"), verify: { model: "acme-model-1", effort: "high" } });
  assert.deepEqual(await ok.drive(), {});
  assert.equal(ok.messages, 1);
  await expectHold(rig({ getSettings: applied("acme-model-2", "high"), verify: { model: "acme-model-1", effort: "high" } }), "model_mismatch");
});

test("an omitted model is not compared, an omitted effort uses the per-model default", async () => {
  const noModel = rig({ getSettings: applied("anything-the-session-kept", "high"), verify: { effort: "high" } });
  assert.deepEqual(await noModel.drive(), {});
  const omitted = rig({ getSettings: applied("claude-opus-5-5", "medium"), verify: { model: "opus" } });
  assert.deepEqual(await omitted.drive(), {});
  await expectHold(rig({ getSettings: applied("claude-opus-5-5", "high"), verify: { model: "opus" } }), "effort_mismatch");
  await expectHold(rig({ getSettings: applied("acme-model-1", "medium"), verify: { model: "acme-model-1" } }), "no_characterized_expectation");
});

test("an init contradicting the admitted pair after release stops the query", async () => {
  const wrongModel = rig({
    getSettings: applied("claude-opus-5-5", "high"),
    frames: [init({ model: "claude-sonnet-5-5" }), result],
  });
  const { error } = await wrongModel.drive();
  assert.ok(error instanceof PhaseSwitchUnverifiedError);
  assert.equal(error.cause, "model_mismatch");
  assert.equal(wrongModel.aborted(), true);
  const wrongEffort = rig({
    getSettings: applied("claude-opus-5-5", "high"),
    frames: [init({ model: "claude-opus-5-5", effort: "low" }), result],
  });
  const second = await wrongEffort.drive();
  assert.ok(second.error instanceof PhaseSwitchUnverifiedError);
  assert.equal((second.error as PhaseSwitchUnverifiedError).cause, "effort_mismatch");
});

test("missing optional init fields are not a contradiction", async () => {
  const r = rig({ getSettings: applied("claude-opus-5-5", "high"), frames: [init(), result] });
  assert.deepEqual(await r.drive(), {});
  assert.equal(r.aborted(), false);
});

test("without verifyApplied the prompt is delivered at once and getSettings is never consulted", async () => {
  const r = rig({ getSettings: () => new Promise(() => {}), verify: null });
  assert.deepEqual(await r.drive(), {});
  assert.equal(r.messages, 1);
  assert.equal(r.settingsCalls, 0);
  assert.equal(r.verified, 0);
});

test("an owner abort during the barrier ends the turn without a hold or a prompt", async () => {
  const owner = new AbortController();
  const r = rig({ getSettings: () => new Promise(() => {}), signal: owner.signal });
  const done = r.drive();
  await tick();
  owner.abort();
  const { error } = await done;
  assert.equal(error instanceof PhaseSwitchUnverifiedError, false);
  assert.equal(r.messages, 0);
});

// Issue #5065: the bounded, read-only evidence read behind a REJECTED barrier `getSettings` on a post-switch
// resume. The pinned SDK's CLI rejects `getSettings` when it refuses to resume a transcript it never saved,
// then queues the refusal as the query's first result frame (probed offline). The fake below yields frames
// independently of prompt consumption, reads the prompt eagerly, and counts every iterator interaction.

const RESUME_ID = "S-old";
const REFUSAL_REJECTION = `Claude Code returned an error result: No conversation found with session ID: ${RESUME_ID}`;
const refusalResult = (overrides: Record<string, unknown> = {}): Record<string, unknown> => ({
  type: "result", subtype: "error_during_execution", duration_ms: 0, duration_api_ms: 0, is_error: true, num_turns: 0,
  stop_reason: null, session_id: RESUME_ID, total_cost_usd: 0,
  // The usage object exactly as the pinned SDK's CLI reports it on this refusal (issue #5065 probe).
  usage: {
    output_tokens_details: { thinking_tokens: 0 }, input_tokens: 0, cache_creation_input_tokens: 0, cache_read_input_tokens: 0,
    output_tokens: 0, server_tool_use: { web_search_requests: 0, web_fetch_requests: 0 }, service_tier: "standard",
    cache_creation: { ephemeral_1h_input_tokens: 0, ephemeral_5m_input_tokens: 0 }, inference_geo: "", iterations: [],
    speed: "standard", fallback_credit: null,
  },
  modelUsage: {}, permission_denials: [], uuid: "refusal-fixture", errors: [`No conversation found with session ID: ${RESUME_ID}`],
  result_index: 0,
  ...overrides,
});

interface ProbeRig {
  prompts: unknown[];
  acquisitions: number;
  nexts: number;
  returns: number;
  settingsCalls: number;
  verified: number;
  liveListenersAtAbort: number | undefined;
  aborted: () => boolean;
  drive(mode?: "drain" | "break"): Promise<{ events: Array<Record<string, unknown>>; error?: unknown }>;
}

function probeRig(opts: {
  next?: "frame" | "hang" | "throw";
  frame?: Record<string, unknown>;
  getSettings?: (r: ProbeRig) => Promise<unknown>;
  timers?: SettingsProbeTimers;
  signal?: AbortSignal;
  probe?: boolean;
  resumeId?: string | null;
}): ProbeRig {
  const r = {
    prompts: [], acquisitions: 0, nexts: 0, returns: 0, settingsCalls: 0, verified: 0, liveListenersAtAbort: undefined,
  } as unknown as ProbeRig;
  let abort: AbortController | undefined;
  const live = new Set<unknown>();
  const queryFn = ((params: { prompt: AsyncIterable<unknown>; options: { abortController?: AbortController } }) => {
    abort = params.options.abortController!;
    const signal = abort.signal;
    const addEventListener = signal.addEventListener.bind(signal) as (t: string, l: unknown, o?: unknown) => void;
    const removeEventListener = signal.removeEventListener.bind(signal) as (t: string, l: unknown) => void;
    (signal as unknown as Record<string, unknown>)["addEventListener"] = (t: string, l: unknown, o?: unknown) => {
      if (t === "abort") live.add(l);
      addEventListener(t, l, o);
    };
    (signal as unknown as Record<string, unknown>)["removeEventListener"] = (t: string, l: unknown) => {
      if (t === "abort") live.delete(l);
      removeEventListener(t, l);
    };
    const originalAbort = abort.abort.bind(abort);
    abort.abort = (reason?: unknown) => {
      if (r.liveListenersAtAbort === undefined) r.liveListenersAtAbort = live.size;
      originalAbort(reason);
    };
    // The "CLI" reads the prompt eagerly, as the pinned SDK does; a released prompt would be recorded.
    void (async () => {
      const it = params.prompt[Symbol.asyncIterator]();
      const first = await it.next();
      if (!first.done) r.prompts.push(first.value);
    })();
    const iterator = {
      next: (): Promise<IteratorResult<unknown>> => {
        r.nexts++;
        if (opts.next === "hang") return new Promise(() => {});
        if (opts.next === "throw") return Promise.reject(new Error("next failed"));
        if (r.nexts === 1) return Promise.resolve({ done: false, value: opts.frame ?? refusalResult() });
        return Promise.reject(new Error("trailing throw after the refusal frame"));
      },
      return: (): Promise<IteratorResult<unknown>> => {
        r.returns++;
        return Promise.resolve({ done: true, value: undefined });
      },
    };
    return {
      [Symbol.asyncIterator]() {
        r.acquisitions++;
        return iterator;
      },
      getSettings: () => {
        r.settingsCalls++;
        return opts.getSettings ? opts.getSettings(r) : Promise.reject(new Error(REFUSAL_REJECTION));
      },
    };
  }) as unknown as SdkQueryFn;
  const harness = new ClaudeHarness({
    queryFn, spawn: () => ({ pid: undefined }), kill: () => true, log: nullLogger(),
    contextUsageTimeoutMs: 2000, spawnedPids: new Set<number>(),
    homeDir: path.join(os.tmpdir(), "uzi-pb-home-does-not-exist"),
    settingsProbe: opts.timers ? { timers: opts.timers } : undefined,
  });
  harness.prepareTurn(config, { pid: undefined });
  r.aborted = () => abort?.signal.aborted === true;
  r.drive = async (mode = "drain") => {
    const events: Array<Record<string, unknown>> = [];
    const request: RunTurnRequest = {
      prompt: "p", systemPrompt: "sys", signal: opts.signal ?? new AbortController().signal,
      phase: "plan", agents: {}, leadSkills: [],
      verifyApplied: { model: "opus", effort: "high" },
      onPhaseVerified: () => { r.verified++; },
      ...(opts.resumeId === null ? {} : { resumeSessionId: opts.resumeId ?? RESUME_ID }),
      ...(opts.probe === false ? {} : { resumeRefusalProbe: true as const }),
    };
    try {
      const turn = harness.startTurn(request);
      for await (const event of turn.events) {
        events.push(event as unknown as Record<string, unknown>);
        if (mode === "break" && event.kind === "turn_finished") {
          turn.requestStop("terminal");
          break;
        }
      }
      return { events };
    } catch (error) {
      return { events, error };
    }
  };
  return r;
}

function assertHoldNoPrompt(r: ProbeRig, error: unknown, cause: PhaseSwitchCause = "malformed"): void {
  assert.ok(error instanceof PhaseSwitchUnverifiedError, `expected PhaseSwitchUnverifiedError, got ${String(error)}`);
  assert.equal(error.cause, cause);
  assert.deepEqual(r.prompts, [], "no prompt was ever consumed");
  assert.equal(r.verified, 0);
  assert.equal(r.aborted(), true, "the query was released");
}

test("an eligible refusal frame is yielded exactly once as a failed turn_finished carrying the held barrier error, and no prompt is sent", async () => {
  const r = probeRig({});
  const { events, error } = await r.drive("break");
  await tick();
  assert.equal(error, undefined);
  assert.equal(events.length, 1);
  const event = events[0] as { kind: string; terminal: Record<string, unknown> };
  assert.equal(event.kind, "turn_finished");
  assert.equal(event.terminal["outcome"], "failed");
  assert.equal(event.terminal["resumeRefusalShape"], true);
  assert.equal(event.terminal["rawFramesBefore"], 0);
  const hold = event.terminal["barrierHold"];
  assert.ok(hold instanceof PhaseSwitchUnverifiedError);
  assert.equal((hold as PhaseSwitchUnverifiedError).cause, "malformed");
  assert.equal(r.settingsCalls, 1);
  assert.equal(r.acquisitions, 1);
  assert.equal(r.nexts, 1, "exactly one read after the rejection");
  assert.equal(r.returns, 1, "the iterator is returned once, after the consumer stopped");
  assert.deepEqual(r.prompts, [], "the refused query never receives a prompt");
  assert.equal(r.verified, 0, "no verdict was passed");
  assert.equal(r.aborted(), true);
});

test("a consumer that drains the stream sees the one event, no trailing throw, and one return()", async () => {
  const r = probeRig({});
  const { events, error } = await r.drive("drain");
  await tick();
  assert.equal(error, undefined, "the fake's trailing throw is never observed");
  assert.equal(events.length, 1);
  assert.equal(events[0]!["kind"], "turn_finished");
  assert.equal(r.nexts, 1);
  assert.equal(r.returns, 1);
  assert.deepEqual(r.prompts, []);
});

test("the evidence read starts only after the rejection, and the deadline then holds without a prompt", async () => {
  const t = manualTimers();
  let reject!: (e: unknown) => void;
  const r = probeRig({
    next: "hang", timers: t.timers,
    getSettings: () => new Promise((_, rej) => { reject = rej; }),
  });
  const done = r.drive();
  await tick();
  assert.equal(r.settingsCalls, 1);
  assert.equal(r.nexts, 0, "no read before getSettings settles");
  assert.equal(r.acquisitions, 0);
  assert.equal(t.pending.size, 1, "only the barrier deadline is armed");
  reject(new Error(REFUSAL_REJECTION));
  await tick();
  assert.equal(r.nexts, 1, "one read, started after the rejection");
  assert.equal(t.pending.size, 1, "the evidence deadline is armed");
  let settled = false;
  void done.then(() => { settled = true; });
  await tick();
  assert.equal(settled, false, "no hold before the deadline fires");
  t.fire();
  const { events, error } = await done;
  await tick();
  assert.equal(events.length, 0);
  assertHoldNoPrompt(r, error);
  assert.equal(t.pending.size, 0, "the deadline timer is cleared");
  assert.equal(r.liveListenersAtAbort, 1, "only the gated prompt reader still listened when the query was released");
  assert.equal(r.nexts, 1);
  assert.equal(r.returns, 1);
});

test("a rejecting read holds and clears the timer and the listener", async () => {
  const t = manualTimers();
  const r = probeRig({ next: "throw", timers: t.timers });
  const { events, error } = await r.drive();
  await tick();
  assert.equal(events.length, 0);
  assertHoldNoPrompt(r, error);
  assert.equal(t.pending.size, 0);
  assert.equal(r.liveListenersAtAbort, 1, "the evidence abort listener was removed before the query was released");
  assert.equal(r.nexts, 1);
  assert.equal(r.returns, 1);
});

test("an owner abort that lands before the probe starts reads nothing, holds nothing and sends no prompt", async () => {
  const owner = new AbortController();
  const t = manualTimers();
  const r = probeRig({
    timers: t.timers, signal: owner.signal,
    getSettings: () => { owner.abort(); return Promise.reject(new Error(REFUSAL_REJECTION)); },
  });
  const { events, error } = await r.drive();
  await tick();
  assert.equal(error, undefined, "the owner's trip decides, not a hold");
  assert.equal(events.length, 0);
  assert.equal(r.acquisitions, 0, "no iterator acquired");
  assert.equal(r.nexts, 0, "no next() after the rejection");
  assert.deepEqual(r.prompts, []);
  assert.equal(t.pending.size, 0);
});

test("an owner abort during a demonstrably pending read ends the turn without a hold", async () => {
  const owner = new AbortController();
  const t = manualTimers();
  const r = probeRig({ next: "hang", timers: t.timers, signal: owner.signal });
  const done = r.drive();
  await tick();
  assert.equal(r.nexts, 1, "the read is pending");
  assert.equal(t.pending.size, 1);
  owner.abort();
  const { events, error } = await done;
  await tick();
  assert.equal(error, undefined);
  assert.equal(events.length, 0);
  assert.deepEqual(r.prompts, []);
  assert.equal(r.returns, 1);
  assert.equal(r.nexts, 1);
  assert.equal(t.pending.size, 0);
  assert.equal(r.aborted(), true);
});

const ambiguousEvidence: Array<[string, Record<string, unknown>]> = [
  ["a refusal naming a different session id", refusalResult({ errors: ["No conversation found with session ID: other-session"] })],
  ["a truncated message", refusalResult({ errors: [`No conversation found with session ID: ${RESUME_ID.slice(0, 2)}`] })],
  ["a positive duration_api_ms", refusalResult({ duration_api_ms: 12 })],
  ["a positive total_cost_usd", refusalResult({ total_cost_usd: 0.01 })],
  ["a non-result first frame", init()],
];
for (const [name, frame] of ambiguousEvidence) {
  test(`${name} keeps the phase-switch hold and sends no prompt`, async () => {
    const r = probeRig({ frame });
    const { events, error } = await r.drive();
    await tick();
    assert.equal(events.length, 0, "nothing is yielded");
    assertHoldNoPrompt(r, error);
    assert.equal(r.nexts, 1);
    assert.equal(r.returns, 1);
  });
}

test("without the refusal probe a rejected getSettings holds at once, reading nothing", async () => {
  const r = probeRig({ probe: false });
  const { events, error } = await r.drive();
  await tick();
  assert.equal(events.length, 0);
  assertHoldNoPrompt(r, error);
  assert.equal(r.nexts, 0);
  assert.equal(r.acquisitions, 0);
});

test("with the probe but no resume id a rejected getSettings holds at once, reading nothing", async () => {
  const r = probeRig({ resumeId: null });
  const { error } = await r.drive();
  await tick();
  assertHoldNoPrompt(r, error);
  assert.equal(r.nexts, 0);
});

test("a getSettings timeout holds at once even with the probe, reading nothing", async () => {
  const t = manualTimers();
  const r = probeRig({ timers: t.timers, getSettings: () => new Promise(() => {}) });
  const done = r.drive();
  await tick();
  t.fire();
  const { error } = await done;
  await tick();
  assertHoldNoPrompt(r, error, "timeout");
  assert.equal(r.nexts, 0);
  assert.equal(r.acquisitions, 0);
});

test("a malformed getSettings answer holds at once even with the probe, reading nothing", async () => {
  const r = probeRig({ getSettings: async () => ({}) });
  const { error } = await r.drive();
  await tick();
  assertHoldNoPrompt(r, error);
  assert.equal(r.nexts, 0);
  assert.equal(r.acquisitions, 0);
});
