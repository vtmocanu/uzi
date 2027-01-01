package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RecordLiveCheckpointPublishAttemptParams binds admission to the claim captured
// at Publish authorization. AttemptID optionally names an unsent prepared row.
type RecordLiveCheckpointPublishAttemptParams struct {
	RecordCheckpointPublishAttemptParams
	ExpectedWorkerID        pgtype.UUID
	ExpectedClaimGeneration int64
	AttemptID               uuid.UUID
}

// RecordLiveCheckpointPublishAttempt commits evidence under the run lock before
// any forge I/O. It requires a pool-owned top-level transaction; a caller's
// transaction or savepoint cannot guarantee committed evidence to exhaustion.
func (q *Queries) RecordLiveCheckpointPublishAttempt(ctx context.Context, p RecordLiveCheckpointPublishAttemptParams) (uuid.UUID, error) {
	if q == nil {
		return uuid.Nil, errors.New("checkpoint admission requires a pool")
	}
	pool, ok := q.db.(*pgxpool.Pool)
	if !ok || pool == nil {
		return uuid.Nil, errors.New("checkpoint admission requires a pool")
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return uuid.Nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked := New(tx)
	if _, err := locked.GetRunByIDForUpdate(ctx, p.RunID); err != nil {
		return uuid.Nil, err
	}
	if !p.ExpectedWorkerID.Valid {
		return uuid.Nil, pgx.ErrNoRows
	}
	if _, err := locked.CheckLiveCheckpointPublishAdmission(ctx, CheckLiveCheckpointPublishAdmissionParams{
		RunID: p.RunID, ExpectedWorkerID: uuid.UUID(p.ExpectedWorkerID.Bytes), ExpectedClaimGeneration: p.ExpectedClaimGeneration,
	}); err != nil {
		return uuid.Nil, err
	}
	// Issue #5338: the proceed grant takes this same run lock and refuses while an attempt row
	// exists, so either this row is seen there or the grant is seen here.
	fenced, err := locked.RunPublicationFenced(ctx, p.RunID)
	if err != nil {
		return uuid.Nil, err
	}
	if fenced {
		return uuid.Nil, errors.New("checkpoint publication is fenced by the plan cross-check")
	}
	id := p.AttemptID
	if id != uuid.Nil {
		row, err := locked.GetCheckpointPublishAttempt(ctx, id)
		if err != nil {
			return uuid.Nil, err
		}
		// The attestation is part of the attempt's identity (issue #3194): a prepared row is never
		// rebound to a different attested source (or to none), so the reconcilers can only ever
		// write the value frozen with this row's tip. A mismatch refuses the push.
		if row.RunID != p.RunID || row.Branch != p.Branch || row.Ref != p.Ref || row.Tip != p.Tip ||
			row.AttestedSource != p.AttestedSource {
			return uuid.Nil, errors.New("checkpoint prepared attempt does not match publish")
		}
	} else {
		id, err = locked.RecordCheckpointPublishAttempt(ctx, p.RecordCheckpointPublishAttemptParams)
		if err != nil {
			return uuid.Nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}
