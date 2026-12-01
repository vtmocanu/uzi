// Package runkind is the single Go source of truth for the values of
// runs.kind. It is a leaf package (stdlib imports only, nothing from internal/)
// so every consumer in api/ can depend on it without creating a cycle.
//
// The authoritative set lives in the database: the runs_kind_check CHECK
// constraint, redefined by the highest-numbered migration under
// api/internal/store/migrations/ that touches it (currently
// 00586_eval_holdout_kind.sql). The constants and All() below mirror that
// constraint in DB CHECK order; runkind_migration_test.go reads the live
// migration and fails if the two ever drift, in either direction and in order.
//
// The constants are untyped strings (not a `type Kind string`), so they are a
// drop-in replacement for the bare string literals and the per-package RunKind*
// constants the rest of api/ compares against — every existing comparison
// compiles unchanged after repointing at runkind.
//
// There is deliberately no Valid() function: nothing in api/ validates a kind
// string today (every create path assigns a SQL literal, no handler accepts a
// kind from the wire), so a validator would have no caller — deadcode:api would
// flag it — and adding a call site would be a new rejection path, i.e. a
// behaviour change (PRD #983 Decision D1). It arrives with its first real
// validator, not before.
package runkind

// The run kinds, in DB runs_kind_check order. See package doc for the
// source of truth.
const (
	Issue       = "issue"
	CIFix       = "ci_fix"
	Chat        = "chat"
	Judge       = "judge"
	SelfImprove = "self_improve"
	Prompt      = "prompt"
	Task        = "task"
	MRRework    = "mr_rework"
	// Job is the repo-less, API-created run of PRD #1908: no repo, clone, git, MR or plan
	// gate; it returns a structured result. It carries runs.job_type (see JobTypes).
	Job = "job"
	// CrossCheck is a repo-backed, report-only child of a lead run.
	CrossCheck = "cross_check"
	// EvalTrial is a repo-backed implementation run that reports to its eval.
	EvalTrial = "eval_trial"
	// EvalGrade is a repo-backed, report-only review of frozen eval artifacts.
	EvalGrade = "eval_grade"
	// EvalHoldout verifies a pinned base or tests a frozen eval artifact.
	EvalHoldout = "eval_holdout"
)

// All returns the run kinds in DB runs_kind_check order.
func All() []string {
	return []string{Issue, CIFix, Chat, Judge, SelfImprove, Prompt, Task, MRRework, Job, CrossCheck, EvalTrial, EvalGrade, EvalHoldout}
}

// Delivery returns the run kinds that deliver work (issue #4684): issue, mr_rework,
// ci_fix, prompt, self_improve, task and job. Spend analytics uses it for the
// "delivery" kind filter and for the completed-run and merged-PR ratios. Together
// with Supporting it partitions All(). Each call returns a fresh slice.
func Delivery() []string {
	return []string{Issue, MRRework, CIFix, Prompt, SelfImprove, Task, Job}
}

// Supporting returns the run kinds that support delivery rather than deliver it
// (issue #4684): judge, cross_check, chat and the eval kinds. Together with Delivery it partitions
// All(). Each call returns a fresh slice.
func Supporting() []string {
	return []string{Judge, CrossCheck, Chat, EvalTrial, EvalGrade, EvalHoldout}
}

// CodeCrossCheckable reports which lead kinds snapshot owner code consent.
// Auto-approval and seeded plans do not affect code consent.
func CodeCrossCheckable(kind string) bool {
	switch kind {
	case Issue, Prompt, SelfImprove, CIFix, MRRework, Task:
		return true
	}
	return false
}

// PlanCrossCheckable reports whether the executor reaches the plan gate on an
// auto-approved run. Task has no plan gate despite being planning-capable.
func PlanCrossCheckable(kind string) bool {
	return kind == Issue || kind == Prompt || kind == SelfImprove || kind == CIFix || kind == MRRework
}

// JudgeEligible reports whether a run of this kind may be reviewed by the judge
// (PRD #46 allowlist: issue, ci_fix). Consolidates the former per-package
// judge-eligibility allowlist that workersvc held.
func JudgeEligible(kind string) bool { return kind == Issue || kind == CIFix }

// Listed reports whether a run of this kind appears on the general Runs list — every kind
// except chat, judge, cross-check children and the eval kinds.
// A job IS listed (it is a user-visible run).
// Mirrors the `kind NOT IN ('chat','judge','cross_check','eval_trial','eval_grade','eval_holdout')` filter of CountInProgressRunsForUser,
// ListRunsForUser and ListActiveRunsAll in store/queries/runtime.sql.
func Listed(kind string) bool {
	return kind != Chat && kind != Judge && kind != CrossCheck && kind != EvalTrial && kind != EvalGrade && kind != EvalHoldout
}

// PlanningCapable reports whether a run of this kind can have a planning turn and a plan gate:
// every kind except chat, judge, job, cross-check children, eval grades and eval holdouts.
// The job is created approved-by-construction and never plans. Backs handler.isPlanningPhase.
func PlanningCapable(kind string) bool {
	return kind != Chat && kind != Judge && kind != Job && kind != CrossCheck && kind != EvalGrade && kind != EvalHoldout
}

// WallTimed reports whether the sweeper's wall-clock passes (RequestWallParks / ParkRunsAtWall)
// park a run of this kind at its wall. A job fails at its own wall instead of parking
// (PRD #1908 D-E); cross-checks and eval runs have their own deadlines.
// Mirrors the `kind NOT IN (...)` filter in runtime.sql.
func WallTimed(kind string) bool {
	return kind != Chat && kind != Judge && kind != Job && kind != CrossCheck && kind != EvalTrial && kind != EvalGrade && kind != EvalHoldout
}

// JobTypeResearch is the only job type today. JobTypes mirrors the runs_job_type_check and
// products_allowed_job_types_check CHECK constraints (pinned by a live-DB test).
const JobTypeResearch = "research"

// JobTypes returns the known job types, in DB CHECK order.
func JobTypes() []string { return []string{JobTypeResearch} }
