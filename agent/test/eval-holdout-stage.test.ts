import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readdirSync } from "node:fs";
import { chmod, mkdir, mkdtemp, readFile, readdir, realpath, rename, rm, stat, symlink, writeFile } from "node:fs/promises";
import path from "node:path";
import { test, type TestContext } from "node:test";
import { fileURLToPath } from "node:url";
import { deflateSync, inflateSync } from "node:zlib";

import { createHoldoutStager } from "../src/eval-holdout-stage.js";

const scratch = fileURLToPath(new URL("../../.uzi/scratch/", import.meta.url));
const baseError = { message: "holdout_stage_invalid_base" };
const overlayError = { message: "holdout_stage_invalid_overlay" };
const precondition = { message: "holdout_stage_precondition" };
const budgetError = { message: "holdout_stage_budget" };

async function fixture(t: TestContext, format = "sha1") {
  // The repository's test runner also runs outside a worker checkout.
  await mkdir(scratch, { recursive: true });
  const root = await mkdtemp(path.join(await realpath(scratch), "holdout-stage-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const repo = path.join(root, "repo");
  const stagePath = path.join(root, "stage");
  await mkdir(repo);
  await mkdir(stagePath);
  const git = (args: string[], input?: string | Buffer) => execFileSync("/usr/bin/git", args, {
    cwd: repo, encoding: "utf8", input,
    env: {
      PATH: "/usr/bin:/bin",
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_NOSYSTEM: "1",
      GIT_AUTHOR_NAME: "Test",
      GIT_AUTHOR_EMAIL: "test@example.org",
      GIT_COMMITTER_NAME: "Test",
      GIT_COMMITTER_EMAIL: "test@example.org",
    },
  }).trim();
  git(["init", "-q", `--object-format=${format}`]);
  const write = (name: string, contents: string | Buffer) => writeFile(path.join(repo, name), contents);
  const commit = () => {
    const paths = readdirSync(repo).filter(name => name !== ".git");
    git(["add", "--", ...paths]);
    git(["commit", "-qm", "synthetic", "--", ...paths]);
    return git(["rev-parse", "HEAD"]);
  };
  const gitDir = path.join(repo, ".git");
  const stager = (limits?: NonNullable<Parameters<typeof createHoldoutStager>[1]>["limits"]) =>
    createHoldoutStager(gitDir, { stagePath, limits });
  const rawCommit = (tree: Buffer) => {
    const oid = git(["hash-object", "-t", "tree", "-w", "--literally", "--stdin"], tree);
    return git(["hash-object", "-t", "commit", "-w", "--literally", "--stdin"],
      `tree ${oid}\nauthor Test <test@example.org> 1 +0000\ncommitter Test <test@example.org> 1 +0000\n\nraw\n`);
  };
  const objects = path.join(gitDir, "objects");
  const loosePath = (oid: string) => path.join(objects, oid.slice(0, 2), oid.slice(2));
  return { root, repo, stagePath, gitDir, git, write, commit, stager, rawCommit, objects, loosePath };
}

test("stages the exact pinned objects and overlays files without exporting history", async t => {
  const f = await fixture(t);
  const binary = Buffer.from([0, 255, 128, 10]);
  await f.write(".gitattributes", "keep.bin export-ignore\n");
  await f.write("keep.bin", binary);
  await f.write("empty", "");
  await mkdir(path.join(f.repo, "tests"));
  await f.write("tests/check", "old test\n");
  await chmod(path.join(f.repo, "tests/check"), 0o755);
  await f.write("keep.txt", "pinned\r\n");
  const pinned = f.commit();

  await f.write("keep.txt", "different HEAD");
  const later = f.commit();
  f.git(["replace", pinned, later]);
  await f.write("keep.txt", "dirty checkout");
  await f.write("untracked", "untracked");
  assert.equal(await f.stager()({ commit: pinned, files: [
    { path: "tests/check", content: "owner test\n" },
    { path: "tests/new/case.txt", content: "new test\n" },
  ] }), f.stagePath);
  assert.deepEqual((await readdir(f.stagePath)).sort(), [".gitattributes", "empty", "keep.bin", "keep.txt", "tests"]);
  assert.equal(await readFile(path.join(f.stagePath, "keep.txt"), "utf8"), "pinned\r\n");
  assert.deepEqual(await readFile(path.join(f.stagePath, "keep.bin")), binary);
  assert.equal((await stat(path.join(f.stagePath, "empty"))).size, 0);
  assert.equal(await readFile(path.join(f.stagePath, "tests/check"), "utf8"), "owner test\n");
  assert.equal((await stat(path.join(f.stagePath, "tests/check"))).mode & 0o777, 0o755);
  assert.equal(await readFile(path.join(f.stagePath, "tests/new/case.txt"), "utf8"), "new test\n");
  assert.equal(await readFile(path.join(f.repo, "keep.txt"), "utf8"), "dirty checkout");
});

test("stages the exact trial tree with safe overlays and candidate changes in sibling paths", async t => {
  const f = await fixture(t);
  await mkdir(path.join(f.repo, "checks"));
  await f.write("checks/assertion", "base assertion");
  await f.write("checks/implementation", "base implementation");
  await f.write("deleted", "base only");
  const commit = f.commit();

  await f.write("checks/implementation", "candidate implementation");
  await f.write("added", Buffer.from([0x61, 0x00, 0xff]));
  f.git(["rm", "-q", "--", "deleted"]);
  f.commit();
  f.git(["commit", "-qm", "remove base-only file"]);
  const treeSha = f.git(["rev-parse", "HEAD^{tree}"]);
  await f.write("checks/implementation", "dirty checkout");

  await f.stager()({ commit, treeSha, files: [
    { path: "checks/assertion", content: "private assertion" },
    { path: "checks/new/case", content: "new assertion" },
  ] });
  assert.equal(await readFile(path.join(f.stagePath, "checks/implementation"), "utf8"), "candidate implementation");
  assert.equal(await readFile(path.join(f.stagePath, "checks/assertion"), "utf8"), "private assertion");
  assert.equal(await readFile(path.join(f.stagePath, "checks/new/case"), "utf8"), "new assertion");
  assert.deepEqual(await readFile(path.join(f.stagePath, "added")), Buffer.from([0x61, 0x00, 0xff]));
  assert.deepEqual((await readdir(f.stagePath)).sort(), ["added", "checks"]);
});

test("verifies the pinned base tree before overlaying a reconstructed trial tree", async t => {
  const f = await fixture(t);
  await f.write("check", "base check");
  await f.write("implementation", "base implementation");
  const commit = f.commit();
  const baseTree = f.git(["rev-parse", "HEAD^{tree}"]);
  await f.write("implementation", "trial implementation");
  f.commit();
  const treeSha = f.git(["rev-parse", "HEAD^{tree}"]);
  assert.notEqual(treeSha, baseTree);

  const baseObject = f.loosePath(baseTree);
  const original = await readFile(baseObject);
  await chmod(baseObject, 0o644);
  // A well-formed tree with the same overlay target but a different identity.
  await writeFile(baseObject, await readFile(f.loosePath(treeSha)));
  const input = { commit, treeSha, files: [{ path: "check", content: "private check" }] };
  const stage = f.stager();
  await assert.rejects(stage(input), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);

  await writeFile(baseObject, original);
  assert.equal(await stage(input), f.stagePath);
  await assert.rejects(stage({ ...input, files: [{ path: "check", content: "replacement" }] }), precondition);
  assert.equal(await readFile(path.join(f.stagePath, "check"), "utf8"), "private check");
  assert.equal(await readFile(path.join(f.stagePath, "implementation"), "utf8"), "trial implementation");
});

test("rejects overwriting trial edits, removals, additions, mode changes and altered directory topology", async t => {
  const f = await fixture(t);
  await mkdir(path.join(f.repo, "checks"));
  await mkdir(path.join(f.repo, "removed-dir"));
  await f.write("checks/changed", "base file");
  await f.write("checks/removed", "base file");
  await f.write("checks/mode", "base file");
  await f.write("checks/linked", "base file");
  await f.write("removed-dir/file", "base file");
  const commit = f.commit();
  await f.write("checks/changed", "edited");
  f.git(["rm", "-qr", "--", "checks/removed", "removed-dir"]);
  await chmod(path.join(f.repo, "checks/mode"), 0o755);
  await rm(path.join(f.repo, "checks/linked"));
  await symlink("changed", path.join(f.repo, "checks/linked"));
  await f.write("checks/added", "candidate file");
  await mkdir(path.join(f.repo, "new-dir"));
  await f.write("new-dir/file", "candidate file");
  f.commit();
  f.git(["commit", "-qm", "remove base-only directory"]);
  const treeSha = f.git(["rev-parse", "HEAD^{tree}"]);

  for (const name of [
    "checks/changed", "checks/removed", "checks/mode", "checks/linked", "checks/linked/child",
    "checks/added", "checks/added/child", "removed-dir/new", "new-dir/new",
  ]) {
    await assert.rejects(f.stager()({ commit, treeSha, files: [{ path: name, content: "private" }] }),
      { message: "overlay_conflict" }, name);
    assert.deepEqual(await readdir(f.stagePath), []);
  }

  await assert.rejects(f.stager()({ commit, treeSha, files: [] }), baseError);
  await assert.rejects(f.stager()({ commit, treeSha: "a".repeat(40), files: [] }), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);
});

test("requires a real commit object and an empty trusted mount", async t => {
  const f = await fixture(t);
  await f.write("base", "content");
  const commit = f.commit();
  const input = { commit, files: [] };
  for (const invalid of ["HEAD", commit.slice(0, 12), commit + "\n"]) {
    await assert.rejects(f.stager()({ ...input, commit: invalid }), precondition);
  }
  for (const invalid of ["a".repeat(40), f.git(["rev-parse", "HEAD^{tree}"]), f.git(["rev-parse", "HEAD:base"])]) {
    await assert.rejects(f.stager()({ ...input, commit: invalid }), baseError);
  }
  const alias = path.join(f.root, "alias");
  await symlink(f.stagePath, alias);
  await assert.rejects(createHoldoutStager(f.gitDir, { stagePath: alias })(input), precondition);
  await assert.rejects(createHoldoutStager(alias, { stagePath: f.stagePath })(input), precondition);
  const gitAlias = path.join(f.root, "git-alias");
  await symlink(f.gitDir, gitAlias);
  await assert.rejects(createHoldoutStager(gitAlias, { stagePath: f.stagePath })(input), precondition);
  await assert.rejects(createHoldoutStager(f.gitDir, { stagePath: `${f.stagePath}/.` })(input), precondition);
  await assert.rejects(createHoldoutStager(f.repo, { stagePath: f.repo })(input), precondition);
  const insideGit = path.join(f.gitDir, "stage");
  await mkdir(insideGit);
  await assert.rejects(createHoldoutStager(f.gitDir, { stagePath: insideGit })(input), precondition);
  await assert.rejects(createHoldoutStager(f.gitDir, { stagePath: f.repo })(input), precondition);
  assert.deepEqual(await readdir(insideGit), []);
  assert.deepEqual(await readdir(f.stagePath), []);
  await assert.rejects(createHoldoutStager(f.gitDir, { stagePath: path.join(f.root, "absent") })(input), precondition);
  await assert.rejects(f.stager({ entries: 0 })(input), precondition);
  await assert.rejects(f.stager({ stageBytes: 256 * 1024 * 1024 + 1 })(input), precondition);

  await symlink(path.join(f.repo, "base"), path.join(f.stagePath, "base"));
  await assert.rejects(f.stager()(input), precondition);
  assert.equal(await readFile(path.join(f.repo, "base"), "utf8"), "content");
  assert.deepEqual(await readdir(f.stagePath), ["base"]);
});

test("rejects overlay collisions and malformed overlay inputs before publishing", async t => {
  const f = await fixture(t);
  await mkdir(path.join(f.repo, "dir"));
  await f.write("dir/file", "existing");
  const commit = f.commit();
  for (const names of [
    ["dir"], ["dir/file/child"], ["fresh", "fresh/child"], ["fresh/child", "fresh"],
    ["fresh", "fresh"], ["/absolute"], ["fresh/../escape"], ["fresh//child"],
    [".git/objects"], ["fresh\\child"], ["fresh\u0000child"], ["a".repeat(241)],
  ]) {
    await assert.rejects(f.stager()({ commit, files: names.map(name => ({ path: name, content: "private" })) }), overlayError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
  for (const files of [
    Array.from({ length: 65 }, (_, i) => ({ path: `test-${i}`, content: "" })),
    [{ path: "test", content: "a".repeat(256 * 1024 + 1) }],
    Array.from({ length: 8 }, (_, i) => ({ path: `test-${i}`, content: "a".repeat(256 * 1024) })),
  ]) {
    await assert.rejects(f.stager()({ commit, files }), overlayError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
});

test("rejects symlinks, gitlinks, noncanonical modes, and malformed raw tree paths", async t => {
  const f = await fixture(t);
  await f.write("file", "original");
  const original = f.commit();
  await symlink("file", path.join(f.repo, "link"));
  const linked = f.commit();
  await assert.rejects(f.stager()({ commit: linked, files: [{ path: "link/child", content: "private" }] }), baseError);
  await assert.rejects(f.stager()({ commit: linked, files: [] }), baseError);

  const blob = Buffer.from(f.git(["rev-parse", "HEAD:file"]), "hex");
  const record = (mode: string, name: string, oid = blob) => Buffer.concat([Buffer.from(`${mode} ${name}\0`), oid]);
  for (const tree of [
    record("160000", "module", Buffer.from(original, "hex")),
    record("100664", "odd-mode"),
    record("100644", ".GiT"),
    record("100644", "up/child"),
    Buffer.concat([Buffer.from("100644 "), Buffer.from([255, 0]), blob]),
    Buffer.concat([record("100644", "duplicate"), record("100644", "duplicate")]),
    record("100644", "missing", Buffer.alloc(20, 45)),
    record("100644", "wrong-type", Buffer.from(original, "hex")),
  ]) {
    await assert.rejects(f.stager()({ commit: f.rawCommit(tree), files: [] }), baseError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
});

test("bounds read bytes, base and overlay entries, and staged bytes and cleans partial output", async t => {
  const f = await fixture(t);
  await f.write("a-small", "ok");
  await f.write("b-big", "b".repeat(16 * 1024));
  const commit = f.commit();
  const input = { commit, files: [] };
  // The small first blob fits and is written before the second is refused.
  await assert.rejects(f.stager({ readBytes: 1_024 })(input), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  await assert.rejects(f.stager({ stageBytes: 128 })(input), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  await assert.rejects(f.stager({ entries: 1 })(input), budgetError);
  await assert.rejects(f.stager({ entries: 3 })({
    commit, files: [{ path: "new-dir/file", content: "" }],
  }), budgetError);
  await assert.rejects(f.stager({ stageBytes: 1 })({
    commit, files: [{ path: "b-big", content: "private" }],
  }), budgetError);
  // Overwriting a large base file still charges its read, but only the
  // replacement contributes to the final file bytes.
  const replacement = { commit, files: [{ path: "b-big", content: "x" }] };
  await assert.rejects(f.stager({ readBytes: 1_024 })(replacement), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  // Advance one millisecond per clock read so the first deadline check expires.
  let now = 0;
  const clock = t.mock.method(performance, "now", () => now++);
  try {
    await assert.rejects(f.stager({ timeoutMs: 1 })(input), budgetError);
  } finally {
    clock.mock.restore();
  }
  assert.deepEqual(await readdir(f.stagePath), []);
  await f.stager({ stageBytes: 3 })(replacement);
  assert.equal(await readFile(path.join(f.stagePath, "b-big"), "utf8"), "x");
});

test("charges each staged path when a trial tree shares subtrees and blobs", async t => {
  const f = await fixture(t);
  await f.write("base", "pinned");
  const commit = f.commit();
  const body = "b".repeat(16 * 1024);
  for (const dir of ["first", "second"]) {
    await mkdir(path.join(f.repo, dir));
    await f.write(`${dir}/file`, body);
  }
  f.commit();
  const treeSha = f.git(["rev-parse", "HEAD^{tree}"]);
  assert.equal(f.git(["rev-parse", "HEAD:first"]), f.git(["rev-parse", "HEAD:second"]));
  assert.equal(f.git(["rev-parse", "HEAD:first/file"]), f.git(["rev-parse", "HEAD:second/file"]));
  const input = { commit, treeSha, files: [] };
  const stagedBytes = Buffer.byteLength("pinned") + 2 * Buffer.byteLength(body);

  for (const limits of [{ entries: 4 }, { readBytes: 24 * 1024 }, { stageBytes: stagedBytes - 1 }]) {
    await assert.rejects(f.stager(limits)(input), budgetError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }

  await f.stager({ entries: 5, stageBytes: stagedBytes })(input);
  assert.deepEqual((await readdir(f.stagePath)).sort(), ["base", "first", "second"]);
  for (const dir of ["first", "second"]) {
    const staged = await readFile(path.join(f.stagePath, dir, "file"), "utf8");
    assert.ok(staged === body, `${dir}/file content differs`);
  }
});

test("bounds aggregate compressed reads independently of inflated object bytes", async t => {
  const f = await fixture(t);
  await f.write("base", "fixture data");
  const commit = f.commit();
  let inflatedBytes = 0;
  let compressedBytes = 0;
  for (const oid of [commit, f.git(["rev-parse", "HEAD^{tree}"]), f.git(["rev-parse", "HEAD:base"])]) {
    const loose = f.loosePath(oid);
    const raw = inflateSync(await readFile(loose));
    // Keep the object and its ID intact, but make zlib framing increase its size.
    const stored = deflateSync(raw, { level: 0 });
    await chmod(loose, 0o644);
    await writeFile(loose, stored);
    inflatedBytes += raw.length;
    compressedBytes += stored.length;
  }
  assert.ok(compressedBytes > inflatedBytes);
  const input = { commit, files: [] };
  await assert.rejects(f.stager({ readBytes: inflatedBytes })(input), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  await f.stager({ readBytes: compressedBytes + 1 })(input);
  assert.equal(await readFile(path.join(f.stagePath, "base"), "utf8"), "fixture data");
});

test("keeps an empty base directory and refuses to replace it with a file", async t => {
  const f = await fixture(t);
  const emptyTree = f.git(["hash-object", "-t", "tree", "-w", "--stdin"], "");
  const tree = Buffer.concat([Buffer.from("40000 empty-dir\0"), Buffer.from(emptyTree, "hex")]);
  const commit = f.rawCommit(tree);
  await assert.rejects(f.stager()({ commit, files: [{ path: "empty-dir", content: "" }] }), overlayError);
  await f.stager()({ commit, files: [] });
  assert.deepEqual(await readdir(path.join(f.stagePath, "empty-dir")), []);
});

test("checks the original blob's identity even when an overlay replaces it", async t => {
  const f = await fixture(t);
  await f.write("base", "original");
  const commit = f.commit();
  const original = f.git(["rev-parse", "HEAD:base"]);
  const different = f.git(["hash-object", "-w", "--stdin"], "modified");
  await chmod(f.loosePath(original), 0o644);
  await writeFile(f.loosePath(original), await readFile(f.loosePath(different)));
  await assert.rejects(f.stager()({ commit, files: [{ path: "base", content: "owner" }] }), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);
});

test("stages a SHA-256 commit from loose objects and excludes overlapping invocations", async t => {
  const f = await fixture(t, "sha256");
  await f.write("packed", "data");
  const commit = f.commit();
  const staging = f.stager()({ commit, files: [] });
  await assert.rejects(f.stager()({ commit, files: [] }), precondition);
  await staging;
  assert.equal(await readFile(path.join(f.stagePath, "packed"), "utf8"), "data");
});

test("requires complete commit headers and accepts multiline extension headers", async t => {
  const f = await fixture(t);
  await f.write("base", "pinned");
  f.commit();
  const tree = `tree ${f.git(["rev-parse", "HEAD^{tree}"])}\n`;
  const author = "author Test <test@example.org> 1 +0000\n";
  const committer = "committer Test <test@example.org> 2 -0500\n";
  const raw = (body: string) => f.git(["hash-object", "-t", "commit", "-w", "--literally", "--stdin"], body);
  for (const body of [
    tree,
    tree + author + "\n",
    tree + author + committer,
    tree + "parent abc\n" + author + committer + "\n",
    tree + "author Test test@example.org 1 +0000\n" + committer + "\n",
    tree + author + "committer Test <test@example.org> x +0000\n\n",
    tree + author.replace(" 1 +0000", " 18446744073709551615 +0000") + committer + "\n",
    tree + author + "committer Test <test@example.org> 2 +00\n\n",
    tree + author + committer + " orphan continuation\n\n",
    tree + author + committer + author + "\n",
  ]) {
    await assert.rejects(f.stager()({ commit: raw(body), files: [] }), baseError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
  const commit = raw(tree + `parent ${"1".repeat(40)}\n` + author + committer +
    "gpgsig -----BEGIN PGP SIGNATURE-----\n signature\n -----END PGP SIGNATURE-----\n\nmessage\n");
  await f.stager()({ commit, files: [] });
  assert.equal(await readFile(path.join(f.stagePath, "base"), "utf8"), "pinned");
});

test("refuses a packed-only base even when Git can resolve it", async t => {
  const f = await fixture(t);
  await f.write("base", "packed content");
  const commit = f.commit();
  f.git(["gc", "--prune=now"]);
  await assert.rejects(stat(f.loosePath(commit)), { code: "ENOENT" });
  assert.equal(f.git(["cat-file", "-t", commit]), "commit");
  await assert.rejects(f.stager()({ commit, files: [] }), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);
});

test("refuses alternate storage and symlinks in loose-object paths", async t => {
  const f = await fixture(t);
  await f.write("base", "external content");
  const commit = f.commit();
  const oid = f.git(["rev-parse", "HEAD:base"]);
  const destination = f.loosePath(oid);
  const alternate = path.join(f.root, "alternate-objects");
  const bucket = oid.slice(0, 2);
  await mkdir(path.join(alternate, bucket), { recursive: true });
  const outside = path.join(alternate, bucket, oid.slice(2));
  await writeFile(outside, await readFile(destination));
  await rm(destination);
  await writeFile(path.join(f.objects, "info", "alternates"), alternate + "\n");
  assert.equal(f.git(["cat-file", "-p", oid]), "external content");
  const input = { commit, files: [] };
  await assert.rejects(f.stager()(input), baseError);
  await symlink(outside, destination);
  await assert.rejects(f.stager()(input), baseError);
  await rm(destination);
  const localBucket = path.dirname(destination);
  // Preserve any other objects that happen to share this fanout directory.
  const movedBucket = path.join(f.root, "moved-bucket");
  await rename(localBucket, movedBucket);
  await writeFile(path.join(movedBucket, oid.slice(2)), await readFile(outside));
  await symlink(movedBucket, localBucket);
  await assert.rejects(f.stager()(input), baseError);
  await rm(localBucket);
  await rename(movedBucket, localBucket);
  const movedObjects = path.join(f.root, "moved-objects");
  await rename(f.objects, movedObjects);
  await symlink(movedObjects, f.objects);
  await assert.rejects(f.stager()(input), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);
});

test("validates the loose header and zlib framing and bounds compressed files", async t => {
  const f = await fixture(t);
  await f.write("base", "abc");
  const commit = f.commit();
  const blob = f.loosePath(f.git(["rev-parse", "HEAD:base"]));
  const valid = await readFile(blob);
  const input = { commit, files: [] };
  await chmod(blob, 0o644);
  for (const raw of ["blob 03\0abc", "blob 4\0abc", "tree 3\0abc"]) {
    // Match the filename to the actual digest so header validation is tested
    // independently of the OID check.
    const oid = createHash("sha1").update(raw).digest("hex");
    const loose = f.loosePath(oid);
    await mkdir(path.dirname(loose), { recursive: true });
    await writeFile(loose, deflateSync(raw));
    const tree = Buffer.concat([Buffer.from("100644 base\0"), Buffer.from(oid, "hex")]);
    await assert.rejects(f.stager()({ commit: f.rawCommit(tree), files: [] }), baseError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
  for (const bad of [valid.subarray(0, -1), Buffer.concat([valid, Buffer.from("trailing bytes")])]) {
    await writeFile(blob, bad);
    await assert.rejects(f.stager()(input), baseError);
    assert.deepEqual(await readdir(f.stagePath), []);
  }
  await writeFile(blob, Buffer.concat([valid, Buffer.alloc(1024)]));
  await assert.rejects(f.stager({ readBytes: 512 })(input), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  await rm(blob);
  await mkdir(blob);
  await assert.rejects(f.stager()(input), baseError);
  await rm(blob, { recursive: true });
  await writeFile(blob, valid);
  await f.stager()(input);
  assert.equal(await readFile(path.join(f.stagePath, "base"), "utf8"), "abc");
});
