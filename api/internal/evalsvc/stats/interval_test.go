package stats_test

import (
	"math"
	"math/big"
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
		differences []int64
		mean        float64
		direction   int
	}{
		{"two issues", []int64{2, 4}, 3, 0},
		{"positive", []int64{1, 2, 3}, 2, 1},
		{"negative", []int64{-1, -2, -3}, -2, -1},
		{"touches zero", []int64{0, 1, 2}, 1, 0},
		{"straddles zero", []int64{-1, 0, 1}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			differences := make([]*big.Rat, 0, len(tc.differences))
			for _, difference := range tc.differences {
				differences = append(differences, big.NewRat(difference, 1))
			}
			got := stats.Bootstrap(differences, seed)
			if got.N != len(differences) || got.Mean == nil || *got.Mean != tc.mean ||
				got.Direction() != tc.direction || (got.Interval != nil) != (got.N >= 3) {
				t.Fatalf("unexpected result: %+v", got)
			}
			if !reflect.DeepEqual(got, stats.Bootstrap(differences, seed)) {
				t.Fatal("fixed seed did not reproduce the interval")
			}
		})
	}
}
