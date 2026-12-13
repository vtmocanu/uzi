import { it } from "node:test";
import assert from "node:assert/strict";
import type { Config } from "../src/config.js";
import type { RunRunner } from "../src/runner.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { ReviewRunner } from "../src/review-runner.js";
import { CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_CAPABILITY, CODEX_PROVIDER_CHECKER_CAPABILITY, CODEX_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_OPERATOR_CAPABILITY, PROVIDER_MODEL_EFFORT_CAPABILITY } from "../src/provider-binding.js";

// PRD #4320 / #4505: the pinned Claude CLI follows gateway redirects (see the PRD Decision Log), and
// that risk was accepted on 2026-11-19 (ADR-4320), so the worker advertises claude_provider_v1 on
// registration and the api may hand it provider-bound runs. The relay (#4496) is the future mitigation.
async function registeredCaps(
  advertise: boolean,
  crossCheck: { slots: number; runner: boolean } = { slots: 0, runner: false },
  lane: { fetcherUrl?: string; fetcherCaFile?: string; uidSplit?: boolean } = {},
  evalWiring: { executor?: "sdk" | "stub"; grade?: boolean } = {},
): Promise<string[]> {
  const { Worker } = await import("../src/worker.js");
  const { WorkerClient } = await import("../src/client.js");
  const { ActiveRunRegistry } = await import("../src/active-run-registry.js");
  const { nullLogger } = await import("./helpers.js");
  const requests: { path: string; body: Record<string, unknown> }[] = [];
  const client = new WorkerClient("http://example.test", "join-fixture", "prov", nullLogger(), {
    fetch: async (input, init) => {
      const path = String(input);
      requests.push({ path, body: JSON.parse(String(init?.body)) });
      return new Response(JSON.stringify({ worker_id: "worker", register_nonce: Buffer.alloc(32, 3).toString("base64url") }));
    },
  });
  const worker = new Worker({
    workerName: "prov", workerTemplate: "base", maxConcurrentRuns: 1, crossCheckSlots: crossCheck.slots,
    heartbeatIntervalMs: 15_000, pollIntervalMs: 1000, dataDir: ".",
    codexHarness: { advertise },
    executor: evalWiring.executor,
    ...(lane.fetcherUrl !== undefined ? { fetcherUrl: lane.fetcherUrl } : {}),
    ...(lane.fetcherCaFile !== undefined ? { fetcherCaFile: lane.fetcherCaFile } : {}),
  } as Config, client, {} as RunRunner, {} as ChatRunner, {} as JudgeRunner, {} as ReviewRunner,
  nullLogger(), () => ({ ok: true, missing: [] }), undefined, undefined, new ActiveRunRegistry(),
  undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
  crossCheck.runner ? { execute: async () => {} } : undefined,
  undefined, undefined, undefined, undefined, undefined, undefined,
  evalWiring.grade ? async () => {} : undefined);
  // The uid-split detector reads the process env at registration. A case that names it pins it for the call
  // (restored after); one that does not leaves the ambient value, as before.
  const savedSplit = process.env.UZI_UID_SPLIT;
  if (lane.uidSplit === true) process.env.UZI_UID_SPLIT = "1";
  else if (lane.uidSplit === false) delete process.env.UZI_UID_SPLIT;
  try {
    await (worker as unknown as { registerWithRetry(s: AbortSignal): Promise<void> }).registerWithRetry(new AbortController().signal);
  } finally {
    if (savedSplit === undefined) delete process.env.UZI_UID_SPLIT; else process.env.UZI_UID_SPLIT = savedSplit;
  }
  const reg = requests.find(r => r.path.endsWith("/register"));
  assert.ok(reg, "the worker registered");
  const caps = reg.body.protocol_capabilities as string[];
  assert.ok(Array.isArray(caps) && caps.length > 0, "the registration carries a protocol capability list");
  return caps;
}

it("the worker advertises claude_provider_v1 on registration", async () => {
  const caps = await registeredCaps(false);
  assert.equal(caps.includes(CLAUDE_PROVIDER_CAPABILITY), true);
  assert.equal(caps.includes("claude_provider_v1"), true);
});

// PRD #4322 M1a: the Claude provider judge path ships in this image; the api places a provider judge
// only on a worker advertising claude_provider_judge_v1, with or without the Codex harness.
it("the worker advertises claude_provider_judge_v1 on registration", async () => {
  for (const advertise of [false, true]) {
    const caps = await registeredCaps(advertise);
    assert.equal(caps.includes(CLAUDE_PROVIDER_JUDGE_CAPABILITY), true);
    assert.equal(caps.includes("claude_provider_judge_v1"), true);
  }
});

// Issue #5115: this image resolves a provider claim's per-model effort; the api offers a provider-bound run whose
// pinned revision has any `effort` key only to a worker advertising provider_model_effort_v1. Advertised
// unconditionally: with or without the Codex harness, with or without a cross-check slot.
it("the worker advertises provider_model_effort_v1 on registration", async () => {
  assert.equal(PROVIDER_MODEL_EFFORT_CAPABILITY, "provider_model_effort_v1");
  for (const advertise of [false, true]) {
    for (const slots of [0, 1]) {
      const caps = await registeredCaps(advertise, { slots, runner: slots > 0 });
      assert.equal(caps.includes("provider_model_effort_v1"), true, `advertise=${advertise} slots=${slots}`);
    }
  }
});

// PRD #4322 M1b: the Claude provider job path ships in this image; the api places a provider job only
// on a worker advertising claude_provider_job_v1, with or without the Codex harness.
it("the worker advertises claude_provider_job_v1 on registration", async () => {
  for (const advertise of [false, true]) {
    const caps = await registeredCaps(advertise);
    assert.equal(caps.includes(CLAUDE_PROVIDER_JOB_CAPABILITY), true);
    assert.equal(caps.includes("claude_provider_job_v1"), true);
  }
});

// PRD #4322 M3: claude_provider_isolated_v1 says this image's JobRunner lane mode runs a Claude provider job (the
// operator-listed model channel). It is advertised under exactly the isolated-lane gate (fetcher URL and CA both
// configured, no uid split), beside isolated_fetch_v1 and isolated_job_v1, and never on an ordinary or uid-split worker.
it("claude_provider_isolated_v1 is advertised exactly when isolated_fetch_v1 and isolated_job_v1 are", async () => {
  const laneCaps = { fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: "/run/ca.pem" };
  for (const advertise of [false, true]) {
    const caps = await registeredCaps(advertise, undefined, { ...laneCaps, uidSplit: false });
    for (const c of ["isolated_fetch_v1", "isolated_job_v1", "claude_provider_isolated_v1", CLAUDE_PROVIDER_ISOLATED_CAPABILITY]) {
      assert.equal(caps.includes(c), true, `${c} on a lane worker, harness advertise=${advertise}`);
    }
    assert.equal(caps.includes(CLAUDE_PROVIDER_JOB_CAPABILITY), true, "it rides with the ordinary provider job capability, which it never replaces");
  }
});

it("claude_provider_isolated_v1 is never advertised on an ordinary worker or under the uid split", async () => {
  for (const [label, lane] of [
    ["an ordinary worker (no fetcher config)", { uidSplit: false }],
    ["a worker with only the fetcher URL", { fetcherUrl: "https://uzi-fetcher.test:8443", uidSplit: false }],
    ["a worker with only the fetcher CA", { fetcherCaFile: "/run/ca.pem", uidSplit: false }],
    ["a lane-configured worker under the uid split", { fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: "/run/ca.pem", uidSplit: true }],
  ] as const) {
    const caps = await registeredCaps(false, undefined, lane);
    for (const c of ["isolated_fetch_v1", "isolated_job_v1", "claude_provider_isolated_v1"]) {
      assert.equal(caps.includes(c), false, `${label}: ${c}`);
    }
    assert.equal(caps.includes(CLAUDE_PROVIDER_JOB_CAPABILITY), true, `${label}: the ordinary provider job capability is unchanged`);
  }
});

// PRD #4323: codex_provider_v1 rides only with the Codex harness, and implies codex_custom_model_v1.
it("a Codex-harness worker advertises codex_provider_v1 together with the Codex runtime capabilities", async () => {
  const caps = await registeredCaps(true);
  for (const c of [CODEX_PROVIDER_CAPABILITY, "codex_provider_v1", "codex_custom_model_v1", "codex_phase_models_v1", "codex_harness_v1", "codex_runtime_v2"]) {
    assert.equal(caps.includes(c), true, c);
  }
});

// Issue #4574: codex_provider_judge_v1 rides under the Codex harness gate, with codex_provider_v1.
it("a Codex-harness worker advertises codex_provider_judge_v1; one without the harness does not", async () => {
  const on = await registeredCaps(true);
  assert.equal(on.includes(CODEX_PROVIDER_JUDGE_CAPABILITY), true);
  assert.equal(on.includes("codex_provider_judge_v1"), true);
  const off = await registeredCaps(false);
  assert.equal(off.includes("codex_provider_judge_v1"), false);
});

// PRD #5028 D4: codex_provider_operator_v1 marks a build carrying the provider-key screening of issue #4947,
// which the api requires for an organization-funded Codex claim. It rides under the Codex harness gate next to
// codex_provider_v1, NOT with the cross-check slots (a slot-less worker still takes organization-funded runs
// and judges), and a worker without the Codex harness never advertises it.
it("a Codex-harness worker advertises codex_provider_operator_v1, with or without a cross-check slot; one without the harness does not", async () => {
  for (const [label, crossCheck] of [
    ["no cross-check slot", { slots: 0, runner: false }],
    ["a cross-check slot without a runner", { slots: 1, runner: false }],
    ["a cross-check slot and a runner", { slots: 1, runner: true }],
  ] as const) {
    const on = await registeredCaps(true, crossCheck);
    assert.equal(on.includes(CODEX_PROVIDER_OPERATOR_CAPABILITY), true, label);
    assert.equal(on.includes("codex_provider_operator_v1"), true, label);
    assert.equal(on.includes(CODEX_PROVIDER_CAPABILITY), true, `${label}: it rides with codex_provider_v1`);
    const off = await registeredCaps(false, crossCheck);
    assert.equal(off.includes("codex_provider_operator_v1"), false, `${label}, no Codex harness`);
  }
});

it("advertises the Codex organization eval guard only with the real trial and grade wiring", async () => {
  for (const [advertise, executor, grade, expected] of [
    [true, "sdk", true, true],
    [false, "sdk", true, false],
    [true, "stub", true, false],
    [true, "sdk", false, false],
  ] as const) {
    const caps = await registeredCaps(advertise, undefined, undefined, { executor, grade });
    assert.equal(caps.includes("codex_provider_operator_eval_v1"), expected, JSON.stringify({ advertise, executor, grade }));
  }
});

// Issue #4574 M2: codex_provider_checker_v1 needs the Codex harness gate AND a cross-check slot AND a runner.
it("codex_provider_checker_v1 is advertised only with the Codex harness, a cross-check slot and a runner", async () => {
  const all = await registeredCaps(true, { slots: 1, runner: true });
  assert.equal(all.includes(CODEX_PROVIDER_CHECKER_CAPABILITY), true);
  assert.equal(all.includes("codex_provider_checker_v1"), true);
  assert.equal(all.includes(CODEX_PROVIDER_CAPABILITY), true, "the checker capability rides with the Codex provider trio");
  for (const [label, caps] of [
    ["no Codex harness", await registeredCaps(false, { slots: 1, runner: true })],
    ["no cross-check slot", await registeredCaps(true, { slots: 0, runner: true })],
    ["no cross-check runner", await registeredCaps(true, { slots: 1, runner: false })],
  ] as const) assert.equal(caps.includes("codex_provider_checker_v1"), false, label);
});

// PRD #4322 M2: the Claude provider checker path ships in this image; claude_provider_checker_v1 needs a
// cross-check slot AND a runner, and (unlike the Codex checker capability) has no Codex harness gate.
it("claude_provider_checker_v1 is advertised with a cross-check slot and a runner, whatever the default harness", async () => {
  for (const advertise of [false, true]) {
    const caps = await registeredCaps(advertise, { slots: 1, runner: true });
    assert.equal(caps.includes(CLAUDE_PROVIDER_CHECKER_CAPABILITY), true, `harness advertise=${advertise}`);
    assert.equal(caps.includes("claude_provider_checker_v1"), true, `harness advertise=${advertise}`);
    assert.equal(caps.includes(CLAUDE_PROVIDER_CAPABILITY), true, "the checker capability rides with claude_provider_v1");
    // The Codex checker capability keeps its own harness gate, unchanged by the Claude one.
    assert.equal(caps.includes("codex_provider_checker_v1"), advertise, `codex checker, harness advertise=${advertise}`);
  }
});

it("claude_provider_checker_v1 is not advertised without a cross-check slot or without a runner", async () => {
  for (const advertise of [false, true]) {
    for (const [label, crossCheck] of [
      ["no cross-check slot", { slots: 0, runner: true }],
      ["no cross-check runner", { slots: 1, runner: false }],
      ["neither", { slots: 0, runner: false }],
    ] as const) {
      const caps = await registeredCaps(advertise, crossCheck);
      assert.equal(caps.includes("claude_provider_checker_v1"), false, `${label}, harness advertise=${advertise}`);
    }
  }
});

it("a worker without the Codex harness does not advertise codex_provider_v1", async () => {
  const caps = await registeredCaps(false);
  assert.equal(caps.includes("codex_provider_v1"), false);
  assert.equal(caps.includes("codex_custom_model_v1"), false);
  assert.equal(caps.includes("codex_harness_v1"), false);
});
