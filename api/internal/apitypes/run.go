package apitypes

import (
	"encoding/json"
	"time"
)

// Milestone is one entry of a run's milestone list (PRD #122): a stable machine id
// and a human-readable title. The id is a strict key (validated server-side at the
// worker state-report chokepoint); the title is UNTRUSTED display text a consumer
// writing it to a terminal must sanitize, the same obligation RepoAgent.Description
// carries.
//
// The definition lives here so the run DTO that embeds it stays a stdlib-only leaf
// (PRD #64 M1). workersvc.Milestone is a type alias of this, keeping the workersvc
// validators and every reference compiling unchanged.
type Milestone struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// MilestoneAgent is one entry of a run's per-in-progress-milestone agent attribution
// (PRD #1224): the milestone id, the acting agent's identifier (the subagent_type the lead
// declared, IsValidName-validated and stored BYTE-EXACT server-side so it byte-matches
// current_activity.agent for the live-enrichment join), and an optional short display label.
// Agent is a validated kebab-case identifier and terminal-safe; AgentLabel is UNTRUSTED,
// model-authored display text the server strips+caps (200 runes) before it lands here, and
// every renderer still applies its own terminal-safety fold — the same obligation
// RunActivity.AgentLabel and Milestone.Title carry.
type MilestoneAgent struct {
	ID         string `json:"id"`
	Agent      string `json:"agent"`
	AgentLabel string `json:"agent_label"`
}

// MilestoneLane is one LIVE lane on an in-progress milestone (PRD #1353): a single live
// subagent currently working that milestone, folded from its newest tool_use frame and
// back-joined to the lead's Agent dispatch by agent_instance. Agent is the acting lane's
// role, AgentInstance the dispatch tool_use id that identifies the lane (= the subagent's
// parent_tool_use_id), AgentLabel the dispatch's task label, Tool the tool name, Detail the
// tool's most identifying argument (a repo-relative file_path, a Bash/Agent description, or
// empty — NEVER a Bash command), and At the frame's created_at. Agent/AgentInstance/AgentLabel/
// Tool/Detail are UNTRUSTED, model-authored text; the server strips terminal-unsafe runes and
// caps AgentLabel and Detail (200 runes) exactly as it does for RunActivity, while AgentInstance
// rides RAW on the wire (the write-side strips only NUL), and every renderer still applies its
// own terminal-safety fold.
type MilestoneLane struct {
	Agent         string    `json:"agent"`
	AgentInstance string    `json:"agent_instance"`
	AgentLabel    string    `json:"agent_label"`
	Tool          string    `json:"tool"`
	Detail        string    `json:"detail"`
	At            time.Time `json:"at"`
}

// MilestoneLive is the set of LIVE lanes on one in-progress milestone (PRD #1353): the
// subagents working it right now. It is server-derived (api/internal/milestonelanes.Derive)
// from the persisted run_messages, never stored, and additive to MilestonesAgents — a nil
// RunDTO.MilestonesLive ⇒ JSON null ⇒ render exactly as today (Decision 5). Lanes are ordered
// newest-frame-first (deterministic), and a milestone with no live lane is omitted from the set.
type MilestoneLive struct {
	MilestoneID string          `json:"milestone_id"`
	Lanes       []MilestoneLane `json:"lanes"`
}

// RunSummaryDelta is one entry of a run's plan-summary deltas list (PRD #362): how
// the proposed plan diverged from the original ask. Kind is a closed enum
// {added, changed, dropped} (validated-and-rejected on persist, Decision 6); Text is
// UNTRUSTED, model-authored display text a consumer writing it to a terminal must
// sanitize — the deltas are advisory and the human still reads the real plan.
type RunSummaryDelta struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// RunActivity is the server-derived "now" line for a run (PRD #1064 D3): the run's
// newest tool_use frame folded into a single {who, what} shape the board, run view,
// TUI and CLI all render. It is computed from the persisted run_messages, never
// stored — the rule lives in api/internal/runactivity, mirrored in TS by
// web/src/lib/runActivity.ts and pinned across the two by fixtures/run-activity.
//
// Agent is the acting lane's role (a subagent's role, "lead" for the orchestrator,
// or an Agent dispatch's subagent_type); AgentLabel its task description (the
// dispatch's description, empty for a bare lead frame). Tool is the tool name and
// Detail the tool's most identifying argument — the repo-relative file_path for a
// file tool, the description for Agent/Bash, empty otherwise, and NEVER a Bash
// command. AgentLabel and Detail are UNTRUSTED, model-authored display text; the
// server strips terminal-unsafe runes and caps them (200 runes) before they land
// here, and every renderer still applies its own terminal-safety fold. At is the
// frame's created_at and Seq its per-run seq (the deterministic tiebreak).
//
// AgentInstance is the acting subagent's dispatch/parent tool_use id (empty for the
// lead or a bare orchestrator frame); it is used to match a live lane and is COMPARED,
// never rendered, so it carries no display sanitization obligation (it rides raw like
// MilestoneLane.AgentInstance). omitempty because an empty instance is the "keep the
// global now-line" signal.
type RunActivity struct {
	Agent         string    `json:"agent"`
	AgentInstance string    `json:"agent_instance,omitempty"`
	AgentLabel    string    `json:"agent_label"`
	Tool          string    `json:"tool"`
	Detail        string    `json:"detail"`
	At            time.Time `json:"at"`
	Seq           int32     `json:"seq"`
}

// RunProgress is the progress estimate carried on RunDTO.Progress (PRD #2602).
// State is a closed set (percent, waiting, parked, queued, stalled, planning, none);
// a consumer treats an unknown value as none. Pct is set only when State is percent.
// MilestoneDone/Total count over the frozen milestone list; ActiveMilestoneID is the
// first frozen id in progress and not completed ("" when none). Phase is implement,
// review, validate, or "" and comes from the current_activity role.
type RunProgress struct {
	State             string `json:"state"`
	Pct               *int   `json:"pct"`
	MilestoneDone     int    `json:"milestone_done"`
	MilestoneTotal    int    `json:"milestone_total"`
	ActiveMilestoneID string `json:"active_milestone_id"`
	Phase             string `json:"phase"`
	// MaybeBlockedByRunID is set on GetRun only (never on a list read), only while the run
	// is awaiting_input: a live run of the same owner and repo that the open question
	// mentions as #<issue>. It is a hint from untrusted question text, not a recorded
	// dependency, and never names a run the owner could not see.
	MaybeBlockedByRunID *string `json:"maybe_blocked_by_run_id,omitempty"`
	// NowNote is set on GetRun only (never on a list read), only while State is percent, the
	// active milestone is non-empty and the effective now-summary setting of the RUN OWNER is
	// on (PRD #2603): the newest non-empty model-written note for that milestone. The text is
	// model-authored UNTRUSTED plain text, sanitised and capped at 120 runes on ingest and again
	// on read; a consumer renders it as plain text only.
	NowNote *ProgressNote `json:"now_note,omitempty"`
}

// ProgressNote is the model-written one-sentence "Now" summary on RunProgress.NowNote
// (PRD #2603): Text is at most 120 runes of plain text and At is when the worker posted it.
type ProgressNote struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// IsTerminalRunStatus reports whether a run status is one a run never leaves — the
// server's own terminal set (completed/failed/cancelled). It lives here, alongside
// the run-status wire shapes, so the handler and other server packages share ONE
// predicate rather than re-spelling the set (uzicli.IsTerminalRunStatus is the CLI's
// copy over a different, stream-oriented status set; the handler must not import the
// CLI package for it).
func IsTerminalRunStatus(status string) bool {
	switch status {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

// RunStatuses is the ordered set of every value the runs.status column accepts (the
// live runs_status_check constraint, migrations 00206/00207). Parity tests pin it to
// the migration and to the CLI's copies.
var RunStatuses = []string{
	"queued", "claimed", "running", "awaiting_approval", "awaiting_input",
	"awaiting_followup", "limit_wait", "pool_wait", "paused", "recovery_wait",
	"completed", "failed", "cancelled",
}

var runStatusSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(RunStatuses))
	for _, s := range RunStatuses {
		m[s] = struct{}{}
	}
	return m
}()

// IsRunStatus reports whether s is a member of RunStatuses.
func IsRunStatus(s string) bool {
	_, ok := runStatusSet[s]
	return ok
}

// CompletionDeferredDTO is one owner-deferred (out-of-scope) milestone on a revised completion
// contract (PRD #1227 M1, D2): the milestone id, the owner's reason, and the contract revision the
// deferral was recorded at. A milestone deferred in an earlier revision keeps its original
// reason/revision across later partial decisions.
type CompletionDeferredDTO struct {
	MilestoneID string `json:"milestone_id"`
	Reason      string `json:"reason"`
	Revision    int    `json:"revision"`
}

// CompletionAcceptedDTO is one owner-accepted unmet criterion on a revised completion contract (PRD
// #1227 M1, D3): the exact criterion id, its milestone id and text (copied from the contract's
// criteria[] entry), the owner's reason, and the revision the acceptance was recorded at.
type CompletionAcceptedDTO struct {
	ID          string `json:"id"`
	MilestoneID string `json:"milestone_id"`
	Text        string `json:"text"`
	Reason      string `json:"reason"`
	Revision    int    `json:"revision"`
}

// WorkerRecoveryEvidenceDTO is the historic exhaustion snapshot. Capture and
// checkpoint evidence records that observation, not current recovery availability.
type WorkerRecoveryEvidenceDTO struct {
	CheckpointTip        *string   `json:"checkpoint_tip"`
	AvailableCapture     bool      `json:"available_capture"`
	PublicationUncertain bool      `json:"publication_uncertain"`
	CaptureUncertain     bool      `json:"capture_uncertain"`
	CustodyUncertain     bool      `json:"custody_uncertain"`
	Unknown              bool      `json:"unknown"`
	RecordedAt           time.Time `json:"recorded_at"`
}

type WorkerRecoveryDTO struct {
	Episode               int64                      `json:"episode"`
	AutomaticRequeueLimit int                        `json:"automatic_requeue_limit"`
	EpisodeUsed           int32                      `json:"episode_used"`
	EpisodeRemaining      int                        `json:"episode_remaining"`
	Evidence              *WorkerRecoveryEvidenceDTO `json:"evidence"`
}

// MemoryHoldDTO is the owner's memory intervention allowance for a held episode.
// Max and Remaining are null when the frozen policy is absent or unsupported.
// This allowance is independent of WorkerRecoveryDTO's requeue budget.
type MemoryHoldDTO struct {
	Episode   int64  `json:"episode"`
	Used      int32  `json:"used"`
	Max       *int32 `json:"max"`
	Remaining *int32 `json:"remaining"`
}

// HarnessDecisionDTO is the creation-time harness comparison. Unknown usage stays
// null; measured zero is a value. Chosen is the run's stored harness.
type HarnessDecisionDTO struct {
	Preferred         string   `json:"preferred"`
	Chosen            string   `json:"chosen"`
	Reason            string   `json:"reason"`
	PreferredScore    *float64 `json:"preferred_score"`
	OtherScore        *float64 `json:"other_score"`
	PreferredMeasured *float64 `json:"preferred_measured"`
	OtherMeasured     *float64 `json:"other_measured"`
	PreferredHeld     bool     `json:"preferred_held"`
	OtherHeld         bool     `json:"other_held"`
	// Weekly resets of the compared accounts; null when unknown or not recorded.
	PreferredWeeklyResetAt *time.Time `json:"preferred_weekly_reset_at"`
	OtherWeeklyResetAt     *time.Time `json:"other_weekly_reset_at"`
}

// CreatedIssueDTO is a confirmed issue created by this scheduled prompt run.
// WebURL is empty when the stored repository URL cannot safely form a link.
type CreatedIssueDTO struct {
	IID int64 `json:"iid"`
	// IssueKey is the issue tracker key of IID on a linked repo, omitted otherwise (PRD #4173 M6).
	IssueKey string `json:"issue_key,omitempty"`
	Title    string `json:"title"`
	WebURL   string `json:"web_url"`
}

// InjectedEnvVarDTO names one run environment variable the run's current claim delivered
// (PRD #4416 M2): never a value, a hash or a version. Owner-only, detail read only.
type InjectedEnvVarDTO struct {
	Name   string `json:"name"`
	Scope  string `json:"scope"`
	Secret bool   `json:"secret"`
}

// RecoveryWaitFindingDTO is the one redacted finding record of an adoption-refusal park (issue
// #4918). Commit is the 12-character lowercase hex prefix of the commit the refusal names; the other
// members are present together (Detector, RuleID, Attribution) or absent together, a commit alone
// being a restricted root. Variable names a secret run environment variable (never a value) and
// More counts further findings beyond this one. No path is ever carried.
type RecoveryWaitFindingDTO struct {
	Commit      string  `json:"commit"`
	Detector    *string `json:"detector,omitempty"`
	RuleID      *string `json:"rule_id,omitempty"`
	Attribution *string `json:"attribution,omitempty"`
	Variable    *string `json:"variable,omitempty"`
	More        *int    `json:"more,omitempty"`
}

// RunDTO is the web view of a run; worker-internal session_id and last_seq are omitted.
type RunDTO struct {
	PolicyHold    *PolicyHoldDTO    `json:"policy_hold,omitempty"`
	CreatedIssues []CreatedIssueDTO `json:"created_issues,omitempty"`
	// Optional advisory cooldown for the assigned worker and current authorized origin.
	ForgeOriginCooldown *ForgeOriginCooldownDTO `json:"forge_origin_cooldown,omitempty"`
	// Detail-only detector provenance; never approval authority or summary polling data.
	CapabilityProvenance                           *CapabilityProvenance `json:"capability_provenance,omitempty"`
	CompletionPending                              *CompletionPendingDTO `json:"completion_pending,omitempty"`
	SemanticGate                                   *SemanticGateDTO      `json:"semantic_gate,omitempty"`
	SemanticDrift                                  *SemanticDriftDTO     `json:"semantic_drift,omitempty"`
	ResetStateDigest                               string                `json:"reset_state_digest,omitempty"`
	MilestoneReconciliations                       []json.RawMessage     `json:"milestone_reconciliations,omitempty"`
	MilestoneReconciliationsNextBeforeGateRevision *int64                `json:"milestone_reconciliations_next_before_gate_revision,omitempty"`
	WorkerRecovery                                 *WorkerRecoveryDTO    `json:"worker_recovery,omitempty"`
	MemoryHold                                     *MemoryHoldDTO        `json:"memory_hold,omitempty"`
	// InjectedEnv lists the run environment variables the current claim generation delivered:
	// names, scope and the secret flag. Detail read, run owner only; never on the worker DTO.
	InjectedEnv []InjectedEnvVarDTO `json:"injected_env,omitempty"`
	// WeeklyLimit is the owner-only weekly-limit block (PRD #4123); absent unless the run's vendor
	// credential is in a weekly-limit park.
	WeeklyLimit *WeeklyLimitDTO `json:"weekly_limit,omitempty"`

	ID string `json:"id"`
	// RepoID is null for a chat run (PRD #39): a chat has no repo. Non-null for
	// issue/ci_fix runs.
	RepoID *string `json:"repo_id"`
	// RepoPath is display context on the detail read, empty when the repo is unavailable.
	RepoPath string `json:"repo_path"`
	// ForgeType is the run's forge ("gitlab"|"forgejo"|"github"), so the web picks the
	// per-run MR/PR noun and reference sigil (PRD #65 D2). "" on the worker/create
	// DTO paths, which never render the MR affordance in a browser; set on the
	// list/detail reads (ListRuns/AdminListRuns/GetRun) from the run's connection.
	ForgeType string `json:"forge_type"`
	// Kind is issue|ci_fix|chat|judge|self_improve|prompt|task|mr_rework. IssueIID is
	// null for the issue-less kinds (ci_fix, chat, judge, prompt, task, mr_rework) and
	// set for the issue-shaped kinds (issue, self_improve); the ci_fix fields below carry
	// pipeline context, chat carries Title, and a task (uzi handoff) carries
	// Branch/BaseBranch/OpenMr set at create.
	Kind     string `json:"kind"`
	IssueIID *int64 `json:"issue_iid"`
	// IssueKey is the issue tracker key ("ABC-12") of IssueIID on a repo linked to an issue
	// tracker (PRD #4173 M6): omitted for an unlinked repo and for a run with no issue.
	IssueKey          string `json:"issue_key,omitempty"`
	ContinuedIssueIID *int64 `json:"continued_issue_iid"`
	IssueTitle        string `json:"issue_title"`
	IssueDescription  string `json:"issue_description"`
	// Harness is the run's ACTUAL execution harness (PRD #1429 M1 / D2), the stored
	// runs.harness — a closed enum, "claude" | "codex". Always on the wire (the column is NOT
	// NULL DEFAULT 'claude', so store.Run.Harness is a plain string): a pre-feature run and
	// every current run read "claude". The web renders Claude visually unmarked and Codex
	// explicit; the model/effort vocabulary keys on it. A client must render an unrecognised
	// value honestly — the API is deployed separately and a newer server can ship a harness
	// this client has not heard of.
	Harness string `json:"harness"`
	// HarnessDecision is private to the run owner; null for legacy and foreign reads.
	HarnessDecision *HarnessDecisionDTO `json:"harness_decision"`
	// HasPRDLink is server-computed PRD presence for the runs view (PRD #764),
	// derived label-independently from the run's snapshotted issue description via
	// the same detector the board card uses (forgesvc.HasPRDLink). False for
	// issue-less run kinds (chat/ci_fix/etc.) whose description carries no prds link.
	HasPRDLink bool `json:"has_prd_link"`
	// Title is the chat conversation's display title (PRD #39), null for
	// issue/ci_fix runs. ResumeOfRunID points a Continue chat at the ended chat it
	// resumes (Decision 11), null otherwise.
	Title          *string `json:"title"`
	ResumeOfRunID  *string `json:"resume_of_run_id"`
	Status         string  `json:"status"`
	RequeueCount   int32   `json:"requeue_count"`
	IterationCount int32   `json:"iteration_count"`
	// IsPlanning is a server-computed display predicate (issue #321): true only while a
	// run is in its pre-approval PLANNING turn (status running, iteration_count 0, no
	// persisted plan yet; chat/judge excluded). Derived, not stored — no new column or
	// status value. A pre-feature api pod omits it; absent reads as not-planning.
	IsPlanning bool `json:"is_planning"`
	// IsRevising is a server-computed display predicate (issues #750, #2760): true when the
	// run's latest plan-ish message ({plan, plan_revising}) is a plan_revising, i.e. a revise
	// re-plan is in flight. Meaningful only while status == "awaiting_approval" (a revise
	// leaves runs.status there). Set by the handlers' applyRevising, which also re-derives
	// Progress; false from the pure runToDTO. A pre-feature api pod omits it; absent is false.
	IsRevising bool `json:"is_revising"`
	// Progress is the server-derived progress estimate (PRD #2602): a percent from the
	// frozen milestone list, or a state flag when a percent would mislead. null for a
	// terminal run. Derived in runToDTO (runprogress.Derive) and re-derived by the handlers'
	// applyRevising once is_revising is known, never stored; Phase is filled only where
	// current_activity is. A pre-feature api pod omits it.
	Progress                  *RunProgress `json:"progress"`
	AutoApprove               bool         `json:"auto_approve"`
	AutoApproveBlockedReasons []string     `json:"auto_approve_blocked_reasons"`
	IssueInputReason          *string      `json:"issue_input_reason"`
	CodeCrossCheckRequired    bool         `json:"code_cross_check_required"`
	// PlanCrossCheckRequired is the run's snapshot of the owner's plan cross-check
	// setting at creation. It remains true after the approval gate is decided.
	PlanCrossCheckRequired bool `json:"plan_cross_check_required"`
	// PlanCrossCheckGated (PRD #3708) is the run's snapshot of "checked before the human plan
	// gate": the owner consented, the run is not auto-approved, and the plan is agent-written.
	// An older api omits it, and clients then render nothing for it.
	PlanCrossCheckGated      bool    `json:"plan_cross_check_gated,omitempty"`
	PlanCrossCheckGateReason *string `json:"plan_cross_check_gate_reason"`
	// CrossCheckActive reports the currently live plan or advisory code cross-check.
	// GetRun and the run lists compute it with the same live semantics and closed
	// vocabulary: "plan", "code", or null. Other RunDTO responses leave it null.
	CrossCheckActive *string `json:"cross_check_active"`
	// PlanCrossCheckDiffRefusal is the planning-diff refusal sub-code. It is set only
	// while PlanCrossCheckGateReason is planning_diff_refused; otherwise nil.
	PlanCrossCheckDiffRefusal *string `json:"plan_cross_check_diff_refusal"`
	// Detail-only, populated only for the authenticated owner; omitted on other surfaces.
	PlanCrossCheckSummary *PlanCrossCheckSummaryDTO `json:"plan_cross_check_summary,omitempty"`
	// CodeCrossCheckSummary is detail-only, populated only for the authenticated owner on the
	// single-run read; omitted on every other surface.
	CodeCrossCheckSummary *CodeCrossCheck `json:"code_cross_check_summary,omitempty"`
	// TriggerSource records what/how/who started the run (issue #857): one of
	// manual, autopilot, schedule, self_improve, ci_fix, mr_rework, chat, task,
	// task_review, then_fix, judge, judge_rerun, resume, cross_check. Always set (NOT NULL column,
	// DEFAULT 'manual'); historical rows carry a best-effort backfilled value.
	TriggerSource string `json:"trigger_source"`
	// Milestones is the run's FROZEN, human-approved milestone list (PRD #122 M1),
	// decoded from runs.milestones_frozen. A nil slice marshals to JSON null, which is
	// the back-compat contract: a run with no milestones (every pre-feature run, and
	// every run that never proposed a list) reads null and the web keeps rendering
	// today's plain badge. Populated only where the store is in reach (the run reads);
	// nil on the create/worker DTO paths. The pre-approval CANDIDATE list is never
	// exposed here — only the frozen list is served.
	Milestones []Milestone `json:"milestones"`
	// MilestonesCandidate is the run's PRE-APPROVAL candidate milestone list (PRD #122 M3),
	// decoded from runs.milestones_candidate. It is read-only and additive — the same
	// {id,title} objects as Milestones, but the breakdown the worker PROPOSED, before a
	// human approved it. A nil slice marshals to JSON null; the web renders it ONLY at the
	// plan gate (status awaiting_approval), so the human approves the proposed breakdown,
	// and ignores it everywhere else — a frozen run reads its approved list off Milestones.
	// The titles are UNTRUSTED display text a consumer writing them to a terminal must
	// sanitize, the same obligation Milestones and RepoAgent.Description carry. Populated
	// wherever the store row is decoded through the shared runToDTO — the browser run reads
	// AND the worker's own awaiting_approval report echo (which serialises the candidate the
	// worker just submitted back to it); nil on the create DTO path, which has no store row.
	MilestonesCandidate []Milestone `json:"milestones_candidate"`
	// MilestonesCompleted and MilestonesInProgress are the run's live progress (PRD #122
	// M2), decoded from runs.milestones_completed / _in_progress: arrays of frozen
	// milestone IDS (not {id,title} objects — the titles live on Milestones above; these
	// reference into it). completed is the server-unioned monotone done set; in_progress
	// the latest-reported snapshot. A nil slice marshals to JSON null — the back-compat
	// contract, so a run whose lead never reported progress reads null and the web derives
	// nothing. Populated only on the run reads (where the store is in reach); nil on the
	// create/worker DTO paths.
	MilestonesCompleted  []string `json:"milestones_completed"`
	MilestonesInProgress []string `json:"milestones_in_progress"`
	// MilestonesAgents is the validated per-in-progress-milestone agent attribution (PRD
	// #1224, Decision 6/8): the subset of the lead's declaration whose ids survived
	// membership + in-progress validation. Nil ⇒ JSON null ⇒ no effective attribution (every
	// pre-feature run and every run the lead did not attribute), which every renderer treats
	// as "render exactly as today" (Decision 8). Each entry's id is also a member of
	// MilestonesInProgress; renderers re-filter against the live set as defense in depth.
	MilestonesAgents []MilestoneAgent `json:"milestones_agents"`
	// MilestonesLive is the server-derived per-in-progress-milestone LIVE LANES (PRD #1353):
	// for each in-progress milestone, the subagents working it right now, folded from their
	// newest tool_use frames and back-joined to the lead's Agent dispatch by agent_instance.
	// Server-authoritative and web-consumed, NEVER client-re-derived (D2/D8); populated ONLY
	// on the run DETAIL read (GetRun) for a non-terminal run, and null on list/board and every
	// terminal run (D9 — the board/list stay a single now-line). Nil ⇒ JSON null ⇒ render
	// exactly as today (D5). Additive to MilestonesAgents.
	MilestonesLive []MilestoneLive `json:"milestones_live"`
	// BudgetMaxIterations and BudgetWallSeconds are the run's EFFECTIVE budget (PRD #122
	// M2, Decision 5/5b), derived server-side from the frozen milestone count at freeze
	// and persisted. Each is null when the run is on the GLOBAL default (a 0/1-milestone
	// run, byte-for-byte today). This is load-bearing on the state-report ack, not just
	// display: the worker reads these off the {run: RunDTO} response to learn its scaled
	// turn ceiling and wall clock mid-run.
	BudgetMaxIterations *int `json:"budget_max_iterations"`
	BudgetWallSeconds   *int `json:"budget_wall_seconds"`
	// BudgetExtensionSeconds is the owner-granted wall-clock extension (PRD #1189 M1) added ON
	// TOP of the frozen budget; 0 for a run that was never extended. BudgetExtensionCapSeconds
	// is the effective admin PER-REQUEST maximum (run_extension_cap_seconds; one Extend may add at
	// most this; the cumulative extension is not capped by it; 0 = extending disabled), served
	// here so the Extend chooser and the CLI need no separate settings call. Both are always
	// present (a non-pointer int): 0 is a meaningful value, not "unknown".
	BudgetExtensionSeconds    int `json:"budget_extension_seconds"`
	BudgetExtensionCapSeconds int `json:"budget_extension_cap_seconds"`
	// BudgetFinalizeSeconds is the one-time finalize allowance the Stop action grants a wall-parked
	// milestone issue run (PRD #1497 M1, D9): 1800 once granted, else 0. It lives OUTSIDE
	// budget_extension_seconds (so the owner extension cap never sees it) and is the third term of
	// budget_total_seconds. Always present (a plain int; 0 is meaningful, like the extension fields).
	BudgetFinalizeSeconds int `json:"budget_finalize_seconds"`
	// BudgetTotalSeconds is the run's total wall-clock budget: COALESCE(budget_wall_seconds,
	// RUN_TIMEOUT) + budget_extension_seconds, computed server-side so a client never has to
	// know RUN_TIMEOUT. Null for a kind/state that never times out (not running, chat/judge,
	// interactive, or no started_at) — the same predicate RunDeadline uses. BudgetUsedSeconds
	// is the ACTIVE time in the CURRENT budget leg (end - started_at - budget_paused_seconds,
	// clamped at 0), the paused-aware "used" the header measures against the budget, NOT raw
	// wall elapsed and NOT total working time: started_at resets on limit/recovery/pool
	// resumes (see first_started_at for the never-reset start). end is
	// status_since for a paused run, finished_at for a terminal run that has one (issue #2004:
	// so a finished run's figure no longer drifts), else now; null when the run never started. A new SPA against an
	// older api sees these undefined and falls back to plain elapsed (rollout-skew safe).
	BudgetTotalSeconds *int `json:"budget_total_seconds"`
	BudgetUsedSeconds  *int `json:"budget_used_seconds"`
	// ScopeCeiling is the operator scope ceiling (PRD #634 M2): the count of milestones the
	// run may complete over the immutable frozen list; NULL = unbounded. Like the budget
	// fields it rides the running-report ACK and the claim payload (both built by runToDTO),
	// so the worker honors it at the loop top and across a re-claim.
	ScopeCeiling *int `json:"scope_ceiling"`
	// PauseRequested is the SERVER-DECIDED pause boundary (PRD #1190 M1, Decision 4): true when
	// the worker holding this run should park at its next boundary. It rides the running-report
	// ACK exactly like ScopeCeiling (a worker-facing field, NOT owner-gated), and the boundary
	// rule (pause_mode='now', or 'milestone' once the in-flight milestone completed) lives in
	// ONE place (runToDTO's pauseRequestedRule). false whenever no pause is pending.
	PauseRequested bool `json:"pause_requested"`
	// CompletionBudgetExhausted is the SERVER-DECIDED served `budget_exhausted` steer (PRD #1226
	// M4, D3): true when the server has stamped runs.completion_budget_exhausted_at, telling a
	// LIVE post-attempt worker holding this run that its wall budget is exhausted and it should
	// enter the completion hold. Like PauseRequested it is a worker-facing ACK boolean (NOT
	// owner-gated) that rides the running-report ACK — the SAME delivery pause_requested uses — so
	// the worker reads it off {run: RunDTO}. Computed as run.CompletionBudgetExhaustedAt.Valid;
	// false whenever the column is NULL (the un-served state, cleared when the worker enters the
	// hold via SetRunCompletionHold so a stale ACK cannot re-arm it).
	CompletionBudgetExhausted bool `json:"completion_budget_exhausted"`
	// PauseRequestedAt / PauseMode / PauseAfterCount describe a PENDING pause request on a
	// still-running run (PRD #1190 M1): a flag, not a status (Decision 3). All null when no
	// pause is pending. They carry an owner's intent, so they ride only the owner/admin RunDTO
	// (GetRun, own-scoped ListRuns, admin AdminListRuns) — never the cross-user board card
	// (latestRunDTO carries only the status). pause_after_count is len(milestones_completed) at
	// request time (the count the milestone mode waits to exceed).
	PauseRequestedAt *time.Time `json:"pause_requested_at"`
	PauseMode        *string    `json:"pause_mode"`
	PauseAfterCount  *int       `json:"pause_after_count"`
	// CheckpointTipAt is when the run's branch tip was last checkpoint-published (PRD #1190 M1),
	// null before the first publish. Not owner-gated — it is just a timestamp — and it drives the
	// "work since the last checkpoint (Nm ago)" a `now` pause discards.
	CheckpointTipAt *time.Time `json:"checkpoint_tip_at"`
	// The HONEST-STATE completion fields (PRD #1226 M5, D8) — the wire contract the web + CLI
	// render the completion-interlock states from. CompletionInterlock is the discriminator:
	// true iff run.CompletionContractVersion is non-null (this run runs the structural
	// completion protocol). A NON-interlocked run (legacy, rollout off, Codex or seeded) carries every
	// field below at its inert default (0/[]/null/"") and renders exactly as today. All are
	// always on the wire.
	CompletionInterlock bool `json:"completion_interlock"`
	// CompletionAttempts is how many structural completion attempts this run has recorded
	// (int(run.CompletionAttempts)); 0 for a run that never attempted and every non-interlocked run.
	CompletionAttempts int `json:"completion_attempts"`
	// CompletionUnmet is the bounded still-unmet milestone-id list from the run's LATEST
	// completion attempt, decoded from runs.latest_completion_attempt.unmet. A STABLE array,
	// NEVER null: it is `[]` when there is no attempt or none are unmet, so a consumer reads a
	// length without a null guard. The ids are server-validated milestone ids (safe keys, not
	// free text), but a consumer writing them to a terminal still sanitizes at render — the same
	// obligation Milestones carries.
	CompletionUnmet []string `json:"completion_unmet"`
	// HoldReason is why a paused run is HELD (mapped from run.HoldReason): 'completion_blocked'
	// for a completion hold (PRD #1226), 'budget_exhausted' for a wall-clock park (PRD #1497),
	// 'iteration_budget_exhausted' for an iteration park (Resume/Cancel; Extend adds time only),
	// 'credential_disabled' while a credential the run needs is disabled (PRD #1732 D14),
	// 'credentials_reset' while a run created before an account reset waits for a new credential (PRD #3989),
	// 'provider_destination_not_allowed' / 'provider_binding_stale' while a provider-bound run's next claim was
	// refused (PRD #4320: the operator no longer allows its URL, which re-queues by itself once allowed again;
	// or its provider or key changed after creation, which is final; Resume is refused for both),
	// 'provider_not_granted' while an issue, task or chat run bound to an organization-funded key lost its grant
	// (PRD #4540: never auto-promoted; the owner Resumes once an admin restores access, or cancels),
	// 'credential_switch_settling' while the worker is still finishing its own operations on a run whose
	// token switch could not be proven settled (Resume is refused until it finishes; Cancel works),
	// 'credential_switch_unsettled' once it finished them, processes not proven stopped (Resume is open) (issue
	// #3181), and null otherwise (not held, or an owner pause). Read-only surfacing of the column.
	HoldReason *string `json:"hold_reason"`
	// HoldContext is the D8 provider-context string a completion hold states: the constant
	// "unavailable(same_worker_only)" when the run is in a completion hold (HoldReason ==
	// 'completion_blocked'), else null. It exists so the UI/CLI state the hold's durability
	// HONESTLY — the hold is same-worker-only and MUST NOT be rendered as cross-worker durable.
	// Server-computed, not stored.
	HoldContext *string `json:"hold_context"`
	// WorkerName is the display name of the run's worker (PRD #1497 M1), null when the run has no
	// worker (unclaimed, or a server-side wall park that nulled worker_id on resume). Run detail
	// previously exposed only worker_id; the wall-park panel names the worker, so the DTO carries it
	// alongside. Non-sensitive display field, always on the wire (null when absent).
	WorkerName *string `json:"worker_name"`
	// CanStopAtWall is the SERVER-DERIVED gate for the Stop action on a wall park (PRD #1497 M1):
	// true iff the run is in a 'budget_exhausted' hold on a milestone ISSUE run with at least one
	// completed milestone AND the finalize allowance is unused (budget_finalize_seconds == 0). The
	// client shows Stop only when this is true; false for every other run. Always on the wire.
	CanStopAtWall bool `json:"can_stop_at_wall"`
	// CanStopAtProviderHold is the SERVER-DERIVED gate for the Stop action on a provider hold (PRD
	// #1733): true iff the run is paused with hold_reason 'provider_unavailable' on a milestone
	// ISSUE run with at least one completed milestone. Stop is the existing two-step (a scope
	// ceiling, then the owner's resume), so the client shows it only when this is true and explains
	// why it is unavailable otherwise. Always on the wire; false for every other run.
	CanStopAtProviderHold bool `json:"can_stop_at_provider_hold"`
	// CompletionPhase is the SERVER-COMPUTED derived completion label (one of "checking" |
	// "reworking" | "blocked" | ""): the SINGLE field the web and CLI both render D8's three
	// states from ("Checking completion" / "Reworking unmet milestones" / "Completion blocked"),
	// so the two surfaces cannot disagree. Computed in ONE place (completionPhaseRule, runs_dto.go),
	// the pause_requested precedent; "" for a non-interlocked run and any run not in one of the
	// three live states. Always on the wire.
	CompletionPhase string `json:"completion_phase"`
	// The OWNER-DECISION contract projection (PRD #1227 M1) — contract-derived, no extra DB read
	// (runToDTO decodes the run's frozen completion_contract via workersvc.CompletionScopeView).
	// CompletionRevision is the run's current contract_revision (int(run.ContractRevision.Int32)
	// when frozen, else null): it bumps by 1 on each partial/accept decision. CompletionDeferred is
	// the owner-deferred (out-of-scope) milestones from a `partial` decision; CompletionAccepted is
	// the owner-accepted unmet criteria from an `accept` decision. Both are STABLE arrays, NEVER
	// null — `[]` when the run has no such decision or is not interlocked (the completion_unmet
	// convention), so a consumer reads a length without a null guard. All three always on the wire.
	CompletionRevision *int                    `json:"completion_revision"`
	CompletionDeferred []CompletionDeferredDTO `json:"completion_deferred"`
	CompletionAccepted []CompletionAcceptedDTO `json:"completion_accepted"`
	WorkerID           *string                 `json:"worker_id"`
	Branch             *string                 `json:"branch"`
	// BaseBranch and OpenMr are the task/handoff columns (PRD #400), meaningful only
	// for a kind='task' run. BaseBranch is the source ref the task branched from (null
	// when it inherited the caller's local HEAD, and on every non-task run); OpenMr is
	// whether the worker opens an MR at the end (false by default and for every
	// non-task run — a plain handoff produces commits on the branch, not an MR).
	// For a handoff created without --base (issue #403 F3), BaseBranch is the resolved
	// SEED COMMIT sha (the local HEAD the CLI pushed as the branch tip), which the
	// auto-review uses as its diff base so it covers only the worker's commits, not the
	// user's own seeded HEAD.
	BaseBranch *string `json:"base_branch"`
	OpenMr     bool    `json:"open_mr"`
	// Interactive marks a long-lived, conversational task run (PRD #517 M1): the worker
	// keeps it alive (parking in awaiting_followup) after signal_done rather than
	// terminating. Set at create from --interactive; false by default and for every
	// non-task run. Always on the wire, like OpenMr above.
	Interactive bool `json:"interactive"`
	// DispatchedAt is when the CLI stamped a task run's dispatch gate (PRD #400
	// Decision 6) — the moment it became claimable, after its uzi/task/<id> branch was
	// seeded. Null on every non-task run and on a task run not yet dispatched. Mapped
	// like ClaimedAt (a nullable timestamp), read-only.
	DispatchedAt *time.Time `json:"dispatched_at"`
	MrIID        *int64     `json:"mr_iid"`
	// MrWebURL is the forge-supplied MR/PR web URL persisted by the worker at MR
	// creation (PRD #65 D8), null on runs created before it landed. The web renders
	// it directly through isHttpsUrl and falls back to a forge-aware URL
	// reconstruction for those null rows; it is preferred as the forge's own canonical URL.
	MrWebURL *string `json:"mr_web_url"`
	// BranchHasActiveRun and BranchHasOpenMr are server-computed `uzi handoff rm` preconditions
	// (issue #403 F1/F6), stamped ONLY on the owner/admin GetRun detail read for a kind='task'
	// run — false on every non-task run, on the list/create/worker DTO paths, and on a
	// pre-feature api pod. A handoff's original task, its auto-review and its --then-fix fix run
	// all share one uzi/task/<id> branch, so the CLI keys `rm` on these BRANCH-wide facts, not
	// the passed run's own row: BranchHasActiveRun is true while ANY run on the branch is
	// non-terminal (rm would race a live push); BranchHasOpenMr is true when the branch's owning
	// task opened an MR (rm exempt — the MR needs its source branch). Always on the wire (bool).
	BranchHasActiveRun bool `json:"branch_has_active_run"`
	BranchHasOpenMr    bool `json:"branch_has_open_mr"`
	// IssueWebURL is the forge-supplied issue web URL (PRD #411), nil for issue-less
	// runs or when the issue is no longer cached; rendered through isHttpsUrl on the web.
	IssueWebURL *string `json:"issue_web_url"`
	// MrState is the last merge-request state the PRD #24 watcher observed for
	// mr_iid (opened|closed|merged|locked), null when never observed. Display-only
	// and best-effort (PRD #33 Decision 1): the chip treats merged/closed distinctly
	// and everything else as the plain open chip. Frozen per run — a superseded
	// run's value can be stale, so freshness is scoped to the board card in the UI.
	MrState       *string `json:"mr_state"`
	FailureReason *string `json:"failure_reason"`
	// StopKind is the server-stamped stop signal (PRD #33, widened by #108 M5 and #517 M4):
	// "cancelled" or "plan_rejected" for a deliberate HUMAN stop, "auto_stopped" when
	// the SERVER stopped a run whose updates could not be saved, "stopped" for a graceful
	// `uzi run stop` of an interactive task run, null for every other run. It — not the
	// failure_reason text — is what clients read.
	//
	// Later values widen this set: "scope_capped" (PRD #634) and "scope_reduced" (PRD #1227)
	// are completed-status scope dispositions, and "branch_moved" (issue #1117) is a
	// cancelled-status disposition for mr_rework or ci_fix when a concurrent branch
	// advance is proven. Detection may precede a wire push rejection; further publication
	// stops, but a lost push response means the candidate may already have been published.
	//
	// A "stopped" run's happy path lands `completed` (the worker finalizes — push + MR iff
	// open_mr — and reports completed); on the edge where that finalize throws (or a
	// cancel-then-stop let the cancel win) the worker reports `failed` and the server routes
	// it to `cancelled`, never `agent_failure` and never judged. So a "stopped" stop_kind
	// rides a `completed` or a `cancelled` run, not a `failed` one.
	//
	// Consumers must NOT treat the three alike, and the web's isStoppedRun is the
	// worked example: it styles the two human kinds calm/neutral because a deliberate
	// stop is not breakage, and deliberately leaves "auto_stopped" looking like the
	// breakage it is. `uzi run get` renders it as its own STOP_KIND row for the same
	// reason — on the live-poller half the worker overwrites failure_reason with its
	// own "run cancelled", so this field is the ONLY thing that distinguishes an
	// auto-stop from a user cancel.
	StopKind *string `json:"stop_kind"`
	// StopReason carries an optional operator free-text cancel reason (PRD #503 M3,
	// issue #525) or server-composed bounded diagnostics, such as a proven concurrent
	// branch advance's cause and superseding tip. Null when no reason is recorded.
	// Treated as free text like FailureReason, not like the StopKind enum.
	StopReason *string `json:"stop_reason"`
	// Run health (PRD #47). This DTO is owner-scoped (ListRuns owner-only,
	// AdminListRuns admin-only, GetRun owner/admin), so health_reason rides
	// unconditionally here, matching failure_reason — the owner-gating that the shared
	// board applies is unnecessary. Health is the flag enum; HealthSince (when it was
	// raised) drives the run-view "stuck for Xm".
	Health       string     `json:"health"`
	HealthReason *string    `json:"health_reason"`
	HealthSince  *time.Time `json:"health_since"`
	// DeadlineAt is the server-computed wall-clock deadline a running run will be
	// stopped at (PRD #1170 D9): started_at + COALESCE(budget_wall_seconds, RUN_TIMEOUT)
	// + budget_paused_seconds. Null when the run has no wall deadline (not running, a
	// chat/judge/interactive run, or no started_at). The near-timeout badge counts down
	// to it; the reason string stays static, so nothing stored ever ages (D4).
	DeadlineAt *time.Time `json:"deadline_at"`
	// QueueReason is maintenance, weekly_reserve (PRD #3522), codex_rate_limit, or
	// codex_overload while a queued run is held; absent otherwise. Precedence is in that
	// order. The handler overlays this at read time from ListRunAdmissionQueueReasons on
	// owner-authorized reads.
	QueueReason *string `json:"queue_reason,omitempty"`
	// ReserveHoldReason (PRD #3522) is the visible weekly-usage-reserve reason ("weekly usage
	// reserve: 72% >= 70%" or "weekly usage reserve: weekly usage unknown") while this QUEUED run is
	// held because the credential it would spend reads at or above the owner's threshold, or
	// cannot be read. Absent otherwise; runToDTO fills it only while status is "queued".
	ReserveHoldReason *string `json:"reserve_hold_reason,omitempty"`
	// ReserveExemptUntil (PRD #3522 M4a) is when the owner's manual resume of a weekly-reserve pause
	// stops exempting this run from the reserve (the next observed 7-day reset, or seven days after
	// the resume when no reset time was known). Absent when no exemption is in force; it clears early
	// when the reset is observed sooner.
	ReserveExemptUntil *time.Time `json:"reserve_exempt_until,omitempty"`
	// Read-time account admission details; absent when unrestricted.
	AccountCooldownClass      *AccountCooldownClass `json:"account_cooldown_class,omitempty"`
	AccountCooldownEligibleAt *time.Time            `json:"account_cooldown_eligible_at,omitempty"`
	CodexAdmissionClass       *string               `json:"codex_admission_class,omitempty"`
	CodexAdmissionEligibleAt  *time.Time            `json:"codex_admission_eligible_at,omitempty"`
	PlanMd                    *string               `json:"plan_md"`
	// PlanSource is where plan_md came from (PRD #209): "agent" for a normal run whose
	// worker wrote the plan at the gate, "seeded" for a run created WITH a user-authored
	// plan that skips planning + the approval gate. NOT NULL DEFAULT 'agent' in the DB
	// (store.Run.PlanSource is a plain string), so it is always on the wire and never a
	// pointer — a pre-feature run reads "agent". The SPA's SeededPlanPanel keys on it to
	// surface a seeded run's plan, which the approval UI would otherwise never render.
	PlanSource string `json:"plan_source"`
	// GateRevision is the run's current plan-gate revision (PRD #1795 M1): the monotonic
	// per-run number the server allocated when it published the gate whose plan_md this DTO
	// carries. A client that shows the plan sends it back as expected_gate_revision; the
	// server then writes the verdict only while the run still shows that revision and
	// otherwise answers 409 gate_revision_mismatch (PRD #1795 M2). Omitted (0) for a run that
	// never published a gate under an api that allocates (pre-migration gates, chat, judge).
	GateRevision int64 `json:"gate_revision,omitempty"`
	// Plain-English run summaries (PRD #362), all null until the worker generates and
	// posts them (and null forever on any generation failure — summaries are advisory
	// and never block a run). SummaryIntent ("what this run will implement") lands early
	// in `running`; SummaryPlan ("what the proposed plan will do") + SummaryDeltas (how
	// the plan diverged from the ask) land at the plan gate. SummaryDeltas is
	// tolerated-with-fallback on READ (Decision 6): a malformed stored value renders as
	// nil ("no deltas"), never a crash — runToDTO logs and drops it. A nil slice
	// marshals to JSON null, the back-compat contract for every pre-feature run. The
	// delta Text is UNTRUSTED display text (see RunSummaryDelta).
	SummaryIntent *string           `json:"summary_intent"`
	SummaryPlan   *string           `json:"summary_plan"`
	SummaryDeltas []RunSummaryDelta `json:"summary_deltas"`
	// PRD #1798: the published plain-English description of the run's PR (the version whose
	// region is on the forge) and the PR's last description-write outcome. Set only by the
	// GetRun detail read, best-effort (the list path and a lookup error leave both null); null
	// for a run with no PR or no acknowledged write. The fields are api-sanitized, untrusted
	// display text.
	PrDescription        *RunPrDescriptionDTO `json:"pr_description"`
	PrDescriptionOutcome *string              `json:"pr_description_outcome"`
	// Job is the kind='job' block of the run detail (PRD #1908 D-D): the job type, its inputs
	// (name and byte size, never the content), who requested it and the stored result. Present
	// ONLY on the single-run detail read (GetRun) of a job run, under the same owner-or-admin
	// authorization as the rest of the run; omitted for every other kind and on list reads.
	Job *RunJobDTO `json:"job,omitempty"`
	// ci_fix context (PRD #6), all null for an issue run: the failing ref, the
	// failing pipeline's web URL (from the frozen snapshot), and the fix verdict
	// (verified|fix_failed|not_code|null-while-unverified).
	PipelineRef    *string `json:"pipeline_ref"`
	PipelineWebURL *string `json:"pipeline_web_url"`
	FixVerdict     *string `json:"fix_verdict"`
	// ReportOnly marks a completed run that intentionally opened NO merge request
	// (issue #279): its deliverable was a report/command-output/verification result,
	// not a code change. False for a normal MR completion and every pre-feature run
	// (the column is NOT NULL DEFAULT false). ReportMd is the lead's persisted findings
	// summary, already scrubbed server-side; nil unless report_only.
	ReportOnly bool    `json:"report_only"`
	ReportMd   *string `json:"report_md"`
	// PreservedPatch is the agent's diff preserved on a workflow_scope_missing `failed`
	// run (PRD #377 M1): the branch touched .github/workflows/** the bot PAT cannot push,
	// so the work is surfaced here for a human to land instead of being discarded. Null on
	// every other run (the column is nullable, set only on that failed path).
	PreservedPatch *string `json:"preserved_patch"`
	// FailOrigin is a read-only surfacing of runs.fail_origin (already coerced and
	// allowlisted server-side at write time, see workersvc.CoerceFailOrigin), so a
	// diagnosis can key on a stable typed field instead of matching a forge's free-text
	// rejection message. Null when the run never set one.
	FailOrigin *string `json:"fail_origin"`
	// LandingState is a server-derived, read-only secondary presentation bucket (issue #1418)
	// for a failed run whose committed work is human-landable: "needs_landing" when fail_origin
	// is in the human-landable set AND an available recovery capture or a preserved_patch exists,
	// "unrecoverable" when the origin is in that set but neither exists, "none" (default) otherwise.
	// Derived by workersvc.DeriveLandingState; a worker cannot report it.
	LandingState string `json:"landing_state"`
	// The failed-run checkpoint salvage fields (PRD #1867 M4): a read-only surfacing of the
	// run's run_salvage row, the bounded archive copy of its last published checkpoint at
	// refs/uzi-salvage/<run-id>. All five are null when the run has no salvage row, and they
	// are populated ONLY on the single-run detail read (GetRun) of a failed run; list reads
	// leave them null. landing_state is independent of them. SalvageState is the row's state
	// (pending, promoted, unavailable, refused, failed, skipped_secret, expired, disabled).
	// SalvageRef is refs/uzi-salvage/<run-id>, set only while the state is promoted (the
	// salvage copy exists and has not expired). SalvageTip is the checkpoint commit the copy
	// is (or would be) pinned at, SalvageExpiresAt when the copy is removed (null until one
	// exists), SalvageLastError the bounded (<=512), server-scrubbed last broker error.
	// The branch checkpoint ref is never surfaced here: its retention is #1810's, not salvage's.
	SalvageState     *string    `json:"salvage_state"`
	SalvageRef       *string    `json:"salvage_ref"`
	SalvageTip       *string    `json:"salvage_tip"`
	SalvageExpiresAt *time.Time `json:"salvage_expires_at"`
	SalvageLastError *string    `json:"salvage_last_error"`
	// PrdDonePath is the repo-relative path the run declared it moved a PRD to when it
	// archived a completed PRD (e.g. prds/done/72-x.md), null for a run that moved none.
	// Read-only surfacing of the runs.prd_done_path column so the issue's PRD link can be
	// reconciled after the run's merge request lands.
	PrdDonePath *string `json:"prd_done_path"`
	// PrdPatchSettledAt is when the PRD-link patch lifecycle settled (patched, no-match,
	// MR closed unmerged, or superseded); null while the patch is still pending — which,
	// with prd_done_path set, is the "declared a move, not yet reconciled" state.
	PrdPatchSettledAt *time.Time `json:"prd_patch_settled_at"`
	ClaimedAt         *time.Time `json:"claimed_at"`
	StartedAt         *time.Time `json:"started_at"`
	// FirstStartedAt is when the run FIRST reached running (runs.first_started_at, issue
	// #2004). Unlike started_at (the budget/timeout anchor, reset by the resume paths that grant
	// a fresh wall) no writer ever resets it, so it is the display anchor for the
	// whole-run duration. Null until the run first starts.
	FirstStartedAt *time.Time `json:"first_started_at"`
	// ClaimGeneration is the run's CURRENT claim generation (runs.claim_generation, migration
	// 00223): the counter a worker claim bumps, so it names the attempt whose output is "current".
	// Read-only. A cross-check run's activity markers and summaries carry the generation of the
	// claim that produced them, so a client compares them against this value to tell the current
	// attempt's capture from an earlier one. The server always sends it (0 before the first
	// claim); the pointer exists so a client can tell a server that predates the field (null or
	// absent) from a real 0, and report the capture provenance as unknown rather than guessing.
	ClaimGeneration *int64     `json:"claim_generation"`
	FinishedAt      *time.Time `json:"finished_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	// StatusSince is when the run entered its CURRENT status (runs.status_since, stamped
	// only by the statements that assign runs.status). The column is backfilled and NOT
	// NULL (migration 00163_run_status_since.sql), so a current server always sends a
	// timestamp; the pointer is null only defensively, and an older server omits the key.
	// Clients fall back to updated_at when it is absent or null. updated_at keeps its
	// "row changed at all" meaning, which drifts on unrelated writes. Distinct from
	// pause_requested_at, which is a PENDING pause request, not the pause-entry instant.
	StatusSince *time.Time `json:"status_since"`
	// Per-run agent selection (PRD #37). RepoAgents is the roster the worker
	// detected in the clone's .claude/agents/ or .codex/agents/: null when no worker ever reported
	// (a pre-feature run), `[]` when detection ran and found none. The plan gate
	// distinguishes those two — an inert repo card vs. a live one — so do not
	// collapse them. AgentSource/AgentExclusions stay null until a selection is
	// made, at the gate or by an autopilot run's self-resolved default.
	//
	// The names and descriptions here are REPO-SUPPLIED text. The gate panel
	// renders them as plain JSX, never through <Markdown>: an attacker-authored
	// description must not put a clickable link inside an approval dialog.
	RepoAgents                []RepoAgent `json:"repo_agents"`
	RepoAgentSourceCommit     *string     `json:"repo_agent_source_commit"`
	AgentSource               *string     `json:"agent_source"`
	AgentExclusions           []string    `json:"agent_exclusions"`
	AgentSourceRequested      *string     `json:"agent_source_requested"`
	AgentSourceRequestedBasis *string     `json:"agent_source_requested_basis"`
	PlanAgentSource           *string     `json:"plan_agent_source"`
	// OwnAgents is the OWN-source subagent roster (name + description) the run's
	// owner would run: exactly what ListClaimAgentTemplates delivers to a claim,
	// minus the lead. It is the single source of truth the plan-gate "My agent
	// templates" picker reads, so an excludable chip always matches what the
	// approve validator accepts and the count is exact (PRD #37 M4-fix). Populated
	// only on the run-detail read (GetRun), where the store is in reach; null (a Go
	// nil slice) on the list/create/worker DTOs, which never drive the picker.
	OwnAgents []RepoAgent `json:"own_agents"`
	// Which Anthropic credential this run's claim actually spent (PRD #111 M1) —
	// the answer to "which account paid for this run?", which run_usage alone could
	// never give. Both null for a run claimed before the feature landed, and for a
	// run that has not been claimed yet.
	//
	// The two are NOT redundant and they go null independently. The label is a
	// SNAPSHOT taken at claim time, so it survives the token being renamed or
	// deleted; the id is live and goes null (ON DELETE SET NULL, migration 00086)
	// when the token is deleted. So `id == null, label != null` is the normal state
	// of a historical run whose credential is gone — render the label, and treat the
	// id as a link target only when present.
	//
	// The label is USER-SUPPLIED text, so any consumer writing it to a terminal must
	// sanitize; the CLI routes it through cellText and the web through
	// lib/sanitizeLabel for exactly this.
	//
	// This used to say "validateSecretLabel permits Unicode Cf, including bidi
	// overrides". PRD #111 M2 made that false: the validator now rejects Cf on write.
	// The obligation is unchanged, because the validator governs writes and not
	// history — labels stored before it landed are never re-validated, and nothing
	// re-validates on read.
	//
	// This DTO is owner-or-admin scoped throughout (ListRuns owner-only,
	// AdminListRuns admin-only, GetRun owner-or-admin), which is why the label rides
	// unconditionally here as failure_reason does. The SHARED board is a different
	// struct with a different rule — a token label names another user's billing
	// account, so it must not reach latestRunDTO without that struct's IsMine gate.
	AnthropicSecretID    *string `json:"anthropic_secret_id"`
	AnthropicSecretLabel *string `json:"anthropic_secret_label"`
	// ProviderID / ProviderName name the custom model provider the run is bound to (PRD #4320).
	// ProviderID is the run's bound provider id (a run carries no foreign key to the provider,
	// so it outlives a deleted provider); null for a run on the vendor's own API. ProviderName is
	// the provider's CURRENT name, resolved under the run's owner. A null ProviderName means a
	// vendor run (ProviderID also null) OR that the name was not resolved for this response
	// (provider deleted, lookup failed, or a mutation response that does not resolve names), so
	// a client must not read null-name-with-id as "deleted". The name is USER-AUTHORED text:
	// render it as plain text (the CLI through cellText/renderer.Plain, the web escaped).
	// Owner-or-admin scoped like the Anthropic label above; never added to the shared board DTO.
	ProviderID     *string `json:"provider_id"`
	ProviderName   *string `json:"provider_name"`
	ProviderChoice *string `json:"provider_choice,omitempty"`
	// AnthropicSelectReason is the MODE that named that credential, and it is why
	// the label alone was never enough (PRD #111 M5, D20). An auto pick and a default
	// fallback can name the SAME token, so "which account paid" and "why that account"
	// are different questions — and PRD #104's compatibility path creates a row
	// labelled literally `default`, so the label is not even a reliable hint.
	//
	// One of ten server-generated values (autoselect.Reason, closed by migration
	// 00089's CHECK as widened by 00233): default, pinned, judge, auto, best_of_pool,
	// pool_empty, pool_stale, open_failed, run_pinned, run_default.
	// run_pinned/run_default are the per-run credential override reasons (PRD #1247).
	// Null for a run claimed before M1.
	//
	// A CLOSED SERVER ENUM, not free text: it describes the OWNER'S OWN configuration
	// and can carry no cross-tenant content, which is why it rides this DTO under the
	// owner-or-admin scoping already in force rather than needing a gate of its own.
	//
	// Clients must render an UNRECOGNISED value honestly rather than dropping or
	// guessing at it — the API is deployed separately, so a newer server can ship a
	// ninth reason this client has never heard of.
	AnthropicSelectReason *string `json:"anthropic_select_reason"`
	// AnthropicHeadroomPct is the measured headroom of an AUTO pick, in percentage
	// points, and null on every other lane because nothing measured them.
	//
	// The RAW min(100-five, 100-seven) — deliberately not the in-flight-penalised
	// rank the selector actually ordered on. The raw number is the one a user can see
	// in their own meters; the rank is an internal ordering key that appears nowhere
	// else in the product and moves when somebody else's run starts.
	//
	// It is also null on D14's retry, where the pick would not open and the fallback
	// was spent: the reading described the credential that FAILED, and attaching it to
	// the one that succeeded would attribute a measurement to a token nothing measured.
	//
	// Derived from the owner's own gauge rows, so it carries no cross-tenant content
	// either; an admin reading it is consistent with the admin rate-limits view.
	AnthropicHeadroomPct *int `json:"anthropic_headroom_pct"`
	// Usage is the run's rolled-up token/cost totals (PRD #40), present only when the
	// run has usage rows — null for a pre-feature run so the UI shows nothing rather
	// than a fabricated 0. Populated on the list (ListRuns) and detail (GetRun) reads;
	// nil on the create/worker DTO paths, which never render usage.
	//
	// Since PRD #111 M1 it can finally be read TOGETHER with the two fields above:
	// what a run cost, and which credential it cost it against.
	Usage *UsageDTO `json:"usage,omitempty"`
	// UsageEstimatedTail is the ESTIMATED usage of an interrupted Claude session's uncovered
	// tail (issue #2014, ADR-2014), shown apart from the metered Usage above and never added to
	// it. Present only when the run has recorded usage legs or a tail state (nil otherwise, so a
	// pre-feature run and every run on an old worker omit it); filled on the single-run detail
	// read (GetRun) only.
	UsageEstimatedTail *UsageTailDTO `json:"usage_estimated_tail,omitempty"`
	// Provider usage-limit park (PRDs #35/#2360). With waiting enabled and budget
	// available, a recognized Claude or Codex subscription usage window parks at
	// "limit_wait" and resumes after the reset or bounded fallback.
	//
	// WaitOnLimit is the run's waiting preference (default on), resolved at creation
	// from the owner's default or an explicit override. It is on the DTO rather than inferred from the status
	// because it is meaningful BEFORE any park — it is what a "will retry on limit"
	// affordance renders, and what a per-run toggle reads back.
	WaitOnLimit bool `json:"wait_on_limit"`
	// MrReworkEnabled is the run's per-run MR-rework override (PRD #841 M1), tri-state:
	// null = inherit the owner default, true/false = explicit override. Unlike
	// WaitOnLimit (a resolved bool snapshotted at creation), this is nullable and read
	// LIVE — the candidate query resolves COALESCE(run, owner) IS NOT FALSE — so null on
	// the wire means "no per-run opinion", which the web renders as the effective
	// inherited value. It is what the per-run checkbox / `uzi run mr-rework` read back.
	MrReworkEnabled *bool `json:"mr_rework_enabled"`
	// CiAutofixEnabled is the run's per-run CI-autofix override (issue #4617), tri-state like
	// MrReworkEnabled: null = inherit the owner default, true/false = explicit override. It is
	// read LIVE, so null on the wire means "no per-run opinion".
	CiAutofixEnabled *bool `json:"ci_autofix_enabled"`
	// MrReworkAutoCycles and MrReworkAutoCap are the OWNER-ONLY view of the automatic
	// rework loop guard (PRD #1202 D11), so the owner can see WHY the watcher stopped and
	// decide whether to rework on demand. MrReworkAutoCycles is the ledger's attempt_count
	// (automatic cycles spent, 0 when no row); MrReworkAutoCap is the live admin cap. Both
	// are nullable and populated ONLY on the run-detail read (GetRun), and only when the
	// viewer is the run's OWNER (GetRun reads through GetRunForViewer, so an admin sees any
	// run — an owner-only field needs the explicit check), the run is a completed
	// issue/prompt/self_improve run, and its MR is open; null otherwise (a non-owner, the
	// wrong kind, or a non-open MR), so the pair leaks nothing about another user's MR.
	// runToDTO stays pure — these are enriched in the GetRun caller.
	MrReworkAutoCycles *int `json:"mr_rework_auto_cycles"`
	MrReworkAutoCap    *int `json:"mr_rework_auto_cap"`
	// LimitResetsAt is when the exhausted window reopens, as REPORTED by the worker
	// off the SDK frame. RetryNotBefore is when the server will actually promote the
	// run back to queued.
	//
	// The two are separate fields because they are separate facts and they routinely
	// differ: RetryNotBefore carries jitter, is bounded by RUN_LIMIT_MAX_PARK, is
	// cross-checked against the owner's own rate-limit gauge, and is pool-aware — a
	// user with a second credential that still has headroom is promoted early, so
	// RetryNotBefore can be far EARLIER than LimitResetsAt. Render the countdown off
	// RetryNotBefore (that is when work resumes) and LimitResetsAt only as context.
	// Both null for a run that has never parked.
	//
	// "Bounded by", not "clamped to", and the distinction is user-visible: PRD #35
	// Decision 4 says a computed stamp beyond RUN_LIMIT_MAX_PARK FAILS the run with a
	// clear reason rather than being pulled back to the ceiling. So a client will never
	// see a RetryNotBefore sitting exactly at now+RUN_LIMIT_MAX_PARK as the result of a
	// clamp — that run is `failed`, not parked. (Corrected 2026-07-27: this comment
	// said "clamped", which would have a client render a wait that never happens.)
	LimitResetsAt  *time.Time `json:"limit_resets_at"`
	RetryNotBefore *time.Time `json:"retry_not_before"`
	// LimitWaitCount is how many times this run has parked, capped server-side by
	// RUN_LIMIT_MAX_WAITS. 0 for a run that has never parked.
	//
	// The CAP is deliberately NOT on this DTO: it is one server constant, and
	// repeating it on every row of a list response is the wrong shape. Render
	// "attempt N"; if the denominator is wanted, it belongs on /api/me.
	LimitWaitCount int32 `json:"limit_wait_count"`
	// RateLimitType is which window rejected the run ("five_hour", "seven_day", …),
	// already allowlisted against the SDK union server-side with anything
	// unrecognised coerced to "unknown" — so it is a safe enum by the time it is
	// here, never worker free text. Null for a run that has never parked.
	//
	// Clients must still render an unrecognised value honestly rather than dropping
	// it: the vocabulary is the SDK's and a newer server can ship a member this
	// client has not heard of. Same rule as AnthropicSelectReason above.
	RateLimitType *string `json:"rate_limit_type"`
	// RecoveryWaitCause is the TYPED cause of a 'recovery_wait' park (PRD #1392 M1). Null is
	// the LEGACY/untyped park — the empty-turn park writes NULL (D9), so a client must render
	// null as the generic "waiting to retry" wording, NOT as any particular cause. Today the
	// non-null values are "forge_unreachable" (the forge could not be reached: at clone or fetch, during publication, or, for a started run, by the api's guardrail read at claim, issue #4689),
	// "codex_account_unavailable" (PRD #1590, held on its Codex account) and "vault_locked"
	// (issue #1766, the owner's vault is locked; the run resumes at its next retry once the
	// vault is unlocked) and "data_volume_full" (PRD #1809 M5, the worker's data volume was full
	// or about to fill; timed retries become owner holds with NULL retry at the cap, see DiskParkCount);
	// "provider_outage" is active: a typed provider-transient retry park (PRD #1733).
	// "anthropic_spend_limit" (issue #3767) is an owner-held hold: the Anthropic API refused for a
	// spend limit or (issue #4426) an exhausted prepaid credit balance. It never retries on a timer;
	// raise the limit (or top up credit) and Resume, switch token with set-token, or Cancel.
	// "worker_requeue_exhausted" and "worker_memory_pressure" require owner action.
	// "retained_recovery_exhausted" can be timed or owner-held; see RecoveryRetryNotBefore.
	// "retained_recovery_adoption_failed" is an integrity hold: retained adoption or a
	// predecessor remediation record refused source use (in the remediation case the agent did
	// not start and nothing was adopted or touched). Since issue #3644 it also marks an
	// independent restore refused before any source effect because this release does not
	// support the predecessor (an attempt-less canonical-path predecessor, a plain predecessor met
	// by a hosted worker, or one with no boundary record), when the route's earlier checks
	// pass: no adoption was attempted, no adoption_failed blocker was persisted and no
	// quiescence was proven. Local work and custody are preserved, and
	// only the owner can Resume or Cancel, without automatic retry.
	// "retained_continuation_unwitnessed" is a claimed-never-started park whose retained custody
	// continuation was never witnessed starting: the claim is released, retained work and custody
	// are preserved, and only the owner can Resume or Cancel, without automatic retry.
	// "empty_turn" remains reserved. Clients render an unrecognised value
	// honestly (a newer server may ship a cause this client has not heard of), the same rule
	// as RateLimitType.
	RecoveryWaitCause *string `json:"recovery_wait_cause"`
	// RecoveryWaitDetail is the closed-set sub-cause of a retained_recovery_adoption_failed park
	// (issue #4177): "secret_remediation_active" (retrying unchanged cannot help; Resume is
	// refused with a 409), "remediation_proof_unknown" (a retry may help), or
	// "source_end_declined" (Resume requires a different nonempty worker registration). The server sets it
	// only when status is recovery_wait, the cause is retained_recovery_adoption_failed and the
	// stored value is in that set; it is omitted otherwise. Absent means unclassified and only
	// selects the generic text; it never permits anything new. Clients render only a known value
	// and never print the raw string.
	RecoveryWaitDetail *string `json:"recovery_wait_detail,omitempty"`
	// RecoveryWaitReason and RecoveryWaitFinding are the diagnostics-only evidence of an
	// adoption-refusal park (issue #4918): which proof stopped adoption and, for the three active
	// classes, one redacted finding record. Single-run read, run owner only; never on a list, a
	// summary, the Slack card or the worker DTO. Shown only while the run is parked at
	// retained_recovery_adoption_failed with recovery_wait_detail "secret_remediation_active" or
	// "remediation_proof_unknown", for the park episode the worker reported, and only when the reason
	// pairs with that detail. Never a path. Nothing is decided from them: a client renders a known
	// value, ignores an unknown one, and never prints a raw string.
	RecoveryWaitReason  *string                 `json:"recovery_wait_reason,omitempty"`
	RecoveryWaitFinding *RecoveryWaitFindingDTO `json:"recovery_wait_finding,omitempty"`
	// RecoveryWaitPhase (issue #1324) says which part of the run the 'recovery_wait' park
	// interrupted. "publication" is a forge outage met while publishing: the run keeps its
	// publication intent and resumes publication only. Null for every other park (the pre-clone
	// forge park included). Clients render an unrecognised value honestly.
	RecoveryWaitPhase *string `json:"recovery_wait_phase"`
	// Publication park diagnostics (issue #1324), set only while the run holds an active
	// publication intent and omitted otherwise. WaitStartedAt is when the current owner episode's
	// wait began (the clock the limit is measured from; absent between episodes), WaitLimitSeconds
	// is RUN_PROVIDER_PARK_MAX_DURATION (absent when the hold is disabled), HoldReason is the
	// reason of an owner hold ("publication_retry_exhausted", "publication_custodian_unavailable",
	// ...), FirstWaitAt/ParkTotal are lifetime diagnostics and Episode counts owner resumes.
	PublicationWaitStartedAt    *time.Time            `json:"publication_wait_started_at,omitempty"`
	PublicationWaitLimitSeconds *int                  `json:"publication_wait_limit_seconds,omitempty"`
	PublicationHoldReason       *string               `json:"publication_hold_reason,omitempty"`
	PublicationFirstWaitAt      *time.Time            `json:"publication_first_wait_at,omitempty"`
	PublicationParkTotal        *int                  `json:"publication_park_total,omitempty"`
	PublicationEpisode          *int                  `json:"publication_episode,omitempty"`
	PublicationIntent           *PublicationIntentDTO `json:"publication_intent,omitempty"`
	// CodexAccountAction is what a run held on its Codex subscription account needs next
	// (PRD #1590 D6). It is non-null only for a 'recovery_wait' run whose RecoveryWaitCause is
	// "codex_account_unavailable", and is derived at read time from the run's frozen binding
	// plus its alias and account rows; it is never persisted. Values:
	//   - "reconciling": the account is quarantined but recovering on its own (recovery
	//     material at its current generation, or a live lease);
	//   - "relogin_required": the owner must log in again (also the fallback for any state
	//     the next promoter tick will end, e.g. a deleted alias or a changed binding);
	//   - "verifying_login": a new login is being verified;
	//   - "resuming": the account is usable again and the run resumes on the next sweep tick.
	// Null on a read whose derivation failed (best effort). Clients render an unrecognised
	// value honestly, the same rule as RecoveryWaitCause. It is a closed enum and carries no
	// account label or identity; the label travels only in CodexSecretLabel.
	CodexAccountAction *string `json:"codex_account_action"`
	// CodexSecretID is the run's bound alias ID. Deleting the alias nulls this FK while
	// retaining the snapshotted label, so consumers can mark the alias as deleted.
	CodexSecretID *string `json:"codex_secret_id"`
	// CodexSecretLabel is the run's snapshotted Codex alias label, available on every
	// owner-or-admin run read regardless of status or CodexAccountAction. It is never
	// read from the current alias row. The shared board has a separate DTO and does not
	// expose credential labels. Null when the snapshot is empty.
	//
	// The label is USER-SUPPLIED text, so terminal consumers must sanitize it as they
	// do AnthropicSecretLabel.
	CodexSecretLabel *string `json:"codex_secret_label"`
	// CodexSelectReason is why the run's Codex alias was chosen (issue #3719): one of the
	// server-generated codexselect.Reason values (default, pool_empty, auto, best_of_pool,
	// pool_stale, pool_exhausted). A CLOSED SERVER ENUM describing the owner's own
	// configuration, so it rides under the same owner-or-admin scoping as CodexSecretLabel.
	// Null for a run created before auto-selection and for a non-Codex run. Clients must
	// render an UNRECOGNISED value honestly: the API deploys separately from its clients.
	CodexSelectReason *string `json:"codex_select_reason"`
	// RecoveryRetryNotBefore is the earliest scheduled recovery promotion time, not
	// a promise of immediate execution. It is separate from the usage-limit RetryNotBefore.
	// Null means no scheduled recovery retry, including an owner-held codex_idle_stall
	// or retained_recovery_exhausted or capped data_volume_full park, and every
	// anthropic_spend_limit hold. An omitted key in a partial client read means
	// timing is unknown; consult RecoveryRetryNotBeforePresent before inferring a hold.
	// retained_continuation_unwitnessed is likewise always owner-held.
	// retained_recovery_adoption_failed is always owner-held, even if a malformed
	// response supplies a retry timestamp; the cause never schedules a timer.
	RecoveryRetryNotBefore *time.Time `json:"recovery_retry_not_before"`
	// RecoveryRetryNotBeforePresent records JSON key presence for partial client reads.
	// It never changes the wire representation.
	RecoveryRetryNotBeforePresent bool `json:"-"`
	// ForgeParkCount is how many times this run has forge-parked in its lifetime (PRD #1392
	// M1), the FORGE-ONLY counter the cap decides on — distinct from the backoff-shaping
	// recovery_wait_count. 0 for a run that has never forge-parked (including every empty-turn
	// park, which never touches it, SC5). Rendered as the "N" in "N of MAX".
	ForgeParkCount int `json:"forge_park_count"`
	// ForgeParkMax is the EFFECTIVE forge-park cap (RUN_FORGE_UNREACHABLE_MAX_PARKS),
	// server-computed from config and surfaced so the pill can render "N of MAX". 0 means
	// UNLIMITED (the cap is disabled) — render it as "unlimited", never as a real ceiling of
	// zero. It is one server constant, but unlike LimitWaitCount's cap it IS on the row because
	// the forge wording ("N of MAX") needs the denominator inline.
	ForgeParkMax int `json:"forge_park_max"`
	// DiskParkCount is how many COUNTED 'data_volume_full' parks this run has taken in its
	// lifetime (PRD #1809 M5, D6), the DISK-ONLY counter the UZI_RUN_DISK_PARK_MAX cap decides
	// on — distinct from ForgeParkCount and from the backoff-shaping recovery_wait_count. A
	// preventive disk park (the worker stopped the run before its volume filled) does not count.
	// Exhaustion holds for owner Resume with NULL retry time; the count stays saturated.
	// 0 for a run that has never taken a counted disk park.
	DiskParkCount int `json:"disk_park_count"`
	// ProviderParkCount is how many typed 'provider_outage' recovery parks are in this run's open
	// provider-park streak (PRD #1733), 0 when no streak is open. The streak is bounded in elapsed
	// time by RUN_PROVIDER_PARK_MAX_DURATION; past it the next provider park holds the run as
	// paused/'provider_unavailable' instead. Distinct from the backoff-shaping recovery_wait_count.
	// An owner resume, early promote or credential switch resets it; the streak also restarts when
	// the parking flight completed productive turns.
	ProviderParkCount int `json:"provider_park_count"`
	// ProviderParkStreakStartedAt is when the open provider-park streak began; null when none is
	// open. A provider hold stays displayed with its count and start until the owner resumes it.
	ProviderParkStreakStartedAt *time.Time `json:"provider_park_streak_started_at"`
	// CheckpointContainsLatest is the worker's report, on the run's latest park, of whether the
	// checkpoint that park published contains the run's latest committed work (PRD #1809 M6, D8).
	// false means it does not (the recovery pin or the fetch-back failed): the worker keeps the
	// latest work under its custody hold. Absent when not reported (older worker, no checkpoint
	// published on that park, or a server-side park, which never carries a report). It is cleared
	// when the run is claimed again or reports running (ClaimRun, SetRunRunning), so it only ever
	// describes the park that reported it; clients show it only while the run is parked.
	// Display-only.
	CheckpointContainsLatest *bool `json:"checkpoint_contains_latest,omitempty"`
	// HomeBytes / CacheBytes are the run's HOME size on its CURRENT worker (runs.worker_id) and, of
	// that, the rebuildable caches (PRD #1809 M6, D8), from that worker's run_disk heartbeat report
	// measured (sampled_at) within the last 25 minutes. Another worker's report is never
	// substituted, so a run with no current worker, or whose worker has not reported it recently,
	// has them absent. SINGLE-RUN READ ONLY: set by GET /api/runs/{id} and absent on every list
	// row (no per-row size lookup on a list). DiskTruncated means the worker's size walk was cut
	// short, so both sizes are lower bounds. Display-only.
	HomeBytes     *int64 `json:"home_bytes,omitempty"`
	CacheBytes    *int64 `json:"cache_bytes,omitempty"`
	DiskTruncated bool   `json:"disk_truncated,omitempty"`
	// LeadConfig is the lead agent's configured and runtime-reported model and effort (PRD #3244).
	// SINGLE-RUN READ ONLY, best-effort: set by GET /api/runs/{id} for lead-lane runs (leadcfg.LeadLane)
	// and absent on every list row and on runs that have no lead agent. Display-only.
	LeadConfig *RunLeadConfigDTO `json:"lead_config,omitempty"`
	// Model is the model frozen onto the run at create time, either chosen when the run was started
	// (ModelSource run_override, PRD #3250) or pinned by the schedule that created it (schedule_pin,
	// PRD #300): nil means the run inherits the owner's per-user Worker default at claim. Surfaced
	// read-only so the run's model is confirmable.
	Model *string `json:"model"`
	// Effort is the reasoning effort chosen when the run was started (PRD #3250), frozen at create:
	// nil means the claim-time setting applies.
	Effort *string `json:"effort"`
	// ModelSource names the writer of Model: run_override or schedule_pin; nil when Model is nil and for
	// a legacy row an older binary wrote (display treats a model with no source as schedule_pin).
	ModelSource *string `json:"model_source"`
	// EffortSource names the writer of Effort: run_override; nil when Effort is nil.
	EffortSource *string `json:"effort_source"`
	// OverrideSubagentModel is the "apply model also to agents" flag frozen onto the run
	// at fire time by the schedule that created it (PRD #305): true means the run's model
	// was applied to every subagent (overriding pins), false is today's default. Surfaced
	// read-only so a scheduled run's fleet-wide model choice is confirmable.
	OverrideSubagentModel bool `json:"override_subagent_model"`
	// Priority is the run's DISPLAY priority class (PRD #320 D8), a non-empty enum in
	// {normal, background, expedited, restored}, computed by the ONE SQL function
	// fn_run_priority_class from the same demotion predicate ClaimRun's ORDER BY ranks
	// by — so the pill and the claim order can never disagree. NOT omitempty: it is
	// always a real value (never ""), so a client reads it unconditionally. `background`
	// is a demoted judge/self_improve run still yielding; `restored` the same run past
	// RUN_BACKGROUND_GRACE (fails open to normal rank); `expedited` a manual bump;
	// `normal` everything else. runToDTO takes it as an explicit param and stays pure —
	// no now()/config reaches into the mapper (D8).
	Priority string `json:"priority"`
	// The run's inferred/hinted scheduling requirements (PRD #84): RequiredCapabilities is
	// the claim-gating capability set (M2 repo hint UNION-merged with M4 plan-time
	// inference), RequiredTools the DISPLAY-ONLY provisionable toolchain families (M4 4b),
	// and SizeClass the clamped s/m/l estimate (M4 4b). All three are surfaced RAW so the
	// web/CLI (4d) derive the readiness/mismatch display from them plus the worker caps they
	// already fetch — there is deliberately no server-computed "capability_block" field; the
	// authoritative enforcement is the 409 the approval gate returns. Capability/tool slices
	// are non-nil ([] over null) via capsOrEmpty; SizeClass is "" for a run whose plan-time
	// inference never set it (the column is NOT NULL DEFAULT '').
	RequiredCapabilities []string `json:"required_capabilities"`
	// Frozen repo inference policy; declared requirements still win on overlap.
	IgnoredInferredCapabilities []string `json:"ignored_inferred_capabilities"`
	RequiredTools               []string `json:"required_tools"`
	SizeClass                   string   `json:"size_class"`
	// PlanChangedFiles is the git-status list surfaced at the approval gate (PRD #212).
	// [] (never omitempty) like required_tools: a pre-#212 run's NULL column and a clean
	// plan turn both map to []; renderers show the section only when non-empty.
	PlanChangedFiles []string `json:"plan_changed_files"`
	// CurrentActivity is the server-derived "now" line (PRD #1064 D3): the run's
	// newest tool_use frame folded via runactivity.Latest. null for a terminal run (a
	// finished run has no "now") and for a run with no tool_use frame — the back-compat
	// contract, so a pre-feature run and a run that never ran a tool both read null and
	// every surface renders exactly as today. Populated in runToDTO's callers (the GET
	// path and both list builders) from a batched per-page lookup, not in runToDTO
	// itself, which stays a pure function of its row.
	CurrentActivity *RunActivity `json:"current_activity"`
	// Per-run Anthropic credential override + attribution journal (PRD #1247 M1). All
	// three are back-compat by construction: a run with no override reads
	// credential_override == null and credential_switch == null, and a run claimed before
	// M1 (or never claimed) reads credential_epochs == [].
	//
	// CredentialOverride is the run's per-run token choice: null = inherit the worker
	// binding (today's behaviour), else {mode, label}. Mode is one of pinned/auto/default;
	// Label is the snapshotted token name for a pinned override (null for auto/default,
	// or when the token was deleted). Populated from the run row + an owner-scoped label
	// lookup in the DTO builder's enrichment path.
	CredentialOverride *CredentialOverrideDTO `json:"credential_override"`
	// CredentialSwitch is the state of a pending held-state switch (PRD #1247, D14):
	// null (none pending) | "requested" (stamped, not yet released) | "released"
	// (released, awaiting reclaim). Distinct from CredentialOverride, which is the choice;
	// this is the in-flight transition. Always null in M1 (nothing stamps it until M4/M5).
	CredentialSwitch *string `json:"credential_switch"`
	// CredentialEpochs is the applied-switch history (D7): one entry per claim, oldest
	// generation first, each naming the token that claim spent and why. Never omitempty —
	// [] over null — so a client reads it unconditionally. Populated from
	// run_credential_epochs in the DTO builder's enrichment path.
	CredentialEpochs []CredentialEpochDTO `json:"credential_epochs"`
	// OutcomePending is set (PRD #1391 M3, D13) when the run's OWNING worker holds a
	// finished terminal outcome its api could not land — a terminal journal the api
	// permanently refused — so the owner can see the held outcome and resolve it with a
	// discarding cancel. null (today's contract) for every run with no held outcome, which
	// is every run until a worker reports a blocked terminal journal. It is NON-PURE
	// telemetry (the outbox tracker, not the run row), so it is overlaid in the GetRun
	// enrichment path, never in the pure runToDTO builder, and only for the single-run
	// detail read — the list/board never carries it. Reason is one of a CLOSED enum
	// (completion_permit_mismatch | gap_unrecoverable | reserve_exhausted), filtered
	// server-side so untrusted worker text can never reach the client.
	OutcomePending *OutcomePendingDTO `json:"outcome_pending"`
}

// OutcomePendingDTO describes retained delivery evidence on the run's worker.
// Worker-reported permanent terminal reasons are restricted to completion_permit_mismatch,
// gap_unrecoverable and reserve_exhausted (PRD #1391 M3, D13). The API separately derives
// codex_policy_hold_pending from bounded policy delivery facts belonging to the current
// worker; this transient reason does not confirm a server-applied hold or terminal outcome.
// Arbitrary worker reason text is never forwarded. Clients tolerate newer reason values.
type OutcomePendingDTO struct {
	Reason string `json:"reason"`
}

// CredentialOverrideDTO is a run's or schedule's per-run credential override (PRD #1247
// M1): the mode the owner chose and, for a pinned override, the token label. It is the
// null-when-absent shape on both RunDTO and ScheduleDTO.
type CredentialOverrideDTO struct {
	// Mode is one of "pinned" | "auto" | "default" (migration 00233's CHECK). A client
	// must render an unrecognised value honestly — the API is deployed separately.
	Mode string `json:"mode"`
	// Label is the token name for a pinned override, snapshotted for readability after a
	// rename/delete; null for auto/default or when no label is resolvable.
	Label *string `json:"label"`
}

// CredentialEpochDTO is one claim's credential attribution (PRD #1247 M1, D7): the
// generation, the token it spent (secret_id + label + select_reason, all null-tolerant so a
// deleted token's history stays readable), and when it was applied. ClaimGeneration is int64
// — every generation on the wire is int64, mirroring runs.claim_generation.
//
// SecretID is the STABLE switch key: a label can be renamed and reused after a delete, so a
// consumer deciding whether the token actually changed keys on secret_id, not the label.
// Nullable — the FK nulls it when the token is deleted, exactly as RunDTO.AnthropicSecretID
// does, so a historical epoch legitimately carries a label with no id. Owner-or-admin scoped
// like the rest of this DTO, so exposing the per-epoch id here is consistent with that field.
//
// Issue #4201 adds the in-generation epochs an in-place token switch opens. Ordinal is 0 for the
// claim's base epoch (one per generation) and n >= 1 for the nth switch applied inside that
// generation; a consumer orders epochs by (claim_generation, ordinal). MessageSeq is the seq of the
// run's credential_switch message for an applied switch (null for a base epoch). Usage is the
// epoch's own spend, computed by telescoping the run's usage legs, and is omitted when the run has
// recorded none.
type CredentialEpochDTO struct {
	CodexAuthMode         *string                  `json:"codex_auth_mode,omitempty"`
	CodexMaterialRevision *int64                   `json:"codex_material_revision,omitempty"`
	CodexAccountKey       *string                  `json:"codex_account_key,omitempty"`
	CodexAccountID        *string                  `json:"codex_account_id,omitempty"`
	CodexClaimEpoch       *int64                   `json:"codex_claim_epoch,omitempty"`
	ClaimGeneration       int64                    `json:"claim_generation"`
	Ordinal               int32                    `json:"ordinal"`
	SecretID              *string                  `json:"secret_id"`
	Label                 *string                  `json:"label"`
	SelectReason          *string                  `json:"select_reason"`
	AppliedAt             time.Time                `json:"applied_at"`
	MessageSeq            *int32                   `json:"message_seq,omitempty"`
	Usage                 *CredentialEpochUsageDTO `json:"usage,omitempty"`
}

// CredentialEpochUsageDTO is one credential epoch's spend (issue #4201). The fields mean what the
// run's usage totals mean (tokens by kind, cost in USD), restricted to the legs the epoch opened.
type CredentialEpochUsageDTO struct {
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CostUSD             float64 `json:"cost_usd"`
}

// RunSummaryItemDTO is the compact run row served by GET /api/runs?view=summary and
// GET /api/admin/runs?view=summary (issue #2661): every RunListItemDTO key EXCEPT the four
// heavy detail fields plan_md, repo_agents, issue_description and preserved_patch. Polling
// clients (the TUI, the web Runs index) re-fetch the whole list every few seconds and render
// none of those four, so the default list shipped megabytes of detail text per poll.
//
// It is deliberately a flat struct that lists every field explicitly, never an embedding of
// RunDTO: a future RunDTO detail field then does NOT silently ride the summary and re-inflate
// polling. TestRunSummaryItemDTOKeys fails until the new field is placed on purpose, and
// RunSummaryOf is the one place that copies the fields. Json tags and Go types match the
// RunDTO / RunListItemDTO source fields exactly; the nested value types are reused. There is
// exactly one worker_name here, the list-level one (RunListItemDTO.WorkerName).
type RunSummaryItemDTO struct {
	PolicyHold     *PolicyHoldDTO     `json:"policy_hold,omitempty"`
	WorkerRecovery *WorkerRecoveryDTO `json:"worker_recovery,omitempty"`
	MemoryHold     *MemoryHoldDTO     `json:"memory_hold,omitempty"`
	// Optional advisory cooldown for the assigned worker and current authorized origin.
	ForgeOriginCooldown *ForgeOriginCooldownDTO `json:"forge_origin_cooldown,omitempty"`
	// WeeklyLimit is the compact owner-only weekly-limit projection (PRD #4123).
	WeeklyLimit *WeeklyLimitSummaryDTO `json:"weekly_limit,omitempty"`

	ID string `json:"id"`
	// RepoID is null for a chat run (PRD #39): a chat has no repo. Non-null for
	// issue/ci_fix runs.
	RepoID *string `json:"repo_id"`
	// ForgeType is the run's forge ("gitlab"|"forgejo"|"github"), so the web picks the
	// per-run MR/PR noun and reference sigil (PRD #65 D2). "" on the worker/create
	// DTO paths, which never render the MR affordance in a browser; set on the
	// list/detail reads (ListRuns/AdminListRuns/GetRun) from the run's connection.
	ForgeType string `json:"forge_type"`
	// Kind is issue|ci_fix|chat|judge|self_improve|prompt|task|mr_rework. IssueIID is
	// null for the issue-less kinds (ci_fix, chat, judge, prompt, task, mr_rework) and
	// set for the issue-shaped kinds (issue, self_improve); the ci_fix fields below carry
	// pipeline context, chat carries Title, and a task (uzi handoff) carries
	// Branch/BaseBranch/OpenMr set at create.
	Kind     string `json:"kind"`
	IssueIID *int64 `json:"issue_iid"`
	// IssueKey is the issue tracker key ("ABC-12") of IssueIID on a repo linked to an issue
	// tracker (PRD #4173 M6): omitted for an unlinked repo and for a run with no issue.
	IssueKey          string `json:"issue_key,omitempty"`
	ContinuedIssueIID *int64 `json:"continued_issue_iid"`
	IssueTitle        string `json:"issue_title"`
	// Harness is the run's ACTUAL execution harness (PRD #1429 M1 / D2), the stored
	// runs.harness — a closed enum, "claude" | "codex". Always on the wire (the column is NOT
	// NULL DEFAULT 'claude', so store.Run.Harness is a plain string): a pre-feature run and
	// every current run read "claude". The web renders Claude visually unmarked and Codex
	// explicit; the model/effort vocabulary keys on it. A client must render an unrecognised
	// value honestly — the API is deployed separately and a newer server can ship a harness
	// this client has not heard of.
	Harness string `json:"harness"`
	// HarnessDecision is private to the run owner; null for legacy and foreign reads.
	HarnessDecision *HarnessDecisionDTO `json:"harness_decision"`
	// HasPRDLink is server-computed PRD presence for the runs view (PRD #764),
	// derived label-independently from the run's snapshotted issue description via
	// the same detector the board card uses (forgesvc.HasPRDLink). False for
	// issue-less run kinds (chat/ci_fix/etc.) whose description carries no prds link.
	HasPRDLink bool `json:"has_prd_link"`
	// Title is the chat conversation's display title (PRD #39), null for
	// issue/ci_fix runs. ResumeOfRunID points a Continue chat at the ended chat it
	// resumes (Decision 11), null otherwise.
	Title          *string `json:"title"`
	ResumeOfRunID  *string `json:"resume_of_run_id"`
	Status         string  `json:"status"`
	RequeueCount   int32   `json:"requeue_count"`
	IterationCount int32   `json:"iteration_count"`
	// IsPlanning is a server-computed display predicate (issue #321): true only while a
	// run is in its pre-approval PLANNING turn (status running, iteration_count 0, no
	// persisted plan yet; chat/judge excluded). Derived, not stored — no new column or
	// status value. A pre-feature api pod omits it; absent reads as not-planning.
	IsPlanning bool `json:"is_planning"`
	// Progress is the server-derived progress estimate (PRD #2602): a percent from the
	// frozen milestone list, or a state flag when a percent would mislead. null for a
	// terminal run. Derived in runToDTO (runprogress.Derive) and re-derived by the handlers'
	// applyRevising once is_revising is known, never stored; Phase is filled only where
	// current_activity is. A pre-feature api pod omits it.
	Progress                  *RunProgress `json:"progress"`
	AutoApprove               bool         `json:"auto_approve"`
	AutoApproveBlockedReasons []string     `json:"auto_approve_blocked_reasons"`
	IssueInputReason          *string      `json:"issue_input_reason"`
	CodeCrossCheckRequired    bool         `json:"code_cross_check_required"`
	// PlanCrossCheckRequired is the run's snapshot of the owner's plan cross-check
	// setting at creation. It remains true after the approval gate is decided.
	PlanCrossCheckRequired bool `json:"plan_cross_check_required"`
	// PlanCrossCheckGated (PRD #3708) is the run's snapshot of "checked before the human plan
	// gate": the owner consented, the run is not auto-approved, and the plan is agent-written.
	// An older api omits it, and clients then render nothing for it.
	PlanCrossCheckGated      bool    `json:"plan_cross_check_gated,omitempty"`
	PlanCrossCheckGateReason *string `json:"plan_cross_check_gate_reason"`
	// PlanCrossCheckDiffRefusal is the planning-diff refusal sub-code. It is set only
	// while PlanCrossCheckGateReason is planning_diff_refused; otherwise nil.
	PlanCrossCheckDiffRefusal *string `json:"plan_cross_check_diff_refusal"`
	// Detail-only, populated only for the authenticated owner; omitted on other surfaces.
	PlanCrossCheckSummary *PlanCrossCheckSummaryDTO `json:"plan_cross_check_summary,omitempty"`
	// CodeCrossCheckSummary is detail-only, populated only for the authenticated owner on the
	// single-run read; omitted on every other surface.
	CodeCrossCheckSummary *CodeCrossCheck `json:"code_cross_check_summary,omitempty"`
	// TriggerSource records what/how/who started the run (issue #857): one of
	// manual, autopilot, schedule, self_improve, ci_fix, mr_rework, chat, task,
	// task_review, then_fix, judge, judge_rerun, resume, cross_check. Always set (NOT NULL column,
	// DEFAULT 'manual'); historical rows carry a best-effort backfilled value.
	TriggerSource string `json:"trigger_source"`
	// Milestones is the run's FROZEN, human-approved milestone list (PRD #122 M1),
	// decoded from runs.milestones_frozen. A nil slice marshals to JSON null, which is
	// the back-compat contract: a run with no milestones (every pre-feature run, and
	// every run that never proposed a list) reads null and the web keeps rendering
	// today's plain badge. Populated only where the store is in reach (the run reads);
	// nil on the create/worker DTO paths. The pre-approval CANDIDATE list is never
	// exposed here — only the frozen list is served.
	Milestones []Milestone `json:"milestones"`
	// MilestonesCandidate is the run's PRE-APPROVAL candidate milestone list (PRD #122 M3),
	// decoded from runs.milestones_candidate. It is read-only and additive — the same
	// {id,title} objects as Milestones, but the breakdown the worker PROPOSED, before a
	// human approved it. A nil slice marshals to JSON null; the web renders it ONLY at the
	// plan gate (status awaiting_approval), so the human approves the proposed breakdown,
	// and ignores it everywhere else — a frozen run reads its approved list off Milestones.
	// The titles are UNTRUSTED display text a consumer writing them to a terminal must
	// sanitize, the same obligation Milestones and RepoAgent.Description carry. Populated
	// wherever the store row is decoded through the shared runToDTO — the browser run reads
	// AND the worker's own awaiting_approval report echo (which serialises the candidate the
	// worker just submitted back to it); nil on the create DTO path, which has no store row.
	MilestonesCandidate []Milestone `json:"milestones_candidate"`
	// MilestonesCompleted and MilestonesInProgress are the run's live progress (PRD #122
	// M2), decoded from runs.milestones_completed / _in_progress: arrays of frozen
	// milestone IDS (not {id,title} objects — the titles live on Milestones above; these
	// reference into it). completed is the server-unioned monotone done set; in_progress
	// the latest-reported snapshot. A nil slice marshals to JSON null — the back-compat
	// contract, so a run whose lead never reported progress reads null and the web derives
	// nothing. Populated only on the run reads (where the store is in reach); nil on the
	// create/worker DTO paths.
	MilestonesCompleted  []string `json:"milestones_completed"`
	MilestonesInProgress []string `json:"milestones_in_progress"`
	// MilestonesAgents is the validated per-in-progress-milestone agent attribution (PRD
	// #1224, Decision 6/8): the subset of the lead's declaration whose ids survived
	// membership + in-progress validation. Nil ⇒ JSON null ⇒ no effective attribution (every
	// pre-feature run and every run the lead did not attribute), which every renderer treats
	// as "render exactly as today" (Decision 8). Each entry's id is also a member of
	// MilestonesInProgress; renderers re-filter against the live set as defense in depth.
	MilestonesAgents []MilestoneAgent `json:"milestones_agents"`
	// MilestonesLive is the server-derived per-in-progress-milestone LIVE LANES (PRD #1353):
	// for each in-progress milestone, the subagents working it right now, folded from their
	// newest tool_use frames and back-joined to the lead's Agent dispatch by agent_instance.
	// Server-authoritative and web-consumed, NEVER client-re-derived (D2/D8); populated ONLY
	// on the run DETAIL read (GetRun) for a non-terminal run, and null on list/board and every
	// terminal run (D9 — the board/list stay a single now-line). Nil ⇒ JSON null ⇒ render
	// exactly as today (D5). Additive to MilestonesAgents.
	MilestonesLive []MilestoneLive `json:"milestones_live"`
	// BudgetMaxIterations and BudgetWallSeconds are the run's EFFECTIVE budget (PRD #122
	// M2, Decision 5/5b), derived server-side from the frozen milestone count at freeze
	// and persisted. Each is null when the run is on the GLOBAL default (a 0/1-milestone
	// run, byte-for-byte today). This is load-bearing on the state-report ack, not just
	// display: the worker reads these off the {run: RunDTO} response to learn its scaled
	// turn ceiling and wall clock mid-run.
	BudgetMaxIterations *int `json:"budget_max_iterations"`
	BudgetWallSeconds   *int `json:"budget_wall_seconds"`
	// BudgetExtensionSeconds is the owner-granted wall-clock extension (PRD #1189 M1) added ON
	// TOP of the frozen budget; 0 for a run that was never extended. BudgetExtensionCapSeconds
	// is the effective admin PER-REQUEST maximum (run_extension_cap_seconds; one Extend may add at
	// most this; the cumulative extension is not capped by it; 0 = extending disabled), served
	// here so the Extend chooser and the CLI need no separate settings call. Both are always
	// present (a non-pointer int): 0 is a meaningful value, not "unknown".
	BudgetExtensionSeconds    int `json:"budget_extension_seconds"`
	BudgetExtensionCapSeconds int `json:"budget_extension_cap_seconds"`
	// BudgetFinalizeSeconds is the one-time finalize allowance the Stop action grants a wall-parked
	// milestone issue run (PRD #1497 M1, D9): 1800 once granted, else 0. It lives OUTSIDE
	// budget_extension_seconds (so the owner extension cap never sees it) and is the third term of
	// budget_total_seconds. Always present (a plain int; 0 is meaningful, like the extension fields).
	BudgetFinalizeSeconds int `json:"budget_finalize_seconds"`
	// BudgetTotalSeconds is the run's total wall-clock budget: COALESCE(budget_wall_seconds,
	// RUN_TIMEOUT) + budget_extension_seconds, computed server-side so a client never has to
	// know RUN_TIMEOUT. Null for a kind/state that never times out (not running, chat/judge,
	// interactive, or no started_at) — the same predicate RunDeadline uses. BudgetUsedSeconds
	// is the ACTIVE time in the CURRENT budget leg (end - started_at - budget_paused_seconds,
	// clamped at 0), the paused-aware "used" the header measures against the budget, NOT raw
	// wall elapsed and NOT total working time: started_at resets on limit/recovery/pool
	// resumes (see first_started_at for the never-reset start). end is
	// status_since for a paused run, finished_at for a terminal run that has one (issue #2004:
	// so a finished run's figure no longer drifts), else now; null when the run never started. A new SPA against an
	// older api sees these undefined and falls back to plain elapsed (rollout-skew safe).
	BudgetTotalSeconds *int `json:"budget_total_seconds"`
	BudgetUsedSeconds  *int `json:"budget_used_seconds"`
	// ScopeCeiling is the operator scope ceiling (PRD #634 M2): the count of milestones the
	// run may complete over the immutable frozen list; NULL = unbounded. Like the budget
	// fields it rides the running-report ACK and the claim payload (both built by runToDTO),
	// so the worker honors it at the loop top and across a re-claim.
	ScopeCeiling *int `json:"scope_ceiling"`
	// PauseRequested is the SERVER-DECIDED pause boundary (PRD #1190 M1, Decision 4): true when
	// the worker holding this run should park at its next boundary. It rides the running-report
	// ACK exactly like ScopeCeiling (a worker-facing field, NOT owner-gated), and the boundary
	// rule (pause_mode='now', or 'milestone' once the in-flight milestone completed) lives in
	// ONE place (runToDTO's pauseRequestedRule). false whenever no pause is pending.
	PauseRequested bool `json:"pause_requested"`
	// CompletionBudgetExhausted is the SERVER-DECIDED served `budget_exhausted` steer (PRD #1226
	// M4, D3): true when the server has stamped runs.completion_budget_exhausted_at, telling a
	// LIVE post-attempt worker holding this run that its wall budget is exhausted and it should
	// enter the completion hold. Like PauseRequested it is a worker-facing ACK boolean (NOT
	// owner-gated) that rides the running-report ACK — the SAME delivery pause_requested uses — so
	// the worker reads it off {run: RunDTO}. Computed as run.CompletionBudgetExhaustedAt.Valid;
	// false whenever the column is NULL (the un-served state, cleared when the worker enters the
	// hold via SetRunCompletionHold so a stale ACK cannot re-arm it).
	CompletionBudgetExhausted bool `json:"completion_budget_exhausted"`
	// PauseRequestedAt / PauseMode / PauseAfterCount describe a PENDING pause request on a
	// still-running run (PRD #1190 M1): a flag, not a status (Decision 3). All null when no
	// pause is pending. They carry an owner's intent, so they ride only the owner/admin RunDTO
	// (GetRun, own-scoped ListRuns, admin AdminListRuns) — never the cross-user board card
	// (latestRunDTO carries only the status). pause_after_count is len(milestones_completed) at
	// request time (the count the milestone mode waits to exceed).
	PauseRequestedAt *time.Time `json:"pause_requested_at"`
	PauseMode        *string    `json:"pause_mode"`
	PauseAfterCount  *int       `json:"pause_after_count"`
	// CheckpointTipAt is when the run's branch tip was last checkpoint-published (PRD #1190 M1),
	// null before the first publish. Not owner-gated — it is just a timestamp — and it drives the
	// "work since the last checkpoint (Nm ago)" a `now` pause discards.
	CheckpointTipAt *time.Time `json:"checkpoint_tip_at"`
	// The HONEST-STATE completion fields (PRD #1226 M5, D8) — the wire contract the web + CLI
	// render the completion-interlock states from. CompletionInterlock is the discriminator:
	// true iff run.CompletionContractVersion is non-null (this run runs the structural
	// completion protocol). A NON-interlocked run (legacy, rollout off, Codex or seeded) carries every
	// field below at its inert default (0/[]/null/"") and renders exactly as today. All are
	// always on the wire.
	CompletionInterlock bool `json:"completion_interlock"`
	// CompletionAttempts is how many structural completion attempts this run has recorded
	// (int(run.CompletionAttempts)); 0 for a run that never attempted and every non-interlocked run.
	CompletionAttempts int `json:"completion_attempts"`
	// CompletionUnmet is the bounded still-unmet milestone-id list from the run's LATEST
	// completion attempt, decoded from runs.latest_completion_attempt.unmet. A STABLE array,
	// NEVER null: it is `[]` when there is no attempt or none are unmet, so a consumer reads a
	// length without a null guard. The ids are server-validated milestone ids (safe keys, not
	// free text), but a consumer writing them to a terminal still sanitizes at render — the same
	// obligation Milestones carries.
	CompletionUnmet []string `json:"completion_unmet"`
	// HoldReason is why a paused run is HELD (mapped from run.HoldReason): 'completion_blocked'
	// for a completion hold (PRD #1226), 'budget_exhausted' for a wall-clock park (PRD #1497),
	// 'iteration_budget_exhausted' for an iteration park (Resume/Cancel; Extend adds time only),
	// 'credential_disabled' while a credential the run needs is disabled (PRD #1732 D14),
	// 'credentials_reset' while a run created before an account reset waits for a new credential (PRD #3989),
	// 'provider_destination_not_allowed' / 'provider_binding_stale' while a provider-bound run's next claim was
	// refused (PRD #4320: the operator no longer allows its URL, which re-queues by itself once allowed again;
	// or its provider or key changed after creation, which is final; Resume is refused for both),
	// 'provider_not_granted' while an issue, task or chat run bound to an organization-funded key lost its grant
	// (PRD #4540: never auto-promoted; the owner Resumes once an admin restores access, or cancels),
	// 'credential_switch_settling' while the worker is still finishing its own operations on a run whose
	// token switch could not be proven settled (Resume is refused until it finishes; Cancel works),
	// 'credential_switch_unsettled' once it finished them, processes not proven stopped (Resume is open) (issue
	// #3181), and null otherwise (not held, or an owner pause). Read-only surfacing of the column.
	HoldReason *string `json:"hold_reason"`
	// HoldContext is the D8 provider-context string a completion hold states: the constant
	// "unavailable(same_worker_only)" when the run is in a completion hold (HoldReason ==
	// 'completion_blocked'), else null. It exists so the UI/CLI state the hold's durability
	// HONESTLY — the hold is same-worker-only and MUST NOT be rendered as cross-worker durable.
	// Server-computed, not stored.
	HoldContext *string `json:"hold_context"`
	// CanStopAtWall is the SERVER-DERIVED gate for the Stop action on a wall park (PRD #1497 M1):
	// true iff the run is in a 'budget_exhausted' hold on a milestone ISSUE run with at least one
	// completed milestone AND the finalize allowance is unused (budget_finalize_seconds == 0). The
	// client shows Stop only when this is true; false for every other run. Always on the wire.
	CanStopAtWall bool `json:"can_stop_at_wall"`
	// CanStopAtProviderHold is the SERVER-DERIVED gate for the Stop action on a provider hold (PRD
	// #1733): true iff the run is paused with hold_reason 'provider_unavailable' on a milestone
	// ISSUE run with at least one completed milestone. Stop is the existing two-step (a scope
	// ceiling, then the owner's resume), so the client shows it only when this is true and explains
	// why it is unavailable otherwise. Always on the wire; false for every other run.
	CanStopAtProviderHold bool `json:"can_stop_at_provider_hold"`
	// CompletionPhase is the SERVER-COMPUTED derived completion label (one of "checking" |
	// "reworking" | "blocked" | ""): the SINGLE field the web and CLI both render D8's three
	// states from ("Checking completion" / "Reworking unmet milestones" / "Completion blocked"),
	// so the two surfaces cannot disagree. Computed in ONE place (completionPhaseRule, runs_dto.go),
	// the pause_requested precedent; "" for a non-interlocked run and any run not in one of the
	// three live states. Always on the wire.
	CompletionPhase string `json:"completion_phase"`
	// The OWNER-DECISION contract projection (PRD #1227 M1) — contract-derived, no extra DB read
	// (runToDTO decodes the run's frozen completion_contract via workersvc.CompletionScopeView).
	// CompletionRevision is the run's current contract_revision (int(run.ContractRevision.Int32)
	// when frozen, else null): it bumps by 1 on each partial/accept decision. CompletionDeferred is
	// the owner-deferred (out-of-scope) milestones from a `partial` decision; CompletionAccepted is
	// the owner-accepted unmet criteria from an `accept` decision. Both are STABLE arrays, NEVER
	// null — `[]` when the run has no such decision or is not interlocked (the completion_unmet
	// convention), so a consumer reads a length without a null guard. All three always on the wire.
	CompletionRevision *int                    `json:"completion_revision"`
	CompletionDeferred []CompletionDeferredDTO `json:"completion_deferred"`
	CompletionAccepted []CompletionAcceptedDTO `json:"completion_accepted"`
	WorkerID           *string                 `json:"worker_id"`
	Branch             *string                 `json:"branch"`
	// BaseBranch and OpenMr are the task/handoff columns (PRD #400), meaningful only
	// for a kind='task' run. BaseBranch is the source ref the task branched from (null
	// when it inherited the caller's local HEAD, and on every non-task run); OpenMr is
	// whether the worker opens an MR at the end (false by default and for every
	// non-task run — a plain handoff produces commits on the branch, not an MR).
	// For a handoff created without --base (issue #403 F3), BaseBranch is the resolved
	// SEED COMMIT sha (the local HEAD the CLI pushed as the branch tip), which the
	// auto-review uses as its diff base so it covers only the worker's commits, not the
	// user's own seeded HEAD.
	BaseBranch *string `json:"base_branch"`
	OpenMr     bool    `json:"open_mr"`
	// Interactive marks a long-lived, conversational task run (PRD #517 M1): the worker
	// keeps it alive (parking in awaiting_followup) after signal_done rather than
	// terminating. Set at create from --interactive; false by default and for every
	// non-task run. Always on the wire, like OpenMr above.
	Interactive bool `json:"interactive"`
	// DispatchedAt is when the CLI stamped a task run's dispatch gate (PRD #400
	// Decision 6) — the moment it became claimable, after its uzi/task/<id> branch was
	// seeded. Null on every non-task run and on a task run not yet dispatched. Mapped
	// like ClaimedAt (a nullable timestamp), read-only.
	DispatchedAt *time.Time `json:"dispatched_at"`
	MrIID        *int64     `json:"mr_iid"`
	// MrWebURL is the forge-supplied MR/PR web URL persisted by the worker at MR
	// creation (PRD #65 D8), null on runs created before it landed. The web renders
	// it directly through isHttpsUrl and falls back to a forge-aware URL
	// reconstruction for those null rows; it is preferred as the forge's own canonical URL.
	MrWebURL *string `json:"mr_web_url"`
	// BranchHasActiveRun and BranchHasOpenMr are server-computed `uzi handoff rm` preconditions
	// (issue #403 F1/F6), stamped ONLY on the owner/admin GetRun detail read for a kind='task'
	// run — false on every non-task run, on the list/create/worker DTO paths, and on a
	// pre-feature api pod. A handoff's original task, its auto-review and its --then-fix fix run
	// all share one uzi/task/<id> branch, so the CLI keys `rm` on these BRANCH-wide facts, not
	// the passed run's own row: BranchHasActiveRun is true while ANY run on the branch is
	// non-terminal (rm would race a live push); BranchHasOpenMr is true when the branch's owning
	// task opened an MR (rm exempt — the MR needs its source branch). Always on the wire (bool).
	BranchHasActiveRun bool `json:"branch_has_active_run"`
	BranchHasOpenMr    bool `json:"branch_has_open_mr"`
	// IssueWebURL is the forge-supplied issue web URL (PRD #411), nil for issue-less
	// runs or when the issue is no longer cached; rendered through isHttpsUrl on the web.
	IssueWebURL *string `json:"issue_web_url"`
	// MrState is the last merge-request state the PRD #24 watcher observed for
	// mr_iid (opened|closed|merged|locked), null when never observed. Display-only
	// and best-effort (PRD #33 Decision 1): the chip treats merged/closed distinctly
	// and everything else as the plain open chip. Frozen per run — a superseded
	// run's value can be stale, so freshness is scoped to the board card in the UI.
	MrState       *string `json:"mr_state"`
	FailureReason *string `json:"failure_reason"`
	// StopKind is the server-stamped stop signal (PRD #33, widened by #108 M5 and #517 M4):
	// "cancelled" or "plan_rejected" for a deliberate HUMAN stop, "auto_stopped" when
	// the SERVER stopped a run whose updates could not be saved, "stopped" for a graceful
	// `uzi run stop` of an interactive task run, null for every other run. It — not the
	// failure_reason text — is what clients read.
	//
	// Later values widen this set: "scope_capped" (PRD #634) and "scope_reduced" (PRD #1227)
	// are completed-status scope dispositions, and "branch_moved" (issue #1117) is a
	// cancelled-status disposition for mr_rework or ci_fix when a concurrent branch
	// advance is proven. Detection may precede a wire push rejection; further publication
	// stops, but a lost push response means the candidate may already have been published.
	//
	// A "stopped" run's happy path lands `completed` (the worker finalizes — push + MR iff
	// open_mr — and reports completed); on the edge where that finalize throws (or a
	// cancel-then-stop let the cancel win) the worker reports `failed` and the server routes
	// it to `cancelled`, never `agent_failure` and never judged. So a "stopped" stop_kind
	// rides a `completed` or a `cancelled` run, not a `failed` one.
	//
	// Consumers must NOT treat the three alike, and the web's isStoppedRun is the
	// worked example: it styles the two human kinds calm/neutral because a deliberate
	// stop is not breakage, and deliberately leaves "auto_stopped" looking like the
	// breakage it is. `uzi run get` renders it as its own STOP_KIND row for the same
	// reason — on the live-poller half the worker overwrites failure_reason with its
	// own "run cancelled", so this field is the ONLY thing that distinguishes an
	// auto-stop from a user cancel.
	StopKind *string `json:"stop_kind"`
	// StopReason carries an optional operator free-text cancel reason (PRD #503 M3,
	// issue #525) or server-composed bounded diagnostics, such as a proven concurrent
	// branch advance's cause and superseding tip. Null when no reason is recorded.
	// Treated as free text like FailureReason, not like the StopKind enum.
	StopReason *string `json:"stop_reason"`
	// Run health (PRD #47). This DTO is owner-scoped (ListRuns owner-only,
	// AdminListRuns admin-only, GetRun owner/admin), so health_reason rides
	// unconditionally here, matching failure_reason — the owner-gating that the shared
	// board applies is unnecessary. Health is the flag enum; HealthSince (when it was
	// raised) drives the run-view "stuck for Xm".
	Health       string     `json:"health"`
	HealthReason *string    `json:"health_reason"`
	HealthSince  *time.Time `json:"health_since"`
	// DeadlineAt is the server-computed wall-clock deadline a running run will be
	// stopped at (PRD #1170 D9): started_at + COALESCE(budget_wall_seconds, RUN_TIMEOUT)
	// + budget_paused_seconds. Null when the run has no wall deadline (not running, a
	// chat/judge/interactive run, or no started_at). The near-timeout badge counts down
	// to it; the reason string stays static, so nothing stored ever ages (D4).
	DeadlineAt *time.Time `json:"deadline_at"`
	// QueueReason is maintenance, weekly_reserve (PRD #3522), codex_rate_limit, or
	// codex_overload while a queued run is held; absent otherwise. Precedence is in that
	// order. The handler overlays this at read time from ListRunAdmissionQueueReasons on
	// owner-authorized reads.
	QueueReason *string `json:"queue_reason,omitempty"`
	// ReserveHoldReason (PRD #3522) is the visible weekly-usage-reserve reason ("weekly usage
	// reserve: 72% >= 70%" or "weekly usage reserve: weekly usage unknown") while this QUEUED run is
	// held because the credential it would spend reads at or above the owner's threshold, or
	// cannot be read. Absent otherwise; runToDTO fills it only while status is "queued".
	ReserveHoldReason *string `json:"reserve_hold_reason,omitempty"`
	// ReserveExemptUntil (PRD #3522 M4a) is when the owner's manual resume of a weekly-reserve pause
	// stops exempting this run from the reserve (the next observed 7-day reset, or seven days after
	// the resume when no reset time was known). Absent when no exemption is in force; it clears early
	// when the reset is observed sooner.
	ReserveExemptUntil *time.Time `json:"reserve_exempt_until,omitempty"`
	// Read-time account admission details; absent when unrestricted.
	AccountCooldownClass      *AccountCooldownClass `json:"account_cooldown_class,omitempty"`
	AccountCooldownEligibleAt *time.Time            `json:"account_cooldown_eligible_at,omitempty"`
	CodexAdmissionClass       *string               `json:"codex_admission_class,omitempty"`
	CodexAdmissionEligibleAt  *time.Time            `json:"codex_admission_eligible_at,omitempty"`
	// PlanSource is where plan_md came from (PRD #209): "agent" for a normal run whose
	// worker wrote the plan at the gate, "seeded" for a run created WITH a user-authored
	// plan that skips planning + the approval gate. NOT NULL DEFAULT 'agent' in the DB
	// (store.Run.PlanSource is a plain string), so it is always on the wire and never a
	// pointer — a pre-feature run reads "agent". The SPA's SeededPlanPanel keys on it to
	// surface a seeded run's plan, which the approval UI would otherwise never render.
	PlanSource string `json:"plan_source"`
	// GateRevision is the run's current plan-gate revision (PRD #1795 M1): the monotonic
	// per-run number the server allocated when it published the gate whose plan_md this DTO
	// carries. A client that shows the plan sends it back as expected_gate_revision; the
	// server then writes the verdict only while the run still shows that revision and
	// otherwise answers 409 gate_revision_mismatch (PRD #1795 M2). Omitted (0) for a run that
	// never published a gate under an api that allocates (pre-migration gates, chat, judge).
	GateRevision int64 `json:"gate_revision,omitempty"`
	// Plain-English run summaries (PRD #362), all null until the worker generates and
	// posts them (and null forever on any generation failure — summaries are advisory
	// and never block a run). SummaryIntent ("what this run will implement") lands early
	// in `running`; SummaryPlan ("what the proposed plan will do") + SummaryDeltas (how
	// the plan diverged from the ask) land at the plan gate. SummaryDeltas is
	// tolerated-with-fallback on READ (Decision 6): a malformed stored value renders as
	// nil ("no deltas"), never a crash — runToDTO logs and drops it. A nil slice
	// marshals to JSON null, the back-compat contract for every pre-feature run. The
	// delta Text is UNTRUSTED display text (see RunSummaryDelta).
	SummaryIntent *string           `json:"summary_intent"`
	SummaryPlan   *string           `json:"summary_plan"`
	SummaryDeltas []RunSummaryDelta `json:"summary_deltas"`
	// PRD #1798: the published plain-English description of the run's PR (the version whose
	// region is on the forge) and the PR's last description-write outcome. Set only by the
	// GetRun detail read, best-effort (the list path and a lookup error leave both null); null
	// for a run with no PR or no acknowledged write. The fields are api-sanitized, untrusted
	// display text.
	PrDescription        *RunPrDescriptionDTO `json:"pr_description"`
	PrDescriptionOutcome *string              `json:"pr_description_outcome"`
	// Job is the kind='job' block of the run detail (PRD #1908 D-D): the job type, its inputs
	// (name and byte size, never the content), who requested it and the stored result. Present
	// ONLY on the single-run detail read (GetRun) of a job run, under the same owner-or-admin
	// authorization as the rest of the run; omitted for every other kind and on list reads.
	Job *RunJobDTO `json:"job,omitempty"`
	// ci_fix context (PRD #6), all null for an issue run: the failing ref, the
	// failing pipeline's web URL (from the frozen snapshot), and the fix verdict
	// (verified|fix_failed|not_code|null-while-unverified).
	PipelineRef    *string `json:"pipeline_ref"`
	PipelineWebURL *string `json:"pipeline_web_url"`
	FixVerdict     *string `json:"fix_verdict"`
	// ReportOnly marks a completed run that intentionally opened NO merge request
	// (issue #279): its deliverable was a report/command-output/verification result,
	// not a code change. False for a normal MR completion and every pre-feature run
	// (the column is NOT NULL DEFAULT false). ReportMd is the lead's persisted findings
	// summary, already scrubbed server-side; nil unless report_only.
	ReportOnly bool    `json:"report_only"`
	ReportMd   *string `json:"report_md"`
	// FailOrigin is a read-only surfacing of runs.fail_origin (already coerced and
	// allowlisted server-side at write time, see workersvc.CoerceFailOrigin), so a
	// diagnosis can key on a stable typed field instead of matching a forge's free-text
	// rejection message. Null when the run never set one.
	FailOrigin *string `json:"fail_origin"`
	// LandingState is a server-derived, read-only secondary presentation bucket (issue #1418)
	// for a failed run whose committed work is human-landable: "needs_landing" when fail_origin
	// is in the human-landable set AND an available recovery capture or a preserved_patch exists,
	// "unrecoverable" when the origin is in that set but neither exists, "none" (default) otherwise.
	// Derived by workersvc.DeriveLandingState; a worker cannot report it.
	LandingState string `json:"landing_state"`
	// The failed-run checkpoint salvage fields (PRD #1867 M4): a read-only surfacing of the
	// run's run_salvage row, the bounded archive copy of its last published checkpoint at
	// refs/uzi-salvage/<run-id>. All five are null when the run has no salvage row, and they
	// are populated ONLY on the single-run detail read (GetRun) of a failed run; list reads
	// leave them null. landing_state is independent of them. SalvageState is the row's state
	// (pending, promoted, unavailable, refused, failed, skipped_secret, expired, disabled).
	// SalvageRef is refs/uzi-salvage/<run-id>, set only while the state is promoted (the
	// salvage copy exists and has not expired). SalvageTip is the checkpoint commit the copy
	// is (or would be) pinned at, SalvageExpiresAt when the copy is removed (null until one
	// exists), SalvageLastError the bounded (<=512), server-scrubbed last broker error.
	// The branch checkpoint ref is never surfaced here: its retention is #1810's, not salvage's.
	SalvageState     *string    `json:"salvage_state"`
	SalvageRef       *string    `json:"salvage_ref"`
	SalvageTip       *string    `json:"salvage_tip"`
	SalvageExpiresAt *time.Time `json:"salvage_expires_at"`
	SalvageLastError *string    `json:"salvage_last_error"`
	// PrdDonePath is the repo-relative path the run declared it moved a PRD to when it
	// archived a completed PRD (e.g. prds/done/72-x.md), null for a run that moved none.
	// Read-only surfacing of the runs.prd_done_path column so the issue's PRD link can be
	// reconciled after the run's merge request lands.
	PrdDonePath *string `json:"prd_done_path"`
	// PrdPatchSettledAt is when the PRD-link patch lifecycle settled (patched, no-match,
	// MR closed unmerged, or superseded); null while the patch is still pending — which,
	// with prd_done_path set, is the "declared a move, not yet reconciled" state.
	PrdPatchSettledAt *time.Time `json:"prd_patch_settled_at"`
	ClaimedAt         *time.Time `json:"claimed_at"`
	StartedAt         *time.Time `json:"started_at"`
	// FirstStartedAt is when the run FIRST reached running (runs.first_started_at, issue
	// #2004). Unlike started_at (the budget/timeout anchor, reset by the resume paths that grant
	// a fresh wall) no writer ever resets it, so it is the display anchor for the
	// whole-run duration. Null until the run first starts.
	FirstStartedAt *time.Time `json:"first_started_at"`
	// ClaimGeneration mirrors RunDTO.ClaimGeneration (the run's current runs.claim_generation).
	ClaimGeneration *int64     `json:"claim_generation"`
	FinishedAt      *time.Time `json:"finished_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	// StatusSince is when the run entered its CURRENT status (runs.status_since, stamped
	// only by the statements that assign runs.status). The column is backfilled and NOT
	// NULL (migration 00163_run_status_since.sql), so a current server always sends a
	// timestamp; the pointer is null only defensively, and an older server omits the key.
	// Clients fall back to updated_at when it is absent or null. updated_at keeps its
	// "row changed at all" meaning, which drifts on unrelated writes. Distinct from
	// pause_requested_at, which is a PENDING pause request, not the pause-entry instant.
	StatusSince *time.Time `json:"status_since"`
	// Per-run agent selection (PRD #37). The detected repo_agents roster is a detail field and is
	// omitted from this summary; see RunDTO.RepoAgents. AgentSource/AgentExclusions stay null
	// until a selection is made, at the gate or by an autopilot run's self-resolved default.
	AgentSource               *string  `json:"agent_source"`
	AgentExclusions           []string `json:"agent_exclusions"`
	AgentSourceRequested      *string  `json:"agent_source_requested"`
	AgentSourceRequestedBasis *string  `json:"agent_source_requested_basis"`
	PlanAgentSource           *string  `json:"plan_agent_source"`
	// OwnAgents is the OWN-source subagent roster (name + description) the run's
	// owner would run: exactly what ListClaimAgentTemplates delivers to a claim,
	// minus the lead. It is the single source of truth the plan-gate "My agent
	// templates" picker reads, so an excludable chip always matches what the
	// approve validator accepts and the count is exact (PRD #37 M4-fix). Populated
	// only on the run-detail read (GetRun), where the store is in reach; null (a Go
	// nil slice) on the list/create/worker DTOs, which never drive the picker.
	OwnAgents []RepoAgent `json:"own_agents"`
	// Which Anthropic credential this run's claim actually spent (PRD #111 M1) —
	// the answer to "which account paid for this run?", which run_usage alone could
	// never give. Both null for a run claimed before the feature landed, and for a
	// run that has not been claimed yet.
	//
	// The two are NOT redundant and they go null independently. The label is a
	// SNAPSHOT taken at claim time, so it survives the token being renamed or
	// deleted; the id is live and goes null (ON DELETE SET NULL, migration 00086)
	// when the token is deleted. So `id == null, label != null` is the normal state
	// of a historical run whose credential is gone — render the label, and treat the
	// id as a link target only when present.
	//
	// The label is USER-SUPPLIED text, so any consumer writing it to a terminal must
	// sanitize; the CLI routes it through cellText and the web through
	// lib/sanitizeLabel for exactly this.
	//
	// This used to say "validateSecretLabel permits Unicode Cf, including bidi
	// overrides". PRD #111 M2 made that false: the validator now rejects Cf on write.
	// The obligation is unchanged, because the validator governs writes and not
	// history — labels stored before it landed are never re-validated, and nothing
	// re-validates on read.
	//
	// This DTO is owner-or-admin scoped throughout (ListRuns owner-only,
	// AdminListRuns admin-only, GetRun owner-or-admin), which is why the label rides
	// unconditionally here as failure_reason does. The SHARED board is a different
	// struct with a different rule — a token label names another user's billing
	// account, so it must not reach latestRunDTO without that struct's IsMine gate.
	AnthropicSecretID    *string `json:"anthropic_secret_id"`
	AnthropicSecretLabel *string `json:"anthropic_secret_label"`
	// ProviderID / ProviderName name the custom model provider the run is bound to (PRD #4320).
	// ProviderID is the run's bound provider id (a run carries no foreign key to the provider,
	// so it outlives a deleted provider); null for a run on the vendor's own API. ProviderName is
	// the provider's CURRENT name, resolved under the run's owner. A null ProviderName means a
	// vendor run (ProviderID also null) OR that the name was not resolved for this response
	// (provider deleted, lookup failed, or a mutation response that does not resolve names), so
	// a client must not read null-name-with-id as "deleted". The name is USER-AUTHORED text:
	// render it as plain text (the CLI through cellText/renderer.Plain, the web escaped).
	// Owner-or-admin scoped like the Anthropic label above; never added to the shared board DTO.
	ProviderID     *string `json:"provider_id"`
	ProviderName   *string `json:"provider_name"`
	ProviderChoice *string `json:"provider_choice,omitempty"`
	// AnthropicSelectReason is the MODE that named that credential, and it is why
	// the label alone was never enough (PRD #111 M5, D20). An auto pick and a default
	// fallback can name the SAME token, so "which account paid" and "why that account"
	// are different questions — and PRD #104's compatibility path creates a row
	// labelled literally `default`, so the label is not even a reliable hint.
	//
	// One of ten server-generated values (autoselect.Reason, closed by migration
	// 00089's CHECK as widened by 00233): default, pinned, judge, auto, best_of_pool,
	// pool_empty, pool_stale, open_failed, run_pinned, run_default.
	// run_pinned/run_default are the per-run credential override reasons (PRD #1247).
	// Null for a run claimed before M1.
	//
	// A CLOSED SERVER ENUM, not free text: it describes the OWNER'S OWN configuration
	// and can carry no cross-tenant content, which is why it rides this DTO under the
	// owner-or-admin scoping already in force rather than needing a gate of its own.
	//
	// Clients must render an UNRECOGNISED value honestly rather than dropping or
	// guessing at it — the API is deployed separately, so a newer server can ship a
	// ninth reason this client has never heard of.
	AnthropicSelectReason *string `json:"anthropic_select_reason"`
	// AnthropicHeadroomPct is the measured headroom of an AUTO pick, in percentage
	// points, and null on every other lane because nothing measured them.
	//
	// The RAW min(100-five, 100-seven) — deliberately not the in-flight-penalised
	// rank the selector actually ordered on. The raw number is the one a user can see
	// in their own meters; the rank is an internal ordering key that appears nowhere
	// else in the product and moves when somebody else's run starts.
	//
	// It is also null on D14's retry, where the pick would not open and the fallback
	// was spent: the reading described the credential that FAILED, and attaching it to
	// the one that succeeded would attribute a measurement to a token nothing measured.
	//
	// Derived from the owner's own gauge rows, so it carries no cross-tenant content
	// either; an admin reading it is consistent with the admin rate-limits view.
	AnthropicHeadroomPct *int `json:"anthropic_headroom_pct"`
	// Usage is the run's rolled-up token/cost totals (PRD #40), present only when the
	// run has usage rows — null for a pre-feature run so the UI shows nothing rather
	// than a fabricated 0. Populated on the list (ListRuns) and detail (GetRun) reads;
	// nil on the create/worker DTO paths, which never render usage.
	//
	// Since PRD #111 M1 it can finally be read TOGETHER with the two fields above:
	// what a run cost, and which credential it cost it against.
	Usage *UsageDTO `json:"usage,omitempty"`
	// UsageEstimatedTail is the ESTIMATED usage of an interrupted Claude session's uncovered
	// tail (issue #2014, ADR-2014), shown apart from the metered Usage above and never added to
	// it. Present only when the run has recorded usage legs or a tail state (nil otherwise, so a
	// pre-feature run and every run on an old worker omit it); filled on the single-run detail
	// read (GetRun) only.
	UsageEstimatedTail *UsageTailDTO `json:"usage_estimated_tail,omitempty"`
	// Provider usage-limit park (PRDs #35/#2360). With waiting enabled and budget
	// available, a recognized Claude or Codex subscription usage window parks at
	// "limit_wait" and resumes after the reset or bounded fallback.
	//
	// WaitOnLimit is the run's waiting preference (default on), resolved at creation
	// from the owner's default or an explicit override. It is on the DTO rather than inferred from the status
	// because it is meaningful BEFORE any park — it is what a "will retry on limit"
	// affordance renders, and what a per-run toggle reads back.
	WaitOnLimit bool `json:"wait_on_limit"`
	// MrReworkEnabled is the run's per-run MR-rework override (PRD #841 M1), tri-state:
	// null = inherit the owner default, true/false = explicit override. Unlike
	// WaitOnLimit (a resolved bool snapshotted at creation), this is nullable and read
	// LIVE — the candidate query resolves COALESCE(run, owner) IS NOT FALSE — so null on
	// the wire means "no per-run opinion", which the web renders as the effective
	// inherited value. It is what the per-run checkbox / `uzi run mr-rework` read back.
	MrReworkEnabled *bool `json:"mr_rework_enabled"`
	// CiAutofixEnabled is the run's per-run CI-autofix override (issue #4617), tri-state like
	// MrReworkEnabled: null = inherit the owner default, true/false = explicit override. It is
	// read LIVE, so null on the wire means "no per-run opinion".
	CiAutofixEnabled *bool `json:"ci_autofix_enabled"`
	// MrReworkAutoCycles and MrReworkAutoCap are the OWNER-ONLY view of the automatic
	// rework loop guard (PRD #1202 D11), so the owner can see WHY the watcher stopped and
	// decide whether to rework on demand. MrReworkAutoCycles is the ledger's attempt_count
	// (automatic cycles spent, 0 when no row); MrReworkAutoCap is the live admin cap. Both
	// are nullable and populated ONLY on the run-detail read (GetRun), and only when the
	// viewer is the run's OWNER (GetRun reads through GetRunForViewer, so an admin sees any
	// run — an owner-only field needs the explicit check), the run is a completed
	// issue/prompt/self_improve run, and its MR is open; null otherwise (a non-owner, the
	// wrong kind, or a non-open MR), so the pair leaks nothing about another user's MR.
	// runToDTO stays pure — these are enriched in the GetRun caller.
	MrReworkAutoCycles *int `json:"mr_rework_auto_cycles"`
	MrReworkAutoCap    *int `json:"mr_rework_auto_cap"`
	// LimitResetsAt is when the exhausted window reopens, as REPORTED by the worker
	// off the SDK frame. RetryNotBefore is when the server will actually promote the
	// run back to queued.
	//
	// The two are separate fields because they are separate facts and they routinely
	// differ: RetryNotBefore carries jitter, is bounded by RUN_LIMIT_MAX_PARK, is
	// cross-checked against the owner's own rate-limit gauge, and is pool-aware — a
	// user with a second credential that still has headroom is promoted early, so
	// RetryNotBefore can be far EARLIER than LimitResetsAt. Render the countdown off
	// RetryNotBefore (that is when work resumes) and LimitResetsAt only as context.
	// Both null for a run that has never parked.
	//
	// "Bounded by", not "clamped to", and the distinction is user-visible: PRD #35
	// Decision 4 says a computed stamp beyond RUN_LIMIT_MAX_PARK FAILS the run with a
	// clear reason rather than being pulled back to the ceiling. So a client will never
	// see a RetryNotBefore sitting exactly at now+RUN_LIMIT_MAX_PARK as the result of a
	// clamp — that run is `failed`, not parked. (Corrected 2026-07-27: this comment
	// said "clamped", which would have a client render a wait that never happens.)
	LimitResetsAt  *time.Time `json:"limit_resets_at"`
	RetryNotBefore *time.Time `json:"retry_not_before"`
	// LimitWaitCount is how many times this run has parked, capped server-side by
	// RUN_LIMIT_MAX_WAITS. 0 for a run that has never parked.
	//
	// The CAP is deliberately NOT on this DTO: it is one server constant, and
	// repeating it on every row of a list response is the wrong shape. Render
	// "attempt N"; if the denominator is wanted, it belongs on /api/me.
	LimitWaitCount int32 `json:"limit_wait_count"`
	// RateLimitType is which window rejected the run ("five_hour", "seven_day", …),
	// already allowlisted against the SDK union server-side with anything
	// unrecognised coerced to "unknown" — so it is a safe enum by the time it is
	// here, never worker free text. Null for a run that has never parked.
	//
	// Clients must still render an unrecognised value honestly rather than dropping
	// it: the vocabulary is the SDK's and a newer server can ship a member this
	// client has not heard of. Same rule as AnthropicSelectReason above.
	RateLimitType *string `json:"rate_limit_type"`
	// RecoveryWaitCause is the TYPED cause of a 'recovery_wait' park (PRD #1392 M1). Null is
	// the LEGACY/untyped park — the empty-turn park writes NULL (D9), so a client must render
	// null as the generic "waiting to retry" wording, NOT as any particular cause. Today the
	// non-null values are "forge_unreachable" (the forge could not be reached: at clone or fetch, during publication, or, for a started run, by the api's guardrail read at claim, issue #4689),
	// "codex_account_unavailable" (PRD #1590, held on its Codex account) and "vault_locked"
	// (issue #1766, the owner's vault is locked; the run resumes at its next retry once the
	// vault is unlocked) and "data_volume_full" (PRD #1809 M5, the worker's data volume was full
	// or about to fill; timed retries become owner holds with NULL retry at the cap, see DiskParkCount);
	// "provider_outage" is active: a typed provider-transient retry park (PRD #1733).
	// "anthropic_spend_limit" (issue #3767) is an owner-held hold: the Anthropic API refused for a
	// spend limit or (issue #4426) an exhausted prepaid credit balance. It never retries on a timer;
	// raise the limit (or top up credit) and Resume, switch token with set-token, or Cancel.
	// "worker_requeue_exhausted" and "worker_memory_pressure" require owner action.
	// "retained_recovery_exhausted" can be timed or owner-held; see RecoveryRetryNotBefore.
	// "retained_recovery_adoption_failed" is an integrity hold: retained adoption or a
	// predecessor remediation record refused source use (in the remediation case the agent did
	// not start and nothing was adopted or touched). Since issue #3644 it also marks an
	// independent restore refused before any source effect because this release does not
	// support the predecessor (an attempt-less canonical-path predecessor, a plain predecessor met
	// by a hosted worker, or one with no boundary record), when the route's earlier checks
	// pass: no adoption was attempted, no adoption_failed blocker was persisted and no
	// quiescence was proven. Local work and custody are preserved, and
	// only the owner can Resume or Cancel, without automatic retry.
	// "retained_continuation_unwitnessed" is a claimed-never-started park whose retained custody
	// continuation was never witnessed starting: the claim is released, retained work and custody
	// are preserved, and only the owner can Resume or Cancel, without automatic retry.
	// "empty_turn" remains reserved. Clients render an unrecognised value
	// honestly (a newer server may ship a cause this client has not heard of), the same rule
	// as RateLimitType.
	RecoveryWaitCause *string `json:"recovery_wait_cause"`
	// RecoveryWaitDetail is the closed-set sub-cause of a retained_recovery_adoption_failed park
	// (issue #4177): "secret_remediation_active" (retrying unchanged cannot help; Resume is
	// refused with a 409), "remediation_proof_unknown" (a retry may help), or
	// "source_end_declined" (Resume requires a different nonempty worker registration). The server sets it
	// only when status is recovery_wait, the cause is retained_recovery_adoption_failed and the
	// stored value is in that set; it is omitted otherwise. Absent means unclassified and only
	// selects the generic text; it never permits anything new. Clients render only a known value
	// and never print the raw string.
	RecoveryWaitDetail *string `json:"recovery_wait_detail,omitempty"`
	// RecoveryWaitPhase (issue #1324) says which part of the run the 'recovery_wait' park
	// interrupted. "publication" is a forge outage met while publishing: the run keeps its
	// publication intent and resumes publication only. Null for every other park (the pre-clone
	// forge park included). Clients render an unrecognised value honestly.
	RecoveryWaitPhase *string `json:"recovery_wait_phase"`
	// Publication park diagnostics (issue #1324), set only while the run holds an active
	// publication intent and omitted otherwise. WaitStartedAt is when the current owner episode's
	// wait began (the clock the limit is measured from; absent between episodes), WaitLimitSeconds
	// is RUN_PROVIDER_PARK_MAX_DURATION (absent when the hold is disabled), HoldReason is the
	// reason of an owner hold ("publication_retry_exhausted", "publication_custodian_unavailable",
	// ...), FirstWaitAt/ParkTotal are lifetime diagnostics and Episode counts owner resumes.
	PublicationWaitStartedAt    *time.Time            `json:"publication_wait_started_at,omitempty"`
	PublicationWaitLimitSeconds *int                  `json:"publication_wait_limit_seconds,omitempty"`
	PublicationHoldReason       *string               `json:"publication_hold_reason,omitempty"`
	PublicationFirstWaitAt      *time.Time            `json:"publication_first_wait_at,omitempty"`
	PublicationParkTotal        *int                  `json:"publication_park_total,omitempty"`
	PublicationEpisode          *int                  `json:"publication_episode,omitempty"`
	PublicationIntent           *PublicationIntentDTO `json:"publication_intent,omitempty"`
	// CodexAccountAction is what a run held on its Codex subscription account needs next
	// (PRD #1590 D6). It is non-null only for a 'recovery_wait' run whose RecoveryWaitCause is
	// "codex_account_unavailable", and is derived at read time from the run's frozen binding
	// plus its alias and account rows; it is never persisted. Values:
	//   - "reconciling": the account is quarantined but recovering on its own (recovery
	//     material at its current generation, or a live lease);
	//   - "relogin_required": the owner must log in again (also the fallback for any state
	//     the next promoter tick will end, e.g. a deleted alias or a changed binding);
	//   - "verifying_login": a new login is being verified;
	//   - "resuming": the account is usable again and the run resumes on the next sweep tick.
	// Null on a read whose derivation failed (best effort). Clients render an unrecognised
	// value honestly, the same rule as RecoveryWaitCause. It is a closed enum and carries no
	// account label or identity; the label travels only in CodexSecretLabel.
	CodexAccountAction *string `json:"codex_account_action"`
	// CodexSecretID is the run's bound alias ID. Deleting the alias nulls this FK while
	// retaining the snapshotted label, so consumers can mark the alias as deleted.
	CodexSecretID *string `json:"codex_secret_id"`
	// CodexSecretLabel is the run's snapshotted Codex alias label, available on every
	// owner-or-admin run read regardless of status or CodexAccountAction. It is never
	// read from the current alias row. The shared board has a separate DTO and does not
	// expose credential labels. Null when the snapshot is empty.
	//
	// The label is USER-SUPPLIED text, so terminal consumers must sanitize it as they
	// do AnthropicSecretLabel.
	CodexSecretLabel *string `json:"codex_secret_label"`
	// CodexSelectReason is why the run's Codex alias was chosen (issue #3719): one of the
	// server-generated codexselect.Reason values (default, pool_empty, auto, best_of_pool,
	// pool_stale, pool_exhausted). A CLOSED SERVER ENUM describing the owner's own
	// configuration, so it rides under the same owner-or-admin scoping as CodexSecretLabel.
	// Null for a run created before auto-selection and for a non-Codex run. Clients must
	// render an UNRECOGNISED value honestly: the API deploys separately from its clients.
	CodexSelectReason *string `json:"codex_select_reason"`
	// RecoveryRetryNotBefore is the earliest scheduled recovery promotion time, not
	// a promise of immediate execution. It is separate from the usage-limit RetryNotBefore.
	// Null means no scheduled recovery retry, including an owner-held codex_idle_stall
	// or retained_recovery_exhausted or capped data_volume_full park, and every
	// anthropic_spend_limit hold. An omitted key in a partial client read means
	// timing is unknown; consult RecoveryRetryNotBeforePresent before inferring a hold.
	// retained_continuation_unwitnessed is likewise always owner-held.
	// retained_recovery_adoption_failed is always owner-held, even if a malformed
	// response supplies a retry timestamp; the cause never schedules a timer.
	RecoveryRetryNotBefore *time.Time `json:"recovery_retry_not_before"`
	// RecoveryRetryNotBeforePresent records JSON key presence for partial client reads.
	// It never changes the wire representation.
	RecoveryRetryNotBeforePresent bool `json:"-"`
	// ForgeParkCount is how many times this run has forge-parked in its lifetime (PRD #1392
	// M1), the FORGE-ONLY counter the cap decides on — distinct from the backoff-shaping
	// recovery_wait_count. 0 for a run that has never forge-parked (including every empty-turn
	// park, which never touches it, SC5). Rendered as the "N" in "N of MAX".
	ForgeParkCount int `json:"forge_park_count"`
	// ForgeParkMax is the EFFECTIVE forge-park cap (RUN_FORGE_UNREACHABLE_MAX_PARKS),
	// server-computed from config and surfaced so the pill can render "N of MAX". 0 means
	// UNLIMITED (the cap is disabled) — render it as "unlimited", never as a real ceiling of
	// zero. It is one server constant, but unlike LimitWaitCount's cap it IS on the row because
	// the forge wording ("N of MAX") needs the denominator inline.
	ForgeParkMax int `json:"forge_park_max"`
	// DiskParkCount is how many COUNTED 'data_volume_full' parks this run has taken in its
	// lifetime (PRD #1809 M5, D6), the DISK-ONLY counter the UZI_RUN_DISK_PARK_MAX cap decides
	// on — distinct from ForgeParkCount and from the backoff-shaping recovery_wait_count. A
	// preventive disk park (the worker stopped the run before its volume filled) does not count.
	// Exhaustion holds for owner Resume with NULL retry time; the count stays saturated.
	// 0 for a run that has never taken a counted disk park.
	DiskParkCount int `json:"disk_park_count"`
	// ProviderParkCount is how many typed 'provider_outage' recovery parks are in this run's open
	// provider-park streak (PRD #1733), 0 when no streak is open. The streak is bounded in elapsed
	// time by RUN_PROVIDER_PARK_MAX_DURATION; past it the next provider park holds the run as
	// paused/'provider_unavailable' instead. Distinct from the backoff-shaping recovery_wait_count.
	// An owner resume, early promote or credential switch resets it; the streak also restarts when
	// the parking flight completed productive turns.
	ProviderParkCount int `json:"provider_park_count"`
	// ProviderParkStreakStartedAt is when the open provider-park streak began; null when none is
	// open. A provider hold stays displayed with its count and start until the owner resumes it.
	ProviderParkStreakStartedAt *time.Time `json:"provider_park_streak_started_at"`
	// CheckpointContainsLatest is the worker's report, on the run's latest park, of whether the
	// checkpoint that park published contains the run's latest committed work (PRD #1809 M6, D8).
	// false means it does not (the recovery pin or the fetch-back failed): the worker keeps the
	// latest work under its custody hold. Absent when not reported (older worker, no checkpoint
	// published on that park, or a server-side park, which never carries a report). It is cleared
	// when the run is claimed again or reports running (ClaimRun, SetRunRunning), so it only ever
	// describes the park that reported it; clients show it only while the run is parked.
	// Display-only.
	CheckpointContainsLatest *bool `json:"checkpoint_contains_latest,omitempty"`
	// HomeBytes / CacheBytes are the run's HOME size on its CURRENT worker (runs.worker_id) and, of
	// that, the rebuildable caches (PRD #1809 M6, D8), from that worker's run_disk heartbeat report
	// measured (sampled_at) within the last 25 minutes. Another worker's report is never
	// substituted, so a run with no current worker, or whose worker has not reported it recently,
	// has them absent. SINGLE-RUN READ ONLY: set by GET /api/runs/{id} and absent on every list
	// row (no per-row size lookup on a list). DiskTruncated means the worker's size walk was cut
	// short, so both sizes are lower bounds. Display-only.
	HomeBytes     *int64 `json:"home_bytes,omitempty"`
	CacheBytes    *int64 `json:"cache_bytes,omitempty"`
	DiskTruncated bool   `json:"disk_truncated,omitempty"`
	// Model is the model frozen onto the run at create time, either chosen when the run was started
	// (ModelSource run_override, PRD #3250) or pinned by the schedule that created it (schedule_pin,
	// PRD #300): nil means the run inherits the owner's per-user Worker default at claim. Surfaced
	// read-only so the run's model is confirmable.
	Model *string `json:"model"`
	// OverrideSubagentModel is the "apply model also to agents" flag frozen onto the run
	// at fire time by the schedule that created it (PRD #305): true means the run's model
	// was applied to every subagent (overriding pins), false is today's default. Surfaced
	// read-only so a scheduled run's fleet-wide model choice is confirmable.
	OverrideSubagentModel bool `json:"override_subagent_model"`
	// Priority is the run's DISPLAY priority class (PRD #320 D8), a non-empty enum in
	// {normal, background, expedited, restored}, computed by the ONE SQL function
	// fn_run_priority_class from the same demotion predicate ClaimRun's ORDER BY ranks
	// by — so the pill and the claim order can never disagree. NOT omitempty: it is
	// always a real value (never ""), so a client reads it unconditionally. `background`
	// is a demoted judge/self_improve run still yielding; `restored` the same run past
	// RUN_BACKGROUND_GRACE (fails open to normal rank); `expedited` a manual bump;
	// `normal` everything else. runToDTO takes it as an explicit param and stays pure —
	// no now()/config reaches into the mapper (D8).
	Priority string `json:"priority"`
	// The run's inferred/hinted scheduling requirements (PRD #84): RequiredCapabilities is
	// the claim-gating capability set (M2 repo hint UNION-merged with M4 plan-time
	// inference), RequiredTools the DISPLAY-ONLY provisionable toolchain families (M4 4b),
	// and SizeClass the clamped s/m/l estimate (M4 4b). All three are surfaced RAW so the
	// web/CLI (4d) derive the readiness/mismatch display from them plus the worker caps they
	// already fetch — there is deliberately no server-computed "capability_block" field; the
	// authoritative enforcement is the 409 the approval gate returns. Capability/tool slices
	// are non-nil ([] over null) via capsOrEmpty; SizeClass is "" for a run whose plan-time
	// inference never set it (the column is NOT NULL DEFAULT '').
	RequiredCapabilities        []string `json:"required_capabilities"`
	IgnoredInferredCapabilities []string `json:"ignored_inferred_capabilities"`
	RequiredTools               []string `json:"required_tools"`
	SizeClass                   string   `json:"size_class"`
	// PlanChangedFiles is the git-status list surfaced at the approval gate (PRD #212).
	// [] (never omitempty) like required_tools: a pre-#212 run's NULL column and a clean
	// plan turn both map to []; renderers show the section only when non-empty.
	PlanChangedFiles []string `json:"plan_changed_files"`
	// CurrentActivity is the server-derived "now" line (PRD #1064 D3): the run's
	// newest tool_use frame folded via runactivity.Latest. null for a terminal run (a
	// finished run has no "now") and for a run with no tool_use frame — the back-compat
	// contract, so a pre-feature run and a run that never ran a tool both read null and
	// every surface renders exactly as today. Populated in runToDTO's callers (the GET
	// path and both list builders) from a batched per-page lookup, not in runToDTO
	// itself, which stays a pure function of its row.
	CurrentActivity *RunActivity `json:"current_activity"`
	// Per-run Anthropic credential override + attribution journal (PRD #1247 M1). All
	// three are back-compat by construction: a run with no override reads
	// credential_override == null and credential_switch == null, and a run claimed before
	// M1 (or never claimed) reads credential_epochs == [].
	//
	// CredentialOverride is the run's per-run token choice: null = inherit the worker
	// binding (today's behaviour), else {mode, label}. Mode is one of pinned/auto/default;
	// Label is the snapshotted token name for a pinned override (null for auto/default,
	// or when the token was deleted). Populated from the run row + an owner-scoped label
	// lookup in the DTO builder's enrichment path.
	CredentialOverride *CredentialOverrideDTO `json:"credential_override"`
	// CredentialSwitch is the state of a pending held-state switch (PRD #1247, D14):
	// null (none pending) | "requested" (stamped, not yet released) | "released"
	// (released, awaiting reclaim). Distinct from CredentialOverride, which is the choice;
	// this is the in-flight transition. Always null in M1 (nothing stamps it until M4/M5).
	CredentialSwitch *string `json:"credential_switch"`
	// CredentialEpochs is the applied-switch history (D7): one entry per claim, oldest
	// generation first, each naming the token that claim spent and why. Never omitempty —
	// [] over null — so a client reads it unconditionally. Populated from
	// run_credential_epochs in the DTO builder's enrichment path.
	CredentialEpochs []CredentialEpochDTO `json:"credential_epochs"`
	// OutcomePending is set (PRD #1391 M3, D13) when the run's OWNING worker holds a
	// finished terminal outcome its api could not land — a terminal journal the api
	// permanently refused — so the owner can see the held outcome and resolve it with a
	// discarding cancel. null (today's contract) for every run with no held outcome, which
	// is every run until a worker reports a blocked terminal journal. It is NON-PURE
	// telemetry (the outbox tracker, not the run row), so it is overlaid in the GetRun
	// enrichment path, never in the pure runToDTO builder, and only for the single-run
	// detail read — the list/board never carries it. Reason is one of a CLOSED enum
	// (completion_permit_mismatch | gap_unrecoverable | reserve_exhausted), filtered
	// server-side so untrusted worker text can never reach the client.
	OutcomePending *OutcomePendingDTO `json:"outcome_pending"`
	RepoPath       string             `json:"repo_path"`
	// WorkerName is the list-level worker display name (see RunListItemDTO.WorkerName).
	WorkerName *string `json:"worker_name"`
	OwnerEmail *string `json:"owner_email,omitempty"`
	// JudgeVerdict and JudgeTodoCount mirror the RunListItemDTO list-only fields; IsRevising mirrors RunDTO.IsRevising.
	JudgeVerdict   *string `json:"judge_verdict"`
	JudgeTodoCount int     `json:"judge_todo_count"`
	IsRevising     bool    `json:"is_revising"`
	// PendingQuestion mirrors RunListItemDTO.PendingQuestion (PRD #4040).
	PendingQuestion string `json:"pending_question,omitempty"`
	// CrossCheckActive mirrors RunListItemDTO.CrossCheckActive (issue #4082).
	CrossCheckActive *string `json:"cross_check_active"`
}

// RunSummaryOf projects a decorated list row onto the compact summary view (issue #2661). The
// copy is explicit, field by field, so a new RunDTO field is never shipped by accident: the
// key-set test in run_summary_test.go fails until the field is placed here on purpose.
func RunSummaryOf(item RunListItemDTO) RunSummaryItemDTO {
	return RunSummaryItemDTO{
		PolicyHold:                    item.PolicyHold,
		WorkerRecovery:                item.WorkerRecovery,
		MemoryHold:                    item.MemoryHold,
		WeeklyLimit:                   item.WeeklyLimit.Summary(),
		ID:                            item.ID,
		RepoID:                        item.RepoID,
		ForgeType:                     item.ForgeType,
		Kind:                          item.Kind,
		IssueIID:                      item.IssueIID,
		IssueKey:                      item.IssueKey,
		ContinuedIssueIID:             item.ContinuedIssueIID,
		IssueTitle:                    item.IssueTitle,
		Harness:                       item.Harness,
		HarnessDecision:               item.HarnessDecision,
		HasPRDLink:                    item.HasPRDLink,
		Title:                         item.Title,
		ResumeOfRunID:                 item.ResumeOfRunID,
		Status:                        item.Status,
		RequeueCount:                  item.RequeueCount,
		IterationCount:                item.IterationCount,
		IsPlanning:                    item.IsPlanning,
		Progress:                      item.Progress,
		AutoApprove:                   item.AutoApprove,
		AutoApproveBlockedReasons:     item.AutoApproveBlockedReasons,
		IssueInputReason:              item.IssueInputReason,
		PlanCrossCheckRequired:        item.PlanCrossCheckRequired,
		PlanCrossCheckGated:           item.PlanCrossCheckGated,
		PlanCrossCheckGateReason:      item.PlanCrossCheckGateReason,
		PlanCrossCheckDiffRefusal:     item.PlanCrossCheckDiffRefusal,
		PlanCrossCheckSummary:         item.PlanCrossCheckSummary,
		TriggerSource:                 item.TriggerSource,
		Milestones:                    item.Milestones,
		MilestonesCandidate:           item.MilestonesCandidate,
		MilestonesCompleted:           item.MilestonesCompleted,
		MilestonesInProgress:          item.MilestonesInProgress,
		MilestonesAgents:              item.MilestonesAgents,
		MilestonesLive:                item.MilestonesLive,
		BudgetMaxIterations:           item.BudgetMaxIterations,
		BudgetWallSeconds:             item.BudgetWallSeconds,
		BudgetExtensionSeconds:        item.BudgetExtensionSeconds,
		BudgetExtensionCapSeconds:     item.BudgetExtensionCapSeconds,
		BudgetFinalizeSeconds:         item.BudgetFinalizeSeconds,
		BudgetTotalSeconds:            item.BudgetTotalSeconds,
		BudgetUsedSeconds:             item.BudgetUsedSeconds,
		ScopeCeiling:                  item.ScopeCeiling,
		PauseRequested:                item.PauseRequested,
		CompletionBudgetExhausted:     item.CompletionBudgetExhausted,
		PauseRequestedAt:              item.PauseRequestedAt,
		PauseMode:                     item.PauseMode,
		PauseAfterCount:               item.PauseAfterCount,
		CheckpointTipAt:               item.CheckpointTipAt,
		CompletionInterlock:           item.CompletionInterlock,
		CompletionAttempts:            item.CompletionAttempts,
		CompletionUnmet:               item.CompletionUnmet,
		HoldReason:                    item.HoldReason,
		HoldContext:                   item.HoldContext,
		CanStopAtWall:                 item.CanStopAtWall,
		CanStopAtProviderHold:         item.CanStopAtProviderHold,
		CompletionPhase:               item.CompletionPhase,
		CompletionRevision:            item.CompletionRevision,
		CompletionDeferred:            item.CompletionDeferred,
		CompletionAccepted:            item.CompletionAccepted,
		WorkerID:                      item.WorkerID,
		Branch:                        item.Branch,
		BaseBranch:                    item.BaseBranch,
		OpenMr:                        item.OpenMr,
		Interactive:                   item.Interactive,
		DispatchedAt:                  item.DispatchedAt,
		MrIID:                         item.MrIID,
		MrWebURL:                      item.MrWebURL,
		BranchHasActiveRun:            item.BranchHasActiveRun,
		BranchHasOpenMr:               item.BranchHasOpenMr,
		IssueWebURL:                   item.IssueWebURL,
		MrState:                       item.MrState,
		FailureReason:                 item.FailureReason,
		StopKind:                      item.StopKind,
		StopReason:                    item.StopReason,
		Health:                        item.Health,
		HealthReason:                  item.HealthReason,
		HealthSince:                   item.HealthSince,
		DeadlineAt:                    item.DeadlineAt,
		QueueReason:                   item.QueueReason,
		ReserveHoldReason:             item.ReserveHoldReason,
		ReserveExemptUntil:            item.ReserveExemptUntil,
		CodexAdmissionClass:           item.CodexAdmissionClass,
		CodexAdmissionEligibleAt:      item.CodexAdmissionEligibleAt,
		PlanSource:                    item.PlanSource,
		GateRevision:                  item.GateRevision,
		SummaryIntent:                 item.SummaryIntent,
		SummaryPlan:                   item.SummaryPlan,
		SummaryDeltas:                 item.SummaryDeltas,
		PrDescription:                 item.PrDescription,
		PrDescriptionOutcome:          item.PrDescriptionOutcome,
		Job:                           item.Job,
		PipelineRef:                   item.PipelineRef,
		PipelineWebURL:                item.PipelineWebURL,
		FixVerdict:                    item.FixVerdict,
		ReportOnly:                    item.ReportOnly,
		ReportMd:                      item.ReportMd,
		FailOrigin:                    item.FailOrigin,
		LandingState:                  item.LandingState,
		SalvageState:                  item.SalvageState,
		SalvageRef:                    item.SalvageRef,
		SalvageTip:                    item.SalvageTip,
		SalvageExpiresAt:              item.SalvageExpiresAt,
		SalvageLastError:              item.SalvageLastError,
		PrdDonePath:                   item.PrdDonePath,
		PrdPatchSettledAt:             item.PrdPatchSettledAt,
		ClaimedAt:                     item.ClaimedAt,
		StartedAt:                     item.StartedAt,
		FirstStartedAt:                item.FirstStartedAt,
		ClaimGeneration:               item.ClaimGeneration,
		FinishedAt:                    item.FinishedAt,
		CreatedAt:                     item.CreatedAt,
		UpdatedAt:                     item.UpdatedAt,
		StatusSince:                   item.StatusSince,
		AgentSource:                   item.AgentSource,
		AgentExclusions:               item.AgentExclusions,
		AgentSourceRequested:          item.AgentSourceRequested,
		AgentSourceRequestedBasis:     item.AgentSourceRequestedBasis,
		PlanAgentSource:               item.PlanAgentSource,
		OwnAgents:                     item.OwnAgents,
		AnthropicSecretID:             item.AnthropicSecretID,
		AnthropicSecretLabel:          item.AnthropicSecretLabel,
		ProviderID:                    item.ProviderID,
		ProviderName:                  item.ProviderName,
		ProviderChoice:                item.ProviderChoice,
		AnthropicSelectReason:         item.AnthropicSelectReason,
		AnthropicHeadroomPct:          item.AnthropicHeadroomPct,
		Usage:                         item.Usage,
		UsageEstimatedTail:            item.UsageEstimatedTail,
		WaitOnLimit:                   item.WaitOnLimit,
		MrReworkEnabled:               item.MrReworkEnabled,
		CiAutofixEnabled:              item.CiAutofixEnabled,
		MrReworkAutoCycles:            item.MrReworkAutoCycles,
		MrReworkAutoCap:               item.MrReworkAutoCap,
		LimitResetsAt:                 item.LimitResetsAt,
		RetryNotBefore:                item.RetryNotBefore,
		LimitWaitCount:                item.LimitWaitCount,
		RateLimitType:                 item.RateLimitType,
		RecoveryWaitCause:             item.RecoveryWaitCause,
		RecoveryWaitDetail:            item.RecoveryWaitDetail,
		RecoveryWaitPhase:             item.RecoveryWaitPhase,
		PublicationWaitStartedAt:      item.PublicationWaitStartedAt,
		PublicationWaitLimitSeconds:   item.PublicationWaitLimitSeconds,
		PublicationHoldReason:         item.PublicationHoldReason,
		PublicationFirstWaitAt:        item.PublicationFirstWaitAt,
		PublicationParkTotal:          item.PublicationParkTotal,
		PublicationEpisode:            item.PublicationEpisode,
		PublicationIntent:             item.PublicationIntent,
		ForgeOriginCooldown:           item.ForgeOriginCooldown,
		CodexAccountAction:            item.CodexAccountAction,
		CodexSecretID:                 item.CodexSecretID,
		CodexSecretLabel:              item.CodexSecretLabel,
		CodexSelectReason:             item.CodexSelectReason,
		RecoveryRetryNotBefore:        item.RecoveryRetryNotBefore,
		RecoveryRetryNotBeforePresent: item.RecoveryRetryNotBeforePresent,
		ForgeParkCount:                item.ForgeParkCount,
		ForgeParkMax:                  item.ForgeParkMax,
		DiskParkCount:                 item.DiskParkCount,
		ProviderParkCount:             item.ProviderParkCount,
		ProviderParkStreakStartedAt:   item.ProviderParkStreakStartedAt,
		CheckpointContainsLatest:      item.CheckpointContainsLatest,
		HomeBytes:                     item.HomeBytes,
		CacheBytes:                    item.CacheBytes,
		DiskTruncated:                 item.DiskTruncated,
		Model:                         item.Model,
		OverrideSubagentModel:         item.OverrideSubagentModel,
		Priority:                      item.Priority,
		RequiredCapabilities:          item.RequiredCapabilities,
		IgnoredInferredCapabilities:   item.IgnoredInferredCapabilities,
		RequiredTools:                 item.RequiredTools,
		SizeClass:                     item.SizeClass,
		PlanChangedFiles:              item.PlanChangedFiles,
		CurrentActivity:               item.CurrentActivity,
		CredentialOverride:            item.CredentialOverride,
		CredentialSwitch:              item.CredentialSwitch,
		CredentialEpochs:              item.CredentialEpochs,
		OutcomePending:                item.OutcomePending,
		RepoPath:                      item.RepoPath,
		WorkerName:                    item.WorkerName,
		OwnerEmail:                    item.OwnerEmail,
		JudgeVerdict:                  item.JudgeVerdict,
		JudgeTodoCount:                item.JudgeTodoCount,
		IsRevising:                    item.IsRevising,
		PendingQuestion:               item.PendingQuestion,
		CrossCheckActive:              item.CrossCheckActive,
		CodeCrossCheckRequired:        item.CodeCrossCheckRequired,
		CodeCrossCheckSummary:         item.CodeCrossCheckSummary,
		AccountCooldownClass:          item.AccountCooldownClass,
		AccountCooldownEligibleAt:     item.AccountCooldownEligibleAt,
	}
}

// ListItem is the inverse of RunSummaryOf for clients that render a summary row through the
// RunListItemDTO shape (the TUI). The four omitted detail fields come back zero, and the
// worker name lands on the list level only, exactly as the list path populates it.
func (s RunSummaryItemDTO) ListItem() RunListItemDTO {
	return RunListItemDTO{
		RunDTO: RunDTO{
			PolicyHold:                    s.PolicyHold,
			WorkerRecovery:                s.WorkerRecovery,
			MemoryHold:                    s.MemoryHold,
			WeeklyLimit:                   weeklyLimitFromSummary(s.WeeklyLimit),
			ID:                            s.ID,
			RepoID:                        s.RepoID,
			ForgeType:                     s.ForgeType,
			Kind:                          s.Kind,
			IssueIID:                      s.IssueIID,
			IssueKey:                      s.IssueKey,
			ContinuedIssueIID:             s.ContinuedIssueIID,
			IssueTitle:                    s.IssueTitle,
			Harness:                       s.Harness,
			HarnessDecision:               s.HarnessDecision,
			HasPRDLink:                    s.HasPRDLink,
			Title:                         s.Title,
			ResumeOfRunID:                 s.ResumeOfRunID,
			Status:                        s.Status,
			RequeueCount:                  s.RequeueCount,
			IterationCount:                s.IterationCount,
			IsPlanning:                    s.IsPlanning,
			Progress:                      s.Progress,
			AutoApprove:                   s.AutoApprove,
			AutoApproveBlockedReasons:     s.AutoApproveBlockedReasons,
			IssueInputReason:              s.IssueInputReason,
			PlanCrossCheckRequired:        s.PlanCrossCheckRequired,
			PlanCrossCheckGated:           s.PlanCrossCheckGated,
			PlanCrossCheckGateReason:      s.PlanCrossCheckGateReason,
			PlanCrossCheckDiffRefusal:     s.PlanCrossCheckDiffRefusal,
			PlanCrossCheckSummary:         s.PlanCrossCheckSummary,
			TriggerSource:                 s.TriggerSource,
			Milestones:                    s.Milestones,
			MilestonesCandidate:           s.MilestonesCandidate,
			MilestonesCompleted:           s.MilestonesCompleted,
			MilestonesInProgress:          s.MilestonesInProgress,
			MilestonesAgents:              s.MilestonesAgents,
			MilestonesLive:                s.MilestonesLive,
			BudgetMaxIterations:           s.BudgetMaxIterations,
			BudgetWallSeconds:             s.BudgetWallSeconds,
			BudgetExtensionSeconds:        s.BudgetExtensionSeconds,
			BudgetExtensionCapSeconds:     s.BudgetExtensionCapSeconds,
			BudgetFinalizeSeconds:         s.BudgetFinalizeSeconds,
			BudgetTotalSeconds:            s.BudgetTotalSeconds,
			BudgetUsedSeconds:             s.BudgetUsedSeconds,
			ScopeCeiling:                  s.ScopeCeiling,
			PauseRequested:                s.PauseRequested,
			CompletionBudgetExhausted:     s.CompletionBudgetExhausted,
			PauseRequestedAt:              s.PauseRequestedAt,
			PauseMode:                     s.PauseMode,
			PauseAfterCount:               s.PauseAfterCount,
			CheckpointTipAt:               s.CheckpointTipAt,
			CompletionInterlock:           s.CompletionInterlock,
			CompletionAttempts:            s.CompletionAttempts,
			CompletionUnmet:               s.CompletionUnmet,
			HoldReason:                    s.HoldReason,
			HoldContext:                   s.HoldContext,
			CanStopAtWall:                 s.CanStopAtWall,
			CanStopAtProviderHold:         s.CanStopAtProviderHold,
			CompletionPhase:               s.CompletionPhase,
			CompletionRevision:            s.CompletionRevision,
			CompletionDeferred:            s.CompletionDeferred,
			CompletionAccepted:            s.CompletionAccepted,
			WorkerID:                      s.WorkerID,
			Branch:                        s.Branch,
			BaseBranch:                    s.BaseBranch,
			OpenMr:                        s.OpenMr,
			Interactive:                   s.Interactive,
			DispatchedAt:                  s.DispatchedAt,
			MrIID:                         s.MrIID,
			MrWebURL:                      s.MrWebURL,
			BranchHasActiveRun:            s.BranchHasActiveRun,
			BranchHasOpenMr:               s.BranchHasOpenMr,
			IssueWebURL:                   s.IssueWebURL,
			MrState:                       s.MrState,
			FailureReason:                 s.FailureReason,
			StopKind:                      s.StopKind,
			StopReason:                    s.StopReason,
			Health:                        s.Health,
			HealthReason:                  s.HealthReason,
			HealthSince:                   s.HealthSince,
			DeadlineAt:                    s.DeadlineAt,
			QueueReason:                   s.QueueReason,
			ReserveHoldReason:             s.ReserveHoldReason,
			ReserveExemptUntil:            s.ReserveExemptUntil,
			CodexAdmissionClass:           s.CodexAdmissionClass,
			CodexAdmissionEligibleAt:      s.CodexAdmissionEligibleAt,
			PlanSource:                    s.PlanSource,
			GateRevision:                  s.GateRevision,
			SummaryIntent:                 s.SummaryIntent,
			SummaryPlan:                   s.SummaryPlan,
			SummaryDeltas:                 s.SummaryDeltas,
			PrDescription:                 s.PrDescription,
			PrDescriptionOutcome:          s.PrDescriptionOutcome,
			Job:                           s.Job,
			PipelineRef:                   s.PipelineRef,
			PipelineWebURL:                s.PipelineWebURL,
			FixVerdict:                    s.FixVerdict,
			ReportOnly:                    s.ReportOnly,
			ReportMd:                      s.ReportMd,
			FailOrigin:                    s.FailOrigin,
			LandingState:                  s.LandingState,
			SalvageState:                  s.SalvageState,
			SalvageRef:                    s.SalvageRef,
			SalvageTip:                    s.SalvageTip,
			SalvageExpiresAt:              s.SalvageExpiresAt,
			SalvageLastError:              s.SalvageLastError,
			PrdDonePath:                   s.PrdDonePath,
			PrdPatchSettledAt:             s.PrdPatchSettledAt,
			ClaimedAt:                     s.ClaimedAt,
			StartedAt:                     s.StartedAt,
			FirstStartedAt:                s.FirstStartedAt,
			ClaimGeneration:               s.ClaimGeneration,
			FinishedAt:                    s.FinishedAt,
			CreatedAt:                     s.CreatedAt,
			UpdatedAt:                     s.UpdatedAt,
			StatusSince:                   s.StatusSince,
			AgentSource:                   s.AgentSource,
			AgentExclusions:               s.AgentExclusions,
			AgentSourceRequested:          s.AgentSourceRequested,
			AgentSourceRequestedBasis:     s.AgentSourceRequestedBasis,
			PlanAgentSource:               s.PlanAgentSource,
			OwnAgents:                     s.OwnAgents,
			AnthropicSecretID:             s.AnthropicSecretID,
			AnthropicSecretLabel:          s.AnthropicSecretLabel,
			ProviderID:                    s.ProviderID,
			ProviderName:                  s.ProviderName,
			ProviderChoice:                s.ProviderChoice,
			AnthropicSelectReason:         s.AnthropicSelectReason,
			AnthropicHeadroomPct:          s.AnthropicHeadroomPct,
			Usage:                         s.Usage,
			UsageEstimatedTail:            s.UsageEstimatedTail,
			WaitOnLimit:                   s.WaitOnLimit,
			MrReworkEnabled:               s.MrReworkEnabled,
			CiAutofixEnabled:              s.CiAutofixEnabled,
			MrReworkAutoCycles:            s.MrReworkAutoCycles,
			MrReworkAutoCap:               s.MrReworkAutoCap,
			LimitResetsAt:                 s.LimitResetsAt,
			RetryNotBefore:                s.RetryNotBefore,
			LimitWaitCount:                s.LimitWaitCount,
			RateLimitType:                 s.RateLimitType,
			RecoveryWaitCause:             s.RecoveryWaitCause,
			RecoveryWaitDetail:            s.RecoveryWaitDetail,
			RecoveryWaitPhase:             s.RecoveryWaitPhase,
			PublicationWaitStartedAt:      s.PublicationWaitStartedAt,
			PublicationWaitLimitSeconds:   s.PublicationWaitLimitSeconds,
			PublicationHoldReason:         s.PublicationHoldReason,
			PublicationFirstWaitAt:        s.PublicationFirstWaitAt,
			PublicationParkTotal:          s.PublicationParkTotal,
			PublicationEpisode:            s.PublicationEpisode,
			PublicationIntent:             s.PublicationIntent,
			ForgeOriginCooldown:           s.ForgeOriginCooldown,
			CodexAccountAction:            s.CodexAccountAction,
			CodexSecretID:                 s.CodexSecretID,
			CodexSecretLabel:              s.CodexSecretLabel,
			CodexSelectReason:             s.CodexSelectReason,
			RecoveryRetryNotBefore:        s.RecoveryRetryNotBefore,
			RecoveryRetryNotBeforePresent: s.RecoveryRetryNotBeforePresent,
			ForgeParkCount:                s.ForgeParkCount,
			ForgeParkMax:                  s.ForgeParkMax,
			DiskParkCount:                 s.DiskParkCount,
			ProviderParkCount:             s.ProviderParkCount,
			ProviderParkStreakStartedAt:   s.ProviderParkStreakStartedAt,
			CheckpointContainsLatest:      s.CheckpointContainsLatest,
			HomeBytes:                     s.HomeBytes,
			CacheBytes:                    s.CacheBytes,
			DiskTruncated:                 s.DiskTruncated,
			Model:                         s.Model,
			OverrideSubagentModel:         s.OverrideSubagentModel,
			Priority:                      s.Priority,
			RequiredCapabilities:          s.RequiredCapabilities,
			IgnoredInferredCapabilities:   s.IgnoredInferredCapabilities,
			RequiredTools:                 s.RequiredTools,
			SizeClass:                     s.SizeClass,
			PlanChangedFiles:              s.PlanChangedFiles,
			CurrentActivity:               s.CurrentActivity,
			CredentialOverride:            s.CredentialOverride,
			CredentialSwitch:              s.CredentialSwitch,
			CredentialEpochs:              s.CredentialEpochs,
			OutcomePending:                s.OutcomePending,
			IsRevising:                    s.IsRevising,
			CodeCrossCheckRequired:        s.CodeCrossCheckRequired,
			CodeCrossCheckSummary:         s.CodeCrossCheckSummary,
			CrossCheckActive:              s.CrossCheckActive,
			AccountCooldownClass:          s.AccountCooldownClass,
			AccountCooldownEligibleAt:     s.AccountCooldownEligibleAt,
		},
		RepoPath:        s.RepoPath,
		WorkerName:      s.WorkerName,
		OwnerEmail:      s.OwnerEmail,
		JudgeVerdict:    s.JudgeVerdict,
		JudgeTodoCount:  s.JudgeTodoCount,
		PendingQuestion: s.PendingQuestion,
	}
}

// RunListItemDTO is a run row for the Runs index and the admin Agents-status
// overview: the run plus display context (repo path, worker name) and, for the
// admin view, the owning user's email.
type RunListItemDTO struct {
	RunDTO
	// RepoPath shadows the detail field: list queries already join this display context.
	RepoPath string `json:"repo_path"`
	// WorkerName SHADOWS the embedded RunDTO.WorkerName (PRD #1497 M1 added that): the list query
	// populates this depth-0 field, which json marshals in preference to the (null-in-the-list-path)
	// embedded one, so the Runs index keeps its worker-name column. json collapses the duplicate tag
	// to a single worker_name key on the wire.
	WorkerName *string `json:"worker_name"`
	OwnerEmail *string `json:"owner_email,omitempty"`
	// Judge badge (PRD #98 M4, Decision 7). JudgeVerdict is the run's review verdict
	// (ideal|ok|issues), nil when the run was never judged — rendered as NO badge, never
	// as a neutral one, since "unjudged" and "judged fine" are different facts.
	//
	// JudgeTodoCount is the run's still-to-triage recommendation count, bucketed in Go
	// through the shared BucketOf (never a SQL ladder — #94 Decision 2). It is 0 both for
	// an unjudged run and for a fully-triaged one; the row appends it to the badge only
	// when > 0, so the single grammar is "verdict, optionally a count" (⚖ issues · 2,
	// ⚖ ideal) rather than two competing grammars.
	//
	// The two travel together but come from DIFFERENT mechanisms on purpose: the verdict
	// via a safe UNIQUE join in the list query, the count via a separate bounded fetch
	// bucketed in Go. See queries/runtime.sql for why the count cannot ride the join.
	JudgeVerdict   *string `json:"judge_verdict"`
	JudgeTodoCount int     `json:"judge_todo_count"`
	// PendingQuestion is the one-line excerpt of the run's newest pending question (PRD
	// #4040), runquestion.Excerpt of the question message. Owner-only: ListRuns sets it for
	// awaiting_input rows; the admin list never carries it. Omitted when absent.
	PendingQuestion string `json:"pending_question,omitempty"`
	// CrossCheckActive is embedded from RunDTO; the list overlays it from its live SQL flags.
}

// MessageDTO is one persisted run message (the replay source a reconnecting
// browser reads before going live). Payload is the raw per-kind JSON, forwarded
// verbatim.
type MessageDTO struct {
	Seq   int32   `json:"seq"`
	Kind  string  `json:"kind"`
	Agent *string `json:"agent"`
	// AgentInstance is the subagent INVOCATION id (the SDK's per-frame
	// parent_tool_use_id, PRD #99) and AgentLabel the task description that
	// invocation was given. Both null when the frame carried no
	// parent_tool_use_id — the orchestrator's own turns, infra frames, and every
	// pre-migration message. That is NOT the same as Agent == "lead": a repo may
	// ship an agent NAMED lead, which is a real subagent and does carry an id.
	// Consumers fall back to Agent.
	AgentInstance *string         `json:"agent_instance"`
	AgentLabel    *string         `json:"agent_label"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"created_at"`
	// PayloadTruncated is true only when a ?payload_max= trim actually removed
	// bytes from this message's payload (PRD #1137). Absent (omitempty) on every
	// untrimmed message, so the web SPA — which never sends payload_max — sees no
	// change to the wire shape.
	PayloadTruncated bool `json:"payload_truncated,omitempty"`
}

// RunInputRequest is the POST /api/runs/{id}/inputs body: a steering input
// (approve/reject/follow-up/cancel).
type RunInputRequest struct {
	Kind string `json:"kind"`
	Body string `json:"body"`
	// Selection is the PRD #37 agent choice, sent STRUCTURED and legal only with
	// approve_plan. The client never composes the worker-bound input body itself:
	// the server validates this against the run's real roster and writes its own
	// canonical JSON encoding into that body.
	Selection *AgentSelection `json:"selection"`
	// OverrideCapabilities is the PRD #84 M4 4c user override ("run without the
	// capability", Decision 12), meaningful ONLY with approve_plan and default false. When
	// true the server clears the run's inferred/hinted required_capabilities before
	// approving, so a plan the capability gate would otherwise 409-BLOCK (its owning worker
	// cannot satisfy an inferred requirement) is approved anyway — the deliberate
	// false-positive-inference correction. No runtime security boundary is bypassed: the
	// §300 guardrail still denies docker USE on a daemon-less worker at run time.
	OverrideCapabilities bool `json:"override_capabilities"`
	// DiscardPendingOutcome is the PRD #1391 Run B M3d (D13) explicit confirmation on a `cancel`,
	// default false and omitted so a newer client remains compatible with an older strict-decoding
	// api. When the target run has a terminal outcome journaled and leased on its worker, the server
	// refuses the cancel with a typed 409 (reason "outcome_pending_confirmation_required") UNLESS this
	// is true; with it the cancel takes the atomic owner-scoped no-live-poller branch that discards the
	// held outcome. Meaningful only for cancel — inert on every other kind and on a cancel of a run
	// with no pending outcome. Nothing is ever discarded on a timer; only the owner, explicitly.
	DiscardPendingOutcome bool `json:"discard_pending_outcome,omitempty"`
	// ExpectedGateRevision is the PRD #1795 D5 expected plan-gate revision: the gate_revision of
	// the run the client displayed when the owner acted. Legal only with approve_plan,
	// reject_plan and revise_plan (400 otherwise). When present, the verdict is written only
	// while the run is awaiting_approval at exactly this revision. In every other case (a newer
	// revision, no gate yet, a run that has finished, or a verdict whose atomic write lost a race
	// with a new publication) nothing is written and the server answers 409 {"error", "reason":
	// "gate_revision_mismatch", "current_gate_revision"}; for a finished run this replaces the
	// untyped "run has already finished" 409. A revise_plan at the revision cap whose revision
	// still matches keeps the cap's own answer. Omitted when absent, so a newer client stays
	// compatible with an older strict-decoding api.
	SemanticApproval         *SemanticGateApproval    `json:"semantic_approval,omitempty"`
	ExpectedGateRevision     *int64                   `json:"expected_gate_revision,omitempty"`
	Reconciliation           *MilestoneReconciliation `json:"reconciliation,omitempty"`
	ExpectedResetStateDigest string                   `json:"expected_reset_state_digest,omitempty"`
}

// RunInputResponse is the POST /api/runs/{id}/inputs reply: server_side reports
// whether the input was applied server-side (cancel/plan-rejection with no live
// poller) rather than queued for the worker. ID + CreatedAt are the created steer
// row (PRD #95 S2), present ONLY on a follow_up write so the web's optimistic queue
// entry can adopt the real id + timestamp; omitted (nil) for approve/cancel/reject,
// which surface no queue row.
type RunInputResponse struct {
	ServerSide bool       `json:"server_side"`
	ID         *int64     `json:"id,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	// PRD #1189 M1: a successful `extend` carries the new TOTAL budget_extension_seconds and
	// the run's projected wall-clock deadline back to the CLI/web so it can print the outcome
	// without a follow-up read. Both omitempty — set only on the extend path.
	ExtensionSeconds *int       `json:"extension_seconds,omitempty"`
	DeadlineAt       *time.Time `json:"deadline_at,omitempty"`
	// PRD #1497 M1: true when an owner action on a wall park both applied AND resumed the run in one
	// step (extend-and-resume, or stop). omitempty — absent (false) on every other path, including a
	// plain extend of a running run — so the CLI can say the run resumed, not merely that time was added.
	Resumed bool `json:"resumed,omitempty"`
}

// SteerInputDTO is one steer-queue entry (PRD #95, #634), served by
// GET /api/runs/{id}/inputs (owner-only): the message body plus its delivery status.
// The queue spans two kinds. For a Kind=="follow_up" row the state is derived from
// the receipt timestamps: ConsumedAt NULL is Queued; ConsumedAt set is Received (the worker
// ACKed it); AppliedAt set is Routed (steering acted on it); IncludedAt set is Included (the
// worker reported it in an executor prompt). A nil IncludedAt means "not yet included" only when
// InclusionReported is true: the worker that ACKed the row advertises input_inclusion_v1, or an
// inclusion receipt set it. Otherwise a nil IncludedAt means the worker cannot say, not that the
// follow-up was left out. For a Kind=="scope"
// operator scope directive (PRD #634), state is the Disposition (applied/declined/superseded)
// because a scope row is never consumed; a nil Disposition means the ceiling is still pending
// on a live run. Body is a pointer for the JSON-null vs value convention. This is a DISTINCT
// struct from the worker-facing workersvc.InputDTO.
type SteerInputDTO struct {
	ID                int64      `json:"id"`
	Kind              string     `json:"kind"`
	Body              *string    `json:"body"`
	CreatedAt         time.Time  `json:"created_at"`
	ConsumedAt        *time.Time `json:"consumed_at"`
	Disposition       *string    `json:"disposition"`
	AppliedAt         *time.Time `json:"applied_at"`
	IncludedAt        *time.Time `json:"included_at"`
	InclusionReported bool       `json:"inclusion_reported"`
}

// RunInputsEnvelopeDTO is the GET /api/runs/{id}/inputs response: the steer queue under
// "inputs" (always a JSON array, never null on the real wire) and, only on an admin run debug
// read of another user's run (issue #4198), admin_debug_read=true so a client can mark the
// view read-only. The marker is omitted otherwise, so an owner's response is unchanged.
type RunInputsEnvelopeDTO struct {
	Inputs         []SteerInputDTO `json:"inputs"`
	AdminDebugRead bool            `json:"admin_debug_read,omitempty"`
}

// RunEventDTO is one /api/ws frame: the live-channel counterpart to the REST
// reads above, shared by the web, the hub that emits it, and the uzi CLI.
//
// It lives here rather than in internal/hub because M1 (PRD #112) moved /api/ws
// onto the RequireUser routes, which is this package's stated membership rule —
// and because a parallel decode struct in the CLI is the failure this package
// exists to prevent: nothing would catch tag-set drift between two definitions of
// one live wire contract. hub.Event is an ALIAS of this type, so there is exactly
// one definition and the server cannot emit a shape the client does not decode.
//
// The socket is a live channel only. Every frame it carries was already persisted
// (messages) or applied (state) before the hub was poked, so a dropped or missed
// frame is recovered by the client's REST replay — this is never the source of
// truth. See uzicli.StreamRun for the recovery contract that depends on that.
type RunEventDTO struct {
	// Type is a CLOSED set: message | state | health | input. "message" carries a
	// persisted run message (rendered directly, deduped by seq); the other three are
	// signals to re-read over REST, since the socket never carries authoritative run
	// state. A consumer must treat an unrecognised Type as inert — see
	// uzicli.NormalizeRunEvent.
	Type string `json:"type"`
	// Seq is set on "message" frames ONLY. state/health/input carry none, which is
	// why seq-gap detection cannot recover a dropped one of those.
	Seq  int32  `json:"seq,omitempty"`
	Kind string `json:"kind,omitempty"`
	// Agent is the emitting agent's name; Kind the message kind. Both are OPEN sets
	// written by the separately-deployed worker, so a value this binary does not
	// recognise is expected and must be preserved, not normalised away.
	Agent *string `json:"agent,omitempty"`
	// AgentInstance/AgentLabel are the PRD #99 subagent invocation id + task
	// label. The browser lanes a live frame off these without a REST re-read, so
	// they must ride the frame exactly as Agent does. Absent when the frame
	// carried no parent_tool_use_id (which is NOT the same as Agent == "lead").
	AgentInstance *string         `json:"agent_instance,omitempty"`
	AgentLabel    *string         `json:"agent_label,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	CreatedAt     *time.Time      `json:"created_at,omitempty"`
	// Status is set on "state" frames and is a CLOSED set enforced by a database
	// CHECK constraint (runs.status, created by 00020_workers_runs.sql, widened with
	// 'limit_wait' by 00091_run_limit_wait.sql, with 'awaiting_input' by
	// 00092_run_awaiting_input.sql, with 'awaiting_followup' by
	// 00146_interactive_task_runs.sql, with 'pool_wait' by 00170_run_pool_wait.sql, and
	// with 'recovery_wait' by 00206_run_recovery_wait.sql): queued, claimed, running,
	// awaiting_approval, awaiting_input, awaiting_followup, limit_wait, pool_wait,
	// recovery_wait, paused, completed, failed, cancelled: THIRTEEN values. It is the field that
	// decides whether a run reads as still live, so an unrecognised value must never reach
	// a consumer as-is.
	Status string `json:"status,omitempty"` // set on "state" frames
}

// RunJobDTO is the job block of GET /api/runs/{id} for a kind='job' run (PRD #1908 D-D). Every
// free-text field is untrusted display text (a product supplied the label and the prompt-driven
// agent the result); clients render it inert.
type RunJobDTO struct {
	// Type is the closed job type enum (today "research").
	Type string `json:"type"`
	// Inputs lists the job's named inputs, at most 50, as name and size in bytes.
	Inputs []RunJobInputDTO `json:"inputs"`
	// Origin says who requested the job.
	Origin RunJobOriginDTO `json:"origin"`
	// Result is null until the job's result row exists.
	Result *RunJobResultDTO `json:"result"`
}

// RunJobInputDTO is one input of a job: its name and the byte size of its content.
type RunJobInputDTO struct {
	Name      string `json:"name"`
	SizeBytes int    `json:"size_bytes"`
}

// RunJobOriginDTO is the job's audit origin. RequestedByLabel is an UNTRUSTED end-user label a
// product supplied (attribution only, never an authorization input); ProductName is the name of
// the product whose token created the job, null for a job a user created with a CLI token.
type RunJobOriginDTO struct {
	RequestedByLabel *string `json:"requested_by_label"`
	ProductName      *string `json:"product_name"`
}

// RunJobResultDTO is the stored result of a job run.
type RunJobResultDTO struct {
	Status   string             `json:"status"`
	ReportMd string             `json:"report_md"`
	Findings []RunJobFindingDTO `json:"findings"`
}

// RunJobFindingDTO is one structured finding of a job result. Location is either a URL or a
// file with an optional line; the unused members are null.
type RunJobFindingDTO struct {
	Severity  string  `json:"severity"`
	MessageMd string  `json:"message_md"`
	URL       *string `json:"url"`
	File      *string `json:"file"`
	Line      *int    `json:"line"`
}

// UnmarshalJSON preserves absent versus explicitly null recovery timing while
// retaining time.Time's standard validation of non-null dates.
func (r *RunDTO) UnmarshalJSON(data []byte) error {
	type plain RunDTO
	var wire plain
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var timing struct {
		Retry json.RawMessage `json:"recovery_retry_not_before"`
	}
	if err := json.Unmarshal(data, &timing); err != nil {
		return err
	}
	wire.RecoveryRetryNotBeforePresent = len(timing.Retry) > 0
	*r = RunDTO(wire)
	return nil
}

// UnmarshalJSON decodes the embedded run and list-only display context separately
// so RunDTO.UnmarshalJSON does not swallow the outer list fields.
func (r *RunListItemDTO) UnmarshalJSON(data []byte) error {
	var run RunDTO
	if err := json.Unmarshal(data, &run); err != nil {
		return err
	}
	var context struct {
		RepoPath        string  `json:"repo_path"`
		WorkerName      *string `json:"worker_name"`
		OwnerEmail      *string `json:"owner_email"`
		JudgeVerdict    *string `json:"judge_verdict"`
		JudgeTodoCount  int     `json:"judge_todo_count"`
		PendingQuestion string  `json:"pending_question"`
	}
	if err := json.Unmarshal(data, &context); err != nil {
		return err
	}
	*r = RunListItemDTO{RunDTO: run, RepoPath: context.RepoPath, WorkerName: context.WorkerName,
		OwnerEmail: context.OwnerEmail, JudgeVerdict: context.JudgeVerdict, JudgeTodoCount: context.JudgeTodoCount,
		PendingQuestion: context.PendingQuestion}
	return nil
}

// UnmarshalJSON gives compact client reads the same timing semantics as full reads.
func (r *RunSummaryItemDTO) UnmarshalJSON(data []byte) error {
	type plain RunSummaryItemDTO
	var wire plain
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var timing struct {
		Retry json.RawMessage `json:"recovery_retry_not_before"`
	}
	if err := json.Unmarshal(data, &timing); err != nil {
		return err
	}
	wire.RecoveryRetryNotBeforePresent = len(timing.Retry) > 0
	*r = RunSummaryItemDTO(wire)
	return nil
}

// AdminRunsDebugDTO is the GET /api/admin/runs?state=all response (issue #4198 admin run
// debug listing): the summary rows of every status, newest first, and whether more matching
// runs existed than the server's row cap. Runs is always a JSON array, never null.
type AdminRunsDebugDTO struct {
	Runs      []RunSummaryItemDTO `json:"runs"`
	Truncated bool                `json:"truncated"`
	// StatusFilter echoes the applied status filter so a client can detect an older
	// server that ignored it (the key is then absent). Omitted when no filter was sent.
	StatusFilter []string `json:"status_filter,omitempty"`
}

// RunWriterDTO is one active ci_fix / mr_rework run in the GET /api/admin/run-writers
// response (issue #4618). Metadata only: no plan, report, log or patch text.
type RunWriterDTO struct {
	RunID       string    `json:"run_id"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	OwnerID     string    `json:"owner_id"`
	RepoID      string    `json:"repo_id"`
	PipelineRef *string   `json:"pipeline_ref"`
	MRIID       *int64    `json:"mr_iid"`
	CreatedAt   time.Time `json:"created_at"`
}

// RunWritersDTO is the GET /api/admin/run-writers response. Writers is always a JSON array,
// never null. Complete is false when more matching writers existed than the server serves,
// in which case the absence of a writer from the list proves nothing.
type RunWritersDTO struct {
	Writers  []RunWriterDTO `json:"writers"`
	Complete bool           `json:"complete"`
}
