package workersvc

import (
	"bytes"
	"context"
	"errors"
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
	// Worker, then the eval's owner, eval, usage and run locks: the order every eval trial writer takes.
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
