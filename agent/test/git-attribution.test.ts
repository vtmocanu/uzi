import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { nullLogger, testGitCacheOptions } from "./helpers.js";
import { GitCache } from "../src/git.js";
import { holdFeedSuffix } from "../src/remediation-hold-evidence.js";
import { parseGitleaksReport, type SecretFinding } from "../src/secret-scan-guard.js";

// issue #4918: how a finding's commit was decided (`attribution`), through the real scanner and real git.
// The only seams are the two the scanner already has: an instance `execScoped` wrapper (to answer or fail the
// bounded `log --find-object` lookup) and `objectScanClockForTest` (to spend the scan deadline between two
// lookups). The values are synthetic, assembled at runtime, and exist only in these throwaway fixture repos.

const GIT_ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" };
const NEEDLE = ["rv-Ab3k", "Mq7w", "Zx2n", "Fe9t"].join("-");
const NESTED = ["rv-Ab3k", "Mq7w-Zx2n", "Fe9t"].join("/");
const CHOSEN = "ab".repeat(20);

function git(cwd: string, ...args: string[]): string {
  return execFileSync("git", ["-C", cwd, ...args], { env: GIT_ENV, encoding: "utf8" }).replace(/\n$/, "");
}
function commitFiles(repo: string, files: Record<string, string>, message = "update"): string {
  for (const [name, body] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(repo, name)), { recursive: true });
    fs.writeFileSync(path.join(repo, name), body);
  }
  git(repo, "add", "-A");
  git(repo, "-c", "commit.gpgsign=false", "commit", "-m", message);
  return git(repo, "rev-parse", "HEAD");
}

let fx: Fixture;
let cache: GitCache;
let bare: string;
let work: string;
let base: string;

const syncFeature = (): void => {
  git(bare, "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*");
  git(bare, "update-ref", "refs/uzi-test/feature", git(work, "rev-parse", "feature"));
};
const needlesFor = (form: string) => [{ name: "DB_PASSWORD", forms: [form] }];

async function trustedFindings(c: GitCache, tip: string, form = NEEDLE): Promise<SecretFinding[]> {
  const res = await c.scanObjectsForRunEnv(bare, { tip, excludes: [base] }, needlesFor(form));
  assert.ok(res.trusted, "the scan stays trusted");
  return res.trusted ? res.findings : [];
}

type ExecScoped = (command: string, args: string[], opts: unknown, identity?: unknown) => Promise<{ stdout: string; stderr: string }>;
/**
 * Replace the instance's `execScoped` with a wrapper that hands every `--find-object` lookup to `onLookup`
 * and delegates everything else to the original. Returns the number of lookups seen.
 */
function stubLookups(c: GitCache, onLookup: (args: string[], original: () => ReturnType<ExecScoped>) => ReturnType<ExecScoped>): { count: () => number } {
  const internal = c as unknown as { execScoped: ExecScoped };
  const original = internal.execScoped.bind(c);
  let lookups = 0;
  internal.execScoped = (command, args, opts, identity) => {
    if (command === "git" && args.some((a) => a.startsWith("--find-object="))) {
      lookups++;
      return onLookup(args, () => original(command, args, opts, identity));
    }
    return original(command, args, opts, identity);
  };
  return { count: () => lookups };
}

beforeEach(async () => {
  fx = makeFixture();
  cache = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
  bare = await cache.ensureClone(fx.originPath);
  work = fx.originPath;
  git(work, "config", "user.email", "t@t");
  git(work, "config", "user.name", "t");
  base = git(work, "rev-parse", "main");
  git(work, "checkout", "-q", "-b", "feature");
});
afterEach(() => fx.cleanup());

describe("scanObjectsForRunEnv attribution", () => {
  it("commit_hit: the literal is in the commit object itself", async () => {
    git(work, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", `note ${NEEDLE} tail`);
    const tip = git(work, "rev-parse", "HEAD");
    syncFeature();
    const lookups = stubLookups(cache, () => assert.fail("a commit hit needs no history lookup"));
    const findings = await trustedFindings(cache, tip);
    assert.equal(findings.length, 1);
    assert.equal(findings[0]!.commit, tip);
    assert.equal(findings[0]!.attribution, "commit_hit");
    assert.equal(lookups.count(), 0);
  });

  it("object_history: a blob is attributed to the commit the history lookup lists", async () => {
    const introducing = commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    const findings = await trustedFindings(cache, tip);
    assert.equal(findings.length, 1);
    assert.equal(findings[0]!.attribution, "object_history");
    assert.equal(findings[0]!.commit, introducing, "real git lists the adding commit first");
    assert.notEqual(findings[0]!.commit, tip);
  });

  it("object_history: the commit is whatever the lookup returned, not a comparison with the tip", async () => {
    commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    stubLookups(cache, async () => ({ stdout: `not-a-sha\n${CHOSEN}\n`, stderr: "" }));
    const findings = await trustedFindings(cache, tip);
    assert.equal(findings.length, 1);
    assert.equal(findings[0]!.attribution, "object_history");
    assert.equal(findings[0]!.commit, CHOSEN);
  });

  it("object_history even when the lookup names the tip itself", async () => {
    const tip = commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    syncFeature();
    stubLookups(cache, async () => ({ stdout: `${tip}\n`, stderr: "" }));
    const findings = await trustedFindings(cache, tip);
    assert.equal(findings[0]!.commit, tip);
    assert.equal(findings[0]!.attribution, "object_history", "decided by provenance, never by comparing to the tip");
  });

  it("scanned_tip: an empty lookup names the tip, and the scan stays trusted", async () => {
    commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    const lookups = stubLookups(cache, async () => ({ stdout: "", stderr: "" }));
    const findings = await trustedFindings(cache, tip);
    assert.equal(lookups.count(), 1);
    assert.equal(findings.length, 1);
    assert.equal(findings[0]!.commit, tip);
    assert.equal(findings[0]!.attribution, "scanned_tip");
  });

  it("scanned_tip: a lookup that fails (not a boundary abort) names the tip, and the scan stays trusted", async () => {
    commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    const lookups = stubLookups(cache, async () => { throw new Error("log failed"); });
    const findings = await trustedFindings(cache, tip);
    assert.equal(lookups.count(), 1);
    assert.equal(findings.length, 1);
    assert.equal(findings[0]!.commit, tip);
    assert.equal(findings[0]!.attribution, "scanned_tip");
  });

  it("scanned_tip: once the scan deadline is spent the next hit skips the lookup, and the scan stays trusted", async () => {
    commitFiles(work, { "one.txt": `first ${NEEDLE}\n` });
    const tip = commitFiles(work, { "two.txt": `second ${NEEDLE} again\n` });
    syncFeature();
    let t = 0;
    const clocked = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions({ objectScanClockForTest: { now: () => t } }));
    // The first lookup answers from real git, then the scan's clock jumps past its deadline.
    const lookups = stubLookups(clocked, async (_args, original) => {
      const answer = await original();
      t += 10 ** 9;
      return answer;
    });
    const findings = await trustedFindings(clocked, tip);
    assert.equal(findings.length, 2, "two distinct blobs hit");
    assert.equal(lookups.count(), 1, "the second hit never ran the lookup");
    assert.equal(findings[0]!.attribution, "object_history");
    assert.notEqual(findings[0]!.commit, tip);
    assert.equal(findings[1]!.attribution, "scanned_tip");
    assert.equal(findings[1]!.commit, tip);
  });

  it("without the clock jump both hits are attributed through the lookup", async () => {
    commitFiles(work, { "one.txt": `first ${NEEDLE}\n` });
    const tip = commitFiles(work, { "two.txt": `second ${NEEDLE} again\n` });
    syncFeature();
    const findings = await trustedFindings(cache, tip);
    assert.deepEqual(findings.map((f) => f.attribution), ["object_history", "object_history"]);
  });

  it("path_change: a path pass finding names each commit whose diff lists the path", async () => {
    const added = commitFiles(work, { [NESTED]: "harmless\n" });
    git(work, "rm", "-q", NESTED);
    git(work, "-c", "commit.gpgsign=false", "commit", "-m", "remove");
    const removed = git(work, "rev-parse", "HEAD");
    syncFeature();
    const findings = await trustedFindings(cache, removed, NESTED);
    const forPath = findings.filter((f) => f.file === "[path withheld]");
    assert.equal(forPath.length, 2, "one finding per commit that touches the path");
    assert.deepEqual(forPath.map((f) => f.commit).sort(), [added, removed].sort());
    for (const f of forPath) {
      assert.equal(f.attribution, "path_change");
      assert.equal(f.variable, "DB_PASSWORD");
    }
    assert.ok(!JSON.stringify(findings).includes(NESTED), "no path bytes in the findings");
  });
});

describe("scanObjectsForLiterals attribution", () => {
  const literals = [NEEDLE];
  it("labels a provider-key blob hit object_history and a path hit path_change", async () => {
    const introducing = commitFiles(work, { "src/config.txt": `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    const res = await cache.scanObjectsForLiterals(bare, { tip, excludes: [base] }, literals);
    assert.ok(res.trusted);
    if (!res.trusted) return;
    assert.equal(res.findings.length, 1);
    assert.deepEqual(res.findings[0], { file: "src/config.txt", startLine: 0, commit: introducing, ruleId: "uzi-provider-key", attribution: "object_history" });
    const pathTip = commitFiles(work, { [NESTED]: "harmless\n" });
    syncFeature();
    const paths = await cache.scanObjectsForLiterals(bare, { tip: pathTip, excludes: [base] }, [NESTED]);
    assert.ok(paths.trusted && paths.findings.length === 1);
    if (paths.trusted) assert.equal(paths.findings[0]!.attribution, "path_change");
  });
});

describe("scanObjectsForLiterals dedupe order", () => {
  it("object findings come before path findings when both name the same commit", async () => {
    const introducing = commitFiles(work, { [NESTED]: `value=${NEEDLE}\n` });
    const tip = commitFiles(work, { "later.txt": "later\n" });
    syncFeature();
    const res = await cache.scanObjectsForLiterals(bare, { tip, excludes: [base] }, [NEEDLE, NESTED]);
    assert.ok(res.trusted);
    if (!res.trusted) return;
    assert.deepEqual(res.findings.map((f) => f.attribution), ["object_history", "path_change"]);
    assert.deepEqual(res.findings.map((f) => f.commit), [introducing, introducing]);
  });
});

describe("secretScanCheckpointRange merge contribution attribution", () => {
  it("detector_commit survives the merge-contribution scan: a finding the gitleaks stdin scan reports on a merge's own lines names the merge", async () => {
    // `feature` is checked out by beforeEach: one ordinary commit, then a side branch merged back with an added file.
    git(work, "checkout", "-q", "-b", "side", base);
    commitFiles(work, { "side.txt": "side\n" }, "side");
    git(work, "checkout", "-q", "feature");
    commitFiles(work, { "line.txt": "line\n" }, "line");
    git(work, "merge", "-q", "--no-ff", "--no-commit", "side");
    fs.writeFileSync(path.join(work, "evil.env"), `TOKEN=${"gh" + "p_" + randomBytes(18).toString("hex")}\n`);
    git(work, "add", "-A");
    git(work, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "evil merge");
    const merge = git(work, "rev-parse", "HEAD");
    assert.equal(git(work, "rev-list", "--parents", "-n", "1", merge).split(" ").length, 3, "a real two-parent merge");
    syncFeature();
    const res = await cache.secretScanCheckpointRange(bare, { tipSha: merge, excludeSha: base }, { literals: [] });
    assert.ok(res.trusted, JSON.stringify(res));
    const mine = res.findings.filter((f) => f.commit === merge);
    assert.ok(mine.length > 0, "a finding names the merge: " + JSON.stringify(res.findings.map((f) => f.commit)));
    for (const f of mine) assert.equal(f.attribution, "detector_commit");
    // Without the attribution the evidence module drops the whole record (a bare `(finding_on_source)` line);
    // with it, the merge reaches the feed suffix as a plain commit: no qualifier, since the detector named it.
    const first = mine[0]!;
    assert.equal(
      holdFeedSuffix({ reason: "finding_on_source", findings: [first] }, { redact: (s) => s, declaredVariables: new Set() }),
      `(finding_on_source: Gitleaks rule ${first.ruleId}, commit ${merge.slice(0, 12)})`,
    );
  });
});

describe("parseGitleaksReport attribution", () => {
  it("is detector_commit for a finding that carries a commit, and absent without one", () => {
    const [withCommit, withoutCommit] = parseGitleaksReport(
      JSON.stringify([
        { File: "a.env", StartLine: 1, Commit: "0123456789abcdef0123456789abcdef01234567", RuleID: "generic-api-key" },
        { File: "b.env", StartLine: 2, Commit: "", RuleID: "generic-api-key" },
      ]),
    );
    assert.equal(withCommit!.attribution, "detector_commit");
    assert.equal(withoutCommit!.commit, "");
    assert.equal(Object.hasOwn(withoutCommit!, "attribution"), false);
  });
});
