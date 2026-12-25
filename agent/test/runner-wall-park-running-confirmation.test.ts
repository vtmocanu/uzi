// The optional RunContext seam `confirmRunningForWallPark`: before a wall park the Codex executor must prove the run's server row is
// `running` at this claim generation (a wall park on a non-running row is "undeliverable" and strands the run). It resolves true only
// on proof, rethrows the two stop errors and resolves false for everything else.
import assert from "node:assert/strict";
import { afterEach, it, type TestContext } from "node:test";
import { api, client, fakeGitlab, installHarness, runnerWith } from "./runner-harness.js";
import { freshClaim, newApi, until } from "./gate-revision-harness.js";
import { shutdownRigs } from "./retained-handoff-rig.js";
import { recordingLogger } from "./helpers.js";
import type { Executor, RunContext } from "../src/executor.js";
import type { SteeringChannel } from "../src/steering.js";
import { ServerWallParkedError, StaleClaimError } from "../src/runner.js";
import type { WorkerClient } from "../src/client.js";

afterEach(shutdownRigs);
installHarness();

type Report = WorkerClient["reportState"];
const WARN = "wall park: running not confirmed";

/** A flight whose stub executor captured its context and stays alive until `finish()`. */
async function liveFlight() {
  newApi();
  const { logger, lines } = recordingLogger();
  let ctx: RunContext | undefined;
  let finish!: () => void;
  const hold = new Promise<void>(resolve => { finish = resolve; });
  const executor: Executor = { run: async (c: RunContext) => { ctx = c; await hold; return { branch: c.branch }; } };
  const claim = freshClaim(1, { kind: "issue", auto_approve: true });
  const runner = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, logger);
  const done = runner.execute(claim);
  assert.ok(await until(() => ctx !== undefined, 12_000), "the executor received its context");
  api.setOwnershipStatus(claim.run_id, "running", 1);
  return {
    claim, lines: lines as { msg?: string; kind?: string }[],
    confirm: () => ctx!.confirmRunningForWallPark!(),
    steering: () => (runner as unknown as { activeRuns: Map<string, { steering: SteeringChannel }> }).activeRuns.get(claim.run_id)!.steering,
    async end() {
      finish();
      runner.shutdown();
      await Promise.race([done.then(() => undefined, () => undefined), new Promise(r => setTimeout(r, 5000))]);
    },
  };
}

/** Answer only the confirmation's own plain `running` report (armed just before the seam is called). */
function scriptRunning(t: TestContext, answer: () => Promise<Awaited<ReturnType<Report>>>) {
  const real = client.reportState.bind(client);
  let armed = false;
  t.mock.method(client, "reportState", async (...args: Parameters<Report>) => {
    if (armed && args[1].status === "running") { armed = false; return answer(); }
    return real(...args);
  });
  return () => { armed = true; };
}

it("the seam is present on the executor context", async () => {
  const f = await liveFlight();
  try { assert.equal(typeof f.confirm, "function"); } finally { await f.end(); }
});

it("an applied running ack confirms: true", async () => {
  const f = await liveFlight();
  try { assert.equal(await f.confirm(), true); } finally { await f.end(); }
});

it("a not-applied ack at awaiting_approval is not proof: false, with a warning naming the kind", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => ({ status: "awaiting_approval", applied: false } as unknown as Awaited<ReturnType<Report>>));
  try {
    arm();
    assert.equal(await f.confirm(), false);
    assert.equal(f.lines.some(l => l.msg === WARN), true, "the not-confirmed warning was logged");
  } finally { await f.end(); }
});

it("a transport error on the report with the ownership probe at running, this generation: true", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    arm();
    assert.equal(await f.confirm(), true);
  } finally { await f.end(); }
});

it("a transport error with the ownership probe at another claim generation rejects with StaleClaimError", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "running", 2);
    arm();
    await assert.rejects(f.confirm(), StaleClaimError);
  } finally { await f.end(); }
});

it("a run parked server-side at its wall rejects with ServerWallParkedError", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => ({ status: "paused", holdReason: "budget_exhausted", staleClaim: true } as unknown as Awaited<ReturnType<Report>>));
  try {
    arm();
    await assert.rejects(f.confirm(), ServerWallParkedError);
  } finally { await f.end(); }
});

it("a paused + budget_exhausted ack that returns normally rejects with ServerWallParkedError", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => ({ status: "paused", holdReason: "budget_exhausted" } as unknown as Awaited<ReturnType<Report>>));
  try {
    arm();
    await assert.rejects(f.confirm(), ServerWallParkedError);
  } finally { await f.end(); }
});

it("a transport error with the ownership probe paused + budget_exhausted at this generation rejects with ServerWallParkedError", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "paused", 1, undefined, "budget_exhausted");
    arm();
    await assert.rejects(f.confirm(), ServerWallParkedError);
  } finally { await f.end(); }
});

it("a transport error with the ownership probe paused for another hold reason is not proof: false", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "paused", 1);
    arm();
    assert.equal(await f.confirm(), false);
    assert.equal(f.lines.some(l => l.msg === WARN), true, "the not-confirmed warning was logged");
  } finally { await f.end(); }
});

for (const status of ["completed", "cancelled"]) {
  it(`a transport error with the ownership probe at the terminal status ${status} is not proof: false`, async t => {
    const f = await liveFlight();
    const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
    try {
      api.setOwnershipStatus(f.claim.run_id, status, 1);
      arm();
      assert.equal(await f.confirm(), false);
      assert.equal(f.lines.some(l => l.msg === WARN), true, "the not-confirmed warning was logged");
    } finally { await f.end(); }
  });
}

it("a transport error with the ownership probe still at claimed is not proof: false", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "claimed", 1);
    arm();
    assert.equal(await f.confirm(), false);
    assert.equal(f.lines.some(l => l.msg === WARN), true, "the not-confirmed warning was logged");
  } finally { await f.end(); }
});

it("an aborted lifecycle signal with the report failing in transport and ownership running at this generation: true", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "running", 1);
    f.steering().abortLifecycle();
    assert.equal(f.steering().lifecycleSignal().aborted, true, "the lifecycle signal is aborted");
    arm();
    assert.equal(await f.confirm(), true, "the probe carries no abort signal, so the aborted lifecycle does not fail it");
  } finally { await f.end(); }
});

it("an already aborted lifecycle signal (a wall pause trip) still confirms: true", async () => {
  const f = await liveFlight();
  try {
    // The ownership probe cannot prove running here, so only the report itself can confirm: a report chained on the aborted signal
    // would fail at once and fall through to the (unproven) probe.
    api.setOwnershipStatus(f.claim.run_id, "claimed", 1);
    f.steering().abortLifecycle();
    assert.equal(f.steering().lifecycleSignal().aborted, true, "the lifecycle signal is aborted");
    assert.equal(await f.confirm(), true);
  } finally { await f.end(); }
});
