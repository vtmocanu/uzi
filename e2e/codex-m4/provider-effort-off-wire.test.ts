// Issue #5115 (M2): what the REAL pinned Codex app-server sends a provider gateway for a model-map entry
// mapped with `effort: "off"`. Every case drives the production CodexExecutor (provider execution
// authority, production launcher/config/auth/transport, the real credential-free session store and the
// pinned app-server) against a loopback Responses gateway that answers every request with a SUCCESSFUL
// stream, and inspects EVERY request the gateway received. A `reasoning` object without an `effort` key
// is allowed (owner decision O1: the runtime still sends `summary`). OS provisioning and supervisor
// evidence is simulated, as in the M4 P harness.
import assert from "node:assert/strict";
import { test } from "node:test";
import { promises as fs, mkdirSync } from "node:fs";
import path from "node:path";
import type { AgentTemplate } from "../../agent/src/protocol.js";
import { sendsNoEffort } from "../../agent/test/provider-effort-wire-capture.js";
import { recordEvidence } from "./evidence.js";
import { PROVIDER_EFFORT_OFF_BUILTIN_CONTROL_TITLE, PROVIDER_EFFORT_OFF_WIRE_TITLE } from "./titles-provider.js";
import { P_LAYER_SKIP } from "./p-platform.js";
import type { ExecutorResult } from "../../agent/src/executor.js";
import {
  answered, CREDENTIAL, reasoningEffort, runExecutor, startGateway, threadKey,
  type Gateway, type GatewayReply, type GatewayRequest,
} from "./provider-effort-off-rig.js";
import { readFileSync } from "node:fs";

// Linux executes here; macOS must execute this P proof in the existing Linux runner.
// Gateway names that the pinned fixture does not mark as built-in Codex models.
const OFF_MODEL = "corp-reasoner-off";
const LEVEL_MODEL = "corp-reasoner-level";
const FIXTURE_BUILTINS = ["gpt-5.5", "gpt-6.3-astra"] as const;

const PLAN_CALL = "plan-sub";
const DONE_CALL = "impl-done";
const SPAWN_CALL = "spawn-child";
const CHILD_ROLE_MARKER = "CHILD-ROLE-BODY-MARKER";
const CHILD_TASK_MARKER = "CHILD-TASK-MARKER";

/** The text of the last user message of the request: the prompt of the turn it belongs to, which a resumed
 *  thread's earlier turns (plan, earlier implement) do not change. */
function lastUserText(req: GatewayRequest): string {
  const input = Array.isArray(req.json.input) ? req.json.input as Array<Record<string, unknown>> : [];
  const users = input.filter(item => item.type === "message" && item.role === "user");
  return JSON.stringify(users.at(-1)?.content ?? "");
}

/** A scripted lead: a plan turn submits a plan; an implement turn optionally delegates to a child, then signals
 *  done. `doneId` keeps a second run on the same thread from seeing the first run's answered call. */
function scripted(opts: { delegate?: boolean; doneId?: string } = {}): (req: GatewayRequest) => GatewayReply {
  const doneId = opts.doneId ?? DONE_CALL;
  return (req) => {
    // The child role's body reaches only the child thread's developer instructions.
    if (req.text.includes(CHILD_ROLE_MARKER)) return { kind: "message", text: "child finished" };
    if (answered(req, doneId)) return { kind: "message", text: "all done" };
    if (!lastUserText(req).includes("Produce a plan for this work")) {
      if (opts.delegate && !answered(req, SPAWN_CALL)) {
        return { kind: "tool", callId: SPAWN_CALL, name: "spawn_agent", args: { subagent_type: "coder", prompt: CHILD_TASK_MARKER } };
      }
      return { kind: "tool", callId: doneId, name: "signal_done", args: {} };
    }
    if (answered(req, PLAN_CALL)) return { kind: "message", text: "plan submitted" };
    return { kind: "tool", callId: PLAN_CALL, name: "submit_plan", args: { plan_md: "# Plan\n1. do the focused thing\n" } };
  };
}

function agentsWithCoderModel(model?: string): AgentTemplate[] {
  return [
    { name: "lead", description: "the lead", prompt_body: "lead body", tools: null, skills: [] },
    { name: "coder", description: "a coder", prompt_body: `coder body ${CHILD_ROLE_MARKER}`, tools: null, skills: [],
      ...(model !== undefined ? { model } : {}) },
  ];
}

async function scratchDir(t: { after(fn: () => unknown): void }, name: string): Promise<string> {
  const scratch = path.resolve(__dirname, "../../.uzi/scratch");
  mkdirSync(scratch, { recursive: true });
  const parent = await fs.mkdtemp(path.join(scratch, `${name}-`));
  t.after(() => fs.rm(parent, { recursive: true, force: true }));
  return parent;
}

function withLoopback(t: { after(fn: () => unknown): void }): void {
  const prior = process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
  process.env.UZI_PROVIDER_ALLOW_LOOPBACK = "true";
  t.after(() => { if (prior === undefined) delete process.env.UZI_PROVIDER_ALLOW_LOOPBACK; else process.env.UZI_PROVIDER_ALLOW_LOOPBACK = prior; });
}

const approve = async () => ({ kind: "approve" as const, selection: { status: "ok" as const, selection: { source: "own" as const, exclusions: [] } } });

function describe(requests: readonly GatewayRequest[]): string {
  return JSON.stringify(requests.map(r => ({ i: r.index, url: r.url, model: r.json.model, effort: reasoningEffort(r), thread: threadKey(r) })));
}

/** The FULL request log of a gateway. Every recorded request must be an authenticated /v1/responses request (the gateway answers anything else with 401): a
 *  stray path (a model listing, a retry against another route, a 401) fails the proof instead of being filtered out. */
function fullLog(gw: Gateway): GatewayRequest[] {
  const stray = gw.requests.filter(r => r.url !== "/v1/responses" || r.headers.authorization !== `Bearer ${CREDENTIAL}`);
  assert.deepEqual(stray.map(r => r.url), [], `every recorded request is an authenticated /v1/responses request: ${describe(gw.requests)}`);
  return gw.requests;
}

/** The run came back as a finished run: its branch is reported and no pause, hold, wall, park or switch is set. */
function assertReachedDone(result: ExecutorResult, label: string): void {
  assert.equal(result.branch, "agent/issue-42", `${label}: the run reports its branch`);
  for (const key of ["pausedAt", "completionHeld", "walled", "phaseSwitchHeld", "iterationParked", "switchReleased"] as const) {
    assert.ok(!result[key], `${label}: the run ended without ${key}`);
  }
}

test(PROVIDER_EFFORT_OFF_WIRE_TITLE, { skip: P_LAYER_SKIP }, async (t) => {
  recordEvidence(PROVIDER_EFFORT_OFF_WIRE_TITLE, "fail");
  withLoopback(t);
  const parent = await scratchDir(t, "provider-effort-off");
  // `default` is the effort-off slot; `gpt-6-sol` is a mapped level slot reached by naming it as the lead model.
  const modelMap = { default: { model: OFF_MODEL, context_window: 65536, effort: "off" as const },
    "gpt-6-sol": { model: LEVEL_MODEL, context_window: 65536, effort: "high" as const } };
  const open: Gateway[] = [];
  t.after(async () => { await Promise.all(open.map(g => g.close())); });
  const gateway = async (respond: (req: GatewayRequest) => GatewayReply): Promise<Gateway> => { const g = await startGateway(respond); open.push(g); return g; };

  // (a) the lead on the off slot with an explicit pinned level sends no effort; a level slot sends it.
  // The level run's gateway and directory are kept: (c) cold-resumes its thread, whose last turn carried an effort.
  const aLevelDir = path.join(parent, "a-level");
  let aLevelGateway!: Gateway;
  {
    const off = await gateway(scripted());
    const offRun = await runExecutor({ dir: path.join(parent, "a-off"), gateway: off, modelMap, runId: "a-off", ctx: { config: { default_effort: "high" } } });
    assertReachedDone(offRun.result, "a-off");
    const offRequests = fullLog(off);
    assert.ok(offRequests.length >= 2, `the off lead sent its requests: ${describe(offRequests)}`);
    for (const req of offRequests) {
      assert.equal(req.json.model, OFF_MODEL, `an off-slot request names the mapped gateway model: ${describe(offRequests)}`);
      assert.ok(sendsNoEffort(req), `an effort-off lead request carries no effort field: ${describe(offRequests)}`);
    }
    const level = await gateway(scripted());
    aLevelGateway = level;
    const levelRun = await runExecutor({ dir: aLevelDir, gateway: level, modelMap, runId: "a-level",
      ctx: { config: { default_model: "gpt-6-sol", default_effort: "high" } } });
    assertReachedDone(levelRun.result, "a-level");
    const levelRequests = fullLog(level);
    assert.ok(levelRequests.length >= 2, `the level lead sent its requests: ${describe(levelRequests)}`);
    for (const req of levelRequests) {
      assert.equal(req.json.model, LEVEL_MODEL);
      assert.equal(reasoningEffort(req), "high", `a non-off slot still carries the pinned level: ${describe(levelRequests)}`);
    }
  }

  // (b) plan on the level slot (effort sent), implement on the off slot: the production approval path recreates
  // the provider epoch and resumes the SAME thread, and no implement request carries an effort.
  {
    const gw = await gateway(scripted());
    const { launches, result } = await runExecutor({ dir: path.join(parent, "b-switch"), gateway: gw, modelMap, runId: "b-switch",
      ctx: { planApproved: false, approvedPlan: undefined, gatePlan: approve,
        config: { default_effort: "high", plan_phase: { model: "gpt-6-sol", effort: "high" } } } });
    assertReachedDone(result, "b-switch");
    const requests = fullLog(gw);
    const plan = requests.filter(r => r.json.model === LEVEL_MODEL);
    const implement = requests.filter(r => r.json.model === OFF_MODEL);
    assert.ok(plan.length >= 1 && implement.length >= 1, `both phases reached the gateway: ${describe(requests)}`);
    assert.equal(plan.length + implement.length, requests.length, `every request names the level or the off model: ${describe(requests)}`);
    for (const req of plan) assert.equal(reasoningEffort(req), "high", `the plan turn sent its level (the premise of the sticky-effort hazard): ${describe(requests)}`);
    for (const req of implement) assert.ok(sendsNoEffort(req), `an implement request after the switch carries no effort: ${describe(requests)}`);
    assert.equal(launches, 2, "plan approval recreated the provider epoch (a new app-server process resumed the saved thread)");
    const keys = new Set(requests.map(threadKey));
    assert.equal(keys.size, 1, `the implement requests continue the plan thread: ${describe(requests)}`);
    assert.ok(implement.every(r => r.text.includes(PLAN_CALL)), "the resumed thread's history carries the plan turn");
  }

  // (c) a cold resume: a NEW executor (a new app-server process) over the same credential-free session store
  // resumes the LEVEL-slot thread of case (a), whose last turn carried effort "high", onto the off slot.
  {
    const earlier = fullLog(aLevelGateway);
    const threadId = threadKey(earlier[0]!);
    assert.ok(threadId, "the level thread has an id");
    assert.ok(earlier.every(r => threadKey(r) === threadId), `the level run used one thread: ${describe(earlier)}`);
    assert.equal(reasoningEffort(earlier.at(-1)!), "high", `the thread's last turn before the resume carried its effort: ${describe(earlier)}`);
    const gw = await gateway(scripted({ doneId: "cold-done" }));
    const { launches, result } = await runExecutor({ dir: aLevelDir, gateway: gw, modelMap, runId: "c-cold",
      ctx: { sessionId: threadId, approvedPlan: "Implement the focused thing", config: { default_effort: "high" } } });
    assertReachedDone(result, "c-cold");
    const requests = fullLog(gw);
    assert.ok(requests.length >= 2, `the cold resume sent its requests: ${describe(requests)}`);
    assert.equal(launches, 1, "a cold executor launched one new app-server process");
    for (const req of requests) {
      assert.equal(req.json.model, OFF_MODEL);
      assert.equal(threadKey(req), threadId, `the cold resume continues the saved thread: ${describe(requests)}`);
      assert.ok(sendsNoEffort(req), `a cold resume on the off slot carries no effort: ${describe(requests)}`);
    }
    assert.ok(requests[0]!.text.includes(DONE_CALL), "the resumed history carries the level run's earlier turns");
  }

  // (d) a delegated child thread on the off slot sends no effort; a child on a level slot does (control).
  {
    const off = await gateway(scripted({ delegate: true }));
    const offRun = await runExecutor({ dir: path.join(parent, "d-off"), gateway: off, modelMap, runId: "d-off",
      ctx: { agents: agentsWithCoderModel(), config: { default_effort: "high" } } });
    assertReachedDone(offRun.result, "d-off");
    const offRequests = fullLog(off);
    const offChild = offRequests.filter(r => r.text.includes(CHILD_ROLE_MARKER));
    const offLead = offRequests.filter(r => !r.text.includes(CHILD_ROLE_MARKER));
    assert.ok(offChild.length >= 1, `the child thread was identified on the wire: ${describe(offRequests)}`);
    assert.ok(offLead.length >= 3, `the lead sent its spawn, its done and its closing request: ${describe(offRequests)}`);
    assert.ok(offChild.every(r => r.text.includes(CHILD_TASK_MARKER)), "the child request carries its delegated task");
    assert.ok(!offChild.some(r => threadKey(r) === threadKey(offLead[0]!)), "the child ran on its own thread");
    for (const req of offRequests) {
      assert.equal(req.json.model, OFF_MODEL);
      assert.ok(sendsNoEffort(req), `no request of an off-slot run, child included, carries an effort: ${describe(offRequests)}`);
    }
    const level = await gateway(scripted({ delegate: true }));
    const levelRun = await runExecutor({ dir: path.join(parent, "d-level"), gateway: level, modelMap, runId: "d-level",
      ctx: { agents: agentsWithCoderModel("gpt-6-sol"), config: { default_effort: "high" } } });
    assertReachedDone(levelRun.result, "d-level");
    const levelRequests = fullLog(level);
    assert.ok(levelRequests.every(r => r.json.model === OFF_MODEL || r.json.model === LEVEL_MODEL), `every request names the off or the level model: ${describe(levelRequests)}`);
    const levelChild = levelRequests.filter(r => r.text.includes(CHILD_ROLE_MARKER));
    assert.ok(levelChild.length >= 1, `the level child was identified: ${describe(levelRequests)}`);
    for (const req of levelChild) {
      assert.equal(req.json.model, LEVEL_MODEL);
      assert.equal(reasoningEffort(req), "high", `a child on a level slot still carries its effort: ${describe(levelRequests)}`);
    }
    for (const req of levelRequests.filter(r => !r.text.includes(CHILD_ROLE_MARKER))) {
      assert.ok(sendsNoEffort(req), `the lead stays on the off slot beside a level child: ${describe(levelRequests)}`);
    }
  }

  recordEvidence(PROVIDER_EFFORT_OFF_WIRE_TITLE, "pass");
});

test(PROVIDER_EFFORT_OFF_BUILTIN_CONTROL_TITLE, { skip: P_LAYER_SKIP }, async (t) => {
  recordEvidence(PROVIDER_EFFORT_OFF_BUILTIN_CONTROL_TITLE, "fail");
  withLoopback(t);
  const parent = await scratchDir(t, "provider-effort-off-control");
  const fixture = JSON.parse(readFileSync(path.resolve(__dirname, "../../fixtures/provider-effort-wire/codex-builtin-slugs.json"), "utf8")) as { slugs: string[] };
  for (const model of FIXTURE_BUILTINS) {
    assert.ok(fixture.slugs.includes(model), `${model} is a built-in slug per the fixture`);
  }
  for (const model of [...FIXTURE_BUILTINS, OFF_MODEL]) {
    const injected = model !== OFF_MODEL;
    const gw = await startGateway(scripted());
    t.after(() => gw.close());
    const run = await runExecutor({ dir: path.join(parent, model), gateway: gw, runId: `control-${model}`, ctx: {},
      modelMap: { default: { model, context_window: 65536 } } });
    assertReachedDone(run.result, `control-${model}`);
    const requests = fullLog(gw);
    assert.ok(requests.length >= 1);
    for (const req of requests) {
      assert.equal(req.json.model, model);
      assert.equal(sendsNoEffort(req), !injected,
        `${model}: a name ${injected ? "the runtime resolves to a built-in model gets its default effort injected" : "outside the built-in set sends no effort"} even though the worker sent none: ${describe(requests)}`);
    }
  }
  recordEvidence(PROVIDER_EFFORT_OFF_BUILTIN_CONTROL_TITLE, "pass");
});
