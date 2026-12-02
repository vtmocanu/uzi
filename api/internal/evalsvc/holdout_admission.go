package evalsvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// checkHoldoutConfirmation runs under settings admission, the owner lock and
// the eval row lock. The caller pins the returned receipt in its confirm write.
func checkHoldoutConfirmation(ctx context.Context, tx pgx.Tx, q *store.Queries, eval store.Eval) (store.GetEvalHoldoutAdmissionRow, error) {
	deleting, err := holdoutDeleteRequested(ctx, tx, eval.ID)
	if err != nil {
		return store.GetEvalHoldoutAdmissionRow{}, err
	}
	if deleting {
		return store.GetEvalHoldoutAdmissionRow{}, ErrHoldoutTeardown
	}
	admission, err := q.GetEvalHoldoutAdmission(ctx, eval.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.GetEvalHoldoutAdmissionRow{}, nil
	}
	if err != nil {
		return admission, err
	}
	enabled, err := HoldoutsEnabled(ctx, tx)
	switch {
	case err != nil:
		return admission, err
	case !enabled:
		return admission, ErrHoldoutDisabled
	case !admission.ImageAllowed:
		return admission, ErrHoldoutImageDenied
	case !admission.HasBundle:
		return admission, ErrHoldoutReupload
	case admission.BaseSha != eval.BaseSha || admission.VerificationAttemptID == uuid.Nil:
		return admission, ErrHoldoutConfirm
	default:
		return admission, nil
	}
}

func holdoutDeleteRequested(ctx context.Context, db store.DBTX, id uuid.UUID) (bool, error) {
	var deleting bool
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM eval_holdout_attempts
		WHERE eval_id=$1 AND delete_requested)`, id).Scan(&deleting)
	return deleting, err
}
