package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: plan-shape guard for the PR outcomes statements. It runs in a private database
// (shared data would distort the plans), seeds a small owner next to a large one, and runs both
// statements verbatim under EXPLAIN (ANALYZE). Guarded:
//   - the owner statement reaches runs through idx_runs_user (sequential scans are disabled, the
//     house pattern: that proves the index path EXISTS for the statement, not that the planner
//     picks it at any table size);
//   - the all-scope statement reads runs in exactly one scan node that runs once, with default
//     planner settings;
//   - the rows the runs nodes examine stay within the scope's run count, so no run is read twice;
//   - the per-PR event lookup is an index probe on pr_history_events_pr_idx that runs exactly
//     once per ELIGIBLE PR (in scope and head observed at or after the window start), not once
//     per in-scope PR: the window prefilter on the heads is what keeps the count down;
//   - the run end to merge reads the materialized run rows (CTE sr), never the runs table again:
//     the re CTE is scanned once and the runs bounds above still hold with it in the statement.

// proPlanNode is the subset of EXPLAIN (ANALYZE, FORMAT JSON) these tests read. InitPlans and
// SubPlans appear as ordinary children in "Plans".
type proPlanNode struct {
	NodeType             string        `json:"Node Type"`
	RelationName         string        `json:"Relation Name"`
	IndexName            string        `json:"Index Name"`
	CTEName              string        `json:"CTE Name"`
	SubplanName          string        `json:"Subplan Name"`
	ParentRelationship   string        `json:"Parent Relationship"`
	ActualRows           float64       `json:"Actual Rows"`
	ActualLoops          float64       `json:"Actual Loops"`
	RowsRemovedByFilter  float64       `json:"Rows Removed by Filter"`
	RowsRemovedByRecheck float64       `json:"Rows Removed by Index Recheck"`
	Plans                []proPlanNode `json:"Plans"`
}

// proParse decodes one EXPLAIN (ANALYZE, FORMAT JSON) result.
func proParse(t *testing.T, label string, raw []byte) *proPlanNode {
	t.Helper()
	var doc []struct {
		Plan proPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("%s: decode EXPLAIN JSON (%d docs): %v", label, len(doc), err)
	}
	return &doc[0].Plan
}

// proRender prints a plan for a failure message.
func proRender(n *proPlanNode, depth int) string {
	var b strings.Builder
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteString(n.NodeType)
	if n.RelationName != "" {
		b.WriteString(" on " + n.RelationName)
	}
	if n.CTEName != "" {
		b.WriteString(" on CTE " + n.CTEName)
	}
	if n.IndexName != "" {
		b.WriteString(" using " + n.IndexName)
	}
	if n.SubplanName != "" {
		b.WriteString(" [" + n.SubplanName + "]")
	}
	fmt.Fprintf(&b, " rows=%.0f loops=%.0f removed=%.0f recheck=%.0f\n", n.ActualRows, n.ActualLoops, n.RowsRemovedByFilter, n.RowsRemovedByRecheck)
	for i := range n.Plans {
		b.WriteString(proRender(&n.Plans[i], depth+1))
	}
	return b.String()
}

// proRelationNodes returns every node that scans the named relation.
func proRelationNodes(n *proPlanNode, rel string, into []*proPlanNode) []*proPlanNode {
	if n.RelationName == rel {
		into = append(into, n)
	}
	for i := range n.Plans {
		into = proRelationNodes(&n.Plans[i], rel, into)
	}
	return into
}

// proAccessIndex is the index a relation scan reads through: its own Index Name (Index Scan) or
// that of its Bitmap Index Scan child (Bitmap Heap Scan). Seq Scan and others report "".
func proAccessIndex(n *proPlanNode) string {
	if n.IndexName != "" {
		return n.IndexName
	}
	for i := range n.Plans {
		if n.Plans[i].NodeType == "Bitmap Index Scan" {
			return n.Plans[i].IndexName
		}
	}
	return ""
}

// proPlanSpec describes the fixture: the owner's PRs 1..OwnerPRs are referenced by runs, the first
// OwnerHeads of them have a head and the first OwnerEligible of those were observed inside the
// window; the other owner's PRs 1..OtherPRs all have a head, the even ones observed inside it.
type proPlanSpec struct {
	OwnerPRs, OwnerHeads, OwnerEligible, OwnerRunsPerPR int
	OtherPRs, OtherRunsPerPR                            int
	// FillerUsers users with FillerRunsPerUser runs each, none of them referencing a PR (mr_iid is
	// null): they add no PR to any scope and only widen the distinct user_id count, which is what
	// drives a generic plan to estimate one run row for the owner's scope.
	FillerUsers, FillerRunsPerUser int
}

type proSeeded struct {
	Owner, Other         uuid.UUID
	OwnerRuns, TotalRuns int
	OwnerEligible        int // owner statement: in scope and head observed at or after from
	AllEligible          int
	Bounds               analytics.Bounds
}

// proSeedPlanDB seeds the private database and analyzes the tables the statements read.
func proSeedPlanDB(ctx context.Context, t *testing.T, pool *pgxpool.Pool, s proPlanSpec) proSeeded {
	t.Helper()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	b, err := analytics.ComputeBounds(now, time.UTC, analytics.Window30d, nil)
	if err != nil {
		t.Fatalf("ComputeBounds: %v", err)
	}
	res := proSeeded{Bounds: b}
	res.Owner = seedCapUser(ctx, t, pool, "prplan-a@e2e")
	res.Other = seedCapUser(ctx, t, pool, "prplan-b@e2e")
	repos := map[uuid.UUID]uuid.UUID{}
	for i, u := range []uuid.UUID{res.Owner, res.Other} {
		conn, repo := uuid.New(), uuid.New()
		mustExec(ctx, t, pool,
			`INSERT INTO forge_connections (id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
			 VALUES ($1, $2, 'gitlab', 'https://forge.e2e', 'bot', 1, $3)`, conn, u, []byte{0x1})
		mustExec(ctx, t, pool,
			`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
			 VALUES ($1, $2, $3, $4, 'https://forge.e2e/g/r', 'main', true)`, repo, conn, 7000+i, fmt.Sprintf("g/prplan-%d", i))
		repos[u] = repo
	}
	// Runs of both owners, interleaved by a hash so the heap does not lay the owners out in blocks:
	// run g of an owner references PR 1 + g mod PRs, so every PR has the same number of runs.
	mustExec(ctx, t, pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind,
	                                          created_at, finished_at, status_since, harness, mr_iid)
	    SELECT gen_random_uuid(), s.u, s.repo, s.g, 't', 'd', 'completed', 'issue',
	           $1::timestamptz - (s.g % 1000) * interval '1 minute',
	           $1::timestamptz - (s.g % 1000) * interval '1 minute' + interval '1 hour',
	           $1::timestamptz - (s.g % 1000) * interval '1 minute' + interval '1 hour', 'claude', 1 + s.g % s.prs
	    FROM (SELECT $2::uuid AS u, $3::uuid AS repo, $4::int AS prs, g FROM generate_series(1, $4::int * $5::int) g
	          UNION ALL
	          SELECT $6::uuid, $7::uuid, $8::int, g FROM generate_series(1, $8::int * $9::int) g) s
	    ORDER BY md5(s.u::text || s.g::text)`,
		now, res.Owner, repos[res.Owner], s.OwnerPRs, s.OwnerRunsPerPR, res.Other, repos[res.Other], s.OtherPRs, s.OtherRunsPerPR)
	if s.FillerUsers > 0 {
		mustExec(ctx, t, pool, `INSERT INTO users (id, email, password_hash)
		    SELECT gen_random_uuid(), 'prplan-filler-' || g || '@e2e', 'x' FROM generate_series(1, $1::int) g`, s.FillerUsers)
		mustExec(ctx, t, pool, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, kind,
		                                          created_at, finished_at, status_since, harness, mr_iid)
		    SELECT gen_random_uuid(), u.id, $1::uuid, 1000000 + row_number() OVER (), 't', 'd', 'completed', 'issue',
		           $2::timestamptz, $2::timestamptz, $2::timestamptz, 'claude', NULL
		    FROM users u CROSS JOIN generate_series(1, $3::int) g
		    WHERE u.email LIKE 'prplan-filler-%'`, repos[res.Other], now, s.FillerRunsPerUser)
	}
	res.OwnerRuns = s.OwnerPRs * s.OwnerRunsPerPR
	res.TotalRuns = res.OwnerRuns + s.OtherPRs*s.OtherRunsPerPR
	// Heads and three events per PR (a bootstrap, a close and the first merge), all observed at or
	// before the head's watermark. An eligible PR's watermark is inside the window; the others are
	// a month before it, so none of their events is.
	seedHistory := func(repo uuid.UUID, heads, eligible int, evenOnly bool) {
		mustExec(ctx, t, pool, `INSERT INTO pr_history_heads (repo_id, mr_iid, state, observed_at, first_merged_at, first_merged_source, last_to_state, created_at)
		    SELECT $1, s.n, 'merged', s.o, s.o - interval '61 minutes', 'provider', 'merged', s.o - interval '3 days'
		    FROM (SELECT n, CASE WHEN (CASE WHEN $4::boolean THEN n % 2 = 0 ELSE n <= $3::int END)
		                         THEN $5::timestamptz + (n % 20) * interval '1 day' + interval '2 hours'
		                         ELSE $5::timestamptz - interval '30 days' + n * interval '1 minute' END AS o
		          FROM generate_series(1, $2::int) n) s`, repo, heads, eligible, evenOnly, b.From)
		mustExec(ctx, t, pool, `INSERT INTO pr_history_events (repo_id, mr_iid, from_state, to_state, provider_at, time_source, observed_at, bootstrap, first_merge)
		    SELECT h.repo_id, h.mr_iid, e.from_state, e.to_state, h.observed_at - e.provider_back, e.src, h.observed_at - e.back, e.bootstrap, e.first_merge
		    FROM pr_history_heads h
		    CROSS JOIN (VALUES (NULL::text, 'opened', NULL::interval, 'observation_fallback', interval '3 days', true, false),
		                       ('opened', 'closed', interval '181 minutes', 'provider', interval '3 hours', false, false),
		                       ('closed', 'merged', interval '61 minutes', 'provider', interval '1 hour', false, true))
		         AS e(from_state, to_state, provider_back, src, back, bootstrap, first_merge)
		    WHERE h.repo_id = $1`, repo)
	}
	seedHistory(repos[res.Owner], s.OwnerHeads, s.OwnerEligible, false)
	seedHistory(repos[res.Other], s.OtherPRs, 0, true)
	res.OwnerEligible = s.OwnerEligible
	res.AllEligible = s.OwnerEligible + s.OtherPRs/2
	// Calibrate the fixture itself: the eligible heads are exactly the ones the test names.
	var gotOwner, gotAll int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE repo_id = $1), count(*) FROM pr_history_heads WHERE observed_at >= $2`,
		repos[res.Owner], b.From).Scan(&gotOwner, &gotAll); err != nil {
		t.Fatal(err)
	}
	if gotOwner != res.OwnerEligible || gotAll != res.AllEligible {
		t.Fatalf("fixture calibration: %d owner and %d all eligible heads, want %d and %d", gotOwner, gotAll, res.OwnerEligible, res.AllEligible)
	}
	proAssertNoEventAfterHead(ctx, t, pool, repos[res.Owner], repos[res.Other])
	for _, tbl := range []string{"runs", "pr_history_heads", "pr_history_events", "repos", "forge_connections"} {
		mustExec(ctx, t, pool, "ANALYZE "+tbl)
	}
	return res
}

// proCapturedArgs returns the positional arguments of the owner and the all statements as
// Quality and Flow pass them (with the run end).
func proCapturedArgs(t *testing.T, seeded proSeeded) (ownerArgs, allArgs []any) {
	t.Helper()
	return proCapturedArgsRunEnd(t, seeded, true)
}

// proCapturedArgsRunEnd is proCapturedArgs with the with_run_end parameter chosen.
func proCapturedArgsRunEnd(t *testing.T, seeded proSeeded, withRunEnd bool) (ownerArgs, allArgs []any) {
	t.Helper()
	call := proCall{Owner: seeded.Owner, Bounds: seeded.Bounds, NoRunEnd: !withRunEnd}
	ownerP, allP := call.params(t)
	capture := &capturingDBTX{}
	_, _ = store.New(capture).AnalyticsOwnerPROutcomes(context.Background(), ownerP)
	ownerArgs = capture.args
	_, _ = store.New(capture).AnalyticsAllPROutcomes(context.Background(), allP)
	allArgs = capture.args
	if len(ownerArgs) != 10 || len(allArgs) != 9 {
		t.Fatalf("captured %d owner and %d all arguments, want 10 and 9", len(ownerArgs), len(allArgs))
	}
	return ownerArgs, allArgs
}

// proRowsExamined sums, over every node that scans runs, the rows it examined across all its loops.
func proRowsExamined(runs []*proPlanNode) float64 {
	var total float64
	for _, n := range runs {
		total += (n.ActualRows + n.RowsRemovedByFilter + n.RowsRemovedByRecheck) * n.ActualLoops
	}
	return total
}

// proCheckEventProbe requires the event lookup to be the one index probe, run once per eligible PR.
func proCheckEventProbe(t *testing.T, label string, root *proPlanNode, eligible int) {
	t.Helper()
	nodes := proRelationNodes(root, "pr_history_events", nil)
	if len(nodes) != 1 {
		t.Errorf("%s: %d nodes scan pr_history_events, want exactly the lateral probe:\n%s", label, len(nodes), proRender(root, 0))
		return
	}
	n := nodes[0]
	if n.NodeType != "Index Scan" && n.NodeType != "Bitmap Heap Scan" {
		t.Errorf("%s: the event lookup is a %s, want an Index Scan or Bitmap Heap Scan:\n%s", label, n.NodeType, proRender(root, 0))
	}
	if idx := proAccessIndex(n); idx != "pr_history_events_pr_idx" {
		t.Errorf("%s: the event lookup reads through %q, want pr_history_events_pr_idx:\n%s", label, idx, proRender(root, 0))
	}
	if n.ActualLoops != float64(eligible) {
		t.Errorf("%s: the event lookup ran %.0f times, want exactly %d (one per eligible PR):\n%s", label, n.ActualLoops, eligible, proRender(root, 0))
	}
}

// proCTEScans returns every CTE Scan node of the named CTE.
func proCTEScans(n *proPlanNode, name string, into []*proPlanNode) []*proPlanNode {
	if n.NodeType == "CTE Scan" && n.CTEName == name {
		into = append(into, n)
	}
	for i := range n.Plans {
		into = proCTEScans(&n.Plans[i], name, into)
	}
	return into
}

// proCheckRunEnd requires the run end to merge to read the already materialized run rows: the
// re CTE is scanned exactly once, in one loop, and sr is scanned at least twice (the PR set and
// re) while the callers' runs-node checks prove the runs table itself is still read once.
func proCheckRunEnd(t *testing.T, label string, root *proPlanNode) {
	t.Helper()
	re := proCTEScans(root, "re", nil)
	if len(re) != 1 || re[0].ActualLoops != 1 {
		t.Errorf("%s: want exactly one single-loop scan of the run end CTE re, got %d:\n%s", label, len(re), proRender(root, 0))
	}
	if sr := proCTEScans(root, "sr", nil); len(sr) < 2 {
		t.Errorf("%s: the materialized run rows sr are scanned %d times, want the PR set and the run end (at least 2):\n%s", label, len(sr), proRender(root, 0))
	}
}

// proCheckNoRescans fails on any scan of a guarded CTE (proGuardedCTEs) that runs under a node
// that ran more than once, the per-row rescan shape proCTERescans reports for the generic plan,
// here applied to the custom plan the statement gets in this fixture.
func proCheckNoRescans(t *testing.T, label string, root *proPlanNode) {
	t.Helper()
	for _, r := range proCTERescans(root, "", map[string]int{}) {
		t.Errorf("%s: guarded CTE read per outer row in the custom plan: %s\n%s", label, r, proRender(root, 0))
	}
}

func TestAnalyticsPROutcomesPlanShapeLiveDB(t *testing.T) {
	ctx, pool := capPrivateDB(t)
	// 220 PRs of the owner (200 with a head, 120 of those observed inside the window; 20 with no
	// head at all) and 3000 of the other owner's, against 6440 runs in all.
	seeded := proSeedPlanDB(ctx, t, pool, proPlanSpec{
		OwnerPRs: 220, OwnerHeads: 200, OwnerEligible: 120, OwnerRunsPerPR: 2,
		OtherPRs: 3000, OtherRunsPerPR: 2,
	})
	ownerArgs, allArgs := proCapturedArgs(t, seeded)
	var runsTotal int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&runsTotal); err != nil || runsTotal != seeded.TotalRuns {
		t.Fatalf("runs table has %d rows (%v), want %d", runsTotal, err, seeded.TotalRuns)
	}

	t.Run("owner", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+store.AnalyticsOwnerPROutcomesSQL, ownerArgs...).Scan(&raw); err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		root := proParse(t, "owner", raw)
		runs := proRelationNodes(root, "runs", nil)
		if len(runs) == 0 {
			t.Fatalf("no node scans runs; the check is vacuous:\n%s", proRender(root, 0))
		}
		viaIndex := false
		for _, n := range runs {
			if proAccessIndex(n) == "idx_runs_user" {
				viaIndex = true
			}
		}
		if !viaIndex {
			t.Errorf("the owner statement does not reach runs through idx_runs_user:\n%s", proRender(root, 0))
		}
		if got := proRowsExamined(runs); got > float64(seeded.OwnerRuns) {
			t.Errorf("runs nodes examined %.0f rows, want at most the owner's %d runs:\n%s", got, seeded.OwnerRuns, proRender(root, 0))
		}
		proCheckEventProbe(t, "owner", root, seeded.OwnerEligible)
		proCheckRunEnd(t, "owner", root)
		proCheckNoRescans(t, "owner", root)
		t.Logf("owner plan:\n%s", proRender(root, 0))
	})

	t.Run("all", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+store.AnalyticsAllPROutcomesSQL, allArgs...).Scan(&raw); err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		root := proParse(t, "all", raw)
		runs := proRelationNodes(root, "runs", nil)
		if len(runs) != 1 || runs[0].ActualLoops != 1 {
			t.Errorf("the all statement must read runs in exactly one scan node that runs once, got %d nodes:\n%s", len(runs), proRender(root, 0))
		}
		if got := proRowsExamined(runs); got > float64(seeded.TotalRuns) {
			t.Errorf("runs nodes examined %.0f rows, want at most the table's %d:\n%s", got, seeded.TotalRuns, proRender(root, 0))
		}
		proCheckEventProbe(t, "all", root, seeded.AllEligible)
		proCheckRunEnd(t, "all", root)
		proCheckNoRescans(t, "all", root)
		t.Logf("all plan:\n%s", proRender(root, 0))
	})
}
