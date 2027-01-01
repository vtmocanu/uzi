// Package capability is the server-owned vocabulary of worker capabilities and
// the template→capabilities map (PRD #84 M1). A capability is a coarse,
// scheduler-relevant fact about what a worker CAN run — today the v1 vocabulary
// is exactly {docker, jvm}. It is deliberately a code constant, not a DB table or
// free-form worker text: the set is small, reviewed like any code, and the
// server must be the sole authority on which names are legal so a hostile or
// garbled worker report cannot smuggle a novel "capability" past the matcher a
// later milestone will build on top of workers.capabilities.
//
// Two sources feed a worker's stored set, unioned then Filter-ed at register:
//   - TEMPLATE-DERIVED: implied by the worker's image template (jvm → {jvm}).
//   - SELF-REPORTED: what the worker announces it can reach (today only
//     {docker}, meaning a rootless-DinD daemon is reachable). docker is a valid
//     vocabulary member even though no template implies it.
package capability

import "fmt"

const (
	// Docker means a container daemon (rootless DinD sidecar) is reachable. It is
	// worker-SELF-REPORTED, never template-derived.
	Docker = "docker"
	// JVM means a Java runtime is present. It is TEMPLATE-derived (the jvm
	// template) and not something a worker self-reports.
	JVM = "jvm"
)

// ProviderPolicyHoldV1 identifies workers implementing the complete compact hold protocol.
// The api advertises it (handler protocolFeatures) and a worker negotiates it by registering it.
const ProviderPolicyHoldV1 = "provider_policy_hold_v1"

// PendingOutcomeScopedClaimV1 negotiates bounded pending-source accounting for claims.
// It is independent of readiness for the provider policy hold protocol.
const PendingOutcomeScopedClaimV1 = "pending_outcome_scoped_claim_v1"

// TaskCheckpointCoordinatesV1 negotiates immutable server-authorized checkpoint coordinates.
const TaskCheckpointCoordinatesV1 = "task_checkpoint_coordinates_v1"

// CompletionInterlockV1 is the PROTOCOL capability a worker self-reports (PRD #1226
// M1, D2) to declare it implements the structural completion protocol. It is
// DELIBERATELY NOT a member of the scheduler `vocabulary` above: it lives in a
// SEPARATE protocol vocabulary (below) that is never mirrored to the web capability
// picker (web/src/lib/capabilityVocabulary.ts) and never surfaces in the user-facing
// repo-capability UI, because it is a worker/server protocol fact, not a repo-run
// requirement a user chooses. The ClaimRun hard clause (D2) reads it directly from
// workers.protocol_capabilities, OUTSIDE required_capabilities, ClearRunRequiredCapabilities
// and the capability_aware kill-switch, so an incapable worker can never claim an
// interlocked run through any of those bypass paths.
const CompletionInterlockV1 = "completion_interlock_v1"

// MilestoneReconciliationClaimV1 identifies workers that stamp the captured claim
// generation on checkpoint, input and memory requests and restore the approved
// checkpoint lineage even when reconciliation starts a fresh transcript. It fences
// reconciled-run placement independently of CredentialSwitchV1 and of the API
// feature milestone_reconciliation_v1, which enables gate witness publication.
const MilestoneReconciliationClaimV1 = "milestone_reconciliation_claim_v1"

// RecoveryArchiveV1 is the PROTOCOL capability a worker self-reports (PRD #1296 M1, D9)
// to declare it implements the durable-recovery archive path (pin H, reserve/bind/upload
// a capture, retry custody). Like CompletionInterlockV1 it is a worker/server protocol
// fact, NOT a scheduler capability or a user-chosen repo requirement — so it lives in the
// protocol vocabulary below, never in `vocabulary` and never in the web capability picker.
// The ClaimRun custody CTE (D2) opens a hold only for a worker advertising it, and the Go
// caller derives @recovery_capable from whether workers.protocol_capabilities contains it,
// so an old worker on a supporting API is explicitly unsupported (D9) rather than falsely
// promised recovery.
const RecoveryArchiveV1 = "recovery_archive_v1"

// RecoveryArchiveV2 is the PROTOCOL capability a worker self-reports (PRD #1349 M1) to
// declare it implements the GENERATION-EXACT durable-recovery path — it names the exact
// claim generation on reserve/release and consults the post-clone hold inventory before
// re-attempting capture. It is a strict superset of RecoveryArchiveV1's guarantees; a v2
// worker advertises BOTH during rollout (agent/src/worker.ts), so the RecoveryCapable gate
// (workersvc) stays keyed on V1 until a later milestone flips it. Like V1 it is a
// worker/server protocol fact, NOT a scheduler capability or a user-chosen repo requirement,
// so it lives in the protocol vocabulary below, never in `vocabulary` and never in the web
// capability picker.
const RecoveryArchiveV2 = "recovery_archive_v2"

// RecoveryInventoryV1 retains generation custody until a final inventory disposition.
const RecoveryInventoryV1 = "recovery_inventory_v1"

// RecoveryCompletedPublicationV1 negotiates API proof of the completing generation’s final head.
const RecoveryCompletedPublicationV1 = "recovery_completed_publication_v1"

// ForgeCloneSuccessV1 accepts best-effort direct clone/fetch success telemetry.
const ForgeCloneSuccessV1 = "forge_clone_success_v1"

// RecoveryHeldPublicationV1 negotiates the publication of a failed run's held work to a
// refs/uzi-held ref before custody is released (issue #2545). It is a worker/server protocol
// fact, not a scheduler capability, so it lives in the protocol vocabulary only. The server
// advertises the matching protocol feature while UZI_HELD_PUBLICATION is on, and step A and
// step B require the worker to report this token.
const RecoveryHeldPublicationV1 = "recovery_held_publication_v1"

// RecoveryHeldPublicationV2 negotiates exact custody observation and terminal held
// publication for failed, cancelled and completed runs, including earlier generations.
const RecoveryHeldPublicationV2 = "recovery_held_publication_v2"

// CodexHarnessV1 is the PROTOCOL capability a worker self-reports (PRD #1332 M5A, D3) after a
// successful startup probe of the pinned, out-of-PATH Codex runtime receipt — it declares the
// worker can execute a Codex-harness run. Like CompletionInterlockV1 / RecoveryArchiveV1 it is a
// worker/server protocol fact, NOT a scheduler capability or a user-chosen repo requirement, so it
// lives in the protocol vocabulary below, NEVER in `vocabulary`, `required_capabilities` or the web
// capability picker. It is the fail-closed old-worker discriminator: ClaimRun's dedicated Codex
// clause (D3, mirroring the completion-interlock clause) admits a CODEX-INDICATING run only for a
// worker whose workers.protocol_capabilities contains it, OUTSIDE fn_worker_can_claim,
// required_capabilities, ClearRunRequiredCapabilities and the capability_aware kill-switch — so a
// stripped/old/failed-probe worker that omits it can never be sent a Codex credential block and
// silently run Claude. FilterProtocol drops it on registration if removed from protocolVocabulary,
// which is a calibrated failure case: the capable-worker claim test then fails.
const CodexHarnessV1 = "codex_harness_v1"

// CodexRuntimeV2 identifies a worker with the 0.159.3-or-newer runtime/catalog
// baseline, GPT-6.1 Sol rendering and claimed effort consumption. It is a protocol
// capability, not a user-selectable requirement; every Codex claim requires it.
const CodexRuntimeV2 = "codex_runtime_v2"

// CodexRuntimeV3 identifies workers targeting the adopted 0.171.0 runtime.
const CodexRuntimeV3 = "codex_runtime_v3"

// CodexRuntimeV4 identifies workers targeting the adopted 0.177.3 runtime.
const CodexRuntimeV4 = "codex_runtime_v4"

// CodexCustomModelV1 is the PROTOCOL capability a worker self-reports (PRD #1551 M4, D6) after its
// Codex renderer can pass a validated CUSTOM (non-curated) worker-root model to the fixed OpenAI
// provider WITHOUT substituting the curated Astra fallback. It is a strict addition on top of
// CodexHarnessV1: a worker advertising it also advertises codex_harness_v1 (agent commit 9ed8d6b6).
// Like CodexHarnessV1 it is a worker/server protocol fact, NOT a scheduler capability or a
// user-chosen repo requirement, so it lives in the protocol vocabulary below, NEVER in
// `vocabulary`, `required_capabilities` or the web capability picker. It is the fail-closed
// old-worker discriminator for custom Codex roots: ClaimRun's dedicated custom-Codex clause (D6,
// a sibling of the codex-harness clause) admits a run whose EFFECTIVE worker-root model is custom
// ONLY for a worker whose workers.protocol_capabilities contains it — OUTSIDE fn_worker_can_claim,
// required_capabilities, ClearRunRequiredCapabilities and the capability_aware kill-switch — so an
// old codex_harness_v1-only worker can never be sent a custom root and silently run Astra. A
// task-review/judge/chat run reads no Codex lane and is exempt. FilterProtocol drops it on
// registration if removed from protocolVocabulary, which is a calibrated failure case: the
// capable-worker custom-model claim test then fails.
const CodexCustomModelV1 = "codex_custom_model_v1"

// ClaudePhaseModelsV1 is the PROTOCOL capability a worker self-reports (PRD #3252) after its Claude
// executor can plan on a separate planning model and effort and switch to the run's pair at plan
// approval (claim plan_phase). Like CodexCustomModelV1 it is a worker/server protocol fact, never a
// scheduler capability or a user-chosen repo requirement. A Claude lead-lane run whose owner has a
// planning value set is claimable only by a worker advertising it (every claim mirror in
// runtime.sql, fn_placement_admitting_workers and the health filters), so an older worker never
// receives a plan_phase it would ignore and implement on the planning pair.
const ClaudePhaseModelsV1 = "claude_phase_models_v1"

// CodexPhaseModelsV1 reports support for separate Codex planning settings.
const CodexPhaseModelsV1 = "codex_phase_models_v1"

// CodexCompletionInterlockV1 identifies workers implementing Codex completion attempts.
const CodexCompletionInterlockV1 = "codex_completion_interlock_v1"

// CredentialSwitchV1 is the PROTOCOL capability a worker self-reports (PRD #1247 M5, D3/D4)
// to declare it implements the HELD-STATE credential-switch protocol — the two-phase local
// release (quiesce -> verified capture -> teardown -> {status:"credential_switch"} report) and
// the generation fence that goes with it. Like CompletionInterlockV1 / RecoveryArchiveV1 it is a
// worker/server protocol fact, NOT a scheduler capability or a user-chosen repo requirement, so
// it lives in the protocol vocabulary below, NEVER in `vocabulary` or the web capability picker.
// The `uzi run set-token` verb reads it directly off workers.protocol_capabilities (D4-step-9):
// a switch on a run held by a worker that advertises it writes the switch stamp (200); a worker
// that lacks it makes the verb refuse 409 rather than write a stamp no old worker would honour.
// The advertisement itself (the worker adding it to its register/heartbeat caps) is M5b — this
// vocabulary entry is what makes FilterProtocol ADMIT it, so a worker that sends it is recorded.
const CredentialSwitchV1 = "credential_switch_v1" //nolint:gosec // G101: a capability VOCABULARY name, not a credential — the string is a protocol token stored in workers.protocol_capabilities, never a secret.

// CredentialSwitchInPlaceV1 is the PROTOCOL capability a worker self-reports when it can apply a
// Claude token switch to a live run WITHOUT releasing its claim (issue #4201): it polls the switch
// signal, POSTs /api/worker/runs/{id}/credential-switch/apply, swaps the token inside the running
// session and acknowledges. It is separate from CredentialSwitchV1 (the release-and-reclaim
// protocol, which such a worker also speaks and falls back to), so the api drains /inputs for a
// pending switch only for a worker that registered this one; a v1-only worker keeps the
// signal-and-no-drain contract.
const CredentialSwitchInPlaceV1 = "credential_switch_in_place_v1" //nolint:gosec // G101: a capability VOCABULARY name, not a credential — a protocol token stored in workers.protocol_capabilities, never a secret.

// CodexSwitchStoppedV1 negotiates claim-scoped stopped settlement on switch withdrawal.
const CodexSwitchStoppedV1 = "codex_switch_stopped_v1"

// CodexCredentialSwitchV1 negotiates pending-only Codex switch requests.
const CodexCredentialSwitchV1 = "codex_credential_switch_v1" //nolint:gosec // G101: public protocol vocabulary, not a credential.

// WallParkV1 is the PROTOCOL capability a worker self-reports (PRD #1497 M1, D13) to declare it
// implements the wall-clock PARK protocol — it drops its turn on a system 'wall' pause input,
// captures the tree, and reports the wall_park transition rather than failing at the deadline. Like
// CompletionInterlockV1 / CodexHarnessV1 it is a worker/server protocol fact, NOT a scheduler
// capability or a user-chosen repo requirement, so it lives in the protocol vocabulary below, NEVER
// in `vocabulary`, `required_capabilities` or the web capability picker. It is compatibility
// NEGOTIATION, not a rollout toggle: the timeout sweep files a wall request only for a worker that
// advertises it (RequestWallParks joins on it); an incapable worker's out-of-time run is parked
// server-side at once (ParkRunsAtWall), never failed, so a mixed fleet is handled by construction.
const WallParkV1 = "wall_park_v1"

// ParkRunV1 negotiates worker-requested ordinary pause and guarded question writes.
const ParkRunV1 = "park_run_v1"

// InputReceiptsV1 advertises explicit ACK and applied receipts for steering inputs.
const InputReceiptsV1 = "input_receipts_v1"

// InputInclusionV1 advertises that the worker reports when a follow-up was actually included
// in an executor prompt (POST /runs/{id}/inputs/included), so the server may trust included_at.
const InputInclusionV1 = "input_inclusion_v1"

// GateRevisionV1 is the PROTOCOL capability a worker self-reports (PRD #1795 M3) to declare it
// matches plan-gate verdicts by the server-allocated gate revision: it mints a presentation id
// per gate, reads the revision off the awaiting_approval ACK, and takes a bound verdict only on
// an exact revision match. The api advertises its own support separately, as the
// "gate_revision_v1" register-response feature, so a worker never sends the new report fields
// to an api whose strict decoder would reject them.
const GateRevisionV1 = "gate_revision_v1"

// RetainedGateHandoffV1 is the PROTOCOL capability a worker self-reports (issue #4158) to
// declare it implements the retained same-gate handoff. The api computes and sends the claim
// field resume_gate_retainable, and accepts the require_no_switch_pending and
// require_claimed_source state-request fields, only for a worker advertising it.
const RetainedGateHandoffV1 = "retained_gate_handoff_v1"

// PlanRevisionRetryV1 supports source-fenced recovered plan publication.
const PlanRevisionRetryV1 = "plan_revision_retry_v1"

// AdviceClaimFenceV1 is the PROTOCOL capability a worker self-reports (issue #1423) to declare it
// stamps claim_generation and advice_run_id on its advice POSTs (/review and /task-review). The api
// refuses an advice POST from a worker advertising it that omits either field, fail-closed. It is
// keyed separately from CredentialSwitchV1 because that capability shipped before advice posts were
// stamped: keying the refusal on it would 409 every current worker's advice POST mid-upgrade. Like
// the other protocol capabilities it is a worker/server protocol fact, so it lives in the protocol
// vocabulary below, NEVER in `vocabulary`, `required_capabilities` or the web capability picker.
const AdviceClaimFenceV1 = "advice_claim_fence_v1"

// JobRunnerV1 is the PROTOCOL capability a worker self-reports (PRD #1908 D-A) to declare it
// implements the repo-less `job` run lane: it dispatches a `job` claim to the job runner instead
// of the issue executor. ClaimRun gates every `kind='job'` run on it (plus a non-docker worker),
// OUTSIDE required_capabilities and the capability_aware kill-switch, so an old-image worker can
// never be handed a job it would run as an issue. It is a worker/server protocol fact, so it lives
// in the protocol vocabulary below, NEVER in `vocabulary`, `required_capabilities` or the web
// capability picker.
const JobRunnerV1 = "job_runner_v1"

// EvalTrialV1 identifies workers supporting the forge-silent eval trial protocol.
const EvalTrialV1 = "eval_trial_v1"

// EvalTrialReclaimV1 identifies workers that accept an eval trial claim at a generation above 1: a trial
// whose claim was released undelivered by the claim finisher (issue #4900) is claimed again at the next
// generation. ClaimRun requires it for every organization-funded (operator_key) trial and for any
// generation-2 reclaim, so a worker that refuses claim_generation != 1 is never handed one.
const EvalTrialReclaimV1 = "eval_trial_reclaim_v1"

// EvalWallExtendV1 identifies workers that can take a raised eval trial wall limit mid-flight (issue
// #5142): the claim marks the trial wall_extendable, and the flight reads GET /api/worker/runs/{id}/eval-wall
// and arms the new deadline, then acknowledges it with POST on the same path. A claim finish re-keys a
// trial's pending extension deliveries to a claimer that advertises it (it must acknowledge) and fails them
// in place for one that does not (it never can). Like the other protocol capabilities it is a worker/server
// protocol fact, so it lives in the protocol vocabulary below, NEVER in `vocabulary`,
// `required_capabilities` or the web capability picker. The api advertises the matching server feature
// (workersvc.EvalWallFeature, the same token) unconditionally; a worker uses the routes ONLY after seeing it.
const EvalWallExtendV1 = "eval_wall_extend_v1"

// EvalGradeV1 identifies workers supporting the isolated eval grade protocol.
const EvalGradeV1 = "eval_grade_v1"

// EvalGradePairwiseV1 identifies workers that handle the tool-free pairwise protocol.
const EvalGradePairwiseV1 = "eval_grade_pairwise_v1"

// EvalGradeProviderV1 distinguishes provider-aware graders from native-only graders.
const EvalGradeProviderV1 = "eval_grade_provider_v1"

// JobFilesV1 is the PROTOCOL capability a worker self-reports (PRD #1909 M1) to declare it
// understands the job file protocol: input files on the claim, output uploads and the
// output_files field of submit_job_result. It is the ROLLOUT GATE for new-protocol jobs:
// CreateJobRun stamps runs.job_protocol = JobProtocolFiles, and ClaimRun's job clause (and each
// mirrored placement query) lets a stamped job be claimed only by a worker that advertises this
// capability in addition to JobRunnerV1, while a job created before the stamp existed
// (job_protocol NULL) stays claimable by any JobRunnerV1 worker. The gate is written into the
// clause itself, OUTSIDE required_capabilities and the capability_aware kill-switch, exactly like
// JobRunnerV1 above, so it cannot be cleared or bypassed. Like the other protocol capabilities it
// lives in the protocol vocabulary below, NEVER in `vocabulary`, `required_capabilities` or the
// web capability picker.
const JobFilesV1 = "job_files_v1"

// JobProtocolFiles is the runs.job_protocol value CreateJobRun stamps on a new job: the job
// needs a JobFilesV1 worker. NULL (every pre-existing job, every non-job run) means no such need.
const JobProtocolFiles int16 = 2

// IsolatedFetchV1 is the PROTOCOL capability a worker self-reports (PRD #1906 M4/M5) to declare it
// runs the isolated research runner (the fixed tool set and the fetch_url tool) and is wired to a
// fetcher. It is one of the TWO facts ClaimRun's dedicated isolated-lane clause keys on for a
// profile-bound run; the other, workers.isolated_lane, is server-set at provisioning and never a
// worker self-report, so a worker that advertises this capability on its own still cannot claim a
// profile-bound run. Like the other protocol capabilities it lives in the protocol vocabulary
// below, NEVER in `vocabulary`, `required_capabilities` or the web capability picker.
const IsolatedFetchV1 = "isolated_fetch_v1"

// IsolatedJobV1 is the PROTOCOL capability a lane worker self-reports (PRD #1976 M1) to declare
// its isolated runner can host a profile-bound JOB: it downloads the job's input files, offers
// submit_job_result alongside the isolated tool set, uploads outputs and posts the result. It is
// the ROLLOUT GATE for profile-bound jobs: ClaimRun's job clause (and each mirrored placement
// query) lets a job with runs.egress_profile_id set be claimed only by a worker that advertises
// this capability, because an isolated lane worker released before this PRD advertises
// isolated_fetch_v1 and job_runner_v1 but cannot run a job on the lane. The gate is written into
// the clause itself, OUTSIDE required_capabilities and the capability_aware kill-switch, exactly
// like JobFilesV1 above. Like the other protocol capabilities it lives in the protocol vocabulary
// below, NEVER in `vocabulary`, `required_capabilities` or the web capability picker.
const IsolatedJobV1 = "isolated_job_v1"

// CrossCheckV1 identifies workers that honor the plan gate on required leads and run cross-check children.
const CrossCheckV1 = "cross_check_v1"

// CrossCheckCodeV1 identifies workers implementing the code snapshot and verdict protocol.
const CrossCheckCodeV1 = "cross_check_code_v1"

// CrossCheckLaneV1 advertises independent plan checker slots.
const CrossCheckLaneV1 = "cross_check_lane_v1"

// CrossCheckRoundsV1 identifies round-aware leads and checkers; it is not a scheduler capability.
const CrossCheckRoundsV1 = "cross_check_rounds_v1"

// CrossCheckPinsV1 identifies workers honoring hard checker model and effort pins.
const CrossCheckPinsV1 = "cross_check_pins_v1"

// CrossCheckCodexLeadV1 identifies workers that run a Codex lead's checked plan gate and a
// Claude checker child (PRD #2460). It is a protocol capability: required of the claiming
// worker for a Claude cross_check child and of a Codex lead's worker for a submit, and never
// offered as a repo capability.
const CrossCheckCodexLeadV1 = "cross_check_codex_lead_v1"

// CrossCheckGatedV1 identifies workers that run the checked plan loop BEFORE the human plan
// gate (PRD #3708): they submit a gated run's plan for cross-check, follow the rounds, and
// present the ordinary human gate with the checker outcome. It is a protocol capability, never
// a repo capability, and deliberately NOT a ClaimRun clause: an older worker still claims a
// gated run and simply presents the ordinary gate, which the server records as
// worker_unsupported.
const CrossCheckGatedV1 = "cross_check_gated_v1"

// ClaudeProviderV1 identifies workers that accept a provider-bound Claude claim (PRD #4320
// module 5): a claim carrying one `provider` binding and no Anthropic OAuth token. It is a
// protocol capability, never a repo capability, and a NON-BYPASSABLE ClaimRun, ClaimChatRun and
// placement clause: an older worker would ignore the unknown `provider` key and start the run
// with an empty Anthropic credential, so a provider-bound run is claimable only by a worker
// that advertises it. The worker (agent/src/worker.ts) advertises it: activation landed on
// 2026-11-19 (#4505), with the pinned Claude CLI's gateway-redirect following accepted as a known
// limit (ADR-4320; PRD #4320 Decision Log, "M2 finding: the pinned Claude CLI follows gateway
// redirects"). Until a worker reports it (an older image), a provider-bound run stays queued
// behind the capability reason.
const ClaudeProviderV1 = "claude_provider_v1"

// ClaudeProviderJudgeV1 identifies workers whose judge runner can run a provider-bound Claude
// judge (PRD #4322 M1a): a judge claim carrying one `provider` binding and no Anthropic OAuth
// token. A protocol capability and a NON-BYPASSABLE ClaimRun and placement clause,
// layered on ClaudeProviderV1 for kind 'judge' only: a worker that has only claude_provider_v1
// would run the judge with the vendor judge runner, so a provider-bound judge is claimable and
// placeable only on a worker that advertises both.
const ClaudeProviderJudgeV1 = "claude_provider_judge_v1"

// ClaudeProviderJobV1 identifies workers whose job runner can run a provider-bound Claude job
// (PRD #4322 M1b): a job claim carrying one `provider` binding and no Anthropic OAuth token, with
// scrubbed output publication. A protocol capability and a NON-BYPASSABLE ClaimRun and placement
// clause, layered on ClaudeProviderV1 for kind 'job' only: a worker that has only claude_provider_v1
// would run the job with the vendor job runner, so a provider-bound job is claimable and placeable
// only on a worker that advertises both.
const ClaudeProviderJobV1 = "claude_provider_job_v1"

// ClaudeProviderIsolatedV1 identifies workers whose isolated-lane job runner can run a provider-bound
// Claude site-list job (PRD #4322 M3): a profile-bound job claim carrying one `provider` binding, the
// fetch credential and the site-list snapshot, and no Anthropic OAuth token. A protocol capability and a
// NON-BYPASSABLE ClaimRun, placement and sweep clause, layered on claude_provider_job_v1 and
// isolated_job_v1 for a job that carries both a provider binding and an egress profile: a lane worker
// released before M3 has the other two, would refuse the provider claim at its JobRunner provider gate
// (before any lane preflight), and so is never handed one. Vendor site-list jobs and provider jobs without
// a site list are unchanged.
const ClaudeProviderIsolatedV1 = "claude_provider_isolated_v1"

// ClaudeProviderCheckerV1 identifies workers whose cross-check runner can run a provider-bound
// Claude plan or code checker (PRD #4322 M2): a cross_check claim carrying one `provider`
// binding on the Claude harness and no Anthropic OAuth token. A protocol capability and a
// NON-BYPASSABLE ClaimRun and placement clause, layered on ClaudeProviderV1 for kind 'cross_check'
// only: a worker that has only claude_provider_v1 would run the checker with the vendor checker
// runner, so a provider-bound Claude checker is claimable and placeable only on a worker that
// advertises both.
const ClaudeProviderCheckerV1 = "claude_provider_checker_v1"

// CodexProviderV1 identifies workers that accept exclusive Responses-provider claims.
const CodexProviderV1 = "codex_provider_v1"

// CodexProviderJudgeV1 identifies workers whose judge runner can run a provider-bound Codex
// judge (PRD #4574 M1): a judge claim carrying one `provider` binding on the Codex harness.
// A protocol capability and a NON-BYPASSABLE ClaimRun and placement clause, layered on
// CodexProviderV1 for kind 'judge' only: a worker that has only codex_provider_v1 would run
// the judge with the vendor judge runner, so a provider-bound Codex judge is claimable and
// placeable only on a worker that advertises both.
const CodexProviderJudgeV1 = "codex_provider_judge_v1"

// CodexProviderCheckerV1 identifies workers whose cross-check runner can run a provider-bound
// Codex plan or code checker (PRD #4574 M2): a cross_check claim carrying one `provider`
// binding on the Codex harness. A protocol capability and a NON-BYPASSABLE ClaimRun and
// placement clause, layered on CodexProviderV1 for kind 'cross_check' only: a worker that has
// only codex_provider_v1 would run the checker with the vendor checker runner, so a
// provider-bound Codex checker is claimable and placeable only on a worker that advertises both.
const CodexProviderCheckerV1 = "codex_provider_checker_v1"

// CodexProviderOperatorV1 identifies workers whose build carries the provider-key screening
// (issue #4947: the fail-closed key screening and key-shape refusal), which is what makes a
// worker safe to hold an organization-funded key (PRD #5028 D4). It is required,
// mode-conditionally, for a Codex run bound to an organization-funded (operator_key) provider,
// on every lane (runs, judge, cross-check checker), and never for a Codex user_key run or a
// Claude run. A protocol capability and a NON-BYPASSABLE ClaimRun, placement and count clause
// inside the Codex provider arm, layered on CodexProviderV1: workers that advertise
// codex_provider_checker_v1 but predate the screening (v0.87.0-rc.29 through rc.33) must not
// receive an organization key, since a code-stage checker finding is published to the merge
// request. The worker advertises it under the Codex harness gate, not in the cross-check slots
// block, and never sees the key mode.
const CodexProviderOperatorV1 = "codex_provider_operator_v1"

// CodexProviderOperatorEvalV1 identifies workers that screen organization-funded
// Codex eval output and usage before publication (PRD #5028 M3).
const CodexProviderOperatorEvalV1 = "codex_provider_operator_eval_v1"

// CrossCheckSemanticPlanV1 identifies workers whose Claude/Codex checker understands the
// semantic plan-candidate digest and payload (PRD #1230 D2). It is a protocol capability and a
// hard ClaimRun clause on a plan-stage checker child whose target run is semantic-enrolled; it
// neither implies nor is implied by CompletionSemanticPublicationV1 or CompletionNonClosingV1.
const CrossCheckSemanticPlanV1 = "cross_check_semantic_plan_v1"

// CrossCheckOwnerSteeringV1 identifies workers whose plan-checker child understands the frozen
// owner-steering snapshot delivered beside the plan candidate (issue #3841, ADR-2149). It is a
// protocol capability and a hard ClaimRun clause on a plan-stage checker child whose round froze
// a snapshot row; a legacy plan child without a row and every code-stage child keep their
// existing eligibility. It neither implies nor is implied by CrossCheckSemanticPlanV1.
const CrossCheckOwnerSteeringV1 = "cross_check_owner_steering_v1"

// CompletionSemanticPublicationV1 identifies workers that publish a semantic-enrolled lead run's
// maintainer-pending delivery non-closing and honor the semantic coverage park (PRD #1230 D4). It
// is a protocol capability and a hard ClaimRun clause on a semantic-enrolled lead run; it neither
// implies nor is implied by CrossCheckSemanticPlanV1 or CompletionNonClosingV1.
const CompletionSemanticPublicationV1 = "completion_semantic_publication_v1"

// protocolVocabulary is the closed set of legal PROTOCOL capability names — kept
// entirely separate from `vocabulary` so a protocol string is never offered to users
// through Vocabulary()/the web mirror. FilterProtocol drops anything not in here.
// CodexAccountParkV1 opts into server-decided account holds at a checkpoint.
const CodexAccountParkV1 = "codex_account_park_v1"

// CodexRefreshRecoveryV1 opts into durable refresh deferral acknowledgements.
const CodexRefreshRecoveryV1 = "codex_refresh_recovery_v1"

const DindMaintenanceV1 = "dind_maintenance_v1"

// HibernationCachePruneV1 negotiates the hibernation cache prune (PRD #4206): a Docker worker that
// registers it is sent the heartbeat field hibernation_cache_prune and may report on it with
// hibernation_cache_prune_report. A worker without it skips cleanup with the reason "unsupported".
const HibernationCachePruneV1 = "hibernation_cache_prune_v1"

// HibernationInventoryV1 (PRD #4208 M1): the worker reports the identity-bound volume inventory
// the api asks for while the worker is preparing to hibernate, and holds writer exclusion until
// its pod terminates. A worker without it reports no inventory, so its volumes are retained.
const HibernationInventoryV1 = "hibernation_inventory_v1"

// WorkerMemoryPressureV1 negotiates memory reservations and owner-only holds.
const WorkerMemoryPressureV1 = "worker_memory_pressure_v1"

// WorkerMemoryAuthorityClaimV1 negotiates the run-lane claim body's memory_authority member
// (issue #3142): a worker that registers it reports "held" or "lost" per claim, and a
// missing member from such a worker is treated as lost.
const WorkerMemoryAuthorityClaimV1 = "worker_memory_authority_claim_v1"

// MemoryParkSettlementV1 negotiates the memory-park settlement receipt (issue #3639): a worker that
// registers it may POST /runs/{id}/memory/settlement and receives the claim body's
// memory_park_reference, which lets the same worker incarnation reclaim after an owner Resume.
const MemoryParkSettlementV1 = "memory_park_settlement_v1"

// CIArtifactsV1 negotiates guarded CI artifact evidence delivery and read access.
const CIArtifactsV1 = "ci_artifacts_v1"

// PublicationResumeV1 negotiates the write-ahead publication intent: a worker that reports it
// may enroll a run's publication intent and resume publication-only on a later claim. The
// guard_publication_resume trigger and the claim clauses read it from workers.protocol_capabilities.
const PublicationResumeV1 = "publication_resume_v1"

// ForgeAPISuccessV1 negotiates advisory direct forge API success telemetry (issue #1324 D9): a
// worker that reports it may send forge-clone-success with surface "api" for the API-origin
// reservation of its claim. Without it that surface is refused; Git-surface reports are unaffected.
const ForgeAPISuccessV1 = "forge_" + "api_" + "success_v1"

// CIConfigGuardV1 is the PROTOCOL capability a worker self-reports (PRD #2865) to declare
// that it enforces the unconditional CI-config push guard for a run carrying
// runs.ci_config_guard. The ClaimRun clause for a guarded run reads it directly from
// workers.protocol_capabilities, OUTSIDE required_capabilities and the capability_aware
// kill-switch, so a worker image that predates the guard (and would ignore the flag and
// push) can never claim a default-branch CI-repair run. Never a repo requirement.
const CIConfigGuardV1 = "ci_config_guard_v1"

// IssueKeyV1 (PRD #4173): the worker renders a linked run's references by issue_key and never
// closes #<iid>. The ClaimRun clause for a run on a linked repo reads it directly from
// workers.protocol_capabilities, outside required_capabilities and the capability_aware
// kill-switch, so a worker image that predates the linked intake can never claim such a run.
const IssueKeyV1 = "issue_key_v1"

const RepoAgentSourceV1 = "repo_agent_source_v1"

const AgentSourceRequestV1 = "agent_source_request_v1"

// RecoveryPrerequisiteClosureV1 records upload provenance; advertisement waits for release support.
const RecoveryPrerequisiteClosureV1 = "recovery_prerequisite_closure_v1"

// RecoveryBindinglessClosedV1 negotiates exact historical custody observations independently of publication writes.
const RecoveryBindinglessClosedV1 = "recovery_bindingless_closed_v1"

// RecoveryRunOpenHoldsV1 negotiates the run-wide open-hold count on the worker recovery-holds read.
const RecoveryRunOpenHoldsV1 = "recovery_run_open_holds_v1"

// RecoveryTerminalPreservationV1 negotiates the terminal-preservation route (issue #4007): a
// worker publishes a terminal run's final work to refs/uzi-terminal/<run-id> through the API. It is
// a worker/server protocol fact, so it lives in the protocol vocabulary only. No shipped worker
// reports it; the route refuses unsupported, with no write, for a worker that does not.
const RecoveryTerminalPreservationV1 = "recovery_terminal_preservation_v1"

// RunEnvV1 (PRD #4416 M2) negotiates run-scoped environment variables: a worker that reports it
// receives secrets.run_env and secrets.run_env_redact on its claim. A worker that does not report
// it is never sent either field; a claim that has variables to deliver, or a secret receipt to
// mask, is requeued instead. A cross-check child receives secrets.run_env_redact only (the lead's
// secret versions, never run_env) and, on a worker without this capability or RunEnvV2 (which implies it), ends as
// checker_unavailable when the lead holds secret receipts. The redact maintenance route
// (GET /api/worker/runs/{id}/run-env-redact) is served to any authenticated worker for the runs it
// holds or last held, or whose open recovery custody hold it took, and does not check this
// capability: a worker without it was never sent a value to mask. A run with no governing run
// (not a lead-lane run and not a cross-check child) answers {protected:false}.
const RunEnvV1 = "run_env_v1"

// RunEnvV2 (PRD #4416 M4) negotiates user-scope delivery on top of RunEnvV1: a worker that reports
// it may receive a claim whose secrets.run_env carries user-level variables (scope "user"), the
// variables of the run owner's account that every repo's runs receive unless a repo variable of the
// same name shadows them. A worker that reports only RunEnvV1 keeps the repo-scope behaviour and is
// never sent a user-scope entry: a claim whose effective set holds one is requeued instead. The
// wider run_env bounds (up to MaxClaimVars entries and MaxClaimValueBytes value bytes per claim,
// repo plus user scope) apply to claims sent to a worker that reports it.
const RunEnvV2 = "run_env_v2"

// TemplateEffortV1 (issue #3258) negotiates the per-subagent reasoning effort on claim agents
// (ClaimAgent.effort). A worker that reports it applies a template's effort pin; the api never
// sends the key to one that does not and records a run-feed notice instead. It is a worker/server
// protocol fact, so it lives in the protocol vocabulary only.
const TemplateEffortV1 = "template_effort_v1"

// TaskReviewSettingsV1 (PRD #1570) negotiates the owner's task-review settings on a review claim
// (ClaimResponse.task_review_model and, once the effort slice lands, task_review_effort). A worker
// that reports it must read every task-review field the api sends. The api never sends the keys to
// one that does not, records a run-feed notice instead, and the old worker runs the built-in
// review settings, which is the behaviour before the settings existed. It is a worker/server
// protocol fact, so it lives in the protocol vocabulary only.
const TaskReviewSettingsV1 = "task_review_settings_v1"

// FreshResumeV1 (issue #4628) negotiates the fresh resume destination protocol: a persistent hosted
// worker that reports it understands the claim payload's fresh_resume block and the worker fresh
// resume routes (bundle, abandon, seeded, state). The API never selects a worker as a fresh resume
// destination without it, and never sends the block to one that lacks it. It is a worker/server
// protocol fact, so it lives in the protocol vocabulary only.
const FreshResumeV1 = "fresh_resume_v1"

// ProviderModelEffortV1 (issue #5115 D5) negotiates a per-model reasoning effort carried by a model
// provider revision's model_map (an `effort` key on any entry). A worker that reports it applies the
// mapped effort the claim's provider binding carries; the api offers a provider-bound run whose pinned
// revision has any `effort` key (whatever its value: a malformed one fails closed) only to a worker that
// reports it. The older worker image would drop the unknown key and run the engine at its own default,
// which is not what the owner configured. A protocol capability and a NON-BYPASSABLE claim, placement and
// count clause (fn_provider_effort_protocol_admits), standalone beside the engine's provider arm. It is
// advertised unconditionally by every worker that carries it, so only an older worker image lacks it.
const ProviderModelEffortV1 = "provider_model_effort_v1"

// PlanningWallFreshV1 (issue #5207) negotiates the fresh-context planning-wall resume: a worker that
// reports it understands the claim payload's planning_wall_fresh field (issue #5165) and, when it is
// set, starts the resumed planning turn in a fresh context while adopting the owned checkpoint instead
// of setting it aside. The api never offers a claim that carries the field to a worker without it.
// ClaimRun's claimant clause never selects such a queued run for an older worker, so the run stays queued
// with its claim generation and custody untouched. The fresh resume locked-target step (LockFreshClaimTarget)
// skips such a recovery_wait run for an older claimant: the run stays in recovery_wait and its transfer stays
// pending. ClaimRun's peer clause refuses nothing: it only stops fleet spread from deferring such a run to
// an older peer. A protocol capability and a NON-BYPASSABLE claim clause (fn_planning_wall_fresh_claim),
// standalone outside fn_worker_can_claim and @capability_aware. It is advertised unconditionally by every
// worker that carries it, so only an older worker image lacks it.
const PlanningWallFreshV1 = "planning_wall_fresh_v1"

// IssuesModeProceedV1 (issue #5338) negotiates the proceed answer on an exhausted automatic plan
// cross-check: a worker that reports it understands the plan cross-check status response's
// proceed_on_exhausted field and stops an issues-mode run whose final diff is not empty. The api never
// grants the proceed answer to a worker that does not report it. It is a worker/server protocol fact,
// so it lives in the protocol vocabulary only.
const IssuesModeProceedV1 = "issues_mode_proceed_v1"

var protocolVocabulary = map[string]struct{}{
	TaskReviewSettingsV1:            {},
	RunEnvV1:                        {},
	RunEnvV2:                        {},
	TemplateEffortV1:                {},
	RecoveryRunOpenHoldsV1:          {},
	RecoveryTerminalPreservationV1:  {},
	RecoveryBindinglessClosedV1:     {},
	ProviderPolicyHoldV1:            {},
	PendingOutcomeScopedClaimV1:     {},
	RecoveryPrerequisiteClosureV1:   {},
	TaskCheckpointCoordinatesV1:     {},
	WorkerMemoryPressureV1:          {},
	WorkerMemoryAuthorityClaimV1:    {},
	MemoryParkSettlementV1:          {},
	DindMaintenanceV1:               {},
	HibernationCachePruneV1:         {},
	HibernationInventoryV1:          {},
	CompletionInterlockV1:           {},
	RecoveryArchiveV1:               {},
	RecoveryArchiveV2:               {},
	RecoveryInventoryV1:             {},
	RecoveryCompletedPublicationV1:  {},
	ForgeCloneSuccessV1:             {},
	RecoveryHeldPublicationV1:       {},
	RecoveryHeldPublicationV2:       {},
	CodexHarnessV1:                  {},
	CodexRuntimeV2:                  {},
	CodexRuntimeV3:                  {},
	CodexRuntimeV4:                  {},
	CodexRefreshRecoveryV1:          {},
	CodexAccountParkV1:              {},
	CodexCustomModelV1:              {},
	ClaudePhaseModelsV1:             {},
	CodexPhaseModelsV1:              {},
	CodexCompletionInterlockV1:      {},
	CredentialSwitchV1:              {},
	CredentialSwitchInPlaceV1:       {},
	CodexCredentialSwitchV1:         {},
	CodexSwitchStoppedV1:            {},
	MilestoneReconciliationClaimV1:  {},
	WallParkV1:                      {},
	ParkRunV1:                       {},
	InputReceiptsV1:                 {},
	InputInclusionV1:                {},
	GateRevisionV1:                  {},
	RetainedGateHandoffV1:           {},
	PlanRevisionRetryV1:             {},
	AdviceClaimFenceV1:              {},
	JobRunnerV1:                     {},
	EvalGradePairwiseV1:             {},
	EvalGradeV1:                     {},
	EvalGradeProviderV1:             {},
	EvalTrialV1:                     {},
	EvalTrialReclaimV1:              {},
	EvalWallExtendV1:                {},
	JobFilesV1:                      {},
	IsolatedFetchV1:                 {},
	IsolatedJobV1:                   {},
	CrossCheckV1:                    {},
	CrossCheckLaneV1:                {},
	CrossCheckRoundsV1:              {},
	CrossCheckPinsV1:                {},
	CrossCheckCodexLeadV1:           {},
	CrossCheckGatedV1:               {},
	ClaudeProviderV1:                {},
	ClaudeProviderJudgeV1:           {},
	ClaudeProviderJobV1:             {},
	ClaudeProviderCheckerV1:         {},
	ClaudeProviderIsolatedV1:        {},
	CodexProviderV1:                 {},
	CodexProviderJudgeV1:            {},
	CodexProviderCheckerV1:          {},
	CodexProviderOperatorV1:         {},
	CodexProviderOperatorEvalV1:     {},
	CrossCheckSemanticPlanV1:        {},
	CrossCheckOwnerSteeringV1:       {},
	CompletionSemanticPublicationV1: {},
	CrossCheckCodeV1:                {},
	CIConfigGuardV1:                 {},
	RepoAgentSourceV1:               {},
	AgentSourceRequestV1:            {},
	IssueKeyV1:                      {},
	CIArtifactsV1:                   {},
	PublicationResumeV1:             {},
	ForgeAPISuccessV1:               {},
	FreshResumeV1:                   {},
	ProviderModelEffortV1:           {},
	PlanningWallFreshV1:             {},
	IssuesModeProceedV1:             {},
}

// protocolOrder fixes FilterProtocol's stable output order (protocolVocabulary is a map,
// so its own iteration order is not stable). Keep in lockstep with protocolVocabulary.
var protocolOrder = []string{ProviderPolicyHoldV1, PendingOutcomeScopedClaimV1, ForgeCloneSuccessV1, TaskCheckpointCoordinatesV1, WorkerMemoryPressureV1, WorkerMemoryAuthorityClaimV1, MemoryParkSettlementV1, DindMaintenanceV1, HibernationCachePruneV1, HibernationInventoryV1, CompletionInterlockV1, RecoveryArchiveV1, RecoveryArchiveV2, RecoveryInventoryV1, RecoveryCompletedPublicationV1, RecoveryHeldPublicationV1, RecoveryHeldPublicationV2, RecoveryBindinglessClosedV1, RecoveryRunOpenHoldsV1, RecoveryPrerequisiteClosureV1, RecoveryTerminalPreservationV1, CodexHarnessV1, CodexRuntimeV2, CodexRuntimeV3, CodexRuntimeV4, CodexRefreshRecoveryV1, CodexAccountParkV1, CodexCustomModelV1, ClaudePhaseModelsV1, CodexPhaseModelsV1, CodexCompletionInterlockV1, CredentialSwitchV1, CredentialSwitchInPlaceV1, CodexCredentialSwitchV1, CodexSwitchStoppedV1, MilestoneReconciliationClaimV1, WallParkV1, ParkRunV1, InputReceiptsV1, InputInclusionV1, GateRevisionV1, RetainedGateHandoffV1, PlanRevisionRetryV1, AdviceClaimFenceV1, JobRunnerV1, EvalTrialV1, EvalTrialReclaimV1, EvalWallExtendV1, EvalGradeV1, EvalGradePairwiseV1, EvalGradeProviderV1, JobFilesV1, IsolatedFetchV1, IsolatedJobV1, CrossCheckV1, CrossCheckLaneV1, CrossCheckRoundsV1, CrossCheckPinsV1, CrossCheckCodexLeadV1, CrossCheckGatedV1, ClaudeProviderV1, ClaudeProviderJudgeV1, ClaudeProviderJobV1, ClaudeProviderCheckerV1, ClaudeProviderIsolatedV1, CodexProviderV1, CodexProviderJudgeV1, CodexProviderCheckerV1, CodexProviderOperatorV1, CodexProviderOperatorEvalV1, CrossCheckSemanticPlanV1, CrossCheckOwnerSteeringV1, CompletionSemanticPublicationV1, CrossCheckCodeV1, CIConfigGuardV1, RepoAgentSourceV1, AgentSourceRequestV1, IssueKeyV1, CIArtifactsV1, PublicationResumeV1, ForgeAPISuccessV1, RunEnvV1, RunEnvV2, TemplateEffortV1, TaskReviewSettingsV1, FreshResumeV1, ProviderModelEffortV1, PlanningWallFreshV1, IssuesModeProceedV1}

// FilterProtocol returns the members of in that are in the PROTOCOL vocabulary, DROPPING
// unknowns silently (never an error), deduped, in stable order. It mirrors Filter but
// gates the worker's self-reported PROTOCOL capabilities (workers.protocol_capabilities)
// before storage, so a garbled or hostile worker report cannot smuggle an arbitrary
// protocol string in. It is deliberately NOT part of Filter/Vocabulary: the protocol set
// must never leak into the scheduler vocabulary or the web capability picker.
func FilterProtocol(in []string) []string {
	return filterOrdered(in, protocolVocabulary, protocolOrder)
}

// vocabulary is the v1 closed set of legal capability names. Filter drops
// anything not in here; nothing outside this map is ever persisted or surfaced.
var vocabulary = map[string]struct{}{
	Docker: {},
	JVM:    {},
}

// order fixes Filter's stable output order (vocabulary is a map, so its own
// iteration order is not stable). Keep in lockstep with vocabulary.
var order = []string{Docker, JVM}

// Vocabulary returns the v1 closed set of legal capability names — today exactly
// {docker, jvm} — in stable order. This package is the SINGLE SOURCE OF TRUTH for
// that vocabulary: the web mirror (web/src/lib/capabilityVocabulary.ts) is pinned
// against it by a golden (api/internal/capability/testdata/vocabulary.json), so the
// two cannot drift silently. The returned slice is a fresh copy the caller may
// mutate; the package's own order slice is never exposed.
func Vocabulary() []string {
	out := make([]string, len(order))
	copy(out, order)
	return out
}

// selfReportable is the subset of the vocabulary a worker is allowed to
// SELF-REPORT. Today it is exactly {docker}: JVM is TEMPLATE-derived and must
// never be accepted from a worker's own report, or a base worker could spoof a
// jvm capability it does not have. SelfReportable enforces this before the
// self-report side is unioned with the template-derived caps.
var selfReportable = map[string]struct{}{
	Docker: {},
}

// SelfReportable returns the members of in that a worker is permitted to
// SELF-REPORT — today only docker — DROPPING everything else (including the
// template-derived jvm), deduped, in stable vocabulary order. It is the gate the
// self-report side passes through before it is unioned with template-derived
// caps at register, so a worker cannot smuggle a template-only capability past
// the scheduler by announcing it.
func SelfReportable(in []string) []string {
	return filterOrdered(in, selfReportable, order)
}

// filterOrdered keeps only the names present in allowed, de-duplicated and emitted in
// the fixed order given by order. (Shared body for Filter/SelfReportable/FilterTools.)
func filterOrdered(in []string, allowed map[string]struct{}, order []string) []string {
	seen := make(map[string]struct{}, len(in))
	for _, name := range in {
		if _, ok := allowed[name]; !ok {
			continue
		}
		seen[name] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for _, name := range order {
		if _, ok := seen[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

// templateCaps maps a worker-template registry name (workertmpl.Names) to the
// capabilities that template implies. A template absent from this map — or the
// empty string — contributes nothing (returns {}), which is the correct answer
// for the base template and for an unknown/older reported template alike: the
// map is authoritative and an omission is "no implied capability", never an
// error.
var templateCaps = map[string][]string{
	"base": {},
	"jvm":  {JVM},
}

// TemplateCapabilities returns the capabilities implied by a worker image
// template. An unknown or empty template returns an empty slice (never nil,
// never an error). The returned slice is a fresh copy the caller may mutate.
func TemplateCapabilities(template string) []string {
	caps, ok := templateCaps[template]
	if !ok {
		return []string{}
	}
	out := make([]string, len(caps))
	copy(out, caps)
	return out
}

// Filter returns the members of in that are in the vocabulary, DROPPING unknowns
// silently (never an error), deduped, in stable vocabulary order. It is the
// single gate every capability set passes through before it is stored or
// surfaced, so the server — not the worker — decides what names are legal.
func Filter(in []string) []string {
	return filterOrdered(in, vocabulary, order)
}

// Unmet returns the members of required that are NOT present in effective — the
// capabilities a run needs that a given (already-folded) effective worker set does not
// satisfy. It is the pure, offline-checkable core of the PRD #84 M4 4c approval gate: the
// caller folds the owning worker's effective caps (capabilities ∪ {docker if
// docker_enabled}, the SAME fold fn_worker_can_claim applies) and passes them here, so a
// docker-folded effective set yields no `docker` in the result. Output is deduped and in
// stable vocabulary order; a `required` name outside the vocabulary is dropped (it is not
// a legal capability and can never be a real unmet requirement — required_capabilities is
// Filter-ed at every write, so this never discards a live requirement). An empty result
// means required ⊆ effective, i.e. the run is claimable/approvable by that worker.
func Unmet(required, effective []string) []string {
	have := make(map[string]struct{}, len(effective))
	for _, name := range effective {
		have[name] = struct{}{}
	}
	need := make(map[string]struct{}, len(required))
	for _, name := range required {
		if _, ok := have[name]; !ok {
			need[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(need))
	for _, name := range order {
		if _, ok := need[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

// ResolveEphemeralSpec maps a run's required (already Filter-ed) capability set to the
// {template, docker} an ephemeral hosted worker must be provisioned with (PRD #529 M1).
// docker maps to the docker_enabled dimension (not a template); every other capability
// must be provided by a template (jvm -> "jvm"), else "base". The template is derived
// from templateCaps — the source of truth for which template implies which capability —
// so a future template addition is picked up without editing this function. Returns an
// error if a required capability is satisfiable by neither the docker dimension nor any
// template — it cannot be provisioned. Size is NOT resolved here (it is a configured
// default set by the create path). Pure and DB-free: capability is a leaf package.
func ResolveEphemeralSpec(required []string) (template string, docker bool, err error) {
	template = "base"
	for _, name := range required {
		if name == Docker {
			docker = true
			continue
		}
		if t, ok := templateProviding(name); ok {
			template = t
			continue
		}
		return "", false, fmt.Errorf("capability %q is not provisionable by the docker dimension or any worker template", name)
	}
	return template, docker, nil
}

// templateProviding returns the (non-base) worker template whose templateCaps entry
// includes cap, deriving the mapping from templateCaps so a new template is picked up
// automatically. The base template implies nothing, so it never satisfies a capability
// and is skipped; ok is false when no template provides cap.
func templateProviding(cap string) (template string, ok bool) {
	for name, caps := range templateCaps {
		if name == "base" {
			continue
		}
		for _, c := range caps {
			if c == cap {
				return name, true
			}
		}
	}
	return "", false
}

// EffectiveWorkerCaps folds a worker's docker-enabled flag INTO its stored capability
// set — the worker's caps plus `docker` when dockerEnabled — the Go mirror of SQL's
// fn_effective_worker_caps (migration 00151) and the SINGLE source of that fold on the Go
// side (issue #512 M5). effectiveOwningWorkerCaps calls it so the PRD #84 M4 4c approval
// gate evaluates the identical set fn_worker_can_claim folds at claim time. It returns a
// NEW slice and never mutates caps. Like the SQL fold it is NON-DEDUP: `docker` is appended
// unconditionally when dockerEnabled, even if caps already contains it — matching the SQL
// `||` array concat, so the two produce byte-identical multisets. (Callers that need a set
// membership, e.g. Unmet, treat the result as a set anyway, so the duplicate is harmless.)
func EffectiveWorkerCaps(caps []string, dockerEnabled bool) []string {
	effective := append([]string{}, caps...)
	if dockerEnabled {
		effective = append(effective, Docker)
	}
	return effective
}

// Tool names are the PROVISIONABLE toolchain families the plan-time inference
// (PRD #84 M4) emits on the awaiting_approval report — the languages/runtimes a
// worker could install for the run, as distinct from the non-provisionable
// capabilities above. Unlike capabilities they are DISPLAY-ONLY in v1: they never
// gate a claim (there is no fn_worker_can_claim clause for them). The server still
// owns the name set, and every reported tool set passes through FilterTools before
// storage, so a garbled or hostile worker report cannot smuggle an arbitrary string
// into the run's requirement panel.
const (
	ToolGo     = "go"
	ToolNode   = "node"
	ToolPython = "python"
	ToolRust   = "rust"
	ToolJVM    = "jvm"
)

// toolVocabulary is the v1 closed set of legal provisionable-tool names. FilterTools
// drops anything not in here; nothing outside this map is ever persisted or surfaced.
var toolVocabulary = map[string]struct{}{
	ToolGo:     {},
	ToolNode:   {},
	ToolPython: {},
	ToolRust:   {},
	ToolJVM:    {},
}

// toolOrder fixes FilterTools's stable output order (toolVocabulary is a map, so its
// own iteration order is not stable). Keep in lockstep with toolVocabulary.
var toolOrder = []string{ToolGo, ToolNode, ToolPython, ToolRust, ToolJVM}

// FilterTools returns the members of in that are in the tool vocabulary, DROPPING
// unknowns silently (never an error), deduped, in stable vocabulary order. It mirrors
// Filter and is the single gate every provisionable-tool set passes through before it
// is stored or surfaced, so the server — not the worker — decides what tool names are
// legal even though the set never gates scheduling.
func FilterTools(in []string) []string {
	return filterOrdered(in, toolVocabulary, toolOrder)
}
