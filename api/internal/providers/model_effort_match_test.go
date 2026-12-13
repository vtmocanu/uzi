package providers

import "testing"

func TestModelMapResolvesToEffortOff(t *testing.T) {
	m := ModelMap{
		"opus":   {Model: "Corp-Opus-1", Effort: EffortOff},
		"sonnet": {Model: "corp-sonnet-1", Effort: "high"},
		"haiku":  {Model: "corp-haiku-1"},
		"fable":  {Model: "corp-opus-1", Effort: EffortOff},
	}
	cases := []struct {
		name                string
		observed, requested string
		want                bool
	}{
		{"observed gateway name, case-insensitive", "CORP-OPUS-1", "", true},
		{"observed gateway name of a level entry", "corp-sonnet-1", "", false},
		{"observed gateway name of an effort-less entry", "corp-haiku-1", "", false},
		{"observed wins over a requested off alias", "corp-sonnet-1", "opus", false},
		{"requested gateway name when nothing observed", "", "corp-opus-1", true},
		{"requested gateway name when the observed one names no entry", "unmapped", "CORP-opus-1", true},
		{"requested alias", "", "opus", true},
		{"requested alias, case-insensitive", "", "OPUS", true},
		{"requested alias of a level entry", "", "sonnet", false},
		{"requested alias of an effort-less entry", "", "haiku", false},
		{"nothing matches", "unmapped", "other", false},
		{"nothing observed or requested", "", "", false},
	}
	for _, c := range cases {
		if got := m.ResolvesToEffortOff(c.observed, c.requested); got != c.want {
			t.Errorf("%s: ResolvesToEffortOff(%q, %q) = %v, want %v", c.name, c.observed, c.requested, got, c.want)
		}
	}
	if ModelMap(nil).ResolvesToEffortOff("corp-opus-1", "opus") {
		t.Error("an unbound run (nil map) never resolves to off")
	}
}
