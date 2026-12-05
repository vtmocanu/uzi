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
	"github.com/jackc/pgx/v5/pgtype"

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

// TestSlackPrefsQuietHoursRoundTripLiveDB drives the quiet-hours fields of GET and PUT
// /api/me/slack/prefs through the real router and the real statements (PRD #4850): a set, a partial
// save that keeps the window, a clear that writes NULLs, the refused inputs that write nothing, and
// the zone echo with its fence (a zone fetched for another Slack id, an unconfirmed link and an
// unloadable name all read as UTC).
func TestSlackPrefsQuietHoursRoundTripLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	q := store.New(pool)
	ctx := context.Background()

	owner := cliSeedUser(t, pool, false)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM slack_notify_prefs WHERE user_id = $1`, owner) })
	token := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	const path = "/api/me/slack/prefs"
	slackID := "U" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", ""))[:10]

	get := func(t *testing.T) apitypes.SlackNotifyPrefsDTO {
		t.Helper()
		rec := bearerReq(router, http.MethodGet, path, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var dto apitypes.SlackNotifyPrefsDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return dto
	}
	put := func(t *testing.T, body string) (apitypes.SlackNotifyPrefsDTO, int) {
		t.Helper()
		rec := bearerReqBody(router, http.MethodPut, path, token, body)
		var dto apitypes.SlackNotifyPrefsDTO
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
		}
		return dto, rec.Code
	}
	storedQuiet := func(t *testing.T) (start, end pgtype.Time, decisions bool) {
		t.Helper()
		row, err := q.GetSlackNotifyPrefs(ctx, owner)
		if err != nil {
			t.Fatalf("read prefs: %v", err)
		}
		return row.QuietStart, row.QuietEnd, row.DecisionsRespectQuiet
	}

	// No saved row: no quiet hours, the UTC fallback.
	if got := get(t); got != apitypes.DefaultSlackNotifyPrefs() {
		t.Fatalf("GET before any save = %+v, want the defaults", got)
	}

	// Set a window that crosses midnight, with the decisions opt-in.
	got, code := put(t, `{"quiet_start":"22:00","quiet_end":"08:00","decisions_respect_quiet":true}`)
	if code != http.StatusOK || got.QuietStart != "22:00" || got.QuietEnd != "08:00" || !got.DecisionsRespectQuiet {
		t.Fatalf("PUT window = %d %+v, want 200 with 22:00-08:00 and the opt-in", code, got)
	}
	start, end, dec := storedQuiet(t)
	if start != (pgtype.Time{Microseconds: 22 * 3600 * 1_000_000, Valid: true}) ||
		end != (pgtype.Time{Microseconds: 8 * 3600 * 1_000_000, Valid: true}) || !dec {
		t.Fatalf("stored window = %+v %+v decisions %v, want 22:00 08:00 true", start, end, dec)
	}
	if got := get(t); got.QuietStart != "22:00" || got.QuietEnd != "08:00" || !got.DecisionsRespectQuiet {
		t.Fatalf("GET after the set = %+v, want the saved window", got)
	}

	// A save that names none of the quiet fields keeps them.
	if got, code := put(t, `{"progress":"card_only"}`); code != http.StatusOK || got.QuietStart != "22:00" || got.Progress != apitypes.SlackNotifyCardOnly {
		t.Fatalf("PUT progress only = %d %+v, want 200 keeping the window", code, got)
	}

	// Refused inputs write nothing: the window and the opt-in stay as saved.
	for _, body := range []string{
		`{"quiet_start":"24:00","quiet_end":"08:00"}`,
		`{"quiet_start":"22:00"}`,
		`{"quiet_start":"07:00","quiet_end":"07:00"}`,
		`{"quiet_start":"7:00","quiet_end":"08:00"}`,
		`{"quiet_start":"22:00:00","quiet_end":"08:00"}`,
	} {
		if _, code := put(t, body); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", body, code)
		}
	}
	if start, end, dec := storedQuiet(t); start.Microseconds != 22*3600*1_000_000 || end.Microseconds != 8*3600*1_000_000 || !dec {
		t.Fatalf("a refused PUT changed the stored window: %+v %+v %v", start, end, dec)
	}

	// Clearing writes NULLs and leaves the opt-in alone.
	if got, code := put(t, `{"quiet_start":"","quiet_end":""}`); code != http.StatusOK || got.QuietStart != "" || got.QuietEnd != "" || !got.DecisionsRespectQuiet {
		t.Fatalf("PUT clear = %d %+v, want 200 with no window and the opt-in kept", code, got)
	}
	if start, end, dec := storedQuiet(t); start.Valid || end.Valid || !dec {
		t.Fatalf("stored after the clear = %+v %+v %v, want NULL NULL true", start, end, dec)
	}
	// The opt-in turns off with an explicit false.
	if got, code := put(t, `{"decisions_respect_quiet":false}`); code != http.StatusOK || got.DecisionsRespectQuiet {
		t.Fatalf("PUT opt-in false = %d %+v, want 200 with the opt-in off", code, got)
	}

	// Zone echo and its fence. Unlinked: UTC fallback.
	if got := get(t); got.TZ != "UTC" || got.TZSource != apitypes.SlackTZSourceUTCFallback {
		t.Fatalf("GET unlinked = %q (%s), want UTC fallback", got.TZ, got.TZSource)
	}
	setZone := func(tz, forID string, confirmed bool) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE users SET slack_resolved_id = $2, slack_tz = $3, slack_tz_for_id = $4,
			slack_tz_fetched_at = now(), slack_link_confirmed_at = CASE WHEN $5 THEN now() END WHERE id = $1`,
			owner, slackID, tz, forID, confirmed); err != nil {
			t.Fatalf("set zone: %v", err)
		}
	}
	for _, tc := range []struct {
		name, tz, forID string
		confirmed       bool
		wantTZ, wantSrc string
	}{
		{"a zone fetched for the current id", "Europe/Bucharest", slackID, true, "Europe/Bucharest", apitypes.SlackTZSourceSlack},
		{"a zone fetched for a previous member", "Asia/Tokyo", "U-previous", true, "UTC", apitypes.SlackTZSourceUTCFallback},
		{"an unconfirmed link", "Europe/Bucharest", slackID, false, "UTC", apitypes.SlackTZSourceUTCFallback},
		{"Slack reported nothing", "", slackID, true, "UTC", apitypes.SlackTZSourceUTCFallback},
		{"Slack reported an unusable name", "Not/AZone", slackID, true, "UTC", apitypes.SlackTZSourceUTCFallback},
		{"Local is never used", "Local", slackID, true, "UTC", apitypes.SlackTZSourceUTCFallback},
	} {
		setZone(tc.tz, tc.forID, tc.confirmed)
		if got := get(t); got.TZ != tc.wantTZ || got.TZSource != tc.wantSrc {
			t.Errorf("%s: GET zone = %q (%s), want %q (%s)", tc.name, got.TZ, got.TZSource, tc.wantTZ, tc.wantSrc)
		}
	}

	// The refresher hook through the real zone writer: the first save that sets quiet hours for a
	// linked member with no attempt fetches once and the response carries the zone; later saves
	// find the attempt and fetch nothing.
	if _, err := pool.Exec(ctx, `UPDATE users SET slack_tz = NULL, slack_tz_for_id = NULL, slack_tz_fetched_at = NULL,
		slack_link_confirmed_at = now() WHERE id = $1`, owner); err != nil {
		t.Fatalf("reset zone: %v", err)
	}
	calls := 0
	h.SetSlackTZRefresher(func(ctx context.Context, userID uuid.UUID) error {
		calls++
		row, err := q.GetSlackNotifyContext(ctx, userID)
		if err != nil {
			return err
		}
		n, err := q.SetUserSlackTZ(ctx, store.SetUserSlackTZParams{
			SlackTz: pgtype.Text{String: "Europe/Bucharest", Valid: true},
			ForID:   row.SlackResolvedID.String, ID: userID, ConfirmedAt: row.SlackLinkConfirmedAt,
		})
		if err != nil || n != 1 {
			t.Errorf("SetUserSlackTZ = %d, %v, want one row written", n, err)
		}
		return err
	})
	t.Cleanup(func() { h.SetSlackTZRefresher(nil) })
	got, code = put(t, `{"quiet_start":"22:00","quiet_end":"08:00"}`)
	if code != http.StatusOK || calls != 1 || got.TZ != "Europe/Bucharest" || got.TZSource != apitypes.SlackTZSourceSlack {
		t.Fatalf("first quiet save = %d %+v after %d fetches, want 200 with the fetched zone after exactly 1", code, got, calls)
	}
	for _, body := range []string{`{"quiet_start":"23:00","quiet_end":"07:00"}`, `{"decisions_respect_quiet":true}`, `{"quiet_start":"","quiet_end":""}`} {
		if _, code := put(t, body); code != http.StatusOK {
			t.Fatalf("PUT %s = %d, want 200", body, code)
		}
	}
	if calls != 1 {
		t.Fatalf("fetches after repeated saves = %d, want still 1", calls)
	}
}

// TestSlackPrefsDigestRoundTripLiveDB drives digest_at and the digest_only automation value through
// the real router and the real upsert (PRD #4850 M2): a set, a keep, a clear, and the two pairing
// refusals that come from the table CHECK, each of which writes nothing.
func TestSlackPrefsDigestRoundTripLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	q := store.New(pool)
	ctx := context.Background()

	owner := cliSeedUser(t, pool, false)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM slack_notify_prefs WHERE user_id = $1`, owner) })
	token := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	const path = "/api/me/slack/prefs"

	type result struct {
		code int
		dto  apitypes.SlackNotifyPrefsDTO
		raw  map[string]json.RawMessage
		body string
	}
	decode := func(t *testing.T, rec *httptest.ResponseRecorder) result {
		t.Helper()
		res := result{code: rec.Code, body: rec.Body.String()}
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &res.dto); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &res.raw); err != nil {
				t.Fatalf("decode raw %q: %v", rec.Body.String(), err)
			}
		}
		return res
	}
	get := func(t *testing.T) result {
		t.Helper()
		return decode(t, bearerReq(router, http.MethodGet, path, token))
	}
	put := func(t *testing.T, body string) result {
		t.Helper()
		return decode(t, bearerReqBody(router, http.MethodPut, path, token, body))
	}
	// storedDigest reads the row as stored: the automation value and the digest time ("" when NULL).
	storedDigest := func(t *testing.T) (automation, at string, ok bool) {
		t.Helper()
		row, err := q.GetSlackNotifyPrefs(ctx, owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", false
		}
		if err != nil {
			t.Fatalf("read prefs: %v", err)
		}
		return row.Automation, slackQuietClock(row.DigestAt), true
	}
	wantDigest := func(t *testing.T, res result, want string) {
		t.Helper()
		raw, present := res.raw["digest_at"]
		if !present {
			t.Fatalf("response %s has no digest_at key", res.body)
		}
		if want == "" {
			if string(raw) != "null" || res.dto.DigestAt != nil {
				t.Fatalf("digest_at = %s, want null; body=%s", raw, res.body)
			}
			return
		}
		if res.dto.DigestAt == nil || *res.dto.DigestAt != want {
			t.Fatalf("digest_at = %s, want %q; body=%s", raw, want, res.body)
		}
	}

	// No saved row: digest off, key present as null.
	wantDigest(t, get(t), "")

	// Choosing digest_only with no digest time on file is refused and writes nothing, not even a row.
	res := put(t, `{"automation":"digest_only"}`)
	if res.code != http.StatusBadRequest || !strings.Contains(res.body, "Set a daily digest time before choosing Digest only for automation") {
		t.Fatalf("digest_only without a time = %d %s, want 400 asking for a digest time", res.code, res.body)
	}
	if _, _, ok := storedDigest(t); ok {
		t.Fatalf("a refused digest_only save created a row")
	}

	// Set a digest time, then read it back through GET and the table.
	res = put(t, `{"digest_at":"08:30"}`)
	if res.code != http.StatusOK {
		t.Fatalf("PUT digest_at = %d %s, want 200", res.code, res.body)
	}
	wantDigest(t, res, "08:30")
	if automation, at, ok := storedDigest(t); !ok || at != "08:30" || automation != apitypes.SlackNotifyPing {
		t.Fatalf("stored = %q %q (row %v), want ping at 08:30", automation, at, ok)
	}
	wantDigest(t, get(t), "08:30")

	// A save that omits the key keeps the time.
	res = put(t, `{"progress":"card_only"}`)
	if res.code != http.StatusOK {
		t.Fatalf("PUT progress = %d %s, want 200", res.code, res.body)
	}
	wantDigest(t, res, "08:30")

	// With a time on file, digest_only is accepted.
	res = put(t, `{"automation":"digest_only"}`)
	if res.code != http.StatusOK || res.dto.Automation != apitypes.SlackNotifyDigestOnly {
		t.Fatalf("digest_only with a time on file = %d %s, want 200 with digest_only", res.code, res.body)
	}
	wantDigest(t, res, "08:30")

	// Clearing the time while digest_only is stored is refused; nothing changes.
	for _, body := range []string{`{"digest_at":null}`, `{"digest_at":""}`} {
		res = put(t, body)
		if res.code != http.StatusBadRequest || !strings.Contains(res.body, "Choose Ping me or Off for automation first") {
			t.Fatalf("PUT %s under digest_only = %d %s, want 400 asking to choose Ping me or Off first", body, res.code, res.body)
		}
		if automation, at, _ := storedDigest(t); automation != apitypes.SlackNotifyDigestOnly || at != "08:30" {
			t.Fatalf("after the refused %s stored = %q %q, want digest_only at 08:30", body, automation, at)
		}
	}

	// Changing the time under digest_only is fine.
	res = put(t, `{"digest_at":"21:15"}`)
	if res.code != http.StatusOK {
		t.Fatalf("PUT a new digest time = %d %s, want 200", res.code, res.body)
	}
	wantDigest(t, res, "21:15")

	// Leaving digest_only and clearing the time in one save is allowed.
	res = put(t, `{"automation":"ping","digest_at":null}`)
	if res.code != http.StatusOK || res.dto.Automation != apitypes.SlackNotifyPing {
		t.Fatalf("PUT ping with a null digest = %d %s, want 200", res.code, res.body)
	}
	wantDigest(t, res, "")
	if automation, at, _ := storedDigest(t); automation != apitypes.SlackNotifyPing || at != "" {
		t.Fatalf("stored = %q %q, want ping with no digest time", automation, at)
	}

	// A bare null clears a plain digest time and is a real request on its own; "" does the same.
	put(t, `{"digest_at":"07:00"}`)
	res = put(t, `{"digest_at":null}`)
	if res.code != http.StatusOK {
		t.Fatalf("PUT a lone null = %d %s, want 200", res.code, res.body)
	}
	wantDigest(t, res, "")
	put(t, `{"digest_at":"07:00"}`)
	wantDigest(t, put(t, `{"digest_at":""}`), "")

	// Refused values write nothing.
	put(t, `{"digest_at":"06:45"}`)
	for _, body := range []string{`{"digest_at":"6:45"}`, `{"digest_at":"24:00"}`, `{"digest_at":"06:45:00"}`, `{"digest_at":5}`} {
		if res := put(t, body); res.code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", body, res.code)
		}
	}
	if _, at, _ := storedDigest(t); at != "06:45" {
		t.Fatalf("a refused PUT changed the stored digest time to %q, want 06:45", at)
	}
}

// TestSlackPrefsShowRunDetailsRoundTripLiveDB drives show_run_details through the real router and
// statements (issue #4952): a set, a save of another field that keeps it, a clear, and the card
// writer's own read (GetSlackShowRunDetails) agreeing with what the API stored.
func TestSlackPrefsShowRunDetailsRoundTripLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	q := store.New(pool)
	ctx := context.Background()

	owner := cliSeedUser(t, pool, false)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM slack_notify_prefs WHERE user_id = $1`, owner) })
	token := cliMintToken(t, pool, owner, clitoken.ScopeUser)
	const path = "/api/me/slack/prefs"

	get := func(t *testing.T) apitypes.SlackNotifyPrefsDTO {
		t.Helper()
		rec := bearerReq(router, http.MethodGet, path, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		var dto apitypes.SlackNotifyPrefsDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return dto
	}
	put := func(t *testing.T, body string) {
		t.Helper()
		if rec := bearerReqBody(router, http.MethodPut, path, token, body); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d, want 200: %s", body, rec.Code, rec.Body.String())
		}
	}
	cardWriterRead := func(t *testing.T) bool {
		t.Helper()
		got, err := q.GetSlackShowRunDetails(ctx, owner)
		if err != nil {
			t.Fatalf("GetSlackShowRunDetails: %v", err)
		}
		return got
	}

	if get(t).ShowRunDetails {
		t.Fatal("GET before any save has show_run_details true, want false")
	}
	put(t, `{"show_run_details":true}`)
	if !get(t).ShowRunDetails || !cardWriterRead(t) {
		t.Fatal("after PUT true, GET or the card writer read is false")
	}
	put(t, `{"outcome":"card_only"}`)
	if got := get(t); !got.ShowRunDetails || got.Outcome != apitypes.SlackNotifyCardOnly || !cardWriterRead(t) {
		t.Fatalf("a class-only PUT lost show_run_details: %+v", got)
	}
	put(t, `{"show_run_details":false}`)
	if get(t).ShowRunDetails || cardWriterRead(t) {
		t.Fatal("after PUT false, GET or the card writer read is still true")
	}

	// The daily digest (#4850 M2) and Show run details share the row: a save of either keeps the other.
	put(t, `{"show_run_details":true}`)
	put(t, `{"digest_at":"08:30"}`)
	if got := get(t); !got.ShowRunDetails || got.DigestAt == nil || *got.DigestAt != "08:30" || !cardWriterRead(t) {
		t.Fatalf("a digest-only PUT lost show_run_details, or the digest did not save: %+v", got)
	}
	before, err := q.GetSlackNotifyPrefs(ctx, owner)
	if err != nil || !before.DigestSetAt.Valid {
		t.Fatalf("stored digest_set_at = %+v (err %v), want it set by the digest save", before.DigestSetAt, err)
	}
	put(t, `{"show_run_details":false}`)
	if got := get(t); got.ShowRunDetails || got.DigestAt == nil || *got.DigestAt != "08:30" {
		t.Fatalf("a show_run_details-only PUT lost the digest time: %+v", got)
	}
	after, err := q.GetSlackNotifyPrefs(ctx, owner)
	if err != nil || !after.DigestSetAt.Valid || !after.DigestSetAt.Time.Equal(before.DigestSetAt.Time) {
		t.Fatalf("digest_set_at %v -> %+v (err %v), want it unchanged by the show_run_details save", before.DigestSetAt.Time, after.DigestSetAt, err)
	}
}
