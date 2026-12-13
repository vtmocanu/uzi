// Issue #5115 (M3): what the REAL pinned Codex app-server sends a provider gateway when a model-map entry maps a
// reasoning effort LEVEL and the run's own request is uzi's built-in default (the mapped level replaces it) or an
// explicit choice (the request stands). Every case drives the production CodexExecutor (provider execution authority,
// production launcher/config/auth/transport, the real credential-free session store and the pinned app-server) against
// a loopback Responses gateway that answers every request with a SUCCESSFUL stream, and inspects EVERY request the
// gateway received. OS provisioning and supervisor evidence is simulated, as in the M4 P harness.
import assert from "node:assert/strict";
import { test } from "node:test";
import { promises as fs, mkdirSync } from "node:fs";
import path from "node:path";
import type { AgentTemplate, ClaimConfig } from "../../agent/src/protocol.js";
import { recordEvidence } from "./evidence.js";
import { PROVIDER_EFFORT_PRECEDENCE_WIRE_TITLE } from "./titles-provider.js";
import { P_LAYER_SKIP } from "./p-platform.js";
import type { ExecutorResult } from "../../agent/src/executor.js";
import {
  answered, CREDENTIAL, reasoningEffort, runExecutor, startGateway, threadKey,
  type Gateway, type GatewayReply, type GatewayRequest,
} from "./provider-effort-off-rig.js";

// Linux executes here; macOS must execute this P proof in the existing Linux runner.
// Gateway names that the pinned fixture does not mark as built-in Codex models.
const LEAD_MODEL = "corp-reasoner-lead";
const SOL_MODEL = "corp-reasoner-sol";

const PLAN_CALL = "plan-sub";
const DONE_CALL = "impl-done";
const SPAWN_CALL = "spawn-child";
const CHILD_ROLE_MARKER = "CHILD-ROLE-BODY-MARKER";
const CHILD_TASK_MARKER = "CHILD-TASK-MARKER";

/** `default` maps `low` and the `gpt-6-sol` slot maps `high`, so a request that was replaced shows which slot decided. */
const MODEL_MAP = { default: { model: LEAD_MODEL, context_window: 65536, effort: "low" as const },
  "gpt-6-sol": { model: SOL_MODEL, context_window: 65536, effort: "high" as const } };

/** The text of the last user message of the request: the prompt of the turn it belongs to. */
function lastUserText(req: GatewayRequest): string {
  const input = Array.isArray(req.json.input) ? req.json.input as Array<Record<string, unknown>> : [];
  const users = input.filter(item => item.type === "message" && item.role === "user");
  return JSON.stringify(users.at(-1)?.content ?? "");
}

/** A scripted lead: a plan turn submits a plan; an implement turn optionally delegates to a child, then signals done. */
function scripted(opts: { delegate?: boolean } = {}): (req: GatewayRequest) => GatewayReply {
  return (req) => {
    // The child role's body reaches only the child thread's developer instructions.
    if (req.text.includes(CHILD_ROLE_MARKER)) return { kind: "message", text: "child finished" };
    if (answered(req, DONE_CALL)) return { kind: "message", text: "all done" };
    if (!lastUserText(req).includes("Produce a plan for this work")) {
      if (opts.delegate && !answered(req, SPAWN_CALL)) {
        return { kind: "tool", callId: SPAWN_CALL, name: "spawn_agent", args: { subagent_type: "coder", prompt: CHILD_TASK_MARKER } };
      }
      return { kind: "tool", callId: DONE_CALL, name: "signal_done", args: {} };
    }
    if (answered(req, PLAN_CALL)) return { kind: "message", text: "plan submitted" };
    return { kind: "tool", callId: PLAN_CALL, name: "submit_plan", args: { plan_md: "# Plan\n1. do the focused thing\n" } };
  };
}

function agents(coder: Partial<AgentTemplate> = {}): AgentTemplate[] {
  return [
    { name: "lead", description: "the lead", prompt_body: "lead body", tools: null, skills: [] },
    { name: "coder", description: "a coder", prompt_body: `coder body ${CHILD_ROLE_MARKER}`, tools: null, skills: [], model: "gpt-6-sol", ...coder },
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

/** The FULL request log of a gateway. Every recorded request must be an authenticated /v1/responses request (the gateway answers anything else with 401). */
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

const builtin = (extra: ClaimConfig = {}): ClaimConfig => ({ default_effort: "medium", default_effort_source: "builtin", default_effort_builtin: true, ...extra }) as ClaimConfig;
const explicit = (extra: ClaimConfig = {}): ClaimConfig => ({ default_effort: "medium", default_effort_source: "run_override", ...extra }) as ClaimConfig;

test(PROVIDER_EFFORT_PRECEDENCE_WIRE_TITLE, { skip: P_LAYER_SKIP }, async (t) => {
  recordEvidence(PROVIDER_EFFORT_PRECEDENCE_WIRE_TITLE, "fail");
  withLoopback(t);
  const parent = await scratchDir(t, "provider-effort-precedence");
  const open: Gateway[] = [];
  t.after(async () => { await Promise.all(open.map(g => g.close())); });
  const gateway = async (respond: (req: GatewayRequest) => GatewayReply): Promise<Gateway> => { const g = await startGateway(respond); open.push(g); return g; };

  // (a) a built-in request on the `low` slot: the mapped level is what the gateway sees, on every request of the run.
  {
    const gw = await gateway(scripted());
    const run = await runExecutor({ dir: path.join(parent, "a-builtin"), gateway: gw, modelMap: MODEL_MAP, runId: "a-builtin", ctx: { config: builtin() } });
    assertReachedDone(run.result, "a-builtin");
    const requests = fullLog(gw);
    assert.ok(requests.length >= 2, `the lead sent its requests: ${describe(requests)}`);
    for (const req of requests) {
      assert.equal(req.json.model, LEAD_MODEL);
      assert.equal(reasoningEffort(req), "low", `a built-in request carries the mapped level: ${describe(requests)}`);
    }
  }

  // (b) the same run with an explicit request: the request stands over the mapped level.
  {
    const gw = await gateway(scripted());
    const run = await runExecutor({ dir: path.join(parent, "b-explicit"), gateway: gw, modelMap: MODEL_MAP, runId: "b-explicit", ctx: { config: explicit() } });
    assertReachedDone(run.result, "b-explicit");
    const requests = fullLog(gw);
    assert.ok(requests.length >= 2);
    for (const req of requests) assert.equal(reasoningEffort(req), "medium", `an explicit request keeps its level: ${describe(requests)}`);
  }

  // (c) plan on the `high` slot, implement on the `low` slot after the production approval recreates the epoch and resumes the same
  // thread: each phase carries ITS slot's level (the plan turn's level is not sticky across the resume).
  {
    const gw = await gateway(scripted());
    const { launches, result } = await runExecutor({ dir: path.join(parent, "c-switch"), gateway: gw, modelMap: MODEL_MAP, runId: "c-switch",
      ctx: { planApproved: false, approvedPlan: undefined, gatePlan: approve,
        config: builtin({ plan_phase: { model: "gpt-6-sol", effort: "medium", effort_source: "user_planning_default", effort_builtin: true } }) } });
    assertReachedDone(result, "c-switch");
    const requests = fullLog(gw);
    const plan = requests.filter(r => r.json.model === SOL_MODEL);
    const implement = requests.filter(r => r.json.model === LEAD_MODEL);
    assert.ok(plan.length >= 1 && implement.length >= 1, `both phases reached the gateway: ${describe(requests)}`);
    assert.equal(plan.length + implement.length, requests.length, `every request names the plan or the implement model: ${describe(requests)}`);
    for (const req of plan) assert.equal(reasoningEffort(req), "high", `the plan turn carries the plan slot's level: ${describe(requests)}`);
    for (const req of implement) assert.equal(reasoningEffort(req), "low", `an implement request after the switch carries the implement slot's level: ${describe(requests)}`);
    assert.equal(launches, 2, "plan approval recreated the provider epoch (a new app-server process resumed the saved thread)");
    assert.equal(new Set(requests.map(threadKey)).size, 1, `the implement requests continue the plan thread: ${describe(requests)}`);
  }

  // (d) a delegated child with no effort pin of its own is resolved against ITS slot (`high`), not the lead's (`low`); a child with a
  // template-pinned effort keeps that pin on the same slot.
  for (const [label, pin, want] of [["unpinned", undefined, "high"], ["pinned", "xhigh", "xhigh"]] as const) {
    const gw = await gateway(scripted({ delegate: true }));
    const run = await runExecutor({ dir: path.join(parent, `d-${label}`), gateway: gw, modelMap: MODEL_MAP, runId: `d-${label}`,
      ctx: { agents: agents(pin ? { effort: pin } : {}), config: builtin() } });
    assertReachedDone(run.result, `d-${label}`);
    const requests = fullLog(gw);
    const child = requests.filter(r => r.text.includes(CHILD_ROLE_MARKER));
    const leadRequests = requests.filter(r => !r.text.includes(CHILD_ROLE_MARKER));
    assert.ok(child.length >= 1, `the child thread was identified on the wire: ${describe(requests)}`);
    assert.ok(child.every(r => r.text.includes(CHILD_TASK_MARKER)), "the child request carries its delegated task");
    for (const req of child) {
      assert.equal(req.json.model, SOL_MODEL);
      assert.equal(reasoningEffort(req), want, `the ${label} child carries ${want}: ${describe(requests)}`);
    }
    for (const req of leadRequests) {
      assert.equal(req.json.model, LEAD_MODEL);
      assert.equal(reasoningEffort(req), "low", `the lead stays on its own slot's level beside the child: ${describe(requests)}`);
    }
  }

  recordEvidence(PROVIDER_EFFORT_PRECEDENCE_WIRE_TITLE, "pass");
});
