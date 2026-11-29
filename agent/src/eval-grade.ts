import * as fs from "node:fs/promises";
import path from "node:path";
import type { WorkerClient } from "./client.js";
import type { ClaudeCrossCheck } from "./claude-cross-check.js";
import type { CodexCrossCheck } from "./codex/cross-check.js";
import type { GitCache } from "./git.js";
import type { Logger } from "./log.js";
import { EVAL_GRADE_RESULT_LIMIT, InvalidEvalGradeResult, type EvalGradeClaim } from "./eval-grade-contract.js";
import { EvalGradeArtifactMismatch, reconstructEvalGradeTree } from "./eval-grade-tree.js";
import { RunResidueBlockedError, assertResidueQuarantineOpen, latchResidueQuarantine } from "./residue-quarantine.js";
import { rmHomeTree } from "./rmtree.js";
import { uidSplitActive } from "./runner-uid.js";

const MAX_GRADE_MS = 10 * 60_000;

function unknown(reason: "artifact_mismatch" | "reviewer_unavailable"): string {
  return JSON.stringify({ rubric_version: 1, verdict: "unknown", reason });
}

/** Execute one grade and post one generation-fenced result. Dispatch and terminal state belong to the caller. */
export async function runEvalGrade(claim: EvalGradeClaim, options: {
  client: Pick<WorkerClient, "fetchEvalGradeInput" | "postEvalGradeResult">;
  git: GitCache;
  claude: Pick<ClaudeCrossCheck, "runGrade">;
  codex: Pick<CodexCrossCheck, "runGrade">;
  log: Logger;
  homeRoot: string;
  deadline: number;
  signal: AbortSignal;
  postUsage: (payload: Record<string, unknown>) => Promise<void>;
}): Promise<void> {
  const generation = claim.claim_generation;
  const repoUrl = claim.repo?.clone_url;
  if (claim.kind !== "eval_grade" || claim.eval_grade?.mode !== "single" || !repoUrl || claim.secrets.forge_pat ||
      !Number.isSafeInteger(generation) || generation === undefined || generation < 1) {
    throw new Error("invalid eval grade claim");
  }
  const deadline = Math.min(options.deadline, Date.parse(claim.eval_grade.wall_deadline_at), Date.now() + MAX_GRADE_MS);
  if (!Number.isFinite(deadline) || deadline <= Date.now()) throw new Error("eval grade deadline expired");
  const signal = AbortSignal.any([options.signal, AbortSignal.timeout(Math.max(0, deadline - Date.now()))]);
  signal.throwIfAborted();
  assertResidueQuarantineOpen("claim");
  const { run_id: id, secrets } = claim;
  const harness = claim.eval_grade.harness;
  const provider = secrets.provider;
  const checker = secrets.codex || (provider && (provider.engine !== harness || secrets.anthropic_oauth_token))
    ? undefined
    : harness === "codex" && !secrets.anthropic_oauth_token ? options.codex
    : harness === "claude" && (provider || secrets.anthropic_oauth_token) ? options.claude : undefined;
  if (!checker) {
    await options.client.postEvalGradeResult(id, generation, unknown("reviewer_unavailable"), signal);
    return;
  }

  const input = await options.client.fetchEvalGradeInput(id, generation, signal);
  await fs.mkdir(options.homeRoot, { recursive: true });
  const directory = await fs.mkdtemp(path.resolve(options.homeRoot, "uzi-eval-grade-"));
  let safeToRemove = true;
  let result: string;
  try {
    const checkout = await reconstructEvalGradeTree(options.git, { ...input, repoUrl,
      fetchPat: secrets.forge_fetch_pat, username: secrets.forge_username }, directory, deadline, signal);
    const home = path.join(directory, "home");
    await fs.mkdir(home, { mode: 0o700 });
    if (uidSplitActive()) {
      await fs.chmod(directory, 0o2711);
      await fs.chmod(home, 0o2770);
    }
    signal.throwIfAborted();
    assertResidueQuarantineOpen("provider_turn");
    safeToRemove = false;
    let observedModel: string | undefined;
    result = await checker.runGrade(claim, input.prompt, checkout, home, signal, options.postUsage,
      () => { safeToRemove = true; }, model => {
        if (/^[a-zA-Z0-9._:/@-]{1,256}$/.test(model) && !["opus", "sonnet", "haiku", "fable", "inherit"].includes(model)) {
          observedModel = model;
        }
      });
    if (observedModel) {
      const envelope = `{"resolved_model":${JSON.stringify(observedModel)},"result":${result}}`;
      if (Buffer.byteLength(envelope) <= EVAL_GRADE_RESULT_LIMIT) result = envelope;
    }
  } catch (error) {
    if (!safeToRemove) {
      latchResidueQuarantine({ runId: id, site: "eval_grade", cause: "eval grade checker cleanup unconfirmed" }, options.log);
      assertResidueQuarantineOpen("provider_turn");
    }
    signal.throwIfAborted();
    if (error instanceof RunResidueBlockedError) throw error;
    result = error instanceof EvalGradeArtifactMismatch ? unknown("artifact_mismatch")
      : error instanceof InvalidEvalGradeResult ? "{}" : unknown("reviewer_unavailable");
  } finally {
    if (safeToRemove) await rmHomeTree(directory);
  }
  await options.client.postEvalGradeResult(id, generation, result, signal);
}
