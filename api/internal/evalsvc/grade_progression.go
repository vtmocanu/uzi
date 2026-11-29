package evalsvc

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// SetGradeAdmission configures the rollout switch before serving traffic.
func (s *Service) SetGradeAdmission(enabled bool) {
	s.gradeAdmissionEnabled = enabled
}

// advanceGradeLocked runs under the same owner and eval locks as trial
// progression. Failed bindings roll back the run before settling the grade.
func (s *Service) advanceGradeLocked(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval) error {
	if len(row.GradeConfig) == 0 {
		return nil
	}
	// Only an eval with no outstanding expected grades can finish while closed.
	if !s.gradeAdmissionEnabled {
		return q.FinishEvalAfterLeadGrades(ctx, row.ID)
	}
	trial, err := q.NextLeadEvalGrade(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return q.FinishEvalAfterLeadGrades(ctx, row.ID)
	}
	if err != nil {
		return err
	}
	if len(trial.Patch) == 0 {
		return skipGrade(ctx, q, row.ID, trial.ID, "artifact_mismatch")
	}
	if _, ok := evalgrade.SinglePrompt(row.IssueTitle, row.IssueBody, trial.Patch); !ok {
		return skipGrade(ctx, q, row.ID, trial.ID, "diff_exceeds_budget")
	}

	var frozen frozenGradeConfig
	if err := json.Unmarshal(row.GradeConfig, &frozen); err != nil {
		return err
	}
	attempt, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = attempt.Rollback(ctx) }()
	gradeQ := s.q.WithTx(attempt)
	reviewer := frozen.LeadReviewer
	runID, err := gradeQ.AdmitLeadEvalGrade(ctx, store.AdmitLeadEvalGradeParams{
		EvalID: row.ID, TrialID: trial.ID, Harness: reviewer.Harness, Model: pgconv.Text(reviewer.Model), Effort: pgconv.Text(reviewer.Effort),
	})
	if err != nil {
		return err
	}
	binding := store.EvalCandidate{
		Harness: reviewer.Harness, VendorSecretID: pgconv.UUID(frozen.VendorSecretID), VendorAuthMode: pgconv.Text(frozen.VendorAuthMode),
		VendorEnablementRev: pgtype.Int8{Int64: frozen.VendorEnablementRev, Valid: true},
	}
	if err := s.harness.BindEvalVendorCredential(ctx, gradeQ, row.OwnerUserID, uuid.UUID(runID.Bytes), binding); err != nil {
		if !errors.Is(err, workersvc.ErrNoCredentialForHarness) {
			return err
		}
		if err := attempt.Rollback(ctx); err != nil {
			return err
		}
		return skipGrade(ctx, q, row.ID, trial.ID, "reviewer_unavailable")
	}
	return attempt.Commit(ctx)
}

func skipGrade(ctx context.Context, q *store.Queries, evalID, trialID uuid.UUID, reason string) error {
	raw, err := json.Marshal(evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: reason})
	if err != nil {
		return err
	}
	return q.RecordSkippedLeadEvalGrade(ctx, store.RecordSkippedLeadEvalGradeParams{EvalID: evalID, TrialID: trialID, Result: raw})
}

// Stop admission under the owner and eval locks. Leave admitted work in custody
// so its result and usage can settle through the normal routes.
func (s *Service) stopGradedEvalAtSpendThreshold(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval) (bool, error) {
	reached, err := q.EvalSpendThresholdReached(ctx, row.ID)
	if err != nil || !reached {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE eval_trials SET failure_reason=$2
		WHERE eval_id=$1 AND status='not_started' AND failure_reason IS NULL AND run_id IS NULL`, row.ID, spendThresholdReason); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE evals SET status='grading'
		WHERE id=$1 AND status='running' AND NOT EXISTS (
			SELECT 1 FROM eval_trials WHERE eval_id=$1
			  AND (status='running' OR (run_id IS NOT NULL AND usage_finalized_at IS NULL))
		)`, row.ID); err != nil {
		return false, err
	}
	if s.gradeAdmissionEnabled {
		result, err := json.Marshal(evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: spendThresholdReason})
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
			SELECT eval_id,id,'lead',$2,clock_timestamp() FROM eval_trials
			WHERE eval_id=$1 AND status='completed' AND usage_finalized_at IS NOT NULL AND patch_size>0
			ON CONFLICT (eval_id,trial_id,reviewer) DO NOTHING`, row.ID, result); err != nil {
			return false, err
		}
	}
	return true, q.FinishEvalAfterLeadGrades(ctx, row.ID)
}
