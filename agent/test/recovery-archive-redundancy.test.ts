import { NO_SCAN_NEEDLES } from "./run-env-test-support.js";
import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash, createHmac } from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { nullLogger, recordingLogger, testGitCacheOptions, noProofReseed } from "./helpers.js";
import { MaintenanceBudget } from "../src/maintenance-budget.js";
import { GitCache, type FetchAgentBranchOptions, type OwedCandidate, type PositiveOwedCandidateContext, type RecoveryCoverageClaim } from "../src/git.js";
import { RecoveryCoordinator, canonicalJson, type RecoveryRecord } from "../src/recovery.js";
import type { CompletedPublicationReceipt, RecoveryArchiveRedundancyRequest, RecoveryArchiveRedundancyResponse } from "../src/protocol.js";

// Issue #2625 M2: the worker reads a redundancy claim from a real coverage aggregate (parity with
// fixtures/recovery-archive-redundancy/vectors.json, which the api verifies byte for byte) and
// submits it after the cleanup journal lock is released, without ever gating the cleanup.

const GIT_ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" };
const BRANCH = "agent/issue-2625";
const RUN = "26252625-1111-2222-3333-444444444444";

interface VecObject { sha: string; round: number; batch: number; parents: string[]; bodyBase64: string }
interface VecCase {
  name: string; roots: string[]; currentSha: string; tree: string; digest: string; sourceSha: string;
  aggregateObjects: VecObject[]; currentObject: VecObject;
  witnessObject?: { sha: string; bodyBase64: string; tree: string };
}
const vectors = new Map<string, VecCase>(
  (JSON.parse(fs.readFileSync(new URL("../../fixtures/recovery-archive-redundancy/vectors.json", import.meta.url), "utf8")) as
    { cases: VecCase[] }).cases.map(c => [c.name, c]));
const vector = (name: string): VecCase => vectors.get(name)!;
const decode = (b64: string): string => Buffer.from(b64, "base64").toString("utf8");

function gitIn(dir: string, args: string[], env: NodeJS.ProcessEnv = {}, input?: string): string {
  return execFileSync("git", ["-C", dir, ...args], {
    encoding: "utf8", env: { ...GIT_ENV, ...env }, ...(input === undefined ? {} : { input }),
  }).trim();
}

// ---- real-git fixture ----

let fx: Fixture;
let cache: GitCache;
let bare: string;
let context: PositiveOwedCandidateContext;

beforeEach(async () => {
  fx = makeFixture();
  cache = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
  bare = await cache.ensureClone(fx.originPath);
  const base = gitIn(bare, ["rev-parse", "refs/remotes/origin/main"]);
  const clone = (await cache.runnerCloneForBranch(bare, BRANCH, "issue-2625", noProofReseed, RUN)).path;
  const opts: FetchAgentBranchOptions = { context: { runId: RUN, generation: 1, branch: BRANCH, kind: "issue", barePath: bare,
    defaultIdentity: { ref: "refs/remotes/origin/main", sha: base } } };
  const tree = gitIn(clone, ["rev-parse", `${base}^{tree}`]);
  const sha = gitIn(clone, ["-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit-tree", tree, "-p", base, "-m", "source"]);
  gitIn(clone, ["update-ref", `refs/heads/${BRANCH}`, sha]);
  assert.equal((await cache.fetchAgentBranch(bare, clone, BRANCH, RUN, opts)).kind, "updated");
  context = opts.context as PositiveOwedCandidateContext;
});
afterEach(() => fx.cleanup());

/** A commit in the bare repo with the fixture identity; the tree holds one file named by `treeLabel`. */
function tree(label: string): string {
  const blob = gitIn(bare, ["hash-object", "-w", "--stdin"], {}, label + "\n");
  return gitIn(bare, ["mktree"], {}, `100644 blob ${blob}\tf\n`);
}
function commit(treeSha: string, parents: string[], message: string, date = 1578096000): string {
  const args = ["commit-tree", treeSha, "-m", message];
  for (const p of parents) args.push("-p", p);
  return gitIn(bare, args, {
    GIT_AUTHOR_NAME: "Fixture Author", GIT_AUTHOR_EMAIL: "fixture@example.invalid", GIT_AUTHOR_DATE: `${date} +0000`,
    GIT_COMMITTER_NAME: "Fixture Author", GIT_COMMITTER_EMAIL: "fixture@example.invalid", GIT_COMMITTER_DATE: `${date} +0000`,
  });
}
const b64Body = (sha: string): string =>
  execFileSync("git", ["-C", bare, "cat-file", "commit", sha], { env: GIT_ENV }).toString("base64");

/** The history the vectors were built from: c1 <- c2 <- c3 (linear), plus wip commits per case. */
function history() {
  const [t1, t2, t3] = [tree("t1"), tree("t2"), tree("t3")] as [string, string, string];
  const c1 = commit(t1, [], "c1", 1577836800);
  const c2 = commit(t2, [c1], "c2", 1577923200);
  const c3 = commit(t3, [c2], "c3");
  return { c1, c2, c3, t3 };
}

/** Rewrite every sha of `text` to its role in the vector, then sort `parent` lines like git's sorted heads. */
function normalized(body: string, roles: Map<string, string>): string {
  const mapped = body.replace(/\b[0-9a-f]{40}\b|\b[0-9a-f]{64}\b/g, h => roles.get(h) ?? h);
  const lines = mapped.split("\n");
  const first = lines.findIndex(l => l.startsWith("parent "));
  if (first < 0) return mapped;
  let last = first;
  while (lines[last + 1]?.startsWith("parent ")) last++;
  lines.splice(first, last - first + 1, ...lines.slice(first, last + 1).sort());
  return lines.join("\n");
}

async function coverageClaim(roots: string[], current: string, witnessHead?: string): Promise<{
  claim: RecoveryCoverageClaim | undefined; cov: Awaited<ReturnType<GitCache["buildRecoveryCoverage"]>>;
}> {
  const cov = await cache.buildRecoveryCoverage(bare, context, roots, current);
  const claim = await cache.readRecoveryCoverageClaim(bare, {
    sourceSha: cov.sha, fingerprint: cov.fingerprint, roots: cov.originalShas, currentSha: current,
    ...(witnessHead === undefined ? {} : { witnessHead }),
  });
  return { claim, cov };
}

describe("readRecoveryCoverageClaim parity with vectors.json (real git)", () => {
  it("small: aggregate and current bodies equal the vector modulo object ids", async () => {
    const v = vector("small");
    const { c1, c2, c3, t3 } = history();
    const { claim, cov } = await coverageClaim([c1, c2], c3);
    assert.ok(claim);
    const c2v = decode(v.currentObject.bodyBase64).match(/^parent (\w+)$/m)![1]!;
    const c1v = v.roots.find(r => r !== c2v)!;
    const roles = new Map([[c1, c1v], [c2, c2v], [c3, v.currentSha], [t3, v.tree], [cov.fingerprint, v.digest], [cov.sha, v.sourceSha]]);
    assert.equal(claim.tree, t3);
    assert.equal(claim.coverageDigest, cov.fingerprint);
    assert.deepEqual(claim.roots, [c1, c2].sort());
    assert.equal(claim.aggregateObjects.length, 1);
    assert.equal(normalized(decode(claim.aggregateObjects[0]!), roles), decode(v.aggregateObjects[0]!.bodyBase64));
    assert.equal(normalized(decode(claim.currentObject), roles), decode(v.currentObject.bodyBase64));
    assert.equal(claim.witnessObject, undefined);
    assert.equal(createHash("sha256").update(JSON.stringify({ roots: claim.roots, currentSha: c3, tree: t3 })).digest("hex"), claim.coverageDigest);
  });

  it("two_rounds: 32+8 round-0 batches then one round-1 commit, in vector order", async () => {
    const v = vector("two_rounds");
    const shared = tree("tr");
    const roots: string[] = [];
    for (let i = 0; i < v.roots.length; i++) roots.push(commit(shared, [], `r${i}`, 1577836800 + i));
    const current = commit(tree("tip"), [roots[0]!], "tip", 1579132800);
    const { claim } = await coverageClaim(roots, current);
    assert.ok(claim);
    assert.equal(claim.aggregateObjects.length, v.aggregateObjects.length);
    const shape = (b64: string) => {
      const text = decode(b64);
      return [text.match(/round (\d+) batch (\d+)\n$/)!.slice(1).join("/"), (text.match(/^parent /gm) ?? []).length];
    };
    assert.deepEqual(claim.aggregateObjects.map(shape), v.aggregateObjects.map(o => [`${o.round}/${o.batch}`, o.parents.length]));
    assert.equal(normalizedMessage(claim.currentObject), normalizedMessage(v.currentObject.bodyBase64));
  });

  for (const name of ["wip", "wip_unrooted_parent"] as const) {
    it(`${name}: aggregate and current bodies equal the vector modulo object ids`, async () => {
      const v = vector(name);
      const { c1, c2, c3 } = history();
      const wip = name === "wip";
      const wipTree = tree("wip-" + name);
      const date = wip ? 1579219200 : 1579392000;
      const message = wip ? "wip(park): work in progress" : "wip(park): second work in progress";
      const current = commit(wipTree, [wip ? c3 : c2], message, date);
      const roots = wip ? [c1, c3] : [c1];
      const { claim, cov } = await coverageClaim(roots, current);
      assert.ok(claim);
      const parent = decode(v.currentObject.bodyBase64).match(/^parent (\w+)$/m)![1]!;
      const c1v = v.roots.find(r => r !== parent)!;
      const roles = new Map<string, string>([[c1, wip ? c1v : v.roots[0]!], [current, v.currentSha], [wipTree, v.tree],
        [cov.fingerprint, v.digest], [cov.sha, v.sourceSha]]);
      if (wip) { roles.set(c3, parent); roles.set(c2, decode(v.witnessObject!.bodyBase64).match(/^parent (\w+)$/m)![1]!); }
      else roles.set(c2, parent);
      assert.equal(normalized(decode(claim.aggregateObjects[0]!), roles), decode(v.aggregateObjects[0]!.bodyBase64));
      assert.equal(normalized(decode(claim.currentObject), roles), decode(v.currentObject.bodyBase64));
    });
  }
});

function normalizedMessage(b64: string): string { return decode(b64).split("\n\n")[1]!; }

describe("readRecoveryCoverageClaim", () => {
  it("is read-only: no refs and no objects are written", async () => {
    const { c1, c2, c3 } = history();
    const cov = await cache.buildRecoveryCoverage(bare, context, [c1, c2], c3);
    const snapshot = () => [gitIn(bare, ["for-each-ref"]), gitIn(bare, ["cat-file", "--batch-all-objects", "--batch-check"])].join("\n--\n");
    const before = snapshot();
    const claim = await cache.readRecoveryCoverageClaim(bare, { sourceSha: cov.sha, fingerprint: cov.fingerprint, roots: cov.originalShas, currentSha: c3 });
    assert.ok(claim);
    assert.equal(snapshot(), before);
  });

  it("carries the raw git bytes of the aggregate and the current commit", async () => {
    const { c1, c2, c3 } = history();
    const cov = await cache.buildRecoveryCoverage(bare, context, [c1, c2], c3);
    const claim = await cache.readRecoveryCoverageClaim(bare, { sourceSha: cov.sha, fingerprint: cov.fingerprint, roots: cov.originalShas, currentSha: c3 });
    assert.equal(claim!.aggregateObjects[0], b64Body(cov.sha));
    assert.equal(claim!.currentObject, b64Body(c3));
  });

  it("no claim when the fingerprint, roots, source or current do not agree", async () => {
    const { c1, c2, c3 } = history();
    const cov = await cache.buildRecoveryCoverage(bare, context, [c1, c2], c3);
    const ok = { sourceSha: cov.sha, fingerprint: cov.fingerprint, roots: cov.originalShas, currentSha: c3 };
    const read = (o: Partial<typeof ok>) => cache.readRecoveryCoverageClaim(bare, { ...ok, ...o });
    assert.ok(await read({}));
    assert.equal(await read({ fingerprint: "e".repeat(64) }), undefined);
    assert.equal(await read({ roots: [c1] }), undefined);
    assert.equal(await read({ roots: [...ok.roots].reverse() }), undefined, "unsorted roots");
    assert.equal(await read({ sourceSha: c3 }), undefined, "source that is not an aggregate");
    assert.equal(await read({ sourceSha: "9".repeat(40) }), undefined);
    assert.equal(await read({ currentSha: c2 }), undefined);
  });

  it("no claim above the 64-head cap", async () => {
    const shared = tree("cap");
    const roots = Array.from({ length: 65 }, (_, i) => commit(shared, [], `cap${i}`, 1577836800 + i)).sort();
    const current = commit(tree("capcur"), [roots[0]!], "cur");
    assert.equal(await cache.readRecoveryCoverageClaim(bare, { sourceSha: current, fingerprint: "a".repeat(64), roots, currentSha: current }), undefined);
    const sixtyThree = roots.slice(0, 63);
    const { claim } = await coverageClaim(sixtyThree, current);
    assert.ok(claim, "63 roots + current is exactly 64 heads");
  });

  describe("witness", () => {
    it("is attached only when the witness has the tree and covers every parent of the current commit", async () => {
      const { c1, c3 } = history();
      const wipTree = tree("w");
      const wip = commit(wipTree, [c3], "wip(park): w", 1579219200);
      const witness = commit(wipTree, [c3], "published rewrite", 1579305600);
      const { claim } = await coverageClaim([c1, c3], wip, witness);
      assert.ok(claim);
      assert.equal(claim.witnessObject, b64Body(witness));
    });

    it("is omitted when the current commit is already an ancestor of the witness head", async () => {
      const { c1, c2, c3 } = history();
      const later = commit(tree("later"), [c3], "later", 1579305600);
      const { claim } = await coverageClaim([c1, c2], c3, later);
      assert.ok(claim);
      assert.equal(claim.witnessObject, undefined);
      const { claim: same } = await coverageClaim([c1, c2], c3, c3);
      assert.equal(same!.witnessObject, undefined);
    });

    it("makes the whole claim vanish when the tree differs, a parent is uncovered or the head is unknown", async () => {
      const { c1, c2, c3 } = history();
      const wipTree = tree("w2");
      const wip = commit(wipTree, [c3], "wip(park): w2", 1579219200);
      const wrongTree = commit(tree("other"), [c3], "wrong tree", 1579305600);
      const uncovered = commit(wipTree, [c2], "does not contain the parent", 1579305600);
      assert.equal((await coverageClaim([c1, c3], wip, wrongTree)).claim, undefined);
      assert.equal((await coverageClaim([c1, c3], wip, uncovered)).claim, undefined);
      assert.equal((await coverageClaim([c1, c3], wip, "7".repeat(40))).claim, undefined);
    });
  });
});

// ---- coordinator: build under the lock, submit after it, never gate the cleanup ----

const H = "a".repeat(40);
const EMPTY_DIGEST = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
const FEATURE = "recovery_archive_redundancy_v1";
const TOKEN = "local-worker-fixture";
const FINAL_HEAD = "f".repeat(40);

const receipt = (generation: number): CompletedPublicationReceipt => ({
  hold_id: "11111111-1111-4111-8111-111111111111", run_id: "22222222-2222-4222-8222-222222222222",
  owner_id: "33333333-3333-4333-8333-333333333333", worker_id: "44444444-4444-4444-8444-444444444444", generation,
  final_head: FINAL_HEAD, repo_id: "55555555-5555-4555-8555-555555555555",
  connection_id: "66666666-6666-4666-8666-666666666666", project_id: 7, forge_type: "github",
  base_url: "https://example.invalid", branch: "task", mr_iid: 3, observed_branch_head: FINAL_HEAD,
});

function controlledRedundancyTimer() {
  let fire: (() => void) | undefined;
  let disposed = false;
  let fired = false;
  return {
    schedule(callback: () => void, ms: number) {
      assert.equal(ms, 30_000, "the production deadline value is unchanged");
      fire = callback;
      disposed = false;
      fired = false;
      return () => { disposed = true; };
    },
    fire() {
      assert.ok(fire, "cleanup scheduled its deadline");
      assert.equal(disposed, false, "the deadline is still armed");
      fired = true;
      fire();
    },
    get disposed() { return disposed; },
    get fired() { return fired; },
  };
}

function observedEvent() {
  let resolve!: () => void;
  const promise = new Promise<void>(done => { resolve = done; });
  return { promise, resolve };
}

/** Failure watchdog only; successful tests advance through observed events, never elapsed time. */
async function bounded<T>(work: Promise<T>, event: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([work, new Promise<never>((_resolve, reject) => {
      timer = setTimeout(() => reject(new Error(`timed out waiting for ${event}`)), 3_000);
    })]);
  } finally { clearTimeout(timer); }
}

async function harness(opts: { features?: string[]; redundancyTimer?: (fire: () => void, ms: number) => () => void;
  onCompletionSourceForgotten?: () => void;
  onCompletionGenerationForgotten?: (runId: string, generation: number) => void;
  /** Production wires an authority scope; `full` carries a retirement scope whose `inspect` must never be reached. */
  authority?: "full" | "no-retirement"; now?: () => number; log?: ReturnType<typeof nullLogger> } = {}) {
  const root = await fsp.mkdtemp(path.join(os.tmpdir(), "redundancy-"));
  await fsp.chmod(root, 0o700);
  const runId = "22222222-2222-4222-8222-222222222222";
  const barePath = path.join(root, "repo.git");
  const ctx: PositiveOwedCandidateContext = { runId, generation: 7, kind: "issue", branch: "task", barePath,
    defaultIdentity: { ref: "refs/remotes/origin/main", sha: "d".repeat(40) } };
  const state = {
    features: new Set(["recovery_inventory_v1", ...(opts.features ?? [FEATURE])]),
    releaseError: undefined as Error | undefined,
    cleanup: "removed" as "removed" | "retained",
    cleanupCalls: 0,
    pendingReport: false,
    executing: false,
    inspectCalls: 0,
    claimResult: "ok" as "ok" | "none" | "throw" | "hang",
    claimReads: [] as Array<Record<string, unknown>>,
    claimStarted: undefined as (() => void) | undefined,
    // when set, the claim read takes this long (a slow repo read)
    claimDelayMs: undefined as number | undefined,
    // behaviour of the redundancy RPC
    prove: async (): Promise<RecoveryArchiveRedundancyResponse> => ({ capture_id: "", outcome: "retained", reason: "not_ancestor" }),
    // when set, called synchronously from the client method before any await (a client
    // that aborts the caller in its synchronous part)
    syncProve: undefined as ((signal?: AbortSignal) => Promise<RecoveryArchiveRedundancyResponse>) | undefined,
    proveCalls: [] as Array<{ runId: string; captureId: string; req: RecoveryArchiveRedundancyRequest; signal?: AbortSignal;
      lockFree: boolean; cleanupCallsAtSend: number }>,
  };
  const captures = new Map<string, { id: string; request: { source_sha: string; coverage_digest: string }; manifest?: { checksum: string; byte_size: number } }>();
  const client = {
    hasFeature: (f: string) => state.features.has(f),
    getRunOwnership: async () => ({ status: "completed", claim_generation: 7, inventory_guarded: true }),
    listRecoveryHolds: async () => ({ run_id: runId, holds: [{ hold_id: "h7", generation: 7, inventory_guarded: true, has_available_capture: false }] }),
    reserveRecoveryCapture: async (_run: string, request: { idempotency_key: string; source_sha: string; coverage_digest: string }) => {
      let c = captures.get(request.idempotency_key);
      if (!c) { c = { id: "server-" + (captures.size + 1), request }; captures.set(request.idempotency_key, c); }
      return { capture_id: c.id, state: "preparing" };
    },
    getRecoveryCaptureStatus: async (_run: string, id: string) => {
      const c = [...captures.values()].find(x => x.id === id)!;
      return { capture_id: id, state: c.manifest ? "available" : "preparing", manifest_bound: !!c.manifest,
        checksum: c.manifest?.checksum, byte_size: c.manifest?.byte_size, expires_at: "2099-01-01T00:00:00Z" };
    },
    uploadRecoveryBundle: async (_run: string, id: string, m: { checksum: string; byte_size: number }, stream: AsyncIterable<unknown>) => {
      for await (const chunk of stream) assert.ok(chunk);
      [...captures.values()].find(x => x.id === id)!.manifest = structuredClone(m);
      return { capture_id: id, state: "available", manifest_bound: true };
    },
    releaseRecoveryCustody: async (_run: string, generation: number) => {
      if (state.releaseError) throw state.releaseError;
      return { run_id: runId, generation, released: true, holds_released: 1 };
    },
    proveRecoveryArchiveRedundancy: (run: string, captureId: string, req: RecoveryArchiveRedundancyRequest, signal?: AbortSignal): Promise<RecoveryArchiveRedundancyResponse> => {
      if (state.syncProve) {
        state.proveCalls.push({ runId: run, captureId, req, ...(signal ? { signal } : {}), lockFree: true, cleanupCallsAtSend: state.cleanupCalls });
        return state.syncProve(signal);
      }
      return (async () => {
        state.proveCalls.push({ runId: run, captureId, req, ...(signal ? { signal } : {}), lockFree: await journalLockFree(), cleanupCallsAtSend: state.cleanupCalls });
        return { ...(await state.prove()), capture_id: captureId };
      })();
    },
  };
  const cloneClaim: RecoveryCoverageClaim = {
    coverageDigest: "", roots: [H], currentSha: H, tree: "1".repeat(40),
    aggregateObjects: [Buffer.from("aggregate body").toString("base64")], currentObject: Buffer.from("current body").toString("base64"),
  };
  const git = {
    recoverySettlementRoot: path.join(root, "settlement"),
    deleteRecoveryPin: async () => undefined,
    readInventoryCloneHeads: async () => ({ kind: "verified", heads: [], clones: [], foreignOwners: [] }),
    ancestry: async () => "ancestor",
    enumerateOwedCandidates: async () => [{ sha: H, pinRef: "refs/owed/a", contexts: [structuredClone(ctx)] }] as OwedCandidate[],
    discoverOwedCandidates: async () => [{ context: ctx, candidates: [{ sha: H, pinRef: "refs/owed/a", contexts: [structuredClone(ctx)] }] }],
    resolveRecoveryBareDir: async () => barePath,
    buildRecoveryCoverage: async (_b: string, _c: unknown, roots: string[], currentSha: string) => {
      const fingerprint = createHash("sha256").update(JSON.stringify({ roots: [...roots].sort(), currentSha })).digest("hex");
      return { sha: fingerprint.slice(0, 40), fingerprint };
    },
    fetchDefaultTip: async () => { throw new Error("guarded capture must be credential free"); },
    produceRecoveryBundle: async (_b: string, o: { outPath: string; sourceSha: string }) => {
      const pack = Buffer.concat([Buffer.from("PACK"), Buffer.from([0, 0, 0, 2, 0, 0, 0, 0])]);
      const bytes = Buffer.concat([Buffer.from(`# v2 git bundle\n${o.sourceSha} refs/heads/recovered-source\n\n`), pack, createHash("sha1").update(pack).digest()]);
      await fsp.writeFile(o.outPath, bytes);
      return { bundlePath: o.outPath, byteSize: bytes.length, checksum: createHash("sha256").update(bytes).digest("hex"),
        chunkCount: 1, prerequisiteShas: [], selfContained: true, alreadyPublished: false };
    },
  };
  const authority = opts.authority === undefined ? undefined : {
    withTransaction: async (fn: (tx: never) => Promise<unknown>) => fn(undefined as never),
    ...(opts.authority === "no-retirement" ? {} : { retirement: {
      inspect: async () => { state.inspectCalls++; throw new Error("authority inspect must not run for a legacy source"); },
      enter: async () => { throw new Error("authority enter must not run"); },
    } }),
  };
  const hooks = { ...(opts.redundancyTimer === undefined ? {} : { redundancyTimer: opts.redundancyTimer }),
    ...(opts.now === undefined ? {} : { now: opts.now }) };
  const wiring = {
    readCompletionSourceFence: async () => undefined,
    cleanupRecoveryGeneration: async (...args: unknown[]) => {
      state.cleanupCalls++;
      return args[7] === "completion-check" ? "verified" : state.cleanup;
    },
    readRecoveryCoverageClaim: async (_b: string, o: Record<string, unknown>) => {
      state.claimReads.push(o);
      state.claimStarted?.();
      if (state.claimDelayMs) await new Promise(r => setTimeout(r, state.claimDelayMs));
      if (state.claimResult === "throw") throw new Error("read failed");
      if (state.claimResult === "hang") return new Promise<RecoveryCoverageClaim | undefined>(() => undefined);
      return state.claimResult === "none" ? undefined : { ...cloneClaim, coverageDigest: o.fingerprint as string };
    },
  };
  const make = () => new RecoveryCoordinator({ ...NO_SCAN_NEEDLES,
    recoveryRoot: path.join(root, "journal"), workerToken: TOKEN, log: opts.log ?? nullLogger(), client: client as never, git: git as never,
    ...(authority === undefined ? {} : { authority: authority as never }),
    withCompletionSourceBoundary: async (_s, action) => { await action(() => true); return "passed"; },
    onCompletionSourceForgotten: opts.onCompletionSourceForgotten,
    onCompletionGenerationForgotten: opts.onCompletionGenerationForgotten,
    pendingGenerationReport: () => state.pendingReport,
    isExecuting: () => state.executing,
    ...(Object.keys(hooks).length === 0 ? {} : { testHooks: hooks }),
  });
  const coordinator = make();
  /** The cleanup journal lock is free iff an unrelated call that takes it finishes at once. */
  async function journalLockFree(): Promise<boolean> {
    let timer: NodeJS.Timeout | undefined;
    const probe = coordinator.persistCompletionReceipt({ ...receipt(99), run_id: runId });
    const outcome = await Promise.race([probe.then(() => true), new Promise<boolean>(r => { timer = setTimeout(() => r(false), 750); })]);
    clearTimeout(timer);
    return outcome;
  }
  const journalDir = path.join(root, "journal", runId);
  const sign = async (record: RecoveryRecord): Promise<void> => {
    const key = createHmac("sha256", TOKEN).update("uzi-recovery-journal-v1").digest();
    const mac = createHmac("sha256", key).update(canonicalJson(record)).digest("hex");
    await fsp.writeFile(path.join(journalDir, record.captureId + ".json"), JSON.stringify({ ...record, mac }));
  };
  /** A pinned source record plus an uploaded (final ACK pending or acknowledged) coverage record. */
  async function uploaded(acknowledge: boolean) {
    await coordinator.pin({ runId, generation: 7, kind: "issue", branch: "task", sourceSha: H, inventoryGuarded: true });
    const frozen = await coordinator.freezeInventory({ context: ctx, currentSha: H, originalSourceSha: H, defaultBranch: "main" });
    assert.ok(frozen);
    if (!acknowledge) state.releaseError = new Error("FINAL not accepted yet");
    await coordinator.captureAndUpload({ record: frozen, barePath, defaultBranch: "main" });
    state.releaseError = undefined;
    const records = await coordinator.inspect(runId);
    const archive = records.find(r => r.coverageDigest)!;
    const source = records.find(r => !r.coverageDigest)!;
    assert.equal(archive.state, "uploaded");
    assert.ok(archive.serverCaptureId);
    assert.equal(!!archive.finalAcknowledged, acknowledge);
    Object.assign(git, wiring);
    return { archive, source };
  }
  /** Put the completion source on every record and the receipt on the NON-uploaded sibling. */
  async function receipted(rec: { archive: RecoveryRecord; source: RecoveryRecord }) {
    assert.equal(await coordinator.bindCompletionSource({ context: ctx, clonePath: path.join(root, "clone"), expectedHead: H, roots: [{ sha: H, contexts: [ctx] }] }), true);
    const records = await coordinator.inspect(runId);
    const sibling = records.find(r => r.captureId === rec.source.captureId)!;
    await sign({ ...sibling, completionReceipt: receipt(7) });
    return (await coordinator.inspect(runId)).find(r => r.captureId === rec.source.captureId)!;
  }
  return { root, ctx, runId, state, git, coordinator, make, uploaded, receipted, sign, close: () => fsp.rm(root, { recursive: true, force: true }) };
}

// Lifecycle notification controls only: the fixture's boundary is not process proof.
for (const refusal of ["early-return", "partial-unlink"] as const) {
  it(`M3 cleanup notification: ${refusal} preserves binding until full cohort unlink`, async t => {
    let notifications = 0;
    const h = await harness({ onCompletionSourceForgotten: () => { notifications++; } });
    try {
      const rec = await h.uploaded(false);
      const authority = await h.receipted(rec);
      const unlink = fsp.unlink.bind(fsp);
      const block = refusal === "partial-unlink" ? t.mock.method(fsp, "unlink", async (target: Parameters<typeof fsp.unlink>[0]) => {
        if (String(target).endsWith(path.sep + authority.captureId + ".json")) throw new Error("deliberate authority unlink refusal");
        return unlink(target);
      }) : undefined;
      if (refusal === "early-return") h.state.cleanup = "retained";
      await h.coordinator.resumePending(undefined, [authority]);
      assert.equal(notifications, 0, "a passed boundary with unfinished action is not full cleanup");
      assert.ok((await h.coordinator.inspect(h.runId)).some(r => r.captureId === authority.captureId));
      block?.mock.restore();
      h.state.cleanup = "removed";
      await h.coordinator.resumePending(undefined, [authority]);
      assert.equal(notifications, 1, "only completed cleanup releases process-local provenance");
      assert.deepEqual(await h.coordinator.inspect(h.runId), []);
    } finally { await h.close(); }
  });
}

describe("RecoveryCoordinator redundancy claims", () => {
  it("receipt path: claim goes out after the journal lock is released, receipt on the sibling record still claims the uploaded record", async () => {
    const h = await harness();
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.cleanupCalls, 2, "completion-check preflight and destructive cleanup both ran");
      assert.deepEqual(await h.coordinator.inspect(h.runId), [], "cleanup removed the generation's records");
      assert.equal(h.state.proveCalls.length, 1);
      const call = h.state.proveCalls[0]!;
      assert.equal(call.lockFree, true, "no redundancy RPC under the journal lock");
      assert.equal(call.cleanupCallsAtSend, 2, "the claim is sent after cleanup finished");
      assert.equal(call.captureId, rec.archive.serverCaptureId);
      assert.equal(call.runId, h.runId);
      assert.equal(call.req.generation, 7);
      assert.equal(call.req.coverage_digest, rec.archive.coverageDigest);
      assert.deepEqual(call.req.roots, [H]);
      assert.equal(call.req.current_sha, H);
      assert.equal(call.req.tree, "1".repeat(40));
      assert.deepEqual(call.req.aggregate_objects, [Buffer.from("aggregate body").toString("base64")]);
      assert.equal(call.req.current_object, Buffer.from("current body").toString("base64"));
      assert.deepEqual(h.state.claimReads.map(r => [r.sourceSha, r.fingerprint, r.roots, r.currentSha, r.witnessHead]),
        [[rec.archive.sourceSha, rec.archive.coverageDigest, [H], H, FINAL_HEAD]], "the delivered head is the witness head");
    } finally { await h.close(); }
  });

  it("ACK path: forgetGeneration sends the claim without a witness, after the lock", async () => {
    const h = await harness();
    try {
      const rec = await h.uploaded(true);
      await h.coordinator.forgetGeneration(h.runId, 7);
      assert.deepEqual(await h.coordinator.inspect(h.runId), []);
      assert.equal(h.state.proveCalls.length, 1);
      const call = h.state.proveCalls[0]!;
      assert.equal(call.lockFree, true);
      assert.equal(call.cleanupCallsAtSend, 1);
      assert.equal(call.captureId, rec.archive.serverCaptureId);
      assert.equal(call.req.wip, undefined);
      assert.equal(h.state.claimReads[0]!.witnessHead, undefined);
    } finally { await h.close(); }
  });

  it("a witness from the reader becomes the wip object", async () => {
    const h = await harness();
    try {
      await h.uploaded(true);
      const read = (h.git as unknown as { readRecoveryCoverageClaim: (b: string, o: Record<string, unknown>) => Promise<RecoveryCoverageClaim | undefined> }).readRecoveryCoverageClaim;
      (h.git as unknown as { readRecoveryCoverageClaim: unknown }).readRecoveryCoverageClaim = async (b: string, o: Record<string, unknown>) =>
        ({ ...(await read(b, o))!, witnessObject: "d2l0bmVzcw==" });
      await h.coordinator.forgetGeneration(h.runId, 7);
      assert.deepEqual(h.state.proveCalls[0]!.req.wip, { witness_object: "d2l0bmVzcw==" });
    } finally { await h.close(); }
  });

  describe("no claim", () => {
    it("without the protocol feature", async () => {
      const h = await harness({ features: [] });
      try {
        await h.uploaded(true);
        await h.coordinator.forgetGeneration(h.runId, 7);
        assert.equal(h.state.proveCalls.length, 0);
        assert.equal(h.state.claimReads.length, 0);
        assert.deepEqual(await h.coordinator.inspect(h.runId), [], "cleanup is unchanged");
      } finally { await h.close(); }
    });

    it("for a non-uploaded record (ACK path)", async () => {
      const h = await harness();
      try {
        const rec = await h.uploaded(true);
        await h.sign({ ...rec.archive, state: "bundled" });
        await h.coordinator.forgetGeneration(h.runId, 7);
        assert.equal(h.state.proveCalls.length, 0);
      } finally { await h.close(); }
    });

    // The journal only admits these shapes with a coherent final request, so they run through the
    // receipt path, which does not need an acknowledged archive.
    for (const [name, edit] of [
      ["empty inventory digest", (r: RecoveryRecord): RecoveryRecord => { const { finalRequest: _f, ...rest } = r; return { ...rest, coverageDigest: EMPTY_DIGEST }; }],
      ["settled final disposition", (r: RecoveryRecord): RecoveryRecord => ({ ...r, coverageDigest: EMPTY_DIGEST, originalRoots: [],
        finalRequest: { disposition: { kind: "settled", coverage_digest: EMPTY_DIGEST }, evidence: "publication" } })],
      ["missing server capture id", (r: RecoveryRecord): RecoveryRecord => { const { serverCaptureId: _s, finalRequest: _f, ...rest } = r; return rest as RecoveryRecord; }],
    ] as const) {
      it(`for a ${name} (receipt path)`, async () => {
        const h = await harness();
        try {
          const rec = await h.uploaded(false);
          await h.sign(edit(rec.archive));
          const withReceipt = await h.receipted(rec);
          await h.coordinator.resumePending(undefined, [withReceipt]);
          assert.equal(h.state.cleanupCalls, 2, "the receipt cleanup itself still ran");
          assert.equal(h.state.proveCalls.length, 0);
        } finally { await h.close(); }
      });
    }

    it("when the reader has no claim, throws, or the git/client lacks the optional methods", async () => {
      for (const mode of ["none", "throw"] as const) {
        const h = await harness();
        try {
          await h.uploaded(true);
          h.state.claimResult = mode;
          await h.coordinator.forgetGeneration(h.runId, 7);
          assert.equal(h.state.proveCalls.length, 0);
          assert.deepEqual(await h.coordinator.inspect(h.runId), [], `cleanup unchanged when the reader gives ${mode}`);
        } finally { await h.close(); }
      }
      const h = await harness();
      try {
        await h.uploaded(true);
        delete (h.git as { readRecoveryCoverageClaim?: unknown }).readRecoveryCoverageClaim;
        await h.coordinator.forgetGeneration(h.runId, 7);
        assert.equal(h.state.proveCalls.length, 0);
        assert.deepEqual(await h.coordinator.inspect(h.runId), []);
      } finally { await h.close(); }
    });
  });

  describe("never gates the cleanup", () => {
    for (const [name, prove] of [
      ["retained", async () => ({ capture_id: "", outcome: "retained" as const, reason: "not_ancestor" })],
      ["error", async (): Promise<RecoveryArchiveRedundancyResponse> => { throw new Error("redundancy endpoint down"); }],
    ] as const) {
      it(`${name} answer leaves the receipt cleanup and the ACK cleanup unchanged`, async () => {
        for (const path of ["receipt", "ack"] as const) {
          const h = await harness();
          try {
            const rec = await h.uploaded(path === "ack");
            h.state.prove = prove;
            if (path === "ack") await h.coordinator.forgetGeneration(h.runId, 7);
            else await h.coordinator.resumePending(undefined, [await h.receipted(rec)]);
            assert.equal(h.state.proveCalls.length, 1);
            assert.deepEqual(await h.coordinator.inspect(h.runId), []);
          } finally { await h.close(); }
        }
      });
    }

    it("a hanging request returns control at the deadline and cleanup is already complete", async () => {
      const clock = controlledRedundancyTimer();
      const h = await harness({ redundancyTimer: clock.schedule });
      try {
        await h.uploaded(true);
        const entered = observedEvent();
        h.state.prove = () => { entered.resolve(); return new Promise<RecoveryArchiveRedundancyResponse>(() => undefined); };
        let returned = false;
        const running = h.coordinator.forgetGeneration(h.runId, 7).then(() => { returned = true; });
        await bounded(entered.promise, "prove entry");
        assert.equal(h.state.proveCalls.length, 1);
        assert.equal(returned, false, "a never-settling request waits until the deadline is fired");
        assert.deepEqual(await h.coordinator.inspect(h.runId), [], "cleanup was complete before the deadline");
        clock.fire();
        await bounded(running, "cleanup return after deadline");
        assert.equal(returned, true);
        assert.equal(h.state.proveCalls.length, 1);
        assert.equal(h.state.proveCalls[0]!.signal?.aborted, true, "the request was given the deadline signal and aborted");
        assert.equal(clock.disposed, true, "the deadline is disposed after return");
        assert.deepEqual(await h.coordinator.inspect(h.runId), []);
      } finally { await h.close(); }
    });

    it("the caller's abort ends the wait as well", async () => {
      const h = await harness();
      const abort = new AbortController();
      const timers: NodeJS.Timeout[] = [];
      const guard = <T extends string>(ms: number, value: T) =>
        new Promise<T>(resolve => { const t = setTimeout(() => resolve(value), ms); t.unref(); timers.push(t); });
      try {
        const rec = await h.uploaded(false);
        // #2782: a claim read slower than any fixed abort timer; abort only once the claim is out
        h.state.claimDelayMs = 120;
        let claimStarted!: () => void;
        const started = new Promise<"started">(resolve => { claimStarted = () => resolve("started"); });
        h.state.prove = () => { claimStarted(); return new Promise<RecoveryArchiveRedundancyResponse>(() => undefined); };
        const withReceipt = await h.receipted(rec);
        const running = h.coordinator.resumePending(abort.signal, [withReceipt]);
        assert.equal(await Promise.race([started, guard(10_000, "no-claim")]), "started", "the redundancy claim was never sent");
        abort.abort();
        const abortedAt = Date.now();
        const outcome = await Promise.race([running.then(() => "returned" as const), guard(3_000, "hung")]);
        assert.equal(outcome, "returned", `the caller's abort did not end the wait (${Date.now() - abortedAt}ms)`);
        assert.equal(h.state.proveCalls.length, 1);
        assert.equal(h.state.proveCalls[0]!.signal?.aborted, true, "the claim request was given the caller's abort");
      } finally {
        for (const t of timers) clearTimeout(t);
        abort.abort();
        await h.close();
      }
    });
    it("a claim read that hangs under the journal lock is cut off by the same deadline and cleanup completes", async () => {
      const clock = controlledRedundancyTimer();
      const h = await harness({ redundancyTimer: clock.schedule });
      try {
        await h.uploaded(true);
        h.state.claimResult = "hang";
        const entered = observedEvent();
        h.state.claimStarted = entered.resolve;
        let returned = false;
        const running = h.coordinator.forgetGeneration(h.runId, 7).then(() => { returned = true; });
        await bounded(entered.promise, "claim read entry");
        assert.equal(returned, false, "the hung read is still under the journal lock");
        assert.equal(h.state.claimReads.length, 1, "the read was attempted before firing the deadline");
        clock.fire();
        await bounded(running, "cleanup after the hung read's deadline");
        assert.equal(returned, true);
        assert.equal(h.state.claimReads.length, 1, "the read was attempted");
        assert.equal(h.state.proveCalls.length, 0, "no claim is sent when its read did not finish");
        assert.equal(clock.disposed, true);
        assert.deepEqual(await h.coordinator.inspect(h.runId), [], "cleanup is unchanged");
      } finally { await h.close(); }
    });

    it("a client that aborts the caller synchronously and never settles still returns by the deadline", async () => {
      const clock = controlledRedundancyTimer();
      const h = await harness({ redundancyTimer: clock.schedule });
      try {
        const rec = await h.uploaded(false);
        const abort = new AbortController();
        let observed: { proveCallsAtEntry: number; signalAbortedAfterCallerAbort: boolean | undefined } | undefined;
        h.state.syncProve = signal => {
          abort.abort();
          observed = { proveCallsAtEntry: h.state.proveCalls.length, signalAbortedAfterCallerAbort: signal?.aborted };
          return new Promise<RecoveryArchiveRedundancyResponse>(() => undefined);
        };
        const withReceipt = await h.receipted(rec);
        await bounded(h.coordinator.resumePending(abort.signal, [withReceipt]), "return after synchronous caller abort");
        assert.ok(observed, "the client was entered");
        assert.equal(observed.proveCallsAtEntry, 1);
        assert.equal(observed.signalAbortedAfterCallerAbort, true, "the caller abort reaches the request synchronously");
        assert.equal(h.state.proveCalls.length, 1);
        assert.equal(h.state.proveCalls[0]!.signal?.aborted, true);
        assert.equal(clock.fired, false, "returned on the caller abort, not the deadline");
        assert.equal(clock.disposed, true);
      } finally { await h.close(); }
    });

    it("a deadline fired before client entry still cleans without reading or proving", async () => {
      const h = await harness({ redundancyTimer: fire => { fire(); return () => undefined; } });
      try {
        await h.uploaded(true);
        await h.coordinator.forgetGeneration(h.runId, 7);
        assert.equal(h.state.proveCalls.length, 0, "an early deadline skips the client, reproducing the old race");
        assert.equal(h.state.claimReads.length, 0);
        assert.deepEqual(await h.coordinator.inspect(h.runId), [], "deadline never gates cleanup");
      } finally { await h.close(); }
    });
  });

  describe("memo", () => {
    async function twice(answer: RecoveryArchiveRedundancyResponse | Error) {
      const h = await harness();
      try {
        await h.uploaded(true);
        h.state.cleanup = "retained"; // the journal stays, so a later pass can claim again
        h.state.prove = async () => { if (answer instanceof Error) throw answer; return answer; };
        await h.coordinator.forgetGeneration(h.runId, 7);
        await h.coordinator.forgetGeneration(h.runId, 7);
        return h.state.proveCalls.length;
      } finally { await h.close(); }
    }
    it("an expired answer suppresses repeats", async () => {
      assert.equal(await twice({ capture_id: "", outcome: "expired" }), 1);
    });
    it("a non-transient retained reason suppresses repeats", async () => {
      assert.equal(await twice({ capture_id: "", outcome: "retained", reason: "not_ancestor" }), 1);
    });
    for (const reason of ["ancestry_unknown", "forge_timeout", "cooling_down"]) {
      it(`${reason} is transient and is claimed again`, async () => {
        assert.equal(await twice({ capture_id: "", outcome: "retained", reason }), 2);
      });
    }
    it("an error is transient and is claimed again", async () => {
      assert.equal(await twice(new Error("boom")), 2);
    });
  });
});

// Issue #5053: with an authority scope (every production worker) a legacy, unversioned completion source
// verifies as `invalid`, which used to end the sweep before any redundancy claim was built.
describe("retained all-legacy cohort claims (issue #5053)", () => {
  type Mutable = { resolveRecoveryBareDir?: () => Promise<string>; readCompletionSourceFence?: unknown };
  const SECOND = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  const HOUR = 3_600_000;
  const redriveOutcome = (lines: unknown[]) => (lines as Array<Record<string, unknown>>).find(l =>
    l.msg === "recovery: re-drive exit" && l.reason === "completion_retirement");
  /** A strictly shaped (uncertified) V2 source over the legacy core: the journal keeps it, the authority would verify it. */
  const v2Of = (legacy: NonNullable<RecoveryRecord["completionSource"]>) => ({ ...legacy, version: 2, storageId: "77777777-7777-4777-8777-777777777777",
    layout: "fixture-layout", relativeSource: path.basename(legacy.clonePath), harness: "claude",
    workerIncarnation: "88888888-8888-4888-8888-888888888888", sourceUseEpoch: "99999999-9999-4999-8999-999999999999" }) as never;
  const internals = (h: { coordinator: RecoveryCoordinator }) => h.coordinator as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;

  /** A timer whose callback a test fires itself and whose disposals are counted. */
  function countingTimer() {
    let fire: (() => void) | undefined;
    const t = { armed: 0, disposed: 0, schedule(cb: () => void) { t.armed++; fire = cb; return () => { t.disposed++; }; }, fire: () => fire!() };
    return t;
  }

  /** A second uploaded archive record in generation 7, cloned from the first with its own capture ids (the public
   *  capture API yields one archive record per generation here). Written before the completion source is bound
   *  so the cohort binds as one; `eligible: false` leaves it without a server capture id until re-signed. */
  async function secondArchive(h: Awaited<ReturnType<typeof harness>>, archive: RecoveryRecord) {
    const { finalRequest: _f, serverCaptureId: _s, bundlePath: _b, ...rest } = archive;
    const ineligible = { ...rest, captureId: SECOND } as RecoveryRecord;
    await h.sign(ineligible);
    return { ineligible, eligible: { ...ineligible, serverCaptureId: "server-second" } as RecoveryRecord };
  }
  const provenIds = (h: Awaited<ReturnType<typeof harness>>, from: number) => h.state.proveCalls.slice(from).map(c => c.captureId).sort();
  const recordIds = async (h: Awaited<ReturnType<typeof harness>>) => (await h.coordinator.inspect(h.runId)).map(r => r.captureId).sort();
  const exitOf = (log: { lines: unknown[] }) => {
    const exit = redriveOutcome(log.lines);
    return [exit?.outcome, exit?.why];
  };
  /** Counts the bare lookups the coordinator makes from here on. */
  function countBareLookups(h: Awaited<ReturnType<typeof harness>>) {
    const counter = { calls: 0 };
    (h.git as Mutable).resolveRecoveryBareDir = async () => { counter.calls++; return h.ctx.barePath; };
    return counter;
  }

  it("an all-legacy cohort whose verdict is invalid still sends its claim and retains everything", async () => {
    const log = recordingLogger();
    const h = await harness({ authority: "full", log: log.logger });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      const before = await recordIds(h);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.inspectCalls, 0, "a legacy source never reaches the authority inspect");
      assert.deepEqual(await recordIds(h), before, "the full record set is retained");
      assert.equal(h.state.cleanupCalls, 0, "no preflight and no destructive cleanup");
      const exit = redriveOutcome(log.lines);
      assert.deepEqual([exit?.outcome, exit?.why], ["invalid", "unverified"]);
      assert.equal(h.state.proveCalls.length, 1, "a retained all-legacy cohort still sends its claim");
      const call = h.state.proveCalls[0]!;
      assert.equal(call.lockFree, true);
      assert.equal(call.captureId, rec.archive.serverCaptureId);
      assert.equal(h.state.claimReads[0]!.witnessHead, FINAL_HEAD);
    } finally { await h.close(); }
  });

  it("a mixed cohort (one versioned source) claims nothing", async () => {
    const log = recordingLogger();
    const h = await harness({ authority: "full", log: log.logger });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      const current = (await h.coordinator.inspect(h.runId)).find(r => r.captureId === rec.archive.captureId)!;
      await h.sign({ ...current, completionSource: v2Of(current.completionSource!) });
      assert.ok((await h.coordinator.inspect(h.runId)).find(r => r.captureId === current.captureId && "version" in r.completionSource!), "the V2 record is readable");
      const before = await recordIds(h);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.proveCalls.length, 0);
      assert.equal(h.state.claimReads.length, 0);
      assert.equal(h.state.cleanupCalls, 0);
      assert.deepEqual(exitOf(log), ["invalid", "unverified"]);
      assert.deepEqual(await recordIds(h), before);
    } finally { await h.close(); }
  });

  for (const [name, setup] of [
    ["authority without a fence reader", (h: Awaited<ReturnType<typeof harness>>) => { delete (h.git as Mutable).readCompletionSourceFence; }],
    ["authority without a retirement scope", () => undefined],
  ] as const) {
    it(`unsupported (${name}) claims nothing`, async () => {
      const log = recordingLogger();
      const h = await harness({ authority: name.includes("retirement") ? "no-retirement" : "full", log: log.logger });
      try {
        const rec = await h.uploaded(false);
        setup(h);
        const withReceipt = await h.receipted(rec);
        const before = await recordIds(h);
        await h.coordinator.resumePending(undefined, [withReceipt]);
        assert.equal(h.state.proveCalls.length, 0);
        assert.equal(h.state.claimReads.length, 0);
        assert.equal(h.state.cleanupCalls, 0);
        assert.deepEqual(exitOf(log), ["unsupported", "no_retirement_scope"]);
        assert.deepEqual(await recordIds(h), before);
      } finally { await h.close(); }
    });
  }

  for (const kind of ["pending", "uncertain", "invalid-v2"] as const) {
    it(`a ${kind} verdict claims nothing`, async t => {
      const log = recordingLogger();
      const h = await harness({ authority: "full", log: log.logger });
      try {
        const rec = await h.uploaded(false);
        const withReceipt = await h.receipted(rec);
        if (kind === "invalid-v2") {
          for (const r of await h.coordinator.inspect(h.runId)) {
            await h.sign({ ...r, completionSource: v2Of(r.completionSource!) });
          }
        }
        const stub = t.mock.method(internals(h), "verifyDurableRetirement", async () => ({ kind: kind === "invalid-v2" ? "invalid" : kind }));
        const before = await recordIds(h);
        await h.coordinator.resumePending(undefined, [withReceipt]);
        assert.equal(stub.mock.callCount(), 1, "the stubbed verdict ran");
        assert.equal(h.state.proveCalls.length, 0);
        assert.equal(h.state.claimReads.length, 0);
        const expected = { pending: ["pending", "unresolved_operation"], uncertain: ["uncertain", "verify_error"],
          "invalid-v2": ["invalid", "unverified"] }[kind];
        assert.deepEqual(exitOf(log), expected);
        assert.deepEqual(await recordIds(h), before);
      } finally { await h.close(); }
    });
  }

  it("the handoff retirement never claims on a legacy invalid verdict", async t => {
    const h = await harness({ authority: "full" });
    try {
      const rec = await h.uploaded(false);
      await h.receipted(rec);
      const select = t.mock.method(internals(h), "selectHandoffGeneration", async () => ({ kind: "selected", generation: 7 }));
      const verify = t.mock.method(internals(h), "verifyDurableRetirement", async () => ({ kind: "invalid" }));
      const outcome = await h.coordinator.retireCompletedSourceForHandoff({ runId: h.runId, wait: {} } as never);
      assert.equal(select.mock.callCount(), 1);
      assert.equal(verify.mock.callCount(), 1);
      assert.deepEqual(outcome, { kind: "invalid", why: "unverified" });
      assert.equal(h.state.proveCalls.length, 0);
      assert.equal(h.state.claimReads.length, 0);
    } finally { await h.close(); }
  });

  it("a bare that is not the context's bare builds no claim", async () => {
    const h = await harness({ authority: "full" });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      (h.git as Mutable).resolveRecoveryBareDir = async () => path.join(h.root, "elsewhere.git");
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.claimReads.length, 0);
      assert.equal(h.state.proveCalls.length, 0);
    } finally { await h.close(); }
  });

  it("each capture is claimed at most once an hour, in sweeps, by dispatch", async () => {
    let clock = 5_000_000;
    const h = await harness({ authority: "full", now: () => clock });
    try {
      const rec = await h.uploaded(false);
      await secondArchive(h, rec.archive);
      const withReceipt = await h.receipted(rec);
      h.state.prove = async () => ({ capture_id: "", outcome: "retained", reason: "ancestry_unknown" });
      const a = rec.archive.serverCaptureId!;
      const bare = countBareLookups(h);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.deepEqual(provenIds(h, 0), [a], "sweep 1 (t0): only the eligible capture");
      const bound = (await h.coordinator.inspect(h.runId)).find(r => r.captureId === SECOND)!;
      assert.ok(bound.completionSource, "the second record is part of the bound cohort");
      clock += HOUR / 2;
      await h.sign({ ...bound, serverCaptureId: "server-second" });
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.deepEqual(provenIds(h, 1), ["server-second"], "sweep 2 (t0+30m): the newly eligible capture, not the one just claimed");
      const reads = h.state.claimReads.length;
      const lookups = bare.calls;
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.proveCalls.length, 2, "sweep 3: both throttled");
      assert.equal(h.state.claimReads.length, reads, "nothing is even read inside the hour");
      assert.equal(bare.calls, lookups, "a throttled sweep makes no bare lookup");
      clock += 31 * 60_000; // t0 + 61m
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.deepEqual(provenIds(h, 2), [a], "sweep 4 (t0+61m): only the first capture, its hour elapsed and the second's has not");
      clock += HOUR / 2; // t0 + 91m
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.deepEqual(provenIds(h, 3), ["server-second"], "sweep 5 (t0+91m): only the second capture, the first was re-claimed 30m ago");
      assert.equal(h.state.cleanupCalls, 0);
    } finally { await h.close(); }
  });

  it("a settled capture makes the next sweep skip even the bare lookup", async () => {
    let now = 5_000_000;
    const h = await harness({ authority: "full", now: () => now });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      h.state.prove = async () => ({ capture_id: "", outcome: "retained", reason: "not_ancestor" });
      const bare = countBareLookups(h);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.proveCalls.length, 1);
      assert.equal(bare.calls, 1);
      // Past the hour, so only the settled answer (not the throttle) can stop the second sweep's lookup.
      now += HOUR + 1;
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.proveCalls.length, 1, "a settled capture is never claimed again");
      assert.equal(bare.calls, 1, "and its sweep makes no bare lookup");
    } finally { await h.close(); }
  });

  it("stamping a claim prunes dispatch stamps older than the hour", async () => {
    let now = 5_000_000;
    const h = await harness({ authority: "full", now: () => now });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      h.state.prove = async () => ({ capture_id: "", outcome: "retained", reason: "ancestry_unknown" });
      const stamps = (h.coordinator as unknown as { redundancyRetainedDispatchAt: Map<string, number> }).redundancyRetainedDispatchAt;
      stamps.set("stale-capture", now - HOUR - 1);
      stamps.set("fresh-capture", now - 1);
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.equal(h.state.proveCalls.length, 1);
      assert.equal(stamps.has("stale-capture"), false, "an entry past the hour is pruned at the next stamp");
      assert.equal(stamps.get("fresh-capture"), now - 1, "an entry inside the hour is kept");
      assert.equal(stamps.get(rec.archive.serverCaptureId!), now, "the dispatched capture is stamped");
    } finally { await h.close(); }
  });

  it("a dispatch refused before the client is invoked leaves no throttle stamp", async t => {
    const h = await harness({ authority: "full", now: () => 5_000_000 });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      h.state.prove = async () => ({ capture_id: "", outcome: "retained", reason: "ancestry_unknown" });
      const real = internals(h).recoveryRPC!.bind(h.coordinator);
      const refuse = t.mock.method(internals(h), "recoveryRPC", async (...args: unknown[]) => {
        if (String(args[0]).includes("proveRecoveryArchiveRedundancy")) throw new Error("dispatch refused before the client call");
        return real(...args);
      });
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.ok(refuse.mock.calls.some(c => String(c.arguments[0]).includes("proveRecoveryArchiveRedundancy")), "the dispatch was attempted");
      assert.equal(h.state.proveCalls.length, 0, "the client was never invoked");
      refuse.mock.restore();
      await h.coordinator.resumePending(undefined, [withReceipt]);
      assert.deepEqual(provenIds(h, 0), [rec.archive.serverCaptureId!], "the next sweep, inside the hour, claims it");
    } finally { await h.close(); }
  });

  it("a capture whose dispatch the deadline starved is claimed by the next sweep", async () => {
    const clock = controlledRedundancyTimer();
    const h = await harness({ authority: "full", redundancyTimer: clock.schedule });
    try {
      const rec = await h.uploaded(false);
      const second = await secondArchive(h, rec.archive);
      await h.sign(second.eligible);
      const withReceipt = await h.receipted(rec);
      const entered = observedEvent();
      h.state.prove = () => { entered.resolve(); return new Promise<RecoveryArchiveRedundancyResponse>(() => undefined); };
      const running = h.coordinator.resumePending(undefined, [withReceipt]);
      await bounded(entered.promise, "first prove entry");
      clock.fire();
      await bounded(running, "sweep return after the deadline");
      assert.equal(h.state.proveCalls.length, 1, "the second capture was never dispatched");
      const first = h.state.proveCalls[0]!.captureId;
      h.state.prove = async () => ({ capture_id: "", outcome: "retained", reason: "ancestry_unknown" });
      await h.coordinator.resumePending(undefined, [withReceipt]);
      const next = provenIds(h, 1);
      assert.equal(next.length, 1, "within the hour only the starved capture is claimed");
      assert.deepEqual([first, ...next].sort(), [rec.archive.serverCaptureId!, "server-second"].sort());
      assert.notEqual(next[0], first);
    } finally { await h.close(); }
  });

  it("a deadline that fires while the bare is being resolved builds nothing", async () => {
    const clock = controlledRedundancyTimer();
    const log = recordingLogger();
    const h = await harness({ authority: "full", redundancyTimer: clock.schedule, log: log.logger });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      const before = await recordIds(h);
      const entered = observedEvent();
      let release!: () => void;
      (h.git as Mutable).resolveRecoveryBareDir = () => new Promise<string>(resolve => { release = () => resolve(h.ctx.barePath); entered.resolve(); });
      const running = h.coordinator.resumePending(undefined, [withReceipt]);
      await bounded(entered.promise, "bare resolution entry");
      clock.fire();
      release();
      await bounded(running, "sweep return");
      assert.equal(h.state.claimReads.length, 0);
      assert.equal(h.state.proveCalls.length, 0);
      assert.deepEqual(exitOf(log), ["invalid", "unverified"]);
      assert.deepEqual(await recordIds(h), before);
    } finally { await h.close(); }
  });

  it("an exhausted maintenance budget is rethrown, not swallowed", async () => {
    let t = 0;
    const budget = new MaintenanceBudget(600_000, () => t);
    const h = await harness({ authority: "full" });
    try {
      const rec = await h.uploaded(false);
      const withReceipt = await h.receipted(rec);
      (h.git as Mutable).resolveRecoveryBareDir = async () => { t = 600_001; throw new Error("bare lookup failed"); };
      await assert.rejects(MaintenanceBudget.run(budget, () => h.coordinator.resumePending(undefined, [withReceipt])), /maintenance deadline/);
      assert.equal(h.state.proveCalls.length, 0);
      assert.ok((await h.coordinator.inspect(h.runId)).length > 0);
    } finally { budget.dispose(); await h.close(); }
  });

  describe("the redundancy timer is disposed exactly once", () => {
    it("after a normal submission", async () => {
      const timer = countingTimer();
      const h = await harness({ authority: "full", redundancyTimer: timer.schedule });
      try {
        const rec = await h.uploaded(false);
        await h.coordinator.resumePending(undefined, [await h.receipted(rec)]);
        assert.equal(h.state.proveCalls.length, 1);
        assert.deepEqual([timer.armed, timer.disposed], [1, 1]);
      } finally { await h.close(); }
    });

    it("after a timeout during submission", async () => {
      const timer = countingTimer();
      const h = await harness({ authority: "full", redundancyTimer: timer.schedule });
      try {
        const rec = await h.uploaded(false);
        const withReceipt = await h.receipted(rec);
        const entered = observedEvent();
        h.state.prove = () => { entered.resolve(); return new Promise<RecoveryArchiveRedundancyResponse>(() => undefined); };
        const running = h.coordinator.resumePending(undefined, [withReceipt]);
        await bounded(entered.promise, "prove entry");
        timer.fire();
        await bounded(running, "sweep return");
        assert.deepEqual([timer.armed, timer.disposed], [1, 1]);
      } finally { await h.close(); }
    });

    it("after the lock body throws", async t => {
      const timer = countingTimer();
      const h = await harness({ authority: "full", redundancyTimer: timer.schedule });
      try {
        const rec = await h.uploaded(false);
        await h.receipted(rec);
        const start = internals(h).startRedundancyBudget!.bind(h.coordinator);
        const checked = internals(h).checkedRecords!.bind(h.coordinator);
        let inForget = false;
        t.mock.method(internals(h), "startRedundancyBudget", (...a: unknown[]) => { inForget = true; return start(...a); });
        t.mock.method(internals(h), "checkedRecords", async (...a: unknown[]) => {
          if (inForget) throw new Error("journal unreadable");
          return checked(...a);
        });
        // The sweep logs and swallows a failed generation, so drive the retirement itself to see the throw.
        await assert.rejects(internals(h).forgetCompletedGeneration!.call(h.coordinator, h.runId, 7, () => false, undefined, true), /journal unreadable/);
        assert.deepEqual([timer.armed, timer.disposed], [1, 1]);
        assert.equal(h.state.proveCalls.length, 0);
      } finally { await h.close(); }
    });
  });
});

for (const outcome of ["success", "retained", "pending-report", "closed", "partial-unlink"] as const) {
  it(`fallback generation notification: ${outcome} and successful retry`, async t => {
    const notifications: Array<[string, number]> = [];
    let files: string[] = [];
    const h = await harness({ onCompletionGenerationForgotten: (runId, generation) => {
      assert.ok(files.length > 0);
      for (const file of files) assert.equal(fs.existsSync(file), false, "notify only after every bundle/journal, ACK included, is gone");
      notifications.push([runId, generation]);
    } });
    try {
      const rec = await h.uploaded(true);
      const records = await h.coordinator.inspect(h.runId);
      assert.ok(records.every(r => !r.completionReceipt));
      const dir = path.join(h.root, "journal", h.runId);
      files = records.flatMap(r => [path.join(dir, r.captureId + ".json"), path.join(dir, r.captureId + ".bundle")]);
      const ackFile = path.join(dir, rec.archive.captureId + ".json");
      assert.ok(fs.existsSync(ackFile));
      if (outcome === "retained") h.state.cleanup = "retained";
      if (outcome === "pending-report") h.state.pendingReport = true;
      if (outcome === "closed") h.state.executing = true;
      const unlink = fsp.unlink.bind(fsp);
      const refusal = outcome === "partial-unlink" ? t.mock.method(fsp, "unlink", async (target: Parameters<typeof fsp.unlink>[0]) => {
        if (String(target) === ackFile) throw new Error("deliberate fallback unlink refusal");
        return unlink(target);
      }) : undefined;
      if (refusal) {
        await assert.rejects(h.coordinator.forgetGeneration(h.runId, 7), /deliberate fallback unlink refusal/);
      } else {
        await h.coordinator.forgetGeneration(h.runId, 7);
      }
      if (outcome !== "success") {
        assert.deepEqual(notifications, [], "incomplete cleanup retains process-local provenance");
        assert.ok(fs.existsSync(ackFile), "covering ACK survives the incomplete pass");
        refusal?.mock.restore();
        h.state.cleanup = "removed";
        h.state.pendingReport = false;
        h.state.executing = false;
        await h.coordinator.forgetGeneration(h.runId, 7);
      }
      assert.deepEqual(notifications, [[h.runId, 7]]);
      assert.deepEqual(await h.coordinator.inspect(h.runId), []);
      assert.ok(h.state.proveCalls.length > 0, "redundancy claims are still submitted after notification");
      assert.equal(h.state.proveCalls.at(-1)!.lockFree, true);
      await h.coordinator.forgetGeneration(h.runId, 7);
      assert.deepEqual(notifications, [[h.runId, 7]], "empty/legacy retry does not notify");
    } finally { await h.close(); }
  });
}
