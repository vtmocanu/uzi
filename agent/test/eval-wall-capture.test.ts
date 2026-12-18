// Issue #5142 (D10.6): the artifact capture of an eval trial follows an owner's extension of the wall in place. A stub
// executor, so no Codex boundary: the Git scope, the quiescence passes (the injected quiesceImpl and the attributed reap),
// the lead-config drain and the upload each run past the original deadline, the work done after it is uploaded, and the
// acknowledgement is recorded before the upload begins. Failures are classified by the cut they CARRY, never by whether
// a wall timer happened to fire first. The Codex stages are in eval-wall-capture-codex.test.ts.
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, test } from "node:test";
import { LeadConfigReporter } from "../src/lead-config-report.js";
import { quiesceRunAttempt, type QuiesceRunOutcome, type QuiesceRunRequest } from "../src/run-quiescence.js";
import {
  ackBodies, assertAckedBeforeUpload, assertCompleted, holdCapture, hooks, installCaptureHarness, lastReport, latch, startRunner,
  stamp, trialClaim, until, uploadedPatch, writeWork,
} from "./eval-wall-capture-fixture.js";
import { api, git } from "./runner-harness.js";

installCaptureHarness();

const DOCKER: QuiesceRunOutcome["docker"] = { state: "not_wired", removed: [], detail: "" };
const cutVerdict = (): QuiesceRunOutcome => ({
  process: { state: "unverified", processes: [], killed: [], detail: "gate checkpoint deadline exhausted", deadlineCut: true }, docker: DOCKER,
});

const stub = (extra: Record<string, unknown> = {}) => ({
  async run(ctx: Parameters<typeof writeWork>[0]) { writeWork(ctx); return { branch: ctx.branch }; },
  ...extra,
});

describe("the capture follows an extended wall past the original deadline", () => {
  test("Git work held across the old deadline: work done after it is captured and uploaded, acknowledged first, once", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const entered = latch();
    const release = latch();
    let worktree = "";
    holdCapture(t, entered, release.opened, () => fs.writeFileSync(path.join(worktree, "late-work.txt"), "written after the old wall\n"));
    const run = startRunner({ async run(ctx) { worktree = ctx.worktreePath; writeWork(ctx); return { branch: ctx.branch }; } }).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
      assert.ok(ackBodies(claim.run_id).every(body => body.armed_deadline_at === stamp(wallMs)),
        "held: while the capture runs only the deadline it already honours is claimed as armed");
      assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "pending" }]);
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
    assert.match(uploadedPatch(), /late-work\.txt/, "the work written after the old deadline is in the uploaded artifact");
    assert.match(uploadedPatch(), /eval\.txt/);
  });

  test("a quiescence pass held across the old deadline is run again under the raised one", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const held = latch();
    const release = latch();
    const passes: Array<{ site: string; deadlineAt: number | undefined }> = [];
    const run = startRunner(stub(), {
      quiesceRun: async (req: QuiesceRunRequest) => {
        if (!req.site?.startsWith("eval_artifact")) return quiesceRunAttempt(req);
        passes.push({ site: req.site, deadlineAt: req.deadlineAt });
        if (passes.length > 1) return quiesceRunAttempt(req);
        held.open();
        await release.opened;
        return cutVerdict();
      },
    }).execute(claim);
    try {
      await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the quiescence pass"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
    assert.deepEqual(passes.map(pass => pass.deadlineAt), [wallMs, wallMs + 60_000, wallMs + 60_000],
      "the held pass ran under the old deadline; the re-run and the process-only pass after it under the raised one");
    assert.deepEqual(passes.map(pass => pass.site), ["eval_artifact", "eval_artifact", "eval_artifact:after_runner_git"]);
  });

  test("the attributed reap held across the old deadline is run again under the raised one", { skip: process.platform !== "linux" }, async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const held = latch();
    const release = latch();
    const reaps: Array<number | undefined> = [];
    const run = startRunner(stub({
      async reapAttributedProcesses(options?: { deadlineAt?: number }) {
        // Only the eval capture's reap is bounded by a deadline.
        if (options?.deadlineAt === undefined) return { killed: [], left: [], complete: true };
        reaps.push(options.deadlineAt);
        if (reaps.length > 1) return { killed: [], left: [], complete: true };
        held.open();
        await release.opened;
        return { killed: [], left: [], complete: false };
      },
    })).execute(claim);
    try {
      await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the attributed reap"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
    assert.deepEqual(reaps, [wallMs, wallMs + 60_000]);
  });

  test("the lead-config drain held across the old deadline does not end the capture", async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const held = latch();
    const release = latch();
    const awaitPending = LeadConfigReporter.prototype.awaitPending;
    t.mock.method(LeadConfigReporter.prototype, "awaitPending", async function (this: LeadConfigReporter, signal: AbortSignal) {
      held.open();
      await release.opened;
      return awaitPending.call(this, signal);
    });
    const run = startRunner(stub()).execute(claim);
    try {
      await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the lead-config drain"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assertAckedBeforeUpload(claim.run_id, stamp(wallMs), delivered);
  });

  test("an upload held across the old deadline completes on the raised one, and the delivery is acknowledged while it is held", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const held = latch();
    const release = latch();
    hooks.artifactGate = async signal => {
      held.open();
      await Promise.race([release.opened, new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }))]);
      signal.throwIfAborted();
    };
    const run = startRunner(stub()).execute(claim);
    try {
      await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the upload"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      // After the upload began the only work left is the upload: the delivery is armed and acknowledged at once.
      await until(() => api.evalWallRows(claim.run_id).every(row => row.state === "applied"), "the delivery to be acknowledged");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assertCompleted(claim.run_id);
    assert.deepEqual(ackBodies(claim.run_id).map(body => body.armed_deadline_at), [delivered]);
  });
});

describe("a failure is the wall's own only when it carries the cut", () => {
  test("a capture that fails for its own reason keeps that reason when the wall was never extended", async t => {
    const wallMs = Date.now() + 8000;
    const claim = trialClaim(stamp(wallMs));
    t.mock.method(git, "captureEvalArtifact", async () => { throw new Error("capture exploded"); });
    await startRunner(stub()).execute(claim);
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
  });

  test("the same failure keeps its reason when a later deadline was delivered and is armed", async t => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 60_000, "789");
    const entered = latch();
    const release = latch();
    holdCapture(t, entered, release.opened, () => { throw new Error("capture exploded"); });
    const run = startRunner(stub()).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "artifact_capture", "the failure carries no cut, so the delivery changes nothing about its reason");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.equal(hooks.uploads.length, 0);
  });

  test("a cut of the Git scope after an extension is the wall's: wall_exceeded, naming the deadline it stopped at, acknowledged as armed", async t => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 500, "789");
    const entered = latch();
    const release = latch();
    holdCapture(t, entered, release.opened);
    const run = startRunner(stub()).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the capture"); })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => Date.now() > wallMs + 500 + 150, "the raised deadline to pass");
    } finally {
      release.open();
    }
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, delivered, "the raised deadline's own string");
    assert.equal(hooks.uploads.length, 0);
    const acks = ackBodies(claim.run_id);
    assert.equal(acks.at(-1)?.armed_deadline_at, delivered, "the cut is at the raised deadline, so that is the armed one");
    assert.ok(acks.every(body => !("refused_deadline_at" in body)), "nothing is refused: the raised deadline was honoured up to its cut");
    assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "applied" }]);
  });

  test("an upload cut by the raised deadline is the wall's: wall_exceeded at that deadline", async () => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs));
    const delivered = stamp(wallMs + 500, "789");
    const held = latch();
    hooks.artifactGate = async signal => {
      held.open();
      await new Promise<void>(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
      signal.throwIfAborted();
    };
    const run = startRunner(stub()).execute(claim);
    await Promise.race([held.opened, run.then(() => { throw new Error("execute settled before the upload"); })]);
    api.deliverEvalWall(claim.run_id, delivered);
    await run;
    const last = lastReport(claim.run_id);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, delivered);
    assert.equal(ackBodies(claim.run_id).at(-1)?.armed_deadline_at, delivered);
  });
});
