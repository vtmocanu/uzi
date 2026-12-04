package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4540 M2 m2: the recipient side of an organization-funded definition, through the REAL router and the
// production transaction begin (h.pool, no secretBeginTx hook). Skipped unless UZI_TEST_DATABASE_URL points at
// a throwaway Postgres (./e2e/run-store-it.sh).

const claudeSourcePath = "/api/me/providers/claude-source"

// selectOp is the user's PUT claude-source of id over the cookie session.
func selectOp(t *testing.T, f providerFixture, id string) *httptest.ResponseRecorder {
	t.Helper()
	return cookieReq(t, f.router, http.MethodPut, claudeSourcePath, f.jwt, `{"provider_id":"`+id+`"}`)
}

// selection reads the user's Claude source straight from the users row ("" when none).
func (s *opFx) selection(t *testing.T, user uuid.UUID) string {
	t.Helper()
	var got *string
	if err := s.f.pool.QueryRow(context.Background(), `SELECT claude_provider_id::text FROM users WHERE id = $1`, user).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return ""
	}
	return *got
}

func (s *opFx) revokeGrant(t *testing.T, id string, user uuid.UUID) {
	t.Helper()
	if rec := s.adminDo(t, http.MethodDelete, grantsPath(id, user.String()), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke grant = %d %s", rec.Code, rec.Body.String())
	}
}

func (s *opFx) setAllUsers(t *testing.T, id string, on bool) {
	t.Helper()
	body := `{"enabled":false}`
	if on {
		body = `{"enabled":true}`
	}
	if rec := s.adminDo(t, http.MethodPut, opPath(id, "all-users"), body); rec.Code != http.StatusNoContent {
		t.Fatalf("all-users %v = %d %s", on, rec.Code, rec.Body.String())
	}
}

// requireProductionBegin pins that the select route runs on h.pool, not on a test transaction hook.
func (s *opFx) requireProductionBegin(t *testing.T) {
	t.Helper()
	if s.f.h.secretBeginTx != nil || s.f.h.pool == nil {
		t.Fatal("this test must drive the production transaction begin (h.pool, no secretBeginTx)")
	}
}

// repeatableReadDefault swaps the handler's pool for one whose connections default to REPEATABLE READ, so a
// transaction that does not set its own isolation level starts a snapshot at its first statement. The
// handler's explicit READ COMMITTED begin is what the blocked-interleaving proofs below pin.
func (s *opFx) repeatableReadDefault(t *testing.T) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(context.Background(), `SHOW default_transaction_isolation`).Scan(&got); err != nil || got != "repeatable read" {
		t.Fatalf("pool default isolation = %q (%v), want repeatable read", got, err)
	}
	old := s.f.h.pool
	s.f.h.pool = pool
	t.Cleanup(func() { s.f.h.pool = old; pool.Close() })
}

// holdRevoke opens a transaction that does exactly what the admin named-grant DELETE does: it locks the
// definition row FOR NO KEY UPDATE and deletes the grant, without updating the definition row. It stays open
// until the returned finish is called (commit true commits the revoke).
func (s *opFx) holdRevoke(t *testing.T, id string, user uuid.UUID) (finish func(commit bool)) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.f.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	q := store.New(tx)
	pid := uuid.MustParse(id)
	if _, err := q.LockSharedModelProviderForEdit(ctx, pid); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock the definition: %v", err)
	}
	if n, err := q.DeleteModelProviderGrant(ctx, store.DeleteModelProviderGrantParams{ProviderID: pid, UserID: user}); err != nil || n != 1 {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete the grant: %d rows, %v", n, err)
	}
	var once sync.Once
	finish = func(commit bool) {
		once.Do(func() {
			if commit {
				if err := tx.Commit(ctx); err != nil {
					t.Errorf("commit the revoke: %v", err)
				}
				return
			}
			_ = tx.Rollback(ctx)
		})
	}
	t.Cleanup(func() { finish(false) })
	return finish
}

// personalSelection gives the user a personal provider with a key and selects it, and returns its id.
func personalSelection(t *testing.T, s *opFx, f providerFixture) string {
	t.Helper()
	p := f.create(t, s.personalBody("mine-"+uuid.NewString()[:6]))
	f.setKey(t, p.ID)
	if code, _, body := f.putSource(t, false, `{"provider_id":"`+p.ID+`"}`); code != http.StatusOK {
		t.Fatalf("select personal = %d %s", code, body)
	}
	return p.ID
}

// TestRecipientSelectGrantedAndUngrantedLiveDB: through the production begin, a named grant and the all-users
// switch each let a recipient select the definition; an ungranted caller gets the opaque unknown-id 404 and
// keeps the selection it had.
func TestRecipientSelectGrantedAndUngrantedLiveDB(t *testing.T) {
	s := newOpFx(t)
	s.requireProductionBegin(t)
	id := s.op.ID
	s.mustPutOrgKey(t, id, orgKeyFixture())
	s.mustGrant(t, id, s.b.user)

	if rec := selectOp(t, s.b, id); rec.Code != http.StatusOK {
		t.Fatalf("granted select = %d %s", rec.Code, rec.Body.String())
	}
	if got := s.selection(t, s.b.user); got != id {
		t.Fatalf("granted selection = %q, want %s", got, id)
	}

	prev := personalSelection(t, s, s.c)
	unknown := selectOp(t, s.c, uuid.NewString())
	denied := selectOp(t, s.c, id)
	if unknown.Code != http.StatusNotFound || denied.Code != http.StatusNotFound || denied.Body.String() != unknown.Body.String() {
		t.Fatalf("ungranted select = %d %s, want the unknown-id 404 (%d %s)", denied.Code, denied.Body.String(), unknown.Code, unknown.Body.String())
	}
	if got := s.selection(t, s.c.user); got != prev {
		t.Fatalf("an ungranted select moved the selection to %q, want %s", got, prev)
	}

	// All-users admits the same caller; turning it off leaves the selection as it was.
	s.setAllUsers(t, id, true)
	if rec := selectOp(t, s.c, id); rec.Code != http.StatusOK {
		t.Fatalf("all-users select = %d %s", rec.Code, rec.Body.String())
	}
	s.setAllUsers(t, id, false)
	if got := s.selection(t, s.c.user); got != id {
		t.Fatalf("turning all-users off changed the selection to %q", got)
	}
}

// TestRecipientSelectResolverRefusesUnusableLiveDB: the post-update resolver readback refuses a keyless, a
// disabled-key and a retired granted definition with 409, and the selection the caller had survives.
func TestRecipientSelectResolverRefusesUnusableLiveDB(t *testing.T) {
	s := newOpFx(t)
	s.requireProductionBegin(t)
	id := s.op.ID
	s.mustGrant(t, id, s.b.user)
	prev := personalSelection(t, s, s.b)

	check := func(label, wantText string) {
		t.Helper()
		rec := selectOp(t, s.b, id)
		if rec.Code != http.StatusConflict || providerReason(t, rec) != "provider_source_unusable" || !strings.Contains(rec.Body.String(), wantText) {
			t.Fatalf("%s: select = %d %s, want 409 provider_source_unusable naming %q", label, rec.Code, rec.Body.String(), wantText)
		}
		if got := s.selection(t, s.b.user); got != prev {
			t.Fatalf("%s: the refused select left %q, want the old selection %s", label, got, prev)
		}
	}
	check("keyless", "it has no key")
	s.mustPutOrgKey(t, id, orgKeyFixture())
	if rec := s.adminDo(t, http.MethodPatch, opPath(id, "key", "enabled"), `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable org key = %d %s", rec.Code, rec.Body.String())
	}
	check("disabled key", "its key is disabled")
	if rec := s.adminDo(t, http.MethodPatch, opPath(id, "key", "enabled"), `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("enable org key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminDo(t, http.MethodPost, opPath(id, "retire"), ""); rec.Code != http.StatusOK {
		t.Fatalf("retire = %d %s", rec.Code, rec.Body.String())
	}
	check("retired", "the provider is retired")
}

// TestRecipientProviderDTOShapeLiveDB: the recipient list and get project the credential mode and the custody
// status only (has_key, key_enabled), never a custody identifier, revision or material, and an ungranted caller
// sees neither a list row nor a get.
func TestRecipientProviderDTOShapeLiveDB(t *testing.T) {
	s := newOpFx(t)
	id := s.op.ID
	s.mustGrant(t, id, s.b.user)

	read := func(f providerFixture) (apitypes.ProviderDTO, string) {
		t.Helper()
		rec := cookieReq(t, f.router, http.MethodGet, "/api/me/providers/"+id, f.jwt, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
		}
		var env providerEnvelope
		if err := strictUnmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("get body is not the provider DTO shape: %v: %s", err, rec.Body.String())
		}
		return env.Provider, rec.Body.String()
	}
	list := func(f providerFixture) (*apitypes.ProviderDTO, string) {
		t.Helper()
		rec := cookieReq(t, f.router, http.MethodGet, "/api/me/providers", f.jwt, "")
		var env apitypes.ProviderListDTO
		if rec.Code != http.StatusOK || strictUnmarshal(rec.Body.Bytes(), &env) != nil {
			t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
		}
		for i := range env.Providers {
			if env.Providers[i].ID == id {
				return &env.Providers[i], rec.Body.String()
			}
		}
		return nil, rec.Body.String()
	}
	wantStatus := func(label string, hasKey, enabled bool, retired bool) {
		t.Helper()
		keyID, _, _, _ := s.custody(t, id)
		secrets := []string{"key_rev", "set_by", "ciphertext", "operator_key", "operator_all_users", "named_grant", keyID.String()}
		for _, view := range []string{"get", "list"} {
			var dto apitypes.ProviderDTO
			var raw string
			if view == "get" {
				dto, raw = read(s.b)
			} else {
				p, body := list(s.b)
				if p == nil {
					t.Fatalf("%s: the granted recipient's list lacks the definition: %s", label, body)
				}
				dto, raw = *p, body
			}
			if dto.CredentialMode == nil || *dto.CredentialMode != "operator_key" || dto.HasKey != hasKey || dto.KeyEnabled != enabled || dto.Retired != retired || dto.Probe != nil {
				t.Fatalf("%s %s: dto = %+v, want credential_mode operator_key has_key=%v key_enabled=%v retired=%v and no probe", label, view, dto, hasKey, enabled, retired)
			}
			for _, bad := range secrets {
				if keyID == uuid.Nil && bad == keyID.String() {
					continue
				}
				// "operator_key" is the credential_mode value itself: only the exact field value may name it.
				probe := strings.ReplaceAll(raw, `"credential_mode":"operator_key"`, "")
				if strings.Contains(probe, bad) {
					t.Errorf("%s %s: the response carries %q: %s", label, view, bad, raw)
				}
			}
		}
	}
	wantStatus("keyless", false, false, false)
	s.mustPutOrgKey(t, id, orgKeyFixture())
	wantStatus("present", true, true, false)
	if rec := s.adminDo(t, http.MethodPatch, opPath(id, "key", "enabled"), `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d", rec.Code)
	}
	wantStatus("disabled", true, false, false)
	if rec := s.adminDo(t, http.MethodPost, opPath(id, "retire"), ""); rec.Code != http.StatusOK {
		t.Fatalf("retire = %d", rec.Code)
	}
	wantStatus("retired", true, false, true)

	// An ungranted caller: no list row, and a get that is the unknown-id 404.
	if p, body := list(s.c); p != nil {
		t.Fatalf("an ungranted list carries the definition: %s", body)
	}
	unknown := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+uuid.NewString(), s.c.jwt, "")
	denied := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id, s.c.jwt, "")
	if denied.Code != http.StatusNotFound || denied.Body.String() != unknown.Body.String() {
		t.Fatalf("ungranted get = %d %s, want the unknown-id 404 %s", denied.Code, denied.Body.String(), unknown.Body.String())
	}
}

// TestRecipientKeyAndTestRoutesLiveDB: for each of key PUT, key DELETE, key enable/disable and user Test, a
// granted caller gets the managed-key 409 (no gateway request, no personal key attached) and an ungranted or
// revoked caller gets the byte-identical 404 an unknown id gets. After every route the organization key's
// custody row (id, key_rev, enablement) is still the one the seed wrote.
func TestRecipientKeyAndTestRoutesLiveDB(t *testing.T) {
	s := newOpFx(t)
	id := s.op.ID
	s.mustPutOrgKey(t, id, orgKeyFixture())
	// The custody row as the seed left it: no user route below may replace, re-enable or disable it. A
	// replace keeps the row id and the enablement and draws a new key_rev, so key_rev is what sees it.
	type custodyRow struct {
		present, disabled bool
		keyID             string
		keyRev            int64
	}
	readCustody := func() custodyRow {
		t.Helper()
		keyID, keyRev, disabled, present := s.custody(t, id)
		return custodyRow{present: present, disabled: disabled, keyID: keyID.String(), keyRev: keyRev}
	}
	custodySeeded := readCustody()
	if !custodySeeded.present || custodySeeded.disabled {
		t.Fatalf("custody after the seed = %+v, want a present, enabled row", custodySeeded)
	}
	s.mustGrant(t, id, s.b.user)
	routes := []struct{ method, suffix, body string }{
		{http.MethodPut, "/key", `{"key":"` + orgKeyFixture() + `"}`},
		{http.MethodDelete, "/key", ""},
		{http.MethodPatch, "/key/enabled", `{"enabled":false}`},
		{http.MethodPost, "/test", ""},
	}
	prev := custodySeeded
	for _, r := range routes {
		t.Run(r.method+" "+r.suffix, func(t *testing.T) {
			rec := cookieReq(t, s.b.router, r.method, "/api/me/providers/"+id+r.suffix, s.b.jwt, r.body)
			if rec.Code != http.StatusConflict || providerReason(t, rec) != "provider_key_managed_by_organization" {
				t.Fatalf("granted = %d %s, want 409 provider_key_managed_by_organization", rec.Code, rec.Body.String())
			}
			unknown := cookieReq(t, s.c.router, r.method, "/api/me/providers/"+uuid.NewString()+r.suffix, s.c.jwt, r.body)
			ungranted := cookieReq(t, s.c.router, r.method, "/api/me/providers/"+id+r.suffix, s.c.jwt, r.body)
			if unknown.Code != http.StatusNotFound || ungranted.Code != http.StatusNotFound || ungranted.Body.String() != unknown.Body.String() {
				t.Fatalf("ungranted = %d %s, want the unknown-id 404 %d %s", ungranted.Code, ungranted.Body.String(), unknown.Code, unknown.Body.String())
			}
			// A revoked caller: granted, then revoked, reads the same 404.
			s.mustGrant(t, id, s.c.user)
			if rec := cookieReq(t, s.c.router, r.method, "/api/me/providers/"+id+r.suffix, s.c.jwt, r.body); rec.Code != http.StatusConflict {
				t.Fatalf("granted c = %d %s, want 409", rec.Code, rec.Body.String())
			}
			s.revokeGrant(t, id, s.c.user)
			revokedRec := cookieReq(t, s.c.router, r.method, "/api/me/providers/"+id+r.suffix, s.c.jwt, r.body)
			if revokedRec.Code != http.StatusNotFound || revokedRec.Body.String() != unknown.Body.String() {
				t.Fatalf("revoked = %d %s, want the unknown-id 404 %s", revokedRec.Code, revokedRec.Body.String(), unknown.Body.String())
			}
		})
		// On the parent goroutine, after the subtest returned (even through t.Fatalf), so custody's t.Fatalf
		// runs on the goroutine of its t. Every route is held to the seeded row; prev only says whether this
		// route or an earlier one moved it.
		after := readCustody()
		if after != custodySeeded {
			t.Errorf("after %s %s the custody row = %+v, want the seeded %+v (before this route: %+v)", r.method, r.suffix, after, custodySeeded, prev)
		}
		prev = after
	}
	if n := len(s.gw.seenAuth()); n != 0 {
		t.Errorf("the gateway saw %d request(s) from a user route", n)
	}
	if n := countRows(t, s.sharedFx, `SELECT count(*) FROM user_secrets WHERE provider_id = $1`, id); n != 0 {
		t.Errorf("a user route attached %d key(s) to the organization-funded definition", n)
	}
}

// TestRecipientRevocationKeepsSelectionLiveDB: revoking keeps the users-row selection; the resolver reads it as
// not_granted with nothing else; the definition vanishes from the owner's list and get; admin delete stays
// refused while the revoked user selects it and succeeds once the user clears it; a later re-grant restores
// usability without any change to the selection.
func TestRecipientRevocationKeepsSelectionLiveDB(t *testing.T) {
	s := newOpFx(t)
	s.requireProductionBegin(t)
	id := s.op.ID
	s.mustPutOrgKey(t, id, orgKeyFixture())
	s.mustGrant(t, id, s.b.user)
	if rec := selectOp(t, s.b, id); rec.Code != http.StatusOK {
		t.Fatalf("select = %d %s", rec.Code, rec.Body.String())
	}
	allow := s.f.h.cfg.ProviderBaseURLAllowed
	if res, err := workersvc.ResolveProviderSource(context.Background(), s.f.h.q, s.b.user, "claude", allow); err != nil || res.State != workersvc.ProviderSourceUsable || !res.Source.Operator {
		t.Fatalf("granted resolver = %+v (%v), want a usable operator source", res, err)
	}

	s.revokeGrant(t, id, s.b.user)
	if got := s.selection(t, s.b.user); got != id {
		t.Fatalf("revoking cleared the selection: %q", got)
	}
	res, err := workersvc.ResolveProviderSource(context.Background(), s.f.h.q, s.b.user, "claude", allow)
	if err != nil || res.State != workersvc.ProviderSourceUnusable || res.Reason != workersvc.SourceUnusableNotGranted {
		t.Fatalf("revoked resolver = %+v (%v), want unusable not_granted", res, err)
	}
	if res.Source.BaseURL != "" || res.Source.AuthStyle != "" || len(res.Source.ModelMap) != 0 || res.Source.Operator {
		t.Fatalf("a denied resolver carries source facts: %+v", res.Source)
	}
	rec := cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers/"+id, s.b.jwt, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked get = %d, want 404", rec.Code)
	}

	del := func() *httptest.ResponseRecorder {
		return cookieReq(t, s.f.router, http.MethodDelete, adminProvidersPath+"/"+id, s.admin.jwt, "")
	}
	if rec := del(); rec.Code != http.StatusConflict || providerReason(t, rec) != "provider_in_use_as_source" {
		t.Fatalf("admin delete while a revoked user selects it = %d %s, want 409 provider_in_use_as_source", rec.Code, rec.Body.String())
	}

	// A re-grant restores usability with the selection untouched.
	s.mustGrant(t, id, s.b.user)
	if res, err := workersvc.ResolveProviderSource(context.Background(), s.f.h.q, s.b.user, "claude", allow); err != nil || res.State != workersvc.ProviderSourceUsable {
		t.Fatalf("re-granted resolver = %+v (%v), want usable", res, err)
	}
	s.revokeGrant(t, id, s.b.user)
	if code, _, body := s.b.putSource(t, false, `{"provider_id":null}`); code != http.StatusOK {
		t.Fatalf("a revoked user clearing the source = %d %s", code, body)
	}
	if rec := del(); rec.Code != http.StatusOK {
		t.Fatalf("admin delete after the clear = %d %s", rec.Code, rec.Body.String())
	}
}

// TestRecipientRunProviderNamesLiveDB: ListRunProviderNames returns an operator-bound run's current name to its
// owner only while the owner is currently granted (named or all-users); a revoked owner gets no row, old or new
// name; a granted owner sees the current name.
func TestRecipientRunProviderNamesLiveDB(t *testing.T) {
	s := newOpFx(t)
	id := uuid.MustParse(s.op.ID)
	ctx := context.Background()
	run := uuid.New()
	// The run binds the definition by id: ListRunProviderNames joins on model_provider_id only.
	if _, err := s.f.pool.Exec(ctx, `INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, status,
		model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
		VALUES ($1, $2, 'chat', 'hi', 'hi', 'hi', 'chat', 'claude', 'completed', $3, 1, 'user_key', $4, 1)`, run, s.b.user, id, uuid.New()); err != nil {
		t.Fatal(err)
	}
	names := func() map[uuid.UUID]string {
		t.Helper()
		rows, err := s.f.h.q.ListRunProviderNames(ctx, []uuid.UUID{run})
		if err != nil {
			t.Fatal(err)
		}
		out := map[uuid.UUID]string{}
		for _, r := range rows {
			out[r.RunID] = r.Name
		}
		return out
	}
	if got := names(); len(got) != 0 {
		t.Fatalf("an ungranted owner sees names %v", got)
	}
	s.mustGrant(t, s.op.ID, s.b.user)
	if got := names(); got[run] != s.op.Name {
		t.Fatalf("a granted owner sees %v, want %q", got, s.op.Name)
	}
	s.revokeGrant(t, s.op.ID, s.b.user)
	if _, err := s.f.pool.Exec(ctx, `UPDATE model_providers SET name = $2 WHERE id = $1`, id, "renamed-"+uuid.NewString()[:6]); err != nil {
		t.Fatal(err)
	}
	if got := names(); len(got) != 0 {
		t.Fatalf("a revoked owner sees names %v after a rename, want none", got)
	}
	s.setAllUsers(t, s.op.ID, true)
	if got := names(); len(got) != 1 {
		t.Fatalf("an all-users owner sees %v, want the current name", got)
	}
	var cur string
	if err := s.f.pool.QueryRow(ctx, `SELECT name FROM model_providers WHERE id = $1`, id).Scan(&cur); err != nil {
		t.Fatal(err)
	}
	if got := names(); got[run] != cur {
		t.Fatalf("names = %v, want the current name %q", got, cur)
	}
}

// TestRecipientSelectConcurrentRevokeLiveDB: a select and a revoke race in both orders. Either the select
// committed first (the selection stands and the resolver then reads not_granted) or the select was refused with
// the opaque 404 and the selection never moved.
func TestRecipientSelectConcurrentRevokeLiveDB(t *testing.T) {
	s := newOpFx(t)
	s.requireProductionBegin(t)
	id := s.op.ID
	s.mustPutOrgKey(t, id, orgKeyFixture())
	for i := 0; i < 8; i++ {
		s.mustGrant(t, id, s.b.user)
		if code, _, body := s.b.putSource(t, false, `{"provider_id":null}`); code != http.StatusOK {
			t.Fatalf("clear = %d %s", code, body)
		}
		selReq := cookieReqPrepared(t, s.b.router, http.MethodPut, claudeSourcePath, s.b.jwt, `{"provider_id":"`+id+`"}`)
		revReq := cookieReqPrepared(t, s.f.router, http.MethodDelete, grantsPath(id, s.b.user.String()), s.admin.jwt, "")
		first, second := selReq, revReq
		if i%2 == 1 {
			first, second = revReq, selReq
		}
		a, b := blockedRequest(first), blockedRequest(second)
		ra, rb := awaitDone(t, a, "first"), awaitDone(t, b, "second")
		sel, rev := ra, rb
		if i%2 == 1 {
			sel, rev = rb, ra
		}
		if rev.Code != http.StatusNoContent {
			t.Fatalf("iteration %d: revoke = %d %s", i, rev.Code, rev.Body.String())
		}
		switch sel.Code {
		case http.StatusOK:
			if got := s.selection(t, s.b.user); got != id {
				t.Fatalf("iteration %d: a 200 select left %q", i, got)
			}
			res, err := workersvc.ResolveProviderSource(context.Background(), s.f.h.q, s.b.user, "claude", s.f.h.cfg.ProviderBaseURLAllowed)
			if err != nil || res.Reason != workersvc.SourceUnusableNotGranted {
				t.Fatalf("iteration %d: resolver after the revoke = %+v (%v), want not_granted", i, res, err)
			}
		case http.StatusNotFound:
			if got := s.selection(t, s.b.user); got != "" {
				t.Fatalf("iteration %d: a refused select left %q", i, got)
			}
		default:
			t.Fatalf("iteration %d: select = %d %s, want 200 or the opaque 404", i, sel.Code, sel.Body.String())
		}
	}
}

// holdRevokeRecipients opens a transaction that does what the admin revoke-recipients route does: it locks the
// definition row, turns all-users off (updating the definition row) and deletes every named grant. It stays
// open until the returned finish is called.
func (s *opFx) holdRevokeRecipients(t *testing.T, id string) (finish func(commit bool)) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.f.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	q := store.New(tx)
	pid := uuid.MustParse(id)
	if _, err := q.LockSharedModelProviderForEdit(ctx, pid); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock the definition: %v", err)
	}
	if n, err := q.SetOperatorAllUsers(ctx, store.SetOperatorAllUsersParams{ID: pid, Enabled: false}); err != nil || n != 1 {
		_ = tx.Rollback(ctx)
		t.Fatalf("all-users off: %d rows, %v", n, err)
	}
	if _, err := q.DeleteAllModelProviderGrants(ctx, pid); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete all grants: %v", err)
	}
	var once sync.Once
	finish = func(commit bool) {
		once.Do(func() {
			if commit {
				if err := tx.Commit(ctx); err != nil {
					t.Errorf("commit the revoke: %v", err)
				}
				return
			}
			_ = tx.Rollback(ctx)
		})
	}
	t.Cleanup(func() { finish(false) })
	return finish
}

// TestRecipientSelectBlockedBehindRevokeRecipientsLiveDB: all-users is the user's only access, and the held
// transaction runs the revoke-recipients path (all-users off, which updates the definition row, and every grant
// deleted) while the select waits on its select lock. After the commit the select returns the unknown-id 404
// and the selection is unchanged.
func TestRecipientSelectBlockedBehindRevokeRecipientsLiveDB(t *testing.T) {
	s := newOpFx(t)
	s.requireProductionBegin(t)
	id := s.op.ID
	s.mustPutOrgKey(t, id, orgKeyFixture())
	s.setAllUsers(t, id, true)
	prev := personalSelection(t, s, s.b)
	unknown := selectOp(t, s.c, uuid.NewString())
	s.repeatableReadDefault(t)

	finish := s.holdRevokeRecipients(t, id)
	done := blockedRequest(cookieReqPrepared(t, s.b.router, http.MethodPut, claudeSourcePath, s.b.jwt, `{"provider_id":"`+id+`"}`))
	waitLockBlocked(t, s.f.pool, "LockProviderForSelect", 1)
	assertBlocked(t, done, "the select")
	finish(true)
	rec := awaitDone(t, done, "the select")
	if rec.Code != http.StatusNotFound || rec.Body.String() != unknown.Body.String() {
		t.Fatalf("select behind a committed revoke-recipients = %d %s, want the unknown-id 404 %s", rec.Code, rec.Body.String(), unknown.Body.String())
	}
	if got := s.selection(t, s.b.user); got != prev {
		t.Fatalf("the refused select moved the selection to %q, want %s", got, prev)
	}
}

// TestRecipientSelectBlockedBehindRevokeLiveDB is the blocked interleaving under a REPEATABLE READ database
// default. A transaction doing what the admin named-grant DELETE does holds the definition row (FOR NO KEY
// UPDATE) without updating it; the select waits on its select lock (observed in pg_stat_activity); the revoke
// commits; the select returns the opaque 404 and the users row is unchanged. The control rolls the revoke back
// and the same select succeeds. After the wait, some post-lock statement re-reads the grant under READ
// COMMITTED (the select lock, the visibility re-read and SetUserProviderSource each carry it); the handler's
// explicit READ COMMITTED begin is what keeps a snapshot taken before the wait from still showing the grant.
func TestRecipientSelectBlockedBehindRevokeLiveDB(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := "revoke commits"
		if !commit {
			name = "control: revoke rolls back"
		}
		t.Run(name, func(t *testing.T) {
			s := newOpFx(t)
			s.requireProductionBegin(t)
			id := s.op.ID
			s.mustPutOrgKey(t, id, orgKeyFixture())
			s.mustGrant(t, id, s.b.user)
			prev := personalSelection(t, s, s.b)
			unknown := selectOp(t, s.c, uuid.NewString())
			s.repeatableReadDefault(t)

			finish := s.holdRevoke(t, id, s.b.user)
			done := blockedRequest(cookieReqPrepared(t, s.b.router, http.MethodPut, claudeSourcePath, s.b.jwt, `{"provider_id":"`+id+`"}`))
			waitLockBlocked(t, s.f.pool, "LockProviderForSelect", 1)
			assertBlocked(t, done, "the select")
			finish(commit)
			rec := awaitDone(t, done, "the select")
			if !commit {
				if rec.Code != http.StatusOK || s.selection(t, s.b.user) != id {
					t.Fatalf("control select = %d %s (selection %q), want 200", rec.Code, rec.Body.String(), s.selection(t, s.b.user))
				}
				return
			}
			if rec.Code != http.StatusNotFound || rec.Body.String() != unknown.Body.String() {
				t.Fatalf("select behind a committed revoke = %d %s, want the unknown-id 404 %s", rec.Code, rec.Body.String(), unknown.Body.String())
			}
			if got := s.selection(t, s.b.user); got != prev {
				t.Fatalf("the refused select moved the selection to %q, want %s", got, prev)
			}
		})
	}
}

// TestSchedulePreviewNotGrantedLiveDB: a selected organization-funded definition the owner is not granted
// previews as provider_source_unusable with detail not_granted, and the response carries no URL, auth style,
// model map or provider name. A stored credential override on such an owner is still refused
// (credential_override_provider_source), so not_granted never reads as no source.
func TestSchedulePreviewNotGrantedLiveDB(t *testing.T) {
	f := newEffFix(t, nil)
	f.anthropic()
	op := seedOperatorDefinition(t, f.pool, f.h.q, newHandlerTestBox(t), effProviderBase)
	forceOperatorSource(t, f.pool, f.user, op)
	for _, body := range []string{`{"target":"sweep"}`, `{"target":"prompt","harness":"claude"}`} {
		dto, raw := f.schedulePreview(body)
		wantNotGrantedPreview(t, dto, raw)
	}
	id := f.insertSweep("", "", false, "", nil)
	dto, raw := f.schedulePreview(`{"schedule_id":"` + id + `"}`)
	wantNotGrantedPreview(t, dto, raw)
	for _, leak := range []string{"gw.example.com", effProviderBase, "bearer", "corp-opus", "corp-sonnet", "corp-haiku", "operator-", op.String()} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the denied preview carries %q: %s", leak, raw)
		}
	}
	// The stored-override check (credential_override.go) still refuses on the denied selection: not_granted
	// reads as a selected provider, never as no source. (The schedule preview of an override over ANY unusable
	// source answers 500 today, independent of this change, so the check is pinned at the service.)
	err := f.h.wsvc.CheckStoredCredentialOverrideEnabled(f.ctx, f.user, &workersvc.CredentialOverride{Mode: workersvc.CredentialOverrideModeAuto})
	if !errors.Is(err, workersvc.ErrCredentialOverrideProviderSource) {
		t.Fatalf("stored override over a denied selection = %v, want ErrCredentialOverrideProviderSource", err)
	}
}

func wantNotGrantedPreview(t *testing.T, dto apitypes.ScheduleSettingsPreviewDTO, body []byte) {
	t.Helper()
	if strs(dto.Refusal) != "provider_source_unusable" || strs(dto.RefusalDetail) != "not_granted" ||
		dto.WorkerModel != nil || dto.WorkerEffort != nil || dto.Credential != nil || dto.Subagents != nil || len(dto.Alternatives) != 0 {
		t.Fatalf("preview = %s, want only the refusal provider_source_unusable with detail not_granted", body)
	}
}

// TestSelectionScopePairMismatchIsUnconstructibleLiveDB: the resolver binds the selection's scope pair
// (p.scope_owner_id = u.claude_provider_scope_id, pinned in the classifier's exact text), and the users
// composite foreign key plus the NULL-together check make a mismatched pair unwritable, so the bind is
// defence in depth and cannot change behaviour on valid data.
func TestSelectionScopePairMismatchIsUnconstructibleLiveDB(t *testing.T) {
	s := newOpFx(t)
	id := s.op.ID
	for _, set := range []string{
		`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = id WHERE id = $1`, // wrong scope (the user's, not the shared one)
		`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = NULL WHERE id = $1`,
	} {
		if _, err := s.f.pool.Exec(context.Background(), set, s.b.user, id); err == nil {
			t.Errorf("%q succeeded; a mismatched scope pair must be refused by the schema", set)
		}
	}
	if got := s.selection(t, s.b.user); got != "" {
		t.Fatalf("a refused write left the selection %q", got)
	}
}
