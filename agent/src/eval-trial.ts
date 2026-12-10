import { createHash } from "node:crypto";
import type { ClaimResponse } from "./protocol.js";

export const EVAL_ARTIFACT_LIMIT = 2 * 1024 * 1024;

export type EvalArtifact =
  | { patch: Buffer; pack: Buffer; base: string; head: string; tree: string; neutral: string }
  | { patchSize: number; packSize: number };

export type EvalPublicationScanInputs = {
  text: readonly Buffer[];
  sides: readonly (readonly { name: Buffer; body: Buffer }[])[];
};

// Keep the JSON field order and hash byte arrays aligned with ArtifactUpload.validate.
export function evalPublicationScanProof(runId: string, generation: number, artifact: Extract<EvalArtifact, { patch: Buffer }>): string {
  const digest = createHash("sha256").update(JSON.stringify({
    SHAs: [artifact.base, artifact.head, artifact.tree, artifact.neutral],
    Outcome: "",
    Sizes: [artifact.patch.length, artifact.pack.length],
    Contents: [artifact.patch, artifact.pack].map(bytes => [...createHash("sha256").update(bytes).digest()]),
  })).digest("hex");
  return `v1:${runId}:${generation}:${digest}`;
}

export class EvalTrialError extends Error {
  constructor(reason: "wall_exceeded" | "needs_human: question" | "needs_human: approval_blocked" |
    "artifact_capture" | "unsupported_base" | "infra_failure: worker_lost" | "eval_usage_unacknowledged" | "eval_trial_failed") {
    super(reason);
  }
}

export class EvalArtifactUploadUnknownError extends Error {
  constructor() { super("eval_artifact_upload_unknown"); }
}

export function validateEvalClaim(claim: ClaimResponse): void {
  if (claim.kind !== "eval_trial") {
    if (claim.eval_trial !== undefined || claim.secrets?.forge_fetch_pat !== undefined)
      throw new Error("eval claim fields require eval_trial kind");
    return;
  }
  const trial = claim.eval_trial;
  const deadline = typeof trial?.wall_deadline_at === "string" ? Date.parse(trial.wall_deadline_at) : NaN;
  if (!trial || typeof trial.base_sha !== "string" || !/^[a-f0-9]{40}$/.test(trial.base_sha) ||
      !Number.isFinite(deadline) ||
      deadline - Date.now() > 2_147_483_647 ||
      !Number.isSafeInteger(claim.claim_generation) || (claim.claim_generation ?? 0) < 1 ||
      claim.secrets?.forge_pat !== "" || typeof claim.secrets.forge_fetch_pat !== "string" ||
      !claim.secrets.forge_fetch_pat.trim() || !claim.repo?.clone_url ||
      claim.issue_iid != null || claim.session_id != null ||
      claim.plan_md || claim.plan_source === "seeded" ||
      (claim.resume_phase && claim.resume_phase !== "planning") ||
      claim.publication_resume !== undefined || claim.fresh_resume !== undefined ||
      claim.checkpoint_coordinates != null || claim.checkpoint_tip != null ||
      claim.checkpoint_attested_source != null || claim.checkpoint_write_unresolved === true ||
      claim.inventory_guarded === true || claim.memory_park_reference != null ||
      claim.plan_cross_check_gated === true || claim.plan_cross_check_required === true ||
      claim.code_cross_check_required === true || claim.require_base_match === true ||
      claim.planned_base_commit || claim.interactive || claim.review_target_run_id != null ||
      claim.isolated_fetch != null) {
    throw new Error("invalid eval trial claim");
  }
}
