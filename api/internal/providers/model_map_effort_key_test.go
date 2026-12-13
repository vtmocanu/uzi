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

// encoding/json matches keys case-insensitively while the SQL presence test ($.*.effort) does not. A key spelled
// differently from "effort" must therefore never decode as a valid effort: it is an invalid effort, which the
// validator refuses on every engine, so a stored map carrying one fails closed at assembly for every worker
// instead of passing SQL placement on an incapable worker and being requeued forever by the Go capability check.
func TestMisspelledEffortKeyIsRefused(t *testing.T) {
	for engine, slot := range map[string]string{"claude": "haiku", "codex": "default"} {
		doc := func(entry string) string { return `{"` + slot + `":` + entry + `}` }
		control := ModelMap{}
		if err := json.Unmarshal([]byte(doc(`{"model":"m","effort":"high"}`)), &control); err != nil {
			t.Fatal(err)
		}
		if err := ValidateModelMapForEngine(engine, control); err != nil {
			t.Fatalf("%s control: a correctly spelled effort is refused: %v", engine, err)
		}
		for _, raw := range []string{
			doc(`{"model":"m","Effort":"high"}`),
			doc(`{"model":"m","EFFORT":"low"}`),
			doc(`{"model":"m","effort":"high","Effort":"low"}`),
		} {
			var m ModelMap
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if m[slot].Effort != "" {
				t.Errorf("%s: a misspelled key decoded as effort %q", raw, m[slot].Effort)
			}
			if !m.HasEffortKey() {
				t.Errorf("%s: HasEffortKey = false, want true (an invalid effort counts as present)", raw)
			}
			if err := ValidateModelMapForEngine(engine, m); err == nil {
				t.Errorf("%s on %s: validation accepted a misspelled effort key", raw, engine)
			}
		}
	}
}
