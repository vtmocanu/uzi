// Issue #5142: an eval trial flight whose wall the api moves while the trial runs. Each phase that holds the trial
// across its original deadline is proven with the extension delivered mid-phase; the claim marker, the stop latch and
// the feature gate are proven against the real api routes' model (FakeApi.openEvalWall / deliverEvalWall).
//
// The poll interval is the test-only RunnerOptions.evalWallPollMs, so nothing here waits on the 3 s production cadence.
// Real time is spent only waiting for an original wall (1 to 3.5 s) to pass; the margins keep a slow clone from
// expiring it before the phase under test is reached.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { beforeEach, describe, test, type TestContext } from "node:test";
import { EVAL_WALL_EXTEND_FEATURE } from "../src/eval-wall.js";
import { gitEnv } from "../src/git.js";
import { LimitReachedError } from "../src/limit.js";
import type { RunContext } from "../src/executor.js";
import type { ClaimResponse } from "../src/protocol.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness, isAlive, runner } from "./runner-harness.js";

const NONCE = "w".repeat(43);
const POLL_MS = 15;

let features: string[] = [];
let stateGate: ((body: { status?: string }) => Promise<void>) | undefined;
let messagesGate: (() => Promise<void>) | undefined;
let artifactGate: (() => Promise<void>) | undefined;
let uploads = 0;

installHarness({
  fetch: async (url, init) => {
    const target = new URL(String(url));
    if (target.pathname.endsWith("/eval-artifact")) {
      uploads++;
      await artifactGate?.();
      return new Response(null, { status: 204 });
    }
    if (stateGate && target.pathname.endsWith("/state")) await stateGate(JSON.parse(String(init?.body)) as { status?: string });
    if (messagesGate && target.pathname.endsWith("/messages")) await messagesGate();
    const reply = await fetch(url, init);
    if (target.pathname.endsWith("/messages") && reply.status === 200) {
      await reply.body?.cancel();
      return new Response(null, { status: 204 });
    }
    return reply;
  },
});

beforeEach(async () => {
  features = [EVAL_WALL_EXTEND_FEATURE, "claim_generation_fence"];
  stateGate = messagesGate = artifactGate = undefined;
  uploads = 0;
  await registerClient();
});

async function registerClient(): Promise<void> {
  api.setRegisterProtocolFeatures(features);
  api.registerNonce = NONCE;
  await client.register("worker", "base", 1);
}

/** An RFC3339Nano instant `offsetMs` from now with sub-millisecond digits Date.parse drops. */
const stamp = (ms: number, subMs = "456") => new Date(ms).toISOString().replace("Z", `${subMs}Z`);
const wait = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms));
const head = () => execFileSync("git", ["-C", fx.originPath, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();

async function until(condition: () => boolean, what: string, ms = 15_000): Promise<void> {
  for (const deadline = Date.now() + ms; !condition(); await wait(5)) {
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
  }
}

/** Resolves a promise by hand. */
function latch() {
  let open!: () => void;
  const opened = new Promise<void>(resolve => { open = resolve; });
  return { opened, open };
}

/** An eval trial claim whose wall is `wallText`; `extendable` is the api's `wall_extendable` marker. */
function trialClaim(wallText: string, extendable: boolean): ClaimResponse {
  const claim = gitlabClaim(1, {
    kind: "eval_trial",
    issue_iid: null,
    claim_generation: 1,
    auto_approve: true,
    plan_approved: true,
    eval_trial: { base_sha: head(), wall_deadline_at: wallText, ...(extendable ? { wall_extendable: true } : {}) },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
  });
  api.openEvalWall(claim.run_id, wallText, 1);
  return claim;
}

const startRunner = (executor: Parameters<typeof runner>[0]) =>
  runner(executor, fakeGitlab().gitlab, undefined, { evalWallPollMs: POLL_MS });

const rowsApplied = (runId: string, count: number) => () => {
  const rows = api.evalWallRows(runId);
  return rows.length === count && rows.every(row => row.state === "applied");
};
const states = (runId: string) => api.states.filter(state => state.runId === runId).map(state => state.body);
const evalWallBodies = (runId: string, method: "GET" | "POST") =>
  api.evalWallRequests.filter(request => request.runId === runId && request.method === method);

/** The run reached the end of an ordinary trial: one artifact upload and no failed report. */
function assertCompleted(runId: string): void {
  assert.equal(uploads, 1, `uploads; reports: ${JSON.stringify(states(runId).map(body => [body.status, body.failure_reason]))}`);
  assert.deepEqual(states(runId).filter(body => body.status === "failed"), []);
}

const writeWork = (ctx: RunContext) => fs.writeFileSync(path.join(ctx.worktreePath, "eval.txt"), "trial work\n");

describe("an extended eval wall keeps the trial alive across its original deadline", () => {
  test("prologue: the first running report is held across the old deadline", async () => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs), true);
    const reached = latch();
    const release = latch();
    let held = false;
    stateGate = async body => {
      if (held || body.status !== "running") return;
      held = true;
      reached.open();
      await release.opened;
    };
    let executed = 0;
    const run = startRunner({ async run(ctx) { executed++; writeWork(ctx); return { branch: ctx.branch }; } }).execute(claim);
    try {
      await Promise.race([reached.opened, run.then(() => { throw new Error("execute settled before the running report"); })]);
      const extended = stamp(wallMs + 60_000, "789");
      api.deliverEvalWall(claim.run_id, extended);
      await until(rowsApplied(claim.run_id, 1), "the extension to be acknowledged");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
    }
    await run;
    assert.equal(executed, 1);
    assertCompleted(claim.run_id);
    const ack = evalWallBodies(claim.run_id, "POST")[0]?.body;
    assert.equal(ack?.armed_deadline_at, stamp(wallMs + 60_000, "789"), "the api's own string, sub-millisecond digits included");
    assert.ok(!("refused_deadline_at" in ack!));
  });

  test("clone: a bare-lock wait lasts past the old deadline", async t => {
    const wallMs = Date.now() + 2500;
    const claim = trialClaim(stamp(wallMs), true);
    const bare = git.barePathFor(fx.originPath);
    const release = latch();
    const held = latch();
    const holder = git.withBareLock(bare, async () => { held.open(); await release.opened; });
    await held.opened;
    const queued = latch();
    const withLock = (git as unknown as { withLock: (...args: unknown[]) => Promise<unknown> }).withLock;
    t.mock.method(git, "withLock" as never, function (this: unknown, ...args: unknown[]) {
      const result = withLock.apply(this, args);
      if (args[0] === bare) queued.open();
      return result;
    } as never);
    let executed = 0;
    const run = startRunner({ async run(ctx) { executed++; writeWork(ctx); return { branch: ctx.branch }; } }).execute(claim);
    try {
      await Promise.race([queued.opened, run.then(() => { throw new Error("execute settled before the lock waiter queued"); })]);
      api.deliverEvalWall(claim.run_id, stamp(wallMs + 60_000, "789"));
      await until(rowsApplied(claim.run_id, 1), "the extension to be acknowledged");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      release.open();
      await holder;
    }
    await run;
    assert.equal(executed, 1);
    assertCompleted(claim.run_id);
  });

  /** A Git shim that holds the base preflight's listing until the test opens the gate; every other Git call passes through. */
  const gatePreflightListing = (t: TestContext, base: string) => {
    const dir = fs.mkdtempSync(path.join(fx.dataDir, "preflight-gate-"));
    const gate = path.join(dir, "gate");
    const pidFile = path.join(dir, "pid");
    const realGit = execFileSync("sh", ["-c", "command -v git"]).toString().trim();
    fs.writeFileSync(path.join(dir, "git"), [
      "#!/bin/sh",
      'case "$*" in',
      `  *"ls-tree -r -t -z ${base}"*)`,
      `    echo $$ > '${pidFile}.tmp' && mv '${pidFile}.tmp' '${pidFile}'`,
      `    while [ ! -e '${gate}' ]; do sleep 0.05; done ;;`,
      "esac",
      `exec '${realGit}' "$@"`, "",
    ].join("\n"), { mode: 0o755 });
    const previous = process.env.UZI_RUNNER_PATH;
    process.env.UZI_RUNNER_PATH = `${dir}:${process.env.PATH}`;
    const open = () => fs.writeFileSync(gate, "");
    t.after(() => {
      try { open(); } catch { /* the harness already removed the fixture directory */ }
      if (previous === undefined) delete process.env.UZI_RUNNER_PATH;
      else process.env.UZI_RUNNER_PATH = previous;
    });
    return {
      open,
      pid: () => fs.existsSync(pidFile) ? Number(fs.readFileSync(pidFile, "utf8").trim()) : undefined,
    };
  };

  test("base preflight: its real git child outlives the old deadline and the trial then completes", { skip: process.env.UZI_UID_SPLIT === "1" }, async t => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs), true);
    const shim = gatePreflightListing(t, head());
    let executed = 0;
    const run = startRunner({ async run(ctx) { executed++; writeWork(ctx); return { branch: ctx.branch }; } }).execute(claim);
    let childAlive: boolean | undefined;
    try {
      await Promise.race([until(() => shim.pid() !== undefined, "the preflight listing to be held"),
        run.then(() => { throw new Error("execute settled before the preflight listing was held"); })]);
      api.deliverEvalWall(claim.run_id, stamp(wallMs + 60_000, "789"));
      await until(rowsApplied(claim.run_id, 1), "the extension to be acknowledged");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
      childAlive = isAlive(shim.pid()!);
    } finally {
      shim.open();
    }
    await run;
    assert.equal(childAlive, true, "the preflight's git child was still running after the old deadline");
    assert.equal(executed, 1);
    assertCompleted(claim.run_id);
  });

  test("executor turn: the provider turn is not stopped at the old deadline", async () => {
    const wallMs = Date.now() + 3000;
    const claim = trialClaim(stamp(wallMs), true);
    const entered = latch();
    const finish = latch();
    let abortedAtOldDeadline: boolean | undefined;
    const run = startRunner({
      async run(ctx) {
        writeWork(ctx);
        entered.open();
        await finish.opened;
        abortedAtOldDeadline = ctx.signal!.aborted;
        return { branch: ctx.branch };
      },
    }).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the executor turn"); })]);
      api.deliverEvalWall(claim.run_id, stamp(wallMs + 60_000, "789"));
      await until(rowsApplied(claim.run_id, 1), "the extension to be acknowledged");
      await until(() => Date.now() > wallMs + 150, "the old deadline to pass");
    } finally {
      finish.open();
    }
    await run;
    assert.equal(abortedAtOldDeadline, false);
    assertCompleted(claim.run_id);
  });

  test("limit wait: a retry that lands after the old deadline is taken, not stopped at it", async () => {
    const wallMs = Date.now() + 3500;
    const claim = trialClaim(stamp(wallMs), true);
    const entered = latch();
    let waited = false;
    const run = startRunner({
      async run(ctx) {
        writeWork(ctx);
        assert.ok(Date.now() < wallMs, "the executor started before the original wall");
        entered.open();
        // The retry is due after the old wall; without an extension the wait ends at the wall with wall_exceeded.
        await ctx.waitForEvalLimit!(new LimitReachedError({ resetsAtMs: wallMs + 600, rateLimitType: "five_hour" }));
        waited = true;
        return { branch: ctx.branch };
      },
    }).execute(claim);
    try {
      await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the limit wait"); })]);
      api.deliverEvalWall(claim.run_id, stamp(wallMs + 60_000, "789"));
      await until(rowsApplied(claim.run_id, 1), "the extension to be acknowledged");
    } finally {
      // Nothing to release: the wait ends by itself at the retry.
    }
    await run;
    assert.equal(waited, true);
    assert.ok(Date.now() > wallMs, "the run outlived the original wall");
    assertCompleted(claim.run_id);
  });
});

describe("a wall that is not extended, or cannot be", () => {
  /** An executor that holds until the run's cancel signal stops it, then fails with that signal's reason. */
  const holdUntilStopped = (entered: ReturnType<typeof latch>) => ({
    async run(ctx: RunContext): Promise<never> {
      entered.open();
      await new Promise<void>(resolve => ctx.signal!.addEventListener("abort", () => resolve(), { once: true }));
      throw ctx.signal!.reason;
    },
  });

  test("a claim without the wall_extendable marker refuses the delivery and stops at its own deadline", async () => {
    const wallMs = Date.now() + 2200;
    const claimText = stamp(wallMs);
    const claim = trialClaim(claimText, false);
    const entered = latch();
    const run = startRunner(holdUntilStopped(entered)).execute(claim);
    await Promise.race([entered.opened, run.then(() => { throw new Error("execute settled before the executor turn"); })]);
    const delivered = stamp(wallMs + 60_000, "789");
    api.deliverEvalWall(claim.run_id, delivered);
    await run;
    assert.ok(Date.now() >= wallMs, "the trial ran to its original deadline");
    assert.deepEqual(api.evalWallRows(claim.run_id), [{ target: delivered, state: "failed" }]);
    assert.deepEqual(evalWallBodies(claim.run_id, "POST").map(request => request.body), [{
      claim_generation: 1, register_nonce: NONCE, armed_deadline_at: claimText, refused_deadline_at: delivered,
    }]);
    const last = states(claim.run_id).at(-1);
    assert.equal(last?.status, "failed");
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, claimText, "the stop names the claim's own string byte for byte");
    assert.equal(uploads, 0);
  });

  test("an extendable trial that is never extended reports the exact deadline it stopped at", async () => {
    const wallMs = Date.now() + 1000;
    const claimText = stamp(wallMs);
    const claim = trialClaim(claimText, true);
    const entered = latch();
    await startRunner(holdUntilStopped(entered)).execute(claim);
    const last = states(claim.run_id).at(-1);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, claimText);
    assert.match(String(last?.eval_wall_stopped_at), /\.\d{3}456Z$/);
    assert.deepEqual(evalWallBodies(claim.run_id, "POST"), []);
  });

  test("a delivery that arrives after a synchronous deadline check threw is refused, and the stop keeps the old string", async () => {
    const wallMs = Date.now() - 300;
    const claimText = stamp(wallMs);
    const claim = trialClaim(claimText, true);
    const delivered = stamp(Date.now() + 60_000, "789");
    api.deliverEvalWall(claim.run_id, delivered);
    const failedReport = latch();
    const release = latch();
    stateGate = async body => {
      if (body.status !== "failed") return;
      failedReport.open();
      await release.opened;
    };
    let executed = 0;
    const run = startRunner({ async run(ctx) { executed++; return { branch: ctx.branch }; } }).execute(claim);
    try {
      await Promise.race([failedReport.opened, run.then(() => { throw new Error("execute settled before the failed report") })]);
      await until(() => api.evalWallRows(claim.run_id).every(row => row.state === "failed"), "the delivery to be refused");
    } finally {
      release.open();
    }
    await run;
    assert.equal(executed, 0);
    assert.deepEqual(evalWallBodies(claim.run_id, "POST").map(request => request.body), [{
      claim_generation: 1, register_nonce: NONCE, armed_deadline_at: claimText, refused_deadline_at: delivered,
    }]);
    const last = states(claim.run_id).at(-1);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, claimText);
  });

  test("a delivery that arrives while the failed run drains its batcher is refused, and the stop keeps the old string", async () => {
    const wallMs = Date.now() + 8000;
    const claimText = stamp(wallMs);
    const claim = trialClaim(claimText, true);
    const drain = latch();
    const release = latch();
    const run = startRunner({
      async run(ctx) {
        // Armed here, so the first message flush held is the one the failure's own drain starts.
        messagesGate = async () => {
          drain.open();
          await release.opened;
        };
        ctx.emit({ kind: "status", agent: "worker", payload: { text: "stopping at the wall" } });
        // Stops the trial as the wall without the wall's timer having fired.
        await ctx.parkForWall!({ completedCount: 0 });
        return { branch: ctx.branch };
      },
    }).execute(claim);
    const delivered = stamp(wallMs + 60_000, "789");
    try {
      await Promise.race([drain.opened, run.then(() => { throw new Error("execute settled before the batcher drained") })]);
      assert.ok(Date.now() < wallMs, "the stop is not the timer's");
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => api.evalWallRows(claim.run_id).every(row => row.state === "failed"), "the delivery to be refused");
    } finally {
      release.open();
    }
    await run;
    assert.deepEqual(evalWallBodies(claim.run_id, "POST").map(request => request.body), [{
      claim_generation: 1, register_nonce: NONCE, armed_deadline_at: claimText, refused_deadline_at: delivered,
    }]);
    const last = states(claim.run_id).at(-1);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.equal(last?.eval_wall_stopped_at, claimText, "the delivery during the drain did not move the stop");
  });

  test("a delivery during artifact capture is refused until the capture honours live bounds", async () => {
    const wallMs = Date.now() + 8000;
    const claimText = stamp(wallMs);
    const claim = trialClaim(claimText, true);
    const upload = latch();
    const release = latch();
    artifactGate = async () => {
      upload.open();
      await release.opened;
    };
    const run = startRunner({ async run(ctx) { writeWork(ctx); return { branch: ctx.branch }; } }).execute(claim);
    const delivered = stamp(wallMs + 60_000, "789");
    try {
      await Promise.race([upload.opened, run.then(() => { throw new Error("execute settled before the artifact upload") })]);
      api.deliverEvalWall(claim.run_id, delivered);
      await until(() => api.evalWallRows(claim.run_id).every(row => row.state === "failed"), "the delivery to be refused");
    } finally {
      release.open();
    }
    await run;
    assert.deepEqual(evalWallBodies(claim.run_id, "POST").map(request => request.body), [{
      claim_generation: 1, register_nonce: NONCE, armed_deadline_at: claimText, refused_deadline_at: delivered,
    }]);
    assertCompleted(claim.run_id);
  });
});

describe("feature gating", () => {
  test("without eval_wall_extend_v1 nothing is polled and the report carries no stop deadline", async () => {
    features = ["claim_generation_fence"];
    await registerClient();
    assert.equal(client.hasFeature(EVAL_WALL_EXTEND_FEATURE), false);
    const wallMs = Date.now() + 1000;
    const claim = trialClaim(stamp(wallMs), true);
    api.deliverEvalWall(claim.run_id, stamp(wallMs + 60_000, "789"));
    const entered = latch();
    await startRunner({
      async run(ctx) {
        entered.open();
        await new Promise<void>(resolve => ctx.signal!.addEventListener("abort", () => resolve(), { once: true }));
        throw ctx.signal!.reason;
      },
    }).execute(claim);
    assert.deepEqual(api.evalWallRequests.filter(request => request.runId === claim.run_id), []);
    const last = states(claim.run_id).at(-1);
    assert.equal(last?.failure_reason, "wall_exceeded");
    assert.ok(!("eval_wall_stopped_at" in last!));
    assert.deepEqual(api.evalWallRows(claim.run_id).map(row => row.state), ["pending"]);
  });

  test("a poll that the api refuses as stale changes nothing and the trial runs to its own deadline", async () => {
    const wallMs = Date.now() + 1000;
    const claim = trialClaim(stamp(wallMs), true);
    api.openEvalWall(claim.run_id, stamp(wallMs), 2);
    const entered = latch();
    await startRunner({
      async run(ctx) {
        entered.open();
        await new Promise<void>(resolve => ctx.signal!.addEventListener("abort", () => resolve(), { once: true }));
        throw ctx.signal!.reason;
      },
    }).execute(claim);
    assert.ok(evalWallBodies(claim.run_id, "GET").length > 0, "the poller asked");
    assert.deepEqual(evalWallBodies(claim.run_id, "POST"), []);
    assert.equal(states(claim.run_id).at(-1)?.failure_reason, "wall_exceeded");
  });
});
