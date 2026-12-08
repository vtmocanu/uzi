package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// statePlanApprovalExpired is the worker state report (issue #5068, feature
// plan_approval_expiry_v1) a worker sends when its plan-approval timer expires on an unanswered
// ordinary plan gate. The server decides the outcome in one typed transaction: the run ends
// 'cancelled' (stop_reason 'plan approval timed out'), never 'failed', unless an owner verdict
// won the race. It is a wire-enum value, not a credential.
const statePlanApprovalExpired = "plan_approval_expired"

// PlanApprovalExpiryFeature is the worker-protocol feature token advertised unconditionally; a
// worker sends the report ONLY after seeing it, because an older api 400s the unknown state and
// field.
const PlanApprovalExpiryFeature = "plan_approval_expiry_v1"

// PlanApprovalExpiryStopReason is the stop_reason the expiry terminal stamps.
const PlanApprovalExpiryStopReason = "plan approval timed out"

// Terminal outcomes the ACK of a report whose run ended 'cancelled', and the /inputs terminal
// cancelled reply, carry so the worker can tell a plan expiry from an owner cancel.
const (
	TerminalOutcomePlanExpiry  = "plan_expiry"
	TerminalOutcomeOwnerCancel = "owner_cancel"
)

// TerminalOutcomeFor is the provenance of a cancelled run: plan_expiry when the expiry terminal
// wrote it (runs.plan_expired_at is set), owner_cancel otherwise. It is "" for a run that is not
// cancelled.
func TerminalOutcomeFor(run store.Run) string {
	if run.Status != "cancelled" {
		return ""
	}
	if run.PlanExpiredAt.Valid {
		return TerminalOutcomePlanExpiry
	}
	return TerminalOutcomeOwnerCancel
}

// PlanApprovalExpiry is the plan_approval_expiry field of a plan_approval_expired report: the gate
// revision the worker's timer was armed against.
type PlanApprovalExpiry struct {
	GateRevision int64 `json:"gate_revision"`
}

// The refusal reasons of a plan_approval_expired report; they are the wire values of the handler's
// 409 `reason` field. A stale claim keeps the existing stale_claim disposition.
const (
	PlanExpiryReasonGateChanged    = "gate_changed"
	PlanExpiryReasonOwnerVerdict   = "owner_verdict"
	PlanExpiryReasonRefused        = "expiry_refused"
	PlanExpiryReasonVerdictPending = "verdict_pending"
)

var (
	// ErrPlanExpiryGateChanged refuses the expiry: the run is not awaiting_approval at the reported
	// gate revision any more (a re-presented, resumed or finished gate).
	ErrPlanExpiryGateChanged = errors.New("the plan gate changed before the approval expired")
	// ErrPlanExpiryOwnerVerdict refuses the expiry: an owner cancel, stop or reject stamped a
	// stop_kind first, so the owner's verdict decides the run.
	ErrPlanExpiryOwnerVerdict = errors.New("an owner verdict is already stamped on this run")
	// ErrPlanExpiryRefused is every other refusal (no receipts capability, no transaction seam).
	ErrPlanExpiryRefused = errors.New("plan approval expiry refused")
	// ErrPlanExpiryVerdictPending refuses the expiry: an approve or revise for this gate committed
	// before the expiry statement's snapshot and is still undelivered or unapplied.
	ErrPlanExpiryVerdictPending = errors.New("an approve or revise for this gate is pending")

	// ErrPlanExpired answers a late owner plan verdict (approve, revise or reject; a late cancel answers
	// ErrRunTerminal instead) that lost the
	// race to the plan-approval expiry terminal: nothing was written. The handler maps it to 409
	// plan_expired.
	ErrPlanExpired = errors.New("The plan approval expired and the run was cancelled; this decision was not applied.") //nolint:staticcheck // ST1005: the user-facing sentence is the specified message
)

// PlanApprovalExpiryRefusalReason maps a refusal error to its wire reason. It returns ("", false)
// for every other error so stale-claim and generic handling stay with the caller.
func PlanApprovalExpiryRefusalReason(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrPlanExpiryGateChanged):
		return PlanExpiryReasonGateChanged, true
	case errors.Is(err, ErrPlanExpiryOwnerVerdict):
		return PlanExpiryReasonOwnerVerdict, true
	case errors.Is(err, ErrPlanExpiryRefused):
		return PlanExpiryReasonRefused, true
	case errors.Is(err, ErrPlanExpiryVerdictPending):
		return PlanExpiryReasonVerdictPending, true
	default:
		return "", false
	}
}

// planExpiredFor is the answer for a verdict kind that lost the race to the expiry: a cancel finds
// the run terminal (the existing ErrRunTerminal), every other kind is ErrPlanExpired.
func planExpiredFor(kind string) error {
	if kind == "cancel" {
		return ErrRunTerminal
	}
	return ErrPlanExpired
}

// mapPlanExpired translates the plan-expiry guard's SQLSTATE (UZ417, raised by
// run_user_inputs_plan_expired_trg) into ErrPlanExpired and passes every other error through
// unchanged. It is applied at every verdict writer call site.
func mapPlanExpired(err error) error {
	if store.IsPlanExpired(err) {
		return ErrPlanExpired
	}
	return err
}

// validatePlanApprovalExpiryShape rejects plan_approval_expiry on any other status, and the status
// without a positive claim_generation, a positive gate_revision and messages_through_seq. It never
// touches the database, so a malformed report is a 400 before any lock is taken.
func validatePlanApprovalExpiryShape(req StateRequest) error {
	if req.State != statePlanApprovalExpired {
		if req.PlanApprovalExpiry != nil {
			return fmt.Errorf("%w: plan_approval_expiry is valid only on %s", ErrInvalidState, statePlanApprovalExpired)
		}
		return nil
	}
	if req.ClaimGeneration == nil || *req.ClaimGeneration <= 0 {
		return fmt.Errorf("%w: %s requires a positive claim_generation", ErrInvalidState, statePlanApprovalExpired)
	}
	if req.PlanApprovalExpiry == nil || req.PlanApprovalExpiry.GateRevision <= 0 {
		return fmt.Errorf("%w: %s requires plan_approval_expiry with a positive gate_revision", ErrInvalidState, statePlanApprovalExpired)
	}
	if req.MessagesThroughSeq == nil {
		return fmt.Errorf("%w: %s requires messages_through_seq", ErrInvalidState, statePlanApprovalExpired)
	}
	return nil
}

// expirePlanApproval applies the plan_approval_expired report. It is reached from setState with
// no transaction, takes the worker and run row locks itself (beginClaimMutation) and REQUIRES a real
// transaction: with no transaction seam nothing can serialize against a racing owner verdict, so it
// refuses (expiry_refused) rather than decide. Under the locks, in order:
//
//  1. replay: the run is already cancelled by the expiry terminal for this worker and generation,
//     answered applied (a lost ACK converges);
//  2. a changed or released claim is ErrStaleClaim (the existing stale_claim disposition);
//  3. a run that is not awaiting_approval at the reported revision is gate_changed;
//  4. a stamped stop_kind is owner_verdict;
//  5. a worker without the input_receipts_v1 capability is expiry_refused;
//  6. the terminal message fence runs with the report's messages_through_seq. A miss keeps the
//     fence's own typed answer (messages_pending, or gap_unrecoverable), which the worker already
//     handles on terminal reports by filling the hole and re-reporting; that is closer than
//     gate_changed, which would tell the worker the gate moved when it did not;
//  7. CancelRunByWorkerPlanExpiry runs as a SEPARATE statement after the locks (see its SQL
//     comment); 0 rows is verdict_pending and writes nothing.
//
// The transaction commits before the reply; the post-commit fan-out mirrors the stop_kind='cancelled'
// arm of the failed report.
func (s *Service) expirePlanApproval(ctx context.Context, wkr store.Worker, runID uuid.UUID, req StateRequest) (store.Run, bool, error) {
	if s.txBeginner == nil {
		owned, err := s.runOwnedByWorker(ctx, runID, wkr)
		if err != nil {
			return store.Run{}, false, err
		}
		return owned, false, ErrPlanExpiryRefused
	}
	gen, rev := *req.ClaimGeneration, req.PlanApprovalExpiry.GateRevision
	locked, owned, tx, err := s.beginClaimMutation(ctx, wkr, runID, req.ClaimGeneration)
	if err != nil {
		return store.Run{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if owned.WorkerID.Valid && owned.WorkerID.Bytes == wkr.ID && owned.ClaimGeneration == gen &&
		owned.Status == "cancelled" && owned.PlanExpiredAt.Valid {
		if err := tx.Commit(ctx); err != nil {
			return owned, false, err
		}
		return owned, true, nil
	}
	if owned.ClaimGeneration != gen || owned.ClaimReleasedAt.Valid {
		return owned, false, ErrStaleClaim
	}
	if owned.Status != "awaiting_approval" || owned.GateRevision != rev {
		return owned, false, ErrPlanExpiryGateChanged
	}
	if owned.StopKind.Valid && owned.StopKind.String != "" {
		return owned, false, ErrPlanExpiryOwnerVerdict
	}
	if !slices.Contains(wkr.ProtocolCapabilities, capability.InputReceiptsV1) {
		return owned, false, ErrPlanExpiryRefused
	}
	if err := locked.terminalMessageFence(ctx, locked.q, runID, owned, req); err != nil {
		return owned, false, err
	}
	rows, err := locked.q.CancelRunByWorkerPlanExpiry(ctx, store.CancelRunByWorkerPlanExpiryParams{
		ID: runID, WorkerID: pgconv.UUID(wkr.ID), ClaimGeneration: gen, GateRevision: rev,
	})
	if err != nil {
		return store.Run{}, false, err
	}
	if rows == 0 {
		return owned, false, ErrPlanExpiryVerdictPending
	}
	if err := tx.Commit(ctx); err != nil {
		return owned, false, err
	}
	run, err := s.runOwnedByWorker(context.WithoutCancel(ctx), runID, wkr)
	if err != nil {
		return store.Run{}, false, err
	}
	s.planExpiryFanOut(context.WithoutCancel(ctx), wkr, run)
	return run, true, nil
}

// planExpiryFanOut is the post-commit fan-out of an applied expiry, mirroring what a committed
// cancelled transition of the failed report does: publish the state, notify the lifecycle, settle a
// scope directive, tear down an ephemeral worker and settle the checkpoint ref. A cancelled run is
// never judged, so no judge is enqueued. Every step is best-effort and never fails the report.
func (s *Service) planExpiryFanOut(ctx context.Context, wkr store.Worker, run store.Run) {
	runID := run.ID
	if s.bcast != nil {
		s.bcast.PublishState(runID, run.Status)
	}
	s.notify(runID, run.Status)
	if run.ScopeCeiling.Valid {
		if _, err := s.q.SettleScopeInputDisposition(ctx, store.SettleScopeInputDispositionParams{
			RunID: runID, Disposition: pgconv.TextOrNull("declined"),
		}); err != nil {
			slog.Warn("settle scope input disposition (plan expiry)", "run", runID, "error", err)
		}
	}
	if wkr.Ephemeral {
		lease, err := s.currentEphemeralLease(ctx)
		if err != nil {
			slog.Warn("ephemeral teardown on plan expiry: read ephemeral lease; leaving the worker to the reaper", "run", runID, "worker", wkr.ID, "error", err)
		} else {
			s.maybeTeardownEphemeral(ctx, wkr, run, false, lease)
		}
	}
	s.retainOrDeleteCheckpoint(ctx, runID, run.Kind, run.IssueIid)
}

// runPlanExpired reports whether the run's plan approval expired (runs.plan_expired_at is set). A
// read error is false, so the caller keeps its existing handling.
func (s *Service) runPlanExpired(ctx context.Context, runID uuid.UUID) bool {
	run, err := s.q.GetRunByID(ctx, runID)
	return err == nil && run.PlanExpiredAt.Valid
}
