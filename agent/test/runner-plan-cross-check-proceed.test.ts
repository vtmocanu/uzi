// #5338: an issues-mode run whose last automatic plan revision still reads REVISE implements the
// checked plan once the server permits it and has acknowledged the stored plan. Real RunRunner,
// client and git against the fake api.
import { beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { createHash, randomUUID } from "node:crypto";
import { MessageBatcher } from "../src/batcher.js";
import { REASON_ISSUES_PROMPT_DIFF_UNKNOWN } from "../src/runner.js";
import type { Executor, RunContext } from "../src/executor.js";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import type { PlanVerdict } from "../src/steering.js";
import type { PlanCrossCheckStateRequest } from "../src/client.js";
import type { ClaimResponse, StateRequest } from "../src/protocol.js";
import { nullLogger } from "./helpers.js";
import { api, client, homeDir, installHarness, runner, fakeGitlab,
  planWithMilestonesThenDoneQuery } from "./runner-harness.js";
import { newApi, gates, statuses, feed, until } from "./gate-revision-harness.js";
import { PROPOSAL, SUMMARY, assertUnverifiedBody, failedWires, issuesClaim } from "./prompt-diff-unknown-fixture.js";
import { FALLBACK_CASES, assertNoPublication, hermeticGit, runFallbackCase } from "./prompt-default-ref-fixture.js";
import { HELD_LINUX_ONLY, JOIN_TOKEN, heldServer } from "./runner-held-publication-fixture.js";
import { gitSpawningEffectRoot, providerFixture } from "./plan-revision-provider-fixture.js";

installHarness();
beforeEach(() => {
  newApi();
  api.checkedTransport = true;
  api.usageHandler = () => ({ status: 200, body: {} });
});

// Runner paths that reach native planning capture walk Linux /proc; Linux CI runs them.
const LINUX_CAPTURE = process.platform !== "linux" && "Linux /proc capture required";
const PLAN = "# PLAN\n- local proposal";
const NORMALIZED = "# PLAN\n- server normalized proposal";
const FINDING = "last-round-finding-sentinel";
const digest = "a".repeat(64);
const timing = { preparationMs: 100, backoffMs: [1, 2] as const, requestMs: 100, pollMs: 5 };

/** An issues-mode autopilot claim with required plan cross-check. */
function proceedClaim(overrides: Partial<ClaimResponse> = {}): ClaimResponse {
  const claim = issuesClaim({ claim_generation: 1, auto_approve: true, plan_cross_check_required: true, ...overrides });
  api.setInputClaimGeneration(claim.run_id, 1);
  return claim;
}

/** A spent revision budget that still reads REVISE, with the server's permission. */
function permitExhausted(generation = 1): void {
  api.crossCheckHandler = ({ runId, body }) => {
    const { stage: _stage, claim_generation: _generation, round = 1, ...candidate } = body;
    return { status: 200, body: { result: "candidate", round, candidate_digest: digest, candidate_generation: generation,
      checker_run_id: "11111111-1111-4111-8111-111111111111", verdict: "revise", reason_class: "revise",
      automatic_revision_limit: 0, automatic_rounds_enabled: true, proceed_on_exhausted: true,
      findings: { summary: FINDING, items: [] }, deadline_at: new Date(Date.now() + 60_000).toISOString(),
      candidate: { ...candidate, plan_md: NORMALIZED, milestones: [{ id: "m1", title: "canonical milestone" }],
        required_capabilities: [], required_tools: [], size_class: "s" },
      lead_last_seq: Math.max(0, ...api.messages(runId).map((m) => m.seq)), claim_generation: generation,
      plan_cross_check_settled: true, gate_revision: 0,
      current_plan_sha256: createHash("sha256").update("").digest("hex") } };
  };
}

const storesPlan = (body: StateRequest): boolean => body.status === "running" && body.candidate_digest === digest;
const planStores = (runId: string): StateRequest[] =>
  api.states.filter((s) => s.runId === runId && storesPlan(s.body)).map((s) => s.body);

/** Record every release of the checked transport; `refuse` makes the storage release fail. */
function watchReservation(events: string[], refuse = false): () => void {
  const reserve = MessageBatcher.prototype.reserveCandidateTransport;
  MessageBatcher.prototype.reserveCandidateTransport = function () {
    const reservation = reserve.call(this);
    return { ...reservation,
      release: () => { throw new Error("an exhausted plan is not released by the checker's decision"); },
      releaseAppliedStorage: (ack) => {
        const released = refuse ? false : reservation.releaseAppliedStorage(ack);
        events.push(`release:${released}`);
        return released;
      },
    };
  };
  return () => { MessageBatcher.prototype.reserveCandidateTransport = reserve; };
}

/** Observe the storage report as the real client sends it. The api appends its own activity
 *  message in that transaction, so the acknowledged cursor lies one past the worker's last. */
function watchStorage(events: string[], onAck?: (ack: Awaited<ReturnType<typeof client.reportPlanCrossCheckGateState>>) => typeof ack): { cursor: () => number } {
  let cursor = 0;
  const report = client.reportPlanCrossCheckGateState.bind(client);
  client.reportPlanCrossCheckGateState = async (runId, body, signal, opts) => {
    if (!storesPlan(body)) return report(runId, body, signal, opts);
    events.push("store");
    let ack = await report(runId, body, signal, opts);
    if (ack.reconciliation) {
      cursor = ack.reconciliation.leadLastSeq + 1;
      ack = { ...ack, reconciliation: { ...ack.reconciliation, leadLastSeq: cursor } };
    }
    events.push("ack");
    return onAck ? onAck(ack) : ack;
  };
  return { cursor: () => cursor };
}

function execute(claim: ClaimResponse, executor: Executor): Promise<void> {
  return runner(executor, fakeGitlab().gitlab, undefined, { planCrossCheckTiming: timing }).execute(claim);
}

/** An executor that opens the gate once and records what it was given. */
function gateOnce(events: string[], after?: (ctx: RunContext) => Promise<void>) {
  const verdicts: PlanVerdict[] = [];
  const contexts: RunContext[] = [];
  const executor: Executor = { run: async (ctx) => {
    contexts.push(ctx);
    const verdict = await ctx.gatePlan!(PLAN);
    events.push("verdict");
    verdicts.push(verdict);
    await after?.(ctx);
    return { branch: ctx.branch, summary: SUMMARY, proposal: PROPOSAL };
  } };
  return { executor, verdicts, contexts };
}

function assertProceeded(verdict: PlanVerdict | undefined): void {
  assert.ok(verdict?.kind === "approve" && verdict.approval === "cross_check_exhausted");
  assert.equal(verdict.canonical.plan, NORMALIZED);
  assert.deepEqual(verdict.canonical.milestones, [{ id: "m1", title: "canonical milestone" }]);
  assert.equal(verdict.canonical.candidate_digest, digest);
  assert.ok(!("findings" in verdict), "the last round's findings never leave the gate");
}

describe("issues-mode run proceeding on an exhausted plan check (#5338)", { skip: LINUX_CAPTURE }, () => {
  it("returns the exact server plan only after the applied storage ACK, with no human gate", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const events: string[] = [];
    const restore = watchReservation(events);
    const storage = watchStorage(events);
    const { executor, verdicts, contexts } = gateOnce(events);
    try {
      await execute(claim, executor);
    } finally { restore(); }
    assert.deepEqual(events, ["store", "ack", "release:true", "verdict"]);
    assertProceeded(verdicts[0]);
    assert.equal(contexts[0]!.issuesMode, true);
    assert.equal(gates(claim.run_id).length, 0);
    const [stored] = planStores(claim.run_id);
    assert.equal(stored!.plan_md, NORMALIZED);
    assert.deepEqual(stored!.milestones, [{ id: "m1", title: "canonical milestone" }]);
    assert.ok(statuses(claim.run_id).includes("completed"), JSON.stringify(statuses(claim.run_id)));
    const lines = feed(claim.run_id);
    assert.ok(lines.includes("autopilot (proceeded without approval): using your own agent templates"), JSON.stringify(lines));
    // The held frames are numbered from the server's cursor, after the message it inserted there.
    const held = api.messages(claim.run_id).find((m) => String(m.payload["text"] ?? "").startsWith("autopilot (proceeded"));
    assert.ok(held!.seq > storage.cursor(), `${held!.seq} > ${storage.cursor()}`);
    assert.ok(!api.messages(claim.run_id).some((m) => m.seq === storage.cursor()), "the server's number is left to it");
  });

  it("without the server's permission (older api) the human gate opens as before", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const answer = api.crossCheckHandler!;
    api.crossCheckHandler = async (request) => {
      const reply = await answer(request);
      delete (reply.body as Record<string, unknown>)["proceed_on_exhausted"];
      return reply;
    };
    const { executor, verdicts } = gateOnce([]);
    const done = runner(executor, fakeGitlab().gitlab, undefined, { planCrossCheckTiming: timing, planApprovalTimeoutMs: 300 })
      .execute(claim);
    await done;
    assert.equal(gates(claim.run_id).length, 1);
    assert.equal((gates(claim.run_id)[0] as PlanCrossCheckStateRequest).plan_cross_check_gate_reason, "revisions_exhausted");
    assert.equal(planStores(claim.run_id).filter((s) => s.status === "running").length, 0);
    assert.ok(!verdicts.some((v) => v.kind === "approve"));
  });

  it("a lost storage ACK is retried with the identical report before the plan is returned", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const events: string[] = [];
    const restore = watchReservation(events);
    api.afterPersistState(claim.run_id, storesPlan, "drop");
    const { executor, verdicts } = gateOnce(events);
    try { await execute(claim, executor); } finally { restore(); }
    const stores = planStores(claim.run_id);
    assert.equal(stores.length, 2);
    assert.deepEqual(stores[1], stores[0]);
    assert.deepEqual(events, ["release:true", "verdict"]);
    assertProceeded(verdicts[0]);
  });

  for (const refusal of ["400", "409", "stale claim"] as const) {
    it(`a refused storage report (${refusal}) never returns the plan and leaves nothing waiting`, async () => {
      const claim = proceedClaim();
      permitExhausted();
      const events: string[] = [];
      const restore = watchReservation(events);
      if (refusal === "400") api.failStateWhen(claim.run_id, storesPlan, { httpStatus: 400 });
      if (refusal === "409") api.failStateWhen(claim.run_id, storesPlan, { runStatus: "cancelled" });
      if (refusal === "stale claim") watchStorage([], (ack) => ({ ...ack, applied: false, staleClaim: true }));
      const { executor, verdicts } = gateOnce(events);
      try { await execute(claim, executor); } finally { restore(); }
      assert.equal(verdicts.length, 0);
      assert.deepEqual(events, [], "no release and no verdict");
      assert.equal(gates(claim.run_id).length, 0);
      assert.ok(!statuses(claim.run_id).includes("completed"));
      // A 409 is the run having moved on; a 400 is the api refusing the report.
      if (refusal === "400") {
        const failed = api.states.find((s) => s.runId === claim.run_id && s.body.status === "failed");
        assert.match(failed?.body.failure_reason ?? "", /^plan cross-check: /);
      }
    });
  }

  it("a release that fails after the ACK fails the run and leaves nothing waiting", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const events: string[] = [];
    const restore = watchReservation(events, true);
    let barrierReport: Promise<unknown> | undefined;
    const report = client.reportPlanCrossCheckGateState.bind(client);
    let context: RunContext | undefined;
    client.reportPlanCrossCheckGateState = async (runId, body, signal, opts) => {
      // A report made while the plan is being stored waits on the same barrier the release opens.
      if (storesPlan(body)) barrierReport = Promise.resolve(context!.reportIteration?.(1)).catch(() => undefined);
      return report(runId, body, signal, opts);
    };
    const { executor, verdicts } = gateOnce(events);
    try {
      await execute(claim, { run: (ctx) => { context = ctx; return executor.run(ctx); } });
    } finally { restore(); }
    await barrierReport;
    assert.equal(verdicts.length, 0);
    assert.deepEqual(events, ["release:false"]);
    const failed = api.states.find((s) => s.runId === claim.run_id && s.body.status === "failed");
    assert.match(failed?.body.failure_reason ?? "", /exhausted plan settlement receipts unavailable/);
  });

  it("the real SDK executor adopts the server plan and implements it only after the ACK", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const events: string[] = [];
    const restore = watchReservation(events);
    watchStorage(events);
    const prompts: string[] = [];
    const base = planWithMilestonesThenDoneQuery([{ id: "local", title: "local milestone" }]);
    let turns = 0;
    const queryFn: SdkQueryFn = (params) => {
      if (turns++ > 0) events.push("implement");
      const original = params.prompt;
      params.prompt = (async function* () {
        for await (const frame of original as AsyncIterable<{ message: { content: unknown } }>) {
          prompts.push(JSON.stringify(frame.message.content));
          yield frame as never;
        }
      })();
      return base(params);
    };
    try { await execute(claim, new SdkExecutor(nullLogger(), homeDir, { queryFn })); }
    finally { restore(); }
    assert.deepEqual(events, ["store", "ack", "release:true", "implement"]);
    const implement = prompts.slice(1).join("\n");
    assert.ok(implement.includes("server normalized proposal"), implement);
    assert.ok(implement.includes("canonical milestone"));
    assert.ok(!implement.includes("local milestone"));
    assert.ok(implement.includes("explicitly accepted for implementation"));
    assert.ok(implement.includes("Your plan was accepted for implementation."));
    assert.ok(implement.includes("Do not mention or quote the plan check in any proposal you write."));
    assert.ok(!implement.includes(FINDING));
    assertNeverSaysApproved(implement);
  });

  for (const applied of [true, false]) {
    it(`the real Codex executor ${applied ? "implements after an applied storage ACK" : "stops after a stale storage ACK"}`, async () => {
      const events: string[] = [];
      const fixture = providerFixture("codex", n => {
        if (n === 1) return { plan: PLAN };
        if (n === 2) events.push("implement");
        return { done: true };
      }, false, { deps: { deferRegistryTeardown: true, launchEffectRoot: gitSpawningEffectRoot() } });
      const claim = proceedClaim({
        plan_cross_check_codex_lead: true,
        secrets: { forge_pat: "fixture-forge-pat-000000", codex: fixture.credential },
      });
      permitExhausted();

      const restore = watchReservation(events);
      watchStorage(events, ack => applied ? ack : { ...ack, applied: false, staleClaim: true });
      let releaseAck!: () => void;
      api.afterPersistState(claim.run_id, storesPlan, new Promise<void>(resolve => { releaseAck = resolve; }));
      const r = runner(fixture.executor, fakeGitlab().gitlab, undefined, {
        planCrossCheckTiming: timing, planApprovalTimeoutMs: 2000,
      });
      const done = r.execute(claim);
      try {
        assert.ok(await until(() => planStores(claim.run_id).length === 1), "Codex submitted a plan storage report");
        assert.deepEqual(events, ["store"], "the storage ACK is still held");
        assert.equal(fixture.starts.length, 1, "only planning may run before storage is acknowledged");

        releaseAck();
        await done;
        assert.equal(gates(claim.run_id).length, 0);
        if (!applied) {
          assert.deepEqual(events, ["store", "ack"]);
          assert.equal(fixture.starts.length, 1, "a stale ACK admits no implementation turn");
          assert.ok(!statuses(claim.run_id).includes("completed"));
          return;
        }

        assert.deepEqual(events, ["store", "ack", "release:true", "implement"]);
        assert.ok(statuses(claim.run_id).includes("completed"),
          JSON.stringify({ statuses: statuses(claim.run_id), failures: failedWires(claim.run_id) }));
        assert.ok(fixture.starts.length > 1, "the applied ACK admits implementation");
        const implement = fixture.starts[1]!.prompt;
        assert.ok(implement.includes(NORMALIZED), implement);
        assert.ok(implement.includes("canonical milestone"), implement);
        assert.ok(!implement.includes(FINDING), implement);
        assertNeverSaysApproved(implement);
      } finally {
        releaseAck();
        r.shutdown();
        try { await done; } finally { restore(); }
      }
    });
  }

  it("a credential switch during storage waits for the ACK, is then served, and nothing is stashed", async () => {
    const claim = proceedClaim();
    permitExhausted();
    const events: string[] = [];
    const restore = watchReservation(events);
    watchStorage(events);
    let releaseAck!: () => void;
    api.afterPersistState(claim.run_id, storesPlan, new Promise<void>((resolve) => { releaseAck = resolve; }));
    let delivered = false;
    const getInputs = client.getInputs.bind(client);
    client.getInputs = async (runId) => {
      const result = await getInputs(runId);
      if (runId === claim.run_id && result.credentialSwitch?.generation === 1) delivered = true;
      return result;
    };
    const switches: string[] = [];
    api.onState(claim.run_id, (b) => {
      if (b.status.startsWith("credential_switch")) { switches.push(b.status); events.push("switch"); }
    });
    const query = planWithMilestonesThenDoneQuery(undefined);
    let turns = 0;
    const queryFn: SdkQueryFn = (params) => { if (turns++ > 0) events.push("implement"); return query(params); };
    const done = execute(claim, new SdkExecutor(nullLogger(), homeDir, { queryFn }));
    try {
      assert.ok(await until(() => planStores(claim.run_id).length === 1));
      api.requestCredentialSwitch(claim.run_id, 1);
      assert.ok(await until(() => delivered));
      await new Promise((resolve) => setTimeout(resolve, 50));
      assert.deepEqual(switches, [], "the switch waits while the reservation is held");
      assert.deepEqual(events, ["store"]);
      releaseAck();
      await done;
    } finally { releaseAck(); restore(); }
    assert.ok(switches.length > 0, "the waiting switch is served");
    assert.ok(events.indexOf("release:true") < events.indexOf("switch"), JSON.stringify(events));
    assert.equal(planStores(claim.run_id).length, 1, "the stored plan is never stored again");
    assert.equal(api.crossCheckRequests.filter((r) => r.method === "POST").length, 1, "never resubmitted");
    assert.ok(!statuses(claim.run_id).includes("failed"), JSON.stringify(statuses(claim.run_id)));
  });

  it("a pause on a proceeded run is refused and the run continues", async () => {
    const claim = proceedClaim();
    permitExhausted();
    // The api fences checkpoint publication of a proceeded run.
    let publications = 0;
    client.publishCheckpoint = async (_run, _tip, pack) => {
      publications++;
      for await (const chunk of pack) assert.ok(chunk.length);
      return { ok: true, body: { published: false, ref: "refs/uzi-checkpoints/test", reason: "unsupported" } };
    };
    const parked: (boolean | undefined)[] = [];
    const { executor, verdicts } = gateOnce([], async (ctx) => {
      // A commit that its revert undoes: there is something to checkpoint and nothing to publish.
      const identity = ["-c", "user.name=t", "-c", "user.email=t@example.test"];
      fs.writeFileSync(path.join(ctx.worktreePath, "SCRATCH.txt"), "work before the pause\n");
      hermeticGit(ctx.worktreePath, ["add", "SCRATCH.txt"]);
      hermeticGit(ctx.worktreePath, [...identity, "commit", "-m", "work"]);
      hermeticGit(ctx.worktreePath, [...identity, "revert", "--no-edit", "HEAD"]);
      parked.push(await ctx.parkForPause?.({ completedCount: 0 }));
    });
    await execute(claim, executor);
    assertProceeded(verdicts[0]);
    assert.ok(publications > 0, "the pause tried to checkpoint");
    assert.deepEqual(parked, [false]);
    assert.ok(statuses(claim.run_id).includes("pause_failed"), JSON.stringify(statuses(claim.run_id)));
    assert.ok(!statuses(claim.run_id).includes("paused"));
    assert.ok(statuses(claim.run_id).includes("completed"));
  });

  it("only an issues-mode claim tells its executor so", async () => {
    const claim = proceedClaim({ config: { output_mode: "mr" }, plan_cross_check_required: false });
    const contexts: RunContext[] = [];
    await execute(claim, { run: async (ctx) => { contexts.push(ctx); return { branch: ctx.branch }; } });
    assert.equal(contexts[0]!.issuesMode, undefined);
  });
});

describe("a proceeded run publishes nothing (#5338)", { skip: LINUX_CAPTURE || HELD_LINUX_ONLY }, () => {
  for (const fallback of FALLBACK_CASES) {
    it(`rejects ${fallback.name} without a push, MR, checkpoint or held ref`, async () => {
      const claim = { run_id: randomUUID(), claim_generation: 71, inventory_guarded: true, auto_approve: true,
        plan_cross_check_required: true };
      api.setInputClaimGeneration(claim.run_id, claim.claim_generation);
      permitExhausted(claim.claim_generation);
      const held = heldServer(claim);
      held.heldAnswer = () => ({ ok: false, reason: "excluded_origin", httpStatus: 409 });
      const { executor, verdicts } = gateOnce([], async (ctx) => {
        fs.writeFileSync(path.join(ctx.worktreePath, "CHANGE.txt"), "the change a proceeded run must not publish\n");
        hermeticGit(ctx.worktreePath, ["add", "CHANGE.txt"]);
        hermeticGit(ctx.worktreePath, ["-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-m", "change"]);
      });
      const run = await runFallbackCase(fallback, { executor, claim, joinToken: JOIN_TOKEN });
      assertProceeded(verdicts[0]);
      assertNoPublication(run);
      const failed = failedWires(claim.run_id);
      assert.equal(failed.length, 1, "exactly one failed report");
      assertUnverifiedBody(failed[0]!, true, REASON_ISSUES_PROMPT_DIFF_UNKNOWN);
      assert.equal(held.heldCalls.length, fallback.heldRangeUnresolved ? 0 : 1,
        fallback.heldRangeUnresolved ? "no held ref request without a pack floor" : "the server refused the held ref request");
      assert.ok(held.finals.every((f) => f.disposition?.kind !== "held_publication"), "no held ref was created");
      assert.equal(held.archiveUploads(), 1, "the work is preserved in a private archive");
    });
  }
});

/** No sentence says a plan was approved. Tag names and the reminder scoped to issue runs are not
 *  statements about this run's plan. */
function assertNeverSaysApproved(text: string): void {
  const prose = text.replace(/<\/?approved_[a-z_]+>/g, "")
    .replaceAll("when the approved plan permits leaving the issue open", "");
  const hit = prose.search(/\bapproved\b/i);
  assert.equal(hit, -1, prose.slice(Math.max(0, hit - 120), hit + 120));
}
