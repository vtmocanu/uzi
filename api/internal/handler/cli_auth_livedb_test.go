package handler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/hub"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// M2's CEILING tests (PRD #64), the milestone's real deliverable. They exist as a
// live-DB suite, and against the REAL h.Routes() router, on purpose: the property
// under test is the token's authority CEILING — enforced by the RequireUser masking
// and by which routes carry RequireUser vs RequireAuth — and a fake store cannot
// exhibit cross-user visibility, nor can a hand-rolled middleware chain prove that
// handler.go wired the ACTUAL route the way the security model requires. A suite
// that only checked "uzc_ is 403 by /api/admin/*" would go green with the F1 hole
// wide open, so these test the property, not the route prefix.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres;
// ./e2e/run-store-it.sh provides one and sweeps this package for the LiveDB suffix.

// cliTestSecret is a 32-byte HS256 key. Config validation is not run here (we build
// Config directly), so any non-empty secret works for IssueToken/ParseToken.
var cliTestSecret = []byte("0123456789abcdef0123456789abcdef")

// cliLiveDB builds a live-DB-backed Handler wired with the collaborators the ceiling
// tests actually reach (wsvc for run reads, settings for /auth/me + the admin
// settings read), plus its full Routes() router mounting the real RequireUser /
// RequireAdminRO chain. The vault stays unwired, as most suites expect; the vault
// suite wires one via cliVaultLiveDB. The optional auth limiter lets vault tests
// exercise the real per-user budget; other limiters are generous.
func cliLiveDB(t *testing.T, authLimiters ...*mw.Limiter) (*Handler, http.Handler, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)

	q := store.New(pool)
	box := newHandlerTestBox(t)
	h := &Handler{
		pool:  pool,
		q:     q,
		box:   box,
		vault: vault.NewPostgres(box, pool),
		cfg: config.Config{
			JWTSecret:    cliTestSecret,
			AuthTokenTTL: time.Hour,
		},
		wsvc:     workersvc.New(q, box, workersvc.Params{CustodyHoldLimit: defaultCustodyLimit()}),
		settings: settings.New(&settingsStore{}, time.Minute),
		hub:      hub.New(),
	}
	h.wsvc.SetVault(h.vault)
	lim := mw.NewLimiter(100000, time.Minute, nil)
	authLimiter := lim
	if len(authLimiters) > 0 {
		authLimiter = authLimiters[0]
	}
	router := h.Routes(authLimiter, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
	return h, router, pool
}

func cliMustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// cliSeedUser inserts a fresh user (unique email; the runner shares one DB across
// the LiveDB set) and returns its id.
func cliSeedUser(t *testing.T, pool *pgxpool.Pool, isAdmin bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	cliMustExec(t, pool, `INSERT INTO users (id, email, password_hash, is_admin, vault_mode) VALUES ($1, $2, 'x', $3, 'unprotected')`,
		id, fmt.Sprintf("cli-%s@e2e", id), isAdmin)
	return id
}

// cliInsertToken inserts a cli_tokens row for userID and returns the plaintext token
// plus the row id. expiresAt nil = NULL (never expires); revoked toggles the flag.
// Those two knobs are the fail-closed half of GetCLITokenByHash's NULL trap — a NULL
// expiry is accepted while a past expiry or a revoked row is not.
func cliInsertToken(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, scope string, expiresAt *time.Time, revoked bool) (string, uuid.UUID) {
	t.Helper()
	token, hash, prefix, err := clitoken.Generate(scope)
	if err != nil {
		t.Fatalf("clitoken.Generate: %v", err)
	}
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO cli_tokens (user_id, name, token_hash, token_prefix, scope, expires_at, revoked)
		 VALUES ($1, 'test', $2, $3, $4, $5, $6) RETURNING id`,
		userID, hash, prefix, scope, expiresAt, revoked).Scan(&id); err != nil {
		t.Fatalf("insert cli token: %v", err)
	}
	return token, id
}

// cliMintToken inserts a NULL-expiry, un-revoked cli_tokens row and returns the
// plaintext token — the never-expiring agent/CI token the NULL-trap path serves,
// which is exactly what most of these tests care about; expiry is not what they
// exercise.
func cliMintToken(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, scope string) string {
	t.Helper()
	token, _ := cliInsertToken(t, pool, userID, scope, nil, false)
	return token
}

// cookieReq drives router on the browser (cookie + CSRF) path for userID's session
// JWT, with an optional JSON body. The cli-tokens CRUD routes are cookie-only
// (RequireAuth), so their success/gate paths are reachable only this way.
func cookieReq(t *testing.T, router http.Handler, method, path, jwt, body string) *httptest.ResponseRecorder {
	t.Helper()
	return cookieReqPrepared(t, router, method, path, jwt, body)()
}

// cookieReqPrepared builds the request on the calling (test) goroutine, where a failure may
// t.Fatal, and returns a closure that only serves it and never touches t, so it is safe to
// run on another goroutine.
func cookieReqPrepared(t *testing.T, router http.Handler, method, path, jwt, body string) func() *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set(auth.CSRFHeaderName, cliCSRFHeader(t, jwt))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
}

// cliSeedJudgedRun seeds a forge connection, a repo, a completed run owned by
// ownerID, and a JUDGED review (verdict + one recommendation) on that run. The
// review's presence is load-bearing for the /review trio assertion: an unjudged
// foreign run returns 404 too, but only a judged one proves VERDICT CONTENT never
// crosses to a masked admin token. Returns the target run id.
func cliSeedJudgedRun(t *testing.T, pool *pgxpool.Pool, ownerID uuid.UUID) uuid.UUID {
	t.Helper()
	connID, repoID, runID := uuid.New(), uuid.New(), uuid.New()
	cliMustExec(t, pool,
		`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, ownerID, []byte{0x1})
	cliMustExec(t, pool,
		`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		 VALUES ($1, $2, 1, 'g/r', 'https://forge.e2e/g/r', 'main', true)`, repoID, connID)
	cliMustExec(t, pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind)
		 VALUES ($1, $2, $3, 42, 'Do X', 'desc', 'completed', 'issue')`, runID, ownerID, repoID)
	cliMustExec(t, pool,
		`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, 1, 'text', $2)`,
		runID, []byte(`{"text":"hello"}`))

	var reviewID uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO run_reviews (target_run_id, user_id, verdict, summary_md, status)
		 VALUES ($1, $2, 'issues', 'a summary that must not cross', 'complete') RETURNING id`,
		runID, ownerID).Scan(&reviewID); err != nil {
		t.Fatalf("insert review: %v", err)
	}
	cliMustExec(t, pool,
		`INSERT INTO review_recommendations (review_id, category, target, rationale_md, confidence)
		 VALUES ($1, 'improve_uzi', 'x', 'because', 'high')`, reviewID)
	return runID
}

// bearerReq drives router with an Authorization: Bearer credential and no cookie.
func bearerReq(router http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// bearerReqBody is bearerReq with a JSON body, for the write routes (e.g. task-runs)
// whose handlers 400 on an empty body. token "" sends no Authorization header (the
// no-credential path); body "" sends no body.
func bearerReqBody(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// cliSeedOwnedRepo seeds a forge connection and one enabled repo (default_branch
// 'main') owned by ownerID, and returns the repo id. It mirrors the connection+repo
// half of cliSeedJudgedRun, for tests that only need an owned repo to POST to.
func cliSeedOwnedRepo(t *testing.T, pool *pgxpool.Pool, ownerID uuid.UUID) uuid.UUID {
	t.Helper()
	connID, repoID := uuid.New(), uuid.New()
	cliMustExec(t, pool,
		`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, connID, ownerID, []byte{0x1})
	cliMustExec(t, pool,
		`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		 VALUES ($1, $2, 1, 'g/r', 'https://forge.e2e/g/r', 'main', true)`, repoID, connID)
	return repoID
}

// cliMintJWT issues a valid session JWT cookie value for userID, reading the row's
// live token_version so RequireAuth's revocation check passes (the users default is
// not 0).
func cliMintJWT(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) string {
	t.Helper()
	var tokenVersion int32
	if err := pool.QueryRow(context.Background(), `SELECT token_version FROM users WHERE id = $1`, userID).Scan(&tokenVersion); err != nil {
		t.Fatalf("read token_version: %v", err)
	}
	tok, err := auth.IssueToken(cliTestSecret, userID.String(), tokenVersion, time.Hour)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	return tok
}

// cliCSRFHeader computes the CSRF header value ValidateCSRF expects for a state-
// changing request: hex(nonce).hex(hmac_sha256(key=authCookieValue, nonce)).
func cliCSRFHeader(t *testing.T, jwt string) string {
	t.Helper()
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("rand: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(jwt))
	mac.Write(nonce)
	// Encoding must match production generateCSRFToken (base64url, "." separator);
	// ValidateCSRF base64url-decodes both halves before recomputing the MAC.
	enc := base64.RawURLEncoding
	return enc.EncodeToString(nonce) + "." + enc.EncodeToString(mac.Sum(nil))
}

// TestCLIUsageBearerSelfScopeLiveDB exercises the real router and SQL owner filter.
// Distinct outcomes and metered totals expose cross-user aggregation.
func TestCLIUsageBearerSelfScopeLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	admin := cliSeedUser(t, pool, true)
	other := cliSeedUser(t, pool, false)
	type usageTotals struct {
		InputTokens         int64   `json:"input_tokens"`
		CacheReadTokens     int64   `json:"cache_read_tokens"`
		CacheCreationTokens int64   `json:"cache_creation_tokens"`
		OutputTokens        int64   `json:"output_tokens"`
		CostUSD             float64 `json:"cost_usd"`
	}
	adminUsage := usageTotals{101, 11, 7, 29, 0.0123}
	otherUsage := usageTotals{203, 17, 13, 41, 0.0456}
	for _, fixture := range []struct {
		user   uuid.UUID
		status string
		usage  usageTotals
	}{
		{admin, "completed", adminUsage},
		{other, "failed", otherUsage},
	} {
		repo := cliSeedOwnedRepo(t, pool, fixture.user)
		runID := uuid.New()
		cliMustExec(t, pool,
			`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind)
			 VALUES ($1, $2, $3, 42, 'usage scope', 'fixture', $4, 'issue')`,
			runID, fixture.user, repo, fixture.status)
		cliMustExec(t, pool,
			`INSERT INTO run_usage (run_id, session_id, model, input_tokens, cache_read_tokens,
			                        cache_creation_tokens, output_tokens, cost_usd, harness, cost_status, usage_basis)
			 VALUES ($1, 'usage-scope', 'test-model', $2, $3, $4, $5, $6, 'claude', 'metered', 'per_leg')`,
			runID, fixture.usage.InputTokens, fixture.usage.CacheReadTokens,
			fixture.usage.CacheCreationTokens, fixture.usage.OutputTokens, fixture.usage.CostUSD)
	}
	adminUzc := cliMintToken(t, pool, admin, clitoken.ScopeUser)
	otherUzc := cliMintToken(t, pool, other, clitoken.ScopeUser)
	adminUza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO)
	adminJWT := cliMintJWT(t, pool, admin)

	checkUsage := func(label string, rec *httptest.ResponseRecorder, completed, failed int64, wantUsage usageTotals) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Errorf("%s /api/usage = %d, want 200; body: %s", label, rec.Code, rec.Body.String())
			return
		}
		var body struct {
			Lifetime  usageTotals `json:"lifetime"`
			Last7Days usageTotals `json:"last_7_days"`
			RunCount  int64       `json:"run_count"`
			Outcomes  struct {
				Lifetime struct {
					Finished  int64 `json:"finished"`
					Completed int64 `json:"completed"`
					Failed    int64 `json:"failed"`
				} `json:"lifetime"`
				Last7Days struct {
					Finished  int64 `json:"finished"`
					Completed int64 `json:"completed"`
					Failed    int64 `json:"failed"`
				} `json:"last_7_days"`
			} `json:"outcomes"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("%s decode /api/usage: %v; body: %s", label, err, rec.Body.String())
			return
		}
		for window, got := range map[string]usageTotals{
			"lifetime": body.Lifetime,
			"last7":    body.Last7Days,
		} {
			if got != wantUsage {
				t.Errorf("%s %s usage = %+v, want %+v", label, window, got, wantUsage)
			}
		}
		if body.RunCount != 1 {
			t.Errorf("%s run_count = %d, want 1", label, body.RunCount)
		}
		for window, got := range map[string]struct{ finished, completed, failed int64 }{
			"lifetime": {body.Outcomes.Lifetime.Finished, body.Outcomes.Lifetime.Completed, body.Outcomes.Lifetime.Failed},
			"last7":    {body.Outcomes.Last7Days.Finished, body.Outcomes.Last7Days.Completed, body.Outcomes.Last7Days.Failed},
		} {
			if got.finished != 1 || got.completed != completed || got.failed != failed {
				t.Errorf("%s %s outcomes = %+v, want finished=1 completed=%d failed=%d", label, window, got, completed, failed)
			}
		}
	}
	checkUsage("admin uzc_", bearerReq(router, http.MethodGet, "/api/usage", adminUzc), 1, 0, adminUsage)
	checkUsage("other uzc_", bearerReq(router, http.MethodGet, "/api/usage", otherUzc), 0, 1, otherUsage)
	checkUsage("admin uza_ self scope", bearerReq(router, http.MethodGet, "/api/usage", adminUza), 1, 0, adminUsage)
	checkUsage("admin cookie", cookieReq(t, router, http.MethodGet, "/api/usage", adminJWT, ""), 1, 0, adminUsage)

	if rec := bearerReq(router, http.MethodGet, "/api/usage", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no auth /api/usage = %d, want 401; body: %s", rec.Code, rec.Body.String())
	}
	if rec := bearerReq(router, http.MethodGet, "/api/chats", adminUzc); rec.Code != http.StatusUnauthorized {
		t.Errorf("uzc_ /api/chats = %d, want 401; body: %s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: adminJWT}) //nolint:gosec // G124: test-only client cookie on an httptest request; response-side security attributes are irrelevant here.
	req.Header.Set("Authorization", "Bearer malformed")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("malformed bearer with valid cookie /api/usage = %d, want 401; body: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (a) The load-bearing trio: an admin's uzc_ gets 404 on ANOTHER user's run,
// messages, AND review — the review fixture JUDGED — while the owner's token and
// the admin's uza_ both see it. That triangulation proves the 404 is the F1 masking
// (an admin's default-scope token reduced to owner-only), not a broken fixture.
// -------------------------------------------------------------------------

func TestCLICeilingTrioCrossUser404LiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)

	admin := cliSeedUser(t, pool, true)
	owner := cliSeedUser(t, pool, false)
	runID := cliSeedJudgedRun(t, pool, owner)

	adminUzc := cliMintToken(t, pool, admin, clitoken.ScopeUser)    // masked to IsAdmin=false
	adminUza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO) // keeps IsAdmin
	ownerUzc := cliMintToken(t, pool, owner, clitoken.ScopeUser)

	paths := []string{
		"/api/runs/" + runID.String(),
		"/api/runs/" + runID.String() + "/messages",
		"/api/runs/" + runID.String() + "/review",
		"/api/runs/" + runID.String() + "/lead-config", // PRD #3244 M3
	}
	for _, p := range paths {
		// The ceiling: admin's uzc_ is owner-only ⇒ another user's run is 404.
		if rec := bearerReq(router, http.MethodGet, p, adminUzc); rec.Code != http.StatusNotFound {
			t.Errorf("admin uzc_ GET %s = %d, want 404 (masking makes it owner-only)\nbody: %s", p, rec.Code, rec.Body.String())
		}
		// The owner sees their own run: proves the fixture is genuinely visible, so the
		// 404 above is the masking, not a missing row.
		if rec := bearerReq(router, http.MethodGet, p, ownerUzc); rec.Code != http.StatusOK {
			t.Errorf("owner uzc_ GET %s = %d, want 200 (owner sees own run)\nbody: %s", p, rec.Code, rec.Body.String())
		}
		// The admin's uza_ (unmasked) sees it: proves the account really is admin, so
		// the uzc_ 404 is specifically the scope ceiling, not a non-admin account.
		if rec := bearerReq(router, http.MethodGet, p, adminUza); rec.Code != http.StatusOK {
			t.Errorf("admin uza_ GET %s = %d, want 200 (admin_ro sees any run)\nbody: %s", p, rec.Code, rec.Body.String())
		}
	}

	// The /review body must be a real 404, not a 200 {"review":null}: verdict content
	// (the seeded review + recommendation) must never reach the masked admin token.
	rec := bearerReq(router, http.MethodGet, "/api/runs/"+runID.String()+"/review", adminUzc)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("admin uzc_ /review = %d, want 404 (a null review would leak that the run exists + verdict crossing)\nbody: %s", rec.Code, rec.Body.String())
	}
	// And the owner's /review is genuinely a judged, non-null review — otherwise the
	// judged-fixture requirement is not actually met.
	rec = bearerReq(router, http.MethodGet, "/api/runs/"+runID.String()+"/review", ownerUzc)
	var body struct {
		Review *json.RawMessage `json:"review"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("owner /review decode: %v (body %s)", err, rec.Body.String())
	}
	if body.Review == nil {
		t.Fatalf("owner /review is null; the trio fixture must be JUDGED for the test to prove verdict non-crossing")
	}
}

// -------------------------------------------------------------------------
// (b) Self-report honesty: /auth/me over a uzc_ reports is_admin:false (the masking
// copy is what makes this true), over a uza_ reports is_admin:true.
// -------------------------------------------------------------------------

func TestCLISelfReportHonestyLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	admin := cliSeedUser(t, pool, true)
	uzc := cliMintToken(t, pool, admin, clitoken.ScopeUser)
	uza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO)

	meAdmin := func(token string) bool {
		rec := bearerReq(router, http.MethodGet, "/api/auth/me", token)
		if rec.Code != http.StatusOK {
			t.Fatalf("/auth/me = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			User struct {
				IsAdmin bool `json:"is_admin"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("/auth/me decode: %v (body %s)", err, rec.Body.String())
		}
		return body.User.IsAdmin
	}

	if meAdmin(uzc) {
		t.Errorf("/auth/me over uzc_ reported is_admin:true; the masking must report this credential's authority (false)")
	}
	if !meAdmin(uza) {
		t.Errorf("/auth/me over uza_ reported is_admin:false; an admin_ro token keeps admin")
	}
}

// -------------------------------------------------------------------------
// (c/d) Cross-credential-class + spend containment: a Bearer credential is rejected
// on the cookie-only routes — the D18 POST /api/workers (mint of a plaintext uzw_
// whose claim yields decrypted secrets) and the D21 POST /api/runs/{id}/rejudge
// (one of two cookie-only /runs routes, with wait-on-limit; catches the "wrap the
// whole /runs group" shortcut), plus the other PAT-writing / factory-killing /
// run-minting routes.
// -------------------------------------------------------------------------

func TestCLIRejectsBearerOnCookieOnlyRoutesLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)
	runID := uuid.New()
	tplID := pinsSeedTemplate(t, pool, "builtin", uuid.Nil, nil, nil)

	cases := []struct {
		name, method, path string
	}{
		{"mint worker (D18: strictly worse than PAT-write)", http.MethodPost, "/api/workers"},
		{"rejudge (D21: one of two cookie-only /runs routes, with wait-on-limit)", http.MethodPost, "/api/runs/" + runID.String() + "/rejudge"},
		{"forge connection (writes a bot PAT)", http.MethodPost, "/api/forge/connections"},
		{"delete anthropic token (factory kill)", http.MethodDelete, "/api/me/secrets/anthropic_token"},
		{"create chat (mints a run)", http.MethodPost, "/api/chats"},
		{"logout (must not bump token_version)", http.MethodPost, "/api/auth/logout"},
		{"cli-token CRUD self-mint (Decision 16)", http.MethodPost, "/api/me/cli-tokens"},
		// PRD #111 D23 SPLIT THE GROUP THESE TWO LIVE IN, and this is the half that
		// catches a mistake there. GET /me/rate-limits moved out to RequireUser; these
		// two consent switches stayed cookie-only, and they must NOT have travelled
		// with it. route_limiter_mounts_test pins the LIMITER, not the auth
		// middleware, so an implementation that widened all three passes it.
		{"autopilot opt-in (spends unattended, D23 group split)", http.MethodPut, "/api/me/autopilot"},
		{"judge opt-in (spends unattended, D23 group split)", http.MethodPut, "/api/me/judge"},
		{"plan cross-check opt-in (spends the other credential)", http.MethodPut, "/api/me/cross-check"},
		// PRD #35 Decision 7. Both wait-on-limit routes are cookie-only for the same
		// reason as their neighbours: consent to uzi holding an issue's one-active lock
		// and a worker's disk for up to RUN_LIMIT_MAX_PARK on the caller's behalf. Listed
		// here because route_limiter_mounts_test pins the LIMITER, not the auth
		// middleware, so an implementation that mounted these on RequireUser would pass
		// that test and silently widen a consent switch to a stolen CLI token.
		{"wait-on-limit default (park consent)", http.MethodPut, "/api/me/wait-on-limit"},
		{"wait-on-limit per run (park consent)", http.MethodPut, "/api/runs/" + runID.String() + "/wait-on-limit"},
		// The /me/settings group was split like /me/rate-limits: GET moved to
		// RequireUser so a uzc_ can read it (see TestCLIReachesSettingsOverBearerLiveDB),
		// but the PUT write path stayed cookie-only and must NOT have travelled with it.
		{"settings write (split group, PUT stays cookie-only)", http.MethodPut, "/api/me/settings"},
		// PRD #3264 M3: the pin route under /api/me is Bearer-reachable, but the full template edit
		// (prompt, tools, description, builtin and global rows) stays cookie-only.
		{"template full edit (only the pin route is Bearer-reachable)", http.MethodPut, "/api/agent-templates/" + runID.String()},
		// The template READ routes stay cookie-only too (D5): they return prompt bodies, which an
		// admin_ro token must not be able to read for other users' templates. Only the pin routes
		// under /api/me are Bearer-reachable.
		{"template list (prompt bodies, D5)", http.MethodGet, "/api/agent-templates"},
		{"template get (prompt body, D5)", http.MethodGet, "/api/agent-templates/" + tplID.String()},
		{"template rendered (prompt body, D5)", http.MethodGet, "/api/agent-templates/" + tplID.String() + "/rendered"},
		// PRD #4849: only GET/PUT /api/me/slack/prefs are Bearer-reachable. The four older /me/slack
		// routes (link state, the notify master switch, the member-id override and the test DM) stay
		// cookie-only, so the prefs group's requireUser must not have widened them.
		{"slack link state (only /prefs is Bearer-reachable)", http.MethodGet, "/api/me/slack/"},
		{"slack notify master switch", http.MethodPut, "/api/me/slack/notify"},
		{"slack member-id override", http.MethodPut, "/api/me/slack/override"},
		{"slack test DM", http.MethodPost, "/api/me/slack/test-dm"},
		// Issue #4784: per-user module documents are cookie-only (requireAuth). A uzc_ on
		// requireUser would skip CSRF on the writes.
		{"module user data read", http.MethodGet, "/api/modules/notes/user-data/"},
		{"module user data write", http.MethodPut, "/api/modules/notes/user-data/"},
		{"module user data delete", http.MethodDelete, "/api/modules/notes/user-data/?expected_revision=1"},
	}
	for _, tc := range cases {
		rec := bearerReq(router, tc.method, tc.path, uzc)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %s %s over Bearer = %d, want 401 (cookie-only route rejects the bearer path)\nbody: %s",
				tc.name, tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

// TestCLIReachesRateLimitsOverBearerLiveDB is D23's other half: the GET actually
// MOVED. Asserting only that the two PUTs still 401 would pass on a tree where
// nothing changed at all.
//
// The rationale is non-additivity, not a sensitivity ranking (see handler.go): every
// inference this enables is already available at finer granularity through routes
// already reachable by this same token — GET /api/runs carries a timestamped
// per-run cost series, and POST /repos/{id}/runs lets a stolen uzc_ SPEND the quota
// outright. It is a GET of the caller's own row: no outbound call, no poke, no
// IsAdmin branch.
func TestCLIReachesRateLimitsOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	rec := bearerReq(router, http.MethodGet, "/api/me/rate-limits", uzc)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me/rate-limits over Bearer = %d, want 200 — D23 moved it to "+
			"RequireUser so `uzi token list` can show live eligibility\nbody: %s", rec.Code, rec.Body.String())
	}
	// A token-less user's meters are an empty array, which is the shape the CLI
	// decodes; asserting it here keeps the move from passing on an error envelope
	// that happened to be 200.
	if body := rec.Body.String(); !strings.Contains(body, `"tokens"`) {
		t.Fatalf("response carries no tokens array: %s", body)
	}
	// And an UNAUTHENTICATED request is still refused — the move is cookie→bearer,
	// not authenticated→public.
	if rec := bearerReq(router, http.MethodGet, "/api/me/rate-limits", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/me/rate-limits = %d, want 401", rec.Code)
	}
}

// TestCLIReachesSettingsOverBearerLiveDB mirrors the rate-limits move for
// GET /api/me/settings: the read was split out of the cookie-only /me/settings
// group onto RequireUser so a uzc_ Bearer can decode the caller's own settings
// (including sidebar_token_ids), while the PUT write stays cookie-only (asserted
// in TestCLIRejectsBearerOnCookieOnlyRoutesLiveDB). Asserting only the PUT-401
// half would pass on a tree where the GET never moved, so this pins the GET-200.
func TestCLIReachesSettingsOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	rec := bearerReq(router, http.MethodGet, "/api/me/settings", uzc)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me/settings over Bearer = %d, want 200 — the GET was split to "+
			"RequireUser so the CLI can read the caller's own settings\nbody: %s", rec.Code, rec.Body.String())
	}
	// The caller's own settings ride a {"settings": {...}} envelope, which is the
	// shape the CLI decodes; asserting it keeps the move from passing on an error
	// envelope that happened to be 200.
	if body := rec.Body.String(); !strings.Contains(body, `"settings"`) {
		t.Fatalf("response carries no settings object: %s", body)
	}
	// And an UNAUTHENTICATED request is still refused — the move is cookie→bearer,
	// not authenticated→public.
	if rec := bearerReq(router, http.MethodGet, "/api/me/settings", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/me/settings = %d, want 401", rec.Code)
	}
}

// Models saves the harness and planning fields through the same RequireUser route.
func TestCLIModelSettingsHarnessAndPlanningOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	token := cliMintToken(t, pool, user, clitoken.ScopeUser)
	rec := bearerReqBody(router, http.MethodPut, "/api/me/model-settings", token, `{"default_harness":"codex","planning_codex_effort":"high"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/me/model-settings = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var harness, effort *string
	err := pool.QueryRow(context.Background(), `SELECT default_harness, planning_codex_effort FROM users WHERE id = $1`, user).Scan(&harness, &effort)
	if err != nil || harness == nil || *harness != "codex" || effort == nil || *effort != "high" {
		t.Fatalf("stored harness=%v planning effort=%v, want codex and high (err=%v)", harness, effort, err)
	}
}

// TestCLIReachesModelSettingsOverBearerLiveDB pins the PRD #3264 mount: PUT /api/me/model-settings is
// RequireUser, so a uzc_ Bearer writes the caller's own model defaults (the write is real: the
// stored column changes), a cookie without the CSRF header is refused, and an unauthenticated
// request is 401. The generic PUT /api/me/settings stays cookie-only (see
// TestCLIRejectsBearerOnCookieOnlyRoutesLiveDB), and the consent switches are not reachable
// through this route.
func TestCLIReachesModelSettingsOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	rec := bearerReqBody(router, http.MethodPut, "/api/me/model-settings", uzc, `{"default_effort":"runtime","judge_model":"haiku"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/me/model-settings over Bearer = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"settings"`) {
		t.Fatalf("response carries no settings object: %s", body)
	}
	var effort, judge *string
	if err := pool.QueryRow(context.Background(), `SELECT default_effort, judge_model FROM users WHERE id = $1`, user).Scan(&effort, &judge); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if effort == nil || *effort != "runtime" || judge == nil || *judge != "haiku" {
		t.Fatalf("stored default_effort=%v judge_model=%v, want runtime and haiku", effort, judge)
	}

	// A consent switch is not in the allowlist, even over a valid Bearer.
	rec = bearerReqBody(router, http.MethodPut, "/api/me/model-settings", uzc, `{"judge_enabled":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("judge_enabled over Bearer = %d, want 400\nbody: %s", rec.Code, rec.Body.String())
	}

	// A cookie session without the CSRF header is refused at the CSRF check.
	jwt := cliMintJWT(t, pool, user)
	req := httptest.NewRequest(http.MethodPut, "/api/me/model-settings", strings.NewReader(`{"default_effort":"low"}`))
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set("Content-Type", "application/json")
	noCSRF := httptest.NewRecorder()
	router.ServeHTTP(noCSRF, req)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie PUT without CSRF = %d, want 403\nbody: %s", noCSRF.Code, noCSRF.Body.String())
	}
	if err := pool.QueryRow(context.Background(), `SELECT default_effort FROM users WHERE id = $1`, user).Scan(&effort); err != nil || effort == nil || *effort != "runtime" {
		t.Fatalf("stored default_effort after the CSRF-less cookie PUT = %v (err %v), want runtime unchanged", effort, err)
	}
	// With the CSRF header the cookie path writes.
	if rec := cookieReq(t, router, http.MethodPut, "/api/me/model-settings", jwt, `{"default_effort":"low"}`); rec.Code != http.StatusOK {
		t.Fatalf("cookie PUT with CSRF = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	if err := pool.QueryRow(context.Background(), `SELECT default_effort FROM users WHERE id = $1`, user).Scan(&effort); err != nil || effort == nil || *effort != "low" {
		t.Fatalf("stored default_effort after cookie write = %v (err %v), want low", effort, err)
	}

	if rec := bearerReqBody(router, http.MethodPut, "/api/me/model-settings", "", `{"default_effort":"low"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT /api/me/model-settings = %d, want 401", rec.Code)
	}
}

// TestCLIReachesAgentTemplatePinsOverBearerLiveDB pins the PRD #3264 M3 mounts: GET
// /api/me/agent-templates and PUT /api/me/agent-templates/{id}/model-pins are RequireUser (a uzc_
// Bearer reaches both and the write is real), a cookie session without the CSRF header is refused
// on the PUT, and neither is public.
func TestCLIReachesAgentTemplatePinsOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)
	id := pinsSeedTemplate(t, pool, "user", user, nil, nil)
	path := "/api/me/agent-templates/" + id.String() + "/model-pins"

	rec := bearerReq(router, http.MethodGet, "/api/me/agent-templates", uzc)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), id.String()) {
		t.Fatalf("GET /api/me/agent-templates over Bearer = %d, want 200 listing the own template\nbody: %s", rec.Code, rec.Body.String())
	}
	rec = bearerReqBody(router, http.MethodPut, path, uzc, `{"model":"opus"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT model-pins over Bearer = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	if v := pinStr(pinsReadRow(t, pool, id).model); v != "opus" {
		t.Fatalf("stored model = %q, want opus", v)
	}

	// A cookie session without the CSRF header is refused at the CSRF check and writes nothing.
	jwt := cliMintJWT(t, pool, user)
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"model":"haiku"}`))
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set("Content-Type", "application/json")
	noCSRF := httptest.NewRecorder()
	router.ServeHTTP(noCSRF, req)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("cookie PUT without CSRF = %d, want 403\nbody: %s", noCSRF.Code, noCSRF.Body.String())
	}
	if v := pinStr(pinsReadRow(t, pool, id).model); v != "opus" {
		t.Fatalf("stored model after the CSRF-less PUT = %q, want opus", v)
	}
	if rec := cookieReq(t, router, http.MethodPut, path, jwt, `{"model":"haiku"}`); rec.Code != http.StatusOK {
		t.Fatalf("cookie PUT with CSRF = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}

	if rec := bearerReq(router, http.MethodGet, "/api/me/agent-templates", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/me/agent-templates = %d, want 401", rec.Code)
	}
	if rec := bearerReqBody(router, http.MethodPut, path, "", `{"model":"low"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT model-pins = %d, want 401", rec.Code)
	}
}

// TestCLIReachesEffectiveSettingsOverBearerLiveDB pins the PRD #3254 mounts: the effective-settings
// routes are RequireUser (a uzc_ Bearer reaches them) and none is public (401 without
// credentials). The start-preview and schedule-preview write verbs are reads, so a CLI token may
// call them; a schedule id that is not the caller's is a 404 over Bearer too.
func TestCLIReachesEffectiveSettingsOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	rec := bearerReq(router, http.MethodGet, "/api/me/effective-settings", uzc)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me/effective-settings over Bearer = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"start"`) {
		t.Fatalf("response carries no start choices: %s", body)
	}
	rec = bearerReqBody(router, http.MethodPost, "/api/me/effective-settings/start-preview", uzc, `{"harness":null,"credential_override":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST start-preview over Bearer = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	rec = bearerReqBody(router, http.MethodPost, "/api/me/effective-settings/schedule-preview", uzc, `{"target":"sweep"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"notes"`) {
		t.Fatalf("POST schedule-preview over Bearer = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	rec = bearerReqBody(router, http.MethodPost, "/api/me/effective-settings/schedule-preview", uzc, `{"schedule_id":"`+uuid.NewString()+`"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST schedule-preview for a schedule the caller does not own = %d, want 404\nbody: %s", rec.Code, rec.Body.String())
	}
	if rec := bearerReq(router, http.MethodGet, "/api/me/effective-settings", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/me/effective-settings = %d, want 401", rec.Code)
	}
	if rec := bearerReqBody(router, http.MethodPost, "/api/me/effective-settings/start-preview", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST start-preview = %d, want 401", rec.Code)
	}
	if rec := bearerReqBody(router, http.MethodPost, "/api/me/effective-settings/schedule-preview", "", `{"target":"sweep"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST schedule-preview = %d, want 401", rec.Code)
	}
}

// TestCLIReachesMrReworkOverBearerLiveDB proves the PRD #841 M2 per-run mr-rework route
// is mounted in the RequireUser group (a uzc_ Bearer reaches it, NOT 401) and is
// owner-scoped, diverging deliberately from wait-on-limit's cookie-only mount (D3): this
// is a pure preference toggle with no resource-consent dimension, and the M3 CLI verb
// needs Bearer access. A fake-client unit test bypasses the router and cannot catch a
// cookie-only mis-mount, so this drives the real mounted middleware chain. The route has
// no status guard (D2), so a COMPLETED run is a valid target.
func TestCLIReachesMrReworkOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	other := cliSeedUser(t, pool, false)
	ownerUzc := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	otherUzc := cliMintToken(t, pool, other, clitoken.ScopeUser)

	// A completed issue run owned by `owner` — the mr-rework toggle governs a run whose MR
	// is under review AFTER completion, so a terminal run is exactly the intended target.
	repoID := cliSeedOwnedRepo(t, pool, owner)
	runID := uuid.New()
	cliMustExec(t, pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind)
		 VALUES ($1, $2, $3, 8410, 'rework me', 'desc', 'completed', 'issue')`, runID, owner, repoID)

	path := "/api/runs/" + runID.String() + "/mr-rework"
	const body = `{"enabled":false}`

	// A cross-user uzc_ is owner-scoped out: the write matches 0 rows and the re-read 404s.
	// It must NOT touch the run's override column.
	if rec := bearerReqBody(router, http.MethodPut, path, otherUzc, body); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user uzc_ PUT %s = %d, want 404 (mr-rework is owner-scoped)\nbody: %s", path, rec.Code, rec.Body.String())
	}
	var stillNull bool
	if err := pool.QueryRow(context.Background(), `SELECT mr_rework_enabled IS NULL FROM runs WHERE id = $1`, runID).Scan(&stillNull); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if !stillNull {
		t.Fatalf("a foreign uzc_ changed mr_rework_enabled; it must remain NULL (inherit)")
	}

	// The owner's uzc_ reaches the handler (not 401 — the mount is RequireUser) and sets
	// the explicit false override on the completed run (no status guard, D2).
	rec := bearerReqBody(router, http.MethodPut, path, ownerUzc, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner uzc_ PUT %s = %d, want 200 — RequireUser must let a CLI Bearer reach mr-rework\nbody: %s", path, rec.Code, rec.Body.String())
	}
	var enabled *bool
	if err := pool.QueryRow(context.Background(), `SELECT mr_rework_enabled FROM runs WHERE id = $1`, runID).Scan(&enabled); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if enabled == nil || *enabled {
		t.Fatalf("mr_rework_enabled = %v after PUT enabled:false, want explicit false", enabled)
	}

	// A null/absent "enabled" clears the override back to inherit (D2): the column returns
	// to NULL, proving the tri-state clear path over the Bearer route.
	if rec := bearerReqBody(router, http.MethodPut, path, ownerUzc, `{"enabled":null}`); rec.Code != http.StatusOK {
		t.Fatalf("owner uzc_ PUT %s (null) = %d, want 200\nbody: %s", path, rec.Code, rec.Body.String())
	}
	if err := pool.QueryRow(context.Background(), `SELECT mr_rework_enabled IS NULL FROM runs WHERE id = $1`, runID).Scan(&stillNull); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if !stillNull {
		t.Fatalf("a null enabled must clear mr_rework_enabled back to NULL (inherit)")
	}

	// No credential at all is still refused (401): proves the 200 above is the credential
	// being honoured, not an unauthenticated route.
	if rec := bearerReqBody(router, http.MethodPut, path, "", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-credential PUT %s = %d, want 401 (mr-rework is authenticated)\nbody: %s", path, rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (e) CSRF-bypass shape: a cookie request carrying a bogus Authorization header is
// rejected on the bearer path and NEVER silently falls back to the cookie path;
// and the cookie path still enforces CSRF on writes through RequireUser.
// -------------------------------------------------------------------------

func TestCLICSRFBypassShapeLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, user)

	// Baseline: a valid cookie alone reaches the RequireUser handler (GET, no CSRF).
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid cookie GET /auth/me = %d, want 200 (cookie path must work)\nbody: %s", rec.Code, rec.Body.String())
	}

	// The attack: the SAME valid cookie plus a bogus Authorization header. Presence-
	// dispatch takes the bearer path (bogus token → 401) and must NOT fall back to the
	// cookie path — which would be the CSRF bypass.
	req = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set("Authorization", "Bearer uzc_not-a-real-token")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie + bogus Bearer GET /auth/me = %d, want 401 (must NOT fall back to the cookie path)\nbody: %s", rec.Code, rec.Body.String())
	}

	// The cookie path still enforces CSRF on writes through RequireUser: a valid cookie
	// POST without the CSRF header is 403 (the unchanged RequireAuth pin).
	req = httptest.NewRequest(http.MethodPost, "/api/runs/"+uuid.New().String()+"/inputs", nil)
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cookie POST /runs/{id}/inputs without CSRF = %d, want 403 (cookie path enforces CSRF through RequireUser)\nbody: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (f) Admin surface: a uza_ reads all 9 admin GETs and is rejected by all 4 admin
// writes; a uzc_ is rejected by every admin read; live demotion of the owner
// kills the uza_'s admin reads with no revoke. Vault access has its own suite.
// -------------------------------------------------------------------------

var adminReadPaths = []string{
	"/api/admin/users",
	"/api/admin/settings",
	"/api/admin/vault-migration",
	"/api/admin/slack/status",
	"/api/admin/workers",
	"/api/admin/runs",
	"/api/admin/usage",
	"/api/admin/rate-limits",
	// The standing-credential inventory. It belongs here for a sharper reason than
	// the others: it is the one admin read whose BODY is itself security-relevant, so
	// "a user-scope uzc_ cannot reach it" is the assertion that keeps a token holder
	// from enumerating every credential in the factory.
	"/api/admin/cli-tokens",
	// PRD #1907 M4: the product registry and the product-credential inventory (the
	// /cli-tokens sibling), readable by a uza_ like every admin read.
	"/api/admin/products",
	"/api/admin/product-tokens",
}

func TestCLIAdminSurfaceLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	admin := cliSeedUser(t, pool, true)
	uza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO)
	uzc := cliMintToken(t, pool, admin, clitoken.ScopeUser) // admin owner, but user scope

	// A uza_ reads every admin GET in adminReadPaths; the same admin's uzc_ is
	// rejected by every one (the masking, not the route prefix, is doing the work
	// here). Deliberately not a count — the list grows, and a tally in a comment goes
	// stale exactly like a line number.
	for _, p := range adminReadPaths {
		if rec := bearerReq(router, http.MethodGet, p, uza); rec.Code != http.StatusOK {
			t.Errorf("uza_ GET %s = %d, want 200\nbody: %s", p, rec.Code, rec.Body.String())
		}
		if rec := bearerReq(router, http.MethodGet, p, uzc); rec.Code != http.StatusForbidden {
			t.Errorf("uzc_ GET %s = %d, want 403 (admin's default-scope token is masked to non-admin)\nbody: %s", p, rec.Code, rec.Body.String())
		}
	}

	// These admin WRITES are cookie-only: even a uza_ Bearer is rejected at the
	// middleware (RequireAuth), so a read-only token reaching a write handler is
	// structurally impossible.
	writes := []struct{ method, path string }{
		{http.MethodPatch, "/api/admin/users/" + uuid.New().String()},
		{http.MethodPut, "/api/admin/users/" + uuid.New().String() + "/judge"},
		{http.MethodPut, "/api/admin/settings"},
	}
	for _, wr := range writes {
		if rec := bearerReq(router, wr.method, wr.path, uza); rec.Code != http.StatusUnauthorized {
			t.Errorf("uza_ %s %s = %d, want 401 (admin writes are cookie-only)\nbody: %s", wr.method, wr.path, rec.Code, rec.Body.String())
		}
	}

	// Live demotion: clearing the owner's is_admin makes the uza_'s admin reads fail
	// on the very next request — no revocation step, because admin-ness is read live
	// from the row (never cached in the credential).
	cliMustExec(t, pool, `UPDATE users SET is_admin = false WHERE id = $1`, admin)
	if rec := bearerReq(router, http.MethodGet, "/api/admin/users", uza); rec.Code != http.StatusForbidden {
		t.Errorf("after demotion, uza_ GET /api/admin/users = %d, want 403 (live demotion, no revoke)\nbody: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (f2) PRD #602 M4 differential-auth for the agent-source mount, through the REAL
// router + middleware stack. The two writes (POST sync, POST apply) are the primary
// supply-chain surface, so this pins that they sit under the cookie-only admin WRITE
// group (RequireAuth + RequireAdmin), not the read group:
//
//   - GET /admin/agent-source is reachable by a read-only admin uza_ Bearer (200),
//     while a masked-to-non-admin uzc_ is 403 — same read-group property as the other
//     admin reads.
//   - POST sync/apply reject a read-only admin uza_ Bearer with 401 (cookie-only: the
//     write group's RequireAuth rejects the Bearer path before any handler runs) AND a
//     non-admin SESSION with 403 (RequireAdmin), while an admin session passes auth
//     (not 401/403) — proving the routes are genuinely mounted behind the write gate,
//     not merely absent (an absent route would 404, failing the reject assertions).
//
// A direct handler call cannot prove any of this: only the mounted router runs the
// middleware chain that IS the control.
func TestCLIAgentSourceAuthMountLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	admin := cliSeedUser(t, pool, true)
	nonAdmin := cliSeedUser(t, pool, false)
	uza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO) // read-only admin
	uzc := cliMintToken(t, pool, admin, clitoken.ScopeUser)    // admin owner, masked to non-admin

	const readPath = "/api/admin/agent-source"

	// Read: uza_ reaches it (200), uzc_ is masked out (403).
	if rec := bearerReq(router, http.MethodGet, readPath, uza); rec.Code != http.StatusOK {
		t.Errorf("uza_ GET %s = %d, want 200 (read-only admin reads agent-source)\nbody: %s", readPath, rec.Code, rec.Body.String())
	}
	if rec := bearerReq(router, http.MethodGet, readPath, uzc); rec.Code != http.StatusForbidden {
		t.Errorf("uzc_ GET %s = %d, want 403 (masked non-admin)\nbody: %s", readPath, rec.Code, rec.Body.String())
	}

	// Writes: both POSTs reject the read-only admin Bearer (401) and a non-admin
	// session (403), while an admin session passes the auth gate (not 401/403).
	writePaths := []string{"/api/admin/agent-source/sync", "/api/admin/agent-source/apply", "/api/admin/agent-source/resolve-latest"}
	for _, p := range writePaths {
		// Read-only admin uza_ Bearer: cookie-only write group rejects the Bearer path.
		if rec := bearerReqBody(router, http.MethodPost, p, uza, `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("uza_ POST %s = %d, want 401 (agent-source writes are cookie-only)\nbody: %s", p, rec.Code, rec.Body.String())
		}
		// Non-admin session (valid cookie + CSRF): passes RequireAuth, rejected by RequireAdmin.
		if rec := cookieReq(t, router, http.MethodPost, p, cliMintJWT(t, pool, nonAdmin), `{}`); rec.Code != http.StatusForbidden {
			t.Errorf("non-admin session POST %s = %d, want 403 (RequireAdmin)\nbody: %s", p, rec.Code, rec.Body.String())
		}
		// Admin session: passes the whole auth gate — the route IS mounted behind the
		// write group (not absent). The handler then runs (500 here: cliLiveDB wires no
		// reconciler), so assert only that auth did NOT reject it.
		if rec := cookieReq(t, router, http.MethodPost, p, cliMintJWT(t, pool, admin), `{}`); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("admin session POST %s = %d, want the auth gate to PASS (not 401/403); the route must be mounted behind the write group\nbody: %s", p, rec.Code, rec.Body.String())
		}
	}
}

// -------------------------------------------------------------------------
// (g) revoke-all revokes every un-revoked token of the CALLER and nobody else's,
// and is idempotent. Cookie-only, so it exercises the real RequireAuth+CSRF path.
// -------------------------------------------------------------------------

func TestCLIRevokeAllLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	caller := cliSeedUser(t, pool, false)
	other := cliSeedUser(t, pool, false)
	cliMintToken(t, pool, caller, clitoken.ScopeUser)
	cliMintToken(t, pool, caller, clitoken.ScopeUser)
	cliMintToken(t, pool, other, clitoken.ScopeUser)

	countRevoked := func(userID uuid.UUID) (revoked, total int) {
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FILTER (WHERE revoked), count(*) FROM cli_tokens WHERE user_id = $1`, userID).
			Scan(&revoked, &total); err != nil {
			t.Fatalf("count: %v", err)
		}
		return
	}

	jwt := cliMintJWT(t, pool, caller)
	revokeAll := func() int {
		req := httptest.NewRequest(http.MethodPost, "/api/me/cli-tokens/revoke-all", nil)
		req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
		req.Header.Set(auth.CSRFHeaderName, cliCSRFHeader(t, jwt))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := revokeAll(); code != http.StatusNoContent {
		t.Fatalf("revoke-all = %d, want 204", code)
	}
	if rev, total := countRevoked(caller); rev != total || total != 2 {
		t.Errorf("caller: %d/%d revoked, want 2/2", rev, total)
	}
	if rev, _ := countRevoked(other); rev != 0 {
		t.Errorf("other user's token was revoked (%d); revoke-all must be caller-scoped", rev)
	}

	// Idempotent: a second call is a no-op that still returns 204 and touches nothing.
	if code := revokeAll(); code != http.StatusNoContent {
		t.Fatalf("second revoke-all = %d, want 204 (idempotent)", code)
	}
	if rev, _ := countRevoked(other); rev != 0 {
		t.Errorf("other user's token revoked after idempotent second call (%d)", rev)
	}
}

// -------------------------------------------------------------------------
// (h) admin_ro mint gate (privilege-escalation guard, cli_tokens.go:123). A NON-admin
// minting scope=admin_ro is 403; an ADMIN minting admin_ro succeeds — so the gate is
// proven to gate on admin-ness, not to always-fail. Cookie-only path (RequireAuth):
// this route is DELIBERATELY not Bearer-reachable, so a stolen uzc_ can never mint a
// uza_ (Decision 16). is_admin is read live from the row, never from the credential.
// -------------------------------------------------------------------------

func TestCLIAdminROMintGateLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	admin := cliSeedUser(t, pool, true)
	nonAdmin := cliSeedUser(t, pool, false)

	// A non-admin minting admin_ro is forbidden — the guard, not a masking artifact
	// (this is the cookie path, where no masking runs).
	rec := cookieReq(t, router, http.MethodPost, "/api/me/cli-tokens",
		cliMintJWT(t, pool, nonAdmin), `{"name":"esc","scope":"admin_ro"}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-admin mint admin_ro = %d, want 403 (privilege-escalation guard)\nbody: %s", rec.Code, rec.Body.String())
	}

	// An admin minting admin_ro succeeds (201 Created): proves the gate keys off
	// admin-ness, not that admin_ro always fails.
	rec = cookieReq(t, router, http.MethodPost, "/api/me/cli-tokens",
		cliMintJWT(t, pool, admin), `{"name":"ok","scope":"admin_ro"}`)
	if rec.Code != http.StatusCreated {
		t.Errorf("admin mint admin_ro = %d, want 201 (gate passes for an admin)\nbody: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (i) The fail-closed half of GetCLITokenByHash's NULL trap: a past-expiry token and a
// revoked token are both rejected at the RequireUser bearer path (401). Every other
// LiveDB token is NULL-expiry + un-revoked, so this is the only place the closed half
// is exercised (elsewhere it is only mutation-proven).
// -------------------------------------------------------------------------

func TestCLIExpiredRevokedReject401LiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)

	past := time.Now().Add(-time.Hour)
	expired, _ := cliInsertToken(t, pool, user, clitoken.ScopeUser, &past, false)
	revoked, _ := cliInsertToken(t, pool, user, clitoken.ScopeUser, nil, true)

	// Sanity: a NULL-expiry, un-revoked token of the SAME user IS accepted, so a 401
	// below is the expiry/revocation and not a broken fixture or a wrong route.
	valid := cliMintToken(t, pool, user, clitoken.ScopeUser)
	if rec := bearerReq(router, http.MethodGet, "/api/auth/me", valid); rec.Code != http.StatusOK {
		t.Fatalf("valid uzc_ GET /auth/me = %d, want 200 (fixture sanity)\nbody: %s", rec.Code, rec.Body.String())
	}

	if rec := bearerReq(router, http.MethodGet, "/api/auth/me", expired); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired token GET /auth/me = %d, want 401 (fail closed on a past expires_at)\nbody: %s", rec.Code, rec.Body.String())
	}
	if rec := bearerReq(router, http.MethodGet, "/api/auth/me", revoked); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked token GET /auth/me = %d, want 401 (fail closed on revoked)\nbody: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (j) cli-tokens CRUD Bearer-reject completeness + single-delete owner-scoping. The
// POST is already pinned in the shared cookie-only group (c/d); GET, DELETE /{id}, and
// revoke-all share that group but are pinned here explicitly. And a single-delete of
// ANOTHER user's token id is a 404, never a cross-user revoke — mirroring the
// revoke-all cross-user test (g).
// -------------------------------------------------------------------------

func TestCLICRUDBearerRejectAndOwnerScopeLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	// Every cli-tokens CRUD verb is cookie-only: a Bearer credential is rejected (401).
	bearerReject := []struct{ name, method, path string }{
		{"list", http.MethodGet, "/api/me/cli-tokens"},
		{"revoke one", http.MethodDelete, "/api/me/cli-tokens/" + uuid.New().String()},
		{"revoke all", http.MethodPost, "/api/me/cli-tokens/revoke-all"},
	}
	for _, tc := range bearerReject {
		if rec := bearerReq(router, tc.method, tc.path, uzc); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s over Bearer = %d, want 401 (cli-tokens CRUD is cookie-only)\nbody: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Single-delete owner-scoping: an attacker with a valid session deleting the
	// victim's token id touches zero rows ⇒ 404, never a cross-user revoke.
	owner := cliSeedUser(t, pool, false)
	attacker := cliSeedUser(t, pool, false)
	_, victimID := cliInsertToken(t, pool, owner, clitoken.ScopeUser, nil, false)

	if rec := cookieReq(t, router, http.MethodDelete, "/api/me/cli-tokens/"+victimID.String(),
		cliMintJWT(t, pool, attacker), ""); rec.Code != http.StatusNotFound {
		t.Errorf("attacker DELETE owner's token = %d, want 404 (never cross-user revoke)\nbody: %s", rec.Code, rec.Body.String())
	}
	// The victim's own DELETE succeeds (204): proves the 404 was the scoping, not a
	// missing/already-revoked row.
	if rec := cookieReq(t, router, http.MethodDelete, "/api/me/cli-tokens/"+victimID.String(),
		cliMintJWT(t, pool, owner), ""); rec.Code != http.StatusNoContent {
		t.Errorf("owner DELETE own token = %d, want 204 (proves the 404 was scoping, not a missing row)\nbody: %s", rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (k) POST /repos/{id}/task-runs (uzi handoff, PRD #400) is RequireUser, not the
// cookie-only RequireAuth: a CLI Bearer token must reach it exactly like POST
// /repos/{id}/runs. This is the issue #428 regression — the route was mounted in the
// cookie-only group, so every CLI Bearer 401'd (uzi handoff exited 3). Driven through
// the real mounted router so the middleware chain (RequireUser's presence-dispatch)
// is what decides, not a direct handler call.
// -------------------------------------------------------------------------

func TestCLITaskRunsBearerReachableLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	// PRD #1429 M2: CreateTaskRun now resolves a real D11 harness at create time; give the
	// user a usable Anthropic token (Claude, byte-identical) — orthogonal to the Bearer/cookie
	// reachability under test.
	cliMustExec(t, pool, `INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with)
	          VALUES ($1, $2, 'anthropic_token', 'anthropic-default', true, $3, 'master')`,
		uuid.New(), user, []byte("ct"))
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)
	repoID := cliSeedOwnedRepo(t, pool, user)

	path := "/api/repos/" + repoID.String() + "/task-runs"
	const body = `{"context":"do the thing"}`

	// 1. A valid uzc_ Bearer, no cookie, reaches the owner-scoped handler ⇒ 201. The
	// regression made this 401 (route was cookie-only), which is what broke uzi handoff.
	if rec := bearerReqBody(router, http.MethodPost, path, uzc, body); rec.Code != http.StatusCreated {
		t.Errorf("valid uzc_ POST %s = %d, want 201 (RequireUser must accept the CLI Bearer path)\nbody: %s", path, rec.Code, rec.Body.String())
	}

	// 2. No credential at all is still refused ⇒ 401. Proves the 201 above is the
	// credential being honoured, not an unauthenticated route.
	if rec := bearerReqBody(router, http.MethodPost, path, "", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("no-credential POST %s = %d, want 401 (task-runs is authenticated)\nbody: %s", path, rec.Code, rec.Body.String())
	}

	// 3. The browser path is unchanged: a valid session cookie + a valid CSRF header
	// reaches the same handler ⇒ 201.
	if rec := cookieReq(t, router, http.MethodPost, path, cliMintJWT(t, pool, user), body); rec.Code != http.StatusCreated {
		t.Errorf("valid cookie+CSRF POST %s = %d, want 201 (browser path unchanged)\nbody: %s", path, rec.Code, rec.Body.String())
	}

	// 4. Presence-dispatch is preserved: a valid session cookie plus a BOGUS
	// Authorization header takes the bearer path (bad token → 401) and must NOT fall
	// back to the cookie path — mirrors TestCLICSRFBypassShapeLiveDB's bogus-Bearer
	// assertion, now for a write route.
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: cliMintJWT(t, pool, user)}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set("Authorization", "Bearer uzc_not-a-real-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("cookie + bogus Bearer POST %s = %d, want 401 (presence-dispatch must not fall back to cookie)\nbody: %s", path, rec.Code, rec.Body.String())
	}
}

// -------------------------------------------------------------------------
// (l) PRD #365 M1 moved THREE filing WRITES from the cookie-only RequireAuth path
// to RequireUser, so `uzi review file` / `uzi findings file` / `uzi findings dismiss`
// work from a uzc_ Bearer token:
//
//	POST /api/findings/{id}/dismiss
//	POST /api/findings/{id}/issue
//	POST /api/runs/{id}/review/recommendations/{recID}/issue
//
// This is the positive counterpart to TestCLIRejectsBearerOnCookieOnlyRoutesLiveDB
// (which must still pass — these three routes are deliberately NOT in its list). The
// crux is NOT 401: pre-M1 the cookie-only mount rejected the Bearer credential at the
// middleware before any handler ran, so a uzc_ POST returned 401. After M1 the
// credential is honoured and the handler runs. Driven through the real mounted
// router so RequireUser's presence-dispatch is what decides, not a direct handler call.
//
// For a random (nonexistent) coordinate every one of the three returns a CLEAN 404 at
// its owner-scoped lookup, WITHOUT ever calling the forge — so no fake forge is needed,
// and the 404 doubles as the owner-scoping assertion over the Bearer path (no leak).
// The exact ordering that makes each a 404 (and not a 400) was confirmed by reading the
// handlers: FileIssue parses run/rec/body/repo then 404s at GetReviewForTarget;
// FileFinding accepts an empty {} body then 404s at GetIncidentalFinding; DismissFinding
// decodes+validates the reason (so a VALID {"reason":"wont_do"} is required to reach the
// clean 404) then 404s at GetIncidentalFinding.
//
// Issue #1723 adds the three human-Done routes to the same RequireUser mount, so they are
// pinned here too: POST /api/findings/{id}/done 404s at the owner-scoped GetIncidentalFinding
// (before any disposition write); DELETE /api/findings/{id}/disposition 404s because the
// owner-scoped UndoFindingDisposition matches no row; POST /api/findings/done is a 200 with
// updated 0, since the bulk query is owner-scoped and skips an unknown id silently.
func TestCLIReachesFilingRoutesOverBearerLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	uzc := cliMintToken(t, pool, user, clitoken.ScopeUser)

	runID := uuid.New()
	recID := uuid.New()
	findingID := uuid.New()
	repoID := uuid.New()

	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{
			// A valid reason is mandatory to reach the owner lookup: an empty/invalid body
			// is a 400 (still not 401), but a valid one gives the cleaner owner-scoped 404.
			name:   "findings dismiss",
			method: http.MethodPost,
			path:   "/api/findings/" + findingID.String() + "/dismiss",
			body:   `{"reason":"wont_do"}`,
			want:   http.StatusNotFound,
		},
		{
			name:   "findings file",
			method: http.MethodPost,
			path:   "/api/findings/" + findingID.String() + "/issue",
			body:   `{}`,
			want:   http.StatusNotFound,
		},
		{
			name:   "review file",
			method: http.MethodPost,
			path:   "/api/runs/" + runID.String() + "/review/recommendations/" + recID.String() + "/issue",
			body:   `{"repo_id":"` + repoID.String() + `","title":"t","description":"d"}`,
			want:   http.StatusNotFound,
		},
		{
			// Issue #1723: keyed on the evidence id, 404 at the owner-scoped lookup.
			name:   "findings done",
			method: http.MethodPost,
			path:   "/api/findings/" + findingID.String() + "/done",
			want:   http.StatusNotFound,
		},
		{
			// Issue #1723: bulk, owner-scoped; an unknown disposition id is skipped, so 200
			// with updated 0 (the reachability proof is "not 401").
			name:   "findings bulk done",
			method: http.MethodPost,
			path:   "/api/findings/done",
			body:   `{"ids":["` + findingID.String() + `"]}`,
			want:   http.StatusOK,
		},
		{
			// Issue #1723: undo keyed on the disposition id; nothing owned to undo, so 404.
			name:   "findings undo disposition",
			method: http.MethodDelete,
			path:   "/api/findings/" + findingID.String() + "/disposition",
			want:   http.StatusNotFound,
		},
	}
	for _, tc := range cases {
		rec := bearerReqBody(router, tc.method, tc.path, uzc, tc.body)
		// The crux: RequireUser accepted the Bearer token. The pre-M1 cookie-only mount
		// would have returned 401 here.
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("PRD #365 M1: %s %s %s over Bearer = 401 — the route is still cookie-only; M1 must move it to RequireUser\nbody: %s",
				tc.name, tc.method, tc.path, rec.Body.String())
			continue
		}
		// And the exact deterministic code for a foreign/nonexistent coordinate: an
		// owner-scoped clean 404, no existence oracle, proving owner-scoping over Bearer.
		if rec.Code != tc.want {
			t.Errorf("PRD #365 M1: %s %s %s over Bearer = %d, want %d (owner-scoped: clean not-found, or an empty bulk result; no forge call)\nbody: %s",
				tc.name, tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// TestCLIFilingRoutesStillEnforceCSRFLiveDB is the browser-path counterpart: the mount
// move (cookie-only RequireAuth → RequireUser) must NOT open a CSRF hole. RequireUser's
// presence-dispatch takes the cookie path when no Authorization header is present, and
// that path still enforces CSRF on writes — so a valid session cookie POST WITHOUT the
// CSRF header is 403 for all three moved routes. The 403 fires at the CSRF check before
// the handler, so random UUIDs suffice and no seeding is needed. Mirrors the CSRF-write
// assertion at the tail of TestCLICSRFBypassShapeLiveDB.
func TestCLIFilingRoutesStillEnforceCSRFLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	user := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, user)

	runID := uuid.New()
	recID := uuid.New()
	findingID := uuid.New()

	paths := []struct{ name, path string }{
		{"findings dismiss", "/api/findings/" + findingID.String() + "/dismiss"},
		{"findings file", "/api/findings/" + findingID.String() + "/issue"},
		{"review file", "/api/runs/" + runID.String() + "/review/recommendations/" + recID.String() + "/issue"},
	}
	for _, tc := range paths {
		// A valid auth cookie, NO CSRF header: the cookie path must reject the write at
		// the CSRF check (403), proving RequireUser preserves CSRF for the moved routes.
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("PRD #365 M1: %s cookie POST %s without CSRF = %d, want 403 (RequireUser must preserve CSRF on the browser path; the mount move must not open a CSRF hole)\nbody: %s",
				tc.name, tc.path, rec.Code, rec.Body.String())
		}
	}
}

// TestCLIResumeNowAuthMountLiveDB proves the PRD #754 M5 resume-now route is mounted in
// the RequireUser group (a uzc_ Bearer reaches it, not 401) and is owner-scoped: the
// owner's uzc_ promotes their held run (200 → queued), while a DIFFERENT user's uzc_ gets
// a 404 on the same run (the owner-scoped PromotePoolWaitRun yields 0 rows, then the
// owner-scoped re-read 404s — never a 403 that would leak the run's existence).
func TestCLIResumeNowAuthMountLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	other := cliSeedUser(t, pool, false)
	ownerUzc := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	otherUzc := cliMintToken(t, pool, other, clitoken.ScopeUser)

	// A run held in pool_wait, owned by `owner`.
	repoID := cliSeedOwnedRepo(t, pool, owner)
	runID := uuid.New()
	cliMustExec(t, pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind)
		 VALUES ($1, $2, $3, 7541, 'held', 'desc', 'pool_wait', 'issue')`, runID, owner, repoID)

	path := "/api/runs/" + runID.String() + "/resume-now"

	// A cross-user uzc_ is owner-scoped out: the promote matches 0 rows and the re-read
	// 404s. It must NOT resume the run.
	if rec := bearerReq(router, http.MethodPost, path, otherUzc); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user uzc_ POST %s = %d, want 404 (resume-now is owner-scoped)\nbody: %s", path, rec.Code, rec.Body.String())
	}
	var stillHeld string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&stillHeld); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if stillHeld != "pool_wait" {
		t.Fatalf("a foreign uzc_ changed the run status to %q; it must remain held", stillHeld)
	}

	// The owner's uzc_ reaches the handler (not 401) and promotes the held run to queued.
	rec := bearerReq(router, http.MethodPost, path, ownerUzc)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner uzc_ POST %s = %d, want 200 — RequireUser must let a CLI Bearer reach resume-now, and the held run must promote\nbody: %s", path, rec.Code, rec.Body.String())
	}
	var resumed string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&resumed); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if resumed != "queued" {
		t.Fatalf("status = %q after resume-now, want queued", resumed)
	}

	// A second resume of the now-queued (non-held) run is a 409, not a 404: the run is
	// the owner's and exists, it is simply no longer waiting for a pooled token.
	if rec := bearerReq(router, http.MethodPost, path, ownerUzc); rec.Code != http.StatusConflict {
		t.Fatalf("owner uzc_ POST %s on a non-held run = %d, want 409 (not waiting for a pooled token)\nbody: %s", path, rec.Code, rec.Body.String())
	}
}
