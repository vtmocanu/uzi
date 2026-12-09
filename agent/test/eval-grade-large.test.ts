import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import * as fs from "node:fs/promises";
import path from "node:path";
import test from "node:test";
import { reconstructEvalGradeTree } from "../src/eval-grade-tree.js";
import { GitCache, gitEnv } from "../src/git.js";
import { makeFixture } from "./fixture-repo.js";
import { nullLogger } from "./helpers.js";

// Issue #5090: grading rebuilt a trial's tree under the limits of a small repository, so a trial on
// a base with more than 8,192 files was graded `reviewer_unavailable` after its model had run. A base
// of this size is ordinary, and the graded tree is base + patch. This file imports only what existed
// before the fix, so it also loads, and fails, on the old code.
const DIRECTORIES = 41;
const SUBDIRECTORIES = 2;
const FILES = 100;
const LEAVES = DIRECTORIES * SUBDIRECTORIES * FILES + 1;

test("grading exports a base of more than 8,192 files with a one-file patch", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[], input?: string) => execFileSync("git", ["-C", repo, ...args],
    { env: gitEnv(), input, maxBuffer: 64 * 1024 * 1024 }).toString().trim();
  const shared = git(["hash-object", "-w", "--stdin"], "shared\n");
  const changed = git(["hash-object", "-w", "--stdin"], "changed\n");
  const readme = git(["rev-parse", "HEAD:README.md"]);
  // Nested directories give the listing `040000 tree` records between the leaves.
  const leaves = (replaced?: number) => Array.from({ length: FILES }, (_, i) =>
    `100644 blob ${i === replaced ? changed : shared}\tfile-${String(i).padStart(3, "0")}\n`).join("");
  const sub = git(["mktree"], leaves());
  const subChanged = git(["mktree"], leaves(42));
  const topOf = (second: string) => git(["mktree"], `040000 tree ${sub}\tsub-0\n040000 tree ${second}\tsub-1\n`);
  const top = topOf(sub);
  // dir-07 is the only directory whose second subdirectory differs.
  const rootOf = (seventh: string) => git(["mktree"], `100644 blob ${readme}\tREADME.md\n` +
    Array.from({ length: DIRECTORIES }, (_, i) => `040000 tree ${i === 7 ? seventh : top}\tdir-${String(i).padStart(2, "0")}\n`).join(""));
  const baseTree = rootOf(top);
  const gradedTree = rootOf(topOf(subChanged));
  const baseSha = git(["commit-tree", baseTree, "-m", "Large base"]);
  git(["update-ref", "HEAD", baseSha]);
  assert.equal(git(["ls-tree", "-r", baseTree]).split("\n").length, LEAVES);
  assert.ok(LEAVES > 8192);
  const patch = Buffer.from(execFileSync("git", ["-C", repo, "diff", "--no-ext-diff", "--no-textconv", "--binary", "--full-index",
    baseTree, gradedTree], { env: gitEnv(), maxBuffer: 64 * 1024 * 1024 }));
  assert.equal(patch.toString().match(/^diff --git /gm)?.length, 1);
  const directory = await fs.mkdtemp(path.join(fixture.dataDir, "grade-"));
  const cache = new GitCache(fixture.dataDir, nullLogger());

  const started = Date.now();
  const checkout = await reconstructEvalGradeTree(cache, { repoUrl: repo, baseSha, treeSha: gradedTree, patch },
    directory, Date.now() + 120_000, new AbortController().signal);
  t.diagnostic(`reconstructed and exported ${LEAVES} files in ${Date.now() - started} ms`);

  assert.equal(await fs.readFile(path.join(checkout, "dir-07", "sub-1", "file-042"), "utf8"), "changed\n");
  assert.equal(await fs.readFile(path.join(checkout, "dir-07", "sub-1", "file-043"), "utf8"), "shared\n");
  assert.equal(await fs.readFile(path.join(checkout, "dir-00", "sub-0", "file-000"), "utf8"), "shared\n");
  assert.equal(await fs.readFile(path.join(checkout, "README.md"), "utf8"), "# fixture\n");
  const files = (await fs.readdir(checkout, { recursive: true, withFileTypes: true })).filter(entry => entry.isFile());
  assert.equal(files.length, LEAVES);
});
