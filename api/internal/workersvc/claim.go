package workersvc

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ClaimPayload is the complete, self-contained handoff a worker receives when it
// claims a run: everything it needs to execute without a second server round
// trip. It is returned only over the claim response (the sole secret-delivery
// channel) and must never be logged — it carries the decrypted forge PAT and
// Anthropic token.
//
// Wire shape reconciled with the M2 worker: run fields are flat at the top
// level; repo/secrets/config are nested; secret field names are forge_pat and
// anthropic_oauth_token. Deviation from M2's assumption: agents is an ARRAY of
// structured templates (PRD #3 provides several subagents that map to
// programmatic SDK AgentDefinitions), not a single `template`.
type ClaimPayload struct {
	OrganizationOutputGuardRequired bool            `json:"organization_output_guard_required,omitempty"`
	EvalGrade                       *ClaimEvalGrade `json:"eval_grade,omitempty"`
	EvalTrial                       *ClaimEvalTrial `json:"eval_trial,omitempty"`
	// PublicationResume (issue #1324) is the active write-ahead publication intent, sent only to
	// a publication_resume_v1 worker while an enrollment is active. Claim assembly is otherwise
	// unchanged, including credentials.
	PublicationResume      *PublicationResumePayload `json:"publication_resume,omitempty"`
	ForgeOriginReservation *ForgeOriginReservation   `json:"forge_origin_reservation,omitempty"`
	// ForgeAPIOriginReservation (issue #1324 D9) is the half-open API-origin reservation of this
	// claim, sent only to a forge_api_success_v1 worker.
	ForgeAPIOriginReservation *ForgeOriginReservation `json:"forge_api_origin_reservation,omitempty"`
	// CheckpointWriteUnresolved is admission-time evidence for validated enrolled tasks;
	// nil leaves recovery status unknown for legacy claims.
	CheckpointWriteUnresolved *bool                        `json:"checkpoint_write_unresolved,omitempty"`
	CheckpointCoordinates     *CheckpointCoordinates       `json:"checkpoint_coordinates,omitempty"`
	SemanticPlanning          *apitypes.SemanticEnrollment `json:"semantic_planning,omitempty"`
	// MemoryParkReference (issue #3639) names the settled memory-pressure park an owner Resume lifted
	// for exactly this worker incarnation; nil (omitted) for every other claim.
	MemoryParkReference *MemoryParkReference `json:"memory_park_reference,omitempty"`
	// FreshResume (issue #4628) names the transfer a fresh claim carries: the evidence the destination
	// seeds from. Present only on the claim that took a pending fresh resume; omitted for every other.
	FreshResume             *FreshResumePayload  `json:"fresh_resume,omitempty"`
	MemoryEpisode           int64                `json:"memory_episode"`
	MemoryInterventionCount int32                `json:"memory_intervention_count"`
	MemoryPolicy            *MemoryPolicy        `json:"memory_policy"`
	CrossCheck              *ClaimPlanCrossCheck `json:"cross_check,omitempty"`
	// CrossCheckOwnerSteering (issue #3841) is the frozen owner-steering snapshot of a plan-stage
	// checker child, delivered unchanged on every claim; nil (omitted) for every other claim.
	CrossCheckOwnerSteering *ClaimOwnerSteering `json:"cross_check_owner_steering,omitempty"`
	RunID                   string              `json:"run_id"`
	// Kind is the run kind (one of the runkind values; PRD #6). The worker branches on it: an
	// issue run works IssueIID's card; a ci_fix run diagnoses + fixes Pipeline.
	Kind string `json:"kind"`
	// IssueIID is the worked issue for an issue run, null for a ci_fix run (which
	// has no issue). IssueTitle/IssueDescription always carry a human summary (for
	// ci_fix, a synthesized one) so the run stays displayable and self-contained.
	IssueIID *int64 `json:"issue_iid"`
	// IssueKey is the issue tracker's key (PRD #4173, ABC-12) of an issue run on a repo
	// linked to an external issue tracker: the repo link's project short name and
	// IssueIID. Omitted (not null, not "") for every other claim, which is how the
	// worker knows a claim is non-closing by the repo link; the field is not sensitive,
	// so an isolated claim keeps it. A worker that does not advertise issue_key_v1 cannot
	// claim a run on a linked repo (ClaimRun's standalone clause), so no claim reaches a
	// worker that would ignore this field and write Closes #<iid>.
	IssueKey         string `json:"issue_key,omitempty"`
	IssueTitle       string `json:"issue_title"`
	IssueDescription string `json:"issue_description"`
	// IssueComments is the structured, bot/system-filtered, bounded snapshot of the
	// issue's HUMAN comments captured at run creation (PRD #381). nil for every
	// non-issue kind, a comment-less issue, and a connection with an unknown bot id
	// (D9). The agent renders it under a per-prompt nonce fence (M3).
	IssueComments *IssueCommentsSnapshot `json:"issue_comments,omitempty"`
	// ReviewComments is the structured, bot-self-filtered, bounded snapshot of an MR's
	// review comments (human + third-party review bots like CodeRabbit) captured for an
	// mr_rework run (PRD #700 M2). nil for every non-mr_rework kind (issue runs never
	// carry MR comments) and a connection with an unknown bot id (D9). The agent renders
	// it under a per-prompt nonce fence (M4).
	ReviewComments *ReviewCommentsSnapshot `json:"review_comments,omitempty"`
	Status         string                  `json:"status"`
	Branch         *string                 `json:"branch"`     // resume: attach existing branch
	SessionID      *string                 `json:"session_id"` // resume: continue SDK session
	// PolicyPreserveOnly is true iff the run still carries the compact policy preserving
	// constraint (runs.policy_preserve_required). PolicyExpectedHead is the required recovery
	// head (runs.policy_required_head) when that constraint holds and a head is recorded. Both
	// are omitted otherwise, so an unconstrained claim stays byte-identical to today's wire.
	PolicyPreserveOnly bool    `json:"policy_preserve_only,omitempty"`
	PolicyExpectedHead *string `json:"policy_expected_head,omitempty"`
	// PolicyResumeInputsPending selects the initial input-delivery barrier while a resolved policy
	// episode still has Resume guidance owed, even with no captured head. Modern applied-but-unincluded
	// rows remain owed. It grants no session/Fresh authority; omitted once included or on ordinary claims.
	PolicyResumeInputsPending bool `json:"policy_resume_inputs_pending,omitempty"`
	// PolicyResumeContextPending carries earlier owner history into a resolved policy episode's
	// fresh conversation until a session is reported. It is context only, never Fresh authority.
	PolicyResumeContextPending bool `json:"policy_resume_context_pending,omitempty"`
	// PolicySavedWorkHead is the required recovery head of a run that is NOT preserving (its
	// episode was resolved fresh_from_saved_work) but whose saved work must still be proven to
	// contain it. Lowercase 40/64-hex; omitted otherwise. Mutually exclusive with PolicyExpectedHead.
	PolicySavedWorkHead *string `json:"policy_saved_work_head,omitempty"`
	// PolicyFreshSession is true only for the one claim that consumed a compatible-lane one-claim
	// Fresh authorization and whose new conversation no current-generation report has confirmed yet
	// (runs.policy_fresh_consumed_generation = this claim's generation, confirmed distinct, still
	// preserving). The agent may start exactly one new conversation for it. Omitted otherwise.
	PolicyFreshSession bool `json:"policy_fresh_session,omitempty"`
	// PolicyFreshUnconfirmed is true on a LATER claim of a preserving run whose earlier claim consumed
	// the one-claim Fresh authorization and never confirmed a new conversation: a new conversation may
	// already exist, so the agent re-holds as fresh_start_uncertain instead of resuming or starting one.
	PolicyFreshUnconfirmed bool    `json:"policy_fresh_unconfirmed,omitempty"`
	CheckpointTip          *string `json:"checkpoint_tip,omitempty"` // resume: own-checkpoint anchor (owner-anchor guard)
	// CheckpointAttestedSource (issue #3194) is the source OID a flight of THIS run published
	// after its --require-base guard strictly accepted (runs.checkpoint_attested_source, set-only).
	// A continuation may adopt exactly this source. nil (omitted) for legacy, unattested and
	// warn-only runs, so their claim stays byte-identical.
	CheckpointAttestedSource *string `json:"checkpoint_attested_source,omitempty"`
	LastSeq                  int32   `json:"last_seq"` // resume: continue message numbering
	IterationCount           int32   `json:"iteration_count"`
	RequeueCount             int32   `json:"requeue_count"`
	// WorkerRecoveryEpisode combines the stored owner-authorized episode and retained parks.
	// ResumeWorkerRecoveryEpisode increments the stored episode; retained parks advance
	// this projection. Automatic requeues and claims
	// preserve it. Always present, including zero; older workers ignore the key.
	// Run-backed cross-check claims use the child run's episode, never the lead's.
	// Non-run cross-check records have no recovery episode to project.
	WorkerRecoveryEpisode int64 `json:"worker_recovery_episode"`
	// WorkerRecoveryOwnerEpisode is the stored owner-authorized episode, including zero.
	WorkerRecoveryOwnerEpisode int64 `json:"worker_recovery_owner_episode"`
	// ClaimGeneration is the general claim-lane counter (PRD #1296 M1, D2), incremented
	// atomically in the ClaimRun transaction that produced this payload and read straight
	// off the returned run row. The worker binds its durable source-journal identity to
	// (run_id, claim_generation) so a later claim on the same run cannot adopt this
	// generation's captured work. Always present (the column is NOT NULL DEFAULT 0); an old
	// worker ignores the key. Distinct from RequeueCount, which counts requeues, not claims.
	ClaimGeneration  int64   `json:"claim_generation"`
	InventoryGuarded bool    `json:"inventory_guarded,omitempty"`
	PlanMd           *string `json:"plan_md"` // resume: plan already captured
	// AutoApprove flags an autopilot run (PRD #19): the worker resolves the plan
	// gate with an approve verdict instead of parking at awaiting_approval. It is
	// top-level (read from the runs row), NOT in ClaimConfig — ClaimConfig is
	// worker-enforced instance caps, this is a per-run fact. Because assembleClaim
	// reads it from the row, a requeued/resumed autopilot run re-delivers it
	// unchanged; without that an unattended resume would hang at the gate forever.
	AutoApprove bool `json:"auto_approve"`
	// PlanCrossCheckRequired is frozen on the run at creation and re-delivered on every claim.
	PlanCrossCheckRequired bool `json:"plan_cross_check_required,omitempty"`
	// PlanCrossCheckGated (PRD #3708) tells a worker that advertises cross_check_gated_v1 to run
	// the checked plan loop before the human plan gate. It is set only when the run is gated AND
	// the claiming worker advertises the capability, so an older worker (or an older api) never
	// sees it and presents the ordinary gate.
	PlanCrossCheckGated    bool `json:"plan_cross_check_gated,omitempty"`
	CodeCrossCheckRequired bool `json:"code_cross_check_required,omitempty"`
	// PlanCrossCheckCodexLead is an additive api-capability signal (PRD #2460 rework): this
	// api accepts a Codex lead's checked-plan submission. It is deliberately redundant with
	// secrets.codex + plan_cross_check_required. Older apis never send it, so a new worker
	// without it parks a Codex lead as codex_lead_unsupported instead of submitting. Do not
	// remove until the minimum supported api sends it.
	PlanCrossCheckCodexLead  bool    `json:"plan_cross_check_codex_lead,omitempty"`
	PlanCrossCheckGateReason *string `json:"plan_cross_check_gate_reason"`
	// OpenMr gates whether the worker opens a merge request for a task run (PRD #400
	// M2). Meaningful only for kind='task': a task ALWAYS pushes its branch back (the
	// deliverable is commits the user pulls), but opens an MR only when this is true
	// (the caller passed --mr). Every other kind ignores it and keeps its own MR
	// behaviour. Read from runs.open_mr (a plain bool, false for every non-task run),
	// so it re-delivers unchanged on every resume like AutoApprove above.
	OpenMr bool `json:"open_mr"`
	// Interactive marks a long-lived, conversational task run (PRD #517 M1). When true the
	// worker keeps the run alive after signal_done — parking it in awaiting_followup to
	// iterate rather than terminating — until a 'uzi run stop' winds it down. Read from
	// runs.interactive (a plain bool, false for every non-interactive and non-task run), so
	// it re-delivers unchanged on every resume like OpenMr above. Additive on the wire — an
	// old worker ignores the key and keeps its terminating behaviour.
	Interactive bool `json:"interactive"`
	// StopPending re-delivers the durable runs.stop_kind='stopped' fact on every claim
	// (issue #552 M3), derived here from the already-loaded run row — the direct analog
	// of what OpenQuestionID does for the stale-answer guard below.
	//
	// A graceful `uzi run stop` (PRD #517 M4) is consumed by the worker's steering poll
	// into the in-memory stopRequested flag. That flag is LOST if the worker dies before
	// winding the park down: on the requeue the fresh SteeringChannel starts with
	// stopRequested=false, the stop steering input is already consumed_at so ConsumeInputs
	// re-delivers nothing, and the run re-parks at awaiting_followup — completing only on
	// the ~30m idle timeout. But stop_kind='stopped' is DURABLY stamped at submit time
	// (CreateStopVerdictInput) and survives the death, independent of the consumed input.
	// StopPending carries that surviving fact so the resumed worker seeds stopRequested
	// and winds the park down immediately instead of waiting out the idle timeout.
	// Additive on the wire — an old worker ignores the key and the idle timeout stays the
	// backstop.
	StopPending bool `json:"stop_pending"`
	// PausePending / PauseMode re-deliver a PENDING pause request on every claim (PRD #1190
	// M1), the direct analog of StopPending: the request lives durably in the runs columns
	// (no requeue writer touches them), so a worker that dies with a pause pending re-arms it
	// on resume — the re-claim seeds the flag, and pause_after_count still compares against the
	// monotone milestones_completed. PausePending is (pause_requested_at IS NOT NULL);
	// PauseMode passes the mode through ('milestone'|'now'|'wall'; the weekly reserve's
	// own 'reserve' request is served as 'milestone', servedPauseMode), empty/omitted when none is
	// pending. Additive on the wire — an old worker ignores both keys.
	// ParkRunSupported negotiates the protocol for the entire flight; endpoint
	// authorization independently checks its current phase and persisted plan.
	ParkRunSupported bool   `json:"park_run_supported,omitempty"`
	PausePending     bool   `json:"pause_pending"`
	PauseMode        string `json:"pause_mode,omitempty"`
	// BaseBranch is the source ref a task run was branched from (PRD #400 M2),
	// meaningful only for kind='task'. It is carried for context/review — the worker
	// works the pre-seeded, server-named Branch (uzi/task/<run-id>), not this ref —
	// so an MR/review can name what the task diverged from. For a no---base handoff
	// (issue #403 F3) it may be the seed commit sha (the local HEAD the CLI pushed),
	// not a branch name. Read from runs.base_branch (pgtype.Text); nil/omitted for
	// every run that has none.
	BaseBranch *string `json:"base_branch"`
	// ReviewTargetRunID is the reviewed TASK run when THIS task run is a diff-review
	// (PRD #400 M4a). Non-nil ⇒ the worker (M4b) routes this claim to a review executor:
	// it clones the shared Branch (the reviewed target's uzi/task/<id>), diffs it against
	// BaseBranch, runs a reviewer agent, and POSTs structured findings back to
	// /worker/runs/<review_target_run_id>/task-review instead of committing. nil for a
	// plain handoff (and every non-task run), which the worker executes normally. Read
	// from runs.review_target_run_id (pgtype.UUID); re-delivered unchanged on every claim
	// like OpenMr/BaseBranch above.
	ReviewTargetRunID *string `json:"review_target_run_id"`
	// OpenQuestionID is the clarification question this run is already parked on
	// (PRD #88 M1), read from the runs row and therefore re-delivered on every
	// resume — the same reason AutoApprove is top-level rather than in ClaimConfig.
	//
	// It is what makes the stale-answer guard survive a worker death. The resumed
	// worker re-parks on the SAME question and re-stamps this SAME id, so an answer
	// the user submitted before the death still names the open question and is
	// honoured. Minting a fresh id on the re-park (or keying the guard on a clock)
	// would reject that answer silently, and the user would have no way to tell.
	// Absent for a run that is not parked.
	OpenQuestionID *string `json:"open_question_id,omitempty"`
	// WaitOnLimit is this run's usage-limit opt-in (PRD #35 Decision 7): on a
	// sustained Anthropic usage limit the worker parks the run instead of failing it.
	// Top-level and re-read from the runs row on every claim, exactly like
	// AutoApprove above and for the same reason — a resumed or re-queued run must
	// keep the behaviour the user chose, and a park-resume-park cycle re-reads it
	// each time.
	WaitOnLimit bool `json:"wait_on_limit"`
	// PlanApproved says this run's plan is already approved (PRD #35 Decision 6b),
	// derived here rather than by the worker: a consumed approve_plan input exists
	// for the run, OR the run is autopilot. On a resume with a resumable session the
	// worker uses it to skip the Phase-1 planning turn and the gate, replaying
	// PlanMd instead. Without it a park-and-resume re-plans, re-parks at
	// awaiting_approval in front of a human who already approved, and can fail with
	// REASON_NO_PLAN when the resumed session declines to re-emit signal_plan.
	PlanApproved bool `json:"plan_approved"`
	// ResumePhase tells the worker which phase to RESTORE on a resume claim instead of re-entering
	// the planning turn (PRD #1247 M5, D13). One of "awaiting_input", "awaiting_approval",
	// "implementing", or "" (a fresh run with no prior phase — omitted). Derived server-side from the
	// run row by resumePhaseFor; see its doc for the exact table and the awaiting_followup note.
	ResumePhase string `json:"resume_phase,omitempty"`
	// PlanningWallFresh tells the worker that this wall resume has no proven replacement session.
	PlanningWallFresh bool `json:"planning_wall_fresh,omitempty"`
	// ResumePlanSeq is the run_messages seq of the submitted plan frame the gate is parked on,
	// carried ONLY when ResumePhase == "awaiting_approval" (PRD #1247 M5, D13: "awaiting_approval with
	// the submitted plan's seq"), so the worker correlates a buffered approve_plan with the right plan
	// revision on the reclaim. 0 (omitted) for every other phase.
	ResumePlanSeq int64 `json:"resume_plan_seq,omitempty"`
	// ResumePlanAt (issue #1604) is the created_at of the run's latest `plan` run_message (kind
	// 'plan' only, NOT plan_revising) whose payload plan_md equals this claim's PlanMd, carried
	// whenever the claim carries an UNAPPROVED persisted plan: plan_md non-blank and the plan not
	// approved, i.e. both resume_phase "awaiting_approval" and resume_phase "" with a plan. The
	// match matters because the worker emits the plan frame BEFORE the awaiting_approval report
	// persists plan_md: a declined report, or a worker that died in between, leaves a newer frame
	// for a plan that was never persisted, and that frame must not move this instant. The worker's
	// per-flight gate epoch restarts at 0 on a new claim, so it cannot tell a replayed
	// approve/reject/revise sent against an earlier plan from one sent against this plan; it
	// discards a replayed gate verdict whose created_at is before this instant or absent or
	// unparseable. Absent when no plan frame matches PlanMd (never a fallback to the latest frame),
	// the plan is approved, or the lookup failed (logged, never fails the claim); the worker then
	// treats as stale every replayed approve/reject it reads before its backlog is drained and its
	// first gate is shown, while a replayed revise still acts. RFC 3339 on the wire (time.Time's
	// JSON encoding; microsecond precision from Postgres).
	ResumePlanAt *time.Time `json:"resume_plan_at,omitempty"`
	// ResumeGateRevision, ResumeGatePresentationID and ResumeGatePresented (PRD #1795 M1, D4)
	// ride ONLY the awaiting_approval gate resume of a run whose gate was published under a
	// revision-allocating api (runs.gate_revision > 0); every other claim omits them, so an
	// old worker's wire is unchanged. The revision is the gate the resumed worker re-presents.
	// The presentation id is the persisted current id a same-gate SDK re-presentation reuses;
	// it is absent (nil) for an id-less gate, which a new worker may explicitly adopt with
	// adopt_gate_revision. ResumeGatePresented is the requirement half of the IMMUTABLE
	// presented snapshot (never the live columns, which an approval's capability override may
	// have cleared), so a reclaimed worker re-presents exactly what the human saw.
	ResumeGateRevision       int64                      `json:"resume_gate_revision,omitempty"`
	ResumeGatePresentationID *uuid.UUID                 `json:"resume_gate_presentation_id,omitempty"`
	ResumeGatePresented      *GatePresentedRequirements `json:"resume_gate_presented,omitempty"`
	// ResumeGateRetainable (issue #4158, feature retained_gate_handoff_v1) is the server's proof that
	// this gate resume may be re-presented at the SAME revision while the claim is still `claimed`
	// (the retained same-gate handoff). It is computed in finishRunClaimTx under the final run lock,
	// only for a worker advertising the capability, and is false (omitted) for every other claim.
	ResumeGateRetainable bool `json:"resume_gate_retainable,omitempty"`
	// PlanSource is where PlanMd came from (runs.plan_source, PRD #209): 'agent' for a
	// worker-authored plan (or a pre-#209 run), 'seeded' for a plan supplied at create
	// time over the API. The worker needs it to disambiguate the two plan_approved
	// runs that arrive WITHOUT a resumable session: a seeded run (implement the plan,
	// no gate — D4 row 2) versus a run whose session was dropped mid-flight (re-plan —
	// D4 row 3). Read from the runs row, so it re-delivers unchanged on every resume,
	// exactly like AutoApprove and PlanApproved. Always present (the column is NOT
	// NULL); an old worker ignores it and behaves as it does today.
	PlanSource string `json:"plan_source"`
	// PlannedBaseCommit is the commit a SEEDED plan was written against (runs.planned_base_commit,
	// PRD #209 M4), forwarded so the worker can compare it to the clone's resolved base
	// after checkout. Present only for a seeded run created with --planned-commit; omitted
	// otherwise, in which case the worker's staleness compare is inert. Read from the runs
	// row, so it re-delivers unchanged on every resume, like PlanSource above.
	PlannedBaseCommit *string `json:"planned_base_commit,omitempty"`
	// RequireBaseMatch makes a base-commit divergence FAIL the run rather than warn into
	// the feed (runs.require_base_match, PRD #209 M4 Open Question 3). Always present (the
	// column is NOT NULL); false for every run that did not opt in, so an old worker that
	// ignores it, and every non-seeded run, keep today's behaviour.
	RequireBaseMatch      bool    `json:"require_base_match"`
	RepoAgentSourceCommit *string `json:"repo_agent_source_commit,omitempty"`
	// AgentSelection is the run's PERSISTED subagent selection (runs.agent_source /
	// agent_exclusions), replayed on every claim. Omitted when the run has none.
	//
	// 🔴 IT SHIPS BECAUSE PlanApproved SHIPS, AND THE TWO COME FROM ONE HUMAN
	// VERDICT. Normally the selection reaches the worker on the approve_plan
	// verdict — but a run resumed with plan_approved already true HAS NO VERDICT to
	// carry it, so the worker falls through to resolveAgentSelection's "absent"
	// default (repo when a roster was detected, else own, NO exclusions). The
	// consequence is concrete: a human who excluded a subagent at the plan gate gets
	// it back after a park, silently.
	//
	// The argument for fixing it is NOT that exclusions are a security control —
	// they are not, every subagent still comes from the same vetted set and the
	// Agent-guard hook is still frozen to it. It is that Decision 6b's whole premise
	// is "we may skip the gate BECAUSE the human already approved". Propagating the
	// approval while dropping the exclusions that were part of the same decision
	// honours half a verdict, and that is worse than honouring none, because the
	// user gets no signal: they excluded something deliberately, the run resumes,
	// and it comes back.
	//
	// Nil, not an empty selection, when the run never reached a gate — the worker's
	// absent-default is correct there and must stay reachable. Additive on the wire:
	// an old worker ignores the key and behaves exactly as it does today.
	AgentSelection       *AgentSelection `json:"agent_selection,omitempty"`
	RequestedAgentSource *string         `json:"requested_agent_source,omitempty"`

	// Milestones is the run's FROZEN, human-approved milestone list (PRD #122 M1),
	// decoded from runs.milestones_frozen and replayed on every claim so a resumed
	// worker carries the immutable list. omitzero because a run with no frozen list
	// (never proposed one, or is not an issue run) keeps today's claim wire shape
	// exactly — an old worker ignores the key. Nil when the run has none.
	// On a ResumePhase=="awaiting_approval" claim it carries the unapproved CANDIDATE
	// instead, even when an older frozen contract exists. Preserve [] distinctly from
	// nil so recovery can checkpoint an explicitly empty replacement before re-gating.
	Milestones []Milestone `json:"milestones,omitzero"`
	// ExecutionMilestones distinguishes the approved frozen contract from a restored
	// gate candidate. A pointer preserves an explicitly frozen empty list.
	ExecutionMilestones *[]Milestone `json:"execution_milestones,omitempty"`

	// TargetRunID is the run a JUDGE run reviews (PRD #46 Decision 1). Present only
	// for kind=judge (omitted otherwise). The judge fetches that run's trace through
	// the Bearer worker trace endpoint (M3); the claim itself stays small and carries
	// no forge PAT and no repo — a judge never does git.
	TargetRunID *string `json:"target_run_id,omitempty"`
	// JudgeModel is the model alias a JUDGE run runs on (PRD #46 Decision 7), resolved
	// from the judge_model setting at claim assembly. Present only for kind=judge.
	JudgeModel *string `json:"judge_model,omitempty"`
	// TaskReviewModel is the owner's resolved task-review model (PRD #1570) for a REVIEW run
	// (kind=task with review_target_run_id set) on this harness. Present only on a review claim to a
	// worker advertising capability.TaskReviewSettingsV1, and omitted unless an owner-configured,
	// re-validated model applies (either harness): absent, the worker runs its built-in. It is a separate field from
	// config.default_model on purpose: that is the worker lane, which a review never uses.
	TaskReviewModel *string `json:"task_review_model,omitempty"`
	// TaskReviewEffort is the RESOLVED review effort level (PRD #1570 M2): the owner's review effort,
	// else their stored worker effort for this harness, through agenttmpl.ResolveHarnessEffort. It is
	// omitted for Runtime default (an explicit `runtime` review effort, or an inherited runtime worker
	// effort), and set only on a review claim to a worker advertising capability.TaskReviewSettingsV1.
	// A run_override effort never changes it, and config.default_effort stays what it was.
	TaskReviewEffort *string `json:"task_review_effort,omitempty"`
	// TaskReviewEffortBuiltin is true only when TaskReviewEffort is uzi's own built-in default level
	// (issue #5115): the review effort column is blank, the effort was inherited from the owner's worker
	// effort, that worker effort resolved to the built-in default, and no run_override effort is frozen on
	// the run. The worker lets a provider model-map level replace a built-in default and never an explicit
	// choice. Omitted when false, so an older worker ignores it.
	TaskReviewEffortBuiltin bool `json:"task_review_effort_builtin,omitempty"`
	// SummaryModel is the summary model for this claim's harness (PRD #362 Decision 8,
	// PRD #3248 D3): the inline run-summary generator's model, resolved user-value-wins
	// over the instance value and the built-in from the harness's own lane
	// (summary_model for Claude, codex_summary_model for Codex) at ISSUE-run claim
	// assembly. Unlike JudgeModel it rides the issue-run claim, not the judge claim;
	// nil (omitted) when no settings are wired so an old worker's wire shape is unchanged.
	SummaryModel *string `json:"summary_model,omitempty"`
	// SummaryIntentPresent tells the worker the run's intent summary is ALREADY set
	// (PRD #362 M3c, Decision 3), so the executor skips INTENT generation on a
	// resume/re-claim and does not re-spend the owner's token. Derived from
	// runs.summary_intent at issue-run claim assembly; omitempty keeps a run that has
	// none (the common case) byte-identical on the wire, and an old worker ignores it.
	SummaryIntentPresent bool `json:"summary_intent_present,omitempty"`
	// JudgeSignal is the API-side deterministic command-not-found pre-scan of the
	// reviewed run's tool output (PRD #46 Decision 4). Present only for kind=judge (and
	// omitted when the scan found nothing). The judge interprets it; if the model call
	// fails it is the deterministic fallback recommendation. The regex only flags.
	JudgeSignal *JudgeSignal `json:"judge_signal,omitempty"`
	// FailureClass is the reviewed run's TRUSTED failure ORIGIN — the runs.fail_origin
	// closed-enum VALUE ONLY (never failure_reason free text), read from the target run
	// at judge-claim assembly (PRD #69 M7a Pass B). Present only for kind=judge, and
	// omitted when the reviewed run did not fail with a recognised origin (a NULL
	// fail_origin, or a completed run) — omitempty for the SAME reason JudgeSignal and
	// KnownImproveUziTargets carry it: an ordinary (non-judge) claim keeps today's wire
	// shape byte-for-byte, and an older worker ignores the key. The judge weighs the
	// class — e.g. a policy/config-denied class is NOT retryable. Distinct from
	// autostop.go's unrelated `failure_class` slog key: this is a claim DTO field
	// carrying only the enum value.
	FailureClass *string `json:"failure_class,omitempty"`

	// TargetCostStatus is the reviewed run's folded cost-observability status (PRD #1429
	// M3, D7): "metered" | "subscription" | "unreported", read from run_usage_totals at
	// judge-claim assembly. Present only for kind=judge, and omitted when the target has
	// no usage row yet (a target that never posted a result frame) — the SAME omitempty
	// posture as FailureClass/JudgeSignal above. The judge prompt must render this
	// honestly: a subscription/unreported target's total is never presented as a
	// complete $0.
	TargetCostStatus *string `json:"target_cost_status,omitempty"`
	// TargetCostUSD is the reviewed run's metered dollar total, meaningful ONLY when
	// TargetCostStatus == "metered" (a subscription/unreported target's total is not a
	// real dollar figure and must not be rendered as one). nil alongside
	// TargetCostStatus when the target has no usage row.
	TargetCostUSD *float64 `json:"target_cost_usd,omitempty"`

	// KnownImproveUziTargets is the run owner's existing improve_uzi target coordinates
	// (issue #232): the judge reuses a matching one verbatim instead of inventing a new
	// phrasing, so future recurrences land on the same exact key the cross-run dedup
	// already collapses. Present only for a judge claim; omitempty because an empty menu
	// (a new user with no improve_uzi history) is normal and must not appear on the wire.
	// Inert data rendered nonce-fenced by the agent — never instructions.
	KnownImproveUziTargets []string `json:"known_improve_uzi_targets,omitempty"`

	// InflightTargets is a best-effort list of work already IN FLIGHT on the same repo
	// at claim time (issue #297), attached only to a self_improve claim so the picker
	// avoids selecting a recommendation whose fix another active run is already doing.
	// Each entry is one compact coordinate line (issue iid + title + kind/status +
	// frozen milestone titles). UNTRUSTED CONTENT — the titles are issue/milestone text
	// anyone who can file an issue can influence — rendered nonce-fenced by the agent,
	// never as instructions. omitempty: an empty set (nothing in flight) is normal and
	// must not appear on the wire; an older worker ignores it.
	InflightTargets []string `json:"inflight_targets,omitempty"`

	// SelfImproveOpenMRs is a best-effort list of the "what was proposed" text of the
	// repo's currently-OPEN self-improve MRs (PRD #686 D11), attached only to a
	// self_improve claim so the picker chooses a NON-OVERLAPPING improvement. Each entry
	// is the first non-empty line of that run's proposed change (plan_md if present, else
	// the run's issue_description), trimmed. UNTRUSTED CONTENT — model-authored run text —
	// rendered nonce-fenced by the agent with a non-overlap instruction OUTSIDE the fence,
	// never as instructions. omitempty: absent ⇒ none (no open self-improve MRs, or the
	// forge could not be reached); an older worker ignores it, and every other kind's claim
	// stays byte-identical to today's.
	SelfImproveOpenMRs []string `json:"self_improve_open_mrs,omitempty"`

	// SelfImproveDogfood is true ONLY for a self_improve run whose repo opted into uzi
	// dogfooding (repos.fold_improve_uzi_backlog, PRD #686 M1). The worker uses it to
	// pick the uzi-vs-generic trusted self-improve directive (m4 consumes it). ABSENT/
	// false ⇒ the worker runs the GENERIC self-improve directive — the safe default, so
	// an older server or an unflagged repo never gets the uzi directive. self_improve-only
	// like InflightTargets; omitempty keeps every other kind's claim byte-identical to today.
	SelfImproveDogfood bool `json:"self_improve_dogfood,omitempty"`

	// Pipeline is the failed-pipeline snapshot for a ci_fix run (PRD #6): the
	// pipeline the agent diagnoses + fixes, with its failed jobs and log tails.
	// Present only for kind=ci_fix (omitted for issue runs). Log tails are untrusted
	// data — the worker frames them as quoted evidence, never instructions.
	Pipeline *ClaimPipeline `json:"pipeline,omitempty"`

	// PrDescription is the existing PR's description record (PRD #1798 D9 step 2) for a
	// PR-producing run whose PR already exists: an mr_rework run (runs.mr_iid), a run whose
	// completion recorded its MR, or a re-claimed issue run that already bound a version. It
	// carries the PR's mr_iid, lock_version, last_outcome and the currently PUBLISHED version
	// (sanitized fields, size, snapshot, rendered_region_sha256), so a refresh can bind at
	// stage time and compare the forge region with the published hash. nil (omitted) when the
	// PR has no record, so every other claim stays byte-identical to today's wire.
	PrDescription *apitypes.PrDescriptionState `json:"pr_description,omitempty"`

	// Job is the job block of a kind='job' claim (PRD #1908): the caller's job type, title,
	// prompt and named inputs. nil (key omitted) for every other kind. A job claim carries no
	// repo, PAT, memory, skills or forge fields.
	Job      *ClaimJob      `json:"job,omitempty"`
	CIRepair *ClaimCIRepair `json:"ci_repair,omitempty"`
	// BudgetWallSeconds is the job's wall-clock budget in seconds (PRD #1908): the job runner
	// aborts and reports failed at this bound. Set only on a job claim, omitted otherwise.
	BudgetWallSeconds *int32       `json:"budget_wall_seconds,omitempty"`
	Repo              ClaimRepo    `json:"repo"`
	Secrets           ClaimSecrets `json:"secrets"`
	Agents            []ClaimAgent `json:"agents"`
	Config            ClaimConfig  `json:"config"`

	// Skills is the deduplicated per-run union of every skill allocated to any
	// template for this run's owner (shared allocations ∪ the owner's overlay),
	// after name-collision precedence (user > global > builtin) and the
	// SKILLS_MAX_PER_RUN cap. The worker synthesizes a local plugin dir from this
	// and passes the names as the SDK's explicit top-level enable-list (M4). Always
	// present (possibly empty), never null — the worker always passes an explicit
	// list. Repo-borne skills (opt-in) are resolved worker-side and are not here.
	Skills []ClaimSkill `json:"skills"`
	// SkillsDropped records every skill dropped during assembly — shadowed by a
	// higher-precedence skill of the same name, or over the per-run cap — so the
	// worker can emit the run-message log lines (the worker owns the gapless per-run
	// seq; the server never writes run_messages). Always present (possibly empty).
	SkillsDropped []ClaimSkillDrop `json:"skills_dropped"`

	// IsolatedFetch is the fetch grant of a profile-bound research run (PRD #1906 M3,
	// Decision 7), present ONLY on such a run's claim; the worker routes a claim carrying
	// it to its IsolatedRunner (agent/src/protocol.ts IsolatedFetchClaim). Such a claim
	// also carries no forge credential, no repo, no agents, skills or tool packages, and
	// never a Codex block (isolateClaim). omitempty keeps every other claim byte-identical
	// to today's wire. Never logged: Credential is a live bearer secret.
	IsolatedFetch *ClaimIsolatedFetch `json:"isolated_fetch,omitempty"`

	// runEnv is the (var_id, rev) snapshot of the run environment lists assembleClaim delivered
	// (PRD #4416 M2). Unexported on purpose: encoding/json never serializes it, so it reaches
	// neither the wire nor any outbox. finishRunClaimTx recomputes both lists under the owner's
	// users-row lock and compares them with this snapshot.
	runEnv *runEnvSnapshot

	// evalSettings is checked again under the eval lock before handing off a claim.
	evalSettings *EvalTrialSettings
	// redactEpoch is the vault epoch a cross-check child's RunEnvRedact versions were opened at
	// (valid only when redactEpochSet). Unexported like runEnv; the finish compares it with the
	// epoch read under the users-row lock and requeues on a mismatch.
	redactEpoch    int64
	redactEpochSet bool
}

// ClaimIsolatedFetch is the per-run fetch grant: Credential is the plaintext uzf_ token
// (the api keeps only its sha256), sent by the worker to uzi-fetcher as its Bearer;
// Profile and Hosts are the run's site-list snapshot taken at its first claim, for the
// prompt and the log (the fetcher enforces the api's copy, not this one).
type ClaimIsolatedFetch struct {
	Credential string   `json:"credential"`
	Profile    string   `json:"profile"`
	Hosts      []string `json:"hosts"`
}

// ClaimSkill is one delivered skill in the per-run union: the name+description the
// model routes on and the body it loads on demand. The SKILL.md frontmatter is
// synthesized worker-side from name+description (never stored/sent as frontmatter).
type ClaimSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

// ClaimSkillDrop names a skill that assembly dropped and why. Reason is a stable
// code the worker maps to a run-message log line: DropShadowed or DropOverLimit.
type ClaimSkillDrop struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ClaimRepo carries the repo facts the worker needs. CloneURL is the https clone
// target the worker authenticates with the PAT (via a per-invocation
// http.extraHeader, never writing the PAT into git config); URL is the GitLab
// web URL. Clone from CloneURL, not URL.
type ClaimRepo struct {
	ID            string  `json:"id"`
	URL           string  `json:"url"`
	CloneURL      string  `json:"clone_url"`
	DefaultBranch *string `json:"default_branch"`
	// ForgeType is which forge this repo's connection speaks ("gitlab"|"forgejo"|
	// "github"; PRD #65 D9, GitHub added by #238). Additive + optional on the wire
	// (R8): the server always sends it
	// (forge_connections.forge_type is NOT NULL, default 'gitlab'), and an OLD worker
	// simply ignores the unknown key, so a GitLab run keeps working. A new worker
	// reads it to pick its minimal forge client for MR/PR creation.
	ForgeType string `json:"forge_type"`
	// SkillsEnabled is the repo owner's opt-in to load skills from the repo's own
	// .claude/skills at run time (PRD #16). Default false. When true the worker
	// enumerates repo skills after checkout, applies the same caps, and ranks them
	// below every delivered skill (M6). Skills only — the repo's hooks/settings/
	// commands are never loaded, flag or no flag.
	SkillsEnabled bool `json:"skills_enabled"`
	// ClaudemdEnabled is the repo owner's opt-in (PRD #246) for the lead to read the
	// clone's root CLAUDE.md as nonce-fenced UNTRUSTED/ADVISORY context. Default false.
	// A sibling trust flag of SkillsEnabled; the worker reads and injects it through
	// its own channel (settingSources stays []). Additive on the wire — an old worker
	// ignores the unknown key.
	ClaudemdEnabled bool `json:"claudemd_enabled"`
}

// ClaimEvalTrial pins the private checkout and the wall clock for a trial.
type ClaimEvalTrial struct {
	BaseSHA        string    `json:"base_sha"`
	WallDeadlineAt time.Time `json:"wall_deadline_at"`
	// WallExtendable (issue #5142) tells the worker the owner may raise this trial's wall limit while it runs.
	// The eval timer (WallDeadlineAt, re-read from GET /runs/{id}/eval-wall) is meant to be the only wall, so
	// claim assembly sets the in-turn wall the executor arms once from Config.RunTimeoutSeconds to
	// EvalTrialMaxWallSeconds, the largest limit an eval can carry. Claim assembly sets it on every eval trial
	// claim; it is omitted when false, so a claim without it keeps the shape an older worker decodes.
	WallExtendable bool `json:"wall_extendable,omitempty"`
}

// ClaimSecrets are the decrypted secrets for this run only. The worker holds the
// PAT (the agent subprocess never sees it) and uses the Anthropic token as the
// SDK's OAuth credential. Never logged; never persisted on the worker beyond the
// run. ForgeUsername is the bot login (not sensitive; travels with the PAT for
// git identity / MR authorship).
type ClaimSecrets struct {
	ForgeUsername string `json:"forge_username"`
	ForgePAT      string `json:"forge_pat"`
	// ForgeFetchPAT is held by the worker for eval checkout and fetches only.
	ForgeFetchPAT       string `json:"forge_fetch_pat,omitempty"`
	AnthropicOAuthToken string `json:"anthropic_oauth_token"`
	// Codex is the Codex credential this claim spends, present ONLY for a Codex-bound
	// run whose frozen binding can be opened (PRD #1147 M2, activated by PRD #1429). omitempty is
	// load-bearing: an ordinary Claude run leaves it nil so the emitted JSON is
	// BYTE-IDENTICAL to today's wire (no `codex` key), and an old worker that never
	// learns the key keeps working. Never logged — it carries a usable access token.
	Codex *ClaimCodexSecrets `json:"codex,omitempty"`
	// Provider is the model-provider binding of a PROVIDER-BOUND run (PRD #4320 module 5), present
	// ONLY then and exclusive with AnthropicOAuthToken (which is "" on such a claim) and Codex:
	// assertClaimSecretsExclusive refuses a payload carrying both. omitempty is load-bearing: every
	// vendor claim leaves it nil so its emitted JSON is BYTE-IDENTICAL to today's wire (no `provider`
	// key, not null, not empty; snapshot-tested). Only a worker advertising claude_provider_v1 is
	// offered such a claim. Never logged: it carries the usable gateway key.
	Provider *ClaimProviderBinding `json:"provider,omitempty"`
	// RunEnv are the run-scoped environment variables (PRD #4416 M2) the worker injects into the
	// commands the agent runs. omitempty is load-bearing: a claim with no variables emits NO
	// `run_env` key, so its JSON is byte-identical to today's wire. Only a worker advertising
	// run_env_v1 is sent it; a user-scope entry (scope "user") needs run_env_v2. Secret values are plaintext here: never logged, never persisted.
	RunEnv []ClaimRunEnvVar `json:"run_env,omitempty"`
	// RunEnvRedact are the secret versions this run holds a receipt for that are not in RunEnv
	// (older versions of a rotated secret, disabled secrets, secrets pending deletion): the worker
	// registers their values with its redactor. A (var_id, rev) is never in both lists. Same
	// omitempty and never-logged, never-persisted rules as RunEnv.
	RunEnvRedact []ClaimRunEnvRedact `json:"run_env_redact,omitempty"`
}

// ClaimRunEnvVar is one resolved run environment variable on a claim. Value is plaintext and is
// never logged or persisted by the worker beyond the run.
type ClaimRunEnvVar struct {
	VarID       string `json:"var_id"`
	Scope       string `json:"scope"`
	Rev         int32  `json:"rev"`
	Name        string `json:"name"`
	Value       string `json:"value"`
	Secret      bool   `json:"secret"`
	Description string `json:"description"`
}

// ClaimRunEnvRedact is one secret value version for redaction only. Entries are always secrets,
// so there is no secret flag and no description. Never logged, never persisted.
type ClaimRunEnvRedact struct {
	VarID string `json:"var_id"`
	Scope string `json:"scope"`
	Rev   int32  `json:"rev"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// RunEnvRedactResponse is the body of the run-env redact maintenance endpoint. When Protected is
// false there are no Versions. Versions carry plaintext secrets: never logged, never persisted.
type RunEnvRedactResponse struct {
	Protected bool                `json:"protected"`
	Versions  []ClaimRunEnvRedact `json:"versions,omitempty"`
}

// ClaimCodexSecrets is the usable Codex credential for one claim of a Codex-bound run
// (PRD #1147 M2, B7; PRD #1171 M1). It carries only what the worker needs to act as
// the credential and call the scoped per-run credential-operation endpoints:
//
//   - AuthMode is the run's server-owned, frozen auth mode ("subscription" | "api_key").
//     It is the discriminant of the TS wire union (agent/src/protocol.ts): the worker
//     never guesses the mode from the credential shape, and an api_key run structurally
//     cannot refresh (the release/refresh routes and the coordinated refresher both
//     refuse ScopeStartRefresh for it).
//   - AccessToken is the directly-usable token for the run's auth mode: for a
//     subscription run it is the access_token extracted from the account's sealed
//     merged login (the refresh/login blob is NEVER included); for an api_key run it
//     is the static OpenAI API key.
//   - Capability is the per-claim, high-entropy credential-operation capability
//     (epoch-tagged plaintext), minted server-side at claim assembly. The worker
//     presents it back to authorize a credential operation (persist-recovery /
//     release-access-token / start-refresh); the server stores only its sha256.
//   - Generation is the subscription account's CURRENT committed generation: the
//     generation of the sealed_login this claim releases, and the worker's initial
//     observedGeneration for a coordinated refresh. A subscription run carries a REAL
//     generation (0 at initial login stays wire-visible), while an api_key run carries no
//     generation key. It is sourced from the account row the subscription open already
//     reads, never a new query.
//   - ChatGPTAccountID is the subscription account's provider-verified workspace/account
//     id. It is server-owned authority, not the app-server refresh callback's untrusted
//     previousAccountId hint. Subscription claims carry it; api_key claims do not.
//
// The custom marshaler is load-bearing: subscription emits chatgpt_plan_type:null for
// pinned app-server's chatgptAuthTokens input, while the api_key arm structurally omits
// every subscription-only account/generation/plan field.
//
// Never logged; the whole struct is secret-bearing like its parent ClaimSecrets.
type ClaimCodexSecrets struct {
	AuthMode    string `json:"-"`
	AccessToken string `json:"-"`
	Capability  string `json:"-"`
	// Generation is a pointer so subscription generation zero remains distinguishable from
	// api_key absence. MarshalJSON turns those into the two exact wire shapes.
	Generation       *int64 `json:"-"`
	ChatGPTAccountID string `json:"-"`
}

// MarshalJSON encodes the two auth modes as distinct wire shapes. Keeping the api_key
// shape separate makes it impossible for a nil plan to become an accidental
// chatgpt_plan_type:null field on API-key responses.
func (c ClaimCodexSecrets) MarshalJSON() ([]byte, error) {
	switch c.AuthMode {
	case codexAuthModeSubscription:
		if c.Generation == nil || c.ChatGPTAccountID == "" {
			return nil, errors.New("codex subscription claim is missing server-owned auth metadata")
		}
		return json.Marshal(struct {
			AuthMode         string  `json:"auth_mode"`
			AccessToken      string  `json:"access_token"`
			Capability       string  `json:"capability"`
			Generation       int64   `json:"generation"`
			ChatGPTAccountID string  `json:"chatgpt_account_id"`
			ChatGPTPlanType  *string `json:"chatgpt_plan_type"`
		}{
			AuthMode:         c.AuthMode,
			AccessToken:      c.AccessToken,
			Capability:       c.Capability,
			Generation:       *c.Generation,
			ChatGPTAccountID: c.ChatGPTAccountID,
			ChatGPTPlanType:  nil,
		})
	case codexAuthModeAPIKey:
		if c.Generation != nil || c.ChatGPTAccountID != "" {
			return nil, errors.New("codex api_key claim carries subscription-only auth metadata")
		}
		return json.Marshal(struct {
			AuthMode    string `json:"auth_mode"`
			AccessToken string `json:"access_token"`
			Capability  string `json:"capability"`
		}{
			AuthMode:    c.AuthMode,
			AccessToken: c.AccessToken,
			Capability:  c.Capability,
		})
	default:
		return nil, errors.New("codex claim has an invalid auth mode")
	}
}

// ClaimAgent is a PRD #3 agent template as structured fields, ready to map onto
// a programmatic SDK AgentDefinition (not a .claude/agents/*.md file — the
// worker runs with settingSources off, so those files would never load). Tools
// nil means inherit-all; Model nil means inherit.
type ClaimAgent struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	PromptBody  string   `json:"prompt_body"`
	Tools       []string `json:"tools"`
	Model       *string  `json:"model"`
	// Effort is the template's reasoning-effort pin for the run's harness (issue #3258): one of
	// agenttmpl.EffortLevels, projected by agenttmpl.EffortForHarness so the other family's value
	// never rides. It is sent only to a worker advertising capability.TemplateEffortV1 and omitted
	// otherwise (an older worker's wire is byte-identical); nil means follow the run's effort.
	Effort *string `json:"effort,omitempty"`
	// Skills is this template's allocated skill names (shared ∪ owner's overlay),
	// restricted to names that survived in the per-run union (a name dropped over
	// the cap is removed; a shadowed name stays because the name is still delivered,
	// backed by the higher-precedence body). The worker maps this onto the
	// subagent's AgentDefinition.skills (M4). Always present (possibly empty).
	Skills []string `json:"skills"`
}

// ClaimConfig are the caps the worker enforces (wall clock, idle, loop count)
// plus the run owner's per-user default model. DefaultModel is the SDK model the
// worker applies to the lead/main thread, taking precedence over the lead
// template's model (PRD #17 Decision 6); it is omitted when the owner has no
// default set (NULL), so the worker falls back to the lead template's model.
type ClaimConfig struct {
	RunTimeoutSeconds  int `json:"run_timeout_seconds"`
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	// TaskIdleTimeoutSeconds is the interactive-task park idle backstop (PRD #517 M5,
	// WORKER_TASK_IDLE_TIMEOUT): how long a parked interactive task waits at
	// awaiting_followup for the next follow-up before the worker gracefully finalizes
	// (push, MR iff open_mr) → completed. Delivered ONLY on an interactive task claim;
	// omitempty keeps every other claim byte-identical to today's wire, and an older
	// worker (or a missing field) falls back to its own TASK_FOLLOWUP_IDLE_MS constant.
	TaskIdleTimeoutSeconds int `json:"task_idle_timeout_seconds,omitempty"`
	IterationParkVersion   int `json:"iteration_park_version,omitempty"`
	MaxIterations          int `json:"max_iterations"`
	// PlanMaxRevisions is the PRD #41 plan-revision cap the worker enforces at the
	// approval gate (server-authoritative; the server also caps in SubmitInput).
	PlanMaxRevisions int `json:"plan_max_revisions"`
	// QuestionMax and QuestionTimeoutSeconds bound the PRD #88 clarification loop:
	// how many times one run may stop to ask the human, and the cumulative
	// parked-time budget before the run fails with "clarification timed out". Both are enforced
	// worker-side — the cap counts in-process ask_user parks (there is no input row to
	// count, unlike a revise_plan), and the budget is worker-held.
	//
	// The budget is therefore NOT durable: a worker death re-queues the run and the
	// resumed worker starts a fresh budget. With no other fresh executor execution,
	// worker-death retries contribute QuestionTimeoutSeconds × (RUN_MAX_REQUEUES + 1), or
	// × (RUN_MAX_REQUEUES + 2) for a run that used the one-shot finalize-resume allowance
	// (#1742, runs.finalize_resume_generation). Ordinary transient/limit/credential redispatch
	// also starts a fresh execution and budget, so this is not an unconditional bound.
	QuestionMax            int `json:"question_max"`
	QuestionTimeoutSeconds int `json:"question_timeout_seconds"`
	// CompletionHoldWindowSeconds is the PRD #1226 M5 (D6) live owner-continue window before a
	// completion-blocked run parks: the worker's completion-question timer uses THIS instead of
	// question_timeout_seconds for the completion hold. Default 900s. omitempty keeps a legacy
	// claim (or a 0 config) byte-identical to today's wire, and an older worker (or a missing
	// field) falls back to its own default, exactly like task_idle_timeout_seconds above.
	CompletionHoldWindowSeconds int     `json:"completion_hold_window_seconds,omitempty"`
	DefaultModel                *string `json:"default_model,omitempty"`
	// DefaultEffort is the SDK effort level the worker applies to the lead/main
	// thread: the owner's explicit per-user reasoning effort (PRD #617), or the uzi
	// default `medium` (issue #1157) when the owner has not chosen (NULL). It is
	// populated for every ordinary claim assembled through resolveHarnessEffortPtr /
	// resolveEffortPtr (the judge lane included, best-effort) EXCEPT when the owner
	// chose Runtime default (stored `runtime`, PRD #3247): then it is nil and omitempty
	// drops the key so the runtime picks. A claim never carries the string `runtime`.
	// A start-time run_override effort frozen onto the run (runs.effort, PRD #3250) wins over
	// the owner's value, including `runtime`; otherwise the owner's per-user value is the only
	// source (a checker child carries its frozen cross-check effort instead).
	DefaultEffort *string `json:"default_effort,omitempty"`
	// DefaultModelSource says who decided DefaultModel (a leadcfg.ModelSource token:
	// run_override, schedule_pin or user_default). PRD #3244: set only on a lead-lane claim
	// (leadcfg.LeadLane) and only when DefaultModel is shipped; never for cross-check,
	// review, isolated-lane, judge, chat or job claims.
	DefaultModelSource *string `json:"default_model_source,omitempty"`
	// DefaultEffortSource says who decided DefaultEffort (a leadcfg.EffortSource token:
	// run_override, user_default or builtin). PRD #3244: present on every lead-lane claim, which makes
	// it the worker's activation signal for the lead-config reporter; absent otherwise.
	DefaultEffortSource *string `json:"default_effort_source,omitempty"`
	// DefaultEffortBuiltin is true only when the source that actually supplied the shipped DefaultEffort is
	// uzi's own built-in default (issue #5115), so a provider model-map level may replace it. A run override,
	// template pin, eval candidate pin, explicit reviewer effort, the owner's account level and the
	// owner's Runtime default are all explicit choices and leave it false. Unlike DefaultEffortSource it is
	// carried on every claim that ships an effort (lead lanes, review, judge, job, eval trial and eval grade;
	// chat has its own config type), never a cross-check checker (its cross_check.effort_source decides).
	// Omitted when false, so an older worker ignores it.
	DefaultEffortBuiltin bool `json:"default_effort_builtin,omitempty"`
	// PlanPhase is the plan-phase model and effort (PRD #3252): set only on a Claude lead-lane
	// claim whose owner has a planning value that applies; omitted otherwise so the wire is
	// byte-identical. A claim carrying it requires the worker capability claude_phase_models_v1.
	PlanPhase *ClaimPhaseSettings `json:"plan_phase,omitempty"`
	// CodexCatalogContext is the opaque catalog context (issue #3251): lowercase hex SHA-256 of
	// the credential revision this claim releases (user, secret id, auth mode, material revision,
	// subscription account key). The worker echoes it verbatim when it reports the Codex catalog's
	// default reasoning effort. Present only on a Codex lead-lane claim whose frozen binding is
	// complete; omitempty keeps every other claim byte-identical.
	CodexCatalogContext *string `json:"codex_catalog_context,omitempty"`
	// AttributionEnabled is the run owner's AI-attribution opt-out (issue #916), read
	// LIVE from the owner's users row on every claim. When false, the worker suppresses
	// the Agent SDK's Co-Authored-By: Claude commit trailer for this run (agent-side, a
	// later milestone). Always sent (NOT omitempty): the column is NOT NULL so the value
	// is always definite, and an un-upgraded worker that ignores the key keeps today's
	// behavior (attribution on). Default true = current behavior.
	AttributionEnabled bool `json:"attribution_enabled"`
	// OverrideSubagentModel, when true, tells the worker to apply the run's resolved
	// model (DefaultModel / the lead model) to EVERY subagent, overriding each
	// template's own model: pin — across both the own roster and the cloned repo's
	// roster (PRD #305). Frozen onto the run at fire time (runs.override_subagent_model).
	// omitempty: false is omitted so an off run's claim is byte-identical to today's
	// wire; an un-upgraded worker ignores the field and degrades safely to pins-win.
	OverrideSubagentModel bool `json:"override_subagent_model,omitempty"`
	// OutputMode is the prompt run's output mode (mr|issues) frozen onto the run row at
	// fire time (#5157), so every claim and reclaim delivers the mode the fire resolved
	// even after the schedule is edited or deleted. Absent (nil) for legacy, unscheduled
	// and CI-repair runs, keeping their claims byte-identical.
	OutputMode *string `json:"output_mode,omitempty"`
	// SkillMaxBytes and SkillsMaxPerRun are the skill caps the server configured,
	// delivered so the worker enforces the same limits (no hardcoded drift): the
	// worker applies SkillMaxBytes to repo-borne skills and re-enforces
	// SkillsMaxPerRun over the combined delivered ∪ repo set (M4/M6). The server
	// already applied SkillMaxBytes at save and SkillsMaxPerRun at this assembly.
	SkillMaxBytes   int `json:"skill_max_bytes"`
	SkillsMaxPerRun int `json:"skills_max_per_run"`
	// ToolPackages is the run's resolved tier-1 tool package list (PRD #18 M3),
	// already validated against the allowlist. The worker synthesizes a devbox.json
	// from it and provisions in a secret-scrubbed subprocess before the SDK starts.
	// Empty ⇒ no provisioning (today's behavior). Always sent (possibly empty).
	ToolPackages []string `json:"tool_packages"`
	// RepoDevboxOptIn is whether the worker may union the repo's own devbox.json
	// packages into the provisioned set (PRD #18 M5). Delivered from M3 but always
	// false until M5 wires the per-repo trust toggle.
	RepoDevboxOptIn bool `json:"repo_devbox_opt_in"`
	// DeniedToolPackages is the server's Decision 6 denylist BASE NAMES (PRD #123 M1b),
	// shipped so the worker applies the SAME credential-CLI policy to TIER-2 (repo
	// devbox.json opt-in) packages, which are filtered by shape server-side and so are
	// never denylist-checked there. The worker drops any tier-2 package whose base name
	// is in this set before provisioning (repo-tools.ts filterDeniedPackages). It is a
	// compile-time constant list (toolprofile.DenylistNames), NOT a per-run DB read, and
	// applies to tier-2 ONLY — tier-1 is already denylist-checked server-side and must
	// never be filtered locally. Always sent as a non-nil slice (`[]`, never null),
	// matching ToolPackages; an old worker that ignores the key keeps today's behavior
	// (no tier-2 denylist filtering).
	DeniedToolPackages []string `json:"denied_tool_packages"`
	// CIConfigPaths is the ci_fix run's guard watch set (PRD #71 M2): the CI-config
	// glob patterns a fix may touch, resolved server-side at queue time. omitempty is
	// REQUIRED — a non-ci_fix run's runs.ci_config_paths column is NULL, so the field
	// is nil and omitted, keeping every issue/chat claim byte-identical to pre-M2.
	CIConfigPaths []string `json:"ci_config_paths,omitempty"`
	// CIConfigGuard marks a run whose pushes the worker must refuse when they touch a
	// CI-config path (PRD #2865): an unconditional backstop that human plan approval does not
	// lift. Read straight off runs.ci_config_guard. omitempty keeps every unguarded claim
	// byte-identical; a worker image that predates the guard cannot claim a guarded run
	// (the ci_config_guard_v1 claim clause).
	CIConfigGuard bool `json:"ci_config_guard,omitempty"`
	// CompletionContractVersion is the completion-interlock discriminator (PRD #1226 M3,
	// D1/D2): non-nil (value 1 today) when this run is INTERLOCKED, so the worker knows to
	// run the structural completion protocol (checkpoint-first same-lead attempt loop, permit
	// before PR). Read straight off runs.completion_contract_version, which CreateRun stamps (M1)
	// when the completion-interlock switch is on (default on, #1626) for an unseeded Claude run. This is WORKER-ONLY claim config — deliberately NOT on the web
	// RunDTO — so adding it touches no api-contract fixture. nil (a non-interlocked run)
	// ⇒ omitempty keeps the claim byte-identical to today's and the worker runs the legacy
	// path; an un-upgraded worker ignores the key (but the M1/M2 hard claim clause prevents an
	// incapable worker from claiming an interlocked run in the first place).
	CompletionContractVersion *int `json:"completion_contract_version,omitempty"`
	// ContractRevision is the FROZEN structural completion-contract revision (PRD #1226 M4,
	// D5), read straight off runs.contract_revision. The worker echoes it VERBATIM in its
	// completion permit request so the server can reject a revision drift (a contract re-freeze
	// under the worker). nil for a legacy or non-interlocked run (the column is NULL until the
	// contract freezes), so omitempty keeps such a claim byte-identical to today's. This is
	// WORKER-ONLY claim config, deliberately NOT on the web RunDTO, so it touches no api-contract
	// fixture (same as CompletionContractVersion above).
	ContractRevision *int `json:"contract_revision,omitempty"`
	// CompletionScope is the WORKER-ONLY projection of the run's frozen contract's owner decisions
	// (PRD #1227 M2), the seam the worker consumes to render the partial-delivery PR (deferred
	// milestone ids+titles+reasons) and the accept warning block (accepted id+text+reason). It is
	// nil — and omitempty drops the key — whenever the contract has NEITHER a deferred set NOR an
	// accepted set (a legacy, non-interlocked, or revision-1 run), so a non-reduced run's claim is
	// byte-identical to today's. Unlike CompletionContractVersion/ContractRevision (scalars read
	// straight off a column) this is derived from the completion_contract jsonb by
	// CompletionScopeClaim; it carries milestone TITLES (structural criterion text or frozen semantic milestones),
	// which the owner-facing CompletionScopeView DTO does not.
	CompletionScope   *CompletionScopeConfig         `json:"completion_scope,omitempty"`
	CompletionPending *apitypes.CompletionPendingDTO `json:"completion_pending,omitempty"`
	NonClosing        *CompletionNonClosing          `json:"non_closing,omitempty"`
	// JobInputFileMaxBytes, JobInputsMaxFiles and JobInputsMaxBytes are the server's job-input
	// limits (PRD #1909 D1: one file, files per job, total bytes per job), delivered on a JOB
	// claim only so the worker can refuse an oversized manifest before it downloads anything. The
	// worker clamps them to its own fixed ceilings, so they can only tighten what it accepts.
	// omitempty keeps every non-job claim byte-identical; a zero or absent value means the worker
	// uses its ceilings alone.
	JobInputFileMaxBytes int64 `json:"job_input_file_max_bytes,omitempty"`
	JobInputsMaxFiles    int   `json:"job_inputs_max_files,omitempty"`
	JobInputsMaxBytes    int64 `json:"job_inputs_max_bytes,omitempty"`
}

// CompletionScopeConfig is the worker-only projection of a revised completion contract's owner
// decisions (PRD #1227 M2). Both slices are omitempty: a `partial`-only revision carries just
// Deferred, an `accept`-only revision just Accepted, and a contract with neither yields a nil
// *CompletionScopeConfig (see CompletionScopeClaim), so a normal run's claim is byte-identical.
type CompletionScopeConfig struct {
	Deferred []CompletionScopeDeferred `json:"deferred,omitempty"`
	Accepted []CompletionScopeAccepted `json:"accepted,omitempty"`
}

// CompletionScopeDeferred is one owner-deferred (out-of-scope) milestone for the partial PR body:
// its id, the milestone TITLE (looked up from the matching contract criterion's text), and the
// owner's reason.
type CompletionScopeDeferred struct {
	MilestoneID string `json:"milestone_id"`
	Title       string `json:"title"`
	Reason      string `json:"reason"`
}

// CompletionScopeAccepted is one owner-accepted unmet criterion for the accept warning block: the
// exact criterion id, its milestone id, the criterion text, and the owner's reason.
type CompletionScopeAccepted struct {
	ID          string `json:"id"`
	MilestoneID string `json:"milestone_id"`
	Text        string `json:"text"`
	Reason      string `json:"reason"`
}

// agentsFromTemplates maps stored templates to claim-payload agents, decoding
// the jsonb tools allowlist (NULL/empty ⇒ inherit-all ⇒ nil) and attaching each
// template's surviving skill names from perTemplateSkills (nil ⇒ empty list, so
// the JSON carries `skills: []`, never null). templateEffort is whether the claiming worker
// advertises capability.TemplateEffortV1; only then is each template's effort pin for the run's
// harness projected (issue #3258).
func agentsFromTemplates(rows []store.AgentTemplate, perTemplateSkills map[string][]string, harness string, templateEffort bool) []ClaimAgent {
	out := make([]ClaimAgent, 0, len(rows))
	for _, t := range rows {
		skills := perTemplateSkills[t.Name]
		if skills == nil {
			skills = []string{}
		}
		a := ClaimAgent{
			Name:        t.Name,
			Description: t.Description,
			PromptBody:  t.PromptBody,
			Tools:       decodeTools(t.Tools),
			Skills:      skills,
		}
		claudePin, codexPin := "", ""
		if t.Model.Valid {
			claudePin = t.Model.String
		}
		if t.CodexModel.Valid {
			codexPin = t.CodexModel.String
		}
		if m := agenttmpl.PinForHarness(harness, claudePin, codexPin); m != "" {
			a.Model = &m
		}
		// The lead template's effort is not a per-agent pin: it travels only via default_effort.
		if templateEffort && !agenttmpl.IsLeadName(t.Name) {
			if e := templateEffortPin(t, harness); e != "" {
				a.Effort = &e
			}
		}
		out = append(out, a)
	}
	return out
}

// templateEffortPin is the template's valid effort pin for the harness, "" when none.
func templateEffortPin(t store.AgentTemplate, harness string) string {
	var claudeEffort, codexEffort string
	if t.Effort.Valid {
		claudeEffort = t.Effort.String
	}
	if t.CodexEffort.Valid {
		codexEffort = t.CodexEffort.String
	}
	return agenttmpl.EffortForHarness(harness, claudeEffort, codexEffort)
}

// decodeTools turns the stored jsonb allowlist into a slice; a NULL/empty column
// (inherit-all) yields nil. A malformed value is logged and treated as
// inherit-all rather than failing the whole claim.
func decodeTools(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		slog.Error("workersvc: decode template tools", "error", err)
		return nil
	}
	return out
}
