import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { Readable } from "node:stream";
import { type Executor, type ExecutorResult, type RunContext, type WallParkOutcome } from "../src/executor.js";
import type { ClaimResponse } from "../src/protocol.js";
import { RunRunner, type ExecutorFactory } from "../src/runner.js";
import { nullLogger } from "./helpers.js";
import { mockCommittedTracking } from "./runner-tracking-fixture.js";
import {
  api,
  client,
  fakeGitlab,
  git,
  gitlabClaim,
  homeDir,
  installHarness,
  runnerWith,
  worktreeDirFor,
} from "./runner-harness.js";
import { providerFixture } from "./plan-revision-provider-fixture.js";
import { freshClaim, newApi, row, send } from "./gate-revision-harness.js";

installHarness();

// ── PRD #1497 M2 — the runner's capture-first WALL PARK (enterWallPark) ─────────────────────────
//
// ctx.parkForWall delegates here. Unlike handlePausePark (publish-or-stay), the wall park is
// CAPTURE-FIRST (D4): a VERIFIED local capture makes the park, the publish is best-effort, and even
// an UNVERIFIABLE capture parks DEGRADED (flags stay set, clone + HOME retained, head reported
// empty) rather than failing. It NEVER reports pause_failed and NEVER continues on its own. An
// UNDELIVERABLE report (server unreachable / a 404 reclaim) ends the flight NON-TERMINAL keeping the
// work (D17); reportGenericFailure is UNREACHABLE from a wall trip. A running heartbeat that a server
// park has fenced surfaces the run's paused+budget_exhausted status on the stale_claim ACK, which the
// reportState closure turns into a ServerWallParkedError (retain-and-stop), not a plain StaleClaim.

const GIT_ENV = {
  ...process.env,
  GIT_CONFIG_GLOBAL: "/dev/null",
  GIT_CONFIG_SYSTEM: "/dev/null",
  GIT_TERMINAL_PROMPT: "0",
};
const IDENT = ["-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"];

function commitInTree(treePath: string, file: string, content: string): void {
  fs.writeFileSync(path.join(treePath, file), content);
  execFileSync("git", ["-C", treePath, "add", file], { env: GIT_ENV, stdio: "pipe" });
  execFileSync("git", ["-C", treePath, ...IDENT, "commit", "-m", `add ${file}`], {
    env: GIT_ENV,
    stdio: "pipe",
  });
}

function drain(stream: Readable): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    stream.on("data", (c: Buffer) => chunks.push(Buffer.from(c)));
    stream.on("end", () => resolve(Buffer.concat(chunks)));
    stream.on("error", reject);
  });
}

/** Spy on client.publishCheckpoint returning a LANDED publish, so captureHoldContext's best-effort
 *  publish reports published:true. */
function spyPublish(): { restore: () => void } {
  const orig = client.publishCheckpoint.bind(client);
  (client as unknown as { publishCheckpoint: unknown }).publishCheckpoint = async (
    _runId: string,
    _tipOid: string,
    pack: Readable,
  ) => {
    await drain(pack);
    return { ok: true, body: { published: true, ref: "refs/uzi-checkpoints/agent/issue-x" } };
  };
  return {
    restore: () => {
      (client as unknown as { publishCheckpoint: unknown }).publishCheckpoint = orig;
    },
  };
}

/** Spy on client.publishCheckpoint returning a non-2xx PublishResult (a publish FAILURE) — the
 *  capture is still VERIFIED locally, so the park lands with published:false. */
function spyPublishHttpError(httpStatus: number): { restore: () => void } {
  const orig = client.publishCheckpoint.bind(client);
  (client as unknown as { publishCheckpoint: unknown }).publishCheckpoint = async (
    _runId: string,
    _tipOid: string,
    pack: Readable,
  ) => {
    await drain(pack);
    return { ok: false, httpStatus };
  };
  return {
    restore: () => {
      (client as unknown as { publishCheckpoint: unknown }).publishCheckpoint = orig;
    },
  };
}

function runnerWithGit(
  factory: ExecutorFactory,
  gitlab: ReturnType<typeof fakeGitlab>["gitlab"],
): RunRunner {
  return new RunRunner(client, git, factory, nullLogger(), 20, undefined, {
    pollMs: 5,
    planApprovalTimeoutMs: 0,
    questionTimeoutMs: 600,
    gitlab,
    checkpointIntervalMs: 0,
  });
}

/** An executor that commits work, fetch-backs (mid-run checkpoint), then requests a WALL park.
 *  Mirrors the real sdk-executor: it latches ExecutorResult.walled when the park took (parked OR
 *  undeliverable — both keep the work and skip finalize), ends as a cancel on "cancelled", and
 *  finalizes on "refused". */
function wallFactory(homeRoot: string): {
  factory: ExecutorFactory;
  outcomes: (WallParkOutcome | undefined)[];
} {
  const outcomes: (WallParkOutcome | undefined)[] = [];
  const factory: ExecutorFactory = (runId) => ({
    homeDir: path.join(homeRoot, runId),
    executor: {
      run: async (ctx: RunContext): Promise<ExecutorResult> => {
        fs.mkdirSync(path.join(homeRoot, runId), { recursive: true });
        commitInTree(ctx.worktreePath, "WORK.txt", "work before the wall\n");
        await ctx.checkpoint?.({ reap: false });
        const at = { completedCount: 2, total: 3 };
        const outcome = await ctx.parkForWall?.(at);
        outcomes.push(outcome);
        if (outcome === "parked" || outcome === "undeliverable") {
          return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
        }
        if (outcome === "cancelled") throw new Error("run cancelled");
        return { branch: ctx.branch };
      },
    },
  });
  return { factory, outcomes };
}

/** An executor that reports a running heartbeat (ctx.reportIteration) — the report a server-side
 *  wall park FENCES, so its ACK carries disposition:"stale_claim" + status:"paused" +
 *  hold_reason:"budget_exhausted", which the reportState closure turns into a ServerWallParkedError.
 *  The executor does NOT catch it (mirrors the loop top): it propagates to executeClaim's catch. */
function heartbeatFactory(homeRoot: string): { factory: ExecutorFactory } {
  const factory: ExecutorFactory = (runId) => ({
    homeDir: path.join(homeRoot, runId),
    executor: {
      run: async (ctx: RunContext): Promise<ExecutorResult> => {
        fs.mkdirSync(path.join(homeRoot, runId), { recursive: true });
        commitInTree(ctx.worktreePath, "WORK.txt", "work before the server park\n");
        await ctx.checkpoint?.({ reap: false });
        // The next heartbeat is fenced by the server-side park; reportIteration rethrows the
        // ServerWallParkedError (it does not swallow it), so this throws out of run().
        await ctx.reportIteration?.(1);
        return { branch: ctx.branch };
      },
    },
  });
  return { factory };
}

/** An executor that parks at the wall ONLY when a `wall` mode is pending (the re-claim + seed path).
 *  Mirrors the loop-top wall branch: it reads ctx.pauseModeRequested and, on 'wall', parks. */
function seededWallFactory(homeRoot: string): {
  factory: ExecutorFactory;
  outcomes: (WallParkOutcome | undefined)[];
} {
  const outcomes: (WallParkOutcome | undefined)[] = [];
  const factory: ExecutorFactory = (runId) => ({
    homeDir: path.join(homeRoot, runId),
    executor: {
      run: async (ctx: RunContext): Promise<ExecutorResult> => {
        fs.mkdirSync(path.join(homeRoot, runId), { recursive: true });
        commitInTree(ctx.worktreePath, "WORK.txt", "work before the first turn\n");
        await ctx.checkpoint?.({ reap: false });
        if (ctx.pauseModeRequested?.() === "wall") {
          const outcome = await ctx.parkForWall?.({ completedCount: 0 });
          outcomes.push(outcome);
          if (outcome === "parked" || outcome === "undeliverable") {
            return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
          }
        }
        return { branch: ctx.branch };
      },
    },
  });
  return { factory, outcomes };
}

const stateStatuses = (runId: string): string[] =>
  api.states.filter((s) => s.runId === runId).map((s) => s.body.status);

const messageKinds = (runId: string): string[] => api.messages(runId).map((m) => m.kind);

describe("RunRunner — capture-first wall park (PRD #1497 M2)", () => {
  for (const mode of ["confirmed", "uncertain running", "uncertain park"] as const) {
    it(`approval wall handoff: ${mode} reports running before park and retains nonterminal work`, async (t) => {
      const { gitlab, calls: mrCalls } = fakeGitlab();
      const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-r1-wall-gate-"));
      const { restore } = spyPublish();
      const claim = gitlabClaim(1590);
      const order: string[] = [];
      const outcomes: (WallParkOutcome | undefined)[] = [];
      let approved = false;
      api.onState(claim.run_id, (body) => {
        if (body.status === "awaiting_approval") {
          order.push("awaiting_approval");
          api.setInputs(claim.run_id, [{ id: 1, kind: "approve_plan" }]);
        }
      });
      const reportState = client.reportState.bind(client);
      t.mock.method(client, "reportState", async (...args: Parameters<typeof client.reportState>) => {
        if (approved && args[1].status === "running") order.push("running");
        return reportState(...args);
      });
      const reportWallPark = client.reportWallPark.bind(client);
      t.mock.method(client, "reportWallPark", async (...args: Parameters<typeof client.reportWallPark>) => {
        order.push("wall");
        return reportWallPark(...args);
      });
      const factory: ExecutorFactory = (runId) => ({
        homeDir: path.join(homeRoot, runId),
        executor: {
          run: async (ctx): Promise<ExecutorResult> => {
            fs.mkdirSync(path.join(homeRoot, runId), { recursive: true });
            commitInTree(ctx.worktreePath, "WORK.txt", "approved work retained at wall\n");
            const verdict = await ctx.gatePlan!("approved implementation");
            assert.equal(verdict.kind, "approve");
            approved = true;
            if (mode === "uncertain running") {
              api.failStateNext(100);
              api.setWallParkResponse("awaiting_approval", 409);
            } else if (mode === "uncertain park") api.setWallParkResponse("paused", 404);
            // Exercise the production runner's awaiting_approval -> running report closure and
            // capture-first wall park, in the executor's post-approval order.
            await ctx.reportIteration?.(1);
            const outcome = await ctx.parkForWall?.({ completedCount: 0 });
            outcomes.push(outcome);
            assert.ok(outcome === "parked" || outcome === "undeliverable");
            return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
          },
        },
      });
      try {
        await runnerWithGit(factory, gitlab).execute(claim);
        const gateAt = order.indexOf("awaiting_approval");
        const runningAt = order.indexOf("running", gateAt + 1);
        const wallAt = order.indexOf("wall");
        assert.ok(gateAt >= 0 && runningAt > gateAt && wallAt > runningAt, JSON.stringify(order));
        assert.deepEqual(outcomes, [mode === "confirmed" ? "parked" : "undeliverable"]);
        const statuses = stateStatuses(claim.run_id);
        assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
        assert.equal(mrCalls.length, 0);
        assert.ok(fs.existsSync(path.join(homeRoot, claim.run_id)), "HOME retained");
        assert.ok(fs.existsSync(worktreeDirFor(1590)), "clone retained");
        if (mode === "confirmed") {
          const gate = statuses.indexOf("awaiting_approval");
          assert.equal(statuses[gate + 1], "running", "positive running transition follows approval");
        }
      } finally {
        restore();
        fs.rmSync(homeRoot, { recursive: true, force: true });
      }
    });
  }

  it("parks (reports wall_park with a captured head) without pause_failed, and does not finalize", async () => {
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-ok-"));
    const { restore } = spyPublish();
    try {
      const { factory, outcomes } = wallFactory(homeRoot);
      const claim = gitlabClaim(1501);
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["parked"], "parkForWall returned parked (server ACKed paused)");
      assert.equal(api.wallParkRequests.length, 1, "one wall_park report was sent");
      const body = api.wallParkRequests[0]!.body;
      assert.ok(typeof body.head === "string" && body.head.length === 40, `a captured head was reported, got ${JSON.stringify(body.head)}`);
      assert.equal(body.published, true, "the checkpoint published, so published:true");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(!statuses.includes("pause_failed"), "a wall park never reports pause_failed");
      assert.ok(!statuses.includes("completed") && !statuses.includes("failed"), "a parked run must NOT finalize");
      assert.equal(mrCalls.length, 0, "a parked run opens no merge request");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("a FAILED publish still parks — the wall_park carries published:false and the run parks", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-pubfail-"));
    const { restore } = spyPublishHttpError(500);
    try {
      const { factory, outcomes } = wallFactory(homeRoot);
      const claim = gitlabClaim(1502);
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["parked"], "a verified LOCAL capture makes the park even when the publish fails");
      assert.equal(api.wallParkRequests.length, 1, "one wall_park report was sent");
      const body = api.wallParkRequests[0]!.body;
      assert.ok(typeof body.head === "string" && body.head.length === 40, "a verified head is still reported");
      assert.equal(body.published, false, "the publish failed, so published:false");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), "the run parked, not failed/finalized");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("an UNVERIFIABLE capture parks DEGRADED — head reported empty, clone kept, a feed message notes unverified local work", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-degraded-"));
    const { restore } = spyPublish();
    // Force the capture to never verify: verifyRunnerTrackingCovers returns false, so
    // captureHoldContext returns verified:false / head:null and the park lands DEGRADED.
    const origVerify = git.verifyRunnerTrackingCovers.bind(git);
    (git as unknown as { verifyRunnerTrackingCovers: unknown }).verifyRunnerTrackingCovers =
      async () => false;
    try {
      const { factory, outcomes } = wallFactory(homeRoot);
      const claim = gitlabClaim(1503);
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["parked"], "a degraded park still parks (D4: never fails)");
      assert.equal(api.wallParkRequests.length, 1, "one wall_park report was sent");
      assert.equal(api.wallParkRequests[0]!.body.head, "", "an unverified capture reports an EMPTY head");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), "the degraded park did not fail/finalize");
      const feed = api.messages(claim.run_id);
      const note = feed.find(
        (m) => m.kind === "status" && /lives on this worker only|could not be verified/i.test(String(m.payload.text ?? "")),
      );
      assert.ok(note, "a feed message notes the latest local work is unverified and lives on this worker only");
      // The clone is kept (the run is non-terminal for resume): the HOME dir survives AND the
      // runner clone survives. The two are gated by SEPARATE flags — the HOME by flight.parked /
      // preserveSession, the clone by preserveRecoveryClone — so asserting only the HOME lets a
      // clone-cleanup regression (dropping preserveRecoveryClone on a wall park) pass unseen. Assert
      // the clone that carries the captured commit is retained too (idiom: runner-completion-hold).
      assert.ok(fs.existsSync(path.join(homeRoot, claim.run_id)), "the run's HOME is preserved for resume");
      assert.strictEqual(fs.existsSync(worktreeDirFor(1503)), true, "the runner clone is preserved for resume");
    } finally {
      (git as unknown as { verifyRunnerTrackingCovers: unknown }).verifyRunnerTrackingCovers = origVerify;
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("an UNDELIVERABLE wall_park (server unreachable) ends the flight NON-TERMINAL with clone + HOME kept and reportGenericFailure NEVER called", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-undeliverable-"));
    const { restore } = spyPublish();
    // The wall-park endpoint answers 404 (a reclaim) — the client throws, so the report is
    // UNDELIVERABLE (D17): retain everything, report NOTHING terminal.
    api.setWallParkResponse("paused", 404);
    try {
      const { factory, outcomes } = wallFactory(homeRoot);
      const claim = gitlabClaim(1504);
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["undeliverable"], "the undeliverable report is surfaced as 'undeliverable'");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(
        !statuses.includes("failed"),
        `reportGenericFailure must NOT fire on an undeliverable wall park, got ${JSON.stringify(statuses)}`,
      );
      assert.ok(!statuses.includes("completed"), "no terminal completed report either");
      assert.ok(fs.existsSync(path.join(homeRoot, claim.run_id)), "the HOME is retained for a resume");
      assert.strictEqual(fs.existsSync(worktreeDirFor(1504)), true, "the runner clone is retained for a resume");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("a running heartbeat that a SERVER park fenced ends as parked (ServerWallParkedError) with clone + HOME kept and no terminal report", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-serverpark-"));
    const { restore } = spyPublish();
    try {
      const { factory } = heartbeatFactory(homeRoot);
      const claim = gitlabClaim(1505);
      // The next iteration heartbeat is fenced by the server-side park: a 409 carrying
      // disposition:stale_claim + status:paused + hold_reason:budget_exhausted.
      api.failStateWhen(
        claim.run_id,
        (b) => b.status === "running" && typeof b.iteration_count === "number",
        { httpStatus: 409, runStatus: "paused", disposition: "stale_claim", holdReason: "budget_exhausted" },
      );
      await runnerWithGit(factory, gitlab).execute(claim);

      const statuses = stateStatuses(claim.run_id);
      assert.ok(
        !statuses.includes("failed") && !statuses.includes("completed"),
        `a server-parked flight ends NON-TERMINAL, got ${JSON.stringify(statuses)}`,
      );
      assert.ok(fs.existsSync(path.join(homeRoot, claim.run_id)), "the HOME retained for a resume on another incarnation");
      assert.strictEqual(fs.existsSync(worktreeDirFor(1505)), true, "the runner clone retained for a resume on another incarnation");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("an explicit wall_park after the server already parked is answered paused (idempotent) and treated as parked", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-idempotent-"));
    const { restore } = spyPublish();
    // The server already parked the row; the wall_park report is answered 200/paused (idempotent).
    api.setWallParkResponse("paused", 200);
    try {
      const { factory, outcomes } = wallFactory(homeRoot);
      const claim = gitlabClaim(1506);
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["parked"], "an idempotent paused answer is treated as parked");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), "no terminal report on an idempotent park");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  it("a re-claim with pause_pending + pause_mode='wall' parks before the first turn (seed → mode → wall seam)", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1497-reclaim-"));
    const { restore } = spyPublish();
    try {
      const { factory, outcomes } = seededWallFactory(homeRoot);
      // A resume: the durable pause columns survived the requeue, so the claim re-delivers the
      // pending wall request. buildFlight seeds the steering channel (seedPauseRequested('wall')).
      const claim = gitlabClaim(1507, { pause_pending: true, pause_mode: "wall" });
      await runnerWithGit(factory, gitlab).execute(claim);

      assert.deepEqual(outcomes, ["parked"], "the resumed run parked at its first boundary from the seeded wall mode");
      const statuses = stateStatuses(claim.run_id);
      assert.ok(!statuses.includes("completed") && !statuses.includes("failed"), "a re-claimed wall park does not finalize");
      assert.ok(!messageKinds(claim.run_id).includes("pause_failed"), "a wall park never reports pause_failed");
    } finally {
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });

  // Issue #1600: a REFUSED park's 409 carries the run's fresh budget. The runner hands it to the
  // executor once via ctx.takeWallParkRefresh, so a Codex re-drive can re-arm its exhausted wall.
  it("a REFUSED wall_park hands the 409's budget to the executor once via takeWallParkRefresh", async () => {
    const { gitlab } = fakeGitlab();
    const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-1600-refresh-"));
    const { restore } = spyPublish();
    api.setWallParkResponse("running", 409, { total: 7200, used: 3600 });
    const refreshes: unknown[] = [];
    try {
      const factory: ExecutorFactory = (runId) => ({
        homeDir: path.join(homeRoot, runId),
        executor: {
          run: async (ctx: RunContext): Promise<ExecutorResult> => {
            fs.mkdirSync(path.join(homeRoot, runId), { recursive: true });
            refreshes.push(ctx.takeWallParkRefresh?.());
            const outcome = await ctx.parkForWall?.({ completedCount: 0 });
            refreshes.push(outcome);
            refreshes.push(ctx.takeWallParkRefresh?.());
            refreshes.push(ctx.takeWallParkRefresh?.());
            return { branch: ctx.branch };
          },
        },
      });
      const claim = gitlabClaim(1600, { claim_generation: 1 });
      api.setOwnershipStatus(claim.run_id, "running", claim.claim_generation);
      await runnerWithGit(factory, gitlab).execute(claim);
      assert.deepEqual(
        refreshes,
        [undefined, "refused", { totalSeconds: 7200, usedSeconds: 3600 }, undefined],
        "nothing before the refusal, the 409's budget once after it, then consumed",
      );
    } finally {
      api.setWallParkResponse("paused", 200);
      restore();
      fs.rmSync(homeRoot, { recursive: true, force: true });
    }
  });
});

describe("3282 refused wall history delivery", () => {
  for (const count of [0, 1, -1, 0.5]) it(`3282 refused count ${count} refresh is fenced and consumed once`, async () => {
    const claim = { ...gitlabClaim(328202), claim_generation: 7 };
    api.setWallParkResponse("running", 409, { total: 120, used: 60, completionAttempts: count });
    api.parkRunOwnership = { status: "running", claim_generation: 7, hold_reason: null, claim_released: false };
    let outcome: WallParkOutcome | undefined;
    let refresh: ReturnType<NonNullable<RunContext["takeWallParkRefresh"]>>;
    let second: typeof refresh;
    const { gitlab } = fakeGitlab();
    await runnerWithGit(() => ({ executor: { run: async ctx => {
      outcome = await ctx.parkForWall!({ completedCount: 0 });
      refresh = ctx.takeWallParkRefresh!();
      second = ctx.takeWallParkRefresh!();
      return { branch: ctx.branch, walled: { reason: "3282 stop" } };
    } } }), gitlab).execute(claim);
    assert.equal(outcome, "refused");
    assert.deepEqual(refresh!, { totalSeconds: 120, usedSeconds: 60,
      ...(Number.isSafeInteger(count) && count >= 0 ? { completionAttempts: count } : {}) });
    assert.equal(second!, undefined);
    assert.equal(api.wallParkRequests.length, 1);
  });
});

// ── Issue #5155: a planning stop whose guarded command lane did not settle ───────────────────────────
//
// The Claude executor keeps a planning-phase `walled` / `completionHeld` result when its run-end lane join
// fails and marks it `laneUnsettled`. The stop itself stands (the park or hold sink already reported or
// retained it, so there is no terminal report and no finalization), but the earlier settle confirmation no
// longer holds: the runner records the command settlement as failed and keeps the guarded inventory open.

/** The flight fields these tests read. `RunFlight` is the runner's own type; only its observable state is read. */
interface FlightProbe {
  keepGuardedInventoryOpen: boolean;
  evidenceCommands?: { confirmed: boolean; failed: boolean };
  preserveRecoveryClone: boolean;
  preserveSession: boolean;
}

/** Capture the RunFlight the runner passes to its own sink, with a Reflect wrapper that still calls the original
 *  (the codex-executor.test.ts reportGenericFailure wrapper is the precedent). */
function captureFlight(runner: RunRunner, method: "enterWallPark" | "enterCompletionHold"): { flight?: FlightProbe } {
  const seen: { flight?: FlightProbe } = {};
  const original = Reflect.get(runner, method).bind(runner) as (flight: FlightProbe, ...rest: unknown[]) => Promise<unknown>;
  Reflect.set(runner, method, async (flight: FlightProbe, ...rest: unknown[]) => {
    seen.flight = flight;
    return original(flight, ...rest);
  });
  return seen;
}

describe("RunRunner — a planning stop whose guarded lane did not settle (issue #5155)", () => {
  const WALL = "run exceeded its wall-clock timeout";
  const HEAD = "cafef00dcafef00dcafef00dcafef00dcafef00d";

  for (const stop of ["walled", "completionHeld"] as const) for (const unsettled of [true, false]) {
    it(`${stop}${unsettled ? " + laneUnsettled keeps the guarded inventory open and fails the settlement receipt" : " (control) leaves both untouched"}`, async () => {
      const { gitlab, calls: mrCalls } = fakeGitlab();
      const homeRoot = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-5155-lane-"));
      const { restore } = spyPublish();
      const iid = 515500 + (stop === "walled" ? 0 : 10) + (unsettled ? 1 : 0);
      const outcomes: unknown[] = [];
      let settlements = 0;
      // A guarded lane that settled when the sink asked, and only failed at the executor's own run-end join.
      const executor: Executor = {
        settleWorkerCommands: async () => { settlements++; return { confirmed: true }; },
        run: async (ctx: RunContext): Promise<ExecutorResult> => {
          fs.mkdirSync(path.join(homeRoot, ctx.runId), { recursive: true });
          commitInTree(ctx.worktreePath, "WORK.txt", "planning work retained at the wall\n");
          await ctx.checkpoint?.({ reap: false });
          if (stop === "walled") {
            outcomes.push(await ctx.parkForWall?.({ completedCount: 0 }));
            return { branch: ctx.branch, walled: { reason: WALL }, ...(unsettled ? { laneUnsettled: true } : {}) };
          }
          git.worktreeStatus = (async () => []) as typeof git.worktreeStatus;
          mockCommittedTracking(git, HEAD);
          git.verifyRunnerTrackingCovers = (async () => true) as typeof git.verifyRunnerTrackingCovers;
          git.trackingTip = (async () => HEAD) as typeof git.trackingTip;
          git.checkpointPack = (async () => null) as typeof git.checkpointPack;
          outcomes.push(await ctx.enterCompletionHold?.(WALL, { allowDegradedCapture: true }));
          return { branch: ctx.branch, completionHeld: { reason: WALL }, ...(unsettled ? { laneUnsettled: true } : {}) };
        },
      };
      // The wall park's reply is lost (a 404 reclaim answer): the outcome is undeliverable and nothing terminal is sent.
      if (stop === "walled") api.setWallParkResponse("paused", 404);
      else api.setCompletionHoldResponse("paused", 200);
      const claim = gitlabClaim(iid);
      const runner = runnerWithGit((runId) => ({ executor, homeDir: path.join(homeRoot, runId) }), gitlab);
      const seen = captureFlight(runner, stop === "walled" ? "enterWallPark" : "enterCompletionHold");
      try {
        await runner.execute(claim);
        assert.deepEqual(outcomes, [stop === "walled" ? "undeliverable" : true]);
        const flight = seen.flight;
        assert.ok(flight, "the sink saw the run's flight");
        assert.equal(flight.keepGuardedInventoryOpen, unsettled, "the guarded inventory stays open exactly when the lane did not settle");
        assert.equal(flight.evidenceCommands?.failed, unsettled, "the command-settlement receipt is failed exactly when the lane did not settle");
        assert.ok(settlements > 0, "the sink settled the lane before the executor's result");
        // The stop itself stands either way: no terminal report, no finalization, work kept.
        const statuses = stateStatuses(claim.run_id);
        assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
        assert.equal(mrCalls.length, 0, "no merge request: finalization stayed skipped");
        assert.equal(flight.preserveRecoveryClone, true);
        assert.equal(flight.preserveSession, true);
        assert.ok(fs.existsSync(path.join(homeRoot, claim.run_id)), "HOME retained");
        assert.ok(fs.existsSync(worktreeDirFor(iid)), "clone retained");
      } finally {
        api.setWallParkResponse("paused", 200);
        restore();
        fs.rmSync(homeRoot, { recursive: true, force: true });
      }
    });
  }
});

// ── Issue #5155: the planning phase takes the wall park through the real executor and runner ───────────
//
// The seeded wall is the durable half of the owner's request: a reclaim re-delivers `pause_pending` +
// `pause_mode: "wall"`, and the plan gate holds the run at `awaiting_approval`, so the planning phase must
// park before it asks the provider anything. The real SdkExecutor and RunRunner run against the fake api
// with FakeApi.modelWallParkRow on (the api's SetRunWallPark applies only to a `running` row); only the
// provider boundary is faked.

describe("RunRunner — the executor's credential-switch probe (issue #5155)", () => {
  // ctx.credentialSwitchPending is how a REFUSED planning wall park learns that a switch landed while the park
  // was in flight: it reads the steering channel's latched switch, true from the trip until it settles.
  it("credentialSwitchPending is true exactly while a switch is latched on the claim's steering channel", async () => {
    const { gitlab } = fakeGitlab();
    const claim = { ...gitlabClaim(515532), claim_generation: 3 };
    const seen: Array<boolean | undefined> = [];
    const runner = runnerWithGit(() => ({ executor: {
      run: async (ctx: RunContext): Promise<ExecutorResult> => {
        const channel = (runner as unknown as { activeRuns: Map<string, { steering: {
          tripCredentialSwitch(generation: number, opId?: string): void;
          settleCredentialSwitch(opId: string, outcome: "applied" | "gave_up" | "cleared"): void;
        } }> }).activeRuns.get(ctx.runId)!.steering;
        seen.push(ctx.credentialSwitchPending?.());
        channel.tripCredentialSwitch(3, "op-5155");
        seen.push(ctx.credentialSwitchPending?.());
        channel.settleCredentialSwitch("op-5155", "gave_up");
        seen.push(ctx.credentialSwitchPending?.());
        return { branch: ctx.branch };
      },
    } }), gitlab);
    await runner.execute(claim);
    assert.deepEqual(seen, [false, true, false]);
  });
});

/** Execute a claim whose flight must end on its own (at a park), failing fast and by name when it holds instead:
 *  a planning phase that did not park would otherwise wait at the plan gate for the whole test timeout. */
async function executeUntilItEnds(runner: RunRunner, claim: ClaimResponse, ms = 15_000): Promise<void> {
  const ended = await Promise.race([
    runner.execute(claim).then(() => "ended" as const),
    new Promise<"timeout">((resolve) => setTimeout(() => resolve("timeout"), ms).unref()),
  ]);
  runner.shutdown();
  assert.equal(ended, "ended", "the flight ended on its own at the park");
}

describe("RunRunner — a seeded wall parks the planning phase (issue #5155)", () => {
  it("a reclaim with a pending wall parks before any provider turn: one wall_park, the row paused, nothing terminal", async () => {
    api.modelWallParkRow = true;
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const fixture = providerFixture("claude", () => ({ plan: "# never requested" }));
    const claim = gitlabClaim(515530, { claim_generation: 1, pause_pending: true, pause_mode: "wall" });
    await executeUntilItEnds(runnerWith(() => ({ executor: fixture.executor }), gitlab), claim);

    assert.equal(fixture.starts.length, 0, "the provider was never asked");
    assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
    const statuses = stateStatuses(claim.run_id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed") && !statuses.includes("awaiting_approval"), JSON.stringify(statuses));
    assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused", "the api applied the park to the running row");
    assert.equal(mrCalls.length, 0);
    assert.ok(fs.existsSync(worktreeDirFor(515530)), "the clone is retained for the resume");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained for the resume");
  });

  it("an undeliverable park report ends the planning flight nonterminal with clone and HOME retained", async () => {
    api.setWallParkResponse("paused", 404);
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const fixture = providerFixture("claude", () => ({ plan: "# never requested" }));
    const claim = gitlabClaim(515531, { claim_generation: 1, pause_pending: true, pause_mode: "wall" });
    await executeUntilItEnds(runnerWith(() => ({ executor: fixture.executor }), gitlab), claim);

    assert.equal(fixture.starts.length, 0, "the provider was never asked");
    assert.ok(api.wallParkRequests.length >= 1, "the park was attempted");
    const statuses = stateStatuses(claim.run_id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
    assert.equal(mrCalls.length, 0);
    assert.ok(fs.existsSync(worktreeDirFor(515531)), "the clone is retained");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained");
  });

  // A reclaimed, cross-check-gated owner revision whose `running` report the api refuses keeps the row at
  // `claimed` (then `awaiting_approval` once the retained gate is acknowledged). A stale wall request left
  // pending across the presentation reaches the park before the revision turn, and the api refuses it for
  // a row that is not `running`: the outcome is undeliverable, the flight ends nonterminal, and the owner's
  // revision stays owed for a later reclaim. Nothing is failed and the provider is never asked.
  it("a seeded wall on a reclaimed cross-check-gated owner revision is refused for the non-running row: nonterminal, zero provider turns", async () => {
    const SOURCE = "# Source gate R";
    const PRESENTATION = "00000000-0000-4000-8000-000000005155";
    newApi();
    api.planRevisionRetries = true;
    client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
    api.modelCrossCheckRunningRule = true;
    api.modelWallParkRow = true;
    const claim = freshClaim(2, {
      auto_approve: false, plan_cross_check_gated: true, resume_phase: "awaiting_approval", plan_md: SOURCE,
      plan_approved: false, resume_plan_at: new Date(Date.now() - 60_000).toISOString(),
      resume_gate_revision: 2, resume_gate_presentation_id: PRESENTATION,
      pause_pending: true, pause_mode: "wall",
    });
    const id = claim.run_id;
    api.seedGate(id, { revision: 2, presentationId: PRESENTATION, payload: { plan_md: SOURCE } });
    api.setOwnershipStatus(id, "claimed", 2);
    const [owed] = send(id, row("revise_plan", "Please add a rollback section 5155", { gate_binding: "bound", gate_revision: 2 }));
    const fixture = providerFixture("claude", () => ({ plan: "# revised" }));
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const flight = runnerWith(() => ({ executor: fixture.executor }), gitlab, undefined, nullLogger(), {
      planRevisionRetryPolicy: { random: () => 0, sleep: async () => {} },
    });
    await executeUntilItEnds(flight, claim);

    assert.equal(fixture.starts.length, 0, "the provider was never asked");
    assert.ok(api.wallParkRequests.length >= 1, "the park was attempted");
    const statuses = stateStatuses(id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
    assert.equal(api.isApplied(id, owed!.id), false, "the owner's revision stays owed for the next reclaim");
    assert.equal(mrCalls.length, 0);
    assert.ok(fs.existsSync(worktreeDirFor(Number(claim.issue_iid))), "the clone is retained");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained");
  });
});
