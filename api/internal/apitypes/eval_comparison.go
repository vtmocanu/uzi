package apitypes

import (
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

type EvalComparison struct {
	PassRateDifferenceStatus string                     `json:"pass_rate_difference_status"`
	Fingerprint              string                     `json:"fingerprint"`
	EvalIDs                  []uuid.UUID                `json:"eval_ids"`
	ExcludedEvals            []EvalComparisonExclusion  `json:"excluded_evals"`
	Candidates               [2]EvalComparisonCandidate `json:"candidates"`
	Quality                  EvalComparisonMetric       `json:"quality"`
	CostUSD                  EvalComparisonMetric       `json:"cost_usd"`
	ActiveMS                 EvalComparisonMetric       `json:"active_ms"`
	TradeOff                 EvalTradeOff               `json:"trade_off"`
	Composite                EvalComposite              `json:"composite"`
}

type EvalComparisonExclusion struct {
	EvalID uuid.UUID `json:"eval_id"`
	Reason string    `json:"reason"`
}

type EvalComparisonCandidate struct {
	Label                  string                       `json:"label"`
	Fingerprint            string                       `json:"fingerprint"`
	Passes                 int                          `json:"passes"`
	N                      int                          `json:"n"`
	Ungraded               int                          `json:"ungraded"`
	Pending                int                          `json:"pending"`
	PassRate               *float64                     `json:"pass_rate"`
	PassInterval           *EvalInterval                `json:"pass_interval"`
	InfrastructureFailures []uuid.UUID                  `json:"infrastructure_failures"`
	StoppedTrials          []EvalComparisonStoppedTrial `json:"stopped_trials"`
	QualityExcludedTrials  []uuid.UUID                  `json:"quality_excluded_trials"`
	Estimates              EvalEstimates                `json:"estimates"`
}

type EvalComparisonStoppedTrial struct {
	ID     uuid.UUID `json:"id"`
	Reason string    `json:"reason"`
}

type EvalComparisonMetric struct {
	EvalPaired
	Status          string `json:"status"`
	BetterCandidate string `json:"better_candidate,omitempty"`
}

type EvalInterval struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
}

type EvalPaired struct {
	N        int           `json:"n"`
	Mean     *float64      `json:"mean"`
	Interval *EvalInterval `json:"interval"`
}

type EvalWeights struct {
	Quality    float64 `json:"quality"`
	Cost       float64 `json:"cost"`
	ActiveTime float64 `json:"active_time"`
}

type EvalEstimate struct {
	Value *float64 `json:"value"`
	N     int      `json:"n"`
}

type EvalEstimates struct {
	Quality  EvalEstimate `json:"quality"`
	CostUSD  EvalEstimate `json:"cost_usd"`
	ActiveMS EvalEstimate `json:"active_ms"`
}

type EvalTradeOff struct {
	Descriptive        bool     `json:"descriptive"`
	NonDominated       []string `json:"non_dominated"`
	UnknownCost        []string `json:"unknown_cost"`
	UnavailableQuality []string `json:"unavailable_quality"`
}

type EvalComposite struct {
	Descriptive      bool        `json:"descriptive"`
	Status           string      `json:"status"`
	WeightSource     string      `json:"weight_source"`
	Weights          EvalWeights `json:"weights"`
	EffectiveWeights EvalWeights `json:"effective_weights"`
	DroppedTerms     []string    `json:"dropped_terms"`
	Scores           [2]*float64 `json:"scores"`
}

// EvalWeightNumber keeps the exact JSON number for conversion to hundredths.
type EvalWeightNumber json.Number

func (n *EvalWeightNumber) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return errors.New("expected a numeric weight")
	}
	var value json.Number
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*n = EvalWeightNumber(value)
	return nil
}

func (n EvalWeightNumber) MarshalJSON() ([]byte, error) {
	return json.Marshal(json.Number(n))
}

type EvalWeightRequest struct {
	Quality    EvalWeightNumber `json:"quality"`
	Cost       EvalWeightNumber `json:"cost"`
	ActiveTime EvalWeightNumber `json:"active_time"`
}
