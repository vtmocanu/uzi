package providers

import "testing"

// Issue #5115: only a level can replace uzi's built-in default, so the map predicate that gates the frozen
// built-in flags counts levels and nothing else.
func TestModelMapJSONHasEffortLevel(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"no effort keys", `{"haiku":{"model":"m"}}`, false},
		{"a level on one entry", `{"haiku":{"model":"m"},"opus":{"model":"o","effort":"max"}}`, true},
		{"every level counts", `{"haiku":{"model":"m","effort":"low"}}`, true},
		{"off is not a level", `{"haiku":{"model":"m","effort":"off"}}`, false},
		{"off beside a level still has a level", `{"haiku":{"model":"m","effort":"off"},"opus":{"model":"o","effort":"high"}}`, true},
		{"an invalid effort is not a level", `{"haiku":{"model":"m","effort":"turbo"}}`, false},
		{"a non-string effort is not a level", `{"haiku":{"model":"m","effort":3}}`, false},
		{"an undecodable document reports false", `{"haiku":`, false},
		{"empty", ``, false},
		{"null", `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ModelMapJSONHasEffortLevel([]byte(tc.raw)); got != tc.want {
				t.Fatalf("ModelMapJSONHasEffortLevel(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
