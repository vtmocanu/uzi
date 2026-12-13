package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

func TestEvalsInProgressCountLiveDB(t *testing.T) {
	fixture, _, pool := cliLiveDB(t)
	forges := forgesvc.New(fixture.q, fixture.box, time.Second, nil)
	h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
	lim := mw.NewLimiter(100, time.Minute, nil)
	router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)

	owner := cliSeedUser(t, pool, false)
	foreign := cliSeedUser(t, pool, false)
	ownerRepo := cliSeedOwnedRepo(t, pool, owner)
	foreignRepo := cliSeedOwnedRepo(t, pool, foreign)
	ownerJWT := cliMintJWT(t, pool, owner)
	ownerToken := cliMintToken(t, pool, owner, "user")
	foreignToken := cliMintToken(t, pool, foreign, "user")

	const path = "/api/me/evals/in-progress-count"
	insertEval := func(t *testing.T, ownerID, repoID uuid.UUID, status string) {
		t.Helper()
		finished := "NULL"
		switch status {
		case "completed", "cancelled", "failed":
			finished = "now()"
		}
		cliMustExec(t, pool, `INSERT INTO evals
			(owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
			 issue_digest, base_sha, max_trials, admission_summary, status, finished_at)
			VALUES ($1, $2, $3, 42, 'issue', '', $4, $5, 1, '{}', $6, `+finished+`)`,
			ownerID, repoID, uuid.NewString(), strings.Repeat("b", 64), strings.Repeat("a", 40), status)
	}
	cookieReq := func(jwt string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // The test sends a session cookie to httptest.
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	count := func(t *testing.T, rec *httptest.ResponseRecorder) int64 {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		var out struct {
			Count int64 `json:"count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		return out.Count
	}
	check := func(t *testing.T, step string, wantOwner, wantForeign int64) {
		t.Helper()
		if got := count(t, cookieReq(ownerJWT, nil)); got != wantOwner {
			t.Fatalf("%s: owner cookie count = %d, want %d", step, got, wantOwner)
		}
		if got := count(t, bearerReq(router, http.MethodGet, path, ownerToken)); got != wantOwner {
			t.Fatalf("%s: owner bearer count = %d, want %d", step, got, wantOwner)
		}
		if got := count(t, bearerReq(router, http.MethodGet, path, foreignToken)); got != wantForeign {
			t.Fatalf("%s: foreign bearer count = %d, want %d", step, got, wantForeign)
		}
	}

	check(t, "no evals", 0, 0)
	insertEval(t, owner, ownerRepo, "running")
	insertEval(t, owner, ownerRepo, "running")
	check(t, "two running", 2, 0)
	insertEval(t, owner, ownerRepo, "grading")
	check(t, "plus grading", 3, 0)
	for _, status := range []string{"draft", "completed", "cancelled", "failed"} {
		insertEval(t, owner, ownerRepo, status)
	}
	check(t, "plus draft and terminal", 3, 0)
	for _, status := range []string{"running", "grading", "draft"} {
		insertEval(t, foreign, foreignRepo, status)
	}
	check(t, "foreign evals", 3, 2)

	t.Run("unauthenticated", func(t *testing.T) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		// The RequireUser middleware rejects before the handler runs, so the handler's
		// no-store is not asserted here (the handler unit test covers it).
	})

	t.Run("passive poll does not slide the session", func(t *testing.T) {
		var tokenVersion int32
		if err := pool.QueryRow(t.Context(), `SELECT token_version FROM users WHERE id = $1`, owner).Scan(&tokenVersion); err != nil {
			t.Fatalf("read token_version: %v", err)
		}
		// 10 minutes left against the fixture's one-hour TTL: past half-life, so a
		// non-passive request re-mints the cookies.
		short, err := auth.IssueToken(cliTestSecret, owner.String(), tokenVersion, 10*time.Minute)
		if err != nil {
			t.Fatalf("IssueToken: %v", err)
		}
		setsAuth := func(rec *httptest.ResponseRecorder) bool {
			for _, c := range rec.Result().Cookies() {
				if c.Name == auth.AuthCookieName {
					return true
				}
			}
			return false
		}
		rec := cookieReq(short, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("control status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !setsAuth(rec) {
			t.Fatalf("control: non-passive request did not re-mint the auth cookie; Set-Cookie = %v", rec.Header().Values("Set-Cookie"))
		}
		rec = cookieReq(short, map[string]string{"X-Uzi-Passive": "1"})
		if rec.Code != http.StatusOK {
			t.Fatalf("passive status = %d, body = %s", rec.Code, rec.Body.String())
		}
		// No Set-Cookie at all on the passive response. With this fixture (CookieSecure off) the
		// browser-slot hook returns before its passive check, so this gates rollingRefresh's
		// passive skip plus any cookie the route would newly emit, not the browser-slot path.
		if got := rec.Header().Values("Set-Cookie"); len(got) != 0 {
			t.Fatalf("passive request set cookies: %v", got)
		}
	})
}
