package providers

import (
	"encoding/json"
	"testing"
)

// effortKeyCases lists stored model_map documents and whether any entry carries an `effort` key, whatever its
// value. The expectation is the owner's rule (issue #5115 D5: any present key requires the capability, a
// malformed value included, so a stored map the write path would now refuse still fails closed), written out
// per case rather than computed. The store package's LiveDB agreement test (provider_effort_capability_livedb_test.go)
// runs the same documents through fn_provider_effort_protocol_admits.
var effortKeyCases = []struct {
	name, raw string
	want      bool
}{
	{"no effort key", `{"haiku":{"model":"m"}}`, false},
	{"a level", `{"haiku":{"model":"m","effort":"high"}}`, true},
	{"off", `{"haiku":{"model":"m","effort":"off"}}`, true},
	{"an empty string", `{"haiku":{"model":"m","effort":""}}`, true},
	{"a null", `{"haiku":{"model":"m","effort":null}}`, true},
	{"a number", `{"haiku":{"model":"m","effort":3}}`, true},
	{"an unknown level", `{"haiku":{"model":"m","effort":"turbo"}}`, true},
	{"the key on only the second entry", `{"haiku":{"model":"m"},"opus":{"model":"o","effort":"low"}}`, true},
	{"an effort-looking key one level deeper is not the key", `{"haiku":{"model":"m","meta":{"effort":"high"}}}`, false},
	{"an empty map", `{}`, false},
}

func TestModelMapJSONHasEffort(t *testing.T) {
	for _, tc := range effortKeyCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ModelMapJSONHasEffort([]byte(tc.raw)); got != tc.want {
				t.Fatalf("ModelMapJSONHasEffort(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
	for _, raw := range []string{``, `null`, `{"haiku":`, `[]`} {
		if ModelMapJSONHasEffort([]byte(raw)) {
			t.Errorf("ModelMapJSONHasEffort(%q) = true, want false for a document that is not an object of entries", raw)
		}
	}
}

// The typed twin agrees with the document twin on every case: a ModelMap decoded through ModelEntry's own
// UnmarshalJSON (which records a malformed effort as presence instead of failing) reports the key exactly when
// the document has it. The decoder refuses an unknown entry field, so the nested-key case is skipped here.
func TestModelMapHasEffortKeyAgreesWithTheDocumentTwin(t *testing.T) {
	for _, tc := range effortKeyCases {
		if tc.name == "an effort-looking key one level deeper is not the key" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			var m ModelMap
			if err := json.Unmarshal([]byte(tc.raw), &m); err != nil {
				t.Fatalf("decode %s: %v", tc.raw, err)
			}
			if got := m.HasEffortKey(); got != tc.want {
				t.Fatalf("ModelMap(%s).HasEffortKey() = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
