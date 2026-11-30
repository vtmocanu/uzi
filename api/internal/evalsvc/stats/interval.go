// Package stats computes descriptive intervals for eval comparisons.
package stats

import (
	"math"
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
	N        int       `json:"n"`
	Mean     *float64  `json:"mean"`
	Interval *Interval `json:"interval"`
}

func (p Paired) Separated() bool {
	return p.N >= 3 && p.Interval != nil && (p.Interval.Lower > 0 || p.Interval.Upper < 0)
}

// Bootstrap resamples whole paired issue differences with replacement.
func Bootstrap(differences []float64, seed [32]byte) Paired {
	result := Paired{N: len(differences)}
	if len(differences) == 0 {
		return result
	}
	n := float64(len(differences))
	var sum float64
	for _, difference := range differences {
		sum += difference
	}
	mean := sum / n
	result.Mean = &mean
	if result.N < 3 {
		return result
	}
	const draws = 2000
	samples := make([]float64, draws)
	rng := rand.New(rand.NewChaCha8(seed)) //nolint:gosec // G404: bootstrapping requires reproducible draws for the published seed.
	for i := range samples {
		var resampled float64
		for range differences {
			resampled += differences[rng.IntN(result.N)]
		}
		samples[i] = resampled / n
	}
	slices.Sort(samples)
	result.Interval = &Interval{Lower: percentile(samples, 0.025), Upper: percentile(samples, 0.975)}
	return result
}

func percentile(sorted []float64, p float64) float64 {
	rank := p * float64(len(sorted)-1)
	i := int(rank)
	return sorted[i] + (rank-float64(i))*(sorted[i+1]-sorted[i])
}
