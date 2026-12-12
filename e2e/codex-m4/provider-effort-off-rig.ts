// Issue #5115 (M2): the shared rig of the Codex `effort: off` wire proofs. It drives the production
// CodexExecutor (provider execution authority, production launcher/config/auth/transport, the real
// credential-free session store and the pinned app-server) against a loopback Responses gateway that
// answers every request with a SUCCESSFUL stream, and records EVERY request so a proof can look at each
// one (retries, resumed turns and child threads included). OS provisioning and supervisor evidence is
// simulated, as in the M4 P harness.
import assert from "node:assert/strict";
import { promises as fs, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import path from "node:path";
import { PassThrough } from "node:stream";
import { CodexExecutor, type CodexExecutorDeps } from "../../agent/src/codex/codex-executor.js";
import { createCodexProviderExecutionAuthority } from "../../agent/src/codex/select.js";
import { launchCodexRoot, CODEX_BIN } from "../../agent/src/codex/launcher.js";
import { CodexSessionStore } from "../../agent/src/codex/session-state.js";
import type { ClaimCodexProviderBinding } from "../../agent/src/protocol.js";
import type { EmittedMessage, ExecutorResult, RunContext } from "../../agent/src/executor.js";
import { makeDirectCodexSpawn } from "./direct-codex-spawn.js";
import { nullLogger } from "../../agent/test/helpers.js";
import type { CapturedRequest } from "../../agent/test/provider-effort-wire-capture.js";
import { resolveCodexBin } from "./provision.js";

/** Assembled at runtime from plain words: no provider-token-shaped literal in source. */
export const CREDENTIAL = ["gw", "effort", "off", "fixture", "words"].join("-");

/** One request the gateway recorded, with its parsed body. */
export interface GatewayRequest extends CapturedRequest {
  index: number;
  json: Record<string, unknown>;
  text: string;
}

/** What the gateway answers with: one assistant message, or one call of a worker tool. The call is a plain function
 *  call when the request advertises the tool (an unknown gateway model name) and a code-mode `exec` cell otherwise
 *  (a built-in model name, which the runtime gives its own tool surface). */
export type GatewayReply = { kind: "message"; text: string } | { kind: "tool"; callId: string; name: string; args: Record<string, unknown> };

export interface Gateway {
  readonly baseUrl: string;
  readonly requests: GatewayRequest[];
  close(): Promise<void>;
}

/** Start a loopback Responses gateway under /v1. Every authenticated POST /v1/responses gets a SUCCESSFUL stream
 *  built from `respond`; anything else is a 401 and is recorded too, so a proof sees it. */
export async function startGateway(respond: (req: GatewayRequest) => GatewayReply): Promise<Gateway> {
  const requests: GatewayRequest[] = [];
  let accepted = 0;
  const server: Server = createServer((request, response) => {
    const chunks: Buffer[] = [];
    request.on("error", () => {});
    request.on("data", (chunk: Buffer) => chunks.push(chunk));
    request.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      let json: Record<string, unknown> = {};
      try { json = JSON.parse(body) as Record<string, unknown>; } catch { /* a non-JSON body is recorded as {} */ }
      const recorded: GatewayRequest = { url: request.url ?? "", headers: request.headers, body, index: requests.length, json, text: body };
      requests.push(recorded);
      if (request.method !== "POST" || request.url !== "/v1/responses" || request.headers.authorization !== `Bearer ${CREDENTIAL}`) {
        response.writeHead(401, { connection: "close" }).end();
        return;
      }
      accepted += 1;
      const id = `effort-off-${accepted}`;
      const reply = respond(recorded);
      const advertised = Array.isArray(json.tools) && (json.tools as Array<{ name?: unknown }>).some(tool => tool.name === (reply.kind === "tool" ? reply.name : ""));
      const item = reply.kind === "message"
        ? { type: "message", role: "assistant", content: [{ type: "output_text", text: reply.text }] }
        : advertised
          ? { type: "function_call", call_id: reply.callId, name: reply.name, arguments: JSON.stringify(reply.args) }
          : { type: "custom_tool_call", call_id: reply.callId, name: "exec", input: `text(await tools.${reply.name}(${JSON.stringify(reply.args)}));` };
      const frames = [
        { type: "response.created", response: { id } },
        { type: "response.output_item.done", item },
        { type: "response.completed", response: { id, usage: { input_tokens: 0, output_tokens: 0,
          total_tokens: 0, input_tokens_details: null, output_tokens_details: null } } },
      ];
      response.writeHead(200, { "content-type": "text/event-stream" });
      response.end(frames.map(frame => `event: ${frame.type}\ndata: ${JSON.stringify(frame)}\n\n`).join(""));
    });
  });
  await new Promise<void>((resolve, reject) => { server.once("error", reject); server.listen(0, "127.0.0.1", resolve); });
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  return {
    baseUrl: `http://127.0.0.1:${address.port}/v1`,
    requests,
    close: () => new Promise<void>(resolve => server.close(() => resolve())),
  };
}

/** The responses requests of a gateway (path and bearer already enforced by the gateway). */
export function responsesRequests(gateway: Gateway): GatewayRequest[] {
  return gateway.requests.filter(r => r.url === "/v1/responses");
}

/** `reasoning.effort` as the request body carries it (undefined when absent). */
export function reasoningEffort(req: GatewayRequest): unknown {
  const reasoning = req.json.reasoning;
  return reasoning !== null && typeof reasoning === "object" ? (reasoning as Record<string, unknown>).effort : undefined;
}

/** The thread the request belongs to: the app-server's prompt cache key is the thread id. */
export function threadKey(req: GatewayRequest): string | undefined {
  const key = req.json.prompt_cache_key;
  return typeof key === "string" ? key : undefined;
}

export interface RigOptions {
  /** Per-case scratch directory (must be inside the worktree's scratch). */
  dir: string;
  gateway: Gateway;
  modelMap: ClaimCodexProviderBinding["model_map"];
  /** Extra RunContext fields; the rig supplies the run identity, worktree and emitter. */
  ctx: Partial<RunContext>;
  runId: string;
  /** Replace the default test provider fixture model (the executor-level default). */
  providerModel?: string;
}

export interface RigResult {
  result: ExecutorResult;
  emitted: EmittedMessage[];
  /** How many times the production launcher launched a pinned app-server (one per epoch). */
  launches: number;
}

/** A run of the production executor against the gateway, with a real session store under `dir`. */
export async function runExecutor(opts: RigOptions): Promise<RigResult> {
  const resolved = resolveCodexBin();
  const { dir, gateway } = opts;
  const binding = createCodexProviderExecutionAuthority({ provider_id: "effort-off", revision: 3, engine: "codex",
    protocol: "openai_responses", base_url: gateway.baseUrl, auth_style: "bearer", credential: CREDENTIAL, model_map: opts.modelMap });
  const vendorCalls: string[] = [];
  const forbidden = (name: string) => () => { vendorCalls.push(name); throw new Error(name); };
  const client = { releaseCodex: forbidden("release"), refreshCodex: forbidden("refresh"),
    codexAdmissionReporter: forbidden("admission-reporter"), checkCodexOperationAdmission: forbidden("operation-admission") };
  const home = path.join(dir, "home"), workspace = path.join(dir, "work");
  await fs.mkdir(workspace, { recursive: true });
  let launches = 0, removals = 0, disposals = 0;
  const streams: PassThrough[] = [];
  const deps: CodexExecutorDeps = {
    installDeps: async () => ({ results: [], truncated: false }),
    provisionRunTools: async () => ({ toolEnv: {} }),
    spawnCommand: async () => ({ code: 0, stdout: JSON.stringify({ uzi_envprobe: 1, proc: "ok", home: "ok", tmp: "ok" }) + "\n", stderr: "" }),
    rootStartTime: pid => pid * 10,
    launchEffectRoot: async () => {
      const stdin = new PassThrough(), stdout = new PassThrough(), stderr = new PassThrough();
      streams.push(stdin, stdout, stderr);
      return { started: { event: "started", supervisorPid: 200, childPid: 201, subreaper: true,
        nondumpable: true, uid: 10003, liveCapsZero: true, capBoundingSet: "0xc0", noNewPrivs: true },
        supervisorPid: 200, transport: { stdin, stdout, stderr },
        snapshot: async () => ({ event: "snapshot", id: 1, processes: [] }),
        observe: async () => ({ event: "observe", id: 1, state: "unavailable", reason: "unreadable" }),
        waitChild: async () => ({ event: "child_exit", code: 0 }),
        failed: undefined, whenFailed: new Promise<Error>(() => {}),
        dispose: async () => ({ clean: true, event: { event: "dispose", id: 1, state: "drained", authority: "ECHILD+__WALL" } }) };
    },
    wireFileop: () => ({ client: { op: async () => ({ ok: true }) }, dispose: async () => {} }),
    // The real credential-free store: the plan thread's rollout is persisted and adopted by the next app-server.
    // The real store. The injected launch seam owns a synthetic filesystem, so the epoch's per-launch parent
    // directory (which the production launcher creates as the runner) is created here before the store adopts into it.
    sessionStore: { ...CodexSessionStore, adopt: async (storeDir, codexHome, adoptOpts) => {
      mkdirSync(path.dirname(codexHome), { recursive: true });
      return CodexSessionStore.adopt(storeDir, codexHome, adoptOpts);
    } },
    launchCodexRootForTest: async (spec, launcherDeps) => {
      launches++;
      assert.equal(spec.authMode, "provider");
      assert.equal(spec.codexBin, CODEX_BIN);
      const envSink = {};
      const spawn = makeDirectCodexSpawn(resolved.codexBin, 10002, envSink);
      const handle = await launchCodexRoot(spec, { ...launcherDeps,
        env: { UZI_UID_SPLIT: "1", UZI_PROVIDER_ALLOW_LOOPBACK: "true" },
        resolveRunnerUid: () => 10002, rootStartTime: () => 1,
        makeRunnerTrees: request => {
          for (const d of request.dirs) mkdirSync(d, { recursive: true });
          for (const file of request.files) writeFileSync(file.path, file.content, { mode: file.mode });
        },
        removeRunnerTree: request => { removals++; rmSync(request.root, { recursive: true, force: true }); },
        spawnSupervisor: (command, args, options) => spawn(command, args, options),
      });
      return { ...handle, dispose: async ms => {
        const result = await handle.dispose(ms);
        assert.equal(result.clean, true, JSON.stringify(result));
        disposals++;
        return result;
      } };
    },
    idleMs: 15000, wallMs: 60000, boundaryDeadlineMs: 5000, childTurnDeadlineMs: 20000, commandTmpdir: dir,
  };
  const executor = new CodexExecutor(nullLogger(), home, { binding, client: client as never,
    provider: { name: "openai", baseUrl: "https://unused.invalid/v1", envKey: "OPENAI_API_KEY", model: opts.providerModel ?? "unused-default" } }, deps);
  const emitted: EmittedMessage[] = [];
  let result: ExecutorResult;
  try {
    result = await executor.run({ runId: opts.runId, issueIid: 42, issueTitle: "Fake issue",
      issueDescription: "Complete the focused proof", worktreePath: workspace, branch: "agent/issue-42",
      planApproved: true, approvedPlan: "unused", agents: [], emit: m => { emitted.push(m); }, ...opts.ctx } as RunContext);
  } finally {
    for (const stream of streams) stream.destroy();
  }
  assert.ok(disposals >= 1, "the production launcher disposed the app-server");
  assert.ok(removals >= 1, "the per-launch trees were removed");
  assert.deepEqual(vendorCalls, [], "a provider run never touches the vendor credential client");
  return { result, emitted, launches };
}

/** Whether the request already carries the output of the tool call `callId` (a function or an exec cell). */
export function answered(req: GatewayRequest, callId: string): boolean {
  const input = req.json.input;
  return Array.isArray(input) && input.some(item => item !== null && typeof item === "object"
    && (item as Record<string, unknown>).call_id === callId && String((item as Record<string, unknown>).type).endsWith("_output"));
}
