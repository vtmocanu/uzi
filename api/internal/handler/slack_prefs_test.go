package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeSlackZone is the slice of the users row the context read reports: the zone already fenced to
// the current Slack link ("" when none), when the zone was last fetched and for which Slack id, and
// the current link.
type fakeSlackZone struct {
	fenced      string
	fetchedAt   pgtype.Timestamptz
	forID       pgtype.Text
	resolvedID  pgtype.Text
	confirmedAt pgtype.Timestamptz
}

// fakePrefsDB is a store.DBTX holding the Slack notification preferences and zone of whichever
// user asks, so GET/PUT /me/slack/prefs run without a database. It records every upsert's
// arguments and how many context reads were made.
type fakePrefsDB struct {
	row       *store.SlackNotifyPref // nil = no saved row: the context read reports the defaults
	zone      fakeSlackZone
	upserts   [][]any
	ctxReads  int
	getErr    error // the context read fails with this
	upsertErr error // the upsert fails with this
}

func (f *fakePrefsDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (f *fakePrefsDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("fakePrefsDB: Query not used")
}

func (f *fakePrefsDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "INSERT INTO slack_notify_prefs"):
		f.upserts = append(f.upserts, args)
		if f.upsertErr != nil {
			return fakePrefsRow{err: f.upsertErr}
		}
		next := f.stored(args[0].(uuid.UUID))
		for i, dst := range []*string{&next.Outcome, &next.Progress, &next.Health, &next.Automation} {
			if v := args[i+1].(pgtype.Text); v.Valid {
				*dst = v.String
			}
		}
		if args[5].(bool) {
			next.QuietStart, next.QuietEnd = args[6].(pgtype.Time), args[7].(pgtype.Time)
		}
		if v := args[8].(pgtype.Bool); v.Valid {
			next.DecisionsRespectQuiet = v.Bool
		}
		if v := args[9].(pgtype.Bool); v.Valid {
			next.ShowRunDetails = v.Bool
		}
		f.row = &next
		return fakePrefsRow{prefs: next}
	case strings.Contains(sql, "GetSlackNotifyContext"):
		f.ctxReads++
		if f.getErr != nil {
			return fakePrefsRow{err: f.getErr}
		}
		return fakePrefsRow{prefs: f.stored(uuid.Nil), zone: f.zone, context: true}
	}
	return fakePrefsRow{err: errors.New("fakePrefsDB: unexpected query: " + sql)}
}

// stored is the saved row, or the defaults (every class pings, no quiet hours) when none is saved.
func (f *fakePrefsDB) stored(user uuid.UUID) store.SlackNotifyPref {
	if f.row != nil {
		return *f.row
	}
	return store.SlackNotifyPref{
		UserID:     user,
		Outcome:    apitypes.SlackNotifyPing,
		Progress:   apitypes.SlackNotifyPing,
		Health:     apitypes.SlackNotifyPing,
		Automation: apitypes.SlackNotifyPing,
	}
}

// fakePrefsRow scans either the upserted row (10 columns) or the context read (13 columns).
type fakePrefsRow struct {
	prefs   store.SlackNotifyPref
	zone    fakeSlackZone
	context bool
	err     error
}

func (r fakePrefsRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.context {
		*dest[0].(*string) = r.prefs.Outcome
		*dest[1].(*string) = r.prefs.Progress
		*dest[2].(*string) = r.prefs.Health
		*dest[3].(*string) = r.prefs.Automation
		*dest[4].(*pgtype.Time) = r.prefs.QuietStart
		*dest[5].(*pgtype.Time) = r.prefs.QuietEnd
		*dest[6].(*bool) = r.prefs.DecisionsRespectQuiet
		*dest[7].(*string) = r.zone.fenced
		*dest[8].(*pgtype.Timestamptz) = r.zone.fetchedAt
		*dest[9].(*pgtype.Text) = r.zone.forID
		*dest[10].(*pgtype.Text) = r.zone.resolvedID
		*dest[11].(*pgtype.Timestamptz) = r.zone.confirmedAt
		*dest[12].(*bool) = r.prefs.ShowRunDetails
		return nil
	}
	*dest[0].(*uuid.UUID) = r.prefs.UserID
	*dest[1].(*string) = r.prefs.Outcome
	*dest[2].(*string) = r.prefs.Progress
	*dest[3].(*string) = r.prefs.Health
	*dest[4].(*string) = r.prefs.Automation
	*dest[5].(*pgtype.Timestamptz) = r.prefs.UpdatedAt
	*dest[6].(*pgtype.Time) = r.prefs.QuietStart
	*dest[7].(*pgtype.Time) = r.prefs.QuietEnd
	*dest[8].(*bool) = r.prefs.DecisionsRespectQuiet
	*dest[9].(*bool) = r.prefs.ShowRunDetails
	return nil
}

// servePrefs runs fn for a request with no credential (a cookie-style session user) when scope is
// "", else through the real RequireUser carrying a Bearer token of that scope, so the CLI credential
// reaches the handler exactly as in production.
func servePrefs(t *testing.T, fn http.HandlerFunc, method, body string, userID uuid.UUID, scope string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, "/api/me/slack/prefs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if scope == "" {
		fn(rec, req.WithContext(mw.ContextWithUser(req.Context(), store.User{ID: userID, IsActive: true})))
		return rec
	}
	tok, hash, _, err := clitoken.Generate(scope)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	st := adminDebugFakeStore{
		user: store.User{ID: userID, IsActive: true},
		row:  store.CliToken{ID: uuid.New(), UserID: userID, TokenHash: hash, Scope: scope},
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	mw.RequireUser(st, adminDebugCfg(false))(fn).ServeHTTP(rec, req)
	return rec
}

func decodeSlackPrefsBody(t *testing.T, rec *httptest.ResponseRecorder) apitypes.SlackNotifyPrefsDTO {
	t.Helper()
	var got apitypes.SlackNotifyPrefsDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return got
}

func TestSlackPrefsRequireAUser(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	cases := []struct {
		name   string
		fn     http.HandlerFunc
		method string
	}{
		{"GET", h.GetMySlackPrefs, http.MethodGet},
		{"PUT", h.PutMySlackPrefs, http.MethodPut},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		tc.fn(rec, httptest.NewRequest(tc.method, "/api/me/slack/prefs", strings.NewReader(`{"progress":"card_only"}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a user = %d, want 401", tc.name, rec.Code)
		}
	}
	if len(db.upserts) != 0 {
		t.Fatalf("an unauthenticated PUT reached the store: %v", db.upserts)
	}
}

func TestGetMySlackPrefsDefaultsWithNoRow(t *testing.T) {
	h := &Handler{q: store.New(&fakePrefsDB{})}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uuid.New(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeSlackPrefsBody(t, rec); got != apitypes.DefaultSlackNotifyPrefs() {
		t.Fatalf("prefs = %+v, want the defaults", got)
	}
}

func TestGetMySlackPrefsReturnsStoredRow(t *testing.T) {
	uid := uuid.New()
	db := &fakePrefsDB{
		row: &store.SlackNotifyPref{
			UserID: uid, Outcome: "card_only", Progress: "ping", Health: "card_only", Automation: "off",
			QuietStart:            pgtype.Time{Microseconds: 22 * 3600 * 1_000_000, Valid: true},
			QuietEnd:              pgtype.Time{Microseconds: (8*3600 + 5*60) * 1_000_000, Valid: true},
			DecisionsRespectQuiet: true,
		},
		zone: fakeSlackZone{fenced: "Europe/Bucharest"},
	}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uid, "")
	want := apitypes.SlackNotifyPrefsDTO{
		Outcome: "card_only", Progress: "ping", Health: "card_only", Automation: "off",
		QuietStart: "22:00", QuietEnd: "08:05", DecisionsRespectQuiet: true,
		TZ: "Europe/Bucharest", TZSource: apitypes.SlackTZSourceSlack,
	}
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got != want {
		t.Fatalf("status %d prefs %+v, want 200 %+v", rec.Code, got, want)
	}
}

// The GET echoes the zone quiet hours are read in and where it came from: the stored Slack zone
// when it loads, UTC with the fallback source for none, an unloadable name or "Local".
func TestGetMySlackPrefsEchoesTheEffectiveZone(t *testing.T) {
	cases := []struct {
		name, fenced, wantTZ, wantSource string
	}{
		{"a Slack zone", "Europe/Bucharest", "Europe/Bucharest", apitypes.SlackTZSourceSlack},
		{"none fetched or fenced out", "", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"an invalid name", "Not/AZone", "UTC", apitypes.SlackTZSourceUTCFallback},
		{"Local is never used", "Local", "UTC", apitypes.SlackTZSourceUTCFallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakePrefsDB{zone: fakeSlackZone{fenced: tc.fenced}}
			h := &Handler{q: store.New(db)}
			rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uuid.New(), "")
			got := decodeSlackPrefsBody(t, rec)
			if rec.Code != http.StatusOK || got.TZ != tc.wantTZ || got.TZSource != tc.wantSource {
				t.Fatalf("status %d tz %q source %q, want %q %q", rec.Code, got.TZ, got.TZSource, tc.wantTZ, tc.wantSource)
			}
			if db.ctxReads != 1 || len(db.upserts) != 0 {
				t.Fatalf("a GET made %d context reads and %d writes, want exactly one read", db.ctxReads, len(db.upserts))
			}
		})
	}
}

// No such user from the context read is the same answer as no saved preferences.
func TestGetMySlackPrefsNoUserRowIsTheDefaults(t *testing.T) {
	h := &Handler{q: store.New(&fakePrefsDB{getErr: pgx.ErrNoRows})}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uuid.New(), "")
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got != apitypes.DefaultSlackNotifyPrefs() {
		t.Fatalf("status %d prefs %+v, want 200 with the defaults", rec.Code, got)
	}
}

func TestGetMySlackPrefsStoreErrorIs500(t *testing.T) {
	h := &Handler{q: store.New(&fakePrefsDB{getErr: errors.New("boom")})}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uuid.New(), "")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("status %d body %s, want a generic 500", rec.Code, rec.Body.String())
	}
}

func TestPutMySlackPrefsPartialUpdatePassesNullForOmittedClasses(t *testing.T) {
	uid := uuid.New()
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"progress":"card_only"}`, uid, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if len(db.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1", len(db.upserts))
	}
	args := db.upserts[0]
	if args[0] != uid {
		t.Errorf("upsert user = %v, want the context user %v", args[0], uid)
	}
	if got := args[2].(pgtype.Text); got != (pgtype.Text{String: "card_only", Valid: true}) {
		t.Errorf("progress arg = %+v, want card_only", got)
	}
	for i, name := range map[int]string{1: "outcome", 3: "health", 4: "automation"} {
		if got := args[i].(pgtype.Text); got.Valid {
			t.Errorf("%s arg = %+v, want NULL (keep the stored value)", name, got)
		}
	}
	if args[5].(bool) {
		t.Errorf("set_quiet = true for a body without quiet hours, want false (keep the stored window)")
	}
	if got := args[8].(pgtype.Bool); got.Valid {
		t.Errorf("decisions_respect_quiet arg = %+v, want NULL (keep the stored value)", got)
	}
	want := apitypes.DefaultSlackNotifyPrefs()
	want.Progress = apitypes.SlackNotifyCardOnly
	if got := decodeSlackPrefsBody(t, rec); got != want {
		t.Errorf("response = %+v, want the effective row %+v", got, want)
	}
}

func TestPutMySlackPrefsAcceptsEveryValidValue(t *testing.T) {
	cases := []string{
		`{"outcome":"ping"}`, `{"outcome":"card_only"}`,
		`{"progress":"ping"}`, `{"progress":"card_only"}`,
		`{"health":"ping"}`, `{"health":"card_only"}`,
		`{"automation":"ping"}`, `{"automation":"off"}`,
		`{"outcome":"card_only","progress":"card_only","health":"card_only","automation":"off"}`,
		`{"quiet_start":"22:00","quiet_end":"08:00"}`, `{"quiet_start":"00:00","quiet_end":"23:59"}`,
		`{"quiet_start":"09:30","quiet_end":"17:15","decisions_respect_quiet":true}`,
		`{"quiet_start":"","quiet_end":""}`,
		`{"decisions_respect_quiet":true}`, `{"decisions_respect_quiet":false}`,
	}
	for _, body := range cases {
		h := &Handler{q: store.New(&fakePrefsDB{})}
		if rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, body, uuid.New(), ""); rec.Code != http.StatusOK {
			t.Errorf("%s = %d, want 200; body=%s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestPutMySlackPrefsRejectsBadRequests(t *testing.T) {
	cases := []struct {
		name, body, wantMsg string
	}{
		{"outcome off", `{"outcome":"off"}`, "outcome must be one of: ping, card_only"},
		{"progress off", `{"progress":"off"}`, "progress must be one of: ping, card_only"},
		{"health off", `{"health":"off"}`, "health must be one of: ping, card_only"},
		{"automation card_only", `{"automation":"card_only"}`, "automation must be one of: ping, off"},
		{"digest_only outcome", `{"outcome":"digest_only"}`, "outcome must be one of"},
		{"digest_only automation", `{"automation":"digest_only"}`, "automation must be one of"},
		{"unknown value", `{"health":"loud"}`, "health must be one of"},
		{"empty value", `{"progress":""}`, "progress must be one of"},
		{"a valid field does not excuse an invalid one", `{"progress":"card_only","automation":"card_only"}`, "automation must be one of"},
		{"unknown field", `{"progress":"card_only","extra":1}`, "invalid request body"},
		// tz and tz_source are in the GET response only: Slack is the source of the zone, and a body
		// that carries either is refused whole, however valid the rest of it is.
		{"tz is read-only", `{"tz":"Asia/Tokyo"}`, "invalid request body"},
		{"tz_source is read-only", `{"tz_source":"slack"}`, "invalid request body"},
		{"tz beside valid quiet hours", `{"quiet_start":"22:00","quiet_end":"08:00","tz":"Europe/Bucharest"}`, "invalid request body"},
		{"tz_source beside a valid class", `{"progress":"card_only","tz_source":"utc_fallback"}`, "invalid request body"},
		{"tz echoed back from a GET", `{"outcome":"ping","progress":"ping","health":"ping","automation":"ping","quiet_start":"","quiet_end":"","decisions_respect_quiet":false,"tz":"UTC","tz_source":"utc_fallback"}`, "invalid request body"},
		{"body user_id is an unknown field", `{"user_id":"` + uuid.NewString() + `","progress":"card_only"}`, "invalid request body"},
		{"trailing second object", `{"progress":"card_only"}{"outcome":"card_only"}`, "invalid request body"},
		{"empty object", `{}`, "at least one of"},
		{"all null", `{"outcome":null,"progress":null}`, "at least one of"},
		{"all quiet fields null", `{"quiet_start":null,"quiet_end":null,"decisions_respect_quiet":null}`, "at least one of"},
		{"the required-field message names the quiet fields", `{}`, "quiet_start with quiet_end"},
		{"quiet_start alone", `{"quiet_start":"22:00"}`, "must be sent together"},
		{"quiet_end alone", `{"quiet_end":"08:00"}`, "must be sent together"},
		{"quiet_start with a null quiet_end", `{"quiet_start":"22:00","quiet_end":null}`, "must be sent together"},
		{"quiet_start empty, quiet_end a time", `{"quiet_start":"","quiet_end":"08:00"}`, "both be times, or both empty"},
		{"quiet_start a time, quiet_end empty", `{"quiet_start":"22:00","quiet_end":""}`, "both be times, or both empty"},
		{"24:00 is not a time of day", `{"quiet_start":"24:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"24:00 end", `{"quiet_start":"22:00","quiet_end":"24:00"}`, "quiet_end must be a time as HH:MM"},
		{"one-digit hour", `{"quiet_start":"7:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"seconds", `{"quiet_start":"22:00:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"seconds on the end", `{"quiet_start":"22:00","quiet_end":"08:00:00"}`, "quiet_end must be a time as HH:MM"},
		{"minute 60", `{"quiet_start":"22:60","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"not digits", `{"quiet_start":"ab:cd","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"wrong separator", `{"quiet_start":"22.00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"no separator", `{"quiet_start":"2200","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"padded with a space", `{"quiet_start":" 22:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"a sign", `{"quiet_start":"+2:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"equal times", `{"quiet_start":"22:00","quiet_end":"22:00"}`, "must be different times"},
		{"equal midnight", `{"quiet_start":"00:00","quiet_end":"00:00"}`, "must be different times"},
		{"quiet_start not a string", `{"quiet_start":2200,"quiet_end":"08:00"}`, "invalid request body"},
		{"decisions_respect_quiet not a bool", `{"decisions_respect_quiet":"yes"}`, "invalid request body"},
		{"a valid class does not excuse bad quiet hours", `{"progress":"card_only","quiet_start":"24:00","quiet_end":"08:00"}`, "quiet_start must be a time as HH:MM"},
		{"not json", `nope`, "invalid request body"},
		{"empty body", ``, "invalid request body"},
		{"non-string value", `{"progress":true}`, "invalid request body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakePrefsDB{}
			h := &Handler{q: store.New(db)}
			rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, tc.body, uuid.New(), "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantMsg) {
				t.Errorf("body = %s, want it to mention %q", rec.Body.String(), tc.wantMsg)
			}
			if len(db.upserts) != 0 {
				t.Errorf("a refused request reached the store: %v", db.upserts)
			}
		})
	}
}

func TestPutMySlackPrefsRefusesReadOnlyAdminToken(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"progress":"card_only"}`, uuid.New(), clitoken.ScopeAdminRO)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin_ro PUT = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	if len(db.upserts) != 0 {
		t.Fatalf("a refused admin_ro PUT reached the store: %v", db.upserts)
	}
}

// The read-only refusal comes before the body is decoded or validated, so an invalid body from a
// read-only token is still a 403 and never a 400.
func TestPutMySlackPrefsReadOnlyAdminTokenRefusedBeforeDecoding(t *testing.T) {
	for name, body := range map[string]string{
		"invalid value": `{"outcome":"bogus"}`,
		"not json":      `nope`,
		"empty body":    ``,
		"unknown field": `{"progress":"card_only","extra":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			db := &fakePrefsDB{}
			h := &Handler{q: store.New(db)}
			rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, body, uuid.New(), clitoken.ScopeAdminRO)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("admin_ro PUT with body %q = %d, want 403; body=%s", body, rec.Code, rec.Body.String())
			}
			if len(db.upserts) != 0 {
				t.Fatalf("a refused admin_ro PUT reached the store: %v", db.upserts)
			}
		})
	}
}

func TestSlackPrefsOverUserScopeBearer(t *testing.T) {
	uid := uuid.New()
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	if rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"automation":"off"}`, uid, clitoken.ScopeUser); rec.Code != http.StatusOK {
		t.Fatalf("uzc_ PUT = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if len(db.upserts) != 1 || db.upserts[0][0] != uid {
		t.Fatalf("upserts = %v, want one for the token's user %v", db.upserts, uid)
	}
	// An admin_ro token may still read.
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uid, clitoken.ScopeAdminRO)
	if rec.Code != http.StatusOK || decodeSlackPrefsBody(t, rec).Automation != apitypes.SlackNotifyOff {
		t.Fatalf("admin_ro GET = %d %s, want 200 with automation off", rec.Code, rec.Body.String())
	}
}

// The quiet-hours fields reach the upsert as the arguments the store statement expects: a window
// as minute-precision times with set_quiet, a clear as set_quiet with NULLs, an omitted window as
// set_quiet false, and an explicit false for the decisions opt-in as a write (not a keep).
func TestPutMySlackPrefsQuietArguments(t *testing.T) {
	microsOf := func(hh, mm int) pgtype.Time {
		return pgtype.Time{Microseconds: int64(hh*60+mm) * 60 * 1_000_000, Valid: true}
	}
	cases := []struct {
		name, body string
		setQuiet   bool
		start, end pgtype.Time
		decisions  pgtype.Bool
	}{
		{"a window crossing midnight", `{"quiet_start":"22:00","quiet_end":"08:00"}`, true, microsOf(22, 0), microsOf(8, 0), pgtype.Bool{}},
		{"the widest window", `{"quiet_start":"00:00","quiet_end":"23:59"}`, true, microsOf(0, 0), microsOf(23, 59), pgtype.Bool{}},
		{"a window with the decisions opt-in", `{"quiet_start":"09:30","quiet_end":"17:15","decisions_respect_quiet":true}`, true, microsOf(9, 30), microsOf(17, 15), pgtype.Bool{Bool: true, Valid: true}},
		{"clearing the window", `{"quiet_start":"","quiet_end":""}`, true, pgtype.Time{}, pgtype.Time{}, pgtype.Bool{}},
		{"the opt-in alone keeps the window", `{"decisions_respect_quiet":true}`, false, pgtype.Time{}, pgtype.Time{}, pgtype.Bool{Bool: true, Valid: true}},
		{"turning the opt-in off is a write", `{"decisions_respect_quiet":false}`, false, pgtype.Time{}, pgtype.Time{}, pgtype.Bool{Bool: false, Valid: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakePrefsDB{}
			h := &Handler{q: store.New(db)}
			rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, tc.body, uuid.New(), "")
			if rec.Code != http.StatusOK || len(db.upserts) != 1 {
				t.Fatalf("status %d upserts %d, want 200 and one upsert; body=%s", rec.Code, len(db.upserts), rec.Body.String())
			}
			args := db.upserts[0]
			if got := args[5].(bool); got != tc.setQuiet {
				t.Errorf("set_quiet = %v, want %v", got, tc.setQuiet)
			}
			if got := args[6].(pgtype.Time); got != tc.start {
				t.Errorf("quiet_start arg = %+v, want %+v", got, tc.start)
			}
			if got := args[7].(pgtype.Time); got != tc.end {
				t.Errorf("quiet_end arg = %+v, want %+v", got, tc.end)
			}
			if got := args[8].(pgtype.Bool); got != tc.decisions {
				t.Errorf("decisions_respect_quiet arg = %+v, want %+v", got, tc.decisions)
			}
		})
	}
}

func TestPutMySlackPrefsResponseCarriesTheSavedQuietHours(t *testing.T) {
	db := &fakePrefsDB{zone: fakeSlackZone{fenced: "Europe/Bucharest"}}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut,
		`{"quiet_start":"22:00","quiet_end":"08:00","decisions_respect_quiet":true}`, uuid.New(), "")
	want := apitypes.DefaultSlackNotifyPrefs()
	want.QuietStart, want.QuietEnd, want.DecisionsRespectQuiet = "22:00", "08:00", true
	want.TZ, want.TZSource = "Europe/Bucharest", apitypes.SlackTZSourceSlack
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got != want {
		t.Fatalf("status %d response %+v, want 200 %+v", rec.Code, got, want)
	}
	// Clearing the window empties both fields and keeps the opt-in.
	rec = servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"quiet_start":"","quiet_end":""}`, uuid.New(), "")
	want.QuietStart, want.QuietEnd = "", ""
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got != want {
		t.Fatalf("after clearing: status %d response %+v, want 200 %+v", rec.Code, got, want)
	}
}

// A CHECK violation (SQLSTATE 23514) from the upsert is a conflict the owner can retry, not a
// server error; any other database error stays a generic 500.
func TestPutMySlackPrefsCheckViolationIs409(t *testing.T) {
	db := &fakePrefsDB{upsertErr: &pgconn.PgError{Code: "23514", ConstraintName: "slack_notify_prefs_quiet_pair_check", Message: "secret detail"}}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"quiet_start":"22:00","quiet_end":"08:00"}`, uuid.New(), "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret detail") || strings.Contains(rec.Body.String(), "pair_check") {
		t.Fatalf("the 409 leaks the database error: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "try again") {
		t.Fatalf("the 409 gives no next step: %s", rec.Body.String())
	}

	for name, err := range map[string]error{
		"another constraint class": &pgconn.PgError{Code: "23505", Message: "secret detail"},
		"a plain error":            errors.New("secret detail"),
	} {
		db := &fakePrefsDB{upsertErr: err}
		h := &Handler{q: store.New(db)}
		rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"progress":"card_only"}`, uuid.New(), "")
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret detail") {
			t.Errorf("%s: status %d body %s, want a generic 500", name, rec.Code, rec.Body.String())
		}
	}
}

// A committed save whose follow-up zone read fails is still a success; the response then shows the
// saved preferences in the UTC fallback.
func TestPutMySlackPrefsZoneReadFailureAfterSaveIsStillOK(t *testing.T) {
	db := &fakePrefsDB{getErr: errors.New("boom")}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"quiet_start":"22:00","quiet_end":"08:00"}`, uuid.New(), "")
	got := decodeSlackPrefsBody(t, rec)
	if rec.Code != http.StatusOK || got.QuietStart != "22:00" || got.QuietEnd != "08:00" || got.TZSource != apitypes.SlackTZSourceUTCFallback {
		t.Fatalf("status %d response %+v, want 200 with the saved window and the fallback zone", rec.Code, got)
	}
}

func TestPutMySlackPrefsReadOnlyAdminTokenCannotSetQuietHours(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	called := false
	h.SetSlackTZRefresher(func(context.Context, uuid.UUID) error { called = true; return nil })
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"quiet_start":"22:00","quiet_end":"08:00"}`, uuid.New(), clitoken.ScopeAdminRO)
	if rec.Code != http.StatusForbidden || len(db.upserts) != 0 || called {
		t.Fatalf("status %d upserts %d refresher called %v, want 403 and nothing written or fetched", rec.Code, len(db.upserts), called)
	}
}

// confirmedLink is a zone state for a member whose Slack link is confirmed to the Slack id "U1".
func confirmedLink() fakeSlackZone {
	return fakeSlackZone{
		resolvedID:  pgtype.Text{String: "U1", Valid: true},
		confirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
}

// attemptedFor marks a fetch attempt for the Slack id forID.
func attemptedFor(z fakeSlackZone, forID string) fakeSlackZone {
	z.fetchedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	z.forID = pgtype.Text{String: forID, Valid: true}
	return z
}

// The refresher runs once, with a bounded context, only when this save sets quiet hours and the
// owner's Slack link has no fetch attempt for the current Slack id; the response then carries the
// zone it fetched.
func TestPutMySlackPrefsFetchesTheZoneOnlyWhenNeeded(t *testing.T) {
	const quietBody = `{"quiet_start":"22:00","quiet_end":"08:00"}`
	cases := []struct {
		name      string
		zone      fakeSlackZone
		body      string
		wantCalls int
	}{
		{"quiet hours set, linked, never fetched", confirmedLink(), quietBody, 1},
		{"an attempt exists for the current Slack id", attemptedFor(confirmedLink(), "U1"), quietBody, 0},
		{"the only attempt was for a previous Slack id", attemptedFor(confirmedLink(), "U0"), quietBody, 1},
		{"a fetched-at stamp without the id it was for", func() fakeSlackZone {
			z := confirmedLink()
			z.fetchedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			return z
		}(), quietBody, 1},
		{"no confirmed link", fakeSlackZone{resolvedID: pgtype.Text{String: "U1", Valid: true}}, quietBody, 0},
		{"no resolved id", fakeSlackZone{confirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}, quietBody, 0},
		{"an unrelated save", confirmedLink(), `{"progress":"card_only"}`, 0},
		{"only the decisions opt-in changes", confirmedLink(), `{"decisions_respect_quiet":true}`, 0},
		{"quiet hours cleared", confirmedLink(), `{"quiet_start":"","quiet_end":""}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakePrefsDB{zone: tc.zone}
			h := &Handler{q: store.New(db)}
			calls := 0
			var deadlineIn time.Duration
			h.SetSlackTZRefresher(func(ctx context.Context, userID uuid.UUID) error {
				calls++
				if dl, ok := ctx.Deadline(); ok {
					deadlineIn = time.Until(dl)
				}
				// The fetch records its attempt and the zone Slack reported.
				db.zone.fenced = "Europe/Bucharest"
				db.zone.fetchedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
				db.zone.forID = db.zone.resolvedID
				return nil
			})
			rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, tc.body, uuid.New(), "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if calls != tc.wantCalls {
				t.Fatalf("refresher calls = %d, want %d", calls, tc.wantCalls)
			}
			got := decodeSlackPrefsBody(t, rec)
			if tc.wantCalls == 1 {
				if deadlineIn <= 4*time.Second || deadlineIn > slackTZRefreshTimeout {
					t.Errorf("the refresher context expires in %v, want a bound just under %v", deadlineIn, slackTZRefreshTimeout)
				}
				if db.ctxReads != 2 {
					t.Errorf("context reads = %d, want 2 (one before the fetch, one after, so the response carries the new zone)", db.ctxReads)
				}
				if got.TZ != "Europe/Bucharest" || got.TZSource != apitypes.SlackTZSourceSlack {
					t.Errorf("response zone = %q (%s), want the fetched Europe/Bucharest", got.TZ, got.TZSource)
				}
			} else {
				if db.ctxReads != 1 {
					t.Errorf("context reads = %d, want 1 when no fetch ran", db.ctxReads)
				}
				if got.TZSource != apitypes.SlackTZSourceUTCFallback {
					t.Errorf("response zone source = %q, want the fallback, nothing was fetched", got.TZSource)
				}
			}
		})
	}
}

// Saving again after the first fetch adds no fetch, however often the owner saves.
func TestPutMySlackPrefsRepeatedSavesFetchOnce(t *testing.T) {
	db := &fakePrefsDB{zone: confirmedLink()}
	h := &Handler{q: store.New(db)}
	calls := 0
	h.SetSlackTZRefresher(func(context.Context, uuid.UUID) error {
		calls++
		db.zone = attemptedFor(db.zone, "U1")
		return nil
	})
	for i := 0; i < 4; i++ {
		body := `{"quiet_start":"22:00","quiet_end":"08:00"}`
		if i%2 == 1 {
			body = `{"quiet_start":"23:00","quiet_end":"07:00","decisions_respect_quiet":true}`
		}
		if rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, body, uuid.New(), ""); rec.Code != http.StatusOK {
			t.Fatalf("save %d = %d, want 200; body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if calls != 1 {
		t.Fatalf("refresher calls over 4 saves = %d, want 1", calls)
	}
}

// A failed fetch is logged and the save still succeeds with the fallback zone; no refresher wired
// (Slack off, tests) never fetches and never panics.
func TestPutMySlackPrefsFetchFailureAndNoRefresher(t *testing.T) {
	body := `{"quiet_start":"22:00","quiet_end":"08:00"}`

	db := &fakePrefsDB{zone: confirmedLink()}
	h := &Handler{q: store.New(db)}
	h.SetSlackTZRefresher(func(context.Context, uuid.UUID) error { return errors.New("slack down") })
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, body, uuid.New(), "")
	got := decodeSlackPrefsBody(t, rec)
	if rec.Code != http.StatusOK || got.QuietStart != "22:00" || got.TZSource != apitypes.SlackTZSourceUTCFallback {
		t.Fatalf("failed fetch: status %d response %+v, want 200 with the saved window and the fallback zone", rec.Code, got)
	}

	db = &fakePrefsDB{zone: confirmedLink()}
	h = &Handler{q: store.New(db)}
	rec = servePrefs(t, h.PutMySlackPrefs, http.MethodPut, body, uuid.New(), "")
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got.TZSource != apitypes.SlackTZSourceUTCFallback || db.ctxReads != 1 {
		t.Fatalf("no refresher: status %d response %+v context reads %d, want 200, the fallback zone and one read", rec.Code, got, db.ctxReads)
	}
}

// showRunDetailsArg is the show_run_details argument of an upsert (the last one).
func showRunDetailsArg(t *testing.T, db *fakePrefsDB, i int) pgtype.Bool {
	t.Helper()
	if len(db.upserts) <= i {
		t.Fatalf("upserts = %d, want more than %d", len(db.upserts), i)
	}
	return db.upserts[i][9].(pgtype.Bool)
}

func TestPutMySlackPrefsShowRunDetailsTrueAlone(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"show_run_details":true}`, uuid.New(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if got := showRunDetailsArg(t, db, 0); got != (pgtype.Bool{Bool: true, Valid: true}) {
		t.Errorf("show_run_details arg = %+v, want true/valid", got)
	}
	if !strings.Contains(rec.Body.String(), `"show_run_details":true`) {
		t.Errorf("body %s does not echo show_run_details true", rec.Body.String())
	}
}

func TestPutMySlackPrefsShowRunDetailsExplicitFalse(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"show_run_details":false}`, uuid.New(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if got := showRunDetailsArg(t, db, 0); got != (pgtype.Bool{Bool: false, Valid: true}) {
		t.Errorf("show_run_details arg = %+v, want false/valid", got)
	}
}

func TestPutMySlackPrefsShowRunDetailsOmittedKeepsStored(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"progress":"card_only"}`, uuid.New(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if got := showRunDetailsArg(t, db, 0); got.Valid {
		t.Errorf("show_run_details arg = %+v, want NULL (keep the stored value)", got)
	}
}

func TestGetMySlackPrefsShowRunDetailsDefaultsFalse(t *testing.T) {
	h := &Handler{q: store.New(&fakePrefsDB{})}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uuid.New(), "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"show_run_details":false`) {
		t.Fatalf("status %d body %s, want 200 with show_run_details false", rec.Code, rec.Body.String())
	}
}

func TestPutMySlackPrefsShowRunDetailsRejectsNonBool(t *testing.T) {
	db := &fakePrefsDB{}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, `{"show_run_details":"yes"}`, uuid.New(), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if len(db.upserts) != 0 {
		t.Fatalf("a refused PUT reached the store: %v", db.upserts)
	}
}

// Saving show_run_details only stores the preference: it schedules no card redraw. The zone
// refresher and the Slack-link-changed hook are the seams a redraw could hang off; both are wired
// to counters and must stay at zero. The owner's zone is seeded as a confirmed link that was never
// fetched, so the refresher path is armed and only the quiet-hours guard keeps it closed. The
// notifier and slackLinker are left nil: every call through them is nil-guarded, so this test
// cannot observe them, and that negative rests on reading PutMySlackPrefs. This is a regression
// pin, not proof of the negative.
func TestPutMySlackPrefsShowRunDetailsSchedulesNoRedraw(t *testing.T) {
	db := &fakePrefsDB{zone: fakeSlackZone{
		resolvedID:  pgtype.Text{String: "U0RESOLVED", Valid: true},
		confirmedAt: pgtype.Timestamptz{Time: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Valid: true},
	}}
	h := &Handler{q: store.New(db)}
	var tzCalls, linkCalls int
	h.SetSlackTZRefresher(func(context.Context, uuid.UUID) error { tzCalls++; return nil })
	h.SetSlackLinkChangedHook(func([]string, uuid.UUID) { linkCalls++ })
	for i, tc := range []struct {
		body string
		want bool
	}{{`{"show_run_details":true}`, true}, {`{"show_run_details":false}`, false}} {
		rec := servePrefs(t, h.PutMySlackPrefs, http.MethodPut, tc.body, uuid.New(), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, want 200; body=%s", tc.body, rec.Code, rec.Body.String())
		}
		if got := showRunDetailsArg(t, db, i); got != (pgtype.Bool{Bool: tc.want, Valid: true}) {
			t.Errorf("%s: arg = %+v, want %v/valid", tc.body, got, tc.want)
		}
	}
	if tzCalls != 0 || linkCalls != 0 {
		t.Fatalf("saving show_run_details triggered %d tz refreshes and %d link-change hooks, want 0 and 0", tzCalls, linkCalls)
	}
}
