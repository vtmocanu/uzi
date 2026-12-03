package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: generic-plan guard for the PR outcomes statements. A long-lived pooled connection
// reaches a generic plan (plan_cache_mode = force_generic_plan here) after five executions of one
// prepared statement, and a generic plan plans without the parameter values. The statements are
// built from MATERIALIZED CTEs read a fixed number of times; this test fails when a plan reads
// one of the CTEs that carry the PR set, the heads, the event lookup, the merges, the run ends or the closes
// once per outer row (a CTE Scan whose own node, or any ancestor of it, ran more than once), the
// shape that turned the Flow receipt CTEs into a per-run rescan (see
// TestAnalyticsFlowGenericPlanShapeLiveDB).

// proGuardedCTEs are the CTEs whose scans must run once.
var proGuardedCTEs = []string{"sr", "prs", "hd", "ev", "mg", "re", "cl"}

// proCTERescans returns one line per scan of a guarded CTE that sits under a node (itself
// included) that ran more than once, and the number of scans seen per CTE (so the caller can
// prove the check is not vacuous). Checking the ancestors, not only the scan's own loop count,
// is what catches a per-row join: an inner-side aggregate over a CTE is rescanned from its hash
// table, so the CTE Scan below it reports loops=1 while the aggregate reports loops=<rows>.
func proCTERescans(n *proPlanNode, rescanned string, seen map[string]int) []string {
	if rescanned == "" && n.ActualLoops > 1 {
		rescanned = fmt.Sprintf("%s loops=%.0f", n.NodeType, n.ActualLoops)
	}
	var out []string
	if n.NodeType == "CTE Scan" {
		for _, name := range proGuardedCTEs {
			if n.CTEName == name {
				seen[name]++
				if rescanned != "" {
					out = append(out, fmt.Sprintf("CTE Scan on %s under %s", name, rescanned))
				}
			}
		}
	}
	for i := range n.Plans {
		out = append(out, proCTERescans(&n.Plans[i], rescanned, seen)...)
	}
	return out
}

// proJoinNodes are the join nodes the run end CTE must not contain: it is a running maximum over
// one ordered row set, so a join in its subtree is the per-merge rescan shape (a Nested Loop with
// the run rows as its inner side) the window form replaced.
var proJoinNodes = map[string]bool{"Nested Loop": true, "Hash Join": true, "Merge Join": true}

// proFindSubplan returns the node whose Subplan Name is name (a CTE is named "CTE <name>"), or nil.
func proFindSubplan(n *proPlanNode, name string) *proPlanNode {
	if n.SubplanName == name {
		return n
	}
	for i := range n.Plans {
		if f := proFindSubplan(&n.Plans[i], name); f != nil {
			return f
		}
	}
	return nil
}

// proSubtreeNodeTypes appends the node type of n and of every node below it.
func proSubtreeNodeTypes(n *proPlanNode, into []string) []string {
	into = append(into, n.NodeType)
	for i := range n.Plans {
		into = proSubtreeNodeTypes(&n.Plans[i], into)
	}
	return into
}

// proRunEndShape is the statistics-independent structural check of the run end CTE: its subtree
// must hold a WindowAgg and no join node, whatever the row estimates are. A missing CTE re node
// fails (it never skips), so a renamed CTE cannot make the check pass vacuously.
func proRunEndShape(root *proPlanNode) (problems []string) {
	re := proFindSubplan(root, "CTE re")
	if re == nil {
		return []string{"no node with Subplan Name \"CTE re\" in the plan"}
	}
	window := false
	for _, nt := range proSubtreeNodeTypes(re, nil) {
		if nt == "WindowAgg" {
			window = true
		}
		if proJoinNodes[nt] {
			problems = append(problems, "CTE re contains a "+nt)
		}
	}
	if !window {
		problems = append(problems, "CTE re contains no WindowAgg")
	}
	return problems
}

// TestAnalyticsPROutcomesGenericPlanLiveDB runs EXPLAIN (ANALYZE) of both statements under a
// generic plan over a fixture with several runs per PR, merges in many buckets, and PRs both
// inside and before the window, and fails when a guarded CTE is read per outer row.
func TestAnalyticsPROutcomesGenericPlanLiveDB(t *testing.T) {
	ctx, admin := capPrivateDB(t)
	// 60 owner PRs with three runs each (50 have a head, 40 of those inside the window, spread
	// over 20 daily buckets), and 40 PRs of the other owner with two runs each.
	seeded := proSeedPlanDB(ctx, t, admin, proPlanSpec{
		OwnerPRs: 60, OwnerHeads: 50, OwnerEligible: 40, OwnerRunsPerPR: 3,
		OtherPRs: 40, OtherRunsPerPR: 2,
		// Many users with a few unreferenced runs each: the generic plan has no parameter value, so
		// it estimates the owner's run rows as the table over the distinct users, a very low count.
		// With that estimate the former run end join planned as a Nested Loop that rescanned sr per
		// merge, so the rescan check below reproduces that defect only with this filler.
		FillerUsers: 1500, FillerRunsPerUser: 3,
	})
	ownerArgs, allArgs := proCapturedArgs(t, seeded)

	// A single-connection pool on the same database: a pool read made while the EXPLAIN holds the
	// connection would block (bounded by the context) instead of passing on a spare connection.
	poolCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := store.OpenPool(poolCtx, admin.Config().ConnString(), store.WithMaxConns(1))
	if err != nil {
		t.Fatalf("open single-connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if got := pool.Config().MaxConns; got != 1 {
		t.Fatalf("single-connection pool: MaxConns = %d, want 1", got)
	}
	conn, err := pool.Acquire(poolCtx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	simple := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(poolCtx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	simple(`SET plan_cache_mode = force_generic_plan`)
	defer func() { _, _ = conn.Exec(context.Background(), `RESET ALL`, pgx.QueryExecModeSimpleProtocol) }()

	for _, c := range []struct {
		name, sql string
		args      []any
		eligible  int
	}{
		{"AnalyticsOwnerPROutcomes", store.AnalyticsOwnerPROutcomesSQL, ownerArgs, seeded.OwnerEligible},
		{"AnalyticsAllPROutcomes", store.AnalyticsAllPROutcomesSQL, allArgs, seeded.AllEligible},
	} {
		lits := make([]string, len(c.args))
		for i, a := range c.args {
			lits[i] = sqlLiteral(t, a)
		}
		stmt := "pr_outcomes_gp_" + strings.ToLower(c.name)
		simple("DEALLOCATE ALL")
		simple("PREPARE " + stmt + " AS " + c.sql)
		var raw []byte
		if err := conn.QueryRow(poolCtx, fmt.Sprintf("EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE %s(%s)", stmt, strings.Join(lits, ", ")),
			pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
			t.Fatalf("%s: EXPLAIN EXECUTE: %v", c.name, err)
		}
		var generic int64
		if err := conn.QueryRow(poolCtx, `SELECT generic_plans FROM pg_prepared_statements WHERE name = $1`, pgx.QueryExecModeSimpleProtocol, stmt).Scan(&generic); err != nil {
			t.Fatalf("%s: read pg_prepared_statements: %v", c.name, err)
		}
		if generic < 1 {
			t.Fatalf("%s: generic_plans = %d; the EXPLAIN did not run the generic plan this test exists to check", c.name, generic)
		}
		root := proParse(t, c.name, raw)
		seen := map[string]int{}
		rescans := proCTERescans(root, "", seen)
		var missing []string
		for _, name := range proGuardedCTEs {
			if seen[name] == 0 {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			t.Errorf("%s: no CTE Scan of %v in the plan; the check is vacuous for them\n%s", c.name, missing, proRender(root, 0))
		}
		for _, r := range rescans {
			t.Errorf("%s: CTE read per outer row under a generic plan: %s\n%s", c.name, r, proRender(root, 0))
		}
		for _, p := range proRunEndShape(root) {
			t.Errorf("%s: run end CTE shape under a generic plan: %s\n%s", c.name, p, proRender(root, 0))
		}
		// The event lookup is the one per-PR probe, and it stays one probe per eligible PR.
		proCheckEventProbe(t, c.name, root, c.eligible)
	}
}

// TestAnalyticsPROutcomesGenericPlanNegativeControlLiveDB proves the rescan check can fail: a
// guarded CTE joined to a driving row set through a correlated aggregate is read once per
// driving row, and proCTERescans reports it (and counts the scan, so it is not vacuous).
func TestAnalyticsPROutcomesGenericPlanNegativeControlLiveDB(t *testing.T) {
	ctx, pool := openAnalyticsViewsDB(t)
	var raw []byte
	err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON)
	    WITH sr AS MATERIALIZED (SELECT g AS id FROM generate_series(1, 400) g)
	    SELECT x, (SELECT count(*) FROM sr WHERE sr.id % 40 = x) FROM generate_series(0, 39) x`).Scan(&raw)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	root := proParse(t, "control", raw)
	seen := map[string]int{}
	rescans := proCTERescans(root, "", seen)
	if seen["sr"] == 0 {
		t.Fatalf("control plan has no CTE Scan on sr:\n%s", proRender(root, 0))
	}
	if len(rescans) == 0 {
		t.Errorf("a CTE read once per driving row was not reported:\n%s", proRender(root, 0))
	}
}

// proRunEndWork is what the plan reports for the subtree of the CTE re node: the actual rows of
// every Sort and WindowAgg node, and the actual rows and loops of every CTE Scan on the CTEs the
// run end reads (sr, the run rows, and mg, the merges).
type proRunEndWork struct {
	sortRows, windowRows []float64
	scans                []proRunEndScan
}

type proRunEndScan struct {
	cte         string
	rows, loops float64
}

func (w proRunEndWork) String() string {
	return fmt.Sprintf("sort rows %v, window rows %v, input scans %+v", w.sortRows, w.windowRows, w.scans)
}

func proCollectRunEndWork(n *proPlanNode, w *proRunEndWork) {
	switch {
	case n.NodeType == "Sort":
		w.sortRows = append(w.sortRows, n.ActualRows)
	case n.NodeType == "WindowAgg":
		w.windowRows = append(w.windowRows, n.ActualRows)
	case n.NodeType == "CTE Scan" && (n.CTEName == "sr" || n.CTEName == "mg"):
		w.scans = append(w.scans, proRunEndScan{n.CTEName, n.ActualRows, n.ActualLoops})
	}
	for i := range n.Plans {
		proCollectRunEndWork(&n.Plans[i], w)
	}
}

// TestAnalyticsPROutcomesWithoutRunEndGenericPlanLiveDB proves, for both statements under a generic
// plan (the plan a pooled connection reaches after five executions, planned without the parameter
// values), what the with_run_end parameter buys: with it false the run end CTE (re) does not read
// its inputs or sort them (the window over every delivery run with a PR is the cost Spend would
// otherwise pay), with it true the same plan does that work (so the check is not vacuous), and the
// document is the same except for its run_end member, which is the empty aggregate when false.
func TestAnalyticsPROutcomesWithoutRunEndGenericPlanLiveDB(t *testing.T) {
	ctx, admin := capPrivateDB(t)
	seeded := proSeedPlanDB(ctx, t, admin, proPlanSpec{
		OwnerPRs: 60, OwnerHeads: 50, OwnerEligible: 40, OwnerRunsPerPR: 3,
		OtherPRs: 40, OtherRunsPerPR: 2,
	})
	// The seeded runs finish after the merges, so nothing would be measured: move every PR run's end
	// to before the window, so each counted merge has a run end and the two documents differ in
	// run_end by more than zeros.
	mustExec(ctx, t, admin, `UPDATE runs SET created_at = $1::timestamptz - interval '41 days', finished_at = $1::timestamptz - interval '40 days',
	                         status_since = $1::timestamptz - interval '40 days' WHERE mr_iid IS NOT NULL`, seeded.Bounds.From)
	mustExec(ctx, t, admin, "ANALYZE runs")
	ownerOff, allOff := proCapturedArgsRunEnd(t, seeded, false)
	ownerOn, allOn := proCapturedArgsRunEnd(t, seeded, true)

	poolCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := store.OpenPool(poolCtx, admin.Config().ConnString(), store.WithMaxConns(1))
	if err != nil {
		t.Fatalf("open single-connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	conn, err := pool.Acquire(poolCtx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	simple := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(poolCtx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	simple(`SET plan_cache_mode = force_generic_plan`)
	defer func() { _, _ = conn.Exec(context.Background(), `RESET ALL`, pgx.QueryExecModeSimpleProtocol) }()

	for _, c := range []struct {
		name, sql string
		off, on   []any
	}{
		{"AnalyticsOwnerPROutcomes", store.AnalyticsOwnerPROutcomesSQL, ownerOff, ownerOn},
		{"AnalyticsAllPROutcomes", store.AnalyticsAllPROutcomesSQL, allOff, allOn},
	} {
		lits := func(args []any) string {
			out := make([]string, len(args))
			for i, a := range args {
				out[i] = sqlLiteral(t, a)
			}
			return strings.Join(out, ", ")
		}
		stmt := "pr_outcomes_noreend_" + strings.ToLower(c.name)
		simple("DEALLOCATE ALL")
		simple("PREPARE " + stmt + " AS " + c.sql)
		genericPlans := func() int64 {
			var generic int64
			if err := conn.QueryRow(poolCtx, `SELECT generic_plans FROM pg_prepared_statements WHERE name = $1`, pgx.QueryExecModeSimpleProtocol, stmt).Scan(&generic); err != nil {
				t.Fatalf("%s: read pg_prepared_statements: %v", c.name, err)
			}
			return generic
		}
		explain := func(args []any) *proPlanNode {
			var raw []byte
			if err := conn.QueryRow(poolCtx, fmt.Sprintf("EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE %s(%s)", stmt, lits(args)),
				pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
				t.Fatalf("%s: EXPLAIN EXECUTE: %v", c.name, err)
			}
			return proParse(t, c.name, raw)
		}
		doc := func(args []any) map[string]json.RawMessage {
			var raw []byte
			if err := conn.QueryRow(poolCtx, fmt.Sprintf("EXECUTE %s(%s)", stmt, lits(args)), pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
				t.Fatalf("%s: EXECUTE: %v", c.name, err)
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("%s: decode document %s: %v", c.name, raw, err)
			}
			return m
		}

		// With the run end: the run end CTE reads its inputs and sorts them (the control, so the
		// "does nothing" check below cannot pass for a plan that never does the work).
		onRoot := explain(c.on)
		if g := genericPlans(); g < 1 {
			t.Fatalf("%s: generic_plans = %d; the EXPLAIN did not run the generic plan this test exists to check", c.name, g)
		}
		onRE := proFindSubplan(onRoot, "CTE re")
		if onRE == nil {
			t.Fatalf("%s: no node with Subplan Name \"CTE re\" in the plan with the run end:\n%s", c.name, proRender(onRoot, 0))
		}
		var on proRunEndWork
		proCollectRunEndWork(onRE, &on)
		if len(on.sortRows) == 0 || len(on.windowRows) == 0 || len(on.scans) != 2 ||
			on.sortRows[0] <= 0 || on.windowRows[0] <= 0 || on.scans[0].loops < 1 || on.scans[0].rows <= 0 || on.scans[1].loops < 1 || on.scans[1].rows <= 0 {
			t.Errorf("%s: with the run end the CTE re must sort and window rows read from sr and mg; got %s\n%s", c.name, on, proRender(onRE, 0))
		}

		// Without it: the same CTE is in the plan, its inputs are never executed and its sort and
		// window process no row.
		offRoot := explain(c.off)
		offRE := proFindSubplan(offRoot, "CTE re")
		if offRE == nil {
			t.Fatalf("%s: no node with Subplan Name \"CTE re\" in the plan without the run end:\n%s", c.name, proRender(offRoot, 0))
		}
		var off proRunEndWork
		proCollectRunEndWork(offRE, &off)
		if len(off.sortRows) == 0 || len(off.windowRows) == 0 || len(off.scans) != 2 {
			t.Fatalf("%s: the CTE re subtree has %d sort, %d window and %d input scan nodes, want at least one of each and the two input scans:\n%s",
				c.name, len(off.sortRows), len(off.windowRows), len(off.scans), proRender(offRE, 0))
		}
		for _, rows := range append(append([]float64{}, off.sortRows...), off.windowRows...) {
			if rows != 0 {
				t.Errorf("%s: without the run end a sort or window node processed %.0f rows; got %s\n%s", c.name, rows, off, proRender(offRE, 0))
			}
		}
		for _, sc := range off.scans {
			if sc.loops != 0 || sc.rows != 0 {
				t.Errorf("%s: without the run end the scan of %s ran (rows=%.0f loops=%.0f), want never executed; got %s\n%s", c.name, sc.cte, sc.rows, sc.loops, off, proRender(offRE, 0))
			}
		}
		t.Logf("%s with_run_end=false, CTE re node:\n%s", c.name, proRender(offRE, 0))

		// The document is the same except for run_end, which is the empty aggregate when false.
		offDoc, onDoc := doc(c.off), doc(c.on)
		for _, key := range []string{"history_start", "buckets", "merge_days"} {
			if len(offDoc[key]) == 0 || string(offDoc[key]) != string(onDoc[key]) {
				t.Errorf("%s: member %s differs with the flag:\n false: %s\n true:  %s", c.name, key, offDoc[key], onDoc[key])
			}
		}
		if len(offDoc) != len(onDoc) {
			t.Errorf("%s: document members differ: %d without, %d with the run end", c.name, len(offDoc), len(onDoc))
		}
		var offRE2, onRE2 store.AnalyticsPROutcomesRunEnd
		if err := json.Unmarshal(offDoc["run_end"], &offRE2); err != nil {
			t.Fatalf("%s: decode run_end %s: %v", c.name, offDoc["run_end"], err)
		}
		if err := json.Unmarshal(onDoc["run_end"], &onRE2); err != nil {
			t.Fatalf("%s: decode run_end %s: %v", c.name, onDoc["run_end"], err)
		}
		if offRE2.Measured != 0 || offRE2.NoRunEnd != 0 || offRE2.P50 != nil || offRE2.P90 != nil || offRE2.Provider != 0 || offRE2.ObservationFallback != 0 {
			t.Errorf("%s: run_end without the run end = %s, want measured 0, no_run_end 0, null percentiles", c.name, offDoc["run_end"])
		}
		if onRE2.Measured+onRE2.NoRunEnd == 0 || onRE2.P50 == nil {
			t.Errorf("%s: run_end with the run end = %s; the fixture must measure something for the comparison to mean anything", c.name, onDoc["run_end"])
		}
	}
}
