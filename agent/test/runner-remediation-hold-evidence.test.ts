// Issue #4918 (diagnostics only): WHY a checkpoint publication is held under secret remediation, named on the run feed
// and in the run log. Every shape of hold gets its closed reason class; the feed line carries the class and at most one
// validated finding record (detector, rule id or declared variable NAME, 12-hex commit, a fixed qualifier) and never a
// path, a message or a value. Real git throughout; the scanners are the seam.
import { describe, it, afterEach, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import type { RunContext } from "../src/executor.js";
import { LimitReachedError } from "../src/limit.js";
import { formatAttemptId } from "../src/attempt-path.js";
import type { CheckpointRange, RunnerClone } from "../src/git.js";
import type { RemediationHold } from "../src/remediation-hold-evidence.js";
import type { SecretFinding } from "../src/secret-scan-guard.js";
import { noProofReseed, nullLogger, recordingLogger } from "./helpers.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, homeDir, installHarness, runnerWith } from "./runner-harness.js";

installHarness();

const PREFIX = "checkpoint publish skipped: secret_remediation_pending";
const CAP_NOTICE = `${PREFIX} (further routine holds not shown until the next publish)`;
const RECOVERED = "checkpoint publishing recovered — published to origin";
const SECRET_PATH = "deploy-credentials.env";

type Sink = { hold?: RemediationHold };
type Flight = Record<string, any> & { runLog: { info: unknown } };
type Subject = {
  requireTrackingOwned: (...a: unknown[]) => Promise<string | null>;
  publishCheckpointOutcome: (f: Flight, bare: string, branch: string, overlay?: unknown, signal?: AbortSignal,
    pinned?: CheckpointRange, onStep?: unknown, reap?: boolean, deadlineAt?: number, sink?: boolean) => Promise<{ published: boolean; reason?: string }>;
  publishCheckpointBestEffort: (f: Flight, bare: string, branch: string) => Promise<boolean>;
  checkpointRemediationHold: (f: Flight, bare: string, candidate: string | null, reap: boolean, source?: string | null,
    signal?: AbortSignal, deadlineAt?: number, out?: Sink) => Promise<boolean>;
  withRemediationCandidateAdmission: (...a: unknown[]) => Promise<unknown>;
  persistRemediationScan: (...a: unknown[]) => Promise<void>;
  persistRemediationRestrictions: (...a: unknown[]) => Promise<void>;
  scanRemediationRange: (...a: unknown[]) => Promise<unknown>;
  requireLaunchAuthority: (f: Flight) => Promise<() => void>;
  reportRemediationHold: (f: Flight, hold: RemediationHold, sink: boolean) => void;
};

/** A 40-hex id whose FIRST 12 characters differ per `n`, since only those are ever shown. */
const hex = (n: number): string => n.toString(16).padStart(12, "0") + "0".repeat(28);
const finding = (n: number, over: Partial<SecretFinding> = {}): SecretFinding =>
  ({ file: SECRET_PATH, startLine: 1, commit: hex(n), ruleId: "generic-api-key", attribution: "detector_commit", ...over });
const runEnvFinding = (n: number, attribution: SecretFinding["attribution"]): SecretFinding =>
  ({ file: SECRET_PATH, startLine: 1, commit: hex(n), ruleId: "uzi-run-env", variable: "DB_PASSWORD", attribution });

function command(dir: string, ...args: string[]): string {
  return execFileSync("git", ["-C", dir, ...args], { encoding: "utf8", stdio: "pipe" }).trim();
}
function commit(tree: string, text = "fixture\n", name = "remembered.txt"): string {
  fs.writeFileSync(path.join(tree, name), text);
  command(tree, "add", name);
  command(tree, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture");
  return command(tree, "rev-parse", "HEAD");
}
const holdLines = (runId: string): string[] =>
  api.messages(runId).map((m) => m.payload.text).filter((t): t is string => typeof t === "string" && t.startsWith(PREFIX));
const spyUploads = (): string[] => {
  const tips: string[] = [];
  client.publishCheckpoint = async (_id, tip, pack) => {
    tips.push(tip);
    for await (const _chunk of pack) { /* drain the real producer */ }
    return { ok: true, body: { published: true, ref: "refs/uzi-checkpoints/fixture" } };
  };
  return tips;
};

/** One real run whose executor body is the test. Lifecycle mode lets an intentional park end the run. */
async function withFlight(body: (ctx: RunContext, f: Flight, r: Subject) => Promise<void>,
  options: { lifecycle?: boolean; claim?: Record<string, unknown>; logger?: ReturnType<typeof recordingLogger>["logger"] } = {}): Promise<string> {
  let flight: Flight | undefined;
  let failure: unknown;
  const { gitlab } = fakeGitlab();
  const runner = runnerWith(() => ({
    homeDir,
    executor: { run: async (ctx: RunContext) => {
      try {
        await ctx.secretRemediationGate!();
        assert.ok(flight);
        await body(ctx, flight, subject);
      } catch (e) {
        if (!options.lifecycle || e instanceof assert.AssertionError) failure = e;
        throw e;
      }
      return { branch: ctx.branch };
    } },
  }), gitlab, undefined, options.logger ?? nullLogger(), { checkpointIntervalMs: 60_000 });
  const subject = runner as unknown as Subject;
  const gate = (runner as any).runSecretRemediationGate.bind(runner);
  (runner as any).runSecretRemediationGate = async (f: Flight, ...rest: unknown[]) => { flight = f; return gate(f, ...rest); };
  await runner.execute(gitlabClaim(4918, { wait_on_limit: true, ...options.claim }));
  if (failure) throw failure;
  return String(flight?.runId);
}
const flush = (f: Flight) => (f.batcher as { flush: () => Promise<void> }).flush();
/** Fetch the worktree's commits into the worker bare (the gate's own fetch-back) and return the tracking tip, which is
 *  the source a publication judges. Called BEFORE a test seeds `secretRemediation`, so the gate leaves it alone. */
async function settle(ctx: RunContext, f: Flight): Promise<string> {
  await ctx.secretRemediationGate!();
  const tip = await git.trackingTip(String(f.barePath), ctx.branch);
  assert.ok(tip, "tracking tip");
  return tip;
}

afterEach(() => { /* the harness restores its own seams */ });

describe("legacy flight-only hold: the reason class of every shape", () => {
  const holdOf = async (r: Subject, f: Flight, bare: string, candidate: string | null, reap = true, source: string | null | undefined = candidate) => {
    const out: Sink = {};
    const held = await r.checkpointRemediationHold(f, bare, candidate, reap, source, undefined, undefined, out);
    return { held, hold: out.hold };
  };

  it("known from a scan of THIS candidate is a finding on the source, with its findings", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      const known = [finding(1, { commit: sha })];
      f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "scan", tip: sha } };
      const { held, hold } = await holdOf(r, f, String(f.barePath), sha);
      assert.equal(held, true);
      assert.equal(hold?.reason, "finding_on_source");
      assert.deepEqual(hold?.findings, known);
    });
  });

  it("a CHANGED TIP (known scanned at T1, hold for candidate T2) is an unavailable proof and still a hold", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const t1 = await settle(ctx, f);
      commit(ctx.worktreePath, "later\n");
      const t2 = await settle(ctx, f);
      f.secretRemediation = { attempts: 0, known: [finding(1, { commit: t1 })], knownEvidence: { from: "scan", tip: t1 } };
      const { held, hold } = await holdOf(r, f, String(f.barePath), t2);
      assert.equal(held, true, "the hold itself is unchanged");
      assert.deepEqual(hold, { reason: "proof_unavailable" });
    });
  });

  it("known without provenance (or with a tip-less one) is an unavailable proof", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      for (const evidence of [undefined, { from: "record" as const }, { from: "scan" as const }]) {
        f.secretRemediation = { attempts: 0, known: [finding(1)], knownEvidence: evidence };
        const { held, hold } = await holdOf(r, f, String(f.barePath), sha);
        assert.equal(held, true);
        assert.deepEqual(hold, { reason: "proof_unavailable" });
      }
    });
  });

  describe("record-derived known", () => {
    const known = [finding(1), finding(2)];
    const evidenceFor = (sha: string, relations: Array<"ancestor" | "unknown">) =>
      ({ attempts: 0, known, knownEvidence: { from: "record" as const, tip: sha, relations } });

    it("an ancestor relation names that finding's commit as the restricted root, earlier", async () => {
      await withFlight(async (ctx, f, r) => {
        commit(ctx.worktreePath);
        const sha = await settle(ctx, f);
        f.secretRemediation = evidenceFor(sha, ["ancestor", "ancestor"]);
        const { held, hold } = await holdOf(r, f, String(f.barePath), sha);
        assert.equal(held, true);
        assert.deepEqual(hold, { reason: "restricted_root_reachable", root: hex(1), findings: [known[0]], earlier: true });
      });
    });

    it("MIXED relations (one ancestor, one unknown) still name the ancestor, in either order, and the hold is unchanged", async () => {
      await withFlight(async (ctx, f, r) => {
        commit(ctx.worktreePath);
        const sha = await settle(ctx, f);
        f.secretRemediation = evidenceFor(sha, ["unknown", "ancestor"]);
        let result = await holdOf(r, f, String(f.barePath), sha);
        assert.equal(result.held, true);
        assert.deepEqual(result.hold, { reason: "restricted_root_reachable", root: hex(2), findings: [known[1]], earlier: true });
        f.secretRemediation = evidenceFor(sha, ["ancestor", "unknown"]);
        result = await holdOf(r, f, String(f.barePath), sha);
        assert.equal(result.held, true);
        assert.equal(result.hold?.root, hex(1));
      });
    });

    it("all-unknown relations are an unavailable proof; a misaligned or missing relation list is too", async () => {
      await withFlight(async (ctx, f, r) => {
        commit(ctx.worktreePath);
        const sha = await settle(ctx, f);
        for (const relations of [["unknown", "unknown"], [], undefined] as const) {
          f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "record", tip: sha, ...(relations ? { relations: [...relations] } : {}) } };
          const { held, hold } = await holdOf(r, f, String(f.barePath), sha);
          assert.equal(held, true);
          assert.deepEqual(hold, { reason: "proof_unavailable" });
        }
      });
    });

    it("a record whose probe covered another tip is an unavailable proof", async () => {
      await withFlight(async (ctx, f, r) => {
        commit(ctx.worktreePath);
        const sha = await settle(ctx, f);
        f.secretRemediation = evidenceFor(hex(99), ["ancestor", "ancestor"]);
        assert.deepEqual((await holdOf(r, f, String(f.barePath), sha)).hold, { reason: "proof_unavailable" });
      });
    });
  });

  it("the real gate records the provenance beside `known`: a scan, then retained flagged commits still reachable", async () => {
    await withFlight(async (ctx, f, r) => {
      const sha = commit(ctx.worktreePath);
      git.secretScanCheckpointRange = async () => ({ trusted: true, findings: [finding(0, { commit: sha })] });
      assert.equal((await ctx.secretRemediationGate!()).action, "remediate");
      const tip = await git.trackingTip(String(f.barePath), ctx.branch);
      assert.deepEqual(f.secretRemediation.knownEvidence, { from: "scan", tip });
      const fromScan = await holdOf(r, f, String(f.barePath), tip);
      assert.equal(fromScan.hold?.reason, "finding_on_source");

      // The scan is now clean, but the retained flagged commit is still an ancestor of the tip: known from the record.
      f.secretRemediation = { attempts: 0, flaggedCommits: [sha], flaggedFindings: [finding(0, { commit: sha })] };
      git.secretScanCheckpointRange = async () => ({ trusted: true, findings: [] });
      commit(ctx.worktreePath, "after\n");
      await ctx.secretRemediationGate!();
      const next = await git.trackingTip(String(f.barePath), ctx.branch);
      assert.deepEqual(f.secretRemediation.knownEvidence, { from: "record", tip: next, relations: ["ancestor"] });
      const fromRecord = await holdOf(r, f, String(f.barePath), next);
      assert.equal(fromRecord.hold?.reason, "restricted_root_reachable");
      assert.equal(fromRecord.hold?.root, sha);
      assert.equal(fromRecord.hold?.earlier, true);

      // A clean gate clears the provenance with `known`.
      execFileSync("git", ["-C", ctx.worktreePath, "reset", "--hard", "HEAD~2"]);
      f.secretRemediation = { attempts: 0, known: [finding(0)], knownEvidence: { from: "scan", tip: sha } };
      await ctx.secretRemediationGate!();
      assert.equal(f.secretRemediation.known, undefined);
      assert.equal(f.secretRemediation.knownEvidence, undefined);
    });
  });

  it("blocked, overflow, a reap hold on a moved tip and a missing candidate are unavailable proofs", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      const bare = String(f.barePath);
      f.secretRemediation = { attempts: 0, blocked: [finding(1)] };
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" });
      f.secretRemediation = { attempts: 0, blocked: [finding(1)], known: [finding(1)], knownEvidence: { from: "scan", tip: hex(7) } };
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" }, "record-derived blocked");
      f.secretRemediation = { attempts: 0, overflow: true };
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" });
      f.secretRemediation = { attempts: 0, everKnown: true, cleanTip: hex(5) };
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" });
      f.secretRemediation = { attempts: 0, flaggedCommits: [sha] };
      assert.deepEqual((await holdOf(r, f, bare, null)).hold, { reason: "proof_unavailable" });
    });
  });

  it("a flagged ancestor names the root, with its earlier finding only when it is the finding of that very commit; unknown and errors are unavailable", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      const bare = String(f.barePath);
      const own = finding(3, { commit: sha });
      f.secretRemediation = { attempts: 0, flaggedCommits: [sha], flaggedFindings: [own] };
      let result = await holdOf(r, f, bare, sha);
      assert.equal(result.held, true);
      assert.deepEqual(result.hold, { reason: "restricted_root_reachable", root: sha, findings: [own], earlier: true });
      f.secretRemediation = { attempts: 0, flaggedCommits: [sha], flaggedFindings: [finding(3, { commit: hex(9) })] };
      result = await holdOf(r, f, bare, sha);
      assert.deepEqual(result.hold, { reason: "restricted_root_reachable", root: sha }, "a finding of another commit explains nothing");
      const real = git.ancestry.bind(git);
      git.ancestry = async () => "unknown";
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" });
      git.ancestry = async () => { throw new Error("unreadable"); };
      assert.deepEqual((await holdOf(r, f, bare, sha)).hold, { reason: "proof_unavailable" });
      git.ancestry = real;
    });
  });

  it("an injected checkpoint boundary failure from the legacy ancestry probe propagates: no hold, no line", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      f.secretRemediation = { attempts: 0, flaggedCommits: [sha], flaggedFindings: [finding(3, { commit: sha })] };
      const real = git.ancestry.bind(git);
      git.ancestry = async () => { throw Object.assign(new Error("boundary"), { checkpointBoundary: "hard" }); };
      const out: Sink = {};
      await assert.rejects(r.checkpointRemediationHold(f, String(f.barePath), sha, true, sha, undefined, undefined, out), /boundary/);
      assert.equal(out.hold, undefined);
      await assert.rejects(r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch), /boundary/);
      git.ancestry = real;
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)), []);
    });
  });

  describe("an unknown probe in the flagged loop", () => {
    /** The flagged loop with a probe that answers `unknown` once `during` has run, under the given limits. */
    const unknownFlagged = async (t: TestContext, during: (deadlineAt?: number) => void,
      limits: { signal?: AbortSignal; deadlineMs?: number }): Promise<{ held: boolean; hold?: RemediationHold }> => {
      let result: { held: boolean; hold?: RemediationHold } | undefined;
      await withFlight(async (ctx, f, r) => {
        commit(ctx.worktreePath);
        const sha = await settle(ctx, f);
        f.secretRemediation = { attempts: 0, flaggedCommits: [sha], flaggedFindings: [finding(3, { commit: sha })] };
        const deadlineAt = limits.deadlineMs === undefined ? undefined : Date.now() + limits.deadlineMs;
        const probe = t.mock.method(git, "ancestry", async () => { during(deadlineAt); return "unknown"; });
        const out: Sink = {};
        try {
          const held = await r.checkpointRemediationHold(f, String(f.barePath), sha, true, sha, limits.signal, deadlineAt, out);
          assert.equal(probe.mock.callCount(), 1);
          result = { held, hold: out.hold };
        } finally {
          probe.mock.restore();
          t.mock.restoreAll();
        }
      });
      return result!;
    };

    it("is an unavailable proof when nothing interrupted it", async (t) => {
      const plain = await unknownFlagged(t, () => {}, {});
      assert.equal(plain.held, true);
      assert.deepEqual(plain.hold, { reason: "proof_unavailable" });
    });

    it("is an unavailable proof while a live signal and a future deadline have not fired", async (t) => {
      const bounded = await unknownFlagged(t, () => {}, { signal: new AbortController().signal, deadlineMs: 120_000 });
      assert.equal(bounded.held, true);
      assert.deepEqual(bounded.hold, { reason: "proof_unavailable" });
    });

    it("names no reason when the deadline passed during the probe, and the hold itself is unchanged", async (t) => {
      const result = await unknownFlagged(t, (deadlineAt) => {
        assert.ok(deadlineAt !== undefined && Date.now() < deadlineAt, "the deadline is live on probe entry");
        t.mock.method(Date, "now", () => deadlineAt + 1);
      }, { deadlineMs: 120_000 });
      assert.equal(result.held, true, "still a hold");
      assert.deepEqual(result.hold, {}, "an interrupted probe says nothing about the evidence");
    });

    it("names no reason when the signal aborted during the probe, and the hold itself is unchanged", async (t) => {
      const abort = new AbortController();
      const result = await unknownFlagged(t, () => { abort.abort(new Error("permit expired")); }, { signal: abort.signal });
      assert.equal(result.held, true, "still a hold");
      assert.deepEqual(result.hold, {}, "an interrupted probe says nothing about the evidence");
    });
  });

  it("known scanned at the SOURCE tip, or at the CANDIDATE tip, is a finding on the source; a third tip is not", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const t1 = await settle(ctx, f);
      commit(ctx.worktreePath, "later\n");
      const t2 = await settle(ctx, f);
      assert.notEqual(t1, t2);
      const known = [finding(1, { commit: t1 })];
      const bare = String(f.barePath);
      f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "scan", tip: t1 } };
      assert.equal((await holdOf(r, f, bare, t2, true, t1)).hold?.reason, "finding_on_source", "evidence at the source tip");
      f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "scan", tip: t2 } };
      assert.equal((await holdOf(r, f, bare, t2, true, t1)).hold?.reason, "finding_on_source", "evidence at the candidate tip");
      f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "scan", tip: hex(9) } };
      assert.deepEqual((await holdOf(r, f, bare, t2, true, t1)).hold, { reason: "proof_unavailable" }, "evidence at a third tip");
    });
  });

  it("active wins: a known finding outranks blocked/overflow (a finding class, not an unavailable proof)", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      const known = [finding(1, { commit: sha })];
      f.secretRemediation = { attempts: 0, known, blocked: known, overflow: true, knownEvidence: { from: "scan", tip: sha } };
      const { held, hold } = await holdOf(r, f, String(f.barePath), sha);
      assert.equal(held, true);
      assert.equal(hold?.reason, "finding_on_source");
      // control: the same state with no known finding is an unavailable proof
      f.secretRemediation = { attempts: 0, blocked: known, overflow: true };
      assert.deepEqual((await holdOf(r, f, String(f.barePath), sha)).hold, { reason: "proof_unavailable" });
    });
  });
});

describe("feed line: class, validated evidence, dedupe and the routine cap", () => {
  const holdWith = (f: Flight, sha: string, ...known: SecretFinding[]) => {
    f.secretRemediation = { attempts: 0, known, knownEvidence: { from: "scan", tip: sha } };
  };

  it("names the class, detector, rule and commit: never the path", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      holdWith(f, sha, finding(0xabcdef, { commit: sha }));
      assert.deepEqual(await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch), { published: false, reason: "secret_remediation_pending" });
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)),
        [`${PREFIX} (finding_on_source: Gitleaks rule generic-api-key, commit ${sha.slice(0, 12)})`]);
      assert.ok(!JSON.stringify(api.messages(String(f.runId))).includes(SECRET_PATH), "no path on the feed");
    });
  });

  it("an unclassified hold reads (reason unavailable) and a stub that fills nothing stays unclassified", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      await settle(ctx, f);
      f.secretRemediation = undefined;
      r.checkpointRemediationHold = async () => true;
      assert.equal((await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch)).reason, "secret_remediation_pending");
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)), [`${PREFIX} (reason unavailable)`]);
    });
  });

  it("the same finding across an attribution flip is keyed once; a different finding is shown too", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      f.scanNeedles = [{ name: "DB_PASSWORD", forms: ["dummy-form-never-scanned"] }];
      const bare = String(f.barePath);
      holdWith(f, sha, runEnvFinding(5, "commit_hit"));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      holdWith(f, sha, runEnvFinding(5, "object_history"));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(String(f.runId)).length, 1, JSON.stringify(holdLines(String(f.runId))));
      assert.match(holdLines(String(f.runId))[0]!, /^.* \(finding_on_source: exact-value match of run variable DB_PASSWORD, commit 000000000005\)$/);
      holdWith(f, sha, runEnvFinding(6, "commit_hit"));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(String(f.runId)).length, 2, "hold A, then B on the same run: both shown");
    });
  });

  it("shows 16 distinct routine keys, then ONE notice, then nothing; a confirmed publish resets it; a sink is never capped", async () => {
    const tips = spyUploads();
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      const bare = String(f.barePath);
      const runId = String(f.runId);
      for (let n = 1; n <= 18; n++) {
        holdWith(f, sha, finding(n, { commit: hex(n) }));
        assert.equal((await r.publishCheckpointOutcome(f, bare, ctx.branch)).reason, "secret_remediation_pending");
        await flush(f);
        const lines = holdLines(runId);
        if (n <= 16) assert.equal(lines.length, n, `key ${n} shown`);
        if (n === 17) assert.deepEqual(lines.slice(16), [CAP_NOTICE], "the 17th key shows the capped notice once");
        if (n === 18) assert.equal(lines.length, 17, "the 18th is silent");
      }
      holdWith(f, sha, finding(17, { commit: hex(17) }));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(runId).length, 17, "an already capped key stays silent");

      // A sink publish (park, pause, capture, credential switch) bypasses the cap and is deduped by its exact key.
      holdWith(f, sha, finding(19, { commit: hex(19) }));
      assert.equal(await r.publishCheckpointBestEffort(f, bare, ctx.branch), false);
      assert.equal(await r.publishCheckpointBestEffort(f, bare, ctx.branch), false);
      await flush(f);
      assert.equal(holdLines(runId).length, 18);
      assert.ok(holdLines(runId)[17]!.includes(hex(19).slice(0, 12)), "the sink hold after the cap is shown, once");

      // A confirmed publish resets both the dedupe set and the cap.
      f.secretRemediation = undefined;
      assert.deepEqual(await r.publishCheckpointOutcome(f, bare, ctx.branch), { published: true });
      assert.equal(tips.length, 1);
      await flush(f);
      assert.ok(api.messages(runId).some((m) => m.payload.text === RECOVERED), "the recovery line");
      holdWith(f, sha, finding(1, { commit: hex(1) }));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(runId).filter((l) => l.includes(hex(1).slice(0, 12))).length, 2, "the first key is shown again after the publish");
      for (let n = 21; n <= 36; n++) {
        holdWith(f, sha, finding(n, { commit: hex(n) }));
        await r.publishCheckpointOutcome(f, bare, ctx.branch);
      }
      await flush(f);
      holdWith(f, sha, finding(40, { commit: hex(40) }));
      await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(runId).filter((l) => l === CAP_NOTICE).length, 2, "the cap applies again after the reset");
    });
  });
});

describe("the sink: a hold the admission classified survives the error that replaced it", () => {
  const stubAdmission = (r: Subject, sink: { hold: RemediationHold }, thrown: () => Error) => {
    r.withRemediationCandidateAdmission = async (...args: unknown[]) => {
      (args[6] as Sink).hold = sink.hold;
      throw thrown();
    };
  };

  it("pack-time path: the extra remediation line appears once, and the outcome, the generic line and the attempted tip are unchanged", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      f.secretRemediation = undefined;
      stubAdmission(r, { hold: { reason: "finding_on_source", findings: [finding(0, { commit: sha })] } }, () => new Error("persist failed"));
      const outcome = await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch);
      assert.deepEqual(outcome, { published: false, reason: "error" }, "still the generic error outcome");
      assert.equal(f.lastAttemptedCheckpointRefTip, undefined, "no packed tip, no attempted tip");
      await flush(f);
      const texts = api.messages(String(f.runId)).map((m) => m.payload.text);
      assert.ok(texts.includes(`${PREFIX} (finding_on_source: Gitleaks rule generic-api-key, commit ${sha.slice(0, 12)})`), JSON.stringify(texts));
      assert.ok(texts.some((t) => typeof t === "string" && t.startsWith("checkpoint publish failed")), "the generic error line still appears");
      assert.ok(!texts.includes(RECOVERED));
      // The extra line has its own dedupe: a second identical failure adds no second remediation line.
      await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch);
      await flush(f);
      assert.equal(holdLines(String(f.runId)).length, 1);
      // And it never arms the recovery line: a confirmed publish after it says nothing about remediation.
    });
  });

  it("the abort branch stays run-log only: no remediation line", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      await settle(ctx, f);
      f.secretRemediation = undefined;
      const abort = new AbortController();
      r.withRemediationCandidateAdmission = async (...args: unknown[]) => {
        (args[6] as Sink).hold = { reason: "proof_unavailable" };
        abort.abort(new Error("permit expired"));
        throw new Error("aborted by the permit");
      };
      assert.deepEqual(await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch, undefined, abort.signal),
        { published: false, reason: "aborted" });
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)), []);
    });
  });

  it("the replaced-hold line is capped at 16 distinct keys for a routine publish and never capped for a sink", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      await settle(ctx, f);
      f.secretRemediation = undefined;
      const bare = String(f.barePath);
      const runId = String(f.runId);
      let n = 0;
      r.withRemediationCandidateAdmission = async (...args: unknown[]) => {
        (args[6] as Sink).hold = { reason: "finding_on_source", findings: [finding(0, { commit: hex(++n) })] };
        throw new Error("persist failed");
      };
      for (let i = 0; i < 20; i++) await r.publishCheckpointOutcome(f, bare, ctx.branch);
      await flush(f);
      assert.equal(holdLines(runId).length, 16, "a routine publish shows 16 distinct replaced-hold keys, then nothing");
      for (let i = 0; i < 4; i++) await r.publishCheckpointOutcome(f, bare, ctx.branch, undefined, undefined, undefined, undefined, true, undefined, true);
      await flush(f);
      assert.equal(holdLines(runId).length, 20, "a sink publish is never capped");
    });
  });

  it("an injected checkpoint boundary failure from the admission propagates: no hold, no line", async () => {
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      await settle(ctx, f);
      stubAdmission(r, { hold: { reason: "proof_unavailable" } }, () => Object.assign(new Error("boundary"), { checkpointBoundary: "soft" }));
      await assert.rejects(r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch), /boundary/);
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)), []);
    });
  });
});

/** The enrolled-run fixture of runner-remediation-recovery.test.ts: a recorded flagged root and a clean source. */
const BRANCH = "agent/issue-4918";
const KEY = "issue-4918";
const RUN = "run-4918";
const ATTEMPT = formatAttemptId(new Date("2026-01-01T00:00:00Z"), 1, "0123456789abcdef");
async function enrolledFixture(logger = nullLogger()) {
  const bare = await git.ensureClone(fx.originPath);
  const base = command(bare, "rev-parse", "refs/remotes/origin/main");
  const clone: RunnerClone = await git.runnerCloneForBranch(bare, BRANCH, KEY, noProofReseed, RUN, false, undefined,
    { attemptId: ATTEMPT, isLive: () => false, beforeSeed: async () => {} });
  await git.markRecoveryCapture(bare, clone.path, BRANCH, RUN, ATTEMPT);
  const source = { runId: RUN, clonePath: clone.path, attemptId: ATTEMPT };
  const fetch = () => git.fetchAgentBranch(bare, clone.path, BRANCH, RUN, {
    context: { runId: RUN, generation: 1, kind: "issue", branch: BRANCH, barePath: bare,
      defaultIdentity: { ref: "refs/remotes/origin/main", sha: base } }, producingSource: source,
  });
  const commitOn = (label: string, parent = base) => {
    const tip = command(clone.path, "-c", "user.name=t", "-c", "user.email=t@example.com",
      "commit-tree", base + "^{tree}", "-p", parent, "-m", label);
    command(clone.path, "update-ref", "refs/heads/" + BRANCH, tip);
    return tip;
  };
  const flight = (): Flight => ({ runId: RUN, branch: BRANCH, barePath: bare, worktreePath: clone.path,
    runnerClone: clone, runLog: logger, batcher: { emit: () => {} }, claimGenerations: new Map(),
    providerKeyForms: [], reportedPublishOutcomes: new Set(), redactText: (s: string) => s,
    cancel: new AbortController(), steering: { lifecycleSignal: () => new AbortController().signal } });
  await fetch();
  const flagged = commitOn("flagged");
  assert.equal((await fetch()).kind, "updated");
  await git.recordRemediationScan(bare, BRANCH, source, { trusted: true, tip: flagged, flaggedOIDs: [flagged], origin: "pre-exit" });
  const displaced = commitOn("displaced", flagged);
  assert.equal((await fetch()).kind, "updated");
  const clean = commitOn("clean");
  assert.equal((await fetch()).kind, "updated");
  await git.recordRemediationScan(bare, BRANCH, source, { trusted: true, tip: clean, flaggedOIDs: [] });
  const runner = runnerWith(() => ({ homeDir, executor: { run: async () => { throw new Error("unused executor"); } } }),
    fakeGitlab().gitlab) as unknown as Subject;
  return { bare, base, flagged, displaced, clean, commitOn, fetch, flight, runner, source };
}

describe("enrolled admission: the reason class of every shape", () => {
  const scansReturning = (t: { mock: { method: Function } }, byTip: Record<string, SecretFinding[]>) =>
    t.mock.method(git, "secretScanCheckpointRange", async (_bare: string, range: CheckpointRange) =>
      ({ trusted: true, findings: byTip[range.tipSha] ?? [] }));
  const hold = async (f: Awaited<ReturnType<typeof enrolledFixture>>, flight: Flight, candidate: string, signal?: AbortSignal, deadline?: number) => {
    const out: Sink = {};
    const held = await f.runner.checkpointRemediationHold(flight, f.bare, candidate, true, candidate, signal, deadline, out);
    return { held, hold: out.hold };
  };

  it("a finding on the source or candidate is a finding on the source; on a related tip it is feed-only", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const related = f.commitOn("related published tip");
    assert.equal((await f.fetch()).kind, "updated");
    command(f.bare, "update-ref", "refs/heads/related", related);
    const hit = finding(1, { commit: f.clean });
    scansReturning(t, { [f.clean]: [hit] });
    let result = await hold(f, flight, f.clean);
    assert.equal(result.held, true);
    assert.deepEqual(result.hold, { reason: "finding_on_source", findings: [hit] });
    t.mock.restoreAll();
    const onRelated = finding(2, { commit: related });
    scansReturning(t, { [related]: [onRelated] });
    flight.publishedRealTips = [related];
    command(f.bare, "update-ref", "refs/heads/" + BRANCH, f.clean);
    result = await hold(f, flight, f.clean);
    assert.equal(result.held, true);
    assert.deepEqual(result.hold, { reason: "finding_on_related_tip", findings: [onRelated] }, "feed-only class");
  });

  it("a restricted root reachable from the candidate is restricted_root_reachable", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    const result = await hold(f, flight, f.displaced);
    assert.equal(result.held, true);
    assert.equal(result.hold?.reason, "restricted_root_reachable");
    assert.ok([f.flagged, f.displaced].includes(result.hold!.root!), "a restricted root, not the candidate's own id by accident");
  });

  it("a root reachable only from a related tip (a floor) is restricted_root_on_related_tip and the refusal is preserved", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    flight.publishedRealTips = [f.displaced];
    const result = await hold(f, flight, f.clean);
    assert.equal(result.held, true, "the refusal itself is unchanged");
    assert.equal(result.hold?.reason, "restricted_root_on_related_tip");
    assert.equal(result.hold?.probedTip, f.displaced);
    assert.ok([f.flagged, f.displaced].includes(result.hold!.root!), "a restricted root of the record");
  });

  /** Like `hold`, but with a source that may differ from the candidate. */
  const holdSC = async (f: Awaited<ReturnType<typeof enrolledFixture>>, flight: Flight, candidate: string | null, source: string | null) => {
    const out: Sink = {};
    const held = await f.runner.checkpointRemediationHold(flight, f.bare, candidate, true, source, undefined, undefined, out);
    return { held, hold: out.hold };
  };

  it("a finding on the CANDIDATE alone (source differs) is a finding on the source", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const onClean = finding(3, { commit: f.clean });
    scansReturning(t, { [f.clean]: [onClean] });
    const r = await holdSC(f, flight, f.clean, f.base);
    assert.deepEqual(r.hold, { reason: "finding_on_source", findings: [onClean] });
  });

  it("a finding on the SOURCE alone (candidate differs) is a finding on the source", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const onBase = finding(2, { commit: f.base });
    scansReturning(t, { [f.base]: [onBase] });
    const r = await holdSC(f, flight, f.clean, f.base);
    assert.deepEqual(r.hold, { reason: "finding_on_source", findings: [onBase] });
  });

  it("a root reachable from the SOURCE alone (candidate clean) is restricted_root_reachable", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    const r = await holdSC(f, flight, f.clean, f.displaced);
    assert.equal(r.hold?.reason, "restricted_root_reachable");
  });

  it("a root reachable from the CANDIDATE alone (source clean) is restricted_root_reachable", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    const r = await holdSC(f, flight, f.displaced, f.clean);
    assert.equal(r.hold?.reason, "restricted_root_reachable");
  });

  it("an untrusted scan, a preliminary-unavailable bootstrap and a missing candidate are unavailable proofs", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    t.mock.method(git, "secretScanCheckpointRange", async () => ({ trusted: false, findings: [], reason: "scan_untrusted" }));
    assert.deepEqual((await holdSC(f, flight, f.clean, f.clean)).hold, { reason: "proof_unavailable" }, "untrusted scan");
    t.mock.restoreAll();
    assert.deepEqual((await holdSC(f, flight, null, f.clean)).hold, { reason: "proof_unavailable" }, "no candidate");
    const bootstrap = (f.runner as any).bootstrapRemediationRestrictions;
    (f.runner as any).bootstrapRemediationRestrictions = async () => ({ kind: "unavailable" });
    assert.deepEqual((await holdSC(f, flight, f.clean, f.clean)).hold, { reason: "proof_unavailable" }, "preliminary unavailable");
    (f.runner as any).bootstrapRemediationRestrictions = bootstrap;
  });

  it("an unknown probe is an unavailable proof, but one the deadline interrupted names no reason", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    const real = git.ancestry.bind(git);
    const realNow = Date.now.bind(Date);
    t.mock.method(git, "ancestry", async (b: string, root: string, tip: string) =>
      root === f.flagged && tip === f.clean ? "unknown" : real(b, root, tip));
    const plain = await hold(f, flight, f.clean);
    assert.equal(plain.held, true);
    assert.deepEqual(plain.hold, { reason: "proof_unavailable" });
    t.mock.restoreAll();
    scansReturning(t, {});
    t.mock.method(git, "ancestry", async (b: string, root: string, tip: string) => {
      if (root === f.flagged && tip === f.clean) { t.mock.method(Date, "now", () => realNow() + 600_000); return "unknown"; }
      return real(b, root, tip);
    });
    const interrupted = await hold(f, flight, f.clean, undefined, realNow() + 120_000);
    assert.equal(interrupted.held, true, "still a hold");
    assert.equal(interrupted.hold?.reason, undefined, "an interrupted probe says nothing about the evidence");
  });

  it("a drifted identity and an error before any classification are unclassified holds, never a guessed reason", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    scansReturning(t, {});
    // The denial revision moves between the admission's first identity check and its second: an unclassifiable refusal.
    const bootstrap = (f.runner as any).bootstrapRemediationRestrictions.bind(f.runner);
    (f.runner as any).bootstrapRemediationRestrictions = async (...args: unknown[]) => {
      const answer = await bootstrap(...args);
      flight.remediationDenialRevision = 7;
      return answer;
    };
    let result = await hold(f, flight, f.clean);
    assert.equal(result.held, true);
    assert.deepEqual(result.hold, {}, "the typed refusal carries no class");
    // Nothing classified and a non-typed failure: still a hold, still unclassified.
    (f.runner as any).bootstrapRemediationRestrictions = async () => { throw new Error("bare unreadable"); };
    flight.remediationDenialRevision = undefined;
    result = await hold(f, flight, f.clean);
    assert.equal(result.held, true);
    assert.deepEqual(result.hold, {});
  });

  it("a trusted admission finding followed by a failing persistence still reports finding_on_source from the sink", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const hit = finding(1, { commit: f.clean });
    scansReturning(t, { [f.clean]: [hit] });
    f.runner.persistRemediationRestrictions = async () => { throw new Error("persist failed"); };
    const result = await hold(f, flight, f.clean);
    assert.equal(result.held, true);
    assert.deepEqual(result.hold, { reason: "finding_on_source", findings: [hit] });
  });

  it("an injected checkpoint boundary failure from the admission propagates: no hold", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    t.mock.method(git, "secretScanCheckpointRange", async () => { throw Object.assign(new Error("boundary"), { checkpointBoundary: "hard" }); });
    const out: Sink = {};
    await assert.rejects(f.runner.checkpointRemediationHold(flight, f.bare, f.clean, true, f.clean, undefined, undefined, out), /boundary/);
    assert.equal(out.hold, undefined);
  });
});

describe("provider key and typed error", () => {
  it("a trusted provider-key finding on the checkpoint names the key detector and the commit on the feed", async (t) => {
    spyUploads();
    await withFlight(async (ctx, f, r) => {
      commit(ctx.worktreePath);
      const sha = await settle(ctx, f);
      f.secretRemediation = undefined;
      f.providerKeyForms = ["dummy-provider-key-form-never-matched"];
      t.mock.method(git, "scanObjectsForLiterals", async () =>
        ({ trusted: true, findings: [{ file: SECRET_PATH, startLine: 0, commit: sha, ruleId: "uzi-provider-key", attribution: "commit_hit" }] }));
      assert.deepEqual(await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch), { published: false, reason: "secret_remediation_pending" });
      await flush(f);
      assert.deepEqual(holdLines(String(f.runId)), [`${PREFIX} (finding_on_source: exact-value match of the provider key, commit ${sha.slice(0, 12)})`]);
    });
  });

  it("the hold of a typed remediation error is not enumerable: no JSON or key listing can carry a finding", async (t) => {
    const f = await enrolledFixture();
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const hit = finding(1, { commit: f.clean });
    t.mock.method(git, "secretScanCheckpointRange", async () => ({ trusted: true, findings: [hit] }));
    let thrown: unknown;
    await f.runner.withRemediationCandidateAdmission(flight, f.bare, BRANCH,
      (admission: { admit: (...a: unknown[]) => Promise<void> }) => admission.admit(f.clean, f.clean, [])).catch((e: unknown) => { thrown = e; });
    assert.ok(thrown instanceof Error, "the admission refused");
    const descriptor = Object.getOwnPropertyDescriptor(thrown, "hold");
    assert.ok(descriptor, "the typed error carries a hold");
    assert.equal(descriptor.enumerable, false);
    assert.equal(Object.keys(thrown).includes("hold"), false);
    assert.equal(JSON.stringify(thrown).includes(hit.commit), false, "no finding in any JSON form of the error");
  });
});

describe("run log: the persistence line", () => {
  it("names the call site, detector, rule or variable, commit and attribution; no path, no value; an empty persist logs nothing", async (t) => {
    const logs = recordingLogger();
    const f = await enrolledFixture(logs.logger);
    const flight = f.flight();
    flight.scanNeedles = [{ name: "DB_PASSWORD", forms: ["dummy-form-never-scanned"] }];
    await f.runner.requireLaunchAuthority(flight);
    const mine = [finding(0, { commit: f.clean }),{ ...runEnvFinding(0, "object_history"), commit: f.clean }];
    await f.runner.persistRemediationScan(flight, f.bare, BRANCH, f.clean, mine, "pre-exit", undefined, { callSite: "checkpoint_pack" });
    const persisted = (logs.lines as Array<Record<string, any>>).filter((l) => l.msg === "remediation flagged commits persisted");
    assert.equal(persisted.length, 1);
    assert.equal(persisted[0]!.level, "info");
    assert.equal(persisted[0]!.call_site, "checkpoint_pack");
    assert.deepEqual(persisted[0]!.findings, [
      { detector: "gitleaks_rule", rule_id: "generic-api-key", commit12: f.clean.slice(0, 12), attribution: "detector_commit" },
      { detector: "exact_value", rule_id: "uzi-run-env", variable: "DB_PASSWORD", commit12: f.clean.slice(0, 12), attribution: "object_history" },
    ]);
    assert.ok(!JSON.stringify(logs.lines).includes(SECRET_PATH), "no path in any run log field");
    await f.runner.persistRemediationScan(flight, f.bare, BRANCH, f.clean, [], undefined, undefined, { callSite: "checkpoint_scan" });
    await f.runner.persistRemediationRestrictions(flight, f.bare, BRANCH, f.clean, [], undefined, { callSite: "preexit_gate" });
    assert.equal((logs.lines as Array<Record<string, any>>).filter((l) => l.msg === "remediation flagged commits persisted").length, 1,
      "an empty persist writes no line");
    // A git write that throws writes no line either.
    t.mock.method(git, "recordRemediationScan", async () => { throw new Error("write failed"); });
    await assert.rejects(f.runner.persistRemediationScan(flight, f.bare, BRANCH, f.clean, mine, "pre-exit", undefined, { callSite: "launch_scan" }), /write failed/);
    assert.equal((logs.lines as Array<Record<string, any>>).filter((l) => l.msg === "remediation flagged commits persisted").length, 1);
  });

  it("the admission forwards its caller's label to the persistence it runs after releasing the lock", async (t) => {
    const logs = recordingLogger();
    const f = await enrolledFixture(logs.logger);
    const flight = f.flight();
    await f.runner.requireLaunchAuthority(flight);
    const hit = finding(1, { commit: f.clean });
    t.mock.method(git, "secretScanCheckpointRange", async () => ({ trusted: true, findings: [hit] }));
    await assert.rejects(f.runner.withRemediationCandidateAdmission(flight, f.bare, BRANCH,
      (admission: { admit: (...a: unknown[]) => Promise<void> }) => admission.admit(f.clean, f.clean, []),
      undefined, undefined, undefined, { callSite: "checkpoint_pack" }), /./);
    const persisted = (logs.lines as Array<Record<string, any>>).filter((l) => l.msg === "remediation flagged commits persisted");
    assert.equal(persisted.length, 1);
    assert.equal(persisted[0]!.call_site, "checkpoint_pack");
    assert.equal(persisted[0]!.findings[0].commit12, f.clean.slice(0, 12));
  });
});

describe("incident and leak regressions through a real run", () => {
  const SECRET = "dummy-secret-run-value-000000";
  const UUID = "0b8d7a52-91c4-4e0f-8a36-5d2f9c1e7b44";
  const secrets = () => ({ forge_pat: "fixture-forge-pat-000000", anthropic_oauth_token: "dummy-oauth-do-not-scan",
    run_env: [{ var_id: UUID, scope: "repo", rev: 2, name: "DB_PASSWORD", value: SECRET, secret: true, description: "" }], run_env_redact: [] });

  it("INCIDENT: a usage-limit-park checkpoint hitting a run variable names the variable and never its value", async () => {
    spyUploads();
    client.protocolFeatures = ["run_checkpoint_durability"];
    const logs = recordingLogger();
    let runId = "";
    runId = await withFlight(async (ctx, f) => {
      commit(ctx.worktreePath, `DB_PASSWORD=${SECRET}\n`);
      runId = String(f.runId);
      throw new LimitReachedError({ resetsAtMs: Date.now() + 3600_000, rateLimitType: "five_hour" });
    }, { lifecycle: true, claim: { secrets: secrets() }, logger: logs.logger });
    const lines = holdLines(runId);
    assert.equal(lines.length, 1, JSON.stringify(lines));
    assert.match(lines[0]!, new RegExp(`^${PREFIX} \\(finding_on_source: exact-value match of run variable DB_PASSWORD, commit [0-9a-f]{12}(, [^)]+)?\\)$`));
    const everything = JSON.stringify({ feed: api.messages(runId), logs: logs.lines, states: api.states, wire: api.stateWire });
    assert.ok(!everything.includes(SECRET), "the variable's value is in no feed payload, run log field, persistence line or park body");
    // A plain (non-retained) flight has no recovery attempt to write a flagged commit into, so this hit is not persisted
    // and no persistence line exists; the run log's own warning names the variable only.
    assert.ok(logs.lines.some((l) => (l as { msg?: string; variables?: string[] }).msg === "run variable scan blocked an upload" &&
      JSON.stringify((l as { variables?: string[] }).variables) === '["DB_PASSWORD"]'));
    assert.ok(api.states.some((s) => s.runId === runId && s.body.status === "limit_wait"), "the run still parked");
  });

  it("LEAK (gate path): a real trusted gitleaks finding names the rule and commit; token and path bytes reach no surface", async (t) => {
    let real: string;
    try { real = execFileSync("which", ["gitleaks"], { encoding: "utf8" }).trim(); }
    catch { t.skip("gitleaks is unavailable; the deterministic cases above remain active"); return; }
    (git as unknown as { gitleaksBin: string }).gitleaksBin = real;
    spyUploads();
    client.protocolFeatures = ["run_checkpoint_durability"];
    const token = "gh" + "p_" + "a1b2c3d4e5f6".repeat(3);
    const fileName = `${token}.env`;
    const logs = recordingLogger();
    let runId = "";
    let sha = "";
    runId = await withFlight(async (ctx, f, r) => {
      runId = String(f.runId);
      sha = commit(ctx.worktreePath, `TOKEN=${token}\n`, fileName);
      assert.equal((await ctx.secretRemediationGate!()).action, "remediate");
      assert.deepEqual(await r.publishCheckpointOutcome(f, String(f.barePath), ctx.branch), { published: false, reason: "secret_remediation_pending" });
      await flush(f);
      throw new LimitReachedError({ resetsAtMs: Date.now() + 3600_000, rateLimitType: "five_hour" });
    }, { lifecycle: true, logger: logs.logger });
    const lines = holdLines(runId);
    assert.ok(lines.length >= 1, JSON.stringify(lines));
    assert.ok(lines.some((l) => /\(finding_on_source: Gitleaks rule [a-z0-9-]+, commit [0-9a-f]{12}\)/.test(l) &&
      l.includes(sha.slice(0, 12))), "the detector and the commit are named: " + JSON.stringify(lines));
    const everything = JSON.stringify({ feed: api.messages(runId), logs: logs.lines, states: api.states, wire: api.stateWire });
    assert.ok(!everything.includes(token), "no token byte on any surface");
    assert.ok(!everything.includes(fileName), "no path byte on any surface");
  });
});

describe("LEAK regression: a real trusted gitleaks finding through the candidate admission", () => {
  const TOKEN = "gh" + "p_" + "a1b2c3d4e5f6".repeat(3);
  const TOKEN_FILE = `${TOKEN}.env`;
  /** A commit in the bare whose tree holds the token as the CONTENT and the NAME of a file. */
  const tokenCommit = (bare: string, parent: string): string => {
    const blob = execFileSync("git", ["-C", bare, "hash-object", "-w", "--stdin"], { input: `TOKEN=${TOKEN}\n`, encoding: "utf8" }).trim();
    const tree = execFileSync("git", ["-C", bare, "mktree"], { input: `100644 blob ${blob}\t${TOKEN_FILE}\n`, encoding: "utf8" }).trim();
    return command(bare, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", tree, "-p", parent, "-m", "token");
  };

  it("names the detector and the commit on the feed, in the persistence line and in the park evidence; no token or path byte anywhere", async (t) => {
    let real: string;
    try { real = execFileSync("which", ["gitleaks"], { encoding: "utf8" }).trim(); }
    catch { t.skip("gitleaks is unavailable; the deterministic cases above remain active"); return; }
    (git as unknown as { gitleaksBin: string }).gitleaksBin = real;
    const logs = recordingLogger();
    const f = await enrolledFixture(logs.logger);
    const flight = f.flight();
    const feed: string[] = [];
    flight.batcher = { emit: (m: { payload: { text: string } }) => { feed.push(m.payload.text); } };
    await f.runner.requireLaunchAuthority(flight);
    const tip = tokenCommit(f.bare, f.clean);
    const out: Sink = {};
    assert.equal(await f.runner.checkpointRemediationHold(flight, f.bare, tip, true, tip, undefined, undefined, out), true);
    assert.equal(out.hold?.reason, "finding_on_source", JSON.stringify(out.hold));
    f.runner.reportRemediationHold(flight, out.hold!, false);
    const { parkEvidenceWire } = await import("../src/remediation-hold-evidence.js");
    const wire = parkEvidenceWire(out.hold!, { redact: (x: string) => x, declaredVariables: new Set() });
    assert.equal(wire.recovery_detail_reason, "finding_on_source");
    assert.equal(wire.recovery_detail_finding?.commit, tip.slice(0, 12));
    assert.equal(wire.recovery_detail_finding?.detector, "gitleaks_rule");
    assert.match(feed.join("\n"), new RegExp(`\\(finding_on_source: Gitleaks rule [a-z0-9-]+, commit ${tip.slice(0, 12)}\\)`));
    const persisted = (logs.lines as Array<Record<string, any>>).filter((l) => l.msg === "remediation flagged commits persisted");
    assert.equal(persisted.length, 1, "the admission's own persistence wrote one line");
    assert.equal(persisted[0]!.findings[0].commit12, tip.slice(0, 12));
    const everything = JSON.stringify({ feed, logs: logs.lines, wire });
    assert.ok(!everything.includes(TOKEN), "no token byte on the feed, in the run log or on the wire");
    assert.ok(!everything.includes(TOKEN_FILE) && !everything.includes(".env"), "no path byte either");
  });
});
