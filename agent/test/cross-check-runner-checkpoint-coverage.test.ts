import assert from "node:assert/strict";
import { it, mock } from "node:test";
import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { GitCache } from "../src/git.js";
import { MessageBatcher } from "../src/batcher.js";
import { CrossCheckRunner } from "../src/cross-check-runner.js";
import type { WorkerClient } from "../src/client.js";
import type { ClaimResponse } from "../src/protocol.js";
import { makeFixture } from "./fixture-repo.js";
import { makeClaim, nullLogger, testGitCacheOptions } from "./helpers.js";

// Issue #4842: a best-effort usage checkpoint whose only delivery evidence is the outbox journal
// must not cost the code check its coverage evidence.
// The fixture's git subprocesses run with every GIT_* variable stripped (a gate run from inside a git
// hook or worktree exports GIT_DIR, GIT_INDEX_FILE and friends) and with no global/system config or hooks.
const isolatedGitEnv = (): NodeJS.ProcessEnv => {
  const env: NodeJS.ProcessEnv = {};
  for (const [k, v] of Object.entries(process.env)) if (!k.startsWith("GIT_")) env[k] = v;
  return { ...env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_CONFIG_NOSYSTEM: "1" };
};
const git = (dir: string, ...args: string[]): string => execFileSync("git",
  ["-c", "core.hooksPath=/dev/null", "-c", "user.name=test", "-c", "user.email=test@example.test", "-C", dir, ...args],
  { encoding: "utf8", env: isolatedGitEnv() }).trim();

it("a journal-only usage checkpoint keeps code coverage and the verdict", async () => {
 const fx = makeFixture({ "source.txt": "base\n" });
 try {
  const base = git(fx.originPath, "rev-parse", "HEAD");
  fs.writeFileSync(path.join(fx.originPath, "source.txt"), "checked\n");
  git(fx.originPath, "add", "source.txt");
  git(fx.originPath, "commit", "-qm", "checked");
  const head = git(fx.originPath, "rev-parse", "HEAD");
  const cache = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
  const bare = await cache.ensureClone(fx.originPath, "");
  await cache.pinCodeSnapshot(bare, "lead", head, base, true, 1);
  const claim: ClaimResponse = makeClaim({
   run_id: randomUUID(), kind: "cross_check", claim_generation: 1,
   repo: { id: "repo", url: "https://example.test/repo", clone_url: fx.originPath },
   secrets: { forge_pat: "", codex: { auth_mode: "api_key", access_token: "fixture-access", capability: "fixture-cap" } },
   cross_check: { stage: "code", lead_run_id: "lead", round: 1, head_commit: head, base_commit: base,
    candidate_digest: "a".repeat(64), deadline_at: new Date(Date.now() + 30000).toISOString(),
    plan_md: "approved plan", milestones: [], required_capabilities: [], required_tools: [], size_class: "s",
    code_context: {}, guidance_snapshot: "", coverage_supported: true },
  });
  let status = "running";
  const verdicts: any[] = [];
  const landed: any[] = [];
  const client = {
   reportState: async (_id: string, body: { status: string }) => { status = body.status; return { applied: true }; },
   getInputs: async () => ({ inputs: [] }),
   postMessages: async (_id: string, msgs: any[]) => { landed.push(...msgs); },
   getRunOwnership: async () => ({ status, claim_generation: 1 }),
   getCodeSnapshotCleanup: async () => ({ protocol: "code_snapshot_cleanup_v1", lead_run_id: "lead",
    lead_status: "running", owned_by_worker: true, row_present: true, lead_claim_generation: 1, head_commit: head,
    outcome: status === "completed" ? "completed" : "failed", child_present: true,
    checker_run_id: claim.run_id, checker_claim_generation: 1, checker_status: status }),
   reportCodeCrossCheckVerdict: async (_id: string, _gen: number, body: unknown) => { verdicts.push(body); },
  } as unknown as WorkerClient;
  // Seqs: 1 start marker, 2 activity row, 3 init, 4 checkpoint, 5 result.
  const spy = mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>([4]), overflow: false }));
  try {
   await new CrossCheckRunner(client, cache, nullLogger(), { homeRoot: fx.dataDir, pollMs: 1, batchMs: 5,
    model: { run: async (_c, checkout, _home, _signal, usage, cleanup, activity) => {
     activity?.modelStarted();
     activity?.begin("recorded", "read", path.join(checkout, "source.txt"));
     activity?.settle("recorded", { outcome: "ok", lines: [1, 1] });
     await usage({ event: "init", text: "init" });
     const until = Date.now() + 3000;
     while (!landed.some((m) => m.payload.event === "init") && Date.now() < until) await new Promise((r) => setTimeout(r, 2));
     await usage({ event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: { m: { inputTokens: 10, outputTokens: 3 } } });
     while (!landed.some((m) => m.payload.event === "codex_usage_checkpoint") && Date.now() < until) await new Promise((r) => setTimeout(r, 2));
     await usage({ event: "result", is_error: false });
     cleanup?.();
     return JSON.stringify({ findings: [], coverage: [{ path: "source.txt", status: "examined", reason: "read committed source" }] });
    } },
   }).execute(claim);
  } finally { spy.mock.restore(); }
  assert.ok(landed.some((m) => m.payload.event === "codex_usage_checkpoint"));
  assert.equal(verdicts.length, 1);
  assert.equal(verdicts[0].outcome, "completed");
  assert.deepEqual(verdicts[0].coverage?.entries.map((e: any) => [e.path, e.recorded_read]), [["source.txt", true]]);
 } finally { fx.cleanup(); }
});
