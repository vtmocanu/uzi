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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakePrefsDB is a store.DBTX holding the Slack notification preferences of whichever user
// asks, so GET/PUT /me/slack/prefs run without a database. It records every upsert's arguments.
type fakePrefsDB struct {
	row     *store.SlackNotifyPref // nil = no saved row (pgx.ErrNoRows)
	upserts [][]any
	getErr  error
}

func (f *fakePrefsDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (f *fakePrefsDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("fakePrefsDB: Query not used")
}

func (f *fakePrefsDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "INSERT INTO slack_notify_prefs") {
		f.upserts = append(f.upserts, args)
		next := store.SlackNotifyPref{
			UserID:     args[0].(uuid.UUID),
			Outcome:    apitypes.SlackNotifyPing,
			Progress:   apitypes.SlackNotifyPing,
			Health:     apitypes.SlackNotifyPing,
			Automation: apitypes.SlackNotifyPing,
		}
		if f.row != nil {
			next = *f.row
		}
		for i, dst := range []*string{&next.Outcome, &next.Progress, &next.Health, &next.Automation} {
			if v := args[i+1].(pgtype.Text); v.Valid {
				*dst = v.String
			}
		}
		f.row = &next
		return fakePrefsRow{row: next}
	}
	if f.getErr != nil {
		return fakePrefsRow{err: f.getErr}
	}
	if f.row == nil {
		return fakePrefsRow{err: pgx.ErrNoRows}
	}
	return fakePrefsRow{row: *f.row}
}

type fakePrefsRow struct {
	row store.SlackNotifyPref
	err error
}

func (r fakePrefsRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*uuid.UUID) = r.row.UserID
	*dest[1].(*string) = r.row.Outcome
	*dest[2].(*string) = r.row.Progress
	*dest[3].(*string) = r.row.Health
	*dest[4].(*string) = r.row.Automation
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
	db := &fakePrefsDB{row: &store.SlackNotifyPref{UserID: uid, Outcome: "card_only", Progress: "ping", Health: "card_only", Automation: "off"}}
	h := &Handler{q: store.New(db)}
	rec := servePrefs(t, h.GetMySlackPrefs, http.MethodGet, "", uid, "")
	want := apitypes.SlackNotifyPrefsDTO{Outcome: "card_only", Progress: "ping", Health: "card_only", Automation: "off"}
	if got := decodeSlackPrefsBody(t, rec); rec.Code != http.StatusOK || got != want {
		t.Fatalf("status %d prefs %+v, want 200 %+v", rec.Code, got, want)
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
		{"body user_id is an unknown field", `{"user_id":"` + uuid.NewString() + `","progress":"card_only"}`, "invalid request body"},
		{"trailing second object", `{"progress":"card_only"}{"outcome":"card_only"}`, "invalid request body"},
		{"empty object", `{}`, "at least one of"},
		{"all null", `{"outcome":null,"progress":null}`, "at least one of"},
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
