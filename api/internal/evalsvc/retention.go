package evalsvc

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const retainedArtifactBytes = 200 * 1024 * 1024

// The caller holds the owner lock and has performed any final artifact writes.
func trimRetainedArtifacts(ctx context.Context, tx pgx.Tx, owner uuid.UUID) error {
	const prune = `WITH retained AS (
		SELECT t.id, sum(COALESCE(octet_length(t.patch),0) + COALESCE(octet_length(t.neutral_pack),0))
			OVER (ORDER BY e.finished_at DESC,e.id DESC,t.finished_at DESC,t.id DESC ROWS UNBOUNDED PRECEDING) AS bytes
		FROM evals e JOIN eval_trials t ON t.eval_id=e.id
		WHERE e.owner_user_id=$1 AND e.finished_at IS NOT NULL
			AND (t.patch IS NOT NULL OR t.neutral_pack IS NOT NULL)
	)
	UPDATE eval_trials t SET patch=NULL, neutral_pack=NULL, artifacts_purged_at=clock_timestamp()
	FROM retained WHERE t.id=retained.id AND retained.bytes>$2`
	_, err := tx.Exec(ctx, prune, owner, retainedArtifactBytes)
	return err
}

func trimIfEvalTerminal(ctx context.Context, tx pgx.Tx, id, owner uuid.UUID) error {
	var terminal bool
	if err := tx.QueryRow(ctx, "SELECT finished_at IS NOT NULL FROM evals WHERE id=$1", id).Scan(&terminal); err != nil {
		return err
	}
	if terminal {
		return trimRetainedArtifacts(ctx, tx, owner)
	}
	return nil
}
