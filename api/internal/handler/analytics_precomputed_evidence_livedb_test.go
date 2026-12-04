//go:build analyticsevidence

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4771 (m5): build time and read latency of the stored all-time Spend documents against the
// evidence seed that TestAnalyticsPlanEvidenceLiveDB (internal/store, build tag analyticsevidence)
// leaves behind with UZI_EVIDENCE_KEEP=1. A measurement harness, not a gate: compiled only with
// -tags analyticsevidence and run only with UZI_ANALYTICS_PRECOMPUTE_EVIDENCE=1. It does not seed.
// It fails first unless the database carries the throwaway marker row and the retained seed. It
// applies migrations (store.Migrate), writes the stored documents (Publish) and one admin user
// (removed at the end; that delete empties the stored set through the users-delete invalidation
// trigger, as intended). With UZI_PRECOMPUTE_EVIDENCE_FOLD=1 the production folder also writes
// run_usage_fold_state and run_usage_model_folds permanently: measure the unfolded case first,
// or reseed, because nothing restores those rows. A during-build request is issued only after
// a pg_stat_activity probe finds the build backend active; skipped probes are counted apart. Run:
//
//	cd api && UZI_ANALYTICS_PRECOMPUTE_EVIDENCE=1 UZI_TEST_DATABASE_URL='postgres://...' \
//	  go test -tags analyticsevidence -count=1 -v -p 1 -timeout 58m \
//	  -run TestAnalyticsPrecomputeEvidenceLiveDB ./internal/handler
//
// Optional environment:
//
//	UZI_EVIDENCE_LOG                       absolute path, appended
//	UZI_PRECOMPUTE_EVIDENCE_FOLD=1         run the production usage folder until nothing is left to fold
//	UZI_PRECOMPUTE_EVIDENCE_FOLD_DEADLINE  Go duration bounding that fold (default 40m)
//	UZI_PRECOMPUTE_EVIDENCE_BUILDS         full builds to time (default 2)
//	UZI_PRECOMPUTE_EVIDENCE_SNAP_N         snapshot read samples (default 30)
//	UZI_PRECOMPUTE_EVIDENCE_LIVE_N         live idle samples per scope (default 12)
//	UZI_PRECOMPUTE_EVIDENCE_SECTIONS=0     skip the final all-sections pass phase (default on)
//	UZI_PRECOMPUTE_EVIDENCE_SECTIONS_ONLY=1  run only that phase: skip the fold, Spend builds, reads and
//	                                       during-build sampling (default off)
//
// The final phase (issue #4837 m4) runs after every other one: it DELETEs analytics_precomputed_docs and
// analytics_precomputed_section_state, then times ONE production scheduler pass
// (analyticsprecompute.NewWithClock over AllTimeSections(0): spend, reliability, capacity, quality, flow)
// on an advancing clock that starts at the pinned seed instant, on the production-sized pool. It logs
// the scheduler's own "published" lines (section, variants, duration), the wall time of Pass+Wait, and
// every section's stored status; a pass that left a section unpublished is logged as INCOMPLETE
// (never as a sum of successes), with elapsed time, the unpublished sections and whether 5 minutes had passed.
// A pass that published every section but took longer than pcBuildBound (10 minutes) fails too and is
// logged as OVER-BUDGET, not COMPLETE.
//
// The handler clock is pinned at the seed's now. Every result line starts with
// "PRECOMPUTE-EVIDENCE".

const (
	pcNowRFC = "2026-11-20T12:00:00Z"
	pcPrefix = "PRECOMPUTE-EVIDENCE "
	// pcBuildBound mirrors the scheduler's unexported defaultBuildBound (10 minutes).
	pcBuildBound = 10 * time.Minute
	// pcEligible is what the usage folder folds: finished, non-chat runs flagged for refold.
	pcEligible = `r.status IN ('completed', 'failed', 'cancelled') AND r.kind <> 'chat' AND r.usage_refolded`
)

func pcRank(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(i, 0)]
}

func pcSorted(in []time.Duration) []time.Duration {
	out := append([]time.Duration(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// pcStats renders min/p50/p95/max of durations in milliseconds.
func pcStats(in []time.Duration) string {
	s := pcSorted(in)
	if len(s) == 0 {
		return "n=0"
	}
	return fmt.Sprintf("n=%d min=%.1fms p50=%.1fms p95=%.1fms max=%.1fms", len(s), pcMs(s[0]), pcMs(pcRank(s, 0.5)), pcMs(pcRank(s, 0.95)), pcMs(s[len(s)-1]))
}

func pcEnvInt(name string, def int) int {
	var v int
	if _, err := fmt.Sscanf(os.Getenv(name), "%d", &v); err == nil && v > 0 {
		return v
	}
	return def
}

// rowQuerier is the slice of *pgx.Conn the preflight needs, so it can run against a scripted fake.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// pcRunMarkerEnv names the environment variable that binds a run to the database it created. The
// fixed throwaway marker is identical on every harness database, so it cannot tell this run's
// database from another run's; the run-unique marker can.
const pcRunMarkerEnv = "UZI_EVIDENCE_RUN_MARKER"

// pcCheckRunMarker, when UZI_EVIDENCE_RUN_MARKER is set, refuses unless the table
// uzi_test_harness.run_marker(marker text PRIMARY KEY) holds exactly one row and that row equals the
// variable. With the variable unset it does nothing, so the fixed-marker check keeps its behavior.
func pcCheckRunMarker(ctx context.Context, q rowQuerier) error {
	want := os.Getenv(pcRunMarkerEnv)
	if want == "" {
		return nil
	}
	var rows, matching int
	if err := q.QueryRow(ctx,
		`SELECT count(*)::int, (count(*) FILTER (WHERE marker = $1))::int FROM uzi_test_harness.run_marker`,
		want).Scan(&rows, &matching); err != nil {
		return fmt.Errorf("refusing to run: %s is set but uzi_test_harness.run_marker is unreadable: %w", pcRunMarkerEnv, err)
	}
	if rows != 1 || matching != 1 {
		return fmt.Errorf("refusing to run: uzi_test_harness.run_marker must hold exactly one row equal to %s (rows %d, matching %d)", pcRunMarkerEnv, rows, matching)
	}
	return nil
}

// pcPreflightCheck verifies, in order, the throwaway marker row, the run marker (when
// UZI_EVIDENCE_RUN_MARKER is set), the retained seed size and the retained evidence owner. It returns the seed's run count and the owner's id.
func pcPreflightCheck(ctx context.Context, q rowQuerier) (seedRuns int64, owner uuid.UUID, err error) {
	var markers int
	if err := q.QueryRow(ctx,
		`SELECT count(*)::int FROM uzi_test_harness.database_marker WHERE marker = 'recovery-reset-v1'`).Scan(&markers); err != nil {
		return 0, uuid.Nil, fmt.Errorf("refusing to run: uzi_test_harness.database_marker unreadable: %w; initialise a throwaway database with e2e/test-database-marker.sql", err)
	}
	if markers != 1 {
		return 0, uuid.Nil, fmt.Errorf("refusing to run: uzi_test_harness.database_marker lacks recovery-reset-v1 (count %d)", markers)
	}
	if err := pcCheckRunMarker(ctx, q); err != nil {
		return 0, uuid.Nil, err
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM runs`).Scan(&seedRuns); err != nil {
		return 0, uuid.Nil, fmt.Errorf("count seed: %w", err)
	}
	if seedRuns < 100000 {
		return 0, uuid.Nil, fmt.Errorf("the evidence seed is absent (runs=%d); run the store harness first with UZI_EVIDENCE_KEEP=1", seedRuns)
	}
	if err := q.QueryRow(ctx, `SELECT id FROM users WHERE email = 'evid-0001@e2e'`).Scan(&owner); err != nil {
		return 0, uuid.Nil, fmt.Errorf("the retained evidence owner evid-0001@e2e is absent; run the store harness with UZI_EVIDENCE_KEEP=1: %w", err)
	}
	return seedRuns, owner, nil
}

// pcPreflight runs on a plain connection before anything is written: it fails, never skips,
// unless the database carries the throwaway marker row, the retained seed and its largest owner.
func pcPreflight(t *testing.T, dsn string) (int64, uuid.UUID) {
	t.Helper()
	if dsn == "" {
		t.Fatal("UZI_TEST_DATABASE_URL not set; the evidence harness needs the retained throwaway database")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("preflight connect: %v", err)
	}
	defer func() { _ = c.Close(ctx) }()
	seedRuns, owner, err := pcPreflightCheck(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return seedRuns, owner
}

// pcSnapshotMeta checks a stored-document read: a non-null snapshot object whose stale is present
// and false and whose generated_at parses and equals want. A missing member and an explicit null
// are both refused.
func pcSnapshotMeta(body string, want time.Time) error {
	// encoding/json matches struct field names case-insensitively, so decode to raw maps and look
	// the exact-case keys up by hand.
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	rawSnap, ok := top["snapshot"]
	if !ok || string(rawSnap) == "null" {
		return errors.New("200 without a snapshot member")
	}
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(rawSnap, &snap); err != nil || snap == nil {
		return fmt.Errorf("snapshot is not an object: %v", err)
	}
	rawStale, ok := snap["stale"]
	if !ok || string(rawStale) == "null" {
		return errors.New("snapshot.stale missing or null")
	}
	var stale bool
	if err := json.Unmarshal(rawStale, &stale); err != nil {
		return fmt.Errorf("snapshot.stale: %w", err)
	}
	if stale {
		return errors.New("snapshot.stale is true")
	}
	rawGen, ok := snap["generated_at"]
	if !ok || string(rawGen) == "null" {
		return errors.New("snapshot.generated_at missing or null")
	}
	var genAt string
	if err := json.Unmarshal(rawGen, &genAt); err != nil {
		return fmt.Errorf("snapshot.generated_at: %w", err)
	}
	got, err := time.Parse(time.RFC3339, genAt)
	if err != nil {
		return fmt.Errorf("snapshot.generated_at %q: %w", genAt, err)
	}
	if !got.Equal(want) {
		return fmt.Errorf("snapshot.generated_at = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	return nil
}

// pcSnapRead is the outcome of n stored-document reads. durs and size cover only the reads whose
// 200 body passed pcSnapshotMeta; errs holds every rejected body.
type pcSnapRead struct {
	durs   []time.Duration
	counts map[string]int
	size   int
	errs   []error
}

func pcSnapshotReads(do func() pcReq, n int, want time.Time) pcSnapRead {
	res := pcSnapRead{counts: map[string]int{}}
	for i := 0; i < n; i++ {
		r := do()
		res.counts[pcClass(r)]++
		if r.status != http.StatusOK {
			continue
		}
		if err := pcSnapshotMeta(r.body, want); err != nil {
			res.errs = append(res.errs, fmt.Errorf("request %d: %w", i+1, err))
			continue
		}
		res.durs = append(res.durs, r.dur)
		res.size = len(r.body)
	}
	return res
}

// pcBuildDeps are the seams of pcBuildOnce; a nil func takes the production behaviour.
type pcBuildDeps struct {
	sessionPID    func(ctx context.Context, snap *store.AnalyticsSnapshot) (int64, error)
	publish       func(ctx context.Context, s *store.AnalyticsPrecomputeSession, section string, counter int64, at time.Time, docs []store.AnalyticsPrecomputedDoc) error
	before, after func(i int, key string)
	onPID         func(pid int64)
}

type pcBuildResult struct {
	total, open, run, publish time.Duration
	perVariant                []time.Duration
	docs                      []store.AnalyticsPrecomputedDoc
	pid                       int64
	err                       error
}

// pcSessionPID returns the backend pid of the connection the snapshot runs on, read inside the
// snapshot itself. A gauge-style failure and a fatal one are both errors here.
func pcSessionPID(ctx context.Context, snap *store.AnalyticsSnapshot) (int64, error) {
	var pid int64
	gaugeErr, err := snap.Savepoint(ctx, func(ctx context.Context, _ *store.Queries, db store.DBTX) error {
		return db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid)
	})
	if jerr := errors.Join(gaugeErr, err); jerr != nil {
		return 0, fmt.Errorf("session pid: %w", jerr)
	}
	if pid == 0 {
		return 0, errors.New("session pid: backend pid is 0")
	}
	return pid, nil
}

// pcBuildOnce runs one full generation on a fresh session: open, RunBuild, Publish, Close.
func pcBuildOnce(ctx context.Context, pool *pgxpool.Pool, now time.Time, d pcBuildDeps) pcBuildResult {
	keys := AllTimeSpendKeys()
	var res pcBuildResult
	res.perVariant = make([]time.Duration, len(keys))
	starts := make([]time.Time, len(keys))
	allTimeSpendBeforeVariant = func(i int, key string) error {
		starts[i-1] = time.Now()
		if d.before != nil {
			d.before(i, key)
		}
		return nil
	}
	allTimeSpendAfterVariant = func(i int, key string) error {
		res.perVariant[i-1] = time.Since(starts[i-1])
		if d.after != nil {
			d.after(i, key)
		}
		return nil
	}
	defer func() { allTimeSpendBeforeVariant, allTimeSpendAfterVariant = nil, nil }()
	sessionPID := d.sessionPID
	if sessionPID == nil {
		sessionPID = pcSessionPID
	}
	// Open, RunBuild and Publish share one 10 minute bound, matching the scheduler's
	// defaultBuildBound (internal/analyticsprecompute, unexported, so mirrored here).
	bctx0, bcancel := context.WithTimeout(ctx, pcBuildBound)
	defer bcancel()
	t0 := time.Now()
	s, ok, oerr := store.OpenAnalyticsPrecomputeSession(bctx0, pool)
	res.open = time.Since(t0)
	if oerr != nil || !ok {
		res.err = fmt.Errorf("open session ok=%v err=%v", ok, oerr)
		return res
	}
	var counter int64
	t1 := time.Now()
	res.err = s.RunBuild(bctx0, func(bctx context.Context, snap *store.AnalyticsSnapshot, c int64) error {
		pid, perr := sessionPID(bctx, snap)
		if perr != nil {
			return perr
		}
		res.pid = pid
		if d.onPID != nil {
			d.onPID(pid)
		}
		counter = c
		var berr error
		res.docs, berr = BuildAllTimeSpendDocs(bctx, snap, now)
		return berr
	})
	res.run = time.Since(t1)
	if res.err == nil {
		publish := d.publish
		if publish == nil {
			publish = func(ctx context.Context, s *store.AnalyticsPrecomputeSession, section string, counter int64, at time.Time, docs []store.AnalyticsPrecomputedDoc) error {
				return s.Publish(ctx, section, counter, at, docs)
			}
		}
		t2 := time.Now()
		res.err = publish(bctx0, s, AllTimeSpendSection, counter, now, res.docs)
		res.publish = time.Since(t2)
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, _ = s.Close(cctx)
	cancel()
	res.total = time.Since(t0)
	return res
}

// pcCoverage returns the run counts by fold state of the folder-eligible runs.
func pcCoverage(ctx context.Context, pool *pgxpool.Pool) (runs, eligible, noState, stale, fresh int64, err error) {
	err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs),
	    count(*) FILTER (WHERE `+pcEligible+`),
	    count(*) FILTER (WHERE `+pcEligible+` AND fs.run_id IS NULL),
	    count(*) FILTER (WHERE `+pcEligible+` AND fs.stale),
	    count(*) FILTER (WHERE `+pcEligible+` AND fs.run_id IS NOT NULL AND NOT fs.stale)
	  FROM runs r LEFT JOIN run_usage_fold_state fs ON fs.run_id = r.id`).Scan(&runs, &eligible, &noState, &stale, &fresh)
	return
}

type pcReq struct {
	status int
	body   string
	dur    time.Duration
}

func pcClass(r pcReq) string {
	switch {
	case r.status == http.StatusOK:
		return "200"
	case r.status == http.StatusServiceUnavailable && strings.Contains(r.body, "timed out"):
		return "503-timeout"
	case r.status == http.StatusServiceUnavailable && strings.Contains(r.body, "busy"):
		return "503-busy"
	case r.status == http.StatusServiceUnavailable && strings.Contains(r.body, "pending"):
		return "503-snapshot-pending"
	}
	return fmt.Sprintf("other-%d", r.status)
}

func pcCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

func TestAnalyticsPrecomputeEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_PRECOMPUTE_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_PRECOMPUTE_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	seedRuns, top := pcPreflight(t, dsn)
	h, router, pool := cliLiveDB(t)
	ctx := context.Background()
	prod, err := store.OpenPool(ctx, dsn, store.WithMaxConns(20))
	if err != nil {
		t.Fatalf("open production-sized pool: %v", err)
	}
	t.Cleanup(prod.Close)
	h.analyticsDeps = newAnalyticsDeps(prod, 0)
	h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	now, err := time.Parse(time.RFC3339, pcNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	h.now = func() time.Time { return now }

	var logFile *os.File
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		logFile, err = os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = logFile.Close() })
	}
	logf := func(format string, a ...any) {
		line := pcPrefix + fmt.Sprintf(format, a...)
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
		t.Log(line)
	}

	var topRuns int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE user_id = $1`, top).Scan(&topRuns); err != nil {
		t.Fatal(err)
	}
	admin := cliSeedUser(t, pool, true)
	t.Cleanup(func() { cliMustExec(t, pool, `DELETE FROM users WHERE id = $1`, admin) })
	ownerJWT, adminJWT := cliMintJWT(t, pool, top), cliMintJWT(t, pool, admin)
	keys := AllTimeSpendKeys()
	logf("SETUP seed_runs=%d largest_owner=%s owner_runs=%d variants=%d pool_max_conns=%d handler_clock=%s snapshot_interval=%s",
		seedRuns, top, topRuns, len(keys), prod.Config().MaxConns, pcNowRFC, h.cfg.AnalyticsSnapshotInterval)

	// Step 1: fold coverage.
	report := func(label string) {
		runs, elig, none, stale, fresh, cerr := pcCoverage(ctx, prod)
		if cerr != nil {
			t.Fatalf("coverage: %v", cerr)
		}
		pct := 0.0
		if elig > 0 {
			pct = 100 * float64(fresh) / float64(elig)
		}
		logf("FOLD-COVERAGE %s runs=%d eligible=%d no_state=%d stale=%d folded=%d folded_pct=%.1f", label, runs, elig, none, stale, fresh, pct)
	}
	report("before")
	sectionsOnly := os.Getenv("UZI_PRECOMPUTE_EVIDENCE_SECTIONS_ONLY") == "1"
	if sectionsOnly {
		pcSectionsPhase(t, ctx, prod, now, logf)
		return
	}
	if os.Getenv("UZI_PRECOMPUTE_EVIDENCE_FOLD") == "1" {
		deadline := 40 * time.Minute
		if v := os.Getenv("UZI_PRECOMPUTE_EVIDENCE_FOLD_DEADLINE"); v != "" {
			d, derr := time.ParseDuration(v)
			if derr != nil {
				t.Fatalf("UZI_PRECOMPUTE_EVIDENCE_FOLD_DEADLINE: %v", derr)
			}
			deadline = d
		}
		fctx, cancel := context.WithTimeout(ctx, deadline)
		folder := store.NewUsageFolder(prod, store.UsageFolderOptions{})
		start := time.Now()
		var passes, total int64
		var longest time.Duration
		zero := 0
		for fctx.Err() == nil {
			passes++
			ps := time.Now()
			n, perr := folder.Pass(fctx)
			if d := time.Since(ps); d > longest {
				longest = d
			}
			total += n
			if passes%20 == 0 || perr != nil {
				logf("FOLD-PROGRESS pass=%d folded_total=%d elapsed=%s err=%v", passes, total, time.Since(start).Round(time.Second), perr)
			}
			if n == 0 {
				if zero++; zero >= 3 {
					break
				}
			} else {
				zero = 0
			}
		}
		deadlineHit := fctx.Err() != nil
		cancel()
		logf("FOLD-RESULT passes=%d folded=%d wall=%s longest_pass=%s deadline_hit=%v", passes, total, time.Since(start).Round(time.Second), longest.Round(time.Millisecond), deadlineHit)
		report("after")
		// A partial fold would measure a mixed state: require full coverage of the eligible runs.
		if _, elig, none, stale, _, cerr := pcCoverage(ctx, prod); cerr != nil {
			t.Fatalf("coverage: %v", cerr)
		} else if none != 0 || stale != 0 {
			t.Fatalf("BLOCKED: fold incomplete: eligible=%d no_state=%d stale=%d (deadline_hit=%v); measure nothing until every eligible run is folded", elig, none, stale, deadlineHit)
		}
	}

	// buildOnce runs one full generation (pcBuildOnce) and publishes the build backend's pid, read
	// inside the build's own snapshot, for the during-build probe. The pid is reset before each build.
	var buildPID atomic.Int64
	buildOnce := func(before, after func(i int, key string)) pcBuildResult {
		buildPID.Store(0)
		return pcBuildOnce(ctx, prod, now, pcBuildDeps{before: before, after: after, onPID: func(p int64) { buildPID.Store(p) }})
	}

	// Step 2: full build time.
	for b := 1; b <= pcEnvInt("UZI_PRECOMPUTE_EVIDENCE_BUILDS", 2); b++ {
		r := buildOnce(nil, nil)
		if r.err != nil {
			t.Fatalf("build %d: %v", b, r.err)
		}
		var sizes []int
		var sum int
		for _, d := range r.docs {
			sizes = append(sizes, len(d.Document))
			sum += len(d.Document)
		}
		sort.Ints(sizes)
		logf("BUILD rep=%d total=%.2fs open=%.1fms run_build=%.2fs publish=%.1fms backend_pid=%d docs=%d bytes_total=%d bytes_min=%d bytes_max=%d",
			b, r.total.Seconds(), pcMs(r.open), r.run.Seconds(), pcMs(r.publish), r.pid, len(r.docs), sum, sizes[0], sizes[len(sizes)-1])
		logf("BUILD rep=%d per-variant %s", b, pcStats(r.perVariant))
		for i, d := range r.perVariant {
			logf("BUILD rep=%d variant=%d key=%s ms=%.1f bytes=%d", b, i+1, keys[i], pcMs(d), len(r.docs[i].Document))
		}
	}

	// Step 3: snapshot read latency through the router.
	snapN := pcEnvInt("UZI_PRECOMPUTE_EVIDENCE_SNAP_N", 30)
	snapPaths := []string{
		"/api/admin/analytics/spend?window=all",
		"/api/admin/analytics/spend?window=all&" + keys[0],
		"/api/admin/analytics/spend?window=all&" + keys[len(keys)/2],
		"/api/admin/analytics/spend?window=all&" + keys[len(keys)-1],
	}
	do := func(path, jwt string) pcReq {
		start := time.Now()
		rec := cookieReq(t, router, http.MethodGet, path, jwt, "")
		return pcReq{status: rec.Code, body: rec.Body.String(), dur: time.Since(start)}
	}
	for _, p := range snapPaths {
		do(p, adminJWT) // warm-up, not reported
		res := pcSnapshotReads(func() pcReq { return do(p, adminJWT) }, snapN, now)
		logf("SNAPSHOT-READ path=%s statuses[%s] bytes=%d %s", p, pcCounts(res.counts), res.size, pcStats(res.durs))
		for _, err := range res.errs {
			t.Errorf("snapshot read %s: %v", p, err)
		}
		if res.counts["200"] != snapN {
			t.Errorf("snapshot read %s: %d of %d answered 200", p, res.counts["200"], snapN)
		}
	}

	// Step 4: live latency, idle.
	liveN := pcEnvInt("UZI_PRECOMPUTE_EVIDENCE_LIVE_N", 12)
	type liveScope struct{ name, path, jwt string }
	scopes := []liveScope{
		{"admin-all-users-30d", "/api/admin/analytics/spend?window=30d", adminJWT},
		{"owner-30d", "/api/analytics/spend?window=30d", ownerJWT},
	}
	for _, sc := range scopes {
		do(sc.path, sc.jwt)
		counts := map[string]int{}
		var durs []time.Duration
		for i := 0; i < liveN; i++ {
			r := do(sc.path, sc.jwt)
			counts[pcClass(r)]++
			if r.status == http.StatusOK {
				durs = append(durs, r.dur)
			}
		}
		logf("LIVE-IDLE scope=%s statuses[%s] %s", sc.name, pcCounts(counts), pcStats(durs))
	}

	// Step 5: live latency while a build runs. Sampling opens at beforeVariant(2) and closes at
	// afterVariant(24). Before each request the build backend is probed in pg_stat_activity (from
	// another pooled connection) and the request is issued only when it is state='active'; a probe
	// that finds it in any other state is counted as skipped and no request is made. Only issued
	// requests are reported. The build can still end between the probe and the request.
	type duringSample struct {
		scope string
		r     pcReq
	}
	started, stop := make(chan struct{}), make(chan struct{})
	var startedOnce, stopOnce atomic.Bool
	done := make(chan pcBuildResult, 1)
	go func() {
		done <- buildOnce(func(i int, _ string) {
			if i == 2 && startedOnce.CompareAndSwap(false, true) {
				close(started)
			}
		}, func(i int, _ string) {
			if i == len(keys)-1 && stopOnce.CompareAndSwap(false, true) {
				close(stop)
			}
		})
	}()
	var samples []duringSample
	var build pcBuildResult
	finished := false
	skipped := map[string]int{}
	// Wait for the window to open (or the build to end first).
	select {
	case <-started:
	case build = <-done:
		finished = true
	}
sampling:
	for !finished {
		select {
		case <-stop:
			break sampling
		case build = <-done:
			finished = true
			break sampling
		default:
		}
		sc := scopes[len(samples)%2] // by issued samples, so skipped probes cannot starve a scope
		state := "unknown"
		if pid := buildPID.Load(); pid != 0 {
			if qerr := prod.QueryRow(ctx, `SELECT coalesce((SELECT state FROM pg_stat_activity WHERE pid = $1), 'gone')`, pid).Scan(&state); qerr != nil {
				state = "error"
			}
		}
		if state != "active" {
			skipped[state]++
			time.Sleep(20 * time.Millisecond)
			continue
		}
		samples = append(samples, duringSample{scope: sc.name, r: do(sc.path, sc.jwt)})
	}
	if !finished {
		build = <-done
	}
	if build.err != nil {
		t.Errorf("during-build: build failed: %v", build.err)
	}
	nSkipped := 0
	for _, n := range skipped {
		nSkipped += n
	}
	logf("DURING-BUILD build total=%.2fs run_build=%.2fs backend_pid=%d issued=%d skipped_non_active=%d skipped_states[%s]",
		build.total.Seconds(), build.run.Seconds(), build.pid, len(samples), nSkipped, pcCounts(skipped))
	for _, sc := range append(scopes, liveScope{name: "all-scopes"}) {
		counts := map[string]int{}
		var ok []time.Duration
		n := 0
		for _, s := range samples {
			if sc.name != "all-scopes" && s.scope != sc.name {
				continue
			}
			n++
			counts[pcClass(s.r)]++
			if s.r.status == http.StatusOK {
				ok = append(ok, s.r.dur)
			}
		}
		logf("DURING-BUILD scope=%s issued=%d statuses[%s] ok: %s", sc.name, n, pcCounts(counts), pcStats(ok))
		if n == 0 {
			t.Errorf("DURING-BUILD scope=%s: no request was issued against an active build backend; the during-build window was not observed", sc.name)
		}
	}
	for i, s := range samples {
		logf("DURING-BUILD sample=%d scope=%s class=%s ms=%.1f", i+1, s.scope, pcClass(s.r), pcMs(s.r.dur))
	}
	if os.Getenv("UZI_PRECOMPUTE_EVIDENCE_SECTIONS") != "0" {
		pcSectionsPhase(t, ctx, prod, now, logf)
	}
}

// pcRecordHandler collects slog records so the scheduler's own log lines can be re-logged.
type pcRecordHandler struct {
	mu   *sync.Mutex
	recs *[]string
}

func (h pcRecordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h pcRecordHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool { fmt.Fprintf(&b, " %s=%v", a.Key, a.Value); return true })
	h.mu.Lock()
	*h.recs = append(*h.recs, b.String())
	h.mu.Unlock()
	return nil
}
func (h pcRecordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h pcRecordHandler) WithGroup(string) slog.Handler      { return h }

// pcSectionsPhase is the final phase: one production scheduler pass over every stored section.
func pcSectionsPhase(t *testing.T, ctx context.Context, prod *pgxpool.Pool, seed time.Time, logf func(string, ...any)) {
	t.Helper()
	if _, err := prod.Exec(ctx, `DELETE FROM analytics_precomputed_docs`); err != nil {
		t.Fatalf("empty docs: %v", err)
	}
	if _, err := prod.Exec(ctx, `DELETE FROM analytics_precomputed_section_state`); err != nil {
		t.Fatalf("empty section state: %v", err)
	}
	sections := AllTimeSections(0)
	total := 0
	for _, sec := range sections {
		total += len(sec.Keys)
	}
	var mu sync.Mutex
	var recs []string
	prev := slog.Default()
	slog.SetDefault(slog.New(pcRecordHandler{mu: &mu, recs: &recs}))
	restored := false
	restore := func() {
		if !restored {
			restored = true
			slog.SetDefault(prev)
		}
	}
	defer restore()

	start := time.Now()
	clk := func() time.Time { return seed.Add(time.Since(start)) }
	sch := analyticsprecompute.NewWithClock(prod, 4*time.Hour, sections, clk)
	sch.Start(ctx)
	t0 := time.Now()
	if _, err := sch.Pass(ctx); err != nil {
		t.Fatalf("pass: %v", err)
	}
	sch.Wait()
	elapsed := time.Since(t0)
	sch.Stop()
	restore()

	mu.Lock()
	lines := append([]string(nil), recs...)
	mu.Unlock()
	for _, l := range lines {
		logf("SECTIONS-PASS log %s", l)
	}
	var unpublished []string
	for _, sec := range sections {
		st, err := store.ReadAnalyticsPrecomputeStatus(ctx, prod, sec.Name, sec.Keys)
		if err != nil {
			t.Errorf("status %s: %v", sec.Name, err)
			unpublished = append(unpublished, sec.Name+"(status unreadable)")
			continue
		}
		logf("SECTIONS-PASS status section=%s present=%d/%d oldest_generated_at=%s failure_count=%d", sec.Name, st.Present, len(sec.Keys), st.OldestGeneratedAt.Format(time.RFC3339), st.FailureCount)
		if st.Present != int64(len(sec.Keys)) {
			unpublished = append(unpublished, fmt.Sprintf("%s(%d/%d keys)", sec.Name, st.Present, len(sec.Keys)))
		}
	}
	// The evaluation (INCOMPLETE, OVER-BUDGET, COMPLETE) is pcFinishSectionsPass, unit-tested untagged.
	pcFinishSectionsPass(pcReporter{t: t, logf: logf}, elapsed, unpublished, len(sections), total, pcBuildBound)
}

// pcReporter adapts the test and its prefixed, file-appending logf to the gate's reporter.
type pcReporter struct {
	t    *testing.T
	logf func(string, ...any)
}

func (r pcReporter) Errorf(format string, args ...any) {
	r.t.Helper()
	r.t.Errorf(format, args...)
}

func (r pcReporter) Logf(format string, args ...any) { r.logf(format, args...) }
