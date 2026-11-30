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

	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

func TestEvalCompareRouteLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forgesvc.New(fixture.q, fixture.box, time.Second, nil),
		fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	owner := cliSeedUser(t, pool, false)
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
