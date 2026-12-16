// Issue #5142 (D10.6): the artifact capture of a Codex eval trial follows an owner's extension of the wall in place through
// both finalize boundaries. A real runner flight over the real Codex safety facade (codexRig): the owner's extension
// arrives while the first boundary is queued, quiescing, reconciling, reaping or running its action, or while the second
// flushes or uploads, and the work done after the original deadline is uploaded, acknowledged first, through the
// same permit. A failure is the wall's only when it carries the cut of the bound that ended it. The stub-executor
// cases are in eval-wall-capture.test.ts.
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, test } from "node:test";
import { PassThrough } from "node:stream";
import { CodexRequestFailure } from "../src/client.js";
import { SupervisedChildExitTimeoutError } from "../src/codex/launcher.js";
import { EvalArtifactUploadUnknownError } from "../src/eval-trial.js";
import type { RunContext } from "../src/executor.js";
import { LeadConfigReporter } from "../src/lead-config-report.js";
import type { ClaimResponse } from "../src/protocol.js";
import { codexRig, FakeCodexExecutor, manualDeadline, type CodexRig } from "./runner-codex-sinks-fixture.js";
import {
  ackBodies, assertAckedBeforeUpload, assertCompleted, holdCapture, hooks, installCaptureHarness, lastReport, latch, startRunner,
  stamp, trialClaim, until, uploadedPatch, wait, writeWork,
} from "./eval-wall-capture-fixture.js";
import { api } from "./runner-harness.js";

installCaptureHarness();

const codexExecutor = (rig: CodexRig, behavior: (ctx: RunContext) => Promise<{ branch: string }> = async ctx => { writeWork(ctx); return { branch: ctx.branch }; }) =>
  new FakeCodexExecutor(rig.safety, behavior as never, rig.settle, rig.capture);

describe("a Codex capture follows an extended wall through the first boundary", () => {
  test("queue wait: a boundary that queued behind another past the old deadline runs on the raised one", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const rig = codexRig();
    const held = latch();
    const release = latch();
    let holder: Promise<void> | undefined;
    const executor = codexExecutor(rig, async ctx => {
      writeWork(ctx);
      holder = rig.safety.withBoundary({ boundary: "finalize", deadlineMs: 120_000 }, async () => { held.open(); await release.opened; });
      await held.opened;
      return { branch: ctx.branch };
    });
    const run = startRunner(executor).execute(claim);
    try {
      await Promise.race([until(() => rig.boundaries.length >= 2, "the capture boundary to queue"),
        run.then(() => { throw new Error("execute settled before the capture boundary queued"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
      await holder;
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
  });

  test("quiesce wait: accepted work that settles after the old deadline and writes a file is captured and uploaded", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const rig = codexRig();
    let worktree = "";
    let accepted: ReturnType<CodexRig["registry"]["reserveLaunch"]> | undefined;
    const executor = codexExecutor(rig, async ctx => {
      worktree = ctx.worktreePath;
      writeWork(ctx);
      // An accepted child turn that is still settling when the boundary starts to quiesce.
      accepted = rig.registry.reserveLaunch("provider");
      return { branch: ctx.branch };
    });
    const run = startRunner(executor).execute(claim);
    try {
      await Promise.race([until(() => rig.boundaries.length >= 1, "the capture boundary to start"),
        run.then(() => { throw new Error("execute settled before the capture boundary"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
      assert.equal(hooks.uploads.length, 0, "still waiting for the accepted turn");
      fs.writeFileSync(path.join(worktree, "turn-output.txt"), "written by the turn after the old deadline\n");
    } finally {
      if (accepted?.kind === "reserved") rig.registry.cancelReservation(accepted.reservation);
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
    assert.match(uploadedPatch(), /turn-output\.txt/, "what the turn wrote after the old deadline is in the artifact");
  });

  test("reconcile and reap end before the old deadline, and the action then runs past it on the same permit", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const reconcileGate = latch();
    const reapGate = latch();
    const reconciling = latch();
    const reaping = latch();
    const rig = codexRig({
      credentialClient: {
        refreshCodex: async () => { reconciling.open(); await reconcileGate.opened; return { access_token: "refresh-token", generation: 7, outcome: "advanced" }; },
        releaseCodex: async () => ({ access_token: "release-token" }),
      } as never,
    });
    const root = rig.registry.reserveLaunch("provider");
    assert.equal(root.kind, "reserved");
    if (root.kind === "reserved") {
      rig.registry.registerRoot(root.reservation, {
        kind: "provider",
        reap: async () => { reaping.open(); await reapGate.opened; return { ok: true }; },
        dispose: async () => undefined,
      });
    }
    const entered = latch();
    const release = latch();
    let permitAtEntry: AbortSignal | undefined;
    const original = rig.safety.withBoundary.bind(rig.safety);
    t.mock.method(rig.safety, "withBoundary", (request: Parameters<typeof original>[0], action: Parameters<typeof original>[1]) =>
      original(request, async permit => { permitAtEntry ??= permit.signal; return action(permit); }));
    holdCapture(t, entered, release.opened);
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([reconciling.opened, run.then(() => { throw new Error("execute settled before the reconcile"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await wait(100);
      reconcileGate.open();
      await Promise.race([reaping.opened, run.then(() => { throw new Error("execute settled before the reap"); })]);
      await wait(100);
      reapGate.open();
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the action"); })]);
      assert.ok(Date.now() < wallMs, "reconcile and reap ended before the old deadline");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
      assert.equal(permitAtEntry?.aborted, false, "the action's permit outlived the old deadline");
    } finally {
      reconcileGate.open();
      reapGate.open();
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
    assert.ok(rig.processSpawns() > 0, "the capture's Git children ran as boundary processes of that permit, launched after the raise");
  });
});

describe("a Codex capture follows an extended wall through the second boundary", () => {
  test("flush: a message flush held across the old deadline ends clean, then the upload follows the raised deadline", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const rig = codexRig();
    const flushing = latch();
    const release = latch();
    let emit: RunContext["emit"] | undefined;
    let held = false;
    // A message that only the second boundary's flush can send: it is emitted as that boundary is requested.
    const original = rig.safety.withBoundary.bind(rig.safety);
    t.mock.method(rig.safety, "withBoundary", (request: Parameters<typeof original>[0], action: Parameters<typeof original>[1]) => {
      if (rig.boundaries.length === 1) emit?.({ kind: "status", agent: "worker", payload: { text: "the last words" } });
      return original(request, action);
    });
    hooks.messagesGate = async signal => {
      if (held || rig.boundaries.length < 2) return;
      held = true;
      flushing.open();
      await Promise.race([release.opened, new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }))]);
      signal.throwIfAborted();
    };
    const executor = codexExecutor(rig, async ctx => { emit = ctx.emit; writeWork(ctx); return { branch: ctx.branch }; });
    const run = startRunner(executor).execute(claim);
    try {
      await Promise.race([flushing.opened, run.then(() => { throw new Error("execute settled before the second boundary's flush"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
  });

  test("upload: an upload held across the old deadline completes through the same permit, and the delivery is acknowledged at once", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const rig = codexRig();
    const held = latch();
    const release = latch();
    hooks.artifactGate = async signal => {
      held.open();
      await Promise.race([release.opened, new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }))]);
      signal.throwIfAborted();
    };
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the upload"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => api.evalWallRows(claim.run_id).every(row => row.state === "applied"), "the delivery to be acknowledged during the upload");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assert.deepEqual(ackBodies(claim.run_id).map(body => body.armed_deadline_at), [delivered]);
  });

  test("a cut of the second boundary at the raised deadline, after the first boundary advanced the acknowledgement: wall_exceeded there, armed, nothing refused", async t => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 900, "789");
    const rig = codexRig();
    const entered = latch();
    const release = latch();
    holdCapture(t, entered, release.opened);
    const pending = latch();
    // The second boundary's lead-config drain waits for its own deadline.
    t.mock.method(LeadConfigReporter.prototype, "awaitPending", async (signal: AbortSignal) => {
      pending.open();
      await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      signal.throwIfAborted();
    });
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await wait(200);
    } finally {
      release.open();
    }
    await run;
    assert.equal(rig.boundaries.length, 2);
    const last = lastReport(claim.run_id);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, delivered, "the cut is the raised deadline");
    const acks = ackBodies(claim.run_id);
    assert.equal(acks.at(-1)?.armed_deadline_at, delivered, "armed is the deadline the first boundary advanced the acknowledgement to");
    assert.ok(acks.every(body => !("refused_deadline_at" in body)));
    assert.equal(hooks.uploads.length, 0);
  });
});

/** A stopped child's cleanup the test holds: `reaping` opens when its root begins to reap, and the reap ends when `release` opens. */
interface HeldCleanup {
  readonly reaping: ReturnType<typeof latch>;
  readonly release: ReturnType<typeof latch>;
  /** Runs once the reap has begun and the flight is waiting on it, with the claim and the deadline already delivered. */
  readonly meanwhile: (claim: ClaimResponse, wallMs: number) => Promise<void>;
}

/** How many reads of the eval-wall route the api has answered for the run. */
const wallReads = (runId: string): number =>
  api.evalWallRequests.filter(request => request.runId === runId && request.method === "GET").length;

/**
 * One flight in which the first boundary child that `pick` selects (by its argv) never exits by itself: the owner's later
 * deadline is delivered and armed while it runs, and `stop` then ends its wait. `stop` is handed the wait budget the supervisor
 * gave the child (the time to the deadline it was launched with) and answers how long after that budget the wait fails, and
 * with what. Its root reaps clean only on a positive budget, as a real reap handed none does not. A `cleanup` holds that reap
 * (the last thing the stopped child's step does before its failure travels up) while the test does `meanwhile`. The first
 * delivery is `deliveredAfterMs` past the original deadline.
 */
async function runHeldChild(
  pick: (argv: readonly string[]) => boolean,
  wallInMs: number,
  stop: (waitMs: number) => { readonly afterMs: number; readonly error: Error },
  cleanup?: HeldCleanup,
  deliveredAfterMs = 60_000,
) {
  const wallMs = Date.now() + wallInMs;
  const original = stamp(wallMs);
  const claim = trialClaim(original);
  const delivered = stamp(wallMs + deliveredAfterMs, "789");
  const launched = latch();
  const reapBudgets: number[] = [];
  let held = false;
  const rig = codexRig({
    boundaryProcess: request => {
      if (held || !pick(request.argv)) return undefined;
      held = true;
      launched.open();
      const stdout = new PassThrough();
      const stderr = new PassThrough();
      return {
        root: {
          kind: "boundary_action",
          reap: async budgetMs => {
            reapBudgets.push(budgetMs);
            cleanup?.reaping.open();
            await cleanup?.release.opened;
            return budgetMs > 0 ? { ok: true } : { ok: false, error: { category: "timeout", message: "reap was given no budget" } };
          },
          dispose: async () => undefined,
        },
        stdin: new PassThrough(), stdout, stderr,
        waitChild: waitMs => new Promise((_resolve, reject) => {
          const { afterMs, error } = stop(waitMs);
          setTimeout(() => {
            // The stopped child's pipes close with it.
            stdout.end();
            stderr.end();
            reject(error);
          }, waitMs + afterMs);
        }),
      };
    },
  });
  hooks.stateGate = async body => { if (body.status === "failed") hooks.events.push("report failed"); };
  const run = startRunner(codexExecutor(rig)).execute(claim);
  await Promise.race([launched.opened, run.then(() => { throw new Error("execute settled before the selected capture child launched"); })]);
  api.deliverEvalWall(claim.run_id, delivered);
  await until(() => ackBodies(claim.run_id).length > 0, "the delivery to be armed and acknowledged as held");
  assert.ok(Date.now() < wallMs, "the delivery arrived before the child's bound");
  if (cleanup) {
    try {
      await Promise.race([cleanup.reaping.opened, run.then(() => { throw new Error("execute settled before the stopped child was reaped"); })]);
      await cleanup.meanwhile(claim, wallMs);
    } finally {
      cleanup.release.open();
    }
  }
  await run;
  assert.ok(held, "a capture child was launched");
  return { claim, original, delivered, reapBudgets };
}

/** The launcher stops a child at the deadline it was launched with, and raises its typed exit timeout: the failure must be the wall's. */
async function heldChildFlight(pick: (argv: readonly string[]) => boolean, wallInMs: number): Promise<void> {
  const { claim, original, delivered, reapBudgets } = await runHeldChild(pick, wallInMs,
    waitMs => ({ afterMs: 0, error: new SupervisedChildExitTimeoutError(waitMs) }));
  const last = lastReport(claim.run_id);
  assert.equal(last?.status, "failed");
  assert.equal(last?.failure_reason, "wall_exceeded", "the child's failure carries the cut of the bound that stopped it");
  assert.equal(last?.eval_wall_stopped_at, original, "that bound is the old deadline, by its own string, not the armed one");
  const lastAck = ackBodies(claim.run_id).at(-1);
  assert.equal(lastAck?.armed_deadline_at, original, "armed: the cut's own deadline");
  assert.equal(lastAck?.refused_deadline_at, delivered, "refused: the later deadline that was not honoured");
  assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "failed" }]);
  const ack = hooks.events.indexOf(`ack armed=${original} refused=${delivered}`);
  const report = hooks.events.indexOf("report failed");
  assert.ok(ack >= 0 && report > ack, `the refusal is acknowledged before the report; events: ${JSON.stringify(hooks.events)}`);
  assert.equal(hooks.uploads.length, 0);
  assert.equal(reapBudgets.length, 1);
  assert.ok(reapBudgets[0]! > 30_000, `the child was reaped on the raised deadline's budget, not on the spent one (${reapBudgets[0]} ms)`);
}

describe("a Codex capture child launched before a delivery ends on the bound it was launched with", () => {
  test("stopped at the old deadline after a later one was armed: wall_exceeded at the old deadline, the delivery refused, acknowledged before the report", async () => {
    await heldChildFlight(() => true, 3500);
  });

  // Verification row: a step capped at D0 fails there, its cleanup is held past D1's delivery, and D2 is delivered and armed
  // while it is held. The failure still carries D0's cut, so the trial stops at D0 and the NEWEST deadline is the one refused;
  // the api settles both deliveries as failed, and no acknowledgement ever claims either of them as armed.
  test("stopped at the old deadline while its cleanup is held past a second delivery: armed D0, refused the newest, both deliveries failed", async () => {
    const reaping = latch();
    const release = latch();
    let newest = "";
    const { claim, original, delivered } = await runHeldChild(() => true, 3500,
      waitMs => ({ afterMs: 0, error: new SupervisedChildExitTimeoutError(waitMs) }),
      {
        reaping, release,
        meanwhile: async (held, wallMs) => {
          newest = stamp(wallMs + 120_000, "790");
          const readsBefore = wallReads(held.run_id);
          api.deliverEvalWall(held.run_id, newest);
          // The poller reads and applies one delivery at a time: the first read that starts after this one is made sees it, and the
          // pass of that read has ended (the deadline armed) before the next read begins.
          await until(() => wallReads(held.run_id) >= readsBefore + 2, "a full poll pass to arm the newest delivery");
          assert.ok(!hooks.events.includes("report failed"), "nothing was reported while the cleanup was held");
          const acks = ackBodies(held.run_id);
          assert.ok(acks.length > 0 && acks.every(body => body.armed_deadline_at === stamp(wallMs) && !("refused_deadline_at" in body)),
            `the held capture only ever claimed the old deadline as armed: ${JSON.stringify(acks)}`);
        },
      });
    assert.notEqual(newest, delivered);
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, original, "the stop is the child's own bound, by its own string");
    const acks = ackBodies(claim.run_id);
    assert.equal(acks.at(-1)?.armed_deadline_at, original, "armed: the cut's own deadline");
    assert.equal(acks.at(-1)?.refused_deadline_at, newest, "refused: the newest deadline, which was never honoured");
    assert.ok(acks.every(body => body.armed_deadline_at !== delivered && body.armed_deadline_at !== newest),
      `no acknowledgement claims a later deadline as armed: ${JSON.stringify(acks)}`);
    assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "failed" }, { target: newest, state: "failed" }]);
    const ack = hooks.events.indexOf(`ack armed=${original} refused=${newest}`);
    const report = hooks.events.indexOf("report failed");
    assert.ok(ack >= 0 && report > ack, `the refusal is acknowledged before the report; events: ${JSON.stringify(hooks.events)}`);
    assert.equal(hooks.uploads.length, 0);
  });

  // The timer of the later deadline fires while the stopped child's cleanup is still held: the wall latches a plain stop at the
  // later deadline before any failure reaches the capture. The later deadline was armed while the child ran but the capture was
  // holding it back, and a stop does not release it: until a failure arrives, the api is told the old deadline is the armed one.
  // Which deadline the trial then stops at depends on which abort the failure carries (the cut of the child's own bound, or the
  // later deadline's timer), so the end state is only held to be consistent: the report names what the last acknowledgement armed.
  test("the later deadline's own timer fires while a stopped child's cleanup is held: no acknowledgement claims it as armed before the failure arrives, and the report matches the last one", async () => {
    const reaping = latch();
    const release = latch();
    const afterMs = 900;
    const { claim, original, delivered } = await runHeldChild(() => true, 3500,
      waitMs => ({ afterMs: 0, error: new SupervisedChildExitTimeoutError(waitMs) }),
      {
        reaping, release,
        meanwhile: async (held, wallMs) => {
          await until(() => Date.now() > wallMs + afterMs + 150, "the later deadline to pass while the cleanup is held");
          // The poller keeps reading through it: a full pass begins and ends after the timer has fired.
          const readsBefore = wallReads(held.run_id);
          await until(() => wallReads(held.run_id) >= readsBefore + 2, "polls after the later deadline fired");
          assert.ok(!hooks.events.includes("report failed"), "nothing was reported while the cleanup was held");
          const acks = ackBodies(held.run_id);
          assert.ok(acks.length > 0 && acks.every(body => body.armed_deadline_at === stamp(wallMs) && !("refused_deadline_at" in body)),
            `nothing past the confirmed deadline was claimed as armed while the cleanup was held: ${JSON.stringify(acks)}`);
        },
      }, afterMs);
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded");
    const lastAck = ackBodies(claim.run_id).at(-1);
    assert.ok(last?.eval_wall_stopped_at === original || last?.eval_wall_stopped_at === delivered, `the stop names one of the two deadlines: ${String(last?.eval_wall_stopped_at)}`);
    assert.equal(lastAck?.armed_deadline_at, last?.eval_wall_stopped_at, "the report names the deadline the last acknowledgement armed");
    assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: lastAck?.refused_deadline_at === delivered ? "failed" : "applied" }]);
    const ack = hooks.events.lastIndexOf(`ack armed=${String(lastAck?.armed_deadline_at)} refused=${String(lastAck?.refused_deadline_at ?? "none")}`);
    assert.ok(ack >= 0 && hooks.events.indexOf("report failed") > ack, `the last acknowledgement precedes the report; events: ${JSON.stringify(hooks.events)}`);
    assert.equal(hooks.uploads.length, 0);
  });

  // The child's failure is the wall's by its cause, never by the time it is handled at: a child that fails for another reason
  // only after the bound it was launched with has passed is not what that bound ended, so the capture keeps its own reason.
  test("failed for an unrelated reason after the old deadline passed: artifact_capture, with no stop deadline and no upload", async () => {
    const { claim } = await runHeldChild(() => true, 3500,
      () => ({ afterMs: 150, error: new Error("the held child failed for its own reason") }));
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture", "an unrelated failure is not the wall's, however late it is handled");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.ok(ackBodies(claim.run_id).every(body => !("refused_deadline_at" in body)), "no delivery was refused for a cut that did not happen");
    assert.equal(hooks.uploads.length, 0);
  });
});

// The credential scan of the capture swallows a child's failure into an untrusted verdict, which the capture then refuses
// with an error of its own. The refusal still names the bound that ended the scan, so the trial's failure is the wall's.
describe("a Codex capture's credential scan child launched before a delivery ends on the bound it was launched with", () => {
  const has = (...words: string[]) => (argv: readonly string[]): boolean => words.every(word => argv.includes(word));
  const children: ReadonlyArray<readonly [string, (argv: readonly string[]) => boolean]> = [
    ["the path pass's commit listing", has("rev-list", "--parents")],
    ["the path pass's diff reader", has("diff-tree", "--stdin", "--no-replace-objects")],
    ["the object pass's listing", has("rev-list", "--objects")],
    ["the object pass's size check", has("cat-file", "--batch-check", "--no-replace-objects")],
    ["the object pass's reader", has("cat-file", "--batch", "--no-replace-objects")],
  ];
  for (const [label, pick] of children) {
    test(`${label}: stopped at the old deadline after a later one was armed: wall_exceeded at the old deadline, the delivery refused`, async () => {
      await heldChildFlight(pick, 4500);
    });
  }
});

// The credential reconcile checks the bound it was handed before and after an exchange, and a raise during it does not
// lengthen that bound. A refresh that comes back after it ended the step at it: the refusal names the reconcile's own
// deadline, so the trial is the wall's. (An exchange still in flight is not bounded by it: it ends when its signal aborts
// (the boundary's, which follows a raise, or the lifecycle's) or at the client's HTTP timeout; of these aborts, only the
// boundary timer's names a cut: see the exchange the boundary's own deadline cancelled, further down.)
describe("a Codex credential reconcile held across the old deadline ends on the bound it ran on", () => {
  test("a refresh that returns after the old deadline while a later one is armed: wall_exceeded at the old deadline, the delivery refused, nothing uploaded", async () => {
    const wallMs = Date.now() + 3500;
    const original = stamp(wallMs);
    const claim = trialClaim(original);
    const delivered = stamp(wallMs + 60_000, "789");
    const refreshing = latch();
    const release = latch();
    const rig = codexRig({
      credentialClient: {
        refreshCodex: async () => { refreshing.open(); await release.opened; return { access_token: "refresh-token", generation: 7, outcome: "advanced" }; },
        releaseCodex: async () => ({ access_token: "release-token" }),
      } as never,
    });
    hooks.stateGate = async body => { if (body.status === "failed") hooks.events.push("report failed"); };
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([refreshing.opened, run.then(() => { throw new Error("execute settled before the reconcile"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => ackBodies(claim.run_id).length > 0, "the delivery to be armed and acknowledged as held");
      assert.ok(Date.now() < wallMs, "the delivery arrived before the old deadline");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass while the refresh is held");
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded", "the refusal names the reconcile's own deadline");
    assert.equal(last?.eval_wall_stopped_at, original, "that bound is the old deadline, by its own string");
    const acks = ackBodies(claim.run_id);
    assert.equal(acks.at(-1)?.armed_deadline_at, original, "armed: the cut's own deadline");
    assert.equal(acks.at(-1)?.refused_deadline_at, delivered, "refused: the later deadline that was not honoured");
    assert.ok(acks.every(body => body.armed_deadline_at !== delivered), `no acknowledgement claimed the later deadline as armed: ${JSON.stringify(acks)}`);
    assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "failed" }]);
    const ack = hooks.events.indexOf(`ack armed=${original} refused=${delivered}`);
    const report = hooks.events.indexOf("report failed");
    assert.ok(ack >= 0 && report > ack, `the refusal is acknowledged before the report; events: ${JSON.stringify(hooks.events)}`);
    assert.equal(hooks.uploads.length, 0);
    assert.equal(rig.boundaries.length, 1, "the second boundary never started");
  });
});

describe("a Codex failure is the wall's only when it carries the cut, not when a cut was recorded first", () => {
  test("an unknown upload outcome inside a boundary whose own deadline fired keeps today's handling, with no stop deadline", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const deadline = manualDeadline("finalize");
    const rig = codexRig({ armDeadline: deadline.armDeadline });
    const entered = latch();
    const release = latch();
    let permitSignal: AbortSignal | undefined;
    const original = rig.safety.withBoundary.bind(rig.safety);
    t.mock.method(rig.safety, "withBoundary", (request: Parameters<typeof original>[0], action: Parameters<typeof original>[1]) =>
      original(request, async permit => { permitSignal ??= permit.signal; return action(permit); }));
    // The action fails with the unknown upload outcome, and names the boundary's own timer cut as its cause: the boundary
    // error that wraps it is tagged with that cut.
    holdCapture(t, entered, release.opened, () => {
      throw Object.assign(new EvalArtifactUploadUnknownError(), { cause: permitSignal!.reason as unknown });
    });
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      deadline.fire();
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture", "the same outcome as before the wall could be extended");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
  });

  test("an unrelated failure of the action after the boundary's own deadline fired keeps its reason, with no stop deadline", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const deadline = manualDeadline("finalize");
    const rig = codexRig({ armDeadline: deadline.armDeadline });
    const entered = latch();
    const release = latch();
    holdCapture(t, entered, release.opened, () => { throw new Error("capture exploded"); });
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      // The boundary's own timer fires: it records a cut at the raised bound and aborts the permit.
      deadline.fire();
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture", "the action failed for its own reason first");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
  });

  // The counterpart of the case above: the same unrelated failure, reported once the clock has passed the deadline now armed.
  // dispatchFailure checks that deadline first, so the trial stopped at its wall whatever the capture failed on.
  test("an unrelated failure of the action reported after the armed deadline passed is the wall's, at that deadline", async t => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 900, "789");
    const deadline = manualDeadline("finalize");
    const rig = codexRig({ armDeadline: deadline.armDeadline });
    const entered = latch();
    const release = latch();
    holdCapture(t, entered, release.opened, () => { throw new Error("capture exploded"); });
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      // The boundary's own timer never fires here, so the failure carries no cut of it.
      await until(() => Date.now() > wallMs + 1050, "the raised deadline to pass");
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, delivered, "the stop is the armed deadline, by its own string");
    assert.equal(hooks.uploads.length, 0);
  });

  test("an unrelated reconcile refusal after the boundary's own deadline fired keeps its reason, with no stop deadline", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const deadline = manualDeadline("finalize");
    const reconciling = latch();
    const release = latch();
    const rig = codexRig({
      armDeadline: deadline.armDeadline,
      credentialClient: {
        refreshCodex: async () => { reconciling.open(); await release.opened; throw new Error("refresh contended"); },
        releaseCodex: async () => { throw new Error("release contended"); },
      } as never,
    });
    const run = startRunner(codexExecutor(rig)).execute(claim);
    try {
      await Promise.race([reconciling.opened, run.then(() => { throw new Error("execute settled before the reconcile"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      deadline.fire();
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
    assert.equal(rig.boundaries.length, 1, "the second boundary never started");
  });

  // The counterpart of the reconcile refusal above: the same hand-fired timer, but what ends the reconcile is that timer's own
  // abort (the exchange is rejected as cancelled by the signal it was handed), so the refusal names the abort's reason, and that
  // reason is the cut the timer recorded. Nothing here reads the clock: when the timer fires the wall's clock has reached
  // neither deadline. The exchange is in flight when the delivery arrives, and only the signal it was handed ends it here (the
  // fake client has no HTTP timeout): that signal follows the raise, so the cut it names is the raised deadline's.
  for (const authMode of ["subscription", "api_key"] as const) {
    test(`${authMode}: a credential exchange the boundary's own deadline cancelled is the wall's, though the clock has not reached the deadline`, async () => {
      const wallMs = Date.now() + 3500;
      const claim = trialClaim(stamp(wallMs));
      const delivered = stamp(wallMs + 60_000, "789");
      const deadline = manualDeadline("finalize");
      const exchanging = latch();
      // As the client rejects an exchange whose signal aborted.
      const cancelledBy = (signal?: AbortSignal) => new Promise<never>((_resolve, reject) => {
        exchanging.open();
        signal?.addEventListener("abort", () => reject(new CodexRequestFailure("parent_abort")), { once: true });
      });
      const rig = codexRig({
        authMode,
        armDeadline: deadline.armDeadline,
        credentialClient: {
          refreshCodex: async (_runId: string, _request: unknown, _expected: unknown, signal?: AbortSignal) => cancelledBy(signal),
          releaseCodex: async (_runId: string, _request: unknown, _expected: unknown, signal?: AbortSignal) => cancelledBy(signal),
        } as never,
      });
      hooks.stateGate = async body => { if (body.status === "failed") hooks.events.push("report failed"); };
      const run = startRunner(codexExecutor(rig)).execute(claim);
      await Promise.race([exchanging.opened, run.then(() => { throw new Error("execute settled before the reconcile"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      // The claim is about the clock when the timer fired, not about how long the report path took after it.
      const firedAt = Date.now();
      deadline.fire();
      await run;
      assert.ok(firedAt < wallMs, "the wall's clock had not reached even the old deadline when the boundary's timer fired");
      const last = lastReport(claim.run_id);
      assert.equal(last?.status, "failed");
      assert.equal(last?.failure_reason, "wall_exceeded", "the refusal carries the cut of the timer that cancelled it");
      assert.equal(last?.eval_wall_stopped_at, delivered, "the cut is the raised deadline the timer was armed for");
      const acks = ackBodies(claim.run_id);
      assert.equal(acks.at(-1)?.armed_deadline_at, delivered, "armed: the cut's own deadline");
      assert.ok(acks.every(body => !("refused_deadline_at" in body)), `nothing was refused: ${JSON.stringify(acks)}`);
      const ack = hooks.events.findIndex(event => event.startsWith("ack armed=" + delivered));
      const report = hooks.events.indexOf("report failed");
      assert.ok(ack >= 0 && report > ack, `the delivery is acknowledged before the report; events: ${JSON.stringify(hooks.events)}`);
      assert.equal(hooks.uploads.length, 0);
      assert.equal(rig.boundaries.length, 1, "the second boundary never started");
    });
  }

  test("an unrelated quiescence failure after the boundary's own deadline fired keeps its reason, with no stop deadline", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const deadline = manualDeadline("finalize");
    const rig = codexRig({ armDeadline: deadline.armDeadline });
    let accepted: ReturnType<CodexRig["registry"]["reserveLaunch"]> | undefined;
    // An accepted child turn that never settles: the boundary's quiesce waits on it until the test ends the wait.
    const executor = codexExecutor(rig, async ctx => {
      writeWork(ctx);
      accepted = rig.registry.reserveLaunch("provider");
      return { branch: ctx.branch };
    });
    const run = startRunner(executor).execute(claim);
    try {
      await Promise.race([until(() => rig.registry.state() === "closing", "the first boundary to wait in its quiesce"),
        run.then(() => { throw new Error("execute settled before the quiesce wait"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => deadline.armed() >= 2, "the boundary to re-arm for the raised deadline");
      // The boundary's own timer fires: it records a cut at the raised bound and aborts the permit. Its clock has not passed it.
      deadline.fire();
      // Only now does the quiesce end, for a reason of its own: a fault that poisons the registry during the wait.
      rig.registry.poison({ category: "protocol", message: "an unrelated fault during the quiesce wait" });
    } finally {
      if (accepted?.kind === "reserved") rig.registry.cancelReservation(accepted.reservation);
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
    assert.equal(rig.boundaries.length, 1, "the second boundary never started");
  });
});
