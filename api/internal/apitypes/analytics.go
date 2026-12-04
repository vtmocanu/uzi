package apitypes

import "time"

// Issues #4684, #4685, #4729, #4730 and #4731: wire DTOs of the scoped usage analytics API
// (GET /api/analytics/{options,spend,reliability,capacity,quality,flow} and GET /api/admin/analytics/{options,spend,reliability,capacity,quality,flow}).
//
// Conventions shared by every type below:
//   - Dollar amounts (cost_usd, numerator_usd and ratio values) are float64 converted from the
//     exact numeric strings the store returns; the tolerance of any sum over them is 1e-6 USD.
//     They are a recorded-spend figure, not a bill.
//   - A nullable measure, rate or ratio that is null travels with a reason (for example
//     no_completed_delivery_runs, no_merged_prs, no_applicable_runs, no_input_tokens,
//     no_finished_runs, not_applicable). Nullable metadata fields are null without a reason and
//     say so on the field, for example history_start, limitations[].runs, filters.repo and
//     filters.harness, excluded_kind_selected, identity user_id and email, and set_state.
//   - "index" in a cell is the zero-based position in the response's buckets (or rolling) array.
//   - Timestamps are UTC RFC 3339.

// AnalyticsScopeDTO names whose runs a response covers: the route that served it and the
// user it is scoped to ("all" on an admin response that spans every user, else a user id).
type AnalyticsScopeDTO struct {
	// Route is "owner" (the caller's own runs) or "admin".
	Route string `json:"route"`
	User  string `json:"user"`
}

// AnalyticsBucketDTO is one half-open calendar bucket [start, end) labelled by a civil date
// in the response's timezone. Partial is true for the bucket that ends at generated_at.
type AnalyticsBucketDTO struct {
	Label   string    `json:"label"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Partial bool      `json:"partial"`
}

// AnalyticsRollingDTO is the seven-day rolling range aligned with the bucket of the same
// index. Partial is true when its seven days are not fully covered by history.
type AnalyticsRollingDTO struct {
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Partial bool      `json:"partial"`
}

// AnalyticsEnvelopeDTO is the calendar every Spend panel is indexed against.
type AnalyticsEnvelopeDTO struct {
	Scope       AnalyticsScopeDTO `json:"scope"`
	GeneratedAt time.Time         `json:"generated_at"`
	// Window is 7d, 30d, 90d or all. Timezone is the IANA name the calendar was computed in.
	Window   string    `json:"window"`
	Timezone string    `json:"timezone"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	// PreviousFrom and PreviousTo are absent for window=all.
	PreviousFrom *time.Time `json:"previous_from,omitempty"`
	PreviousTo   *time.Time `json:"previous_to,omitempty"`
	// HistoryStart is the start of the ISO week of the scope's earliest matching run; null
	// when the scope has none.
	HistoryStart *time.Time `json:"history_start"`
	// BucketWidthDays is 1 for day buckets and 7 times the week count for window=all.
	BucketWidthDays int                   `json:"bucket_width_days"`
	Buckets         []AnalyticsBucketDTO  `json:"buckets"`
	Rolling         []AnalyticsRollingDTO `json:"rolling"`
}

// AnalyticsRepoOptionDTO is one repo the caller may filter by.
type AnalyticsRepoOptionDTO struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// AnalyticsRepoOptionsDTO is the repo list, capped at 200 items. Truncated is true when more
// exist; a valid repo that was cut off is still accepted as a filter.
type AnalyticsRepoOptionsDTO struct {
	Items     []AnalyticsRepoOptionDTO `json:"items"`
	Truncated bool                     `json:"truncated"`
}

// AnalyticsUserOptionDTO is one user an admin may scope to.
type AnalyticsUserOptionDTO struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// AnalyticsUserOptionsDTO is the user list, capped at 200 items like the repo list.
type AnalyticsUserOptionsDTO struct {
	Items     []AnalyticsUserOptionDTO `json:"items"`
	Truncated bool                     `json:"truncated"`
}

// AnalyticsOptionsDTO is the filter vocabulary for the caller's scope.
type AnalyticsOptionsDTO struct {
	Scope       AnalyticsScopeDTO `json:"scope"`
	GeneratedAt time.Time         `json:"generated_at"`
	// SelectedUser is "all" for an admin response spanning every user, else the user id.
	SelectedUser string                  `json:"selected_user"`
	Repos        AnalyticsRepoOptionsDTO `json:"repos"`
	// Users is null with UsersReason "not_applicable" on the owner route.
	Users       *AnalyticsUserOptionsDTO `json:"users"`
	UsersReason *string                  `json:"users_reason"`
	Windows     []string                 `json:"windows"`
	Kinds       []string                 `json:"kinds"`
	Harnesses   []string                 `json:"harnesses"`
	Splits      []string                 `json:"splits"`
	Breakdowns  []string                 `json:"breakdowns"`
}

// AnalyticsDisclosureDTO counts DISTINCT runs by run-level cost status. Incomplete is true
// when any run is not metered, so the dollars cannot be read as the full cost.
type AnalyticsDisclosureDTO struct {
	Metered      int64 `json:"metered"`
	Subscription int64 `json:"subscription"`
	Unreported   int64 `json:"unreported"`
	Missing      int64 `json:"missing"`
	Incomplete   bool  `json:"incomplete"`
}

// AnalyticsCoverageDTO is metered runs over applicable non-chat runs; value is null with
// reason no_applicable_runs for an empty population.
type AnalyticsCoverageDTO struct {
	Metered    int64    `json:"metered"`
	Applicable int64    `json:"applicable"`
	Value      *float64 `json:"value"`
	Reason     *string  `json:"reason"`
}

// AnalyticsSpendBlockDTO is the spend aggregate every grouping level shares. Runs is the
// number of DISTINCT applicable non-chat runs behind it.
type AnalyticsSpendBlockDTO struct {
	CostUSD             float64                `json:"cost_usd"`
	InputTokens         int64                  `json:"input_tokens"`
	CacheReadTokens     int64                  `json:"cache_read_tokens"`
	CacheCreationTokens int64                  `json:"cache_creation_tokens"`
	OutputTokens        int64                  `json:"output_tokens"`
	Runs                int64                  `json:"runs"`
	Disclosure          AnalyticsDisclosureDTO `json:"disclosure"`
	Coverage            AnalyticsCoverageDTO   `json:"coverage"`
}

// AnalyticsSpendCellDTO is one bucket's spend aggregate.
type AnalyticsSpendCellDTO struct {
	Index int `json:"index"`
	AnalyticsSpendBlockDTO
}

// AnalyticsSpendTotalsDTO holds the current window and, for bounded windows only, the previous one.
type AnalyticsSpendTotalsDTO struct {
	Current  AnalyticsSpendBlockDTO  `json:"current"`
	Previous *AnalyticsSpendBlockDTO `json:"previous,omitempty"`
}

// AnalyticsSplitGroupDTO is one ranked group: ranks 1..5, then Other (is_other, no key).
// Label is the user email or repo path, and ID the user or repo id; both are null when the
// dimension has none or the repo is not revealed (key "inaccessible_repo").
type AnalyticsSplitGroupDTO struct {
	Rank    int                     `json:"rank"`
	IsOther bool                    `json:"is_other"`
	Key     *string                 `json:"key"`
	Label   *string                 `json:"label"`
	ID      *string                 `json:"id"`
	Totals  AnalyticsSpendBlockDTO  `json:"totals"`
	Buckets []AnalyticsSpendCellDTO `json:"buckets"`
}

// AnalyticsSplitDTO is the grouped spend. For dimension usage_model a run counts in every
// model it used, so group counts and disclosures are not additive (non_additive).
type AnalyticsSplitDTO struct {
	Dimension   string                   `json:"dimension"`
	NonAdditive bool                     `json:"non_additive"`
	Groups      []AnalyticsSplitGroupDTO `json:"groups"`
}

// AnalyticsRatioDTO is a numerator, a denominator and their quotient in dollars. Value is
// null with a reason when the denominator is zero. Disclosure covers the numerator's runs.
type AnalyticsRatioDTO struct {
	NumeratorUSD float64                `json:"numerator_usd"`
	Denominator  int64                  `json:"denominator"`
	Value        *float64               `json:"value"`
	Reason       *string                `json:"reason"`
	Disclosure   AnalyticsDisclosureDTO `json:"disclosure"`
}

// AnalyticsRatioCellDTO is a ratio at one bucket (or rolling) index.
type AnalyticsRatioCellDTO struct {
	Index int `json:"index"`
	AnalyticsRatioDTO
}

// AnalyticsRatioPanelDTO is a ratio's headline, previous headline (absent for window=all),
// per-bucket cells and seven-day rolling points.
type AnalyticsRatioPanelDTO struct {
	Current  AnalyticsRatioDTO       `json:"current"`
	Previous *AnalyticsRatioDTO      `json:"previous,omitempty"`
	Buckets  []AnalyticsRatioCellDTO `json:"buckets"`
	Rolling  []AnalyticsRatioCellDTO `json:"rolling"`
}

// AnalyticsCacheReadDTO is read / (input + read + creation) over the window's non-chat runs.
// It is a recorded ratio, not proven savings.
type AnalyticsCacheReadDTO struct {
	CacheReadTokens     int64                  `json:"cache_read_tokens"`
	InputTokens         int64                  `json:"input_tokens"`
	CacheCreationTokens int64                  `json:"cache_creation_tokens"`
	Denominator         int64                  `json:"denominator"`
	Value               *float64               `json:"value"`
	Reason              *string                `json:"reason"`
	Disclosure          AnalyticsDisclosureDTO `json:"disclosure"`
}

// AnalyticsTopRunDTO is one of the most expensive runs of the window. repo_key is the repo
// id, "no_repo" or "inaccessible_repo"; repo_id and repo_path are null unless revealed.
// issue_iid, issue_title and mr_iid are null when withheld (inaccessible_repo: all three;
// no_repo: the numbers) or when none is recorded (an unbound CI fix has no mr_iid). A
// stored empty title is "". issue_title is the run's stored title, untruncated: render it
// as plain text. issue_iid is the internal number; links go through the issue-key/URL
// contract.
type AnalyticsTopRunDTO struct {
	RunID               string    `json:"run_id"`
	Kind                string    `json:"kind"`
	Harness             string    `json:"harness"`
	RunStatus           string    `json:"run_status"`
	UsageStatus         string    `json:"usage_status"`
	PrimaryModel        string    `json:"primary_model"`
	CreatedAt           time.Time `json:"created_at"`
	CostUSD             float64   `json:"cost_usd"`
	InputTokens         int64     `json:"input_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
	OutputTokens        int64     `json:"output_tokens"`
	RepoKey             string    `json:"repo_key"`
	RepoID              *string   `json:"repo_id"`
	RepoPath            *string   `json:"repo_path"`
	IssueIID            *int64    `json:"issue_iid"`
	IssueTitle          *string   `json:"issue_title"`
	MRIID               *int64    `json:"mr_iid"`
	UserID              string    `json:"user_id"`
	UserEmail           string    `json:"user_email"`
}

// AnalyticsNullableNumberDTO is a number that is null with a reason when undefined.
type AnalyticsNullableNumberDTO struct {
	Value  *float64 `json:"value"`
	Reason *string  `json:"reason"`
}

// AnalyticsOutcomesDTO are the finished-run outcome classes; failed excludes plan_rejected
// and base_diverged, which are their own classes.
type AnalyticsOutcomesDTO struct {
	Completed    int64 `json:"completed"`
	Cancelled    int64 `json:"cancelled"`
	PlanRejected int64 `json:"plan_rejected"`
	BaseDiverged int64 `json:"base_diverged"`
	Failed       int64 `json:"failed"`
}

// AnalyticsBreakdownRowDTO is one ranked row (ranks 1..50, then Other with no key). Each
// run is counted once in exactly one row.
type AnalyticsBreakdownRowDTO struct {
	Rank    int     `json:"rank"`
	IsOther bool    `json:"is_other"`
	Key     *string `json:"key"`
	Label   *string `json:"label"`
	ID      *string `json:"id"`
	AnalyticsSpendBlockDTO
	// Finished is completed + cancelled + plan_rejected + base_diverged + failed.
	Finished        int64                      `json:"finished"`
	Outcomes        AnalyticsOutcomesDTO       `json:"outcomes"`
	FailureRate     AnalyticsNullableNumberDTO `json:"failure_rate"`
	CompletionRatio AnalyticsNullableNumberDTO `json:"completion_ratio"`
	CostShare       AnalyticsNullableNumberDTO `json:"cost_share"`
	// ElapsedP50Seconds and ElapsedP90Seconds are percentiles of finished-or-last-status time
	// minus creation time, in seconds.
	ElapsedP50Seconds AnalyticsNullableNumberDTO `json:"elapsed_p50_seconds"`
	ElapsedP90Seconds AnalyticsNullableNumberDTO `json:"elapsed_p90_seconds"`
	// MergedPRs is the number of distinct witnessed merged PRs referenced by the row's runs.
	MergedPRs int64 `json:"merged_prs"`
}

// AnalyticsBreakdownDTO is the ranked breakdown table.
type AnalyticsBreakdownDTO struct {
	Dimension string                     `json:"dimension"`
	Rows      []AnalyticsBreakdownRowDTO `json:"rows"`
}

// Issue #4685: the Reliability response (GET /api/analytics/reliability and
// GET /api/admin/analytics/reliability). It reuses the envelope, outcome classes and nullable
// number above. A failure rate is failed / finished and is never suppressed for a small sample
// (null with no_finished_runs only when nothing finished); a breakdown row or rolling point over
// fewer than five finished runs carries null with insufficient_runs and keeps its raw counts.

// AnalyticsReliabilityBlockDTO is the outcome aggregate of one population. Finished is
// completed + cancelled + plan_rejected + base_diverged + failed; in-flight runs are in no
// finished figure. RequeuedRuns counts runs whose retained requeue count is above zero.
type AnalyticsReliabilityBlockDTO struct {
	Finished     int64                      `json:"finished"`
	Outcomes     AnalyticsOutcomesDTO       `json:"outcomes"`
	FailureRate  AnalyticsNullableNumberDTO `json:"failure_rate"`
	RequeuedRuns int64                      `json:"requeued_runs"`
}

// AnalyticsReliabilityTotalsDTO holds the current window and, for bounded windows only, the previous one.
type AnalyticsReliabilityTotalsDTO struct {
	Current  AnalyticsReliabilityBlockDTO  `json:"current"`
	Previous *AnalyticsReliabilityBlockDTO `json:"previous,omitempty"`
}

// AnalyticsReliabilityCellDTO is one bucket's finished count and outcome classes.
type AnalyticsReliabilityCellDTO struct {
	Index    int                  `json:"index"`
	Finished int64                `json:"finished"`
	Outcomes AnalyticsOutcomesDTO `json:"outcomes"`
}

// AnalyticsReliabilityCauseDTO is one ranked failure origin: ranks 1..5, then Other (is_other,
// no origin). Share is runs / the window's failed runs.
type AnalyticsReliabilityCauseDTO struct {
	Rank    int     `json:"rank"`
	IsOther bool    `json:"is_other"`
	Origin  *string `json:"origin"`
	Runs    int64   `json:"runs"`
	Share   float64 `json:"share"`
}

// AnalyticsReliabilityCausesDTO groups the window's failed runs by failure origin; the item
// runs sum to Failed. Failed excludes plan_rejected and base_diverged, which are their own classes.
type AnalyticsReliabilityCausesDTO struct {
	Failed int64                          `json:"failed"`
	Items  []AnalyticsReliabilityCauseDTO `json:"items"`
}

// AnalyticsReliabilityPointDTO is one seven-day rolling range: the real finished and failed
// counts and a rate that is null with a reason (insufficient_runs below five finished runs,
// not_applicable when the filters select no delivery kind).
type AnalyticsReliabilityPointDTO struct {
	Index    int      `json:"index"`
	Finished int64    `json:"finished"`
	Failed   int64    `json:"failed"`
	Value    *float64 `json:"value"`
	Reason   *string  `json:"reason"`
}

// AnalyticsReliabilityHarnessSeriesDTO is one harness's rolling points, one per rolling range.
type AnalyticsReliabilityHarnessSeriesDTO struct {
	Harness string                         `json:"harness"`
	Points  []AnalyticsReliabilityPointDTO `json:"points"`
}

// AnalyticsReliabilityRollingDTO is the overall rolling failure rate and one series per harness.
type AnalyticsReliabilityRollingDTO struct {
	Overall   []AnalyticsReliabilityPointDTO         `json:"overall"`
	Harnesses []AnalyticsReliabilityHarnessSeriesDTO `json:"harnesses"`
}

// AnalyticsReliabilityRowDTO is one ranked breakdown row (ranks 1..50 by finished runs, then
// Other with no key). Each run is counted once in exactly one row. N is the row's finished
// runs. Label and ID are the user email and id, or the repo path and id; null otherwise, and
// for a repo the caller may not see (key "inaccessible_repo").
type AnalyticsReliabilityRowDTO struct {
	Rank         int                        `json:"rank"`
	IsOther      bool                       `json:"is_other"`
	Key          *string                    `json:"key"`
	Label        *string                    `json:"label"`
	ID           *string                    `json:"id"`
	N            int64                      `json:"n"`
	Outcomes     AnalyticsOutcomesDTO       `json:"outcomes"`
	FailureRate  AnalyticsNullableNumberDTO `json:"failure_rate"`
	RequeuedRuns int64                      `json:"requeued_runs"`
}

// AnalyticsReliabilityBreakdownDTO is the ranked breakdown table.
type AnalyticsReliabilityBreakdownDTO struct {
	Dimension string                       `json:"dimension"`
	Rows      []AnalyticsReliabilityRowDTO `json:"rows"`
}

// AnalyticsReliabilityLatestFailureDTO is the scope's most recent failure over its lifetime
// (not bounded by the window), restricted by the repo, harness and delivery-kind filters.
// CompletedSinceLastFailure counts completed runs of the same scope after FailedAt.
type AnalyticsReliabilityLatestFailureDTO struct {
	FailedAt                  time.Time `json:"failed_at"`
	Origin                    string    `json:"origin"`
	RunID                     string    `json:"run_id"`
	UserID                    string    `json:"user_id"`
	CompletedSinceLastFailure int64     `json:"completed_since_last_failure"`
}

// AnalyticsReliabilityNeedsLandingDTO counts the window's failed runs that left recoverable
// work (a human-landable failure origin plus an available capture or a preserved patch). Caveat
// is always "work_may_already_have_landed": the work may have been landed by other means.
type AnalyticsReliabilityNeedsLandingDTO struct {
	Runs   int64  `json:"runs"`
	Caveat string `json:"caveat"`
}

// AnalyticsReliabilitySupportingLatestDTO is one supporting kind's most recent failure over its
// lifetime (not bounded by the window), restricted by the repo and harness filters.
type AnalyticsReliabilitySupportingLatestDTO struct {
	FailedAt time.Time `json:"failed_at"`
	RunID    string    `json:"run_id"`
	Origin   string    `json:"origin"`
	UserID   string    `json:"user_id"`
}

// AnalyticsReliabilitySupportingKindDTO is one supporting run kind's failures. Finished and
// Failed count the window's terminal runs of that kind (the created_at cohort, the same failure
// predicate as the delivery figures); Latest is its lifetime latest failure, null when the scope
// has none. None of these numbers is part of any delivery figure.
type AnalyticsReliabilitySupportingKindDTO struct {
	Kind     string                                   `json:"kind"`
	Finished int64                                    `json:"finished"`
	Failed   int64                                    `json:"failed"`
	Latest   *AnalyticsReliabilitySupportingLatestDTO `json:"latest"`
}

// AnalyticsReliabilitySupportingFailuresDTO lists the supporting kinds the request's kind
// filter selects, in the fixed order cross_check, judge, chat, eval_trial, eval_grade, eval_holdout. Kinds
// is empty, never null, when the filter selects none.
type AnalyticsReliabilitySupportingFailuresDTO struct {
	Kinds []AnalyticsReliabilitySupportingKindDTO `json:"kinds"`
}

// AnalyticsReliabilityDTO is the Reliability response: the calendar envelope plus every panel.
// Applicable is false, with Reason "supporting_kinds_only", when the kind filter selects no
// delivery kind: every delivery count is then zero and every rate null with reason
// "not_applicable", which is not a zero failure rate. SupportingFailures is still populated then.
type AnalyticsReliabilityDTO struct {
	AnalyticsEnvelopeDTO
	// SelectedUser matches the options response: "all" for an admin response spanning every
	// user, else the user id (the caller on the owner route).
	SelectedUser string                        `json:"selected_user"`
	Applicable   bool                          `json:"applicable"`
	Reason       *string                       `json:"reason"`
	Totals       AnalyticsReliabilityTotalsDTO `json:"totals"`
	// Series is the outcome count per bucket: series[i] is the cell of buckets[i].
	Series []AnalyticsReliabilityCellDTO `json:"series"`
	Causes AnalyticsReliabilityCausesDTO `json:"causes"`
	// RollingFailureRate points are aligned with the envelope's rolling ranges.
	RollingFailureRate AnalyticsReliabilityRollingDTO   `json:"rolling_failure_rate"`
	Breakdown          AnalyticsReliabilityBreakdownDTO `json:"breakdown"`
	// LatestFailure is null when the scope has no failure (never a zero timestamp).
	LatestFailure *AnalyticsReliabilityLatestFailureDTO `json:"latest_failure"`
	NeedsLanding  AnalyticsReliabilityNeedsLandingDTO   `json:"needs_landing"`
	// SupportingFailures is the per-supporting-kind failure panel (issue #4898), never folded into
	// a delivery figure. Always present on a live response; absent on a stored all-time document
	// built before it existed.
	SupportingFailures *AnalyticsReliabilitySupportingFailuresDTO `json:"supporting_failures,omitempty"`
}

// AnalyticsSpendDTO is the Spend response: the calendar envelope plus every panel. Chat runs
// are untracked: they appear only in UntrackedChatRuns and in no cost, token or ratio figure.
type AnalyticsSpendDTO struct {
	AnalyticsEnvelopeDTO
	// SelectedUser matches the options response: "all" for an admin response spanning every
	// user, else the user id (the caller on the owner route).
	SelectedUser      string                  `json:"selected_user"`
	UntrackedChatRuns int64                   `json:"untracked_chat_runs"`
	Totals            AnalyticsSpendTotalsDTO `json:"totals"`
	// Series is the ungrouped spend per bucket: series[i] is the cell of buckets[i].
	Series              []AnalyticsSpendCellDTO `json:"series"`
	Split               AnalyticsSplitDTO       `json:"split"`
	CostPerCompletedRun AnalyticsRatioPanelDTO  `json:"cost_per_completed_run"`
	CostPerMergedPR     AnalyticsRatioPanelDTO  `json:"cost_per_merged_pr"`
	CacheRead           AnalyticsCacheReadDTO   `json:"cache_read"`
	TopRuns             []AnalyticsTopRunDTO    `json:"top_runs"`
	Breakdown           AnalyticsBreakdownDTO   `json:"breakdown"`
	// PROutcomes is the PR merge and close history of the window (issue #4892). A live response
	// always carries it; a stored all-time document built before the upgrade has none, which
	// means "not yet computed".
	PROutcomes *AnalyticsPROutcomesDTO `json:"pr_outcomes,omitempty"`
}

// AnalyticsSnapshotMetaDTO describes a stored (precomputed) analytics document: when the build
// that produced it took its snapshot, and whether it is older than twice the configured build
// interval (a missed or failing build), so the SPA can say the figures are stale (issue #4771).
type AnalyticsSnapshotMetaDTO struct {
	GeneratedAt time.Time `json:"generated_at"`
	Stale       bool      `json:"stale"`
}

// AnalyticsSpendSnapshotDTO is the admin all-users all-time Spend response served from a stored
// document: the live Spend body plus a trailing snapshot member (issue #4771).
type AnalyticsSpendSnapshotDTO struct {
	AnalyticsSpendDTO
	Snapshot AnalyticsSnapshotMetaDTO `json:"snapshot"`
}

// Issue #4731: the Capacity response (GET /api/analytics/capacity and GET
// /api/admin/analytics/capacity). Every slice is non-null on the wire. A null value always
// travels with a reason from the closed set zero_duration_bucket, zero_duration_range,
// no_applicable_runs, not_tracked (and, on a gauge, gauge_unavailable,
// vault_status_unavailable, not_selected). A null value of the sampled slot series (issue #4893)
// has a reason from the same closed set, extended with no_samples, no_capacity_samples,
// no_use_samples, zero_denominator, outside_retention and before_first_sample; its effective scope
// carries worker_samples_not_attributable.

// AnalyticsCapacityFiltersDTO echoes the selectors the historical measures were computed with.
type AnalyticsCapacityFiltersDTO struct {
	// Repo is the authorized repo filter, null when none was given.
	Repo *string `json:"repo"`
	// Harness is claude or codex, null when none was given.
	Harness *string `json:"harness"`
	// Kinds are the run kinds the measures cover. Chat is never in the list: chat runs are
	// outside the ordinary-work population (see ExcludedKindSelected).
	Kinds []string `json:"kinds"`
}

// AnalyticsCapacityPopulationDTO counts the retained-interval population behind the occupancy
// series. Candidates is the sum of WithInterval, WithoutStart and InvalidInterval.
type AnalyticsCapacityPopulationDTO struct {
	Candidates             int64 `json:"candidates"`
	WithInterval           int64 `json:"with_interval"`
	WithoutStart           int64 `json:"without_start"`
	InvalidInterval        int64 `json:"invalid_interval"`
	EndFromStatusSince     int64 `json:"end_from_status_since"`
	Ongoing                int64 `json:"ongoing"`
	CrossCheckKindIncluded int64 `json:"cross_check_kind_included"`
}

// AnalyticsCapacityLimitationDTO is one disclosed limit of the occupancy series. Code is from a
// closed set; Runs is the number of runs the limit applies to, null when it is a property of
// the method rather than of a counted subset.
type AnalyticsCapacityLimitationDTO struct {
	Code string `json:"code"`
	Runs *int64 `json:"runs"`
}

// AnalyticsCapacityOccupancyCellDTO is one range's integral: RunSeconds is the time integral of
// the number of concurrent run intervals and AverageConcurrentRuns is RunSeconds over
// DurationSeconds, null with a reason when the duration is zero.
type AnalyticsCapacityOccupancyCellDTO struct {
	RunSeconds            float64  `json:"run_seconds"`
	DurationSeconds       float64  `json:"duration_seconds"`
	AverageConcurrentRuns *float64 `json:"average_concurrent_runs"`
	Reason                *string  `json:"reason"`
}

// AnalyticsCapacityOccupancyBucketDTO is the cell of the envelope bucket at Index.
type AnalyticsCapacityOccupancyBucketDTO struct {
	Index int `json:"index"`
	AnalyticsCapacityOccupancyCellDTO
}

// AnalyticsCapacityOccupancyDTO is the interval-overlap series: one retained interval per
// ordinary run, from its first start to its retained end (or generated_at while it is not
// finished). It is an elapsed envelope, not exact execution, and has no slot denominator,
// percentage or clamp. TimeBasis is "interval_overlap" and Unit "average_concurrent_runs".
type AnalyticsCapacityOccupancyDTO struct {
	TimeBasis   string                                `json:"time_basis"`
	Unit        string                                `json:"unit"`
	Population  AnalyticsCapacityPopulationDTO        `json:"population"`
	Limitations []AnalyticsCapacityLimitationDTO      `json:"limitations"`
	Window      AnalyticsCapacityOccupancyCellDTO     `json:"window"`
	Buckets     []AnalyticsCapacityOccupancyBucketDTO `json:"buckets"`
}

// AnalyticsCapacityUsageWaitCellDTO counts the runs created in the range (N) and those whose
// retained limit_wait_count is above zero (Count). Share is Count over N, null with
// no_applicable_runs when N is zero.
type AnalyticsCapacityUsageWaitCellDTO struct {
	Count  int64    `json:"count"`
	N      int64    `json:"n"`
	Share  *float64 `json:"share"`
	Reason *string  `json:"reason"`
}

// AnalyticsCapacityUsageWaitBucketDTO is the cell of the envelope bucket at Index.
type AnalyticsCapacityUsageWaitBucketDTO struct {
	Index int `json:"index"`
	AnalyticsCapacityUsageWaitCellDTO
}

// AnalyticsCapacityUsageWaitDTO is the creation-cohort usage-wait measure: TimeBasis is
// "created_at", Cohort "creation" and Basis "limit_wait_count". A run counts once however many
// times it waited and whether or not it is still parked; it does not place any wait in time.
type AnalyticsCapacityUsageWaitDTO struct {
	TimeBasis string                                `json:"time_basis"`
	Cohort    string                                `json:"cohort"`
	Basis     string                                `json:"basis"`
	Current   AnalyticsCapacityUsageWaitCellDTO     `json:"current"`
	Buckets   []AnalyticsCapacityUsageWaitBucketDTO `json:"buckets"`
}

// AnalyticsCapacityNotTrackedDTO names a measure this endpoint does not report. Value is always
// null and Reason always "not_tracked".
type AnalyticsCapacityNotTrackedDTO struct {
	Measure string   `json:"measure"`
	Value   *float64 `json:"value"`
	Reason  string   `json:"reason"`
}

// AnalyticsCapacityEffectiveScopeDTO states which owner and provider a gauge describes and
// which request selectors it could not honor. UnattributedSelectors lists, in the order repo
// then kind, the selectors the request carried: a shared provider quota cannot be partitioned
// by repo or run kind. Reason is "shared_quota_not_attributable" when the list is not empty.
type AnalyticsCapacityEffectiveScopeDTO struct {
	User                  string   `json:"user"`
	Provider              string   `json:"provider"`
	UnattributedSelectors []string `json:"unattributed_selectors"`
	Reason                *string  `json:"reason"`
}

// AnalyticsCapacityGaugeBaseDTO is what both provider gauges share. Status is available,
// unavailable or not_selected; Reason is null when available. TimeBasis is
// "current_observation": a gauge is the latest stored reading, independent of the window.
// SetState is empty, complete or truncated (identities are cut at 200), null unless available.
type AnalyticsCapacityGaugeBaseDTO struct {
	Provider       string                             `json:"provider"`
	Status         string                             `json:"status"`
	Reason         *string                            `json:"reason"`
	TimeBasis      string                             `json:"time_basis"`
	EffectiveScope AnalyticsCapacityEffectiveScopeDTO `json:"effective_scope"`
	Truncated      bool                               `json:"truncated"`
	SetState       *string                            `json:"set_state"`
}

// AnalyticsCapacityAnthropicIdentityDTO is one enabled Claude token: its label and uzi
// secret id (never the value) and its stored reading. UserID and Email are set on an admin
// all-users response and null otherwise.
type AnalyticsCapacityAnthropicIdentityDTO struct {
	SecretID  string       `json:"secret_id"`
	Label     string       `json:"label"`
	IsDefault bool         `json:"is_default"`
	UserID    *string      `json:"user_id"`
	Email     *string      `json:"email"`
	Limits    RateLimitDTO `json:"limits"`
}

// AnalyticsCapacityAnthropicGaugeDTO is the Claude provider gauge.
type AnalyticsCapacityAnthropicGaugeDTO struct {
	AnalyticsCapacityGaugeBaseDTO
	Identities []AnalyticsCapacityAnthropicIdentityDTO `json:"identities"`
}

// AnalyticsCapacityCodexIdentityDTO is one linked Codex account (one row however many enabled
// aliases it has). UserID and Email are set on an admin all-users response and null otherwise.
type AnalyticsCapacityCodexIdentityDTO struct {
	CodexAccountRateLimitDTO
	UserID *string `json:"user_id"`
	Email  *string `json:"email"`
}

// AnalyticsCapacityCodexGaugeDTO is the Codex provider gauge. VaultStateBasis is
// "live_observation": whether each owner's vault is locked is read live after the snapshot, not
// from the historical database snapshot.
type AnalyticsCapacityCodexGaugeDTO struct {
	AnalyticsCapacityGaugeBaseDTO
	VaultStateBasis string                              `json:"vault_state_basis"`
	Identities      []AnalyticsCapacityCodexIdentityDTO `json:"identities"`
}

// AnalyticsCapacityGaugesDTO holds the two provider gauges.
type AnalyticsCapacityGaugesDTO struct {
	Anthropic AnalyticsCapacityAnthropicGaugeDTO `json:"anthropic"`
	Codex     AnalyticsCapacityCodexGaugeDTO     `json:"codex"`
}

// AnalyticsCapacitySlotsEffectiveScopeDTO states whose workers the slot samples cover and which
// request selectors they could not honor. User is the scope's user ("all" for an admin response
// spanning every user, else a user id). UnattributedSelectors lists, in the order repo, harness,
// kind, the selectors the request carried: a worker sample belongs to a worker, not to a repo,
// a harness or a run kind, so none of them partitions it. Reason is
// "worker_samples_not_attributable" when the list is not empty, else null. The list is never null.
type AnalyticsCapacitySlotsEffectiveScopeDTO struct {
	User                  string   `json:"user"`
	UnattributedSelectors []string `json:"unattributed_selectors"`
	Reason                *string  `json:"reason"`
}

// AnalyticsCapacitySlotsExcludedDTO counts what a bucket's means leave out, by cause. Unattributed
// and UnknownCap count online samples: an online sample with a known cap whose attribution is
// "unavailable" (its occupancy is unknown, so it is out of use but its cap is still capacity), and
// an online sample with no recorded cap (out of both). CapacityUnknownSlots and
// OccupancyUnknownSlots count five-minute grid points: those a sample with an unknown cap, or an
// unattributed one, kept out of online_slots and out of the occupancy and use measures. Stale and
// offline samples are counted in StaleOrOffline of the bucket, never here.
type AnalyticsCapacitySlotsExcludedDTO struct {
	Unattributed          int64 `json:"unattributed"`
	UnknownCap            int64 `json:"unknown_cap"`
	CapacityUnknownSlots  int64 `json:"capacity_unknown_slots"`
	OccupancyUnknownSlots int64 `json:"occupancy_unknown_slots"`
}

// AnalyticsCapacitySlotsBucketDTO is the sampled-slot measure of the envelope bucket at Index.
// The bucket's grid points are the five-minute points g with start <= g < min(end, now).
//
// BucketSlots is the number of grid points in the bucket and SampledSlots those with any sample in
// scope, whatever its freshness, so coverage is SampledSlots over BucketSlots. Samples is the
// number of samples (one per worker per point).
//
// A capacity sample is an online sample with a known cap; a use sample is a capacity sample that is
// also owner-attributed, so its occupancy counts are known. An online sample with a known cap is
// therefore either a use sample or an unattributed one (counted in Excluded.Unattributed), never
// both, and an online sample with no cap is in neither class (Excluded.UnknownCap). Stale and
// offline samples are in neither class and add 0 capacity. OnlineSlots is the mean, over the capacity grid points,
// of the summed caps of that point's capacity samples; a point with any online unknown-cap sample
// cannot establish its capacity and is left out. OrdinaryOccupancy, CrossCheckLaneActive and
// ChatActive are the means, over the use grid points (every online sample at the point is a use
// sample), of the summed ordinary, cross-check-lane and chat active counts; they are separate
// measures and never mixed. SlotUsePct is the summed ordinary active count over the summed cap of
// the same use samples, times 100, and is never clamped: above 100 the samples report more
// ordinary runs than slots.
//
// A null value always has a reason from the closed set no_samples, no_capacity_samples,
// no_use_samples, zero_denominator, outside_retention, before_first_sample, zero_duration_bucket.
// The counters are always the observed values, whatever the reason.
type AnalyticsCapacitySlotsBucketDTO struct {
	// Index is the index of the envelope bucket this entry describes.
	Index int `json:"index"`
	// BucketSlots is the number of five-minute grid points in the bucket.
	BucketSlots int64 `json:"bucket_slots"`
	// SampledSlots is the number of grid points with a sample of any freshness in scope.
	SampledSlots int64 `json:"sampled_slots"`
	// Samples is the number of worker samples in the bucket.
	Samples int64 `json:"samples"`
	// OnlineSlots is the mean online capacity per capacity grid point, null with OnlineSlotsReason.
	OnlineSlots *float64 `json:"online_slots"`
	// OnlineSlotsReason is the reason OnlineSlots is null, else null.
	OnlineSlotsReason *string `json:"online_slots_reason"`
	// OrdinaryOccupancy is the mean ordinary active count per use grid point, null with OccupancyReason.
	OrdinaryOccupancy *float64 `json:"ordinary_occupancy"`
	// CrossCheckLaneActive is the mean cross-check lane active count per use grid point.
	CrossCheckLaneActive *float64 `json:"cross_check_lane_active"`
	// ChatActive is the mean chat active count per use grid point.
	ChatActive *float64 `json:"chat_active"`
	// OccupancyReason is the one reason the three occupancy means above are null, else null.
	OccupancyReason *string `json:"occupancy_reason"`
	// SlotUsePct is 100 times the summed ordinary active over the summed cap of the use samples,
	// never clamped, null with SlotUsePctReason.
	SlotUsePct *float64 `json:"slot_use_pct"`
	// SlotUsePctReason is the reason SlotUsePct is null, else null.
	SlotUsePctReason *string `json:"slot_use_pct_reason"`
	// StaleOrOffline is the number of stale and offline samples, which add 0 capacity.
	StaleOrOffline int64 `json:"stale_or_offline"`
	// Excluded counts what the means leave out, by cause.
	Excluded AnalyticsCapacitySlotsExcludedDTO `json:"excluded"`
}

// AnalyticsCapacitySlotsDTO is the sampled worker-slot series of the Capacity response (issue
// #4893), read from the five-minute worker capacity samples. TimeBasis is "sampled_5m". It is
// indexed against the route's calendar, so it has one entry per envelope bucket, in order. A
// worker that never sampled at a point is a gap the series does not invent.
//
// HistoryStart is the earliest sample in scope that is still stored and visible (before the
// request's clock), as an RFC 3339 UTC instant, null when there is none; it does not say why
// nothing earlier exists (the worker may not have been tracked yet, or retention removed it).
// For window=all, OutsideCalendarSamples counts samples before the calendar start, including
// all visible samples when the scope has no runs and therefore no buckets. OutsideCalendar is
// true when that count is positive. Fixed windows (7d, 30d, 90d) report zero and false.
// EphemeralSamples and IsolatedLaneSamples count the samples of ephemeral and isolated-lane
// workers over the buckets.
//
// Visibility is half-open: a sample at or after the request's clock is never read.
//
// The field is optional in a stored all-time document: one built before this field existed has
// no slots until the next build, and an absent slots means "not yet computed".
type AnalyticsCapacitySlotsDTO struct {
	TimeBasis              string                                  `json:"time_basis"`
	HistoryStart           *string                                 `json:"history_start"`
	EffectiveScope         AnalyticsCapacitySlotsEffectiveScopeDTO `json:"effective_scope"`
	OutsideCalendar        bool                                    `json:"outside_calendar"`
	OutsideCalendarSamples int64                                   `json:"outside_calendar_samples"`
	EphemeralSamples       int64                                   `json:"ephemeral_samples"`
	IsolatedLaneSamples    int64                                   `json:"isolated_lane_samples"`
	Buckets                []AnalyticsCapacitySlotsBucketDTO       `json:"buckets"`
}

// AnalyticsCapacityDTO is the Capacity response: the calendar envelope, the interval-overlap
// occupancy, the creation-cohort usage-wait measure, the sampled worker slots (issue #4893) and the
// current provider gauges. Gauges is the last member: the stored all-time document is this value
// without it.
type AnalyticsCapacityDTO struct {
	AnalyticsEnvelopeDTO
	// SelectedUser is "all" for an admin response spanning every user, else the user id.
	SelectedUser string                      `json:"selected_user"`
	Filters      AnalyticsCapacityFiltersDTO `json:"filters"`
	// ExcludedKindSelected is "chat" when kind=chat was requested (chat runs are outside the
	// population, so the measures are empty), else null.
	ExcludedKindSelected *string                       `json:"excluded_kind_selected"`
	Occupancy            AnalyticsCapacityOccupancyDTO `json:"occupancy"`
	UsageWait            AnalyticsCapacityUsageWaitDTO `json:"usage_wait"`
	// Slots is the sampled worker-slot series. Absent (never null) on a stored all-time document
	// built before it existed: absent means not yet computed.
	Slots      *AnalyticsCapacitySlotsDTO       `json:"slots,omitempty"`
	NotTracked []AnalyticsCapacityNotTrackedDTO `json:"not_tracked"`
	Gauges     AnalyticsCapacityGaugesDTO       `json:"gauges"`
}
