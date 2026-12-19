// Worker↔API wire contract (PRD #4 §Worker protocol).
//
// These shapes are pinned against the M1 server, not assumed: the claim payload
// was reconciled in f74bf6a (structured agents[], tokenless clone_url), and the
// /state body's `status` key matches M1's reconciled JSON tag. Field names
// follow the DB column names (PRD #4 §Schema) and snake_case JSON, matching the
// Go server's conventions; `config` timeouts are in *seconds*
// (run_timeout_seconds / idle_timeout_seconds), matching M1's claim.go. See the
// PRD #4 Decision Log for the reconciliation history.

import type { EffortLevel } from "@anthropic-ai/claude-agent-sdk";
// Type-only (erased at runtime): the sanitized-fields class lives beside the decoders that mint it.
import type { SanitizedPrDescriptionFields } from "./client.js";
import type { SemanticGateAck } from "./semantic-gate-wire.js";
import type { HarnessEffort, ProviderModelEffort } from "./harness.js";

/** All worker endpoints live under this prefix and take a Bearer join token. */
export const WORKER_API_PREFIX = "/api/worker";

/** Why a hold was entered. "refused" is the only cause of a `refused` detail; every other cause is a
 *  metadata-free `resume_rejected` re-hold. fresh_start_uncertain re-holds a claim whose earlier one-claim
 *  Fresh authorization was consumed without confirming a new conversation. */
export const POLICY_HOLD_CAUSES = ["refused", "attempt_path", "saved_work_missing", "session_missing",
  "transcript_unknown", "provider_resume_rejected", "pending_conversion", "fresh_start_uncertain"] as const;
export type PolicyHoldCause = typeof POLICY_HOLD_CAUSES[number];
export interface PolicyHoldRequest {
  outcome_id: string;
  source_generation: number;
  claim_generation: number;
  detail: "refused" | "resume_rejected";
  cause: PolicyHoldCause;
  continuation_mode: "same_conversation" | "fresh_from_saved_work";
  tag?: "cyberPolicy" | "misalignmentPolicyViolation";
  phase?: "planning" | "implementation";
  correlation_id?: string;
  session_id?: string;
  head?: string;
  published: boolean;
  checkpoint_contains_latest?: boolean;
}
export interface PolicyHoldReply {
  disposition: "applied" | "already_applied" | "resolved_newer_policy" | "pending" | "terminal";
  outcome_id: string;
  source_generation: number;
  observed_status?: string;
  hold_reason?: string;
  observed_generation?: number;
  applying_generation?: number;
  reason?: string;
}
export const POLICY_HOLD_MAX_BYTES = 17 * 1024;
const policyGeneration = (v: unknown): v is number => Number.isSafeInteger(v) && (v as number) > 0;
const policyObject = (v: unknown): v is Record<string, unknown> =>
  v !== null && typeof v === "object" && !Array.isArray(v);
const policyKeys = new Set(["outcome_id", "source_generation", "claim_generation", "detail", "cause", "continuation_mode",
  "tag", "phase", "correlation_id", "session_id", "head", "published", "checkpoint_contains_latest"]);
export function validatePolicyHoldRequest(value: unknown): PolicyHoldRequest {
  const invalid = () => { throw new Error("invalid policy hold request"); };
  if (!policyObject(value) || Object.keys(value).some(k => !policyKeys.has(k))) return invalid();
  // Validate the same own enumerable fields that can cross JSON. Inherited
  // identities and serialization hooks cannot complete a closed request.
  const v: Record<string, unknown> = Object.fromEntries(Object.entries(value));
  if (typeof v.outcome_id !== "string" || !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?![\s\S])/.test(v.outcome_id) ||
      v.outcome_id === "00000000-0000-0000-0000-000000000000" ||
      !policyGeneration(v.source_generation) || !policyGeneration(v.claim_generation) || v.claim_generation < v.source_generation ||
      !["refused", "resume_rejected"].includes(v.detail as string) ||
      !["same_conversation", "fresh_from_saved_work"].includes(v.continuation_mode as string) || typeof v.published !== "boolean") return invalid();
  // cause is required: "refused" exactly when detail is refused; any other cause is a resume_rejected re-hold.
  if (typeof v.cause !== "string" || !(POLICY_HOLD_CAUSES as readonly string[]).includes(v.cause) ||
      (v.cause === "refused") !== (v.detail === "refused")) return invalid();
  if (v.detail === "refused" && (v.tag === undefined || v.phase === undefined || v.correlation_id === undefined)) return invalid();
  if (v.tag !== undefined && v.tag !== "cyberPolicy" && v.tag !== "misalignmentPolicyViolation") return invalid();
  if (v.phase !== undefined && v.phase !== "planning" && v.phase !== "implementation") return invalid();
  if (v.correlation_id !== undefined && (typeof v.correlation_id !== "string" ||
      !/^pr-[0-9a-f]{32}-[1-9][0-9]{0,15}(?![\s\S])/.test(v.correlation_id) ||
      !policyGeneration(Number(v.correlation_id.slice(36))))) return invalid();
  if (v.session_id !== undefined && (typeof v.session_id !== "string" || v.session_id.length > 1024 ||
      Buffer.byteLength(v.session_id) > 1024 || v.session_id.includes("\0") || Buffer.from(v.session_id, "utf8").toString("utf8") !== v.session_id)) return invalid();
  if (v.head !== undefined && (typeof v.head !== "string" || (v.head !== "" && !/^(?:[0-9a-f]{40}|[0-9a-f]{64})(?![\s\S])/.test(v.head)))) return invalid();
  if (v.checkpoint_contains_latest !== undefined && typeof v.checkpoint_contains_latest !== "boolean") return invalid();
  if (v.checkpoint_contains_latest === true && v.published !== true) return invalid();
  if ((v.published || v.checkpoint_contains_latest) && !v.head) return invalid();
  if (Buffer.byteLength(JSON.stringify(v)) > POLICY_HOLD_MAX_BYTES) return invalid();
  return JSON.parse(JSON.stringify(v)) as PolicyHoldRequest;
}
export function decodePolicyHoldReply(value: unknown, request: PolicyHoldRequest): PolicyHoldReply {
  const invalid = () => { throw new Error("invalid policy hold receipt"); };
  if (!policyObject(value)) return invalid();
  const v = value;
  if (Object.keys(v).some(k => !["disposition", "outcome_id", "source_generation", "observed_status",
    "hold_reason", "observed_generation", "applying_generation", "reason"].includes(k)) ||
      v.outcome_id !== request.outcome_id || v.source_generation !== request.source_generation ||
      !["applied", "already_applied", "resolved_newer_policy", "pending", "terminal"].includes(v.disposition as string)) return invalid();
  if (v.observed_status !== undefined && !["queued", "claimed", "running", "awaiting_approval", "awaiting_input", "limit_wait", "completed", "failed", "cancelled", "awaiting_followup", "pool_wait", "paused", "recovery_wait"].includes(v.observed_status as string)) return invalid();
  for (const k of ["observed_generation", "applying_generation"]) if (v[k] !== undefined && !policyGeneration(v[k])) return invalid();
  for (const k of ["reason", "hold_reason"]) if (v[k] !== undefined && (typeof v[k] !== "string" || v[k].length > 256)) return invalid();
  if (v.disposition !== "pending" && (!policyGeneration(v.observed_generation) || v.observed_status === undefined)) return invalid();
  if (v.disposition === "applied" && (v.observed_status !== "paused" || v.hold_reason !== "codex_policy_hold" ||
      v.observed_generation !== request.claim_generation)) return invalid();
  if (v.disposition === "resolved_newer_policy" && (!policyGeneration(v.applying_generation) ||
      v.applying_generation <= request.source_generation || v.applying_generation > (v.observed_generation as number))) return invalid();
  if (v.disposition === "terminal" && !["completed", "failed", "cancelled"].includes(v.observed_status as string)) return invalid();
  return v as unknown as PolicyHoldReply;
}

/** Worker-observed proof that a preserve-only claim's recovered clone contains the required head.
 *  A record enables a later server-side supersede only; it never clears the requirement. */
export interface PolicyRecoveryVerifiedRequest {
  claim_generation: number;
  required_head: string;
}
export interface PolicyRecoveryVerifiedReply {
  disposition: "recorded" | "pending" | "refused";
  reason?: string;
}
export const POLICY_RECOVERY_VERIFIED_MAX_BYTES = 4 * 1024;
/** Lowercase 40- or 64-hex object id, the only shape policy_expected_head / required_head may take. */
function isPolicyHeadId(value: unknown): value is string {
  return typeof value === "string" && /^(?:[0-9a-f]{40}|[0-9a-f]{64})(?![\s\S])/.test(value);
}
export function validatePolicyRecoveryVerifiedRequest(value: unknown): PolicyRecoveryVerifiedRequest {
  const invalid = () => { throw new Error("invalid policy recovery verification request"); };
  if (!policyObject(value) || Object.keys(value).some(k => k !== "claim_generation" && k !== "required_head")) return invalid();
  if (!policyGeneration(value.claim_generation) || !isPolicyHeadId(value.required_head)) return invalid();
  return { claim_generation: value.claim_generation, required_head: value.required_head };
}
export function decodePolicyRecoveryVerifiedReply(value: unknown): PolicyRecoveryVerifiedReply {
  const invalid = () => { throw new Error("invalid policy recovery verification reply"); };
  if (!policyObject(value) || Object.keys(value).some(k => k !== "disposition" && k !== "reason")) return invalid();
  if (!["recorded", "pending", "refused"].includes(value.disposition as string)) return invalid();
  if (value.reason !== undefined && (typeof value.reason !== "string" || value.reason.length > 256)) return invalid();
  return value as unknown as PolicyRecoveryVerifiedReply;
}

/** Normalizes the preserve-only claim fields in place. A present but non-boolean `policy_preserve_only`
 *  is treated as true (fail closed: the claim may only continue the earlier conversation). `policy_expected_head` is kept only when it is a lowercase 40/64-hex id; a PRESENT but
 *  invalid head is replaced by "" so a preserve-only claim reads it as missing saved work rather than
 *  as a degraded capture that carries no requirement. */
export function normalizePolicyPreserveClaim(claim: Record<string, unknown>): void {
  if (claim.policy_resume_context_pending !== undefined && typeof claim.policy_resume_context_pending !== "boolean")
    claim.policy_resume_context_pending = true; // keep context on a malformed marker; grants no authority
  // This marker grants no execution authority. A malformed present value keeps the input barrier.
  if (claim.policy_resume_inputs_pending !== undefined && typeof claim.policy_resume_inputs_pending !== "boolean")
    claim.policy_resume_inputs_pending = true;
  if (claim.policy_preserve_only !== undefined && typeof claim.policy_preserve_only !== "boolean")
    claim.policy_preserve_only = true;
  // The one-claim Fresh grant fails closed: anything but the literal boolean true is dropped, so a
  // malformed value never lets a claim start a new conversation. The unconfirmed marker fails the other
  // way: a present non-boolean value under a preserve-only claim reads as true (re-hold).
  if (claim.policy_fresh_session !== undefined && claim.policy_fresh_session !== true) delete claim.policy_fresh_session;
  if (claim.policy_fresh_unconfirmed !== undefined && typeof claim.policy_fresh_unconfirmed !== "boolean")
    claim.policy_fresh_unconfirmed = claim.policy_preserve_only === true;
  if (claim.policy_expected_head !== undefined && !isPolicyHeadId(claim.policy_expected_head))
    claim.policy_expected_head = "";
  if (claim.policy_saved_work_head !== undefined && !isPolicyHeadId(claim.policy_saved_work_head))
    claim.policy_saved_work_head = "";
}

/** Compile-time two-way tie between the SDK's EffortLevel and HARNESS_EFFORTS: this line fails
 *  to typecheck when either side drifts. */
const effortSetsAligned: [EffortLevel] extends [HarnessEffort]
  ? [HarnessEffort] extends [EffortLevel] ? true : never
  : never = true;
void effortSetsAligned;

/** Fresh, worker-only authority for one refresh candidate. */
export interface PublicationContextRequest {
  claim_generation: number;
  branch: string;
  candidate_head: string;
}
export interface SourcePublicationIdentity {
  version: 1;
  claim_generation: number;
  branch: string;
  mr_iid: number;
  published_head: string;
  intent: "closing" | "non_closing";
  reported_non_closing: boolean;
}
export interface PublicationContextBinding extends PublicationContextRequest {
  run_id: string;
  mr_iid: number;
  source_run_id: string;
  source_publication: SourcePublicationIdentity | null;
  issue_iid: number | null;
  intent: "closing" | "non_closing" | "not_applicable";
}
export type PublicationContextResponse =
  | { version: 1; status: "unknown"; reason: string }
  | { version: 1; status: "resolved" | "not_applicable"; binding: PublicationContextBinding };

/** Non-terminal + terminal run states the worker reports via /state. */
export type RunState =
  | "running"
  | "awaiting_approval"
  /** PRD #88: parked on a clarification question. The state report MUST carry
   *  open_question_id; the api rejects it otherwise, because a park with no question
   *  identity can never satisfy SetRunRunning's resume guard. */
  | "awaiting_input"
  /** PRD #517 M3: an INTERACTIVE task run parked after a clean signal_done, waiting for the
   *  next follow-up. The server admits awaiting_followup only for kind==task && interactive
   *  (SetState guard), and admits the awaiting_followup→running wake only once a follow_up
   *  input has been consumed (SetRunRunning guard) — the worker satisfies that by obtaining
   *  the follow-up through the normal poll/consume path before it reports running. */
  | "awaiting_followup"
  | "limit_wait"
  /** issue #1197 (D-RC2c): a non-terminal, resumable park entered when a POSITIVELY-empty
   *  SDK turn (0 turns, no model activity) persists after bounded in-process retries. The
   *  server stamps a promotable, capped-backoff retry_not_before; the run auto-promotes
   *  until it recovers or the owner cancels. The worker reports it ONLY after it has
   *  captured AND positively verified the local restore point (handleRecoveryExhausted),
   *  so a reseed can never wipe the un-verified work. No checkpoint/session is deleted. */
  | "recovery_wait"
  /** PRD #1190 M2: the owner-requested park. The worker REPORTS `paused` after it has
   *  published a checkpoint to origin (Decision 8); the server's SetRunPaused keys off the
   *  RETURNED status being literally "paused" (the same ack contract as limit_wait). A
   *  non-terminal wait like limit_wait: it never enters TERMINAL_RUN_STATUSES, and the run's
   *  HOME is preserved for resume. Distinct from limit_wait because a pause spends no budget
   *  and resumes only on demand (Decision 1). */
  | "paused"
  /** PRD #1190 M2: NOT a status transition — a worker REPORT that the checkpoint for a
   *  pending pause could not be published, so the run does NOT park (Decision 8). The server
   *  intercepts it BEFORE the status switch, clears the pending-pause request, keeps the run
   *  `running`, and the worker CONTINUES the run. The human-readable reason rides the worker's
   *  own `pause_failed` feed message, not this report. */
  | "pause_failed"
  /** PRD #1247 M5b: the worker's held-state credential-switch RELEASE report. A capability worker
   *  acknowledges a requested switch by releasing its claim — reported as `{status:
   *  "credential_switch", claim_generation}` — so the server's fence can hand the run to a fresh
   *  flight. Reported by enterCredentialSwitch's release path (runner.ts). */
  | "credential_switch"
  /** PRD #1247 M5b: the worker's held-state credential-switch GIVE-UP report — `{status:
   *  "credential_switch_failed", claim_generation}`, sent when the worker cannot complete the
   *  release. Reported by enterCredentialSwitch's give-up path (runner.ts); the server clears the
   *  pending switch stamp on it. */
  | "credential_switch_failed"
  /** issue #3181: a retained successor could not prove its run processes stopped before a
   *  credential switch. Reported with `claim_generation` and the current `register_nonce` (the
   *  client stamps it); the server pauses the run (hold_reason credential_switch_settling) and
   *  keeps it from resuming until the worker acknowledges below. Requires the
   *  `credential_switch_hold` feature. */
  | "credential_switch_held"
  /** issue #3181: the worker's acknowledgement that the held flight's owned operations have
   *  joined (hold_reason credential_switch_unsettled). Same fences as the hold report. */
  | "credential_switch_hold_settled"
  /** Issue #4201: an in-place apply whose outcome the worker could not determine after proven
   *  quiescence (`{status:"credential_switch_uncertain", claim_generation, register_nonce, op_id}`,
   *  feature credential_switch_apply_v1). The server parks the run as a plain owner pause
   *  (hold_reason NULL), custody kept; the worker starts neither token. */
  | "credential_switch_uncertain"
  /** Issue #3985: a plan cross-check run whose lead asked a clarification after a HUMAN
   *  revise_plan verdict has the owner's answer; the run returns to awaiting_approval with the
   *  revise still pending (an answer is never plan approval). Carries `clarification_settlement`
   *  and `claim_generation`; requires the `clarification_revision_settlement_v1` feature. */
  | "clarification_settled"
  /** Issue #4479: an interactive task run whose follow-up wait ended idle or stopped asks the
   *  server to move it from awaiting_followup back to running before the worker finalizes.
   *  Carries `claim_generation` and `followup_park_seq` (echoed from the park ACK); requires the
   *  `followup_finalize_admission_v1` feature. */
  | "followup_finalize"
  /** Issue #5068: an ordinary plan gate's approval timer expired. Carries `claim_generation`,
   *  `messages_through_seq` and `plan_approval_expiry`; requires the `plan_approval_expiry_v1`
   *  feature. The server ends the run `cancelled` (terminal_outcome `plan_expiry`) unless an owner
   *  verdict won the race. */
  | "plan_approval_expired"
  | "completed"
  | "failed";

// TERMINAL_STATES lived here and was DELETED (PRD #35). A repo-wide grep found
// exactly one line — its own definition. No reader anywhere, not even in this file,
// and `noUnusedLocals` could never flag it because it was exported.
//
// PRD #35 first added a warning comment telling a future editor not to put
// `limit_wait` in the Set. That comment's own reasoning is the argument for this
// deletion: adding a member was type-legal and nothing would have failed, so the Set
// could not enforce anything. Leaving it would have left a no-op looking like a
// guardrail, which is worse than either having it or not.
//
// WHERE THE DISTINCTION IS ACTUALLY ENFORCED — corrected, because the first version
// of this note named three places and two of them do not enforce terminality at all:
// the `RunState` union above is the reportable DOMAIN (every status a worker may
// send, terminal or not), and the server's status CHECK is likewise a domain
// constraint over every run status. Neither says anything about which are terminal.
// (Counts are deliberately not quoted here — the union and the server CHECK both grow
// as parks are added, e.g. recovery_wait in issue #1197, and a hardcoded tally rots.)
//
// The one that matters, and that the first version omitted, is
// **`TERMINAL_RUN_STATUSES` in `home-reclaim.ts`** — same package, the only live
// terminal set in the agent, and the one whose modification breaks PRD #35. Adding
// `limit_wait` there makes the stranded-HOME sweep delete a PARKED run's SDK
// transcript, which is the ~170 MB the whole resume depends on. The warning this
// deleted Set used to carry now lives there, where it has teeth: unlike here, that
// change has a destructive consequence AND a test that catches it.
//
// `uzicli`'s `terminalRunStatuses` is genuinely a terminal set, but it lives in
// another service and gates whether `uzi run logs --follow` stops polling.
//
// If a consumer for a Set like this ever appears here, add it back with that
// consumer — not before.

/** run_messages.kind (PRD #4 §Schema; PRD #39 adds user_message + proposal; PRD #41
 *  adds plan_feedback + plan_revising — the DB column carries no CHECK, so these need
 *  no migration, Decision 8/D12). */
export type MessageKind =
  | "text"
  | "thinking"
  | "tool_use"
  | "tool_result"
  | "status"
  | "error"
  | "user_message"
  | "plan"
  | "proposal"
  /** PRD #191 M5: a start_run REQUEST card (payload `{ repo_path, issue_iid, title }`).
   *  Like `proposal` it is human-gated — the model emits the card, only the user's
   *  Start click actually queues the run (through their own connection). */
  | "run_request"
  /** PRD #322 M1: a cancel_run REQUEST card (payload `{ run_id }`). Like `run_request`
   *  it is human-gated — the model emits the card, only the user's Cancel click actually
   *  cancels the run (through their own connection); run_id is re-resolved server-side. */
  | "cancel_request"
  /** PRD #322 M3: a steer_run REQUEST card (payload `{ run_id, message }`). Like
   *  `cancel_request` it is human-gated — the model emits the card with a PROPOSED
   *  follow-up, only the user's Send click (after they edit the message) delivers it
   *  (through their own connection); run_id is re-resolved server-side. */
  | "steer_request"
  /** PRD #333 M2: an INCIDENTAL FINDING card the run-lane `report_incidental_issue`
   *  tool emits (payload `{ id, title, location, confidence?, labels }`). The finding
   *  is already persisted server-side (the api derived user/repo from the run and
   *  returned the id the card carries); the card is a non-blocking side note — the
   *  human files or dismisses it later from the backlog. All fields are model-authored
   *  from attacker-influenceable repo content: escaped sinks only (web M7). */
  | "finding"
  /** PRD #2603: a worker-written one-sentence "Now" summary of the active milestone plus the
   *  usage of the small-model call that wrote it. Payload `{ text, milestone_id, model_usage }`.
   *  An EMPTY `text` is a usage-only note (the text was discarded but the call's spend still
   *  counts) or a "clear" note (the setting went off); every reader ignores empty notes. The
   *  payload never carries `event` or `usage` keys: the usage readers would take them for a
   *  result frame or count the usage twice. */
  | "progress_note"
  /** Issue #2686: the model usage of one worker-side summary pass (the intent, plan or PR
   *  description generation). Payload `{ pass: "intent" | "plan" | "pr_description",
   *  model_usage }` with `model_usage` an AdviceUsageSnapshot. Emitted at most once per pass
   *  and only when usage was observed; accounting only, no reader renders it. The payload
   *  never carries `event` or `usage` keys: the usage readers would take them for a result
   *  frame or count the usage twice. */
  | "summary_usage"
  /** Revision feedback at the approval gate: human payload `{ feedback: string }`;
   *  automatic advice adds `{ automatic: true, cross_check_round: number }` and
   *  carries no human input receipt. Echoed so the revision is auditable. */
  | "plan_feedback"
  /** The lead is revising the plan: human payload `{ round: number }`;
   *  automatic payload `{ automatic: true, cross_check_round: number }` uses the
   *  checked round independently of the human counter. The UI derives its
   *  "revising" gate state from this. */
  | "plan_revising"
  /** PRD #88: the lead is asking the human a question and the run is parking.
   *  Payload is a QuestionPayload. Emitted BEFORE the awaiting_input state report,
   *  so the question is durable before any surface learns the run parked — and so a
   *  resumed worker can recover it. Every string in it is model-authored from
   *  attacker-influenceable repo/issue content: escaped sinks only. */
  | "question"
  /** PRD #88: the answer that resolved a question (payload `{ question_id, answers }`),
   *  echoed to the feed so the round-trip is auditable, mirroring plan_feedback. */
  | "answer"
  /** PRD #35 Decision 10: the run is being PARKED until the provider's usage
   *  window reopens. Payload `{ rate_limit_type?: string, resets_at?: string }` —
   *  both OMITTED rather than null when unknown, so "unknown" has one shape.
   *
   *  Structured rather than a `status` line with the facts baked into prose, and the
   *  reason is not tidiness: the renderer must map `rate_limit_type` through a
   *  known-value lookup with a neutral fallback, because a feed payload is
   *  WORKER-AUTHORED and the server's enum allowlist never reaches it. A value
   *  interpolated into a sentence cannot be mapped without re-parsing the sentence,
   *  and re-parsing worker text to decide how to render it is worse than the bare
   *  string we had.
   *
   *  Decision 10 also lists an `attempt` key. It is deliberately NOT emitted — see
   *  RunRunner.handleLimitReached; the worker cannot know it, and the run row's
   *  authoritative `limit_wait_count` is already on the DTO. */
  | "limit_wait"
  /** PRD #35 Decision 8: the run hit a usage limit and is NOT waiting for it — an
   *  opted-out run, or one whose park the server declined. Same payload as
   *  `limit_wait`. The two are distinct kinds because they mean opposite things to a
   *  reader: one says "this will resume", the other says "this is over". */
  | "limit_hit"
  /** PRD #634 M4: the worker's acknowledgement that it acted on an operator scope
   *  directive (payload `{ text, directive: "scope", ceiling, completed }`), so the
   *  operator sees a directive was applied without parsing run state. A free-form
   *  run_messages kind (the column carries no DB CHECK; the message-ingest route
   *  accepts any non-empty kind), reusing the plan_feedback emit machinery. */
  | "steer_ack"
  /** The run PARKED after its checkpoint published and the server ACKed `paused`.
   *  Best-effort delivery follows recovery pin and inventory handling. Payload
   *  `{ completed: number, total?: number, origin?: "lead_park" | "owner" }` carries the milestone
   *  position and optional display-only source, never pause authority or persistence state.
   *  A free-form run_messages kind (the column carries no DB CHECK). */
  | "paused"
  /** PRD #1190 M2: a pending pause could NOT park because its checkpoint failed to publish
   *  (Decision 8). Emitted by the runner instead of `paused`; the run stays running. Payload
   *  `{ text: string }` — the human-readable reason, WORKER-authored (the server carries none
   *  on the pause_failed report). A free-form run_messages kind. */
  | "pause_failed"
  /** Issue #4201: the worker's own feed line for an in-place credential switch whose outcome it could
   *  not establish (option A, an owner pause). Payload `{ op_id, generation }`. Worker-emitted through
   *  the batcher so it takes a seq the worker owns; the api writes no such message. */
  | "credential_switch_uncertain";

/** run_user_inputs.kind (PRD #4 §Schema; PRD #41 adds `revise_plan` — the user asks
 *  for a new plan version at the gate, body = their feedback text; PRD #88 adds
 *  `answer` — the human's reply to an ask_user question, body = JSON AnswerBody).
 *
 *  Widening this union is NOT sufficient on its own: SteeringChannel.route() must
 *  also learn the kind. An unrouted kind is ACKed and applied like any other input
 *  (issue #1673) and then dropped by route()'s default arm — the input is destroyed
 *  with no error and no retry, and it looks exactly like a user who never answered. route() takes a bare string, so nothing here typechecks that. */
export type InputKind =
  | "follow_up"
  | "approve_plan"
  | "reject_plan"
  | "cancel"
  | "revise_plan"
  | "answer"
  // PRD #517 M4: the graceful interactive wind-down. Consumed by the steering poll and
  // routed to SteeringChannel.route("stop"), which sets the sticky stop flag.
  | "stop"
  // PRD #1190 M2: an owner-requested pause. Body is the mode ("milestone" | "now"). Consumed
  // by the steering poll and routed to SteeringChannel.route("pause"), which sets the sticky
  // pauseMode and — for "now" — aborts the in-flight turn via PauseNowSignal. The server
  // decides the actual park BOUNDARY (the running-report ACK's `pause_requested`); this input
  // only carries the request/mode. `resume` NEVER reaches the worker (its own endpoint).
  | "pause"
  // PRD #1190 M2: withdraw a pending pause. Routed to SteeringChannel.route("pause_cancel"),
  // which clears pauseMode. Consumed (not a server-only kind) because the worker's flag clear
  // needs it.
  | "pause_cancel";

/** One question in an ask_user call (PRD #88 M1), mirroring the local
 *  AskUserQuestion tool's shape so the model has a familiar contract and the UI can
 *  render it richly. Free-text answers are ALWAYS allowed, including when options are
 *  offered — options are a convenience, never a closed set. */
export interface AskUserQuestion {
  /** The question itself. UNTRUSTED, model-authored. */
  question: string;
  /** A short label for the question. UNTRUSTED, worker-clamped. */
  header: string;
  /** Optional suggested answers. Absent or empty both mean "free text only". */
  options?: { label: string; description: string }[];
  /** Whether several options may be picked. Default false. */
  multiSelect?: boolean;
}

/** Payload of a `question` run-message (PRD #88 M1).
 *  @public — dynamically-parsed wire payload (no static consumer); documents the
 *  worker↔api contract shape. Kept exported deliberately (issue #597). */
export interface QuestionPayload {
  /** The question's stable identity, minted by the worker at the first park and
   *  RE-USED verbatim when a resumed worker re-parks on the same question. This is
   *  what the answer names, and what SetRunRunning's resume guard compares.
   *
   *  It is the ONLY staleness key in this feature, deliberately. There is no
   *  generation counter, no epoch and no timestamp anywhere on the answer path: every
   *  such key is bumped by a requeue re-park, which would silently reject an answer
   *  the user submitted correctly against the live question before the worker died.
   *  Do not add one alongside this — a conjunction is only as good as its weaker
   *  clause, so an arrival-ordinal check sitting next to identity would re-introduce
   *  exactly the rejection identity exists to prevent. */
  question_id: string;
  questions: AskUserQuestion[];
}

/** Body of an `answer` steering input, and payload of the `answer` run-message
 *  (PRD #88 M1). JSON rather than the bare prose every other kind carries, because
 *  an answer must name the question it answers; `approve_plan` already establishes
 *  the JSON-body idiom. Slack's inbound is free text, so the replier resolves the
 *  thread anchor to the question id and constructs this same shape server-side —
 *  one wire contract, not two.
 *  @public — dynamically-parsed wire payload (no static consumer); documents the
 *  worker↔api contract shape. Kept exported deliberately (issue #597). */
export interface AnswerBody {
  question_id: string;
  /** Index-aligned with the question payload's `questions`. */
  answers: string[];
}

/** runs.kind (PRD #6; PRD #46 adds "judge" and "self_improve"; PRD #241 adds
 *  "prompt"). "chat" is the chat lane's kind (see `ChatClaimResponse.kind: "chat"`):
 *  repo-less and issue-less. self_improve is issue-shaped and runs the ordinary run
 *  lane (RunRunner), with a fixed branch and its own MR evidence (Decision 10).
 *  "prompt" is an ad-hoc SCHEDULED run (PRD #241 Decision 10): repo-ful and
 *  ISSUE-LESS — the `ci_fix` shape, not `self_improve` (which carries a real
 *  tracking issue). For a `prompt` claim `issue_iid` is null (like ci_fix),
 *  `repo` is set, and `issue_description` carries the schedule's stored task
 *  text; it opens a repo→MR run with no issue to close.
 *
 *  "task" (PRD #400) is the handoff kind: repo-ful and ISSUE-LESS like "prompt",
 *  carrying its inline context in `issue_description`, but it works a PRE-SEEDED,
 *  server-named `uzi/task/<run-id>` branch (on `branch`) and, by default, opens NO
 *  merge request — the deliverable is commits the user pulls. It opens one only when
 *  `open_mr` is true (`uzi handoff --mr`).
 *
 *  RUN_KINDS is mirrored from the DB `runs_kind_check` constraint (in DB CHECK
 *  order); agent/test/run-kind-db-parity.test.ts keeps the two in sync. */
export const RUN_KINDS = ["issue", "ci_fix", "chat", "judge", "self_improve", "prompt", "task", "mr_rework", "job", "cross_check", "eval_trial", "eval_grade", "eval_holdout"] as const;
export type RunKind = (typeof RUN_KINDS)[number];

/** How a run's plan_md was produced (PRD #209 D4). "agent": the worker's own Phase-1
 *  planning turn — today's only case and the DEFAULT. "seeded": the user supplied the
 *  plan at create time, so it was AUTHORED rather than gate-approved; the worker
 *  implements it with no planning turn and no approval gate. Absent on an older server
 *  ⇒ treat as "agent". Not exported: only ClaimResponse below reads it, and the runner's
 *  discriminator compares the literal `"seeded"` rather than the type. */
type PlanSource = "agent" | "seeded";

/** A ci_fix run's outbound verdict (PRD #6). Only "not_code" travels the wire;
 *  verified/fix_failed are stamped server-side from the post-fix pipeline. */
export type FixVerdict = "not_code";

/** The failed-pipeline snapshot a ci_fix run works from (PRD #6). Frozen at queue
 *  time so the run is self-contained. Log tails are UNTRUSTED (quoted evidence). */
export interface ClaimPipeline {
  id: number;
  ref: string;
  sha: string;
  web_url: string;
  failed_jobs: ClaimFailedJob[];
}

/** One failed job in a ClaimPipeline: identity + a bounded tail of its trace. */
export interface ClaimFailedJob {
  name: string;
  stage: string;
  web_url: string;
  log_tail: string;
}

export interface RegisterRequest {
  name: string;
  version: string;
  /** The template this worker's image was built from (PRD #18), baked in as
   *  ENV WORKER_TEMPLATE. Optional: omitted by images without it (older workers),
   *  in which case the server stores NULL for template_reported. Soft signal for
   *  drift display only — never an authn/authz input. */
  template?: string;
  /** The worker's advertised RUN-lane concurrency cap (PRD #42 Decision 3,
   *  WORKER_MAX_CONCURRENT_RUNS). Observability the server records (clamped server-
   *  side to [1,256]) and the fleet UI renders as "N/M runs"; never enforced. A
   *  pre-#42 worker omits it and the column stays NULL. Distinct from the chat
   *  lane's own concurrency (WORKER_CHAT_SESSIONS). */
  max_concurrent_runs?: number;
  /** Dedicated cross-check lane cap [0,16]. Explicit zero forbids legacy fallback. */
  max_cross_check_slots?: number;
  /** The capabilities this worker self-reports as REACHABLE realities (PRD #83 Q1).
   *  An ARRAY (not a `docker` bool) so #84 can grow the capability vocabulary without
   *  another wire change; #83 only ever puts `["docker"]` here (a daemon is reachable,
   *  resolved by docker-wiring.ts) or omits it. In M1 the api declares-and-ignores this
   *  field (accept-and-ignore, no storage) — #84 owns the vocabulary + the consuming
   *  query. Sent only when non-empty (same "only send when known" shape as `template`);
   *  compat rule: the api MUST tolerate it in the same release the worker sends it. */
  capabilities?: string[];
  /** The PROTOCOL capabilities this worker self-reports as implemented (PRD #1226 M1,
   *  D2): today `["completion_interlock_v1"]`, meaning this image implements the
   *  structural completion protocol. Kept DELIBERATELY SEPARATE from `capabilities` (the
   *  scheduler vocabulary) — the server stores it in workers.protocol_capabilities and the
   *  hard ClaimRun clause reads it there, OUTSIDE required_capabilities and the
   *  capability_aware kill-switch, so an old image that omits it can never claim an
   *  interlocked run. Sent only when non-empty (same "only send when known" shape as
   *  `capabilities`); the api Filter-s it against a server-owned protocol vocabulary. */
  protocol_capabilities?: string[];
  /**
   * PRD #1391 Run B M4: the worker's active-run snapshot, carried ON the register request so a
   * worker holding pending terminal outcomes leases them BEFORE the api's register-time orphan
   * pass can re-claim them (#1390 M2a persists it first). This is the ONE snapshot exempt from
   * the register nonce (none exists yet at register time). #1390's own worker never sends it; the
   * boot-replay path (M4) is its only producer, and only when a pending terminal journal exists —
   * with an EMPTY pending subset + `pending_overflow:true`, so the protection is cap-independent
   * (even cap 0, where a non-empty subset would be rejected whole when cap<count). An ordinary
   * worker omits it and the register wire stays byte-identical to today.
   */
  active_snapshot?: ActiveSnapshot;
}

export interface MemoryBinding {
  run_id: string;
  worker_id: string;
  register_nonce: string;
  claim_generation: number;
  memory_episode: number;
  intervention_id: string;
}
export interface MemoryPolicy { version: 1; max_interventions: number }
export interface MemoryReservationRequest extends MemoryBinding { policy: MemoryPolicy }
export interface MemoryOutcomeRequest extends MemoryBinding { outcome: MemoryOutcome }
export type MemoryOutcome = "no_signal" | "unknown" | "confirmed_drained";
export interface MemoryReservation extends MemoryBinding {
  admitted: boolean;
  authorizing: boolean;
  allowance: { limit: number; used: number; remaining: number };
  policy: MemoryPolicy;
  outcome?: MemoryOutcome;
}
export interface WorkerMemoryPressureResult extends Omit<MemoryBinding, "register_nonce"> {
  attempt_id: string;
  code: "worker_memory_pressure";
  command_id: string;
  tool_id: string;
  command: string;
  observed_total_bytes: number;
  limit_bytes: number;
  tree_rss_bytes_approx: number;
  cancellation_confirmed: boolean;
  outcome: MemoryOutcome;
  retry_blocked: true;
  guidance: "Use smaller or serial commands after recovery.";
}

export type MemoryIncarnation = Readonly<{ worker_id: string; register_nonce: string; revision: number }>;

export interface RegisterResponse {
  // The worker is identified by its Bearer token on every subsequent call
  // (heartbeat/claim carry no worker id in the path), so this is not strictly
  // needed; M1 returns it and we capture it for logging when present.
  worker_id?: string;
  /** The PROTOCOL FEATURES this api advertises as implemented, so the worker can pick a
   *  capability-aware degradation on a mixed fleet. ONE negotiation wire shared by several
   *  PRDs (#1392 D7, #1391 D8, #1390 M2a): whichever lands first declares the field, the
   *  others their values. A full #1392 api sends `["recovery_park_cause",
   *  "recovery_release_exact_echo"]`; #1391's api adds `heartbeat_outbox`; a #1390 M2a api
   *  adds `active_run_snapshot` (a LIVE value now — the worker attaches its ActiveSnapshot to
   *  the heartbeat and the run-lane claim once it is advertised, and pairs it with the
   *  `register_nonce` below); a future api may also advertise `claim_generation_fence` /
   *  `terminal_fence`. OPTIONAL and OMITTED ENTIRELY by an OLDER api (which returns only
   *  `worker_id`) — an absent field decodes as "no features", so the worker negotiates
   *  nothing extra — EXCEPT that a `credential_switch_v1` CAPABILITY worker still stamps
   *  `claim_generation` optimistically, regardless of the advertised features (see
   *  `MessagesRequest.claim_generation`). This initializes the API feature cache, distinct
   *  from implemented worker capabilities. Complete readable ordinary heartbeat responses
   *  up to 1 MiB replace it only with an all-string list (including an empty list); invalid
   *  or absent adverts preserve it. Discovery and reporting take two regular heartbeats. */
  protocol_features?: string[];
  /** PRD #1391 Run B M4: the api's server-side terminal-pending outbox cap
   *  (`WORKER_OUTBOX_MAX_PENDING`, default 32) — the number of pending outcomes #1390 will lease
   *  from one worker's snapshot. Register initializes it; valid ordinary heartbeat adverts
   *  refresh the client's live quota before the next snapshot, so the
   *  active-run registry can size its `pending_overflow` decision and its deterministic rotation to
   *  the server's cap, WITHOUT a worker-side cap mirror or a separate config channel. OMITTED by an
   *  older api that predates M3c ⇒ the worker treats the cap as 0 (protect every pending outcome via
   *  overflow — the cap-independent floor). */
  worker_outbox_max_pending?: number;
  /** PRD #1390 M2a: the per-registration nonce the api mints so it can trust the epoch of an
   *  ActiveSnapshot across a worker OR api restart. The worker captures it at register and
   *  echoes it verbatim on every snapshot it SENDS (heartbeat + claim); a snapshot whose
   *  nonce is not the api's current one is discarded server-side. OPTIONAL and OMITTED by an
   *  api that does not advertise `active_run_snapshot`; the register-carried snapshot (#1391)
   *  is the one snapshot exempt from the nonce (none exists yet at that point). */
  register_nonce?: string;
}

/**
 * Container resource sample the worker self-reports on the heartbeat (PRD #49).
 * Read from the worker's own cgroup v2 files (or a process-level fallback), so one
 * sample covers the worker plus every SDK/git/devbox child in the same container
 * cgroup. Display-only server-side (Decision 5): four numbers and an enum, never a
 * scheduling input, and it can carry no secret or repo content.
 */
export interface WorkerStats {
  /** Container CPU as a percentage of the cgroup's ALLOWED CPUs (cpu.max quota when
   *  set, else host core count), so 100 = "all the CPU this container may use".
   *  Omitted on the first tick after start (no delta yet) and whenever the
   *  elapsed/usage delta is undefined (Decision 2). */
  cpu_pct?: number;
  /** Working-set memory in bytes: `memory.current − inactive_file` under cgroup
   *  (matches `docker stats`, not the cache-inflated raw current), or
   *  `process.memoryUsage().rss` under the process fallback. */
  mem_bytes: number;
  /** The cgroup memory limit in bytes, or null when unlimited (`memory.max` = "max")
   *  or unknown (process fallback). null ⇒ the UI shows absolute usage, no bar. */
  mem_limit_bytes?: number | null;
  /** Which mechanism produced the sample: "cgroup" (container-wide, covers children)
   *  or "process" (this worker process only, children-blind — the UI labels it). */
  source: "cgroup" | "process";
  /** Used bytes on the `/nix` volume (`(blocks − bfree) × bsize` from statfs).
   *  Omitted when the statfs call fails or the mount is absent (dev/compose has no
   *  `/nix`) — never emitted as 0, so an absent field is distinct from an empty
   *  volume, and a statfs failure never fails the heartbeat (PRD #837 M1). */
  disk_nix_bytes?: number;
  /** Total bytes on the `/nix` volume (`blocks × bsize`). Paired with disk_nix_bytes:
   *  both present or both absent. */
  disk_nix_total_bytes?: number;
  /** Used bytes on the data volume (`config.dataDir`, default `/data`). Same
   *  absent-on-failure convention as the `/nix` fields, guarded independently. */
  disk_data_bytes?: number;
  /** Total bytes on the data volume. Paired with disk_data_bytes. */
  disk_data_total_bytes?: number;
  /** Used bytes on a docker worker's DinD data root (the `dind-data` volume), from
   *  the dind-meter sidecar's statfs sample: `(blocks − bfree) × frsize` (issue #1759).
   *  The four disk_dind_* fields are all present or all absent: absent when there is
   *  no sidecar (a non-docker worker) or no valid, fresh (≤ 90s) sample. */
  disk_dind_bytes?: number;
  /** Total bytes on the DinD data root (`blocks × frsize`). */
  disk_dind_total_bytes?: number;
  /** Used inodes on the DinD data root (`files − ffree`). */
  disk_dind_inodes?: number;
  /** Total inodes on the DinD data root (`files`). */
  disk_dind_total_inodes?: number;
  /** PRD #1809 D8: used inodes on the data volume (`files − ffree` from the same statfs as
   *  disk_data_bytes). Paired with disk_data_total_inodes: both present or both absent; absent
   *  when statfs fails or the filesystem keeps no inode accounting (`files` 0). */
  disk_data_inodes?: number;
  /** PRD #1809 D8: total inodes on the data volume (`files`). */
  disk_data_total_inodes?: number;
  /** PRD #1809 D8: the HOME size of each live or parked run with a HOME on this worker, from the
   *  worker's latest background sample (run-disk.ts; sampled at most every
   *  UZI_RUN_DISK_SAMPLE_INTERVAL, never on the heartbeat path; each entry says when it was
   *  measured, `sampled_at`). Largest `home_bytes` first, at
   *  most {@link RUN_DISK_MAX_ENTRIES} entries. Absent until the first sample completes, and when
   *  the sampler is off. The api's stats decode ignores unknown keys, so no feature gate. */
  run_disk?: RunDiskEntry[];
}

/** PRD #1809 D8: the most {@link WorkerStats.run_disk} entries one heartbeat carries. */
export const RUN_DISK_MAX_ENTRIES = 50;

/** PRD #1809 D8: one run's HOME size on this worker (see {@link WorkerStats.run_disk}). */
export interface RunDiskEntry {
  run_id: string;
  /** Allocated bytes under the run's whole HOME (`<dataDir>/agent-home/<run>`), a lower bound. */
  home_bytes: number;
  /** Allocated bytes under the HOME's rebuildable cache subtrees (Go build and module caches,
   *  the npm cache), part of `home_bytes`. */
  cache_bytes: number;
  /** The measure stopped at its entry or time budget, so both numbers are lower bounds.
   *  Omitted when false. */
  truncated?: boolean;
  /** When the worker's sample that produced this entry finished measuring (RFC 3339, UTC, e.g.
   *  `2026-09-28T12:00:00.000Z`). Entries of one heartbeat can differ: a partial sample keeps the
   *  previous entry, with its own `sampled_at`, for a run it did not reach, so the api ages each
   *  size by when it was measured rather than when the heartbeat arrived. */
  sampled_at: string;
}

/**
 * One run's outbox depth on the heartbeat (PRD #1391 M5). Its own isolated field
 * (like `stats`, fact 8), so a malformed or oversized report drops without costing
 * the heartbeat. `pending_terminal` is ALWAYS 0 in Run A (terminal journaling is Run
 * B); `blocked_reason` is likewise never set here. `since` is epoch ms. Every field
 * is model-independent worker telemetry — no secret, no repo content.
 */
export interface OutboxHeartbeatEntry {
  run_id: string;
  pending_messages: number;
  pending_terminal: number;
  /** Presentation only: newest known unsettled original policy outcome. */
  policy_pending_outcome_id?: string;
  policy_pending_source_generation?: number;
  stale_retired: number;
  blocked_reason?: string;
  since: number;
}

/** The phase a run-lane (or judge/review) attempt is in from the WORKER's point of
 *  view (PRD #1390 M2a). A strict subset of {@link RunState}: the four the api restores
 *  a re-adopted run to. A judge/review attempt is always `running`. */
export type ActiveSnapshotPhase = "running" | "awaiting_approval" | "awaiting_input" | "awaiting_followup";

export interface CodexOperationSource {
  gate_revision: number;
  presentation_id: string;
  revision_input_id: number;
}

export interface CodexOperationIdentity {
  operation_id: string;
  kind: "root" | "child" | "advice" | "checker";
  source?: CodexOperationSource;
}

export interface CodexOperationRequest extends CodexOperationIdentity {
  claim_generation: number;
}

export type CodexOperationDecision = {
  decision: "admit";
  operation_id: string;
  claim_generation: number;
} | {
  decision: "wait";
  operation_id: string;
  claim_generation: number;
  class: "rate_limit" | "overload";
  episode_id: string;
  server_now: string;
  eligible_at: string;
};

/** One entry in an {@link ActiveSnapshot} (PRD #1390 M2a): a run-lane attempt (or a
 *  judge/review attempt) this worker is currently executing, named by its run id, the
 *  `claim_generation` it was claimed at, and its current `phase`. A #1390-only worker sets
 *  `terminal_pending: false` on every entry; PRD #1391 Run B M4 sets it TRUE for a run whose
 *  terminal outcome is journaled and pending replay (the api then keeps that run unclaimable and
 *  its generation unbumped while the lease holds). */
export interface ActiveSnapshotEntry {
  /** Display metadata only; does not change phase, custody, or activity. */
  account_cooldown?: CodexOperationIdentity;
  run_id: string;
  claim_generation: number;
  phase: ActiveSnapshotPhase;
  terminal_pending: boolean;
}

/**
 * The worker's active-run snapshot (PRD #1390 M2a): the run-lane attempts it is
 * currently executing PLUS any judge/review attempts, each with its current phase. It
 * rides every heartbeat (`HeartbeatRequest.active_snapshot`) and every run-lane claim
 * (`ClaimRequest.active_snapshot`) so the api can re-adopt a run after an outage and
 * never double-claim one this worker is already running.
 *
 * `snapshot_epoch` is a worker-process-monotonic counter (starts at 1, ++ on every
 * build) shared by the heartbeat and claim loops, so the api can order snapshots
 * captured independently. `register_nonce` is the value the api issued at register,
 * stamped by the client on send (OMITTED on a register-carried snapshot, #1391 — the one
 * snapshot exempt from the nonce). For a #1390 worker `pending_overflow` is ALWAYS false
 * (no terminal-outcome journaling yet — that is #1391).
 */
export interface ActiveSnapshot {
  snapshot_epoch: number;
  register_nonce?: string;
  active: ActiveSnapshotEntry[];
  pending_overflow: boolean;
  /** Issue #2009: complete terminal-pending identities, independent of active rotation/caps.
   *  Only run_id/claim_generation; excludes finalize-pending records. Empty means complete empty
   *  coverage; omission means unavailable on older workers. Requires an accepted enclosing
   *  snapshot: duplicate active run IDs still reject it and provide no pending_all coverage.
   *  With no returned identity-count ceiling, workers omit coverage above the established
   *  256-entry default. The API also rejects coverage above its configured ceiling, never
   *  truncates it. No lifecycle authority. */
  pending_all?: { run_id: string; claim_generation: number }[];
  /** Negotiated separately from policy production; current fenced ownership only. */
  pending_policy_protection?: { run_id: string; owner_generation: number }[];
  /** Negotiated intake only: inventory is unavailable, never complete empty.
   * Overflow still excludes every candidate attributed to this worker. */
  pending_inventory_incomplete?: true;
  /** Issue #1742: carried ONLY on the register snapshot — each run whose executor finished at the
   *  named exact claim generation and whose authenticated finalize-pending record survived a
   *  process restart with no journaled terminal outcome. Never an outcome and never a lease: the
   *  api re-queues such a run through the ordinary claim path. Never sent on a heartbeat/claim. */
  finalize_resume?: FinalizeResumeEntry[];
  /** Issue #1324 D6: carried ONLY on the register snapshot — each run whose authenticated
   *  publication-intent record (an acknowledged enrollment) survived a restart. The api requeues
   *  such a run through the ordinary orphan path, keeping its intent. A run listed here is never
   *  also listed in finalize_resume. Never an outcome and never a lease. */
  publication_resume?: PublicationResumeEntry[];
}

/** Issue #1324: one publication-resume attempt attested on the register snapshot (api `PublicationResumeEntry`). */
export interface PublicationResumeEntry {
  run_id: string;
  claim_generation: number;
  enrollment_seq: number;
  candidate_seq: number;
}

/** Issue #1324 M5: why a publication-only resume holds the run for its owner instead of publishing (api
 *  `validatePublicationPark`; any other value is a 400). */
export type PublicationHoldReason =
  | "publication_model_required"
  | "publication_source_unavailable"
  | "publication_intent_mismatch"
  | "publication_forge_auth_rejected";

/** Issue #1742: one finalize-pending attempt attested on the register snapshot. */
export interface FinalizeResumeEntry {
  run_id: string;
  claim_generation: number;
}

export interface DindMeter {
  register_nonce: string;
  epoch: number;
  sampled_at: string;
}

export interface DindMaintenance {
  id: string;
  nonce: string;
  phase: "requested" | "ready" | "stopping" | "recycling" | "complete" | "cancelled";
  deployment_uid: string;
  pvc_uid: string;
  register_nonce: string;
  fenced: boolean;
  ready_ack: boolean;
  /** Request-only; recycle_disabled is controller-authenticated, never worker-authorized. */
  reason?: "below_threshold" | "recycle_disabled";
}

export interface DindMaintenanceReadyACK extends DindMaintenance {
  local_claims: number;
  local_executions: number;
  custody_clear: boolean;
  custody_checked_at: string;
  pruned: boolean;
  resampled_epoch: number;
}

/** Heartbeat response member `hibernation_cache_prune` (PRD #4206): the api's view of the
 *  worker's hibernation cache prune attempt. Only decoded when the worker advertised
 *  `hibernation_cache_prune_v1`. */
export interface HibernationCachePrune {
  op_id: string;
  register_nonce: string;
  phase: "requested" | "started" | "unknown" | "settled";
  cancel_requested: boolean;
  reconcile_seq: number;
}

export type HibernationPruneCommand = "image_prune_dangling" | "builder_prune";

export interface HibernationCachePruneStep {
  command: HibernationPruneCommand;
  state: "not_started" | "exited_ok" | "unknown";
}

/** Heartbeat request member `hibernation_cache_prune_report`; never sent in the same heartbeat as
 *  a `dind_maintenance_ready_ack`. */
export interface HibernationCachePruneReport {
  op_id: string;
  register_nonce: string;
  kind: "refused" | "ready" | "result";
  reason?: "daemon_unreachable" | "custody_stale" | "active_work" | "claim_in_flight" | "gate_not_exclusive" | "cancelled";
  local_claims?: number;
  local_executions?: number;
  custody_clear?: boolean;
  custody_checked_at?: string;
  gate_exclusive?: boolean;
  steps?: HibernationCachePruneStep[];
  gate_exclusive_throughout?: boolean;
}

export interface HeartbeatRequest {
  /** Original implemented capabilities and fixed validated local limits, echoed with the
   * original canonical registration nonce once heartbeat_protocol_refresh_v1 is advertised.
   * Complete readable responses up to 1 MiB with all-string lists replace API features; discovery and
   * reporting take two regular heartbeats without extra negotiation requests. */
  protocol_refresh?: {
    protocol_capabilities: string[];
    max_concurrent_runs: number;
    max_cross_check_slots: number;
    register_nonce: string;
  };
  dind_meter?: DindMeter;
  dind_maintenance_ready_ack?: DindMaintenanceReadyACK;
  hibernation_cache_prune_report?: HibernationCachePruneReport;
  version: string;
  /** Optional container resource sample (PRD #49), same absent-optional convention
   *  as `template` on register: the worker omits it when the collector produced
   *  nothing, and the server both tolerates its absence and (Decision 3) decodes it
   *  defensively so a malformed sample drops the stats without failing the heartbeat. */
  stats?: WorkerStats;
  /**
   * Per-run outbox depth (PRD #1391 M5). Sent ONLY when the server advertised
   * `heartbeat_outbox` in the current API feature cache AND at least one run
   * has pending outbox depth (client.ts gates both), so an older api never sees the
   * field and the heartbeat wire stays byte-identical to today when it is unset.
   */
  outbox?: OutboxHeartbeatEntry[];
  /** Optional worker-global root diagnostic; never per-run arbitration evidence. */
  outbox_root_unusable?: "symlink" | "unreadable" | null;
  /**
   * The worker's active-run snapshot (PRD #1390 M2a). Sent ONLY when the server
   * advertised `active_run_snapshot` in the current API feature cache and an original
   * registration nonce exists (client.ts gates both), so an older api never sees the field
   * and the heartbeat wire stays
   * byte-identical to today when it is unset. Stripped alongside `outbox` on the
   * strict-decode rollback retry.
   */
  active_snapshot?: ActiveSnapshot;
  /**
   * issue #2213: the worker's residue quarantine latch (an unreadable, unattributed runner-uid
   * process was found; the worker claims nothing and starts no credentialed git or new provider
   * turn until its container restarts). Sent ONLY while latched and ONLY when the server advertised
   * `worker_residue_quarantine` in the current API feature cache; stripped alongside `outbox`
   * on the strict-decode rollback retry. Absent means "not latched". `cause` is the agent-sanitized
   * detail (at most 160 characters, untrusted to the api); `run_id` is null when no run detected it.
   */
  residue_quarantine?: ResidueQuarantineWire;
}

/** The wire shape of {@link HeartbeatRequest.residue_quarantine}
 *  (fixtures/worker-heartbeat-residue-quarantine/latched.json). */
export interface ResidueQuarantineWire {
  cause: string;
  /** RFC 3339. */
  latched_at: string;
  run_id: string | null;
  /** The detection site: `pre_clone`, a quiescence site name, or `review_pre_fetch`. */
  site: string;
}

/**
 * Body of a run-lane claim POST (PRD #1390 M2a). The claim is a bodyless POST today;
 * this adds the worker's {@link ActiveSnapshot} so the api's pre-claim dedupe can see
 * the runs this worker is already executing BEFORE the first post-outage heartbeat
 * lands. Sent ONLY when `active_run_snapshot` is negotiated; otherwise the claim posts
 * an empty body, which an old api ignores (harmless).
 */
export interface ClaimRequest {
  active_snapshot?: ActiveSnapshot;
  /** Issue #3142: whether this worker still holds memory authority. Sent only on the ordinary run
   *  lane, and only when `worker_memory_authority_claim_v1` is negotiated. */
  memory_authority?: "held" | "lost";
}

/** Kebab-case agent name. Mirrors the API's template nameRe
 *  (api/internal/handler/agent_templates.go:28) so a repo-detected agent, a uzi
 *  template, and an exclusion entry all answer to one identity rule. */
export const AGENT_NAME_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;

/** Cap on an agent name. The regex admits arbitrary length; this bounds it. */
export const AGENT_NAME_MAX_LEN = 64;

/** Structured agent-template fields (PRD #3), consumed programmatically by M3. */
export interface AgentTemplate {
  name: string;
  description: string;
  /** null/absent = inherit; else alias or full model id. */
  model?: string | null;
  /** null/absent = inherit all tools; else an allowlist. */
  tools?: string[] | null;
  /** One of low|medium|high|xhigh|max for the run's harness; absent/null = no
   *  pin (the subagent follows the run's effort). Sent only to workers that
   *  advertise `template_effort_v1`. */
  effort?: string | null;
  prompt_body: string;
  /** This template's allocated skill names (PRD #16), restricted server-side to
   *  names present in the run's skill union. The worker maps these onto the
   *  subagent's AgentDefinition.skills (M4). Always sent (possibly empty). */
  skills?: string[];
}

/** One delivered skill in the per-run union (PRD #16): the name+description the
 *  model routes on plus the body it loads on demand. The worker synthesizes the
 *  SKILL.md frontmatter from name+description (M4); the body is placed below it. */
export interface ClaimSkill {
  name: string;
  description: string;
  body: string;
}

/** A skill assembly dropped, with a stable reason code the worker turns into a
 *  run-message log line (PRD #16): "shadowed" (a higher-precedence skill of the
 *  same name won) or "over_limit" (past SKILLS_MAX_PER_RUN). */
export interface ClaimSkillDrop {
  name: string;
  reason: string;
}

/** Repo coordinates for the clone (PRD #2 repos row). */
export interface ClaimRepo {
  id: string;
  /** GitLab WEB url of the repo (for display/links); NOT the clone target. */
  url: string;
  /** The clone target the worker clones from. Tokenless https: the PAT is
   *  supplied out-of-band via an env-scoped HTTP auth header (Basic, since
   *  git-over-HTTPS uses Basic — not GitLab's REST-only PRIVATE-TOKEN), never
   *  embedded in the URL (so it can't rest in the bare repo's on-disk config). */
  clone_url: string;
  default_branch?: string | null;
  /** Which forge this repo's connection speaks (PRD #65 D9; GitHub added by #238).
   *  Additive and OPTIONAL: absent ⇒ "gitlab", so an old api (which never sends it)
   *  still drives a GitLab run on a new worker (R8). The worker selects its forge
   *  client from this. */
  forge_type?: "gitlab" | "forgejo" | "github";
  /** Repo owner's opt-in (PRD #16): load skills from the repo's own skill roots at
   *  run time. Default false. When true the worker enumerates BOTH real-directory
   *  roots after checkout — `.claude/skills` and `.agents/skills` (issue #1205) —
   *  applies the caps, and ranks them below every delivered skill (M6). Skills only
   *  — repo hooks/settings/commands never load. */
  skills_enabled?: boolean;
  /** Repo owner's opt-in (PRD #246): let the LEAD read the clone's root CLAUDE.md
   *  as a nonce-fenced UNTRUSTED/ADVISORY block. Default false. A sibling trust flag
   *  of skills_enabled; read and injected through the worker's own channel, so
   *  settingSources stays []. Additive/optional — absent ⇒ false. */
  claudemd_enabled?: boolean;
}

/**
 * The Codex secret block on a claim (PRD #1171 M3/M4). A discriminated union on
 * `auth_mode` mirroring the planned Go wire (`ClaimCodexSecrets`, emitted by
 * `claim_assembly.go` ONLY when `runs.codex_secret_id` is frozen):
 *
 *   * "subscription" carries the account's committed `generation`, provider-verified
 *     `chatgpt_account_id`, and `chatgpt_plan_type:null`, which are the only authoritative
 *     inputs for pinned app-server's chatgptAuthTokens mode. A callback
 *     `previousAccountId` is only an untrusted hint and never replaces this value.
 *   * "api_key" has NONE of those subscription fields and can never refresh.
 *
 * Present ONLY for a Codex run selected by the public routing activated in PRD #1429.
 * Ordinary Claude claims OMIT it, so their wire is byte-identical: the
 * field is optional/omitted, an existing Claude claim's JSON is unchanged, and
 * existing consumers are unaffected. Delivered ONLY in the claim response; never
 * persisted beyond the run, never logged (the access token/capability are secrets).
 */
export type ClaimCodexSecrets =
  | {
      auth_mode: "subscription";
      access_token: string;
      capability: string;
      generation: number;
      chatgpt_account_id: string;
      chatgpt_plan_type: null;
    }
  | { auth_mode: "api_key"; access_token: string; capability: string };

/**
 * Request body for POST /worker/runs/{id}/codex/release (PRD #1171 M1). The run id is the
 * URL path and is NEVER carried in the body, so this carries ONLY the per-claim
 * credential-operation capability. The server strict-decodes and rejects any extra field
 * (a body-supplied run id, a user/secret/account id, or a token/login blob), so this shape
 * is exactly the set of fields the endpoint accepts. Secret-bearing (the capability);
 * never logged.
 */
export interface CodexReleaseRequest {
  capability: string;
}

/**
 * Response of the release route. Subscription repeats the freshly-authorized committed
 * generation and provider-verified account id needed to construct a new app-server root;
 * API key carries only its mode and token. The disjoint union prevents subscription
 * account/generation/plan fields from leaking into API-key mode.
 */
export type CodexReleaseResponse =
  | {
      auth_mode: "subscription";
      access_token: string;
      generation: number;
      chatgpt_account_id: string;
      chatgpt_plan_type: null;
    }
  | { auth_mode: "api_key"; access_token: string };

/**
 * Request body for POST /worker/runs/{id}/codex/refresh (PRD #1171 M1). The run id is the
 * URL path. Fields, and ONLY these fields:
 *
 *   * capability — the per-claim credential-operation capability (as for release).
 *   * operation_id — ONE random id per LOGICAL refresh, generated AND RETAINED by the
 *     caller: after an HTTP timeout or a lost reply the caller re-calls with the SAME
 *     operation_id so the server replays its prior result rather than starting a second
 *     provider exchange. The worker never begins a second exchange blindly.
 *   * observed_generation — the generation the worker last saw (from its claim's
 *     {@link ClaimCodexSecrets} generation, or a prior refresh result's generation).
 *
 * Subscription only; an api_key run can never refresh and must never call this. The server
 * strict-decodes and rejects any other field. Secret-bearing (the capability).
 */
export interface CodexRefreshRequest {
  capability: string;
  operation_id: string;
  observed_generation: number;
}

/**
 * Response of the refresh route on success: the freshly-committed access token, its
 * generation (the worker's NEXT observed_generation), and the outcome
 * ("advanced" | "replayed" | "reconciled"). A contended/quarantined outcome rides an HTTP
 * error with no body, not this shape. Delivered Cache-Control: no-store; secret-bearing.
 */
export interface CodexRefreshResponse {
  auth_mode: "subscription";
  access_token: string;
  generation: number;
  chatgpt_account_id: string;
  chatgpt_plan_type: null;
  outcome: "advanced" | "replayed" | "reconciled";
}

/**
 * Per-run secrets. Delivered ONLY in the claim response (PRD: "the claim
 * payload is the only delivery path"). Never persisted beyond the run, never
 * logged. The worker (not the agent) holds forge_pat and performs every
 * authenticated git/MR op with it.
 */
export interface ClaimSecrets {
  forge_pat: string;
  /** Worker-owned HTTPS Git fetch credential, exclusive to eval trials. */
  forge_fetch_pat?: string;
  // The Anthropic subscription OAuth token (M3 sets it as
  // CLAUDE_CODE_OAUTH_TOKEN). Unused in M2; captured so the shape is stable.
  anthropic_oauth_token?: string;
  // Bot login for the git commit identity + MR authorship. Used in M4; M2
  // ignores it.
  forge_username?: string;
  /** The Codex secret block (PRD #1171 M3/M4). Present ONLY for a Codex-bound
   *  run; ordinary Claude claims omit it so their wire is
   *  byte-identical. See {@link ClaimCodexSecrets}. */
  codex?: ClaimCodexSecrets;
  /** The model-provider binding of a PROVIDER-BOUND run (PRD #4320 module 5). Present ONLY for such a
   *  run, exclusive with `anthropic_oauth_token` (which is "" or absent then) and `codex`; vendor claims
   *  omit it (not null, not empty) so their wire is byte-identical. Types only here: decoding the
   *  exclusivity and building the SDK env from it is a later milestone. See {@link ClaimProviderBinding}. */
  provider?: ClaimProviderBinding;
  /** Run-scoped environment variables (PRD #4416 M2). Present ONLY for a worker that advertises
   *  run_env_v1 and a run that has variables; otherwise the key is absent (not null, not empty), so
   *  a claim without variables is byte-identical to today's wire. Plaintext: never logged, never
   *  persisted. Decode with decodeRunEnvClaim (run-env-claim.ts), which fails closed. */
  run_env?: ClaimRunEnvVar[];
  /** Secret value versions for redaction only; same presence and handling rules as `run_env`. */
  run_env_redact?: ClaimRunEnvRedact[];
}

/** One resolved run environment variable on a claim (api workersvc.ClaimRunEnvVar). */
export interface ClaimRunEnvVar {
  var_id: string;
  scope: "repo" | "user";
  rev: number;
  name: string;
  value: string;
  secret: boolean;
  description: string;
}

/** One secret value version for redaction only (api workersvc.ClaimRunEnvRedact). */
export interface ClaimRunEnvRedact {
  var_id: string;
  scope: "repo" | "user";
  rev: number;
  name: string;
  value: string;
}

/** Body of the run-env redact maintenance endpoint (api workersvc.RunEnvRedactResponse). When
 *  `protected` is false there are no versions. */
export interface RunEnvRedactResponse {
  protected: boolean;
  versions?: ClaimRunEnvRedact[];
}

/** One mapped gateway model of a provider's model map: the gateway model name, an optional
 *  context window in tokens and an optional per-model reasoning effort (api/internal/providers
 *  ModelEntry). Absent `effort` means no per-model choice. */
export interface ClaimProviderModel {
  model: string;
  context_window?: number;
  effort?: ProviderModelEffort;
}

/** The provider binding a provider-bound claim carries (api/internal/workersvc ClaimProviderBinding;
 *  PRD #4320 module 5): the frozen provider revision, the destination (`base_url`, an operator
 *  allowlist entry), the auth style and the usable gateway key (`credential`: never logged).
 *  `model_map` keys are the Claude aliases `opus`, `sonnet`, `haiku` (always present) and `fable`. */
export interface ClaimClaudeProviderBinding {
  provider_id: string;
  revision: number;
  engine: "claude";
  protocol: "anthropic_messages";
  base_url: string;
  auth_style: "bearer" | "x_api_key";
  credential: string;
  model_map: {
    opus?: ClaimProviderModel;
    sonnet?: ClaimProviderModel;
    haiku: ClaimProviderModel;
    fable?: ClaimProviderModel;
  };
}

/** Codex provider wire contract. The worker accepts it only when its registration advertised
 *  codex_provider_v1 with the Codex harness and runtime v2 (client.ts requireProviderCapability). */
export interface ClaimCodexProviderBinding {
  provider_id: string;
  revision: number;
  engine: "codex";
  protocol: "openai_responses";
  base_url: string;
  auth_style: "bearer";
  credential: string;
  model_map: { default: ClaimProviderModel } & Partial<Record<
    "gpt-6-astra" | "gpt-5.6-sol" | "gpt-6-sol" | "gpt-6.1-sol" | "gpt-6.2-sol" | "gpt-6.2-astra" | "gpt-6.3-astra" | "gpt-6-luna", ClaimProviderModel>>;
}

export type ClaimProviderBinding = ClaimClaudeProviderBinding | ClaimCodexProviderBinding;

/** PRD #3244: provenance tokens of a lead agent's requested model / effort. Closed sets, pinned to
 *  `vocabulary.model_sources` / `effort_sources` in fixtures/lead-config/contract.json (the Go
 *  `leadcfg` package is the server twin). */
export type LeadModelSource =
  | "run_override" | "schedule_pin" | "user_planning_default" | "user_default" | "template" | "builtin";
export type LeadEffortSource =
  | "run_override" | "user_planning_default" | "user_default" | "template" | "builtin";

/** PRD #3244: the body of POST /api/worker/runs/{id}/lead-config (api/internal/apitypes
 *  LeadConfigReportRequest). The server schema is closed (unknown fields are a 400) and the four
 *  observed fields are always sent, null until observed. */
export interface LeadConfigReportBody {
  claim_generation: number;
  phase: "plan" | "implement";
  phase_entry: number;
  seq: number;
  truncated: boolean;
  requested_model: string | null;
  requested_model_source: LeadModelSource;
  requested_effort: string | null;
  requested_effort_mode: "explicit" | "runtime_default";
  requested_effort_source: LeadEffortSource;
  observed_model: string | null;
  observed_model_evidence: string | null;
  observed_effort: string | null;
  observed_effort_evidence: string | null;
}

/** Issue #3251: the body of POST /api/worker/runs/{id}/codex-catalog-default. The server schema is
 *  closed (unknown fields are a 400). */
export interface CodexCatalogDefaultBody {
  claim_generation: number;
  catalog_context: string;
  model: string;
  runtime_version: string;
  default_effort: string;
}

/** Per-run caps the server may push down (PRD §Configuration). Advisory in M2.
 *  Field names + units match M1's claim.go: timeouts are in *seconds*; any
 *  future ms consumer converts at the use site. */
export interface ClaimConfig {
  /** Prompt-run output mode, frozen at fire time by the server: "issues" or "mr". Absent on
   *  older servers, legacy runs and unscheduled prompt runs. */
  output_mode?: string;
  run_timeout_seconds?: number;
  idle_timeout_seconds?: number;
  /** PRD #517 M5: the interactive-task park idle backstop (env WORKER_TASK_IDLE_TIMEOUT).
   *  How long a parked interactive task waits at awaiting_followup for the next follow-up
   *  before the worker gracefully finalizes (push, MR iff open_mr) → completed. Present
   *  only on an interactive task claim; absent ⇒ the worker's TASK_FOLLOWUP_IDLE_MS
   *  constant (30m). Seconds, converted to ms at the park site. */
  task_idle_timeout_seconds?: number;
  max_iterations?: number;
  /** Only version 1 supports iteration parking; absent or unknown versions are unsupported. */
  iteration_park_version?: number;
  /** Bound on plan-revision rounds at the approval gate (PRD #41, env
   *  PLAN_MAX_REVISIONS). The worker enforces the same cap the server does. */
  plan_max_revisions?: number;
  /** PRD #88 clarification bounds: how many times one run may stop to ask the human,
   *  and the cumulative time parked at awaiting_input (per worker execution) before the
   *  run fails "clarification timed out".
   *  Both enforced worker-side (a question is an in-process ask_user signal, so unlike
   *  a revise_plan there is no input row for the server to count) but configured
   *  server-side and shipped here, because a worker env var is unreachable on hosted
   *  k8s. Absent or <= 0 from an older server ⇒ the worker's own defaults. */
  question_max?: number;
  question_timeout_seconds?: number;
  /** PRD #1226 M5 (D6): the live owner-decision window (seconds) before a completion-blocked
   *  run parks. The worker's completion-question timer uses THIS instead of
   *  question_timeout_seconds for the completion hold. Default 900s; consumed in a later unit.
   *  Absent or <= 0 from an older server ⇒ the worker falls back to its own default. */
  completion_hold_window_seconds?: number;
  /** PRD #1909 D1: the server's job-input limits, on a job claim only (one file's bytes, files per
   *  job, total bytes per job). Optional: a job runner clamps them to its own fixed ceilings and
   *  uses the ceilings alone when they are absent (an older server). */
  job_input_file_max_bytes?: number;
  job_inputs_max_files?: number;
  job_inputs_max_bytes?: number;
  /** The run owner's per-user default model (PRD #17). When present it overrides
   *  the lead template's model for the main thread; absent when the owner set no
   *  default, so the worker falls back to the lead template's model. */
  default_model?: string;
  /** The run owner's per-user default reasoning effort (PRD #617). When present it
   *  is applied to the SDK's top-level `Options.effort` for the main thread and
   *  inherited by the implement-turn/subagent options via the baseOptions spread. The
   *  API populates this on issue/chat claims with the owner's explicit choice,
   *  or the uzi default `medium` for an owner who never chose (issue #1157); it is
   *  absent for a Runtime default preference (#3247) and from an un-upgraded API, in which case the worker omits the key and
   *  the SDK applies its own fallback (the worker adds no default of its own). Typed as
   *  the SDK's own EffortLevel so the worker tracks the SDK's closed set (mirror of the
   *  Go `agenttmpl.EffortLevels` and the web EffortSelect list — no shared source, keep
   *  in lockstep). */
  default_effort?: EffortLevel;
  /** PRD #3244: where `default_model` came from. Present only when `default_model` shipped on a
   *  lead-lane claim; closed set pinned to fixtures/lead-config/contract.json. */
  default_model_source?: LeadModelSource;
  /** PRD #3244: where `default_effort` (or its absence) came from. Always present on a lead-lane
   *  claim of an upgraded API, which makes it the worker's lead-config reporting activation signal. */
  default_effort_source?: LeadEffortSource;
  /** Issue #5115: true only when the source that supplied `default_effort` is uzi's own built-in
   *  default, so a provider model-map level may replace it. A run override, template pin,
   *  eval candidate pin, explicit reviewer effort, the owner's account level and the owner's Runtime
   *  default are explicit and leave it absent. Carried on every claim that ships an effort except a
   *  cross-check checker (its `cross_check.effort_source` decides). Absent from an older API. */
  default_effort_builtin?: boolean;
  /** PRD #3252: the Claude lead's planning-phase model/effort, present only on a Claude lead-lane
   *  claim whose owner/schedule configured a planning value. Each key resolves independently:
   *  an absent key means the planning phase uses the implement value. Sources are omitted when empty. */
  plan_phase?: {
    model?: string;
    effort?: EffortLevel;
    model_source?: LeadModelSource;
    effort_source?: LeadEffortSource;
    /** Issue #5115: true only when the plan pair's own winning effort source is the built-in default
     *  (a planning default is explicit; a copied implement effort carries its built-in-ness). */
    effort_builtin?: boolean;
  };
  /** Issue #3251: the opaque catalog context (64 lowercase hex) of a Codex lead-lane claim with a
   *  complete credential binding; echoed verbatim when reporting the catalog default effort. */
  codex_catalog_context?: string;
  /** The run owner's AI-attribution opt-out (issue #916), read live per claim. When
   *  false, the worker suppresses the Agent SDK's Co-Authored-By: Claude commit trailer
   *  for this run. Always sent by an upgraded server (NOT null); absent on an older
   *  server ⇒ treat as true (attribution on, today's behavior). */
  attribution_enabled?: boolean;
  /** PRD #305: apply the run's resolved model to every subagent, overriding pins,
   *  across both rosters. Absent/false = pins win (today's behavior). */
  override_subagent_model?: boolean;
  /** Skill caps the server configured (PRD #16), delivered so the worker enforces
   *  the same limits (no drift): skill_max_bytes bounds a skill body (applied to
   *  repo-borne skills worker-side), skills_max_per_run bounds the combined
   *  delivered ∪ repo union (re-enforced worker-side, M4/M6). */
  skill_max_bytes?: number;
  skills_max_per_run?: number;
  /** Tier-1 tool packages (PRD #18 M3): the resolved, allowlist-validated devbox
   *  package list the worker provisions before the SDK starts. Empty/absent ⇒ no
   *  provisioning (today's behavior). The server resolves this; the worker only
   *  installs it (in a secret-scrubbed subprocess). */
  tool_packages?: string[];
  /** PRD #71 M5: server-produced protected CI-config paths (globs) for THIS ci_fix
   *  run — the static CI_AUTOFIX_CONFIG_PATHS defaults unioned with the project's
   *  configured ci_config_path. The pre-push guard refuses an AUTO-approved ci_fix
   *  diff that touches any of these. omitted/empty for non-ci_fix runs. */
  ci_config_paths?: string[];
  /** Default-branch CI repair runs: when true the worker refuses, at the early check and again
   *  immediately before the final push, any diff that touches a protected CI-config path (the
   *  claim's ci_config_paths unioned with the worker floor), whether or not a human approved the
   *  plan. Absent/false for every other run. */
  ci_config_guard?: boolean;
  /** Repo devbox.json packages opt-in (PRD #18 M5): whether the worker may union
   *  the repo's own devbox.json packages (packages-only) into the provisioned set.
   *  Delivered from M3 but always false until M5 wires the per-repo toggle. */
  repo_devbox_opt_in?: boolean;
  /** The server's Decision 6 denylist BASE NAMES (PRD #123 M1b), delivered so the
   *  worker applies the same credential-CLI policy to TIER-2 (repo devbox.json opt-in)
   *  packages — the server filters those by shape only, so they are never
   *  denylist-checked server-side. The worker drops any tier-2 package whose base name
   *  is in this set before provisioning (repo-tools.ts filterDeniedPackages). Tier-1
   *  (tool_packages) is already denylist-checked server-side and is NEVER filtered
   *  locally. Absent on an older server ⇒ undefined ⇒ no filtering (today's behavior). */
  denied_tool_packages?: string[];
  /** PRD #1226 M3 (D1/D2): the completion-interlock discriminator. Non-nil (value 1 today)
   *  ⇒ this run is INTERLOCKED and the worker must run the structural completion protocol
   *  (checkpoint-first same-lead attempt loop, permit before PR). Read straight off
   *  runs.completion_contract_version, stamped at CreateRun (M1) when the completion-interlock
   *  switch is on (default on since #1626) for an unseeded Claude or Codex issue run. This is
   *  WORKER-ONLY claim config — deliberately NOT on the web RunDTO. Absent (a legacy,
   *  seeded or switch-off run) ⇒ the worker runs the legacy path, byte-identical to today. */
  completion_contract_version?: number;
  /** Persisted declaration only; never changes the frozen completion scope. */
  non_closing?: { reason: string };
  /** PRD #1226 M4 (D5): the FROZEN structural completion-contract revision, read straight off
   *  runs.contract_revision. The worker echoes it VERBATIM in its completion permit request so
   *  the server can reject a revision drift. WORKER-ONLY claim config (NOT the web RunDTO).
   *  Absent (a legacy/non-interlocked run, or a contract not yet frozen) ⇒ no permit request. */
  contract_revision?: number;
  /** PRD #1227 M2/M3: a WORKER-ONLY projection of the run's FROZEN completion contract's
   *  owner decisions (server M2a — claim.go / claim_assembly.go). `deferred` drives the
   *  partial-delivery MR (each owner-deferred milestone, PRD #1227 D2): a run with a
   *  non-empty `deferred` is a `scope_reduced` partial that renders `[partial]`, lists the
   *  deferred milestones with the owner's reason, and NEVER closes the issue. `accepted`
   *  drives the accept warning block (owner-waived unmet criteria, PRD #1227 D3): each
   *  accepted criterion is named by id + text + reason in a warning block, present even on
   *  a closing PR. Both arrays are omitempty and `completion_scope` is omitted ENTIRELY for
   *  a non-reduced run, so the worker MUST treat absent/empty as "no partial, no accept"
   *  (a normal run's rendering is byte-identical to today). */
  completion_scope?: {
    deferred?: { milestone_id: string; title: string; reason: string }[];
    accepted?: { id: string; milestone_id: string; text: string; reason: string }[];
  };
  /** PRD #1230 M4 (dormant): the frozen, human-authorized maintainer-pending projection, decoded
   *  strictly by the claim parser (a malformed value fails the claim). Never completion evidence. */
  completion_pending?: import("./completion-pending.js").CompletionPending;
}

/**
 * A single milestone in a plan's breakdown (PRD #122 M1). `id` is a short stable
 * handle (e.g. "m1") the lead assigns; `title` is a terse human label. The pair is
 * the whole wire shape — additive, optional, and validated server-side (Decision
 * 12); a worker-side cap is hygiene only, never the authoritative control.
 */
export interface Milestone {
  id: string;
  title: string;
}

/**
 * PRD #929 M2: a structured proposal a scheduled `prompt` run's agent conveys on
 * `signal_done` so the server can file it as a forge issue. `title` is the issue
 * title and `body` its Markdown body. Both are model-authored, UNTRUSTED text; the
 * worker forwards them verbatim on the completion report and the api is the
 * authoritative control (it validates/scrubs before filing). Omitted entirely when
 * the run produced no proposal — a normal/mr-mode run's wire shape is unchanged.
 */
export interface Proposal {
  title: string;
  body: string;
}

/**
 * The lead's live progress over the frozen milestone list (PRD #122 M2). `completed`
 * and `in_progress` are sets of milestone ids the lead reports as it works; the server
 * unions `completed` (monotone, Decision 3) and overwrites `in_progress`. Reported on
 * `running` state reports only, fire-and-forget — an informational field never fails a
 * run. The worker carries these unchanged from the `report_progress` signal to the wire;
 * the api is the authority on membership + shape (Decision 12).
 */
export interface MilestoneProgress {
  completed: string[];
  in_progress: string[];
  /**
   * PRD #1224 M1: the lead's OPTIONAL per-in-progress-milestone agent attribution.
   * Present only when the lead declared it on `report_progress`; absent otherwise, so a
   * run that declares nothing behaves exactly as today. Rides `running` reports only,
   * alongside `milestones_in_progress`. The api is the authority on validation.
   */
  milestones_agents?: MilestoneAgent[];
}

/**
 * PRD #1224 M1: one lead-declared attribution linking an in-progress milestone to the
 * agent working it. `agent` is the EXACT `subagent_type` identifier the lead passed to
 * its Agent/Task dispatch — the only value that byte-matches the server's
 * `current_activity.agent` (which is derived from `subagent_type`), so it is what the
 * server joins on; it is stored byte-exact and must NOT be transformed beyond trimming.
 * `agent_label` is optional short display text. Subagents never declare this (the
 * `isSubagentFrame` firewall keeps holding); the api is the authority on validation.
 */
export interface MilestoneAgent {
  id: string;
  agent: string;
  agent_label?: string;
}

/**
 * The server-computed effective per-run budget (PRD #122 M2, Decision 5/5b), read off
 * a state-report ACK and applied by the implement loop. Both optional: a field absent
 * means "no update for this dimension, keep the worker's current budget". `maxIterations`
 * is the total implement/review turn ceiling scaled by milestone count; `wallSeconds` is
 * the effective wall-clock the sweeper enforces, mirrored here as the worker's own soft
 * reference so a legitimately-scaled run does not self-trip its wall.
 */
export interface IterationBudget {
  /** Server-confirmed count off the same running ACK: zero permits stall eligibility;
   * positive counts route later wall exhaustion to a hold. Absent means unknown. */
  completionAttempts?: number;
  usedWallSeconds?: number;
  maxIterations?: number;
  wallSeconds?: number;
  /**
   * PRD #1189 M1 (D6): the run's TOTAL wall-clock budget the server serves — COALESCE(
   * budget_wall_seconds, RUN_TIMEOUT) + budget_extension_seconds — off the SAME running-report
   * ACK as `wallSeconds`. When present it is the authoritative served wall; the sdk-executor
   * re-arms its hard wall UPWARD to it (only ever grows) so an owner-granted extension lifts the
   * wall of a run already executing and it does not self-trip REASON_WALL at the frozen budget.
   * Absent ⇒ an older server that does not serve the total; the executor falls back to
   * `wallSeconds` for back-compat.
   */
  totalWallSeconds?: number;
  /**
   * The operator scope ceiling and the server's fresh completed-milestone count (PRD #634
   * M2), carried off the SAME running-report ACK as the budget fields. m3's loop-top honor
   * gate reads them to decide whether the run may start another milestone. `completedCount`
   * is `run.milestones_completed.length`; `scopeCeiling` absent ⇒ unbounded. Both optional,
   * carried through the same delivery seam as the budget so a scope directive rides the live
   * ACK and a re-claim alike.
   */
  scopeCeiling?: number;
  completedCount?: number;
  /** Issue #1514: the ids behind `completedCount` (`run.milestones_completed`), so the done-exit scope
   *  cap can union them with the ids this run declared locally. Absent when the server sent no array. */
  completedIds?: string[];
  /** PRD #1190 M2: the server-decided pause boundary, carried off the SAME running-report ACK
   *  as the budget/scope fields (StateAck.pauseRequested). m2's loop-top pause branch reads it
   *  to decide whether to park the run at this boundary; the worker honours the boolean and the
   *  server owns the rule (Decision 4). Absent ⇒ no pause requested this iteration. */
  pauseRequested?: boolean;
  /** PRD #1226 M4 (D3): the server-decided one-shot steer that a LIVE post-attempt run past its
   *  wall must enter the completion hold, carried off the SAME running-report ACK as the
   *  pause/budget fields (StateAck.budgetExhausted, the DTO's `completion_budget_exhausted`).
   *  Same delivery seam as `pauseRequested`; absent ⇒ no budget-exhausted steer this iteration. */
  budgetExhausted?: boolean;
}

/** One server-assessed issue comment, snapshotted at run creation.
 *  Eligible bodies and withheld placeholders remain UNTRUSTED data. */
export interface IssueCommentSnapshot {
  author_username: string;
  author_forge_user_id: number;
  /** RFC3339. */
  created_at: string;
  body: string;
  reason?: "author_not_eligible" | "permission_unknown";
}

/** Version 2 carries server-filtered comments: only uzi's own bot is excluded by
 *  identity; other authors are assessed by the API. Empty/unknown threads may be
 *  present. Missing/unsupported versions render unknown-permission placeholders.
 *  `truncated` marks clipping after assessment of the complete fetched thread. */
export interface IssueCommentsSnapshot {
  version?: number;
  withheld?: boolean;
  unknown?: boolean;
  comments: IssueCommentSnapshot[];
  truncated: boolean;
}

/** One MR review comment, snapshotted for an mr_rework run (PRD #700 M2). Mirrors
 *  IssueCommentSnapshot with the extra fields the detector (M3) and worker (M4) need:
 *  the monotonic forge `id` (the high-water anchor), the diff anchor (`path`/`line`),
 *  the reply/resolve thread ids, the `head_sha` the comment was written against, and
 *  the review state. Bodies are UNTRUSTED, attacker-influenceable free text. */
export interface ReviewCommentSnapshot {
  id: number;
  author_username: string;
  author_forge_user_id: number;
  /** RFC3339. */
  created_at: string;
  body: string;
  /** Diff file path for an inline comment; null for a review-summary/top-level note. */
  path: string | null;
  /** Diff line for an inline comment; null for a review-summary/top-level note. */
  line: number | null;
  /** Reply anchor: GitLab discussion id, GitHub REST databaseId, or Forgejo comment id. */
  reply_id: string;
  /** Resolve anchor: GitLab discussion id or GitHub GraphQL thread node id; empty on Forgejo. */
  resolve_id: string;
  /** The diff head SHA the comment was written against (staleness gate); may be empty. */
  head_sha: string;
  /** "inline" for a diff-line comment, "summary" for a review-summary/top-level note. */
  review_state: string;
}

/** The bounded, bot-self-filtered snapshot of an MR's review comments carried on an
 *  mr_rework claim (PRD #700 M2). Absent for a non-mr_rework kind and a connection with
 *  an unknown bot id (D9). `truncated` is set when the thread was clipped. */
export interface ReviewCommentsSnapshot {
  /** 2 for snapshots produced with author-eligibility filtering; absent/other for legacy
   *  snapshots, which the server replays as an empty comments list. */
  version?: number;
  /** Count of comments omitted because the author is not an eligible collaborator. */
  withheld_not_eligible?: number;
  /** Count of comments omitted because the author's permission lookup failed. */
  withheld_unknown?: number;
  comments: ReviewCommentSnapshot[];
  truncated: boolean;
}

/** One structured finding of a job result (PRD #1908): POST /worker/runs/{id}/job-result. `url`
 *  and `file` are mutually exclusive; `line` requires `file`. */
export interface JobFindingBody {
  severity: "info" | "warning" | "error";
  message_md: string;
  url?: string;
  file?: string;
  line?: number;
}

/** The job runner's result POST body (PRD #1908). The api decodes it strictly (unknown fields are
 *  refused) and REQUIRES `claim_generation`, the fence against a stale flight of the same run. */
export interface JobResultRequest {
  claim_generation: number;
  status: string;
  report_md: string;
  findings: JobFindingBody[];
  /** The output files the worker dropped itself (PRD #1909 M4): the api records each as a refusal
   *  the caller can read. Omitted when there are none. */
  refused_outputs?: JobRefusedOutput[];
}

/** One output the worker dropped: its display name and why (the api's fixed allowlist). */
export interface JobRefusedOutput {
  display_name: string;
  reason: "worker_empty" | "worker_too_large" | "worker_unreadable" | "worker_upload_failed" | "worker_busy";
}

/** The metadata of one output-file upload (PRD #1909 M4): the `X-Uzi-Job-File` header of
 *  POST /worker/runs/{id}/files, whose body is the file's raw bytes. `claim_generation` is the
 *  fence, `size` and `sha256` are what the api verifies against the streamed bytes. */
export interface JobFileUploadMeta {
  claim_generation: number;
  display_name: string;
  size: number;
  sha256: string;
}

/** The api's answer to a stored output (mirrors apitypes.V1FileDTO): 201 for a new file, 200
 *  when a retry found the file its first attempt stored. */
export interface JobFileUploadResponse {
  id: string;
  display_name: string;
  storage_name: string;
  content_type: string;
  byte_size: number;
  sha256: string;
  state: string;
  expires_at: string | null;
}

/** One named input document of a job (PRD #1908). */
export interface ClaimJobInput {
  name: string;
  content: string;
}

/** One attached input file of a job (PRD #1909 D8; mirrors workersvc.ClaimJobFile). `name` is the
 *  storage name `<sha256>.<ext>` the file lands under in `inputs/`; `display_name` is the
 *  uploader's label and is UNTRUSTED text. */
export interface ClaimJobFile {
  id: string;
  name: string;
  display_name: string;
  size: number;
  sha256: string;
  content_type: string;
}

/** The job block of a kind="job" claim (PRD #1908). */
export interface ClaimJob {
  type: string;
  title: string;
  prompt: string;
  inputs: ClaimJobInput[];
  /** PRD #1909: the attached input files; absent from an older server's claim. */
  files?: ClaimJobFile[];
}

/**
 * Response body of a successful (200) claim.
 *
 * The server also sends top-level run fields the worker does not consume
 * (status, iteration_count, requeue_count); they are ignored here.
 *
 * `plan_md` used to be in that ignored list and no longer is — PRD #35's resume
 * path consumes it, so it is declared below.
 */
/** Server-stored, bounded plan candidate for one live read-only child claim. */
export interface ClaimOwnerSteering {
  /** Canonical v1 snapshot JSON text. */
  snapshot: string;
  /** Lowercase hex sha256 of `snapshot`. */
  digest: string;
}

export interface ClaimPlanCrossCheck {
  candidate_identity_version?: "semantic_v1";
  semantic_candidate?: ReturnType<typeof import("./semantic-plan.js").parseSemanticCandidate>;
  /** Independent provenance from the captured server snapshot; absent on legacy claims. */
  model_source?: "pin" | "worker default";
  effort_source?: "pin" | "worker default" | "cross-check default";
  stage: "plan";
  lead_run_id: string;
  round: number;
  candidate_digest: string;
  deadline_at: string;
  plan_md: string;
  milestones: Milestone[];
  required_capabilities: string[];
  required_tools: string[];
  size_class: string;
  base_commit: string;
  planning_diff: string;
  /** Plan stage only: the server's claim-time repository-instructions consent for this check. */
  plan_repo_instructions_enabled?: boolean;
  /** Plan stage only; server-derived from the lead row; optional; selects the self-improvement
   *  coverage rule in the plan checker brief; never read from fenced data. */
  lead_kind?: "self_improve";
  /** Worker-produced from the bare repository at base_commit, never accepted from the server. */
  repo_instructions_evidence?: import("./plan-cross-check-instructions.js").PlanRepoInstructionsEvidence;
}

export interface ClaimCodeCrossCheck extends Omit<ClaimPlanCrossCheck, "stage" | "planning_diff" | "plan_repo_instructions_enabled" | "repo_instructions_evidence" | "lead_kind"> {
  coverage_supported?: boolean;
  /** Computed locally from Git, never trusted from a server claim. */
  code_inventory?: import("./code-cross-check-coverage.js").CodeInventory;
  stage: "code";
  head_commit: string;
  /** Fresh default tip bound independently of repository-instructions consent; absent on legacy claims. */
  repo_instructions_commit?: string;
  code_context: unknown;
  guidance_snapshot: string;
  /** Frozen repository-instructions consent and text (PRD #2170); text is "" unless enabled. */
  repo_instructions_enabled?: boolean;
  repo_instructions_text?: string;
  custom_guidance_applied?: boolean;
  /** sha256 hex of guidance_snapshot / repo_instructions_text, verified by decodeCrossCheckClaim. */
  guidance_digest?: string;
  repo_instructions_digest?: string;
  /** Worker-produced bounded evidence, never accepted from the server. */
  code_diff?: string;
  planning_diff?: string;
}

/** CI repair evidence wire types mirror workersvc.ClaimCIRepair and ciartifacts. */
export interface CIArtifactExecution {
  run_id: number;
  repository_id: number;
  head_repository_id?: number;
  workflow_key: string;
  workflow?: string;
  sha: string;
  branch: string;
  updated_at: string;
  attempt?: number | null;
}

export interface CIArtifactEntry {
  artifact_name?: string;
  path?: string;
  compressed_size?: number;
  uncompressed_size?: number;
  summary?: boolean;
  artifact_id: string;
  entry_ordinal: number;
  label: string;
  shortened?: boolean;
  status: "kept" | "skipped";
  reason?: string;
  manifest_id?: string;
  name?: string;
  size?: number;
  sha256?: string;
}

export interface CIArtifactManifest {
  execution?: CIArtifactExecution | null;
  reasons?: string[] | null;
  omitted_kept_aliases?: number;
  entries: CIArtifactEntry[];
  omitted?: number | null;
  uninspected?: boolean;
}

export interface ClaimCIRepairFile {
  /** Canonical job_file UUID; aliases in manifest.entries share this ID. */
  manifest_id: string;
  name: string;
  size: number;
  sha256: string;
}

export interface ClaimCIRepair {
  manifest: CIArtifactManifest;
  input_files: ClaimCIRepairFile[];
}

/** Episode state carried by current APIs; absent on legacy claims. A null policy
 *  means the episode has not frozen an opt-in policy yet, never authorization. */
export interface ClaimMemoryState {
  memory_episode?: number;
  memory_intervention_count?: number;
  memory_policy?: MemoryPolicy | null;
  /** issue #3639: the server's reference to the settled memory park it stored for this worker incarnation. Keyed by
   *  the PARKED generation (`claim_generation` names the park, not the current claim); sent on every later claim
   *  until a foreign claim or a newer park supersedes it. A claim carrying a malformed one has it removed by the
   *  client decode. The runner compares it against its own park entry; it grants no authority by itself. */
  memory_park_reference?: MemoryParkReference;
}

/** issue #3639: `settlement_sha256` is the lowercase hex sha256 of the exact bytes the worker posted. */
export interface MemoryParkReference {
  claim_generation: number;
  memory_episode: number;
  worker_id: string;
  register_nonce: string;
  settlement_sha256: string;
}

export interface ForgeOriginReservation {
  incarnation: string;
  version: number;
  observation_version: number;
}

export interface ClaimResponse extends ClaimMemoryState {
  /** Optional negotiated telemetry token; grants no execution or custody authority. */
  forge_origin_reservation?: ForgeOriginReservation;
  /** Issue #1324 D9: the half-open API-origin reservation of this claim, sent only to a worker that
   *  advertised forge_api_success_v1. Echoed on a successful direct forge API call; grants no authority. */
  forge_api_origin_reservation?: ForgeOriginReservation;
  /** Issue #4628: the fresh resume transfer this claim took (api `FreshResumePayload`), sent only to a
   *  worker that advertised fresh_resume_v1. `capture_id` is set for kind `capture`, `checkpoint_ref` for
   *  kind `checkpoint_ref`. Decode it with decodeFreshResumeClaim (fresh-resume.ts). */
  fresh_resume?: unknown;
  /** Issue #1324: the active publication intent, sent only to a publication_resume_v1 worker while an
   *  enrollment is active (api `PublicationResumePayload`). `intent` and `handoff` are opaque here; parse
   *  them with parseClaimPublicationResume (publication-intent.ts), which throws a typed mismatch. */
  publication_resume?: {
    enrollment_seq: number;
    candidate_seq: number;
    intent: unknown;
    handoff?: unknown;
  };
  /** Server row only; no production enrollment writer in M2. */
  semantic_planning?: import("./semantic-plan.js").SemanticPlanning;
  /** Guarded prompt repair inputs; metadata is untrusted. */
  ci_repair?: ClaimCIRepair;
  /** True iff the worker advertised park_run_v1; absent means false, independent of phase. */
  park_run_supported?: boolean;
  /** Protection requires this exact-generation assertion AND recovery_inventory_v1. */
  inventory_guarded?: boolean;
  /** Compact policy hold: this claim may only continue the earlier conversation. The worker re-holds
   *  instead of starting a fresh one. Normalized by normalizePolicyPreserveClaim. */
  policy_preserve_only?: boolean;
  /** A resolved policy episode has Resume guidance still owed. Selects the initial input-delivery
   *  barrier even for a headless fresh_from_saved_work continuation; grants no Fresh/session authority.
   *  Modern applied-but-unincluded inputs remain pending. Absent on ordinary claims and after inclusion.
   *  Old APIs omit it and keep the earlier behavior. */
  policy_resume_inputs_pending?: boolean;
  /** A resolved policy episode has not reported its fresh session yet. Replay earlier owner context
   *  for its first planning request; this grants no Fresh/session permission. Omitted otherwise. */
  policy_resume_context_pending?: boolean;
  /** The head the held work must still contain (lowercase 40/64 hex). "" means the server sent a
   *  malformed value; absent means the hold captured no head (degraded capture). */
  policy_expected_head?: string;
  /** Set only on a claim that is NOT preserve-only, after an owner fresh_from_saved_work Resume while a
   *  required head remains (lowercase 40/64 hex). "" means a malformed value (missing saved work);
   *  absent means no requirement. Normalized by normalizePolicyPreserveClaim. */
  policy_saved_work_head?: string;
  /** Only on the one claim that consumed the owner's compatible-lane one-claim Fresh authorization while
   *  no new conversation is confirmed: the worker may start exactly one new conversation for it. Anything
   *  but `true` is dropped by normalizePolicyPreserveClaim (no fresh allowed). */
  policy_fresh_session?: boolean;
  /** A later claim of a preserving run whose consumed Fresh authorization never confirmed a new
   *  conversation: re-hold (fresh_start_uncertain), never resume or start a conversation. */
  policy_fresh_unconfirmed?: boolean;
  cross_check?: ClaimPlanCrossCheck | ClaimCodeCrossCheck;
  /** Frozen owner steering for a plan cross-check (issue #3841); decoded by decodeOwnerSteering. */
  cross_check_owner_steering?: ClaimOwnerSteering;
  run_id: string;
  /** Run kind (PRD #6). "issue": work issue_iid's card. "ci_fix": diagnose + fix
   *  the failed `pipeline`. Absent on older servers ⇒ treat as "issue". */
  kind?: RunKind;
  /** The worked issue for an issue run; null for a ci_fix run (no issue). */
  issue_iid: number | null;
  /** PRD 4173: present only for an issue run on a repo linked to an external issue tracker (the
   *  issue's key, e.g. "ABC-12"); `issue_iid` is then that issue's number in its project and `#<iid>`
   *  on the code host is an unrelated forge issue. Its presence (any value) makes the run non-closing
   *  and names the issue by key (linkedIssueKey in linked-issue.ts); client.ts normalises a present
   *  non-string to "". Absent for every other run. */
  issue_key?: string;
  /** Snapshotted at queue time so the run is self-contained (PRD §Schema). For a
   *  ci_fix run these carry a synthesized summary, not a real issue. */
  issue_title: string;
  issue_description: string;
  /** PRD #381: the bounded, bot/system-filtered snapshot of the issue's human
   *  comments, taken at run creation next to `issue_description`. Absent/null for a
   *  comment-less issue, a non-issue kind, and a connection with an unknown bot id
   *  (D9). The bodies are UNTRUSTED, multi-author, attacker-influenceable text;
   *  prompt.ts renders them under a per-prompt nonce fence (D5). */
  issue_comments?: IssueCommentsSnapshot | null;
  /** PRD #700 M2: the bounded, bot-self-filtered snapshot of an MR's review comments
   *  (human + third-party review bots like CodeRabbit), carried on an mr_rework claim.
   *  Absent/null for every non-mr_rework kind and a connection with an unknown bot id
   *  (D9). Bodies are UNTRUSTED, multi-author, attacker-influenceable text; prompt.ts
   *  (M4) renders them under a per-prompt nonce fence. */
  review_comments?: ReviewCommentsSnapshot | null;
  /** The failed-pipeline snapshot for a ci_fix run (PRD #6): what the agent
   *  diagnoses + fixes. Present only for kind="ci_fix". Log tails are UNTRUSTED
   *  data — quoted evidence, never instructions. */
  pipeline?: ClaimPipeline | null;
  /** PRD #1908: the job block of a kind="job" claim (the repo-less run kind): the caller's job
   *  type, title, prompt and named input documents, in ordinal order. Present only for a job
   *  claim; a job claim carries no repo, forge PAT or memory, and its `skills` are ONLY the
   *  approved skills of the product that started the job (PRD #1909 D9; none for a uzc_ job).
   *  The prompt and input contents are UNTRUSTED caller text. */
  job?: ClaimJob;
  /** Initial claim assertion for organization-funded Codex eval output screening. */
  organization_output_guard_required?: boolean;
  /** Issue #5142: `wall_deadline_at` is an RFC3339Nano UTC string the worker echoes back byte for byte
   *  (never re-serialised from a Date). `wall_extendable: true` is the server's marker that this claim's wall
   *  can be moved while the trial runs (`eval_wall_extend_v1`); an older API omits it. */
  eval_trial?: { base_sha: string; wall_deadline_at: string; wall_extendable?: boolean };
  /** PRD #1908: the job's wall-clock budget in seconds; the job runner aborts and reports
   *  failed at this bound. Present only on a job claim. */
  budget_wall_seconds?: number;
  repo: ClaimRepo;
  secrets: ClaimSecrets;
  /** Existing branch on resume/attach; usually `agent/issue-{iid}`. */
  branch?: string | null;
  /** SDK session to resume; null/absent when no session is delivered. */
  session_id?: string | null;
  /** Claude wall resume without a proven replacement session (issue #5155). The server sends it only
   *  to a worker advertising `planning_wall_fresh_v1` (issue #5207). */
  planning_wall_fresh?: boolean;
  /** Resume: the tip THIS run last published to its checkpoint ref (owner-anchor).
   *  Adoption of refs/uzi-checkpoints/<checkpoint-key> requires the remote tip to equal this. */
  checkpoint_tip?: string | null;
  /** Server-authorized immutable v1 coordinates; validated before any checkpoint use. */
  checkpoint_coordinates?: unknown;
  /** Explicit false proves no outstanding task write; omitted or malformed is unknown. */
  checkpoint_write_unresolved?: boolean;
  /** issue #3194: the source a flight of THIS run published after its `--require-base` guard
   *  accepted (set-only server-side). A continuation may adopt exactly this content. */
  checkpoint_attested_source?: string | null;
  /** High-water mark of run_messages.seq; the worker continues numbering here. */
  last_seq: number;
  /** The claim generation this claim was taken at (PRD #1349 M1, D2). The server already
   *  sends it (workersvc.ClaimPayload.ClaimGeneration); the generation-exact recovery
   *  reserve/release name it so a capture/release binds to the exact hold this claim opened.
   *  Optional so a pre-#1296 payload without it still decodes. */
  claim_generation?: number;
  /** Server recovery allowance; malformed values are ignored at the claim boundary. */
  worker_recovery_episode?: number;
  /** Raw owner resume grant; malformed or absent grants confer no adoption renewal. */
  worker_recovery_owner_episode?: number;
  /** Structured PRD #3 templates — the lead plus any subagents — consumed
   *  programmatically by M3 (mapped to SDK AgentDefinitions). M2 ignores them. */
  agents: AgentTemplate[];
  config?: ClaimConfig | null;
  /** The per-run skill union (PRD #16): every skill allocated to any template for
   *  this run's owner, deduped, precedence-resolved (user > global > builtin), and
   *  capped. The worker builds a local plugin dir from these and passes their names
   *  as the SDK's explicit top-level enable-list (M4). Always sent (possibly empty). */
  skills?: ClaimSkill[];
  /** Skills dropped during assembly (shadowed or over the cap), for the worker to
   *  log (PRD #16). Always sent (possibly empty). */
  skills_dropped?: ClaimSkillDrop[];
  /** Autopilot run (PRD #19): the worker resolves the plan gate with an approve
   *  verdict instead of parking at awaiting_approval. Top-level (read from the
   *  runs row), NOT inside config — config is instance caps, this is a per-run
   *  fact. Re-delivered on every resume/requeue of the same run (the server reads
   *  it from the row), so an unattended resume never hangs at the gate. */
  auto_approve?: boolean;
  /** PRD #2149 M1: this autopilot plan requires an opposite-family cross-check before
   *  implementation. The M1 worker parks it for human review while the checker is unavailable.
   *  Omitted by older servers and on runs without the requirement. */
  plan_cross_check_required?: boolean;
  /** PRD #3708: this human-gated run has its plan cross-checked BEFORE the ordinary human plan
   *  gate; every checker outcome, APPROVE included, still opens that gate. The api sends it only
   *  to a worker that advertises cross_check_gated_v1, so an older api or worker never sees it. */
  plan_cross_check_gated?: boolean;
  /** Independent code-check consent snapshot. Absent on older APIs means disabled. */
  code_cross_check_required?: boolean;
  /** PRD #2460 rework: additive api-capability signal that this server accepts a Codex lead's
   *  checked-plan submission. Absent on older servers, so a Codex lead parks as
   *  codex_lead_unsupported instead of submitting to an api that would refuse it. */
  plan_cross_check_codex_lead?: boolean;
  /** PRD #400 M2: gates whether a TASK run opens a merge request. Meaningful only for
   *  kind="task": a task ALWAYS pushes its branch back (the deliverable is commits the
   *  user pulls), but opens an MR only when this is true (`uzi handoff --mr`). Every
   *  other kind ignores it. Read from the runs row, so re-delivered on every resume like
   *  auto_approve. Absent on an older server ⇒ treat as false (no MR for a task). */
  open_mr?: boolean;
  /** PRD #517 M3: this TASK run is INTERACTIVE (`uzi handoff --interactive`). Meaningful
   *  only for kind="task": on `signal_done` the worker checkpoint-pushes and PARKS at
   *  `awaiting_followup` (instead of finalizing), blocking in-process for the next
   *  follow-up and resuming the SAME SDK session when it arrives. Every other kind ignores
   *  it. Read from the runs row, so re-delivered on every resume like `open_mr`/`auto_approve`.
   *  Absent on an older server ⇒ treat as false (a task finalizes on done, today's behavior). */
  interactive?: boolean;
  /** issue #552 M3: the durable runs.stop_kind='stopped' fact, re-delivered on every claim
   *  (derived server-side from the run row, like `open_question_id`). A graceful `uzi run
   *  stop` is consumed into the worker's in-memory stopRequested flag, which is LOST if the
   *  worker dies before winding the park down — the resumed worker's fresh SteeringChannel
   *  starts stopRequested=false and the already-consumed stop input re-delivers nothing, so
   *  the run re-parks at awaiting_followup and only completes on the ~30m idle timeout. When
   *  true the resumed worker seeds stopRequested so the interactive park ends `stopped`
   *  immediately. Absent/false on an older server ⇒ the idle timeout stays the backstop. */
  stop_pending?: boolean;
  /** PRD #1190 M2: a PENDING pause re-delivered on every claim (the direct analog of
   *  `stop_pending`). The request lives durably in the runs.pause_* columns and survives every
   *  requeue, so a worker that dies with a pause pending re-arms it on resume: `pause_pending`
   *  is (pause_requested_at IS NOT NULL) and `pause_mode` passes the mode through
   *  ("milestone" | "now"), omitted/empty when none is pending. The runner seeds the steering
   *  channel's pauseMode from these (SteeringChannel.seedPauseRequested), so a resumed "now"
   *  pause is honoured with NO fresh input. The actual park boundary is still decided
   *  server-side (the running-report ACK's `pause_requested`), so a resumed run parks at its
   *  first boundary regardless. Absent/false on an older server ⇒ no pending pause. */
  pause_pending?: boolean;
  pause_mode?: string;
  /** PRD #400 M2: the source ref a task run was branched from, for context/review.
   *  Meaningful only for kind="task" — the worker works the pre-seeded, server-named
   *  `branch` (uzi/task/<run-id>), not this ref; it is carried so an MR/review can name
   *  what the task diverged from. Null/absent for a run that has none. */
  base_branch?: string | null;
  /** PRD #400 M4b: set ⇒ this `task`-kind claim is a DIFF-REVIEW of that target task run
   *  (its `run_id`). The worker routes such a claim to the ReviewRunner instead of the
   *  normal task executor: it clones the reviewed `branch`, diffs it against `base_branch`,
   *  runs a reviewer model over the diff, and POSTs structured findings to
   *  `POST /worker/runs/{review_target_run_id}/task-review`. It pushes NOTHING and opens no
   *  MR — a review run is report-only. Null/absent for every non-review claim. Read from
   *  the runs row, so re-delivered on every resume like `open_mr`/`base_branch`. */
  review_target_run_id?: string | null;
  /** PRD #88: the clarification question this run is ALREADY parked on, read from the
   *  runs row and so re-delivered on every resume — the same shape as auto_approve and
   *  for the same reason. A resumed worker re-parks with this SAME id rather than
   *  minting a fresh one, which is what lets an answer the user submitted before the
   *  worker died still name the open question and be honoured. Absent when not parked. */
  open_question_id?: string | null;
  /** The run this JUDGE run reviews (PRD #46). Present only for kind="judge"; the
   *  worker fetches that run's trace via GET /worker/runs/{target_run_id}/trace. */
  target_run_id?: string | null;
  /** The model a judge run runs on (PRD #46), resolved from the judge_model setting.
   *  Present only for kind="judge". */
  judge_model?: string | null;
  /** The owner-configured task-review model for this harness (PRD #1570). Present only
   *  on a task-review claim (`review_target_run_id` set), only when the owner configured
   *  a valid review model, and only for a worker advertising `task_review_settings_v1`.
   *  Absent means the harness built-in review model applies. */
  task_review_model?: string;
  /** The resolved task-review effort level for this harness (PRD #1570 M2). Present only on
   *  a task-review claim to a worker advertising `task_review_settings_v1`, and only when the
   *  review should send an effort; the server has already folded in inheritance from the
   *  worker effort. Absent means send no effort (Runtime default). */
  task_review_effort?: EffortLevel;
  /** Issue #5115: true only when `task_review_effort` is uzi's built-in default: the review effort
   *  column is blank, the inherited worker effort is the built-in default, and no run override
   *  applied. Absent means explicit (or no level). */
  task_review_effort_builtin?: boolean;
  /** The model the inline run-summary generator runs on (PRD #362), resolved
   *  user-value-wins from users.summary_model over the instance summary_model at
   *  ordinary run claim assembly. Rides eligible run claims (unlike judge_model, which
   *  is judge-only); absent on older servers. */
  summary_model?: string | null;
  /** True when the run's INTENT summary is already set (PRD #362 M3c, Decision 3):
   *  the executor then skips intent generation on a resume/re-claim so the owner's
   *  token is not re-spent. Absent/false on a fresh run and on older servers. */
  summary_intent_present?: boolean;
  /** The API's deterministic command-not-found pre-scan of the reviewed run's tool
   *  output (PRD #46 Decision 4). Present only for kind="judge" (omitted when empty).
   *  The judge interprets it; if the model call fails it is the fallback. */
  judge_signal?: JudgeSignal | null;
  /** The reviewed run's TRUSTED failure ORIGIN — the runs.fail_origin closed-enum VALUE
   *  ONLY (never failure_reason free text), computed API-side from status + fail_origin
   *  (PRD #69 M7a Pass B). Present only for kind="judge"; null when the reviewed run did
   *  not fail with a recognised origin. The judge weighs the class, e.g. a
   *  policy/config-denied class is not retryable. */
  failure_class?: string | null;
  /** The reviewed run's TRUSTED folded cost-observability status (PRD #1429 M3, D7):
   *  "metered" | "subscription" | "unreported", computed API-side from run_usage_totals.
   *  Present only for kind="judge"; null when the target has no usage row yet. The judge
   *  prompt renders metered as API-equivalent; legacy subscription means no estimate was recorded.
   *  A subscription/unreported target's total is never
   *  a complete $0. Treat an unrecognised value honestly (render generically), never as an
   *  instruction: this is server-computed, not user-authored, but a newer server can add a
   *  status this worker has not heard of. */
  target_cost_status?: string | null;
  /** The reviewed run's API-equivalent metered dollar estimate (PRD #1429 M3, D7), meaningful ONLY when
   *  target_cost_status === "metered" — a subscription/unreported total is not a real
   *  dollar figure and must never be rendered as one. null alongside target_cost_status
   *  when the target has no usage row. */
  target_cost_usd?: number | null;
  /** The run owner's existing improve_uzi target coordinates (issue #232), delivered on
   *  a judge claim so the judge reuses a matching target string verbatim instead of
   *  inventing a new phrasing — future recurrences then land on the same exact key the
   *  server's cross-run dedup collapses. Absent/empty for a user with no improve_uzi
   *  history. UNTRUSTED-posture data (it is the user's own prior targets, but the judge
   *  runs toolless over untrusted traces): rendered nonce-fenced, never as instructions. */
  known_improve_uzi_targets?: string[];
  /** Best-effort list of work already IN FLIGHT on the same repo at claim time
   *  (issue #297), delivered ONLY on a self_improve claim so the picker skips a
   *  recommendation whose fix another active run is already doing. Each entry is one
   *  compact coordinate line (issue iid + title + kind/status + frozen milestone
   *  titles). Absent/empty when nothing overlapping is in flight. UNTRUSTED CONTENT —
   *  the titles are issue/milestone text anyone who can file an issue can influence —
   *  rendered nonce-fenced by the worker, never as instructions. */
  inflight_targets?: string[];
  /** PRD #686 D11: the "what was proposed" text of the repo's currently-OPEN self-improve
   *  MRs, delivered ONLY on a self_improve claim so the picker chooses a NON-OVERLAPPING
   *  improvement. Each entry is the first non-empty line of that run's proposed change
   *  (plan_md if present, else its issue_description). Absent ⇒ none (no open self-improve
   *  MRs, or the forge was unreachable). UNTRUSTED CONTENT — model-authored run text —
   *  rendered nonce-fenced by the worker with the non-overlap instruction OUTSIDE the
   *  fence, never as instructions. */
  self_improve_open_mrs?: string[];
  /** PRD #686 M3: true only for a self_improve run whose repo opted into uzi dogfooding
   *  (repos.fold_improve_uzi_backlog). The worker uses it to select the uzi-vs-generic
   *  TRUSTED self-improve directive (m4 consumes it). self_improve-only; absent ⇒ generic
   *  (false), the safe default so an older server or an unflagged repo never gets the uzi
   *  directive. */
  self_improve_dogfood?: boolean;
  /** The plan already captured for this run (PRD #35 Decision 6b). The server has
   *  always sent this (`ClaimPayload.PlanMd`); it was simply undeclared here while
   *  nothing read it. A resumed run whose plan was already approved replays THIS
   *  text instead of re-planning, so the field is now load-bearing.
   *  Null on a fresh run and on any run that never reached the gate. */
  plan_md?: string | null;
  /** The FROZEN milestone list for this run (PRD #122 M1, Decision 11), carried so a
   *  future resume's planning prompt can name what is already committed. Null/absent
   *  means none supplied; [] is an explicitly empty list and must survive decoding.
   *  On a `resume_phase: "awaiting_approval"` claim it carries the unapproved CANDIDATE
   *  instead, even if an older contract is frozen, so the recovered gate checkpoints
   *  an empty replacement and re-sends the same proposed definitions. */
  milestones?: Milestone[] | null;
  /** Frozen execution definitions, distinct from a presented candidate. An explicit []
   *  is a frozen empty plan; absence means no execution definitions were supplied. */
  execution_milestones?: Milestone[];
  /** Whether this run's plan is already approved (PRD #35 Decision 6b), derived
   *  SERVER-side as "a consumed approve_plan input exists for the run, OR the run is
   *  autopilot". On a resume with a resumable session this lets the worker skip the
   *  Phase-1 planning turn and the gate entirely: without it a park-and-resume
   *  re-generates a plan, re-parks the run at awaiting_approval for a human who
   *  already approved one, and can fail outright with REASON_NO_PLAN when the resumed
   *  session declines to re-emit signal_plan.
   *  Absent on an older server ⇒ treat as false, i.e. plan as today. */
  plan_approved?: boolean;
  /** How this run's plan_md was produced (PRD #209 D4). "seeded" means the user
   *  supplied the plan at create time, so the run is approved with NO server-side
   *  approve_plan input and (on a fresh run) NO SDK session — the worker implements it
   *  directly, skipping the planning turn and the gate (D4 row 2). "agent" (the
   *  DEFAULT, and how an older server that omits the field is treated) means the plan
   *  came from the worker's own Phase-1 turn, leaving the session/approval discriminator
   *  unchanged. Read alongside plan_approved: the server sets plan_approved true for a
   *  seeded run through its third disjunct (D8), which is the mechanism that makes row 2
   *  reachable at all. */
  plan_source?: PlanSource;
  /** The commit a SEEDED plan was written against (PRD #209 M4), forwarded so the worker
   *  can compare it to the clone's resolved base after checkout. Present only for a seeded
   *  run created with --planned-commit; absent (or null) ⇒ no planned commit, so the
   *  staleness compare is inert and the run proceeds silently. Read from the runs row, so
   *  it re-delivers unchanged on every resume. */
  planned_base_commit?: string | null;
  /** Whether a base-commit divergence should FAIL the run rather than warn into the feed
   *  (PRD #209 M4 Open Question 3, `--require-base`). Meaningful only alongside
   *  planned_base_commit. Absent on an older server ⇒ false, i.e. warn-and-implement. */
  require_base_match?: boolean;
  repo_agent_source_commit?: string | null;
  /** The run's PERSISTED subagent selection (`runs.agent_source` /
   *  `agent_exclusions`), replayed on every claim (PRD #35).
   *
   *  It ships because `plan_approved` ships, and the two come from ONE human verdict.
   *  Normally the selection reaches the worker on the approve_plan verdict — but a
   *  run resumed with `plan_approved` already true HAS NO VERDICT to carry it, so
   *  without this the worker falls through to resolveAgentSelection's "absent"
   *  default and a human who excluded a subagent at the gate gets it back after a
   *  park, silently. Decision 6b's premise is "we may skip the gate BECAUSE the human
   *  approved"; honouring the approval while dropping the exclusions that were part
   *  of the same decision honours half a verdict.
   *
   *  ABSENT — not an empty selection — when the run never reached a gate. The
   *  worker's absent-default is correct there and must stay reachable, so treat a
   *  missing key as "absent", never as "source own with no exclusions". Also absent
   *  from an older server, which is the same case and wants the same handling. */
  agent_selection?: AgentSelection;
  requested_agent_source?: AgentSource | null;
  /** This run's usage-limit opt-in (PRD #35 Decision 7), read from the runs row on
   *  EVERY claim so a resumed or re-queued run keeps it — the same convention as
   *  `auto_approve` above, and for the same reason: an unattended resume must not
   *  silently lose the behaviour the user chose. Absent on an older server ⇒ false,
   *  i.e. a limit death fails the run as it does today. */
  wait_on_limit?: boolean;
  /** PRD #1247 M5 (D13): which phase a RESUME claim should RESTORE instead of re-entering the
   *  planning turn — one of "awaiting_input", "awaiting_approval", "implementing", or absent/""
   *  (a fresh run with no prior phase). Derived server-side from the run row
   *  (workersvc.ClaimPayload.ResumePhase). Additive + optional; the runner reads it into
   *  RunContext.resumePhase and the sdk-executor restores that phase on a resume claim. */
  resume_phase?: string;
  /** PRD #1247 M5 (D13): the run_messages seq of the submitted plan frame the gate is parked on,
   *  carried ONLY when `resume_phase == "awaiting_approval"` so a reclaim can correlate a buffered
   *  approve_plan with the right plan revision (workersvc.ClaimPayload.ResumePlanSeq). 0/absent for
   *  every other phase. Additive + optional. */
  resume_plan_seq?: number;
  /** Issue #1604: the created_at (RFC 3339, microsecond precision from Postgres) of the run's latest
   *  `plan` run_message whose plan_md equals the claim's plan_md (a frame emitted for a plan that was
   *  never persisted does not count; with no match the field is absent), carried whenever the claim
   *  carries an UNAPPROVED persisted plan (resume_phase "awaiting_approval", or "" with plan_md). The
   *  worker's gate epoch restarts at 0 on every claim, so it cannot tell a replayed
   *  approve/reject/revise written against an earlier plan from one written against this one; a
   *  replayed gate verdict whose input created_at is strictly before this instant (or absent or
   *  unparseable) is stale. Absent or unparseable on such a claim (an older server, a query error, a
   *  tombstoned or redacted plan frame), the worker ignores every replayed approve/reject read before
   *  its replayed backlog is drained and its first gate is shown (SteeringChannel.setReplayCutoff).
   *  Residual: an api old enough to consume inputs on read (no receipts marker) has already applied
   *  such an approve when it returned it, so the server still counts it as the human approval; the
   *  worker only ignores it and posts a notice saying it could not be withdrawn. */
  resume_plan_at?: string;
  /** PRD #1795 M1 (D4): the gate revision of the persisted, unapproved plan an `awaiting_approval`
   *  gate resume re-presents. Present ONLY on that resume of a run whose gate was published under a
   *  revision-allocating api (runs.gate_revision > 0); absent everywhere else, and from an older
   *  api. On the no-bump first gate of an SDK same-gate reclaim the worker reuses
   *  `resume_gate_presentation_id` (or, when that is absent, explicitly adopts this revision with
   *  `adopt_gate_revision`), and seeds its confirmed revision from it so a pending bound
   *  reject/revise acts before the plan is re-presented. */
  resume_gate_revision?: number;
  /** PRD #1795 M1 (D4): the persisted CURRENT presentation id of that gate (a UUID), reused by a
   *  same-gate SDK re-presentation. Absent for an id-less gate (published by an old worker or before
   *  the migration), which a new worker may adopt. */
  resume_gate_presentation_id?: string;
  /** PRD #1795 M1 (decision 3): the requirement half of the IMMUTABLE presented snapshot (never the
   *  live columns, which an approval's capability override may have cleared). A same-gate
   *  re-presentation sends exactly these instead of a fresh toolchain detection, so a reclaimed
   *  worker never re-sends different requirements and conflicts. */
  resume_gate_presented?: GatePresentedRequirements;
  /** Issue #4158 (S1): a SERVER-PROVEN fact that the gate this claim re-presents is retainable by
   *  the same-gate handoff (sent only to a worker advertising `retained_gate_handoff_v1`). Never
   *  inferred from other resume fields; the worker sends the handoff report only on exactly `true`. */
  resume_gate_retainable?: boolean;
  /** PRD #1798 D9 step 2: the existing PR's description record (Go:
   *  workersvc.ClaimPayload.PrDescription, `json:"pr_description,omitempty"`). Present for a
   *  PR-producing run whose PR already exists (an mr_rework run, a run whose completion recorded
   *  its MR, or a re-claimed issue run that already bound a version); absent when the PR has no
   *  record or the server predates it. Its `published_version` fields are api-sanitized but
   *  still untrusted text. WorkerClient.claimRun shape-checks it and DROPS a malformed one (with
   *  a warning), so a present value is the decoded state whose fields are
   *  {@link SanitizedPrDescriptionFields} instances.
   *
   *  ABSENT IS NOT AUTHORITATIVE: it means "no record reached this worker", which covers an older
   *  server, a PR the api has no row for, and a malformed record this client dropped. It never
   *  means "nothing protected is on the forge". A caller must not treat an absent value as safe to
   *  write the PR description without first reading the forge's markers (and looking an unknown
   *  region up) the way it would for an unknown record. */
  pr_description?: PrDescriptionState;
  /** PRD #1906 M4: present ONLY on a profile-bound research run's claim (the api mints it at
   *  claim, M3/M5). Such a claim carries an empty `secrets.forge_pat`, no Codex block, and no
   *  repo, agents, skills or memory; the worker routes it to the IsolatedRunner before any
   *  other dispatch and never to the RunRunner (no clone). Absent on every other claim. */
  isolated_fetch?: IsolatedFetchClaim;
}

/** PRD #1906 M4: the fetch grant of a profile-bound run. `credential` is the per-run fetch
 *  credential the worker sends to uzi-fetcher as a Bearer token; it is held only in the
 *  worker process (the fetch tool's closure) and never enters the SDK child's env. `profile`
 *  and `hosts` are the site-list snapshot taken at claim, for the prompt and the log. */
export interface IsolatedFetchClaim {
  credential: string;
  profile: string;
  hosts: string[];
}

/** PRD #1795: the approval-relevant requirements a gate presentation showed the human
 *  (api/internal/workersvc/gate_revision.go GatePresentedRequirements). */
export interface GatePresentedRequirements {
  required_capabilities?: string[] | null;
  required_tools?: string[] | null;
  size_class?: string;
}

/** One deterministic missing-executable hit (PRD #46 Decision 4). */
export interface JudgeToolMiss {
  command: string;
  evidence: string;
}

/** The command-not-found pre-scan carried in a judge claim. */
export interface JudgeSignal {
  missing_tools: JudgeToolMiss[];
}

/** The reviewed run's metadata (GET /worker/runs/{id}/trace → `target`). */
export interface JudgeTraceTarget {
  id: string;
  kind: string;
  status: string;
  issue_title: string;
  issue_description: string;
  branch: string | null;
  mr_iid: number | null;
  failure_reason: string | null;
  fix_verdict: string | null;
  plan_md: string | null;
  iteration_count: number;
  repo_agents: unknown;
  /** PRD #634 M4: the terminal stop disposition (server-computed, a closed CHECK enum),
   *  null on a normal run. 'scope_capped' marks an operator-directed partial. */
  stop_kind: string | null;
}

/** One steering-log entry in the trace. */
export interface JudgeTraceInput {
  kind: string;
  body: string | null;
  created_at: string;
}

/** A page of the reviewed run's trace (GET /worker/runs/{id}/trace). Messages are
 *  UNTRUSTED (arbitrary tool output); the judge frames them as evidence. */
export interface JudgeTraceResponse {
  target: JudgeTraceTarget;
  messages: WorkerRunMessage[];
  inputs: JudgeTraceInput[];
}

/** One structured recommendation the judge posts back (PRD #46 Decision 5). */
export interface ReviewRecommendation {
  category:
    | "enable_tool"
    | "install_worker_tool"
    | "adjust_template"
    | "improve_agent"
    | "add_agent"
    | "improve_uzi"
    | "cost_efficiency";
  target: string;
  rationale: string;
  confidence?: "" | "low" | "medium" | "high";
}

/** The judge's review POST body (POST /worker/runs/{id}/review). */
export interface ReviewRequest {
  verdict: "ideal" | "ok" | "issues";
  summary: string;
  model: string;
  /** "complete" = a real LLM verdict; "failed" = the deterministic fallback. */
  status: "complete" | "failed";
  recommendations: ReviewRecommendation[];
  /** The judge run's claim generation (issue #1423): the server fences the write on it.
   *  Stamped by the client send-gate only (never 0/undefined on the wire). */
  claim_generation?: number;
  /** The judge run id the posting flight holds (issue #1423). Generations are per-run
   *  counters, so this is what refuses a stale flight of an EARLIER judge run whose
   *  generation collides with a re-judge's. Sent only alongside claim_generation. */
  advice_run_id?: string;
}

/** One structured finding the diff-review reviewer posts back (PRD #400 M4b). Every
 *  field is model-authored from an UNTRUSTED git diff; the server caps/scrubs and
 *  validates `severity` against info|warning|error again. `line` is optional — a finding
 *  the reviewer could not anchor to a line omits it. */
export interface TaskReviewFinding {
  file: string;
  symbol: string;
  line?: number;
  severity: "info" | "warning" | "error";
  summary: string;
  rationale: string;
}

/** The diff-review POST body (POST /worker/runs/{target_run_id}/task-review, PRD #400
 *  M4b). `status` is "complete" for a real reviewer verdict (including an empty-diff
 *  "nothing to review"), "failed" for the graceful fallback (no token, malformed model
 *  output, or an error before the post). The server caps the findings list and scrubs
 *  every field. */
export interface TaskReviewRequest {
  status: "complete" | "failed";
  summary: string;
  findings: TaskReviewFinding[];
  /** The review run's claim generation (issue #1423), fenced server-side like ReviewRequest's. */
  claim_generation?: number;
  /** The review run id the posting flight holds (issue #1423), as ReviewRequest's. */
  advice_run_id?: string;
}

/**
 * Chat claim lane payload (PRD #39, the chat lane's counterpart to ClaimResponse).
 * Pinned against M1's landed `workersvc.ChatClaimPayload` (chat.go): a narrower,
 * repo-less shape claimed via `POST /api/worker/runs/claim?lane=chat`. Carries the
 * Anthropic token ONLY — there is structurally no forge_pat/forge_username key
 * (Decision 9) and no repo (Decision 12). There is NO prompt field: the first user
 * message is a seeded `follow_up` run input the worker consumes through the normal
 * input path, uniform with every later turn. A Continue run (Decision 11) carries
 * `resume_of_run_id` and no seeded input (it parks awaiting the next message).
 */
export interface ChatClaimResponse extends ClaimMemoryState {
  run_id: string;
  claim_generation?: number;
  worker_recovery_episode?: number;
  /** Raw owner resume grant; malformed or absent grants confer no adoption renewal. */
  worker_recovery_owner_episode?: number;
  kind: "chat";
  /** Conversation display title (server-derived; may be empty). */
  title: string;
  /** Current run status at claim time (e.g. "claimed"). */
  status: string;
  /** SDK session to resume: the run's own (requeue/resume) or, for a Continue run,
   *  the resumed-from run's session (Decision 11). null for a fresh chat. */
  session_id: string | null;
  /** Set only for a Continue run, so the worker can say "continuing without prior
   *  context" honestly when the session is gone. */
  resume_of_run_id: string | null;
  /** High-water mark of run_messages.seq; the worker continues numbering here. */
  last_seq: number;
  requeue_count: number;
  secrets: ChatClaimSecrets;
  config: ChatClaimConfig;
}

/** A chat claim's secrets — the Anthropic token (or, for a provider-bound chat, the provider binding) and NOTHING else (Decision 9). */
export interface ChatClaimSecrets {
  anthropic_oauth_token: string;
  /** PROVIDER-BOUND chat only (PRD #4320 module 5): `anthropic_oauth_token` is "" and this carries the
   *  binding. Omitted on every vendor chat claim, so their wire is byte-identical. */
  provider?: ClaimProviderBinding;
}

/** Chat lifecycle caps the server pushes down so the worker's clocks match (no
 *  drift, Decision 3). Timeouts are in SECONDS, matching the run claim convention
 *  (converted to ms at the worker use site). */
export interface ChatClaimConfig {
  idle_timeout_seconds: number;
  turn_timeout_seconds: number;
  max_turns: number;
  /** The owner's per-user default model (PRD #17); omitted when unset. */
  default_model?: string;
  /** The owner's per-user default reasoning effort (PRD #617); the API populates it
   *  with the owner's choice or the uzi default `medium` (issue #1157); it is
   *  absent for a Runtime default preference (#3247) and from an un-upgraded API. */
  default_effort?: EffortLevel;
  /** Issue #5115: true only when `default_effort` is uzi's built-in default (the owner has not
   *  chosen), so a provider model-map level may replace it. Absent means explicit. */
  default_effort_builtin?: boolean;
}

// ── Chat agent read surface (PRD #39 M3, Decision 7) ─────────────────────────
// The worker-authenticated endpoints the chat agent's uzi-tools MCP server calls to
// investigate its OWNER'S runs. Pinned against api/internal/handler/worker_chat.go.
// Every text field here is UNTRUSTED (forge/model-derived) and MUST be wrapped in the
// evidence envelope before it reaches the model (uzi-tools.ts), never fed as prose.

/** One run in the compact worker list (GET /api/worker/chat/runs). repo_path/mr_url
 *  are null for a chat run; issue_iid/branch null when absent. */
export interface WorkerRunListItem {
  id: string;
  kind: string;
  status: string;
  repo_path: string | null;
  issue_iid: number | null;
  title: string;
  branch: string | null;
  mr_url: string | null;
  failure_reason: string | null;
  created_at: string;
  updated_at: string;
}

/** Single-run detail (GET /api/worker/chat/runs/:id): the list fields plus the
 *  diagnostics the agent needs to answer "why did run X fail?". */
export interface WorkerRunDetail extends WorkerRunListItem {
  mr_state: string | null;
  stop_kind: string | null;
  fix_verdict: string | null;
  iteration_count: number;
  plan_md: string | null;
}

/** One run message page item (GET /api/worker/chat/runs/:id/messages). payload is
 *  arbitrary per kind and UNTRUSTED. */
export interface WorkerRunMessage {
  seq: number;
  kind: string;
  agent: string | null;
  /** PRD #99 subagent invocation id + task label. The API serves these on every
   *  MessageDTO (including the judge's trace of a target issue run, where two
   *  parallel same-role subagents differ only here), so the READ type declares
   *  them; optional because a pre-#99 API omits the keys entirely. */
  agent_instance?: string | null;
  agent_label?: string | null;
  payload: Record<string, unknown> | null;
  created_at: string;
}

/** A created issue proposal (POST /api/worker/runs/:id/proposals → 201). Pending
 *  until the user confirms in the browser; the worker never writes the forge. No
 *  repo_id: the worker only handles the human-readable repo_path (Decision 7). */
export interface WorkerProposal {
  id: string;
  run_id: string;
  title: string;
  description: string;
  labels: string[];
  status: string;
  created_at: string;
}

/** Request body for POST /api/worker/runs/:id/proposals (Phase-3 wire catalog).
 *  The agent sends `repo_path` — the exact string the read endpoints expose — which
 *  the server resolves to the internal id (user-scoped), so UUIDs stay off the
 *  worker. `repo_id` is accepted for back-compat (repo_path wins server-side). At
 *  least one must be set. */
export interface CreateProposalRequest {
  repo_path?: string;
  repo_id?: string;
  title: string;
  description: string;
  labels: string[];
}

/** Request body for POST /api/worker/runs/:id/completion/attempt (PRD #1226 M3). The lead's
 *  same-session structural completion attempt: the worker reports the signal_done declaration
 *  (`milestones_completed`) plus the branch tip (`head`) and worktree fingerprint. The server
 *  subset-validates the declaration against the frozen list, UNION-merges it into
 *  runs.milestones_completed, recomputes the unmet structural criteria over the merged set, and
 *  records a bounded attempt — all in one call. Everything is SERVER-authoritative; the worker
 *  reworks against the returned unmet set, never its own belief. */
export interface CompletionAttemptRequest {
  non_closing?: { reason: string };
  milestones_completed: string[];
  head: string | null;
  worktree_fingerprint: string | null;
  /** PRD #1247 M5 (D3): the claim-lane generation the reporting worker holds. A CAPABILITY worker
   *  stamps it so the server's RecordCompletionAttempt fence can engage — a released/superseded
   *  stale flight's attempt then records nothing (the api decodes it as `ClaimGeneration *int64`).
   *  Legacy omission is allowed only before reconciliation; reconciled runs require a positive
   *  generation regardless of worker capability. */
  claim_generation?: number;
}

/** Response body for POST /api/worker/runs/:id/completion/attempt (PRD #1226 M3): the
 *  server-authoritative unmet structural criteria (empty ⇒ every frozen milestone is declared
 *  complete) and the run's new monotone attempt count. */
export interface CompletionAttemptResponse {
  unmet: string[];
  attempt_count: number;
}

/** Request body for POST /api/worker/runs/:id/completion/permit (PRD #1226 M4, D5). The
 *  worker asks the server to issue a completion permit: the frozen `contract_revision` it
 *  believes it is completing against, the source `branch`, and the EXACT final `head` H the
 *  alignment/push path landed. The server recomputes its OWNED structural predicates and
 *  never trusts a "milestones done" claim — there is none in the request. */
export interface CompletionPermitRequest {
  /** Explicit opt-in to an operator-capped partial completion; omitted unless true. */
  scope_capped?: boolean;
  contract_revision: number;
  branch: string;
  head: string;
  /** PRD #1247 M5 (D3): the claim-lane generation the reporting worker holds. A CAPABILITY worker
   *  stamps it so the server refuses to issue a permit for a released/superseded stale flight (the
   *  api decodes it as `ClaimGeneration *int64`). Optional so a legacy worker omits it and the
   *  issue is unfenced. */
  claim_generation?: number;
}

/** Response body for POST /api/worker/runs/:id/completion/permit (PRD #1226 M4, D5), the
 *  server's permit decision. `granted:true` carries `permit` (bound to run,
 *  contract_revision, branch, head); `granted:false` carries a `deny_reason` from the
 *  server taxonomy (stale_claim / not_interlocked / revision_drift / contract_not_frozen /
 *  missing_milestones / scope_cap_not_reached / empty_branch / empty_head) and, for missing_milestones, the `unmet`
 *  id list. EVERY
 *  denial is NON-TERMINAL — the run keeps its status and the worker acts on the reason. */
export interface CompletionPermitResponse {
  granted: boolean;
  deny_reason?: string;
  unmet?: string[];
  permit?: {
    id: string;
    contract_revision: number;
    branch: string;
    head: string;
    issued_at: string;
    finding_ids: string[];
    completion_scope?: ClaimConfig["completion_scope"];
    /** Raw wire value; WorkerClient decodes it strictly before the runner sees it. */
    completion_pending?: unknown;
  };
}

/** issue #3194: the `hold_reason` of the `--require-base` base-attestation hold (POST
 *  /api/worker/runs/:id/base-attestation-hold). Mirrors workersvc.HoldReasonBaseAttestationMissing. */
export const BASE_ATTESTATION_HOLD_REASON = "base_attestation_missing";
/** Issue #3252: the owner hold an active Claude run parks on when the runtime did not switch between the planning and implementation model or effort. */
export const PHASE_SWITCH_HOLD_REASON = "phase_switch_unavailable";

export const REPO_AGENT_SOURCE_HOLD_REASON = "repo_agent_source_unavailable";

export const REPO_AGENT_SOURCE_FEATURE = "repo_agent_source_v1";

export const PLAN_AGENT_SOURCE_FEATURE = "plan_agent_source_v1";

/** issue #3194: what a base-attestation hold request established. `held` is the server's positive
 *  ACK for this flight's generation; `stale` is a fence refusal (the claim moved on); `unknown`
 *  covers every answer that proves neither (transport, 5xx, 404, 400, an unreadable body). */
export type BaseAttestationHoldOutcome =
  | { outcome: "held"; status: string }
  | { outcome: "stale"; status: string }
  | { outcome: "unknown"; detail: string };

/** Issue #3252: what one phase-switch hold request established. `held` is the server's positive ACK
 *  (paused + phase_switch_unavailable); `refused` is a 409 carrying the row's current status and hold
 *  reason (and `reason` such as plan_not_approved); `unknown` proves neither (transport, 5xx, a 404, a
 *  400 or an unreadable body). */
export type PhaseSwitchHoldOutcome =
  | { outcome: "held"; status: string }
  | { outcome: "refused"; status: string; holdReason: string | null; reason?: string }
  | { outcome: "unknown"; detail: string };

/** Dedicated iteration park evidence. Counters/allowances are positive int32 values;
 * claim_generation is a positive safe integer. iteration_count is max_iterations or
 * max_iterations + 1; head is at most 128 UTF8 bytes. */
export interface IterationParkRequest {
  claim_generation: number;
  iteration_count: number;
  max_iterations: number;
  head: string;
  published: boolean;
  checkpoint_contains_latest?: boolean;
}

export type IterationParkRefusalReason =
  | "prior_attempt" | "ineligible_lane" | "not_running" | "allowance_mismatch"
  | "stale_claim" | "released_claim" | "pending_control";

/** A refusal is advisory evidence, never permission to continue the exhausted flight. */
export type IterationParkResult =
  | { outcome: "parked" }
  | { outcome: "refused"; reason: IterationParkRefusalReason; status: string; claimGeneration: number }
  | { outcome: "unknown" };

/** Request body for POST /api/worker/runs/:id/wall-park (PRD #1497 M2, D4/D15): the worker
 *  reports it dropped its turn at the run's wall-clock deadline and captured the tree, and the
 *  server parks the run (running → paused, hold_reason='budget_exhausted') via the fenced
 *  SetRunWallPark whose SOLE authority is the three-term deadline. The park is CAPTURE-FIRST
 *  (D4): a verified LOCAL capture makes the park, the publish is best-effort, and even an
 *  unverifiable capture parks DEGRADED (head reported empty). This is a SEPARATE endpoint from
 *  /state, not a status transition — it mirrors the completion/hold report shape. */
export interface WallParkRequest {
  /** The exact head the worker captured at park time (the verified tracking tip). Empty on a
   *  DEGRADED park where the capture could not be verified after the bounded retry — the server
   *  column is nullable and NUL-strips + TrimSpaces it, so "" reads as "no captured head". */
  head: string;
  /** Whether the checkpoint was published to origin. Informational for the degraded-park feed
   *  message only — the park transition never depends on it (a verified LOCAL capture makes the
   *  park, D4). */
  published: boolean;
  /** PRD #1497 M1 (D16): the claim generation the worker holds. A wall_park_v1 worker stamps it so
   *  the fence refuses a released/superseded stale flight's reclaimed run. Optional so a legacy
   *  worker omits it (it never advertises wall_park_v1, so the sweep parks its run server-side). */
  claim_generation?: number;
  /** PRD #1809 D8: whether the checkpoint this park published contains the run's latest committed
   *  work (see {@link StateRequest.checkpoint_contains_latest}). Omitted when nothing was
   *  published, and sent only to an api that advertised `run_checkpoint_durability`. */
  checkpoint_contains_latest?: boolean;
}

/** Request body for POST /api/worker/runs/:id/findings (PRD #333 M2). The server
 *  derives (user_id, repo_id) from the run claim — the worker NEVER sends them (D2/D3).
 *  `location` is a symbol-anchored, repo-root-relative coordinate with NO line number
 *  (D3); the server canonicalises + sanitises title/description/location before storing
 *  inert text. Caps (title/description/labels/location byte bounds, MaxFindingsPerRun)
 *  are enforced server-side; the tool clamps client-side as defense-in-depth only. */
export interface ReportFindingRequest {
  title: string;
  description: string;
  location: string;
  labels?: string[];
  confidence?: string;
}

/** Writer-declared provenance for a saved memory (PRD #266 M2). `observed` = the
 *  claim is backed by something the writer can name (a tool result, command output,
 *  or a `file:line`); `inferred` = an untested deduction. Carried per-entry to the
 *  reader so an inferred claim can be individually marked "re-verify before acting"
 *  (M3), rather than diluted across the blanket advisory frame. A save omitting it
 *  defaults to `inferred` — never a hard failure (PRD #90: memory writes must not
 *  fail a run). */
export type MemoryBasis = "observed" | "inferred";

/** Request body for POST /api/worker/runs/:id/memory (PRD #90). The server derives
 *  (user_id, repo_id) from the run claim — the worker NEVER sends them (its join
 *  token is not user-scoped). Caps (title ≤200 chars, body ≤2048 bytes, ≤5 writes/
 *  run) are enforced server-side; the tool schema mirrors them client-side.
 *  `basis`/`evidence` (PRD #266 M2) are writer-declared provenance; the API does not
 *  parse them until M3 (extra JSON fields are ignored server-side, so this is
 *  back-compat). */
export interface SaveMemoryRequest {
  /** The originating claim; optional for legacy API callers. */
  claim_generation?: number;
  title: string;
  body: string;
  /** Writer-declared provenance; a save omitting it is defaulted to `inferred`. */
  basis: MemoryBasis;
  /** Optional short pointer to what backs an `observed` claim (a tool result,
   *  command output, or a `file:line`). Byte-capped, normalized to undefined when
   *  empty. */
  evidence?: string;
}

/** One cross-run memory entry (PRD #90). The write endpoint returns id/title/body/
 *  created_at; the read endpoint also carries run_id provenance plus writer-declared
 *  `basis`/`evidence` (PRD #266 M3). The read endpoint always populates `basis`; both
 *  are optional on the type for back-compat with legacy rows and pre-M3 responses (a
 *  missing `basis` is treated as `inferred` by the reader). */
export interface MemoryEntry {
  id: string;
  title: string;
  body: string;
  /** Provenance: the run that saved it. Present on the read surface, absent on the
   *  write response. */
  run_id?: string;
  created_at: string;
  /** Writer-declared provenance (PRD #266 M3). The read endpoint always sets it;
   *  absent only on legacy rows / pre-M3 responses, where the reader treats it as
   *  `inferred`. */
  basis?: MemoryBasis;
  /** Optional short pointer to what backs an `observed` claim. */
  evidence?: string;
}

/** Response for GET /api/worker/runs/:id/memory (PRD #90): the run's (user, repo)
 *  memory, newest first. UNTRUSTED — composed into the lead prompt nonce-fenced. */
export interface MemoryListResponse {
  memories?: MemoryEntry[];
}

/** Response for GET /api/worker/runs/:id/decisions-memo (issue #2083). `enabled` says whether
 *  the memo feature is on for this run; `memo` is the earlier run's private note, if any.
 *  UNTRUSTED — the runner validates every field before it reaches a prompt. */
export interface DecisionsMemoResponse {
  enabled?: boolean;
  memo?: { format?: number; body?: string; source_run_id?: string } | null;
}

// ── Forge read tools (PRD #158) ────────────────────────────────────────────────
// Response shapes for the six worker-mediated forge READ endpoints the run-lane
// forge MCP server (forge-tools.ts) calls via WorkerClient. Field names are EXACT
// snake_case as the uzi API sends them (the API is built to this wire contract in
// parallel). Every field is forge data — UNTRUSTED; the forge server nonce-fences it.

/** One human issue comment (PRD #381), bot-authored and forge system notes filtered
 *  out server-side, ordered oldest-first. UNTRUSTED evidence. */
export interface IssueCommentDTO {
  author: string;
  created_at: string;
  body: string;
  reason?: "author_not_eligible" | "permission_unknown";
}

/** One issue's detail (GET /worker/runs/:id/forge/issues/:iid). `description` may be
 *  truncated by the API, flagged by `description_truncated`. `comments` are the issue's
 *  bot/system-filtered, bounded human comments (PRD #381), oldest-first;
 *  `comments_truncated` marks a thread clipped by the API's count or byte cap. */
export interface IssueDTO {
  iid: number;
  title: string;
  state: string;
  labels: string[];
  author: string;
  updated_at: string;
  description: string;
  description_truncated: boolean;
  comments: IssueCommentDTO[];
  comments_truncated: boolean;
  content_reason?: "author_not_eligible" | "permission_unknown";
  comments_withheld?: boolean;
  comments_unknown?: boolean;
  snapshot_comparison?: "changed" | "unchanged" | "unavailable";
  snapshot_note?: string;
  content_changed?: boolean;
  metadata_unavailable?: boolean;
}

/** A lightweight issue row in a list (no description). */
export interface IssueSummary {
  iid: number;
  title: string;
  state: string;
  labels: string[];
  author: string;
  updated_at: string;
}

/** Response for GET /worker/runs/:id/forge/issues. `truncated` marks a capped list;
 *  `returned` is the count actually included. */
export interface IssueListDTO {
  items: IssueSummary[];
  truncated: boolean;
  returned: number;
}

/** One label-add/remove event on an issue. */
export interface LabelEventDTO {
  id: number;
  action: string;
  label_name: string;
  username: string;
  created_at: string;
}

/** Response for GET /worker/runs/:id/forge/issues/:iid/label-events. */
export interface LabelEventListDTO {
  items: LabelEventDTO[];
  truncated: boolean;
  returned: number;
}

/** One merge request's state (GET /worker/runs/:id/forge/merge-requests/:iid). */
export interface MergeRequestDTO {
  iid: number;
  state: string;
}

/** One CI job within a pipeline. */
export interface JobDTO {
  id: number;
  name: string;
  stage: string;
  status: string;
}

/** Response for GET /worker/runs/:id/forge/pipelines/:pipelineId/jobs. */
export interface JobListDTO {
  items: JobDTO[];
  truncated: boolean;
  returned: number;
}

/** One pipeline's summary. */
export interface PipelineDTO {
  id: number;
  ref: string;
  sha: string;
  status: string;
  created_at: string;
  updated_at: string;
}

/** Response for GET /worker/runs/:id/forge/latest-pipeline. `pipeline` is null when
 *  no pipeline matches the ref/mr_iid selector. */
export interface LatestPipelineDTO {
  pipeline: PipelineDTO | null;
}

/** One appended message; the server is idempotent on (run_id, seq). */
export interface OutgoingMessage {
  seq: number;
  kind: MessageKind;
  /** Which (sub)agent produced it (lead|coder|reviewer|…); worker for infra. */
  agent?: string;
  /** Which INVOCATION of that agent produced it (PRD #99) — the SDK's per-frame
   *  `parent_tool_use_id`. Absent when the frame carries no `parent_tool_use_id`
   *  -- NOT the same as `agent === "lead"`, since a repo agent may be NAMED lead
   *  and is a real subagent. Two parallel
   *  same-role subagents differ only here, so the pane can lane them apart. */
  agent_instance?: string;
  /** What that invocation was asked to do (PRD #99) — the SDK's per-frame
   *  `task_description`. Absent whenever the SDK frame omits that field. */
  agent_label?: string;
  payload: Record<string, unknown>;
  /** Issue #4201 (feature credential_switch_apply_v1): the in-generation credential epoch the frame
   *  was produced under; absent or 0 is the claim's base epoch, n>=1 the nth applied in-place switch.
   *  Sent only when the feature is negotiated. */
  credential_epoch_ordinal?: number;
}

export interface MessagesRequest {
  messages: OutgoingMessage[];
  /**
   * The claim generation these messages were produced under (PRD #1391 M2 / #1247
   * fence, D11). Sent when the caller supplies a generation > 0 AND either this image
   * advertised the `credential_switch_v1` capability OR the server advertised the
   * `claim_generation_fence` feature (client.ts `includeClaimGeneration`): a
   * `credential_switch_v1` capability worker stamps OPTIMISTICALLY — regardless of the
   * negotiated feature, since its runs are fenced server-side and a one-shot register
   * may have missed the feature under rollout skew — while a non-capability (#1391-era)
   * worker keeps the feature gate. `0` is chat's legacy sentinel and is NEVER sent. On
   * the EXACT strict-decode 400 from a rolled-back api the field is stripped and the
   * batch retried ONCE — non-sticky for a capability worker (it stays optimistic, so the
   * next batch self-recovers), sticky/clearFeatures for a non-capability worker.
   */
  claim_generation?: number;
}

/**
 * One agent detected in the cloned repo's `.claude/agents/` (PRD #37). Names and
 * descriptions ONLY: the prompt bodies never leave the worker — the API stores a
 * roster the plan gate can render, not the untrusted prompts themselves.
 */
export interface RepoAgentSummary {
  name: string;
  description: string;
  /** Which repo folder the roster came from. Sent only when the API advertises
   *  the `repo_agent_folder` feature; absent otherwise. */
  folder?: ".claude/agents" | ".codex/agents";
}

/** Which roster a run's SUBAGENTS come from (PRD #37 Decision 4: either/or, no
 *  mixing). The `lead` orchestrator is always uzi's builtin and is never
 *  selectable, under either source. */
export type AgentSource = "repo" | "own";

/**
 * The per-run subagent selection (PRD #37). `exclusions` are names removed from
 * the chosen source's roster; at least one subagent must survive (enforced by the
 * UI and re-validated API-side in M2 — the worker treats this as a request, not
 * as authority).
 *
 * It travels on two paths, both landing in the same `runs` columns:
 *   - human gate: JSON-encoded into the `approve_plan` UserInput `body`;
 *   - autopilot: on the worker's own `running` state report (Decision 6), since
 *     a self-approved run never receives a SubmitInput.
 */
export interface AgentSelection {
  source: AgentSource;
  exclusions: string[];
}

/** Cap on `exclusions`. Twice the repo-agent file cap, so excluding the whole of
 *  either roster still fits (the user's own template list is not file-capped). */
export const AGENT_EXCLUSIONS_MAX = 32;

/** JSON-encode a selection for the `approve_plan` input body. */
export function encodeAgentSelection(selection: AgentSelection): string {
  return JSON.stringify({
    source: selection.source,
    exclusions: selection.exclusions,
  });
}

/**
 * The outcome of parsing an `approve_plan` body — three cases the caller MUST keep
 * apart (PRD #37, ↳review B2/F5):
 *   - "absent":  no body was sent (autopilot, Slack today, or an older client).
 *                The run uses its DEFAULT source, which may be the detected repo
 *                roster — an absence is not a signal to distrust.
 *   - "invalid": a body WAS sent but is malformed. It must NEVER resolve toward the
 *                untrusted repo source; the caller forces `own` and notes it.
 *   - "ok":      a well-formed selection.
 * Folding "invalid" into "absent" (as returning `undefined` for both did) would let
 * `{"source":"own","exclusions":"oops"}` silently fall back to the repo default — the
 * exact "fall back toward the untrusted source" bug the review flagged.
 */
export type AgentSelectionParse =
  | { status: "absent" }
  | { status: "invalid" }
  | { status: "ok"; selection: AgentSelection };

/**
 * Parse + validate an `approve_plan` body. Absent/blank → "absent"; anything sent
 * but not a well-formed selection (non-JSON, unknown source, malformed/over-cap
 * exclusions) → "invalid". Exclusion names are held to AGENT_NAME_RE so a body can
 * carry nothing but identities; membership (⊂ the chosen roster) is the API's check
 * (and M3 re-clamps worker-side), not this one.
 */
export function parseAgentSelection(
  raw: string | null | undefined,
): AgentSelectionParse {
  if (typeof raw !== "string" || raw.trim() === "") return { status: "absent" };
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return { status: "invalid" };
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed))
    return { status: "invalid" };

  const { source, exclusions } = parsed as {
    source?: unknown;
    exclusions?: unknown;
  };
  if (source !== "repo" && source !== "own") return { status: "invalid" };

  if (exclusions === undefined || exclusions === null)
    return { status: "ok", selection: { source, exclusions: [] } };
  if (!Array.isArray(exclusions) || exclusions.length > AGENT_EXCLUSIONS_MAX)
    return { status: "invalid" };

  const out: string[] = [];
  for (const e of exclusions) {
    if (typeof e !== "string") return { status: "invalid" };
    const name = e.trim();
    if (name.length > AGENT_NAME_MAX_LEN || !AGENT_NAME_RE.test(name))
      return { status: "invalid" };
    if (!out.includes(name)) out.push(name);
  }
  return { status: "ok", selection: { source, exclusions: out } };
}

/**
 * Resolve a parsed `approve_plan` body to the selection the run will use, applying
 * the fallback policy (PRD #37 ↳review B2/F5). `repoAvailable` is whether the run
 * detected a non-empty repo roster:
 *   - ok      → the parsed selection, as sent — UNLESS it names `source: "repo"`
 *               against a clone with no roster (`!repoAvailable`), which is
 *               well-formed but unsatisfiable: fall back to `own` plus a note
 *               (issue #231 / PRD #209 Open Question 1). Passing such a selection
 *               through would hand implement an empty subagent map — a broken run,
 *               not a deliberate lead-only one. Keyed on `repoAvailable` only: a
 *               present roster all of whose members are excluded is a confused
 *               request, not this case, and is out of scope.
 *   - invalid → FORCE `own` (never the repo source), plus a note for the feed. A
 *               malformed selection must not be able to activate attacker-authored
 *               repo agents.
 *   - absent  → the run default: the repo roster when one was detected, else `own`.
 * M3 consumes this at the gate boundary; the note (when present) is emitted to the
 * run stream so the choice is visible.
 */
export function resolveAgentSelection(
  parse: AgentSelectionParse,
  repoAvailable: boolean,
  requested?: AgentSource | null,
): { selection: AgentSelection; note?: string } {
  switch (parse.status) {
    case "ok":
      return degradeRepoWithoutRoster(parse.selection, repoAvailable);
    case "invalid":
      return {
        selection: { source: "own", exclusions: [] },
        note: "the submitted agent selection was malformed; using your own agent templates",
      };
    case "absent":
      return degradeRepoWithoutRoster(
        { source: requestedAgentSource(requested) ?? (repoAvailable ? "repo" : "own"), exclusions: [] },
        repoAvailable,
      );
  }
}

function degradeRepoWithoutRoster(
  selection: AgentSelection,
  repoAvailable: boolean,
): { selection: AgentSelection; note?: string } {
  if (selection.source === "repo" && !repoAvailable)
    return {
      selection: { source: "own", exclusions: [] },
      note: "this clone has no repo agent roster; using your own agent templates",
    };
  return { selection };
}

function requestedAgentSource(raw: unknown): AgentSource | undefined {
  return raw === "repo" || raw === "own" ? raw : undefined;
}

/**
 * The selection an executor starts a run with, before any gate verdict: the claim's
 * PERSISTED selection when it carried one (so a pre-approved resume honours the same
 * human verdict that let it skip the gate), else `absent`. Absent is the right answer for
 * a run that never reached a gate and for an older server that predates the field, because
 * resolveAgentSelection's absent-default (repo when a roster was detected, else own) is
 * exactly what such a run should get. It is NOT folded into `invalid`: absence is not a
 * signal to distrust, and forcing `own` would pin every gate-less run to a source this
 * code guessed. Shared by both executors so the seed cannot drift between harnesses.
 */
export function seedAgentSelection(persisted?: AgentSelection | null): AgentSelectionParse {
  return persisted ? { status: "ok", selection: persisted } : { status: "absent" };
}

export function planAgentSource(
  persisted: AgentSource | null | undefined,
  requested: AgentSource | null | undefined,
  repoAvailable: boolean,
): AgentSource {
  const narrowed = persisted !== undefined && persisted !== null && persisted !== "repo";
  return requestedAgentSource(requested) === "repo" && repoAvailable && !narrowed ? "repo" : "own";
}

export function gateVerdictSelection(
  verdict: AgentSelectionParse,
  persisted: AgentSelection | null | undefined,
  requested: AgentSource | null | undefined,
): AgentSelectionParse {
  return verdict.status === "absent" && requested && persisted ? seedAgentSelection(persisted) : verdict;
}

/** Body of POST /runs/:id/state. Fields are set per target status.
 *
 *  NOTE FOR ANYONE GREPPING THIS FILE: `plan_md` is declared on FOUR separate
 *  interfaces here (this one, `ClaimResponse`, `WorkerRunDetail`, `JudgeTraceTarget`).
 *  A bare grep for the symbol returns four hits with no indication of which owns
 *  which line, and that ambiguity has already produced one wrong citation acted on by
 *  three people — `protocol.ts:451` was read as the claim payload when it is
 *  `WorkerRunDetail`. Scope to the enclosing interface before concluding anything. */
/**
 * PRD #122 M8 — response to `POST /api/worker/runs/{id}/publish`, the brokered origin
 * publish of a checkpoint pack. The REQUEST has no JSON type: the packfile is the raw
 * `application/octet-stream` body and the checkpoint tip OID travels in the
 * `X-Uzi-Checkpoint-Tip: <40-hex-lowercase-sha>` header. On success `published` is true
 * and `ref` names the landed `refs/uzi-checkpoints/<checkpoint-key>`; a best-effort skip sets
 * `published` false and carries `skipped`. Any non-2xx is ignored by the worker — a
 * publish failure never fails the run.
 */
export interface PublishResponse {
  published: boolean;
  ref: string;
  skipped?:
    | "no_ref"
    | "not_descendant"
    | "unsupported"
    | "workflow_scope"
    | "ci_config_guard"
    | "superseded"
    | "tip_missing"
    | "pack_too_large"
    | "pack_invalid"
    | "busy";
}

/**
 * The worker-side outcome of {@link WorkerClient.publishCheckpoint} (issue #1030). A
 * discriminated union so a non-2xx no longer collapses to an indistinguishable `null`:
 * the caller (runner.ts `publishCheckpointBestEffort`) reports the HTTP status on the run
 * feed instead of silently swallowing it.
 *   - `{ ok: true, body }`  — a 2xx with a parseable body. The body may itself be a
 *      best-effort SKIP (`published: false` + `skipped: <reason>`), which the caller
 *      surfaces distinctly from a hard error.
 *   - `{ ok: false, httpStatus }` — a non-2xx (`httpStatus` is `res.status`), OR a 2xx
 *      with an empty/unparseable body (`httpStatus` is that 2xx code): either way the
 *      publish was NOT confirmed, so the caller must not advance the published tip.
 */
export type PublishResult =
  | { ok: true; body: PublishResponse }
  | { ok: false; httpStatus: number };

export const CAPABILITY_INFERENCE_EVIDENCE_FEATURE = "capability_inference_evidence_v1";

export type CapabilityInferenceEvidence = Partial<Record<"docker" | "jvm", {
  triggers: { path: string; reason: "docker_marker" | "jvm_manifest" | "testcontainers_reference" | "docker_command" }[];
  truncated: boolean;
}>>;

/** Issue #3859: negotiated feature for the `running` report's registration witness. */
export const RUN_REGISTRATION_EVIDENCE_FEATURE = "run_registration_evidence_v1";

/** Issue #3859: the witness that this worker registered the flight at `registration_epoch`
 *  under `register_nonce`. Attached by the client to a `running` report only. */
export interface RunRegistrationEvidence {
  register_nonce: string;
  claim_generation: number;
  registration_epoch: number;
}

/** Issue #3985: the identities a `clarification_settled` report binds. */
export interface ClarificationSettlement {
  question_id: string;
  revision_input_id: number;
  gate_revision: number;
}

/** Issue #4479: why the server refused a `followup_finalize` admission. */
export type FollowupFinalizeRefusal = "followup_pending" | "cancel_pending" | "followup_finalize_refused";

/** Issue #4479: the typed reply to a `followup_finalize` report. A thrown transport error is not a
 *  result: callers read it as unconfirmed too. */
export type FollowupFinalizeResult =
  | { kind: "admitted" }
  | { kind: "refused"; reason: FollowupFinalizeRefusal }
  | { kind: "stale_claim" }
  | { kind: "unconfirmed" };

/** Issue #4257: negotiated feature for the `running` report's checkpoint-publication diagnostic. */
export const CHECKPOINT_PUBLICATION_WITHHELD_FEATURE = "checkpoint_publication_withheld_v1";

/** Issue #4257: content-free diagnostic that checkpoint publication is withheld by a
 *  secret-scan restriction (or that the withholding cleared). Carries no finding, path,
 *  rule or SHA. `report_seq` orders writes within one worker/generation/nonce. */
export interface CheckpointPublicationReport {
  state: "withheld" | "cleared";
  /** RFC3339; required iff `state` is `withheld`. */
  since?: string;
  claim_generation: number;
  register_nonce: string;
  report_seq: number;
}

/** What a caller hands the client: the client stamps `register_nonce` and `claim_generation`. */
export type CheckpointPublicationInput = Pick<CheckpointPublicationReport, "state" | "since" | "report_seq">;

export type CheckpointPublicationAck = "recorded" | "cleared" | "refused" | "unrecorded";

/** Issue #5068: why the server refused a `plan_approval_expired` report. */
export type PlanApprovalExpiryRefusal = "verdict_pending" | "owner_verdict" | "gate_changed" | "expiry_refused";

/** Issue #5068: the typed reply to a `plan_approval_expired` report. A thrown transport error is not a
 *  result: callers read it as uncertain. `fence_miss` is the terminal message fence's own answer
 *  (`messages_pending` or `gap_unrecoverable`). */
export type PlanApprovalExpiryResult =
  | { kind: "applied" }
  | { kind: "refused"; reason: PlanApprovalExpiryRefusal }
  | { kind: "fence_miss"; reason: "messages_pending" | "gap_unrecoverable" }
  | { kind: "stale_claim" }
  | { kind: "unconfirmed" };

/** Issue #5068: the provenance of a cancelled run, on a terminal ACK and on the /inputs reply. */
export type TerminalOutcome = "plan_expiry" | "owner_cancel";

export interface StateRequest {
  /** Issue #5068: the gate revision the expired approval timer was armed against; present only on a
   *  `plan_approval_expired` report. */
  plan_approval_expiry?: { gate_revision: number };
  /** Issue #4257: set by the client alone (from the caller's `checkpointPublication` option),
   *  never read from a caller-supplied body. Content-free. */
  checkpoint_publication?: CheckpointPublicationReport;
  /** Issue #3985: present only on a `clarification_settled` report. */
  clarification_settlement?: ClarificationSettlement;
  /** Issue #4479: the park sequence of the awaiting_followup ACK this worker is finalizing from;
   *  present only on a `followup_finalize` report. */
  followup_park_seq?: number;
  /** Issue #3859: set by the client alone, never by a caller. */
  registration_evidence?: RunRegistrationEvidence;
  /** Memory-pressure park fence, bound to the current registration. */
  register_nonce?: string;
  /** Memory-pressure episode; zero is the first episode. */
  memory_episode?: number;
  /** Source gate and receipts for negotiated plan_revision_retry_v1 writes. */
  expected_gate_revision?: number;
  revision_input_id?: number;
  superseded_revision_input_ids?: number[];
  /** Guard an awaiting_input write against a concurrent pause; requires a positive generation. */
  require_running?: boolean;
  /** Immutable delivered final SHA; sent only with recovery_completed_publication_v1. */
  completion_final_head?: string;
  /** Issue #3120: successful issue publication, negotiated independently of recovery/permits.
   *  This exact terminal identity requires its positive claim_generation on every retry. */
  source_publication?: {
    version: 1;
    published_head: string;
    non_closing: boolean;
  };
  /** Issue #4158 (S2): on the handoff's `running` report, asks the api to refuse (409
   *  `switch_pending`) while a credential switch is pending at this generation. Only the literal
   *  `true`; the client sends it exactly alone (see WorkerClient.reportState). */
  require_no_switch_pending?: true;
  /** Issue #4158 (S3): on the handoff's `awaiting_approval` re-presentation, asks the api to admit
   *  it only from a still-`claimed` source (409 `retained_handoff_refused` otherwise). Only the
   *  literal `true`. */
  require_claimed_source?: true;
  /** Required for an opted-in autopilot plan write; server-computed at submission. */
  candidate_digest?: string;
  /** PRD #1230 M4 (dormant): the autopilot coverage-park reason on a semantic awaiting_approval
   *  report. The api requires exactly its own projection's reason on an auto_approve report and
   *  refuses it on a manual one; omitted when the checker verdict is the only reason. */
  semantic_park?: import("./semantic-park.js").SemanticPark;
  status: RunState;
  /** PRD #1392 M2 (#1247 generation fence): the exact claim generation THIS report is made
   *  against, so the api's park transaction settles only the hold that generation opened. Sent on
   *  the forge-unreachable park report; the #1247 reportState closure (M5b) THREADS it onto every
   *  in-flight mutating report (including the older-api untyped forge-park fallback), and the fix
   *  round (E) send-gates it in client.reportState: a `credential_switch_v1` capability worker
   *  stamps OPTIMISTICALLY regardless of the negotiated `claim_generation_fence` feature, a
   *  non-capability (#1391-era) worker feature-gates, 0 (chat's legacy sentinel) is omitted, and on
   *  the exact strict-decode 400 from a rolled-back api the field is stripped and the report retried
   *  ONCE. Additive + optional. */
  claim_generation?: number;
  /** awaiting_approval carries the captured plan; an autopilot `running` report also
   *  carries it, persisted durably via SetRunAutopilotPlan (RC1 #1197). */
  plan_md?: string;
  /** API metadata feature milestone_reconciliation_v1: a confirmed published restore point
   *  covering this gate's source. Never sent on local verification alone. */
  gate_checkpoint_witness?: { source_head: string; published_checkpoint: string };
  /** PRD #1795 M3 (D1): the worker-minted identity (a UUID) of the gate presentation an
   *  `awaiting_approval` report publishes. A retry of the same report reuses it; an SDK same-gate
   *  reclaim reuses the claim's persisted id; every other gate mints a fresh one. Sent ONLY when
   *  the api advertised the `gate_revision_v1` register feature (an older api strict-decodes the
   *  report and would 400 an unknown field) and only beside claim_generation (the api refuses an
   *  id-bearing report without it). Omitted entirely otherwise. */
  presentation_id?: string;
  /** PRD #1795 M3 (D4): an explicit adoption of an id-less gate at this revision (the claim's
   *  `resume_gate_revision` with no `resume_gate_presentation_id`), sent with a fresh
   *  `presentation_id` only by a same-gate SDK re-presentation. Same send gate as
   *  `presentation_id`. */
  adopt_gate_revision?: number;
  /** awaiting_input carries the identity of the question being asked (PRD #88).
   *  REQUIRED on that transition — the api rejects the report without it, because a
   *  park with no question identity can never satisfy the resume guard, so the run
   *  would park and then be unresumable no matter what the user answered. */
  open_question_id?: string;
  /** PRD #1226 M5 (D6): marks an `awaiting_input` report as a COMPLETION-interlock question (the
   *  live owner-decision window), NOT an ordinary #88 clarification. The api stamps
   *  runs.completion_question_at and the owner completion-decision endpoint resolves THIS question by
   *  delivering an `answer` naming open_question_id. Sent (true) ONLY on the completion-question park
   *  (the worker's askCompletionQuestion); an ordinary ask_user park omits it. Additive + optional
   *  and OMITTED ENTIRELY (never `false`) on every other report, so an old worker's payload and an
   *  ordinary clarification park stay identical on the wire. */
  completion_question?: boolean;
  /** completed carries the pushed branch + opened MR. */
  branch?: string;
  mr_iid?: number;
  /** The MR/PR web URL as the forge reported it (PRD #65 D8), reported on completion
   *  alongside mr_iid. Additive + optional: an old worker omits it, the server stores
   *  NULL, and the web falls back to reconstructing the URL from mr_iid (forgeUrls.ts). */
  mr_web_url?: string;
  /** The repo-relative path the lead declared its PRD moved to (PRD #72 M4),
   *  reported on completion alongside branch/mr_iid. Additive + optional and
   *  OMITTED ENTIRELY when there is none — never `null` or `""` — so an old
   *  worker's payload and a new worker's "no move" payload stay the same shape on
   *  the wire. Issue runs only; the server re-gates on `runs.kind` and validates
   *  the path, dropping it rather than failing the report. */
  prd_done_path?: string;
  /** issue #279: a report-only/evidence completion — the run's deliverable was a report,
   *  command output, or verification result with NO code change, so the worker records the
   *  findings and opens NO merge request. Sent (true) on the `completed` report of such a
   *  run, alongside `report_md`. Additive + optional and OMITTED ENTIRELY on an ordinary
   *  push+MR completion — never `false` — so an old worker's payload and a new worker's
   *  normal completion stay the same shape on the wire. Issue runs only; the server re-gates
   *  on `runs.kind`. */
  report_only?: boolean;
  /** issue #279: the lead's short findings summary from signal_done, persisted as the
   *  report body on a report-only completion (worker→api). Sent alongside `report_only`.
   *  The worker clamps length (REPORT_MD_MAX_LEN) for transport hygiene ONLY — the api is
   *  the authoritative control and validates/scrubs/clamps it. Additive + optional and
   *  OMITTED ENTIRELY when the lead declared no summary. */
  report_md?: string;
  /** PRD #929 M2: a scheduled `prompt` run's structured proposal (title + body) from
   *  signal_done, carried on the terminal `completed` report so the server can file it as a
   *  forge issue. Additive + optional and OMITTED ENTIRELY when the run produced no proposal
   *  — never `null` and never a partial `{title}` — so an old worker's payload and a new
   *  worker's ordinary (normal/mr-mode) completion stay byte-identical on the wire. The two
   *  fields are model-authored UNTRUSTED text forwarded verbatim; the api validates/scrubs
   *  before filing. */
  proposal?: Proposal;
  /** PRD #634 M3: worker→api on the `completed` report of a scope-truncated run, so the
   *  server stamps stop_kind='scope_capped'. Additive + optional, OMITTED (never `false`) on
   *  a normal completion so an old worker's payload and a normal completion stay identical on
   *  the wire. Issue runs only; the server re-gates on the run having scope_ceiling set. */
  scope_capped?: boolean;
  /** Verified remote supersession on ci_fix/mr_rework: failed + branch_moved:true,
   *  no fail_origin, with canonical failure_reason
   *  "branch_moved: remote_branch_advanced; superseding_tip=<40-lowercase-hex>".
   *  The proof pins the claim floor, original imported head, publication candidate and
   *  superseding remote tip. A lost push response can mean work was already published.
   *  The API allowlists mr_rework and ci_fix and validates optional cause/tip diagnostics.
   *  Omitted entirely on other reports; no new wire fields. */
  branch_moved?: boolean;
  /** failed carries a human-readable reason. */
  failure_reason?: string;
  /** Issue #5142: on a `failed` eval-trial report with `failure_reason: "wall_exceeded"`, the exact
   *  deadline string the wall stopped at (byte for byte as the API delivered it). Sent only to an API that
   *  advertises `eval_wall_extend_v1`; the client strips it for an older one. */
  eval_wall_stopped_at?: string;
  /** implement⇄review loop counter, reported on running reports (M4). The
   *  server persists it with GREATEST, so a resume never regresses it. */
  iteration_count?: number;
  /** Pinned mid-flight so a resume has the SDK session (M3). */
  session_id?: string;
  /** A ci_fix run's outbound verdict on completion (PRD #6): only "not_code" (the
   *  agent judged the failure not a code problem — the run completes with the
   *  diagnosis and no MR). verified/fix_failed are stamped server-side by the
   *  pipeline sync, never reported here; an issue run omits this. */
  fix_verdict?: FixVerdict;
  /** The roster detected in the clone's `.claude/agents/` (PRD #37 Decision 6).
   *  Sent on the first `running` report AFTER checkout — on the state report, not
   *  the gate, so an autopilot run (which never reports awaiting_approval) records
   *  its roster too. Always sent once detection ran, possibly `[]`: an empty array
   *  means "detected nothing" (the gate's repo card goes inert), while an absent
   *  field/NULL column means "pre-feature run". */
  repo_agents?: RepoAgentSummary[];
  repo_agent_source_commit?: string;
  /** The selection an AUTOPILOT run resolved for itself (PRD #37 Decision 6):
   *  repo agents when detected, else the owner's templates, with no exclusions.
   *  Human-gated runs persist their selection through the `approve_plan` input
   *  instead, so this is absent there. */
  agent_selection?: AgentSelection;
  plan_agent_source?: AgentSource;
  /** The plan's milestone breakdown (PRD #122 M1, Decision 2). Additive + optional
   *  and OMITTED ENTIRELY when absent — never `null` or `[]` — so an old worker's
   *  payload and a new worker's "no milestones" payload stay the same shape on the
   *  wire. Sent on exactly two reports: the CANDIDATE list on the `awaiting_approval`
   *  report (what the human approves at the gate), and the FROZEN list on the
   *  autopilot `running` report (an autopilot run never reports awaiting_approval).
   *  Never sent on any other report in M1. Reporting is fire-and-forget: the server
   *  validates the list (Decision 12) and an informational field never fails a run. */
  milestones?: Milestone[];
  // PRD #84 M4: plan-time inferred requirement set (deterministic detectToolchain()).
  /** Non-provisionable capabilities the run needs (closed vocab {docker, jvm}). Additive
   *  + optional and OMITTED ENTIRELY when empty — never `null` or `[]`. Rides the same two
   *  reports as `milestones` (candidate on awaiting_approval, frozen on the autopilot
   *  running report). */
  required_capabilities?: string[];
  /** Display-only raw detector samples. Absent preserves old observations; {} is a known empty scan. */
  capability_inference_evidence?: CapabilityInferenceEvidence;
  /** Provisionable toolchain names the run needs (e.g. go, node, python, rust, jvm).
   *  Additive + optional, OMITTED ENTIRELY when empty, same discipline as above. */
  required_tools?: string[];
  /** PRD #212: the `git status --porcelain` line list the plan turn produced, computed
   *  as the RUNNER uid. Sent on EVERY awaiting_approval report (Decision 3): `[]` when
   *  the plan turn was clean, so each gate round replaces the server's list. OMITTED by
   *  a pre-#212 worker (the api COALESCE then preserves the column). */
  plan_changed_files?: string[];
  /** A coarse, soft/display-only size bucket ("s"|"m"|"l") for the run's repo. Additive +
   *  optional; may be sent whenever the deterministic scan computed one. */
  size_class?: string;
  /** The lead's live milestone progress (PRD #122 M2, Decision 3). Additive + optional
   *  and OMITTED ENTIRELY when the lead has reported no progress — never `null` or `[]` —
   *  so an old worker's payload and a new worker's "no progress" payload stay the same
   *  shape on the wire. Sent on `running` reports, usually alongside `iteration_count`,
   *  when a `report_progress` signal has been observed — EXCEPT the PRD #122 M6 checkpoint
   *  report, which sends these WITHOUT `iteration_count` (a checkpoint is not an iteration
   *  boundary, so omitting it keeps the GREATEST-merged counter from moving). The two fields
   *  are independent on the wire, so a consumer must not assume they co-occur.
   *  `milestones_completed` is unioned
   *  server-side (monotone); `milestones_in_progress` is a snapshot the server overwrites.
   *  PRD #265 M1: `milestones_completed` ALSO rides the terminal `completed` report — the
   *  lead's signal_done declaration of what it finished — where the server unions it into
   *  the tracker (the same monotone union) so a run that never reported mid-run progress
   *  still reconciles at completion. `milestones_in_progress` is never sent on a terminal
   *  report (it is meaningless there; the server clears it on every terminal transition).
   *  Reporting is fire-and-forget: the server validates membership + shape (Decision 12)
   *  and an informational field never fails a run. */
  milestones_completed?: string[];
  milestones_in_progress?: string[];
  /** PRD #1224 M1: the lead's OPTIONAL per-in-progress-milestone agent attribution.
   *  Additive-optional: omitted entirely by a lead that declared nothing, so the wire
   *  shape matches a pre-#1224 worker. Rides `running` reports only, ALONGSIDE
   *  `milestones_in_progress` (each entry's `id` should also appear there). The api is the
   *  authority on validation (per-entry drop, byte-exact `agent` join, label strip+cap). */
  milestones_agents?: MilestoneAgent[];
  /** PRD #628 M4: the TREE signal that this run's clone reseeded from the DEFAULT branch
   *  on a cross-worker re-claim (`seededFrom === "default"` / `priorCommits === 0`) — no
   *  committed work was recovered, so pass-1's `milestones_completed` is stale and the
   *  server must CLEAR it (ClearRunMilestonesCompleted) rather than union onto it.
   *  Additive + optional and EMITTED ONLY when true, on a single dedicated run-start
   *  `running` report — NEVER on an iteration heartbeat (a clear on every heartbeat would
   *  wipe live progress). Omitted entirely otherwise (a pre-#628 worker, and a resume that
   *  recovered its tree via `seededFrom` "tracking"/"checkpoint"), so the wire shape is
   *  unchanged. Keyed on the TREE signal, NOT the session signal `resume_lineage_break`,
   *  which diverges from it once M2 lands (a re-claim can recover the tree via checkpoint
   *  while the session still breaks). */
  seeded_from_default?: boolean;
  /** limit_wait (PRDs #35/#2360): epoch milliseconds when the exhausted provider
   *  usage window reopens. Claude normalizes SDKRateLimitInfo.resetsAt
   *  (< 10^12 ⇒ seconds ⇒ ×1000); Codex converts structured per-turn account
   *  snapshot seconds to milliseconds and selects the latest selected-window reset.
   *  The server re-validates the value. Absent when no usable reset remains —
   *  the server then falls back to its exponential park schedule. */
  limit_resets_at?: number;
  /** limit_wait (PRDs #35/#2360): provider window type, e.g. "five_hour" —
   *  Claude's SDK rateLimitType or Codex's mapped window duration.
   *  Sent unvalidated ON PURPOSE — the server allowlists the shared vocabulary
   *  and coerces anything else to "unknown" before it reaches the DB, DTO or Slack.
   *  Run-message payloads follow a separate worker-authored path; their readers use
   *  closed lookups. The server owns validation of these state-report fields. */
  rate_limit_type?: string;
  /** failed (PRD #69 M7a): the worker's structured guess at WHY this run is failing,
   *  mapped from the known reason CONSTANT at the report site — e.g.
   *  "provisioning_failed", "credential_unavailable" or "rate_limited". Additive +
   *  optional and OMITTED for an ordinary agent failure (the server then defaults it
   *  to 'agent_failure'). Sent UNVALIDATED on purpose, exactly like `rate_limit_type`:
   *  the server allowlists it against its own closed enum and drops anything else,
   *  so the authoritative copy of the vocabulary stays on the trusted side. */
  fail_origin?: string;
  /** failed (PRD #377 M1): the agent's branch diff, preserved for a human to land when the
   *  run fails before its push (a workflow-scope, CI-config guard, history-rewrite or
   *  base-align failure). Additive + optional and carried only on such a `failed` report
   *  (worker→api); the worker already
   *  secret-scrubs it (redactText) and then size-caps it (capReviewDiff in scanGatedPatch), and the server
   *  clamps it again before storing. Absent on every other report. */
  preserved_patch?: string;
  /** issue #559 M2: the worker-provided wake-guard watermark, sent ONLY on the
   *  `awaiting_followup` report — the highest `follow_up` input id the worker has already
   *  applied/delivered (SteeringChannel.getLastDeliveredFollowUpId). The server clamps and
   *  floors it (`GREATEST(0, LEAST(@open_followup_id, MAX(consumed follow_up id)))`) and
   *  falls back to its server-derived MAX(consumed) when this is absent. Reporting the
   *  last-DELIVERED id (which does NOT advance during the park report's DB round-trip)
   *  excludes a follow-up consumed mid-round-trip from the watermark, so its later wake
   *  succeeds instead of stranding the run. Additive + optional. */
  open_followup_id?: number;
  /** PRD #1226 M4 (D5): the EXACT final head H a COMPLETED report is made against — the
   *  commit the alignment/push path landed. The api consumes the completion permit issued
   *  for (run, contract_revision, branch, head), so the head reported here must be the same
   *  40-hex commit the permit was bound to. Additive + optional and ABSENT on a legacy /
   *  non-completed report — an old worker omits it and a non-interlocked completion has no
   *  permit to match. */
  head?: string;
  /** PRD #1392 M2 (D9/D10): the typed cause of a `recovery_wait` park. The worker sends
   *  "forge_unreachable" (the pre-clone transient-forge park, gated on `recovery_park_cause`),
   *  issue #1766, "vault_locked" (a Codex credential refresh/release deferred by a locked owner
   *  vault, gated on `recovery_cause_vault_locked`; an api without that feature gets the untyped
   *  park), "codex_account_unavailable" (a boundary account deferral, gated on
   *  `recovery_cause_codex_account_unavailable` and server-decided under lock), and, PRD #1809 D6,
   *  "data_volume_full" (a write to the worker's data volume stayed
   *  disk-full after a reclaim and one retry, or the claim preflight found the volume full; gated
   *  on `recovery_cause_data_volume_full`, an api without it gets the untyped park; the api 400s
   *  this cause without `claim_generation`, so it is never sent for a chat claim).
   *  Retained recovery uses "retained_recovery_exhausted" for confirmed budget exhaustion
   *  (feature `recovery_cause_retained_recovery_exhausted`, timed or owner-held) and
   *  "retained_recovery_adoption_failed" for a confirmed persisted adoption refusal
   *  (feature `recovery_cause_retained_recovery_adoption_failed`, owner Resume or Cancel only,
   *  no automatic retry). Issue #3767: "anthropic_spend_limit" parks a Claude lead whose terminal
   *  was an Anthropic organization or workspace spend-limit 400 (feature
   *  `recovery_cause_anthropic_spend_limit`; owner-held, the api writes a NULL retry; sent once,
   *  fenced by a positive claim generation, never re-sent untyped). Both retained causes require a positive claim generation and exact fenced ACK;
   *  feature absence keeps the retained terminal fallback. The api validates its cause enum
   *  before SQL, and a legacy/untyped park omits it (NULL). Additive + optional and OMITTED ENTIRELY on every
   *  other report so a pre-#1392 worker's payload and an ordinary (empty-turn) recovery park
   *  stay byte-identical on the wire; an api that predates the field 400s a report carrying it,
   *  which the worker's capability-aware fallback avoids by only sending it when the api
   *  advertised `recovery_park_cause` at register (D7). */
  /** Codex measured idle parks use codex_idle_stall only with
   * recovery_cause_codex_idle_stall_v1 and a positive, stampable generation. This
   * contract never downgrades after negotiation; both idle kinds carry progress. */
  recovery_cause?: string;
  /** Issue #1324 D3/D8: with `recovery_cause: "forge_unreachable"`, the park is a PUBLICATION-phase park of
   *  a run with an active publication intent. Sent only to an api that advertised publication_resume_v1
   *  and always together with publication_surface, publication_step and a positive claim_generation. An
   *  enrolled run's legacy untyped park is refused 409 `publication_enrolled`; this typed park for a run
   *  with no active intent is refused 409 `publication_not_enrolled` (see StateAck.reason). */
  recovery_phase?: "publication";
  /** Issue #1324: which forge surface the transient outage hit (the api keys its origin cooldown on it). */
  publication_surface?: "git" | "api";
  /** Issue #1324: the publication step that met the outage. */
  publication_step?: "floor_refresh" | "push" | "mr_create";
  /** Issue #1324: optional 40-hex checkpoint tip a peer may claim the run from; the api records it only
   *  when it is the run's current published checkpoint tip. */
  handoff_checkpoint_tip?: string;
  /** Issue #1324 M5: a worker-reported publication OWNER HOLD, a state report and never a failure. Sent as
   *  `recovery_wait` + `recovery_cause: "forge_unreachable"` + `recovery_phase: "publication"` with a positive
   *  claim_generation, and with publication_surface and publication_step ABSENT (they mark a forge outage; a
   *  hold is not one). The api stamps it NULL (no automatic retry; an owner Resume queues one publication-only
   *  episode), keeps custody and the active intent, and leaves the forge park count alone. Refused 409
   *  `publication_not_enrolled` when no intent is active and 409 stale_claim on a stale generation. */
  publication_hold_reason?: PublicationHoldReason;
  /** PRD #1733: with `recovery_cause: "provider_outage"` only (the api 400s it on any other report),
   *  the count of successful model turns completed since this flight started, so the api
   *  can tell a streak of unproductive outages from one that made progress in between. Gated on
   *  `recovery_cause_provider_outage` and sent together with that cause; omitted otherwise. */
  productive_turns?: number;
  /** Successful model turns since this flight started, durably consumed by the api to clear
   *  the old provider-outage streak on a nonprovider recovery_wait park (cause absent,
   *  empty_turn or data_volume_full). Nonnegative int32; requires a positive claim_generation
   *  and provider_progress_on_recovery_park_v1. A negotiated codex_idle_stall park
   *  requires it, including zero, under recovery_cause_codex_idle_stall_v1 alone.
   *  Credential deferrals never send this evidence. */
  provider_progress_turns?: number;
  /** PRD #1809 D6: qualifies a `recovery_cause: "data_volume_full"` park. `true` parks WITHOUT
   *  counting toward the api's lifetime cap (UZI_RUN_DISK_PARK_MAX), for M4's soft cache-cap park;
   *  absent or false is a counted park, and past the finite cap the api holds the run for owner
   *  Resume with a NULL retry time and unchanged count. The api 400s it with any other cause, and only accepts it once it
   *  advertises `recovery_cause_data_volume_full`. The disk-full handling (M5) never sends it. */
  disk_park_preventive?: boolean;
  /** Issue #4046: qualifies a `recovery_cause: "retained_recovery_exhausted"` park. `true` says every
   *  recovery reservation this flight positively witnessed in the window ended in a data volume capacity
   *  refusal, so the api holds the run for the owner (uncounted, NULL retry time) instead of retrying on
   *  a timer. Sent only when the api advertised `retained_recovery_capacity_hold_v1` at register; absent
   *  is today's counted park. */
  retained_capacity_only?: boolean;
  /** Issue #4177: qualifies a `retained_recovery_adoption_failed` park with why the retained adoption was refused.
   *  Only with state `recovery_wait`, that cause and a positive `claim_generation`; closed set. Sent only when
   *  the api advertised `recovery_detail_adoption_refusal_v1` at register (an older api 400s the unknown field).
   *  Absent selects the generic text and never permits adoption. */
  recovery_detail?: "secret_remediation_active" | "remediation_proof_unknown" | "source_end_declined";
  /** Issue #4918: display-only evidence of an adoption refusal, beside `recovery_detail`. Sent only when the api
   *  advertised `recovery_detail_evidence_v1` at register (an older api 400s the unknown fields), only on a
   *  `retained_recovery_adoption_failed` park whose detail pairs with the reason (the three active reasons with
   *  `secret_remediation_active`, `proof_unavailable` with `remediation_proof_unknown`), and only with a
   *  `recovery_detail`. Closed set, and no gate: the api and the owner read it for display, nothing is decided from it.
   *  The finding record carries 12-hex commit ids, closed-set detector/attribution names, a gitleaks rule id or a
   *  declared variable NAME, and never a path, a message or a value. */
  recovery_detail_reason?: "finding_on_source" | "restricted_root_reachable" | "restricted_root_on_related_tip" | "proof_unavailable";
  recovery_detail_finding?: {
    commit: string;
    detector?: "gitleaks_rule" | "exact_value";
    rule_id?: string;
    attribution?: "commit_hit" | "object_history" | "scanned_tip" | "path_change" | "detector_commit";
    variable?: string;
    more?: number;
  };
  /** PRD #1809 D8: on a process-ending park report that published a checkpoint (the usage-limit
   *  park, the owner pause park, a recovery park including the mid-run `data_volume_full` one),
   *  whether that published checkpoint contains the run's latest committed work. `false` when the
   *  fetch-back of the clone into the worker bare failed or the bare's tracking ref does not cover
   *  the clone's HEAD, so the checkpoint on origin is older than the work (the #1798 incident: the
   *  park said "checkpoint published" while the latest commits lived on the worker only). OMITTED
   *  when no checkpoint was published on this park or its content is unknown. "Checkpoint
   *  published" keeps meaning only that a ref was published; this field says what it holds. Sent
   *  ONLY to an api that advertised `run_checkpoint_durability` at register (the /state decode is
   *  strict, so an older api would 400 it). Informational: the worker's custody handling does not
   *  key on it. */
  checkpoint_contains_latest?: boolean;
  /** PRD #1391 Run B M3 (D3): the worker's DURABLE message fence on a run-lane TERMINAL
   *  (completed/failed) report — the run's last emitted seq after the final batcher flush. The api
   *  refuses the transition with a typed 409 `messages_pending` while `runs.last_seq` is below it OR
   *  the trace is not contiguous through it, so judge/task-review/notifications never fire ahead of
   *  a complete trace. NEGOTIATED (D9): the worker sends it ONLY to an api that advertised
   *  `terminal_fence` at register (the resolve/send path gates on client.hasFeature), never to an
   *  older api that would strict-decode it as an unknown field. Validated `>= 0` server-side.
   *  Additive + optional and OMITTED ENTIRELY on every non-terminal report and by a pre-#1391
   *  worker, so the wire shape is unchanged. */
  messages_through_seq?: number;
}

/** Atomic server snapshot. Candidate authority still requires the exact applied running ACK. */
export interface PlanCrossCheckReconciliation {
  leadLastSeq: number;
  claimGeneration: number;
  planCrossCheckSettled: boolean;
  gateRevision: number;
  gatePresentationId?: string;
  gatePayloadDigest?: string;
  currentPlanSHA256: string;
}

/** API proof for exactly one completed generation, independent of archive coverage.
 * Observed branch head may be a descendant of final_head. No physical cleanup is implied. */
export interface CompletedPublicationReceipt {
  hold_id: string;
  run_id: string;
  owner_id: string;
  worker_id: string;
  generation: number;
  final_head: string;
  repo_id: string;
  connection_id: string;
  project_id: number;
  forge_type: "gitlab" | "forgejo" | "github";
  base_url: string;
  branch: string;
  mr_iid: number;
  observed_branch_head: string;
}

export type CompletedPublicationReason =
  | "completion_identity_missing" | "not_completed" | "identity_changed"
  | "mr_missing" | "branch_missing" | "branch_mismatch" | "head_mismatch"
  | "not_ancestor" | "ancestry_unknown" | "forge_timeout" | "unsupported_feature"
  | "terminal_preservation_pending" | "terminal_preservation_refused";

// Terminal preservation (issue #4007): TS mirrors of api/internal/apitypes/terminal_preservation.go.
export type TerminalAbandonedClass = "ignored" | "cold_dirty";

export interface TerminalPreservationRequest {
  generation: number;
  tip: string;
  prior_tip?: string;
  manifest: {
    run_id: string;
    generation: number;
    worker_id: string;
    roots: Array<{ source_id: string; attempt_id: string; commit: string; tree: string }>;
    abandoned: Array<{ class: TerminalAbandonedClass; source_id: string; extents: { files: number; bytes: number } }>;
  };
  disposition: "preserve";
  /** Standard-base64 raw (non-thin) packfile; omitted when the tip is already on the forge. */
  pack?: string;
}

export const TERMINAL_CONTRIBUTION_STATES = [
  "published", "invoked", "publish_unknown", "refused", "recorded", "prepared",
] as const;
export type TerminalContributionState = (typeof TERMINAL_CONTRIBUTION_STATES)[number];

export const TERMINAL_REASONS = [
  "send_suppressed", "create_refused", "update_refused",
  "unsupported", "hold_missing", "identity_changed", "excluded_origin", "manifest_invalid",
  "manifest_mismatch", "generation_bound", "prior_tip_mismatch", "preservation_retired",
  "publication_in_flight", "forge_unavailable", "pack_invalid", "pack_too_large", "tip_missing",
  "ci_config_guard", "not_descendant", "root_unreachable", "tree_mismatch", "walk_too_large",
  "foreign_tip", "authority_changed",
] as const;
export type TerminalReason = (typeof TERMINAL_REASONS)[number];
/** Reasons a non-200 can carry that the server never stores or lists in the vocabulary fixture. */
export type TerminalWireOnlyReason = "busy" | "stale_claim" | "missing_claim_generation" | "invalid_request";
export type TerminalWireReason = TerminalReason | TerminalWireOnlyReason;
/** The stored run_terminal_contributions.disposition values; the request's "preserve" is never echoed. */
export type TerminalResponseDisposition = "preserved" | "closed_issue_abandoned" | "closed_pr_abandoned";

export interface TerminalPreservationResponse {
  preservation_id: string;
  contribution_id: string;
  ref: string;
  tip: string;
  state: TerminalContributionState;
  preservation_state: string;
  disposition: TerminalResponseDisposition;
  reason?: TerminalReason;
}

/**
 * What the server answered a state report with (PRD #35's park acknowledgement
 * contract). Both the 200 and the 409 path return `{"run": <RunDTO>}`, so the run's
 * REAL status has always been on the wire; `reportState` used to discard it.
 *
 * 🔴 THE PARK DECISION KEYS ON `status`, NEVER ON `applied`. A caller deciding
 * whether to preserve on-disk state must test `status === "limit_wait"` positively.
 * `applied` is diagnostics only, and using it here is a trap with a live failure
 * mode: "not parked" has five causes, and on THREE of them — the retry budget
 * exhausted, the RUN_LIMIT_MAX_PARK clamp exceeded, and the `wait_on_limit=false`
 * coercion — the server *fails the run and answers 200*, so `applied` is **true**.
 * Those three are the designed terminal paths for a run that keeps hitting limits,
 * i.e. the exact population this feature serves, so an `applied`-keyed branch leaks
 * the clone, the plugin dir and up to ~170 MB of run HOME on the most common cause
 * of all.
 *
 * Testing one literal positively is also why there is no enumeration of the five
 * causes: the default arm becomes "the run is not parked", so an unforeseen cause, a
 * future status, an older server and a parse failure all land on the safe side by
 * construction. An enumeration would go stale; this cannot.
 */
export interface StateAck {
  /** Issue #4838: present only on an APPLIED publication forge-auth park; the strictly parsed receipt. */
  publicationHoldReceipt?: Readonly<{ reason: string; claim_generation: number }>;
  /** Cause read from the same RunDTO as status; required to confirm a typed idle park. */
  recoveryCause?: string;
  recoveryDetail?: string;
  /** Local acceptance proof from the memory park RPC, never a serialized API receipt.
   *  Only this binding authorizes marking a memory park; status/applied alone do not. */
  readonly memoryParkAccepted?: Readonly<{
    run_id: string;
    worker_id: string;
    register_nonce: string;
    claim_generation: number;
    memory_episode: number;
  }>;
  /** Request-local guard projection; completion permit and frozen contract authority remain unchanged. */
  completionProjection?: { revision: number; deferredIds: string[] };
  completionAttempts?: number;
  budgetUsedSeconds?: number;
  runId?: unknown;
  workerId?: unknown;
  workerIdentityMatches?: boolean;
  /** The actual request generation, after feature and strict-decode fallback selection. */
  sentClaimGeneration?: number;
  /** Exact server presentation; malformed presence never becomes legacy absence. */
  semanticGate?: SemanticGateAck;
  semanticGateMalformed?: true;
  /** PRD #1230 M4: the run's frozen maintainer-pending projection; absent is legacy. Presence that
   *  fails the strict bounded decode sets completionPendingMalformed and never degrades to absence. */
  completionPending?: import("./completion-pending.js").CompletionPending;
  completionPendingMalformed?: true;
  revisionInputId?: number;
  supersededRevisionInputIds?: number[];
  staleRevisionSource?: boolean;
  /** Validated by WorkerClient against registration, request and known inventory. */
  completedPublicationReceipt?: CompletedPublicationReceipt;
  completedPublicationReason?: CompletedPublicationReason;
  reconciliation?: PlanCrossCheckReconciliation;
  /** Issue #3859: the server's top-level answer to a report that carried registration_evidence.
   *  Logged only; no behavior branches on it. */
  registrationEvidence?: "recorded" | "refused";
  /** Issue #4257: the server's top-level answer to a report that carried checkpoint_publication. */
  checkpointPublication?: CheckpointPublicationAck;
  /** Whether the server applied the transition. Diagnostics and logging only —
   *  see the warning above before branching on it. */
  applied: boolean;
  /** The run's authoritative status after the report, as the server reported it.
   *  A plain string, NOT `RunState`: `RunState` is what a worker may REPORT, while
   *  this is any status a run may hold ("queued", "cancelled", …).
   *  `undefined` when the server's answer carried no readable status — an older
   *  server, an unparseable body, or a 4xx recognised as already-terminal by its
   *  text. Undefined must always be treated as "not parked". */
  status?: string;
  /** PRD #1497 M2: the run's `hold_reason` after the report, read off the SAME `{run: RunDTO}`
   *  body as `status` (the DTO's `hold_reason` field). It is the ONLY signal that distinguishes a
   *  SERVER-side wall park (status `paused` + hold_reason `budget_exhausted`) from every other
   *  fenced/superseded stale-claim ACK: the reportState closure throws a distinct
   *  ServerWallParkedError on that pair, AHEAD of StaleClaimError, so a fenced-out flight whose
   *  run the sweep already parked at the wall ends non-terminal (clone + HOME retained) instead of
   *  a plain stop. null/absent (older server, an unparseable body, a run with no hold) leaves it
   *  undefined, treated as "no hold" — the safe default. */
  holdReason?: string | null;
  repoAgentSourceCommit?: string;
  /** The server-computed effective per-run budget (PRD #122 M2, Decisions 5/5b), read
   *  off the SAME `{run: RunDTO}` body as `status`. `budgetMaxIterations` is the scaled
   *  total implement/review turn ceiling; `budgetWallSeconds` is the effective wall clock
   *  the sweeper enforces. Both are the mechanism by which a FRESH run (frozen mid-run at
   *  plan-approval, after its claim was already issued) learns its scaled budget — a
   *  resume gets the same numbers on the claim config instead. Null/absent (older server,
   *  a run with no milestones, an unparseable body, a non-numeric value) ⇒ leave the
   *  worker's current budget unchanged. */
  budgetMaxIterations?: number;
  budgetWallSeconds?: number;
  /** Issue #1626: the run's FROZEN completion-contract revision, read off the SAME
   *  `{run: RunDTO}` body as `status` (the DTO's `completion_revision` field). It is the
   *  mechanism by which a FRESH interlocked run — whose contract froze mid-run at plan approval
   *  or on the autopilot plan report, AFTER its claim was issued without one — learns the
   *  revision its completion permit must echo (a resume gets it on the claim config's
   *  `contract_revision` instead). An integer >= 1 only; null/absent (older server, a
   *  legacy/never-frozen run, an unparseable body, a non-integer value) ⇒ undefined = "no
   *  revision update". */
  contractRevision?: number;
  /** PRD #1189 M1 (D6): the run's TOTAL wall-clock budget the server serves — the DTO's
   *  `budget_total_seconds` field, COALESCE(budget_wall_seconds, RUN_TIMEOUT) +
   *  budget_extension_seconds. When present it is the authoritative served wall and the
   *  sdk-executor re-arms its hard wall UPWARD to it so an owner-granted extension lifts the
   *  wall of a run already executing. Null/absent (older server, a run with no wall deadline,
   *  an unparseable body) ⇒ the executor falls back to `budgetWallSeconds`. */
  budgetTotalSeconds?: number;
  /** The operator scope ceiling and the server's fresh completed-milestone count (PRD #634
   *  M2), read off the SAME `{run: RunDTO}` body as `status` and the budget. `scopeCeiling`
   *  is the count of milestones the run may complete over the immutable frozen list (absent ⇒
   *  unbounded); `completedCount` is `run.milestones_completed.length`. m3's loop-top honor
   *  gate reads them; both absent/non-numeric ⇒ no scope signal on this ACK. */
  scopeCeiling?: number;
  completedCount?: number;
  /** Issue #1514: the ids in `run.milestones_completed` (strings only); absent when not an array. */
  completedIds?: string[];
  /** PRD #1190 M2: the SERVER-DECIDED pause boundary, read off the SAME `{run: RunDTO}` body
   *  as `status` (the DTO's `pause_requested` field). The server owns the boundary rule
   *  (pause_mode='now', or 'milestone' once the in-flight milestone completed / on a run with
   *  no frozen milestones — Decision 4); the worker just HONOURS the boolean. m2's loop-top
   *  pause branch reads it (via IterationBudget). Absent/non-boolean (older server, unparseable
   *  body) ⇒ treated as false = "no pause requested". */
  pauseRequested?: boolean;
  /** PRD #1226 M4 (D3): the SERVER-DECIDED one-shot `budget_exhausted` steer, read off the SAME
   *  `{run: RunDTO}` body as `status` (the DTO's `completion_budget_exhausted` field, built beside
   *  `pause_requested`). true when the server has stamped the run's completion budget exhausted,
   *  steering a live post-attempt worker into the completion hold. The worker just HONOURS the
   *  boolean; the server owns the rule. Absent/non-boolean (older server, unparseable body) ⇒
   *  treated as false = "no budget-exhausted steer". */
  budgetExhausted?: boolean;
  /** The TOP-LEVEL disposition reason the api returns on a 409 (and, where present, a 200). Read
   *  from the body's TOP LEVEL, NOT off `run`. Absent on an ordinary ack. Its vocabulary spans two
   *  features:
   *    - PRD #1392 M2 (D10) forge-park refusals: "stale_claim" (#1247: the run moved on under this
   *      worker, so stop silently) or "custody_unsettled" (the exact-hold cardinality/evidence step
   *      could not settle, so take today's failed path).
   *    - PRD #1391 Run B M3 (D3) terminal fence refusals: "messages_pending" (the trace is not yet
   *      contiguous through the reported `messages_through_seq`, so the resolve path fills the gaps
   *      from the message-gaps read and re-sends) or "gap_unrecoverable" (the hole below the fence
   *      exceeds `WORKER_GAP_FILL_MAX`, so the journal is marked blocked, D13). */
  reason?: string;
  /** PRD #1392 M2 (D10): the retry-not-before stamp the api returns on a `recovery_wait` ack —
   *  a field ON the RunDTO (`run.recovery_retry_not_before`), NOT top-level — so the pre-clone
   *  forge-park feed event can quote when the run resumes. An RFC3339 string as the api marshals
   *  it; NULL means automatic forge retries exhausted; waiting for owner Resume or Cancel; absent retains historical backoff copy. */
  recoveryRetryNotBefore?: string | null;
  /** PRD #1247 M5b: the worker-facing held-state credential-switch signal, read TOP-LEVEL off the
   *  /state ack body (beside `run`, on both the 200 ack and the ordinary not-applied 409). Present
   *  when a switch is pending for the claim the worker still holds; the `generation` is the one the
   *  worker must release at. Absent otherwise. M5b (MINOR-7) trips the switch off it — the
   *  reportState closure calls steering.tripCredentialSwitch(generation). */
  credentialSwitch?: { generation: number; op_id?: string };
  /** PRD #1247 M5b: true when the /state ack carried the top-level `disposition: "stale_claim"`
   *  (a 409) — a held-state switch RELEASED this claim, or a reclaim SUPERSEDED it, so the old
   *  flight must STOP without further reports. Absent otherwise. The reportState closure throws
   *  StaleClaimError on it (BLOCKING-4), which the executeClaim catch chain turns into a clean
   *  stop — no terminal report, no preserve flag. */
  staleClaim?: boolean;
  /** Issue #4628: true when a park or fail report was refused with a 409 `{run, reason: "fresh_resume_pre_seed"}`: the run's
   *  fresh resume transfer is claimed for this worker and not yet seeded, so the report was a zero-row no-op. The flight abandons
   *  the transfer instead of reading the refusal as "the run moved on". Absent otherwise. */
  freshResumePreSeed?: true;
  /** PRD #1247 M5b (BLOCKING-2 rework): true when the /state ack carried `disposition: "released"`
   *  on a 200 — the held-state credential-switch RELEASE applied. The server sets it for BOTH a
   *  fresh requeue (status 'queued') and an idempotent release after a reclaim (status 'running'),
   *  so enterCredentialSwitch treats the release as done off this flag, not off status === 'queued'
   *  (which missed the idempotent-after-reclaim success and gave up on a server-confirmed release). */
  credentialSwitchReleased?: boolean;
  /** issue #3181: true when the 200 ack carried `disposition: "held"` (the hold report applied). */
  credentialSwitchHeld?: boolean;
  /** issue #3181: true when the 200 ack carried `disposition: "hold_settled"`. */
  credentialSwitchHoldSettled?: boolean;
  /** Issue #4201: true when the 200 ack carried `disposition: "uncertain"` (the uncertain report applied). */
  credentialSwitchUncertain?: boolean;
  /** Issue #3985: true when the 200 ack carried `disposition: "clarification_settled"`. */
  clarificationSettled?: boolean;
  /** Issue #4479: the TOP-LEVEL `followup_park_seq` of an applied `awaiting_followup` ACK. A positive
   *  safe integer only; absent (older api, the run no longer parked, any other shape) means none. */
  followupParkSeq?: number;
  /** Issue #4479: the folded reply to a `followup_finalize` report, set on that report's ACK only.
   *  `admitted` needs a 200 with `applied: true`, disposition `followup_finalize_admitted` and run
   *  status `running`; `refused` needs a 409 with `applied: false` and a known reason; a
   *  `stale_claim` disposition keeps its own result; any other answer is `unconfirmed`. */
  followupFinalize?: FollowupFinalizeResult;
  /** Issue #5068: the folded reply to a `plan_approval_expired` report, set on that report's ACK only.
   *  `applied` needs a 200 with `applied: true`, the `plan_approval_expired` disposition, run status
   *  `cancelled` and terminal_outcome `plan_expiry`; any other answer is typed or `unconfirmed`. */
  planApprovalExpiry?: PlanApprovalExpiryResult;
  /** Issue #5068: the TOP-LEVEL `terminal_outcome` of an ACK whose run is `cancelled`. Absent from an
   *  older api, which means unknown and is never read as plan_expiry. */
  terminalOutcome?: TerminalOutcome;
  /** PRD #1795 M1 (decision 5): the TOP-LEVEL `gate_revision` of an `awaiting_approval` ACK — the
   *  revision the report was answered with, allocated or returned inside the report's transaction.
   *  The gate confirms THIS revision for bound-verdict matching. A positive integer only; absent
   *  (older api, another report, an unparseable body) ⇒ undefined = "nothing confirmed". */
  gateRevision?: number;
}

export interface UserInput {
  id: number;
  kind: InputKind;
  /** Per kind: `follow_up` carries the user's message, `reject_plan` the reason,
   *  `cancel` nothing — and `approve_plan` carries the JSON-encoded AgentSelection
   *  (PRD #37). Parse it with parseAgentSelection + resolveAgentSelection: an ABSENT
   *  body uses the run default (repo if detected), but a malformed one resolves to
   *  `own`, never the untrusted repo source. */
  body?: string | null;
  created_at?: string;
  /** Issue #1800: when a follow_up was reported as included in a prompt (GET /follow-ups only;
   *  absent until then). */
  included_at?: string;
  /** Issue #1800: GET /follow-ups only. True when the api tracks inclusion for this row, so an
   *  absent `included_at` means "consumed but never put into a prompt". Absent/false from an api
   *  that predates inclusion reporting. */
  inclusion_reported?: boolean;
  /** PRD #1795 M1 (D3): the verdict row's persisted gate binding: "bound" (with `gate_revision`,
   *  the revision the verdict was stamped against) or "unbound" (sent while no gate was visible).
   *  Both ABSENT for a legacy row (before the migration, an older api, or a non-verdict kind), which
   *  keeps today's epoch handling. Any other shape is malformed and fails closed
   *  (steering.ts parseGateBinding). */
  gate_binding?: string;
  gate_revision?: number;
}

export interface InputsResponse {
  inputs: UserInput[];
  /** Already cancelled server-side: stop this exact flight without another terminal report. */
  terminal_cancelled?: { run_id: string; generation: number };
  /** Issue #5068: the provenance of `terminal_cancelled`, a sibling of it. Absent means owner cancel. */
  terminal_outcome?: TerminalOutcome;
  /** PRD #1247 M5b: the held-state credential-switch signal, surfaced on EVERY inputs response —
   *  including an empty-inputs poll (the idle gate/question/follow-up waiters poll this route
   *  continuously) — so the worker holding the current claim learns a switch was requested. Present
   *  only when a switch is pending for this claim; omitted otherwise. M5b trips the switch off it —
   *  the runner's inputs poll calls steering.maybeTripCredentialSwitch(generation). */
  credential_switch?: { generation: number; op_id?: string; target_secret_id?: string };
  /** PRD #2603: the run's effective "Now summary" setting (admin switch AND the owner's user
   *  setting). Absent means OFF: a new worker against an older api, or a reply that took an
   *  early return, never spends tokens on a summary. */
  now_summary?: boolean;
  /** Issue #1673: true when the reply is a read-only replay the worker must ACK and apply. Absent
   *  on a consume-on-read reply (an older api pod mid-roll), which the worker routes at once. */
  receipts?: boolean;
}

/** Response of the interactive park-skip ownership probe (issue #559): the current
 *  status of a run this worker owns. A 404 (not owned / reclaimed) is signalled by a
 *  thrown RequestError, not by this shape. */
export interface RunOwnershipResponse {
  /** Issue #5068: true only when the run was cancelled by the plan-approval expiry terminal. Absent
   *  or false (an older api) is never read as plan_expiry. */
  plan_expired?: boolean;
  /** Same-row gate identity; unknown ownership never authorizes a provider start. */
  gate_revision?: number;
  /** Same-row park classification; omission cannot prove an ordinary owner pause. PRD #1733: the
   *  worker reads a `paused` + `provider_unavailable` pair as an accepted provider-outage park whose
   *  ack was lost; an absent field (an api that does not expose it) is never read as that pair. */
  hold_reason?: string | null;
  claim_released?: boolean;
  inventory_guarded?: boolean;
  status: string;
  /** PRD #1391 Run B M4: the run's current `claim_generation` (additive on the probe). The run-lane
   *  claim router proceeds to execute ONLY on a `claimed`/`running` row AT the claim's generation; a
   *  DIFFERENT generation ends the attempt (a newer claim owns the run). ABSENT from an older api ⇒
   *  undefined, which the router treats as "generation unknown, cannot prove a mismatch" and so does
   *  not refuse on generation alone. */
  claim_generation?: number;
  /** PRD #1392 M2 (D10): the run's `recovery_retry_not_before` stamp, added to the ownership
   *  probe so a forge park reconciled through the probe (a transport failure lost the report
   *  ack) can still quote when it resumes. An RFC3339 string when the run is parked with a
   *  stamp; NULL means automatic forge retries exhausted; waiting for owner Resume or Cancel. An absent stamp retains historical backoff copy. */
  recovery_retry_not_before?: string | null;
  /** Issue #3860: true only when the server sees `stop_kind = 'cancelled'` plus a deliverable pending
   *  cancel input on the same row. A value absent from an older api means unknown, never a cancel. */
  cancellation_requested?: boolean;
  /** Issue #4838: the run's parked `recovery_cause`; null when it holds none. Absent (older api) is unknown. */
  recovery_wait_cause?: string | null;
  /** Issue #4838: the run's parked `recovery_phase`; null when it holds none. */
  recovery_wait_phase?: string | null;
  /** Issue #4838: the typed publication hold reason the row carries; null when none. */
  publication_hold_reason?: string | null;
  /** Issue #4838: the claim generation whose forge-auth park an owner Resume must outlive; null when none. */
  publication_auth_hold_generation?: number | null;
}

/** PRD #1391 Run B M3 (D3): one missing seq range in a run's message trace, as the message-gaps
 *  read returns it. Inclusive `[first, last]`; the resolve path fills every seq in the range with a
 *  per-seq "unrecoverable gap" tombstone so the trace becomes contiguous and the terminal fence
 *  can pass. */
export interface MessageGap {
  first: number;
  last: number;
}

/** PRD #1391 Run B M3 (D3): a page of a run's missing message-seq ranges in `[1..through]`, from
 *  GET /worker/runs/{id}/message-gaps?claim_generation=G&through=N&limit=&cursor=. The api
 *  authorizes the worker's exact current, unreleased generation in the same SQL snapshot as the
 *  gap read. `next_cursor` is present only when more pages remain and becomes the next cursor. */
export interface MessageGapsResponse {
  gaps: MessageGap[];
  next_cursor?: number;
}

/** Response of the issue #1319 orphan-classification read (GET
 *  /worker/runs/{claimantId}/orphan-classification?owner=<ownerRunId>): the authoritative
 *  identity of a clone-orphan OWNER run, scoped server-side to the worker's owner (user) +
 *  the claimant's repo. Nullable columns carry SQL NULL as JSON null. Mirrors the api's
 *  RunOrphanIdentity handler response. A 404 (owner not in that scope) throws RequestError. */
export interface RunOrphanClassificationResponse {
  status: string;
  repo_id: string;
  kind: RunKind;
  issue_iid: number | null;
  branch: string | null;
  pipeline_ref: string | null;
  pipeline_id: number | null;
}

// ── Durable run recovery worker RPC (PRD #1296 M1, D8) ─────────────────────────
// The frozen worker↔API archive request/response shapes. TYPES ONLY here — no client
// methods (that is M3). They mirror api/internal/apitypes/recovery.go verbatim (the Go
// worker-facing DTOs), so a drift is a review-visible edit on both sides. Raw bundle
// bytes never appear in JSON (D6): the upload streams them as the request body; the
// manifest below carries only the metadata bound to those bytes.

/** RecoveryReserveRequest reserves (or idempotently re-reserves) a capture under the
 *  run's open custody hold. source_sha is the original committed head H; attempted_head_sha
 *  is the provenance H' (omitted when no publish was attempted); idempotency_key is the
 *  worker's durable source-journal identity, so a lost ACK re-reserves the SAME capture. */
export interface RecoveryReserveRequest {
  coverage_digest?: string;
  run_id: string;
  idempotency_key: string;
  source_sha: string;
  attempted_head_sha?: string;
  /** The exact claim generation this capture belongs to (PRD #1349 M1). A v2 worker sends
   *  it so the reserve binds to the ONE hold it took at that generation; a v1 worker omits
   *  it (the server falls back to the newest-hold reserve). The call sites that populate it
   *  are M2's — M1 only threads the field onto the wire. */
  generation?: number;
}

/** RecoveryReserveResponse is the reserve ACK: the server-minted capture id and its
 *  current lifecycle state ('preparing' on a fresh reserve, or the existing state on an
 *  idempotent retry). */
export interface RecoveryReserveResponse {
  capture_id: string;
  state: string;
}

/** RecoveryUploadManifest is the byte-manifest the worker binds ONCE (compare-and-set)
 *  before/at the streaming upload of the verified bundle. byte_size/checksum are the
 *  complete-bundle facts the server verifies; chunk_count is the expected ordered-chunk
 *  inventory; prerequisite_shas lists actual bundle-header dependencies. Guarded
 *  cached dependencies require retained local custody; they are not fresh forge proof. The bundle bytes stream as the request body, never in this JSON. */
export interface RecoveryUploadManifest {
  byte_size: number;
  checksum: string;
  chunk_count: number;
  prerequisite_shas?: string[];
}

/** RecoveryCaptureStatusResponse is the worker's by-id status poll of a capture, used to
 *  handle lost ACKs and to decide on restart whether the manifest is already bound.
 *  byte_size/checksum/expires_at surface the bound manifest and ready expiry when present;
 *  reason carries a bounded sanitized needs_action/error reason. */
export interface RecoveryCaptureStatusResponse {
  capture_id: string;
  state: string;
  manifest_bound: boolean;
  byte_size?: number;
  checksum?: string;
  reason?: string;
  expires_at?: string;
  /** Capture-bound prerequisite pin facts (C1b), present only for a qualifying thin capture. */
  prerequisite_closure?: RecoveryPrerequisiteClosureStatus;
}

/** Mirrors Go apitypes.RecoveryPrerequisiteClosureStatus. */
export interface RecoveryPrerequisiteClosureStatus {
  state: string;
  reason?: string;
  prerequisite_shas?: string[];
  checksum?: string;
}

/** The closed wire vocabulary of RecoveryPrerequisiteClosureStatus (api/internal/recovery prerequisiteStatus). */
const PREREQUISITE_CLOSURE_STATES = ["unsupported", "pending", "pinned", "refused", "lost"] as const;
const PREREQUISITE_CLOSURE_REASONS = [
  "closure_unsupported", "prerequisite_not_on_default", "prerequisite_ancestry_unknown",
  "prerequisite_prepare_budget_exhausted", "pin_absence_unconfirmed", "pin_refused", "pin_unknown",
  "pin_foreign", "archive_unavailable", "pin_lost",
] as const;

/** Strict decode of the optional closure object: unknown states, reasons, fields or shapes are rejected. */
export function isRecoveryPrerequisiteClosureStatus(value: unknown): value is RecoveryPrerequisiteClosureStatus {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return false;
  const v = value as Record<string, unknown>;
  if (Object.keys(v).some(k => !["state", "reason", "prerequisite_shas", "checksum"].includes(k))) return false;
  return typeof v.state === "string" && (PREREQUISITE_CLOSURE_STATES as readonly string[]).includes(v.state) &&
    (v.reason === undefined || v.reason === "" || (typeof v.reason === "string" && (PREREQUISITE_CLOSURE_REASONS as readonly string[]).includes(v.reason))) &&
    (v.prerequisite_shas === undefined || (Array.isArray(v.prerequisite_shas) && v.prerequisite_shas.length <= 64 &&
      v.prerequisite_shas.every(sha => typeof sha === "string" && /^[0-9a-f]{40}$/.test(sha)))) &&
    (v.checksum === undefined || (typeof v.checksum === "string" && /^[0-9a-f]{64}$/.test(v.checksum)));
}

/** Atomic capture reconciliation never reserves or releases custody. */
export interface RecoveryReconcileRequest {
  generation: number;
  source_sha: string;
  coverage_digest: string;
  checksum: string;
  byte_size: number;
}

export interface RecoveryReconcileResponse {
  run_id: string;
  generation: number;
  capture_id: string;
  outcome: "accepted" | "replaceable" | "retained";
  final_receipt?: RecoveryFinalDisposition;
  release_evidence?: string;
  reason?: string;
}

/** Claim that a completed run's guarded archive is redundant with its published branch (issue
 *  #2625). Mirrors api/internal/apitypes/recovery_archive_redundancy.go; sent only when the server
 *  advertises recovery_archive_redundancy_v1. Objects are standard padded base64 of raw commit bodies. */
export interface RecoveryArchiveRedundancyRequest {
  generation: number;
  coverage_digest: string;
  roots: string[];
  current_sha: string;
  tree: string;
  aggregate_objects: string[];
  current_object: string;
  wip?: { witness_object: string };
}

/** The api's answer. reason is a bounded server token, or a local token when the reply was malformed. */
export interface RecoveryArchiveRedundancyResponse {
  capture_id: string;
  outcome: "expired" | "retained";
  reason?: string;
}

/** RecoveryReleaseResponse is the custody release ACK; holds_released counts settled holds. */
export interface RecoveryReleaseResponse {
  run_id: string;
  released: boolean;
  holds_released: number;
  /** retained is true when the server LEFT a hold open pending owner attention rather than
   *  releasing it (PRD #1349 M1) — the v1/ambiguous case where the worker could not prove
   *  its generation's work is durable; reason is a bounded server reason when retained. */
  retained?: boolean;
  reason?: string;
  /** PRD #1392 M2 (D7): the generation the release actually settled, echoed back by a full
   *  #1392 api and present ONLY when a row was released. The pre-#1392-park worker's older-api
   *  fallback requires this to EQUAL the claim generation it named (alongside released===true
   *  and holds_released===1) as PROOF of an exact-generation release before it dares park;
   *  absent (an api that does not echo it) ⇒ proof missing ⇒ never park, take today's failed
   *  path. */
  generation?: number;
}

/** RecoveryReleaseRequest is the worker's request to settle custody for the EXACT generation
 *  it names (PRD #1349 M1, D1/D2). A v2 worker sends generation so the server releases only
 *  the hold it took at that claim generation; a v1 worker omits it (settle by run+worker).
 *  The call sites that populate it are M2's — M1 only freezes the shape. */
export interface RecoveryFinalDisposition {
  kind: "archive" | "settled" | "held_publication";
  capture_id?: string;
  /** Issue #2545: the held publication's id (kind "held_publication" only). */
  publication_id?: string;
  source_sha?: string;
  coverage_digest: string;
}

/** Issue #2545 step A: the api's answer to POST /api/worker/runs/{id}/held-publication. Mirrors
 *  api/internal/apitypes/held_publication.go. ONLY `state === "created"` means the work is on the
 *  forge at `tip`; every other state sends the worker to the archive path. */
export interface HeldPublicationResponse {
  publication_id: string;
  ref: string;
  tip: string;
  state: string;
  reason?: string;
}

/** Issue #2545 step B: the bounded reasons a held_publication FINAL may be retained with. Pinned to
 *  fixtures/api-contract/recovery_held_final.reasons.json by client-held-publication.test.ts. */
export const HELD_FINAL_RETAINED_REASONS = [
  "held_publication_unsupported",
  "held_publication_unavailable",
  "held_publication_ref_missing",
  "held_publication_ref_mismatch",
  "held_publication_not_eligible",
] as const;
export type HeldFinalRetainedReason = (typeof HELD_FINAL_RETAINED_REASONS)[number];

/** The retained reasons after which the worker clears its journaled held FINAL and falls back to the
 *  archive. `held_publication_unavailable` (the forge could not be listed) is the one transient
 *  reason: a held FINAL is never cleared for lack of fresh proof.
 *  DEVIATION NOTE: the api fixture marks `held_publication_unsupported` non-definitive on the SERVER
 *  side (its capability or switch may return); the worker still archives on it, because an archive
 *  FINAL is always an available, safe disposition and waiting forever on a withdrawn feature would
 *  strand the hold. */
export const HELD_FINAL_FALLBACK_REASONS: ReadonlySet<string> = new Set([
  "held_publication_unsupported",
  "held_publication_ref_missing",
  "held_publication_ref_mismatch",
  "held_publication_not_eligible",
]);

export interface RecoveryReleaseRequest {
  final_disposition?: RecoveryFinalDisposition;
  generation?: number;
  /** PRD #1392 M1/M2 (fact 9): the worker's own evidence class for THIS release, allowlisted
   *  server-side to {publication, forge_no_output} (anything else → 400). A completion release
   *  stamps "publication"; a proven fresh-forge no-output release stamps "forge_no_output". An
   *  omitted field is allowed (the api stores NULL) for a release whose class is ambiguous, and
   *  the pre-clone forge-park older-api FALLBACK release deliberately sends none (its proof is
   *  the exact-generation echo, and an older api need not accept the field). */
  release_evidence?: string;
}

/** RecoveryHold is one open custody hold this worker holds on a run, in the worker-facing
 *  post-clone inventory (PRD #1349 M1, D3). hold_id + generation are the exact hold identity;
 *  has_available_capture is true when a ready archive already covers this hold's source, and
 *  capture_state is the latest capture's lifecycle state ('' when the hold has no capture). */
export interface RecoveryHold {
  /** Wire projections; receipt authority still requires request/registration validation. */
  completed_publication_receipt?: CompletedPublicationReceipt;
  completed_publication_reason?: CompletedPublicationReason;
  inventory_guarded?: boolean;
  hold_id: string;
  generation: number;
  has_available_capture: boolean;
  capture_state?: string;
}

/** Verified persisted custody facts only; never a release ACK or cleanup authority. */
export interface RecoveryExactHold {
  run_id: string;
  hold_id: string;
  generation: number;
  repo_id: string;
  original_worker_id: string;
  original_worker_identity: string;
  live_worker_id?: string;
  live_run_id?: string;
  inventory_guarded: boolean;
  state: "open" | "released" | "discarded";
  run_status: string;
  current_claim_generation: number;
  claim_released: boolean;
  release_evidence?: string;
  final_receipt?: { kind: string; capture_id?: string; publication_id?: string; source_sha?: string; coverage_digest: string };
  completed_publication_receipt?: CompletedPublicationReceipt;
  run_worker_id?: string;
  recovery_wait_cause?: string;
}

/** RecoveryHoldsResponse is the worker's post-clone hold inventory for one run (PRD #1349
 *  M1, D3). holds is ALWAYS an array, never null — the server initializes it to []. */
export interface RecoveryHoldsResponse {
  run_id: string;
  holds: RecoveryHold[];
  /** Run-wide open-hold count across every worker and generation (issue #3431). Present only when the api
   *  read it for a worker that advertised recovery_run_open_holds_v1; ABSENT is unknown, never zero. */
  run_open_holds?: { run_id: string; count: number };
}

/** RecoverySettleRequest is the worker's request that the api settle ONE older-generation
 *  custody hold on a completed run by ANCESTRY (issue #1582, mirrors
 *  api/internal/apitypes/recovery.go). Candidate SHAs only (40-char lowercase hex): pushed_sha
 *  is the SUCCESSOR generation's pushed head, source_sha the PREDECESSOR generation's journaled
 *  source, adopted_sha the tip the successor adopted. There is deliberately no field for a
 *  worker ancestry verdict: the api decodes strictly and proves ancestry via the forge itself. */
export interface RecoverySettleRequest {
  predecessor_generation: number;
  successor_generation: number;
  pushed_sha: string;
  source_sha: string;
  adopted_sha: string;
}

/** RecoveryLiveSettleRequest asks the api to settle ONE older-generation custody hold while the
 *  resumed run is still LIVE (issue #1751 M2, mirrors api/internal/apitypes/recovery.go):
 *  POST /runs/{id}/recovery-holds/{holdID}/settle-live. published_sha is the successor
 *  generation's PUBLISHED tip (a confirmed checkpoint publish, or the finalize branch push);
 *  target names what the api proves it against: `checkpoint` (refs/uzi-checkpoints/<checkpoint-key>) or
 *  `branch` (runs.branch). Candidate SHAs only (40-char lowercase hex); no worker verdict field.
 *  The answer is the same {@link RecoverySettleResponse}. */
export interface RecoveryLiveSettleRequest {
  predecessor_generation: number;
  successor_generation: number;
  published_sha: string;
  source_sha: string;
  adopted_sha: string;
  target: "checkpoint" | "branch";
}

/** RecoverySettleResponse is the api's answer to a {@link RecoverySettleRequest} (issue #1582).
 *  outcome is "released" or "retained"; reason is the bounded retained reason
 *  (ancestry_unknown | state_changed | not_ancestor | not_eligible | candidate_mismatch |
 *  branch_missing); final_head_sha is the branch head proved against, set only on a release. */
export interface RecoverySettleResponse {
  run_id: string;
  hold_id: string;
  outcome: string;
  reason?: string;
  final_head_sha?: string;
}

// ── PRD #1798 D9: plain-English PR description artifact ─────────────────────────────────────
// Mirrors api/internal/apitypes/pr_description.go (snake_case JSON). In every RESPONSE the api
// sends non-nil slices; a stage REQUEST carries RAW, untrusted fields the api sanitizes, and only
// the sanitized fields a response returns may be published (D7). The two are distinct types:
// {@link RawPrDescriptionFields} (what a stage sends, a plain interface) and
// SanitizedPrDescriptionFields (what a version carries: a class in client.ts, nominal through an
// ECMAScript #private field, whose instances only WorkerClient's response decoders create). Its
// comment there lists what the compiler does and does not catch.

/** Go: apitypes.PrDescriptionScopeNote. One difference from the ask. */
export interface PrDescriptionScopeNote {
  kind: "added" | "changed" | "dropped" | "deferred";
  text: string;
}

/** Go: apitypes.PrDescriptionVerification. One check the lead REPORTED (D5); `verified_at_sha`
 *  is 7-64 hex characters (the local HEAD it was reported at). */
export interface PrDescriptionVerification {
  command: string;
  result: "pass" | "fail";
  verified_at_sha: string;
}

/** Go: apitypes.PrDescriptionDiagram. Optional bounded flow or sequence graph. */
export interface PrDescriptionDiagram {
  kind: "flow" | "sequence";
  title?: string;
  nodes: PrDescriptionDiagramNode[];
  edges: PrDescriptionDiagramEdge[];
}

export interface PrDescriptionDiagramNode {
  key: string;
  label: string;
}

export interface PrDescriptionDiagramEdge {
  from: string;
  to: string;
  label?: string;
}

/** Go: apitypes.PrDescriptionFields. The model- or lead-authored part of a PR description, as a
 *  bare shape. Use {@link RawPrDescriptionFields} or {@link SanitizedPrDescriptionFields}. */
interface PrDescriptionFields {
  summary: string;
  changes: string[];
  scope_notes: PrDescriptionScopeNote[];
  review_pointers: string[];
  verification: PrDescriptionVerification[];
  diagram?: PrDescriptionDiagram;
}

/** RAW fields: model- or lead-authored text the api has NOT sanitized yet. Only a stage request
 *  carries them; they are never rendered (D7). A sanitized value is not assignable here (its
 *  arrays are readonly): a refresh re-stages it through SanitizedPrDescriptionFields.toRaw(). */
export type RawPrDescriptionFields = PrDescriptionFields;

/** Go: apitypes.PrDescriptionSizeBucket. One size-line bucket's line counts (D3). */
export interface PrDescriptionSizeBucket {
  added: number;
  deleted: number;
}

/** Go: apitypes.PrDescriptionSize. The deterministic size line (D3) as data. `unavailable`
 *  marks "**Size:** unavailable", in which case every bucket must be zero (the api refuses a
 *  stage with a non-zero bucket beside it). */
export interface PrDescriptionSize {
  unavailable: boolean;
  files: number;
  code: PrDescriptionSizeBucket;
  tests: PrDescriptionSizeBucket;
  docs: PrDescriptionSizeBucket;
  config: PrDescriptionSizeBucket;
  generated: PrDescriptionSizeBucket;
  vendored: PrDescriptionSizeBucket;
}

/** Go: the stage `source` enum (workersvc.PrDescSource*). */
export type PrDescriptionSource = "generated" | "lead_only" | "deterministic_only";

/** Go: the version `state` enum. There is no worker-sent "abandoned": the api abandons a
 *  version when its ack is a non-published outcome (unless the forge shows the version's own
 *  region, see {@link PR_DESC_ACK_OUTCOMES}), or when a newer claim generation stages. */
export type PrDescriptionVersionState = "pending" | "published" | "abandoned";

/** Go: apitypes.PrDescriptionVersionDTO. One staged version. `mr_iid` is null until the version
 *  names its PR; `rendered_region_sha256` is null until bound; `published_at` is null unless
 *  published. Timestamps are RFC 3339 strings. */
export interface PrDescriptionVersionDTO {
  id: string;
  run_id: string;
  claim_generation: number;
  mr_iid: number | null;
  fields: SanitizedPrDescriptionFields;
  size: PrDescriptionSize | null;
  base_sha: string;
  head_sha: string;
  target_branch: string;
  source: PrDescriptionSource;
  rendered_region_sha256: string | null;
  region_has_diagram: boolean | null;
  state: PrDescriptionVersionState;
  created_at: string;
  published_at: string | null;
}

/** The exact forge-write outcomes an ack may carry (Go: the ack `outcome` enum). Anything but
 *  `published` abandons the acked version, with one exception: when the ack's
 *  `observed_region_sha256` equals the acked version's OWN rendered region hash (the write landed
 *  although the worker reports otherwise), the api publishes that version instead and names it
 *  in the response's `recovered_version_id` (workersvc.AckPrDescription). The version is still
 *  ABANDONED, with that id null, when the currently published version already rendered the same
 *  region, when a newer publication supersedes it, or when lost-ack recovery published ANOTHER
 *  pending version on this ack (then `recovered_version_id` names that other version). */
export const PR_DESC_ACK_OUTCOMES = [
  "published",
  "skipped_human_edit",
  "skipped_no_region",
  "skipped_malformed",
  "skipped_snapshot_moved",
  "write_failed",
] as const;
export type PrDescriptionAckOutcome = (typeof PR_DESC_ACK_OUTCOMES)[number];

/** Go: apitypes.PrDescriptionState. The per-PR record: the CAS counter, the version whose region
 *  is on the forge (null before the first acknowledged publish) and the last write outcome (null
 *  before the first ack). The bind / lookup / ack response body and the claim's pr_description.
 *
 *  Forward skew: `last_outcome` is a plain string, not {@link PrDescriptionAckOutcome}. It is a
 *  history field nothing publishes from, so a newer api that adds an outcome must not make an
 *  older worker refuse the whole state; the decoder keeps any string (compare it against
 *  {@link PR_DESC_ACK_OUTCOMES} when it matters). The fields that DO drive publishing (the
 *  version's fields, source and state, and the lookup `match`) stay strictly checked. */
export interface PrDescriptionState {
  mr_iid: number;
  lock_version: number;
  last_outcome: string | null;
  published_version: PrDescriptionVersionDTO | null;
}

/** Go: apitypes.PrDescriptionStageRequest (POST /runs/{id}/pr-description/stage). `fields` are
 *  RAW (the api sanitizes them; a deterministic_only stage's fields are discarded). `mr_iid` is
 *  set only for a refresh (the PR already exists) and must be the run's own PR. */
export interface PrDescriptionStageRequest {
  claim_generation: number;
  source: PrDescriptionSource;
  fields: RawPrDescriptionFields;
  size: PrDescriptionSize | null;
  base_sha: string;
  head_sha: string;
  target_branch: string;
  mr_iid?: number;
}

/** Go: apitypes.PrDescriptionStageResponse. The stored pending version; its `fields` are the
 *  sanitized fields the renderer publishes. */
export interface PrDescriptionStageResponse {
  version: PrDescriptionVersionDTO;
}

/** Go: apitypes.PrDescriptionBindRequest (POST /runs/{id}/pr-description/bind). Binds the run's
 *  pending version to its PR with the sha256 (64 lowercase hex) of the exact region text the
 *  renderer will write. Idempotent for the same (version, mr_iid, rendered_region_sha256) while
 *  the version is pending: a different hash, or a version no longer pending, is version_conflict. */
export interface PrDescriptionBindRequest {
  claim_generation: number;
  version_id: string;
  mr_iid: number;
  rendered_region_sha256: string;
  region_has_diagram?: boolean;
}

/** Go: apitypes.PrDescriptionBindResponse. The bound version plus the PR's current state. */
export interface PrDescriptionBindResponse {
  version: PrDescriptionVersionDTO;
  pr: PrDescriptionState;
}

/** Go: apitypes.PrDescriptionLookupRequest (POST /runs/{id}/pr-description/lookup): classify a
 *  region hash read from the forge against the PR's versions. */
export interface PrDescriptionLookupRequest {
  claim_generation: number;
  mr_iid: number;
  region_sha256: string;
}

/** Go: apitypes.PrDescriptionLookupResponse. `match` is published (a published version rendered
 *  that region), pending (a pending version did: a lost ack) or none (an unknown protected
 *  region). `pr` is null when the PR has no record yet. */
export interface PrDescriptionLookupResponse {
  match: "published" | "pending" | "none";
  matched_version_id: string | null;
  pr: PrDescriptionState | null;
}

/** Go: apitypes.PrDescriptionAckRequest (POST /runs/{id}/pr-description/ack): the forge write's
 *  outcome for a bound version, compare-and-swapped on `expected_lock_version`.
 *  `observed_region_sha256`, when set, is the region hash read on the forge before writing; a
 *  pending version with that hash is acknowledged as published first (lost-ack recovery). */
export interface PrDescriptionAckRequest {
  claim_generation: number;
  version_id: string;
  outcome: PrDescriptionAckOutcome;
  expected_lock_version: number;
  observed_region_sha256?: string;
}

/** Go: apitypes.PrDescriptionAckResponse. The PR's state after the ack; `recovered_version_id`
 *  names the version lost-ack recovery published (null when none). A REPLAYED ack (a retry whose
 *  first response was lost) always answers null here, even when the original ack recovered a
 *  version: null on a replay does not mean nothing was recovered. */
export interface PrDescriptionAckResponse {
  pr: PrDescriptionState;
  recovered_version_id: string | null;
}

/** #1974: diagnostics only; a disposition never authorizes local cleanup. */
export interface TerminalRejection {
  run_id: string;
  claim_generation: number;
  reason: "mac_failure";
}
export interface TerminalRejectionsRequest { rejections: TerminalRejection[] }
export interface TerminalRejectionsResponse {
  dispositions: (TerminalRejection & { disposition: "recorded" | "skipped" })[];
}
export interface TerminalRejectionCustodyResponse {
  run_id: string;
  worker_id: string;
  generation: number;
  exact_holds: { id: string; state: "open" | "released" | "discarded" }[];
  sibling_holds: { id: string; generation: number }[];
  exact_count: number;
  sibling_count: number;
  exact_complete: boolean;
  sibling_complete: boolean;
  complete: boolean;
  outcome: "retained" | "settled" | "unknown";
}
