// Issue #4917: a reclaimed run with an owed plan revision whose api declines the reclaim's `running`
// report and keeps the run at `claimed`. The real runner, real client and real Claude executor run
// against the fake api with FakeApi.modelCrossCheckRunningRule on (it refuses that running report
// the way the api's SetRunRunning does). Only the provider boundary is faked.
import assert from "node:assert/strict";
import { it, type TestContext } from "node:test";
import { performance } from "node:perf_hooks";
import { setTimeout as delay } from "node:timers/promises";
import type { Logger } from "../src/log.js";
import type { ClaimResponse, StateRequest } from "../src/protocol.js";
import { WorkerMemoryRuntime } from "../src/worker-memory-runtime.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { api, client, fakeGitlab, installHarness, runnerWith } from "./runner-harness.js";
import { feed, freshClaim, gates, newApi, row, send, statuses } from "./gate-revision-harness.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";

installHarness();
const SOURCE = "# Source gate R";
const REVISED = "# Plan revised for the owed feedback";
const FEEDBACK = "Please add a rollback section 4917-owed-feedback";
const PRESENTATION = "00000000-0000-4000-8000-000000004917";

/** The acknowledgment of the retained source presentation: no revision ids. */
const isAck = (body: StateRequest): boolean =>
  body.status === "awaiting_approval" && body.presentation_id === PRESENTATION && body.revision_input_id === undefined;
const acks = (runId: string): StateRequest[] => api.states.filter(s => s.runId === runId && isAck(s.body)).map(s => s.body);
const ackPosts = (runId: string): StateRequest[] => api.stateWire.filter(w => w.runId === runId && isAck(w.body)).map(w => w.body);
const noticesAboutClaimed = (runId: string): string[] => feed(runId).filter(text => /found its run claimed/.test(text));
/** A flight that may not write the acknowledgment sent none, so its notice is the excluded kind, never "refused". */
const EXCLUDED = /found its run claimed after a declined running report; this flight cannot acknowledge that plan gate \(legacy gate, frozen milestones or worker memory enrollment\)\. This flight stops without starting the revision; the server will reschedule or park the run; cancel and redispatch if this repeats\.$/;

/** A gated, human-reviewed run reclaimed at generation 2 with a bound revise owed against gate 2, while
 *  the api keeps the run `claimed`: its refused running report never moved it. */
function scene(overrides: Partial<ClaimResponse> = {}) {
  newApi();
  api.planRevisionRetries = true;
  client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
  api.modelCrossCheckRunningRule = true;
  const claim = freshClaim(2, {
    auto_approve: false, plan_cross_check_gated: true, resume_phase: "awaiting_approval", plan_md: SOURCE,
    plan_approved: false, resume_plan_at: new Date(Date.now() - 60_000).toISOString(),
    resume_gate_revision: 2, resume_gate_presentation_id: PRESENTATION, ...overrides,
  });
  const id = claim.run_id;
  api.seedGate(id, { revision: 2, presentationId: PRESENTATION, payload: { plan_md: SOURCE } });
  api.setOwnershipStatus(id, "claimed", 2);
  const [owed] = send(id, row("revise_plan", FEEDBACK, { gate_binding: "bound", gate_revision: 2 }));
  return { claim, id, owed: owed! };
}

/** What the worker's ownership probes read, in order. */
function watchOwnership(t: TestContext, runId: string): string[] {
  const real = client.getRunOwnership.bind(client);
  const seen: string[] = [];
  t.mock.method(client, "getRunOwnership", async (...args: Parameters<typeof real>) => {
    const owned = await real(...args);
    if (args[0] === runId) seen.push(owned.status);
    return owned;
  });
  return seen;
}

/** A Claude provider that plans REVISED, recording what the world looked like at its FIRST start. */
function provider(s: { id: string; owed: { id: number } }, ownership: string[]) {
  const first: { at?: {
    acks: StateRequest[]; ownership: string[]; revision: number; presentation: string | null; applied: boolean;
  } } = {};
  const fixture = providerFixture("claude", n => {
    if (n === 1) first.at = {
      acks: acks(s.id).map(body => structuredClone(body)), ownership: [...ownership],
      revision: api.gateOf(s.id).revision, presentation: api.gateOf(s.id).presentationId,
      applied: api.isApplied(s.id, s.owed.id),
    };
    return { plan: REVISED };
  });
  return { ...fixture, first };
}

/** Runs one flight. `reach` fails fast, naming what it waited for, the moment the flight ends first. */
function drive(claim: ClaimResponse, executor: ReturnType<typeof providerFixture>["executor"],
  options: { logger?: Logger; memoryRuntime?: WorkerMemoryRuntime } = {}) {
  const flight = runnerWith(() => ({ executor }), fakeGitlab().gitlab, undefined, options.logger ?? nullLogger(), {
    planRevisionRetryPolicy: { random: () => 0, sleep: async (_ms, signal) => {
      signal.throwIfAborted();
      await delay(1, undefined, { signal });
    } },
    ...(options.memoryRuntime ? { memoryRuntime: options.memoryRuntime } : {}),
  });
  let ended = false;
  let failure: unknown;
  const done = flight.execute(claim).catch((error: unknown) => { failure = error; }).finally(() => { ended = true; });
  return {
    async reach(what: string, pred: () => boolean, ms = 8_000): Promise<void> {
      const end = Date.now() + ms;
      while (!pred()) {
        assert.ok(!ended, `the flight ended before: ${what}`);
        assert.ok(Date.now() < end, `timed out waiting for: ${what}`);
        await delay(5);
      }
    },
    async finish(ms = 10_000): Promise<void> {
      const timer = new AbortController();
      const timeout = delay(ms, undefined, { signal: timer.signal }).then(() => "timeout" as const, () => "aborted" as const);
      assert.notEqual(await Promise.race([done.then(() => "ended" as const), timeout]), "timeout", "the flight did not end");
      timer.abort();
      assert.equal(failure, undefined, "the flight ended with an error");
    },
    async stop(): Promise<void> { flight.shutdown(); await done; },
  };
}

type Run = ReturnType<typeof drive>;
type Provider = ReturnType<typeof provider>;

/** The shared outcome: one acknowledgment before the first provider start, then the owed revision persists. */
async function expectAcknowledgedThenRevised(
  s: ReturnType<typeof scene>, p: Provider, run: Run, options: { deliveries: number },
): Promise<void> {
  await run.reach("the first provider start", () => p.starts.length >= 1);
  const at = p.first.at!;
  assert.equal(at.acks.length, options.deliveries, "the acknowledgment was delivered before any provider start");
  for (const ack of at.acks) {
    assert.equal(ack.status, "awaiting_approval");
    assert.equal(ack.presentation_id, PRESENTATION);
    assert.equal(ack.expected_gate_revision, 2);
    assert.equal(ack.revision_input_id, undefined);
    assert.equal(ack.superseded_revision_input_ids, undefined);
    assert.equal(ack.claim_generation, 2);
  }
  assert.equal(at.ownership.at(-1), "awaiting_approval", "the last proof before the start read the acknowledged row");
  assert.ok(at.ownership.includes("claimed"), "the run was read at claimed first");
  assert.ok(!at.ownership.slice(0, at.ownership.indexOf("awaiting_approval")).some(status => status !== "claimed"));
  assert.equal(at.revision, 2, "a retain never advances the gate");
  assert.equal(at.presentation, PRESENTATION);
  assert.equal(at.applied, false, "the owed revision is still pending at the first start");
  await run.reach("the revised publication", () => gates(s.id).some(g => g.revision_input_id === s.owed.id));
  const revised = gates(s.id).find(g => g.revision_input_id === s.owed.id)!;
  assert.equal(revised.plan_md, REVISED);
  assert.equal(revised.expected_gate_revision, 2);
  assert.ok(api.isApplied(s.id, s.owed.id));
  assert.equal(p.starts.length, 1, "one provider start");
  assert.ok(p.starts[0]!.prompt.includes(FEEDBACK), "the owed feedback reached the provider");
  assert.equal(statuses(s.id).includes("failed"), false);
  assert.equal(noticesAboutClaimed(s.id).length, 0);
}

it("case A: a claimed reclaim acknowledges its retained gate once, then revises", async t => {
  const s = scene();
  const p = provider(s, watchOwnership(t, s.id));
  let atAck: { refusals: string[]; statuses: string[] } | undefined;
  api.onState(s.id, body => {
    if (atAck === undefined && isAck(body))
      atAck = { refusals: api.crossCheckRunningRefusals.filter(r => r.runId === s.id).map(r => r.status), statuses: statuses(s.id) };
  });
  const run = drive(s.claim, p.executor);
  try {
    await run.reach("the acknowledgment", () => atAck !== undefined);
    assert.ok(atAck!.refusals.length >= 1 && atAck!.refusals.every(status => status === "claimed"),
      "the api declined the reclaim's running report at claimed before the acknowledgment");
    assert.equal(atAck!.statuses.includes("running"), false, "no running state is recorded");
    await expectAcknowledgedThenRevised(s, p, run, { deliveries: 1 });
    assert.equal(acks(s.id).length, 1, "exactly one acknowledgment write in the whole flight");
    send(s.id, row("cancel"));
    await run.finish();
  } finally { await run.stop(); }
});

it("case B: a changed claim generation stops the flight without a write or a provider start", async t => {
  const s = scene();
  api.setOwnershipStatus(s.id, "claimed", 3);
  const p = provider(s, watchOwnership(t, s.id));
  const run = drive(s.claim, p.executor);
  try {
    await run.finish();
    assert.equal(gates(s.id).length, 0, "no awaiting_approval write of any kind");
    assert.equal(p.starts.length, 0);
    assert.equal(api.isApplied(s.id, s.owed.id), false);
    assert.equal(statuses(s.id).includes("failed"), false);
    assert.equal(noticesAboutClaimed(s.id).length, 0, "an ordinary source change posts no acknowledgment notice");
  } finally { await run.stop(); }
});

it("case C: a lost acknowledgment reply is retransmitted identically and the gate stays put", async t => {
  const s = scene();
  const p = provider(s, watchOwnership(t, s.id));
  api.afterPersistState(s.id, isAck, "drop"); // committed, then the reply is lost
  const run = drive(s.claim, p.executor);
  try {
    await expectAcknowledgedThenRevised(s, p, run, { deliveries: 2 });
    const posts = ackPosts(s.id);
    assert.equal(posts.length, 2, "the client retransmitted once");
    assert.deepEqual(posts[1], posts[0], "the retransmission is the identical body");
    assert.equal(api.gateRefusals.filter(r => r.runId === s.id).length, 0);
    send(s.id, row("cancel"));
    await run.finish();
  } finally { await run.stop(); }
});

it("case D: a claim with frozen execution milestones is never acknowledged; one notice, no start", async t => {
  const s = scene({ execution_milestones: [{ id: "m1", title: "x" }] });
  const p = provider(s, watchOwnership(t, s.id));
  const run = drive(s.claim, p.executor);
  try {
    await run.finish();
    assert.equal(gates(s.id).length, 0, "no acknowledgment and no other awaiting_approval write");
    assert.equal(p.starts.length, 0);
    assert.equal(api.isApplied(s.id, s.owed.id), false);
    assert.equal(statuses(s.id).includes("failed"), false);
    const notices = noticesAboutClaimed(s.id);
    assert.equal(notices.length, 1);
    assert.ok(notices[0]!.includes(`revision ${s.owed.id}`));
    assert.ok(notices[0]!.includes("generation 2"));
    assert.match(notices[0]!, EXCLUDED);
    assert.doesNotMatch(notices[0]!, /api refused|outcome of the plan gate acknowledgment is unknown/);
  } finally { await run.stop(); }
});

// Case E drives the real runner and a real WorkerMemoryRuntime with the same setup as
// runner-worker-memory-claude.test.ts (register the memory features, build the runtime over the shared client),
// not gate-switch-harness.ts: that harness's gateDrive defaults to a fresh generation-7 claim whose ownership is
// `running` and scripts a first planning turn followed by a credential-switch gate, so driving a reclaim at a
// retained source gate kept at `claimed` would mean overriding its ownership, claim, switch, script and flow defaults.
it("case E: a worker-memory-enrolled flight is never acknowledged; one notice, no start", async t => {
  const s = scene({ memory_episode: 3, memory_policy: { version: 1, max_interventions: 2 }, memory_intervention_count: 0 });
  api.memoryRegisterNonce = "claimed-reclaim-memory";
  api.setRegisterProtocolFeatures(["worker_memory_pressure_v1", "claim_generation_fence", "gate_revision_v1", "plan_revision_retry_v1"]);
  await client.register("memory-claimed-fixture", "base");
  const memoryRuntime = new WorkerMemoryRuntime({ enabled: true, reserveBytes: 100, hysteresisBytes: 100,
    sampleMs: 2, responseBudgetMs: 200, rearmMs: 10, maxInterventions: 2 }, client, nullLogger(), {
    reader: { sample: () => {
      const time = performance.now();
      return { available: true, sampleId: 1, startedAtMs: time, completedAtMs: time, currentBytes: 0, limitBytes: 1000,
        stat: { anon: 1, shmem: 0, slab_unreclaimable: 0, unevictable: 0, inactive_file: 0 },
        pressure: { some: { avg10: 0, avg60: 0, avg300: 0, total: 0 }, full: { avg10: 0, avg60: 0, avg300: 0, total: 0 } } };
    } },
  });
  const p = provider(s, watchOwnership(t, s.id));
  const run = drive(s.claim, p.executor, { memoryRuntime });
  try {
    await run.finish();
    assert.equal(gates(s.id).length, 0, "no acknowledgment and no other awaiting_approval write");
    assert.equal(p.starts.length, 0);
    assert.equal(api.isApplied(s.id, s.owed.id), false);
    const notices = noticesAboutClaimed(s.id);
    assert.equal(notices.length, 1);
    assert.ok(notices[0]!.includes(`revision ${s.owed.id}`));
    assert.match(notices[0]!, EXCLUDED);
    assert.doesNotMatch(notices[0]!, /api refused|outcome of the plan gate acknowledgment is unknown/);
  } finally { await run.stop(); await memoryRuntime.stop(); }
});

it("case F: an acknowledgment answered stale_claim ends through the runner's stale-claim path", async t => {
  const s = scene();
  api.failStateWhen(s.id, isAck, { httpStatus: 409, runStatus: "queued", disposition: "stale_claim" });
  const p = provider(s, watchOwnership(t, s.id));
  const { logger, lines } = recordingLogger();
  const run = drive(s.claim, p.executor, { logger });
  try {
    await run.finish();
    assert.equal(ackPosts(s.id).length, 1, "exactly one acknowledgment POST");
    assert.equal(p.starts.length, 0);
    assert.equal(statuses(s.id).includes("failed"), false, "no terminal report from a superseded claim");
    assert.match(JSON.stringify(lines), /run claim superseded server-side \(stale_claim\); stopping this flight/);
    assert.equal(noticesAboutClaimed(s.id).length, 0, "the runner's own stop is not explained a second time");
  } finally { await run.stop(); }
});

it("case G: an acknowledgment answered with a server wall park ends through the wall-park path", async t => {
  const s = scene();
  api.failStateWhen(s.id, isAck, { httpStatus: 409, runStatus: "paused", disposition: "stale_claim", holdReason: "budget_exhausted" });
  const p = provider(s, watchOwnership(t, s.id));
  const { logger, lines } = recordingLogger();
  const run = drive(s.claim, p.executor, { logger });
  try {
    await run.finish();
    assert.equal(ackPosts(s.id).length, 1, "exactly one acknowledgment POST");
    assert.equal(p.starts.length, 0);
    assert.equal(statuses(s.id).includes("failed"), false);
    assert.match(JSON.stringify(lines), /run parked server-side at its wall-clock limit/);
    assert.equal(noticesAboutClaimed(s.id).length, 0);
  } finally { await run.stop(); }
});
