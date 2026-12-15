package workersvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// EvalWallFeature is the worker-protocol feature token (issue #5142) the api advertises unconditionally: it
// serves GET and POST /api/worker/runs/{id}/eval-wall, and marks every eval trial claim wall_extendable. A
// worker reads and acknowledges a raised wall ONLY after seeing it, because an older api 404s the routes. It
// is the same token as the worker capability capability.EvalWallExtendV1 (the worker's side of the pair).
const EvalWallFeature = capability.EvalWallExtendV1

// EvalTrialMaxWallSeconds is the longest per-trial wall limit an eval can carry (24 days). The worker arms a
// setTimeout for deadline - Date.now() and refuses a delay over 2^31-1 ms (about 24.8 days), so this ceiling
// keeps about 20.5 h of margin for clock lag between the database and the worker. It also bounds the in-turn
// wall a trial claim carries (Config.RunTimeoutSeconds), so that wall is never shorter than the eval timer.
const EvalTrialMaxWallSeconds = 2_073_600

// The 400 refusals of the eval-wall routes. A stale claim, whatever its cause, is ErrStaleClaim (409).
var (
	// ErrEvalWallGenerationInvalid is a missing or non-positive claim_generation. The routes always need the
	// generation of the claim the worker holds.
	ErrEvalWallGenerationInvalid = errors.New("eval wall request needs the held claim_generation")
	// ErrEvalWallDeadlineInvalid is a deadline that is not an RFC3339 time.
	ErrEvalWallDeadlineInvalid = errors.New("eval wall deadline is not an RFC3339 time")
	// ErrEvalWallDeadlineLate is an armed or refused deadline later than the trial's current deadline: the
	// worker cannot have armed or refused something the server never set.
	ErrEvalWallDeadlineLate = errors.New("eval wall deadline is later than the trial's current deadline")
	// ErrEvalWallRefusedOrder is a refused deadline that is not later than the armed one.
	ErrEvalWallRefusedOrder = errors.New("eval wall refused deadline must be later than the armed deadline")
)

// EvalWallState is the body of GET /api/worker/runs/{id}/eval-wall. DeadlineAt is the trial's current wall
// deadline, serialized exactly like the claim payload's eval_trial.wall_deadline_at (a time.Time in UTC, so
// RFC3339Nano), and is the string a worker echoes back as armed_deadline_at. AckRequested reports a pending
// extension delivery for this trial at this claim generation.
type EvalWallState struct {
	DeadlineAt      time.Time `json:"deadline_at"`
	ClaimGeneration int64     `json:"claim_generation"`
	AckRequested    bool      `json:"ack_requested"`
}

// EvalWallAckRequest is the strict body of POST /api/worker/runs/{id}/eval-wall: the deadline the worker armed
// (the exact deadline_at string it read) and, when it declined to arm a later one, the refused deadline.
type EvalWallAckRequest struct {
	ClaimGeneration   int64   `json:"claim_generation"`
	RegisterNonce     string  `json:"register_nonce"`
	ArmedDeadlineAt   string  `json:"armed_deadline_at"`
	RefusedDeadlineAt *string `json:"refused_deadline_at,omitempty"`
}

type evalWallReader interface {
	GetEvalWallForWorker(context.Context, store.GetEvalWallForWorkerParams) (store.GetEvalWallForWorkerRow, error)
}

// evalWallIdentityCurrent is the worker check setEvalTrialState applies, with the registration nonce required
// and the sent nonce compared: the worker row the call read has the authenticated snapshot's user, registration
// nonce and token hash, and the nonce the worker sent is that registration's. A missing sent nonce, or a
// worker with no registration nonce, never matches, so it is a stale claim like any other mismatch.
func evalWallIdentityCurrent(snapshot store.Worker, sentNonce string, userID uuid.UUID, nonce pgtype.Text, tokenHash []byte) bool {
	return userID == snapshot.UserID && nonce == snapshot.SnapshotRegisterNonce && nonce.Valid &&
		sentNonce != "" && sentNonce == nonce.String && bytes.Equal(tokenHash, snapshot.TokenHash)
}

// ReadEvalWall answers GET /runs/{id}/eval-wall: the trial's current deadline and whether an extension is waiting
// for this claim's acknowledgement. It is read-only and takes no lock: one statement reads the worker row, the
// run, the trial and the delivery rows, so the three fields share a snapshot. Anything but a held, stamped
// eval trial claim of this worker at claimGeneration, with the worker's current registration, is ErrStaleClaim.
func (s *Service) ReadEvalWall(ctx context.Context, wkr store.Worker, runID uuid.UUID, claimGeneration int64, registerNonce string) (EvalWallState, error) {
	if claimGeneration <= 0 {
		return EvalWallState{}, ErrEvalWallGenerationInvalid
	}
	q, ok := s.q.(evalWallReader)
	if !ok {
		return EvalWallState{}, errors.New("eval wall store unavailable")
	}
	row, err := q.GetEvalWallForWorker(ctx, store.GetEvalWallForWorkerParams{
		RunID: runID, WorkerID: wkr.ID, ClaimGeneration: claimGeneration,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EvalWallState{}, ErrStaleClaim
	}
	if err != nil {
		return EvalWallState{}, err
	}
	if !evalWallIdentityCurrent(wkr, registerNonce, row.WorkerUserID, row.WorkerRegisterNonce, row.WorkerTokenHash) || !row.DeadlineAt.Valid {
		return EvalWallState{}, ErrStaleClaim
	}
	return EvalWallState{DeadlineAt: row.DeadlineAt.Time.UTC(), ClaimGeneration: row.ClaimGeneration, AckRequested: row.AckRequested}, nil
}

// parseEvalWallInstant reads an RFC3339 time at the precision the database keeps, microseconds. A server
// deadline already has at most six fractional digits, so the string a worker echoes parses back to the stored
// instant exactly.
func parseEvalWallInstant(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, ErrEvalWallDeadlineInvalid
	}
	return t.UTC().Truncate(time.Microsecond), nil
}

// AckEvalWall answers POST /runs/{id}/eval-wall: the worker reports the deadline it armed (and, optionally, a
// later one it refused). Under the worker row lock and the run lock, a pending extension delivery of this
// trial and claim generation whose target the worker armed becomes applied, and one it refused becomes failed.
// A target later than refused stays pending. A stale claim is ErrStaleClaim (409); a deadline later than the
// locked one, or a refused deadline that is not after the armed one, is a 400 sentinel. Nothing else is
// written, and a replay of an acknowledged request changes nothing.
func (s *Service) AckEvalWall(ctx context.Context, wkr store.Worker, runID uuid.UUID, req EvalWallAckRequest) error {
	if req.ClaimGeneration <= 0 {
		return ErrEvalWallGenerationInvalid
	}
	armed, err := parseEvalWallInstant(req.ArmedDeadlineAt)
	if err != nil {
		return err
	}
	refused := pgtype.Timestamptz{}
	if req.RefusedDeadlineAt != nil {
		t, err := parseEvalWallInstant(*req.RefusedDeadlineAt)
		if err != nil {
			return err
		}
		refused = pgtype.Timestamptz{Time: t, Valid: true}
	}
	if s.txBeginner == nil {
		return errors.New("eval wall transaction is unavailable")
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	// Worker, then lockEvalTrial's owner, eval, usage, run and trial locks. The owner's extend writer
	// (evalsvc.Extend) takes the same order: the settings admission lock, the assigned workers in id order, the
	// owner, the eval row, usage, the run rows in id order, then the trial rows. Sharing the eval row before any
	// run row is what serializes this acknowledgement with an extend.
	worker, err := q.GetWorkerForUpdate(ctx, wkr.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStaleClaim
	}
	if err != nil {
		return err
	}
	if !evalWallIdentityCurrent(wkr, req.RegisterNonce, worker.UserID, worker.SnapshotRegisterNonce, worker.TokenHash) {
		return ErrStaleClaim
	}
	l, err := lockEvalTrial(ctx, q, worker, runID)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrRunNotOwned) {
		// A run that is not this worker's trial (gone, another worker's, not an eval trial) is a claim the
		// worker no longer holds.
		return ErrStaleClaim
	}
	if err != nil {
		return err
	}
	if !l.active() || l.run.ClaimGeneration != req.ClaimGeneration || !l.trial.WallDeadlineAt.Valid {
		return ErrStaleClaim
	}
	if current := l.trial.WallDeadlineAt.Time.UTC().Truncate(time.Microsecond); armed.After(current) ||
		(refused.Valid && refused.Time.After(current)) {
		return ErrEvalWallDeadlineLate
	}
	if refused.Valid && !refused.Time.After(armed) {
		return ErrEvalWallRefusedOrder
	}
	if _, err := q.ResolveEvalWallDeliveries(ctx, store.ResolveEvalWallDeliveriesParams{
		Armed: pgtype.Timestamptz{Time: armed, Valid: true}, TrialID: l.trial.ID,
		ClaimGeneration: l.run.ClaimGeneration, Refused: refused,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// evalWallExtensionUnapplied is the reason of an infra_failure trial that ran under a shorter wall than the
// server's: an owner extension it never acknowledged (its delivery row is pending, or failed by a refused
// acknowledgement) moved the deadline past the one the worker stopped at. Such a trial leaves the comparison
// denominator like worker_lost does. A worker never sends it; the server writes it.
const evalWallExtensionUnapplied = "wall_extension_unapplied"

// validateEvalWallStoppedShape is the 400 for eval_wall_stopped_at on anything but a failed report whose reason is
// wall_exceeded. The run-kind half (an eval trial only) is checked where the owned run is read.
func validateEvalWallStoppedShape(req StateRequest) error {
	if req.EvalWallStoppedAt == nil {
		return nil
	}
	if req.State != "failed" || req.FailureReason == nil || *req.FailureReason != evalWallExceeded {
		return fmt.Errorf("%w: eval_wall_stopped_at is valid only on a failed %s report", ErrInvalidState, evalWallExceeded)
	}
	return nil
}

// isEvalWallReport reports a worker's wall report: a failed report whose reason is wall_exceeded.
func isEvalWallReport(req StateRequest) bool {
	return req.State == "failed" && req.FailureReason != nil && *req.FailureReason == evalWallExceeded
}

// evalWallDelivery is one extension delivery row of a trial at its active claim generation (the fields are
// exported only so pgx.RowToStructByPos scans them).
type evalWallDelivery struct {
	Target time.Time
	State  string
}

// evalWallDeliveries reads the locked trial's delivery rows at the run's current claim generation, under the run
// lock the caller holds. The extend (migration 00617 writer contract), the acknowledgement and the claim finish
// each write these rows under that same run lock.
func (l lockedEvalTrial) evalWallDeliveries(ctx context.Context, tx pgx.Tx) ([]evalWallDelivery, error) {
	rows, err := tx.Query(ctx, `SELECT target_deadline_at, state FROM eval_wall_extension_deliveries
		WHERE trial_id = $1 AND claim_generation = $2`, l.trial.ID, l.run.ClaimGeneration)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[evalWallDelivery])
}

// evalWallOutcome is the one classification of a wall that ended on the locked trial's active claim (issue
// #5142). reported is a worker's wall report (failed, wall_exceeded), classified by the deadline the worker
// stopped at and never by arrival time: stoppedAt is its eval_wall_stopped_at string when it sent one. A false
// reported is a wall the server observed (register, sweep, a non-wall report on an expired trial), which only a
// refused acknowledgement can turn into wall_extension_unapplied. The caller decides WHEN the wall applies
// (expired, or a wall report); this decides what it is.
//
//   - a stopped deadline equal to the locked deadline is wall_exceeded; a later or unparsable one is the
//     worker's own failure; an earlier one is the worker's failure when it acknowledged a later deadline (an
//     applied row), wall_extension_unapplied when only an unacknowledged row (pending or failed) targets later,
//     and the worker's failure when no row does;
//   - a report without the field is wall_extension_unapplied when a row of this generation is pending or failed
//     (the report cannot say which deadline it stopped at), wall_exceeded otherwise;
//   - a wall the server observed is wall_extension_unapplied only for a failed row, wall_exceeded otherwise: a
//     pending row (a lost ack, an undelivered extension) does not change it.
func (l lockedEvalTrial) evalWallOutcome(ctx context.Context, tx pgx.Tx, reported bool, stoppedAt *string) (status, reason string, err error) {
	rows, err := l.evalWallDeliveries(ctx, tx)
	if err != nil {
		return "", "", err
	}
	status, reason = classifyEvalWall(rows, l.trial.WallDeadlineAt.Time, reported, stoppedAt)
	return status, reason, nil
}

func classifyEvalWall(rows []evalWallDelivery, current time.Time, reported bool, stoppedAt *string) (status, reason string) {
	hasState := func(states ...string) bool {
		return slices.ContainsFunc(rows, func(d evalWallDelivery) bool { return slices.Contains(states, d.State) })
	}
	switch {
	case !reported:
		if hasState("failed") {
			return "infra_failure", evalWallExtensionUnapplied
		}
		return "failed", evalWallExceeded
	case stoppedAt == nil:
		if hasState("pending", "failed") {
			return "infra_failure", evalWallExtensionUnapplied
		}
		return "failed", evalWallExceeded
	}
	stopped, err := parseEvalWallInstant(*stoppedAt)
	current = current.UTC().Truncate(time.Microsecond)
	switch {
	case err != nil || stopped.After(current):
		return "failed", evalTrialFailed
	case stopped.Equal(current):
		return "failed", evalWallExceeded
	}
	// The worker stopped before the locked deadline: judge it against the rows that targeted a later one.
	targetsLater := func(applied bool) bool {
		return slices.ContainsFunc(rows, func(d evalWallDelivery) bool {
			return d.Target.After(stopped) && (d.State == "applied") == applied
		})
	}
	switch {
	case targetsLater(true):
		return "failed", evalTrialFailed
	case targetsLater(false):
		return "infra_failure", evalWallExtensionUnapplied
	}
	return "failed", evalTrialFailed
}

// settleEvalWallDeliveriesAtClaim runs in the claim finish transaction of an eval trial, under the run and
// trial locks, once the claim is certain to be delivered. A pending delivery written for an older generation of
// this trial is re-keyed to the new generation when the claimer advertises eval_wall_extend_v1, so the new
// flight must acknowledge it, and is failed in place, at the generation it was written for, when the claimer does
// not, because that flight can never acknowledge. Nothing is applied here: only a worker acknowledgement applies
// a delivery. The re-key commits with the claim, so a delivered claim whose response is lost keeps the rows
// pending at the new generation while it is held.
func settleEvalWallDeliveriesAtClaim(ctx context.Context, q *store.Queries, trialID uuid.UUID, generation int64, claimerAcknowledges bool) error {
	if claimerAcknowledges {
		_, err := q.RekeyEvalWallDeliveries(ctx, store.RekeyEvalWallDeliveriesParams{ClaimGeneration: generation, TrialID: trialID})
		return err
	}
	_, err := q.FailStaleEvalWallDeliveries(ctx, store.FailStaleEvalWallDeliveriesParams{ClaimGeneration: generation, TrialID: trialID})
	return err
}
