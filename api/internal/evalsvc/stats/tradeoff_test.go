package stats_test

import (
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/evalsvc/stats"
)

var labels = [2]string{"a", "b"}

func value(n int64) *big.Rat { return big.NewRat(n, 1) }

func TestDescribeScalesAndCommonSupport(t *testing.T) {
	issues := [][2]stats.IssueValues{
		{{Quality: value(3), CostUSD: value(1), ActiveMS: value(10)}, {Quality: value(2), CostUSD: value(2), ActiveMS: value(20)}},
		{{Quality: value(5), CostUSD: value(3), ActiveMS: value(30)}, {Quality: value(2), CostUSD: value(6), ActiveMS: value(60)}},
		{{Quality: value(1), CostUSD: value(100), ActiveMS: value(100)}},
	}
	estimates, tradeOff, composite := stats.Describe(issues, labels, stats.WeightUnits{10000, 10000, 10000}, "default")
	if !tradeOff.Descriptive || !slices.Equal(tradeOff.NonDominated, []string{"a"}) {
		t.Fatalf("trade-off: %+v", tradeOff)
	}
	for i, want := range [2][3]float64{{4, 2, 20}, {2, 4, 40}} {
		for j, got := range [...]apitypes.EvalEstimate{estimates[i].Quality, estimates[i].CostUSD, estimates[i].ActiveMS} {
			if got.Value == nil || *got.Value != want[j] || got.N != 2 {
				t.Fatalf("side %d term %d = %+v, want %g over 2 issues", i, j, got, want[j])
			}
		}
	}
	if !composite.Descriptive || composite.Status != "available" || len(composite.DroppedTerms) != 0 {
		t.Fatalf("composite: %+v", composite)
	}
	checkScores(t, composite, 11.0/12, 5.0/12)
}

func TestDescribeDominanceAndTies(t *testing.T) {
	for _, test := range []struct {
		name                        string
		a, b                        stats.IssueValues
		front, unknown, unavailable []string
	}{
		{name: "ties", a: stats.IssueValues{Quality: value(4), CostUSD: value(2)}, b: stats.IssueValues{Quality: value(4), CostUSD: value(2)}, front: []string{"a", "b"}},
		{name: "higher quality only", a: stats.IssueValues{Quality: value(4), CostUSD: value(2)}, b: stats.IssueValues{Quality: value(3), CostUSD: value(2)}, front: []string{"a"}},
		{name: "lower cost only", a: stats.IssueValues{Quality: value(4), CostUSD: value(3)}, b: stats.IssueValues{Quality: value(4), CostUSD: value(2)}, front: []string{"b"}},
		{name: "trade-off", a: stats.IssueValues{Quality: value(4), CostUSD: value(3)}, b: stats.IssueValues{Quality: value(3), CostUSD: value(2)}, front: []string{"a", "b"}},
		{name: "both kinds of missing", a: stats.IssueValues{Quality: value(4)}, b: stats.IssueValues{CostUSD: value(2)}, unknown: []string{"a"}, unavailable: []string{"b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, tradeOff, _ := stats.Describe([][2]stats.IssueValues{{test.a, test.b}}, labels, stats.WeightUnits{1, 1, 1}, "saved")
			if !slices.Equal(tradeOff.NonDominated, test.front) || !slices.Equal(tradeOff.UnknownCost, test.unknown) ||
				!slices.Equal(tradeOff.UnavailableQuality, test.unavailable) {
				t.Fatalf("trade-off: %+v", tradeOff)
			}
		})
	}
}

func TestDescribeMissingAndZeroWeights(t *testing.T) {
	issues := [][2]stats.IssueValues{
		{{Quality: value(5), CostUSD: value(0)}, {Quality: value(3), CostUSD: value(2), UnknownCost: true}},
		{{CostUSD: value(0)}, {CostUSD: value(4)}},
		{{CostUSD: value(3)}},
	}
	estimates, tradeOff, composite := stats.Describe(issues, labels, stats.WeightUnits{1, 10000, 10000}, "saved")
	a, b := estimates[0].CostUSD, estimates[1].CostUSD
	if a.Value == nil || *a.Value != 1 || a.N != 3 || b.Value != nil || b.N != 0 ||
		!slices.Equal(tradeOff.NonDominated, []string{"a"}) || !slices.Equal(tradeOff.UnknownCost, []string{"b"}) {
		t.Fatalf("mixed cost: a=%+v b=%+v trade-off=%+v", a, b, tradeOff)
	}
	if composite.Weights.Quality != 0.01 || composite.EffectiveWeights != (apitypes.EvalWeights{Quality: 1}) ||
		!slices.Equal(composite.DroppedTerms, []string{"cost", "active_time"}) {
		t.Fatalf("only 0.01 retained: %+v", composite)
	}
	checkScores(t, composite, 1, 0.5)
	_, _, composite = stats.Describe(issues, labels, stats.WeightUnits{0, 1, 1}, "saved")
	if composite.Status != "unavailable" || composite.Scores != [2]*float64{} ||
		composite.EffectiveWeights != (apitypes.EvalWeights{}) || !slices.Equal(composite.DroppedTerms, []string{"cost", "active_time"}) {
		t.Fatalf("zero retained sum: %+v", composite)
	}
	_, _, composite = stats.Describe(nil, labels, stats.WeightUnits{1, 1, 1}, "saved")
	if composite.Status != "unavailable" || composite.Scores != [2]*float64{} ||
		!slices.Equal(composite.DroppedTerms, []string{"quality", "cost", "active_time"}) {
		t.Fatalf("all dropped: %+v", composite)
	}
}

func TestDescribeGenuineZero(t *testing.T) {
	issues := [][2]stats.IssueValues{
		{{CostUSD: value(0), ActiveMS: value(0)}, {CostUSD: value(1), ActiveMS: value(0)}},
	}
	_, _, composite := stats.Describe(issues, labels, stats.WeightUnits{0, 1, 1}, "saved")
	checkScores(t, composite, 1, 0.5)
}

func checkScores(t *testing.T, composite apitypes.EvalComposite, a, b float64) {
	t.Helper()
	for i, want := range [...]float64{a, b} {
		got := composite.Scores[i]
		if got == nil || math.IsNaN(*got) || math.Abs(*got-want) > 1e-12 {
			t.Fatalf("score %s = %v, want %g", labels[i], got, want)
		}
	}
}

func TestDescribeDisjointIssueSupport(t *testing.T) {
	issues := [][2]stats.IssueValues{
		{{Quality: value(5), CostUSD: value(1)}, {}},
		{{}, {Quality: value(3), CostUSD: value(2)}},
	}
	estimates, tradeOff, composite := stats.Describe(issues, labels, stats.WeightUnits{1, 1, 1}, "saved")
	if estimates[0].Quality.Value != nil || estimates[1].CostUSD.Value != nil ||
		len(tradeOff.NonDominated) != 0 || composite.Status != "unavailable" {
		t.Fatalf("disjoint issues cannot support a comparison: %+v / %+v / %+v", estimates, tradeOff, composite)
	}
}
