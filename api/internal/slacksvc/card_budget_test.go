package slacksvc

import (
	"strings"
	"testing"
)

// The budget line speaks the web's budget vocabulary (hours and days), not raw minutes (#5020):
// a details-on live card shows "10h 28m of 1d budget used" for 628 of 1440 minutes and
// "10h 28m used" when the run has no total, and a compact card shows neither.
func TestCardBudgetLineHoursDays(t *testing.T) {
	used, total := 628, 1440
	cases := []struct {
		name  string
		total *int
		want  string
	}{
		{"of total", &total, "10h 28m of 1d budget used"},
		{"used only", nil, "10h 28m used"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := goldenCaseNamed(t, "percent").view()
			if v.Terminal || v.Compact {
				t.Fatalf("the fixture must be a details-on live card (terminal %v, compact %v)", v.Terminal, v.Compact)
			}
			u := used
			v.BudgetUsedMin, v.BudgetTotalMin = &u, c.total
			if got := budgetText(v); got != c.want {
				t.Errorf("budgetText = %q, want %q", got, c.want)
			}
			blocks, _ := cardBlocks(v, cardBase, fixedNonce)
			details := strings.Join(contextElementTexts(blocks, "card_details"), " | ")
			if !strings.Contains(details, c.want) {
				t.Errorf("card_details = %q, want it to carry %q", details, c.want)
			}
			v.Compact = true
			compact, _ := cardBlocks(v, cardBase, fixedNonce)
			if all := emittedText(t, compact).all(); strings.Contains(all, c.want) {
				t.Errorf("a compact card carries %q: %s", c.want, all)
			}
		})
	}
}
