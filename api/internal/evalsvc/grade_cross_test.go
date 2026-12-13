package evalsvc

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestEvalCrossGradesLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, crossScore          string
		invalidateCross, disagree bool
	}{
		{name: "scored delta", crossScore: "3", disagree: true},
		{name: "null score", crossScore: "null"},
		{name: "changed cross key", invalidateCross: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := gradeLifecycleFixture(t)
			ctx, owner := t.Context(), f.worker.UserID
			gradeLifecycleExec(t, f, `UPDATE workers SET protocol_capabilities=ARRAY['eval_grade_v1','eval_grade_provider_v1',
				'claude_provider_v1','claude_provider_judge_v1','codex_harness_v1','codex_runtime_v2','codex_runtime_v3','codex_runtime_v4',
				'codex_provider_v1','codex_provider_checker_v1'] WHERE id=$1`, f.worker.ID)
			row, err := f.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: f.evalID, OwnerUserID: owner})
			if err != nil {
				t.Fatal(err)
			}
			const endpoint = "https://reviewer.test"
			claude, claudeKey := insertGradeTestProvider(t, f, "claude", "anthropic_messages",
				`{"sonnet":{"model":"claude-sonnet-4"},"haiku":{"model":"claude-haiku"}}`)
			codex, codexKey := insertGradeTestProvider(t, f, "codex", "openai_responses",
				`{"default":{"model":"codex-default"},"gpt-6-sol":{"model":"codex-review"}}`)
			svc := New(f.pool, &sourceFixture{base: row.BaseSha, issue: forge.Issue{IID: row.IssueIid, State: "opened"}},
				&evalProviderResolver{Service: workersvc.New(f.q, nil, workersvc.Params{}), allowed: endpoint})
			svc.SetGradeAdmission(true)
			repetitions := int32(1)
			if tc.disagree {
				repetitions = 2
			}
			req := CreateRequest{
				RepoID: row.RepoID, IssueIID: row.IssueIid, IdempotencyKey: "m2-reviewers",
				Candidates: []Candidate{
					{Label: "a", Harness: "claude", Model: "sonnet", ProviderID: &claude, Trials: repetitions},
					{Label: "b", Harness: "codex", Model: "gpt-6-sol", ProviderID: &codex, Trials: repetitions},
				},
				LeadReviewer:  &ReviewerRequest{Harness: "claude", Model: "sonnet", ProviderID: &claude},
				CrossReviewer: &ReviewerRequest{Model: "gpt-6-sol", Effort: "medium", ProviderID: &codex},
			}
			draft, err := svc.Create(ctx, owner, req)
			if err != nil {
				t.Fatal(err)
			}
			consent := draft.AdmissionSummary.Grading
			if consent == nil || consent.CrossReviewer == nil || consent.CrossReviewer.Harness != "codex" ||
				consent.Endpoint != endpoint || consent.CrossEndpoint != endpoint || consent.MaxRuns != 4*repetitions || consent.MaxPairwiseRuns != 4*repetitions ||
				consent.LeadProviderRevision == nil || *consent.LeadProviderRevision != 1 ||
				consent.CrossProviderRevision == nil || *consent.CrossProviderRevision != 1 {
				t.Fatalf("grading consent = %+v", consent)
			}
			if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, false, false); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("confirmation without grading consent: %v", err)
			}
			if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("lead-only confirmation accepted for both reviewers: %v", err)
			}
			req.CrossReviewer.Harness = "codex"
			if replay, err := svc.Create(ctx, owner, req); err != nil || replay.ID != draft.ID {
				t.Fatalf("equivalent request replay: %v, %v", replay.ID, err)
			}
			req.CrossReviewer = nil
			if _, err := svc.Create(ctx, owner, req); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("replay with cross disabled: %v", err)
			}

			// Keep the single-grading fixture on the M2 lifecycle while using the frozen reviewer bindings.
			gradeLifecycleExec(t, f, `UPDATE evals e SET grade_config=d.grade_config-'max_pairwise_runs',
				admission_summary=d.admission_summary #- '{grading,max_pairwise_runs}', trial_settings=d.trial_settings
				FROM evals d WHERE e.id=$1 AND d.id=$2`, f.evalID, draft.ID)
			recordTrialGradeTestIdentity(t, f)
			expectedTrials := 1
			if repetitions == 2 {
				seedRemainingReviewerTrials(t, f)
				expectedTrials = 4
			}
			startGrade := func(role, harness string, provider, key uuid.UUID) uuid.UUID {
				t.Helper()
				if err := svc.Advance(ctx, owner, f.evalID); err != nil {
					t.Fatal(err)
				}
				var id, gotProvider, gotKey uuid.UUID
				var gotHarness string
				var revision int32
				err := f.pool.QueryRow(ctx, `SELECT r.id,r.harness,r.model_provider_id,r.model_provider_revision,r.model_provider_key_secret_id
					FROM eval_gradings g JOIN runs r ON r.id=g.run_id WHERE g.eval_id=$1 AND g.reviewer=$2 AND g.finished_at IS NULL`, f.evalID, role).
					Scan(&id, &gotHarness, &gotProvider, &revision, &gotKey)
				if err != nil || gotHarness != harness || gotProvider != provider || revision != 1 || gotKey != key {
					t.Fatalf("%s binding = %s/%s/%d/%s, err=%v", role, gotHarness, gotProvider, revision, gotKey, err)
				}
				return id
			}
			lead := startGrade("lead", "claude", claude, claudeKey)
			claimLifecycleGrade(t, f, lead)
			leadInput, err := svc.ReadGradeInput(ctx, f.worker, lead, 1)
			if err != nil || len(leadInput.Patch) == 0 {
				t.Fatalf("lead input = %+v, err=%v", leadInput, err)
			}
			if err := svc.Advance(ctx, owner, f.evalID); err != nil {
				t.Fatal(err)
			}
			var gradeCount int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM eval_gradings WHERE eval_id=$1`, f.evalID).Scan(&gradeCount); err != nil || gradeCount != 1 {
				t.Fatalf("grades while lead active = %d, err=%v", gradeCount, err)
			}
			if err := svc.IngestGradeResult(ctx, f.worker, lead, 1, gradeTestResult("5")); err != nil {
				t.Fatal(err)
			}

			if tc.invalidateCross {
				gradeLifecycleExec(t, f, `UPDATE user_secrets SET enablement_rev=enablement_rev+1 WHERE id=$1`, codexKey)
				if err := svc.Advance(ctx, owner, f.evalID); err != nil {
					t.Fatal(err)
				}
				var reason string
				var hasRun bool
				err := f.pool.QueryRow(ctx, `SELECT result->>'reason',run_id IS NOT NULL FROM eval_gradings WHERE eval_id=$1 AND reviewer='cross'`, f.evalID).
					Scan(&reason, &hasRun)
				if err != nil || reason != "reviewer_unavailable" || hasRun {
					t.Fatalf("invalid cross key: reason=%q hasRun=%t err=%v", reason, hasRun, err)
				}
				return
			}

			cross := startGrade("cross", "codex", codex, codexKey)
			claimLifecycleGrade(t, f, cross)
			crossInput, err := svc.ReadGradeInput(ctx, f.worker, cross, 1)
			if err != nil || !reflect.DeepEqual(leadInput, crossInput) {
				t.Fatalf("reviewers received different blind inputs, err=%v", err)
			}
			if err := svc.IngestGradeResult(ctx, f.worker, cross, 1, gradeTestResult(tc.crossScore)); err != nil {
				t.Fatal(err)
			}
			seenInputs := map[string]bool{leadInput.Prompt: true}
			for i := 1; i < expectedTrials; i++ {
				lead := startGrade("lead", "claude", claude, claudeKey)
				claimLifecycleGrade(t, f, lead)
				input, err := svc.ReadGradeInput(ctx, f.worker, lead, 1)
				if err != nil {
					t.Fatal(err)
				}
				if seenInputs[input.Prompt] {
					t.Fatalf("trial %d reused another trial's prompt", i+1)
				}
				seenInputs[input.Prompt] = true
				if err := svc.IngestGradeResult(ctx, f.worker, lead, 1, gradeTestResult("5")); err != nil {
					t.Fatal(err)
				}
				cross := startGrade("cross", "codex", codex, codexKey)
				claimLifecycleGrade(t, f, cross)
				peerInput, err := svc.ReadGradeInput(ctx, f.worker, cross, 1)
				if err != nil || !reflect.DeepEqual(input, peerInput) {
					t.Fatalf("reviewers of trial %d received different inputs: %v", i+1, err)
				}
				if err := svc.IngestGradeResult(ctx, f.worker, cross, 1, gradeTestResult(tc.crossScore)); err != nil {
					t.Fatal(err)
				}
			}
			report, err := svc.Report(ctx, owner, f.evalID)
			if err != nil || report.Status != "completed" || len(report.Grades) != 2*expectedTrials || len(report.Trials) != expectedTrials {
				t.Fatalf("unexpected cross report: %+v, err=%v", report, err)
			}
			for _, trial := range report.Trials {
				if trial.Disagree == nil || *trial.Disagree != tc.disagree {
					t.Errorf("trial %s disagreement = %v", trial.ID, trial.Disagree)
				}
			}
			for _, count := range report.Counts {
				want := int(repetitions)
				if count.Label == "b" && expectedTrials == 1 {
					want = 0
				}
				if count.Passes != want || count.Denominator != want {
					t.Errorf("candidate counts: %+v", count)
				}
			}
			reports := map[string]GradeReport{}
			for _, grade := range report.Grades {
				if grade.TrialID == f.trialID {
					reports[grade.Reviewer] = grade
				}
			}
			leadReport, crossReport := reports["lead"], reports["cross"]
			if leadReport.ReviewerSharesModel == nil || !*leadReport.ReviewerSharesModel ||
				crossReport.ReviewerSharesModel == nil || *crossReport.ReviewerSharesModel ||
				!json.Valid(leadReport.Result) || !json.Valid(crossReport.Result) {
				t.Fatalf("reviewer reports = %+v", reports)
			}
		})
	}
}

func seedRemainingReviewerTrials(t *testing.T, f artifactFixture) {
	t.Helper()
	gradeLifecycleExec(t, f, "UPDATE evals SET max_trials=4 WHERE id=$1", f.evalID)
	gradeLifecycleExec(t, f, "UPDATE eval_candidates SET trials=2 WHERE eval_id=$1", f.evalID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		VALUES ($1,'b','codex','gpt-6-sol','medium',2)`, f.evalID)
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,status,base_sha,finished_at,
		tree_sha,patch,patch_sha256,patch_size,usage_finalized_at,usage_snapshot,cost_status,cost_usd)
		SELECT t.eval_id,c.id,n.ordinal,'completed',t.base_sha,t.finished_at,t.tree_sha,artifact.patch,
			encode(sha256(artifact.patch),'hex'),octet_length(artifact.patch),t.usage_finalized_at,t.usage_snapshot,t.cost_status,t.cost_usd
		FROM eval_trials t JOIN eval_candidates c ON c.eval_id=t.eval_id CROSS JOIN generate_series(1,2) AS n(ordinal)
		CROSS JOIN LATERAL (SELECT t.patch || convert_to(format(E'\nfixture %s%s\n', c.label,n.ordinal),'UTF8') AS patch) artifact
		WHERE t.id=$1 AND (c.id<>t.candidate_id OR n.ordinal<>t.ordinal)`, f.trialID)
}

func insertGradeTestProvider(t *testing.T, f artifactFixture, engine, protocol, modelMap string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx, owner := t.Context(), f.worker.UserID
	provider, err := f.q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: owner, Name: engine, Engine: engine})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
		ProviderID: provider.ID, Revision: 1, Protocol: protocol, BaseUrl: "https://reviewer.test", AuthStyle: "bearer", ModelMap: []byte(modelMap),
	}); err != nil {
		t.Fatal(err)
	}
	key, err := f.q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
		UserID: owner, Label: engine, Ciphertext: []byte{1}, SealedWith: "master", ProviderID: pgconv.UUID(provider.ID),
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider.ID, key.ID
}

func gradeTestResult(score string) []byte {
	return []byte(strings.ReplaceAll(`{"rubric_version":1,"verdict":"pass","criteria":{
		"solves_issue":{"score":SCORE,"evidence":"e"},"acceptance_criteria":{"score":4,"evidence":"e"},
		"correctness":{"score":4,"evidence":"e"},"tests":{"score":4,"evidence":"e"},
		"scope_discipline":{"score":4,"evidence":"e"},"maintainability":{"score":4,"evidence":"e"}}}`, "SCORE", score))
}

func recordTrialGradeTestIdentity(t *testing.T, f artifactFixture) {
	t.Helper()
	gradeLifecycleExec(t, f, `INSERT INTO run_lead_configs (run_id,claim_generation,phase,phase_entry,seq,harness,
				requested_model,requested_model_source,observed_model,observed_model_evidence,requested_effort_mode,requested_effort_source)
				VALUES ($1,1,'implement',1,1,'claude','sonnet','run_override','claude-sonnet-4','claude_init','runtime_default','builtin')`, f.runID)
}

func TestEvalNativeReviewerIdentityLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, observed string
		shares         *bool
	}{
		{name: "same native ID", observed: "claude-sonnet-4", shares: new(true)},
		{name: "different native ID", observed: "claude-sonnet-5", shares: new(false)},
		{name: "missing observation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := gradeLifecycleFixture(t)
			gradeLifecycleExec(t, f, `UPDATE evals SET admission_summary='{"grading":{}}' WHERE id=$1`, f.evalID)
			recordTrialGradeTestIdentity(t, f)
			id := admitLifecycleGrade(t, f)
			claimLifecycleGrade(t, f, id)
			raw := gradeTestResult("4")
			if tc.observed != "" {
				var err error
				raw, err = json.Marshal(map[string]any{"result": json.RawMessage(raw), "resolved_model": tc.observed})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := f.svc.IngestGradeResult(t.Context(), f.worker, id, 1, raw); err != nil {
				t.Fatal(err)
			}
			report, err := f.svc.Report(t.Context(), f.worker.UserID, f.evalID)
			if err != nil || len(report.Grades) != 1 {
				t.Fatalf("report grades = %v, err=%v", report.Grades, err)
			}
			grade := report.Grades[0]
			if !reflect.DeepEqual(grade.ReviewerSharesModel, tc.shares) ||
				(tc.shares == nil && grade.ReviewerModelIdentity != "unresolved") {
				t.Fatalf("identity for %q: %+v", tc.observed, grade)
			}
		})
	}
}
