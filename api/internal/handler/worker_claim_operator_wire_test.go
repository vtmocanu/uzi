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
// #4540 M2, the released-worker rule): the response body of an organization-funded claim has exactly the key
// set of a per-user-key claim, carries the organization credential under `credential`, an empty vendor
// token, and none of the finisher-only facts (key mode, custody id, key revision). The run lane goes through
// writeWorkerRunClaim, the writer WorkerClaim uses for it; the chat lane is the httpx.JSON call WorkerClaim
// makes inline.
func TestWorkerClaimResponseOfAnOrganizationBindingHasTheUserKeyShape(t *testing.T) {
	custody := uuid.New()
	binding := func(operator bool) *workersvc.ClaimProviderBinding {
		b := &workersvc.ClaimProviderBinding{
			ProviderID: "11111111-1111-4111-8111-111111111111", Revision: 3, Engine: "claude", Protocol: "anthropic_messages",
			BaseURL: "https://gw.example.com/anthropic", AuthStyle: "bearer", Credential: "gw-" + "wire-shape-credential",
			ModelMap: providers.ModelMap{"haiku": {Model: "corp-haiku"}},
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
		"chat lane": func(b *workersvc.ClaimProviderBinding) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			httpx.JSON(rec, http.StatusOK, &workersvc.ChatClaimPayload{RunID: "c1", Secrets: workersvc.ChatClaimSecrets{Provider: b}})
			return rec
		},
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
			if !strings.Contains(body, `"credential":"gw-wire-shape-credential"`) {
				t.Errorf("the organization credential is not delivered under `credential`")
			}
			if !strings.Contains(body, `"anthropic_oauth_token":""`) {
				t.Errorf("the vendor token is not the empty string in the organization response")
			}
			for _, internal := range []string{"custody_id", "key_rev", "key_mode", custody.String()} {
				if strings.Contains(body, internal) {
					t.Errorf("%q reached the wire of an organization-funded claim response", internal)
				}
			}
		})
	}
}
