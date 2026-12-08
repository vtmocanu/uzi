import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { randomUUID } from "node:crypto";
import { nullLogger } from "./helpers.js";
import { PlanRejectedError, type Executor } from "../src/executor.js";
import { Outbox } from "../src/outbox.js";
import { freshClaim, newApi } from "./gate-revision-harness.js";
import { enrollment, proposal, boundedTransport } from "./semantic-coverage-fixture.js";
import { semanticServer } from "./semantic-server-fixture.js";
import { codexRig, FakeCodexExecutor, commitInTree, enabledRecovery, installRecoveryRootCleanup, spyCustodySettle } from "./runner-codex-sinks-fixture.js";
import { makeRecoveryCoordinator, FakeRecoveryClient, FakeRecoveryGit } from "./codex-reap-fixture.js";
import { PlanExpiryStoppedError, RunRunner } from "../src/runner.js";
import { SteeringChannel } from "../src/steering.js";
import type { PlanVerdict } from "../src/steering.js";
import type { PlanExpiryScript } from "./fake-api.js";
import {
  api,
  client,
  fakeGitlab,
  gitlabClaim,
  input,
  installHarness,
  runner,
  runnerWith,
  simulateCommittedWork,
} from "./runner-harness.js";

installHarness();
installRecoveryRootCleanup();

// Issue #5068: an unanswered ordinary plan gate whose approval timer expires ends the run `cancelled` (terminal outcome
// plan_expiry) through the typed `plan_approval_expired` report, not `failed`. Every scenario drives the REAL runner gatePlan
// against the FakeApi's model of the report (feature plan_approval_expiry_v1).

const GEN = 7;
const LINUX_CAPTURE = process.platform !== "linux" && "Linux /proc capture required";
const FEATURES = ["claim_generation_fence", "gate_revision_v1", "plan_approval_expiry_v1"];
const tmpRoots: string[] = [];
afterEach(async () => {
  for (const r of tmpRoots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

/** Advertise the features and (unless `revisions` is false) let the fake answer presentations with a gate revision. */
async function arm(features: string[] = FEATURES, opts: { revisions?: boolean } = {}): Promise<void> {
  api.setRegisterProtocolFeatures(features);
  await client.register("expiry-test", "base");
  api.gateRevisions = opts.revisions ?? true;
}

async function mkOutbox(): Promise<Outbox> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-expiry-"));
  tmpRoots.push(dir);
  const outbox = new Outbox({
    root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024,
    maxBytes: 512 * 1024 * 1024, retentionMs: 7 * 86_400_000,
  });
  await outbox.init();
  return outbox;
}

const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));
const until = async (ready: () => boolean, what: string, ms = 5000): Promise<void> => {
  const stop = Date.now() + ms;
  while (!ready() && Date.now() < stop) await sleep(3);
  assert.ok(ready(), what);
};

interface FlightView {
  steering: { isCancelled(): boolean };
  cancellationBudget?: unknown;
  cancellationCustodyUnknown?: boolean;
  preserveRecoveryClone?: boolean;
  keepGuardedInventoryOpen?: boolean;
  serverPlanExpiry?: boolean;
  planExpiryTerminated?: boolean;
  terminalResolved: boolean;
  heldTerminal?: { status: string };
  prepareTerminalInventory: (pending?: { status?: string }) => Promise<void>;
}

/** Record what the private seams the run reaches see, wrapping (never replacing) them. */
function spy(r: RunRunner): {
  flights: FlightView[]; observations: boolean[]; stops: Array<{ reason: string; handler: unknown }>; inventories: Array<string | undefined>;
} {
  const out = { flights: [] as FlightView[], observations: [] as boolean[], stops: [] as Array<{ reason: string; handler: unknown }>,
    inventories: [] as Array<string | undefined> };
  const priv = r as unknown as Record<string, (...a: unknown[]) => unknown>;
  const observe = priv.observeCancellation!.bind(r);
  priv.observeCancellation = (flight: unknown, planExpiry?: unknown) => {
    const f = flight as FlightView;
    if (!out.flights.includes(f)) {
      out.flights.push(f);
      const inventory = f.prepareTerminalInventory;
      f.prepareTerminalInventory = (pending) => { out.inventories.push(pending?.status); return inventory(pending); };
    }
    out.observations.push(planExpiry === true);
    return observe(flight, planExpiry);
  };
  const retain = priv.retainStoppedSource!.bind(r);
  priv.retainStoppedSource = (flight: unknown, executor: unknown, reason: unknown, handler: unknown) => {
    out.stops.push({ reason: String(reason), handler });
    return retain(flight, executor, reason, handler);
  };
  return out;
}

/** A stub executor presenting one plan gate and acting on its verdict as the real executors do. */
function gateExecutor(seen: PlanVerdict[]): Executor {
  return {
    run: async (ctx) => {
      const v = await ctx.gatePlan!("# PLAN");
      seen.push(v);
      if (v.kind === "reject") throw new PlanRejectedError(v.reason);
      if (v.kind === "cancel") throw new Error("run cancelled");
      return { branch: ctx.branch };
    },
  };
}

const failed = (runId: string) => api.states.filter((s) => s.runId === runId && s.body.status === "failed");
const expiryRequests = (runId: string) => api.planExpiryRequests.filter((s) => s.runId === runId);

describe("RunRunner — plan approval expiry (issue #5068)", () => {
  it("ends an expired ordinary gate as cancelled: one typed report, no failed report, no terminal journal", async () => {
    await arm();
    const outbox = await mkOutbox();
    const { gitlab, calls } = fakeGitlab();
    const claim = gitlabClaim(5101, { claim_generation: GEN });
    const seen: PlanVerdict[] = [];
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 150, outbox });
    const view = spy(r);
    await r.execute(claim);

    const reports = expiryRequests(claim.run_id);
    assert.equal(reports.length, 1, "exactly one expiry report");
    const body = reports[0]!.body;
    assert.equal(body.status, "plan_approval_expired");
    assert.equal(body.claim_generation, GEN);
    assert.deepEqual(body.plan_approval_expiry, { gate_revision: 1 });
    // The fence names the last feed message the fake actually holds, and nothing was posted after it.
    const seqs = api.messages(claim.run_id).map((m) => m.seq);
    assert.ok(seqs.length > 0);
    assert.equal(body.messages_through_seq, Math.max(...seqs));
    assert.deepEqual(failed(claim.run_id), [], "no failed state report");
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false);
    assert.equal(await outbox.readTerminalJournal(claim.run_id, GEN), undefined, "no terminal journal entry");
    assert.deepEqual(api.planExpiryOutcomes.get(claim.run_id),
      { status: "cancelled", stopReason: "plan approval timed out", terminalOutcome: "plan_expiry" });
    assert.equal(seen.length, 1);
    assert.deepEqual(seen[0], { kind: "reject", reason: "plan approval timed out", expiry: { gateRevision: 1 } });
    assert.equal(calls.length, 0, "no MR");
    // Custody follows the reject path: the server-driven cancellation was observed with its provenance and set no owner-cancel flag.
    assert.ok(view.observations.length > 0, "the applied ACK's cancelled status was observed");
    assert.ok(view.observations.every((o) => o), "every cancellation observation carried plan_expiry provenance");
    assert.equal(view.flights.length, 1);
    const flight = view.flights[0]!;
    assert.equal(flight.steering.isCancelled(), false, "the steering is not marked cancelled");
    assert.equal(flight.cancellationBudget, undefined);
    assert.ok(!flight.cancellationCustodyUnknown && !flight.keepGuardedInventoryOpen);
    assert.equal(flight.serverPlanExpiry, true);
    assert.equal(flight.planExpiryTerminated, true);
    assert.equal(flight.terminalResolved, true, "the latch that stops a second failed");
  });

  it("control of the test above: with the typed path unavailable the same gate ends failed", async () => {
    // The api does not advertise the feature, so today's untyped reject is what ends the run.
    await arm(["claim_generation_fence", "gate_revision_v1"]);
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5102, { claim_generation: GEN });
    await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150 }).execute(claim);
    assert.equal(expiryRequests(claim.run_id).length, 0);
    assert.match(failed(claim.run_id)[0]?.body.failure_reason ?? "", /plan approval timed out/);
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false);
  });

  it("marks the held terminal cancelled under held publication v2", async () => {
    await arm();
    client.hasHeldPublicationV2 = () => true;
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5103, { claim_generation: GEN });
    const r = runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150 });
    const view = spy(r);
    await r.execute(claim);
    assert.equal(view.flights[0]?.heldTerminal?.status, "cancelled");
    assert.deepEqual(failed(claim.run_id), []);
  });

  it("prepares the terminal inventory as cancelled, never as failed, when a recovery pass runs", async () => {
    await arm();
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5104, { claim_generation: GEN });
    const { coord, root } = makeRecoveryCoordinator(new FakeRecoveryClient(), new FakeRecoveryGit());
    tmpRoots.push(root);
    const r = runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150, recovery: coord });
    const view = spy(r);
    await r.execute(claim);
    assert.deepEqual(view.inventories, ["cancelled"], `inventories: ${JSON.stringify(view.inventories)}`);
  });

  it("honours an approve routed during the final quiesce cycle: implementation proceeds and no expiry is sent", async () => {
    await arm();
    simulateCommittedWork();
    const { gitlab, calls } = fakeGitlab();
    const claim = gitlabClaim(5105, { claim_generation: GEN });
    const seen: PlanVerdict[] = [];
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 400 });
    const done = r.execute(claim);
    await until(() => api.states.some((s) => s.runId === claim.run_id && s.body.status === "awaiting_approval"), "gate presented");
    // Hold the next poll in flight across the timer: the approve is only read, ACKed and routed after the timer fired.
    const hold = api.holdNextInputGet(claim.run_id, api.inputGets.get(claim.run_id) ?? 0);
    await hold.entered;
    await sleep(550);
    assert.equal(expiryRequests(claim.run_id).length, 0, "the expiry waits for the in-flight poll to settle");
    api.setInputs(claim.run_id, [input("approve_plan")]);
    hold.release();
    await done;

    assert.deepEqual(seen.map((v) => v.kind), ["approve"]);
    assert.equal(expiryRequests(claim.run_id).length, 0, "no expiry is sent for an approved gate");
    assert.ok(api.states.some((s) => s.runId === claim.run_id && s.body.status === "completed"));
    assert.equal(calls.length, 1);
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false);
  });

  it("re-enters the gate after verdict_pending: an approve delivered after resume is implemented", async () => {
    await arm();
    simulateCommittedWork();
    const pending_run_id = randomUUID();
    api.scriptPlanExpiry(pending_run_id, { refuse: "verdict_pending" });
    const { gitlab, calls } = fakeGitlab();
    const claim = gitlabClaim(5106, { claim_generation: GEN, run_id: pending_run_id });
    const seen: PlanVerdict[] = [];
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 150, planExpiryRetryMs: 2000, planExpiryBoundMs: 10_000 });
    const done = r.execute(claim);
    await until(() => expiryRequests(claim.run_id).length >= 1, "first expiry report");
    api.setInputs(claim.run_id, [input("approve_plan")]);
    await done;

    assert.deepEqual(seen.map((v) => v.kind), ["approve"]);
    assert.equal(expiryRequests(claim.run_id).length, 1);
    assert.ok(api.states.some((s) => s.runId === claim.run_id && s.body.status === "completed"));
    assert.equal(calls.length, 1);
    assert.deepEqual(failed(claim.run_id), []);
  });

  it("re-sends a refused expiry every retry interval until it applies", async () => {
    await arm();
    const resend_run_id = randomUUID();
    api.scriptPlanExpiry(resend_run_id, { refuse: "verdict_pending" }, { refuse: "verdict_pending" }, "apply");
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5107, { claim_generation: GEN, run_id: resend_run_id });
    await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 100, planExpiryRetryMs: 40, planExpiryBoundMs: 10_000 }).execute(claim);
    assert.equal(expiryRequests(claim.run_id).length, 3);
    assert.equal(api.planExpiryOutcomes.get(claim.run_id)?.terminalOutcome, "plan_expiry");
    assert.deepEqual(failed(claim.run_id), []);
  });

  it("a clean 400 from an api pod that does not know the state is retried like verdict_pending", async () => {
    await arm();
    const old_pod_run_id = randomUUID();
    api.scriptPlanExpiry(old_pod_run_id, "bad_request", "apply");
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5108, { claim_generation: GEN, run_id: old_pod_run_id });
    await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 100, planExpiryRetryMs: 40, planExpiryBoundMs: 10_000 }).execute(claim);
    assert.equal(expiryRequests(claim.run_id).length, 2);
    assert.equal(api.planExpiryOutcomes.get(claim.run_id)?.status, "cancelled");
    assert.deepEqual(failed(claim.run_id), []);
  });

  it("honours a verdict the gate waiter took in the same tick the timer fired: no expiry is sent", async () => {
    await arm();
    simulateCommittedWork();
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5130, { claim_generation: GEN });
    const seen: PlanVerdict[] = [];
    // The gate wait whose parked waiter was serviced in the instant the timer won: ending it (the abort the runner asks for
    // once the timer fires) resolves it with the approve it had already taken, instead of rejecting.
    const proto = SteeringChannel.prototype as unknown as { awaitGateEvent(epoch: number, signal?: AbortSignal): Promise<PlanVerdict> };
    const real = proto.awaitGateEvent;
    let calls = 0;
    proto.awaitGateEvent = function (this: SteeringChannel, epoch: number, signal?: AbortSignal): Promise<PlanVerdict> {
      if (++calls > 1) return real.call(this, epoch, signal);
      return new Promise((resolve) => {
        signal?.addEventListener("abort", () => resolve({ kind: "approve", selection: { status: "absent" } }), { once: true });
      });
    };
    try {
      await runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 100 }).execute(claim);
    } finally { proto.awaitGateEvent = real; }
    assert.deepEqual(seen.map((v) => v.kind), ["approve"]);
    assert.equal(expiryRequests(claim.run_id).length, 0, "the taken verdict wins over the expiry");
    assert.deepEqual(failed(claim.run_id), []);
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false);
  });

  it("sends no expiry once a retry wait used up the bound: the flight takes the fenced stop (PR #5079 review)", async () => {
    await arm();
    const bound_run_id = randomUUID();
    // The second report would apply: sending it after the bound must not happen.
    api.scriptPlanExpiry(bound_run_id, { refuse: "verdict_pending" }, "apply");
    const { gitlab, calls } = fakeGitlab();
    const claim = gitlabClaim(5131, { claim_generation: GEN, run_id: bound_run_id });
    const seen: PlanVerdict[] = [];
    // retry == bound: the first retry wait runs to the bound exactly.
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 100, planExpiryRetryMs: 300, planExpiryBoundMs: 300 });
    const view = spy(r);
    await r.execute(claim);

    assert.equal(expiryRequests(claim.run_id).length, 1, "no expiry is sent at or after the bound");
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false);
    assert.deepEqual(seen, []);
    assert.deepEqual(failed(claim.run_id), []);
    assert.equal(calls.length, 0);
    assert.deepEqual(view.stops.map((s) => s.reason), ["plan_expiry_stopped"]);
  });

  it("honours a verdict routed in the final quiesce after the last retry wait reached the bound (PR #5079 review)", async () => {
    await arm();
    simulateCommittedWork();
    const last_run_id = randomUUID();
    api.scriptPlanExpiry(last_run_id, { refuse: "verdict_pending" }, "apply");
    const { gitlab, calls } = fakeGitlab();
    const claim = gitlabClaim(5132, { claim_generation: GEN, run_id: last_run_id });
    const seen: PlanVerdict[] = [];
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 100, planExpiryRetryMs: 400, planExpiryBoundMs: 400 });
    const done = r.execute(claim);
    await until(() => expiryRequests(claim.run_id).length >= 1, "first expiry report");
    // Hold the next poll across the end of the last wait: the approve is read, ACKed and routed only after the bound.
    const hold = api.holdNextInputGet(claim.run_id, api.inputGets.get(claim.run_id) ?? 0);
    await hold.entered;
    await sleep(550);
    api.setInputs(claim.run_id, [input("approve_plan")]);
    hold.release();
    await done;

    assert.deepEqual(seen.map((v) => v.kind), ["approve"]);
    assert.equal(expiryRequests(claim.run_id).length, 1, "no expiry after the bound");
    assert.ok(api.states.some((s) => s.runId === claim.run_id && s.body.status === "completed"));
    assert.equal(calls.length, 1);
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false);
  });

  it("owner_verdict then an owner cancel: the run takes the owner-cancel path as today", async () => {
    await arm();
    const owner_run_id = randomUUID();
    api.scriptPlanExpiry(owner_run_id, { refuse: "owner_verdict" });
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5109, { claim_generation: GEN, run_id: owner_run_id });
    const seen: PlanVerdict[] = [];
    const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 150, planExpiryRetryMs: 2000, planExpiryBoundMs: 10_000 });
    const view = spy(r);
    const done = r.execute(claim);
    await until(() => expiryRequests(claim.run_id).length >= 1, "first expiry report");
    api.setInputs(claim.run_id, [input("cancel")]);
    await done;

    assert.deepEqual(seen.map((v) => v.kind), ["cancel"]);
    assert.equal(expiryRequests(claim.run_id).length, 1);
    assert.equal(api.planExpiryOutcomes.has(claim.run_id), false, "the fake never applied the expiry");
    const flight = view.flights[0];
    assert.ok(flight, "the owner cancel was observed");
    assert.equal(flight.steering.isCancelled(), true, "owner-cancel semantics");
    assert.equal(flight.serverPlanExpiry, undefined);
    assert.equal(flight.planExpiryTerminated, undefined);
    assert.ok(view.observations.every((o) => o === false));
    assert.match(failed(claim.run_id)[0]?.body.failure_reason ?? "", /cancel/, "reported through the existing cancel terminal");
  });

  const stops: Array<[string, PlanExpiryScript[], Partial<{ retry: number; bound: number }>, number]> = [
    ["gate_changed", [{ refuse: "gate_changed" }], {}, 1],
    ["expiry_refused", [{ refuse: "expiry_refused" }], {}, 1],
    ["a message-fence miss (messages_pending)", [{ fence: "messages_pending" }], {}, 1],
    ["a message-fence miss (gap_unrecoverable)", [{ fence: "gap_unrecoverable" }], {}, 1],
    ["an uncertain outcome (the connection keeps dropping)", ["drop"], {}, 2],
    ["verdict_pending past the bound", [{ refuse: "verdict_pending" }], { retry: 30, bound: 120 }, 2],
    ["owner_verdict past the bound", [{ refuse: "owner_verdict" }], { retry: 30, bound: 120 }, 2],
    ["a mid-rollout 400 that persists past the bound", ["bad_request"], { retry: 30, bound: 120 }, 2],
  ];
  for (const [name, script, timing, minRequests] of stops) {
    it(`takes a fenced stop on ${name}: no terminal report, no journal, custody retained`, async () => {
      await arm();
      const outbox = await mkOutbox();
      const runId = randomUUID();
      api.scriptPlanExpiry(runId, ...script);
      const { gitlab, calls } = fakeGitlab();
      const claim = gitlabClaim(5110, { claim_generation: GEN, run_id: runId });
      const seen: PlanVerdict[] = [];
      const r = runner(gateExecutor(seen), gitlab, undefined, {
        planApprovalTimeoutMs: 100, outbox, planExpiryRetryMs: timing.retry ?? 2000, planExpiryBoundMs: timing.bound ?? 10_000,
      });
      const view = spy(r);
      await r.execute(claim);

      assert.ok(expiryRequests(runId).length >= minRequests, `requests: ${expiryRequests(runId).length}`);
      assert.deepEqual(seen, [], "the gate never returned a verdict: the flight stopped inside it");
      assert.deepEqual(failed(runId), [], "no failed report");
      assert.equal(api.states.filter((s) => s.runId === runId && s.body.status === "completed").length, 0);
      assert.equal(outbox.hasPendingTerminal(runId, GEN), false);
      assert.equal(await outbox.readTerminalJournal(runId, GEN), undefined, "no terminal journal entry");
      assert.equal(api.planExpiryOutcomes.has(runId), false);
      assert.equal(calls.length, 0);
      assert.equal(view.stops.length, 1, "custody retained once");
      assert.equal(view.stops[0]!.reason, "plan_expiry_stopped");
      assert.deepEqual(view.stops[0]!.handler, { memo: false, stale: true, record: "none" });
    });
  }

  it("a stale claim answer takes the existing stale-claim stop and reports nothing", async () => {
    await arm();
    const stale_run_id = randomUUID();
    api.scriptPlanExpiry(stale_run_id, "stale");
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(5111, { claim_generation: GEN, run_id: stale_run_id });
    const r = runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 100 });
    const view = spy(r);
    await r.execute(claim);
    assert.equal(expiryRequests(claim.run_id).length, 1);
    assert.deepEqual(failed(claim.run_id), []);
    assert.deepEqual(view.stops.map((s) => s.reason), ["stale_claim"]);
  });

  describe("legacy paths keep today's failed run", () => {
    it("without the api feature", async () => {
      await arm(["claim_generation_fence", "gate_revision_v1"]);
      const { gitlab } = fakeGitlab();
      const claim = gitlabClaim(5120, { claim_generation: GEN });
      await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150 }).execute(claim);
      assert.equal(expiryRequests(claim.run_id).length, 0);
      assert.match(failed(claim.run_id)[0]?.body.failure_reason ?? "", /plan approval timed out/);
    });

    it("without negotiated input receipts (an api that consumes inputs on read)", async () => {
      await arm();
      api.legacyConsumeOnRead = true;
      const { gitlab } = fakeGitlab();
      const claim = gitlabClaim(5121, { claim_generation: GEN });
      await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150 }).execute(claim);
      assert.equal(expiryRequests(claim.run_id).length, 0);
      assert.match(failed(claim.run_id)[0]?.body.failure_reason ?? "", /plan approval timed out/);
    });

    it("without a presented gate revision", async () => {
      await arm(FEATURES, { revisions: false });
      const { gitlab } = fakeGitlab();
      const claim = gitlabClaim(5122, { claim_generation: GEN });
      await runner(gateExecutor([]), gitlab, undefined, { planApprovalTimeoutMs: 150 }).execute(claim);
      assert.equal(expiryRequests(claim.run_id).length, 0);
      assert.match(failed(claim.run_id)[0]?.body.failure_reason ?? "", /plan approval timed out/);
    });
  });

  describe("server-driven custody", () => {
    /** The seam under test is the runner's reader of the server's cancelled outcomes; its flight is a stand-in
     *  that records what an owner-cancel observation would have done. */
    function standIn(runId: string): { flight: FlightView & Record<string, unknown>; marked: () => number; aborts: () => number } {
      let marked = 0;
      let aborts = 0;
      const cancel = new AbortController();
      const flight = {
        runId, claimGeneration: GEN, cancel, cancellationBudget: undefined,
        steering: { isCancelled: () => marked > 0, markCancelled: () => { marked++; }, abortLifecycle: () => { aborts++; } },
      } as unknown as FlightView & Record<string, unknown>;
      return { flight, marked: () => marked, aborts: () => aborts };
    }
    const reader = (r: RunRunner) => r as unknown as {
      getObservedRunOwnership(flight: unknown): Promise<{ status: string; plan_expired?: boolean }>;
    };

    it("an ownership read with plan_expired is inert: no steering cancel, no abort, no owner-cancel custody flag", async () => {
      await arm();
      const runId = randomUUID();
      api.setOwnershipStatus(runId, "cancelled", GEN);
      api.planExpiryOutcomes.set(runId, { status: "cancelled", stopReason: "plan approval timed out", terminalOutcome: "plan_expiry" });
      const { flight, marked, aborts } = standIn(runId);
      const own = await reader(runner(gateExecutor([]), fakeGitlab().gitlab)).getObservedRunOwnership(flight);
      assert.equal(own.plan_expired, true);
      assert.equal(marked(), 0);
      assert.equal(aborts(), 0);
      assert.equal(flight.cancel instanceof AbortController && (flight.cancel as AbortController).signal.aborted, false);
      assert.equal(flight.cancellationCustodyUnknown, undefined);
      assert.equal(flight.serverPlanExpiry, true);
    });

    it("the control: a cancelled ownership read without plan_expired observes an owner cancel as today", async () => {
      await arm();
      const runId = randomUUID();
      api.setOwnershipStatus(runId, "cancelled", GEN);
      const { flight, marked, aborts } = standIn(runId);
      const own = await reader(runner(gateExecutor([]), fakeGitlab().gitlab)).getObservedRunOwnership(flight);
      assert.equal(own.plan_expired, undefined);
      assert.equal(marked(), 1);
      assert.equal(aborts(), 1);
      assert.equal(flight.serverPlanExpiry, undefined);
    });

    it("the provenance is sticky: a later bare observation after a server-confirmed plan_expiry stays inert", async () => {
      await arm();
      const { flight, marked, aborts } = standIn(randomUUID());
      const r = runner(gateExecutor([]), fakeGitlab().gitlab) as unknown as { observeCancellation(f: unknown, planExpiry?: boolean): unknown };
      r.observeCancellation(flight, true);
      r.observeCancellation(flight);
      assert.equal(flight.serverPlanExpiry, true);
      assert.equal(marked(), 0, "no markCancelled");
      assert.equal(aborts(), 0, "no lifecycle abort");
      assert.equal((flight.cancel as AbortController).signal.aborted, false, "no cancel abort");
      assert.equal(flight.cancellationBudget, undefined, "no maintenance budget attached");
    });

    it("the client reads terminal_outcome off /inputs and plan_expired off the ownership probe, and ignores an unknown outcome", async () => {
      await arm();
      const cRun = randomUUID();
      api.armTerminalCancelledInputs(cRun, GEN, "plan_expiry");
      assert.equal((await client.getInputs(cRun, GEN)).terminalOutcome, "plan_expiry");
      api.armTerminalCancelledInputs(cRun, GEN, "owner_cancel");
      assert.equal((await client.getInputs(cRun, GEN)).terminalOutcome, "owner_cancel");
      api.armTerminalCancelledInputs(cRun, GEN);
      assert.equal((await client.getInputs(cRun, GEN)).terminalOutcome, undefined);
      api.armTerminalCancelledInputs(cRun, GEN, "something_else");
      assert.equal((await client.getInputs(cRun, GEN)).terminalOutcome, undefined);
      api.setOwnershipStatus(cRun, "cancelled", GEN);
      assert.equal((await client.getRunOwnership(cRun)).plan_expired, undefined);
      api.planExpiryOutcomes.set(cRun, { status: "cancelled", stopReason: "x", terminalOutcome: "plan_expiry" });
      assert.equal((await client.getRunOwnership(cRun)).plan_expired, true);
    });
  });


  describe("checked and semantic human gates expire like any ordinary approval wait", () => {
    /** The checked-transport api of the cross-check suites, with the expiry feature added to what they negotiate. */
    function checkedApi(): void {
      newApi();
      api.checkedTransport = true;
      api.usageHandler = () => ({ status: 200, body: {} });
      client.protocolFeatures = [...client.protocolFeatures, "plan_approval_expiry_v1"];
    }

    it("a forced cross-check human gate (revisions exhausted) ends cancelled, with no failed report", { skip: LINUX_CAPTURE }, async () => {
      checkedApi();
      const c = freshClaim(2, { kind: "issue", auto_approve: true, plan_cross_check_required: true });
      api.crossCheckLatestHandler = () => ({ status: 200, body: {
        result: "latest", round: 3, candidate_generation: 1, automatic_revision_limit: 2, automatic_rounds_enabled: true,
        next_round: null, next_round_eligible: false, fallback_reason: "revisions_exhausted",
      } });
      api.crossCheckHandler = () => { throw new Error("must never submit"); };
      const seen: PlanVerdict[] = [];
      const { gitlab } = fakeGitlab();
      const r = runner(gateExecutor(seen), gitlab, undefined, { planApprovalTimeoutMs: 200,
        planCrossCheckTiming: { preparationMs: 100, backoffMs: [1, 2] as const, requestMs: 100, pollMs: 5 } });
      const view = spy(r);
      await r.execute(c);

      const gate = api.states.find((s) => s.runId === c.run_id && s.body.status === "awaiting_approval")!.body as { plan_cross_check_gate_reason?: string };
      assert.equal(gate.plan_cross_check_gate_reason, "revisions_exhausted", "the forced gate is what expired");
      assert.equal(expiryRequests(c.run_id).length, 1);
      assert.deepEqual(expiryRequests(c.run_id)[0]!.body.plan_approval_expiry, { gate_revision: 1 });
      assert.deepEqual(failed(c.run_id), []);
      assert.deepEqual(seen.map((v) => v.kind), ["reject"]);
      assert.deepEqual(api.planExpiryOutcomes.get(c.run_id)?.terminalOutcome, "plan_expiry");
      assert.equal(view.flights[0]?.steering.isCancelled(), false);
    });

    it("a semantic human gate ends cancelled, with no failed report", { skip: LINUX_CAPTURE }, async () => {
      checkedApi();
      const { git } = await import("./runner-harness.js");
      git.capturePlanningDiff = async () => Buffer.from("");
      const c = freshClaim(1, { kind: "issue", auto_approve: false, issue_description: "Implement A", semantic_planning: enrollment });
      const events: string[] = [];
      const server = semanticServer(client, events);
      api.stateAckWire = (body, run) => {
        if (body.status !== "awaiting_approval") return undefined;
        const ack = server.gateAck(body.claim_generation!, api.gateResumeFields(String(run.id)).resume_gate_revision!, body.semantic_park);
        return { status: 200, body: { run, ...ack } };
      };
      const transport = await boundedTransport("claude", server.report, events);
      const p = proposal();
      p.criteria[0]!.citations[0]!.source_id = "issue:" + c.issue_iid;
      const seen: PlanVerdict[] = [];
      const exec: Executor = { run: async (ctx) => {
        const v = await ctx.gatePlan!("Implement A", [{ id: "m1", title: "A" }], undefined, undefined, p);
        seen.push(v);
        if (v.kind === "reject") throw new PlanRejectedError(v.reason);
        return { branch: ctx.branch };
      } };
      await runner(exec, fakeGitlab().gitlab, undefined, { semanticCoverageTestTransport: transport, planApprovalTimeoutMs: 200 }).execute(c);

      assert.equal(expiryRequests(c.run_id).length, 1, JSON.stringify(api.states.map((s) => s.body.status)));
      assert.deepEqual(failed(c.run_id), []);
      assert.deepEqual(seen.map((v) => v.kind), ["reject"]);
      assert.equal(api.planExpiryOutcomes.get(c.run_id)?.terminalOutcome, "plan_expiry");
    });
  });


  describe("Codex flights settle custody credential-free after an applied expiry", () => {
    interface Opts {
      authMode: "subscription" | "api_key";
      via: "expiry" | "reject";
      settle?: "incomplete";
      blockQuiesce?: boolean;
      script?: PlanExpiryScript[];
      approveAfterRefusal?: boolean;
      iid?: number;
      claude?: boolean;
    }
    /** One Codex-bound flight (the real Codex execution safety over a recovery-enabled runner). The fake credential client
     *  refuses a reconcile once the run is terminal, as the api does for a status outside codexActivelyClaimedStatuses. */
    async function codexRun(o: Opts) {
      await arm();
      simulateCommittedWork();
      const runId = randomUUID();
      if (o.script) api.scriptPlanExpiry(runId, ...o.script);
      const rig = codexRig({ authMode: o.authMode, refuseReconcile: () => api.planExpiryOutcomes.has(runId) });
      let settles = 0;
      const settle = async (ms: number) => {
        settles++;
        return o.settle === "incomplete"
          ? { kind: "incomplete" as const, errors: [{ category: "protocol" as const, message: "settle unconfirmed" }] }
          : rig.settle(ms);
      };
      const seen: PlanVerdict[] = [];
      const behavior = async (ctx: Parameters<Executor["run"]>[0]) => {
        commitInTree(ctx.worktreePath, "WORK.txt", "work before the gate\n");
        const v = await ctx.gatePlan!("# PLAN");
        seen.push(v);
        if (v.kind === "reject") throw new PlanRejectedError(v.reason);
        return { branch: ctx.branch };
      };
      const exec: Executor = o.claude ? { run: behavior } : new FakeCodexExecutor(rig.safety, behavior, settle, rig.capture);
      const { coord, archive } = enabledRecovery();
      const { gitlab } = fakeGitlab();
      const claim = gitlabClaim(o.iid ?? 5200, { claim_generation: GEN, run_id: runId });
      const r = runnerWith(() => ({ executor: exec }), gitlab, undefined, nullLogger(), {
        planApprovalTimeoutMs: o.via === "expiry" ? 150 : 0, recovery: coord, recoveryRetryMs: 5, planExpiryRetryMs: 2000, planExpiryBoundMs: 10_000,
      });
      const view = spy(r);
      let quiesces = 0;
      const priv = r as unknown as Record<string, (...a: unknown[]) => unknown>;
      const quiesce = priv.quiesceRun!.bind(r);
      priv.quiesceRun = (flight: unknown, executor: unknown, opts: unknown) => {
        if ((opts as { site?: string } | undefined)?.site !== "plan_expiry_terminal") return quiesce(flight, executor, opts);
        quiesces++;
        return o.blockQuiesce
          ? { blocked: true, outcome: { process: { state: "unverified", processes: [], killed: [], detail: "test block" },
              docker: { state: "not_wired", removed: [], detail: "" } } }
          : quiesce(flight, executor, opts);
      };
      const custody = spyCustodySettle(r);
      const done = r.execute(claim);
      if (o.via === "reject") api.setInputs(runId, [input("reject_plan", "no")]);
      if (o.approveAfterRefusal) {
        await until(() => expiryRequests(runId).length >= 1, "first expiry report");
        api.setInputs(runId, [input("approve_plan")]);
      }
      await done;
      return { runId, rig, archive, view, seen, custody, settles: () => settles, quiesces: () => quiesces };
    }

    for (const authMode of ["subscription", "api_key"] as const) {
      it(`${authMode}: an applied expiry makes no credential call after the ACK and settles custody`, { skip: LINUX_CAPTURE }, async () => {
        const x = await codexRun({ authMode, via: "expiry" });
        assert.equal(api.planExpiryOutcomes.get(x.runId)?.terminalOutcome, "plan_expiry");
        assert.deepEqual(failed(x.runId), []);
        assert.equal(x.rig.refreshCalls() + x.rig.releaseCalls(), 0, "no refreshCodex or releaseCodex at all");
        assert.deepEqual(x.rig.boundaries, [], "no withBoundary after the ACK");
        assert.equal(x.settles(), 1, "the credential-free settle ran once");
        assert.equal(x.quiesces(), 1, "the quiesce proof ran once");
        assert.ok(x.custody() >= 1, "the custody settle ran");
        const released = x.archive.releaseCalls.length + x.archive.uploadCalls.length;
        assert.ok(released >= 1, `custody released or archived, not retained; release=${x.archive.releaseCalls.length} upload=${x.archive.uploadCalls.length}`);
        assert.equal(x.view.flights[0]?.preserveRecoveryClone, false, "the clone is not preserved: custody settled");
      });
    }

    const hold = (x: Awaited<ReturnType<typeof codexRun>>) => ({
      released: x.archive.releaseCalls.length, archived: x.archive.uploadCalls.length, custody: x.custody() >= 1,
    });

    it("differential: the same Codex fixture ends with the same recovery-hold disposition on an untyped reject as on an expiry", { skip: LINUX_CAPTURE }, async () => {
      const viaReject = await codexRun({ authMode: "subscription", via: "reject", iid: 5201 });
      assert.equal(failed(viaReject.runId).length, 1, "the untyped reject reports failed");
      const viaExpiry = await codexRun({ authMode: "subscription", via: "expiry", iid: 5202 });
      assert.deepEqual(failed(viaExpiry.runId), []);
      assert.ok(hold(viaReject).released + hold(viaReject).archived >= 1, "the reject settles its hold");
      assert.deepEqual(hold(viaExpiry), hold(viaReject));
    });

    it("an incomplete credential-free settle retains the hold and preserves the clone", { skip: LINUX_CAPTURE }, async () => {
      const x = await codexRun({ authMode: "subscription", via: "expiry", settle: "incomplete", iid: 5203 });
      assert.equal(x.settles(), 1);
      assert.equal(x.quiesces(), 0, "no quiesce after an incomplete settle");
      assert.deepEqual(hold(x), { released: 0, archived: 0, custody: false });
      assert.equal(x.view.flights[0]?.preserveRecoveryClone, true);
      assert.deepEqual(failed(x.runId), []);
      assert.equal(x.rig.refreshCalls() + x.rig.releaseCalls(), 0);
    });

    it("a blocked quiesce retains the hold and preserves the clone", { skip: LINUX_CAPTURE }, async () => {
      const x = await codexRun({ authMode: "api_key", via: "expiry", blockQuiesce: true, iid: 5204 });
      assert.equal(x.settles(), 1);
      assert.equal(x.quiesces(), 1);
      assert.deepEqual(hold(x), { released: 0, archived: 0, custody: false });
      assert.equal(x.view.flights[0]?.preserveRecoveryClone, true);
      assert.deepEqual(failed(x.runId), []);
    });

    it("a refused expiry runs no credential-free settle, and a later approve still runs normally", { skip: LINUX_CAPTURE }, async () => {
      const x = await codexRun({ authMode: "subscription", via: "expiry", script: [{ refuse: "verdict_pending" }], approveAfterRefusal: true, iid: 5205 });
      assert.deepEqual(x.seen.map((v) => v.kind), ["approve"]);
      assert.equal(x.settles(), 0);
      assert.equal(x.quiesces(), 0);
      assert.equal(api.planExpiryOutcomes.has(x.runId), false);
      assert.deepEqual(failed(x.runId), []);
      assert.ok(api.states.some((s) => s.runId === x.runId && s.body.status === "completed"));
    });

    it("guard: a Claude flight with an applied expiry still settles custody as on reject, through the ordinary reap", { skip: LINUX_CAPTURE }, async () => {
      const viaReject = await codexRun({ authMode: "subscription", via: "reject", claude: true, iid: 5206 });
      const viaExpiry = await codexRun({ authMode: "subscription", via: "expiry", claude: true, iid: 5207 });
      assert.deepEqual(failed(viaExpiry.runId), []);
      assert.equal(viaExpiry.settles() + viaExpiry.quiesces(), 0, "the credential-free expiry proof is for Codex flights only");
      assert.ok(hold(viaExpiry).released + hold(viaExpiry).archived >= 1);
      assert.deepEqual(hold(viaExpiry), hold(viaReject));
    });
  });

  it("exports the typed stop the gate throws", () => {
    assert.equal(new PlanExpiryStoppedError("gate_changed").message, "plan approval expiry stopped (gate_changed)");
  });
});
