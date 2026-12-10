import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test, type TestContext } from "node:test";
import { deflateSync } from "node:zlib";
import { EVAL_ARTIFACT_LIMIT, type EvalPublicationScanInputs } from "../src/eval-trial.js";
import { GitCache, gitEnv, type GitCacheOptions } from "../src/git.js";
import { listingFixturePaths, makeFixture } from "./fixture-repo.js";
import { nullLogger } from "./helpers.js";

// Issue #5090 m1: the eval trial base is admitted by its own measured size (leaves, listing bytes,
// blob bytes, attribute output) and the capture derives its staging bounds from that admission, while
// the limits on what the candidate CHANGES stay fixed. Every test here drives GitCache through its
// public seams (evalBaseSupported, captureEvalArtifact) against real Git repositories; a few spy on
// the private Git runner to observe a call-site argument no output can show.

const MIB = 1024 * 1024;
// A base with more files than the old fixed 8,192 staging path budget.
const LARGE_FILES = 8_300;
const gitleaksBin = (process.env.PATH ?? "").split(path.delimiter).map(dir => path.resolve(dir, "gitleaks")).find(file => {
  try {
    fs.accessSync(file, fs.constants.X_OK);
    return fs.statSync(file).isFile();
  } catch {
    return false;
  }
});

type EvalBounds = NonNullable<GitCacheOptions["evalBaseBounds"]>;
type Entry = { path: string; data?: Buffer | string; oid?: string; mode?: string };
type RawEntry = { mode: string; name: string | Buffer; oid: string };

interface Repo {
  repo: string;
  dataDir: string;
  /** Every runner-uid Git argv the caches made from this repo's helper log, in order. */
  commands: string[][];
  git(args: string[], input?: string | Buffer): string;
  bytes(args: string[], input?: string | Buffer): Buffer;
  cache(bounds?: EvalBounds): GitCache;
}

function newRepo(t: TestContext): Repo {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const commands: string[][] = [];
  const bytes = (args: string[], input?: string | Buffer) => execFileSync("git", ["-C", repo, ...args],
    { env: gitEnv(), input, maxBuffer: 1024 * MIB });
  return {
    repo, dataDir: fixture.dataDir, commands, bytes,
    git: (args, input) => bytes(args, input).toString().trim(),
    cache(bounds) {
      const logger = nullLogger();
      logger.debug = (_message, fields) => {
        if (Array.isArray(fields?.args)) commands.push(fields.args as string[]);
      };
      return new GitCache(fixture.dataDir, logger, undefined, bounds ? { evalBaseBounds: bounds } : {});
    },
  };
}

/** A commit holding exactly `entries` (on top of `from`, if given), written by one `git fast-import`. */
function importCommit(r: Repo, entries: Iterable<Entry>, from?: string): string {
  const ref = `refs/heads/import-${randomUUID()}`;
  const parts: Buffer[] = [Buffer.from(`commit ${ref}\ncommitter Fixture <fixture@uzi.local> 0 +0000\ndata 7\nimport\n`)];
  if (from) parts.push(Buffer.from(`from ${from}\n`));
  for (const entry of entries) {
    const mode = entry.mode ?? "100644";
    if (entry.oid !== undefined) {
      parts.push(Buffer.from(`M ${mode} ${entry.oid} ${entry.path}\n`));
    } else {
      const data = Buffer.from(entry.data ?? "");
      parts.push(Buffer.from(`M ${mode} inline ${entry.path}\ndata ${data.length}\n`), data, Buffer.from("\n"));
    }
  }
  execFileSync("git", ["-C", r.repo, "fast-import", "--quiet"], { env: gitEnv(), input: Buffer.concat(parts), maxBuffer: 64 * MIB });
  const commit = r.git(["rev-parse", ref]);
  r.git(["update-ref", "-d", ref]);
  return commit;
}

/** Make `commit` the checked-out HEAD of the repository, working tree included. */
function checkout(r: Repo, commit: string): void {
  r.git(["update-ref", "HEAD", commit]);
  r.git(["reset", "--hard", "-q", "HEAD"]);
}

/** A tree object written verbatim, so it can hold names `git mktree` and `git fast-import` would not build. */
function rawTree(r: Repo, entries: RawEntry[]): string {
  const body = Buffer.concat(entries.map(entry => Buffer.concat([
    Buffer.from(`${entry.mode} `), Buffer.from(entry.name), Buffer.from([0]), Buffer.from(entry.oid, "hex"),
  ])));
  return r.bytes(["hash-object", "-t", "tree", "-w", "--stdin", "--literally"], body).toString().trim();
}

/** The preflight's admission for `base`, which a capture must be handed for that same base. */
async function admit(cache: GitCache, repo: string, base: string) {
  const verdict = await cache.evalBaseSupported(repo, base);
  assert.ok(verdict.supported, `base refused: ${JSON.stringify(verdict)}`);
  return verdict.admission;
}

const sha256 = (bytes: Buffer) => createHash("sha256").update(bytes).digest("hex");

function readmeEntry(): Entry {
  return { path: "README.md", data: "# fixture\n" };
}

/** The path of the `index`-th file of {@link largeEntries}. */
const largePath = (index: number) =>
  `d${String(Math.floor(index / 200)).padStart(2, "0")}/s${Math.floor(index / 100) % 2}/f${String(index % 100).padStart(3, "0")}`;

/** `count` small files spread over `d00/s0/f000`-style paths, each with its own content from `content`. */
function largeEntries(count: number, content: (index: number) => string = index => `v0-${index}\n`): Entry[] {
  return Array.from({ length: count }, (_, index) => ({ path: largePath(index), data: content(index) }));
}

/** A checked-out base with {@link LARGE_FILES} + 1 leaves plus `extra`; returns the base commit. */
function largeBase(r: Repo, extra: Entry[] = [], content?: (index: number) => string): string {
  const base = importCommit(r, [readmeEntry(), ...largeEntries(LARGE_FILES, content), ...extra]);
  checkout(r, base);
  assert.ok(Number(r.git(["ls-tree", "-r", base]).split("\n").length) > 8192);
  return base;
}

type BytesCall = { args: string[]; input?: Buffer; maxBuffer?: number; stdout: Buffer; exceeded: boolean; stream?: "stdout" | "stderr" };
type RunnerBytes = (cwd: string, args: string[], opts?: { input?: Buffer; maxBuffer?: number; env?: NodeJS.ProcessEnv }) =>
  Promise<{ code: number; stdout: Buffer; stderr: Buffer; exceeded?: true; exceededStream?: "stdout" | "stderr" }>;

/** Record every call the cache makes to its private byte-exact runner Git, with the bound it was given. */
function spyRunnerBytes(t: TestContext, cache: GitCache): BytesCall[] {
  const internals = cache as unknown as { runGitAsRunnerBytes: RunnerBytes };
  const original = internals.runGitAsRunnerBytes.bind(internals);
  const calls: BytesCall[] = [];
  t.mock.method(internals, "runGitAsRunnerBytes", async (cwd: string, args: string[], opts?: Parameters<RunnerBytes>[2]) => {
    const result = await original(cwd, args, opts);
    calls.push({ args, input: opts?.input, maxBuffer: opts?.maxBuffer, stdout: result.stdout, exceeded: result.exceeded === true, stream: result.exceededStream });
    return result;
  });
  return calls;
}

/** Record the options of every credential scan the capture runs. */
function spyCredentialScan(t: TestContext, cache: GitCache): NonNullable<Parameters<GitCache["scanObjectsForRunEnv"]>[3]>[] {
  const original = cache.scanObjectsForRunEnv.bind(cache);
  const options: NonNullable<Parameters<GitCache["scanObjectsForRunEnv"]>[3]>[] = [];
  t.mock.method(cache, "scanObjectsForRunEnv", (...args: Parameters<GitCache["scanObjectsForRunEnv"]>) => {
    options.push(args[3] ?? {});
    return original(...args);
  });
  return options;
}

const isCheckAttr = (call: BytesCall) => call.args.includes("check-attr");

/** The attribute-output bound the plan derives from a base whose `ls-tree -r -t -z` listing is `listingBytes` long. */
const derivedAttributeLimit = (listingBytes: number) => 6 * (listingBytes + 2 * MIB);

// ---------------------------------------------------------------------------------------------
// 1. Admission measures an ordinary nested base
// ---------------------------------------------------------------------------------------------

test("an ordinary multi-directory base is admitted and its admission counts leaves, not directory rows", async t => {
  const r = newRepo(t);
  const files: Record<string, string> = {
    "README.md": "# fixture\n",
    "a/b/c/deep.txt": "deep file\n",
    "a/b/mid.txt": "mid\n",
    "a/top.txt": "top level of a\n",
    "d/other.txt": "other\n",
    "root.txt": "root\n",
  };
  const base = importCommit(r, Object.entries(files).map(([name, data]) => ({ path: name, data })));
  checkout(r, base);
  const listing = r.bytes(["ls-tree", "-r", "-t", "-z", base]);
  const directoryRows = listing.toString("latin1").split("\0").filter(row => row.startsWith("040000 tree ")).length;
  assert.equal(directoryRows, 4, "the fixture has four directories: a, a/b, a/b/c, d");

  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  assert.equal(admission.base, base);
  assert.equal(admission.leaves, Object.keys(files).length);
  assert.equal(admission.listingBytes, listing.length);
  assert.equal(admission.blobBytes, Object.values(files).reduce((sum, data) => sum + Buffer.byteLength(data), 0));
  assert.equal(admission.listingDigest, sha256(listing));

  const unchanged = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in unchanged);
  assert.equal(unchanged.patch.length, 0);
  assert.equal(unchanged.tree, r.git(["rev-parse", `${base}^{tree}`]));
});

// ---------------------------------------------------------------------------------------------
// 2. Names that start with a byte order mark are real names
// ---------------------------------------------------------------------------------------------

test("an untracked file whose name starts with U+FEFF is staged into the artifact, not dropped", async t => {
  const r = newRepo(t);
  const untracked = "﻿untracked.txt";
  const base = importCommit(r, [readmeEntry()]);
  checkout(r, base);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);

  fs.writeFileSync(path.join(r.repo, untracked), "two\n");
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);

  const names = r.bytes(["diff", "--name-only", "-z", "--no-renames", base, artifact.tree]).toString("utf8").split("\0").filter(Boolean);
  assert.deepEqual(names, [untracked]);
  assert.equal(r.git(["cat-file", "blob", `${artifact.tree}:${untracked}`]), "two");
  // Git quotes a non-ASCII name in the patch header, so match the escaped UTF-8 bytes of the BOM.
  assert.match(artifact.patch.toString(), /diff --git "a\/\\357\\273\\277untracked\.txt" "b\/\\357\\273\\277untracked\.txt"/);
});

test("a tracked file whose name starts with U+FEFF is admitted and its edit is staged", async t => {
  const r = newRepo(t);
  const tracked = "﻿tracked.txt";
  const base = importCommit(r, [readmeEntry(), { path: tracked, data: "one\n" }]);
  checkout(r, base);
  assert.ok(fs.existsSync(path.join(r.repo, tracked)), "the checkout must have created the BOM-named file");
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  assert.equal(admission.leaves, 2);

  fs.writeFileSync(path.join(r.repo, tracked), "one changed\n");
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  const names = r.bytes(["diff", "--name-only", "-z", "--no-renames", base, artifact.tree]).toString("utf8").split("\0").filter(Boolean);
  assert.deepEqual(names, [tracked]);
  assert.equal(r.git(["cat-file", "blob", `${artifact.tree}:${tracked}`]), "one changed");
  assert.match(artifact.patch.toString(), /\+one changed/);
});

// ---------------------------------------------------------------------------------------------
// 3. Path rules, entry kinds and every lowered ceiling, at cache level
// ---------------------------------------------------------------------------------------------

test("a base is refused by kind, value and limit for unstageable entries", async t => {
  const r = newRepo(t);
  const blob = r.git(["hash-object", "-w", "--stdin"], "content\n");
  const file = (name: string | Buffer, mode = "100644"): RawEntry => ({ mode, name, oid: blob });
  const dir = (name: string, entries: RawEntry[]): RawEntry => ({ mode: "40000", name, oid: rawTree(r, entries) });
  const baseOf = (entries: RawEntry[]) => r.git(["commit-tree", rawTree(r, entries), "-m", "base"]);
  const cache = r.cache();
  const refusal = async (entries: RawEntry[]) => cache.evalBaseSupported(r.repo, baseOf(entries));
  const unsupported = (value: number) => ({ supported: false, kind: "unsupported_entry", value, limit: 0, lowerBound: false });

  // The worker scratch directory, as a directory and as a file.
  assert.deepEqual(await refusal([file("README.md"), dir(".uzi", [dir("scratch", [file("x")])])]), unsupported(1));
  assert.deepEqual(await refusal([file("README.md"), dir(".uzi", [file("scratch")])]), unsupported(1));
  // A .git component in any position, as a directory or a file, in any letter case.
  for (const entries of [
    [file("README.md"), dir(".git", [file("config")])],
    [file("README.md"), dir("a", [dir(".git", [file("x")])])],
    [file("README.md"), dir(".GIT", [file("x")])],
    [file("README.md"), dir("a", [file(".Git")])],
    [file(".git")],
  ]) assert.deepEqual(await refusal(entries), unsupported(1));
  // A name that is not UTF-8.
  assert.deepEqual(await refusal([file("README.md"), file(Buffer.from([0x66, 0xff, 0xfe, 0x2e, 0x74]))]), unsupported(1));
  // Every refused entry counts.
  assert.deepEqual(await refusal([file(".git"), dir(".uzi", [dir("scratch", [file("x")])]), file(Buffer.from([0xff]))]), unsupported(3));

  // A submodule is named as one, and first, whatever else is wrong with the base.
  const commit = r.git(["rev-parse", "HEAD"]);
  const gitlink: RawEntry = { mode: "160000", name: "sub", oid: commit };
  assert.deepEqual(await refusal([file("README.md"), gitlink]), { supported: false, kind: "gitlink", value: 1, limit: 0, lowerBound: false });
  assert.deepEqual(await refusal([gitlink, file(".git")]), { supported: false, kind: "gitlink", value: 1, limit: 0, lowerBound: false });
  assert.deepEqual(await refusal([gitlink, { ...gitlink, name: "sub2" }, file(".git")]),
    { supported: false, kind: "gitlink", value: 2, limit: 0, lowerBound: false });

  // Names that merely look like the refused ones are staged: only a .git component or .uzi/scratch is refused.
  const link: RawEntry = { mode: "120000", name: "link", oid: r.git(["hash-object", "-w", "--stdin"], "target") };
  const verdict = await refusal([
    file("README.md"), file(".gitattributes"), file(".gitignore"), link, dir(".github", [file("ci.yml")]),
    dir("my.git", [file("x")]), dir(".uzi", [file("notes.md"), dir("scratchy", [file("x")])]),
  ]);
  assert.ok(verdict.supported, JSON.stringify(verdict));
  assert.equal(verdict.admission.leaves, 8);
  assert.equal(verdict.admission.blobBytes, 7 * "content\n".length + "target".length);
});

test("each lowered base ceiling refuses with its kind, the measured value and its limit", async t => {
  const r = newRepo(t);
  const shared = r.git(["hash-object", "-w", "--stdin"], "shared\n");
  const twenty = r.git(["hash-object", "-w", "--stdin"], "twenty bytes of data\n");
  const base = importCommit(r, [
    { path: "a.txt", oid: shared }, { path: "dir/b.txt", oid: shared }, { path: "dir/sub/c.txt", oid: shared }, { path: "big.txt", oid: twenty },
  ]);
  const listing = r.bytes(["ls-tree", "-r", "-t", "-z", base]);
  const blobBytes = 3 * "shared\n".length + "twenty bytes of data\n".length;

  // Leaves: four leaves, five records, so a directory row counted as a leaf would change the value.
  assert.deepEqual(await r.cache({ leaves: 3 }).evalBaseSupported(r.repo, base),
    { supported: false, kind: "leaf_count", value: 4, limit: 3, lowerBound: false });
  assert.equal((await admit(r.cache({ leaves: 4 }), r.repo, base)).leaves, 4);

  // Listing bytes: the bound stops the producer, so the value is the bound plus one and only a lower bound.
  assert.deepEqual(await r.cache({ listingBytes: listing.length - 1 }).evalBaseSupported(r.repo, base),
    { supported: false, kind: "listing_bytes", value: listing.length, limit: listing.length - 1, lowerBound: true });
  assert.equal((await admit(r.cache({ listingBytes: listing.length }), r.repo, base)).listingBytes, listing.length);
  assert.deepEqual(await r.cache({ listingBytes: 16 }).evalBaseSupported(r.repo, base),
    { supported: false, kind: "listing_bytes", value: 17, limit: 16, lowerBound: true });

  // Tree bytes: a blob shared by three paths counts three times.
  assert.deepEqual(await r.cache({ blobBytes: blobBytes - 1 }).evalBaseSupported(r.repo, base),
    { supported: false, kind: "tree_bytes", value: blobBytes, limit: blobBytes - 1, lowerBound: false });
  assert.equal((await admit(r.cache({ blobBytes }), r.repo, base)).blobBytes, blobBytes);

  // File bytes: the largest single blob against the buffer the staging reader may hold.
  assert.deepEqual(await r.cache({ fileBufferBytes: 20 }).evalBaseSupported(r.repo, base),
    { supported: false, kind: "file_bytes", value: 21, limit: 20, lowerBound: false });
  await admit(r.cache({ fileBufferBytes: 21 }), r.repo, base);

  // Refusals are decided in a fixed order: listing bytes, leaves, tree bytes, file bytes.
  assert.equal((await r.cache({ listingBytes: 16, leaves: 1, blobBytes: 1, fileBufferBytes: 1 }).evalBaseSupported(r.repo, base) as { kind: string }).kind, "listing_bytes");
  assert.equal((await r.cache({ leaves: 1, blobBytes: 1, fileBufferBytes: 1 }).evalBaseSupported(r.repo, base) as { kind: string }).kind, "leaf_count");
  assert.equal((await r.cache({ blobBytes: 1, fileBufferBytes: 1 }).evalBaseSupported(r.repo, base) as { kind: string }).kind, "tree_bytes");
  assert.equal((await r.cache({ fileBufferBytes: 1 }).evalBaseSupported(r.repo, base) as { kind: string }).kind, "file_bytes");
});

test("a submodule at a path that is not UTF-8 is still named a gitlink, ahead of every other unsupported entry", async t => {
  const r = newRepo(t);
  const blob = r.git(["hash-object", "-w", "--stdin"], "content\n");
  const file = (name: string | Buffer): RawEntry => ({ mode: "100644", name, oid: blob });
  const commit = r.git(["rev-parse", "HEAD"]);
  const gitlink = (name: string | Buffer): RawEntry => ({ mode: "160000", name, oid: commit });
  const baseOf = (entries: RawEntry[]) => r.git(["commit-tree", rawTree(r, entries), "-m", "base"]);
  const cache = r.cache();
  const refusal = async (entries: RawEntry[]) => cache.evalBaseSupported(r.repo, baseOf(entries));
  const gitlinks = (value: number) => ({ supported: false, kind: "gitlink", value, limit: 0, lowerBound: false });
  const notUtf8 = (name: string) => Buffer.concat([Buffer.from(name), Buffer.from([0xff])]);

  // The listing row is `160000 commit <oid>\t<path>`: the path bytes are not UTF-8, the row is still a submodule.
  const listing = r.bytes(["ls-tree", "-r", "-t", "-z", baseOf([file("README.md"), gitlink(notUtf8("sub"))])]);
  assert.ok(listing.includes(Buffer.from([0xff, 0x00])), "the fixture's gitlink path must reach the listing as raw non-UTF-8 bytes");
  assert.deepEqual(await refusal([file("README.md"), gitlink(notUtf8("sub"))]), gitlinks(1));
  // Not the entry kind of its path: a gitlink beside other unsupported entries is still reported as one, and only gitlinks are counted.
  assert.deepEqual(await refusal([file(".git"), file("README.md"), gitlink(notUtf8("sub"))]), gitlinks(1));
  assert.deepEqual(await refusal([file("README.md"), file(notUtf8("odd")), gitlink(notUtf8("sub"))]), gitlinks(1));
  // Gitlinks with and without a UTF-8 path add up, and so does one below a directory.
  assert.deepEqual(await refusal([file("README.md"), gitlink("sub"), gitlink(notUtf8("sub"))]), gitlinks(2));
  const nested: RawEntry = { mode: "40000", name: "d", oid: rawTree(r, [gitlink(notUtf8("inner"))]) };
  assert.deepEqual(await refusal([file("README.md"), nested]), gitlinks(1));
  // Control: the same path bytes on a file are an unsupported entry, not a gitlink.
  assert.deepEqual(await refusal([file("README.md"), file(notUtf8("sub"))]),
    { supported: false, kind: "unsupported_entry", value: 1, limit: 0, lowerBound: false });
});

test("the base ceilings default to the production values and a test override may only lower them", () => {
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "eval-bounds-"));
  try {
    const production = new GitCache(dataDir, nullLogger());
    assert.deepEqual({ ...production.evalBaseCeilings },
      { leaves: 65_536, listingBytes: 4 * MIB, blobBytes: 512 * MIB, fileBufferBytes: 128 * MIB });
    const lowered = new GitCache(dataDir, nullLogger(), undefined, { evalBaseBounds: { leaves: 1, listingBytes: 2 } });
    assert.deepEqual({ ...lowered.evalBaseCeilings },
      { leaves: 1, listingBytes: 2, blobBytes: 512 * MIB, fileBufferBytes: 128 * MIB });
    for (const bounds of [
      { leaves: 0 }, { leaves: 65_537 }, { listingBytes: 4 * MIB + 1 }, { blobBytes: 512 * MIB + 1 }, { fileBufferBytes: 128 * MIB + 1 },
      { leaves: 1.5 }, { blobBytes: -1 }, { fileBufferBytes: Number.NaN },
    ]) {
      assert.throws(() => new GitCache(dataDir, nullLogger(), undefined, { evalBaseBounds: bounds }), /invalid eval base bound/);
    }
  } finally {
    fs.rmSync(dataDir, { recursive: true, force: true });
  }
});

// ---------------------------------------------------------------------------------------------
// 4. The base attribute probe
// ---------------------------------------------------------------------------------------------

const ATTRIBUTES = ["text", "crlf", "eol", "ident", "working-tree-encoding", "filter"];

test("a base whose attribute output exceeds the derived bound is refused in preflight, naming the stream", async t => {
  const dat = (count: number) => Array.from({ length: count }, (_, index) => ({ path: `f${String(index).padStart(4, "0")}.dat`, data: "x\n" }));

  // Stdout: one 2 KB value per attribute on every one of 1,150 paths is about 13.9 MB of output against a
  // bound of about 13.0 MB. The working tree carries the same .gitattributes the base tracks; the probe
  // reads only that file, so the .dat files themselves are not checked out.
  const stdoutRepo = newRepo(t);
  const value = "v".repeat(2000);
  const attributes = ATTRIBUTES.map(name => `*.dat ${name}=${value}\n`).join("");
  const stdoutBase = importCommit(stdoutRepo, [readmeEntry(), { path: ".gitattributes", data: attributes }, ...dat(1150)]);
  fs.writeFileSync(path.join(stdoutRepo.repo, ".gitattributes"), attributes);
  const stdoutListing = stdoutRepo.bytes(["ls-tree", "-r", "-t", "-z", stdoutBase]).length;
  const stdoutLimit = derivedAttributeLimit(stdoutListing);
  assert.deepEqual(await stdoutRepo.cache().evalBaseSupported(stdoutRepo.repo, stdoutBase),
    { supported: false, kind: "attribute_bytes", value: stdoutLimit + 1, limit: stdoutLimit, lowerBound: true, stream: "stdout" });

  // The bound is the base's, not a constant: the same attribute lines on a third of the paths fit.
  const fewer = importCommit(stdoutRepo, [readmeEntry(), { path: ".gitattributes", data: attributes }, ...dat(380)]);
  assert.equal((await admit(stdoutRepo.cache(), stdoutRepo.repo, fewer)).leaves, 382);

  // Stderr: every `!pattern` line makes Git print a two-line warning (99 bytes with the Git this was
  // written against). 260,000 lines leave room for a shorter message and still pass the 12.6 MB bound.
  const stderrRepo = newRepo(t);
  const warnings = "!x\n".repeat(260_000);
  const stderrBase = importCommit(stderrRepo, [readmeEntry(), { path: ".gitattributes", data: warnings }]);
  fs.writeFileSync(path.join(stderrRepo.repo, ".gitattributes"), warnings);
  const stderrLimit = derivedAttributeLimit(stderrRepo.bytes(["ls-tree", "-r", "-t", "-z", stderrBase]).length);
  assert.deepEqual(await stderrRepo.cache().evalBaseSupported(stderrRepo.repo, stderrBase),
    { supported: false, kind: "attribute_bytes", value: stderrLimit + 1, limit: stderrLimit, lowerBound: true, stream: "stderr" });
});

test("a base with ordinary attributes is admitted", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [
    readmeEntry(),
    { path: ".gitattributes", data: "*.txt text eol=lf\n*.sh text eol=lf\n*.png binary\n*.bin -text\n" },
    { path: "docs/guide.txt", data: "guide\n" }, { path: "scripts/run.sh", data: "#!/bin/sh\n", mode: "100755" },
    { path: "img/logo.png", data: "not really a png\n" }, { path: "blob.bin", data: "bin\n" },
  ]);
  checkout(r, base);
  const admission = await admit(r.cache(), r.repo, base);
  assert.equal(admission.leaves, 6);
});

test("a base whose own attribute values are not UTF-8 is refused in preflight, not in capture after model work", async t => {
  const r = newRepo(t);
  // A driver name nothing configures, so nothing is filtered; check-attr still prints its raw bytes,
  // which the capture decodes as strict UTF-8.
  const invalid = Buffer.concat([Buffer.from("*.dat filter=x"), Buffer.from([0xff, 0xfe]), Buffer.from("\n")]);
  const base = importCommit(r, [readmeEntry(), { path: ".gitattributes", data: invalid }, { path: "a.dat", data: "a\n" }]);
  checkout(r, base);
  assert.deepEqual(await r.cache().evalBaseSupported(r.repo, base),
    { supported: false, kind: "unsupported_entry", value: 1, limit: 0, lowerBound: true });

  // The control: the same rule with a UTF-8 driver name is admitted, and the capture reads it.
  const valid = importCommit(r, [readmeEntry(), { path: ".gitattributes", data: "*.dat filter=xé\n" }, { path: "a.dat", data: "a\n" }]);
  checkout(r, valid);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, valid);
  fs.writeFileSync(path.join(r.repo, "README.md"), "# changed\n");
  const artifact = await cache.captureEvalArtifact(r.repo, valid, admission, []);
  assert.ok("patch" in artifact);
  assert.match(artifact.patch.toString(), /\+# changed/);
});

test("a symlinked .gitattributes at any depth is an unsupported entry; a regular one and a link to one are not", async t => {
  const r = newRepo(t);
  // Git reads a symlinked .gitattributes only from the index: the capture's check-attr would apply the link
  // target's rules while its clean conversion (hash-object --path) would not, so the unchanged base would
  // not round-trip. The preflight refuses it before any model call.
  const base = importCommit(r, [
    readmeEntry(),
    { path: ".gitattributes", data: "*.txt text eol=crlf\n", mode: "120000" },
    { path: "sub/.gitattributes", data: "* ident\n", mode: "120000" },
    { path: "notes.txt", data: "a\nb\n" }, { path: "sub/a.txt", data: "a\n" },
  ]);
  checkout(r, base);
  assert.ok(fs.lstatSync(path.join(r.repo, "sub/.gitattributes")).isSymbolicLink());
  assert.deepEqual(await r.cache().evalBaseSupported(r.repo, base),
    { supported: false, kind: "unsupported_entry", value: 2, limit: 0, lowerBound: false });

  // The control: a regular .gitattributes, a file merely named like one and a symlink pointing at one are admitted.
  const control = importCommit(r, [
    readmeEntry(),
    { path: ".gitattributes", data: "*.txt text eol=lf\n" },
    { path: "docs/x.gitattributes", data: "* text\n", mode: "120000" },
    { path: "attributes-link", data: ".gitattributes", mode: "120000" },
    { path: "notes.txt", data: "a\nb\n" },
  ]);
  checkout(r, control);
  assert.equal((await admit(r.cache(), r.repo, control)).leaves, 5);
});

test("the probe and the capture ask check-attr the same question of an unchanged candidate", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [
    readmeEntry(),
    { path: ".gitattributes", data: "*.txt text eol=crlf\n*.bin -text\n*.md ident\n*.dat filter=unconfigured\n" },
    { path: "notes.txt", data: "a\nb\n" }, { path: "blob.bin", data: "bin\n" }, { path: "docs/guide.md", data: "guide\n" },
    { path: "data.dat", data: "data\n" }, { path: "a.log", data: "log\n" },
  ]);
  checkout(r, base);
  // Sources the pins must treat the same way in both calls: info attributes are honored, a global attributes file is not.
  fs.writeFileSync(path.join(r.repo, ".git/info/attributes"), "*.log text eol=lf\n");
  const global = path.join(r.dataDir, "global-attributes");
  fs.writeFileSync(global, "*.dat eol=lf\n");
  r.git(["config", "core.attributesFile", global]);

  const cache = r.cache();
  const calls = spyRunnerBytes(t, cache);
  const admission = await admit(cache, r.repo, base);
  const probe = calls.filter(isCheckAttr);
  calls.length = 0;
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  const capture = calls.filter(isCheckAttr);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.length, 0, "the candidate is unchanged");
  assert.equal(probe.length, 1);
  assert.equal(capture.length, 1);

  // The same input, the same pins (apart from the throwaway repository), the same bound, the same bytes.
  const normalized = (args: string[]) => args.map(arg => arg.startsWith("--git-dir=") ? "--git-dir=<conversion>" : arg);
  assert.deepEqual(normalized(capture[0]!.args), normalized(probe[0]!.args));
  assert.ok(probe[0]!.input && capture[0]!.input);
  assert.ok(probe[0]!.input.equals(capture[0]!.input!), "the probe and the capture must ask about the same paths in the same order");
  assert.ok(probe[0]!.stdout.length > 0);
  assert.ok(probe[0]!.stdout.equals(capture[0]!.stdout), "the probe and the capture must read the same attributes");
  const listing = r.bytes(["ls-tree", "-r", "-t", "-z", base]).length;
  assert.equal(probe[0]!.maxBuffer, derivedAttributeLimit(listing));
  assert.equal(capture[0]!.maxBuffer, derivedAttributeLimit(listing));

  // And what they read is what the pins promise.
  const fields = probe[0]!.stdout.toString("latin1").split("\0");
  assert.equal(fields.pop(), "");
  const attributeOf = new Map<string, string>();
  for (let index = 0; index < fields.length; index += 3) attributeOf.set(`${fields[index]}:${fields[index + 1]}`, fields[index + 2]!);
  assert.equal(attributeOf.get("a.log:eol"), "lf");
  assert.equal(attributeOf.get("a.log:text"), "set");
  assert.equal(attributeOf.get("notes.txt:eol"), "crlf");
  assert.equal(attributeOf.get("data.dat:eol"), "unspecified");
  assert.equal(attributeOf.get("data.dat:filter"), "unconfigured");
});

// ---------------------------------------------------------------------------------------------
// 5. An output overflow is attributed to the stream that overflowed
// ---------------------------------------------------------------------------------------------

test("a listing overflow is a listing_bytes refusal only when stdout overflowed", { skip: process.env.UZI_UID_SPLIT === "1" }, async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), { path: "a.txt", data: "a\n" }]);
  const realGit = execFileSync("sh", ["-c", "command -v git"]).toString().trim();
  const shimDir = fs.mkdtempSync(path.join(r.dataDir, "shim-"));
  const log = path.join(shimDir, "calls.log");
  const install = (emit: string) => {
    fs.writeFileSync(path.join(shimDir, "git"), [
      "#!/bin/sh",
      'for arg in "$@"; do',
      '  if [ "$arg" = "ls-tree" ]; then',
      `    echo "$*" >> '${log}'`,
      `    ${emit}`,
      "    exit 0",
      "  fi",
      "done",
      `exec '${realGit}' "$@"`, "",
    ].join("\n"), { mode: 0o755 });
    fs.rmSync(log, { force: true });
  };
  const previous = process.env.UZI_RUNNER_PATH;
  process.env.UZI_RUNNER_PATH = `${shimDir}:${process.env.PATH}`;
  t.after(() => {
    if (previous === undefined) delete process.env.UZI_RUNNER_PATH;
    else process.env.UZI_RUNNER_PATH = previous;
  });
  const cache = r.cache({ listingBytes: 4096 });
  const shimmed = () => fs.existsSync(log) && fs.readFileSync(log, "utf8").includes(`ls-tree -r -t -z ${base}`);

  // Git writes past the cap on stderr only and exits 0: the listing failed, it was not too long.
  install("head -c 8192 /dev/zero | tr '\\0' 'e' >&2");
  await assert.rejects(cache.evalBaseSupported(r.repo, base), /eval base listing failed/);
  assert.ok(shimmed(), "the shim must have answered the preflight listing");

  // The same overflow on stdout is the listing bound.
  install("head -c 8192 /dev/zero | tr '\\0' 'o'");
  assert.deepEqual(await cache.evalBaseSupported(r.repo, base),
    { supported: false, kind: "listing_bytes", value: 4097, limit: 4096, lowerBound: true });
  assert.ok(shimmed());

  // And a listing the bound admits goes through the shim's passthrough to the real Git.
  fs.rmSync(path.join(shimDir, "git"));
  fs.writeFileSync(path.join(shimDir, "git"), `#!/bin/sh\necho "$*" >> '${log}'\nexec '${realGit}' "$@"\n`, { mode: 0o755 });
  fs.rmSync(log, { force: true });
  assert.equal((await admit(cache, r.repo, base)).leaves, 2);
  assert.ok(fs.readFileSync(log, "utf8").includes("ls-tree"), "the passthrough shim must have carried the preflight");
});

// ---------------------------------------------------------------------------------------------
// 6. The admitted listing cannot be forged by the candidate
// ---------------------------------------------------------------------------------------------

test("a candidate git replace of a base subtree does not widen the staging allowance", async t => {
  const r = newRepo(t);
  const blob = r.git(["hash-object", "-w", "--stdin"], "shared\n");
  const readme = r.git(["hash-object", "-w", "--stdin"], "# fixture\n");
  const real = r.git(["mktree"], `100644 blob ${blob}\tkeep\n`);
  const forged = r.git(["mktree"], `100644 blob ${blob}\tkeep\n` +
    Array.from({ length: 8193 }, (_, index) => `100644 blob ${blob}\tx-${String(index).padStart(4, "0")}\n`).join(""));
  const rootOf = (sub: string) => r.git(["mktree"], `100644 blob ${readme}\tREADME.md\n040000 tree ${sub}\tsub\n`);
  const base = r.git(["commit-tree", rootOf(real), "-m", "base"]);
  // The candidate's HEAD tracks 8,193 paths the real base does not hold.
  checkout(r, r.git(["commit-tree", rootOf(forged), "-p", base, "-m", "candidate"]));
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  assert.equal(admission.leaves, 2);

  // The candidate replaces the real subtree by the forged one: a Git that honored it would see 8,195 base leaves.
  r.git(["replace", real, forged]);
  assert.equal(r.git(["ls-tree", "-r", base]).split("\n").length, 8195, "the replacement must be live for ordinary Git");
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /staging path budget/);
});

test("a base stored as loose objects: a forged loose subtree is refused, and cannot shadow a packed one", async t => {
  const r = newRepo(t);
  const alpha = r.git(["hash-object", "-w", "--stdin"], "alpha\n");
  const beta = r.git(["hash-object", "-w", "--stdin"], "beta\n");
  const readme = r.git(["hash-object", "-w", "--stdin"], "# fixture\n");
  const sub = r.git(["mktree"], `100644 blob ${alpha}\ta\n100644 blob ${beta}\tb\n`);
  const root = r.git(["mktree"], `100644 blob ${readme}\tREADME.md\n040000 tree ${sub}\tsub\n`);
  const base = r.git(["commit-tree", root, "-m", "base"]);
  checkout(r, base);
  const looseFile = path.join(r.repo, ".git/objects", sub.slice(0, 2), sub.slice(2));
  assert.ok(fs.existsSync(looseFile), "the base subtree must be a loose object");
  const genuine = r.git(["ls-tree", "-r", base]);
  const forge = () => {
    const body = Buffer.concat([r.bytes(["cat-file", "tree", sub]), Buffer.from("100644 zz-forged\0"), Buffer.from(alpha, "hex")]);
    fs.chmodSync(looseFile, 0o644);
    fs.writeFileSync(looseFile, deflateSync(Buffer.concat([Buffer.from(`tree ${body.length}\0`), body])));
  };

  // Loose: overwriting the object in place changes what an ordinary ls-tree shows, and the capture refuses it.
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  forge();
  const forgedListing = r.git(["ls-tree", "-r", base]);
  assert.match(forgedListing, /\tsub\/zz-forged$/m, "the forged loose object must be what Git reads");
  assert.notEqual(forgedListing, genuine);
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval base listing changed/);

  // Packed: a loose object planted for a packed OID is shadowed, so the listing and the capture are unchanged.
  const packed = newRepo(t);
  const packedSub = packed.git(["mktree"], `100644 blob ${packed.git(["hash-object", "-w", "--stdin"], "alpha\n")}\ta\n`);
  const packedBlob = packed.git(["rev-parse", `${packedSub}:a`]);
  const packedReadme = packed.git(["hash-object", "-w", "--stdin"], "# fixture\n");
  const packedBase = packed.git(["commit-tree", packed.git(["mktree"], `100644 blob ${packedReadme}\tREADME.md\n040000 tree ${packedSub}\tsub\n`), "-m", "base"]);
  checkout(packed, packedBase);
  packed.git(["repack", "-a", "-d", "-q"]);
  const packedLoose = path.join(packed.repo, ".git/objects", packedSub.slice(0, 2), packedSub.slice(2));
  assert.ok(!fs.existsSync(packedLoose), "repack must have removed the loose copy");
  const packedListing = packed.git(["ls-tree", "-r", packedBase]);
  const packedAdmission = await admit(packed.cache(), packed.repo, packedBase);
  const planted = Buffer.concat([packed.bytes(["cat-file", "tree", packedSub]), Buffer.from("100644 zz-forged\0"), Buffer.from(packedBlob, "hex")]);
  fs.mkdirSync(path.dirname(packedLoose), { recursive: true });
  fs.writeFileSync(packedLoose, deflateSync(Buffer.concat([Buffer.from(`tree ${planted.length}\0`), planted])));
  assert.ok(fs.existsSync(packedLoose));
  assert.equal(packed.git(["ls-tree", "-r", packedBase]), packedListing, "a packed object is read before a loose one");
  const artifact = await packed.cache().captureEvalArtifact(packed.repo, packedBase, packedAdmission, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.length, 0);
});

// ---------------------------------------------------------------------------------------------
// 10. The staging buffer cap
// ---------------------------------------------------------------------------------------------

test("a converted file whose working-tree size passes the buffer cap while its blob does not is refused in capture only", async t => {
  const r = newRepo(t);
  const lines = "a\n".repeat(50);
  const base = importCommit(r, [readmeEntry(), { path: ".gitattributes", data: "*.txt text eol=crlf\n" }, { path: "crlf.txt", data: lines }]);
  checkout(r, base);
  assert.equal(fs.statSync(path.join(r.repo, "crlf.txt")).size, 150, "eol=crlf must expand the checkout");

  // The largest blob is 100 bytes, under the 120 byte cap; the checkout the capture reads is 150.
  const cache = r.cache({ fileBufferBytes: 120 });
  const admission = await admit(cache, r.repo, base);
  assert.equal(admission.blobBytes, 10 + 20 + 100);
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging file buffer limit exceeded/);

  // The cap is the cause: the same capture under a cap that holds the expanded file stages it.
  const roomy = r.cache({ fileBufferBytes: 150 });
  const artifact = await roomy.captureEvalArtifact(r.repo, base, await admit(roomy, r.repo, base), []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.length, 0);
});

// ---------------------------------------------------------------------------------------------
// 7. Candidate allowances do not follow the base
// ---------------------------------------------------------------------------------------------

test("on a large base, 8,192 committed additions pass without a hash-object spawn and 8,193 do not", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), ...largeEntries(LARGE_FILES)]);
  const additions = (count: number) => Array.from({ length: count }, (_, index) => ({ path: `a/${String(index).padStart(4, "0")}`, data: "x\n" }));
  const parent = importCommit(r, additions(8192), base);
  checkout(r, parent);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  assert.ok(admission.leaves > 8192);

  r.commands.length = 0;
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.tree, r.git(["rev-parse", `${parent}^{tree}`]));
  assert.equal(artifact.patch.toString().match(/^diff --git /gm)?.length, 8192);
  // Paths the parent already tracks are verified in memory: nothing hashes a path through Git.
  assert.equal(r.commands.filter(args => args.includes("hash-object")).length, 0);
  assert.ok(r.commands.some(args => args.includes("read-tree")));

  // One more committed addition is one path too many, refused before any index is opened.
  checkout(r, importCommit(r, [{ path: "a/8192", data: "x\n" }], parent));
  r.commands.length = 0;
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /staging path budget/);
  assert.ok(r.commands.every(args => !args.includes("read-tree")));
});

test("on a large base, 8,193 untracked paths are refused before the index is read", async t => {
  const r = newRepo(t);
  const base = largeBase(r);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  for (let index = 0; index < 8193; index++) {
    const dir = path.join(r.repo, "u", String(index % 100));
    if (index < 100) fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(path.join(dir, `f${index}`), "x\n");
  }
  r.commands.length = 0;
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /staging path budget/);
  assert.ok(r.commands.some(args => args.includes("ls-files") && args.includes("--others")), "the untracked listing must have been read");
  assert.ok(r.commands.every(args => !args.includes("read-tree")), "no index may be opened for an over-budget path set");
});

test("on a large base, candidate metadata reads keep their fixed 2 MiB bound", async t => {
  const r = newRepo(t);
  const base = largeBase(r);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  const derivedBound = admission.listingBytes + 2 * MIB;
  const between = (size: number) => assert.ok(size > 2 * MIB && size < derivedBound,
    `${size} must be above 2 MiB and below the base-derived listing bound ${derivedBound}`);

  await t.test("an untracked listing above 2 MiB", async () => {
    // 4,600 paths (well under the path budget) of 501 bytes each: a 2.3 MB listing.
    const directory = "L".repeat(250);
    fs.mkdirSync(path.join(r.repo, directory));
    for (let index = 0; index < 4600; index++) {
      fs.writeFileSync(path.join(r.repo, directory, `${String(index).padStart(5, "0")}${"n".repeat(245)}`), "");
    }
    between(r.bytes(["ls-files", "--others", "--exclude-standard", "-z"]).length);
    await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging Git command failed/);
    fs.rmSync(path.join(r.repo, directory), { recursive: true });
  });

  await t.test("an info attributes file above 2 MiB", async () => {
    const file = path.join(r.repo, ".git/info/attributes");
    fs.writeFileSync(file, `#${"c".repeat(99)}\n`.repeat(23_000));
    between(fs.statSync(file).size);
    await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /byte limit/);
    fs.rmSync(file);
  });

  await t.test("filter driver configuration above 2 MiB", async () => {
    const file = path.join(r.repo, ".git/config");
    const original = fs.readFileSync(file);
    fs.appendFileSync(file, Array.from({ length: 2500 }, (_, index) => `[filter "d${index}"]\n\tclean = ${"c".repeat(900)}\n`).join(""));
    between(r.bytes(["config", "--null", "--get-regexp", "^filter\\..*\\.(clean|process|required)$"]).length);
    await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging Git command failed/);
    fs.writeFileSync(file, original);
  });

  // Nothing above left a trace: the same capture of the unchanged candidate succeeds.
  const clean = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in clean);
  assert.equal(clean.patch.length, 0);
});

// ---------------------------------------------------------------------------------------------
// 8. Changed-content limits do not follow the base
// ---------------------------------------------------------------------------------------------

const sparseFile = (file: string, size: number) => { fs.closeSync(fs.openSync(file, "w")); fs.truncateSync(file, size); };

/** Compressible, NUL-free text of at least `size` bytes whose first line is `entry 0:`. */
function compressibleText(size: number): string {
  const lines: string[] = [];
  for (let index = 0, total = 0; total < size; index++) {
    const line = `entry ${index}: the quick brown fox jumps over the lazy dog\n`;
    lines.push(line);
    total += line.length;
  }
  return lines.join("");
}

test("on a large base, deleting a 64 MiB file passes the changed-blob budget and one byte more does not", async t => {
  const r = newRepo(t);
  const edge = path.join(r.dataDir, "edge");
  const over = path.join(r.dataDir, "over");
  sparseFile(edge, 64 * MIB);
  sparseFile(over, 64 * MIB + 1);
  const base = largeBase(r, [
    { path: "edge.bin", oid: r.git(["hash-object", "-w", edge]) }, { path: "over.bin", oid: r.git(["hash-object", "-w", over]) },
  ]);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  assert.ok(admission.leaves > 8192);

  // The deleted blob is changed content: it counts against the fixed budget, however large the base is.
  fs.rmSync(path.join(r.repo, "edge.bin"));
  const passed = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in passed);
  assert.match(passed.patch.toString(), /deleted file mode 100644/);
  r.git(["checkout", "--", "edge.bin"]);
  fs.rmSync(path.join(r.repo, "over.bin"));
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /changed blob budget/);
});

test("on a large base, a change whose patch exceeds 2 MiB returns sizes only", async t => {
  const r = newRepo(t);
  const base = largeBase(r);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  fs.writeFileSync(path.join(r.repo, "oversized.txt"), compressibleText(2 * MIB + 512 * 1024));
  // Compared field by field: an assertion diff of a full artifact would print its patch and pack.
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok(!("patch" in artifact), "an oversized patch must not be returned");
  assert.equal(artifact.patchSize, EVAL_ARTIFACT_LIMIT + 1);
  assert.equal(artifact.packSize, 0);
  assert.deepEqual(Object.keys(artifact).sort(), ["packSize", "patchSize"]);
});

test("on a large base, a one-line edit of an incompressible base file returns sizes only when its pack passes 2 MiB", async t => {
  const r = newRepo(t);
  const random = randomBytes(3 * MIB).toString("base64").replace(/(.{76})/g, "$1\n");
  assert.ok(random.length >= 4 * MIB);
  const base = largeBase(r, [{ path: "random.b64", data: random }]);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  fs.writeFileSync(path.join(r.repo, "random.b64"), (random[0] === "Z" ? "Y" : "Z") + random.slice(1));
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok(!("patch" in artifact), "the pack of the new blob cannot fit");
  assert.ok(artifact.patchSize > 0 && artifact.patchSize < EVAL_ARTIFACT_LIMIT, "a one-line patch is small");
  assert.ok(artifact.packSize > EVAL_ARTIFACT_LIMIT);
});

test("on a large base, the optional publication scan is gated by bytes alone and the call-site bounds are fixed", async t => {
  const r = newRepo(t);
  const small = compressibleText(3 * MIB);
  const large = compressibleText(7 * MIB);
  const base = largeBase(r, [{ path: "small.txt", data: small }, { path: "large.txt", data: large }]);
  const cache = r.cache();
  const calls = spyRunnerBytes(t, cache);
  const scans = spyCredentialScan(t, cache);
  const admission = await admit(cache, r.repo, base);
  const delivered: EvalPublicationScanInputs[] = [];
  const capture = () => cache.captureEvalArtifact(r.repo, base, admission, [], inputs => { delivered.push(inputs); });
  const changedEntries = (tree: string) => r.bytes(["diff", "--raw", "-z", "--no-renames", base, tree]).toString("latin1")
    .split("\0").filter(field => field.startsWith(":")).length;

  // A one-line edit of a compressible 7 MiB file: a full artifact, nothing else that would stop the scan.
  calls.length = 0;
  fs.writeFileSync(path.join(r.repo, "large.txt"), large.replace("entry 0:", "entry X:"));
  const artifact = await capture();
  assert.ok("patch" in artifact);
  assert.ok(artifact.patch.length > 0 && artifact.patch.length < EVAL_ARTIFACT_LIMIT);
  assert.ok(artifact.pack.length > 0 && artifact.pack.length < EVAL_ARTIFACT_LIMIT);
  assert.ok(!artifact.patch.includes("\nGIT binary patch\n"));
  assert.ok(changedEntries(artifact.tree) < 16_384);
  // Both sides of the 7 MiB blob are custody the scan would hold: over its 8 MiB cap, so it is not delivered.
  assert.equal(delivered.length, 0);

  // Call-site bounds, observed on the calls this capture made.
  const diffTree = calls.filter(call => call.args.includes("diff-tree"));
  assert.equal(diffTree.length, 2);
  for (const call of diffTree) assert.equal(call.maxBuffer, 2 * MIB);
  for (const name of ["diff", "pack-objects"]) {
    const call = calls.filter(candidate => candidate.args.includes(name) && !candidate.args.includes("diff-tree"));
    assert.equal(call.length, 1, name);
    assert.equal(call[0]!.maxBuffer, EVAL_ARTIFACT_LIMIT + 1, name);
  }
  assert.deepEqual(scans, [{ caps: { maxObjects: 16_384, maxTotalBytes: 64 * MIB + 2 * MIB } }]);

  // The same edit of a 3 MiB file stays inside the cap, and is delivered.
  fs.writeFileSync(path.join(r.repo, "large.txt"), large);
  const editedSmall = small.replace("entry 0:", "entry X:");
  fs.writeFileSync(path.join(r.repo, "small.txt"), editedSmall);
  const control = await capture();
  assert.ok("patch" in control);
  assert.equal(delivered.length, 1);
  const originalBytes = Buffer.from(small);
  const editedBytes = Buffer.from(editedSmall);
  assert.ok(delivered[0]!.text.some(part => part.equals(originalBytes)), "scan text includes the original small.txt");
  assert.ok(delivered[0]!.text.some(part => part.equals(editedBytes)), "scan text includes the edited small.txt");
});

test("the optional publication scan counts identical blobs at each snapshot path", async t => {
  const r = newRepo(t);
  const names = ["first.txt", "second.txt"];
  const original = compressibleText(3 * MIB);
  const edited = original.replace("entry 0:", "entry X:");
  const base = importCommit(r, names.map(path => ({ path, data: original })));
  checkout(r, base);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  for (const name of names) fs.writeFileSync(path.join(r.repo, name), edited);

  const delivered: EvalPublicationScanInputs[] = [];
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, [], inputs => { delivered.push(inputs); });
  assert.ok("patch" in artifact);
  assert.ok(artifact.patch.length > 0 && artifact.patch.length < EVAL_ARTIFACT_LIMIT);
  assert.ok(artifact.pack.length > 0 && artifact.pack.length < EVAL_ARTIFACT_LIMIT);
  assert.ok(!artifact.patch.includes("\nGIT binary patch\n"));
  assert.deepEqual(r.bytes(["diff", "--name-only", "-z", base, artifact.tree]).toString().split("\0").filter(Boolean), names);

  // The text holds each of the two blobs once. The snapshot holds both versions at both paths.
  const blobBytes = Buffer.byteLength(original) + Buffer.byteLength(edited);
  const nameBytes = names.reduce((total, name) => total + Buffer.byteLength(name) + 1, 0);
  assert.ok(blobBytes + artifact.patch.length + nameBytes + 3 < 8 * MIB, "scan text fits");
  assert.ok(2 * (blobBytes + nameBytes) > 8 * MIB, "per-path snapshot exceeds the limit");
  assert.equal(delivered.length, 0, "the snapshot limit must withhold the scan inputs");
});

test("on a large base, the optional publication scan is gated at 16,384 changed entries", async t => {
  const r = newRepo(t);
  const base = largeBase(r);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  const edits = (count: number) => Array.from({ length: count }, (_, index) => ({ path: largePath(index), data: `v1-${index}\n` }));
  const delivered: EvalPublicationScanInputs[] = [];
  const capture = () => cache.captureEvalArtifact(r.repo, base, admission, [], inputs => { delivered.push(inputs); });

  // Each edit changes one blob on each side of the diff: 8,192 edits are exactly 16,384 changed entries.
  const parent = importCommit(r, edits(8192), base);
  checkout(r, parent);
  const exact = await capture();
  assert.ok("patch" in exact);
  assert.equal(r.bytes(["diff", "--raw", "-z", "--no-renames", base, exact.tree]).toString("latin1").split("\0").filter(field => field.startsWith(":")).length, 8192);
  assert.equal(delivered.length, 1, "16,384 changed entries are within the gate");

  checkout(r, importCommit(r, edits(8193).slice(8192), parent));
  const over = await capture();
  assert.ok("patch" in over);
  assert.equal(over.patch.toString().match(/^diff --git /gm)?.length, 8193);
  assert.equal(delivered.length, 1, "16,386 changed entries are over the gate");
});

test("the publication scan refuses more than 16,384 path components",
  { skip: !gitleaksBin && process.env.GITHUB_ACTIONS !== "true" }, async t => {
  assert.ok(gitleaksBin, "CI installs gitleaks on PATH");
  const r = newRepo(t);
  const cache = new GitCache(r.dataDir, nullLogger(), undefined, { gitleaksBin });
  const inputs = (names: string[]): EvalPublicationScanInputs => ({
    text: [Buffer.from("plain text\n")],
    sides: [names.map(name => ({ name: Buffer.from(name), body: Buffer.from("ok\n") }))],
  });
  const names = Array.from({ length: 8192 }, (_, index) => `d/${String(index).padStart(4, "0")}`);
  const signal = new AbortController().signal;
  // Two components per name: 16,384 are within the cap, one more is not.
  assert.equal(await cache.scanEvalPublication(inputs(names), signal), true);
  assert.equal(await cache.scanEvalPublication(inputs([...names, "z"]), signal), false);
});

// ---------------------------------------------------------------------------------------------
// 9. The verification budget
// ---------------------------------------------------------------------------------------------

test("the verification budget is the admitted blob bytes plus 64 MiB, charged before equality is checked", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), { path: ".gitattributes", data: "*.txt text eol=crlf\n" }, { path: "crlf.txt", data: "a\nb\nc\n" }]);
  checkout(r, base);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  // Capture charges what it reads from the working tree: the CRLF checkout is larger than its blob.
  const worktreeBytes = ["README.md", ".gitattributes", "crlf.txt"].reduce((sum, name) => sum + fs.statSync(path.join(r.repo, name)).size, 0);
  assert.ok(worktreeBytes > admission.blobBytes);
  const exact = admission.blobBytes + 64 * MIB - worktreeBytes;
  assert.ok(exact > 0 && exact <= 64 * MIB, "the last file must also fit the changed-content allowance");

  const file = path.join(r.repo, "zzz");
  sparseFile(file, exact);
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact, "reads of exactly the base's blob bytes plus 64 MiB are within budget");
  assert.match(artifact.patch.toString(), /diff --git a\/zzz b\/zzz/);

  fs.truncateSync(file, exact + 1);
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging verification budget exceeded/);
});

for (const [size, label, passes] of [[64 * MIB, "64 MiB", true], [64 * MIB + 1, "64 MiB + 1 byte", false]] as const) {
  test(`two committed copies of a ${label} blob ${passes ? "stay within" : "exceed"} the verification budget`, async t => {
    const r = newRepo(t);
    const source = path.join(r.dataDir, "blob");
    sparseFile(source, size);
    const oid = r.git(["hash-object", "-w", source]);
    const base = importCommit(r, [readmeEntry(), { path: "big", oid }]);
    const parent = importCommit(r, [{ path: "big2", oid }], base);
    // Index only: the working copies are sparse, so no 64 MiB file is written twice.
    r.git(["update-ref", "HEAD", parent]);
    r.git(["read-tree", "HEAD"]);
    sparseFile(path.join(r.repo, "big"), size);
    sparseFile(path.join(r.repo, "big2"), size);
    const cache = r.cache();
    const admission = await admit(cache, r.repo, base);
    assert.equal(admission.blobBytes, size + "# fixture\n".length);

    // Reading both copies costs 2 * size + the README against a budget of size + the README + 64 MiB.
    if (passes) {
      const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
      assert.ok("patch" in artifact);
      assert.match(artifact.patch.toString(), /diff --git a\/big2 b\/big2/);
    } else {
      await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging verification budget exceeded/);
    }
  });
}

// ---------------------------------------------------------------------------------------------
// 11. The check-attr bound follows the base
// ---------------------------------------------------------------------------------------------

test("on a large base, check-attr output is bounded by 6 x (listing + 2 MiB): accepted above 12 MiB, refused above it on either stream", async t => {
  const r = newRepo(t);
  // An unconfigured filter driver with a long name: it prints a long value for every path and converts nothing.
  const attributes = (length: number) => `* filter=${"d".repeat(length)}\n`;
  const base = largeBase(r, [{ path: ".gitattributes", data: attributes(1500) }]);
  const cache = r.cache();
  const calls = spyRunnerBytes(t, cache);
  const admission = await admit(cache, r.repo, base);
  const limit = derivedAttributeLimit(r.bytes(["ls-tree", "-r", "-t", "-z", base]).length);
  assert.equal(limit, 6 * (admission.listingBytes + 2 * MIB));
  assert.ok(limit > 12 * MIB, "a base this large derives a bound above today's fixed 12 MiB");

  const probe = calls.filter(isCheckAttr);
  assert.equal(probe.length, 1);
  assert.ok(probe[0]!.stdout.length > 12 * MIB && probe[0]!.stdout.length < limit, `${probe[0]!.stdout.length} must sit between 12 MiB and ${limit}`);
  assert.equal(probe[0]!.maxBuffer, limit);

  // The candidate leaves the base alone: its output is as large, and accepted.
  calls.length = 0;
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.length, 0);
  const accepted = calls.filter(isCheckAttr);
  assert.equal(accepted.length, 1);
  assert.equal(accepted[0]!.maxBuffer, limit);
  assert.ok(accepted[0]!.stdout.length > 12 * MIB && !accepted[0]!.exceeded);

  // A candidate that rewrites .gitattributes so the output passes the bound is refused: values on stdout...
  fs.writeFileSync(path.join(r.repo, ".gitattributes"), attributes(2030));
  calls.length = 0;
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging attribute listing exceeded/);
  assert.deepEqual(calls.filter(isCheckAttr).map(call => [call.exceeded, call.stream, call.maxBuffer]), [[true, "stdout", limit]]);

  // ...and `!pattern` warnings on stderr: sized for a warning of at least 50 bytes a line (99 with the Git this was written against).
  fs.writeFileSync(path.join(r.repo, ".gitattributes"), "!x\n".repeat(Math.ceil((limit + MIB) / 50)));
  calls.length = 0;
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staging attribute listing exceeded/);
  assert.deepEqual(calls.filter(isCheckAttr).map(call => [call.exceeded, call.stream, call.maxBuffer]), [[true, "stderr", limit]]);
});

// ---------------------------------------------------------------------------------------------
// 12. A base whose own listing is over 2 MiB
// ---------------------------------------------------------------------------------------------

const LONG_DIRECTORY = "L".repeat(250);

/**
 * A checked-out base of 4,600 small files at 501-byte nested paths (and a README): its `ls-tree -r -t -z` listing
 * and the index listing of its checkout are each about 2.5 MB, over the fixed 2 MiB metadata limit, and well
 * under the 8,192 path budget.
 */
function longListingBase(r: Repo): string {
  const files = Array.from({ length: 4600 }, (_, index) =>
    ({ path: `${LONG_DIRECTORY}/${String(index).padStart(5, "0")}${"n".repeat(245)}`, data: "x\n" }));
  const base = importCommit(r, [readmeEntry(), ...files]);
  checkout(r, base);
  assert.ok(r.bytes(["ls-tree", "-r", "-t", "-z", base]).length > 2 * MIB, "the base listing must be over 2 MiB");
  assert.ok(r.bytes(["ls-files", "--stage", "-z"]).length > 2 * MIB, "the index listing must be over 2 MiB");
  return base;
}

// The capture sizes its base re-listing, parent tree, staging index and final tree reads from the admission.
// The first test pins the base, staging index and final tree caps. The second also pins the parent cap.

test("a base whose listing is over 2 MiB is admitted and a one-file change is captured (re-listing and index listing)", async t => {
  const r = newRepo(t);
  const base = longListingBase(r);
  const listing = r.bytes(["ls-tree", "-r", "-t", "-z", base]);
  const cache = r.cache();
  const calls = spyRunnerBytes(t, cache);
  const admission = await admit(cache, r.repo, base);
  assert.equal(admission.listingBytes, listing.length);
  assert.equal(admission.leaves, 4601);

  fs.writeFileSync(path.join(r.repo, "README.md"), "# changed\n");
  calls.length = 0;
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.toString().match(/^diff --git /gm)?.length, 1);
  assert.match(artifact.patch.toString(), /\+# changed/);

  // HEAD is the base, so the two tree listings are the base and the final staged tree.
  const listings = calls.filter(call => call.args.includes("ls-tree"));
  assert.equal(listings.length, 2);
  assert.ok(listings[0]!.args.includes(base) && listings[0]!.stdout.length === listing.length && !listings[0]!.exceeded);
  assert.equal(listings[0]!.maxBuffer, Math.max(admission.listingBytes, 2 * MIB), "the re-listing cap");
  assert.ok(listings[1]!.args.includes(artifact.tree) && listings[1]!.stdout.length > 2 * MIB && !listings[1]!.exceeded);
  assert.equal(listings[1]!.maxBuffer, admission.listingBytes + 2 * MIB, "the final tree listing cap");
  const staged = calls.filter(call => call.args.includes("ls-files") && call.args.includes("--stage"));
  assert.equal(staged.length, 1);
  assert.ok(staged[0]!.stdout.length > 2 * MIB && !staged[0]!.exceeded);
  assert.equal(staged[0]!.maxBuffer, admission.listingBytes + 2 * MIB, "the index listing cap");
});

test("a base whose listing is over 2 MiB is captured when HEAD is a child of the base (parent listing)", async t => {
  const r = newRepo(t);
  const base = longListingBase(r);
  const parent = importCommit(r, [{ path: "extra.txt", data: "extra\n" }], base);
  checkout(r, parent);
  const cache = r.cache();
  const calls = spyRunnerBytes(t, cache);
  const admission = await admit(cache, r.repo, base);

  fs.writeFileSync(path.join(r.repo, "README.md"), "# changed\n");
  calls.length = 0;
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.toString().match(/^diff --git /gm)?.length, 2, "the child's addition and the edit");
  assert.equal(artifact.tree === r.git(["rev-parse", `${base}^{tree}`]), false);

  // HEAD's own tree was listed, and it is over 2 MiB too.
  const parentListing = calls.filter(call => call.args.includes("ls-tree") && call.args.includes(parent));
  assert.equal(parentListing.length, 1);
  assert.ok(parentListing[0]!.stdout.length > 2 * MIB && !parentListing[0]!.exceeded);
  assert.equal(parentListing[0]!.maxBuffer, admission.listingBytes + 2 * MIB, "the parent listing cap");
  const staged = calls.filter(call => call.args.includes("ls-files") && call.args.includes("--stage"));
  assert.equal(staged.length, 1);
  assert.equal(staged[0]!.maxBuffer, admission.listingBytes + 2 * MIB, "the index listing cap");
});

test("capture refuses a staged tree whose directory-inclusive listing exceeds its allowance", async t => {
  const r = newRepo(t);
  const base = r.git(["rev-parse", "HEAD"]);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  const limit = admission.listingBytes + 2 * MIB;
  for (const name of listingFixturePaths("a", 160)) {
    const file = path.join(r.repo, name);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, "fixture\n");
  }
  r.git(["add", "--all"]);
  const tree = r.git(["write-tree"]);
  assert.equal(r.git(["rev-parse", "HEAD"]), base);
  assert.ok(r.bytes(["ls-files", "--stage", "-z"]).length < limit);
  assert.ok(r.bytes(["ls-tree", "-r", "-z", tree]).length < limit);
  assert.ok(r.bytes(["ls-tree", "-r", "-t", "-z", tree]).length > limit);
  await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval staged tree listing exceeds byte limit/);
});

// ---------------------------------------------------------------------------------------------
// 13. The listing digest
// ---------------------------------------------------------------------------------------------

for (const variant of ["a blob oid swapped for another", "an entry renamed to a name of the same length"] as const) {
  test(`a same-length forgery of a loose base subtree (${variant}) is refused by the listing digest`, async t => {
    const r = newRepo(t);
    const alpha = r.git(["hash-object", "-w", "--stdin"], "alpha\n");
    const beta = r.git(["hash-object", "-w", "--stdin"], "beta\n");
    const readme = r.git(["hash-object", "-w", "--stdin"], "# fixture\n");
    const sub = r.git(["mktree"], `100644 blob ${alpha}\ta\n100644 blob ${beta}\tb\n`);
    const root = r.git(["mktree"], `100644 blob ${readme}\tREADME.md\n040000 tree ${sub}\tsub\n`);
    const base = r.git(["commit-tree", root, "-m", "base"]);
    checkout(r, base);
    const looseFile = path.join(r.repo, ".git/objects", sub.slice(0, 2), sub.slice(2));
    assert.ok(fs.existsSync(looseFile), "the base subtree must be a loose object");
    const cache = r.cache();
    const admission = await admit(cache, r.repo, base);
    const genuine = r.bytes(["ls-tree", "-r", "-t", "-z", base]);
    assert.equal(admission.listingBytes, genuine.length);

    // Overwrite the subtree in place: either `a` names beta's blob, or `b` is called `c`.
    const entries = variant === "a blob oid swapped for another"
      ? [["a", beta], ["b", beta]] : [["a", alpha], ["c", beta]];
    const body = Buffer.concat(entries.map(([name, oid]) =>
      Buffer.concat([Buffer.from(`100644 ${name}`), Buffer.from([0]), Buffer.from(oid!, "hex")])));
    fs.chmodSync(looseFile, 0o644);
    fs.writeFileSync(looseFile, deflateSync(Buffer.concat([Buffer.from(`tree ${body.length}\0`), body])));

    // The forgery is what Git reads, and the length check cannot tell: only the bytes differ.
    const forged = r.bytes(["ls-tree", "-r", "-t", "-z", base]);
    assert.equal(forged.length, genuine.length);
    assert.ok(!forged.equals(genuine), "the forged listing must differ from the admitted one");
    await assert.rejects(cache.captureEvalArtifact(r.repo, base, admission, []), /eval base listing changed/);
  });
}

// ---------------------------------------------------------------------------------------------
// 14. The preflight ignores replace refs
// ---------------------------------------------------------------------------------------------

test("a replace ref present before the preflight does not change what it admits", async t => {
  const r = newRepo(t);
  const blob = r.git(["hash-object", "-w", "--stdin"], "shared\n");
  const readme = r.git(["hash-object", "-w", "--stdin"], "# fixture\n");
  const real = r.git(["mktree"], `100644 blob ${blob}\ta\n`);
  const larger = r.git(["mktree"], `100644 blob ${blob}\ta\n100644 blob ${blob}\tforged-1\n100644 blob ${blob}\tforged-2\n`);
  const base = r.git(["commit-tree", r.git(["mktree"], `100644 blob ${readme}\tREADME.md\n040000 tree ${real}\tsub\n`), "-m", "base"]);
  checkout(r, base);
  const cache = r.cache();
  const genuine = await admit(cache, r.repo, base);
  assert.equal(genuine.leaves, 2, "the real base has README.md and sub/a");

  // A seeded clone can already carry a replace ref when the preflight runs.
  r.git(["replace", real, larger]);
  assert.equal(r.git(["ls-tree", "-r", base]).split("\n").length, 4, "the replacement must be live for ordinary Git");
  const replaced = await admit(cache, r.repo, base);
  assert.deepEqual(replaced, genuine);

  // The admission is the real base's, so the capture's own re-listing agrees with it.
  fs.writeFileSync(path.join(r.repo, "README.md"), "# changed\n");
  const artifact = await cache.captureEvalArtifact(r.repo, base, replaced, []);
  assert.ok("patch" in artifact);
  assert.equal(artifact.patch.toString().match(/^diff --git /gm)?.length, 1);
});

// ---------------------------------------------------------------------------------------------
// 15. The admission belongs to one base
// ---------------------------------------------------------------------------------------------

test("a capture handed the admission of another base refuses it and stages nothing", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), { path: "a.txt", data: "a\n" }]);
  const other = importCommit(r, [readmeEntry(), { path: "b.txt", data: "b\n" }]);
  checkout(r, base);
  const cache = r.cache();
  const admission = await admit(cache, r.repo, base);
  const otherAdmission = await admit(cache, r.repo, other);
  fs.writeFileSync(path.join(r.repo, "README.md"), "# changed\n");

  r.commands.length = 0;
  // The admission of a different base, and the admission of this listing relabelled with another base's id.
  for (const mismatched of [otherAdmission, { ...admission, base: other }]) {
    await assert.rejects(cache.captureEvalArtifact(r.repo, base, mismatched, []), /eval base admission mismatch/);
  }
  assert.equal(r.commands.length, 0, "the mismatch is decided before any Git command runs, so no index is read or written");

  // The matching admission captures the same candidate, and the command log does record a capture.
  const artifact = await cache.captureEvalArtifact(r.repo, base, admission, []);
  assert.ok("patch" in artifact);
  assert.ok(r.commands.some(args => args.includes("read-tree")));
});

// ---------------------------------------------------------------------------------------------
// 16. The preflight's attribute probe leaves nothing behind
// ---------------------------------------------------------------------------------------------

/** The attribute probe's throwaway conversion repositories in the clone's .git. */
const probeRepositories = (r: Repo) => fs.readdirSync(path.join(r.repo, ".git")).filter(name => name.startsWith("uzi-eval-probe-"));

/**
 * The probe repositories present each time the cache starts check-attr (after the probe built its repository),
 * with that call made to fail when `failWith` is given.
 */
function probeDuringCheckAttr(t: TestContext, r: Repo, cache: GitCache, failWith?: string): string[][] {
  const internals = cache as unknown as { runGitAsRunnerBytes: RunnerBytes };
  const original = internals.runGitAsRunnerBytes.bind(internals);
  const during: string[][] = [];
  t.mock.method(internals, "runGitAsRunnerBytes", async (cwd: string, args: string[], opts?: Parameters<RunnerBytes>[2]) => {
    if (args.includes("check-attr")) {
      during.push(probeRepositories(r));
      if (failWith) throw new Error(failWith);
    }
    return original(cwd, args, opts);
  });
  return during;
}

test("the attribute probe's repository is removed after an admitted preflight", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), { path: "a.txt", data: "a\n" }]);
  checkout(r, base);
  const cache = r.cache();
  const during = probeDuringCheckAttr(t, r, cache);
  await admit(cache, r.repo, base);
  assert.equal(during.length, 1);
  assert.equal(during[0]!.length, 1, "the probe repository must exist while check-attr runs");
  assert.deepEqual(probeRepositories(r), []);
});

test("the attribute probe's repository is removed after a preflight it refused", async t => {
  const r = newRepo(t);
  // One 2 KB value per attribute on every one of 1,150 paths: about 13.9 MB of check-attr output against a bound of about 13.0 MB.
  const attributes = ATTRIBUTES.map(name => `*.dat ${name}=${"v".repeat(2000)}\n`).join("");
  const dat = Array.from({ length: 1150 }, (_, index) => ({ path: `f${String(index).padStart(4, "0")}.dat`, data: "x\n" }));
  const base = importCommit(r, [readmeEntry(), { path: ".gitattributes", data: attributes }, ...dat]);
  fs.writeFileSync(path.join(r.repo, ".gitattributes"), attributes);
  const cache = r.cache();
  const during = probeDuringCheckAttr(t, r, cache);
  const verdict = await cache.evalBaseSupported(r.repo, base);
  assert.ok(!verdict.supported && verdict.kind === "attribute_bytes", JSON.stringify(verdict));
  assert.equal(during.length, 1);
  assert.equal(during[0]!.length, 1, "the probe repository must exist while check-attr runs");
  assert.deepEqual(probeRepositories(r), []);
});

test("the attribute probe's repository is removed after a preflight whose probe threw", async t => {
  const r = newRepo(t);
  const base = importCommit(r, [readmeEntry(), { path: "a.txt", data: "a\n" }]);
  checkout(r, base);
  const cache = r.cache();
  const during = probeDuringCheckAttr(t, r, cache, "induced probe failure");
  await assert.rejects(cache.evalBaseSupported(r.repo, base), /induced probe failure/);
  assert.equal(during.length, 1);
  assert.equal(during[0]!.length, 1, "the probe repository must exist when the probe fails");
  assert.deepEqual(probeRepositories(r), []);
});
