package apitypes

import "time"

// Issue #4892: PR merge and close history on the Spend and Quality responses (PRD 4892). The
// numbers come from the recorded PR history (PRD 4691): a PR is (repo, MR); a merge is the PR's
// first merge, counted once ever; a close is counted at most once per PR per bucket. Every
// slice is non-nil on a live response so it serializes as [] and never null.
//
// A stored all-time document built before this field existed has no pr_outcomes member at all;
// that means "not yet computed" and is never zero.

// AnalyticsPROutcomeCountDTO is one series of one bucket. Value is null exactly when Reason is
// set: "not_recorded" (no PR in scope has a history head, so "no tracked PRs" is never shown as
// zero) or "retention_trimmed" (a close bucket wholly before the retention horizon). Coverage is
// one of:
//   - "complete": every event of the bucket falls inside the known recording boundaries;
//   - "partial": the bucket contains the first observation (history_start) or, for closes, the
//     retention horizon, so it can be an undercount;
//   - "pre_tracking": the bucket ends at or before history_start; the value counts every counted
//     event whose event time falls in the bucket (a backdated forge-timed bootstrap, or a later
//     provider-timed or observation-fallback event timed before history_start), so it can be an
//     undercount;
//   - "retention_trimmed": a close bucket ending at or before the retention horizon (value null);
//   - "not_recorded": no PR in scope has a history head (value null).
//
// Coverage "complete" means complete within the known boundaries: the retention policy history
// is unknown, see the retention_policy_history_unknown limitation.
type AnalyticsPROutcomeCountDTO struct {
	Value    *int64  `json:"value"`
	Reason   *string `json:"reason"`
	Coverage string  `json:"coverage"`
}

// AnalyticsPROutcomeBucketDTO is one bucket of PR outcomes, aligned with the envelope's buckets
// by Index. Merged counts the PRs whose first merge is dated in the bucket; Closed counts the PRs
// with at least one close in it.
type AnalyticsPROutcomeBucketDTO struct {
	Index  int                        `json:"index"`
	Merged AnalyticsPROutcomeCountDTO `json:"merged"`
	Closed AnalyticsPROutcomeCountDTO `json:"closed"`
}

// AnalyticsPRTimeSourcesDTO splits a counted total by where the event time came from: the
// forge's own time (Provider) or the time the event was observed (ObservationFallback).
type AnalyticsPRTimeSourcesDTO struct {
	Provider            int64 `json:"provider"`
	ObservationFallback int64 `json:"observation_fallback"`
}

// AnalyticsPRBootstrapWithoutTimeDTO counts the observation-only bootstrap events that are
// excluded from the series: a PR first seen already merged (or closed) with no forge time, whose
// only time is when watching started.
type AnalyticsPRBootstrapWithoutTimeDTO struct {
	Merged int64 `json:"merged"`
	Closed int64 `json:"closed"`
}

// AnalyticsPROutcomesDTO is the PR merge and close history of a window. HistoryStart is the
// first observation over the PRs in scope (null when none has a history head); ClosedStart is
// the later of HistoryStart and the retention horizon: the reported coverage boundary for
// closes, not a guarantee that every later close is stored (HistoryStart itself when retention
// is off; null when HistoryStart is null).
// Limitations is the closed set of coverage limit codes; it always names
// retention_policy_history_unknown.
type AnalyticsPROutcomesDTO struct {
	HistoryStart         *time.Time                         `json:"history_start"`
	ClosedStart          *time.Time                         `json:"closed_start"`
	Buckets              []AnalyticsPROutcomeBucketDTO      `json:"buckets"`
	MergedTimeSources    AnalyticsPRTimeSourcesDTO          `json:"merged_time_sources"`
	ClosedTimeSources    AnalyticsPRTimeSourcesDTO          `json:"closed_time_sources"`
	BootstrapWithoutTime AnalyticsPRBootstrapWithoutTimeDTO `json:"bootstrap_without_time"`
	Limitations          []string                           `json:"limitations"`
}
