import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readdirSync } from "node:fs";
import { chmod, mkdir, mkdtemp, readFile, readdir, realpath, rm, stat, symlink, writeFile } from "node:fs/promises";
import path from "node:path";
import { test, type TestContext } from "node:test";
import { fileURLToPath } from "node:url";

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
  return { root, repo, stagePath, gitDir, git, write, commit, stager, rawCommit };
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
  await assert.rejects(createHoldoutStager(f.repo, { stagePath: f.repo })(input), precondition);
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
  await assert.rejects(f.stager({ timeoutMs: 1 })(input), budgetError);
  assert.deepEqual(await readdir(f.stagePath), []);
  await f.stager({ stageBytes: 3 })(replacement);
  assert.equal(await readFile(path.join(f.stagePath, "b-big"), "utf8"), "x");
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
  const loosePath = (oid: string) => path.join(f.gitDir, "objects", oid.slice(0, 2), oid.slice(2));
  await chmod(loosePath(original), 0o644);
  await writeFile(loosePath(original), await readFile(loosePath(different)));
  await assert.rejects(f.stager()({ commit, files: [{ path: "base", content: "owner" }] }), baseError);
  assert.deepEqual(await readdir(f.stagePath), []);
});

test("stages a SHA-256 commit from a packed object database and excludes overlapping invocations", async t => {
  const f = await fixture(t, "sha256");
  await f.write("packed", "data");
  const commit = f.commit();
  f.git(["gc", "--prune=now"]);
  const staging = f.stager()({ commit, files: [] });
  await assert.rejects(f.stager()({ commit, files: [] }), precondition);
  await staging;
  assert.equal(await readFile(path.join(f.stagePath, "packed"), "utf8"), "data");
});
