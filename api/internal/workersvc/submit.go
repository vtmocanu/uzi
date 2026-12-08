package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretscrub"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// iterationHoldStopError unwraps to the parked-Stop conflict category handled by
// CreateRunInput, carrying an iteration-specific message.
type iterationHoldStopError struct{}

func (*iterationHoldStopError) Error() string {
	return "Stop is unavailable for an iteration hold; Resume to keep working, or Cancel the run"
}

func (*iterationHoldStopError) Unwrap() error { return ErrWallParkStopUnavailable }

// SubmitInput records a steering input (approve/reject/follow-up/cancel) for a
// run the user owns. When the target is a cancel or plan rejection and no live
// poller exists (the run is still queued, or its worker has gone stale), the
// transition is applied server-side so the input is never stranded waiting for a
// GET /inputs poll that will never come. Otherwise the input is enqueued for the
// worker to consume.
//
// sel is the PRD #37 agent selection and is legal ONLY on approve_plan (nil
// everywhere else, including the Slack approve path, which offers no picker — such
// a run keeps whatever default its worker resolves). It is validated against the
// run's actual roster, then persisted to the run row and JSON-encoded into the
// input body in one statement.
//
// approve_plan deliberately has no server-side no-poller branch: a run can only be
// awaiting approval because a live worker put it there, so an approve with no
// poller is a race the worker's own gate timeout resolves. Only cancel/reject_plan
// need the branch below.
//
// The capability approval gate (PRD #84 M4 4c) is ENFORCED here — use
// SubmitInputWithCapabilityOverride for the owner "run without the capability" override.
func (s *Service) SubmitInput(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection) (SubmitInputResult, error) {
	return s.submitInput(ctx, userID, runID, kind, body, sel, SubmitInputOptions{})
}

// SubmitInputOptions carries the owner-authorized bypasses a steering input may request, kept as
// a struct rather than a growing tail of booleans so an added bypass never re-widens SubmitInput's
// fixed signature (matching the SubmitInputWithCapabilityOverride precedent, now folded in here).
type SubmitInputOptions struct {
	// OverrideCapabilities is the PRD #84 M4 4c "run without the capability" override, meaningful
	// only with approve_plan (see SubmitInputWithCapabilityOverride).
	OverrideCapabilities bool
	// DiscardPendingOutcome is the PRD #1391 Run B M3d (D13) explicit confirmation on a `cancel`:
	// when the target run has a terminal outcome journaled+leased on its worker, the server refuses
	// the cancel (ErrOutcomePendingConfirmationRequired) UNLESS this is true, in which case the
	// cancel takes the atomic no-live-poller branch that discards the pending outcome. Inert on any
	// kind other than cancel and on a cancel of a run with no pending outcome (today's path).
	DiscardPendingOutcome bool
	// ExpectedGateRevision is the PRD #1795 D5 expected plan-gate revision: the revision of the
	// gate the client displayed when the owner acted. Legal only on approve_plan, reject_plan and
	// revise_plan (ErrExpectedGateRevisionNotApplicable otherwise). When set, the verdict is
	// written only while the run is awaiting_approval at exactly that revision; otherwise (a
	// finished run included: the check precedes the terminal guard) it writes nothing (no
	// selection, milestone freeze, revise_count, stop_kind, capability clear, server-side reject)
	// and returns a *GateRevisionMismatchError naming the current revision.
	// nil keeps the pre-#1795 behaviour.
	SemanticApproval         *apitypes.SemanticGateApproval
	ExpectedGateRevision     *int64
	Reconciliation           *apitypes.MilestoneReconciliation
	ExpectedResetStateDigest string
	// Precondition and ClientRef are the Slack plan-gate claim seam (PRD #4847 m4). Either one
	// moves approve_plan, reject_plan and revise_plan onto ONE read-committed, run-locked
	// transaction (lock_timeout 2s, statement_timeout 5s): Precondition runs after the run row
	// is locked and the owner and expected-revision checks passed, with the tx-bound queries,
	// and a non-nil error aborts with nothing written. ClientRef (zero = unset) is written to
	// the verdict input's client_ref so a claim can be reconciled against exactly one input.
	// Every error COMMIT returns on this path wraps ErrCommitUncertain. Web and CLI never set
	// either and keep the unchanged paths.
	Precondition func(ctx context.Context, q *store.Queries, run store.Run) error
	ClientRef    uuid.UUID
	// PostWrite is the claimed path's post-write hook (PRD #4845): it runs on the tx-bound queries
	// after the verdict (and any server-side reject) was written and immediately BEFORE COMMIT, on
	// every commit branch of the claimed transaction. A non-nil error rolls the transaction back
	// with nothing written. Only the claimed Slack path sets it (SlackGatePostWrite records the
	// decided revision in the verdict's own transaction); web, CLI and ordinary approvals leave it nil.
	PostWrite func(ctx context.Context, q *store.Queries, run store.Run) error
	// fanOutSink, set only by the claimed transaction, receives the server-side reject fan-out
	// instead of running it, so it can run on the outer service after COMMIT.
	fanOutSink *func(outer *Service)
}

// claimedGate reports whether the options select the transactional Slack gate path.
func (o SubmitInputOptions) claimedGate() bool {
	return o.Precondition != nil || o.ClientRef != uuid.Nil
}

// clientRefParam is the nullable client_ref the verdict INSERTs take.
func (o SubmitInputOptions) clientRefParam() pgtype.UUID {
	if o.ClientRef == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: o.ClientRef, Valid: true}
}

// SubmitInputWithOptions is SubmitInput carrying the owner-authorized bypasses (PRD #84 M4 4c
// capability override + PRD #1391 Run B M3d pending-outcome discard). The HTTP handler routes
// through this so both bits can be set together; SubmitInput / SubmitInputWithCapabilityOverride
// remain as the zero-option and capability-only shorthands their existing callers use.
func (s *Service) SubmitInputWithOptions(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	return s.submitInput(ctx, userID, runID, kind, body, sel, opts)
}

// SubmitInputWithCapabilityOverride is SubmitInput for the PRD #84 M4 4c owner override
// ("run without the capability", Decision 12). It BYPASSES the capability approval gate and
// clears the run's inferred/hinted required_capabilities — but ATOMICALLY with a successful
// approve: the clear runs ONLY after the approve's own validation (selection roster check)
// and enqueue succeed, so a FAILED approve (e.g. an invalid agent selection) leaves
// required_capabilities INTACT and the retry stays gated. This closes the non-atomic drop
// the old handler-side pre-clear had, where a failed approve permanently dropped the
// requirement. The override is meaningful only for approve_plan; on any other kind the gate
// never runs, so the flag is inert.
func (s *Service) SubmitInputWithCapabilityOverride(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection) (SubmitInputResult, error) {
	return s.submitInput(ctx, userID, runID, kind, body, sel, SubmitInputOptions{OverrideCapabilities: true})
}

// ErrEvalInputNotAllowed directs callers to the eval that owns the run.
var ErrEvalInputNotAllowed = errors.New("this run is controlled through its eval; to stop it, cancel the eval")

func (s *Service) submitInput(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	if opts.claimedGate() {
		return s.submitClaimedGate(ctx, userID, runID, kind, body, sel, opts)
	}
	run, err := s.GetRun(ctx, userID, runID)
	if err != nil {
		return SubmitInputResult{}, err
	}
	if kind == "cancel" && run.Kind == runkind.EvalTrial {
		return s.cancelOrphanedEvalTrial(ctx, userID, run, body, opts)
	}
	if EvalControlsRun(run.Kind) {
		return SubmitInputResult{}, ErrEvalInputNotAllowed
	}
	if opts.Reconciliation != nil {
		if kind != "approve_plan" {
			return SubmitInputResult{}, ErrReconciliationConflict
		}
		return s.reconcileMilestoneApproval(ctx, userID, run, body, sel, opts)
	}
	if kind == "approve_plan" {
		return s.admitApproval(ctx, userID, runID, body, sel, opts)
	}
	return s.submitInputForRun(ctx, userID, runID, run, kind, body, sel, opts)
}

// cancelOrphanedEvalTrial is the one owner input an eval_trial run accepts: a cancel of a run whose
// eval_trials link is gone (its eval was deleted). The link check lives in the cancel write itself
// (CancelOrphanedEvalTrialRun), so a trial that still has its eval refuses with ErrEvalInputNotAllowed
// and nothing is written. It is always server-side: an orphan has no eval to deliver a stop through.
func (s *Service) cancelOrphanedEvalTrial(ctx context.Context, userID uuid.UUID, run store.Run, body string, opts SubmitInputOptions) (SubmitInputResult, error) {
	rows, err := s.q.CancelOrphanedEvalTrialRun(ctx, store.CancelOrphanedEvalTrialRunParams{
		ID: run.ID, UserID: userID, StopReason: stopReasonParam(body),
	})
	if err != nil {
		return SubmitInputResult{}, err
	}
	if rows == 0 {
		current, err := s.GetRun(ctx, userID, run.ID)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if terminalStatuses[current.Status] {
			return SubmitInputResult{}, ErrRunTerminal
		}
		return SubmitInputResult{}, ErrEvalInputNotAllowed
	}
	fanOut := func(outer *Service) {
		outer.serverSideTerminalFanOut(ctx, run.ID, "cancelled", run)
	}
	if opts.fanOutSink != nil {
		*opts.fanOutSink = fanOut
	} else {
		fanOut(s)
	}
	return SubmitInputResult{ServerSide: true}, nil
}

// submitInputForRun uses the caller's run snapshot and query binding. Approval
// admission calls it only while holding the run lock through commit.
func (s *Service) submitInputForRun(ctx context.Context, userID, runID uuid.UUID, run store.Run, kind, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	var err error
	// PRD #1795 M2 (D5): an expected gate revision is checked up front against the run just
	// read, BEFORE the terminal guard, so a verdict sent against a gate the run no longer shows
	// (a newer revision, no gate yet, or a run that has since finished) is answered with the
	// typed mismatch naming the current revision rather than something unrelated (the terminal
	// 409, the capability gate, the roster check). This read is not the guard: every verdict
	// write below re-checks the same predicate atomically in SQL, under the run-row lock, and a
	// 0-row result is answered as a mismatch too (verdictNotWritten / reviseNotWritten).
	// Issue #5068: a plan verdict for a run whose plan approval expired is answered plan_expired,
	// ahead of the expected-revision and terminal answers (a cancel keeps ErrRunTerminal below).
	if gateVerdictKind(kind) && run.PlanExpiredAt.Valid {
		return SubmitInputResult{}, ErrPlanExpired
	}
	if opts.ExpectedGateRevision != nil {
		if !gateVerdictKind(kind) {
			return SubmitInputResult{}, ErrExpectedGateRevisionNotApplicable
		}
		if err := checkExpectedGateRevision(run, *opts.ExpectedGateRevision); err != nil {
			return SubmitInputResult{}, err
		}
	}
	if terminalStatuses[run.Status] {
		return SubmitInputResult{}, ErrRunTerminal
	}
	// A chat run's turns MUST ride SubmitChatMessage, which counts persisted
	// follow_ups against ChatMaxTurns before enqueuing (chat.go). A follow_up posted
	// to the generic /inputs endpoint would skip that count and burn spend past the
	// cap, so reject it here — at the service boundary, before any row is written, so
	// the guard covers HTTP/CLI/future Slack. Only follow_up is blocked: cancel (which
	// EndChat rides), reject_plan, approve_plan and answer stay legal on a chat run.
	if run.Kind == runkind.Chat && kind == "follow_up" {
		return SubmitInputResult{}, ErrChatInputNotAllowed
	}
	if sel != nil && kind != "approve_plan" {
		return SubmitInputResult{}, fmt.Errorf("%w: an agent selection is only valid when approving a plan", ErrInvalidSelection)
	}
	// PRD #84 M4 4c: the AUTHORITATIVE capability approval gate runs here for EVERY
	// approve_plan — both the selection-bearing dispatch and the nil-selection plain-enqueue
	// path — so neither can approve a plan onto a worker that cannot run it. See
	// capabilityGate.
	//
	// The owner OVERRIDE ("run without the capability", Decision 12) instead BYPASSES the
	// gate and clears the run's required_capabilities — but the clear is ATOMIC with a
	// successful approve: it runs ONLY after the approve's own validation (submitApproval's
	// roster check) and enqueue have succeeded, so a FAILED approve (e.g. an invalid
	// selection) leaves the requirement INTACT and the retry stays gated. Doing the clear
	// here, after the enqueue, rather than in the handler BEFORE this call, is the fix for
	// the non-atomic drop.
	if kind == "approve_plan" {
		if changedMilestoneContract(run) {
			return SubmitInputResult{}, ErrReconciliationRequired
		}
		if !opts.OverrideCapabilities {
			if err := s.capabilityGate(ctx, run); err != nil {
				return SubmitInputResult{}, err
			}
		}
		var (
			res SubmitInputResult
			row store.RunUserInput
		)
		if sel != nil {
			res, row, err = s.submitApproval(ctx, userID, run, *sel, opts.ExpectedGateRevision, opts.OverrideCapabilities, opts.clientRefParam())
		} else {
			res, row, err = s.enqueueGateApproval(ctx, run, body, opts.ExpectedGateRevision, opts.clientRefParam())
		}
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				if current, readErr := s.GetRun(ctx, userID, runID); readErr == nil && changedMilestoneContract(current) {
					return SubmitInputResult{}, ErrReconciliationRequired
				}
				// No row: the expected-revision predicate refused (or the run vanished). With an
				// expected revision this is a mismatch even when the re-read matches again: the
				// approve was not written.
				return SubmitInputResult{}, s.verdictNotWritten(ctx, userID, runID, opts.ExpectedGateRevision, ErrRunNotFound)
			}
			return SubmitInputResult{}, err
		}
		if opts.OverrideCapabilities {
			// Only reached once the approve fully succeeded, so a failed approve above never
			// clears the requirement. Owner-, awaiting_approval- AND revision-scoped in SQL
			// (PRD #1795 M2): the clear applies only while the run still shows the gate the
			// approve was bound to (revision 0 for a legacy pre-migration gate). An UNBOUND
			// approve (sent while no gate was visible) can never act on a gate, so it clears
			// nothing.
			if rev, ok := approveClearRevision(row); ok {
				if err := s.OverrideRunRequiredCapabilities(ctx, userID, runID, rev); err != nil {
					return SubmitInputResult{}, err
				}
			}
		}
		return res, nil
	}

	// An `answer` resolves the clarification question the run is CURRENTLY parked on
	// (PRD #88 M1). Unlike every other kind it is rejected outright unless the run is
	// actually asking: SubmitInput otherwise accepts any non-terminal run, so an
	// answer posted before any ask_user would be enqueued, consumed by the steering
	// poll, and auto-resolve the first question the moment it opened — the user would
	// never see the question, and the feed would show it answered by text written
	// before it existed. The run row is already loaded here, so the guard is free.
	//
	// It is belt-and-braces rather than the primary control (the identity check below
	// independently rejects an answer that does not name the open question), but it
	// rejects at the earliest point and with an error the caller can act on.
	if kind == "answer" {
		return s.submitAnswer(ctx, run, body)
	}

	// PRD #634 M2: decode the run's milestone facts once, shared by the `scope` branch and by
	// the milestone-run `stop` remap below. `run` is a GetRun SELECT *, so both jsonb columns
	// are populated; a decode error degrades to an empty slice (len 0), which correctly makes
	// milestoneIssueRun false rather than failing the input. len(frozen) is the ceiling upper
	// bound; len(completed) the current floor (already-done milestones can never be un-done).
	frozen, _ := DecodeMilestones(run.MilestonesFrozen)
	completed, _ := DecodeMilestoneIDs(run.MilestonesCompleted)
	milestoneIssueRun := run.Kind == runkind.Issue && len(frozen) > 0

	// PRD #1497 M1 (D7/D9): a wall-parked run (paused, hold_reason='budget_exhausted') routes its
	// owner actions to the dedicated ONE-STATEMENT transitions, checked BEFORE the generic paths
	// below (the generic `extend` already admits a paused row; the milestone `stop` branch is
	// unconditional on status, so it would otherwise mis-handle a parked run). `extend` adds time and
	// resumes in one action (ExtendAndResumeWallPark); `stop` caps the scope, grants the finalize
	// allowance, and resumes (StopWallPark); `cancel` falls through to CancelRunServerSide unchanged,
	// because hasLivePoller reads every paused run as having no poller even while its kept worker
	// heartbeats for other runs (issue #1969).
	// PRD #1908 D-E: a job is never extended, on ANY extend path. Refuse it here, above the
	// budget_exhausted wall-park branch (which routes to ExtendAndResumeWallPark with no kind
	// filter) and the generic CTE (whose kind list admits a job).
	if kind == "extend" && run.Kind == runkind.Job {
		return SubmitInputResult{}, s.extendRefusal(run, 0, 0)
	}
	// issue #3194: a base-attestation hold never runs this run again. Extend (time to resume on)
	// and Stop (a finalize that resumes) are refused; cancel and the recovery verbs stay the
	// owner's exits.
	if IsBaseAttestationHeld(run) && (kind == "extend" || kind == "stop") {
		return SubmitInputResult{}, ErrBaseAttestationHeld
	}
	if run.Status == "paused" && run.HoldReason.Valid && run.HoldReason.String == "budget_exhausted" {
		switch kind {
		case "extend":
			secs, capSeconds, err := s.extendAdmission(ctx, run, body)
			if err != nil {
				return SubmitInputResult{}, err
			}
			return s.extendAndResumeWallPark(ctx, userID, run, secs, capSeconds, nil, nil)
		case "stop":
			// D9: Stop finalizes the completed milestones. Only a milestone ISSUE run with >= 1
			// completed milestone and its finalize allowance unused can Stop; otherwise 409 naming
			// the remaining choices (extend, cancel).
			if !milestoneIssueRun || len(completed) < 1 || run.BudgetFinalizeSeconds != 0 {
				return SubmitInputResult{}, ErrWallParkStopUnavailable
			}
			return s.stopWallPark(ctx, userID, run, len(completed))
		}
	}

	// A `scope` directive (PRD #634 M2) bounds how many of the run's frozen milestones it may
	// complete. It writes runs.scope_ceiling (the control the worker honors on its ACK) plus a
	// kind='scope' audit row in one statement, and NEVER a stop_kind — the scope-capped
	// disposition is stamped at finalize by the worker (m3/m4). The desired ceiling is clamped
	// into [len(completed), len(frozen)] and reported back (never rejected for range), so an
	// operator can only ever bound the run between "nothing further" and "the whole list".
	if kind == "scope" {
		if !milestoneIssueRun {
			return SubmitInputResult{}, ErrScopeNotMilestoneRun
		}
		n, err := strconv.Atoi(strings.TrimSpace(body))
		if err != nil {
			return SubmitInputResult{}, ErrInvalidScopeCeiling
		}
		ceiling := clampInt(n, len(completed), len(frozen))
		auditBody := fmt.Sprintf("scope ceiling → complete through milestone %d of %d", ceiling, len(frozen))
		if ceiling != n {
			auditBody += fmt.Sprintf(" (clamped from %d)", n)
		}
		return s.submitScopeCeiling(ctx, run, n, auditBody)
	}

	// A `pause` (PRD #1190 M1) is an owner-only request to park a running run on a pushed
	// checkpoint. CreatePauseInput writes the three pending-pause columns + the kind='pause'
	// audit row in ONE statement and LEAVES the run running (Decision 3) — the worker parks at
	// its boundary. The mode is the body: 'now' or (default) 'milestone'; a second pause
	// replaces the mode, so `now` escalates a pending `milestone`. A 0-row result means the
	// kind/interactive/status allowlist refused; it is disambiguated into the two 409 classes
	// from the already-loaded run row (pauseRefusalReason), the way ResumeRunNow words its 409
	// after GetRunByIDForUser. Same accepted TOCTOU as scope.
	if kind == "pause" {
		mode := strings.TrimSpace(body)
		if mode == "" {
			mode = "milestone"
		}
		if mode != "milestone" && mode != "now" {
			return SubmitInputResult{}, fmt.Errorf("%w: pause mode must be 'milestone' or 'now'", ErrInvalidPauseMode)
		}
		if _, err := s.q.CreatePauseInput(ctx, store.CreatePauseInputParams{ID: runID, Mode: pgconv.TextOrNull(mode)}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return SubmitInputResult{}, pauseRefusalReason(run)
			}
			return SubmitInputResult{}, err
		}
		return SubmitInputResult{ServerSide: false}, nil
	}

	// A `pause_cancel` (PRD #1190 M1) withdraws a pending pause on a still-running run,
	// clearing the three columns + writing the kind='pause_cancel' audit row (CancelPauseInput)
	// in one statement. A 0-row result means nothing was pending → 409.
	if kind == "pause_cancel" {
		// PRD #3522 M4a: the weekly reserve's own request is not the owner's to withdraw (the SQL guard
		// refuses it too, which covers a request that landed after this read).
		if run.PauseMode.Valid && run.PauseMode.String == "reserve" {
			return SubmitInputResult{}, ErrReservePausePending
		}
		if _, err := s.q.CancelPauseInput(ctx, runID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return SubmitInputResult{}, ErrNoPausePending
			}
			return SubmitInputResult{}, err
		}
		return SubmitInputResult{ServerSide: false}, nil
	}

	// An `extend` (PRD #1189 M1) is an owner-only request to add wall-clock time ON TOP of the
	// frozen budget. It ADDS @secs to runs.budget_extension_seconds (never mutating the immutable
	// budget_wall_seconds) and writes a kind='extend' audit row in ONE statement. The admin setting
	// run_extension_cap_seconds is the PER-REQUEST maximum (0 = extending disabled); admission
	// also requires room under MaxRunWallSeconds. Later served totals are not capped by it.
	// Like `scope` the control is server-only — served to the worker as the column on the ACK/claim, excluded from
	// ConsumeRunInputs — so it never routes through the worker's steering queue. A 0-row result
	// is disambiguated into the 409 classes from the already-loaded run (extendRefusalReason).
	// The projected total and deadline are computed BEFORE the CTE from the fetched row, so the
	// write stays one statement and the CLI needs no read-back. Same accepted TOCTOU as scope.
	if kind == "extend" {
		secs, capSeconds, err := s.extendAdmission(ctx, run, body)
		if err != nil {
			return SubmitInputResult{}, err
		}
		// The write is a helper taking secs/capSeconds as plain ints: crossing the function
		// boundary is what keeps gosec G109 (strconv.Atoi result → int32) from firing at the
		// casts, the same shape submitScopeCeiling uses for its Atoi-derived ceiling.
		return s.submitExtend(ctx, run, secs, capSeconds, nil)
	}

	// A graceful `stop` (PRD #517 M4) is the interactive-run wind-down: unlike cancel/
	// reject_plan it has NO server-side !live transition branch, because only the worker can
	// finalize it (push + open MR iff open_mr) and report `completed` with stop_kind='stopped'.
	// So a stop ALWAYS enqueues via CreateStopVerdictInput, stamping stop_kind='stopped' in the
	// same statement. A live parked/running worker consumes it and finalizes; a dead-worker
	// parked run is requeued by M2's stale-heartbeat sweep (awaiting_followup is in
	// RequeueRunsOfStaleWorkers) and honors the pending stop on resume. The terminal guard at
	// the top of SubmitInput already 409s a stop on a finished run. Never routes through
	// CancelRunServerSide/RejectRunServerSide.
	//
	// stop_reason carries the operator's OPTIONAL message (like a cancel's — a stop reason is
	// helpful, not mandatory); the same message is co-written to run_user_inputs.body, NUL-
	// stripped to avoid Postgres 22021 aborting the CTE.
	if kind == "stop" {
		if run.Status == "paused" && run.HoldReason.Valid && run.HoldReason.String == "iteration_budget_exhausted" {
			return SubmitInputResult{}, &iterationHoldStopError{}
		}
		if run.HoldReason.Valid && run.HoldReason.String == "codex_policy_hold" {
			return SubmitInputResult{}, ErrProviderHoldStopUnavailable
		}
		// PRD #634 M2: on a milestone-structured issue run a `stop` means "finalize what is
		// already complete, start no further milestone" — which is exactly a scope write with
		// ceiling = len(completed). Map it to a scope write BEFORE the interactive-task guard
		// below, so a stop on an issue run is accepted rather than 409'd. It does NOT go through
		// CreateStopVerdictInput (no stop_kind='stopped') — the scope-capped disposition is
		// stamped at finalize by the worker in m3, not here.
		if milestoneIssueRun {
			// PRD #1733: Stop on a provider hold is this same scope write followed by the owner's
			// resume, so with nothing complete it would finalize nothing; refuse it up front.
			if run.Status == "paused" && run.HoldReason.Valid && run.HoldReason.String == "provider_unavailable" && len(completed) < 1 {
				return SubmitInputResult{}, ErrProviderHoldStopUnavailable
			}
			reason, _ := stripNUL(body)
			reason = strings.TrimSpace(reason)
			auditBody := fmt.Sprintf("stop → finalize %d completed milestone(s), start no further", len(completed))
			if reason != "" {
				auditBody += ": " + reason
			}
			return s.submitScopeCeiling(ctx, run, len(completed), auditBody, true)
		}
		// Only an interactive task run has a park that reads the stop flag, so a stop is
		// meaningful ONLY there. Reject it on any other run BEFORE stamping, so a
		// non-interactive-task / chat / plan-gated run cannot acquire a spurious permanent
		// stop_kind='stopped' and return a misleading success. `run` came from GetRun (a
		// SELECT *), so Kind and Interactive are populated. The guard is on kind+interactive
		// only — a RUNNING interactive task (not yet parked) is still a legal stop target.
		// The owner-scope (GetRun→404) and terminal (ErrRunTerminal→409) guards above run
		// first and are unchanged.
		if run.Kind != runkind.Task || !run.Interactive {
			return SubmitInputResult{}, ErrStopNotInteractive
		}
		cleanBody, _ := stripNUL(body)
		if _, err := s.q.CreateStopVerdictInput(ctx, store.CreateStopVerdictInputParams{
			RunID: runID, Kind: kind, Body: pgconv.TextOrNull(cleanBody), StopKind: pgconv.TextOrNull(stopKindFor(kind)), StopReason: stopReasonParam(body),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Issue #5068: the row-local plan_expired_at guard matched nothing; a run whose plan
				// approval expired is answered as such, every other 0-row result keeps the raw error.
				if perr := s.stopVerdictPlanExpired(ctx, userID, runID, kind); perr != nil {
					return SubmitInputResult{}, perr
				}
			}
			return SubmitInputResult{}, mapPlanExpired(err)
		}
		return SubmitInputResult{ServerSide: false}, nil
	}

	if kind == "cancel" || kind == "reject_plan" {
		live, err := s.hasLivePoller(ctx, run)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if !live {
			status := "cancelled"
			if kind == "cancel" {
				// PRD #1391 Run B M3d (D13): a run whose executor journaled a terminal (esp.
				// blocked) outcome on its worker has no live poller for itself — hasLivePoller
				// returned false above via RunHasPendingOutcomeLease — but the plain
				// CancelRunServerSide would SILENTLY DISCARD that held completed/failed/blocked
				// outcome. Gate it: refuse without the explicit discard bit, and only with it take
				// the atomic, owner-scoped, row-locked cancel whose WHERE re-checks the same
				// pending-outcome lease. A run with NO pending outcome keeps today's path unchanged.
				// A pending outcome requires a worker_active_runs lease, which requires the run to
				// hold a worker; chat never journals a terminal (D6/D10). So skip the query — and
				// with it the confirmation gate — for a chat or worker-less run, which can never be
				// pending, keeping today's cancel path byte-identical for them.
				if run.Kind != runkind.Chat && run.WorkerID.Valid {
					pending, perr := s.q.RunHasPendingOutcomeLease(ctx, runID)
					if perr != nil {
						return SubmitInputResult{}, perr
					}
					if pending {
						if !opts.DiscardPendingOutcome {
							return SubmitInputResult{}, ErrOutcomePendingConfirmationRequired
						}
						return s.cancelPendingOutcomeRun(ctx, userID, run, body)
					}
				}
				// PRD #503 M3: persist the operator's OPTIONAL cancel reason; an empty
				// body stores NULL (a cancel reason is helpful, not mandatory).
				_, err = s.q.CancelRunServerSide(ctx, store.CancelRunServerSideParams{
					ID: runID, UserID: userID, StopReason: stopReasonParam(body),
				})
			} else {
				status = "failed"
				// PRD #503 M2 — persist the operator's reject reason as failure_reason
				// instead of the hardcoded literal; the CLI now requires it, but keep a
				// fallback for non-CLI callers that may still send an empty body. Sanitize
				// like the worker-reported failure_reason (strip NUL — a NUL in a text column
				// raises 22021 and would abort the reject — then cap length).
				reason, _ := stripNUL(body)
				reason = strings.TrimSpace(reason)
				if reason == "" {
					reason = "plan rejected"
				}
				reason = truncateRunes(reason, maxFailureReasonRunes)
				var rows int64
				rows, err = s.q.RejectRunServerSide(ctx, store.RejectRunServerSideParams{
					ID: runID, UserID: userID, FailureReason: pgconv.TextOrNull(reason),
					ExpectedGateRevision: pgconv.Int8Ptr(opts.ExpectedGateRevision),
				})
				if err == nil && rows == 0 {
					// PRD #1795 M2: the reject failed nothing, so never fall through to the
					// failed fan-out (PublishState, notify, judge, scope settle, checkpoint
					// delete) or report ServerSide success. With an expected revision it is a
					// mismatch naming the re-read's revision, even if the re-read matches again.
					// Without one the only predicates are owner + non-terminal, and the owner was
					// just verified: the run finished (or vanished) under the submit.
					return SubmitInputResult{}, s.verdictNotWritten(ctx, userID, runID, opts.ExpectedGateRevision, ErrRunTerminal)
				}
			}
			if err != nil {
				return SubmitInputResult{}, err
			}
			// The fan-out runs on the service that owns the broadcaster, after the terminal write
			// committed. A reject replays through the durable marker the write inserted (#4868), so a
			// lost COMMIT reply that skips this closure is still completed later; a cancel has no
			// marker and keeps the fire-once serverSideTerminalFanOut.
			fanOut := func(outer *Service) {
				if status == "failed" {
					outer.replayRejectFanOut(ctx, runID, true)
					return
				}
				outer.serverSideTerminalFanOut(ctx, runID, status, run)
			}
			if opts.fanOutSink != nil {
				// The claimed transaction runs this on the outer service only after COMMIT.
				*opts.fanOutSink = fanOut
			} else {
				fanOut(s)
			}
			return SubmitInputResult{ServerSide: true}, nil
		}
		// Live poller: the worker will consume this verdict. Enqueue it AND stamp the
		// deliberate-stop signal in one statement (PRD #33 Decision 3) via the
		// dedicated CreateStopVerdictInput CTE, so the signal is never lost
		// independently of the input that requested it. stopKindFor is always non-empty
		// here (kind is cancel/reject_plan). The stamp lands while the run is still
		// non-terminal; the client's terminal-guarded isStoppedRun ignores it until the
		// run reaches failed/cancelled.
		// PRD #503 M3: the shared CTE stamps stop_reason unconditionally, but the reason
		// belongs on a CANCEL only. Pass the operator's optional reason for a cancel;
		// NULL for reject_plan, whose reason lives in failure_reason via the M2 path (the
		// server-side reject branch above) — double-writing would contradict that split.
		var stopReason pgtype.Text // NULL for reject_plan
		if kind == "cancel" {
			stopReason = stopReasonParam(body)
		}
		// Strip NUL from the body co-written to run_user_inputs.body in the SAME INSERT:
		// a NUL in a text column raises Postgres 22021, which would abort the whole CTE and
		// silently drop the cancel/reject verdict (the stop_reason sanitizing above would be
		// moot if this INSERT never lands). NUL is never meaningful in an operator message.
		cleanBody, _ := stripNUL(body)
		// PRD #1795 M2: a reject_plan row is stamped with its gate binding in the same statement,
		// and an expected revision (reject_plan only; cancel never carries one) joins the UPDATE
		// predicate, so a mismatch stamps no stop_kind and enqueues nothing.
		if _, err := s.q.CreateStopVerdictInput(ctx, store.CreateStopVerdictInputParams{
			RunID: runID, Kind: kind, Body: pgconv.TextOrNull(cleanBody), StopKind: pgconv.TextOrNull(stopKindFor(kind)), StopReason: stopReason,
			ExpectedGateRevision: pgconv.Int8Ptr(opts.ExpectedGateRevision),
			ClientRef:            opts.clientRefParam(),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Issue #5068: a cancel blocked behind the expiry finds the run terminal; a reject
				// is told the plan expired. Both before the generic not-written answer.
				if perr := s.stopVerdictPlanExpired(ctx, userID, runID, kind); perr != nil {
					return SubmitInputResult{}, perr
				}
				return SubmitInputResult{}, s.verdictNotWritten(ctx, userID, runID, opts.ExpectedGateRevision, ErrRunNotFound)
			}
			if store.IsPlanExpired(err) {
				return SubmitInputResult{}, planExpiredFor(kind)
			}
			return SubmitInputResult{}, err
		}
		return SubmitInputResult{ServerSide: false}, nil
	}

	// A revise_plan (PRD #41) is a plain enqueue like follow_up/approve_plan — no
	// stop signal, no server-side transition — but it is capped: at most
	// PlanMaxRevisions persisted revisions per run. The cap spans ALL revise_plan rows
	// (no consumed_at filter), so a consumed revision still counts toward it.
	//
	// The cap check and the enqueue are ONE statement, and — since #106 — the check is
	// a predicate on runs.revise_count inside the UPDATE that bumps it, not a count of
	// run_user_inputs. That distinction is the fix, not a detail: a lock on `runs` never
	// covered a count of a DIFFERENT table, because READ COMMITTED gives the blocked
	// caller a refreshed view of the LOCKED ROW only, not a refreshed snapshot. Two
	// concurrent submits — e.g. web + Slack on the same single-owner gate racing at
	// N-1 — could both slip past and persist an N+1th row, measured 100/100 with the
	// interleave forced. They now cannot. No row = the cap is already reached. The
	// terminal-run guard above already blocks a revise on a finished run.
	//
	// This branch is the SOLE writer of revise_plan rows, which is what keeps the counter
	// and the rows in step; a second writer added later would defeat the cap silently —
	// rows the counter never sees, with nothing going red.
	//
	// 🔴 THAT INVARIANT IS ONLY PARTLY GUARDED, and the parts are worth naming exactly,
	// because an earlier version of this comment credited a test that cannot see it at
	// all. Measured 2026-07-29:
	//
	//   - a second writer added INSIDE this branch, or replacing the capped call, is
	//     caught by TestSubmitInputRevisePlanEnqueuesPlain (service_test.go) — it asserts
	//     CreateRunInput was not called for a revise_plan;
	//   - a NEW SQL query that inserts a 'revise_plan' literal is caught by
	//     store.TestOnlyOneQueryInsertsRevisePlanRows;
	//   - a writer added ELSEWHERE IN GO, reusing the generic CreateRunInput query, is
	//     caught by NOTHING. Adding one left the whole `go test -count=1 ./...` gate green
	//     (43 packages ok, 0 FAIL). Note 00074's CHECK permits 'revise_plan' through
	//     CreateRunInput, whose kind is a bare parameter, so the only thing between the
	//     two writers is the early return below.
	//
	// If you are adding a revise_plan write anywhere else: bump runs.revise_count in the
	// same statement, or the cap stops meaning anything.
	if kind == "revise_plan" {
		cleanBody, _ := stripNUL(body)
		row, err := s.q.CreateRunReviseInputIfUnderCap(ctx, store.CreateRunReviseInputIfUnderCapParams{
			RunID: runID, Body: pgconv.TextOrNull(cleanBody), MaxRevisions: int32(s.p.PlanMaxRevisions), //nolint:gosec // G115: PlanMaxRevisions is a small bounded config int (env PLAN_MAX_REVISIONS), never near int32 range
			ExpectedGateRevision: pgconv.Int8Ptr(opts.ExpectedGateRevision),
			ClientRef:            opts.clientRefParam(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// PRD #1795 M2: with an expected revision a 0-row result is either the cap or a
			// revision mismatch; the re-read tells them apart. Without one it is the cap.
			return SubmitInputResult{}, s.reviseNotWritten(ctx, userID, runID, opts.ExpectedGateRevision)
		}
		if err != nil {
			return SubmitInputResult{}, mapPlanExpired(err)
		}
		return SubmitInputResult{ServerSide: false, ID: row.ID, CreatedAt: row.CreatedAt.Time}, nil
	}

	// A plain steering input (follow_up, or a nil-selection approve_plan handled above):
	// enqueue for the worker with no stop signal and no runs-row touch.
	return s.enqueueRunInput(ctx, runID, kind, body)
}

// serverSideTerminalFanOut is the post-write fan-out of a server-side cancel/reject: broadcast,
// notify, judge enqueue, scope-settle and checkpoint settle. It runs only after the terminal
// write committed, on the service that owns the broadcaster and lifecycle callbacks. Every step
// is best-effort and never fails the operator's action.
func (s *Service) serverSideTerminalFanOut(ctx context.Context, runID uuid.UUID, status string, run store.Run) {
	if s.bcast != nil {
		s.bcast.PublishState(runID, status)
	}
	s.notify(runID, status) // cancelled → origin restore; failed (reject) → origin restore
	// PRD #46 Decision 2: a server-side plan REJECT commits the run to 'failed',
	// a judged status — enqueue a judge on it. A server-side CANCEL commits
	// 'cancelled', which the enqueue gate filters out. Best-effort, gated inside.
	s.maybeEnqueueJudgeByID(ctx, runID)
	// PRD #634 follow-up: a server-side cancel/reject on a scope-directed run commits
	// terminal outside SetState, so settle the pending scope audit row here too (it would
	// otherwise stay "active" forever). Best-effort — must never fail the operator's cancel.
	// Guarded on the run carrying a directive so it is a no-op when there is none.
	if run.ScopeCeiling.Valid {
		if _, setErr := s.q.SettleScopeInputDisposition(ctx, store.SettleScopeInputDispositionParams{
			RunID: runID, Disposition: pgconv.TextOrNull("declined"),
		}); setErr != nil {
			slog.Warn("settle scope input disposition (server-side cancel/reject)", "run", runID, "error", setErr)
		}
	}
	// PRD #1030 M4 / PRD #1810 M1: a server-side cancel/reject commits the run
	// terminal OUTSIDE SetState (no live worker to route the cleanup through the state
	// report), so settle the checkpoint ref here too: retained while a custody hold of
	// the run is open, else deleted CAS on its tip. Runs after the terminal write
	// committed; the forge call is dispatched off this goroutine and never delays or
	// fails the operator's cancel. Kind-gated to checkpoint-eligible runs in the helper.
	s.retainOrDeleteCheckpoint(ctx, runID, run.Kind, run.IssueIid)
}

// enqueueGateApproval writes a selection-less approve_plan verdict through
// CreateGateVerdictInput (PRD #1795 M2), which locks the run row and stamps the verdict with
// the plan-gate binding it was sent against. expected is the D5 expected revision (nil = none);
// a mismatch returns pgx.ErrNoRows and writes nothing.
func (s *Service) enqueueGateApproval(ctx context.Context, run store.Run, body string, expected *int64, clientRef pgtype.UUID) (SubmitInputResult, store.RunUserInput, error) {
	cleanBody, _ := stripNUL(body)
	row, err := s.q.CreateGateVerdictInput(ctx, store.CreateGateVerdictInputParams{
		RunID: run.ID, Body: pgconv.TextOrNull(cleanBody), ExpectedGateRevision: pgconv.Int8Ptr(expected), ClientRef: clientRef,
	})
	if err != nil {
		return SubmitInputResult{}, store.RunUserInput{}, mapPlanExpired(err)
	}
	return SubmitInputResult{ServerSide: false, ID: row.ID, CreatedAt: row.CreatedAt.Time}, row, nil
}

// enqueueRunInput writes a plain worker-bound input row (no stop signal, no runs-row
// touch) and returns the created row (PRD #95 S2) so the handler can surface id +
// created_at for a follow_up's optimistic reconcile. It never writes a plan-gate verdict
// (approve_plan / reject_plan / revise_plan): those are stamped with their gate binding by
// the dedicated verdict queries (PRD #1795 M2).
func (s *Service) enqueueRunInput(ctx context.Context, runID uuid.UUID, kind, body string) (SubmitInputResult, error) {
	cleanBody, _ := stripNUL(body)
	row, err := s.q.CreateRunInput(ctx, store.CreateRunInputParams{
		RunID: runID, Kind: kind, Body: pgconv.TextOrNull(cleanBody),
	})
	if err != nil {
		return SubmitInputResult{}, mapFollowupFinalizingErr(err)
	}
	return SubmitInputResult{ServerSide: false, ID: row.ID, CreatedAt: row.CreatedAt.Time}, nil
}

// cancelPendingOutcomeRun applies the owner's explicit discard of a run's pending terminal
// outcome (PRD #1391 Run B M3d, D13). It is reached only after RunHasPendingOutcomeLease confirmed
// the run has a journaled+leased outcome on its worker AND the owner set discard_pending_outcome,
// so it is the atomic no-live-poller cancel the PRD's D13 resolution describes.
//
// It runs the single row-locking CancelRunServerSideWithPendingOutcome (whose WHERE re-checks the
// pending-outcome predicate) INSIDE a transaction that first takes the run's FOR UPDATE lock —
// mirroring SetState's fenced-transition wrapper — so a replayed terminal SetState and this cancel
// resolve on the run's row lock rather than on a stale Go-side read: whichever takes the lock first
// wins, and the loser observes the winner's committed row. Ownership is re-checked UNDER the lock
// (a foreign run is hidden as ErrRunNotFound, matching the pre-lock GetRun — no admin bypass, so an
// admin_ro token can never cancel), closing the same TOCTOU completion_decision closes. A tx-less
// deployment (fake-store unit tests, txBeginner unwired) falls back to the same single UPDATE via
// s.q, then owner-scoped re-reads the run after a 0-row result.
//
// A 0-row guarded cancel is ambiguous: a replayed terminal SetState may have won, or the pending
// lease may merely have expired, rotated or cleared while the run stayed active. Success is correct
// only for the terminal winner; an active run returns ErrOutcomePendingCancelRaced so the owner can
// re-read and retry instead of being told a cancellation happened when it did not.
func (s *Service) cancelPendingOutcomeRun(ctx context.Context, userID uuid.UUID, run store.Run, body string) (SubmitInputResult, error) {
	runID := run.ID
	params := store.CancelRunServerSideWithPendingOutcomeParams{ID: runID, UserID: userID, StopReason: stopReasonParam(body)}
	var rows int64
	if s.txBeginner != nil {
		tx, err := s.txBeginner.Begin(ctx)
		if err != nil {
			return SubmitInputResult{}, err
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback(ctx)
			}
		}()
		qtx := store.New(tx)
		locked, err := qtx.GetRunByIDForUpdate(ctx, runID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return SubmitInputResult{}, ErrRunNotFound
			}
			return SubmitInputResult{}, err
		}
		if locked.UserID != userID {
			return SubmitInputResult{}, ErrRunNotFound
		}
		rows, err = qtx.CancelRunServerSideWithPendingOutcome(ctx, params)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if rows == 0 {
			current, readErr := qtx.GetRunByIDForUpdate(ctx, runID)
			if readErr != nil {
				if errors.Is(readErr, pgx.ErrNoRows) {
					return SubmitInputResult{}, ErrRunNotFound
				}
				return SubmitInputResult{}, readErr
			}
			if current.UserID != userID {
				return SubmitInputResult{}, ErrRunNotFound
			}
			if !terminalStatuses[current.Status] {
				return SubmitInputResult{}, ErrOutcomePendingCancelRaced
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return SubmitInputResult{}, err
		}
		committed = true
	} else {
		var err error
		rows, err = s.q.CancelRunServerSideWithPendingOutcome(ctx, params)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if rows == 0 {
			current, readErr := s.GetRun(ctx, userID, runID)
			if readErr != nil {
				return SubmitInputResult{}, readErr
			}
			if !terminalStatuses[current.Status] {
				return SubmitInputResult{}, ErrOutcomePendingCancelRaced
			}
		}
	}
	if rows == 0 {
		return SubmitInputResult{ServerSide: true}, nil
	}
	if s.bcast != nil {
		s.bcast.PublishState(runID, "cancelled")
	}
	s.notify(runID, "cancelled") // cancelled → origin restore
	// A server-side CANCEL commits 'cancelled', which the judge-enqueue gate filters out — this
	// mirrors the ordinary server-side cancel path (best-effort, gated inside).
	s.maybeEnqueueJudgeByID(ctx, runID)
	// PRD #634 follow-up: a server-side cancel on a scope-directed run commits terminal outside
	// SetState, so settle the pending scope audit row here too (best-effort; must never fail the
	// operator's cancel). Guarded on the run carrying a directive.
	if run.ScopeCeiling.Valid {
		if _, setErr := s.q.SettleScopeInputDisposition(ctx, store.SettleScopeInputDispositionParams{
			RunID: runID, Disposition: pgconv.TextOrNull("declined"),
		}); setErr != nil {
			slog.Warn("settle scope input disposition (pending-outcome discard cancel)", "run", runID, "error", setErr)
		}
	}
	// PRD #1030 M4 / PRD #1810 M1: a server-side cancel commits the run terminal OUTSIDE SetState,
	// so settle the checkpoint ref here too: retained while a custody hold is open, else deleted
	// CAS on its tip (kind-gated in the helper).
	s.retainOrDeleteCheckpoint(ctx, runID, run.Kind, run.IssueIid)
	return SubmitInputResult{ServerSide: true}, nil
}

// approveMilestoneAttempts bounds submitApproval's write attempts when an unbound approve keeps
// losing the race with a republished milestone list (issue #2680).
const approveMilestoneAttempts = 3

// submitApproval enqueues an approve_plan carrying an agent selection (PRD #37):
// validate against the run's real roster, then write the run's agent_source /
// agent_exclusions and the worker-bound input body in one statement, so the row can
// never disagree with what the worker was told to use.
//
// The body is the SERVER's canonical encoding of the validated selection, never the
// client's text: the worker parses it back with parseAgentSelection, and a raw
// pass-through would hand an unvalidated string to the process that builds the
// agent map.
func (s *Service) submitApproval(ctx context.Context, userID uuid.UUID, run store.Run, sel AgentSelection, expected *int64, overrideCaps bool, clientRef pgtype.UUID) (SubmitInputResult, store.RunUserInput, error) {
	exclusions, err := encodeJSONArray(sel.Exclusions)
	if err != nil {
		return SubmitInputResult{}, store.RunUserInput{}, fmt.Errorf("encode agent exclusions: %w", err)
	}
	body, err := json.Marshal(AgentSelection{Source: sel.Source, Exclusions: orEmpty(sel.Exclusions)})
	if err != nil {
		return SubmitInputResult{}, store.RunUserInput{}, fmt.Errorf("encode agent selection: %w", err)
	}
	// Issue #2680: the contract below is built in Go from a snapshot read of the milestone
	// source, but CreateApprovePlanInput freezes the source as it is at WRITE time. The query
	// therefore refuses (pgx.ErrNoRows, nothing written) when the source it would freeze is not
	// the ContractSource this attempt built from, and an UNBOUND approve re-reads and tries again
	// against the refreshed run, at most approveMilestoneAttempts times. A bound approve is not
	// retried: its refusal is answered as a gate-revision mismatch (verdictNotWritten) and the
	// client refetches.
	for attempt := 1; ; attempt++ {
		roster, err := s.rosterFor(ctx, run, sel.Source, nil)
		if err != nil {
			return SubmitInputResult{}, store.RunUserInput{}, err
		}
		if err := validateSelection(sel, roster); err != nil {
			return SubmitInputResult{}, store.RunUserInput{}, err
		}
		// The capability approval gate (capabilityGate) is enforced UPSTREAM in SubmitInput for
		// every approve_plan — both the selection-bearing path that reaches here and the
		// nil-selection plain-enqueue path — so a plan can never be approved onto a worker that
		// cannot run it, whichever path the client used. A retry re-runs it below (#2680).
		// Issue #260 instrumentation: capture the live milestone freeze state on both sides of
		// the approve-time freeze so a future human-gated dev-cluster run reveals what
		// CreateApprovePlanInput saw. Best-effort: a snapshot read error is logged at Warn and
		// NEVER aborts the approve.
		before, beforeErr := s.q.GetRunMilestoneFreezeSnapshot(ctx, run.ID)
		if beforeErr != nil {
			slog.Warn("workersvc: approve-freeze pre-read failed", "run_id", run.ID, "error", beforeErr)
		}
		// PRD #1226 M1 (D1): build the structural completion contract to freeze at the SAME
		// approve freeze, ONLY for an interlocked run (completion_contract_version stamped at
		// CreateRun). Build it from the SAME milestone source the query freezes —
		// COALESCE(milestones_frozen, milestones_candidate) — preferring the fresh `before`
		// snapshot read just above (so it matches what the freeze reads a line later), falling
		// back to the run snapshot if that read failed. The query still guards the assignment
		// (freezes once, only when contract IS NULL), so a re-approve never re-freezes. A
		// non-interlocked run passes NULL and stays legacy. A build error is best-effort:
		// log and pass NULL rather than fail the human approve (mirrors the #260 instrumentation).
		//
		// Issue #2680: a refusable attempt (the same interlocked, not-yet-frozen condition) also
		// passes the exact source bytes the contract was built from as ContractSource, NIL
		// included (nil = "I saw no source", so a candidate published meanwhile is refused and
		// retried rather than frozen beside an empty-criteria contract), and keeps passing it when
		// the build fails so that best-effort NULL-contract path never loops.
		var (
			completionContract []byte
			contractSource     []byte
		)
		refusable := run.CompletionContractVersion.Valid && len(run.CompletionContract) == 0
		if refusable {
			frozenSrc := run.MilestonesFrozen
			candidateSrc := run.MilestonesCandidate
			if beforeErr == nil {
				frozenSrc = before.MilestonesFrozen
				candidateSrc = before.MilestonesCandidate
			}
			src := frozenSrc
			if len(src) == 0 {
				src = candidateSrc
			}
			if len(src) > 0 {
				contractSource = src
			}
			contract, cerr := buildCompletionContract(src)
			if cerr != nil {
				slog.Warn("workersvc: build completion contract at approve failed", "run_id", run.ID, "error", cerr)
			} else {
				completionContract = contract
			}
		}
		// PRD #1795 M2: the row is stamped with the gate binding of the row the UPDATE locked, and
		// an expected revision joins the UPDATE predicate: a mismatch returns pgx.ErrNoRows having
		// written no selection, no milestone/contract/budget freeze and no input.
		row, err := s.q.CreateApprovePlanInput(ctx, store.CreateApprovePlanInputParams{
			RunID: run.ID, Body: pgconv.TextOrNull(string(body)), AgentSource: pgconv.TextOrNull(sel.Source), AgentExclusions: exclusions,
			CompletionContract:   completionContract,
			ContractSource:       contractSource,
			ExpectedGateRevision: pgconv.Int8Ptr(expected),
			ClientRef:            clientRef,
			// PRD #122 M2 (Decision 5/5b): the budget-scaling config the freeze reads to derive
			// this run's effective budget from its frozen milestone count, atomically with the
			// candidate→frozen copy. IDEMPOTENT via COALESCE — a re-gate resume re-supplies the
			// same config and never changes a budget frozen once.
			RunMaxIterations:         int32(s.p.RunMaxIterations), //nolint:gosec // G115: RunMaxIterations is a small bounded config int (env RUN_MAX_ITERATIONS), never near int32 range
			RunTimeoutSeconds:        int32(s.p.RunTimeout.Seconds()),
			MilestoneBudgetCap:       milestoneBudgetCap,
			SizeBudgetFactorL:        sizeBudgetFactorL,
			BudgetWallCeilingSeconds: budgetDurationSeconds(s.p.RunWallCeiling),
		})
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) || expected != nil || !refusable {
				return SubmitInputResult{}, store.RunUserInput{}, mapPlanExpired(err)
			}
			// An unbound refusal on a refusable attempt is the #2680 source predicate (the
			// unbound path has no other refusal besides a vanished run, which the re-read below
			// tells apart). The re-read runs on every refusal, the last included, so a run that
			// vanished or finished is classified as such rather than as source contention.
			refreshed, gerr := s.GetRun(ctx, userID, run.ID)
			if gerr != nil {
				return SubmitInputResult{}, store.RunUserInput{}, gerr // ErrRunNotFound stays a 404
			}
			if refreshed.PlanExpiredAt.Valid {
				return SubmitInputResult{}, store.RunUserInput{}, ErrPlanExpired
			}
			if terminalStatuses[refreshed.Status] {
				return SubmitInputResult{}, store.RunUserInput{}, ErrRunTerminal
			}
			// Out of attempts: the milestone list keeps moving.
			if attempt >= approveMilestoneAttempts {
				return SubmitInputResult{}, store.RunUserInput{}, ErrApprovalMilestonesMoved
			}
			if refreshed.Status != "awaiting_approval" {
				// The run left the gate mid-approve: the caller must re-read and decide again.
				return SubmitInputResult{}, store.RunUserInput{}, ErrApprovalMilestonesMoved
			}
			// The republished plan may carry new required_capabilities; the upstream gate ran
			// against the old row, so re-run it (the owner override bypasses it, as upstream).
			if !overrideCaps {
				if cerr := s.capabilityGate(ctx, refreshed); cerr != nil {
					return SubmitInputResult{}, store.RunUserInput{}, cerr
				}
			}
			run = refreshed
			continue
		}
		after, afterErr := s.q.GetRunMilestoneFreezeSnapshot(ctx, run.ID)
		if afterErr != nil {
			slog.Warn("workersvc: approve-freeze post-read failed", "run_id", run.ID, "error", afterErr)
		}
		// Issue #260: emit ONE structured log capturing what the approve-time freeze saw at the
		// live instant. Approves are human-gated and rare, so this logs unconditionally. The
		// pathological signature is the #260 bug SHAPE specifically — a candidate WAS present at
		// the pre-read yet frozen came out NULL after the freeze — raised to Warn with a stable
		// signature field for alerting. A 0-milestone LEGACY run correctly freezes NULL from a NULL
		// candidate (see CreateApprovePlanInput's own comment), so it must NOT trip the signature,
		// or every no-milestone approve would drown the real signal; hence the before-candidate
		// guard, not a bare after-frozen-empty test. (Issue #1626: a 0-milestone INTERLOCKED run's
		// candidate is the explicit `[]` (planMilestonesParam), which freezes `[]`: non-empty bytes
		// on both sides, so it does not trip the signature either.)
		logArgs := []any{
			"run_id", run.ID,
			"before_frozen", string(before.MilestonesFrozen),
			"before_candidate", string(before.MilestonesCandidate),
			"before_updated_at", before.UpdatedAt.Time,
			"after_frozen", string(after.MilestonesFrozen),
			"after_updated_at", after.UpdatedAt.Time,
		}
		if afterErr == nil && beforeErr == nil && len(before.MilestonesCandidate) > 0 && len(after.MilestonesFrozen) == 0 {
			slog.Warn("workersvc: approve-time milestone freeze", append(logArgs, "signature", "approve_froze_null")...)
		} else {
			slog.Info("workersvc: approve-time milestone freeze", logArgs...)
		}
		// Populated AFTER validateSelection accepted the selection: only a valid, accepted
		// guard-role exclusion warrants the owner heads-up (PRD #319 M3).
		return SubmitInputResult{ServerSide: false, ExcludedGuardRoles: excludedGuardRoles(sel)}, row, nil
	}
}

// capabilityGate is the AUTHORITATIVE, server-side PRD #84 M4 4c approval gate. A run at
// awaiting_approval is owned by exactly one worker (run.WorkerID); if that worker's EFFECTIVE
// capabilities do not satisfy the run's plan-time-inferred (and M2 repo-hinted)
// required_capabilities, the approve is BLOCKED (a *CapabilityUnmetError → 409) so a plan can
// never be approved onto a worker that cannot run it. The effective-caps fold —
// worker.capabilities ∪ {docker if docker_enabled} — is the SAME one fn_worker_can_claim
// (migration 00142) and CountOnlineWorkersSatisfyingCaps apply, so approve and claim never
// disagree. Gated by the capability-aware kill-switch (default ON), identically to the
// claim/health paths: with the flag OFF the fleet claims best-effort, so there is no
// eligibility to enforce and this stays silent. Called from submitInput for every approve_plan
// (both the selection and nil-selection paths) so the gate has no bypass — EXCEPT the owner
// override path (SubmitInputWithCapabilityOverride), which skips this gate deliberately and
// clears required_capabilities AFTER a successful approve (OverrideRunRequiredCapabilities).
func (s *Service) capabilityGate(ctx context.Context, run store.Run) error {
	if len(run.RequiredCapabilities) == 0 || !s.capabilityAwareOn(ctx) {
		return nil
	}
	effective, err := s.effectiveOwningWorkerCaps(ctx, run)
	if err != nil {
		return err
	}
	if unmet := capability.Unmet(run.RequiredCapabilities, effective); len(unmet) > 0 {
		return &CapabilityUnmetError{Unmet: unmet}
	}
	return nil
}

// effectiveOwningWorkerCaps folds the run's OWNING worker's effective capability set the
// SAME way fn_worker_can_claim and CountOnlineWorkersSatisfyingCaps do — via the shared
// capability.EffectiveWorkerCaps (the Go mirror of SQL fn_effective_worker_caps, single
// source since #512 M5) — the worker's stored capabilities plus `docker` when
// docker_enabled — so the PRD #84 M4 4c
// approval gate and the claim gate evaluate the identical set and can never disagree. A run
// with no owning worker (no awaiting_approval run reaches submitApproval without one) folds
// to the empty set, which fails CLOSED: every required capability is then unmet, matching
// the claim path's fail direction. A GetWorkerByID error (including the worker having been
// deleted) propagates as an error rather than silently opening the gate.
func (s *Service) effectiveOwningWorkerCaps(ctx context.Context, run store.Run) ([]string, error) {
	if !run.WorkerID.Valid {
		return nil, nil
	}
	wkr, err := s.q.GetWorkerByID(ctx, uuid.UUID(run.WorkerID.Bytes))
	if err != nil {
		return nil, err
	}
	return capability.EffectiveWorkerCaps(wkr.Capabilities, wkr.DockerEnabled.Valid && wkr.DockerEnabled.Bool), nil
}

// OverrideRunRequiredCapabilities backs the PRD #84 M4 4c user override ("run without the
// capability", Decision 12): it clears the run's inferred/hinted required_capabilities. The
// clear is owner- AND awaiting_approval-scoped in SQL, so a non-owner runID or a run outside
// the plan gate is a silent no-op (0 rows). It is called from submitInput's override path
// AFTER the approve has validated and enqueued (the gate is bypassed for that path), so the
// clear runs ONLY on a successful approve — a failed approve leaves the requirement intact
// and the retry stays gated. v1 clears the WHOLE set (repo hint + inferred); a
// hint-vs-inference split is a future refinement (Decision 6/12), and no runtime security
// boundary is bypassed — the §300 guardrail still denies docker USE on a daemon-less worker
// at run time.
//
// PRD #1795 M2: gateRevision scopes the clear to the plan-gate revision the approve was bound to
// (0 for a legacy pre-migration gate), so a clear that lands after a newer gate was published is
// a no-op rather than clearing requirements of a plan the owner never saw.
func (s *Service) OverrideRunRequiredCapabilities(ctx context.Context, userID, runID uuid.UUID, gateRevision int64) error {
	_, err := s.q.ClearRunRequiredCapabilities(ctx, store.ClearRunRequiredCapabilitiesParams{ID: runID, UserID: userID, GateRevision: gateRevision})
	return err
}

// AnswerBody is the wire shape of an `answer` steering input (PRD #88 M1). It is
// JSON rather than the bare prose every other kind carries, because an answer must
// name the QUESTION it answers — `approve_plan` already establishes the JSON-body
// idiom, so this is in keeping rather than novel.
//
// One shape, every surface: the web and CLI construct it directly, and the Slack
// replier (whose inbound is free text) resolves the thread anchor to the open
// question id and constructs the same JSON server-side. There is deliberately not a
// second, text-only contract for Slack.
type AnswerBody struct {
	// QuestionID names the question this answers. Compared for equality against the
	// run's open_question_id; never parsed for meaning.
	QuestionID string `json:"question_id"`
	// Answers is index-aligned with the question payload's `questions` array. Free
	// text is always allowed, including where the question offered options.
	Answers []string `json:"answers"`
}

// submitAnswer records an answer to the clarification question a run is parked on
// (PRD #88 M1). Four things happen here that do not happen for any other kind, and
// each closes a failure the others do not:
//
//  1. The run must actually be parked. See the caller's comment.
//  2. A malformed body is REJECTED, deliberately unlike parseAgentSelection's
//     fallback-to-a-safe-default. There, a default is genuinely safe (the run's own
//     agents). Here the whole point of the payload is to identify what is being
//     answered, so accepting an unidentifiable answer IS the harm — it would resolve
//     whatever question happens to be open.
//  3. The named question must be the one currently open. This is the stale-answer
//     guard, and it is keyed on identity precisely because it must survive a requeue:
//     a worker death re-queues and re-parks the run, so any clock- or arrival-ordinal
//     key would reject an answer the user correctly submitted before the death.
//  4. The text is scrubbed, and an oversized submission is rejected, not truncated
//     (D-G, #3136). #88 is the feature that makes the agent
//     ASK the user for information, which is exactly the prompt that elicits a
//     credential paste — and the question text itself is attacker-influenceable, so an
//     injected repo file can make the lead ask for a PAT "to continue". Slack's
//     inbound path already scrubbed; web and CLI did not. Doing it here means every
//     surface inherits it.
func (s *Service) submitAnswer(ctx context.Context, run store.Run, body string) (SubmitInputResult, error) {
	return submitAnswerOn(ctx, s.q, run, body)
}

// answerInputWriter is the one query submitAnswerOn needs: the pool-bound Store for the
// web and CLI path, a transaction-bound *store.Queries for SubmitAnswers.
type answerInputWriter interface {
	CreateRunAnswerInput(ctx context.Context, arg store.CreateRunAnswerInputParams) (store.RunUserInput, error)
}

// submitAnswerOn is submitAnswer's body over a caller-chosen query handle. See submitAnswer
// for the contract; the validation, scrubbing and write are identical whichever handle runs it.
func submitAnswerOn(ctx context.Context, q answerInputWriter, run store.Run, body string) (SubmitInputResult, error) {
	if run.Status != "awaiting_input" {
		return SubmitInputResult{}, ErrRunNotAwaitingInput
	}
	// NOTE on calling this "belt-and-braces": it is only redundant with the identity
	// check below BECAUSE the worker clears its open-question id when a park settles
	// (RunRunner.askUser's settle) and SetRunRunning clears the column. If either
	// stopped, a run could sit non-parked while still naming a question, and this
	// status check would become the only thing rejecting an answer to it.
	var ab AnswerBody
	if err := json.Unmarshal([]byte(body), &ab); err != nil {
		return SubmitInputResult{}, fmt.Errorf("%w: body must be JSON {question_id, answers}", ErrInvalidAnswer)
	}
	qid := strings.TrimSpace(ab.QuestionID)
	if qid == "" {
		return SubmitInputResult{}, fmt.Errorf("%w: question_id is required", ErrInvalidAnswer)
	}
	// A run parked with no open question id cannot be resumed by any answer
	// (SetRunRunning's guard is unsatisfiable), so an equality test against "" must
	// never pass. SetState rejects an empty id at the park, making this unreachable —
	// it is here because "unreachable" is a claim about another function.
	if !run.OpenQuestionID.Valid || run.OpenQuestionID.String == "" || qid != run.OpenQuestionID.String {
		return SubmitInputResult{}, ErrStaleAnswer
	}
	if len(ab.Answers) > maxAnswerCount {
		return SubmitInputResult{}, fmt.Errorf("%w: at most %d answers", ErrInvalidAnswer, maxAnswerCount)
	}
	answers := make([]string, 0, len(ab.Answers))
	total, largest, largestRunes := 0, 0, -1
	for i, a := range ab.Answers {
		clean, _ := stripNUL(a)
		scrubbed := secretscrub.Scrub(clean)
		n := utf8.RuneCountInString(scrubbed)
		total += n
		if n > largestRunes {
			largest, largestRunes = i, n
		}
		answers = append(answers, scrubbed)
	}
	if total > maxAnswerTotalRunes {
		return SubmitInputResult{}, &AnswerTotalTooLongError{Total: total, Limit: maxAnswerTotalRunes, Largest: largest + 1, Count: len(answers)}
	}
	// Re-encode from the server's own validated values rather than storing the
	// caller's raw text, the same rule submitApproval follows: what the worker reads
	// back is what the server checked, not what the client sent.
	encoded, err := json.Marshal(AnswerBody{QuestionID: qid, Answers: answers})
	if err != nil {
		return SubmitInputResult{}, fmt.Errorf("encode answer: %w", err)
	}
	row, err := q.CreateRunAnswerInput(ctx, store.CreateRunAnswerInputParams{
		RunID: run.ID, Body: pgconv.TextOrNull(string(encoded)), QuestionID: pgconv.TextOrNull(qid),
	})
	if err != nil {
		return SubmitInputResult{}, err
	}
	return SubmitInputResult{ServerSide: false, ID: row.ID, CreatedAt: row.CreatedAt.Time}, nil
}

// orEmpty makes a nil slice marshal as `[]`, never `null` — the worker's
// parseAgentSelection accepts both, but the persisted body is also what a human
// reads in the inputs table.
func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// stopKindFor maps a deliberate-stop steering kind to the stop signal stamped on the
// run (PRD #33): a cancel verdict is 'cancelled', a plan reject is 'plan_rejected', a
// graceful interactive wind-down (PRD #517 M4) is 'stopped'. Only cancel/reject_plan/
// stop reach it (the stop-verdict branches of SubmitInput); the server owns this mapping
// so the signal never depends on the reason string the worker later reports.
// clampInt clamps v into [lo, hi]. Callers guarantee lo <= hi (PRD #634 M2 passes
// len(completed) <= len(frozen)); if not, hi wins (the upper bound is returned).
func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// submitScopeCeiling writes runs.scope_ceiling + the kind='scope' audit row in one
// statement (PRD #634 M2) and returns the resolved ceiling so m5's CLI can report the
// clamped value. The ceiling is written as a REAL value even when 0 (complete nothing
// further) — pgInt4 nulls a 0 (which would read as "unbounded"), so the Int4 is built
// directly here. The audit body is NUL-stripped to avoid Postgres 22021 aborting the CTE;
// disposition is left NULL (the worker settles it in m4). No stop_kind is stamped.
// The statement refuses a terminal run in SQL (issue #1399: the caller's status check is an
// unlocked read, and a concurrent terminal transition can commit first); that 0-row refusal
// surfaces as pgx.ErrNoRows and is mapped to ErrRunTerminal.
func (s *Service) submitScopeCeiling(ctx context.Context, run store.Run, ceiling int, auditBody string, stopping ...bool) (SubmitInputResult, error) {
	if s.txBeginner != nil {
		tx, err := s.txBeginner.Begin(ctx)
		if err != nil {
			return SubmitInputResult{}, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		q := store.New(tx)
		current, err := q.GetRunByIDForUpdate(ctx, run.ID)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if current.UserID != run.UserID {
			return SubmitInputResult{}, ErrRunNotFound
		}
		if len(stopping) > 0 && stopping[0] && current.HoldReason.Valid && current.HoldReason.String == "codex_policy_hold" {
			return SubmitInputResult{}, ErrProviderHoldStopUnavailable
		}
		priorFrozen, _ := canonicalRawJSON(run.MilestonesFrozen)
		currentFrozen, _ := canonicalRawJSON(current.MilestonesFrozen)
		if current.ContractRevision != run.ContractRevision || current.GateRevision != run.GateRevision || !bytes.Equal(priorFrozen, currentFrozen) {
			return SubmitInputResult{}, ErrReconciliationConflict
		}
		if terminalStatuses[current.Status] {
			return SubmitInputResult{}, ErrRunTerminal
		}
		if len(stopping) > 0 && stopping[0] && current.Status == "paused" &&
			current.HoldReason.Valid && current.HoldReason.String == "iteration_budget_exhausted" {
			return SubmitInputResult{}, &iterationHoldStopError{}
		}
		frozen, err := DecodeMilestones(current.MilestonesFrozen)
		if err != nil {
			return SubmitInputResult{}, err
		}
		completed, err := DecodeMilestoneIDs(current.MilestonesCompleted)
		if err != nil {
			return SubmitInputResult{}, err
		}
		requested := ceiling
		if len(stopping) > 0 && stopping[0] {
			requested = len(completed)
		}
		ceiling = clampInt(requested, len(completed), len(frozen))
		if len(stopping) > 0 && stopping[0] {
			_, reason, hasReason := strings.Cut(auditBody, ": ")
			auditBody = fmt.Sprintf("stop → finalize %d completed milestone(s), start no further", ceiling)
			if hasReason {
				auditBody += ": " + reason
			}
		} else {
			auditBody = fmt.Sprintf("scope ceiling → complete through milestone %d of %d", ceiling, len(frozen))
		}
		if ceiling != requested {
			auditBody += fmt.Sprintf(" (clamped from %d)", requested)
		}
		locked := s.boundClaimControlService(q)
		result, err := locked.submitScopeCeiling(ctx, current, ceiling, auditBody)
		if err != nil {
			return SubmitInputResult{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return SubmitInputResult{}, err
		}
		return result, nil
	}
	frozen, err := DecodeMilestones(run.MilestonesFrozen)
	if err != nil {
		return SubmitInputResult{}, err
	}
	completed, err := DecodeMilestoneIDs(run.MilestonesCompleted)
	if err != nil {
		return SubmitInputResult{}, err
	}
	ceiling = clampInt(ceiling, len(completed), len(frozen))
	cleanBody, _ := stripNUL(auditBody)
	// ceiling is clampInt'd into [len(completed), len(frozen)] by the caller, so it is a
	// small non-negative milestone count. The explicit int32 bound makes that provable to
	// the integer-conversion analyzers (gosec G115 / CodeQL go/incorrect-integer-conversion)
	// at the cast, mirroring task.go's budget-iters guard; the >MaxInt32 arm is unreachable
	// for a milestone count and falls back to 0 ("complete nothing further"), the safe direction.
	ceil32 := int32(0)
	if ceiling >= 0 && ceiling <= math.MaxInt32 {
		ceil32 = int32(ceiling)
	}
	if _, err := s.q.CreateScopeCeilingInput(ctx, store.CreateScopeCeilingInputParams{
		RunID:        run.ID,
		ScopeCeiling: pgtype.Int4{Int32: ceil32, Valid: true},
		Body:         pgconv.TextOrNull(cleanBody),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SubmitInputResult{}, ErrRunTerminal
		}
		return SubmitInputResult{}, err
	}
	c := ceiling
	return SubmitInputResult{ServerSide: false, ScopeCeiling: &c}, nil
}

// submitExtend ADDS secs to runs.budget_extension_seconds AND writes the kind='extend' audit
// row in one CTE (PRD #1189 M1), returning the new total extension and the run's projected
// wall-clock deadline. secs and capSeconds arrive as plain ints — the caller parsed the body
// and bounded them to secs ∈ [60, capSeconds] with capSeconds ≤ 604800 — so the int32 casts
// here are provable to the integer-conversion analyzers (gosec G115 / CodeQL), and receiving
// them across this function boundary is what keeps gosec G109 (a strconv.Atoi result converted
// to int32) from firing, exactly as submitScopeCeiling does for its ceiling. The projected
// total and deadline are computed from the already-fetched run BEFORE the CTE so the write
// stays one statement and needs no read-back. A 0-row CTE (terminal / untimed kind / over the
// per-request cap / over the total-time limit) yields pgx.ErrNoRows, mapped to the specific 409
// by extendRefusalReason over that row.
//
// exp is nil for the web and CLI callers: no expectation is written and the audit body is the
// one they have always had. The Slack card's Extend passes the state its press was drawn against
// (extendExpectations); then the statement also matches only a row still in that state, the audit
// body names the exact seconds and "from Slack", and a 0-row result is ErrExtendStale with no
// re-read (a re-read after a refusal would answer from a row the press never decided on).
func (s *Service) submitExtend(ctx context.Context, run store.Run, secs, capSeconds int, exp *extendExpectations) (SubmitInputResult, error) {
	secs32, cap32 := int32(0), int32(0)
	if secs >= 0 && secs <= math.MaxInt32 {
		secs32 = int32(secs)
	}
	if capSeconds >= 0 && capSeconds <= math.MaxInt32 {
		cap32 = int32(capSeconds)
	}
	// The audit body records only the applied DELTA and the cap — never a projected total or
	// deadline computed from the pre-write run row. CreateExtendInput adds @secs to the row's
	// CURRENT budget_extension_seconds atomically, so a total derived from run.BudgetExtensionSeconds
	// can be stale under concurrent extends; the committed total (newTotal) is the only source of
	// truth, and the running total is reconstructable from the run row plus these delta rows.
	auditBody := fmt.Sprintf("extend +%s (max %s per extension)", extendDurationLabel(secs), extendDurationLabel(capSeconds))
	params := store.CreateExtendInputParams{
		ID:                       run.ID,
		Secs:                     secs32,
		Cap:                      cap32,
		BaseWallUpperSeconds:     s.baseWallUpperSeconds(),
		FinalizeAllowanceSeconds: WallParkFinalizeSeconds,
		MaxWallSeconds:           MaxRunWallSeconds,
	}
	if exp != nil {
		auditBody = cardExtendAuditBody("extend", secs, capSeconds)
		params.ExpectedExtensionSeconds = pgtype.Int4{Int32: exp.extensionSeconds, Valid: true}
		params.RequireRunning = pgtype.Bool{Bool: exp.requireRunning, Valid: true}
		params.ExpectedStartedAt = exp.startedAt
		params.ExpectedWallSeconds = exp.wallSeconds
		params.ExpectedPausedSeconds = exp.pausedSeconds
		params.ExpectedFinalizeSeconds = exp.finalizeSeconds
	}
	params.Body = pgconv.TextOrNull(auditBody)
	newTotal, err := s.q.CreateExtendInput(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if exp != nil {
				return SubmitInputResult{}, ErrExtendStale
			}
			return SubmitInputResult{}, s.extendRefusal(run, secs, capSeconds)
		}
		return SubmitInputResult{}, err
	}
	// Deadline is computed from the COMMITTED total (newTotal), not run.BudgetExtensionSeconds+secs,
	// so two concurrent extends can never return a DeadlineAt that disagrees with ExtensionSeconds.
	deadline := RunDeadline(run.StartedAt, run.BudgetWallSeconds, run.BudgetPausedSeconds, run.Kind, run.Interactive, run.Status, s.p.RunTimeout, newTotal, run.BudgetFinalizeSeconds)
	nt := int(newTotal)
	return SubmitInputResult{ServerSide: false, ExtensionSeconds: &nt, DeadlineAt: deadline}, nil
}

// extendAndResumeWallPark applies the owner's Extend on a budget_exhausted wall park (PRD #1497 M1,
// D7): add @secs of wall-clock time AND resume, in ONE statement (ExtendAndResumeWallPark). It banks
// the overrun so the extension buys @secs of active run-time (exactly @secs when the park landed at
// or past the deadline), clears the hold, drops the released worker (D19), and writes the extend +
// resume audit rows. A refused statement returns no row (pgx.ErrNoRows); wallParkExtendRefusal then
// re-reads the run to name why, and nothing is published or notified. The projected deadline is
// computed from the POST-update budget row the statement returns (it has banked the overrun and the
// parked interval into budget_paused_seconds); Resumed is true so the CLI says the run resumed.
// Callers have already validated secs in [60, capSeconds].
//
// exp and sink are nil for the web and CLI callers: no expectation is written, the audit body is
// the one they have always had, a refused statement is worded by wallParkExtendRefusal, and the
// queued transition is published inline. The Slack card's Extend passes the park it was drawn
// against (extendExpectations: the audit body names the exact seconds and "from Slack", and a
// 0-row result is ErrExtendStale with no re-read) and a sink: its service is a transaction-bound
// facade with no broadcaster, so the publication is handed to the sink and the caller runs it on
// the real service after COMMIT.
func (s *Service) extendAndResumeWallPark(ctx context.Context, userID uuid.UUID, run store.Run, secs, capSeconds int, exp *extendExpectations, sink *func(*Service)) (SubmitInputResult, error) {
	secs32, cap32 := int32(0), int32(0)
	if secs >= 0 && secs <= math.MaxInt32 {
		secs32 = int32(secs)
	}
	if capSeconds >= 0 && capSeconds <= math.MaxInt32 {
		cap32 = int32(capSeconds)
	}
	auditBody := fmt.Sprintf("extend and resume +%s (max %s per extension)", extendDurationLabel(secs), extendDurationLabel(capSeconds))
	params := store.ExtendAndResumeWallParkParams{
		ID:                       run.ID,
		UserID:                   userID,
		Secs:                     secs32,
		Cap:                      cap32,
		BaseWallUpperSeconds:     s.baseWallUpperSeconds(),
		FinalizeAllowanceSeconds: WallParkFinalizeSeconds,
		MaxWallSeconds:           MaxRunWallSeconds,
		GlobalTimeoutSeconds:     int32(s.p.RunTimeout.Seconds()),
	}
	if exp != nil {
		auditBody = cardExtendAuditBody("extend and resume", secs, capSeconds)
		params.ExpectedExtensionSeconds = pgtype.Int4{Int32: exp.extensionSeconds, Valid: true}
		params.ExpectedStatusSince = exp.statusSince
	}
	params.Body = pgconv.TextOrNull(auditBody)
	row, err := s.q.ExtendAndResumeWallPark(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if exp != nil {
				return SubmitInputResult{}, ErrExtendStale
			}
			return SubmitInputResult{}, s.wallParkExtendRefusal(ctx, userID, run, secs, capSeconds)
		}
		return SubmitInputResult{}, err
	}
	// The run is back to queued; publish the transition through the same fan-out the other
	// park->queued transitions use, so the web/Slack observers see the resume.
	publishQueued := func(svc *Service) {
		if svc.bcast != nil {
			svc.bcast.PublishState(run.ID, "queued")
		}
		svc.notify(run.ID, "queued")
	}
	if sink != nil {
		*sink = publishQueued
	} else {
		publishQueued(s)
	}
	// Deadline comes from the post-update row: the statement banked the overrun and the parked
	// interval into budget_paused_seconds, which the pre-update run snapshot does not carry.
	deadline := RunDeadline(row.StartedAt, row.BudgetWallSeconds, row.BudgetPausedSeconds, run.Kind, run.Interactive, "running", s.p.RunTimeout, row.BudgetExtensionSeconds, row.BudgetFinalizeSeconds)
	nt := int(row.BudgetExtensionSeconds)
	return SubmitInputResult{ServerSide: false, ExtensionSeconds: &nt, DeadlineAt: deadline, Resumed: true}, nil
}

// wallParkExtendRefusal names why ExtendAndResumeWallPark matched no row. The statement's guards
// (status/hold, per-request cap, total-time limit, cross_check plan-check eligibility) all collapse
// into "0 rows", and the run snapshot the caller holds can be stale, so it re-reads the run and
// classifies from the fresh row: terminal, no longer a budget_exhausted park, over the total-time
// room (or the per-request cap), a cross_check that can no longer resume, else a concurrent change. A re-read failure is returned as is.
func (s *Service) wallParkExtendRefusal(ctx context.Context, userID uuid.UUID, run store.Run, secs, capSeconds int) error {
	cur, err := s.GetRun(ctx, userID, run.ID)
	if err != nil {
		return err
	}
	switch {
	case terminalStatuses[cur.Status]:
		return ErrRunTerminal
	case cur.Status != "paused" || !cur.HoldReason.Valid || cur.HoldReason.String != "budget_exhausted":
		return ErrWallParkChanged
	case secs > capSeconds || secs > s.extensionRoom(cur):
		return s.extendRefusal(cur, secs, capSeconds)
	case cur.Kind == runkind.CrossCheck:
		return ErrWallParkCrossCheckIneligible
	default:
		return ErrWallParkChanged
	}
}

// stopWallPark applies the owner's Stop on a budget_exhausted wall park of a milestone issue run
// (PRD #1497 M1, D9): cap the scope at the completed count, grant the one-time 1800s finalize
// allowance, bank the overrun, and resume — in ONE statement (StopWallPark) — so the re-claimed
// worker finalizes the completed milestones into a merge request. A 0-row CTE means the allowance
// was already granted (or the run left the eligible state in a race) -> the 409 naming the remaining
// choices. Returns the resolved scope ceiling and Resumed=true. Callers have already confirmed the
// run is a milestone issue run with >= 1 completed milestone and the allowance unused.
func (s *Service) stopWallPark(ctx context.Context, userID uuid.UUID, run store.Run, completedCount int) (SubmitInputResult, error) {
	ceiling32 := int32(0)
	if completedCount >= 0 && completedCount <= math.MaxInt32 {
		ceiling32 = int32(completedCount)
	}
	auditBody := fmt.Sprintf("stop at the wall → finalize %d completed milestone(s), start no further (finalize allowance %s)",
		completedCount, extendDurationLabel(1800))
	if _, err := s.q.StopWallPark(ctx, store.StopWallParkParams{
		ID:                   run.ID,
		UserID:               userID,
		ScopeCeiling:         ceiling32,
		GlobalTimeoutSeconds: int32(s.p.RunTimeout.Seconds()),
		Body:                 pgconv.TextOrNull(auditBody),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SubmitInputResult{}, ErrWallParkStopUnavailable
		}
		return SubmitInputResult{}, err
	}
	if s.bcast != nil {
		s.bcast.PublishState(run.ID, "queued")
	}
	s.notify(run.ID, "queued")
	c := completedCount
	return SubmitInputResult{ServerSide: false, ScopeCeiling: &c, Resumed: true}, nil
}

// pauseRefusalReason turns a 0-row CreatePauseInput into the specific 409 the owner sees
// (PRD #1190 M1), decided from the already-loaded run row — the two causes CreatePauseInput's
// allowlist predicate collapses into "0 rows". Status first: a non-running run is a park with
// its own stopped clock (Decision 6), so the message names the status. Otherwise the kind or
// interactivity is outside the allowlist (Decision 7), so it names why per kind. The returned
// *PauseRefusedError unwraps to the matching sentinel (→ 409) and carries the sentence the
// handler surfaces verbatim.
func pauseRefusalReason(run store.Run) error {
	if run.Status != "running" {
		return &PauseRefusedError{
			Msg:      fmt.Sprintf("run is %s; the clock is already stopped", run.Status),
			Sentinel: ErrPauseNotRunning,
		}
	}
	var why string
	switch {
	case run.Kind == runkind.Chat:
		why = "chat runs already park between turns"
	case run.Kind == runkind.Task && run.Interactive:
		why = "interactive tasks park after each turn"
	case run.Kind == runkind.Judge || run.Kind == runkind.MRRework || run.Kind == runkind.CIFix:
		why = "judge, mr_rework and ci_fix runs are short and finish on their own"
	case run.Kind == runkind.Job:
		why = "job runs never park; cancel the job instead"
	default:
		why = "pause is not supported for this run"
	}
	return &PauseRefusedError{Msg: why, Sentinel: ErrPauseNotSupported}
}

// runExtensionCap reads the per-run extension cap from the run-health settings reader (PRD
// #1189 M1). A nil reader (a deployment or test that never wired settings) reads as 0 —
// extending disabled — the same fail-safe direction as a nil healthSettings disabling the
// whole detector. Production wires it via SetHealthSettings alongside the health thresholds.
func (s *Service) runExtensionCap(ctx context.Context) (int, error) {
	if s.healthSettings == nil {
		return 0, nil
	}
	return s.healthSettings.RunExtensionCapSeconds(ctx)
}

// extendAdmission is the admission both `extend` arms of submitInputForRun (the generic one and
// the budget_exhausted wall park's) run before their write, in this order: the body is a whole
// number of seconds of at least 60 (ErrInvalidExtension, before the cap is read); the per-request
// cap is read (a read error is returned as is) and 0 means extending is off (ErrExtendDisabled);
// a request over the cap (ErrExtensionCapExceeded) and a request over the room left under
// MaxRunWallSeconds (ErrExtensionLimitReached) are refused through extendRefusal, which words them
// from run. It returns secs and the cap as plain ints, in [60, cap], so the writes' int32 casts
// stay in range.
func (s *Service) extendAdmission(ctx context.Context, run store.Run, body string) (secs, capSeconds int, err error) {
	secs, err = strconv.Atoi(strings.TrimSpace(body))
	if err != nil || secs < 60 || secs > math.MaxInt32 {
		return 0, 0, ErrInvalidExtension
	}
	capSeconds, err = s.runExtensionCap(ctx)
	if err != nil {
		return 0, 0, err
	}
	if capSeconds == 0 {
		return 0, 0, ErrExtendDisabled
	}
	// secs is user input. The cap is per request: a request larger than it can never be applied, so
	// it is reported as a cap violation here. After this, secs ∈ [60, capSeconds], keeping every
	// int32 cast in the writes and the DB arithmetic in range.
	if secs > capSeconds {
		return 0, 0, s.extendRefusal(run, secs, capSeconds)
	}
	// A request beyond the room left under MaxRunWallSeconds can never apply either (the write's
	// SQL enforces the same bound atomically; this names it without a write).
	if secs > s.extensionRoom(run) {
		return 0, 0, s.extendRefusal(run, secs, capSeconds)
	}
	return secs, capSeconds, nil
}

// extendExpectations is the state a Slack card's Extend press was drawn against, handed to
// submitExtend or extendAndResumeWallPark so the write applies only to a row still in that state.
// Passing it also marks the write as a card write: its audit body names the exact seconds
// (cardExtendAuditBody) and a 0-row result is ErrExtendStale. A nil *extendExpectations is the web
// and CLI behaviour, unchanged.
type extendExpectations struct {
	// extensionSeconds is the budget_extension_seconds the card saw.
	extensionSeconds int32
	// requireRunning refuses a row that is not running (an active extend).
	requireRunning bool
	// startedAt, wallSeconds, pausedSeconds and finalizeSeconds are the inputs of the deadline the
	// card quoted (an active extend). An invalid value is no constraint; a wallSeconds of -1
	// expects a NULL budget_wall_seconds.
	startedAt       pgtype.Timestamptz
	wallSeconds     pgtype.Int4
	pausedSeconds   pgtype.Int4
	finalizeSeconds pgtype.Int4
	// statusSince is the park's own timestamp (a wall-park extend).
	statusSince pgtype.Timestamptz
}

// cardExtendAuditBody is the audit row body of a card Extend: the exact seconds applied, which a
// whole-minute label would round away (a step of 1559 seconds is room left under the total-time
// limit, not a whole number of minutes), and where the press came from. The cap keeps the label
// the web bodies use.
func cardExtendAuditBody(verb string, secs, capSeconds int) string {
	return fmt.Sprintf("%s +%s (%ds, from Slack; max %s per extension)", verb, wallLimitLabel(secs), secs, extendDurationLabel(capSeconds))
}

// baseWallUpperSeconds is the service-side wall reserve for extension admission:
// max(current RunTimeout, current RunWallCeiling, MaxRunWallCeiling), in seconds. The extend
// predicates take GREATEST of it and the persisted budget_wall_seconds. It does not cap the
// served total after a later configuration increase.
func (s *Service) baseWallUpperSeconds() int32 {
	return budgetDurationSeconds(max(s.p.RunTimeout, s.p.RunWallCeiling, MaxRunWallCeiling))
}

// extensionRoom is ExtensionRoomSeconds for a loaded run row under this service's config.
func (s *Service) extensionRoom(run store.Run) int {
	return ExtensionRoomSeconds(run.BudgetWallSeconds, run.BudgetExtensionSeconds, run.BudgetFinalizeSeconds, s.p.RunTimeout, s.p.RunWallCeiling)
}

// extendRefusal is extendRefusalReason under this service's config.
func (s *Service) extendRefusal(run store.Run, secs, capSeconds int) error {
	return extendRefusalReason(run, secs, capSeconds, s.p.RunTimeout, s.p.RunWallCeiling)
}

// ExtensionRoomSeconds is how many more seconds extension admission permits under the retained
// MaxRunWallSeconds limit. It mirrors the SQL predicate in CreateExtendInput /
// ExtendAndResumeWallPark and is the same arithmetic:
//
//	room = MaxRunWallSeconds - wallUpper - finalizeUpper - extension, clamped at 0
//
// wallUpper is the admission reserve: max(persisted budget_wall_seconds when set, current
// runTimeout, current wallCeiling, MaxRunWallCeiling). The 72h reserve covers later plan scaling
// of a NULL wall or a RUN_WALL_CEILING increase within its validated range. A later RUN_TIMEOUT
// increase above 72h can still raise the served total for a NULL-wall run; that larger total is
// honored without clamping by shared chunked monotonic relative timers (#2761), not capped here.
// finalizeUpper is max(finalize, WallParkFinalizeSeconds): the one-time Stop allowance is reserved
// before it is granted. Existing extensions consume admission room. Pure; the SQL is authoritative.
func ExtensionRoomSeconds(wall pgtype.Int4, ext, finalize int32, runTimeout, wallCeiling time.Duration) int {
	wallUpper := int(budgetDurationSeconds(max(runTimeout, wallCeiling, MaxRunWallCeiling)))
	if wall.Valid {
		wallUpper = max(wallUpper, int(wall.Int32))
	}
	finalizeUpper := max(int(finalize), WallParkFinalizeSeconds)
	return max(0, MaxRunWallSeconds-wallUpper-finalizeUpper-int(ext))
}

// extendRefusalReason turns a 0-row CreateExtendInput (or, via wallParkExtendRefusal, a 0-row
// ExtendAndResumeWallPark) into the specific 409 the owner sees (PRD #1189 M1), decided from a
// loaded run row (the caller's snapshot, or a fresh re-read) - the causes the CTE's predicate
// collapses into "0 rows". Terminal first (the run is dead, the clock is already stopped),
// then a kind that never times out (chat/judge, or an interactive task - the runWallClock
// exclusion set), then the per-request cap (secs > capSeconds), then the residual cause: the
// extension-admission room under MaxRunWallSeconds. Same accepted TOCTOU as pauseRefusalReason:
// a run that changed between GetRun and the CTE is reported as the guard the stale row suggests.
func extendRefusalReason(run store.Run, secs, capSeconds int, runTimeout, wallCeiling time.Duration) error {
	if terminalStatuses[run.Status] {
		return ErrRunTerminal
	}
	if run.Kind == runkind.Chat || run.Kind == runkind.Judge || run.Interactive {
		return fmt.Errorf("%w (a %s run has no wall-clock timeout)", ErrExtendNotTimed, run.Kind)
	}
	// PRD #1908 D-E: a job's wall-clock limit is fixed at creation and the run fails at it, so it
	// is never extended (CreateExtendInput's SQL kind list would otherwise admit it).
	if run.Kind == runkind.Job {
		return fmt.Errorf("%w (a job run's wall-clock limit is fixed at creation)", ErrExtendNotTimed)
	}
	if secs > capSeconds {
		return fmt.Errorf("%w: +%s is more than the %s maximum per extension", ErrExtensionCapExceeded,
			extendDurationLabel(secs), extendDurationLabel(capSeconds))
	}
	room := ExtensionRoomSeconds(run.BudgetWallSeconds, run.BudgetExtensionSeconds, run.BudgetFinalizeSeconds, runTimeout, wallCeiling)
	return fmt.Errorf("%w: +%s would take this run past the %s limit on total run time (%s left)", ErrExtensionLimitReached,
		extendDurationLabel(secs), wallLimitLabel(MaxRunWallSeconds), wallLimitLabel(room))
}

// extendDurationLabel renders a whole-second extension duration tersely for an audit body or
// a 409 message: "2h", "1h30m", "45m". PRD #1189 extensions are whole minutes (>= 60s), so
// sub-minute seconds are not shown.
func extendDurationLabel(secs int) string {
	if secs < 0 {
		secs = 0
	}
	h := secs / 3600
	m := (secs % 3600) / 60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%dh%dm", h, m)
	case h > 0:
		return fmt.Sprintf("%dh", h)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

// wallLimitLabel renders a total-time duration with every non-zero unit, seconds included
// ("24d 20h 31m 23s"), for the MaxRunWallSeconds limit and the room left under it, which are
// not whole minutes.
func wallLimitLabel(secs int) string {
	if secs <= 0 {
		return "0s"
	}
	var parts []string
	for _, u := range []struct {
		n    int
		unit string
	}{{86400, "d"}, {3600, "h"}, {60, "m"}, {1, "s"}} {
		if q := secs / u.n; q > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", q, u.unit))
			secs -= q * u.n
		}
	}
	return strings.Join(parts, " ")
}

func stopKindFor(kind string) string {
	switch kind {
	case "cancel":
		return "cancelled"
	case "reject_plan":
		return "plan_rejected"
	case "stop":
		return "stopped"
	default:
		return ""
	}
}

// AnswerTotalTooLongError is the ErrInvalidAnswer refusal for answers whose combined length
// is over maxAnswerTotalRunes. It is typed so a caller (the Slack modal) can name the limit and
// the overage; Error() is the text the HTTP 400 carries. Total and Limit are in runes, Largest is
// the 1-based index of the longest answer.
type AnswerTotalTooLongError struct {
	Total, Limit, Largest, Count int
}

func (e *AnswerTotalTooLongError) Error() string {
	return fmt.Sprintf("%s: answers total %d runes, over the %d-rune limit (largest is answer %d of %d); shorten and resend",
		ErrInvalidAnswer.Error(), e.Total, e.Limit, e.Largest, e.Count)
}

// Unwrap keeps errors.Is(err, ErrInvalidAnswer) true.
func (e *AnswerTotalTooLongError) Unwrap() error { return ErrInvalidAnswer }
