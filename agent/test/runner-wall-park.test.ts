import { afterEach, beforeEach, describe, it, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { Readable } from "node:stream";
import { type Executor, type ExecutorResult, type RunContext, type WallParkOutcome } from "../src/executor.js";
import { MessageBatcher } from "../src/batcher.js";
import { RESUME_LINEAGE_BREAK_EVENT, RunRunner, type ExecutorFactory } from "../src/runner.js";
import type { ClaimResponse } from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";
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
import { freshClaim, gates, newApi, row, send } from "./gate-revision-harness.js";
import { executeToGate, executeUntilItEnds, sendWallOnceSessionStored } from "./planning-wall-park-flight.js";

import { ClaudeCommandLane, GuardedCommandUnconfirmedError } from "../src/claude-command/lane.js";
import { SdkExecutor } from "../src/sdk-executor.js";
import { QUIESCENT } from "./runner-terminal-disk-deferral-fixture.js";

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

  for (const [index, [status, httpStatus, expected, notice]] of ([
    ["paused", 200, "parked", /run parked at its wall-clock limit/],
    ["running", 409, "refused", /wall park refused/],
    ["paused", 409, "undeliverable", /wall park outcome uncertain/],
  ] as const).entries()) {
    it(`degraded wall transport order: ${status} ${httpStatus}`, async t => {
      const { gitlab } = fakeGitlab();
      const { logger, lines } = recordingLogger();
      const claim = gitlabClaim(1510 + index, { claim_generation: 1 });
      if (httpStatus === 200) api.modelWallParkRow = true;
      else api.setWallParkResponse(status, httpStatus);
      api.setOwnershipStatus(claim.run_id, "running", 1);
      const order: string[] = [];
      api.usageHandler = () => { order.push("usage"); return { status: 200, body: {} }; };
      const post = client.postMessages.bind(client);
      const feed: string[] = [];
      let reportStarted = false;
      t.mock.method(client, "postMessages", async (...args: Parameters<typeof post>) => {
        if (reportStarted) order.push("post-report feed");
        await post(...args);
        for (const message of args[1]) {
          if (message.kind === "status" && /could not be verified/.test(String(message.payload.text))) {
            feed.push(String(message.payload.text));
            order.push("warning");
          }
        }
      });
      const report = client.reportWallPark.bind(client);
      t.mock.method(client, "reportWallPark", async (...args: Parameters<typeof report>) => {
        reportStarted = true;
        order.push("report");
        if (expected === "undeliverable") api.setOwnershipStatus(claim.run_id, "paused", 1);
        return report(...args);
      });
      let outcome: WallParkOutcome | undefined;
      const runner = runnerWith(() => ({
        homeDir,
        executor: {
          async run(ctx) {
            const leg = ctx.usage!.startLeg();
            leg.observeAssistant({ message: { id: "wall-usage", model: "claude", usage: { input_tokens: 7 } } });
            leg.close();
            outcome = await ctx.parkForWall?.({ completedCount: 0 });
            return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
          },
        },
      }), gitlab, undefined, logger, {
        quiesceRun: async () => ({ ...QUIESCENT, process: { ...QUIESCENT.process!, state: "unverified" } }),
      });
      await runner.execute(claim);

      assert.equal(outcome, expected);
      if (expected === "parked") assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused");
      // The warning may ride the batch timer's send rather than the flush, so its position relative to usage is
      // not fixed; the report must still come last.
      assert.equal(order.at(-1), "report");
      assert.deepEqual([...order].sort(), ["report", "usage", "warning"]);
      assert.equal(api.usageRequests.length, 1);
      assert.match(JSON.stringify(api.usageRequests[0]), /wall-usage/);
      assert.equal(feed.length, 1);
      assert.match(feed[0]!, /pending/i);
      assert.doesNotMatch(feed[0]!, /and parked/i);
      const logs = JSON.stringify(lines);
      assert.match(logs, notice);
      if (expected !== "parked") assert.doesNotMatch(logs, /run parked at its wall-clock limit/);
    });
  }

  // Issue #5263: the degraded warning rides the batch timer's send; the park report must wait for that send's ack.
  // The batch timer is driven by hand (its setTimeout is captured while scheduleFlush arms it), so the timer's own
  // callback owns the warning's network send, exactly as in production, with no sleeps.
  function captureBatchTimers(t: TestContext): { batchers: Set<MessageBatcher>; fire: () => void } {
    const captured: (() => void)[] = [];
    const batchers = new Set<MessageBatcher>();
    const original = (MessageBatcher.prototype as any).scheduleFlush as () => void;
    t.mock.method(MessageBatcher.prototype as any, "scheduleFlush", function (this: unknown) {
      const orig = globalThis.setTimeout;
      globalThis.setTimeout = ((cb: () => void) => {
        captured.push(cb);
        return { unref() {} };
      }) as unknown as typeof setTimeout;
      batchers.add(this as unknown as MessageBatcher);
      try { return original.call(this); } finally { globalThis.setTimeout = orig; }
    });
    return { batchers, fire: () => { for (const cb of captured.splice(0)) cb(); } };
  }

  async function runDegradedWithHeldWarning(
    t: TestContext,
    index: number,
    failWarningOnce: boolean,
  ) {
    const { gitlab } = fakeGitlab();
    const claim = gitlabClaim(index, { claim_generation: 1 });
    api.modelWallParkRow = true;
    api.setOwnershipStatus(claim.run_id, "running", 1);
    const timers = captureBatchTimers(t);
    const order: string[] = [];
    let firing = false;
    let startedInTimer = false;
    let warningAttempts = 0;
    let warningAcks = 0;
    let warningSeq: number | undefined;
    let startedResolve!: () => void;
    const warningPostStarted = new Promise<void>((resolve) => { startedResolve = resolve; });
    let releaseResolve!: () => void;
    const releaseWarning = new Promise<void>((resolve) => { releaseResolve = resolve; });
    const post = client.postMessages.bind(client);
    (t as any).mock.method(client, "postMessages", async (...args: Parameters<typeof post>) => {
      const carries = args[1].some((m) => m.kind === "status" && /could not be verified/.test(String(m.payload.text)));
      if (!carries) return post(...args);
      warningAttempts += 1;
      warningSeq = args[1].find((m) => m.kind === "status" && /could not be verified/.test(String(m.payload.text)))!.seq;
      if (warningAttempts === 1) {
        if (firing) startedInTimer = true;
        order.push("warning-start");
        startedResolve();
        await releaseWarning;
        if (failWarningOnce) { order.push("warning-rejected"); throw new Error("network down"); }
      }
      await post(...args);
      warningAcks += 1;
      order.push("warning-ack");
    });
    let barrierDone = false;
    (t as any).mock.method(client, "postUsage", async () => {
      order.push("usage");
      firing = true;
      try { timers.fire(); } finally { firing = false; }
      if (!startedInTimer) return;
      await warningPostStarted;
      barrierDone = true;
      order.push("barrier");
      setImmediate(releaseResolve);
    });
    const report = client.reportWallPark.bind(client);
    let attemptsAtReport = -1;
    let acksAtReport = -1;
    let bufferedAtReport = false;
    (t as any).mock.method(client, "reportWallPark", async (...args: Parameters<typeof report>) => {
      attemptsAtReport = warningAttempts;
      acksAtReport = warningAcks;
      bufferedAtReport = [...timers.batchers].some((b) =>
        (b as unknown as { buffer: { msg: { seq: number } }[] }).buffer.some((x) => x.msg.seq === warningSeq));
      order.push("report");
      return report(...args);
    });
    let outcome: WallParkOutcome | undefined;
    const runner = runnerWith(() => ({
      homeDir,
      executor: {
        async run(ctx) {
          const leg = ctx.usage!.startLeg();
          leg.observeAssistant({ message: { id: "wall-usage-5263", model: "claude", usage: { input_tokens: 7 } } });
          leg.close();
          outcome = await ctx.parkForWall?.({ completedCount: 0 });
          return { branch: ctx.branch, walled: { reason: "run exceeded its wall-clock timeout" } };
        },
      },
    }), gitlab, undefined, nullLogger(), {
      quiesceRun: async () => ({ ...QUIESCENT, process: { ...QUIESCENT.process!, state: "unverified" } }),
    });
    await runner.execute(claim);
    return { order, outcome, startedInTimer, barrierDone, attemptsAtReport, acksAtReport, warningSeq, bufferedAtReport };
  }

  it("degraded wall park waits for the timer-owned warning send to be acknowledged before reporting (#5263)", async (t) => {
    const r = await runDegradedWithHeldWarning(t, 1513, false);
    assert.equal(r.outcome, "parked");
    assert.equal(r.startedInTimer, true, "the warning send was started by the captured batch-timer callback");
    assert.ok(r.order.indexOf("warning-start") < r.order.indexOf("barrier"), `warning send started before the usage barrier returned: ${r.order}`);
    assert.ok(r.order.includes("warning-ack"), `the warning was acknowledged: ${r.order}`);
    assert.ok(r.order.indexOf("warning-ack") < r.order.indexOf("report"), `warning-ack precedes the park report: ${r.order}`);
  });

  it("degraded wall park does not wait further when the timer-owned warning send fails (#5263)", async (t) => {
    const r = await runDegradedWithHeldWarning(t, 1514, true);
    assert.equal(r.outcome, "parked");
    assert.equal(r.startedInTimer, true);
    assert.ok(r.order.includes("report"), "the report was still dispatched (no hang)");
    assert.equal(r.attemptsAtReport, 1, "exactly one warning POST attempt had been made at report dispatch");
    assert.equal(r.acksAtReport, 0, "the warning was not yet delivered at report dispatch");
    assert.ok(r.order.indexOf("warning-rejected") >= 0 && r.order.indexOf("warning-rejected") < r.order.indexOf("report"),
      `the held POST was rejected before the report was dispatched: ${r.order}`);
    assert.equal(typeof r.warningSeq, "number");
    assert.equal(r.bufferedAtReport, true, "the warning's exact seq is still buffered for the existing retry at report dispatch");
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

describe("RunRunner — a seeded wall parks the planning phase (issue #5155)", () => {
  it("a reclaim with a pending wall parks before any provider turn: one wall_park, the row paused, nothing terminal", async () => {
    api.modelWallParkRow = true;
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const fixture = providerFixture("claude", () => ({ plan: "# never requested" }));
    const claim = gitlabClaim(515530, { claim_generation: 1, pause_pending: true, pause_mode: "wall" });
    const runner = runnerWith(() => ({ executor: fixture.executor, homeDir }), gitlab);
    const seen = captureFlight(runner, "enterWallPark");
    await executeUntilItEnds(runner, claim);

    assert.equal(fixture.starts.length, 0, "the provider was never asked");
    assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
    const statuses = stateStatuses(claim.run_id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed") && !statuses.includes("awaiting_approval"), JSON.stringify(statuses));
    assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused", "the api applied the park to the running row");
    assert.equal(api.holdReasonOf(claim.run_id), "budget_exhausted");
    assert.equal(mrCalls.length, 0);
    assert.equal(seen.flight?.preserveRecoveryClone, true, "the clone is preserved for the resume");
    assert.equal(seen.flight?.preserveSession, true, "the session is preserved for the resume");
    assert.ok(fs.existsSync(worktreeDirFor(515530)), "the clone is retained for the resume");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained for the resume");
  });

  it("an undeliverable park report ends the planning flight nonterminal with clone, HOME and session retained", async () => {
    api.setWallParkResponse("paused", 404);
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const fixture = providerFixture("claude", () => ({ plan: "# never requested" }));
    const claim = gitlabClaim(515531, { claim_generation: 1, pause_pending: true, pause_mode: "wall" });
    const runner = runnerWith(() => ({ executor: fixture.executor, homeDir }), gitlab);
    const seen = captureFlight(runner, "enterWallPark");
    await executeUntilItEnds(runner, claim);

    assert.equal(fixture.starts.length, 0, "the provider was never asked");
    assert.ok(api.wallParkRequests.length >= 1, "the park was attempted");
    const statuses = stateStatuses(claim.run_id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
    assert.equal(mrCalls.length, 0);
    assert.equal(seen.flight?.preserveRecoveryClone, true, "the clone is preserved for the resume");
    assert.equal(seen.flight?.preserveSession, true, "the session is preserved for the resume");
    assert.ok(fs.existsSync(worktreeDirFor(515531)), "the clone is retained");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained");
  });
});

// A reclaimed owner revision is an authenticated one: a positive claim generation, the presentation id of the gate it
// answers, plan_revision_retry_v1 negotiated (so the runner builds its PlanRevisionRecovery and the executor's revision
// round calls beforePlanRevisionTurn), and a stale `wall` request still pending on the claim (pause_pending + wall).
// The revision round must park before it asks the provider anything. What the api answers decides the outcome:
// a `running` row takes the park; a row the api left at `claimed` (it declined the reclaim's `running` report) refuses it.
describe("RunRunner — a seeded wall on a reclaimed owner revision (issue #5155)", () => {
  const SOURCE = "# Source gate R";
  const PRESENTATION = "00000000-0000-4000-8000-000000005155";

  function scene(options: { crossCheckGated: boolean; binding: "bound" | "unbound"; recovery?: boolean }) {
    newApi();
    if (options.recovery !== false) {
      api.planRevisionRetries = true;
      client.protocolFeatures = [...client.protocolFeatures, "plan_revision_retry_v1"];
    }
    // The cross-check running rule is what makes the api decline the reclaim's `running` report and keep the row `claimed`.
    api.modelCrossCheckRunningRule = true;
    api.modelOrdinaryRunningRule = true;
    api.modelWallParkRow = true;
    const claim = freshClaim(2, {
      auto_approve: false, plan_cross_check_gated: options.crossCheckGated, resume_phase: "awaiting_approval", plan_md: SOURCE,
      plan_approved: false, resume_plan_at: new Date(Date.now() - 60_000).toISOString(),
      resume_gate_revision: 2, resume_gate_presentation_id: PRESENTATION,
      pause_pending: true, pause_mode: "wall",
    });
    const id = claim.run_id;
    api.seedGate(id, { revision: 2, presentationId: PRESENTATION, payload: { plan_md: SOURCE } });
    api.setOwnershipStatus(id, "claimed", 2);
    const [owed] = send(id, row("revise_plan", "Please add a rollback section 5155",
      options.binding === "bound" ? { gate_binding: "bound", gate_revision: 2 } : { gate_binding: "unbound" }));
    const fixture = providerFixture("claude", () => ({ plan: "# revised" }));
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const runner = runnerWith(() => ({ executor: fixture.executor, homeDir }), gitlab, undefined, nullLogger(), {
      planRevisionRetryPolicy: { random: () => 0, sleep: async () => {} },
    });
    const seen = captureFlight(runner, "enterWallPark");
    return { claim, id, owed: owed!, fixture, mrCalls, runner, seen };
  }

  /** What every variant shares: the revision round never reached the provider, nothing terminal was reported, the owner's
   *  revision is still owed, and the clone, HOME and session are all kept for the next claim. */
  function assertStoppedBeforeTheProvider(s: ReturnType<typeof scene>): void {
    assert.equal(s.fixture.starts.length, 0, "the provider was never asked");
    assert.ok(api.wallParkRequests.length >= 1, "the park was attempted");
    const statuses = stateStatuses(s.id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
    assert.equal(api.isApplied(s.id, s.owed.id), false, "the owner's revision stays owed for the next reclaim");
    assert.equal(s.mrCalls.length, 0);
    assert.equal(s.seen.flight?.preserveRecoveryClone, true, "the clone is preserved");
    assert.equal(s.seen.flight?.preserveSession, true, "the session is preserved");
    assert.ok(fs.existsSync(worktreeDirFor(Number(s.claim.issue_iid))), "the clone is retained");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained");
  }

  it("the api kept the row at `claimed` and refused the park: undeliverable, nonterminal, zero provider turns", async () => {
    const s = scene({ crossCheckGated: true, binding: "bound" });
    await executeUntilItEnds(s.runner, s.claim);

    assertStoppedBeforeTheProvider(s);
    assert.ok(api.crossCheckRunningRefusals.some(({ runId, status }) => runId === s.id && status === "claimed"));
    assert.equal((await client.getRunOwnership(s.id)).status, "claimed", "the refused running report kept the row claimed");
  });

  it("an ordinary claim reports running and takes the park with zero provider turns and the revision still owed", async () => {
    const s = scene({ crossCheckGated: false, binding: "bound" });
    await executeUntilItEnds(s.runner, s.claim);

    assertStoppedBeforeTheProvider(s);
    assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
    assert.ok(stateStatuses(s.id).includes("running"), "the runner advanced the claimed row before parking");
    assert.equal((await client.getRunOwnership(s.id)).status, "paused", "the api applied the park to the running row");
    assert.equal(api.holdReasonOf(s.id), "budget_exhausted");
  });

  // PRD #1497 M2 deliberately changes this: with no accepted revision the revision hook has nothing to check, so the
  // seeded wall must still park the round before dispatch instead of asking the provider (the pre-#5155 behaviour).
  for (const variant of [
    { name: "an owner revision bound to no gate leaves the revision control inactive (the hook exists and does nothing)", recovery: true },
    { name: "no revision recovery is negotiated (an older api): the hook is a no-op", recovery: false },
  ]) {
    it(`${variant.name}: the seeded wall parks before dispatch`, async () => {
      const s = scene({ crossCheckGated: false, binding: "unbound", recovery: variant.recovery });
      await executeUntilItEnds(s.runner, s.claim);

      assertStoppedBeforeTheProvider(s);
      assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
      assert.equal((await client.getRunOwnership(s.id)).status, "paused", "the api applied the park to the running row");
    });
  }
});

// ── Issue #5155: a wall trip DURING a planning turn, the owner's Extend, and the reclaim ─────────────────
//
// Production semantics modelled by FakeApi.modelWallParkRow (each comment on the fake names its statement):
// SetRunWallPark parks only a `running` row and keeps the session an earlier running report stored;
// ExtendAndResumeWallPark queues the run and marks the interrupted planning generation.
// The next claim withholds the row's session. The wall arrives as a `wall` pause input.

describe("RunRunner — a wall trip during a planning turn (issue #5155)", () => {
  const PLAN_AFTER_EXTEND = "# Plan after the extension";
  const RESTART_TEXT = "this run's planning stopped at its time limit; planning restarts from the issue without its earlier planning conversation, which was dropped";
  const { _comment, ...wallClaim } = JSON.parse(fs.readFileSync(
    new URL("../../fixtures/claims/planning-wall-fresh-claim.json", import.meta.url), "utf8",
  )) as Partial<ClaimResponse> & { _comment: string };

  function lineage(runId: string) {
    return api.messages(runId).filter((m) =>
      m.kind === "status" && m.payload.event === RESUME_LINEAGE_BREAK_EVENT,
    ).map((m) => ({ reason: m.payload.reason, text: m.payload.text }));
  }
  // The park's capture publishes its checkpoint, as in the other wall park suites here (the fake api has no checkpoint route).
  let restorePublish: () => void;
  beforeEach(() => { restorePublish = spyPublish().restore; });
  afterEach(() => restorePublish());

  /** Flight 1: a fresh claim whose first planning turn is still running when the `wall` pause lands. */
  async function parkMidTurn(iid: number, autoApprove = false) {
    api.modelWallParkRow = true;
    const { gitlab, calls: mrCalls } = fakeGitlab();
    const fixture = providerFixture("claude", () => ({ hang: true }));
    const claim = gitlabClaim(iid, { claim_generation: 1, auto_approve: autoApprove });
    sendWallOnceSessionStored(claim.run_id);
    const runner = runnerWith(() => ({ executor: fixture.executor, homeDir }), gitlab);
    const seen = captureFlight(runner, "enterWallPark");
    await executeUntilItEnds(runner, claim);
    return { claim, fixture, mrCalls, seen };
  }

  for (const [index, outcome] of (["accepted", "uncertain", "refused", "held", "hold refused", "accepted after early poison"] as const).entries()) {
    it(`local planning wall with a failed turn join: ${outcome}`, async t => {
      const fixture = providerFixture("claude", () => ({ hang: true }));
      const executor = fixture.executor;
      assert.ok(executor instanceof SdkExecutor);
      const earlyPoison = outcome === "accepted after early poison";
      const failure = earlyPoison
        ? new GuardedCommandUnconfirmedError("guarded command cleanup could not be confirmed")
        : new Error("turn-end guarded lane join failed");
      const poisonOrder: string[] = [];
      if (failure instanceof GuardedCommandUnconfirmedError) {
        const beginTurn = ClaudeCommandLane.prototype.beginTurn;
        t.mock.method(ClaudeCommandLane.prototype, "beginTurn", function (this: ClaudeCommandLane, signal: AbortSignal) {
          beginTurn.call(this, signal);
          // The hanging provider exits asynchronously on abort. Poison synchronously so the
          // real lane trips the executor before the provider exits and the turn joins the lane.
          signal.addEventListener("abort", () => {
            poisonOrder.push("wall abort");
            this["poison"](failure, true);
            poisonOrder.push("lane tripped");
          }, { once: true });
        });
      }
      const quiesce = ClaudeCommandLane.prototype.quiesce;
      let failedJoin = false;
      let laterJoins = 0;
      t.mock.method(ClaudeCommandLane.prototype, "quiesce", async function (this: ClaudeCommandLane, deadlineMs: number) {
        if (fixture.starts.length === 1 && !failedJoin) {
          failedJoin = true;
          if (earlyPoison) {
            try {
              await quiesce.call(this, deadlineMs);
            } catch (error) {
              if (error === failure) poisonOrder.push("join threw the same poison");
              throw error;
            }
            return;
          }
          throw failure;
        }
        if (failedJoin) laterJoins++;
        await quiesce.call(this, deadlineMs);
      });
      t.mock.method(executor, "reapAttributedProcesses", async () => ({ killed: [], left: [], complete: true }));
      const { gitlab, calls } = fakeGitlab();
      const iid = 515550 + index;
      const withHistory = outcome === "held" || outcome === "hold refused";
      const claim = gitlabClaim(iid, {
        claim_generation: 1,
        config: { run_timeout_seconds: 0.1, ...(withHistory ? { completion_contract_version: 1 } : {}) },
      });
      if (outcome === "accepted" || earlyPoison) api.modelWallParkRow = true;
      else if (outcome === "uncertain") api.setWallParkResponse("paused", 409);
      else api.setWallParkResponse("running", 409, { total: 7200, used: 1, completionAttempts: withHistory ? 1 : 0 });
      api.setCompletionHoldResponse(outcome === "hold refused" ? "running" : "paused", outcome === "hold refused" ? 409 : 200);
      api.setOwnershipStatus(claim.run_id, "running", 1);
      let result: ExecutorResult | undefined;
      let thrown: unknown;
      const run = executor.run.bind(executor);
      t.mock.method(executor, "run", async (ctx: RunContext) => {
        try {
          const commands = { protect: () => ({}), unprotect: () => true };
          return (result = await run({
            ...ctx,
            capturedMemory: () => ({ commands, context: {}, flight: {}, lifecycleRevision: 1 }) as never,
          }));
        }
        catch (error) { thrown = error; throw error; }
      });
      const runner = runnerWith(() => ({ executor, homeDir }), gitlab, undefined, nullLogger(), {
        quiesceRun: async () => QUIESCENT,
      });
      let captures = 0;
      const capture = runner["captureHoldContext"].bind(runner);
      runner["captureHoldContext"] = (...args) => {
        captures++;
        return capture(...args);
      };
      const seen = captureFlight(runner, "enterWallPark");
      await executeUntilItEnds(runner, claim);

      assert.equal(fixture.starts.length, 1);
      assert.equal(failedJoin, true);
      assert.ok(laterJoins > 0, "subsequent lane joins ran");
      if (earlyPoison) assert.deepEqual(poisonOrder, ["wall abort", "lane tripped", "join threw the same poison"]);
      assert.equal(api.wallParkRequests.length, 1, `the wall report reached the API (executor error=${String(thrown)})`);
      assert.equal(api.wallParkRequests[0]!.body.head, "");
      assert.equal(api.wallParkRequests[0]!.body.published, false);
      assert.ok(!("laneUnsettled" in api.wallParkRequests[0]!.body));
      assert.equal(captures, 0, "capture stayed closed despite successful process quiescence");
      assert.equal(calls.length, 0);
      if (outcome === "refused") {
        assert.equal(thrown, failure);
        return;
      }
      assert.equal(result?.laneUnsettled, true);
      assert.ok(outcome === "held" ? result?.completionHeld : result?.walled);
      if (earlyPoison) {
        assert.deepEqual(result?.walled, { reason: "run exceeded its wall-clock timeout" });
        assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused");
        assert.equal(api.sessionOf(claim.run_id), "session-1");
        assert.equal(seen.flight?.preserveSession, true);
      }
      assert.equal(api.completionHoldRequests.length, withHistory ? 1 : 0);
      if (withHistory) {
        assert.equal(api.completionHoldRequests[0]!.body.head, "");
        assert.ok(!("laneUnsettled" in api.completionHoldRequests[0]!.body));
      }
      assert.ok(!stateStatuses(claim.run_id).some(status => status === "failed" || status === "completed"));
      assert.equal(seen.flight?.keepGuardedInventoryOpen, true);
      assert.ok(fs.existsSync(worktreeDirFor(iid)));
      assert.ok(fs.existsSync(homeDir));
    });
  }

  it("parks the run instead of failing it: one wall_park, the row paused for budget_exhausted, no terminal report, work retained", async () => {
    const { claim, fixture, mrCalls, seen } = await parkMidTurn(515540);

    assert.equal(fixture.starts.length, 1, "the one planning turn was the one the wall dropped");
    assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
    const statuses = stateStatuses(claim.run_id);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed") && !statuses.includes("awaiting_approval"), JSON.stringify(statuses));
    assert.equal((await client.getRunOwnership(claim.run_id)).status, "paused", "the api applied the park to the running row");
    assert.equal(api.holdReasonOf(claim.run_id), "budget_exhausted");
    assert.equal(api.sessionOf(claim.run_id), "session-1", "the row kept the session the turn reported before the wall");
    assert.equal(mrCalls.length, 0);
    assert.equal(seen.flight?.preserveRecoveryClone, true, "the clone is preserved for the resume");
    assert.equal(seen.flight?.preserveSession, true, "the session is preserved for the resume");
    assert.ok(fs.existsSync(worktreeDirFor(515540)), "the clone is retained");
    assert.ok(fs.existsSync(homeDir), "the run HOME is retained");
  });

  it("after Extend the claim withholds the parked session and the fresh Claude turn re-plans to the gate", async () => {
    const { claim } = await parkMidTurn(515541);
    const runId = claim.run_id;
    assert.equal(api.wallParkRequests.length, 1);

    api.extendRun(runId);
    assert.equal((await client.getRunOwnership(runId)).status, "queued", "the Extend returned the parked row to the queue");
    assert.equal(api.holdReasonOf(runId), undefined, "and cleared its hold");
    const reclaim = api.claimFromState(claim);
    assert.deepEqual(Object.fromEntries(Object.keys(wallClaim).map((key) => [key, reclaim[key as keyof ClaimResponse]])), wallClaim);
    assert.equal(reclaim.resume_phase, undefined, "a claim with no plan omits the resume phase");
    assert.equal(api.sessionOf(runId), "session-1", "the row still stores the wall-parked session");
    assert.equal(reclaim.claim_generation, 2);
    assert.equal(reclaim.pause_pending, undefined, "the Extend settled the wall request");

    const { gitlab, calls: mrCalls } = fakeGitlab();
    const second = providerFixture("claude", () => ({ plan: PLAN_AFTER_EXTEND }));
    const gate = await executeToGate(runnerWith(() => ({ executor: second.executor, homeDir }), gitlab), reclaim);

    assert.equal(second.starts.length, 1, "one provider turn re-planned");
    assert.equal(second.starts[0]?.resume, undefined, "the SDK started a fresh session");
    assert.deepEqual(lineage(runId), [{ reason: "planning_wall_park", text: RESTART_TEXT }]);
    assert.equal(gate.plan_md, PLAN_AFTER_EXTEND, "the re-plan reached the human gate");
    assert.equal(api.wallParkRequests.length, 1, "the reclaim did not park again");
    const statuses = stateStatuses(runId);
    assert.ok(!statuses.includes("failed") && !statuses.includes("completed"), JSON.stringify(statuses));
    assert.equal(mrCalls.length, 0);
  });

  it("the wall park model refuses delayed gate reports without changing the saved row", async () => {
    const { claim } = await parkMidTurn(515546);
    const runId = claim.run_id;
    client.protocolFeatures = ["claim_generation_fence"];
    const required = await client.reportState(runId, {
      status: "awaiting_input", open_question_id: "stale-question", require_running: true,
      claim_generation: 1, session_id: "stale-question-session",
    });
    assert.equal(required.status, "paused");
    assert.equal(required.holdReason, "budget_exhausted");
    assert.equal(required.applied, false);
    const gate = await client.reportState(runId, {
      status: "awaiting_approval", plan_md: "# Late plan",
      claim_generation: 1, session_id: "stale-gate-session",
    });
    assert.equal(gate.status, "paused");
    assert.equal(gate.holdReason, "budget_exhausted");
    assert.equal(gate.applied, false);
    assert.equal(api.sessionOf(runId), "session-1");
    assert.equal(gates(runId).length, 0);
    api.extendRun(runId);
    assert.equal(api.claimFromState(claim).resume_phase, undefined);
  });

  it("the wall reclaim model only delivers an explicitly proven newer session that still matches the row", async () => {
    const { claim } = await parkMidTurn(515545);
    const runId = claim.run_id;
    api.extendRun(runId);
    const reclaim = api.claimFromState(claim);
    assert.equal(reclaim.session_id, null);

    // Requeue stands in for another loss of the flight. The original wall marker stays set.
    function requeue(generation: number) {
      api.setOwnershipStatus(runId, "queued", generation);
      return api.claimFromState(claim);
    }

    await client.reportState(runId, { status: "running", session_id: "legacy-session" });
    assert.equal(api.sessionOf(runId), "legacy-session");
    const stillFresh = requeue(2);
    assert.equal(stillFresh.session_id, null, "an unqualified report does not prove a session");
    assert.equal(stillFresh.planning_wall_fresh, true);

    client.protocolFeatures = ["claim_generation_fence"];
    await client.reportState(runId, { status: "running", session_id: "proved-session", claim_generation: 3 });
    const withProof = requeue(3);
    assert.equal(withProof.session_id, "proved-session");
    assert.equal(withProof.planning_wall_fresh, undefined);

    client.protocolFeatures = [];
    await client.reportState(runId, { status: "running", session_id: "another-legacy-session" });
    assert.equal(api.sessionOf(runId), "another-legacy-session");
    const changed = requeue(4);
    assert.equal(changed.session_id, null, "a different stored ID cannot inherit the proof");
    assert.equal(changed.planning_wall_fresh, true);
  });

  it("an autopilot wall resume with an empty phase still announces a planning restart", async () => {
    const { claim } = await parkMidTurn(515542, true);
    api.extendRun(claim.run_id);
    const reclaim = api.claimFromState(claim, { resume_phase: "" });
    assert.equal(reclaim.plan_approved, true, "autopilot approval alone is not an approved plan");
    assert.equal(reclaim.plan_md, null);
    assert.equal(reclaim.session_id, null);
    assert.equal(reclaim.planning_wall_fresh, true);
    const { gitlab } = fakeGitlab();
    const seen: RunContext[] = [];
    await runnerWith(() => ({ executor: { async run(ctx) { seen.push(ctx); return { branch: ctx.branch }; } } }), gitlab).execute(reclaim);
    assert.equal(seen.length, 1);
    assert.equal(seen[0]?.sessionId, undefined);
    assert.deepEqual(lineage(claim.run_id), [{ reason: "planning_wall_park", text: RESTART_TEXT }]);
  });

  it("re-presents the submitted owner-gate plan when the earlier planning session was dropped", async () => {
    const claim = gitlabClaim(515543, {
      ...wallClaim, claim_generation: 2, auto_approve: false, resume_phase: "awaiting_approval", plan_md: "# Submitted plan",
    });
    const { gitlab } = fakeGitlab();
    const provider = providerFixture("claude", () => ({ plan: "# Unexpected re-plan" }));
    const gate = await executeToGate(runnerWith(() => ({ executor: provider.executor, homeDir }), gitlab), claim);
    assert.equal(gate.plan_md, "# Submitted plan");
    assert.equal(provider.starts.length, 0, "the SDK waits for the owner's verdict before dispatching a turn");
    assert.ok(!api.messages(claim.run_id).some(message => JSON.stringify(message.payload).includes("plan gate after a credential switch")));
    assert.deepEqual(lineage(claim.run_id), [{
      reason: "planning_wall_park",
      text: "this run's earlier planning conversation was dropped; its submitted plan will be re-presented or revised in a new session",
    }]);
  });

  it("uses a neutral lineage notice for an implementing claim", async () => {
    const claim = gitlabClaim(515544, {
      ...wallClaim, claim_generation: 2, resume_phase: "implementing", plan_md: "# Approved plan", plan_approved: true,
    });
    const { gitlab } = fakeGitlab();
    const seen: RunContext[] = [];
    await runnerWith(() => ({ executor: { async run(ctx) { seen.push(ctx); return { branch: ctx.branch }; } } }), gitlab).execute(claim);
    assert.equal(seen.length, 1);
    assert.equal(seen[0]?.sessionId, undefined);
    assert.deepEqual(lineage(claim.run_id), [{
      reason: "planning_wall_park",
      text: "this run's earlier session was dropped; the run continues in a new session",
    }]);
  });

  // An automatic cross-check revision can also park mid-turn. The reclaim learns the next
  // checker round from the server's metadata and submits the new plan there before any gate.
  it("an automatic cross-check revision parked at the wall: after the Extend the re-plan goes to the next checker round, with no gate report or approval first", { skip: process.platform !== "linux" && "Linux /proc capture required" }, async () => {
    const CHECKER = "22222222-2222-4222-8222-222222222222";
    const DIGEST = "b".repeat(64);
    const checkerCandidate = (runId: string, body: Record<string, unknown>, verdict: "revise" | "approve") => {
      const { stage: _stage, claim_generation: _generation, round = 1, ...candidate } = body;
      const generation = body.claim_generation as number;
      return { result: "candidate", round, checker_run_id: CHECKER, candidate_digest: DIGEST, candidate_generation: generation,
        verdict, reason_class: verdict, findings: verdict === "revise" ? { summary: "tighten the plan", items: [] } : null,
        deadline_at: new Date(Date.now() + 60_000).toISOString(),
        lead_last_seq: Math.max(0, ...api.messages(runId).map((m) => m.seq)), claim_generation: generation,
        plan_cross_check_settled: true, gate_revision: 0, current_plan_sha256: "0".repeat(64),
        candidate: { ...candidate, milestones: [], required_capabilities: [], required_tools: [], size_class: "s" },
        automatic_revision_limit: 2, automatic_rounds_enabled: true };
    };
    newApi();
    api.checkedTransport = true;
    api.usageHandler = () => ({ status: 200, body: {} });
    api.modelWallParkRow = true;
    const claim = freshClaim(1, { kind: "issue", auto_approve: false, plan_cross_check_gated: true });
    const runId = claim.run_id;
    let secondRound: { gates: number; approvals: number; checkedStorage: number } | undefined;
    api.crossCheckHandler = ({ method, body }) => {
      if (method === "GET") return { status: 200, body: undefined };
      const round = body.round as number;
      if (round === 2) secondRound = {
        gates: gates(runId).length,
        approvals: api.inputRows(runId).filter((r) => r.kind === "approve_plan").length,
        checkedStorage: api.states.filter((s) => s.runId === runId && s.body.status === "running" && s.body.candidate_digest).length,
      };
      return { status: 200, body: checkerCandidate(runId, body, round === 1 ? "revise" : "approve") };
    };
    const timing = { preparationMs: 3000, backoffMs: [1, 2] as const, requestMs: 100, pollMs: 5 };

    // Flight 1: the lead plans (round 1), the checker asks for a revision, and the wall lands during that revision turn.
    const first = providerFixture("claude", (n) => {
      if (n === 1) return { plan: "# Plan v1" };
      api.setInputs(runId, [{ id: 515_601, kind: "pause", body: "wall" }]);
      return { hang: true };
    });
    const { gitlab } = fakeGitlab();
    await executeUntilItEnds(runnerWith(() => ({ executor: first.executor, homeDir }), gitlab, undefined, nullLogger(), { planCrossCheckTiming: timing }), claim);

    assert.equal(first.starts.length, 2, "the plan turn and the automatic revision turn the wall dropped");
    assert.deepEqual(api.crossCheckRequests.filter((r) => r.method === "POST").map((r) => r.body.round), [1]);
    assert.equal(api.wallParkRequests.length, 1, "exactly one wall_park report");
    assert.equal(gates(runId).length, 0, "an automatic revision publishes no gate");
    assert.ok(!stateStatuses(runId).includes("failed"), JSON.stringify(stateStatuses(runId)));
    assert.equal((await client.getRunOwnership(runId)).status, "paused");

    // The owner extends; the next claim holds no plan, so it enters planning. The server's latest metadata names round 2.
    api.extendRun(runId);
    const reclaim = api.claimFromState(claim);
    assert.equal(reclaim.resume_phase, undefined);
    assert.equal(reclaim.planning_wall_fresh, true);
    api.crossCheckLatestHandler = () => ({ status: 200, body: {
      result: "latest", round: 1, candidate_generation: 1, automatic_revision_limit: 2, automatic_rounds_enabled: true,
      next_round: 2, next_round_eligible: true, fallback_reason: "",
    } });
    const second = providerFixture("claude", () => ({ plan: "# Plan v2" }));
    const { gitlab: gitlab2 } = fakeGitlab();
    const gate = await executeToGate(runnerWith(() => ({ executor: second.executor, homeDir }), gitlab2, undefined, nullLogger(), { planCrossCheckTiming: timing }), reclaim);

    assert.equal(second.starts.length, 1, "one provider turn re-planned");
    assert.deepEqual(api.crossCheckRequests.filter((r) => r.method === "POST").map((r) => r.body.round), [1, 2], "the re-plan went to the next checker round");
    assert.deepEqual(secondRound, { gates: 0, approvals: 0, checkedStorage: 0 }, "no gate report, approval or checked storage existed when round 2 was submitted");
    assert.equal(gate.plan_md, "# Plan v2", "the gate presents the re-plan the checker read");
    assert.equal(gate.candidate_digest, DIGEST);
    assert.equal(api.wallParkRequests.length, 1, "the reclaim did not park again");
    assert.ok(!stateStatuses(runId).includes("failed") && !stateStatuses(runId).includes("completed"), JSON.stringify(stateStatuses(runId)));
  });
});
