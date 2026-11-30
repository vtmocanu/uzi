import { execFileSync } from "node:child_process";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, it } from "node:test";
import assert from "node:assert/strict";
import { StubExecutor } from "../src/executor.js";
import { Outbox } from "../src/outbox.js";
import { RunRunner } from "../src/runner.js";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import { CodexBoundaryError } from "../src/codex/safety.js";
import { RequestError } from "../src/client.js";
import { ResidueQuarantinedError } from "../src/residue-quarantine.js";
import type { StateRequest } from "../src/protocol.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness } from "./runner-harness.js";
import { backendServer } from "./git-http-backend-server.js";
import { codexRig, FakeCodexExecutor, manualDeadline } from "./runner-codex-sinks-fixture.js";
import { nullLogger } from "./helpers.js";

// Issue #4838: the publication forge-auth owner hold under a Codex run. The hold goes through the Codex capture
// region (never around it), a capture failure inside that region retains instead of failing the run, and the
// Codex deferral rewrite keeps its existing authority.

installHarness();

const REPO_ID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const GEN = 4;
const HOLD = "publication_forge_auth_rejected";
const FEATURES = ["publication_resume_v1", "recovery_park_cause", "claim_generation_fence", "publication_hold_forge_auth_v1"];
const CODEX = { auth_mode: "api_key", access_token: "fixture-access", capability: "fixture-cap" };

const roots: string[] = [];
afterEach(async () => {
  for (const r of roots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkOutbox(): Promise<Outbox> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-forge-auth-codex-"));
  roots.push(dir);
  const outbox = new Outbox({
    root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
  });
  await outbox.init();
  return outbox;
}

const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" };
const gitIn = (dir: string, args: string[]) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8", env: ENV }).trim();
const states = (runId: string) => api.states.filter(s => s.runId === runId).map(s => s.body);
const parks = (runId: string) => states(runId).filter(b => b.status === "recovery_wait");
const failed = (runId: string) => states(runId).filter(b => b.status === "failed");
const announced = (runId: string): boolean => JSON.stringify(api.messages(runId)).includes("rejected this run's credentials");

const receiptWire = (body: StateRequest, run: Record<string, unknown>) =>
  body.publication_hold_reason === HOLD
    ? { status: 200, body: { run: { ...run, status: "recovery_wait" }, publication_hold_receipt: { reason: HOLD, claim_generation: GEN } } }
    : undefined;

type Proto = Record<string, (...a: unknown[]) => Promise<unknown>>;
let nextIid = 5600;

/** One Codex run whose publication push is refused by a real 401 challenge; `arrange` can wrap the runner. */
async function codexAuthRun(arrange: (r: RunRunner, claim: { run_id: string }) => void = () => {},
  armDeadline?: ReturnType<typeof manualDeadline>["armDeadline"]) {
  client.protocolFeatures = FEATURES;
  api.publicationIntentWire = (req) => ({ status: 200, body: {
    enrollment_seq: (req.body.enrollment_seq as number | undefined) ?? 1,
    candidate_seq: (req.body.candidate_seq as number | undefined) ?? 1, state: "active" } });
  api.stateAckWire = receiptWire;
  const iid = nextIid++;
  const server = await backendServer(path.dirname(fx.originPath));
  try {
    const url = `${server.origin}/${path.basename(fx.originPath)}`;
    const claim = gitlabClaim(iid, {
      claim_generation: GEN, repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath, default_branch: "main" },
      secrets: { forge_pat: "fixture-forge-pat-000000", codex: CODEX },
    });
    const realPush = git.pushBranch.bind(git);
    const seen = { bare: "" };
    git.pushBranch = async (bare, branch, pat, _repoUrl, ...rest) => {
      seen.bare = bare;
      gitIn(bare, ["config", "remote.origin.url", url]);
      return realPush(bare, branch, pat, url, ...rest);
    };
    const rig = codexRig({ authMode: "api_key", ...(armDeadline ? { armDeadline } : {}) });
    const executor = Object.assign(
      new FakeCodexExecutor(rig.safety, ctx => new StubExecutor(nullLogger()).run(ctx), rig.settle, rig.capture),
      { sandboxesCommands: true });
    const outbox = await mkOutbox();
    const registry = new ActiveRunRegistry();
    const r = new RunRunner(client, git, () => ({ executor }), nullLogger(), 20, undefined, {
      pollMs: 5, planApprovalTimeoutMs: 0, prDescriptionHeadLagMs: 0, recoveryRetryMs: 5,
      checkpointTestHooks: { retryBackoffMs: [0, 0] }, gitlab: fakeGitlab().gitlab, outbox, activeRuns: registry,
    });
    const seams = r as unknown as { forgeRetrySleep: (ms: number) => Promise<void>; publicationRetry: unknown };
    seams.forgeRetrySleep = async () => {};
    seams.publicationRetry = { retryDelaysMs: [0, 0, 0], sleep: async () => {} };
    arrange(r, claim);
    await r.execute(claim);
    return { claim, outbox, registry, rig, bare: seen.bare, server };
  } finally {
    await server.close();
  }
}

it("a Codex run refused for authentication at finalize goes through the Codex capture gate and ends in the auth hold", async () => {
  let region = 0;
  const h = await codexAuthRun(r => {
    const original = (r as unknown as Proto).runCaptureRegion!.bind(r);
    (r as unknown as Proto).runCaptureRegion = async (...a) => { region++; return original(...a); };
  });
  assert.equal(region, 1, "the hold entered the Codex capture region exactly once");
  const park = parks(h.claim.run_id);
  assert.equal(park.length, 1, "one park, sent once");
  assert.deepEqual([park[0]!.status, park[0]!.recovery_cause, park[0]!.recovery_phase, park[0]!.publication_hold_reason, park[0]!.claim_generation],
    ["recovery_wait", "forge_unreachable", "publication", HOLD, GEN]);
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.ok(announced(h.claim.run_id));
  assert.ok(h.server.arrivals.some(a => a.includes("git-receive-pack")), "the real receive-pack challenge arrived");
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok", "the intent stays active");
  assert.equal(h.registry.has(h.claim.run_id), false, "the flight ended");
  const config = gitIn(h.bare, ["config", "--list"]);
  assert.doesNotMatch(config, /uzi-stopped/);
  assert.match(config, /uzi-recovery\./, "the retained clone is still journaled");
});

it("a capture failure inside the Codex continuation region retains the work: no failed report, no park", async () => {
  let failedCapture = 0;
  const h = await codexAuthRun(r => {
    (r as unknown as Proto).captureRecoveryRestorePoint = async () => {
      failedCapture++;
      return { verified: false, published: false, residueBlocked: true, residueDetail: "synthetic blocked proof" };
    };
  });
  assert.ok(failedCapture >= 1, "the capture was attempted and failed");
  assert.equal(failed(h.claim.run_id).length, 0, "the region never reports `failed` for the hold");
  assert.equal(parks(h.claim.run_id).length, 0, "no park without a verified capture");
  assert.equal(announced(h.claim.run_id), false);
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok", "the intent is kept");
  const config = gitIn(h.bare, ["config", "--list"]);
  assert.match(config, /uzi-recovery\./, "the clone custody is kept");
  assert.doesNotMatch(config, /uzi-stopped/);
});

it("a Codex deferral raised during the hold's capture keeps the existing deferral rewrite: the typed deferral park, never failed and never the hold", async () => {
  const h = await codexAuthRun(r => {
    client.protocolFeatures = [...FEATURES, "recovery_cause_vault_locked"];
    const original = (r as unknown as Proto).captureRecoveryRestorePoint!.bind(r);
    let thrown = false;
    (r as unknown as Proto).captureRecoveryRestorePoint = async (...a) => {
      if (!thrown) { thrown = true; throw new CodexBoundaryError("reconcile", [], undefined, "vault_locked"); }
      return original(...a);
    };
  });
  assert.equal(failed(h.claim.run_id).length, 0, "a deferral never fails the run");
  assert.equal(announced(h.claim.run_id), false, "the hold announcement is not issued for a deferred capture");
  const park = parks(h.claim.run_id);
  assert.equal(park.length, 1, "the deferral parks once");
  assert.equal(park[0]!.recovery_cause, "vault_locked");
  assert.equal(park[0]!.publication_hold_reason, undefined, "the deferral rewrite replaced the hold cause");
  assert.notEqual(park[0]!.recovery_phase, "publication", "the park is the deferral's, not the publication hold's");
});

it("keeps the auth hold source if the Codex credential-free fallback fails", async () => {
  let captures = 0;
  const h = await codexAuthRun(r => {
    (r as unknown as Proto).captureRecoveryRestorePoint = async () => {
      if (++captures === 1) throw new CodexBoundaryError("reconcile", [], undefined, "vault_locked");
      throw new ResidueQuarantinedError("git", "fallback test quarantine");
    };
  });
  assert.equal(captures, 2, "the credential-free fallback was reached");
  assert.equal(failed(h.claim.run_id).length, 0, "the fallback cannot fail an enrolled auth rejection");
  assert.equal(parks(h.claim.run_id).length, 0);
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok");
  assert.match(gitIn(h.bare, ["config", "--list"]), /uzi-recovery\./);
});

/**
 * A 200 park ack with no receipt, after which the capture scope's boundary deadline fires before the send's
 * continuation consumes it. Event-driven: the shutdown boundary's deadline is gated by `manualDeadline` and fired from
 * inside the `reportState` wrapper right after the real ack returns, so no host load can expire the scope before the
 * park is sent and no sleep is involved.
 */
async function expiredAfterAck(ownership: Record<string, unknown>, opts: {
  withReceipt?: boolean; ownershipStatus?: number;
} = {}) {
  const reasons: string[] = [];
  const retired: string[] = [];
  const batchers: Array<{ closed: boolean }> = [];
  let readsAfterPark = 0;
  let reconciliations = 0;
  const deadline = manualDeadline("shutdown");
  const realReport = client.reportState;
  try {
    const h = await codexAuthRun((r, claim) => {
      api.stateAckWire = (body, run) => body.publication_hold_reason === HOLD
        ? { status: 200, body: { run: { ...run, status: "recovery_wait" },
          ...(opts.withReceipt ? { publication_hold_receipt: { reason: HOLD, claim_generation: GEN } } : {}) } } : undefined;
      api.ownershipWire.set(claim.run_id, res => {
        const parked = api.states.some(st => st.runId === claim.run_id && st.body.publication_hold_reason === HOLD);
        if (parked) readsAfterPark++;
        res.writeHead(parked ? opts.ownershipStatus ?? 200 : 200, { "content-type": "application/json" });
        res.end(JSON.stringify(parked ? ownership : { status: "running", claim_generation: GEN, claim_released: false }));
      });
      const reconcile = (r as unknown as Proto).reconcilePublicationAuthHold!.bind(r);
      (r as unknown as Proto).reconcilePublicationAuthHold = async (...a) => {
        reconciliations++;
        return reconcile(...a);
      };
      const real = client.reportState.bind(client);
      client.reportState = (async (...a: Parameters<typeof client.reportState>) => {
        const ack = await real(...a);
        if ((a[1] as StateRequest).publication_hold_reason === HOLD) deadline.fire();
        return ack;
      }) as typeof client.reportState;
      const retire = (r as unknown as Proto).retireFinalizeRecord!.bind(r);
      (r as unknown as Proto).retireFinalizeRecord = async (...a) => { retired.push(String(a[1])); return retire(...a); };
      const handle = (r as unknown as Proto).handleRecoveryExhausted!.bind(r);
      (r as unknown as Proto).handleRecoveryExhausted = async (...a) => { batchers.push(a[4] as { closed: boolean }); return handle(...a); };
      const original = (r as unknown as Proto).retainForPublicationReconciliation as unknown as (f: unknown, why: string) => void;
      (r as unknown as { retainForPublicationReconciliation: (f: unknown, why: string) => void }).retainForPublicationReconciliation =
        function (this: unknown, f, why) { reasons.push(why); return original.call(r, f, why); };
    }, deadline.armDeadline);
    assert.equal(deadline.fired(), 1, "the boundary deadline fired once, after the ack");
    return { h, reasons, readsAfterPark, reconciliations, retired, batchers };
  } finally {
    client.reportState = realReport;
  }
}

it("a Codex capture scope that expires right after a 200 park ack without a receipt retains: 200 alone is never proof", async () => {
  const { h, reasons, readsAfterPark, retired, batchers } = await expiredAfterAck({ status: "running", claim_generation: GEN, claim_released: false });
  assert.equal(retired.includes("recovery_park_accepted"), false, "an unconfirmed hold never retires the finalize record");
  assert.ok(batchers.length >= 1 && batchers.every(b => b.closed), "the batcher is closed on the unconfirmed path too");
  assert.equal(parks(h.claim.run_id).length, 1, "sent once");
  assert.ok(readsAfterPark >= 1, "ownership was consulted: the 200 was not taken as proof");
  assert.ok(reasons.includes("auth_hold_unconfirmed"), `retained as unconfirmed: ${reasons.join(",")}`);
  assert.equal(announced(h.claim.run_id), false, "no announcement");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok", "no retirement");
  assert.match(gitIn(h.bare, ["config", "--list"]), /uzi-recovery\./, "the clone custody is kept");
});

it("a matching auth hold receipt survives Codex capture expiry when ownership is unavailable", async () => {
  const { h, reconciliations, retired } = await expiredAfterAck({}, { withReceipt: true, ownershipStatus: 503 });
  assert.equal(parks(h.claim.run_id).length, 1);
  assert.ok(announced(h.claim.run_id), "the applied receipt confirms the hold");
  assert.equal(reconciliations, 1, "the joined flight checks ownership before using the saved receipt");
  assert.deepEqual(retired.filter(x => x === "recovery_park_accepted"), ["recovery_park_accepted"]);
  assert.equal(failed(h.claim.run_id).length, 0);
});

it("an owner Resume after the saved auth hold receipt wins during Codex capture expiry", async () => {
  const { h, reconciliations, retired, reasons, batchers } = await expiredAfterAck({
    status: "queued", claim_generation: GEN, claim_released: false, publication_auth_hold_generation: GEN,
  }, { withReceipt: true });
  assert.equal(parks(h.claim.run_id).length, 1, "the park is sent once");
  assert.equal(announced(h.claim.run_id), false, "the run is queued, so the owner no longer needs to Resume");
  assert.equal(reconciliations, 1, "the saved receipt does not skip the joined ownership read");
  assert.ok(!retired.includes("recovery_park_accepted"), "Resume keeps the finalize record");
  assert.ok(!reasons.includes("auth_hold_unconfirmed"), "the queued row positively confirmed Resume");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.ok(batchers.every(b => b.closed));
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok");
  assert.match(gitIn(h.bare, ["config", "--list"]), /uzi-recovery\./);
});

it("a saved auth hold receipt cannot confirm a terminal ownership row after Codex capture expiry", async () => {
  const { h, retired, reasons } = await expiredAfterAck({
    status: "cancelled", claim_generation: GEN, claim_released: false,
  }, { withReceipt: true });
  assert.equal(parks(h.claim.run_id).length, 1);
  assert.equal(announced(h.claim.run_id), false);
  assert.ok(!retired.includes("recovery_park_accepted"));
  assert.ok(reasons.includes("auth_hold_unconfirmed"));
  assert.equal(failed(h.claim.run_id).length, 0);
});

it("a Codex capture scope that expires after a 200 park ack that ownership then confirms keeps the clone and the hold intent", async () => {
  const { h, reasons, readsAfterPark, retired, batchers } = await expiredAfterAck({
    status: "recovery_wait", claim_generation: GEN, claim_released: false, recovery_wait_cause: "forge_unreachable",
    recovery_wait_phase: "publication", recovery_retry_not_before: null, publication_hold_reason: HOLD,
    publication_auth_hold_generation: GEN,
  });
  assert.equal(parks(h.claim.run_id).length, 1, "sent once");
  assert.ok(readsAfterPark >= 1, "ownership was consulted");
  assert.equal(reasons.includes("auth_hold_unconfirmed"), false, "confirmed, not retained as unconfirmed");
  // The inner invocation leaves the batcher open for the continuation, which announces and then closes it.
  assert.ok(announced(h.claim.run_id), "the confirmation status line is delivered");
  assert.ok(batchers.length >= 1 && batchers.every(b => b.closed), "the batcher is closed after the continuation");
  assert.deepEqual(retired.filter(x => x === "recovery_park_accepted"), ["recovery_park_accepted"],
    "an ownership-confirmed hold retires the finalize record once");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok", "the intent stays active");
  const config = gitIn(h.bare, ["config", "--list"]);
  const journaled = /^uzi-recovery\..*\.clone=(.+)$/m.exec(config);
  assert.ok(journaled, "the retained clone is journaled");
  const clonePath = (JSON.parse(journaled![1]!) as { clonePath: string }).clonePath;
  assert.ok(fs.existsSync(clonePath), `the journaled clone directory survives teardown: ${clonePath}`);
});

it("a typed non-fence, non-cancel interruption thrown from the hold's park send after the capture scope expires still closes the flight batcher and never reports failed", async () => {
  const batchers: Array<{ closed: boolean }> = [];
  const deadline = manualDeadline("shutdown");
  const realReport = client.reportState;
  let thrown = 0;
  try {
    const h = await codexAuthRun(r => {
      const real = client.reportState.bind(client);
      client.reportState = (async (...a: Parameters<typeof client.reportState>) => {
        if ((a[1] as StateRequest).publication_hold_reason === HOLD) {
          thrown++;
          // The scope's deadline fires, then the send fails with a typed RequestError (not the signal's own reason):
          // the report catch rethrows it before the authHold arm and the capture region treats it as a canonical
          // interruption that never reaches the hold's continuation.
          deadline.fire();
          throw new RequestError("PATCH", "/api/state", 503, "synthetic outage after the capture scope expired");
        }
        return real(...a);
      }) as typeof client.reportState;
      const handle = (r as unknown as Proto).handleRecoveryExhausted!.bind(r);
      (r as unknown as Proto).handleRecoveryExhausted = async (...a) => { batchers.push(a[4] as { closed: boolean }); return handle(...a); };
      // The typed interruption legitimately unwinds out of execute(); the flight teardown has run by then.
      const execute = r.execute.bind(r);
      r.execute = async claim => { try { await execute(claim); } catch (e) { if (!(e instanceof RequestError)) throw e; } };
    }, deadline.armDeadline);
    assert.equal(thrown, 1, "the hold's park send was driven to throw once");
    assert.ok(batchers.length >= 1 && batchers.every(b => b.closed), "the flight batcher is closed");
    assert.equal(failed(h.claim.run_id).length, 0, "an interruption never reports failed");
    assert.equal(announced(h.claim.run_id), false, "no hold announcement without a park");
  } finally {
    client.reportState = realReport;
  }
});
