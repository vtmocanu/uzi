package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #5028 M2: the recipient side of an organization-funded Codex definition, through the real router. M1 kept
// every recipient path closed (the readers carried a Claude-only engine term and both grant writers answered 409
// codex_operator_grants_unavailable); M2 lifts those, so a granted user lists, gets, selects and is named on runs
// for a Codex organization definition exactly as for a Claude one, and an ungranted user still sees an opaque
// 404 and no list row. The file keeps its M1 name; the tests no longer assert a fence. The seeding helpers write
// the grant forms directly, so a recipient test does not depend on the admin writers it is not testing.

// Seed each grant form directly so the recipient tests exercise a real grant: a named grant for user B alone
// (user C is then the ungranted control), and, as a separate case, all-users (every user is a recipient, user C
// included, so the ungranted assertions do not apply and run reports allUsers).
func withSeededCodexOperator(t *testing.T, run func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool)) {
	t.Helper()
	for _, mode := range []string{"namedGrant", "allUsers"} {
		t.Run(mode, func(t *testing.T) {
			s := newSharedFx(t, false)
			id := seedCodexOperator(t, s, s.base)
			s.mustPutOrgKey(t, id.String(), orgKeyFixture())
			if mode == "namedGrant" {
				cliMustExec(t, s.f.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, id, s.b.user)
			} else {
				cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = true WHERE id = $1`, id)
			}
			run(t, s, id, mode == "allUsers")
		})
	}
}

func seedCodexOperator(t *testing.T, s *sharedFx, base string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	s.cleanupShared(t, id.String())
	cliMustExec(t, s.f.pool, `INSERT INTO model_providers
		(id, name, engine, current_revision, credential_mode, scope_owner_id)
		VALUES ($1, $2, 'codex', 1, 'operator_key', $3)`, id, "codex-org-"+id.String()[:8], uuid.Nil)
	cliMustExec(t, s.f.pool, `INSERT INTO model_provider_revisions
		(provider_id, revision, engine, protocol, base_url, auth_style, model_map)
		VALUES ($1, 1, 'codex', 'openai_responses', $2, 'bearer', $3)`, id, base, codexDefaultMap)
	return id
}

// Use raw SQL outside the handler transaction. xmin also detects an all-users write to a row that was already
// enabled. A read-only recipient route must leave this snapshot unchanged.
func codexOperatorRecipientState(t *testing.T, s *sharedFx, id uuid.UUID) string {
	t.Helper()
	var snapshot string
	err := s.f.pool.QueryRow(context.Background(), `
		SELECT jsonb_build_array(
		    p.xmin::text, p.operator_all_users,
		    ARRAY(SELECT ARRAY[g.user_id::text, g.xmin::text] FROM model_provider_grants g
		        WHERE g.provider_id = p.id ORDER BY g.user_id),
		    u.claude_provider_id, u.claude_provider_scope_id, u.codex_provider_id, u.codex_provider_scope_id,
		    (SELECT count(*) FROM user_secrets WHERE provider_id = p.id)
		)::text
		FROM model_providers p CROSS JOIN users u WHERE p.id = $1 AND u.id = $2`, id, s.b.user).Scan(&snapshot)
	if err != nil {
		t.Fatalf("read recipient state: %v", err)
	}
	return snapshot
}

func assertCodexOperatorNoWrite(t *testing.T, s *sharedFx, id uuid.UUID, before string) {
	t.Helper()
	if got := codexOperatorRecipientState(t, s, id); got != before {
		t.Errorf("recipient state changed: before %s, after %s", before, got)
	}
}

func assertCodexOperatorOpaque404(t *testing.T, rec, unknown *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusNotFound || unknown.Code != http.StatusNotFound ||
		rec.Body.String() != unknown.Body.String() || providerReason(t, rec) != "" {
		t.Errorf("response = %d %s, want opaque 404 matching unknown response %d %s",
			rec.Code, rec.Body.String(), unknown.Code, unknown.Body.String())
	}
}

// codexSelection reads the user's Codex source straight from the users row ("" when none).
func codexSelection(t *testing.T, s *sharedFx, user uuid.UUID) string {
	t.Helper()
	var got *string
	if err := s.f.pool.QueryRow(context.Background(), `SELECT codex_provider_id::text FROM users WHERE id = $1`, user).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return ""
	}
	return *got
}

// TestCodexOperatorListVisibleProvidersRecipientLiveDB: a granted recipient's list carries the Codex
// organization definition with its credential mode and custody status only, next to the per-user-key control;
// with a named grant alone an ungranted user's list carries neither the row nor any custody fact, and with
// all-users on every user's list carries it.
func TestCodexOperatorListVisibleProvidersRecipientLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool) {
		control := s.createSharedCodex(t, "control-"+uuid.NewString()[:8])
		before := codexOperatorRecipientState(t, s, id)
		rec := cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers", s.b.jwt, "")
		var out apitypes.ProviderListDTO
		if err := strictUnmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil || !out.Enabled {
			t.Fatalf("provider list = %d %s, want enabled list", rec.Code, rec.Body.String())
		}
		i := slices.IndexFunc(out.Providers, func(p apitypes.ProviderDTO) bool { return p.ID == id.String() })
		if i < 0 {
			t.Fatalf("the granted recipient's list omitted the Codex organization definition: %s", rec.Body.String())
		}
		got := out.Providers[i]
		if got.Engine != "codex" || got.CredentialMode == nil || *got.CredentialMode != "operator_key" || !got.HasKey || !got.KeyEnabled ||
			got.Retired || got.Probe != nil || got.Protocol != "openai_responses" || got.AuthStyle != "bearer" {
			t.Errorf("organization definition DTO = %+v, want codex operator_key with the organization key present and enabled, no probe", got)
		}
		if !slices.ContainsFunc(out.Providers, func(p apitypes.ProviderDTO) bool { return p.ID == control.ID }) {
			t.Error("provider list omitted the per-user-key control")
		}
		for _, bad := range []string{"key_rev", "set_by", "ciphertext", "operator_all_users", "named_grant"} {
			if strings.Contains(rec.Body.String(), bad) {
				t.Errorf("the recipient list carries %q: %s", bad, rec.Body.String())
			}
		}
		assertCodexOperatorNoWrite(t, s, id, before)

		// User C: listed under all-users, never listed under a named grant for B.
		other := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers", s.c.jwt, "")
		var otherOut apitypes.ProviderListDTO
		if err := json.Unmarshal(other.Body.Bytes(), &otherOut); other.Code != http.StatusOK || err != nil {
			t.Fatalf("user C's list = %d %s", other.Code, other.Body.String())
		}
		listed := slices.ContainsFunc(otherOut.Providers, func(p apitypes.ProviderDTO) bool { return p.ID == id.String() })
		if listed != allUsers {
			t.Errorf("user C's list carries the Codex organization definition = %t, want %t (all-users %t)", listed, allUsers, allUsers)
		}
		if !allUsers && strings.Contains(other.Body.String(), "operator_key") {
			t.Errorf("an ungranted user's list names the organization mode: %s", other.Body.String())
		}
	})
}

// TestCodexOperatorGetVisibleProviderForUseRecipientLiveDB: a granted recipient gets the definition; with a
// named grant alone an ungranted user gets the byte-identical unknown-id 404, and with all-users on every user
// gets it.
func TestCodexOperatorGetVisibleProviderForUseRecipientLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool) {
		before := codexOperatorRecipientState(t, s, id)
		get := func(f providerFixture, id uuid.UUID) *httptest.ResponseRecorder {
			return cookieReq(t, f.router, http.MethodGet, "/api/me/providers/"+id.String(), f.jwt, "")
		}
		rec := get(s.b, id)
		var env providerEnvelope
		if err := strictUnmarshal(rec.Body.Bytes(), &env); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("granted get = %d %s, want the provider DTO", rec.Code, rec.Body.String())
		}
		if env.Provider.ID != id.String() || env.Provider.Engine != "codex" || env.Provider.CredentialMode == nil ||
			*env.Provider.CredentialMode != "operator_key" || !env.Provider.HasKey || !env.Provider.KeyEnabled {
			t.Errorf("granted get DTO = %+v, want the codex organization definition with its key present and enabled", env.Provider)
		}
		if allUsers {
			if other := get(s.c, id); other.Code != http.StatusOK {
				t.Errorf("an all-users recipient's get = %d %s, want 200", other.Code, other.Body.String())
			}
		} else {
			assertCodexOperatorOpaque404(t, get(s.c, id), get(s.c, uuid.New()))
		}
		assertCodexOperatorNoWrite(t, s, id, before)
	})
}

// TestCodexOperatorSelectRecipientLiveDB: the select lock admits a granted recipient (and only that caller),
// PUT /api/me/providers/codex-source selects the definition for the recipient and reads back through the Codex
// resolver as a usable organization source, with a named grant alone an ungranted caller gets the opaque 404 and
// keeps what it had, the other engine's route refuses the definition, and a revoke makes the resolver read
// not_granted with the selection kept.
func TestCodexOperatorSelectRecipientLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool) {
		ctx := context.Background()
		before := codexOperatorRecipientState(t, s, id)
		if _, err := s.f.h.q.LockProviderForSelect(ctx, store.LockProviderForSelectParams{ID: id, UserID: s.b.user}); err != nil {
			t.Errorf("LockProviderForSelect for the granted recipient = %v, want the row", err)
		}
		_, lockErr := s.f.h.q.LockProviderForSelect(ctx, store.LockProviderForSelectParams{ID: id, UserID: s.c.user})
		if allUsers != (lockErr == nil) || (lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows)) {
			t.Errorf("LockProviderForSelect for user C = %v, want a row under all-users and no row under a named grant for B (all-users %t)", lockErr, allUsers)
		}
		assertCodexOperatorNoWrite(t, s, id, before)

		selectSource := func(f providerFixture, id uuid.UUID) *httptest.ResponseRecorder {
			return cookieReq(t, f.router, http.MethodPut, "/api/me/providers/codex-source", f.jwt, `{"provider_id":"`+id.String()+`"}`)
		}
		if !allUsers {
			// The ungranted caller keeps the personal selection it had: a shared per-user-key Codex definition.
			personal := s.createSharedCodex(t, "mine-"+uuid.NewString()[:8])
			s.c.putKeyFor(t, personal.ID, testProviderKey)
			if code, _, body := s.c.putCodexSource(t, `{"provider_id":"`+personal.ID+`"}`); code != http.StatusOK {
				t.Fatalf("select the control source = %d %s", code, body)
			}
			assertCodexOperatorOpaque404(t, selectSource(s.c, id), selectSource(s.c, uuid.New()))
			if got := codexSelection(t, s, s.c.user); got != personal.ID {
				t.Errorf("an ungranted select moved the Codex selection to %q, want %s", got, personal.ID)
			}
		}

		// The other engine's route never takes a Codex definition.
		if code, _, body := s.b.putClaudeSourceCookie(t, `{"provider_id":"`+id.String()+`"}`); code != http.StatusNotFound {
			t.Errorf("the Codex organization definition on /claude-source = %d %s, want 404", code, body)
		}

		rec := selectSource(s.b, id)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), id.String()) {
			t.Fatalf("granted select = %d %s, want 200 naming the definition", rec.Code, rec.Body.String())
		}
		l := s.lanes(t, s.b.user)
		if !ptrIs(l.codex, id.String()) || !ptrIs(l.codexScope, sharedNilScope) || l.claude != nil {
			t.Fatalf("lanes after the select = %+v, want the Codex source set at the shared scope and no Claude source", l)
		}
		allow := s.f.h.cfg.ProviderBaseURLAllowed
		res, err := workersvc.ResolveProviderSource(ctx, s.f.h.q, s.b.user, "codex", allow)
		if err != nil || res.State != workersvc.ProviderSourceUsable || !res.Source.Operator || res.Source.Engine != "codex" || res.Source.ProviderID != id {
			t.Fatalf("granted Codex resolver = %+v (%v), want a usable organization source", res, err)
		}
		if res.Source.KeySecretID != uuid.Nil {
			t.Errorf("a Codex organization source resolved a personal key: %+v", res.Source)
		}

		// A revoke (the grant removed, or all-users turned off) keeps the selection and reads not_granted.
		cliMustExec(t, s.f.pool, `DELETE FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, id, s.b.user)
		cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = false WHERE id = $1`, id)
		if got := codexSelection(t, s, s.b.user); got != id.String() {
			t.Errorf("a revoke cleared the selection: %q", got)
		}
		res, err = workersvc.ResolveProviderSource(ctx, s.f.h.q, s.b.user, "codex", allow)
		if err != nil || res.State != workersvc.ProviderSourceUnusable || res.Reason != workersvc.SourceUnusableNotGranted || res.ProviderID != id {
			t.Fatalf("revoked Codex resolver = %+v (%v), want unusable not_granted for the selected definition", res, err)
		}
		if res.Source.BaseURL != "" || res.Source.AuthStyle != "" || len(res.Source.ModelMap) != 0 || res.Source.Operator {
			t.Errorf("a denied Codex resolver carries source facts: %+v", res.Source)
		}
	})
}

// TestCodexOperatorSelectRefusesUnusableLiveDB: a granted Codex organization definition that is keyless,
// key-disabled or retired is refused 409 provider_source_unusable naming the reason, and the selection the caller
// had survives (twin of TestRecipientSelectResolverRefusesUnusableLiveDB). A retired definition is judged
// retired, not not_granted, because the grant is still in force.
func TestCodexOperatorSelectRefusesUnusableLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	cliMustExec(t, s.f.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, id, s.b.user)
	personal := s.createSharedCodex(t, "mine-"+uuid.NewString()[:8])
	s.b.putKeyFor(t, personal.ID, testProviderKey)
	if code, _, body := s.b.putCodexSource(t, `{"provider_id":"`+personal.ID+`"}`); code != http.StatusOK {
		t.Fatalf("select the control source = %d %s", code, body)
	}

	check := func(label, wantText string) {
		t.Helper()
		code, reason, body := s.b.putCodexSource(t, `{"provider_id":"`+id.String()+`"}`)
		if code != http.StatusConflict || reason != "provider_source_unusable" || !strings.Contains(body, wantText) {
			t.Fatalf("%s: select = %d %s, want 409 provider_source_unusable naming %q", label, code, body, wantText)
		}
		if got := codexSelection(t, s, s.b.user); got != personal.ID {
			t.Fatalf("%s: the refused select left %q, want the old selection %s", label, got, personal.ID)
		}
	}
	check("keyless", "it has no key")
	s.mustPutOrgKey(t, id.String(), orgKeyFixture())
	if rec := s.adminDo(t, http.MethodPatch, opPath(id.String(), "key", "enabled"), `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable org key = %d %s", rec.Code, rec.Body.String())
	}
	check("disabled key", "its key is disabled")
	if rec := s.adminDo(t, http.MethodPatch, opPath(id.String(), "key", "enabled"), `{"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("enable org key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminDo(t, http.MethodPost, opPath(id.String(), "retire"), ""); rec.Code != http.StatusOK {
		t.Fatalf("retire = %d %s", rec.Code, rec.Body.String())
	}
	check("retired", "the provider is retired")
}

// TestCodexOperatorListRunProviderNamesRecipientLiveDB: an organization-bound Codex run is named to its owner
// while the owner is currently granted (named or all-users), and to nobody else, next to the per-user-key
// control: with a named grant for B alone the run of user C gets no name, with all-users on it does.
func TestCodexOperatorListRunProviderNamesRecipientLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool) {
		control := s.createSharedCodex(t, "control-"+uuid.NewString()[:8])
		def := s.adminGetID(t, id.String())
		repoB, repoC := cliSeedOwnedRepo(t, s.f.pool, s.b.user), cliSeedOwnedRepo(t, s.f.pool, s.c.user)
		grantedRun, controlRun, ungrantedRun := uuid.New(), uuid.New(), uuid.New()
		cliMustExec(t, s.f.pool, `INSERT INTO runs
			(id, user_id, repo_id, kind, branch, issue_title, issue_description, harness,
			 model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
			VALUES ($1, $4, $5, 'task', 'granted', 'test', '', 'codex', $7, 1, 'operator_key', $9, 1),
			       ($2, $4, $5, 'task', 'control', 'test', '', 'codex', $8, 1, 'user_key', $10, 1),
			       ($3, $6, $11, 'task', 'ungranted', 'test', '', 'codex', $7, 1, 'operator_key', $9, 1)`,
			grantedRun, controlRun, ungrantedRun, s.b.user, repoB, s.c.user, id, control.ID, uuid.New(), uuid.New(), repoC)
		before := codexOperatorRecipientState(t, s, id)
		rows, err := s.f.h.q.ListRunProviderNames(context.Background(), []uuid.UUID{grantedRun, controlRun, ungrantedRun})
		names := map[uuid.UUID]string{}
		for _, r := range rows {
			names[r.RunID] = r.Name
		}
		_, ungrantedNamed := names[ungrantedRun]
		wantNames := 2
		if allUsers {
			wantNames = 3
		}
		if err != nil || len(names) != wantNames || names[grantedRun] != def.Name || names[controlRun] != control.Name || ungrantedNamed != allUsers {
			t.Errorf("ListRunProviderNames = %v, %v, want the granted owner's run named %q, the control, and the other owner's run named only under all-users (%t)", names, err, def.Name, allUsers)
		}
		assertCodexOperatorNoWrite(t, s, id, before)
		if n := countRows(t, s, `SELECT count(*) FROM runs WHERE id = $1 AND model_provider_id = $2 AND model_provider_key_mode = 'operator_key'`, grantedRun, id); n != 1 {
			t.Errorf("run binding changed: found %d seeded bindings", n)
		}
	})
}

// TestCodexOperatorRecipientKeyAndTestRoutesLiveDB: for each of key PUT, key DELETE, key enable/disable and the
// user Test, a granted caller of a Codex organization definition gets the managed-key 409 and, with a named
// grant alone, an ungranted or revoked caller gets the byte-identical 404 an unknown id gets (twin of
// TestRecipientKeyAndTestRoutesLiveDB); under all-users every user is granted, so user C reads the 409 too until
// the all-users switch is turned off. No personal key is attached and the organization key's custody row (id,
// key_rev, enablement) is untouched.
func TestCodexOperatorRecipientKeyAndTestRoutesLiveDB(t *testing.T) {
	withSeededCodexOperator(t, func(t *testing.T, s *sharedFx, id uuid.UUID, allUsers bool) {
		keyID, keyRev, disabled, present := s.custody(t, id.String())
		if !present || disabled {
			t.Fatalf("custody after the seed = (%v, %d, disabled=%t, present=%t), want a present, enabled row", keyID, keyRev, disabled, present)
		}
		routes := []struct{ method, suffix, body string }{
			{http.MethodPut, "/key", `{"key":"` + orgKeyFixture() + `"}`},
			{http.MethodPatch, "/key/enabled", `{"enabled":false}`},
			{http.MethodDelete, "/key", ""},
			{http.MethodPost, "/test", ""},
		}
		for _, r := range routes {
			t.Run(r.method+" "+r.suffix, func(t *testing.T) {
				path := "/api/me/providers/" + id.String() + r.suffix
				rec := cookieReq(t, s.b.router, r.method, path, s.b.jwt, r.body)
				if rec.Code != http.StatusConflict || providerReason(t, rec) != "provider_key_managed_by_organization" {
					t.Fatalf("granted = %d %s, want 409 provider_key_managed_by_organization", rec.Code, rec.Body.String())
				}
				unknown := cookieReq(t, s.c.router, r.method, "/api/me/providers/"+uuid.NewString()+r.suffix, s.c.jwt, r.body)
				other := cookieReq(t, s.c.router, r.method, path, s.c.jwt, r.body)
				if allUsers {
					if other.Code != http.StatusConflict || providerReason(t, other) != "provider_key_managed_by_organization" {
						t.Fatalf("an all-users recipient = %d %s, want 409 provider_key_managed_by_organization", other.Code, other.Body.String())
					}
					return
				}
				if unknown.Code != http.StatusNotFound || other.Code != http.StatusNotFound || other.Body.String() != unknown.Body.String() {
					t.Fatalf("ungranted = %d %s, want the unknown-id 404 %d %s", other.Code, other.Body.String(), unknown.Code, unknown.Body.String())
				}
			})
		}
		after, afterRev, afterDisabled, afterPresent := s.custody(t, id.String())
		if after != keyID || afterRev != keyRev || afterDisabled != disabled || !afterPresent {
			t.Errorf("the custody row moved: (%v, %d, disabled=%t) -> (%v, %d, disabled=%t)", keyID, keyRev, disabled, after, afterRev, afterDisabled)
		}
		if n := countRows(t, s, `SELECT count(*) FROM user_secrets WHERE provider_id = $1`, id); n != 0 {
			t.Errorf("a user route attached %d key(s) to the organization-funded definition", n)
		}
		// A revoked recipient reads the unknown-id 404 on every route too.
		cliMustExec(t, s.f.pool, `DELETE FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, id, s.b.user)
		cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = false WHERE id = $1`, id)
		for _, r := range routes {
			rec := cookieReq(t, s.b.router, r.method, "/api/me/providers/"+id.String()+r.suffix, s.b.jwt, r.body)
			unknown := cookieReq(t, s.b.router, r.method, "/api/me/providers/"+uuid.NewString()+r.suffix, s.b.jwt, r.body)
			if rec.Code != http.StatusNotFound || rec.Body.String() != unknown.Body.String() {
				t.Errorf("revoked %s %s = %d %s, want the unknown-id 404 %s", r.method, r.suffix, rec.Code, rec.Body.String(), unknown.Body.String())
			}
		}
	})
}

// TestCodexOperatorNamedGrantWriterLiveDB: the admin named-grant writer now accepts a Codex organization
// definition: 204 with a grant row for the user (idempotent), the grantee is then a recipient, and the revoke
// stays available.
func TestCodexOperatorNamedGrantWriterLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	path := grantsPath(id.String(), s.c.user.String())
	for _, label := range []string{"first grant", "repeated grant"} {
		if rec := s.adminDo(t, http.MethodPut, path, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s, want 204", label, rec.Code, rec.Body.String())
		}
		if n := countRows(t, s, `SELECT count(*) FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, id, s.c.user); n != 1 {
			t.Fatalf("after the %s the grantee has %d grant rows, want 1", label, n)
		}
	}
	if rec := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id.String(), s.c.jwt, ""); rec.Code != http.StatusOK {
		t.Errorf("the named grantee's get = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := s.adminDo(t, http.MethodDelete, path, ""); rec.Code != http.StatusNoContent {
		t.Errorf("revoke = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if n := countRows(t, s, `SELECT count(*) FROM model_provider_grants WHERE provider_id = $1`, id); n != 0 {
		t.Errorf("the revoke left %d grant rows", n)
	}
	if rec := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id.String(), s.c.jwt, ""); rec.Code != http.StatusNotFound {
		t.Errorf("the revoked grantee's get = %d, want 404", rec.Code)
	}
}

// TestCodexOperatorAllUsersWriterLiveDB: the admin all-users switch now accepts a Codex organization definition:
// enabling is 204 and every user is a recipient, disabling is 204 and ends it, and each is idempotent.
func TestCodexOperatorAllUsersWriterLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	allUsers := func() bool {
		return countRows(t, s, `SELECT count(*) FROM model_providers WHERE id = $1 AND operator_all_users`, id) == 1
	}
	if rec := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id.String(), s.c.jwt, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("before enabling, an ungranted get = %d, want 404", rec.Code)
	}
	for _, label := range []string{"enable", "enable again"} {
		if rec := s.adminDo(t, http.MethodPut, opPath(id.String(), "all-users"), `{"enabled":true}`); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s, want 204", label, rec.Code, rec.Body.String())
		}
		if !allUsers() {
			t.Fatalf("after %q operator_all_users is false", label)
		}
	}
	if rec := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id.String(), s.c.jwt, ""); rec.Code != http.StatusOK {
		t.Errorf("an all-users recipient's get = %d %s, want 200", rec.Code, rec.Body.String())
	}
	for _, label := range []string{"disable", "disable again"} {
		if rec := s.adminDo(t, http.MethodPut, opPath(id.String(), "all-users"), `{"enabled":false}`); rec.Code != http.StatusNoContent {
			t.Fatalf("%s = %d %s, want 204", label, rec.Code, rec.Body.String())
		}
		if allUsers() {
			t.Fatalf("after %q operator_all_users is true", label)
		}
	}
	if rec := cookieReq(t, s.c.router, http.MethodGet, "/api/me/providers/"+id.String(), s.c.jwt, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after disabling, an ungranted get = %d, want 404", rec.Code)
	}
}

// TestCodexOperatorResolverNeverResolvesAPersonalKeyLiveDB: the selected-source read of a Codex organization
// definition projects the custody identity and never a personal key, even when a personal key row exists for the
// definition (seeded here by SQL, which no route can do: the key writers refuse an organization definition).
func TestCodexOperatorResolverNeverResolvesAPersonalKeyLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	s.mustPutOrgKey(t, id.String(), orgKeyFixture())
	cliMustExec(t, s.f.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2)`, id, s.b.user)
	cliMustExec(t, s.f.pool, `INSERT INTO user_secrets (user_id, kind, label, is_default, auto_eligible, ciphertext, sealed_with, provider_id, provider_scope_id)
		VALUES ($1, 'openai_compatible_key', $2, false, false, 'ct', 'master', $3, $4)`, s.b.user, id.String(), id, uuid.Nil)
	cliMustExec(t, s.f.pool, `UPDATE users SET codex_provider_id = $2, codex_provider_scope_id = $3 WHERE id = $1`, s.b.user, id, uuid.Nil)

	row, err := s.f.h.q.GetUserProviderSource(context.Background(), store.GetUserProviderSourceParams{ID: s.b.user, Engine: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if !row.CredentialMode.Valid || row.CredentialMode.String != "operator_key" || row.NotGranted || !row.OperatorKeyID.Valid || !row.OperatorKeyRev.Valid {
		t.Errorf("source row = %+v, want the granted organization definition with its custody identity", row)
	}
	if row.KeySecretID.Valid || row.KeyKind.Valid || row.KeyProviderID.Valid || row.KeyEnablementRev.Valid || row.KeyDisabledAt.Valid {
		t.Errorf("source row carries a personal key for an organization definition: %+v", row)
	}
	res := workersvc.EvaluateProviderSource("codex", row, s.f.h.cfg.ProviderBaseURLAllowed)
	if res.State != workersvc.ProviderSourceUsable || !res.Source.Operator || res.Source.KeySecretID != uuid.Nil {
		t.Errorf("evaluated source = %+v, want a usable organization source with no personal key", res)
	}
}
