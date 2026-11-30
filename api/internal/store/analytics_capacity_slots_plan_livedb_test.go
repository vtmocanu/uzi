package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: plan guard for the sampled-slots statement pair. Like the historical Capacity guard
// (analytics_capacity_plan_livedb_test.go) it runs in a private database, EXPLAINs both statements
// verbatim with sequential scans disabled, and proves the index path EXISTS, not that the planner
// picks it at any table size; the measurement of the whole route is the milestone's own check.
// It runs under plan_cache_mode = force_custom_plan, the mode ForceCustomPlans gives the route.
//
// Guarded:
//   - the OWNER statement reaches worker_capacity_samples through worker_capacity_samples_user_idx;
//   - the grid-point sample scan has an Index Cond on bucket_start (a range, not a filter over the
//     whole index);
//   - the history_start subquery is a Limit over an index scan whose Index Cond bounds bucket_start
//     above (the min read stops at the first qualifying entry);
//   - the outside-calendar count is an index scan with an Index Cond on bucket_start;
//   - no Nested Loop joins the grid-point side with the bucket side (that join is quadratic in
//     points x buckets), ignoring scans that sit only in an InitPlan or SubPlan under a join input.

// slotsPlanNode is one node of an EXPLAIN (FORMAT JSON) plan, with the condition fields the
// guard reads.
type slotsPlanNode struct {
	NodeType     string          `json:"Node Type"`
	ParentRel    string          `json:"Parent Relationship"`
	RelationName string          `json:"Relation Name"`
	IndexName    string          `json:"Index Name"`
	CTEName      string          `json:"CTE Name"`
	IndexCond    string          `json:"Index Cond"`
	Filter       string          `json:"Filter"`
	Plans        []slotsPlanNode `json:"Plans"`
}

func (n slotsPlanNode) isScan() bool { return strings.HasSuffix(n.NodeType, "Scan") }

// outline renders the plan one node per line: type, parent relationship, relation, index and
// conditions.
func (n slotsPlanNode) outline(depth int, b *strings.Builder) {
	fmt.Fprintf(b, "%s%s [%s] rel=%s idx=%s cte=%s cond=%s filter=%s\n", strings.Repeat("  ", depth), n.NodeType, n.ParentRel,
		n.RelationName, n.IndexName, n.CTEName, n.IndexCond, n.Filter)
	for _, c := range n.Plans {
		c.outline(depth+1, b)
	}
}

func (n slotsPlanNode) isIndexScan() bool {
	return n.NodeType == "Index Scan" || n.NodeType == "Index Only Scan"
}

// indexReads are the nodes of the scan that carry its index: the node itself for an index scan,
// else the Bitmap Index Scan descendants of a bitmap heap scan.
func (n slotsPlanNode) indexReads() []slotsPlanNode {
	if n.isIndexScan() {
		return []slotsPlanNode{n}
	}
	var out []slotsPlanNode
	for _, c := range n.Plans {
		switch c.NodeType {
		case "Bitmap Index Scan":
			out = append(out, c)
		case "BitmapAnd", "BitmapOr":
			out = append(out, c.indexReads()...)
		}
	}
	return out
}

func (n slotsPlanNode) isJoin() bool {
	return strings.HasSuffix(n.NodeType, "Join") || n.NodeType == "Nested Loop"
}

// sourcesNoSub collects the relation, CTE and function-scan sources below n like capPlanNode's
// sources, but does not descend into InitPlan or SubPlan children: a scalar subquery attached to
// a node is not one of that node's inputs.
func (n slotsPlanNode) sourcesNoSub(into map[string]bool) {
	switch {
	case n.NodeType == "CTE Scan" && n.CTEName != "":
		into["cte:"+n.CTEName] = true
	case n.NodeType == "Function Scan":
		into["fn"] = true
	case n.RelationName != "":
		into["rel:"+n.RelationName] = true
	}
	for _, c := range n.Plans {
		if c.ParentRel == "InitPlan" || c.ParentRel == "SubPlan" {
			continue
		}
		c.sourcesNoSub(into)
	}
}

// walk calls fn for every node, passing whether the node sits below an InitPlan or SubPlan root.
func (n slotsPlanNode) walk(inSub bool, fn func(n slotsPlanNode, inSub bool)) {
	fn(n, inSub)
	for _, c := range n.Plans {
		c.walk(inSub || c.ParentRel == "InitPlan" || c.ParentRel == "SubPlan", fn)
	}
}

func (n slotsPlanNode) anyBelow(pred func(slotsPlanNode) bool) bool {
	if pred(n) {
		return true
	}
	for _, c := range n.Plans {
		if c.anyBelow(pred) {
			return true
		}
	}
	return false
}

// slotsGridSide are the sources that carry grid points (the sample relation and the CTEs derived
// from it); slotsBucketSide the bucket set (CTE bk, or an inlined Function Scan).
var (
	slotsGridSide   = []string{"rel:worker_capacity_samples", "cte:pt", "cte:gp", "cte:per"}
	slotsBucketSide = []string{"cte:bk", "fn"}
)

func slotsHasAny(set map[string]bool, names []string) bool {
	for _, n := range names {
		if set[n] {
			return true
		}
	}
	return false
}

// slotsPlanViolations returns every guard violation of a plan. wantUserIdx is set for the owner
// statement.
func slotsPlanViolations(plan slotsPlanNode, wantUserIdx bool) []string {
	var out []string
	var scans []slotsPlanNode
	plan.walk(false, func(n slotsPlanNode, inSub bool) {
		if n.RelationName != "worker_capacity_samples" || !n.isScan() {
			return
		}
		if !inSub {
			scans = append(scans, n)
		}
	})

	// The grid-point scan: exactly one scan outside any InitPlan, read through an index (a plain or
	// index-only scan, or a bitmap heap scan over a bitmap index scan) with a bucket_start range.
	if len(scans) != 1 {
		out = append(out, fmt.Sprintf("%d grid-point scans of worker_capacity_samples outside InitPlans, want 1", len(scans)))
	}
	for _, s := range scans {
		idx := s.indexReads()
		if len(idx) == 0 {
			out = append(out, "grid-point scan is a "+s.NodeType+" with no index read")
			continue
		}
		for _, r := range idx {
			if !strings.Contains(r.IndexCond, "bucket_start") {
				out = append(out, fmt.Sprintf("grid-point index read has no bucket_start Index Cond (Index Cond %q, Filter %q)", r.IndexCond, r.Filter))
			}
			if wantUserIdx && r.IndexName != "worker_capacity_samples_user_idx" {
				out = append(out, "grid-point scan uses index "+r.IndexName+", want worker_capacity_samples_user_idx")
			}
		}
	}

	// The two scalar subqueries, found by their Parent Relationship: the history_start min is a Limit
	// over an ordered index scan, the outside count an Aggregate over an index scan, both bounded
	// above by bucket_start in the Index Cond.
	var limitOK, countOK bool
	plan.walk(false, func(n slotsPlanNode, inSub bool) {
		if !inSub {
			return
		}
		bounded := func(c slotsPlanNode) bool {
			return c.isIndexScan() && c.RelationName == "worker_capacity_samples" && strings.Contains(c.IndexCond, "bucket_start < ")
		}
		switch n.NodeType {
		case "Limit":
			limitOK = limitOK || n.anyBelow(bounded)
		case "Aggregate":
			countOK = countOK || (!n.anyBelow(func(c slotsPlanNode) bool { return c.NodeType == "Limit" }) && n.anyBelow(bounded))
		}
	})
	if !limitOK {
		out = append(out, "no InitPlan Limit over an index scan with a bucket_start < Index Cond (the history_start min)")
	}
	if !countOK {
		out = append(out, "no InitPlan Aggregate over an index scan with a bucket_start < Index Cond (the outside count)")
	}

	// No Nested Loop between the grid-point side and the bucket side.
	plan.walk(false, func(n slotsPlanNode, _ bool) {
		if n.NodeType != "Nested Loop" {
			return
		}
		l, r := map[string]bool{}, map[string]bool{}
		sides := 0
		for _, c := range n.Plans {
			switch c.ParentRel {
			case "Outer":
				c.sourcesNoSub(l)
				sides++
			case "Inner":
				c.sourcesNoSub(r)
				sides++
			}
		}
		if sides != 2 {
			out = append(out, "Nested Loop without exactly one Outer and one Inner child")
			return
		}
		if (slotsHasAny(l, slotsGridSide) && slotsHasAny(r, slotsBucketSide)) || (slotsHasAny(r, slotsGridSide) && slotsHasAny(l, slotsBucketSide)) {
			out = append(out, "Nested Loop joins the grid-point side with the bucket side")
		}
	})
	return out
}

// slotsExplain returns the JSON plan of sql under real parameters, with sequential scans off and
// custom plans forced, and the plan's pretty text for failure messages.
func slotsExplain(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args []any, settings ...string) (slotsPlanNode, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, s := range append([]string{`SET LOCAL enable_seqscan = off`, `SET LOCAL plan_cache_mode = force_custom_plan`}, settings...) {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	var doc []struct {
		Plan slotsPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
		t.Fatalf("decode EXPLAIN JSON: %v", err)
	}
	var b strings.Builder
	doc[0].Plan.outline(0, &b)
	return doc[0].Plan, b.String()
}

// slotsSubqueryIndexes lists the indexes the scalar subqueries (InitPlans) read worker_capacity_samples
// through. They are logged, not asserted: the planner may serve the history_start min and the
// outside count through either bucket_start index with the user as a Filter, and only the Index
// Cond bound is guarded.
func slotsSubqueryIndexes(plan slotsPlanNode) []string {
	var out []string
	plan.walk(false, func(n slotsPlanNode, inSub bool) {
		if inSub && n.isIndexScan() && n.RelationName == "worker_capacity_samples" {
			out = append(out, n.IndexName)
		}
	})
	return out
}

func slotsJoinTypes(n slotsPlanNode, into []string) []string {
	if n.isJoin() {
		into = append(into, n.NodeType)
	}
	for _, c := range n.Plans {
		into = slotsJoinTypes(c, into)
	}
	return into
}

func TestAnalyticsCapacitySlotsPlanGuardLiveDB(t *testing.T) {
	ctx, pool := capPrivateDB(t)
	owner := seedCapUser(ctx, t, pool, "slots-plan-owner@e2e")
	users := []uuid.UUID{owner}
	for i := 0; i < 24; i++ {
		users = append(users, seedCapUser(ctx, t, pool, fmt.Sprintf("slots-plan-%d@e2e", i)))
	}
	// 25 users (the owner is one of them) x 4 workers x 1,200 grid points (100 hours), interleaved
	// so no user's rows are a contiguous heap range. A seventh of the samples are stale and an
	// eleventh unattributed.
	mustExec(ctx, t, pool, `INSERT INTO worker_capacity_samples (
	        worker_id, bucket_start, user_id, observed_at, freshness, worker_kind, ephemeral, isolated_lane,
	        max_concurrent_runs, attribution, ordinary_active, cross_check_lane_active, chat_active)
	    SELECT w.id, $2::timestamptz + g * interval '5 minutes', u.id, $2::timestamptz + g * interval '5 minutes',
	           CASE WHEN g % 7 = 0 THEN 'stale' ELSE 'online' END, 'external', false, false,
	           4, CASE WHEN g % 11 = 0 THEN 'unavailable' ELSE 'owner' END,
	           CASE WHEN g % 11 = 0 THEN NULL ELSE g % 4 END, CASE WHEN g % 11 = 0 THEN NULL ELSE 0 END, CASE WHEN g % 11 = 0 THEN NULL ELSE 0 END
	    FROM generate_series(0, 1199) g
	    CROSS JOIN unnest($1::uuid[]) AS u(id)
	    CROSS JOIN LATERAL (SELECT md5(u.id::text || k::text)::uuid AS id FROM generate_series(1, 4) k) w
	    ORDER BY g, u.id`, users, slotsGrid)
	mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

	now := slotsGrid.Add(100 * time.Hour)
	// The two calendar shapes the route sends: 30 day buckets (a fixed window) and 104 weekly
	// buckets (window=all at its cap). The samples fill only the first days, which is a real shape
	// too: most buckets of a long calendar are empty.
	for _, cal := range []struct {
		name string
		step int
		n    int
	}{{"30 day buckets", 1, 30}, {"104 weekly buckets", 7, 104}} {
		var starts, ends []time.Time
		for i := 0; i < cal.n; i++ {
			starts = append(starts, slotsDay(i*cal.step))
			ends = append(ends, slotsDay((i+1)*cal.step))
		}
		ownerArgs := []any{ // the generated Params order: Now, BucketStarts, BucketEnds, From, UserID, OutsideBefore
			spendTS(now), spendTSs(starts), spendTSs(ends), spendTS(starts[0]), owner, spendTS(starts[0]),
		}
		allArgs := []any{spendTS(now), spendTSs(starts), spendTSs(ends), spendTS(starts[0]), spendTS(starts[0])}
		for _, c := range []struct {
			name      string
			sql       string
			args      []any
			wantOwner bool
		}{
			{"AnalyticsOwnerCapacitySlots", store.AnalyticsOwnerCapacitySlotsSQL, ownerArgs, true},
			{"AnalyticsAllCapacitySlots", store.AnalyticsAllCapacitySlotsSQL, allArgs, false},
		} {
			plan, outline := slotsExplain(ctx, t, pool, c.sql, c.args)
			label := fmt.Sprintf("%s %s", c.name, cal.name)
			t.Logf("%s: joins %v; scalar subquery indexes %v", label, slotsJoinTypes(plan, nil), slotsSubqueryIndexes(plan))
			if v := slotsPlanViolations(plan, c.wantOwner); len(v) > 0 {
				t.Errorf("%s: %s\n%s", label, strings.Join(v, "; "), outline)
			}
			if !plan.anyBelow(func(n slotsPlanNode) bool { return n.NodeType == "Function Scan" || n.NodeType == "CTE Scan" }) {
				t.Errorf("%s: the plan shows no bucket side, so the join check is blind:\n%s", label, outline)
			}
		}
	}
}

// TestAnalyticsCapacitySlotsPlanGuardNegativeControlLiveDB proves the guard can fail: the all-scope
// plan is reported when the owner index is demanded, a hand-written sample x bucket Nested Loop is
// reported, a scan that sits only in an InitPlan under a join input is not mistaken for that
// input, and unbounded history reads are reported.
func TestAnalyticsCapacitySlotsPlanGuardNegativeControlLiveDB(t *testing.T) {
	ctx, pool := capPrivateDB(t)
	owner := seedCapUser(ctx, t, pool, "slots-plan-neg@e2e")
	mustExec(ctx, t, pool, `INSERT INTO worker_capacity_samples (
	        worker_id, bucket_start, user_id, observed_at, freshness, worker_kind, ephemeral, isolated_lane,
	        max_concurrent_runs, attribution, ordinary_active, cross_check_lane_active, chat_active)
	    SELECT gen_random_uuid(), $2::timestamptz + g * interval '5 minutes', $1, $2::timestamptz, 'online', 'external', false, false,
	           4, 'owner', 1, 0, 0
	    FROM generate_series(0, 2999) g`, owner, slotsGrid)
	mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

	now := slotsGrid.Add(100 * time.Hour)
	var starts, ends []time.Time
	for i := 0; i < 30; i++ {
		starts, ends = append(starts, slotsDay(i)), append(ends, slotsDay(i+1))
	}
	allPlan, pretty := slotsExplain(ctx, t, pool, store.AnalyticsAllCapacitySlotsSQL,
		[]any{spendTS(now), spendTSs(starts), spendTSs(ends), spendTS(starts[0]), spendTS(starts[0])})
	if v := slotsPlanViolations(allPlan, false); len(v) > 0 {
		t.Fatalf("calibration: the all-scope plan has violations on its own terms: %v\n%s", v, pretty)
	}
	if v := slotsPlanViolations(allPlan, true); len(v) == 0 {
		t.Error("the all-scope plan was accepted although the owner index was demanded")
	}

	// A sample x bucket Nested Loop (hash and merge joins off), the shape the join check exists to catch.
	loop, _ := slotsExplain(ctx, t, pool, `WITH bk AS MATERIALIZED (SELECT g AS ord, $1::timestamptz + g * interval '1 day' AS s FROM generate_series(1, 5) g)
	    SELECT count(*) FROM worker_capacity_samples w JOIN bk ON w.bucket_start >= bk.s AND w.bucket_start < bk.s + interval '1 day'
	    WHERE (SELECT count(*) FROM bk) > 0`, []any{spendTS(slotsGrid)},
		`SET LOCAL enable_hashjoin = off`, `SET LOCAL enable_mergejoin = off`)
	if !slices.Contains(slotsJoinTypes(loop, nil), "Nested Loop") {
		t.Fatalf("calibration: the control plan has no Nested Loop: %v", slotsJoinTypes(loop, nil))
	}
	if v := slotsPlanViolations(loop, false); !slices.Contains(v, "Nested Loop joins the grid-point side with the bucket side") {
		t.Errorf("sample x bucket Nested Loop was not reported (got %v)", v)
	}

	// The sample relation read only inside an InitPlan of a join's inner input is not that input's
	// source, so the join of two bucket-side inputs is not a grid x bucket join.
	subOnly, _ := slotsExplain(ctx, t, pool, `WITH bk AS MATERIALIZED (SELECT g AS ord FROM generate_series(1, 5) g)
	    SELECT a.ord FROM bk a JOIN bk b ON b.ord >= a.ord + (SELECT least(count(*), 0) FROM worker_capacity_samples w)`,
		nil, `SET LOCAL enable_hashjoin = off`, `SET LOCAL enable_mergejoin = off`)
	var loopWithSub bool
	subOnly.walk(false, func(n slotsPlanNode, _ bool) {
		if n.NodeType == "Nested Loop" && slices.ContainsFunc(n.Plans, func(c slotsPlanNode) bool { return c.ParentRel == "InitPlan" }) {
			loopWithSub = true
		}
	})
	if !loopWithSub {
		t.Fatalf("calibration: the control plan has no Nested Loop carrying an InitPlan child")
	}
	for _, v := range slotsPlanViolations(subOnly, false) {
		if strings.Contains(v, "Nested Loop joins") {
			t.Errorf("a scan under an InitPlan was counted as a join input: %s", v)
		}
	}

	// A min without an upper bound: still an index read, but the Index Cond carries no bucket_start < bound.
	unbounded, _ := slotsExplain(ctx, t, pool, `SELECT min(s.bucket_start), (SELECT count(*) FROM worker_capacity_samples c WHERE c.user_id = $1) FROM worker_capacity_samples s WHERE s.user_id = $1`, []any{owner})
	if v := slotsPlanViolations(unbounded, true); !slices.ContainsFunc(v, func(m string) bool { return strings.Contains(m, "history_start min") }) {
		t.Errorf("an unbounded history read was not reported (got %v)", v)
	}
}
