package evalsvc

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/evalsvc/stats"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestCompareInvalidSelectors(t *testing.T) {
	svc := New(nil, nil, nil)
	for _, tc := range []struct {
		ids         []uuid.UUID
		fingerprint string
	}{
		{},
		{[]uuid.UUID{uuid.New()}, strings.Repeat("a", 64)},
		{make([]uuid.UUID, 51), ""},
		{[]uuid.UUID{uuid.Nil}, ""},
		{nil, strings.Repeat("z", 64)},
	} {
		if _, err := svc.Compare(t.Context(), uuid.New(), tc.ids, tc.fingerprint); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("Compare with %d IDs and fingerprint %q: %v", len(tc.ids), tc.fingerprint, err)
		}
	}
}

func TestCompareIssuePairedLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	ctx := t.Context()
	var owner, repo uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT owner_user_id,repo_id FROM evals WHERE id=$1`, f.evalID).Scan(&owner, &repo); err != nil {
		t.Fatal(err)
	}

	seed := func(issue int, hour int, sha, reviewer string, swap bool) uuid.UUID {
		t.Helper()
		id := uuid.New()
		a, b := "sonnet", "opus"
		if swap {
			a, b = b, a
		}
		gradeLifecycleExec(t, f, `INSERT INTO evals
			(id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,issue_digest,base_sha,
			 max_trials,trial_settings,admission_summary,grade_config,created_at,status,finished_at)
			VALUES ($1,$2,$3,$1::uuid::text,$4,'issue','private body',repeat('a',64),$5,
			 6,jsonb_build_object('version',1,'candidates',jsonb_build_object(
			 'a',jsonb_build_object('harness','claude','model',$8::text,'effort','high'),
			 'b',jsonb_build_object('harness','claude','model',$9::text,'effort','high'))),'{}',jsonb_build_object('rubric_version',1,'lead_reviewer',
			 jsonb_build_object('harness','claude','model',$6::text),'vendor_secret_id','credential binding'),
			 $7,'completed',now())`, id, owner, repo, issue, sha, reviewer, time.Unix(int64(hour)*3600, 0), a, b)
		gradeLifecycleExec(t, f, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
			VALUES ($1,'a','claude',$2,'',3),($1,'b','claude',$3,'',3)`, id, a, b)
		return id
	}
	addTrials := func(id uuid.UUID, costUnknown bool) {
		t.Helper()
		gradeLifecycleExec(t, f, `INSERT INTO eval_trials
			(eval_id,candidate_id,ordinal,base_sha,status,finished_at,patch_size,active_ms,usage_finalized_at,usage_snapshot,cost_status,cost_usd)
			SELECT c.eval_id,c.id,n,e.base_sha,'completed',now(),42,
			 CASE WHEN c.model='sonnet' THEN 20 ELSE 10 END,now(),'{}',
			 CASE WHEN c.model='opus' AND $2::boolean THEN 'unreported' ELSE 'metered' END,
			 CASE WHEN c.model='sonnet' THEN 0 WHEN NOT $2::boolean THEN 2 END
			FROM eval_candidates c JOIN evals e ON e.id=c.eval_id CROSS JOIN generate_series(1,3) n WHERE c.eval_id=$1`, id, costUnknown)
		gradeLifecycleExec(t, f, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
			SELECT t.eval_id,t.id,'lead',jsonb_build_object('rubric_version',1,'verdict',
			 CASE WHEN c.model='sonnet' AND t.ordinal=3 THEN 'fail' ELSE 'pass' END,
			 'criteria',(SELECT jsonb_object_agg(key,jsonb_build_object('score',
			 CASE WHEN c.model='sonnet' THEN 5 ELSE 3 END,'evidence','private evidence'))
			 FROM unnest(ARRAY['solves_issue','acceptance_criteria','correctness','tests','scope_discipline','maintainability']) key)),now()
			FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id WHERE t.eval_id=$1`, id)
	}

	anchor := seed(1, 20, base, "haiku", false)
	addTrials(anchor, false)
	one, err := f.svc.Compare(ctx, owner, []uuid.UUID{anchor}, "")
	if err != nil {
		t.Fatal(err)
	}
	if one.PassRateDifferenceStatus != "insufficient data" || one.Quality.BetterCandidate != "" ||
		one.Quality.N != 1 || one.Candidates[0].N != 3 || one.Candidates[1].N != 3 ||
		one.Candidates[0].Passes+one.Candidates[1].Passes != 5 {
		t.Fatalf("single eval comparison: %+v", one)
	}

	ids := []uuid.UUID{anchor}
	for i := 2; i <= 5; i++ {
		id := seed(i, i, base, "haiku", i%2 == 0)
		addTrials(id, i == 2)
		ids = append(ids, id)
	}
	repeat := seed(1, 6, base, "haiku", true)
	addTrials(repeat, false)
	gradeLifecycleExec(t, f, `UPDATE eval_gradings g SET result=jsonb_set(result,'{criteria,tests,score}','null')
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id
		WHERE g.trial_id=t.id AND t.eval_id=$1 AND c.model='sonnet' AND t.ordinal=1`, repeat)
	gradeLifecycleExec(t, f, `UPDATE eval_trials t SET status='infra_failure'
		FROM eval_candidates c WHERE c.id=t.candidate_id AND t.eval_id=$1 AND c.model='sonnet' AND t.ordinal=2`, repeat)
	gradeLifecycleExec(t, f, `UPDATE eval_gradings g SET result='{"verdict":"unknown"}'
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id
		WHERE g.trial_id=t.id AND t.eval_id=$1 AND c.model='opus' AND t.ordinal=2`, repeat)
	gradeLifecycleExec(t, f, `UPDATE eval_trials t SET status='failed',patch_size=NULL
		FROM eval_candidates c WHERE c.id=t.candidate_id AND t.eval_id=$1 AND c.model='opus' AND t.ordinal=3`, repeat)
	newerUnpaired := seed(1, 30, strings.Repeat("d", 40), "haiku", false)
	mismatch := seed(2, 10, base, "sonnet", false)
	ids = append(ids, repeat, newerUnpaired, mismatch)

	all, err := f.svc.Compare(ctx, owner, ids, "")
	if err != nil {
		t.Fatal(err)
	}
	wantExclusions := []apitypes.EvalComparisonExclusion{{EvalID: mismatch, Reason: "fingerprint_mismatch"}, {EvalID: newerUnpaired, Reason: "superseded_snapshot"}}
	if all.PassRateDifferenceStatus != "not assessed" || all.Fingerprint != one.Fingerprint || len(all.EvalIDs) != 6 || !reflect.DeepEqual(all.ExcludedEvals, wantExclusions) {
		t.Fatalf("unexpected eval selection: %+v", all)
	}
	a, b := all.Candidates[0], all.Candidates[1]
	direction := 1.0
	if a.Label == "b" {
		a, b = b, a
		direction = -1
	}
	if a.N != 17 || a.Passes != 11 || len(a.InfrastructureFailures) != 1 || len(a.QualityExcludedTrials) != 1 ||
		b.N != 17 || b.Passes != 16 || b.Ungraded != 1 {
		t.Fatalf("unexpected pass counts or exclusions: %+v %+v", a, b)
	}
	for _, tc := range []struct {
		metric apitypes.EvalComparisonMetric
		issues int
		diff   float64
		better string
	}{
		{all.Quality, 5, 2, "a"},
		{all.CostUSD, 4, -2, "a"},
		{all.ActiveMS, 5, 10, "b"},
	} {
		got := tc.metric
		tc.diff *= direction
		if got.N != tc.issues || got.Mean == nil || *got.Mean != tc.diff || got.Interval == nil ||
			got.Interval.Lower != tc.diff || got.Interval.Upper != tc.diff || got.BetterCandidate != tc.better {
			t.Errorf("metric = %+v, want %d pairs, %g difference, better %s", got, tc.issues, tc.diff, tc.better)
		}
	}
	found, err := f.svc.Compare(ctx, owner, nil, strings.ToUpper(all.Fingerprint))
	if err != nil || !reflect.DeepEqual(found.Quality.EvalPaired, all.Quality.EvalPaired) || !reflect.DeepEqual(found.EvalIDs, all.EvalIDs) {
		t.Fatalf("fingerprint selection: %+v, %v", found, err)
	}
	for _, selection := range [][]uuid.UUID{{anchor}, {anchor, uuid.New()}} {
		if _, err := f.svc.Compare(ctx, uuid.New(), selection, ""); !errors.Is(err, ErrNotFound) {
			t.Errorf("non-owner lookup error: %v", err)
		}
	}
	if _, err := f.svc.Compare(ctx, owner, []uuid.UUID{anchor, uuid.New()}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("partial ID lookup error: %v", err)
	}

	checkCosts := func(result apitypes.EvalComparison, knownIssues int) {
		t.Helper()
		if !reflect.DeepEqual(result.TradeOff.NonDominated, []string{"a"}) ||
			!reflect.DeepEqual(result.TradeOff.UnknownCost, []string{"b"}) ||
			!reflect.DeepEqual(result.Composite.DroppedTerms, []string{"cost"}) {
			t.Fatalf("descriptive cost trade-off: %+v, composite: %+v", result.TradeOff, result.Composite)
		}
		for _, candidate := range result.Candidates {
			cost := candidate.Estimates.CostUSD
			if candidate.Label == "a" {
				if cost.N != knownIssues || cost.Value == nil || *cost.Value != 0 {
					t.Fatalf("metered zero over %d issues: %+v", knownIssues, cost)
				}
			} else if cost.N != 0 || cost.Value != nil {
				t.Fatalf("unknown cost with mixed evidence: %+v", cost)
			}
		}
	}
	checkCosts(all, 5)
	for _, status := range []string{"subscription", "unreported"} {
		for _, model := range []string{"opus", "sonnet"} {
			t.Run(status+" "+model, func(t *testing.T) {
				// Leave the original all-unreported opus issue untouched.
				const changedTrials = `FROM eval_candidates c WHERE c.id=t.candidate_id AND t.eval_id=ANY($1::uuid[])
					AND c.model=$2 AND t.ordinal=1 AND (t.eval_id<>$3 OR c.model<>'opus')`
				gradeLifecycleExec(t, f, `UPDATE eval_trials t SET cost_status=$4, cost_usd=NULL `+changedTrials, ids, model, ids[1], status)
				mixed, err := f.svc.Compare(t.Context(), owner, ids, "")
				if err != nil {
					t.Fatal(err)
				}
				if model == "opus" {
					checkCosts(mixed, 5)
				}
				if mixed.CostUSD.N != 0 || mixed.CostUSD.Mean != nil || mixed.CostUSD.Interval != nil ||
					mixed.CostUSD.Status != "insufficient data" || mixed.CostUSD.BetterCandidate != "" {
					t.Fatalf("mixed-cost issues contributed a paired cost decision: %+v", mixed.CostUSD)
				}
				gradeLifecycleExec(t, f, `UPDATE eval_trials t SET cost_status='metered',
					cost_usd=CASE WHEN c.model='sonnet' THEN 0 ELSE 2 END `+changedTrials, ids, model, ids[1])
			})
		}
	}
}

func TestCompareDiscoveryTimeoutLiveDB(t *testing.T) {
	base := strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	ctx := t.Context()
	var repo uuid.UUID
	if err := f.pool.QueryRow(ctx, "SELECT repo_id FROM evals WHERE id=$1", f.evalID).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	id := seedComparisonCoverageEval(t, f, repo, 100, 1, base)
	anchor := runComparisonCoverage(t, f, id)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var configured string
	probe := &comparisonQueryProbe{DBTX: tx, queryOverride: func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
		if err := tx.QueryRow(ctx, "SHOW statement_timeout").Scan(&configured); err != nil {
			return nil, err
		}
		return tx.Query(ctx, sql, args...)
	}}
	q := store.New(probe)
	found, err := loadComparisonEvals(ctx, tx, q, f.worker.UserID, nil, anchor.Fingerprint)
	if err != nil || len(found) != 1 || found[0].ID != id || configured != "2s" {
		t.Fatalf("discovery control: found %v, statement_timeout=%q, error=%v", found, configured, err)
	}

	probe.queryOverride = func(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
		// Exercise a real PostgreSQL timeout at the metadata query without a two-second wait.
		if _, err := setComparisonDiscoveryTimeout(ctx, tx, "5ms"); err != nil {
			return nil, err
		}
		return tx.Query(ctx, "SELECT pg_sleep(0.1)")
	}
	found, err = loadComparisonEvals(ctx, tx, q, f.worker.UserID, nil, anchor.Fingerprint)
	if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "discovery incomplete, use explicit eval IDs") || len(found) != 0 {
		t.Fatalf("timed out discovery: found %v, error=%v", found, err)
	}
}

func TestCompareTrialClassification(t *testing.T) {
	complete := store.ListEvalComparisonTrialsRow{
		Status: "completed", PatchSize: pgtype.Int8{Int64: 1, Valid: true}, LeadVerdict: "pass", LeadScores: []byte("[5,5,5,5,5,5]"),
	}
	for _, tc := range []struct {
		name                                  string
		row                                   store.ListEvalComparisonTrialsRow
		evalStatus                            string
		cross                                 bool
		passes, n, ungraded, pending, quality int
		graded                                bool
	}{
		{"pending cross", complete, "grading", true, 0, 0, 0, 1, 0, false},
		{"missing cross after finish", complete, "completed", true, 0, 0, 1, 0, 0, false},
		{"completed lead review", complete, "completed", false, 1, 1, 0, 0, 1, true},
		{"candidate failed", store.ListEvalComparisonTrialsRow{Status: "failed"}, "completed", false, 0, 1, 0, 0, 0, false},
		{"trial pending", store.ListEvalComparisonTrialsRow{Status: "not_started"}, "grading", false, 0, 0, 0, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var side comparisonSide
			if err := side.addTrial(tc.row, tc.cross, tc.evalStatus); err != nil {
				t.Fatal(err)
			}
			if side.count.Passes != tc.passes || side.count.Denominator != tc.n ||
				side.count.Ungraded != tc.ungraded || side.count.Pending != tc.pending ||
				side.quality.n != tc.quality || side.graded != tc.graded {
				t.Fatalf("unexpected classification: %+v", side)
			}
		})
	}
	complete.CrossVerdict = "unknown"
	var unknown comparisonSide
	if err := unknown.addTrial(complete, true, "completed"); err != nil || unknown.count.Ungraded != 1 || unknown.quality.n != 0 {
		t.Fatalf("unknown cross grading: %+v (%v)", unknown, err)
	}
	for _, reason := range []string{"cancelled", "spend_threshold", "configuration_invalidated"} {
		var side comparisonSide
		row := store.ListEvalComparisonTrialsRow{Status: "not_started", FailureReason: pgtype.Text{String: reason, Valid: true}}
		if err := side.addTrial(row, false, "grading"); err != nil || side.graded || side.count.Denominator != 1 ||
			side.count.Passes != 0 || len(side.stopped) != 1 || side.stopped[0].Reason != reason {
			t.Fatalf("stop %q: %+v (%v)", reason, side, err)
		}
	}
}

type comparisonQueryProbe struct {
	store.DBTX
	query         string
	args          []any
	queryOverride func(context.Context, string, ...any) (pgx.Rows, error)
}

func (p *comparisonQueryProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.query, p.args = sql, args
	if p.queryOverride != nil {
		return p.queryOverride(ctx, sql, args...)
	}
	return p.DBTX.Query(ctx, sql, args...)
}

func TestCompareDiscoveryPlanLiveDB(t *testing.T) {
	f := newArtifactFixture(t, strings.Repeat("b", 40), 0)
	ctx := t.Context()
	var owner, repo uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT owner_user_id,repo_id FROM evals WHERE id=$1`, f.evalID).Scan(&owner, &repo); err != nil {
		t.Fatal(err)
	}
	gradeLifecycleExec(t, f, `INSERT INTO evals
		(owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		 issue_digest,base_sha,max_trials,trial_settings,grade_config,admission_summary)
		SELECT $1,$2,'discovery-'||n,n,'','',repeat('a',64),repeat('b',40),2,
		 jsonb_build_object('version',1,'candidates',jsonb_build_object(
		 'a',jsonb_build_object('harness','claude','model','model-'||n,'effort',null),
		 'b',jsonb_build_object('harness','claude','model','opus','effort',null))),
		 '{"lead_reviewer":{"harness":"claude","model":"haiku"},"rubric_version":1,"endpoint":"https://reviewer.example.com"}','{}'
		FROM generate_series(1,1500) n`, owner, repo)
	gradeLifecycleExec(t, f, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		SELECT id,label,'claude','inherit','',1
		FROM evals CROSS JOIN (VALUES ('a'),('b')) candidate(label) WHERE owner_user_id=$1 AND id<>$2`, owner, f.evalID)
	var anchor uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT id FROM evals WHERE owner_user_id=$1 AND idempotency_key='discovery-1'`, owner).Scan(&anchor); err != nil {
		t.Fatal(err)
	}
	one, err := f.svc.Compare(ctx, owner, []uuid.UUID{anchor}, "")
	if err != nil || len(one.Fingerprint) != 64 {
		t.Fatalf("anchor fingerprint %q: %v", one.Fingerprint, err)
	}
	probe := &comparisonQueryProbe{DBTX: f.pool}
	q := store.New(probe)
	for _, fingerprint := range []string{one.Fingerprint, strings.Repeat("0", 64)} {
		rows, err := q.ListEvalComparisonMetadata(ctx, store.ListEvalComparisonMetadataParams{
			OwnerID: owner, FingerprintFilter: pgtype.Text{String: fingerprint, Valid: true},
		})
		want := 0
		if fingerprint == one.Fingerprint {
			want = 1
		}
		if err != nil || len(rows) != want {
			t.Fatalf("discovery returned %d rows, want %d (%v)", len(rows), want, err)
		}
		var plan []byte
		if err := f.pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+probe.query, probe.args...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plan), `"Node Type": "Sort"`) || strings.Contains(string(plan), `"Node Type": "CTE Scan"`) {
			t.Fatalf("discovery should stream parents, got %s", plan)
		}
	}
	gradeLifecycleExec(t, f, `UPDATE evals SET trial_settings=trial_settings #- '{candidates,a,effort}' WHERE id=$1`, anchor)
	missing, err := f.svc.Compare(ctx, owner, []uuid.UUID{anchor}, "")
	if err != nil || len(missing.ExcludedEvals) != 1 || missing.ExcludedEvals[0].Reason != "frozen_candidate_unavailable" ||
		missing.Quality.Status != "insufficient data" || missing.CostUSD.Status != "insufficient data" || missing.ActiveMS.Status != "insufficient data" {
		t.Fatalf("missing frozen effort: %+v (%v)", missing.ExcludedEvals, err)
	}
}

func TestCompareEqualDecimalCosts(t *testing.T) {
	var left, right comparisonSide
	for _, pair := range [][2]string{{"0.10", "0.15"}, {"0.20", "0.15"}} {
		for i, s := range []*comparisonSide{&left, &right} {
			var cost pgtype.Numeric
			if err := cost.Scan(pair[i]); err != nil {
				t.Fatal(err)
			}
			if err := s.addTrial(store.ListEvalComparisonTrialsRow{
				Status: "failed", CostStatus: pgtype.Text{String: "metered", Valid: true}, CostUsd: cost,
			}, false, "completed"); err != nil {
				t.Fatal(err)
			}
		}
	}
	var differences []*big.Rat
	for range 3 {
		differences = appendPairedDifference(differences, left.cost, right.cost)
	}
	metric := comparisonMetric(&apitypes.EvalComparison{}, differences, [32]byte{}, false)
	if metric.Mean == nil || *metric.Mean != 0 || metric.Status != "insufficient data" || metric.BetterCandidate != "" {
		t.Fatalf("equal decimal means should tie: %+v", metric)
	}
}

func TestCompareBootstrapExactZeroEndpoint(t *testing.T) {
	var ids []uuid.UUID
	var differences []*big.Rat
	for i, cents := range []int64{-30, 40, 90, 90} {
		ids = append(ids, uuid.UUID{15: byte(i + 1)})
		var left, right comparisonMean
		left.add(big.NewRat(100+cents, 100))
		right.add(big.NewRat(1, 1))
		differences = appendPairedDifference(differences, left, right)
	}
	got := comparisonMetric(&apitypes.EvalComparison{Candidates: [2]apitypes.EvalComparisonCandidate{{Label: "a"}, {Label: "b"}}}, differences, comparisonSeed(ids), false)
	if got.Interval == nil || got.Interval.Lower != 0 || got.Status != "insufficient data" || got.BetterCandidate != "" {
		t.Fatalf("expected an interval touching zero with no better candidate, got %+v (interval %+v)", got, got.Interval)
	}
}

func TestCompareBootstrapIgnoresExcludedSnapshot(t *testing.T) {
	candidates := []comparisonCandidate{
		{ID: uuid.UUID{15: 20}, Label: "a", Fingerprint: "a"},
		{ID: uuid.UUID{15: 21}, Label: "b", Fingerprint: "b"},
	}
	result := apitypes.EvalComparison{Candidates: [2]apitypes.EvalComparisonCandidate{
		{Label: "a", Fingerprint: "a"}, {Label: "b", Fingerprint: "b"},
	}}
	evals := make(map[uuid.UUID]*comparisonEval)
	var ids []uuid.UUID
	for i, amount := range []int{1, 2, 4, 8, 16, 32, 64, 128} {
		id := uuid.UUID{15: byte(i + 1)}
		var cost, zero pgtype.Numeric
		if err := cost.Scan(strconv.Itoa(amount)); err != nil {
			t.Fatal(err)
		}
		if err := zero.Scan("0"); err != nil {
			t.Fatal(err)
		}
		evals[id] = &comparisonEval{
			ID: id, Issue: comparisonIssue{IID: int64(i + 1)}, Snapshot: comparisonSnapshot{Base: "current"},
			Candidates: candidates,
			Trials: []store.ListEvalComparisonTrialsRow{
				{CandidateID: candidates[0].ID, Status: "completed", LeadVerdict: "pass", LeadScores: []byte("[3,3,3,3,3,3]"),
					PatchSize: pgtype.Int8{Int64: 1, Valid: true}, CostStatus: pgtype.Text{String: "metered", Valid: true}, CostUsd: cost},
				{CandidateID: candidates[1].ID, Status: "completed", LeadVerdict: "pass", LeadScores: []byte("[3,3,3,3,3,3]"),
					PatchSize: pgtype.Int8{Int64: 1, Valid: true}, CostStatus: pgtype.Text{String: "metered", Valid: true}, CostUsd: zero},
			},
		}
		ids = append(ids, id)
	}
	excludedID := uuid.UUID{15: 9}
	excluded := *evals[ids[0]]
	excluded.ID = excludedID
	excluded.Snapshot.Base = "older"
	evals[excludedID] = &excluded

	want, err := compareIssues(result, evals, ids, stats.WeightUnits{}, "default")
	if err != nil {
		t.Fatal(err)
	}
	got, err := compareIssues(result, evals, append(ids, excludedID), stats.WeightUnits{}, "default")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.EvalIDs, want.EvalIDs) ||
		!slices.Equal(got.ExcludedEvals, []apitypes.EvalComparisonExclusion{{EvalID: excludedID, Reason: "superseded_snapshot"}}) {
		t.Fatalf("selected %v, excluded %v", got.EvalIDs, got.ExcludedEvals)
	}
	if want.CostUSD.Interval == nil || !reflect.DeepEqual(got.CostUSD.Interval, want.CostUSD.Interval) {
		t.Fatalf("adding an excluded snapshot changed the cost interval from %v to %v", want.CostUSD.Interval, got.CostUSD.Interval)
	}
}
