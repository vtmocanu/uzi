package handler

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: PR outcomes tests that need no database. The coverage verdicts, the sums, the
// limitation list, the horizon arithmetic, the statement selection and the Quality mapping are
// pure functions of the store document and the calendar.

// prDay is the start of 2031-06-<d> UTC.
func prDay(d int) time.Time { return time.Date(2031, 6, d, 0, 0, 0, 0, time.UTC) }

// prDayBounds is a calendar of n one-day buckets starting at 2031-06-01 (only the bucket arrays
// matter to buildPROutcomes).
func prDayBounds(n int) analytics.Bounds {
	var b analytics.Bounds
	for i := 0; i < n; i++ {
		b.BucketStarts = append(b.BucketStarts, prDay(1+i))
		b.BucketEnds = append(b.BucketEnds, prDay(2+i))
	}
	b.From = b.BucketStarts[0]
	return b
}

func prDoc(x *time.Time, mergeDays int64, buckets ...store.AnalyticsPROutcomesBucket) store.AnalyticsPROutcomesDoc {
	doc := store.AnalyticsPROutcomesDoc{MergeDays: mergeDays, Buckets: buckets}
	for i := range doc.Buckets {
		doc.Buckets[i].Index = i
		// Every counted merge is unmeasured unless a test sets doc.RunEnd itself.
		doc.RunEnd.NoRunEnd += doc.Buckets[i].Merged
	}
	if x != nil {
		s := x.UTC().Format("2006-01-02T15:04:05.000000Z")
		doc.HistoryStart = &s
	}
	return doc
}

func prTime(t time.Time) *time.Time { return &t }

// emptyPROutcomes is the result of a scope with no recorded history over the calendar b.
func emptyPROutcomes(t *testing.T, b analytics.Bounds) prOutcomesResult {
	t.Helper()
	doc := store.AnalyticsPROutcomesDoc{Buckets: make([]store.AnalyticsPROutcomesBucket, len(b.BucketStarts))}
	for i := range doc.Buckets {
		doc.Buckets[i].Index = i
	}
	res, err := buildPROutcomes(doc, b, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

type prCell struct {
	value    *int64
	reason   string
	coverage string
}

func prInt(v int64) *int64 { return &v }

func checkCell(t *testing.T, label string, got apitypes.AnalyticsPROutcomeCountDTO, want prCell) {
	t.Helper()
	if got.Coverage != want.coverage {
		t.Errorf("%s coverage = %q, want %q", label, got.Coverage, want.coverage)
	}
	switch {
	case want.value == nil && got.Value != nil:
		t.Errorf("%s value = %d, want null", label, *got.Value)
	case want.value != nil && (got.Value == nil || *got.Value != *want.value):
		t.Errorf("%s value = %v, want %d", label, got.Value, *want.value)
	}
	switch {
	case want.reason == "" && got.Reason != nil:
		t.Errorf("%s reason = %q, want null", label, *got.Reason)
	case want.reason != "" && (got.Reason == nil || *got.Reason != want.reason):
		t.Errorf("%s reason = %v, want %q", label, got.Reason, want.reason)
	}
}

// The coverage verdicts of the merged and closed series, including every equality edge. Five
// day buckets D1..D5 (D<n> = [prDay(n), prDay(n+1))). Each row names X (history start), H
// (horizon) and the verdict of each bucket for each series.
func TestPROutcomesCoverageTable(t *testing.T) {
	const (
		cmp = prCoverageComplete
		par = prCoveragePartial
		pre = prCoveragePreTracking
		trm = prCoverageRetentionTrimmed
	)
	hour := func(d, h int) time.Time { return prDay(d).Add(time.Duration(h) * time.Hour) }
	cases := []struct {
		name   string
		x      time.Time
		h      *time.Time
		merged [5]string
		closed [5]string
	}{
		{"x at a bucket start", prDay(3), nil,
			[5]string{pre, pre, par, cmp, cmp}, [5]string{pre, pre, par, cmp, cmp}},
		{"x inside a bucket", hour(3, 5), nil,
			[5]string{pre, pre, par, cmp, cmp}, [5]string{pre, pre, par, cmp, cmp}},
		{"x at a bucket end is the next bucket start", prDay(4), nil,
			[5]string{pre, pre, pre, par, cmp}, [5]string{pre, pre, pre, par, cmp}},
		{"x before every bucket", prDay(1).Add(-time.Hour), nil,
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{cmp, cmp, cmp, cmp, cmp}},
		{"x after every bucket", prDay(9), nil,
			[5]string{pre, pre, pre, pre, pre}, [5]string{pre, pre, pre, pre, pre}},
		// Retention on: e == H is trimmed, s == H is partial, merged is never trimmed.
		{"h at a bucket end", prDay(1).Add(-48 * time.Hour), prTime(prDay(3)),
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{trm, trm, par, cmp, cmp}},
		{"h inside a bucket", prDay(1).Add(-48 * time.Hour), prTime(hour(3, 12)),
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{trm, trm, par, cmp, cmp}},
		{"h before every bucket", prDay(1).Add(-48 * time.Hour), prTime(prDay(1).Add(-time.Hour)),
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{cmp, cmp, cmp, cmp, cmp}},
		{"h at the first bucket start", prDay(1).Add(-48 * time.Hour), prTime(prDay(1)),
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{par, cmp, cmp, cmp, cmp}},
		{"h after every bucket", prDay(1).Add(-48 * time.Hour), prTime(prDay(9)),
			[5]string{cmp, cmp, cmp, cmp, cmp}, [5]string{trm, trm, trm, trm, trm}},
		// A bucket wholly before both X and H is trimmed, not pre_tracking.
		{"trimmed beats pre_tracking", prDay(4), prTime(prDay(3)),
			[5]string{pre, pre, pre, par, cmp}, [5]string{trm, trm, pre, par, cmp}},
		// pre_tracking beats partial when the bucket ends at X and also contains H.
		{"pre_tracking beats the horizon partial", prDay(3), prTime(hour(2, 6)),
			[5]string{pre, pre, par, cmp, cmp}, [5]string{trm, pre, par, cmp, cmp}},
		// A bucket containing both X and H is partial once.
		{"x and h in one bucket", hour(3, 2), prTime(hour(3, 9)),
			[5]string{pre, pre, par, cmp, cmp}, [5]string{trm, trm, par, cmp, cmp}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bk := make([]store.AnalyticsPROutcomesBucket, 5)
			for i := range bk {
				bk[i] = store.AnalyticsPROutcomesBucket{Merged: 1, MergedProvider: 1, Closed: 2, ClosedProvider: 2}
			}
			res, err := buildPROutcomes(prDoc(&tc.x, 5, bk...), prDayBounds(5), tc.h, true)
			if err != nil {
				t.Fatal(err)
			}
			for i, c := range res.dto.Buckets {
				checkCell(t, "merged["+string(rune('0'+i))+"]", c.Merged, prCell{value: prInt(1), coverage: tc.merged[i]})
				want := prCell{value: prInt(2), coverage: tc.closed[i]}
				if tc.closed[i] == trm {
					want = prCell{reason: "retention_trimmed", coverage: trm}
				}
				checkCell(t, "closed["+string(rune('0'+i))+"]", c.Closed, want)
				if c.Index != i {
					t.Errorf("bucket %d index = %d", i, c.Index)
				}
			}
		})
	}
}

// No head in scope: every cell is null with not_recorded and nothing is zero.
func TestPROutcomesNoHeadIsNotRecordedNeverZero(t *testing.T) {
	for _, h := range []*time.Time{nil, prTime(prDay(3))} {
		res, err := buildPROutcomes(prDoc(nil, 0, make([]store.AnalyticsPROutcomesBucket, 3)...), prDayBounds(3), h, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.dto.HistoryStart != nil || res.dto.ClosedStart != nil {
			t.Fatalf("history_start/closed_start = %v/%v, want null", res.dto.HistoryStart, res.dto.ClosedStart)
		}
		for i, c := range res.dto.Buckets {
			for name, cell := range map[string]apitypes.AnalyticsPROutcomeCountDTO{"merged": c.Merged, "closed": c.Closed} {
				checkCell(t, name+"["+string(rune('0'+i))+"]", cell, prCell{reason: "not_recorded", coverage: "not_recorded"})
			}
		}
		if res.merges != 0 || res.dto.Buckets == nil || len(res.dto.Buckets) != 3 {
			t.Fatalf("merges %d buckets %v", res.merges, res.dto.Buckets)
		}
		if !slices.Equal(res.dto.Limitations, prOutcomesLimitations) {
			t.Fatalf("limitations = %v", res.dto.Limitations)
		}
	}
}

func TestPROutcomesClosedStartIsTheLaterOfHistoryStartAndHorizon(t *testing.T) {
	bk := make([]store.AnalyticsPROutcomesBucket, 2)
	x := prDay(5)
	for _, tc := range []struct {
		h    *time.Time
		want time.Time
	}{
		{nil, x},
		{prTime(prDay(2)), x},
		{prTime(x), x},
		{prTime(prDay(7)), prDay(7)},
	} {
		res, err := buildPROutcomes(prDoc(&x, 0, bk...), prDayBounds(2), tc.h, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.dto.HistoryStart == nil || !res.dto.HistoryStart.Equal(x) {
			t.Fatalf("history_start = %v, want %v", res.dto.HistoryStart, x)
		}
		if res.dto.ClosedStart == nil || !res.dto.ClosedStart.Equal(tc.want) {
			t.Fatalf("closed_start = %v, want %v (h=%v)", res.dto.ClosedStart, tc.want, tc.h)
		}
	}
}

// Time sources and bootstrap counts: merged sums cover every bucket, closed sums and the
// closed bootstrap count skip the retention-trimmed buckets, the merged bootstrap count does not.
func TestPROutcomesSumsExcludeTrimmedClosedBuckets(t *testing.T) {
	x := prDay(1).Add(-72 * time.Hour)
	bk := []store.AnalyticsPROutcomesBucket{
		{Merged: 3, MergedProvider: 2, MergedFallback: 1, Closed: 5, ClosedProvider: 4, ClosedFallback: 1, BootstrapMerged: 1, BootstrapClosed: 10},
		{Merged: 2, MergedProvider: 2, Closed: 7, ClosedProvider: 7, BootstrapMerged: 2, BootstrapClosed: 20},
		{Merged: 1, MergedProvider: 1, Closed: 1, ClosedProvider: 1, BootstrapMerged: 4, BootstrapClosed: 40},
	}
	// H = prDay(3): buckets 0 and 1 end at or before it and are trimmed; bucket 2 is not.
	res, err := buildPROutcomes(prDoc(&x, 3, bk...), prDayBounds(3), prTime(prDay(3)), true)
	if err != nil {
		t.Fatal(err)
	}
	d := res.dto
	if d.MergedTimeSources.Provider != 5 || d.MergedTimeSources.ObservationFallback != 1 {
		t.Errorf("merged_time_sources = %+v", d.MergedTimeSources)
	}
	if d.ClosedTimeSources.Provider != 1 || d.ClosedTimeSources.ObservationFallback != 0 {
		t.Errorf("closed_time_sources = %+v, want the one untrimmed bucket only", d.ClosedTimeSources)
	}
	if d.BootstrapWithoutTime.Merged != 7 || d.BootstrapWithoutTime.Closed != 40 {
		t.Errorf("bootstrap_without_time = %+v, want merged 7 (all buckets) closed 40 (untrimmed)", d.BootstrapWithoutTime)
	}
	if res.merges != 6 || res.mergeDays != 3 {
		t.Errorf("merges/mergeDays = %d/%d", res.merges, res.mergeDays)
	}
	if !slices.Contains(d.Limitations, "observation_time_fallback") {
		t.Errorf("a counted merge uses the fallback; limitations = %v", d.Limitations)
	}
}

func TestPROutcomesLimitationsOrderAndFallbackCode(t *testing.T) {
	always := []string{
		"reverted_transitions_unseen", "pre_tracking_terminal_states", "connection_owner_observations_only",
		"unwatched_prs_not_recorded", "close_edge_gap", "skewed_observations_dropped", "retention_policy_history_unknown",
	}
	x := prDay(1).Add(-time.Hour)
	for _, tc := range []struct {
		name string
		bk   store.AnalyticsPROutcomesBucket
		h    *time.Time
		want []string
	}{
		{"provider only", store.AnalyticsPROutcomesBucket{Merged: 1, MergedProvider: 1, Closed: 1, ClosedProvider: 1}, nil, always},
		{"merge fallback", store.AnalyticsPROutcomesBucket{Merged: 1, MergedFallback: 1}, nil, append(slices.Clone(always), "observation_time_fallback")},
		{"close fallback", store.AnalyticsPROutcomesBucket{Closed: 1, ClosedFallback: 1}, nil, append(slices.Clone(always), "observation_time_fallback")},
		// A fallback close only in a trimmed bucket is not counted, so it adds no code.
		{"trimmed fallback close", store.AnalyticsPROutcomesBucket{Closed: 1, ClosedFallback: 1}, prTime(prDay(2)), always},
		{"retention on", store.AnalyticsPROutcomesBucket{}, prTime(prDay(3)), always},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := buildPROutcomes(prDoc(&x, 1, tc.bk), prDayBounds(1), tc.h, true)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.dto.Limitations, tc.want) {
				t.Fatalf("limitations = %v, want %v", res.dto.Limitations, tc.want)
			}
		})
	}
	// The shared list is never aliased by a response that appends to it.
	res, err := buildPROutcomes(prDoc(&x, 1, store.AnalyticsPROutcomesBucket{Merged: 1, MergedFallback: 1}), prDayBounds(1), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.dto.Limitations, "observation_time_fallback") {
		t.Fatalf("limitations = %v", res.dto.Limitations)
	}
	if len(prOutcomesLimitations) != 7 {
		t.Fatalf("package list mutated: %v", prOutcomesLimitations)
	}
}

func TestPROutcomesRejectsContradictoryDocuments(t *testing.T) {
	x := prDay(1)
	if _, err := buildPROutcomes(prDoc(&x, 0, store.AnalyticsPROutcomesBucket{Merged: 2, MergedProvider: 2}), prDayBounds(1), nil, true); err == nil {
		t.Error("merges with no merge day must be an error")
	}
	if _, err := buildPROutcomes(prDoc(&x, 0, store.AnalyticsPROutcomesBucket{Closed: 2, ClosedProvider: 2}), prDayBounds(1), nil, true); err != nil {
		t.Errorf("closes alone with no merge day are fine: %v", err)
	}
	if _, err := buildPROutcomes(prDoc(&x, 1, make([]store.AnalyticsPROutcomesBucket, 2)...), prDayBounds(1), nil, true); err == nil {
		t.Error("a bucket count that differs from the calendar must be an error")
	}
	bad := prDoc(&x, 0, store.AnalyticsPROutcomesBucket{})
	bad.Buckets[0].Index = 3
	if _, err := buildPROutcomes(bad, prDayBounds(1), nil, true); err == nil {
		t.Error("a misplaced bucket index must be an error")
	}
	junk := "yesterday"
	bad = prDoc(nil, 0, store.AnalyticsPROutcomesBucket{})
	bad.HistoryStart = &junk
	if _, err := buildPROutcomes(bad, prDayBounds(1), nil, true); err == nil {
		t.Error("an unparsable history start must be an error")
	}
}

// The horizon is retention before now at microsecond precision, none when retention is off.
func TestRetentionHorizon(t *testing.T) {
	now := time.Date(2031, 6, 15, 12, 0, 0, 123456000, time.UTC)
	if h := retentionHorizon(now, 0); h != nil {
		t.Fatalf("retention off: horizon %v, want nil", h)
	}
	if h := retentionHorizon(now, -time.Hour); h != nil {
		t.Fatalf("negative retention: horizon %v, want nil", h)
	}
	if h := retentionHorizon(now, 48*time.Hour); h == nil || !h.Equal(time.Date(2031, 6, 13, 12, 0, 0, 123456000, time.UTC)) {
		t.Fatalf("48h horizon = %v", h)
	}
	// A retention with a sub-microsecond part truncates toward zero microseconds, as the sweep does.
	ret := 24*time.Hour + 1500*time.Nanosecond
	want := now.Add(-(24*time.Hour + time.Microsecond))
	if h := retentionHorizon(now, ret); h == nil || !h.Equal(want) {
		t.Fatalf("sub-microsecond retention horizon = %v, want %v", h, want)
	}
}

// Owner and all-scope statements: only req.allUsers picks the all statement; an admin's selected
// user reads exactly what that user's owner route reads.
func TestPROutcomesStatementSelection(t *testing.T) {
	caller, selected, repo := uuid.New(), uuid.New(), uuid.New()
	b := prDayBounds(3)
	days := []time.Time{prDay(1), prDay(2), prDay(3)}

	owner := buildPROutcomesStatement(mustParseAnalytics(t, "", false, analytics.SectionSpend, caller), b, days, false)
	if owner.owner == nil || owner.all != nil || owner.owner.UserID != caller {
		t.Fatalf("owner route statement = %+v", owner)
	}
	adminUser := buildPROutcomesStatement(mustParseAnalytics(t, "user="+selected.String(), true, analytics.SectionSpend, caller), b, days, false)
	if adminUser.owner == nil || adminUser.all != nil || adminUser.owner.UserID != selected {
		t.Fatalf("admin user=<uuid> must use the owner statement for the selected user: %+v", adminUser)
	}
	all := buildPROutcomesStatement(mustParseAnalytics(t, "", true, analytics.SectionSpend, caller), b, days, false)
	if all.all == nil || all.owner != nil {
		t.Fatalf("admin all-users must use the all statement: %+v", all)
	}
	if got := mustParseAnalytics(t, "user=all", true, analytics.SectionQuality, caller); !got.allUsers {
		t.Fatal("user=all must span every user")
	}

	// Parameters: the filters, the bucket arrays, the day grid and from.
	req := mustParseAnalytics(t, "repo="+repo.String()+"&harness=codex&kind=issue", false, analytics.SectionSpend, caller)
	p := buildPROutcomesStatement(req, b, days, false).owner
	if !p.RepoID.Valid || p.RepoID.Bytes != repo || !p.Harness.Valid || p.Harness.String != "codex" {
		t.Fatalf("filters = repo %+v harness %+v", p.RepoID, p.Harness)
	}
	if !slices.Equal(p.Kinds, []string{runkind.Issue}) || !slices.Equal(p.DeliveryKinds, runkind.Delivery()) {
		t.Fatalf("kinds = %v delivery kinds = %v", p.Kinds, p.DeliveryKinds)
	}
	if len(p.BucketStarts) != 3 || len(p.BucketEnds) != 3 || len(p.DayStarts) != 3 {
		t.Fatalf("arrays = %d/%d/%d", len(p.BucketStarts), len(p.BucketEnds), len(p.DayStarts))
	}
	if !p.From.Valid || !p.From.Time.Equal(b.From) {
		t.Fatalf("from = %v, want %v", p.From, b.From)
	}
	if p.WithRunEnd {
		t.Fatal("with_run_end must be false when the caller does not read the run end")
	}
	// Quality and Flow ask for the run end: both statements carry it.
	if !buildPROutcomesStatement(req, b, days, true).owner.WithRunEnd ||
		!buildPROutcomesStatement(mustParseAnalytics(t, "", true, analytics.SectionQuality, caller), b, days, true).all.WithRunEnd {
		t.Fatal("with_run_end must be true when the caller reads the run end")
	}
	// An empty scope still passes non-nil arrays.
	empty := buildPROutcomesStatement(mustParseAnalytics(t, "", false, analytics.SectionSpend, caller), analytics.Bounds{}, []time.Time{}, false).owner
	if empty.BucketStarts == nil || empty.BucketEnds == nil || empty.DayStarts == nil {
		t.Fatal("an empty calendar must still pass non-nil arrays")
	}
}

func TestQualityMergeDayActivityMapping(t *testing.T) {
	v := qualityMergeDayActivity(prOutcomesResult{merges: 3, mergeDays: 2})
	if v.Value == nil || *v.Value != 1.5 || v.Reason != nil {
		t.Fatalf("3 merges over 2 days = %+v, want 1.5 with no reason", v)
	}
	for _, r := range []prOutcomesResult{{}, {merges: 0, mergeDays: 4}} {
		n := qualityMergeDayActivity(r)
		if n.Value != nil || n.Reason == nil || *n.Reason != "no_merge_history" {
			t.Fatalf("no merges = %+v, want null with no_merge_history", n)
		}
	}
	// Nothing measured: run_end_to_merge_seconds is null with reason no_merge_history.
	req := mustParseAnalytics(t, "window=7d", false, analytics.SectionQuality, uuid.New())
	b := mustQualityBounds(t)
	dto := mapAnalyticsQuality(req, b, store.AnalyticsQualityDoc{}, prOutcomesResult{merges: 6, mergeDays: 4})
	if m := dto.Rework.MergeDayActivity; m.Value == nil || *m.Value != 1.5 {
		t.Fatalf("merge_day_activity = %+v", m)
	}
	if r := dto.Rework.RunEndToMergeSeconds; r.Value != nil || r.Reason == nil || *r.Reason != "no_merge_history" {
		t.Fatalf("run_end_to_merge_seconds = %+v", r)
	}
	// Measured: the Quality value is the p50 and not the p90.
	p50, p90 := 200.0, 840.0
	dto = mapAnalyticsQuality(req, b, store.AnalyticsQualityDoc{}, prOutcomesResult{
		merges: 4, mergeDays: 1,
		runEnd: store.AnalyticsPROutcomesRunEnd{Measured: 3, NoRunEnd: 1, P50: &p50, P90: &p90, Provider: 3},
	})
	if r := dto.Rework.RunEndToMergeSeconds; r.Value == nil || *r.Value != 200 || r.Reason != nil {
		t.Fatalf("run_end_to_merge_seconds = %+v, want 200 with no reason", r)
	}
}

// The run end to merge of the PR outcomes maps into the Flow DTO, with both percentiles null and
// the reason no_merge_history exactly when nothing is measured, and a response never aliases the
// memoized result.
func TestFlowRunEndToMergeMapping(t *testing.T) {
	p50, p90 := 200.0, 840.0
	res := prOutcomesResult{runEnd: store.AnalyticsPROutcomesRunEnd{
		Measured: 3, NoRunEnd: 1, P50: &p50, P90: &p90, Provider: 2, ObservationFallback: 1,
	}}
	got := flowRunEndToMerge(res)
	if got.Measured != 3 || got.NoRunEnd != 1 || got.TimeSources.Provider != 2 || got.TimeSources.ObservationFallback != 1 {
		t.Fatalf("counts = %+v", got)
	}
	if v := got.P50Seconds; v.Value == nil || *v.Value != 200 || v.Reason != nil {
		t.Fatalf("p50 = %+v", v)
	}
	if v := got.P90Seconds; v.Value == nil || *v.Value != 840 || v.Reason != nil {
		t.Fatalf("p90 = %+v", v)
	}
	*got.P50Seconds.Value = -1
	if p50 != 200 {
		t.Fatal("the response aliases the shared result")
	}

	none := flowRunEndToMerge(prOutcomesResult{runEnd: store.AnalyticsPROutcomesRunEnd{NoRunEnd: 2}})
	for name, v := range map[string]apitypes.AnalyticsNullableNumberDTO{"p50": none.P50Seconds, "p90": none.P90Seconds} {
		if v.Value != nil || v.Reason == nil || *v.Reason != "no_merge_history" {
			t.Fatalf("%s with nothing measured = %+v", name, v)
		}
	}
	if none.Measured != 0 || none.NoRunEnd != 2 {
		t.Fatalf("counts = %+v", none)
	}
}

// A run end document that contradicts the merge count is an error, never a wrong value.
func TestPROutcomesRejectsContradictoryRunEnd(t *testing.T) {
	x := prDay(1)
	p := 10.0
	merged := store.AnalyticsPROutcomesBucket{Merged: 2, MergedProvider: 2}
	good := store.AnalyticsPROutcomesRunEnd{Measured: 2, P50: &p, P90: &p, Provider: 2}
	for name, re := range map[string]store.AnalyticsPROutcomesRunEnd{
		"counts miss a merge":       {Measured: 1, P50: &p, P90: &p, Provider: 1},
		"split misses a measured":   {Measured: 2, P50: &p, P90: &p, Provider: 1},
		"measured without p50":      {Measured: 2, P90: &p, Provider: 2},
		"measured without p90":      {Measured: 2, P50: &p, Provider: 2},
		"percentile with none":      {NoRunEnd: 2, P50: &p},
		"negative unmeasured count": {Measured: 3, NoRunEnd: -1, P50: &p, P90: &p, Provider: 3},
	} {
		doc := prDoc(&x, 1, merged)
		doc.RunEnd = re
		if _, err := buildPROutcomes(doc, prDayBounds(1), nil, true); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	doc := prDoc(&x, 1, merged)
	doc.RunEnd = good
	if _, err := buildPROutcomes(doc, prDayBounds(1), nil, true); err != nil {
		t.Errorf("a consistent run end is fine: %v", err)
	}
}

// Without the run end (Spend) the statement did not compute it: the member is neither checked
// against the merge count nor carried, while everything else is built the same.
func TestPROutcomesWithoutRunEndIgnoresTheMember(t *testing.T) {
	x := prDay(1)
	p := 10.0
	merged := store.AnalyticsPROutcomesBucket{Merged: 2, MergedProvider: 2}
	doc := prDoc(&x, 1, merged)
	doc.RunEnd = store.AnalyticsPROutcomesRunEnd{Measured: 1, P50: &p, Provider: 1} // contradicts the 2 merges
	if _, err := buildPROutcomes(doc, prDayBounds(1), nil, true); err == nil {
		t.Fatal("with the run end, the contradictory member must be an error")
	}
	without, err := buildPROutcomes(doc, prDayBounds(1), nil, false)
	if err != nil {
		t.Fatalf("without the run end the member is not read: %v", err)
	}
	if without.runEnd.Measured != 0 || without.runEnd.NoRunEnd != 0 || without.runEnd.P50 != nil || without.runEnd.P90 != nil {
		t.Fatalf("a result without the run end carries run end values: %+v", without.runEnd)
	}
	good := prDoc(&x, 1, merged)
	with, err := buildPROutcomes(good, prDayBounds(1), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if with.merges != without.merges || with.mergeDays != without.mergeDays {
		t.Fatalf("merge counts differ: %d/%d vs %d/%d", with.merges, with.mergeDays, without.merges, without.mergeDays)
	}
	a, _ := json.Marshal(with.dto)
	b, _ := json.Marshal(without.dto)
	if string(a) != string(b) {
		t.Fatalf("the DTO depends on the run end flag:\n%s\n%s", a, b)
	}
}
