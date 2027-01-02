import { CODEX_PROVIDER_OPERATOR_EVAL_CAPABILITY, currentEvalOutputGuard, EvalOutputGuardError, validateEvalOutputGuard } from "./eval-output-guard.js";
import { decodeEvalGradeInput, EVAL_GRADE_INPUT_LIMIT, EVAL_GRADE_PROVIDER_CAPABILITY, EVAL_GRADE_RESULT_LIMIT } from "./eval-grade-contract.js";
import { EvalArtifactUploadUnknownError, type EvalArtifact } from "./eval-trial.js";
import { EVAL_WALL_EXTEND_FEATURE } from "./eval-wall.js";
import {
  validatePolicyHoldRequest, decodePolicyHoldReply, POLICY_HOLD_MAX_BYTES, normalizePolicyPreserveClaim,
  validatePolicyRecoveryVerifiedRequest, decodePolicyRecoveryVerifiedReply, POLICY_RECOVERY_VERIFIED_MAX_BYTES,
  type PolicyRecoveryVerifiedRequest, type PolicyRecoveryVerifiedReply,
} from "./protocol.js";
import { decodeCodexOperationDecision, validCodexOperationRequest } from "./codex-operation-admission.js";
import type { ClaimCodexSecrets, CodexOperationRequest, CodexOperationDecision } from "./protocol.js";
import { CodexAdmissionReporter } from "./codex/admission-signal.js";
import { selectCodexBinding } from "./codex/select.js";
import { createHash } from "node:crypto";
import { decodeCodeCoverage, type CodeCoverage } from "./code-cross-check-coverage.js";
import { decodePublicationContext, validatePublicationContextRequest } from "./publication-context.js";
import type { PublicationContextRequest, PublicationContextResponse } from "./protocol.js";
import type { PublicationIntentRequest, PublicationIntentResult } from "./publication-intent.js";
import type { CodexCatalogDefaultBody, LeadConfigReportBody } from "./protocol.js";
import { decodeCompletionPending, type CompletionPending } from "./completion-pending.js";
import { CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY } from "./codex/codex-runtime-probe.js";
import { CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_CAPABILITY, CODEX_PROVIDER_CHECKER_CAPABILITY, CODEX_PROVIDER_JUDGE_CAPABILITY, decodeProviderBinding, PROVIDER_MODEL_EFFORT_CAPABILITY, ProviderBindingError, ProviderLaneUnsupportedError, providerBindingHasEffort } from "./provider-binding.js";
import { decodeRunEnvClaim, decodeRunEnvRedactResponse } from "./run-env-claim.js";
import { SEMANTIC_GATE_ACK_MAX_BYTES, semanticGateAckSchema } from "./semantic-gate-wire.js";
import { decodeInterruptedCalls, interruptedRegistration, type InterruptedRegistration, type InterruptedCalls } from "./interrupted-calls.js";
import { Readable } from "node:stream";
import { AsyncLocalStorage } from "node:async_hooks";
import { checkpointPublishDispatcher } from "./checkpoint-publish-transport.js";
import type { ReadableStreamReadResult } from "node:stream/web";
import { MaintenanceResources } from "./recovery-maintenance.js";
import { MaintenanceBudget } from "./maintenance-budget.js";
import type { CustodyAuthority, CustodyDescriptor } from "./custody-authority.js";
import { readPlanCrossCheckReconciliation } from "./cross-check-reconciliation.js";
import type { DindMeterSample } from "./dind-meter.js";
import {
  decodeHibernationInventory,
  type ExclusionFinalRequest,
  type HibernationExclusionReport,
  type HibernationInventoryBody,
  type HibernationInventoryMember,
} from "./hibernation-inventory.js";
import { isHarnessEffort } from "./harness.js";
import { guardedClaimLog, type Logger } from "./log.js";
import { providerKeyForms } from "./redact.js";
import type { ResidueQuarantineState } from "./residue-quarantine.js";
import type { UsageWireRequest } from "./usage-recorder.js";
import {
  WORKER_API_PREFIX,
  CAPABILITY_INFERENCE_EVIDENCE_FEATURE,
  RUN_REGISTRATION_EVIDENCE_FEATURE,
  CHECKPOINT_PUBLICATION_WITHHELD_FEATURE,
  type CheckpointPublicationInput,
  type CheckpointPublicationAck,
  type CheckpointPublicationReport,
  type MemoryBinding,
  type MemoryPolicy,
  type MemoryOutcome,
  type MemoryReservationRequest,
  type MemoryOutcomeRequest,
  type MemoryReservation,
  type MemoryIncarnation,
  type TerminalRejectionsRequest,
  type TerminalRejectionsResponse,
  type TerminalRejectionCustodyResponse,
  type ActiveSnapshot,
  type PrDescriptionAckRequest,
  type PrDescriptionAckResponse,
  type PrDescriptionBindRequest,
  type PrDescriptionBindResponse,
  type PrDescriptionLookupRequest,
  type PrDescriptionLookupResponse,
  type PrDescriptionDiagram,
  type PrDescriptionScopeNote,
  type PrDescriptionSize,
  type PrDescriptionStageRequest,
  type PrDescriptionStageResponse,
  type PrDescriptionState,
  type PrDescriptionVerification,
  type PrDescriptionVersionDTO,
  type RawPrDescriptionFields,
  type ClaimRequest,
  type ClaimConfig,
  type PublishResponse,
  type HeldPublicationResponse,
  type PublishResult,
  type ChatClaimResponse,
  type ClaimResponse as ProtocolClaimResponse,
  type CreateProposalRequest,
  type JobResultRequest,
  type CompletionAttemptRequest,
  type CompletionAttemptResponse,
  type CompletionPermitRequest,
  type CompletionPermitResponse,
  type WallParkRequest,
  type IterationParkRequest,
  type IterationParkResult,
  type IterationParkRefusalReason,
  type ReportFindingRequest,
  type HeartbeatRequest,
  type DindMaintenance,
  type DindMaintenanceReadyACK,
  type HibernationCachePrune,
  type HibernationCachePruneReport,
  type MessagesRequest,
  type OutboxHeartbeatEntry,
  type OutgoingMessage,
  type RegisterRequest,
  type RegisterResponse,
  type StateAck,
  type RunRegistrationEvidence,
  type CompletedPublicationReceipt,
  type CompletedPublicationReason,
  TERMINAL_CONTRIBUTION_STATES,
  TERMINAL_REASONS,
  type TerminalPreservationRequest,
  type TerminalPreservationResponse,
  type TerminalWireReason,
  type TerminalResponseDisposition,
  type PlanCrossCheckReconciliation,
  type StateRequest,
  type UserInput,
  type InputsResponse,
  type RunOwnershipResponse,
  type RunEnvRedactResponse,
  type RunOrphanClassificationResponse,
  type MessageGapsResponse,
  type WorkerProposal,
  type WorkerRunDetail as ProtocolWorkerRunDetail,
  type WorkerRunListItem as ProtocolWorkerRunListItem,
  type WorkerRunMessage,
  type JudgeTraceResponse,
  type ReviewRequest,
  type TaskReviewRequest,
  type WorkerStats,
  type SaveMemoryRequest,
  type DecisionsMemoResponse,
  type MemoryEntry,
  type MemoryListResponse,
  type IssueDTO,
  type IssueListDTO,
  type LabelEventListDTO,
  type MergeRequestDTO,
  type JobListDTO,
  type LatestPipelineDTO,
  type CodexReleaseRequest,
  type CodexReleaseResponse,
  type CodexRefreshRequest,
  type CodexRefreshResponse,
  type RecoveryReconcileRequest,
  type RecoveryReconcileResponse,
  type RecoveryReserveRequest,
  type RecoveryReserveResponse,
  type RecoveryUploadManifest,
  type JobFileUploadMeta,
  type JobFileUploadResponse,
  type RecoveryArchiveRedundancyRequest,
  type RecoveryArchiveRedundancyResponse,
  type RecoveryCaptureStatusResponse,
  type RecoveryReleaseResponse,
  type RecoveryReleaseRequest,
  type RecoveryHoldsResponse,
  type RecoveryExactHold,
  type RecoveryLiveSettleRequest,
  type RecoverySettleRequest,
  type RecoverySettleResponse,
  type BaseAttestationHoldOutcome,
  type PhaseSwitchHoldOutcome,
  PHASE_SWITCH_HOLD_REASON,
  type FollowupFinalizeResult,
  type PlanApprovalExpiryResult,
  type TerminalOutcome,
  BASE_ATTESTATION_HOLD_REASON,
  REPO_AGENT_SOURCE_HOLD_REASON,
} from "./protocol.js";

export type PlanCrossCheckGateReason = "revise" | "block" | "malformed" | "model_error" | "model_timeout"
  | "checker_unavailable" | "confinement_failed" | "timed_out" | "superseded"
  | "codex_lead_unsupported" | "planning_diff_refused" | "interrupted" | "candidate_refused" | "checker_failed"
  | "approved_not_stored" | "revisions_exhausted";
import { PublicationAuthHoldUnavailableError } from "./forge-retry.js";
import { decodeCodeSnapshotCleanup, type CodeSnapshotCleanup, decodeCrossCheckClaim, decodeOwnerSteering, OWNER_STEERING_HEADER, OWNER_STEERING_WIRE_MAX_BYTES, decodeCodeCrossCheckStatus, decodeCodeFindings, type CodeCrossCheckStatus, type CodeFinding, decodeCodeCrossCheckDispositions, type CodeCrossCheckDispositionBatch, type CodeCrossCheckInstructions } from "./code-cross-check-contract.js";

export type ClaimResponse = ProtocolClaimResponse & { plan_cross_check_gate_reason?: PlanCrossCheckGateReason | null };
export type WorkerRunDetail = ProtocolWorkerRunDetail & { plan_cross_check_gate_reason?: PlanCrossCheckGateReason | null };
export type WorkerRunListItem = ProtocolWorkerRunListItem & { plan_cross_check_gate_reason?: PlanCrossCheckGateReason | null };
export type PlanCrossCheckDiffRefusal = "base_unavailable" | "diff_failed" | "diff_too_large"
  | "too_many_untracked" | "secret_detected" | "scan_failed" | "unsupported_entry";
import { parseSemanticEnrollment, parseSemanticCandidate, SEMANTIC_ENVELOPE_MAX_BYTES } from "./semantic-plan.js";
import { semanticObservationRecordSchema, SEMANTIC_OBSERVATION_RESPONSE_MAX_BYTES, type SemanticObservationRequest } from "./semantic-drift.js";
import { semanticCandidateResponseSchema, semanticCoverageStatusSchema, semanticReservationSchema,
  type SemanticReserveRequest, type SemanticSettleRequest, type SemanticPublishRequest } from "./semantic-coverage-wire.js";

export interface PlanCrossCheckCandidate {
  candidate_identity_version?: "semantic_v1";
  semantic_candidate?: ReturnType<typeof import("./semantic-plan.js").parseSemanticCandidate>;
  plan_md: string;
  milestones: unknown[];
  required_capabilities: string[];
  required_tools: string[];
  size_class: "s" | "m" | "l";
  base_commit: string;
  planning_diff: string;
}
export interface PlanCrossCheckFindings {
  summary: string;
  items: { file: string; severity: "info" | "warning" | "error"; summary: string; rationale: string }[];
}
export type PlanCrossCheckResponse = ({ reconciliation?: PlanCrossCheckReconciliation } & (
  | { result: "parked"; verdict: string; reason_class: string; lead_last_seq: number; reconciliation: PlanCrossCheckReconciliation }
  | { result: "no_row"; reason_class: "no_candidate"; lead_last_seq: number }
  | { result: "candidate"; round: number; automatic_revision_limit: number; automatic_rounds_enabled: boolean; checker_run_id: string | null; candidate_digest: string;
      candidate_generation: number; candidate: PlanCrossCheckCandidate;
      verdict: "pending" | "approve" | "revise" | "block" | "failed";
      reason_class: "" | "approve" | PlanCrossCheckGateReason;
      findings: PlanCrossCheckFindings | null; deadline_at: string; lead_last_seq: number;
      // The server's permission for an issues-mode run to implement this plan after its last
      // revision round. Absent from an older api, which means the human gate.
      proceed_on_exhausted?: boolean }));
const CROSS_CHECK_FAILURE_REASONS = new Set([
  "malformed", "model_error", "model_timeout", "checker_unavailable", "confinement_failed",
  "timed_out", "superseded", "interrupted", "approved_not_stored",
]);
const CROSS_CHECK_GATE_REASONS = new Set([...CROSS_CHECK_FAILURE_REASONS,
  "revise", "block", "codex_lead_unsupported", "planning_diff_refused", "candidate_refused", "checker_failed", "revisions_exhausted"]);
function crossCheckRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}
function crossCheckText(value: unknown, bytes: number): value is string {
  return typeof value === "string" && Buffer.byteLength(value, "utf8") <= bytes;
}
function crossCheckDeadline(value: unknown): boolean {
  if (typeof value !== "string" || value.length > 64 ||
      !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value) ||
      !Number.isFinite(Date.parse(value))) return false;
  const year = Number(value.slice(0, 4)), month = Number(value.slice(5, 7)), day = Number(value.slice(8, 10));
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  return year > 0 && month >= 1 && month <= 12 && day >= 1 && day <= days[month - 1]!;
}
function crossCheckPair(verdict: unknown, reason: unknown): boolean {
  return verdict === "pending" ? reason === "" :
    verdict === "failed" ? typeof reason === "string" && CROSS_CHECK_FAILURE_REASONS.has(reason) :
      ["approve", "revise", "block"].includes(verdict as string) && reason === verdict;
}
function crossCheckRound(value: unknown): value is number {
  return Number.isInteger(value) && (value as number) >= 1 && (value as number) <= 5;
}
function crossCheckSnapshot(wire: Record<string, unknown>, legacy = false): { automatic_revision_limit: number; automatic_rounds_enabled: boolean } | undefined {
  if (legacy && wire.round === 1 && !("automatic_revision_limit" in wire) && !("automatic_rounds_enabled" in wire))
    return { automatic_revision_limit: 0, automatic_rounds_enabled: false };
  const limit = wire.automatic_revision_limit, enabled = wire.automatic_rounds_enabled;
  if (!Number.isInteger(limit) || (limit as number) < 0 || (limit as number) > 4 || typeof enabled !== "boolean" ||
      (!enabled && limit !== 0) || (wire.round as number) > (limit as number) + 1) return undefined;
  return { automatic_revision_limit: limit as number, automatic_rounds_enabled: enabled };
}

/** Recovery recommendations only; never an approval proof or candidate. */
export interface PlanCrossCheckLatestMetadata {
  result: "no_row" | "latest";
  round: number;
  candidate_generation: number;
  automatic_revision_limit: number;
  automatic_rounds_enabled: boolean;
  next_round: number | null;
  next_round_eligible: boolean;
  fallback_reason: "" | "approve" | PlanCrossCheckGateReason;
}
function decodePlanCrossCheckLatestMetadata(value: unknown): PlanCrossCheckLatestMetadata {
  const invalid = (): never => { throw new Error("invalid cross-check latest metadata"); };
  if (!crossCheckRecord(value)) return invalid();
  const snapshot = crossCheckSnapshot(value);
  if (!snapshot || typeof value.next_round_eligible !== "boolean" ||
      (value.next_round !== null && !crossCheckRound(value.next_round)) ||
      value.next_round_eligible !== (value.next_round !== null) ||
      typeof value.fallback_reason !== "string" ||
      !(value.fallback_reason === "" || value.fallback_reason === "approve" || CROSS_CHECK_GATE_REASONS.has(value.fallback_reason)) ||
      (value.next_round_eligible && value.fallback_reason !== "")) return invalid();
  if (value.result === "no_row") {
    if (value.round !== 0 || value.candidate_generation !== 0 || snapshot.automatic_rounds_enabled ||
        snapshot.automatic_revision_limit !== 0 || value.fallback_reason !== "" ||
        (value.next_round !== null && value.next_round !== 1)) return invalid();
  } else if (value.result === "latest") {
    if (!crossCheckRound(value.round) || !Number.isSafeInteger(value.candidate_generation) ||
        (value.candidate_generation as number) <= 0 ||
        (value.next_round !== null && (!snapshot.automatic_rounds_enabled ||
          value.next_round !== value.round + 1 || value.next_round > snapshot.automatic_revision_limit + 1)) ||
        (value.fallback_reason === "revisions_exhausted" && (!snapshot.automatic_rounds_enabled ||
          value.round !== snapshot.automatic_revision_limit + 1))) return invalid();
  } else return invalid();
  return { result: value.result, round: value.round as number, candidate_generation: value.candidate_generation as number,
    ...snapshot, next_round: value.next_round as number | null, next_round_eligible: value.next_round_eligible,
    fallback_reason: value.fallback_reason as PlanCrossCheckLatestMetadata["fallback_reason"] };
}
function decodePlanCrossCheckResponse(value: unknown, generation: number, round: number): PlanCrossCheckResponse {
  const invalid = (): never => { throw new Error("invalid " +
    (crossCheckRecord(value) && value.result === "parked" ? "parked " : "") + "cross-check response"); };
  if (!crossCheckRecord(value)) return invalid();
  const wire = value;
  if (!Number.isInteger(wire.lead_last_seq) || (wire.lead_last_seq as number) < 0 ||
      (wire.lead_last_seq as number) > 0x7fffffff) return invalid();
  const proof = readPlanCrossCheckReconciliation(wire);
  const reconciliation = proof?.claimGeneration === generation ? proof : undefined;
  const decoded = { ...wire };
  delete decoded.reconciliation;
  if (reconciliation) decoded.reconciliation = reconciliation;
  if (wire.result === "no_row") {
    if (wire.reason_class !== "no_candidate" || wire.candidate !== undefined) return invalid();
    return decoded as PlanCrossCheckResponse;
  }
  if (wire.result === "parked") {
    const verdict = wire.verdict === undefined ? "" : wire.verdict;
    const reason = wire.reason_class === undefined ? "" : wire.reason_class;
    if (!reconciliation || reconciliation.gateRevision < 1 ||
        ["candidate", "candidate_digest", "candidate_generation", "checker_run_id", "findings", "round", "deadline_at"]
          .some((key) => key in wire) ||
        !(crossCheckPair(verdict, reason) ||
          (verdict === "" && (reason === "" || CROSS_CHECK_GATE_REASONS.has(reason as string))))) return invalid();
    return { result: "parked", verdict: verdict as string, reason_class: reason as string,
      lead_last_seq: reconciliation.leadLastSeq, reconciliation };
  }
  const snapshot = crossCheckSnapshot(wire, true);
  if (wire.result !== "candidate" || !crossCheckRound(wire.round) || wire.round !== round || !snapshot ||
      !Number.isSafeInteger(wire.candidate_generation) || (wire.candidate_generation as number) <= 0 ||
      (wire.checker_run_id !== null && (typeof wire.checker_run_id !== "string" ||
        !/^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$/.test(wire.checker_run_id))) ||
      typeof wire.candidate_digest !== "string" || !/^[a-fA-F0-9]{64}$/.test(wire.candidate_digest) ||
      !crossCheckDeadline(wire.deadline_at) || !crossCheckPair(wire.verdict, wire.reason_class))
    return invalid();
  const c = wire.candidate;
  if (!crossCheckRecord(c) || !crossCheckText(c.plan_md, 256 * 1024) ||
      !crossCheckText(c.planning_diff, 512 * 1024) ||
      typeof c.base_commit !== "string" || !/^[a-fA-F0-9]{40}$/.test(c.base_commit) ||
      !["s", "m", "l"].includes(c.size_class as string) ||
      !Array.isArray(c.milestones) || c.milestones.length > 64 ||
      Buffer.byteLength(JSON.stringify(c.milestones), "utf8") > 256 * 1024) return invalid();
  // Canonical stored nil capability/tool slices serialize as null, unlike milestones.
  const list = (v: unknown): string[] | undefined =>
    v === null ? [] : Array.isArray(v) && v.length <= 64 && v.every((s) => crossCheckText(s, 256)) ? v : undefined;
  if ("semantic_identity" in c) return invalid();
  if (c.candidate_identity_version !== undefined || c.semantic_candidate !== undefined) {
    if (c.candidate_identity_version !== "semantic_v1" ||
        Buffer.byteLength(JSON.stringify(c.semantic_candidate) ?? "") > SEMANTIC_ENVELOPE_MAX_BYTES) return invalid();
    try {
      if (parseSemanticCandidate(c.semantic_candidate).digest !== wire.candidate_digest) return invalid();
    } catch { return invalid(); }
  }
  const caps = list(c.required_capabilities), tools = list(c.required_tools);
  if (!caps || !tools) return invalid();
  // The server admits only {id,title} milestone objects for new submissions, but rows stored
  // earlier may still carry extra prose; this check stays a tolerant text/depth/size bound (depth 32, total bytes).
  const prose = (v: unknown, depth: number): boolean => depth <= 32 &&
    (typeof v === "string" ? crossCheckText(v, 256 * 1024) :
      Array.isArray(v) ? v.every((x) => prose(x, depth + 1)) :
        crossCheckRecord(v) ? Object.entries(v).every(([k, x]) => crossCheckText(k, 128) && prose(x, depth + 1)) : true);
  if (!prose(c.milestones, 0) || !c.milestones.every((m) => crossCheckRecord(m) &&
      (m.id === undefined || m.id === null || crossCheckText(m.id, 64)) &&
      (m.title === undefined || m.title === null || crossCheckText(m.title, 256 * 1024)))) return invalid();
  const f = wire.findings;
  if (f !== null) {
    if (!crossCheckRecord(f) || !crossCheckText(f.summary, 4096) ||
        !(f.items === null || Array.isArray(f.items)) ||
        (Array.isArray(f.items) && (f.items.length > 20 || !f.items.every((item) =>
          crossCheckRecord(item) && crossCheckText(item.file, 512) &&
          ["info", "warning", "error"].includes(item.severity as string) &&
          crossCheckText(item.summary, 1024) && crossCheckText(item.rationale, 2048) &&
          Buffer.byteLength(item.file + item.severity + item.summary + item.rationale, "utf8") <= 2048 &&
          Object.keys(item).every((key) => ["file", "severity", "summary", "rationale"].includes(key))))) ||
        Object.keys(f).some((key) => !["summary", "items"].includes(key)) ||
        Buffer.byteLength(JSON.stringify(f), "utf8") > 32 * 1024) return invalid();
    decoded.findings = { ...f, items: f.items ?? [] };
  }
  Object.assign(decoded, snapshot);
  decoded.candidate = { ...c, required_capabilities: caps, required_tools: tools };
  // Only the boolean true is a permission; any other shape is dropped.
  if (wire.proceed_on_exhausted !== true) delete decoded.proceed_on_exhausted;
  return decoded as PlanCrossCheckResponse;
}

export type PlanCrossCheckStateRequest = StateRequest & {
  /** Issue #4201: the credential-switch operation id a failed, held or uncertain report is fenced to. */
  op_id?: string;
  plan_cross_check_gate_reason?: PlanCrossCheckGateReason | null;
  plan_cross_check_diff_refusal?: PlanCrossCheckDiffRefusal;
  plan_cross_check_refusal?: "candidate_too_large" | "candidate_invalid" | "envelope_too_large" | "submit_failed";
};

/** A job input file download hit its per-file timeout (WorkerClient#downloadJobFile), before or
 *  after the response headers. Distinct from a torn stream so the job reports a timeout. */
export class JobFileTimeoutError extends Error {
  constructor(timeoutMs: number, options?: { cause?: unknown }) {
    super(`download timed out after ${timeoutMs} ms`, options);
    this.name = "JobFileTimeoutError";
  }
}

/** Issue #1673: an /inputs/ack or /inputs/applied reply. `reason` says why an inactive claim is
 *  inactive: switch_pending (keep polling), released or stale (end the old flight). */
export interface InputReceipt {
  inputs: UserInput[];
  active: boolean;
  reason?: string;
}

/** Issue #2545 step A: the per-request timeout of the held-publication upload, and of no other route.
 *  The api's write deadline for the route is 120 s upload + 150 s service + 30 s answer grace = 300 s;
 *  30 s of signal margin lets an answer written at the server's deadline still arrive. This route
 *  keeps native fetch's 300 s defaults: HTTP/1.1 re-arms its header wait at upload completion,
 *  and HTTP/2 uses an inactivity timer refreshed by upload writes. The post-upload service (150 s),
 *  detached outcome write (10 s) and answer grace (30 s) fit below that timeout. */
export const HELD_PUBLICATION_TIMEOUT_MS = 330_000;

/** The logical-operation allowance of one checkpoint publish (POST .../runs/{id}/publish), and of no
 *  other route: a streamed pack upload can legitimately outlive WORKER_HTTP_TIMEOUT (30 s), which is
 *  deliberately NOT raised. The api extends this route's own write deadline to cover 60 s of upload,
 *  the service bound and a 15 s answer grace; this value adds transit margin on top, so an answer
 *  written at the api's deadline still arrives (the committed fixture fixtures/checkpoint-publish-budget.json
 *  pins both numbers). It is an UPPER bound only: the caller's boundary signal, a current
 *  MaintenanceBudget (see maintenanceSignal) and the runner's shared allowance all win when earlier.
 *
 *  Callers of publishCheckpointOutcome and the limit that actually applies (verified in runner.ts):
 *   1 Codex milestone, in a permit: any(permit.signal, soft) -> 10 s soft / 30 s hard
 *   2 Claude milestone, deferred post-permit publish, iteration boundary (reap:false): no signal -> 480 s
 *   3 mid-turn tick: tick signal, MIDTURN_TICK_TIMEOUT_MS 120 s cap
 *   4 done checkpoint: any(permit.signal, soft) -> 60 s soft / 90 s hard
 *   5 shutdown: Codex bounded by the boundary permit signal; Claude: the 15 s shutdown race
 *     (shutdownPublishTimeoutMs) abandons the wait, but the request itself is bounded only by the
 *     allowance or process exit (cause.deadlineAt feeds remediation hold/admission, never the request
 *     signal, and the workerShutdown stopSignal has no timer)
 *   6 limit-wait park: permit?.signal (Codex boundary 30 s); none on Claude -> 480 s
 *   7 pause park: held.signal (Codex: capture-context deadline; Claude: caller signal, may be none -> 480 s)
 *   8 recovery capture, credential-free: opts.signal (episode signal; none or never fired -> 480 s)
 *   9 recovery capture, overlay: opts.signal ?? permit?.signal (same fallback)
 *  10 completion hold: heldAuthenticated?.signal ?? permit?.signal (same fallback)
 *  11 retained free capture: held.signal (same rule as 7)
 *  Any caller whose signal never fires (rows 2, 6 on Claude, 7-11) is bounded by this 480 s alone.
 *  A MaintenanceBudget (600 s default) becomes current only once a cancellation was observed for the
 *  attempt (observeCancellation), so rows 1-4 normally run without one. */
export const CHECKPOINT_PUBLISH_TIMEOUT_MS = 480_000;

/** The held-publication feature string, advertised by the worker and by the api's protocol_features. */
export const HELD_PUBLICATION_FEATURE = "recovery_held_publication_v1";

/** Issue #2545: a held_publication FINAL was requested but this client's negotiated features do not
 *  include {@link HELD_PUBLICATION_FEATURE}. Thrown BEFORE anything is sent, so it is non-definitive:
 *  the journaled FINAL stays and is replayed once the feature is back. */
export class HeldFeatureUnavailableError extends Error {
  constructor() {
    super("held publication feature unavailable; held final release retained");
    this.name = "HeldFeatureUnavailableError";
  }
}

/** Issue #3767: a spend-limit park was requested but the client no longer supports it (the feature
 *  left the negotiated set, or the generation is not positive). Thrown BEFORE anything is sent and
 *  never retryable: the runner fails the run with the provider message instead of looping or sending
 *  an untyped park. */
export class SpendLimitParkUnsupportedError extends Error {
  constructor() {
    super("spend-limit park requires support and a positive generation");
    this.name = "SpendLimitParkUnsupportedError";
  }
}

/** The typed outcome of {@link WorkerClient.publishHeld}. `ok: true` only means the api answered 2xx
 *  with a well-formed body; the caller must still require `body.state === "created"`. */
export type HeldPublishResult =
  | { ok: true; body: HeldPublicationResponse }
  | { ok: false; httpStatus?: number; reason: string };

export class CodexOperationAdmissionError extends Error {
  constructor(readonly status: number, readonly reason: "authority_lost" | "stale_source" | "route_uncertain" | "http_error") {
    super("Codex operation admission refused");
    this.name = "CodexOperationAdmissionError";
  }
}

/** issue #3639: a 2xx settlement answer that does not echo the sha256 of the posted bytes. Definite, never retried. */
class MemorySettlementResponseError extends Error {
  constructor() { super("memory park settlement response did not match the posted bytes"); this.name = "MemorySettlementResponseError"; }
}

/** The result of one lead-config POST (PRD #3244): accepted (204), refused by the server with a
 *  status (and its `error` code when the body carried one), or never answered. */
export type LeadConfigPostOutcome =
  | { kind: "ok" }
  | { kind: "http"; status: number; error?: string }
  | { kind: "transport"; error: unknown };

/** Issue #4201: a state report refused locally, before any request, because its preconditions (an api
 *  feature, the registration nonce, a claim generation, an op id) do not hold. Not retried by the in-place
 *  report loops: a retry of the same flight's report cannot be relied on to change it, so the flight stops
 *  unconfirmed with custody kept (fail closed). */
export class ReportPreconditionError extends Error {
  constructor(message: string) { super(message); this.name = "ReportPreconditionError"; }
}

/** Issue #4628: the stored state of a fresh resume transfer and whether the calling worker still holds the run's live claim. */
export interface FreshResumeState {
  state: string;
  seeded_at: string | null;
  destination_attempt_id: string | null;
  seeded_generation: number | null;
  current_authority: boolean;
}

/** Issue #4628: a state reply that is not the documented shape. Nothing is inferred from it. */
export class FreshResumeReplyError extends Error {
  constructor(detail: string) { super(`fresh resume state reply is malformed: ${detail}`); this.name = "FreshResumeReplyError"; }
}

/** Issue #4628: strict decode of the seeded receipt and the state route. `current_authority` must be a boolean: a missing or
 *  non-boolean value is malformed, never read as false or true. */
export function decodeFreshResumeState(raw: unknown): FreshResumeState {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) throw new FreshResumeReplyError("not an object");
  const o = raw as Record<string, unknown>;
  if (typeof o.state !== "string" || o.state === "") throw new FreshResumeReplyError("state");
  if (typeof o.current_authority !== "boolean") throw new FreshResumeReplyError("current_authority");
  const text = (v: unknown, name: string): string | null => {
    if (v === null || v === undefined) return null;
    if (typeof v !== "string") throw new FreshResumeReplyError(name);
    return v;
  };
  const seededGeneration = o.seeded_generation === null || o.seeded_generation === undefined ? null : o.seeded_generation;
  if (seededGeneration !== null && (typeof seededGeneration !== "number" || !Number.isSafeInteger(seededGeneration) || seededGeneration <= 0))
    throw new FreshResumeReplyError("seeded_generation");
  return { state: o.state, seeded_at: text(o.seeded_at, "seeded_at"), destination_attempt_id: text(o.destination_attempt_id, "destination_attempt_id"),
    seeded_generation: seededGeneration, current_authority: o.current_authority };
}

/** Issue #4628: the `reason` of a 409 from a fresh resume route (`fresh_resume_attempt_mismatch`, `fresh_resume_not_claimed`,
 *  `fresh_resume_no_bundle`), or undefined for any other error. */
export function freshResumeRefusalReason(err: unknown): string | undefined {
  if (!(err instanceof RequestError) || err.status !== 409) return undefined;
  try {
    const parsed: unknown = JSON.parse(err.body);
    const reason = (parsed as { reason?: unknown } | null)?.reason;
    return typeof reason === "string" && reason.startsWith("fresh_resume_") ? reason : undefined;
  } catch { return undefined; }
}

export class RequestError extends Error {
  constructor(
    readonly method: string,
    readonly path: string,
    readonly status: number,
    readonly body: string,
    /** The response's `Retry-After` in milliseconds, when it carried whole seconds. */
    readonly retryAfterHeaderMs?: number,
    /** Raw response evidence: `complete` is true only when the body was read through
     *  EOF within the error-body cap with no read error; `bytes` is the raw byte length read (before
     *  decode and any diagnostic trimming or slicing). Supplied by bounded response readers;
     *  absent evidence proves nothing about completeness. */
    readonly bodyEvidence?: { readonly complete: boolean; readonly bytes: number },
  ) {
    super(`${method} ${path} returned ${status}: ${body}`);
    this.name = "RequestError";
  }
}

/** Issue #4158: a retained same-gate handoff report that was refused (400, strict-decode refusal,
 *  409 with its typed reason, or an unreadable ACK) or never sent (a frozen-allowlist violation).
 *  The runner treats every one as a custody stop: no recovery, no provider entry. */
export class RetainedHandoffSendError extends Error {
  readonly status?: number;
  /** The api's typed 409 reason (`switch_pending`, `retained_handoff_refused`) when it sent one. */
  readonly reason?: string;
  /** The parsed non-applied or unreadable ACK, when one was read. */
  readonly ack?: StateAck;
  constructor(message: string, detail: { status?: number; reason?: string; ack?: StateAck; cause?: unknown } = {}) {
    super(message, detail.cause === undefined ? undefined : { cause: detail.cause });
    this.name = "RetainedHandoffSendError";
    this.status = detail.status;
    this.reason = detail.reason;
    this.ack = detail.ack;
  }
}

/** All attempts of this state report received the complete pre-mutation decode refusal. */
export class StateReportUnappliedError extends RequestError {
  constructor(readonly runId: string, refusal: RequestError) {
    super(refusal.method, refusal.path, refusal.status, refusal.body, refusal.retryAfterHeaderMs);
    this.name = "StateReportUnappliedError";
  }
}

/** Issue #5162: why an unjournaled terminal report stayed unresolved. `messages_pending` and `gap_unrecoverable`
 *  are the api's typed 409 reasons; `not_applied` is any other received refusal; `malformed_ack` is an
 *  answer that does not confirm the requested run (see `terminal-resolve.ts`, which classifies). */
export type TerminalRefusalCode = "messages_pending" | "gap_unrecoverable" | "not_applied" | "malformed_ack";

/** Issue #5162: a terminal report the api received and refused (or answered without confirming it), so its
 *  outcome is unresolved. It is also what a dispatch guard throws to stop a later send. Not a `RequestError`
 *  and never transient: `isTransient` is false for it, so a guarded send is neither retried nor slept on, and
 *  `reportRetainedHandoffOnce` rethrows it unchanged. The message is fixed text and never echoes a response. */
export class TerminalReportUnresolvedError extends Error {
  constructor(readonly refusal?: TerminalRefusalCode) {
    super("terminal report refused; outcome unresolved");
    this.name = "TerminalReportUnresolvedError";
  }
}

/** Issue #5162: thrown by a recovery release dispatch guard when an unjournaled selection became held after the
 *  caller's last check. No POST was sent; never transient ({@link isTransient}). */
export class UnjournaledSelectionVeto extends Error {
  constructor() {
    super("unjournaled selection held; release not dispatched");
    this.name = "UnjournaledSelectionVeto";
  }
}

/** Issue #5162: the release dispatch guard travels in async scope, not as a release argument, so the release call
 *  keeps its original arity (a real runner's fakes deep-compare it). */
const releaseDispatchGuard = new AsyncLocalStorage<() => void>();
export function withReleaseDispatchGuard<T>(guard: () => void, fn: () => Promise<T>): Promise<T> {
  return releaseDispatchGuard.run(guard, fn);
}
export function currentReleaseDispatchGuard(): (() => void) | undefined {
  return releaseDispatchGuard.getStore();
}

/** Issue #5162: thrown by a state report inside {@link withUnjournaledTerminalAckScope} when the api answered 200 or
 *  409 and the acknowledgement body then could not be read. The api may have applied the report, so it is never
 *  re-POSTed ({@link isTransient}) and never carries body text (the message is fixed). */
export class TerminalAckUnreadableError extends Error {
  constructor() {
    super("terminal acknowledgement received but unreadable");
    this.name = "TerminalAckUnreadableError";
  }
}

export function isTerminalAckUnreadable(err: unknown): boolean {
  return err instanceof TerminalAckUnreadableError;
}

/** Issue #5162: the unjournaled terminal send travels in async scope (like {@link withReleaseDispatchGuard}) so the
 *  `send` seam keeps its arity. A state report only converts an unreadable ACK body when its run and status match. */
const unjournaledTerminalAckScope = new AsyncLocalStorage<{ runId: string; status: string }>();
export function withUnjournaledTerminalAckScope<T>(scope: { runId: string; status: string }, fn: () => Promise<T>): Promise<T> {
  return unjournaledTerminalAckScope.run(scope, fn);
}
function currentUnjournaledTerminalAckScope(): { runId: string; status: string } | undefined {
  return unjournaledTerminalAckScope.getStore();
}

/** A source-bearing request must never degrade into an ordinary unfenced write. */
export class RevisionSourceFenceUnavailableError extends Error {
  constructor() {
    super("plan revision source fence requires negotiated support and positive claim generation");
    this.name = "RevisionSourceFenceUnavailableError";
  }
}

function hasRevisionSourceFields(body: StateRequest): boolean {
  return body.expected_gate_revision !== undefined || body.revision_input_id !== undefined ||
    body.superseded_revision_input_ids !== undefined;
}

// Internal per-attempt evidence, minted only after reading the authenticated response through EOF.
class StateDecodeRefusalError extends RequestError {}

/** Issue #4257: the same report without the checkpoint-publication diagnostic. */
function withoutCheckpointPublication<T extends { checkpoint_publication?: unknown }>(b: T): T {
  if (b.checkpoint_publication === undefined) return b;
  const copy = { ...b };
  delete copy.checkpoint_publication;
  return copy;
}

/** Issue #4918: the same retained-park report without the two display-only evidence fields; every other field
 *  (`recovery_detail`, `claim_generation`, `register_nonce`) is kept exactly as given. */
function withoutRetainedEvidence<T extends { recovery_detail_reason?: unknown; recovery_detail_finding?: unknown }>(b: T): T {
  if (b.recovery_detail_reason === undefined && b.recovery_detail_finding === undefined) return b;
  const copy = { ...b };
  delete copy.recovery_detail_reason;
  delete copy.recovery_detail_finding;
  return copy;
}
interface StateAttemptEvidence {
  ambiguous: boolean; refusals: number; refusedAfterAmbiguity?: boolean;
  /** Any definite HTTP answer (any status) after an earlier ambiguous attempt. */
  definiteAfterAmbiguity?: boolean;
}

// The api's generic invalid-state 400 body (worker_protocol.go state handler).
// All three spellings are generic: the list an api without credential_switch_uncertain prints, the one
// an api without followup_finalize prints, and the one a current api prints.
const GENERIC_INVALID_STATE_ERRORS: ReadonlySet<string> = new Set([
  "state must be one of running, awaiting_approval, awaiting_input, awaiting_followup, limit_wait, recovery_wait, paused, pause_failed, credential_switch, credential_switch_failed, credential_switch_held, credential_switch_hold_settled, clarification_settled, completed, failed",
  "state must be one of running, awaiting_approval, awaiting_input, awaiting_followup, limit_wait, recovery_wait, paused, pause_failed, credential_switch, credential_switch_failed, credential_switch_held, credential_switch_hold_settled, credential_switch_uncertain, clarification_settled, completed, failed",
  "state must be one of running, awaiting_approval, awaiting_input, awaiting_followup, limit_wait, recovery_wait, paused, pause_failed, credential_switch, credential_switch_failed, credential_switch_held, credential_switch_hold_settled, credential_switch_uncertain, clarification_settled, followup_finalize, completed, failed",
]);

/** Issue #4479: true when a `followup_finalize` send got the answer of an api that does not know the
 *  state or its field (a rollback past the negotiated feature): the strict-decode 400 or exactly the
 *  generic invalid-state 400. Any other failure says nothing about support. */
export function isFollowupFinalizeUnsupported(error: unknown): boolean {
  return isStrictDecodeError(error) || isUnsupportedSpendLimitRefusal(error);
}

/** Issue #4479: fold one `followup_finalize` reply into its typed result. Anything this does not
 *  positively recognise is unconfirmed, never a guess in either direction. */
function foldFollowupFinalize(status: number, fields: {
  runId?: unknown; applied?: boolean; status?: string; reason?: string; staleClaim?: boolean; followupFinalizeAdmitted?: boolean;
}, runId: string): FollowupFinalizeResult {
  if (fields.staleClaim === true) return { kind: "stale_claim" };
  if (status === 200 && fields.runId === runId && fields.applied === true && fields.followupFinalizeAdmitted === true && fields.status === "running")
    return { kind: "admitted" };
  if (status === 409 && fields.applied === false &&
      (fields.reason === "followup_pending" || fields.reason === "cancel_pending" || fields.reason === "followup_finalize_refused"))
    return { kind: "refused", reason: fields.reason };
  return { kind: "unconfirmed" };
}

/** Issue #5068: fold one `plan_approval_expired` reply into its typed result. Anything this does not
 *  positively recognise is unconfirmed, never a guess in either direction. The terminal message
 *  fence's own 409s (`messages_pending`, `gap_unrecoverable`) keep their reasons. */
function foldPlanApprovalExpiry(status: number, fields: {
  runId?: unknown; applied?: boolean; status?: string; reason?: string; staleClaim?: boolean;
  planApprovalExpired?: boolean; terminalOutcome?: TerminalOutcome;
}, runId: string): PlanApprovalExpiryResult {
  if (fields.staleClaim === true) return { kind: "stale_claim" };
  if (status === 200 && fields.runId === runId && fields.applied === true && fields.planApprovalExpired === true &&
      fields.status === "cancelled" && fields.terminalOutcome === "plan_expiry")
    return { kind: "applied" };
  if (status === 409 && fields.applied === false &&
      (fields.reason === "verdict_pending" || fields.reason === "owner_verdict" ||
       fields.reason === "gate_changed" || fields.reason === "expiry_refused"))
    return { kind: "refused", reason: fields.reason };
  if (status === 409 && (fields.reason === "messages_pending" || fields.reason === "gap_unrecoverable"))
    return { kind: "fence_miss", reason: fields.reason };
  return { kind: "unconfirmed" };
}

/** True when a spend-limit park refusal means the server does not understand the cause: the strict
 *  decode refusal, or a 400 whose body is exactly the generic invalid-state error. */
function isUnsupportedSpendLimitRefusal(error: unknown): boolean {
  if (error instanceof StateDecodeRefusalError) return true;
  if (!(error instanceof RequestError) || error.status !== 400) return false;
  try {
    const decoded: unknown = JSON.parse(error.body);
    return isRecord(decoded) && Object.keys(decoded).length === 1 && typeof decoded.error === "string" && GENERIC_INVALID_STATE_ERRORS.has(decoded.error);
  } catch { return false; }
}

/** Match a small, complete 404 JSON object against exactly the expected keys and values. */
export function isStrict404Body(err: unknown, expected: Readonly<Record<string, string>>): boolean {
  if (!(err instanceof RequestError) || err.status !== 404 || err.body.length > 1024) return false;
  if (!(err.bodyEvidence?.complete === true && err.bodyEvidence.bytes <= 1024)) return false;
  try {
    const body: unknown = JSON.parse(err.body);
    if (typeof body !== "object" || body === null || Array.isArray(body)) return false;
    const rec = body as Record<string, unknown>;
    return Object.keys(rec).length === Object.keys(expected).length &&
      Object.entries(expected).every(([key, value]) => Object.hasOwn(rec, key) && rec[key] === value);
  } catch { return false; }
}

/** Exact current-worker ownership loss; generic route/auth/transport failures are unknown. */
export function isRunOwnershipLost(err: unknown, runId: string): boolean {
  return err instanceof RequestError && err.method === "GET" &&
    err.path === `${WORKER_API_PREFIX}/runs/${runId}/ownership` &&
    isStrict404Body(err, { error: "run not found for this worker" });
}

/** Typed credential deferrals require a RequestError, HTTP 409 and a JSON object with an
 *  exact supported reason. Message text never determines credential state. */
export function codexDeferralReason(err: unknown): "vault_locked" | "account_unavailable" | undefined {
  if (!(err instanceof RequestError) || err.status !== 409) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(err.body);
  } catch {
    return undefined;
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return undefined;
  const reason = (parsed as { reason?: unknown }).reason;
  return reason === "vault_locked" ? "vault_locked" : reason === "codex_account_unavailable" ? "account_unavailable" : undefined;
}

/** Refresh retry decisions use only fixed classifications, never response text in diagnostics. */
export function codexRefreshFailure(err: unknown): "ambiguous" | "contended" | "unavailable" | "cancelled" | "refused" {
  if (err instanceof CodexRequestFailure) {
    return err.kind === "parent_abort" ? "cancelled" : err.kind === "transport" || err.kind === "http_timeout" ? "ambiguous" : "refused";
  }
  if (!(err instanceof RequestError)) return "refused";
  if (err.status === 500 || err.status === 502 || err.status === 504) return "ambiguous";
  if (err.status !== 409) return "refused";
  let body: unknown;
  try { body = JSON.parse(err.body); } catch { return "refused"; }
  if (typeof body !== "object" || body === null || Array.isArray(body)) return "refused";
  const record = body as Record<string, unknown>;
  if (Object.keys(record).length === 1 && record.error === "codex refresh is contended; retry") return "contended";
  // The API returns these fixed unavailable errors without a reason field.
  if (Object.keys(record).length === 1 && (
    record.error === "codex credential is not available" || record.error === "codex refresh is unavailable"
  )) return "unavailable";
  return "refused";
}

// ── PRD #1798 D9: typed errors for the pr-description routes ─────────────────────────────────
// Each HTTP error extends RequestError (status + truncated body stay readable, and isTransient
// still treats the 429 as transient), so a caller can branch on the class without parsing the
// body. The status map is api/internal/handler/worker_pr_description.go's writePrDescriptionError.

/** The 409 `reason` codes writePrDescriptionError sends, verbatim. */
const PR_DESC_CONFLICT_REASONS = [
  "stale_claim",
  "lock_conflict",
  "version_conflict",
  "too_many_versions",
  "run_terminal",
  "repo_required",
] as const;
export type PrDescriptionConflictReason = (typeof PR_DESC_CONFLICT_REASONS)[number];

/** HTTP 409 from a pr-description route with a known `reason`: stale_claim (the claim generation
 *  is not live), lock_conflict (the ack lost the lock_version compare-and-swap), version_conflict
 *  (the version cannot take this transition, or the PR named is not the run's own),
 *  too_many_versions (the stage cap), run_terminal, repo_required. A 409 without a known reason
 *  stays a plain {@link RequestError}. */
export class PrDescriptionConflict extends RequestError {
  constructor(
    base: RequestError,
    readonly reason: PrDescriptionConflictReason,
  ) {
    super(base.method, base.path, base.status, base.body);
    this.name = "PrDescriptionConflict";
  }
}

/** Upper bound on {@link PrDescriptionRateLimited.retryAfterMs}: a caller that sleeps on it
 *  must not be parked for hours (or on Infinity) by a hostile or broken `Retry-After`. */
const PR_DESC_MAX_RETRY_AFTER_MS = 60_000;

/** Bound on one whole job-input download (PRD #1909): the api caps a file at 25 MiB by default. */
const JOB_FILE_DOWNLOAD_TIMEOUT_MS = 300_000;
/** Issue #4628: bounds one fresh resume bundle download (the capture is at most 64 MiB). */
const FRESH_RESUME_BUNDLE_TIMEOUT_MS = 300_000;
/** Default per-request timeout of an output-file upload (the runner passes a size-scaled one). */
const JOB_FILE_UPLOAD_TIMEOUT_MS = 300_000;

/** HTTP 429 from a pr-description route. Only the stage route carries its own limiter (the
 *  per-worker bucket it shares with proposals and findings), but a 429 on any of the four routes
 *  maps here. `retryAfterMs` is the server's `Retry-After` (whole seconds) when it sent a
 *  parseable one, clamped to {@link PR_DESC_MAX_RETRY_AFTER_MS}. */
export class PrDescriptionRateLimited extends RequestError {
  constructor(
    base: RequestError,
    readonly retryAfterMs: number | undefined,
  ) {
    super(base.method, base.path, base.status, base.body);
    this.name = "PrDescriptionRateLimited";
  }
}

/** HTTP 400 from a pr-description route: an invalid body, an over-cap raw field, a bad enum, sha,
 *  size or target branch. Not retryable: the same request fails the same way. */
export class PrDescriptionInvalid extends RequestError {
  constructor(base: RequestError) {
    super(base.method, base.path, base.status, base.body);
    this.name = "PrDescriptionInvalid";
  }
}

/** HTTP 404 from a pr-description route: the run is not held by this worker, or the named version
 *  is not this run's. */
export class PrDescriptionNotFound extends RequestError {
  constructor(base: RequestError) {
    super(base.method, base.path, base.status, base.body);
    this.name = "PrDescriptionNotFound";
  }
}

/** A 2xx pr-description response whose body does not match the api's shape. NOT a RequestError
 *  and NOT transient ({@link isTransient} returns false for it): the api answered and applied the
 *  request, so a blind retry of a stage would create a second version. The message names the
 *  route only; the body (untrusted text) is not carried. */
export class PrDescriptionMalformedResponse extends Error {
  constructor(
    readonly path: string,
    readonly op: "stage" | "bind" | "lookup" | "ack",
  ) {
    super(`POST ${path} returned a malformed pr-description ${op} response`);
    this.name = "PrDescriptionMalformedResponse";
  }
}

function conflictReason(body: string): PrDescriptionConflictReason | undefined {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return undefined;
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return undefined;
  const reason = (parsed as { reason?: unknown }).reason;
  return (PR_DESC_CONFLICT_REASONS as readonly unknown[]).includes(reason)
    ? (reason as PrDescriptionConflictReason)
    : undefined;
}

/** Map a pr-description route's error response to its typed error. Any other status (5xx, 401,
 *  413, ...) stays the plain RequestError. */
function prDescriptionError(err: RequestError, retryAfter: string | null): RequestError {
  switch (err.status) {
    case 400:
      return new PrDescriptionInvalid(err);
    case 404:
      return new PrDescriptionNotFound(err);
    case 409: {
      const reason = conflictReason(err.body);
      return reason === undefined ? err : new PrDescriptionConflict(err, reason);
    }
    case 429: {
      const secs = retryAfter !== null && /^\d+$/.test(retryAfter.trim()) ? Number(retryAfter.trim()) : undefined;
      return new PrDescriptionRateLimited(
        err,
        secs === undefined ? undefined : Math.min(secs * 1000, PR_DESC_MAX_RETRY_AFTER_MS),
      );
    }
    default:
      return err;
  }
}

// ── Sanitized PR-description fields (PRD #1798 D7) ──────────────────────────────────────────
// The mint token: a module-private symbol, so only code in THIS file can construct the class
// below (the constructor refuses any other value at runtime, and its parameter type,
// `typeof MINT`, is a unique symbol no other module can name or produce).
const MINT: unique symbol = Symbol("SanitizedPrDescriptionFields.mint");

/**
 * SANITIZED fields: the api-returned text of a staged version, the only text the renderer may
 * publish (D7). Instances are created only by WorkerClient's response decoders below (stage /
 * bind / lookup / ack, and claimRun's pr_description), from JSON that passed the shape check;
 * each instance and its arrays are frozen. JSON.stringify yields the plain fields; toRaw() gives
 * a mutable {@link RawPrDescriptionFields} copy for a refresh re-stage.
 *
 * Nominal, not structural: the ECMAScript #private field makes the class type assignable only
 * from a real instance, so raw fields, `{ ...sanitized }` and `{ ...sanitized, summary: raw.summary }`
 * (or `...raw`) are compile errors in a sanitized slot (test/client-pr-description.test.ts pins
 * each with @ts-expect-error).
 *
 * What the compiler does NOT catch, measured by that test file: `Object.assign({}, sanitized,
 * raw)` compiles into a sanitized slot, because its declared return type is the intersection
 * `{} & SanitizedPrDescriptionFields & Raw`, and an intersection is assignable to each member;
 * and an `any` (an untyped `JSON.parse`, an `as any`) assigned to the slot compiles too. Neither
 * produces an instance at runtime, and {@link SanitizedPrDescriptionFields.is} (an unforgeable
 * #private brand check, not `instanceof`) returns false for both. `structuredClone(sanitized)` and
 * `new Proxy(sanitized, handler)` compile into a sanitized slot with no cast at all (both are
 * declared to return their argument's type), yet the clone is a plain object and the proxy has
 * no #private slot, so `is()` is false for each. (A proxy cannot report different text for the
 * frozen data members: the Proxy invariants make such a `get` throw, as the test file pins.)
 * And a MAPPED type over the class (`Readonly<SanitizedPrDescriptionFields>`, `Pick<...>`) drops
 * the #private brand: it is structural, so `Pick` of the data members accepts raw fields and
 * `Readonly<>` accepts raw fields plus a `toRaw` function. So a renderer parameter is typed exactly `SanitizedPrDescriptionFields`
 * (never a mapped type of it), its fields come ONLY from a DTO a WorkerClient pr-description call
 * or claimRun returned, never from a value the caller assembled, and the renderer calls
 * {@link SanitizedPrDescriptionFields.is} at runtime before writing.
 */
export class SanitizedPrDescriptionFields {
  readonly summary: string;
  readonly changes: readonly string[];
  readonly scope_notes: readonly Readonly<PrDescriptionScopeNote>[];
  readonly review_pointers: readonly string[];
  readonly verification: readonly Readonly<PrDescriptionVerification>[];
  readonly diagram?: Readonly<Omit<PrDescriptionDiagram, "nodes" | "edges">> & {
    readonly nodes: readonly Readonly<PrDescriptionDiagram["nodes"][number]>[];
    readonly edges: readonly Readonly<PrDescriptionDiagram["edges"][number]>[];
  };
  readonly #sanitized = true;

  constructor(mint: typeof MINT, fields: RawPrDescriptionFields) {
    if (mint !== MINT) throw new TypeError("SanitizedPrDescriptionFields is created only by the WorkerClient decoders");
    this.summary = fields.summary;
    this.changes = Object.freeze([...fields.changes]);
    this.scope_notes = Object.freeze(fields.scope_notes.map((n) => Object.freeze({ kind: n.kind, text: n.text })));
    this.review_pointers = Object.freeze([...fields.review_pointers]);
    this.verification = Object.freeze(
      fields.verification.map((e) =>
        Object.freeze({ command: e.command, result: e.result, verified_at_sha: e.verified_at_sha }),
      ),
    );
    if (fields.diagram !== undefined) {
      const d = fields.diagram;
      this.diagram = Object.freeze({
        kind: d.kind,
        title: d.title,
        nodes: Object.freeze(d.nodes.map((n) => Object.freeze({ key: n.key, label: n.label }))),
        edges: Object.freeze(d.edges.map((e) => Object.freeze({ from: e.from, to: e.to, label: e.label }))),
      });
    }
    Object.freeze(this);
  }

  /** True only for a real instance (the #private brand check cannot be forged by a prototype). */
  static is(v: unknown): v is SanitizedPrDescriptionFields {
    return typeof v === "object" && v !== null && #sanitized in v && v.#sanitized;
  }

  /** A mutable plain copy, typed RAW: re-staging sends it back through the api's sanitizer. */
  toRaw(): RawPrDescriptionFields {
    return {
      summary: this.summary,
      changes: [...this.changes],
      scope_notes: this.scope_notes.map((n) => ({ kind: n.kind, text: n.text })),
      review_pointers: [...this.review_pointers],
      verification: this.verification.map((e) => ({
        command: e.command,
        result: e.result,
        verified_at_sha: e.verified_at_sha,
      })),
      ...(this.diagram === undefined ? {} : { diagram: {
        kind: this.diagram.kind,
        title: this.diagram.title,
        nodes: this.diagram.nodes.map((n) => ({ key: n.key, label: n.label })),
        edges: this.diagram.edges.map((e) => ({ from: e.from, to: e.to, label: e.label })),
      } }),
    };
  }
}

// Response decoders: the api promises these shapes (non-nil slices in every response); a body that
// does not match is refused rather than cast, because the stage response's sanitized fields are the
// only text the renderer may publish (D7) and a bind/ack state drives the compare-and-swap. Each
// decoder BUILDS a fresh value from the checked keys only, so an unknown key is dropped at every
// level (the version, its fields and their list entries, the size and its buckets): the fields are
// minted as a frozen SanitizedPrDescriptionFields instance and the size is rebuilt frozen. None is exported: minting from arbitrary input stays
// inside this module, on HTTP response bodies only.

/** Optional switch coordinates are retained only when nonempty strings. */
function credentialSwitchSignal(cs: { generation: number; op_id?: unknown; target_secret_id?: unknown }): { generation: number; op_id?: string; target_secret_id?: string } {
  return {
    generation: cs.generation,
    ...(typeof cs.op_id === "string" && cs.op_id !== "" ? { op_id: cs.op_id } : {}),
    ...(typeof cs.target_secret_id === "string" && cs.target_secret_id !== "" ? { target_secret_id: cs.target_secret_id } : {}),
  };
}

function parseJSONRecord(text: string): Record<string, unknown> | undefined {
  try {
    const v: unknown = JSON.parse(text);
    return isRecord(v) ? v : undefined;
  } catch { return undefined; }
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}
const isInt = (v: unknown): v is number => typeof v === "number" && Number.isSafeInteger(v);
const isStrOrNull = (v: unknown): v is string | null => v === null || typeof v === "string";
const isStrArray = (v: unknown): v is string[] => Array.isArray(v) && v.every((x) => typeof x === "string");

function isBucket(v: unknown): boolean {
  return isRecord(v) && isInt(v.added) && isInt(v.deleted);
}

function isSize(v: unknown): v is PrDescriptionSize {
  return (
    isRecord(v) &&
    typeof v.unavailable === "boolean" &&
    isInt(v.files) &&
    ["code", "tests", "docs", "config", "generated", "vendored"].every((b) => isBucket(v[b]))
  );
}

/** Rebuild a checked size from its known keys only (an unknown top-level or bucket key is
 *  dropped), frozen with each bucket, so the decoded DTO never aliases the wire object. */
function decodeSize(v: PrDescriptionSize): PrDescriptionSize {
  const bucket = (b: PrDescriptionSize["code"]) => Object.freeze({ added: b.added, deleted: b.deleted });
  return Object.freeze({
    unavailable: v.unavailable,
    files: v.files,
    code: bucket(v.code),
    tests: bucket(v.tests),
    docs: bucket(v.docs),
    config: bucket(v.config),
    generated: bucket(v.generated),
    vendored: bucket(v.vendored),
  });
}

const diagramKey = /^[a-z0-9_]{1,16}$/;
const diagramLabel = /^[\p{L}\p{N}.,_/+'()-]+(?: [\p{L}\p{N}.,_/+'()-]+)*$/u;

function isDiagramLabel(v: unknown, cap: number, optional: boolean): v is string {
  return typeof v === "string" &&
    (optional && v === "" || (Buffer.byteLength(v, "utf8") <= cap && diagramLabel.test(v)));
}

function isDiagram(v: unknown): v is PrDescriptionDiagram {
  if (!isRecord(v) || (v.kind !== "flow" && v.kind !== "sequence") ||
      !isDiagramLabel(v.title, 80, true) ||
      !Array.isArray(v.nodes) || v.nodes.length < (v.kind === "flow" ? 3 : 2) || v.nodes.length > 12 ||
      !Array.isArray(v.edges) || v.edges.length < 2 || v.edges.length > 20) return false;
  const keys = new Set<string>();
  for (const n of v.nodes) {
    if (!isRecord(n) || typeof n.key !== "string" || !diagramKey.test(n.key) ||
        !isDiagramLabel(n.label, 60, false) || keys.has(n.key)) return false;
    keys.add(n.key);
  }
  return v.edges.every((e) => isRecord(e) && typeof e.from === "string" && typeof e.to === "string" &&
    keys.has(e.from) && keys.has(e.to) && (v.kind !== "flow" || e.from !== e.to) &&
    isDiagramLabel(e.label, 60, true));
}

function decodeFields(v: unknown): SanitizedPrDescriptionFields | undefined {
  const ok =
    isRecord(v) &&
    typeof v.summary === "string" &&
    isStrArray(v.changes) &&
    isStrArray(v.review_pointers) &&
    (v.diagram === undefined || isDiagram(v.diagram)) &&
    Array.isArray(v.scope_notes) &&
    v.scope_notes.every(
      (n) =>
        isRecord(n) &&
        typeof n.text === "string" &&
        ["added", "changed", "dropped", "deferred"].includes(n.kind as string),
    ) &&
    Array.isArray(v.verification) &&
    v.verification.every(
      (e) =>
        isRecord(e) &&
        typeof e.command === "string" &&
        typeof e.verified_at_sha === "string" &&
        (e.result === "pass" || e.result === "fail"),
    );
  // The checks above establish RawPrDescriptionFields' shape; the constructor copies only its keys.
  return ok ? new SanitizedPrDescriptionFields(MINT, v as unknown as RawPrDescriptionFields) : undefined;
}

function decodeVersion(v: unknown): PrDescriptionVersionDTO | undefined {
  if (!isRecord(v)) return undefined;
  const fields = decodeFields(v.fields);
  const { source, state } = v;
  if (
    fields === undefined ||
    typeof v.id !== "string" ||
    typeof v.run_id !== "string" ||
    !isInt(v.claim_generation) ||
    !(v.mr_iid === null || isInt(v.mr_iid)) ||
    !(v.size === null || isSize(v.size)) ||
    typeof v.base_sha !== "string" ||
    typeof v.head_sha !== "string" ||
    typeof v.target_branch !== "string" ||
    (source !== "generated" && source !== "lead_only" && source !== "deterministic_only") ||
    !isStrOrNull(v.rendered_region_sha256) ||
    !(v.region_has_diagram === null || typeof v.region_has_diagram === "boolean") ||
    (state !== "pending" && state !== "published" && state !== "abandoned") ||
    typeof v.created_at !== "string" ||
    !isStrOrNull(v.published_at)
  ) {
    return undefined;
  }
  return {
    id: v.id,
    run_id: v.run_id,
    claim_generation: v.claim_generation,
    mr_iid: v.mr_iid,
    fields,
    size: v.size === null ? null : decodeSize(v.size),
    base_sha: v.base_sha,
    head_sha: v.head_sha,
    target_branch: v.target_branch,
    source,
    rendered_region_sha256: v.rendered_region_sha256,
    region_has_diagram: v.region_has_diagram,
    state,
    created_at: v.created_at,
    published_at: v.published_at,
  };
}

// last_outcome accepts ANY string (forward skew: a newer api's new outcome must not drop the whole
// state; nothing publishes from it). The published version stays strictly checked.
function decodePrState(v: unknown): PrDescriptionState | undefined {
  if (!isRecord(v) || !isInt(v.mr_iid) || !isInt(v.lock_version) || !isStrOrNull(v.last_outcome)) return undefined;
  let published_version: PrDescriptionVersionDTO | null = null;
  if (v.published_version !== null) {
    const pv = decodeVersion(v.published_version);
    if (pv === undefined) return undefined;
    published_version = pv;
  }
  return { mr_iid: v.mr_iid, lock_version: v.lock_version, last_outcome: v.last_outcome, published_version };
}

function decodeStage(v: unknown): PrDescriptionStageResponse | undefined {
  const version = isRecord(v) ? decodeVersion(v.version) : undefined;
  return version === undefined ? undefined : { version };
}

function decodeBind(v: unknown): PrDescriptionBindResponse | undefined {
  if (!isRecord(v)) return undefined;
  const version = decodeVersion(v.version);
  const pr = decodePrState(v.pr);
  return version === undefined || pr === undefined ? undefined : { version, pr };
}

function decodeLookup(v: unknown): PrDescriptionLookupResponse | undefined {
  if (!isRecord(v) || !isStrOrNull(v.matched_version_id)) return undefined;
  const match = v.match;
  if (match !== "published" && match !== "pending" && match !== "none") return undefined;
  let pr: PrDescriptionState | null = null;
  if (v.pr !== null) {
    const decoded = decodePrState(v.pr);
    if (decoded === undefined) return undefined;
    pr = decoded;
  }
  return { match, matched_version_id: v.matched_version_id, pr };
}

function decodeAck(v: unknown): PrDescriptionAckResponse | undefined {
  if (!isRecord(v) || !isStrOrNull(v.recovered_version_id)) return undefined;
  const pr = decodePrState(v.pr);
  return pr === undefined ? undefined : { pr, recovered_version_id: v.recovered_version_id };
}

const sleepReal = (ms: number): Promise<void> =>
  new Promise((resolve) => setTimeout(resolve, ms));

/**
 * Backoff for the "must reach the server" terminal callback (reportState of a
 * completed/failed run). The schedule is N sleeps → N+1 attempts.
 */
export const DEFAULT_TERMINAL_RETRY_SCHEDULE = [1_000, 2_000, 4_000, 8_000, 16_000];

/** Completion-permit transport retry (e2e phase 52 regression). An interlocked run cannot report
 *  `completed` without a permit, and a permit needs a live api, so an api outage at finalize must
 *  WAIT for the api rather than fail the run. Capped exponential backoff, bounded by a total wait
 *  budget sized to a realistic outage; past it the error propagates exactly as before. */
const DEFAULT_PERMIT_RETRY_BUDGET_MS = 10 * 60_000;
const PERMIT_RETRY_BASE_MS = 1_000;
const PERMIT_RETRY_MAX_DELAY_MS = 30_000;

export interface ClientOptions {
  /** Per-instance transport; omitted instances read the current global fetch. */
  fetch?: typeof fetch;
  sleep?: (ms: number) => Promise<void>;
  terminalRetrySchedule?: number[];
  /** Total wall time (requests AND backoff) a completion-permit request may spend retrying
   *  transport failures before it gives up. */
  permitRetryBudgetMs?: number;
  /** Monotonic clock in ms, for the permit retry deadline. Injected by tests. */
  now?: () => number;
  httpTimeoutMs?: number;
  /** Test seam: overrides {@link CHECKPOINT_PUBLISH_TIMEOUT_MS}, the allowance of one checkpoint publish. */
  checkpointPublishTimeoutMs?: number;
  /** Codex external-auth worker→API slice. Kept below app-server's fixed 10s callback
   *  deadline; the API finishes within 7.5s, leaving response-delivery margin. */
  codexHTTPTimeoutMs?: number;
  /** #3124: combined headers+body bound for the optional interrupted-calls read. Injected by tests. */
  interruptedCallsTimeoutMs?: number;
}

export type CodexReleaseExpectation =
  | { authMode: "subscription"; chatgptAccountId: string; minimumGeneration: number }
  | { authMode: "api_key" };

export interface CodexRefreshExpectation {
  authMode: "subscription";
  chatgptAccountId: string;
}

const CODEX_REFRESH_OUTCOMES = new Set<CodexRefreshResponse["outcome"]>([
  "advanced",
  "replayed",
  "reconciled",
]);

/** Secret-free classification: never retain the underlying HTTP error or coordinates. */
export class CodexRequestFailure extends Error {
  constructor(readonly kind: "transport" | "http_timeout" | "parent_abort" | "local" | "response") {
    super(kind === "response" ? "invalid codex credential response" : `codex credential request failed: ${kind}`);
    this.name = "CodexRequestFailure";
  }
}

function codexResponseError(): Error {
  return new CodexRequestFailure("response");
}

function responseRecord(raw: unknown): Record<string, unknown> {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) throw codexResponseError();
  return raw as Record<string, unknown>;
}

function hasExactKeys(record: Record<string, unknown>, expected: readonly string[]): boolean {
  const actual = Object.keys(record).sort();
  const wanted = [...expected].sort();
  return actual.length === wanted.length && actual.every((key, i) => key === wanted[i]);
}

function validGeneration(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

function validRefreshOutcome(value: unknown): value is CodexRefreshResponse["outcome"] {
  return typeof value === "string" && CODEX_REFRESH_OUTCOMES.has(value as CodexRefreshResponse["outcome"]);
}

function validateCodexReleaseResponse(
  raw: unknown,
  expected: CodexReleaseExpectation | { authMode: "subscription" },
): CodexReleaseResponse {
  const body = responseRecord(raw);
  if (expected.authMode === "api_key") {
    if (
      !hasExactKeys(body, ["auth_mode", "access_token"]) ||
      body.auth_mode !== "api_key" ||
      typeof body.access_token !== "string" ||
      body.access_token.length === 0
    ) {
      throw codexResponseError();
    }
    return { auth_mode: "api_key", access_token: body.access_token };
  }

  if ("minimumGeneration" in expected &&
      (!validGeneration(expected.minimumGeneration) || expected.chatgptAccountId.length === 0)) {
    throw codexResponseError();
  }
  if (
    !hasExactKeys(body, [
      "auth_mode",
      "access_token",
      "generation",
      "chatgpt_account_id",
      "chatgpt_plan_type",
    ]) ||
    body.auth_mode !== "subscription" ||
    typeof body.access_token !== "string" ||
    body.access_token.length === 0 ||
    !validGeneration(body.generation) ||
    typeof body.chatgpt_account_id !== "string" ||
    body.chatgpt_account_id.length === 0 ||
    ("minimumGeneration" in expected && (body.generation < expected.minimumGeneration ||
      body.chatgpt_account_id !== expected.chatgptAccountId)) ||
    body.chatgpt_plan_type !== null
  ) {
    throw codexResponseError();
  }
  return {
    auth_mode: "subscription",
    access_token: body.access_token,
    generation: body.generation,
    chatgpt_account_id: body.chatgpt_account_id,
    chatgpt_plan_type: null,
  };
}

function validateCodexRefreshResponse(
  raw: unknown,
  expected: CodexRefreshExpectation,
  observedGeneration: number,
): CodexRefreshResponse {
  const body = responseRecord(raw);
  if (
    !hasExactKeys(body, [
      "auth_mode",
      "access_token",
      "generation",
      "chatgpt_account_id",
      "chatgpt_plan_type",
      "outcome",
    ]) ||
    body.auth_mode !== expected.authMode ||
    typeof body.access_token !== "string" ||
    body.access_token.length === 0 ||
    !validRefreshOutcome(body.outcome) ||
    !validGeneration(body.generation) ||
    body.generation <= observedGeneration ||
    (body.outcome === "advanced" && body.generation !== observedGeneration + 1) ||
    body.chatgpt_account_id !== expected.chatgptAccountId ||
    body.chatgpt_plan_type !== null
  ) {
    throw codexResponseError();
  }
  return {
    auth_mode: "subscription",
    access_token: body.access_token,
    generation: body.generation,
    chatgpt_account_id: body.chatgpt_account_id,
    chatgpt_plan_type: null,
    outcome: body.outcome,
  };
}

/** Response of the MR-thread reply write (PRD #700 M4). `replied` is true when the
 *  driver posted the reply. */
export interface ReplyMRThreadDTO {
  replied: boolean;
}

/** Response of the MR-thread resolve write (PRD #700 M4). `resolved` is true when the
 *  driver resolved the thread; false is the tolerated Forgejo no-op (the forge has no
 *  resolvable-thread concept, so the reply stands alone — reply-only is the documented
 *  Forgejo contract). */
export interface ResolveMRThreadDTO {
  resolved: boolean;
}

/** A completion permit as the worker sees it (PRD #1226 M4, D5), mapped from the wire
 *  CompletionPermitResponse.permit. Carries no secret and no forge coordinate. */
export interface CompletionPermit {
  id: string;
  contractRevision: number;
  branch: string;
  head: string;
  issuedAt: string;
  findingIds: string[];
  completionScope?: ClaimConfig["completion_scope"];
  /** PRD #1230 M4: strictly decoded; absent is legacy. */
  completionPending?: CompletionPending;
  /** The permit carried a completion_pending value that failed the strict decode (fail closed). */
  completionPendingMalformed?: true;
}

/** The completion-permit endpoint's decision (PRD #1226 M4, D5), mapped from
 *  CompletionPermitResponse. `granted` true carries `permit`; `granted` false carries a
 *  `denyReason` from the server taxonomy (and `unmet` for missing_milestones). Every
 *  denial is NON-TERMINAL — the run keeps its status and the caller acts on the reason. */
export interface CompletionPermitResult {
  granted: boolean;
  denyReason?: string;
  unmet?: string[];
  permit?: CompletionPermit;
}

function isDindUUID(value: unknown): value is string {
  return typeof value === "string" && value.length === 36 && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}

function decodeDindMaintenance(value: unknown): DindMaintenance | null | undefined {
  if (value === null) return null;
  if (!isRecord(value)) return undefined;
  const boundedIdentity = (v: unknown): v is string => typeof v === "string" && v.length > 0 && v.length <= 128;
  if (!isDindUUID(value.id) || !isDindUUID(value.register_nonce) ||
      !boundedIdentity(value.nonce) || !boundedIdentity(value.deployment_uid) || !boundedIdentity(value.pvc_uid) ||
      typeof value.fenced !== "boolean" || typeof value.ready_ack !== "boolean") return undefined;
  switch (value.phase) {
    case "requested": case "ready": case "stopping": case "recycling": case "complete": case "cancelled":
      break;
    default:
      return undefined;
  }
  if (value.reason !== undefined && value.reason !== "below_threshold" && value.reason !== "recycle_disabled") return undefined;
  return {
    id: value.id, nonce: value.nonce, phase: value.phase,
    deployment_uid: value.deployment_uid, pvc_uid: value.pvc_uid,
    register_nonce: value.register_nonce, fenced: value.fenced, ready_ack: value.ready_ack,
    ...(value.reason === undefined ? {} : { reason: value.reason }),
  };
}

/** Strict, bounded decode of the heartbeat member `hibernation_cache_prune` (PRD #4206): null and an
 *  absent member are "no attempt"; anything malformed is undefined (unknown, never a release). */
function decodeHibernationCachePrune(value: unknown, present: boolean): HibernationCachePrune | null | undefined {
  if (value === null || !present) return null;
  if (!isRecord(value)) return undefined;
  const nonce = value.register_nonce;
  const seq = value.reconcile_seq;
  if (!isDindUUID(value.op_id) || typeof nonce !== "string" || nonce.length === 0 || nonce.length > 128 ||
      typeof value.cancel_requested !== "boolean" ||
      typeof seq !== "number" || !Number.isSafeInteger(seq) || seq < 0 || seq > 2_147_483_647) return undefined;
  switch (value.phase) {
    case "requested": case "started": case "unknown": case "settled":
      break;
    default:
      return undefined;
  }
  return { op_id: value.op_id, register_nonce: nonce, phase: value.phase,
    cancel_requested: value.cancel_requested, reconcile_seq: seq };
}

function validDindSample(sample: DindMeterSample | null | undefined): sample is DindMeterSample {
  if (!sample || ![sample.epochS, sample.bytesUsed, sample.bytesTotal, sample.inodesUsed, sample.inodesTotal]
    .every((v) => Number.isSafeInteger(v) && v >= 0)) return false;
  const sampledMs = sample.epochS * 1000;
  const ageMs = Date.now() - sampledMs;
  return Number.isSafeInteger(sampledMs) && ageMs >= 0 && ageMs <= 45_000 &&
    sample.bytesTotal > 0 && sample.bytesUsed <= sample.bytesTotal &&
    sample.inodesTotal > 0 && sample.inodesUsed <= sample.inodesTotal;
}

function memoryError(): Error { return new Error("memory intervention unavailable or invalid"); }
function memoryObject(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw memoryError();
  return value as Record<string, unknown>;
}
function memoryUUID(value: unknown): value is string {
  return typeof value === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value)
    && value !== "00000000-0000-0000-0000-000000000000";
}
function memoryNonce(value: unknown): value is string {
  return typeof value === "string" && value.length > 0 && Buffer.byteLength(value) <= 128;
}
function memoryNatural(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}
function memoryBinding(value: unknown): MemoryBinding {
  const b = memoryObject(value);
  if (!memoryUUID(b.run_id) || !memoryUUID(b.worker_id) || !memoryUUID(b.intervention_id)
    || !memoryNonce(b.register_nonce) || !memoryNatural(b.claim_generation) || b.claim_generation === 0
    || !memoryNatural(b.memory_episode)) throw memoryError();
  return { run_id: b.run_id, worker_id: b.worker_id, intervention_id: b.intervention_id,
    register_nonce: b.register_nonce, claim_generation: b.claim_generation, memory_episode: b.memory_episode };
}
function memoryPolicy(value: unknown): MemoryPolicy {
  const p = memoryObject(value);
  if (p.version !== 1 || !memoryNatural(p.max_interventions) || p.max_interventions < 1 || p.max_interventions > 9999) throw memoryError();
  return { version: 1, max_interventions: p.max_interventions };
}
function validateClaimMemory(value: unknown): void {
  if (!isRecord(value) || !["memory_episode", "memory_intervention_count", "memory_policy"].some((field) => field in value)) return;
  if (!memoryNatural(value.memory_episode) || !memoryNatural(value.memory_intervention_count)
    || value.memory_intervention_count > 9999) throw memoryError();
  if (value.memory_policy !== null) {
    const policy = memoryPolicy(value.memory_policy);
    if (value.memory_intervention_count > policy.max_interventions) throw memoryError();
    value.memory_policy = policy;
  }
}

/** issue #3639: the exact bytes of a body that is already serialized; `fetchRaw` sends them unchanged. */
class RawJsonBody {
  constructor(readonly text: string) {}
}

const guardedEvalJsonPath = /^\/api\/worker\/runs\/([a-f0-9-]+)\/(?:messages|usage|state|lead-config)$/i;

/**
 * issue #3639: a present, well-formed `memory_park_reference` stays; a malformed one is removed (with a warning that
 * never echoes the value). Removal is safe for every consumer: an absent reference never creates or consumes a
 * receipt, and the runner treats a pending own-park entry without a reference as unproven.
 */
function dropMalformedMemoryParkReference(claim: unknown, log: Pick<Logger, "warn">): void {
  if (!isRecord(claim) || !("memory_park_reference" in claim)) return;
  const r = claim.memory_park_reference;
  const ok = isRecord(r) && Object.keys(r).length === 5 &&
    memoryNatural(r.claim_generation) && r.claim_generation > 0 && memoryNatural(r.memory_episode) &&
    memoryUUID(r.worker_id) && memoryNonce(r.register_nonce) &&
    typeof r.settlement_sha256 === "string" && /^[0-9a-f]{64}$/.test(r.settlement_sha256);
  if (ok) return;
  delete claim.memory_park_reference;
  log.warn("claim memory_park_reference is malformed; ignoring it", { run_id: claim.run_id });
}

function memoryOutcome(value: unknown): value is MemoryOutcome {
  return value === "no_signal" || value === "unknown" || value === "confirmed_drained";
}
function decodeMemoryReservation(value: unknown, request: MemoryReservationRequest | MemoryOutcomeRequest): MemoryReservation {
  const obj = memoryObject(value);
  const binding = memoryBinding(obj);
  for (const field of ["run_id", "worker_id", "intervention_id", "register_nonce", "claim_generation", "memory_episode"] as const) {
    if (binding[field] !== request[field]) throw memoryError();
  }
  const policy = memoryPolicy(obj.policy);
  if ("policy" in request && (policy.version !== request.policy.version || policy.max_interventions !== request.policy.max_interventions)) throw memoryError();
  const allowance = memoryObject(obj.allowance);
  const { limit, used, remaining } = allowance;
  if (!memoryNatural(limit) || limit !== policy.max_interventions || !memoryNatural(used) || used > limit
    || !memoryNatural(remaining) || remaining !== limit - used
    || typeof obj.admitted !== "boolean" || typeof obj.authorizing !== "boolean"
    || (obj.outcome !== undefined && !memoryOutcome(obj.outcome))
    || (obj.admitted && used === 0) || (!obj.admitted && used !== limit)
    || (obj.authorizing && (!obj.admitted || obj.outcome !== undefined))
    || ("outcome" in request && (obj.outcome !== request.outcome || obj.authorizing))) throw memoryError();
  return { ...binding, policy, allowance: { limit, used, remaining }, admitted: obj.admitted,
    authorizing: obj.authorizing, ...(obj.outcome === undefined ? {} : { outcome: obj.outcome }) };
}

/** Producer discovery facts only. repo_id is server settlement identity, not local repo proof. */
export type TerminalMaintenanceHoldObservation =
  | { ok: true; hold: Readonly<RecoveryExactHold>; token: Readonly<object> }
  | { ok: false; reason: "invalid_request" | "registration_changed" | "unsupported" | "invalid_inventory" | "ambiguous_hold" | "invalid_exact_hold" | "unavailable" };

// Keep producer UUID admission exact without changing legacy recovery readers.
function maintenanceUUID(value: unknown): value is string {
  return terminalUUID(value) && value.length === 36;
}

function validMaintenanceHoldRow(value: unknown, runId: string, worker: string): value is Record<string, unknown> {
  if (!isRecord(value) || !maintenanceUUID(value.hold_id) || !terminalGeneration(value.generation) ||
      value.generation <= 0 || typeof value.inventory_guarded !== "boolean" ||
      typeof value.has_available_capture !== "boolean" ||
      (value.capture_state !== undefined && (typeof value.capture_state !== "string" ||
        !["", "preparing", "uploading", "available", "needs_action", "expired", "discarded"].includes(value.capture_state))) ||
      (value.completed_publication_reason !== undefined && decodeCompletedPublicationReason(value.completed_publication_reason) === undefined))
    return false;
  if (value.completed_publication_receipt !== undefined) {
    const receipt = value.completed_publication_receipt;
    if (!isRecord(receipt) ||
        !["hold_id", "run_id", "worker_id", "repo_id", "owner_id", "connection_id"].every(key => maintenanceUUID(receipt[key])) ||
        !validExactClosedProof({ ...value, run_id: runId, original_worker_id: worker, repo_id: receipt.repo_id,
          state: "released", release_evidence: "completed_publication",
          final_receipt: { kind: "completed_publication", coverage_digest: "" } })) return false;
  }
  return true;
}

const COMPLETION_HOLDS_MAX_BYTES = 1024 * 1024;
const COMPLETION_HOLDS_MAX_ITEMS = 1024;
const COMPLETION_BINDINGS_MAX = 4096;
const COMPLETION_OBSERVATIONS_MAX = 2048;

type CompletionTicket = { incarnation: number; runId?: string; exclusions: Set<string> };
type CompletionReservation = { live: boolean; tickets: Set<CompletionTicket> };

/** issue #3181: the registration feature that lets a worker hold a credential switch it cannot settle. */
export const CREDENTIAL_SWITCH_HOLD_FEATURE = "credential_switch_hold";
/** Issue #4201: the api serves the in-place credential switch apply route and op-fenced reports. */
const CREDENTIAL_SWITCH_APPLY_FEATURE = "credential_switch_apply_v1";
const CODEX_CREDENTIAL_SWITCH_APPLY_FEATURE = "codex_credential_switch_apply_v1";
const CODEX_SWITCH_STOPPED_FEATURE = "codex_switch_stopped_v1";
const CODEX_CREDENTIAL_SWITCH_CAPABILITY = "codex_credential_switch_v1";
/** Issue #4201: the protocol capability a worker advertises to use the in-place apply route. */
const CREDENTIAL_SWITCH_IN_PLACE_CAPABILITY = "credential_switch_in_place_v1";

/** Issue #4201: the state report for an apply whose outcome the worker cannot establish. */
const CREDENTIAL_SWITCH_UNCERTAIN_STATE = "credential_switch_uncertain";

export interface CredentialSwitchApplyRequest {
  claimGeneration: number;
  registerNonce: string;
  opId: string;
  oldCumulative?: unknown;
}

export interface CodexSwitchPreflightRequest extends CredentialSwitchApplyRequest {
  targetSecretId: string;
}

/** Server's current coordinates; ready is an observation, never apply authority. */
export type CodexSwitchPreflightResult =
  | { kind: "ready"; expectedEpoch: number; claimGeneration: number; registerNonce: string; opId: string }
  | { kind: "superseded" | "fenced"; claimGeneration: number; registerNonce: string; opId: string }
  | { kind: "not_applied" | "refused_committed"; reason: string; claimGeneration: number; registerNonce: string; opId: string }
  | { kind: "uncertain"; detail: string };

function decodeSwitchCodex(raw: unknown): ClaimCodexSecrets | undefined {
  if (!isRecord(raw) || typeof raw.access_token !== "string" || raw.access_token.trim() === "" ||
      typeof raw.capability !== "string" || raw.capability.trim() === "") return undefined;
  if (raw.auth_mode === "api_key" && hasExactKeys(raw, ["auth_mode", "access_token", "capability"]))
    return { auth_mode: "api_key", access_token: raw.access_token, capability: raw.capability };
  if (raw.auth_mode === "subscription" &&
      hasExactKeys(raw, ["auth_mode", "access_token", "capability", "generation", "chatgpt_account_id", "chatgpt_plan_type"]) &&
      validGeneration(raw.generation) && typeof raw.chatgpt_account_id === "string" &&
      raw.chatgpt_account_id.trim() !== "" && raw.chatgpt_plan_type === null)
    return { auth_mode: "subscription", access_token: raw.access_token, capability: raw.capability,
      generation: raw.generation, chatgpt_account_id: raw.chatgpt_account_id, chatgpt_plan_type: null };
  return undefined;
}

/** Raw classification of one apply call. Never carries a response body; `detail` is a fixed label. */
export type CredentialSwitchApplyResult =
  | { kind: "applied"; token: string; ordinal: number; messageSeq: number; replay: boolean }
  | { kind: "codex_applied"; codex: ClaimCodexSecrets; capabilityEpoch: number; ordinal: number; messageSeq: number; replay: boolean }
  | { kind: "superseded" }
  | { kind: "fenced" }
  | { kind: "not_applied"; reason: string }
  | { kind: "refused_committed"; reason: string }
  | { kind: "uncertain"; detail: string }
  | { kind: "route_absent" };

const APPLY_TOKEN_MIN_LENGTH = 8;
const APPLY_RESPONSE_MAX_BYTES = 16 * 1024;
const APPLY_REASON_MAX = 128;
/** Issue #3985: the server accepts `clarification_settled` after a human revise's clarification. */
export const CLARIFICATION_REVISION_SETTLEMENT_FEATURE = "clarification_revision_settlement_v1";
/** Issue #4479: the server accepts `followup_finalize` and echoes `followup_park_seq` on the park ACK. */
export const FOLLOWUP_FINALIZE_ADMISSION_FEATURE = "followup_finalize_admission_v1";
/** Issue #5068: the server accepts `plan_approval_expired` and answers cancelled runs with `terminal_outcome`. */
export const PLAN_APPROVAL_EXPIRY_FEATURE = "plan_approval_expiry_v1";

/** Issue #1324: the api accepts NEW publication intents and the typed publication-phase park. */
const PUBLICATION_RESUME_FEATURE = "publication_resume_v1";
/** Issue #1324 M5: the owner-hold reasons the api accepts on a publication-phase report (anything else is a 400). */
const PUBLICATION_HOLD_REASONS: ReadonlySet<string> = new Set([
  "publication_model_required", "publication_source_unavailable", "publication_intent_mismatch",
  "publication_forge_auth_rejected",
]);
/** Issue #4838: the api can park a run transactionally on a forge authentication rejection. */
const PUBLICATION_HOLD_FORGE_AUTH_FEATURE = "publication_hold_forge_auth_v1";

/** Issue #4158: ACKs whose 200 body carried an explicit `applied:false`; the retained handoff's
 *  single send reads this as a refusal (the api's success ack omits the field). */
const EXPLICIT_UNAPPLIED_ACKS = new WeakSet<StateAck>();
/** Issue #4158: ACKs whose 200 body carried an `applied` field that is not a boolean; the retained handoff's strict send
 *  reads this as an unreadable acknowledgement (other callers keep reading it as the field's omission). */
const MALFORMED_APPLIED_ACKS = new WeakSet<StateAck>();

/** Issue #5162: what the `/state` ACK reader saw in the 200 body's `applied` field, for the unjournaled terminal
 *  classifier. `ack.applied` alone cannot say: for a modelled ACK it is `res.status === 200`, so a 200 whose body
 *  carries `applied:false` has `ack.applied === true` plus `explicitUnapplied`, and a 200 whose `applied` is present
 *  but not a boolean has `malformedApplied`. The unmodelled 2xx (`{ applied: true, status: undefined }`) sets neither
 *  and carries no `runId`, so a caller that requires `ack.runId` to equal the requested run rejects it. A 409 never
 *  sets either marker. */
export function stateAckEvidence(ack: StateAck): { explicitUnapplied: boolean; malformedApplied: boolean } {
  return { explicitUnapplied: EXPLICIT_UNAPPLIED_ACKS.has(ack), malformedApplied: MALFORMED_APPLIED_ACKS.has(ack) };
}

/** Transport for the worker→API control plane (PRD §Worker protocol). */
export class WorkerClient {
  private registeredWorkerId: string | undefined;
  private hasExactHoldCapability = false;
  private hasBindinglessHoldCapability = false;
  /** Issue #3142: this registration advertised worker_memory_authority_claim_v1. */
  private hasMemoryAuthorityClaimCapability = false;
  /** Whether this registration advertised claude_provider_v1; a provider claim is refused without it. */
  private hasClaudeProviderCapability = false;
  private hasEvalGradeProviderCapability = false;
  private hasOperatorEvalCapability = false;
  private hasClaudeProviderJudgeCapability = false;
  private hasCodexProviderJudgeCapability = false;
  private hasCodexProviderCheckerCapability = false;
  private hasClaudeProviderCheckerCapability = false;
  private hasClaudeProviderJobCapability = false;
  /** Whether this registration advertised claude_provider_isolated_v1 (PRD #4322 M3); a Claude provider
   *  job claim that is also profile-bound (`isolated_fetch`) is refused without it. */
  private hasClaudeProviderIsolatedCapability = false;
  private hasCodexProviderCapability = false;
  /** Whether this registration advertised provider_model_effort_v1 (issue #5115); a provider claim whose
   *  binding model map carries an `effort` on any entry is refused without it. */
  private hasProviderModelEffortCapability = false;
  private memoryAuthorityLostLogged = false;
  // Provenance survives uncertain registration; only a successful changed identity resets it.
  private completionWorkerId: string | undefined;
  private completionInventoryUnreadable = false;
  // Monotonic negative evidence: collisions conservatively refuse only new identities.
  private readonly ineligibleCompletionClaims = new Uint8Array(64 * 1024);
  private completionIncarnation = 0;
  // Input observations are invalidated at registration entry, including same-ID failures.
  private inputObservationEpoch = 0;
  private readonly maintenanceObservations = new WeakMap<object, { worker: string; epoch: number; incarnation: number }>();
  private interruptedEpoch = 0;
  private interruptedIdentity: InterruptedRegistration | undefined;

  get interruptedCallsRegistration(): InterruptedRegistration | undefined { return this.interruptedIdentity; }

  revokeInterruptedCallsAuthority(): void {
    ++this.interruptedEpoch;
    this.interruptedIdentity = undefined;
  }

  async getInterruptedCalls(runId: string, generation: number, identity: InterruptedRegistration, signal: AbortSignal): Promise<InterruptedCalls | undefined> {
    if (this.interruptedIdentity !== identity) return;
    const deadline = AbortSignal.any([signal, AbortSignal.timeout(this.interruptedCallsTimeoutMs)]);
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/interrupted-calls?claim_generation=${generation}`;
    const res = await this.fetchRaw("GET", path, undefined, this.interruptedCallsTimeoutMs, deadline, { "X-Worker-Register-Nonce": identity.nonce });
    if (res.status !== 200) {
      if (ownedResponses.has(res)) await discardResponse(res);
      else void res.body?.cancel().catch(() => undefined);
      return;
    }
    const bytes = await readBoundedBytes(res, 16 * 1024, true, deadline);
    const raw: unknown = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
    MaintenanceBudget.current()?.check();
    deadline.throwIfAborted();
    if (this.interruptedIdentity !== identity) return;
    return decodeInterruptedCalls(raw, runId, generation, identity);
  }
  private completionRetirementIncarnation: Readonly<object> = {};
  // Live and temporarily retired identities each reserve both provenance slots.
  private readonly completionReservations = new Map<string, CompletionReservation>();
  private readonly completionTickets = new Set<CompletionTicket>();
  private readonly receiptIncarnations = new WeakMap<CompletedPublicationReceipt, number>();
  // Authenticated observations only; empty later inventories do not erase an observed identity.
  private readonly completionClaims = new Map<string, { repoId?: string; forgeType?: string; branch?: string; eligible: boolean; guarded: boolean } | null>();
  private readonly completionHolds = new Map<string, string | null>();
  private readonly inventoryGuardedClaims = new Set<string>();
  private readonly settledInventoryGuardedClaims = new Set<string>();

  /** Exact positive server claim evidence survives capability refreshes, until that exact
   *  generation's empty guarded hold was settled by a validated release ACK. The claim stays in
   *  the downgrade and legacy-release guards; only the "custody still pending" answer ends. */
  knowsInventoryGuardedClaim(runId: string, generation: number): boolean {
    const key = `${runId}:${generation}`;
    return this.inventoryGuardedClaims.has(key) && !this.settledInventoryGuardedClaims.has(key);
  }

  /** Record that this exact guarded generation's hold was confirmed released (empty settle). */
  markInventoryGuardedClaimSettled(runId: string, generation: number): void {
    MaintenanceBudget.current()?.check();
    const key = `${runId}:${generation}`;
    if (this.inventoryGuardedClaims.has(key)) this.settledInventoryGuardedClaims.add(key);
  }
  private readonly sleep: (ms: number) => Promise<void>;
  private readonly terminalRetrySchedule: number[];
  private readonly permitRetryBudgetMs: number;
  private readonly now: () => number;
  private readonly httpTimeoutMs: number;
  private readonly checkpointPublishTimeoutValue: number;
  private readonly codexHTTPTimeoutMs: number;
  private readonly interruptedCallsTimeoutMs: number;
  /**
   * API-supported FEATURES, distinct from the image's implemented capabilities.
   * Register replaces this cache; complete readable heartbeat responses up to 1 MiB
   * replace it when they carry an all-string list (including an empty list).
   * A stripped rollback success clears it; later ordinary ticks can rediscover it.
   */
  private serverFeatures = new Set<string>();
  private operationNegotiation = 0;
  private readonly operationFlights = new Map<string, { generation: number; token: symbol; reportingUnavailable?: boolean }>();

  /** The allowance of one checkpoint publish; the runner shares one of this length across its retries. */
  get checkpointPublishTimeoutMs(): number { return this.checkpointPublishTimeoutValue; }
  /** Positive negotiation serial survives feature clearing and worker re-registration. */
  get codexOperationNegotiation(): number { return this.operationNegotiation; }

  retainCodexOperationFlight(runId: string, generation: number): () => void {
    const token = Symbol();
    this.operationFlights.set(runId, { generation, token });
    return () => {
      if (this.operationFlights.get(runId)?.token === token) this.operationFlights.delete(runId);
    };
  }
  private readonly codexAdmission = new Map<string, { generation: number; reporter: CodexAdmissionReporter }>();
  private readonly codexAdmissionClosed = new Map<string, number>();
  private codexAdmissionEpoch = {};

  /** Only an owned subscription claim grants observation authority to advice producers. */
  codexAdmissionReporter(runId: string, generation?: number): CodexAdmissionReporter | undefined {
    const owned = this.codexAdmission.get(runId);
    return owned && owned.generation === generation ? owned.reporter : undefined;
  }

  private markCodexAdmissionClosed(runId: string, generation: number): void {
    this.codexAdmissionClosed.set(runId, Math.max(this.codexAdmissionClosed.get(runId) ?? 0, generation));
    if (this.codexAdmissionClosed.size > 1024) {
      this.codexAdmissionClosed.delete(this.codexAdmissionClosed.keys().next().value!);
      // Claims issued before forgetting a generation cannot restore its authority.
      this.codexAdmissionEpoch = {};
    }
  }

  private retireCodexAdmission(runId: string, expected: { generation: number; reporter: CodexAdmissionReporter } | undefined): void {
    if (!expected || this.codexAdmission.get(runId) !== expected) return;
    expected.reporter.seal(true);
    this.codexAdmission.delete(runId);
    this.markCodexAdmissionClosed(runId, expected.generation);
  }

  private bindCodexAdmission(claim: ClaimResponse, epoch: object): void {
    if (epoch !== this.codexAdmissionEpoch || !this.hasFeature("codex_account_admission_signal_v1") || !claim || !terminalUUID(claim.run_id) || !Number.isSafeInteger(claim.claim_generation) ||
        (claim.claim_generation ?? 0) <= 0) return;
    const runId = claim.run_id;
    const generation = claim.claim_generation!;
    const prior = this.codexAdmission.get(runId);
    if ((this.codexAdmissionClosed.get(runId) ?? 0) >= generation || (prior && prior.generation > generation)) return;
    let eligible = claim.kind !== "job" && claim.kind !== "chat";
    try {
      const selected = selectCodexBinding(claim.secrets);
      eligible &&= selected.kind === "codex" && selected.binding.authMode === "subscription";
    } catch { eligible = false; }
    if (!eligible) {
      this.retireCodexAdmission(runId, prior);
      this.markCodexAdmissionClosed(runId, generation);
      return;
    }
    if (prior?.generation === generation) return;
    if (!prior && this.codexAdmission.size >= 1024) {
      // Refusals also fence older requests still in flight when capacity opens.
      this.markCodexAdmissionClosed(runId, generation);
      return;
    }
    this.retireCodexAdmission(runId, prior);
    const reporter = new CodexAdmissionReporter(generation,
      () => this.hasFeature("codex_account_admission_signal_v1"),
      async (body, signal) => {
        // Dedicated transport; no state retries, error bodies or Retry-After parsing.
        const response = await (this.transport ?? fetch)(
          this.baseUrl + WORKER_API_PREFIX + "/runs/" + encodeURIComponent(runId) + "/codex/admission-signal",
          { method: "POST", headers: { Authorization: "Bearer " + this.token,
            "Content-Type": "application/json", "X-Client-Version": this.version },
            body: JSON.stringify(body), signal });
        if ([401, 403, 404].includes(response.status)) this.retireCodexAdmission(runId, owned);
        void response.body?.cancel().catch(() => {});
        return response.status;
      });
    const owned = { generation, reporter };
    this.codexAdmission.set(runId, owned);
  }

  private sealCodexAdmission(path: string, body: unknown): void {
    const match = /^\/api\/worker\/runs\/([^/]+)\/(state|cross-check-verdict|wall-park|iteration-park|pause|completion\/hold|base-attestation-hold|completion\/attempt|archives\/release)$/.exec(path);
    if (!match || !isRecord(body)) return;
    const runId = decodeURIComponent(match[1]!);
    const owned = this.codexAdmission.get(runId);
    if (!owned || (body.claim_generation ?? body.generation) !== owned.generation) return;
    const endpoint = match[2];
    const close = endpoint === "state"
      ? !["running", "awaiting_approval"].includes(String(body.status))
      : endpoint === "completion/attempt" ? false
      : endpoint === "pause" ? false : true;
    if (close) this.retireCodexAdmission(runId, owned);
    else owned.reporter.seal();
  }
  private memoryRegistrationRevision = 0;
  private memoryIncarnationValue: MemoryIncarnation | undefined;
  private memoryInvalidationListener: (() => void) | undefined;

  get memoryIncarnation(): MemoryIncarnation | undefined { return this.memoryIncarnationValue; }

  /** One worker guard owns this subscription; unsubscribe on guard disposal. */
  subscribeMemoryInvalidation(listener: () => void): () => void {
    if (this.memoryInvalidationListener) throw new Error("memory listener already installed");
    this.memoryInvalidationListener = listener;
    return () => {
      if (this.memoryInvalidationListener === listener) this.memoryInvalidationListener = undefined;
    };
  }

  /** Fence pending registration completions as well as already captured permits. */
  revokeMemoryAuthority(): void {
    this.revokeInterruptedCallsAuthority();
    this.revokeMemoryOnlyAuthority();
  }

  private revokeMemoryOnlyAuthority(): void {
    ++this.memoryRegistrationRevision;
    this.invalidateMemoryIncarnation();
  }

  private invalidateMemoryIncarnation(): void {
    this.memoryIncarnationValue = undefined;
    this.memoryInvalidationListener?.();
  }

  async reserveMemoryIntervention(request: MemoryReservationRequest, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<MemoryReservation> {
    const binding = memoryBinding(request);
    const policy = memoryPolicy(request.policy);
    return this.memoryRequest("reserve", { ...binding, policy }, signal, timeoutMs);
  }

  async reportMemoryInterventionOutcome(request: MemoryOutcomeRequest, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<MemoryReservation> {
    const binding = memoryBinding(request);
    if (!memoryOutcome(request.outcome)) throw memoryError();
    return this.memoryRequest("outcome", { ...binding, outcome: request.outcome }, signal, timeoutMs);
  }

  /**
   * issue #3639: post the exact bytes of a settled memory-park record (`serializeMemoryPark` of the journal form) to
   * `/memory/settlement`. Resolves only on a 2xx whose `settlement_sha256` equals the sha256 of the posted bytes;
   * every other outcome throws (a {@link RequestError} for an HTTP refusal, so the caller can tell a transient status
   * from a definite one). The caller decides retries; this makes exactly one request and keeps no state.
   */
  async reportMemoryParkSettlement(runId: string, bytes: string, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<void> {
    if (!this.hasFeature("memory_park_settlement_v1") || !memoryUUID(runId) || !Number.isInteger(timeoutMs) ||
        timeoutMs <= 0 || timeoutMs > 2147483647) throw memoryError();
    const raw = await this.postJSON(`${WORKER_API_PREFIX}/runs/${runId}/memory/settlement`, new RawJsonBody(bytes),
      timeoutMs, signal, 4096);
    if (!isRecord(raw) || raw.settlement_sha256 !== createHash("sha256").update(bytes, "utf8").digest("hex")) {
      throw new MemorySettlementResponseError();
    }
  }

  private async memoryRequest(kind: "reserve" | "outcome", body: MemoryReservationRequest | MemoryOutcomeRequest, signal: AbortSignal | undefined, timeoutMs: number): Promise<MemoryReservation> {
    if (!this.hasFeature("worker_memory_pressure_v1") || !Number.isInteger(timeoutMs) || timeoutMs <= 0 || timeoutMs > 2147483647) throw memoryError();
    try {
      const raw = await this.postJSON(`${WORKER_API_PREFIX}/runs/${body.run_id}/memory/${kind}`, body, timeoutMs, signal, 64 * 1024);
      return decodeMemoryReservation(raw, body);
    } catch {
      // Neither server error bodies nor malformed response text escape this seam.
      throw memoryError();
    }
  }

  /**
   * Whether this image advertised the `credential_switch_v1` protocol capability at
   * register (PRD #1247 fix round). A capability worker's runs are fenced server-side,
   * so it stamps `claim_generation` OPTIMISTICALLY — independent of the negotiated
   * `claim_generation_fence` feature, which a one-shot register may have missed under
   * rollout skew. Captured from `register()`'s `protocolCapabilities` argument; false
   * until (and unless) a register advertises it, so a non-capability worker keeps the
   * feature gate. Never cleared by the strict-decode fallback (a capability worker stays
   * optimistic so the next request self-recovers once the api rolls forward).
   */
  private hasCredentialSwitchCapability = false;
  /** Issue #4201: whether THIS registration advertised credential_switch_in_place_v1. */
  private hasInPlaceCredentialSwitchCapability = false;
  private hasCodexCredentialSwitchCapability = false;
  private hasCodexSwitchStoppedCapability = false;
  /** Issue #3859: set when this registration's api proved (strict-decode 400) it cannot decode
   *  `registration_evidence`. Sticky until the next register(); a heartbeat feature refresh does
   *  not reopen it, which is why it is not simply dropFeature(). */
  private registrationEvidenceDropped = false;
  private readonly witnessedRunning = new Map<string, RunRegistrationEvidence>();
  /** Issue #4257: same shape for `checkpoint_publication`; sticky until the next register(). */
  private checkpointPublicationDropped = false;
  /** Issue #4918: same shape for the retained-park evidence fields (`recovery_detail_reason`,
   *  `recovery_detail_finding`); sticky until the next register(). */
  private retainedEvidenceDropped = false;

  /**
   * The per-registration nonce the api minted on the last successful register (PRD #1390
   * M2a), captured beside `serverFeatures`. The client stamps it onto every ActiveSnapshot
   * it SENDS (heartbeat + claim), so the api can trust the snapshot's epoch across a worker
   * OR api restart. Undefined when the original register response omitted it; heartbeat
   * responses never rotate or repair it. NOT cleared by the strict-decode fallback — clearing the feature
   * set already stops the snapshot from being sent, and the nonce is re-minted on the next
   * register (process restart) regardless.
   */
  private registerNonce: string | undefined;

  /** Defensive copy of the successful register's original implemented report and fixed limits. */
  private registrationReport: Omit<NonNullable<HeartbeatRequest["protocol_refresh"]>, "register_nonce"> | undefined;

  private latestDindMaintenanceValue: DindMaintenance | null | undefined;
  private latestHibernationInventoryValue: HibernationInventoryMember | null | undefined;
  private hibernationExclusionReceipt?: { report: HibernationExclusionReport; opId: string; held: boolean };

  /** Exact-input receipt: another concurrent heartbeat must not acknowledge this report.
   *  A lost receipt can cause a harmless resend; an omitted/stripped report never gets one. */
  hibernationExclusionDelivered(report: HibernationExclusionReport): boolean {
    const receipt = this.hibernationExclusionReceipt;
    return receipt?.report === report && receipt.opId === report.op_id && receipt.held === report.held;
  }

  /** Latest heartbeat's `hibernation_inventory` (PRD #4208): null = none, undefined = unknown or malformed. */
  get latestHibernationInventory(): HibernationInventoryMember | null | undefined {
    return this.latestHibernationInventoryValue;
  }

  /** The current registration's nonce (the original register response), or undefined before register. */
  currentRegisterNonce(): string | undefined {
    return this.registerNonce;
  }

  /** PRD #4208: report the inventory, or one of its refusal statuses. Needs `hibernation_inventory_v1`. */
  async postHibernationInventory(body: HibernationInventoryBody, signal?: AbortSignal): Promise<void> {
    if (!this.hasFeature("hibernation_inventory_v1")) throw new Error("hibernation inventory feature unavailable");
    await this.postJSON(`${WORKER_API_PREFIX}/hibernation/inventory`, body, this.httpTimeoutMs, signal, 64 * 1024);
  }

  /** PRD #4208: the shutdown-time exclusion proof. A short bounded post; the caller sends nothing on failure. */
  async postHibernationExclusionFinal(
    body: ExclusionFinalRequest, opts: { timeoutMs?: number; signal?: AbortSignal } = {},
  ): Promise<void> {
    if (!this.hasFeature("hibernation_inventory_v1")) throw new Error("hibernation inventory feature unavailable");
    await this.postJSON(`${WORKER_API_PREFIX}/hibernation/exclusion-final`, body,
      opts.timeoutMs ?? this.httpTimeoutMs, opts.signal, 64 * 1024);
  }

  /** Latest heartbeat observation: null means known none; undefined means unknown. */
  get latestDindMaintenance(): DindMaintenance | null | undefined {
    return this.latestDindMaintenanceValue;
  }

  /** PRD #4206: whether this registration advertised `hibernation_cache_prune_v1`; the response
   *  member is decoded and the report sent only then (the api does not echo it as a feature). */
  private hibernationPruneAdvertised = false;
  private latestHibernationCachePruneValue: HibernationCachePrune | null | undefined;
  private hibernationReportOutcomeValue: "none" | "sent" | "dropped" = "none";

  /** Latest heartbeat's hibernation cache prune projection: null is known none, undefined unknown. */
  get latestHibernationCachePrune(): HibernationCachePrune | null | undefined {
    return this.latestHibernationCachePruneValue;
  }

  /** What the latest heartbeat did with the hibernation report it was handed: `sent` (accepted),
   *  `dropped` (the api answered 409; the report was removed and the heartbeat resynced) or `none`
   *  (not included, or the heartbeat failed). */
  get hibernationReportOutcome(): "none" | "sent" | "dropped" {
    return this.hibernationReportOutcomeValue;
  }

  /**
   * PRD #1391 Run B M4: the api's server-side terminal-pending outbox cap
   * (`WORKER_OUTBOX_MAX_PENDING`), captured from register and refreshed by valid ordinary
   * heartbeat adverts before the next snapshot. The registry uses this live quota for
   * pending_overflow and rotation without a worker-side cap mirror. Undefined means cap 0
   * (protect every pending outcome via overflow). Invalid or absent heartbeat quotas and
   * stripped retries retain the last good value; strict-decode fallback does not clear it.
   */
  private workerOutboxMaxPendingValue: number | undefined;

  /** PRD #1391 Run B M4: the latest valid terminal-pending outbox cap, or undefined when the
   *  api has not returned it (older api ⇒ the registry treats it as cap 0). Read by the active-run
   *  registry's `pending_overflow` + rotation. */
  get workerOutboxMaxPending(): number | undefined {
    return this.workerOutboxMaxPendingValue;
  }

  /** PRD #1809 D5: the last valid `disk_pressure_threshold` a heartbeat response carried. */
  private diskPressureThresholdValue: number | undefined;

  /**
   * PRD #1809 D5: the api's recycle threshold (`UZI_DISK_PRESSURE_THRESHOLD`) as the last
   * heartbeat response that carried a valid one reported it: a finite fraction in (0, 1].
   * Undefined until such a response arrives (an older api never sends it; the disk
   * controller then assumes the api default). A later response with the field absent or
   * garbled leaves the last good value in place.
   */
  get diskPressureThreshold(): number | undefined {
    return this.diskPressureThresholdValue;
  }

  /** The advertised features as an array (PRD #1392 D7): the runner reads this to pick a
   *  capability-aware degradation for a pre-clone forge-unreachable park. Backed by
   *  `serverFeatures` so the two views never diverge and a rollback clear empties both. The
   *  setter routes through the same set (a test that skips register can seed it directly). */
  /** Both sides must have negotiated the compact contract; this does not advertise readiness. */
  get supportsScopedPendingClaim(): boolean {
    return this.hasFeature("pending_outcome_scoped_claim_v1") &&
      this.registrationReport?.protocol_capabilities.includes("pending_outcome_scoped_claim_v1") === true;
  }

  get supportsPolicyHold(): boolean {
    return this.hasFeature("provider_policy_hold_v1") &&
      this.registrationReport?.protocol_capabilities.includes("provider_policy_hold_v1") === true;
  }

  get protocolFeatures(): string[] {
    return [...this.serverFeatures];
  }
  set protocolFeatures(v: string[]) {
    this.replaceServerFeatures(v);
  }

  private readonly forgeCloneReports = new Set<AbortController>();

  /**
   * Issue #1324: enroll a run's publication intent, or advance its candidate. ONE request, no internal
   * retry (the caller's bounded retry re-sends the identical idempotent request). Never throws; the result
   * says what is known: `acked` (the api stored it), `refused` (a definite answer that stored nothing, with
   * the machine-readable reason: publication_intent_mismatch, publication_enrollment_retired,
   * publication_resume_disabled, publication_resume_unsupported, publication_kind_unsupported,
   * stale_claim, ...), `unsupported` (a NEW enrollment without the negotiated feature; nothing was sent) or `unknown`
   * (transport failure, timeout, a 429/5xx or an unreadable ack: the request may have been applied).
   */
  async registerPublicationIntent(runId: string, request: PublicationIntentRequest, signal?: AbortSignal): Promise<PublicationIntentResult> {
    // Only a NEW enrollment needs the advertised feature (the api's switch refuses new enrollment alone):
    // an existing enrollment keeps its candidate updates and retirement answers whatever the api advertises.
    if (request.enrollment_seq === undefined && !this.hasFeature(PUBLICATION_RESUME_FEATURE)) return { kind: "unsupported" };
    if (!terminalUUID(runId)) return { kind: "refused", status: 0, reason: "invalid_run_id" };
    let res: Response;
    try {
      res = await this.fetchRaw("POST", WORKER_API_PREFIX + "/runs/" + encodeURIComponent(runId) + "/publication-intent", request, this.httpTimeoutMs, signal);
    } catch (err) {
      return { kind: "unknown", detail: err instanceof Error ? err.message : String(err) };
    }
    let parsed: Record<string, unknown> = {};
    try {
      const raw = await readBoundedBytes(res, PUBLICATION_ACK_MAX_BYTES);
      const value: unknown = JSON.parse(new TextDecoder().decode(raw));
      if (isRecord(value)) parsed = value;
    } catch {
      // An unreadable body is judged by its status below.
    }
    if (res.status === 200) {
      const { enrollment_seq: enrollment, candidate_seq: candidate, state } = parsed;
      if (typeof enrollment === "number" && Number.isSafeInteger(enrollment) && enrollment > 0 &&
          typeof candidate === "number" && Number.isSafeInteger(candidate) && candidate > 0 && typeof state === "string") {
        return { kind: "acked", enrollment_seq: enrollment, candidate_seq: candidate, state };
      }
      return { kind: "unknown", detail: "unreadable publication intent ack" };
    }
    const reason = typeof parsed.reason === "string" ? parsed.reason
      : typeof parsed.error === "string" && /^publication_[a-z_]+$/.test(parsed.error) ? parsed.error : "";
    if (res.status === 409 && parsed.disposition === "stale_claim") return { kind: "refused", status: 409, reason: "stale_claim", disposition: "stale_claim" };
    // The api's 503 for a disabled feature is a definite refusal; any other 5xx, and 429, may be transient.
    if (res.status === 503 && reason === "publication_resume_disabled") return { kind: "refused", status: 503, reason };
    if (res.status >= 500 || res.status === 429) return { kind: "unknown", detail: `http ${res.status}` };
    return { kind: "refused", status: res.status, reason: reason || `http_${res.status}` };
  }

  /** One attempt, no retries/backlog, no response authority. The ordinary clone
   * flight alone calls this after its actual successful direct Git operation. */
  reportForgeCloneSuccess(claim: ClaimResponse, flightSignal: AbortSignal): void {
    this.postForgeSuccess(claim, claim.forge_origin_reservation, undefined, flightSignal);
  }

  /** Issue #1324 D9: the API-surface twin. One attempt after an actual successful direct forge API
   * call, echoing the claim's `forge_api_origin_reservation` (offered only to a forge_api_success_v1
   * worker). Same advisory contract: no retries, no backlog, the response grants nothing. */
  reportForgeApiSuccess(claim: ClaimResponse, flightSignal: AbortSignal): void {
    this.postForgeSuccess(claim, claim.forge_api_origin_reservation, "api", flightSignal);
  }

  private postForgeSuccess(claim: ClaimResponse, token: ClaimResponse["forge_origin_reservation"], surface: "api" | undefined, flightSignal: AbortSignal): void {
    if (!this.hasFeature("forge_clone_success_v1") || flightSignal.aborted ||
        !terminalUUID(claim.run_id) || !terminalGeneration(claim.claim_generation) ||
        (claim.claim_generation ?? 0) <= 0 || !isRecord(token) ||
        Object.keys(token).some(k => !["incarnation", "version", "observation_version"].includes(k)) ||
        !terminalUUID(token.incarnation) ||
        !Number.isSafeInteger(token.version) || token.version <= 0 ||
        !Number.isSafeInteger(token.observation_version) || token.observation_version <= 0) return;
    const scope = new AbortController();
    const signal = AbortSignal.any([scope.signal, flightSignal]);
    const timer = setTimeout(() => scope.abort(), 5_000);
    timer.unref();
    this.forgeCloneReports.add(scope);
    const finish = () => {
      clearTimeout(timer);
      this.forgeCloneReports.delete(scope);
      signal.removeEventListener("abort", finish);
    };
    signal.addEventListener("abort", finish, { once: true });
    try {
      void (this.transport ?? fetch)(
        this.baseUrl + WORKER_API_PREFIX + "/runs/" + encodeURIComponent(claim.run_id) + "/forge-clone-success",
        { method: "POST", headers: { Authorization: "Bearer " + this.token,
          "Content-Type": "application/json", "X-Client-Version": this.version },
          body: JSON.stringify({ claim_generation: claim.claim_generation,
            incarnation: token.incarnation, version: token.version, observation_version: token.observation_version,
            ...(surface !== undefined ? { surface } : {}) }), signal },
      ).then(response => {
        // Status and body never authorize anything; strict legacy endpoints can
        // refuse this optional report without changing the flight. Only the Git surface
        // closes the feature: an API-surface 400 may just mean forge_api_success_v1 was not negotiated.
        if (!signal.aborted && surface === undefined && [400, 404, 405].includes(response.status)) this.dropFeature("forge_clone_success_v1");
        void response.body?.cancel().catch(() => {});
      }).catch(() => {}).finally(finish);
    } catch { finish(); }
  }

  private cancelForgeCloneReports(): void {
    for (const scope of this.forgeCloneReports) scope.abort();
  }

  private replaceServerFeatures(features: readonly string[]): void {
    const hadOperationAdmission = this.hasFeature("codex_account_operation_admission_v1");
    this.serverFeatures = new Set(features);
    if (!this.hasFeature("forge_clone_success_v1")) this.cancelForgeCloneReports();
    if (!hadOperationAdmission && this.hasFeature("codex_account_operation_admission_v1")) this.operationNegotiation++;
    if (!this.hasFeature("codex_account_admission_signal_v1")) {
      this.codexAdmissionEpoch = {};
      for (const owned of this.codexAdmission.values()) owned.reporter.seal();
    }
    if (!this.serverFeatures.has("worker_memory_pressure_v1")) this.revokeMemoryOnlyAuthority();
  }

  constructor(
    private readonly baseUrl: string,
    private readonly token: string,
    private readonly version: string,
    private readonly log: Logger,
    opts: ClientOptions = {},
  ) {
    this.transport = opts.fetch;
    this.sleep = opts.sleep ?? sleepReal;
    this.terminalRetrySchedule = opts.terminalRetrySchedule ?? DEFAULT_TERMINAL_RETRY_SCHEDULE;
    this.permitRetryBudgetMs = opts.permitRetryBudgetMs ?? DEFAULT_PERMIT_RETRY_BUDGET_MS;
    this.now = opts.now ?? (() => performance.now());
    this.httpTimeoutMs = opts.httpTimeoutMs ?? 30_000;
    this.checkpointPublishTimeoutValue = opts.checkpointPublishTimeoutMs ?? CHECKPOINT_PUBLISH_TIMEOUT_MS;
    this.codexHTTPTimeoutMs = opts.codexHTTPTimeoutMs ?? 8_000;
    this.interruptedCallsTimeoutMs = opts.interruptedCallsTimeoutMs ?? 2_000;
  }

  /** One low-level policy read. Feature negotiation and waiting belong to the scheduler. */
  async checkCodexOperationAdmission(runId: string, request: CodexOperationRequest, signal?: AbortSignal): Promise<CodexOperationDecision> {
    const body = JSON.stringify(request);
    if (Buffer.byteLength(body) > 4096) throw new Error("invalid Codex operation admission request");
    const boundRequest: CodexOperationRequest = JSON.parse(body);
    if (!validCodexOperationRequest(boundRequest)) throw new Error("invalid Codex operation admission request");
    const deadline = AbortSignal.any([AbortSignal.timeout(3000), ...(signal ? [signal] : [])]);
    deadline.throwIfAborted();
    const res = await (this.transport ?? fetch)(
      this.baseUrl + WORKER_API_PREFIX + "/runs/" + encodeURIComponent(runId) + "/codex/operation-admission",
      { method: "POST", headers: { Authorization: "Bearer " + this.token, "Content-Type": "application/json" }, body, signal: deadline },
    );
    const bytes = await readBoundedBytes(res, 8192, true, deadline);
    deadline.throwIfAborted();
    let wire: unknown;
    try { wire = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes)); } catch {
      if (res.status === 200) throw new Error("invalid Codex operation admission response");
    }
    if (res.status !== 200) {
      const typed = isRecord(wire) && Object.keys(wire).length === 2 && typeof wire.error === "string" ? wire : undefined;
      const reason = typed && res.status === 404 && typed.reason === "authority_lost" ? "authority_lost" :
        typed && res.status === 409 && typed.reason === "stale_source" ? "stale_source" :
        res.status === 404 ? "route_uncertain" : "http_error";
      throw new CodexOperationAdmissionError(res.status, reason);
    }
    return decodeCodexOperationDecision(wire, boundRequest);
  }

  private diagnoseOperationReporting(snapshot: ActiveSnapshot | undefined): void {
    if (this.hasFeature("active_run_snapshot") && snapshot !== undefined && this.registerNonce !== undefined) return;
    // Retained bindings exist only for engaged subscription operation flights.
    // One fixed diagnostic per flight bounds repeated polls and source churn.
    for (const flight of this.operationFlights.values()) {
      if (flight.reportingUnavailable) continue;
      flight.reportingUnavailable = true;
      try { this.log.warn("codex_operation_snapshot_unavailable"); } catch { /* Display only. */ }
    }
  }

  private snapshotForServer(snapshot: ActiveSnapshot): ActiveSnapshot {
    const { pending_policy_protection, pending_inventory_incomplete, ...legacy } = snapshot;
    return { ...legacy,
      ...(this.supportsScopedPendingClaim && pending_policy_protection !== undefined ? { pending_policy_protection } : {}),
      ...(this.supportsScopedPendingClaim && pending_inventory_incomplete === true ? { pending_inventory_incomplete } : {}),
      active: snapshot.active.map(entry => {
      const { account_cooldown, ...rest } = entry;
      return (this.hasFeature("codex_account_operation_admission_v1") ||
        this.operationFlights.get(entry.run_id)?.generation === entry.claim_generation) && account_cooldown !== undefined
        ? { ...rest, account_cooldown: structuredClone(account_cooldown) } : rest;
    }) };
  }

  async register(
    name: string,
    template?: string,
    maxConcurrentRuns?: number,
    capabilities?: string[],
    protocolCapabilities?: string[],
    initialSnapshot?: ActiveSnapshot,
    maxCrossCheckSlots?: number,
  ): Promise<RegisterResponse> {
    this.codexAdmissionEpoch = {};
    for (const owned of this.codexAdmission.values()) owned.reporter.seal();
    this.revokeInterruptedCallsAuthority();
    const interruptedEpoch = this.interruptedEpoch;
    const memoryRevision = ++this.memoryRegistrationRevision;
    this.invalidateMemoryIncarnation();
    this.inputObservationEpoch++;
    this.registeredWorkerId = undefined;
    this.hasExactHoldCapability = false;
    this.hasClaudeProviderCapability = false;
    this.hasEvalGradeProviderCapability = false;
    this.hasOperatorEvalCapability = false;
    this.hasClaudeProviderJudgeCapability = false;
    this.hasCodexProviderJudgeCapability = false;
    this.hasCodexProviderCheckerCapability = false;
    this.hasClaudeProviderCheckerCapability = false;
    this.hasClaudeProviderJobCapability = false;
    this.hasClaudeProviderIsolatedCapability = false;
    this.hasCodexProviderCapability = false;
    this.hasProviderModelEffortCapability = false;
    this.hasBindinglessHoldCapability = false;
    this.latestDindMaintenanceValue = undefined;
    this.latestHibernationCachePruneValue = undefined;
    this.hibernationReportOutcomeValue = "none";
    this.hibernationExclusionReceipt = undefined;
    this.hibernationPruneAdvertised = false;
    this.registerNonce = undefined;
    this.registrationEvidenceDropped = false;
    this.witnessedRunning.clear();
    this.checkpointPublicationDropped = false;
    this.retainedEvidenceDropped = false;
    this.registrationReport = undefined;
    const originalCapabilities = Array.isArray(protocolCapabilities) ? [...protocolCapabilities] : undefined;
    const body: RegisterRequest = { name, version: this.version };
    // Only send the field when known: an image without ENV WORKER_TEMPLATE reports
    // no template, and the server stores NULL (PRD #18). The server's decoder
    // rejects unknown fields but accepts an absent optional one.
    if (template) body.template = template;
    // Advertise the RUN-lane concurrency cap (PRD #42 Decision 3): observability the
    // server records (and clamps to [1,256]) and renders as "N/M runs", never
    // enforced. Sent whenever the caller knows it (the worker always does — default
    // 1); M3a's register handler accepts it and a pre-#42 server ignores it. Distinct
    // from the chat lane's WORKER_CHAT_SESSIONS — this bounds issue/ci_fix runs only.
    if (typeof maxConcurrentRuns === "number") body.max_concurrent_runs = maxConcurrentRuns;
    if (typeof maxCrossCheckSlots === "number") body.max_cross_check_slots = maxCrossCheckSlots;
    // Self-reported REACHABLE capabilities (PRD #83 Q1). Only send when non-empty
    // (mirrors `template`): a worker with no daemon wired omits it entirely, so the
    // register wire stays byte-identical to today. The api declares-and-ignores it in
    // M1 (accept-and-ignore); #84 owns storage + the claim-time match predicate.
    if (capabilities?.length) body.capabilities = capabilities;
    // Self-reported PROTOCOL capabilities (PRD #1226 M1, D2): what protocols this image
    // implements (today ["completion_interlock_v1"]). Only send when non-empty (mirrors
    // `capabilities`), so an image that implements no protocol keeps the register wire
    // byte-identical to today. The server stores it in workers.protocol_capabilities,
    // SEPARATE from `capabilities`, and the ClaimRun hard clause reads it there.
    if (protocolCapabilities?.length) body.protocol_capabilities = protocolCapabilities;
    // PRD #1391 Run B M4: carry the boot active-run snapshot on register so a worker holding pending
    // terminal outcomes leases them BEFORE the api's register-time orphan pass runs. Nonce-EXEMPT (no
    // nonce exists yet), so it is sent verbatim WITHOUT stamping registerNonce — unlike the heartbeat
    // and claim snapshots. Sent only when the boot-replay path built one (a pending terminal journal
    // exists); an ordinary worker passes undefined and the register wire stays byte-identical.
    if (initialSnapshot !== undefined) body.active_snapshot = this.snapshotForServer(initialSnapshot);
    const res = (await this.postJSON(`${WORKER_API_PREFIX}/register`, body)) as RegisterResponse;
    if (interruptedEpoch !== this.interruptedEpoch) return res;
    this.interruptedIdentity = interruptedRegistration(res.worker_id, res.register_nonce, interruptedEpoch);
    if (memoryRevision !== this.memoryRegistrationRevision) return res;
    if (Array.isArray(res.protocol_features) && res.protocol_features.includes("worker_memory_pressure_v1")
      && memoryUUID(res.worker_id) && memoryNonce(res.register_nonce)) {
      this.memoryIncarnationValue = Object.freeze({
        worker_id: res.worker_id, register_nonce: res.register_nonce, revision: memoryRevision,
      });
    }
    // Capture the negotiated protocol features (PRD #1392 D7 / #1391 D8): REPLACE the set
    // from this register's advertisement so a re-register after a rollout reflects the
    // server's current features. Filter to strings (defensive), and treat an absent field
    // as an empty set (older server) until an ordinary heartbeat advertises features.
    this.serverFeatures = new Set(
      Array.isArray(res.protocol_features)
        ? res.protocol_features.filter((f): f is string => typeof f === "string")
        : [],
    );
    if (this.hasFeature("codex_account_operation_admission_v1")) this.operationNegotiation++;
    if (originalCapabilities !== undefined && originalCapabilities.length <= 256 &&
        originalCapabilities.every((cap) => typeof cap === "string" && Buffer.byteLength(cap, "utf8") <= 64) &&
        typeof maxConcurrentRuns === "number" && Number.isInteger(maxConcurrentRuns) && maxConcurrentRuns >= 1 && maxConcurrentRuns <= 256 &&
        typeof maxCrossCheckSlots === "number" && Number.isInteger(maxCrossCheckSlots) && maxCrossCheckSlots >= 0 && maxCrossCheckSlots <= 16) {
      this.registrationReport = {
        protocol_capabilities: originalCapabilities,
        max_concurrent_runs: maxConcurrentRuns,
        max_cross_check_slots: maxCrossCheckSlots,
      };
    }
    // PRD #1247 fix round: remember whether THIS image advertised the credential_switch_v1
    // capability, so the send-gate can stamp the claim generation optimistically (its runs
    // are fenced server-side) even when a one-shot register missed the negotiated feature.
    this.hibernationPruneAdvertised = originalCapabilities?.includes("hibernation_cache_prune_v1") ?? false;
    this.hasCredentialSwitchCapability = originalCapabilities?.includes("credential_switch_v1") ?? false;
    this.hasInPlaceCredentialSwitchCapability = originalCapabilities?.includes(CREDENTIAL_SWITCH_IN_PLACE_CAPABILITY) ?? false;
    this.hasCodexSwitchStoppedCapability = originalCapabilities?.includes(CODEX_SWITCH_STOPPED_FEATURE) ?? false;
    this.hasCodexCredentialSwitchCapability = originalCapabilities?.includes(CODEX_CREDENTIAL_SWITCH_CAPABILITY) ?? false;
    this.hasExactHoldCapability = originalCapabilities?.includes("recovery_held_publication_v2") ?? false;
    this.hasBindinglessHoldCapability = originalCapabilities?.includes("recovery_bindingless_closed_v1") ?? false;
    this.hasMemoryAuthorityClaimCapability = originalCapabilities?.includes("worker_memory_authority_claim_v1") ?? false;
    this.hasClaudeProviderCapability = originalCapabilities?.includes(CLAUDE_PROVIDER_CAPABILITY) ?? false;
    this.hasOperatorEvalCapability = originalCapabilities?.includes(CODEX_PROVIDER_OPERATOR_EVAL_CAPABILITY) ?? false;
    this.hasEvalGradeProviderCapability = originalCapabilities?.includes("eval_grade_v1") === true &&
      originalCapabilities.includes(EVAL_GRADE_PROVIDER_CAPABILITY);
    this.hasClaudeProviderJudgeCapability = originalCapabilities?.includes(CLAUDE_PROVIDER_JUDGE_CAPABILITY) ?? false;
    this.hasCodexProviderJudgeCapability = originalCapabilities?.includes(CODEX_PROVIDER_JUDGE_CAPABILITY) ?? false;
    this.hasCodexProviderCheckerCapability = originalCapabilities?.includes(CODEX_PROVIDER_CHECKER_CAPABILITY) ?? false;
    this.hasClaudeProviderCheckerCapability = originalCapabilities?.includes(CLAUDE_PROVIDER_CHECKER_CAPABILITY) ?? false;
    this.hasClaudeProviderJobCapability = originalCapabilities?.includes(CLAUDE_PROVIDER_JOB_CAPABILITY) ?? false;
    this.hasClaudeProviderIsolatedCapability = originalCapabilities?.includes(CLAUDE_PROVIDER_ISOLATED_CAPABILITY) ?? false;
    this.hasCodexProviderCapability = [CODEX_PROVIDER_CAPABILITY, CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY]
      .every(c => originalCapabilities?.includes(c) ?? false);
    this.hasProviderModelEffortCapability = originalCapabilities?.includes(PROVIDER_MODEL_EFFORT_CAPABILITY) ?? false;
    // PRD #1390 M2a: capture the per-registration nonce the api minted, stamped onto every
    // ActiveSnapshot the worker sends. A string only (defensive); absent on an older api ⇒
    // undefined, in which case no snapshot is sent even if later heartbeat adverts grow the cache.
    this.registerNonce = typeof res.register_nonce === "string" ? res.register_nonce : undefined;
    // PRD #1391 Run B M4: stash the server-side terminal-pending outbox cap so the active-run
    // registry sizes its overflow/rotation to it. A finite non-negative integer only (defensive);
    // an absent/garbled field leaves it undefined ⇒ the registry treats the cap as 0.
    this.workerOutboxMaxPendingValue =
      typeof res.worker_outbox_max_pending === "number" &&
      Number.isInteger(res.worker_outbox_max_pending) &&
      res.worker_outbox_max_pending >= 0
        ? res.worker_outbox_max_pending
        : undefined;
    this.registeredWorkerId = terminalUUID(res.worker_id) ? res.worker_id.toLowerCase() : undefined;
    if (this.registeredWorkerId) {
      if (this.registeredWorkerId !== this.completionWorkerId) {
        this.completionClaims.clear();
        this.completionHolds.clear();
        this.completionInventoryUnreadable = false;
        this.ineligibleCompletionClaims.fill(0);
        this.completionReservations.clear();
        this.completionTickets.clear();
        this.completionIncarnation++;
        this.completionRetirementIncarnation = {};
      }
      this.completionWorkerId = this.registeredWorkerId;
    }
    return res;
  }

  /** Whether the current API feature cache advertises `f`; gates optional wire extensions. */
  hasFeature(f: string): boolean {
    return this.serverFeatures.has(f);
  }

  private custodyAuthority: CustodyAuthority | undefined;

  /** Issue #4158: share the runner's custody authority with this client's maintenance dispatch
   *  (release/settle requests are checked against it before any I/O). Attach once per client;
   *  with none attached, dispatch behaves exactly as before. */
  attachCustodyAuthority(authority: CustodyAuthority | undefined): void {
    this.custodyAuthority = authority;
  }

  /** The attached custody authority, for the runner, the recovery coordinator and the settler. */
  custody(): CustodyAuthority | undefined {
    return this.custodyAuthority;
  }

  /** Issue #4201: the nonce the most recent register response returned, for the apply route's fence. */
  registrationNonce(): string | undefined {
    return this.registerNonce;
  }

  /** Issue #4201: the in-place switch needs this registration's capability AND the server feature. */
  supportsInPlaceCredentialSwitch(): boolean {
    return this.hasInPlaceCredentialSwitchCapability && this.hasFeature(CREDENTIAL_SWITCH_APPLY_FEATURE);
  }

  /** Requires this registration's Codex capability and the server's Codex apply feature. */
  supportsInPlaceCodexCredentialSwitch(): boolean {
    return this.hasCodexCredentialSwitchCapability && this.hasFeature(CODEX_CREDENTIAL_SWITCH_APPLY_FEATURE);
  }

  /** Admission requires both apply and stopped settlement negotiation. */
  supportsCodexSwitchStopped(): boolean {
    return this.supportsInPlaceCodexCredentialSwitch() &&
      this.hasCodexSwitchStoppedCapability && this.hasFeature(CODEX_SWITCH_STOPPED_FEATURE);
  }

  /** One bounded settlement attempt using the admitted tuple, even after feature withdrawal. */
  async settleCodexSwitchStopped(runId: string, req: {
    claimGeneration: number; registerNonce: string; expectedEpoch: number;
  }, signal?: AbortSignal): Promise<{ kind: "confirmed" | "unconfirmed" | "fenced" }> {
    const { claimGeneration, registerNonce, expectedEpoch } = req;
    if (this.registerNonce !== registerNonce) return { kind: "fenced" };
    if (!validGeneration(claimGeneration) || !Number.isSafeInteger(expectedEpoch) || expectedEpoch <= 0 ||
        !registerNonce || signal?.aborted) return { kind: "unconfirmed" };
    let res: Response;
    let raw: Buffer;
    try {
      res = await this.fetchRaw("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/state`, {
        status: "codex_switch_stopped", claim_generation: claimGeneration,
        register_nonce: registerNonce, expected_epoch: expectedEpoch,
      }, this.httpTimeoutMs, signal);
      raw = await readBoundedBytes(res, APPLY_RESPONSE_MAX_BYTES, true, signal);
    } catch {
      return { kind: this.registerNonce !== registerNonce ? "fenced" : "unconfirmed" };
    }
    if (this.registerNonce !== registerNonce) return { kind: "fenced" };
    if (signal?.aborted || res.status !== 200) return { kind: "unconfirmed" };
    const out = parseJSONRecord(raw.toString("utf8"));
    const run = out?.run;
    return { kind: out?.applied === true && out.disposition === "codex_switch_stopped" &&
      isRecord(run) && run.id === runId && run.claim_generation === claimGeneration &&
      run.status === "paused" && run.hold_reason === null ? "confirmed" : "unconfirmed" };
  }

  /** One read-only attempt. No response body or auth is retained on failure. */
  async preflightCodexCredentialSwitch(runId: string, req: CodexSwitchPreflightRequest, signal?: AbortSignal): Promise<CodexSwitchPreflightResult> {
    if (!this.supportsInPlaceCodexCredentialSwitch())
      throw new Error("Codex switch preflight requires codex_credential_switch_v1 and codex_credential_switch_apply_v1");
    let res: Response;
    let raw: Buffer;
    try {
      res = await this.fetchRaw("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/credential-switch/codex/preflight`, {
        claim_generation: req.claimGeneration, register_nonce: req.registerNonce, op_id: req.opId,
        target_secret_id: req.targetSecretId,
        ...(req.oldCumulative !== undefined ? { old_cumulative: req.oldCumulative } : {}),
      }, this.httpTimeoutMs, signal);
      raw = await readBoundedBytes(res, APPLY_RESPONSE_MAX_BYTES, true, signal);
    } catch { return { kind: "uncertain", detail: "preflight_unavailable" }; }
    if (signal?.aborted) return { kind: "uncertain", detail: "preflight_unavailable" };
    if (res.status !== 200) return { kind: "uncertain", detail: `http_${res.status}` };
    const out = parseJSONRecord(raw.toString("utf8"));
    const invalid = (): CodexSwitchPreflightResult => ({ kind: "uncertain", detail: "malformed_preflight" });
    if (!out || !validGeneration(out.claim_generation) || typeof out.register_nonce !== "string" || typeof out.op_id !== "string")
      return invalid();
    const coords = { claimGeneration: out.claim_generation, registerNonce: out.register_nonce, opId: out.op_id };
    const keys = ["outcome", "claim_generation", "register_nonce", "op_id"];
    switch (out.outcome) {
      case "ready":
        return hasExactKeys(out, [...keys, "expected_epoch"]) &&
          typeof out.expected_epoch === "number" && Number.isSafeInteger(out.expected_epoch) && out.expected_epoch > 0
          ? { kind: "ready", expectedEpoch: out.expected_epoch, ...coords } : invalid();
      case "superseded":
      case "fenced":
        return hasExactKeys(out, keys) ? { kind: out.outcome, ...coords } : invalid();
      case "not_applied":
      case "refused_committed":
        return hasExactKeys(out, [...keys, "reason"]) && typeof out.reason === "string" &&
          out.reason.length > 0 && out.reason.length <= APPLY_REASON_MAX
          ? { kind: out.outcome, reason: out.reason, ...coords } : invalid();
      default: return invalid();
    }
  }

  /**
   * POST /worker/runs/:id/credential-switch/apply (issue #4201). One attempt, never retried here.
   * Classification is strict: `route_absent` only for chi's default text/plain `404 page not found`;
   * the exact run-not-owned JSON 404 is `fenced`; everything unrecognised is `uncertain`, because the
   * server may have committed. Never echoes a response body or the token. Callers must check
   * supportsInPlaceCredentialSwitch() or supportsInPlaceCodexCredentialSwitch() first. The shared
   * request has no harness discriminator; either independently negotiated lane authorizes it.
   */
  async applyCredentialSwitch(runId: string, req: CredentialSwitchApplyRequest, signal?: AbortSignal): Promise<CredentialSwitchApplyResult> {
    if (!this.supportsInPlaceCredentialSwitch() && !this.supportsInPlaceCodexCredentialSwitch())
      throw new Error("applyCredentialSwitch requires supportsInPlaceCredentialSwitch() or supportsInPlaceCodexCredentialSwitch() negotiation");
    const body: Record<string, unknown> = {
      claim_generation: req.claimGeneration, register_nonce: req.registerNonce, op_id: req.opId,
    };
    if (req.oldCumulative !== undefined) body.old_cumulative = req.oldCumulative;
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/credential-switch/apply`;
    const uncertain = (detail: string): CredentialSwitchApplyResult => ({ kind: "uncertain", detail });
    let res: Response;
    try {
      res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal);
    } catch {
      return uncertain("transport_error");
    }
    let raw: Buffer;
    try {
      raw = await readBoundedBytes(res, APPLY_RESPONSE_MAX_BYTES, true, signal);
    } catch {
      return uncertain("response_unreadable");
    }
    const text = raw.toString("utf8");
    if (res.status === 404) {
      const contentType = (res.headers.get("content-type") ?? "").trim().toLowerCase();
      if (contentType.startsWith("text/plain") && (text === "404 page not found" || text === "404 page not found\n"))
        return { kind: "route_absent" };
      const decoded = parseJSONRecord(text);
      if (decoded && Object.keys(decoded).length === 1 && decoded.error === "run not found for this worker")
        return { kind: "fenced" };
      return uncertain("unrecognized_404");
    }
    if (res.status !== 200) return uncertain(`http_${res.status}`);
    const out = parseJSONRecord(text);
    if (!out) return uncertain("malformed_response");
    switch (out.outcome) {
      case "applied": {
        const { ordinal, message_seq: messageSeq, replay } = out;
        if (Object.hasOwn(out, "codex") || Object.hasOwn(out, "capability_epoch")) {
          const codex = decodeSwitchCodex(out.codex);
          if (!this.hasFeature("codex_credential_switch_apply_v1") ||
              !hasExactKeys(out, ["outcome", "codex", "capability_epoch", "ordinal", "message_seq", "replay"]) ||
              !codex || !isInt(out.capability_epoch) || out.capability_epoch <= 0 ||
              !isInt(ordinal) || ordinal <= 0 || !isInt(messageSeq) || messageSeq <= 0 || typeof replay !== "boolean")
            return uncertain("malformed_codex_applied");
          return { kind: "codex_applied", codex, capabilityEpoch: out.capability_epoch, ordinal, messageSeq, replay };
        }
        // Trim once here: rebindCredential writes the trimmed value into the env, so the secret set, the
        // log registry and every other sink must see that same value.
        const token = typeof out.token === "string" ? out.token.trim() : out.token;
        if (typeof token !== "string" || token.length < APPLY_TOKEN_MIN_LENGTH ||
            typeof ordinal !== "number" || !Number.isSafeInteger(ordinal) || ordinal < 1 ||
            typeof messageSeq !== "number" || !Number.isSafeInteger(messageSeq) || messageSeq < 0)
          return uncertain("malformed_applied");
        return { kind: "applied", token, ordinal, messageSeq, replay: replay === true };
      }
      case "superseded": return { kind: "superseded" };
      case "fenced": return { kind: "fenced" };
      case "not_applied":
      case "refused_committed": {
        const reason = out.reason;
        if (typeof reason !== "string" || reason.length === 0 || reason.length > APPLY_REASON_MAX)
          return uncertain("malformed_reason");
        return { kind: out.outcome, reason };
      }
      default: return uncertain("unknown_outcome");
    }
  }

  /** V2 publication requires both this registration's capability and the server feature. */
  hasHeldPublicationV2(): boolean {
    return this.hasExactHoldCapability && this.hasFeature("recovery_held_publication_v2");
  }

  /** Drop the whole negotiated feature set (PRD #1391 M5): after a strict-decode
   *  rollback fallback succeeds, later ordinary heartbeat adverts can repopulate it. */
  clearFeatures(): void {
    this.serverFeatures.clear();
    this.cancelForgeCloneReports();
    this.codexAdmissionEpoch = {};
    for (const owned of this.codexAdmission.values()) owned.reporter.seal();
    this.revokeMemoryAuthority();
    this.latestDindMaintenanceValue = undefined;
    this.latestHibernationInventoryValue = undefined;
  }

  /** Drop ONE negotiated feature (PRD #1733), where {@link clearFeatures} drops the whole set:
   *  after an api proves it cannot decode a single optional wire field, only that field's gate
   *  closes and every other negotiated extension stays on. */
  dropFeature(f: string): void {
    this.serverFeatures.delete(f);
    if (f === "forge_clone_success_v1") this.cancelForgeCloneReports();
    if (f === "codex_account_admission_signal_v1") {
      this.codexAdmissionEpoch = {};
      for (const owned of this.codexAdmission.values()) owned.reporter.seal();
    }
    if (f === "worker_memory_pressure_v1") this.revokeMemoryOnlyAuthority();
  }

  async heartbeat(
    stats?: WorkerStats,
    outbox?: OutboxHeartbeatEntry[],
    activeSnapshot?: ActiveSnapshot,
    maintenance?: { sample?: DindMeterSample | null; ack?: DindMaintenanceReadyACK },
    quarantine?: ResidueQuarantineState,
    outboxRootUnusable?: "symlink" | "unreadable",
    hibernationReport?: HibernationCachePruneReport,
    hibernationExclusion?: HibernationExclusionReport,
  ): Promise<boolean | undefined> {
    this.latestDindMaintenanceValue = undefined;
    this.latestHibernationCachePruneValue = undefined;
    this.hibernationReportOutcomeValue = "none";
    this.hibernationExclusionReceipt = undefined;
    this.latestHibernationInventoryValue = undefined;
    const body: HeartbeatRequest & { hibernation_exclusion?: HibernationExclusionReport } = { version: this.version };
    if (this.hasFeature("heartbeat_outbox_root_unusable")) body.outbox_root_unusable = outboxRootUnusable ?? null;
    // Only attach stats when the collector produced a sample (PRD #49): an absent
    // field is the same wire shape as today, so a pre-#49 server ignores the extra
    // bytes and a collector-less tick is indistinguishable from an old worker.
    if (stats) body.stats = stats;
    // PRD #1391 M5: attach the outbox depth ONLY when the server negotiated
    // `heartbeat_outbox` AND there is something to report, so an api that never
    // advertised it sees a byte-identical heartbeat.
    const includeOutbox = this.hasFeature("heartbeat_outbox") && outbox !== undefined && outbox.length > 0;
    if (includeOutbox) body.outbox = outbox;
    // PRD #1390 M2a: attach the active-run snapshot ONLY when the server negotiated
    // `active_run_snapshot` AND the worker built one, stamped with the register nonce so the
    // api can trust its epoch across a restart. Same "byte-identical wire on an old api" shape
    // as `outbox`.
    this.diagnoseOperationReporting(activeSnapshot);
    const includeSnapshot = this.hasFeature("active_run_snapshot") && activeSnapshot !== undefined && this.registerNonce !== undefined;
    if (includeSnapshot) body.active_snapshot = { ...this.snapshotForServer(activeSnapshot), register_nonce: this.registerNonce };
    if (this.hasFeature("dind_maintenance_v1") && isDindUUID(this.registerNonce)) {
      const sample = maintenance?.sample;
      if (validDindSample(sample)) {
        body.dind_meter = {
          register_nonce: this.registerNonce,
          epoch: sample.epochS,
          sampled_at: new Date(sample.epochS * 1000).toISOString(),
        };
      }
      if (maintenance?.ack) {
        body.dind_maintenance_ready_ack = { ...maintenance.ack, register_nonce: this.registerNonce };
      }
    }
    // PRD #4206: the hibernation cache prune report rides only for a registration that advertised
    // the capability, bound to the current nonce, and never beside a maintenance ACK (the ACK goes
    // first; the report waits for the next heartbeat and the caller sees outcome "none").
    if (hibernationReport && this.hibernationPruneAdvertised && this.registerNonce !== undefined &&
        hibernationReport.register_nonce === this.registerNonce && body.dind_maintenance_ready_ack === undefined) {
      body.hibernation_cache_prune_report = { ...hibernationReport };
    }
    // PRD #4208: the writer-exclusion report rides only when negotiated and the controller has one.
    const includeHibernation = this.hasFeature("hibernation_inventory_v1") && hibernationExclusion !== undefined;
    if (includeHibernation) body.hibernation_exclusion = { op_id: hibernationExclusion.op_id, held: hibernationExclusion.held };
    // issue #2213: the residue quarantine latch rides the heartbeat ONLY while latched and ONLY when
    // the api advertised `worker_residue_quarantine`, so an older api sees a byte-identical wire.
    const includeQuarantine = this.hasFeature("worker_residue_quarantine") && quarantine !== undefined;
    if (includeQuarantine) {
      body.residue_quarantine = {
        cause: quarantine.cause,
        latched_at: quarantine.latchedAt,
        run_id: quarantine.runId ?? null,
        site: quarantine.site,
      };
    }
    // Discovery takes one ordinary tick; the next ordinary tick sends the original report.
    // Only the original canonical 32-byte base64url nonce authorizes a refresh.
    if (this.hasFeature("heartbeat_protocol_refresh_v1") && this.registrationReport &&
        this.registerNonce !== undefined && /^[A-Za-z0-9_-]{43}$/.test(this.registerNonce) &&
        Buffer.from(this.registerNonce, "base64url").toString("base64url") === this.registerNonce) {
      body.protocol_refresh = {
        ...this.registrationReport,
        protocol_capabilities: [...this.registrationReport.protocol_capabilities],
        register_nonce: this.registerNonce,
      };
    }
    const recordExclusionDelivery = (sent: HeartbeatRequest & { hibernation_exclusion?: HibernationExclusionReport }): void => {
      const packet = sent.hibernation_exclusion;
      this.hibernationExclusionReceipt = packet && hibernationExclusion
        ? { report: hibernationExclusion, opId: packet.op_id, held: packet.held } : undefined;
    };
    const includeExtension = body.protocol_refresh !== undefined || includeOutbox || includeSnapshot || body.dind_meter !== undefined ||
      body.dind_maintenance_ready_ack !== undefined || body.hibernation_cache_prune_report !== undefined || includeQuarantine || body.outbox_root_unusable !== undefined || includeHibernation;
    try {
      try {
        const sent = await this.postHeartbeat(body);
        recordExclusionDelivery(body);
        if (body.hibernation_cache_prune_report) this.hibernationReportOutcomeValue = "sent";
        return sent;
      } catch (err) {
        // A diagnostic rejected after API rollback must not strip protection fields.
        if (body.outbox_root_unusable !== undefined && isStrictDecodeError(err)) {
          delete body.outbox_root_unusable;
          this.dropFeature("heartbeat_outbox_root_unusable");
          const sent = await this.postHeartbeat(body);
          recordExclusionDelivery(body);
          return sent;
        }
        // A stale ACK gets one ACK-free resync; sibling extensions remain intact.
        // Any failure of that request reaches the usual strict-decode fallback below.
        if ((!body.dind_maintenance_ready_ack && !body.hibernation_cache_prune_report) ||
            !(err instanceof RequestError) || err.status !== 409) throw err;
        const resync = { ...body };
        delete resync.dind_maintenance_ready_ack;
        // A stale or mismatched hibernation report is dropped for good (the caller never resends it).
        const droppedReport = resync.hibernation_cache_prune_report !== undefined;
        delete resync.hibernation_cache_prune_report;
        const resynced = await this.postHeartbeat(resync);
        recordExclusionDelivery(resync);
        if (droppedReport) this.hibernationReportOutcomeValue = "dropped";
        return resynced;
      }
    } catch (err) {
      // Rollback fallback (PRD #1391 M5, extended by #1390 M2a): a rolled-back api that no
      // longer knows a negotiated heartbeat extension strict-decodes it as an unknown field
      // and answers a generic `invalid request body` 400. Retry the SAME heartbeat ONCE with
      // EVERY negotiated extension stripped (refresh, outbox, snapshot, meter, ACK and quarantine); if the
      // stripped retry SUCCEEDS, clear the WHOLE cached feature set so nothing negotiated is
      // sent until a later ordinary tick rediscovers it. A heartbeat must NEVER be lost to a rolled-back api,
      // so a stripped success is the outcome, not the original 400. Deliberately WHOLE-SET, not
      // surgical: the sticky `credential_switch_v1` capability lives separately from
      // `serverFeatures` and is NOT cleared, so `includeClaimGeneration` keeps stamping
      // `claim_generation` for a capability worker after this clear.
      if (!includeExtension || !isStrictDecodeError(err)) throw err;
      const stripped: HeartbeatRequest = { version: this.version };
      if (stats) stripped.stats = stats;
      const retaining = await this.postHeartbeat(stripped, false);
      recordExclusionDelivery(stripped);
      this.clearFeatures();
      this.log.warn(
        "heartbeat extension rejected by a rolled-back api; retried stripped and cleared the negotiated feature set",
        {},
      );
      return retaining;
    }
  }

  /**
   * POST one heartbeat and decode its response (issue #1759, PRD #1809 D5):
   * `{"worker": {"retaining_unpublished_work": bool, "disk_pressure_threshold": number, ...}}`.
   * Returns the custody flag only when the body decodes and the field is a boolean, else
   * undefined, which the DinD prune treats as "may be retaining" (fail-closed). The
   * threshold is recorded on {@link diskPressureThreshold} only when it is a finite number in
   * (0, 1]; anything else keeps the last good value. A non-2xx still throws exactly like
   * postJSON, so the strict-decode fallback above is unchanged; an accepted heartbeat whose
   * body does not parse is still a successful heartbeat. Top-level adverts update the feature
   * cache and integral quota before custody decoding, only after EOF within the 1 MiB cap.
   * Stripped retries ignore adverts; later ordinary ticks rediscover features and then report.
   */
  private async postHeartbeat(body: HeartbeatRequest, applyAdverts = true): Promise<boolean | undefined> {
    this.latestDindMaintenanceValue = undefined;
    this.latestHibernationCachePruneValue = undefined;
    this.latestHibernationInventoryValue = undefined;
    const path = `${WORKER_API_PREFIX}/heartbeat`;
    const res = await this.fetchRaw("POST", path, body);
    if (!res.ok) throw await this.toError("POST", path, res);
    MaintenanceBudget.current()?.check();
    if (res.status === 204) return undefined;
    let text: string;
    try {
      text = await readBoundedText(res, 1024 * 1024, true);
    } catch {
      this.log.warn("heartbeat response unreadable or exceeds 1 MiB; ignoring response", {});
      return undefined;
    }
    let decoded: unknown;
    try {
      decoded = JSON.parse(text);
    } catch {
      return undefined;
    }
    if (typeof decoded !== "object" || decoded === null) return undefined;
    if (applyAdverts) {
      const adverts = decoded as { protocol_features?: unknown; worker_outbox_max_pending?: unknown };
      if (Array.isArray(adverts.protocol_features) && adverts.protocol_features.every((f) => typeof f === "string")) {
        this.replaceServerFeatures(adverts.protocol_features);
      }
      const quota = adverts.worker_outbox_max_pending;
      if (typeof quota === "number" && Number.isInteger(quota) && quota >= 0) {
        this.workerOutboxMaxPendingValue = quota;
      }
    }
    if (this.hasFeature("dind_maintenance_v1")) {
      this.latestDindMaintenanceValue = decodeDindMaintenance(
        (decoded as { dind_maintenance?: unknown }).dind_maintenance,
      );
    }
    if (this.hibernationPruneAdvertised) {
      this.latestHibernationCachePruneValue = decodeHibernationCachePrune(
        (decoded as { hibernation_cache_prune?: unknown }).hibernation_cache_prune,
        "hibernation_cache_prune" in (decoded as object),
      );
    }
    if (this.hasFeature("hibernation_inventory_v1")) {
      this.latestHibernationInventoryValue = decodeHibernationInventory(
        (decoded as { hibernation_inventory?: unknown }).hibernation_inventory,
      );
    }
    const worker = (decoded as { worker?: unknown }).worker;
    if (typeof worker !== "object" || worker === null) return undefined;
    const threshold = (worker as { disk_pressure_threshold?: unknown }).disk_pressure_threshold;
    if (typeof threshold === "number" && Number.isFinite(threshold) && threshold > 0 && threshold <= 1) {
      this.diskPressureThresholdValue = threshold;
    }
    const retaining = (worker as { retaining_unpublished_work?: unknown }).retaining_unpublished_work;
    return typeof retaining === "boolean" ? retaining : undefined;
  }

  /** Claim the oldest queued run for this worker's user (the RUN lane — no lane
   *  param, back-compat with older servers). Returns null on 204.
   *
   *  PRD #1390 M2a: carries the worker's {@link ActiveSnapshot} in the claim body when
   *  `active_run_snapshot` is negotiated AND the worker built one AND the original registration
   *  nonce exists (nonce-stamped), so the
   *  api's pre-claim dedupe sees the runs this worker is already executing BEFORE the first
   *  post-outage heartbeat lands. If not negotiated the claim posts an empty body `{}`, which
   *  an old api ignores (harmless — the run-lane claim was bodyless before this).
   *
   *  Issue #3142: when this registration advertised `worker_memory_authority_claim_v1` and the api
   *  negotiated it, the body also carries `memory_authority` ("held" while the memory incarnation is
   *  live, "lost" once revoked). Computed synchronously at body build time, so an admission wait
   *  before the call cannot leave a stale value. The cross-check lane never carries it. */
  async claimRun(activeSnapshot?: ActiveSnapshot, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<ClaimResponse | null> {
    return this.claimRunLane(`${WORKER_API_PREFIX}/runs/claim`, activeSnapshot, signal, timeoutMs);
  }

  /** Dedicated lane; uses the run snapshot, deadline and guarded claim decoder. */
  async claimCrossCheck(activeSnapshot?: ActiveSnapshot, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<ClaimResponse | null> {
    return this.claimRunLane(`${WORKER_API_PREFIX}/runs/claim?lane=cross_check`, activeSnapshot, signal, timeoutMs, true);
  }

  private async claimRunLane(path: string, activeSnapshot: ActiveSnapshot | undefined, signal: AbortSignal | undefined, timeoutMs: number, dedicated = false): Promise<ClaimResponse | null> {
    const admissionEpoch = this.codexAdmissionEpoch;
    const incarnation = this.completionIncarnation;
    const ticket = this.beginCompletionObservation();
    let guardMarked = false;
    try {
      // The same deadline reaches fetch AND its body. Await the real request rather than a race:
      // admission must remain held until a late transport has definitively stopped.
      const deadline = AbortSignal.any([AbortSignal.timeout(timeoutMs), ...(signal ? [signal] : [])]);
      deadline.throwIfAborted();
      const body: ClaimRequest = {};
      this.diagnoseOperationReporting(activeSnapshot);
      if (this.hasFeature("active_run_snapshot") && activeSnapshot !== undefined && this.registerNonce !== undefined) {
        body.active_snapshot = { ...this.snapshotForServer(activeSnapshot), register_nonce: this.registerNonce };
      }
      if (!dedicated && this.hasMemoryAuthorityClaimCapability && this.hasFeature("worker_memory_authority_claim_v1")) {
        body.memory_authority = this.memoryIncarnationValue ? "held" : "lost";
        if (body.memory_authority === "lost" && !this.memoryAuthorityLostLogged) {
          this.memoryAuthorityLostLogged = true;
          this.log.warn("memory authority lost; claims report it and the api stops dispatching guard-bound runs here until the worker restarts", {});
        }
      }
      const res = await this.fetchRaw("POST", path, body, timeoutMs, deadline);
      deadline.throwIfAborted();
      if (res.status === 204) return null;
      if (res.status >= 400) throw await this.toError("POST", path, res);
      const marker = res.headers.get("X-Uzi-Claim-Kind");
      if (marker !== null && marker !== "cross_check") {
        if (ownedResponses.has(res)) await discardResponse(res);
        else await res.body?.cancel();
        throw new Error("unknown dedicated claim marker");
      }
      // Dedicated requests are bounded even without a marker; unmarked ordinary
      // claims are read under CLAIM_RESPONSE_MAX_BYTES.
      // Owner steering (issue #3841): only the exact value v1, on a cross-check claim, grants the
      // read the steering field's own wire allowance on top of the existing cap.
      const steeringHeader = res.headers.get(OWNER_STEERING_HEADER);
      if (steeringHeader !== null && steeringHeader !== "v1") {
        if (ownedResponses.has(res)) await discardResponse(res);
        else await res.body?.cancel();
        throw new Error("unknown owner steering marker");
      }
      const steeringAllowance = steeringHeader === "v1" && (dedicated || marker === "cross_check") ? OWNER_STEERING_WIRE_MAX_BYTES : 0;
      const claim = (dedicated || marker === "cross_check" || res.headers.has("X-Uzi-Candidate-Identity-Version")
        ? JSON.parse(await readCrossCheckText(res, 2 * 1024 * 1024, deadline,
          dedicated || marker === "cross_check" ? "claim" : undefined, steeringAllowance))
        : JSON.parse(await readBoundedText(res, CLAIM_RESPONSE_MAX_BYTES, true, deadline))) as ClaimResponse;
      guardMarked = claim?.organization_output_guard_required !== undefined;
      if (claim?.kind === "eval_holdout") {
        // Completion admission can otherwise accept an identity with no recorded claim.
        if (incarnation === this.completionIncarnation && terminalUUID(claim.run_id) &&
            terminalGeneration(claim.claim_generation) && claim.claim_generation > 0) {
          const key = `${claim.run_id}:${claim.claim_generation}`;
          if (!ticket.exclusions.has(key)) this.rememberIneligibleCompletionClaim(key);
        }
        throw new Error("eval_holdout requires a dedicated claim lane");
      }
      if (isRecord(claim) && (!Number.isSafeInteger(claim.worker_recovery_episode) ||
          (claim.worker_recovery_episode as number) < 0)) delete claim.worker_recovery_episode;
      if (isRecord(claim) && (!Number.isSafeInteger(claim.worker_recovery_owner_episode) ||
          (claim.worker_recovery_owner_episode as number) < 0)) delete claim.worker_recovery_owner_episode;
      if (isRecord(claim) && claim.semantic_planning !== undefined) claim.semantic_planning = parseSemanticEnrollment(claim.semantic_planning);
      // PRD #4320 module 5: a provider binding is decoded fail-closed (throws on any malformed or
      // vendor-contradicting binding, naming the rule and never a value).
      let claimLog = this.log;
      if (isRecord(claim) && isRecord(claim.secrets)) {
        const provider = decodeProviderBinding(claim.secrets);
        if (provider) claim.secrets.provider = provider;
        const guardedProvider = validateEvalOutputGuard(claim, true);
        if (guardedProvider) {
          if (!this.hasOperatorEvalCapability) throw new EvalOutputGuardError("eval_output_guard_claim");
          claimLog = guardedClaimLog(this.log, { forms: providerKeyForms(guardedProvider.credential), onRefusal: () => undefined });
        }
        if (provider) this.requireProviderCapability(provider.engine, claim.kind, claim.isolated_fetch != null, providerBindingHasEffort(provider));
        // PRD #4416 M2: run_env / run_env_redact are decoded fail-closed and bounded (a malformed list
        // throws a RunEnvClaimError naming the field and rule, never a value). Empty lists are removed,
        // so a claim without variables keeps today's shape.
        if (claim.secrets.run_env !== undefined || claim.secrets.run_env_redact !== undefined) {
          const { runEnv, runEnvRedact } = decodeRunEnvClaim(claim.secrets);
          if (runEnv.length > 0) claim.secrets.run_env = runEnv; else delete claim.secrets.run_env;
          if (runEnvRedact.length > 0) claim.secrets.run_env_redact = runEnvRedact; else delete claim.secrets.run_env_redact;
        }
      } else {
        validateEvalOutputGuard(claim, true);
      }
      // PRD #1230 M4: a present-but-malformed maintainer-pending projection fails the claim closed.
      if (isRecord(claim) && isRecord(claim.config) && Object.hasOwn(claim.config, "completion_pending")) {
        const pending = decodeCompletionPending(claim.config.completion_pending);
        if (pending.kind !== "ok") throw new Error("malformed completion_pending on claim");
        claim.config.completion_pending = pending.pending;
      }
      if ((marker === "cross_check") !== (isRecord(claim) && claim.kind === "cross_check")) {
        throw new Error("cross-check claim marker and kind disagree");
      }
      deadline.throwIfAborted();
      validateClaimMemory(claim);
      dropMalformedMemoryParkReference(claim, claimLog);
      this.dropUnknownDefaultEffort(claim, claimLog);
      if (isRecord(claim)) normalizePolicyPreserveClaim(claim as unknown as Record<string, unknown>);
      if (isRecord(claim) && claim.inventory_guarded !== undefined &&
          (typeof claim.inventory_guarded !== "boolean" ||
           (claim.inventory_guarded === true &&
            (!Number.isSafeInteger(claim.claim_generation) || (claim.claim_generation ?? 0) <= 0 ||
             !this.hasFeature("recovery_inventory_v1"))))) {
        throw new Error("malformed or contradictory inventory guard claim");
      }
      if (this.inventoryGuardedClaims.has(`${claim?.run_id}:${claim?.claim_generation}`) && claim.inventory_guarded !== true) {
        throw new Error("guarded generation cannot downgrade its claim assertion");
      }
      if (claim?.inventory_guarded === true) this.inventoryGuardedClaims.add(`${claim.run_id}:${claim.claim_generation}`);
      // Legacy lane envelopes may omit the candidate; CrossCheckRunner refuses those
      // before opening a reader. A present candidate always uses stage-specific validation.
      if (claim?.kind === "cross_check" && claim.cross_check !== undefined) {
        claim.cross_check = decodeCrossCheckClaim(claim.cross_check);
      }
      // The header and the field must agree, and the field is a plan cross-check claim's alone.
      const hasSteeringField = isRecord(claim) && claim.cross_check_owner_steering !== undefined;
      if ((steeringHeader !== null) !== hasSteeringField ||
          (hasSteeringField && (claim.kind !== "cross_check" || steeringAllowance === 0))) {
        throw new Error("owner steering header and field disagree");
      }
      if (hasSteeringField) claim.cross_check_owner_steering = decodeOwnerSteering(claim.cross_check_owner_steering, claim.cross_check?.stage);
      // PRD #1798 D9: the pr_description is validated or dropped, never cast (decodePrState, the
      // same check as the bind / lookup / ack responses). The warning carries the run id only,
      // never the value (untrusted text). The isRecord guard keeps a `null` (or other non-object)
      // 200 body returning as it did before this check existed, rather than throwing here.
      if (isRecord(claim) && claim.pr_description !== undefined) {
        const pr = decodePrState(claim.pr_description);
        if (pr === undefined) {
          delete claim.pr_description;
          claimLog.warn("claim pr_description is malformed; ignoring it", { run_id: claim.run_id });
        } else {
          claim.pr_description = pr;
        }
      }
      // PRD 4173: `issue_key` is a string or absent. A present non-string (null, number, object) is
      // normalised to "" rather than dropped: its presence still marks the run linked and so
      // non-closing (fail closed), and linkedIssueKey renders "the linked issue" for it.
      if (isRecord(claim) && claim.issue_key !== undefined && typeof claim.issue_key !== "string") {
        claim.issue_key = "";
        claimLog.warn("claim issue_key is not a string; treating the run as linked without a key", { run_id: claim.run_id });
      }
      if (incarnation === this.completionIncarnation && isRecord(claim) && terminalUUID(claim.run_id) && terminalGeneration(claim.claim_generation) && claim.claim_generation > 0) {
        const kind = claim.kind ?? "issue";
        const branch = kind === "issue" && Number.isSafeInteger(claim.issue_iid) && (claim.issue_iid ?? 0) > 0
          ? `agent/issue-${claim.issue_iid}`
          : kind === "self_improve" ? `uzi/self-improve/${claim.run_id.toLowerCase()}`
          : kind === "mr_rework" ? claim.branch : undefined;
        const key = `${claim.run_id}:${claim.claim_generation}`;
        // Retain only bounded primitives. Missing legacy fields keep their fallback; malformed
        // provenance retains a refusal marker so this generation cannot become an unknown claim.
        const repo = isRecord(claim.repo) ? claim.repo : undefined;
        const repoId = repo?.id;
        const forgeType = repo?.forge_type === undefined ? "gitlab" : repo.forge_type;
        const valid = (claim.repo === undefined || repo !== undefined) &&
          (repoId === undefined || (terminalUUID(repoId) && repoId === repoId.toLowerCase())) &&
          completionForgeType(forgeType) &&
          (branch === undefined || (completionSafeIdentifier(branch) && Buffer.byteLength(branch, "utf8") <= 2048));
        const eligible = ["issue", "mr_rework", "self_improve"].includes(kind);
        const prior = this.completionClaims.get(key);
        if (ticket.exclusions.has(key)) {
          // This request preceded retirement of this exact identity.
        } else if (!eligible) {
          this.rememberIneligibleCompletionClaim(key);
        } else if (this.allowCompletionBinding(key)) {
          const next = {
            repoId: repoId as string | undefined, forgeType: forgeType as string, branch: branch as string | undefined,
            eligible: true, guarded: claim.inventory_guarded === true,
          };
          this.completionClaims.set(key, !valid || prior === null ||
            (prior !== undefined && JSON.stringify(prior) !== JSON.stringify(next)) ? null : next);
        }
      }
      this.bindCodexAdmission(claim, admissionEpoch);
      return claim;
    } catch (error) {
      if (guardMarked && !(error instanceof EvalOutputGuardError)) throw new EvalOutputGuardError("eval_output_guard_claim");
      throw error;
    } finally { this.endCompletionObservation(ticket); }
  }

  /** Claim the oldest queued CHAT run for this worker's user (the disjoint chat
   *  lane, PRD #39 Decision 4). Returns null on 204 (chat queue idle). Runs as an
   *  independent loop concurrently with claimRun. */
  async claimChat(): Promise<ChatClaimResponse | null> {
    const path = `${WORKER_API_PREFIX}/runs/claim?lane=chat`;
    const res = await this.fetchRaw("POST", path, {});
    if (res.status === 204) return null;
    if (res.status >= 400) throw await this.toError("POST", path, res);
    const wire: unknown = JSON.parse(await readBoundedText(res, CLAIM_RESPONSE_MAX_BYTES, true));
    if (isRecord(wire) && wire.kind === "eval_holdout") throw new Error("eval_holdout requires a dedicated claim lane");
    const claim = wire as ChatClaimResponse;
    if (isRecord(claim) && (!Number.isSafeInteger(claim.worker_recovery_episode) ||
        (claim.worker_recovery_episode as number) < 0)) delete claim.worker_recovery_episode;
    if (isRecord(claim) && (!Number.isSafeInteger(claim.worker_recovery_owner_episode) ||
        (claim.worker_recovery_owner_episode as number) < 0)) delete claim.worker_recovery_owner_episode;
    if (isRecord(claim) && isRecord(claim.secrets)) {
      const provider = decodeProviderBinding(claim.secrets);
      if (provider) {
        this.requireProviderCapability(provider.engine, undefined, false, providerBindingHasEffort(provider));
        claim.secrets.provider = provider;
      }
    }
    validateClaimMemory(claim);
    this.dropUnknownDefaultEffort(claim);
    return claim;
  }

  /** A provider claim requires the capability this registration advertised: Claude needs
   *  claude_provider_v1; Codex needs codex_provider_v1 together with the Codex harness and runtime
   *  v2 (the api's claim SQL clause checks codex_provider_v1; its Go admission checks the trio of
 *  provider, harness and runtime v2), else the lane refuses. A Claude JUDGE claim (PRD #4322 M1a)
 *  additionally needs claude_provider_judge_v1, a Claude provider JOB claim (PRD #4322 M1b)
 *  claude_provider_job_v1 (and, when `isolated` is set because the claim is profile-bound, i.e. carries
 *  `isolated_fetch`, also claude_provider_isolated_v1: PRD #4322 M3), and a Claude provider CROSS-CHECK
 *  claim (PRD #4322 M2) claude_provider_checker_v1, on this registration; a Codex JUDGE claim (issue #4574)
 *  additionally needs codex_provider_judge_v1, and a Codex CROSS-CHECK claim (issue #4574 M2)
 *  codex_provider_checker_v1. A Claude EVAL GRADE claim is gated by claude_provider_judge_v1, not by
 *  the Claude checker capability, whereas a Codex eval grade claim needs the Codex checker one. A binding
 *  whose model map carries an `effort` on any entry (`effortBearing`, issue #5115) additionally needs
 *  provider_model_effort_v1 on this registration, on either engine and every lane. */
  private requireProviderCapability(engine: "claude" | "codex", kind?: string, isolated = false, effortBearing = false): void {
    if (kind === "eval_grade" && !this.hasEvalGradeProviderCapability) {
      throw new ProviderBindingError("eval grade capability not advertised");
    }
    if (engine === "codex") {
      if (!this.hasCodexProviderCapability) throw new ProviderLaneUnsupportedError();
      if (kind === "judge" && !this.hasCodexProviderJudgeCapability) throw new ProviderBindingError("judge capability not advertised");
      if ((kind === "cross_check" || kind === "eval_grade") && !this.hasCodexProviderCheckerCapability) throw new ProviderBindingError("checker capability not advertised");
      if (effortBearing && !this.hasProviderModelEffortCapability) throw new ProviderBindingError("effort capability not advertised");
      return;
    }
    if (!this.hasClaudeProviderCapability) throw new ProviderBindingError("capability not advertised");
    if ((kind === "judge" || kind === "eval_grade") && !this.hasClaudeProviderJudgeCapability) throw new ProviderBindingError("judge capability not advertised");
    if (kind === "job" && !this.hasClaudeProviderJobCapability) throw new ProviderBindingError("job capability not advertised");
    if (kind === "job" && isolated && !this.hasClaudeProviderIsolatedCapability) throw new ProviderBindingError("isolated job capability not advertised");
    if (kind === "cross_check" && !this.hasClaudeProviderCheckerCapability) throw new ProviderBindingError("checker capability not advertised");
    if (effortBearing && !this.hasProviderModelEffortCapability) throw new ProviderBindingError("effort capability not advertised");
  }

  /** Claim guard (PRD #3247): a `config.default_effort` outside the closed HARNESS_EFFORTS set
   *  (the server-side `runtime` token, an unknown level, "" or a non-string) is deleted so the
   *  harness falls back to its own default. The warning never echoes the untrusted value. */
  private dropUnknownDefaultEffort(claim: unknown, log = this.log): void {
    if (!isRecord(claim) || !isRecord(claim.config) || !Object.hasOwn(claim.config, "default_effort")) return;
    if (isHarnessEffort(claim.config.default_effort)) return;
    delete claim.config.default_effort;
    // Issue #5115: the built-in flag describes the level just dropped, so it goes with it.
    delete claim.config.default_effort_builtin;
    log.warn("claim default_effort outside the closed effort set; dropped", {
      run_id: claim.run_id,
    });
  }

  /**
   * The send-gate for `claim_generation` (PRD #1247 fix round). `0` is chat's legacy
   * sentinel and is NEVER sent (the batcher passes `this.generation`, default 0, and
   * ChatRunner sets `generation: 0`; any CLAIMED work run is generation >= 1). A
   * `credential_switch_v1` capability worker stamps OPTIMISTICALLY — its runs are fenced
   * server-side, and a one-shot register may have missed the negotiated feature under
   * rollout skew — while a non-capability (#1391-era) worker keeps the feature gate.
   */
  private includeClaimGeneration(generation?: number): boolean {
    return (
      generation !== undefined &&
      generation > 0 &&
      (this.hasCredentialSwitchCapability || this.hasFeature("claim_generation_fence"))
    );
  }

  /**
   * PRD #1809 D6: whether a /state report for a run at `generation` would carry
   * `claim_generation` on the wire (the send-gate above). The data-volume-full park is fenced
   * on it server-side and 400s without it, so the runner takes that park only when this is true
   * (never for a chat claim, whose generation is the legacy 0).
   */
  stampsClaimGeneration(generation?: number): boolean {
    return this.includeClaimGeneration(generation);
  }

  /** Issue #4838: whether the api advertised the forge-auth publication hold and a report at `generation` would
   *  carry a positive, stampable `claim_generation`. Both must hold for every send of that park. */
  canHoldPublicationForgeAuth(generation?: number): boolean {
    return this.hasFeature(PUBLICATION_HOLD_FORGE_AUTH_FEATURE) && Number.isSafeInteger(generation) &&
      (generation ?? 0) > 0 && this.includeClaimGeneration(generation);
  }

  /**
   * Run `send(includeField)` with the shared skew-safe fallback (PRD #1247 fix round).
   * REUSABLE: a later milestone drives the completion RPCs through it too. When `included`
   * is true and the api answers the EXACT strict-decode 400 (a rolled-back api that
   * strict-decodes `claim_generation` as an unknown field, `isStrictDecodeError`), retry
   * ONCE with the field stripped and classify only that second response; a capability
   * worker stays OPTIMISTIC (features NOT cleared) so the next request self-recovers once
   * the api rolls forward, while a non-capability worker calls clearFeatures() (today's
   * sticky behavior). A genuine (non-strict-decode) 400 — e.g. an unstorable/invalid
   * message — propagates unchanged, so it is never mistaken for a rollback and the field
   * is never stripped off a genuine-poison request. Guarded eval sends require the
   * exact generation and must disable this fallback.
   */
  private async withGenerationFallback<T>(
    included: boolean,
    send: (includeField: boolean) => Promise<T>,
    requireFence = false,
  ): Promise<T> {
    try {
      return await send(included);
    } catch (err) {
      if (requireFence || !included || !isStrictDecodeError(err)) throw err;
      if (!this.hasCredentialSwitchCapability) this.clearFeatures();
      return await send(false);
    }
  }

  async postMessages(
    runId: string,
    messages: OutgoingMessage[],
    generation?: number,
    signal?: AbortSignal,
  ): Promise<void> {
    if (messages.length === 0) return;
    const evalGuard = currentEvalOutputGuard(runId);
    evalGuard?.requireGeneration(generation);
    const path = `${WORKER_API_PREFIX}/runs/${runId}/messages`;
    // PRD #1247 fix round: stamp the claim generation through the shared send-gate. A
    // credential_switch_v1 capability worker stamps OPTIMISTICALLY (its runs are fenced
    // server-side, so a register that missed the negotiated `claim_generation_fence`
    // feature under rollout skew must not silently drop the fence); a non-capability
    // (#1391-era) worker keeps the feature gate. `0` is chat's legacy sentinel and is
    // never sent. For unguarded runs, an EXACT strict-decode 400 from a rolled-back api
    // strips the field and retries the identical batch once. The batcher classifies only that
    // second response, so it sees exactly one outcome. A capability worker does NOT clear
    // its features on the fallback (it stays optimistic, so the next batch self-recovers
    // once the api rolls forward); a non-capability worker clears them (sticky, as today).
    // A genuine unstorable/invalid-message 400 has a DIFFERENT body and propagates
    // unchanged, so the batcher's bisection still runs and the generation is never
    // stripped off a genuine-poison batch.
    const included = evalGuard !== undefined || this.includeClaimGeneration(generation);
    await this.withGenerationFallback(included, (includeField) => {
      const body: MessagesRequest = { messages };
      if (includeField) body.claim_generation = generation;
      return this.postEvalUsageJSON(runId, path, body, signal);
    }, evalGuard !== undefined);
  }

  /**
   * Issue #2014 (ADR-2014 D3): post one usage-tail report (POST /worker/runs/{id}/usage). The claim
   * generation follows the same send gate and fallback as postMessages. The fallback
   * applies only to unguarded runs. `signal` aborts the request if the drain runs out of time.
   * The recorder branches on the RequestError status and typed `reason` for 4xx/5xx.
   */
  async postUsage(
    runId: string,
    body: UsageWireRequest,
    generation?: number,
    signal?: AbortSignal,
  ): Promise<void> {
    if (body.messages.length === 0 && body.legs.length === 0) return;
    const evalGuard = currentEvalOutputGuard(runId);
    evalGuard?.requireGeneration(generation);
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/usage`;
    const included = evalGuard !== undefined || this.includeClaimGeneration(generation);
    await this.withGenerationFallback(included, (includeField) => {
      const wire: UsageWireRequest & { claim_generation?: number } = { ...body };
      if (includeField) wire.claim_generation = generation;
      return this.postEvalUsageJSON(runId, path, wire, signal);
    }, evalGuard !== undefined);
  }

  private async postEvalUsageJSON(runId: string, path: string, body: unknown, signal?: AbortSignal): Promise<unknown> {
    const guard = currentEvalOutputGuard(runId);
    if (!guard) return this.postJSON(path, body, this.httpTimeoutMs, signal);
    const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal);
    if (res.status >= 400) throw await this.toError("POST", path, res);
    if (ownedResponses.has(res)) await discardResponse(res);
    else if (res.body) void res.body.cancel().catch(() => undefined);
    if (res.status !== 204) guard.refuse();
  }

  async codeCrossCheckStatus(runId: string, generation: number, signal?: AbortSignal): Promise<CodeCrossCheckStatus> {
    return decodeCodeCrossCheckStatus(await this.getJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-checks/code/latest?claim_generation=${generation}`,
      undefined, CROSS_CHECK_RESPONSE_MAX_BYTES, signal));
  }

  async submitCodeCrossCheck(runId: string, generation: number,
    snapshot: { head_commit: string; base_commit: string; repo_instructions_commit?: string } | { reason_class: "snapshot_failed" | "worker_unsupported" },
    signal?: AbortSignal,
    /** PRD #2170: the consent this submit was built under and, when on, the CLAUDE.md read at
     *  repo_instructions_commit (base_commit for legacy adapters). Only a snapshot submit carries them; the server refuses them on a pre-snapshot failure. */
    instructions?: CodeCrossCheckInstructions): Promise<CodeCrossCheckStatus> {
    return decodeCodeCrossCheckStatus(await this.postJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-checks`,
      { stage: "code", claim_generation: generation, ...snapshot, ...instructions },
      this.httpTimeoutMs, signal, CROSS_CHECK_RESPONSE_MAX_BYTES));
  }

  async reportCodeCrossCheckDispositions(lead: string, generation: number,
    batch: CodeCrossCheckDispositionBatch, signal?: AbortSignal): Promise<CodeCrossCheckStatus> {
    if (!Number.isSafeInteger(generation) || generation <= 0) throw new Error("invalid code cross-check generation");
    decodeCodeCrossCheckDispositions(batch);
    return decodeCodeCrossCheckStatus(await this.postJSON(`${WORKER_API_PREFIX}/runs/${lead}/cross-checks/code/dispositions`,
      { claim_generation: generation, dispositions: batch }, this.httpTimeoutMs, signal, CROSS_CHECK_RESPONSE_MAX_BYTES));
  }

  async reportCodeCrossCheckVerdict(runId: string, generation: number,
    result: { outcome: "completed" | "failed"; reason_class?: string; findings: CodeFinding[]; coverage?: CodeCoverage }, signal?: AbortSignal): Promise<void> {
    decodeCodeFindings(result.findings);
    if (result.coverage !== undefined) decodeCodeCoverage(result.coverage);
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-check-verdict`,
      { claim_generation: generation, ...result }, this.httpTimeoutMs, signal, CROSS_CHECK_RESPONSE_MAX_BYTES);
  }

  async submitPlanCrossCheck(runId: string, claimGeneration: number, candidate: PlanCrossCheckCandidate, signal?: AbortSignal, round = 1): Promise<PlanCrossCheckResponse> {
    if (!crossCheckRound(round)) throw new Error("invalid cross-check round");
    // Frozen enrollment selects server history; do not resend the canonical criteria.
    const { semantic_candidate: _semantic, ...request } = candidate;
    return decodePlanCrossCheckResponse(await this.postJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-checks`,
      { ...request, stage: "plan", claim_generation: claimGeneration, round },
      this.httpTimeoutMs, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, false, { generation: claimGeneration, round }), claimGeneration, round);
  }

  /** One observation per candidate/attempt; no retry or generation/proof downgrade. */
  async publicationContext(runId: string, request: PublicationContextRequest, signal?: AbortSignal): Promise<PublicationContextResponse> {
    const body = { ...request };
    validatePublicationContextRequest(runId, body);
    if (!this.hasFeature("refresh_publication_context_v1")) throw new Error("publication context feature unavailable");
    const owned = AbortSignal.any([...(signal ? [signal] : []), AbortSignal.timeout(this.httpTimeoutMs)]);
    try {
      return decodePublicationContext(await this.postJSON(
        `${WORKER_API_PREFIX}/runs/${runId}/publication-context`,
        body, this.httpTimeoutMs, owned, 16 * 1024, true), runId, body);
    } catch {
      owned.throwIfAborted();
      throw new Error("publication context unavailable");
    }
  }

  private semanticRequestSignal(generation: number, signal?: AbortSignal): AbortSignal {
    if (!Number.isSafeInteger(generation) || generation <= 0) throw new Error("invalid semantic claim generation");
    return AbortSignal.any([...(signal ? [signal] : []), AbortSignal.timeout(this.httpTimeoutMs)]);
  }

  async submitSemanticCandidate(runId: string, generation: number,
    structural: PlanCrossCheckCandidate, proposal: import("./semantic-plan.js").SemanticSubmission | undefined,
    sources: readonly unknown[], signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticCandidateResponseSchema.parse(await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/candidate`,
      { claim_generation: generation, structural, proposal, sources }, this.httpTimeoutMs, owned, SEMANTIC_ENVELOPE_MAX_BYTES, true));
  }

  async semanticCoverageStatus(runId: string, generation: number, signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticCoverageStatusSchema.parse(await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/coverage?claim_generation=${generation}`,
      undefined, 128 * 1024, owned));
  }

  async reserveSemanticCoverage(runId: string, generation: number, request: SemanticReserveRequest, signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticReservationSchema.parse(await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/coverage/reserve`,
      { claim_generation: generation, ...request }, this.httpTimeoutMs, owned, SEMANTIC_ENVELOPE_MAX_BYTES, true));
  }

  async settleSemanticCoverage(runId: string, generation: number, request: SemanticSettleRequest, signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticCoverageStatusSchema.parse(await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/coverage/settle`,
      { claim_generation: generation, ...request }, this.httpTimeoutMs, owned, 128 * 1024, true));
  }

  async publishSemanticCoverage(runId: string, generation: number, request: SemanticPublishRequest, signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticCoverageStatusSchema.parse(await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/coverage/publish`,
      { claim_generation: generation, ...request }, this.httpTimeoutMs, owned, 128 * 1024, true));
  }

  /** PRD #1230 D5: record one drift observation. Detection only; the caller treats any throw as "not observed". */
  async postSemanticObservation(runId: string, generation: number, request: SemanticObservationRequest, signal?: AbortSignal) {
    const owned = this.semanticRequestSignal(generation, signal);
    return semanticObservationRecordSchema.parse(await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/semantic/observation`,
      { claim_generation: generation, ...request }, this.httpTimeoutMs, owned, SEMANTIC_OBSERVATION_RESPONSE_MAX_BYTES, true));
  }

  async planCrossCheckStatus(runId: string, claimGeneration: number, round = 1, signal?: AbortSignal): Promise<PlanCrossCheckResponse> {
    if (!crossCheckRound(round)) throw new Error("invalid cross-check round");
    return decodePlanCrossCheckResponse(await this.getJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-checks/plan/${round}?claim_generation=${claimGeneration}`,
      undefined, CROSS_CHECK_RESPONSE_MAX_BYTES, signal, { generation: claimGeneration, round }), claimGeneration, round);
  }

  async planCrossCheckLatest(runId: string, generation: number, signal?: AbortSignal): Promise<PlanCrossCheckLatestMetadata> {
    return decodePlanCrossCheckLatestMetadata(await this.getJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-checks/plan/latest?claim_generation=${generation}`,
      undefined, CROSS_CHECK_RESPONSE_MAX_BYTES, signal));
  }

  async reportCrossCheckVerdict(runId: string, claimGeneration: number, result:
    ({ verdict: "approve"; reason_class: "approve" } | { verdict: "revise"; reason_class: "revise" }
      | { verdict: "block"; reason_class: "block" } | { verdict: "failed";
          reason_class: "malformed" | "model_error" | "model_timeout" | "checker_unavailable" | "confinement_failed" })
    & PlanCrossCheckFindings, signal?: AbortSignal): Promise<void> {
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${runId}/cross-check-verdict`,
      { claim_generation: claimGeneration, ...result },
      this.httpTimeoutMs, signal, CROSS_CHECK_RESPONSE_MAX_BYTES);
  }

  /** Checked plan writes never downgrade their immutable generation or gate identity. */
  async reportPlanCrossCheckGateState(runId: string, body: PlanCrossCheckStateRequest, signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void }): Promise<StateAck> {
    if (!Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
        !this.serverFeatures.has("gate_revision_v1"))
      throw new Error("checked plan state requires generation and gate_revision_v1");
    return this.reportStateOnce(runId, `${WORKER_API_PREFIX}/runs/${runId}/state`, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES,
      undefined, undefined, undefined, opts?.dispatchGuard);
  }

  /** Semantic authority fields never downgrade; advisory observations negotiate separately. */
  async reportSemanticPlanGateState(runId: string, body: PlanCrossCheckStateRequest, signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void }): Promise<StateAck> {
    const frozen: PlanCrossCheckStateRequest = JSON.parse(JSON.stringify(body));
    if (!Number.isSafeInteger(frozen.claim_generation) || (frozen.claim_generation ?? 0) <= 0 ||
        !this.hasFeature("claim_generation_fence") || !this.hasFeature("gate_revision_v1") ||
        !/^[0-9a-f]{64}$/.test(frozen.candidate_digest ?? "") ||
        (frozen.status !== "running" && frozen.status !== "awaiting_approval") ||
        (frozen.status === "awaiting_approval" && !frozen.presentation_id))
      throw new Error("semantic plan state requires exact candidate, generation and gate negotiation");
    const ack = await this.reportStateOnce(runId, `${WORKER_API_PREFIX}/runs/${runId}/state`, frozen, signal,
      SEMANTIC_GATE_ACK_MAX_BYTES, undefined, undefined, undefined, opts?.dispatchGuard);
    if (ack.semanticGateMalformed) throw new Error("malformed semantic presentation ACK");
    if (ack.applied && (ack.runId !== runId || ack.status !== frozen.status || ack.staleClaim))
      throw new Error("semantic state ACK does not confirm the requested run and status");
    if (ack.applied && frozen.status === "awaiting_approval") {
      const gate = ack.semanticGate;
      if (ack.status !== "awaiting_approval" || ack.staleClaim || !gate ||
          gate.semantic_approval.presentation_revision !== ack.gateRevision ||
          gate.semantic_approval.claim_generation !== frozen.claim_generation ||
          gate.semantic_approval.candidate_digest !== frozen.candidate_digest)
        throw new Error("semantic presentation ACK does not match candidate and claim");
    }
    return ack;
  }

  /** One bounded attempt. No legacy /state fallback or generation downgrade is safe here. */
  async reportPolicyHold(runId: string, body: import("./protocol.js").PolicyHoldRequest, signal?: AbortSignal): Promise<import("./protocol.js").PolicyHoldReply> {
    const request = validatePolicyHoldRequest(body);
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/policy-hold`;
    const res = await this.fetchRaw("POST", path, request, this.httpTimeoutMs, signal);
    if (res.status !== 200 && res.status !== 409) throw await this.toError("POST", path, res);
    const reply = decodePolicyHoldReply(JSON.parse(await readBoundedText(res, POLICY_HOLD_MAX_BYTES, true, signal)), request);
    if ((res.status === 409) !== (reply.disposition === "pending")) throw new Error("invalid policy hold HTTP disposition");
    return reply;
  }

  /** One bounded attempt (the caller owns any retry). 409 is the typed `pending` disposition. The record
   *  only enables a later server-side supersede; it never clears the preserve-only requirement. A lost
   *  reply may still have committed the record, so whether a supersede is allowed depends only on the
   *  server's own predicates, never on this worker having seen a confirmation; a new claim generation
   *  re-verifies before any supersede. */
  async reportPolicyRecoveryVerified(runId: string, body: PolicyRecoveryVerifiedRequest, signal?: AbortSignal): Promise<PolicyRecoveryVerifiedReply> {
    const request = validatePolicyRecoveryVerifiedRequest(body);
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/policy-recovery-verified`;
    const res = await this.fetchRaw("POST", path, request, this.httpTimeoutMs, signal);
    if (res.status !== 200 && res.status !== 409) throw await this.toError("POST", path, res);
    const reply = decodePolicyRecoveryVerifiedReply(
      JSON.parse(await readBoundedText(res, POLICY_RECOVERY_VERIFIED_MAX_BYTES, true, signal)));
    if ((res.status === 409) !== (reply.disposition === "pending")) throw new Error("invalid policy recovery verification HTTP disposition");
    return reply;
  }

  /**
   * Report a run state and return what the server made of it. Every report —
   * terminal (completed/failed) and non-terminal (running/awaiting_approval/
   * limit_wait) alike — is retried with bounded backoff on transient failures: the
   * server transition is idempotent, so a retried non-terminal report is safe
   * (PRD: "/state is retried with backoff"), and a terminal report *must* reach the
   * server. An "already terminal" server response (409, or a 4xx body mentioning
   * terminal) does not throw, so a lost ack / duplicate replay is safe. A
   * 4xx is otherwise fatal.
   *
   * A durability-boundary caller supplies its permit signal. It cancels the
   * in-flight request and any retry backoff, so the boundary awaits real request
   * settlement without multiplying its own deadline by this retry schedule.
   *
   * The RESULT used to be discarded. It is now returned, because `limit_wait`
   * (PRD #35) is the first report whose consequence is that the caller SKIPS
   * filesystem cleanup — so "did this actually park?" stopped being rhetorical.
   * Read the warning on StateAck before branching on it: the answer is
   * `status === "limit_wait"`, never `applied`.
   *
   * 200 and 409 are both read for their body rather than routed through
   * postJSON/RequestError. That is deliberate: RequestError truncates bodies at
   * 4096 chars (toError), and a RunDTO carrying plan_md exceeds that comfortably,
   * so parsing a 409's status back out of the error text would work in tests and
   * fail on real runs.
   */
  async reportState(runId: string, body: PlanCrossCheckStateRequest, signal?: AbortSignal,
    options?: { iterationCancellation?: true; registrationEpoch?: number; checkpointPublication?: CheckpointPublicationInput; retainedHandoffSessionId?: string;
      /** Issue #5162: runs synchronously at the start of every dispatch of this report (each transient retry,
       *  each strict-decode resend and each variant included) and immediately before the transport call; a
       *  throw rejects before it, so a report the caller has since forbidden is never sent. Without it every
       *  send is unchanged. A `TerminalReportUnresolvedError` is rethrown as is, never retried or rewrapped. */
      dispatchGuard?: () => void }): Promise<StateAck> {
    const path = `${WORKER_API_PREFIX}/runs/${runId}/state`;
    const guard = options?.dispatchGuard;
    const evalGuard = currentEvalOutputGuard(runId);
    evalGuard?.requireGeneration(body.claim_generation);
    if (options?.iterationCancellation) {
      // Snapshot before any asynchronous work; only the iteration sink cancellation
      // may bypass compatibility negotiation, with its exact claim authority intact.
      const frozen = Object.freeze(structuredClone(body));
      if (frozen.status !== "failed" || frozen.failure_reason !== "run cancelled" ||
          !Number.isSafeInteger(frozen.claim_generation) || (frozen.claim_generation ?? 0) <= 0 ||
          (frozen.session_id !== undefined && typeof frozen.session_id !== "string") ||
          Object.keys(frozen).some(key => !["status", "failure_reason", "claim_generation", "session_id"].includes(key)))
        throw new Error("iteration cancellation requires exact cancellation body and positive generation");
      this.sealCodexAdmission(path, frozen);
      return this.reportStateOnce(runId, path, frozen, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    }
    this.sealCodexAdmission(path, body);
    if ((body.status as string) === CREDENTIAL_SWITCH_UNCERTAIN_STATE) {
      // Issue #4201: fenced on the current registration and on the switch operation; never
      // downgraded or retried unqualified, because an api without the feature cannot decode it.
      const nonce = this.registerNonce;
      if ((!this.hasFeature(CREDENTIAL_SWITCH_APPLY_FEATURE) && !this.supportsInPlaceCodexCredentialSwitch()) || !nonce ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
          typeof body.op_id !== "string" || body.op_id === "")
        throw new ReportPreconditionError("credential switch uncertain report requires the Claude apply feature or Codex negotiation, a registration nonce, a positive claim_generation and an op_id");
      return this.reportStateOnce(runId, path, { ...body, register_nonce: nonce }, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    }
    if (body.op_id !== undefined) {
      if (body.status !== "credential_switch_failed" && body.status !== "credential_switch_held")
        throw new Error("op_id is only valid on credential switch failed, held and uncertain reports");
      // An api without the feature strict-decodes the report: keep the pre-#4201 shape for it.
      if (!this.hasFeature(CREDENTIAL_SWITCH_APPLY_FEATURE) && !this.supportsInPlaceCodexCredentialSwitch()) {
        const { op_id: _opId, ...withoutOp } = body;
        body = withoutOp;
      } else if (body.status === "credential_switch_failed") {
        // The api fences an op-carrying failed report on the current registration: a missing or stale
        // nonce is a not-applied 409 that changes nothing. The v1 shape above carries none.
        const nonce = this.registerNonce;
        if (!nonce) throw new ReportPreconditionError("credential switch failed report with an op_id requires a registration nonce");
        body = { ...body, register_nonce: nonce };
        if (this.supportsInPlaceCodexCredentialSwitch()) {
          if (typeof body.op_id !== "string" || body.op_id === "" ||
              !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0)
            throw new ReportPreconditionError("Codex switch failed report requires a positive claim_generation and an op_id");
          // Codex operation clears must retain their fences through strict-decode refusal.
          return this.reportStateOnce(runId, path, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
        }
      }
    }
    if (body.require_no_switch_pending !== undefined || body.require_claimed_source !== undefined)
      return this.reportRetainedHandoffOnce(runId, path, body, signal, options);
    if (body.source_publication !== undefined) {
      // Snapshot nested proof once, before either transport retries or caller mutation.
      const outbound: PlanCrossCheckStateRequest = Object.freeze(structuredClone(body));
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, outbound, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (err) {
        if (!evidence.ambiguous && evidence.refusals > 0 && err instanceof StateDecodeRefusalError)
          throw new StateReportUnappliedError(runId, err);
        throw err;
      }
    }
    if (body.recovery_cause === "codex_idle_stall") {
      // Freeze the negotiated obligation before generic generation/progress fallbacks.
      const outbound: PlanCrossCheckStateRequest = Object.freeze(structuredClone(body));
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, outbound, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (error) {
        if (!evidence.ambiguous && evidence.refusals > 0 && error instanceof StateDecodeRefusalError)
          throw new StateReportUnappliedError(runId, error);
        if (error instanceof TerminalReportUnresolvedError) throw error;
        if (evidence.refusedAfterAmbiguity) throw new Error("Codex idle park outcome uncertain", { cause: error });
        throw error;
      }
    }
    if (body.recovery_phase !== undefined || body.publication_surface !== undefined ||
        body.publication_step !== undefined || body.handoff_checkpoint_tip !== undefined ||
        body.publication_hold_reason !== undefined) {
      // Issue #1324: the publication-phase forge park. The api refuses an enrolled run's untyped park
      // and a typed park without an enrollment, so this report can neither degrade to an untyped one
      // nor drop its generation fence: it is sent exactly as given, once, or not at all.
      // Not gated on the advertised feature: the api accepts a typed publication park whatever its
      // switch says, and refuses an enrolled run's untyped park, so a park must never be withheld.
      // Issue #1324 M5: an owner HOLD is the same report with a hold reason and NO surface or step (the api
      // refuses a hold that names either, and a park that names neither).
      const hold = body.publication_hold_reason !== undefined;
      const forgeOutage = !hold &&
        (body.publication_surface === "git" || body.publication_surface === "api") &&
        (body.publication_step === "floor_refresh" || body.publication_step === "push" || body.publication_step === "mr_create");
      const validHold = hold && PUBLICATION_HOLD_REASONS.has(body.publication_hold_reason!) &&
        body.publication_surface === undefined && body.publication_step === undefined;
      if (body.status !== "recovery_wait" ||
          body.recovery_cause !== "forge_unreachable" || body.recovery_phase !== "publication" ||
          !(forgeOutage || validHold) ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) < 1 ||
          (body.handoff_checkpoint_tip !== undefined && !/^[0-9a-f]{40}$/.test(body.handoff_checkpoint_tip)))
        throw new Error("publication park requires a forge_unreachable recovery_wait, a surface and a step (or a hold reason and neither) and a positive generation");
      if (body.publication_hold_reason === "publication_forge_auth_rejected" &&
          !this.canHoldPublicationForgeAuth(body.claim_generation))
        throw new PublicationAuthHoldUnavailableError("api does not advertise the forge-auth hold");
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, Object.freeze({ ...body }), signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (error) {
        if (error instanceof TerminalReportUnresolvedError) throw error;
        if (evidence.refusedAfterAmbiguity) throw new Error("publication park outcome uncertain", { cause: error });
        // Issue #4838: the api answers 503 publication_hold_unavailable only when it could not park transactionally and
        // wrote nothing, so the hold arm retains at once instead of reconciling through ownership reads.
        if (body.publication_hold_reason === "publication_forge_auth_rejected" && error instanceof RequestError &&
            error.status === 503) {
          let reason: unknown;
          try { reason = (JSON.parse(error.body) as { reason?: unknown }).reason; } catch { /* not the hold body */ }
          if (reason === "publication_hold_unavailable")
            throw new PublicationAuthHoldUnavailableError("the api could not park the hold", error);
        }
        throw error;
      }
    }
    if (body.recovery_cause === "retained_recovery_exhausted" ||
        body.recovery_cause === "retained_recovery_adoption_failed") {
      if (!this.hasFeature(`recovery_cause_${body.recovery_cause}`) ||
          body.status !== "recovery_wait" || !Number.isSafeInteger(body.claim_generation) ||
          (body.claim_generation ?? 0) < 1) throw new Error("retained recovery park requires support and a positive generation");
      // This contract cannot degrade to an unfenced or untyped recovery park on rollback.
      if (body.recovery_detail === "source_end_declined" &&
          (body.register_nonce !== this.sourceEndDeclinedRegistration(runId, body.claim_generation!) ||
           !body.register_nonce)) throw new Error("source end hold requires current running witness");
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      // Issue #4918: the display-only evidence fields are the newest members of this report. On the exact strict-decode
      // refusal strip ONLY them, remember that for this registration and resend ONCE through the SAME evidence object, so
      // an earlier ambiguous send still turns a later refusal into "outcome uncertain" below. A refusal of the resend
      // propagates as it always did.
      const first = this.retainedEvidenceDropped ? withoutRetainedEvidence(body) : body;
      try {
        try {
          return await this.reportStateOnce(runId, path, Object.freeze({ ...first }), signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
        } catch (error) {
          if (!isStrictDecodeError(error) || !(error instanceof StateDecodeRefusalError) ||
              (first.recovery_detail_reason === undefined && first.recovery_detail_finding === undefined)) throw error;
          this.retainedEvidenceDropped = true;
          this.log.warn("retained park evidence rejected by an api that cannot decode it; re-sent without it and stopped sending it for this registration", { run_id: runId });
          return await this.reportStateOnce(runId, path, Object.freeze({ ...withoutRetainedEvidence(first) }), signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
        }
      } catch (error) {
        if (error instanceof TerminalReportUnresolvedError) throw error;
        // A later validation refusal says nothing about an earlier possibly applied send.
        if (evidence.refusedAfterAmbiguity) throw new Error("retained recovery park outcome uncertain", { cause: error });
        throw error;
      }
    }
    if (body.recovery_cause === "anthropic_spend_limit") {
      // Issue #3767: an owner-held spend-limit park. Sent once, exactly as given, fenced: it never
      // takes the generic generation fallback or an untyped resend (an untyped park would be
      // auto-retried by the api against a limit that cannot clear). A definite 4xx refusal closes
      // only this feature's gate and propagates so the runner fails the run with the provider message.
      if (!this.hasFeature("recovery_cause_anthropic_spend_limit") || body.status !== "recovery_wait" ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) < 1)
        throw new SpendLimitParkUnsupportedError();
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, Object.freeze({ ...body }), signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (error) {
        if (error instanceof TerminalReportUnresolvedError) throw error;
        if (evidence.refusedAfterAmbiguity || evidence.definiteAfterAmbiguity)
          throw new Error("spend-limit park outcome uncertain", { cause: error });
        // Only an unsupported-protocol signal closes the gate: an unknown or server-only
        // recovery_cause reaches ErrInvalidState and the generic 400 (service.go, state-report
        // cause validation). Any other 4xx (404, a distinct 400, 401, ...) is about this run.
        if (isUnsupportedSpendLimitRefusal(error)) this.dropFeature("recovery_cause_anthropic_spend_limit");
        throw error;
      }
    }
    if (body.recovery_cause === "worker_memory_pressure") {
      // Snapshot once: caller mutation and transport retries cannot rebind this request.
      const outbound: PlanCrossCheckStateRequest = Object.freeze(JSON.parse(JSON.stringify(body)));
      const incarnation = this.memoryIncarnationValue;
      if (!this.hasFeature("worker_memory_pressure_v1") || !incarnation || !memoryUUID(runId) ||
          outbound.status !== "recovery_wait" || outbound.recovery_cause !== "worker_memory_pressure" ||
          outbound.require_running === true ||
          !memoryNonce(outbound.register_nonce) || outbound.register_nonce !== incarnation.register_nonce ||
          !memoryNatural(outbound.claim_generation) || outbound.claim_generation === 0 ||
          !memoryNatural(outbound.memory_episode)) throw memoryError();
      const binding = Object.freeze({ run_id: runId, worker_id: incarnation.worker_id,
        register_nonce: outbound.register_nonce, claim_generation: outbound.claim_generation,
        memory_episode: outbound.memory_episode });
      // No generation send gate or strict-decode downgrade: this park requires every fence.
      return this.reportStateOnce(runId, path, outbound, signal, CROSS_CHECK_RESPONSE_MAX_BYTES,
        undefined, { incarnation, binding }, undefined, guard);
    }
    if (body.status === "credential_switch_held" || body.status === "credential_switch_hold_settled") {
      // issue #3181: fenced on the current registration. The nonce is the one the most recent
      // register response returned; no generation send gate or strict-decode downgrade applies,
      // because an api without the feature would misread a hold as an ordinary status.
      const nonce = this.registerNonce;
      if (!this.hasFeature(CREDENTIAL_SWITCH_HOLD_FEATURE) || !nonce ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0)
        throw new ReportPreconditionError("credential switch hold report requires the credential_switch_hold feature, a registration nonce and a positive claim_generation");
      return this.reportStateOnce(runId, path, { ...body, register_nonce: nonce }, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    }
    if (body.status === "clarification_settled") {
      // Issue #3985: a settlement is not an ordinary running report. It is sent once, whole, and
      // never stripped, downgraded or re-sent as an unqualified `running` (the server refuses that
      // for a human-revise clarification), so it bypasses every legacy strip-and-retry path.
      if (!this.hasFeature(CLARIFICATION_REVISION_SETTLEMENT_FEATURE) ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
          !body.clarification_settlement)
        throw new Error("clarification settlement requires the clarification_revision_settlement_v1 feature, a positive claim_generation and clarification_settlement");
      return this.reportStateOnce(runId, path, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    }
    if (body.status === "followup_finalize") {
      // Issue #4479: sent whole or not at all, like a settlement. Never stripped, downgraded or
      // re-sent as another status: an api that does not know it answers the generic 400, which
      // propagates to the caller (the runner reads that as unconfirmed after an ambiguous send).
      if (!this.hasFeature(FOLLOWUP_FINALIZE_ADMISSION_FEATURE) ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
          !Number.isSafeInteger(body.followup_park_seq) || (body.followup_park_seq ?? 0) <= 0)
        throw new ReportPreconditionError("follow-up finalize requires the followup_finalize_admission_v1 feature, a positive claim_generation and a positive followup_park_seq");
      // An earlier transport attempt inside this call may have reached the server and admitted the
      // finalize before its ACK was lost. A later attempt's rollback 400 (an old pod) then proves
      // nothing about that earlier attempt, so it must not read as "unsupported, nothing applied":
      // it is rethrown as an uncertain outcome, which the runner keeps as unconfirmed.
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (error) {
        if ((evidence.refusedAfterAmbiguity || evidence.definiteAfterAmbiguity) && isFollowupFinalizeUnsupported(error))
          throw new Error("follow-up finalize outcome uncertain", { cause: error });
        throw error;
      }
    }
    if (body.status === "plan_approval_expired") {
      // Issue #5068: sent whole or not at all, like followup_finalize. Never stripped, downgraded or
      // re-sent as another status; transport retries inside reportStateOnce reuse this exact body. An
      // api that does not know it answers the generic 400, which propagates as a RequestError.
      if (!this.hasFeature(PLAN_APPROVAL_EXPIRY_FEATURE) ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
          !Number.isSafeInteger(body.plan_approval_expiry?.gate_revision) || (body.plan_approval_expiry?.gate_revision ?? 0) <= 0 ||
          !Number.isSafeInteger(body.messages_through_seq) || (body.messages_through_seq ?? -1) < 0)
        throw new ReportPreconditionError("plan approval expiry requires the plan_approval_expiry_v1 feature, a positive claim_generation, a positive gate_revision and messages_through_seq");
      const outbound: PlanCrossCheckStateRequest = Object.freeze(structuredClone(body));
      // An earlier transport attempt inside this call may have reached the server and applied the
      // expiry before its ACK was lost. A later attempt's definite answer (a rollback 400 from an old
      // pod, any other HTTP refusal) then proves nothing about that earlier attempt, so it is rethrown
      // as an uncertain outcome, which the runner stops on rather than reads as "nothing applied".
      const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
      try {
        return await this.reportStateOnce(runId, path, outbound, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, evidence, undefined, undefined, guard);
      } catch (error) {
        if (error instanceof TerminalReportUnresolvedError) throw error;
        if (evidence.refusedAfterAmbiguity || evidence.definiteAfterAmbiguity)
          throw new Error("plan approval expiry outcome uncertain", { cause: error });
        throw error;
      }
    }
    // Once a source fence is negotiated, never retry its write without that fence
    // on a rolled-back strict decoder. Initial older-API calls retain compatibility.
    if (hasRevisionSourceFields(body))
      return this.reportStateOnce(runId, path, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    if (body.require_running === true) {
      if (body.status !== "awaiting_input" || !Number.isSafeInteger(body.claim_generation) ||
          (body.claim_generation ?? 0) <= 0)
        throw new Error("guarded question state requires awaiting_input and positive claim_generation");
      return this.reportStateOnce(runId, path, body, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, undefined, undefined, undefined, guard);
    }
    // PRD #1247 fix round (E): reports without the advisory-evidence path below retain
    // the legacy generation fallback. /state carries claim_generation on EVERY mutating report (M5b's
    // reportState closure stamps it), but /state DisallowUnknownFields-decodes, so a rolled-back api
    // that predates the field 400s the report and — force-roll off — a busy newer worker wedges every
    // run. Route the report through the SAME send-gate + skew-safe fallback as postMessages and the
    // completion RPCs: stamp the field ONLY for a generation>0 capability/feature worker, and on the
    // EXACT strict-decode 400 strip it and retry the identical report ONCE (capability non-sticky so
    // it self-recovers on roll-forward; non-capability sticky, as today). This also makes a <=v0.82
    // claim (generation ?? 0) OMIT the key rather than send 0. The transient-retry loop, AbortSignal,
    // 200/409 single-body ACK parse, already-terminal handling and logging are preserved per variant
    // in reportStateOnce, so the fallback only toggles whether claim_generation is on the wire.
    const outbound = { ...body };
    if (body.provider_progress_turns !== undefined) {
      const count = body.provider_progress_turns;
      if (!Number.isInteger(count) || count < 0 || count > 2147483647 ||
          !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
          body.status !== "recovery_wait" ||
          (body.recovery_cause !== undefined && body.recovery_cause !== "empty_turn" && body.recovery_cause !== "data_volume_full")) {
        throw new Error("invalid provider_progress_turns recovery park");
      }
    }
    if (!this.hasFeature("provider_progress_on_recovery_park_v1")) delete outbound.provider_progress_turns;
    if (!this.hasFeature("recovery_completed_publication_v1")) delete outbound.completion_final_head;
    // Issue #5142: an api that does not advertise the extendable eval wall strict-decodes (and refuses) the stop deadline.
    if (!this.hasFeature(EVAL_WALL_EXTEND_FEATURE)) delete outbound.eval_wall_stopped_at;
    // The initial organization marker comes from an API that requires
    // this generation even before the ordinary feature gate has caught up.
    const included = evalGuard !== undefined || this.includeClaimGeneration(body.claim_generation);
    if (!included) delete outbound.provider_progress_turns;
    // Issue #3859: the registration witness. Only this generic path can carry it: a `running`
    // report never takes the credential-switch, memory-park, publication, retained-recovery,
    // require_running or revision-source early returns above (those are other statuses or
    // fields), and a caller-supplied copy is discarded so the client alone chooses presence.
    delete outbound.registration_evidence;
    const witness = this.registrationEvidenceFor(body, included, options?.registrationEpoch);
    if (witness) outbound.registration_evidence = witness;
    // Issue #4257: the checkpoint-publication diagnostic, same discipline: a caller-set copy in
    // the body is discarded and the client alone stamps nonce and generation.
    delete outbound.checkpoint_publication;
    const publication = this.checkpointPublicationFor(body, included, options?.checkpointPublication);
    if (publication) outbound.checkpoint_publication = publication;
    // PRD #1795 M3: the api refuses an id-bearing awaiting_approval report without
    // claim_generation (400 claim_generation_required), and the strict-decode fallback exists for
    // an api that rolled back past the fields. So whenever claim_generation is NOT on the wire, the
    // gate presentation fields are not either: the report degrades to an id-less one, which an
    // allocating api still answers with its revision and an older api accepts unchanged.
    const evidence: StateAttemptEvidence = { ambiguous: false, refusals: 0 };
    let ack: StateAck;
    const sendOneBody = (b: PlanCrossCheckStateRequest, includeField: boolean) =>
      this.reportStateOnce(
        runId,
        path,
        includeField ? b : { ...b, claim_generation: undefined, presentation_id: undefined, adopt_gate_revision: undefined, completion_final_head: undefined, expected_gate_revision: undefined, revision_input_id: undefined, superseded_revision_input_ids: undefined },
        signal,
        // Running and terminal ACKs carry the full RunDTO, as strict gate ACKs do.
        // Enforce the shared response cap on actual streamed bytes.
        b.status === "running" || b.status === "failed" || b.status === "completed" ? CROSS_CHECK_RESPONSE_MAX_BYTES : undefined,
        evidence,
        undefined,
        b.claim_generation,
        guard,
      );
    // Issue #5142: eval_wall_stopped_at is the newest field of a wall-stop report, so on the exact strict-decode refusal
    // (StateDecodeRefusalError) of an api that advertised the feature and cannot decode it, strip ONLY it, drop the
    // feature from the negotiated set and resend the same report once. The drop is not sticky: the next heartbeat that
    // advertises the feature restores it (replaceServerFeatures), and a worker restart registers afresh. A refusal of
    // the resend propagates.
    const sendOne = async (original: PlanCrossCheckStateRequest, includeField: boolean): Promise<StateAck> => {
      // Once the feature is dropped no later variant of this report (the legacy generation fallback re-sends the
      // original body) carries the field again.
      const { eval_wall_stopped_at: stoppedAt, ...without } = original;
      const b: PlanCrossCheckStateRequest = stoppedAt === undefined || this.hasFeature(EVAL_WALL_EXTEND_FEATURE) ? original : without;
      try {
        return await sendOneBody(b, includeField);
      } catch (err) {
        if (b.eval_wall_stopped_at === undefined || !isStrictDecodeError(err) || !(err instanceof StateDecodeRefusalError)) throw err;
        this.dropFeature(EVAL_WALL_EXTEND_FEATURE);
        this.log.warn("eval wall stop deadline rejected by an api that cannot decode it; re-sent without it and dropped the eval wall feature until the api advertises it again", { run_id: runId });
        return sendOneBody(without, includeField);
      }
    };
    // Issue #4257: checkpoint_publication is the NEWEST field, so its rollback is resolved first,
    // at the innermost send, ahead of every older-field fallback below: on the exact strict-decode
    // refusal (StateDecodeRefusalError) strip ONLY it, remember that for this registration and
    // resend this same variant once. Later variants of the same report never carry it again.
    const sendWith = (b: PlanCrossCheckStateRequest) => async (includeField: boolean): Promise<StateAck> => {
      const base = this.checkpointPublicationDropped ? withoutCheckpointPublication(b) : b;
      try {
        return await sendOne(base, includeField);
      } catch (err) {
        if (base.checkpoint_publication === undefined || !isStrictDecodeError(err) || !(err instanceof StateDecodeRefusalError)) throw err;
        this.checkpointPublicationDropped = true;
        this.log.warn("checkpoint publication diagnostic rejected by an api that cannot decode it; re-sent without it and stopped sending it for this registration", { run_id: runId });
        return sendOne(withoutCheckpointPublication(base), includeField);
      }
    };
    try {
      if (evalGuard !== undefined) {
        // A guarded eval state write must retain its exact claim generation.
        ack = await sendOne(outbound, true);
      } else if (outbound.registration_evidence !== undefined) {
        // Issue #3859. Ordering with the older claim_generation fallback: the evidence strip comes
        // FIRST (it is the newer field). Attempt 1 carries evidence and claim_generation; on the
        // exact strict-decode 400 attempt 2 is the identical body with ONLY registration_evidence
        // removed (claim_generation and every other field intact). If attempt 2 itself gets the
        // strict-decode 400 (a stale advertised feature set against an api that decodes neither
        // field), the evidence-free body continues into the pre-existing claim_generation
        // fallback exactly as before this feature: one more send with claim_generation stripped.
        // Evidence is never re-attached and there is no second evidence-stripping resend, so the
        // worst case is three sends. A transient failure is retried inside reportStateVariant
        // with the SAME variant, never with evidence stripped.
        try {
          ack = await sendWith(outbound)(true);
        } catch (err) {
          // The exact one-key decoder refusal only (StateDecodeRefusalError), narrower than the
          // loose generation-fallback regex: prose that merely mentions the phrase is not a rollback.
          if (!isStrictDecodeError(err) || !(err instanceof StateDecodeRefusalError)) throw err;
          const stripped = { ...outbound };
          delete stripped.registration_evidence;
          this.registrationEvidenceDropped = true;
          this.log.warn("registration evidence rejected by an api that cannot decode it; re-sent without it and stopped sending it for this registration", { run_id: runId });
          try {
            ack = await sendWith(stripped)(true);
          } catch (err2) {
            if (!isStrictDecodeError(err2)) throw err2;
            if (!this.hasCredentialSwitchCapability) this.clearFeatures();
            ack = await sendWith(stripped)(false);
          }
        }
      } else if (outbound.capability_inference_evidence !== undefined && this.hasFeature(CAPABILITY_INFERENCE_EVIDENCE_FEATURE)) {
        // Advisory rollback is resolved before the legacy generation fallback.
        // A refusal of its stripped variant must never select an unfenced third body.
        ack = await sendWith(outbound)(included);
      } else if (outbound.provider_progress_turns !== undefined && included) {
        // Both attempts retain the fence. A stripped retry refusal propagates without
        // invoking the older generation fallback or sending a third variant.
        try {
          ack = await sendWith(outbound)(true);
        } catch (err) {
          if (!isStrictDecodeError(err)) throw err;
          const stripped = { ...outbound };
          delete stripped.provider_progress_turns;
          this.dropFeature("provider_progress_on_recovery_park_v1");
          ack = await sendWith(stripped)(true);
        }
      } else if (outbound.recovery_cause === "provider_outage" && included) {
        // PRD #1733: a typed provider park. An api that predates `productive_turns` answers the
        // strict-decode 400 `invalid request body`; a current api refuses a bad typed report with
        // `state must be one of ...`, which is NOT that body and propagates unchanged. The generation
        // is not stripped first (the generic fallback would send an untyped body without the fence):
        // re-send once untyped with claim_generation kept, then close only this feature's gate.
        try {
          ack = await sendWith(outbound)(true);
        } catch (err) {
          if (!isStrictDecodeError(err)) throw err;
          const untyped = { ...outbound };
          delete untyped.recovery_cause;
          delete untyped.productive_turns;
          ack = await this.withGenerationFallback(included, sendWith(untyped));
          this.dropFeature("recovery_cause_provider_outage");
          this.log.warn("provider-outage park rejected by an api that predates it; re-sent untyped and stopped typing it", {});
        }
      } else {
        ack = await this.withGenerationFallback(included, sendWith(outbound));
      }
    } catch (err) {
      if (!evidence.ambiguous && evidence.refusals > 0 && err instanceof StateDecodeRefusalError)
        throw new StateReportUnappliedError(runId, err);
      throw err;
    }
    if (body.completion_final_head !== undefined && !this.hasFeature("recovery_completed_publication_v1")) ack.completedPublicationReason = "unsupported_feature";
    if (witness && (ack.status === "running" ||
        (ack.status === "claimed" && !ack.applied && ack.runId === runId &&
          ack.workerIdentityMatches === true && ack.sentClaimGeneration === witness.claim_generation &&
          !ack.credentialSwitchReleased && !ack.credentialSwitchHeld && !ack.credentialSwitchUncertain)) &&
        ack.registrationEvidence === "recorded" && !ack.staleClaim && !ack.credentialSwitch &&
        !this.registrationEvidenceDropped && this.registerNonce === witness.register_nonce) {
      // A refused running transition can still persist registration evidence on a claimed row.
      // This capability only enables the exact source-end hold; it never changes the running ACK.
      // Witnesses remain valid for this registration, including while a hold ACK is in flight.
      // Keep one per run until re-registration clears witnessedRunning; unrelated ACKs must
      // never revoke an active run's exact-generation capability. A delayed ACK from an older
      // claim generation must not replace a newer generation's witness.
      const held = this.witnessedRunning.get(runId);
      if (!held || held.register_nonce !== witness.register_nonce || held.claim_generation <= witness.claim_generation) {
        this.witnessedRunning.set(runId, witness);
      }
    }
    return ack;
  }

  /** Issue #4158: the retained same-gate handoff's two flagged reports (S2 `running` with
   *  require_no_switch_pending, S3 `awaiting_approval` with require_claimed_source). Each is sent
   *  exactly as the frozen allowlist describes: no registration witness, checkpoint-publication
   *  diagnostic, generation strip or any other fewer-fields resend (a flagged report's refusal is a
   *  custody stop, never a degraded retry). One logical send: reportStateOnce is called with no
   *  capability_inference_evidence, so it adds no compatibility variant, and reportStateVariant's
   *  transient-failure loop (isTransient errors only, up to terminalRetrySchedule.length further
   *  attempts) re-POSTs the identical frozen bytes; a non-transient error, a 400, a 409 or an
   *  application-level refusal is never re-sent. The registration epoch the generic path would
   *  consume belongs to the caller and is never read here: a caller that passes it is refused.
   *  Any 400, strict-decode refusal, 409 or unreadable ACK throws RetainedHandoffSendError; only an
   *  applied ACK is returned, for the runner to check against the gate it expects. */
  private async reportRetainedHandoffOnce(runId: string, path: string, body: PlanCrossCheckStateRequest, signal: AbortSignal | undefined,
    options: { registrationEpoch?: number; checkpointPublication?: CheckpointPublicationInput; retainedHandoffSessionId?: string; dispatchGuard?: () => void } | undefined): Promise<StateAck> {
    if (options?.registrationEpoch !== undefined || options?.checkpointPublication !== undefined)
      throw new RetainedHandoffSendError("retained handoff report cannot carry a registration epoch or checkpoint publication");
    const frozen = Object.freeze(structuredClone(body)) as PlanCrossCheckStateRequest;
    const present = Object.keys(frozen).filter(key => (frozen as unknown as Record<string, unknown>)[key] !== undefined);
    const positive = (v: unknown): boolean => Number.isSafeInteger(v) && (v as number) > 0;
    const text = (v: unknown): boolean => typeof v === "string" && v.trim() !== "";
    if (frozen.require_no_switch_pending === true && frozen.require_claimed_source === undefined) {
      if (frozen.status !== "running" || !positive(frozen.claim_generation) ||
          (frozen.session_id !== undefined && !text(frozen.session_id)) ||
          present.some(key => !["status", "claim_generation", "require_no_switch_pending", "session_id"].includes(key)))
        throw new RetainedHandoffSendError("retained handoff running report does not match its allowlist");
    } else if (frozen.require_claimed_source === true && frozen.require_no_switch_pending === undefined) {
      const required = ["status", "claim_generation", "session_id", "presentation_id", "plan_md",
        "required_capabilities", "required_tools", "require_claimed_source"];
      if (frozen.status !== "awaiting_approval" || !positive(frozen.claim_generation) ||
          !text(frozen.session_id) || !text(frozen.presentation_id) || !text(frozen.plan_md) ||
          !Array.isArray(frozen.required_capabilities) || !Array.isArray(frozen.required_tools) ||
          (frozen.milestones !== undefined && !Array.isArray(frozen.milestones)) ||
          (frozen.size_class !== undefined && typeof frozen.size_class !== "string") ||
          required.some(key => !present.includes(key)) ||
          present.some(key => !required.includes(key) && key !== "milestones" && key !== "size_class"))
        throw new RetainedHandoffSendError("retained handoff presentation does not match its allowlist");
      if (options?.retainedHandoffSessionId === undefined || frozen.session_id !== options.retainedHandoffSessionId)
        throw new RetainedHandoffSendError("retained handoff presentation requires the claim's session id and it must match");
    } else {
      throw new RetainedHandoffSendError("retained handoff report carries both or an invalid flag");
    }
    let ack: StateAck;
    try {
      ack = await this.reportStateOnce(runId, path, frozen, signal, CROSS_CHECK_RESPONSE_MAX_BYTES, { ambiguous: false, refusals: 0 },
        undefined, undefined, options?.dispatchGuard);
    } catch (err) {
      if (signal?.aborted) throw err;
      // Issue #5162: a dispatch guard's typed refusal is not a send failure; the runner reads it as the latch.
      if (err instanceof TerminalReportUnresolvedError) throw err;
      throw new RetainedHandoffSendError(`retained handoff report failed: ${err instanceof Error ? err.message : String(err)}`,
        { status: err instanceof RequestError ? err.status : undefined, cause: err });
    }
    if (!ack.applied || EXPLICIT_UNAPPLIED_ACKS.has(ack))
      throw new RetainedHandoffSendError("retained handoff report refused", { status: 409, reason: ack.reason, ack });
    // The api's success ack always names the run, so an absent or different id is unreadable; so is an `applied` field that
    // is present but not a boolean (the api's success ack omits it).
    if (ack.status === undefined || ack.runId !== runId || MALFORMED_APPLIED_ACKS.has(ack))
      throw new RetainedHandoffSendError("retained handoff report answered with an unreadable acknowledgement", { ack });
    return ack;
  }

  /** Read-only capability: only an acknowledged running report of this exact registration and claim. */
  sourceEndDeclinedRegistration(runId: string, generation: number): string | undefined {
    const witness = this.witnessedRunning.get(runId);
    if (this.registrationEvidenceDropped || !this.hasFeature("retained_source_end_hold_v1") ||
        !this.hasFeature(RUN_REGISTRATION_EVIDENCE_FEATURE) || !this.registerNonce ||
        witness?.register_nonce !== this.registerNonce || witness.claim_generation !== generation) return undefined;
    return this.registerNonce;
  }

  /** Issue #4257: the stamped checkpoint-publication diagnostic for a `running` report, or
   *  undefined. Every guard is required: negotiated and not dropped for this registration, a
   *  known register nonce, a claim generation that is a safe integer >= 1 really on the wire,
   *  and a caller input with a positive integer report_seq (and `since` for `withheld`). */
  private checkpointPublicationFor(body: StateRequest, included: boolean, input: CheckpointPublicationInput | undefined): CheckpointPublicationReport | undefined {
    const generation = body.claim_generation;
    if (input === undefined || body.status !== "running" || !included || this.checkpointPublicationDropped ||
        !this.hasFeature(CHECKPOINT_PUBLICATION_WITHHELD_FEATURE) || !this.registerNonce ||
        generation === undefined || !Number.isSafeInteger(generation) || generation < 1 ||
        !Number.isSafeInteger(input.report_seq) || input.report_seq < 1) return undefined;
    if (input.state === "withheld") {
      if (typeof input.since !== "string" || input.since === "") return undefined;
      return { state: "withheld", since: input.since, claim_generation: generation, register_nonce: this.registerNonce, report_seq: input.report_seq };
    }
    if (input.state !== "cleared") return undefined;
    return { state: "cleared", claim_generation: generation, register_nonce: this.registerNonce, report_seq: input.report_seq };
  }

  /** Issue #3859: the registration witness for a `running` report, or undefined. Every guard is
   *  required: negotiated and not dropped for this registration, a known register nonce, a
   *  supplied epoch (non-negative safe integer), and a claim generation that is a safe integer
   *  >= 1 which `included` says is really on the wire (the witness must name the same generation
   *  the report is fenced on). Never for a non-running report. */
  private registrationEvidenceFor(body: StateRequest, included: boolean, epoch: number | undefined): RunRegistrationEvidence | undefined {
    const generation = body.claim_generation;
    if (body.status !== "running" || !included || this.registrationEvidenceDropped ||
        !this.hasFeature(RUN_REGISTRATION_EVIDENCE_FEATURE) || !this.registerNonce ||
        epoch === undefined || !Number.isSafeInteger(epoch) || epoch < 0 ||
        generation === undefined || !Number.isSafeInteger(generation) || generation < 1) return undefined;
    return { register_nonce: this.registerNonce, claim_generation: generation, registration_epoch: epoch };
  }

  /** Validate proof only at the authenticated state-report seam. This does not settle local custody. */
  private validateCompletedPublicationReceipt(runId: string, body: StateRequest, fields: Awaited<ReturnType<typeof readRunAck>>): CompletedPublicationReceipt | undefined {
    const value = fields.completedPublicationCandidate;
    if (this.completionInventoryUnreadable || !this.registeredWorkerId || !this.hasFeature("recovery_completed_publication_v1") ||
        body.status !== "completed" || fields.status !== "completed" ||
        fields.completedPublicationReason || fields.staleClaim || fields.credentialSwitch ||
        fields.runId !== runId || fields.workerId !== this.registeredWorkerId ||
        !isRecord(value)) return undefined;
    for (const key of ["hold_id", "run_id", "owner_id", "worker_id", "repo_id", "connection_id"]) {
      if (!terminalUUID(value[key]) || value[key] !== (value[key] as string).toLowerCase()) return undefined;
    }
    if (value.run_id !== runId || value.worker_id !== this.registeredWorkerId ||
        !terminalGeneration(value.generation) || value.generation <= 0 || value.generation !== body.claim_generation ||
        !completionSHA(value.final_head) || value.final_head !== body.completion_final_head ||
        !completionSHA(value.observed_branch_head) ||
        !completionPositiveInteger(value.project_id) || !completionPositiveInteger(value.mr_iid) ||
        !completionForgeType(value.forge_type) ||
        !completionSafeIdentifier(value.branch) || !completionSafeIdentifier(value.base_url) ||
        (body.branch !== undefined && value.branch !== body.branch) ||
        (body.mr_iid !== undefined && value.mr_iid !== body.mr_iid)) return undefined;
    try {
      const url = new URL(value.base_url as string);
      if (url.protocol !== "https:" || url.username || url.password || url.search || url.hash) return undefined;
    } catch { return undefined; }
    const key = `${runId}:${body.claim_generation}`;
    const claim = this.completionClaims.get(key);
    const hold = this.completionHolds.get(key);
    if (claim === null || (claim && (!claim.eligible || !claim.guarded ||
          (claim.repoId !== undefined && claim.repoId !== value.repo_id) ||
          (claim.forgeType !== undefined && claim.forgeType !== value.forge_type) ||
          (claim.branch !== undefined && claim.branch !== value.branch))) ||
        (hold !== undefined && hold !== value.hold_id)) return undefined;
    if (!this.allowCompletionBinding(key)) return undefined;
    // Copy exactly the contract fields: unknown response fields carry no authority.
    const receipt: CompletedPublicationReceipt = {
      hold_id: value.hold_id as string, run_id: value.run_id as string,
      owner_id: value.owner_id as string, worker_id: value.worker_id as string,
      generation: value.generation, final_head: value.final_head,
      repo_id: value.repo_id as string, connection_id: value.connection_id as string,
      project_id: value.project_id as number, forge_type: value.forge_type as CompletedPublicationReceipt["forge_type"],
      base_url: value.base_url as string, branch: value.branch as string, mr_iid: value.mr_iid as number,
      observed_branch_head: value.observed_branch_head,
    };
    this.receiptIncarnations.set(receipt, this.completionIncarnation);
    return receipt;
  }

  /** Own and freeze evidence-bearing state-report wire variants. Only a proven decoder
   * refusal selects the advisory-free variant; every authority field stays intact. */
  private async reportStateOnce(runId: string, path: string, body: PlanCrossCheckStateRequest, signal?: AbortSignal, maxAckBytes?: number, evidence?: StateAttemptEvidence, memoryPark?: {
    incarnation: MemoryIncarnation;
    binding: NonNullable<StateAck["memoryParkAccepted"]>;
  }, admissionGeneration?: number, dispatchGuard?: () => void): Promise<StateAck> {
    // Issue #5162: every variant (the evidence-free resend included) is sent through the same guard.
    const send = (variant: PlanCrossCheckStateRequest) =>
      this.reportStateVariant(runId, path, variant, signal, maxAckBytes, evidence, memoryPark, admissionGeneration, dispatchGuard);
    if (body.capability_inference_evidence === undefined) return send(body);
    // Own the nested metadata and choose its wire presence once. Heartbeat refresh
    // or caller mutation during backoff cannot change a variant's transport retries.
    const primary = structuredClone(body);
    if (!this.hasFeature(CAPABILITY_INFERENCE_EVIDENCE_FEATURE)) delete primary.capability_inference_evidence;
    Object.freeze(primary);
    try { return await send(primary); }
    catch (error) {
      if (primary.capability_inference_evidence === undefined || !(error instanceof StateDecodeRefusalError)) throw error;
    }
    // The complete strict-decoder 400 proves this attempt did not reach state
    // mutation. Freeze a compatibility variant with every authority field intact.
    const compatible = structuredClone(primary);
    delete compatible.capability_inference_evidence;
    const ack = await send(Object.freeze(compatible));
    if (ack.runId === runId && ack.status !== undefined && !ack.semanticGateMalformed)
      this.dropFeature(CAPABILITY_INFERENCE_EVIDENCE_FEATURE);
    return ack;
  }

  /** Transient retries and ACK handling for one chosen state-report wire variant. */
  private async reportStateVariant(runId: string, path: string, body: PlanCrossCheckStateRequest, signal?: AbortSignal, maxAckBytes?: number, evidence?: StateAttemptEvidence, memoryPark?: {
    incarnation: MemoryIncarnation;
    binding: NonNullable<StateAck["memoryParkAccepted"]>;
  }, admissionGeneration?: number, dispatchGuard?: () => void): Promise<StateAck> {
    // Field presence carries the source-fence intent through feature shrink and
    // durable terminal replay. Absence of support cannot authorize an ordinary write.
    if (hasRevisionSourceFields(body) && (!this.hasFeature("plan_revision_retry_v1") ||
        !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
        !this.includeClaimGeneration(body.claim_generation)))
      throw new RevisionSourceFenceUnavailableError();
    const admissionOwned = this.codexAdmission.get(runId);
    const admissionRecord = admissionOwned?.generation === (admissionGeneration ?? body.claim_generation) ? admissionOwned : undefined;
    const incarnation = this.completionIncarnation;
    const authHold = body.publication_hold_reason === "publication_forge_auth_rejected";
    if (MaintenanceBudget.current()) signal = AbortSignal.any([MaintenanceBudget.current()!.signal, ...(signal ? [signal] : [])]);
    for (let attempt = 0; ; attempt++) {
      signal?.throwIfAborted();
      // Revalidate on every actual attempt: registration may shrink while retry sleep yields.
      if (body.recovery_cause === "codex_idle_stall" &&
          (!this.hasFeature("recovery_cause_codex_idle_stall_v1") ||
           !this.includeClaimGeneration(body.claim_generation) ||
           !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
           body.status !== "recovery_wait" || !Number.isInteger(body.provider_progress_turns) ||
           (body.provider_progress_turns ?? -1) < 0 || (body.provider_progress_turns ?? 0) > 2147483647))
        throw new Error("Codex idle park requires support, a positive generation and provider progress");
      // Issue #4838: the forge-auth park is sent at most once and revalidated on this attempt: a registration that
      // shrank or lost its generation stamp can never turn it into an unfenced or untyped write.
      if (authHold && (body.status !== "recovery_wait" || !this.canHoldPublicationForgeAuth(body.claim_generation)))
        throw new PublicationAuthHoldUnavailableError("feature or claim generation unavailable");
      if (body.source_publication !== undefined) {
        const proof = body.source_publication;
        if (!this.hasFeature("refresh_publication_context_v1") ||
            !Number.isSafeInteger(body.claim_generation) || (body.claim_generation ?? 0) <= 0 ||
            body.status !== "completed" || body.report_only === true ||
            typeof body.branch !== "string" || body.branch.length === 0 || body.branch.length > 1024 ||
            /[\p{Cc}\p{Cf}]/u.test(body.branch) ||
            !Number.isSafeInteger(body.mr_iid) || (body.mr_iid ?? 0) <= 0 ||
            !proof || proof.version !== 1 ||
            !/^[0-9a-f]{40}$/.test(proof.published_head) || typeof proof.non_closing !== "boolean" ||
            (body.head !== undefined && body.head !== proof.published_head) ||
            (body.completion_final_head !== undefined && body.completion_final_head !== proof.published_head))
          throw new Error("source publication requires negotiated support, positive claim_generation and matching terminal proof");
      }
      try {
        const outbound = { ...body };
        this.sealCodexAdmission(path, { ...outbound, claim_generation: admissionGeneration ?? outbound.claim_generation });
        const res = await this.fetchRaw("POST", path, outbound, this.httpTimeoutMs, signal, undefined, undefined, dispatchGuard);
        // 409 = the server declined the transition and is telling us the run's real
        // status. Not an error, and not a retry: the server has moved on.
        if (res.status === 200 || res.status === 409) {
          // Read the `{run: RunDTO}` body ONCE (a Response body is single-use) and pull
          // status + the PRD #122 M2 effective budget off it together. The budget rides
          // the ACK so a FRESH run — frozen mid-run at plan-approval, after its claim was
          // already issued — learns its scaled cap here (a resume gets it on the claim
          // config instead). Absent/non-numeric ⇒ left undefined = "no budget update".
          let fields: Awaited<ReturnType<typeof readRunAck>>;
          try {
            fields = await readRunAck(res, maxAckBytes);
          } catch (readErr) {
            // Issue #5162: fetchRaw returned a 200/409, so the api answered and may have applied this terminal.
            // Inside the matching unjournaled terminal scope, any failure reading that body (stream error, HTTP
            // timeout, caller abort, budget expiry) is classified as an unreadable answer and never retried: a
            // fallback `failed` would compete with a send the api already received. A byte overflow keeps its own
            // class (malformed_ack) and is rethrown as is. Failures before fetchRaw returns the response never reach
            // this catch and keep the transport path. The outer catch rethrows the unreadable error first, before
            // its budget check and abort rethrow, so neither can replace the classification.
            const scope = currentUnjournaledTerminalAckScope();
            if (scope === undefined || scope.runId !== runId || scope.status !== body.status ||
                isResponseBodyOverflow(readErr)) throw readErr;
            throw new TerminalAckUnreadableError();
          }
          if (fields.staleClaim === true ||
              (fields.status && !["claimed", "running", "awaiting_approval"].includes(fields.status)))
            this.retireCodexAdmission(runId, admissionRecord);
          MaintenanceBudget.current()?.check();
          const ack: StateAck = {
            applied: res.status === 200,
            status: fields.status,
            ...(fields.recoveryCause !== undefined ? { recoveryCause: fields.recoveryCause } : {}),
            ...(fields.recoveryDetail !== undefined ? { recoveryDetail: fields.recoveryDetail } : {}),
          };
          // parkWorkerMemoryPressure returns 409 only for exact replay when these DTO fields
          // match and no decline/switch disposition is present. Generation/nonce stay in the
          // captured request: the public RunDTO intentionally exposes neither as a receipt.
          if (memoryPark && this.hasFeature("worker_memory_pressure_v1") &&
              this.memoryIncarnationValue === memoryPark.incarnation &&
              this.memoryRegistrationRevision === memoryPark.incarnation.revision &&
              fields.memoryParkUndisposed === true && fields.runId === memoryPark.binding.run_id &&
              fields.workerId === memoryPark.binding.worker_id && fields.status === "recovery_wait" &&
              fields.recoveryCause === "worker_memory_pressure" &&
              fields.memoryEpisode === memoryPark.binding.memory_episode) {
            Object.defineProperty(ack, "memoryParkAccepted", { value: memoryPark.binding, enumerable: true });
          }
          if (res.status === 200 && fields.applied === false) EXPLICIT_UNAPPLIED_ACKS.add(ack);
          if (res.status === 200 && fields.appliedMalformed === true) MALFORMED_APPLIED_ACKS.add(ack);
          if (typeof fields.runId === "string" && fields.runId.trim().length > 0)
            ack.runId = fields.runId;
          if (typeof fields.workerId === "string" && fields.workerId.trim().length > 0) {
            ack.workerId = fields.workerId;
            if (this.registeredWorkerId)
              ack.workerIdentityMatches = fields.workerId === this.registeredWorkerId;
          }
          if (body.claim_generation !== undefined)
            ack.sentClaimGeneration = body.claim_generation;
          if (fields.semanticGate !== undefined) ack.semanticGate = fields.semanticGate;
          if (fields.semanticGateMalformed) ack.semanticGateMalformed = true;
          if (fields.completionPending !== undefined) ack.completionPending = fields.completionPending;
          if (fields.completionPendingMalformed) ack.completionPendingMalformed = true;
          if (fields.completionProjection !== undefined)
            ack.completionProjection = fields.completionProjection;
          if (fields.completionAttempts !== undefined)
            ack.completionAttempts = fields.completionAttempts;
          if (typeof fields.budgetUsedSeconds === "number" && Number.isFinite(fields.budgetUsedSeconds) && fields.budgetUsedSeconds >= 0)
            ack.budgetUsedSeconds = fields.budgetUsedSeconds;
          if (body.completion_final_head !== undefined) {
            if (!this.hasFeature("recovery_completed_publication_v1")) {
              ack.completedPublicationReason = "unsupported_feature";
            } else {
              const receipt = incarnation === this.completionIncarnation ? this.validateCompletedPublicationReceipt(runId, body, fields) : undefined;
              if (receipt && res.status === 200) ack.completedPublicationReceipt = receipt;
              else if (fields.completedPublicationReason) ack.completedPublicationReason = fields.completedPublicationReason;
            }
          }
          // PRD #1497 M2: carry the run's hold_reason off the SAME body so the reportState closure
          // can recognise a SERVER-side wall park (paused + budget_exhausted) on a fenced stale ACK.
          if (fields.holdReason !== undefined)
            ack.holdReason = fields.holdReason;
          if (fields.repoAgentSourceCommit !== undefined)
            ack.repoAgentSourceCommit = fields.repoAgentSourceCommit;
          if (fields.budgetMaxIterations !== undefined)
            ack.budgetMaxIterations = fields.budgetMaxIterations;
          if (fields.budgetWallSeconds !== undefined)
            ack.budgetWallSeconds = fields.budgetWallSeconds;
          // Issue #1626: the frozen completion-contract revision rides the same ACK, so a fresh
          // interlocked run learns the revision frozen after its claim (see StateAck.contractRevision).
          if (fields.contractRevision !== undefined)
            ack.contractRevision = fields.contractRevision;
          // PRD #1189 M1 (D6): the served TOTAL wall (frozen budget + extension) rides the same
          // ACK so the sdk-executor can re-arm its hard wall upward when an owner extends a run
          // already executing.
          if (fields.budgetTotalSeconds !== undefined)
            ack.budgetTotalSeconds = fields.budgetTotalSeconds;
          // PRD #634 M2: the scope ceiling + fresh completed count ride the same ACK so m3's
          // loop-top honor gate can read them.
          if (fields.scopeCeiling !== undefined)
            ack.scopeCeiling = fields.scopeCeiling;
          if (fields.completedCount !== undefined)
            ack.completedCount = fields.completedCount;
          if (fields.completedIds !== undefined)
            ack.completedIds = fields.completedIds;
          // PRD #1190 M2: pass the server-decided pause boundary through so the reportIteration
          // closure can fold it into the IterationBudget the loop-top pause branch reads.
          if (fields.pauseRequested !== undefined)
            ack.pauseRequested = fields.pauseRequested;
          // PRD #1226 M4 (D3): the server-decided one-shot budget_exhausted steer rides the same
          // ACK beside pauseRequested, so a live post-attempt run learns it must enter the
          // completion hold.
          if (fields.budgetExhausted !== undefined)
            ack.budgetExhausted = fields.budgetExhausted;
          // PRD #1392 M2 (D10): the top-level disposition reason and the RunDTO's
          // recovery_retry_not_before stamp ride the same {run, reason?} ack so the pre-clone
          // forge-park dispatch can tell stale_claim/custody_unsettled apart and quote the retry.
          if (fields.reason !== undefined) ack.reason = fields.reason;
          // Issue #4628: only the 409 refusal is the pre-seed disposition; the reason string alone on a 200 is not.
          if (res.status === 409 && fields.reason === "fresh_resume_pre_seed") ack.freshResumePreSeed = true;
          if (fields.recoveryRetryNotBefore !== undefined)
            ack.recoveryRetryNotBefore = fields.recoveryRetryNotBefore;
          // PRD #1247 M5b: fold the top-level held-state credential-switch signal and the
          // stale-claim disposition off the SAME single-use body. A stale-claim 409 is still
          // returned as {applied:false, staleClaim:true}; the runner's reportState closure throws
          // StaleClaimError on that flag to stop the superseded flight.
          if (fields.credentialSwitch !== undefined)
            ack.credentialSwitch = fields.credentialSwitch;
          if (fields.staleClaim !== undefined)
            ack.staleClaim = fields.staleClaim;
          if (fields.credentialSwitchReleased !== undefined)
            ack.credentialSwitchReleased = fields.credentialSwitchReleased;
          if (fields.credentialSwitchHeld !== undefined) ack.credentialSwitchHeld = fields.credentialSwitchHeld;
          if (fields.credentialSwitchUncertain !== undefined) ack.credentialSwitchUncertain = fields.credentialSwitchUncertain;
          if (fields.credentialSwitchHoldSettled !== undefined)
            ack.credentialSwitchHoldSettled = fields.credentialSwitchHoldSettled;
          // Issue #3985: only a 200 can confirm a clarification settlement; a 409 is a refusal.
          if (res.status === 200 && fields.clarificationSettled === true) ack.clarificationSettled = true;
          // Issue #4479: the park sequence rides an applied awaiting_followup ACK only.
          if (body.status === "awaiting_followup" && res.status === 200 && fields.status === "awaiting_followup" &&
              fields.followupParkSeq !== undefined) ack.followupParkSeq = fields.followupParkSeq;
          if (body.status === "followup_finalize") ack.followupFinalize = foldFollowupFinalize(res.status, fields, runId);
          // Issue #5068: the provenance of a cancelled run rides any ACK; the folded expiry reply only that report's.
          if (fields.terminalOutcome !== undefined) ack.terminalOutcome = fields.terminalOutcome;
          if (body.status === "plan_approval_expired") ack.planApprovalExpiry = foldPlanApprovalExpiry(res.status, fields, runId);
          // PRD #1795 M1 (decision 5): the revision an awaiting_approval report was answered with,
          // read like contractRevision off the same single-use body (top-level, beside `run`).
          if (fields.gateRevision !== undefined) ack.gateRevision = fields.gateRevision;
          if (fields.revisionInputId !== undefined) {
            ack.revisionInputId = fields.revisionInputId;
            ack.supersededRevisionInputIds = fields.supersededRevisionInputIds;
          }
          if (fields.staleRevisionSource) ack.staleRevisionSource = true;
          if (ack.applied && fields.reconciliation !== undefined &&
              fields.reconciliation.claimGeneration === body.claim_generation)
            ack.reconciliation = fields.reconciliation;
          if (body.registration_evidence !== undefined && fields.registrationEvidence !== undefined) {
            ack.registrationEvidence = fields.registrationEvidence;
            this.log.info("registration evidence answered", { run_id: runId, registration_evidence: fields.registrationEvidence });
          }
          // Issue #4838: the receipt rides an APPLIED park only; a 409 never carries one.
          if (res.status === 200 && fields.publicationHoldReceipt !== undefined)
            ack.publicationHoldReceipt = fields.publicationHoldReceipt;
          if (body.checkpoint_publication !== undefined && fields.checkpointPublication !== undefined) {
            ack.checkpointPublication = fields.checkpointPublication;
            this.log.info("checkpoint publication answered", { run_id: runId, checkpoint_publication: fields.checkpointPublication });
          }
          if (!ack.applied) {
            this.log.info("state report not applied server-side", {
              run_id: runId,
              reported: body.status,
              server_status: ack.status ?? "unknown",
            });
          }
          return ack;
        }
        if (res.status === 400 && (evidence || body.capability_inference_evidence !== undefined)) {
          let text = "";
          let exact = false;
          try {
            // Reject overflow and incomplete reads; a truncated diagnostic is never evidence.
            text = await readBoundedText(res, ERROR_BODY_MAX_BYTES, true);
            const decoded: unknown = JSON.parse(text);
            exact = isRecord(decoded) && Object.keys(decoded).length === 1 &&
              decoded.error === "invalid request body";
          } catch { /* unknown or incomplete response */ }
          const ErrorType = exact ? StateDecodeRefusalError : RequestError;
          throw new ErrorType("POST", path, res.status, text.slice(0, 4096).trim());
        }
        if (res.status >= 400) throw await this.toError("POST", path, res);
        // A 2xx we do not model (e.g. 204 from an older server): the report landed,
        // but no status came back. Undefined reads as "not parked", which is safe.
        return { applied: true, status: undefined };
      } catch (err) {
        // Issue #5162: first, so an outer budget check that throws cannot replace the classification.
        if (err instanceof TerminalAckUnreadableError) throw err;
        // Likewise an overflowing answer inside the matching scope keeps its malformed_ack class.
        const ackScope = currentUnjournaledTerminalAckScope();
        if (isResponseBodyOverflow(err) && ackScope?.runId === runId && ackScope.status === body.status) throw err;
        MaintenanceBudget.current()?.check();
        if (evidence) {
          if (evidence.ambiguous && err instanceof RequestError && err.status === 400)
            evidence.refusedAfterAmbiguity = true;
          if (evidence.ambiguous && err instanceof RequestError) evidence.definiteAfterAmbiguity = true;
          if (err instanceof StateDecodeRefusalError) evidence.refusals++;
          else evidence.ambiguous = true;
        }
        if (signal?.aborted) throw err;
        if (this.isAlreadyTerminal(err)) {
          // A 4xx whose TEXT says terminal. The status is not recoverable here, and
          // an absent status is the safe answer for every caller. Free text proves nothing about
          // the run (issue #5162): this is an unapplied acknowledgement, never a confirmation.
          this.log.info("state report refused with terminal text; returning an unapplied acknowledgement", { run_id: runId, status: body.status });
          return { applied: false, status: undefined };
        }
        // Issue #4838: no transient re-POST of the forge-auth park; the runner reconciles through ownership.
        if (authHold) throw err;
        if (!isTransient(err) || attempt >= this.terminalRetrySchedule.length) throw err;
        const delay = this.terminalRetrySchedule[attempt] ?? 0;
        this.log.warn("state report failed, retrying", { run_id: runId, status: body.status, attempt, delay_ms: delay });
        await abortableSleep(this.sleep, delay, signal);
      }
    }
  }

  /**
   * PRD #122 M8 — brokered origin publish of a checkpoint pack, BEST-EFFORT. Unlike every
   * other worker RPC this is NOT JSON: the packfile is the raw `application/octet-stream`
   * body (streamed — a pack can be large, so `pack` is a Readable and `duplex: "half"` is
   * required by undici for a streamed request body), and the checkpoint tip OID rides the
   * `X-Uzi-Checkpoint-Tip` header rather than a JSON field.
   *
   * Best-effort by contract: a publish must NEVER fail the run. But the OUTCOME is no
   * longer discarded (issue #1030): rather than collapse every non-2xx to an
   * indistinguishable `null`, this returns a {@link PublishResult} discriminated union so
   * the caller (runner.ts publishCheckpointBestEffort) can name the HTTP status on the run
   * feed. ANY non-2xx (404/413/400/500) returns `{ ok: false, httpStatus: res.status }`
   * rather than throwing, and a 2xx with an empty body returns `{ ok: false, httpStatus }`
   * too (the publish could not be confirmed). A 2xx with a parseable body returns
   * `{ ok: true, body }` — which the caller further inspects for a best-effort skip
   * (`published: false`). The acknowledgment is read through {@link readBoundedText} under
   * {@link CHECKPOINT_PUBLISH_ACK_MAX_BYTES}: an oversized body, a read failure or an abort
   * THROWS (a `ResponseBodyOverflowError` for overflow), which leaves the publish outcome
   * ambiguous for the caller. The bearer/version header assembly mirrors fetchRaw; the request
   * is bounded by {@link CHECKPOINT_PUBLISH_TIMEOUT_MS} (not httpTimeoutMs, which is too short for
   * a real pack), or earlier by the caller's boundary signal or a current MaintenanceBudget, and
   * undici's own 300 s headers/body timeouts are raised to that allowance for this request
   * ({@link checkpointPublishDispatcher}). The caller
   * retries an explicit 5xx (250 ms, 1 s backoff) up to three requests, all inside one shared
   * allowance of this size. An abort is just another best-effort miss (it throws, caught by the
   * caller's warn-and-swallow).
   */
  async publishCheckpoint(
    runId: string,
    tipOid: string,
    pack: Readable,
    boundarySignal?: AbortSignal,
    claimGeneration?: number,
    /** issue #3194: the packed source this flight attests was produced on an accepted base. */
    attestedSource?: string,
  ): Promise<PublishResult> {
    const query = claimGeneration !== undefined && claimGeneration > 0
      ? `?claim_generation=${encodeURIComponent(claimGeneration)}` : "";
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/publish${query}`;
    const signal = boundarySignal
      ? AbortSignal.any([boundarySignal, maintenanceSignal(this.checkpointPublishTimeoutMs)])
      : maintenanceSignal(this.checkpointPublishTimeoutMs);
    const init: RequestInit = {
      method: "POST",
      headers: {
        Authorization: `Bearer ${this.token}`,
        "X-Client-Version": this.version,
        "Content-Type": "application/octet-stream",
        "X-Uzi-Checkpoint-Tip": tipOid,
        ...(attestedSource ? { "X-Uzi-Checkpoint-Attested-Source": attestedSource } : {}),
      },
      body: pack,
      // undici requires `duplex: "half"` for a streamed (Readable) request body; without it
      // the fetch throws before sending. (oxlint no-invalid-fetch-options accepts this shape.)
      duplex: "half",
      signal,
    };
    const dispatcher = checkpointPublishDispatcher(this.checkpointPublishTimeoutMs);
    Object.assign(init, { dispatcher });
    try {
      const res = await maintenanceFetch(fetch, this.baseUrl + path, init);
      if (res.status < 200 || res.status >= 300) {
        // Discard remote content without exposing it or changing the HTTP outcome.
        if (ownedResponses.has(res)) await discardResponse(res);
        else if (MaintenanceBudget.current()) void res.body?.cancel().catch(() => undefined);
        else await res.body?.cancel().catch(() => undefined);
        MaintenanceBudget.current()?.check();
        return { ok: false, httpStatus: res.status };
      }
      // Bounded by streamed bytes: an overflow, a read failure or an abort throws, so the caller
      // records the publish as ambiguous instead of reading an unbounded acknowledgment.
      const text = await readBoundedText(res, CHECKPOINT_PUBLISH_ACK_MAX_BYTES, true, signal);
      // A 2xx with no body cannot confirm the publish landed; treat it as a non-confirming
      // outcome carrying the 2xx code rather than fabricating a body.
      if (!text) return { ok: false, httpStatus: res.status };
      return { ok: true, body: JSON.parse(text) as PublishResponse };
    } finally {
      // Destroy rather than graceful-close: failed/aborted uploads and partially read ACKs must
      // not keep a pool alive or delay a caller's cancellation waiting for an idle connection.
      await dispatcher.destroy();
    }
  }

  /**
   * Issue #2545 step A: upload one raw, non-thin pack of an eligible terminal run's held work; the api creates
   * `refs/uzi-held/<run-id>/<generation>` at `tip` with the stored credential (the worker never
   * sends one). Modeled on {@link publishCheckpoint}: the pack is the `application/octet-stream`
   * body, the tip, generation and coverage digest ride the `X-Uzi-Held-*` headers.
   *
   * Never throws for an HTTP outcome: any non-2xx is `{ ok: false, httpStatus, reason }`, where
   * `reason` is the api's bounded refusal token (a 409/422/413/503) or a local token such as
   * `http_429`. A transport error or the {@link HELD_PUBLICATION_TIMEOUT_MS} timeout throws, and the
   * caller treats a throw exactly like a refusal: nothing is on the forge until the answer says
   * `created`. Without {@link HELD_PUBLICATION_FEATURE} nothing is sent (`unsupported_feature`).
   */
  async publishHeld(
    runId: string,
    generation: number,
    tip: string,
    coverage: string,
    pack: Readable | Buffer,
    signal?: AbortSignal,
  ): Promise<HeldPublishResult> {
    if (!this.hasFeature(HELD_PUBLICATION_FEATURE) && !this.hasHeldPublicationV2()) return { ok: false, reason: "unsupported_feature" };
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/held-publication`;
    const timeout = maintenanceSignal(HELD_PUBLICATION_TIMEOUT_MS);
    const init: RequestInit = {
      method: "POST",
      headers: {
        Authorization: `Bearer ${this.token}`,
        "X-Client-Version": this.version,
        "Content-Type": "application/octet-stream",
        "X-Uzi-Held-Tip": tip,
        "X-Uzi-Held-Generation": String(generation),
        "X-Uzi-Held-Coverage": coverage,
      },
      body: pack as RequestInit["body"],
      // undici requires `duplex: "half"` for a streamed (Readable) request body.
      duplex: "half",
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    };
    const res = await maintenanceFetch(fetch, this.baseUrl + path, init);
    const text = await readResponseText(res).catch(() => { MaintenanceResources.checkIfActive(); return ""; });
    MaintenanceBudget.current()?.check();
    if (res.status < 200 || res.status >= 300) {
      let reason = `http_${res.status}`;
      try {
        const parsed = JSON.parse(text) as { reason?: unknown };
        if (typeof parsed.reason === "string" && /^[a-z0-9_]{1,64}$/.test(parsed.reason)) reason = parsed.reason;
      } catch { /* a non-JSON refusal keeps the status-derived token */ }
      return { ok: false, httpStatus: res.status, reason };
    }
    let body: Partial<HeldPublicationResponse> | undefined;
    try { body = JSON.parse(text) as Partial<HeldPublicationResponse>; } catch { body = undefined; }
    if (!body || typeof body !== "object" || typeof body.publication_id !== "string" ||
        typeof body.ref !== "string" || typeof body.tip !== "string" || typeof body.state !== "string" ||
        (body.reason !== undefined && typeof body.reason !== "string")) {
      return { ok: false, httpStatus: res.status, reason: "malformed_response" };
    }
    return { ok: true, body: body as HeldPublicationResponse };
  }

  async fetchEvalGradeInput(runId: string, generation: number, signal: AbortSignal) {
    const { response, deadline } = await this.evalGradeRequest("GET", runId, generation, signal);
    return decodeEvalGradeInput(JSON.parse(await readBoundedText(response, EVAL_GRADE_INPUT_LIMIT, true, deadline)));
  }

  async postEvalGradeResult(runId: string, generation: number, result: string, signal: AbortSignal): Promise<void> {
    const guard = currentEvalOutputGuard(runId);
    guard?.requireGeneration(generation);
    if (Buffer.byteLength(result) > EVAL_GRADE_RESULT_LIMIT) {
      if (guard) guard.refuse();
      throw new Error("eval grade result exceeds byte limit");
    }
    const wire = guard ? guard.encode(() => result) : result;
    const { response } = await this.evalGradeRequest("POST", runId, generation, signal, wire);
    await response.body?.cancel();
  }

  private async evalGradeRequest(method: "GET" | "POST", runId: string, generation: number, signal: AbortSignal, body?: string) {
    if (!Number.isSafeInteger(generation) || generation < 1) throw new Error("invalid eval grade generation");
    const deadline = AbortSignal.any([signal, AbortSignal.timeout(this.httpTimeoutMs)]);
    deadline.throwIfAborted();
    const route = method === "GET" ? "eval-grade-input" : "eval-grade-result";
    const endpoint = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/${route}`;
    const response = await (this.transport ?? fetch)(this.baseUrl + endpoint, {
      method, body, redirect: "error", signal: deadline,
      headers: {
        Authorization: `Bearer ${this.token}`, "X-Client-Version": this.version,
        "X-Eval-Claim-Generation": String(generation),
        ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
      },
    });
    if (response.status !== (method === "GET" ? 200 : 204)) {
      void response.body?.cancel().catch(() => undefined);
      throw new RequestError(method, endpoint, response.status, "");
    }
    return { response, deadline };
  }

  /** Retry the same frozen upload once on a lost response or server failure. */
  async uploadEvalArtifact(runId: string, generation: number, artifact: EvalArtifact, signal: AbortSignal, scanProof?: string): Promise<void> {
    const oversized = "patchSize" in artifact;
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.token}`,
      "X-Client-Version": this.version,
      "Content-Type": "application/octet-stream",
      "X-Eval-Claim-Generation": String(generation),
      "X-Eval-Patch-Size": String(oversized ? artifact.patchSize : artifact.patch.length),
      "X-Eval-Pack-Size": String(oversized ? artifact.packSize : artifact.pack.length),
    };
    if (oversized) {
      headers["X-Eval-Outcome"] = "diff_too_large";
    } else {
      headers["X-Eval-Base-Sha"] = artifact.base;
      headers["X-Eval-Head-Sha"] = artifact.head;
      headers["X-Eval-Tree-Sha"] = artifact.tree;
      headers["X-Eval-Neutral-Sha"] = artifact.neutral;
      if (scanProof) headers["X-Eval-Publication-Scan"] = scanProof;
    }
    const body = oversized ? undefined : Buffer.concat([artifact.patch, artifact.pack]);
    const url = this.baseUrl + `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/eval-artifact`;
    const guard = currentEvalOutputGuard(runId);
    guard?.requireGeneration(generation);
    let ambiguous = false;
    try {
      for (let attempt = 0; attempt < 2; attempt++) {
        signal.throwIfAborted();
        guard?.check();
        const response = await (this.transport ?? fetch)(url, {
          method: "POST", headers, body: body as RequestInit["body"], redirect: "error",
          signal: AbortSignal.any([signal, AbortSignal.timeout(15_000)]),
        }).catch(error => {
          ambiguous = true;
          if (attempt !== 0 || signal.aborted) throw error;
          return undefined;
        });
        if (!response) continue;
        await response.body?.cancel().catch(() => undefined);
        if (response.ok) return;
        ambiguous ||= isTransientStatus(response.status);
        if (response.status < 500 || attempt !== 0) throw new Error(`eval artifact HTTP ${response.status}`);
      }
    } catch (error) {
      if (guard && ambiguous) throw new EvalArtifactUploadUnknownError();
      throw error;
    }
  }

  /**
   * Issue #4007: ask the api to publish a terminal run's work to `refs/uzi-terminal/<run-id>`. Never throws
   * for a transport, HTTP or decode outcome; see {@link TerminalPreservationResult}. Only a 200 whose strict
   * decode passes and which proves the work published at `req.tip` (or durably recorded) is `final`. Sends
   * nothing gate-related: the server refuses `unsupported` itself.
   */
  async publishTerminalPreservation(
    runId: string,
    req: TerminalPreservationRequest,
    signal?: AbortSignal,
  ): Promise<TerminalPreservationResult> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/terminal-preservation`;
    let res: Response;
    let text: string;
    try {
      const timeout = maintenanceSignal(TERMINAL_PRESERVATION_TIMEOUT_MS);
      const init: RequestInit = {
        method: "POST",
        headers: {
          Authorization: `Bearer ${this.token}`,
          "X-Client-Version": this.version,
          "Content-Type": "application/json",
        },
        body: JSON.stringify(req),
        signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
      };
      res = await maintenanceFetch(this.transport ?? fetch, this.baseUrl + path, init);
      try {
        text = await readBoundedText(res, TERMINAL_PRESERVATION_RESPONSE_MAX_BYTES, true, init.signal ?? undefined);
      } catch {
        if (init.signal?.aborted) return { kind: "unknown", cause: "aborted", httpStatus: res.status };
        return { kind: "unknown", cause: "malformed_response", httpStatus: res.status };
      }
    } catch (error) {
      const aborted = (error instanceof Error && (error.name === "AbortError" || error.name === "TimeoutError")) ||
        signal?.aborted === true;
      return { kind: "unknown", cause: aborted ? "aborted" : "transport" };
    }
    let body: unknown;
    try { body = JSON.parse(text); } catch { body = undefined; }
    if (res.status !== 200) {
      const reason = isRecord(body) && typeof body.reason === "string" ? terminalWireReason(body.reason) : undefined;
      if (reason === undefined) return { kind: "unknown", cause: "http_status", httpStatus: res.status };
      if (terminalReasonStatus(reason) !== res.status) return { kind: "unknown", cause: "malformed_response", httpStatus: res.status };
      if (TERMINAL_RETRYABLE_REASONS.has(reason)) return { kind: "unknown", cause: "retryable", reason, httpStatus: res.status };
      return { kind: "refused", reason, httpStatus: res.status };
    }
    const response = decodeTerminalPreservationResponse(body, runId);
    if (!response) return { kind: "unknown", cause: "malformed_response", httpStatus: 200 };
    if (response.state === "published" && response.tip === req.tip) return { kind: "final", outcome: "published", response };
    if (response.state === "recorded") return { kind: "final", outcome: "recorded", response };
    if (response.state === "refused") {
      return response.reason
        ? { kind: "refused", reason: response.reason, httpStatus: 200 }
        : { kind: "unknown", cause: "malformed_response", httpStatus: 200 };
    }
    // published at a different tip is a contradiction, not a partial success.
    if (response.state === "published") return { kind: "unknown", cause: "malformed_response", httpStatus: 200 };
    return { kind: "unknown", cause: "not_final", httpStatus: 200 };
  }

  // ── Durable run recovery archive RPC (PRD #1296 M3, D3/D5) ─────────────────────
  // The Bearer-authenticated worker↔API archive endpoints. Shapes are the M1-frozen
  // protocol types (agent/src/protocol.ts, mirrored from apitypes/recovery.go). The bundle
  // bytes NEVER travel in JSON (D6): the upload streams the raw bundle as the request body
  // and carries its manifest in the X-Uzi-Recovery-Manifest header. reserve/status/release
  // are ordinary JSON. All four are idempotent by the M1 contract (a lost ACK re-reserves
  // the same capture; a retry re-uploads from zero; release is idempotent once none remain).

  /** Reserve (or idempotently re-reserve) a capture under the run's open custody hold.
   *  JSON POST → capture_id + lifecycle state. Throws RequestError on 4xx/5xx so the
   *  caller retries within the model-free window. */
  async reserveRecoveryCapture(
    runId: string,
    req: RecoveryReserveRequest,
    signal?: AbortSignal,
  ): Promise<RecoveryReserveResponse> {
    // Keep the identity-bound digest intact while a rolled-back API is incompatible.
    if (req.coverage_digest !== undefined && !this.hasFeature("recovery_inventory_v1")) {
      throw new Error("inventory feature unavailable; coverage-bound reserve retained");
    }
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/reserve`,
      req,
      this.httpTimeoutMs,
      signal,
    )) as RecoveryReserveResponse;
  }

  /** Atomically reconcile an exact inventory capture and fence it before granting
   * replacement authority. JSON POST. Throws RequestError on 4xx/5xx. */
  async reconcileRecoveryCapture(runId: string, captureId: string, req: RecoveryReconcileRequest, signal?: AbortSignal): Promise<RecoveryReconcileResponse> {
    if (!this.hasFeature("recovery_inventory_v1")) throw new Error("inventory feature unavailable; capture retained");
    return await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/${encodeURIComponent(captureId)}/reconcile`,
      req,
      this.httpTimeoutMs,
      signal,
      // The immutable receipt carries IDs, generation, outcome and optional disposition/evidence;
      // 16 KiB leaves ample protocol headroom while bounding actual response bytes.
      16 * 1024,
    ) as RecoveryReconcileResponse;
  }

  /** Issue #2625: claim a completed run's archive is already covered by its published branch. The
   *  api decides; a malformed reply (unknown outcome, wrong capture id) is reported as retained with
   *  reason "invalid_response" so a caller can never act on an unverified expiry. Throws RequestError
   *  on 4xx/5xx and on abort/timeout. */
  async proveRecoveryArchiveRedundancy(
    runId: string,
    captureId: string,
    req: RecoveryArchiveRedundancyRequest,
    signal?: AbortSignal,
  ): Promise<RecoveryArchiveRedundancyResponse> {
    const raw = await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/${encodeURIComponent(captureId)}/redundancy`,
      req,
      this.httpTimeoutMs,
      signal,
      16 * 1024,
    );
    const r = (raw ?? {}) as { capture_id?: unknown; outcome?: unknown; reason?: unknown };
    const reason = typeof r.reason === "string" && r.reason.length <= 64 ? r.reason : undefined;
    if (r.capture_id !== captureId || (r.outcome !== "expired" && r.outcome !== "retained")) {
      return { capture_id: captureId, outcome: "retained", reason: "invalid_response" };
    }
    return { capture_id: captureId, outcome: r.outcome, ...(reason === undefined ? {} : { reason }) };
  }

  /** By-id status poll of a capture (handles lost ACKs; on restart tells whether the byte
   * manifest is already bound). JSON GET. Throws RequestError on 4xx/5xx. */
  async getRecoveryCaptureStatus(
    runId: string,
    captureId: string,
    options?: { signal?: AbortSignal; deadline: number },
  ): Promise<RecoveryCaptureStatusResponse> {
    if (options && Date.now() >= options.deadline) throw new Error("report HTTP deadline");
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/${encodeURIComponent(captureId)}`,
      options ? Math.max(1, options.deadline - Date.now()) : undefined,
      options ? 16 * 1024 : undefined,
      options ? options.signal ?? AbortSignal.timeout(Math.max(1, options.deadline - Date.now())) : undefined,
    )) as RecoveryCaptureStatusResponse;
  }

  /**
   * Bind the byte manifest (compare-and-set) and stream the verified bundle in ONE request
   * (D4: one streaming binary request per upload, the server splits it into encrypted
   * chunks). Mirrors publishCheckpoint's transport: the raw bundle is the
   * `application/octet-stream` body (a Readable, so `duplex: "half"` is required by undici),
   * and the manifest rides the `X-Uzi-Recovery-Manifest` JSON header rather than a JSON
   * field. A non-2xx throws RequestError (the caller keeps the source pinned and retries);
   * a 2xx returns the capture's post-upload status. The per-request timeout matches the
   * other terminal-boundary RPCs.
   */
  async uploadRecoveryBundle(
    runId: string,
    captureId: string,
    manifest: RecoveryUploadManifest,
    bundle: Readable,
    boundarySignal?: AbortSignal,
  ): Promise<RecoveryCaptureStatusResponse> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/${encodeURIComponent(captureId)}/upload`;
    const init: RequestInit = {
      method: "POST",
      headers: {
        Authorization: `Bearer ${this.token}`,
        "X-Client-Version": this.version,
        "Content-Type": "application/octet-stream",
        "X-Uzi-Recovery-Manifest": JSON.stringify(manifest),
      },
      body: bundle,
      duplex: "half",
      signal: boundarySignal
        ? AbortSignal.any([boundarySignal, maintenanceSignal(this.httpTimeoutMs)])
        : maintenanceSignal(this.httpTimeoutMs),
    };
    const res = await maintenanceFetch(fetch, this.baseUrl + path, init);
    if (res.status >= 400) throw await this.toError("POST", path, res);
    const text = await readResponseText(res);
    return (text ? JSON.parse(text) : {}) as RecoveryCaptureStatusResponse;
  }

  /** Release the run's custody after a successful full publication (D3). JSON POST with an
   *  empty body; idempotent (holds_released is 0 once none remain open). Throws
   *  RequestError on 4xx/5xx. */
  async releaseRecoveryCustody(
    runId: string,
    generation?: number,
    releaseEvidence?: string,
    finalDisposition?: RecoveryReleaseRequest["final_disposition"],
    signal?: AbortSignal,
    replayProof?: RecoveryExactHold,
  ): Promise<RecoveryReleaseResponse> {
    // Backward-compatible: an omitted generation posts an empty body (the v1 settle-by-
    // run+worker path); a v2 caller names the exact generation (PRD #1349 M1, D1/D2).
    if (this.inventoryGuardedClaims.has(`${runId}:${generation}`) && finalDisposition === undefined) {
      throw new Error("guarded generation requires final inventory; legacy release refused");
    }
    const body: RecoveryReleaseRequest = generation !== undefined ? { generation } : {};
    // PRD #1392 M1/M2 (fact 9): stamp the release's evidence class when the caller knows it
    // ({publication, forge_no_output}); an omitted class is allowed (the api stores NULL).
    if (finalDisposition !== undefined) {
      if (!Number.isSafeInteger(generation) || (generation ?? 0) <= 0) {
        throw new Error("final inventory release requires an exact positive safe generation");
      }
      if (!this.hasFeature("recovery_inventory_v1")) throw new Error("inventory feature unavailable; final release retained");
      // New held FINALs require negotiation. Only a matching released receipt may recover its
      // original ACK while publication is disabled; the GET proof itself never grants an ACK.
      if (finalDisposition.kind === "held_publication" && !this.hasFeature(HELD_PUBLICATION_FEATURE) && !this.hasHeldPublicationV2() &&
          !this.allowsClosedHeldReplay(runId, generation, releaseEvidence, finalDisposition, replayProof)) {
        throw new HeldFeatureUnavailableError();
      }
      body.final_disposition = finalDisposition;
    }
    if (releaseEvidence !== undefined) body.release_evidence = releaseEvidence;
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/archives/release`,
      body,
      this.httpTimeoutMs,
      signal,
      RECOVERY_RELEASE_RESPONSE_MAX_BYTES,
      true,
      undefined,
      { runId, targetGeneration: generation },
      currentReleaseDispatchGuard(),
    )) as RecoveryReleaseResponse;
  }

  /** Closed proof permits only recovering the ACK for the same immutable held FINAL. */
  private allowsClosedHeldReplay(runId: string, generation: number | undefined, evidence: string | undefined,
    disposition: NonNullable<RecoveryReleaseRequest["final_disposition"]>, proof: unknown): boolean {
    if (!this.hasExactHoldCapability || !terminalUUID(this.registeredWorkerId) ||
        !terminalUUID(runId) || !terminalGeneration(generation) || generation <= 0 || !isRecord(proof) ||
        proof.state !== "released" || proof.inventory_guarded !== true ||
        proof.run_id !== runId || proof.generation !== generation ||
        proof.original_worker_id !== this.registeredWorkerId || !terminalUUID(proof.hold_id) ||
        !terminalUUID(proof.repo_id) || typeof proof.original_worker_identity !== "string" ||
        !proof.original_worker_identity.trim() || !terminalGeneration(proof.current_claim_generation) ||
        proof.current_claim_generation < generation || typeof proof.claim_released !== "boolean" ||
        typeof proof.run_status !== "string" ||
        !["queued", "claimed", "running", "awaiting_approval", "awaiting_input", "awaiting_followup", "limit_wait", "pool_wait", "paused", "recovery_wait", "completed", "failed", "cancelled"].includes(proof.run_status) ||
        (proof.run_worker_id !== undefined && !terminalUUID(proof.run_worker_id)) ||
        (proof.recovery_wait_cause !== undefined && typeof proof.recovery_wait_cause !== "string") ||
        proof.live_worker_id !== undefined || proof.live_run_id !== undefined ||
        !validExactClosedProof(proof) || proof.release_evidence !== "held_publication" ||
        (evidence !== undefined && evidence !== proof.release_evidence) || !isRecord(proof.final_receipt)) return false;
    // These wire objects are flat. Compare every defined key, including unexpected fields.
    const receipt = proof.final_receipt;
    const body = disposition as unknown as Record<string, unknown>;
    const keys = Object.keys(receipt).filter(k => receipt[k] !== undefined).sort();
    const bodyKeys = Object.keys(body).filter(k => body[k] !== undefined).sort();
    return keys.length === bodyKeys.length && keys.every((key, i) =>
      key === bodyKeys[i] && typeof receipt[key] === "string" && receipt[key] === body[key]);
  }

  /** New attempts need headroom; original terminal recognition is independent of admission. */
  canStartPublicationCompletion(runId: string, generation: number): boolean {
    MaintenanceBudget.current()?.check();
    const key = `${runId}:${generation}`;
    const claim = this.completionClaims.get(key);
    const hold = this.completionHolds.get(key);
    if (this.completionInventoryUnreadable ||
        claim === null || (claim && (!claim.eligible || !claim.guarded)) || hold === null) return false;
    // Reserve both provenance slots synchronously, before the runner can await journal installation.
    return this.allowCompletionBinding(key);
  }

  /** Called only with persisted receipt proof after actual terminal resolution/removal. */
  releasePublicationCompletion(receipt: CompletedPublicationReceipt, incarnation?: Readonly<object>): void {
    MaintenanceBudget.current()?.check();
    if (incarnation !== undefined && incarnation !== this.completionRetirementIncarnation) return;
    if (this.completionInventoryUnreadable || this.receiptIncarnations.get(receipt) !== this.completionIncarnation) return;
    const key = `${receipt.run_id}:${receipt.generation}`;
    const claim = this.completionClaims.get(key);
    const hold = this.completionHolds.get(key);
    if (claim === null || hold === null || (hold !== undefined && hold !== receipt.hold_id) ||
        (claim && (!claim.eligible || !claim.guarded ||
          (claim.repoId !== undefined && claim.repoId !== receipt.repo_id) ||
          (claim.forgeType !== undefined && claim.forgeType !== receipt.forge_type) ||
          (claim.branch !== undefined && claim.branch !== receipt.branch)))) return;
    this.detachPublicationCompletion(receipt.run_id, key);
  }

  /** Capture before asynchronous retirement authority checks; same-worker refresh preserves it. */
  capturePublicationCompletionRetirement(): Readonly<object> {
    return this.completionRetirementIncarnation;
  }

  /** Runner notification after authorized deletion and positive absence of both original reports. */
  releaseRetiredPublicationCompletion(runId: string, generation: number, incarnation: Readonly<object>): void {
    MaintenanceBudget.current()?.check();
    if (incarnation !== this.completionRetirementIncarnation || this.completionInventoryUnreadable) return;
    const key = `${runId}:${generation}`;
    const claim = this.completionClaims.get(key);
    if (claim === null || this.completionHolds.get(key) === null ||
        (claim && !claim.eligible)) return;
    this.detachPublicationCompletion(runId, key);
  }

  private detachPublicationCompletion(runId: string, key: string): void {
    this.completionClaims.delete(key);
    this.completionHolds.delete(key);
    const reservation = this.completionReservations.get(key);
    if (!reservation) return;
    reservation.live = false;
    // At most 2048 tickets per 2048 identities. A sibling failure never blocks detach.
    for (const ticket of this.completionTickets) {
      if (ticket.runId !== undefined && ticket.runId !== runId) continue;
      ticket.exclusions.add(key);
      reservation.tickets.add(ticket);
    }
    if (reservation.tickets.size === 0) this.completionReservations.delete(key);
  }

  private rememberIneligibleCompletionClaim(key: string): void {
    if (this.completionReservations.has(key)) {
      this.completionClaims.set(key, null);
      return;
    }
    for (const bit of this.ineligibleCompletionClaimBits(key)) {
      this.ineligibleCompletionClaims[bit >>> 3] = (this.ineligibleCompletionClaims[bit >>> 3] ?? 0) | (1 << (bit & 7));
    }
  }

  private ineligibleCompletionClaimBits(key: string): number[] {
    const digest = createHash("sha256").update(key).digest();
    const bitCount = this.ineligibleCompletionClaims.length * 8;
    return [0, 4, 8].map(offset => digest.readUInt32BE(offset) % bitCount);
  }

  private allowCompletionBinding(key: string): boolean {
    const prior = this.completionReservations.get(key);
    if (prior) { prior.live = true; return true; }
    if (this.ineligibleCompletionClaimBits(key).every(bit =>
      ((this.ineligibleCompletionClaims[bit >>> 3] ?? 0) & (1 << (bit & 7))) !== 0)) return false;
    if (this.completionReservations.size * 2 >= COMPLETION_BINDINGS_MAX) return false;
    this.completionReservations.set(key, { live: true, tickets: new Set() });
    return true;
  }

  private beginCompletionObservation(runId?: string): CompletionTicket {
    if (this.completionTickets.size >= COMPLETION_OBSERVATIONS_MAX)
      throw new Error("completion observation bookkeeping limit exceeded");
    const ticket: CompletionTicket = { incarnation: this.completionIncarnation, runId, exclusions: new Set() };
    this.completionTickets.add(ticket);
    return ticket;
  }

  private endCompletionObservation(ticket: CompletionTicket): void {
    // Registration clears the set; an old incarnation's finally must not detach new work.
    if (ticket.incarnation !== this.completionIncarnation || !this.completionTickets.delete(ticket)) return;
    for (const key of ticket.exclusions) {
      const reservation = this.completionReservations.get(key);
      if (!reservation) continue;
      reservation.tickets.delete(ticket);
      if (!reservation.live && reservation.tickets.size === 0) this.completionReservations.delete(key);
    }
  }

  /** Observe one exact hold against the caller's local identity. This never updates
   * completion inventories, receipt incarnations, or FINAL acknowledgement state. */
  async getExactRecoveryHold(
    runId: string,
    generation: number,
    expected: { holdId: string; repoId: string },
    signal?: AbortSignal,
  ): Promise<RecoveryExactHold | undefined> {
    // Publication advertisement can be disabled while reconciliation stays readable.
    // An older API ignores the query and supplies no exact_hold, which remains unknown.
    if (!this.hasExactHoldCapability ||
        !this.registeredWorkerId || !terminalUUID(runId) || !terminalGeneration(generation) || generation <= 0 ||
        !terminalUUID(expected.holdId) || !terminalUUID(expected.repoId)) return undefined;
    const worker = this.registeredWorkerId;
    const incarnation = this.completionIncarnation;
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds?generation=${generation}`;
    const res = await this.fetchRaw("GET", path, undefined, this.httpTimeoutMs, signal);
    if (res.status >= 400) throw await this.toError("GET", path, res);
    let body: unknown;
    try { body = JSON.parse(await readBoundedText(res, COMPLETION_HOLDS_MAX_BYTES, true, signal)); }
    catch { MaintenanceBudget.current()?.check(); return undefined; }
    MaintenanceBudget.current()?.check();
    if (incarnation !== this.completionIncarnation || worker !== this.registeredWorkerId ||
        !this.hasExactHoldCapability ||
        !isRecord(body) || body.run_id !== runId || !isRecord(body.exact_hold)) return undefined;
    return this.validateExactRecoveryHold(body.exact_hold, runId, generation, worker, expected);
  }

  /** Authenticated observation without local hold/repo binding. Closed facts may
   * support refusal-only persistence; never an ACK, cleanup or producer authority. */
  async getBindinglessRecoveryHold(
    runId: string,
    generation: number,
    signal?: AbortSignal,
  ): Promise<RecoveryExactHold | undefined> {
    const supported = () => this.hasBindinglessHoldCapability && this.hasFeature("recovery_bindingless_closed_v1");
    const worker = this.registeredWorkerId;
    if (!supported() || !worker || !terminalUUID(runId) || !terminalGeneration(generation) || generation <= 0)
      return undefined;
    const epoch = this.inputObservationEpoch;
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds?generation=${generation}`;
    const res = await this.fetchRaw("GET", path, undefined, this.httpTimeoutMs, signal);
    if (res.status !== 200 || res.headers.get("Uzi-Recovery-Observation") !== "recovery_bindingless_closed_v1") {
      if (ownedResponses.has(res)) await discardResponse(res);
      else void res.body?.cancel().catch(() => undefined);
      MaintenanceResources.checkIfActive();
      MaintenanceBudget.current()?.check();
      MaintenanceBudget.signal()?.throwIfAborted();
      signal?.throwIfAborted();
      return undefined;
    }
    let body: unknown;
    try { body = JSON.parse(await readBoundedText(res, COMPLETION_HOLDS_MAX_BYTES, true, signal)); }
    catch {
      MaintenanceResources.checkIfActive();
      MaintenanceBudget.current()?.check();
      MaintenanceBudget.signal()?.throwIfAborted();
      signal?.throwIfAborted();
      return undefined;
    }
    MaintenanceResources.checkIfActive();
    MaintenanceBudget.current()?.check();
    MaintenanceBudget.signal()?.throwIfAborted();
    signal?.throwIfAborted();
    if (epoch !== this.inputObservationEpoch || worker !== this.registeredWorkerId || !supported() ||
        !isRecord(body) || body.run_id !== runId || !isRecord(body.exact_hold)) return undefined;
    return this.validateExactRecoveryHold(body.exact_hold, runId, generation, worker);
  }

  private validateExactRecoveryHold(
    value: Record<string, unknown>, runId: string, generation: number, worker: string,
    expected?: { holdId: string; repoId: string },
  ): RecoveryExactHold | undefined {
    if (value.run_id !== runId || value.generation !== generation || !terminalUUID(value.hold_id) || !terminalUUID(value.repo_id) ||
        (expected !== undefined && (value.hold_id !== expected.holdId || value.repo_id !== expected.repoId)) ||
        value.original_worker_id !== worker ||
        typeof value.original_worker_identity !== "string" || !value.original_worker_identity.trim() ||
        value.inventory_guarded !== true || (value.run_worker_id !== undefined && !terminalUUID(value.run_worker_id)) ||
        (value.recovery_wait_cause !== undefined && typeof value.recovery_wait_cause !== "string") || !terminalGeneration(value.current_claim_generation) ||
        value.current_claim_generation < generation || typeof value.claim_released !== "boolean" ||
        typeof value.run_status !== "string" || !["queued", "claimed", "running", "awaiting_approval", "awaiting_input", "awaiting_followup", "limit_wait", "pool_wait", "paused", "recovery_wait", "completed", "failed", "cancelled"].includes(value.run_status)) return undefined;
    if (value.state === "open") {
      if (value.live_worker_id !== worker || value.live_run_id !== runId || value.release_evidence !== undefined ||
          value.final_receipt !== undefined || value.completed_publication_receipt !== undefined) return undefined;
    } else if (value.state === "released" || value.state === "discarded") {
      if (value.live_worker_id !== undefined || value.live_run_id !== undefined || !validExactClosedProof(value)) return undefined;
    } else return undefined;
    return value as unknown as RecoveryExactHold;
  }

  /**
   * Strict producer-only bootstrap: one complete inventory followed by one exact read,
   * with no retries or completion/ACK bookkeeping. Unknown repo identity is learned only
   * for settlement; callers must independently prove local source/output continuity.
   * Re-observe with the same expected identities before charging/effects, and call
   * isCurrentTerminalMaintenanceHold immediately before each effect. Neither a fresh
   * observation nor its currency token grants producer admission or cleanup authority.
   */
  async observeTerminalMaintenanceHold(
    runId: string,
    generation: number,
    expected?: { holdId: string; repoId: string },
    signal?: AbortSignal,
  ): Promise<TerminalMaintenanceHoldObservation> {
    expected = expected === undefined ? undefined : { ...expected };
    const worker = this.registeredWorkerId;
    const epoch = this.inputObservationEpoch;
    const incarnation = this.completionIncarnation;
    const current = () => worker !== undefined && worker === this.registeredWorkerId &&
      epoch === this.inputObservationEpoch && incarnation === this.completionIncarnation;
    if (!maintenanceUUID(runId) || !terminalGeneration(generation) || generation <= 0 ||
        (expected !== undefined && (!maintenanceUUID(expected.holdId) || !maintenanceUUID(expected.repoId))))
      return { ok: false, reason: "invalid_request" };
    if (!maintenanceUUID(worker) || !this.hasExactHoldCapability) return { ok: false, reason: "unsupported" };
    try {
      const read = async (query: string): Promise<unknown> => {
        const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds${query}`;
        const res = await this.fetchRaw("GET", path, undefined, this.httpTimeoutMs, signal);
        // Do not retain or interpret error bodies (including an old API's 404).
        if (res.status !== 200) {
          // Owned refusal joins its source; other callers retain best-effort cleanup (#2888).
          if (ownedResponses.has(res)) await discardResponse(res);
          else void res.body?.cancel().catch(() => undefined);
          throw new Error("maintenance observation unavailable");
        }
        return JSON.parse(await readBoundedText(res, COMPLETION_HOLDS_MAX_BYTES, true, signal));
      };
      const listing = await read("");
      if (!current()) return { ok: false, reason: "registration_changed" };
      if (!isRecord(listing) || !Array.isArray(listing.holds))
        return { ok: false, reason: "invalid_inventory" };
      MaintenanceResources.consumeIfActive("adminEntries", listing.holds.length);
      if (listing.run_id !== runId || listing.holds.length > COMPLETION_HOLDS_MAX_ITEMS)
        return { ok: false, reason: "invalid_inventory" };
      const ids = new Set<string>(), generations = new Set<number>();
      let selected: Record<string, unknown> | undefined;
      // At most 1024 siblings, one pass. Any bad sibling refuses the whole observation.
      for (const row of listing.holds) {
        if (!validMaintenanceHoldRow(row, runId, worker)) return { ok: false, reason: "invalid_inventory" };
        const id = (row.hold_id as string).toLowerCase(), gen = row.generation as number;
        if (ids.has(id) || generations.has(gen)) return { ok: false, reason: "ambiguous_hold" };
        ids.add(id); generations.add(gen);
        if (gen === generation) selected = row;
      }
      if (!selected || selected.inventory_guarded !== true ||
          (expected && selected.hold_id !== expected.holdId)) return { ok: false, reason: "ambiguous_hold" };
      const body = await read(`?generation=${generation}`);
      if (!current()) return { ok: false, reason: "registration_changed" };
      MaintenanceResources.consumeIfActive("adminEntries", 1);
      if (!isRecord(body) || body.run_id !== runId || !isRecord(body.exact_hold))
        return { ok: false, reason: "invalid_exact_hold" };
      const value = body.exact_hold;
      if (value.run_id !== runId || value.hold_id !== selected.hold_id || value.generation !== generation ||
          !maintenanceUUID(value.repo_id) || (expected && value.repo_id !== expected.repoId) ||
          value.original_worker_id !== worker || !maintenanceProvenanceLabel(value.original_worker_identity) ||
          value.inventory_guarded !== true || value.state !== "open" ||
          value.live_worker_id !== worker || value.live_run_id !== runId ||
          !["failed", "cancelled", "completed"].includes(value.run_status as string) ||
          !terminalGeneration(value.current_claim_generation) || value.current_claim_generation < generation ||
          typeof value.claim_released !== "boolean" ||
          (value.run_worker_id !== undefined && !maintenanceUUID(value.run_worker_id)) ||
          (value.recovery_wait_cause !== undefined && typeof value.recovery_wait_cause !== "string") ||
          value.release_evidence !== undefined || value.final_receipt !== undefined ||
          value.completed_publication_receipt !== undefined || selected.completed_publication_receipt !== undefined ||
          (value.completed_publication_reason !== undefined &&
            decodeCompletedPublicationReason(value.completed_publication_reason) === undefined))
        return { ok: false, reason: "invalid_exact_hold" };
      const token = Object.freeze({});
      this.maintenanceObservations.set(token, { worker, epoch, incarnation });
      // Project known custody facts only; extra response fields never leave this seam.
      const observed: RecoveryExactHold = {
        run_id: runId, hold_id: selected.hold_id as string, generation, repo_id: value.repo_id,
        original_worker_id: worker, original_worker_identity: value.original_worker_identity as string,
        live_worker_id: worker, live_run_id: runId, inventory_guarded: true, state: "open",
        run_status: value.run_status as string, current_claim_generation: value.current_claim_generation,
        claim_released: value.claim_released as boolean,
        ...(value.run_worker_id === undefined ? {} : { run_worker_id: value.run_worker_id as string }),
      };
      return { ok: true, hold: Object.freeze(observed), token };
    } catch {
      MaintenanceResources.checkIfActive();
      MaintenanceBudget.current()?.check();
      return { ok: false, reason: current() ? "unavailable" : "registration_changed" };
    }
  }

  /** Local, synchronous, no-effect registration fence; does not refresh server custody. */
  isCurrentTerminalMaintenanceHold(token: Readonly<object>): boolean {
    const binding = this.maintenanceObservations.get(token);
    return binding !== undefined && binding.worker === this.registeredWorkerId &&
      binding.epoch === this.inputObservationEpoch && binding.incarnation === this.completionIncarnation &&
      this.hasExactHoldCapability;
  }

  /** listRecoveryHolds returns this worker's own open custody holds on a run — the
   *  post-clone generation-exact inventory (PRD #1349 M1, D3). holds is always an array. */
  async listRecoveryHolds(runId: string, signal?: AbortSignal): Promise<RecoveryHoldsResponse> {
    const incarnation = this.completionIncarnation;
    MaintenanceBudget.current()?.check();
    const ticket = this.beginCompletionObservation(runId);
    try {
      const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds`;
      const res = await this.fetchRaw("GET", path, undefined, this.httpTimeoutMs, signal);
      if (res.status >= 400) throw await this.toError("GET", path, res);
      let response: RecoveryHoldsResponse;
      try {
        const text = await readBoundedText(res, COMPLETION_HOLDS_MAX_BYTES, true);
        response = (text ? JSON.parse(text) : undefined) as RecoveryHoldsResponse;
      } catch (err) {
        MaintenanceBudget.current()?.check();
        if (incarnation === this.completionIncarnation) this.completionInventoryUnreadable = true;
        throw err;
      }
      MaintenanceBudget.current()?.check();
      if (Array.isArray(response?.holds) && response.holds.length > COMPLETION_HOLDS_MAX_ITEMS) {
        if (incarnation === this.completionIncarnation) this.completionInventoryUnreadable = true;
        throw new Error("recovery hold inventory exceeds item limit");
      }
      if (incarnation !== this.completionIncarnation) return response;
      if (response?.run_id !== runId || !Array.isArray(response.holds)) this.completionInventoryUnreadable = true;
      if (this.registeredWorkerId && response?.run_id === runId && Array.isArray(response.holds)) {
        const seen = new Set<number>();
        // One bounded pass, no retries; malformed siblings latch hard refusal without blocking siblings.
        for (const hold of response.holds) {
          if (!isRecord(hold) || !terminalGeneration(hold.generation) || hold.generation <= 0) { this.completionInventoryUnreadable = true; continue; }
          const key = `${runId}:${hold.generation}`;
          if (ticket.exclusions.has(key) || !this.allowCompletionBinding(key)) continue;
          const prior = this.completionHolds.get(key);
          const id = terminalUUID(hold.hold_id) && hold.inventory_guarded === true ? hold.hold_id : null;
          this.completionHolds.set(key, seen.has(hold.generation) || (prior !== undefined && prior !== id) ? null : id);
          seen.add(hold.generation);
        }
      }
      return response;
    } finally { this.endCompletionObservation(ticket); }
  }

  /** settleRecoveryHold asks the api to settle ONE older-generation custody hold on a completed
   *  run by ANCESTRY (issue #1582): POST /runs/{id}/recovery-holds/{holdID}/settle with the strict
   *  candidate body. The api proves ancestry through the forge itself; the worker never sends a
   *  verdict. Throws RequestError on 4xx/5xx (the caller decides retry vs terminal); `signal` aborts
   *  an in-flight call on worker shutdown. */
  async settleRecoveryHold(
    runId: string,
    holdId: string,
    req: RecoverySettleRequest,
    signal?: AbortSignal,
  ): Promise<RecoverySettleResponse> {
    // Build the body field-by-field so nothing beyond the five strict fields can ride along.
    const body: RecoverySettleRequest = {
      predecessor_generation: req.predecessor_generation,
      successor_generation: req.successor_generation,
      pushed_sha: req.pushed_sha,
      source_sha: req.source_sha,
      adopted_sha: req.adopted_sha,
    };
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds/${encodeURIComponent(holdId)}/settle`,
      body,
      undefined,
      signal,
      undefined,
      false,
      undefined,
      { runId, targetGeneration: body.predecessor_generation },
    )) as RecoverySettleResponse;
  }

  /** settleRecoveryHoldLive asks the api to settle ONE older-generation custody hold while the
   *  resumed run is still live (issue #1751 M2): POST /runs/{id}/recovery-holds/{holdID}/settle-live
   *  with the strict six-field body. Same answer shape and error contract as
   *  {@link settleRecoveryHold}: throws RequestError on 4xx/5xx (a 404 is also an older api without
   *  the route), bounded by the client's request timeout, and `signal` aborts an in-flight call. */
  async settleRecoveryHoldLive(
    runId: string,
    holdId: string,
    req: RecoveryLiveSettleRequest,
    signal?: AbortSignal,
  ): Promise<RecoverySettleResponse> {
    // Build the body field-by-field so nothing beyond the six strict fields can ride along.
    const body: RecoveryLiveSettleRequest = {
      predecessor_generation: req.predecessor_generation,
      successor_generation: req.successor_generation,
      published_sha: req.published_sha,
      source_sha: req.source_sha,
      adopted_sha: req.adopted_sha,
      target: req.target,
    };
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/recovery-holds/${encodeURIComponent(holdId)}/settle-live`,
      body,
      undefined,
      signal,
      undefined,
      false,
      undefined,
      { runId, targetGeneration: body.predecessor_generation },
    )) as RecoverySettleResponse;
  }

  async getInputs(runId: string, claimGeneration?: number, signal?: AbortSignal, maxResponseBytes?: number): Promise<{ inputs: UserInput[]; staleObservation?: true; terminalCancelled?: { run_id: string; generation: number }; terminalOutcome?: TerminalOutcome; credentialSwitch?: { generation: number; op_id?: string; target_secret_id?: string }; receipts?: boolean; nowSummary?: boolean }> {
    const query = claimGeneration !== undefined && claimGeneration > 0
      ? `?claim_generation=${encodeURIComponent(claimGeneration)}` : "";
    const epoch = this.inputObservationEpoch;
    let res: InputsResponse;
    try {
      res = (await this.inputJSON("GET", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/inputs${query}`, undefined, signal, maxResponseBytes)) as InputsResponse;
    } catch (err) {
      if (epoch !== this.inputObservationEpoch) return { inputs: [], staleObservation: true };
      throw err;
    }
    if (epoch !== this.inputObservationEpoch) return { inputs: [], staleObservation: true };
    const control = res.terminal_cancelled;
    const terminalCancelled = isRecord(control) && terminalUUID(control.run_id) && control.run_id === runId &&
      terminalGeneration(control.generation) && control.generation > 0 ? control : undefined;
    // PRD #1247 M5b: the held-state credential-switch signal rides EVERY inputs response (including
    // an empty-inputs poll), surfaced beside the inputs. The runner's poll trips the switch off it
    // (steering.maybeTripCredentialSwitch); a legacy caller that reads only `.inputs` is unaffected.
    // Issue #1673: `receipts` is the server's per-reply declaration of receipt mode.
    // PRD #2603: `now_summary` is the run's effective Now-summary setting; absent ⇒ off.
    // Issue #5068: the provenance of the control, only ever read beside a valid terminal_cancelled.
    const terminalOutcome = terminalCancelled && (res.terminal_outcome === "plan_expiry" || res.terminal_outcome === "owner_cancel")
      ? res.terminal_outcome : undefined;
    return { inputs: res.inputs ?? [], ...(terminalCancelled ? { terminalCancelled } : {}), ...(terminalOutcome ? { terminalOutcome } : {}), credentialSwitch: res.credential_switch ? credentialSwitchSignal(res.credential_switch) : undefined, receipts: res.receipts === true, nowSummary: res.now_summary === true };
  }

  async ackInputs(runId: string, ids: number[], claimGeneration: number): Promise<InputReceipt> {
    return (await this.inputJSON("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/inputs/ack`,
      { ids, claim_generation: claimGeneration })) as InputReceipt;
  }

  async applyInputs(runId: string, ids: number[], claimGeneration: number): Promise<InputReceipt> {
    return (await this.inputJSON("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/inputs/applied`,
      { ids, claim_generation: claimGeneration })) as InputReceipt;
  }

  /** Issue #1800: report follow_up rows this worker really put into an executor prompt (POST
   *  /worker/runs/{id}/inputs/included). The reply lists only the rows newly stamped, so unlike ack
   *  and applied its ids need not equal the request's. The server fences on the run's current
   *  worker and generation in any status, so the receipt still lands after the terminal report. A
   *  400 means the capability or the ids were refused; a 404 means the run is not owned or the api
   *  predates the route (the caller tells them apart and stops sending). */
  async includeInputs(runId: string, ids: number[], claimGeneration: number): Promise<InputReceipt> {
    return (await this.inputJSON("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/inputs/included`,
      { ids, claim_generation: claimGeneration })) as InputReceipt;
  }

  /** Issue #1604: settle this claim's own approve_plan rows that were disposed of without a gate
   *  taking them (stale, superseded, or after the gate closed) as applied with disposition
   *  'superseded' (POST /worker/runs/{id}/inputs/discarded). The server does not count such a row as
   *  the human approval and leaves it out of the replay list. Same reply and status mapping as
   *  applyInputs; an older api answers 404 for the route. */
  async discardInputs(runId: string, ids: number[], claimGeneration: number): Promise<InputReceipt> {
    return (await this.inputJSON("POST", `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/inputs/discarded`,
      { ids, claim_generation: claimGeneration })) as InputReceipt;
  }

  /** Issue #5142: the deadline the API currently holds for this running eval trial (GET /worker/runs/{id}/eval-wall).
   *  `deadlineAt` is the API's string, to be echoed back byte for byte. Undefined, with no request, when the API does
   *  not advertise `eval_wall_extend_v1`, and undefined, silently, for any 404 and any 409 (the API answers 409
   *  `stale_claim` for a claim that no longer owns a running, stamped trial): there is nothing to deliver. Any other
   *  refusal, a transport failure or a malformed reply throws; the poller retries on its next tick. */
  async getEvalWall(runId: string, claim: { claimGeneration: number; registerNonce: string }, signal?: AbortSignal):
    Promise<{ deadlineAt: string; ackRequested: boolean } | undefined> {
    if (!this.hasFeature(EVAL_WALL_EXTEND_FEATURE)) return undefined;
    const bare = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/eval-wall`;
    const path = `${bare}?claim_generation=${claim.claimGeneration}&register_nonce=${encodeURIComponent(claim.registerNonce)}`;
    let reply: unknown;
    try {
      reply = await this.inputJSON("GET", path, undefined, signal, EVAL_WALL_RESPONSE_MAX_BYTES);
    } catch (error) {
      if (error instanceof RequestError && (error.status === 404 || error.status === 409)) return undefined;
      // The registration nonce rides the query string; a refusal's message must not carry it into a log.
      if (error instanceof RequestError)
        throw new RequestError(error.method, bare, error.status, error.body, error.retryAfterHeaderMs, error.bodyEvidence);
      throw error;
    }
    if (!isRecord(reply) || typeof reply.deadline_at !== "string" || reply.deadline_at === "" ||
        typeof reply.ack_requested !== "boolean" || reply.claim_generation !== claim.claimGeneration)
      throw new Error("invalid eval wall response");
    return { deadlineAt: reply.deadline_at, ackRequested: reply.ack_requested };
  }

  /** Issue #5142: acknowledge the delivery (POST /worker/runs/{id}/eval-wall). `armedDeadlineAt` is the deadline this
   *  worker really honours; `refusedDeadlineAt`, when sent, is the later one it refused. Both are the API's own strings.
   *  A 409 `stale_claim` is "stale" (nothing to acknowledge any more); anything else that is not a 204 throws. */
  async ackEvalWall(runId: string, request: { claimGeneration: number; registerNonce: string; armedDeadlineAt: string; refusedDeadlineAt?: string },
    signal?: AbortSignal): Promise<"acked" | "stale"> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/eval-wall`;
    try {
      await this.inputJSON("POST", path, {
        claim_generation: request.claimGeneration,
        register_nonce: request.registerNonce,
        armed_deadline_at: request.armedDeadlineAt,
        ...(request.refusedDeadlineAt === undefined ? {} : { refused_deadline_at: request.refusedDeadlineAt }),
      }, signal);
      return "acked";
    } catch (error) {
      if (isStaleEvalWallClaim(error)) return "stale";
      throw error;
    }
  }

  /** Issue #1660: the run's ALREADY-CONSUMED follow_up inputs, oldest first (GET
   *  /worker/runs/{id}/follow-ups). READ ONLY: unlike getInputs it consumes nothing. The runner
   *  seeds them into the steering channel on every claim so a follow-up an earlier claim consumed
   *  still reaches this claim's subagents. Throws a RequestError on 4xx/5xx, and an Error on a
   *  200 whose body has no `inputs` array or any row without an integer id, a string kind, and
   *  a string or null body. Issue #1800: each row also carries `included_at` (when a follow-up
   *  was reported as put into a prompt; omitted when null) and `inclusion_reported` (whether the
   *  api tracks inclusion for this run; false when the field is absent). */
  async getConsumedFollowUps(runId: string): Promise<UserInput[]> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/follow-ups`;
    const res = (await this.getJSON(path)) as { inputs?: unknown } | undefined;
    // A 200 without an inputs array is an error, never "no follow-ups": treating it as empty
    // would dispatch subagents without the run's earlier constraints.
    if (!Array.isArray(res?.inputs)) throw new Error(`GET ${path}: response has no inputs array`);
    // Every row, not just the array: one malformed row fails the whole read, so the caller
    // retries or fails closed and never seeds half a response.
    const out: UserInput[] = [];
    for (const row of res.inputs as unknown[]) {
      const r = row as { id?: unknown; kind?: unknown; body?: unknown; included_at?: unknown; inclusion_reported?: unknown } | null;
      if (
        typeof r !== "object" ||
        r === null ||
        !Number.isSafeInteger(r.id) ||
        typeof r.kind !== "string" ||
        !(r.body === null || r.body === undefined || typeof r.body === "string") ||
        !(r.included_at === null || r.included_at === undefined || typeof r.included_at === "string") ||
        !(r.inclusion_reported === undefined || typeof r.inclusion_reported === "boolean")
      )
        throw new Error(`GET ${path}: malformed inputs row`);
      // Issue #1800: an api that predates inclusion reporting sends neither field; absent
      // inclusion_reported reads as false, so such a row is never re-queued as "unincluded".
      // A raw `included_at: null` is dropped here (the spread would carry it past the type).
      const { included_at: _rawIncludedAt, ...rest } = r as unknown as UserInput & { included_at?: unknown };
      out.push({
        ...rest,
        inclusion_reported: r.inclusion_reported === true,
        ...(typeof r.included_at === "string" && r.included_at !== "" ? { included_at: r.included_at } : {}),
      });
    }
    return out;
  }

  async getCodeSnapshotCleanup(leadId: string, signal?: AbortSignal): Promise<CodeSnapshotCleanup> {
    return decodeCodeSnapshotCleanup(await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${leadId}/ownership?purpose=code_snapshot`, 3000, 16 * 1024, signal));
  }

  /** issue #559: lightweight read-only ownership/terminality probe for the interactive
   *  park-SKIP path. Returns the run's current status. Throws a RequestError on 4xx/5xx —
   *  the caller distinguishes a DEFINITIVE 404 (run not owned / reclaimed) from a transient
   *  error via `err.status`. Reuses GetRunOwnedByWorker server-side; no new query. */
  async getRunOwnership(runId: string, options: { signal?: AbortSignal; deadline: number }): Promise<RunOwnershipResponse>;
  async getRunOwnership(runId: string, signal?: AbortSignal): Promise<RunOwnershipResponse>;
  async getRunOwnership(runId: string, options?: AbortSignal | { signal?: AbortSignal; deadline: number }): Promise<RunOwnershipResponse>;
  async getRunOwnership(runId: string, options?: AbortSignal | { signal?: AbortSignal; deadline: number }): Promise<RunOwnershipResponse> {
    const budget = options && !(options instanceof AbortSignal) ? options : undefined;
    const signal = options instanceof AbortSignal ? options : budget
      ? budget.signal ?? AbortSignal.timeout(Math.max(1, budget.deadline - Date.now())) : undefined;
    signal?.throwIfAborted();
    if (budget && Date.now() >= budget.deadline) throw new Error("report HTTP deadline");
    // Bound actual streamed bytes before ownership can authorize recovery retirement.
    const raw = (await this.getJSON(`${WORKER_API_PREFIX}/runs/${runId}/ownership`,
      budget ? Math.max(1, budget.deadline - Date.now()) : undefined, 16 * 1024,
      signal)) as RunOwnershipResponse;
    return parseOwnershipPublicationHold(raw);
  }

  /** PRD 4416 M2: the secret variable versions a run was delivered, for a publish scan that has no live
   *  claim (after a restart or once the run is terminal). GET /worker/runs/{id}/run-env-redact. Resolves to
   *  `{protected:false}` when the run holds no secret receipt or has no governing run (not lead-lane, not
   *  a cross-check child). Throws a RequestError on 404 and 409 (`vault_locked`, `run_env_history_unavailable`,
   *  `run_env_redact_closed`), and a decoder error on a malformed body. A 404 whose JSON body carries the code
   *  `run_env_run_not_found` (not this worker's run, or deleted) and a 409 withhold the publish; a 404 with no
   *  code (the route is absent) withholds unless the worker's local marker proves the run never received
   *  variables here (resolveScanNeedles). A 404 with another code, and every other throw, withholds. The body carries plaintext secrets
   *  and is never logged. */
  async getRunEnvRedact(runId: string, signal?: AbortSignal): Promise<RunEnvRedactResponse> {
    const timeout = AbortSignal.timeout(RUN_ENV_REDACT_TIMEOUT_MS);
    const raw = await this.getJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/run-env-redact`,
      RUN_ENV_REDACT_TIMEOUT_MS, RUN_ENV_REDACT_MAX_RESPONSE_BYTES, signal ? AbortSignal.any([signal, timeout]) : timeout);
    return decodeRunEnvRedactResponse(raw);
  }

  /** PRD #1391 Run B M3 (D3): read a page of a run's MISSING message-seq ranges in `[1..through]`
   *  (GET /worker/runs/{id}/message-gaps?claim_generation=G&through=N&limit=&cursor=), index-backed
   *  and keyset-paginated so the read never materialises N rows. The terminal-resolve path calls it
   *  when the fence refused a terminal report `messages_pending`: it fills each missing seq with a
   *  per-seq "unrecoverable gap" tombstone, then re-sends. `cursor` (the previous page's
   *  `next_cursor`) resumes the walk; omit it (or 0) to start from the head. Throws a RequestError on
   *  4xx/5xx (a 404 = run not owned at this exact generation). */
  async getMessageGaps(
    runId: string,
    claimGeneration: number,
    through: number,
    limit?: number,
    cursor?: number,
  ): Promise<MessageGapsResponse> {
    const params = new URLSearchParams({
      claim_generation: String(claimGeneration),
      through: String(through),
    });
    if (limit !== undefined) params.set("limit", String(limit));
    if (cursor !== undefined && cursor > 0) params.set("cursor", String(cursor));
    const res = (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/message-gaps?${params.toString()}`,
    )) as MessageGapsResponse;
    // Total-by-construction: an older/absent body yields an empty page (no gaps, no next cursor),
    // which the resolve path reads as "nothing to fill" rather than throwing.
    return {
      gaps: Array.isArray(res?.gaps) ? res.gaps : [],
      ...(typeof res?.next_cursor === "number" ? { next_cursor: res.next_cursor } : {}),
    };
  }

  // ── Fresh resume destination routes (issue #4628) ─────────────────────────────────────────────────────────
  // Bearer worker auth; every call names the transfer id and is fenced server-side on the claim generation.

  /** GET .../fresh-resume/{frid}/bundle: stream the transfer's unsealed capture to `sink`, which must consume the stream to its
   *  end. A body cut short rejects the stream, so a truncated 200 never reads as complete. Throws RequestError on non-2xx
   *  (409 `fresh_resume_no_bundle` for a checkpoint-ref transfer, `fresh_resume_not_claimed` when fenced out). */
  async freshResumeBundle(
    runId: string, frid: string, claimGeneration: number, sink: (body: Readable) => Promise<void>,
    signal?: AbortSignal, timeoutMs: number = FRESH_RESUME_BUNDLE_TIMEOUT_MS,
  ): Promise<void> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/fresh-resume/${encodeURIComponent(frid)}/bundle?claim_generation=${encodeURIComponent(String(claimGeneration))}`;
    const timeout = AbortSignal.timeout(timeoutMs);
    const res = await fetch(this.baseUrl + path, {
      method: "GET",
      headers: { Authorization: `Bearer ${this.token}`, "X-Client-Version": this.version },
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    });
    if (res.status !== 200) throw await this.toError("GET", path, res);
    if (!res.body) throw new Error("fresh resume bundle returned no body");
    const body = Readable.fromWeb(res.body as import("node:stream/web").ReadableStream<Uint8Array>);
    let bodyError: Error | undefined;
    body.on("error", (err: Error) => { bodyError ??= err; });
    try {
      await sink(body);
      if (bodyError) throw bodyError;
    } finally {
      body.destroy();
    }
  }

  /** POST .../fresh-resume/{frid}/abandon: give the transfer back (the run returns to its held state). Throws RequestError on
   *  non-2xx; a 409 `fresh_resume_not_claimed` means it is no longer this worker's to abandon. */
  async abandonFreshResume(runId: string, frid: string, claimGeneration: number, signal?: AbortSignal): Promise<void> {
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/fresh-resume/${encodeURIComponent(frid)}/abandon`,
      { claim_generation: claimGeneration }, undefined, signal, 4096);
  }

  /** POST .../fresh-resume/{frid}/seeded: the receipt that the destination's first fenced commit landed. Throws RequestError on
   *  non-2xx (409 `fresh_resume_attempt_mismatch` or `fresh_resume_not_claimed`); a body that is not a well formed state reply
   *  throws FreshResumeReplyError, never a guess. */
  async reportFreshResumeSeeded(runId: string, frid: string,
    body: { claim_generation: number; attempt_id: string; live_generation: number }, signal?: AbortSignal): Promise<FreshResumeState> {
    const reply = await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/fresh-resume/${encodeURIComponent(frid)}/seeded`,
      body, undefined, signal, 4096);
    return decodeFreshResumeState(reply);
  }

  /** GET .../fresh-resume/{frid}/state: what became of a transfer, and whether this worker still holds the run's live claim at
   *  `liveGeneration`. A 404 (no such transfer) is `null`. Any other non-2xx throws RequestError. */
  async getFreshResumeState(runId: string, frid: string, liveGeneration: number, signal?: AbortSignal): Promise<FreshResumeState | null> {
    try {
      const reply = await this.getJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/fresh-resume/${encodeURIComponent(frid)}/state?live_generation=${encodeURIComponent(String(liveGeneration))}`,
        undefined, 4096, signal);
      return decodeFreshResumeState(reply);
    } catch (err) {
      if (err instanceof RequestError && err.status === 404) return null;
      throw err;
    }
  }

  /** issue #1319 — the orphan-classification read: authoritative identity of a clone-orphan
   *  OWNER run, for the runner's owner-derived reclaim validation. `{id}` is the CLAIMANT run
   *  this worker holds (authz anchor); `owner` is the orphan owner's run id. A 404 (owner not
   *  in this owner+repo scope) throws RequestError, which the caller treats as fail-closed. */
  async getRunOrphanClassification(claimantRunId: string, ownerRunId: string): Promise<RunOrphanClassificationResponse> {
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${claimantRunId}/orphan-classification?owner=${encodeURIComponent(ownerRunId)}`,
    )) as RunOrphanClassificationResponse;
  }

  // ── Chat agent read surface (PRD #39 M3) ───────────────────────────────────
  // User-scoped by the worker's join token server-side; a foreign run id is 404.
  // Returned text is UNTRUSTED — the uzi-tools MCP server wraps it as evidence.

  /** List the worker user's runs, newest first (GET /worker/chat/runs?limit). */
  async listChatRuns(limit?: number): Promise<WorkerRunListItem[]> {
    const q = typeof limit === "number" ? `?limit=${encodeURIComponent(String(limit))}` : "";
    const res = (await this.getJSON(`${WORKER_API_PREFIX}/chat/runs${q}`)) as { runs?: WorkerRunListItem[] };
    return res.runs ?? [];
  }

  /** One run's detail (GET /worker/chat/runs/:id). Throws RequestError(404) for a
   *  run that is not the worker user's. */
  async getChatRun(runId: string): Promise<WorkerRunDetail> {
    const res = (await this.getJSON(`${WORKER_API_PREFIX}/chat/runs/${encodeURIComponent(runId)}`)) as { run: WorkerRunDetail };
    return res.run;
  }

  /** A bounded page of a run's messages (GET /worker/chat/runs/:id/messages). */
  async getChatRunMessages(runId: string, after?: number, limit?: number): Promise<WorkerRunMessage[]> {
    const params = new URLSearchParams();
    if (typeof after === "number") params.set("after", String(after));
    if (typeof limit === "number") params.set("limit", String(limit));
    const q = params.toString() ? `?${params.toString()}` : "";
    const res = (await this.getJSON(`${WORKER_API_PREFIX}/chat/runs/${encodeURIComponent(runId)}/messages${q}`)) as {
      messages?: WorkerRunMessage[];
    };
    return res.messages ?? [];
  }

  /** A page of the reviewed run's trace for a JUDGE run (GET /worker/runs/:id/trace).
   *  `targetRunId` is the reviewed run; authz is judge-run-scoped server-side (PRD
   *  #46 Decision 3). Messages are UNTRUSTED tool output. */
  async getTrace(targetRunId: string, after?: number, limit?: number): Promise<JudgeTraceResponse> {
    const params = new URLSearchParams();
    if (typeof after === "number") params.set("after", String(after));
    if (typeof limit === "number") params.set("limit", String(limit));
    const q = params.toString() ? `?${params.toString()}` : "";
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(targetRunId)}/trace${q}`,
    )) as JudgeTraceResponse;
  }

  /** Post the judge's verdict + recommendations (POST /worker/runs/:id/review). The
   *  server validates + scrubs; a bad enum is a 400. `targetRunId` is the reviewed run.
   *  `claimGeneration` is the JUDGE run's claim generation and `adviceRunId` the judge run's
   *  id (issue #1423): the server fences the write on both, so a superseded flight's post is
   *  refused with a 409 `{disposition:"stale_claim"}` (see isStaleClaimRefusal) and persists
   *  nothing. */
  async postReview(targetRunId: string, review: ReviewRequest, claimGeneration?: number, adviceRunId?: string): Promise<void> {
    await this.postAdvice(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(targetRunId)}/review`,
      review,
      claimGeneration,
      adviceRunId,
    );
  }

  /** Post a diff-review's structured findings (POST /worker/runs/:id/task-review, PRD
   *  #400 M4b). `targetRunId` is the reviewed task run (claim.review_target_run_id). The
   *  server caps/scrubs the findings and validates `severity`; report-only — nothing is
   *  pushed. Mirrors postReview, including the claim fence (issue #1423): `adviceRunId` is
   *  the REVIEW run's id. */
  async postTaskReview(
    targetRunId: string,
    review: TaskReviewRequest,
    claimGeneration?: number,
    adviceRunId?: string,
  ): Promise<void> {
    await this.postAdvice(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(targetRunId)}/task-review`,
      review,
      claimGeneration,
      adviceRunId,
    );
  }

  /** The shared advice-post path (issue #1423): stamp `claim_generation` through the same
   *  send-gate and strict-decode fallback as postMessages, so `0`/undefined is never sent, a
   *  capability worker stamps optimistically, and a rolled-back api's strict-decode 400 is
   *  retried ONCE with the field stripped. `advice_run_id` rides ONLY with the generation:
   *  when claim_generation is not on the wire (not included, or the stripped retry) neither
   *  is advice_run_id, so an older api that predates both still strict-decodes the retry
   *  (the same degradation reportState applies to its presentation fields). The server's
   *  requirement is keyed on advice_claim_fence_v1 (advertised by this image, see worker.ts),
   *  not credential_switch_v1: a worker advertising it must send BOTH on the wire, and the
   *  server refuses an omission of either with the same missing-generation 409. An older
   *  credential_switch_v1-only image that omits both keeps posting during an upgrade. The
   *  caller's request object is never mutated. */
  private async postAdvice(
    path: string,
    review: ReviewRequest | TaskReviewRequest,
    claimGeneration?: number,
    adviceRunId?: string,
  ): Promise<void> {
    const included = this.includeClaimGeneration(claimGeneration);
    await this.withGenerationFallback(included, (includeField) => {
      const body = { ...review };
      delete body.claim_generation;
      delete body.advice_run_id;
      if (includeField) {
        body.claim_generation = claimGeneration;
        if (adviceRunId) body.advice_run_id = adviceRunId;
      }
      return this.postJSON(path, body);
    });
  }

  /** Store a job run's structured result (POST /worker/runs/{id}/job-result, PRD #1908). The api
   *  requires `claim_generation` in the body, so it is always sent as given (never gated by
   *  includeClaimGeneration, which omits it for a legacy generation of 0). Throws RequestError on
   *  non-2xx: 409 `stale_claim` (see isStaleClaimRefusal) or 409 already-finished, 400, 403, 404,
   *  413. */
  async postJobResult(runId: string, body: JobResultRequest): Promise<void> {
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/job-result`, body);
  }

  /** Download one attached input file of a job (GET /worker/runs/{id}/files/{fileID}, PRD #1909
   *  D8), streaming the body to `sink` without buffering the file. `claimGeneration` is the job
   *  flight's generation (the api fences on it). `sink` must consume the stream to its end (the
   *  writer verifies the bytes itself against the claim manifest); a body cut short by a server
   *  abort rejects the stream, so a truncated 200 never reads as complete. Body errors are
   *  observed from creation: a body torn before the sink reads it still rejects the stream rather
   *  than crashing the process, and a sink that returns while the body is already torn rejects
   *  too. If `sink` throws, the response body is destroyed so the socket is released at once.
   *  `signal` aborts the request or the body in flight; `timeoutMs` bounds the whole download (default JOB_FILE_DOWNLOAD_TIMEOUT_MS).
   *  Throws RequestError on non-2xx. */
  async downloadJobFile(
    runId: string,
    fileId: string,
    claimGeneration: number,
    sink: (body: Readable) => Promise<void>,
    signal?: AbortSignal,
    timeoutMs: number = JOB_FILE_DOWNLOAD_TIMEOUT_MS,
  ): Promise<void> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/files/${encodeURIComponent(fileId)}?claim_generation=${encodeURIComponent(String(claimGeneration))}`;
    const timeout = AbortSignal.timeout(timeoutMs);
    let res: Response;
    try {
      res = await fetch(this.baseUrl + path, {
        method: "GET",
        headers: { Authorization: `Bearer ${this.token}`, "X-Client-Version": this.version },
        signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
      });
    } catch (err) {
      if (timeout.aborted && !signal?.aborted) throw new JobFileTimeoutError(timeoutMs, { cause: err });
      throw err;
    }
    if (res.status !== 200) throw await this.toError("GET", path, res);
    if (!res.body) throw new Error("job file download returned no body");
    const body = Readable.fromWeb(res.body as import("node:stream/web").ReadableStream<Uint8Array>);
    // Observe body errors from creation: a stream torn before the sink starts reading would
    // otherwise emit 'error' with no listener (an uncaught exception that kills the worker).
    let bodyError: Error | undefined;
    body.on("error", (err: Error) => {
      bodyError ??= err;
    });
    try {
      await sink(body);
      // A sink that returned without draining a torn body must not read as a clean download.
      if (bodyError) throw bodyError;
    } catch (err) {
      // The per-file timeout errors the body mid-stream, which a sink reports as a torn stream;
      // name the timeout instead. (Not when the caller's own signal fired: that is its own reason.)
      if (timeout.aborted && !signal?.aborted) throw new JobFileTimeoutError(timeoutMs, { cause: err });
      throw err;
    } finally {
      // Release the socket whether the sink finished or threw (a no-op on a fully read body).
      body.destroy();
    }
  }

  /** Upload one output file of a job (POST /worker/runs/{id}/files, PRD #1909 M4): the raw bytes
   *  are the body and the metadata rides the `X-Uzi-Job-File` header as compact JSON (the
   *  X-Uzi-Recovery-Manifest pattern; non-ASCII is escaped as a JSON unicode sequence so the header stays a valid header
   *  value). `body` is a Buffer (the report and findings, already in memory) or a FACTORY for a
   *  Readable, called once per attempt so a retry re-reads the file instead of reusing a spent
   *  stream: a file is never buffered whole. ONE attempt per call (the caller retries, see
   *  job-outputs.ts); `timeoutMs` bounds the whole request and `signal` aborts it. Resolves with
   *  the api's status (201 stored, 200 the retry of an already stored file) and the file. Throws
   *  RequestError on non-2xx (its body is a bounded read): 409 stale claim or finished run, 413
   *  limit, 415 type, 422 integrity, 503 busy or unavailable, 507 quota. */
  async uploadJobFile(
    runId: string,
    meta: JobFileUploadMeta,
    body: Buffer | (() => Readable | Promise<Readable>),
    signal?: AbortSignal,
    timeoutMs: number = JOB_FILE_UPLOAD_TIMEOUT_MS,
  ): Promise<{ status: number; file: JobFileUploadResponse }> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/files`;
    // JSON.stringify leaves non-ASCII as is, which fetch refuses in a header value: escape every
    // character outside printable ASCII (the JSON unicode escape decodes to the same string).
    const header = JSON.stringify(meta).replace(/[^\x20-\x7e]/g, (c) => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`);
    const init: RequestInit & { duplex?: "half" } = {
      method: "POST",
      headers: {
        Authorization: `Bearer ${this.token}`,
        "X-Client-Version": this.version,
        "Content-Type": "application/octet-stream",
        "X-Uzi-Job-File": header,
      },
      signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(timeoutMs)]) : AbortSignal.timeout(timeoutMs),
    };
    if (typeof body === "function") {
      init.body = Readable.toWeb(await body()) as unknown as ReadableStream;
      init.duplex = "half";
    } else {
      init.body = new Uint8Array(body);
    }
    const res = await fetch(this.baseUrl + path, init);
    if (res.status !== 200 && res.status !== 201) throw await this.toError("POST", path, res);
    const text = await readBoundedText(res, JOB_FILE_UPLOAD_RESPONSE_MAX_BYTES, true, signal);
    return { status: res.status, file: JSON.parse(text) as JobFileUploadResponse };
  }

  /** Create a PENDING issue proposal on a chat run (POST /worker/runs/:id/proposals).
   *  NEVER writes the forge — the browser confirm does. Returns the created proposal. */
  async createProposal(runId: string, body: CreateProposalRequest): Promise<WorkerProposal> {
    const res = (await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/proposals`, body)) as {
      proposal: WorkerProposal;
    };
    return res.proposal;
  }

  /** Record an INCIDENTAL FINDING for a run (POST /worker/runs/:id/findings, PRD #333
   *  M2). The api derives (user_id, repo_id) from the claimed run (never a client id),
   *  sanitises + canonicalises the text, and persists an evidence row + an `open`
   *  coordinate. NEVER writes the forge — filing is human-gated later (D2/D4). Returns
   *  the created finding's id so the emitted `finding` card can act on it. Throws
   *  RequestError on non-2xx (429 = the per-run cap; the tool catches it and soft-acks). */
  async reportFinding(runId: string, body: ReportFindingRequest): Promise<string> {
    const res = (await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/findings`, body)) as {
      id: string;
    };
    return res.id;
  }

  /** Record ONE same-session structural completion attempt (POST /worker/runs/:id/completion/
   *  attempt, PRD #1226 M3). The server union-merges the lead's declaration into
   *  milestones_completed, recomputes the unmet structural criteria over the merged set, and
   *  records a bounded attempt — all server-authoritative, in one call (this collapses the M2
   *  "persist declaration THEN attempt" ordering hazard). Returns the recomputed unmet set (the
   *  executor reworks against THIS, never its own belief) and the new attempt count. Throws
   *  RequestError on non-2xx (409 stale claim, 400 not interlocked) — the caller decides. */
  async recordCompletionAttempt(
    runId: string,
    args: {
      milestonesCompleted: string[];
      nonClosing?: { reason: string };
      head: string | null;
      worktreeFingerprint: string | null;
      claimGeneration?: number;
    },
    signal?: AbortSignal,
  ): Promise<{ unmet: string[]; attemptCount: number }> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/completion/attempt`;
    this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
    // PRD #1247 fix round: stamp the claim-lane generation through the shared send-gate so a
    // completion attempt racing a rollback recovers instead of hard-400ing. A
    // credential_switch_v1 capability worker stamps OPTIMISTICALLY (its runs are fenced
    // server-side, so a register that missed the negotiated `claim_generation_fence` feature
    // under rollout skew must not silently drop the fence); a non-capability (#1391-era) worker
    // keeps the feature gate; `0`/unset omits the field. On the EXACT strict-decode 400 from a
    // rolled-back api the field is stripped and the identical attempt retried ONCE — the
    // recompute+attempt is server-authoritative in ONE call, so the first (rejected) request
    // records nothing and the stripped retry applies exactly once. A capability worker stays
    // optimistic (features NOT cleared, self-recovers once the api rolls forward); a
    // non-capability worker clears them (sticky, as today). A genuine business 400 (e.g. "not
    // interlocked") is NOT a strict-decode 400 and propagates unchanged — no strip, no retry.
    const included = this.includeClaimGeneration(args.claimGeneration);
    // Snapshot negotiation before the generation fallback can clear features. Both sends
    // retain the intent; a server rejecting it must fail rather than silently close.
    const nonClosing = this.serverFeatures.has("completion_non_closing_v1") ? args.nonClosing : undefined;
    const res = (await this.withGenerationFallback(included, (includeField) => {
      this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
      const body: CompletionAttemptRequest = {
        milestones_completed: args.milestonesCompleted,
        head: args.head,
        worktree_fingerprint: args.worktreeFingerprint,
        ...(nonClosing !== undefined ? { non_closing: nonClosing } : {}),
      };
      if (includeField) body.claim_generation = args.claimGeneration;
      return this.postJSON(path, body, this.httpTimeoutMs, signal);
    })) as CompletionAttemptResponse;
    return { unmet: res.unmet ?? [], attemptCount: res.attempt_count ?? 0 };
  }

  /** Ask the server to issue a completion permit for the exact-head verify (POST /worker/
   *  runs/:id/completion/permit, PRD #1226 M4, D5). The server recomputes its OWNED structural
   *  predicates and, on a clean recompute, issues (idempotently) a permit bound to (run,
   *  contract_revision, branch, head). Every rejection is a NON-TERMINAL structured denial —
   *  `granted:false` with a `denyReason` (and `unmet` for missing_milestones) — so the caller
   *  reworks/holds/stops rather than treating it as an error.
   *
   *  A TRANSIENT failure (network error, timeout, 5xx, 408, 429) is an api outage, not an answer:
   *  the identical request is retried with capped exponential backoff until a monotonic deadline
   *  `permitRetryBudgetMs` away (request time counts too: each request's timeout and each sleep is
   *  capped to what remains). Issuance is idempotent server-side (upsert on run, revision, head), so
   *  a request that landed but whose reply was lost re-issues nothing new. Before this, one
   *  `fetch failed` at finalize failed an otherwise-finished run, and the outbox faithfully replayed
   *  that `failed`. `signal` (the flight's cancel) reaches the request itself and is re-checked
   *  after every response, so a cancelled flight never acts on a permit. A permanent error, a
   *  cancel, or an exhausted budget throws as before (RequestError on HTTP). */
  async requestCompletionPermit(
    runId: string,
    args: { contractRevision: number; branch: string; head: string; claimGeneration?: number; scopeCapped?: boolean },
    signal?: AbortSignal,
  ): Promise<CompletionPermitResult> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/completion/permit`;
    // PRD #1247 fix round: stamp the claim-lane generation through the shared send-gate so a
    // permit request racing a rollback recovers instead of hard-400ing. A credential_switch_v1
    // capability worker stamps OPTIMISTICALLY (its runs are fenced server-side, so a register
    // that missed the negotiated `claim_generation_fence` feature under rollout skew must not
    // silently drop the fence); a non-capability (#1391-era) worker keeps the feature gate;
    // `0`/unset omits the field. On the EXACT strict-decode 400 from a rolled-back api the field
    // is stripped and the identical request retried ONCE — permit ISSUANCE is idempotent
    // server-side, and the first (rejected) request issues nothing, so the stripped retry issues
    // exactly once. A capability worker stays optimistic (features NOT cleared, self-recovers
    // once the api rolls forward); a non-capability worker clears them (sticky, as today). A
    // granted:false denial is a 200 body, not an error, so it never reaches the fallback; a
    // genuine transport/HTTP 400 that is NOT a strict-decode 400 propagates unchanged.
    const deadline = this.now() + this.permitRetryBudgetMs;
    // Every actual HTTP request (including withGenerationFallback's stripped retry) is budgeted from
    // the time left at the moment it starts, as a whole number of ms (AbortSignal.timeout rejects a
    // fractional delay); none starts once the deadline has passed.
    const send = (): Promise<unknown> =>
      this.withGenerationFallback(this.includeClaimGeneration(args.claimGeneration), (includeField) => {
        const remainingMs = Math.floor(deadline - this.now());
        if (remainingMs <= 0) return Promise.reject(new Error("completion permit retry budget exhausted"));
        const timeoutMs = Math.min(this.httpTimeoutMs, remainingMs);
        const body: CompletionPermitRequest = {
          contract_revision: args.contractRevision,
          branch: args.branch,
          head: args.head,
        };
        if (includeField) body.claim_generation = args.claimGeneration;
        // Never downgrade a capped permit to ordinary completion, even on a strict-decode retry.
        if (args.scopeCapped === true) body.scope_capped = true;
        return this.postJSON(path, body, timeoutMs, signal);
      });
    let res: CompletionPermitResponse;
    for (let attempt = 0; ; attempt++) {
      signal?.throwIfAborted();
      try {
        res = (await send()) as CompletionPermitResponse;
      } catch (err) {
        if (signal?.aborted || !isTransient(err)) throw err;
        const remaining = deadline - this.now();
        const delay = Math.min(PERMIT_RETRY_MAX_DELAY_MS, PERMIT_RETRY_BASE_MS * 2 ** attempt);
        // Another attempt needs the backoff AND some time to make the request: give up once
        // the backoff alone would reach the deadline.
        if (delay >= remaining) throw err;
        this.log.warn("completion permit request failed, retrying (api unreachable?)", {
          run_id: runId,
          attempt,
          delay_ms: delay,
          remaining_ms: Math.round(remaining),
          error: err instanceof Error ? err.message : String(err),
        });
        await abortableSleep(this.sleep, delay, signal);
        continue;
      }
      // A response that raced the flight's cancel is discarded: a cancelled flight must never go
      // on to open an MR on a permit it asked for before the cancel.
      signal?.throwIfAborted();
      break;
    }
    const result: CompletionPermitResult = { granted: res.granted ?? false };
    if (res.deny_reason !== undefined) result.denyReason = res.deny_reason;
    if (res.unmet !== undefined) result.unmet = res.unmet;
    if (res.permit) {
      result.permit = {
        id: res.permit.id,
        contractRevision: res.permit.contract_revision,
        branch: res.permit.branch,
        head: res.permit.head,
        issuedAt: res.permit.issued_at,
        findingIds: res.permit.finding_ids ?? [],
        ...(res.permit.completion_scope !== undefined
          ? { completionScope: res.permit.completion_scope } : {}),
      };
      const pending = decodeCompletionPending(res.permit.completion_pending);
      if (pending.kind === "ok") result.permit.completionPending = pending.pending;
      else if (pending.kind === "malformed") result.permit.completionPendingMalformed = true;
    }
    return result;
  }

  /** Ask the server to park an interlocked run on the completion HOLD (POST /worker/runs/:id/
   *  completion/hold, PRD #1226 M4, D6). The server returns `{run: RunDTO}` on BOTH 200 (hold
   *  landed, status becomes "paused") AND 409 (hold refused, RETAIN the run) — a 409 is NOT an
   *  error here. CRITICAL: the worker's park order keys off the RETURNED run.status being
   *  literally "paused", so both statuses are read off the body (like reportState) rather than a
   *  409 throwing through postJSON. Returns `{ status }` = the run's status from the response
   *  body (paused on a landed hold, the real status on a refusal); an unmodelled 2xx or an
   *  unreadable body yields "" (ambiguous: the runner retains artifacts and reconciles ownership). A genuine transport
   *  error or a non-200/409 4xx/5xx still throws RequestError. */
  async requestCompletionHold(
    runId: string,
    args: { head: string; claimGeneration?: number },
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<{ status: string }> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/completion/hold`;
    this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
    // PRD #1247 fix round: stamp the claim-lane generation through the shared send-gate so a
    // hold request racing a rollback recovers instead of hard-400ing. A credential_switch_v1
    // capability worker stamps OPTIMISTICALLY (its runs are fenced server-side, so a register
    // that missed the negotiated `claim_generation_fence` feature under rollout skew must not
    // silently drop the fence); a non-capability (#1391-era) worker keeps the feature gate;
    // `0`/unset omits the field. The whole fetchRaw + 200/409 readRunAck read runs INSIDE the
    // closure, so a stripped retry re-runs the identical request and preserves the 200/409
    // semantics (a 409 is a refusal that RETAINS the run, NOT an error — it returns the run's
    // real status). Only a genuine non-200/409 throw reaches the fallback; a rolled-back api
    // answers the completion fence field with a strict-decode 400 (NOT a 409), which the fallback
    // catches and retries stripped ONCE — the first (rejected) request parks nothing, so the
    // retry applies exactly once. A capability worker stays optimistic (features NOT cleared,
    // self-recovers once the api rolls forward); a non-capability worker clears them (sticky, as
    // today). A genuine non-200/409 4xx/5xx that is NOT a strict-decode 400 propagates unchanged.
    const included = this.includeClaimGeneration(args.claimGeneration);
    return this.withGenerationFallback(included, async (includeField) => {
      this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
      const body: { head: string; claim_generation?: number } = { head: args.head };
      if (includeField) body.claim_generation = args.claimGeneration;
      const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal, undefined, undefined, opts?.dispatchGuard);
      if (res.status === 200 || res.status === 409) {
        const fields = await readRunAck(res);
        return { status: fields.status ?? "" };
      }
      if (res.status >= 400) throw await this.toError("POST", path, res);
      // A 2xx we do not model (e.g. 204 from an older server): no status came back, which is
      // ambiguous; enterCompletionHold retains artifacts while reconciling ownership.
      return { status: "" };
    });
  }

  /** issue #3194: ask the server to hold this flight's own claim on the `--require-base`
   *  base-attestation hold (POST /worker/runs/:id/base-attestation-hold): running -> paused with
   *  hold_reason='base_attestation_missing'. The claim generation is mandatory and never stripped:
   *  the hold refuses resume, so it must not land on a claim this flight lost. One attempt, no retry.
   *
   *  Never throws. The outcome is `held` ONLY on a 200 whose body names this exact hold (a repeat
   *  for a generation already held answers the same 200); `stale` on a 409 (the fence refused: the
   *  claim moved on or the run left `running`); `unknown` for everything else: a transport error,
   *  a 5xx, a 404 (an older server without the route, or a run no longer this worker's), a 400 (an
   *  older or stricter server refusing the request) or an unreadable body. The caller keeps the
   *  clone and custody on every outcome; the classification only decides what it may report. */
  async requestBaseAttestationHold(
    runId: string,
    args: { head: string; claimGeneration: number },
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<BaseAttestationHoldOutcome> {
    if (!Number.isSafeInteger(args.claimGeneration) || args.claimGeneration <= 0) {
      return { outcome: "unknown", detail: "no claim generation to fence the hold" };
    }
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/base-attestation-hold`;
    return this.requestPreflightHold(path, { head: args.head, claim_generation: args.claimGeneration }, BASE_ATTESTATION_HOLD_REASON, signal, opts);
  }

  /** Issue #3252: ask the server to hold this flight's claim on the `phase_switch_unavailable` hold
   *  (POST /worker/runs/:id/phase-switch-hold). The claim generation is mandatory. One attempt, never
   *  throws: `held` only on a 200 naming paused + this hold (a repeat answers the same 200); `refused`
   *  on a 409 (its body's status, hold reason and `reason`, e.g. plan_not_approved); everything else,
   *  a 404 included, is `unknown`. */
  async requestPhaseSwitchHold(
    runId: string,
    args: { head?: string; claimGeneration: number; phase: "plan" | "implement" },
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<PhaseSwitchHoldOutcome> {
    if (!Number.isSafeInteger(args.claimGeneration) || args.claimGeneration <= 0) {
      return { outcome: "unknown", detail: "no claim generation to fence the hold" };
    }
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/phase-switch-hold`;
    const body = {
      ...(args.head !== undefined && args.head !== "" ? { head: args.head } : {}),
      claim_generation: args.claimGeneration,
      phase: args.phase,
    };
    try {
      const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal, undefined, undefined, opts?.dispatchGuard);
      if (res.status === 200) {
        const fields = await readRunAck(res);
        if (fields.status === "paused" && fields.holdReason === PHASE_SWITCH_HOLD_REASON) {
          return { outcome: "held", status: fields.status };
        }
        return { outcome: "unknown", detail: `unexpected hold acknowledgement (status ${fields.status ?? "none"})` };
      }
      if (res.status === 409) {
        const fields = await readRunAck(res);
        return {
          outcome: "refused",
          status: fields.status ?? "",
          holdReason: fields.holdReason ?? null,
          ...(fields.reason !== undefined ? { reason: fields.reason } : {}),
        };
      }
      return { outcome: "unknown", detail: `HTTP ${res.status}` };
    } catch (err) {
      return { outcome: "unknown", detail: err instanceof Error ? err.message : String(err) };
    }
  }

  async requestRepoAgentSourceHold(
    runId: string,
    args: { commit: string; claimGeneration: number },
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<BaseAttestationHoldOutcome> {
    if (!Number.isSafeInteger(args.claimGeneration) || args.claimGeneration <= 0) {
      return { outcome: "unknown", detail: "no claim generation to fence the hold" };
    }
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/repo-agent-source-hold`;
    return this.requestPreflightHold(path, { commit: args.commit, claim_generation: args.claimGeneration }, REPO_AGENT_SOURCE_HOLD_REASON, signal, opts);
  }

  private async requestPreflightHold(
    path: string,
    body: Record<string, unknown>,
    reason: string,
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<BaseAttestationHoldOutcome> {
    try {
      const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal, undefined, undefined, opts?.dispatchGuard);
      if (res.status === 200) {
        const fields = await readRunAck(res);
        if (fields.status === "paused" && fields.holdReason === reason) {
          return { outcome: "held", status: fields.status };
        }
        return { outcome: "unknown", detail: `unexpected hold acknowledgement (status ${fields.status ?? "none"})` };
      }
      if (res.status === 409) {
        const fields = await readRunAck(res);
        return { outcome: "stale", status: fields.status ?? "" };
      }
      return { outcome: "unknown", detail: `HTTP ${res.status}` };
    } catch (err) {
      return { outcome: "unknown", detail: err instanceof Error ? err.message : String(err) };
    }
  }

  /** Report a WALL-CLOCK PARK to the server (POST /worker/runs/:id/wall-park, PRD #1497 M2, D4).
   *  The worker dropped its turn at the run's deadline and captured the tree; the server parks the
   *  run (→ paused, hold_reason='budget_exhausted') via the fenced SetRunWallPark whose SOLE
   *  authority is the three-term deadline. Like requestCompletionHold, the server returns
   *  `{run: RunDTO}` on BOTH 200 (park landed, status becomes "paused") AND 409 (park REFUSED — the
   *  owner extended in the request-then-park window, so the run's real status rides the body). A 409
   *  is NOT an error here: `applied` is true only for HTTP 200, and a 409's status is advisory. A 404
   *  (ErrRunNotOwned — the claim was reclaimed) DOES throw, and a genuine transport/5xx throws —
   *  either surfaces as an UNDELIVERABLE park (enterWallPark keeps the work and ends non-terminal,
   *  D17). Returns the body status and budget with `applied`; an unmodelled 2xx or an unreadable
   *  body yields an empty status and cannot confirm a park. `opts.dispatchGuard` (issue #5162) runs
   *  right before each transport call (the strict-decode resend included); a throw dispatches nothing
   *  and propagates unchanged, like any other thrown failure. */
  async reportWallPark(
    runId: string,
    args: { head: string; published: boolean; claimGeneration?: number; checkpointContainsLatest?: boolean },
    signal?: AbortSignal,
    opts?: { dispatchGuard?: () => void },
  ): Promise<{ applied: boolean; status: string; budgetTotalSeconds?: number; budgetUsedSeconds?: number; completionAttempts?: number }> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/wall-park`;
    this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
    // Stamp the claim-lane generation through the shared send-gate + skew-safe fallback, exactly as
    // requestCompletionHold does: a wall_park_v1 worker also advertises credential_switch_v1, so it
    // stamps OPTIMISTICALLY, and a rolled-back api answering the field with a strict-decode 400 is
    // retried stripped ONCE (the first, rejected, request parks nothing).
    const included = this.includeClaimGeneration(args.claimGeneration);
    return this.withGenerationFallback(included, async (includeField) => {
      this.sealCodexAdmission(path, { claim_generation: args.claimGeneration });
      const body: WallParkRequest = { head: args.head, published: args.published };
      if (includeField) body.claim_generation = args.claimGeneration;
      // PRD #1809 D8: the caller passes it only when the api advertised run_checkpoint_durability.
      if (args.checkpointContainsLatest !== undefined) body.checkpoint_contains_latest = args.checkpointContainsLatest;
      const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal, undefined, undefined, opts?.dispatchGuard);
      if (res.status === 200 || res.status === 409) {
        const fields = await readRunAck(res);
        // Issue #1600: a refused park's 409 carries the run's fresh budget; pass it through so the
        // executor re-arms from the server's remaining time instead of its exhausted local wall.
        const out: { applied: boolean; status: string; budgetTotalSeconds?: number; budgetUsedSeconds?: number; completionAttempts?: number } = {
          applied: res.status === 200,
          status: fields.status ?? "",
        };
        if (fields.budgetTotalSeconds !== undefined) out.budgetTotalSeconds = fields.budgetTotalSeconds;
        if (fields.budgetUsedSeconds !== undefined) out.budgetUsedSeconds = fields.budgetUsedSeconds;
        if (fields.completionAttempts !== undefined) out.completionAttempts = fields.completionAttempts;
        return out;
      }
      if (res.status >= 400) throw await this.toError("POST", path, res);
      // A 2xx we do not model: no status came back, so it cannot confirm a park.
      return { applied: false, status: "" };
    });
  }

  /** One fenced request; the caller owns episode retries. All response bodies are bounded before
   * decoding, including errors. Unknown delivery never becomes a generic run failure.
   * `opts.dispatchGuard` (issue #5162) runs right before the transport call; a throw dispatches nothing
   * and reads as `{ outcome: "unknown" }`, like every other failure to deliver. */
  async reportIterationPark(runId: string, request: IterationParkRequest, signal?: AbortSignal, opts?: { dispatchGuard?: () => void }): Promise<IterationParkResult> {
    const body = { ...request };
    const positiveGeneration = (value: unknown): value is number =>
      typeof value === "number" && Number.isSafeInteger(value) && value > 0;
    const positiveInt = (value: unknown): value is number =>
      positiveGeneration(value) && value <= 2147483647;
    if (!isRecord(body) || !positiveGeneration(body.claim_generation) || !positiveInt(body.iteration_count)
      || !positiveInt(body.max_iterations) || body.iteration_count < body.max_iterations
      || body.iteration_count - body.max_iterations > 1 || typeof body.head !== "string"
      || Buffer.from(body.head, "utf8").toString("utf8") !== body.head || Buffer.byteLength(body.head, "utf8") > 128
      || typeof body.published !== "boolean"
      || (body.checkpoint_contains_latest !== undefined && typeof body.checkpoint_contains_latest !== "boolean"))
      throw new Error("invalid iteration park evidence");
    const serialized = JSON.stringify(body);
    const keys = ["claim_generation", "iteration_count", "max_iterations", "head", "published", "checkpoint_contains_latest"];
    if (Buffer.byteLength(serialized, "utf8") > 16 * 1024
      || Object.keys(body).some(key => !keys.includes(key)))
      throw new Error("invalid iteration park evidence");
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/iteration-park`;
    const deadline = AbortSignal.any([...(signal ? [signal] : []), AbortSignal.timeout(this.httpTimeoutMs)]);
    try {
      const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, deadline, undefined, undefined, opts?.dispatchGuard);
      const raw = await readBoundedBytes(res, 16 * 1024, true, deadline);
      const ack: unknown = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(raw));
      if (!isRecord(ack)) return { outcome: "unknown" };
      if (res.status === 200 && ack.applied === true && ack.status === "paused"
        && ack.hold_reason === "iteration_budget_exhausted" && ack.claim_generation === body.claim_generation)
        return { outcome: "parked" };
      const reasons: readonly IterationParkRefusalReason[] = ["prior_attempt", "ineligible_lane", "not_running",
        "allowance_mismatch", "stale_claim", "released_claim", "pending_control"];
      const statuses = ["queued", "claimed", "running", "awaiting_approval", "awaiting_input", "awaiting_followup",
        "pool_wait", "limit_wait", "recovery_wait", "paused", "completed", "failed", "cancelled"];
      if (res.status === 409 && ack.applied === false && typeof ack.reason === "string"
        && reasons.includes(ack.reason as IterationParkRefusalReason) && typeof ack.status === "string"
        && statuses.includes(ack.status) && positiveGeneration(ack.claim_generation) && typeof ack.hold_reason === "string")
        return { outcome: "refused", reason: ack.reason as IterationParkRefusalReason,
          status: ack.status, claimGeneration: ack.claim_generation };
      return { outcome: "unknown" };
    } catch {
      return { outcome: "unknown" };
    }
  }

  /** Request an ordinary pause. A running ACK records intent; only a paused status confirms a park.
   * One HTTP attempt, bounded by httpTimeoutMs, with no generation or owner fallback.
   * `opts.dispatchGuard` (issue #5162) runs right before the transport call; a throw dispatches nothing and
   * surfaces as the status-0 "worker pause transport failed" error, as any non-HTTP failure does. */
  async requestWorkerPause(runId: string, claimGeneration: number, signal?: AbortSignal, opts?: { dispatchGuard?: () => void }): Promise<StateAck> {
    if (!Number.isSafeInteger(claimGeneration) || claimGeneration <= 0)
      throw new Error("worker pause requires positive claim_generation");
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/pause`;
    const admissionOwned = this.codexAdmission.get(runId);
    const admissionRecord = admissionOwned?.generation === claimGeneration ? admissionOwned : undefined;
    try {
      const res = await this.fetchRaw("POST", path, { claim_generation: claimGeneration }, this.httpTimeoutMs, signal, undefined, undefined, opts?.dispatchGuard);
      if (res.status !== 200 && res.status !== 409) throw await this.toError("POST", path, res);
      const fields = await readRunAck(res, CROSS_CHECK_RESPONSE_MAX_BYTES);
      if (fields.status === undefined || fields.applied === undefined)
        throw new RequestError("POST", path, res.status, "invalid worker pause acknowledgement");
      const ack: StateAck = { status: fields.status, applied: fields.applied };
      if (fields.staleClaim === true || !["claimed", "running", "awaiting_approval"].includes(fields.status))
        this.retireCodexAdmission(runId, admissionRecord);
      if (fields.holdReason !== undefined) ack.holdReason = fields.holdReason;
      if (fields.reason !== undefined) ack.reason = fields.reason;
      if (fields.staleClaim !== undefined) ack.staleClaim = fields.staleClaim;
      if (fields.credentialSwitch !== undefined) ack.credentialSwitch = fields.credentialSwitch;
      if (fields.credentialSwitchReleased !== undefined) ack.credentialSwitchReleased = fields.credentialSwitchReleased;
      return ack;
    } catch (err) {
      if (err instanceof RequestError) throw err;
      throw new RequestError("POST", path, 0, "worker pause transport failed");
    }
  }

  // ── Inline run summaries (PRD #362 M3c) ────────────────────────────────────
  // Two thin POSTs mirroring reportFinding/saveMemory: the api derives (user, repo)
  // from the CLAIMED run and re-validates + sanitises everything (it, not the worker,
  // is the security boundary). Both throw RequestError on >=400 (the executor hook
  // wraps them in try/catch — a 409 stale-plan and a 400 bad-deltas are expected-
  // benign, and a summary is ADVISORY so it must NEVER fail the run).

  /** Persist the run's INTENT summary (POST /worker/runs/:id/summary/intent). The
   *  server is idempotent-on-set: a second post for a run that already has one is a
   *  no-op success (Decision 3). Throws RequestError on non-2xx. */
  async postIntentSummary(runId: string, summary: string): Promise<void> {
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/summary/intent`, { summary });
  }

  /** Persist the run's PLAN summary + deltas (POST /worker/runs/:id/summary/plan).
   *  `plan_md` is the stale-write guard value (Decision 3): the server writes ONLY if
   *  it still matches runs.plan_md, else 409 (a superseded plan, not a run failure).
   *  Invalid deltas are a 400. Throws RequestError on non-2xx. */
  async postPlanSummary(
    runId: string,
    body: { summary: string; deltas: { kind: "added" | "changed" | "dropped"; text: string }[]; plan_md: string },
  ): Promise<void> {
    await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/summary/plan`, body);
  }

  // ── Plain-English PR descriptions (PRD #1798 D9) ───────────────────────────────────────────
  // Four worker->api calls, none of which touches the forge: three writes (stage, bind, ack) and
  // one read (lookup). Every request carries the claim's claim_generation (the api fences each on
  // the live generation: 409 stale_claim otherwise). Errors are typed: PrDescriptionInvalid (400),
  // PrDescriptionNotFound (404), PrDescriptionConflict (409 with a known reason),
  // PrDescriptionRateLimited (429; only stage has its own limiter, but any route's 429 maps
  // there); anything else is the plain RequestError. A 2xx response that does not match the api's
  // shape throws PrDescriptionMalformedResponse (non-transient) rather than being cast.
  //
  // ONE attempt each; the client retries nothing. Only stage is non-idempotent: it creates a row
  // per call, so a blind retry after a lost response could stage twice and burn the per-run
  // version cap, and it must never be retried. The other three are safe to replay: bind is
  // idempotent for the same (version, mr_iid, rendered_region_sha256) while the version is
  // pending, lookup is a read, and a replayed ack whose response was lost returns 200 with the
  // current state (workersvc.AckPrDescription checks prDescAckAlreadyApplied /
  // prDescOwnRecoveryAlreadyApplied before the lock compare-and-swap) only when the PR's
  // lock_version advanced EXACTLY ONCE past the replay's expected_lock_version (anything else is
  // 409 version_conflict); that replay response's recovered_version_id is always null, so it
  // does not say whether the original ack recovered a version.
  // Their retry policy belongs to the lifecycle (M6), which knows the forge state around them.

  /** Stage a pending version (POST /worker/runs/:id/pr-description/stage). `req.fields` are RAW;
   *  the returned version's `fields` are the api-sanitized text, the only text the renderer may
   *  publish (D7). */
  async stagePrDescription(
    runId: string,
    req: PrDescriptionStageRequest,
    signal?: AbortSignal,
  ): Promise<PrDescriptionStageResponse> {
    return this.postPrDescription(runId, "stage", req, decodeStage, signal);
  }

  /** Bind the run's pending version to its PR with the rendered region's sha256
   *  (POST /worker/runs/:id/pr-description/bind). Returns the bound version plus the PR state. */
  async bindPrDescription(
    runId: string,
    req: PrDescriptionBindRequest,
    signal?: AbortSignal,
  ): Promise<PrDescriptionBindResponse> {
    return this.postPrDescription(runId, "bind", req, decodeBind, signal);
  }

  /** Classify a region hash read from the forge against the PR's versions
   *  (POST /worker/runs/:id/pr-description/lookup). */
  async lookupPrDescription(
    runId: string,
    req: PrDescriptionLookupRequest,
    signal?: AbortSignal,
  ): Promise<PrDescriptionLookupResponse> {
    return this.postPrDescription(runId, "lookup", req, decodeLookup, signal);
  }

  /** Acknowledge the forge write for a bound version, compare-and-swapped on
   *  `expected_lock_version` (POST /worker/runs/:id/pr-description/ack). Any outcome but
   *  `published` abandons the version, except when `observed_region_sha256` equals the acked
   *  version's own rendered hash: the forge shows its region, so the api publishes it instead
   *  and names it in `recovered_version_id`. It still abandons it when the published version
   *  already rendered the same region, when a newer publication supersedes it, or when lost-ack
   *  recovery published another pending version on this ack (see PR_DESC_ACK_OUTCOMES). */
  async ackPrDescription(
    runId: string,
    req: PrDescriptionAckRequest,
    signal?: AbortSignal,
  ): Promise<PrDescriptionAckResponse> {
    return this.postPrDescription(runId, "ack", req, decodeAck, signal);
  }

  private async postPrDescription<T>(
    runId: string,
    op: "stage" | "bind" | "lookup" | "ack",
    body: unknown,
    decode: (v: unknown) => T | undefined,
    signal?: AbortSignal,
  ): Promise<T> {
    const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/pr-description/${op}`;
    const res = await this.fetchRaw("POST", path, body, this.httpTimeoutMs, signal);
    if (res.status >= 400) {
      throw prDescriptionError(await this.toError("POST", path, res), res.headers.get("Retry-After"));
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(await readResponseText(res));
    } catch {
      parsed = undefined;
    }
    const out = decode(parsed);
    if (out === undefined) throw new PrDescriptionMalformedResponse(path, op);
    return out;
  }

  // ── Cross-run agent memory (PRD #90) ───────────────────────────────────────
  // Per-(user, repo), server-derived from the run claim. The worker NEVER sends
  // user/repo ids (its join token is not user-scoped). save_memory is the WRITE
  // seam the lead's in-process MCP tool calls; getMemory is the READ seam the
  // runner composes into the lead's plan prompt as inert, nonce-fenced context.

  /** Persist a cross-run learning for this run's (user, repo) (POST /worker/runs/:id/
   *  memory). Returns the stored entry. Errors are meaningful: 409 (repo-less run),
   *  400 (empty/oversize), 429 (per-run write cap) — the caller surfaces each as a
   *  non-fatal tool message. */
  async saveMemory(runId: string, body: SaveMemoryRequest): Promise<MemoryEntry> {
    return (await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/memory`, body)) as MemoryEntry;
  }

  /** Fetch this run's (user, repo) memory, newest first (GET /worker/runs/:id/
   *  memory). Returned entries are UNTRUSTED — the runner wraps them in a nonce
   *  fence before they reach the lead. */
  async getMemory(runId: string): Promise<MemoryEntry[]> {
    const res = (await this.getJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/memory`)) as MemoryListResponse;
    return res.memories ?? [];
  }

  // ── Decisions memo (issue #2083) ───────────────────────────────────────────
  // A private, claim-fenced note from an earlier run on the same PR. The server fences both
  // calls on the run's claim generation; 404/409 mean "not yours / claim moved on" and the
  // runner treats every failure as non-fatal.

  /** GET /worker/runs/:id/decisions-memo?claim_generation=N. The result is UNTRUSTED. A short
   *  timeout bounds how long a slow read can delay claim start. */
  async getDecisionsMemo(
    runId: string,
    claimGeneration: number,
    timeoutMs = 10_000,
  ): Promise<DecisionsMemoResponse> {
    const path =
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/decisions-memo` +
      `?claim_generation=${encodeURIComponent(String(claimGeneration))}`;
    return ((await this.getJSON(path, timeoutMs)) ?? {}) as DecisionsMemoResponse;
  }

  /** POST /worker/runs/:id/decisions-memo (204, no body). A short timeout bounds how long a
   *  best-effort save can delay completion. */
  async saveDecisionsMemo(
    runId: string,
    claimGeneration: number,
    body: string,
    timeoutMs = 10_000,
  ): Promise<void> {
    await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/decisions-memo`,
      { claim_generation: claimGeneration, body },
      timeoutMs,
    );
  }

  // ── Lead config report (PRD #3244) ─────────────────────────────────────────
  /** POST /worker/runs/:id/lead-config (204, no body). Never throws: the caller is a
   *  fire-and-forget reporter that must branch on the outcome, so a refusal is data
   *  (`http` with the server's `reason` code when its body carried one) and a network failure
   *  or timeout is `transport`. */
  async recordLeadConfig(
    runId: string,
    body: LeadConfigReportBody,
    timeoutMs = 5_000,
    signal?: AbortSignal,
  ): Promise<LeadConfigPostOutcome> {
    try {
      const path = `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/lead-config`;
      const guard = currentEvalOutputGuard(runId);
      if (guard) {
        guard.requireGeneration(body.claim_generation);
        const res = await this.fetchRaw("POST", path, body, timeoutMs, signal);
        if (res.status !== 204) throw await this.toError("POST", path, res);
        if (ownedResponses.has(res)) await discardResponse(res);
      } else {
        await this.postJSON(path, body, timeoutMs);
      }
      return { kind: "ok" };
    } catch (err) {
      if (err instanceof RequestError) {
        let code: string | undefined;
        try {
          // The server's typed code is the body's `reason` (httpx.ErrorReason); `error` is prose.
          const parsed = JSON.parse(err.body) as { reason?: unknown };
          if (typeof parsed.reason === "string") code = parsed.reason;
        } catch {
          // a non-JSON body (proxy page): the status alone classifies it
        }
        return { kind: "http", status: err.status, ...(code !== undefined ? { error: code } : {}) };
      }
      return { kind: "transport", error: err };
    }
  }

  // ── Codex catalog default report (issue #3251) ─────────────────────────────
  /** POST /worker/runs/:id/codex-catalog-default (204, no body). One attempt, never throws: a
   *  refusal (404 from an older API, 409 stale claim/context, 400) is `http`, a network failure or
   *  timeout is `transport`. */
  async recordCodexCatalogDefault(
    runId: string,
    body: CodexCatalogDefaultBody,
    timeoutMs = 5_000,
  ): Promise<LeadConfigPostOutcome> {
    try {
      await this.postJSON(`${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/codex-catalog-default`, body, timeoutMs);
      return { kind: "ok" };
    } catch (err) {
      if (err instanceof RequestError) return { kind: "http", status: err.status };
      return { kind: "transport", error: err };
    }
  }

  // ── Forge read surface (PRD #158) ──────────────────────────────────────────
  // Six worker-mediated, run-scoped forge READ endpoints the run-lane forge MCP
  // server calls. The agent holds NO credential — the API reads the forge on the
  // run's behalf, authed by the join token and scoped by {runId} in the path. All
  // GET, no body. Returned DTOs are UNTRUSTED — the forge server nonce-fences them.
  // A run with no repository is 409; an unknown run/item is 404 (mapped to
  // non-fatal tool text by forge-tools.ts).

  /** One issue's detail (GET /worker/runs/:id/forge/issues/:iid). */
  async getForgeIssue(runId: string, iid: number): Promise<IssueDTO> {
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/issues/${encodeURIComponent(String(iid))}`,
    )) as IssueDTO;
  }

  /** A bounded list of issues (GET /worker/runs/:id/forge/issues?state=&labels=&updated_after=).
   *  All filters optional: `labels` is comma-joined; `updatedAfter` is RFC3339. */
  async listForgeIssues(
    runId: string,
    opts: { state?: "opened" | "closed"; labels?: string[]; updatedAfter?: string },
  ): Promise<IssueListDTO> {
    const params = new URLSearchParams();
    if (opts.state) params.set("state", opts.state);
    if (opts.labels && opts.labels.length > 0) params.set("labels", opts.labels.join(","));
    if (opts.updatedAfter) params.set("updated_after", opts.updatedAfter);
    const q = params.toString() ? `?${params.toString()}` : "";
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/issues${q}`,
    )) as IssueListDTO;
  }

  /** An issue's label add/remove events (GET /worker/runs/:id/forge/issues/:iid/label-events). */
  async listForgeIssueLabelEvents(runId: string, iid: number): Promise<LabelEventListDTO> {
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/issues/${encodeURIComponent(String(iid))}/label-events`,
    )) as LabelEventListDTO;
  }

  /** One merge request's state (GET /worker/runs/:id/forge/merge-requests/:iid). */
  async getForgeMergeRequest(runId: string, iid: number): Promise<MergeRequestDTO> {
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/merge-requests/${encodeURIComponent(String(iid))}`,
    )) as MergeRequestDTO;
  }

  /** A pipeline's jobs (GET /worker/runs/:id/forge/pipelines/:pipelineId/jobs). */
  async getForgePipelineJobs(runId: string, pipelineId: number): Promise<JobListDTO> {
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/pipelines/${encodeURIComponent(String(pipelineId))}/jobs`,
    )) as JobListDTO;
  }

  /** The latest pipeline for exactly one selector (GET /worker/runs/:id/forge/
   *  latest-pipeline?ref=... OR ?mr_iid=...). `pipeline` is null when none matches. */
  async getForgeLatestPipeline(runId: string, sel: { ref?: string; mrIid?: number }): Promise<LatestPipelineDTO> {
    const params = new URLSearchParams();
    if (sel.ref !== undefined) params.set("ref", sel.ref);
    else if (sel.mrIid !== undefined) params.set("mr_iid", String(sel.mrIid));
    const q = params.toString() ? `?${params.toString()}` : "";
    return (await this.getJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/latest-pipeline${q}`,
    )) as LatestPipelineDTO;
  }

  // Forge WRITE surface (PRD #700 M4): the only worker-mediated forge WRITES besides
  // git push + MR create + label — an MR-thread reply and resolve, for the mr_rework
  // run's write-back. Both derive (repo, connection, project id, mr_iid) from the OWNED
  // run inside the API, and the API enforces the Decision-11 scope check server-side
  // (the reply/resolve id MUST belong to a thread in THIS run's review snapshot for
  // THIS run's mr_iid). A rejected id is a 4xx (mapped to non-fatal tool text by
  // forge-tools.ts). Neither touches `main`.

  /** Reply in the MR review thread keyed on replyId, scoped to this run
   *  (POST /worker/runs/:id/forge/mr-threads/reply). */
  async replyMRThread(runId: string, replyId: string, body: string): Promise<ReplyMRThreadDTO> {
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/mr-threads/reply`,
      { reply_id: replyId, body },
    )) as ReplyMRThreadDTO;
  }

  /** Resolve the MR review thread keyed on resolveId, scoped to this run
   *  (POST /worker/runs/:id/forge/mr-threads/resolve). `resolved:false` is the
   *  tolerated Forgejo no-op (the forge cannot resolve; the reply still stands). */
  async resolveMRThread(runId: string, resolveId: string): Promise<ResolveMRThreadDTO> {
    return (await this.postJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/forge/mr-threads/resolve`,
      { resolve_id: resolveId },
    )) as ResolveMRThreadDTO;
  }

  // ── Codex credential bridge (PRD #1171 M1, activated by PRD #1429) ─────────
  // Bearer-only, run-scoped worker→API routes over the API's coordinated-refresh service.
  // The run id is the URL path — NEVER the body. Consumed by the Codex executor
  // composition; an api_key run only ever calls releaseCodex.
  // Both responses are Cache-Control: no-store and secret-bearing (an access token), so the
  // caller must treat the result like a claim secret — never log or persist it beyond use.

  /** Re-fetch the run's currently-committed Codex auth (POST /worker/runs/:id/codex/release).
   *  `expected` is the immutable claim binding: a cross-mode/account response, stale
   *  generation, non-null plan, or API-key subscription field fails closed. `signal` is
   *  combined with the fixed Codex HTTP deadline. */
  async releaseCodex(
    runId: string,
    req: CodexReleaseRequest,
    expected: CodexReleaseExpectation,
    signal?: AbortSignal,
  ): Promise<CodexReleaseResponse> {
    const raw = await this.postCodexJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/codex/release`,
      req,
      signal,
      "release",
    );
    return validateCodexReleaseResponse(raw, expected);
  }

  /** The grade claim pins the auth mode and carries only release authority. The API
   * verifies the bound account and generation before releasing its current credentials. */
  async releaseEvalGradeCodex(runId: string, capability: string, authMode: "api_key" | "subscription",
    signal: AbortSignal): Promise<CodexReleaseResponse> {
    if (!capability) throw new CodexRequestFailure("local");
    const raw = await this.postCodexJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/codex/release`,
      { capability }, signal, "grade-release",
    );
    return validateCodexReleaseResponse(raw, authMode === "subscription" ? { authMode: "subscription" } : { authMode: "api_key" });
  }

  /** Run the coordinated subscription refresh and release the freshly-committed auth
   *  token (POST /worker/runs/:id/codex/refresh). `req.operation_id` MUST be generated ONCE
   *  per logical refresh and RETAINED by the caller across retries: on an HTTP timeout or a
   *  lost reply, re-call with the SAME operation_id so the server replays its prior result
   *  rather than starting a second provider exchange (the worker never begins a second
   *  exchange blindly). Subscription runs only. The response must match the immutable
   *  account, advance the observed generation, carry a null plan and use a closed outcome;
   *  caller cancellation is combined with the fixed Codex HTTP deadline. */
  async refreshCodex(
    runId: string,
    req: CodexRefreshRequest,
    expected: CodexRefreshExpectation,
    signal?: AbortSignal,
  ): Promise<CodexRefreshResponse> {
    if (
      typeof req.capability !== "string" || req.capability.length === 0 ||
      typeof req.operation_id !== "string" || req.operation_id.length === 0 ||
      !validGeneration(req.observed_generation) ||
      req.observed_generation === Number.MAX_SAFE_INTEGER ||
      typeof expected.chatgptAccountId !== "string" || expected.chatgptAccountId.length === 0
    ) {
      throw new CodexRequestFailure("local");
    }
    const raw = await this.postCodexJSON(
      `${WORKER_API_PREFIX}/runs/${encodeURIComponent(runId)}/codex/refresh`,
      req,
      signal,
    );
    return validateCodexRefreshResponse(raw, expected, req.observed_generation);
  }

  /** A 4xx body mentioning "terminal": the server already finalized the run, so the
   *  report does not throw.
   *
   *  This used to say "a 409, or a 4xx body mentioning terminal … an idempotent
   *  success for any state report", and both halves are now false. reportState
   *  handles 409 inline (it needs the body, and a 409 never reaches here any more),
   *  and "success" is no longer the whole story: since PRD #35 a declined report is
   *  reported to the caller as `applied: false` rather than being flattened into the
   *  success path, because a caller that skips filesystem cleanup on the strength of
   *  a park must be able to tell that the park did not happen. */
  private isAlreadyTerminal(err: unknown): boolean {
    if (!(err instanceof RequestError)) return false;
    return err.status < 500 && /terminal/i.test(err.body);
  }

  private async postJSON(
    path: string,
    body: unknown,
    timeoutMs = this.httpTimeoutMs,
    callerSignal?: AbortSignal,
    maxResponseBytes?: number,
    fenceResponseAbort = false,
    semanticContext?: { generation: number; round: number },
    custody?: CustodyDescriptor,
    dispatchGuard?: () => void,
  ): Promise<unknown> {
    const res = await this.fetchRaw("POST", path, body, timeoutMs, callerSignal, undefined, custody, dispatchGuard);
    if (res.status >= 400) throw await this.toError("POST", path, res);
    MaintenanceBudget.current()?.check();
    if (res.status === 204) {
      if (ownedResponses.has(res)) await discardResponse(res);
      return undefined;
    }
    const text = maxResponseBytes === undefined ? await readResponseText(res) :
      await readCrossCheckText(res, maxResponseBytes, fenceResponseAbort ? callerSignal : undefined, semanticContext);
    MaintenanceBudget.current()?.check();
    return text ? JSON.parse(text) : undefined;
  }

  private async postCodexJSON(path: string, body: unknown, signal?: AbortSignal, errorPolicy?: "release" | "grade-release"): Promise<unknown> {
    let serialized: string | undefined;
    try { serialized = JSON.stringify(body); } catch { throw new CodexRequestFailure("local"); }
    const timeout = AbortSignal.timeout(this.codexHTTPTimeoutMs);
    const combined = signal ? AbortSignal.any([signal, timeout]) : timeout;
    const failure = (): CodexRequestFailure => new CodexRequestFailure(
      signal?.aborted ? "parent_abort" : timeout.aborted ? "http_timeout" : "transport",
    );
    let res: Response;
    try {
      const send = errorPolicy === "grade-release" ? this.transport ?? fetch : fetch;
      res = await send(this.baseUrl + path, {
        method: "POST",
        headers: { Authorization: `Bearer ${this.token}`, "X-Client-Version": this.version, "Content-Type": "application/json" },
        body: serialized,
        signal: combined,
        ...(errorPolicy === "grade-release" ? { redirect: "error" } : {}),
      });
    } catch {
      throw failure();
    }
    if (errorPolicy === "grade-release" && res.status !== 200) {
      void res.body?.cancel().catch(() => undefined);
      throw new RequestError("POST", path, res.status, "");
    }
    if (res.status >= 400) {
      let text: string;
      try {
        text = (await readBoundedText(res, ERROR_BODY_MAX_BYTES)).trim();
      } catch {
        // Release refusals remain definite when their body is lost; refresh keeps its ambiguity contract.
        if ((errorPolicy !== undefined && !isTransientStatus(res.status)) || [400, 401, 403, 404].includes(res.status)) throw new RequestError("POST", path, res.status, "");
        throw failure();
      }
      throw new RequestError("POST", path, res.status, text);
    }
    let text: string;
    try {
      text = errorPolicy === "grade-release"
        ? await readBoundedText(res, CODEX_SUCCESS_BODY_MAX_BYTES, true, combined)
        : await readCodexSuccessText(res);
    } catch (err) {
      if (err instanceof ResponseBodyOverflowError) throw codexResponseError();
      if (err instanceof CodexRequestFailure && err.kind === "response") throw err;
      throw failure();
    }
    if (!text) throw new CodexRequestFailure("transport");
    try {
      return JSON.parse(text) as unknown;
    } catch {
      throw codexResponseError();
    }
  }

  /** No retries or feature cache: check the shared negotiated set at each transport. */
  async reportTerminalRejections(request: TerminalRejectionsRequest, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<TerminalRejectionsResponse | undefined> {
    if (!this.hasFeature("terminal_rejection_report")) return undefined;
    if (!request || !Array.isArray(request.rejections) || request.rejections.length > 256 ||
        request.rejections.some(r => !terminalUUID(r.run_id) || !terminalGeneration(r.claim_generation) || r.reason !== "mac_failure")) throw terminalResponseError();
    const body = { rejections: request.rejections.map(r => ({ run_id: r.run_id.toLowerCase(), claim_generation: r.claim_generation, reason: r.reason })) };
    if (Buffer.byteLength(JSON.stringify(body)) > TERMINAL_REJECTION_RESPONSE_MAX_BYTES) throw terminalResponseError();
    const response = await this.terminalRejectionJSON("POST", `${WORKER_API_PREFIX}/terminal-rejections`, body, signal, timeoutMs);
    if (response === undefined) return undefined;
    const obj = terminalObject(response);
    if (!Array.isArray(obj.dispositions) || obj.dispositions.length !== body.rejections.length || obj.dispositions.length > 256) throw terminalResponseError();
    // Compare the whole ordered batch; duplicates, if requested, retain their exact slots.
    for (const [i, value] of obj.dispositions.entries()) {
      const d = terminalObject(value);
      const requested = body.rejections[i]!;
      if (d.run_id !== requested.run_id || d.claim_generation !== requested.claim_generation || d.reason !== "mac_failure" ||
          (d.disposition !== "recorded" && d.disposition !== "skipped")) throw terminalResponseError();
    }
    return response as TerminalRejectionsResponse;
  }

  /** Fresh observation permits report retirement only, never recovery source deletion. */
  async hasRecoveryRetirementAuthority(runId: string, generation: number, state: "absent" | "pending"): Promise<boolean> {
    if (!terminalUUID(runId) || !terminalGeneration(generation) || generation <= 0) return false;
    if (state === "pending" && (!this.registeredWorkerId || !this.hasFeature("terminal_rejection_report"))) return false;
    const ownership = await this.getRunOwnership(runId);
    if (!ownership || typeof ownership !== "object" ||
        !["completed", "failed", "cancelled"].includes(ownership.status) ||
        !terminalGeneration(ownership.claim_generation) || ownership.claim_generation <= 0) return false;
    if (ownership.inventory_guarded !== undefined && typeof ownership.inventory_guarded !== "boolean") return false;
    if (state === "absent" && typeof ownership.inventory_guarded !== "boolean") return false;
    // Absence is not legacy evidence. An exact explicit server classification is, unless
    // this process has already observed a guarded claim (including one since settled).
    if (state === "absent" && ownership.claim_generation === generation && ownership.inventory_guarded === false &&
        !this.inventoryGuardedClaims.has(`${runId}:${generation}`)) return true;
    if (!["completed", "failed", "cancelled"].includes(ownership.status) || ownership.claim_generation! < generation) return false;
    const workerId = this.registeredWorkerId;
    if (!workerId) return false;
    const custody = await this.getTerminalRejectionCustody(runId, generation, workerId);
    if (workerId !== this.registeredWorkerId || !this.hasFeature("terminal_rejection_report") ||
        !custody || custody.outcome !== "settled" || !custody.complete || !custody.exact_complete ||
        !custody.sibling_complete || custody.exact_count < 1 || custody.sibling_count !== 0 ||
        custody.exact_holds.length !== custody.exact_count || custody.sibling_holds.length !== 0 ||
        !custody.exact_holds.every(h => state === "pending" ? h.state === "discarded" : h.state === "released" || h.state === "discarded")) return false;
    this.markInventoryGuardedClaimSettled(runId, generation);
    return true;
  }

  /** One fresh, observational custody proof; eligible is scoped to this callback only. */
  async withAcknowledgedFinalReportCustody(
    runId: string, generation: number, budget: { signal: AbortSignal; deadline: number },
    action: (eligible: () => boolean) => Promise<void>,
  ): Promise<void> {
    const workerId = this.registeredWorkerId;
    const eligible = () => !!workerId && workerId === this.registeredWorkerId &&
      this.hasFeature("recovery_inventory_v1") && this.hasFeature("terminal_rejection_report") &&
      !budget.signal.aborted && Date.now() < budget.deadline;
    if (!terminalUUID(runId) || !terminalGeneration(generation) || generation <= 0 || !eligible()) return;
    const ownership = await this.getRunOwnership(runId, budget);
    if (!eligible() || ownership.status !== "completed" || ownership.claim_generation !== generation ||
        ownership.inventory_guarded !== true) return;
    const custody = await this.getTerminalRejectionCustody(runId, generation, workerId!,
      budget.signal, Math.max(1, budget.deadline - Date.now()));
    if (!eligible() || !custody || custody.outcome !== "settled" || !custody.complete ||
        !custody.exact_complete || !custody.sibling_complete || custody.exact_count < 1 ||
        custody.exact_count !== custody.exact_holds.length || custody.sibling_count !== 0 ||
        custody.sibling_holds.length !== 0 || !custody.exact_holds.some(h => h.state === "released") ||
        !custody.exact_holds.every(h => h.state === "released" || h.state === "discarded")) return;
    await action(eligible);
  }

  async getTerminalRejectionCustody(runId: string, generation: number, workerId: string, signal?: AbortSignal, timeoutMs = this.httpTimeoutMs): Promise<TerminalRejectionCustodyResponse | undefined> {
    if (!this.hasFeature("terminal_rejection_report")) return undefined;
    if (!terminalUUID(runId) || !terminalUUID(workerId) || !terminalGeneration(generation)) throw terminalResponseError();
    runId = runId.toLowerCase();
    workerId = workerId.toLowerCase();
    const response = await this.terminalRejectionJSON("GET", `${WORKER_API_PREFIX}/runs/${runId}/terminal-rejection-custody?generation=${generation}`, undefined, signal, timeoutMs);
    if (response === undefined) return undefined;
    const obj = terminalObject(response);
    if (obj.run_id !== runId || obj.worker_id !== workerId || obj.generation !== generation ||
        !Array.isArray(obj.exact_holds) || !Array.isArray(obj.sibling_holds) ||
        !terminalGeneration(obj.exact_count) || !terminalGeneration(obj.sibling_count) ||
        typeof obj.exact_complete !== "boolean" || typeof obj.sibling_complete !== "boolean" || typeof obj.complete !== "boolean" ||
        (typeof obj.outcome !== "string" || !["retained", "settled", "unknown"].includes(obj.outcome))) throw terminalResponseError();
    const exactCount = obj.exact_count as number;
    const siblingCount = obj.sibling_count as number;
    if (obj.exact_holds.length !== Math.min(exactCount, 256) || obj.sibling_holds.length !== Math.min(siblingCount, 256) ||
        obj.exact_complete !== (exactCount <= 256) || obj.sibling_complete !== (siblingCount <= 256) ||
        obj.complete !== (obj.exact_complete && obj.sibling_complete)) throw terminalResponseError();
    const ids = new Set<string>();
    let open = false;
    let closed = true;
    for (const value of obj.exact_holds) {
      const hold = terminalObject(value);
      if (!terminalUUID(hold.id) || ids.has(hold.id.toLowerCase()) || (typeof hold.state !== "string" || !["open", "released", "discarded"].includes(hold.state))) throw terminalResponseError();
      ids.add(hold.id.toLowerCase());
      open ||= hold.state === "open";
      closed &&= hold.state === "released" || hold.state === "discarded";
    }
    for (const value of obj.sibling_holds) {
      const hold = terminalObject(value);
      if (!terminalUUID(hold.id) || ids.has(hold.id.toLowerCase()) || !terminalGeneration(hold.generation) || hold.generation === generation) throw terminalResponseError();
      ids.add(hold.id.toLowerCase());
    }
    const settled = obj.complete && exactCount >= 1 && closed && siblingCount === 0;
    if ((obj.outcome === "settled" && !settled) || (obj.outcome === "retained" && obj.exact_complete && !open) ||
        (obj.complete && obj.outcome !== (open ? "retained" : settled ? "settled" : "unknown"))) throw terminalResponseError();
    return response as TerminalRejectionCustodyResponse;
  }

  private async terminalRejectionJSON(method: "GET" | "POST", path: string, body: unknown, callerSignal: AbortSignal | undefined, timeoutMs: number): Promise<unknown> {
    const abort = new AbortController();
    const signal = AbortSignal.any([abort.signal, maintenanceSignal(timeoutMs), ...(callerSignal ? [callerSignal] : [])]);
    // This is the last operation before every actual transport, including a shared-client clear.
    if (!this.hasFeature("terminal_rejection_report")) return undefined;
    const res = await this.fetchRaw(method, path, body, timeoutMs, signal);
    try {
      const raw = await readTerminalRejectionBody(res, signal);
      if (!res.ok) throw new RequestError(method, path, res.status, "");
      try { return JSON.parse(raw) as unknown; } catch { throw terminalResponseError(); }
    } catch (err) {
      abort.abort();
      throw err;
    }
  }

  /** Input polling/receipts share one deadline through response-body consumption, including
   * injected transports whose Response stream does not inherit fetch's abort signal. */
  private async inputJSON(method: "GET" | "POST", path: string, body?: unknown, callerSignal?: AbortSignal,
    maxResponseBytes = Number.MAX_SAFE_INTEGER): Promise<unknown> {
    const signal = AbortSignal.any([AbortSignal.timeout(this.httpTimeoutMs), ...(callerSignal ? [callerSignal] : [])]);
    signal.throwIfAborted();
    const res = await this.fetchRaw(method, path, body, this.httpTimeoutMs, signal);
    if (res.status >= 400) {
      const text = await readBoundedText(res, ERROR_BODY_MAX_BYTES, false, signal);
      throw new RequestError(method, path, res.status, text.slice(0, 4096), retryAfterMsOf(res.headers.get("Retry-After")));
    }
    if (res.status === 204) return undefined;
    const text = await readBoundedText(res, maxResponseBytes, true, signal);
    return text ? JSON.parse(text) : undefined;
  }

  private async getJSON(path: string, timeoutMs?: number, maxResponseBytes?: number, signal?: AbortSignal,
    semanticContext?: { generation: number; round: number }): Promise<unknown> {
    if (signal) signal = AbortSignal.any([signal, AbortSignal.timeout(timeoutMs ?? this.httpTimeoutMs)]);
    signal?.throwIfAborted();
    const res = await this.fetchRaw("GET", path, undefined, timeoutMs, signal);
    if (res.status >= 400) {
      if (!signal) throw await this.toError("GET", path, res);
      const raw = await readBoundedBytes(res, maxResponseBytes ?? ERROR_BODY_MAX_BYTES, true, signal);
      const text = new TextDecoder().decode(raw);
      throw new RequestError("GET", path, res.status, text.slice(0, 4096),
        retryAfterMsOf(res.headers.get("Retry-After")), { complete: true, bytes: raw.length });
    }
    const text = maxResponseBytes === undefined ? await readResponseText(res) : await readCrossCheckText(res, maxResponseBytes, signal, semanticContext);
    MaintenanceBudget.current()?.check();
    return text ? JSON.parse(text) : undefined;
  }

  private readonly transport: typeof fetch | undefined;

  private async fetchRaw(
    method: "GET" | "POST",
    path: string,
    body: unknown,
    timeoutMs = this.httpTimeoutMs,
    callerSignal?: AbortSignal,
    requestHeaders?: Readonly<Record<string, string>>,
    custody?: CustodyDescriptor,
    /** Issue #5162: runs synchronously at entry and right before each transport call (see maintenanceFetch);
     *  a throw rejects before the call, so a request the caller has since forbidden is never dispatched. */
    dispatchGuard?: () => void,
  ): Promise<Response> {
    if (method === "POST") this.sealCodexAdmission(path, body);
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.token}`,
      "X-Client-Version": this.version,
      ...requestHeaders,
    };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    // `body` is SET CONDITIONALLY rather than passed as `body: undefined` (PRD #103
    // M3, oxlint unicorn/no-invalid-fetch-options, which flags a `body` key on a
    // call whose method can be "GET"). Behaviourally identical — fetch treats an
    // undefined body as no body — but the static shape now says so, and a real
    // GET-with-a-body would become visible instead of being masked by a key that is
    // always present.
    const init: RequestInit = {
      method,
      headers,
      signal: callerSignal
        ? AbortSignal.any([callerSignal, maintenanceSignal(timeoutMs)])
        : maintenanceSignal(timeoutMs),
    };
    if (body !== undefined) {
      const serialize = () => body instanceof RawJsonBody ? body.text : JSON.stringify(body);
      // The path retains the original run on compatibility variants that erase
      // claim_generation. Check exactly the encoding assigned to RequestInit.
      const evalRun = guardedEvalJsonPath.exec(path)?.[1];
      const guard = evalRun === undefined ? undefined : currentEvalOutputGuard(evalRun);
      init.body = guard ? guard.encode(serialize) : serialize();
      if (guard) init.redirect = "error";
    }
    return maintenanceFetch(this.transport ?? fetch, this.baseUrl + path, init,
      this.custodyAuthority && custody ? { authority: this.custodyAuthority, desc: custody } : undefined, dispatchGuard);
  }

  private async toError(method: string, path: string, res: Response): Promise<RequestError> {
    let text = "";
    let evidence: { complete: boolean; bytes: number } = { complete: false, bytes: 0 };
    try {
      // The read loop stops at the cap without observing EOF, so a total below the cap is the only
      // proof the body ended; a body of exactly the cap or more reports incomplete (fail closed).
      const raw = await readBoundedBytes(res, ERROR_BODY_MAX_BYTES);
      evidence = { complete: raw.length < ERROR_BODY_MAX_BYTES, bytes: raw.length };
      text = new TextDecoder().decode(raw).slice(0, 4096).trim();
    } catch {
      // ignore body read failures — the status is the signal that matters.
    }
    MaintenanceBudget.current()?.check();
    return new RequestError(method, path, res.status, text, retryAfterMsOf(res.headers.get("Retry-After")), evidence);
  }
}

// Signals live as long as the response body, so headers do not renew an operation's cap.
const responseSignals = new WeakMap<Response, AbortSignal>();
// A response keeps its first cancellation promise even after its reader is adopted.
interface OwnedResponse {
  adopt(reader: ReadableStreamDefaultReader<Uint8Array> | ReadableStreamBYOBReader): void;
  cancel(reason?: unknown): Promise<void>;
  finish(): Promise<void>;
}
const ownedResponses = new WeakMap<Response, OwnedResponse>();

function ownResponse(res: Response, signal: AbortSignal | null | undefined): void {
  if (!MaintenanceBudget.ownedSignal()) return;
  let target: { cancel(reason?: unknown): Promise<void> } | null = res.body;
  let reader: ReadableStreamDefaultReader<Uint8Array> | ReadableStreamBYOBReader | undefined;
  let cancellation: Promise<void> | undefined;
  const cancel = (reason?: unknown): Promise<void> => {
    // Install the promise before invoking a source that can synchronously reenter abort.
    cancellation ??= Promise.resolve().then(() => target?.cancel(reason)).then(() => undefined, () => undefined);
    return cancellation;
  };
  const abort = () => { void cancel(signal?.reason); };
  let unregister = () => {};
  const finish = async () => {
    await cancel();
    try { reader?.releaseLock(); } catch { /* cleanup cannot replace the RPC outcome */ }
    signal?.removeEventListener("abort", abort);
    unregister();
  };
  const record = {
    adopt(value: ReadableStreamDefaultReader<Uint8Array> | ReadableStreamBYOBReader) { reader = value; target = value; },
    cancel, finish,
    async joinRequested() { if (cancellation) await finish(); },
  };
  ownedResponses.set(res, record);
  unregister = MaintenanceBudget.registerOwnedResponse(record);
  signal?.addEventListener("abort", abort, { once: true });
  if (signal?.aborted) abort();
}

async function discardResponse(res: Response): Promise<void> {
  const owned = ownedResponses.get(res);
  if (owned) await owned.finish();
  else void res.body?.cancel().catch(() => undefined);
}

// Bound actual bytes for default maintenance responses; individual RPCs may be stricter.
const MAINTENANCE_RESPONSE_MAX_BYTES = 1024 * 1024;

function maintenanceSignal(timeoutMs: number): AbortSignal {
  const budget = MaintenanceBudget.current();
  const pending = MaintenanceBudget.ownedSignal() ? MaintenanceBudget.signal() : undefined;
  if (!budget) return pending ? AbortSignal.any([AbortSignal.timeout(timeoutMs), pending]) : AbortSignal.timeout(timeoutMs);
  budget.check();
  const duration = Math.floor(Math.min(timeoutMs, budget.remainingMs()));
  if (duration <= 0) throw new Error("maintenance deadline exhausted");
  return AbortSignal.any([budget.signal, AbortSignal.timeout(duration), ...(pending ? [pending] : [])]);
}

// Rejections of the transport (fetch) promise itself, as opposed to budget checks or body reads.
const fetchRejections = new WeakSet<object>();

function markTransportRejection<T>(p: Promise<T>, signal?: AbortSignal | null): Promise<T> {
  return p.catch((error: unknown) => {
    // undici rejects with `signal.reason` itself on abort; that is an abort, not a transport failure.
    if (signal?.aborted && error === signal.reason) throw error;
    if ((typeof error === "object" || typeof error === "function") && error !== null) fetchRejections.add(error);
    throw error;
  });
}

/** True only for an error object that the transport promise rejected with (identity-preserved). */
export function isFetchRejection(error: unknown): boolean {
  return (typeof error === "object" || typeof error === "function") && error !== null && fetchRejections.has(error);
}

/** A request's custody check: the shared authority plus the run/generation the request acts on. */
interface CustodyDispatch { authority: CustodyAuthority; desc: CustodyDescriptor }

async function maintenanceFetch(transport: typeof fetch, url: string, init: RequestInit, custody?: CustodyDispatch,
  dispatchGuard?: () => void): Promise<Response> {
  // Issue #5162: the caller's dispatch guard runs synchronously at entry and again immediately before every
  // `transport(...)` call below; a throw rejects before that call, so a request the caller has since
  // forbidden is never dispatched. Without a guard every path is unchanged.
  dispatchGuard?.();
  // Issue #4158: a definite custody refusal is raised BEFORE the rpcAttempts charge and before any
  // I/O (CustodyFenceRefusal = no POST); it is never a transport rejection.
  custody?.authority.check(custody.desc);
  MaintenanceResources.consumeIfActive("rpcAttempts", 1);
  const resourceSignal = MaintenanceResources.signalIfActive();
  if (resourceSignal) init = { ...init, signal: AbortSignal.any([resourceSignal, ...(init.signal ? [init.signal] : [])]) };
  const budget = MaintenanceBudget.current();
  if (!budget && !resourceSignal && !MaintenanceBudget.ownedSignal()) {
    dispatchGuard?.();
    return markTransportRejection(transport(url, init), init.signal);
  }
  if (!budget || MaintenanceBudget.ownedSignal()) {
    budget?.check();
    init.signal?.throwIfAborted();
    dispatchGuard?.();
    const res = await markTransportRejection(transport(url, init), init.signal);
    if (init.signal) responseSignals.set(res, init.signal);
    ownResponse(res, init.signal);
    if (MaintenanceBudget.ownedSignal()) {
      try { budget?.check(); init.signal?.throwIfAborted(); }
      catch (error) { await ownedResponses.get(res)?.finish(); throw error; }
    }
    return res;
  }
  budget.check();
  const signal = AbortSignal.any([budget.signal, ...(init.signal ? [init.signal] : [])]);
  const res = await budget.raceIO(() => {
    // Re-checked synchronously at the real dispatch (raceIO defers the action), outside
    // markTransportRejection. A refusal here consumes the already-charged rpcAttempts unit only.
    custody?.authority.check(custody.desc);
    // Issue #5162: the guard is re-run here too, because the deferral leaves a window after the entry
    // call in which the caller's state can change. A refusal also consumes only the charged unit.
    dispatchGuard?.();
    return markTransportRejection(transport(url, { ...init, signal }), signal);
  }, late => {
    // One detached cancellation attempt; an uncooperative body cannot block the caller.
    void late.body?.cancel().catch(() => undefined);
  }, signal);
  budget.check();
  if (signal.aborted) {
    void res.body?.cancel().catch(() => undefined);
    signal.throwIfAborted();
  }
  responseSignals.set(res, signal);
  return res;
}

async function readResponseText(res: Response): Promise<string> {
  try {
    const budget = MaintenanceBudget.current();
    if (!budget && !MaintenanceResources.active() && !MaintenanceBudget.ownedSignal()) return res.text();
    budget?.check();
    const text = await readBoundedText(res, MAINTENANCE_RESPONSE_MAX_BYTES, true);
    budget?.check();
    responseSignals.get(res)?.throwIfAborted();
    return text;
  } catch (error) {
    const owned = ownedResponses.get(res);
    if (owned) await owned.finish();
    throw error;
  }
}

/** A `Retry-After` header of whole seconds as milliseconds (capped at one hour); anything else
 *  (an HTTP date, junk, absent) is undefined, and the caller keeps its own backoff. */
function retryAfterMsOf(h: string | null): number | undefined {
  if (h === null || !/^\d{1,6}$/.test(h.trim())) return undefined;
  return Math.min(Number(h.trim()), 3600) * 1000;
}

/** Cross-check response budget, including Go JSON escaping (up to 6 bytes per input byte).
 * NormalizePlanCrossCheckCandidate caps plan/diff at 256/512 KiB, milestones JSON at 256 KiB,
 * and 64 capability plus 64 tool names at 256 bytes each (32 KiB). NormalizeCrossCheckFindings caps
 * serialized findings at 32 KiB. Thus 6 * (256 + 512 + 32) + 256 + 32 = 5088 KiB;
 * reserving another 64 KiB for keys/metadata stays below 6 MiB. Count actual streamed bytes,
 * never Content-Length; cross-check methods, strict gate and terminal RunDTO ACKs opt in. */
const CROSS_CHECK_RESPONSE_MAX_BYTES = 6 * 1024 * 1024;
/** Run and chat claim response cap. One figure shared with the api: fixtures/claims/claim-response-limit.json
 * pins it from both sides, and the api's workersvc claimResponseMaxBytes carries the budget derivation
 * (ADR-3396). The api refuses an over-limit run-lane claim before delivery and fails the run with
 * `claim too large` (provisioning_failed); chat claims carry no templates, skills or issue content and
 * are bounded by construction. A claim past the cap from an older api is still refused here, never
 * truncated. Count actual streamed bytes, never Content-Length. */
export const CLAIM_RESPONSE_MAX_BYTES = 168 * 1024 * 1024;
/** Operational cap on the job-file upload acknowledgment; counts streamed bytes, not Content-Length. */
const JOB_FILE_UPLOAD_RESPONSE_MAX_BYTES = 64 * 1024;
/** PRD #1230 M4: a maximally escaped completion_pending projection stays below 20 MiB
 * (api TestSemanticCompletionPendingWireBound). The server's header grants that bounded
 * allowance on top of a state ACK's own cap; the projection must still decode strictly,
 * and a header without a projection is malformed. Mirrors apitypes.CompletionPending*. */
const COMPLETION_PENDING_HEADER = "X-Uzi-Completion-Pending";
const COMPLETION_PENDING_ACK_ALLOWANCE_BYTES = 20 * 1024 * 1024;
const RECOVERY_RELEASE_RESPONSE_MAX_BYTES = 16 * 1024;
/** Maximum success body size for the Codex release and refresh envelopes. */
const CODEX_SUCCESS_BODY_MAX_BYTES = 64 * 1024;
/** Operational cap on the checkpoint publication acknowledgment; counts streamed bytes, not Content-Length. */
const CHECKPOINT_PUBLISH_ACK_MAX_BYTES = 64 * 1024;

/** Read through EOF, including at the exact cap; never retain or decode an overflowing chunk. */
async function readCodexSuccessText(res: Response): Promise<string> {
  if (!res.body) return "";
  const reader = res.body.getReader();
  const parts: Uint8Array[] = [];
  let total = 0;
  try {
    // EOF or the byte cap bounds retained data; fetch's signal bounds stalled reads.
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value.byteLength > CODEX_SUCCESS_BODY_MAX_BYTES - total) throw codexResponseError();
      total += value.byteLength;
      parts.push(value);
    }
    return new TextDecoder().decode(Buffer.concat(parts, total));
  } catch (err) {
    // One best-effort cancel; cleanup failure must not replace the original classification.
    try { await reader.cancel(); } catch { /* ignore cleanup failure */ }
    throw err;
  } finally {
    try { reader.releaseLock(); } catch { /* ignore cleanup failure */ }
  }
}

/** Actual response byte overflow is permanent; transport read failures remain retryable. */
class ResponseBodyOverflowError extends Error {
  constructor(maxBytes: number) {
    super(`response body exceeds ${maxBytes} bytes`);
    this.name = "ResponseBodyOverflowError";
  }
}

/** Issue #5162: true for an api answer whose body overflowed its byte cap (permanent, never retried): a received
 *  but unreadable acknowledgement, which the unjournaled terminal classifier reads as `malformed_ack`. */
export function isResponseBodyOverflow(err: unknown): boolean {
  return err instanceof ResponseBodyOverflowError;
}

/** Most bytes of an error response body toError reads. */
const ERROR_BODY_MAX_BYTES = 4096;
/** The eval-wall delivery is three small members. */
const EVAL_WALL_RESPONSE_MAX_BYTES = 4096;

/** The API's typed refusal of an eval-wall request from a claim that no longer owns the trial. */
function isStaleEvalWallClaim(error: unknown): boolean {
  if (!(error instanceof RequestError) || error.status !== 409) return false;
  try { return (JSON.parse(error.body) as { reason?: unknown }).reason === "stale_claim"; } catch { return false; }
}
/** The run-env redact answer: at most 2621440 value bytes (RUN_ENV_MAX_REDACT_TOTAL_BYTES), each possibly
 *  escaped to six bytes in JSON, plus per-entry metadata; 24 MiB bounds it with room to spare. */
const RUN_ENV_REDACT_MAX_RESPONSE_BYTES = 24 * 1024 * 1024;
const RUN_ENV_REDACT_TIMEOUT_MS = 20_000;
/** The publication-intent ack and its refusal bodies are a few small members. */
const PUBLICATION_ACK_MAX_BYTES = 16 * 1024;

/** Read at most `maxBytes` of `res`'s body as UTF-8 text, then cancel the stream so a hostile or
 *  unending body neither fills memory nor holds the connection. A body that ends sooner is read
 *  whole, so a small body yields exactly what Response#text() would. A read failure rejects.
 *  With rejectOverflow, read through EOF (including at the exact cap) and reject any chunk
 *  exceeding the remaining byte budget before retaining or decoding it. */
async function readBoundedText(res: Response, maxBytes: number, rejectOverflow = false, signal?: AbortSignal): Promise<string> {
  return new TextDecoder().decode(await readBoundedBytes(res, maxBytes, rejectOverflow, signal));
}

/** The server marker grants a bounded transport budget only. The complete
 * semantic candidate and its enclosing digest must still validate after reading. */
async function readCrossCheckText(res: Response, maxBytes: number, signal?: AbortSignal,
  semanticContext?: { generation: number; round: number } | "claim", allowanceBytes = 0): Promise<string> {
  const marker = res.headers.get("X-Uzi-Candidate-Identity-Version");
  if (marker !== null && (marker !== "semantic_v1" || !semanticContext)) {
    if (ownedResponses.has(res)) await discardResponse(res);
    else void res.body?.cancel().catch(() => undefined);
    throw new Error("invalid cross-check candidate identity marker");
  }
  const raw = await readBoundedBytes(res, (marker === "semantic_v1" ? SEMANTIC_ENVELOPE_MAX_BYTES : maxBytes) + allowanceBytes, true, signal);
  const text = new TextDecoder().decode(raw);
  if (semanticContext) {
    const wire: unknown = text ? JSON.parse(text) : undefined;
    const candidate = crossCheckRecord(wire)
      ? semanticContext === "claim" ? wire.cross_check : wire.candidate
      : undefined;
    const semantic = crossCheckRecord(candidate) &&
      (candidate.candidate_identity_version !== undefined || candidate.semantic_candidate !== undefined);
    if (marker === null && semantic) throw new Error("missing cross-check candidate identity marker");
    if (marker !== null) {
      let decoded: PlanCrossCheckCandidate | ReturnType<typeof decodeCrossCheckClaim> | undefined;
      if (semanticContext === "claim") {
        if (crossCheckRecord(wire) && wire.kind === "cross_check") decoded = decodeCrossCheckClaim(wire.cross_check);
      } else {
        const response = decodePlanCrossCheckResponse(wire, semanticContext.generation, semanticContext.round);
        if (response.result === "candidate") decoded = response.candidate;
      }
      if (!decoded || decoded.candidate_identity_version !== "semantic_v1" || !decoded.semantic_candidate) {
        throw new Error("cross-check candidate identity marker and body disagree");
      }
    }
  }
  return text;
}

/** The raw-byte core of {@link readBoundedText}; same bounds and failure behaviour. */
async function readBoundedBytes(res: Response, maxBytes: number, rejectOverflow = false, signal?: AbortSignal): Promise<Buffer> {
  try {
    const budget = MaintenanceBudget.current();
    budget?.check();
    const responseSignal = responseSignals.get(res);
    const ownedSignal = MaintenanceBudget.ownedSignal();
    if (ownedSignal) signal = AbortSignal.any([ownedSignal, ...(signal ? [signal] : []), ...(responseSignal ? [responseSignal] : [])]);
    const resourceSignal = MaintenanceResources.signalIfActive();
    if (resourceSignal) signal = AbortSignal.any([resourceSignal, ...(signal ? [signal] : []), ...(responseSignal ? [responseSignal] : [])]);
    if (budget) signal = AbortSignal.any([budget.signal, ...(signal ? [signal] : []), ...(responseSignal ? [responseSignal] : [])]);
    const scoped = MaintenanceResources.active();
    if (scoped) MaintenanceResources.checkIfActive();
    if (!res.body) return Buffer.alloc(0);
    const parts: Uint8Array[] = [];
    let total = 0;
    let reader: ReadableStreamDefaultReader<Uint8Array> | ReadableStreamBYOBReader;
    let read: () => Promise<ReadableStreamReadResult<Uint8Array>>;
    if (scoped) {
      let boundedReader: ReadableStreamBYOBReader;
      try {
        boundedReader = res.body.getReader({ mode: "byob" });
      } catch (error) {
        // Unsupported producers cannot bypass reservation with a default reader.
        const cancellation = ownedResponses.get(res)?.finish() ?? res.body.cancel().catch(() => undefined);
        if (ownedSignal) await cancellation;
        throw error;
      }
      reader = boundedReader;
      read = () => {
        // Reserve the entire pull before allocation/read; EOF and short reads never refund.
        // A fresh buffer is required even after EOF: BYOB transfers detach supplied buffers.
        const size = Math.min(64 * 1024, Math.max(1, maxBytes - total));
        MaintenanceResources.consumeIfActive("metadataBytes", size);
        return boundedReader.read(new Uint8Array(size));
      };
    } else {
      const defaultReader = res.body.getReader();
      reader = defaultReader;
      read = () => defaultReader.read();
    }
    const owned = ownedResponses.get(res);
    owned?.adopt(reader);
    let cancellation: Promise<void> | undefined;
    const cancel = (reason?: unknown): Promise<void> =>
      owned?.cancel(reason) ?? (cancellation ??= reader.cancel(reason).catch(() => undefined));
    const abort = () => { void cancel(signal?.reason); };
    signal?.addEventListener("abort", abort, { once: true });
    try {
      signal?.throwIfAborted();
      while (total < maxBytes || rejectOverflow) {
        signal?.throwIfAborted();
        const { done, value } = await (budget && !MaintenanceBudget.ownedSignal() ? budget.raceIO(read, undefined, signal) : read());
        budget?.check();
        signal?.throwIfAborted();
        if (scoped) MaintenanceResources.checkIfActive();
        if (done) break;
        if (rejectOverflow && value.byteLength > maxBytes - total) {
          throw new ResponseBodyOverflowError(maxBytes);
        }
        parts.push(value.length > maxBytes - total ? value.subarray(0, maxBytes - total) : value);
        total += parts[parts.length - 1]!.length;
      }
    } finally {
      signal?.removeEventListener("abort", abort);
      // Release the connection whether the body ended, hit the cap, or failed (a no-op once ended).
      // Owned recovery passes join cancellation. Other callers keep the best-effort
      // cancellation semantics of readBoundedBytes (#2888).
      if (owned) await owned.finish();
      else if (ownedSignal) {
        await cancel();
        try { reader.releaseLock(); } catch { /* best effort */ }
      } else void cancel();
    }
    budget?.check();
    if (scoped) {
      MaintenanceResources.checkIfActive();
      signal?.throwIfAborted();
    }
    return Buffer.concat(parts);
  } catch (error) {
    const owned = ownedResponses.get(res);
    if (owned) await owned.finish();
    throw error;
  }
}

/** Issue #4838: strict reading of the ownership probe's forge-auth hold fields. Each field is kept only when it has
 *  its exact wire type (string or null; for the generation a positive safe integer or null); a wrong-typed field is
 *  dropped, and an absent field stays absent, so neither can ever read as confirmation. */
function parseOwnershipPublicationHold(raw: RunOwnershipResponse): RunOwnershipResponse {
  if (!isRecord(raw)) return raw;
  const out: RunOwnershipResponse = { ...raw };
  // Issue #5068: only a literal true is plan_expiry evidence; any other shape is absent.
  if (raw.plan_expired !== true) delete out.plan_expired;
  const text = (v: unknown): string | null | undefined =>
    v === null ? null : typeof v === "string" && v.length <= 256 ? v : undefined;
  for (const key of ["recovery_wait_cause", "recovery_wait_phase", "publication_hold_reason"] as const) {
    const parsed = text(raw[key]);
    if (parsed === undefined) delete out[key]; else out[key] = parsed;
  }
  const g = raw.publication_auth_hold_generation;
  if (g === null || (typeof g === "number" && Number.isSafeInteger(g) && g >= 1)) out.publication_auth_hold_generation = g;
  else delete out.publication_auth_hold_generation;
  return out;
}

/**
 * Pull `run.status` and the PRD #122 M2 effective budget out of a /state response body
 * (`{"run": <RunDTO>}`, the shape both the 200 and the 409 path return). Reads the body
 * ONCE — a Response body is single-use — so status and both budget numbers must come out
 * of one parse.
 *
 * With maxAckBytes, readBoundedText rejects actual byte overflow or stream failure outside
 * the compatibility catch, so a strict gate report cannot manufacture a successful ACK.
 * JSON decoding and per-field absence semantics remain unchanged.
 *
 * Without maxAckBytes, TOTAL by construction: every failure — an unreadable stream, malformed JSON, a
 * body with no run, a non-string status, a non-numeric budget, an older server that sent
 * nothing — yields the field absent rather than throwing. That is not defensiveness for
 * its own sake: each caller's rule is a POSITIVE test for one literal, so a missing status
 * means "unconfirmed", never a confirmed outcome, and a missing budget means "no budget
 * update". What unconfirmed implies is the caller's: a state report treats it as not parked,
 * while a completion hold retains its artifacts and reconciles ownership. A throw here would instead surface as a state
 * report that appears to have failed, and would be retried against a server that already
 * applied it.
 */
export async function readRunAck(res: Response, maxAckBytes?: number): Promise<{
  applied?: boolean;
  appliedMalformed?: true;
  semanticGate?: StateAck["semanticGate"];
  semanticGateMalformed?: true;
  completionPending?: CompletionPending;
  completionPendingMalformed?: true;
  completedPublicationCandidate?: unknown;
  completedPublicationReason?: CompletedPublicationReason;
  runId?: unknown;
  workerId?: unknown;
  recoveryCause?: string;
  recoveryDetail?: string;
  memoryEpisode?: number;
  memoryParkUndisposed?: boolean;
  status?: string;
  holdReason?: string | null;
  repoAgentSourceCommit?: string;
  budgetMaxIterations?: number;
  budgetWallSeconds?: number;
  contractRevision?: number;
  completionProjection?: StateAck["completionProjection"];
  completionAttempts?: number;
  budgetTotalSeconds?: number;
  budgetUsedSeconds?: number;
  scopeCeiling?: number;
  completedCount?: number;
  completedIds?: string[];
  pauseRequested?: boolean;
  budgetExhausted?: boolean;
  reason?: string;
  recoveryRetryNotBefore?: string | null;
  credentialSwitch?: { generation: number; op_id?: string; target_secret_id?: string };
  staleClaim?: boolean;
  credentialSwitchReleased?: boolean;
  credentialSwitchHeld?: boolean;
  credentialSwitchHoldSettled?: boolean;
  credentialSwitchUncertain?: boolean;
  clarificationSettled?: boolean;
  followupParkSeq?: number;
  followupFinalizeAdmitted?: boolean;
  planApprovalExpired?: boolean;
  terminalOutcome?: TerminalOutcome;
  gateRevision?: number;
  revisionInputId?: number;
  supersededRevisionInputIds?: number[];
  staleRevisionSource?: boolean;
  reconciliation?: PlanCrossCheckReconciliation;
  registrationEvidence?: "recorded" | "refused";
  checkpointPublication?: CheckpointPublicationAck;
  publicationHoldReceipt?: NonNullable<StateAck["publicationHoldReceipt"]>;
}> {
  const pendingMarker = res.headers.get(COMPLETION_PENDING_HEADER);
  const ackCap = maxAckBytes === undefined ? undefined
    : maxAckBytes + (pendingMarker === "v1" ? COMPLETION_PENDING_ACK_ALLOWANCE_BYTES : 0);
  const boundedText = ackCap === undefined ? undefined : await readBoundedText(res, ackCap, true);
  try {
    const text = boundedText ?? await readResponseText(res);
    MaintenanceBudget.current()?.check();
    if (!text) return {};
    const parsed = JSON.parse(text) as {
      applied?: unknown;
      // PRD #1392 M2 (D10): `reason` is TOP-LEVEL on the {run, reason?} ack body, NOT under run.
      reason?: unknown;
      semantic_presentation?: unknown;
      semantic_approval?: unknown;
      completed_publication_receipt?: unknown;
      completed_publication_reason?: unknown;
      run?: {
        id?: unknown;
        worker_id?: unknown;
        status?: unknown;
        recovery_wait_cause?: unknown;
        recovery_wait_detail?: unknown;
        memory_hold?: unknown;
        // PRD #1497 M2: the run's hold_reason on the RunDTO, read beside `status` to recognise a
        // SERVER-side wall park (paused + budget_exhausted) from a fenced stale-claim ACK.
        hold_reason?: unknown;
        repo_agent_source_commit?: unknown;
        budget_max_iterations?: unknown;
        budget_wall_seconds?: unknown;
        // Issue #1626: the frozen completion-contract revision (RunDTO.completion_revision).
        completion_revision?: unknown;
        completion_deferred?: unknown;
        completion_pending?: unknown;
        completion_attempts?: unknown;
        budget_total_seconds?: unknown;
        budget_used_seconds?: unknown;
        scope_ceiling?: unknown;
        milestones_completed?: unknown;
        pause_requested?: unknown;
        completion_budget_exhausted?: unknown;
        // PRD #1392 M2 (D10): the retry-not-before stamp is a FIELD ON the RunDTO.
        recovery_retry_not_before?: unknown;
      };
      // PRD #1247 M5b: the held-state signal + stale-claim disposition ride TOP-LEVEL,
      // beside `run`, not inside it.
      credential_switch?: unknown;
      disposition?: unknown;
      // PRD #1795 M1 (decision 5): the awaiting_approval ACK's revision, TOP-LEVEL beside `run`.
      gate_revision?: unknown;
      revision_input_id?: unknown;
      superseded_revision_input_ids?: unknown;
      // Issue #3859: top-level answer to a report that carried registration_evidence.
      registration_evidence?: unknown;
      checkpoint_publication?: unknown;
      publication_hold_receipt?: unknown;
    };
    const run = parsed?.run;
    const out: {
      applied?: boolean;
      appliedMalformed?: true;
      semanticGate?: StateAck["semanticGate"];
      semanticGateMalformed?: true;
      completionPending?: CompletionPending;
      completionPendingMalformed?: true;
      completedPublicationCandidate?: unknown;
      completedPublicationReason?: CompletedPublicationReason;
      runId?: unknown;
      workerId?: unknown;
      recoveryCause?: string;
      recoveryDetail?: string;
      memoryEpisode?: number;
      memoryParkUndisposed?: boolean;
      status?: string;
      holdReason?: string | null;
      repoAgentSourceCommit?: string;
      budgetMaxIterations?: number;
      budgetWallSeconds?: number;
      contractRevision?: number;
      completionProjection?: StateAck["completionProjection"];
      completionAttempts?: number;
      budgetTotalSeconds?: number;
      budgetUsedSeconds?: number;
      scopeCeiling?: number;
      completedCount?: number;
      completedIds?: string[];
      pauseRequested?: boolean;
      budgetExhausted?: boolean;
      reason?: string;
      recoveryRetryNotBefore?: string | null;
      credentialSwitch?: { generation: number; op_id?: string; target_secret_id?: string };
      staleClaim?: boolean;
      credentialSwitchReleased?: boolean;
      credentialSwitchHeld?: boolean;
      credentialSwitchHoldSettled?: boolean;
      credentialSwitchUncertain?: boolean;
      clarificationSettled?: boolean;
      followupParkSeq?: number;
      followupFinalizeAdmitted?: boolean;
      planApprovalExpired?: boolean;
      terminalOutcome?: TerminalOutcome;
      gateRevision?: number;
      revisionInputId?: number;
      supersededRevisionInputIds?: number[];
      staleRevisionSource?: boolean;
      reconciliation?: PlanCrossCheckReconciliation;
      registrationEvidence?: "recorded" | "refused";
      checkpointPublication?: CheckpointPublicationAck;
      publicationHoldReceipt?: NonNullable<StateAck["publicationHoldReceipt"]>;
    } = {};
    if (isRecord(parsed) && (Object.hasOwn(parsed, "semantic_presentation") || Object.hasOwn(parsed, "semantic_approval"))) {
      try {
        const gate = semanticGateAckSchema.safeParse({
          semantic_presentation: parsed.semantic_presentation, semantic_approval: parsed.semantic_approval,
        });
        if (gate.success) out.semanticGate = gate.data;
        else out.semanticGateMalformed = true;
      } catch {
        // Nested canonical decoders may throw inside a schema transform.
        // Presence must remain malformed rather than becoming a legacy ACK.
        out.semanticGateMalformed = true;
      }
    }
    const semanticMarker = res.headers.get("X-Uzi-Candidate-Identity-Version");
    if (semanticMarker !== null && (semanticMarker !== "semantic_v1" || !out.semanticGate))
      out.semanticGateMalformed = true;
    if (typeof parsed?.applied === "boolean") out.applied = parsed.applied;
    // Present but not a boolean (null, "false", 0): never read as the legacy omission.
    else if (parsed !== null && typeof parsed === "object" && Object.hasOwn(parsed, "applied")) out.appliedMalformed = true;
    if (parsed?.completed_publication_receipt !== undefined && parsed.completed_publication_reason === undefined) out.completedPublicationCandidate = parsed.completed_publication_receipt;
    const completionReason = decodeCompletedPublicationReason(parsed?.completed_publication_reason);
    if (completionReason) out.completedPublicationReason = completionReason;
    if (run?.id !== undefined) out.runId = run.id;
    if (run?.worker_id !== undefined) out.workerId = run.worker_id;
    if (typeof run?.status === "string") out.status = run.status;
    if (typeof run?.recovery_wait_cause === "string") out.recoveryCause = run.recovery_wait_cause;
    if (typeof run?.recovery_wait_detail === "string") out.recoveryDetail = run.recovery_wait_detail;
    if (isRecord(run?.memory_hold) && memoryNatural(run.memory_hold.episode))
      out.memoryEpisode = run.memory_hold.episode;
    // Presence, even malformed/null, blocks authority rather than degrading to absence.
    if (isRecord(parsed) && !Object.hasOwn(parsed, "reason") &&
        !Object.hasOwn(parsed, "disposition") && !Object.hasOwn(parsed, "credential_switch"))
      out.memoryParkUndisposed = true;
    // PRD #1497 M2: the RunDTO's hold_reason rides the SAME body as `status`. A string only — a
    // non-string (older server that omits it, a null hold, an unparseable value) leaves it absent,
    // which the ServerWallParkedError check reads as "no hold" (never a wall park).
    if (typeof run?.hold_reason === "string") out.holdReason = run.hold_reason;
    if (typeof run?.repo_agent_source_commit === "string" && /^[0-9a-f]{40}$/.test(run.repo_agent_source_commit))
      out.repoAgentSourceCommit = run.repo_agent_source_commit;
    if (typeof run?.budget_max_iterations === "number")
      out.budgetMaxIterations = run.budget_max_iterations;
    if (typeof run?.budget_wall_seconds === "number")
      out.budgetWallSeconds = run.budget_wall_seconds;
    // Issue #1626: the frozen completion-contract revision, so an interlocked run whose contract
    // froze AFTER its claim (plan approval / the autopilot plan report) can bind its completion
    // permit to it. A positive integer only — null (legacy/never-frozen run), absent (older
    // server) or any other shape leaves it undefined, which the finalize reads as "fall back to
    // the claim's contract_revision" (and holds fail-closed when that is absent too).
    const rev = run?.completion_revision;
    if (typeof rev === "number" && Number.isSafeInteger(rev) && rev >= 1)
      out.contractRevision = rev;
    const deferred = run?.completion_deferred;
    if (out.contractRevision !== undefined && Array.isArray(deferred) && deferred.every(entry =>
      isRecord(entry) && typeof entry.milestone_id === "string" && /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/.test(entry.milestone_id))) {
      out.completionProjection = {
        revision: out.contractRevision,
        deferredIds: [...new Set(deferred.map(entry => (entry as { milestone_id: string }).milestone_id))].sort(),
      };
    }
    // PRD #1230 M4: absence is legacy; presence (even null) that fails the strict decode is malformed.
    if (isRecord(run) && Object.hasOwn(run, "completion_pending") && run.completion_pending !== undefined) {
      const pending = decodeCompletionPending(run.completion_pending);
      if (pending.kind === "ok") out.completionPending = pending.pending;
      else out.completionPendingMalformed = true;
    }
    if (pendingMarker !== null && (pendingMarker !== "v1" || out.completionPending === undefined))
      out.completionPendingMalformed = true;
    if (typeof run?.completion_attempts === "number" && Number.isSafeInteger(run.completion_attempts) && run.completion_attempts >= 0)
      out.completionAttempts = run.completion_attempts;
    // PRD #1189 M1 (D6): the served TOTAL wall (frozen budget + extension). null (a run with no
    // wall deadline) or absent (older server) leaves it undefined, and the sdk-executor falls
    // back to budgetWallSeconds.
    if (typeof run?.budget_total_seconds === "number")
      out.budgetTotalSeconds = run.budget_total_seconds;
    // Issue #1600: ACTIVE time so far, server-derived beside budget_total_seconds, so a refused
    // wall park can hand the Codex executor the server's own remaining budget (total - used)
    // without comparing clocks across hosts.
    if (typeof run?.budget_used_seconds === "number")
      out.budgetUsedSeconds = run.budget_used_seconds;
    // PRD #634 M2: the operator scope ceiling (control channel) and the server's fresh
    // completed-milestone count, both off the same {run: RunDTO} body. scope_ceiling is
    // null (unbounded) unless a scope directive was written. A run whose lead never reported
    // progress reads milestones_completed: null (a nil Go slice marshals to null), which is
    // treated as a completed count of 0 so the ceiling-0 honor gate still fires; otherwise
    // the array's length is the fresh completed count.
    if (typeof run?.scope_ceiling === "number")
      out.scopeCeiling = run.scope_ceiling;
    out.completedCount = Array.isArray(run?.milestones_completed)
      ? run.milestones_completed.length
      : 0;
    // Issue #1514: the ids too (strings only), so the done-exit scope cap can union them with the
    // locally declared ids. Absent unless the server sent an array.
    if (Array.isArray(run?.milestones_completed))
      out.completedIds = run.milestones_completed.filter(
        (id: unknown): id is string => typeof id === "string",
      );
    // PRD #1190 M2: the server-decided pause boundary rides the same {run: RunDTO} body. A
    // boolean only — a non-boolean (older server that omits it, unparseable value) leaves it
    // absent, which the loop-top pause branch reads as "no pause requested".
    if (typeof run?.pause_requested === "boolean")
      out.pauseRequested = run.pause_requested;
    // PRD #1226 M4 (D3): the server-decided one-shot budget_exhausted steer rides the same
    // {run: RunDTO} body beside pause_requested. A boolean only — a non-boolean (older server
    // that omits it, unparseable value) leaves it absent, which the completion-hold branch
    // reads as "no budget-exhausted steer".
    if (typeof run?.completion_budget_exhausted === "boolean")
      out.budgetExhausted = run.completion_budget_exhausted;
    // PRD #1392 M2 (D10): the TOP-LEVEL disposition reason ("stale_claim"|"custody_unsettled")
    // and the RunDTO's recovery retry stamp. Explicit NULL means an owner hold;
    // absent/malformed values keep the historical backoff copy.
    if (typeof parsed?.reason === "string") out.reason = parsed.reason;
    if (typeof run?.recovery_retry_not_before === "string" || run?.recovery_retry_not_before === null)
      out.recoveryRetryNotBefore = run.recovery_retry_not_before;
    // PRD #1247 M5b: the held-state credential-switch signal and the stale-claim disposition ride
    // the SAME single-use body, TOP-LEVEL beside `run` (present on the 200 ack, the ordinary 409,
    // and — for stale_claim — the superseded/released 409). Both additive + optional and
    // total-by-construction like the rest of this parse: a malformed/absent value leaves the field
    // undefined. M5b acts on them — MINOR-7 trips the switch off credentialSwitch, and the
    // reportState closure throws StaleClaimError off staleClaim.
    const cs = parsed?.credential_switch;
    if (typeof cs === "object" && cs !== null && typeof (cs as { generation?: unknown }).generation === "number")
      out.credentialSwitch = credentialSwitchSignal(cs as { generation: number; op_id?: unknown });
    if (parsed?.disposition === "stale_claim") out.staleClaim = true;
    // PRD #1247 M5b (BLOCKING-2 rework): the held-state credential-switch RELEASE applied. The
    // server sets it on the 200 ack for BOTH a fresh requeue (status 'queued') and an idempotent
    // release after a reclaim (status 'running'), so enterCredentialSwitch accepts the release off
    // this flag rather than off status === 'queued' (which missed the idempotent case).
    if (parsed?.disposition === "released") out.credentialSwitchReleased = true;
    // issue #3181: the credential-switch HOLD report applied (`held`), and its settling
    // acknowledgement applied (`hold_settled`). Read only off the 200 ack, like `released`.
    if (parsed?.disposition === "held") out.credentialSwitchHeld = true;
    if (parsed?.disposition === "hold_settled") out.credentialSwitchHoldSettled = true;
    // Issue #4201: the credential-switch UNCERTAIN report applied (the run is an owner pause).
    if (parsed?.disposition === "uncertain") out.credentialSwitchUncertain = true;
    // Issue #3985: the clarification settlement applied; read only off the 200 ack.
    if (parsed?.disposition === "clarification_settled") out.clarificationSettled = true;
    // Issue #4479: the follow-up finalize admission disposition, and the park sequence echoed on an
    // awaiting_followup ACK. A positive safe integer only; anything else leaves it absent.
    if (parsed?.disposition === "followup_finalize_admitted") out.followupFinalizeAdmitted = true;
    // Issue #5068: the plan-approval expiry disposition and the provenance of a cancelled run, both
    // top-level beside `run`. An unrecognised provenance leaves the field absent (never plan_expiry).
    if (parsed?.disposition === "plan_approval_expired") out.planApprovalExpired = true;
    const outcome = (parsed as { terminal_outcome?: unknown } | null)?.terminal_outcome;
    if (outcome === "plan_expiry" || outcome === "owner_cancel") out.terminalOutcome = outcome;
    const parkSeq = (parsed as { followup_park_seq?: unknown } | null)?.followup_park_seq;
    if (typeof parkSeq === "number" && Number.isSafeInteger(parkSeq) && parkSeq > 0) out.followupParkSeq = parkSeq;
    // PRD #1795 M1 (decision 5): the gate revision an awaiting_approval report was answered with. A
    // positive integer only; anything else (absent on an older api or another report, garbled)
    // leaves it undefined, which the gate reads as "no revision confirmed" (bound verdicts wait).
    if (parsed?.reason === "stale_revision_source") out.staleRevisionSource = true;
    const revisionId = parsed?.revision_input_id;
    const superseded = parsed?.superseded_revision_input_ids;
    // Receipt evidence is atomic: never expose a valid subset of a malformed receipt.
    if (typeof revisionId === "number" && Number.isSafeInteger(revisionId) && revisionId > 0 &&
        Array.isArray(superseded) && superseded.every((id: unknown) =>
          typeof id === "number" && Number.isSafeInteger(id) && id > 0 && id !== revisionId) &&
        new Set(superseded).size === superseded.length) {
      out.revisionInputId = revisionId;
      out.supersededRevisionInputIds = superseded;
    }
    if (parsed?.registration_evidence === "recorded" || parsed?.registration_evidence === "refused")
      out.registrationEvidence = parsed.registration_evidence;
    if (parsed?.checkpoint_publication === "recorded" || parsed?.checkpoint_publication === "cleared" ||
        parsed?.checkpoint_publication === "refused" || parsed?.checkpoint_publication === "unrecorded")
      out.checkpointPublication = parsed.checkpoint_publication;
    // Issue #4838: strictly parsed, exact two-field receipt; any other shape is absent, never a confirmation.
    const receipt = parsed?.publication_hold_receipt;
    if (isRecord(receipt) && Object.keys(receipt).length === 2 && typeof receipt.reason === "string" &&
        receipt.reason.length > 0 && receipt.reason.length <= 128 &&
        typeof receipt.claim_generation === "number" && Number.isSafeInteger(receipt.claim_generation) &&
        receipt.claim_generation >= 1)
      out.publicationHoldReceipt = Object.freeze({ reason: receipt.reason, claim_generation: receipt.claim_generation });
    const gateRev = parsed?.gate_revision;
    if (typeof gateRev === "number" && Number.isSafeInteger(gateRev) && gateRev >= 1) out.gateRevision = gateRev;
    const reconciliation = readPlanCrossCheckReconciliation(parsed);
    if (res.status === 200 && reconciliation !== undefined &&
        (out.status !== "awaiting_approval" || reconciliation.gateRevision > 0))
      out.reconciliation = reconciliation;
    MaintenanceBudget.current()?.check();
    return out;
  } catch {
    MaintenanceBudget.current()?.check();
    return {};
  }
}

/**
 * The generic strict-decode signal (PRD #1391 D9): a 400 whose body is the api's
 * generic `invalid request body` answer — what a rolled-back api returns when it
 * strict-decodes an unknown field (a negotiated wire extension it no longer knows).
 * Keyed ONLY on that body, so the dedicated unstorable-message 400 (a DIFFERENT
 * body/reason from the messages route) and the invalid-message 400 never match — they
 * must propagate so the batcher's bisection still runs. A typed code is preferred if
 * the api gains one; until then the body string is the discriminator the PRD names.
 */
export function isStrictDecodeError(err: unknown): boolean {
  return err instanceof RequestError && err.status === 400 && /invalid request body/i.test(err.body);
}

/** Retryable HTTP status: any 5xx (incl. 529 overloaded), 408 or 429; permanent otherwise.
 * Shared by `isTransient` and the executor's provider-transient classifier (issue #1401). */
export function isTransientStatus(status: number): boolean {
  return status >= 500 || status === 408 || status === 429;
}

/** Retryable: transport failures, 5xx, and 408/429; permanent otherwise (including a malformed
 *  2xx pr-description response, {@link PrDescriptionMalformedResponse}). */
export function isTransient(err: unknown): boolean {
  // A malformed 2xx pr-description body: the api answered, so retrying could re-apply a write.
  // Issue #5162: a refused terminal report is final, and it is what a dispatch guard throws to stop a send.
  if (err instanceof PrDescriptionMalformedResponse || err instanceof ResponseBodyOverflowError ||
      err instanceof MemorySettlementResponseError || err instanceof EvalOutputGuardError ||
      err instanceof TerminalReportUnresolvedError || err instanceof UnjournaledSelectionVeto ||
      err instanceof TerminalAckUnreadableError) return false;
  if (err instanceof RequestError) {
    return isTransientStatus(err.status);
  }
  // Network error / timeout (AbortError) / non-HTTP failure.
  return true;
}

/** Sleep through an injected or real timer without letting a durability-boundary
 * cancellation strand reportState in its retry backoff. */
function abortableSleep(
  sleeper: (ms: number) => Promise<void>,
  ms: number,
  signal: AbortSignal | undefined,
): Promise<void> {
  if (!signal) return sleeper(ms);
  signal.throwIfAborted();
  return new Promise<void>((resolve, reject) => {
    const onAbort = (): void => {
      signal.removeEventListener("abort", onAbort);
      reject(signal.reason);
    };
    signal.addEventListener("abort", onAbort, { once: true });
    sleeper(ms).then(
      () => {
        signal.removeEventListener("abort", onAbort);
        resolve();
      },
      (error: unknown) => {
        signal.removeEventListener("abort", onAbort);
        reject(error);
      },
    );
  });
}

function completionSHA(value: unknown): value is string {
  return typeof value === "string" && /^[0-9a-f]{40}$/.test(value);
}
function completionPositiveInteger(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value > 0;
}
function completionForgeType(value: unknown): value is CompletedPublicationReceipt["forge_type"] {
  return value === "gitlab" || value === "forgejo" || value === "github";
}
// Worker names are provenance labels; authoritative custody comparisons use worker UUIDs.
function maintenanceProvenanceLabel(value: unknown): value is string {
  return typeof value === "string" && value.length <= 2048 && value.trim().length > 0 &&
    !/[\p{Cc}\p{Cf}]/u.test(value) && Buffer.byteLength(value, "utf8") <= 2048;
}
function completionSafeIdentifier(value: unknown): value is string {
  return typeof value === "string" && value.length > 0 && value.length <= 2048 &&
    value.trim() === value && !/[\p{Cc}\p{Cf} ]/u.test(value);
}
function decodeCompletedPublicationReason(value: unknown): CompletedPublicationReason | undefined {
  switch (value) {
    case "completion_identity_missing": case "not_completed": case "identity_changed":
    case "mr_missing": case "branch_missing": case "branch_mismatch": case "head_mismatch":
    case "not_ancestor": case "ancestry_unknown": case "forge_timeout":
    case "terminal_preservation_pending": case "terminal_preservation_refused": return value;
    default: return undefined;
  }
}

const TERMINAL_PRESERVATION_TIMEOUT_MS = 330_000;
const TERMINAL_PRESERVATION_RESPONSE_MAX_BYTES = 16 * 1024;
const TERMINAL_WIRE_ONLY_REASONS: ReadonlySet<string> =
  new Set(["busy", "stale_claim", "missing_claim_generation", "invalid_request"]);
// Reasons the worker may retry as is; they are publish_unknown, never a refusal of the work.
const TERMINAL_RETRYABLE_REASONS: ReadonlySet<string> =
  new Set(["busy", "forge_unavailable", "publication_in_flight", "authority_changed"]);
// The statuses writeTerminalError (api handler) pairs with each reason; anything else is a contradiction.
const TERMINAL_422_REASONS: ReadonlySet<string> = new Set(["unsupported", "manifest_invalid", "pack_invalid",
  "tip_missing", "not_descendant", "root_unreachable", "tree_mismatch", "walk_too_large"]);
function terminalReasonStatus(reason: TerminalWireReason): number {
  if (TERMINAL_422_REASONS.has(reason)) return 422;
  switch (reason) {
    case "pack_too_large": return 413;
    case "forge_unavailable": return 503;
    case "busy": return 429;
    case "invalid_request": return 400;
    default: return 409;
  }
}
function terminalWireReason(value: string): TerminalWireReason | undefined {
  return TERMINAL_REASONS.find(r => r === value) ??
    (TERMINAL_WIRE_ONLY_REASONS.has(value) ? value as TerminalWireReason : undefined);
}
// The run_terminal_contributions.disposition CHECK (migration 00449) and its pairing with state.
const TERMINAL_RESPONSE_DISPOSITIONS: readonly TerminalResponseDisposition[] =
  ["preserved", "closed_issue_abandoned", "closed_pr_abandoned"];
// The refusal_reason CHECK: the only reasons a 200 can carry, and only on a refused state.
const TERMINAL_STORED_REFUSAL_REASONS: ReadonlySet<string> =
  new Set(["create_refused", "update_refused", "foreign_tip", "send_suppressed"]);
const TERMINAL_RESPONSE_KEYS: ReadonlySet<string> = new Set([
  "preservation_id", "contribution_id", "ref", "tip", "state", "preservation_state", "disposition", "reason",
]);

/** Outcome of {@link WorkerClient.publishTerminalPreservation}. Only `final` means the work is on the forge
 *  (`published`) or the server durably recorded it as abandoned (`recorded`); everything ambiguous is `unknown`. */
export type TerminalPreservationResult =
  | { kind: "final"; outcome: "published" | "recorded"; response: TerminalPreservationResponse }
  | { kind: "refused"; reason: TerminalWireReason; httpStatus: number }
  | { kind: "unknown"; cause: "malformed_response" | "transport" | "aborted" | "http_status" | "not_final"; httpStatus?: number }
  | { kind: "unknown"; cause: "retryable"; reason: TerminalWireReason; httpStatus: number };

/** Strict decode of the 200 body; undefined on any defect (unknown field, state, reason, bad tip or ref). */
// The run_terminal_preservations state CHECK (migration 00448): a value outside it is malformed.
const TERMINAL_PRESERVATION_STATES: ReadonlySet<string> = new Set(
  ["bound", "publishing", "live", "retiring", "deleted", "abandoned", "not_published"]);
function decodeTerminalPreservationResponse(value: unknown, runId: string): TerminalPreservationResponse | undefined {
  if (!isRecord(value) || Object.keys(value).some(k => !TERMINAL_RESPONSE_KEYS.has(k))) return undefined;
  const str = (k: string) => typeof value[k] === "string" && (value[k] as string).length > 0 ? value[k] as string : undefined;
  const state = TERMINAL_CONTRIBUTION_STATES.find(s => s === value.state);
  const reason = value.reason === undefined ? undefined : TERMINAL_REASONS.find(r => r === value.reason);
  if (!state || (value.reason !== undefined && !reason) || typeof value.tip !== "string" || !/^[0-9a-f]{40}$/.test(value.tip)) return undefined;
  if (value.ref !== `refs/uzi-terminal/${runId}`) return undefined;
  const disposition = TERMINAL_RESPONSE_DISPOSITIONS.find(d => d === value.disposition);
  // recorded <=> an abandonment disposition (run_terminal_contributions_recorded_check).
  if (!disposition || (state === "recorded") !== (disposition !== "preserved")) return undefined;
  // A reason belongs to a refused state and is one of the stored refusal reasons.
  if (reason !== undefined && (state !== "refused" || !TERMINAL_STORED_REFUSAL_REASONS.has(reason))) return undefined;
  const preservation_id = str("preservation_id"), contribution_id = str("contribution_id"),
    preservation_state = str("preservation_state");
  if (!preservation_id || !contribution_id || !preservation_state ||
      !TERMINAL_PRESERVATION_STATES.has(preservation_state)) return undefined;
  return { preservation_id, contribution_id, ref: value.ref, tip: value.tip as string, state,
    preservation_state, disposition, ...(reason ? { reason } : {}) };
}

const TERMINAL_REJECTION_RESPONSE_MAX_BYTES = 128 * 1024;
function terminalResponseError(): Error { return new Error("invalid terminal rejection response"); }
function terminalUUID(value: unknown): value is string {
  return typeof value === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value);
}
function terminalGeneration(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}
function terminalObject(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw terminalResponseError();
  return value as Record<string, unknown>;
}

/** Count actual streamed bytes, including whitespace, before decoding any JSON.
 * Each read is deadline/abort bound; EOF or 128 KiB+1 observed bytes ends the loop.
 * Oversize and HTTP errors never use Response.text or retain raw error bodies. */
async function readTerminalRejectionBody(res: Response, signal: AbortSignal): Promise<string> {
  try {
    if (!res.body) throw terminalResponseError();
    const reader = res.body.getReader();
    const parts: Uint8Array[] = [];
    let total = 0;
    const owned = ownedResponses.get(res);
    owned?.adopt(reader);
    const cancel = () => owned?.cancel() ?? reader.cancel().catch(() => undefined);
    const onAbort = () => { void cancel(); };
    signal.addEventListener("abort", onAbort, { once: true });
    try {
      while (true) {
        signal.throwIfAborted();
        const { done, value } = await reader.read();
        signal.throwIfAborted();
        if (done) break;
        if (!value.byteLength) continue;
        if (value.byteLength > TERMINAL_REJECTION_RESPONSE_MAX_BYTES - total) throw terminalResponseError();
        total += value.byteLength;
        parts.push(value);
      }
      return new TextDecoder("utf-8", { fatal: true }).decode(Buffer.concat(parts, total));
    } catch (err) {
      // Owned responses join the cached cancellation; other callers keep best-effort cleanup.
      if (owned) await owned.finish();
      else void cancel();
      throw err;
    } finally {
      signal.removeEventListener("abort", onAbort);
      if (owned) await owned.finish();
      else reader.releaseLock();
    }
  } catch (error) {
    const owned = ownedResponses.get(res);
    if (owned) await owned.finish();
    throw error;
  }
}

/** Validate saved proof shape without admitting it to the state-report receipt registry. */
export function validExactClosedProof(value: Record<string, unknown>): boolean {
  const f = value.final_receipt;
  if (value.state === "discarded") {
    // This typed policy outcome is issued only for an immutable server-side binding.
    // It suppresses preservation; any retained FINAL is not admitted as a new ACK.
    if (value.release_evidence === "merged_predecessor_discard") return f === undefined || isRecord(f);
    return value.release_evidence === "owner_discard" && f === undefined && value.completed_publication_receipt === undefined;
  }
  if (!isRecord(f) || (f.kind !== "completed_publication" && value.completed_publication_receipt !== undefined)) return false;
  const noCapture = f.capture_id === undefined;
  const noPublication = f.publication_id === undefined;
  const digest = typeof f.coverage_digest === "string" && /^[0-9a-f]{64}$/.test(f.coverage_digest);
  switch (f.kind) {
    case "held_publication":
      return value.release_evidence === f.kind && noCapture && terminalUUID(f.publication_id) &&
        typeof f.source_sha === "string" && /^[0-9a-f]{40}([0-9a-f]{24})?$/.test(f.source_sha) && digest;
    case "archive":
      return (value.release_evidence === f.kind || value.release_evidence === "prerequisite_closure") && noPublication && terminalUUID(f.capture_id) && typeof f.source_sha === "string" && /^[0-9a-fA-F]{4,64}$/.test(f.source_sha) && digest;
    case "settled":
      return ["publication", "forge_no_output"].includes(String(value.release_evidence)) && noCapture && noPublication &&
        f.source_sha === undefined && f.coverage_digest === "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
    case "no_adopted_source":
      return value.release_evidence === f.kind && noCapture && noPublication && f.source_sha === undefined && f.coverage_digest === "";
    case "completed_publication": {
      const receipt = value.completed_publication_receipt;
      if (value.release_evidence !== f.kind || !noCapture || !noPublication || f.source_sha !== undefined || f.coverage_digest !== "" || !isRecord(receipt) ||
          receipt.hold_id !== value.hold_id || receipt.run_id !== value.run_id || receipt.repo_id !== value.repo_id ||
          receipt.worker_id !== value.original_worker_id || receipt.generation !== value.generation ||
          !completionSHA(receipt.final_head) || !completionSHA(receipt.observed_branch_head) ||
          !terminalUUID(receipt.owner_id) || !terminalUUID(receipt.connection_id) ||
          !completionPositiveInteger(receipt.project_id) || !completionPositiveInteger(receipt.mr_iid) ||
          !completionForgeType(receipt.forge_type) || !completionSafeIdentifier(receipt.branch) ||
          !completionSafeIdentifier(receipt.base_url)) return false;
      try {
        const url = new URL(receipt.base_url as string);
        return url.protocol === "https:" && !url.username && !url.password && !url.search && !url.hash;
      } catch { return false; }
    }
    default: return false;
  }
}
