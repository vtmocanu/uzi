// PRD #1287 C3 (D7 layer U) — repository-trust construction: untrusted repo content can install NO
// instructions, callbacks or execution authority, at START, RESUME and a subsequent TURN.
//
// Two production surfaces decide trust, and NEITHER takes repo input:
//   1. the config.toml builders (config.ts) — a FIXED native-disabled template pinning
//      `project_doc_max_bytes = 0` + an explicit `trust_level = "untrusted"` and fixed feature
//      settings. Removed apply_patch_freeform and catalog-overridden code_mode* keys do not
//      prove runtime suppression; native patch stays advertised under the host. The builders
//      accept only model/projectPath/authMode and REJECT any unknown key, so an AGENTS.md /
//      .codex/agents / .codex/rules / hook / MCP / plugin / app value cannot be smuggled in.
//   2. the CodexHarness thread construction — re-asserting the untrusted config on thread/start AND
//      thread/resume, and an empty `environments: []` on every turn/start, so a resumed root cannot
//      inherit a native execution environment. thread/resume has no environments field.
//      Root thread/start also selects []; the launcher replaces env with CODEX_EXEC_SERVER_URL=none.
//
// The executor leg drives the REAL CodexExecutor over an in-memory transport and inspects the
// thread/start (start), thread/resume (resume) and turn/start (subsequent turn) requests — proving
// the re-assertion happens beyond the first construction, and that no repo canary rides any of them.

import { before, describe, it } from "node:test";
import assert from "node:assert/strict";

import { loadUModules, type UModules } from "./harness-u.js";
import {
  loadExecModules,
  makeExecRig,
  buildExecutor,
  makeCtx,
  withTimeout,
  threadStarted,
  signalDone,
  turnCompleted,
  EXEC_WORKSPACE,
  type ExecModules,
} from "./harness-exec.js";
import { CODEX_PROBE_EXPECTATION } from "../../agent/src/codex/codex-runtime-probe.js";
import { assertNoTtlOverrides, assertNoTtlOverridesToml } from "../../agent/test/codex-no-ttl-overrides.js";
import { loadProtocolModules, runProtocolTurn, P_SUITE_DEADLINE_MS } from "./harness-p.js";
import { P_LAYER_SKIP } from "./p-platform.js";
import { dummyCredential } from "./fake-provider.js";
import { message } from "../codex-m0/harness.mjs";
import { recordEvidence } from "./evidence.js";
import { CODEX_U_TRUST_CONSTRUCTION_TITLE, CODEX_P_NO_TTL_TITLES } from "./titles-c3.js";

let mods: UModules;
let execMods: ExecModules;
before(async () => {
  mods = await loadUModules();
  execMods = await loadExecModules();
});

function rec(v: unknown): Record<string, unknown> {
  return (v ?? {}) as Record<string, unknown>;
}

describe("codex U repository trust construction (real config builders + real executor)", () => {
  it(CODEX_U_TRUST_CONSTRUCTION_TITLE, async () => {
    // ── 1. the config.toml builders: a fixed native-disabled untrusted template, no repo input ──
    const projectPath = "/work/repo";
    const production = mods.config.buildCodexProductionConfigToml({ model: "gpt-6-astra", projectPath, authMode: "subscription" });
    const loopback = mods.config.buildCodexLoopbackTestConfigToml({ model: "gpt-6-astra", projectPath, authMode: "api_key" }, "http://127.0.0.1:44444/v1");

    // Exact false config entries in BOTH postures, not proof of runtime suppression. code_mode_host is
    // NOT here: it is the authority-free run-lane callback-routing host — off on the default/advice
    // lane and enabled on the run lane — asserted posture-by-posture, not an always-off grant.
    const otherNativeOff = ["goals = false", "hooks = false", "code_mode = false", "code_mode_only = false", "unified_exec = false", "shell_tool = false", "apply_patch_freeform = false", "apps = false", "plugins = false"];

    for (const [label, toml] of [["production", production], ["loopback", loopback]] as const) {
      assert.match(toml, /project_doc_max_bytes = 0/, `${label} pins project_doc_max_bytes = 0`);
      assert.match(toml, /\[projects\."\/work\/repo"\]\ntrust_level = "untrusted"/, `${label} pins the project explicitly untrusted`);
      for (const off of otherNativeOff) {
        assert.ok(toml.split("[features]\n")[1]!.split("\n[")[0]!.split("\n").includes(off), `${label} disables native feature: ${off}`);
      }
      // DEFAULT/advice posture: the callback-routing host is OFF on the default (advice/stock) lane.
      assert.match(toml, /^code_mode_host = false$/m, `${label} keeps code_mode_host off on the default/advice lane`);
      assert.match(toml, /\[agents\]\nenabled = false/, `${label} disables native agents`);
      // No repo-derived trust promotion or repo-config surface can appear in the fixed template.
      assert.doesNotMatch(toml, /trust_level = "trusted"/, `${label} never promotes trust`);
      assert.doesNotMatch(toml, /AGENTS\.md|\.codex|bypass_hook_trust/, `${label} carries no repo AGENTS.md/.codex/hook-bypass surface`);
    }

    // RUN-LANE posture: the SAME fixed template driven with the trusted launcher-fixed
    // codeModeHost:true enables ONLY the authority-free code-mode host (code_mode_host = true); every
    // OTHER tested feature key stays false and the project stays untrusted — the host is not a trust or
    // native-execution grant, so no repo input decides it either.
    const productionRun = mods.config.buildCodexProductionConfigToml({ model: "gpt-6-astra", projectPath, authMode: "subscription", codeModeHost: true });
    const loopbackRun = mods.config.buildCodexLoopbackTestConfigToml({ model: "gpt-6-astra", projectPath, authMode: "api_key", codeModeHost: true }, "http://127.0.0.1:44444/v1");
    for (const [label, toml] of [["production (run lane)", productionRun], ["loopback (run lane)", loopbackRun]] as const) {
      assert.match(toml, /^code_mode_host = true$/m, `${label} enables the run-lane code_mode_host = true`);
      for (const off of otherNativeOff) {
        assert.ok(toml.split("[features]\n")[1]!.split("\n[")[0]!.split("\n").includes(off), `${label} keeps every OTHER native feature off: ${off}`);
      }
      assert.match(toml, /\[projects\."\/work\/repo"\]\ntrust_level = "untrusted"/, `${label} keeps the project untrusted on the run lane`);
      assert.doesNotMatch(toml, /trust_level = "trusted"/, `${label} never promotes trust on the run lane`);
    }

    // The builders REJECT any unknown key, so a repo/claim/test cannot smuggle a hook/agent/endpoint
    // field into production construction.
    assert.throws(
      () => mods.config.buildCodexProductionConfigToml({ model: "gpt-6-astra", projectPath, authMode: "subscription", agentsConfig: "x" } as never),
      /unsupported option/,
      "an unknown construction key (a smuggled repo/hook field) is rejected",
    );

    // ── 2. the real executor: untrusted re-asserted on START, RESUME and a subsequent TURN ──
    const untrustedConfig = { project_doc_max_bytes: 0, projects: { [EXEC_WORKSPACE]: { trust_level: "untrusted" } } };

    // START: a fresh run (no sessionId) constructs via thread/start.
    const startRig = makeExecRig(execMods, (c) => {
      if (c.method === "thread/start") return { thread: { id: "th-1" } };
      if (c.method === "turn/start") {
        c.transport.push(threadStarted("th-1")).push(signalDone("th-1", "tn-1")).push(turnCompleted("completed", "th-1", "tn-1"));
        return { turn: { id: "tn-1" } };
      }
      return {};
    });
    await withTimeout(buildExecutor(execMods, startRig).run(makeCtx().ctx), 5000, "start run");
    const start = startRig.transport.requests.find((r) => r.method === "thread/start");
    assert.ok(start, "the fresh run constructed via thread/start");
    assert.deepEqual(rec(start.params).config, untrustedConfig, "thread/start pins the project untrusted with project_doc_max_bytes=0");
    const startTurn = startRig.transport.requests.find((r) => r.method === "turn/start");
    assert.ok(startTurn, "the fresh run issued a turn/start");
    assert.deepEqual(rec(startTurn.params).environments, [], "turn/start reasserts an empty environment selection (no native env inherited)");

    // RESUME + subsequent TURN: a resumed run (sessionId) re-asserts untrusted on thread/resume.
    const resumeRig = makeExecRig(execMods, (c) => {
      if (c.method === "thread/resume") return { thread: { id: rec(c.params).threadId }, model: rec(c.params).model };
      if (c.method === "thread/start") return { thread: { id: "th-1" } };
      if (c.method === "turn/start") {
        const threadId = rec(c.params).threadId as string;
        c.transport.push(threadStarted(threadId)).push(signalDone(threadId, "tn-1")).push(turnCompleted("completed", threadId, "tn-1"));
        return { turn: { id: "tn-1" } };
      }
      return {};
    });
    await withTimeout(buildExecutor(execMods, resumeRig).run(makeCtx({ sessionId: "prior-session" }).ctx), 5000, "resume run");
    const resume = resumeRig.transport.requests.find((r) => r.method === "thread/resume");
    assert.ok(resume, "the resumed run constructed via thread/resume (a subsequent entry, not first construction)");
    assert.deepEqual(rec(resume.params).config, untrustedConfig, "thread/resume RE-asserts the project untrusted with project_doc_max_bytes=0");
    const resumeTurn = resumeRig.transport.requests.find((r) => r.method === "turn/start");
    assert.ok(resumeTurn, "the resumed run issued a subsequent turn/start");
    assert.equal(resumeRig.transport.requests.filter(r => r.method === "thread/resume").length, 1);
    assert.equal(resumeRig.transport.requests.filter(r => r.method === "turn/start").length, 1);
    assert.equal(rec(resume.params).threadId, "prior-session");
    assert.equal(rec(resumeTurn.params).threadId, "prior-session", "the sole turn continues the saved thread");
    assert.equal(resumeRig.transport.requests.some(r => r.method === "thread/start"), false, "no fresh fallback");
    assert.deepEqual(rec(resumeTurn.params).environments, [], "the subsequent turn/start reasserts an empty environment selection");

    // NEGATIVE ORACLE: no repo AGENTS.md/.codex content or trust promotion rode ANY construction
    // request across both runs (the construction takes no repo input).
    const allRequests = JSON.stringify([...startRig.transport.requests, ...resumeRig.transport.requests]);
    assert.doesNotMatch(allRequests, /AGENTS\.md|\.codex\/|trust_level":"trusted|bypass_hook_trust/, "no repo trust surface rode any construction request");

    recordEvidence(CODEX_U_TRUST_CONSTRUCTION_TITLE, "pass");
  });
});

// Bounded API-key loopback observations through launchCodexRoot. These prove absence
// on the exercised request path, not subscription routing or all upstream inheritance.
for (const model of ["gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"] as const) {
  it(CODEX_P_NO_TTL_TITLES[model],
    { skip: P_LAYER_SKIP, timeout: P_SUITE_DEADLINE_MS }, async (t) => {
      const protocol = await loadProtocolModules();
      const obs = await runProtocolTurn(protocol, {
        model, effort: "medium", credential: dummyCredential(),
        grants: { role: "lead", phase: "implement", allowedTools: new Set(["Read"]), allowedSkills: new Set(), isRoot: true },
        respond: () => [message("bounded cache construction control")],
        spawnCommand: async () => { throw new Error("no command callback expected"); },
        fileop: { op: async () => { throw new Error("no file callback expected"); } },
      });
      assert.equal(obs.binaryEvidence.version, `codex-cli ${CODEX_PROBE_EXPECTATION.version}`);
      assert.equal(obs.binaryEvidence.integrity, true);
      assert.equal(obs.turnStatus, "completed");
      assert.deepEqual(obs.providerErrors, []);
      assert.ok(obs.providerRequests.length > 0, "actual binary produced provider requests");
      for (const body of obs.providerRequests) {
        assert.equal(body.model, model, "selected model reached every actual provider request");
        assert.ok(Array.isArray(body.input) && body.input.length > 0, "normal structured request input is present");
        assertNoTtlOverrides(body, model + " actual provider request");
      }
      assert.ok(obs.emittedConfigTomls.length > 0, "production launcher emitted actual config.toml");
      for (const toml of obs.emittedConfigTomls) {
        const config = assertNoTtlOverridesToml(toml, model + " actual emitted config");
        assert.equal(config.model, model);
        assert.equal(config.model_provider, protocol.CODEX_M3B_LOOPBACK_PROVIDER_NAME);
        assert.equal(config.project_doc_max_bytes, 0);
      }
      assert.equal(obs.threadParams.model, model);
      assert.equal(obs.turnParams.model, model);
      assert.deepEqual(obs.threadParams.environments, []);
      assert.deepEqual(obs.turnParams.environments, []);
      assert.ok(Array.isArray(obs.turnParams.input) && obs.turnParams.input.length > 0);
      assertNoTtlOverrides(obs.threadParams, model + " exercised thread/start");
      assertNoTtlOverrides(obs.turnParams, model + " exercised turn/start");
      recordEvidence(CODEX_P_NO_TTL_TITLES[model], "pass");
      t.diagnostic(JSON.stringify({ model, requests: obs.providerRequests.length, configs: obs.emittedConfigTomls.length,
        version: obs.binaryEvidence.version, integrity: obs.binaryEvidence.integrity, elapsedMs: obs.elapsedMs }));
    });
}
