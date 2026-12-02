package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4898: generic-plan guard for the supporting-failures statements. A long-lived pooled
// connection reaches the generic plan of a prepared statement after five executions, so the
// owner and all-scope statements are PREPAREd and run under plan_cache_mode = force_generic_plan
// (the harness of TestAnalyticsFlowGenericPlanShapeLiveDB). Two things are pinned: the exact rows
// of both statements, with the window's lower bound NULL and set, and that every scan of runs in
// the generic plan runs at most once. The loops check pins the no-rescan property (each of the
// win and latest CTEs reads runs a bounded number of times, never once per kind or per run), not
// a specific index choice: any scan type or index the planner picks passes while it is not
// re-executed per outer row.

// supportingArgsCapture records the arguments a generated :many method passes to Query, so the
// test reads the argument order from the generated method instead of restating it.
type supportingArgsCapture struct{ args []any }

func (c *supportingArgsCapture) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (c *supportingArgsCapture) Query(_ context.Context, _ string, args ...interface{}) (pgx.Rows, error) {
	c.args = args
	return nil, errors.New("supportingArgsCapture: arguments captured")
}

func (c *supportingArgsCapture) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return nil
}

// sfRow is one statement row. It has the fields of the generated row types, so those convert to it.
type sfRow struct {
	Kind         string
	Finished     int64
	Failed       int64
	Found        bool
	FailedAt     pgtype.Timestamptz
	RunID        uuid.UUID
	Origin       string
	FailedUserID uuid.UUID
}

// sfDiff returns "" when two rows are equal, else a one-line description of the difference.
func sfDiff(got, want sfRow) string {
	if got.Kind != want.Kind || got.Finished != want.Finished || got.Failed != want.Failed || got.Found != want.Found ||
		got.RunID != want.RunID || got.Origin != want.Origin || got.FailedUserID != want.FailedUserID ||
		got.FailedAt.Valid != want.FailedAt.Valid || (want.FailedAt.Valid && !got.FailedAt.Time.Equal(want.FailedAt.Time)) {
		return fmt.Sprintf("got %+v, want %+v", got, want)
	}
	return ""
}

// sfScanRuns returns the number of Seq / Index / Index Only / Bitmap Heap scans of runs in the
// plan, and one line per such scan that executed more than once.
func sfScanRuns(n *planNode) (offenders []string, scans int) {
	switch n.NodeType {
	case "Seq Scan", "Index Scan", "Index Only Scan", "Bitmap Heap Scan":
		if n.RelationName == "runs" {
			scans++
			if n.ActualLoops > 1 {
				offenders = append(offenders, fmt.Sprintf("%s on runs (alias %s, index %q) loops=%.0f", n.NodeType, n.Alias, n.IndexName, n.ActualLoops))
			}
		}
	}
	for i := range n.Plans {
		o, s := sfScanRuns(&n.Plans[i])
		offenders, scans = append(offenders, o...), scans+s
	}
	return offenders, scans
}

// TestAnalyticsSupportingFailuresGenericPlanLiveDB seeds runs of every supporting kind for
// two owners, runs the owner and all-scope statements as forced generic plans with window_from
// NULL and set, and checks the exact rows and that every scan of runs loops at most once.
//
// Fixture (all created_at in March 2003, now = 2003-04-01; the failures finish in 2097 so they are
// the lifetime latest of their kind over every row other tests leave behind when they complete
// their cleanup, and owner A is a fresh user, which is what isolates the owner rows; other tests
// also seed 2003, which the all-scope baseline below absorbs): owner A has one issue run T
// (completed, created 03-10 12:00), the first delivery run, so window_from = T's created_at in the
// "set" variant. Failures created before T count only when window_from is NULL, but still
// qualify as the lifetime latest failure for their kind. The all-scope statement reads
// every user's runs, so its counts are asserted as the rows read before seeding plus the fixture's
// counts; owner B adds judge and chat failures that are the all-scope latest of those kinds.
func TestAnalyticsSupportingFailuresGenericPlanLiveDB(t *testing.T) {
	f := newSpendFixture(t)
	// A single-connection pool, as in the Flow guard: a pool read made while the test holds its
	// EXPLAIN connection fails (bounded by the context below) instead of passing on a spare connection.
	pool, err := store.OpenPool(f.ctx, os.Getenv("UZI_TEST_DATABASE_URL"), store.WithMaxConns(1))
	if err != nil {
		t.Fatalf("open single-connection pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if got := pool.Config().MaxConns; got != 1 {
		t.Fatalf("single-connection pool: MaxConns = %d, want 1", got)
	}
	f.pool, f.q = pool, store.New(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	f.ctx = ctx
	// Registered before the first insert; deletes exactly the users this test created and what hangs
	// off them (cleanups run last-registered first, so this runs before pool.Close).
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM runs WHERE user_id = ANY($1)`,
			`DELETE FROM repos WHERE connection_id IN (SELECT id FROM forge_connections WHERE user_id = ANY($1))`,
			`DELETE FROM forge_connections WHERE user_id = ANY($1)`,
			`DELETE FROM users WHERE id = ANY($1)`,
			// Last, after the repo and connection deletes whose triggers (migration 00475) write it.
			`DELETE FROM repo_removal_markers WHERE user_id = ANY($1)`,
		} {
			if _, err := pool.Exec(context.Background(), q, f.users); err != nil {
				t.Errorf("cleanup %q: %v", q, err)
			}
		}
	})

	day := func(d, h int) time.Time { return utcAt(2003, time.March, d, h, 0, 0) }
	late := func(k int) time.Time { return utcAt(2097, time.January, 1, 0, 0, 0).Add(time.Duration(k) * time.Hour) }
	now := utcAt(2003, time.April, 1, 0, 0, 0)
	firstDelivery := day(10, 12)
	kinds := runkind.Supporting()
	windows := []pgtype.Timestamptz{{}, spendTS(firstDelivery)} // NULL, then the first delivery run's created_at

	// The all-scope baseline: whatever other rows the database holds before now, per window variant.
	var baseline [2][]sfRow
	for w, wf := range windows {
		rows, err := f.q.AnalyticsAllSupportingFailures(f.ctx, store.AnalyticsAllSupportingFailuresParams{Kinds: kinds, WindowFrom: wf, Now: spendTS(now)})
		if err != nil {
			t.Fatalf("baseline all-scope read: %v", err)
		}
		for _, r := range rows {
			baseline[w] = append(baseline[w], sfRow(r))
		}
		if len(baseline[w]) != len(kinds) {
			t.Fatalf("baseline all-scope read: %d rows, want %d", len(baseline[w]), len(kinds))
		}
	}

	a, b := f.owner("sfgp-a"), f.owner("sfgp-b")
	repoA, _ := f.repo(a, "sfgp")
	delivery := f.run(spendRun{Owner: a.User, Repo: repoA, Kind: runkind.Issue, At: firstDelivery, Finished: firstDelivery.Add(time.Hour)})
	// A delivery failure the supporting statements must ignore (kind filter).
	f.run(spendRun{Owner: a.User, Repo: repoA, Kind: runkind.Issue, Status: "failed", FailOrigin: "agent_failure", At: day(11, 9), Finished: late(500)})

	// terminal inserts a repo-backed report-only run for cross_check or an eval kind.
	terminal := func(kind, status, origin string, created, finished time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var target, budget, failOrigin any
		if kind == runkind.CrossCheck {
			target, budget = delivery, 600
		}
		if origin != "" {
			failOrigin = origin
		}
		mustExec(f.ctx, t, f.pool,
			`INSERT INTO runs (id, user_id, repo_id, issue_title, issue_description, status, kind, created_at, finished_at,
			                   status_since, harness, fail_origin, target_run_id, report_only, budget_wall_seconds)
			 VALUES ($1, $2, $3, 't', 'd', $4, $5, $6, $7, $7, 'claude', $8, $9, true, $10)`,
			id, a.User, repoA, status, kind, created, finished, failOrigin, target, budget)
		return id
	}
	h := time.Hour
	// judge: j1 failed before the first delivery run (lifetime latest of owner A), j3 and jb1 are
	// failures excluded from "failed" and from the latest by their origin.
	j1 := f.run(spendRun{Owner: a.User, Kind: runkind.Judge, Target: delivery, Status: "failed", FailOrigin: "agent_failure", At: day(1, 9), Finished: late(1)})
	f.run(spendRun{Owner: a.User, Kind: runkind.Judge, Target: delivery, At: day(12, 9), Finished: day(12, 9).Add(h)})
	f.run(spendRun{Owner: a.User, Kind: runkind.Judge, Target: delivery, Status: "failed", FailOrigin: "plan_rejected", At: day(13, 9), Finished: late(900)})
	f.run(spendRun{Owner: a.User, Kind: runkind.Judge, Target: delivery, Status: "cancelled", At: day(14, 9), Finished: day(14, 9).Add(h)})
	f.run(spendRun{Owner: b.User, Kind: runkind.Judge, Target: delivery, Status: "failed", FailOrigin: "base_diverged", At: day(20, 9), Finished: late(901)})
	jb := f.run(spendRun{Owner: b.User, Kind: runkind.Judge, Target: delivery, Status: "failed", FailOrigin: "agent_failure", At: day(21, 9), Finished: late(5)})
	// cross_check: c1 before the first delivery run, c2 the later failure (the lifetime latest).
	terminal(runkind.CrossCheck, "failed", "agent_failure", day(2, 9), late(2))
	c2 := terminal(runkind.CrossCheck, "failed", "agent_failure", day(15, 9), late(3))
	terminal(runkind.CrossCheck, "completed", "", day(16, 9), day(16, 9).Add(h))
	// chat: one counted completion, one created after now and one in flight (neither counts); no
	// failure for owner A. Owner B's failure is the all-scope latest.
	f.run(spendRun{Owner: a.User, Kind: runkind.Chat, At: day(11, 9), Finished: day(11, 9).Add(h)})
	f.run(spendRun{Owner: a.User, Kind: runkind.Chat, At: utcAt(2003, time.May, 1, 9, 0, 0), Finished: utcAt(2003, time.May, 1, 10, 0, 0)})
	f.run(spendRun{Owner: a.User, Kind: runkind.Chat, Status: "running", At: day(12, 9)})
	cb := f.run(spendRun{Owner: b.User, Kind: runkind.Chat, Status: "failed", FailOrigin: "agent_failure", At: day(22, 9), Finished: late(6)})
	// eval kinds.
	e1 := terminal(runkind.EvalTrial, "failed", "agent_failure", day(3, 9), late(7))
	terminal(runkind.EvalTrial, "completed", "", day(17, 9), day(17, 9).Add(h))
	g1 := terminal(runkind.EvalGrade, "failed", "agent_failure", day(4, 9), late(8))
	terminal(runkind.EvalGrade, "cancelled", "", day(18, 9), day(18, 9).Add(h))
	h1 := terminal(runkind.EvalHoldout, "failed", "agent_failure", day(5, 9), late(9))
	terminal(runkind.EvalHoldout, "completed", "", day(19, 9), day(19, 9).Add(h))

	// Expected rows follow runkind.Supporting order.
	// Counts are per window variant: [window_from NULL, window_from = first delivery run].
	fail := func(run, user uuid.UUID, finished time.Time) sfRow {
		return sfRow{Found: true, FailedAt: spendTS(finished), RunID: run, Origin: "agent_failure", FailedUserID: user}
	}
	row := func(kind string, fin, failed int64, latest sfRow) sfRow {
		latest.Kind, latest.Finished, latest.Failed = kind, fin, failed
		return latest
	}
	none := sfRow{}
	wantOwner := func(w int) []sfRow {
		pick := func(null, set int64) int64 { return [2]int64{null, set}[w] }
		return []sfRow{
			row(runkind.Judge, pick(4, 3), pick(1, 0), fail(j1, a.User, late(1))),
			row(runkind.CrossCheck, pick(3, 2), pick(2, 1), fail(c2, a.User, late(3))),
			row(runkind.Chat, 1, 0, none),
			row(runkind.EvalTrial, pick(2, 1), pick(1, 0), fail(e1, a.User, late(7))),
			row(runkind.EvalGrade, pick(2, 1), pick(1, 0), fail(g1, a.User, late(8))),
			row(runkind.EvalHoldout, pick(2, 1), pick(1, 0), fail(h1, a.User, late(9))),
		}
	}
	// Owner B adds two judge runs (one failure counted, one excluded by origin) and one chat failure.
	wantAll := func(w int) []sfRow {
		rows := wantOwner(w)
		for i := range rows {
			rows[i].Finished += baseline[w][i].Finished
			rows[i].Failed += baseline[w][i].Failed
		}
		rows[0].Finished, rows[0].Failed = rows[0].Finished+2, rows[0].Failed+1
		rows[0].RunID, rows[0].FailedUserID, rows[0].FailedAt = jb, b.User, spendTS(late(5))
		rows[2] = row(runkind.Chat, rows[2].Finished+1, rows[2].Failed+1, fail(cb, b.User, late(6)))
		return rows
	}

	// The arguments, in the generated methods' order, for each scope and window variant.
	type sfCase struct {
		name, sql string
		args      [2][]any
		want      [2][]sfRow
	}
	capture := func(call func(q *store.Queries, wf pgtype.Timestamptz)) (out [2][]any) {
		for w, wf := range windows {
			c := &supportingArgsCapture{}
			call(store.New(c), wf)
			out[w] = c.args
		}
		return out
	}
	cases := []sfCase{
		{
			name: "AnalyticsOwnerSupportingFailures", sql: store.AnalyticsOwnerSupportingFailuresSQL,
			args: capture(func(q *store.Queries, wf pgtype.Timestamptz) {
				_, _ = q.AnalyticsOwnerSupportingFailures(f.ctx, store.AnalyticsOwnerSupportingFailuresParams{Kinds: kinds, UserID: a.User, WindowFrom: wf, Now: spendTS(now)})
			}),
			want: [2][]sfRow{wantOwner(0), wantOwner(1)},
		},
		{
			name: "AnalyticsAllSupportingFailures", sql: store.AnalyticsAllSupportingFailuresSQL,
			args: capture(func(q *store.Queries, wf pgtype.Timestamptz) {
				_, _ = q.AnalyticsAllSupportingFailures(f.ctx, store.AnalyticsAllSupportingFailuresParams{Kinds: kinds, WindowFrom: wf, Now: spendTS(now)})
			}),
			want: [2][]sfRow{wantAll(0), wantAll(1)},
		},
	}

	// force_generic_plan is set on this connection only; nothing below reads the pool.
	conn, err := f.pool.Acquire(f.ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	simple := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(f.ctx, sql, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	simple(`SET plan_cache_mode = force_generic_plan`)
	defer func() {
		_, _ = conn.Exec(context.Background(), `DEALLOCATE ALL`, pgx.QueryExecModeSimpleProtocol)
		_, _ = conn.Exec(context.Background(), `RESET ALL`, pgx.QueryExecModeSimpleProtocol)
	}()

	for _, c := range cases {
		stmt := "sf_gp_" + strings.ToLower(c.name)
		simple("DEALLOCATE ALL")
		simple("PREPARE " + stmt + " AS " + c.sql)
		executes := 0
		for w := range windows {
			label := fmt.Sprintf("%s[window_from=%s]", c.name, map[int]string{0: "NULL", 1: "set"}[w])
			lits := make([]string, len(c.args[w]))
			for i, arg := range c.args[w] {
				lits[i] = sqlLiteral(t, arg)
			}
			exec := fmt.Sprintf("EXECUTE %s(%s)", stmt, strings.Join(lits, ", "))

			// Exact rows.
			rs, err := conn.Query(f.ctx, exec, pgx.QueryExecModeSimpleProtocol)
			if err != nil {
				t.Fatalf("%s: EXECUTE: %v", label, err)
			}
			var got []sfRow
			for rs.Next() {
				var r sfRow
				if err := rs.Scan(&r.Kind, &r.Finished, &r.Failed, &r.Found, &r.FailedAt, &r.RunID, &r.Origin, &r.FailedUserID); err != nil {
					rs.Close()
					t.Fatalf("%s: scan: %v", label, err)
				}
				got = append(got, r)
			}
			rs.Close()
			if err := rs.Err(); err != nil {
				t.Fatalf("%s: rows: %v", label, err)
			}
			executes++
			if len(got) != len(c.want[w]) {
				t.Errorf("%s: %d rows, want %d: %+v", label, len(got), len(c.want[w]), got)
			} else {
				for i := range got {
					if d := sfDiff(got[i], c.want[w][i]); d != "" {
						t.Errorf("%s: row %d (%s): %s", label, i, c.want[w][i].Kind, d)
					}
				}
			}

			// The plan of the same prepared statement, every scan of runs executed at most once.
			var raw []byte
			if err := conn.QueryRow(f.ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+exec, pgx.QueryExecModeSimpleProtocol).Scan(&raw); err != nil {
				t.Fatalf("%s: EXPLAIN EXECUTE: %v", label, err)
			}
			executes++
			var doc []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil || len(doc) != 1 {
				t.Fatalf("%s: decode EXPLAIN JSON (%d docs): %v", label, len(doc), err)
			}
			root := &doc[0].Plan
			offenders, scans := sfScanRuns(root)
			if scans == 0 {
				t.Errorf("%s: no scan of runs in the plan; the loops check is vacuous\n%s", label, renderPlan(root, 0))
			}
			for _, o := range offenders {
				t.Errorf("%s: runs scanned more than once under a generic plan: %s\n%s", label, o, renderPlan(root, 0))
			}
		}
		var generic, custom int64
		if err := conn.QueryRow(f.ctx, `SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE name = $1`, pgx.QueryExecModeSimpleProtocol, stmt).Scan(&generic, &custom); err != nil {
			t.Fatalf("%s: read pg_prepared_statements: %v", c.name, err)
		}
		if generic != int64(executes) || custom != 0 {
			t.Fatalf("%s: generic_plans = %d, custom_plans = %d after %d executions; the runs did not all use the generic plan this test exists to check", c.name, generic, custom, executes)
		}
	}
}
