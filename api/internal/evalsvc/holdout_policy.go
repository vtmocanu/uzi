package evalsvc

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func HoldoutsEnabled(ctx context.Context, db store.DBTX) (bool, error) {
	var enabled bool
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM app_settings WHERE key=$1 AND value='true')`,
		HoldoutsEnabledKey).Scan(&enabled)
	return enabled, err
}

func ListHoldoutImages(ctx context.Context, db store.DBTX) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT digest FROM eval_holdout_images ORDER BY digest`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func SetHoldoutImage(ctx context.Context, db DB, actor uuid.UUID, digest string, allowed bool) error {
	if !holdoutImagePattern.MatchString(digest) {
		return ErrInvalidRequest
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", store.SettingsMutationLockKey); err != nil {
		return err
	}
	if allowed {
		_, err = tx.Exec(ctx, `INSERT INTO eval_holdout_images(digest,added_by) VALUES ($1,$2)
			ON CONFLICT (digest) DO NOTHING`, digest, actor)
	} else {
		deleted, err := tx.Exec(ctx, `DELETE FROM eval_holdout_images WHERE digest=$1`, digest)
		if err != nil {
			return err
		}
		if deleted.RowsAffected() == 0 {
			return tx.Commit(ctx)
		}
		if err := advanceHoldoutPolicyGeneration(ctx, tx, digest); err != nil {
			return err
		}
		if err := revokeHoldoutAttempts(ctx, tx, nil, &digest); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func checkHoldoutImage(ctx context.Context, tx pgx.Tx, digest string) error {
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM eval_holdout_images WHERE digest=$1)`, digest).Scan(&allowed)
	if err == nil && !allowed {
		return ErrHoldoutImageDenied
	}
	return err
}

// WriteHoldoutsEnabled stores the switch and revocation intent in the caller's
// settings transaction. The caller holds SettingsMutationLockKey exclusively.
func WriteHoldoutsEnabled(ctx context.Context, tx pgx.Tx, actor uuid.UUID, value string) error {
	if value != "true" && value != "false" {
		return ErrInvalidRequest
	}
	if _, err := store.New(tx).UpsertAppSetting(ctx, store.UpsertAppSettingParams{
		Key:       HoldoutsEnabledKey,
		Value:     value,
		UpdatedBy: pgconv.UUID(actor),
	}); err != nil {
		return err
	}
	if value == "true" {
		return nil
	}
	if err := advanceHoldoutPolicyGeneration(ctx, tx, ""); err != nil {
		return err
	}
	return revokeHoldoutAttempts(ctx, tx, nil, nil)
}

func revokeHoldoutAttempts(ctx context.Context, tx pgx.Tx, evalID *uuid.UUID, image *string) error {
	_, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts a SET state='revoked'
		WHERE ($1::uuid IS NULL OR a.eval_id=$1)
		  AND ($2::text IS NULL OR EXISTS (
		      SELECT 1 FROM eval_holdouts h WHERE a.eval_id=h.eval_id AND a.version=h.version
		      AND h.image_digest=$2
		  ))
		  AND a.state IN ('pending','active','finished')`, evalID, image)
	return err
}

// The exclusive settings lock also serializes changes for policy keys whose
// generation row or allowlist entry does not exist yet.
func advanceHoldoutPolicyGeneration(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, `INSERT INTO eval_holdout_policy_generations(policy_key,generation) VALUES ($1,1)
		ON CONFLICT (policy_key) DO UPDATE SET generation=eval_holdout_policy_generations.generation+1`, key)
	return err
}
