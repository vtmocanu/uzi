package evalsvc

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

type TrialHoldoutProof struct {
	AttemptID         uuid.UUID `json:"attempt_id"`
	ArtifactReceiptID uuid.UUID `json:"artifact_receipt_id"`
	ArtifactDigest    string    `json:"artifact_digest"`
	TreeSHA           string    `json:"tree_sha"`
}

type TrialHoldoutArtifact struct {
	TrialHoldoutProof
	TrialID      uuid.UUID `json:"trial_id"`
	PatchSHA     string    `json:"patch_sha"`
	LocalImageID string    `json:"local_image_id"`
}

// FetchTrialHoldoutArtifact resolves the source and artifact under the same
// custody transaction. The caller publishes neither value before this returns.
func (s *Service) FetchTrialHoldoutArtifact(ctx context.Context, id HoldoutCustodyIdentity, resolveSource func(context.Context, *store.Queries, uuid.UUID) error) ([]byte, error) {
	if !id.Trial || resolveSource == nil {
		return nil, ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	claim, err := s.lockHoldoutCustody(ctx, tx, id, false)
	if err != nil {
		return nil, err
	}
	q := s.q.WithTx(tx)
	trial, err := q.GetEvalPublicationTrial(ctx, store.GetEvalPublicationTrialParams{ID: claim.TrialID, EvalID: claim.EvalID})
	if err != nil {
		return nil, holdoutCustodyMutationError(err)
	}
	if !trial.ArtifactReceiptID.Valid || uuid.UUID(trial.ArtifactReceiptID.Bytes) != claim.ArtifactReceiptID ||
		trial.BaseSha != claim.BaseSHA || trial.TreeSha.String != claim.TreeSHA ||
		trial.ArtifactDigest.String != claim.ArtifactDigest || trial.Patch == nil ||
		fmt.Sprintf("%x", sha256.Sum256(trial.Patch)) != claim.PatchSHA {
		return nil, ErrArtifactConflict
	}
	if _, _, err := verifyFrozenEvalArtifact(ctx, trial); err != nil {
		return nil, ErrArtifactConflict
	}
	if err := resolveSource(ctx, q, claim.RunID); err != nil {
		return nil, err
	}
	tag, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts a SET artifact_released_at=clock_timestamp()
		WHERE id=$1 AND artifact_released_at IS NULL`+holdoutPrelaunchTimeFence, id.AttemptID)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrStateConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return trial.Patch, nil
}

func (s *Service) VerifyTrialHoldoutStage(ctx context.Context, id HoldoutCustodyIdentity, proof TrialHoldoutProof, stage bool) error {
	if !id.Trial {
		return ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	claim, err := s.lockHoldoutCustody(ctx, tx, id, false)
	if err != nil {
		return err
	}
	if proof != claim.TrialHoldoutProof {
		return ErrStateConflict
	}
	query := `UPDATE eval_holdout_attempts a SET artifact_verified_at=clock_timestamp()
		WHERE id=$1 AND artifact_released_at IS NOT NULL AND artifact_verified_at IS NULL`
	if stage {
		query = `UPDATE eval_holdout_attempts a SET stage_verified_at=clock_timestamp()
			WHERE id=$1 AND artifact_verified_at IS NOT NULL AND bundle_validated_at IS NOT NULL AND stage_verified_at IS NULL`
	}
	tag, err := tx.Exec(ctx, query+holdoutPrelaunchTimeFence, id.AttemptID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStateConflict
	}
	return tx.Commit(ctx)
}

func (s *Service) ReserveTrialHoldoutLaunch(ctx context.Context, id HoldoutCustodyIdentity) (string, error) {
	if !id.Trial {
		return "", ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	claim, err := s.lockHoldoutCustody(ctx, tx, id, false)
	if err != nil {
		return "", err
	}
	atCap, err := s.q.WithTx(tx).EvalSpendThresholdReached(ctx, claim.EvalID)
	if err != nil {
		return "", err
	}
	if atCap {
		return "", ErrStateConflict
	}
	var image string
	err = tx.QueryRow(ctx, `UPDATE eval_holdout_attempts a
		SET launch_reserved_at=clock_timestamp(), trial_launch_reserved_at=clock_timestamp(),
		    deadline_at=clock_timestamp()+interval '185 seconds'
		WHERE id=$1 AND stage_verified_at IS NOT NULL AND bundle_validated_at IS NOT NULL
		  AND launch_reserved_at IS NULL AND trial_launch_reserved_at IS NULL AND local_image_id IS NOT NULL`+
		holdoutPrelaunchTimeFence+` RETURNING local_image_id`, id.AttemptID).Scan(&image)
	if err != nil {
		return "", holdoutCustodyMutationError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return image, nil
}

func (s *Service) FinishTrialHoldout(ctx context.Context, id HoldoutCustodyIdentity, result HoldoutVerificationResult) error {
	if !id.Trial || !result.validTrial() {
		return ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	claim, err := s.lockHoldoutCustody(ctx, tx, id, false)
	if err != nil {
		return err
	}
	atCap, err := s.q.WithTx(tx).EvalSpendThresholdReached(ctx, claim.EvalID)
	if err != nil {
		return err
	}
	earlySetup := !atCap && result.Evidence == nil && result.Reason == "setup_failed"
	overlayConflict := result.Reason == "overlay_conflict"
	tag, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts a SET state='finished'
		WHERE id=$1 AND (
		  (launch_reserved_at IS NOT NULL AND stage_verified_at IS NOT NULL AND NOT $3::boolean)
		  OR (launch_reserved_at IS NULL AND ($2::boolean
		    OR ($3::boolean AND NOT $4::boolean AND stage_verified_at IS NULL
		      AND artifact_verified_at IS NOT NULL AND bundle_validated_at IS NOT NULL))))`+
		holdoutResultTimeFence, id.AttemptID, earlySetup, overlayConflict, atCap)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStateConflict
	}
	if err := SettleTrialHoldoutLocked(ctx, tx, claim.EvalID, claim.TrialID, &id.AttemptID, result.Verdict, result.Reason, result.ElapsedMS); err != nil {
		return err
	}
	if err := trimIfEvalTerminal(ctx, tx, claim.EvalID, claim.OwnerID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r HoldoutVerificationResult) validTrial() bool {
	if r.ElapsedMS < 0 || r.ElapsedMS > holdoutVerificationMaxElapsedMS {
		return false
	}
	if r.Evidence == nil {
		switch r.Reason {
		case "setup_failed", "overlay_conflict", "timeout", "oom":
			return r.Verdict == "ungradable"
		default:
			return false
		}
	}
	e := r.Evidence
	if e.BuildFailure != "" {
		if e.BuildSucceeded || e.ExitCode != nil || e.DeclaredCase != "" {
			return false
		}
		switch e.BuildFailure {
		case "compile_failed":
			return r.Verdict == "fail" && r.Reason == "compile_failed"
		case "dependency_unavailable":
			return r.Verdict == "ungradable" && r.Reason == "dependency_unavailable"
		default:
			return false
		}
	}
	if !e.BuildSucceeded || e.ExitCode == nil || *e.ExitCode < 0 || *e.ExitCode > 255 {
		return false
	}
	switch e.DeclaredCase {
	case "passed":
		if *e.ExitCode == 0 {
			return r.Verdict == "pass" && r.Reason == ""
		}
	case "failed":
		if *e.ExitCode != 0 {
			return r.Verdict == "fail" && r.Reason == ""
		}
	case "invalid":
		return r.Verdict == "ungradable" && r.Reason == "setup_failed"
	default:
		return false
	}
	return r.Verdict == "ungradable" && r.Reason == "inconsistent_result"
}
