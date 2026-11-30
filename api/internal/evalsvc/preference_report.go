package evalsvc

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type PreferenceReport struct {
	Ordinal  int32             `json:"ordinal"`
	Reviewer string            `json:"reviewer"`
	Outcome  string            `json:"outcome"`
	Reason   string            `json:"reason,omitempty"`
	Orders   []PreferenceOrder `json:"orders"`
}

type PreferenceOrder struct {
	Order    int32                       `json:"order"`
	XTrialID *uuid.UUID                  `json:"x_trial_id,omitempty"`
	YTrialID *uuid.UUID                  `json:"y_trial_id,omitempty"`
	RunID    *uuid.UUID                  `json:"run_id,omitempty"`
	Skip     string                      `json:"skip_reason,omitempty"`
	Result   *evalgrade.PreferenceResult `json:"result,omitempty"`
	Usage    json.RawMessage             `json:"usage,omitempty"`
	CostUSD  *json.Number                `json:"cost_usd,omitempty"`
}

type PreferenceTally struct {
	Reviewer  string         `json:"reviewer"`
	Compared  int            `json:"compared"`
	Requested int            `json:"requested"`
	Outcomes  map[string]int `json:"outcomes"`
}

func reportPreferences(ctx context.Context, q *store.Queries, owner uuid.UUID, report *Report) error {
	rows, err := q.ListEvalPreferences(ctx, store.ListEvalPreferencesParams{EvalID: report.ID, OwnerID: owner})
	if err != nil {
		return err
	}
	tallies := map[string]*PreferenceTally{}
	for _, row := range rows {
		evidence := PreferenceOrder{
			Order: row.ComparisonOrder, XTrialID: optionalTrialUUID(row.XTrialID),
			YTrialID: optionalTrialUUID(row.YTrialID), RunID: optionalTrialUUID(row.RunID),
			Skip: row.SkipReason.String, Usage: row.UsageSnapshot,
		}
		if row.Result != nil {
			evidence.Result = new(evalgrade.PreferenceResult)
			if err := json.Unmarshal(row.Result, evidence.Result); err != nil {
				return err
			}
		}
		if row.CostUsd.Valid {
			raw, err := row.CostUsd.MarshalJSON()
			if err != nil {
				return err
			}
			cost := json.Number(raw)
			evidence.CostUSD = &cost
		}
		if row.ComparisonOrder == 1 {
			report.Preferences = append(report.Preferences, PreferenceReport{Ordinal: row.Ordinal, Reviewer: row.Reviewer})
		}
		pair := &report.Preferences[len(report.Preferences)-1]
		pair.Orders = append(pair.Orders, evidence)
		if row.ComparisonOrder == 2 {
			pair.Outcome, pair.Reason = preferenceOutcome(pair.Orders[0], pair.Orders[1], report.Status)
			tally := tallies[row.Reviewer]
			if tally == nil {
				tally = &PreferenceTally{Reviewer: row.Reviewer, Outcomes: make(map[string]int)}
				tallies[row.Reviewer] = tally
			}
			tally.Requested++
			tally.Outcomes[pair.Outcome]++
			switch pair.Outcome {
			case "a", "b", "tie", "inconsistent":
				tally.Compared++
			}
		}
	}
	for _, role := range []string{"lead", "cross"} {
		if tally := tallies[role]; tally != nil {
			report.PreferenceTallies = append(report.PreferenceTallies, *tally)
		}
	}
	return nil
}

func optionalTrialUUID(value pgtype.UUID) *uuid.UUID {
	if !value.Valid {
		return nil
	}
	id := uuid.UUID(value.Bytes)
	return &id
}

func preferenceOutcome(forward, reverse PreferenceOrder, status string) (string, string) {
	for _, order := range []PreferenceOrder{forward, reverse} {
		switch order.Skip {
		case "missing_trial", "trial_failed", "trial_ungraded":
			return "one_sided", order.Skip
		}
	}
	if forward.Result != nil && reverse.Result != nil {
		return evalgrade.FoldPreferences(forward.Result.Preference, reverse.Result.Preference), ""
	}
	for _, order := range []PreferenceOrder{forward, reverse} {
		if order.Skip != "" {
			return "unknown", order.Skip
		}
	}
	switch status {
	case "cancelled", "failed", "completed":
		return "unknown", ""
	default:
		return "pending", ""
	}
}
