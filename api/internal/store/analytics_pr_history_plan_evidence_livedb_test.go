//go:build analyticsevidence

package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4892: plan and bare-statement timing of the owner PR outcomes reader on the PR history
// evidence seed (TestAnalyticsPRHistorySeedEvidenceLiveDB in internal/handler, build tag
// analyticsevidence, which writes it). A measurement harness, not a gate: compiled only with
// -tags analyticsevidence, run only with UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1, and it writes
// nothing (the preflight fails, never skips, unless the throwaway marker row and the seed are
// present, and no migration runs).
//
//	cd api && UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_LOG=/abs/log \
//	  go test -tags analyticsevidence -count=1 -v -timeout 30m \
//	  -run '^TestAnalyticsPRHistoryPlanEvidenceLiveDB$' ./internal/store
//
// The statement runs the way a request runs it: inside store.RunAnalyticsSnapshot (REPEATABLE READ
// READ ONLY, statement_timeout 8s, jit off) on a one-connection pool with the planner settings the
// database has, parameters built as the handler builds them (UTC calendar, the request's bounds
// and local day starts, From = the window start). Every line starts with "PRH-PLAN".

const (
	prhevpHeavyRepoPath = "g/evid-prh-heavy"
	prhevpHeavyOwner    = "evid-0001@e2e"
	prhevpNowRFC        = "2026-11-20T12:00:00Z"
	prhevpMarker        = "recovery-reset-v1"
)

// prhevpSampleConfig reads the measured-run count and warm-up count from the UZI_PRH_N and
// UZI_PRH_WARM values: empty means the default (25 and 2), anything else must be a whole number
// with 1 <= n <= 100000 and 0 <= warm <= 100000, so a typo can neither empty the sample (the
// percentile ranks index it) nor run unbounded.
func prhevpSampleConfig(nEnv, warmEnv string) (n, warm int, err error) {
	const limit = 100000
	n, warm = 25, 2
	if nEnv != "" {
		if n, err = strconv.Atoi(nEnv); err != nil {
			return 0, 0, fmt.Errorf("UZI_PRH_N %q: %w", nEnv, err)
		}
	}
	if warmEnv != "" {
		if warm, err = strconv.Atoi(warmEnv); err != nil {
			return 0, 0, fmt.Errorf("UZI_PRH_WARM %q: %w", warmEnv, err)
		}
	}
	if n < 1 || n > limit {
		return 0, 0, fmt.Errorf("UZI_PRH_N = %d, want 1..%d", n, limit)
	}
	if warm < 0 || warm > limit {
		return 0, 0, fmt.Errorf("UZI_PRH_WARM = %d, want 0..%d", warm, limit)
	}
	return n, warm, nil
}

func TestPRHistoryPlanEvidenceSampleConfig(t *testing.T) {
	for _, c := range []struct {
		name, n, warm string
		wantN, wantW  int
		wantErr       bool
	}{
		{"defaults", "", "", 25, 2, false},
		{"n accepted", "3", "", 3, 2, false},
		{"warm zero accepted", "", "0", 25, 0, false},
		{"n zero", "0", "", 0, 0, true},
		{"n negative", "-1", "", 0, 0, true},
		{"n trailing junk", "12abc", "", 0, 0, true},
		{"n too large", "100001", "", 0, 0, true},
		{"n max accepted", "100000", "", 100000, 2, false},
		{"warm overflow", "", strconv.Itoa(math.MaxInt), 0, 0, true},
		{"warm negative", "", "-1", 0, 0, true},
		{"warm junk", "", "x", 0, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, w, err := prhevpSampleConfig(c.n, c.warm)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error: %v", err, c.wantErr)
			}
			if err == nil && (n != c.wantN || w != c.wantW) {
				t.Errorf("got n=%d warm=%d, want %d and %d", n, w, c.wantN, c.wantW)
			}
		})
	}
}

func TestAnalyticsPRHistoryPlanEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_PR_HISTORY_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PR_HISTORY_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	n, warm, cfgErr := prhevpSampleConfig(os.Getenv("UZI_PRH_N"), os.Getenv("UZI_PRH_WARM"))
	if cfgErr != nil {
		t.Fatalf("sample configuration: %v", cfgErr)
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the PR history evidence harness needs the retained throwaway database")
	}
	ctx := context.Background()

	var logFile *os.File
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		var err error
		logFile, err = os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = logFile.Close() })
	}
	logf := func(format string, a ...any) {
		line := "PRH-PLAN " + fmt.Sprintf(format, a...)
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
		fmt.Println(line)
	}

	// Preflight on a plain connection, before the pool exists.
	pre, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("preflight connect: %v", err)
	}
	var markers []string
	mrows, err := pre.Query(ctx, `SELECT marker FROM uzi_test_harness.database_marker`)
	if err != nil {
		t.Fatalf("refusing to run: uzi_test_harness.database_marker unreadable: %v; initialise a throwaway database with e2e/test-database-marker.sql", err)
	}
	for mrows.Next() {
		var m string
		if err := mrows.Scan(&m); err != nil {
			t.Fatalf("marker scan: %v", err)
		}
		markers = append(markers, m)
	}
	mrows.Close()
	if len(markers) != 1 || markers[0] != prhevpMarker {
		t.Fatalf("refusing to run: throwaway marker rows %q, want exactly [%q]", markers, prhevpMarker)
	}
	var runs, heads int64
	var owner uuid.UUID
	if err := pre.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs), (SELECT count(*) FROM pr_history_heads)`).Scan(&runs, &heads); err != nil {
		t.Fatalf("preflight counts: %v", err)
	}
	if runs < 100000 || heads < 20000 {
		t.Fatalf("the seeds are absent (runs=%d heads=%d); run the store seed and TestAnalyticsPRHistorySeedEvidenceLiveDB first", runs, heads)
	}
	if err := pre.QueryRow(ctx, `SELECT fc.user_id FROM repos rp JOIN forge_connections fc ON fc.id = rp.connection_id WHERE rp.path_with_namespace = $1`,
		prhevpHeavyRepoPath).Scan(&owner); err != nil {
		t.Fatalf("the heavy repo %s is absent: %v", prhevpHeavyRepoPath, err)
	}
	var email string
	if err := pre.QueryRow(ctx, `SELECT email FROM users WHERE id = $1`, owner).Scan(&email); err != nil || email != prhevpHeavyOwner {
		t.Fatalf("heavy repo owner = %q (err %v), want %s", email, err, prhevpHeavyOwner)
	}
	var ownerRuns, ownerRepos int64
	if err := pre.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs WHERE user_id = $1),
	    (SELECT count(*) FROM repos rp JOIN forge_connections fc ON fc.id = rp.connection_id WHERE fc.user_id = $1)`, owner).Scan(&ownerRuns, &ownerRepos); err != nil {
		t.Fatalf("owner run and repo counts: %v", err)
	}
	_ = pre.Close(ctx)

	// One connection, so the cached prepared statement is the only one pg_prepared_statements shows.
	pool, err := store.OpenPool(ctx, dsn, func(c *pgxpool.Config) { c.MaxConns = 1 })
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)

	now, err := time.Parse(time.RFC3339, prhevpNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	var settings string
	if err := pool.QueryRow(ctx, `SELECT format('server=%s enable_seqscan=%s enable_indexscan=%s enable_bitmapscan=%s random_page_cost=%s work_mem=%s jit=%s plan_cache_mode=%s',
	    current_setting('server_version'), current_setting('enable_seqscan'), current_setting('enable_indexscan'), current_setting('enable_bitmapscan'),
	    current_setting('random_page_cost'), current_setting('work_mem'), current_setting('jit'), current_setting('plan_cache_mode'))`).Scan(&settings); err != nil {
		t.Fatalf("settings: %v", err)
	}
	logf("settings %s (the snapshot sets jit=off and statement_timeout=8s locally); owner=%s runs=%d heads=%d", settings, owner, runs, heads)

	for _, win := range []analytics.Window{analytics.Window7d, analytics.Window30d, analytics.Window90d} {
		b, err := analytics.ComputeBounds(now, time.UTC, win, nil)
		if err != nil {
			t.Fatalf("bounds %s: %v", win, err)
		}
		days, err := analytics.LocalDayStarts(b, time.UTC)
		if err != nil {
			t.Fatalf("day starts %s: %v", win, err)
		}
		ts := func(in []time.Time) []pgtype.Timestamptz {
			out := make([]pgtype.Timestamptz, len(in))
			for i, v := range in {
				out[i] = pgtype.Timestamptz{Time: v, Valid: true}
			}
			return out
		}
		params := store.AnalyticsOwnerPROutcomesParams{
			DayStarts: ts(days), BucketStarts: ts(b.BucketStarts), BucketEnds: ts(b.BucketEnds),
			UserID: owner, Kinds: runkind.All(), DeliveryKinds: runkind.Delivery(),
			From: pgtype.Timestamptz{Time: b.From, Valid: true},
			// The measured statement is the one Quality and Flow run (with the run end).
			WithRunEnd: true,
		}
		// The generated statement's parameter order (see AnalyticsOwnerPROutcomes).
		argsOf := func(p store.AnalyticsOwnerPROutcomesParams) []any {
			return []any{p.DayStarts, p.BucketStarts, p.BucketEnds, p.UserID, p.RepoID, p.Harness,
				p.Kinds, p.DeliveryKinds, p.From, p.WithRunEnd}
		}
		args := argsOf(params)

		// EXPLAIN (ANALYZE) with the planner's default choices.
		var raw []byte
		err = store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			gaugeErr, err := s.Savepoint(ctx, func(ctx context.Context, _ *store.Queries, db store.DBTX) error {
				return db.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+store.AnalyticsOwnerPROutcomesSQL, args...).Scan(&raw)
			})
			if gaugeErr != nil {
				return gaugeErr
			}
			return err
		})
		if err != nil {
			t.Fatalf("EXPLAIN %s: %v", win, err)
		}
		root := proParse(t, "owner "+string(win), raw)
		var top []struct {
			Planning  float64 `json:"Planning Time"`
			Execution float64 `json:"Execution Time"`
		}
		if err := json.Unmarshal(raw, &top); err != nil || len(top) != 1 {
			t.Fatalf("EXPLAIN timing decode: %v", err)
		}
		// The owner statement must read runs bounded by the owner: every runs scan goes through
		// idx_runs_user, or through idx_runs_repo probed at most once per repo on the owner's
		// connections (so the repo loop is driven by the owner's connection, not by every repo), and
		// the rows examined on runs across all loops, including rows removed by filter or recheck,
		// stay within the owner's run count. That count is the budget of THIS evidence fixture, the
		// one the 2026-12-01 maintainer decision records in prds/done/4892-analytics-pr-history-read.md,
		// not a general bound. The scoping predicates themselves are pinned by
		// TestAnalyticsPROutcomesStatementsDoNotDrift.
		runsNodes := proRelationNodes(root, "runs", nil)
		var scans []string
		bounded := len(runsNodes) > 0
		var repoLoops float64
		for _, rn := range runsNodes {
			idx := proAccessIndex(rn)
			scans = append(scans, fmt.Sprintf("%s(%s) rows=%.0f loops=%.0f removed=%.0f", rn.NodeType, idx, rn.ActualRows, rn.ActualLoops, rn.RowsRemovedByFilter+rn.RowsRemovedByRecheck))
			switch idx {
			case "idx_runs_user":
			case "idx_runs_repo":
				repoLoops += rn.ActualLoops
			default:
				bounded = false
			}
		}
		examinedLo, examinedHi, _ := proRowsRange(runsNodes)
		logf("explain window=%s planning_ms=%.1f execution_ms=%.1f runs_scans=%v runs_rows_examined=%d..%d owner_runs=%d idx_runs_repo_loops=%.0f owner_repos=%d",
			win, top[0].Planning, top[0].Execution, scans, examinedLo, examinedHi, ownerRuns, repoLoops, ownerRepos)
		logf("explain window=%s plan:\n%s", win, proRender(root, 0))
		if !bounded {
			t.Errorf("window %s: the owner statement reads runs other than through idx_runs_user or idx_runs_repo; runs scans: %v (full plan in the PRH-PLAN explain line above)", win, scans)
		}
		if repoLoops > float64(ownerRepos) {
			t.Errorf("window %s: idx_runs_repo probed %.0f times, want at most once per repo on the owner's connections (%d)", win, repoLoops, ownerRepos)
		}
		proCheckRowsBudget(ctx, t, pool, "window "+string(win), root, runsNodes, ownerRuns, "the owner's run count")

		// The bare statement, 2 warm-up and n measured executions, each in its own snapshot.
		bare := func(label string, p store.AnalyticsOwnerPROutcomesParams) {
			durs := make([]time.Duration, 0, n)
			for i := 0; i < warm+n; i++ {
				var el time.Duration
				err := store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
					start := time.Now()
					doc, err := s.Q.AnalyticsOwnerPROutcomes(ctx, p)
					el = time.Since(start)
					if err != nil {
						return err
					}
					if _, err := store.DecodeAnalyticsPROutcomesDoc(doc); err != nil {
						return err
					}
					return nil
				})
				if err != nil {
					t.Fatalf("window %s %s execution %d: %v", win, label, i, err)
				}
				if i >= warm {
					durs = append(durs, el)
				}
			}
			sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
			rank := func(p float64) time.Duration { return durs[max(int(math.Ceil(p*float64(len(durs))))-1, 0)] }
			ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
			logf("%s window=%s n=%d p50_ms=%.1f p95_ms=%.1f max_ms=%.1f", label, win, len(durs), ms(rank(0.5)), ms(rank(0.95)), ms(durs[len(durs)-1]))
		}
		bare("bare", params)

		// The same statement as Spend runs it (with_run_end false): one EXPLAIN and one bare timing,
		// logged only. Spend never reads the run end, so nothing here is asserted.
		spend := params
		spend.WithRunEnd = false
		var spendRaw []byte
		err = store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			gaugeErr, err := s.Savepoint(ctx, func(ctx context.Context, _ *store.Queries, db store.DBTX) error {
				return db.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+store.AnalyticsOwnerPROutcomesSQL, argsOf(spend)...).Scan(&spendRaw)
			})
			if gaugeErr != nil {
				return gaugeErr
			}
			return err
		})
		if err != nil {
			t.Fatalf("EXPLAIN %s without the run end: %v", win, err)
		}
		var spendTop []struct {
			Planning  float64 `json:"Planning Time"`
			Execution float64 `json:"Execution Time"`
		}
		if err := json.Unmarshal(spendRaw, &spendTop); err != nil || len(spendTop) != 1 {
			t.Fatalf("EXPLAIN timing decode without the run end: %v", err)
		}
		logf("explain-spend window=%s planning_ms=%.1f execution_ms=%.1f", win, spendTop[0].Planning, spendTop[0].Execution)
		bare("bare-spend", spend)

		// Observation only: how PostgreSQL has planned the cached prepared statement so far.
		var generic, custom int64
		var name string
		if err := pool.QueryRow(ctx, `SELECT name, generic_plans, custom_plans FROM pg_prepared_statements
		  WHERE statement LIKE '%-- owner-only%' AND statement NOT LIKE 'EXPLAIN%' ORDER BY length(statement) DESC LIMIT 1`).Scan(&name, &generic, &custom); err != nil {
			logf("prepared window=%s no cached statement visible: %v", win, err)
		} else {
			logf("prepared window=%s stmt=%.24s generic_plans=%d custom_plans=%d (cumulative over the executions of every window so far; observation only)", win, name, generic, custom)
		}
	}
}
