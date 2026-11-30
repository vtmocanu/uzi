package evalsvc

import (
	"context"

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
func (s *Service) ListHoldoutControllerWork(ctx context.Context, profile string) ([]HoldoutControllerWork, error) {
	if profile != HoldoutPlacementProfile {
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
	rows, err := tx.Query(ctx, `WITH work AS (
		SELECT a.id, a.created_at, true AS stop
		FROM eval_holdout_attempts a LEFT JOIN evals e ON e.id=a.eval_id
		WHERE a.run_id IS NOT NULL AND a.teardown_confirmed_at IS NULL
		  AND (a.state IN ('finished','revoked') OR a.delete_requested OR e.id IS NULL
		       OR a.deadline_at <= statement_timestamp() OR NOT $1::boolean)
		UNION ALL
		SELECT a.id, a.created_at, false
		FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id
		JOIN eval_holdouts h ON h.eval_id=a.eval_id AND h.version=a.version
		JOIN eval_holdout_images i ON i.digest=h.image_digest
		WHERE $1::boolean AND e.status='draft' AND h.ciphertext IS NOT NULL
		  AND a.state='pending' AND NOT a.delete_requested AND a.teardown_confirmed_at IS NULL
		  AND a.deadline_at > statement_timestamp()
		  AND (a.run_id IS NOT NULL OR NOT fn_instance_intake_paused())
	)
	SELECT id, stop FROM work ORDER BY stop DESC, created_at, id LIMIT $2`, enabled, maintenanceBatchSize)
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
