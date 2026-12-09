package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// PRD #5028 M2, the one end-to-end proof of the milestone: through the real router, an admin creates and keys a
// Codex organization-funded definition, grants it to a user, and that user lists it and selects it as their
// Codex source. This file is deliberately self-contained, a single test over helpers that exist before M2 (the
// shared fixture, the organization-key helpers and the Codex source route helpers), so it can be copied alone
// into a checkout from before the milestone: there the admin grant is refused 409 codex_operator_grants_unavailable
// and the test is red; with the milestone it is green. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway
// Postgres (./e2e/run-store-it.sh).
func TestCodexOperatorGrantedRecipientSelectsLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	rec := s.adminDo(t, http.MethodPost, adminProvidersPath, codexOperatorBody(s, "org-codex-"+uuid.NewString()[:8]))
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create of a Codex organization definition = %d %s, want 201", rec.Code, rec.Body.String())
	}
	def := s.adoptOperator(t, rec)
	if def.Engine != "codex" || def.CredentialMode != "operator_key" {
		t.Fatalf("created definition = %+v, want a codex operator_key definition", def)
	}
	s.mustPutOrgKey(t, def.ID, orgKeyFixture())

	// The user cannot see it before the grant.
	if rec := cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers/"+def.ID, s.b.jwt, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("before the grant, get = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// The admin grants it to the user: a named grant.
	if rec := s.adminDo(t, http.MethodPut, grantsPath(def.ID, s.b.user.String()), ""); rec.Code != http.StatusNoContent {
		t.Fatalf("admin grant of a Codex organization definition = %d %s, want 204", rec.Code, rec.Body.String())
	}

	// The recipient lists it.
	list := cookieReq(t, s.b.router, http.MethodGet, "/api/me/providers", s.b.jwt, "")
	var out apitypes.ProviderListDTO
	if err := json.Unmarshal(list.Body.Bytes(), &out); list.Code != http.StatusOK || err != nil {
		t.Fatalf("list = %d %s", list.Code, list.Body.String())
	}
	listed := false
	for _, p := range out.Providers {
		if p.ID == def.ID {
			listed = p.Engine == "codex" && p.CredentialMode != nil && *p.CredentialMode == "operator_key" && p.HasKey && p.KeyEnabled
		}
	}
	if !listed {
		t.Fatalf("the granted recipient's list does not carry the Codex organization definition with its key: %s", list.Body.String())
	}

	// The recipient selects it as their Codex source.
	code, _, body := s.b.putCodexSource(t, `{"provider_id":"`+def.ID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("PUT codex-source with the granted Codex organization definition = %d %s, want 200", code, body)
	}
	if l := s.lanes(t, s.b.user); !ptrIs(l.codex, def.ID) {
		t.Fatalf("the recipient's Codex source = %+v, want %s", l, def.ID)
	}
}
