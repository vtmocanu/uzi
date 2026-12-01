//go:build analyticsevidence

package store_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// Issue #4894 (m1): the measurement spike of the recorded provider usage-limit history on the Capacity
// route ("provider headroom"): does the planned read (the statements AnalyticsOwner/AllAnthropicHeadroom
// and AnalyticsOwner/AllCodexHeadroom, run next to the route's other statements) stay within the PRD
// bound of a 4 second p95 on the typical evidence seed. A measurement harness, not a gate: compiled
// only with -tags analyticsevidence and run only with UZI_CAPACITY_HEADROOM_EVIDENCE=1, against an
// OWNED throwaway database (it truncates and reseeds anthropic_usage_samples and
// codex_usage_samples, rewrites the harness-labelled user_secrets and codex_provider_account rows, and
// creates and drops headroom_ev_maxrow). M1 forbids handler, DTO and web code, so the harness does the
// route's database work itself and the response size is an estimate from a test-local prototype.
//
// Order of the three harnesses, each against the same database, one named package per go test command
// (go test -p 1):
//
//  1. the store evidence seed, which creates the runs, users evid-0001@e2e .. evid-0200@e2e and the
//     calendar the handlers read (keep it; every later step reads it):
//     cd api && UZI_ANALYTICS_PLAN_EVIDENCE=1 UZI_EVIDENCE_KEEP=1 UZI_EVIDENCE_SPEND=0 \
//     UZI_EVIDENCE_RELIABILITY=0 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_RUN_MARKER=... \
//     UZI_EVIDENCE_LOG=/abs/store.log go test -tags analyticsevidence -count=1 -v -p 1 \
//     -timeout 120m -run 'TestAnalyticsPlanEvidenceLiveDB$' ./internal/store
//  2. the handler slots evidence harness (#4893), which seeds worker_capacity_samples and gives the
//     baseline route p95 the combined estimate is compared with:
//     cd api && UZI_CAPACITY_SLOTS_EVIDENCE=1 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_RUN_MARKER=... \
//     UZI_EVIDENCE_LOG=/abs/slots.log go test -tags analyticsevidence -count=1 -v -p 1 \
//     -timeout 120m -run 'TestAnalyticsCapacitySlotsEvidenceLiveDB$' ./internal/handler
//  3. this harness:
//     cd api && UZI_CAPACITY_HEADROOM_EVIDENCE=1 UZI_TEST_DATABASE_URL=... UZI_EVIDENCE_RUN_MARKER=... \
//     UZI_EVIDENCE_LOG=/abs/headroom.log go test -tags analyticsevidence -count=1 -v -p 1 \
//     -timeout 240m -run 'TestAnalyticsCapacityHeadroomEvidenceLiveDB$' ./internal/store
//
// Environment:
//
//	UZI_CAPACITY_HEADROOM_EVIDENCE=1      required, else the test skips
//	UZI_TEST_DATABASE_URL                 the owned throwaway database (derive it from docker port)
//	UZI_EVIDENCE_RUN_MARKER               REQUIRED, unconditionally: uzi_test_harness.run_marker must hold
//	                                      exactly this one row (pmCheckMarker; the fixed marker
//	                                      recovery-reset-v1 is checked first). No marker, no run.
//	UZI_EVIDENCE_LOG                      absolute path of the log, appended; every line starts with
//	                                      HEADROOM-EVIDENCE
//	UZI_EVIDENCE_RUNS                     timed runs per case after one warm-up (default 20)
//	UZI_HEADROOM_EVIDENCE_SCALE           multiplies the days of every identity (default 1, never below one
//	                                      day); anything but 1 is a SMOKE run: the seed-size checks relax,
//	                                      the band check is reported not enforced, the verdict says SMOKE
//	UZI_HEADROOM_EVIDENCE_RESEED          unset: reuse when both tables hold exactly the planned rows and the
//	                                      newest sample is the pinned clock minus five minutes, else
//	                                      truncate both and reseed; 0: always reuse (must not be empty);
//	                                      1: always reseed
//	UZI_HEADROOM_EVIDENCE_PHASE_B=1       after every gated measurement: P8 and the largest admissible row
//	                                      (informational). P8 rows stay in the tables, so the next run
//	                                      reseeds; seed again before any further gated run.
//
// What it does, in order:
//
//  1. Preflight, before any write: the fixed marker and the run marker; the store evidence seed (at
//     least 100000 runs, users evid-0001@e2e .. evid-0051@e2e); the #4893 worker slot seed
//     (worker_capacity_samples holds exactly the full 14,011,200 rows, its count is logged). A scaled (smoke) run may relax the seed
//     sizes; its verdict is then SMOKE, never PASS.
//  2. Phase A seed (idempotent): 200 Claude and 200 Codex identities x 90 days, four of each for each of
//     evid-0002@e2e .. evid-0051@e2e, plus P4 = evid-0001@e2e with 2 Claude and 2 Codex identities x
//     365 days, so each provider has 202 identities and the 200 cap binds. Samples sit on the five-minute
//     grid (date_bin origin 2000-01-01Z) counting back from the pinned clock 2026-11-20T12:00:00Z
//     (the store seed's evNowRFC, equal to the handler harnesses' pcNowRFC), all strictly before it, and
//     are inserted time-major (ORDER BY bucket_start, user_id, identity), one day per statement, which is
//     how the sampler grows the tables. Every value is simple integer arithmetic on (identity index n,
//     grid index k) that this file replicates in Go (hevClaudeFive ..., hevCodexP ...), never a hash or
//     random(), so the expected statement results are computed in Go. Claude: five_hour_pct NULL on 5% of
//     the grid, seven_day_pct always set. Codex: two buckets ("codex" and "codex_bengalfox"), each with
//     s1 (18000 s) and s2 (604800 s) window objects {p,w,r,rd} in the stored projection shape, p null on
//     5% of the windows, rd true on 10%, and exactly one identity (n=1, a user of the owner cases) whose
//     s2 of the second bucket has a null w on every 50th grid point (a fifth window key). user_secrets
//     (anthropic_token), codex_provider_account and codex_credential_state (linked) with a
//     user_secrets codex_auth alias are created for most identities; a documented subset is left
//     without a row: Claude n%10 = 9 (deleted) and n%10 = 5 (disabled); Codex n%10 = 9 (no account), n%13 =
//     4 (account without alias) and n%10 = 5 (disabled alias). Then VACUUM (ANALYZE) both tables; the sizes
//     (heap, primary key, each bucket_start index) are logged with the shared_buffers fit and the
//     visibility-map caveat.
//  3. Representativeness preflight, which gates every timing: (heap + primary key) / rows from
//     pg_relation_size (main fork) must lie within +-15% of the docs/provider-usage-history.md "Growth"
//     reference, 218 B Claude and 666 B Codex, plus exact shape checks (row counts, identity counts, null
//     fractions of five_hour_pct, p and w, the rd fraction, value sums, jsonb_array_length of every Codex
//     row, the average pg_column_size(buckets) against the generator's own sample) against the figures
//     Go computes from the plan. pgstatindex(...).avg_leaf_density of both primary keys is recorded. On
//     any failure the test fails before any timing and logs the figures.
//  4. P4 calendar preflight: P4's window=all `from` (history start statement, analytics.ComputeBounds,
//     UTC, as capacityHistory does) is at or before its first seeded sample.
//  5. Gated timing: the owner is evid-0002@e2e for 7d, 30d and 90d (4 + 4 identities); P4 = evid-0001@e2e
//     for window=all (2 + 2 identities x 365 days); the admin all-users case runs 7d, 30d and 90d (202 + 202
//     identities, 200 kept). Per case one warm-up and UZI_EVIDENCE_RUNS timed runs. A run is ONE
//     store.RunAnalyticsSnapshot doing the route's database work in route order: the user check (owner
//     cases), the history-start statement, the bounds, AnalyticsOwner/AllCapacity, the slots statement under
//     its own ForceCustomPlans and restore, both headroom statements under ONE ForceCustomPlans and
//     restore, then each gauge statement (AnalyticsOwner/AllAnthropicGauges, ...CodexGauges) in its own
//     Savepoint. All rows are scanned into Go; mapping, JSON encoding and HTTP are not measured, so the
//     total is a "combined estimate". Reported per case: n, median, p95 (nearest rank; the median is the
//     lower of the two middle values for an even n), max, and the same per step. Verdicts: PASS (p95 at
//     most 4 s), MISS, FAIL (workload check) or SMOKE.
//     Workload check on EVERY run, warm-up included: the decoded headroom rows are compared with the Go
//     expectation of the case (hevCheckClaude, hevCheckCodex): the identity set and order ((user_id,
//     identity), 200 kept, truncated), per identity and bucket the samples, non-null counts, maxima and
//     rd flags, Codex window keys, window_rank and window_total, history_start and
//     outside_calendar_samples. Any mismatch fails the test, so a statement that counts samples but
//     skips the aggregation can never produce a timing.
//     Encoded size (PROTOTYPE ESTIMATE): the expected values are turned into the planned DTO JSON shape and
//     capped at 1,048,576 bytes by encoding, evicting identities from the end of the combined order (every
//     Claude identity, then every Codex identity) and re-encoding; pre-eviction bytes, post-eviction
//     bytes, the retained prefix and size_truncated are logged.
//     EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) of both headroom statements per case, with the same
//     parameters under force_custom_plan and jit off: node summary, shared hit/read, temp read/written,
//     external sorts, workers.
//  6. Stored estimate input: the two all-users window=all headroom statements, each timed twice, on a
//     stored-build snapshot (precompute session, 10 minute statement timeout), with the workload check on
//     both reads. The tester adds the first figures to a separately measured current stored pass.
//  7. Diagnostics, reported and never gating: the admin 90d combined run with max_parallel_workers_per_gather
//     = 0, and four concurrent admin 90d combined runs (each duration against the 8 s deadline).
//  8. Phase B (only with UZI_HEADROOM_EVIDENCE_PHASE_B=1, informational, after everything gated): P8, four
//     Claude and four Codex identities x 365 days on evid-0052@e2e, timed at window=all; then the largest
//     admissible Codex row: headroom_ev_maxrow (LIKE codex_usage_samples INCLUDING ALL), 10,000 rows with
//     17 buckets, both windows and the longest ids that keep octet_length(buckets::text) <= 4096, with
//     the text length, average pg_column_size, (heap + primary key) / rows against 2,128 B and the
//     compression state; the table is dropped. Then the 90 day read of those rows: the same 10,000 rows
//     (100 fresh accounts x 100 grid points) are inserted into codex_usage_samples for evid-0053@e2e (no
//     gated case, nor P8, uses it), the OWNER Codex headroom statement is timed on one warm-up and three
//     runs (PHASE-B MAXROW-READ: n, median, max), and the rows are deleted by that user and those
//     accounts; the table count must return to its pre-insert value (logged as restored=true).
//  9. Verdict: PASS only when the run is a full one (scale 1, at least 20 runs, both tables holding exactly
//     the planned rows, the full store and slot seeds), both preflights pass (a failed one ends the test
//     before any verdict), every gated combined p95 is at most 4 s, no run timed out, and every workload
//     check, the stored-estimate one included, completed and passed; MISS otherwise (the test fails). The
//     VERDICT line is computed from every gated outcome and t.Failed(), so it prints PASS-LIVE (with
//     stored_gate=pending: the 5 minute stored gate is not part of it) only when the
//     test passes, and it carries timeouts, workload_not_checked, stored_estimate_failed and info_errors.
//     A timed-out case prints n/a statistics and workload=not_checked. EXPLAIN and Phase B problems are
//     informational: logged as INFO-ERROR lines and counted in info_errors, they do not fail the test or
//     change the verdict. The five minute gate on
//     the stored pass is computed by the lead from the STORED-ESTIMATE lines and a separate current
//     stored pass.
//
// Expected duration on a full run (indications, not measured): the Phase A seed takes tens of minutes
// (about 10.8 million rows, mostly Codex jsonb), the preflight scans a few minutes, the Go expectations
// seconds per case, each gated case up to a few minutes (21 runs of a few seconds), Phase B tens of
// minutes. Disk: about 5 GB of data plus indexes and WAL for the seed; the tester checks free space before
// each phase. Reuse of the seed (no reseed) skips the longest step.
const (
	hevNowRFC = evNowRFC // the store evidence seed's pinned clock

	hevChunkDays = 1 // one INSERT statement per this many days of grid points
)

type hevEnv struct {
	DSN, RunMarker, LogPath string
	Runs                    int
	Scale                   float64
	Reseed                  string
	PhaseB                  bool
}

func hevReadEnv(t *testing.T) hevEnv {
	t.Helper()
	e := hevEnv{
		DSN: os.Getenv("UZI_TEST_DATABASE_URL"), RunMarker: os.Getenv("UZI_EVIDENCE_RUN_MARKER"), LogPath: os.Getenv("UZI_EVIDENCE_LOG"),
		Runs: evEnvInt("UZI_EVIDENCE_RUNS", hevMinRuns), Scale: 1, Reseed: os.Getenv("UZI_HEADROOM_EVIDENCE_RESEED"),
		PhaseB: os.Getenv("UZI_HEADROOM_EVIDENCE_PHASE_B") == "1",
	}
	if e.DSN == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the headroom evidence harness needs the owned throwaway database")
	}
	if e.RunMarker == "" {
		t.Fatal("UZI_EVIDENCE_RUN_MARKER is required: this harness refuses to touch a database that does not carry this run's uzi_test_harness.run_marker row")
	}
	if e.LogPath != "" && !filepath.IsAbs(e.LogPath) {
		t.Fatalf("UZI_EVIDENCE_LOG = %q, want an absolute path", e.LogPath)
	}
	if e.Runs < 1 {
		t.Fatalf("UZI_EVIDENCE_RUNS = %d, want at least 1", e.Runs)
	}
	if v := os.Getenv("UZI_HEADROOM_EVIDENCE_SCALE"); v != "" {
		if _, err := fmt.Sscanf(v, "%g", &e.Scale); err != nil || e.Scale <= 0 || math.IsNaN(e.Scale) || math.IsInf(e.Scale, 0) {
			t.Fatalf("UZI_HEADROOM_EVIDENCE_SCALE = %q, want a positive number", v)
		}
	}
	switch e.Reseed {
	case "", "0", "1":
	default:
		t.Fatalf("UZI_HEADROOM_EVIDENCE_RESEED = %q, want unset, 0 or 1", e.Reseed)
	}
	return e
}

type hevLog struct {
	t    *testing.T
	f    *os.File
	m    sync.Mutex
	info int // informational errors (EXPLAIN, Phase B): reported, never failing the test
}

func newHevLog(t *testing.T, path string) *hevLog {
	t.Helper()
	l := &hevLog{t: t}
	if path != "" {
		f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		l.f = f
	}
	return l
}

func (l *hevLog) logf(format string, a ...any) {
	line := hevPrefix + fmt.Sprintf(format, a...)
	l.m.Lock()
	defer l.m.Unlock()
	if l.f != nil {
		_, _ = l.f.WriteString(line + "\n")
	}
	l.t.Log(line)
}

// infof records an informational error: it is logged as an INFO-ERROR line and counted into the
// VERDICT line, and does not fail the test (the step is not part of the gated verdict).
func (l *hevLog) infof(format string, a ...any) {
	l.m.Lock()
	l.info++
	l.m.Unlock()
	l.logf("INFO-ERROR "+format, a...)
}

func (l *hevLog) infoErrors() int {
	l.m.Lock()
	defer l.m.Unlock()
	return l.info
}

func hevDays(base int, scale float64) int { return max(1, int(math.Round(float64(base)*scale))) }

func hevTS(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func hevTSList(ts []time.Time) []pgtype.Timestamptz {
	out := make([]pgtype.Timestamptz, len(ts))
	for i, t := range ts {
		out[i] = hevTS(t)
	}
	return out
}

func hevExec(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("exec %.120q: %w", sql, err)
	}
	return nil
}

// ---- preflight ------------------------------------------------------------------------------------

type hevPre struct {
	Users       map[string]uuid.UUID
	SeedRuns    int64
	SlotSamples int64
	Strict      bool // the full store seed and exactly the full #4893 slot seed (hevSeedStrict)
}

// hevPreflight runs on a plain connection before anything is written (before migration, truncate or
// seed). It fails, never skips.
func hevPreflight(ctx context.Context, t *testing.T, env hevEnv) hevPre {
	t.Helper()
	c, err := pgx.Connect(ctx, env.DSN)
	if err != nil {
		t.Fatalf("preflight connect: %v", err)
	}
	defer func() { _ = c.Close(ctx) }()
	if err := pmCheckMarker(ctx, c); err != nil {
		t.Fatalf("refusing to run: %v; initialise an owned throwaway database with e2e/test-database-marker.sql and a run marker", err)
	}
	pre := hevPre{Users: map[string]uuid.UUID{}}
	if err := c.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&pre.SeedRuns); err != nil {
		t.Fatalf("preflight: count runs (is the database migrated? the store evidence seed migrates it): %v", err)
	}
	emails := []string{hevTopEmail, hevP8Email}
	for i := range hevFleetUsers {
		emails = append(emails, hevEmailOfFleet(i))
	}
	rows, err := c.Query(ctx, `SELECT email, id FROM users WHERE email = ANY($1)`, emails)
	if err != nil {
		t.Fatalf("preflight: users: %v", err)
	}
	for rows.Next() {
		var email string
		var id uuid.UUID
		if err := rows.Scan(&email, &id); err != nil {
			t.Fatalf("preflight: scan user: %v", err)
		}
		pre.Users[email] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("preflight: users: %v", err)
	}
	var missing []string
	for _, e := range emails[:1] {
		if _, ok := pre.Users[e]; !ok {
			missing = append(missing, e)
		}
	}
	for i := range hevFleetUsers {
		if _, ok := pre.Users[hevEmailOfFleet(i)]; !ok {
			missing = append(missing, hevEmailOfFleet(i))
		}
	}
	if len(missing) > 0 {
		t.Fatalf("the store evidence seed is absent: users %v are missing; run the store harness first with UZI_EVIDENCE_KEEP=1", missing)
	}
	if err := c.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples`).Scan(&pre.SlotSamples); err != nil {
		t.Fatalf("preflight: count worker_capacity_samples: %v", err)
	}
	pre.Strict = hevSeedStrict(pre.SeedRuns, pre.SlotSamples)
	if env.Scale == 1 && !pre.Strict {
		t.Fatalf("the seeds are absent or partial: runs=%d (need >= %d, the store evidence seed) worker_capacity_samples=%d (need exactly %d, the full #4893 slots harness seed); a scaled run (UZI_HEADROOM_EVIDENCE_SCALE < 1) relaxes this and is a SMOKE run",
			pre.SeedRuns, hevSeedMinRuns, pre.SlotSamples, int64(hevSlotSeedRows))
	}
	if pre.SeedRuns == 0 {
		t.Fatal("the store evidence seed has no runs: the history-start statement would have nothing to anchor the calendar on")
	}
	return pre
}

// ---- seed ---------------------------------------------------------------------------------------

type hevCounts struct{ Claude, Codex int64 }

func hevCountRows(ctx context.Context, pool *pgxpool.Pool) (hevCounts, error) {
	var c hevCounts
	err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM anthropic_usage_samples), (SELECT count(*) FROM codex_usage_samples)`).Scan(&c.Claude, &c.Codex)
	return c, err
}

// hevSeedProvider inserts ids' samples, oldest grid points first, one bounded statement per
// hevChunkDays days; inside a statement the rows are ordered (bucket_start, user_id, identity).
func hevSeedProvider(ctx context.Context, pool *pgxpool.Pool, provider string, ids []hevIdent, now time.Time, log *hevLog) (int64, error) {
	sql := hevClaudeInsertSQL
	if provider == "codex" {
		sql = hevCodexInsertSQL()
	}
	n := len(ids)
	idArr, userArr := make([]string, n), make([]string, n)
	ns, pts := make([]int32, n), make([]int32, n)
	maxPts := 0
	for i, id := range ids {
		idArr[i], userArr[i], ns[i], pts[i] = id.ID.String(), id.User.String(), int32(id.N), int32(id.Points) //nolint:gosec // G115: a few hundred, and days x 288
		maxPts = max(maxPts, id.Points)
	}
	chunk := hevChunkDays * hevGridPerDay
	start := time.Now()
	var rows int64
	statements := 0
	for hi := maxPts; hi >= 1; hi -= chunk {
		lo := max(1, hi-chunk+1)
		got, err := hevSeedChunk(ctx, pool, sql, idArr, userArr, ns, pts, now, int32(lo), int32(hi))
		if err != nil {
			return rows, fmt.Errorf("seed %s grid points %d..%d: %w", provider, lo, hi, err)
		}
		rows += got
		statements++
		if statements%20 == 0 {
			log.logf("SEED %s progress statements=%d rows=%d elapsed=%s", provider, statements, rows, time.Since(start).Round(time.Second))
		}
	}
	log.logf("SEED %s inserted rows=%d statements=%d wall=%s", provider, rows, statements, time.Since(start).Round(time.Second))
	return rows, nil
}

func hevSeedChunk(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) (int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, set := range []string{`SET LOCAL work_mem = '256MB'`, `SET LOCAL statement_timeout = 0`, `SET LOCAL jit = off`} {
		if _, err := tx.Exec(ctx, set); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), tx.Commit(ctx)
}

// hevNewest returns the newest bucket_start of a sample table, or the zero time for an empty one.
func hevNewest(ctx context.Context, pool *pgxpool.Pool, table string) (time.Time, error) {
	var newest pgtype.Timestamptz
	if err := pool.QueryRow(ctx, "SELECT max(bucket_start) FROM "+table).Scan(&newest); err != nil {
		return time.Time{}, err
	}
	if !newest.Valid {
		return time.Time{}, nil
	}
	return newest.Time, nil
}

// hevEnsureSeed reuses or builds the Phase A seed per UZI_HEADROOM_EVIDENCE_RESEED. A seed it builds is
// followed by VACUUM (ANALYZE) of both tables.
func hevEnsureSeed(ctx context.Context, pool *pgxpool.Pool, env hevEnv, claude, codex []hevIdent, now time.Time, log *hevLog) (reseeded bool, err error) {
	have, err := hevCountRows(ctx, pool)
	if err != nil {
		return false, fmt.Errorf("count samples: %w", err)
	}
	want := hevCounts{hevPlanRows(claude), hevPlanRows(codex)}
	wantNewest := now.Add(-hevStep)
	switch {
	case env.Reseed == "0":
		if have.Claude == 0 || have.Codex == 0 {
			return false, errors.New("UZI_HEADROOM_EVIDENCE_RESEED=0 but a sample table is empty")
		}
		log.logf("SEED reused claude_rows=%d codex_rows=%d (RESEED=0; not compared with the plan's %d and %d)", have.Claude, have.Codex, want.Claude, want.Codex)
		return false, nil
	case env.Reseed != "1" && have == want:
		a, aerr := hevNewest(ctx, pool, "anthropic_usage_samples")
		c, cerr := hevNewest(ctx, pool, "codex_usage_samples")
		if aerr != nil || cerr != nil {
			return false, fmt.Errorf("newest sample: %v %v", aerr, cerr)
		}
		if a.Equal(wantNewest) && c.Equal(wantNewest) {
			log.logf("SEED reused claude_rows=%d codex_rows=%d newest_sample=%s", have.Claude, have.Codex, a.UTC().Format(time.RFC3339))
			return false, nil
		}
		log.logf("SEED row counts match but the newest samples %s / %s are not %s; reseeding", a.UTC().Format(time.RFC3339), c.UTC().Format(time.RFC3339), wantNewest.Format(time.RFC3339))
	}
	log.logf("SEED building claude_rows=%d codex_rows=%d (existing %d / %d) claude_identities=%d codex_identities=%d chunk_days=%d",
		want.Claude, want.Codex, have.Claude, have.Codex, len(claude), len(codex), hevChunkDays)
	if err := hevExec(ctx, pool, `TRUNCATE anthropic_usage_samples, codex_usage_samples`); err != nil {
		return false, err
	}
	for _, p := range []struct {
		name string
		ids  []hevIdent
		want int64
	}{{"claude", claude, want.Claude}, {"codex", codex, want.Codex}} {
		got, err := hevSeedProvider(ctx, pool, p.name, p.ids, now, log)
		if err != nil {
			return true, err
		}
		if got != p.want {
			return true, fmt.Errorf("seed inserted %d %s rows, want %d", got, p.name, p.want)
		}
	}
	start := time.Now()
	for _, tbl := range []string{"anthropic_usage_samples", "codex_usage_samples"} {
		if err := hevExec(ctx, pool, `VACUUM (ANALYZE) `+tbl); err != nil {
			return true, err
		}
	}
	log.logf("SEED vacuum_analyze wall=%s", time.Since(start).Round(time.Millisecond))
	return true, nil
}

// hevEnsureMetadata (re)creates the labels and aliases of the plan's identities: the harness-labelled
// user_secrets, codex_provider_account and codex_credential_state rows. It is idempotent and only ever
// deletes rows whose label or provider_user_id starts with "hev-".
func hevEnsureMetadata(ctx context.Context, pool *pgxpool.Pool, clearAll bool, ids ...[]hevIdent) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// The harness's own rows go first, so a changed plan never leaves stale aliases behind: every hev-
	// row for the Phase A plan, only the given identities' rows for Phase B.
	var own []string
	for _, set := range ids {
		for _, id := range set {
			own = append(own, id.ID.String(), id.SecretID.String())
		}
	}
	clearStmts := []string{
		`DELETE FROM codex_credential_state WHERE user_secret_id IN (SELECT id FROM user_secrets WHERE label LIKE 'hev-%' AND ($1 OR id = ANY($2::uuid[])))`,
		`DELETE FROM user_secrets WHERE label LIKE 'hev-%' AND ($1 OR id = ANY($2::uuid[]))`,
		`DELETE FROM codex_provider_account WHERE provider_user_id LIKE 'hev-%' AND ($1 OR id = ANY($2::uuid[]))`,
	}
	for _, s := range clearStmts {
		if _, err := tx.Exec(ctx, s, clearAll, own); err != nil {
			return fmt.Errorf("clear %.60q: %w", s, err)
		}
	}
	var cID, cUser, cLabel []string
	var cDef, cDis []bool
	var aID, aUser []string
	var sID, sUser, sLabel, sAcct []string
	var sDef, sDis []bool
	for _, set := range ids {
		for _, id := range set {
			if id.Provider == "claude" {
				if id.Label == nil {
					continue
				}
				cID, cUser, cLabel = append(cID, id.ID.String()), append(cUser, id.User.String()), append(cLabel, *id.Label)
				cDef, cDis = append(cDef, id.IsDefault), append(cDis, id.Disabled)
				continue
			}
			if id.Deleted {
				continue
			}
			aID, aUser = append(aID, id.ID.String()), append(aUser, id.User.String())
			if len(id.Aliases) > 0 {
				sID, sUser, sLabel, sAcct = append(sID, id.SecretID.String()), append(sUser, id.User.String()), append(sLabel, id.Aliases[0]), append(sAcct, id.ID.String())
				sDef, sDis = append(sDef, id.IsDefault), append(sDis, id.AliasDisabled[0])
			}
		}
	}
	if len(cID) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, disabled_at)
		    SELECT t.id, t.uid, 'anthropic_token', t.label, t.def, '\x01'::bytea, 'master', CASE WHEN t.dis THEN now() END
		    FROM unnest($1::uuid[], $2::uuid[], $3::text[], $4::bool[], $5::bool[]) AS t(id, uid, label, def, dis)`,
			cID, cUser, cLabel, cDef, cDis); err != nil {
			return fmt.Errorf("insert anthropic tokens: %w", err)
		}
	}
	if len(aID) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with)
		    SELECT t.id, t.uid, 'hev-' || t.id::text, 'hev-' || t.id::text, '\x01'::bytea, 'master'
		    FROM unnest($1::uuid[], $2::uuid[]) AS t(id, uid)`, aID, aUser); err != nil {
			return fmt.Errorf("insert codex accounts: %w", err)
		}
	}
	if len(sID) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, disabled_at)
		    SELECT t.id, t.uid, 'codex_auth', t.label, t.def, '\x01'::bytea, 'master', CASE WHEN t.dis THEN now() END
		    FROM unnest($1::uuid[], $2::uuid[], $3::text[], $4::bool[], $5::bool[]) AS t(id, uid, label, def, dis)`,
			sID, sUser, sLabel, sDef, sDis); err != nil {
			return fmt.Errorf("insert codex aliases: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id)
		    SELECT t.id, t.uid, 'linked', t.acct FROM unnest($1::uuid[], $2::uuid[], $3::uuid[]) AS t(id, uid, acct)`,
			sID, sUser, sAcct); err != nil {
			return fmt.Errorf("link codex aliases: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// ---- table report and representativeness ---------------------------------------------------------

type hevTableInfo struct {
	Table, Pkey           string
	Rows, Heap, PkeyBytes int64
	IdxBytes              map[string]int64
	Relpages, Allvisible  int64
	BytesPerRow           float64
	LeafDensity           float64
	LeafDensityOK         bool
}

func hevTableReport(ctx context.Context, pool *pgxpool.Pool, table string, leaf func(pkey string) (float64, bool)) (hevTableInfo, error) {
	info := hevTableInfo{Table: table, Pkey: table + "_pkey", IdxBytes: map[string]int64{}}
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT (SELECT count(*) FROM %[1]s), pg_relation_size('%[1]s'::regclass, 'main'), pg_relation_size('%[2]s'::regclass, 'main')`,
		table, info.Pkey)).Scan(&info.Rows, &info.Heap, &info.PkeyBytes); err != nil {
		return info, err
	}
	if info.Rows > 0 {
		info.BytesPerRow = float64(info.Heap+info.PkeyBytes) / float64(info.Rows)
	}
	rows, err := pool.Query(ctx, `SELECT c.relname, pg_relation_size(c.oid, 'main') FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
	    WHERE i.indrelid = $1::regclass ORDER BY c.relname`, table)
	if err != nil {
		return info, err
	}
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			rows.Close()
			return info, err
		}
		info.IdxBytes[name] = size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return info, err
	}
	if err := pool.QueryRow(ctx, `SELECT relpages::bigint, relallvisible::bigint FROM pg_class WHERE oid = $1::regclass`, table).Scan(&info.Relpages, &info.Allvisible); err != nil {
		return info, err
	}
	info.LeafDensity, info.LeafDensityOK = leaf(info.Pkey)
	return info, nil
}

// hevLeafDensity returns avg_leaf_density of an index from pgstattuple, creating the extension when
// needed (dropped again at the end of the test). ok is false when the extension is unavailable.
func hevLeafDensity(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog) func(string) (float64, bool) {
	t.Helper()
	var existed bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pgstattuple')`).Scan(&existed); err != nil {
		log.logf("LEAF-DENSITY unavailable: %v", err)
		return func(string) (float64, bool) { return 0, false }
	}
	if !existed {
		if _, err := pool.Exec(ctx, `CREATE EXTENSION pgstattuple`); err != nil {
			log.logf("LEAF-DENSITY unavailable: CREATE EXTENSION pgstattuple: %v", err)
			return func(string) (float64, bool) { return 0, false }
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.WithoutCancel(ctx), `DROP EXTENSION IF EXISTS pgstattuple`)
		})
	}
	return func(pkey string) (float64, bool) {
		var d float64
		if err := pool.QueryRow(ctx, `SELECT avg_leaf_density FROM pgstatindex($1::regclass)`, pkey).Scan(&d); err != nil {
			log.logf("LEAF-DENSITY %s unavailable: %v", pkey, err)
			return 0, false
		}
		return d, true
	}
}

func hevLogTable(log *hevLog, info hevTableInfo) {
	var names []string
	var idx int64
	for n, s := range info.IdxBytes {
		names = append(names, fmt.Sprintf("%s=%d", n, s))
		idx += s
	}
	leaf := "unavailable"
	if info.LeafDensityOK {
		leaf = fmt.Sprintf("%.2f", info.LeafDensity)
	}
	log.logf("TABLE %s rows=%d heap_bytes=%d pkey_bytes=%d (heap+pkey)/row=%.1f B indexes=[%s] all_index_bytes=%d total=%.2fGiB pkey_avg_leaf_density=%s relpages=%d relallvisible=%d (%.1f%% all-visible)",
		info.Table, info.Rows, info.Heap, info.PkeyBytes, info.BytesPerRow, strings.Join(names, " "), idx, float64(info.Heap+idx)/(1<<30), leaf,
		info.Relpages, info.Allvisible, 100*float64(info.Allvisible)/math.Max(1, float64(info.Relpages)))
}

// hevRepresentativeness is the preflight that gates every timing: it fails the test (and logs the
// figures) when either table's bytes per row are outside the +-15% band of the Growth reference (full
// scale only; a smoke run reports it) or when any exact shape figure differs from what Go computes
// from the plan.
func hevRepresentativeness(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, claude, codex []hevIdent, now time.Time, ci, xi hevTableInfo, enforceBand bool) {
	t.Helper()
	var problems []string
	fail := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	// Bytes per row.
	for _, p := range []struct {
		name string
		info hevTableInfo
		ref  float64
	}{{"claude", ci, hevRefClaude}, {"codex", xi, hevRefCodex}} {
		band := hevBandFor(p.ref)
		ok := band.Within(p.info.BytesPerRow)
		verdict := "WITHIN"
		if !ok {
			verdict = "OUTSIDE"
		}
		note := ""
		if !enforceBand {
			note = " (SMOKE: not enforced)"
		}
		log.logf("REPRESENTATIVENESS %s (heap+pkey)/row=%.1f B reference %s tolerance +-%.0f%% -> %s%s", p.name, p.info.BytesPerRow, band, hevBandTol*100, verdict, note)
		if !ok && enforceBand {
			fail("%s bytes per row %.1f is outside the band %s", p.name, p.info.BytesPerRow, band)
		}
	}

	// Claude shape.
	wc := hevPlanClaudeShape(claude)
	var gc hevClaudeShape
	var fiveResets int64
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE five_hour_pct IS NULL), COALESCE(sum(five_hour_pct), 0)::bigint,
	    COALESCE(sum(seven_day_pct), 0)::bigint, count(*) FILTER (WHERE source = 'header_probe'), count(five_hour_resets_at),
	    (SELECT count(*) FROM (SELECT DISTINCT user_id, user_secret_id FROM anthropic_usage_samples) d)
	  FROM anthropic_usage_samples`).Scan(&gc.Rows, &gc.FiveNull, &gc.FiveSum, &gc.SevenSum, &gc.HeaderProbe, &fiveResets, &gc.Idents); err != nil {
		t.Fatalf("representativeness: claude shape: %v", err)
	}
	log.logf("SHAPE claude rows=%d identities=%d five_hour_null=%d (%.3f%%) five_hour_sum=%d seven_day_sum=%d header_probe=%d five_hour_resets_non_null=%d",
		gc.Rows, gc.Idents, gc.FiveNull, 100*float64(gc.FiveNull)/math.Max(1, float64(gc.Rows)), gc.FiveSum, gc.SevenSum, gc.HeaderProbe, fiveResets)
	if gc != wc {
		fail("claude shape differs from the plan: table %+v, plan %+v", gc, wc)
	}
	if fiveResets != gc.Rows-gc.FiveNull {
		fail("claude five_hour_resets_at is set on %d rows, want %d (null exactly where five_hour_pct is null)", fiveResets, gc.Rows-gc.FiveNull)
	}

	// Codex shape.
	wx := hevPlanCodexShape(codex)
	var gx hevCodexShape
	var len2, compressed int64
	var avgCol, avgText float64
	var minCol, maxCol int64
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE jsonb_array_length(buckets) = 2), avg(pg_column_size(buckets))::float8,
	    min(pg_column_size(buckets)), max(pg_column_size(buckets)), avg(octet_length(buckets::text))::float8,
	    count(*) FILTER (WHERE pg_column_compression(buckets) IS NOT NULL),
	    (SELECT count(*) FROM (SELECT DISTINCT user_id, provider_account_id FROM codex_usage_samples) d)
	  FROM codex_usage_samples`).Scan(&gx.Rows, &len2, &avgCol, &minCol, &maxCol, &avgText, &compressed, &gx.Idents); err != nil {
		t.Fatalf("representativeness: codex shape: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE win -> 'p' = 'null'::jsonb), count(*) FILTER (WHERE win -> 'w' = 'null'::jsonb),
	    count(*) FILTER (WHERE win -> 'rd' = 'true'::jsonb), COALESCE(sum((win ->> 'p')::numeric), 0)::bigint
	  FROM codex_usage_samples s
	  CROSS JOIN LATERAL jsonb_array_elements(s.buckets) b(v)
	  CROSS JOIN LATERAL (VALUES (b.v -> 's1'), (b.v -> 's2')) w(win)`).Scan(&gx.Windows, &gx.PNull, &gx.WNull, &gx.RDTrue, &gx.PSum); err != nil {
		t.Fatalf("representativeness: codex windows: %v", err)
	}
	frac := func(n, d int64) float64 { return 100 * float64(n) / math.Max(1, float64(d)) }
	log.logf("SHAPE codex rows=%d identities=%d jsonb_array_length_2=%d windows=%d p_null=%d (%.3f%%) w_null=%d (%.4f%%) rd_true=%d (%.3f%%) p_sum=%d avg_pg_column_size=%.1f (min %d max %d) avg_text_len=%.1f compressed_rows=%d",
		gx.Rows, gx.Idents, len2, gx.Windows, gx.PNull, frac(gx.PNull, gx.Windows), gx.WNull, frac(gx.WNull, gx.Windows), gx.RDTrue, frac(gx.RDTrue, gx.Windows), gx.PSum, avgCol, minCol, maxCol, avgText, compressed)
	if gx != wx {
		fail("codex shape differs from the plan: table %+v, plan %+v", gx, wx)
	}
	if len2 != gx.Rows {
		fail("%d of %d Codex rows do not have exactly 2 buckets (jsonb_array_length distribution)", gx.Rows-len2, gx.Rows)
	}
	// The generator's own sample: every identity, grid points 1..600, no insert.
	idArr, userArr := make([]string, len(codex)), make([]string, len(codex))
	ns, pts := make([]int32, len(codex)), make([]int32, len(codex))
	for i, id := range codex {
		idArr[i], userArr[i], ns[i], pts[i] = id.ID.String(), id.User.String(), int32(id.N), int32(id.Points) //nolint:gosec // G115: small
	}
	var planAvg float64
	if err := pool.QueryRow(ctx, `SELECT avg(pg_column_size(q.buckets))::float8 FROM (`+hevCodexGenSQL()+`) q`, idArr, userArr, ns, pts, now, int32(1), int32(600)).Scan(&planAvg); err != nil {
		t.Fatalf("representativeness: generator sample: %v", err)
	}
	dev := math.Abs(avgCol-planAvg) / planAvg
	log.logf("SHAPE codex avg_pg_column_size=%.1f generator_sample_avg=%.1f deviation=%.2f%% (tolerance 2%%)", avgCol, planAvg, 100*dev)
	if dev > 0.02 {
		fail("codex avg pg_column_size(buckets) %.1f differs from the generator's sample %.1f by %.2f%%, more than 2%%", avgCol, planAvg, 100*dev)
	}
	if len(problems) > 0 {
		log.logf("REPRESENTATIVENESS FAIL no timing counts: %s", strings.Join(problems, "; "))
		t.Fatalf("representativeness preflight failed, no timing counts: %s", strings.Join(problems, "; "))
	}
	log.logf("REPRESENTATIVENESS PASS band_enforced=%v shape=exact", enforceBand)
}

func hevSettings(ctx context.Context, pool *pgxpool.Pool) (string, int64, error) {
	var parts []string
	for _, name := range []string{"server_version", "shared_buffers", "effective_cache_size", "work_mem", "max_parallel_workers_per_gather", "max_parallel_workers", "max_worker_processes", "jit", "autovacuum", "max_wal_size"} {
		var v string
		if err := pool.QueryRow(ctx, `SELECT current_setting($1)`, name).Scan(&v); err != nil {
			return "", 0, err
		}
		parts = append(parts, name+"="+v)
	}
	var sb int64
	if err := pool.QueryRow(ctx, `SELECT pg_size_bytes(current_setting('shared_buffers'))`).Scan(&sb); err != nil {
		return "", 0, err
	}
	return strings.Join(parts, " "), sb, nil
}

func hevMemTotal() string {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return "unavailable"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "MemTotal:") {
			return strings.TrimSpace(strings.TrimPrefix(l, "MemTotal:"))
		}
	}
	return "unavailable"
}

// ---- the route's database work ---------------------------------------------------------------------

// hevCase is one measured request shape.
type hevCase struct {
	Name   string
	Admin  bool
	Owner  uuid.UUID // the scope user of an owner case
	Window analytics.Window
	Gated  bool
	Claude []hevIdent // every identity of the scope (the table's pairs), any order
	Codex  []hevIdent
	Label  string // effective_scope.user of the prototype
}

func hevOutsideBefore(c hevCase, b analytics.Bounds) pgtype.Timestamptz {
	if c.Window == analytics.WindowAll {
		return hevTS(b.From)
	}
	return pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}
}

// hevBounds runs the history-start statement and computes the calendar the way capacityHistory does
// (UTC, no filters, every run kind).
func hevBounds(ctx context.Context, s *store.AnalyticsSnapshot, c hevCase, now time.Time) (analytics.Bounds, error) {
	kinds := runkind.All()
	var hist pgtype.Timestamptz
	var err error
	if c.Admin {
		hist, err = s.Q.AnalyticsAllHistoryStart(ctx, store.AnalyticsAllHistoryStartParams{Kinds: kinds})
	} else {
		hist, err = s.Q.AnalyticsOwnerHistoryStart(ctx, store.AnalyticsOwnerHistoryStartParams{UserID: c.Owner, Kinds: kinds})
	}
	if err != nil {
		return analytics.Bounds{}, err
	}
	return hevComputeBounds(hist, now, c)
}

func hevComputeBounds(hist pgtype.Timestamptz, now time.Time, c hevCase) (analytics.Bounds, error) {
	var earliest *time.Time
	if hist.Valid {
		e := hist.Time
		earliest = &e
	}
	b, err := analytics.ComputeBounds(now, time.UTC, c.Window, earliest)
	if err != nil {
		return b, err
	}
	return b, analytics.ValidateBuckets(b)
}

func hevCallClaude(ctx context.Context, q *store.Queries, c hevCase, b analytics.Bounds) ([]store.AnalyticsOwnerAnthropicHeadroomRow, error) {
	starts, ends, outside := hevTSList(b.BucketStarts), hevTSList(b.BucketEnds), hevOutsideBefore(c, b)
	if c.Admin {
		rows, err := q.AnalyticsAllAnthropicHeadroom(ctx, store.AnalyticsAllAnthropicHeadroomParams{
			Now: hevTS(b.Now), From: hevTS(b.From), OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
		out := make([]store.AnalyticsOwnerAnthropicHeadroomRow, len(rows))
		for i, r := range rows {
			out[i] = store.AnalyticsOwnerAnthropicHeadroomRow(r)
		}
		return out, err
	}
	return q.AnalyticsOwnerAnthropicHeadroom(ctx, store.AnalyticsOwnerAnthropicHeadroomParams{
		UserID: c.Owner, Now: hevTS(b.Now), From: hevTS(b.From), OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
}

func hevCallCodex(ctx context.Context, q *store.Queries, c hevCase, b analytics.Bounds) ([]store.AnalyticsOwnerCodexHeadroomRow, error) {
	starts, ends, outside := hevTSList(b.BucketStarts), hevTSList(b.BucketEnds), hevOutsideBefore(c, b)
	if c.Admin {
		rows, err := q.AnalyticsAllCodexHeadroom(ctx, store.AnalyticsAllCodexHeadroomParams{
			Now: hevTS(b.Now), From: hevTS(b.From), OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
		out := make([]store.AnalyticsOwnerCodexHeadroomRow, len(rows))
		for i, r := range rows {
			out[i] = store.AnalyticsOwnerCodexHeadroomRow(r)
		}
		return out, err
	}
	return q.AnalyticsOwnerCodexHeadroom(ctx, store.AnalyticsOwnerCodexHeadroomParams{
		UserID: c.Owner, Now: hevTS(b.Now), From: hevTS(b.From), OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
}

type hevStepDur struct {
	Name string
	D    time.Duration
}

type hevRun struct {
	Total  time.Duration
	Steps  []hevStepDur
	Bounds analytics.Bounds
	Claude []store.AnalyticsOwnerAnthropicHeadroomRow
	Codex  []store.AnalyticsOwnerCodexHeadroomRow
}

// hevRoute is one run of the route's database work in route order inside ONE snapshot: the user check
// (owner cases), the history-start statement, the bounds, the Capacity history statement, the slots
// statement under its own ForceCustomPlans and restore, both headroom statements under one pair, and
// each gauge statement in its own savepoint. serial first sets max_parallel_workers_per_gather to 0.
func hevRoute(ctx context.Context, pool *pgxpool.Pool, c hevCase, now time.Time, serial bool) (hevRun, error) {
	var run hevRun
	start := time.Now()
	err := store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		if serial {
			if _, err := s.DB().Exec(ctx, `SET LOCAL max_parallel_workers_per_gather = 0`); err != nil {
				return err
			}
		}
		step := func(name string, fn func() error) error {
			t0 := time.Now()
			err := fn()
			run.Steps = append(run.Steps, hevStepDur{name, time.Since(t0)})
			return err
		}
		if !c.Admin {
			if err := step("authorize", func() error {
				ok, err := s.Q.AnalyticsUserExists(ctx, c.Owner)
				if err == nil && !ok {
					err = fmt.Errorf("user %s does not exist", c.Owner)
				}
				return err
			}); err != nil {
				return err
			}
		}
		kinds := runkind.All()
		var hist pgtype.Timestamptz
		if err := step("history_start", func() error {
			var err error
			if c.Admin {
				hist, err = s.Q.AnalyticsAllHistoryStart(ctx, store.AnalyticsAllHistoryStartParams{Kinds: kinds})
			} else {
				hist, err = s.Q.AnalyticsOwnerHistoryStart(ctx, store.AnalyticsOwnerHistoryStartParams{UserID: c.Owner, Kinds: kinds})
			}
			return err
		}); err != nil {
			return err
		}
		if err := step("bounds", func() error {
			var err error
			run.Bounds, err = hevComputeBounds(hist, now, c)
			return err
		}); err != nil {
			return err
		}
		b := run.Bounds
		starts, ends := hevTSList(b.BucketStarts), hevTSList(b.BucketEnds)
		if err := step("capacity", func() error {
			var err error
			if c.Admin {
				_, err = s.Q.AnalyticsAllCapacity(ctx, store.AnalyticsAllCapacityParams{Now: hevTS(b.Now), From: hevTS(b.From), Kinds: kinds, BucketStarts: starts, BucketEnds: ends})
			} else {
				_, err = s.Q.AnalyticsOwnerCapacity(ctx, store.AnalyticsOwnerCapacityParams{Now: hevTS(b.Now), From: hevTS(b.From), UserID: c.Owner, Kinds: kinds, BucketStarts: starts, BucketEnds: ends})
			}
			return err
		}); err != nil {
			return err
		}
		if err := step("slots", func() error {
			restore, err := s.ForceCustomPlans(ctx)
			if err != nil {
				return err
			}
			outside := hevOutsideBefore(c, b)
			if c.Admin {
				_, err = s.Q.AnalyticsAllCapacitySlots(ctx, store.AnalyticsAllCapacitySlotsParams{Now: hevTS(b.Now), From: hevTS(b.From), OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
			} else {
				_, err = s.Q.AnalyticsOwnerCapacitySlots(ctx, store.AnalyticsOwnerCapacitySlotsParams{Now: hevTS(b.Now), From: hevTS(b.From), UserID: c.Owner, OutsideBefore: outside, BucketStarts: starts, BucketEnds: ends})
			}
			if err != nil {
				return err
			}
			return restore(ctx)
		}); err != nil {
			return err
		}
		if err := step("headroom", func() error {
			restore, err := s.ForceCustomPlans(ctx)
			if err != nil {
				return err
			}
			t0 := time.Now()
			if run.Claude, err = hevCallClaude(ctx, s.Q, c, b); err != nil {
				return fmt.Errorf("claude headroom: %w", err)
			}
			run.Steps = append(run.Steps, hevStepDur{"headroom_claude", time.Since(t0)})
			t1 := time.Now()
			if run.Codex, err = hevCallCodex(ctx, s.Q, c, b); err != nil {
				return fmt.Errorf("codex headroom: %w", err)
			}
			run.Steps = append(run.Steps, hevStepDur{"headroom_codex", time.Since(t1)})
			return restore(ctx)
		}); err != nil {
			return err
		}
		gauge := func(name string, fn func(ctx context.Context, q *store.Queries) error) error {
			return step(name, func() error {
				gaugeErr, err := s.Savepoint(ctx, func(gctx context.Context, q *store.Queries, _ store.DBTX) error { return fn(gctx, q) })
				if err != nil {
					return err
				}
				return gaugeErr
			})
		}
		if err := gauge("gauge_claude", func(gctx context.Context, q *store.Queries) error {
			var err error
			if c.Admin {
				_, err = q.AnalyticsAllAnthropicGauges(gctx)
			} else {
				_, err = q.AnalyticsOwnerAnthropicGauges(gctx, c.Owner)
			}
			return err
		}); err != nil {
			return err
		}
		return gauge("gauge_codex", func(gctx context.Context, q *store.Queries) error {
			var err error
			if c.Admin {
				_, err = q.AnalyticsAllCodexGauges(gctx)
			} else {
				_, err = q.AnalyticsOwnerCodexGauges(gctx, c.Owner)
			}
			return err
		})
	})
	run.Total = time.Since(start)
	return run, err
}

// hevPrepared is a case with its calendar and Go expectations.
type hevPrepared struct {
	C      hevCase
	Cal    hevCal
	Claude hevClaudeExpect
	Codex  hevCodexExpect
}

// hevPrepare computes the case's calendar in a live snapshot and the Go expectations for it.
func hevPrepare(ctx context.Context, pool *pgxpool.Pool, c hevCase, now time.Time) (hevPrepared, time.Duration, error) {
	p := hevPrepared{C: c}
	var b analytics.Bounds
	if err := store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		var err error
		b, err = hevBounds(ctx, s, c, now)
		return err
	}); err != nil {
		return p, 0, fmt.Errorf("calendar of %s: %w", c.Name, err)
	}
	p.Cal = newHevCal(b, c.Window)
	start := time.Now()
	p.Claude = hevExpectClaude(c.Claude, p.Cal)
	p.Codex = hevExpectCodex(c.Codex, p.Cal)
	wall := time.Since(start)
	if len(p.Claude.Idents) == 0 || len(p.Codex.Idents) == 0 {
		return p, wall, fmt.Errorf("case %s has an empty workload (claude %d, codex %d identities in the window)", c.Name, len(p.Claude.Idents), len(p.Codex.Idents))
	}
	return p, wall, nil
}

// hevCheckRun is the workload check of one run: the run's calendar must be the prepared one, and both
// statements' rows must equal the expectation.
func hevCheckRun(p hevPrepared, run hevRun) error {
	b := run.Bounds
	if !b.From.Equal(p.Cal.B.From) || !b.Now.Equal(p.Cal.B.Now) || len(b.BucketStarts) != len(p.Cal.B.BucketStarts) {
		return fmt.Errorf("the run's calendar (from %s, %d buckets) differs from the prepared one (from %s, %d buckets)",
			b.From.UTC().Format(time.RFC3339), len(b.BucketStarts), p.Cal.B.From.UTC().Format(time.RFC3339), len(p.Cal.B.BucketStarts))
	}
	if err := hevCheckClaude(p.Claude, run.Claude, !p.C.Admin); err != nil {
		return err
	}
	return hevCheckCodex(p.Codex, run.Codex, !p.C.Admin)
}

// ---- EXPLAIN ---------------------------------------------------------------------------------------

type hevRecorder struct {
	store.DBTX
	sql  string
	args []any
}

func (r *hevRecorder) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.sql, r.args = sql, args
	return r.DBTX.Query(ctx, sql, args...)
}

// hevBuildSnapshot runs fn on a stored-build snapshot: a precompute session's RunBuild (jit off,
// force_custom_plan, a 10 minute statement timeout instead of the live route's 8 seconds).
func hevBuildSnapshot(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, s *store.AnalyticsSnapshot) error) error {
	sess, ok, err := store.OpenAnalyticsPrecomputeSession(ctx, pool)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("another process holds the analytics precompute lock")
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = sess.Close(cctx)
	}()
	return sess.RunBuild(ctx, func(ctx context.Context, s *store.AnalyticsSnapshot, _ int64) error { return fn(ctx, s) })
}

// hevExplainIn EXPLAINs both headroom statements of the prepared case on snapshot s, with the
// parameters the route would send, under force_custom_plan and jit off.
func hevExplainIn(ctx context.Context, s *store.AnalyticsSnapshot, p hevPrepared) (claude, codex hevPlanInfo, err error) {
	for _, set := range []string{`SET LOCAL plan_cache_mode = force_custom_plan`, `SET LOCAL jit = off`} {
		if _, err = s.DB().Exec(ctx, set); err != nil {
			return
		}
	}
	explain := func(call func(q *store.Queries) error) (hevPlanInfo, error) {
		rec := &hevRecorder{DBTX: s.DB()}
		if err := call(store.New(rec)); err != nil {
			return hevPlanInfo{}, err
		}
		var raw string
		if err := s.DB().QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+rec.sql, rec.args...).Scan(&raw); err != nil {
			return hevPlanInfo{}, fmt.Errorf("explain: %w", err)
		}
		return hevParsePlan(raw)
	}
	b := p.Cal.B
	if claude, err = explain(func(q *store.Queries) error { _, e := hevCallClaude(ctx, q, p.C, b); return e }); err != nil {
		return
	}
	codex, err = explain(func(q *store.Queries) error { _, e := hevCallCodex(ctx, q, p.C, b); return e })
	return
}

// ---- the test --------------------------------------------------------------------------------------

// hevMeasure runs the warm-up and the timed runs of one prepared case, checking every run's workload,
// and logs the CASE, STEPS, WORKLOAD lines. A run that hits the snapshot deadline counts as a timeout
// and leaves the case's workload not checked. A workload failure fails the test only for a gated case;
// a Phase B case reports it as an informational error.
func hevMeasure(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, p hevPrepared, now time.Time, runs int, smoke, gated bool) hevCaseResult {
	t.Helper()
	var workloadFailed, timedOut bool
	var totals []time.Duration
	steps := map[string][]time.Duration{}
	var order []string
	var claudeRows, codexRows int
	for i := 0; i <= runs; i++ { // run 0 is the warm-up, checked but not counted
		run, err := hevRoute(ctx, pool, p.C, now, false)
		if err != nil {
			if errors.Is(store.ClassifyAnalyticsErr(err), store.ErrAnalyticsTimeout) {
				timedOut = true
				log.logf("TIMEOUT %s run=%d elapsed_ms=%.1f the 8 s snapshot deadline was hit (%v)", p.C.Name, i, hevMs(run.Total), err)
				break
			}
			if !gated {
				// Phase B is informational: a route error is reported, never fails the test.
				log.infof("%s: run %d: %v", p.C.Name, i, err)
				workloadFailed = true
				break
			}
			t.Fatalf("%s: run %d: %v", p.C.Name, i, err)
		}
		if err := hevCheckRun(p, run); err != nil {
			workloadFailed = true
			log.logf("WORKLOAD %s FAIL run=%d: %v", p.C.Name, i, err)
			if gated {
				t.Errorf("%s: workload check failed on run %d: %v", p.C.Name, i, err)
			} else {
				log.infof("%s: workload check failed on run %d: %v", p.C.Name, i, err)
			}
			break
		}
		claudeRows, codexRows = len(run.Claude), len(run.Codex)
		if i == 0 {
			log.logf("WARMUP %s total_ms=%.1f", p.C.Name, hevMs(run.Total))
			continue
		}
		totals = append(totals, run.Total)
		for _, s := range run.Steps {
			if _, ok := steps[s.Name]; !ok {
				order = append(order, s.Name)
			}
			steps[s.Name] = append(steps[s.Name], s.D)
		}
	}
	// A run that hit the 8 s deadline never passes (MISS on a full run, TIMEOUT on a smoke run), and its
	// workload is not_checked; the statistics are n/a when no timed run completed.
	res := hevCaseOutcome(p.C.Name, totals, smoke, workloadFailed, timedOut)
	log.logf("%s", hevCaseLine(res, p.C.Gated))
	var parts []string
	for _, name := range order {
		s := hevStatsOf(steps[name])
		parts = append(parts, fmt.Sprintf("%s=%.1f/%.1f/%.1f", name, hevMs(s.Median), hevMs(s.P95), hevMs(s.Max)))
	}
	log.logf("STEPS %s median/p95/max ms: %s", p.C.Name, strings.Join(parts, " "))
	if res.Workload == hevWorkloadOK {
		log.logf("WORKLOAD %s OK checked_runs=%d (warm-up included) claude_rows=%d codex_rows=%d claude_kept=%d codex_kept=%d identities_in_window=%d/%d truncated=%v/%v history_start=%s outside_calendar_samples=%d from=%s buckets=%d",
			p.C.Name, len(totals)+1, claudeRows, codexRows, len(p.Claude.Idents), len(p.Codex.Idents), p.Claude.InWindow, p.Codex.InWindow,
			p.Claude.Scope.Truncated, p.Codex.Scope.Truncated, p.Claude.Scope.History.UTC().Format(time.RFC3339), p.Claude.Scope.Outside,
			p.Cal.B.From.UTC().Format(time.RFC3339), len(p.Cal.B.BucketStarts))
	}
	return res
}

func hevLogSize(log *hevLog, p hevPrepared) error {
	start := time.Now()
	proto := hevBuildProto(p.Claude, p.Codex, p.Cal, p.C.Admin, p.C.Label)
	capRes, err := hevCapProto(proto, hevCapBytes)
	if err != nil {
		return fmt.Errorf("size prototype of %s: %w", p.C.Name, err)
	}
	log.logf("SIZE %s PROTOTYPE ESTIMATE (test-local DTO shape, expected values, not the production mapper) buckets=%d identities=%d pre_eviction_bytes=%d size_truncated=%v post_eviction_bytes=%d retained_identities=%d (claude %d codex %d) next_prefix_bytes=%d cap=%d encodes=%d wall=%s",
		p.C.Name, len(p.Cal.B.BucketStarts), capRes.Total, capRes.FullBytes, capRes.SizeTruncated, capRes.KeptBytes, capRes.Kept, capRes.KeptClaude, capRes.KeptCodex,
		capRes.NextBytes, hevCapBytes, capRes.Encodes, time.Since(start).Round(time.Millisecond))
	return nil
}

func hevLogExplain(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, p hevPrepared) {
	t.Helper()
	var cl, cx hevPlanInfo
	run := func(snap func(ctx context.Context, fn func(ctx context.Context, s *store.AnalyticsSnapshot) error) error) error {
		return snap(ctx, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			var err error
			cl, cx, err = hevExplainIn(ctx, s, p)
			return err
		})
	}
	err := run(func(ctx context.Context, fn func(ctx context.Context, s *store.AnalyticsSnapshot) error) error {
		return store.RunAnalyticsSnapshot(ctx, pool, fn)
	})
	note := "live snapshot"
	if err != nil {
		note = fmt.Sprintf("stored-build snapshot (10 minute statement timeout; the live snapshot failed: %v)", err)
		err = run(func(ctx context.Context, fn func(ctx context.Context, s *store.AnalyticsSnapshot) error) error {
			return hevBuildSnapshot(ctx, pool, fn)
		})
	}
	if err != nil {
		log.logf("EXPLAIN %s error=%v", p.C.Name, err)
		log.infof("%s: explain: %v", p.C.Name, err)
		return
	}
	log.logf("EXPLAIN %s claude (%s) %s", p.C.Name, note, cl)
	log.logf("EXPLAIN %s codex (%s) %s", p.C.Name, note, cx)
}

func TestAnalyticsCapacityHeadroomEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_CAPACITY_HEADROOM_EVIDENCE") != "1" {
		t.Skip("UZI_CAPACITY_HEADROOM_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	ctx := context.Background()
	env := hevReadEnv(t)
	log := newHevLog(t, env.LogPath)
	pre := hevPreflight(ctx, t, env) // before any migration, truncate or write

	now, err := time.Parse(time.RFC3339, hevNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	if now.Sub(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))%hevStep != 0 {
		t.Fatalf("%s is not a five-minute grid point", hevNowRFC)
	}
	if err := store.Migrate(ctx, env.DSN); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, env.DSN, store.WithMaxConns(20))
	if err != nil {
		t.Fatalf("open production-sized pool: %v", err)
	}
	t.Cleanup(pool.Close)

	settings, sharedBuffers, err := hevSettings(ctx, pool)
	if err != nil {
		t.Fatalf("settings: %v", err)
	}
	var dbSize int64
	if err := pool.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&dbSize); err != nil {
		t.Fatalf("database size: %v", err)
	}
	log.logf("SETUP seed_runs=%d slot_samples=%d strict_seed=%v scale=%g runs_per_case=%d (plus 1 warm-up) clock=%s run_marker=%s phase_b=%v reseed=%q pool_max_conns=%d database_bytes=%d host_mem_total=%q postgres[%s]",
		pre.SeedRuns, pre.SlotSamples, pre.Strict, env.Scale, env.Runs, hevNowRFC, env.RunMarker, env.PhaseB, env.Reseed, pool.Config().MaxConns, dbSize, hevMemTotal(), settings)
	if pre.SlotSamples == 0 {
		log.logf("SETUP worker_capacity_samples is EMPTY (smoke only): the slots statement runs on no rows, so the combined estimate is not representative")
	}

	// Phase A: plan and seed.
	fleetDays, topDays := hevDays(hevFleetDays, env.Scale), hevDays(hevTopDays, env.Scale)
	claude, err := hevPlanIdents("claude", pre.Users, fleetDays, topDays)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	codex, err := hevPlanIdents("codex", pre.Users, fleetDays, topDays)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	log.logf("PLAN claude_identities=%d codex_identities=%d fleet_days=%d top_days=%d expected_claude_rows=%d expected_codex_rows=%d (full seed: %d each)",
		len(claude), len(codex), fleetDays, topDays, hevPlanRows(claude), hevPlanRows(codex), hevFullRowsPerProvider)
	reseeded, err := hevEnsureSeed(ctx, pool, env, claude, codex, now, log)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := hevEnsureMetadata(ctx, pool, true, claude, codex); err != nil {
		t.Fatalf("identity metadata: %v", err)
	}
	log.logf("METADATA labels and aliases ensured; left without a row: claude n%%10=9 (deleted), codex n%%10=9 (no account) and n%%13=4 (no alias); disabled: claude n%%10=5, codex alias n%%10=5; reseeded=%v", reseeded)

	leaf := hevLeafDensity(ctx, t, pool, log)
	ci, err := hevTableReport(ctx, pool, "anthropic_usage_samples", leaf)
	if err != nil {
		t.Fatalf("table report: %v", err)
	}
	xi, err := hevTableReport(ctx, pool, "codex_usage_samples", leaf)
	if err != nil {
		t.Fatalf("table report: %v", err)
	}
	hevLogTable(log, ci)
	hevLogTable(log, xi)
	var total int64
	for _, i := range []hevTableInfo{ci, xi} {
		total += i.Heap
		for _, s := range i.IdxBytes {
			total += s
		}
	}
	log.logf("CACHE-FIT heap+indexes of both tables=%.2fGiB shared_buffers=%.2fGiB fits_in_shared_buffers=%v host_mem_total=%q. The timed runs follow a warm-up on warmed buffers; whether the tables sit in shared_buffers or the OS page cache decides cold-read cost, which this measurement does not cover. Visibility map caveat: VACUUM (ANALYZE) just marked the pages all-visible (relallvisible above), so the index-only probes of the primary key skip the heap; a table under continuous inserts has a smaller all-visible share and pays heap fetches, so these figures are optimistic on that axis.",
		float64(total)/(1<<30), float64(sharedBuffers)/(1<<30), total <= sharedBuffers, hevMemTotal())

	counts := hevCounts{ci.Rows, xi.Rows}
	smokeWhy := hevSmokeReasons(env.Scale, env.Runs, counts.Claude, counts.Codex, pre.Strict)
	smoke := len(smokeWhy) > 0
	if smoke {
		log.logf("SMOKE this is not a full run (%s): the CASE and VERDICT lines say SMOKE and no PRD pass is claimed", strings.Join(smokeWhy, "; "))
	}

	// Representativeness preflight: gates every timing.
	hevRepresentativeness(ctx, t, pool, log, claude, codex, now, ci, xi, env.Scale == 1)

	// Cases.
	ownerID, topID := pre.Users[hevOwnerEmail], pre.Users[hevTopEmail]
	cases := []hevCase{
		{Name: "owner-7d", Owner: ownerID, Window: analytics.Window7d, Gated: true, Label: hevOwnerEmail},
		{Name: "owner-30d", Owner: ownerID, Window: analytics.Window30d, Gated: true, Label: hevOwnerEmail},
		{Name: "owner-90d", Owner: ownerID, Window: analytics.Window90d, Gated: true, Label: hevOwnerEmail},
		{Name: "p4-owner-all", Owner: topID, Window: analytics.WindowAll, Gated: true, Label: hevTopEmail},
		{Name: "admin-all-users-7d", Admin: true, Window: analytics.Window7d, Gated: true, Label: "all"},
		{Name: "admin-all-users-30d", Admin: true, Window: analytics.Window30d, Gated: true, Label: "all"},
		{Name: "admin-all-users-90d", Admin: true, Window: analytics.Window90d, Gated: true, Label: "all"},
	}
	for i := range cases {
		if cases[i].Admin {
			cases[i].Claude, cases[i].Codex = claude, codex
		} else {
			cases[i].Claude, cases[i].Codex = hevByOwner(claude, cases[i].Owner), hevByOwner(codex, cases[i].Owner)
		}
	}

	// P4 calendar preflight: window=all must start at or before P4's first seeded sample.
	{
		p4 := cases[3]
		var b analytics.Bounds
		if err := store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			var err error
			b, err = hevBounds(ctx, s, p4, now)
			return err
		}); err != nil {
			t.Fatalf("calendar preflight: %v", err)
		}
		first := now.Add(-time.Duration(topDays*hevGridPerDay) * hevStep)
		log.logf("CALENDAR p4 window=all from=%s first_sample=%s buckets=%d", b.From.UTC().Format(time.RFC3339), first.Format(time.RFC3339), len(b.BucketStarts))
		if b.From.After(first) {
			log.logf("CALENDAR FAIL p4 window=all starts after the first sample; no timing counts")
			t.Fatalf("calendar preflight: the P4 window=all calendar starts at %s, after the first sample %s; the sampled year would be partly outside it",
				b.From.UTC().Format(time.RFC3339), first.Format(time.RFC3339))
		}
	}

	log.logf("CACHE-STATE each case issues one warm-up run first (logged as WARMUP, checked, not counted); timed runs use warmed shared buffers, so a cold-cache first request is not measured")
	var tally hevTally
	var prepared []hevPrepared
	for _, c := range cases {
		p, wall, err := hevPrepare(ctx, pool, c, now)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		prepared = append(prepared, p)
		log.logf("EXPECT %s computed in Go in %s: claude identities in window %d kept %d truncated=%v; codex identities in window %d kept %d truncated=%v; history_start=%s outside_calendar_samples=%d",
			c.Name, wall.Round(time.Millisecond), p.Claude.InWindow, len(p.Claude.Idents), p.Claude.Scope.Truncated, p.Codex.InWindow, len(p.Codex.Idents), p.Codex.Scope.Truncated,
			p.Claude.Scope.History.UTC().Format(time.RFC3339), p.Claude.Scope.Outside)
		if err := hevLogSize(log, p); err != nil {
			t.Fatalf("%v", err)
		}
		tally.add(hevMeasure(ctx, t, pool, log, p, now, env.Runs, smoke, true))
		hevLogExplain(ctx, t, pool, log, p)
	}

	// Stored estimate input: the all-users window=all bounds statements on a stored-build snapshot.
	storedCase := hevCase{Name: "admin-all-users-all", Admin: true, Window: analytics.WindowAll, Claude: claude, Codex: codex, Label: "all"}
	if hevStoredEstimate(ctx, t, pool, log, storedCase, now) {
		tally.StoredFailed = 1
	}

	// Diagnostics, never gating.
	hevDiagnostics(ctx, t, pool, log, prepared[len(prepared)-1], now)

	if env.PhaseB {
		hevPhaseB(ctx, t, pool, log, pre, now, env)
	} else {
		log.logf("PHASE-B skipped (UZI_HEADROOM_EVIDENCE_PHASE_B is not 1)")
	}

	// The VERDICT is computed from every gated outcome, so it reads PASS only when the test passes:
	// the per-case results, the stored-estimate step, and t.Failed() for any other failed check.
	if tally.Missed > 0 {
		t.Errorf("%d of %d gated cases missed the combined p95 bound of %s or timed out; stop and ask the maintainer (the harness adds no index or table)", tally.Missed, tally.Cases, hevP95Limit)
	}
	if tally.Failed > 0 {
		t.Errorf("%d of %d cases failed the workload check", tally.Failed, tally.Cases)
	}
	tally.SmokeWhy = smokeWhy
	tally.InfoErrors = log.infoErrors()
	tally.TestFailed = t.Failed()
	log.logf("%s", hevFinalVerdict(tally))
}

// hevStoredEstimate times the two all-users window=all headroom statements, each twice, on a
// stored-build snapshot, with the workload check on both reads. It reports whether the step failed
// (an error or a failed workload check); the verdict counts it.
func hevStoredEstimate(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, c hevCase, now time.Time) (failed bool) {
	t.Helper()
	var b analytics.Bounds
	var firstC, secondC, firstX, secondX time.Duration
	var cls [2][]store.AnalyticsOwnerAnthropicHeadroomRow
	var cxs [2][]store.AnalyticsOwnerCodexHeadroomRow
	err := hevBuildSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
		var err error
		if b, err = hevBounds(ctx, s, c, now); err != nil {
			return err
		}
		for i := range 2 {
			t0 := time.Now()
			rows, err := hevCallClaude(ctx, s.Q, c, b)
			if err != nil {
				return err
			}
			d := time.Since(t0)
			t1 := time.Now()
			xrows, err := hevCallCodex(ctx, s.Q, c, b)
			if err != nil {
				return err
			}
			cls[i], cxs[i] = rows, xrows
			if i == 0 {
				firstC, firstX = d, time.Since(t1)
			} else {
				secondC, secondX = d, time.Since(t1)
			}
		}
		return nil
	})
	if err != nil {
		t.Errorf("stored estimate: %v", err)
		log.logf("STORED-ESTIMATE %s error=%v", c.Name, err)
		return true
	}
	cal := newHevCal(b, c.Window)
	wl := "OK"
	pc, px := hevExpectClaude(c.Claude, cal), hevExpectCodex(c.Codex, cal)
	// The same independent expectation applies to BOTH timed executions; a mismatch on either fails.
	for i := range cls {
		var cerr error
		if err := hevCheckClaude(pc, cls[i], false); err != nil {
			cerr = err
		} else if err := hevCheckCodex(px, cxs[i], false); err != nil {
			cerr = err
		}
		if cerr != nil {
			wl = fmt.Sprintf("FAIL (read %d): %v", i+1, cerr)
			failed = true
			t.Errorf("stored estimate: workload check on read %d: %v", i+1, cerr)
			break
		}
	}
	cl, cx := cls[0], cxs[0]
	log.logf("STORED-ESTIMATE %s headroom_claude_first_ms=%.1f headroom_claude_second_ms=%.1f headroom_codex_first_ms=%.1f headroom_codex_second_ms=%.1f sum_first_ms=%.1f buckets=%d from=%s claude_rows=%d codex_rows=%d workload=%s (stored-build snapshot, 10 minute statement timeout; the lead adds the sum of the first figures to a separately measured current stored pass and compares with 5 minutes)",
		c.Name, hevMs(firstC), hevMs(secondC), hevMs(firstX), hevMs(secondX), hevMs(firstC+firstX), len(b.BucketStarts), b.From.UTC().Format(time.RFC3339), len(cl), len(cx), wl)
	return failed
}

// hevDiagnostics reports, never gates: the admin 90d combined run with a serial plan, and four
// concurrent admin 90d combined runs against the 8 s deadline.
func hevDiagnostics(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, p hevPrepared, now time.Time) {
	t.Helper()
	run, err := hevRoute(ctx, pool, p.C, now, true)
	if err != nil {
		log.logf("DIAG-SERIAL %s max_parallel_workers_per_gather=0 error=%v elapsed_ms=%.1f (informational)", p.C.Name, err, hevMs(run.Total))
	} else {
		var parts []string
		for _, s := range run.Steps {
			parts = append(parts, fmt.Sprintf("%s=%.1f", s.Name, hevMs(s.D)))
		}
		wl := "OK"
		if cerr := hevCheckRun(p, run); cerr != nil {
			wl = "FAIL: " + cerr.Error()
		}
		log.logf("DIAG-SERIAL %s max_parallel_workers_per_gather=0 combined_ms=%.1f workload=%s steps_ms: %s (informational, one run after the warm timed runs)", p.C.Name, hevMs(run.Total), wl, strings.Join(parts, " "))
	}
	const conc = 4
	type result struct {
		d   time.Duration
		err error
	}
	results := make([]result, conc)
	var wg sync.WaitGroup
	release := make(chan struct{})
	for i := range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			r, err := hevRoute(ctx, pool, p.C, now, false)
			results[i] = result{r.Total, err}
		}()
	}
	wall := time.Now()
	close(release)
	wg.Wait()
	parts := make([]string, conc)
	for i, r := range results {
		status := "ok"
		if r.err != nil {
			status = "error: " + r.err.Error()
		}
		parts[i] = fmt.Sprintf("%.1fms(%s, %.0f%% of the %s deadline)", hevMs(r.d), status, 100*float64(r.d)/float64(store.AnalyticsSnapshotDeadline), store.AnalyticsSnapshotDeadline)
	}
	log.logf("DIAG-CONCURRENT %s requests=%d wall_ms=%.1f durations=[%s] (informational; each request its own snapshot)", p.C.Name, conc, hevMs(time.Since(wall)), strings.Join(parts, " "))
}

// ---- Phase B ---------------------------------------------------------------------------------------

// hevMaxRowIDLen returns the longest uniform id length (at most 99 bytes) for which a 17-bucket
// reading with both windows and worst-case digits keeps octet_length(buckets::text) <= 4096.
func hevMaxRowIDLen(ctx context.Context, pool *pgxpool.Pool) (int, int, error) {
	for l := 99; l >= 1; l-- {
		var n int
		if err := pool.QueryRow(ctx, `SELECT octet_length(`+hevMaxRowBuckets("repeat('x', $1::int - 2)", "100", "1999999999")+`::text)`, l).Scan(&n); err != nil {
			return 0, 0, err
		}
		if n <= 4096 {
			return l, n, nil
		}
	}
	return 0, 0, errors.New("no id length keeps the 17-bucket projection within 4096 bytes")
}

// hevMaxRowBuckets builds a 17-element buckets array, each bucket {id, a, l, s1, s2}, with id, used
// percent and reset expressions given as SQL.
func hevMaxRowBuckets(idExpr, pExpr, rExpr string) string {
	win := func(w string) string {
		return fmt.Sprintf(`jsonb_build_object('p', %s, 'w', %s, 'r', %s, 'rd', false)`, pExpr, w, rExpr)
	}
	return fmt.Sprintf(`(SELECT jsonb_agg(jsonb_build_object('id', lpad(to_hex(b), 2, '0') || %s, 'a', true, 'l', false, 's1', %s, 's2', %s) ORDER BY b)
	    FROM generate_series(1, 17) b)`, idExpr, win("18000"), win("604800"))
}

func hevPhaseB(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, pre hevPre, now time.Time, env hevEnv) {
	t.Helper()
	log.logf("PHASE-B start (informational; after every gated measurement)")
	p8User, ok := pre.Users[hevP8Email]
	if !ok {
		log.logf("PHASE-B P8 skipped: %s is absent", hevP8Email)
	} else {
		days := hevDays(hevTopDays, env.Scale)
		first := hevFleetUsers*hevPerUser + hevTopIdents
		c8 := hevExtraIdents("claude", p8User, hevP8Email, first, 4, days)
		x8 := hevExtraIdents("codex", p8User, hevP8Email, first, 4, days)
		log.logf("PHASE-B P8 = %s (the evidence seed's evid-0052@e2e, otherwise unused): 4 Claude + 4 Codex x %d days, identity n=%d..%d; the rows stay in the tables, so the next run reseeds", hevP8Email, days, first, first+3)
		for _, set := range [][]hevIdent{c8, x8} {
			prov := set[0].Provider
			if rows, err := hevSeedProvider(ctx, pool, prov, set, now, log); err != nil || rows != hevPlanRows(set) {
				log.infof("phase B: seed P8 %s: rows %d err %v", prov, rows, err)
				return
			}
		}
		if err := hevEnsureMetadata(ctx, pool, false, c8, x8); err != nil {
			// Only P8's own rows were cleared and inserted; a failure here is informational.
			log.logf("PHASE-B P8 metadata: %v", err)
		}
		for _, tbl := range []string{"anthropic_usage_samples", "codex_usage_samples"} {
			if err := hevExec(ctx, pool, `VACUUM (ANALYZE) `+tbl); err != nil {
				log.infof("phase B: %v", err)
				return
			}
		}
		c := hevCase{Name: "p8-owner-all", Owner: p8User, Window: analytics.WindowAll, Claude: c8, Codex: x8, Label: hevP8Email}
		p, wall, err := hevPrepare(ctx, pool, c, now)
		if err != nil {
			log.infof("phase B: %v", err)
			return
		}
		fromFirst := now.Add(-time.Duration(days*hevGridPerDay) * hevStep)
		log.logf("PHASE-B P8 calendar from=%s first_sample=%s expectation_wall=%s", p.Cal.B.From.UTC().Format(time.RFC3339), fromFirst.Format(time.RFC3339), wall.Round(time.Millisecond))
		if p.Cal.B.From.After(fromFirst) {
			log.infof("phase B: the P8 window=all calendar starts after its first sample")
		} else {
			if err := hevLogSize(log, p); err != nil {
				log.infof("phase B: %v", err)
			}
			res := hevMeasure(ctx, t, pool, log, p, now, env.Runs, true, false) // always labelled SMOKE: informational
			log.logf("PHASE-B P8 informational combined p95_ms=%s (the PRD bound of %s applies to the gated cases only)", hevStatMs(res.Stats.N, res.P95), hevP95Limit)
			hevLogExplain(ctx, t, pool, log, p)
		}
	}
	hevMaxRow(ctx, t, pool, log, now)
	hevMaxRowRead(ctx, pool, log, now)
	log.logf("PHASE-B done; reseed (UZI_HEADROOM_EVIDENCE_RESEED=1) before any further gated run")
}

// hevMaxRow inserts 10,000 maximal admissible Codex rows into headroom_ev_maxrow and reports their size.
func hevMaxRow(ctx context.Context, t *testing.T, pool *pgxpool.Pool, log *hevLog, now time.Time) {
	t.Helper()
	l, textLen, err := hevMaxRowIDLen(ctx, pool)
	if err != nil {
		log.infof("phase B: largest row: %v", err)
		return
	}
	if err := hevExec(ctx, pool, `DROP TABLE IF EXISTS headroom_ev_maxrow`); err != nil {
		log.infof("phase B: %v", err)
		return
	}
	if err := hevExec(ctx, pool, `CREATE TABLE headroom_ev_maxrow (LIKE codex_usage_samples INCLUDING ALL)`); err != nil {
		log.infof("phase B: %v", err)
		return
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS headroom_ev_maxrow`) })
	accounts := make([]string, hevMaxRowAccounts)
	for i := range accounts {
		accounts[i] = uuid.NewString()
	}
	start := time.Now()
	if err := hevMaxRowInsert(ctx, pool, "headroom_ev_maxrow", uuid.New(), accounts, now, l); err != nil {
		log.infof("phase B: insert largest rows: %v", err)
		return
	}
	if err := hevExec(ctx, pool, `VACUUM (ANALYZE) headroom_ev_maxrow`); err != nil {
		log.infof("phase B: %v", err)
		return
	}
	var rows, heap, pkey, minText, maxText, compressed int64
	var avgCol, avgText float64
	if err := pool.QueryRow(ctx, `SELECT count(*), pg_relation_size('headroom_ev_maxrow'::regclass, 'main'), pg_relation_size('headroom_ev_maxrow_pkey'::regclass, 'main'),
	    min(octet_length(buckets::text)), max(octet_length(buckets::text)), avg(octet_length(buckets::text))::float8, avg(pg_column_size(buckets))::float8,
	    count(*) FILTER (WHERE pg_column_compression(buckets) IS NOT NULL)
	  FROM headroom_ev_maxrow`).Scan(&rows, &heap, &pkey, &minText, &maxText, &avgText, &avgCol, &compressed); err != nil {
		log.infof("phase B: largest row report: %v", err)
		return
	}
	// A projection of about 2 KB is compressed and then stored out of line when it still exceeds the TOAST
	// threshold; the main fork then holds only a pointer, so the TOAST table is part of the row's cost.
	var toastName pgtype.Text
	var toastBytes int64
	if err := pool.QueryRow(ctx, `SELECT NULLIF(reltoastrelid, 0)::regclass::text, COALESCE(pg_total_relation_size(NULLIF(reltoastrelid, 0)), 0)
	  FROM pg_class WHERE oid = 'headroom_ev_maxrow'::regclass`).Scan(&toastName, &toastBytes); err != nil {
		log.infof("phase B: toast size: %v", err)
		return
	}
	var toasted int64
	if toastName.Valid {
		// The name comes from the catalog (pg_toast.pg_toast_<table oid>), not from input.
		if err := pool.QueryRow(ctx, `SELECT count(DISTINCT chunk_id) FROM `+toastName.String).Scan(&toasted); err != nil {
			log.infof("phase B: toast rows: %v", err)
			return
		}
	}
	per := float64(heap+pkey) / math.Max(1, float64(rows))
	perToast := float64(heap+pkey+toastBytes) / math.Max(1, float64(rows))
	log.logf("PHASE-B MAXROW rows=%d buckets=17 uniform_id_length=%d worst_case_text_length=%d text_length min=%d avg=%.1f max=%d (cap 4096) avg_pg_column_size=%.1f compressed_rows=%d toasted_out_of_line_rows=%d heap_bytes=%d pkey_bytes=%d toast_bytes=%d (heap+pkey)/row=%.1f B (heap+pkey+toast)/row=%.1f B vs 2128 B reference (%.1f%% with toast) wall=%s (random ids: not the most compressible case, but 10,000 rows is a sample, not a bound)",
		rows, l, textLen, minText, avgText, maxText, avgCol, compressed, toasted, heap, pkey, toastBytes, per, perToast, 100*perToast/2128, time.Since(start).Round(time.Millisecond))
	if maxText > 4096 {
		log.infof("phase B: a generated row has text length %d, over the 4096 cap", maxText)
	}
	if err := hevExec(ctx, pool, `DROP TABLE headroom_ev_maxrow`); err != nil {
		log.infof("phase B: %v", err)
	}
}

// hevMaxRowAccounts is the number of provider accounts of the largest-row sample: 100 accounts x 100
// grid points = 10,000 rows.
const hevMaxRowAccounts = 100

// hevMaxRowEmail is the evidence user of the largest-row read timing: evid-0053@e2e, created by the store
// evidence seed (evid-0001@e2e .. evid-0200@e2e) and used by no gated case (those use evid-0001 .. 0051)
// nor by P8 (evid-0052). Its sample rows exist only inside hevMaxRowRead.
const hevMaxRowEmail = "evid-0053@e2e"

// hevMaxRowInsert writes the largest admissible Codex rows (17 buckets, both windows, random ids and
// used percents, uniform id length idLen) for user: one row per account on each of 100 grid points
// before now, into table (headroom_ev_maxrow for the size report, codex_usage_samples for the read timing).
func hevMaxRowInsert(ctx context.Context, pool *pgxpool.Pool, table string, user uuid.UUID, accounts []string, now time.Time, idLen int) error {
	// Random ids and used percents resist compression: this is the largest, not the typical, row.
	idExpr := fmt.Sprintf("substr(md5(random()::text || b::text) || md5(random()::text || b::text) || md5(random()::text || b::text), 1, %d)", idLen-2)
	buckets := hevMaxRowBuckets(idExpr, "(floor(random() * 101))::int", "1700000000 + floor(random() * 299999999)::bigint")
	return hevExec(ctx, pool, `INSERT INTO `+table+` (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
	    SELECT $1::uuid, a.id, $2::timestamptz - g.k * interval '5 minutes', 1, 1, `+buckets+`
	    FROM generate_series(1, 100) g(k) CROSS JOIN unnest($3::uuid[]) AS a(id)
	    ORDER BY g.k DESC, a.id`, user, now, accounts)
}

// hevMaxRowRead times the OWNER Codex headroom statement at 90 days over the 10,000 largest rows, which
// it inserts into codex_usage_samples for hevMaxRowEmail under fresh Phase-B-only accounts, reads on
// one warm-up and three timed runs (each in its own snapshot with the headroom statement under
// ForceCustomPlans, as the route does), then deletes by that user and those accounts and confirms the
// table count is back to its pre-insert value. Every error is informational.
func hevMaxRowRead(ctx context.Context, pool *pgxpool.Pool, log *hevLog, now time.Time) {
	idLen, _, err := hevMaxRowIDLen(ctx, pool)
	if err != nil {
		log.infof("phase B: largest row read: %v", err)
		return
	}
	var user uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, hevMaxRowEmail).Scan(&user); err != nil {
		log.infof("phase B: largest row read: user %s: %v", hevMaxRowEmail, err)
		return
	}
	accounts := make([]string, hevMaxRowAccounts)
	for i := range accounts {
		accounts[i] = uuid.NewString()
	}
	var before int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM codex_usage_samples`).Scan(&before); err != nil {
		log.infof("phase B: largest row read: count before: %v", err)
		return
	}
	// From the insert on, the rows are always removed, even when the timing fails or the test is cancelled.
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		tag, err := pool.Exec(cctx, `DELETE FROM codex_usage_samples WHERE user_id = $1 AND provider_account_id = ANY($2::uuid[])`, user, accounts)
		if err != nil {
			log.infof("phase B: largest row read: delete: %v", err)
			return
		}
		if err := hevExec(cctx, pool, `VACUUM (ANALYZE) codex_usage_samples`); err != nil {
			log.infof("phase B: largest row read: %v", err)
		}
		var after int64
		if err := pool.QueryRow(cctx, `SELECT count(*) FROM codex_usage_samples`).Scan(&after); err != nil {
			log.infof("phase B: largest row read: count after: %v", err)
			return
		}
		log.logf("PHASE-B MAXROW-READ cleanup deleted=%d count_before=%d count_after=%d restored=%v", tag.RowsAffected(), before, after, after == before)
		if after != before {
			log.infof("phase B: largest row read: codex_usage_samples holds %d rows after the delete, %d before the insert; reseed (UZI_HEADROOM_EVIDENCE_RESEED=1)", after, before)
		}
	}()
	if err := hevMaxRowInsert(ctx, pool, "codex_usage_samples", user, accounts, now, idLen); err != nil {
		log.infof("phase B: largest row read: insert: %v", err)
		return
	}
	if err := hevExec(ctx, pool, `ANALYZE codex_usage_samples`); err != nil {
		log.infof("phase B: largest row read: %v", err)
		return
	}
	c := hevCase{Name: "maxrow-owner-90d", Owner: user, Window: analytics.Window90d, Label: hevMaxRowEmail}
	const timed = 3
	var durs []time.Duration
	var rows int
	for i := 0; i <= timed; i++ { // run 0 is the warm-up
		var d time.Duration
		err := store.RunAnalyticsSnapshot(ctx, pool, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			b, err := hevBounds(ctx, s, c, now)
			if err != nil {
				return err
			}
			restore, err := s.ForceCustomPlans(ctx)
			if err != nil {
				return err
			}
			t0 := time.Now()
			got, err := hevCallCodex(ctx, s.Q, c, b)
			if err != nil {
				return err
			}
			d, rows = time.Since(t0), len(got)
			return restore(ctx)
		})
		if err != nil {
			log.infof("phase B: largest row read: run %d: %v", i, err)
			return
		}
		if i > 0 {
			durs = append(durs, d)
		}
	}
	st := hevStatsOf(durs)
	log.logf("PHASE-B MAXROW-READ owner=%s window=90d result_rows=%d sample_rows=%d n=%d median_ms=%.1f max_ms=%.1f (the OWNER Codex headroom statement alone, one warm-up then %d timed runs, informational; 100 accounts x 100 grid points of maximal rows, inserted for this timing and deleted after)",
		hevMaxRowEmail, rows, hevMaxRowAccounts*100, st.N, hevMs(st.Median), hevMs(st.Max), timed)
}
