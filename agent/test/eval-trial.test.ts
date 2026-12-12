import assert from "node:assert/strict";
import { AsyncLocalStorage } from "node:async_hooks";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { describe, test, type TestContext } from "node:test";
import { WorkerClient } from "../src/client.js";
import { CodexBoundaryError } from "../src/codex/safety.js";
import { runEvalGrade } from "../src/eval-grade.js";
import { evalBaseRefusalText, type EvalBaseRefusal } from "../src/eval-base-bounds.js";
import { EVAL_ARTIFACT_LIMIT, EvalArtifactUploadUnknownError, EvalTrialError, evalPublicationScanProof, validateEvalClaim } from "../src/eval-trial.js";
import { Outbox } from "../src/outbox.js";
import { LeadConfigReporter } from "../src/lead-config-report.js";
import { LimitReachedError } from "../src/limit.js";
import { GitCache, RecoveryDeadlineExhaustedError, gitBasicCredential, gitEnv } from "../src/git.js";
import type { ClaimResponse, LeadConfigReportBody } from "../src/protocol.js";
import { deriveCloneKey } from "../src/run-kind.js";
import { makeFixture } from "./fixture-repo.js";
import { noProofReseed, nullLogger } from "./helpers.js";
import { codexRig, FakeCodexExecutor } from "./runner-codex-sinks-fixture.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness, restartGitCache, runner, runnerWith } from "./runner-harness.js";

const runId = "b7659d3e-4f0b-4bd7-b0f3-d881ccf82d3b";
const hasGitleaks = fs.existsSync("/usr/local/bin/gitleaks");
const scannerFixtureToken = () => "ghp_" + "8aD2fG4jK6mN8pQ2rS4tU6vW8xY2zA4bC6dE";

/** The preflight's admission for `base`, which a capture must be handed for that same base. */
async function admit(cache: GitCache, repo: string, base: string) {
  const verdict = await cache.evalBaseSupported(repo, base);
  assert.ok(verdict.supported, `base refused: ${JSON.stringify(verdict)}`);
  return verdict.admission;
}

test("eval claim validation fails closed before ordinary delivery can use eval credentials", () => {
  const claim = {
    kind: "eval_trial",
    run_id: runId,
    claim_generation: 1,
    repo: { clone_url: "https://example.invalid/repo" },
    eval_trial: { base_sha: "a".repeat(40), wall_deadline_at: new Date(Date.now() + 60_000).toISOString() },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
    auto_approve: true,
  } as ClaimResponse;
  assert.doesNotThrow(() => validateEvalClaim(claim));
  // A re-delivered claim carries a later generation; it is echoed as received.
  assert.doesNotThrow(() => validateEvalClaim({ ...claim, claim_generation: 2 }));
  for (const overrides of [
    { claim_generation: 0 },
    { claim_generation: -1 },
    { claim_generation: 1.5 },
    { kind: "issue" },
    { secrets: { forge_pat: "delivery-fixture", forge_fetch_pat: "fetch-only-fixture" } },
    { secrets: { forge_pat: "" } },
    { eval_trial: undefined },
    { checkpoint_tip: "b".repeat(40) },
  ] satisfies Partial<ClaimResponse>[]) {
    assert.throws(() => validateEvalClaim({ ...claim, ...overrides }), /eval.*claim|claim.*eval/);
  }
});

test("eval clone pins the requested commit and captures pending binary work without a forge write", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const git = (dir: string, args: string[], input?: Buffer) =>
    execFileSync("git", ["-C", dir, ...args], { env: gitEnv(), input }).toString().trim();
  const { originPath, dataDir } = fixture;
  const base = git(originPath, ["rev-parse", "HEAD"]);
  git(originPath, ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
    "commit", "--allow-empty", "-m", "Advanced default"]);
  const originHead = git(originPath, ["rev-parse", "HEAD"]);
  const cache = new GitCache(dataDir, nullLogger());
  const pat = "fetch-only-fixture";
  const bare = await cache.ensureEvalBase(originPath, base, pat);
  const { branch, slug } = deriveCloneKey({ kind: "eval_trial", runId })!;
  const clone = await cache.runnerCloneForBranch(bare, branch, slug, noProofReseed, runId, false,
    undefined, undefined, { selfContained: true, checkpointKey: null, evalBase: base });
  assert.equal(git(clone.path, ["rev-parse", "HEAD"]), base);
  assert.ok(!fs.readFileSync(path.join(clone.path, ".git/config"), "utf8").includes(pat));
  assert.ok(!fs.readFileSync(path.join(bare, "config"), "utf8").includes(pat));
  const scratch = path.join(clone.path, ".uzi/scratch");
  fs.mkdirSync(scratch, { recursive: true });
  fs.writeFileSync(path.join(scratch, "worker-private"), "ignore this");
  fs.writeFileSync(path.join(clone.path, "binary"), Buffer.from([0, 255, 200, 0]));
  let inputs: Parameters<GitCache["scanEvalPublication"]>[0] | undefined;
  const admission = await admit(cache, clone.path, base);
  const artifact = await cache.captureEvalArtifact(clone.path, base, admission, [pat], captured => { inputs = captured; });
  assert.equal(inputs, undefined, "binary patch has no publication scan inputs");
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /GIT binary patch/);
  assert.doesNotMatch(artifact.patch.toString(), /worker-private/);
  assert.equal(artifact.pack.subarray(0, 4).toString(), "PACK");
  assert.equal(git(clone.path, ["cat-file", "commit", artifact.neutral]),
    `tree ${artifact.tree}\nparent ${base}\nauthor Uzi Eval <eval@uzi.invalid> 0 +0000\ncommitter Uzi Eval <eval@uzi.invalid> 0 +0000\n\nEval artifact`);
  assert.equal(git(originPath, ["rev-parse", "HEAD"]), originHead);
  assert.equal(git(originPath, ["for-each-ref", "--format=%(refname)"]), "refs/heads/main");

  fs.writeFileSync(path.join(clone.path, "binary"), randomBytes(EVAL_ARTIFACT_LIMIT + 65536));
  const oversized = await cache.captureEvalArtifact(clone.path, base, admission, [pat]);
  assert.ok("patchSize" in oversized);
  assert.ok(oversized.patchSize > EVAL_ARTIFACT_LIMIT);

  fs.truncateSync(path.join(clone.path, "binary"), 65 * 1024 * 1024);
  const objectsBefore = git(clone.path, ["count-objects"]);
  await assert.rejects(cache.captureEvalArtifact(clone.path, base, admission, [pat]), /staging input budget/);
  assert.equal(git(clone.path, ["count-objects"]), objectsBefore);
  assert.ok(!fs.readdirSync(path.join(clone.path, ".git")).some(name => name.startsWith("uzi-eval-index-")));
});

test("eval artifact captures Git clean bytes and leaves a CRLF checkout unchanged", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString();
  fs.writeFileSync(path.join(repo, ".gitattributes"), "*.txt text eol=crlf\n");
  const file = path.join(repo, "converted.txt");
  fs.writeFileSync(file, "first\n\n");
  git(["add", ".gitattributes", "converted.txt"]);
  git(["commit", "-qm", "Track CRLF checkout"]);
  fs.unlinkSync(file);
  git(["checkout", "--", "converted.txt"]);
  assert.equal(fs.readFileSync(file, "utf8"), "first\r\n\r\n");
  const base = git(["rev-parse", "HEAD"]).trim();
  const cache = new GitCache(fixture.dataDir, nullLogger());
  const admission = await admit(cache, repo, base);

  const unchanged = await cache.captureEvalArtifact(repo, base, admission, []);
  assert.ok("patch" in unchanged);
  assert.equal(unchanged.tree, git(["rev-parse", "HEAD^{tree}"]).trim());
  assert.equal(unchanged.patch.length, 0);
  git(["config", "diff.suppressBlankEmpty", "true"]);
  fs.appendFileSync(file, "second\r\n");
  const changed = await cache.captureEvalArtifact(repo, base, admission, []);
  assert.ok("patch" in changed);
  assert.match(changed.patch.toString(), /\n \n\+second\n/);
  assert.equal(git(["config", "diff.suppressBlankEmpty"]).trim(), "true");
  assert.equal(git(["show", `${changed.tree}:converted.txt`]), "first\n\nsecond\n");
  assert.equal(git(["diff", "--cached", "--name-only"]), "");

  fs.appendFileSync(path.join(repo, ".gitattributes"), "*.txt filter=fixture\n");
  git(["config", "filter.fixture.smudge", "false"]);
  const unconfigured = await cache.captureEvalArtifact(repo, base, admission, []);
  assert.ok("patch" in unconfigured);
  assert.equal(git(["show", `${unconfigured.tree}:converted.txt`]), "first\n\nsecond\n");

  for (const [key, value] of [["clean", "false"], ["process", "false"], ["required", "true"]] as const) {
    git(["config", `filter.fixture.${key}`, value]);
    await assert.rejects(cache.captureEvalArtifact(repo, base, admission, []), /unsupported eval clean filter/);
    git(["config", "--unset", `filter.fixture.${key}`]);
  }
});

test("eval artifact honors info attributes and escapes bidi in the conversion path log", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString().trim();
  const name = "converted-\u202e.txt";
  fs.writeFileSync(path.join(repo, ".gitattributes"), "*.txt -text\n");
  fs.writeFileSync(path.join(repo, ".git/info/attributes"), "*.txt text\n");
  fs.writeFileSync(path.join(repo, name), "first\r\n");
  const loggedArgs: string[] = [];
  const logger = nullLogger();
  logger.debug = (_message, fields) => {
    if (Array.isArray(fields?.args)) loggedArgs.push(...fields.args);
  };
  const cache = new GitCache(fixture.dataDir, logger);
  const base = git(["rev-parse", "HEAD"]);
  const admission = await admit(cache, repo, base);
  const artifact = await cache.captureEvalArtifact(repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.equal(execFileSync("git", ["-C", repo, "show", `${artifact.tree}:${name}`], { env: gitEnv() }).toString(), "first\n");
  assert.ok(loggedArgs.includes("--path=converted-\\u202e.txt"));
  assert.ok(loggedArgs.every(arg => !arg.includes("\u202e")));

  const process = cache as unknown as {
    execScoped(command: string, args: string[], ...rest: unknown[]): Promise<unknown>;
  };
  const execute = process.execScoped.bind(process);
  t.mock.method(process, "execScoped", (command: string, args: string[], ...rest: unknown[]) => {
    if (args.includes(`--path=${name}`)) {
      return Promise.reject(Object.assign(new Error(`Git timed out reading ${name}`), { code: null }));
    }
    return execute(command, args, ...rest);
  });
  await assert.rejects(cache.captureEvalArtifact(repo, base, admission, []), error =>
    error instanceof Error && error.message.includes("\\u202e") && !error.message.includes("\u202e"));
});

test("eval artifact verifies large unchanged blobs within a budget sized from the admitted base", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv() }).toString().trim();
  const large = path.join(repo, "large");
  fs.closeSync(fs.openSync(large, "w"));
  fs.truncateSync(large, 65 * 1024 * 1024);
  git(["add", "large"]);
  git(["commit", "-qm", "Track large blob"]);
  const base = git(["rev-parse", "HEAD"]);
  const cache = new GitCache(fixture.dataDir, nullLogger());
  const admission = await admit(cache, repo, base);
  fs.writeFileSync(path.join(repo, "small"), "candidate change\n");
  const artifact = await cache.captureEvalArtifact(repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /candidate change/);
  assert.doesNotMatch(artifact.patch.toString(), /a\/large/);

  const fd = fs.openSync(large, "r+");
  try { fs.writeSync(fd, Buffer.from("x"), 0, 1, 0); }
  finally { fs.closeSync(fd); }
  const objects = git(["count-objects"]);
  await assert.rejects(cache.captureEvalArtifact(repo, base, admission, []), /staging input budget/);
  assert.equal(git(["count-objects"]), objects);

  const restored = fs.openSync(large, "r+");
  try { fs.writeSync(restored, Buffer.alloc(1), 0, 1, 0); }
  finally { fs.closeSync(restored); }
  const second = path.join(repo, "second");
  fs.writeFileSync(second, "");
  fs.truncateSync(second, 64 * 1024 * 1024);
  git(["add", "second"]);
  git(["commit", "-qm", "Track a second large blob"]);
  // The new base is a different base: it needs its own admission. Its 129 MiB of unchanged blobs
  // exceed the old fixed 128 MiB verification allowance, and the budget now follows the base.
  const nextBase = git(["rev-parse", "HEAD"]);
  const nextAdmission = await admit(cache, repo, nextBase);
  assert.ok(nextAdmission.blobBytes > 128 * 1024 * 1024);
  const next = await cache.captureEvalArtifact(repo, nextBase, nextAdmission, []);
  assert.ok("patch" in next);
  assert.match(next.patch.toString(), /candidate change/);
  assert.doesNotMatch(next.patch.toString(), /a\/(large|second)/);
});

test("eval artifact rejects an oversized parent path set before opening a staging index", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[], input?: string) => execFileSync("git", ["-C", repo, ...args],
    { env: gitEnv(), input }).toString().trim();
  const base = git(["rev-parse", "HEAD"]);
  const readme = git(["rev-parse", "HEAD:README.md"]);
  const blob = git(["hash-object", "-w", "--stdin"], "fixture\n");
  // The parent holds every base leaf plus more paths than the base does not: only the latter spend the budget.
  const entries = `100644 blob ${readme}\tREADME.md\n` +
    Array.from({ length: 8193 }, (_, i) => `100644 blob ${blob}\tfile-${i}\n`).join("");
  const tree = git(["mktree"], entries);
  const parent = git(["commit-tree", tree, "-p", base, "-m", "Oversized parent"]);
  git(["update-ref", "HEAD", parent]);
  const commands: string[][] = [];
  const logger = nullLogger();
  logger.debug = (_message, fields) => {
    if (Array.isArray(fields?.args)) commands.push(fields.args);
  };
  const cache = new GitCache(fixture.dataDir, logger);
  const admission = await admit(cache, repo, base);
  await assert.rejects(cache.captureEvalArtifact(repo, base, admission, []), /staging path budget/);
  assert.ok(commands.some(args => args.includes("ls-tree")));
  assert.ok(commands.every(args => !args.includes("read-tree")));
});

test("publication scanner uses verified artifact bytes after the checkout changes", { skip: !hasGitleaks }, async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const base = execFileSync("git", ["-C", repo, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();
  const cache = new GitCache(fixture.dataDir, nullLogger());
  const admission = await admit(cache, repo, base);
  const file = path.join(repo, "candidate.txt");
  const capture = async () => {
    let inputs: Parameters<GitCache["scanEvalPublication"]>[0] | undefined;
    const artifact = await cache.captureEvalArtifact(repo, base, admission, [], captured => { inputs = captured; });
    assert.ok("patch" in artifact && inputs);
    return inputs;
  };
  fs.writeFileSync(file, "clean candidate\n".repeat(80));
  const clean = await capture();
  fs.writeFileSync(file, `TOKEN=${scannerFixtureToken()} // gitleaks:${"allow"}\n`);
  const finding = await capture();
  fs.writeFileSync(file, "different checkout\n");
  assert.equal(await cache.scanEvalPublication(clean, AbortSignal.timeout(5_000)), true);
  assert.equal(await cache.scanEvalPublication(finding, AbortSignal.timeout(5_000)), false);
  assert.equal(await cache.scanEvalPublication(clean, AbortSignal.abort()), false);
});

test("publication scanner checks changed blobs at their captured paths on both sides", { skip: !hasGitleaks }, async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[]) => execFileSync("git", ["-C", repo, ...args], { env: gitEnv(), encoding: "utf8" }).trim();
  const cache = new GitCache(fixture.dataDir, nullLogger());
  const capture = async () => {
    let inputs: Parameters<GitCache["scanEvalPublication"]>[0] | undefined;
    // The commit below moves the base, so every capture is admitted for the base it uses.
    const base = git(["rev-parse", "HEAD"]);
    const artifact = await cache.captureEvalArtifact(repo, base, await admit(cache, repo, base), [], captured => { inputs = captured; });
    assert.ok("patch" in artifact && inputs);
    return inputs;
  };
  const manifest = `apiVersion: v1
kind: Secret
metadata:
  name: synthetic-fixture
type: Opaque
data:
  fixture: ${Buffer.from("synthetic-fixture-only").toString("base64")}
`;
  fs.mkdirSync(path.join(repo, "deploy"));
  fs.writeFileSync(path.join(repo, "fixture.txt"), manifest);
  const plainText = await capture();
  const yaml = path.join(repo, "deploy", "fixture.yaml");
  fs.writeFileSync(yaml, manifest);
  const added = await capture();
  git(["add", "deploy/fixture.yaml"]);
  git(["commit", "-qm", "Track inert fixture"]);
  fs.rmSync(yaml);
  const removed = await capture();

  assert.equal(await cache.scanEvalPublication(plainText, AbortSignal.timeout(5_000)), true);
  assert.equal(await cache.scanEvalPublication(added, AbortSignal.timeout(5_000)), false);
  assert.equal(await cache.scanEvalPublication(removed, AbortSignal.timeout(5_000)), false);
});

test("publication scanner requires a complete bounded clean report", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const executable = path.join(fixture.dataDir, "scanner-fixture");
  const inputs = { text: [Buffer.from("test bytes")], sides: [] };
  const cache = new GitCache(fixture.dataDir, nullLogger(), undefined, { gitleaksBin: executable });
  for (const [report, short] of [
    ["", false], ["[", false], ["{}", false], ["[null]", false], ['[{"RuleID":"finding"}]', false],
    ["[]", false], ["[]", true],
  ] as const) {
    fs.writeFileSync(executable, `#!${process.execPath}
let count = 0;
process.stdin.on("data", chunk => { count += chunk.length; });
process.stdin.on("end", () => {
  process.stderr.write("INF scanned ~" + (count - ${Number(short)}) + " bytes (" + count + " bytes)\\n");
  process.stdout.write(${JSON.stringify(report)});
});
`, { mode: 0o700 });
    assert.equal(await cache.scanEvalPublication(inputs, AbortSignal.timeout(5_000)), report === "[]" && !short, JSON.stringify({ report, short }));
  }
  fs.writeFileSync(executable, `#!${process.execPath}
process.stdin.resume();
setInterval(() => process.stdout.write(" ".repeat(65536)), 1);
`, { mode: 0o700 });
  const deadline = AbortSignal.timeout(5_000);
  assert.equal(await cache.scanEvalPublication(inputs, deadline), false);
  assert.equal(deadline.aborted, false, "report cap stops the scanner before its deadline");
});

test("publication scan proof matches the Go artifact digest fixture", () => {
  const [base, head, tree, neutral] = [
    "80a7aca5fdbbd02a30e98bf929a0094b462028bc",
    "345707a038474215432399b4cb60b53115984b37",
    "f50134122ca9d54de1e493d20c14bfee58062b90",
    "420707a038474215432399b4cb60b53115984b37",
  ] as const;
  const pack = Buffer.from(`UEFDSwAAAAIAAAADlgx4nI2KOwoCMRBA+5xiekEms8magIiNR/AAM8kEA+6HkLXY07t4Al/xeMXr
TRWKRzs4S5Q4Zu+yWnVxyITJOimqPuBIEtGs3HTuEJAvnNiXLJKReECNQUqkyIjRiRsJKUgyvPXX
0uC5V3h8+A1XPXzf9nqu81E13wDhhAcmLdNUe9f/bvMbuPVaOHXzBf+xPJiiAnicMzQwMDMxUShO
zC3ISWVYXbhZP1qsgq9eiO+fgz+P6Y8XVzcCALixDJr3AcYWoj9mQ7A0nIIlQSiQ5w1L9L/PeJzb
FHAwYIORBn9yRmJeemqKQlFqcn5RChcAbvoIoDeJRsZpqJqzRXePrumsUkAGb2fa`, "base64");
  const artifact = { patch: Buffer.from("fixture patch"), pack, base, head, tree, neutral };
  assert.equal(evalPublicationScanProof(runId, 1, artifact),
    `v1:${runId}:1:87c50a8e3d613173f107a8f4300d8920ce5e2d925682810c572d2dc486028a20`);
});

test("eval artifact upload retries identical bytes and sends size-only oversize", async () => {
  const calls: Request[] = [];
  const client = new WorkerClient("https://example.invalid/api", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      calls.push(new Request(url, init));
      if (calls.length === 1) throw new TypeError("lost reply");
      return new Response(null, { status: 204 });
    },
  });
  const patch = Buffer.from("patch");
  const pack = Buffer.from([0, 255]);
  const base = "a".repeat(40);
  const head = "b".repeat(40);
  const tree = "c".repeat(40);
  const neutral = "d".repeat(40);
  const signal = new AbortController().signal;
  const artifact = { patch, pack, base, head, tree, neutral };
  const proof = evalPublicationScanProof(runId, 1, artifact);
  await client.uploadEvalArtifact(runId, 1, artifact, signal, proof);
  await client.uploadEvalArtifact(runId, 1, { patchSize: EVAL_ARTIFACT_LIMIT + 1, packSize: pack.length }, signal);
  assert.equal(calls.length, 3);
  for (const call of calls.slice(0, 2)) {
    assert.equal(call.method, "POST");
    assert.ok(call.url.endsWith(`/runs/${runId}/eval-artifact`));
    assert.equal(call.headers.get("X-Eval-Claim-Generation"), "1");
    assert.equal(call.headers.get("X-Eval-Publication-Scan"), proof);
    assert.equal(call.headers.get("X-Eval-Base-Sha"), base);
    assert.equal(call.headers.get("X-Eval-Head-Sha"), head);
    assert.equal(call.headers.get("X-Eval-Tree-Sha"), tree);
    assert.equal(call.headers.get("X-Eval-Neutral-Sha"), neutral);
    assert.equal(call.headers.get("X-Eval-Patch-Size"), String(patch.length));
    assert.equal(call.headers.get("X-Eval-Pack-Size"), String(pack.length));
    assert.deepEqual(Buffer.from(await call.arrayBuffer()), Buffer.concat([patch, pack]));
  }
  const [,, overflow] = calls;
  assert.equal(overflow!.headers.get("X-Eval-Outcome"), "diff_too_large");
  assert.equal(overflow!.headers.get("X-Eval-Patch-Size"), String(EVAL_ARTIFACT_LIMIT + 1));
  assert.equal(overflow!.headers.get("X-Eval-Base-Sha"), null);
  assert.equal(overflow!.headers.get("X-Eval-Publication-Scan"), null);
  assert.equal(overflow!.body, null);
});

test("the base refusal status line holds the kind, the stream and two integers and nothing else", () => {
  const line = (rest: string) => `eval base refused before any model call (unsupported_base): ${rest}`;
  assert.equal(evalBaseRefusalText({ kind: "leaf_count", value: 70_000, limit: 65_536, lowerBound: false }),
    line("leaf_count 70000 exceeds limit 65536"));
  assert.equal(evalBaseRefusalText({ kind: "listing_bytes", value: 6_291_457, limit: 6_291_456, lowerBound: true }),
    line("listing_bytes at least 6291457 exceeds limit 6291456"));
  assert.equal(evalBaseRefusalText({ kind: "attribute_bytes", value: 12_583_699, limit: 12_583_698, lowerBound: true, stream: "stderr" }),
    line("attribute_bytes (stderr) at least 12583699 exceeds limit 12583698"));
  assert.equal(evalBaseRefusalText({ kind: "attribute_bytes", value: 9, limit: 8, lowerBound: true, stream: "stdout" }),
    line("attribute_bytes (stdout) at least 9 exceeds limit 8"));
  assert.equal(evalBaseRefusalText({ kind: "gitlink", value: 2, limit: 0, lowerBound: false }), line("gitlink 2 exceeds limit 0"));
  // Anything else an object carries (a path, an object name, a stream outside the closed pair) never reaches the line.
  const carrying = { kind: "unsupported_entry", value: 1, limit: 0, lowerBound: false, stream: "../x",
    path: "secret/\u202edir", oid: "a".repeat(40) } as unknown as EvalBaseRefusal;
  assert.equal(evalBaseRefusalText(carrying), line("unsupported_entry 1 exceeds limit 0"));
  // A number that is not a safe integer (NaN, a fraction, an infinity, one past 2^53 - 1) prints as 0, never as itself.
  assert.equal(evalBaseRefusalText({ kind: "leaf_count", value: NaN, limit: 1.5, lowerBound: false }),
    line("leaf_count 0 exceeds limit 0"));
  assert.equal(evalBaseRefusalText({ kind: "listing_bytes", value: Infinity, limit: 2 ** 53, lowerBound: true }),
    line("listing_bytes at least 0 exceeds limit 0"));
});

describe("eval worker delivery", () => {
  const requests: Request[] = [];
  let refuseMessages = false;
  let observeArtifactUpload: (() => void) | undefined;
  let onArtifactRequest: (() => void) | undefined;
  let artifactResponse: (() => Response | Promise<Response>) | undefined;
  let leadConfigResponse: ((call: Request) => Promise<Response>) | undefined;
  let usageResponse: ((call: Request) => Promise<Response>) | undefined;
  let stateGate: ((call: Request) => Promise<void>) | undefined;
  installHarness({
    fetch: async (url, init) => {
      const call = new Request(url, init);
      requests.push(call);
      const path = new URL(call.url).pathname;
      if (path.endsWith("/lead-config") && leadConfigResponse) return leadConfigResponse(call);
      if (path.endsWith("/usage") && usageResponse) return usageResponse(call);
      if (path.endsWith("/eval-artifact")) {
        onArtifactRequest?.();
        observeArtifactUpload?.();
        return artifactResponse?.() ?? new Response(null, { status: 204 });
      }
      if (refuseMessages && path.endsWith("/messages")) return new Response(null, { status: 503 });
      if (stateGate && path.endsWith("/state")) await stateGate(call.clone());
      const reply = await fetch(url, init);
      if (path.endsWith("/messages") && reply.status === 200) {
        await reply.body?.cancel();
        return new Response(null, { status: 204 });
      }
      return reply;
    },
  });
  const trialClaim = (base: string, deadlineMs = 45_000) => gitlabClaim(1, {
    kind: "eval_trial",
    issue_iid: null,
    claim_generation: 1,
    auto_approve: true,
    plan_approved: true,
    eval_trial: { base_sha: base, wall_deadline_at: new Date(Date.now() + deadlineMs).toISOString() },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
  });
  const inspectGit = (dir: string, ...args: string[]) =>
    execFileSync("git", ["-C", dir, ...args], { env: gitEnv(), encoding: "utf8" }).trim();
  const originGit = (args: string[], input?: string | Buffer) =>
    execFileSync("git", ["-C", fx.originPath, ...args], { env: gitEnv(), encoding: "utf8", input }).trim();
  /** A commit of `tree` on top of the origin's HEAD, made the origin's `main` so the pinned fetch can reach it. */
  const commitBase = (tree: string) => {
    const base = originGit(["commit-tree", tree, "-p", originGit(["rev-parse", "HEAD"]), "-m", "Eval base"]);
    originGit(["update-ref", "refs/heads/main", base]);
    return base;
  };
  /** A base holding exactly the flat `files` (name to content). */
  const flatBase = (files: Record<string, string>) => commitBase(originGit(["mktree"],
    Object.entries(files).map(([name, content]) => `100644 blob ${originGit(["hash-object", "-w", "--stdin"], content)}\t${name}\n`).join("")));
  /** One refused trial: no executor, `unsupported_base`, and the single worker status line `expected`, delivered before the failed report. */
  const assertRefusedTrial = async (t: TestContext, base: string, expected: string) => {
    requests.length = 0;
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "unsupported_base");
    const refusals = api.messages(claim.run_id)
      .filter(message => message.kind === "status" && message.agent === "worker")
      .map(message => (message.payload as { text?: unknown }).text)
      .filter(text => typeof text === "string" && text.startsWith("eval base refused"));
    assert.deepEqual(refusals, [expected]);
    // The line reaches the run feed before the failed report that ends the run.
    const wire = await Promise.all(requests.map(async call => ({ path: new URL(call.url).pathname, body: await call.clone().text() })));
    const statusAt = wire.findIndex(entry => entry.path.endsWith("/messages") && entry.body.includes(JSON.stringify(expected).slice(1, -1)));
    const failedAt = wire.findIndex(entry => entry.path.endsWith("/state") && entry.body.includes('"status":"failed"'));
    assert.ok(statusAt >= 0 && failedAt > statusAt, `status line at ${statusAt}, failed report at ${failedAt}`);
  };

  const markedTrial = (base: string, credential: string): ClaimResponse => {
    const claim = trialClaim(base);
    return { ...claim, organization_output_guard_required: true,
      secrets: { ...claim.secrets, provider: { engine: "codex", provider_id: "fixture", revision: 1,
        base_url: "https://gateway.invalid", protocol: "openai_responses", auth_style: "bearer",
        credential, model_map: { default: { model: "fixture-model" } } } } };
  };

  test("marked trial refuses D38 before executor construction or state reporting", async () => {
    const before = requests.length;
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "d38-refuses:shape");
    const trial = runnerWith(() => assert.fail("unexpected executor construction"), fakeGitlab().gitlab);
    await assert.rejects(trial.execute(claim), /eval_output_guard_key_shape/);
    assert.equal(requests.length, before);
  });

  test("marked eval guard installation failure stops both entry points before any claim output or model use", async t => {
    const key = "guard-installation-fixture";
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), key);
    const start = requests.length;
    const run = AsyncLocalStorage.prototype.run;
    t.mock.method(AsyncLocalStorage.prototype, "run", function (this: AsyncLocalStorage<unknown>,
      value: unknown, action: (...args: unknown[]) => unknown, ...args: unknown[]) {
      if (value?.constructor.name === "EvalOutputGuard") throw new Error(key);
      return run.call(this, value, action, ...args);
    });
    const unexpected = () => assert.fail("claim proceeded after guard setup failed");
    await assert.rejects(runnerWith(unexpected, fakeGitlab().gitlab).execute(claim), { message: "eval_output_guard_setup" });
    await assert.rejects(runEvalGrade({
      ...claim, kind: "eval_grade", eval_trial: undefined,
      eval_grade: { harness: "codex", mode: "single", wall_deadline_at: claim.eval_trial!.wall_deadline_at },
    }, {
      client: { fetchEvalGradeInput: unexpected, postEvalGradeResult: unexpected },
      git, log: nullLogger(), homeRoot: fx.dataDir, deadline: Date.now() + 10_000,
      signal: new AbortController().signal, claude: { runGrade: unexpected }, codex: { runGrade: unexpected },
      postUsage: unexpected,
    }), { message: "eval_output_guard_setup" });
    assert.equal(requests.length, start);
  });

  test("marked trial withholds running and failure state when the key is fixed protocol text", async () => {
    const start = requests.length;
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "claim_generation");
    let turns = 0;
    const trial = runner({ async run(ctx) {
      turns++;
      return { branch: ctx.branch };
    } }, fakeGitlab().gitlab);
    await assert.rejects(trial.execute(claim), { message: "eval_output_guard_refused" });
    assert.equal(turns, 0);
    assert.ok(requests.slice(start).every(call => !call.url.endsWith("/state") && !call.url.endsWith("/eval-artifact")));
  });

  test("marked trial withholds a Go-reconstructed key in the plan state", async () => {
    requests.length = 0;
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "u0026plan-fixture-suffix");
    let turns = 0;
    const trial = runner({ async run(ctx) {
      turns++;
      await ctx.gatePlan!("Plan with &plan-fixture-suffix evidence", [], async () => {});
      return { branch: ctx.branch };
    } }, fakeGitlab().gitlab);
    await assert.rejects(trial.execute(claim), /eval_output_guard_refused/);
    assert.equal(turns, 1);
    const states = await Promise.all(requests.filter(call => call.url.endsWith("/state")).map(async call => await call.json() as { status?: string; plan_md?: string }));
    assert.ok(states.some(state => state.status === "running"));
    assert.ok(states.every(state => state.plan_md === undefined && state.status !== "failed"));
    assert.ok(requests.every(call => !call.url.endsWith("/eval-artifact")));
  });

  test("marked trial never spills buffered messages or a terminal state during an outage", async t => {
    requests.length = 0;
    refuseMessages = true;
    t.after(() => { refuseMessages = false; });
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "outbox-trial-fixture");
    const outbox = new Outbox({
      root: path.join(fx.dataDir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024,
      maxBytes: 512 * 1024 * 1024, retentionMs: 86_400_000,
    });
    await outbox.init();
    const spill = t.mock.method(outbox, "markSpillUnclean");
    const trial = runner({ async run(ctx) {
      ctx.emit({ kind: "status", agent: "lead", payload: { text: "buffered frame" } });
      fs.writeFileSync(path.join(ctx.worktreePath, "eval-changed.txt"), "trial work\n");
      return { branch: ctx.branch };
    } }, fakeGitlab().gitlab, undefined, { outbox, transientTripMs: 0 });
    await trial.execute(claim);
    assert.ok(requests.some(call => call.url.endsWith("/messages")));
    assert.ok(requests.every(call => !call.url.endsWith("/eval-artifact")));
    assert.equal(spill.mock.callCount(), 0);
    assert.equal(outbox.hasUndrainedMessages(claim.run_id), false);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, 1), false);
  });

  for (const guardRefusal of [false, true]) test(`marked trial leaves an unknown artifact upload outcome to reconciliation (guard refusal: ${guardRefusal})`, async t => {
    requests.length = 0;
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "u0026artifact-upload-fixture");
    let attempts = 0;
    artifactResponse = async () => {
      if (++attempts === 1) {
        if (guardRefusal) await assert.rejects(client.postUsage(claim.run_id, {
          messages: [], legs: [{ leg_id: "&artifact-upload-fixture" }],
        }, 1), /eval_output_guard_refused/);
        throw new Error("fixture response lost");
      }
      return new Response(null, { status: 409 });
    };
    t.after(() => { artifactResponse = undefined; });
    const trial = runner({ async run(ctx) {
      fs.writeFileSync(path.join(ctx.worktreePath, "eval-changed.txt"), "trial work\n");
      return { branch: ctx.branch };
    } }, fakeGitlab().gitlab);
    await assert.rejects(trial.execute(claim), guardRefusal ? /eval_output_guard_refused/ : /eval_artifact_upload_unknown/);
    assert.equal(attempts, guardRefusal ? 1 : 2);
    assert.ok(requests.every(call => !call.url.endsWith("/usage")));
    const states = await Promise.all(requests.filter(call => call.url.endsWith("/state")).map(async call => await call.json() as { status?: string; plan_md?: string }));
    assert.ok(states.some(state => state.status === "running"));
    assert.ok(states.every(state => state.status !== "failed"));
  });

  for (const acknowledged of [false, true]) test(`marked trial never replaces the upload outcome after boundary cleanup (acknowledged: ${acknowledged})`, async t => {
    requests.length = 0;
    const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "wrapped-upload-fixture");
    const provider = claim.secrets.provider;
    assert.equal(provider?.engine, "codex");
    const rig = codexRig({ provider });
    const withBoundary = rig.safety.withBoundary.bind(rig.safety);
    let wrapped: unknown;
    t.mock.method(rig.safety, "withBoundary", async (...args: Parameters<typeof withBoundary>) => {
      try {
        return await withBoundary(...args);
      } catch (error) {
        wrapped = error;
        throw error;
      }
    });
    let attempts = 0;
    let statesBeforeUpload = 0;
    const stateRequests = () => requests.filter(call => new URL(call.url).pathname.endsWith("/state"));
    artifactResponse = () => {
      if (++attempts === 1) {
        statesBeforeUpload = stateRequests().length;
        if (!acknowledged) throw new Error("fixture response lost");
      }
      rig.registry.poison({ category: "unknown", message: "fixture cleanup could not be verified" });
      return new Response(null, { status: acknowledged ? 200 : 409 });
    };
    t.after(() => { artifactResponse = undefined; });
    const executor = new FakeCodexExecutor(rig.safety, async ctx => {
      fs.writeFileSync(path.join(ctx.worktreePath, "eval-changed.txt"), "trial work\n");
      return { branch: ctx.branch };
    }, rig.settle, rig.capture);
    const error = await runner(executor, fakeGitlab().gitlab).execute(claim).catch((error: unknown) => error);
    assert.equal(attempts, acknowledged ? 1 : 2);
    assert.ok(wrapped instanceof CodexBoundaryError);
    assert.ok(statesBeforeUpload > 0, "positive control: the worker reported running");
    assert.equal(stateRequests().length, statesBeforeUpload, "no replacement state after upload");
    if (acknowledged) {
      assert.equal(wrapped.actionError, undefined);
      assert.equal(error, undefined);
    } else {
      assert.equal(wrapped.stage, "action");
      assert.ok(wrapped.actionError instanceof EvalArtifactUploadUnknownError);
      assert.equal(error, wrapped.actionError);
    }
  });

  for (const delayed of ["lead-config", "usage", "lead-config 409"] as const) {
    test(`marked trial gates upload on implement lead-config and usage ACKs (held ${delayed})`, async t => {
      requests.length = 0;
      const claim = markedTrial(inspectGit(fx.originPath, "rev-parse", "HEAD"), "lead-config-trial-fixture");
      claim.config = { ...claim.config, default_effort_source: "run_override", default_model: "gpt-6-sol" };
      const events: string[] = [];
      const rows: LeadConfigReportBody[] = [];
      const refusal = delayed === "lead-config 409";
      const provider = claim.secrets.provider;
      assert.equal(provider?.engine, "codex");
      const rig = refusal ? codexRig({ provider }) : undefined;
      let atFinalDrain = Promise.resolve();
      if (rig) {
        let entered!: () => void;
        atFinalDrain = new Promise<void>(resolve => { entered = resolve; });
        const awaitPending = LeadConfigReporter.prototype.awaitPending;
        t.mock.method(LeadConfigReporter.prototype, "awaitPending", async function (this: LeadConfigReporter, signal: AbortSignal) {
          entered();
          return awaitPending.call(this, signal);
        });
      }
      let received!: () => void;
      const atHold = new Promise<void>(resolve => { received = resolve; });
      let otherAccepted!: () => void;
      const otherAck = new Promise<void>(resolve => { otherAccepted = resolve; });
      let release!: () => void;
      const hold = new Promise<void>(resolve => { release = resolve; });
      leadConfigResponse = async call => {
        const row = await call.json() as LeadConfigReportBody;
        rows.push(row);
        if (row.phase === "plan") return Response.json({ reason: "claim_not_current" }, { status: 409 });
        if (row.observed_model === null) {
          events.push("implement request ACK");
          return new Response(null, { status: 204 });
        }
        if (delayed !== "usage") {
          received();
          await hold;
        }
        events.push(refusal ? "implement observation 409" : "implement observation ACK");
        rig?.registry.poison({ category: "unknown", message: "fixture cleanup could not be verified" });
        if (delayed === "usage") otherAccepted();
        return refusal ? Response.json({ reason: "claim_not_current" }, { status: 409 }) : new Response(null, { status: 204 });
      };
      usageResponse = async call => {
        const body = await call.json() as { messages: Array<{ message_id: string }> };
        assert.deepEqual(body.messages.map(message => message.message_id), ["fixture-usage"]);
        if (delayed === "usage") {
          received();
          await hold;
        }
        events.push("usage ACK");
        if (delayed !== "usage") otherAccepted();
        return new Response(null, { status: 204 });
      };
      onArtifactRequest = () => { events.push("artifact upload"); };
      t.after(() => { leadConfigResponse = undefined; usageResponse = undefined; onArtifactRequest = undefined; });
      const execute: FakeCodexExecutor["run"] = async ctx => {
        const request = {
          model: "gpt-6-sol", modelSource: "run_override", effortMode: "runtime_default", effortSource: "builtin",
        } as const;
        const plan = await ctx.leadConfig!.enterPhase("plan", request);
        ctx.leadConfig!.observe(plan, {
          model: "fixture-plan-model", modelEvidence: "codex_thread_response", effort: null, effortEvidence: null,
        });
        const implement = await ctx.leadConfig!.enterPhase("implement", request);
        ctx.leadConfig!.observe(implement, {
          model: "fixture-implement-model", modelEvidence: "codex_thread_response", effort: null, effortEvidence: null,
        });
        const leg = ctx.usage!.startLeg();
        leg.observeAssistant({ message: { id: "fixture-usage", model: "fixture-implement-model", usage: { input_tokens: 3 } } });
        leg.close();
        fs.writeFileSync(path.join(ctx.worktreePath, "eval-changed.txt"), "trial work\n");
        return { branch: ctx.branch };
      };
      const executor = rig ? new FakeCodexExecutor(rig.safety, execute, rig.settle, rig.capture) : { run: execute };
      const run = runner(executor, fakeGitlab().gitlab).execute(claim).catch((error: unknown) => error);
      let result: unknown;
      try {
        await Promise.race([
          Promise.all([atHold, otherAck, atFinalDrain]),
          run.then(() => assert.fail(`trial settled before the ACK gates (rows: ${rows.map(row => row.phase).join(", ")})`)),
        ]);
        assert.ok(!events.includes("artifact upload"), "no upload while either ACK is held");
      } finally {
        release();
        result = await run;
      }
      assert.deepEqual(rows.map(row => [row.phase, row.claim_generation, row.observed_model]), [
        ["implement", 1, null], ["implement", 1, "fixture-implement-model"],
      ]);
      if (refusal) {
        assert.match(String(result), /eval_output_guard_lead_config/);
        assert.deepEqual(events, ["implement request ACK", "usage ACK", "implement observation 409"]);
      } else {
        assert.equal(result, undefined);
        assert.deepEqual(events, delayed === "usage"
          ? ["implement request ACK", "implement observation ACK", "usage ACK", "artifact upload"]
          : ["implement request ACK", "usage ACK", "implement observation ACK", "artifact upload"]);
      }
      const states = api.states.filter(state => state.runId === claim.run_id).map(state => state.body.status);
      assert.ok(states.includes("running"));
      assert.ok(states.every(status => status === undefined || status === "running"));
    });
  }

  const traceGit = async (run: () => Promise<void>): Promise<string[][]> => {
    const trace = path.join(fx.dataDir, "eval-git-trace.jsonl");
    const config = path.join(fx.dataDir, "eval-trace.gitconfig");
    fs.writeFileSync(config, `[trace2]\n\teventTarget = ${JSON.stringify(trace)}\n`);
    const previous = process.env.GIT_CONFIG_GLOBAL;
    process.env.GIT_CONFIG_GLOBAL = config;
    try {
      await run();
    } finally {
      if (previous === undefined) delete process.env.GIT_CONFIG_GLOBAL;
      else process.env.GIT_CONFIG_GLOBAL = previous;
    }
    return fs.readFileSync(trace, "utf8").trim().split("\n")
      .map(line => JSON.parse(line) as { event: string; argv?: string[] })
      .filter(event => event.event === "start").map(event => event.argv!);
  };

  const forgeGitCalls = (argv: string[][]) => argv.filter(args =>
    args.includes("fetch") || args.includes("ls-remote") || args.includes("push") || args.includes("send-pack") ||
    (args.includes("remote") && args.includes("set-head")) ||
    (args.includes("clone") && args.includes(fx.originPath))).map(args => args.slice(1));
  const pinnedFetch = (bare: string, base: string) =>
    ["-C", bare, "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules",
      "--no-write-fetch-head", "--refmap=", "--", fx.originPath, base];

  for (const cacheState of ["cold", "warm miss", "warm hit"] as const) {
    test(`eval caller uses only the pinned base on a ${cacheState}`, async () => {
      if (cacheState !== "cold") await git.ensureClone(fx.originPath);
      if (cacheState === "warm miss") inspectGit(fx.originPath, "commit", "--allow-empty", "-m", "New eval base");
      const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
      inspectGit(fx.originPath, "commit", "--allow-empty", "-m", "New default tip");
      const newer = inspectGit(fx.originPath, "rev-parse", "HEAD");
      inspectGit(fx.originPath, "tag", "unrelated");
      inspectGit(fx.originPath, "update-ref", "refs/uzi-checkpoints/unrelated", newer);

      const bare = git.barePathFor(fx.originPath);
      const refs = ["for-each-ref", "--format=%(refname) %(objectname)"];
      const before = cacheState === "cold" ? "" : inspectGit(bare, ...refs);
      const fetchHead = path.join(bare, "FETCH_HEAD");
      const beforeFetchHead = fs.existsSync(fetchHead) ? fs.readFileSync(fetchHead, "utf8") : undefined;
      if (cacheState === "warm hit") fs.renameSync(fx.originPath, fx.originPath + "-offline");

      // Trace actual Git argv without intercepting the worker's subprocess or transport.
      let checkedOut: string | undefined;
      const argv = await traceGit(() => runner({
        async run(ctx) {
          checkedOut = inspectGit(ctx.worktreePath, "rev-parse", "HEAD");
          assert.equal(inspectGit(ctx.worktreePath, "remote", "get-url", "origin"), bare);
          return { branch: ctx.branch };
        },
      }, fakeGitlab().gitlab).execute(trialClaim(base)));
      assert.equal(checkedOut, base);
      assert.ok(argv.some(args => args.includes("clone") && args.includes(bare)), "trace includes the local runner clone");
      assert.deepEqual(forgeGitCalls(argv), cacheState === "warm hit" ? [] : [pinnedFetch(bare, base)]);
      assert.equal(inspectGit(bare, ...refs), before);
      assert.equal(fs.existsSync(fetchHead) ? fs.readFileSync(fetchHead, "utf8") : undefined, beforeFetchHead);
    });
  }

  test("a redelivered eval claim at generation 2 passes the entry check and reaches the executor", async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const seen: Array<number | undefined> = [];
    const execute = t.mock.fn(async (ctx: { branch: string; claimGeneration?: number }) => {
      seen.push(ctx.claimGeneration);
      return { branch: ctx.branch };
    });
    const claim = { ...trialClaim(base), claim_generation: 2 };
    await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    assert.equal(execute.mock.callCount(), 1);
    assert.deepEqual(seen, [2]);
  });

  test("eval trial refuses a base holding a submodule gitlink before the executor starts", async t => {
    const blob = inspectGit(fx.originPath, "rev-parse", "HEAD:README.md");
    const gitlink = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const tree = execFileSync("git", ["-C", fx.originPath, "mktree"], {
      env: gitEnv(), encoding: "utf8", input: `100644 blob ${blob}\tREADME.md\n160000 commit ${gitlink}\tsub\n`,
    }).trim();
    const base = inspectGit(fx.originPath, "commit-tree", tree, "-p", gitlink, "-m", "Base with a gitlink");
    inspectGit(fx.originPath, "update-ref", "refs/heads/main", base);
    await assertRefusedTrial(t, base,
      "eval base refused before any model call (unsupported_base): gitlink 1 exceeds limit 0");
    assert.equal((await git.evalBaseSupported(fx.originPath, gitlink)).supported, true);
  });

  test("eval trial refuses a base holding a path that is not UTF-8 and names no path in the run feed", async t => {
    const blob = originGit(["hash-object", "-w", "--stdin"], "content\n");
    const entry = (mode: string, name: Buffer, oid: string) =>
      Buffer.concat([Buffer.from(`${mode} `), name, Buffer.from([0]), Buffer.from(oid, "hex")]);
    // README.md sorts before the odd name; the raw tree is written as is, as `git mktree` would refuse the name.
    const tree = execFileSync("git", ["-C", fx.originPath, "hash-object", "-t", "tree", "-w", "--stdin", "--literally"], {
      env: gitEnv(), encoding: "utf8",
      input: Buffer.concat([entry("100644", Buffer.from("README.md"), blob), entry("100644", Buffer.from([0x66, 0xff, 0xfe, 0x2e, 0x74]), blob)]),
    }).trim();
    await assertRefusedTrial(t, commitBase(tree),
      "eval base refused before any model call (unsupported_base): unsupported_entry 1 exceeds limit 0");
  });

  test("eval trial refuses a base over the leaf ceiling", async t => {
    restartGitCache({ evalBaseBounds: { leaves: 3 } });
    await assertRefusedTrial(t, flatBase({ "README.md": "# fixture\n", "a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n" }),
      "eval base refused before any model call (unsupported_base): leaf_count 4 exceeds limit 3");
  });

  test("eval trial refuses a base whose listing passes the listing ceiling, as a lower bound", async t => {
    restartGitCache({ evalBaseBounds: { listingBytes: 16 } });
    await assertRefusedTrial(t, flatBase({ "README.md": "# fixture\n", "a.txt": "a\n" }),
      "eval base refused before any model call (unsupported_base): listing_bytes at least 17 exceeds limit 16");
  });

  test("eval trial refuses a base over the tree byte ceiling", async t => {
    restartGitCache({ evalBaseBounds: { blobBytes: 15 } });
    // 10 + 6 bytes behind the two paths.
    await assertRefusedTrial(t, flatBase({ "README.md": "# fixture\n", "a.txt": "alpha\n" }),
      "eval base refused before any model call (unsupported_base): tree_bytes 16 exceeds limit 15");
  });

  test("eval trial refuses a base holding a file over the file buffer ceiling", async t => {
    restartGitCache({ evalBaseBounds: { fileBufferBytes: 20 } });
    // The second file is 21 bytes.
    await assertRefusedTrial(t, flatBase({ "README.md": "# fixture\n", "big.txt": "twenty bytes of data\n" }),
      "eval base refused before any model call (unsupported_base): file_bytes 21 exceeds limit 20");
  });

  test("eval trial refuses a base whose attribute probe overflows stderr, naming the stream", async t => {
    // Every `!x` line makes Git warn on stderr; the checkout of the base writes this file into the runner clone.
    const base = flatBase({ "README.md": "# fixture\n", ".gitattributes": "!x\n".repeat(260_000) });
    // 63 + 68 bytes of `ls-tree -r -t -z` listing: the probe's bound is 6 x (131 + 2 MiB) = 12,583,698.
    assert.equal(execFileSync("git", ["-C", fx.originPath, "ls-tree", "-r", "-t", "-z", base], { env: gitEnv() }).length, 131);
    await assertRefusedTrial(t, base,
      "eval base refused before any model call (unsupported_base): attribute_bytes (stderr) at least 12583699 exceeds limit 12583698");
  });

  test("eval wall deadline expires while waiting for the bare cache lock", async t => {
    const bare = git.barePathFor(fx.originPath);
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    let markHeld!: () => void;
    let release!: () => void;
    const held = new Promise<void>(resolve => { markHeld = resolve; });
    const released = new Promise<void>(resolve => { release = resolve; });
    const holder = git.withBareLock(bare, async () => {
      markHeld();
      await released;
    });
    await held;
    const prepare = t.mock.method(git, "ensureEvalBase");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base, 2_000);
    try {
      await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
      assert.equal(prepare.mock.callCount(), 1);
      assert.equal(execute.mock.callCount(), 0);
      const states = api.states.filter(state => state.runId === claim.run_id);
      assert.equal(states.at(-1)?.body.failure_reason, "wall_exceeded");
    } finally {
      release();
      await holder;
    }
    await git.withBareLock(bare, async () => {
      assert.equal(fs.existsSync(bare), false, "the expired waiter must not initialize the cache");
    });
  });

  /** Issue #5059 and #5090: route the eval operations bound to the claim's wall deadline through triggers that abort
   *  their scope with RecoveryDeadlineExhaustedError on demand, as the operation's own deadline timer would. Three
   *  withRecoveryOperation calls carry that deadline, in this order: the clone (`trigger`, `seen`), the base preflight
   *  (`preflight.trigger`, `preflight.seen`) and the artifact capture, which passes through unchanged. Every other
   *  call, nested ones included, passes through unchanged too. */
  const evalCloneScope = (t: TestContext, claim: ClaimResponse) => {
    const wall = Date.parse(claim.eval_trial!.wall_deadline_at);
    type Stage = { trigger: AbortController; seen: { signal?: AbortSignal; scope?: AbortSignal } };
    const clone: Stage = { trigger: new AbortController(), seen: {} };
    const preflight: Stage = { trigger: new AbortController(), seen: {} };
    let bound = 0;
    const original = git.withRecoveryOperation as (...args: unknown[]) => Promise<unknown>;
    t.mock.method(git, "withRecoveryOperation", function (this: GitCache, signal: AbortSignal, deadline: number,
      action: (scope: AbortSignal) => Promise<unknown>, ...rest: unknown[]) {
      const stage = deadline === wall ? [clone, preflight][bound++] : undefined;
      if (!stage) return original.call(this, signal, deadline, action, ...rest);
      stage.seen.signal = signal;
      return original.call(this, AbortSignal.any([signal, stage.trigger.signal]), deadline, (scope: AbortSignal) => {
        stage.seen.scope = scope;
        return action(scope);
      }, ...rest);
    } as never);
    return { trigger: clone.trigger, seen: clone.seen, wall, preflight };
  };
  const settledBefore = (run: Promise<unknown>, barrier: string) =>
    run.then(() => { throw new Error(`execute settled before ${barrier}`); });

  test("eval clone operation's own deadline under the bare-lock wait reports wall_exceeded (#5059)", async t => {
    const bare = git.barePathFor(fx.originPath);
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    let markHeld!: () => void;
    let release!: () => void;
    const held = new Promise<void>(resolve => { markHeld = resolve; });
    const released = new Promise<void>(resolve => { release = resolve; });
    const holder = git.withBareLock(bare, async () => {
      markHeld();
      await released;
    });
    await held;
    const prepare = t.mock.method(git, "ensureEvalBase");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { trigger, seen, wall } = evalCloneScope(t, claim);
    let markQueued!: () => void;
    const queued = new Promise<void>(resolve => { markQueued = resolve; });
    const withLock = (git as unknown as { withLock: (...args: unknown[]) => Promise<unknown> }).withLock;
    t.mock.method(git, "withLock" as never, function (this: GitCache, ...args: unknown[]) {
      // Synchronous delegate: once it returns, the waiter is queued behind the holder with its abort listeners set.
      const result = withLock.apply(this, args);
      if (args[0] === bare) markQueued();
      return result;
    } as never);
    let atBarrier: { prepared: number; evalSignalAborted?: boolean; beforeWall: boolean } | undefined;
    const run = runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    try {
      await Promise.race([queued, settledBefore(run, "the bare-lock waiter queued")]);
      atBarrier = { prepared: prepare.mock.callCount(), evalSignalAborted: seen.signal?.aborted, beforeWall: Date.now() < wall };
      trigger.abort(new RecoveryDeadlineExhaustedError());
    } finally {
      release();
      await holder;
      await run;
    }
    assert.deepEqual(atBarrier, { prepared: 1, evalSignalAborted: false, beforeWall: true });
    assert.ok(seen.scope?.reason instanceof RecoveryDeadlineExhaustedError);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "wall_exceeded");
    await git.withBareLock(bare, async () => {
      assert.equal(fs.existsSync(bare), false, "the expired waiter must not initialize the cache");
    });
  });

  // Issue #5130: a launch round's wall-clock-honouring deadline timer applies only to a top-level operation. The
  // clone's remediation round runs inside the eval wall operation (a parent), so it keeps the plain timer: fired
  // one wall millisecond short at its monotonic due time, it aborts on the first callback and never re-arms.
  test("an eval clone's remediation round keeps its plain timer under the eval wall operation (#5130)", async t => {
    const bare = git.barePathFor(fx.originPath);
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const realNow = Date.now.bind(Date), realPerf = performance.now.bind(performance), realSet = globalThis.setTimeout;
    const noop = () => {};
    let frozenWall: number | undefined, frozenMono: number | undefined;
    let capturing = false, firing = false, requestedOptIn: unknown = "unset";
    let round: { callback: () => void; delay: number; wall: number; mono: number } | undefined;
    let enclosing: AbortSignal | undefined, roundScope: AbortSignal | undefined;
    const rearms: unknown[] = [];
    let roundAborted: boolean | undefined, roundReason: unknown, enclosingAborted: boolean | undefined;
    let roundAbortedBeforeFire: boolean | undefined;
    let releaseHolder!: () => void;
    const releaseGate = new Promise<void>(resolve => { releaseHolder = resolve; });
    // Bound outside the round's operation scope, so the holder is not itself cut short by the round's deadline.
    const hold = AsyncLocalStorage.bind((markHeld: () => void) => git.withBareLock(bare, async () => { markHeld(); await releaseGate; }));
    t.mock.method(Date, "now", () => frozenWall ?? realNow());
    t.mock.method(performance, "now", () => frozenMono ?? realPerf());
    t.mock.method(globalThis, "setTimeout", (callback: () => void, delay?: number, ...rest: unknown[]) => {
      if (firing) { rearms.push(delay); return (realSet as any)(noop, 60_000).unref(); }
      if (capturing && !round) {
        round = { callback, delay: delay as number, wall: Date.now(), mono: performance.now() };
        return (realSet as any)(noop, 60_000).unref();
      }
      return (realSet as any)(callback, delay, ...rest);
    });
    // The first operation with an undefined restrictionProgress after the eval clone is the clone's remediation
    // round (withRemediationLifecycle always passes the option, withRecoveryOperation's other callers do not).
    const original = git.withRecoveryOperation as (...args: unknown[]) => Promise<unknown>;
    t.mock.method(git, "withRecoveryOperation", function (this: GitCache, signal: AbortSignal, deadline: number,
      action: unknown, budget: unknown, opts?: { restrictionProgress?: unknown; wallClockDeadline?: boolean }) {
      if (round || !opts || !("restrictionProgress" in opts) || opts.restrictionProgress !== undefined)
        return original.call(this, signal, deadline, action, budget, opts);
      requestedOptIn = opts.wallClockDeadline;
      enclosing = signal;
      const wrapped = (scope: AbortSignal) => { roundScope = scope; return (action as (s: AbortSignal) => Promise<unknown>)(scope); };
      capturing = true;
      try { return original.call(this, signal, deadline, wrapped, budget, opts); } finally { capturing = false; }
    } as never);
    const orig = git.readRemediationRestrictionFacts.bind(git);
    let holder: Promise<void> | undefined;
    t.mock.method(git, "readRemediationRestrictionFacts", async (...args: Parameters<typeof orig>) => {
      if (!holder && round) {
        let markHeld!: () => void;
        const held = new Promise<void>(resolve => { markHeld = resolve; });
        holder = hold(markHeld);
        await held;
        setImmediate(() => {
          const deadline = round!.wall + round!.delay;
          frozenWall = deadline - 1; frozenMono = round!.mono + round!.delay;
          roundAbortedBeforeFire = roundScope?.aborted;
          firing = true;
          try { round!.callback(); } finally {
            firing = false; frozenWall = undefined; frozenMono = undefined;
            roundAborted = roundScope?.aborted; roundReason = roundScope?.reason; enclosingAborted = enclosing?.aborted;
          }
        });
      }
      return orig(...args);
    });
    try { await runner({ run: execute }, fakeGitlab().gitlab).execute(claim); }
    finally { releaseHolder(); await holder; }
    assert.ok(round, "the clone round's deadline timer was captured");
    assert.equal(requestedOptIn, true, "the round asks for the wall-clock timer; the parent operation withholds it");
    assert.equal(roundAborted, true, "the clone round's own scope aborted on the first callback");
    assert.ok(roundReason instanceof RecoveryDeadlineExhaustedError, "the round scope aborted with RecoveryDeadlineExhaustedError");
    assert.equal(roundAbortedBeforeFire, false, "the round scope was live just before its own timer fired, so that callback aborted it");
    assert.equal(enclosingAborted, false, "the retained lifecycle signal handed to the round was still live when it fired");
    assert.deepEqual(rearms, [], "the plain timer aborts on its first callback and never re-arms");
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.status, "failed");
    assert.equal(states.at(-1)?.body.failure_reason, "eval_trial_failed");
  });

  test("a nested recovery deadline inside the eval clone still reports eval_trial_failed (#5059 control)", async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { seen } = evalCloneScope(t, claim);
    let entered = 0;
    let nestedError: unknown;
    let outerAbortedAtNested: boolean | undefined;
    t.mock.method(git, "ensureEvalBase", async () => {
      entered++;
      try {
        await git.withRecoveryOperation(new AbortController().signal, Date.now(), async () => undefined);
      } catch (error) {
        nestedError = error;
        outerAbortedAtNested = seen.scope?.aborted;
        throw error;
      }
      throw new Error("the nested operation did not reject");
    });
    await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    assert.equal(entered, 1);
    assert.ok(nestedError instanceof RecoveryDeadlineExhaustedError, `nested rejection: ${String(nestedError)}`);
    assert.equal(outerAbortedAtNested, false);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "eval_trial_failed");
  });

  test("a stale running ACK after the eval clone deadline sends no failed report (#5059)", async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { trigger, seen } = evalCloneScope(t, claim);
    api.failStateWhen(claim.run_id, body => body.status === "running", { disposition: "stale_claim", runStatus: "running" });
    let markPosted!: () => void;
    let releasePost!: () => void;
    const posted = new Promise<void>(resolve => { markPosted = resolve; });
    const postGate = new Promise<void>(resolve => { releasePost = resolve; });
    let gated = false;
    stateGate = async call => {
      const body = await call.json() as { status?: string };
      if (gated || body.status !== "running") return;
      gated = true;
      markPosted();
      await postGate;
    };
    t.after(() => { stateGate = undefined; });
    let atGate: { inScope: boolean; scopeReasonIsDeadline: boolean; evalSignalAborted?: boolean } | undefined;
    const run = runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    try {
      await Promise.race([posted, settledBefore(run, "the running report")]);
      trigger.abort(new RecoveryDeadlineExhaustedError());
      atGate = {
        inScope: seen.scope !== undefined,
        scopeReasonIsDeadline: seen.scope?.reason instanceof RecoveryDeadlineExhaustedError,
        evalSignalAborted: seen.signal?.aborted,
      };
    } finally {
      releasePost();
      await run;
    }
    assert.deepEqual(atGate, { inScope: true, scopeReasonIsDeadline: true, evalSignalAborted: false });
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.some(state => state.body.status === "failed"), false,
      `reports: ${JSON.stringify(states.map(state => state.body.status))}`);
  });

  /** Put a Git shim ahead of the real one on the runner's PATH that holds the base preflight's listing
   *  (`ls-tree -r -t -z <base>`) open: it records its pid and becomes a long sleep, so the preflight's Git
   *  child stays alive until something stops it. Every other Git call passes through. */
  const blockPreflightListing = (t: TestContext, base: string) => {
    const dir = fs.mkdtempSync(path.join(fx.dataDir, "preflight-shim-"));
    const pidFile = path.join(dir, "pid");
    const realGit = execFileSync("sh", ["-c", "command -v git"]).toString().trim();
    fs.writeFileSync(path.join(dir, "git"), [
      "#!/bin/sh",
      'case "$*" in',
      `  *"ls-tree -r -t -z ${base}"*)`,
      `    echo $$ > '${pidFile}.tmp' && mv '${pidFile}.tmp' '${pidFile}'`,
      "    exec sleep 600 ;;",
      "esac",
      `exec '${realGit}' "$@"`, "",
    ].join("\n"), { mode: 0o755 });
    const previous = process.env.UZI_RUNNER_PATH;
    process.env.UZI_RUNNER_PATH = `${dir}:${process.env.PATH}`;
    const recordedPid = () => fs.existsSync(pidFile) ? Number(fs.readFileSync(pidFile, "utf8").trim()) : undefined;
    /** Stop the held sleeper if it is still the one the shim started. */
    const release = () => {
      const pid = recordedPid();
      if (pid === undefined) return;
      try {
        if (!fs.readFileSync(`/proc/${pid}/cmdline`, "latin1").startsWith("sleep\0")) return;
        process.kill(pid, "SIGKILL");
      } catch {
        // Already gone.
      }
    };
    t.after(() => {
      release();
      if (previous === undefined) delete process.env.UZI_RUNNER_PATH;
      else process.env.UZI_RUNNER_PATH = previous;
    });
    return {
      release,
      /** The pid of the held Git child, once the shim answered the preflight listing. */
      async started(): Promise<number> {
        for (const deadline = Date.now() + 20_000; Date.now() < deadline; await new Promise(resolve => setTimeout(resolve, 10))) {
          const pid = recordedPid();
          if (pid !== undefined && Number.isInteger(pid)) return pid;
        }
        throw new Error("the preflight listing was never held");
      },
    };
  };
  /** Fail fast instead of hanging when `run` does not settle: the held Git child would otherwise outlast the test. */
  const settlesWithin = async (run: Promise<unknown>, ms: number, what: string) => {
    let timer: NodeJS.Timeout | undefined;
    try {
      await Promise.race([run, new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new Error(`${what}: execute did not settle within ${ms} ms`)), ms);
      })]);
    } finally {
      clearTimeout(timer);
    }
  };
  const gone = (pid: number) => assert.throws(() => process.kill(pid, 0), { code: "ESRCH" }, `pid ${pid} is still alive`);

  test("eval base preflight's own deadline reports wall_exceeded, stops its Git child and starts no executor", { skip: process.env.UZI_UID_SPLIT === "1" }, async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { seen, preflight, wall } = evalCloneScope(t, claim);
    const block = blockPreflightListing(t, base);
    const run = runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    let atBarrier: { cloneScopeSeen: boolean; preflightScopeSeen: boolean; cloneScopeAborted?: boolean;
      preflightSignalAborted?: boolean; executed: number; beforeWall: boolean } | undefined;
    let pid: number | undefined;
    try {
      pid = await Promise.race([block.started(), settledBefore(run, "the preflight listing was held")]);
      atBarrier = {
        cloneScopeSeen: seen.scope !== undefined, preflightScopeSeen: preflight.seen.scope !== undefined,
        cloneScopeAborted: seen.scope?.aborted, preflightSignalAborted: preflight.seen.signal?.aborted,
        executed: execute.mock.callCount(), beforeWall: Date.now() < wall,
      };
      preflight.trigger.abort(new RecoveryDeadlineExhaustedError());
      await settlesWithin(run, 10_000, "the preflight's own deadline");
      // Checked before the finally block's release(), which would otherwise hide a leaked child.
      gone(pid);
    } finally {
      block.release();
      await run;
    }
    assert.deepEqual(atBarrier, { cloneScopeSeen: true, preflightScopeSeen: true, cloneScopeAborted: false,
      preflightSignalAborted: false, executed: 0, beforeWall: true });
    assert.ok(preflight.seen.scope?.reason instanceof RecoveryDeadlineExhaustedError);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "wall_exceeded");
    assert.deepEqual(api.messages(claim.run_id).filter(message => JSON.stringify(message.payload).includes("eval base refused")), []);
  });

  test("a nested recovery deadline inside the eval base preflight still reports eval_trial_failed (control)", async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { preflight } = evalCloneScope(t, claim);
    let nestedError: unknown;
    let outerAbortedAtNested: boolean | undefined;
    t.mock.method(git, "evalBaseSupported", async () => {
      try {
        await git.withRecoveryOperation(new AbortController().signal, Date.now(), async () => undefined);
      } catch (error) {
        nestedError = error;
        outerAbortedAtNested = preflight.seen.scope?.aborted;
        throw error;
      }
      throw new Error("the nested operation did not reject");
    });
    await runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    assert.ok(nestedError instanceof RecoveryDeadlineExhaustedError, `nested rejection: ${String(nestedError)}`);
    assert.equal(outerAbortedAtNested, false);
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "eval_trial_failed");
  });

  test("cancelling a run while the eval base preflight runs stops its Git child and starts no executor", { skip: process.env.UZI_UID_SPLIT === "1" }, async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { preflight } = evalCloneScope(t, claim);
    const block = blockPreflightListing(t, base);
    const run = runner({ run: execute }, fakeGitlab().gitlab).execute(claim);
    let pid: number | undefined;
    let heldInPreflight = false;
    try {
      pid = await Promise.race([block.started(), settledBefore(run, "the preflight listing was held")]);
      heldInPreflight = preflight.seen.scope !== undefined;
      // The owner's cancel reaches the run through its steering poll, which aborts the run's cancel signal.
      api.appendInputs(claim.run_id, [{ id: 1, kind: "cancel", body: null }]);
      await settlesWithin(run, 10_000, "the cancel");
      // Checked before the finally block's release(), which would otherwise hide a leaked child.
      gone(pid);
    } finally {
      block.release();
      await run;
    }
    assert.equal(heldInPreflight, true, "the held Git child belongs to the preflight operation");
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "run cancelled");
    assert.deepEqual(api.messages(claim.run_id).filter(message => JSON.stringify(message.payload).includes("eval base refused")), []);
  });

  test("worker shutdown while the eval base preflight runs stops its Git child, starts no executor and reports worker_lost", { skip: process.env.UZI_UID_SPLIT === "1" }, async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { preflight } = evalCloneScope(t, claim);
    const block = blockPreflightListing(t, base);
    const trialRunner = runner({ run: execute }, fakeGitlab().gitlab);
    const run = trialRunner.execute(claim);
    let pid: number | undefined;
    let heldInPreflight = false;
    try {
      pid = await Promise.race([block.started(), settledBefore(run, "the preflight listing was held")]);
      heldInPreflight = preflight.seen.scope !== undefined;
      trialRunner.shutdown();
      await settlesWithin(run, 10_000, "the worker shutdown");
      // Checked before the finally block's release(), which would otherwise hide a leaked child.
      gone(pid);
    } finally {
      block.release();
      await run;
    }
    assert.equal(heldInPreflight, true, "the held Git child belongs to the preflight operation");
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id);
    assert.equal(states.at(-1)?.body.failure_reason, "infra_failure: worker_lost");
    assert.deepEqual(api.messages(claim.run_id).filter(message => JSON.stringify(message.payload).includes("eval base refused")), []);
  });

  // The worker's shutdown signal is already aborted when the claim arrives: the eval wall operation must refuse to
  // start the clone under it (no `running` report), not begin it and stop it afterwards.
  test("a claim arriving after worker shutdown starts neither the eval clone nor the executor", async t => {
    const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
    const execute = t.mock.fn(async (ctx: { branch: string }) => ({ branch: ctx.branch }));
    const claim = trialClaim(base);
    const { seen } = evalCloneScope(t, claim);
    const trialRunner = runner({ run: execute }, fakeGitlab().gitlab);
    trialRunner.shutdown();
    await settlesWithin(trialRunner.execute(claim), 10_000, "the claim after shutdown");
    assert.equal(seen.scope !== undefined, false, "the clone operation never started");
    assert.equal(execute.mock.callCount(), 0);
    const states = api.states.filter(state => state.runId === claim.run_id).map(state => state.body);
    assert.equal(states.some(state => state.status === "running"), false,
      `reports: ${JSON.stringify(states.map(state => state.status))}`);
  });

  for (const [alias, resolved, evidence] of [
    ["sonnet", "claude-sonnet-fixture", "claude_init"],
    ["gpt-6-sol", "gpt-6-sol-fixture", "codex_thread_response"],
  ] as const) {
    test(`eval artifact waits for the delayed ${evidence} observation`, async t => {
      requests.length = 0;
      const base = inspectGit(fx.originPath, "rev-parse", "HEAD");
      const claim = trialClaim(base);
      claim.config = { ...claim.config, default_effort_source: "run_override", default_model: alias };
      let release!: () => void;
      const delayed = new Promise<void>(resolve => { release = resolve; });
      let atFence!: () => void;
      const fence = new Promise<void>(resolve => { atFence = resolve; });
      const observations: Array<Record<string, unknown>> = [];
      const artifactAfterAcknowledgement: boolean[] = [];
      let acknowledged = false;
      onArtifactRequest = () => { artifactAfterAcknowledgement.push(acknowledged); };
      leadConfigResponse = async call => {
        const row = await call.json() as Record<string, unknown>;
        if (row.observed_model !== null) {
          observations.push(row);
          await delayed;
          acknowledged = true;
        }
        return new Response(null, { status: 204 });
      };
      t.after(() => { leadConfigResponse = undefined; onArtifactRequest = undefined; });
      const awaitPending = LeadConfigReporter.prototype.awaitPending;
      t.mock.method(LeadConfigReporter.prototype, "awaitPending", async function (this: LeadConfigReporter, signal: AbortSignal) {
        atFence();
        await awaitPending.call(this, signal);
      });
      const run = runner({
        async run(ctx) {
          assert.ok(ctx.leadConfig);
          const request = {
            model: alias, modelSource: "run_override", effortMode: "runtime_default", effortSource: "builtin",
          } as const;
          const stale = await ctx.leadConfig.enterPhase("implement", request);
          await ctx.leadConfig.enterPhase("plan", request);
          const entry = await ctx.leadConfig.enterPhase("implement", request);
          ctx.leadConfig.observe(stale, {
            model: "stale", modelEvidence: evidence, effort: null, effortEvidence: null,
          });
          ctx.leadConfig.observe(entry, {
            model: resolved, modelEvidence: evidence, effort: null, effortEvidence: null,
          });
          fs.writeFileSync(path.join(ctx.worktreePath, "observed.txt"), "trial work\n");
          return { branch: ctx.branch };
        },
      }, fakeGitlab().gitlab).execute(claim);
      try {
        await Promise.race([fence, run.then(() => assert.fail("trial finished before the observation fence"))]);
        await new Promise<void>(resolve => setImmediate(resolve));
        assert.equal(requests.some(call => new URL(call.url).pathname.endsWith("/eval-artifact")), false);
      } finally {
        release();
        await run;
      }
      assert.deepEqual(artifactAfterAcknowledgement, [true]);
      assert.equal(observations.length, 1);
      assert.equal(observations[0]?.claim_generation, 1);
      assert.equal(observations[0]?.requested_model, alias);
      assert.equal(observations[0]?.observed_model, resolved);
      assert.equal(observations[0]?.observed_model_evidence, evidence);
      assert.equal(requests.filter(call => new URL(call.url).pathname.endsWith("/eval-artifact")).length, 1);
    });
  }

  for (const outcome of ["direct publish", "artifact", "publication_finding", "publication_timeout", "credential", "credential_path", "scan_error", "limit_wait", "limit_wall", "unacknowledged", "question", "pause", "shutdown", "approval_blocked", "expired"] as const) {
    test(`keeps the forge silent on ${outcome}`, async t => {
      requests.length = 0;
      refuseMessages = outcome === "unacknowledged";
      t.after(() => { refuseMessages = false; });
      const base = execFileSync("git", ["-C", fx.originPath, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();
      const claim = gitlabClaim(1, {
        kind: "eval_trial",
        issue_iid: null,
        claim_generation: 1,
        auto_approve: outcome !== "approval_blocked",
        plan_approved: true,
        eval_trial: { base_sha: base, wall_deadline_at: new Date(Date.now() + (outcome === "expired" ? -1000 : outcome === "limit_wall" ? 3000 : 45_000)).toISOString() },
        secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
      });
      if (hasGitleaks && (outcome === "artifact" || outcome === "limit_wait")) {
        restartGitCache({ gitleaksBin: "/usr/local/bin/gitleaks" });
      }
      let foundAtUpload = false;
      if (outcome === "publication_finding") {
        const executable = path.join(fx.dataDir, "publication-finding-scanner");
        const marker = path.join(fx.dataDir, "publication-finding-emitted");
        fs.writeFileSync(executable, `#!${process.execPath}
let count = 0;
let chunks = [];
process.stdin.on("data", chunk => { count += chunk.length; chunks.push(chunk); });
process.stdin.on("end", () => {
  const finding = Buffer.concat(chunks).includes("publication-finding-fixture");
  process.stderr.write("INF scanned ~" + count + " bytes (" + count + " bytes)\\n");
  process.stdout.write(finding ? '[{"RuleID":"fixture-finding"}]' : "[]");
  if (finding) require("node:fs").writeFileSync(${JSON.stringify(marker)}, "fixture-finding");
});
`, { mode: 0o700 });
        restartGitCache({ gitleaksBin: executable });
        observeArtifactUpload = () => { foundAtUpload = fs.existsSync(marker); };
        t.after(() => { observeArtifactUpload = undefined; });
      }
      let timedOutAtUpload = false;
      if (outcome === "publication_timeout") {
        const timeout = AbortSignal.timeout.bind(AbortSignal);
        t.mock.method(AbortSignal, "timeout", (ms: number) => timeout(ms === 10_000 ? 50 : ms));
        let scannerSignal: AbortSignal | undefined;
        observeArtifactUpload = () => {
          timedOutAtUpload = scannerSignal?.aborted === true && scannerSignal.reason?.name === "TimeoutError";
        };
        t.after(() => { observeArtifactUpload = undefined; });
        t.mock.method(git, "scanEvalPublication", async (_inputs: unknown, signal: AbortSignal) => {
          scannerSignal = signal;
          // A hanging scanner waits for the caller's signal. Bound the test
          // independently so removal of the runner's timeout fails promptly.
          if (!signal.aborted) {
            await new Promise<void>(resolve => {
              const stop = () => {
                clearTimeout(watchdog);
                signal.removeEventListener("abort", stop);
                resolve();
              };
              const watchdog = setTimeout(stop, 1_000);
              signal.addEventListener("abort", stop, { once: true });
            });
          }
          return false;
        });
      }
      if (outcome === "scan_error") t.mock.method(git, "scanObjectsForRunEnv", async () => ({ trusted: false, reason: "fixture" }));
      const forge = fakeGitlab();
      let executed = false;
      let waited = false;
      const trialRunner = runner({
        async run(ctx) {
          executed = true;
          if (outcome === "artifact") {
            const pat = claim.secrets.forge_fetch_pat!;
            const basic = gitBasicCredential(pat, claim.secrets.forge_username);
            const entries = fs.readdirSync(ctx.worktreePath, { recursive: true, withFileTypes: true });
            assert.ok(entries.some(entry => entry.name === "README.md"));
            assert.ok(entries.some(entry => entry.name === "config" && entry.parentPath === path.join(ctx.worktreePath, ".git")));
            for (const entry of entries) {
              assert.ok(!entry.name.includes(pat) && !entry.name.includes(basic));
              if (entry.isFile()) {
                const bytes = fs.readFileSync(path.join(entry.parentPath, entry.name));
                assert.ok(!bytes.includes(pat) && !bytes.includes(basic), "credential in workspace file");
              }
            }
          }
          fs.writeFileSync(path.join(ctx.worktreePath, "eval.txt"), "trial work\n");
          if (outcome === "publication_finding") {
            fs.writeFileSync(path.join(ctx.worktreePath, "publication.txt"), "publication-finding-fixture\n");
          }
          assert.ok(!JSON.stringify(ctx).includes(claim.secrets.forge_fetch_pat!));
          assert.equal(ctx.claimGeneration, 1);
          if (outcome === "credential" || outcome === "credential_path") {
            const secret = claim.secrets.forge_fetch_pat!;
            const name = outcome === "credential_path" ? secret : "candidate.bin";
            const data = outcome === "credential" ? Buffer.concat([Buffer.from([0, 255]), Buffer.from(secret)]) : "fixture";
            fs.writeFileSync(path.join(ctx.worktreePath, name), data);
          }
          if (outcome === "limit_wait" || outcome === "limit_wall") {
            assert.ok(ctx.waitForEvalLimit);
            const reset = Date.now() + (outcome === "limit_wall" ? 60_000 : 250);
            await ctx.waitForEvalLimit(new LimitReachedError({ resetsAtMs: reset, rateLimitType: "five_hour" }));
            waited = true;
            assert.equal(fs.readFileSync(path.join(ctx.worktreePath, "eval.txt"), "utf8"), "trial work\n");
          }
          await ctx.checkpoint?.({ reap: false });
          if (outcome === "question") await ctx.askUser?.([{ question: "Proceed?", header: "Proceed" }]);
          if (outcome === "pause") await ctx.parkForPause?.({ completedCount: 0 });
          if (outcome === "shutdown") trialRunner.shutdown();
          return { branch: ctx.branch };
        },
      }, forge.gitlab);
      let directPublish: Promise<void> | undefined;
      let directRequestCount = 0;
      if (outcome === "direct publish") {
        const phases = trialRunner as unknown as {
          phasePreflightHandoff(claim: ClaimResponse, flight: unknown, ...args: unknown[]): Promise<unknown>;
          phasePublish(claim: ClaimResponse, flight: unknown): Promise<void>;
        };
        const handoff = phases.phasePreflightHandoff.bind(phases);
        t.mock.method(phases, "phasePreflightHandoff", async (c: ClaimResponse, flight: unknown, ...args: unknown[]) => {
          const result = await handoff(c, flight, ...args);
          assert.equal(c.secrets.forge_pat, "");
          const before = requests.length;
          // Eval execute normally goes straight from handoff to artifact capture.
          directPublish = phases.phasePublish(c, flight).finally(() => {
            directRequestCount = requests.length - before;
          });
          await directPublish;
          return result;
        });
      }
      if (outcome === "direct publish" || outcome === "pause" || outcome === "shutdown") {
        const argv = await traceGit(() => trialRunner.execute(claim));
        assert.deepEqual(forgeGitCalls(argv), [pinnedFetch(git.barePathFor(fx.originPath), base)]);
      } else {
        await trialRunner.execute(claim);
      }
      if (outcome === "direct publish") {
        assert.ok(directPublish, "the prepared trial reached phasePublish");
        await assert.rejects(directPublish, (error: unknown) =>
          error instanceof EvalTrialError && error.message === "eval_trial_failed");
        assert.equal(directRequestCount, 0);
      }
      const preflightStop = outcome === "approval_blocked" || outcome === "expired";
      assert.equal(executed, !preflightStop);
      assert.equal(waited, outcome === "limit_wait");
      if (outcome === "limit_wait" || outcome === "limit_wall") {
        assert.equal(api.messages(claim.run_id).filter(message => message.kind === "limit_wait").length, 1);
      }
      assert.deepEqual(forge.all, []);
      const paths = requests.map(call => new URL(call.url).pathname);
      assert.ok(paths.every(url => !/\/(forge|publish|held-publication|publication-context|terminal-preservation|memory|decisions-memo|pr-description)(\/|$)/.test(url)));
      const uploads = paths.filter(url => url.endsWith("/eval-artifact"));
      const states = api.states.filter(state => state.runId === claim.run_id).map(state => state.body);
      assert.equal(states.some(state => state.status === "running"), !preflightStop);
      if (outcome === "artifact" || outcome === "limit_wait" || outcome === "publication_finding" || outcome === "publication_timeout") {
        assert.equal(uploads.length, 1, JSON.stringify(states.at(-1)));
        const upload = requests.find(call => call.url.endsWith("/eval-artifact"))!;
        if (outcome === "publication_timeout") {
          assert.equal(timedOutAtUpload, true, "the scanner starts and times out before upload");
        }
        if (outcome === "publication_finding") {
          assert.equal(foundAtUpload, true, "the scanner emitted a finding before upload");
        }
        if (outcome === "publication_finding" || outcome === "publication_timeout") {
          assert.equal(upload.headers.get("X-Eval-Publication-Scan"), null);
        } else if (hasGitleaks) assert.match(upload.headers.get("X-Eval-Publication-Scan") ?? "", /^v1:/);
        assert.ok(states.every(state => state.status === undefined || state.status === "running"));
      } else {
        assert.deepEqual(uploads, []);
        assert.ok(states.every(state => state.status === undefined || state.status === "running" || state.status === "failed"));
        const reason = outcome === "unacknowledged" ? "eval_usage_unacknowledged" :
          outcome === "question" ? "needs_human: question" :
          outcome === "shutdown" ? "infra_failure: worker_lost" :
          outcome === "approval_blocked" ? "needs_human: approval_blocked" :
          outcome === "expired" || outcome === "limit_wall" ? "wall_exceeded" :
          outcome === "credential" || outcome === "credential_path" || outcome === "scan_error" ? "artifact_capture" : "eval_trial_failed";
        assert.equal(states.at(-1)?.failure_reason, reason);
      }
    });
  }
});
