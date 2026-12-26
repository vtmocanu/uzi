import { it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";
import { buildClaudeCrossCheckOptions } from "../src/claude-cross-check.js";
import { CODE_VERDICT_SCHEMA, PLAN_VERDICT_SCHEMA } from "../src/codex/cross-check.js";
import { EVAL_GRADE_SCHEMA } from "../src/eval-grade-contract.js";
import { buildIsolatedSdkOptions, checkIsolatedInit } from "../src/isolated-executor.js";
import { buildJobSdkOptions, laneJobSurface } from "../src/job-runner.js";
import { buildSdkEnv } from "../src/sdk-env.js";
import { nullLogger } from "./helpers.js";

const surface = { tools: ["Read", "Grep", "Glob"], mcpServers: [], plugins: [], skills: [] };
const common = { cwd: "/checkout", log: nullLogger(), secretPaths: ["/worker-secret"], gate: { passed: false } };

it("every isolated checker, research and lane-job builder disables the unexpected SDK builtins", () => {
  const options: SdkOptions[] = [
    ...["plan", "code"].map(stage => buildClaudeCrossCheckOptions({ ...common, homeDir: "/home", oauthToken: "fixture-token", brief: stage })),
    // The vendor plan check, code check and single-mode grade each build with their own schema.
    ...[PLAN_VERDICT_SCHEMA, CODE_VERDICT_SCHEMA, EVAL_GRADE_SCHEMA].map(outputSchema => buildClaudeCrossCheckOptions({
      ...common, homeDir: "/home", oauthToken: "fixture-token", brief: "structured", outputSchema,
      ...(outputSchema === EVAL_GRADE_SCHEMA ? { grading: true } : {}) })),
    buildIsolatedSdkOptions({ ...common, env: buildSdkEnv({ kind: "oauth", token: "fixture-token" }, "/home"), fetchServer: {} as never, maxTurns: 1 }),
    ...[[], ["product:approved"]].map(names => buildJobSdkOptions({ env: {}, systemPrompt: "job", workDir: "/checkout",
      log: common.log, secretPaths: common.secretPaths, resultServer: {} as never, toolNames: [],
      ...(names.length ? { productSkills: { pluginPath: "/approved-plugin", names } } : {}),
      lane: { surface: laneJobSurface(names), gate: { passed: false }, fetchServer: {} as never } })),
  ];
  assert.equal(options.length, 8, "checker x5, research, job without and with product skills");
  for (const o of options) {
    assert.deepEqual((o.settings as { enabledPlugins: Record<string, boolean> }).enabledPlugins, {
      "agents-md@builtin": false,
      "cc-plugin-plugin-authoring@builtin": false,
      "cc-plugin-verbs@builtin": false,
      "cc-plugin-flag-gate@builtin": false,
      "cc-plugin-flag@builtin": false,
      "cc-plugin-privacy@builtin": false,
    });
    assert.equal(o.settingsDelivery, "argv", "#5231: every isolated builder pins settings delivery to argv");
    assert.deepEqual(o.settingSources, []);
  }
});

// Real offline captures with the production checker options and dummy auth, aborted at init.
// These captures predate the structured-output request (built without outputSchema); the
// carrier-bearing init is covered by test/fixtures/claude-structured-output-0.3.319.json.
// Native CLI 2.1.287 (deployed SDK 0.3.287) and 2.1.290 (SDK 0.3.290), 2026-10-13.
// Only surface/version fields are retained. Each version was captured before and after disabling
// cc-plugin-plugin-authoring@builtin. The separate .probe.ts repeats the real CLI experiment.
for (const version of ["2.1.287", "2.1.290"]) {
  const fixtures = JSON.parse(fs.readFileSync(new URL(`./fixtures/claude-checker-init-${version}.json`, import.meta.url), "utf8")) as {
    before: Record<string, unknown>; after: Record<string, unknown>;
  };
  it(`the real CLI ${version} init passes only after builtin plugin suppression`, () => {
    assert.equal(checkIsolatedInit(fixtures.before, surface), "a plugin is loaded");
    assert.equal(checkIsolatedInit(fixtures.after, surface), undefined);
    assert.match(checkIsolatedInit({ ...fixtures.before, plugins: [] }, surface)!, /unexpected skills/);
  });
}

// Real offline capture with CLI 2.1.337 (SDK 0.3.337), 2026-12-15, via test/claude-checker-init.probe.ts:
// `before` is the checker init with the then-production options (cc-plugin-verbs@builtin not yet denied),
// `after` with it denied. Compatibility evidence only; the live-builder assertions above are the regression test.
// That probe no longer emits raw init lists (it reports only counts), so it cannot recapture these fixtures any more.
it("the recorded CLI 2.1.337 init frames: refused with the verbs builtin loaded, accepted without it", () => {
  const fixtures = JSON.parse(fs.readFileSync(new URL("./fixtures/claude-checker-init-2.1.337.json", import.meta.url), "utf8")) as {
    before: Record<string, unknown>; after: Record<string, unknown>;
  };
  assert.equal(fixtures.before.claude_code_version, "2.1.337");
  assert.deepEqual(fixtures.before.plugins, [{ name: "cc-plugin-verbs", path: "builtin", source: "cc-plugin-verbs@builtin" }]);
  assert.equal(checkIsolatedInit(fixtures.before, surface), "a plugin is loaded");
  assert.equal(checkIsolatedInit(fixtures.after, surface), undefined);
  // The verbs builtin brings no skill or agent of its own: without it the frame is the accepted surface.
  assert.equal(checkIsolatedInit({ ...fixtures.before, plugins: [] }, surface), undefined);
});

// Offline CLI 2.1.358 capture of the production checker, with and without the two new denials.
it("the recorded CLI 2.1.358 init accepts the checker setup after both flag builtins are disabled", () => {
  const fixtures = JSON.parse(fs.readFileSync(new URL("./fixtures/claude-checker-init-2.1.358.json", import.meta.url), "utf8")) as {
    before: { claude_code_version: string; plugins: Array<{ name: string; path: string; source: string }> };
    after: { claude_code_version: string; plugins: unknown[] };
  };
  assert.equal(fixtures.before.claude_code_version, "2.1.358");
  assert.equal(fixtures.after.claude_code_version, "2.1.358");
  assert.deepEqual(fixtures.before.plugins, [
    { name: "cc-plugin-flag-gate", path: "builtin", source: "cc-plugin-flag-gate@builtin" },
    { name: "cc-plugin-flag", path: "builtin", source: "cc-plugin-flag@builtin" },
  ]);
  assert.equal(checkIsolatedInit(fixtures.before, surface), "a plugin is loaded");
  for (const plugin of fixtures.before.plugins) {
    assert.equal(checkIsolatedInit({ ...fixtures.after, plugins: [plugin] }, surface), "a plugin is loaded");
  }
  assert.deepEqual(fixtures.after.plugins, []);
  assert.equal(checkIsolatedInit(fixtures.after, surface), undefined);
});
