import { NO_SCAN_NEEDLES } from "./run-env-test-support.js";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { test, type TestContext } from "node:test";
import { GitCache } from "../src/git.js";
import { RequestError } from "../src/client.js";
import { RecoveryCoordinator, type RecoveryArchiveClient } from "../src/recovery.js";
import { RunRunner } from "../src/runner.js";
import { formatAttemptId } from "../src/attempt-path.js";
import { noProofReseed, nullLogger, recordingLogger, testGitCacheOptions } from "./helpers.js";
import { portableTeardownTestDeps } from "./teardown-fixtures.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, homeDir, installHarness } from "./runner-harness.js";

// issue #4177 m2: a retained adoption refusal on an active (or unprovable) secret-remediation record parks with a
// closed-set recovery_detail, only to an api that advertised it. Real Git and the real retained runner; the
// scanner and the ancestry probe are the only seams.

installHarness();
const ADOPTION = "recovery_cause_retained_recovery_adoption_failed";
const DETAIL = "recovery_detail_adoption_refusal_v1";
const EVIDENCE = "recovery_detail_evidence_v1";
const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" };
function command(dir: string, ...args: string[]): string {
  return execFileSync("git", ["-C", dir, ...args], { env: ENV, encoding: "utf8", stdio: "pipe" }).trim();
}

type Mode = "active" | "git-unknown" | "callback-finding" | "callback-finding-full" | "callback-gitleaks" | "callback-floor-ancestor" |
  "callback-source-ancestor" | "callback-untrusted" | "callback-unknown" |
  "callback-interrupted" | "callback-guard" | "detail-400" |
  "no-token" | "deadline-rewrite" | "cold" | "cold-mismatch" | "cold-ownedtip" | "cold-no-record" | "cold-slow" |
  "cold-throws" | "cold-no-token" | "captured-journal-live" | "upload-failed";
// Modes whose journal is already blocked (or captured) before this claim runs, so its in-memory refusal class is absent.
const COLD = new Set<Mode>(["cold", "cold-mismatch", "cold-ownedtip", "cold-no-record", "cold-slow", "cold-throws",
  "cold-no-token", "captured-journal-live"]);

/** A token-free stand-in for a real finding's file name; it must never reach a park body. */
const SECRET_PATH = "deploy-credentials.env";
/** Assembled from fragments: the real scanner must see the whole value, no source literal may. */
const TOKEN = "gh" + "p_" + "a1b2c3d4e5f6".repeat(3);
const TOKEN_FILE = `${TOKEN}.env`;
/** What `drive` varies beyond the mode: `evidence` advertises the api's recovery_detail_evidence_v1 feature. */
interface DriveOptions { evidence?: boolean; failEvidenceWith?: "decode-once" | "uncertain" }

async function drive(t: TestContext, mode: Mode, iid: number, options: DriveOptions = {}) {
  const claim = gitlabClaim(iid, { claim_generation: 2, session_id: "predecessor-session",
    // The runner's retained capture reaches captureAndUpload (the archive path) only for an inventory-guarded claim.
    ...(mode === "upload-failed" ? { inventory_guarded: true } : {}) });
  const branch = `agent/issue-${iid}`;
  const attemptId = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef");
  const bare = await git.ensureClone(fx.originPath);
  fs.chmodSync(path.dirname(bare), 0o700); fs.chmodSync(bare, 0o700);
  const base = command(bare, "rev-parse", "refs/remotes/origin/main");
  const originBefore = command(fx.originPath, "rev-parse", "refs/heads/main");
  const clone = await git.createOrAttachRunnerClone(bare, iid, noProofReseed, claim.run_id, false, undefined,
    { attemptId, isLive: () => false, beforeSeed: async () => {} });
  const source = { runId: claim.run_id, clonePath: clone.path, attemptId };
  await git.markRecoveryCapture(bare, clone.path, branch, claim.run_id, attemptId);
  const fetch = () => git.fetchAgentBranch(bare, clone.path, branch, claim.run_id, {
    context: { runId: claim.run_id, generation: 1, kind: "issue", branch, barePath: bare,
      defaultIdentity: { ref: "refs/remotes/origin/main", sha: base } }, producingSource: source,
  });
  const commit = (label: string, parent = base) => {
    const oid = command(clone.path, "-c", "user.name=t", "-c", "user.email=t@example.com",
      "commit-tree", base + "^{tree}", "-p", parent, "-m", label);
    command(clone.path, "reset", "--hard", oid);
    return oid;
  };
  await fetch();
  const q = commit("previously flagged"); await fetch();
  await git.recordRemediationScan(bare, branch, source, { trusted: true, tip: q, flaggedOIDs: [q], origin: "pre-exit" });
  // Active: the owned source still contains the flagged commit. Otherwise a clean replacement divergent from it.
  // The "real scanner" mode puts a token in both the content and the NAME of a file of the historical commit.
  let historicalTree = base + "^{tree}";
  if (mode === "callback-gitleaks") {
    const blob = execFileSync("git", ["-C", bare, "hash-object", "-w", "--stdin"], { env: ENV, input: `TOKEN=${TOKEN}\n`, encoding: "utf8" }).trim();
    historicalTree = execFileSync("git", ["-C", bare, "mktree"], { env: ENV, input: `100644 blob ${blob}\t${TOKEN_FILE}\n`, encoding: "utf8" }).trim();
  }
  const historical = command(bare, "-c", "user.name=t", "-c", "user.email=t@example.com",
    "commit-tree", historicalTree, "-p", base, "-m", "historical only finding");
  const containsFlag = mode === "active" || mode === "git-unknown" || mode === "no-token" ||
    mode === "detail-400" || mode === "upload-failed" || COLD.has(mode);
  const s = commit(containsFlag ? "progress on the flagged tip" : "clean replacement",
    containsFlag ? q : mode === "callback-finding" || mode === "callback-finding-full" || mode === "callback-gitleaks" ? historical : base);
  await fetch();
  assert.equal(await git.ancestry(bare, q, s), containsFlag ? "ancestor" : "divergent");
  client.protocolFeatures = [...(mode === "no-token" || mode === "cold-no-token" ? ["claim_generation_fence", ADOPTION]
    : mode === "deadline-rewrite" ? ["claim_generation_fence", ADOPTION, DETAIL, "recovery_cause_retained_recovery_exhausted"]
    : ["claim_generation_fence", ADOPTION, DETAIL]), ...(options.evidence ? [EVIDENCE] : [])];
  const key = "uzi-recovery." + branch + ".clone";
  const journalRaw = () => command(bare, "config", key);

  let gitleaksBin: string = (git as any).gitleaksBin;
  if (mode === "callback-gitleaks") { try { gitleaksBin = execFileSync("which", ["gitleaks"], { encoding: "utf8" }).trim(); } catch { /* the harness's stand-in */ } }
  const cache = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions({ gitleaksBin }));
  let models = 0, underB = false;
  const logs = recordingLogger();
  // The runner's OWN recovery coordinator (RunRunner opts.recovery): same cache, same recoveryRoot, same archive
  // client, so its own capture path is the one that meets the failing upload.
  const uploads = new UploadClient();
  const coordinator = new RecoveryCoordinator({ ...NO_SCAN_NEEDLES, client: uploads as unknown as RecoveryArchiveClient, git: cache, log: nullLogger(),
    recoveryRoot: cache.recoveryRoot, workerToken: "worker-join-token-abcdef0123456789" });
  const runner = new RunRunner(client, cache, runId => ({ homeDir: path.join(homeDir, runId), executor: {
    run: async () => { models++; throw new Error("fixture ends successor"); },
  } }), logs.logger, 20, undefined, { gitlab: fakeGitlab().gitlab,
    teardownTestDeps: portableTeardownTestDeps, recoveryRetryMs: 1,
    ...(mode === "upload-failed" ? { recovery: coordinator } : {}),
    ...(mode === "cold-slow" ? { codexBoundaryDeadlineMs: 3000 } : {}) });
  api.setOwnershipStatus(claim.run_id, "running", 2);
  const coverageFor = () => cache.buildRecoveryCoverage(bare, {
    runId: claim.run_id, generation: 2, kind: "issue", branch, barePath: bare,
    defaultIdentity: { ref: "refs/remotes/origin/main", sha: base },
  }, [q, s], s);
  if (COLD.has(mode)) {
    // A previous process charged an iteration, recorded its capture and (mostly) blocked the episode; its in-memory
    // refusal class died with it. This claim holds no owner grant and a brand new runner reads the journal cold.
    const key4 = `issue-${iid}`;
    const iteration = await cache.reserveRecoveryIteration(bare, branch, key4, source);
    // A real ownedTip mismatch: the captured restore source descends from the flagged commit (so the restricted roots
    // WOULD classify active against it) but is not the tip the remediation record owns.
    const s2 = mode === "cold-ownedtip" ? command(bare, "-c", "user.name=t", "-c", "user.email=t@example.com",
      "commit-tree", base + "^{tree}", "-p", s, "-m", "unowned descendant") : undefined;
    const coverage = s2 ? await cache.buildRecoveryCoverage(bare, {
      runId: claim.run_id, generation: 2, kind: "issue", branch, barePath: bare,
      defaultIdentity: { ref: "refs/remotes/origin/main", sha: base },
    }, [q, s2], s2) : await coverageFor();
    await cache.recordRecoveryCapture(bare, branch, key4, source, iteration.attempts, coverage.sha,
      s2 ?? (mode === "cold-mismatch" ? base : s));
    if (mode !== "captured-journal-live") await cache.blockRecoveryEpisode(bare, branch, key4, source, "adoption_failed", iteration);
    if (mode === "cold-no-record") {
      const j = JSON.parse(journalRaw()); delete j.remediationRecovery;
      command(bare, "config", key, JSON.stringify(j));
    }
  }
  // Issue #1995 shape: an older archive was accepted through the runner's coordinator; from then on every upload
  // fails, so the runner's own capture of the retained source leaves its verified bundle local only.
  let custody: { accepted?: string; uploads: UploadClient; coordinator: RecoveryCoordinator } | undefined;
  if (mode === "upload-failed") {
    const older = await coordinator.pin({ runId: claim.run_id, kind: "issue" as const, branch, generation: 1,
      bareDir: path.basename(bare), defaultBranch: "main", finalizationPin: true, sourceSha: q });
    const accepted = await coordinator.captureAndUpload({ record: older!, barePath: bare, defaultBranch: "main" });
    uploads.failAll = true;
    custody = { accepted: accepted.state, uploads, coordinator };
  }
  const coldBefore = COLD.has(mode) ? journalRaw() : undefined;
  const capture = cache.recordRecoveryCapture.bind(cache);
  t.mock.method(cache, "recordRecoveryCapture", async (...args: Parameters<typeof capture>) => {
    const coverage = await coverageFor();
    args[5] = coverage.sha; args[6] = s;
    return capture(...args);
  });
  let flight: any;
  const restore = (runner as any).restoreRemediationRestrictions.bind(runner);
  // Crash rediscovery seam: counted always, slowed or failed per mode.
  let classifierCalls = 0;
  const classify = cache.classifyBlockedRemediationAdoption.bind(cache);
  t.mock.method(cache, "classifyBlockedRemediationAdoption", async (...args: Parameters<typeof classify>) => {
    classifierCalls++;
    if (mode === "cold-slow") await new Promise(resolve => setTimeout(resolve, 3500));
    if (mode === "cold-throws") throw new Error("bare lock contended");
    // The rediscovery seam would say active; this flight's own unclassified refusal must still win.
    if (mode === "callback-guard") return { refusal: "secret_remediation_active" as const, root: q };
    return classify(...args);
  });
  let installed = false;
  t.mock.method(runner as any, "restoreRemediationRestrictions", async (f: any) => {
    flight = f;
    if (!installed && f.predecessorCapture) {
      installed = true;
      (runner as any).latchRemediationFindings(f, bare, branch, [{ commit: q }]);
    }
    const restored = await restore(f);
    // An owned tip the callback's first guard refuses (a plain, unclassified refusal) while git's record would
    // classify active.
    return mode === "callback-guard" && restored ? { ...restored, ownedTip: base } : restored;
  });
  const realScan = cache.secretScanCheckpointRange.bind(cache);
  t.mock.method(cache, "secretScanCheckpointRange", async (...scanArgs: Parameters<typeof realScan>) => {
    if (!underB) return { trusted: true as const, findings: [] };
    // The scanner itself (the real binary when installed): its finding is what the park reports.
    if (mode === "callback-gitleaks") return realScan(...scanArgs);
    if (mode === "callback-untrusted") return { trusted: false as const, reason: "fixture untrusted", findings: [] };
    if (mode === "callback-finding-full")
      return { trusted: true as const, findings: [{ file: SECRET_PATH, startLine: 3, commit: historical,
        ruleId: "generic-api-key", attribution: "detector_commit" } as any] };
    return { trusted: true as const, findings: mode === "callback-finding" ? [{ commit: historical } as any] : [] };
  });
  const prepare = cache.prepareRecoverySuccessor.bind(cache);
  let realNow: (() => number) | undefined;
  t.mock.method(cache, "prepareRecoverySuccessor", async (...args: Parameters<typeof prepare>) => {
    const original = args[6]!.admitRemediationSource!;
    args[6] = { ...args[6], admitRemediationSource: async input => {
      underB = true;
      try {
        const admitted = await original(input);
        if (mode === "deadline-rewrite") {
          // The refusal is classified, then the iteration deadline passes before the park decision.
          realNow = Date.now.bind(Date);
          t.mock.method(Date, "now", () => realNow!() + 600_000);
        }
        return admitted;
      } finally { underB = false; }
    } };
    return prepare(...args);
  });
  // The iteration deadline reads as passed only to the admission callback's own clock read right after its unknown
  // probe, so the park itself is still a plain adoption failure and nothing else in the run sees the shift.
  let probed = false;
  if (mode === "callback-interrupted") {
    const realNow = Date.now.bind(Date);
    // Stack frames: 0 the message, 1 this mock, 2 node's mock wrapper, 3 the caller of Date.now.
    t.mock.method(Date, "now", () => probed && (new Error().stack ?? "").split("\n")[3]?.includes("admitRemediationSource")
      ? (probed = false, realNow() + 600_000) : realNow());
  }
  const ancestry = cache.ancestry.bind(cache);
  t.mock.method(cache, "ancestry", async (...args: Parameters<typeof ancestry>) => {
    if (mode === "git-unknown" && args[1] === q && args[2] === s) return "unknown";
    if (mode === "callback-unknown" && underB) return "unknown";
    // The source is divergent from every root (real answer); only a probe against some OTHER tip finds the root.
    if (mode === "callback-floor-ancestor" && underB && args[2] !== s) return "ancestor";
    // The converse: git's own classification found the source clean, but the callback's probe against the owned
    // SOURCE (its first, content loop) answers ancestor, before any floor is probed.
    if (mode === "callback-source-ancestor" && underB && args[2] === s) return "ancestor";
    if (mode === "callback-interrupted" && underB) { probed = true; return "unknown"; }
    return ancestry(...args);
  });
  if (mode === "detail-400") api.failStateWhen(claim.run_id, b => b.recovery_detail !== undefined, { httpStatus: 400 });
  // The api rolled back past the evidence fields: the strict decoder refuses the body that carries them, once.
  if (options.failEvidenceWith === "uncertain") {
    // The client's own shape for "an ambiguous send, then a decode refusal, then a decode refusal" (client-retained-evidence-strip.test.ts):
    // the evidence-bearing report is unresolved, and the plain report is then refused as well.
    const realReport = client.reportState.bind(client);
    t.mock.method(client, "reportState", async (...args: Parameters<typeof realReport>) => {
      const body = args[1] as unknown as Record<string, unknown>;
      if (body.recovery_cause === "retained_recovery_adoption_failed" && body.recovery_detail_reason !== undefined)
        throw new Error("retained recovery park outcome uncertain", { cause: new RequestError("POST", "/state", 400, JSON.stringify({ error: "invalid request body" })) });
      if (body.recovery_cause === "retained_recovery_adoption_failed")
        throw new RequestError("POST", "/state", 400, JSON.stringify({ error: "invalid request body" }));
      return realReport(...args);
    });
  }
  if (options.failEvidenceWith === "decode-once")
    api.failStateWhen(claim.run_id, b => b.recovery_detail_reason !== undefined, { httpStatus: 400, error: "invalid request body" });
  try {
    await runner.execute(claim);
    if (mode === "deadline-rewrite") t.mock.restoreAll();
    return {
      parks: api.states.filter(x => x.runId === claim.run_id && x.body.status === "recovery_wait").map(x => x.body as unknown as Record<string, unknown>),
      reported: api.states.filter(x => x.runId === claim.run_id).map(x => String(x.body.status)),
      models, logs, classifierCalls, custody, wire: api.stateWire.filter(x => x.runId === claim.run_id).map(x => x.body as unknown as Record<string, unknown>),
      runId: claim.run_id, bare, branch, q, s, base, historical, originBefore, journal: () => JSON.parse(journalRaw()),
      raw: journalRaw, coldBefore, flight,
      origin: () => ({ all: command(fx.originPath, "rev-list", "--all"), main: command(fx.originPath, "rev-parse", "refs/heads/main") }),
      clonePath: clone.path,
    };
  } finally { runner.shutdown(); }
}

let counter = 4300;

/** The archive api of issue #1995's live-recovery harness: accepts the first bundle, refuses the next with a transient 503. */
class UploadClient {
  uploads = 0; failAll = false; releases = 0; failed = 0;
  async reserveRecoveryCapture() { return { capture_id: "server-capture-1", state: "preparing" as const }; }
  async getRecoveryCaptureStatus(_run: string, captureId: string) { return { capture_id: captureId, state: "preparing" as const, manifest_bound: false }; }
  async uploadRecoveryBundle(_run: string, captureId: string, _manifest: unknown, bundle: AsyncIterable<unknown>) {
    for await (const _chunk of bundle) { /* drain */ }
    this.uploads++;
    if (this.failAll) { this.failed++; throw new RequestError("POST", "/archives/x/upload", 503, JSON.stringify({ error: "msg", reason: "busy" })); }
    return { capture_id: captureId, state: "available" as const, manifest_bound: true };
  }
  async releaseRecoveryCustody(runId: string) { this.releases++; return { run_id: runId, released: true, holds_released: 1 }; }
  hasFeature(feature: string) { return feature === "recovery_inventory_v1"; }
  /** One open inventory-guarded hold for the successor's generation: the runner's retained capture is the guarded kind. */
  async listRecoveryHolds(runId: string) {
    return { run_id: runId, holds: [{ hold_id: "11111111-1111-4111-8111-111111111111", generation: 2, inventory_guarded: true, has_available_capture: false }] };
  }
}

for (const [mode, expected] of [
  ["active", "secret_remediation_active"],
  ["git-unknown", "remediation_proof_unknown"],
  ["callback-finding", "secret_remediation_active"],
  ["callback-untrusted", "remediation_proof_unknown"],
  ["callback-unknown", "remediation_proof_unknown"],
] as const) {
  test("adoption refusal parks with the closed-set detail: " + mode, async t => {
    const r = await drive(t, mode, counter++);
    assert.equal(r.models, 0, "no model turn, no adoption");
    // The park is reported twice under one deadline (a replay), byte-identical.
    assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
    for (const park of r.parks) {
      assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
      assert.equal(park.recovery_detail, expected);
      assert.equal(park.claim_generation, 2);
      assert.equal(JSON.stringify(park), JSON.stringify(r.parks[0]));
    }
    // Custody retained: the blocked journal, the capture pin and the predecessor clone survive the park.
    const journal = r.journal();
    assert.equal(journal.recovery.stage, "blocked");
    assert.equal(journal.recovery.blocker, "adoption_failed");
    assert.ok(journal.recovery.restoreTip, "a verified local restore point was recorded before the park");
    assert.equal(command(r.bare, "rev-parse", `refs/uzi-recovery-episode/${journal.runId}/${journal.recovery.restoreTip}`), journal.recovery.restoreTip);
    assert.ok(fs.existsSync(r.clonePath));
    // Nothing reached the origin: the flagged commit is not published and its branch is unchanged.
    const origin = r.origin();
    assert.equal(origin.main, r.originBefore);
    assert.ok(!origin.all.split("\n").includes(r.q), "the flagged commit never reached the origin");
    assert.ok(!origin.all.split("\n").includes(r.s), "the refused source never reached the origin");
    assert.equal(command(fx.originPath, "for-each-ref", "refs/heads/" + r.branch), "", "no agent branch was published");
  });
}

for (const [mode, expected] of [
  ["cold", "secret_remediation_active"],
  ["cold-mismatch", undefined],
  ["cold-ownedtip", undefined],
  ["cold-no-record", undefined],
  ["cold-slow", undefined],
  ["cold-throws", undefined],
] as const) {
  test("cold worker rediscovers the refusal class from the journal: " + mode, async t => {
    const r = await drive(t, mode, counter++);
    assert.equal(r.models, 0);
    assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
    for (const park of r.parks) {
      assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
      if (expected) assert.equal(park.recovery_detail, expected);
      else assert.ok(!("recovery_detail" in park), "an unverifiable record carries no class");
    }
    assert.equal(r.classifierCalls, 1, "the claim rediscovered exactly once");
    assert.ok(!r.reported.includes("failed"), "rediscovery never turns the park into a failure: " + JSON.stringify(r.reported));
    if (mode === "cold" || mode === "cold-mismatch") assert.equal(r.raw(), r.coldBefore, "rediscovery wrote no journal content");
  });
}

test("a live adoption after a captured journal classifies in memory and never rediscovers", async t => {
  const r = await drive(t, "captured-journal-live", counter++);
  assert.equal(r.models, 0);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  for (const park of r.parks) {
    assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
    assert.equal(park.recovery_detail, "secret_remediation_active");
  }
  assert.equal(r.classifierCalls, 0, "this flight classified its own refusal");
});

test("an unclassified refusal in this flight is not replaced by a rediscovered class", async t => {
  // The callback's first guard refuses this flight's adoption without a class. Rediscovery (stubbed to answer active)
  // must not run and so cannot label the park with a refusal this flight never saw.
  const r = await drive(t, "callback-guard", counter++);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  assert.ok(r.parks.every(p => p.recovery_cause === "retained_recovery_adoption_failed" && !("recovery_detail" in p)), JSON.stringify(r.parks));
  assert.equal(r.classifierCalls, 0);
});

test("an unknown probe after the iteration deadline fired carries no class", async t => {
  const r = await drive(t, "callback-interrupted", counter++);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  assert.ok(r.parks.every(p => p.recovery_cause === "retained_recovery_adoption_failed" && !("recovery_detail" in p)), JSON.stringify(r.parks));
});

test("an api that 400s the detail-bearing park is retried with the plain body and parks", async t => {
  const r = await drive(t, "detail-400", counter++);
  const detailed = r.wire.filter(b => b.recovery_detail !== undefined);
  assert.equal(detailed.length, 1, "the detail was tried once and refused: " + JSON.stringify(r.wire));
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  assert.ok(r.parks.every(p => p.recovery_cause === "retained_recovery_adoption_failed" && p.claim_generation === 2 &&
    !("recovery_detail" in p)), JSON.stringify(r.parks));
  assert.ok(!r.reported.includes("failed"));
});

test("an upload that failed with the verified bundle local still parks with the detail and keeps custody", async t => {
  const r = await drive(t, "upload-failed", counter++);
  const custody = r.custody!;
  assert.equal(custody.accepted, "uploaded", "the older archive was accepted");
  // The failing upload was met by the runner's own capture (the accepted one was the only success before execute).
  assert.ok(custody.uploads.failed >= 1, "the runner's own capture attempted an upload and it failed");
  // The runner's coordinator holds the generation-2 record its own capture journaled: needs_action, bundle local only.
  const records = await custody.coordinator.inspect(r.runId);
  const record = records.find(x => x.generation === 2 && x.state === "needs_action" && x.bundlePath);
  assert.ok(record, "the runner journaled a local, not-uploaded bundle: " + JSON.stringify(records.map(x => [x.generation, x.state])));
  assert.ok(fs.existsSync(record!.bundlePath!), "the runner's local bundle is on disk");
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  for (const park of r.parks) {
    assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
    assert.equal(park.recovery_detail, "secret_remediation_active");
  }
  assert.equal(custody.uploads.releases, 0, "custody was not released on the runner's client");
  assert.equal(r.models, 0);
  command(r.bare, "bundle", "verify", record!.bundlePath!);
  // The bundle's head is the capture's coverage tip; the retained source tip is reachable from it. Import it into a
  // throwaway copy so the retained bare is never touched.
  const heads = command(r.bare, "bundle", "list-heads", record!.bundlePath!).split("\n").map(l => l.split(" ")[0]!);
  const copy = fs.mkdtempSync(path.join(fx.dataDir, "bundle-check-"));
  try {
    command(copy, "init", "--bare", "-q");
    command(copy, "fetch", "-q", r.bare, "+refs/*:refs/src/*");
    command(copy, "fetch", "-q", record!.bundlePath!, "+refs/*:refs/bundle/*");
    assert.ok(heads.length > 0, "the bundle lists heads");
    assert.ok(heads.some(h => { try { command(copy, "merge-base", "--is-ancestor", r.s, h); return true; } catch { return false; } }),
      "the retained source tip is among the bundle heads or reachable from one");
  } finally { fs.rmSync(copy, { recursive: true, force: true }); }
  assert.ok(fs.existsSync(r.clonePath));
  assert.equal(r.journal().recovery.blocker, "adoption_failed");
});

test("without the api token a cold claim does not even rediscover", async t => {
  const r = await drive(t, "cold-no-token", counter++);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  assert.ok(r.parks.every(p => p.recovery_cause === "retained_recovery_adoption_failed" && !("recovery_detail" in p)));
  assert.equal(r.classifierCalls, 0, "rediscovery is gated on the advertised feature");
});

test("the detail is omitted without the api token; the park itself is unchanged", async t => {
  const plain = await drive(t, "no-token", counter++);
  assert.ok(plain.parks.length >= 1, JSON.stringify({ reported: plain.reported, logs: plain.logs }));
  for (const park of plain.parks) {
    assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
    assert.equal(park.claim_generation, 2);
    assert.ok(!("recovery_detail" in park), "an older api would 400 the unknown field");
  }
});

test("no detail is sent when the final blocker was rewritten to budget exhaustion", async t => {
  const r = await drive(t, "deadline-rewrite", counter++);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  assert.ok(r.parks.every(p => !("recovery_detail" in p)), JSON.stringify(r.parks));
  assert.ok(r.parks.every(p => p.recovery_cause === "retained_recovery_exhausted"), JSON.stringify(r.parks));
});

// ---- issue #4918: the park's display-only evidence (recovery_detail_reason / recovery_detail_finding) ----

const EVIDENCE_KEYS = ["recovery_detail_reason", "recovery_detail_finding"] as const;
const stripEvidence = (body: Record<string, unknown>): Record<string, unknown> => {
  const copy = { ...body };
  for (const key of EVIDENCE_KEYS) delete copy[key];
  return copy;
};
const short = (oid: string): string => oid.slice(0, 12);
type Drive = Awaited<ReturnType<typeof drive>>;
/** The mode, the detail it parks with, the reason the evidence names and the finding record (a function of the run's commits). */
const EVIDENCE_CASES: ReadonlyArray<readonly [Mode, "secret_remediation_active" | "remediation_proof_unknown",
  string, ((r: Drive) => Record<string, unknown>) | undefined]> = [
  // A restricted root still reachable from the owned source, found by git's own classification.
  ["active", "secret_remediation_active", "restricted_root_reachable", r => ({ commit: short(r.q) })],
  ["git-unknown", "remediation_proof_unknown", "proof_unavailable", undefined],
  // Crash fixture A: nothing persisted names this commit; the fresh scan under the bare lock does.
  ["callback-finding-full", "secret_remediation_active", "finding_on_source",
    r => ({ commit: short(r.historical), detector: "gitleaks_rule", rule_id: "generic-api-key", attribution: "detector_commit" })],
  // A finding the validation rejects (no rule id, no attribution) still names the class, never a record.
  ["callback-finding", "secret_remediation_active", "finding_on_source", undefined],
  ["callback-untrusted", "remediation_proof_unknown", "proof_unavailable", undefined],
  ["callback-unknown", "remediation_proof_unknown", "proof_unavailable", undefined],
  // The source is clean; a root is reachable from a related tip the callback also probes.
  ["callback-floor-ancestor", "secret_remediation_active", "restricted_root_on_related_tip", r => ({ commit: short(r.q) })],
  // The clean, trusted rescan reaches the root probes and the probe against the SOURCE itself answers ancestor: the root
  // is reachable from the source, not merely from a related tip.
  ["callback-source-ancestor", "secret_remediation_active", "restricted_root_reachable", r => ({ commit: short(r.q) })],
  // Crash fixture B: the journal is captured and not blocked, the flagged commit is persisted: this flight classifies it live.
  ["captured-journal-live", "secret_remediation_active", "restricted_root_reachable", r => ({ commit: short(r.q) })],
  // Crash fixture C: a blocked journal satisfying the whole rediscovery gate.
  ["cold", "secret_remediation_active", "restricted_root_reachable", r => ({ commit: short(r.q) })],
];

for (const [mode, detail, reason, finding] of EVIDENCE_CASES) {
  test("the adoption park carries the evidence when the api advertised it: " + mode, async t => {
    const r = await drive(t, mode, counter++, { evidence: true });
    assert.equal(r.models, 0);
    assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
    for (const park of r.parks) {
      assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
      assert.equal(park.recovery_detail, detail);
      assert.equal(park.recovery_detail_reason, reason);
      if (finding) assert.deepEqual(park.recovery_detail_finding, finding(r));
      else assert.ok(!("recovery_detail_finding" in park), JSON.stringify(park));
      // No path, no matched text and no full commit id reaches the wire.
      const text = JSON.stringify(park);
      assert.ok(!text.includes(SECRET_PATH), "no path on the wire");
      for (const full of [r.q, r.historical, r.s]) assert.ok(!text.includes(full), "only 12 hex characters of a commit reach the wire");
    }
    if (mode === "captured-journal-live") assert.equal(r.classifierCalls, 0, "this flight classified its own refusal");
    if (mode === "cold") assert.equal(r.classifierCalls, 1, "the claim rediscovered the class and the root exactly once");
  });
}

/** The evidence runs' park bodies and report sequences, kept for the paired detail-only runs below (one drive per test). */
const sequence = (d: Drive) => d.wire.map(b => [b.status, b.recovery_cause, b.recovery_detail, b.claim_generation]);
const evidenceRuns = new Map<Mode, { parks: string[]; sequence: unknown[] }>();

for (const mode of ["callback-finding-full", "active", "cold", "callback-unknown"] as const) {
  test("control run with the evidence feature, kept for the detail-only comparison: " + mode, async t => {
    const rich = await drive(t, mode, counter++, { evidence: true });
    assert.ok(rich.parks.length >= 1 && rich.parks.every(p => p.recovery_detail_reason !== undefined), JSON.stringify(rich.parks));
    evidenceRuns.set(mode, { parks: rich.parks.map(p => JSON.stringify(stripEvidence(p))), sequence: sequence(rich) });
  });

  test("without the evidence feature the park body is exactly the detail-only body, with the same report sequence: " + mode, async t => {
    const plain = await drive(t, mode, counter++);
    assert.ok(plain.parks.length >= 1, JSON.stringify({ reported: plain.reported, logs: plain.logs }));
    for (const park of plain.parks) {
      for (const key of EVIDENCE_KEYS) assert.ok(!(key in park), key + " is never sent to an api that did not advertise it");
      assert.ok(park.recovery_detail !== undefined, "the detail itself is unchanged");
    }
    const rich = evidenceRuns.get(mode);
    assert.ok(rich, "the control run above ran first");
    assert.deepEqual(plain.parks.map(p => JSON.stringify(p)), rich.parks,
      "the evidence run's body is the plain body plus the two fields, byte for byte");
    assert.deepEqual(sequence(plain), rich.sequence, "the same reports in the same order");
  });
}

for (const mode of ["callback-guard", "callback-interrupted", "cold-mismatch", "cold-ownedtip", "cold-no-record", "cold-throws"] as const) {
  test("an unclassifiable or unverifiable refusal sends no evidence even to an api that advertised it: " + mode, async t => {
    const r = await drive(t, mode, counter++, { evidence: true });
    assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
    for (const park of r.parks) {
      assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
      for (const key of EVIDENCE_KEYS) assert.ok(!(key in park), JSON.stringify(park));
    }
  });
}

test("a detail the api never advertised carries no evidence even when the evidence feature is advertised", async t => {
  const r = await drive(t, "cold-no-token", counter++, { evidence: true });
  assert.ok(r.parks.length >= 1);
  assert.ok(r.parks.every(p => !("recovery_detail" in p) && !EVIDENCE_KEYS.some(k => k in p)), JSON.stringify(r.parks));
});

test("an api that refuses the evidence fields is re-sent the same park with its detail and without the evidence", async t => {
  const r = await drive(t, "active", counter++, { evidence: true, failEvidenceWith: "decode-once" });
  const evidenceBodies = r.wire.filter(b => b.recovery_detail_reason !== undefined);
  assert.equal(evidenceBodies.length, 1, "the evidence was tried once and refused, then stopped for this registration: " + JSON.stringify(r.wire));
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  for (const park of r.parks) {
    assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
    assert.equal(park.recovery_detail, "secret_remediation_active", "the detail survives the strip");
    assert.equal(park.claim_generation, 2, "so does the fence");
    for (const key of EVIDENCE_KEYS) assert.ok(!(key in park), JSON.stringify(park));
  }
  assert.ok(!r.reported.includes("failed"));
});

test("an api that refuses the detail-bearing park gets a fallback body with neither the detail nor any evidence", async t => {
  const r = await drive(t, "detail-400", counter++, { evidence: true });
  const detailed = r.wire.filter(b => b.recovery_detail !== undefined);
  assert.equal(detailed.length, 1, "the detailed body, with its evidence, was tried once and refused: " + JSON.stringify(r.wire));
  assert.equal(detailed[0]!.recovery_detail_reason, "restricted_root_reachable", "the refused body did carry the evidence");
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  for (const park of r.parks) {
    assert.equal(park.recovery_cause, "retained_recovery_adoption_failed");
    assert.equal(park.claim_generation, 2);
    for (const key of ["recovery_detail", ...EVIDENCE_KEYS]) assert.ok(!(key in park), key + " rode only the detailed body: " + JSON.stringify(park));
  }
});

test("an unresolved evidence send followed by two decode refusals stops the retained recovery, never a generic failure", async t => {
  const r = await drive(t, "active", counter++, { evidence: true, failEvidenceWith: "uncertain" });
  assert.equal(r.models, 0);
  assert.equal(r.parks.length, 0, "no park was confirmed: " + JSON.stringify(r.parks));
  assert.ok(!r.reported.includes("failed"), "a RetainedRecoveryStop, not a failure report: " + JSON.stringify(r.reported));
  assert.equal(r.journal().recovery.blocker, "adoption_failed", "custody and the blocked journal are retained");
});

test("LEAK: a real scanner finding in the adoption callback parks with the detector and commit, no token or path byte anywhere", async t => {
  const r = await drive(t, "callback-gitleaks", counter++, { evidence: true });
  assert.equal(r.models, 0);
  assert.ok(r.parks.length >= 1, JSON.stringify({ reported: r.reported, logs: r.logs }));
  for (const park of r.parks) {
    assert.equal(park.recovery_detail, "secret_remediation_active");
    assert.equal(park.recovery_detail_reason, "finding_on_source");
    const finding = park.recovery_detail_finding as Record<string, unknown>;
    assert.equal(finding.commit, short(r.historical));
    assert.equal(finding.detector, "gitleaks_rule");
    assert.match(String(finding.rule_id), /^[a-z0-9-]+$/);
    assert.equal(finding.attribution, "detector_commit");
  }
  // The callback's finding is persisted after Git releases the bare lock: one run log line, named for the callback.
  const persisted = (r.logs.lines as Array<Record<string, any>>).filter(l => l.msg === "remediation flagged commits persisted");
  assert.ok(persisted.some(l => l.call_site === "adoption_callback" && l.findings[0]?.commit12 === short(r.historical)), JSON.stringify(persisted));
  const everything = JSON.stringify({ parks: r.parks, wire: r.wire, logs: r.logs.lines });
  assert.ok(!everything.includes(TOKEN), "no token byte");
  assert.ok(!everything.includes(TOKEN_FILE) && !everything.includes(".env"), "no path byte");
});
