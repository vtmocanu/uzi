package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// TestSlackPrefsDifferentialAuthLiveDB drives GET and PUT /api/me/slack/prefs through the real
// router with each credential class (PRD #4849, owner decision O1): the browser session (CSRF
// enforced on the write), a uzc_ user token (reaches both, and the write lands on the token's own
// user only), and a read-only uza_ admin token (reads, but its PUT is refused and writes nothing).
// A FakeClient test bypasses the router and cannot see a mis-mounted route, so this goes through
// h.Routes().
func TestSlackPrefsDifferentialAuthLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	q := store.New(pool)
	ctx := context.Background()

	owner := cliSeedUser(t, pool, false)
	other := cliSeedUser(t, pool, false)
	admin := cliSeedUser(t, pool, true)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM slack_notify_prefs WHERE user_id = ANY($1)`, []uuid.UUID{owner, other, admin})
	})
	uzc := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	uza := cliMintToken(t, pool, admin, clitoken.ScopeAdminRO)
	jwt := cliMintJWT(t, pool, owner)

	stored := func(t *testing.T, id uuid.UUID) (apitypes.SlackNotifyPrefsDTO, bool) {
		t.Helper()
		row, err := q.GetSlackNotifyPrefs(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return apitypes.SlackNotifyPrefsDTO{}, false
		}
		if err != nil {
			t.Fatalf("read prefs: %v", err)
		}
		return slackPrefsDTO(row), true
	}
	body := func(t *testing.T, rec *httptest.ResponseRecorder) apitypes.SlackNotifyPrefsDTO {
		t.Helper()
		var dto apitypes.SlackNotifyPrefsDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return dto
	}
	const path = "/api/me/slack/prefs"

	// Browser session: read, then a write with CSRF persists.
	rec := cookieReq(t, router, http.MethodGet, path, jwt, "")
	if rec.Code != http.StatusOK || body(t, rec) != apitypes.DefaultSlackNotifyPrefs() {
		t.Fatalf("session GET = %d %s, want 200 with the defaults", rec.Code, rec.Body.String())
	}
	rec = cookieReq(t, router, http.MethodPut, path, jwt, `{"progress":"card_only"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("session PUT with CSRF = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	want := apitypes.DefaultSlackNotifyPrefs()
	want.Progress = apitypes.SlackNotifyCardOnly
	if got, ok := stored(t, owner); !ok || got != want {
		t.Fatalf("stored after the session PUT = %+v (row %v), want %+v", got, ok, want)
	}

	// Browser session without the CSRF header: refused, nothing written.
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(`{"automation":"off"}`))
	req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // G124: test-only client cookie on an httptest request; Secure/HttpOnly/SameSite are response-side attributes irrelevant to a cookie a unit test sends.
	req.Header.Set("Content-Type", "application/json")
	noCSRF := httptest.NewRecorder()
	router.ServeHTTP(noCSRF, req)
	if noCSRF.Code != http.StatusForbidden {
		t.Fatalf("session PUT without CSRF = %d, want 403\nbody: %s", noCSRF.Code, noCSRF.Body.String())
	}
	if got, _ := stored(t, owner); got != want {
		t.Fatalf("stored after the CSRF-less PUT = %+v, want unchanged %+v", got, want)
	}

	// uzc_ Bearer: reads and writes the token's own user only.
	rec = bearerReq(router, http.MethodGet, path, uzc)
	if rec.Code != http.StatusOK || body(t, rec) != want {
		t.Fatalf("uzc_ GET = %d %s, want 200 with %+v", rec.Code, rec.Body.String(), want)
	}
	rec = bearerReqBody(router, http.MethodPut, path, uzc, `{"automation":"off"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("uzc_ PUT = %d, want 200\nbody: %s", rec.Code, rec.Body.String())
	}
	want.Automation = apitypes.SlackNotifyOff
	if got, ok := stored(t, owner); !ok || got != want {
		t.Fatalf("stored after the uzc_ PUT = %+v (row %v), want %+v (a partial PUT keeps the other classes)", got, ok, want)
	}
	if _, ok := stored(t, other); ok {
		t.Fatalf("a uzc_ PUT created a row for another user")
	}
	// The body cannot name another user.
	rec = bearerReqBody(router, http.MethodPut, path, uzc, `{"user_id":"`+other.String()+`","health":"card_only"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("uzc_ PUT with a user_id field = %d, want 400", rec.Code)
	}
	if _, ok := stored(t, other); ok {
		t.Fatalf("a body user_id reached another user's prefs")
	}

	// uza_ read-only admin token: may read, may not write.
	rec = bearerReq(router, http.MethodGet, path, uza)
	if rec.Code != http.StatusOK || body(t, rec) != apitypes.DefaultSlackNotifyPrefs() {
		t.Fatalf("uza_ GET = %d %s, want 200 with the defaults", rec.Code, rec.Body.String())
	}
	rec = bearerReqBody(router, http.MethodPut, path, uza, `{"progress":"card_only"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("uza_ PUT = %d, want 403\nbody: %s", rec.Code, rec.Body.String())
	}
	if _, ok := stored(t, admin); ok {
		t.Fatalf("a refused uza_ PUT wrote a row")
	}

	// No credential at all.
	if rec := bearerReq(router, http.MethodGet, path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d, want 401", rec.Code)
	}
}
