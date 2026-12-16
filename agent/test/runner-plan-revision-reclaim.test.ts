import assert from "node:assert/strict";
import { afterEach, it } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { getEventListeners } from "node:events";
import { api, client, fakeGitlab, installHarness, runner } from "./runner-harness.js";
import { feed, freshClaim, gates, newApi, row, send, statuses, until } from "./gate-revision-harness.js";
import { HOLD_ID, PRESENTATION, REPO_ID, REVISION, handoffRig, listedPhase, offerClaimed, shutdownRigs, wires } from "./retained-handoff-rig.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { waitForTestEvent } from "./helpers.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { RunContext } from "../src/executor.js";
import { retainedHandoffReport } from "../src/retained-handoff.js";
import type { RunnerOptions } from "../src/runner.js";
import type { TestContext } from "node:test";
import { CredentialSwitchSignal, PauseNowSignal, SteeringChannel } from "../src/steering.js";
import { DiskParkSignal } from "../src/cache-cap.js";
import { DataVolumeFullError } from "../src/disk-full.js";
import { TransientRecoveryError } from "../src/sdk-executor.js";
import { CustodyFenceRefusal } from "../src/custody-authority.js";

afterEach(shutdownRigs);
installHarness();
const SOURCE = "# Source R";
const REVISED = "# Successor J";
const CODEX_SUCCESSOR = "# Codex successor plan";
function barrier() {
  let release!: () => void;
  return { promise: new Promise<void>(resolve => { release = resolve; }), release: () => release() };
}

// These are serial worker flights. They exercise existing resume fields, not a
// durable retry checkpoint, exactly-once provider execution, or lifetime allowance.
for (const harness of ["claude", "codex"] as const) {
  for (const stage of ["expired", "J queued", "J publication uncommitted", "J committed before ACK"] as const) {
    it(harness === "codex" && stage === "expired"
      ? "reclaim codex: expired pending revise replays the persisted plan once at zero wall and is not reapplied"
      : `reclaim ${harness}: loss at ${stage}`, async t => {
      newApi();
      api.planRevisionRetries = true;
      client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
      const old = providerFixture(harness, n => n === 1 ? { plan: SOURCE }
        : n <= 9 ? { failure: true } : { plan: REVISED });
      const claim = freshClaim(1, { config: { plan_max_revisions: 5 },
        ...(harness === "codex" ? { secrets: { forge_pat: "fixture-forge-pat", codex: old.credential } } : {}) });
      const id = claim.run_id;
      const hold = barrier();
      const arrived = barrier();
      const nextRevision = barrier();
      const nextRevisionBlocked = barrier();
      const appliedReceipt = barrier();
      let restore = () => {};
      const oldFlight = runner(old.executor, fakeGitlab().gitlab, undefined, {
        planRevisionRetryPolicy: { random: () => 0, sleep: async (ms, signal) => {
          signal.throwIfAborted();
          // Only the live expiry polling tick uses a timer; 5/10/20s
          // automatic backoffs are injected and consume no wall-clock seconds.
          if (old.starts.length >= 9) await delay(ms, undefined, { signal });
        } },
      });
      const oldDone = oldFlight.execute(claim);
      let nextFlight: ReturnType<typeof runner> | undefined;
      let nextDone: Promise<void> | undefined;
      try {
        assert.ok(await until(() => gates(id).length === 1), "source persisted");
        const source = api.gateOf(id);
        const [i] = send(id, row("revise_plan", "old I"));
        assert.ok(await until(() => feed(id).some(t => t.includes("retry allowance exhausted"))));
        assert.equal(old.starts.length, 9, "real inner retries and all three redrives exhausted");
        assert.equal(api.isApplied(id, i!.id), false);
        let j: ReturnType<typeof row> | undefined;
        if (stage === "J publication uncommitted") {
          restore = api.dropStatesWhen(id, body => {
            if (body.plan_md !== REVISED) return false;
            arrived.release();
            return true;
          }, hold.promise);
        } else if (stage === "J committed before ACK") {
          api.afterPersistState(id, body => {
            if (body.plan_md !== REVISED) return false;
            arrived.release();
            return true;
          }, hold.promise);
        }
        if (stage !== "expired") [j] = send(id, row("revise_plan", "old J"));
        if (stage === "J publication uncommitted" || stage === "J committed before ACK") {
          assert.ok(await until(() => old.starts.length === 10), "J taken by real driver");
          let reached = false;
          void arrived.promise.then(() => { reached = true; });
          assert.ok(await until(() => reached), "J report reached persistence seam");
        }
        // J queued is stopped synchronously after enqueue, before another poll
        // can take it. Held HTTP seams are released on shutdown so cleanup drains.
        oldFlight.shutdown();
        hold.release();
        await oldDone;
        if (stage === "J queued") assert.equal(old.starts.length, 9);
        const committed = stage === "J committed before ACK";
        if (harness === "codex") assert.ok(old.starts.every(s => s.threadId === "th-revision"), "all retry and replacement turns keep the returned thread identity");
        if (!committed) {
          assert.equal(gates(id).some(g => g.plan_md === REVISED), false, "unknown/uncommitted publication produces no successful plan report");
          assert.equal(api.inputReceiptCalls.some(c => c.kind === "applied" && c.ids.includes(i!.id)), false, "no false successful revision receipt before reclaim");
        }
        assert.equal(api.isApplied(id, i!.id), committed);
        if (j) assert.equal(api.isApplied(id, j.id), committed);
        assert.equal(api.isInputSuperseded(id, i!.id), committed);
        assert.equal(api.gateOf(id).revision, committed ? source.revision + 1 : source.revision);
        restore();

        const persisted = committed ? REVISED : SOURCE;
        const zeroWallReclaim = harness === "codex" && stage === "expired";
        const firstSuccessorState = api.states.length;
        let ranBeforeRevision = false;
        let revisedGateVisibleAtApply: boolean | undefined;
        const retryBackoffs: number[] = [];
        const successor = providerFixture(harness, attempt => {
          if (zeroWallReclaim && attempt === 1) {
            ranBeforeRevision = api.states.slice(firstSuccessorState).some(state => state.runId === id &&
              state.body.status === "running" && state.body.claim_generation === 2);
            return { ask: true };
          }
          if (zeroWallReclaim && attempt <= 3) return { failure: true };
          return harness === "claude" ? { failure: true } : { plan: CODEX_SUCCESSOR };
        }, false, zeroWallReclaim ? { deps: { wallMs: 0, transientRetryMax: 2, transientBackoffBaseMs: 100 } } : {});
        if (zeroWallReclaim) {
          // Record the real retry driver's requested delays. The executor test advances
          // the backoff clock separately, so this flight needs no timed retry sleeps.
          const delays = successor.executor as unknown as {
            transientBackoff(context: RunContext, pause: unknown, wall: unknown, delayMs: number): Promise<void>;
          };
          t.mock.method(delays, "transientBackoff", async (_ctx: RunContext, _pause: unknown, _wall: unknown, delayMs: number) => {
            retryBackoffs.push(delayMs);
          });
        }
        if (harness === "claude" && !committed) {
          const run = successor.executor.run.bind(successor.executor);
          t.mock.method(successor.executor, "run", (ctx: RunContext) => run({
            ...ctx,
            beforePlanRevisionTurn: async () => {
              // After I exhausts its fresh allowance, queued J may immediately
              // start. Hold that next turn while inspecting I's eight starts.
              if (successor.starts.length >= 8) {
                nextRevisionBlocked.release();
                await nextRevision.promise;
              }
              await ctx.beforePlanRevisionTurn?.();
            },
          }));
        }
        api.setInputClaimGeneration(id, 2);
        if (zeroWallReclaim) {
          api.modelCrossCheckRunningRule = true;
          api.modelOrdinaryRunningRule = true;
          api.onState(id, body => {
            if (body.status === "awaiting_input" && body.claim_generation === 2) api.setOwnershipStatus(id, "awaiting_input", 2);
          });
        }
        api.setOwnershipStatus(id, zeroWallReclaim ? "claimed" : "awaiting_approval", 2);
        const resumed: ClaimResponse = { ...claim, claim_generation: 2,
          last_seq: Math.max(0, ...api.messages(id).map(m => m.seq)),
          resume_phase: "awaiting_approval", plan_md: persisted, plan_source: "agent", plan_approved: false,
          resume_plan_at: api.resumePlanAt(id), ...api.gateResumeFields(id),
        };
        const before = gates(id).length;
        const receiptStart = api.inputReceiptCalls.length;
        const waits: number[] = [];
        if (harness === "codex" && stage === "expired") {
          // Publishing the gate and applying its input are separate requests. Observe
          // the revision receipt's own acknowledgement, apart from the answer's receipt.
          const apply = client.applyInputs.bind(client);
          t.mock.method(client, "applyInputs", async (...args: Parameters<typeof apply>) => {
            const appliesRevision = args[0] === id && args[2] === 2 && args[1].includes(i!.id);
            if (appliesRevision) revisedGateVisibleAtApply ??= gates(id).slice(before).some(gate =>
              gate.plan_md === CODEX_SUCCESSOR && gate.claim_generation === 2);
            const receipt = await apply(...args);
            if (appliesRevision && receipt.active && receipt.inputs.some(input => input.id === i!.id)) appliedReceipt.release();
            return receipt;
          });
        }
        nextFlight = runner(successor.executor, fakeGitlab().gitlab, undefined, {
          planRevisionRetryPolicy: { random: () => 0, sleep: async (ms, signal) => {
            signal.throwIfAborted();
            if (successor.starts.length >= 8) await delay(ms, undefined, { signal });
            else waits.push(ms);
          } },
        });
        nextDone = nextFlight.execute(resumed);
        if (zeroWallReclaim) {
          const findQuestion = () => api.states.slice(firstSuccessorState).find(state => state.runId === id && state.body.status === "awaiting_input");
          assert.ok(await until(() => findQuestion() !== undefined), "the reclaimed revision asked for clarification at zero wall");
          const questionId = findQuestion()?.body.open_question_id;
          assert.ok(questionId);
          assert.equal(successor.starts.length, 1);
          assert.equal(api.wallParkRequests.length, 0);
          const [answer] = send(id, row("answer", JSON.stringify({ question_id: questionId, answers: ["use the staging database"] })));
          assert.ok(await until(() => api.isApplied(id, answer!.id)), "the clarification answer applied");
        }
        if (harness === "claude" && !committed) {
          assert.ok(await until(() => successor.starts.length === 8), "new claim gets a fresh three-redrive allowance");
          assert.ok(await until(() => feed(id).some(t => t.includes("generation 2,") && t.includes("retry allowance exhausted"))));
          if (j) await nextRevisionBlocked.promise;
          assert.equal(successor.starts.length, 8, "inspect only I's completed allowance before J can start");
          assert.ok(successor.starts.every(s => s.prompt.includes("old I")), "FIFO replay starts I, not reconstructed J flight");
          assert.ok(successor.starts.every(s => !s.prompt.includes("old J")));
          assert.equal(waits.reduce((a, b) => a + b, 0), 35000);
          assert.equal(api.isApplied(id, i!.id), false);
          if (j) assert.equal(api.isApplied(id, j.id), false);
          assert.equal(api.isInputSuperseded(id, i!.id), false);
          assert.equal(api.gateOf(id).revision, source.revision, "replay stays on source R");
          assert.ok(gates(id).slice(before).every(g => g.claim_generation === 2 && g.expected_gate_revision === source.revision));
        } else {
          assert.ok(await until(() => gates(id).length > before),
            `successor presents a gate (starts=${successor.starts.length}, states=${statuses(id).join(",")})`);
          const publication = gates(id).at(-1)!;
          assert.equal(publication.claim_generation, 2);
          assert.equal(publication.plan_md, harness === "codex" ? CODEX_SUCCESSOR : REVISED);
          assert.equal(publication.revision_input_id, undefined);
          assert.equal(publication.superseded_revision_input_ids, undefined, "no reconstructed predecessors");
          if (harness === "codex") {
            assert.equal(successor.starts.length, zeroWallReclaim ? 4 : 1);
            assert.ok(successor.starts.every(start => start.threadId === "th-revision"), "turn/start uses the provider thread identity");
            if (stage === "expired") {
              assert.ok(ranBeforeRevision, "the reclaimed revision reported running before provider dispatch");
              assert.equal(api.wallParkRequests.length, 0, "the reclaimed owner revision runs at zero local wall");
              assert.match(successor.starts[1]!.prompt, /use the staging database/);
              assert.ok(successor.starts.slice(2).every(start => start.prompt === successor.starts[1]!.prompt),
                "both transient retries keep the answered prompt");
              assert.deepEqual(retryBackoffs, [100, 200], "the retry driver requests base times the attempt number");
              const prompt = successor.starts[0]!.prompt;
              assert.ok(prompt.includes(SOURCE), "the revision uses the persisted source plan");
              assert.equal(prompt.split("old I").length - 1, 1, "pending feedback is replayed exactly once");
              await waitForTestEvent(appliedReceipt.promise, "reclaimed revise APPLIED receipt");
              assert.equal(revisedGateVisibleAtApply, true, "the revised gate was persisted before the worker sent APPLIED");
              assert.equal(api.isApplied(id, i!.id), true, "the persisted revised plan applies the pending input");
              assert.equal(api.isInputSuperseded(id, i!.id), false, "replay is application, not stale disposal");
              assert.equal(feed(id).some(t => /ignored.*re-send/.test(t)), false, "replayed feedback needs no re-send notice");
              assert.equal(api.inputReceiptCalls.filter(c => c.kind === "applied" && c.ids.includes(i!.id)).length, 1);
            } else if (!committed) {
              assert.ok(await until(() => feed(id).some(t => /ignored.*re-send/.test(t))), "old feedback needs resending");
              // Generic stale APPLIED disposal is not a revision persistence receipt.
              assert.equal(api.isInputSuperseded(id, i!.id), false);
              if (j) assert.equal(api.isInputSuperseded(id, j.id), false);
            }
          } else assert.equal(successor.starts.length, 0, "committed plan is re-presented without provider work");
        }
        assert.equal(api.humanPlanApproved(id), false);
        const [staleApproval] = send(id, row("approve_plan", null, { gate_binding: "bound", gate_revision: 999 }));
        assert.ok(await until(() => api.isAcked(id, staleApproval!.id)));
        assert.equal(api.isApplied(id, staleApproval!.id), false);
        assert.equal(api.humanPlanApproved(id), false);
        assert.ok(api.inputReceiptCalls.slice(receiptStart).every(c => c.generation === 2), "reclaim input receipts use current generation");
        if (committed) {
          assert.ok(api.isApplied(id, i!.id) && api.isApplied(id, j!.id));
          assert.ok(api.isInputSuperseded(id, i!.id));
          assert.equal(api.isInputSuperseded(id, j!.id), false);
        }
        if (harness === "codex" && stage === "expired") {
          // Lose the successor after its revised plan and receipt are durable. A further
          // admitted claim may plan afresh without a session, but must not replay applied I.
          nextFlight.shutdown();
          await nextDone;
          const third = providerFixture("codex", () => ({ plan: "# Third claim" }));
          api.modelCrossCheckRunningRule = false;
          api.modelOrdinaryRunningRule = false;
          api.setInputClaimGeneration(id, 3);
          api.setOwnershipStatus(id, "awaiting_approval", 3);
          const beforeThird = gates(id).length;
          const thirdReceiptStart = api.inputReceiptCalls.length;
          nextFlight = runner(third.executor, fakeGitlab().gitlab);
          nextDone = nextFlight.execute({ ...resumed, claim_generation: 3,
            last_seq: Math.max(0, ...api.messages(id).map(m => m.seq)), plan_md: CODEX_SUCCESSOR,
            resume_plan_at: api.resumePlanAt(id), ...api.gateResumeFields(id) });
          assert.ok(await until(() => gates(id).length > beforeThird), "second reclaim presents its own plan");
          assert.equal(third.starts.length, 1);
          assert.equal(third.starts[0]!.prompt.includes("old I"), false, "applied feedback is not replayed again");
          assert.equal(api.isApplied(id, i!.id), true);
          assert.equal(api.isInputSuperseded(id, i!.id), false);
          assert.equal(api.inputReceiptCalls.filter(c => c.kind === "applied" && c.ids.includes(i!.id)).length, 1,
            "a second reclaim never reapplies the input");
          assert.ok(api.inputReceiptCalls.slice(thirdReceiptStart).every(c => c.generation === 3));
        }
        send(id, row("cancel"));
        nextRevision.release();
        await nextDone;
      } finally {
        hold.release();
        oldFlight.shutdown();
        await oldDone;
        restore();
        nextFlight?.shutdown();
        nextRevision.release();
        await nextDone;
      }
    });
  }
}

// ===== Issue #4158: the retained same-gate handoff (runner core) =====

const bound = (extra: Record<string, unknown> = {}) => row("approve_plan", null, { gate_binding: "bound", gate_revision: REVISION, ...extra });

it("1: an unchanged retained gate is handed back, approved durably, then recovered and implemented", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  assert.equal(client.custody()?.isProtected(rig.runId), false);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  // Presented once, at the same revision and presentation id, with exactly the builder's body, and no provider work.
  assert.equal(api.gateOf(rig.runId).revision, REVISION);
  assert.equal(api.gateOf(rig.runId).presentationId, PRESENTATION);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"]]);
  assert.deepEqual(JSON.parse(JSON.stringify(api.handoffRequests[0]!.body)), JSON.parse(JSON.stringify(retainedHandoffReport(claim))));
  assert.equal(rig.executor.starts.length, 0, "no provider start before an approval");
  assert.equal(client.custody()?.entry(rig.runId)?.entry.holdId, HOLD_ID, "the verified guarded hold is protected while the gate is handed back");
  assert.ok(await until(() => listedPhase(rig) === "awaiting_approval"), "the registry phase advanced on the applied presentation ACK");
  const releaseReceipt = api.holdNextInputReceipt("applied");
  const runningAck = barrier();
  try {
    const [approve] = send(rig.runId, bound());
    let approvalAtRunning: boolean | undefined;
    api.afterPersistState(rig.runId, body => {
      if (body.require_no_switch_pending !== true) return false;
      approvalAtRunning = api.isApplied(rig.runId, approve!.id);
      return true;
    }, runningAck.promise);
    assert.ok(await until(() => appliedCall(rig.runId, approve!.id)), "the applied receipt reached the server and is held");
    assert.equal(api.isApplied(rig.runId, approve!.id), false, "the held receipt has not committed");
    assert.equal(wires(rig.runId).some(w => w.require_no_switch_pending === true), false, "no S2 while the receipt is held");
    releaseReceipt();
    assert.ok(await until(() => approvalAtRunning !== undefined), "the S2 report reached the server");
    assert.equal(approvalAtRunning, true, "the approve was already durable when S2 arrived");
    assert.equal(rig.executor.starts.length, 0, "no provider start while the running ACK is held");
  } finally {
    releaseReceipt();
    runningAck.release();
  }
  await done;
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.deepEqual(api.handoffRequests[1]!.body, { status: "running", claim_generation: 2, require_no_switch_pending: true });
  assert.equal(rig.executor.starts.length, 1);
  assert.equal(rig.executor.starts[0]!.implementation, true);
  assert.equal(rig.executor.starts[0]!.hadResumedEventTaker, false);
  // Shape equality: exactly the plain human approve the legacy gate returns (no canonical bundle, no checker approval).
  assert.deepEqual(rig.executor.starts[0]!.resumedGateVerdict, { kind: "approve", selection: { status: "absent" } });
  assert.equal(client.custody()?.isProtected(rig.runId), false, "the applied running ACK lifted the custody entry");
  assert.equal(wires(rig.runId).filter(w => w.status === "awaiting_approval").length, 1, "the gate was presented exactly once");
});

it("1b: the real SDK executor takes the handoff's approve as the gate verdict and starts its implementation turn", async () => {
  const rig = await handoffRig({ sdk: true });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the gate is re-presented");
  assert.equal(rig.sdkStarts.length, 0, "no provider turn before the approval");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1), "the implementation turn started");
  send(rig.runId, row("cancel"));
  await done;
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.ok(rig.sdkStarts.length >= 1, "an implementation turn started");
  assert.equal(rig.sdkStarts.some(s => s.prompt.includes("The plan reviewer read your proposed plan")), false, "no planning or revision turn");
  const text = feed(rig.runId);
  assert.equal(text.some(t => t.includes("re-presenting the submitted plan")), false, "the executor re-presented nothing");
  assert.equal(text.some(t => t.includes("the re-presented plan was approved")), true);
  assert.equal(statuses(rig.runId).filter(st => st === "awaiting_approval").length, 1, "the gate was presented once");
});

// --- C1: readoption to running before the first running request (the existing route; must stay) ------------------

const settled = (p: Promise<unknown>, ms = 4000): Promise<boolean> =>
  Promise.race([p.then(() => true, () => true), new Promise<boolean>(r => setTimeout(() => r(false), ms))]);

/** A gate resume whose row was readopted to `running` before the flight's first report. */
async function readopted(extra: { onSdkStart?: (n: number) => void; runner?: Partial<RunnerOptions> } = {}) {
  const rig = await handoffRig({ sdk: true, ...extra });
  await rig.park();
  const claim = rig.resume(2);
  api.setOwnershipStatus(rig.runId, "running", 2);
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: claim.repo.id, generation: 2 });
  return { rig, claim };
}
const approvalsApplied = (runId: string): boolean => {
  const rows = api.inputRows(runId).filter(r => r.kind === "approve_plan");
  return rows.length > 0 && rows.every(r => api.isApplied(runId, r.id));
};

it("11 C1-a: a readopted row refuses the first running, the handoff is not admitted, and only an applied approve starts a turn", async () => {
  const appliedAtStart: boolean[] = [];
  let rigRunId = "";
  const { rig, claim } = await readopted({ onSdkStart: () => appliedAtStart.push(approvalsApplied(rigRunId)) });
  rigRunId = rig.runId;
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the legacy path re-presents the gate");
  assert.equal(api.handoffRequests.length, 0, "no flagged report");
  assert.equal(api.crossCheckRunningRefusals.some(r => r.runId === rig.runId && r.status === "running"), true, "the first running was refused with an echoed running");
  assert.equal(client.custody()?.isProtected(rig.runId), false, "no custody authority was installed");
  assert.equal(rig.sdkStarts.length, 0, "no turn before an approval");
  send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1), "the implementation turn started after the approval");
  assert.deepEqual(appliedAtStart.slice(0, 1), [true], "the approval was applied before the first implementation turn");
  send(rig.runId, row("cancel"));
  await done;
});

// C1-b: after the re-presented approve is taken. PRE-DECLARED outcome of every variant but the last: no implementation turn
// (no provider implementation start). The last variant RECORDS what the code does.
const reportedFailed = (runId: string): boolean => api.states.some(s => s.runId === runId && s.body.status === "failed");
const failedWith = (runId: string): string | undefined =>
  api.states.find(s => s.runId === runId && s.body.status === "failed")?.body.failure_reason;

for (const variant of ["definitive_refusal", "released_fence", "switch_pending", "lost_applied"] as const) {
  it(`11 C1-b (${variant}): after the re-presented approve is taken no implementation turn starts`, async () => {
    const { rig, claim } = await readopted({ runner: variant === "lost_applied" ? { steeringReceiptDeadlineMs: 300 } : {} });
    const done = rig.runner.execute(claim);
    assert.ok(await until(() => gates(rig.runId).length >= 1), "the legacy path re-presents the gate");
    if (variant === "definitive_refusal") api.failInputReceipts("applied", 400, "invalid");
    if (variant === "released_fence") { api.setInputFenceReason(rig.runId, "released"); api.setInputClaimGeneration(rig.runId, 3); }
    if (variant === "switch_pending") api.requestCredentialSwitch(rig.runId, 2, "op-c1b");
    let release = () => {};
    if (variant === "lost_applied") release = api.holdNextInputReceipt("applied");
    const [approve] = send(rig.runId, bound());
    const said = (msg: string, reason?: string): boolean =>
      (rig.lines as { msg?: string; reason?: string }[]).some(l => l.msg === msg && (reason === undefined || l.reason === reason));
    // Wait for the evidence of the expected arm itself, not a fixed sleep.
    const evidence = (): boolean =>
      variant === "released_fence" ? said("input receipt fenced this claim; stopping this flight", "released")
      : variant === "switch_pending" ? said("in-place credential switch: proving the run quiescent")
      : failedWith(rig.runId) !== undefined;
    assert.ok(await until(evidence, 8000), `the expected arm ran (${variant})`);
    assert.equal(rig.sdkStarts.length, 0, `no implementation turn (${variant})`);
    assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never durably applied");
    if (variant === "definitive_refusal" || variant === "lost_applied")
      assert.notEqual(failedWith(rig.runId), undefined, "today's visible failed arm reported the run failed");
    // The arm itself, not only "no turn": a fence ends the flight on the claim fence, a switch takes the credential-switch path.
    if (variant === "released_fence") {
      assert.equal(said("input receipt fenced this claim; stopping this flight", "released"), true, "ended on the claim fence");
      assert.equal(failedWith(rig.runId), undefined, "a fence reports nothing terminal");
    }
    if (variant === "switch_pending") {
      assert.equal(said("in-place credential switch: proving the run quiescent"), true, "took the credential-switch path");
      assert.equal(failedWith(rig.runId), undefined, "a switch never reports failed");
    }
    release();
    send(rig.runId, row("cancel"));
    await settled(done, 3000);
  });
}

it("11 C1-b (running_refused_after_applied_approval): the server refuses running after an applied approval (payload mismatch): a retained stop, no implementation turn", async () => {
  // Issue #4939: the re-presented approve is applied, the api then refuses the flagged running (the stored plan no longer equals
  // the gate payload) and the flight stops with its source and accounting kept: no implementation turn, no failed report.
  const { rig, claim } = await readopted();
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the legacy path re-presents the gate");
  api.setStoredPlan(rig.runId, "# a different stored plan");
  const [approve] = send(rig.runId, bound());
  const said = (msg: string): boolean => (rig.lines as { msg?: string }[]).some(l => l.msg === msg);
  assert.ok(await until(() => said("retained recovery stopped; source and accounting kept"), 8000), "the retained recovery stop ran");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve was applied");
  assert.ok(api.crossCheckRunningRefusals.filter(r => r.runId === rig.runId).length >= 1, "the api refused running at least once");
  assert.equal(rig.sdkStarts.length, 0, "no implementation turn started");
  assert.equal(reportedFailed(rig.runId), false, "no failed report");
  assert.equal(client.custody()?.isProtected(rig.runId), false, "no custody authority was installed on the readopted route");
  send(rig.runId, row("cancel"));
  await settled(done, 3000);
});

// --- the handoff's own paths ----------------------------------------------------------------------------------------


/** A custody stop leaves the hold protected, with no applied S2, failed report or executor/provider start. */
function assertCustodyStop(rig: Awaited<ReturnType<typeof handoffRig>>, what: string): void {
  assert.equal(reportedFailed(rig.runId), false, `${what}: no failed report`);
  assert.equal(rig.executor.starts.length, 0, `${what}: no executor start`);
  assert.equal(rig.sdkStarts.length, 0, `${what}: no provider start`);
  assert.equal(client.custody()?.isProtected(rig.runId), true, `${what}: the custody entry stays installed`);
  assert.equal(api.handoffRequests.some(r => r.flag === "S2" && r.outcome === "applied"), false, `${what}: no applied running`);
}

/** Not admitted: today's path ran (the claimed row stops the legacy recovery), nothing flagged was sent, nothing protected. */
function assertNotAdmitted(rig: Awaited<ReturnType<typeof handoffRig>>, what: string, cancelled = false): void {
  assert.equal(api.handoffRequests.length, 0, `${what}: no flagged report`);
  assert.equal(client.custody()?.isProtected(rig.runId), false, `${what}: no custody authority installed`);
  if (!cancelled) assert.equal(reportedFailed(rig.runId), false, `${what}: no flight failure`);
  if (cancelled) assert.ok(rig.executor.starts.every(start => start.resumedGateVerdict === undefined && !start.implementation), `${what}: no handoff verdict, no implementation`);
  else assert.equal(rig.executor.starts.length, 0, `${what}: no executor start`);
}

it("2: an approve buffered before the flight started is applied after the presentation and the flight proceeds", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const [approve] = send(rig.runId, bound());
  await rig.runner.execute(claim);
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

it("5: a forced-human required lane is handed off exactly like a gated one", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2, { plan_cross_check_gated: false, plan_cross_check_required: true });
  offerClaimed(rig, 2, claim);
  const [approve] = send(rig.runId, bound());
  await rig.runner.execute(claim);
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

it("7: an idle switch-only wake is a custody stop without a verdict, well before the owner deadline", async () => {
  const rig = await handoffRig({ runner: { planApprovalTimeoutMs: 120_000 } });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "presented");
  api.requestCredentialSwitch(rig.runId, 2, "op-7");
  assert.equal(await settled(done), true, "the flight ended on the switch alone");
  assertCustodyStop(rig, "switch-only");
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"]]);
});

for (const reason of ["switch_pending", undefined] as const) {
  it(`8: a refused S2 (${reason ?? "untyped"}) is a custody stop: no recovery, no provider`, async t => {
    const rig = await handoffRig();
    const recovery = spyOn(t, rig.runner, "recoverRetainedClaim");
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    api.refuseHandoffNext(rig.runId, "S2", reason);
    const [approve] = send(rig.runId, bound());
    await rig.runner.execute(claim);
    assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approval itself was durable");
    assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome, r.reason]), [["S3", "applied", undefined], ["S2", "refused", reason]]);
    assertCustodyStop(rig, "S2 refusal");
    assert.equal(recovery.mock.callCount(), 0, "the refused running report never enters retained recovery");
  });
}

it("9: a reset-first row (queued before S3) refuses the presentation and the flight takes a custody stop", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const exact = client.getExactRecoveryHold.bind(client);
  t.mock.method(client, "getExactRecoveryHold", async (...args: Parameters<typeof exact>) => {
    const hold = await exact(...args);
    api.setOwnershipStatus(rig.runId, "queued", 2); // an already-sent leg committed its reset between the read and S3
    return hold;
  });
  await rig.runner.execute(claim);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome, r.reason]), [["S3", "refused", "retained_handoff_refused"]]);
  assertCustodyStop(rig, "reset-first");
});

it("12: a presentation whose body changes under redaction is never sent: custody stop", async () => {
  const rig = await handoffRig();
  await rig.park();
  const secretPlan = `${"# plan"}\nsecret fixture-forge-pat-000000 inside`;
  const claim = rig.resume(2, { plan_md: secretPlan });
  // The api holds the SAME secret-bearing plan, so it would accept the presentation: only the runner's redaction check withholds it.
  api.seedGate(rig.runId, { revision: REVISION, presentationId: PRESENTATION, payload: { plan_md: secretPlan, milestones: [{ id: "m1", title: "first cut" }], required_capabilities: ["docker"], required_tools: ["uzi-presented-tool"], size_class: "l" } });
  offerClaimed(rig, 2, claim);
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
  assert.equal(api.handoffRequests.length, 0, "nothing flagged was sent");
  assert.equal(wires(rig.runId).filter(w => w.status === "awaiting_approval").length, 0, "no presentation request is on the wire");
  assert.equal(api.gateRefusals.length, 0, "the api never refused anything: it was never asked");
  assertCustodyStop(rig, "redaction");
});

for (const [what, mutate] of [
  ["a retainable flag that is false", (rig: Awaited<ReturnType<typeof handoffRig>>) => rig.resume(2, { resume_gate_retainable: false })],
  ["a retainable flag that is absent", (rig: Awaited<ReturnType<typeof handoffRig>>) => { const c = rig.resume(2); delete c.resume_gate_retainable; return c; }],
  ["an autopilot claim", (rig: Awaited<ReturnType<typeof handoffRig>>) => rig.resume(2, { auto_approve: true })],
  ["an ordinary (not cross-check) claim", (rig: Awaited<ReturnType<typeof handoffRig>>) => rig.resume(2, { plan_cross_check_gated: false, plan_cross_check_required: false })],
  ["a Codex-bound claim", (rig: Awaited<ReturnType<typeof handoffRig>>) => rig.resume(2, { secrets: { forge_pat: "fixture-forge-pat-000000", codex: { auth_mode: "api_key", access_token: "k", capability: "c" } } as never })],
] as const) {
  it(`13/16: ${what} is not handed off (today's path)`, async () => {
    const rig = await handoffRig();
    await rig.park();
    const claim = mutate(rig);
    offerClaimed(rig, 2, claim);
    const done = rig.runner.execute(claim);
    if (what.startsWith("an ordinary")) {
      // The accept-everything api lets the ordinary claim's legacy flight run on to its own gate: end it with a cancel.
      assert.ok(await until(() => gates(rig.runId).length >= 1), "today's path presents its own gate");
      send(rig.runId, row("cancel"));
    }
    await done;
    assertNotAdmitted(rig, what, what.startsWith("an ordinary"));
  });
}

it("13: an api without held publication v2 is not handed off", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  client.protocolFeatures = client.protocolFeatures.filter(f => f !== "recovery_held_publication_v2");
  await rig.runner.execute(claim);
  assertNotAdmitted(rig, "no v2 api");
});

// --- C2: the exact-hold bootstrap ---------------------------------------------------------------------------------------

type Rigged = Awaited<ReturnType<typeof handoffRig>>;
const OTHER = "0f5c2d4e-9999-4a2b-8c3d-0000000000ff";
const second = { hold_id: "0f5c2d4e-8888-4a2b-8c3d-0000000000aa", generation: 2, inventory_guarded: true, has_available_capture: false };
const first = { hold_id: HOLD_ID, generation: 2, inventory_guarded: true, has_available_capture: false };
const bootstrap: [string, (rig: Rigged, claim: Awaited<ReturnType<Rigged["resume"]>>, t: { mock: { method: (o: object, n: string, f: (...a: never[]) => unknown) => unknown } }) => void][] = [
  ["zero guarded holds", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, listing: [] })],
  ["an unguarded hold only", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, listing: [{ ...first, inventory_guarded: false }] })],
  ["two guarded holds at G", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, listing: [first, second] })],
  ["a hold of another generation only", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, listing: [{ ...first, generation: 1 }] })],
  ["a failing inventory read", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, failList: 1 })],
  ["a failing exact read", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, failExact: 1 })],
  ["an undefined exact read", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, undefinedExact: true })],
  ["another worker's hold", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { original_worker_id: OTHER } })],
  ["another run's hold", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { run_id: OTHER } })],
  ["another generation's exact hold", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { generation: 5 } })],
  ["another repo", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: OTHER, generation: 2 })],
  ["a closed hold", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { state: "released" } })],
  ["a terminal run status", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { run_status: "completed" } })],
  ["a hold whose run was readopted to running", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { run_status: "running" } })],
  ["a newer current claim generation", rig => api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: REPO_ID, generation: 2, exact: { current_claim_generation: 3 } })],
  ["a registry token replaced across the exact read", (rig, _claim, t) => {
    const exact = client.getExactRecoveryHold.bind(client);
    t.mock.method(client, "getExactRecoveryHold", (async (...args: Parameters<typeof exact>) => {
      const hold = await exact(...args);
      rig.registry.add(rig.runId, 2);
      return hold;
    }) as never);
  }],
  ["a register nonce changed across the exact read", (_rig, _claim, t) => {
    const exact = client.getExactRecoveryHold.bind(client);
    t.mock.method(client, "getExactRecoveryHold", (async (...args: Parameters<typeof exact>) => {
      const hold = await exact(...args);
      api.registerNonce = "nonce-rotated-exact";
      await client.register("handoff-rig", "test", 1, undefined, ["recovery_held_publication_v2", "credential_switch_in_place_v1", "credential_switch_v1"], undefined, 0);
      return hold;
    }) as never);
  }],
  ["a newer generation registered across the exact read", (rig, _claim, t) => {
    const exact = client.getExactRecoveryHold.bind(client);
    t.mock.method(client, "getExactRecoveryHold", (async (...args: Parameters<typeof exact>) => {
      const hold = await exact(...args);
      rig.registry.add(rig.runId, 3);
      return hold;
    }) as never);
  }],
  ["a register nonce changed across the inventory read", (_rig, _claim, t) => {
    const list = client.listRecoveryHolds.bind(client);
    t.mock.method(client, "listRecoveryHolds", (async (...args: Parameters<typeof list>) => {
      const holds = await list(...args);
      api.registerNonce = "nonce-rotated";
      await client.register("handoff-rig", "test", 1, undefined, ["recovery_held_publication_v2", "credential_switch_in_place_v1", "credential_switch_v1"], undefined, 0);
      return holds;
    }) as never);
  }],
];
for (const [what, setup] of bootstrap) {
  it(`C2: ${what} is not admitted: no authority, no flight failure, today's path`, async t => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    setup(rig, claim, t as never);
    // A wrongly admitted handoff would wait on its gate: bound the flight so a regression is an assertion failure.
    assert.equal(await settled(rig.runner.execute(claim), 8000), true, `${what}: the flight ended on today's path (a wrongly admitted handoff waits on its gate)`);
    assertNotAdmitted(rig, what);
    assert.ok(api.holdReads.length >= 1 || what === "a register nonce changed across the inventory read", "the inventory was read (a benign observation)");
  });
}

// --- 16: guards ---------------------------------------------------------------------------------------------------------

async function presented(opts: Parameters<typeof handoffRig>[0] = {}) {
  const rig = await handoffRig(opts);
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "presented");
  return { rig, claim, done };
}

it("16: the runner's custody authority is the client's shared one", async () => {
  const rig = await handoffRig();
  assert.equal(client.custody(), (rig.runner as unknown as { custody: unknown }).custody);
});

it("16: a bound reject fails the run with the owner's reason, never sends running, and keeps the guarded hold protected", async () => {
  const { rig, done } = await presented();
  send(rig.runId, row("reject_plan", "not this one", { gate_binding: "bound", gate_revision: REVISION }));
  await done;
  assert.equal(failedWith(rig.runId) !== undefined, true, "the run was failed");
  assert.equal(rig.executor.starts.length, 0);
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
  assert.equal(client.custody()?.isProtected(rig.runId), true);
});

it("16: a reject already queued when the flight starts fails the run before anything is presented", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  send(rig.runId, row("reject_plan", "no", { gate_binding: "bound", gate_revision: REVISION }));
  await rig.runner.execute(claim);
  assert.equal(failedWith(rig.runId) !== undefined, true);
  assert.equal(api.handoffRequests.length, 0, "nothing was presented");
  assert.equal(rig.executor.starts.length, 0);
});

it("16: a buffered reject after the claimed source moved to running stops before presentation or failure", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const inputs = api.holdNextInputGet(rig.runId);
  const done = rig.runner.execute(claim);
  try {
    assert.equal(await settled(inputs.entered, 8000), true, "the initial delivery is held");
    assert.ok(await until(() => client.custody()?.isProtected(rig.runId) === true), "the claimed source was admitted");
    api.setOwnershipStatus(rig.runId, "running", 2);
    send(rig.runId, row("reject_plan", "no", { gate_binding: "bound", gate_revision: REVISION }));
  } finally {
    inputs.release();
  }
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "pre-presentation ownership changed");
  assert.equal(api.handoffRequests.length, 0, "nothing was presented");
  assert.equal(wires(rig.runId).some(w => w.status === "failed"), false, "no failed report was attempted");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "reject_ownership_diverged"), "the fresh read stopped the reject");
});

it("16: a cancel while the gate is handed back reports the run cancelled with custody kept and no running", async () => {
  const { rig, done } = await presented();
  send(rig.runId, row("cancel"));
  await done;
  assert.equal(failedWith(rig.runId), "run cancelled");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
  assert.equal(rig.executor.starts.length, 0);
  assert.equal(client.custody()?.isProtected(rig.runId), true);
});

it("16: a stale approve (revision N-1) is disposed of, never applied; the matching approve then proceeds", async () => {
  const { rig, done } = await presented();
  const [low] = send(rig.runId, bound({ gate_revision: REVISION - 1 }));
  assert.ok(await until(() => api.inputReceiptCalls.some(c => c.kind === "discarded" && c.ids.includes(low!.id))), "disposed of on arrival");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running on a stale approve");
  assert.equal(api.isDiscarded(rig.runId, low!.id), true, "a discarded approve is superseded, never an approval");
  const [good] = send(rig.runId, bound());
  await done;
  assert.equal(api.isApplied(rig.runId, good!.id), true);
  assert.equal(api.isDiscarded(rig.runId, good!.id), false);
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

it("16: an approve bound to a revision the gate has not reached (999) is never applied and starts nothing", async () => {
  const { rig, done } = await presented();
  const [high] = send(rig.runId, bound({ gate_revision: 999 }));
  assert.ok(await until(() => api.isAcked(rig.runId, high!.id)));
  await new Promise(r => setTimeout(r, 300));
  assert.equal(api.isApplied(rig.runId, high!.id), false);
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
  assert.equal(rig.executor.starts.length, 0);
  send(rig.runId, row("cancel"));
  await done;
});

it("16: a presented payload the api holds differently is refused and the flight takes a custody stop", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  api.seedGate(rig.runId, { revision: REVISION, presentationId: PRESENTATION, payload: { plan_md: "# another plan", milestones: [{ id: "m1", title: "first cut" }], required_capabilities: ["docker"], required_tools: ["uzi-presented-tool"], size_class: "l" } });
  offerClaimed(rig, 2, claim);
  await rig.runner.execute(claim);
  assert.deepEqual(api.gateRefusals.map(r => r.runId), [rig.runId], "the api refused the presentation: it WAS sent and its gate classifier refused it");
  assert.equal(api.handoffRequests.some(r => r.outcome === "applied"), false, "no applied handoff request");
  assertCustodyStop(rig, "payload mismatch");
  assert.equal(statuses(rig.runId).includes("awaiting_approval"), false, "nothing was presented");
});

it("16: a claim lost while the gate is handed back (the run left awaiting_approval) is a custody stop", async () => {
  const { rig, done } = await presented();
  api.setOwnershipStatus(rig.runId, "queued", 3);
  assert.equal(await settled(done), true, "the ownership re-read ended the wait");
  assertCustodyStop(rig, "lost claim");
});

it("16: a lost S3 acknowledgement is answered by the identical retry (the exact retry), and the handoff proceeds", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.afterPersistState(rig.runId, body => body.require_claimed_source === true, "drop");
  send(rig.runId, bound());
  await rig.runner.execute(claim);
  const s3 = api.handoffRequests.filter(r => r.flag === "S3");
  assert.ok(s3.length >= 2 && s3.every(r => JSON.stringify(r.body) === JSON.stringify(s3[0]!.body)), "the same body, sent again");
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

it("16: a lost S2 acknowledgement is answered by the identical retry and the run proceeds", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.afterPersistState(rig.runId, body => body.require_no_switch_pending === true, "drop");
  send(rig.runId, bound());
  await rig.runner.execute(claim);
  const s2 = api.handoffRequests.filter(r => r.flag === "S2");
  assert.ok(s2.length >= 2 && s2.every(r => JSON.stringify(r.body) === JSON.stringify(s2[0]!.body)), "the same body, sent again");
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

// --- review rework: the wait, the receipt arms, readoption-to-legacy, completion state -----------------------------------

it("8: an S2 refusal whose ACK still echoes running (applied false) never lifts custody or advances the phase", async t => {
  // The client throws RetainedHandoffSendError on any non-applied handoff ACK, so the runner's running-ACK lift path
  // (guarded on applied === true) is unreachable for it: the entry must survive with its identity intact.
  const rig = await handoffRig();
  const recovery = spyOn(t, rig.runner, "recoverRetainedClaim");
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const phaseWrites = t.mock.method(rig.registry, "setPhase");
  api.refuseHandoffNext(rig.runId, "S2", undefined, 1, "running");
  const [approve] = send(rig.runId, bound());
  await rig.runner.execute(claim);
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "refused"]]);
  assertCustodyStop(rig, "refused running echoing running");
  assert.equal(recovery.mock.callCount(), 0, "the refused running report never enters retained recovery");
  assert.equal(client.custody()?.entry(rig.runId)?.entry.holdId, HOLD_ID, "the exact protected entry is unchanged");
  const phases = phaseWrites.mock.calls.map(call => call.arguments[1]);
  const gate = phases.indexOf("awaiting_approval");
  assert.ok(gate >= 0, "the applied presentation recorded the gate phase");
  assert.equal(phases.slice(gate + 1).includes("running"), false, "the refused running report never advanced the registry phase");
});

it("16: the ownership poll leaves no growing set of abort listeners on its signals", async t => {
  const added = new Set<EventTarget>();
  const add = EventTarget.prototype.addEventListener;
  t.mock.method(EventTarget.prototype, "addEventListener", function (this: EventTarget, ...args: Parameters<EventTarget["addEventListener"]>) {
    if (args[0] === "abort") added.add(this);
    return add.apply(this, args);
  });
  const { rig, done } = await presented({ runner: { handoffOwnershipIntervalMs: 5 } });
  const reads = (): number => api.ownershipRequests.filter(id => id === rig.runId).length;
  const base = reads();
  assert.ok(await until(() => reads() >= base + 100, 15_000), "many ownership intervals elapsed");
  const peak = Math.max(0, ...[...added].map(target => getEventListeners(target, "abort").length));
  assert.ok(peak <= 8, `an abort signal holds ${peak} listeners after many ownership intervals`);
  send(rig.runId, row("cancel"));
  await done;
});

it("16: a lifecycle already aborted when the gate wait begins is a custody stop, not an unbounded wait", async t => {
  const rig = await handoffRig({ runner: { planApprovalTimeoutMs: 120_000 } });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  // Shutdown lands after the S3 response and before the wait attaches its listener (closeParkCharge runs in between).
  const close = (rig.runner as unknown as { closeParkCharge: (id: string) => void }).closeParkCharge.bind(rig.runner);
  t.mock.method(rig.runner as unknown as { closeParkCharge: (id: string) => void }, "closeParkCharge", (id: string) => {
    close(id);
    rig.runner.shutdown();
  });
  assert.equal(await settled(rig.runner.execute(claim), 4000), true, "the flight ended on the aborted lifecycle");
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"]]);
  assert.equal(reportedFailed(rig.runId), false);
  assert.equal(rig.executor.starts.length, 0);
});

it("15: an approve whose APPLIED is lost past the receipt deadline is a custody stop (uncertain: it may still commit)", async () => {
  const rig = await handoffRig({ runner: { steeringReceiptDeadlineMs: 300 } });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "presented");
  const release = api.holdNextInputReceipt("applied");
  send(rig.runId, bound());
  // The give-up fires at the deadline; the held request is let go afterwards so the flight can finish its teardown.
  assert.ok(await until(() => (rig.lines as { msg?: string }[]).some(l => l.msg?.startsWith("steering: giving up the applied receipt")), 6000), "the receipt was given up");
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "receipt deadline");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running");
});

it("15: an approve whose APPLIED the api definitively refuses keeps today's visible failed arm", async () => {
  const { rig, done } = await presented();
  api.failInputReceipts("applied", 400, "invalid");
  send(rig.runId, bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.notEqual(failedWith(rig.runId), undefined, "the run was reported failed");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running");
  assert.equal(rig.executor.starts.length, 0);
});

// A consume-on-read approve carries no receipt id and the api already consumed it: steering flags the legacy reply and the wait stops.
it("13: a legacy (consume-on-read, no receipts) inputs reply during the gate wait is a custody stop, never an applied approval", async () => {
  const { rig, done } = await presented();
  api.legacyConsumeOnRead = true;
  send(rig.runId, bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "legacy inputs reply");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running");
});

it("8: the bootstrap's hold-inventory read leaves the completion state benign (readable, the guarded hold bound at G)", async () => {
  const { rig, done } = await presented();
  const state = client as unknown as { completionInventoryUnreadable: boolean; completionHolds: Map<string, string | null> };
  assert.equal(state.completionInventoryUnreadable, false, "the inventory is not marked unreadable");
  assert.equal(state.completionHolds.get(`${rig.runId}:2`), HOLD_ID, "the observation bound the guarded hold at G, nothing else");
  assert.deepEqual([...state.completionHolds.keys()].filter(k => k.startsWith(rig.runId)), [`${rig.runId}:2`]);
  send(rig.runId, row("cancel"));
  await done;
});

// ===== Issue #4158 m3c2: pre-recovery controls, the custody arms and the remaining scenarios =====

const spyOn = (t: TestContext, target: object, name: string, impl?: (...a: never[]) => unknown) =>
  (t.mock as unknown as { method(o: object, n: string, f?: unknown): { mock: { callCount(): number } } }).method(target, name, impl);
const WRITE_ARMS = ["captureRecoveryRestorePoint", "handleRecoveryExhausted", "handlePausePark", "retireFinalizeRecord",
  "enterRetainedCredentialSwitch", "enterCredentialSwitch", "handleDataVolumeFull", "handleForgeUnreachableAtClone",
  "handleLimitReached", "recoverRetainedClaim"] as const;
/** Count every arm that would capture, park, retire a finalize record, write a switch or enter recovery. */
function watchWrites(t: TestContext, rig: Rigged): () => string[] {
  const spies = WRITE_ARMS.map(name => ({ name, spy: spyOn(t, rig.runner, name) }));
  return () => spies.filter(s => s.spy.mock.callCount() > 0).map(s => s.name);
}
function assertNoWrites(rig: Rigged, calls: () => string[], what: string): void {
  assert.deepEqual(calls(), [], `${what}: no capture, park, finalize retirement, switch write or recovery entry`);
  assert.equal(api.workerPauseRequests.length, 0, `${what}: no worker pause request`);
  assert.deepEqual(statuses(rig.runId).filter(st => st !== undefined && st !== "running" && st !== "awaiting_approval"), [],
    `${what}: no park, failed or switch report`);
}
const internals = (rig: Rigged) => rig.runner as unknown as {
  activeRuns: Map<string, { steering: { requestDiskStop(): void; tripCredentialSwitch(generation: number, opId?: string): void;
    isCancelled(): boolean; hasCurrentRevise(): boolean; markCancelled(): void } }>;
  ownMemoryParks: Map<string, unknown>;
  admitRetainedHandoff(claim: unknown, flight: unknown): Promise<unknown>;
};
const reviseBound = (text = "narrow the scope") => row("revise_plan", text, { gate_binding: "bound", gate_revision: REVISION });
const appliedCall = (runId: string, id: number): boolean =>
  api.inputReceiptCalls.some(c => c.runId === runId && c.kind === "applied" && c.ids.includes(id));
const receiptFor = (runId: string, id: number): string[] =>
  api.inputReceiptCalls.filter(c => c.runId === runId && c.ids.includes(id) && c.kind !== "ack").map(c => c.kind);

// --- A: the pre-recovery controls ------------------------------------------------------------------------------------

for (const trigger of ["now", "wall", "disk", "shutdown", "switch"] as const) {
  it(`15: ${trigger} before recovery is a custody stop: no capture, park or switch write, no recovery, no provider`, async t => {
    const { rig, done } = await presented();
    const calls = watchWrites(t, rig);
    if (trigger === "now" || trigger === "wall") send(rig.runId, row("pause", trigger));
    if (trigger === "disk") internals(rig).activeRuns.get(rig.runId)!.steering.requestDiskStop();
    if (trigger === "shutdown") rig.runner.shutdown();
    if (trigger === "switch") api.requestCredentialSwitch(rig.runId, 2, "op-15");
    assert.equal(await settled(done, 6000), true, "the flight ended");
    assertCustodyStop(rig, trigger);
    assertNoWrites(rig, calls, trigger);
  });
}

// An error that escapes the handoff raw (stop() can rethrow a switch signal or an AbortError, a deeper layer a disk or
// recovery-exhausted stop) reaches executeClaim's catch chain: every arm that would write is skipped.
const rawStops: [string, () => Error][] = [
  ["PauseNowSignal", () => new PauseNowSignal()],
  ["DiskParkSignal", () => new DiskParkSignal(false)],
  ["DataVolumeFullError", () => new DataVolumeFullError("preflight")],
  ["TransientRecoveryError", () => new TransientRecoveryError()],
  ["CredentialSwitchSignal", () => new CredentialSwitchSignal()],
  ["AbortError", () => Object.assign(new Error("This operation was aborted"), { name: "AbortError" })],
];
for (const [name, make] of rawStops) {
  it(`15: a raw ${name} reaching executeClaim while the handoff is unrecovered is a custody stop with no write`, async t => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    const calls = watchWrites(t, rig);
    spyOn(t, rig.runner, "retainedSameGateHandoff", (async (_claim: unknown, flight: { handoffUnrecovered?: boolean; retainedLocalCustody?: boolean }) => {
      flight.handoffUnrecovered = true;
      flight.retainedLocalCustody = true;
      throw make();
    }) as never);
    assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
    assert.deepEqual(calls().filter(c => c !== "recoverRetainedClaim"), [], `${name}: no capture, park, retirement or switch write`);
    assert.equal(reportedFailed(rig.runId), false, "no failed report");
    assert.deepEqual(statuses(rig.runId).filter(st => st !== undefined && st !== "running" && st !== "awaiting_approval"), []);
    assert.equal(api.workerPauseRequests.length, 0);
    assert.equal(calls().includes("recoverRetainedClaim"), false, "recovery was never entered");
  });
}

it("15: a cancel, then a receipt error, is still reported cancelled (cancel keeps precedence)", async () => {
  const { rig, done } = await presented();
  const release = api.holdNextInputReceipt("applied");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => appliedCall(rig.runId, approve!.id)), "the APPLIED is in flight");
  send(rig.runId, row("cancel"));
  assert.ok(await until(() => (internals(rig).activeRuns.get(rig.runId)?.steering.isCancelled() ?? true)), "the poll routed the cancel");
  api.failInputReceipts("applied", 400, "invalid");
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.equal(failedWith(rig.runId), "run cancelled", "the owner's cancel is what is reported");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
  assert.equal(rig.executor.starts.length, 0);
});

it("15: a switch latched between the active approve's settle and S2 is a custody stop: running is never sent", async t => {
  const { rig, done } = await presented();
  const settle = (rig.runner as unknown as { settleGateVerdict: (...a: unknown[]) => unknown }).settleGateVerdict.bind(rig.runner);
  spyOn(t, rig.runner, "settleGateVerdict", ((flight: { runId: string }, ...rest: unknown[]) => {
    const out = settle(flight, ...rest);
    // The switch trips after the durable approval and before the S2 send: the prologue hold latches it.
    internals(rig).activeRuns.get(flight.runId)!.steering.tripCredentialSwitch(2, "op-late");
    return out;
  }) as never);
  const [approve] = send(rig.runId, bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approval itself was durable");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "S2 was never sent past the latched switch");
  assertCustodyStop(rig, "late latch");
});

it("15: a stamp at G is neither delivered nor fenced at G+1 for a provider-bound (Codex) claim, which is never handed off", async () => {
  const rig = await handoffRig();
  await rig.park();
  api.requestCredentialSwitch(rig.runId, 2, "op-old"); // the stamp the claim at G left behind
  const claim = rig.resume(3, { secrets: { forge_pat: "fixture-forge-pat-000000", codex: { auth_mode: "api_key", access_token: "k", capability: "c" } } as never });
  offerClaimed(rig, 3, claim);
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended on today's path");
  assert.equal(api.handoffRequests.length, 0, "no flagged report");
  assert.equal(client.custody()?.isProtected(rig.runId), false, "no custody authority installed");
  assert.deepEqual(statuses(rig.runId).filter(st => typeof st === "string" && st.startsWith("credential_switch")), [], "no switch report: the older stamp is not this claim's");
  assert.equal(reportedFailed(rig.runId), false);
});

// --- B: the runner's custody arms ----------------------------------------------------------------------------------------

it("B: a pre-clone release the custody fence refuses is a custody stop, never the failed path", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "presented and protected");
  const inner = rig.runner as unknown as { releasePreCloneHoldWithProof(flight: unknown, gen: number | undefined, log: unknown, copy: unknown): Promise<unknown> };
  const flight = internals(rig).activeRuns.get(rig.runId) as unknown as object;
  const before = api.custodyRequests.length;
  // A release for the lower generation 1 (what a pre-clone park of an earlier claim would send): refused at dispatch.
  const verdict = await inner.releasePreCloneHoldWithProof({ runId: rig.runId, batcher: { close: async () => undefined }, ...flight }, 1,
    { warn: () => undefined, info: () => undefined }, { log: "pre-clone park" });
  assert.equal(verdict, "custody_stop");
  assert.equal(api.custodyRequests.length, before, "nothing was sent");
  send(rig.runId, row("cancel"));
  await done;
});

// --- 14: custody end to end ----------------------------------------------------------------------------------------------

const SHA = "a".repeat(40);
const fenceRefused = (call: () => Promise<unknown>) => assert.rejects(call, (err: unknown) => err instanceof CustodyFenceRefusal);
async function assertLowerWritesBlocked(rig: Rigged, what: string): Promise<void> {
  const before = api.custodyRequests.length;
  await fenceRefused(() => client.releaseRecoveryCustody(rig.runId, 1));
  await fenceRefused(() => client.releaseRecoveryCustody(rig.runId, undefined));
  await fenceRefused(() => client.releaseRecoveryCustody(rig.runId, -1));
  const settle = { predecessor_generation: 1, successor_generation: 2, pushed_sha: SHA, source_sha: SHA, adopted_sha: SHA };
  await fenceRefused(() => client.settleRecoveryHold(rig.runId, HOLD_ID, settle));
  await fenceRefused(() => client.settleRecoveryHold(rig.runId, HOLD_ID, { ...settle, predecessor_generation: undefined as never }));
  await fenceRefused(() => client.settleRecoveryHoldLive(rig.runId, HOLD_ID, { ...settle, published_sha: SHA, target: "checkpoint" } as never));
  assert.equal(api.custodyRequests.length, before, `${what}: no lower, omitted or unknown generation write reached the api`);
}

it("14: while the gate is handed back every lower, omitted or unknown generation write is blocked; a release at G passes; the applied running ACK lifts", async () => {
  const { rig, done } = await presented();
  await assertLowerWritesBlocked(rig, "while waiting");
  const reply = await client.releaseRecoveryCustody(rig.runId, 2);
  assert.equal(reply.released, true, "a release at G passes the fence");
  assert.deepEqual(api.custodyRequests.map(r => [r.kind, r.body.generation]), [["release", 2]]);
  assert.equal(client.custody()?.isProtected(rig.runId), true, "a release at G lifts nothing");
  send(rig.runId, bound());
  await done;
  assert.equal(client.custody()?.isProtected(rig.runId), false, "the applied running ACK lifted the entry");
  await client.releaseRecoveryCustody(rig.runId, 1);
  assert.deepEqual(api.custodyRequests.map(r => [r.kind, r.body.generation]), [["release", 2], ["release", 1]], "after the lift the lower write is no longer fenced");
});

it("14: the fence stays up after a custody stop and survives the flight until a proof lifts it", async () => {
  const { rig, done } = await presented();
  api.requestCredentialSwitch(rig.runId, 2, "op-14");
  assert.equal(await settled(done, 6000), true, "the flight ended on the switch");
  assertCustodyStop(rig, "stopped");
  await assertLowerWritesBlocked(rig, "after the stop");
  await client.releaseRecoveryCustody(rig.runId, 2);
  assert.deepEqual(api.custodyRequests.map(r => [r.kind, r.body.generation]), [["release", 2]]);
});

it("14: an already-sent release that committed an uncharged reset refuses S3 with no write, and the flight takes a custody stop", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const exact = client.getExactRecoveryHold.bind(client);
  let sent = false;
  t.mock.method(client, "getExactRecoveryHold", async (...args: Parameters<typeof exact>) => {
    const hold = await exact(...args);
    if (!sent) {
      sent = true;
      api.releaseCommitsReset = true;
      // The leg was dispatched before the authority existed: it passes and commits server-side as a reset to queued.
      await client.releaseRecoveryCustody(rig.runId, 1);
    }
    return hold;
  });
  await rig.runner.execute(claim);
  assert.deepEqual(api.custodyRequests.map(r => [r.kind, r.body.generation]), [["release", 1]], "exactly the already-sent leg reached the api");
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome, r.reason]), [["S3", "refused", "retained_handoff_refused"]], "S3 refused, no write");
  assertCustodyStop(rig, "uncharged reset");
  await assertLowerWritesBlocked(rig, "after the reset");
});

// --- 6: revise precedence ----------------------------------------------------------------------------------------------------

it("6: a revise and a buffered approve queued before the flight starts: custody stop at the barrier, neither applied", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const [rev, app] = send(rig.runId, reviseBound(), bound());
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
  assertCustodyStop(rig, "revise precedence");
  assert.equal(api.handoffRequests.length, 0, "the gate was not presented over a queued revise");
  assert.equal(api.isApplied(rig.runId, rev!.id), false, "the revise is left unapplied");
  assert.equal(api.isApplied(rig.runId, app!.id), false, "the buffered approve is left unapplied");
  assert.ok(await until(() => feed(rig.runId).some(text => text.includes("a plan revision is queued")), 3000), "the owner is told");
});

/** An approve whose APPLIED is held in flight, with a revise arriving while it is. */
async function approveInFlight(opts: { runner?: Partial<RunnerOptions> } = {}) {
  const base = await presented(opts);
  const release = api.holdNextInputReceipt("applied");
  const [approve] = send(base.rig.runId, bound());
  assert.ok(await until(() => appliedCall(base.rig.runId, approve!.id)), "the APPLIED is in flight");
  const [revise] = send(base.rig.runId, reviseBound());
  assert.ok(await until(() => (internals(base.rig).activeRuns.get(base.rig.runId)?.steering.hasCurrentRevise() ?? true)), "the poll queued the revise");
  return { ...base, release, approve: approve!, revise: revise! };
}

it("6: a revise during settlement after a switch-first refusal: no close, the revise stays unapplied, custody stop, no running", async () => {
  const { rig, done, release, approve, revise } = await approveInFlight();
  api.pendSwitchAfterNextAck(rig.runId, 2);
  api.requestCredentialSwitch(rig.runId, 2, "op-6b");
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "switch-first refusal");
  assert.equal(api.isApplied(rig.runId, approve.id), false, "the approve was refused, never applied");
  assert.equal(api.isApplied(rig.runId, revise.id), false, "the revise stays unapplied");
  assert.deepEqual(receiptFor(rig.runId, revise.id), [], "the revise was neither applied nor disposed of");
});

it("6: an active APPLIED that wins the race is the verdict: the run proceeds and the later revise does not undo it", async () => {
  const { rig, done, release, approve } = await approveInFlight();
  release();
  await done;
  assert.equal(api.isApplied(rig.runId, approve.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.equal(rig.executor.starts[0]?.implementation, true);
  assert.ok(await until(() => feed(rig.runId).some(text => /already approved.*revision request was ignored/.test(text)), 3000),
    "the late revise was ignored against the closed gate and the owner told");
});

it("6: an INACTIVE APPLIED outcome closes nothing: the revise stays pending, custody stop, no running, no provider", async () => {
  const { rig, done, release, approve, revise } = await approveInFlight();
  api.setInputFenceReason(rig.runId, "stale");
  api.setInputClaimGeneration(rig.runId, 3);
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "inactive");
  assert.equal(api.isApplied(rig.runId, approve.id), false);
  assert.deepEqual(receiptFor(rig.runId, revise.id), [], "the pending revise was never disposed of");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no S2 on the wire");
});

it("6: an UNCERTAIN APPLIED outcome (lost past the deadline) closes nothing: the revise stays pending, custody stop, no running", async () => {
  const { rig, done, release, approve, revise } = await approveInFlight({ runner: { steeringReceiptDeadlineMs: 300 } });
  assert.ok(await until(() => rig.lines.some(l => (l as { msg?: string }).msg?.startsWith("steering: giving up the applied receipt") === true), 6000), "the receipt was given up");
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "uncertain");
  void approve;
  assert.deepEqual(receiptFor(rig.runId, revise.id), [], "the pending revise was never disposed of");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no S2 on the wire");
});

it("6: an active approve with a cancel pending is reported cancelled, never running", async () => {
  const { rig, done } = await presented();
  const release = api.holdNextInputReceipt("applied");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => appliedCall(rig.runId, approve!.id)), "the APPLIED is in flight");
  send(rig.runId, row("cancel"));
  assert.ok(await until(() => (internals(rig).activeRuns.get(rig.runId)?.steering.isCancelled() ?? true)), "the poll routed the cancel");
  release();
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.equal(failedWith(rig.runId), "run cancelled");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
  assert.equal(rig.executor.starts.length, 0);
});

// An approve whose receipt settles without an active durable APPLIED is never a verdict. The runner reads the outcome after
// settlement; here the outcome is fixed (the quiet shapes a fence or a throw would otherwise mask), and nothing may close.
for (const outcome of ["inactive", "uncertain"] as const) {
  it(`6: a ${outcome} approve outcome that settles quietly closes no gate and sends no running`, async t => {
    const { rig, done } = await presented();
    const steering = internals(rig).activeRuns.get(rig.runId)!.steering as unknown as object;
    const closes = spyOn(t, steering, "closeGate");
    spyOn(t, steering, "handoffApproveOutcome", (() => outcome) as never);
    const [approve] = send(rig.runId, bound());
    assert.equal(await settled(done, 6000), true, "the flight ended");
    assert.ok(approve);
    assertCustodyStop(rig, outcome);
    assert.equal(closes.mock.callCount(), 0, "the gate was never closed");
    assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no S2 on the wire");
  });
}

// The two revise barriers do not lean on each other or on the steering's own refusals.
it("6: the barrier before the presentation holds on its own: a queued revise stops the flight even when the event peek is blind", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  spyOn(t, SteeringChannel.prototype, "peekHandoffEvent", (() => undefined) as never);
  const [rev, app] = send(rig.runId, reviseBound(), bound());
  assert.equal(await settled(rig.runner.execute(claim), 6000), true, "the flight ended at the barrier");
  assertCustodyStop(rig, "barrier");
  assert.equal(api.handoffRequests.length, 0, "nothing was presented over the queued revise");
  assert.equal(api.isApplied(rig.runId, rev!.id) || api.isApplied(rig.runId, app!.id), false);
});

it("6: the check before the approve's commit holds on its own: a revise that is current at that moment stops the flight, nothing is applied", async t => {
  const { rig, done } = await presented();
  const proto = SteeringChannel.prototype as unknown as Record<string, (...a: unknown[]) => unknown>;
  const realPeek = proto.peekHandoffEvent!, realHas = proto.hasCurrentRevise!, realTake = proto.takeHandoffApprove!;
  let taking = false;
  // The event peek reports the approve (it would have reported the revise first), and the steering's own refusal to take an
  // approve over a revise is switched off for the take: only the runner's check before the commit can stop the flight now.
  spyOn(t, proto, "peekHandoffEvent", function (this: unknown, ...a: unknown[]) {
    const r = realPeek.apply(this, a) as { kind: string } | undefined;
    return r?.kind === "revise" ? { kind: "approve" } : r;
  } as never);
  spyOn(t, proto, "hasCurrentRevise", function (this: unknown) { return taking ? false : realHas.call(this); } as never);
  spyOn(t, proto, "takeHandoffApprove", function (this: unknown) { taking = true; try { return realTake.call(this); } finally { taking = false; } } as never);
  const [rev, app] = send(rig.runId, reviseBound(), bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "precheck");
  assert.equal(api.isApplied(rig.runId, app!.id), false, "the approve was never committed");
  assert.equal(api.isApplied(rig.runId, rev!.id), false);
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "approve_precheck"), "stopped at the check before the commit");
});

// --- 3: the memory-authority-loss trigger -------------------------------------------------------------------------------------

// The first flight stops with its retained journal and NO worker-memory park entry (the authority that would have
// continued it is gone), so the next claim of the same worker takes the legacy branch the handoff now serves.
it("3: with no memory park entry the next claim hands the gate back; a queued revise stops with custody and is replayed on a later claim", async () => {
  const rig = await handoffRig();
  await rig.park();
  assert.equal(internals(rig).ownMemoryParks.size, 0, "premise: no own memory park entry");
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const [rev] = send(rig.runId, reviseBound());
  assert.equal(await settled(rig.runner.execute(claim), 8000), true);
  assertCustodyStop(rig, "revise");
  assert.equal(api.isApplied(rig.runId, rev!.id), false, "the revise stays queued");
  // A later claim on the legacy route (no retainable proof) replays the still-queued revise to the executor.
  api.setOwnershipStatus(rig.runId, "running", 3);
  const third = rig.resume(3, { resume_gate_retainable: false });
  api.setOwnershipStatus(rig.runId, "running", 3);
  const done = rig.runner.execute(third);
  assert.ok(await until(() => rig.executor.starts.length >= 1), "the later claim's executor started");
  assert.equal(rig.executor.starts[0]!.replayed, "revise", "the queued revise was replayed to the executor");
  send(rig.runId, row("cancel"));
  await settled(done, 6000);
});

it("3: with no memory park entry the next claim hands the gate back and an approve progresses", async () => {
  const rig = await handoffRig();
  await rig.park();
  assert.equal(internals(rig).ownMemoryParks.size, 0, "premise: no own memory park entry");
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const [approve] = send(rig.runId, bound());
  await rig.runner.execute(claim);
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

// --- 4: the historical post-v1-release state (approve --token) ---------------------------------------------------------------

it("4: an `approve --token` left a switch and an approve: the first claim stops, the next claim applies the approve and progresses", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.requestCredentialSwitch(rig.runId, 2, "op-4");
  const [approve] = send(rig.runId, bound());
  assert.equal(await settled(rig.runner.execute(claim), 8000), true);
  assertCustodyStop(rig, "switch then approve");
  assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never applied under the pending switch");
  // The switch settled in place elsewhere; the next claim re-offers the same gate.
  api.clearCredentialSwitch(rig.runId);
  const next = rig.resume(3);
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: next.repo.id, generation: 3 });
  api.setOwnershipStatus(rig.runId, "claimed", 3);
  api.registerClaim(next);
  await rig.runner.execute(next);
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the next claim applied it");
  assert.equal(rig.executor.starts.at(-1)?.implementation, true, "and progressed");
  assert.deepEqual(api.handoffRequests.at(-1)?.body, { status: "running", claim_generation: 3, require_no_switch_pending: true });
});

it("4: the gate moved on while the switch was pending: the old approve is stale at the next claim and starts nothing", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.requestCredentialSwitch(rig.runId, 2, "op-4s");
  const [approve] = send(rig.runId, bound());
  assert.equal(await settled(rig.runner.execute(claim), 8000), true);
  api.clearCredentialSwitch(rig.runId);
  // The gate was republished at a higher revision elsewhere.
  const base = rig.resume(3);
  api.seedGate(rig.runId, { revision: REVISION + 1, presentationId: "0f5c2d4e-1111-4a2b-8c3d-000000000009",
    payload: { plan_md: "# PERSISTED PLAN\n- the plan the human was shown", milestones: [{ id: "m1", title: "first cut" }], required_capabilities: ["docker"], required_tools: ["uzi-presented-tool"], size_class: "l" } });
  const next = { ...base, ...api.gateResumeFields(rig.runId) };
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: next.repo.id, generation: 3 });
  api.setOwnershipStatus(rig.runId, "claimed", 3);
  api.registerClaim(next);
  const before = api.handoffRequests.length;
  const done = rig.runner.execute(next);
  assert.ok(await until(() => api.isDiscarded(rig.runId, approve!.id), 6000), "the stale approve received a discarded disposition");
  assert.equal(appliedCall(rig.runId, approve!.id), false, "the stale approve was never sent as APPLIED");
  assert.equal(api.handoffRequests.slice(before).some(r => r.flag === "S2"), false, "no running");
  assert.equal(rig.executor.starts.length, 0, "no implementation");
  send(rig.runId, row("cancel"));
  await settled(done, 6000);
});

// --- 10: readoption of an admitted handoff ---------------------------------------------------------------------------------------

it("10: an admitted handoff readopted to running before the presentation ACK stops before recovery and provider", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const calls = watchWrites(t, rig);
  const exact = client.getExactRecoveryHold.bind(client);
  t.mock.method(client, "getExactRecoveryHold", async (...args: Parameters<typeof exact>) => {
    const hold = await exact(...args);
    api.setOwnershipStatus(rig.runId, "running", 2); // the stale-worker requeue and the heartbeat readoption
    return hold;
  });
  assert.equal(await settled(rig.runner.execute(claim), 8000), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome, r.reason]), [["S3", "refused", "retained_handoff_refused"]]);
  assertCustodyStop(rig, "readopted before the ACK");
  assertNoWrites(rig, calls, "readopted before the ACK");
});

it("10: an admitted handoff readopted to running after the presentation ACK stops before recovery and provider, whatever arrives", async t => {
  const { rig, done } = await presented();
  const calls = watchWrites(t, rig);
  api.setOwnershipStatus(rig.runId, "running", 2);
  assert.equal(await settled(done, 6000), true, "the ownership re-read ended the wait");
  const [approve] = send(rig.runId, bound());
  await new Promise(r => setTimeout(r, 200));
  assertCustodyStop(rig, "readopted after the ACK");
  assertNoWrites(rig, calls, "readopted after the ACK");
  assert.equal(api.isApplied(rig.runId, approve!.id), false, "an approve that arrives later is never applied by this flight");
});

// --- 16: the remainder -----------------------------------------------------------------------------------------------------------------

it("16: a source whose use was never ended is refused after running: no provider start, custody lifted by the applied running ACK", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  // Past S2 the ordinary retained recovery runs; its own refusal is an ordinary nonterminal stop.
  spyOn(t, rig.runner, "recoverRetainedClaim", (async () => { throw new (await import("../src/runner.js")).RetainedRecoveryStop(); }) as never);
  send(rig.runId, bound());
  assert.equal(await settled(rig.runner.execute(claim), 8000), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "applied"]]);
  assert.equal(rig.executor.starts.length, 0, "no provider start");
  assert.equal(reportedFailed(rig.runId), false, "no failed report");
  assert.equal(client.custody()?.isProtected(rig.runId), false, "the applied running ACK lifted the entry");
});

for (const [what, mutate] of [
  ["a semantic-planning claim", (rig: Rigged) => rig.resume(2, { semantic_planning: {} as never })],
  ["a no-session claim", (rig: Rigged) => rig.resume(2, { session_id: null, resume_gate_retainable: false })],
  ["a checkpoint-witness gate", (rig: Rigged) => rig.resume(2, { resume_gate_retainable: false })],
] as const) {
  it(`16: ${what} is a deferred shape: custody kept, no fresh gate, no stale approval, no implementation`, async () => {
    const rig = await handoffRig();
    await rig.park();
    const claim = mutate(rig);
    offerClaimed(rig, 2, claim);
    const [approve] = send(rig.runId, bound());
    assert.equal(await settled(rig.runner.execute(claim), 8000), true);
    assertNotAdmitted(rig, what);
    assert.equal(wires(rig.runId).filter(w => w.status === "awaiting_approval").length, 0, "no fresh gate was presented");
    assert.equal(api.isApplied(rig.runId, approve!.id), false, "no stale approval was applied");
    assert.equal(rig.executor.starts.length, 0, "no implementation");
  });
}

it("13: the admission predicate refuses a restore-route, a restore-predecessor, a memory-receipt, a fresh-resume and an eval-trial flight", async () => {
  // An opaque restore-route journal is impractical to stage here, so the predicate is exercised directly on the real
  // admission call's own flight and claim: each case varies only its targeted field on an otherwise-eligible copy, and
  // the unchanged pair (the control) is then admitted.
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const runnerInternals = internals(rig);
  const admit = runnerInternals.admitRetainedHandoff.bind(rig.runner);
  const refused: Array<[string, unknown, boolean]> = [];
  let control: unknown;
  let calls = 0;
  runnerInternals.admitRetainedHandoff = async (c, f) => {
    calls += 1;
    const live = f as Record<string, unknown>;
    const eligible = c as Record<string, unknown>;
    for (const [what, flight, cl] of [
      ["restore route", { ...live, restoreRoute: {} }, eligible],
      ["restore predecessor", { ...live, restorePredecessor: {} }, eligible],
      ["memory receipt", { ...live, memoryReceipt: {} }, eligible],
      ["fresh resume", { ...live, freshResume: {} }, eligible],
      ["eval trial", live, { ...eligible, eval_trial: { id: "x" } }],
    ] as const) {
      const result = await admit(cl, flight);
      refused.push([what, result, client.custody()?.isProtected(rig.runId) === true]);
    }
    control = await admit(c, f);
    return control;
  };
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => control !== undefined), "the control (no exclusion) was admitted");
  api.requestCredentialSwitch(rig.runId, 2, "op-13");
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assert.equal(calls, 1, "admission was evaluated once");
  assert.equal(refused.length, 5);
  for (const [what, result, installed] of refused) {
    assert.equal(result, undefined, `${what}: not admitted`);
    assert.equal(installed, false, `${what}: nothing installed`);
  }
  assert.deepEqual(control, { revision: REVISION, generation: 2 }, "the unchanged flight and claim are admitted");
});

// ===== Issue #4158 m3c2 rework =====

// --- the barrier hears a latch and a shutdown after a pause-class abort ---------------------------------------------------------

it("1 R1: a disk stop alone ends the barrier as a custody stop", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const hold = api.holdNextInputGet(rig.runId);
  const done = rig.runner.execute(claim);
  assert.equal(await settled(hold.entered, 8000), true, "the first inputs read is held");
  assert.ok(await until(() => client.custody()?.isProtected(rig.runId) === true), "the handoff was admitted and is at its barrier");
  internals(rig).activeRuns.get(rig.runId)!.steering.requestDiskStop();
  api.requestCredentialSwitch(rig.runId, 2, "op-r1");
  hold.release();
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "R1");
  assert.equal(api.handoffRequests.length, 0, "the gate was never presented");
});

it("1 R2: a disk stop alone ends the barrier as a custody stop", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.failInputGets(rig.runId, Infinity, 503);
  const hold = api.holdNextInputGet(rig.runId);
  const done = rig.runner.execute(claim);
  assert.equal(await settled(hold.entered, 8000), true, "the first inputs read is held");
  assert.ok(await until(() => client.custody()?.isProtected(rig.runId) === true), "the handoff was admitted and is at its barrier");
  // The disk stop ends the poller with the lifecycle, so the unreadable inputs never reach their own give-up.
  internals(rig).activeRuns.get(rig.runId)!.steering.requestDiskStop();
  rig.runner.shutdown();
  hold.release();
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "R2");
  assert.equal(api.handoffRequests.length, 0, "the gate was never presented");
});

// --- 6: a legacy inputs reply seen at the barrier stops before the gate is presented ------------------------------------

it("6: a legacy (consume-on-read) inputs reply seen at the barrier is a custody stop before S3 is sent", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.legacyConsumeOnRead = true;
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
  assertCustodyStop(rig, "legacy reply at the barrier");
  assert.equal(api.handoffRequests.length, 0, "S3 was never sent");
});

// --- 8: a latch that rides a report ACK, with no inputs event, ends the gate wait --------------------------------------------

it("8: a switch latch that arrives on the presentation's ACK alone (no inputs event) ends the gate wait as a custody stop", async () => {
  const rig = await handoffRig({ runner: { planApprovalTimeoutMs: 120_000 } });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.armStateAckCredentialSwitchOnce(rig.runId, 2, "awaiting_approval");
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended on the ACK's latch, well before the owner deadline");
  assertCustodyStop(rig, "ACK latch");
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"]]);
});

// --- 4 l1 / l2: the pre-recovery mapping never beats a cancel or a claim fence ---------------------------------------------

type Flightish = { handoffUnrecovered?: boolean; retainedLocalCustody?: boolean; steering: { markCancelled(): void; endFencedFlight(reason: string): void } };
for (const [what, arrange, arm] of [
  ["a cancel", (f: Flightish) => f.steering.markCancelled(), "handlePausePark"],
  ["a claim fence", (f: Flightish) => f.steering.endFencedFlight("released"), "handlePausePark"],
] as const) {
  it(`4 ${what === "a cancel" ? "l1" : "l2"}: ${what} observed, then a raw PauseNowSignal escaping the unrecovered handoff keeps today's arm, not the custody stop`, async t => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    const calls = watchWrites(t, rig);
    spyOn(t, rig.runner, "retainedSameGateHandoff", (async (_claim: unknown, flight: Flightish) => {
      flight.handoffUnrecovered = true;
      flight.retainedLocalCustody = true;
      arrange(flight);
      throw new PauseNowSignal();
    }) as never);
    assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
    const custodyStopLogged = (rig.lines as { msg?: string }[]).some(l => l.msg === "retained same-gate handoff: custody stop before recovery");
    assert.equal(custodyStopLogged, false, `${what} keeps precedence over the custody stop mapping`);
    assert.equal(arm, "handlePausePark");
    assert.ok(calls().includes("handlePausePark"), "today's PauseNowSignal arm ran (it is what a cancel or a fence meets without the handoff)");
  });
}

// --- 5 (h): a readopted applied:false running ACK of a newer claim never lifts the entry of an earlier custody stop ----------

it("5 (h): a custody stop at G, then a G+1 claim whose first running ACK is a readopted applied:false echoing running, keeps G's entry", async () => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.requestCredentialSwitch(rig.runId, 2, "op-h");
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the first flight stopped on the switch");
  assertCustodyStop(rig, "custody stop at G");
  api.clearCredentialSwitch(rig.runId);
  const next = rig.resume(3);
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: next.repo.id, generation: 3 });
  api.setOwnershipStatus(rig.runId, "running", 3); // the heartbeat readoption before the first running report
  api.registerClaim(next);
  const done = rig.runner.execute(next);
  assert.ok(await until(() => api.crossCheckRunningRefusals.some(r => r.runId === rig.runId && r.status === "running")),
    "the first running of G+1 was refused with an echoed running");
  const entry = client.custody()?.entry(rig.runId)?.entry;
  assert.equal(entry?.holdId, HOLD_ID, "the custody entry from G survives");
  assert.equal(entry?.generation, 2, "still protected at G");
  send(rig.runId, row("cancel"));
  await settled(done, 6000);
});

// --- 2: the pre-clone parks send nothing when the custody fence refuses the release ------------------------------------------

type ParkInternals = {
  handleForgeUnreachableAtClone(err: unknown, claim: unknown, flight: unknown, reportState: unknown, log: unknown, home: unknown): Promise<string>;
  handleDataVolumeFull(err: unknown, claim: unknown, flight: unknown, reportState: unknown, log: unknown, home: unknown): Promise<string>;
};
for (const [what, method, make] of [
  ["forge park", "handleForgeUnreachableAtClone", () => new (class extends Error { override name = "ForgeUnreachableAtCloneError"; })("forge down")],
  ["data-volume park", "handleDataVolumeFull", () => new DataVolumeFullError("preflight")],
] as const) {
  it(`2: the ${what} returns "stop" and sends no park when the custody fence refuses its pre-clone release`, async () => {
    const { rig, done } = await presented();
    const features = client.protocolFeatures;
    // The older-api shape: an exact-echo release first, no typed park.
    client.protocolFeatures = [...features.filter(f => f !== "recovery_park_cause"), "recovery_release_exact_echo"];
    try {
      const flight = { runId: rig.runId, batcher: { close: async () => undefined }, barePath: undefined, steering: {} };
      const sent: unknown[] = [];
      const before = api.custodyRequests.length;
      const lower = { ...rig.claim, claim_generation: 1, inventory_guarded: false, publication_resume: undefined };
      const verdict = await (rig.runner as unknown as ParkInternals)[method](make(), lower, flight,
        async (body: unknown) => { sent.push(body); return {}; }, { warn: () => undefined, info: () => undefined }, undefined);
      assert.equal(verdict, "stop");
      assert.deepEqual(sent, [], "no park was reported");
      assert.equal(api.custodyRequests.length, before, "no release reached the api");
    } finally {
      client.protocolFeatures = features;
    }
    send(rig.runId, row("cancel"));
    await done;
  });
}

// --- the admitted identity is re-proven for the whole handoff, and the approve is read against a fresh ownership ---------

const REGISTER_FEATURES = ["recovery_held_publication_v2", "credential_switch_in_place_v1", "credential_switch_v1"];
for (const [what, drift] of [
  ["the run's registry token is replaced", (rig: Rigged) => { rig.registry.add(rig.runId, 2); }],
  ["the register nonce rotates", async () => {
    api.registerNonce = "nonce-rotated-during-wait";
    await client.register("handoff-rig", "test", 1, undefined, REGISTER_FEATURES, undefined, 0);
  }],
] as const) {
  it(`17: ${what} while the gate is waited on: an approve is a custody stop, never taken, no running`, async () => {
    const { rig, done } = await presented();
    await drift(rig);
    const [approve] = send(rig.runId, bound());
    assert.equal(await settled(done, 6000), true, "the flight ended");
    assertCustodyStop(rig, what);
    assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never committed");
    assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no S2 on the wire");
  });
}

it("17: a refused custody lift on the applied running ACK is a custody stop: no recovery, no provider", async t => {
  const { rig, done } = await presented();
  const recovery = spyOn(t, rig.runner, "recoverRetainedClaim");
  const mocked = t.mock.method(client.custody()!, "liftOnRunningAck", () => false);
  send(rig.runId, bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.ok(mocked.mock.callCount() >= 1, "the lift was attempted on the applied running ACK");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2" && r.outcome === "applied"), true, "the premise: the running report was applied");
  assert.equal(reportedFailed(rig.runId), false, "no failed report");
  assert.equal(recovery.mock.callCount(), 0, "retained recovery was never entered");
  assert.equal(rig.executor.starts.length, 0, "no executor start");
  assert.equal(rig.sdkStarts.length, 0, "no provider start");
  assert.equal(client.custody()?.isProtected(rig.runId), true, "the custody entry stays installed");
});

it("17: replacement custody installed while S2 is in flight stops the old flight before recovery", async t => {
  const { rig, done } = await presented();
  const recovery = spyOn(t, rig.runner, "recoverRetainedClaim");
  const custody = client.custody()!;
  const original = custody.entry(rig.runId)!;
  const ack = barrier();
  api.afterPersistState(rig.runId, body => body.require_no_switch_pending === true, ack.promise);
  let replacement: ReturnType<typeof custody.protect>;
  try {
    send(rig.runId, bound());
    assert.ok(await until(() => api.handoffRequests.some(r => r.flag === "S2" && r.outcome === "applied")), "S2 applied with its ACK held");
    replacement = custody.protect({ ...original.entry, generation: 3, registrationToken: rig.registry.add(rig.runId, 3) });
  } finally {
    ack.release();
  }
  assert.equal(await settled(done, 6000), true, "the old flight ended");
  assert.equal(recovery.mock.callCount(), 0, "the old flight never entered retained recovery");
  assert.equal(rig.executor.starts.length, 0, "no executor start");
  assert.equal(rig.sdkStarts.length, 0, "no provider start");
  assert.equal(reportedFailed(rig.runId), false, "no failed report");
  assert.equal(custody.entry(rig.runId), replacement, "the newer custody entry is still installed");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "custody_lift_refused"), "remaining custody stopped the flight");
});

it("17: a terminal custody sweep while S2 is in flight stops the flight before recovery", async t => {
  const { rig, done } = await presented();
  const recovery = spyOn(t, rig.runner, "recoverRetainedClaim");
  const custody = client.custody()!;
  const ack = barrier();
  api.afterPersistState(rig.runId, body => body.require_no_switch_pending === true, ack.promise);
  try {
    send(rig.runId, bound());
    assert.ok(await until(() => api.handoffRequests.some(r => r.flag === "S2" && r.outcome === "applied")), "S2 applied with its ACK held");
    api.setOwnershipStatus(rig.runId, "completed", 2);
    assert.equal(await custody.sweepTerminalLifts((...args) => client.getExactRecoveryHold(...args)), 1, "the terminal sweep removed the entry");
    assert.equal(custody.isProtected(rig.runId), false);
  } finally {
    ack.release();
  }
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assert.equal(recovery.mock.callCount(), 0, "the late ACK never entered retained recovery");
  assert.equal(rig.executor.starts.length, 0, "no executor start");
  assert.equal(rig.sdkStarts.length, 0, "no provider start");
  assert.equal(wires(rig.runId).some(w => w.status === "failed"), false, "no failed report was attempted");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "custody_lift_refused"), "only a lift by this ACK authorizes recovery");
});

it("18: a row readopted to running after the presentation and an approve before the next poll: custody stop, the approve is never committed", async () => {
  const { rig, done } = await presented({ runner: { handoffOwnershipIntervalMs: 600_000 } });
  api.setOwnershipStatus(rig.runId, "running", 2);
  const [approve] = send(rig.runId, bound());
  assert.equal(await settled(done, 6000), true, "the flight ended");
  assertCustodyStop(rig, "readopted");
  assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never committed");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no S2 on the wire");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "approve_ownership_diverged"), "stopped at the ownership re-read");
});

it("19: an otherwise-eligible reclaim with no in-place prologue switch hold is not admitted and takes today's path", async () => {
  const rig = await handoffRig({ runner: { credentialSwitchLedger: undefined } });
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  await rig.runner.execute(claim);
  assertNotAdmitted(rig, "no switch hold");
});

// ===== Issue #4158 landing review =====

// --- the gate wait's timeout and reject re-read the gate before failing the run ----------------------------------------------

it("20: a handoff gate timeout after the row was readopted elsewhere is a custody stop, never a failed report", async () => {
  const { rig, done } = await presented({ runner: { planApprovalTimeoutMs: 1500, handoffOwnershipIntervalMs: 600_000 } });
  api.setOwnershipStatus(rig.runId, "running", 2);
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "stale timeout");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "timeout_ownership_diverged"), "stopped at the ownership re-read");
});

/** A presented handoff whose registration negotiated plan_revision_retry_v1, so a failed report carries expected_gate_revision. */
async function presentedWithRevisionRetry(opts: Parameters<typeof handoffRig>[0] = {}) {
  const rig = await handoffRig(opts);
  await rig.park();
  client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "presented");
  return { rig, claim, done };
}

it("20: a handoff gate deadline at the current gate is a custody stop: no failed report, the gate is left to the next reclaim", async () => {
  const { rig, done } = await presentedWithRevisionRetry({ runner: { planApprovalTimeoutMs: 1500, handoffOwnershipIntervalMs: 600_000 } });
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "handoff deadline");
  assert.equal(wires(rig.runId).some(w => w.status === "failed"), false, "no failed report was sent at all");
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "handoff_deadline_custody_stop"), "stopped on the deadline");
});

it("20: after a handoff deadline custody stop the next reclaim presents the gate with a fresh window and an approve proceeds", async () => {
  // Pins the per-flight end cleanup in executeReservedPolicyClaim that drops the run's gate deadline: an expired deadline carried into
  // the next claim would end its wait at once, so no approve could ever be accepted.
  const { rig, done } = await presentedWithRevisionRetry({ runner: { planApprovalTimeoutMs: 3000, handoffOwnershipIntervalMs: 600_000 } });
  assert.equal(await settled(done, 8000), true, "the first flight ended on its deadline");
  assertCustodyStop(rig, "first deadline");
  const next = rig.resume(3);
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: next.repo.id, generation: 3 });
  api.setOwnershipStatus(rig.runId, "claimed", 3);
  api.registerClaim(next);
  const again = rig.runner.execute(next);
  const presentedAgain = () => api.handoffRequests.filter(r => r.flag === "S3" && r.outcome === "applied").length >= 2;
  assert.ok(await until(presentedAgain), "the next reclaim presents the gate again");
  assert.equal(await settled(again, 500), false, "the new wait does not end at once on the old deadline");
  const [approve] = send(rig.runId, bound());
  assert.equal(await settled(again, 8000), true, "the second flight ended");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve within the new window was applied");
  assert.equal(rig.executor.starts.at(-1)?.implementation, true, "and the run progressed");
  assert.deepEqual(api.handoffRequests.at(-1)?.body, { status: "running", claim_generation: 3, require_no_switch_pending: true });
});

it("20: a reject whose fresh ownership read succeeds but names a newer claim generation is a custody stop, never a failed report", async () => {
  const { rig, done } = await presented({ runner: { handoffOwnershipIntervalMs: 600_000 } });
  api.setOwnershipStatus(rig.runId, "awaiting_approval", 3);
  send(rig.runId, row("reject_plan", "not this one", { gate_binding: "bound", gate_revision: REVISION }));
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "diverged generation");
  assert.equal(wires(rig.runId).some(w => w.status === "failed"), false, "no failed report was sent");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "reject_ownership_diverged"), "stopped at the ownership re-read");
});

it("20: a current-gate reject with revision retry negotiated fails the run through the plan_rejected stop", async () => {
  const { rig, done } = await presentedWithRevisionRetry({ runner: { handoffOwnershipIntervalMs: 600_000 } });
  send(rig.runId, row("reject_plan", "not this one", { gate_binding: "bound", gate_revision: REVISION }));
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assert.equal(failedWith(rig.runId), "not this one", "the failed report was applied with the owner's reason");
  const failed = wires(rig.runId).filter(w => w.status === "failed");
  assert.equal(failed.length >= 1 && failed.every(w => w.expected_gate_revision === REVISION), true, "fenced on the presented gate revision");
  assert.equal(rig.executor.starts.length, 0);
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false);
});

it("20: a bound reject that wins the wait after the row was readopted elsewhere is a custody stop, never a failed report", async () => {
  const { rig, done } = await presented({ runner: { handoffOwnershipIntervalMs: 600_000 } });
  api.setOwnershipStatus(rig.runId, "running", 2);
  send(rig.runId, row("reject_plan", "not this one", { gate_binding: "bound", gate_revision: REVISION }));
  assert.equal(await settled(done, 8000), true, "the flight ended");
  assertCustodyStop(rig, "stale reject");
  assert.ok(rig.lines.some(l => (l as { reason?: string }).reason === "reject_ownership_diverged"), "stopped at the ownership re-read");
});

// --- a present but non-boolean `applied` on a flagged ACK is unreadable -------------------------------------------------------

for (const malformed of [null, "false"] as const) {
  it(`21: an S3 ACK whose applied is ${JSON.stringify(malformed)} is a custody stop: the phase does not advance`, async t => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    const phaseWrites = t.mock.method(rig.registry, "setPhase");
    let malformedSent = false;
    api.stateAckWire = (body, run) => {
      if (body.require_claimed_source !== true) return undefined;
      malformedSent = true;
      return { status: 200, body: { applied: malformed, gate_revision: REVISION, run } };
    };
    assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
    api.stateAckWire = undefined;
    assert.equal(malformedSent, true, "the fake sent the malformed S3 ACK");
    assertCustodyStop(rig, "malformed S3 ACK");
    assert.equal(phaseWrites.mock.calls.some(call => call.arguments[1] === "awaiting_approval"), false, "the registry phase never advanced");
  });

  it(`21: an S2 ACK whose applied is ${JSON.stringify(malformed)} is a custody stop: custody is not lifted`, async t => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    const phaseWrites = t.mock.method(rig.registry, "setPhase");
    let malformedSent = false;
    api.stateAckWire = (body, run) => {
      if (body.require_no_switch_pending !== true) return undefined;
      malformedSent = true;
      return { status: 200, body: { applied: malformed, run } };
    };
    const [approve] = send(rig.runId, bound());
    assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
    api.stateAckWire = undefined;
    assert.equal(api.isApplied(rig.runId, approve!.id), true, "the bound approval committed");
    assert.equal(malformedSent, true, "the fake sent the malformed S2 ACK");
    assert.equal(client.custody()?.isProtected(rig.runId), true, "the custody entry stays installed");
    assert.equal(rig.executor.starts.length, 0, "no recovery or provider start");
    assert.equal(reportedFailed(rig.runId), false, "no failed report");
    const phases = phaseWrites.mock.calls.map(call => call.arguments[1]);
    const gate = phases.indexOf("awaiting_approval");
    assert.ok(gate >= 0, "the applied presentation recorded the gate phase");
    assert.equal(phases.slice(gate + 1).includes("running"), false, "the malformed ACK never advanced the registry phase");
  });
}

// --- the handoff's post-ACK phase write never moves a replacement registry entry ----------------------------------------------

it("22: a registry entry replaced while the S3 ACK is in flight is not moved to awaiting_approval", async t => {
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  const report = client.reportState.bind(client);
  t.mock.method(client, "reportState", (async (...args: Parameters<typeof report>) => {
    const ack = await report(...args);
    if ((args[1] as { require_claimed_source?: boolean }).require_claimed_source === true) rig.registry.add(rig.runId, 2);
    return ack;
  }) as never);
  assert.equal(await settled(rig.runner.execute(claim), 8000), true, "the flight ended");
  assert.equal(api.handoffRequests.filter(r => r.flag === "S3" && r.outcome === "applied").length, 1, "the presentation was applied");
  assert.equal(listedPhase(rig), "running", "the replacement entry keeps its own phase");
  assertCustodyStop(rig, "replaced registry entry");
});

// --- 22: known limit, pinned: a revise queued at a claimed retained gate stops every reclaim, on both routes ---------------

/** Re-offer the run at `generation` (claimed, guarded hold) and execute it. */
function reclaimAt(rig: Awaited<ReturnType<typeof handoffRig>>, generation: number) {
  const next = rig.resume(generation);
  offerClaimed(rig, generation, next);
  return rig.runner.execute(next);
}

for (const [name, retainable] of [["handoff", true], ["legacy (not retainable)", false]] as const) {
  it(`22: ${name}: a revise and a buffered approve queued at a claimed retained gate stop every reclaim, applying neither`, async () => {
    // Known behaviour, pinned (follow-up issue): a guarded retained claim whose first running report is declined stays claimed,
    // and retained recovery needs running before the executor can take the revise, so #4931's claimed acknowledgment never runs.
    // Each reclaim takes the same custody stop: no provider turn, no terminal report, the revise and the approve stay unapplied.
    const rig = await handoffRig({ retainable });
    await rig.park();
    const [rev, app] = send(rig.runId, reviseBound(), bound());
    for (const generation of [2, 3]) {
      assert.equal(await settled(reclaimAt(rig, generation), 8000), true, `flight at g${generation} ended`);
      assert.equal(reportedFailed(rig.runId), false, `g${generation}: no failed report`);
      assert.equal(wires(rig.runId).some(w => w.status === "completed"), false, `g${generation}: no terminal report`);
      assert.equal(rig.executor.starts.length, 0, `g${generation}: no executor start`);
      assert.equal(rig.sdkStarts.length, 0, `g${generation}: no provider turn`);
      assert.equal(api.isApplied(rig.runId, rev!.id), false, `g${generation}: the revise stays unapplied`);
      assert.deepEqual(receiptFor(rig.runId, rev!.id), [], `g${generation}: the revise was not disposed of`);
      assert.ok(api.pendingInputRows(rig.runId).some(input => input.id === rev!.id), `g${generation}: the revise is still pending`);
      assert.equal(api.isApplied(rig.runId, app!.id), false, `g${generation}: the buffered approve stays unapplied`);
      assert.deepEqual(receiptFor(rig.runId, app!.id), [], `g${generation}: the approve was not disposed of`);
      assert.equal(api.handoffRequests.some(r => r.flag === "S2" || r.flag === "S3"), false, `g${generation}: nothing was presented or run`);
    }
    if (retainable) {
      assert.equal(client.custody()?.isProtected(rig.runId), true, "the custody entry stays installed");
      assert.equal(rig.lines.filter(l => (l as { reason?: string }).reason === "revise_pending").length, 2, "both reclaims took the revise stop");
    }
  });
}
