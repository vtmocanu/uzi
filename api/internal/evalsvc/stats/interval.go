// Package stats computes descriptive intervals for eval comparisons.
package stats

import (
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
)

type Interval struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
}

// Wilson returns the two-sided 95% Wilson score interval for a binomial rate.
func Wilson(passes, n int) *Interval {
	if n == 0 {
		return nil
	}
	const z = 1.959963984540054
	p, size := float64(passes)/float64(n), float64(n)
	den := 1 + z*z/size
	center := (p + z*z/(2*size)) / den
	radius := z * math.Sqrt((p*(1-p)+z*z/(4*size))/size) / den
	lower, upper := max(0, center-radius), min(1, center+radius)
	if passes == 0 {
		lower = 0
	}
	if passes == n {
		upper = 1
	}
	return &Interval{Lower: lower, Upper: upper}
}

type Paired struct {
	N         int       `json:"n"`
	Mean      *float64  `json:"mean"`
	Interval  *Interval `json:"interval"`
	direction int
}

// Direction reports the sign of the exact interval when it excludes zero.
func (p Paired) Direction() int {
	return p.direction
}

// Bootstrap resamples whole paired issue differences with replacement.
func Bootstrap(differences []*big.Rat, seed [32]byte) Paired {
	result := Paired{N: len(differences)}
	if len(differences) == 0 {
		return result
	}
	n := big.NewRat(int64(result.N), 1)
	var sum big.Rat
	for _, difference := range differences {
		sum.Add(&sum, difference)
	}
	mean, _ := sum.Quo(&sum, n).Float64()
	result.Mean = &mean
	if result.N < 3 {
		return result
	}
	const draws = 2000
	samples := make([]*big.Rat, draws)
	rng := rand.New(rand.NewChaCha8(seed)) //nolint:gosec // G404: bootstrapping requires reproducible draws from the eval IDs.
	for i := range samples {
		resampled := new(big.Rat)
		for range differences {
			resampled.Add(resampled, differences[rng.IntN(result.N)])
		}
		samples[i] = resampled
	}
	// Sorting and interpolating the sums gives the same endpoints as using
	// resample means. Divide by the common issue count only at the end.
	slices.SortFunc(samples, (*big.Rat).Cmp)
	lower := percentile(samples, 1)  // 1/40 = 2.5%
	upper := percentile(samples, 39) // 39/40 = 97.5%
	if lower.Sign() > 0 {
		result.direction = 1
	} else if upper.Sign() < 0 {
		result.direction = -1
	}
	lowerDisplay, _ := lower.Quo(lower, n).Float64()
	upperDisplay, _ := upper.Quo(upper, n).Float64()
	result.Interval = &Interval{Lower: lowerDisplay, Upper: upperDisplay}
	return result
}

func percentile(sorted []*big.Rat, numerator int) *big.Rat {
	const denominator = 40
	rank := numerator * (len(sorted) - 1)
	i := rank / denominator
	fraction := big.NewRat(int64(rank%denominator), denominator)
	span := new(big.Rat).Sub(sorted[i+1], sorted[i])
	span.Mul(span, fraction)
	return span.Add(sorted[i], span)
}
