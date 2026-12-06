package slacksvc

import (
	"testing"
	"time"
)

// budgetDuration pins every unit edge of the card's budget vocabulary (#5020).
func TestBudgetDuration(t *testing.T) {
	for _, c := range []struct {
		in   time.Duration
		want string
	}{
		{0, "0m"},
		{59 * time.Second, "0m"},
		{time.Minute, "1m"},
		{59 * time.Minute, "59m"},
		{60 * time.Minute, "1h"},
		{61 * time.Minute, "1h 1m"},
		{23*time.Hour + 59*time.Minute, "23h 59m"},
		{24 * time.Hour, "1d"},
		{25 * time.Hour, "1d 1h"},
		{48 * time.Hour, "2d"},
		{49*time.Hour + 30*time.Minute, "2d 1h"},
		{-90 * time.Minute, "0m"},
	} {
		if got := budgetDuration(c.in); got != c.want {
			t.Errorf("budgetDuration(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}
