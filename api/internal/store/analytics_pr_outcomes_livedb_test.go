package store_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: LiveDB smoke tests of the PR outcomes statements, plus the fixtures the plan-shape
// tests share. The tests seed pr_history rows directly: the writer (SetRunMRState) is exercised by
// its own tests, and these tests need exact event times.

// proEvent is one pr_history_events row. A zero Provider is an observation-only event.
type proEvent struct {
	From, To   string // From "" is NULL
	Provider   time.Time
	Observed   time.Time
	Bootstrap  bool
	FirstMerge bool
}

// proSeed inserts one PR's head and events. The head's watermark is the newest event
// observation, which is the writer's invariant (an event is never observed after its head).
func proSeed(ctx context.Context, t *testing.T, pool *pgxpool.Pool, repo uuid.UUID, mr int64, created time.Time, state string, events ...proEvent) {
	t.Helper()
	var watermark time.Time
	var mergedAt any
	var mergedSource any
	for _, e := range events {
		if e.Observed.After(watermark) {
			watermark = e.Observed
		}
		if e.FirstMerge {
			mergedAt, mergedSource = e.Observed, "observation_fallback"
			if !e.Provider.IsZero() {
				mergedAt, mergedSource = e.Provider, "provider"
			}
		}
	}
	if watermark.IsZero() {
		watermark = created
	}
	mustExec(ctx, t, pool,
		`INSERT INTO pr_history_heads (repo_id, mr_iid, state, observed_at, first_merged_at, first_merged_source, last_to_state, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $3, $7)`, repo, mr, state, watermark, mergedAt, mergedSource, created)
	for _, e := range events {
		var from, provider any
		if e.From != "" {
			from = e.From
		}
		source := "observation_fallback"
		if !e.Provider.IsZero() {
			provider, source = e.Provider, "provider"
		}
		mustExec(ctx, t, pool,
			`INSERT INTO pr_history_events (repo_id, mr_iid, from_state, to_state, provider_at, time_source, observed_at, bootstrap, first_merge)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, repo, mr, from, e.To, provider, source, e.Observed, e.Bootstrap, e.FirstMerge)
	}
}

// proAssertNoEventAfterHead fails when an event of the given repos was observed after its head's
// watermark: a fixture that broke the writer's invariant would make the reader's window
// prefilter look wrong (or right) for the wrong reason.
func proAssertNoEventAfterHead(ctx context.Context, t *testing.T, pool *pgxpool.Pool, repos ...uuid.UUID) {
	t.Helper()
	var n int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pr_history_events e JOIN pr_history_heads h USING (repo_id, mr_iid)
		 WHERE e.observed_at > h.observed_at AND e.repo_id = ANY($1)`, repos).Scan(&n); err != nil {
		t.Fatalf("invariant query: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d seeded events were observed after their head's watermark", n)
	}
}

// proStr renders a nullable history start for a failure message.
func proStr(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

// proCall is one PR outcomes statement call. A zero Owner calls the all-scope statement.
type proCall struct {
	Owner     uuid.UUID
	Repo      uuid.UUID
	Harness   string
	Kinds     []string // default runkind.All()
	Delivery  []string // default runkind.Delivery()
	Bounds    analytics.Bounds
	Zone      *time.Location // default UTC
	DayStarts []time.Time    // default analytics.LocalDayStarts(Bounds, Zone)
	// NoRunEnd passes with_run_end = false (what Spend passes); the default asks for the run end,
	// as Quality and Flow do.
	NoRunEnd bool
}

// params renders the call as the generated parameter structs.
func (c proCall) params(t *testing.T) (store.AnalyticsOwnerPROutcomesParams, store.AnalyticsAllPROutcomesParams) {
	t.Helper()
	if c.Kinds == nil {
		c.Kinds = runkind.All()
	}
	if c.Delivery == nil {
		c.Delivery = runkind.Delivery()
	}
	if c.Zone == nil {
		c.Zone = time.UTC
	}
	if c.DayStarts == nil {
		var err error
		if c.DayStarts, err = analytics.LocalDayStarts(c.Bounds, c.Zone); err != nil {
			t.Fatalf("LocalDayStarts: %v", err)
		}
	}
	var repo pgtype.UUID
	if c.Repo != uuid.Nil {
		repo = pgtype.UUID{Bytes: c.Repo, Valid: true}
	}
	var harness pgtype.Text
	if c.Harness != "" {
		harness = pgtype.Text{String: c.Harness, Valid: true}
	}
	return store.AnalyticsOwnerPROutcomesParams{
		DayStarts: spendTSs(c.DayStarts), BucketStarts: spendTSs(c.Bounds.BucketStarts), BucketEnds: spendTSs(c.Bounds.BucketEnds),
		UserID: c.Owner, RepoID: repo, Harness: harness, Kinds: c.Kinds, DeliveryKinds: c.Delivery, From: spendTS(c.Bounds.From),
		WithRunEnd: !c.NoRunEnd,
	}, store.AnalyticsAllPROutcomesParams{
		DayStarts: spendTSs(c.DayStarts), BucketStarts: spendTSs(c.Bounds.BucketStarts), BucketEnds: spendTSs(c.Bounds.BucketEnds),
		RepoID: repo, Harness: harness, Kinds: c.Kinds, DeliveryKinds: c.Delivery, From: spendTS(c.Bounds.From),
		WithRunEnd: !c.NoRunEnd,
	}
}

// run executes the statement the call names and decodes the document.
func (c proCall) run(ctx context.Context, t *testing.T, q *store.Queries) store.AnalyticsPROutcomesDoc {
	t.Helper()
	ownerP, allP := c.params(t)
	var raw []byte
	var err error
	if c.Owner != uuid.Nil {
		raw, err = q.AnalyticsOwnerPROutcomes(ctx, ownerP)
	} else {
		raw, err = q.AnalyticsAllPROutcomes(ctx, allP)
	}
	if err != nil {
		t.Fatalf("PR outcomes statement: %v", err)
	}
	doc, err := store.DecodeAnalyticsPROutcomesDoc(raw)
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return doc
}

// proExpect compares the document's buckets with the sparse expectation (index -> bucket); every
// other bucket must be present and all zero.
func proExpect(t *testing.T, label string, doc store.AnalyticsPROutcomesDoc, buckets int, want map[int]store.AnalyticsPROutcomesBucket) {
	t.Helper()
	if len(doc.Buckets) != buckets {
		t.Fatalf("%s: %d buckets, want %d (every bucket must be present, empty ones included)", label, len(doc.Buckets), buckets)
	}
	for i, got := range doc.Buckets {
		w, ok := want[i]
		if !ok {
			w = store.AnalyticsPROutcomesBucket{}
		}
		w.Index = i
		if !reflect.DeepEqual(got, w) {
			t.Errorf("%s: bucket %d = %+v, want %+v", label, i, got, w)
		}
	}
}

func TestAnalyticsPROutcomesReaderLiveDB(t *testing.T) {
	f := newSpendFixture(t)
	ctx := f.ctx
	a, b := f.owner("prh-a"), f.owner("prh-b")
	rA, _ := f.repo(a, "prh-a")
	rA2, _ := f.repo(a, "prh-a2")
	bounds := f.bounds(spendCall{Owner: a.User, Now: spendNow})
	if len(bounds.BucketStarts) != 30 {
		t.Fatalf("calibration: %d buckets, want 30", len(bounds.BucketStarts))
	}
	obsOpen := func(at time.Time) proEvent { return proEvent{To: "opened", Observed: at, Bootstrap: true} }
	deliver := func(owner uuid.UUID, repo uuid.UUID, mr int64, harness, kind string) {
		f.run(spendRun{Owner: owner, Repo: repo, MR: mr, At: spendDay(1, 0), Harness: harness, Kind: kind})
	}
	// 101: opened, then merged with a forge time on day 3.
	deliver(a.User, rA, 101, "", "")
	proSeed(ctx, t, f.pool, rA, 101, spendDay(2, 8), "merged",
		obsOpen(spendDay(2, 8)),
		proEvent{From: "opened", To: "merged", Provider: spendDay(3, 10), Observed: spendDay(3, 10).Add(5 * time.Minute), FirstMerge: true})
	// 102: merged, observed only (no forge time), day 3.
	deliver(a.User, rA, 102, "", "")
	proSeed(ctx, t, f.pool, rA, 102, spendDay(3, 11), "merged",
		obsOpen(spendDay(3, 11)),
		proEvent{From: "opened", To: "merged", Observed: spendDay(3, 12), FirstMerge: true})
	// 103: closed twice on day 5 (the earliest observation only), reopened, closed again on day 7.
	deliver(a.User, rA, 103, "", "")
	proSeed(ctx, t, f.pool, rA, 103, spendDay(4, 9), "closed",
		obsOpen(spendDay(4, 9)),
		proEvent{From: "opened", To: "closed", Observed: spendDay(5, 9)},
		proEvent{From: "closed", To: "opened", Observed: spendDay(5, 10)},
		proEvent{From: "opened", To: "closed", Provider: spendDay(5, 15), Observed: spendDay(5, 15).Add(5 * time.Minute)},
		proEvent{From: "closed", To: "opened", Observed: spendDay(6, 8)},
		proEvent{From: "opened", To: "closed", Provider: spendDay(7, 9), Observed: spendDay(7, 9).Add(5 * time.Minute)})
	// 104 and 105: first seen already merged / closed with no forge time (observation-only bootstraps).
	deliver(a.User, rA, 104, "", "")
	proSeed(ctx, t, f.pool, rA, 104, spendDay(2, 14), "merged",
		proEvent{To: "merged", Observed: spendDay(2, 14), Bootstrap: true, FirstMerge: true})
	deliver(a.User, rA, 105, "", "")
	proSeed(ctx, t, f.pool, rA, 105, spendDay(2, 15), "closed",
		proEvent{To: "closed", Observed: spendDay(2, 15), Bootstrap: true})
	// 106: first seen already merged, with the forge's own time, before tracking started (day 1 05:00
	// is before the first observation of every in-window PR): a real event, counted in its bucket.
	deliver(a.User, rA, 106, "", "")
	proSeed(ctx, t, f.pool, rA, 106, spendDay(2, 9), "merged",
		proEvent{To: "merged", Provider: spendDay(1, 5), Observed: spendDay(2, 9), Bootstrap: true, FirstMerge: true})
	// 107: merged long before the window, its head older than the window. It is in scope, so it
	// defines history_start, but contributes no bucket count.
	deliver(a.User, rA, 107, "", "")
	oldCreated := utcAt(2026, 9, 1, 7, 30, 15).Add(123456 * time.Microsecond)
	proSeed(ctx, t, f.pool, rA, 107, oldCreated, "merged",
		proEvent{From: "opened", To: "merged", Provider: utcAt(2026, 9, 2, 8, 0, 0), Observed: utcAt(2026, 9, 2, 8, 1, 0), FirstMerge: true})
	// 108: a codex run's PR merged on day 10. 109: only a task run references it, merged on day 11.
	deliver(a.User, rA, 108, "codex", "")
	proSeed(ctx, t, f.pool, rA, 108, spendDay(9, 8), "merged",
		proEvent{From: "opened", To: "merged", Provider: spendDay(10, 8), Observed: spendDay(10, 8).Add(time.Minute), FirstMerge: true})
	deliver(a.User, rA, 109, "", runkind.Task)
	proSeed(ctx, t, f.pool, rA, 109, spendDay(10, 8), "merged",
		proEvent{From: "opened", To: "merged", Provider: spendDay(11, 8), Observed: spendDay(11, 8).Add(time.Minute), FirstMerge: true})
	// 201: on the owner's second repo, merged on day 12.
	deliver(a.User, rA2, 201, "", "")
	proSeed(ctx, t, f.pool, rA2, 201, spendDay(11, 8), "merged",
		proEvent{From: "opened", To: "merged", Provider: spendDay(12, 8), Observed: spendDay(12, 8).Add(time.Minute), FirstMerge: true})
	// 110-112: first merges and a close whose event time is at or after the last bucket end (the
	// buckets tile [From, Now)). No bucket may count them and they add no merge day. Each head's
	// watermark is its newest event observation, so the writer's invariant holds.
	lastEnd := bounds.BucketEnds[len(bounds.BucketEnds)-1]
	if !lastEnd.Equal(spendNow) {
		t.Fatalf("calibration: last bucket end %s, want Now %s", lastEnd, spendNow)
	}
	deliver(a.User, rA, 110, "", "")
	proSeed(ctx, t, f.pool, rA, 110, spendDay(29, 8), "merged",
		proEvent{From: "opened", To: "merged", Provider: lastEnd, Observed: lastEnd.Add(time.Minute), FirstMerge: true})
	deliver(a.User, rA, 111, "", "")
	proSeed(ctx, t, f.pool, rA, 111, spendDay(29, 9), "closed",
		proEvent{From: "opened", To: "closed", Provider: lastEnd.Add(time.Hour), Observed: lastEnd.Add(2 * time.Hour)})
	deliver(a.User, rA, 112, "", "")
	proSeed(ctx, t, f.pool, rA, 112, spendDay(29, 10), "merged",
		proEvent{From: "opened", To: "merged", Observed: lastEnd.Add(26 * time.Hour), FirstMerge: true})
	// User B's run references PR 101 on A's connection: B must see no timing for it.
	deliver(b.User, rA, 101, "", "")
	proAssertNoEventAfterHead(ctx, t, f.pool, rA, rA2)

	all30 := map[int]store.AnalyticsPROutcomesBucket{
		0:  {Merged: 1, MergedProvider: 1},
		1:  {BootstrapMerged: 1, BootstrapClosed: 1},
		2:  {Merged: 2, MergedProvider: 1, MergedFallback: 1},
		4:  {Closed: 1, ClosedFallback: 1},
		6:  {Closed: 1, ClosedProvider: 1},
		9:  {Merged: 1, MergedProvider: 1},
		10: {Merged: 1, MergedProvider: 1},
		11: {Merged: 1, MergedProvider: 1},
	}
	wantStart := "2026-09-01T07:30:15.123456Z"
	check := func(label string, doc store.AnalyticsPROutcomesDoc, want map[int]store.AnalyticsPROutcomesBucket, days int64) {
		t.Helper()
		proExpect(t, label, doc, 30, want)
		if doc.MergeDays != days {
			t.Errorf("%s: merge_days = %d, want %d", label, doc.MergeDays, days)
		}
		// No run of this fixture has a finish time, so every counted merge is unmeasured.
		var merges int64
		for _, b := range doc.Buckets {
			merges += b.Merged
		}
		if re := doc.RunEnd; re.Measured != 0 || re.NoRunEnd != merges || re.P50 != nil || re.P90 != nil || re.Provider != 0 || re.ObservationFallback != 0 {
			t.Errorf("%s: run_end = %+v, want %d merges, none measured", label, re, merges)
		}
	}

	doc := proCall{Owner: a.User, Bounds: bounds}.run(ctx, t, f.q)
	if doc.HistoryStart == nil || *doc.HistoryStart != wantStart {
		t.Errorf("owner: history_start = %s, want %s (the oldest in-scope head, though it is outside the window)", proStr(doc.HistoryStart), wantStart)
	}
	check("owner", doc, all30, 5) // days 1, 3, 10, 11 and 12

	// The repo filter drops the second repo's PR and its merge day.
	without201 := map[int]store.AnalyticsPROutcomesBucket{}
	for k, v := range all30 {
		if k != 11 {
			without201[k] = v
		}
	}
	check("owner, repo filter", proCall{Owner: a.User, Repo: rA, Bounds: bounds}.run(ctx, t, f.q), without201, 4)
	// The harness filter keeps the codex run's PR alone, and history_start follows the scope.
	doc = proCall{Owner: a.User, Harness: "codex", Bounds: bounds}.run(ctx, t, f.q)
	check("owner, codex", doc, map[int]store.AnalyticsPROutcomesBucket{9: {Merged: 1, MergedProvider: 1}}, 1)
	if doc.HistoryStart == nil || *doc.HistoryStart != "2026-11-04T08:00:00.000000Z" {
		t.Errorf("owner, codex: history_start = %s, want the codex PR's own first observation", proStr(doc.HistoryStart))
	}
	// The delivery-kind filter drops the PR only a task run references.
	issueOnly := map[int]store.AnalyticsPROutcomesBucket{}
	for k, v := range all30 {
		if k != 10 {
			issueOnly[k] = v
		}
	}
	check("owner, issue runs only", proCall{Owner: a.User, Delivery: []string{runkind.Issue}, Bounds: bounds}.run(ctx, t, f.q), issueOnly, 4)

	// Cross-owner: B references A's PR but its connection is not B's, so B sees no timing at all,
	// and no history start, while the all-scope statement sees it once (two referencing runs).
	doc = proCall{Owner: b.User, Bounds: bounds}.run(ctx, t, f.q)
	check("owner B", doc, nil, 0)
	if doc.HistoryStart != nil {
		t.Errorf("owner B: history_start = %v, want null (no PR in scope has a head)", *doc.HistoryStart)
	}
	doc = proCall{Repo: rA, Bounds: bounds}.run(ctx, t, f.q)
	check("all, repo filter", doc, without201, 4)
	if doc.HistoryStart == nil || *doc.HistoryStart != wantStart {
		t.Errorf("all: history_start = %s, want %s", proStr(doc.HistoryStart), wantStart)
	}
}

// TestAnalyticsPROutcomesEmptyScopeLiveDB: a scope with no history heads returns every bucket
// zeroed and a null history start.
func TestAnalyticsPROutcomesEmptyScopeLiveDB(t *testing.T) {
	f := newSpendFixture(t)
	o := f.owner("prh-empty")
	repo, _ := f.repo(o, "prh-empty")
	f.run(spendRun{Owner: o.User, Repo: repo, MR: 1, At: spendDay(1, 0)})
	bounds := f.bounds(spendCall{Owner: o.User, Now: spendNow, Window: analytics.Window7d})
	doc := proCall{Owner: o.User, Bounds: bounds}.run(f.ctx, t, f.q)
	proExpect(t, "empty", doc, 7, nil)
	if doc.HistoryStart != nil || doc.MergeDays != 0 {
		t.Errorf("empty scope: %+v", doc)
	}
}

// TestAnalyticsPROutcomesRunEndReaderLiveDB: the run end to merge member of both statements. Each
// merge is measured against the latest finish of the scope's delivery runs on its PR that ended at
// or before the merge's event time; the percentiles are computed separately over those gaps.
func TestAnalyticsPROutcomesRunEndReaderLiveDB(t *testing.T) {
	f := newSpendFixture(t)
	ctx := f.ctx
	a, b := f.owner("prre-a"), f.owner("prre-b")
	rA, _ := f.repo(a, "prre-a")
	rA2, _ := f.repo(a, "prre-a2")
	bounds := f.bounds(spendCall{Owner: a.User, Now: spendNow})
	merge := func(repo uuid.UUID, mr int64, at time.Time, forge bool) {
		created := at.Add(-time.Hour)
		ev := proEvent{From: "opened", To: "merged", Observed: at, FirstMerge: true}
		if forge {
			ev.Provider, ev.Observed = at, at.Add(5*time.Minute)
		}
		proSeed(ctx, t, f.pool, repo, mr, created, "merged", proEvent{To: "opened", Observed: created, Bootstrap: true}, ev)
	}
	runEnding := func(owner, repo uuid.UUID, mr int64, kind string, finished time.Time) {
		f.run(spendRun{Owner: owner, Repo: repo, MR: mr, Kind: kind, At: finished.Add(-time.Hour), Finished: finished})
	}
	// Gaps of 100 s, 200 s and 1000 s (forge-timed), plus 60 s on an observation-timed merge.
	day := func(k int) time.Time { return spendDay(k, 10) }
	merge(rA, 1, day(3), true)
	runEnding(a.User, rA, 1, "", day(3).Add(-100*time.Second))
	merge(rA, 2, day(4), true)
	runEnding(a.User, rA, 2, "", day(4).Add(-200*time.Second))
	merge(rA, 3, day(5), true)
	runEnding(a.User, rA, 3, "", day(5).Add(-1000*time.Second))
	merge(rA2, 4, day(6), false)
	runEnding(a.User, rA2, 4, runkind.Task, day(6).Add(-60*time.Second))
	// The latest run that ended before the merge counts, not the earliest; a run that ended after
	// the merge is ignored.
	merge(rA, 5, day(7), true)
	runEnding(a.User, rA, 5, "", day(7).Add(-3*time.Hour))
	runEnding(a.User, rA, 5, "", day(7).Add(-time.Hour))
	runEnding(a.User, rA, 5, "", day(7).Add(time.Hour)) // after the merge: ignored
	// PR 6 has no run at all, so it is not in the PR set and is not counted; PR 7 has only a run
	// that finished after the merge: unmeasured.
	merge(rA, 6, day(8), true)
	merge(rA, 7, day(9), true)
	runEnding(a.User, rA, 7, "", day(9).Add(time.Minute))
	// A run with no finish time, and a supporting-kind run (not a delivery kind): unmeasured.
	merge(rA, 8, day(10), true)
	f.run(spendRun{Owner: a.User, Repo: rA, MR: 8, At: day(10).Add(-2 * time.Hour)})
	f.run(spendRun{Owner: a.User, Repo: rA, MR: 9, At: day(11).Add(-2 * time.Hour)})
	merge(rA, 9, day(11), true)
	// An eval trial is a supporting kind with a repo and an MR: it finished before the merge but is
	// not a delivery run, so it neither measures PR 9 nor puts a PR in scope on its own.
	mustExec(ctx, t, f.pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_title, issue_description, status, kind, created_at, finished_at,
		                   status_since, harness, mr_iid, report_only)
		 VALUES (gen_random_uuid(), $1, $2, 't', 'd', 'completed', 'eval_trial', $3, $4, $3, 'claude', 9, true)`,
		a.User, rA, day(11).Add(-90*time.Minute), day(11).Add(-time.Minute))
	// User B's run on A's PR 3, ending 10 s before the merge, must not move A's owner scope (it is
	// another user's run), and an all-scope request sees it.
	runEnding(b.User, rA, 3, "", day(5).Add(-10*time.Second))
	// A tie: a provider-timed merge at T with one run finishing exactly at T (counted, gap 0) and one
	// finishing 1 microsecond later (ignored), so the boundary is inclusive and exact.
	tie := day(12)
	merge(rA, 10, tie, true)
	runEnding(a.User, rA, 10, "", tie)
	runEnding(a.User, rA, 10, "", tie.Add(time.Microsecond))
	proAssertNoEventAfterHead(ctx, t, f.pool, rA, rA2)

	// PR 5 measures 3600 s (the later of its two earlier runs); PR 9 is unmeasured and its eval
	// trial run is ignored. A percentile is checked to 1e-6 s.
	want := func(label string, doc store.AnalyticsPROutcomesDoc, measured, none, provider, fallback int64, p50, p90 float64) {
		t.Helper()
		re := doc.RunEnd
		if re.Measured != measured || re.NoRunEnd != none || re.Provider != provider || re.ObservationFallback != fallback {
			t.Errorf("%s: run_end = %+v, want measured %d none %d provider %d fallback %d", label, re, measured, none, provider, fallback)
		}
		if re.P50 == nil || re.P90 == nil {
			t.Errorf("%s: percentiles %v %v, want %v %v", label, re.P50, re.P90, p50, p90)
			return
		}
		if diff := *re.P50 - p50; diff > 1e-6 || diff < -1e-6 {
			t.Errorf("%s: p50 = %v, want %v", label, *re.P50, p50)
		}
		if diff := *re.P90 - p90; diff > 1e-6 || diff < -1e-6 {
			t.Errorf("%s: p90 = %v, want %v", label, *re.P90, p90)
		}
	}
	// Gaps 0, 60, 100, 200, 1000, 3600 sorted (the 0 is the tie merge): p50 = 150; p90 interpolates at
	// 4.5 between 1000 and 3600.
	owner := proCall{Owner: a.User, Bounds: bounds}.run(ctx, t, f.q)
	want("owner", owner, 6, 3, 5, 1, 150, 1000+0.5*2600)
	// The repo filter drops PR 4 (the second repo): gaps 0, 100, 200, 1000, 3600, so p50 = 200 and
	// p90 interpolates at 3.6 between 1000 and 3600.
	want("owner, repo filter", proCall{Owner: a.User, Repo: rA, Bounds: bounds}.run(ctx, t, f.q), 5, 3, 5, 0, 200, 1000+0.6*2600)
	// The all-scope statement (on this test's repo, since the database is shared) also sees B's run
	// 10 s before PR 3's merge: gaps 0, 10, 100, 200, 3600, so p50 = 100 and p90 interpolates at 3.6
	// between 200 and 3600.
	want("all, repo filter", proCall{Repo: rA, Bounds: bounds}.run(ctx, t, f.q), 5, 3, 5, 0, 100, 200+0.6*3400)
	// Owner B sees nothing: no PR of its scope is on its connection.
	none := proCall{Owner: b.User, Bounds: bounds}.run(ctx, t, f.q).RunEnd
	if none.Measured != 0 || none.NoRunEnd != 0 || none.P50 != nil || none.P90 != nil {
		t.Errorf("owner B: run_end = %+v, want empty", none)
	}
	// Spend passes with_run_end false: on this fixture, whose merges all have run ends, the document
	// is the same except that run_end is the empty aggregate, for both statements.
	for _, c := range []proCall{{Owner: a.User, Bounds: bounds}, {Repo: rA, Bounds: bounds}} {
		with := c.run(ctx, t, f.q)
		c.NoRunEnd = true
		without := c.run(ctx, t, f.q)
		if with.RunEnd.Measured == 0 {
			t.Fatalf("calibration: the fixture measures nothing with the run end: %+v", with.RunEnd)
		}
		if re := without.RunEnd; re.Measured != 0 || re.NoRunEnd != 0 || re.P50 != nil || re.P90 != nil || re.Provider != 0 || re.ObservationFallback != 0 {
			t.Errorf("without the run end: run_end = %+v, want empty", re)
		}
		without.RunEnd = with.RunEnd
		if !reflect.DeepEqual(with, without) {
			t.Errorf("the document differs beyond run_end:\n with:    %+v\n without: %+v", with, without)
		}
	}
}
