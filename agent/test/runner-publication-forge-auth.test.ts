import { execFileSync } from "node:child_process";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, it } from "node:test";
import assert from "node:assert/strict";
import { StubExecutor } from "../src/executor.js";
import { Outbox } from "../src/outbox.js";
import { RunRunner, StaleClaimError } from "../src/runner.js";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import type { StateRequest } from "../src/protocol.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness } from "./runner-harness.js";
import { backendServer } from "./git-http-backend-server.js";
import { nullLogger, recordingLogger } from "./helpers.js";

// Issue #4838: an enrolled run whose git hop the forge refuses for authentication parks for its owner with a
// typed publication hold instead of failing, and the worker confirms that hold only from positive evidence.

installHarness();

const REPO_ID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const GEN = 4;
const HOLD = "publication_forge_auth_rejected";
const FEATURES = ["publication_resume_v1", "recovery_park_cause", "claim_generation_fence", "publication_hold_forge_auth_v1"];
const FEATURES_NO_TOKEN = FEATURES.filter(f => f !== "publication_hold_forge_auth_v1");

const roots: string[] = [];
afterEach(async () => {
  for (const r of roots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkOutbox(): Promise<Outbox> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-forge-auth-"));
  roots.push(dir);
  const outbox = new Outbox({
    root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
  });
  await outbox.init();
  return outbox;
}

function ackIntents(): void {
  api.publicationIntentWire = (req) => ({ status: 200, body: {
    enrollment_seq: (req.body.enrollment_seq as number | undefined) ?? 1,
    candidate_seq: (req.body.candidate_seq as number | undefined) ?? 1,
    state: "active",
  } });
}

function build(outbox: Outbox | undefined, over: Record<string, unknown> = {}): RunRunner {
  const r = new RunRunner(client, git, () => ({ executor: new StubExecutor(nullLogger()) }), nullLogger(), 20, undefined, {
    pollMs: 5, planApprovalTimeoutMs: 0, prDescriptionHeadLagMs: 0, recoveryRetryMs: 5,
    checkpointTestHooks: { retryBackoffMs: [0, 0] }, gitlab: fakeGitlab().gitlab,
    ...(outbox ? { outbox } : {}), ...over,
  });
  const seams = r as unknown as { forgeRetrySleep: (ms: number) => Promise<void>; publicationRetry: unknown };
  seams.forgeRetrySleep = async () => {};
  seams.publicationRetry = { retryDelaysMs: [0, 0, 0], sleep: async () => {} };
  return r;
}

const states = (runId: string) => api.states.filter(s => s.runId === runId).map(s => s.body);
const parks = (runId: string) => states(runId).filter(b => b.status === "recovery_wait");
const failed = (runId: string) => states(runId).filter(b => b.status === "failed");
const feedText = (runId: string): string => JSON.stringify(api.messages(runId));
const announced = (runId: string): boolean => feedText(runId).includes("rejected this run's credentials");

type ExecSeam = { execScoped(cmd: string, args: string[], ...rest: unknown[]): Promise<unknown> };
const challenge = (origin: string) => `fatal: could not read Username for '${origin}': terminal prompts disabled\n`;
/** Fail one git subcommand (optionally only some invocations) with git's exact challenge line. */
function challengeGit(sub: string, origin: string, match: (args: string[]) => boolean = () => true): { hits: () => number } {
  let hits = 0;
  const seam = git as unknown as ExecSeam;
  const real = seam.execScoped.bind(git);
  seam.execScoped = async (cmd, args, ...rest) => {
    if (cmd === "git" && args.includes(sub) && match(args)) {
      hits++;
      throw Object.assign(new Error(`Command failed: git ${args.join(" ")}`), { code: 128, stderr: challenge(origin) });
    }
    return real(cmd, args, ...rest);
  };
  return { hits: () => hits };
}

const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" };
const gitIn = (dir: string, args: string[]) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8", env: ENV }).trim();
const originBranch = (iid: number): string | undefined => {
  try { return gitIn(fx.originPath, ["rev-parse", "--verify", "--quiet", `refs/heads/agent/issue-${iid}`]); } catch { return undefined; }
};

/**
 * A claim cloned from the fixture origin by path (the run's clone slug cannot carry a port), whose publication
 * hops go over real HTTP: just before the publication push the bare's origin is pointed at a `git http-backend`
 * server that denies receive-pack with a 401 challenge, and the credential scope is that server's origin.
 * `existingBranch` seeds the run's branch on the origin so the floor refresh reaches its fetch.
 */
async function httpClaim(iid: number, opts: { existingBranch?: boolean } = {}) {
  const claim = gitlabClaim(iid, {
    claim_generation: GEN, repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath, default_branch: "main" },
  });
  if (opts.existingBranch) gitIn(fx.originPath, ["branch", `agent/issue-${iid}`, "main"]);
  const server = await backendServer(path.dirname(fx.originPath));
  const url = `${server.origin}/${path.basename(fx.originPath)}`;
  const real = git.pushBranch.bind(git);
  const seen = { bare: "" };
  git.pushBranch = async (bare, branch, pat, _repoUrl, ...rest) => {
    seen.bare = bare;
    gitIn(bare, ["config", "remote.origin.url", url]);
    return real(bare, branch, pat, url, ...rest);
  };
  return { server, claim, url, seen };
}

const receiptWire = (generation = GEN) => (body: StateRequest, run: Record<string, unknown>) =>
  body.publication_hold_reason === HOLD
    ? { status: 200, body: { run: { ...run, status: "recovery_wait" }, publication_hold_receipt: { reason: HOLD, claim_generation: generation } } }
    : undefined;

/** Ownership is `running` until the hold park has reached the api, then the given row. */
const ownershipAfterPark = (runId: string, row: Record<string, unknown>) => (res: import("node:http").ServerResponse) => {
  const sent = api.states.some(st => st.runId === runId && st.body.publication_hold_reason === HOLD);
  res.writeHead(200, { "Content-Type": "application/json" });
  res.end(JSON.stringify(sent ? row : { status: "running", claim_generation: GEN, claim_released: false }));
};
const strictRow = (over: Record<string, unknown> = {}) => ({
  status: "recovery_wait", claim_generation: GEN, hold_reason: null, claim_released: false,
  recovery_retry_not_before: null, recovery_wait_cause: "forge_unreachable", recovery_wait_phase: "publication",
  publication_hold_reason: HOLD, publication_auth_hold_generation: GEN, ...over,
});

// ---- holds at each hop ---------------------------------------------------------------------------------------

for (const hop of ["ls-remote", "fetch", "push"] as const) {
  it(`an enrolled run refused for authentication at ${hop} holds for its owner and never fails`, async () => {
    client.protocolFeatures = FEATURES;
    ackIntents();
    const outbox = await mkOutbox();
    const { server, claim } = await httpClaim(5300 + ["ls-remote", "fetch", "push"].indexOf(hop), { existingBranch: hop === "fetch" });
    try {
      api.stateAckWire = receiptWire();
      if (hop === "ls-remote") challengeGit("ls-remote", server.origin);
      if (hop === "fetch") challengeGit("fetch", server.origin, a => a.some(x => x.includes("uzi-publication-floor")));
      const r = build(outbox);
      await r.execute(claim);
      const park = parks(claim.run_id);
      assert.equal(park.length, 1, "one park, sent once");
      assert.deepEqual(
        [park[0]!.status, park[0]!.recovery_cause, park[0]!.recovery_phase, park[0]!.publication_hold_reason, park[0]!.claim_generation],
        ["recovery_wait", "forge_unreachable", "publication", HOLD, GEN]);
      assert.equal(park[0]!.publication_surface, undefined);
      assert.equal(park[0]!.publication_step, undefined);
      assert.equal(failed(claim.run_id).length, 0, "no failed report");
      assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false, "no terminal journal");
      assert.equal((await outbox.loadPublicationRecord(claim.run_id, GEN)).kind, "ok", "the intent stays active");
      assert.ok(announced(claim.run_id), "the confirmed hold is announced");
      if (hop === "push") assert.ok(server.arrivals.some(a => a.includes("git-receive-pack")), "the real receive-pack challenge arrived");
    } finally { await server.close(); }
  });
}

// ---- helpers for the cases below ---------------------------------------------------------------------------------

type Hold = { bare: () => string; r: RunRunner; claim: ReturnType<typeof gitlabClaim>; outbox: Outbox; server: Awaited<ReturnType<typeof backendServer>>; registry: ActiveRunRegistry };
let nextIid = 5400;

/** Run one enrolled publication whose push is refused with a real 401 challenge; `arrange` runs before execute. */
async function holdAtPush(arrange: (h: Omit<Hold, "r" | "bare">) => void | Promise<void>, features = FEATURES, withOutbox = true,
  tweak?: (r: RunRunner) => void): Promise<Hold> {
  client.protocolFeatures = features;
  ackIntents();
  const outbox = withOutbox ? await mkOutbox() : undefined;
  const { server, claim, seen } = await httpClaim(nextIid++);
  try {
    const registry = new ActiveRunRegistry();
    await arrange({ claim, outbox: outbox as Outbox, server, registry });
    const r = build(outbox, { activeRuns: registry });
    tweak?.(r);
    await r.execute(claim);
    return { r, claim, outbox: outbox as Outbox, server, registry, bare: () => seen.bare };
  } finally {
    await server.close();
  }
}

const ownershipReads = (runId: string): number => api.ownershipRequests.filter(id => id === runId).length;

/** Record every finalize-record retirement reason (the real retirement still runs). */
function spyRetirements(reasons: string[]): (r: RunRunner) => void {
  return r => {
    const original = (r as unknown as Proto).retireFinalizeRecord!.bind(r);
    (r as unknown as Proto).retireFinalizeRecord = async (...a) => { reasons.push(String(a[1])); return original(...a); };
  };
}

// ---- today's behaviour is unchanged where the hold does not apply --------------------------------------------------

it("without the advertised feature the push rejection fails the run with today's raw text", async () => {
  const h = await holdAtPush(() => { api.stateAckWire = receiptWire(); }, FEATURES_NO_TOKEN);
  assert.equal(parks(h.claim.run_id).length, 0);
  const f = failed(h.claim.run_id);
  assert.equal(f.length, 1);
  assert.match(String(f[0]!.failure_reason), /^git push origin [0-9a-f]{40}:refs\/heads\/agent\/issue-\d+ failed: /);
});

it("an unenrolled run (no outbox) fails with today's raw text instead of holding", async () => {
  const h = await holdAtPush(() => { api.stateAckWire = receiptWire(); }, FEATURES, false);
  assert.equal(parks(h.claim.run_id).length, 0);
  assert.equal(failed(h.claim.run_id).length, 1);
  assert.match(String(failed(h.claim.run_id)[0]!.failure_reason), /^git push origin /);
});

// ---- the park is sent once and only two proofs confirm it ----------------------------------------------------------

it("an ack without a receipt and an ownership row that is not the hold retains: one POST, bounded reads, no announcement", async () => {
  const retired: string[] = [];
  const h = await holdAtPush(({ claim }) => {
    api.stateAckWire = (body, run) => body.publication_hold_reason === HOLD
      ? { status: 200, body: { run: { ...run, status: "recovery_wait" } } } : undefined;
    api.ownershipWire.set(claim.run_id, res => { res.writeHead(200, { "content-type": "application/json" }); res.end(JSON.stringify({ status: "running", claim_generation: GEN, claim_released: false })); });
  }, FEATURES, true, spyRetirements(retired));
  assert.equal(retired.includes("recovery_park_accepted"), false, "an unconfirmed hold never retires the finalize record");
  assert.equal(parks(h.claim.run_id).length, 1, "the park is never re-sent");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
  assert.ok(ownershipReads(h.claim.run_id) <= 3 + 6, `a bounded number of ownership reads: ${ownershipReads(h.claim.run_id)}`);
  assert.equal(h.registry.has(h.claim.run_id), false, "the flight ended");
});

it("a lost ack after the park committed is confirmed by the strict ownership row", async () => {
  const retired: string[] = [];
  const h = await holdAtPush(({ claim }) => {
    api.afterPersistState(claim.run_id, b => b.publication_hold_reason === HOLD, "drop");
    api.ownershipWire.set(claim.run_id, ownershipAfterPark(claim.run_id, strictRow()));
  }, FEATURES, true, spyRetirements(retired));
  assert.deepEqual(retired.filter(x => x === "recovery_park_accepted"), ["recovery_park_accepted"],
    "an ownership-confirmed hold retires the finalize record once");
  assert.equal(parks(h.claim.run_id).length, 1, "no transient re-POST after the lost ack");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.ok(announced(h.claim.run_id));
});

for (const [name, over] of [
  ["a timed wait", { recovery_retry_not_before: "2030-01-01T00:00:00Z" }],
  ["another hold reason", { publication_hold_reason: "publication_model_required" }],
  ["a missing auth-hold generation", { publication_auth_hold_generation: undefined }],
  ["another auth-hold generation", { publication_auth_hold_generation: GEN + 1 }],
  ["a released claim", { claim_released: true }],
  ["another cause", { recovery_wait_cause: "worker_requeue_exhausted" }],
  ["a missing phase", { recovery_wait_phase: undefined }],
] as Array<[string, Record<string, unknown>]>) {
  it(`a lost ack is not confirmed by ${name}`, async () => {
    const h = await holdAtPush(({ claim }) => {
      api.afterPersistState(claim.run_id, b => b.publication_hold_reason === HOLD, "drop");
      api.ownershipWire.set(claim.run_id, ownershipAfterPark(claim.run_id, strictRow(over)));
    });
    assert.equal(parks(h.claim.run_id).length, 1);
    assert.equal(failed(h.claim.run_id).length, 0);
    assert.equal(announced(h.claim.run_id), false);
  });
}

it("a park the api never commits (500) is retained, never retried and never announced", async () => {
  let refused = 0;
  const h = await holdAtPush(({ claim }) => {
    api.failStateWhen(claim.run_id, b => {
      if (b.publication_hold_reason !== HOLD) return false;
      refused++;
      return true;
    }, { httpStatus: 500 });
  });
  assert.equal(refused, 1, "the hold POST reached the API");
  assert.equal(parks(h.claim.run_id).length, 0, "the refusal was never applied and the worker did not resend");
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok");
  assert.match(gitIn(h.bare(), ["config", "--list"]), /uzi-recovery\./);
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
});

it("a 200 that raced an owner Resume ends the flight kept: queued at G, nothing announced, nothing more reported", async () => {
  const releaseReasons: string[] = [];
  const h = await holdAtPush(({ claim }) => {
    api.stateAckWire = (body, run) => body.publication_hold_reason === HOLD
      ? { status: 200, body: { run: { ...run, status: "queued" }, publication_hold_receipt: { reason: HOLD, claim_generation: GEN } } } : undefined;
    api.ownershipWire.set(claim.run_id, ownershipAfterPark(claim.run_id,
      { status: "queued", claim_generation: GEN, claim_released: false, publication_auth_hold_generation: GEN }));
  }, FEATURES, true, r => {
    const original = proto(r).retainStoppedSource!.bind(r);
    proto(r).retainStoppedSource = async (...a) => { releaseReasons.push(String(a[2])); return original(...a); };
  });
  assert.equal(parks(h.claim.run_id).length, 1);
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
  assert.equal(h.registry.has(h.claim.run_id), false, "the registry no longer lists the run");
  const bare = h.bare();
  const config = gitIn(bare, ["config", "--list"]);
  assert.doesNotMatch(config, /uzi-stopped/, "no stopped marker");
  assert.doesNotMatch(config, /reclaimed/, "no reclaimed ledger entry");
  // The park-keep exit: the recovery journal still names a clone that exists, and the cleanup-time settle ran as a park keep.
  const journaled = /uzi-recovery\.[^\n]*\.clone=(\{.+\})/.exec(config)?.[1];
  const clonePath = journaled ? (JSON.parse(journaled) as { clonePath: string }).clonePath : undefined;
  assert.ok(clonePath && fs.existsSync(clonePath), `the journaled clone is retained: ${journaled}`);
  assert.ok(releaseReasons.includes("recovery_park_keep"), `the park-keep settle ran: ${releaseReasons.join(",")}`);
});

it("a 200 that raced an owner Cancel retains with no announcement", async () => {
  const h = await holdAtPush(({ claim }) => {
    api.stateAckWire = (body, run) => body.publication_hold_reason === HOLD
      ? { status: 200, body: { run: { ...run, status: "cancelled" } } } : undefined;
    api.ownershipWire.set(claim.run_id, ownershipAfterPark(claim.run_id,
      { status: "cancelled", claim_generation: GEN, claim_released: false }));
  });
  assert.equal(announced(h.claim.run_id), false);
  assert.equal(failed(h.claim.run_id).length, 0);
});

it("a confirmed hold ends the flight with the registry entry gone, the clone and the record kept, and no stopped marker", async () => {
  const retired: string[] = [];
  const h = await holdAtPush(() => { api.stateAckWire = receiptWire(); }, FEATURES, true, spyRetirements(retired));
  assert.deepEqual(retired.filter(x => x === "recovery_park_accepted"), ["recovery_park_accepted"],
    "a receipt-confirmed hold retires the finalize record once");
  assert.equal(parks(h.claim.run_id).length, 1);
  assert.ok(announced(h.claim.run_id));
  assert.equal(h.registry.has(h.claim.run_id), false);
  const bare = h.bare();
  const config = gitIn(bare, ["config", "--list"]);
  assert.doesNotMatch(config, /uzi-stopped/);
  assert.doesNotMatch(config, /reclaimed/);
  assert.match(config, /uzi-recovery\./, "the recovery journal still names the retained clone");
  assert.equal((await h.outbox.loadPublicationRecord(h.claim.run_id, GEN)).kind, "ok");
});

it("losing the advertised feature after the decision retains the work: no POST, no loop, no failure", async () => {
  const h = await holdAtPush(() => { api.stateAckWire = receiptWire(); }, FEATURES, true, r => {
    // Drop the token once capture has begun, i.e. after the hold decision and before the park send.
    const capture = (r as unknown as Proto).captureRecoveryRestorePoint!.bind(r);
    (r as unknown as Proto).captureRecoveryRestorePoint = async (...a) => {
      client.protocolFeatures = FEATURES_NO_TOKEN;
      return capture(...a);
    };
  });
  assert.equal(parks(h.claim.run_id).length, 0, "nothing was sent");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
});

// ---- reservation: the failure hook and the hold never both win ---------------------------------------------------

type Proto = Record<string, (...a: unknown[]) => Promise<unknown>>;
const proto = (r: RunRunner): Proto => r as unknown as Proto;

it("a failure hook that trips first wins: one failed report, no hold", async () => {
  client.protocolFeatures = FEATURES;
  ackIntents();
  const outbox = await mkOutbox();
  const { server, claim } = await httpClaim(5380);
  api.stateAckWire = receiptWire();
  const r = build(outbox);
  const push = proto(r).pushRemediationCandidate!.bind(r);
  proto(r).pushRemediationCandidate = async (flight, ...rest) => {
    await proto(r).handlePermanentFailure!(claim, flight, "hook failure");
    return push(flight, ...rest);
  };
  try { await r.execute(claim); } finally { await server.close(); }
  assert.equal(parks(claim.run_id).length, 0);
  assert.equal(failed(claim.run_id).length, 1);
  assert.equal(failed(claim.run_id)[0]!.failure_reason, "hook failure");
});

it("a reserved hook whose send is deferred still blocks the hold", async () => {
  client.protocolFeatures = FEATURES;
  ackIntents();
  const outbox = await mkOutbox();
  const { server, claim } = await httpClaim(5381);
  api.stateAckWire = receiptWire();
  const r = build(outbox);
  const push = proto(r).pushRemediationCandidate!.bind(r);
  proto(r).pushRemediationCandidate = async (flight, ...rest) => {
    (flight as { terminalWinner?: string }).terminalWinner = "failure_hook";
    return push(flight, ...rest);
  };
  try { await r.execute(claim); } finally { await server.close(); }
  assert.equal(parks(claim.run_id).length, 0, "the reserved hook outcome is not preempted by a park");
});

for (const when of ["capture", "confirmed"] as const) {
  it(`a failure hook that trips after the hold won (${when}) reports nothing`, async () => {
    client.protocolFeatures = FEATURES;
    ackIntents();
    const outbox = await mkOutbox();
    const { server, claim } = await httpClaim(nextIid++);
    api.stateAckWire = receiptWire();
    const r = build(outbox);
    const name = when === "capture" ? "captureRecoveryRestorePoint" : "retireFinalizeRecord";
    const original = proto(r)[name]!.bind(r);
    let hookRan = 0;
    proto(r)[name] = async (...a) => {
      hookRan++;
      const flight = (when === "capture" ? a[1] : a[0]) as { terminalWinner?: string };
      assert.equal(flight.terminalWinner, "auth_hold");
      await proto(r).handlePermanentFailure!(claim, flight, "late hook");
      return original(...a);
    };
    try { await r.execute(claim); } finally { await server.close(); }
    assert.ok(hookRan >= 1, `the ${name} hook ran (${when})`);
    assert.equal(failed(claim.run_id).length, 0, when);
    assert.equal(parks(claim.run_id).length, 1, when);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false, when);
  });
}

// ---- an unsettled enrollment retains instead of failing ----------------------------------------------------------

it("an interrupted enrollment retains the work without a terminal report, but keeps owner Cancel and stale-claim authority", async () => {
  for (const mode of ["interrupted", "cancel", "stale"] as const) {
    client.protocolFeatures = FEATURES;
    ackIntents();
    const outbox = await mkOutbox();
    const claim = gitlabClaim(nextIid++, { claim_generation: GEN });
    const r = build(outbox);
    proto(r).enrollPublication = async (_claim, flight) => {
      (flight as { publicationEnrollmentUncertain?: boolean }).publicationEnrollmentUncertain = true;
      if (mode === "cancel") (flight as { steering: { markCancelled(): void } }).steering.markCancelled();
      if (mode === "stale") throw new StaleClaimError();
      throw new Error("enrollment interrupted");
    };
    await r.execute(claim);
    assert.equal(parks(claim.run_id).length, 0, mode);
    if (mode === "interrupted") assert.equal(failed(claim.run_id).length, 0, "retained, not failed");
    if (mode === "cancel") assert.equal(failed(claim.run_id).length, 1, "owner Cancel keeps its terminal report");
    if (mode === "stale") assert.equal(failed(claim.run_id).length, 0, "a stale claim reports nothing");
  }
});

it("the failure hook journals nothing while an enrollment is unsettled", async () => {
  client.protocolFeatures = FEATURES;
  ackIntents();
  const outbox = await mkOutbox();
  const claim = gitlabClaim(nextIid++, { claim_generation: GEN });
  const r = build(outbox);
  const observed: Array<{ pending: boolean; winner?: string }> = [];
  proto(r).enrollPublication = async (c, flight) => {
    (flight as { publicationEnrollmentUncertain?: boolean }).publicationEnrollmentUncertain = true;
    await proto(r).handlePermanentFailure!(c, flight, "hook during enrollment");
    const winner = (flight as { terminalWinner?: string }).terminalWinner;
    observed.push({ pending: outbox.hasPendingTerminal(claim.run_id, GEN), ...(winner !== undefined ? { winner } : {}) });
    throw new Error("enrollment interrupted");
  };
  await r.execute(claim);
  assert.deepEqual(observed, [{ pending: false }]);
  assert.equal(failed(claim.run_id).length, 0);
});

// The REAL enrollPublication runs below; only the api's answers are scripted.
const enrollClaim = (iid: number) => gitlabClaim(iid, {
  claim_generation: GEN, repo: { id: REPO_ID, url: "https://gitlab.example.test/org/repo", clone_url: fx.originPath, default_branch: "main" },
});

/** A lost enrollment ack, then a throw in the held reconciliation loop; `during` runs while the flag is set by production. */
async function lostEnrollmentThenThrow(iid: number, during: (r: RunRunner, claim: ReturnType<typeof gitlabClaim>, flight: unknown) => Promise<void>,
  boom: Error = new Error("held loop boom")) {
  client.protocolFeatures = FEATURES;
  api.publicationIntentWire = () => "drop";
  const outbox = await mkOutbox();
  const claim = enrollClaim(iid);
  const r = build(outbox);
  let calls = 0;
  proto(r).waitRecoveryRetry = async (flight) => {
    if (++calls === 1) await during(r, claim, flight);
    throw boom;
  };
  await r.execute(claim);
  return { claim, outbox, calls };
}

it("a lost enrollment ack then a held-loop throw retains: no terminal report, and the failure hook and generic report journal nothing", async () => {
  const h = await lostEnrollmentThenThrow(nextIid++, async (r, claim, flight) => {
    const f = flight as { publicationEnrollmentUncertain?: boolean; terminalWinner?: string };
    assert.equal(f.publicationEnrollmentUncertain, true, "production set the flag before the first enrollment request");
    await proto(r).handlePermanentFailure!(claim, flight, "hook during enrollment");
    assert.equal(f.terminalWinner, undefined);
    await proto(r).reportGenericFailure!(claim, flight, new Error("generic during enrollment"));
    assert.equal(failed(claim.run_id).length, 0, "the generic report retains too");
  });
  assert.equal(h.calls, 1);
  assert.equal(failed(h.claim.run_id).length, 0, "retained, not failed");
  assert.equal(parks(h.claim.run_id).length, 0);
  assert.equal(h.outbox.hasPendingTerminal(h.claim.run_id, GEN), false, "nothing journaled");
});

it("an unsettled enrollment retains before the input-receipt give-up settle, so no stopped-source release runs for it", async () => {
  const settles: string[] = [];
  const receipt = Object.assign(new Error("input receipt give-up"), { name: "InputReceiptError" });
  const h = await lostEnrollmentThenThrow(nextIid++, async (r) => {
    const original = proto(r).retainStoppedSource!.bind(r);
    proto(r).retainStoppedSource = async (...a) => { settles.push(String(a[2])); return original(...a); };
  }, receipt);
  assert.equal(failed(h.claim.run_id).length, 0, "retained, not failed");
  assert.equal(h.outbox.hasPendingTerminal(h.claim.run_id, GEN), false);
  assert.ok(!settles.includes("input_receipt_unconfirmed"), `the failure dispatch retained first: ${settles.join(",")}`);
});

it("a not_enrolled answer clears the fence: a later failure still reports failed", async () => {
  client.protocolFeatures = FEATURES;
  // A definitive decline: the api proves nothing was stored.
  api.publicationIntentWire = () => ({ status: 409, body: { error: "disabled", reason: "publication_resume_disabled" } });
  const outbox = await mkOutbox();
  const claim = enrollClaim(nextIid++);
  const r = build(outbox);
  git.pushBranch = async () => { throw new Error("push exploded after a definite not_enrolled"); };
  await r.execute(claim);
  assert.equal(api.publicationIntentRequests.filter(q => q.runId === claim.run_id).length >= 1, true, "enrollment was attempted");
  assert.equal(failed(claim.run_id).length, 1, JSON.stringify(states(claim.run_id).map(b => b.status)));
  assert.match(String(failed(claim.run_id)[0]!.failure_reason), /push exploded/);
});

it("a park the api cannot write transactionally (503 publication_hold_unavailable) retains at once: one send, no ownership reads", async () => {
  let readsAfterPark = 0;
  let attempts = 0;
  const h = await holdAtPush(({ claim }) => {
    api.answerStateOnce(claim.run_id, body => {
      if (body.publication_hold_reason !== HOLD) return false;
      attempts++;
      return true;
    }, { httpStatus: 503, runStatus: "running", gateRevision: 0, reason: "publication_hold_unavailable" });
    api.ownershipWire.set(claim.run_id, res => {
      if (attempts > 0) readsAfterPark++;
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ status: "running", claim_generation: GEN, claim_released: false }));
    });
  });
  assert.equal(attempts, 1, "the park was sent exactly once");
  assert.equal(parks(h.claim.run_id).length, 0, "the API did not apply the park and the worker did not resend");
  assert.equal(readsAfterPark, 0, "no reconcile reads for a definite nothing-written answer");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
});

// ---- the bound on reads, capture failures, and the next claim --------------------------------------------------------

it("when every ownership read fails the flight ends after the bound with nothing reported at G", async () => {
  let readsAfterPark = 0;
  const h = await holdAtPush(({ claim }) => {
    api.afterPersistState(claim.run_id, b => b.publication_hold_reason === HOLD, "drop");
    api.ownershipWire.set(claim.run_id, res => {
      if (api.states.some(st => st.runId === claim.run_id && st.body.publication_hold_reason === HOLD)) {
        readsAfterPark++;
        res.writeHead(503, { "content-type": "application/json" });
        res.end(JSON.stringify({ error: "down" }));
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ status: "running", claim_generation: GEN, claim_released: false }));
    });
  });
  assert.equal(parks(h.claim.run_id).length, 1, "sent once");
  assert.equal(failed(h.claim.run_id).length, 0);
  assert.equal(announced(h.claim.run_id), false);
  assert.equal(readsAfterPark, 3, "exactly the reconcile read budget");
  assert.equal(h.registry.has(h.claim.run_id), false, "the flight ended");
});

it("a capture that keeps failing retains the work: no terminal report", async () => {
  const h = await holdAtPush(() => { api.stateAckWire = receiptWire(); }, FEATURES, true, r => {
    (r as unknown as Proto).captureRecoveryRestorePoint = async () =>
      ({ verified: false, published: false, residueBlocked: true, residueDetail: "synthetic blocked proof" });
  });
  assert.equal(failed(h.claim.run_id).length, 0, "a capture failure never becomes a terminal report for the hold");
  assert.equal(parks(h.claim.run_id).length, 0, "no park without a verified capture");
});

// ---- the next claim adopts the retained clone --------------------------------------------------------------------

it("an owner Resume that raced the park: nothing is reported at G and the same worker's G+1 publication-only claim publishes the retained candidate", async () => {
  client.protocolFeatures = FEATURES;
  ackIntents();
  const outbox = await mkOutbox();
  const realPush = git.pushBranch.bind(git);
  const iid = nextIid++;
  const { server, claim, seen } = await httpClaim(iid);
  const registry = new ActiveRunRegistry();
  api.stateAckWire = (body, run) => body.publication_hold_reason === HOLD
    ? { status: 200, body: { run: { ...run, status: "queued" } } } : undefined;
  api.ownershipWire.set(claim.run_id, ownershipAfterPark(claim.run_id,
    { status: "queued", claim_generation: GEN, claim_released: false, publication_auth_hold_generation: GEN }));
  const first = build(outbox, { activeRuns: registry });
  try { await first.execute(claim); } finally { await server.close(); }
  assert.equal(parks(claim.run_id).length, 1, "the park was sent once");
  assert.equal(states(claim.run_id).at(-1)?.publication_hold_reason, HOLD, "the park was the last report from G");
  assert.equal(failed(claim.run_id).length, 0, "nothing is reported after the park at G");
  assert.equal(registry.has(claim.run_id), false);
  assert.equal(originBranch(iid), undefined, "the push was refused: nothing is published yet");

  // The owner resumed: the next claim is G+1 and carries the enrollment. The forge is reachable again.
  const intent = (api.publicationIntentRequests.filter(q => q.runId === claim.run_id).at(-1)!.body as { intent: Record<string, unknown> }).intent;
  const replacementPat = "replacement-forge-fixture";
  const pushPats: string[] = [];
  git.pushBranch = async (bare, branch, pat, ...rest) => {
    pushPats.push(pat);
    await realPush(bare, branch, pat, ...rest);
  };
  gitIn(seen.bare, ["config", "remote.origin.url", fx.originPath]);
  const resumed = { ...claim, secrets: { ...claim.secrets, forge_pat: replacementPat },
    claim_generation: GEN + 1, publication_resume: { enrollment_seq: 1, candidate_seq: 1, intent } } as unknown as typeof claim;
  api.setOwnershipStatus(resumed.run_id, "running", GEN + 1, resumed.inventory_guarded);
  api.ownershipWire.delete(claim.run_id);
  api.stateAckWire = undefined;
  const diagnostic = recordingLogger();
  const second = build(outbox, { activeRuns: registry });
  (second as unknown as { log: unknown }).log = diagnostic.logger;
  await second.execute(resumed);
  assert.deepEqual(pushPats, [replacementPat], "publication used the fresh claim token");
  assert.equal(failed(claim.run_id).length, 0, JSON.stringify(states(claim.run_id).map(s => s.status)));
  assert.equal(states(claim.run_id).filter(b => b.status === "completed").length, 1, JSON.stringify(states(claim.run_id).map(s => [s.status, s.claim_generation])));
  assert.equal(originBranch(iid), (intent as { candidate: string }).candidate, "the retained candidate is what landed");
  assert.ok(diagnostic.lines.length > 0, "the second flight's diagnostics were captured");
  assert.ok(!JSON.stringify(diagnostic.lines).includes("retained recovery stopped"), "the retained clone was adopted, not stopped");
});
