//go:build analyticsevidence

package handler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Issue #4892: the PR history evidence harness's pure helpers, no database. The oracle must itself
// be right before a mismatch against the reader means anything.

func prhevT(day, hour int) time.Time {
	return time.Date(2026, 11, day, hour, 0, 0, 0, time.UTC)
}

func prhevTp(t time.Time) *time.Time { return &t }

// three day buckets: 10th, 11th, 12th.
func prhevBounds() (starts, ends []time.Time) {
	return []time.Time{prhevT(10, 0), prhevT(11, 0), prhevT(12, 0)}, []time.Time{prhevT(11, 0), prhevT(12, 0), prhevT(13, 0)}
}

func TestPRHistoryEvidenceOracleCounts(t *testing.T) {
	starts, ends := prhevBounds()
	repo := uuid.New()
	pr := func(mr int64) prhevPR { return prhevPR{repo, mr} }
	events := map[prhevPR][]prhevEv{
		// merged at its provider time in bucket 1, although observed in bucket 2
		pr(1): {{id: 1, firstMerge: true, toState: "merged", src: "provider", provAt: prhevTp(prhevT(11, 5)), obsAt: prhevT(12, 3)}},
		// merged with the observation time only, in bucket 0
		pr(2): {{id: 2, firstMerge: true, toState: "merged", src: "observation_fallback", obsAt: prhevT(10, 7)}},
		// first seen merged with no provider time: counted apart, never as a merge
		pr(3): {{id: 3, firstMerge: true, bootstrap: true, toState: "merged", src: "observation_fallback", obsAt: prhevT(10, 9)}},
		// first seen closed with a provider time: a close
		pr(4): {{id: 4, bootstrap: true, toState: "closed", src: "provider", provAt: prhevTp(prhevT(10, 1)), obsAt: prhevT(10, 2)}},
		// first seen closed with no provider time: counted apart
		pr(5): {{id: 5, bootstrap: true, toState: "closed", src: "observation_fallback", obsAt: prhevT(11, 2)}},
		// closes: three in bucket 0 (the earliest is the fallback one), one in bucket 2
		pr(6): {
			{id: 10, toState: "closed", src: "provider", provAt: prhevTp(prhevT(10, 8)), obsAt: prhevT(10, 8)},
			{id: 11, toState: "opened", src: "observation_fallback", obsAt: prhevT(10, 9)},
			{id: 12, toState: "closed", src: "observation_fallback", obsAt: prhevT(10, 3)},
			{id: 13, toState: "closed", src: "provider", provAt: prhevTp(prhevT(12, 4)), obsAt: prhevT(12, 4)},
		},
		// outside every bucket, before and after: ignored
		pr(7): {
			{id: 20, firstMerge: true, toState: "merged", src: "provider", provAt: prhevTp(prhevT(9, 23)), obsAt: prhevT(10, 1)},
			{id: 21, toState: "closed", src: "observation_fallback", obsAt: prhevT(13, 0)},
		},
		// a reopen is neither a merge nor a close
		pr(8): {{id: 30, toState: "opened", src: "observation_fallback", obsAt: prhevT(11, 3)}},
	}
	got := prhevCompute(events, starts, ends, nil)
	want := prhevWant{
		merged: []int64{1, 1, 0},
		// bucket 0: PR 4 (provider) and PR 6 (its earliest bucket-0 close, 03:00, has no provider
		// time); bucket 2: PR 6 (provider)
		closed: []int64{2, 0, 1},
		mProv:  1, mFall: 1,
		cProv: 2, cFall: 1,
		bootMerged: 1, bootCl: 1,
	}
	if !equalWant(got, want) {
		t.Fatalf("oracle = %+v, want %+v", got, want)
	}

	skip := pr(6)
	without := prhevCompute(events, starts, ends, &skip)
	if without.closed[0] != 1 || without.closed[2] != 0 || without.cProv != 1 || without.cFall != 0 {
		t.Fatalf("oracle without PR 6 = %+v", without)
	}
	if err := prhevCheckHeavyDiff(got, without, prhevHeavyDirect(events[skip], starts, ends)); err != nil {
		t.Fatalf("heavy diff of PR 6: %v", err)
	}
	// A wrong direct contribution is caught.
	wrong := prhevHeavyDirect(events[skip], starts, ends)
	wrong.closed[2] = 0
	if err := prhevCheckHeavyDiff(got, without, wrong); err == nil || !strings.Contains(err.Error(), "bucket 2 closed") {
		t.Fatalf("heavy diff error = %v, want a bucket 2 closed mismatch", err)
	}
}

func equalWant(a, b prhevWant) bool {
	if len(a.merged) != len(b.merged) || len(a.closed) != len(b.closed) {
		return false
	}
	for i := range a.merged {
		if a.merged[i] != b.merged[i] || a.closed[i] != b.closed[i] {
			return false
		}
	}
	return a.mProv == b.mProv && a.mFall == b.mFall && a.cProv == b.cProv && a.cFall == b.cFall && a.bootMerged == b.bootMerged && a.bootCl == b.bootCl
}

func TestPRHistoryEvidenceCompareOutcomes(t *testing.T) {
	want := prhevWant{merged: []int64{1, 0}, closed: []int64{0, 2}, mProv: 1, cFall: 2, bootCl: 3}
	hs := prhevT(10, 0)
	doc := func(m0, m1, c0, c1 string, mProv, cFall, bootCl int, start string) json.RawMessage {
		return json.RawMessage(`{"history_start":` + start + `,"buckets":[` +
			`{"index":0,"merged":{"value":` + m0 + `},"closed":{"value":` + c0 + `}},` +
			`{"index":1,"merged":{"value":` + m1 + `},"closed":{"value":` + c1 + `}}],` +
			`"merged_time_sources":{"provider":` + itoa(mProv) + `,"observation_fallback":0},` +
			`"closed_time_sources":{"provider":0,"observation_fallback":` + itoa(cFall) + `},` +
			`"bootstrap_without_time":{"merged":0,"closed":` + itoa(bootCl) + `}}`)
	}
	start := `"` + hs.Format(time.RFC3339) + `"`
	if err := prhevCompareOutcomes(doc("1", "0", "0", "2", 1, 2, 3, start), want, &hs); err != nil {
		t.Fatalf("matching document: %v", err)
	}
	for name, tc := range map[string]struct {
		raw  json.RawMessage
		diff string
	}{
		"value":      {doc("1", "1", "0", "2", 1, 2, 3, start), "bucket 1 merged = 1"},
		"null cell":  {doc("1", "0", "null", "2", 1, 2, 3, start), "bucket 0 closed = null"},
		"source":     {doc("1", "0", "0", "2", 0, 2, 3, start), "merged_time_sources.provider = 0"},
		"bootstrap":  {doc("1", "0", "0", "2", 1, 2, 0, start), "bootstrap_without_time.closed = 0"},
		"start":      {doc("1", "0", "0", "2", 1, 2, 3, `"2026-11-09T00:00:00Z"`), "history_start"},
		"null start": {doc("1", "0", "0", "2", 1, 2, 3, `null`), "history_start = <nil>"},
		"absent":     {nil, "pr_outcomes absent"},
		"null":       {json.RawMessage(`null`), "pr_outcomes absent"},
	} {
		err := prhevCompareOutcomes(tc.raw, want, &hs)
		if err == nil || !strings.Contains(err.Error(), tc.diff) {
			t.Errorf("%s: error = %v, want it to mention %q", name, err, tc.diff)
		}
	}
	// Two differences are counted and only the first is named.
	err := prhevCompareOutcomes(doc("5", "5", "0", "2", 1, 2, 3, start), want, &hs)
	if err == nil || !strings.Contains(err.Error(), "2 differences") || !strings.Contains(err.Error(), "bucket 0 merged = 5") {
		t.Errorf("two differences: %v", err)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPRHistoryEvidenceRankAndBucket(t *testing.T) {
	d := func(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }
	sorted := []time.Duration{d(1), d(2), d(3), d(4), d(5), d(6), d(7), d(8), d(9), d(10), d(11), d(12), d(13), d(14), d(15), d(16), d(17), d(18), d(19), d(20)}
	if got := prhevRank(sorted, 0.5); got != d(10) {
		t.Errorf("p50 of 20 = %v, want 10ms", got)
	}
	if got := prhevRank(sorted, 0.95); got != d(19) {
		t.Errorf("p95 of 20 = %v, want 19ms", got)
	}
	if got := prhevRank(nil, 0.95); got != 0 {
		t.Errorf("p95 of none = %v", got)
	}
	starts, ends := prhevBounds()
	for _, tc := range []struct {
		at   time.Time
		want int
	}{
		{prhevT(9, 23), -1}, {prhevT(10, 0), 0}, {prhevT(10, 23), 0}, {prhevT(11, 0), 1}, {prhevT(12, 23), 2}, {prhevT(13, 0), -1},
	} {
		if got := prhevBucket(starts, ends, tc.at); got != tc.want {
			t.Errorf("bucket of %s = %d, want %d", tc.at, got, tc.want)
		}
	}
}

// A reduced workload or a filtered case list never reads as a gate PASS.
func TestPRHistoryEvidenceVerdict(t *testing.T) {
	for _, c := range []struct {
		failed, n, warm, cases, total int
		want                          string
	}{
		{0, 25, 2, 30, 30, "PASS"},
		{0, 50, 3, 30, 30, "PASS"},
		{1, 25, 2, 30, 30, "FAIL"},
		{0, 0, 2, 30, 30, "DRY-RUN"},
		{0, 24, 2, 30, 30, "DRY-RUN"},
		{0, 25, 1, 30, 30, "DRY-RUN"},
		{0, 25, 2, 0, 30, "DRY-RUN"},
		{0, 25, 2, 29, 30, "DRY-RUN"},
		{0, 25, 2, 0, 0, "DRY-RUN"},
	} {
		if got := prhevVerdict(c.failed, c.n, c.warm, c.cases, c.total); got != c.want {
			t.Errorf("prhevVerdict(%+v) = %s, want %s", c, got, c.want)
		}
	}
	if prhevOracleScope(false, false) != "none(base)" || prhevOracleScope(true, false) != "outcomes" || prhevOracleScope(true, true) != "outcomes+run_end" {
		t.Error("oracle scope names")
	}
}
