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
      ? "reclaim codex: expired pending revise replays the persisted plan once and is not reapplied"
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
      let releaseApplied = () => {};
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
        const successor = providerFixture(harness, () => harness === "claude" ? { failure: true } : { plan: CODEX_SUCCESSOR });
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
        api.setOwnershipStatus(id, "awaiting_approval", 2);
        const resumed: ClaimResponse = { ...claim, claim_generation: 2,
          last_seq: Math.max(0, ...api.messages(id).map(m => m.seq)),
          resume_phase: "awaiting_approval", plan_md: persisted, plan_source: "agent", plan_approved: false,
          resume_plan_at: api.resumePlanAt(id), ...api.gateResumeFields(id),
        };
        const before = gates(id).length;
        const receiptStart = api.inputReceiptCalls.length;
        const waits: number[] = [];
        if (harness === "codex" && stage === "expired") {
          // Publishing the gate and applying its input are separate requests. Force the
          // gate to be observable first, and observe the receipt's own acknowledgement.
          releaseApplied = api.holdNextInputReceipt("applied");
          const apply = client.applyInputs.bind(client);
          t.mock.method(client, "applyInputs", async (...args: Parameters<typeof apply>) => {
            const receipt = await apply(...args);
            if (args[0] === id && args[2] === 2 && receipt.active && receipt.inputs.some(input => input.id === i!.id))
              appliedReceipt.release();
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
          assert.ok(await until(() => gates(id).length > before), "successor presents a gate");
          const publication = gates(id).at(-1)!;
          assert.equal(publication.claim_generation, 2);
          assert.equal(publication.plan_md, harness === "codex" ? CODEX_SUCCESSOR : REVISED);
          assert.equal(publication.revision_input_id, undefined);
          assert.equal(publication.superseded_revision_input_ids, undefined, "no reconstructed predecessors");
          if (harness === "codex") {
            assert.equal(successor.starts.length, 1);
            assert.equal(successor.starts[0]!.threadId, "th-revision", "turn/start uses the provider thread identity");
            if (stage === "expired") {
              const prompt = successor.starts[0]!.prompt;
              assert.ok(prompt.includes(SOURCE), "the revision uses the persisted source plan");
              assert.equal(prompt.split("old I").length - 1, 1, "pending feedback is replayed exactly once");
              queueMicrotask(releaseApplied);
              await waitForTestEvent(appliedReceipt.promise, "reclaimed revise APPLIED receipt");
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
        releaseApplied();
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
  assert.equal(api.handoffRequests.some(r => r.flag === "S2"), false, "no running before the durable approval");
  const [approve] = send(rig.runId, bound());
  await done;
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve was durably applied");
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
    await Promise.race([done, new Promise(r => setTimeout(r, 6000))]);
    assert.equal(rig.sdkStarts.length, 0, `no implementation turn (${variant})`);
    assert.equal(api.isApplied(rig.runId, approve!.id), false, "the approve was never durably applied");
    if (variant === "definitive_refusal" || variant === "lost_applied")
      assert.notEqual(failedWith(rig.runId), undefined, "today's visible failed arm reported the run failed");
    // The arm itself, not only "no turn": a fence ends the flight on the claim fence, a switch takes the credential-switch path.
    const said = (msg: string, reason?: string): boolean =>
      (rig.lines as { msg?: string; reason?: string }[]).some(l => l.msg === msg && (reason === undefined || l.reason === reason));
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
    await Promise.race([done, new Promise(r => setTimeout(r, 3000))]);
  });
}

it("11 C1-b (running_refused_after_applied_approval): the server refuses running after an applied approval (payload mismatch)", async () => {
  // The plan's RECORDED pre-existing legacy behaviour (C1-b, recorded and not escalated): the re-presented approve is applied,
  // the api then refuses every running report (the stored plan no longer equals the gate payload) and the legacy flight
  // nonetheless proceeds to its single implementation turn. This is today's behaviour on a readopted row, not a handoff effect.
  const { rig, claim } = await readopted();
  const done = rig.runner.execute(claim);
  assert.ok(await until(() => gates(rig.runId).length >= 1), "the legacy path re-presents the gate");
  api.setStoredPlan(rig.runId, "# a different stored plan");
  const [approve] = send(rig.runId, bound());
  assert.ok(await until(() => rig.sdkStarts.length >= 1, 5000), "the legacy flight reaches its implementation turn");
  assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approve was applied");
  assert.ok(api.crossCheckRunningRefusals.filter(r => r.runId === rig.runId).length >= 1, "the api refused running at least once");
  assert.equal(rig.sdkStarts.length, 1, "exactly one implementation turn started");
  send(rig.runId, row("cancel"));
  await Promise.race([done, new Promise(r => setTimeout(r, 3000))]);
});

// --- the handoff's own paths ----------------------------------------------------------------------------------------

const reportedFailed = (runId: string): boolean => api.states.some(s => s.runId === runId && s.body.status === "failed");
const settled = (p: Promise<unknown>, ms = 4000): Promise<boolean> =>
  Promise.race([p.then(() => true, () => true), new Promise<boolean>(r => setTimeout(() => r(false), ms))]);

/** A custody stop: the flight ended with no failed report, no provider start and no recovery, and the guarded hold stays protected. */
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
  it(`8: a refused S2 (${reason ?? "untyped"}) is a custody stop: no recovery, no provider`, async () => {
    const rig = await handoffRig();
    await rig.park();
    const claim = rig.resume(2);
    offerClaimed(rig, 2, claim);
    api.refuseHandoffNext(rig.runId, "S2", reason);
    const [approve] = send(rig.runId, bound());
    await rig.runner.execute(claim);
    assert.equal(api.isApplied(rig.runId, approve!.id), true, "the approval itself was durable");
    assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome, r.reason]), [["S3", "applied", undefined], ["S2", "refused", reason]]);
    assertCustodyStop(rig, "S2 refusal");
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
  assert.equal(rig.executor.starts[0]?.implementation, true);
});

// --- review rework: the wait, the receipt arms, readoption-to-legacy, completion state -----------------------------------

it("8: an S2 refusal whose ACK still echoes running (applied false) never lifts custody or advances the phase", async () => {
  // The client throws RetainedHandoffSendError on any non-applied handoff ACK, so the runner's running-ACK lift path
  // (guarded on applied === true) is unreachable for it: the entry must survive with its identity intact.
  const rig = await handoffRig();
  await rig.park();
  const claim = rig.resume(2);
  offerClaimed(rig, 2, claim);
  api.refuseHandoffNext(rig.runId, "S2", undefined, 1, "running");
  const [approve] = send(rig.runId, bound());
  await rig.runner.execute(claim);
  assert.equal(api.isApplied(rig.runId, approve!.id), true);
  assert.deepEqual(api.handoffRequests.map(r => [r.flag, r.outcome]), [["S3", "applied"], ["S2", "refused"]]);
  assertCustodyStop(rig, "refused running echoing running");
  assert.equal(client.custody()?.entry(rig.runId)?.entry.holdId, HOLD_ID, "the exact protected entry is unchanged");
  assert.notEqual(listedPhase(rig), "running", "the registry never listed running");
});

it("16: the ownership poll leaves no growing set of abort listeners on its signals", async t => {
  const added = new Set<EventTarget>();
  const add = EventTarget.prototype.addEventListener;
  t.mock.method(EventTarget.prototype, "addEventListener", function (this: EventTarget, ...args: Parameters<EventTarget["addEventListener"]>) {
    if (args[0] === "abort") added.add(this);
    return add.apply(this, args);
  });
  const { rig, done } = await presented({ runner: { handoffOwnershipIntervalMs: 5 } });
  await new Promise(r => setTimeout(r, 1200));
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
