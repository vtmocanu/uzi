import assert from "node:assert/strict";
import { describe, it, type TestContext } from "node:test";
import fs from "node:fs";
import path from "node:path";
import { createHash } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";
import { api, client, fakeGitlab, fx, git, homeDir, installHarness, runner, runnerWith } from "./runner-harness.js";
import { GateExecutor, feed, freshClaim, gates, newApi, row, send, statuses, until } from "./gate-revision-harness.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { nullLogger, recordingLogger, waitForTestEvent } from "./helpers.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { Executor, RunContext } from "../src/executor.js";
import { WorkerMemoryRuntime } from "../src/worker-memory-runtime.js";
import { RetainedRecoveryStop } from "../src/runner.js";
import { SteeringChannel } from "../src/steering.js";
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
// retained-recovery stop and the run never re-presents its gate. The red tests below assert the
// forward-progress outcome and stay `todo` until the handoff that fixes it lands.
const TODO_4158 = { todo: "issue #4158: enabled by the m3 handoff" } as const;
const GATED_PLAN = "# Gated plan R";
const MAX_CLAIMS = 3;
const TERMINAL_STATUSES = ["failed", "completed", "cancelled"];
const MEMORY_POLICY = { version: 1 as const, max_interventions: 2 };
const OLD_TOKEN = "token-before-the-v1-release-4158";
const SWITCHED_TOKEN = "token-switched-by-the-v1-release-4158";

/** Runs past the gate through the real runner gate and records the implementation turn and its credential. */
class ImplementingExecutor extends GateExecutor {
  implemented = 0;
  readonly tokens: string[] = [];
  override async run(ctx: RunContext): Promise<{ branch: string }> {
    const out = await super.run(ctx);
    // The implementation turn starts: the runner's onSessionId latches the session id and reports `running`
    // (best effort, not awaited), as the SDK executor does at its first session event after the approve.
    ctx.onSessionId?.("00000000-0000-4000-8000-000000004158");
    this.tokens.push(ctx.credential?.().token ?? ctx.oauthToken ?? "");
    this.implemented++;
    return out;
  }
}

/** A gate executor whose first flight leaves uncommitted work and a session behind, like a flight that was mid-work. */
class WorkingGateExecutor extends GateExecutor {
  override async run(ctx: RunContext): Promise<{ branch: string }> {
    fs.writeFileSync(path.join(ctx.worktreePath, "ONLY_COPY.txt"), "work that only the retained clone holds");
    fs.writeFileSync(path.join(homeDir, "session-proof"), "original session");
    return super.run(ctx);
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

/** The first flight of a gated cross-check run: runs `executor`, which persists the human gate, then ends the claim once the
 *  gate is persisted and the flight is parked in its gate wait. A graceful shutdown would remove the clone and clear the
 *  journal (the shutdown arm of executeClaim), which is not the state a retained reclaim starts from; the claim ends with
 *  the retained stop instead (the flight lost its claim), which keeps the clone, HOME and journal and reports no status. */
async function retainedStopAtGate(t: TestContext, first: ClaimResponse, gate: Executor, options: Record<string, unknown> = {}): Promise<ReclaimClaims> {
  const id = first.run_id;
  let lose!: () => void;
  const lost = new Promise<never>((_resolve, reject) => { lose = () => reject(new RetainedRecoveryStop()); });
  lost.catch(() => undefined);
  const executor: Executor = { run: ctx => Promise.race([gate.run(ctx), lost]) };
  // Every human gate wait (plain, resumed or revision recovery) parks in SteeringChannel.waitGateEvent.
  let gateWaits = 0;
  const proto = SteeringChannel.prototype as unknown as { waitGateEvent: (...args: unknown[]) => unknown };
  const wait = proto.waitGateEvent;
  t.mock.method(proto, "waitGateEvent", function (this: SteeringChannel, ...args: unknown[]) {
    gateWaits++;
    return wait.apply(this, args);
  });
  const flight = runnerWith(() => ({ executor, homeDir }), fakeGitlab().gitlab, undefined, nullLogger(), { ...CHECKER_TIMING, ...options });
  const done = flight.execute(first);
  try {
    assert.ok(await until(() => gates(id).length === 1), "barrier: the first flight persisted its human gate");
    assert.ok(await until(() => gateWaits >= 1), "barrier: the flight is parked in its gate wait");
    const persisted = api.gateOf(id);
    assert.ok(persisted.revision > 0 && persisted.presentationId !== null, "the persisted gate has a revision and a presentation id");
    assert.deepEqual(api.crossCheckRunningRefusals, [], "the first flight's running report was accepted (no stored plan yet)");
    lose();
    await waitForTestEvent(done, "the first flight ended at its retained stop");
  } finally {
    lose();
    flight.shutdown();
    await done.catch(() => undefined);
  }
  assert.equal(statuses(id).some(s => TERMINAL_STATUSES.includes(s)), false,
    `the lost claim reports no terminal status before the requeue (reported ${JSON.stringify(statuses(id))})`);
  await retainedJournalOf(first);
  return { first, id, revision: api.gateOf(id).revision, presentation: api.gateOf(id).presentationId! };
}

/** The checker's reply to a plan submission, shaped as gated-plan-cross-check.test.ts shapes it: the candidate it read,
 *  approved. The first flight then presents the ordinary human gate (gated_pass) and no checker verdict approves anything. */
function checkerApproves(runId: string, body: Record<string, unknown>) {
  const { stage: _stage, claim_generation: _generation, round = 1, ...candidate } = body;
  const digest = "b".repeat(64);
  return { result: "candidate", round, checker_run_id: "22222222-2222-4222-8222-222222222222", candidate_digest: digest,
    candidate_generation: 1, candidate: { ...candidate, plan_md: GATED_PLAN, milestones: [{ title: "canonical", done: false }],
      required_capabilities: [], required_tools: [], size_class: "s", base_commit: body.base_commit, planning_diff: body.planning_diff },
    verdict: "approve", reason_class: "approve", findings: null, automatic_revision_limit: 2, automatic_rounds_enabled: true,
    deadline_at: new Date(Date.now() + 60_000).toISOString(),
    lead_last_seq: Math.max(0, ...api.messages(runId).map(m => m.seq)), claim_generation: 1, plan_cross_check_settled: true,
    gate_revision: 0, current_plan_sha256: createHash("sha256").update("").digest("hex") };
}

/** A gated cross-check first claim (the lane stays gated on every generation) whose checker approves, so the first
 *  flight reaches a stable human gate. */
function gatedClaim(overrides: Partial<ClaimResponse> = {}): ClaimResponse {
  newApi();
  api.modelCrossCheckRunningRule = true;
  api.checkedTransport = true;
  api.usageHandler = () => ({ status: 200, body: {} });
  api.crossCheckHandler = ({ runId, body }) => ({ status: 200, body: checkerApproves(runId, body) });
  return freshClaim(1, { kind: "issue", auto_approve: false, plan_cross_check_gated: true, inventory_guarded: true, ...overrides });
}

const CHECKER_TIMING = { planCrossCheckTiming: { preparationMs: 100, backoffMs: [1, 2] as const, requestMs: 100, pollMs: 5 } };

/** The claim the server re-offers at `generation` for an unapproved gated run (resume_phase awaiting_approval). */
function reofferedClaim(c: ReclaimClaims, generation: number, extra: Partial<ClaimResponse> = {}): ClaimResponse {
  return api.requeueRun({
    ...c.first, ...extra, claim_generation: generation,
    last_seq: Math.max(0, ...api.messages(c.id).map(m => m.seq)),
    resume_phase: "awaiting_approval", plan_md: GATED_PLAN, plan_source: "agent", plan_approved: false,
    resume_plan_at: "2000-01-01T00:00:00.000000Z", ...api.gateResumeFields(c.id),
  }, generation);
}

/** Per-claim statuses: the state reports the claim at `generation` made. */
function statusesOfClaim(id: string, generation: number): string[] {
  return api.states.filter(s => s.runId === id && s.body.claim_generation === generation).map(s => s.body.status);
}

/** Drives up to MAX_CLAIMS reclaims (requeueing after each stop). Each claim that ends without re-presenting the gate must
 *  have stopped at requireRetainedOwnership: its last ownership read returned `claimed` and the retained stop followed.
 *  Then asserts the shared forward-progress outcome: (a) the same-revision gate is re-presented with the persisted
 *  presentation id, (b) a bound approve applies, (c) `running` is accepted, (d) the executor runs past the gate. */
async function assertForwardProgress(t: TestContext, c: ReclaimClaims, opts: { extra?: Partial<ClaimResponse>; token?: string; flight?: Record<string, unknown> } = {}): Promise<void> {
  const { id } = c;
  const trace: string[] = [];
  const refusalsBefore = api.crossCheckRunningRefusals.length;
  const reads: { generation: number; status: string }[] = [];
  let currentGeneration = 0;
  const target = client as unknown as { getRunOwnership: (...args: unknown[]) => Promise<{ status: string }> };
  const realOwnership = target.getRunOwnership.bind(client);
  t.mock.method(target, "getRunOwnership", async (...args: unknown[]) => {
    const own = await realOwnership(...args);
    if (args[0] === id) reads.push({ generation: currentGeneration, status: own.status });
    return own;
  });
  const executor = new ImplementingExecutor([GATED_PLAN], { resumesAtGate: true });
  let live: { flight: ReturnType<typeof runner>; done: Promise<void> } | undefined;
  let represented = false;
  try {
    for (let generation = 2; generation <= MAX_CLAIMS + 1 && !represented; generation++) {
      currentGeneration = generation;
      const before = gates(id).length;
      const rec = recordingLogger();
      const flight = runnerWith(() => ({ executor, homeDir }), fakeGitlab().gitlab, undefined, rec.logger, { ...CHECKER_TIMING, ...opts.flight });
      let ended = false;
      const done = flight.execute(reofferedClaim(c, generation, opts.extra)).finally(() => { ended = true; });
      live = { flight, done };
      represented = await until(() => gates(id).length > before || ended, 15_000) && gates(id).length > before;
      if (represented) break;
      await done;
      const stopLines = rec.lines.filter(l => /retained recovery stopped/.test(String((l as { msg?: unknown }).msg))).length;
      const own = reads.filter(r => r.generation === generation);
      trace.push(`claim ${generation}: ended with no re-presented gate; statuses=${JSON.stringify(statusesOfClaim(id, generation))}; ownership reads=${JSON.stringify(own.map(r => r.status))}; retained-stop log lines=${stopLines}; running refusals=${api.crossCheckRunningRefusals.length - refusalsBefore}`);
      // Pin the stop location: requireRetainedOwnership read the row as `claimed` and the retained stop followed.
      assert.equal(own.at(-1)?.status, "claimed", `claim ${generation}: its last ownership read returned claimed (${trace.at(-1)})`);
      assert.ok(stopLines >= 1, `claim ${generation}: the retained stop followed that read (${trace.at(-1)})`);
      assert.equal(statusesOfClaim(id, generation).some(s => TERMINAL_STATUSES.includes(s)), false, "a retained stop reports no terminal status");
    }
    assert.ok(api.crossCheckRunningRefusals.slice(refusalsBefore).some(r => r.runId === id && r.status === "claimed"),
      `precondition: the reclaim's running report was refused while the row was claimed (trace=${trace.join(" | ")})`);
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
    if (opts.token !== undefined) assert.deepEqual(executor.tokens, [opts.token], "(d) the implementation turn runs on the credential the claim carries");
  } finally {
    live?.flight.shutdown();
    await live?.done.catch(() => undefined);
  }
}

const MEMORY_SETTINGS = { enabled: true as const, reserveBytes: 100, hysteresisBytes: 100, sampleMs: 2, responseBudgetMs: 200, rearmMs: 10, maxInterventions: 2 };

/** A real WorkerMemoryRuntime over a scripted sampler; `pressure(bytes)` moves the sampled usage. */
async function memoryFixture() {
  api.memoryRegisterNonce = "original-memory-registration";
  api.setRegisterProtocolFeatures(["worker_memory_pressure_v1", "claim_generation_fence", "gate_revision_v1"]);
  await client.register("memory-fixture", "base");
  let usage = 0, sampleId = 0;
  const memory = new WorkerMemoryRuntime(MEMORY_SETTINGS, client, nullLogger(), { reader: { sample: () => {
    const time = performance.now();
    return { available: true, sampleId: ++sampleId, startedAtMs: time, completedAtMs: time, currentBytes: usage, limitBytes: 1000,
      stat: { anon: 1, shmem: 0, slab_unreclaimable: 0, unevictable: 0, inactive_file: 0 },
      pressure: { some: { avg10: 0, avg60: 0, avg300: 0, total: 0 }, full: { avg10: 0, avg60: 0, avg300: 0, total: 0 } } };
  } } });
  const monitoring = memory.run();
  return { memory, pressure: (bytes: number) => { usage = bytes; }, stop: async () => { await memory.stop(); await monitoring; } };
}

/** A snapshot of the worker-memory flight state, taken when the runner retires the flight's memory context. */
interface RetireSnapshot { ended: boolean | undefined; hold: boolean; running: boolean | undefined; resumeReady: boolean | undefined; context: boolean }

describe("issue #4158 m1: retained reclaim of an unapproved cross-check gated run makes forward progress", () => {
  it("ordinary retained route: the gate is re-presented, a bound approve applies and the run implements", TODO_4158, async t => {
    const c = await retainedStopAtGate(t, gatedClaim(), new GateExecutor([GATED_PLAN]));
    await assertForwardProgress(t, c);
  });

  it("memory capture refused at an idle gate (no running memory authority) then reclaim re-presents the gate and implements", TODO_4158, async t => {
    // newApi (inside gatedClaim) resets the negotiated features, so the memory registration follows it.
    const first = gatedClaim({ memory_episode: 3, memory_policy: MEMORY_POLICY, memory_intervention_count: 0 });
    const id = first.run_id;
    const fixture = await memoryFixture();
    const retired: RetireSnapshot[] = [];
    let stopped: unknown;
    try {
      const executor: Executor = { run: async ctx => {
        const gate = ctx.gatePlan!(GATED_PLAN);
        gate.catch(() => undefined);
        assert.ok(await until(() => gates(id).length === 1), "barrier: the idle human gate is persisted");
        // The real seam: at an idle gate the row is awaiting_approval, so this flight holds no running memory authority
        // (no context, not running, not resume-ready) and captureWorkerMemory refuses the capture with the retained stop.
        try { ctx.capturedMemory!(); } catch (error) { stopped = error; throw error; }
        throw new Error("the capture at an idle gate must be refused");
      } };
      const flight = runnerWith(() => ({ executor, homeDir }), fakeGitlab().gitlab, undefined, nullLogger(),
        { ...CHECKER_TIMING, memoryRuntime: fixture.memory, codexBoundaryDeadlineMs: 2000 });
      const internals = flight as unknown as { retireWorkerMemory: (f: { workerMemory?: Record<string, unknown> }, ...rest: unknown[]) => unknown };
      const retire = internals.retireWorkerMemory.bind(flight);
      t.mock.method(internals, "retireWorkerMemory", (f: { workerMemory?: Record<string, unknown> }, ...rest: unknown[]) => {
        const m = f.workerMemory;
        retired.push({ ended: m?.ended as boolean | undefined, hold: m?.hold !== undefined, running: m?.running as boolean | undefined,
          resumeReady: m?.resumeReady as boolean | undefined, context: m?.context !== undefined });
        return retire(f, ...rest);
      });
      try {
        await waitForTestEvent(flight.execute(first), "the first flight ended at the refused capture");
      } finally { flight.shutdown(); }
      assert.ok(stopped instanceof RetainedRecoveryStop, `barrier: the capture was refused with the retained stop (${String(stopped)}; statuses=${JSON.stringify(statuses(id))}; ${JSON.stringify(api.states.filter(s => s.runId === id).map(s => s.body.failure_reason))})`);
      // The stop came from the idle-gate branch of captureWorkerMemory, not from a memory hold.
      assert.ok(retired.some(r => r.ended === true && !r.hold && r.running === false && !r.resumeReady && !r.context),
        `route: the capture ended the memory flight with no hold and no authority (${JSON.stringify(retired)})`);
      assert.equal(retired.some(r => r.hold), false, "route: no memory hold was ever set");
      assert.equal(api.states.some(s => s.runId === id && s.body.recovery_cause === "worker_memory_pressure"), false, "route: no memory park was reported");
      assert.equal((await retainedJournalOf(first)).journal.memoryPark, undefined, "route: ordinary retained journal, no memory receipt");
      const c: ReclaimClaims = { first, id, revision: api.gateOf(id).revision, presentation: api.gateOf(id).presentationId! };
      await assertForwardProgress(t, c, { flight: { ...CHECKER_TIMING, memoryRuntime: fixture.memory, codexBoundaryDeadlineMs: 2000 } });
    } finally { await fixture.stop(); }
  });

  // GUARD coverage (not a red test): a genuine memory hold raised while the flight holds running memory authority during a
  // human revision turn at the gate. Pressure on a guarded command of the revision turn spends the last allowance
  // and the hold is parked, with the row still awaiting_approval, because it is a human-revision hold. The reclaim must
  // not implement and must not apply the pending revise.
  it("guard: a memory hold during a human revision turn at the gate leaves the reclaim without an implementation turn or an applied revise", async t => {
    const first = gatedClaim({ memory_episode: 3, memory_policy: MEMORY_POLICY, memory_intervention_count: 1 });
    const id = first.run_id;
    const fixture = await memoryFixture();
    try {
      const reservations: unknown[] = [];
      let used = 1;
      client.reserveMemoryIntervention = async request => {
        reservations.push(request);
        used++;
        return { ...request, admitted: true, authorizing: true, allowance: { limit: 2, used, remaining: 2 - used } };
      };
      client.reportMemoryInterventionOutcome = async request => ({ ...request, policy: MEMORY_POLICY, admitted: true, authorizing: false,
        allowance: { limit: 2, used, remaining: 2 - used } });
      let held: { workerMemory?: { hold?: { humanRevision: boolean } } } | undefined;
      const begin = fixture.memory.begin.bind(fixture.memory);
      t.mock.method(fixture.memory, "begin", (...args: Parameters<typeof begin>) => {
        const context = begin(...args);
        held = context.flight as typeof held;
        return context;
      });
      git.worktreeStatus = async () => [];
      let reviseId = -1;
      const executor: Executor = { run: async ctx => {
        // The memory context is begun while the flight is running (allowance 1 of 2 spent).
        const captured = ctx.capturedMemory!()!;
        const verdict = ctx.gatePlan!(GATED_PLAN);
        assert.ok(await until(() => gates(id).length === 1), "barrier: the human gate is persisted");
        api.setOwnershipStatus(id, "awaiting_approval", 1);
        const [revise] = send(id, row("revise_plan", "tighten the plan", { gate_binding: "bound", gate_revision: api.gateOf(id).revision }));
        reviseId = revise!.id;
        assert.equal((await verdict).kind, "revise", "the human revise reached the executor");
        // The revision turn runs a guarded command, then memory pressure hits it.
        const entry = captured.commands.register(captured.context, {
          source: "codex-model-command", toolId: "revision-tool", attemptId: "revision-attempt", command: "inert fixture",
          root: { pid: 10, startTime: "10" },
          observe: async () => { const time = performance.now(); return { available: true, complete: true, startedAtMs: time, completedAtMs: time,
            rows: [{ pid: 10, startTime: "10", rssBytes: 100 }] }; },
          cancel: async () => undefined, drain: async () => ({ confirmed: true }),
        });
        fixture.pressure(950);
        await captured.commands.watchOutcome(entry);
        throw new Error("the revision turn is stopped by the memory hold");
      } };
      const flight = runnerWith(() => ({ executor, homeDir }), fakeGitlab().gitlab, undefined, nullLogger(),
        { ...CHECKER_TIMING, memoryRuntime: fixture.memory, codexBoundaryDeadlineMs: 2000 });
      try {
        await waitForTestEvent(flight.execute(first), "the first flight ended at the memory hold");
      } finally { flight.shutdown(); }
      // The hold was genuinely raised and parked.
      assert.equal(reservations.length, 1, "one intervention was spent");
      assert.equal(held?.workerMemory?.hold?.humanRevision, true, "a memory hold was set for the human revision turn");
      const parks = api.states.filter(s => s.runId === id && s.body.recovery_cause === "worker_memory_pressure");
      assert.equal(parks.length, 1, "the hold was parked once");
      assert.deepEqual(statuses(id).slice(-2), ["awaiting_approval", "recovery_wait"], "parked from the awaiting_approval row");
      assert.ok(api.isAcked(id, reviseId), "the revise reached the flight");
      assert.equal(api.isApplied(id, reviseId), false, "the revise is still pending");
      // The reclaim.
      const c: ReclaimClaims = { first, id, revision: api.gateOf(id).revision, presentation: api.gateOf(id).presentationId! };
      const reclaimExecutor = new ImplementingExecutor([GATED_PLAN], { resumesAtGate: true });
      const before = gates(id).length;
      const reclaim = runnerWith(() => ({ executor: reclaimExecutor, homeDir }), fakeGitlab().gitlab, undefined, nullLogger(),
        { ...CHECKER_TIMING, memoryRuntime: fixture.memory, codexBoundaryDeadlineMs: 2000 });
      let ended = false;
      const done = reclaim.execute(reofferedClaim(c, 2, { memory_intervention_count: 2 })).finally(() => { ended = true; });
      try {
        await until(() => ended || gates(id).length > before, 5000);
      } finally { reclaim.shutdown(); await done.catch(() => undefined); }
      assert.equal(reclaimExecutor.implemented, 0, "no implementation turn ran on the reclaim");
      assert.equal(api.isApplied(id, reviseId), false, "the pending revise stays unapplied");
    } finally { await fixture.stop(); }
  });

  it("historical v1-release state: the switched credential and a retained work clone do not stall the reclaim", TODO_4158, async t => {
    // Persisted post-v1-release state, seeded directly (the legacy release producer is not invoked):
    //  - server: the stamp the release kept at generation 1 is not visible to a generation 2 claim (the api signals a
    //    switch only for the claim's current generation), so it has no fake counterpart; its observable result is the
    //    credential override the generation 2 claim carries (the switched secret).
    //  - worker: the retained clone holds uncommitted work and the HOME session is kept (the release's retained state).
    const first = gatedClaim({ secrets: { forge_pat: "fixture-forge-pat-000000", anthropic_oauth_token: OLD_TOKEN } });
    const c = await retainedStopAtGate(t, first, new WorkingGateExecutor([GATED_PLAN]));
    const retained = await retainedJournalOf(first);
    assert.equal(fs.readFileSync(path.join(retained.journal.clonePath, "ONLY_COPY.txt"), "utf8"), "work that only the retained clone holds");
    assert.equal(fs.readFileSync(path.join(homeDir, "session-proof"), "utf8"), "original session", "the HOME session is kept");
    const switched = { secrets: { ...first.secrets, anthropic_oauth_token: SWITCHED_TOKEN } };
    assert.notEqual(switched.secrets.anthropic_oauth_token, first.secrets.anthropic_oauth_token, "the generation 2 claim carries a different credential");
    await assertForwardProgress(t, c, { extra: switched, token: SWITCHED_TOKEN });
  });
});
