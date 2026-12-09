package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// jsonKeyPaths lists every object key path of a decoded JSON document, so two bodies can be compared by
// shape alone.
func jsonKeyPaths(prefix string, v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			p := prefix + "." + k
			*out = append(*out, p)
			jsonKeyPaths(p, child, out)
		}
	case []any:
		for _, child := range x {
			jsonKeyPaths(prefix+"[]", child, out)
		}
	}
}

// TestWorkerClaimResponseOfAnOrganizationBindingHasTheUserKeyShape pins the bytes the worker receives (PRD
// #4540 M2, the released-worker rule; PRD #5028 M2 for the Codex engine): the response body of an
// organization-funded claim has exactly the key set of a per-user-key claim, carries the organization
// credential under `credential`, an empty vendor token, and none of the finisher-only facts (key mode, custody
// id, key revision). It runs for both engines a binding can carry. The run lane goes through
// writeWorkerRunClaim, the writer WorkerClaim uses for it; the chat lane is the httpx.JSON call WorkerClaim
// makes inline, and is exercised for Claude only: the chat claim assembly in workersvc refuses a
// Codex-indicating chat run ("Codex chat is deferred to a later PRD"), so no Codex binding ever reaches that
// writer.
func TestWorkerClaimResponseOfAnOrganizationBindingHasTheUserKeyShape(t *testing.T) {
	custody := uuid.New()
	// engineProfile is one engine's binding fixture; each is checked with providers.ValidateProfile below, so
	// the Codex one is a profile the provider writers accept (openai_responses, bearer, a map naming `default`).
	type engineProfile struct {
		engine, protocol, baseURL string
		models                    providers.ModelMap
		chatLane                  bool
	}
	profiles := []engineProfile{
		{engine: providers.EngineClaude, protocol: providers.ProtocolAnth, baseURL: "https://gw.example.com/anthropic",
			models: providers.ModelMap{"haiku": {Model: "corp-haiku"}}, chatLane: true},
		{engine: providers.EngineCodex, protocol: providers.ProtocolResponses, baseURL: "https://gw.example.com/openai/v1",
			models: providers.ModelMap{"default": {Model: "corp-default"}}},
	}
	for _, profile := range profiles {
		t.Run(profile.engine, func(t *testing.T) {
			if err := providers.ValidateProfile(profile.engine, profile.protocol, providers.AuthBearer, profile.models); err != nil {
				t.Fatalf("the %s fixture profile is not a valid provider profile: %v", profile.engine, err)
			}
			credential := "gw-" + "wire-shape-credential-" + profile.engine
			binding := func(operator bool) *workersvc.ClaimProviderBinding {
				b := &workersvc.ClaimProviderBinding{
					ProviderID: "11111111-1111-4111-8111-111111111111", Revision: 3, Engine: profile.engine, Protocol: profile.protocol,
					BaseURL: profile.baseURL, AuthStyle: providers.AuthBearer, Credential: credential, ModelMap: profile.models,
				}
				if operator {
					b.KeyMode, b.CustodyID, b.KeyRev = "operator_key", custody, 7
				}
				return b
			}
			lanes := map[string]func(b *workersvc.ClaimProviderBinding) *httptest.ResponseRecorder{
				"run lane": func(b *workersvc.ClaimProviderBinding) *httptest.ResponseRecorder {
					rec := httptest.NewRecorder()
					writeWorkerRunClaim(rec, &workersvc.ClaimPayload{Kind: "issue", RunID: "r1",
						Secrets: workersvc.ClaimSecrets{ForgeUsername: "bot", ForgePAT: "p", Provider: b}})
					return rec
				},
			}
			if profile.chatLane {
				lanes["chat lane"] = func(b *workersvc.ClaimProviderBinding) *httptest.ResponseRecorder {
					rec := httptest.NewRecorder()
					httpx.JSON(rec, http.StatusOK, &workersvc.ChatClaimPayload{RunID: "c1", Secrets: workersvc.ChatClaimSecrets{Provider: b}})
					return rec
				}
			}
			for name, claim := range lanes {
				t.Run(name, func(t *testing.T) {
					user, org := claim(binding(false)), claim(binding(true))
					if org.Code != http.StatusOK || user.Code != http.StatusOK {
						t.Fatalf("status = %d / %d, want 200", org.Code, user.Code)
					}
					shape := func(rec *httptest.ResponseRecorder) []string {
						var doc any
						if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
							t.Fatal(err)
						}
						var paths []string
						jsonKeyPaths("", doc, &paths)
						sort.Strings(paths)
						return paths
					}
					if got, want := strings.Join(shape(org), "\n"), strings.Join(shape(user), "\n"); got != want {
						t.Errorf("the organization response has a different key set than the per-user-key response:\norg:\n%s\nuser:\n%s", got, want)
					}
					body := org.Body.String()
					if !strings.Contains(body, `"engine":"`+profile.engine+`"`) || !strings.Contains(body, `"protocol":"`+profile.protocol+`"`) {
						t.Errorf("the %s binding did not reach the wire as a %s binding: %s", profile.engine, profile.protocol, body)
					}
					if !strings.Contains(body, `"credential":"`+credential+`"`) {
						t.Errorf("the organization credential is not delivered under `credential`")
					}
					if !strings.Contains(body, `"anthropic_oauth_token":""`) {
						t.Errorf("the vendor token is not the empty string in the organization response")
					}
					for _, internal := range []string{"custody_id", "key_rev", "key_mode", "operator_key", custody.String()} {
						if strings.Contains(body, internal) {
							t.Errorf("%q reached the wire of an organization-funded claim response", internal)
						}
					}
				})
			}
		})
	}
}
