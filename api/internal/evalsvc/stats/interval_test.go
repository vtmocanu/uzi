package stats_test

import (
	"math"
	"reflect"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalsvc/stats"
)

func TestWilsonSmallSamples(t *testing.T) {
	for _, tc := range []struct {
		passes, n    int
		lower, upper float64
	}{
		{0, 1, 0, .793451},
		{1, 2, .094531, .905469},
		{2, 3, .207660, .938508},
		{3, 3, .438503, 1},
	} {
		got := stats.Wilson(tc.passes, tc.n)
		if math.Abs(got.Lower-tc.lower) > 1e-6 || math.Abs(got.Upper-tc.upper) > 1e-6 {
			t.Errorf("Wilson(%d,%d) = %+v, want [%g,%g]", tc.passes, tc.n, got, tc.lower, tc.upper)
		}
	}
	if stats.Wilson(0, 0) != nil {
		t.Fatal("empty pass rate has an interval")
	}
}

func TestBootstrapPaired(t *testing.T) {
	seed := [32]byte{42}
	for _, tc := range []struct {
		name        string
		differences []float64
		mean        float64
		separated   bool
	}{
		{"two issues", []float64{2, 4}, 3, false},
		{"positive", []float64{1, 2, 3}, 2, true},
		{"negative", []float64{-1, -2, -3}, -2, true},
		{"touches zero", []float64{0, 1, 2}, 1, false},
		{"straddles zero", []float64{-1, 0, 1}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stats.Bootstrap(tc.differences, seed)
			if got.N != len(tc.differences) || got.Mean == nil || *got.Mean != tc.mean ||
				got.Separated() != tc.separated || (got.Interval != nil) != (got.N >= 3) {
				t.Fatalf("unexpected result: %+v", got)
			}
			if !reflect.DeepEqual(got, stats.Bootstrap(tc.differences, seed)) {
				t.Fatal("fixed seed did not reproduce the interval")
			}
		})
	}
}
