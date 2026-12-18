import assert from "node:assert/strict";
import { it } from "node:test";
import type { SDKUserMessage } from "@anthropic-ai/claude-agent-sdk";
import type { StateAck } from "../src/protocol.js";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import { freshClaim, gates, newApi, row, send, statuses, until } from "./gate-revision-harness.js";
import { nullLogger } from "./helpers.js";
import { executeUntilItEnds } from "./planning-wall-park-flight.js";
import { api, assistant, client, fakeGitlab, homeDir, installHarness, resultOk, runnerWith } from "./runner-harness.js";

installHarness();

const SOURCE = "# Submitted plan";
const REVISED = "# Revised plan with rollback";
const QUESTION = { question: "Which target?", header: "Target" };
const ANSWER = "Use the staging database";
const PRESENTATION = "00000000-0000-4000-8000-000000005155";
// A positive duration rounds to 0 ms at the executor's wall-clock resolution.
const CONFIG = { run_timeout_seconds: 0.0001 };

it("zero local wall parks initial Claude planning on the runner before any provider dispatch", async () => {
  newApi();
  api.modelWallParkRow = true;
  const claim = freshClaim(1, { config: CONFIG });
  api.setOwnershipStatus(claim.run_id, "claimed", 1);
  let queries = 0;
  const queryFn: SdkQueryFn = () => {
    queries++;
    throw new Error("unexpected query at the wall");
  };
  const executor = new SdkExecutor(nullLogger(), homeDir, { queryFn });
  const { gitlab, calls } = fakeGitlab();
  const runner = runnerWith(() => ({ executor, homeDir }), gitlab);
  await executeUntilItEnds(runner, claim);

  assert.equal(queries, 0);
  assert.equal(api.wallParkRequests.length, 1);
  assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused");
  assert.equal(api.holdReasonOf(claim.run_id), "budget_exhausted");
  assert.deepEqual(gates(claim.run_id), []);
  assert.equal(statuses(claim.run_id).some(status => status === "failed" || status === "completed"), false);
  assert.equal(calls.length, 0);
});

for (const crossCheckGated of [false, true]) {
  const duringRevision = crossCheckGated ? "awaiting_approval" : "running";
  const settlementStatus = crossCheckGated ? "clarification_settled" : "running";
  it(`a reclaimed owner revision dispatches at ${duringRevision} with zero wall, clarifies, settles, then parks after approval`, async t => {
    newApi();
    api.planRevisionRetries = true;
    api.modelCrossCheckRunningRule = true;
    api.modelOrdinaryRunningRule = true;
    api.modelWallParkRow = true;
    client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1", "clarification_revision_settlement_v1"];
    const claim = freshClaim(2, {
      config: CONFIG,
      auto_approve: false,
      plan_cross_check_gated: crossCheckGated,
      resume_phase: "awaiting_approval",
      plan_md: SOURCE,
      plan_approved: false,
      resume_plan_at: new Date(Date.now() - 60_000).toISOString(),
      resume_gate_revision: 2,
      resume_gate_presentation_id: PRESENTATION,
    });
    const id = claim.run_id;
    api.seedGate(id, { revision: 2, presentationId: PRESENTATION, payload: { plan_md: SOURCE } });
    api.setOwnershipStatus(id, "claimed", 2);
    const [owed] = send(id, row("revise_plan", "Add rollback details", { gate_binding: "bound", gate_revision: 2 }));
    // Keep ownership probes in step with the question transitions scripted by the fake API.
    api.onState(id, body => {
      if (body.status === "awaiting_input") api.setOwnershipStatus(id, "awaiting_input", 2);
    });
    api.stateAckWire = (body, run) => {
      if (!crossCheckGated || body.status !== "clarification_settled") return undefined;
      api.setOwnershipStatus(id, "awaiting_approval", 2);
      return { status: 200, body: { run: { ...run, status: "awaiting_approval" }, disposition: "clarification_settled" } };
    };
    let questionId: string | undefined;
    let settlementAck: StateAck | undefined;
    const reportState = client.reportState.bind(client);
    t.mock.method(client, "reportState", async (...args: Parameters<typeof reportState>) => {
      const afterQuestion = args[0] === id && questionId !== undefined && args[1].status === settlementStatus;
      const ack = await reportState(...args);
      if (afterQuestion) settlementAck = ack;
      return ack;
    });
    let releaseAck!: () => void;
    const heldAck = new Promise<void>(resolve => { releaseAck = resolve; });
    const starts: { status?: string; revisionApplied: boolean; prompt: string; ack?: StateAck }[] = [];
    const queryFn: SdkQueryFn = params => {
      const turn = starts.length;
      const start: (typeof starts)[number] = {
        revisionApplied: api.isApplied(id, owed!.id),
        prompt: "",
        ack: settlementAck,
      };
      starts.push(start);
      return (async function* () {
        assert.ok(turn < 2, "only the two owner revision turns dispatch at zero wall");
        start.status = (await client.getRunOwnership(id)).status;
        for await (const frame of params.prompt) start.prompt += JSON.stringify((frame as SDKUserMessage).message.content);
        if (turn === 0) {
          yield assistant([{ type: "tool_use", id: "ask_user", name: "mcp__uzi__ask_user", input: { questions: [QUESTION] } }]);
        } else {
          yield assistant([{ type: "tool_use", id: "revised", name: "mcp__uzi__submit_plan", input: { plan_md: REVISED } }]);
        }
        yield resultOk();
      })();
    };
    const executor = new SdkExecutor(nullLogger(), homeDir, { queryFn });
    const { gitlab, calls } = fakeGitlab();
    const runner = runnerWith(() => ({ executor, homeDir }), gitlab);
    let ended = false;
    const flight = runner.execute(claim).finally(() => { ended = true; });
    void flight.catch(() => undefined);
    try {
      const questionReport = () => api.states.find(s => s.runId === id && s.body.status === "awaiting_input");
      assert.ok(await until(() => ended || questionReport() !== undefined), "the clarification park became observable");
      const parked = questionReport();
      assert.ok(parked?.body.open_question_id, "the first revision turn parked with an open question");
      questionId = parked.body.open_question_id;
      assert.deepEqual(api.messages(id).find(m => m.kind === "question")?.payload, {
        question_id: questionId, questions: [QUESTION],
      });
      assert.equal(starts.length, 1);
      assert.equal(api.wallParkRequests.length, 0);

      const runningRefusalsBeforeAnswer = api.crossCheckRunningRefusals.length;
      api.afterPersistState(id, body => body.status === settlementStatus, heldAck);
      const [answer] = send(id, row("answer", JSON.stringify({ question_id: questionId, answers: [ANSWER] })));
      const answerReports = () => api.states.slice(api.states.indexOf(parked) + 1).filter(s => s.runId === id);
      assert.ok(await until(() => ended || answerReports().some(s => s.body.status === settlementStatus)),
        "the clarification settlement request became observable");
      const settlement = answerReports().find(s => s.body.status === settlementStatus)?.body;
      assert.ok(settlement, "the owner answer triggered its settlement report");
      assert.ok(api.isApplied(id, answer!.id), "the answer was applied before the settlement report");
      assert.equal(settlement.claim_generation, 2);
      assert.deepEqual(settlement.clarification_settlement, crossCheckGated
        ? { question_id: questionId, revision_input_id: owed!.id, gate_revision: 2 }
        : undefined);
      assert.equal(api.gateOf(id).revision, 2);
      assert.equal(api.isApplied(id, owed!.id), false);
      assert.equal(starts.length, 1, "the held clarification ACK blocks the next provider turn");
      assert.equal(api.wallParkRequests.length, 0);
      releaseAck();

      assert.ok(await until(() => ended || api.isApplied(id, owed!.id)), "revision disposition became observable");
      assert.deepEqual(starts.map(({ status, revisionApplied }) => ({ status, revisionApplied })), [
        { status: duringRevision, revisionApplied: false },
        { status: duringRevision, revisionApplied: false },
      ]);
      assert.match(starts[0]!.prompt, /Add rollback details/);
      assert.ok(starts[1]!.prompt.includes(ANSWER), "the second provider turn received the owner's answer");
      const ackAtSecondTurn = starts[1]!.ack;
      assert.equal(ackAtSecondTurn?.applied, true, "the client received the settlement ACK before the second provider turn");
      assert.equal(ackAtSecondTurn?.status, duringRevision);
      assert.equal(ackAtSecondTurn?.clarificationSettled === true, crossCheckGated);
      assert.deepEqual(answerReports().filter(s => s.body.status === "running" || s.body.status === "clarification_settled")
        .map(s => s.body.status), [settlementStatus]);
      assert.equal(api.crossCheckRunningRefusals.length, runningRefusalsBeforeAnswer,
        "answering the clarification caused no refused running report");
      assert.ok(api.isApplied(id, owed!.id), "publishing the revised gate settled the owed revision");
      const revisedGate = gates(id).find(g => g.plan_md === REVISED);
      assert.equal(revisedGate?.revision_input_id, owed!.id);
      assert.equal(api.gateOf(id).revision, 3);
      assert.equal((await client.getRunOwnership(id)).status, "awaiting_approval");
      assert.equal(api.wallParkRequests.length, 0);
      const [approval] = send(id, row("approve_plan", null, { gate_binding: "bound", gate_revision: 3 }));
      assert.ok(await until(() => ended), "the flight ended after revised approval");
      await flight;
      assert.ok(api.isApplied(id, approval!.id));
      assert.equal(api.wallParkRequests.length, 1);
      assert.equal((await client.getRunOwnership(id)).status, "paused");
      assert.equal(api.holdReasonOf(id), "budget_exhausted");
      assert.equal(statuses(id).some(status => status === "failed" || status === "completed"), false);
      assert.equal(starts.length, 2);
      assert.equal(calls.length, 0);
    } finally {
      releaseAck();
      runner.shutdown();
      await flight;
    }
  });
}
