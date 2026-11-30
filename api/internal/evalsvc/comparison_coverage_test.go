package evalsvc

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestCompareFrozenFingerprintLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	repo := comparisonCoverageRepo(t, f)
	const gradeConfig = `{
		"rubric_version":1,
		"lead_reviewer":{"harness":"claude","model":"sonnet","effort":"medium","provider":"10000000-0000-0000-0000-000000000001"},
		"lead_provider_revision":3,"endpoint":"https://lead.example/v1",
		"cross_reviewer":{"harness":"claude","model":"haiku","effort":"low","provider":"10000000-0000-0000-0000-000000000002"},
		"cross_provider_revision":7,"cross_endpoint":"https://cross.example/v1"
	}`
	seed := func(t *testing.T) uuid.UUID {
		t.Helper()
		id := seedComparisonCoverageEval(t, f, repo, 1, 1, base)
		gradeLifecycleExec(t, f, `UPDATE evals SET grade_config=$2,
			trial_settings='{"version":1,"candidates":{
			"a":{"harness":"codex","model":"gpt-5.4","effort":null},
			"b":{"harness":"claude","model":"opus","effort":"high"}}}' WHERE id=$1`, id, gradeConfig)
		gradeLifecycleExec(t, f, `UPDATE eval_candidates SET harness='codex', model='inherit', effort='',
			vendor_secret_id=gen_random_uuid(), vendor_auth_mode=$2, vendor_enablement_rev=0
			WHERE eval_id=$1 AND label='a'`, id, "api_key")
		gradeLifecycleExec(t, f, `UPDATE eval_candidates SET provider_id='20000000-0000-0000-0000-000000000001',
			provider_revision=4, provider_key_mode='user_key', provider_key_secret_id=gen_random_uuid(), provider_key_rev=0
			WHERE eval_id=$1 AND label='b'`, id)
		return id
	}
	anchor := seed(t)
	want := runComparisonCoverage(t, f, anchor)
	if want.Fingerprint == "" || !slices.Equal(want.EvalIDs, []uuid.UUID{anchor}) {
		t.Fatalf("anchor selection = %v, fingerprint = %q", want.EvalIDs, want.Fingerprint)
	}

	t.Run("inherited and explicit requests with the same effective defaults", func(t *testing.T) {
		id := seed(t)
		gradeLifecycleExec(t, f, `UPDATE eval_candidates SET model='gpt-5.4' WHERE eval_id=$1 AND label='a'`, id)
		gradeLifecycleExec(t, f, `UPDATE eval_candidates SET model='inherit', effort='high' WHERE eval_id=$1 AND label='b'`, id)
		got := runComparisonCoverage(t, f, anchor, id)
		if got.Fingerprint != want.Fingerprint || len(got.EvalIDs) != 2 || len(got.ExcludedEvals) != 0 {
			t.Fatalf("equivalent defaults: fingerprint = %q, selected = %v, excluded = %v",
				got.Fingerprint, got.EvalIDs, got.ExcludedEvals)
		}
	})

	for _, tc := range []struct {
		name, query string
	}{
		{"candidate harness", `UPDATE eval_candidates SET harness='codex' WHERE eval_id=$1 AND label='b'`},
		{"candidate provider ID", `UPDATE eval_candidates SET provider_id='20000000-0000-0000-0000-000000000002' WHERE eval_id=$1 AND label='b'`},
		{"candidate provider revision", `UPDATE eval_candidates SET provider_revision=5 WHERE eval_id=$1 AND label='b'`},
		{"effective model with the same inherited request", `UPDATE evals SET trial_settings=jsonb_set(trial_settings,'{candidates,a,model}','"gpt-5.3-codex"') WHERE id=$1`},
		{"effective effort with the same request", `UPDATE evals SET trial_settings=jsonb_set(trial_settings,'{candidates,b,effort}','"medium"') WHERE id=$1`},
		{"null versus explicit effective effort", `UPDATE evals SET trial_settings=jsonb_set(trial_settings,'{candidates,a,effort}','"medium"') WHERE id=$1`},
		{"native auth mode", `UPDATE eval_candidates SET vendor_auth_mode='subscription' WHERE eval_id=$1 AND label='a'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seed(t)
			gradeLifecycleExec(t, f, tc.query, id)
			if tc.name == "candidate harness" {
				gradeLifecycleExec(t, f, `UPDATE evals SET trial_settings=jsonb_set(trial_settings,'{candidates,b,harness}','"codex"') WHERE id=$1`, id)
			}
			assertComparisonFingerprintMismatch(t, f, anchor, id, want.Fingerprint)
		})
	}

	for _, tc := range []struct {
		name  string
		path  []string
		value string
	}{
		{"lead reviewer harness", []string{"lead_reviewer", "harness"}, `"codex"`},
		{"lead reviewer model", []string{"lead_reviewer", "model"}, `"opus"`},
		{"lead reviewer effort", []string{"lead_reviewer", "effort"}, `"high"`},
		{"lead reviewer provider", []string{"lead_reviewer", "provider"}, `"10000000-0000-0000-0000-000000000003"`},
		{"lead reviewer revision", []string{"lead_provider_revision"}, "4"},
		{"lead reviewer endpoint", []string{"endpoint"}, `"https://other-lead.example/v1"`},
		{"cross reviewer harness", []string{"cross_reviewer", "harness"}, `"codex"`},
		{"cross reviewer model", []string{"cross_reviewer", "model"}, `"sonnet"`},
		{"cross reviewer effort", []string{"cross_reviewer", "effort"}, `"medium"`},
		{"cross reviewer provider", []string{"cross_reviewer", "provider"}, `"10000000-0000-0000-0000-000000000004"`},
		{"cross reviewer revision", []string{"cross_provider_revision"}, "8"},
		{"cross reviewer endpoint", []string{"cross_endpoint"}, `"https://other-cross.example/v1"`},
		{"rubric version", []string{"rubric_version"}, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seed(t)
			gradeLifecycleExec(t, f, `UPDATE evals SET grade_config=jsonb_set(grade_config,$2::text[],$3::jsonb) WHERE id=$1`, id, tc.path, tc.value)
			assertComparisonFingerprintMismatch(t, f, anchor, id, want.Fingerprint)
		})
	}
}

func assertComparisonFingerprintMismatch(t *testing.T, f artifactFixture, anchor, id uuid.UUID, fingerprint string) {
	t.Helper()
	variant := runComparisonCoverage(t, f, id)
	if variant.Fingerprint == "" || variant.Fingerprint == fingerprint || !slices.Equal(variant.EvalIDs, []uuid.UUID{id}) {
		t.Fatalf("variant fingerprint = %q, anchor = %q, selected = %v, excluded = %v",
			variant.Fingerprint, fingerprint, variant.EvalIDs, variant.ExcludedEvals)
	}
	got := runComparisonCoverage(t, f, anchor, id)
	if got.Fingerprint != fingerprint || !slices.Equal(got.EvalIDs, []uuid.UUID{anchor}) ||
		!slices.Equal(got.ExcludedEvals, []apitypes.EvalComparisonExclusion{{EvalID: id, Reason: "fingerprint_mismatch"}}) {
		t.Fatalf("anchored selection = %v, exclusions = %v, fingerprint = %q", got.EvalIDs, got.ExcludedEvals, got.Fingerprint)
	}
}

func TestCompareSingleAndPairwiseIsolationLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	id := seedComparisonCoverageEval(t, f, comparisonCoverageRepo(t, f), 1, 1, base)
	seedComparisonCoverageGrades(t, f, id, 5, 2)
	gradeLifecycleExec(t, f, `UPDATE evals SET grade_config = grade_config ||
		'{"cross_reviewer":{"harness":"claude","model":"haiku"},"max_pairwise_runs":4,"pairwise_confirmed":true}'
		WHERE id=$1`, id)
	gradeLifecycleExec(t, f, `INSERT INTO eval_gradings(eval_id,trial_id,reviewer,result,finished_at)
		SELECT eval_id,trial_id,'cross',result,finished_at FROM eval_gradings WHERE eval_id=$1 AND reviewer='lead'`, id)
	before := runComparisonCoverage(t, f, id)
	for _, c := range before.Candidates {
		if c.N != 1 || c.Passes != 1 {
			t.Fatalf("single grades for candidate %s: N=%d passes=%d", c.Label, c.N, c.Passes)
		}
	}
	if before.Quality.N != 1 || before.Quality.Mean == nil || (*before.Quality.Mean != 3 && *before.Quality.Mean != -3) {
		t.Fatalf("single grade quality = %+v", before.Quality)
	}

	var trial uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `SELECT t.id FROM eval_trials t JOIN eval_candidates c ON t.candidate_id=c.id
		WHERE t.eval_id=$1 AND c.label='a'`, id).Scan(&trial); err != nil {
		t.Fatal(err)
	}
	gradeLifecycleExec(t, f, `UPDATE evals SET status='grading',confirmed_at=now(),finished_at=NULL WHERE id=$1`, id)
	for _, reviewer := range []string{"lead", "cross"} {
		run, err := f.q.AdmitLeadEvalGrade(t.Context(), store.AdmitLeadEvalGradeParams{
			EvalID: id, TrialID: trial, Reviewer: pgconv.Text(reviewer),
			Harness: "claude", Model: pgconv.Text("sonnet"),
			PairOrdinal: pgtype.Int4{Int32: 1, Valid: true}, PairOrder: pgtype.Int4{Int32: 1, Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		gradeLifecycleExec(t, f, `UPDATE eval_gradings SET result='{"rubric_version":1,"preference":"Y"}',
			finished_at=now() WHERE run_id=$1`, run)
	}
	gradeLifecycleExec(t, f, `UPDATE evals SET status='completed',finished_at=now() WHERE id=$1`, id)
	after := runComparisonCoverage(t, f, id)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("same-trial pairwise grades changed comparison: candidates %v -> %v; quality %+v -> %+v",
			before.Candidates, after.Candidates, before.Quality, after.Quality)
	}
}

func TestCompareSnapshotEligibilityLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	repo := comparisonCoverageRepo(t, f)
	seed := func(issue, hour int, base string, a, b int) uuid.UUID {
		t.Helper()
		id := seedComparisonCoverageEval(t, f, repo, issue, hour, base)
		seedComparisonCoverageGrades(t, f, id, a, b)
		return id
	}
	anchor := seed(1, 1, base, 5, 1)
	older := seed(1, 0, strings.Repeat("d", 40), 2, 2)
	gradeLifecycleExec(t, f, `UPDATE eval_trials SET patch=NULL, artifacts_purged_at=now() WHERE eval_id=$1`, anchor)
	newerFailed := seed(1, 2, strings.Repeat("c", 40), 0, 0)
	gradeLifecycleExec(t, f, `UPDATE evals SET status='failed' WHERE id=$1`, newerFailed)
	gradeLifecycleExec(t, f, `UPDATE eval_trials SET status='failed',patch=NULL,patch_size=NULL,patch_sha256=NULL WHERE eval_id=$1`, newerFailed)
	oneSidedA := seed(2, 3, base, 5, 0)
	oneSidedB := seed(2, 4, base, 0, 1)
	gradeLifecycleExec(t, f, `UPDATE evals SET issue_digest=repeat('e',64) WHERE id=$1`, oneSidedB)

	got := runComparisonCoverage(t, f, anchor, newerFailed, oneSidedA, oneSidedB, older)
	if !slices.Equal(got.EvalIDs, []uuid.UUID{anchor}) || got.Quality.N != 1 || got.Quality.Mean == nil ||
		(*got.Quality.Mean != 4 && *got.Quality.Mean != -4) {
		t.Fatalf("purged snapshot selection = %v, quality = %+v", got.EvalIDs, got.Quality)
	}
	for _, c := range got.Candidates {
		if c.N != 1 || c.Passes != 1 || c.Ungraded != 0 {
			t.Errorf("purged candidate %s: N=%d passes=%d ungraded=%d", c.Label, c.N, c.Passes, c.Ungraded)
		}
	}
	for _, want := range []apitypes.EvalComparisonExclusion{
		{EvalID: newerFailed, Reason: "superseded_snapshot"},
		{EvalID: older, Reason: "superseded_snapshot"},
		{EvalID: oneSidedA, Reason: "no_paired_graded_snapshot"},
		{EvalID: oneSidedB, Reason: "no_paired_graded_snapshot"},
	} {
		if len(got.ExcludedEvals) != 4 || !slices.Contains(got.ExcludedEvals, want) {
			t.Errorf("missing exclusion %+v in %v", want, got.ExcludedEvals)
		}
	}
}

func TestCompareDistinctReposAndIDOrderLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	repo := comparisonCoverageRepo(t, f)
	otherRepo := uuid.New()
	gradeLifecycleExec(t, f, `INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		SELECT $2,connection_id,43,'g/other','https://forge.test/g/other',default_branch,true FROM repos WHERE id=$1`, repo, otherRepo)

	anchor := seedComparisonCoverageEval(t, f, repo, 1, 1, base)
	seedComparisonCoverageGrades(t, f, anchor, 4, 3)
	other := seedComparisonCoverageEval(t, f, otherRepo, 1, 2, base)
	seedComparisonCoverageGrades(t, f, other, 5, 2)
	ids := []uuid.UUID{anchor, other}
	for issue := 2; issue <= 4; issue++ {
		id := seedComparisonCoverageEval(t, f, repo, issue, issue+1, base)
		seedComparisonCoverageGrades(t, f, id, issue+1, 2)
		ids = append(ids, id)
	}
	wantIDs := slices.Clone(ids)
	for rubric := 2; rubric <= 3; rubric++ {
		id := seedComparisonCoverageEval(t, f, repo, 1, rubric+5, base)
		gradeLifecycleExec(t, f, `UPDATE evals SET grade_config=jsonb_set(grade_config,'{rubric_version}',to_jsonb($2::int)) WHERE id=$1`, id, rubric)
		ids = append(ids, id)
	}
	want := runComparisonCoverage(t, f, ids...)
	if len(want.EvalIDs) != len(wantIDs) || want.Quality.N != 5 || want.Quality.Mean == nil || want.Quality.Interval == nil ||
		want.CostUSD.Interval == nil || want.ActiveMS.Interval == nil ||
		(*want.Quality.Mean != 2 && *want.Quality.Mean != -2) {
		t.Fatalf("repository/issue pairs: selected = %v, quality = %+v", want.EvalIDs, want.Quality)
	}
	for _, id := range wantIDs {
		if !slices.Contains(want.EvalIDs, id) {
			t.Fatalf("missing selected eval %s in %v", id, want.EvalIDs)
		}
	}
	if len(want.ExcludedEvals) != 2 {
		t.Fatalf("excluded evals = %v, want both rubric mismatches", want.ExcludedEvals)
	}
	slices.Reverse(ids[1:])
	got := runComparisonCoverage(t, f, ids...)
	// Explicit selection lists mismatches in request order. The bootstrap
	// results and eligible issue order are independent of that presentation.
	if !slices.Equal(want.EvalIDs, got.EvalIDs) || !reflect.DeepEqual(want.Quality, got.Quality) ||
		!reflect.DeepEqual(want.CostUSD, got.CostUSD) || !reflect.DeepEqual(want.ActiveMS, got.ActiveMS) {
		t.Fatalf("paired comparison changed with reordered IDs: selections %v -> %v; quality %+v -> %+v",
			want.EvalIDs, got.EvalIDs, want.Quality, got.Quality)
	}
}

func comparisonCoverageRepo(t *testing.T, f artifactFixture) uuid.UUID {
	t.Helper()
	var repo uuid.UUID
	if err := f.pool.QueryRow(t.Context(), `SELECT repo_id FROM evals WHERE id=$1`, f.evalID).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	return repo
}

func seedComparisonCoverageEval(t *testing.T, f artifactFixture, repo uuid.UUID, issue, hour int, base string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	gradeLifecycleExec(t, f, `INSERT INTO evals
		(id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,issue_digest,base_sha,
		 max_trials,trial_settings,admission_summary,grade_config,created_at,status,finished_at)
		VALUES ($1,$2,$3,$1::uuid::text,$4,'issue','',repeat('a',64),$5,2,
		'{"version":1,"candidates":{"a":{"harness":"claude","model":"sonnet","effort":"medium"},
		"b":{"harness":"claude","model":"opus","effort":"high"}}}', '{}',
		'{"rubric_version":1,"lead_reviewer":{"harness":"claude","model":"haiku"}}', $6,'completed',now())`,
		id, f.worker.UserID, repo, issue, base, time.Unix(int64(hour)*3600, 0))
	gradeLifecycleExec(t, f, `INSERT INTO eval_candidates(eval_id,label,harness,model,effort,trials)
		VALUES ($1,'a','claude','sonnet','',1),($1,'b','claude','opus','',1)`, id)
	return id
}

func seedComparisonCoverageGrades(t *testing.T, f artifactFixture, id uuid.UUID, a, b int) {
	t.Helper()
	gradeLifecycleExec(t, f, `INSERT INTO eval_trials
		(eval_id,candidate_id,ordinal,base_sha,status,finished_at,patch,patch_size,patch_sha256,usage_finalized_at,usage_snapshot,cost_status,cost_usd,active_ms)
		SELECT c.eval_id,c.id,1,e.base_sha,'completed',now(),p.body,octet_length(p.body),encode(sha256(p.body),'hex'),now(),'{}','metered',
			CASE c.label WHEN 'a' THEN $2::int ELSE $3::int END,
			CASE c.label WHEN 'a' THEN $2::int*100 ELSE $3::int*100 END
		FROM eval_candidates c JOIN evals e ON e.id=c.eval_id
		CROSS JOIN (SELECT convert_to('fixture patch','UTF8') AS body) p WHERE e.id=$1`, id, a, b)
	gradeLifecycleExec(t, f, `INSERT INTO eval_gradings(eval_id,trial_id,reviewer,result,finished_at)
		SELECT t.eval_id,t.id,'lead',jsonb_build_object('rubric_version',1,'verdict','pass','criteria',
			(SELECT jsonb_object_agg(key,jsonb_build_object('score',v.score))
			FROM unnest(ARRAY['solves_issue','acceptance_criteria','correctness','tests','scope_discipline','maintainability']) key)),now()
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id
		CROSS JOIN LATERAL (SELECT CASE c.label WHEN 'a' THEN $2::int ELSE $3::int END AS score) v
		WHERE t.eval_id=$1 AND v.score>0`, id, a, b)
}

func runComparisonCoverage(t *testing.T, f artifactFixture, ids ...uuid.UUID) apitypes.EvalComparison {
	t.Helper()
	got, err := f.svc.Compare(t.Context(), f.worker.UserID, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	return got
}
