package evalsvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var ErrStateConflict = errors.New("eval state conflict")
var errCancelClaimChanged = errors.New("eval claim changed during cancellation")

func (s *Service) Cancel(ctx context.Context, owner, id uuid.UUID) (View, error) {
	for range 3 {
		err := s.cancel(ctx, owner, id)
		if errors.Is(err, errCancelClaimChanged) {
			continue
		}
		if err != nil {
			return View{}, err
		}
		return s.Get(ctx, owner, id)
	}
	return View{}, ErrStateConflict
}

// Cancellation and claim closure share the worker -> owner -> eval -> usage ->
// run -> trial lock order used by settlement. The initial assignment is only a
// hint. If admission or claim changed it, rollback and acquire the new locks.
func (s *Service) cancel(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	const activeRun = `SELECT r.id, r.worker_id FROM eval_trials t
		JOIN runs r ON r.id=t.run_id JOIN evals e ON e.id=t.eval_id
		WHERE e.owner_user_id=$1 AND e.id=$2 AND t.status='running'`
	var observedRun, observedWorker pgtype.UUID
	if err := tx.QueryRow(ctx, activeRun, owner, id).Scan(&observedRun, &observedWorker); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var worker store.Worker
	if observedWorker.Valid {
		worker, err = q.GetWorkerForUpdate(ctx, uuid.UUID(observedWorker.Bytes))
		if errors.Is(err, pgx.ErrNoRows) {
			return errCancelClaimChanged
		}
		if err != nil {
			return err
		}
	}
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}
	switch row.Status {
	case "grading", "completed", "failed", "cancelled":
		if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
			return err
		}
		return tx.Commit(ctx)
	case "draft", "running":
	default:
		return ErrStateConflict
	}

	var runID, workerID pgtype.UUID
	if err := tx.QueryRow(ctx, activeRun, owner, id).Scan(&runID, &workerID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if runID.Valid && (runID != observedRun || workerID != observedWorker) {
		return errCancelClaimChanged
	}
	var run store.Run
	var trial store.EvalTrial
	if runID.Valid {
		rid := uuid.UUID(runID.Bytes)
		if err := q.LockRunUsage(ctx, rid); err != nil {
			return err
		}
		run, err = q.GetRunByIDForUpdate(ctx, rid)
		if err != nil {
			return err
		}
		if run.WorkerID != workerID {
			return errCancelClaimChanged
		}
		if run.Kind != runkind.EvalTrial || run.UserID != owner || run.ClaimReleasedAt.Valid ||
			(!workerID.Valid && (run.ClaimGeneration != 0 || run.Status != "queued")) ||
			(workerID.Valid && run.ClaimGeneration != 1) {
			return ErrStateConflict
		}
		trial, err = q.LockEvalTrialByRun(ctx, pgconv.UUID(rid))
		if err != nil {
			return err
		}
	}

	var finished pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `UPDATE evals SET status='cancelled',finished_at=clock_timestamp()
		WHERE id=$1 RETURNING finished_at`, id).Scan(&finished); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE eval_trials SET failure_reason='cancelled'
		WHERE eval_id=$1 AND status='not_started' AND failure_reason IS NULL`, id); err != nil {
		return err
	}
	if runID.Valid {
		count, err := q.CancelRunServerSide(ctx, store.CancelRunServerSideParams{ID: run.ID, UserID: owner})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrStateConflict
		}
		if _, err := tx.Exec(ctx, `UPDATE runs SET finished_at=$2, status_since=$2, updated_at=$2
			WHERE id=$1`, run.ID, finished); err != nil {
			return err
		}
		if workerID.Valid {
			tag, err := tx.Exec(ctx, `UPDATE runs SET claim_released_at=clock_timestamp(),
				released_worker_id=$2,released_worker_nonce=$3,codex_cap_hash=NULL,
				codex_claim_epoch=codex_claim_epoch+1 WHERE id=$1 AND worker_id=$2
				AND kind='eval_trial' AND claim_generation=$4 AND claim_released_at IS NULL`,
				run.ID, worker.ID, worker.SnapshotRegisterNonce, run.ClaimGeneration)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrStaleClaim
			}
		}
		locked := trialSettlement{eval: row, trial: trial, run: run}
		if err := locked.snapshotAndFinish(ctx, tx, finished, "cancelled", "cancelled"); err != nil {
			return err
		}
	}
	if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
		return err
	}
	if err := trimRetainedArtifacts(ctx, tx, owner); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) Delete(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	if _, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner}); err != nil {
		return mapNotFound(err)
	}
	count, err := q.DeleteEvalForOwner(ctx, store.DeleteEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrStateConflict
	}
	return tx.Commit(ctx)
}
