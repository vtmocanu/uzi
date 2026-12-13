import { AsyncLocalStorage } from "node:async_hooks";
import { currentEvalOutputGuard, EvalOutputGuardError, validateEvalOutputGuard, withEvalOutputGuard } from "./eval-output-guard.js";
import * as fs from "node:fs/promises";
import path from "node:path";
import type { WorkerClient } from "./client.js";
import type { ClaudeCrossCheck } from "./claude-cross-check.js";
import type { CodexCrossCheck } from "./codex/cross-check.js";
import type { CodexAdviceHarnessFactory } from "./codex/codex-executor.js";
import { createCodexProviderExecutionAuthority, selectCodexBinding } from "./codex/select.js";
import type { AdviceUsageSnapshot } from "./harness.js";
import { runReadOnlyModelPass } from "./model-pass.js";
import { providerEffortNoticeOnce, resolveCodexProviderModelSlot, type ProviderEffortNotice } from "./provider-binding.js";
import type { SdkQueryFn } from "./sdk-executor.js";
import { makeTextRedactor, redactStrings } from "./redact.js";
import type { GitCache } from "./git.js";
import { guardedClaimLog, type Logger } from "./log.js";
import { EVAL_GRADE_RESULT_LIMIT, EVAL_PAIRWISE_BRIEF, InvalidEvalGradeResult, validatePairwiseResult, type EvalGradeClaim } from "./eval-grade-contract.js";
import { EvalGradeArtifactMismatch, reconstructEvalGradeTree } from "./eval-grade-tree.js";
import { RunResidueBlockedError, assertResidueQuarantineOpen, latchResidueQuarantine } from "./residue-quarantine.js";
import { rmHomeTree } from "./rmtree.js";
import { uidSplitActive } from "./runner-uid.js";

const MAX_GRADE_MS = 10 * 60_000;
const liveGradeWorkspaces = new Set<string>();

export function isLiveEvalGradeWorkspace(directory: string): boolean {
  return liveGradeWorkspaces.has(path.resolve(directory));
}

class EvalGradeUsageDeliveryError extends Error {
  constructor(mode: "single" | "pairwise") { super(`eval ${mode} usage delivery failed`); }
}

/** Issue #5115: the grade run's provider-effort notice sink: one `status` text message per gateway model, posted apart
 *  from the usage frames and never failing the grade. Each grade run builds one (a run is one grade). */
function gradeEffortNotice(options: EvalGradeOptions): (notice: ProviderEffortNotice | undefined) => void {
  return providerEffortNoticeOnce((text) => {
    // A refusal that throws synchronously (the output guard's check) is best-effort too: the grade's own guard
    // check settles a refused run, never this notice.
    try { void options.postNotice?.(text)?.catch(() => undefined); } catch { /* best-effort */ }
  });
}

type GradeFailure = "artifact_mismatch" | "reviewer_unavailable";

function unknown(reason: GradeFailure, mode = "single"): string {
  return mode === "pairwise"
    ? JSON.stringify({ rubric_version: 1, preference: "unknown", reason })
    : JSON.stringify({ rubric_version: 1, verdict: "unknown", reason });
}

interface EvalGradeOptions {
  client: Pick<WorkerClient, "fetchEvalGradeInput" | "postEvalGradeResult"> &
    Partial<Pick<WorkerClient, "releaseEvalGradeCodex">>;
  pairwise?: { queryFn: SdkQueryFn; buildCodex: CodexAdviceHarnessFactory };
  git: GitCache;
  claude: Pick<ClaudeCrossCheck, "runGrade">;
  codex: Pick<CodexCrossCheck, "runGrade">;
  log: Logger;
  homeRoot: string;
  deadline: number;
  signal: AbortSignal;
  postUsage: (payload: Record<string, unknown>) => Promise<void>;
  /** Issue #5115: posts one provider-effort notice as the grade run's own `status` text message. It is a message
   *  apart from `postUsage` (no event or leg fields, so the usage fold ignores it) and best-effort: a failure
   *  never reaches the grade. Absent: the notice is not told. */
  postNotice?: (text: string) => Promise<void>;
}

/** Execute one grade and post one generation-fenced result. Dispatch and terminal state belong to the caller. */
export async function runEvalGrade(claim: EvalGradeClaim, options: EvalGradeOptions): Promise<void> {
  const provider = validateEvalOutputGuard(claim);
  if (provider === undefined) return executeGrade(claim, options);
  claim = { ...claim, secrets: { ...claim.secrets, provider } };
  return withEvalOutputGuard(claim, provider.credential, async () => {
    const guard = currentEvalOutputGuard(claim.run_id)!;
    let log: Logger;
    try {
      log = guardedClaimLog(options.log, { forms: guard.forms, onRefusal: () => { guard.markRefused(); } });
    } catch {
      throw new EvalOutputGuardError("eval_output_guard_setup");
    }
    try {
      const codex: EvalGradeOptions["codex"] = {
        runGrade: (claim, prompt, checkout, home, signal, postUsage, cleanup, observeModel, _log, onNotice) =>
          options.codex.runGrade(claim, prompt, checkout, home, signal, postUsage, cleanup, observeModel, log, onNotice),
      };
      await executeGrade(claim, { ...options, codex, log, postUsage: AsyncLocalStorage.bind(options.postUsage),
        ...(options.postNotice ? { postNotice: AsyncLocalStorage.bind(options.postNotice) } : {}) });
    } catch (error) {
      guard.check();
      if (error instanceof EvalOutputGuardError) throw error;
      throw new Error("eval_grade_stopped");
    }
  });
}

async function executeGrade(claim: EvalGradeClaim, options: EvalGradeOptions): Promise<void> {
  const generation = claim.claim_generation;
  const repoUrl = claim.repo?.clone_url;
  const mode = claim.eval_grade?.mode;
  if (claim.kind !== "eval_grade" || (mode !== "single" && mode !== "pairwise") || !repoUrl || claim.secrets.forge_pat ||
      !Number.isSafeInteger(generation) || generation === undefined || generation < 1) {
    throw new Error("invalid eval grade claim");
  }
  const deadline = Math.min(options.deadline, Date.parse(claim.eval_grade!.wall_deadline_at), Date.now() + MAX_GRADE_MS);
  if (!Number.isFinite(deadline) || deadline <= Date.now()) throw new Error("eval grade deadline expired");
  const signal = AbortSignal.any([options.signal, AbortSignal.timeout(Math.max(0, deadline - Date.now()))]);
  signal.throwIfAborted();
  assertResidueQuarantineOpen("claim");
  const { run_id: id, secrets } = claim;
  const harness = claim.eval_grade!.harness;
  const provider = secrets.provider;
  const checker = secrets.codex || (provider && (provider.engine !== harness || secrets.anthropic_oauth_token))
    ? undefined
    : harness === "codex" && !secrets.anthropic_oauth_token ? options.codex
    : harness === "claude" && (provider || secrets.anthropic_oauth_token) ? options.claude : undefined;
  if (!checker || (mode === "pairwise" && !options.pairwise)) {
    await options.client.postEvalGradeResult(id, generation, unknown("reviewer_unavailable", mode), signal);
    return;
  }

  const input = await options.client.fetchEvalGradeInput(id, generation, signal);
  if ((input.mode ?? "single") !== mode) throw new Error("eval grade input mode mismatch");
  await fs.mkdir(options.homeRoot, { recursive: true });
  const directory = await fs.mkdtemp(path.resolve(options.homeRoot, "uzi-eval-grade-"));
  liveGradeWorkspaces.add(directory);
  if (input.mode === "pairwise") {
    await runPairwiseGrade(claim, options, input, directory, repoUrl, generation, deadline, signal);
  } else {
    await runSingleGrade(claim, options, input, checker, directory, repoUrl, generation, deadline, signal);
  }
}

async function removeGradeWorkspace(directory: string): Promise<void> {
  try {
    await rmHomeTree(directory);
  } finally {
    liveGradeWorkspaces.delete(directory);
  }
}

type GradeInput = Awaited<ReturnType<WorkerClient["fetchEvalGradeInput"]>>;
type SingleInput = Extract<GradeInput, { mode: undefined }>;
type PairwiseInput = Extract<GradeInput, { mode: "pairwise" }>;

async function runSingleGrade(claim: EvalGradeClaim, options: EvalGradeOptions, input: SingleInput,
  checker: Pick<ClaudeCrossCheck, "runGrade"> | Pick<CodexCrossCheck, "runGrade">,
  directory: string, repoUrl: string, generation: number, deadline: number, signal: AbortSignal): Promise<void> {
  const { run_id: id, secrets } = claim;
  let safeToRemove = true;
  let usageFailure: EvalGradeUsageDeliveryError | undefined;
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
    const postUsage = async (frame: Record<string, unknown>): Promise<void> => {
      try {
        await options.postUsage(frame);
      } catch {
        usageFailure ??= new EvalGradeUsageDeliveryError("single");
        throw usageFailure;
      }
    };
    result = await checker.runGrade(claim, input.prompt, checkout, home, signal, postUsage,
      () => { safeToRemove = true; }, model => {
        if (/^[a-zA-Z0-9._:/@-]{1,256}$/.test(model) && !["opus", "sonnet", "haiku", "fable", "inherit"].includes(model)) {
          observedModel = model;
        }
      }, undefined, gradeEffortNotice(options));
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
    if (safeToRemove) await removeGradeWorkspace(directory);
  }
  // The checker can prefer an earlier model error over its final usage error.
  // Leave settlement to expiry reconciliation if any usage write failed.
  if (usageFailure) throw usageFailure;
  await options.client.postEvalGradeResult(id, generation, result, signal);
}


async function runPairwiseGrade(claim: EvalGradeClaim, options: EvalGradeOptions, input: PairwiseInput,
  directory: string, repoUrl: string, generation: number, deadline: number, signal: AbortSignal): Promise<void> {
  let result: string;
  try {
    // Verify both frozen trees before releasing Codex credentials or starting a model.
    for (const artifact of input.artifacts) {
      const artifactDir = await fs.mkdtemp(path.join(directory, "proposal-"));
      await reconstructEvalGradeTree(options.git, { ...artifact, repoUrl,
        fetchPat: claim.secrets.forge_fetch_pat, username: claim.secrets.forge_username },
      artifactDir, deadline, signal);
      await rmHomeTree(artifactDir);
    }
    signal.throwIfAborted();
    assertResidueQuarantineOpen("provider_turn");
    result = await compareVerifiedPair(claim, options, input.prompt, generation, deadline, signal);
  } catch (error) {
    signal.throwIfAborted();
    if (error instanceof RunResidueBlockedError || error instanceof EvalGradeUsageDeliveryError) throw error;
    result = error instanceof EvalGradeArtifactMismatch ? unknown("artifact_mismatch", "pairwise")
      : error instanceof InvalidEvalGradeResult ? "{}" : unknown("reviewer_unavailable", "pairwise");
  } finally {
    await removeGradeWorkspace(directory);
  }
  await options.client.postEvalGradeResult(claim.run_id, generation, result, signal);
}

async function compareVerifiedPair(claim: EvalGradeClaim, options: EvalGradeOptions,
  prompt: string, generation: number, deadline: number, signal: AbortSignal): Promise<string> {
  const { queryFn, buildCodex } = options.pairwise!;
  const grade = claim.eval_grade!;
  const token = claim.secrets.anthropic_oauth_token;
  let provider = claim.secrets.provider;
  const model = claim.config?.default_model;
  if (!model) throw new Error("missing eval pairwise model");
  let codex: Parameters<typeof runReadOnlyModelPass>[0]["codex"];
  let nativeToken: string | undefined;
  if (grade.harness === "codex") {
    const capability = grade.codex_capability;
    const authMode = grade.codex_auth_mode;
    let binding;
    let buildHarness = currentEvalOutputGuard(claim.run_id)
      ? (params: Parameters<CodexAdviceHarnessFactory>[0]) => buildCodex({ ...params, log: options.log })
      : buildCodex;
    if (provider?.engine === "codex") {
      if (capability || authMode) throw new Error("mixed eval grade authority");
      binding = createCodexProviderExecutionAuthority(provider);
      provider = binding.providerBinding;
      resolveCodexProviderModelSlot(model, provider.model_map, true);
    } else {
      if (!capability || (authMode !== "api_key" && authMode !== "subscription") || !options.client.releaseEvalGradeCodex) {
        throw new Error("missing native eval grade authority");
      }
      const released = await options.client.releaseEvalGradeCodex(claim.run_id, capability, authMode, signal);
      signal.throwIfAborted();
      const selection = selectCodexBinding({ codex: { ...released, capability } });
      if (selection.kind !== "codex") throw new Error("invalid eval grade release");
      binding = selection.binding;
      nativeToken = binding.accessToken;
      buildHarness = params => buildCodex({ ...params, releasedEvalGrade: true });
    }
    codex = { runId: claim.run_id, claimGeneration: generation, binding, buildHarness, refresh: "deny" };
  } else if (grade.codex_capability || grade.codex_auth_mode) {
    throw new Error("unexpected Codex eval grade authority");
  }

  const scrub = makeTextRedactor([token, nativeToken, grade.codex_capability]);
  let usage: AdviceUsageSnapshot | undefined;
  let outcome: { result: string } | { error: unknown };
  try {
    signal.throwIfAborted();
    assertResidueQuarantineOpen("provider_turn");
    const result = await runReadOnlyModelPass({
      token, provider, model, effort: claim.config?.default_effort, codex,
      onProviderEffortNotice: gradeEffortNotice(options),
      // Issue #5115: only the grade claim's flag (the selected reviewer's frozen pin) makes the effort uzi's own default.
      ...(claim.config?.default_effort_builtin === true ? { effortBuiltin: true } : {}),
      systemPrompt: EVAL_PAIRWISE_BRIEF, prompt, homeRoot: options.homeRoot, homePrefix: "uzi-review-",
      label: "eval_grade", timeoutMs: Math.max(1, deadline - Date.now()), maxOutputTokens: 512, signal,
      denyReason: "Pairwise eval grading uses no tools", log: options.log, queryFn,
      onUsage: snapshot => { usage = redactStrings(snapshot, scrub); },
    });
    if (result !== scrub(result)) throw new InvalidEvalGradeResult();
    outcome = { result: validatePairwiseResult(result) };
  } catch (error) {
    outcome = { error };
  }
  if (usage) {
    try {
      await options.postUsage({ event: "init", model: scrub(model), harness: grade.harness });
      await options.postUsage({ event: "result", subtype: "eval_grade", is_error: "error" in outcome, modelUsage: usage });
    } catch {
      // Keep result settlement behind the usage fence. The API can still reconcile
      // the claim and retain any already accepted usage when it expires.
      throw new EvalGradeUsageDeliveryError("pairwise");
    }
  }
  if ("error" in outcome) throw outcome.error;
  return outcome.result;
}
