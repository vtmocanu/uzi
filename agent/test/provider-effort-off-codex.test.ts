import { describe, it } from "node:test";
import assert from "node:assert/strict";
import os from "node:os";
import path from "node:path";

import { nullLogger } from "./helpers.js";
import { WorkerClient } from "../src/client.js";
import { StubExecutor } from "../src/executor.js";
import { CodexExecutor, FailClosedExecutor, type CodexAdviceHarnessBuildParams, type CodexAdviceHarnessFactory } from "../src/codex/codex-executor.js";
import { CodexSelectionError, createCodexProviderExecutionAuthority, selectCodexExecutionAuthority } from "../src/codex/select.js";
import { buildRunExecutor, type BuildRunExecutorDeps } from "../src/main.js";
import { codexBuiltinEffortSlug } from "../src/codex/builtin-effort-slugs.js";
import {
  codexEffortOffUnenforceableSlug, codexModelEffortEntry, codexSlotEffortEntry, PROVIDER_EFFORT_OFF_UNENFORCEABLE, providerEntryEffortDecision,
} from "../src/provider-binding.js";
import { ReviewRunner } from "../src/review-runner.js";
import { failOriginForReason } from "../src/runner.js";
import type { GitCache } from "../src/git.js";
import type { ClaimCodexProviderBinding, ClaimProviderBinding, ClaimResponse, StateRequest } from "../src/protocol.js";

// Issue #5115 (M2, owner decision O1): a Codex provider binding with an effort-off entry on a gateway model name
// the pinned runtime resolves to a built-in model is refused at claim admission (the factory that builds the
// run's executor, and every other consumer of the minted authority), before any send, because that runtime
// injects its own default effort for such a name even when the worker sends none.

// Assembled at runtime from plain words: no provider-token-shaped literal in source.
const KEY = ["gw", "effort", "off", "fixture", "words"].join("-");
const BUILTIN = "gpt-5.5";
const NAMESPACED = "corp/gpt-6-astra";
const PERMITTED = "corp-reasoner";

function codexBinding(map: ClaimCodexProviderBinding["model_map"]): ClaimCodexProviderBinding {
  return { provider_id: "effort-off", revision: 1, engine: "codex", protocol: "openai_responses",
    base_url: "https://gateway.example.test/v1", auth_style: "bearer", credential: KEY, model_map: map };
}

describe("the Codex effort rule helpers", () => {
  it("the Codex effort rule suppresses an off entry whatever was requested, and leaves every other request alone unless it is uzi's built-in default", () => {
    const off = { model: "gw", effort: "off" as const };
    assert.equal(providerEntryEffortDecision(off, "high", false).effort, undefined);
    assert.equal(providerEntryEffortDecision(off, "high", true).effort, undefined);
    assert.equal(providerEntryEffortDecision(off, undefined, false).effort, undefined);
    assert.equal(providerEntryEffortDecision({ model: "gw", effort: "low" }, "high", false).effort, "high", "an explicit request beats a mapped level");
    assert.equal(providerEntryEffortDecision({ model: "gw", effort: "low" }, "high", true).effort, "low", "a mapped level replaces the built-in default");
    assert.equal(providerEntryEffortDecision({ model: "gw" }, "high", true).effort, "high");
    assert.equal(providerEntryEffortDecision(undefined, "high", true).effort, "high");
  });

  it("codexSlotEffortEntry reads the slot, and one off slot naming the same gateway model makes every slot of it read as off", () => {
    const map = { default: { model: "gw-a", effort: "off" as const }, "gpt-6-sol": { model: "gw-a", effort: "high" as const }, "gpt-6-luna": { model: "gw-b", effort: "low" as const } };
    assert.deepEqual(codexSlotEffortEntry(map, "gpt-6-sol"), { model: "gw-a", effort: "off" });
    assert.deepEqual(codexSlotEffortEntry(map, "gpt-6-luna"), { model: "gw-b", effort: "low" });
    assert.equal(codexSlotEffortEntry(map, "gpt-6-astra"), undefined);
    assert.deepEqual(codexModelEffortEntry(map, "gw-a"), { model: "gw-a", effort: "off" });
    assert.deepEqual(codexModelEffortEntry(map, "gw-b"), { model: "gw-b", effort: "low" });
    assert.equal(codexModelEffortEntry(map, "gw-c"), undefined);
  });

  it("codexEffortOffUnenforceableSlug names the matched slug for an off entry on a built-in name, in any slot", () => {
    assert.equal(codexEffortOffUnenforceableSlug({ default: { model: PERMITTED }, "gpt-6-sol": { model: BUILTIN, effort: "off" } }), BUILTIN);
    assert.equal(codexEffortOffUnenforceableSlug({ default: { model: NAMESPACED, effort: "off" } }), "gpt-6-astra");
    assert.equal(codexEffortOffUnenforceableSlug({ default: { model: PERMITTED, effort: "off" } }), undefined);
    // A level on a built-in name is fine: the worker sends it, so the runtime injects nothing of its own.
    assert.equal(codexEffortOffUnenforceableSlug({ default: { model: BUILTIN, effort: "high" } }), undefined);
    assert.equal(codexEffortOffUnenforceableSlug({ default: { model: BUILTIN } }), undefined);
    assert.equal(codexBuiltinEffortSlug(BUILTIN), BUILTIN);
  });
});

describe("claim admission refuses an unenforceable effort off (owner decision O1)", () => {
  const off = (model: string): ClaimCodexProviderBinding => codexBinding({ default: { model: PERMITTED }, "gpt-6-sol": { model, effort: "off" } });

  for (const model of [BUILTIN, NAMESPACED]) {
    it(`minting the authority for an off entry on ${model} throws the typed refusal naming the slug`, () => {
      assert.throws(() => createCodexProviderExecutionAuthority(off(model)), (error: unknown) =>
        error instanceof CodexSelectionError && error.reason === "provider_effort_off_unenforceable"
        && error.message.startsWith(`${PROVIDER_EFFORT_OFF_UNENFORCEABLE}: `)
        && error.message.includes(`"${codexBuiltinEffortSlug(model)}"`) && !error.message.includes(KEY));
      assert.throws(() => selectCodexExecutionAuthority({ provider: off(model) }), CodexSelectionError);
    });
  }

  it("a permitted name, a level on a built-in name and an absent effort are admitted", () => {
    for (const map of [
      codexBinding({ default: { model: PERMITTED, effort: "off" } }),
      codexBinding({ default: { model: BUILTIN, effort: "high" } }),
      codexBinding({ default: { model: BUILTIN } }),
    ]) assert.equal(createCodexProviderExecutionAuthority(map).authMode, "provider");
  });

  const SDK_HOME_ROOT = path.join(os.tmpdir(), "uzi-provider-effort-off-admission");
  function deps(executorKind: "sdk" | "stub", seen: { advice: CodexAdviceHarnessBuildParams[]; client: string[] }): BuildRunExecutorDeps {
    const factory: CodexAdviceHarnessFactory = async params => { seen.advice.push(params); throw new Error("no advice pass runs for a refused claim"); };
    const client = new Proxy(new WorkerClient("http://127.0.0.1:1", "fixture-worker-join-token", "0.1.0-test", nullLogger(), { httpTimeoutMs: 1_000 }),
      { get: (target, prop, receiver) => { seen.client.push(String(prop)); return Reflect.get(target, prop, receiver); } });
    return { log: nullLogger(), client, sdkHomeRoot: SDK_HOME_ROOT, executorKind, stubPlanGate: false, workerTokenFile: undefined,
      dockerWiring: {}, codexCommandSandbox: "required", codexSandboxDegraded: false, codexAdviceHarnessFactory: factory };
  }

  it("the refusal is a pre-start credential_unavailable failure, so the judge skips it (nothing ran)", () => {
    const reason = new CodexSelectionError("provider_effort_off_unenforceable", BUILTIN).message;
    assert.equal(failOriginForReason(reason), "credential_unavailable");
    assert.equal(failOriginForReason(`${PROVIDER_EFFORT_OFF_UNENFORCEABLE} but not the prefix`), undefined);
    assert.equal(failOriginForReason("some agent failure"), undefined);
  });

  it("a task review claim reports the typed refusal itself, before any admission, clone or model work", async () => {
    let calls = 0;
    const forbidden = () => { calls++; throw new Error("unexpected work"); };
    const states: StateRequest[] = [];
    const client = {
      reportState: async (_id: string, body: StateRequest) => { states.push(body); },
      postTaskReview: forbidden, retainCodexOperationFlight: forbidden, checkCodexOperationAdmission: forbidden, hasFeature: forbidden,
    } as unknown as WorkerClient;
    const claim = { run_id: "review-effort-off", claim_generation: 3, review_target_run_id: "target", branch: "branch",
      secrets: { forge_pat: "fixture-pat", provider: off(BUILTIN) } } as unknown as ClaimResponse;
    const runner = new ReviewRunner(client, { ensureClone: forbidden } as unknown as GitCache, nullLogger(), {
      queryFn: forbidden, codexAdviceHarnessFactory: forbidden, preFetchCheck: forbidden,
    });
    await assert.doesNotReject(runner.execute(claim));
    assert.equal(calls, 0);
    assert.equal(states.length, 1);
    assert.equal(states[0]!.status, "failed");
    assert.equal(states[0]!.claim_generation, 3);
    const reported = states[0]!.failure_reason ?? "";
    assert.ok(reported.startsWith(`${PROVIDER_EFFORT_OFF_UNENFORCEABLE}: `) && reported.includes(`"${BUILTIN}"`) && !reported.includes(KEY), reported);
  });

  for (const executorKind of ["sdk", "stub"] as const) {
    it(`${executorKind}: the executor factory returns a fail-closed executor, nothing is launched, and the run fails with the typed reason`, async () => {
      const seen = { advice: [] as CodexAdviceHarnessBuildParams[], client: [] as string[] };
      const result = buildRunExecutor("refused-run", undefined, deps(executorKind, seen), { provider: off(BUILTIN) as ClaimProviderBinding });
      assert.ok(result.executor instanceof FailClosedExecutor);
      assert.ok(!(result.executor instanceof CodexExecutor) && !(result.executor instanceof StubExecutor));
      assert.equal(result.homeDir, undefined, "no per-run home was built");
      await assert.rejects(result.executor.run({} as never), (error: unknown) => error instanceof Error
        && error.message.startsWith(`${PROVIDER_EFFORT_OFF_UNENFORCEABLE}: `) && error.message.includes(`"${BUILTIN}"`) && !error.message.includes(KEY));
      assert.deepEqual(seen.advice, [], "no advice pass was built");
      assert.deepEqual(seen.client.filter(name => /codex|release|refresh|admission/i.test(name)), [], "no credential, admission or Codex client call");
    });

    it(`${executorKind}: the same binding with a permitted gateway name builds the real executor`, () => {
      const seen = { advice: [] as CodexAdviceHarnessBuildParams[], client: [] as string[] };
      const result = buildRunExecutor("admitted-run", undefined, deps(executorKind, seen),
        { provider: codexBinding({ default: { model: PERMITTED, effort: "off" } }) as ClaimProviderBinding });
      assert.ok(result.executor instanceof (executorKind === "stub" ? StubExecutor : CodexExecutor));
    });
  }
});
