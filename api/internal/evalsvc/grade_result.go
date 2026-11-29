package evalsvc

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type GradeInput struct {
	BaseSHA string `json:"base_sha"`
	TreeSHA string `json:"tree_sha"`
	Prompt  string `json:"prompt"`
	Patch   []byte `json:"patch"`
}

// withGradeClaim authorizes only the assigned registration and generation,
// before returning any artifact data or accepting a grade effect.
func (s *Service) withGradeClaim(ctx context.Context, presented store.Worker, runID uuid.UUID, generation int64,
	work func(pgx.Tx, *store.Queries, store.Eval, store.Run, uuid.UUID) error) error {
	if generation != 1 {
		return ErrStaleClaim
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	worker, err := q.GetWorkerForUpdate(ctx, presented.ID)
	if err != nil {
		return mapNotFound(err)
	}
	if worker.UserID != presented.UserID || worker.SnapshotRegisterNonce != presented.SnapshotRegisterNonce ||
		!bytes.Equal(worker.TokenHash, presented.TokenHash) || worker.IsolatedLane ||
		(worker.Ephemeral && worker.EphemeralRunID != pgconv.UUID(runID)) {
		return ErrStaleClaim
	}
	var evalID uuid.UUID
	if err := tx.QueryRow(ctx, "SELECT eval_id FROM eval_gradings WHERE run_id=$1", runID).Scan(&evalID); err != nil {
		return mapNotFound(err)
	}
	if err := q.LockEvalOwner(ctx, worker.UserID); err != nil {
		return err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: worker.UserID})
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
	if run.Kind != runkind.EvalGrade || run.UserID != worker.UserID || run.WorkerID != pgconv.UUID(worker.ID) ||
		run.RepoID != pgconv.UUID(eval.RepoID) || run.ClaimGeneration != generation || run.ClaimReleasedAt.Valid ||
		run.StopKind.Valid || run.PauseRequestedAt.Valid || run.CredentialSwitchRequestedAt.Valid ||
		(run.Status != "claimed" && run.Status != "running") ||
		(eval.Status != "running" && eval.Status != "grading") {
		return ErrStaleClaim
	}
	var trialID uuid.UUID
	var authorized bool
	err = tx.QueryRow(ctx, `SELECT trial_id,
	    COALESCE(claiming_registration_nonce=$3 AND deadline_at > clock_timestamp() AND finished_at IS NULL, false)
		FROM eval_gradings WHERE run_id=$1 AND eval_id=$2 FOR UPDATE`,
		runID, eval.ID, worker.SnapshotRegisterNonce).Scan(&trialID, &authorized)
	if err != nil {
		return mapNotFound(err)
	}
	if !authorized {
		return ErrStaleClaim
	}
	if err := work(tx, q, eval, run, trialID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) ReadGradeInput(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64) (GradeInput, error) {
	var input GradeInput
	err := s.withGradeClaim(ctx, worker, runID, generation, func(tx pgx.Tx, _ *store.Queries, eval store.Eval, _ store.Run, trialID uuid.UUID) error {
		err := tx.QueryRow(ctx, `SELECT base_sha, tree_sha, patch FROM eval_trials
			WHERE id=$1 AND eval_id=$2 AND status='completed' AND usage_finalized_at IS NOT NULL`,
			trialID, eval.ID).Scan(&input.BaseSHA, &input.TreeSHA, &input.Patch)
		if err != nil {
			return mapNotFound(err)
		}
		var ok bool
		input.Prompt, ok = evalgrade.SinglePrompt(eval.IssueTitle, eval.IssueBody, input.Patch)
		if !ok || len(input.Patch) == 0 {
			return ErrArtifactConflict
		}
		return nil
	})
	if err != nil {
		return GradeInput{}, err
	}
	return input, nil
}

func (s *Service) IngestGradeResult(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64, raw []byte) error {
	return s.withGradeClaim(ctx, worker, runID, generation, func(tx pgx.Tx, q *store.Queries, eval store.Eval, run store.Run, _ uuid.UUID) error {
		result, err := evalgrade.DecodeSingleResult(raw)
		if err != nil {
			result = evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: "malformed_result"}
		}
		count, err := q.SetRunCompleted(ctx, store.SetRunCompletedParams{
			ID: run.ID, WorkerID: run.WorkerID, ReportOnly: true,
			CompletionGeneration: pgtype.Int8{Int64: generation, Valid: true},
		})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrStaleClaim
		}
		if err := settleGradeResult(ctx, tx, run, worker.SnapshotRegisterNonce, result, true); err != nil {
			return err
		}
		if err := q.FinishEvalAfterLeadGrades(ctx, eval.ID); err != nil {
			return err
		}
		return trimIfEvalTerminal(ctx, tx, eval.ID, eval.OwnerUserID)
	})
}

type gradeLifecycle struct {
	nonce    pgtype.Text
	finished pgtype.Timestamptz
}

func lockGradeLifecycle(ctx context.Context, tx pgx.Tx, evalID, runID uuid.UUID) (gradeLifecycle, error) {
	var grade gradeLifecycle
	err := tx.QueryRow(ctx, `SELECT claiming_registration_nonce, finished_at FROM eval_gradings
		WHERE eval_id=$1 AND run_id=$2 FOR UPDATE`, evalID, runID).Scan(&grade.nonce, &grade.finished)
	return grade, mapNotFound(err)
}

// The caller holds the run and grade locks. Preserve terminal status and any
// existing release identity when recovering a grade whose result never arrived.
func closeGradeWithoutResult(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run, grade gradeLifecycle, reason string) error {
	if grade.finished.Valid {
		return nil
	}
	transitioned := run.Status != "completed" && run.Status != "failed" && run.Status != "cancelled"
	if transitioned {
		count, err := q.CancelRunServerSide(ctx, store.CancelRunServerSideParams{ID: run.ID, UserID: run.UserID})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrStaleClaim
		}
	}
	return settleGradeResult(ctx, tx, run, grade.nonce, evalgrade.Result{
		RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: reason,
	}, transitioned)
}

// Snapshot cost under the usage lock. A queued run has no claim to release.
// For an unreleased claim, revoke the capability against the original registration.
func settleGradeResult(ctx context.Context, tx pgx.Tx, run store.Run, nonce pgtype.Text, result evalgrade.Result, stampRun bool) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	const settle = `WITH stamp AS (
		SELECT clock_timestamp() AS at
	), closed AS (
		UPDATE runs r SET
			claim_released_at=CASE WHEN $2::boolean AND r.claim_released_at IS NULL THEN stamp.at ELSE r.claim_released_at END,
			released_worker_id=CASE WHEN $2 AND r.claim_released_at IS NULL THEN r.worker_id ELSE r.released_worker_id END,
			released_worker_nonce=CASE WHEN $2 AND r.claim_released_at IS NULL THEN $3 ELSE r.released_worker_nonce END,
			codex_cap_hash=NULL,
			codex_claim_epoch=r.codex_claim_epoch+CASE WHEN $2 AND r.claim_released_at IS NULL THEN 1 ELSE 0 END,
			finished_at=CASE WHEN $4::boolean THEN stamp.at ELSE r.finished_at END,
			status_since=CASE WHEN $4 THEN stamp.at ELSE r.status_since END,
			updated_at=CASE WHEN $4 THEN stamp.at ELSE r.updated_at END
		FROM stamp WHERE r.id=$1 AND r.kind='eval_grade'
		RETURNING r.id, stamp.at
	)
	UPDATE eval_gradings g SET result=$5, finished_at=closed.at,
		cost_usd=(SELECT cost_usd FROM run_usage_totals WHERE run_id=$1 AND cost_status='metered'),
		usage_snapshot=COALESCE((SELECT jsonb_build_object(
		    'input_tokens', input_tokens, 'output_tokens', output_tokens,
		    'cache_read_tokens', cache_read_tokens, 'cache_creation_tokens', cache_creation_tokens,
		    'cost_status', cost_status)
		FROM run_usage_totals WHERE run_id=$1), '{"cost_status":"unreported"}'::jsonb)
	FROM closed WHERE g.run_id=closed.id AND g.finished_at IS NULL`
	tag, err := tx.Exec(ctx, settle, run.ID, run.ClaimGeneration > 0, nonce, stampRun, encoded)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleClaim
	}
	return nil
}
