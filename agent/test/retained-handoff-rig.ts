// Issue #4158: the shared rig of the retained same-gate handoff runner scenarios. A first flight parks at its wall and
// leaves a real retained journal; the second claim is the gate resume the handoff may take over. The executor is a
// recording stand-in for the SDK executor (resumesAtGate + consumesResumedGateVerdict): it takes the handoff's approve as
// the gate's verdict, or on the legacy path reads the replayed gate event and presents the gate through ctx.gatePlan, and
// then ends the run, so every scenario can state whether an implementation turn (provider implementation start) began.
import assert from "node:assert/strict";
import path from "node:path";
import { randomUUID } from "node:crypto";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import { PlanRejectedError, type Executor, type ExecutorResult, type RunContext } from "../src/executor.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { RunRunner, RunnerOptions } from "../src/runner.js";
import { RUN_REGISTRATION_EVIDENCE_FEATURE } from "../src/protocol.js";
import { recordingLogger } from "./helpers.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { CredentialSwitchOpLedger } from "../src/credential-switch-op-ledger.js";
import { api, client, fakeGitlab, fx, homeDir, installHarness, runnerWith } from "./runner-harness.js";
import { feed, freshClaim, gates, newApi, statuses } from "./gate-revision-harness.js";

export { installHarness };
export const PLAN = "# PERSISTED PLAN\n- the plan the human was shown";
export const MILESTONES = [{ id: "m1", title: "first cut" }];
export const PRESENTED = { required_capabilities: ["docker"], required_tools: ["uzi-presented-tool"], size_class: "l" };
export const PRESENTATION = "0f5c2d4e-1111-4a2b-8c3d-000000000001";
export const REVISION = 2;
export const NONCE = "nonce-handoff-0001";
export const HOLD_ID = "0f5c2d4e-2222-4a2b-8c3d-000000000002";
export const REPO_ID = "0f5c2d4e-3333-4a2b-8c3d-000000000003";

/** What the stand-in executor saw: one entry per run() call. */
export interface ExecutorStart {
  /** The approve a retained handoff handed it (never a presented gate). */
  resumedGateVerdict: ReturnType<typeof Object> | undefined;
  /** Whether ctx.takeResumedGateEvent was wired. */
  hadResumedEventTaker: boolean;
  /** The verdict the legacy path read from ctx.gatePlan, when it presented. */
  gateVerdict?: string;
  /** Whether this start is an implementation start (the gate verdict was an approve). */
  implementation: boolean;
  /** The kind of the replayed gate event the legacy path read before presenting (e.g. a queued revise), if any. */
  replayed?: string;
}

export class HandoffExecutor implements Executor {
  readonly resumesAtGate = true;
  readonly consumesResumedGateVerdict = true;
  readonly starts: ExecutorStart[] = [];
  /** Held before the legacy path presents its gate. */
  beforeGate: Promise<void> | undefined;
  async run(ctx: RunContext): Promise<ExecutorResult> {
    const start: ExecutorStart = { resumedGateVerdict: ctx.resumedGateVerdict, hadResumedEventTaker: ctx.takeResumedGateEvent !== undefined, implementation: false };
    this.starts.push(start);
    if (ctx.resumedGateVerdict !== undefined) {
      start.implementation = ctx.resumedGateVerdict.kind === "approve";
      throw new Error("implementation reached (handoff)");
    }
    if (ctx.takeResumedGateEvent) {
      const pending = await ctx.takeResumedGateEvent(ctx.signal);
      start.replayed = pending?.kind;
      if (pending?.kind === "cancel") throw new Error("run cancelled");
      if (pending?.kind === "reject") throw new PlanRejectedError(pending.reason);
    }
    await this.beforeGate;
    const verdict = await ctx.gatePlan!(ctx.approvedPlan ?? PLAN, ctx.frozenMilestones ?? undefined, undefined, undefined);
    start.gateVerdict = verdict.kind;
    if (verdict.kind === "approve") {
      start.implementation = true;
      throw new Error("implementation reached (legacy)");
    }
    if (verdict.kind === "reject") throw new PlanRejectedError(verdict.reason);
    throw new Error("run cancelled");
  }
}

export interface Rig {
  claim: ClaimResponse;
  runId: string;
  /** Every log line the runner wrote. */
  lines: unknown[];
  registry: ActiveRunRegistry;
  runner: RunRunner;
  executor: HandoffExecutor;
  /** With `sdk: true` the REAL SdkExecutor over a scripted query: `starts` lists every provider turn it began. */
  sdkStarts: { prompt: string; resume?: string }[];
  /** Execute the first (wall-parking) flight: it leaves the retained journal the gate resume recovers. */
  park(): Promise<void>;
  /** The gate resume claim at `generation` (default 2), assembled from the api's gate like the server does. */
  resume(generation?: number, extra?: Partial<ClaimResponse>): ClaimResponse;
}

let nextIid = 418_000;
const liveRigs: Rig[] = [];

/** Stop every flight a test left running (a failing assertion must not leave a gate wait to hang the file). */
export async function shutdownRigs(): Promise<void> {
  for (const rig of liveRigs.splice(0)) rig.runner.shutdown();
}


/** Build the rig: negotiated features, the modelled api, a registered client, one runner and the first flight's claim.
 *  The api models the cross-check running rule and the retained handoff; the gate is seeded at REVISION. */
export async function handoffRig(opts: { runner?: Partial<RunnerOptions>; retainable?: boolean; sdk?: boolean; onSdkStart?: (n: number) => void } = {}): Promise<Rig> {
  newApi();
  api.registerNonce = NONCE;
  api.modelCrossCheckRunningRule = true;
  api.modelRetainedHandoff = true;
  const features = ["claim_generation_fence", "gate_revision_v1", "recovery_held_publication_v2",
    RUN_REGISTRATION_EVIDENCE_FEATURE, "credential_switch_hold", "credential_switch_apply_v1"];
  api.setRegisterProtocolFeatures(features);
  const registry = new ActiveRunRegistry();
  registry.buildRegisterSnapshot();
  await client.register("handoff-rig", "test", 1, undefined, ["recovery_held_publication_v2", "credential_switch_in_place_v1", "credential_switch_v1"], registry.buildRegisterSnapshot(), 0);
  client.protocolFeatures = features;
  const iid = nextIid++;
  const first = freshClaim(1, { plan_approved: true, plan_source: "seeded", plan_md: "# Plan\nPark at the wall", session_id: null,
    issue_iid: iid, repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath, default_branch: "main" } } as Partial<ClaimResponse>);
  const runId = first.run_id;
  const executor = new HandoffExecutor();
  const sdk = opts.sdk ? providerFixture("claude", n => { opts.onSdkStart?.(n); return { done: true }; }) : undefined;
  const { logger, lines } = recordingLogger();
  let parked = 0;
  const runner = runnerWith(id => ({
    homeDir: path.join(homeDir, id),
    executor: parked === 0 ? {
      run: async (ctx: RunContext): Promise<ExecutorResult> => {
        parked++;
        assert.equal(await ctx.parkForWall?.({ completedCount: 0 }), "parked");
        return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
      },
    } : sdk?.executor ?? executor,
  }), fakeGitlab().gitlab, undefined, logger, { activeRuns: registry, handoffOwnershipIntervalMs: 20, credentialSwitchLedger: new CredentialSwitchOpLedger(fx.dataDir), ...opts.runner });
  const rig: Rig = {
    claim: first, runId, lines, registry, runner, executor, sdkStarts: sdk?.starts ?? [],
    async park() { await runner.execute(first); },
    resume(generation = 2, extra = {}) {
      api.seedGate(runId, { revision: REVISION, presentationId: PRESENTATION, payload: { plan_md: PLAN, milestones: MILESTONES, ...PRESENTED } });
      if (opts.retainable !== false) api.markGateRetainable(runId);
      api.setInputClaimGeneration(runId, generation);
      return {
        ...first, claim_generation: generation, plan_md: PLAN, plan_source: "agent", plan_approved: false, milestones: MILESTONES,
        last_seq: Math.max(0, ...api.messages(runId).map(m => m.seq)),
        resume_phase: "awaiting_approval", resume_plan_at: "2000-01-01T00:00:00.000000Z", session_id: "sess-handoff",
        plan_cross_check_gated: true, auto_approve: false,
        ...api.gateResumeFields(runId), ...extra,
      };
    },
  };
  liveRigs.push(rig);
  return rig;
}

/** Re-offer the run `claimed` at `generation` with its guarded hold, as the server's claim does. */
export function offerClaimed(rig: Rig, generation: number, claim: ClaimResponse): void {
  api.setOwnershipStatus(rig.runId, "claimed", generation);
  api.setGuardedHold(rig.runId, { holdId: HOLD_ID, repoId: claim.repo.id, generation });
  api.registerClaim(claim);
}

export { api, client, feed, gates, statuses, randomUUID };

/** The phase the active-run registry lists the run at (what a concurrent snapshot build would see). */
export function listedPhase(rig: Rig): string | undefined {
  return rig.registry.build().active.find(entry => entry.run_id === rig.runId)?.phase;
}

/** Every /state body the api received for the run, in arrival order (applied or refused). */
export function wires(runId: string): Record<string, unknown>[] {
  return api.stateWire.filter(w => w.runId === runId).map(w => w.body as unknown as Record<string, unknown>);
}
