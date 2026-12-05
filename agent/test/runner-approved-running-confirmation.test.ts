// Issue #4939: after a human APPLIED approve on a Claude cross-checked plan gate, no implementation provider turn starts until the
// worker holds a confirmed `running` that proves the exact claim, the presented gate and no pending switch at admission.
import assert from "node:assert/strict";
import { afterEach, it, type TestContext } from "node:test";
import { api, client, fakeGitlab, installHarness, runnerWith } from "./runner-harness.js";
import { feed, freshClaim, gates, newApi, row, send, until } from "./gate-revision-harness.js";
import { REVISION, handoffRig, shutdownRigs } from "./retained-handoff-rig.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { recordingLogger } from "./helpers.js";
import { PlanRejectedError, type Executor, type RunContext } from "../src/executor.js";
import { SteeringChannel, type PlanVerdict } from "../src/steering.js";
import { ServerWallParkedError, type RunnerOptions } from "../src/runner.js";
import type { WorkerClient } from "../src/client.js";

type StateAck = Awaited<ReturnType<WorkerClient["reportState"]>>;

afterEach(shutdownRigs);
installHarness();

const bound = (): ReturnType<typeof row> => row("approve_plan", null, { gate_binding: "bound", gate_revision: REVISION });
const STOP_LINE = "retained recovery stopped; source and accounting kept";
const WALL_LINE = "run parked server-side at its wall-clock limit; retaining clone + HOME and leaving it non-terminal for a resume";
const STALE_LINE = "run claim superseded server-side (stale_claim); stopping this flight";
const TERMINAL_LINE = "run reached a terminal status before the phase clone started; stopping this flight";
const SWITCH_LINE = "in-place credential switch: proving the run quiescent";
const settled = (p: Promise<unknown>, ms = 4000): Promise<boolean> =>
  Promise.race([p.then(() => true, () => true), new Promise<boolean>(r => setTimeout(() => r(false), ms))]);
const reportedFailed = (runId: string): boolean => api.states.some(s => s.runId === runId && s.body.status === "failed");
const said = (rig: { lines: unknown[] }, msg: string): boolean => (rig.lines as { msg?: string }[]).some(l => l.msg === msg);
const CONFIRMED_LINE = "approved running confirmed; implementation admitted";
/** The route that confirmed `running`: "settle" at the verdict, "loop" at the loop top after a deferral. */
const confirmedBy = (rig: { lines: unknown[] }): string[] =>
  (rig.lines as { msg?: string; mode?: string }[]).filter(l => l.msg === CONFIRMED_LINE).map(l => String(l.mode));

/** What had happened when an implementation provider turn started: the ordering evidence the switch tests assert. */
interface StartMark { switched: boolean; confirmed: number; s2: number; gates: number }

/** A gate resume whose row was readopted to `running`: the legacy path presents the gate, a human approve then reaches the flagged running.
 *  `marks` records, at every implementation provider start, whether the switch was already served and the running already confirmed. */
async function readopted(extra: { runner?: Partial<RunnerOptions> } = {}) {
  const marks: StartMark[] = [];
  let live: { runId: string; lines: unknown[] } | undefined;
  const rig = await handoffRig({ sdk: true, ...extra, onSdkStart: () => {
    if (live) marks.push({ switched: said(live, SWITCH_LINE), confirmed: confirmedBy(live).length,
      s2: api.s2Arrivals.filter(s => s.runId === live!.runId).length, gates: gates(live.runId).length });
  } });
  live = rig;
  await rig.park();
  const claim = rig.resume(2);
  api.setOwnershipStatus(rig.runId, "running", 2);
  api.setGuardedHold(rig.runId, { holdId: "0f5c2d4e-2222-4a2b-8c3d-000000000002", repoId: claim.repo.id, generation: 2 });
  return { rig, claim, marks };
}

// --- first flight: a checked human gate whose stored plan changed after the presentation --------------------------------------

/** The checker passes every candidate and a human approves the gate; the stub executor reports every verdict it received. */
function checkedGate(planMd = "# PLAN\n- local proposal") {
  const verdicts: PlanVerdict[] = [];
  const executor: Executor = { run: async (ctx: RunContext) => {
    const v = await ctx.gatePlan!(planMd);
    verdicts.push(v);
    if (v.kind === "reject") throw new PlanRejectedError(v.reason);
    return { branch: ctx.branch };
  } };
  return { verdicts, executor };
}

function checkerApproves(): void {
  api.checkedTransport = true;
  api.usageHandler = () => ({ status: 200, body: {} });
  const digest = "b".repeat(64);
  api.crossCheckHandler = ({ runId, body }) => {
    const { stage: _stage, claim_generation: _generation, round = 1, ...candidate } = body as Record<string, unknown>;
    return { status: 200, body: { result: "candidate", round, checker_run_id: "22222222-2222-4222-8222-222222222222",
      candidate_digest: digest, candidate_generation: 1, candidate, verdict: "approve", reason_class: "approve", findings: null,
      deadline_at: new Date(Date.now() + 60_000).toISOString(),
      lead_last_seq: Math.max(0, ...api.messages(runId).map((m) => m.seq)), claim_generation: 1,
      plan_cross_check_settled: true, gate_revision: 0,
      current_plan_sha256: "0".repeat(64) } };
  };
}

async function firstFlight(changeStoredPlan: boolean) {
  newApi();
  checkerApproves();
  const { logger, lines } = recordingLogger();
  const { verdicts, executor } = checkedGate();
  const claim = freshClaim(1, { kind: "issue", auto_approve: false, plan_cross_check_gated: true });
  const flight = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, logger);
  const done = flight.execute(claim);
  assert.ok(await until(() => (lines as { msg?: string }[]).some(l => l.msg === "plan gate: awaiting approval"), 12_000), "the human gate is presented and confirmed");
  if (changeStoredPlan) api.setStoredPlan(claim.run_id, "# a plan the human never saw");
  send(claim.run_id, row("approve_plan"));
  return { claim, verdicts, done, flight, lines: lines as { msg?: string }[] };
}

it("first flight: a checked human gate whose stored plan changed after the presentation admits no implementation", async () => {
  const { claim, verdicts, done, flight, lines } = await firstFlight(true);
  try {
    const stopped = await until(() => lines.some(l => l.msg === STOP_LINE) || verdicts.length > 0, 8000);
    // Safety first, so a base run fails on the missing guard and not on the missing arm.
    assert.equal(verdicts.length, 0, "the executor never received the approve: no implementation start");
    assert.equal(reportedFailed(claim.run_id), false, "no failed report");
    assert.equal(api.s2Arrivals.filter(s => s.runId === claim.run_id).length, 1, "the flagged running was sent once");
    assert.ok(stopped && lines.some(l => l.msg === STOP_LINE), "the retained recovery stop ran");
  } finally { flight.shutdown(); await settled(done); }
});

it("first flight control: the same gate without the stored-plan change confirms running once and delivers the approve", async () => {
  const { claim, verdicts, done, flight } = await firstFlight(false);
  try {
    assert.ok(await until(() => verdicts.length === 1, 8000), "the approve reached the executor");
    assert.equal(verdicts[0]!.kind, "approve");
    const s2 = api.s2Arrivals.filter(s => s.runId === claim.run_id);
    assert.equal(s2.length, 1, "exactly one flagged running");
    assert.deepEqual(s2[0]!.body, { status: "running", claim_generation: 1, require_no_switch_pending: true });
    assert.equal(reportedFailed(claim.run_id), false);
  } finally { flight.shutdown(); await settled(done); }
});

// --- the ACK matrix: every answer the flagged running can take, none of which admits an implementation turn --------------------

type Arm = "stop" | "wall" | "stale" | "terminal" | "owner_pause" | "cancelled";
const run = (rig: { runId: string }) => rig.runId;
const MATRIX: { name: string; arm: Arm; setup: (rig: { runId: string }) => void }[] = [
  { name: "an api that sends no reconciliation", arm: "stop", setup: rig => api.suppressReconciliation(run(rig)) },
  { name: "a 200 that is not applied", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 200, body: { applied: false, run: { id: run(rig), status: "running" } } }) },
  { name: "another 409 status", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { run: { id: run(rig), status: "queued" } } }) },
  { name: "an unknown status", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, run: { id: run(rig), status: "zorp" } } }) },
  { name: "an untyped 409 with no status", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: {} }) },
  { name: "a 400", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 400, body: { error: "invalid request body" } }) },
  { name: "a 404", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 404, body: { error: "not found" } }) },
  { name: "an unreadable body", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 200, body: "<html>not json</html>" }) },
  { name: "an ACK that names another run", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, disposition: "stale_claim", run: { id: "another-run", status: "cancelled" } } }) },
  { name: "a bare legacy success", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 200, body: { run: { id: run(rig), status: "running" } } }) },
  { name: "an exhausted transport", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), "destroy", 8) },
  { name: "a different gate revision", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { gate_revision: REVISION + 5 }) },
  { name: "a different gate presentation", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { gate_presentation_id: "0f5c2d4e-9999-4a2b-8c3d-00000000ffff" }) },
  { name: "a different payload digest", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { gate_payload_digest: "c".repeat(64) }) },
  { name: "a different stored plan", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { current_plan_sha256: "d".repeat(64) }) },
  { name: "an applied running for another claim generation", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { claim_generation: 9 }) },
  { name: "an unsettled cross-check", arm: "stop", setup: rig => api.overrideRunningReconciliation(run(rig), { plan_cross_check_settled: false }) },
  { name: "a switch_pending 409", arm: "stop", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { run: { id: run(rig), status: "claimed", hold_reason: null }, reason: "switch_pending" } }) },
  { name: "a run parked at its wall (stale claim)", arm: "wall", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, disposition: "stale_claim", run: { id: run(rig), status: "paused", hold_reason: "budget_exhausted" } } }) },
  { name: "a run parked at its wall", arm: "wall", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, run: { id: run(rig), status: "paused", hold_reason: "budget_exhausted" } } }) },
  { name: "an owner pause", arm: "owner_pause", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, run: { id: run(rig), status: "paused", hold_reason: null } } }) },
  { name: "a cancelled run", arm: "cancelled", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, run: { id: run(rig), status: "cancelled" } } }) },
  { name: "a stale claim", arm: "stale", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, disposition: "stale_claim", run: { id: run(rig), status: "running" } } }) },
  { name: "a completed run", arm: "terminal", setup: rig => api.forceNextRunningAnswer(run(rig), { status: 409, body: { applied: false, run: { id: run(rig), status: "completed" } } }) },
];

for (const c of MATRIX) {
  it(`ack matrix: ${c.name} starts no implementation turn and takes the ${c.arm} arm`, async () => {
    const { rig, claim } = await readopted();
    const done = rig.runner.execute(claim);
    assert.ok(await until(() => gates(rig.runId).length >= 1), "the legacy path re-presents the gate");
    c.setup(rig);
    send(rig.runId, bound());
    const line = { stop: STOP_LINE, wall: WALL_LINE, stale: STALE_LINE, terminal: TERMINAL_LINE, owner_pause: undefined, cancelled: STOP_LINE }[c.arm];
    // Wait for the arm evidence or an implementation start without asserting, then assert safety before the arm.
    const reached = line !== undefined
      ? await until(() => said(rig, line) || rig.sdkStarts.length > 0, 8000)
      : await until(() => api.s2Arrivals.some(s => s.runId === rig.runId) || rig.sdkStarts.length > 0, 8000) && await settled(done, 8000);
    assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
    if (c.arm !== "cancelled") assert.equal(reportedFailed(rig.runId), false, "no failed report");
    assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length > 0, true, "the flagged running was sent");
    assert.ok(reached, line !== undefined ? `the ${c.arm} arm ran` : "the flight ended on the owner pause");
    if (c.arm === "owner_pause") assert.equal(said(rig, STOP_LINE), false, "the owner-pause arm, not the generic stop");
    if (c.arm === "wall" || c.arm === "stale") assert.equal(said(rig, STOP_LINE), false, `the ${c.arm} arm, not the generic stop`);
    send(rig.runId, row("cancel"));
    await settled(done, 3000);
  });
}

it("a local cancel wins over a late typed wall answer to S2", async t => {
  const { rig, claim } = await readopted();
  const report = client.reportState.bind(client);
  let answeredAfterCancel = false;
  t.mock.method(client, "reportState", async (...args: Parameters<typeof report>) => {
    if (args[0] !== rig.runId || args[1].require_no_switch_pending !== true) return report(...args);
    const active = (rig.runner as unknown as { activeRuns: Map<string, { steering: SteeringChannel }> }).activeRuns;
    const steering = active.get(rig.runId)!.steering;
    steering.markCancelled();
    answeredAfterCancel = steering.isCancelled();
    throw new ServerWallParkedError();
  });
  const done = rig.runner.execute(claim);
  try {
    assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
    send(rig.runId, bound());
    assert.equal(await settled(done, 8000), true, "the flight ended");
    assert.equal(answeredAfterCancel, true, "the typed wall answer followed the local cancel");
    assert.equal(said(rig, WALL_LINE), false, "the wall arm must not take precedence");
    assert.equal(api.states.find(s => s.runId === rig.runId && s.body.status === "failed")?.body.failure_reason,
      "run cancelled", "the cancel arm reported cancellation");
    assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
  } finally { rig.runner.shutdown(); await settled(done, 5000); }
});

// The client already drops a reconciliation of another claim generation and an ack of another run before the runner sees them, so
// the runner's own identity clauses are pinned by handing it the ack the client would never produce.
for (const c of [
  { name: "names another run", change: (ack: StateAck) => ({ ...ack, runId: "0f5c2d4e-7777-4a2b-8c3d-00000000aaaa" }) },
  { name: "carries another claim generation", change: (ack: StateAck) => ({ ...ack, reconciliation: { ...ack.reconciliation!, claimGeneration: 9 } }) },
]) {
  it(`ack identity: an applied running that ${c.name} starts no implementation turn and takes the stop arm`, async t => {
    const { rig, claim } = await readopted();
    const report = client.reportState.bind(client);
    t.mock.method(client, "reportState", async (...args: Parameters<typeof report>) => {
      const ack = await report(...args);
      return args[0] === rig.runId && args[1].require_no_switch_pending === true ? c.change(ack) : ack;
    });
    const done = rig.runner.execute(claim);
    assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
    send(rig.runId, bound());
    const reached = await until(() => said(rig, STOP_LINE) || rig.sdkStarts.length > 0, 8000);
    assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
    assert.equal(reportedFailed(rig.runId), false, "no failed report");
    assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "the flagged running was sent");
    assert.ok(reached, "the stop arm ran");
    send(rig.runId, row("cancel"));
    await settled(done, 3000);
  });
}

// --- the confirmed path ----------------------------------------------------------------------------------------------------

it("a reclaim whose approve is confirmed starts its implementation turn after exactly one flagged running", async () => {
  const { rig, claim } = await readopted();
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1, 8000), "the implementation turn started");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "one flagged running before the turn");
  assert.deepEqual(confirmedBy(rig), ["settle"]);
  send(rig.runId, row("cancel"));
  await done;
});

// --- a Codex-bound claim never arms the latch ------------------------------------------------------------------------------

it("a Codex-bound claim at a human gate sends no flagged running and starts its implementation as before", async () => {
  newApi();
  const old = providerFixture("codex", n => n === 1 ? { plan: "# Codex plan" } : { prose: "implementation under way" });
  const claim = freshClaim(1, { kind: "issue", auto_approve: false, plan_cross_check_gated: true,
    secrets: { forge_pat: "fixture-forge-pat", codex: old.credential } });
  const flight = runnerWith(() => ({ executor: old.executor }), fakeGitlab().gitlab);
  const done = flight.execute(claim);
  try {
    assert.ok(await until(() => gates(claim.run_id).length >= 1, 12_000), "the gate is presented");
    send(claim.run_id, row("approve_plan"));
    assert.ok(await until(() => old.starts.length >= 2, 12_000), "the implementation turn started");
    assert.equal(api.s2Arrivals.filter(s => s.runId === claim.run_id).length, 0, "no flagged running was sent");
    assert.equal(feed(claim.run_id).some(t => t.includes("implementation admitted")), false);
  } finally { flight.shutdown(); await settled(done, 5000); }
});

// --- credential switches around the confirmation ---------------------------------------------------------------------------

const NEW_TOKEN = ["sk-ant-oat01-", "CONFIRM-NEWTOKEN-0123456789"].join("");
const switchOps = (runId: string) => api.applyRequests.filter(r => r.runId === runId);

it("switch ii: a stamp that lands on the confirming ACK is served in place before the first turn, with no second gate", async () => {
  const { rig, claim, marks } = await readopted();
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  api.stampAfterRunning(rig.runId, 2, "op-ii");
  send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1, 12_000), "the implementation turn started after the switch");
  assert.deepEqual(marks[0], { switched: true, confirmed: 1, s2: 1, gates: 1 }, "at the first turn the switch was served, running confirmed once, one gate");
  assert.equal(said(rig, SWITCH_LINE), true, "the switch was served in place");
  assert.equal(switchOps(rig.runId).length, 1, "one apply");
  assert.deepEqual(confirmedBy(rig), ["settle"], "confirmed at the verdict, the stamp arrived on that ACK");
  assert.equal(gates(rig.runId).length, 1, "no second awaiting_approval");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "one flagged running");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch i: a stamp that lands after the approve's APPLIED and before the flagged running is a retained stop and starts no turn", async t => {
  const { rig, claim } = await readopted();
  const apply = client.applyInputs.bind(client);
  let stamped = false;
  t.mock.method(client, "applyInputs", async (...args: Parameters<typeof apply>) => {
    const receipt = await apply(...args);
    if (!stamped && args[0] === rig.runId && receipt.active && receipt.inputs.length > 0) {
      stamped = true;
      api.requestCredentialSwitch(rig.runId, 2, "op-i");
    }
    return receipt;
  });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  send(rig.runId, bound());
  assert.ok(await until(() => said(rig, STOP_LINE) || rig.sdkStarts.length > 0, 10_000), "the flight ended or started a turn");
  assert.equal(stamped, true, "the stamp landed after the applied receipt");
  assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
  assert.equal(said(rig, STOP_LINE), true, "the retained recovery stop ran");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch iii: a switch that refuses the approve's APPLIED is served in place, then the deferred running confirms before the first turn", async t => {
  const { rig, claim, marks } = await readopted();
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  // The stamp lands after the approve was ACKed (taken) and before its APPLIED: only the refusal reveals it to the verdict.
  const ack = client.ackInputs.bind(client);
  let stamped = false;
  t.mock.method(client, "ackInputs", async (...args: Parameters<typeof ack>) => {
    const receipt = await ack(...args);
    if (!stamped && args[0] === rig.runId && receipt.active && api.inputRows(rig.runId).some(r => r.kind === "approve_plan" && args[1].includes(r.id))) {
      stamped = true;
      api.requestCredentialSwitch(rig.runId, 2, "op-iii");
    }
    return receipt;
  });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1, 12_000), "the implementation turn started after the switch");
  assert.deepEqual(marks[0], { switched: true, confirmed: 1, s2: 1, gates: 1 }, "at the first turn the switch was served, the deferred running confirmed and no second gate");
  assert.equal(said(rig, SWITCH_LINE), true, "the switch was served in place");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve was applied once the switch settled");
  assert.deepEqual(confirmedBy(rig), ["loop"], "the deferred confirmation ran at the loop top");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "the flagged running went out once, after the switch");
  assert.equal(gates(rig.runId).length, 1, "no second awaiting_approval");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch iii-b: a switch that never lets the approve's APPLIED land starts no turn", async () => {
  const { rig, claim } = await readopted({ runner: { steeringReceiptDeadlineMs: 400 } });
  // The api refuses the APPLIED for as long as the stamp stands; no apply is scripted, so the switch cannot settle.
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  api.requestCredentialSwitch(rig.runId, 2, "op-iii-b");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => said(rig, STOP_LINE) || reportedFailed(rig.runId) || said(rig, SWITCH_LINE), 10_000), "the flight reached an arm");
  await new Promise(r => setTimeout(r, 300));
  assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
  assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never applied");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 0, "no flagged running while the approve is unapplied");
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch iv: a refused approve with no switch pending anywhere is a retained stop: no release, no second gate, no turn", async t => {
  const { rig, claim } = await readopted();
  // Only the refusal flag is set: the trip that would make it a serviceable switch never happened (no pending op).
  let refused = false;
  t.mock.method(SteeringChannel.prototype, "approveRefusedBySwitchPending", () => refused);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  refused = true;
  send(rig.runId, bound());
  assert.ok(await until(() => said(rig, STOP_LINE), 10_000), "the retained recovery stop ran");
  refused = false;
  assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 0, "the flagged running was never sent");
  assert.equal(api.states.some(s => s.runId === rig.runId && String(s.body.status).startsWith("credential_switch")), false, "no switch release or hold report");
  assert.equal(gates(rig.runId).length, 1, "no second awaiting_approval");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch v: a switch refusing the approve's APPLIED whose apply gives up (a spent signal) neither loops nor re-presents the gate", async t => {
  const { rig, claim, marks } = await readopted();
  api.scriptApply(rig.runId, { outcome: "not_applied", reason: "no_pending_switch" });
  const ack = client.ackInputs.bind(client);
  let stamped = false;
  t.mock.method(client, "ackInputs", async (...args: Parameters<typeof ack>) => {
    const receipt = await ack(...args);
    if (!stamped && args[0] === rig.runId && receipt.active && api.inputRows(rig.runId).some(r => r.kind === "approve_plan" && args[1].includes(r.id))) {
      stamped = true;
      api.requestCredentialSwitch(rig.runId, 2, "op-v");
    }
    return receipt;
  });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  const [approve] = send(rig.runId, bound());
  const reached = await until(() => rig.sdkStarts.length >= 1 || said(rig, STOP_LINE), 12_000);
  assert.ok(reached, "the flight reached a turn or a stop");
  assert.deepEqual(marks[0], { switched: true, confirmed: 1, s2: 1, gates: 1 }, "at the first turn the switch was served, the deferred running confirmed and no second gate");
  assert.equal(said(rig, SWITCH_LINE), true, "the switch was served in place");
  assert.equal(rig.sdkStarts.length >= 1, true, "the give-up continued the run on the old token and started its turn");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve was applied after the switch gave up");
  assert.deepEqual(confirmedBy(rig), ["loop"], "the deferred confirmation ran at the loop top");
  assert.equal(switchOps(rig.runId).length, 1, "one apply attempt: no loop");
  assert.equal(gates(rig.runId).length, 1, "no second awaiting_approval");
  assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "one flagged running");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

it("switch vi: a post-S2 stamp delivered after launch is served in place without re-presenting the gate", async () => {
  const { rig, claim, marks } = await readopted();
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  let delivery: ReturnType<typeof api.holdNextInputGet> | undefined;
  let launchesAtStamp: number | undefined;
  api.afterPersistState(rig.runId, body => {
    if (body.require_no_switch_pending !== true) return false;
    // The server has applied S2. Hold the next inputs read before it can carry the new stamp.
    launchesAtStamp = rig.sdkStarts.length;
    delivery = api.holdNextInputGet(rig.runId);
    api.requestCredentialSwitch(rig.runId, 2, "op-vi");
    return true;
  }, Promise.resolve());
  const done = rig.runner.execute(claim);
  try {
    assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
    send(rig.runId, bound());
    assert.ok(await until(() => delivery !== undefined), "the post-commit S2 hook stamped the switch");
    assert.equal(launchesAtStamp, 0, "the stamp preceded the first implementation turn");
    assert.equal(await settled(delivery!.entered, 8000), true, "the inputs response carrying the switch is held");
    assert.ok(await until(() => rig.sdkStarts.length >= 1, 8000), "the implementation turn started while delivery was held");
    assert.deepEqual(marks[0], { switched: false, confirmed: 1, s2: 1, gates: 1 }, "the first turn began with confirmed running and the stamped switch still undelivered");
    assert.equal(switchOps(rig.runId).length, 0, "no switch apply before delivery");
    delivery!.release();
    assert.ok(await until(() => marks.some(mark => mark.switched), 12_000), "delivery served the switch in place and the next turn started");
    assert.equal(switchOps(rig.runId).length, 1, "the switch was applied once");
    assert.equal(gates(rig.runId).length, 1, "no gate re-entry");
    assert.equal(api.s2Arrivals.filter(s => s.runId === rig.runId).length, 1, "running was confirmed once");
    assert.equal(reportedFailed(rig.runId), false);
  } finally {
    delivery?.release();
    send(rig.runId, row("cancel"));
    assert.equal(await settled(done, 5000), true, "the flight ended");
  }
});

// --- the executor's admission guard, reached with a switch pending and no interrupt tripped ---------------------------------

it("admission guard: a switch pending for this claim when the first turn is built, with no interrupt tripped, is served in place before any turn", async t => {
  const { rig, claim, marks } = await readopted();
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  // The stamp lands on the confirming ACK as in switch ii, but the trip's aborts and interrupt are withheld until the switch is being served, so the
  // pending op exists with nothing interrupted: only the admission guard can serve it before the turn is built.
  const proto = SteeringChannel.prototype as unknown as Record<string, (...a: unknown[]) => unknown>;
  for (const name of ["abortCancel", "abortLifecycle", "rejectParkedWaiters"]) {
    const original = proto[name]!;
    t.mock.method(proto, name, function (this: unknown, ...args: unknown[]) {
      return said(rig, SWITCH_LINE) ? original.apply(this, args) : undefined;
    });
  }
  const register = SteeringChannel.prototype.onCredentialSwitch;
  t.mock.method(SteeringChannel.prototype, "onCredentialSwitch", function (this: SteeringChannel, cb: () => void) {
    register.call(this, () => { if (said(rig, SWITCH_LINE)) cb(); });
  });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  api.stampAfterRunning(rig.runId, 2, "op-guard");
  send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1, 12_000), "the implementation turn started after the switch");
  assert.deepEqual(marks[0], { switched: true, confirmed: 1, s2: 1, gates: 1 }, "no turn was built before the switch was served");
  assert.equal(switchOps(rig.runId).length, 1, "one apply");
  assert.equal(reportedFailed(rig.runId), false);
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

// --- the loop-top confirmation after a switch deferred it -----------------------------------------------------------------

/** The switch iii flow (a stamp refuses the approve's APPLIED, the switch is served, the deferral reaches the loop top) with the
 *  loop-top flagged running answered by `answerFor(runId)`. Returns once an arm line or an implementation start was seen. */
async function deferredThenRefused(t: TestContext, answerFor: (runId: string) => { status: number; body: unknown }, armLine: string) {
  const ctx = await readopted();
  const { rig, claim } = ctx;
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  const ack = client.ackInputs.bind(client);
  let stamped = false;
  t.mock.method(client, "ackInputs", async (...args: Parameters<typeof ack>) => {
    const receipt = await ack(...args);
    if (!stamped && args[0] === rig.runId && receipt.active && api.inputRows(rig.runId).some(r => r.kind === "approve_plan" && args[1].includes(r.id))) {
      stamped = true;
      api.requestCredentialSwitch(rig.runId, 2, "op-loop");
    }
    return receipt;
  });
  api.forceNextRunningAnswer(rig.runId, answerFor(rig.runId));
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  send(rig.runId, bound());
  const reached = await until(() => said(rig, armLine) || rig.sdkStarts.length > 0, 12_000);
  return { ...ctx, done, reached, stamped };
}

for (const c of [
  { name: "a switch_pending 409", arm: "stop", line: STOP_LINE, answer: (id: string) => ({ status: 409, body: { reason: "switch_pending", run: { id, status: "claimed", hold_reason: null } } }) },
  { name: "an untyped 409", arm: "stop", line: STOP_LINE, answer: () => ({ status: 409, body: {} }) },
  { name: "a run parked at its wall", arm: "wall", line: WALL_LINE, answer: (id: string) => ({ status: 409, body: { applied: false, run: { id, status: "paused", hold_reason: "budget_exhausted" } } }) },
  { name: "a cancelled run", arm: "cancelled", line: STOP_LINE, answer: (id: string) => ({ status: 409, body: { applied: false, run: { id, status: "cancelled" } } }) },
]) {
  it(`loop mode: after a switch deferral, ${c.name} at the loop-top running starts no turn and takes the ${c.arm} arm`, async t => {
    const { rig, done, reached, stamped } = await deferredThenRefused(t, c.answer, c.line);
    assert.equal(stamped, true, "the stamp refused the approve's APPLIED");
    assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
    if (c.arm !== "cancelled") assert.equal(reportedFailed(rig.runId), false, "no failed report");
    assert.equal(said(rig, SWITCH_LINE), true, "the switch was served in place first");
    assert.deepEqual(confirmedBy(rig), [], "never confirmed");
    assert.ok(reached, `the ${c.arm} arm ran`);
    if (c.arm === "wall") assert.equal(said(rig, STOP_LINE), false, "the wall arm, not the generic stop");
    send(rig.runId, row("cancel"));
    await settled(done, 3000);
  });
}

it("loop mode: a non-switch receipt failure at the loop top keeps today's failed arm and starts no turn", async t => {
  const { rig, claim } = await readopted();
  api.scriptApply(rig.runId, { outcome: "applied", token: NEW_TOKEN });
  const ack = client.ackInputs.bind(client);
  let stamped = false;
  t.mock.method(client, "ackInputs", async (...args: Parameters<typeof ack>) => {
    const receipt = await ack(...args);
    if (!stamped && args[0] === rig.runId && receipt.active && api.inputRows(rig.runId).some(r => r.kind === "approve_plan" && args[1].includes(r.id))) {
      stamped = true;
      api.requestCredentialSwitch(rig.runId, 2, "op-loop-receipt");
    }
    return receipt;
  });
  // The settle-mode wait is refused by the stamp (a deferral); the loop-top wait then fails definitively and is not a switch.
  const original = SteeringChannel.prototype.awaitReceiptSettlement;
  let confirmWaits = 0;
  t.mock.method(SteeringChannel.prototype, "awaitReceiptSettlement", function (this: SteeringChannel, ...args: Parameters<typeof original>) {
    if (!new Error().stack?.includes("confirmApprovedRunning")) return original.apply(this, args);
    return ++confirmWaits === 1 ? original.apply(this, args)
      : Promise.reject(Object.assign(new Error("input receipt refused"), { name: "InputReceiptError", definitive: true }));
  });
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  send(rig.runId, bound());
  const failed = await until(() => reportedFailed(rig.runId) || rig.sdkStarts.length > 0, 12_000);
  assert.equal(rig.sdkStarts.length, 0, "no implementation turn");
  assert.equal(said(rig, STOP_LINE), false, "not the retained recovery stop");
  assert.equal(confirmWaits >= 2, true, "the loop-top confirmation waited on the receipt");
  assert.ok(failed && reportedFailed(rig.runId), "today's visible failed arm");
  await settled(done, 3000);
});
