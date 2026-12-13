package evalsvc

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const maintenanceBatchSize = 32

type maintenanceCursor struct {
	at time.Time
	id uuid.UUID
}

type maintenanceState struct {
	mu       sync.Mutex
	progress maintenanceCursor
	expiry   maintenanceCursor
	grades   maintenanceCursor
	stopped  maintenanceCursor
}

type maintenanceItem struct {
	id, owner uuid.UUID
	at        time.Time
}

// Maintain runs admission and expiry in short independent transactions. The
// cursors advance even when an owner is contended and wrap after a full pass.
func (s *Service) Maintain(ctx context.Context) error {
	if !s.maintenance.mu.TryLock() {
		return nil
	}
	defer s.maintenance.mu.Unlock()
	const progress = `SELECT e.id, e.owner_user_id, e.created_at FROM evals e
		WHERE e.status IN ('running', 'grading') AND (e.created_at,e.id)>($1,$2)
		ORDER BY e.created_at,e.id LIMIT $3`
	const expiry = `SELECT e.id, e.owner_user_id, e.finished_at FROM evals e
		WHERE e.finished_at < statement_timestamp() - interval '30 days'
		AND EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id
			AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL))
		AND (e.finished_at,e.id)>($1,$2)
		ORDER BY e.finished_at,e.id LIMIT $3`
	// A paired eval can stop (claim refusal) while the other trial of its round is
	// still running. Discover those from the running trial so a restarted service
	// finds them in committed state.
	const stopped = `SELECT DISTINCT e.id, e.owner_user_id, e.finished_at
		FROM eval_trials t JOIN evals e ON e.id = t.eval_id
		WHERE t.status = 'running' AND e.paired AND e.status IN ('failed','completed')
		AND (e.finished_at, e.id) > ($1, $2)
		ORDER BY e.finished_at, e.id LIMIT $3`
	return errors.Join(
		s.expireHoldoutCiphertext(ctx),
		s.maintainHoldoutCustody(ctx),
		s.maintainPage(ctx, gradeReconciliationPage, &s.maintenance.grades, s.reconcileGrade),
		s.maintainPage(ctx, progress, &s.maintenance.progress, s.Advance),
		s.maintainPage(ctx, stopped, &s.maintenance.stopped, s.reconcileStoppedEval),
		s.maintainPage(ctx, expiry, &s.maintenance.expiry, s.expireArtifacts),
	)
}

func (s *Service) maintainPage(ctx context.Context, query string, cursor *maintenanceCursor,
	work func(context.Context, uuid.UUID, uuid.UUID) error) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	rows, err := s.db.Query(ctx, query, cursor.at, cursor.id, maintenanceBatchSize)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (maintenanceItem, error) {
		var item maintenanceItem
		err := row.Scan(&item.id, &item.owner, &item.at)
		return item, err
	})
	if err != nil {
		return err
	}
	var errs error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return errors.Join(errs, err)
		}
		attempt, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		err := work(attempt, item.owner, item.id)
		cancel()
		*cursor = maintenanceCursor{at: item.at, id: item.id}
		if err != nil && !errors.Is(err, ErrNotFound) {
			errs = errors.Join(errs, err)
		}
	}
	if len(items) < maintenanceBatchSize {
		*cursor = maintenanceCursor{}
	}
	return errs
}

func (s *Service) expireArtifacts(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.q.WithTx(tx).LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	const expire = `UPDATE eval_trials t SET patch=NULL,neutral_pack=NULL,artifacts_purged_at=clock_timestamp()
		FROM evals e WHERE t.eval_id=e.id AND e.id=$1 AND e.owner_user_id=$2
		AND e.finished_at < statement_timestamp() - interval '30 days'
		AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL)`
	if _, err := tx.Exec(ctx, expire, id, owner); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Use the same eligibility predicate for discovery and the locked recheck.
// A generation-zero queued run can wait until its deadline. A claimed grade
// becomes inactive if the result route can no longer accept its registration.
const gradeReconciliationSource = `FROM eval_gradings g
	JOIN evals e ON e.id=g.eval_id JOIN runs r ON r.id=g.run_id
	LEFT JOIN workers w ON w.id=r.worker_id
	WHERE g.finished_at IS NULL AND r.kind='eval_grade' AND (
		g.deadline_at <= clock_timestamp()
		OR e.status NOT IN ('running','grading')
		OR r.claim_released_at IS NOT NULL
		OR r.stop_kind IS NOT NULL OR r.pause_requested_at IS NOT NULL OR r.credential_switch_requested_at IS NOT NULL
		OR NOT (
			(r.status='queued' AND r.claim_generation=0 AND r.worker_id IS NULL)
			OR (r.status IN ('claimed','running') AND r.claim_generation=1
				AND w.id IS NOT NULL AND w.user_id=e.owner_user_id AND NOT w.isolated_lane
				AND (NOT w.ephemeral OR w.ephemeral_run_id IS NOT DISTINCT FROM r.id)
				AND COALESCE(g.claiming_registration_nonce=w.snapshot_register_nonce,false))
		)
	)`

const gradeReconciliationPage = `SELECT r.id,e.owner_user_id,g.deadline_at ` + gradeReconciliationSource + `
	AND (g.deadline_at,r.id)>($1,$2) ORDER BY g.deadline_at,r.id LIMIT $3`

func (s *Service) reconcileGrade(ctx context.Context, owner, runID uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	var observed evalAssignment
	var evalID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT g.eval_id,r.worker_id,r.claim_generation
		FROM eval_gradings g JOIN runs r ON r.id=g.run_id
		WHERE r.id=$1 AND r.user_id=$2 AND g.finished_at IS NULL`, runID, owner).
		Scan(&evalID, &observed.worker, &observed.generation)
	if err != nil {
		return mapNotFound(err)
	}
	if observed.worker.Valid {
		if _, err := q.GetWorkerForUpdate(ctx, uuid.UUID(observed.worker.Bytes)); err != nil {
			return mapNotFound(err)
		}
	}
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}
	if err := q.LockRunUsage(ctx, runID); err != nil {
		return err
	}
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if err != nil {
		return mapNotFound(err)
	}
	if run.WorkerID != observed.worker || run.ClaimGeneration != observed.generation {
		// The next scan can acquire the new worker lock.
		return nil
	}
	if run.Kind != runkind.EvalGrade || run.UserID != owner || run.RepoID != pgconv.UUID(eval.RepoID) {
		return ErrNotFound
	}
	grade, err := lockGradeLifecycle(ctx, tx, eval.ID, runID)
	if err != nil || grade.finished.Valid {
		return err
	}
	var expired bool
	err = tx.QueryRow(ctx, `SELECT g.deadline_at <= clock_timestamp() `+gradeReconciliationSource+
		` AND r.id=$1 AND e.id=$2`, runID, eval.ID).Scan(&expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	reason := "reviewer_unavailable"
	if expired && run.ClaimGeneration > 0 && run.FailureReason.String != "reviewer_unavailable" {
		reason = "deadline_exceeded"
	}
	if err := closeGradeWithoutResult(ctx, tx, q, run, grade, reason); err != nil {
		return err
	}
	if err := q.FinishEvalAfterGrades(ctx, eval.ID); err != nil {
		return err
	}
	if err := trimIfEvalTerminal(ctx, tx, eval.ID, owner); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
