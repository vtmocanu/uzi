// Issue #5112: which effort fields does the REAL pinned Codex app-server send to a provider
// gateway? The provider Test effort check builds its Responses request from
// fixtures/provider-effort-wire/wire.json. This capture drives the same production path as
// bound-provider-root.test.ts (CodexExecutor with a provider execution authority, the production
// launcher/config/auth/transport and the pinned app-server) once per effort level, the level
// entering exactly as production supplies it (the claim's config.default_effort, which the executor
// sends as turn/start `effort`), against a loopback Responses fake under /v1. It then asserts the
// allowlisted projection of the first matching request equals the committed fixture. It never
// rewrites the fixture.
// OS provisioning and supervisor evidence are simulated, as in the M4 P harness.
import assert from "node:assert/strict";
import { test } from "node:test";
import { promises as fs, mkdirSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import path from "node:path";
import { PassThrough } from "node:stream";
import { CodexExecutor, type CodexExecutorDeps } from "../../agent/src/codex/codex-executor.js";
import { createCodexProviderExecutionAuthority } from "../../agent/src/codex/select.js";
import { launchCodexRoot, CODEX_BIN } from "../../agent/src/codex/launcher.js";
import { makeDirectCodexSpawn } from "./direct-codex-spawn.js";
import { nullLogger } from "../../agent/test/helpers.js";
import {
  LEVELS, bodyKeys, findControlRequest, projectRequest, readWireFixture,
  type CapturedRequest, type Level,
} from "../../agent/test/provider-effort-wire-capture.js";
import { parseLock, resolveCodexBin } from "./provision.js";
import { recordEvidence } from "./evidence.js";
import { PROVIDER_EFFORT_WIRE_TITLE } from "./titles-provider.js";
import { P_LAYER_SKIP } from "./p-platform.js";

// Linux executes here; macOS must execute this P proof in the existing Linux runner.
// Missing or invalid pinned runtime is a provisioning failure, never a skip.
const MODEL = "gpt-6-astra";
// Assembled at runtime from plain words: no provider-token-shaped literal in source.
const CREDENTIAL = ["gw", "effort", "fixture", "words"].join("-");
const marker = (level: Level): string => `EFFORT-WIRE-codex-${level}-marker`;

test(PROVIDER_EFFORT_WIRE_TITLE, { skip: P_LAYER_SKIP }, async (t) => {
  recordEvidence(PROVIDER_EFFORT_WIRE_TITLE, "fail");
  const fixture = readWireFixture();
  const lock = parseLock(readFileSync(path.resolve(__dirname, "../../agent/codex/codex-package.lock"), "utf8"));
  assert.equal(fixture.captured_with.codex, lock.version, "the fixture was captured with the pinned Codex version");
  const resolved = resolveCodexBin();
  const scratch = path.resolve(__dirname, "../../.uzi/scratch");
  mkdirSync(scratch, { recursive: true });
  const parent = await fs.mkdtemp(path.join(scratch, "provider-effort-wire-"));
  t.after(() => fs.rm(parent, { recursive: true, force: true }));
  const priorLoopback = process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
  process.env.UZI_PROVIDER_ALLOW_LOOPBACK = "true";
  t.after(() => { if (priorLoopback === undefined) delete process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
    else process.env.UZI_PROVIDER_ALLOW_LOOPBACK = priorLoopback; });

  /** One production executor run at `level` against its own loopback Responses fake. */
  async function captureLevel(level: Level): Promise<CapturedRequest[]> {
    const dir = path.join(parent, level);
    const received: CapturedRequest[] = [];
    let accepted = 0;
    const server = createServer((request, response) => {
      const chunks: Buffer[] = [];
      request.on("error", () => {});
      request.on("data", (chunk: Buffer) => chunks.push(chunk));
      request.on("end", () => {
        received.push({ url: request.url ?? "", headers: request.headers, body: Buffer.concat(chunks).toString("utf8") });
        if (request.method !== "POST" || request.url !== "/v1/responses"
            || request.headers.authorization !== `Bearer ${CREDENTIAL}`) {
          response.writeHead(401, { connection: "close" }).end();
          return;
        }
        accepted += 1;
        const id = `effort-wire-${level}-${accepted}`;
        const item = accepted === 1
          ? { type: "custom_tool_call", call_id: "root-done", name: "exec", input: "text(await tools.signal_done({}));" }
          : { type: "message", role: "assistant", content: [{ type: "output_text", text: "effort wire capture complete" }] };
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
    try {
      const address = server.address();
      assert.ok(address && typeof address !== "string");
      const baseUrl = `http://127.0.0.1:${address.port}/v1`;
      const binding = createCodexProviderExecutionAuthority({ provider_id: "effort-wire", revision: 7, engine: "codex",
        protocol: "openai_responses", base_url: baseUrl, auth_style: "bearer", credential: CREDENTIAL,
        model_map: { default: { model: MODEL, context_window: 65536 } } });
      const vendorCalls: string[] = [];
      const forbidden = (name: string) => () => { vendorCalls.push(name); throw new Error(name); };
      const client = { releaseCodex: forbidden("release"), refreshCodex: forbidden("refresh"),
        codexAdmissionReporter: forbidden("admission-reporter"),
        checkCodexOperationAdmission: forbidden("operation-admission") };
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
        sessionStore: { adopt: async () => ({ files: 0 }), inspect: async () => "absent",
          remove: async () => {}, persist: async () => ({ files: 0, bytes: 0 }) },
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
        idleMs: 15000, wallMs: 30000, boundaryDeadlineMs: 5000, commandTmpdir: dir,
      };
      const executor = new CodexExecutor(nullLogger(), home, { binding, client: client as never,
        provider: { name: "openai", baseUrl: "https://unused.invalid/v1", envKey: "OPENAI_API_KEY", model: MODEL } }, deps);
      try {
        await executor.run({ runId: `effort-wire-${level}`, issueIid: 42, issueTitle: "Fake issue",
          issueDescription: "Complete the approved focused proof", worktreePath: workspace,
          branch: "agent/issue-42", planApproved: true,
          // The approved plan is the user prompt the app-server sends, so it carries the per-level marker.
          approvedPlan: `Signal completion ${marker(level)}`, agents: [],
          config: { default_effort: level }, emit: () => {} });
      } finally {
        for (const stream of streams) stream.destroy();
      }
      assert.equal(launches, 1);
      assert.ok(disposals >= 1);
      assert.equal(removals, 1);
      assert.deepEqual(vendorCalls, []);
    } finally {
      await new Promise<void>(resolve => server.close(() => resolve()));
    }
    return received;
  }

  for (const level of LEVELS) {
    const requests = await captureLevel(level);
    assert.deepEqual(requests.map(request => request.url), ["/v1/responses", "/v1/responses"],
      `${level}: the HTTP loopback gateway sees only the turn and its continuation`);
    const request = findControlRequest(requests, {
      pathname: "/v1/responses", authStyle: "bearer", key: CREDENTIAL, model: MODEL,
      marker: marker(level), promptField: "input",
    });
    const projection = projectRequest("openai_responses", request);
    t.diagnostic(`${level}: top-level keys ${JSON.stringify(bodyKeys(request))}`);
    assert.deepEqual(projection, fixture.protocols.openai_responses.levels[level],
      `${level}: the captured projection differs from the fixture; observed ${JSON.stringify(projection)}`);
  }
  recordEvidence(PROVIDER_EFFORT_WIRE_TITLE, "pass");
});
