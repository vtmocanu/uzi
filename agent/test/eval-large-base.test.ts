import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { GitCache, gitEnv } from "../src/git.js";
import { makeFixture } from "./fixture-repo.js";
import { nullLogger } from "./helpers.js";

// Issue #5090: an eval trial on a repository with more than 8,192 files was refused before the
// model ran (the preflight bounded the base like a small repository), and could never capture an
// artifact (the staging bounded the base's paths the same way). A base of this size is ordinary.
// This file imports only what existed before the fix, so it also loads, and fails, on the old code.
const DIRECTORIES = 41;
const SUBDIRECTORIES = 2;
const FILES = 100;
const LEAVES = DIRECTORIES * SUBDIRECTORIES * FILES + 1;

test("eval trial on a base with more than 8,192 files", async t => {
  const fixture = makeFixture();
  t.after(() => fixture.cleanup());
  const repo = fixture.originPath;
  const git = (args: string[], input?: string) => execFileSync("git", ["-C", repo, ...args],
    { env: gitEnv(), input }).toString().trim();
  const shared = git(["hash-object", "-w", "--stdin"], "shared\n");
  const readme = git(["rev-parse", "HEAD:README.md"]);
  // Nested directories give the listing `040000 tree` records between the leaves.
  const files = Array.from({ length: FILES }, (_, i) => `100644 blob ${shared}\tfile-${String(i).padStart(3, "0")}\n`).join("");
  const sub = git(["mktree"], files);
  const top = git(["mktree"], Array.from({ length: SUBDIRECTORIES }, (_, i) => `040000 tree ${sub}\tsub-${i}\n`).join(""));
  const root = git(["mktree"], `100644 blob ${readme}\tREADME.md\n` +
    Array.from({ length: DIRECTORIES }, (_, i) => `040000 tree ${top}\tdir-${String(i).padStart(2, "0")}\n`).join(""));
  const base = git(["commit-tree", root, "-m", "Large base"]);
  git(["update-ref", "HEAD", base]);
  git(["reset", "--hard", "-q", "HEAD"]);
  assert.equal(git(["ls-tree", "-r", base]).split("\n").length, LEAVES);
  assert.ok(LEAVES > 8192);
  const cache = new GitCache(fixture.dataDir, nullLogger());

  await t.test("preflight admits", async st => {
    const verdict: unknown = await cache.evalBaseSupported(repo, base);
    st.diagnostic(`verdict: ${JSON.stringify(verdict)}`);
    assert.ok(verdict === true || (typeof verdict === "object" && verdict !== null &&
      (verdict as { supported?: unknown }).supported === true), `base refused: ${JSON.stringify(verdict)}`);
    if (typeof verdict === "object" && verdict !== null) {
      const admission = (verdict as { admission?: Record<string, unknown> }).admission;
      assert.equal(admission?.base, base);
      assert.equal(admission?.leaves, LEAVES);
      assert.ok(typeof admission?.listingBytes === "number" && admission.listingBytes > 0);
      // Every path counts its blob, so the blob the leaves share is counted once per path.
      assert.equal(admission?.blobBytes, (LEAVES - 1) * "shared\n".length + "# fixture\n".length);
      assert.match(String(admission?.listingDigest), /^[0-9a-f]{64}$/);
    }
  });

  await t.test("capture stages a one-file change", async () => {
    const changed = path.join(repo, "dir-07", "sub-1", "file-042");
    fs.writeFileSync(changed, "changed\n");
    const verdict: unknown = await cache.evalBaseSupported(repo, base);
    const admission = (verdict as { admission?: unknown } | undefined)?.admission ?? [];
    const artifact = await cache.captureEvalArtifact(repo, base, admission as never, []);
    assert.ok("patch" in artifact);
    const patch = artifact.patch.toString();
    assert.match(patch, /diff --git a\/dir-07\/sub-1\/file-042 b\/dir-07\/sub-1\/file-042/);
    assert.match(patch, /\+changed/);
    assert.equal(patch.match(/^diff --git /gm)?.length, 1);
  });
});
