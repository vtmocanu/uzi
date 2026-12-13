import { after, describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import fs from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { query } from "@anthropic-ai/claude-agent-sdk";
import type { SpawnOptions } from "@anthropic-ai/claude-agent-sdk";
import { ClaudeHarness, type ClaudeTurnConfig } from "../src/claude-harness.js";
import { applyProviderSubagentEffort, fillSubagentEffort, pinnedSubagentEfforts } from "../src/agents.js";
import type { RunTurnRequest, RuntimeConfigObservation } from "../src/harness.js";
import { decodeProviderBinding, resolveProviderModel, sdkCredentialFromBinding } from "../src/provider-binding.js";
import type { ClaimClaudeProviderBinding } from "../src/protocol.js";
import { buildSdkEnv } from "../src/sdk-env.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { nullLogger } from "./helpers.js";
import { effortEvidence, findControlRequests, harnessDiagnostic, type CapturedRequest, type ControlSpec } from "./provider-effort-wire-capture.js";

// Issue #5115 (M2, Claude): a provider model-map entry whose effort is "off" sends NO effort on the
// wire, for the REAL pinned Claude CLI. Everything the worker computes comes from production code:
// the claim JSON goes through decodeProviderBinding, sdkCredentialFromBinding and buildSdkEnv, the
// model through resolveProviderModel, and each turn is built and driven by the production
// ClaudeHarness (prepareTurn -> buildSdkOptions -> startTurn, with its phase-switch barrier). The
// fixture adds only transport settings (HOME-relative dirs, NO_PROXY, no telemetry). It never sets
// CLAUDE_CODE_MODEL_CAPABILITIES and never drops an effort itself; the requested level is passed in as
// the run's request, exactly as the executor passes it.
//
// The loopback gateway answers every request with a SUCCESSFUL Anthropic stream, so sessions go on
// (a refusing gateway would end the run at the first request). EVERY captured request is inspected,
// retries, compaction and side requests included, for any body member naming effort, any
// `effort-*` anthropic-beta token and any effort/reasoning header. The gateway logs every request it
// receives on any path (the /v1/messages stream, /v1/messages/count_tokens, and a 404 for anything
// else): a request whose body names the off model is checked wherever it was sent, and one that names
// no model (a 404 path, an unparsable body) is checked for an effort body member. Each case also has a
// control: a non-off model in the same map still carries effort, so an absent field is the rule at
// work and not a CLI that never sends one. Cases (a) and (b) run twice, with and without the
// phase-switch barrier: production sets verifyApplied only on a phase switch, so an ordinary lead or
// resume turn relies on the env capability alone and only the wire assertion can catch a regression.
//
// Not covered here: SdkExecutor.run with the real CLI (provider-effort-off.test.ts drives the executor
// with a fake runtime and asserts the options and subagent definitions it builds).

const GATEWAY_PREFIX = "/gw";
const OFF_MODEL = "Corp-Opus-X"; // mixed case on purpose: the CLI lowercases the name it applies a capability to
const LEVEL_MODEL = "corp-sonnet";
const SIDE_MODEL = "corp-haiku";
const KEY = ["gw", "effort", "off", "wire", "words"].join("-");
const LEAD_ID = "UZI-LEAD-IDENTITY-5115";
const SUB_ID = "UZI-SUBAGENT-IDENTITY-5115";
const SUB_TASK = "UZI-SUBAGENT-TASK-5115";
const PER_MESSAGE = 5_000;
const TURN_BUDGET_MS = 90_000;
const REQUESTED = "high" as const;

function textOf(content: unknown): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content.map((b: { type?: string; text?: string; content?: unknown }) =>
    b.type === "tool_result" ? textOf(b.content) : typeof b.text === "string" ? b.text : "").join("\n");
}

interface Recorded {
  req: CapturedRequest;
  model: string;
  system: string;
  tools: string[];
  messageCount: number;
  firstText: string;
  lastText: string;
  isSubagent: boolean;
  isCompaction: boolean;
}
interface LoggedRequest { method: string; path: string; model: string | undefined; req: CapturedRequest }
type Reply = { text: string } | { tool: string; input: Record<string, unknown> };

/** A loopback Messages API that answers each request, whatever it is, with a successful SSE stream. */
class Gateway {
  readonly seen: Recorded[] = [];
  /** Every request on any path, before routing (count_tokens, 404 paths and non-JSON bodies included). */
  readonly all: LoggedRequest[] = [];
  private readonly server: http.Server;
  constructor(private readonly script: (r: Recorded, seen: readonly Recorded[]) => Reply) {
    this.server = http.createServer((req, res) => {
      req.socket.on("error", () => {});
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => this.handle(req, res, Buffer.concat(chunks).toString("utf8")));
    });
  }
  async listen(): Promise<string> {
    await new Promise<void>((r) => this.server.listen(0, "127.0.0.1", r));
    this.server.unref();
    return `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
  }
  async close(): Promise<void> {
    this.server.closeAllConnections();
    await new Promise<void>((resolve, reject) => this.server.close((e) => (e ? reject(e) : resolve())));
  }
  get requests(): CapturedRequest[] { return this.seen.map((r) => r.req); }
  forModel(model: string): Recorded[] { return this.seen.filter((r) => r.model.toLowerCase() === model.toLowerCase()); }

  private handle(req: http.IncomingMessage, res: http.ServerResponse, raw: string): void {
    const pathname = (req.url ?? "").split("?")[0];
    let loggedModel: string | undefined;
    try {
      const parsed: unknown = JSON.parse(raw);
      const m = typeof parsed === "object" && parsed !== null ? (parsed as { model?: unknown }).model : undefined;
      if (typeof m === "string") loggedModel = m;
    } catch { /* an unparsable body names no model */ }
    this.all.push({ method: req.method ?? "", path: pathname ?? "", model: loggedModel, req: { url: req.url ?? "", headers: req.headers, body: raw } });
    const json = (status: number, body: unknown): void => {
      res.writeHead(status, { "content-type": "application/json" });
      res.end(JSON.stringify(body));
    };
    if (req.method === "POST" && pathname === `${GATEWAY_PREFIX}/v1/messages/count_tokens`) return json(200, { input_tokens: 100 });
    if (req.method !== "POST" || pathname !== `${GATEWAY_PREFIX}/v1/messages`) return json(404, { type: "error", error: { type: "not_found_error", message: "nf" } });
    const body = JSON.parse(raw) as { model?: string; system?: string | Array<{ text?: string }>; stream?: boolean; tools?: Array<{ name: string }>; messages: Array<{ role: string; content: unknown }> };
    const system = typeof body.system === "string" ? body.system : (body.system ?? []).map((b) => b.text ?? "").join("\n");
    const last = body.messages[body.messages.length - 1];
    const lastText = last ? textOf(last.content) : "";
    const recorded: Recorded = {
      req: { url: req.url ?? "", headers: req.headers, body: raw },
      model: body.model ?? "",
      system,
      tools: (body.tools ?? []).map((t) => t.name),
      messageCount: body.messages.length,
      firstText: body.messages[0] ? textOf(body.messages[0].content) : "",
      lastText,
      isSubagent: system.includes(SUB_ID),
      isCompaction: /detailed summary of the conversation|summary of the conversation so far|CRITICAL: Respond with TEXT ONLY/i.test(lastText),
    };
    this.seen.push(recorded);
    const reply = recorded.isCompaction
      ? { text: "<analysis>a</analysis><summary>Work so far: ran echo commands.</summary>" }
      : this.script(recorded, this.seen);
    const content = "text" in reply
      ? [{ type: "text" as const, text: reply.text }]
      : [{ type: "tool_use" as const, id: `toolu_${this.seen.length}`, name: reply.tool, input: reply.input }];
    const stopReason = "text" in reply ? "end_turn" : "tool_use";
    const usage = { input_tokens: PER_MESSAGE * body.messages.length, output_tokens: 20 };
    const message = { id: `msg_${this.seen.length}`, type: "message", role: "assistant", model: body.model ?? "x", stop_reason: null as string | null, stop_sequence: null, usage };
    if (!body.stream) return json(200, { ...message, content, stop_reason: stopReason });
    res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
    const send = (event: string, data: unknown): void => { res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`); };
    send("message_start", { type: "message_start", message: { ...message, content: [] } });
    content.forEach((block, index) => {
      if (block.type === "text") {
        send("content_block_start", { type: "content_block_start", index, content_block: { type: "text", text: "" } });
        send("content_block_delta", { type: "content_block_delta", index, delta: { type: "text_delta", text: block.text } });
      } else {
        send("content_block_start", { type: "content_block_start", index, content_block: { type: "tool_use", id: block.id, name: block.name, input: {} } });
        send("content_block_delta", { type: "content_block_delta", index, delta: { type: "input_json_delta", partial_json: JSON.stringify(block.input) } });
      }
      send("content_block_stop", { type: "content_block_stop", index });
    });
    send("message_delta", { type: "message_delta", delta: { stop_reason: stopReason, stop_sequence: null }, usage });
    send("message_stop", { type: "message_stop" });
    res.end();
  }
}

const sayOk = (): Reply => ({ text: "ok" });

interface Rig {
  gw: Gateway;
  binding: ClaimClaudeProviderBinding;
  env: Record<string, string | undefined>;
  harness: ClaudeHarness;
  worktree: string;
  plugin: string;
  stderr: () => string;
  stopChildren: () => Promise<void>;
  close: () => Promise<void>;
}

interface TurnResult {
  sessionId: string | undefined;
  freshSession: boolean | undefined;
  outcome: string | undefined;
  observation: RuntimeConfigObservation | undefined;
  verified: boolean;
}

/** Test-only transport variables added to the SDK-provided child env (loopback gateway, no telemetry). */
const TRANSPORT_ENV = { NO_PROXY: "127.0.0.1", no_proxy: "127.0.0.1", DISABLE_TELEMETRY: "1", DISABLE_AUTOUPDATER: "1" } as const;

describe("provider effort off on the wire: the pinned Claude CLI through the production harness (issue #5115)", () => {
  const roots: string[] = [];
  const rigs: Rig[] = [];
  after(async () => {
    for (const r of rigs) await r.close();
    for (const r of roots) fs.rmSync(r, { recursive: true, force: true });
  });

  /** The claim's `provider` block for this map, decoded and turned into the SDK env by production code. */
  async function makeRig(modelMap: Record<string, unknown>, script: (r: Recorded, seen: readonly Recorded[]) => Reply = sayOk): Promise<Rig> {
    const gw = new Gateway(script);
    const origin = await gw.listen();
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-effort-off-it-"));
    roots.push(root);
    const home = path.join(root, "home");
    const worktree = path.join(root, "worktree");
    const tmp = path.join(root, "tmp");
    const plugin = path.join(root, "plugin");
    for (const d of [path.join(home, ".claude"), worktree, tmp, path.join(plugin, ".claude-plugin")]) fs.mkdirSync(d, { recursive: true });
    fs.writeFileSync(path.join(home, ".claude", "settings.json"), "{}\n");
    fs.writeFileSync(path.join(plugin, ".claude-plugin", "plugin.json"), JSON.stringify({ name: "effort-off-proof", version: "1.0.0" }));
    const claimed = decodeProviderBinding({
      provider: {
        provider_id: "p-5115", revision: 1, engine: "claude", protocol: "anthropic_messages", base_url: `${origin}${GATEWAY_PREFIX}`,
        auth_style: "bearer", credential: KEY, model_map: modelMap,
      },
    }, { UZI_PROVIDER_ALLOW_LOOPBACK: "true" } as NodeJS.ProcessEnv);
    assert.ok(claimed && claimed.engine === "claude", "the claim decodes to a Claude provider binding");
    const env = { ...buildSdkEnv(sdkCredentialFromBinding(claimed), home), TMPDIR: tmp, ...TRANSPORT_ENV } as Record<string, string | undefined>;
    let stderr = "";
    const children = new Set<ChildProcess>();
    const spawnChild = (o: SpawnOptions): ChildProcess => {
      // As production spawnDetached does: the child's env is the SDK-provided options env, plus only
      // the transport-specific variables this fixture needs.
      const child = spawn(o.command, o.args, { cwd: o.cwd, env: { ...o.env, ...TRANSPORT_ENV } as NodeJS.ProcessEnv, stdio: ["pipe", "pipe", "pipe"] });
      children.add(child);
      child.stderr?.on("data", (d: Buffer) => { stderr = (stderr + d.toString("utf8")).slice(-4_000); });
      child.once("close", () => children.delete(child));
      return child;
    };
    const harness = new ClaudeHarness({
      queryFn: query as unknown as SdkQueryFn, spawn: spawnChild, kill: () => true, log: nullLogger(), contextUsageTimeoutMs: 2_000,
      spawnedPids: new Set<number>(), homeDir: home,
    });
    const rig: Rig = {
      gw, binding: claimed, env, harness, worktree, plugin, stderr: () => stderr,
      stopChildren: async () => {
        await Promise.all([...children].map(async (c) => {
          if (c.exitCode !== null || c.signalCode !== null) return;
          const closed = once(c, "close");
          c.kill("SIGKILL");
          await closed;
        }));
      },
      close: async () => {
        await rig.stopChildren();
        await gw.close().catch(() => undefined);
      },
    };
    rigs.push(rig);
    return rig;
  }

  /** One lead turn: the model resolves through the bound map and the requested level goes into the
   *  turn config as the executor passes it; the harness assembles the SDK options from that. */
  async function turn(rig: Rig, input: {
    model: string; effort?: typeof REQUESTED; prompt: string; resume?: string; agents?: ClaudeTurnConfig["agents"]; verifyOff?: boolean;
    /** Issue #5115 (M3): the requested effort is uzi's built-in default (the claim's flag), so a mapped level may replace it. */
    builtin?: boolean;
    /** Issue #5115 (M3): the effort the phase-switch barrier expects the runtime to apply (what the executor sent). */
    verifyEffort?: string;
  }): Promise<TurnResult> {
    const model = resolveProviderModel(input.model, rig.binding.model_map);
    const config: ClaudeTurnConfig = {
      cwd: rig.worktree, env: rig.env, skillsPluginPath: rig.plugin, skills: [], systemPrompt: `${LEAD_ID}. Be brief.`,
      agents: input.agents ?? {}, mcpServers: {}, preToolUse: [], model,
      ...(input.effort !== undefined ? { effort: input.effort } : {}),
      providerModelMap: rig.binding.model_map,
      ...(input.builtin ? { effortBuiltin: true } : {}),
    };
    rig.harness.prepareTurn(config, {});
    const abort = new AbortController();
    const timer = setTimeout(() => abort.abort(), TURN_BUDGET_MS);
    const result: TurnResult = { sessionId: undefined, freshSession: undefined, outcome: undefined, observation: undefined, verified: false };
    const request: RunTurnRequest = {
      prompt: input.prompt, systemPrompt: "", signal: abort.signal, phase: "implement", agents: {}, leadSkills: [],
      ...(input.resume !== undefined ? { resumeSessionId: input.resume } : {}),
      onRuntimeConfig: (o) => { result.observation = o; },
      ...(input.verifyOff
        ? { verifyApplied: { model: rig.env.ANTHROPIC_DEFAULT_OPUS_MODEL!, effortOff: true as const }, onPhaseVerified: () => { result.verified = true; } }
        : input.verifyEffort !== undefined
          ? { verifyApplied: { model: rig.env.ANTHROPIC_DEFAULT_SONNET_MODEL!, effort: input.verifyEffort }, onPhaseVerified: () => { result.verified = true; } }
          : {}),
    };
    try {
      for await (const ev of rig.harness.startTurn(request).events) {
        if (ev.kind === "initialized") { result.sessionId = ev.sessionId; result.freshSession = ev.freshSession; }
        if (ev.kind === "turn_finished") { result.outcome = ev.terminal.outcome; result.sessionId ??= ev.sessionId; }
      }
    } catch (err) {
      assert.fail(`turn failed: ${harnessDiagnostic({ error: err, stderr: rig.stderr(), redact: [KEY, rig.worktree] })}\nseen: ${trace(rig.gw)}`);
    } finally {
      clearTimeout(timer);
      await rig.stopChildren().catch(() => undefined);
    }
    return result;
  }

  const trace = (gw: Gateway): string =>
    `[${[...new Set(gw.all.map((l) => `${l.method} ${l.path}`))].join(", ")}] ` + gw.seen.map((r) => `${r.isSubagent ? "sub" : r.isCompaction ? "COMPACT" : "lead"}/${r.model}/${Object.keys(effortEvidence(r.req).fields).join("+") || "no-effort"}`).join(" ");

  const spec = (model: string, marker: string): ControlSpec => ({
    pathname: `${GATEWAY_PREFIX}/v1/messages`, authStyle: "bearer", key: KEY, model, marker, promptField: "messages",
  });

  /** Every request the gateway captured for `model`, after a positive control that at least one of them
   *  is the one the case drove (path, key, content-type, mapped model and the case's marker). */
  function requestsFor(gw: Gateway, model: string, marker: string): Recorded[] {
    const mine = gw.forModel(model);
    // The control compares the model exactly; the request carries the name as the map configured it.
    const named = mine[0]?.model ?? model;
    assert.ok(findControlRequests(gw.requests, spec(named, marker)).length > 0,
      `no request met the positive control for ${model} and ${marker}\nseen: ${trace(gw)}`);
    return mine;
  }

  /** Every request in the capture is looked at; those for `model` must carry no effort of any kind. */
  function assertNoEffortFor(gw: Gateway, model: string, what: string): void {
    const mine = gw.forModel(model);
    assert.ok(mine.length > 0, `${what}: no request for ${model}`);
    for (const r of mine) {
      const e = effortEvidence(r.req);
      assert.deepEqual(e, { fields: {}, betas: [], headers: [] }, `${what}: a request for ${model} (${r.isSubagent ? "subagent" : r.isCompaction ? "compaction" : "lead"}) carries effort\nseen: ${trace(gw)}`);
    }
    // Every request on every path: one that names the off model carries no effort anywhere; one that
    // names no model (404 paths, unparsable bodies) carries no effort body member.
    for (const l of gw.all) {
      const where = `${l.method} ${l.path}`;
      if (l.model !== undefined && l.model.toLowerCase() === model.toLowerCase()) {
        assert.deepEqual(effortEvidence(l.req), { fields: {}, betas: [], headers: [] }, `${what}: ${where} for ${model} carries effort\nseen: ${trace(gw)}`);
      } else if (l.model === undefined && l.req.body.trim() !== "") {
        assert.deepEqual(unattributedEffortFields(l.req), [], `${what}: ${where} (names no model) carries an effort member\nseen: ${trace(gw)}`);
      }
    }
  }

  /** Body members naming effort on a request that did not parse as a model-bearing JSON object. */
  function unattributedEffortFields(req: CapturedRequest): string[] {
    let parsed: unknown;
    try { parsed = JSON.parse(req.body); } catch { return /effort/i.test(req.body) ? ["(unparsable body mentions effort)"] : []; }
    return typeof parsed === "object" && parsed !== null ? Object.keys(parsed).filter((k) => /effort/i.test(k)) : [];
  }

  /** The control: every request for `model` carries the requested effort in a body member and the effort beta. */
  function assertEffortFor(gw: Gateway, model: string, what: string): void {
    const mine = gw.forModel(model);
    assert.ok(mine.length > 0, `${what}: no request for ${model}`);
    for (const r of mine) {
      const e = effortEvidence(r.req);
      assert.ok(Object.values(e.fields).includes(REQUESTED), `${what}: a request for ${model} carries no ${REQUESTED} effort member: ${JSON.stringify(e)}`);
      assert.ok(e.betas.length > 0, `${what}: a request for ${model} carries no effort beta`);
    }
  }

  const MAP = {
    opus: { model: OFF_MODEL, effort: "off" },
    sonnet: { model: LEVEL_MODEL },
    haiku: { model: SIDE_MODEL },
  };

  for (const barrier of [true, false]) it(`(a)+(e) an off model with an explicit pinned level sends no effort, ${barrier ? "behind the phase-switch barrier" : "with no barrier (the env capability alone)"}`, { timeout: 150_000 }, async () => {
    const started = Date.now();
    const rig = await makeRig(MAP);
    const marker = "EFFORT-OFF-A-marker";
    const off = await turn(rig, { model: "opus", effort: REQUESTED, prompt: `${marker} say ok`, verifyOff: barrier });
    assert.equal(off.outcome, "success");
    assert.equal(off.verified, barrier, barrier ? "the phase-switch barrier admitted the effortless model" : "no barrier ran");
    requestsFor(rig.gw, OFF_MODEL, marker);
    assertNoEffortFor(rig.gw, OFF_MODEL, "off model, pinned level");
    // The wire assertion above comes first so it is the gate when the env capability is missing;
    // these only explain it.
    assert.equal(rig.env.CLAUDE_CODE_MODEL_CAPABILITIES, "corp-opus-x=-effort", "the env the worker built lists the off model, lowercased");
    assert.deepEqual(off.observation && { effort: off.observation.effort, evidence: off.observation.effortEvidence },
      { effort: null, evidence: "claude_get_settings" }, "(e) getSettings().applied.effort is null");
    for (const r of rig.gw.seen) assert.ok([OFF_MODEL, LEVEL_MODEL, SIDE_MODEL].includes(r.model), `an unexpected model ${r.model}`);

    // Control, same map and same env: the level model, same requested level, carries effort.
    const markerB = "EFFORT-OFF-A-control-marker";
    const level = await turn(rig, { model: "sonnet", effort: REQUESTED, prompt: `${markerB} say ok` });
    assert.equal(level.outcome, "success");
    requestsFor(rig.gw, LEVEL_MODEL, markerB);
    assertEffortFor(rig.gw, LEVEL_MODEL, "control");
    assert.equal(level.observation?.effort, REQUESTED, "control: the runtime reports the level");
    assertNoEffortFor(rig.gw, OFF_MODEL, "off model after the control turn");
    console.log(`(a)+(e): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

  for (const barrier of [true, false]) it(`(b) a session that carried effort on a level model resumes on the off model: same session id, no effort, ${barrier ? "behind the barrier" : "with no barrier"}`, { timeout: 150_000 }, async () => {
    const started = Date.now();
    const rig = await makeRig(MAP);
    const first = "EFFORT-OFF-B-first-marker";
    const one = await turn(rig, { model: "sonnet", effort: REQUESTED, prompt: `${first} say ok` });
    assert.equal(one.outcome, "success");
    assert.ok(one.sessionId, "the first turn established a session");
    assertEffortFor(rig.gw, LEVEL_MODEL, "first turn (control)");
    assert.equal(rig.gw.forModel(OFF_MODEL).length, 0);

    const second = "EFFORT-OFF-B-second-marker";
    const two = await turn(rig, { model: "opus", effort: REQUESTED, prompt: `${second} say ok again`, resume: one.sessionId, verifyOff: barrier });
    assert.equal(two.outcome, "success");
    assert.equal(two.sessionId, one.sessionId, "the same session id continues");
    assert.notEqual(two.freshSession, true, "the harness did not see a fresh session");
    assert.equal(two.verified, barrier, barrier ? "the post-switch barrier admitted the resumed effortless turn" : "no barrier ran");
    const resumed = requestsFor(rig.gw, OFF_MODEL, second);
    assert.ok(resumed.some((r) => r.req.body.includes(first)), "a request for the off model carries the first turn's history (the session really resumed)");
    assertNoEffortFor(rig.gw, OFF_MODEL, "resumed on the off model");
    assert.equal(two.observation?.effort, null);
    console.log(`(b): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

  it("(c) a native subagent on the off model sends no effort, with or without its own effort on the definition", { timeout: 150_000 }, async () => {
    const started = Date.now();
    const marker = "EFFORT-OFF-C-marker";
    for (const production of [true, false]) {
      let spawned = false;
      const rig = await makeRig(MAP, (r) => {
        if (r.isSubagent) return { text: "subagent done" };
        if (!spawned && r.tools.some((t) => t === "Agent" || t === "Task")) {
          spawned = true;
          return { tool: r.tools.includes("Agent") ? "Agent" : "Task", input: { description: "sub", prompt: `${SUB_TASK} do the thing`, subagent_type: "helper" } };
        }
        return { text: "lead done" };
      });
      // The roster as the executor builds it: the definition names its own effort, the lead's level is
      // filled in, then an off model's effort is dropped (production = true). With production = false the
      // definition still carries effort "max" to the CLI, which only the env capability can then suppress.
      const roster = { helper: { description: "does one thing", prompt: `Do what the task says. ${SUB_ID}`, tools: ["Bash"], model: "opus", effort: "max" as const } };
      const agents = fillSubagentEffort(roster, REQUESTED);
      if (production) applyProviderSubagentEffort(agents, pinnedSubagentEfforts(roster), { model: resolveProviderModel("sonnet", rig.binding.model_map), effort: REQUESTED, builtin: false }, rig.binding.model_map);
      assert.equal(agents.helper!.effort, production ? undefined : "max", "the definition the CLI receives");
      const result = await turn(rig, { model: "sonnet", effort: REQUESTED, prompt: `${marker} delegate`, agents });
      assert.equal(result.outcome, "success");
      const subs = rig.gw.seen.filter((r) => r.isSubagent);
      assert.ok(subs.length > 0, `the subagent was positively identified by its system prompt marker (production=${production})\nseen: ${trace(rig.gw)}`);
      for (const s of subs) assert.equal(s.model.toLowerCase(), OFF_MODEL.toLowerCase(), "the subagent ran on the off model");
      requestsFor(rig.gw, OFF_MODEL, SUB_TASK);
      assertNoEffortFor(rig.gw, OFF_MODEL, `subagent on the off model (production=${production})`);
      // Control: the lead is on the level model in the same map and still carries effort.
      assertEffortFor(rig.gw, LEVEL_MODEL, `lead control (production=${production})`);
    }
    console.log(`(c): ${Date.now() - started} ms`);
  });

  it("(d) the CLI's own compaction on the off model sends no effort", { timeout: 150_000 }, async () => {
    const started = Date.now();
    // A small context window on the off entry (buildSdkEnv turns it into CLAUDE_CODE_MAX_CONTEXT_TOKENS) so
    // the reported usage reaches the compaction point after a handful of tool turns.
    const rig = await makeRig({ ...MAP, opus: { model: OFF_MODEL, effort: "off", context_window: 50_000 } }, (r, seen) => {
      const toolTurns = r.req.body.split('"type":"tool_use"').length - 1;
      return toolTurns >= 40 || seen.some((x) => x.isCompaction)
        ? { text: "lead done" }
        : { tool: "Bash", input: { command: "echo lead", description: "lead step" } };
    });
    assert.equal(rig.env.CLAUDE_CODE_MAX_CONTEXT_TOKENS, "50000");
    const marker = "EFFORT-OFF-D-marker";
    const result = await turn(rig, { model: "opus", effort: REQUESTED, prompt: `${marker} run the steps`, verifyOff: true });
    assert.equal(result.outcome, "success");
    assert.ok(rig.gw.seen.some((r) => r.isCompaction), `the CLI issued a compaction request\nseen: ${trace(rig.gw)}`);
    for (const r of rig.gw.seen.filter((x) => x.isCompaction)) assert.equal(r.model.toLowerCase(), OFF_MODEL.toLowerCase());
    requestsFor(rig.gw, OFF_MODEL, marker);
    assertNoEffortFor(rig.gw, OFF_MODEL, "compaction on the off model");
    console.log(`(d): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

  // ── Issue #5115 (M3): a mapped LEVEL on the wire ────────────────────────────────────────────────────
  // The same real CLI and production harness, with a level on the sonnet entry. A request that is uzi's
  // built-in default is replaced by the mapped level; an explicit request keeps its own level.

  /** Every request for `model` carries `output_config.effort` = `level` and no other effort level anywhere. */
  function assertEffortLevelFor(gw: Gateway, model: string, level: string, what: string): void {
    const mine = gw.forModel(model);
    assert.ok(mine.length > 0, `${what}: no request for ${model}\nseen: ${trace(gw)}`);
    for (const r of mine) {
      const e = effortEvidence(r.req);
      assert.equal(e.fields["output_config.effort"], level, `${what}: output_config.effort of a request for ${model}: ${JSON.stringify(e)}\nseen: ${trace(gw)}`);
      assert.deepEqual(Object.values(e.fields), [level], `${what}: every effort member names ${level}: ${JSON.stringify(e)}`);
      assert.ok(e.betas.length > 0, `${what}: the effort beta is present`);
    }
  }
  const MAPPED_MAP = { ...MAP, sonnet: { model: LEVEL_MODEL, effort: "low" } };

  for (const barrier of [true, false]) it(`(M3-a) a built-in request on a model with a mapped level sends the mapped level, ${barrier ? "behind the phase-switch barrier expecting it" : "with no barrier"}`, { timeout: 150_000 }, async () => {
    const started = Date.now();
    const rig = await makeRig(MAPPED_MAP);
    const marker = "EFFORT-MAPPED-A-marker";
    const result = await turn(rig, { model: "sonnet", effort: REQUESTED, builtin: true, prompt: `${marker} say ok`, ...(barrier ? { verifyEffort: "low" } : {}) });
    assert.equal(result.outcome, "success");
    assert.equal(result.verified, barrier, barrier ? "the barrier admitted the mapped level it was told to expect" : "no barrier ran");
    requestsFor(rig.gw, LEVEL_MODEL, marker);
    assertEffortLevelFor(rig.gw, LEVEL_MODEL, "low", "built-in request, mapped level");
    assert.equal(result.observation?.effort, "low", "the runtime reports the mapped level");
    console.log(`(M3-a): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

  it("(M3-b) an explicit request on a model with a mapped level keeps its own level", { timeout: 150_000 }, async () => {
    const started = Date.now();
    const rig = await makeRig(MAPPED_MAP);
    const marker = "EFFORT-MAPPED-B-marker";
    const result = await turn(rig, { model: "sonnet", effort: REQUESTED, prompt: `${marker} say ok` });
    assert.equal(result.outcome, "success");
    requestsFor(rig.gw, LEVEL_MODEL, marker);
    assertEffortLevelFor(rig.gw, LEVEL_MODEL, REQUESTED, "explicit request, mapped level");
    assert.equal(result.observation?.effort, REQUESTED);
    console.log(`(M3-b): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

  it("(M3-c) a built-in request on the off model still sends nothing, beside the mapped level on the other", { timeout: 150_000 }, async () => {
    const started = Date.now();
    const rig = await makeRig(MAPPED_MAP);
    const marker = "EFFORT-MAPPED-C-marker";
    const off = await turn(rig, { model: "opus", effort: REQUESTED, builtin: true, prompt: `${marker} say ok`, verifyOff: true });
    assert.equal(off.outcome, "success");
    assert.equal(off.verified, true);
    requestsFor(rig.gw, OFF_MODEL, marker);
    assertNoEffortFor(rig.gw, OFF_MODEL, "built-in request, off model");
    console.log(`(M3-c): ${Date.now() - started} ms, ${rig.gw.seen.length} requests`);
  });

});
