import assert from "node:assert/strict";
import { it } from "node:test";
import type { SDKUserMessage } from "@anthropic-ai/claude-agent-sdk";
import { SdkExecutor, type SdkQueryFn } from "../src/sdk-executor.js";
import { freshClaim, gates, newApi, row, send, statuses, until } from "./gate-revision-harness.js";
import { nullLogger } from "./helpers.js";
import { executeUntilItEnds } from "./planning-wall-park-flight.js";
import { api, assistant, client, fakeGitlab, homeDir, installHarness, resultOk, runnerWith } from "./runner-harness.js";

installHarness();

const SOURCE = "# Submitted plan";
const REVISED = "# Revised plan with rollback";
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
  it(`a reclaimed owner revision dispatches at ${duringRevision} with zero wall, settles, then parks after approval`, async () => {
    newApi();
    api.planRevisionRetries = true;
    api.modelCrossCheckRunningRule = true;
    api.modelOrdinaryRunningRule = true;
    api.modelWallParkRow = true;
    client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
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
    const starts: { status: string | undefined; revisionApplied: boolean; prompt: string }[] = [];
    const queryFn: SdkQueryFn = params => (async function* () {
      let prompt = "";
      for await (const frame of params.prompt) prompt += JSON.stringify((frame as SDKUserMessage).message.content);
      starts.push({
        status: (await client.getRunOwnership(id)).status,
        revisionApplied: api.isApplied(id, owed!.id),
        prompt,
      });
      assert.equal(starts.length, 1, "only the owner revision dispatches at zero wall");
      yield assistant([{ type: "tool_use", id: "revised", name: "mcp__uzi__submit_plan", input: { plan_md: REVISED } }]);
      yield resultOk();
    })();
    const executor = new SdkExecutor(nullLogger(), homeDir, { queryFn });
    const { gitlab, calls } = fakeGitlab();
    const runner = runnerWith(() => ({ executor, homeDir }), gitlab);
    let ended = false;
    const flight = runner.execute(claim).finally(() => { ended = true; });
    void flight.catch(() => undefined);
    try {
      assert.ok(await until(() => ended || api.isApplied(id, owed!.id)), "revision disposition became observable");
      assert.deepEqual(starts.map(({ status, revisionApplied }) => ({ status, revisionApplied })), [
        { status: duringRevision, revisionApplied: false },
      ]);
      assert.match(starts[0]!.prompt, /Add rollback details/);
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
      assert.equal(starts.length, 1);
      assert.equal(calls.length, 0);
    } finally {
      runner.shutdown();
      await flight;
    }
  });
}
