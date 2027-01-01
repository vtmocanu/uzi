// #5338: when checkPlan may hand the runner an exhausted REVISE to implement. Every other row of
// the table keeps the human gate (or the ordinary decision) of a worker without the feature.
import assert from "node:assert/strict";
import { test } from "node:test";
import { checkPlan } from "../src/plan-cross-check-gate.js";
import type { PlanCrossCheckCandidate, PlanCrossCheckResponse, WorkerClient } from "../src/client.js";
import type { CandidateStorageReservation, MessageBatcher } from "../src/batcher.js";

const structural: PlanCrossCheckCandidate = { plan_md: "plan", milestones: [], required_capabilities: [],
  required_tools: [], size_class: "s", base_commit: "b".repeat(40), planning_diff: "" };
type Snapshot = Extract<PlanCrossCheckResponse, { result: "candidate" }>;
const deadline = new Date(Date.now() + 600_000).toISOString();
function snapshot(candidate: PlanCrossCheckCandidate, overrides: Partial<Snapshot>): Snapshot {
  return { result: "candidate", round: 3, candidate_generation: 3,
    candidate_digest: candidate.semantic_candidate?.digest ?? "a".repeat(64), candidate,
    checker_run_id: "00000000-0000-0000-0000-000000000001",
    deadline_at: deadline, lead_last_seq: 0,
    verdict: "revise", reason_class: "revise", automatic_revision_limit: 2, automatic_rounds_enabled: true,
    findings: null, proceed_on_exhausted: true, ...overrides };
}

async function decide(options: {
  response?: Partial<Snapshot>; polls?: Partial<Snapshot>[]; issuesMode?: boolean; mode?: "required" | "gated";
  round?: number; candidate?: PlanCrossCheckCandidate;
} = {}) {
  const candidate = options.candidate ?? structural;
  const round = options.round ?? 3;
  const releases: unknown[] = [];
  const reservation: CandidateStorageReservation = {
    prepare: async () => ({ prepared: true, tail: 0 }),
    markSubmitted: () => {},
    cancel: () => {},
    release: (proof) => { releases.push(proof); return true; },
    releaseAppliedGate: () => { throw new Error("the decision releases nothing at a gate"); },
    releaseAppliedStorage: () => { throw new Error("the decision releases nothing at storage"); },
  };
  const batcher = { reserveCandidateTransport: () => reservation,
    usage: { drainConfirmed: async () => true, hasUnconfirmedLoss: false, inactive: false } } as unknown as MessageBatcher;
  const polls = [...(options.polls ?? [])];
  const client = {
    submitPlanCrossCheck: async () => snapshot(candidate, { round, ...options.response }),
    planCrossCheckStatus: async () => snapshot(candidate, { round, ...polls.shift() }),
  } as unknown as WorkerClient;
  const result = await checkPlan({ client, runId: "run", generation: 3, candidate, batcher,
    signal: new AbortController().signal, timing: { pollMs: 0, backoffMs: [0, 0] }, round,
    allowAutomaticRevision: true, issuesMode: options.issuesMode ?? true, mode: options.mode ?? "required" });
  return { result, releases, reservation };
}

test("an exhausted REVISE the server permits keeps its reservation and carries the checked candidate", async () => {
  const { result, releases, reservation } = await decide();
  assert.equal(result.kind, "proceed_exhausted");
  if (result.kind !== "proceed_exhausted") return;
  assert.equal(result.response.candidate_digest, "a".repeat(64));
  assert.deepEqual(result.response.candidate, structural);
  assert.equal(result.reservation, reservation);
  assert.deepEqual(releases, [], "nothing releases before the storage ACK");
});

test("a zero revision budget is exhausted at the first round", async () => {
  const { result } = await decide({ round: 1, response: { automatic_revision_limit: 0 } });
  assert.equal(result.kind, "proceed_exhausted");
});

test("a permission first seen on a poll is honoured, and is no part of the candidate's identity", async () => {
  const pending = { verdict: "pending" as const, reason_class: "" as const, proceed_on_exhausted: undefined };
  const { result } = await decide({ response: pending, polls: [pending, {}] });
  assert.equal(result.kind, "proceed_exhausted");
});

for (const [name, response] of [
  ["absent (older api)", { proceed_on_exhausted: undefined }],
  ["false", { proceed_on_exhausted: false }],
  ["a string", { proceed_on_exhausted: "true" as unknown as boolean }],
  ["a number", { proceed_on_exhausted: 1 as unknown as boolean }],
] as const) {
  test(`permission ${name}: the exhausted REVISE opens the human gate`, async () => {
    const { result } = await decide({ response });
    assert.equal(result.kind, "human");
    if (result.kind !== "human") return;
    assert.equal(result.fields.plan_cross_check_gate_reason, "revisions_exhausted");
  });
}

test("a run that is not issues-mode opens the human gate", async () => {
  const { result } = await decide({ issuesMode: false });
  assert.equal(result.kind === "human" && result.fields.plan_cross_check_gate_reason, "revisions_exhausted");
});

test("gated mode opens the human gate", async () => {
  const { result } = await decide({ mode: "gated" });
  assert.equal(result.kind, "human");
});

test("a semantic candidate opens the human gate", async () => {
  const candidate: PlanCrossCheckCandidate = { ...structural, candidate_identity_version: "semantic_v1",
    semantic_candidate: { digest: "c".repeat(64) } as NonNullable<PlanCrossCheckCandidate["semantic_candidate"]> };
  const { result } = await decide({ candidate });
  assert.equal(result.kind === "human" && result.fields.plan_cross_check_gate_reason, "revisions_exhausted");
});

test("a budget that is not exhausted asks for another revision", async () => {
  const { result } = await decide({ round: 2 });
  assert.equal(result.kind, "revise");
});

test("a BLOCK opens the human gate whatever the field says", async () => {
  const { result } = await decide({ response: { verdict: "block", reason_class: "block" } });
  assert.equal(result.kind === "human" && result.fields.plan_cross_check_gate_reason, "block");
});
