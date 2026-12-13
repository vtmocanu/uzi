package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// Router-level coverage of the optional per-model effort of a model-map entry (issue #5115) on the
// personal and the admin-shared provider routes: create, patch and read-back, the fixed refusals, and the
// Codex built-in-name refusal of `off`. Skipped unless a throwaway Postgres is configured for the LiveDB
// tests (./e2e/run-store-it.sh).

const (
	effortRefusalHaiku   = "effort for haiku must be one of low, medium, high, xhigh, max or off"
	effortRefusalDefault = "effort for default must be one of low, medium, high, xhigh, max or off"
	// The 400 body is JSON, so the quotes of the message sit escaped inside it.
	effortCodexOffBuiltin = `effort off is not supported for gateway model \"gpt-6-astra\": the Codex runtime applies its own default effort to built-in model \"gpt-6-astra\"`
	effortSameModelHS     = "haiku and sonnet use the same gateway model"
)

func effortClaudeBody(name, mapJSON string) string {
	return `{"name":"` + name + `","base_url":"` + testGatewayURL + `","auth_style":"bearer","model_map":` + mapJSON + `}`
}

func effortCodexBody(name, mapJSON string) string {
	return `{"name":"` + name + `","engine":"codex","protocol":"openai_responses","base_url":"` + testGatewayURL + `","auth_style":"bearer","model_map":` + mapJSON + `}`
}

// effortProviderCount counts the fixture user's personal providers.
func effortProviderCount(t *testing.T, f providerFixture) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM model_providers WHERE owner_user_id = $1`, f.user).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func effortRevisionMap(t *testing.T, f providerFixture, providerID string, revision int) string {
	t.Helper()
	var stored string
	if err := f.pool.QueryRow(context.Background(), `SELECT model_map::text FROM model_provider_revisions WHERE provider_id = $1 AND revision = $2`, providerID, revision).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestProviderModelEffortPersonalLiveDB(t *testing.T) {
	f := newProviderFixture(t, testGatewayURL)
	post := func(body string) (int, string) {
		rec := bearerReqBody(f.router, http.MethodPost, "/api/me/providers", f.uzc, body)
		return rec.Code, rec.Body.String()
	}

	// Create with levels and off; the read-back carries them verbatim.
	mm := `{"fable":{"model":"corp-fable","effort":"max"},"haiku":{"model":"corp-haiku","context_window":200000,"effort":"off"},"opus":{"model":"corp-opus","effort":"xhigh"},"sonnet":{"model":"corp-sonnet"}}`
	p := f.create(t, effortClaudeBody("eff-"+uuid.NewString()[:8], mm))
	if p.ModelMap.Haiku.Effort != "off" || p.ModelMap.Opus == nil || p.ModelMap.Opus.Effort != "xhigh" ||
		p.ModelMap.Fable == nil || p.ModelMap.Fable.Effort != "max" || p.ModelMap.Sonnet == nil || p.ModelMap.Sonnet.Effort != "" {
		t.Fatalf("created model map = %+v", p.ModelMap)
	}
	if got := f.getProvider(t, p.ID); got.ModelMap.Haiku.Effort != "off" || got.ModelMap.Opus.Effort != "xhigh" || got.ModelMap.Sonnet.Effort != "" {
		t.Fatalf("read-back model map = %+v", got.ModelMap)
	}
	var storedMap map[string]map[string]any
	if stored := effortRevisionMap(t, f, p.ID, 1); json.Unmarshal([]byte(stored), &storedMap) != nil || storedMap["haiku"]["effort"] != "off" || storedMap["sonnet"]["effort"] != nil {
		t.Fatalf("stored revision map = %s", stored)
	}

	// Patch: a wholesale replacement carries the new efforts; an entry without effort drops it.
	id := "/api/me/providers/" + p.ID
	rec := bearerReqBody(f.router, http.MethodPatch, id, f.uzc, `{"model_map":{"haiku":{"model":"corp-haiku","effort":"low"},"sonnet":{"model":"corp-sonnet","effort":"high"},"opus":{"model":"corp-opus"}}}`)
	var env providerEnvelope
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &env) != nil {
		t.Fatalf("patch = %d %s", rec.Code, rec.Body.String())
	}
	if env.Provider.CurrentRevision != 2 || env.Provider.ModelMap.Haiku.Effort != "low" || env.Provider.ModelMap.Sonnet.Effort != "high" || env.Provider.ModelMap.Opus.Effort != "" || env.Provider.ModelMap.Fable != nil {
		t.Fatalf("patched provider = %+v", env.Provider)
	}
	if got := f.getProvider(t, p.ID); got.ModelMap.Sonnet.Effort != "high" || got.ModelMap.Opus.Effort != "" {
		t.Fatalf("patched read-back = %+v", got.ModelMap)
	}

	// A map without any effort is stored and read back without the key.
	plain := f.create(t, effortClaudeBody("eff-plain-"+uuid.NewString()[:8], `{"haiku":{"model":"corp-haiku"}}`))
	if stored := effortRevisionMap(t, f, plain.ID, 1); plain.ModelMap.Haiku.Effort != "" || strings.Contains(stored, "effort") {
		t.Fatalf("plain map effort = %q, stored %s", plain.ModelMap.Haiku.Effort, stored)
	}

	// Invalid presence is a 400 with the fixed message and no row, on create and on patch.
	before := effortProviderCount(t, f)
	for label, bad := range map[string]string{
		"empty string": `""`, "null": `null`, "number": `3`, "bool": `true`, "object": `{}`, "unknown level": `"ultra"`, "wrong case": `"High"`,
	} {
		body := effortClaudeBody("eff-bad-"+uuid.NewString()[:8], `{"haiku":{"model":"corp-haiku","effort":`+bad+`}}`)
		if code, out := post(body); code != http.StatusBadRequest || !strings.Contains(out, effortRefusalHaiku) {
			t.Errorf("create %s = %d %s, want 400 %q", label, code, out, effortRefusalHaiku)
		}
		rec := bearerReqBody(f.router, http.MethodPatch, id, f.uzc, `{"model_map":{"haiku":{"model":"corp-haiku","effort":`+bad+`}}}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortRefusalHaiku) {
			t.Errorf("patch %s = %d %s, want 400 %q", label, rec.Code, rec.Body.String(), effortRefusalHaiku)
		}
	}
	if after := effortProviderCount(t, f); after != before {
		t.Fatalf("a refused create wrote a provider row: %d -> %d", before, after)
	}
	if got := f.getProvider(t, p.ID); got.CurrentRevision != 2 {
		t.Fatalf("a refused patch moved the revision to %d", got.CurrentRevision)
	}

	// The same gateway model cannot be both off and not off, in any letter case.
	for label, m := range map[string]string{
		"off vs absent":    `{"haiku":{"model":"corp-x","effort":"off"},"sonnet":{"model":"corp-x"}}`,
		"off vs level":     `{"haiku":{"model":"corp-x","effort":"off"},"sonnet":{"model":"corp-x","effort":"low"}}`,
		"off vs case-fold": `{"haiku":{"model":"Corp-X","effort":"off"},"sonnet":{"model":"corp-x"}}`,
	} {
		code, out := post(effortClaudeBody("eff-same-"+uuid.NewString()[:8], m))
		if code != http.StatusBadRequest || !strings.Contains(out, effortSameModelHS) {
			t.Errorf("%s = %d %s, want the same-model 400 naming both keys", label, code, out)
		}
	}
	f.create(t, effortClaudeBody("eff-same-ok-"+uuid.NewString()[:8], `{"haiku":{"model":"corp-x","effort":"off"},"sonnet":{"model":"CORP-X","effort":"off"}}`))

	// Claude has no built-in-name rule: off on a Codex-looking name is accepted.
	f.create(t, effortClaudeBody("eff-claude-gpt-"+uuid.NewString()[:8], `{"haiku":{"model":"gpt-6-astra","effort":"off"}}`))
}

func TestProviderModelEffortPersonalCodexLiveDB(t *testing.T) {
	f := newProviderFixture(t, testGatewayURL)
	post := func(body string) (int, string) {
		rec := bearerReqBody(f.router, http.MethodPost, "/api/me/providers", f.uzc, body)
		return rec.Code, rec.Body.String()
	}
	// A level on a built-in name and off on a custom name are accepted and read back.
	p := f.create(t, effortCodexBody("cx-eff-"+uuid.NewString()[:8], `{"default":{"model":"gw-custom","effort":"off"},"gpt-6-astra":{"model":"gpt-6-astra","effort":"high"}}`))
	if p.ModelMap.Default == nil || p.ModelMap.Default.Effort != "off" || p.ModelMap.GPT6Astra == nil || p.ModelMap.GPT6Astra.Effort != "high" {
		t.Fatalf("codex model map = %+v", p.ModelMap)
	}
	// Off on a built-in name is refused with the fixed message, on create and on patch, with no row.
	before := effortProviderCount(t, f)
	code, out := post(effortCodexBody("cx-off-"+uuid.NewString()[:8], `{"default":{"model":"gpt-6-astra","effort":"off"}}`))
	if code != http.StatusBadRequest || !strings.Contains(out, effortCodexOffBuiltin) {
		t.Fatalf("create = %d %s, want 400 %s", code, out, effortCodexOffBuiltin)
	}
	if after := effortProviderCount(t, f); after != before {
		t.Fatalf("a refused create wrote a provider row: %d -> %d", before, after)
	}
	id := "/api/me/providers/" + p.ID
	rec := bearerReqBody(f.router, http.MethodPatch, id, f.uzc, `{"model_map":{"default":{"model":"gpt-6-astra","effort":"off"}}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortCodexOffBuiltin) {
		t.Fatalf("patch = %d %s, want 400 %s", rec.Code, rec.Body.String(), effortCodexOffBuiltin)
	}
	rec = bearerReqBody(f.router, http.MethodPatch, id, f.uzc, `{"model_map":{"default":{"model":"gw-custom","effort":null}}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortRefusalDefault) {
		t.Fatalf("patch null effort = %d %s, want 400 %s", rec.Code, rec.Body.String(), effortRefusalDefault)
	}
	if got := f.getProvider(t, p.ID); got.CurrentRevision != 1 {
		t.Fatalf("a refused patch moved the revision to %d", got.CurrentRevision)
	}
}

func TestSharedProviderModelEffortLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	post := func(body string) (int, string) {
		rec := cookieReq(t, s.f.router, http.MethodPost, adminProvidersPath, s.admin.jwt, body)
		return rec.Code, rec.Body.String()
	}
	sharedBody := func(name, mapJSON string) string {
		return `{"name":"` + name + `","base_url":"` + s.base + `","auth_style":"bearer","model_map":` + mapJSON + `}`
	}

	// Admin create carries effort; the admin read-back shows it.
	code, out := post(sharedBody("shared-eff-"+uuid.NewString()[:8], `{"haiku":{"model":"corp-haiku","effort":"off"},"opus":{"model":"corp-opus","effort":"max"},"sonnet":{"model":"corp-sonnet"}}`))
	if code != http.StatusCreated {
		t.Fatalf("admin create = %d %s", code, out)
	}
	var env struct {
		Provider apitypes.AdminSharedProviderDTO `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	s.cleanupShared(t, env.Provider.ID)
	if m := env.Provider.ModelMap; m.Haiku.Effort != "off" || m.Opus == nil || m.Opus.Effort != "max" || m.Sonnet == nil || m.Sonnet.Effort != "" {
		t.Fatalf("created shared map = %+v", m)
	}
	if got := s.adminGetID(t, env.Provider.ID); got.ModelMap.Haiku.Effort != "off" || got.ModelMap.Opus.Effort != "max" {
		t.Fatalf("admin read-back = %+v", got.ModelMap)
	}

	// Admin patch replaces the map wholesale into revision 2; an entry without effort drops it.
	path := adminProvidersPath + "/" + env.Provider.ID
	rec := cookieReq(t, s.f.router, http.MethodPatch, path, s.admin.jwt, `{"model_map":{"haiku":{"model":"corp-haiku","effort":"medium"},"sonnet":{"model":"corp-sonnet","effort":"off"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin patch = %d %s", rec.Code, rec.Body.String())
	}
	if got := s.adminGetID(t, env.Provider.ID); got.CurrentRevision != 2 || got.ModelMap.Haiku.Effort != "medium" || got.ModelMap.Sonnet.Effort != "off" || got.ModelMap.Opus != nil {
		t.Fatalf("patched shared provider = %+v", got)
	}

	// Invalid effort and the same-model rule are 400s with the fixed messages, on create and patch.
	before := countRows(t, s, `SELECT count(*) FROM model_providers WHERE owner_user_id IS NULL`)
	for label, bad := range map[string]string{"empty string": `""`, "null": `null`, "number": `1`, "unknown level": `"ultra"`} {
		body := sharedBody("shared-bad-"+uuid.NewString()[:8], `{"haiku":{"model":"corp-haiku","effort":`+bad+`}}`)
		if code, out := post(body); code != http.StatusBadRequest || !strings.Contains(out, effortRefusalHaiku) {
			t.Errorf("admin create %s = %d %s, want 400 %q", label, code, out, effortRefusalHaiku)
		}
		rec := cookieReq(t, s.f.router, http.MethodPatch, path, s.admin.jwt, `{"model_map":{"haiku":{"model":"corp-haiku","effort":`+bad+`}}}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortRefusalHaiku) {
			t.Errorf("admin patch %s = %d %s, want 400 %q", label, rec.Code, rec.Body.String(), effortRefusalHaiku)
		}
	}
	mismatch := `{"haiku":{"model":"corp-x","effort":"off"},"sonnet":{"model":"Corp-X"}}`
	if code, out := post(sharedBody("shared-same-"+uuid.NewString()[:8], mismatch)); code != http.StatusBadRequest || !strings.Contains(out, effortSameModelHS) {
		t.Errorf("admin create same-model = %d %s", code, out)
	}
	rec = cookieReq(t, s.f.router, http.MethodPatch, path, s.admin.jwt, `{"model_map":`+mismatch+`}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortSameModelHS) {
		t.Errorf("admin patch same-model = %d %s", rec.Code, rec.Body.String())
	}
	if n := countRows(t, s, `SELECT count(*) FROM model_providers WHERE owner_user_id IS NULL`); n != before {
		t.Fatalf("a refused create wrote a row: %d -> %d", before, n)
	}
	if got := s.adminGetID(t, env.Provider.ID); got.CurrentRevision != 2 {
		t.Fatalf("a refused patch moved the revision to %d", got.CurrentRevision)
	}
}

func TestSharedProviderModelEffortCodexLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	post := func(body string) (int, string) {
		rec := cookieReq(t, s.f.router, http.MethodPost, adminProvidersPath, s.admin.jwt, body)
		return rec.Code, rec.Body.String()
	}
	codexBody := func(name, mapJSON string) string {
		return `{"name":"` + name + `","engine":"codex","base_url":"` + s.base + `","auth_style":"bearer","model_map":` + mapJSON + `}`
	}
	// Off on a built-in name is refused on create; off on a custom name and a level on a built-in are kept.
	code, out := post(codexBody("shared-cx-off-"+uuid.NewString()[:8], `{"default":{"model":"gpt-6-astra","effort":"off"}}`))
	if code != http.StatusBadRequest || !strings.Contains(out, effortCodexOffBuiltin) {
		t.Fatalf("admin create built-in off = %d %s, want 400 %s", code, out, effortCodexOffBuiltin)
	}
	code, out = post(codexBody("shared-cx-"+uuid.NewString()[:8], `{"default":{"model":"gw-custom","effort":"off"},"gpt-6-sol":{"model":"gpt-6-sol","effort":"low"}}`))
	if code != http.StatusCreated {
		t.Fatalf("admin create codex = %d %s", code, out)
	}
	var env struct {
		Provider apitypes.AdminSharedProviderDTO `json:"provider"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	s.cleanupShared(t, env.Provider.ID)
	if m := env.Provider.ModelMap; m.Default == nil || m.Default.Effort != "off" || m.GPT6Sol == nil || m.GPT6Sol.Effort != "low" {
		t.Fatalf("created shared codex map = %+v", m)
	}
	path := adminProvidersPath + "/" + env.Provider.ID
	rec := cookieReq(t, s.f.router, http.MethodPatch, path, s.admin.jwt, `{"model_map":{"default":{"model":"gpt-6-astra","effort":"off"}}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), effortCodexOffBuiltin) {
		t.Fatalf("admin patch built-in off = %d %s, want 400 %s", rec.Code, rec.Body.String(), effortCodexOffBuiltin)
	}
	if got := s.adminGetID(t, env.Provider.ID); got.CurrentRevision != 1 || got.ModelMap.Default.Effort != "off" {
		t.Fatalf("a refused patch changed the definition: %+v", got)
	}
}
