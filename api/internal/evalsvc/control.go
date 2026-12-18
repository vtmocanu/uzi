package evalsvc

import (
	"context"
	"errors"
	"slices"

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

type evalAssignment struct {
	id         uuid.UUID
	worker     pgtype.UUID
	generation int64
}

// assignmentReader reads the eval's run assignments, ordered by run ID, for the lock helpers below. Cancel
// reads every running trial and unfinished grading (cancelAssignments); the owner's extend reads the running
// trials alone (trialAssignments).
type assignmentReader func(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID) ([]evalAssignment, error)

func cancelAssignments(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID) ([]evalAssignment, error) {
	const active = `SELECT r.id,r.worker_id,r.claim_generation FROM runs r JOIN (
		SELECT run_id FROM eval_trials WHERE eval_id=$2 AND status='running'
		UNION ALL
		SELECT run_id FROM eval_gradings WHERE eval_id=$2 AND finished_at IS NULL
	) child ON child.run_id=r.id WHERE r.user_id=$1 ORDER BY r.id`
	return readAssignments(ctx, tx, active, owner, id)
}

// trialAssignments is cancelAssignments without the gradings: the runs of the eval's running trials.
func trialAssignments(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID) ([]evalAssignment, error) {
	const active = `SELECT r.id,r.worker_id,r.claim_generation FROM runs r
		JOIN eval_trials t ON t.run_id=r.id
		WHERE t.eval_id=$2 AND t.status='running' AND r.user_id=$1 ORDER BY r.id`
	return readAssignments(ctx, tx, active, owner, id)
}

func readAssignments(ctx context.Context, tx pgx.Tx, query string, owner, id uuid.UUID) ([]evalAssignment, error) {
	rows, err := tx.Query(ctx, query, owner, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (evalAssignment, error) {
		var assignment evalAssignment
		err := row.Scan(&assignment.id, &assignment.worker, &assignment.generation)
		return assignment, err
	})
}

// Lock workers, the owner and eval, then all usage locks, runs and children.
// Lock each group in ID order and retry if the pre-lock assignment changed.
func (s *Service) cancel(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	observed, workers, err := lockAssignedWorkers(ctx, tx, q, cancelAssignments, owner, id)
	if err != nil {
		return err
	}
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}
	switch row.Status {
	case "completed", "failed", "cancelled":
		// A paired eval can stop while its round peer is still running. Cancel that
		// peer too, but only when a trial is running (a trial becomes running only
		// through the running-gate trigger, which updates the eval row held locked
		// here); a sequential or grade-only stopped eval keeps the plain early return.
		// The peer cleanup runs in a savepoint so a cleanup error does not cost the
		// owner the publication revoke: while the request context is live, the revoke
		// (a no-op once the authority is revoked, so a retry repeats it safely) and the
		// commit still run, then the cleanup error is returned so Cancel retries a
		// changed claim and surfaces a stuck peer. If the context ends or the revoke or
		// commit fails, the whole transaction rolls back.
		var peerErr error
		if row.Paired && row.Status != "cancelled" {
			var running bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM eval_trials WHERE eval_id=$1 AND status='running')`, id).Scan(&running); err != nil {
				return err
			}
			if running {
				sp, err := tx.Begin(ctx)
				if err != nil {
					return err
				}
				if peerErr = cancelStoppedTrials(ctx, sp, q.WithTx(sp), owner, row, observed, workers); peerErr != nil {
					if err := sp.Rollback(ctx); err != nil {
						return err
					}
				} else if err := sp.Commit(ctx); err != nil {
					return err
				}
			}
		}
		if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return peerErr
	case "draft", "running", "grading":
	default:
		return ErrStateConflict
	}
	runs, err := lockAssignedRuns(ctx, tx, q, cancelAssignments, owner, row, observed)
	if err != nil {
		return err
	}
	trials := make(map[uuid.UUID]store.EvalTrial)
	grades := make(map[uuid.UUID]gradeLifecycle)
	for _, run := range runs {
		switch run.Kind {
		case runkind.EvalTrial:
			trial, err := lockCancellableTrial(ctx, q, run)
			if err != nil {
				return err
			}
			trials[run.ID] = trial
		case runkind.EvalGrade:
			grade, err := lockGradeLifecycle(ctx, tx, id, run.ID)
			if err != nil {
				return err
			}
			grades[run.ID] = grade
		default:
			return ErrStateConflict
		}
	}

	if err := revokeHoldoutAttempts(ctx, tx, &id, nil); err != nil {
		return err
	}

	if row.HoldoutVersion.Valid {
		if err := q.RecordStoppedTrialHoldouts(ctx, store.RecordStoppedTrialHoldoutsParams{
			EvalID: row.ID, Reason: pgconv.Text("cancelled"),
		}); err != nil {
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

	for _, run := range runs {
		if run.Kind == runkind.EvalGrade {
			if err := closeGradeWithoutResult(ctx, tx, q, run, grades[run.ID], "cancelled"); err != nil {
				return err
			}
			continue
		}
		if err := cancelTrial(ctx, tx, q, trialSettlement{eval: row, trial: trials[run.ID], run: run}, workers[uuid.UUID(run.WorkerID.Bytes)], finished); err != nil {
			return err
		}
	}
	if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO eval_preferences
		(eval_id, ordinal, reviewer, comparison_order, x_trial_id, y_trial_id, skip_reason)
		SELECT p.eval_id, p.ordinal, p.reviewer, p.comparison_order, p.x_trial_id, p.y_trial_id,
		    CASE
		        WHEN x.id IS NULL OR y.id IS NULL THEN 'missing_trial'
		        WHEN x.status <> 'completed' OR y.status <> 'completed'
		            OR COALESCE(x.patch_size, 0) = 0 OR COALESCE(y.patch_size, 0) = 0 THEN 'trial_failed'
		        WHEN EXISTS (
		            SELECT 1 FROM (VALUES (x.id), (y.id)) AS trial(id)
		            CROSS JOIN (VALUES ('lead'), ('cross')) AS role(name)
		            WHERE (role.name='lead' OR EXISTS (
		                SELECT 1 FROM evals e WHERE e.id=p.eval_id AND e.grade_config ? 'cross_reviewer'
		            )) AND NOT EXISTS (
		                SELECT 1 FROM eval_gradings g WHERE g.eval_id=p.eval_id AND g.mode='single'
		                  AND g.trial_id=trial.id AND g.reviewer=role.name AND g.result->>'verdict' IN ('pass','fail')
		            )
		        ) THEN 'trial_ungraded'
		        ELSE 'cancelled'
		    END
		FROM eval_expected_preferences p
		LEFT JOIN eval_trials x ON x.id=p.x_trial_id
		LEFT JOIN eval_trials y ON y.id=p.y_trial_id WHERE p.eval_id=$1
		ON CONFLICT (eval_id, ordinal, reviewer, comparison_order) DO NOTHING`, id); err != nil {
		return err
	}

	if err := trimRetainedArtifacts(ctx, tx, owner); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockAssignedWorkers reads the eval's active run assignments, then locks their
// workers in ID order. The caller rechecks the assignments after locking the eval.
func lockAssignedWorkers(ctx context.Context, tx pgx.Tx, q *store.Queries, read assignmentReader, owner, id uuid.UUID) ([]evalAssignment, map[uuid.UUID]store.Worker, error) {
	observed, err := read(ctx, tx, owner, id)
	if err != nil {
		return nil, nil, err
	}
	var workerIDs []uuid.UUID
	for _, assignment := range observed {
		if assignment.worker.Valid {
			workerIDs = append(workerIDs, uuid.UUID(assignment.worker.Bytes))
		}
	}
	slices.SortFunc(workerIDs, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	workers := make(map[uuid.UUID]store.Worker, len(workerIDs))
	for _, workerID := range slices.Compact(workerIDs) {
		worker, err := q.GetWorkerForUpdate(ctx, workerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, errCancelClaimChanged
		}
		if err != nil {
			return nil, nil, err
		}
		workers[workerID] = worker
	}
	return observed, workers, nil
}

// lockAssignedRuns runs after the owner and eval locks. It rechecks that the
// assignments match the pre-lock read, then locks every usage boundary and run in
// ID order and confirms each claim is unchanged.
func lockAssignedRuns(ctx context.Context, tx pgx.Tx, q *store.Queries, read assignmentReader, owner uuid.UUID, row store.Eval, observed []evalAssignment) ([]store.Run, error) {
	current, err := read(ctx, tx, owner, row.ID)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(observed, current) {
		return nil, errCancelClaimChanged
	}
	for _, assignment := range current {
		if err := q.LockRunUsage(ctx, assignment.id); err != nil {
			return nil, err
		}
	}
	runs := make([]store.Run, 0, len(current))
	for _, assignment := range current {
		run, err := q.GetRunByIDForUpdate(ctx, assignment.id)
		if err != nil {
			return nil, err
		}
		if run.WorkerID != assignment.worker || run.ClaimGeneration != assignment.generation {
			return nil, errCancelClaimChanged
		}
		if run.UserID != owner || run.RepoID != pgconv.UUID(row.RepoID) {
			return nil, ErrStateConflict
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// lockCancellableTrial refuses a trial run whose claim state is inconsistent,
// then locks its trial row.
func lockCancellableTrial(ctx context.Context, q *store.Queries, run store.Run) (store.EvalTrial, error) {
	if run.ClaimReleasedAt.Valid ||
		(!run.WorkerID.Valid && (run.ClaimGeneration != 0 || run.Status != "queued")) ||
		(run.WorkerID.Valid && run.ClaimGeneration < 1) {
		return store.EvalTrial{}, ErrStateConflict
	}
	return q.LockEvalTrialByRun(ctx, pgconv.UUID(run.ID))
}

// cancelStoppedTrials cancels the running trial runs of a paired eval that has
// already stopped (failed or completed), for example after a claim refusal left
// the other trial of its round running. It changes no eval status, writes no
// preference rows and leaves grade runs to reconcileGrade. The caller holds the
// worker, owner and eval locks and commits.
func cancelStoppedTrials(ctx context.Context, tx pgx.Tx, q *store.Queries, owner uuid.UUID, row store.Eval, observed []evalAssignment, workers map[uuid.UUID]store.Worker) error {
	runs, err := lockAssignedRuns(ctx, tx, q, cancelAssignments, owner, row, observed)
	if err != nil {
		return err
	}
	trials := make(map[uuid.UUID]store.EvalTrial)
	for _, run := range runs {
		switch run.Kind {
		case runkind.EvalTrial:
			trial, err := lockCancellableTrial(ctx, q, run)
			if err != nil {
				return err
			}
			trials[run.ID] = trial
		case runkind.EvalGrade:
		default:
			return ErrStateConflict
		}
	}
	if len(trials) == 0 {
		return nil
	}
	var finished pgtype.Timestamptz
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&finished); err != nil {
		return err
	}
	for _, run := range runs {
		if run.Kind != runkind.EvalTrial {
			continue
		}
		if err := cancelTrial(ctx, tx, q, trialSettlement{eval: row, trial: trials[run.ID], run: run}, workers[uuid.UUID(run.WorkerID.Bytes)], finished); err != nil {
			return err
		}
		if stoppedTrialCancelledHook != nil {
			if err := stoppedTrialCancelledHook(ctx, tx); err != nil {
				return err
			}
		}
	}
	return nil
}

// stoppedTrialCancelledHook lets a test refuse cancelStoppedTrials after a peer's
// cancel was written, to prove the caller undoes that write. Nil in production.
var stoppedTrialCancelledHook func(ctx context.Context, tx pgx.Tx) error

// reconcileBeforeCommitHook lets a test interrupt reconcileStoppedEval after its
// writes and before the commit. A non-nil error rolls the transaction back.
var reconcileBeforeCommitHook func(ctx context.Context, tx pgx.Tx) error

// reconcileStoppedEval cancels a running trial left beside a stopped paired eval.
// It takes the locks in cancel's order and acts only on a paired eval that is
// failed or completed; anything else commits nothing.
func (s *Service) reconcileStoppedEval(ctx context.Context, owner, id uuid.UUID) error {
	for range 3 {
		err := s.reconcileStoppedEvalOnce(ctx, owner, id)
		if errors.Is(err, errCancelClaimChanged) {
			continue
		}
		return err
	}
	return errCancelClaimChanged
}

func (s *Service) reconcileStoppedEvalOnce(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	observed, workers, err := lockAssignedWorkers(ctx, tx, q, cancelAssignments, owner, id)
	if err != nil {
		return err
	}
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}
	if !row.Paired || (row.Status != "failed" && row.Status != "completed") {
		return nil
	}
	if err := cancelStoppedTrials(ctx, tx, q, owner, row, observed, workers); err != nil {
		return err
	}
	if reconcileBeforeCommitHook != nil {
		if err := reconcileBeforeCommitHook(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func cancelTrial(ctx context.Context, tx pgx.Tx, q *store.Queries, locked trialSettlement, worker store.Worker, finished pgtype.Timestamptz) error {
	run := locked.run
	count, err := q.CancelRunServerSide(ctx, store.CancelRunServerSideParams{ID: run.ID, UserID: run.UserID})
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
	if run.WorkerID.Valid {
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
	return locked.snapshotAndFinish(ctx, tx, finished, "cancelled", "cancelled")
}

func (s *Service) Delete(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}
	switch row.Status {
	case "draft", "completed", "cancelled", "failed":
	default:
		return ErrStateConflict
	}
	if row.Paired {
		// A stopped paired eval can still have a running peer. Deleting it would
		// strand that run, so it waits for maintenance or an owner cancel.
		var running bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM eval_trials WHERE eval_id=$1 AND status='running')`, id).Scan(&running); err != nil {
			return err
		}
		if running {
			return ErrStateConflict
		}
	}
	if err := revokeHoldoutAttempts(ctx, tx, &id, nil); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET delete_requested=true
		WHERE eval_id=$1 AND run_id IS NOT NULL AND teardown_confirmed_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 0 {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return ErrHoldoutTeardown
	}
	if _, err := tx.Exec(ctx, `DELETE FROM eval_holdout_attempts WHERE eval_id=$1`, id); err != nil {
		return err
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
