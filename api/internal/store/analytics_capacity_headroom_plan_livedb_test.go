package store_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4894: plan guard for the provider usage-limit statement pairs. Each statement is EXPLAINed
// verbatim under real parameters and plan_cache_mode = force_custom_plan (the mode ForceCustomPlans
// gives the route), in a database cloned from the migrated template (slotsDB), with no enable_*
// override: the planner chooses for itself. It reuses the slots guard's plan node type and EXPLAIN
// helper (analytics_capacity_slots_plan_livedb_test.go).
//
// The guard is about query SHAPE, not speed (the timing is a separate measurement). The sample tables
// have the primary key (user_id, identity, bucket_start) and one btree on bucket_start alone, which
// serves a fleet walk: with a late owner whose history starts after other owners' history, a read by
// bucket_start with user_id as a Filter walks every earlier row of the fleet. So:
//
//   - OWNER statements: every scan of the sample table is an index read of its primary key (an Index
//     Scan, an Index Only Scan or a Bitmap Heap Scan over a Bitmap Index Scan of that index) whose
//     Index Cond carries user_id. No sequential scan, no bucket_start index.
//   - ALL-USERS statements: the reads that must be bounded probes (everything below a Limit: the
//     loose scan of the identities and the first-sample probe) read the primary key too. The other
//     reads are logged only: over every owner the planner may reasonably choose another path.
//   - In both: no Sort node sits between a Limit and the sample scan below it, so each probe stops at
//     its first index entry instead of sorting a range, and at least three such probes exist (the
//     scan's first and recursive steps, the first-sample probe and the in-window probe), so a plan that
//     lost them cannot pass. The in-window probe is pinned on its own: the Limit scan of the pair whose
//     Index Cond carries both bucket_start bounds (>= from and < now) and which reads the primary key; the
//     plain EXISTS form of that question is planned as a semi-join without a Limit and loses it.

const (
	// hrMinProbes: the loose scan's first and recursive steps, the first-sample probe and the in-window probe.
	hrMinProbes = 4

	hrAnthropicTable = "anthropic_usage_samples"
	hrCodexTable     = "codex_usage_samples"
)

// hrPlanViolations returns every guard violation of a plan for the sample table, the number of scans of
// it that sit below a Limit (the probes), and how many of those are in-window probes: a read of the
// primary key whose Index Cond carries both a lower (>=) and an upper (<) bound on bucket_start. The
// loose scan steps carry no bucket_start bound and the first-sample probe only the upper one.
func hrPlanViolations(plan slotsPlanNode, table string, owner bool) (violations []string, probes, windowProbes int) {
	pkey := table + "_pkey"
	var rec func(n slotsPlanNode, underLimit, sorted bool)
	rec = func(n slotsPlanNode, underLimit, sorted bool) {
		if n.RelationName == table && n.isScan() {
			if underLimit {
				probes++
				for _, r := range n.indexReads() {
					if r.IndexName == pkey && strings.Contains(r.IndexCond, "bucket_start >=") && strings.Contains(r.IndexCond, "bucket_start <") {
						windowProbes++
					}
				}
				if sorted {
					violations = append(violations, fmt.Sprintf("probe: a Sort sits between the Limit and the %s read (the ORDER BY is not served by the index)", n.NodeType))
				}
			}
			if owner || underLimit {
				reads := n.indexReads()
				if len(reads) == 0 {
					violations = append(violations, fmt.Sprintf("%s read as a %s with no index", table, n.NodeType))
				}
				for _, r := range reads {
					if r.IndexName != pkey {
						violations = append(violations, fmt.Sprintf("%s read through index %s, want %s (Index Cond %q, Filter %q)", table, r.IndexName, pkey, r.IndexCond, r.Filter))
					}
					if owner && !strings.Contains(r.IndexCond, "user_id") {
						violations = append(violations, fmt.Sprintf("%s read of %s has no user_id in its Index Cond %q", table, r.IndexName, r.IndexCond))
					}
				}
			}
		}
		for _, c := range n.Plans {
			cl, cs := underLimit, sorted
			if n.NodeType == "Limit" {
				cl, cs = true, false
			}
			if n.NodeType == "Sort" {
				cs = true
			}
			rec(c, cl, cs)
		}
	}
	rec(plan, false, false)
	return violations, probes, windowProbes
}

// hrScanSummary lists each scan of the table with its index, Index Cond and whether it sits below a Limit.
func hrScanSummary(plan slotsPlanNode, table string) []string {
	var out []string
	var rec func(n slotsPlanNode, underLimit bool)
	rec = func(n slotsPlanNode, underLimit bool) {
		if n.RelationName == table && n.isScan() {
			reads := n.indexReads()
			if len(reads) == 0 {
				out = append(out, fmt.Sprintf("%s (limit=%v)", n.NodeType, underLimit))
			}
			for _, r := range reads {
				out = append(out, fmt.Sprintf("%s via %s cond=%s filter=%s (limit=%v)", n.NodeType, r.IndexName, r.IndexCond, n.Filter, underLimit))
			}
		}
		for _, c := range n.Plans {
			rec(c, underLimit || n.NodeType == "Limit")
		}
	}
	rec(plan, false)
	return out
}

// hrFreezeAutovacuum turns autovacuum off for the two sample tables, so a seed followed by ANALYZE
// alone leaves the visibility map unset like a bulk-loaded table.
func hrFreezeAutovacuum(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, table := range []string{hrAnthropicTable, hrCodexTable} {
		mustExec(ctx, t, pool, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
}

// hrSeedSamples writes, ordered by grid point so the heap follows bucket_start the way the sampler
// writes it, one Claude and one Codex sample per user, per each of ids identities, per grid point
// first..last. Every Codex row is one bucket with both windows.
func hrSeedSamples(ctx context.Context, t *testing.T, pool *pgxpool.Pool, users []uuid.UUID, first, last, ids int) {
	t.Helper()
	mustExec(ctx, t, pool, `INSERT INTO anthropic_usage_samples
	        (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
	    SELECT u.id, md5(u.id::text || k::text)::uuid, $2::timestamptz + g * interval '5 minutes', 0, 'usage_endpoint',
	           (g % 100)::smallint, ((g * 7) % 100)::smallint
	    FROM generate_series($3::int, $4::int) g
	    CROSS JOIN unnest($1::uuid[]) AS u(id)
	    CROSS JOIN generate_series(1, $5::int) k
	    ORDER BY g, u.id`, users, slotsGrid, first, last, ids)
	mustExec(ctx, t, pool, `INSERT INTO codex_usage_samples
	        (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
	    SELECT u.id, md5(u.id::text || k::text)::uuid, $2::timestamptz + g * interval '5 minutes', 0, 0,
	           '[{"id":"codex","a":true,"l":false,"s1":{"p":10,"w":18000,"r":null,"rd":false},"s2":{"p":20,"w":604800,"r":null,"rd":true}}]'::jsonb
	    FROM generate_series($3::int, $4::int) g
	    CROSS JOIN unnest($1::uuid[]) AS u(id)
	    CROSS JOIN generate_series(1, $5::int) k
	    ORDER BY g, u.id`, users, slotsGrid, first, last, ids)
}

// hrPlanCall is one statement with its real parameters.
type hrPlanCall struct {
	name, table, sql string
	args             []any
	owner            bool
}

// hrStatementCalls are the four statements with their real parameters in the generated Params order:
// the owner statements take user_id first, then now, from, outside_before, bucket_starts, bucket_ends.
func hrStatementCalls(owner uuid.UUID, now time.Time, starts, ends []time.Time) []hrPlanCall {
	ownerArgs := []any{owner, spendTS(now), spendTS(starts[0]), spendTS(starts[0]), spendTSs(starts), spendTSs(ends)}
	allArgs := []any{spendTS(now), spendTS(starts[0]), spendTS(starts[0]), spendTSs(starts), spendTSs(ends)}
	return []hrPlanCall{
		{"AnalyticsOwnerAnthropicHeadroom", hrAnthropicTable, store.AnalyticsOwnerAnthropicHeadroomSQL, ownerArgs, true},
		{"AnalyticsAllAnthropicHeadroom", hrAnthropicTable, store.AnalyticsAllAnthropicHeadroomSQL, allArgs, false},
		{"AnalyticsOwnerCodexHeadroom", hrCodexTable, store.AnalyticsOwnerCodexHeadroomSQL, ownerArgs, true},
		{"AnalyticsAllCodexHeadroom", hrCodexTable, store.AnalyticsAllCodexHeadroomSQL, allArgs, false},
	}
}

func TestAnalyticsHeadroomPlanGuardLiveDB(t *testing.T) {
	for _, seed := range []struct {
		name            string
		first, last     int // the owner's grid points
		otherLast       int // the other owners' grid points are 0..otherLast
		calDay, calDays int
		now             int // grid point of the captured now
	}{
		// The other owners' rows fill the early grid and the owner's, 2,000 rows of 42,000, sit at its end:
		// the owner's history starts late, after the fleet's. The calendar starts on day 7 (grid point
		// 2,016), after the owner's first samples, so its outside count is a non-empty range.
		{"late owner", 2000, 2999, 1999, 7, 4, 3100},
		// Every owner, the owner included, samples every grid point of the first 5.2 days.
		{"interleaved owner", 0, 1499, 1499, 1, 5, 1600},
	} {
		t.Run(seed.name, func(t *testing.T) {
			ctx, pool := slotsDB(t)
			owner := seedCapUser(ctx, t, pool, "hr-plan-owner@e2e")
			var others []uuid.UUID
			for i := 0; i < 5; i++ {
				others = append(others, seedCapUser(ctx, t, pool, fmt.Sprintf("hr-plan-%d@e2e", i)))
			}
			hrFreezeAutovacuum(ctx, t, pool)
			if seed.first == 0 {
				hrSeedSamples(ctx, t, pool, append([]uuid.UUID{owner}, others...), 0, seed.otherLast, 4)
			} else {
				hrSeedSamples(ctx, t, pool, others, 0, seed.otherLast, 4)
				hrSeedSamples(ctx, t, pool, []uuid.UUID{owner}, seed.first, seed.last, 2)
			}
			mustExec(ctx, t, pool, `ANALYZE anthropic_usage_samples`)
			mustExec(ctx, t, pool, `ANALYZE codex_usage_samples`)
			// Calibration: the owner has samples below the calendar start (a non-empty outside range) and
			// none of the other owners' rows lie in the late calendar range.
			starts, ends := slotsCalendar(seed.calDay, 1, seed.calDays)
			var outside int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM anthropic_usage_samples WHERE user_id = $1 AND bucket_start < $2`, owner, starts[0]).Scan(&outside); err != nil || outside == 0 {
				t.Fatalf("calibration: the owner has %d samples before the calendar (err %v), want a non-empty range", outside, err)
			}
			if seed.first > 0 {
				var foreign int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM anthropic_usage_samples WHERE user_id <> $1 AND bucket_start >= $2`, owner, starts[0]).Scan(&foreign); err != nil || foreign != 0 {
					t.Fatalf("calibration: %d other-owner samples in the calendar range (err %v), want none", foreign, err)
				}
			}
			now := slotsAt(seed.now)
			for _, c := range hrStatementCalls(owner, now, starts, ends) {
				plan, outline := slotsExplain(ctx, t, pool, c.sql, c.args, false)
				label := c.name + " " + seed.name
				t.Logf("%s: %s", label, strings.Join(hrScanSummary(plan, c.table), "\n  "))
				v, probes, window := hrPlanViolations(plan, c.table, c.owner)
				t.Logf("%s: probe classification: %d scans below a Limit, %d of them in-window probes of the primary key (want >= %d and >= 1)", label, probes, window, hrMinProbes)
				if probes < hrMinProbes {
					v = append(v, fmt.Sprintf("only %d probe scans (below a Limit) of %s, want at least %d: the guard is blind", probes, c.table, hrMinProbes))
				}
				if window < 1 {
					v = append(v, fmt.Sprintf("no in-window probe of %s: no primary key scan below a Limit carries both bucket_start bounds (the EXISTS question lost its ORDER BY .. LIMIT 1 shape)", c.table))
				}
				if len(v) > 0 {
					t.Errorf("%s: %s\n%s", label, strings.Join(v, "; "), outline)
				}
			}
		})
	}
}

// TestAnalyticsHeadroomPlanGuardNegativeControlLiveDB proves the guard can fail: a read by
// bucket_start (the fleet-walk shape) is reported as a read of the wrong index, a sequential scan is
// reported, an owner read without a user_id condition is reported, and a probe whose ORDER BY needs a
// Sort is reported.
func TestAnalyticsHeadroomPlanGuardNegativeControlLiveDB(t *testing.T) {
	ctx, pool := slotsDB(t)
	owner := seedCapUser(ctx, t, pool, "hr-plan-neg@e2e")
	other := seedCapUser(ctx, t, pool, "hr-plan-neg-other@e2e")
	hrFreezeAutovacuum(ctx, t, pool)
	hrSeedSamples(ctx, t, pool, []uuid.UUID{other}, 0, 999, 2)
	hrSeedSamples(ctx, t, pool, []uuid.UUID{owner}, 1000, 1499, 1)
	mustExec(ctx, t, pool, `ANALYZE anthropic_usage_samples`)
	var ident uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT user_secret_id FROM anthropic_usage_samples WHERE user_id = $1 LIMIT 1`, owner).Scan(&ident); err != nil {
		t.Fatal(err)
	}
	now := slotsAt(2000)

	// The first sample by bucket_start alone (the fleet walk's index; sequential scans disabled so the
	// index path is the one explained).
	walk, pretty := slotsExplain(ctx, t, pool, `SELECT s.bucket_start FROM anthropic_usage_samples s
	    WHERE s.bucket_start < $1 ORDER BY s.bucket_start LIMIT 1`, []any{spendTS(now)}, true)
	v, probes, window := hrPlanViolations(walk, hrAnthropicTable, true)
	if probes != 1 || window != 0 || !slices.ContainsFunc(v, func(m string) bool { return strings.Contains(m, "anthropic_usage_samples_bucket_start_idx") }) {
		t.Errorf("a bucket_start index read was not reported (probes %d, violations %v)\n%s", probes, v, pretty)
	}

	// A sequential scan under an owner read.
	seq, pretty := slotsExplain(ctx, t, pool, `SELECT count(*) FROM anthropic_usage_samples s WHERE s.five_hour_pct > $1`, []any{int16(50)}, false)
	if v, _, _ := hrPlanViolations(seq, hrAnthropicTable, true); !slices.ContainsFunc(v, func(m string) bool { return strings.Contains(m, "no index") }) {
		t.Errorf("a sequential scan was not reported (violations %v)\n%s", v, pretty)
	}

	// A read by the identity alone: through the primary key it carries no user_id condition, or through
	// the bucket_start index it is the wrong index; either way it is reported.
	noOwner, pretty := slotsExplain(ctx, t, pool, `SELECT s.bucket_start FROM anthropic_usage_samples s WHERE s.user_secret_id = $1`, []any{ident}, true)
	if v, _, _ := hrPlanViolations(noOwner, hrAnthropicTable, true); len(v) == 0 {
		t.Errorf("a read by the identity alone was accepted as an owner read\n%s", pretty)
	}

	// A probe ordered by a column the index does not provide: Limit over Sort over the pair's range.
	sorted, pretty := slotsExplain(ctx, t, pool, `SELECT s.bucket_start FROM anthropic_usage_samples s
	    WHERE s.user_id = $1 AND s.user_secret_id = $2 ORDER BY s.five_hour_pct DESC, s.bucket_start LIMIT 1`, []any{owner, ident}, false)
	if v, _, _ := hrPlanViolations(sorted, hrAnthropicTable, true); !slices.ContainsFunc(v, func(m string) bool { return strings.Contains(m, "Sort sits between") }) {
		t.Errorf("a probe with a Sort was not reported (violations %v)\n%s", v, pretty)
	}
}

// TestAnalyticsHeadroomPlanGuardWindowProbe checks the in-window probe classification on hand-built plan
// nodes (no database): a primary key read below a Limit whose Index Cond carries both bucket_start bounds
// counts; the upper bound alone (the first-sample probe), the wrong index, or no Limit does not.
func TestAnalyticsHeadroomPlanGuardWindowProbe(t *testing.T) {
	const pairCond = "(user_id = 'u'::uuid) AND (user_secret_id = 'i'::uuid)"
	const both = "(" + pairCond + " AND (bucket_start >= '2026-11-01'::timestamptz) AND (bucket_start < '2026-11-20'::timestamptz))"
	const upper = "(" + pairCond + " AND (bucket_start < '2026-11-20'::timestamptz))"
	scan := func(index, cond string) slotsPlanNode {
		return slotsPlanNode{NodeType: "Index Scan", RelationName: hrAnthropicTable, IndexName: index, IndexCond: cond}
	}
	underLimit := func(n slotsPlanNode) slotsPlanNode {
		return slotsPlanNode{NodeType: "Limit", Plans: []slotsPlanNode{n}}
	}
	pkey := hrAnthropicTable + "_pkey"
	for _, c := range []struct {
		name           string
		plan           slotsPlanNode
		probes, window int
		violations     bool
	}{
		{"in-window probe", underLimit(scan(pkey, both)), 1, 1, false},
		{"first-sample probe", underLimit(scan(pkey, upper)), 1, 0, false},
		{"both bounds through the bucket_start index", underLimit(scan(hrAnthropicTable+"_bucket_start_idx", both)), 1, 0, true},
		{"both bounds without a Limit", scan(pkey, both), 0, 0, false},
	} {
		v, probes, window := hrPlanViolations(c.plan, hrAnthropicTable, true)
		if probes != c.probes || window != c.window || (len(v) > 0) != c.violations {
			t.Errorf("%s: probes %d window %d violations %v, want probes %d window %d violations=%v", c.name, probes, window, v, c.probes, c.window, c.violations)
		}
	}
}
