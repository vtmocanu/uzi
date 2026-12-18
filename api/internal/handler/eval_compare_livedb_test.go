package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/clitoken"

	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

func TestEvalCompareRouteLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forgesvc.New(fixture.q, fixture.box, time.Second, nil),
		fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	owner := cliSeedUser(t, pool, true)
	other := cliSeedUser(t, pool, false)
	token := cliMintToken(t, pool, owner, "user")
	otherToken := cliMintToken(t, pool, other, "user")
	repo := cliSeedOwnedRepo(t, pool, owner)
	id := uuid.New()
	cliMustExec(t, pool, `INSERT INTO evals
		(id,owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		 issue_digest,base_sha,max_trials,trial_settings,grade_config,admission_summary,
		 status,confirmed_at,finished_at)
		VALUES ($1,$2,$3,'compare-test',42,'issue','',repeat('a',64),repeat('b',40),6,
		 '{"version":1,"candidates":{"a":{"harness":"claude","model":"sonnet","effort":null},"b":{"harness":"claude","model":"opus","effort":null}}}',
		 '{"lead_reviewer":{"harness":"claude","model":"haiku"},"endpoint":"https://reviewer.example.com","rubric_version":1}',
		 '{}','completed',now(),now())`, id, owner, repo)
	cliMustExec(t, pool, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		VALUES ($1,'a','claude','sonnet','',3),($1,'b','claude','opus','',3)`, id)
	cliMustExec(t, pool, `INSERT INTO eval_trials (eval_id,candidate_id,ordinal,base_sha,status,finished_at,patch_size)
		SELECT c.eval_id,c.id,n,repeat('b',40),'completed',now(),42
		FROM eval_candidates c CROSS JOIN generate_series(1,3) n WHERE c.eval_id=$1`, id)
	cliMustExec(t, pool, `INSERT INTO eval_gradings (eval_id,trial_id,reviewer,result,finished_at)
		SELECT t.eval_id,t.id,'lead',jsonb_build_object('rubric_version',1,'verdict',
			CASE WHEN c.label='a' AND t.ordinal=3 THEN 'fail' ELSE 'pass' END),now()
		FROM eval_trials t JOIN eval_candidates c ON t.eval_id=c.eval_id AND t.candidate_id=c.id
		WHERE t.eval_id=$1`, id)

	const path = "/api/evals/compare"
	assertStatus := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
	}
	idsPath := path + "?ids=" + id.String()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, idsPath, nil))
	assertStatus(rec, http.StatusUnauthorized)
	assertStatus(bearerReq(router, http.MethodGet, idsPath, otherToken), http.StatusNotFound)
	assertStatus(bearerReq(router, http.MethodGet, path+"?ids="+uuid.NewString(), token), http.StatusNotFound)
	for _, suffix := range []string{"", "?ids=", "?fingerprint=bad", "?ids=" + id.String() + "&fingerprint=" + strings.Repeat("a", 64),
		"?ids=" + strings.Repeat(id.String()+",", 50) + id.String()} {
		assertStatus(bearerReq(router, http.MethodGet, path+suffix, token), http.StatusBadRequest)
	}
	rec = bearerReq(router, http.MethodGet, idsPath, token)
	assertStatus(rec, http.StatusOK)
	var view struct {
		Fingerprint string `json:"fingerprint"`
		Status      string `json:"pass_rate_difference_status"`
		Candidates  []struct {
			Passes   int `json:"passes"`
			N        int `json:"n"`
			Interval *struct {
				Lower float64 `json:"lower"`
				Upper float64 `json:"upper"`
			} `json:"pass_interval"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || len(view.Fingerprint) != 64 || view.Status != "insufficient data" {
		t.Fatalf("unexpected comparison: %s (%v)", rec.Body.String(), err)
	}
	var passes []int
	for _, c := range view.Candidates {
		if c.N != 3 || c.Interval == nil || c.Interval.Lower >= c.Interval.Upper {
			t.Fatalf("missing pass interval: %s", rec.Body.String())
		}
		passes = append(passes, c.Passes)
	}
	slices.Sort(passes)
	if !slices.Equal(passes, []int{2, 3}) {
		t.Fatalf("pass counts = %v, want 2 and 3", passes)
	}
	assertStatus(bearerReq(router, http.MethodGet, path+"?fingerprint="+view.Fingerprint, token), http.StatusOK)
	assertStatus(bearerReq(router, http.MethodGet, path+"?fingerprint="+view.Fingerprint, otherToken), http.StatusNotFound)
	assertStatus(bearerReq(router, http.MethodGet, path+"?fingerprint="+strings.Repeat("0", 64), token), http.StatusNotFound)
	t.Run("weights authorization and unknown cost", func(t *testing.T) {
		testEvalWeightsRoute(t, router, pool, owner, id, token, otherToken)
	})
	cliMustExec(t, pool, `INSERT INTO evals
		(owner_user_id,repo_id,idempotency_key,issue_iid,issue_title,issue_body,
		 issue_digest,base_sha,max_trials,trial_settings,grade_config,admission_summary)
		SELECT owner_user_id,repo_id,'compare-extra-'||n,issue_iid+n,issue_title,issue_body,
		       issue_digest,base_sha,max_trials,trial_settings,grade_config,admission_summary
		FROM evals CROSS JOIN generate_series(1,50) n WHERE id=$1`, id)
	cliMustExec(t, pool, `INSERT INTO eval_candidates (eval_id,label,harness,model,effort,trials)
		SELECT e.id,c.label,c.harness,c.model,c.effort,c.trials
		FROM evals e CROSS JOIN eval_candidates c
		WHERE e.owner_user_id=$1 AND e.id<>$2 AND c.eval_id=$2`, owner, id)
	var explicitIDs string
	if err := pool.QueryRow(t.Context(), `SELECT string_agg(id::text, ',') FROM (
		SELECT id FROM evals WHERE owner_user_id=$1 ORDER BY id LIMIT 50
	) selected`, owner).Scan(&explicitIDs); err != nil {
		t.Fatal(err)
	}
	assertStatus(bearerReq(router, http.MethodGet, path+"?ids="+explicitIDs, token), http.StatusOK)
	rec = bearerReq(router, http.MethodGet, path+"?fingerprint="+view.Fingerprint, token)
	assertStatus(rec, http.StatusBadRequest)
	if !strings.Contains(rec.Body.String(), "use explicit eval IDs") {
		t.Fatalf("missing overflow guidance: %s", rec.Body.String())
	}
}

func testEvalWeightsRoute(t *testing.T, router http.Handler, pool *pgxpool.Pool, owner, eval uuid.UUID, token, otherToken string) {
	t.Helper()
	const updatePath = "/api/evals/weights"
	const equal = `{"quality":1,"cost":1,"active_time":1}`
	const custom = `{"quality":33.33,"cost":50,"active_time":16.67}`
	const other = `{"quality":5,"cost":0,"active_time":0}`
	comparePath := "/api/evals/compare?ids=" + eval.String()
	// A CLI token of either kind carries its owner's identity; being an admin only lets the owner mint this
	// admin_ro (uza_) token, which may write the owner's weights like a uzc_ token.
	adminRO := cliMintToken(t, pool, owner, clitoken.ScopeAdminRO)
	jwt := cliMintJWT(t, pool, owner)
	assertCode := func(rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
		}
	}
	put := func(cred, body string) *httptest.ResponseRecorder {
		return bearerReqBody(router, http.MethodPut, updatePath, cred, body)
	}
	assertCode(put("", equal), http.StatusUnauthorized)
	defaults := decodeEvalWeightsComparison(t, bearerReq(router, http.MethodGet, comparePath, token))
	if defaults.Composite.WeightSource != "default" || defaults.Composite.Weights.Quality != defaults.Composite.Weights.Cost ||
		defaults.Composite.Weights.Cost != defaults.Composite.Weights.ActiveTime || defaults.Composite.Weights.Quality <= 0 {
		t.Fatalf("expected equal default weights: %+v", defaults.Composite)
	}
	assertCode(put(token, equal), http.StatusNoContent)
	saved := decodeEvalWeightsComparison(t, bearerReq(router, http.MethodGet, comparePath, token))
	if saved.Composite.WeightSource != "saved" || saved.Composite.Weights.Quality != 1 || saved.Composite.Weights.Cost != 1 ||
		saved.Composite.Weights.ActiveTime != 1 {
		t.Fatalf("equal weights did not round-trip: %+v", saved.Composite)
	}
	assertCode(put(otherToken, other), http.StatusNoContent)
	afterOther := decodeEvalWeightsComparison(t, bearerReq(router, http.MethodGet, comparePath, token))
	if afterOther.Composite.WeightSource != saved.Composite.WeightSource || afterOther.Composite.Weights != saved.Composite.Weights {
		t.Fatalf("another owner's write changed the saved weights: %+v", afterOther.Composite)
	}
	assertCode(put(adminRO, `{"quality":2,"cost":3,"active_time":4}`), http.StatusNoContent)
	byAdminRO := decodeEvalWeightsComparison(t, bearerReq(router, http.MethodGet, comparePath, token))
	if byAdminRO.Composite.WeightSource != "saved" || byAdminRO.Composite.Weights.Quality != 2 || byAdminRO.Composite.Weights.Cost != 3 ||
		byAdminRO.Composite.Weights.ActiveTime != 4 {
		t.Fatalf("the owner's read-only token did not save the weights: %+v", byAdminRO.Composite)
	}
	assertCode(cookieReq(t, router, http.MethodPut, updatePath, jwt, custom), http.StatusNoContent)
	baseline := bearerReq(router, http.MethodGet, comparePath, token)
	assertCode(baseline, http.StatusOK)
	req := httptest.NewRequest(http.MethodPut, updatePath, strings.NewReader(equal))
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // Test request to the in-process router.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assertCode(rec, http.StatusForbidden)
	for _, body := range []string{
		`{"quality":0,"cost":0,"active_time":0}`,
		`{"quality":0.001,"cost":1,"active_time":1}`,
		`{"quality":101,"cost":1,"active_time":1}`,
		`{"quality":"1","cost":1,"active_time":1}`,
		`{"quality":1,"cost":1}`,
	} {
		assertCode(put(token, body), http.StatusBadRequest)
	}
	over := httptest.NewRequest(http.MethodPut, updatePath, strings.NewReader(equal+strings.Repeat(" ", 1024)))
	over.ContentLength = -1
	over.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, over)
	assertCode(rec, http.StatusRequestEntityTooLarge)
	after := bearerReq(router, http.MethodGet, comparePath, token)
	assertCode(after, http.StatusOK)
	if baseline.Body.String() != after.Body.String() {
		t.Fatalf("refused writes changed the comparison: %s", after.Body.String())
	}

	cliMustExec(t, pool, `UPDATE eval_gradings g SET result=result || jsonb_build_object('criteria',(
		SELECT jsonb_object_agg(criterion,jsonb_build_object('score',4)) FROM unnest(
		 ARRAY['solves_issue','acceptance_criteria','correctness','tests','scope_discipline','maintainability']) criterion))
		WHERE g.eval_id=$1`, eval)
	for _, status := range []string{"unreported", "subscription"} {
		t.Run(status+" cost with some metered trials", func(t *testing.T) {
			cliMustExec(t, pool, `UPDATE eval_trials t SET
				usage_finalized_at=now(),usage_snapshot='{}',active_ms=100,
				cost_status=CASE WHEN c.label='a' OR t.ordinal=1 THEN 'metered' ELSE $2::text END,
				cost_usd=CASE WHEN c.label='a' THEN 0 WHEN t.ordinal=1 THEN 4 ELSE NULL END
				FROM eval_candidates c WHERE c.eval_id=$1 AND t.candidate_id=c.id`, eval, status)
			view := decodeEvalWeightsComparison(t, bearerReq(router, http.MethodGet, comparePath, token))
			assertEvalUnknownCost(t, &view)
		})
	}
}

func assertEvalUnknownCost(t *testing.T, view *apitypes.EvalComparison) {
	t.Helper()
	if !view.TradeOff.Descriptive || !slices.Equal(view.TradeOff.NonDominated, []string{"a"}) ||
		!slices.Equal(view.TradeOff.UnknownCost, []string{"b"}) ||
		!view.Composite.Descriptive || view.Composite.Status != "available" ||
		!slices.Equal(view.Composite.DroppedTerms, []string{"cost"}) ||
		view.Composite.EffectiveWeights.Cost != 0 || view.Composite.EffectiveWeights.Quality != 0.6666 ||
		view.Composite.EffectiveWeights.ActiveTime != 0.3334 || view.Composite.Weights.Quality != 33.33 ||
		view.Composite.Weights.Cost != 50 || view.Composite.Weights.ActiveTime != 16.67 {
		t.Fatalf("unexpected unknown-cost comparison: %+v / %+v", view.TradeOff, view.Composite)
	}
	for i, c := range view.Candidates {
		if (c.Label == "b" && c.Estimates.CostUSD.Value != nil) ||
			(c.Label == "a" && (c.Estimates.CostUSD.Value == nil || *c.Estimates.CostUSD.Value != 0)) ||
			view.Composite.Scores[i] == nil {
			t.Fatalf("unexpected estimates or score for %s: %+v", c.Label, c.Estimates)
		}
	}
}

func decodeEvalWeightsComparison(t *testing.T, rec *httptest.ResponseRecorder) apitypes.EvalComparison {
	t.Helper()
	var view apitypes.EvalComparison
	if err := json.Unmarshal(rec.Body.Bytes(), &view); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("comparison status=%d body=%s (%v)", rec.Code, rec.Body.String(), err)
	}
	return view
}
