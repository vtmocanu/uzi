package evalsvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

type HoldoutControllerWork struct {
	AttemptID uuid.UUID `json:"attempt_id"`
	Stop      bool      `json:"stop"`
}

// ListHoldoutControllerWork discovers pending placement and teardown work.
// Discovery confers no authority to create resources. Placement admission
// rechecks policy and parent custody under the lifecycle locks.
func (s *Service) ListHoldoutControllerWork(ctx context.Context, profile string, after uuid.UUID) ([]HoldoutControllerWork, error) {
	if !validHoldoutControllerProfile(profile) {
		return nil, ErrHoldoutUnavailable
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return nil, err
	}
	enabled, err := HoldoutsEnabled(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Expiry must win the attempt lock before discovery can advertise a stop.
	// A launch may already have extended the deadline in its uncommitted row.
	if err := revokeExpiredHoldoutAttempts(ctx, tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT a.id, (a.run_id IS NOT NULL AND (
			a.state IN ('finished','revoked') OR a.delete_requested OR e.id IS NULL
			OR NOT $1::boolean)) AS stop
		FROM eval_holdout_attempts a LEFT JOIN evals e ON e.id=a.eval_id
		LEFT JOIN eval_holdouts h ON h.eval_id=a.eval_id AND h.version=a.version
		LEFT JOIN eval_holdout_images i ON i.digest=h.image_digest
		WHERE a.id > $2 AND a.teardown_confirmed_at IS NULL
		  AND (a.trial_id IS NULL OR $4::boolean)
		  AND (a.run_id IS NOT NULL OR a.state='pending')
		  AND ((a.run_id IS NOT NULL AND (a.state IN ('finished','revoked') OR a.delete_requested
		          OR e.id IS NULL OR NOT $1::boolean))
		       OR ($1::boolean AND h.ciphertext IS NOT NULL AND i.digest IS NOT NULL
		          AND ((a.trial_id IS NULL AND e.status='draft')
		               OR (a.trial_id IS NOT NULL AND e.holdout_version=a.version AND e.status IN ('running','grading')))
		          AND a.state IN ('pending','active') AND NOT a.delete_requested AND a.deadline_at > statement_timestamp()
		          AND (a.run_id IS NOT NULL OR NOT fn_instance_intake_paused())))
		ORDER BY a.id LIMIT $3`, enabled, after, maintenanceBatchSize, profile == HoldoutTrialProfile)
	if err != nil {
		return nil, err
	}
	work, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (HoldoutControllerWork, error) {
		var item HoldoutControllerWork
		err := row.Scan(&item.AttemptID, &item.Stop)
		return item, err
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return work, nil
}

// This scan stays active when admission is disabled. It never treats deadline
// or orphan absence as teardown evidence. It retires the controller's scoped
// coordinates only after positive cleanup has been committed.
func (s *Service) maintainHoldoutCustody(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	expiredErr := revokeExpiredHoldoutAttempts(ctx, s.db)
	_, pruneErr := s.db.Exec(ctx, `WITH retired AS (
		SELECT attempt_id FROM eval_holdout_provisions WHERE stopped AND cleaned_at <= clock_timestamp()-interval '24 hours'
		ORDER BY cleaned_at,attempt_id LIMIT $1 FOR UPDATE SKIP LOCKED
	)
	DELETE FROM eval_holdout_provisions p USING retired r WHERE p.attempt_id=r.attempt_id`, maintenanceBatchSize)
	return errors.Join(expiredErr, pruneErr)
}

func revokeExpiredHoldoutAttempts(ctx context.Context, db store.DBTX) error {
	_, err := db.Exec(ctx, `WITH expired AS (
		SELECT id FROM eval_holdout_attempts WHERE state IN ('pending','active')
		  AND deadline_at <= clock_timestamp() ORDER BY deadline_at,id LIMIT $1 FOR UPDATE SKIP LOCKED
	)
	UPDATE eval_holdout_attempts a SET state='revoked' FROM expired e WHERE a.id=e.id`, maintenanceBatchSize)
	return err
}
