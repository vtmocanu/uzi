package stats

import "math/big"

const (
	qualityTerm = iota
	costTerm
	activeTimeTerm
)

// WeightUnits stores each weight in hundredths of the requested 0–100 range.
type WeightUnits [3]int16

type Weights struct {
	Quality    float64 `json:"quality"`
	Cost       float64 `json:"cost"`
	ActiveTime float64 `json:"active_time"`
}

type Estimate struct {
	Value *float64 `json:"value"`
	N     int      `json:"n"`
}

type Estimates struct {
	Quality  Estimate `json:"quality"`
	CostUSD  Estimate `json:"cost_usd"`
	ActiveMS Estimate `json:"active_ms"`
}

// IssueValues holds trial means from the selected snapshot for one issue.
type IssueValues struct {
	Quality  *big.Rat
	CostUSD  *big.Rat
	ActiveMS *big.Rat
	// UnknownCost marks eligible metering evidence with no dollar value.
	UnknownCost bool
}

type TradeOff struct {
	Descriptive        bool     `json:"descriptive"`
	NonDominated       []string `json:"non_dominated"`
	UnknownCost        []string `json:"unknown_cost"`
	UnavailableQuality []string `json:"unavailable_quality"`
}

type Composite struct {
	Descriptive      bool        `json:"descriptive"`
	Status           string      `json:"status"`
	WeightSource     string      `json:"weight_source"`
	Weights          Weights     `json:"weights"`
	EffectiveWeights Weights     `json:"effective_weights"`
	DroppedTerms     []string    `json:"dropped_terms"`
	Scores           [2]*float64 `json:"scores"`
}

type termEstimate struct {
	value *big.Rat
	n     int
}

func (e termEstimate) display() Estimate {
	if e.value == nil {
		return Estimate{}
	}
	value, _ := e.value.Float64()
	return Estimate{Value: &value, N: e.n}
}

type terms [3][2]termEstimate

// Describe computes equal-weight issue estimates and descriptive comparisons.
// Labels and scores follow the same candidate order as each issue pair.
func Describe(issues [][2]IssueValues, labels [2]string, units WeightUnits, source string) ([2]Estimates, TradeOff, Composite) {
	var unknownCost [2]bool
	for _, issue := range issues {
		for side, v := range issue {
			unknownCost[side] = unknownCost[side] || v.UnknownCost
		}
	}
	var unknownCost [2]bool
	for _, issue := range issues {
		for side, v := range issue {
			unknownCost[side] = unknownCost[side] || v.UnknownCost
		}
	}
	values := terms{
		estimateTerm(issues, func(v IssueValues) *big.Rat { return v.Quality }, [2]bool{}),
		estimateTerm(issues, func(v IssueValues) *big.Rat { return v.CostUSD }, unknownCost),
		estimateTerm(issues, func(v IssueValues) *big.Rat { return v.ActiveMS }, [2]bool{}),
	}
	var estimates [2]Estimates
	for side := range estimates {
		estimates[side] = Estimates{
			Quality: values[qualityTerm][side].display(), CostUSD: values[costTerm][side].display(),
			ActiveMS: values[activeTimeTerm][side].display(),
		}
	}
	return estimates, tradeOff(values, labels), composite(values, units, source)
}

func estimateTerm(issues [][2]IssueValues, term func(int, IssueValues) *big.Rat) [2]termEstimate {
	var all, common [2]termEstimate
	for _, issue := range issues {
		a, b := term(0, issue[0]), term(1, issue[1])
		all[0].add(a)
		all[1].add(b)
		if a != nil && b != nil {
			common[0].add(a)
			common[1].add(b)
		}
	}
	// When both candidates have data, compare them on the same issues.
	if all[0].n > 0 && all[1].n > 0 {
		all = common
	}
	for _, e := range all {
		if e.n > 0 {
			e.value.Quo(e.value, big.NewRat(int64(e.n), 1))
		}
	}
	return all
}

func (e *termEstimate) add(value *big.Rat) {
	if value == nil {
		return
	}
	if e.value == nil {
		e.value = new(big.Rat)
	}
	e.value.Add(e.value, value)
	e.n++
}

func tradeOff(values terms, labels [2]string) TradeOff {
	result := TradeOff{
		Descriptive: true, NonDominated: []string{}, UnknownCost: []string{}, UnavailableQuality: []string{},
	}
	for side, label := range labels {
		if label == "" {
			continue
		}
		quality, cost := values[qualityTerm][side].value, values[costTerm][side].value
		if quality == nil {
			result.UnavailableQuality = append(result.UnavailableQuality, label)
		}
		if cost == nil {
			result.UnknownCost = append(result.UnknownCost, label)
		}
		if quality == nil || cost == nil {
			continue
		}
		otherQuality, otherCost := values[qualityTerm][1-side].value, values[costTerm][1-side].value
		if otherQuality != nil && otherCost != nil {
			q, c := otherQuality.Cmp(quality), otherCost.Cmp(cost)
			if q >= 0 && c <= 0 && (q > 0 || c < 0) {
				continue
			}
		}
		result.NonDominated = append(result.NonDominated, label)
	}
	return result
}

func composite(values terms, units WeightUnits, source string) Composite {
	result := Composite{
		Descriptive: true, Status: "unavailable", WeightSource: source, DroppedTerms: []string{},
		Weights: Weights{Quality: float64(units[0]) / 100, Cost: float64(units[1]) / 100, ActiveTime: float64(units[2]) / 100},
	}
	var sum int
	for term, name := range [...]string{"quality", "cost", "active_time"} {
		if values[term][0].value == nil || values[term][1].value == nil {
			result.DroppedTerms = append(result.DroppedTerms, name)
			units[term] = 0
		}
		sum += int(units[term])
	}
	if sum == 0 {
		return result
	}
	result.Status = "available"
	var effective [3]float64
	var scores [2]float64
	for term, units := range units {
		if units == 0 {
			continue
		}
		weight := float64(units) / float64(sum)
		effective[term] = weight
		a, b := values[term][0].value, values[term][1].value
		for side, value := range [...]*big.Rat{a, b} {
			var normalized float64
			if term == qualityTerm {
				score, _ := value.Float64()
				normalized = (score - 1) / 4
			} else {
				normalized = ratioToBest(minRat(a, b), value)
			}
			scores[side] += weight * normalized
		}
	}
	result.EffectiveWeights = Weights{Quality: effective[0], Cost: effective[1], ActiveTime: effective[2]}
	result.Scores = [2]*float64{&scores[0], &scores[1]}
	return result
}

func minRat(a, b *big.Rat) *big.Rat {
	if a.Cmp(b) <= 0 {
		return a
	}
	return b
}

func ratioToBest(best, value *big.Rat) float64 {
	if value.Sign() == 0 {
		return 1
	}
	ratio, _ := new(big.Rat).Quo(best, value).Float64()
	return ratio
}
