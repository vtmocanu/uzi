package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// R16: a write to a user's Slack link tells the Slack App Home, after the write, which Slack ids it
// may have moved between and whose link it was.

// linkHookCall is one call of the link-changed hook.
type linkHookCall struct {
	ids   []string
	owner uuid.UUID
}

func (c linkHookCall) String() string { return fmt.Sprintf("ids=%q owner=%s", c.ids, c.owner) }

type linkHookRecorder struct{ calls []linkHookCall }

func (r *linkHookRecorder) hook(ids []string, owner uuid.UUID) {
	r.calls = append(r.calls, linkHookCall{ids: slices.Clone(ids), owner: owner})
}

// slackHookDB is the override fake plus a count of the fresh link reads (GetUserSlackLink) and the
// ability to fail that read.
type slackHookDB struct {
	*fakeSlackDB
	linkReads   int
	linkReadErr error
}

func (d *slackHookDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "-- name: GetUserSlackLink ") {
		d.linkReads++
		if d.linkReadErr != nil {
			return fakeSlackRow{err: d.linkReadErr}
		}
	}
	return d.fakeSlackDB.QueryRow(ctx, sql, args...)
}

func slackUser(resolved string) store.User {
	u := store.User{ID: uuid.New(), Email: "member@uzi.local", IsActive: true}
	if resolved != "" {
		u.SlackResolvedID = pgtype.Text{String: resolved, Valid: true}
	}
	return u
}

func putOverride(h *Handler, user store.User, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/api/me/slack/override", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.PutMySlackOverride(rec, req.WithContext(mw.ContextWithUser(req.Context(), user)))
	return rec
}

func TestPutMySlackOverrideCallsLinkChangedHook(t *testing.T) {
	const (
		set   = `{"member_id":"UNEW1"}`
		clear = `{"member_id":null}`
	)
	cases := []struct {
		name string
		// userResolved is the resolved id on the authenticated user row (read when the request
		// began); freshResolved the one on the fresh read just before the write.
		userResolved, freshResolved string
		linkReadErr                 error
		body                        string
		overrideErr                 error
		wantStatus                  int
		wantIDs                     []string
	}{
		{name: "success sends both prior ids and the new one", userResolved: "UOLD1", freshResolved: "UMID1", body: set,
			wantStatus: http.StatusOK, wantIDs: []string{"UOLD1", "UMID1", "UNEW1"}},
		{name: "success de-duplicates", userResolved: "UNEW1", freshResolved: "UNEW1", body: set,
			wantStatus: http.StatusOK, wantIDs: []string{"UNEW1"}},
		{name: "success drops blanks (first link)", userResolved: "", freshResolved: "", body: set,
			wantStatus: http.StatusOK, wantIDs: []string{"UNEW1"}},
		{name: "clearing reports only the prior ids", userResolved: "UOLD1", freshResolved: "UOLD1", body: clear,
			wantStatus: http.StatusOK, wantIDs: []string{"UOLD1"}},
		{name: "failed fresh read still reports the user row's id and the new one", userResolved: "UOLD1", linkReadErr: errors.New("read failed"), body: set,
			wantStatus: http.StatusOK, wantIDs: []string{"UOLD1", "UNEW1"}},
		{name: "other store error may be a lost reply: prior ids and the requested one", userResolved: "UOLD1", freshResolved: "UMID1", body: set,
			overrideErr: errors.New("connection reset"), wantStatus: http.StatusInternalServerError, wantIDs: []string{"UOLD1", "UMID1", "UNEW1"}},
		{name: "other store error while clearing: prior ids only", userResolved: "UOLD1", freshResolved: "UOLD1", body: clear,
			overrideErr: errors.New("connection reset"), wantStatus: http.StatusInternalServerError, wantIDs: []string{"UOLD1"}},
		{name: "unique violation changed nothing: no call", userResolved: "UOLD1", freshResolved: "UMID1", body: set,
			overrideErr: &pgconn.PgError{Code: "23505"}, wantStatus: http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &slackHookDB{
				fakeSlackDB: &fakeSlackDB{resolved: pgtype.Text{String: tc.freshResolved, Valid: tc.freshResolved != ""}, overrideErr: tc.overrideErr},
				linkReadErr: tc.linkReadErr,
			}
			rec := &linkHookRecorder{}
			h := &Handler{q: store.New(db)}
			h.SetSlackLinkChangedHook(rec.hook)
			user := slackUser(tc.userResolved)

			if got := putOverride(h, user, tc.body); got.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", got.Code, tc.wantStatus, got.Body)
			}
			if tc.wantIDs == nil {
				if len(rec.calls) != 0 {
					t.Fatalf("hook called %d time(s) (%+v), want none", len(rec.calls), rec.calls)
				}
				return
			}
			if len(rec.calls) != 1 {
				t.Fatalf("hook called %d time(s), want exactly once: %+v", len(rec.calls), rec.calls)
			}
			if got := rec.calls[0]; got.owner != user.ID || !slices.Equal(got.ids, tc.wantIDs) {
				t.Fatalf("hook = (ids %q, owner %v), want (ids %q, owner %v)", got.ids, got.owner, tc.wantIDs, user.ID)
			}
			if db.linkReads != 1 {
				t.Fatalf("fresh link reads = %d, want 1", db.linkReads)
			}
		})
	}
}

// With no hook wired the override reads and writes exactly what it always did: the fresh link read
// exists only for the hook.
func TestPutMySlackOverrideWithoutHookMakesNoLinkRead(t *testing.T) {
	db := &slackHookDB{fakeSlackDB: &fakeSlackDB{resolved: pgtype.Text{String: "UMID1", Valid: true}}}
	h := &Handler{q: store.New(db)}
	if rec := putOverride(h, slackUser("UOLD1"), `{"member_id":"UNEW1"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if db.linkReads != 0 {
		t.Fatalf("fresh link reads = %d, want 0 without a hook", db.linkReads)
	}
	if !db.member.Valid || db.member.String != "UNEW1" {
		t.Fatalf("override not stored: %+v", db.member)
	}
}

// A hook that panics is contained: the committed override still answers 200 with its body and still
// re-sends the confirmation DM.
func TestPutMySlackOverrideContainsPanickingHook(t *testing.T) {
	db := &slackHookDB{fakeSlackDB: &fakeSlackDB{}}
	linker := &fakeHandlerLinker{}
	h := &Handler{q: store.New(db), slackLinker: linker}
	called := 0
	h.SetSlackLinkChangedHook(func([]string, uuid.UUID) {
		called++
		panic("home publisher exploded")
	})
	rec := putOverride(h, slackUser("UOLD1"), `{"member_id":"UNEW1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if called != 1 {
		t.Fatalf("hook called %d time(s), want 1", called)
	}
	if got := decodeSlack(t, rec.Body.Bytes()); got.State != "pending" {
		t.Errorf("state after override = %q, want pending", got.State)
	}
	if !slices.Equal(linker.confirmCalls, []string{"UNEW1"}) {
		t.Errorf("confirmation DMs = %q, want one to UNEW1 after the contained panic", linker.confirmCalls)
	}
}

// The panic of a hook is logged without the owner id (an identifier) and with the panic value
// redacted: a hook that panics with a credential in its message must not write it to the log. The
// test swaps the default logger, so it must not run in parallel.
func TestPutMySlackOverrideLinkChangedHookPanicLogsNoOwnerIDAndRedactsTheValue(t *testing.T) {
	logs := captureSlog(t)
	token := "xox" + "b-" + "hometest" + "redactme0123456789"
	h := &Handler{q: store.New(&slackHookDB{fakeSlackDB: &fakeSlackDB{}}), slackLinker: &fakeHandlerLinker{}}
	var hookOwner uuid.UUID
	h.SetSlackLinkChangedHook(func(_ []string, owner uuid.UUID) {
		hookOwner = owner
		panic("home publisher exploded " + token)
	})
	user := slackUser("UOLD1")
	if rec := putOverride(h, user, `{"member_id":"UNEW1"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if hookOwner != user.ID {
		t.Fatalf("hook owner = %v, want %v", hookOwner, user.ID)
	}

	got := logs.String()
	if !strings.Contains(got, "slack link changed hook panicked") || !strings.Contains(got, "home publisher exploded") {
		t.Fatalf("the contained panic was not logged:\n%s", got)
	}
	for _, banned := range []string{token, user.ID.String()} {
		if strings.Contains(got, banned) {
			t.Errorf("the panic log carries %q:\n%s", banned, got)
		}
	}
}

// setActiveVaultStore is the slice of the vault's storage PatchUser reaches through
// Vault.SetUserActive: the lifecycle locks, the users-row write and the reset-link supersession.
// Anything else is a nil BrowserStore and panics, which no test here should reach.
type setActiveVaultStore struct {
	vault.BrowserStore
	user   store.User // the row SetUserActive returns
	setErr error
	writes []store.SetUserActiveParams
}

func (s *setActiveVaultStore) LockSecretMutation(context.Context, uuid.UUID) error { return nil }
func (s *setActiveVaultStore) LockVaultAuthState(context.Context, uuid.UUID) (store.LockVaultAuthStateRow, error) {
	return store.LockVaultAuthStateRow{VaultMode: store.VaultModeProtected}, nil
}
func (s *setActiveVaultStore) LockUserVault(context.Context, uuid.UUID) (store.UserVault, error) {
	return store.UserVault{}, pgx.ErrNoRows
}
func (s *setActiveVaultStore) SetUserActive(_ context.Context, arg store.SetUserActiveParams) (store.User, error) {
	s.writes = append(s.writes, arg)
	if s.setErr != nil {
		return store.User{}, s.setErr
	}
	u := s.user
	u.ID, u.IsActive = arg.ID, arg.IsActive
	return u, nil
}
func (s *setActiveVaultStore) SupersedeLiveResetLinksForUser(context.Context, store.SupersedeLiveResetLinksForUserParams) (int64, error) {
	return 0, nil
}

func newPatchUserHandler(t *testing.T, st *setActiveVaultStore) *Handler {
	t.Helper()
	h := &Handler{}
	h.SetVault(vault.New(newHandlerTestBox(t), st, func(ctx context.Context, fn func(context.Context, vault.Store) error) error {
		return fn(ctx, st)
	}))
	return h
}

func patchUser(h *Handler, actor store.User, target uuid.UUID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/admin/users/"+target.String(), strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", target.String())
	ctx := context.WithValue(mw.ContextWithUser(req.Context(), actor), chi.RouteCtxKey, rctx)
	rec := httptest.NewRecorder()
	h.PatchUser(rec, req.WithContext(ctx))
	return rec
}

func TestPatchUserCallsLinkChangedHook(t *testing.T) {
	actor := store.User{ID: uuid.New(), IsAdmin: true, IsActive: true}
	cases := []struct {
		name       string
		isActive   bool
		resolved   string
		setErr     error
		wantStatus int
		wantCalled bool
		wantIDs    []string
	}{
		{name: "deactivation reports the owner and the row's Slack id", isActive: false, resolved: "UMEMBER1",
			wantStatus: http.StatusOK, wantCalled: true, wantIDs: []string{"UMEMBER1"}},
		{name: "reactivation reports them too", isActive: true, resolved: "UMEMBER1",
			wantStatus: http.StatusOK, wantCalled: true, wantIDs: []string{"UMEMBER1"}},
		{name: "a user with no Slack id reports the owner alone", isActive: false, resolved: "",
			wantStatus: http.StatusOK, wantCalled: true},
		{name: "an unconfirmed failure reports the owner only", isActive: false, resolved: "UMEMBER1",
			setErr: errors.New("commit outcome unknown"), wantStatus: http.StatusServiceUnavailable, wantCalled: true},
		{name: "no such user changed nothing", isActive: false, resolved: "UMEMBER1",
			setErr: pgx.ErrNoRows, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := uuid.New()
			st := &setActiveVaultStore{setErr: tc.setErr}
			if tc.resolved != "" {
				st.user.SlackResolvedID = pgtype.Text{String: tc.resolved, Valid: true}
			}
			h := newPatchUserHandler(t, st)
			rec := &linkHookRecorder{}
			h.SetSlackLinkChangedHook(rec.hook)

			body := `{"is_active":true}`
			if !tc.isActive {
				body = `{"is_active":false}`
			}
			if got := patchUser(h, actor, target, body); got.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", got.Code, tc.wantStatus, got.Body)
			}
			if !tc.wantCalled {
				if len(rec.calls) != 0 {
					t.Fatalf("hook called %d time(s) (%+v), want none", len(rec.calls), rec.calls)
				}
				return
			}
			if len(rec.calls) != 1 {
				t.Fatalf("hook called %d time(s), want exactly once: %+v", len(rec.calls), rec.calls)
			}
			if got := rec.calls[0]; got.owner != target || !slices.Equal(got.ids, tc.wantIDs) {
				t.Fatalf("hook = (ids %q, owner %v), want (ids %q, owner %v)", got.ids, got.owner, tc.wantIDs, target)
			}
		})
	}
}

// An admin who tries to deactivate themselves is refused before any write, so the Home hears of
// nothing.
func TestPatchUserSelfDeactivationDoesNotCallHook(t *testing.T) {
	actor := store.User{ID: uuid.New(), IsAdmin: true, IsActive: true}
	st := &setActiveVaultStore{}
	h := newPatchUserHandler(t, st)
	rec := &linkHookRecorder{}
	h.SetSlackLinkChangedHook(rec.hook)
	if got := patchUser(h, actor, actor.ID, `{"is_active":false}`); got.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", got.Code, got.Body)
	}
	if len(rec.calls) != 0 || len(st.writes) != 0 {
		t.Fatalf("hook calls = %+v, writes = %+v, want neither", rec.calls, st.writes)
	}
}

// A hook that panics is contained on both PatchUser paths that call it: the account change was
// committed and the admin still gets its answer.
func TestPatchUserContainsPanickingHook(t *testing.T) {
	actor := store.User{ID: uuid.New(), IsAdmin: true, IsActive: true}
	for _, tc := range []struct {
		name       string
		setErr     error
		wantStatus int
	}{
		{"committed", nil, http.StatusOK},
		{"unconfirmed", errors.New("commit outcome unknown"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPatchUserHandler(t, &setActiveVaultStore{setErr: tc.setErr})
			called := 0
			h.SetSlackLinkChangedHook(func([]string, uuid.UUID) {
				called++
				panic("home publisher exploded")
			})
			rec := patchUser(h, actor, uuid.New(), `{"is_active":false}`)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if called != 1 {
				t.Fatalf("hook called %d time(s), want 1", called)
			}
			if tc.setErr == nil && !strings.Contains(rec.Body.String(), `"user"`) {
				t.Fatalf("body = %s, want the user", rec.Body)
			}
		})
	}
}
