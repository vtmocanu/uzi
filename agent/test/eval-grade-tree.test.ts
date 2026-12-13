import { deflateSync } from "node:zlib";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import * as fs from "node:fs/promises";
import path from "node:path";
import { test, type TestContext } from "node:test";
import * as v8 from "node:v8";
import * as vm from "node:vm";
import { EvalGradeArtifactMismatch, reconstructEvalGradeTree } from "../src/eval-grade-tree.js";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { RequestError, WorkerClient } from "../src/client.js";
import { isLiveEvalGradeWorkspace, runEvalGrade } from "../src/eval-grade.js";
import type { AdviceRequest } from "../src/harness.js";
import type { CodexAdviceHarnessBuildParams } from "../src/codex/codex-executor.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { decodeEvalGradeInput, EVAL_GRADE_BRIEF, EVAL_GRADE_SCHEMA, EVAL_PAIRWISE_BRIEF, validatePairwiseResult, type EvalGradeClaim } from "../src/eval-grade-contract.js";
import { GitCache, gitEnv } from "../src/git.js";
import { listingFixturePaths, makeFixture, makeScratchRoot } from "./fixture-repo.js";
import { realProcfsSkip } from "./real-procfs.js";
import { latchResidueQuarantine, resetResidueQuarantineForTests } from "../src/residue-quarantine.js";
import { nullLogger, recordingLogger } from "./helpers.js";

type EvalBaseBounds = { leaves?: number; listingBytes?: number; blobBytes?: number };
const checkExportDescriptors = process.platform === "linux" && !realProcfsSkip("eval grade export file descriptors");

async function setup(t: TestContext, evalBaseBounds?: EvalBaseBounds) {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const git = (...args: string[]) => execFileSync("git", ["-C", fixture.originPath, ...args],
    { env: gitEnv(), maxBuffer: 256 * 1024 * 1024 });
  const gitInput = (input: Buffer | string, ...args: string[]) => execFileSync("git", ["-C", fixture.originPath, ...args],
    { env: gitEnv(), input, maxBuffer: 256 * 1024 * 1024 });
  const cache = new GitCache(fixture.dataDir, nullLogger(), undefined, evalBaseBounds ? { evalBaseBounds } : {});
  const baseSha = git("rev-parse", "HEAD").toString().trim();
  const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
  const reconstruct = (treeSha: string, patch: Buffer, signal = new AbortController().signal) =>
    reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch }, directory,
      Date.now() + 10_000, signal);
  return { fixture, git, gitInput, cache, baseSha, directory, reconstruct };
}

test("reconstructs an exact base with binary, executable, and symlink entries without checkout attributes", async t => {
  const { fixture, git, cache, baseSha, directory, reconstruct } = await setup(t);
  const binary = Buffer.from([0, 255, 127, 0]);
  await fs.writeFile(path.join(fixture.originPath, ".gitattributes"), "data export-ignore\n");
  await fs.writeFile(path.join(fixture.originPath, "data"), binary, { mode: 0o755 });
  await fs.symlink("data", path.join(fixture.originPath, "link"));
  git("add", ".");
  const tree = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  git("commit", "-m", "Move origin beyond the pinned base");
  const checkout = await reconstruct(tree, patch);
  assert.deepEqual(await fs.readFile(path.join(checkout, "data")), binary);
  assert.equal((await fs.stat(path.join(checkout, "data"))).mode & 0o111, 0o111);
  assert.equal(await fs.readlink(path.join(checkout, "link")), "data");
  assert.deepEqual(await fs.readdir(directory), ["tree"]);
  await assert.rejects(fs.stat(path.join(checkout, ".git")), { code: "ENOENT" });
  const bare = await cache.ensureEvalBase(fixture.originPath, baseSha);
  assert.throws(() => execFileSync("git", ["-C", bare, "cat-file", "-e", tree], { stdio: "ignore" }));
});

test("rejects malformed patches, tree mismatches, escaping links and aborted work", async t => {
  const { fixture, git, baseSha, directory, reconstruct } = await setup(t);
  await fs.symlink("../outside", path.join(fixture.originPath, "link"));
  git("add", "link");
  const tree = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  await assert.rejects(reconstruct(tree, Buffer.from("invalid patch")), /artifact_mismatch/);
  await assert.rejects(reconstruct("f".repeat(40), patch), /artifact_mismatch/);
  await assert.rejects(reconstruct(tree, patch, AbortSignal.abort(new Error("cancelled"))), /cancelled/);
  assert.deepEqual(await fs.readdir(directory), []);
  await assert.rejects(reconstruct(tree, patch), /symlink escapes tree/);
  assert.deepEqual(await fs.readdir(directory), ["tree"]);
});

for (const provider of [false, true]) test(`worker fixture grades an unchanged blinded Claude prompt (${provider ? "provider" : "native"})`, async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Graded tree\n");
  git("add", "README.md");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  const prompt = "Frozen issue and proposed change";
  const grade = { rubric_version: 1, verdict: "pass", findings: [],
    criteria: Object.fromEntries(["solves_issue", "acceptance_criteria", "correctness", "tests", "scope_discipline",
      "maintainability"].map(name => [name, { score: 4, evidence: "Observed in the export" }])) };
  const results: unknown[] = [];
  const resultBodies: string[] = [];
  const requests: string[] = [];
  const { logger: log, lines } = recordingLogger();
  let offeredTree = treeSha;
  const client = new WorkerClient("http://worker.invalid", "fixture-join", "test", log, {
    fetch: async (url, init) => {
      const endpoint = new URL(String(url)).pathname;
      assert.equal(new Headers(init?.headers).get("X-Eval-Claim-Generation"), "3");
      requests.push(`${init?.method} ${endpoint}`);
      if (init?.method === "GET") return Response.json({
        prompt, patch: patch.toString("base64"), base_sha: baseSha, tree_sha: offeredTree,
      });
      const body = String(init?.body);
      resultBodies.push(body);
      results.push(JSON.parse(body));
      return new Response(null, { status: 204 });
    },
  });
  let calls = 0;
  let malformed = false;
  let leaksKey = false;
  let duplicateFinding = false;
  let roundedScore = false;
  // The carrier a native run hands over instead of the grade, when a case sets it.
  let nativeCarrier: unknown;
  let rubricVersionToken: string | undefined;
  const usage: Record<string, unknown>[] = [];
  const key = "fixture-gateway-credential";
  const observedModel = provider ? "gateway/reviewer" : "sonnet";
  const queryFn = (async function* ({ prompt: stream, options }) {
    calls++;
    assert.notEqual(typeof stream, "string");
    for await (const frame of stream) assert.deepEqual(frame, {
      type: "user", message: { role: "user", content: prompt },
      parent_tool_use_id: null,
    });
    const workspace = path.dirname(options!.cwd!);
    assert.equal(isLiveEvalGradeWorkspace(path.relative(process.cwd(), workspace)), true);
    assert.equal(await fs.readFile(path.join(options!.cwd!, "README.md"), "utf8"), "Graded tree\n");
    assert.deepEqual(await fs.readdir(options!.cwd!), ["README.md"]);
    assert.equal(options!.env!.ANTHROPIC_BASE_URL, provider ? "https://gateway.example.test" : undefined);
    assert.equal(options!.env!.ANTHROPIC_API_KEY, provider ? key : undefined);
    assert.equal(options!.env!.CLAUDE_CODE_OAUTH_TOKEN, provider ? undefined : claim.secrets.anthropic_oauth_token);
    assert.equal(options!.model, "sonnet");
    // A native grade asks the SDK for the grade schema and reads its carrier; a provider-bound grade asks for none.
    assert.deepEqual(options!.outputFormat, provider ? undefined : { type: "json_schema", schema: EVAL_GRADE_SCHEMA });
    yield { type: "system", subtype: "init", session_id: "grade", model: observedModel, tools: ["Read", "Grep", "Glob"],
      mcp_servers: [], plugins: [], agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"] };
    const modelUsage = provider ? { [key]: { inputTokens: 3, costUSD: 2 } } : undefined;
    if (rubricVersionToken) {
      const text = JSON.stringify(grade).replace('"rubric_version":1', `"rubric_version":${rubricVersionToken}`);
      yield { type: "result", subtype: "success", is_error: false, result: text, structured_output: JSON.parse(text), modelUsage };
    } else if (roundedScore) {
      const text = JSON.stringify(grade).replace('"score":4', '"score":4.0000000000000001');
      yield { type: "result", subtype: "success", is_error: false, result: text, modelUsage };
    } else if (duplicateFinding) {
      const text = JSON.stringify(grade).replace('"findings":[]',
        `"findings":["\\u0066${key.slice(1)}"],"findings":[]`);
      yield { type: "result", subtype: "success", is_error: false, result: text, modelUsage };
    } else if (leaksKey) {
      const escaped = JSON.stringify({ ...grade, findings: [key] }).replace(key, "\\u0066" + key.slice(1));
      yield { type: "result", subtype: "success", is_error: false, result: escaped, modelUsage };
    } else if (provider) {
      yield { type: "result", subtype: "success", is_error: false, result: JSON.stringify(malformed ? { verdict: "approve" } : grade), modelUsage };
    } else {
      // The native result text is prose: only the SDK's carrier is read.
      yield { type: "result", subtype: "success", is_error: false, result: "Graded. The grade is in the structured output.",
        structured_output: nativeCarrier ?? (malformed ? { verdict: "approve" } : grade), modelUsage };
    }
  }) as SdkQueryFn;
  const claude = new ClaudeCrossCheck(log, { secretPaths: ["/run/secrets"], queryFn });
  const claim = { kind: "eval_grade", run_id: "frozen", repo: { clone_url: fixture.originPath },
    claim_generation: 3, config: { default_model: "sonnet" },
    secrets: { forge_pat: "", ...(provider ? { provider: {
      engine: "claude", provider_id: "gateway-fixture", revision: 2, base_url: "https://gateway.example.test",
      protocol: "anthropic_messages", auth_style: "x_api_key", credential: key,
      model_map: { haiku: { model: "gateway/haiku" }, opus: { model: "gateway/opus" }, sonnet: { model: "gateway/reviewer" } },
    } } : { anthropic_oauth_token: "fixture-claude-token" }) },
    eval_grade: { mode: "single", harness: "claude", wall_deadline_at: new Date(Date.now() + 10_000).toISOString() },
    issue_description: "candidate identity must stay out of the prompt",
  } as EvalGradeClaim;
  const run = () => runEvalGrade(claim, {
    client, git: cache, claude, log, homeRoot: directory, deadline: Date.now() + 10_000,
    signal: new AbortController().signal, postUsage: async entry => { usage.push(entry); },
    codex: { runGrade: async () => { assert.fail("unexpected Codex dispatch"); } },
  });
  await run();
  malformed = true;
  await run();
  offeredTree = "f".repeat(40);
  await run();
  assert.equal(calls, 2);
  assert.deepEqual(results, [provider ? { resolved_model: observedModel, result: grade } : grade, {}, { rubric_version: 1, verdict: "unknown", reason: "artifact_mismatch" }]);
  assert.deepEqual(requests, Array.from({ length: 3 }, () => [
    "GET /api/worker/runs/frozen/eval-grade-input", "POST /api/worker/runs/frozen/eval-grade-result",
  ]).flat());
  if (provider) {
    const usageWire = JSON.stringify(usage);
    assert.ok(usageWire.includes("inputTokens"));
    assert.ok(!usageWire.includes(key));
    assert.ok(!usageWire.includes("costUSD"));
    offeredTree = treeSha;
    leaksKey = true;
    await run();
    assert.equal(calls, 3);
    assert.deepEqual(results.at(-1), {});
    duplicateFinding = true;
    await run();
    assert.equal(calls, 4);
    assert.deepEqual(results.at(-1), { resolved_model: observedModel, result: grade });
    assert.ok(!resultBodies.at(-1)!.includes("\\u0066" + key.slice(1)), "discarded duplicate-member bytes must never be uploaded");
    roundedScore = true;
    await run();
    assert.equal(calls, 5);
    assert.deepEqual(results.at(-1), {}, "fractional source must remain malformed after decoding");
    for (const token of ["1.0", "1.0000000000000001", "1e0", '1e0,"rubric_version":1']) {
      rubricVersionToken = token;
      await run();
      assert.deepEqual(results.at(-1), {}, `rubric_version source token ${token} must remain malformed`);
    }
    assert.equal(calls, 9);
    claim.secrets.anthropic_oauth_token = "contradictory-credential";
    await run();
    assert.equal(calls, 9);
    assert.deepEqual(results.at(-1), { rubric_version: 1, verdict: "unknown", reason: "reviewer_unavailable" });
  } else {
    // A native token in the carrier refuses the grade whatever its length or spelling, and reaches neither the posted
    // body nor a log line. Each case claims its own token.
    const withEvidence = (text: string) => ({ ...grade, criteria: { ...grade.criteria, tests: { score: 4, evidence: text } } });
    const cases: Array<[string, string, unknown]> = [];
    const eight = ["native", "token", "alpha"].join("-");
    cases.push(["8 or more characters in evidence only", eight, withEvidence(`Observed ${eight} in the export`)]);
    const other = ["native", "token", "bravo"].join("-");
    cases.push(["8 or more characters in a finding only", other, { ...grade, findings: [`The export mentions ${other}`] }]);
    const quoted = ["ab", "cd"].join('"');
    cases.push(["under 8 characters with a quote, in evidence", quoted, withEvidence(`Observed ${quoted} in the export`)]);
    offeredTree = treeSha;
    for (const [name, token, carrier] of cases) {
      const before: number = calls;
      claim.secrets.anthropic_oauth_token = token;
      nativeCarrier = carrier;
      await run();
      assert.equal(calls, before + 1, `${name}: the model ran`);
      assert.deepEqual(results.at(-1), {}, name);
      const wire = [resultBodies.at(-1)!, JSON.stringify(usage), JSON.stringify(lines)];
      const escaped = JSON.stringify(token).slice(1, -1);
      assert.ok(wire.every(text => !text.includes(token) && !text.includes(escaped)), `${name}: the token reached the body, a usage payload or a log line`);
    }
    nativeCarrier = undefined;
  }
  assert.deepEqual(await fs.readdir(directory), []);
});

test("Codex grade release sends only its capability and rejects a cross-mode response", async () => {
  const client = new WorkerClient("http://worker.invalid", "fixture-join", "test", nullLogger(), {
    fetch: async (url, init) => {
      assert.equal(new URL(String(url)).pathname, "/api/worker/runs/grade/codex/release");
      assert.equal(init?.method, "POST");
      assert.deepEqual(JSON.parse(String(init?.body)), { capability: "fixture-release-capability" });
      return Response.json({ auth_mode: "subscription", access_token: "fixture-access", generation: 5,
        chatgpt_account_id: "fixture-account", chatgpt_plan_type: null });
    },
  });
  const signal = new AbortController().signal;
  const released = await client.releaseEvalGradeCodex("grade", "fixture-release-capability", "subscription", signal);
  assert.equal(released.auth_mode, "subscription");
  assert.equal(released.access_token, "fixture-access");
  await assert.rejects(client.releaseEvalGradeCodex("grade", "fixture-release-capability", "api_key", signal),
    /invalid codex credential response/);
});

test("a grade waiting on a warm bare rechecks the residue latch after acquiring its lock", async t => {
  const { fixture, cache, git, baseSha, directory, reconstruct } = await setup(t);
  const bare = await cache.ensureEvalBase(fixture.originPath, baseSha);
  let acquired!: () => void;
  let unlock!: () => void;
  const holding = new Promise<void>(resolve => { acquired = resolve; });
  const release = new Promise<void>(resolve => { unlock = resolve; });
  const owner = cache.withBareLock(bare, async () => {
    acquired();
    await release;
  });
  await holding;
  const tree = git("rev-parse", "HEAD^{tree}").toString().trim();
  const pending = assert.rejects(reconstruct(tree, Buffer.from("invalid patch")), /worker_residue_blocked/);
  try {
    latchResidueQuarantine({ site: "fixture", cause: "fixture stopped source" }, nullLogger());
  } finally {
    unlock();
  }
  try {
    await owner;
    await pending;
    assert.deepEqual(await fs.readdir(directory), []);
  } finally {
    resetResidueQuarantineForTests();
  }
});

test("checks advertised binary delta output before invoking the cache", async t => {
  const { cache, baseSha, directory } = await setup(t);
  const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~";
  // Source size 1, target size 2^28. There is no blob or delta operation to execute.
  const delta = Buffer.from([1, 128, 128, 128, 128, 1]);
  const compressed = deflateSync(delta);
  const padded = Buffer.alloc(Math.ceil(compressed.length / 4) * 4);
  compressed.copy(padded);
  let encoded = String.fromCharCode(64 + compressed.length);
  for (let offset = 0; offset < padded.length; offset += 4) {
    let word = padded.readUInt32BE(offset);
    let group = "";
    for (let digit = 0; digit < 5; digit++) {
      group = alphabet[word % 85]! + group;
      word = Math.floor(word / 85);
    }
    encoded += group;
  }
  const patch = Buffer.from("GIT binary patch\ndelta 6\n" + encoded + "\n\n");
  const fetch = t.mock.method(cache, "ensureEvalBase", async () => {
    assert.fail("oversized expanded blob reached the cache");
  });
  await assert.rejects(reconstructEvalGradeTree(cache, {
    repoUrl: "/fixture", baseSha, treeSha: baseSha, patch,
  }, directory, Date.now() + 10_000, new AbortController().signal), /artifact_mismatch/);
  assert.equal(fetch.mock.callCount(), 0);
});


test("counts UTF-8 user content and the system brief toward the same prompt budget", () => {
  const prefix = "a".repeat(512 * 1024 - Buffer.byteLength(EVAL_GRADE_BRIEF) - 2);
  const input = { base_sha: "a".repeat(40), tree_sha: "b".repeat(40), patch: "YQ==", prompt: prefix + "é" };
  assert.equal(decodeEvalGradeInput(input).prompt, input.prompt);
  assert.throws(() => decodeEvalGradeInput({ ...input, prompt: input.prompt + "a" }), /invalid eval grade input/);
});

test("accepts the bounded binary delta Git generated from a pinned base", async t => {
  const { fixture, git, cache, directory } = await setup(t);
  const data = Buffer.alloc(8_192);
  for (let i = 0; i < data.length; i++) data[i] = (31 * i + (i >>> 3)) & 255;
  const blob = path.join(fixture.originPath, "binary");
  await fs.writeFile(blob, data);
  git("add", "binary");
  git("commit", "-m", "Base binary");
  const baseSha = git("rev-parse", "HEAD").toString().trim();
  data[20] = data[20]! ^ 255;
  await fs.writeFile(blob, data);
  git("add", "binary");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  assert.match(patch.toString(), /^delta \d+$/m);
  const checkout = await reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch },
    directory, Date.now() + 10_000, new AbortController().signal);
  assert.deepEqual(await fs.readFile(path.join(checkout, "binary")), data);
});


const GIT_BASE85 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~";
const PATCH_EXPANSION_LIMIT = 128 * 1024 * 1024;
const LISTING_ALLOWANCE = 2 * 1024 * 1024;

/** The body lines of a git binary patch: a length letter, then five base85 digits per four bytes. */
function binaryPatchLines(data: Buffer): string {
  let lines = "";
  for (let start = 0; start < data.length; start += 52) {
    const part = data.subarray(start, start + 52);
    lines += String.fromCharCode(part.length <= 26 ? 64 + part.length : 70 + part.length);
    const padded = Buffer.alloc(Math.ceil(part.length / 4) * 4);
    part.copy(padded);
    for (let offset = 0; offset < padded.length; offset += 4) {
      let word = padded.readUInt32BE(offset);
      let group = "";
      for (let digit = 0; digit < 5; digit++) {
        group = GIT_BASE85[word % 85]! + group;
        word = Math.floor(word / 85);
      }
      lines += group;
    }
    lines += "\n";
  }
  return lines;
}

/** A literal section advertising `total` bytes, with a valid deflated body of that many zeros. */
function literalPatch(total: number): Buffer {
  return Buffer.from(`GIT binary patch\nliteral ${total}\n${binaryPatchLines(deflateSync(Buffer.alloc(total)))}\n`);
}

function deltaVarint(value: number): Buffer {
  const bytes: number[] = [];
  do {
    const low = value % 128;
    value = Math.floor(value / 128);
    bytes.push(value > 0 ? low | 128 : low);
  } while (value > 0);
  return Buffer.from(bytes);
}

/**
 * A delta section whose advertised instruction-stream size plus the target size in its header is
 * `total`: source size 1, a target size of whatever remains, and one copy of a single byte.
 */
function deltaPatch(total: number): Buffer {
  for (let size = 1; ; size++) {
    const stream = Buffer.concat([deltaVarint(1), deltaVarint(total - size), Buffer.from([0x91, 0x00, 0x01])]);
    if (stream.length === size) {
      return Buffer.from(`GIT binary patch\ndelta ${size}\n${binaryPatchLines(deflateSync(stream))}\n`);
    }
  }
}

for (const kind of ["literal", "delta"] as const) test(`a binary ${kind} patch may expand to 128 MiB and no further, whatever the base ceilings`, async t => {
  const { cache, baseSha, directory } = await setup(t);
  assert.ok(cache.evalBaseCeilings.blobBytes > PATCH_EXPANSION_LIMIT, "the base ceilings must not be what refuses");
  const sentinel = new Error("reached ensureEvalBase");
  const ensure = t.mock.method(cache, "ensureEvalBase", async () => { throw sentinel; });
  const run = (patch: Buffer) => reconstructEvalGradeTree(cache, { repoUrl: "/fixture", baseSha, treeSha: baseSha, patch },
    directory, Date.now() + 10_000, new AbortController().signal);
  const build = kind === "literal" ? literalPatch : deltaPatch;
  await assert.rejects(run(build(PATCH_EXPANSION_LIMIT + 1)), (error: unknown) => error instanceof EvalGradeArtifactMismatch);
  assert.equal(ensure.mock.callCount(), 0, "an over-limit patch must be refused before the cache is touched");
  await assert.rejects(run(build(PATCH_EXPANSION_LIMIT)), (error: unknown) => error === sentinel);
  assert.equal(ensure.mock.callCount(), 1, "a patch at the limit must reach the cache");
});

async function countFiles(root: string): Promise<number> {
  return (await fs.readdir(root, { recursive: true, withFileTypes: true })).filter(entry => entry.isFile()).length;
}

/** The refusal is an ordinary error, never an artifact mismatch, and it leaves no export behind. */
async function assertRefused(run: Promise<unknown>, pattern: RegExp, directory: string): Promise<void> {
  await assert.rejects(run, (error: unknown) => {
    assert.ok(error instanceof Error && !(error instanceof EvalGradeArtifactMismatch), String(error));
    assert.match(error.message, pattern);
    return true;
  });
  assert.deepEqual(await fs.readdir(directory), [], "a refused tree must not start an export");
}

/** A base commit holding `files` beside the README, and a change of the README as the graded patch. */
async function gradeReadmeChange(t: TestContext, bounds: EvalBaseBounds, files: Record<string, string> = {}) {
  const { fixture, git, cache, directory } = await setup(t, bounds);
  for (const [name, content] of Object.entries(files)) {
    await fs.mkdir(path.dirname(path.join(fixture.originPath, name)), { recursive: true });
    await fs.writeFile(path.join(fixture.originPath, name), content);
  }
  git("add", ".");
  git("commit", "-m", "Base with more files");
  const baseSha = git("rev-parse", "HEAD").toString().trim();
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Changed\n");
  git("add", "README.md");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  const run = () => reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch }, directory,
    Date.now() + 10_000, new AbortController().signal);
  return { git, baseSha, directory, run };
}

test("a base over the leaf ceiling is refused and one at it is graded", async t => {
  const files = { a: "one\n", b: "two\n" };
  const refused = await gradeReadmeChange(t, { leaves: 2 }, files);
  await assertRefused(refused.run(), /base exceeds leaf limit/, refused.directory);
  const admitted = await gradeReadmeChange(t, { leaves: 3 }, files);
  const checkout = await admitted.run();
  assert.equal(await fs.readFile(path.join(checkout, "README.md"), "utf8"), "Changed\n");
  assert.equal(await countFiles(checkout), 3);
});

test("the base listing ceiling is measured over the whole `ls-tree -r -t -z` listing, directory rows included", async t => {
  const files = { "d/f": "hello\n" };
  // 63 (README.md) + 55 (the d tree row) + 57 (d/f): without the directory row it would be 120.
  const refused = await gradeReadmeChange(t, { listingBytes: 174 }, files);
  assert.equal(refused.git("ls-tree", "-r", "-t", "-z", refused.baseSha).length, 175);
  await assertRefused(refused.run(), /base listing exceeds byte limit/, refused.directory);
  const admitted = await gradeReadmeChange(t, { listingBytes: 175 }, files);
  assert.equal(await countFiles(await admitted.run()), 2);
});

test("the base blob ceiling sums the blob behind every path, a shared blob once per path", async t => {
  // README.md and copy are one 10-byte blob: 20 bytes by path, 10 by object.
  const files = { copy: "# fixture\n" };
  const refused = await gradeReadmeChange(t, { blobBytes: 19 }, files);
  assert.equal(refused.git("rev-parse", "HEAD:copy").toString(), refused.git("rev-parse", "HEAD:README.md").toString());
  await assertRefused(refused.run(), /base exceeds blob byte limit/, refused.directory);
  const admitted = await gradeReadmeChange(t, { blobBytes: 20 }, files);
  assert.equal(await countFiles(await admitted.run()), 2);
});

/** Stage `count` empty files under new/ on top of the fixture base. */
async function stageNewPaths(t: TestContext, count: number) {
  const { git, gitInput, cache, fixture, baseSha, directory } = await setup(t);
  const empty = gitInput("", "hash-object", "-w", "--stdin").toString().trim();
  gitInput(Array.from({ length: count }, (_, i) => `100644 ${empty}\tnew/${String(i).padStart(5, "0")}\n`).join(""),
    "update-index", "--add", "--index-info");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  assert.ok(patch.length < 2 * 1024 * 1024, "the patch must stay under the artifact limit so only the path count can refuse");
  return { directory, run: () => reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch },
    directory, Date.now() + 60_000, new AbortController().signal) };
}

test("a patch adding 8,193 paths is refused and one adding 8,192 is exported", async t => {
  const refused = await stageNewPaths(t, 8193);
  await assertRefused(refused.run(), /tree exceeds path limit/, refused.directory);
  const admitted = await stageNewPaths(t, 8192);
  const checkout = await admitted.run();
  assert.equal(await countFiles(checkout), 8192 + 1);
});

test("the graded export budget is the base's blob bytes plus 128 MiB, to the byte", async t => {
  const { fixture, git, cache, baseSha } = await setup(t);
  // The base holds only the 10-byte README: a 128 MiB literal fills the budget exactly.
  await fs.writeFile(path.join(fixture.originPath, "zeros"), Buffer.alloc(PATCH_EXPANSION_LIMIT));
  git("add", "zeros");
  const fits = { treeSha: git("write-tree").toString().trim(),
    patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha) };
  assert.ok(fits.patch.includes("literal 134217728\n"), "the literal must sit exactly at the patch expansion limit");
  await fs.writeFile(path.join(fixture.originPath, "one-more"), "x");
  git("add", "one-more");
  const over = { treeSha: git("write-tree").toString().trim(),
    patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha) };
  const run = async (artifact: { treeSha: string; patch: Buffer }) => {
    const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
    return { directory, result: reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, ...artifact },
      directory, Date.now() + 60_000, new AbortController().signal) };
  };
  const refused = await run(over);
  await assertRefused(refused.result, /eval grade tree exceeds byte limit/, refused.directory);
  const admitted = await run(fits);
  const checkout = await admitted.result;
  assert.equal((await fs.stat(path.join(checkout, "zeros"))).size, PATCH_EXPANSION_LIMIT);
  assert.equal(await fs.readFile(path.join(checkout, "README.md"), "utf8"), "# fixture\n");
});

test("the graded listing may grow by 2 MiB over the base's, directory rows included", async t => {
  const { fixture, git, gitInput, cache, baseSha } = await setup(t);
  const origin = fixture.originPath;
  const blob = gitInput("deep\n", "hash-object", "-w", "--stdin").toString().trim();
  const listingBytes = (tree: string) => git("ls-tree", "-r", "-t", "-z", tree).length;
  const allowance = listingBytes(baseSha) + LISTING_ALLOWANCE;
  const stage = (count: number) => {
    git("read-tree", baseSha);
    const names = listingFixturePaths("a", count);
    gitInput(names.map(name => `100644 ${blob}\t${name}\n`).join(""), "update-index", "--add", "--index-info");
    const treeSha = git("write-tree").toString().trim();
    const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
    // Plain git applies the patch to the base and lands on the same tree: only the listing can refuse.
    const probe = { ...gitEnv(), GIT_INDEX_FILE: path.join(origin, ".git", "probe-index") };
    execFileSync("git", ["-C", origin, "read-tree", baseSha], { env: probe });
    execFileSync("git", ["-C", origin, "apply", "--cached", "--binary", "-"], { env: probe, input: patch });
    assert.equal(execFileSync("git", ["-C", origin, "write-tree"], { env: probe }).toString().trim(), treeSha);
    assert.ok(patch.length < LISTING_ALLOWANCE, "the patch must fit the artifact limit");
    return { names, treeSha, patch };
  };
  const run = async (artifact: { treeSha: string; patch: Buffer }) => {
    const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
    return { directory, result: reconstructEvalGradeTree(cache, { repoUrl: origin, baseSha, ...artifact },
      directory, Date.now() + 60_000, new AbortController().signal) };
  };
  const over = stage(160);
  assert.ok(listingBytes(over.treeSha) > allowance, "the directory rows alone must carry the listing over the allowance");
  const refused = await run(over);
  await assertRefused(refused.result, /tree listing exceeds byte limit/, refused.directory);
  const within = stage(156);
  assert.ok(listingBytes(within.treeSha) <= allowance, "the control must sit just under the allowance");
  const admitted = await run(within);
  const checkout = await admitted.result;
  assert.equal(await fs.readFile(path.join(checkout, within.names[0]!), "utf8"), "deep\n");
});

test("a base whose own listing is over 2 MiB is graded with a small patch: the allowance is the base's listing plus 2 MiB", async t => {
  const { fixture, git, gitInput, cache, directory } = await setup(t);
  const listingBytes = (tree: string) => git("ls-tree", "-r", "-t", "-z", tree).length;
  // Independent short chains put the base listing over 2 MiB without relying on Linux's path limit.
  const names = listingFixturePaths("a", 164);
  const blob = gitInput("deep\n", "hash-object", "-w", "--stdin").toString().trim();
  gitInput(names.map(name => `100644 ${blob}\t${name}\n`).join(""), "update-index", "--add", "--index-info");
  git("commit", "-m", "Deep base");
  const baseSha = git("rev-parse", "HEAD").toString().trim();
  const base = listingBytes(baseSha);
  assert.ok(base > LISTING_ALLOWANCE, `the base listing alone must exceed the fixed 2 MiB allowance, got ${base}`);
  assert.ok(base < cache.evalBaseCeilings.listingBytes, `the base must stay under its own listing ceiling, got ${base}`);
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Changed\n");
  // One added path puts the graded listing above the base's own, so a cap of max(base, 2 MiB) would refuse it.
  await fs.writeFile(path.join(fixture.originPath, "added"), "new\n");
  git("add", "README.md", "added");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  assert.ok(patch.length < 16 * 1024, "the patch of one edited and one added file is small");
  const graded = listingBytes(treeSha);
  assert.ok(graded > Math.max(base, LISTING_ALLOWANCE), `the graded listing must exceed both the base's and 2 MiB, got ${graded}`);
  assert.ok(graded <= base + LISTING_ALLOWANCE, "the graded listing sits inside the base's listing plus the allowance");
  const checkout = await reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch },
    directory, Date.now() + 60_000, new AbortController().signal);
  assert.equal(await fs.readFile(path.join(checkout, "README.md"), "utf8"), "Changed\n");
  assert.equal(await fs.readFile(path.join(checkout, "added"), "utf8"), "new\n");
  assert.equal(await fs.readFile(path.join(checkout, names[0]!), "utf8"), "deep\n");
  // The upper side: a second set of chains puts the graded listing over the base's plus 2 MiB, yet under
  // twice the base's listing, so an allowance of twice the base's listing would admit it.
  gitInput(listingFixturePaths("b", 160).map(name => `100644 ${blob}\t${name}\n`).join(""), "update-index", "--add", "--index-info");
  const overTree = git("write-tree").toString().trim();
  const overPatch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  // Plain git applies the patch to the base and lands on the same tree: only the listing can refuse.
  const probe = { ...gitEnv(), GIT_INDEX_FILE: path.join(fixture.originPath, ".git", "probe-index") };
  execFileSync("git", ["-C", fixture.originPath, "read-tree", baseSha], { env: probe });
  execFileSync("git", ["-C", fixture.originPath, "apply", "--cached", "--binary", "-"], { env: probe, input: overPatch });
  assert.equal(execFileSync("git", ["-C", fixture.originPath, "write-tree"], { env: probe }).toString().trim(), overTree);
  const over = listingBytes(overTree);
  assert.ok(over > base + LISTING_ALLOWANCE, `the second graded listing must exceed the allowance, got ${over}`);
  assert.ok(over <= 2 * base, `it must stay under twice the base's listing, got ${over}`);
  const overDirectory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
  await assertRefused(reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha: overTree,
    patch: overPatch }, overDirectory, Date.now() + 60_000, new AbortController().signal),
  /tree listing exceeds byte limit/, overDirectory);
});

test("a symlink target over 4096 bytes is refused before export, a short target is exported", async t => {
  const { git, gitInput, baseSha, directory, reconstruct } = await setup(t);
  const hash = (content: string) => gitInput(content, "hash-object", "-w", "--stdin").toString().trim();
  const stage = (target: string) => {
    git("read-tree", baseSha);
    git("update-index", "--add", "--cacheinfo", `100644,${hash("data\n")},data`);
    git("update-index", "--add", "--cacheinfo", `120000,${hash(target)},link`);
    return { treeSha: git("write-tree").toString().trim(),
      patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha) };
  };
  const tooLong = stage("a".repeat(4097));
  await assertRefused(reconstruct(tooLong.treeSha, tooLong.patch), /symlink target exceeds length limit/, directory);
  const target = "data";
  const valid = stage(target);
  const checkout = await reconstruct(valid.treeSha, valid.patch);
  assert.equal(await fs.readlink(path.join(checkout, "link")), target);
  assert.equal(await fs.readFile(path.join(checkout, "link"), "utf8"), "data\n");
});

test("a symlink that does not resolve inside the rebuilt tree is refused, a chain that does is exported", async t => {
  const { fixture, git, gitInput, cache, baseSha } = await setup(t);
  const hash = (content: string) => gitInput(content, "hash-object", "-w", "--stdin").toString().trim();
  const run = async (links: Record<string, string>) => {
    git("read-tree", baseSha);
    for (const [name, target] of Object.entries(links)) {
      git("update-index", "--add", "--cacheinfo", `120000,${hash(target)},${name}`);
    }
    const treeSha = git("write-tree").toString().trim();
    const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
    const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
    return reconstructEvalGradeTree(cache, { repoUrl: fixture.originPath, baseSha, treeSha, patch }, directory,
      Date.now() + 10_000, new AbortController().signal);
  };
  // Each target passes the per-link checks on its own; only resolving the exported chain finds the fault.
  const refused: [Record<string, string>, RegExp][] = [
    [{ dangling: "missing" }, /ENOENT/],
    [{ one: "two", two: "one" }, /ELOOP/],
    [{ here: ".", up: "here/.." }, /symlink escapes tree/],
    // Resolves three levels above the tree root, not just to its parent.
    [{ "a/b/d": "../..", "a/b/e": "d/../../.." }, /symlink escapes tree/],
  ];
  for (const [links, pattern] of refused) {
    await assert.rejects(run(links), (error: unknown) => {
      assert.ok(error instanceof Error && !(error instanceof EvalGradeArtifactMismatch), String(error));
      assert.match(error.message, pattern);
      return true;
    });
  }
  const checkout = await run({ here: ".", readme: "here/README.md" });
  assert.equal(await fs.readFile(path.join(checkout, "readme"), "utf8"), "# fixture\n");
});

type StreamFault = "pass" | "hold" | "short" | "truncated" | "badlf" | "missing" | "swap" | "extra";

/**
 * Put a `git` first on PATH (the grade environment passes process.env.PATH through) that is the
 * real git for every command but `cat-file --batch`. For that one it records its pid and the
 * object names it was asked for, and answers as `fault` says.
 */
async function installBatchShim(t: TestContext, fault: StreamFault, cut = 0) {
  const root = makeScratchRoot("uzi-agent-test-shim-");
  t.after(() => fs.rm(root, { recursive: true, force: true }));
  const real = execFileSync("sh", ["-c", "command -v git"]).toString().trim();
  const file = (name: string) => `'${path.join(root, name)}'`;
  const everything = `printf '%s\\n' "$oids" | "$real" "$@"`;
  const bodies: Record<StreamFault, string> = {
    pass: everything,
    // The first record, cut after `cut` bytes, then a signal that the cut is out and a wait to be killed.
    hold: `printf '%s\\n' "$first" | "$real" "$@" | head -c ${cut} > ${file("partial")}\n` +
      `cat ${file("partial")}\n: > ${file("ready")}\nexec sleep 600`,
    short: `printf '%s\\n' "$first" | "$real" "$@"`,
    truncated: `${everything} > ${file("all")}\ntotal=$(wc -c < ${file("all")})\nhead -c $((total - 1)) ${file("all")}`,
    badlf: `${everything} > ${file("all")}\ntotal=$(wc -c < ${file("all")})\nhead -c $((total - 1)) ${file("all")}\nprintf X`,
    missing: `printf '%s missing\\n' "$first"\nprintf '%s\\n' "$oids" | tail -n +2 | "$real" "$@"`,
    swap: `printf '%s\\n' "$oids" | sed '1!G;h;$!d' | "$real" "$@"`,
    extra: `${everything}\nprintf '%s blob 0\\n\\n' "$first"`,
  };
  const script = `#!/bin/sh
real='${real}'
for arg in "$@"; do
  if [ "$arg" = "--batch" ]; then batch=1; fi
done
if [ -z "$batch" ]; then exec "$real" "$@"; fi
echo $$ > ${file("pid")}
oids=$(cat)
printf '%s\\n' "$oids" > ${file("stdin")}
first=$(printf '%s\\n' "$oids" | head -n 1)
${bodies[fault]}
`;
  await fs.writeFile(path.join(root, "git"), script, { mode: 0o755 });
  const previous = process.env.PATH;
  process.env.PATH = `${root}${path.delimiter}${previous}`;
  t.after(() => { process.env.PATH = previous; });
  return { root, pid: path.join(root, "pid"), stdin: path.join(root, "stdin"), ready: path.join(root, "ready") };
}

/** A base README plus `data` and, when asked, a symlink that sorts before it. */
async function stageDataAndLink(t: TestContext, withLink = true) {
  const staged = await setup(t);
  const { fixture, git } = staged;
  await fs.writeFile(path.join(fixture.originPath, "data"), "payload\n");
  git("add", "data");
  if (withLink) {
    await fs.symlink("data", path.join(fixture.originPath, "a-link"));
    git("add", "a-link");
  }
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", staged.baseSha);
  return { ...staged, treeSha, patch };
}

test("the batched export asks for every regular file before the first symlink and writes what it is sent", async t => {
  const { git, reconstruct, treeSha, patch } = await stageDataAndLink(t);
  const shim = await installBatchShim(t, "pass");
  const checkout = await reconstruct(treeSha, patch);
  const asked = (await fs.readFile(shim.stdin, "utf8")).split("\n").filter(Boolean);
  // Tree order is README.md, a-link, data: the link is requested last.
  assert.deepEqual(asked, [git("rev-parse", "HEAD:README.md").toString().trim(), git("rev-parse", `${treeSha}:data`).toString().trim(),
    git("rev-parse", `${treeSha}:a-link`).toString().trim()]);
  assert.equal(await fs.readFile(path.join(checkout, "data"), "utf8"), "payload\n");
  assert.equal(await fs.readlink(path.join(checkout, "a-link")), "data");
  assert.equal(await countFiles(checkout), 2);
});

for (const [fault, description, pattern] of [
  ["short", "that ends before its last records", /export is incomplete/],
  ["truncated", "that ends before its last line feed", /export is incomplete/],
  ["badlf", "whose last record ends in another byte than a line feed", /record is not terminated/],
  ["missing", "that reports the first object missing", /record does not match its listing/],
  ["swap", "that answers in another order than the listing", /record does not match its listing/],
  ["extra", "that carries a record beyond the listing", /export has trailing bytes/],
] as const) test(`the batched export refuses a cat-file stream ${description}`, async t => {
  await installBatchShim(t, fault);
  // Once with a symlink as the last record and once with a regular file, whose handle is then open at the failure.
  for (const withLink of [true, false]) {
    const { reconstruct, treeSha, patch, directory } = await stageDataAndLink(t, withLink);
    await assert.rejects(reconstruct(treeSha, patch), (error: unknown) => {
      assert.ok(error instanceof Error && !(error instanceof EvalGradeArtifactMismatch), String(error));
      assert.match(error.message, pattern);
      return true;
    });
    assert.deepEqual(await fs.readdir(directory), ["tree"]);
    if (checkExportDescriptors) assert.deepEqual(await handlesInto(path.join(await fs.realpath(directory), "tree")), []);
  }
});

async function until(condition: () => Promise<boolean>, what: string): Promise<void> {
  const limit = Date.now() + 20_000;
  while (!await condition()) {
    if (Date.now() > limit) throw new Error(`timed out waiting for ${what}`);
    await new Promise(resolve => setTimeout(resolve, 5));
  }
}

async function handlesInto(root: string): Promise<string[]> {
  const open: string[] = [];
  for (const fd of await fs.readdir("/proc/self/fd")) {
    const target = await fs.readlink(path.join("/proc/self/fd", fd)).catch(() => undefined);
    if (target !== undefined && (target === root || target.startsWith(root + path.sep))) open.push(target);
  }
  return open;
}

test("an abort in the middle of a file leaves no child, no open file and nothing for the collector", async t => {
  const { git, directory, reconstruct, treeSha, patch } = await stageDataAndLink(t);
  const readme = git("rev-parse", "HEAD:README.md").toString().trim();
  // README.md is the first record: its header, then 4 of its 10 bytes.
  const shim = await installBatchShim(t, "hold", `${readme} blob 10\n`.length + 4);
  const warnings: string[] = [];
  const onWarning = (warning: Error) => warnings.push(warning.message);
  process.on("warning", onWarning);
  t.after(() => { process.off("warning", onWarning); });
  const controller = new AbortController();
  const outcome = reconstruct(treeSha, patch, controller.signal).then(() => undefined, (error: unknown) => error);
  // A failed assertion below must not leave the held child behind.
  t.after(async () => {
    controller.abort(new Error("test cleanup"));
    await outcome;
  });
  const exported = path.join(await fs.realpath(directory), "tree");
  await until(async () => (await fs.stat(path.join(exported, "README.md")).catch(() => undefined))?.size === 4,
    "the first four bytes of README.md");
  await until(async () => fs.access(shim.ready).then(() => true, () => false), "the shim to hold");
  if (checkExportDescriptors) {
    assert.equal((await handlesInto(exported)).length, 1, "the half-written file is open while the stream is held");
  }
  const pid = Number(await fs.readFile(shim.pid, "utf8"));
  process.kill(pid, 0);
  controller.abort(new Error("cancelled mid-file"));
  const error = await outcome;
  assert.ok(error instanceof Error && /cancelled mid-file/.test(error.message), `the abort must be the reported cause: ${String(error)}`);
  assert.throws(() => process.kill(pid, 0), { code: "ESRCH" }, "the cat-file child must be gone");
  if (checkExportDescriptors) {
    assert.deepEqual(await handlesInto(exported), [], "no file descriptor may stay open into the export");
  }
  assert.equal(await fs.readFile(path.join(exported, "README.md"), "utf8"), "# fi");
  v8.setFlagsFromString("--expose-gc");
  const collect = vm.runInNewContext("gc") as () => void;
  collect();
  await new Promise(resolve => setTimeout(resolve, 50));
  collect();
  assert.deepEqual(warnings.filter(message => /file descriptor|FileHandle/i.test(message)), []);
  assert.deepEqual(await fs.readdir(directory), ["tree"], "the private object store must be gone");
});

for (const engine of ["claude", "codex"] as const) test(`pairwise ${engine} uses the pinned provider after both isolated reconstructions`, async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  const artifacts = [];
  for (const text of ["A much longer proposed replacement for the first trial.", "The second trial replaces the line independently."]) {
    await fs.writeFile(path.join(fixture.originPath, "README.md"), text + "\n");
    git("add", "README.md");
    artifacts.push({ base_sha: baseSha, tree_sha: git("write-tree").toString().trim(),
      patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha).toString("base64") });
  }
  const bare = await cache.ensureEvalBase(fixture.originPath, baseSha);
  const before = execFileSync("git", ["-C", bare, "count-objects", "-v"]);
  const endpoint = "https://reviewer.invalid";
  const credential = "pairwise-test-binding";
  const claim = {
    kind: "eval_grade", run_id: "pair-run", claim_generation: 1,
    repo: { clone_url: fixture.originPath },
    config: { default_model: engine === "claude" ? "sonnet" : "default" },
    eval_grade: { mode: "pairwise", harness: engine, wall_deadline_at: new Date(Date.now() + 15_000).toISOString() },
    secrets: { forge_pat: "", provider: { engine, provider_id: "pair-reviewer", revision: 3, base_url: endpoint,
      protocol: engine === "claude" ? "anthropic_messages" : "openai_responses", auth_style: "bearer", credential,
      model_map: engine === "claude"
        ? { haiku: { model: "test-haiku" }, sonnet: { model: "test-sonnet" }, opus: { model: "test-opus" } }
        : { default: { model: "test-codex" } },
    } },
    issue_description: "This unfrozen identity must stay out of the comparison",
  } as EvalGradeClaim;
  const resultText = '{"rubric_version":1,"preference":"Y"}';
  let prompt = "Frozen task and blinded proposals";
  let calls = 0;
  const results: unknown[] = [];
  let ordered = artifacts;
  let omitTerminal = false;
  let failUsage = false;
  const queryFn = (async function* (request) {
    assert.equal(engine, "claude");
    calls++;
    assert.notEqual(typeof request.prompt, "string");
    for await (const frame of request.prompt) assert.deepEqual(frame, {
      type: "user", message: { role: "user", content: prompt }, parent_tool_use_id: null,
    });
    assert.equal(request.options!.systemPrompt, EVAL_PAIRWISE_BRIEF);
    assert.deepEqual(request.options!.tools, []);
    assert.equal(request.options!.env!.ANTHROPIC_BASE_URL, endpoint);
    assert.equal(request.options!.env!.ANTHROPIC_AUTH_TOKEN, credential);
    yield { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: resultText }] } };
    if (!omitTerminal) yield { type: "result", subtype: "success", is_error: false,
      modelUsage: { "test-sonnet": { inputTokens: 42, costUSD: 0.01 } } };
  }) as SdkQueryFn;
  const run = () => runEvalGrade(claim, {
    client: {
      fetchEvalGradeInput: async () => decodeEvalGradeInput({ mode: "pairwise", artifacts: ordered, prompt }),
      postEvalGradeResult: async (_id, gen, result) => {
        assert.equal(gen, 1);
        results.push(JSON.parse(result));
      },
      releaseEvalGradeCodex: async () => assert.fail("provider must not release native credentials"),
    },
    pairwise: {
      queryFn,
      buildCodex: async (params: CodexAdviceHarnessBuildParams) => {
        assert.equal(engine, "codex");
        assert.equal(params.refresh, "deny");
        assert.equal(params.binding.authMode, "provider");
        assert.equal(params.binding.providerBinding.base_url, endpoint);
        assert.equal(Object.isFrozen(params.binding.providerBinding), true);
        return { run: async (request: AdviceRequest) => {
          calls++;
          assert.equal(request.prompt, prompt);
          assert.equal(request.systemPrompt, EVAL_PAIRWISE_BRIEF);
          assert.deepEqual(request.output, { kind: "text" });
          return { text: resultText };
        } } as never;
      },
    },
    claude: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    codex: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    git: cache, log: nullLogger(), homeRoot: directory, signal: new AbortController().signal,
    deadline: Date.now() + 15_000, postUsage: async () => {
      if (failUsage) throw new Error("fixture usage delivery failure");
    },
  });
  await run();
  assert.equal(calls, 1, JSON.stringify(results));
  assert.deepEqual(results.at(-1), JSON.parse(resultText));
  const corrupted = { ...artifacts[1]!, tree_sha: "f".repeat(40) };
  for (const order of [[artifacts[0]!, corrupted], [corrupted, artifacts[0]!]]) {
    ordered = order;
    prompt = "Frozen task with the proposals in this order";
    await run();
    assert.equal(calls, 1, "a mismatch on either side must suppress the model call");
    assert.deepEqual(results.at(-1), { rubric_version: 1, preference: "unknown", reason: "artifact_mismatch" });
  }
  if (engine === "claude") {
    ordered = artifacts;
    omitTerminal = true;
    await run();
    assert.deepEqual(results.at(-1), { rubric_version: 1, preference: "unknown", reason: "reviewer_unavailable" });
    omitTerminal = false;
    failUsage = true;
    const settled = results.length;
    await assert.rejects(run(), /usage delivery failed/);
    assert.equal(results.length, settled, "must not settle after unsuccessful usage upload");
  }
  assert.deepEqual(await fs.readdir(directory), []);
  assert.deepEqual(execFileSync("git", ["-C", bare, "count-objects", "-v"]), before);
});

for (const mode of ["single", "pairwise"] as const) test(`marked Codex ${mode} grade fences usage before posting a result`, async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Verified guarded grade fixture\n");
  git("add", "README.md");
  const artifact = {
    base_sha: baseSha, tree_sha: git("write-tree").toString().trim(),
    patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha).toString("base64"),
  };
  const id = "b7659d3e-4f0b-4bd7-b0f3-d881ccf82d3b";
  const deadline = Date.now() + 10_000;
  const claim = {
    kind: "eval_grade", run_id: id, claim_generation: 1, repo: { clone_url: fixture.originPath },
    organization_output_guard_required: true,
    config: { default_model: "default" },
    eval_grade: { mode, harness: "codex", wall_deadline_at: new Date(deadline).toISOString() },
    secrets: { forge_pat: "", provider: { engine: "codex", provider_id: "fixture", revision: 1,
      base_url: "https://gateway.invalid", protocol: "openai_responses", auth_style: "bearer",
      credential: "u0026grade-output-fixture", model_map: { default: { model: "fixture-model" } } } },
  } as EvalGradeClaim;
  const input = mode === "single" ? { ...artifact, prompt: "Frozen input" }
    : { mode, prompt: "Frozen input", artifacts: [artifact, artifact] };
  const seen: Array<{ endpoint: string; body: Record<string, unknown> }> = [];
  let refuseUsage = false;
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      const endpoint = String(url).split("/").at(-1)!;
      if (endpoint === "eval-grade-input") return Response.json(input);
      seen.push({ endpoint, body: JSON.parse(String(init?.body)) });
      return new Response(null, { status: 204 });
    },
  });
  const result = mode === "single" ? '{"rubric_version":1,"verdict":"unknown"}' : '{"rubric_version":1,"preference":"X"}';
  const usage = () => ({
    fixture: { inputTokens: 1, outputTokens: 2, cacheReadInputTokens: 0, cacheCreationInputTokens: 0,
      inference_geo: refuseUsage ? "&grade-output-fixture" : "fixture-region" },
  });
  let calls = 0;
  let seq = 0;
  const run = () => runEvalGrade(claim, {
    client, git: cache, log: nullLogger(), homeRoot: directory, deadline, signal: new AbortController().signal,
    postUsage: payload => client.postMessages(id, [{ kind: "status", agent: "eval-grader", seq: ++seq, payload }], 1),
    claude: { runGrade: async () => assert.fail("unexpected Claude checker") },
    codex: { runGrade: async (_claim, _prompt, _checkout, _home, _signal, postUsage, cleanup) => {
      assert.equal(mode, "single");
      calls++;
      try {
        await postUsage({ event: "init" });
        await postUsage({ event: "result", modelUsage: usage() });
        return result;
      } finally { cleanup(); }
    } },
    pairwise: { queryFn: (() => assert.fail("unexpected Claude advice")) as SdkQueryFn, buildCodex: async () => ({
      run: async (request: AdviceRequest) => {
        assert.equal(mode, "pairwise");
        calls++;
        request.usageObserver?.(usage());
        return { text: result };
      },
    } as never) },
  });
  await run();
  assert.deepEqual(seen.map(call => call.endpoint), ["messages", "messages", "eval-grade-result"]);
  assert.deepEqual(seen.at(-1)?.body, JSON.parse(result));
  seen.length = 0;
  refuseUsage = true;
  await assert.rejects(run(), /eval_output_guard_refused/);
  assert.deepEqual(seen.map(call => call.endpoint), ["messages"]);
  assert.equal(calls, 2);
  assert.deepEqual(await fs.readdir(directory), []);
});

test("pairwise input and result preserve UTF-8 and original rubric-version limits", () => {
  const artifact = { base_sha: "a".repeat(40), tree_sha: "b".repeat(40), patch: "eA==" };
  const body = { mode: "pairwise", artifacts: [artifact, artifact],
    prompt: "a".repeat(512 * 1024 - Buffer.byteLength(EVAL_PAIRWISE_BRIEF) - 2) + "é" };
  assert.equal(decodeEvalGradeInput(body).mode, "pairwise");
  assert.throws(() => decodeEvalGradeInput({ ...body, prompt: body.prompt + "x" }));
  assert.throws(() => decodeEvalGradeInput({ ...body, artifacts: [artifact] }));
  assert.equal(validatePairwiseResult('{"preference":"tie","rubric_version":1}'), '{"rubric_version":1,"preference":"tie"}');
  for (const version of ["1.0", "1e0", "1.0000000000000001", '1e0,"rubric_version":1', '1,"rubric_version":1']) {
    assert.throws(() => validatePairwiseResult(`{"rubric_version":${version},"preference":"X"}`), /malformed/);
  }
});

for (const earlierFailure of [false, true]) test(`single grade holds its result when the terminal usage delivery fails (earlier checker failure: ${earlierFailure})`, async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Verified grade fixture\n");
  git("add", "README.md");
  const treeSha = git("write-tree").toString().trim();
  const patch = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  const deadline = Date.now() + 10_000;
  const claim = {
    kind: "eval_grade", run_id: "usage-delivery", repo: { clone_url: fixture.originPath }, claim_generation: 1,
    secrets: { forge_pat: "", anthropic_oauth_token: "fixture-credential" },
    eval_grade: { harness: "claude", mode: "single", wall_deadline_at: new Date(deadline).toISOString() },
  } as EvalGradeClaim;
  const events: unknown[] = [];
  let resultPosts = 0;
  const [outcome] = await Promise.allSettled([runEvalGrade(claim, {
    client: {
      fetchEvalGradeInput: async () => decodeEvalGradeInput({ base_sha: baseSha, tree_sha: treeSha, patch: patch.toString("base64"), prompt: "Frozen fixture" }),
      postEvalGradeResult: async () => { resultPosts++; },
    },
    claude: { runGrade: async (_claim, _prompt, _checkout, _home, _signal, postUsage, confirmCleanup) => {
      await postUsage({ event: "init" });
      try {
        await postUsage({ event: "result", modelUsage: { sonnet: { costUSD: 2 } } });
        return '{}';
      } catch (error) {
        // The real checker can retain its earlier failure when final reporting also fails.
        throw earlierFailure ? new Error("earlier checker failure") : error;
      } finally {
        confirmCleanup();
      }
    } },
    codex: { runGrade: async () => assert.fail("unexpected Codex dispatch") },
    git: cache, homeRoot: directory, signal: new AbortController().signal, deadline, log: nullLogger(),
    postUsage: async frame => {
      events.push(frame.event);
      if (frame.event === "result") throw new Error("fixture usage POST failed");
    },
  })]);
  assert.deepEqual(events, ["init", "result"]);
  assert.equal(resultPosts, 0, "a rejected terminal usage frame must leave the grade unsettled");
  assert.equal(outcome.status, "rejected");
  if (outcome.status === "rejected") assert.match(String(outcome.reason), /eval single usage delivery failed/);
  assert.deepEqual(await fs.readdir(directory), []);
});

test("a grader workspace stays protected when native checker cleanup is unconfirmed", async t => {
  t.after(resetResidueQuarantineForTests);
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  await fs.writeFile(path.join(fixture.originPath, "README.md"), "Change with uncertain cleanup\n");
  git("add", "README.md");
  const treeSha = git("write-tree").toString().trim();
  const diff = git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha);
  let workspace: string | undefined;
  const deadline = Date.now() + 10_000;
  const claim = {
    kind: "eval_grade", run_id: "cleanup-test", repo: { clone_url: fixture.originPath }, claim_generation: 1,
    secrets: { forge_pat: "", anthropic_oauth_token: "fixture-credential" },
    eval_grade: { harness: "claude", mode: "single", wall_deadline_at: new Date(deadline).toISOString() },
  } as EvalGradeClaim;
  await assert.rejects(runEvalGrade(claim, {
    client: {
      fetchEvalGradeInput: async () => decodeEvalGradeInput({
        base_sha: baseSha, tree_sha: treeSha, patch: diff.toString("base64"), prompt: "Frozen fixture",
      }),
      postEvalGradeResult: async () => assert.fail("unconfirmed cleanup must not submit a result"),
    },
    claude: { runGrade: async (_claim, _prompt, checkout) => {
      workspace = path.dirname(checkout);
      throw new Error("fixture cleanup failure");
    } },
    codex: { runGrade: async () => assert.fail("unexpected Codex dispatch") },
    git: cache, homeRoot: directory, signal: new AbortController().signal, deadline,
    log: nullLogger(), postUsage: async () => {},
  }), /quarantined/);
  assert.ok(workspace);
  assert.equal(isLiveEvalGradeWorkspace(path.relative(process.cwd(), workspace)), true);
  assert.deepEqual(await fs.readdir(workspace), ["home", "tree"]);
});

/** Every string in a value, member names included, so a key can be hunted in names and values alike. */
function collectStrings(value: unknown, out: string[] = []): string[] {
  if (typeof value === "string") out.push(value);
  else if (value && typeof value === "object") {
    for (const [name, child] of Object.entries(value)) {
      out.push(name);
      collectStrings(child, out);
    }
  }
  return out;
}

// Issue #4900: an organization-funded reviewer reaches the worker as the same provider binding a
// user-funded one does. This pins the worker's refusal path: the server answers the input read 422.
test("single grade, input refused: a 422 answer to the input read ends the claim with no model call, no result post and no workspace", async t => {
  const { fixture, cache, directory } = await setup(t);
  const key = "org-gw-key-" + randomUUID();
  const log = nullLogger();
  const requests: string[] = [];
  const client = new WorkerClient("http://worker.invalid", "fixture-join", "test", log, {
    fetch: async (url, init) => {
      requests.push(`${init?.method} ${new URL(String(url)).pathname}`);
      return new Response(null, { status: 422 });
    },
  });
  let modelCalls = 0;
  let usagePosts = 0;
  const queryFn = (() => {
    modelCalls++;
    return (async function* () {})();
  }) as unknown as SdkQueryFn;
  const claim = { kind: "eval_grade", run_id: "frozen", repo: { clone_url: fixture.originPath },
    claim_generation: 3, config: { default_model: "sonnet" },
    secrets: { forge_pat: "", provider: {
      engine: "claude", provider_id: "org-gateway-fixture", revision: 2, base_url: "https://gateway.example.test",
      protocol: "anthropic_messages", auth_style: "x_api_key", credential: key,
      model_map: { haiku: { model: "gateway/haiku" }, opus: { model: "gateway/opus" }, sonnet: { model: "gateway/reviewer" } },
    } },
    eval_grade: { mode: "single", harness: "claude", wall_deadline_at: new Date(Date.now() + 10_000).toISOString() },
  } as EvalGradeClaim;
  await assert.rejects(runEvalGrade(claim, {
    client, git: cache, log, homeRoot: directory, deadline: Date.now() + 10_000,
    signal: new AbortController().signal,
    claude: new ClaudeCrossCheck(log, { secretPaths: ["/run/secrets"], queryFn }),
    codex: { runGrade: async () => { modelCalls++; return "{}"; } },
    postUsage: async () => { usagePosts++; },
  }), (error: unknown) => {
    assert.ok(error instanceof RequestError, String(error));
    assert.equal(error.status, 422);
    assert.equal(error.method, "GET");
    assert.ok(!String(error.message).includes(key), "the refusal must not echo the gateway key");
    return true;
  });
  assert.deepEqual(requests, ["GET /api/worker/runs/frozen/eval-grade-input"], "no result post and no retry after a refused read");
  assert.equal(modelCalls, 0, "a refused input must never reach a model call");
  assert.equal(usagePosts, 0);
  assert.deepEqual(await fs.readdir(directory), [], "a refused input must leave no grade workspace");
});

test("provider-backed pairwise usage containment: a valid preference is accepted while the usage upload carries no gateway key form", async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  const artifacts: { base_sha: string; tree_sha: string; patch: string }[] = [];
  for (const text of ["First proposed replacement for the line.", "A second, independent replacement of the line."]) {
    await fs.writeFile(path.join(fixture.originPath, "README.md"), text + "\n");
    git("add", "README.md");
    artifacts.push({ base_sha: baseSha, tree_sha: git("write-tree").toString().trim(),
      patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha).toString("base64") });
  }
  // The suffix makes every wire encoding of the key differ from the raw one. The forms are spelled
  // out here, not derived from the redactor under test.
  const body = "org-gw-key-" + randomUUID();
  const key = body + '/<&"';
  const forms = {
    raw: key,
    json: body + '/<&\\"',
    slash: body + '\\/<&\\"',
    htmlLower: body + '/\\u003c\\u0026\\"',
    htmlUpper: body + '/\\u003C\\u0026\\"',
    percentUpper: body + "%2F%3C%26%22",
    percentLower: body + "%2f%3c%26%22",
  };
  const preference = '{"rubric_version":1,"preference":"X"}';
  const results: unknown[] = [];
  const resultBodies: string[] = [];
  const usageFrames: Record<string, unknown>[] = [];
  let calls = 0;
  let authToken: string | undefined;
  const queryFn = (async function* (request) {
    calls++;
    for await (const frame of request.prompt) void frame;
    authToken = request.options!.env!.ANTHROPIC_AUTH_TOKEN;
    yield { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: preference }] } };
    // A gateway can echo the key into the model ids of its usage evidence.
    yield { type: "result", subtype: "success", is_error: false,
      modelUsage: Object.fromEntries(Object.entries(forms).map(([name, form], index) =>
        [`gw-${name}/${form}`, { inputTokens: index + 1, outputTokens: 2 }])) };
  }) as SdkQueryFn;
  const claim = {
    kind: "eval_grade", run_id: "org-pair-run", claim_generation: 1, repo: { clone_url: fixture.originPath },
    config: { default_model: "sonnet" },
    eval_grade: { mode: "pairwise", harness: "claude", wall_deadline_at: new Date(Date.now() + 15_000).toISOString() },
    secrets: { forge_pat: "", provider: { engine: "claude", provider_id: "org-pair-reviewer", revision: 3,
      base_url: "https://reviewer.invalid", protocol: "anthropic_messages", auth_style: "bearer", credential: key,
      model_map: { haiku: { model: "test-haiku" }, sonnet: { model: "test-sonnet" }, opus: { model: "test-opus" } },
    } },
  } as EvalGradeClaim;
  await runEvalGrade(claim, {
    client: {
      fetchEvalGradeInput: async () => decodeEvalGradeInput({ mode: "pairwise", artifacts, prompt: "Frozen task and blinded proposals" }),
      postEvalGradeResult: async (_id, _generation, result) => {
        resultBodies.push(result);
        results.push(JSON.parse(result));
      },
    },
    pairwise: { queryFn, buildCodex: async () => assert.fail("a Claude provider must not build a Codex harness") },
    claude: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    codex: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    git: cache, log: nullLogger(), homeRoot: directory, signal: new AbortController().signal,
    deadline: Date.now() + 15_000, postUsage: async frame => { usageFrames.push(frame); },
  });
  assert.equal(calls, 1);
  assert.equal(authToken, key, "the pass must have run under the organization-funded key");
  assert.deepEqual(results, [{ rubric_version: 1, preference: "X" }], "a valid preference is accepted, not rejected to {}");

  assert.deepEqual(usageFrames.map(frame => frame.event), ["init", "result"]);
  const usage = usageFrames[1]!.modelUsage as Record<string, { inputTokens: number; outputTokens: number }>;
  assert.equal(Object.keys(usage).length, Object.keys(forms).length, "every reported model keeps its own usage row");
  assert.equal(Object.values(usage).reduce((sum, row) => sum + row.inputTokens, 0), 28, "the token counts survive the redaction");
  assert.equal(Object.values(usage).reduce((sum, row) => sum + row.outputTokens, 0), 14);
  const uploaded = [JSON.stringify(usageFrames), ...collectStrings(usageFrames), ...resultBodies];
  for (const [name, form] of Object.entries(forms)) {
    const leaked = uploaded.find(text => text.includes(form));
    assert.equal(leaked, undefined, `the ${name} form of the gateway key reached an upload`);
  }
  assert.equal(uploaded.find(text => text.includes(body)), undefined, "no part of the gateway key may reach an upload");
  assert.deepEqual(await fs.readdir(directory), []);
});

// Issue #5115: the pairwise grade claim's `default_effort_builtin` is the only thing that lets a provider
// model-map level replace the reviewer's effort; an explicit pin (no flag) stands.
for (const builtin of [true, false]) test(`pairwise provider effort: default_effort_builtin=${builtin} ${builtin ? "takes the mapped level" : "keeps the pinned level"}`, async t => {
  const { fixture, git, cache, baseSha, directory } = await setup(t);
  const artifacts: { base_sha: string; tree_sha: string; patch: string }[] = [];
  for (const text of ["First proposed replacement for the line.", "A second, independent replacement of the line."]) {
    await fs.writeFile(path.join(fixture.originPath, "README.md"), text + "\n");
    git("add", "README.md");
    artifacts.push({ base_sha: baseSha, tree_sha: git("write-tree").toString().trim(),
      patch: git("diff", "--no-ext-diff", "--no-textconv", "--cached", "--binary", "--full-index", baseSha).toString("base64") });
  }
  const efforts: unknown[] = [];
  const queryFn = (async function* (request) {
    efforts.push(request.options!.effort);
    for await (const frame of request.prompt) void frame;
    yield { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: '{"rubric_version":1,"preference":"X"}' }] } };
    yield { type: "result", subtype: "success", is_error: false, modelUsage: { "test-sonnet": { inputTokens: 1, outputTokens: 1 } } };
  }) as SdkQueryFn;
  const claim = {
    kind: "eval_grade", run_id: "effort-pair-run", claim_generation: 1, repo: { clone_url: fixture.originPath },
    config: { default_model: "sonnet", default_effort: "medium", ...(builtin ? { default_effort_builtin: true } : {}) },
    eval_grade: { mode: "pairwise", harness: "claude", wall_deadline_at: new Date(Date.now() + 15_000).toISOString() },
    secrets: { forge_pat: "", provider: { engine: "claude", provider_id: "effort-pair-reviewer", revision: 1,
      base_url: "https://reviewer.invalid", protocol: "anthropic_messages", auth_style: "bearer", credential: "effort-pair-" + randomUUID(),
      model_map: { haiku: { model: "test-haiku" }, sonnet: { model: "test-sonnet", effort: "low" }, opus: { model: "test-opus" } },
    } },
  } as EvalGradeClaim;
  const results: string[] = [];
  await runEvalGrade(claim, {
    client: {
      fetchEvalGradeInput: async () => decodeEvalGradeInput({ mode: "pairwise", artifacts, prompt: "Frozen task and blinded proposals" }),
      postEvalGradeResult: async (_id, _generation, result) => { results.push(result); },
    },
    pairwise: { queryFn, buildCodex: async () => assert.fail("a Claude provider must not build a Codex harness") },
    claude: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    codex: { runGrade: async () => assert.fail("pairwise must not launch the single-grade checker") },
    git: cache, log: nullLogger(), homeRoot: directory, signal: new AbortController().signal,
    deadline: Date.now() + 15_000, postUsage: async () => {},
  });
  assert.equal(results.length, 1, "the grade settled");
  assert.deepEqual(efforts, [builtin ? "low" : "medium"]);
});
