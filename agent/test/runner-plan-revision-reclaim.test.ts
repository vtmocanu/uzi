import assert from "node:assert/strict";
import { describe, it } from "node:test";
import fs from "node:fs";
import { setTimeout as delay } from "node:timers/promises";
import { api, client, fakeGitlab, fx, git, installHarness, runner, runnerWith } from "./runner-harness.js";
import { GateExecutor, feed, freshClaim, gates, newApi, row, send, statuses, until } from "./gate-revision-harness.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { recordingLogger, waitForTestEvent } from "./helpers.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { Executor, RunContext } from "../src/executor.js";
import { WorkerMemoryRuntime } from "../src/worker-memory-runtime.js";
import { nullLogger } from "./helpers.js";
import { performance } from "node:perf_hooks";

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

// Issue #4158 m1: a retained reclaim of a human-gated cross-check run whose plan is unapproved.
// The api refuses `running` for such a run (the row stays `claimed`), while retained recovery
// requires the row to be `running` at the reclaimed generation, so every claim stops with the
// retained-recovery stop and the run never re-presents its gate. The tests below assert the
// forward-progress outcome and stay `todo` until the handoff that fixes it lands.
const TODO_4158 = { todo: "issue #4158: enabled by the m3 handoff" } as const;
const GATED_PLAN = "# Gated plan R";
const MAX_CLAIMS = 3;
const MEMORY_FIELDS = { memory_episode: 3, memory_policy: { version: 1 as const, max_interventions: 2 }, memory_intervention_count: 2 };

/** Runs past the gate through the real runner gate and records the implementation turn. */
class ImplementingExecutor extends GateExecutor {
  implemented = 0;
  override async run(ctx: RunContext): Promise<{ branch: string }> {
    const out = await super.run(ctx);
    // The implementation turn starts: the SDK executor reports `running` through onSessionId.
    ctx.onSessionId?.("00000000-0000-4000-8000-000000004158");
    this.implemented++;
    return out;
  }
}

interface ReclaimClaims { first: ClaimResponse; id: string; revision: number; presentation: string }

async function retainedJournalOf(first: ClaimResponse) {
  const iid = first.issue_iid;
  const retained = await git.discoverRetainedRecovery(fx.originPath, `agent/issue-${iid}`, `issue-${iid}`, first.run_id);
  assert.ok(retained, "the ended first flight left a discoverable retained journal");
  assert.ok(fs.existsSync(retained.journal.clonePath), "the retained source is kept on disk");
  return retained;
}

/** The first flight: a claude gated cross-check run reaches its human gate, then ends at an awaited
 *  barrier leaving a guarded retained source. Asserts the preconditions of the first flight. */
async function firstFlightAtGate(): Promise<ReclaimClaims> {
  newApi();
  api.modelCrossCheckRunningRule = true;
  const first = freshClaim(1, { plan_cross_check_gated: true, inventory_guarded: true });
  const id = first.run_id;
  const end = barrier();
  const executor: Executor = { run: async ctx => {
    // The human gate stays open (never awaited) until the test ends the flight at its barrier.
    ctx.gatePlan!(GATED_PLAN).catch(() => undefined);
    await end.promise;
    throw new Error("the first flight ends at its barrier");
  } };
  const flight = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, nullLogger());
  const done = flight.execute(first);
  try {
    assert.ok(await until(() => gates(id).length === 1), "barrier: the first flight persisted its human gate");
    const gate = api.gateOf(id);
    assert.ok(gate.revision > 0 && gate.presentationId !== null, "the persisted gate has a revision and a presentation id");
    assert.deepEqual(api.crossCheckRunningRefusals, [], "the first flight's running report was accepted (no stored plan yet)");
    // The flight is parked in its gate wait: the steering poll has run again after the gate was persisted.
    end.release();
  } finally {
    end.release();
  }
  await done;
  await retainedJournalOf(first);
  return { first, id, revision: api.gateOf(id).revision, presentation: api.gateOf(id).presentationId! };
}

/** The claim the server re-offers at `generation` for an unapproved gated run (resume_phase awaiting_approval). */
function reofferedClaim(c: ReclaimClaims, generation: number, extra: Partial<ClaimResponse> = {}): ClaimResponse {
  return api.requeueRun({
    ...c.first, ...extra, claim_generation: generation,
    last_seq: Math.max(0, ...api.messages(c.id).map(m => m.seq)),
    resume_phase: "awaiting_approval", plan_md: GATED_PLAN, plan_source: "agent", plan_approved: false,
    resume_plan_at: "2000-01-01T00:00:00.000000Z", ...api.gateResumeFields(c.id),
  }, generation);
}

/** Drives up to MAX_CLAIMS reclaims (requeueing after each stop) and asserts the shared forward-progress outcome:
 *  (a) the same-revision gate is re-presented with the persisted presentation id, (b) a bound approve applies,
 *  (c) `running` is accepted, (d) the executor runs past the gate (an implementation turn). */
async function assertForwardProgress(c: ReclaimClaims, extra: Partial<ClaimResponse> = {}): Promise<void> {
  const { id } = c;
  const trace: string[] = [];
  const refusalsBefore = api.crossCheckRunningRefusals.length;
  const executor = new ImplementingExecutor([GATED_PLAN], { resumesAtGate: true });
  let live: { flight: ReturnType<typeof runner>; done: Promise<void>; finished: () => boolean } | undefined;
  let represented = false;
  try {
    for (let generation = 2; generation <= MAX_CLAIMS + 1 && !represented; generation++) {
      const before = gates(id).length;
      const rec = recordingLogger();
      const flight = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, rec.logger);
      let ended = false;
      const done = flight.execute(reofferedClaim(c, generation, extra)).finally(() => { ended = true; });
      live = { flight, done, finished: () => ended };
      represented = await until(() => gates(id).length > before || ended, 15_000) && gates(id).length > before;
      if (!represented) {
        await done;
        const stop = rec.lines.filter(l => /retained recovery stopped/.test(String((l as { msg?: unknown }).msg)));
        trace.push(`claim ${generation}: ended with no re-presented gate; reported statuses=${JSON.stringify(api.states.filter(s => s.runId === id).map(s => s.body.status))}; retained-stop log lines=${stop.length}; running refusals=${api.crossCheckRunningRefusals.length - refusalsBefore}`);
      }
    }
    // Preconditions on the reclaim route: the api refused the reclaim's first running with status `claimed`.
    assert.ok(api.crossCheckRunningRefusals.slice(refusalsBefore).some(r => r.runId === id && r.status === "claimed"),
      `precondition: the reclaim's running report was refused while the row was claimed (represented=${represented}; refusals=${JSON.stringify(api.crossCheckRunningRefusals)}; states=${JSON.stringify(api.states.filter(s => s.runId === id).map(s => s.body.status))}; trace=${trace.join(" | ")})`);
    assert.ok(represented, `forward progress (a): no claim re-presented the gate within ${MAX_CLAIMS} claims (diagnostic trace: ${trace.join(" | ")})`);
    const regate = gates(id).at(-1)!;
    assert.equal(regate.presentation_id, c.presentation, "(a) re-present carries the persisted presentation id");
    assert.equal(api.gateOf(id).revision, c.revision, "(a) the revision is unchanged");
    assert.equal(regate.plan_md, GATED_PLAN);
    const refusalsAtApprove = api.crossCheckRunningRefusals.length;
    const [approve] = send(id, row("approve_plan", null, { gate_binding: "bound", gate_revision: c.revision }));
    assert.ok(await until(() => api.isApplied(id, approve!.id)), "(b) the bound approve produced an applied receipt");
    assert.ok(await until(() => executor.implemented > 0), "(d) the executor ran past the gate (implementation turn)");
    assert.ok(await until(() => statuses(id).lastIndexOf("running") > statuses(id).lastIndexOf("awaiting_approval")),
      "(c) running reported after the approve");
    assert.equal(api.crossCheckRunningRefusals.length, refusalsAtApprove, "(c) the post-approve running was accepted, not refused");
  } finally {
    live?.flight.shutdown();
    await live?.done.catch(() => undefined);
  }
}

/** The first flight under a real WorkerMemoryRuntime whose persisted allowance is exhausted: an idle gate is persisted,
 *  then the executor's memory capture raises the worker's memory hold (the same seam the exhausted-allowance parks use),
 *  which ends the flight with its source retained while the run row is still awaiting_approval (so the hold cannot
 *  re-confirm a running row: authority is lost). The first flight is unmarked as cross-check gated (a gated first flight
 *  would run the plan check, which needs reconciliation receipts this fixture does not model); the reclaim claims carry
 *  the gated lane. */
async function firstFlightAtMemoryHold(): Promise<ReclaimClaims> {
  newApi();
  api.memoryRegisterNonce = "original-memory-registration";
  api.setRegisterProtocolFeatures(["worker_memory_pressure_v1", "claim_generation_fence", "gate_revision_v1"]);
  await client.register("memory-fixture", "base");
  api.modelCrossCheckRunningRule = true;
  let sampleId = 0;
  const memory = new WorkerMemoryRuntime(
    { enabled: true, reserveBytes: 100, hysteresisBytes: 100, sampleMs: 2, responseBudgetMs: 200, rearmMs: 10, maxInterventions: 2 },
    client, nullLogger(), { reader: { sample: () => {
      const time = performance.now();
      return { available: true, sampleId: ++sampleId, startedAtMs: time, completedAtMs: time, currentBytes: 0, limitBytes: 1000,
        stat: { anon: 1, shmem: 0, slab_unreclaimable: 0, unevictable: 0, inactive_file: 0 },
        pressure: { some: { avg10: 0, avg60: 0, avg300: 0, total: 0 }, full: { avg10: 0, avg60: 0, avg300: 0, total: 0 } } };
    } } });
  const first = freshClaim(1, { inventory_guarded: true, ...MEMORY_FIELDS });
  const id = first.run_id;
  const monitoring = memory.run();
  const stop = async () => { await memory.stop(); await monitoring; };
  let holdRaised: unknown;
  const executor: Executor = { run: async ctx => {
    const gate = ctx.gatePlan!(GATED_PLAN);
    gate.catch(() => undefined);
    assert.ok(await until(() => gates(id).length === 1), "barrier: the idle human gate is persisted");
    try { ctx.capturedMemory!(); } catch (error) { holdRaised = error; throw error; }
    throw new Error("the exhausted allowance must raise the memory hold");
  } };
  const flight = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, undefined,
    { memoryRuntime: memory, codexBoundaryDeadlineMs: 2000 });
  try {
    await Promise.race([flight.execute(first), delay(10_000).then(() => { throw new Error("the first flight did not end"); })]);
  } finally {
    flight.shutdown();
    await stop();
  }
  assert.ok(holdRaised, "barrier: the memory hold ended the first flight");
  assert.ok(api.gateOf(id).revision > 0 && api.gateOf(id).presentationId !== null);
  await retainedJournalOf(first);
  return { first, id, revision: api.gateOf(id).revision, presentation: api.gateOf(id).presentationId! };
}

describe("issue #4158 m1: retained reclaim of an unapproved cross-check gated run makes forward progress", () => {
  it("ordinary retained route: the gate is re-presented, a bound approve applies and the run implements", TODO_4158, async () => {
    const c = await firstFlightAtGate();
    await assertForwardProgress(c);
  });

  it("memory authority loss: a hold at an idle gate (no memory receipt) then reclaim re-presents the gate and implements", TODO_4158, async () => {
    const c = await firstFlightAtMemoryHold();
    // Route: the hold lost its running authority at the awaiting_approval row, so no accepted park was posted
    // and the retained journal carries no memory park (the ordinary retained route, not a memory receipt).
    assert.equal(api.states.some(s => s.runId === c.id && s.body.recovery_cause === "worker_memory_pressure"), false,
      "route: no memory park was reported");
    assert.equal((await retainedJournalOf(c.first)).journal.memoryPark, undefined, "route: ordinary retained journal, no memory receipt");
    await assertForwardProgress(c, { ...MEMORY_FIELDS, plan_cross_check_gated: true });
  });

  it("historical v1-release state: an older-generation credential switch stamp does not stall the retained reclaim", TODO_4158, async () => {
    const c = await firstFlightAtGate();
    // Seeded directly, not produced by the legacy release path: the stamp a v1 release left for generation 1
    // still rides every inputs poll while the run is reclaimed at generation 2.
    api.signalForeignCredentialSwitch(c.id, 1);
    await assertForwardProgress(c);
  });
});
