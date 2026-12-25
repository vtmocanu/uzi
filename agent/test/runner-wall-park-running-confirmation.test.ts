// The optional RunContext seam `confirmRunningForWallPark`: before a wall park the Codex executor must prove the run's server row is
// `running` at this claim generation (a wall park on a non-running row is "undeliverable" and strands the run). It resolves true only
// on proof and throws a typed stop for every other outcome (a failed confirmation must never authorize the executor to complete the
// run): server wall park, stale claim, cancel / terminal rows, input-receipt failure, and the retained-recovery stop for held, gone and
// a probe that stays unknown after a bounded 3 attempts.
import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, it, type TestContext } from "node:test";
import { api, client, fakeGitlab, installHarness, runnerWith } from "./runner-harness.js";
import { freshClaim, newApi, until } from "./gate-revision-harness.js";
import { shutdownRigs } from "./retained-handoff-rig.js";
import { recordingLogger } from "./helpers.js";
import type { Executor, RunContext } from "../src/executor.js";
import type { SteeringChannel } from "../src/steering.js";
import { RetainedRecoveryStop, ServerWallParkedError, StaleClaimError } from "../src/runner.js";
import { PauseNowSignal } from "../src/steering.js";
import { RequestError, TerminalReportUnresolvedError, type WorkerClient } from "../src/client.js";

afterEach(shutdownRigs);
installHarness();

type Report = WorkerClient["reportState"];
const WARN = "wall park: running not confirmed; retaining before any completion";

/** A flight whose stub executor captured its context and stays alive until `finish()`. */
async function liveFlight() {
  newApi();
  const { logger, lines } = recordingLogger();
  let ctx: RunContext | undefined;
  let finish!: () => void;
  const hold = new Promise<void>(resolve => { finish = resolve; });
  const executor: Executor = { run: async (c: RunContext) => { ctx = c; await hold; return { branch: c.branch }; } };
  const claim = freshClaim(1, { kind: "issue", auto_approve: true });
  // recoveryRetryMs keeps the bounded unknown retries cheap (the wait between attempts is this long).
  const runner = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, logger, { recoveryRetryMs: 5 });
  const done = runner.execute(claim);
  assert.ok(await until(() => ctx !== undefined, 12_000), "the executor received its context");
  api.setOwnershipStatus(claim.run_id, "running", 1);
  const flight = () => (runner as unknown as { activeRuns: Map<string, { steering: SteeringChannel }> }).activeRuns.get(claim.run_id)!;
  // The RunFlight is not reachable from the runner's maps: the seam hands it to the private method, which is wrapped once to arm
  // the approved-running latch on it (the production arming is limited to non-Codex cross-checked gates).
  const armLatchOnConfirm = () => {
    const self = runner as unknown as { confirmRunningForWallPark: (flight: { implementationAdmission?: unknown }, ...rest: unknown[]) => Promise<true> };
    const original = self.confirmRunningForWallPark;
    self.confirmRunningForWallPark = function (this: unknown, fl, ...rest) {
      fl.implementationAdmission = { pending: true, presentedProof: { reconciliation: undefined, gateRevision: undefined, presentationId: undefined } };
      return original.call(this, fl, ...rest);
    };
  };
  return {
    claim, lines: lines as { msg?: string; kind?: string }[],
    confirm: () => ctx!.confirmRunningForWallPark!(),
    steering: () => flight().steering,
    armLatchOnConfirm,
    runner,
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

type Ack = Awaited<ReturnType<Report>>;

/** Answer the confirmation's plain `running` reports from `answers` in order (the last repeats) and count them; every report that
 *  carries `require_no_switch_pending` is counted apart and passed through. */
function scriptReports(t: TestContext, answers: Array<() => Promise<Ack>>) {
  const real = client.reportState.bind(client);
  const seen = { plain: 0, flagged: 0 };
  let armed = false;
  t.mock.method(client, "reportState", async (...args: Parameters<Report>) => {
    const body = args[1] as { status: string; require_no_switch_pending?: boolean };
    if (armed && body.status === "running" && body.require_no_switch_pending === true) { seen.flagged++; return real(...args); }
    if (armed && body.status === "running") return answers[Math.min(seen.plain++, answers.length - 1)]!();
    return real(...args);
  });
  return { seen, arm: () => { armed = true; } };
}

/** Script the ownership probe and count its reads. */
function scriptProbe(t: TestContext, answer: () => Promise<unknown>) {
  const seen = { reads: 0 };
  t.mock.method(client, "getRunOwnership", async () => { seen.reads++; return answer() as never; });
  return seen;
}

const transport = () => Promise.reject(new Error("socket hang up"));
const running = () => Promise.resolve({ status: "running", applied: true } as unknown as Ack);
const claimedProbe = () => Promise.resolve({ status: "claimed", claim_generation: 1 });
/** The error classes the runner keeps private: matched by name. */
const isNamed = (e: unknown, name: string) => e instanceof Error && (e.name === name || e.constructor.name === name);

it("the seam is present on the executor context", async () => {
  const f = await liveFlight();
  try { assert.equal(typeof f.confirm, "function"); } finally { await f.end(); }
});

it("an applied running ack confirms: true", async () => {
  const f = await liveFlight();
  try { assert.equal(await f.confirm(), true); } finally { await f.end(); }
});

it("a not-applied ack at awaiting_approval (held) retains with ApprovedRunningUnconfirmedStop after one attempt, naming the kind", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "awaiting_approval", applied: false } as unknown as Ack)]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
    assert.equal(r.seen.plain, 1, "a held row is not retried");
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

it("a transport error with the ownership probe paused for another hold reason stays unknown: 3 attempts, then the retention stop", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport]);
  const probe = scriptProbe(t, () => Promise.resolve({ status: "paused", claim_generation: 1 }));
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
    assert.equal(r.seen.plain, 3, "exactly three confirmation attempts");
    assert.equal(probe.reads, 3);
    assert.equal(f.lines.some(l => l.msg === WARN), true, "the not-confirmed warning was logged");
  } finally { await f.end(); }
});

it("a transport error with the ownership probe at the terminal status completed rejects with RunningAckTerminalError", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "completed", 1);
    arm();
    await assert.rejects(f.confirm(), (e: unknown) => isNamed(e, "RunningAckTerminalError") && (e as { runStatus?: string }).runStatus === "completed");
  } finally { await f.end(); }
});

it("a transport error with the ownership probe at cancelled rejects with RetainedRecoveryCancelled", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => { throw new Error("socket hang up"); });
  try {
    api.setOwnershipStatus(f.claim.run_id, "cancelled", 1);
    arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "RetainedRecoveryCancelled"));
  } finally { await f.end(); }
});

it("a cancelled ack observes the cancellation and rejects with RetainedRecoveryCancelled", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "cancelled", applied: false } as unknown as Ack)]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "RetainedRecoveryCancelled"));
    assert.equal(f.steering().isCancelled(), true, "the cancellation was observed");
  } finally { await f.end(); }
});

// The terminal cancelled branch retains (never completes) when the cancel is the server's own plan expiry: that is not an
// owner cancel, so it stays unobserved as one and local precedence does not throw RetainedRecoveryCancelled.
it("a cancelled ack with terminal outcome plan_expiry retains with the retention stop and observes no owner cancel", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "cancelled", applied: false, terminalOutcome: "plan_expiry" } as unknown as Ack)]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), retentionStop);
    assert.equal(f.steering().isCancelled(), false, "the plan expiry is not observed as an owner cancel");
  } finally { await f.end(); }
});

it("a transport error with the ownership probe cancelled by plan expiry retains with the retention stop", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport]);
  scriptProbe(t, () => Promise.resolve({ status: "cancelled", claim_generation: 1, plan_expired: true }));
  try {
    r.arm();
    await assert.rejects(f.confirm(), retentionStop);
    assert.equal(f.steering().isCancelled(), false, "the plan expiry is not observed as an owner cancel");
  } finally { await f.end(); }
});

it("a completed ack rejects with RunningAckTerminalError", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "completed", applied: false } as unknown as Ack)]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => isNamed(e, "RunningAckTerminalError") && (e as { runStatus?: string }).runStatus === "completed");
  } finally { await f.end(); }
});

it("a transport error with the ownership probe still at claimed stays unknown: 3 attempts, then the retention stop", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport]);
  const probe = scriptProbe(t, claimedProbe);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
    assert.equal(r.seen.plain, 3, "exactly three attempts, no fourth");
    assert.equal(probe.reads, 3);
  } finally { await f.end(); }
});

it("an unknown first attempt that then reports running confirms within the bound: true", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport, running]);
  const probe = scriptProbe(t, claimedProbe);
  try {
    r.arm();
    assert.equal(await f.confirm(), true);
    assert.equal(r.seen.plain, 2);
    assert.equal(probe.reads, 1);
  } finally { await f.end(); }
});

it("an ownership probe 404 (gone) retains with ApprovedRunningUnconfirmedStop after one attempt", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport]);
  scriptProbe(t, () => Promise.reject(new RequestError("GET", "/runs/x/ownership", 404, "")));
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
    assert.equal(r.seen.plain, 1, "a gone row is not retried");
  } finally { await f.end(); }
});

it("an input-receipt failure on the running report is rethrown unchanged", async t => {
  const f = await liveFlight();
  const receipt = Object.assign(new Error("applied receipt not durable"), { name: "InputReceiptError" });
  const r = scriptReports(t, [() => Promise.reject(receipt)]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e === receipt);
  } finally { await f.end(); }
});

it("a sticky cancel wins over the retention stop", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "awaiting_approval", applied: false } as unknown as Ack)]);
  try {
    f.steering().markCancelled();
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => isNamed(e, "RetainedRecoveryCancelled"));
  } finally { await f.end(); }
});

it("a pending latch confirms through the flagged running report; an unproven ack retains, with no plain report sent", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [running]);
  try {
    f.armLatchOnConfirm();
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
    assert.equal(r.seen.flagged, 1, "the require_no_switch_pending running report was sent");
    assert.equal(r.seen.plain, 0, "the plain running report path was not used");
  } finally { await f.end(); }
});

it("a pending latch resolves true when the approved-running confirmation confirms", async t => {
  const f = await liveFlight();
  t.mock.method(f.runner as unknown as { confirmApprovedRunning: () => Promise<string> }, "confirmApprovedRunning", async () => "confirmed");
  try {
    f.armLatchOnConfirm();
    assert.equal(await f.confirm(), true);
  } finally { await f.end(); }
});

it("a pending latch whose confirmation is deferred retains instead of completing", async t => {
  const f = await liveFlight();
  t.mock.method(f.runner as unknown as { confirmApprovedRunning: () => Promise<string> }, "confirmApprovedRunning", async () => "deferred");
  try {
    f.armLatchOnConfirm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
  } finally { await f.end(); }
});

/** An untyped receipt-wait rejection as steering raises it: named ReceiptWaitInterrupted, the interruption as its cause. */
const receiptWaitInterrupted = (interruption: unknown) =>
  Object.assign(new Error("receipt wait interrupted"), { name: "ReceiptWaitInterrupted", interruption });

it("a pending latch whose receipt wait is interrupted by an owner now pause rejects with PauseNowSignal", async t => {
  const f = await liveFlight();
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(new PauseNowSignal()); });
  try {
    f.armLatchOnConfirm();
    f.steering().seedPauseRequested("now");
    f.steering().abortLifecycle(new PauseNowSignal(), false);
    await assert.rejects(f.confirm(), PauseNowSignal);
  } finally { await f.end(); }
});

it("a pending latch whose receipt wait is interrupted with no pause mode retains with the retention stop", async t => {
  const f = await liveFlight();
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(new PauseNowSignal()); });
  try {
    f.armLatchOnConfirm();
    await assert.rejects(f.confirm(), retentionStop);
  } finally { await f.end(); }
});

it("a pending latch whose receipt wait carries an input-receipt give-up rethrows that receipt error, not the retention stop", async t => {
  const f = await liveFlight();
  const given = Object.assign(new Error("input receipt given up"), { name: "InputReceiptError", definitive: true });
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(given); });
  try {
    f.armLatchOnConfirm();
    await assert.rejects(f.confirm(), (e: unknown) => e === given);
  } finally { await f.end(); }
});

it("a pending latch whose receipt wait carries a non-definitive input-receipt give-up rethrows that receipt error as is", async t => {
  const f = await liveFlight();
  const given = Object.assign(new Error("input receipt deadline"), { name: "InputReceiptError", definitive: false });
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(given); });
  try {
    f.armLatchOnConfirm();
    await assert.rejects(f.confirm(), (e: unknown) => e === given);
  } finally { await f.end(); }
});

it("a sticky cancel keeps precedence over a wrapped input-receipt give-up on a pending latch", async t => {
  const f = await liveFlight();
  const given = Object.assign(new Error("input receipt given up"), { name: "InputReceiptError", definitive: true });
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(given); });
  try {
    f.armLatchOnConfirm();
    f.steering().markCancelled();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "RetainedRecoveryCancelled"));
  } finally { await f.end(); }
});

/** A REAL give-up: steering's own failReceipts aborts the terminal lifecycle with the error, then rejects the waiters. */
const realGiveUp = (f: { steering: () => SteeringChannel }, message: string) => {
  const given = Object.assign(new Error(message), { name: "InputReceiptError", definitive: false });
  (f.steering() as unknown as { failReceipts: (e: Error) => void }).failReceipts(given);
  return given;
};

it("a real receipt give-up that aborted the terminal lifecycle is rethrown as is on the non-latch arm", async t => {
  const f = await liveFlight();
  let given: Error | undefined;
  const r = scriptReports(t, [async () => { given = realGiveUp(f, "real give-up (non-latch)"); throw given; }]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => given !== undefined && e === given);
    assert.equal(f.steering().terminalLifecycleSignal().reason, given, "the terminal lifecycle was aborted by that same error");
  } finally { await f.end(); }
});

it("a real receipt give-up that aborted the terminal lifecycle is rethrown as is on the pending latch arm", async t => {
  const f = await liveFlight();
  let given: Error | undefined;
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => {
    given = realGiveUp(f, "real give-up (latch)");
    throw receiptWaitInterrupted(given);
  });
  try {
    f.armLatchOnConfirm();
    await assert.rejects(f.confirm(), (e: unknown) => given !== undefined && e === given);
    assert.equal(f.steering().terminalLifecycleSignal().reason, given, "the terminal lifecycle was aborted by that same error");
  } finally { await f.end(); }
});

it("a sticky cancel keeps precedence over a real receipt give-up on the non-latch arm", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => { throw realGiveUp(f, "real give-up (cancel, non-latch)"); }]);
  try {
    f.steering().markCancelled();
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => isNamed(e, "RetainedRecoveryCancelled"));
  } finally { await f.end(); }
});

it("a sticky cancel keeps precedence over a real receipt give-up on the pending latch arm", async t => {
  const g = await liveFlight();
  t.mock.method(g.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(realGiveUp(g, "real give-up (cancel, latch)")); });
  try {
    g.armLatchOnConfirm();
    g.steering().markCancelled();
    await assert.rejects(g.confirm(), (e: unknown) => isNamed(e, "RetainedRecoveryCancelled"));
  } finally { await g.end(); }
});

// The error reaches the seam through steering's own receipt wait, with no mock on reportState or awaitReceiptSettlement.
// A pending applied receipt is put on the flight's steering channel (the ready lane's in-flight APPLIED marker, the state a
// gate input's APPLIED request holds while it is out) with a short receipt deadline; the real waiter then times out, and steering
// itself aborts the terminal lifecycle with the give-up and rejects the waiter.
type SteeringInternals = { readyInFlight: boolean; receiptDeadlineMs: number; receiptFailure?: unknown; fence?: string };
const pendReceipt = (f: { steering: () => SteeringChannel }, deadlineMs = 40) => {
  const s = f.steering() as unknown as SteeringInternals;
  s.readyInFlight = true;
  s.receiptDeadlineMs = deadlineMs;
};
const isReceiptGiveUp = (f: { steering: () => SteeringChannel }) => (e: unknown) => {
  const s = f.steering() as unknown as SteeringInternals;
  assert.ok(e instanceof Error && e.name === "InputReceiptError", `an InputReceiptError, got ${String(e)}`);
  assert.strictEqual(e, s.receiptFailure, "steering's recorded receipt failure");
  assert.strictEqual(e, f.steering().terminalLifecycleSignal().reason, "the terminal lifecycle was aborted with that error");
  assert.equal(e instanceof RetainedRecoveryStop, false);
  return true;
};

it("a real pending receipt that steering gives up on its deadline is rethrown as is on the non-latch arm", async () => {
  const f = await liveFlight();
  try {
    pendReceipt(f);
    await assert.rejects(f.confirm(), isReceiptGiveUp(f));
  } finally { await f.end(); }
});

it("a real pending receipt that steering gives up on its deadline is rethrown as is on the pending latch arm", async () => {
  const f = await liveFlight();
  try {
    f.armLatchOnConfirm();
    pendReceipt(f);
    await assert.rejects(f.confirm(), isReceiptGiveUp(f));
  } finally { await f.end(); }
});

it("a claim fence keeps precedence over a real receipt give-up on the non-latch arm", async () => {
  const f = await liveFlight();
  try {
    pendReceipt(f);
    const seam = f.confirm();
    (f.steering() as unknown as SteeringInternals).fence = "stale";
    await assert.rejects(seam, (e: unknown) => e instanceof RetainedRecoveryStop && (e as Error).name !== "InputReceiptError");
    assert.equal(f.steering().terminalLifecycleSignal().reason, (f.steering() as unknown as SteeringInternals).receiptFailure, "the give-up did abort the lifecycle");
  } finally { await f.end(); }
});

it("a claim fence keeps precedence over a real receipt give-up on the pending latch arm", async () => {
  const f = await liveFlight();
  try {
    f.armLatchOnConfirm();
    pendReceipt(f);
    const seam = f.confirm();
    (f.steering() as unknown as SteeringInternals).fence = "stale";
    await assert.rejects(seam, (e: unknown) => e instanceof RetainedRecoveryStop && (e as Error).name !== "InputReceiptError");
    assert.equal(f.steering().terminalLifecycleSignal().reason, (f.steering() as unknown as SteeringInternals).receiptFailure, "the give-up did abort the lifecycle");
  } finally { await f.end(); }
});

// #5280 round 4: a receipt give-up that lands while the non-latch arm's ownership probe is in flight. The running report fails in
// transport, the probe is held, and steering's own receipt wait gives up meanwhile (it aborts the terminal lifecycle with that error).
// The seam must rethrow the original error at the post-await boundary: not RetainedRecoveryStop, and never a confirmed row.
async function receiptGiveUpDuringProbe(t: TestContext, probeAnswer: () => Promise<unknown>, fence?: boolean) {
  const f = await liveFlight();
  let releaseProbe!: () => void;
  const probeHeld = new Promise<void>(resolve => { releaseProbe = resolve; });
  let probing!: () => void;
  const probeStarted = new Promise<void>(resolve => { probing = resolve; });
  const arm = scriptRunning(t, transport);
  t.mock.method(client, "getRunOwnership", async () => { probing(); await probeHeld; return probeAnswer() as never; });
  arm();
  const seam = f.confirm();
  seam.catch(() => undefined);
  await probeStarted;
  pendReceipt(f, 20);
  await assert.rejects(f.steering().awaitReceiptSettlement(), (e: unknown) => e instanceof Error && e.name === "InputReceiptError");
  if (fence) (f.steering() as unknown as SteeringInternals).fence = "stale";
  releaseProbe();
  return { f, seam };
}

it("a receipt give-up during the non-latch ownership probe that then reads running is rethrown as is, never confirmed", async t => {
  const { f, seam } = await receiptGiveUpDuringProbe(t, () => Promise.resolve({ status: "running", claim_generation: 1 }));
  try { await assert.rejects(seam, isReceiptGiveUp(f)); } finally { await f.end(); }
});

it("a receipt give-up during the non-latch ownership probe that then stays unknown is rethrown as is, not a retained stop", async t => {
  const { f, seam } = await receiptGiveUpDuringProbe(t, claimedProbe);
  try { await assert.rejects(seam, isReceiptGiveUp(f)); } finally { await f.end(); }
});

it("a newer claim generation read by the held probe after a receipt give-up stops as stale, not as the receipt failure", async t => {
  const reports: string[] = [];
  const { f, seam } = await receiptGiveUpDuringProbe(t, () => Promise.resolve({ status: "running", claim_generation: 2 }));
  const real = client.reportState.bind(client);
  t.mock.method(client, "reportState", async (...args: Parameters<Report>) => { reports.push(args[1].status); return real(...args); });
  try {
    await assert.rejects(seam, (e: unknown) => e instanceof StaleClaimError);
    assert.deepEqual(reports.filter(s => s !== "running"), [], "no park or terminal report");
  } finally { await f.end(); }
});

it("a claim fence keeps precedence over a receipt give-up during the non-latch ownership probe", async t => {
  const { f, seam } = await receiptGiveUpDuringProbe(t, () => Promise.resolve({ status: "running", claim_generation: 1 }), true);
  try {
    await assert.rejects(seam, (e: unknown) => e instanceof RetainedRecoveryStop && (e as Error).name !== "InputReceiptError");
  } finally { await f.end(); }
});

it("an unrelated terminal abort keeps precedence over a receipt error on the non-latch arm", async t => {
  const f = await liveFlight();
  const unrelated = Object.assign(new Error("an unrelated give-up"), { name: "InputReceiptError", definitive: false });
  const r = scriptReports(t, [async () => {
    (f.steering() as unknown as { failReceipts: (e: Error) => void }).failReceipts(unrelated);
    throw Object.assign(new Error("a different receipt error"), { name: "InputReceiptError", definitive: false });
  }]);
  try {
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop);
  } finally { await f.end(); }
});

it("under a wall trip a pending latch whose receipt wait is interrupted by the wall pause retains with the retention stop", async t => {
  const f = await liveFlight();
  t.mock.method(f.steering(), "awaitReceiptSettlement", async () => { throw receiptWaitInterrupted(new PauseNowSignal()); });
  try {
    f.armLatchOnConfirm();
    f.steering().seedPauseRequested("wall");
    f.steering().abortLifecycle(new PauseNowSignal(), false);
    await assert.rejects(f.confirm(), (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop"));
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

it("an already aborted lifecycle signal (no wall mode) still confirms: true", async () => {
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

// The wall pause input aborts the lifecycle with its own PauseNowSignal; under the pending wall mode that trip must not
// preempt the running-confirmation classification.
const wallTrip = (f: { steering: () => SteeringChannel }) => {
  f.steering().seedPauseRequested("wall");
  f.steering().abortLifecycle(new PauseNowSignal(), false);
  assert.equal(f.steering().getPauseMode(), "wall");
  assert.equal(f.steering().lifecycleSignal().aborted, true);
};
const retentionStop = (e: unknown) => e instanceof RetainedRecoveryStop && isNamed(e, "ApprovedRunningUnconfirmedStop");

it("under a wall trip a paused + budget_exhausted ack rejects with ServerWallParkedError, not PauseNowSignal", async t => {
  const f = await liveFlight();
  const arm = scriptRunning(t, async () => ({ status: "paused", holdReason: "budget_exhausted" } as unknown as Ack));
  try {
    wallTrip(f);
    arm();
    await assert.rejects(f.confirm(), ServerWallParkedError);
  } finally { await f.end(); }
});

it("under a wall trip a held ack retains with the retention stop after one attempt", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "awaiting_approval", applied: false } as unknown as Ack)]);
  try {
    wallTrip(f);
    r.arm();
    await assert.rejects(f.confirm(), retentionStop);
    assert.equal(r.seen.plain, 1);
  } finally { await f.end(); }
});

it("under a wall trip a completed ack rejects with RunningAckTerminalError", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "completed", applied: false } as unknown as Ack)]);
  try {
    wallTrip(f);
    r.arm();
    await assert.rejects(f.confirm(), (e: unknown) => isNamed(e, "RunningAckTerminalError"));
  } finally { await f.end(); }
});

it("under a wall trip an unknown probe makes exactly 3 attempts, then the retention stop", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [transport]);
  const probe = scriptProbe(t, claimedProbe);
  try {
    wallTrip(f);
    r.arm();
    await assert.rejects(f.confirm(), retentionStop);
    assert.equal(r.seen.plain, 3);
    assert.equal(probe.reads, 3);
  } finally { await f.end(); }
});

it("control: an owner now pause trip still rejects with PauseNowSignal", async t => {
  const f = await liveFlight();
  const r = scriptReports(t, [async () => ({ status: "awaiting_approval", applied: false } as unknown as Ack)]);
  try {
    f.steering().seedPauseRequested("now");
    f.steering().abortLifecycle(new PauseNowSignal(), false);
    r.arm();
    await assert.rejects(f.confirm(), PauseNowSignal);
  } finally { await f.end(); }
});

it("a seam stop through executeClaim reports no failed or completed state (retention)", async t => {
  newApi();
  const claim = freshClaim(1, { kind: "issue", auto_approve: true });
  const r = scriptReports(t, [async () => ({ status: "awaiting_approval", applied: false } as unknown as Ack)]);
  let thrown: unknown;
  const executor: Executor = {
    run: async (c: RunContext) => {
      api.setOwnershipStatus(claim.run_id, "running", 1);
      r.arm();
      try { await c.confirmRunningForWallPark!(); } catch (e) { thrown = e; throw e; }
      return { branch: c.branch };
    },
  };
  const runner = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, undefined, { recoveryRetryMs: 5 });
  let timer: NodeJS.Timeout | undefined;
  try {
    const settled = await Promise.race([
      runner.execute(claim).then(() => "settled", () => "settled"),
      new Promise<string>(res => { timer = setTimeout(() => res("timeout"), 15_000); }),
    ]);
    assert.equal(settled, "settled", "execute settled before the 15s bound");
    assert.ok(retentionStop(thrown), "the seam raised the retention stop");
    const reported = api.states.filter(s => s.runId === claim.run_id).map(s => s.body.status);
    assert.equal(reported.includes("failed"), false, JSON.stringify(reported));
    assert.equal(reported.includes("completed"), false, JSON.stringify(reported));
  } finally { clearTimeout(timer); runner.shutdown(); }
});

// ---------------------------------------------------------------------------------------------------------------------
// A latched unjournaled terminal refusal (`flight.terminalUnresolved`) fails the wall seam and the wall capture closed.
// ---------------------------------------------------------------------------------------------------------------------

type LatchedFlight = {
  terminalUnresolved?: { refusal: string; retainedAt?: string };
  claimGeneration?: number; runId?: string;
  preserveRecoveryClone?: boolean; preserveSession?: boolean; keepGuardedInventoryOpen?: boolean;
  implementationAdmission?: unknown;
};

/** Runs a real execute with a stub executor that, like the Codex executor, parks for the wall only after the seam resolves. */
async function latchScenario(t: TestContext, opts: {
  latchBeforeConfirm?: boolean; latchBeforePark?: boolean; armLatch?: boolean; cancel?: boolean;
  latchDuringReport?: boolean; cancelBeforePark?: boolean;
  /** Hold the sink gate so parkForWall queues behind it, latch while queued, then release the gate. */
  queueWait?: boolean;
  /** After a successful confirmation, latch and raise an owner now pause before parkForWall. */
  ownerPauseBeforePark?: boolean;
  /** After a successful confirmation, latch and trip the wall itself (pause mode "wall" + PauseNowSignal) before parkForWall. */
  wallTripBeforePark?: boolean;
  /** After a successful confirmation, latch and abort the lifecycle with a StaleClaimError before parkForWall. */
  staleClaimBeforePark?: boolean;
}) {
  newApi();
  const claim = freshClaim(1, { kind: "issue", auto_approve: true });
  const runner = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, undefined, { recoveryRetryMs: 5 });
  const priv = runner as unknown as Record<string, (...a: unknown[]) => unknown>;
  let flight: LatchedFlight | undefined;
  const register = priv["registerEvidenceExecutor"]!.bind(runner);
  t.mock.method(priv, "registerEvidenceExecutor", (f: unknown) => { flight ??= f as LatchedFlight; return register(f); });
  // Teardown legitimately quiesces at other sites; only the wall-park site proves a capture started.
  const quiesceOrig = priv["quiesceRun"]!.bind(runner);
  const quiesce = t.mock.method(priv, "quiesceRun", (...a: unknown[]) => quiesceOrig(...a));
  const holdOrig = priv["captureHoldContext"]!.bind(runner);
  const hold = t.mock.method(priv, "captureHoldContext", (...a: unknown[]) => holdOrig(...a));
  const publish = t.mock.method(client, "publishCheckpoint", async () => { throw new Error("publishCheckpoint must not run"); });
  let steering: SteeringChannel | undefined;
  // The confirmation's own running report sets the latch on the flight and resolves applied, bypassing the real client so its
  // choke point cannot throw first: only the post-confirmation recheck in the seam can refuse.
  let reportArmed = false;
  if (opts.latchDuringReport) {
    const real = client.reportState.bind(client);
    t.mock.method(client, "reportState", async (...args: Parameters<WorkerClient["reportState"]>) => {
      const body = args[1] as { status: string; require_no_switch_pending?: boolean };
      if (reportArmed && body.status === "running" && (body.require_no_switch_pending === true) === (opts.armLatch === true)) {
        reportArmed = false;
        flight!.terminalUnresolved = { refusal: "not_applied" };
        // The flagged arm needs an ack that proves the presented gate, so the report itself confirms and only the recheck can refuse.
        const proof = { planCrossCheckSettled: true, claimGeneration: flight!.claimGeneration, gatePresentationId: "p", gateRevision: 1, gatePayloadDigest: "d", currentPlanSHA256: "s" };
        return { status: "running", applied: true, runId: flight!.runId, reconciliation: proof } as unknown as Awaited<ReturnType<WorkerClient["reportState"]>>;
      }
      return real(...args);
    });
  }
  if (opts.armLatch) {
    const original = priv["confirmRunningForWallPark"]!;
    priv["confirmRunningForWallPark"] = function (this: unknown, ...args: unknown[]) {
      const [fl, ...rest] = args as [LatchedFlight, ...unknown[]];
      const reconciliation = { gatePresentationId: "p", gateRevision: 1, gatePayloadDigest: "d", currentPlanSHA256: "s" };
      fl.implementationAdmission = opts.latchDuringReport
        ? { pending: true, presentedProof: { reconciliation, gateRevision: 1, presentationId: "p" } }
        : { pending: true, presentedProof: { reconciliation: undefined, gateRevision: undefined, presentationId: undefined } };
      return original.call(this, fl, ...rest);
    };
  }
  const seen = { confirmThrown: undefined as unknown, parkReached: false, parkThrown: undefined as unknown, confirmed: false, ownershipReads: -1, worktreePath: "" };
  const executor: Executor = {
    run: async (c: RunContext) => {
      seen.worktreePath = c.worktreePath;
      api.setOwnershipStatus(claim.run_id, "running", 1);
      steering = (runner as unknown as { activeRuns: Map<string, { steering: SteeringChannel }> }).activeRuns.get(claim.run_id)?.steering;
      if (opts.latchBeforeConfirm) flight!.terminalUnresolved = { refusal: "not_applied" };
      if (opts.cancel) steering!.markCancelled();
      reportArmed = true;
      const readsBefore = api.ownershipRequests.length;
      try { await c.confirmRunningForWallPark!(); seen.confirmed = true; } catch (e) { seen.confirmThrown = e; throw e; } finally { seen.ownershipReads = api.ownershipRequests.length - readsBefore; }
      if (opts.latchBeforePark) flight!.terminalUnresolved = { refusal: "not_applied" };
      if (opts.cancelBeforePark) steering!.markCancelled();
      if (opts.ownerPauseBeforePark) {
        flight!.terminalUnresolved = { refusal: "not_applied" };
        steering!.seedPauseRequested("now");
        steering!.abortLifecycle(new PauseNowSignal(), false);
      }
      if (opts.wallTripBeforePark) {
        flight!.terminalUnresolved = { refusal: "not_applied" };
        steering!.seedPauseRequested("wall");
        steering!.abortLifecycle(new PauseNowSignal(), false);
      }
      if (opts.staleClaimBeforePark) {
        flight!.terminalUnresolved = { refusal: "not_applied" };
        steering!.abortLifecycle(new StaleClaimError(), false);
      }
      seen.parkReached = true;
      if (opts.queueWait) {
        let release!: () => void;
        const gate = new Promise<void>(res => { release = res; });
        const held = priv["runGatedSink"]!.call(runner, flight, () => gate) as Promise<void>;
        const parked = c.parkForWall!({ completedCount: 0 });
        parked.catch(() => undefined);
        // A full event-loop turn first: an admission check placed outside the gate behind microtask awaits would run now,
        // before the latch exists, and let capture start (a timer-delayed one is not caught here). An admission inside the
        // held gate still sees the latch.
        await new Promise<void>(res => setImmediate(res));
        flight!.terminalUnresolved = { refusal: "not_applied" };
        release();
        await held;
        try { await parked; } catch (e) { seen.parkThrown = e; throw e; }
        return { branch: c.branch };
      }
      try { await c.parkForWall!({ completedCount: 0 }); } catch (e) { seen.parkThrown = e; throw e; }
      return { branch: c.branch };
    },
  };
  let timer: NodeJS.Timeout | undefined;
  try {
    const settled = await Promise.race([
      runner.execute(claim).then(() => "settled", () => "settled"),
      new Promise<string>(res => { timer = setTimeout(() => res("timeout"), 20_000); }),
    ]);
    assert.equal(settled, "settled", "execute settled before the 20s bound");
  } finally { clearTimeout(timer); runner.shutdown(); }
  const states = api.states.filter(s => s.runId === claim.run_id).map(s => String(s.body.status));
  return { flight: flight!, seen, calls: { quiesce: quiesce.mock.calls.filter(c => (c.arguments[2] as { site?: string } | undefined)?.site === "wall_park").length, hold: hold.mock.callCount(), publish: publish.mock.callCount() }, states, claim };
}

function assertNoCaptureNoTerminal(r: Awaited<ReturnType<typeof latchScenario>>) {
  assert.equal(fs.existsSync(r.seen.worktreePath), true, "the clone is kept");
  assert.equal(r.calls.quiesce, 0, "no quiesce");
  assert.equal(r.calls.hold, 0, "no capture hold context");
  assert.equal(r.calls.publish, 0, "no checkpoint publish");
  assert.equal(api.wallParkRequests.length, 0, "no wall park request");
  for (const bad of ["failed", "completed", "paused", "cancelled"]) {
    assert.equal(r.states.includes(bad), false, `no ${bad} state: ${JSON.stringify(r.states)}`);
  }
}

const unresolvedError = (e: unknown) => e instanceof TerminalReportUnresolvedError;

it("a latched terminal refusal before the seam rejects it with TerminalReportUnresolvedError and retains at wall_confirm", async t => {
  const r = await latchScenario(t, { latchBeforeConfirm: true });
  assert.ok(unresolvedError(r.seen.confirmThrown), String(r.seen.confirmThrown));
  assert.equal(r.seen.confirmed, false);
  assert.equal(r.seen.parkReached, false, "parkForWall was never reached");
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_confirm");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assert.equal(r.flight.keepGuardedInventoryOpen, true);
  assert.equal(r.seen.ownershipReads, 0, "the typed refusal passes through without any ownership read");
  assertNoCaptureNoTerminal(r);
});

it("the same through the pending approved-running latch arm", async t => {
  const r = await latchScenario(t, { latchBeforeConfirm: true, armLatch: true });
  assert.ok(unresolvedError(r.seen.confirmThrown), String(r.seen.confirmThrown));
  assert.equal(r.seen.parkReached, false);
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_confirm");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assert.equal(r.flight.keepGuardedInventoryOpen, true);
  assertNoCaptureNoTerminal(r);
});

it("a latch set after a successful confirmation is refused at wall-capture admission", async t => {
  const r = await latchScenario(t, { latchBeforePark: true });
  assert.equal(r.seen.confirmed, true);
  assert.equal(r.seen.parkReached, true);
  assert.ok(unresolvedError(r.seen.parkThrown), String(r.seen.parkThrown));
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_capture_admission");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assert.equal(r.flight.keepGuardedInventoryOpen, true);
  assertNoCaptureNoTerminal(r);
});

it("a sticky cancel wins over the latched refusal at the seam", async t => {
  const r = await latchScenario(t, { latchBeforeConfirm: true, cancel: true });
  assert.ok(isNamed(r.seen.confirmThrown, "RetainedRecoveryCancelled"), String(r.seen.confirmThrown));
  assert.equal(r.seen.parkReached, false);
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assertNoCaptureNoTerminal(r);
});

it("a latch set by the in-flight running report is refused after the confirmation (loop arm)", async t => {
  const r = await latchScenario(t, { latchDuringReport: true });
  assert.ok(unresolvedError(r.seen.confirmThrown), String(r.seen.confirmThrown));
  assert.equal(r.seen.confirmed, false);
  assert.equal(r.seen.parkReached, false);
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_confirm");
  assertNoCaptureNoTerminal(r);
});

it("a latch set by the in-flight flagged running report is refused after the confirmation (latch arm)", async t => {
  const r = await latchScenario(t, { latchDuringReport: true, armLatch: true });
  assert.ok(unresolvedError(r.seen.confirmThrown), String(r.seen.confirmThrown));
  assert.equal(r.seen.confirmed, false);
  assert.equal(r.seen.parkReached, false);
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_confirm");
  assertNoCaptureNoTerminal(r);
});

it("a sticky cancel wins over the latched refusal at wall-capture admission", async t => {
  const r = await latchScenario(t, { latchBeforePark: true, cancelBeforePark: true });
  assert.equal(r.seen.confirmed, true);
  assert.equal(r.seen.parkReached, true);
  assert.ok(isNamed(r.seen.parkThrown, "RetainedRecoveryCancelled"), String(r.seen.parkThrown));
  // The cancel stop is thrown before the admission retention records its site.
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "dispatch_entry");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assertNoCaptureNoTerminal(r);
});

it("a latch set while parkForWall waits in the sink gate queue is refused at admission", async t => {
  const r = await latchScenario(t, { queueWait: true });
  assert.equal(r.seen.confirmed, true);
  assert.ok(unresolvedError(r.seen.parkThrown), String(r.seen.parkThrown));
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_capture_admission");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assertNoCaptureNoTerminal(r);
});

it("an owner now pause keeps precedence over the latched refusal at wall-capture admission", async t => {
  const r = await latchScenario(t, { ownerPauseBeforePark: true });
  assert.equal(r.seen.confirmed, true);
  assert.ok(r.seen.parkThrown instanceof PauseNowSignal, String(r.seen.parkThrown));
  // The pause stop is thrown before the admission retention records its own site; the earlier seam site stays.
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "dispatch_entry");
  assertNoCaptureNoTerminal(r);
});

it("under a wall trip the latched refusal is still refused at wall-capture admission (the trip does not preempt)", async t => {
  const r = await latchScenario(t, { wallTripBeforePark: true });
  assert.equal(r.seen.confirmed, true);
  assert.equal(r.seen.parkReached, true);
  assert.ok(unresolvedError(r.seen.parkThrown), String(r.seen.parkThrown));
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "wall_capture_admission");
  assert.equal(r.flight.preserveRecoveryClone, true);
  assert.equal(r.flight.preserveSession, true);
  assertNoCaptureNoTerminal(r);
});

it("a stale claim keeps precedence over the latched refusal at wall-capture admission", async t => {
  const r = await latchScenario(t, { staleClaimBeforePark: true });
  assert.equal(r.seen.confirmed, true);
  assert.equal(r.seen.parkReached, true);
  assert.ok(r.seen.parkThrown instanceof StaleClaimError, String(r.seen.parkThrown));
  assert.equal(r.flight.terminalUnresolved?.retainedAt, "dispatch_entry");
  assertNoCaptureNoTerminal(r);
});
