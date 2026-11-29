package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/runenv"
)

// PRD #4416 M4: the user-level environment variable routes (/api/me/env), driven through the
// real router against PostgreSQL like run_env_vars_livedb_test.go. Skipped without
// UZI_TEST_DATABASE_URL.

// newMeEnvFixture is an unprotected owner with one repo (no variables) whose helpers address
// the user scope.
func newMeEnvFixture(t *testing.T) *envFixture {
	t.Helper()
	f := newEnvFixture(t)
	f.userScope = true
	return f
}

// repoSide is the same owner's fixture addressed at the repo scope.
func (f *envFixture) repoSide() *envFixture {
	g := *f
	g.userScope = false
	return &g
}

// repoListDTOs reads GET /api/repos/ as the fixture's owner.
func (f *envFixture) repoListDTOs() []apitypes.RepoDTO {
	f.t.Helper()
	rec := cookieReq(f.t, f.router, http.MethodGet, "/api/repos/", f.jwt, "")
	f.must(rec, http.StatusOK)
	var out struct {
		Repos []apitypes.RepoDTO `json:"repos"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	return out.Repos
}

// opensWith reports whether the stored secret row name (live, in this fixture's scope) opens
// through the vault under the AAD built for scope and repo from the row's own aad_version,
// var_id and rev.
func (f *envFixture) opensWith(name, scope string, repo *uuid.UUID) bool {
	f.t.Helper()
	var (
		varID      uuid.UUID
		rev        int32
		aadVersion int16
		sealedWith string
		ciphertext []byte
	)
	q := `SELECT var_id, rev, aad_version, sealed_with, ciphertext FROM run_env_vars WHERE user_id=$1 AND name=$2 AND retired_at IS NULL AND `
	args := []any{f.owner, name}
	if f.userScope {
		q += `repo_id IS NULL`
	} else {
		q += `repo_id=$3`
		args = append(args, f.repo)
	}
	if err := f.pool.QueryRow(context.Background(), q, args...).Scan(&varID, &rev, &aadVersion, &sealedWith, &ciphertext); err != nil {
		f.t.Fatalf("reading the stored row of %s: %v", name, err)
	}
	kind, err := runenv.AADFor(aadVersion, f.owner, scope, repo, true, name, varID, rev)
	if err != nil {
		f.t.Fatal(err)
	}
	_, openErr := f.h.vault.Open(f.owner, kind, sealedWith, ciphertext)
	return openErr == nil
}

// A secret is sealed under the AAD of the scope it was written in: a user-scope write opens as
// ScopeUser and not as ScopeRepo, and a repo-scope write the other way round.
func TestMeEnvSecretSealedUnderItsScopeAADLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	rf := f.repoSide()
	f.put("USER_SEALED", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	rf.put("REPO_SEALED", jsonBody(map[string]any{"value": secretFixture(2)}), http.StatusCreated)

	if !f.opensWith("USER_SEALED", runenv.ScopeUser, nil) {
		t.Error("a user-scope secret does not open under the user-scope AAD")
	}
	if f.opensWith("USER_SEALED", runenv.ScopeRepo, nil) {
		t.Error("a user-scope secret opens under the repo-scope AAD with no repo")
	}
	if f.opensWith("USER_SEALED", runenv.ScopeRepo, &f.repo) {
		t.Error("a user-scope secret opens under the repo-scope AAD of the owner's repo")
	}
	if !rf.opensWith("REPO_SEALED", runenv.ScopeRepo, &f.repo) {
		t.Error("a repo-scope secret does not open under the repo-scope AAD")
	}
	if rf.opensWith("REPO_SEALED", runenv.ScopeUser, nil) {
		t.Error("a repo-scope secret opens under the user-scope AAD")
	}
}

// A cookie write without the CSRF header is refused on the user-scope routes and changes nothing.
func TestMeEnvWriteWithoutCSRFRefusedLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	f.put("CSRF_KEY", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	noCSRF := func(method, suffix, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, f.path(suffix), strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: f.jwt}) //nolint:gosec // G124: test-only client cookie.
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := noCSRF(http.MethodPut, "/NO_CSRF", `{"value":"abcdefgh12345"}`); rec.Code != http.StatusForbidden || f.rowCount("name='NO_CSRF'") != 0 {
		t.Errorf("cookie PUT without CSRF = %d, want 403 (rows %d)", rec.Code, f.rowCount("name='NO_CSRF'"))
	}
	// A disabled variable for the enable case, so a refused enable cannot pass as a no-op.
	f.put("CSRF_OFF", jsonBody(map[string]any{"value": secretFixture(2)}), http.StatusCreated)
	f.must(f.do(http.MethodPost, "/CSRF_OFF/disable", ""), http.StatusOK)
	const live = "name='CSRF_KEY' AND rev=1 AND disabled_at IS NULL AND pending_delete_at IS NULL AND retired_at IS NULL"
	const off = "name='CSRF_OFF' AND rev=1 AND disabled_at IS NOT NULL AND pending_delete_at IS NULL AND retired_at IS NULL"
	if got := f.rowCount(off); got != 1 {
		t.Fatalf("the seeded CSRF_OFF is not disabled: rows %d", got)
	}
	// The persisted row is read right after each refusal, so a mutate-then-403 cannot be undone
	// by the next request.
	for _, c := range []struct{ method, suffix, want string }{
		{http.MethodPost, "/CSRF_KEY/disable", live},
		{http.MethodPost, "/CSRF_OFF/enable", off},
		{http.MethodDelete, "/CSRF_KEY", live},
	} {
		if rec := noCSRF(c.method, c.suffix, ""); rec.Code != http.StatusForbidden {
			t.Errorf("cookie %s %s without CSRF = %d, want 403", c.method, c.suffix, rec.Code)
		}
		if got := f.rowCount(c.want); got != 1 {
			t.Fatalf("cookie %s %s without CSRF changed the variable: rows matching %q = %d", c.method, c.suffix, c.want, got)
		}
	}
	if got := f.rowCount("true"); got != 2 {
		t.Fatalf("a CSRF-less write changed the row set: total %d, want 2", got)
	}
}

func TestMeEnvAuthDifferentialLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	token := cliMintToken(t, f.pool, f.owner, clitoken.ScopeUser)
	other := cliSeedUser(t, f.pool, false)
	otherToken := cliMintToken(t, f.pool, other, clitoken.ScopeUser)
	otherJWT := cliMintJWT(t, f.pool, other)
	f.put("SHARED_KEY", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	f.put("SHARED_URL", jsonBody(map[string]any{"value": "https://shared.example.test", "secret": false}), http.StatusCreated)

	// A CLI Bearer token reads the list: plain value present, secret value absent.
	rec := bearerReq(f.router, http.MethodGet, f.path(""), token)
	f.must(rec, http.StatusOK)
	var l apitypes.RunEnvListDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil {
		t.Fatal(err)
	}
	if v := f.find(l, "SHARED_URL"); v == nil || v.Value == nil || *v.Value != "https://shared.example.test" {
		t.Fatalf("a Bearer list lost the plain value: %s", dtoShape(v))
	}
	if f.find(l, "SHARED_KEY") == nil || strings.Contains(rec.Body.String(), secretFixture(1)) {
		t.Fatal("the Bearer list lost the secret entry or carried its value")
	}

	// Every write is cookie-only: a Bearer token gets the same 401 as on the repo routes.
	for _, c := range []struct{ method, suffix, body string }{
		{http.MethodPut, "/NEW_ONE", `{"value":"abcdefgh12345"}`},
		{http.MethodPut, "/SHARED_KEY", `{"description":"changed"}`},
		{http.MethodPost, "/SHARED_KEY/disable", ``},
		{http.MethodPost, "/SHARED_KEY/enable", ``},
		{http.MethodDelete, "/SHARED_KEY", ``},
	} {
		if rec := bearerReqBody(f.router, c.method, f.path(c.suffix), token, c.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("Bearer %s %s = %d, want 401; %s", c.method, c.suffix, rec.Code, respShape(rec))
		}
	}
	if got := f.rowCount("true"); got != 2 {
		t.Fatalf("rows after refused Bearer writes = %d, want 2", got)
	}
	if got := f.rowCount("name='SHARED_KEY' AND description='' AND disabled_at IS NULL AND pending_delete_at IS NULL"); got != 1 {
		t.Fatal("a refused Bearer write changed SHARED_KEY")
	}
	f.must(bearerReq(f.router, http.MethodGet, f.path(""), ""), http.StatusUnauthorized)

	// Another user never sees this user's variables, over a token or a cookie, and cannot
	// touch them: their own scope is empty, so a write by name finds nothing.
	// Each answer must be a 200 before its list counts: an error body decodes as an empty list.
	for _, rec := range []*httptest.ResponseRecorder{
		bearerReq(f.router, http.MethodGet, f.path(""), otherToken),
		cookieReq(t, f.router, http.MethodGet, f.path(""), otherJWT, ""),
	} {
		f.must(rec, http.StatusOK)
		var ol apitypes.RunEnvListDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &ol); err != nil {
			t.Fatal(err)
		}
		if len(ol.Variables) != 0 || strings.Contains(rec.Body.String(), "SHARED_") {
			t.Fatalf("another user's list shows variables: %s", listShape(ol))
		}
	}
	f.must(cookieReq(t, f.router, http.MethodDelete, f.path("/SHARED_KEY"), otherJWT, ""), http.StatusNotFound)
	f.must(cookieReq(t, f.router, http.MethodPost, f.path("/SHARED_KEY/disable"), otherJWT, ""), http.StatusNotFound)
	if got := f.rowCount("name='SHARED_KEY' AND disabled_at IS NULL AND pending_delete_at IS NULL"); got != 1 {
		t.Fatal("a foreign write changed the owner's variable")
	}
	// The foreign user's own write lands in their scope only.
	f.must(cookieReq(t, f.router, http.MethodPut, f.path("/SHARED_KEY"), otherJWT, `{"value":"abcdefgh12345"}`), http.StatusCreated)
	if got := f.rowCount("name='SHARED_KEY'"); got != 1 {
		t.Fatalf("the owner's rows = %d after a foreign create, want 1", got)
	}
}

func TestMeEnvLifecycleLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	secret := secretFixture(1)

	created := f.put("USER_KEY", jsonBody(map[string]any{"value": secret, "description": "shared key"}), http.StatusCreated)
	if !created.Secret || created.Rev != 1 || created.Value != nil || created.State != apitypes.RunEnvStateEnabled {
		t.Fatalf("created secret = %s", dtoShape(&created))
	}
	plain := f.put("USER_URL", jsonBody(map[string]any{"value": "https://shared.example.test", "secret": false, "description": "base url"}), http.StatusCreated)
	if plain.Secret || plain.Value == nil || *plain.Value != "https://shared.example.test" {
		t.Fatalf("created plain = %s", dtoShape(&plain))
	}
	// The rows are user-scope rows: no repo_id.
	var withRepo int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM run_env_vars WHERE user_id=$1 AND repo_id IS NOT NULL`, f.owner).Scan(&withRepo); err != nil || withRepo != 0 {
		t.Fatalf("user-scope writes produced %d repo rows (err %v)", withRepo, err)
	}
	rec := f.do(http.MethodGet, "", "")
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatal("the list carries a secret value")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("the list is cacheable")
	}
	l := f.list()
	if l.Counts != (apitypes.RunEnvCountsDTO{Total: 2, Limit: 50}) || l.VaultLocked || len(l.Variables) != 2 {
		t.Fatalf("list = %s", listShape(l))
	}
	if v := f.find(l, "USER_URL"); v == nil || v.Value == nil || *v.Value != "https://shared.example.test" {
		t.Fatalf("the list lost the plain value: %s", dtoShape(v))
	}
	if v := f.find(l, "USER_KEY"); v == nil || v.Value != nil || v.ValueWithheld {
		t.Fatalf("the list shows a secret as withheld or with a value: %s", dtoShape(v))
	}
	// The repo list is unaffected, and so is the repo DTO's variable count.
	if rl := f.repoSide().list(); len(rl.Variables) != 0 {
		t.Fatalf("a user-scope variable shows in the repo list: %s", listShape(rl))
	}
	repos := f.repoListDTOs()
	var seen bool
	for _, r := range repos {
		if r.ID == f.repo.String() {
			seen = true
			if r.EnvVarCount != 0 {
				t.Errorf("env_var_count = %d with only user-scope variables, want 0", r.EnvVarCount)
			}
		}
	}
	if !seen {
		t.Fatal("the repo is not in the list")
	}
	f.repoSide().put("REPO_ONLY", jsonBody(map[string]any{"value": "v", "secret": false}), http.StatusCreated)
	for _, r := range f.repoListDTOs() {
		if r.ID == f.repo.String() && r.EnvVarCount != 1 {
			t.Errorf("env_var_count = %d with one repo and two user variables, want 1", r.EnvVarCount)
		}
	}
	f.repoSide().must(f.repoSide().do(http.MethodDelete, "/REPO_ONLY", ""), http.StatusOK)

	// A description-only edit changes the row in place: same rev, same ciphertext.
	var ctBefore []byte
	_ = f.pool.QueryRow(context.Background(), `SELECT ciphertext FROM run_env_vars WHERE user_id=$1 AND repo_id IS NULL AND name='USER_KEY'`, f.owner).Scan(&ctBefore)
	edited := f.put("USER_KEY", jsonBody(map[string]any{"description": "renamed purpose"}), http.StatusOK)
	if edited.Rev != 1 || edited.Description != "renamed purpose" {
		t.Fatalf("description edit = %s", dtoShape(&edited))
	}
	var ctAfter []byte
	_ = f.pool.QueryRow(context.Background(), `SELECT ciphertext FROM run_env_vars WHERE user_id=$1 AND repo_id IS NULL AND name='USER_KEY'`, f.owner).Scan(&ctAfter)
	if string(ctBefore) != string(ctAfter) {
		t.Fatal("a description edit rewrote the ciphertext")
	}

	// A rotation writes a new version: rev 2, one live row (no receipt, so nothing retained).
	rot := f.put("USER_KEY", jsonBody(map[string]any{"value": secretFixture(2)}), http.StatusOK)
	if rot.Rev != 2 || rot.Description != "renamed purpose" {
		t.Fatalf("rotation = %s", dtoShape(&rot))
	}
	if f.rowCount("name='USER_KEY'") != 1 {
		t.Fatal("an unreceipted rotation kept the old version")
	}

	// Secret to plain needs a value in the same save.
	rule := f.do(http.MethodPut, "/USER_KEY", jsonBody(map[string]any{"secret": false}))
	f.must(rule, http.StatusUnprocessableEntity)
	toPlain := f.put("USER_KEY", jsonBody(map[string]any{"secret": false, "value": "now-plain"}), http.StatusOK)
	if toPlain.Secret || toPlain.Rev != 3 || toPlain.Value == nil || *toPlain.Value != "now-plain" {
		t.Fatalf("secret to plain = %s", dtoShape(&toPlain))
	}
	// Plain to secret reseals the stored value (an unlocked vault).
	f.put("USER_KEY", jsonBody(map[string]any{"secret": true}), http.StatusOK)

	// Disable and enable are metadata-only and idempotent; a disabled variable keeps its name.
	dis := f.do(http.MethodPost, "/USER_URL/disable", "")
	f.must(dis, http.StatusOK)
	f.must(f.do(http.MethodPost, "/USER_URL/disable", ""), http.StatusOK)
	l = f.list()
	if v := f.find(l, "USER_URL"); v == nil || v.State != apitypes.RunEnvStateDisabled || v.Rev != 1 || l.Counts.Disabled != 1 {
		t.Fatalf("after disable: %s", listShape(l))
	}
	f.must(f.do(http.MethodPut, "/USER_URL", jsonBody(map[string]any{"value": "x", "secret": false})), http.StatusOK) // a rotation stays disabled
	if v := f.find(f.list(), "USER_URL"); v == nil || v.State != apitypes.RunEnvStateDisabled {
		t.Fatalf("a rotation re-enabled a disabled variable: %s", dtoShape(v))
	}
	f.must(f.do(http.MethodPost, "/USER_URL/enable", ""), http.StatusOK)
	if v := f.find(f.list(), "USER_URL"); v == nil || v.State != apitypes.RunEnvStateEnabled {
		t.Fatalf("after enable: %s", dtoShape(v))
	}
	f.must(f.do(http.MethodPost, "/NO_SUCH/disable", ""), http.StatusNotFound)

	// Delete with no receipt drops the row at once; the rule shape applies to the name.
	del := f.do(http.MethodDelete, "/USER_URL", "")
	f.must(del, http.StatusOK)
	var d apitypes.RunEnvDeleteDTO
	_ = json.Unmarshal(del.Body.Bytes(), &d)
	if d.State != "deleted" || f.rowCount("name='USER_URL'") != 0 {
		t.Fatalf("delete state %q, rows %d", d.State, f.rowCount("name='USER_URL'"))
	}
	f.must(f.do(http.MethodDelete, "/USER_URL", ""), http.StatusNotFound)
	f.must(f.do(http.MethodPut, "/lower_case", jsonBody(map[string]any{"value": "abcdefgh12345"})), http.StatusUnprocessableEntity)
}

func TestMeEnvDeleteWithReceiptIsPendingDeletionLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	f.withReceipts()
	f.put("HELD_KEY", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	// A rotation retains the receipted version.
	f.put("HELD_KEY", jsonBody(map[string]any{"value": secretFixture(2)}), http.StatusOK)
	if f.rowCount("name='HELD_KEY'") != 2 || f.rowCount("name='HELD_KEY' AND retired_at IS NOT NULL") != 1 {
		t.Fatalf("receipted rotation: rows=%d retired=%d", f.rowCount("name='HELD_KEY'"), f.rowCount("name='HELD_KEY' AND retired_at IS NOT NULL"))
	}
	del := f.do(http.MethodDelete, "/HELD_KEY", "")
	f.must(del, http.StatusAccepted)
	var d apitypes.RunEnvDeleteDTO
	_ = json.Unmarshal(del.Body.Bytes(), &d)
	if d.State != apitypes.RunEnvStatePendingDeletion {
		t.Fatalf("delete state = %q", d.State)
	}
	l := f.list()
	if l.Counts.PendingDeletion != 1 || l.Counts.Total != 1 {
		t.Fatalf("list after pending deletion = %s", listShape(l))
	}
	// The name is free at once: it re-creates as a new variable.
	f.put("HELD_KEY", jsonBody(map[string]any{"value": secretFixture(3)}), http.StatusCreated)
}

func TestMeEnvScopeLimitsLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	for i := range runenv.MaxVarsPerScope {
		f.put(fmt.Sprintf("VAR_%02d", i), jsonBody(map[string]any{"value": "v", "secret": false}), http.StatusCreated)
	}
	rec := f.do(http.MethodPut, "/ONE_TOO_MANY", jsonBody(map[string]any{"value": "v", "secret": false}))
	f.must(rec, http.StatusConflict)
	if envConflictCode(rec) != "env_limit_reached" {
		t.Fatalf("51st variable: %s", respShape(rec))
	}
	// A repo scope of the same user has its own 50: the user rows do not count against it.
	f.repoSide().put("REPO_VAR", jsonBody(map[string]any{"value": "v", "secret": false}), http.StatusCreated)
	// Rotating at the limit is not a create; deleting frees one slot.
	f.put("VAR_00", jsonBody(map[string]any{"value": "w", "secret": false}), http.StatusOK)
	f.must(f.do(http.MethodDelete, "/VAR_01", ""), http.StatusOK)
	f.put("ONE_TOO_MANY", jsonBody(map[string]any{"value": "v", "secret": false}), http.StatusCreated)

	// Bytes: 4 x 65536 fills 262144 exactly; one byte more is refused.
	g := newMeEnvFixture(t)
	for i := range 4 {
		g.put(fmt.Sprintf("BIG_%d", i), jsonBody(map[string]any{"value": strings.Repeat("a", 65536), "secret": false}), http.StatusCreated)
	}
	rec = g.do(http.MethodPut, "/ONE_BYTE_OVER", jsonBody(map[string]any{"value": "a", "secret": false}))
	g.must(rec, http.StatusConflict)
	if envConflictCode(rec) != "env_limit_reached" {
		t.Fatalf("value-byte limit: %s", respShape(rec))
	}
	g.put("BIG_0", jsonBody(map[string]any{"value": strings.Repeat("a", 65535), "secret": false}), http.StatusOK)
	g.put("FITS_EXACTLY", jsonBody(map[string]any{"value": "a", "secret": false}), http.StatusCreated)
}

// The user-scope form budget is checked against the worst repo: the user's secret bytes plus
// the largest per-repo secret total.
func TestMeEnvFormBudgetAgainstWorstRepoLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	rf := f.repoSide()
	// The worst repo holds 100000 secret bytes in two secrets (repo scope), another repo less.
	rf.putSized("REPO_A", runenv.MaxValueBytes, http.StatusCreated)
	rf.putSized("REPO_B", 100000-runenv.MaxValueBytes, http.StatusCreated)
	second := envSecondRepo(t, f.pool, f.repo)
	sf2 := *rf
	sf2.repo = second
	sf2.putSized("SMALLER", 50000, http.StatusCreated)

	room := runenv.MaxClaimSecretBytes - 100000
	f.putSized("USER_FILL", room, http.StatusCreated) // exactly at the cap for the worst repo
	f.mustBudgetRefusal(f.putSized("USER_OVER", 8, http.StatusConflict))
	f.mustBudgetRefusal(f.putSized("USER_FILL", room+1, http.StatusConflict))
	if f.rowCount("name='USER_OVER'") != 0 || f.rowCount("name='USER_FILL' AND retired_at IS NULL") != 1 {
		t.Fatal("a refused user-scope write changed the store")
	}
	// Not growth: same size or smaller, a plain value, disable, enable and delete.
	f.putSized("USER_FILL", room, http.StatusOK)
	f.putSized("USER_FILL", room-1, http.StatusOK)
	f.put("USER_PLAIN", jsonBody(map[string]any{"value": strings.Repeat("p", 40000), "secret": false}), http.StatusCreated)
	f.must(f.do(http.MethodPost, "/USER_FILL/disable", ""), http.StatusOK)
	f.must(f.do(http.MethodPost, "/USER_FILL/enable", ""), http.StatusOK)
	// The repo side of the same owner is now over the worst-repo cap for new secret growth:
	// the repo budget counts the user rows too.
	rf.mustBudgetRefusal(rf.putSized("REPO_C", room, http.StatusConflict))
	f.must(f.do(http.MethodDelete, "/USER_FILL", ""), http.StatusOK)
	f.putSized("AFTER_DELETE", 1000, http.StatusCreated)
}

// A user whose only repo has no rows: the worst-repo term is zero, and the cap is the user
// scope's own bytes.
func TestMeEnvFormBudgetRepoWithNoRowsLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	f.putSized("USER_A", runenv.MaxValueBytes, http.StatusCreated)
	room := runenv.MaxClaimSecretBytes - runenv.MaxValueBytes
	f.putSized("USER_B", room, http.StatusCreated)
	f.mustBudgetRefusal(f.putSized("USER_C", 8, http.StatusConflict))
	f.mustBudgetRefusal(f.putSized("USER_B", room+1, http.StatusConflict))
	f.putSized("USER_B", room, http.StatusOK)
}

// A held rotation keeps the old secret sealed, so the new one adds to the total; an unheld
// one replaces it.
func TestMeEnvFormBudgetHeldAndUnheldRotationLiveDB(t *testing.T) {
	atCap := runenv.MaxClaimSecretBytes - runenv.MaxValueBytes // SMALL's new size that lands on the cap
	setup := func(t *testing.T, held bool) *envFixture {
		f := newMeEnvFixture(t)
		if held {
			f.withReceipts()
		}
		f.put("BIG_0", jsonBody(map[string]any{"value": strings.Repeat("a", runenv.MaxValueBytes)}), http.StatusCreated)
		f.putSized("SMALL", 1000, http.StatusCreated)
		return f
	}
	f := setup(t, false)
	f.putSized("SMALL", atCap, http.StatusOK)
	g := setup(t, false)
	g.mustBudgetRefusal(g.putSized("SMALL", atCap+1, http.StatusConflict))
	h := setup(t, true)
	h.mustBudgetRefusal(h.putSized("SMALL", atCap, http.StatusConflict))
}

func TestMeEnvHistoryFullRefusesRotationNotDisableLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	f.withReceipts()
	f.put("ROTATE_ME", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	// Pad the per-user retired history to the cap with rows of the user scope.
	var retired int
	_ = f.pool.QueryRow(context.Background(), `SELECT count(*) FROM run_env_vars WHERE user_id=$1 AND retired_at IS NOT NULL`, f.owner).Scan(&retired)
	for range runenv.MaxRetiredVersions - retired {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO run_env_vars (var_id,user_id,repo_id,name,secret,ciphertext,sealed_with,value_bytes,rev,retired_at)
 VALUES ($1,$2,NULL,'PADDING',true,'\x01','master_aad',1,1,now())`, uuid.New(), f.owner); err != nil {
			t.Fatal(err)
		}
	}
	rec := f.do(http.MethodPut, "/ROTATE_ME", jsonBody(map[string]any{"value": secretFixture(2)}))
	f.must(rec, http.StatusConflict)
	if envConflictCode(rec) != "env_history_full" {
		t.Fatalf("rotation with a full history: %s", respShape(rec))
	}
	if v := f.find(f.list(), "ROTATE_ME"); v == nil || v.Rev != 1 {
		t.Fatalf("a refused rotation changed the variable: %s", dtoShape(v))
	}
	// The budget is per user: a repo-scope rotation is refused by the same full history.
	rf := f.repoSide()
	rf.put("REPO_ROTATE", jsonBody(map[string]any{"value": secretFixture(3)}), http.StatusCreated)
	rf.must(rf.do(http.MethodPut, "/REPO_ROTATE", jsonBody(map[string]any{"value": secretFixture(4)})), http.StatusConflict)

	// Disable, enable and delete are never refused for budget reasons.
	f.must(f.do(http.MethodPost, "/ROTATE_ME/disable", ""), http.StatusOK)
	f.must(f.do(http.MethodPost, "/ROTATE_ME/enable", ""), http.StatusOK)
	f.must(f.do(http.MethodDelete, "/ROTATE_ME", ""), http.StatusAccepted)
}

func TestMeEnvLockedVaultLiveDB(t *testing.T) {
	h, router, pool := cliVaultLiveDB(t)
	owner := cliVaultUser(t, pool, false)
	cliVaultSeed(t, h, owner)
	f := &envFixture{t: t, h: h, router: router, pool: pool, owner: owner,
		repo: cliSeedOwnedRepo(t, pool, owner), jwt: cliMintJWT(t, pool, owner), userScope: true}

	if err := h.vault.Unlock(context.Background(), owner, cliVaultPassword); err != nil {
		t.Fatal(err)
	}
	f.put("USER_URL", jsonBody(map[string]any{"value": "https://shared.example.test", "secret": false}), http.StatusCreated)
	f.put("USER_KEY", jsonBody(map[string]any{"value": secretFixture(1)}), http.StatusCreated)
	h.vault.Lock(owner)

	rec := f.do(http.MethodPut, "/NEW_ONE", jsonBody(map[string]any{"value": secretFixture(2)}))
	f.must(rec, http.StatusConflict)
	if !strings.Contains(rec.Body.String(), `"vault_locked"`) {
		t.Fatalf("locked write: %s", respShape(rec))
	}
	f.must(f.do(http.MethodPut, "/USER_KEY", jsonBody(map[string]any{"value": secretFixture(3)})), http.StatusConflict)
	if f.rowCount("true") != 2 {
		t.Fatal("a locked write changed rows")
	}
	l := f.list()
	if !l.VaultLocked || len(l.Variables) != 2 {
		t.Fatalf("locked list = %s", listShape(l))
	}
	if u := f.find(l, "USER_URL"); u == nil || u.Value != nil || !u.ValueWithheld {
		t.Fatalf("locked plain = %s", dtoShape(u))
	}
	// Metadata-only changes need no key.
	f.put("USER_KEY", jsonBody(map[string]any{"description": "still editable"}), http.StatusOK)
	f.must(f.do(http.MethodPost, "/USER_KEY/disable", ""), http.StatusOK)
	f.must(f.do(http.MethodDelete, "/USER_KEY", ""), http.StatusOK)
}

func TestMeEnvAndRepoEnvOfTheSameNameCoexistLiveDB(t *testing.T) {
	f := newMeEnvFixture(t)
	rf := f.repoSide()
	f.put("DATABASE_URL", jsonBody(map[string]any{"value": "postgres://user-level.example.test/db", "secret": false}), http.StatusCreated)
	rf.put("DATABASE_URL", jsonBody(map[string]any{"value": "postgres://repo-level.example.test/db", "secret": false}), http.StatusCreated)

	uv := f.find(f.list(), "DATABASE_URL")
	rv := rf.find(rf.list(), "DATABASE_URL")
	if rv == nil || rv.Value == nil || *rv.Value != "postgres://repo-level.example.test/db" {
		t.Fatalf("repo side = %s", dtoShape(rv))
	}
	if uv == nil || uv.Value == nil || *uv.Value != "postgres://user-level.example.test/db" || uv.VarID == rv.VarID {
		t.Fatalf("user side = %s", dtoShape(uv))
	}
	// Writes act on their own scope: a user-scope rotation leaves the repo value alone, and
	// deleting one side leaves the other.
	f.put("DATABASE_URL", jsonBody(map[string]any{"value": "postgres://user-level-2.example.test/db", "secret": false}), http.StatusOK)
	if rv := rf.find(rf.list(), "DATABASE_URL"); rv == nil || rv.Rev != 1 || *rv.Value != "postgres://repo-level.example.test/db" {
		t.Fatalf("a user-scope rotation changed the repo variable: %s", dtoShape(rv))
	}
	f.must(f.do(http.MethodDelete, "/DATABASE_URL", ""), http.StatusOK)
	if rf.find(rf.list(), "DATABASE_URL") == nil || f.find(f.list(), "DATABASE_URL") != nil {
		t.Fatal("deleting the user-scope variable did not leave exactly the repo one")
	}
}
