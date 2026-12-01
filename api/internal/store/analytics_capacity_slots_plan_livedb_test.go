package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893: plan guard for the sampled-slots statement pair. Each statement is EXPLAINed
// verbatim under real parameters and plan_cache_mode = force_custom_plan (the mode ForceCustomPlans
// gives the route), in databases cloned from the migrated template (slotsDB).
//
// What is guarded, per statement:
//
//   - OWNER statement: the history_start subquery (ORDER BY user_id, bucket_start LIMIT 1 over the
//     row comparison on (user_id, bucket_start)) and the outside-calendar count (user_id equality
//     plus a (user_id, bucket_start) < (user_id, outside_before) row comparison, and no plain
//     bucket_start < outside_before line) read worker_capacity_samples through
//     worker_capacity_samples_user_idx (an Index Scan, an Index Only Scan, or a Bitmap Heap Scan
//     over a Bitmap Index Scan of that index) on every seed, with a bucket_start upper bound in the
//     Index Cond. Both subqueries keep the plain bucket_start < now line. Under a plain user_id
//     equality, history_start (a min(bucket_start), ordered by bucket_start) was served by
//     worker_capacity_samples_bucket_start_idx with user_id as a Filter for a late owner, walking
//     the fleet rows before the owner's; and with a second plain bucket_start < outside_before
//     line the count was served the same way when outside_before sat mid-table. The late-owner seed
//     is the first shape and the mid-table seed (and the uniform calendars from day 1) the second;
//     the guard must fail on them under the old text. DBA note: on PG 18.7 the count's row
//     comparison filters but does not stop the user_idx scan at outside_before, so the count costs
//     the owner's own index entries up to now, not the entries below outside_before.
//   - The owner grid-point scan is the one read relaxed to either index (still bounded by a
//     bucket_start condition), and only where it is true that bucket_start_idx is a fair choice for
//     it: on the late-owner seed, where the rows of the calendar range belong to the owner alone
//     (the seed checks it), and on the uniform day-3 calendar, where the range is the last 28% of
//     the table. On the mid-table seed, where the owner holds about 20% of the calendar range, the
//     owner grid-point scan is asserted on user_idx. The grid-point scan is not what these
//     subqueries changed. Only the outside count logs estimated against actual rows.
//   - ALL-USERS statement: the grid-point scan, history_start and the count read an index whose
//     leading column is bucket_start (worker_capacity_samples_bucket_start_idx); only the grid-point
//     scan and the count may instead be a sequential scan, and only where the run does not disable
//     them. A user_idx scan with bucket_start as a non-leading condition fails.
//   - history_start is a Limit over an index read (no Sort node) and the grid-point scan has a
//     bucket_start condition in its Index Cond.
//   - no Nested Loop joins the grid-point side with the bucket side (that join is quadratic in
//     points x buckets), ignoring scans that sit only in an InitPlan or SubPlan under a join input.
//
// Three seeds: a uniform fleet explained with sequential scans disabled (proves the index paths
// exist and carry the bounds), and a late-owner fleet and a mid-table-owner fleet explained WITHOUT
// any enable_* override after ANALYZE only (no VACUUM, autovacuum off, so the visibility map stays
// unset), the shapes on which the plain-equality history_start and the plain outside_before bound
// chose the bucket_start index and filtered by owner.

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
	PlanRows     float64         `json:"Plan Rows"`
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

// slotsSubScan is one scan of worker_capacity_samples inside a scalar subquery (an InitPlan or
// SubPlan), classified by the nodes between it and its subquery root: below a Limit it is the
// history_start read, else below an Aggregate it is the outside count.
type slotsSubScan struct {
	kind   string // "history_start", "outside count" or "other"
	node   slotsPlanNode
	sorted bool // a Sort node sits between the subquery root and the scan
}

func slotsSubScans(plan slotsPlanNode) []slotsSubScan {
	var out []slotsSubScan
	var rec func(n slotsPlanNode, inSub bool, ancestors []string)
	rec = func(n slotsPlanNode, inSub bool, ancestors []string) {
		if inSub && n.RelationName == "worker_capacity_samples" && n.isScan() {
			s := slotsSubScan{kind: "other", node: n, sorted: slices.Contains(ancestors, "Sort")}
			switch {
			case slices.Contains(ancestors, "Limit"):
				s.kind = "history_start"
			case slices.Contains(ancestors, "Aggregate"):
				s.kind = "outside count"
			}
			out = append(out, s)
		}
		for _, c := range n.Plans {
			if c.ParentRel == "InitPlan" || c.ParentRel == "SubPlan" {
				rec(c, true, nil)
			} else {
				rec(c, inSub, append(slices.Clone(ancestors), n.NodeType))
			}
		}
	}
	rec(plan, false, nil)
	return out
}

// slotsUpperBound matches a strict bucket_start upper bound in an Index Cond, either the plain
// "bucket_start < x" or the row comparison "(user_id, bucket_start) < (u, x)".
var slotsUpperBound = regexp.MustCompile(`bucket_start\)? < `)

const (
	slotsUserIdx   = "worker_capacity_samples_user_idx"
	slotsBucketIdx = "worker_capacity_samples_bucket_start_idx"
)

// slotsShape says which statement a plan is checked as.
type slotsShape struct {
	owner bool // the owner statement: every index read is worker_capacity_samples_user_idx
	// plainScanOK accepts a sequential scan (parallel or not) for the grid-point scan and the
	// outside count of the all-users statement, when the run left sequential scans enabled.
	plainScanOK bool
	// looseGrid relaxes the owner statement's grid-point scan to either index (still bounded by a
	// bucket_start condition in the Index Cond): the planner's own cost choice, which the run does
	// not claim to control.
	looseGrid bool
}

// slotsIndexViolations checks the index reads of one scan: each must be on an allowed index, an
// owner read on the user index must carry a user_id condition, and a read that needs an upper bound
// must carry a strict bucket_start upper bound.
func slotsIndexViolations(what string, reads []slotsPlanNode, shape slotsShape, loose, needUpperBound bool) []string {
	var out []string
	allowed := []string{slotsBucketIdx}
	if shape.owner {
		allowed = []string{slotsUserIdx}
		if loose {
			allowed = append(allowed, slotsBucketIdx)
		}
	}
	for _, r := range reads {
		if !slices.Contains(allowed, r.IndexName) {
			out = append(out, fmt.Sprintf("%s: reads index %s, want %s (Index Cond %q, Filter %q)", what, r.IndexName, strings.Join(allowed, " or "), r.IndexCond, r.Filter))
			continue
		}
		if r.IndexName == slotsUserIdx && !strings.Contains(r.IndexCond, "user_id") {
			out = append(out, fmt.Sprintf("%s: Index Cond %q has no user_id condition", what, r.IndexCond))
		}
		switch {
		case needUpperBound && !slotsUpperBound.MatchString(r.IndexCond):
			out = append(out, fmt.Sprintf("%s: Index Cond %q has no bucket_start < upper bound", what, r.IndexCond))
		case !strings.Contains(r.IndexCond, "bucket_start"):
			out = append(out, fmt.Sprintf("%s: Index Cond %q has no bucket_start condition", what, r.IndexCond))
		}
	}
	return out
}

// slotsPlanViolations returns every guard violation of a plan.
func slotsPlanViolations(plan slotsPlanNode, shape slotsShape) []string {
	var out []string
	var grid []slotsPlanNode
	plan.walk(false, func(n slotsPlanNode, inSub bool) {
		if n.RelationName == "worker_capacity_samples" && n.isScan() && !inSub {
			grid = append(grid, n)
		}
	})

	// The grid-point scan: exactly one scan outside any InitPlan.
	if len(grid) != 1 {
		out = append(out, fmt.Sprintf("grid-point: %d scans of worker_capacity_samples outside InitPlans, want 1", len(grid)))
	}
	for _, s := range grid {
		reads := s.indexReads()
		switch {
		case len(reads) > 0:
			out = append(out, slotsIndexViolations("grid-point", reads, shape, shape.looseGrid, false)...)
		case s.NodeType == "Seq Scan" && shape.plainScanOK && !shape.owner:
		default:
			out = append(out, "grid-point: scan is a "+s.NodeType+" with no index read")
		}
	}

	// The two scalar subqueries.
	var history, count []slotsSubScan
	for _, s := range slotsSubScans(plan) {
		switch s.kind {
		case "history_start":
			history = append(history, s)
		case "outside count":
			count = append(count, s)
		default:
			out = append(out, "unclassified scan of worker_capacity_samples inside a subquery: "+s.node.NodeType)
		}
	}
	if len(history) != 1 {
		out = append(out, fmt.Sprintf("history_start: %d subquery scans below a Limit, want 1", len(history)))
	}
	for _, s := range history {
		reads := s.node.indexReads()
		switch {
		case len(reads) == 0:
			out = append(out, "history_start: scan is a "+s.node.NodeType+" with no index read")
		case s.sorted:
			out = append(out, "history_start: a Sort sits between the Limit and the index read (the ORDER BY is not served by the index)")
		default:
			out = append(out, slotsIndexViolations("history_start", reads, shape, false, true)...)
		}
	}
	if len(count) != 1 {
		out = append(out, fmt.Sprintf("outside count: %d subquery scans below an Aggregate, want 1", len(count)))
	}
	for _, s := range count {
		reads := s.node.indexReads()
		switch {
		case len(reads) > 0:
			out = append(out, slotsIndexViolations("outside count", reads, shape, false, true)...)
		case s.node.NodeType == "Seq Scan" && shape.plainScanOK && !shape.owner:
		default:
			out = append(out, "outside count: scan is a "+s.node.NodeType+" with no index read")
		}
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

// slotsExplain returns the JSON plan of sql under real parameters with custom plans forced, and the
// plan's pretty text for failure messages. seqscanOff additionally sets enable_seqscan = off; the
// late-owner run leaves every enable_* setting alone.
func slotsExplain(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args []any, seqscanOff bool, settings ...string) (slotsPlanNode, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	pre := []string{`SET LOCAL plan_cache_mode = force_custom_plan`}
	if seqscanOff {
		pre = append(pre, `SET LOCAL enable_seqscan = off`)
	}
	for _, s := range append(pre, settings...) {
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

// slotsScanSummary lists, for the log, each scan of worker_capacity_samples with its index, Index
// Cond and Filter: the grid-point scan first, then the two subqueries.
func slotsScanSummary(plan slotsPlanNode) []string {
	var out []string
	line := func(kind string, n slotsPlanNode) {
		reads := n.indexReads()
		if len(reads) == 0 {
			out = append(out, fmt.Sprintf("%s: %s", kind, n.NodeType))
			return
		}
		for _, r := range reads {
			out = append(out, fmt.Sprintf("%s: %s via %s cond=%s filter=%s", kind, n.NodeType, r.IndexName, r.IndexCond, n.Filter))
		}
	}
	plan.walk(false, func(n slotsPlanNode, inSub bool) {
		if !inSub && n.RelationName == "worker_capacity_samples" && n.isScan() {
			line("grid-point", n)
		}
	})
	for _, s := range slotsSubScans(plan) {
		line(s.kind, s.node)
	}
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

// slotsSeedRange inserts one sample per user, per each of four workers, per grid point in
// [from, to] that is a multiple of step (so the points are the multiples of step at or after
// from), interleaved by grid point. A seventh of the samples are stale and an eleventh
// unattributed.
func slotsSeedRange(ctx context.Context, t *testing.T, pool *pgxpool.Pool, users []uuid.UUID, from, to, step int) {
	t.Helper()
	firsts := make([]int, len(users))
	for i := range firsts {
		firsts[i] = from
	}
	slotsSeedStaggered(ctx, t, pool, users, firsts, to, step)
}

// slotsSeedStaggered is slotsSeedRange with a first grid point per user, all written by ONE INSERT
// ordered by grid point, so the heap order follows bucket_start the way a sampler writes it (a
// table whose bucket_start is perfectly correlated with the heap is what makes the bucket_start
// index scan cheap to the planner).
func slotsSeedStaggered(ctx context.Context, t *testing.T, pool *pgxpool.Pool, users []uuid.UUID, firsts []int, to, step int) {
	t.Helper()
	mustExec(ctx, t, pool, `INSERT INTO worker_capacity_samples (
	        worker_id, bucket_start, user_id, observed_at, freshness, worker_kind, ephemeral, isolated_lane,
	        max_concurrent_runs, attribution, ordinary_active, cross_check_lane_active, chat_active)
	    SELECT w.id, $2::timestamptz + g * interval '5 minutes', u.id, $2::timestamptz + g * interval '5 minutes',
	           CASE WHEN g % 7 = 0 THEN 'stale' ELSE 'online' END, 'external', false, false,
	           4, CASE WHEN g % 11 = 0 THEN 'unavailable' ELSE 'owner' END,
	           CASE WHEN g % 11 = 0 THEN NULL ELSE g % 4 END, CASE WHEN g % 11 = 0 THEN NULL ELSE 0 END, CASE WHEN g % 11 = 0 THEN NULL ELSE 0 END
	    FROM generate_series(0, $3::int, $4::int) g
	    CROSS JOIN unnest($1::uuid[], $5::int[]) AS u(id, first)
	    CROSS JOIN LATERAL (SELECT md5(u.id::text || k::text)::uuid AS id FROM generate_series(1, 4) k) w
	    WHERE g >= u.first
	    ORDER BY g, u.id`, users, slotsGrid, to, step, firsts)
}

// slotsFreezeAutovacuum turns autovacuum off for the sample table, so a seed followed by ANALYZE
// alone leaves the visibility map unset like a table that was just bulk loaded (a background VACUUM
// would set it and change the plan under test).
func slotsFreezeAutovacuum(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	mustExec(ctx, t, pool, `ALTER TABLE worker_capacity_samples SET (autovacuum_enabled = false)`)
}

// slotsCalendar builds n buckets of step days from startDay.
func slotsCalendar(startDay, step, n int) (starts, ends []time.Time) {
	for i := 0; i < n; i++ {
		starts = append(starts, slotsDay(startDay+i*step))
		ends = append(ends, slotsDay(startDay+(i+1)*step))
	}
	return starts, ends
}

// slotsStatementCalls are the two statements with their real parameters, in the generated Params
// order: Now, BucketStarts, BucketEnds, From, UserID (owner only), OutsideBefore.
func slotsStatementCalls(owner uuid.UUID, now time.Time, starts, ends []time.Time, outsideBefore time.Time) (ownerArgs, allArgs []any) {
	ownerArgs = []any{spendTS(now), spendTSs(starts), spendTSs(ends), spendTS(starts[0]), owner, spendTS(outsideBefore)}
	allArgs = []any{spendTS(now), spendTSs(starts), spendTSs(ends), spendTS(starts[0]), spendTS(outsideBefore)}
	return ownerArgs, allArgs
}

// slotsLogOutsideCount logs the owner statement's outside-count scan: its estimated rows (the
// planner's, after the scan's filters) against the rows the owner really has below outside_before.
func slotsLogOutsideCount(ctx context.Context, t *testing.T, pool *pgxpool.Pool, label string, plan slotsPlanNode, owner uuid.UUID, now, outsideBefore time.Time) {
	t.Helper()
	var actual int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples WHERE user_id = $1 AND bucket_start < $2 AND bucket_start < $3`,
		owner, now, outsideBefore).Scan(&actual); err != nil {
		t.Fatalf("count owner rows: %v", err)
	}
	for _, s := range slotsSubScans(plan) {
		if s.kind != "outside count" {
			continue
		}
		var reads []string
		for _, r := range s.node.indexReads() {
			reads = append(reads, r.IndexName+" cond="+r.IndexCond)
		}
		t.Logf("%s: outside count outside_before=%s estimated rows=%.0f actual rows=%d plan: %s via %s filter=%s", label,
			outsideBefore.Format(time.RFC3339), s.node.PlanRows, actual, s.node.NodeType, strings.Join(reads, "; "), s.node.Filter)
	}
}

func TestAnalyticsCapacitySlotsPlanGuardLiveDB(t *testing.T) {
	t.Run("uniform fleet, sequential scans disabled", func(t *testing.T) {
		ctx, pool := slotsDB(t)
		owner := seedCapUser(ctx, t, pool, "slots-plan-owner@e2e")
		users := []uuid.UUID{owner}
		for i := 0; i < 24; i++ {
			users = append(users, seedCapUser(ctx, t, pool, fmt.Sprintf("slots-plan-%d@e2e", i)))
		}
		// 25 users (the owner is one of them) x 4 workers x 1,200 grid points (100 hours), interleaved
		// so no user's rows are a contiguous heap range.
		slotsFreezeAutovacuum(ctx, t, pool)
		slotsSeedRange(ctx, t, pool, users, 0, 1199, 1)
		mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

		now := slotsGrid.Add(100 * time.Hour)
		// The two calendar shapes the route sends: 30 day buckets (a fixed window) and 104 weekly
		// buckets (window=all at its cap), starting on day 1 so the owner's day-0 samples lie before
		// outside_before: the outside count is a non-empty range. The samples fill only the first days,
		// which is a real shape too: most buckets of a long calendar are empty.
		//
		// The third calendar starts on day 3, with 72% of the table below outside_before. Its
		// grid-point scan covers only the last 28% of the table and the planner reads it through
		// bucket_start_idx with a user_id Filter, so it is relaxed (looseGrid).
		for _, cal := range []struct {
			name      string
			startDay  int
			step, n   int
			looseGrid bool
		}{
			{"30 day buckets from day 1", 1, 1, 30, false},
			{"104 weekly buckets from day 1", 1, 7, 104, false},
			{"30 day buckets from day 3", 3, 1, 30, true},
		} {
			starts, ends := slotsCalendar(cal.startDay, cal.step, cal.n)
			ownerArgs, allArgs := slotsStatementCalls(owner, now, starts, ends, starts[0])
			for _, c := range []struct {
				name  string
				sql   string
				args  []any
				shape slotsShape
			}{
				{"AnalyticsOwnerCapacitySlots", store.AnalyticsOwnerCapacitySlotsSQL, ownerArgs, slotsShape{owner: true, looseGrid: cal.looseGrid}},
				{"AnalyticsAllCapacitySlots", store.AnalyticsAllCapacitySlotsSQL, allArgs, slotsShape{}},
			} {
				plan, outline := slotsExplain(ctx, t, pool, c.sql, c.args, true)
				label := fmt.Sprintf("%s %s", c.name, cal.name)
				t.Logf("%s: joins %v\n  %s", label, slotsJoinTypes(plan, nil), strings.Join(slotsScanSummary(plan), "\n  "))
				if c.shape.owner {
					slotsLogOutsideCount(ctx, t, pool, label, plan, owner, now, starts[0])
				}
				if v := slotsPlanViolations(plan, c.shape); len(v) > 0 {
					t.Errorf("%s: %s\n%s", label, strings.Join(v, "; "), outline)
				}
				if !plan.anyBelow(func(n slotsPlanNode) bool { return n.NodeType == "Function Scan" || n.NodeType == "CTE Scan" }) {
					t.Errorf("%s: the plan shows no bucket side, so the join check is blind:\n%s", label, outline)
				}
			}
		}
	})

	// A late owner on a large fleet: the other users' rows fill the early part of the grid and the
	// owner's rows, a fifth of the table, sit only at its end. Statistics came from ANALYZE alone,
	// and no enable_* setting is changed, so the planner chooses for itself. Under a plain user_id
	// equality the owner's history_start (a min(bucket_start)) was read through
	// worker_capacity_samples_bucket_start_idx with user_id as a Filter, walking every earlier row
	// of the fleet.
	t.Run("late owner, ANALYZE only, planner's own choice", func(t *testing.T) {
		ctx, pool := slotsDB(t)
		owner := seedCapUser(ctx, t, pool, "slots-late-owner@e2e")
		var others []uuid.UUID
		for i := 0; i < 5; i++ {
			others = append(others, seedCapUser(ctx, t, pool, fmt.Sprintf("slots-late-%d@e2e", i)))
		}
		slotsFreezeAutovacuum(ctx, t, pool)
		slotsSeedRange(ctx, t, pool, others, 0, 3999, 1)                // 5 x 4 x 4,000 = 80,000 rows
		slotsSeedRange(ctx, t, pool, []uuid.UUID{owner}, 4000, 8999, 1) // 4 x 5,000 = 20,000 rows, 20% of the table
		mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

		// The calendar starts on day 20, after the first of the owner's samples (grid point 4,000 is
		// day 13): the owner's samples before it (grid points 4,000 to 5,759) are the outside count.
		now := slotsAt(9100)
		starts, ends := slotsCalendar(20, 1, 30)
		var outside int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples WHERE user_id = $1 AND bucket_start < $2`, owner, starts[0]).Scan(&outside); err != nil || outside == 0 {
			t.Fatalf("calibration: the owner has %d samples before outside_before (err %v), want a non-empty range", outside, err)
		}
		// The relaxed grid-point scan below is only fair because the calendar range holds the owner's rows
		// alone (the other users' rows end at grid point 3,999): check it.
		var foreign int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples WHERE user_id <> $1 AND bucket_start >= $2 AND bucket_start < $3`, owner, starts[0], now).Scan(&foreign); err != nil || foreign != 0 {
			t.Fatalf("calibration: %d other-user samples in the calendar range (err %v), want none", foreign, err)
		}
		slotsCheckOwnerAndAll(ctx, t, pool, "late owner", owner, now, starts, ends, true)
	})

	// A mid-table owner: four fleet users fill days 0 to 60 and the owner, 14% of the table, starts on
	// day 20 and runs to day 60 (20% of the rows in the calendar range). outside_before is the owner's
	// first sample (day 20, a third by time and 28.6% of the rows), so the owner has no rows below it
	// but a plain bucket_start < outside_before line handed bucket_start_idx that share of the fleet
	// to read and filter by owner. Samples are every 15 minutes to keep the seed small.
	t.Run("owner mid-table, outside_before at the owner's first sample", func(t *testing.T) {
		ctx, pool := slotsDB(t)
		owner := seedCapUser(ctx, t, pool, "slots-mid-owner@e2e")
		var others []uuid.UUID
		for i := 0; i < 4; i++ {
			others = append(others, seedCapUser(ctx, t, pool, fmt.Sprintf("slots-mid-%d@e2e", i)))
		}
		slotsFreezeAutovacuum(ctx, t, pool)
		// One INSERT ordered by grid point (the owner's first point is day 20), so bucket_start is
		// perfectly correlated with the heap, as a sampler writes it.
		slotsSeedStaggered(ctx, t, pool, append([]uuid.UUID{owner}, others...), []int{5760, 0, 0, 0, 0}, 17279, 3) // 92,160 + 15,360 rows, the owner 14%
		mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

		now := slotsAt(17280 + 100)
		starts, ends := slotsCalendar(20, 1, 41)
		// The owner grid-point scan is asserted on user_idx here (no looseGrid).
		slotsCheckOwnerAndAll(ctx, t, pool, "mid-table owner", owner, now, starts, ends, false)
	})
}

// slotsCheckOwnerAndAll explains both statements without any enable_* override and checks them. The
// owner's history_start and outside count must read user_idx; its grid-point scan too unless
// looseGrid is set (only for a seed whose calendar range holds the owner's rows alone). The
// all-users statement keeps a sequential scan open for the grid-point scan and the count: they read
// most of the history.
func slotsCheckOwnerAndAll(ctx context.Context, t *testing.T, pool *pgxpool.Pool, name string, owner uuid.UUID, now time.Time, starts, ends []time.Time, looseGrid bool) {
	t.Helper()
	ownerArgs, allArgs := slotsStatementCalls(owner, now, starts, ends, starts[0])
	for _, c := range []struct {
		name  string
		sql   string
		args  []any
		shape slotsShape
	}{
		{"AnalyticsOwnerCapacitySlots", store.AnalyticsOwnerCapacitySlotsSQL, ownerArgs, slotsShape{owner: true, looseGrid: looseGrid}},
		{"AnalyticsAllCapacitySlots", store.AnalyticsAllCapacitySlotsSQL, allArgs, slotsShape{plainScanOK: true}},
	} {
		plan, outline := slotsExplain(ctx, t, pool, c.sql, c.args, false)
		label := c.name + " " + name
		if c.shape.owner {
			slotsLogOutsideCount(ctx, t, pool, label, plan, owner, now, starts[0])
		}
		t.Logf("%s: joins %v\n  %s", label, slotsJoinTypes(plan, nil), strings.Join(slotsScanSummary(plan), "\n  "))
		if v := slotsPlanViolations(plan, c.shape); len(v) > 0 {
			t.Errorf("%s: %s\n%s", label, strings.Join(v, "; "), outline)
		}
	}
}

func TestAnalyticsCapacitySlotsPlanGuardIgnoresSubplansInJoinInputs(t *testing.T) {
	for _, relationship := range []string{"InitPlan", "SubPlan"} {
		t.Run(relationship, func(t *testing.T) {
			plan := slotsPlanNode{
				NodeType: "Nested Loop",
				Plans: []slotsPlanNode{
					{NodeType: "CTE Scan", ParentRel: "Outer", CTEName: "bk"},
					{
						NodeType: "CTE Scan", ParentRel: "Inner", CTEName: "bk",
						Plans: []slotsPlanNode{
							{NodeType: "Index Scan", ParentRel: relationship, RelationName: "worker_capacity_samples"},
						},
					},
				},
			}
			for _, violation := range slotsPlanViolations(plan, slotsShape{}) {
				if strings.HasPrefix(violation, "Nested Loop joins") {
					t.Errorf("a sample scan inside an inner input's %s was counted as a join source: %s", relationship, violation)
				}
			}
		})
	}
}

// TestAnalyticsCapacitySlotsPlanGuardNegativeControlLiveDB proves the guard can fail: the all-scope
// plan is reported, history_start and outside count both, when the owner index is demanded; an
// owner-shaped plan is reported when the bucket_start index is demanded; a hand-written sample x
// bucket Nested Loop is reported; a scan that sits only in an InitPlan attached to the join is not
// mistaken for a join input; and unbounded history reads (the plain-equality min and count) are
// reported.
func TestAnalyticsCapacitySlotsPlanGuardNegativeControlLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	owner := seedCapUser(ctx, t, pool, "slots-plan-neg@e2e")
	other := seedCapUser(ctx, t, pool, "slots-plan-neg-other@e2e")
	// The owner's 1,000 samples lead the grid and another user's 2,000 follow, so the user index is the
	// selective path for the owner.
	slotsFreezeAutovacuum(ctx, t, pool)
	slotsSeedRange(ctx, t, pool, []uuid.UUID{owner}, 0, 249, 1)
	slotsSeedRange(ctx, t, pool, []uuid.UUID{other}, 250, 749, 1)
	mustExec(ctx, t, pool, `ANALYZE worker_capacity_samples`)

	now := slotsGrid.Add(100 * time.Hour)
	starts, ends := slotsCalendar(0, 1, 30)
	_, allArgs := slotsStatementCalls(owner, now, starts, ends, starts[0])
	allPlan, pretty := slotsExplain(ctx, t, pool, store.AnalyticsAllCapacitySlotsSQL, allArgs, true)
	if v := slotsPlanViolations(allPlan, slotsShape{}); len(v) > 0 {
		t.Fatalf("calibration: the all-scope plan has violations on its own terms: %v\n%s", v, pretty)
	}
	violations := slotsPlanViolations(allPlan, slotsShape{owner: true})
	for _, part := range []string{"grid-point", "history_start", "outside count"} {
		if !slices.ContainsFunc(violations, func(m string) bool { return strings.HasPrefix(m, part) }) {
			t.Errorf("the all-scope plan was accepted for its %s read although the owner index was demanded (got %v)", part, violations)
		}
	}

	// Owner-shaped reads on user_idx, demanded as all-users reads: the grid-point scan reads user_idx
	// with bucket_start as a non-leading condition, and history_start is the row-comparison read.
	const userIdxShape = `SELECT (SELECT s.bucket_start FROM worker_capacity_samples s
	      WHERE s.bucket_start < $2 AND (s.user_id, s.bucket_start) >= ($1::uuid, '-infinity'::timestamptz) AND (s.user_id, s.bucket_start) < ($1::uuid, $2::timestamptz)
	      ORDER BY s.user_id, s.bucket_start LIMIT 1),
	   s.bucket_start
	  FROM worker_capacity_samples s WHERE s.user_id = $1 AND s.bucket_start >= $3 AND s.bucket_start < $2`
	userShape, pretty := slotsExplain(ctx, t, pool, userIdxShape, []any{owner, spendTS(now), spendTS(slotsAt(100))}, true)
	// (This hand-written shape has no outside count, so only the grid-point and history_start reads are calibrated.)
	if v := slotsPlanViolations(userShape, slotsShape{owner: true}); slices.ContainsFunc(v, func(m string) bool {
		return strings.HasPrefix(m, "grid-point") || strings.HasPrefix(m, "history_start")
	}) {
		t.Fatalf("calibration: the user_idx shape has violations on its own terms: %v\n%s", v, pretty)
	}
	violations = slotsPlanViolations(userShape, slotsShape{})
	for _, part := range []string{"grid-point", "history_start"} {
		if !slices.ContainsFunc(violations, func(m string) bool { return strings.HasPrefix(m, part) && strings.Contains(m, slotsUserIdx) }) {
			t.Errorf("a user_idx %s read was accepted as an all-users read (got %v)", part, violations)
		}
	}

	// The outside count by plain user_id equality, which the owner statement no longer writes: a
	// user_idx read, so an all-users demand reports it, by the message the outside count carries.
	plainCount, pretty := slotsExplain(ctx, t, pool, `SELECT (SELECT count(*) FROM worker_capacity_samples c WHERE c.user_id = $1 AND c.bucket_start < $2)`,
		[]any{owner, spendTS(now)}, true)
	if v := slotsPlanViolations(plainCount, slotsShape{owner: true}); slices.ContainsFunc(v, func(m string) bool { return strings.HasPrefix(m, "outside count") }) {
		t.Fatalf("calibration: the plain-equality count has violations on its own terms: %v\n%s", v, pretty)
	}
	if v := slotsPlanViolations(plainCount, slotsShape{}); !slices.ContainsFunc(v, func(m string) bool { return strings.HasPrefix(m, "outside count") && strings.Contains(m, slotsUserIdx) }) {
		t.Errorf("a user_idx outside count was accepted as an all-users read (got %v)", v)
	}

	// A sample x bucket Nested Loop (hash and merge joins off), the shape the join check exists to catch.
	loop, _ := slotsExplain(ctx, t, pool, `WITH bk AS MATERIALIZED (SELECT g AS ord, $1::timestamptz + g * interval '1 day' AS s FROM generate_series(1, 5) g)
	    SELECT count(*) FROM worker_capacity_samples w JOIN bk ON w.bucket_start >= bk.s AND w.bucket_start < bk.s + interval '1 day'
	    WHERE (SELECT count(*) FROM bk) > 0`, []any{spendTS(slotsGrid)}, true,
		`SET LOCAL enable_hashjoin = off`, `SET LOCAL enable_mergejoin = off`)
	if !slices.Contains(slotsJoinTypes(loop, nil), "Nested Loop") {
		t.Fatalf("calibration: the control plan has no Nested Loop: %v", slotsJoinTypes(loop, nil))
	}
	if v := slotsPlanViolations(loop, slotsShape{}); !slices.Contains(v, "Nested Loop joins the grid-point side with the bucket side") {
		t.Errorf("sample x bucket Nested Loop was not reported (got %v)", v)
	}

	// The sample relation is read only inside an InitPlan attached to the join. The two
	// bucket-side inputs do not make a grid x bucket join.
	subOnly, _ := slotsExplain(ctx, t, pool, `WITH bk AS MATERIALIZED (SELECT g AS ord FROM generate_series(1, 5) g)
	    SELECT a.ord FROM bk a JOIN bk b ON b.ord >= a.ord + (SELECT least(count(*), 0) FROM worker_capacity_samples w)`,
		nil, true, `SET LOCAL enable_hashjoin = off`, `SET LOCAL enable_mergejoin = off`)
	var loopWithSub bool
	subOnly.walk(false, func(n slotsPlanNode, _ bool) {
		if n.NodeType == "Nested Loop" && slices.ContainsFunc(n.Plans, func(c slotsPlanNode) bool { return c.ParentRel == "InitPlan" }) {
			loopWithSub = true
		}
	})
	if !loopWithSub {
		t.Fatalf("calibration: the control plan has no Nested Loop carrying an InitPlan child")
	}
	for _, v := range slotsPlanViolations(subOnly, slotsShape{}) {
		if strings.Contains(v, "Nested Loop joins") {
			t.Errorf("a scan under an InitPlan was counted as a join input: %s", v)
		}
	}

	// A min and a count by plain user_id equality, the form the owner statement no longer writes: the
	// planner reads either user_idx with no bucket_start < bound in the Index Cond or (for the min)
	// bucket_start_idx with user_id as a Filter. Both are reported, for the history_start read and for
	// the outside count alike.
	unbounded, _ := slotsExplain(ctx, t, pool, `SELECT (SELECT min(s.bucket_start) FROM worker_capacity_samples s WHERE s.user_id = $1),
	    (SELECT count(*) FROM worker_capacity_samples c WHERE c.user_id = $1)`, []any{owner}, true)
	v := slotsPlanViolations(unbounded, slotsShape{owner: true})
	for _, part := range []string{"history_start", "outside count"} {
		if !slices.ContainsFunc(v, func(m string) bool { return strings.HasPrefix(m, part) }) {
			t.Errorf("a plain-equality %s read was not reported (got %v)", part, v)
		}
	}
}
