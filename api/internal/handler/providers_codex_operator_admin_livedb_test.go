package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func codexOperatorBody(s *sharedFx, name string) string {
	return strings.Replace(s.sharedCodexBody(name), `"name"`, operatorFields+`"name"`, 1)
}

func TestCodexOperatorAdminCreateLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	name := "org-codex-" + uuid.NewString()[:8]
	body := codexOperatorBody(s, name)
	logs := captureProviderAudit(t)
	for _, tc := range []struct{ name, body, message string }{
		{"missing acknowledgment", strings.Replace(body, `"acknowledge_recipient_trust":true,`, "", 1), "acknowledge_recipient_trust must be true"},
		{"false acknowledgment", strings.Replace(body, `"acknowledge_recipient_trust":true`, `"acknowledge_recipient_trust":false`, 1), "acknowledge_recipient_trust must be true"},
		{"wrong auth", strings.Replace(body, `"auth_style":"bearer"`, `"auth_style":"x_api_key"`, 1), "bearer"},
		{"wrong protocol", strings.Replace(body, `"engine":"codex"`, `"engine":"codex","protocol":"anthropic_messages"`, 1), "openai_responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.adminDo(t, http.MethodPost, adminProvidersPath, tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.message) {
				t.Errorf("create = %d %s, want 400 with %q", rec.Code, rec.Body.String(), tc.message)
			}
			if rec.Code == http.StatusCreated {
				s.cleanupShared(t, decodeAdminProvider(t, rec).ID)
			}
			if n := countRows(t, s, `SELECT count(*) FROM model_providers WHERE name = $1`, name); n != 0 {
				t.Errorf("refused create wrote %d definitions", n)
			}
		})
	}
	rec := s.adminDo(t, http.MethodPost, adminProvidersPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", rec.Code, rec.Body.String())
	}
	d := s.adoptOperator(t, rec)
	if d.Engine != "codex" || d.Protocol != "openai_responses" || d.AuthStyle != "bearer" ||
		d.CurrentRevision != 1 || d.OperatorKey.Present || d.OperatorAllUsers || d.NamedGrantCount != 0 {
		t.Errorf("unexpected staged definition: %+v", d)
	}
	if ev := auditEvents(logs, "admin_create"); len(ev) != 1 ||
		auditField(ev[0], "credential_mode") != "operator_key" || auditField(ev[0], "acknowledged_recipient_trust") != "true" {
		t.Errorf("admin_create audit = %v, want one acknowledged operator create", ev)
	}
}

func TestCodexOperatorRecipientRemovalLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	id := seedCodexOperator(t, s, s.base)
	cliMustExec(t, s.f.pool, `INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2), ($1, $3)`, id, s.b.user, s.c.user)
	cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = true WHERE id = $1`, id)
	o := &opFx{sharedFx: s}
	if rec := s.adminDo(t, http.MethodDelete, grantsPath(id.String(), s.b.user.String()), ""); rec.Code != http.StatusNoContent {
		t.Errorf("remove named grant = %d %s", rec.Code, rec.Body.String())
	}
	if n := countRows(t, s, `SELECT count(*) FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, id, s.b.user); n != 0 {
		t.Errorf("removed recipient still has %d grants", n)
	}
	if rec := s.adminDo(t, http.MethodPut, opPath(id.String(), "all-users"), `{"enabled":false}`); rec.Code != http.StatusNoContent {
		t.Errorf("disable all-users = %d %s", rec.Code, rec.Body.String())
	}
	if o.allUsers(t, id.String()) || o.grantCount(t, id.String()) != 1 {
		t.Error("disabling all-users should clear the flag and preserve the remaining named grant")
	}

	cliMustExec(t, s.f.pool, `UPDATE model_providers SET operator_all_users = true WHERE id = $1`, id)
	if rec := s.adminDo(t, http.MethodPost, opPath(id.String(), "revoke-recipients"), ""); rec.Code != http.StatusOK {
		t.Errorf("revoke recipients = %d %s", rec.Code, rec.Body.String())
	}
	if o.allUsers(t, id.String()) || o.grantCount(t, id.String()) != 0 {
		t.Error("bulk revoke did not remove both recipient forms")
	}
}

func TestCodexOperatorAdminProbeLiveDB(t *testing.T) {
	s := newSharedFx(t, false)
	key := orgKeyFixture() + ":"
	logs := captureProviderAudit(t)
	target, targetHits := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	gateway, gatewayHits := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string            `json:"model"`
			Tools []json.RawMessage `json:"tools"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" ||
			r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("x-api-key") != "" ||
			json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gateway-default" {
			t.Error("probe did not use the Responses endpoint, default model and Bearer key")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(request.Tools) != 0 {
			_, _ = w.Write([]byte(`{"object":"response","output":[{"type":"function_call","name":"uzi_probe","arguments":"{\"ok\":true}"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"response","output":[]}`))
	})
	redirect, redirectHits := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/responses", http.StatusTemporaryRedirect)
	})
	s.f.h.cfg.ProviderAllowedBaseURLs = append(s.f.h.cfg.ProviderAllowedBaseURLs, gateway.URL+"/v1", redirect.URL+"/v1", target.URL+"/v1")
	o := &opFx{sharedFx: s}

	for _, tc := range []struct {
		name, base, auth, tool string
	}{
		{"success", gateway.URL + "/v1", "ok", "passed"},
		{"redirect refused", redirect.URL + "/v1", "inconclusive", "not_run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seedCodexOperator(t, s, tc.base).String()
			s.mustPutOrgKey(t, id, key)
			rec := s.adminDo(t, http.MethodPost, testRoute(id), "")
			var result apitypes.ProviderTestResultDTO
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
				result.Probe == nil || result.Probe.AuthResult != tc.auth || result.Probe.ToolResult != tc.tool {
				t.Errorf("probe = status %d, want evidence verdict %s/%s", rec.Code, tc.auth, tc.tool)
			}
			if result.KeyShapeWarning != "structural_character" {
				t.Errorf("key shape warning = %q", result.KeyShapeWarning)
			}
			if strings.Contains(rec.Body.String(), key) {
				t.Error("probe response exposed the key")
			}
			got := s.adminGetID(t, id)
			if o.evidenceRows(t, id) != 1 || got.OperatorKey == nil || got.OperatorKey.Probe == nil ||
				got.OperatorKey.Probe.AuthResult != tc.auth || got.OperatorKey.Probe.ToolResult != tc.tool {
				t.Error("admin read did not return the saved organization-key evidence")
			}
		})
	}
	t.Run("invalid stored auth style", func(t *testing.T) {
		id := seedCodexOperator(t, s, gateway.URL+"/v1").String()
		s.mustPutOrgKey(t, id, key)
		s.f.h.adminProbeWrap = func(q operatorProbeStore) operatorProbeStore { return badCodexProbeAuth{operatorProbeStore: q, t: t} }
		t.Cleanup(func() { s.f.h.adminProbeWrap = nil })
		rec := s.adminDo(t, http.MethodPost, testRoute(id), "")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "the provider profile is invalid") {
			t.Errorf("invalid profile probe = %d %s, want 409", rec.Code, rec.Body.String())
		}
		if n := o.evidenceRows(t, id); n != 0 {
			t.Errorf("invalid profile wrote %d evidence rows", n)
		}
	})
	if strings.Contains(logs.String(), key) {
		t.Error("probe audit exposed the key")
	}
	if g, r, x := gatewayHits.Load(), redirectHits.Load(), targetHits.Load(); g != 2 || r != 1 || x != 0 {
		t.Errorf("request counts = success %d, redirect %d, target %d, want 2/1/0", g, r, x)
	}
}

// Supply an invalid captured profile with a real provider, key and evidence store.
type badCodexProbeAuth struct {
	operatorProbeStore
	t *testing.T
}

func (q badCodexProbeAuth) GetOperatorProviderForTest(ctx context.Context, id uuid.UUID) (store.GetOperatorProviderForTestRow, error) {
	row, err := q.operatorProbeStore.GetOperatorProviderForTest(ctx, id)
	row.AuthStyle = "x_api_key"
	return row, err
}

func (q badCodexProbeAuth) GetOperatorProviderKeyForTest(_ context.Context, _ store.GetOperatorProviderKeyForTestParams) (store.GetOperatorProviderKeyForTestRow, error) {
	q.t.Fatal("invalid profile reached sealed custody read")
	return store.GetOperatorProviderKeyForTestRow{}, nil
}
