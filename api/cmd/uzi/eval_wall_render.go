package main

// eval_wall_render.go renders the eval view's trial wall limit additions (issue #5142): the limit after the
// owner's extensions, one row per extension with its delivery, and how much of its limit each running trial
// has used. The fields are decoded apart from the rest of the view, so a view with an unexpected shape in
// them loses only these rows and still prints everything else.

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

type evalWallExtension struct {
	Seconds   int64  `json:"seconds"`
	CreatedAt string `json:"created_at"`
	Delivery  string `json:"delivery"`
}

type evalWallTrial struct {
	ID        string `json:"id"`
	Candidate string `json:"candidate"`
	Ordinal   int64  `json:"ordinal"`
	TimeLimit *struct {
		WallSeconds       int64  `json:"wall_seconds"`
		UsedPercent       int64  `json:"used_percent"`
		NearLimit         bool   `json:"near_limit"`
		ExtensionDelivery string `json:"extension_delivery"`
	} `json:"time_limit"`
}

type evalWallView struct {
	WallExtensions   []evalWallExtension `json:"wall_extensions"`
	EffectiveSeconds *int64              `json:"effective_trial_wall_seconds"`
	Trials           []evalWallTrial     `json:"trials"`
}

// evalWallDuration renders a number of seconds as a duration (3h0m0s). A value too large for a
// time.Duration prints as plain seconds instead of overflowing.
func evalWallDuration(seconds int64) string {
	if seconds > math.MaxInt64/int64(time.Second) || seconds < math.MinInt64/int64(time.Second) {
		return fmt.Sprintf("%ds", seconds)
	}
	return (time.Duration(seconds) * time.Second).String()
}

// evalWallRows is the rows the eval table gains for the trial wall limit, in reading order: the limit
// after extensions, each extension, then each running trial's use of its limit. evalID is the eval's own id,
// so the near-limit hint is a command that can be run as printed once a duration is chosen.
func evalWallRows(body []byte, evalID string) [][]string {
	var view evalWallView
	if json.Unmarshal(body, &view) != nil {
		return nil
	}
	var rows [][]string
	if len(view.WallExtensions) > 0 && view.EffectiveSeconds != nil {
		rows = append(rows, []string{"Extended trial time limit", evalWallDuration(*view.EffectiveSeconds)})
	}
	for _, ext := range view.WallExtensions {
		text := fmt.Sprintf("+%s at %s", evalWallDuration(ext.Seconds), evalWallTime(ext.CreatedAt))
		if ext.Delivery != "" {
			text += " (" + ext.Delivery + ")"
		}
		rows = append(rows, []string{"Limit extension", text})
	}
	for _, trial := range view.Trials {
		limit := trial.TimeLimit
		if limit == nil {
			continue
		}
		text := fmt.Sprintf("%d%% of %s", limit.UsedPercent, evalWallDuration(limit.WallSeconds))
		if limit.NearLimit {
			text += " (near limit)"
		}
		if limit.ExtensionDelivery == "pending" || limit.ExtensionDelivery == "failed" {
			text += " · extension " + limit.ExtensionDelivery
		}
		if limit.NearLimit {
			text += " · extend: uzi eval extend " + evalID + " --by <duration>"
		}
		rows = append(rows, []string{"Trial " + evalTrialLabel(trial) + " time used", text})
	}
	return rows
}

// evalTrialLabel names a trial by its candidate and ordinal (a#1), falling back to its id.
func evalTrialLabel(trial evalWallTrial) string {
	label := trial.Candidate
	if label != "" && trial.Ordinal > 0 {
		label += fmt.Sprintf("#%d", trial.Ordinal)
	}
	if label == "" {
		return trial.ID
	}
	return label
}

// evalWallTime renders a server timestamp in UTC, or the text itself when it is not one.
func evalWallTime(raw string) string {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return raw
	}
	return t.UTC().Format(time.RFC3339)
}
