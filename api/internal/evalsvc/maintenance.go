package evalsvc

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
		WHERE e.status='running' AND (e.created_at,e.id)>($1,$2)
		ORDER BY e.created_at,e.id LIMIT $3`
	const expiry = `SELECT e.id, e.owner_user_id, e.finished_at FROM evals e
		WHERE e.finished_at < statement_timestamp() - interval '30 days'
		AND EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id
			AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL))
		AND (e.finished_at,e.id)>($1,$2)
		ORDER BY e.finished_at,e.id LIMIT $3`
	return errors.Join(
		s.maintainPage(ctx, progress, &s.maintenance.progress, s.Advance),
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
