package evalsvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	trialHoldoutArtifactUnavailable = "artifact_unavailable"
	trialHoldoutPolicyRevoked       = "policy_revoked"
)

// SettleTrialHoldoutLocked records the first terminal outcome and rechecks
// parent completion. The caller owns commit and holds the shared settings,
// owner and eval locks. For an attempt result the caller holds its row lock
// and transitions the attempt out of active custody in the same transaction.
func SettleTrialHoldoutLocked(ctx context.Context, tx pgx.Tx, evalID, trialID uuid.UUID, attemptID *uuid.UUID, verdict, reason string, elapsedMS int32) error {
	q := store.New(tx)
	rows, err := q.InsertTrialHoldoutOutcome(ctx, store.InsertTrialHoldoutOutcomeParams{
		EvalID: evalID, TrialID: trialID, AttemptID: pgconv.UUIDPtr(attemptID),
		Verdict: verdict, Reason: nullableHoldoutReason(reason), ElapsedMs: elapsedMS,
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrStateConflict
	}
	return q.FinishEvalAfterGrades(ctx, evalID)
}

// The caller holds the eval lock. Prior grants still own their result window.
// Checks that never reserved are terminalized before completion is evaluated.
func stopUnreservedTrialHoldouts(ctx context.Context, tx pgx.Tx, evalID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET state='revoked'
		WHERE eval_id=$1 AND trial_id IS NOT NULL AND trial_launch_reserved_at IS NULL
		  AND state IN ('pending','active')`, evalID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO eval_trial_holdout_outcomes
		(eval_id,trial_id,attempt_id,verdict,reason,elapsed_ms)
		SELECT t.eval_id,t.id,a.id,'ungradable','spend_threshold',0
		FROM eval_trials t LEFT JOIN eval_holdout_attempts a ON a.eval_id=t.eval_id AND a.trial_id=t.id
		WHERE t.eval_id=$1 AND t.status='completed' AND t.usage_finalized_at IS NOT NULL
		  AND a.trial_launch_reserved_at IS NULL ON CONFLICT (eval_id,trial_id) DO NOTHING`, evalID)
	return err
}

func nullableHoldoutReason(reason string) pgtype.Text {
	if reason == "" {
		return pgtype.Text{}
	}
	return pgconv.Text(reason)
}

// advanceHoldoutLocked admits at most one attempt and records definitive
// no-attempt outcomes. All inputs are read after the settings and eval locks.
func advanceHoldoutLocked(ctx context.Context, tx pgx.Tx, q *store.Queries, eval store.Eval, spendStopped bool) error {
	if !eval.HoldoutVersion.Valid {
		return nil
	}
	trial, err := q.NextTrialHoldout(ctx, eval.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var attemptID *uuid.UUID
	var state string
	var expired, launched bool
	err = tx.QueryRow(ctx, `SELECT id,state,deadline_at <= clock_timestamp(),trial_launch_reserved_at IS NOT NULL
		FROM eval_holdout_attempts WHERE eval_id=$1 AND trial_id=$2
		FOR UPDATE`, eval.ID, trial.ID).Scan(&attemptID, &state, &expired, &launched)
	hasAttempt := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if hasAttempt && (state == "pending" || state == "active") && !expired {
		return nil
	}

	var policyCurrent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM eval_holdouts h
		JOIN eval_holdout_attempts receipt ON receipt.id=$3 AND receipt.eval_id=h.eval_id
		  AND receipt.version=h.version AND receipt.trial_id IS NULL
		JOIN eval_holdout_images i ON i.digest=h.image_digest
		WHERE h.eval_id=$1 AND h.version=$2 AND h.base_sha=$4 AND h.ciphertext IS NOT NULL
		  AND receipt.instance_generation=COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0)
		  AND receipt.image_generation=COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=h.image_digest),0)
		  AND EXISTS (SELECT 1 FROM app_settings WHERE key='eval_holdouts_enabled' AND value='true')
	)`, eval.ID, eval.HoldoutVersion, eval.HoldoutVerificationAttemptID, eval.BaseSha).Scan(&policyCurrent); err != nil {
		return err
	}

	var reason string
	switch {
	case !policyCurrent:
		reason = trialHoldoutPolicyRevoked
	case hasAttempt && expired && launched:
		reason = "timeout"
	case hasAttempt:
		reason = "setup_failed"
	case spendStopped:
		reason = spendThresholdReason
	case !trial.HasArtifact || !trial.ArtifactReceiptID.Valid || !trial.ArtifactDigest.Valid || !trial.TreeSha.Valid || !trial.PatchSha256.Valid:
		reason = trialHoldoutArtifactUnavailable
	}
	if reason == "" && !hasAttempt {
		var admissionExpired bool
		if err := tx.QueryRow(ctx, `SELECT usage_finalized_at + make_interval(secs => $2::integer * 485)
			<= clock_timestamp() FROM eval_trials WHERE id=$1 AND eval_id=$3`,
			trial.ID, eval.MaxTrials, eval.ID).Scan(&admissionExpired); err != nil {
			return err
		}
		if admissionExpired {
			reason = "setup_failed"
		}
	}
	if reason != "" {
		if hasAttempt && (state == "active" || state == "pending") {
			if _, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET state='revoked' WHERE id=$1`, attemptID); err != nil {
				return err
			}
		}
		return SettleTrialHoldoutLocked(ctx, tx, eval.ID, trial.ID, attemptID, "ungradable", reason, 0)
	}

	// The outstanding index treats a finished/revoked placement awaiting
	// positive teardown as occupied. A new attempt cannot replace it.
	_, err = tx.Exec(ctx, `INSERT INTO eval_holdout_attempts
		(eval_id,version,trial_id,artifact_receipt_id,artifact_digest,tree_sha,patch_sha,
		 state,deadline_at,instance_generation,image_generation)
		SELECT $1,$2,$3,$4,$5,$6,$7,'pending',clock_timestamp()+interval '300 seconds',
		       instance_generation,image_generation
		FROM eval_holdout_attempts WHERE id=$8
		ON CONFLICT (eval_id) WHERE state IN ('pending','active')
			OR (run_id IS NOT NULL AND teardown_confirmed_at IS NULL) DO NOTHING`,
		eval.ID, eval.HoldoutVersion, trial.ID, trial.ArtifactReceiptID, trial.ArtifactDigest, trial.TreeSha,
		trial.PatchSha256, eval.HoldoutVerificationAttemptID)
	return err
}
