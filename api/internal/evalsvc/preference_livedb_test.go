package evalsvc

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc/evalsvctest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type inertPairwiseBinding struct{ VendorCredentialBinder }

func (inertPairwiseBinding) BindEvalVendorCredential(context.Context, *store.Queries, uuid.UUID, uuid.UUID, store.EvalCandidate) error {
	return nil
}

func newPairwiseFixture(t *testing.T) artifactFixture {
	t.Helper()
	f := gradeLifecycleFixture(t)
	f.svc.harness = inertPairwiseBinding{}
	gradeLifecycleExec(t, f, `UPDATE evals SET max_trials=4, trial_settings='{"version":1}',
		grade_config='{"max_pairwise_runs":2,"pairwise_confirmed":true,"lead_reviewer":{"harness":"claude","model":"sonnet"}}',
		admission_summary='{"grading":{"max_pairwise_runs":2}}' WHERE id=$1`, f.evalID)
	gradeLifecycleExec(t, f, `UPDATE eval_candidates SET trials=3 WHERE eval_id=$1 AND label='a'`, f.evalID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		VALUES ($1,'b','claude','sonnet','',1)`, f.evalID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,tree_sha,
		status,finished_at,usage_finalized_at,usage_snapshot,cost_status,patch,patch_size,patch_sha256)
		SELECT a.eval_id,b.id,1,a.base_sha,a.tree_sha,'completed',now(),now(),'{}','unreported',
			a.patch || convert_to('b marker','UTF8'),a.patch_size+8,a.patch_sha256
		FROM eval_trials a JOIN eval_candidates b ON b.eval_id=a.eval_id AND b.label='b' WHERE a.id=$1`, f.trialID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at)
		SELECT eval_id,candidate_id,n,base_sha,'failed',now()
		FROM eval_trials CROSS JOIN generate_series(2,3) n WHERE id=$1`, f.trialID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
		SELECT eval_id,id,'lead','{"rubric_version":1,"verdict":"pass"}',now() FROM eval_trials
		WHERE eval_id=$1 AND status='completed'`, f.evalID)
	return f
}

func TestOrdinalPairwiseLifecycleLiveDB(t *testing.T) {
	for _, scenario := range []string{"ordered", "artifact mismatch", "deadline recovery", "spend stop", "wrapped result", "cancel before pairs", "cancel active single", "cancel missing single"} {
		t.Run(scenario, func(t *testing.T) {
			f := newPairwiseFixture(t)
			ctx, owner := t.Context(), f.worker.UserID
			advance := func() {
				t.Helper()
				if err := f.svc.Advance(ctx, owner, f.evalID); err != nil {
					t.Fatal(err)
				}
			}
			report := func() Report {
				t.Helper()
				r, err := f.svc.Report(ctx, owner, f.evalID)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			advance()
			if r := report(); r.Status != "grading" || len(r.Preferences) != 3 || r.Preferences[0].Orders[0].RunID != nil {
				t.Fatalf("closed gate state %+v", r.Preferences)
			}
			if scenario == "cancel before pairs" || scenario == "cancel active single" || scenario == "cancel missing single" {
				if scenario != "cancel before pairs" {
					gradeLifecycleExec(t, f, "DELETE FROM eval_gradings WHERE trial_id=$1", f.trialID)
					if scenario == "cancel active single" {
						claimLifecycleGrade(t, f, admitLifecycleGrade(t, f))
					}
				}
				if _, err := f.svc.Cancel(ctx, owner, f.evalID); err != nil {
					t.Fatal(err)
				}
				r := report()
				if r.Status != "cancelled" || r.PreferenceTallies[0].Requested != 3 ||
					r.PreferenceTallies[0].Outcomes["one_sided"] < 2 {
					t.Fatalf("cancelled uneven comparison: %+v", r.PreferenceTallies)
				}
				if scenario != "cancel before pairs" &&
					(r.Preferences[0].Outcome != "one_sided" || r.Preferences[0].Reason != "trial_ungraded") {
					t.Fatalf("cancelled ungraded comparison: %+v", r.Preferences[0])
				}
				return
			}
			f.svc.SetGradeAdmission(true)
			advance()
			r := report()
			id := r.Preferences[0].Orders[0].RunID
			if id == nil || r.Preferences[0].Orders[1].RunID != nil {
				t.Fatalf("first admission %+v", r.Preferences[0])
			}
			claimLifecycleGrade(t, f, *id)
			first, err := f.svc.ReadGradeInput(ctx, f.worker, *id, 1)
			if err != nil || first.Mode != "pairwise" || len(first.Artifacts) != 2 ||
				bytes.HasSuffix(first.Artifacts[0].Patch, []byte("b marker")) ||
				!bytes.HasSuffix(first.Artifacts[1].Patch, []byte("b marker")) {
				t.Fatalf("first input mode=%q artifacts=%d err=%v", first.Mode, len(first.Artifacts), err)
			}
			raw := []byte(`{"rubric_version":1,"preference":"X"}`)
			switch scenario {
			case "wrapped result":
				raw = []byte(`{"result":{"rubric_version":1,"preference":"X"}}`)
			case "artifact mismatch":
				raw = []byte(`{"rubric_version":1,"preference":"unknown","reason":"artifact_mismatch"}`)
			case "spend stop":
				gradeLifecycleExec(t, f, `UPDATE evals SET spend_threshold_usd=1 WHERE id=$1`, f.evalID)
				gradeLifecycleExec(t, f, `INSERT INTO run_usage (run_id,model,input_tokens,cost_usd) VALUES ($1,'sonnet',123,1)`, *id)
			case "deadline recovery":
				gradeLifecycleExec(t, f, `UPDATE eval_gradings SET deadline_at=now()-interval '1 second' WHERE run_id=$1`, *id)
				// Hold the owner lock through the first pass, then let the next pass retry.
				lock, err := f.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = lock.Rollback(ctx) }()
				if err := store.New(lock).LockEvalOwner(ctx, owner); err != nil {
					t.Fatal(err)
				}
				firstPass := true
				maintain := func(ctx context.Context) error {
					err := f.svc.Maintain(ctx)
					if firstPass {
						firstPass = false
						if rollbackErr := lock.Rollback(ctx); rollbackErr != nil {
							t.Fatal(rollbackErr)
						}
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("first pass did not hit the item deadline: %v", err)
						}
					}
					return err
				}
				if err := evalsvctest.MaintainUntil(ctx, maintain, func(ctx context.Context) (bool, error) {
					return gradeLifecycleSettled(ctx, f, *id)
				}); err != nil {
					t.Fatal(err)
				}
				if err := f.svc.IngestGradeResult(ctx, f.worker, *id, 1, raw); !errors.Is(err, ErrStaleClaim) {
					t.Fatalf("late result: %v", err)
				}
			}
			if scenario != "deadline recovery" {
				if err := f.svc.IngestGradeResult(ctx, f.worker, *id, 1, raw); err != nil {
					t.Fatal(err)
				}
			}
			advance()
			r = report()
			reverse := r.Preferences[0].Orders[1]
			switch scenario {
			case "artifact mismatch":
				if reverse.RunID != nil || reverse.Skip != "artifact_mismatch" {
					t.Fatalf("reverse order %+v", reverse)
				}
			case "spend stop":
				if reverse.RunID != nil || reverse.Skip != "spend_threshold" || r.Preferences[0].Orders[0].CostUSD == nil {
					t.Fatalf("spend evidence %+v", r.Preferences[0])
				}
			default:
				if reverse.RunID == nil {
					t.Fatalf("reverse order %+v", reverse)
				}
				claimLifecycleGrade(t, f, *reverse.RunID)
				input, err := f.svc.ReadGradeInput(ctx, f.worker, *reverse.RunID, 1)
				if err != nil || len(input.Artifacts) != 2 || !bytes.Equal(input.Artifacts[0].Patch, first.Artifacts[1].Patch) ||
					!bytes.Equal(input.Artifacts[1].Patch, first.Artifacts[0].Patch) {
					t.Fatalf("reverse input artifacts=%d err=%v", len(input.Artifacts), err)
				}
				if err := f.svc.IngestGradeResult(ctx, f.worker, *reverse.RunID, 1, []byte(`{"rubric_version":1,"preference":"Y"}`)); err != nil {
					t.Fatal(err)
				}
			}
			for range 4 {
				advance()
			}
			r = report()
			if r.Status != "completed" || len(r.Grades) != 2 || len(r.PreferenceTallies) != 1 ||
				r.PreferenceTallies[0].Requested != 3 || r.PreferenceTallies[0].Outcomes["one_sided"] != 2 {
				t.Fatalf("completion=%q grades=%d tallies=%+v", r.Status, len(r.Grades), r.PreferenceTallies)
			}
			if scenario == "ordered" && (r.Preferences[0].Outcome != "a" || r.PreferenceTallies[0].Compared != 1) {
				t.Fatalf("fold=%q tally=%+v", r.Preferences[0].Outcome, r.PreferenceTallies[0])
			}
			if scenario == "wrapped result" && r.Preferences[0].Orders[0].Result.Reason != "malformed_result" {
				t.Fatalf("wrapped result not rejected: %+v", r.Preferences[0].Orders[0])
			}
			if scenario == "deadline recovery" && r.Preferences[0].Orders[0].Result.Reason != "deadline_exceeded" {
				t.Fatalf("recovered order %+v", r.Preferences[0].Orders[0])
			}
		})
	}
}
