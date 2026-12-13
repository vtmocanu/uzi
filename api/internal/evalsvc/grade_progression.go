package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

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

// SetPairedAdmission configures the paired-eval rollout switch before serving
// traffic. Enable it only after every API and maintenance process runs this
// release.
func (s *Service) SetPairedAdmission(enabled bool) {
	s.pairedAdmissionEnabled = enabled
}

// SetTrialWallLimit caps trial_wall_seconds at the instance run timeout, bounded
// by what the worker's timer can arm. Call it before serving traffic.
func (s *Service) SetTrialWallLimit(runTimeout time.Duration) {
	s.trialWallMaxSeconds = min(max(int64(runTimeout.Seconds()), 0), workerTimerMaxWallSeconds)
}

// trialWall resolves the per-trial wall clock for a request against limit.
func trialWall(req CreateRequest, limit int64) (int32, error) {
	if req.TrialWallSeconds == nil {
		return trialWallSeconds, nil
	}
	if limit < minTrialWallSeconds {
		return 0, fmt.Errorf("%w: this instance's run timeout is below 30 minutes, so trial_wall_seconds overrides are refused", ErrInvalidRequest)
	}
	v := *req.TrialWallSeconds
	if v < minTrialWallSeconds || v > limit {
		return 0, fmt.Errorf("%w: trial_wall_seconds must be from %d to %d seconds", ErrInvalidRequest, minTrialWallSeconds, limit)
	}
	if v > workerTimerMaxWallSeconds { // limit never exceeds this; the explicit bound keeps the int32 conversion provably safe
		return 0, fmt.Errorf("%w: trial_wall_seconds must be from %d to %d seconds", ErrInvalidRequest, minTrialWallSeconds, limit)
	}
	return int32(v), nil
}

// advanceGradeLocked runs under the same owner and eval locks as trial
// progression. Failed bindings roll back the run before settling the grade.
func (s *Service) advanceGradeLocked(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval) error {
	if len(row.GradeConfig) == 0 {
		if row.HoldoutVersion.Valid {
			return q.FinishEvalAfterGrades(ctx, row.ID)
		}
		return nil
	}
	// Only an eval with no outstanding expected grades can finish while closed.
	if !s.gradeAdmissionEnabled {
		return q.FinishEvalAfterGrades(ctx, row.ID)
	}
	trial, err := q.NextEvalGrade(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.advancePairwiseLocked(ctx, tx, q, row, false)
	}
	if err != nil {
		return err
	}
	if len(trial.Patch) == 0 {
		return skipGrade(ctx, q, row.ID, trial.ID, trial.Reviewer, "artifact_mismatch")
	}
	if _, ok := evalgrade.SinglePrompt(row.IssueTitle, row.IssueBody, trial.Patch); !ok {
		return skipGrade(ctx, q, row.ID, trial.ID, trial.Reviewer, "diff_exceeds_budget")
	}

	params := store.AdmitLeadEvalGradeParams{EvalID: row.ID, TrialID: trial.ID, Reviewer: pgconv.Text(trial.Reviewer)}
	return s.admitGradeLocked(ctx, tx, q, row, params, func(reason string) error {
		return skipGrade(ctx, q, row.ID, trial.ID, trial.Reviewer, reason)
	})
}

func (s *Service) advancePairwiseLocked(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval, spendStopped bool) error {
	if !s.gradeAdmissionEnabled {
		return q.FinishEvalAfterGrades(ctx, row.ID)
	}
	pair, err := q.NextEvalPreference(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return q.FinishEvalAfterGrades(ctx, row.ID)
	}
	if err != nil {
		return err
	}
	skip := func(reason string) error {
		return q.RecordSkippedEvalPreference(ctx, store.RecordSkippedEvalPreferenceParams{
			EvalID: row.ID, Ordinal: pair.Ordinal, Reviewer: pair.Reviewer,
			ComparisonOrder: pair.ComparisonOrder, SkipReason: pgconv.Text(reason),
		})
	}
	reason := pair.SkipReason
	if reason == "" {
		if spendStopped {
			reason = spendThresholdReason
		} else if _, ok := evalgrade.PairwisePrompt(row.IssueTitle, row.IssueBody, pair.XPatch, pair.YPatch); !ok {
			reason = "diff_exceeds_budget"
		}
	}
	if reason != "" {
		if err := skip(reason); err != nil {
			return err
		}
		return q.FinishEvalAfterGrades(ctx, row.ID)
	}
	return s.admitGradeLocked(ctx, tx, q, row, store.AdmitLeadEvalGradeParams{
		EvalID: row.ID, TrialID: uuid.UUID(pair.XTrialID.Bytes), Reviewer: pgconv.Text(pair.Reviewer),
		PairOrdinal: pgtype.Int4{Int32: pair.Ordinal, Valid: true},
		PairOrder:   pgtype.Int4{Int32: pair.ComparisonOrder, Valid: true},
	}, skip)
}

func (s *Service) admitGradeLocked(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval,
	params store.AdmitLeadEvalGradeParams, skip func(string) error) error {
	var frozen frozenGradeConfig
	if err := json.Unmarshal(row.GradeConfig, &frozen); err != nil {
		return err
	}
	reviewer, revision, pin, err := frozen.reviewer(params.Reviewer.String)
	if err != nil {
		return err
	}
	params.Harness, params.Model, params.Effort = reviewer.Harness, pgconv.Text(reviewer.Model), pgconv.Text(reviewer.Effort)
	if reviewer.ProviderID != nil {
		if err := s.validateFrozenReviewer(ctx, q, row.OwnerUserID, reviewer, revision, pin); err != nil {
			if permanentAdmissionError(err) || errors.Is(err, ErrCredentialBinding) {
				return skip("reviewer_unavailable")
			}
			return err
		}
		params.ProviderID = pgconv.UUID(*reviewer.ProviderID)
		params.ProviderRevision = pgtype.Int4{Int32: *revision, Valid: true}
		params.ProviderKeyMode = pgconv.Text(pin.keyMode())
		params.ProviderKeySecretID = pgconv.UUID(*pin.ProviderKeySecretID)
		params.ProviderKeyRev = pgtype.Int8{Int64: *pin.ProviderKeyRev, Valid: true}
	}
	attempt, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = attempt.Rollback(ctx) }()
	gradeQ := s.q.WithTx(attempt)
	runID, err := gradeQ.AdmitLeadEvalGrade(ctx, params)
	if err != nil {
		return err
	}
	if reviewer.ProviderID != nil {
		return attempt.Commit(ctx)
	}
	binding := store.EvalCandidate{
		Harness: reviewer.Harness, VendorSecretID: pgconv.UUID(pin.VendorSecretID), VendorAuthMode: pgconv.Text(pin.VendorAuthMode),
		VendorEnablementRev: pgtype.Int8{Int64: pin.VendorEnablementRev, Valid: true},
	}
	if err := s.harness.BindEvalVendorCredential(ctx, gradeQ, row.OwnerUserID, uuid.UUID(runID.Bytes), binding); err != nil {
		if !errors.Is(err, workersvc.ErrNoCredentialForHarness) {
			return err
		}
		if err := attempt.Rollback(ctx); err != nil {
			return err
		}
		return skip("reviewer_unavailable")
	}
	return attempt.Commit(ctx)
}

func skipGrade(ctx context.Context, q *store.Queries, evalID, trialID uuid.UUID, reviewer, reason string) error {
	raw, err := json.Marshal(evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: reason})
	if err != nil {
		return err
	}
	return q.RecordSkippedEvalGrade(ctx, store.RecordSkippedEvalGradeParams{EvalID: evalID, TrialID: trialID, Reviewer: reviewer, Result: raw})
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
	if row.HoldoutVersion.Valid {
		if err := stopUnreservedTrialHoldouts(ctx, tx, row.ID); err != nil {
			return false, err
		}
	}
	if s.gradeAdmissionEnabled && len(row.GradeConfig) != 0 {
		result, err := json.Marshal(evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: spendThresholdReason})
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
			SELECT t.eval_id,t.id,expected.reviewer,$2,clock_timestamp()
			FROM eval_trials t JOIN evals e ON e.id=t.eval_id
			CROSS JOIN (VALUES ('lead'), ('cross')) AS expected(reviewer)
			WHERE t.eval_id=$1 AND t.status='completed' AND t.usage_finalized_at IS NOT NULL AND t.patch_size>0
			  AND (expected.reviewer='lead' OR e.grade_config ? 'cross_reviewer')
			ON CONFLICT (eval_id,trial_id,reviewer,mode,comparison_order) DO NOTHING`, row.ID, result); err != nil {
			return false, err
		}
	}
	return true, s.advancePairwiseLocked(ctx, tx, q, row, true)
}
