// Outside the gate's *.test.ts glob: real SDK startup is a manual, bounded offline proof.
// node --import tsx test/claude-checker-init.probe.ts /absolute/native/claude <expected CLI version> <expected SDK version> [/absolute/sdk.mjs]
// Use the matching SDK/CLI pair to repeat this for deployed and newly pinned releases.
//
// For each checker schema variant (none, plan, code, grade) it runs three legs against checkerSurface():
// the unchanged production options must be accepted, and removing ONE isolated builtin denial at a time
// must be refused with exactly that builtin loaded, proving each denial is load-bearing.
// Only `{"probe":"ok",...}` as the last line is a pass. The probe root is retained, not removed: the CLI is
// spawned detached, so its exit cannot be confirmed here; delete the printed root yourself once it is idle.
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { buildClaudeCrossCheckOptions, checkerSurface } from "../src/claude-cross-check.js";
import { CODE_VERDICT_SCHEMA, PLAN_VERDICT_SCHEMA } from "../src/codex/cross-check.js";
import { EVAL_GRADE_SCHEMA } from "../src/eval-grade-contract.js";
import { checkIsolatedInit } from "../src/isolated-executor.js";
import { promptStream } from "../src/sdk-messages.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { nullLogger } from "./helpers.js";

const [cli, wantCli, wantSdk, sdkPath] = process.argv.slice(2);
if (!cli || !path.isAbsolute(cli)) throw new Error("an explicit absolute native CLI path is required");
if (!wantCli || !wantSdk) throw new Error("the expected CLI and SDK versions are required");
// The resolved SDK package, read from the installed node_modules (as the M0 integration test does).
const sdkPkg = JSON.parse(await fs.readFile(path.join(import.meta.dirname, "..", "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json"), "utf8")) as { version: string };
console.log(JSON.stringify({ sdkPackageVersion: sdkPkg.version }));
assert.equal(sdkPkg.version, wantSdk, "installed SDK package version");
const sdk = await import(sdkPath ? pathToFileURL(sdkPath).href : "@anthropic-ai/claude-agent-sdk") as { query: SdkQueryFn };

const root = await fs.mkdtemp(path.join(os.tmpdir(), "claude-init-probe-"));
console.log(JSON.stringify({ probeRoot: root }));
const scratchTmp = path.resolve(os.tmpdir());
const DENIALS = ["cc-plugin-plugin-authoring@builtin", "cc-plugin-verbs@builtin"] as const;
const SCHEMAS: Array<[string, Record<string, unknown> | undefined]> =
  [["none", undefined], ["plan", PLAN_VERDICT_SCHEMA], ["code", CODE_VERDICT_SCHEMA], ["grade", EVAL_GRADE_SCHEMA]];
let legs = 0;
for (const [schemaName, outputSchema] of SCHEMAS) {
  for (const removed of [undefined, ...DENIALS]) {
    const home = path.join(root, `${schemaName}-${removed ?? "production"}`);
    await fs.mkdir(home);
    const abort = new AbortController();
    const options = buildClaudeCrossCheckOptions({ cwd: root, homeDir: home, oauthToken: "dummy-offline-credential",
      log: nullLogger(), secretPaths: [path.join(root, "worker-secret")], gate: { passed: false }, brief: "Return JSON findings.",
      maxTurns: 1, ...(outputSchema ? { outputSchema } : {}), ...(schemaName === "grade" ? { grading: true } : {}) });
    // Copy the settings map before mutating it: the production builder shares the fixed map.
    const enabledPlugins = { ...(options.settings as { enabledPlugins: Record<string, boolean> }).enabledPlugins };
    for (const d of DENIALS) assert.equal(enabledPlugins[d], false, `production options deny ${d}`);
    if (removed) delete enabledPlugins[removed];
    options.settings = { ...(options.settings as Record<string, unknown>), enabledPlugins };
    options.pathToClaudeCodeExecutable = cli;
    options.abortController = abort;
    options.env = { ...options.env, HTTPS_PROXY: "http://127.0.0.1:9", HTTP_PROXY: "http://127.0.0.1:9" };
    // The child's effective TMPDIR is whatever the builder handed it (UZI_RUNNER_TMPDIR wins when set).
    const childTmp = options.env.TMPDIR;
    assert.ok(childTmp && !path.relative(scratchTmp, path.resolve(childTmp)).startsWith(".."),
      `child TMPDIR ${String(childTmp)} is not under ${scratchTmp}`);
    const surface = checkerSurface(outputSchema !== undefined);
    const timer = setTimeout(() => abort.abort(), 45000);
    let observed = false;
    try {
      for await (const msg of sdk.query({ prompt: promptStream('Return {"findings":[]}'), options })) {
        const frame = msg as Record<string, unknown>;
        if (frame.type !== "system" || frame.subtype !== "init") continue;
        observed = true;
        const refusal = checkIsolatedInit(msg, surface);
        console.log(JSON.stringify({ schema: schemaName, removed: removed ?? null, version: frame.claude_code_version,
          accepted: refusal === undefined, tools: frame.tools, agents: frame.agents, skills: frame.skills,
          plugins: frame.plugins, mcp_servers: frame.mcp_servers }));
        assert.equal(frame.claude_code_version, wantCli, "reported CLI version");
        if (!removed) assert.equal(refusal, undefined);
        else {
          assert.equal(refusal, "a plugin is loaded");
          const plugins = frame.plugins as Array<{ source?: string }>;
          assert.equal(plugins.length, 1, "exactly the removed builtin is loaded");
          assert.equal(plugins[0]!.source, removed);
        }
        abort.abort();
        break;
      }
      assert.ok(observed, "SDK did not emit init within the bounded probe");
    } finally { clearTimeout(timer); abort.abort(); }
    legs++;
  }
}
assert.equal(legs, 12);
console.log(JSON.stringify({ probe: "ok", legs, version: wantCli, sdkPackageVersion: sdkPkg.version }));
