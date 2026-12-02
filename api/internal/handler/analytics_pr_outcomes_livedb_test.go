package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/hub"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: the PR merge and close history on the Spend and Quality routes, through the real
// router and a real database. The pr_history rows are seeded directly: the writer
// (SetRunMRState) has its own tests and these need exact event times. Every test claims a
// calendar year of its own (fixed clock June 15 12:00 UTC of that year); the owner-route tests
// are isolated by their users anyway, the all-users ones by the year, because the reader's event
// prefilter bounds events to the window. Each test builds a 7-day window (window=7d: day buckets
// index 0..6, index 6 is today up to the clock) unless it says otherwise. Hand-written events keep
// the writer's invariant that no event is observed after its head's watermark, and every test
// asserts it.

// prEv is one pr_history_events row. A zero provider is an observation-only event; from "" is NULL.
type prEv struct {
	from, to           string
	provider, observed time.Time
	bootstrap, first   bool
}

// prAt is the instant of day d (bucket index of a 7-day window ending on the fixture's today) at
// hour h and minute m, UTC.
func prAt(f *anFixture, d, h, m int) time.Time {
	today := time.Date(f.now.Year(), f.now.Month(), f.now.Day(), 0, 0, 0, 0, time.UTC)
	return today.AddDate(0, 0, d-6).Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
}

// prSeed inserts one PR's head (first observed at created) and events. The head's watermark is the
// newest event observation, the writer's invariant.
func prSeed(f *anFixture, repo uuid.UUID, mr int64, created time.Time, state string, evs ...prEv) {
	f.t.Helper()
	watermark := created
	var mergedAt, mergedSource any
	for _, e := range evs {
		if e.observed.After(watermark) {
			watermark = e.observed
		}
		if e.first {
			mergedAt, mergedSource = e.observed, "observation_fallback"
			if !e.provider.IsZero() {
				mergedAt, mergedSource = e.provider, "provider"
			}
		}
	}
	cliMustExec(f.t, f.pool,
		`INSERT INTO pr_history_heads (repo_id, mr_iid, state, observed_at, first_merged_at, first_merged_source, last_to_state, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $3, $7)`, repo, mr, state, watermark, mergedAt, mergedSource, created)
	for _, e := range evs {
		var from, provider any
		if e.from != "" {
			from = e.from
		}
		source := "observation_fallback"
		if !e.provider.IsZero() {
			provider, source = e.provider, "provider"
		}
		cliMustExec(f.t, f.pool,
			`INSERT INTO pr_history_events (repo_id, mr_iid, from_state, to_state, provider_at, time_source, observed_at, bootstrap, first_merge)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, repo, mr, from, e.to, provider, source, e.observed, e.bootstrap, e.first)
	}
}

// prAssertNoEventAfterHead fails when an event of the repos was observed after its head's watermark.
func prAssertNoEventAfterHead(f *anFixture, repos ...uuid.UUID) {
	f.t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pr_history_events e JOIN pr_history_heads h USING (repo_id, mr_iid)
		 WHERE e.observed_at > h.observed_at AND e.repo_id = ANY($1)`, repos).Scan(&n); err != nil {
		f.t.Fatalf("invariant query: %v", err)
	}
	if n != 0 {
		f.t.Fatalf("%d seeded events were observed after their head's watermark", n)
	}
}

// prRun seeds a completed delivery run of user on (repo, mr). harness "" keeps the default (claude).
func prRun(f *anFixture, user, repo uuid.UUID, mr int64, at time.Time, harness string) uuid.UUID {
	f.t.Helper()
	id := anSeedFlowRun(f.t, f.pool, anFlowRun{user: user, repo: repo, status: "completed", at: at, finished: at.Add(time.Hour)})
	cliMustExec(f.t, f.pool, `UPDATE runs SET mr_iid = $2, mr_state = 'opened' WHERE id = $1`, id, mr)
	if harness != "" {
		cliMustExec(f.t, f.pool, `UPDATE runs SET harness = $2 WHERE id = $1`, id, harness)
	}
	return id
}

// prRunEnding seeds a finished delivery run of user on (repo, mr) that ended at finished.
func prRunEnding(f *anFixture, user, repo uuid.UUID, mr int64, finished time.Time, harness string) uuid.UUID {
	f.t.Helper()
	id := anSeedFlowRun(f.t, f.pool, anFlowRun{user: user, repo: repo, status: "completed", at: finished.Add(-time.Hour), finished: finished})
	cliMustExec(f.t, f.pool, `UPDATE runs SET mr_iid = $2, mr_state = 'opened' WHERE id = $1`, id, mr)
	if harness != "" {
		cliMustExec(f.t, f.pool, `UPDATE runs SET harness = $2 WHERE id = $1`, id, harness)
	}
	return id
}

// prRunUnfinished seeds a delivery run of user on (repo, mr) with no finish time.
func prRunUnfinished(f *anFixture, user, repo uuid.UUID, mr int64, at time.Time) {
	f.t.Helper()
	id := anSeedFlowRun(f.t, f.pool, anFlowRun{user: user, repo: repo, status: "running", at: at})
	cliMustExec(f.t, f.pool, `UPDATE runs SET mr_iid = $2, mr_state = 'opened' WHERE id = $1`, id, mr)
}

// prEvalTrialEnding seeds a run of a kind that is not a delivery kind (an eval trial) on (repo, mr)
// that ended at finished.
func prEvalTrialEnding(f *anFixture, user, repo uuid.UUID, mr int64, finished time.Time) {
	f.t.Helper()
	cliMustExec(f.t, f.pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_title, issue_description, status, kind, created_at, finished_at,
		                   status_since, harness, mr_iid, report_only)
		 VALUES (gen_random_uuid(), $1, $2, 't', 'd', 'completed', 'eval_trial', $4, $4, $4, 'claude', $3, true)`,
		user, repo, mr, finished)
}

func prOpened(at time.Time) prEv { return prEv{to: "opened", observed: at, bootstrap: true} }

// prMergeProvider is a first merge with a forge time, observed shortly after.
func prMergeProvider(at time.Time) prEv {
	return prEv{from: "opened", to: "merged", provider: at, observed: at.Add(5 * time.Minute), first: true}
}

// prMergeObserved is a first merge with no forge time.
func prMergeObserved(at time.Time) prEv {
	return prEv{from: "opened", to: "merged", observed: at, first: true}
}

func prCloseProvider(at time.Time) prEv {
	return prEv{from: "opened", to: "closed", provider: at, observed: at.Add(time.Minute)}
}

func prCloseObserved(at time.Time) prEv {
	return prEv{from: "opened", to: "closed", observed: at}
}

func prReopen(at time.Time) prEv { return prEv{from: "closed", to: "opened", observed: at} }

// prGet fetches a section of the route and returns its pr_outcomes member.
func prGetSpend(f *anFixture, caller uuid.UUID, path string) *apitypes.AnalyticsPROutcomesDTO {
	f.t.Helper()
	dto := anDecodeSpend(f.t, f.cookie(caller, path))
	if dto.PROutcomes == nil {
		f.t.Fatalf("%s: response has no pr_outcomes", path)
	}
	return dto.PROutcomes
}

func prGetQuality(f *anFixture, caller uuid.UUID, path string) apitypes.AnalyticsQualityDTO {
	f.t.Helper()
	dto := anDecodeQuality(f.t, f.cookie(caller, path))
	if dto.PROutcomes == nil {
		f.t.Fatalf("%s: response has no pr_outcomes", path)
	}
	return dto
}

// prSeries returns the values (-1 for null) and coverages of one series of every bucket.
func prSeries(pr *apitypes.AnalyticsPROutcomesDTO, closed bool) (vals []int64, cov []string) {
	for _, b := range pr.Buckets {
		c := b.Merged
		if closed {
			c = b.Closed
		}
		v := int64(-1)
		if c.Value != nil {
			v = *c.Value
		}
		vals, cov = append(vals, v), append(cov, c.Coverage)
	}
	return vals, cov
}

func prWantInts(t *testing.T, label string, got, want []int64) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func prWantStrings(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func prSame(n int, s string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// PRD example 1: three PRs first merged on one day, two with forge times and one observed only.
func TestAnalyticsPROutcomesMergesByBucketLiveDB(t *testing.T) {
	f := newAnFixture(t, 2070)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro1")
	first := prAt(f, 0, 1, 0)
	for i, ev := range []prEv{
		prMergeProvider(prAt(f, 1, 10, 0)),
		prMergeProvider(prAt(f, 1, 14, 0)),
		prMergeObserved(prAt(f, 1, 16, 0)),
	} {
		mr := int64(100 + i)
		prRun(f, a, repo, mr, prAt(f, 0, 2, 0), "")
		prSeed(f, repo, mr, first, "merged", prOpened(first), ev)
	}
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, mcov := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{0, 3, 0, 0, 0, 0, 0})
	// The bucket holding the first observation is partial; every later one is complete.
	prWantStrings(t, "merged coverage", mcov, []string{"partial", "complete", "complete", "complete", "complete", "complete", "complete"})
	if pr.MergedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 2, ObservationFallback: 1}) {
		t.Fatalf("merged_time_sources = %+v, want {2 1}", pr.MergedTimeSources)
	}
	if !slices.Contains(pr.Limitations, "observation_time_fallback") || !slices.Contains(pr.Limitations, "retention_policy_history_unknown") {
		t.Fatalf("limitations = %v", pr.Limitations)
	}
	if pr.HistoryStart == nil || !pr.HistoryStart.Equal(first) || pr.ClosedStart == nil || !pr.ClosedStart.Equal(first) {
		t.Fatalf("history_start/closed_start = %v/%v, want %v", pr.HistoryStart, pr.ClosedStart, first)
	}
	if pr.BootstrapWithoutTime != (apitypes.AnalyticsPRBootstrapWithoutTimeDTO{}) {
		t.Fatalf("bootstrap_without_time = %+v", pr.BootstrapWithoutTime)
	}
	// The same history through Quality.
	q := prGetQuality(f, a, "/api/analytics/quality?window=7d")
	if v := q.Rework.MergeDayActivity; v.Value == nil || *v.Value != 3 {
		t.Fatalf("merge_day_activity = %+v, want 3 (3 merges on 1 day)", v)
	}
}

// PRD example 2: closes count once per PR per bucket; a close on two days counts once on each.
func TestAnalyticsPROutcomesClosesPerBucketLiveDB(t *testing.T) {
	f := newAnFixture(t, 2071)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro2")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 200, prAt(f, 0, 2, 0), "")
	prRun(f, a, repo, 201, prAt(f, 0, 2, 0), "")
	// 200: closed, reopened and closed again on day 1 (the first close has a forge time, the second
	// is observed only).
	prSeed(f, repo, 200, first, "closed", prOpened(first),
		prCloseProvider(prAt(f, 1, 9, 0)), prReopen(prAt(f, 1, 10, 0)), prCloseObserved(prAt(f, 1, 14, 0)))
	// 201: closed on day 2, reopened, closed again on day 4.
	prSeed(f, repo, 201, first, "closed", prOpened(first),
		prCloseProvider(prAt(f, 2, 9, 0)), prReopen(prAt(f, 3, 1, 0)), prCloseProvider(prAt(f, 4, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	closed, ccov := prSeries(pr, true)
	prWantInts(t, "closed", closed, []int64{0, 1, 1, 0, 1, 0, 0})
	prWantStrings(t, "closed coverage", ccov, []string{"partial", "complete", "complete", "complete", "complete", "complete", "complete"})
	merged, _ := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{0, 0, 0, 0, 0, 0, 0})
	// Each counted close takes the source of its earliest close of the bucket: all three provider.
	if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 3, ObservationFallback: 0}) {
		t.Fatalf("closed_time_sources = %+v, want {3 0}", pr.ClosedTimeSources)
	}
	if slices.Contains(pr.Limitations, "observation_time_fallback") {
		t.Fatalf("limitations = %v, no counted event uses the fallback", pr.Limitations)
	}
}

// PRD example 3: a forge-timed merge before history_start counts in its bucket, marked pre_tracking;
// the bucket holding history_start is partial.
func TestAnalyticsPROutcomesBeforeTrackingLiveDB(t *testing.T) {
	f := newAnFixture(t, 2072)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro3")
	x := prAt(f, 3, 6, 0)
	prRun(f, a, repo, 300, prAt(f, 3, 7, 0), "")
	prRun(f, a, repo, 301, prAt(f, 3, 7, 0), "")
	// 300: first seen already merged, with a forge merge time on day 1 (before history_start).
	prSeed(f, repo, 300, x, "merged",
		prEv{to: "merged", provider: prAt(f, 1, 12, 0), observed: x, bootstrap: true, first: true})
	// 301: first seen open at x, merged with a forge time on day 3, after history_start.
	prSeed(f, repo, 301, x, "merged", prOpened(x), prMergeProvider(prAt(f, 3, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, mcov := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{0, 1, 0, 1, 0, 0, 0})
	prWantStrings(t, "merged coverage", mcov, []string{"pre_tracking", "pre_tracking", "pre_tracking", "partial", "complete", "complete", "complete"})
	if pr.HistoryStart == nil || !pr.HistoryStart.Equal(x) {
		t.Fatalf("history_start = %v, want %v", pr.HistoryStart, x)
	}
	if pr.MergedTimeSources.Provider != 2 || pr.BootstrapWithoutTime.Merged != 0 {
		t.Fatalf("sources %+v bootstrap %+v: a forge-timed bootstrap is a real merge", pr.MergedTimeSources, pr.BootstrapWithoutTime)
	}
}

// A merge counts once, on the first merge: a later merged transition (first_merge false) after a
// reopen adds nothing.
func TestAnalyticsPROutcomesMergeRegressionLiveDB(t *testing.T) {
	f := newAnFixture(t, 2073)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro4")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 400, prAt(f, 0, 2, 0), "")
	prSeed(f, repo, 400, first, "merged", prOpened(first),
		prMergeProvider(prAt(f, 1, 9, 0)),
		prEv{from: "merged", to: "opened", observed: prAt(f, 2, 9, 0)},
		prEv{from: "opened", to: "merged", provider: prAt(f, 3, 9, 0), observed: prAt(f, 3, 9, 5)})
	prAssertNoEventAfterHead(f, repo)

	merged, _ := prSeries(prGetSpend(f, a, "/api/analytics/spend?window=7d"), false)
	prWantInts(t, "merged", merged, []int64{0, 1, 0, 0, 0, 0, 0})
}

// A PR that was only ever closed never counts as merged.
func TestAnalyticsPROutcomesClosesOnlyLiveDB(t *testing.T) {
	f := newAnFixture(t, 2074)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro5")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 500, prAt(f, 0, 2, 0), "")
	prSeed(f, repo, 500, first, "closed", prOpened(first), prCloseProvider(prAt(f, 2, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, _ := prSeries(pr, false)
	closed, _ := prSeries(pr, true)
	prWantInts(t, "merged", merged, []int64{0, 0, 0, 0, 0, 0, 0})
	prWantInts(t, "closed", closed, []int64{0, 0, 1, 0, 0, 0, 0})
	q := prGetQuality(f, a, "/api/analytics/quality?window=7d")
	if v := q.Rework.MergeDayActivity; v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
		t.Fatalf("merge_day_activity = %+v, want null with no_merge_history", v)
	}
}

// An observation-only bootstrap first merge is excluded and counted apart.
func TestAnalyticsPROutcomesBootstrapMergeExcludedLiveDB(t *testing.T) {
	f := newAnFixture(t, 2075)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro6")
	x := prAt(f, 2, 5, 0)
	prRun(f, a, repo, 600, prAt(f, 2, 6, 0), "")
	prSeed(f, repo, 600, x, "merged", prEv{to: "merged", observed: x, bootstrap: true, first: true})
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, _ := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{0, 0, 0, 0, 0, 0, 0})
	if pr.BootstrapWithoutTime.Merged != 1 || pr.MergedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{}) {
		t.Fatalf("bootstrap %+v sources %+v, want one excluded bootstrap merge and no counted source", pr.BootstrapWithoutTime, pr.MergedTimeSources)
	}
	q := prGetQuality(f, a, "/api/analytics/quality?window=7d")
	if v := q.Rework.MergeDayActivity; v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
		t.Fatalf("merge_day_activity = %+v, want null with no_merge_history", v)
	}
}

// A bootstrap close (observation only) then reopen then a forge-timed close in one bucket counts one
// close, with the provider source, and reports the excluded bootstrap close.
func TestAnalyticsPROutcomesBootstrapCloseThenProviderCloseLiveDB(t *testing.T) {
	f := newAnFixture(t, 2076)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro7")
	x := prAt(f, 1, 2, 0)
	prRun(f, a, repo, 700, prAt(f, 1, 3, 0), "")
	prSeed(f, repo, 700, x, "closed",
		prEv{to: "closed", observed: x, bootstrap: true},
		prReopen(prAt(f, 1, 5, 0)),
		prCloseProvider(prAt(f, 1, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	closed, _ := prSeries(pr, true)
	prWantInts(t, "closed", closed, []int64{0, 1, 0, 0, 0, 0, 0})
	if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 1}) || pr.BootstrapWithoutTime.Closed != 1 {
		t.Fatalf("closed sources %+v bootstrap %+v, want provider 1 and one bootstrap close", pr.ClosedTimeSources, pr.BootstrapWithoutTime)
	}
}

// A counted close takes the source of the earliest close of its bucket: a fallback close before a
// provider close reports the fallback.
func TestAnalyticsPROutcomesFallbackBeforeProviderCloseLiveDB(t *testing.T) {
	f := newAnFixture(t, 2077)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro8")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 800, prAt(f, 0, 2, 0), "")
	prSeed(f, repo, 800, first, "closed", prOpened(first),
		prCloseObserved(prAt(f, 1, 3, 0)), prReopen(prAt(f, 1, 5, 0)), prCloseProvider(prAt(f, 1, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	closed, _ := prSeries(pr, true)
	prWantInts(t, "closed", closed, []int64{0, 1, 0, 0, 0, 0, 0})
	if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 0, ObservationFallback: 1}) {
		t.Fatalf("closed_time_sources = %+v, want {0 1}", pr.ClosedTimeSources)
	}
	if !slices.Contains(pr.Limitations, "observation_time_fallback") {
		t.Fatalf("limitations = %v, want observation_time_fallback", pr.Limitations)
	}
}

// The earliest close of a bucket is chosen by event time, not by insertion order: a fallback close
// observed late (inserted first, lower id) and a provider close dated earlier but observed later
// (inserted after a reopen, higher id) report the provider source. Insertion order alone would pick
// the fallback.
func TestAnalyticsPROutcomesEarliestCloseByEventTimeLiveDB(t *testing.T) {
	f := newAnFixture(t, 2085)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro-tie")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 810, prAt(f, 0, 2, 0), "")
	lateProvider := prEv{from: "opened", to: "closed", provider: prAt(f, 1, 9, 50), observed: prAt(f, 1, 10, 10)}
	prSeed(f, repo, 810, first, "closed", prOpened(first),
		prCloseObserved(prAt(f, 1, 10, 0)), prReopen(prAt(f, 1, 10, 5)), lateProvider)
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	closed, _ := prSeries(pr, true)
	prWantInts(t, "closed", closed, []int64{0, 1, 0, 0, 0, 0, 0})
	if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 1, ObservationFallback: 0}) {
		t.Fatalf("closed_time_sources = %+v, want {1 0}: the earliest close by event time is the provider close", pr.ClosedTimeSources)
	}
	if slices.Contains(pr.Limitations, "observation_time_fallback") {
		t.Fatalf("limitations = %v, want no observation_time_fallback (no counted close used the fallback)", pr.Limitations)
	}
}

// B's run on a PR of A's connection gives B no timing; A's own run on it does (positive control in
// the same fixture).
func TestAnalyticsPROutcomesCrossOwnerLiveDB(t *testing.T) {
	f := newAnFixture(t, 2078)
	a, b := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro9")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 900, prAt(f, 0, 2, 0), "")
	prRun(f, b, repo, 900, prAt(f, 0, 3, 0), "")
	prSeed(f, repo, 900, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	merged, _ := prSeries(prGetSpend(f, a, "/api/analytics/spend?window=7d"), false)
	prWantInts(t, "A merged", merged, []int64{0, 0, 1, 0, 0, 0, 0})

	prB := prGetSpend(f, b, "/api/analytics/spend?window=7d")
	if prB.HistoryStart != nil {
		t.Fatalf("B history_start = %v, want null: B owns no connection that observed the PR", prB.HistoryStart)
	}
	for _, c := range prB.Buckets {
		for _, cell := range []apitypes.AnalyticsPROutcomeCountDTO{c.Merged, c.Closed} {
			if cell.Value != nil || cell.Coverage != "not_recorded" || cell.Reason == nil || *cell.Reason != "not_recorded" {
				t.Fatalf("B bucket %d cell = %+v, want null not_recorded", c.Index, cell)
			}
		}
	}
	// The same through Quality: B has no merges to average.
	if v := prGetQuality(f, b, "/api/analytics/quality?window=7d").Rework.MergeDayActivity; v.Value != nil {
		t.Fatalf("B merge_day_activity = %+v, want null", v)
	}
}

// The mirror of the cross-owner case: a PR on A's connection referenced only by B's run is not in
// A's scope (A has no run on it) and not in B's (B owns no connection), so neither view counts it.
func TestAnalyticsPROutcomesMirrorOwnerWithoutRunLiveDB(t *testing.T) {
	f := newAnFixture(t, 2086)
	a, b := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro-mirror")
	first := prAt(f, 0, 1, 0)
	prRun(f, b, repo, 910, prAt(f, 0, 3, 0), "")
	prSeed(f, repo, 910, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	for name, caller := range map[string]uuid.UUID{"A": a, "B": b} {
		pr := prGetSpend(f, caller, "/api/analytics/spend?window=7d")
		if pr.HistoryStart != nil || pr.Buckets[2].Merged.Value != nil || pr.Buckets[2].Merged.Coverage != "not_recorded" {
			t.Fatalf("%s view = %+v, want not recorded: no scoped run of the connection owner references the PR", name, pr)
		}
	}
}

// The harness filter applies to the scoped user's own runs: A's run on the PR fails it and B's run
// (on A's connection) passes it, so A with harness=codex sees nothing, while A unfiltered does.
func TestAnalyticsPROutcomesHarnessFilterUsesScopedRunsLiveDB(t *testing.T) {
	f := newAnFixture(t, 2079)
	a, b := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro10")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repo, 1000, prAt(f, 0, 2, 0), "claude")
	prRun(f, b, repo, 1000, prAt(f, 0, 3, 0), "codex")
	prSeed(f, repo, 1000, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	merged, _ := prSeries(prGetSpend(f, a, "/api/analytics/spend?window=7d"), false)
	prWantInts(t, "A unfiltered", merged, []int64{0, 0, 1, 0, 0, 0, 0})
	if pr := prGetSpend(f, a, "/api/analytics/spend?window=7d&harness=codex"); pr.HistoryStart != nil || pr.Buckets[2].Merged.Coverage != "not_recorded" {
		t.Fatalf("A harness=codex = %+v, want not recorded: only B's run passes the filter and B owns no connection", pr)
	}
	if pr := prGetSpend(f, b, "/api/analytics/spend?window=7d&harness=codex"); pr.HistoryStart != nil {
		t.Fatalf("B harness=codex history_start = %v, want null", pr.HistoryStart)
	}
}

// An admin selecting user=A reads exactly what A's owner route reads, and differs from the
// all-users response.
func TestAnalyticsPROutcomesAdminSelectedUserEqualsOwnerLiveDB(t *testing.T) {
	f := newAnFixture(t, 2080)
	admin, a, b := f.user(true), f.user(false), f.user(false)
	repoA, _ := f.repoOwnedBy(a, "pro11a")
	repoB, _ := f.repoOwnedBy(b, "pro11b")
	first := prAt(f, 0, 1, 0)
	for _, w := range []struct {
		user uuid.UUID
		repo uuid.UUID
		mr   int64
	}{{a, repoA, 1100}, {b, repoB, 1101}} {
		prRun(f, w.user, w.repo, w.mr, prAt(f, 0, 2, 0), "")
		prSeed(f, w.repo, w.mr, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 9, 0)))
	}
	prAssertNoEventAfterHead(f, repoA, repoB)

	for _, section := range []string{"spend", "quality"} {
		owner := f.cookie(a, "/api/analytics/"+section+"?window=7d")
		sel := f.cookie(admin, "/api/admin/analytics/"+section+"?window=7d&user="+a.String())
		if prOwner, prSel := prMember(t, owner.Body.Bytes()), prMember(t, sel.Body.Bytes()); string(prOwner) != string(prSel) || len(prOwner) == 0 {
			t.Fatalf("%s: admin user=A pr_outcomes differs from A's owner route:\n owner: %s\n admin: %s", section, prOwner, prSel)
		}
	}
	ownerMerged, _ := prSeries(prGetSpend(f, a, "/api/analytics/spend?window=7d"), false)
	allMerged, _ := prSeries(prGetSpend(f, admin, "/api/admin/analytics/spend?window=7d"), false)
	prWantInts(t, "A merged", ownerMerged, []int64{0, 0, 1, 0, 0, 0, 0})
	prWantInts(t, "all-users merged", allMerged, []int64{0, 0, 2, 0, 0, 0, 0})
}

// prMember is the raw pr_outcomes member of a response body.
func prMember(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return m["pr_outcomes"]
}

// With retention on, a close bucket wholly before the horizon is retention_trimmed (null, and out of
// the close sums) even though a close is still present there, a first merge in the same bucket
// still counts, and the bucket holding the horizon is partial. The real sweep delete, with a cutoff
// at the horizon, removes the old ordinary events and the bucket stays trimmed. Year 2001 keeps the
// delete's cutoff older than every other test's rows in the shared database.
func TestAnalyticsPROutcomesRetentionTrimmedLiveDB(t *testing.T) {
	// The real sweep below is database-wide, so this test runs in a database created for it and
	// can never delete another test's history.
	capPrivateDBEnv(t)
	f := newAnFixture(t, 2001)
	f.h.analyticsDeps.historyRetention = 48 * time.Hour
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro12")
	h := f.now.Add(-48 * time.Hour) // 2001-06-13 12:00
	x := prAt(f, -3, 0, 0)          // before every bucket
	for mr := int64(1200); mr <= 1202; mr++ {
		prRun(f, a, repo, mr, prAt(f, 0, 2, 0), "")
	}
	// 1200: a close on day 1 (wholly before the horizon) and the first merge on day 1.
	prSeed(f, repo, 1200, x, "merged", prOpened(x),
		prCloseProvider(prAt(f, 1, 9, 0)), prReopen(prAt(f, 1, 10, 0)), prMergeProvider(prAt(f, 1, 12, 0)))
	// 1201: a close on day 4, after the horizon (day 4 holds it: 2001-06-13 20:00).
	prSeed(f, repo, 1201, x, "closed", prOpened(x), prCloseProvider(prAt(f, 4, 20, 0)))
	// 1202: a close on day 5, complete.
	prSeed(f, repo, 1202, x, "closed", prOpened(x), prCloseProvider(prAt(f, 5, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	check := func(label string) {
		t.Helper()
		pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
		merged, mcov := prSeries(pr, false)
		closed, ccov := prSeries(pr, true)
		prWantInts(t, label+" merged", merged, []int64{0, 1, 0, 0, 0, 0, 0})
		prWantStrings(t, label+" merged coverage", mcov, prSame(7, "complete"))
		prWantInts(t, label+" closed", closed, []int64{-1, -1, -1, -1, 1, 1, 0})
		prWantStrings(t, label+" closed coverage", ccov,
			[]string{"retention_trimmed", "retention_trimmed", "retention_trimmed", "retention_trimmed", "partial", "complete", "complete"})
		if r := pr.Buckets[1].Closed.Reason; r == nil || *r != "retention_trimmed" {
			t.Fatalf("%s: trimmed reason = %v", label, r)
		}
		if pr.ClosedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 2}) {
			t.Fatalf("%s: closed_time_sources = %+v, want the two untrimmed closes only", label, pr.ClosedTimeSources)
		}
		if pr.MergedTimeSources.Provider != 1 {
			t.Fatalf("%s: merged_time_sources = %+v", label, pr.MergedTimeSources)
		}
		if pr.ClosedStart == nil || !pr.ClosedStart.Equal(h) || pr.HistoryStart == nil || !pr.HistoryStart.Equal(x) {
			t.Fatalf("%s: history_start %v closed_start %v, want %v / %v", label, pr.HistoryStart, pr.ClosedStart, x, h)
		}
		if !slices.Contains(pr.Limitations, "retention_policy_history_unknown") {
			t.Fatalf("%s: limitations = %v", label, pr.Limitations)
		}
	}
	check("before sweep")

	// The real sweep statement with the horizon as cutoff: the ordinary events strictly older than
	// it go (1200's open, close and reopen; 1201's and 1202's bootstrap opens), the first merge stays.
	n, err := store.New(f.pool).DeleteExpiredPRHistoryEvents(context.Background(), store.DeleteExpiredPRHistoryEventsParams{
		Cutoff: pgtype.Timestamptz{Time: h, Valid: true}, BatchSize: 1000,
	})
	if err != nil {
		t.Fatalf("sweep delete: %v", err)
	}
	if n != 5 {
		t.Fatalf("sweep deleted %d events, want 5", n)
	}
	check("after sweep")
}

// A kind filter that selects no delivery kind records nothing, and a scope whose PRs have no head
// is not recorded either: neither is shown as zero.
func TestAnalyticsPROutcomesNotRecordedLiveDB(t *testing.T) {
	f := newAnFixture(t, 2081)
	a, c := f.user(false), f.user(false)
	repoA, _ := f.repoOwnedBy(a, "pro13a")
	repoC, _ := f.repoOwnedBy(c, "pro13c")
	first := prAt(f, 0, 1, 0)
	prRun(f, a, repoA, 1300, prAt(f, 0, 2, 0), "")
	prSeed(f, repoA, 1300, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 9, 0)))
	// C's run references a PR no watcher ever recorded: no head.
	prRun(f, c, repoC, 1301, prAt(f, 0, 2, 0), "")
	prAssertNoEventAfterHead(f, repoA)

	allNotRecorded := func(label string, pr *apitypes.AnalyticsPROutcomesDTO) {
		t.Helper()
		if pr.HistoryStart != nil || pr.ClosedStart != nil || len(pr.Buckets) != 7 {
			t.Fatalf("%s: history_start %v closed_start %v buckets %d", label, pr.HistoryStart, pr.ClosedStart, len(pr.Buckets))
		}
		for _, b := range pr.Buckets {
			for _, cell := range []apitypes.AnalyticsPROutcomeCountDTO{b.Merged, b.Closed} {
				if cell.Value != nil || cell.Coverage != "not_recorded" || cell.Reason == nil || *cell.Reason != "not_recorded" {
					t.Fatalf("%s: bucket %d cell = %+v", label, b.Index, cell)
				}
			}
		}
		if !slices.Contains(pr.Limitations, "retention_policy_history_unknown") {
			t.Fatalf("%s: limitations = %v", label, pr.Limitations)
		}
	}
	allNotRecorded("kind=supporting", prGetSpend(f, a, "/api/analytics/spend?window=7d&kind=supporting"))
	allNotRecorded("no head in scope", prGetSpend(f, c, "/api/analytics/spend?window=7d"))
	q := prGetQuality(f, c, "/api/analytics/quality?window=7d")
	if v := q.Rework.MergeDayActivity; v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
		t.Fatalf("merge_day_activity = %+v, want null with no_merge_history", v)
	}
	// Control: the unfiltered A scope does record the merge.
	merged, _ := prSeries(prGetSpend(f, a, "/api/analytics/spend?window=7d"), false)
	prWantInts(t, "A merged", merged, []int64{0, 0, 1, 0, 0, 0, 0})
}

// The window prefilter at its edges: an observation-dated merge exactly at the window start counts;
// a provider-dated merge just before it does not count even though it was observed inside.
func TestAnalyticsPROutcomesWindowEdgesLiveDB(t *testing.T) {
	f := newAnFixture(t, 2082)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro14")
	from := prAt(f, 0, 0, 0)
	x := prAt(f, -2, 0, 0)
	prRun(f, a, repo, 1400, prAt(f, 0, 2, 0), "")
	prRun(f, a, repo, 1401, prAt(f, 0, 2, 0), "")
	prSeed(f, repo, 1400, x, "merged", prOpened(x), prMergeObserved(from))
	prSeed(f, repo, 1401, x, "merged", prOpened(x),
		prEv{from: "opened", to: "merged", provider: from.Add(-time.Second), observed: from.Add(time.Hour), first: true})
	prAssertNoEventAfterHead(f, repo)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, _ := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{1, 0, 0, 0, 0, 0, 0})
	if pr.MergedTimeSources != (apitypes.AnalyticsPRTimeSourcesDTO{Provider: 0, ObservationFallback: 1}) {
		t.Fatalf("merged_time_sources = %+v, want only the observation-dated merge", pr.MergedTimeSources)
	}
}

// merge_day_activity is the counted merges over the local days holding one: a value, then the
// no-history reason, then a non-UTC weekly all-window where two UTC-day merges fall on two local days.
func TestAnalyticsPROutcomesMergeDayActivityLiveDB(t *testing.T) {
	f := newAnFixture(t, 2083)
	a, empty := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro15")
	first := prAt(f, 0, 1, 0)
	for mr, at := range map[int64]time.Time{1500: prAt(f, 1, 9, 0), 1501: prAt(f, 1, 15, 0), 1502: prAt(f, 3, 9, 0)} {
		prRun(f, a, repo, mr, prAt(f, 0, 2, 0), "")
		prSeed(f, repo, mr, first, "merged", prOpened(first), prMergeProvider(at))
	}
	prAssertNoEventAfterHead(f, repo)

	q := prGetQuality(f, a, "/api/analytics/quality?window=7d")
	if v := q.Rework.MergeDayActivity; v.Value == nil || *v.Value != 1.5 || v.Reason != nil {
		t.Fatalf("3 merges over 2 days: merge_day_activity = %+v, want 1.5", v)
	}
	// Each run ended on day 0 at 03:00 (prRun); the merges are 30 h, 36 h and 78 h later.
	prWantSeconds(t, "run_end_to_merge_seconds", q.Rework.RunEndToMergeSeconds, 36*3600)
	if v := prGetQuality(f, empty, "/api/analytics/quality?window=7d").Rework.MergeDayActivity; v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
		t.Fatalf("no history: merge_day_activity = %+v", v)
	}
}

func TestAnalyticsPROutcomesMergeDaysAreLocalDaysLiveDB(t *testing.T) {
	f := newAnFixture(t, 2084)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro15b")
	// A Wednesday in the middle of the window; 03:00, 20:00 and 21:00 UTC. In New York (UTC-4 in
	// June) the first is the previous evening, so the three merges sit on two local days and one UTC day.
	d := f.now.AddDate(0, 0, -9)
	for d.Weekday() != time.Wednesday {
		d = d.AddDate(0, 0, 1)
	}
	d = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	seen := f.now.AddDate(0, 0, -21)
	prRun(f, a, repo, 1599, seen, "") // earliest run: the all window starts on its week
	for i, at := range []time.Time{d.Add(3 * time.Hour), d.Add(20 * time.Hour), d.Add(21 * time.Hour)} {
		mr := int64(1600 + i)
		prRun(f, a, repo, mr, seen.Add(time.Hour), "")
		prSeed(f, repo, mr, seen, "merged", prOpened(seen), prMergeProvider(at))
	}
	prAssertNoEventAfterHead(f, repo)

	ny := url.QueryEscape("America/New_York")
	qNY := prGetQuality(f, a, "/api/analytics/quality?window=all&tz="+ny)
	if qNY.BucketWidthDays != 7 {
		t.Fatalf("bucket width = %d days, want weekly buckets", qNY.BucketWidthDays)
	}
	if v := qNY.Rework.MergeDayActivity; v.Value == nil || *v.Value != 1.5 {
		t.Fatalf("New York merge_day_activity = %+v, want 1.5 (3 merges on 2 local days)", v)
	}
	var total int64
	for _, b := range qNY.PROutcomes.Buckets {
		if b.Merged.Value != nil {
			total += *b.Merged.Value
		}
	}
	if total != 3 || len(qNY.PROutcomes.Buckets) != len(qNY.Buckets) {
		t.Fatalf("pr_outcomes merges %d over %d buckets, want 3 over %d", total, len(qNY.PROutcomes.Buckets), len(qNY.Buckets))
	}
	if v := prGetQuality(f, a, "/api/analytics/quality?window=all").Rework.MergeDayActivity; v.Value == nil || *v.Value != 3 {
		t.Fatalf("UTC merge_day_activity = %+v, want 3 (the same merges on one UTC day)", v)
	}
	// Spend carries the same member as Quality for the same scope and window.
	spend := f.cookie(a, "/api/analytics/spend?window=all&tz="+ny)
	quality := f.cookie(a, "/api/analytics/quality?window=all&tz="+ny)
	if string(prMember(t, spend.Body.Bytes())) != string(prMember(t, quality.Body.Bytes())) {
		t.Fatalf("spend and quality disagree on pr_outcomes")
	}
}

// handler.New carries the configured retention into the analytics dependencies.
func TestNewWiresHistoryRetentionIntoAnalyticsLiveDB(t *testing.T) {
	h0, _, pool := cliLiveDB(t)
	cfg := h0.cfg
	cfg.HistoryRetention = 36 * time.Hour
	h := New(pool, h0.q, cfg, h0.box, nil, h0.wsvc, nil, hub.New(), h0.settings)
	if h.analyticsDeps == nil || h.analyticsDeps.historyRetention != 36*time.Hour {
		t.Fatalf("analyticsDeps = %+v, want historyRetention 36h", h.analyticsDeps)
	}
	cfg.HistoryRetention = 0
	if h := New(pool, h0.q, cfg, h0.box, nil, h0.wsvc, nil, hub.New(), h0.settings); h.analyticsDeps == nil || h.analyticsDeps.historyRetention != 0 {
		t.Fatalf("retention off: analyticsDeps = %+v", h.analyticsDeps)
	}
}

// prGetFlowRunEnd fetches Flow and returns its run_end_to_merge member, which a live response always carries.
func prGetFlowRunEnd(f *anFixture, caller uuid.UUID, path string) *apitypes.AnalyticsFlowRunEndToMergeDTO {
	f.t.Helper()
	dto := anDecodeFlow(f.t, f.cookie(caller, path))
	if dto.RunEndToMerge == nil {
		f.t.Fatalf("%s: response has no run_end_to_merge", path)
	}
	return dto.RunEndToMerge
}

// prWantSeconds requires a measure to be the value want (to a micro-second) and carry no reason.
func prWantSeconds(t *testing.T, label string, v apitypes.AnalyticsNullableNumberDTO, want float64) {
	t.Helper()
	if v.Value == nil || v.Reason != nil || *v.Value-want > 1e-6 || want-*v.Value > 1e-6 {
		t.Fatalf("%s = %+v, want %v with no reason", label, v, want)
	}
}

// prWantNoMergeHistory requires a measure to be null with the reason no_merge_history.
func prWantNoMergeHistory(t *testing.T, label string, v apitypes.AnalyticsNullableNumberDTO) {
	t.Helper()
	if v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
		t.Fatalf("%s = %+v, want null with no_merge_history", label, v)
	}
}

// prWantRunEnd requires the counts of a Flow run_end_to_merge member.
func prWantRunEnd(t *testing.T, label string, re *apitypes.AnalyticsFlowRunEndToMergeDTO, measured, none, provider, fallback int64) {
	t.Helper()
	if re.Measured != measured || re.NoRunEnd != none || re.TimeSources.Provider != provider || re.TimeSources.ObservationFallback != fallback {
		t.Fatalf("%s: run_end_to_merge = %+v, want measured %d, no_run_end %d, time sources %d/%d", label, *re, measured, none, provider, fallback)
	}
}

// PRD example 4: three PRs first merged in the window, their delivery runs ending 100 s, 200 s and
// 1000 s before the merge. Flow reports p50 200 s, p90 840 s (each percentile computed on its own)
// and measured 3; Quality carries the p50. A fourth PR whose only run ended after its merge is
// counted as no_run_end and leaves the percentiles alone.
func TestAnalyticsRunEndToMergeExampleLiveDB(t *testing.T) {
	f := newAnFixture(t, 2087)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "re1")
	first := prAt(f, 0, 1, 0)
	for i, gap := range []time.Duration{100 * time.Second, 200 * time.Second, 1000 * time.Second} {
		mr := int64(2000 + i)
		merge := prAt(f, 1+i, 10, 0)
		prRunEnding(f, a, repo, mr, merge.Add(-gap), "")
		prSeed(f, repo, mr, first, "merged", prOpened(first), prMergeProvider(merge))
	}
	prRunEnding(f, a, repo, 2003, prAt(f, 4, 11, 0), "") // finished after the merge below
	prSeed(f, repo, 2003, first, "merged", prOpened(first), prMergeObserved(prAt(f, 4, 10, 0)))
	prAssertNoEventAfterHead(f, repo)

	re := prGetFlowRunEnd(f, a, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "example", re, 3, 1, 3, 0)
	prWantSeconds(t, "p50", re.P50Seconds, 200)
	prWantSeconds(t, "p90", re.P90Seconds, 840)
	prWantSeconds(t, "quality run_end_to_merge_seconds", prGetQuality(f, a, "/api/analytics/quality?window=7d").Rework.RunEndToMergeSeconds, 200)
}

// Only the latest run that ended at or before the merge counts, and a run that ended exactly at the
// merge counts as a gap of zero seconds (a value, not a missing run end).
func TestAnalyticsRunEndToMergeLatestEligibleRunLiveDB(t *testing.T) {
	f := newAnFixture(t, 2088)
	a := f.user(false)
	repo, _ := f.repoOwnedBy(a, "re2")
	first := prAt(f, 0, 1, 0)
	merge := prAt(f, 2, 10, 0)
	prRunEnding(f, a, repo, 2100, merge.Add(-3*time.Hour), "")
	prRunEnding(f, a, repo, 2100, merge.Add(-time.Hour), "")
	prSeed(f, repo, 2100, first, "merged", prOpened(first), prMergeProvider(merge))
	prAssertNoEventAfterHead(f, repo)

	re := prGetFlowRunEnd(f, a, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "latest run", re, 1, 0, 1, 0)
	prWantSeconds(t, "p50", re.P50Seconds, 3600)
	prWantSeconds(t, "p90", re.P90Seconds, 3600)

	// A second PR whose run ended exactly at the merge: gaps 3600 and 0.
	merge2 := prAt(f, 3, 10, 0)
	prRunEnding(f, a, repo, 2101, merge2, "")
	prSeed(f, repo, 2101, first, "merged", prOpened(first), prMergeProvider(merge2))
	prAssertNoEventAfterHead(f, repo)
	re = prGetFlowRunEnd(f, a, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "run ending at the merge", re, 2, 0, 2, 0)
	prWantSeconds(t, "p50", re.P50Seconds, 1800)
	prWantSeconds(t, "p90", re.P90Seconds, 3240)
	prWantSeconds(t, "quality", prGetQuality(f, a, "/api/analytics/quality?window=7d").Rework.RunEndToMergeSeconds, 1800)
}

// The run-end filters: another user's run, a run of a kind that is not a delivery kind and a run
// that ended after the merge are ignored; the harness and repo filters apply to the runs; a PR no
// run of the scope references is not counted at all; owner B's later run on A's PR does not move
// A's view while the all-users view takes it.
func TestAnalyticsRunEndToMergeFiltersLiveDB(t *testing.T) {
	f := newAnFixture(t, 2089)
	admin, a, b := f.user(true), f.user(false), f.user(false)
	connA := f.conn(a)
	repoA, _ := f.repoOn(connA, "re3a")
	repoA2, _ := f.repoOn(connA, "re3a2")
	first := prAt(f, 0, 1, 0)
	mergeAt := func(day int) time.Time { return prAt(f, day, 10, 0) }
	seedMerged := func(repo uuid.UUID, mr int64, merge time.Time) {
		prSeed(f, repo, mr, first, "merged", prOpened(first), prMergeProvider(merge))
	}

	// PR 1: A's run 100 s before the merge. B's later run (10 s before), an eval trial (5 s before)
	// and a run that ended after the merge must all be ignored in A's view.
	prRunEnding(f, a, repoA, 3001, mergeAt(1).Add(-100*time.Second), "")
	prRunEnding(f, b, repoA, 3001, mergeAt(1).Add(-10*time.Second), "")
	prEvalTrialEnding(f, a, repoA, 3001, mergeAt(1).Add(-5*time.Second))
	prRunEnding(f, a, repoA, 3001, mergeAt(1).Add(time.Hour), "")
	seedMerged(repoA, 3001, mergeAt(1))
	// PR 2 (second repo): a claude run 50 s and a codex run 300 s before the merge.
	prRunEnding(f, a, repoA2, 3002, mergeAt(2).Add(-50*time.Second), "claude")
	prRunEnding(f, a, repoA2, 3002, mergeAt(2).Add(-300*time.Second), "codex")
	seedMerged(repoA2, 3002, mergeAt(2))
	// PR 3: only an unfinished run. PR 4: only a run that ended after the merge. Both count as
	// no_run_end.
	prRunUnfinished(f, a, repoA, 3003, prAt(f, 0, 2, 0))
	seedMerged(repoA, 3003, mergeAt(3))
	prRunEnding(f, a, repoA, 3004, mergeAt(4).Add(time.Minute), "")
	seedMerged(repoA, 3004, mergeAt(4))
	// PR 5: only B's run references it, 20 s before the merge. A has no run on it and B owns no
	// connection, so it is in neither owner's scope; only the all-users view counts it.
	prRunEnding(f, b, repoA, 3005, mergeAt(5).Add(-20*time.Second), "")
	seedMerged(repoA, 3005, mergeAt(5))
	prAssertNoEventAfterHead(f, repoA, repoA2)

	owner := "/api/analytics/flow?window=7d"
	re := prGetFlowRunEnd(f, a, owner)
	prWantRunEnd(t, "A", re, 2, 2, 2, 0)
	prWantSeconds(t, "A p50", re.P50Seconds, 75)
	prWantSeconds(t, "A p90", re.P90Seconds, 95)

	// The harness filter keeps only the codex run of PR 2: PRs whose runs all fail it leave the
	// scope, they are not counted as unmeasured.
	re = prGetFlowRunEnd(f, a, owner+"&harness=codex")
	prWantRunEnd(t, "A codex", re, 1, 0, 1, 0)
	prWantSeconds(t, "A codex p50", re.P50Seconds, 300)
	prWantSeconds(t, "A codex p90", re.P90Seconds, 300)
	// The repo filter: the second repo has only PR 2 (its latest run is the claude one); the first
	// has PR 1 measured and two unmeasured.
	re = prGetFlowRunEnd(f, a, owner+"&repo="+repoA2.String())
	prWantRunEnd(t, "A repo 2", re, 1, 0, 1, 0)
	prWantSeconds(t, "A repo 2 p50", re.P50Seconds, 50)
	re = prGetFlowRunEnd(f, a, owner+"&repo="+repoA.String())
	prWantRunEnd(t, "A repo 1", re, 1, 2, 1, 0)
	prWantSeconds(t, "A repo 1 p50", re.P50Seconds, 100)

	// B owns no connection that observed anything.
	re = prGetFlowRunEnd(f, b, owner)
	prWantRunEnd(t, "B", re, 0, 0, 0, 0)
	prWantNoMergeHistory(t, "B p50", re.P50Seconds)

	// All users: B's later run takes PR 1 (10 s), PR 5 joins (20 s) and PR 2 keeps 50 s.
	re = prGetFlowRunEnd(f, admin, "/api/admin/analytics/flow?window=7d")
	prWantRunEnd(t, "all users", re, 3, 2, 3, 0)
	prWantSeconds(t, "all users p50", re.P50Seconds, 20)
	prWantSeconds(t, "all users p90", re.P90Seconds, 44)
	// An admin selecting user=A reads what A's owner route reads.
	sel := prGetFlowRunEnd(f, admin, "/api/admin/analytics/flow?window=7d&user="+a.String())
	prWantRunEnd(t, "admin user=A", sel, 2, 2, 2, 0)
	prWantSeconds(t, "admin user=A p50", sel.P50Seconds, 75)
}

// A PR is (repo_id, mr_iid): the same mr_iid in two of the owner's repos is two PRs. Repo 1's PR
// 5000 merges on day 1 (its own run ended 100 s before) and closes on day 0; repo 2's PR 5000
// merges on day 2 (its latest run ended 400 s before) and closes on day 3, and repo 2 also has a
// run that ended 10 s before repo 1's merge. Every count is per repo: merged [0 1 1 0 0 0 0],
// closed [1 0 0 1 0 0 0], run-end gaps 100 s and 400 s (p50 250, p90 370). Reading events by
// mr_iid alone (the LATERAL without its repo_id key) would double the merges and the closes, and
// matching runs by mr_iid alone (the re join without its repo_id key) would pair repo 1's merge
// with repo 2's later run, a gap of 10 s.
func TestAnalyticsPROutcomesSameMRInTwoReposLiveDB(t *testing.T) {
	f := newAnFixture(t, 2091)
	a := f.user(false)
	conn := f.conn(a)
	repo1, _ := f.repoOn(conn, "pr5a")
	repo2, _ := f.repoOn(conn, "pr5b")
	const mr = int64(5000)
	first := prAt(f, 0, 1, 0)
	merge1, merge2 := prAt(f, 1, 10, 0), prAt(f, 2, 10, 0)
	prRunEnding(f, a, repo1, mr, merge1.Add(-100*time.Second), "")
	prRunEnding(f, a, repo2, mr, merge1.Add(-10*time.Second), "")
	prRunEnding(f, a, repo2, mr, merge2.Add(-400*time.Second), "")
	prSeed(f, repo1, mr, first, "merged", prOpened(first),
		prCloseProvider(prAt(f, 0, 3, 0)), prReopen(prAt(f, 0, 4, 0)), prMergeProvider(merge1))
	prSeed(f, repo2, mr, first, "merged", prOpened(first),
		prCloseProvider(prAt(f, 3, 3, 0)), prReopen(prAt(f, 3, 4, 0)), prMergeProvider(merge2))
	prAssertNoEventAfterHead(f, repo1, repo2)

	pr := prGetSpend(f, a, "/api/analytics/spend?window=7d")
	merged, _ := prSeries(pr, false)
	prWantInts(t, "merged", merged, []int64{0, 1, 1, 0, 0, 0, 0})
	closed, _ := prSeries(pr, true)
	prWantInts(t, "closed", closed, []int64{1, 0, 0, 1, 0, 0, 0})

	re := prGetFlowRunEnd(f, a, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "two repos", re, 2, 0, 2, 0)
	prWantSeconds(t, "p50", re.P50Seconds, 250)
	prWantSeconds(t, "p90", re.P90Seconds, 370)
	prWantSeconds(t, "quality run_end_to_merge_seconds", prGetQuality(f, a, "/api/analytics/quality?window=7d").Rework.RunEndToMergeSeconds, 250)
}

// With nothing measured both percentiles are null with the reason no_merge_history, in Flow and in
// Quality, whether the scope has unmeasured merges or no history at all; the counts stay numbers.
func TestAnalyticsRunEndToMergeNothingMeasuredLiveDB(t *testing.T) {
	f := newAnFixture(t, 2090)
	a, empty := f.user(false), f.user(false)
	repo, _ := f.repoOwnedBy(a, "re4")
	first := prAt(f, 0, 1, 0)
	prRunUnfinished(f, a, repo, 4001, prAt(f, 0, 2, 0))
	prSeed(f, repo, 4001, first, "merged", prOpened(first), prMergeProvider(prAt(f, 2, 10, 0)))
	prAssertNoEventAfterHead(f, repo)

	re := prGetFlowRunEnd(f, a, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "unmeasured", re, 0, 1, 0, 0)
	prWantNoMergeHistory(t, "p50", re.P50Seconds)
	prWantNoMergeHistory(t, "p90", re.P90Seconds)
	prWantNoMergeHistory(t, "quality", prGetQuality(f, a, "/api/analytics/quality?window=7d").Rework.RunEndToMergeSeconds)

	re = prGetFlowRunEnd(f, empty, "/api/analytics/flow?window=7d")
	prWantRunEnd(t, "no history", re, 0, 0, 0, 0)
	prWantNoMergeHistory(t, "p50", re.P50Seconds)
	prWantNoMergeHistory(t, "p90", re.P90Seconds)
	prWantNoMergeHistory(t, "quality", prGetQuality(f, empty, "/api/analytics/quality?window=7d").Rework.RunEndToMergeSeconds)
}

// Spend passes withRunEnd false so the statements skip the run end window; the Spend response must
// not change by a byte. On a fixture whose merges have run ends (two measured and one whose only run
// ended after its merge), the reader called for Spend (false) and for Quality or
// Flow (true) returns the same pr_outcomes DTO, byte for byte, for the owner scope and the
// all-users scope, and only the true result carries the run end. The Spend route's pr_outcomes
// member is that same value, so the response is what the Spend PR outcomes tests already pin.
func TestAnalyticsPROutcomesSpendUnchangedWithoutRunEndLiveDB(t *testing.T) {
	f := newAnFixture(t, 2092)
	admin, a := f.user(true), f.user(false)
	repo, _ := f.repoOwnedBy(a, "pro12")
	first := prAt(f, 0, 1, 0)
	for i, gap := range []time.Duration{100 * time.Second, 1000 * time.Second} {
		mr := int64(1200 + i)
		merge := prAt(f, 1+i, 10, 0)
		prRunEnding(f, a, repo, mr, merge.Add(-gap), "")
		prSeed(f, repo, mr, first, "merged", prOpened(first), prMergeProvider(merge))
	}
	prRunEnding(f, a, repo, 1202, prAt(f, 4, 11, 0), "") // finished after the merge: unmeasured
	prSeed(f, repo, 1202, first, "merged", prOpened(first), prMergeObserved(prAt(f, 4, 10, 0)))
	prRun(f, a, repo, 1203, prAt(f, 0, 2, 0), "") // a closed PR: counted by the closes, not a merge
	prSeed(f, repo, 1203, first, "closed", prOpened(first), prCloseProvider(prAt(f, 3, 9, 0)))
	prAssertNoEventAfterHead(f, repo)

	d := f.h.analyticsDeps
	for _, c := range []struct {
		name, query, path string
		admin             bool
		caller            uuid.UUID
		measured, none    int64
	}{
		{"owner", "window=7d", "/api/analytics/spend?window=7d", false, a, 2, 1},
		{"all users", "window=7d", "/api/admin/analytics/spend?window=7d", true, admin, 2, 1},
	} {
		req := mustParseAnalytics(t, c.query, c.admin, analytics.SectionSpend, c.caller)
		var off, on prOutcomesResult
		err := store.RunAnalyticsSnapshot(context.Background(), f.pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			loc, err := d.authorize(ctx, s, req)
			if err != nil {
				return err
			}
			earliest, err := d.historyStart(ctx, s, req)
			if err != nil {
				return err
			}
			bounds, err := analytics.ComputeBounds(f.now, loc, req.window, earliest)
			if err != nil {
				return err
			}
			if off, err = d.prOutcomes(ctx, s, req, bounds, loc, f.now, false); err != nil {
				return err
			}
			on, err = d.prOutcomes(ctx, s, req, bounds, loc, f.now, true)
			return err
		})
		if err != nil {
			t.Fatalf("%s: read PR outcomes: %v", c.name, err)
		}
		offJSON, err1 := json.Marshal(off.dto)
		onJSON, err2 := json.Marshal(on.dto)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: marshal: %v %v", c.name, err1, err2)
		}
		if string(offJSON) != string(onJSON) {
			t.Errorf("%s: the Spend pr_outcomes depends on the run end flag:\n without: %s\n with:    %s", c.name, offJSON, onJSON)
		}
		if off.merges != on.merges || off.mergeDays != on.mergeDays {
			t.Errorf("%s: merge counts differ with the flag: %d/%d vs %d/%d", c.name, off.merges, off.mergeDays, on.merges, on.mergeDays)
		}
		// Calibration: the flag matters to the run end, and only to it.
		if on.runEnd.Measured != c.measured || on.runEnd.NoRunEnd != c.none || on.runEnd.P50 == nil {
			t.Errorf("%s: run end with the flag = %+v, want measured %d and no_run_end %d", c.name, on.runEnd, c.measured, c.none)
		}
		if re := off.runEnd; re.Measured != 0 || re.NoRunEnd != 0 || re.P50 != nil || re.P90 != nil || re.Provider != 0 || re.ObservationFallback != 0 {
			t.Errorf("%s: run end without the flag = %+v, want none", c.name, re)
		}
		// The route serves exactly that member.
		if got := prMember(t, f.cookie(c.caller, c.path).Body.Bytes()); string(got) != string(offJSON) {
			t.Errorf("%s: the Spend route's pr_outcomes differs from the reader's:\n route:  %s\n reader: %s", c.name, got, offJSON)
		}
	}

	// Each route asks for the run end only when it reads it: Spend never, Quality and Flow always.
	var flags []bool
	d.onPROutcomes = func(withRunEnd bool) { flags = append(flags, withRunEnd) }
	t.Cleanup(func() { d.onPROutcomes = nil })
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/api/analytics/spend?window=7d", false},
		{"/api/analytics/quality?window=7d", true},
		{"/api/analytics/flow?window=7d", true},
	} {
		flags = nil
		if rec := f.cookie(a, c.path); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", c.path, rec.Code)
		}
		if len(flags) != 1 || flags[0] != c.want {
			t.Errorf("%s: PR outcomes reads asked for the run end %v, want exactly [%v]", c.path, flags, c.want)
		}
	}
}
