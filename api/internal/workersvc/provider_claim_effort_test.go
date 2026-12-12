package workersvc

import (
	"encoding/json"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/providers"
)

// claimModelMapFromRevision does what the claim assembly does with a frozen revision's model_map column:
// unmarshal into providers.ModelMap, revalidate for the run's engine, and marshal the ClaimProviderBinding
// a worker receives. It returns the `model_map` member of that claim JSON.
func claimModelMapFromRevision(t *testing.T, engine string, revisionModelMap string) string {
	t.Helper()
	var mm providers.ModelMap
	if err := json.Unmarshal([]byte(revisionModelMap), &mm); err != nil {
		t.Fatalf("unmarshal frozen map: %v", err)
	}
	if err := providers.ValidateModelMapForEngine(engine, mm); err != nil {
		t.Fatalf("revalidate frozen map: %v", err)
	}
	raw, err := json.Marshal(ClaimProviderBinding{Engine: engine, ModelMap: mm})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		ModelMap json.RawMessage `json:"model_map"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	return string(wire.ModelMap)
}

// Issue #5115: a frozen revision's per-model effort reaches the claim byte for byte, and a map without
// effort is exactly the claim it always produced.
func TestClaimModelMapCarriesEffortByteForByte(t *testing.T) {
	for name, tc := range map[string]struct{ engine, revision string }{
		"claude with levels and off": {providers.EngineClaude, `{"fable":{"model":"gw-f","effort":"max"},"haiku":{"model":"gw-h","context_window":200000,"effort":"off"},"opus":{"model":"gw-o","effort":"xhigh"},"sonnet":{"model":"gw-s"}}`},
		"claude without effort":      {providers.EngineClaude, `{"haiku":{"model":"gw-h","context_window":200000},"sonnet":{"model":"gw-s"}}`},
		"codex with off and level":   {providers.EngineCodex, `{"default":{"model":"gw-d","effort":"off"},"gpt-6-sol":{"model":"gw-x","effort":"low"}}`},
		"codex without effort":       {providers.EngineCodex, `{"default":{"model":"gw/gpt-6-astra"},"gpt-6-sol":{"model":"gw/gpt-6-sol"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := claimModelMapFromRevision(t, tc.engine, tc.revision); got != tc.revision {
				t.Fatalf("claim model_map = %s\nwant            = %s", got, tc.revision)
			}
		})
	}
}

// A frozen revision carrying a malformed effort fails closed at the claim's revalidation instead of
// reaching a worker.
func TestClaimRevalidationRefusesMalformedFrozenEffort(t *testing.T) {
	for _, revision := range []string{
		`{"haiku":{"model":"gw-h","effort":""}}`,
		`{"haiku":{"model":"gw-h","effort":null}}`,
		`{"haiku":{"model":"gw-h","effort":7}}`,
		`{"haiku":{"model":"gw-h","effort":"ultra"}}`,
	} {
		var mm providers.ModelMap
		if err := json.Unmarshal([]byte(revision), &mm); err != nil {
			t.Fatalf("%s: unmarshal: %v", revision, err)
		}
		if err := providers.ValidateModelMapForEngine(providers.EngineClaude, mm); err == nil {
			t.Fatalf("%s: revalidation accepted it", revision)
		}
	}
}
