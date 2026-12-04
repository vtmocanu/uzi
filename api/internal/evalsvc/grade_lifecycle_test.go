package evalsvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc/evalsvctest"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func gradeLifecycleExec(t *testing.T, f artifactFixture, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func gradeLifecycleFixture(t *testing.T) artifactFixture {
	t.Helper()
	req := testArtifact(t)
	f := newArtifactFixture(t, req.BaseSHA, 0)
	gradeLifecycleExec(t, f, `UPDATE evals SET grade_config='{}' WHERE id=$1`, f.evalID)
	gradeLifecycleExec(t, f, `UPDATE workers SET snapshot_register_nonce='grade-registration' WHERE id=$1`, f.worker.ID)
	f.worker.SnapshotRegisterNonce = pgconv.Text("grade-registration")
	if _, err := f.svc.IngestArtifact(t.Context(), f.worker, f.runID, req); err != nil {
		t.Fatal(err)
	}
	return f
}

func admitLifecycleGrade(t *testing.T, f artifactFixture) uuid.UUID {
	t.Helper()
	id, err := f.q.AdmitLeadEvalGrade(t.Context(), store.AdmitLeadEvalGradeParams{
		EvalID: f.evalID, TrialID: f.trialID, Harness: "claude",
		Model: pgconv.Text("sonnet"), Effort: pgconv.Text("medium"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return uuid.UUID(id.Bytes)
}

func claimLifecycleGrade(t *testing.T, f artifactFixture, id uuid.UUID) {
	t.Helper()
	gradeLifecycleExec(t, f, `UPDATE runs SET status='claimed',claim_generation=1,
		worker_id=$2,claimed_at=now() WHERE id=$1`, id, f.worker.ID)
	gradeLifecycleExec(t, f, `UPDATE eval_gradings SET claiming_registration_nonce=$2 WHERE run_id=$1`, id, f.worker.SnapshotRegisterNonce)
}

func gradeLifecycleSettled(ctx context.Context, f artifactFixture, id uuid.UUID) (bool, error) {
	var finished bool
	err := f.pool.QueryRow(ctx, "SELECT finished_at IS NOT NULL FROM eval_gradings WHERE run_id=$1", id).Scan(&finished)
	return finished, err
}

func TestGradeLifecycleReconciliationLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		claimed, released    bool
	}{
		{name: "queued expiry", status: "cancelled", reason: "reviewer_unavailable"},
		{name: "claimed expiry", status: "cancelled", reason: "deadline_exceeded", claimed: true},
		{name: "terminal unreleased", status: "failed", reason: "reviewer_unavailable", claimed: true},
		{name: "already released", status: "cancelled", reason: "reviewer_unavailable", claimed: true, released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := gradeLifecycleFixture(t)
			id := admitLifecycleGrade(t, f)
			if tc.claimed {
				claimLifecycleGrade(t, f, id)
			}
			if tc.reason == "deadline_exceeded" || !tc.claimed {
				gradeLifecycleExec(t, f, `UPDATE eval_gradings SET deadline_at=now()-interval '1 second' WHERE run_id=$1`, id)
			} else if tc.released {
				gradeLifecycleExec(t, f, `UPDATE runs SET claim_released_at=now(), released_worker_id=worker_id,
					released_worker_nonce='prior-release' WHERE id=$1`, id)
			} else {
				gradeLifecycleExec(t, f, `UPDATE runs SET status='failed',finished_at=now() WHERE id=$1`, id)
			}
			if err := evalsvctest.MaintainUntil(t.Context(), f.svc.Maintain, func(ctx context.Context) (bool, error) {
				return gradeLifecycleSettled(ctx, f, id)
			}); err != nil {
				t.Fatal(err)
			}
			var status, reason, evalStatus string
			var nonce *string
			var epoch int64
			err := f.pool.QueryRow(t.Context(), `SELECT r.status,g.result->>'reason',e.status,r.released_worker_nonce,r.codex_claim_epoch
				FROM runs r JOIN eval_gradings g ON g.run_id=r.id JOIN evals e ON e.id=g.eval_id WHERE r.id=$1`, id).
				Scan(&status, &reason, &evalStatus, &nonce, &epoch)
			if err != nil || status != tc.status || reason != tc.reason || evalStatus != "completed" {
				t.Fatalf("run=%q reason=%q eval=%q err=%v", status, reason, evalStatus, err)
			}
			switch {
			case tc.released:
				if nonce == nil || *nonce != "prior-release" || epoch != 0 {
					t.Fatalf("existing release changed, nonce=%v epoch=%d", nonce, epoch)
				}
			case tc.claimed:
				if nonce == nil || *nonce != "grade-registration" || epoch != 1 {
					t.Fatalf("claim was not released, nonce=%v epoch=%d", nonce, epoch)
				}
			default:
				if nonce != nil || epoch != 0 {
					t.Fatalf("queued run acquired a release identity, nonce=%v epoch=%d", nonce, epoch)
				}
			}
			if tc.claimed {
				if err := f.svc.IngestGradeResult(t.Context(), f.worker, id, 1, nil); !errors.Is(err, ErrStaleClaim) {
					t.Fatalf("late result: %v", err)
				}
			}
		})
	}
}

func TestGradeLifecycleCancelOverlapLiveDB(t *testing.T) {
	f := gradeLifecycleFixture(t)
	id := admitLifecycleGrade(t, f)
	claimLifecycleGrade(t, f, id)
	gradeLifecycleExec(t, f, `UPDATE evals SET status='running',max_trials=2,trial_settings='{"version":1}' WHERE id=$1`, f.evalID)
	var pending uuid.UUID
	err := f.pool.QueryRow(t.Context(), `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha)
		SELECT eval_id,candidate_id,2,base_sha FROM eval_trials WHERE id=$1 RETURNING id`, f.trialID).Scan(&pending)
	if err != nil {
		t.Fatal(err)
	}
	trial, err := f.q.AdmitEvalTrial(t.Context(), store.AdmitEvalTrialParams{TrialID: pending, OwnerUserID: f.worker.UserID})
	if err != nil {
		t.Fatal(err)
	}
	trialWorker := uuid.New()
	gradeLifecycleExec(t, f, `INSERT INTO workers (id,user_id,name,token_hash,status,snapshot_register_nonce)
		VALUES ($1,$2,'trial worker',$3,'online','trial-registration')`, trialWorker, f.worker.UserID, trialWorker[:])
	gradeLifecycleExec(t, f, `UPDATE runs SET status='claimed',claim_generation=1,worker_id=$2,claimed_at=now()
		WHERE id=$1`, trial.RunID, trialWorker)
	view, err := f.svc.Cancel(t.Context(), f.worker.UserID, f.evalID)
	if err != nil || view.Status != "cancelled" {
		t.Fatalf("cancel status=%q err=%v", view.Status, err)
	}
	var trialStatus, gradeReason, gradeRunStatus string
	err = f.pool.QueryRow(t.Context(), `SELECT t.status,g.result->>'reason',r.status
		FROM eval_trials t JOIN eval_gradings g ON g.eval_id=t.eval_id JOIN runs r ON r.id=g.run_id
		WHERE t.id=$1 AND r.id=$2`, trial.ID, id).Scan(&trialStatus, &gradeReason, &gradeRunStatus)
	if err != nil || trialStatus != "cancelled" || gradeReason != "cancelled" || gradeRunStatus != "cancelled" {
		t.Fatalf("trial=%q grade reason=%q grade run=%q err=%v", trialStatus, gradeReason, gradeRunStatus, err)
	}
}

func TestGradeLifecycleCancelGradingLiveDB(t *testing.T) {
	f := gradeLifecycleFixture(t)
	id := admitLifecycleGrade(t, f)
	view, err := f.svc.Cancel(t.Context(), f.worker.UserID, f.evalID)
	if err != nil || view.Status != "cancelled" {
		t.Fatalf("cancel status=%q err=%v", view.Status, err)
	}
	run, err := f.q.GetRunByID(t.Context(), id)
	if err != nil || run.Status != "cancelled" || run.ClaimReleasedAt.Valid {
		t.Fatalf("queued grade status=%q released=%t err=%v", run.Status, run.ClaimReleasedAt.Valid, err)
	}
}

func TestGradeLifecycleSpendAndActivationLiveDB(t *testing.T) {
	f := gradeLifecycleFixture(t)
	gradeLifecycleExec(t, f, `UPDATE evals SET status='running',max_trials=3,trial_settings='{"version":1}',spend_threshold_usd=1 WHERE id=$1`, f.evalID)
	gradeLifecycleExec(t, f, `UPDATE eval_trials SET cost_status='metered',cost_usd=1 WHERE id=$1`, f.trialID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials
		(eval_id,candidate_id,ordinal,base_sha,status,finished_at,usage_finalized_at,usage_snapshot,cost_status,patch_size)
		SELECT eval_id,candidate_id,2,base_sha,'completed',now(),now(),'{}','unreported',patch_size
		FROM eval_trials WHERE id=$1`, f.trialID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha)
		SELECT eval_id,candidate_id,3,base_sha FROM eval_trials WHERE id=$1`, f.trialID)

	if err := f.svc.Advance(t.Context(), f.worker.UserID, f.evalID); err != nil {
		t.Fatal(err)
	}
	var status, trialReason string
	var grades int
	err := f.pool.QueryRow(t.Context(), `SELECT e.status,t.failure_reason,(SELECT count(*) FROM eval_gradings WHERE eval_id=e.id)
		FROM evals e JOIN eval_trials t ON t.eval_id=e.id WHERE e.id=$1 AND t.ordinal=3`, f.evalID).
		Scan(&status, &trialReason, &grades)
	if err != nil || status != "grading" || trialReason != "spend_threshold" || grades != 0 {
		t.Fatalf("closed gate eval=%q trial=%q grades=%d err=%v", status, trialReason, grades, err)
	}

	id := admitLifecycleGrade(t, f)
	claimLifecycleGrade(t, f, id)
	f.svc.SetGradeAdmission(true)
	if err := f.svc.Advance(t.Context(), f.worker.UserID, f.evalID); err != nil {
		t.Fatal(err)
	}
	var skipped int
	err = f.pool.QueryRow(t.Context(), `SELECT count(*) FROM eval_gradings
		WHERE eval_id=$1 AND run_id IS NULL AND deadline_at IS NULL AND result->>'reason'='spend_threshold'`, f.evalID).Scan(&skipped)
	if err != nil || skipped != 1 {
		t.Fatalf("spend skipped grades=%d err=%v", skipped, err)
	}
	if err := f.svc.IngestGradeResult(t.Context(), f.worker, id, 1, nil); err != nil {
		t.Fatalf("admitted grade result: %v", err)
	}
	view, err := f.svc.Get(t.Context(), f.worker.UserID, f.evalID)
	if err != nil || view.Status != "completed" {
		t.Fatalf("eval status=%q err=%v", view.Status, err)
	}
}
