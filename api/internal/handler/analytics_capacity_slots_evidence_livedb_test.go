//go:build analyticsevidence

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/analytics"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893 (m3): the PRD section 4 "Resource bounds" measurement of the sampled worker slots on
// the Capacity route. A measurement harness, not a gate: compiled only with -tags analyticsevidence
// and run only with UZI_CAPACITY_SLOTS_EVIDENCE=1. Run it against the retained store evidence seed
// (TestAnalyticsPlanEvidenceLiveDB in internal/store with UZI_EVIDENCE_KEEP=1), then run the stored
// pass test of analytics_capacity_slots_storedpass_evidence_livedb_test.go:
//
//	cd api && UZI_CAPACITY_SLOTS_EVIDENCE=1 UZI_TEST_DATABASE_URL='postgres://...' \
//	  UZI_EVIDENCE_LOG=/abs/path/slots-evidence.log \
//	  go test -tags analyticsevidence -count=1 -v -p 1 -timeout 120m \
//	  -run 'TestAnalyticsCapacitySlotsEvidenceLiveDB$' ./internal/handler
//
// It fails first (pcPreflight) unless the database carries the throwaway marker row, the seed of at
// least 100000 runs and the owner evid-0001@e2e, and only then migrates, seeds and measures.
//
// What it does, in order:
//
//  1. Seeds worker_capacity_samples (once; reused when the row count matches). 500 workers x 90
//     days: ten workers for each of evid-0002@e2e .. evid-0051@e2e, plus ten workers for evid-0001@e2e
//     x 365 days, on the five-minute grid (date_bin origin 2000-01-01Z) counting back from the pinned
//     clock pcNowRFC. Chunked INSERT ... SELECT FROM generate_series in bucket_start, worker_id order,
//     so the heap order is the sampler's. A deterministic hash of worker and grid point picks the mix
//     (about 85% online, 10% offline, 5% stale; about 5% unattributed; about 1% NULL cap; cap 4 to 8;
//     occupancy sometimes over the cap; a few ephemeral and isolated-lane workers). Then VACUUM
//     (ANALYZE) and a row count, table plus index size and docker system df.
//  2. Checks that the top owner's window=all calendar starts at or before the first sample.
//  3. Seven cases through the mounted router: owner 7d, 30d, 90d and window=all, admin all-users 7d,
//     30d and 90d. Each has one warm-up request (the first, not counted) and at least
//     UZI_EVIDENCE_RUNS timed requests. A response counts only when it is 200 with a non-null slots
//     object and at least one bucket with sampled_slots > 0; anything else is fatal. Per case it logs
//     n, median, p95 (nearest rank, pcRank), max, bytes and the in-scope sample count. The median is
//     the nearest-rank 50th percentile, which for an even n is the LOWER of the two middle values.
//  4. Per case, EXPLAIN (ANALYZE, FORMAT JSON) of the slots statement with the same parameters in a
//     production snapshot (force_custom_plan, jit off): Workers Launched, execution time, index names.
//  5. Per admin case, the slots statement alone with max_parallel_workers_per_gather = 0, on a
//     stored-build snapshot (10 minute statement timeout, so a slow figure is still a figure).
//     Informational: parallel workers may be unavailable under load.
//  6. One informational concurrent case: four simultaneous admin 90d requests.
//  7. The reader's own time for the stored build: the slots statement on the admin all-users
//     window=all bounds, on a stored-build snapshot.
//
// Every case ends in PASS (p95 at most 4 s) or MISS, and the test fails at the end if any missed,
// but only a FULL run can pass: UZI_EVIDENCE_RUNS of at least 20, UZI_SLOTS_EVIDENCE_SCALE 1 and a
// table holding exactly the 14,011,200 planned rows. Any other run is a SMOKE run: its CASE and
// VERDICT lines say SMOKE, never PASS or MISS, no PRD pass is claimed, and the bound does not fail
// the test.
// The handler clock is pinned at pcNowRFC, the history retention is off (the route's default
// without UZI_HISTORY_RETENTION). Every line starts with "SLOTS-EVIDENCE".
//
// Environment:
//
//	UZI_CAPACITY_SLOTS_EVIDENCE=1      required
//	UZI_TEST_DATABASE_URL              the throwaway database
//	UZI_EVIDENCE_LOG                   absolute path, appended
//	UZI_EVIDENCE_RUNS                  timed requests per case (default 20)
//	UZI_SLOTS_EVIDENCE_SCALE           multiplies the days of every worker (default 1.0), for smoke runs
//	UZI_SLOTS_EVIDENCE_RESEED          unset: reuse when the row count matches, else truncate and reseed;
//	                                   0: always reuse what is there (it must not be empty); 1: always reseed
const (
	slotsEvPrefix = "SLOTS-EVIDENCE "

	slotsEvGridPerDay      = 288 // five-minute grid points per day
	slotsEvFleetOwners     = 50  // evid-0002@e2e .. evid-0051@e2e
	slotsEvWorkersPerOwner = 10
	slotsEvFleetDays       = 90
	slotsEvTopDays         = 365
	slotsEvChunkDays       = 2 // one INSERT statement per this many days of grid points

	// slotsEvP95Limit is the PRD pass bound for every live case.
	slotsEvP95Limit = 4 * time.Second

	// slotsEvFullRows is the PRD seed: 500 workers x 90 days plus 10 workers x 365 days.
	slotsEvFullRows = 14_011_200
	// slotsEvMinRuns is the fewest timed requests per case a PASS verdict rests on.
	slotsEvMinRuns = 20
)

// slotsEvSeedSQL inserts the grid points k = $9 .. LEAST($10, points) (k counts back from $8 in
// five-minute steps) of every worker passed as arrays, in bucket_start, worker_id order. Every
// field is a deterministic function of the worker id and k through hashtextextended.
const slotsEvSeedSQL = `
WITH w AS (
    SELECT t.id, t.uid, t.pts, t.cap_base, t.kind, t.eph, t.iso
    FROM unnest($1::uuid[], $2::uuid[], $3::int[], $4::int[], $5::text[], $6::bool[], $7::bool[])
         AS t(id, uid, pts, cap_base, kind, eph, iso)
), p AS (
    SELECT w.id, w.uid, w.cap_base, w.kind, w.eph, w.iso,
           $8::timestamptz - g.k * interval '5 minutes' AS bucket_start,
           w.id::text || ':' || g.k::text AS hk
    FROM w CROSS JOIN LATERAL generate_series($9::int, LEAST($10::int, w.pts)) AS g(k)
), h AS (
    SELECT p.*,
           ((hashtextextended(p.hk, 1) & 2147483647) % 100)::int  AS r_fresh,
           ((hashtextextended(p.hk, 2) & 2147483647) % 1000)::int AS r_cap,
           ((hashtextextended(p.hk, 3) & 2147483647) % 100)::int  AS r_attr,
           ((hashtextextended(p.hk, 4) & 2147483647) % 100)::int  AS r_over,
           ((hashtextextended(p.hk, 5) & 2147483647) % 1000)::int AS r_ord,
           ((hashtextextended(p.hk, 6) & 2147483647) % 4)::int    AS r_x,
           ((hashtextextended(p.hk, 7) & 2147483647) % 5)::int    AS r_chat,
           ((hashtextextended(p.hk, 8) & 2147483647) % 30)::int   AS r_obs
    FROM p
), c AS (
    SELECT h.*,
           CASE WHEN h.r_fresh < 85 THEN 'online' WHEN h.r_fresh < 95 THEN 'offline' ELSE 'stale' END AS freshness,
           CASE WHEN h.r_cap < 10 THEN NULL ELSE h.cap_base END AS cap,
           CASE WHEN h.r_attr < 5 THEN 'unavailable' ELSE 'owner' END AS attribution,
           h.bucket_start + h.r_obs * interval '1 second' AS observed_at
    FROM h
)
INSERT INTO worker_capacity_samples (
    worker_id, bucket_start, user_id, observed_at, freshness, last_heartbeat_at,
    worker_kind, ephemeral, isolated_lane, max_concurrent_runs, max_cross_check_slots,
    attribution, ordinary_active, cross_check_lane_active, chat_active)
SELECT c.id, c.bucket_start, c.uid, c.observed_at, c.freshness,
       CASE c.freshness
            WHEN 'online' THEN c.observed_at - interval '5 seconds'
            WHEN 'stale' THEN c.observed_at - interval '10 minutes'
            ELSE CASE WHEN c.r_obs % 2 = 0 THEN NULL ELSE c.observed_at - interval '1 hour' END
       END,
       c.kind, c.eph, c.iso, c.cap,
       CASE WHEN c.cap IS NULL THEN NULL ELSE 1 + c.r_x % 2 END,
       c.attribution,
       CASE WHEN c.attribution = 'owner' THEN
            CASE WHEN c.r_over < 3 THEN COALESCE(c.cap, c.cap_base) + 1 + c.r_ord % 2
                 ELSE c.r_ord % (COALESCE(c.cap, c.cap_base) + 1) END
       END,
       CASE WHEN c.attribution = 'owner' THEN (c.r_x = 0)::int END,
       CASE WHEN c.attribution = 'owner' THEN (c.r_chat = 0)::int END
FROM c
ORDER BY c.bucket_start, c.id`

// slotsEvWorker is one seeded worker. points is how many grid points back from the clock it has.
type slotsEvWorker struct {
	id, user  uuid.UUID
	points    int
	capBase   int
	kind      string
	ephemeral bool
	isolated  bool
}

// slotsEvPlan is the whole seed: the workers and the expected row count.
type slotsEvPlan struct {
	workers   []slotsEvWorker
	fleetDays int
	topDays   int
	total     int64
}

// slotsEvDays scales a day count, never below one day.
func slotsEvDays(base int, scale float64) int {
	return max(1, int(math.Round(float64(base)*scale)))
}

func slotsEvScale() (float64, error) {
	v := os.Getenv("UZI_SLOTS_EVIDENCE_SCALE")
	if v == "" {
		return 1, nil
	}
	var s float64
	if _, err := fmt.Sscanf(v, "%g", &s); err != nil || s <= 0 || math.IsNaN(s) || math.IsInf(s, 0) {
		return 0, fmt.Errorf("UZI_SLOTS_EVIDENCE_SCALE = %q, want a positive number", v)
	}
	return s, nil
}

// slotsEvBuildPlan assigns ten fresh random worker ids to each of the fifty fleet owners (90 days,
// scaled) and to the top owner (365 days, scaled), and returns the expected row total. The owners
// are looked up by email and any missing one is an error.
func slotsEvBuildPlan(ctx context.Context, pool *pgxpool.Pool, top uuid.UUID, scale float64) (slotsEvPlan, error) {
	plan := slotsEvPlan{fleetDays: slotsEvDays(slotsEvFleetDays, scale), topDays: slotsEvDays(slotsEvTopDays, scale)}
	owners := make([]uuid.UUID, 0, slotsEvFleetOwners)
	for i := 2; i < 2+slotsEvFleetOwners; i++ {
		email := fmt.Sprintf("evid-%04d@e2e", i)
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, email).Scan(&id); err != nil {
			return plan, fmt.Errorf("fleet owner %s: %w", email, err)
		}
		owners = append(owners, id)
	}
	add := func(user uuid.UUID, days int) {
		for range slotsEvWorkersPerOwner {
			i := len(plan.workers)
			kind := "external"
			if i%3 == 0 {
				kind = "hosted"
			}
			plan.workers = append(plan.workers, slotsEvWorker{
				id: uuid.New(), user: user, points: days * slotsEvGridPerDay, capBase: 4 + (i*7)%5,
				kind: kind, ephemeral: i%25 == 0, isolated: i%25 == 1,
			})
			plan.total += int64(days) * slotsEvGridPerDay
		}
	}
	for _, o := range owners {
		add(o, plan.fleetDays)
	}
	add(top, plan.topDays)
	return plan, nil
}

// slotsEvOnGrid reports whether t is a five-minute grid point (a multiple of five minutes from the
// date_bin origin 2000-01-01Z), so the seeded points are the sampler's.
func slotsEvOnGrid(t time.Time) bool {
	return t.Sub(capacitySlotGridOrigin)%capacitySlotGrid == 0
}

// slotsEvSeed inserts the plan, oldest grid points first, one bounded statement per
// slotsEvChunkDays days.
func slotsEvSeed(ctx context.Context, pool *pgxpool.Pool, plan slotsEvPlan, now time.Time, logf func(string, ...any)) error {
	n := len(plan.workers)
	ids, users := make([]string, n), make([]string, n)
	pts, caps, kinds := make([]int32, n), make([]int32, n), make([]string, n)
	eph, iso := make([]bool, n), make([]bool, n)
	maxPts := 0
	for i, w := range plan.workers {
		ids[i], users[i], pts[i], caps[i], kinds[i], eph[i], iso[i] = w.id.String(), w.user.String(), int32(w.points), int32(w.capBase), w.kind, w.ephemeral, w.isolated //nolint:gosec // G115: a day count times 288, far below int32
		maxPts = max(maxPts, w.points)
	}
	chunk := slotsEvChunkDays * slotsEvGridPerDay
	start := time.Now()
	var rows int64
	statements := 0
	for hi := maxPts; hi >= 1; hi -= chunk {
		lo := max(1, hi-chunk+1)
		tag, err := pool.Exec(ctx, slotsEvSeedSQL, ids, users, pts, caps, kinds, eph, iso, now, lo, hi)
		if err != nil {
			return fmt.Errorf("seed grid points %d..%d: %w", lo, hi, err)
		}
		rows += tag.RowsAffected()
		statements++
		if statements%20 == 0 {
			logf("SEED progress statements=%d rows=%d of=%d elapsed=%s", statements, rows, plan.total, time.Since(start).Round(time.Second))
		}
	}
	logf("SEED inserted rows=%d expected=%d statements=%d wall=%s", rows, plan.total, statements, time.Since(start).Round(time.Second))
	if rows != plan.total {
		return fmt.Errorf("seed inserted %d rows, want %d", rows, plan.total)
	}
	return nil
}

// slotsEvEnsureSeed reuses or builds the sample seed per UZI_SLOTS_EVIDENCE_RESEED (see the file
// comment). A seed it builds is followed by VACUUM (ANALYZE).
func slotsEvEnsureSeed(ctx context.Context, pool *pgxpool.Pool, plan slotsEvPlan, now time.Time, logf func(string, ...any)) error {
	var existing int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples`).Scan(&existing); err != nil {
		return fmt.Errorf("count samples: %w", err)
	}
	switch mode := os.Getenv("UZI_SLOTS_EVIDENCE_RESEED"); {
	case mode == "0":
		if existing == 0 {
			return errors.New("UZI_SLOTS_EVIDENCE_RESEED=0 but worker_capacity_samples is empty")
		}
		logf("SEED reused rows=%d (UZI_SLOTS_EVIDENCE_RESEED=0; not compared with the plan's %d)", existing, plan.total)
		return nil
	case mode != "1" && existing == plan.total:
		var newest time.Time
		if err := pool.QueryRow(ctx, `SELECT max(bucket_start) FROM worker_capacity_samples`).Scan(&newest); err != nil {
			return fmt.Errorf("newest sample: %w", err)
		}
		want := now.Add(-capacitySlotGrid)
		if newest.Equal(want) {
			logf("SEED reused rows=%d newest_sample=%s", existing, newest.UTC().Format(time.RFC3339))
			return nil
		}
		logf("SEED row count matches but newest sample %s is not %s; reseeding", newest.UTC().Format(time.RFC3339), want.Format(time.RFC3339))
	}
	logf("SEED building rows=%d (existing %d) workers=%d fleet_days=%d top_days=%d chunk_days=%d", plan.total, existing, len(plan.workers), plan.fleetDays, plan.topDays, slotsEvChunkDays)
	if _, err := pool.Exec(ctx, `TRUNCATE worker_capacity_samples`); err != nil {
		return fmt.Errorf("truncate samples: %w", err)
	}
	if err := slotsEvSeed(ctx, pool, plan, now, logf); err != nil {
		return err
	}
	start := time.Now()
	if _, err := pool.Exec(ctx, `VACUUM (ANALYZE) worker_capacity_samples`); err != nil {
		return fmt.Errorf("vacuum analyze: %w", err)
	}
	logf("SEED vacuum_analyze wall=%s", time.Since(start).Round(time.Millisecond))
	return nil
}

// slotsEvTableReport logs the row count and the table plus index size, and docker system df when
// the docker CLI answers. It returns the row count.
func slotsEvTableReport(ctx context.Context, pool *pgxpool.Pool, logf func(string, ...any)) (int64, error) {
	var rows, total, heap, idx int64
	if err := pool.QueryRow(ctx, `SELECT count(*), pg_total_relation_size('worker_capacity_samples'),
	    pg_relation_size('worker_capacity_samples'), pg_indexes_size('worker_capacity_samples')
	  FROM worker_capacity_samples`).Scan(&rows, &total, &heap, &idx); err != nil {
		return 0, err
	}
	logf("TABLE worker_capacity_samples rows=%d total_bytes=%d heap_bytes=%d index_bytes=%d total=%.2fGiB", rows, total, heap, idx, float64(total)/(1<<30))
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(dctx, "docker", "system", "df").CombinedOutput()
	if err != nil {
		logf("DOCKER-DF unavailable: %v", err)
		return rows, nil
	}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		logf("DOCKER-DF %s", l)
	}
	return rows, nil
}

// slotsEvSmokeReasons lists why a run cannot be a PRD pass; empty means a full run. runs is the timed
// requests per case, tableRows the worker_capacity_samples row count the measurement ran against.
func slotsEvSmokeReasons(scale float64, runs int, tableRows int64) []string {
	var why []string
	if scale != 1 {
		why = append(why, fmt.Sprintf("UZI_SLOTS_EVIDENCE_SCALE=%g, not 1", scale))
	}
	if runs < slotsEvMinRuns {
		why = append(why, fmt.Sprintf("UZI_EVIDENCE_RUNS=%d, fewer than %d", runs, slotsEvMinRuns))
	}
	if tableRows != slotsEvFullRows {
		why = append(why, fmt.Sprintf("worker_capacity_samples holds %d rows, not the planned %d", tableRows, slotsEvFullRows))
	}
	return why
}

// slotsEvVerdict is PASS or MISS against the p95 bound, or SMOKE for a run that is not a full one.
func slotsEvVerdict(p95 time.Duration, smoke bool) string {
	switch {
	case smoke:
		return "SMOKE"
	case p95 > slotsEvP95Limit:
		return "MISS"
	}
	return "PASS"
}

// slotsEvResponse is the part of a Capacity response the harness reads.
type slotsEvResponse struct {
	From  time.Time `json:"from"`
	Slots *struct {
		HistoryStart           *string `json:"history_start"`
		OutsideCalendarSamples int64   `json:"outside_calendar_samples"`
		Buckets                []struct {
			SampledSlots int64 `json:"sampled_slots"`
			Samples      int64 `json:"samples"`
		} `json:"buckets"`
	} `json:"slots"`
}

// slotsEvCheckResponse accepts a response only when it is 200 with a non-null slots object and at
// least one bucket with sampled_slots > 0, so a fast error or an empty series never counts as a
// timing. It returns the decoded response and the sum of the buckets' samples.
func slotsEvCheckResponse(status int, body []byte) (slotsEvResponse, int64, error) {
	var r slotsEvResponse
	if status != http.StatusOK {
		return r, 0, fmt.Errorf("status %d: %s", status, slotsEvExcerpt(body))
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return r, 0, fmt.Errorf("decode: %w", err)
	}
	if r.Slots == nil {
		return r, 0, errors.New("slots is absent or null")
	}
	var sampled, samples int64
	for _, b := range r.Slots.Buckets {
		sampled += b.SampledSlots
		samples += b.Samples
	}
	if sampled == 0 {
		return r, 0, fmt.Errorf("no bucket has sampled_slots > 0 (%d buckets)", len(r.Slots.Buckets))
	}
	return r, samples, nil
}

func slotsEvExcerpt(body []byte) string {
	if len(body) > 300 {
		return string(body[:300]) + "..."
	}
	return string(body)
}

// slotsEvPlanInfo is what the harness reads from an EXPLAIN (ANALYZE, FORMAT JSON) document.
type slotsEvPlanInfo struct {
	execMS          float64
	workersPlanned  int
	workersLaunched int
	indexes         []string
}

// slotsEvParsePlan reads the top-level execution time, the Workers Planned and Launched summed over
// every Gather node, and the distinct index names used anywhere in the plan.
func slotsEvParsePlan(raw string) (slotsEvPlanInfo, error) {
	var info slotsEvPlanInfo
	var docs []map[string]any
	if err := json.Unmarshal([]byte(raw), &docs); err != nil || len(docs) == 0 {
		return info, fmt.Errorf("explain output is not a non-empty json array: %v", err)
	}
	plan, ok := docs[0]["Plan"].(map[string]any)
	if !ok {
		return info, errors.New("explain output has no Plan object")
	}
	info.execMS, _ = docs[0]["Execution Time"].(float64)
	seen := map[string]bool{}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if v, ok := n["Workers Planned"].(float64); ok {
			info.workersPlanned += int(v)
		}
		if v, ok := n["Workers Launched"].(float64); ok {
			info.workersLaunched += int(v)
		}
		if name, ok := n["Index Name"].(string); ok && !seen[name] {
			seen[name] = true
			info.indexes = append(info.indexes, name)
		}
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walk(m)
			}
		}
	}
	walk(plan)
	return info, nil
}

// slotsEvRecorder is a store.DBTX that remembers the statements sent through it.
type slotsEvRecorder struct {
	store.DBTX
	stmts []slotsEvStmt
}

type slotsEvStmt struct {
	sql  string
	args []any
}

func (r *slotsEvRecorder) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.stmts = append(r.stmts, slotsEvStmt{sql: sql, args: args})
	return r.DBTX.Query(ctx, sql, args...)
}

func (r *slotsEvRecorder) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	r.stmts = append(r.stmts, slotsEvStmt{sql: sql, args: args})
	return r.DBTX.QueryRow(ctx, sql, args...)
}

// slotsEvCase is one measured request shape.
type slotsEvCase struct {
	name   string
	admin  bool
	window analytics.Window
}

func (c slotsEvCase) path() string {
	if c.admin {
		return "/api/admin/analytics/capacity?window=" + string(c.window)
	}
	return "/api/analytics/capacity?window=" + string(c.window)
}

// request is the analyticsRequest the route parses for this case: UTC, no filters, every kind.
func (c slotsEvCase) request(owner uuid.UUID) analyticsRequest {
	req := analyticsRequest{
		admin: c.admin, section: analytics.SectionCapacity, window: c.window, tzName: "UTC",
		kinds: runkind.All(), allUsers: c.admin,
	}
	if !c.admin {
		req.scopeUser = owner
	}
	return req
}

// slotsEvBounds computes the calendar the way capacityHistory does.
func slotsEvBounds(ctx context.Context, d *analyticsDeps, s *store.AnalyticsSnapshot, req analyticsRequest, now time.Time) (analytics.Bounds, error) {
	loc, err := d.authorize(ctx, s, req)
	if err != nil {
		return analytics.Bounds{}, err
	}
	earliest, err := d.historyStart(ctx, s, req)
	if err != nil {
		return analytics.Bounds{}, err
	}
	b, err := analytics.ComputeBounds(now, loc, req.window, earliest)
	if err != nil {
		return analytics.Bounds{}, err
	}
	return b, analytics.ValidateBuckets(b)
}

// slotsEvExplain runs the slots statement of req once through d.capacitySlots with a recording
// handle (so the parameters are exactly the route's), then EXPLAINs the recorded statement with
// those parameters under force_custom_plan and jit off inside the same snapshot.
func slotsEvExplain(ctx context.Context, d *analyticsDeps, s *store.AnalyticsSnapshot, req analyticsRequest, now time.Time) (slotsEvPlanInfo, error) {
	b, err := slotsEvBounds(ctx, d, s, req, now)
	if err != nil {
		return slotsEvPlanInfo{}, err
	}
	rec := &slotsEvRecorder{DBTX: s.DB()}
	orig := s.Q
	s.Q = store.New(rec)
	_, err = d.capacitySlots(ctx, s, req, b)
	s.Q = orig
	if err != nil {
		return slotsEvPlanInfo{}, err
	}
	if len(rec.stmts) != 1 {
		return slotsEvPlanInfo{}, fmt.Errorf("recorded %d statements, want exactly the slots statement", len(rec.stmts))
	}
	for _, set := range []string{`SET LOCAL plan_cache_mode = force_custom_plan`, `SET LOCAL jit = off`} {
		if _, err := s.DB().Exec(ctx, set); err != nil {
			return slotsEvPlanInfo{}, err
		}
	}
	var raw string
	if err := s.DB().QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+rec.stmts[0].sql, rec.stmts[0].args...).Scan(&raw); err != nil {
		return slotsEvPlanInfo{}, fmt.Errorf("explain: %w", err)
	}
	return slotsEvParsePlan(raw)
}

// slotsEvTimeSlots times the slots statement alone (d.capacitySlots) twice in a row on s, so the
// second figure shows a warmed statement. With serial it first sets max_parallel_workers_per_gather
// to 0 for the transaction.
func slotsEvTimeSlots(ctx context.Context, d *analyticsDeps, s *store.AnalyticsSnapshot, req analyticsRequest, now time.Time, serial bool) (first, second time.Duration, err error) {
	b, err := slotsEvBounds(ctx, d, s, req, now)
	if err != nil {
		return 0, 0, err
	}
	if serial {
		if _, err := s.DB().Exec(ctx, `SET LOCAL max_parallel_workers_per_gather = 0`); err != nil {
			return 0, 0, err
		}
	}
	t0 := time.Now()
	if _, err := d.capacitySlots(ctx, s, req, b); err != nil {
		return 0, 0, err
	}
	first = time.Since(t0)
	t1 := time.Now()
	if _, err := d.capacitySlots(ctx, s, req, b); err != nil {
		return 0, 0, err
	}
	return first, time.Since(t1), nil
}

// slotsEvBuildSnapshot runs fn on a stored-build snapshot (a precompute session's RunBuild: jit
// off, force_custom_plan, a 10 minute statement timeout instead of the live route's 8 seconds).
func slotsEvBuildSnapshot(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, s *store.AnalyticsSnapshot) error) error {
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

func slotsEvPlanLine(info slotsEvPlanInfo) string {
	return fmt.Sprintf("workers_planned=%d workers_launched=%d exec_ms=%.1f indexes=%s", info.workersPlanned, info.workersLaunched, info.execMS, strings.Join(info.indexes, ","))
}

func TestAnalyticsCapacitySlotsEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_CAPACITY_SLOTS_EVIDENCE") != "1" {
		t.Skip("UZI_CAPACITY_SLOTS_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	seedRuns, top := pcPreflight(t, dsn)
	scale, err := slotsEvScale()
	if err != nil {
		t.Fatal(err)
	}
	h, router, pool := cliLiveDB(t)
	ctx := context.Background()
	prod, err := store.OpenPool(ctx, dsn, store.WithMaxConns(20))
	if err != nil {
		t.Fatalf("open production-sized pool: %v", err)
	}
	t.Cleanup(prod.Close)
	h.analyticsDeps = newAnalyticsDeps(prod, 0)
	d := h.analyticsDeps
	now, err := time.Parse(time.RFC3339, pcNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	if !slotsEvOnGrid(now) {
		t.Fatalf("%s is not a five-minute grid point", pcNowRFC)
	}
	h.now = func() time.Time { return now }
	runs := pcEnvInt("UZI_EVIDENCE_RUNS", 20)

	logf := func(format string, a ...any) {
		line := slotsEvPrefix + fmt.Sprintf(format, a...)
		t.Log(line)
	}
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		f, ferr := os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if ferr != nil {
			t.Fatalf("open log: %v", ferr)
		}
		t.Cleanup(func() { _ = f.Close() })
		logf = func(format string, a ...any) {
			line := slotsEvPrefix + fmt.Sprintf(format, a...)
			_, _ = f.WriteString(line + "\n")
			t.Log(line)
		}
	}

	var settings []string
	for _, name := range []string{"max_parallel_workers_per_gather", "max_parallel_workers", "max_worker_processes", "shared_buffers", "work_mem", "effective_cache_size", "server_version"} {
		var v string
		if err := prod.QueryRow(ctx, `SELECT current_setting($1)`, name).Scan(&v); err != nil {
			t.Fatalf("read setting %s: %v", name, err)
		}
		settings = append(settings, name+"="+v)
	}
	logf("SETUP seed_runs=%d top_owner=%s scale=%g runs_per_case=%d (plus 1 warm-up) clock=%s history_retention=off pool_max_conns=%d admission_capacity=%d postgres[%s]",
		seedRuns, top, scale, runs, pcNowRFC, prod.Config().MaxConns, d.admission.Capacity(), strings.Join(settings, " "))

	admin := cliSeedUser(t, pool, true)
	t.Cleanup(func() { cliMustExec(t, pool, `DELETE FROM users WHERE id = $1`, admin) })
	ownerJWT, adminJWT := cliMintJWT(t, pool, top), cliMintJWT(t, pool, admin)

	plan, err := slotsEvBuildPlan(ctx, prod, top, scale)
	if err != nil {
		t.Fatal(err)
	}
	logf("PLAN workers=%d fleet_workers=%d fleet_days=%d top_workers=%d top_days=%d expected_rows=%d",
		len(plan.workers), slotsEvFleetOwners*slotsEvWorkersPerOwner, plan.fleetDays, slotsEvWorkersPerOwner, plan.topDays, plan.total)
	if err := slotsEvEnsureSeed(ctx, prod, plan, now, logf); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tableRows, err := slotsEvTableReport(ctx, prod, logf)
	if err != nil {
		t.Fatalf("table report: %v", err)
	}
	smokeWhy := slotsEvSmokeReasons(scale, runs, tableRows)
	smoke := len(smokeWhy) > 0
	if smoke {
		logf("SMOKE this is not a full run (%s): the CASE and VERDICT lines say SMOKE and no PRD pass is claimed", strings.Join(smokeWhy, "; "))
	}

	// The top owner's window=all calendar must start at or before the first sample, or the year of
	// samples would sit outside the buckets and the case would not measure a year.
	firstSample := now.Add(-time.Duration(plan.topDays*slotsEvGridPerDay) * capacitySlotGrid)
	{
		rec := cookieReqPrepared(t, router, http.MethodGet, "/api/analytics/capacity?window=all", ownerJWT, "")()
		resp, _, cerr := slotsEvCheckResponse(rec.Code, rec.Body.Bytes())
		if cerr != nil {
			t.Fatalf("calendar check: owner window=all: %v", cerr)
		}
		hist := "null"
		if resp.Slots.HistoryStart != nil {
			hist = *resp.Slots.HistoryStart
		}
		logf("CALENDAR owner window=all from=%s history_start=%s first_sample=%s outside_calendar_samples=%d",
			resp.From.UTC().Format(time.RFC3339), hist, firstSample.Format(time.RFC3339), resp.Slots.OutsideCalendarSamples)
		if resp.From.After(firstSample) {
			t.Fatalf("calendar check: the owner window=all calendar starts at %s, after the first sample %s; the sampled year is partly outside it",
				resp.From.UTC().Format(time.RFC3339), firstSample.Format(time.RFC3339))
		}
	}

	cases := []slotsEvCase{
		{"owner-7d", false, analytics.Window7d},
		{"owner-30d", false, analytics.Window30d},
		{"owner-90d", false, analytics.Window90d},
		{"owner-all", false, analytics.WindowAll},
		{"admin-all-users-7d", true, analytics.Window7d},
		{"admin-all-users-30d", true, analytics.Window30d},
		{"admin-all-users-90d", true, analytics.Window90d},
	}
	jwtFor := func(c slotsEvCase) string {
		if c.admin {
			return adminJWT
		}
		return ownerJWT
	}
	logf("CACHE-STATE each case issues one warm-up request first (logged as warmup_ms, not counted); the timed requests run on the warmed shared buffers, so a cold-cache first request is not measured")

	missed := 0
	for _, c := range cases {
		// Warm-up, also the response used for the in-scope sample count.
		serve := cookieReqPrepared(t, router, http.MethodGet, c.path(), jwtFor(c), "")
		t0 := time.Now()
		rec := serve()
		warm := time.Since(t0)
		first, firstSamples, cerr := slotsEvCheckResponse(rec.Code, rec.Body.Bytes())
		if cerr != nil {
			t.Fatalf("%s: warm-up: %v", c.name, cerr)
		}
		var durs []time.Duration
		size := rec.Body.Len()
		for i := 0; i < runs; i++ {
			serve := cookieReqPrepared(t, router, http.MethodGet, c.path(), jwtFor(c), "")
			start := time.Now()
			rec := serve()
			dur := time.Since(start)
			if _, _, cerr := slotsEvCheckResponse(rec.Code, rec.Body.Bytes()); cerr != nil {
				t.Fatalf("%s: request %d: %v", c.name, i+1, cerr)
			}
			durs = append(durs, dur)
		}
		sorted := pcSorted(durs)
		p95 := pcRank(sorted, 0.95)

		var inScope int64
		var cerr2 error
		if c.admin {
			cerr2 = prod.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples WHERE bucket_start >= $1 AND bucket_start < $2`, first.From, now).Scan(&inScope)
		} else {
			cerr2 = prod.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples WHERE user_id = $1 AND bucket_start >= $2 AND bucket_start < $3`, top, first.From, now).Scan(&inScope)
		}
		if cerr2 != nil {
			t.Fatalf("%s: in-scope count: %v", c.name, cerr2)
		}
		if inScope != firstSamples {
			t.Errorf("%s: the response's buckets hold %d samples but the table has %d in scope for [%s, %s)", c.name, firstSamples, inScope, first.From.UTC().Format(time.RFC3339), pcNowRFC)
		}
		verdict := slotsEvVerdict(p95, smoke)
		if verdict == "MISS" {
			missed++
		}
		logf("CASE %s %s n=%d warmup_ms=%.1f median_ms=%.1f p95_ms=%.1f max_ms=%.1f bytes=%d buckets=%d in_scope_samples=%d from=%s limit_p95_ms=%.0f",
			verdict, c.name, len(durs), pcMs(warm), pcMs(pcRank(sorted, 0.5)), pcMs(p95), pcMs(sorted[len(sorted)-1]),
			size, len(first.Slots.Buckets), inScope, first.From.UTC().Format(time.RFC3339), pcMs(slotsEvP95Limit))

		// Parallel workers: the statement EXPLAINed under the live route's snapshot settings.
		var info slotsEvPlanInfo
		if err := store.RunAnalyticsSnapshot(ctx, prod, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			var eerr error
			info, eerr = slotsEvExplain(ctx, d, s, c.request(top), now)
			return eerr
		}); err != nil {
			t.Errorf("%s: explain in the live snapshot: %v", c.name, err)
			logf("EXPLAIN %s error=%v", c.name, err)
			continue
		}
		logf("EXPLAIN %s %s", c.name, slotsEvPlanLine(info))
	}

	// Serial timing, informational.
	for _, c := range cases {
		if !c.admin {
			continue
		}
		var first, second time.Duration
		err := slotsEvBuildSnapshot(ctx, prod, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			var terr error
			first, second, terr = slotsEvTimeSlots(ctx, d, s, c.request(top), now, true)
			return terr
		})
		if err != nil {
			logf("SERIAL %s max_parallel_workers_per_gather=0 error=%v", c.name, err)
			continue
		}
		logf("SERIAL %s max_parallel_workers_per_gather=0 slots_statement_first_ms=%.1f slots_statement_second_ms=%.1f (informational; stored-build snapshot, 10 minute statement timeout)", c.name, pcMs(first), pcMs(second))
	}

	// Concurrency, informational: four admin 90d requests released together. The admission gate
	// admits one request per (caller, section), so each request is a different admin.
	{
		const conc = 4
		c := cases[len(cases)-1]
		serves := make([]func() *httptest.ResponseRecorder, conc)
		for i := range serves {
			id := cliSeedUser(t, pool, true)
			t.Cleanup(func() { cliMustExec(t, pool, `DELETE FROM users WHERE id = $1`, id) })
			serves[i] = cookieReqPrepared(t, router, http.MethodGet, c.path(), cliMintJWT(t, pool, id), "")
		}
		type result struct {
			code int
			dur  time.Duration
		}
		results := make([]result, conc)
		var wg sync.WaitGroup
		release := make(chan struct{})
		for i := range serves {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-release
				start := time.Now()
				rec := serves[i]()
				results[i] = result{code: rec.Code, dur: time.Since(start)}
			}()
		}
		wall := time.Now()
		close(release)
		wg.Wait()
		parts := make([]string, conc)
		for i, r := range results {
			parts[i] = fmt.Sprintf("%d:%.1fms", r.code, pcMs(r.dur))
		}
		logf("CONCURRENT %s requests=%d admins=%d admission_capacity=%d wall_ms=%.1f status:duration=[%s] (informational)", c.name, conc, conc, d.admission.Capacity(), pcMs(time.Since(wall)), strings.Join(parts, " "))
	}

	// The reader's own time for the stored build: the admin all-users window=all bounds.
	{
		allReq := analyticsRequest{admin: true, section: analytics.SectionCapacity, window: analytics.WindowAll, tzName: "UTC", kinds: runkind.All(), allUsers: true}
		var first, second time.Duration
		var info slotsEvPlanInfo
		err := slotsEvBuildSnapshot(ctx, prod, func(ctx context.Context, s *store.AnalyticsSnapshot) error {
			b, berr := slotsEvBounds(ctx, d, s, allReq, now)
			if berr != nil {
				return berr
			}
			var terr error
			if first, second, terr = slotsEvTimeSlots(ctx, d, s, allReq, now, false); terr != nil {
				return terr
			}
			if info, terr = slotsEvExplain(ctx, d, s, allReq, now); terr != nil {
				return terr
			}
			logf("READER admin-all-users-all-time buckets=%d from=%s", len(b.BucketStarts), b.From.UTC().Format(time.RFC3339))
			return nil
		})
		if err != nil {
			t.Errorf("reader time for the stored build: %v", err)
			logf("READER admin-all-users-all-time error=%v", err)
		} else {
			logf("READER admin-all-users-all-time slots_statement_first_ms=%.1f slots_statement_second_ms=%.1f %s (the reader's own time inside a stored-build snapshot)",
				pcMs(first), pcMs(second), slotsEvPlanLine(info))
		}
	}

	if smoke {
		logf("VERDICT SMOKE cases=%d (no PRD pass claimed: %s)", len(cases), strings.Join(smokeWhy, "; "))
	} else {
		logf("VERDICT %s cases=%d missed=%d (PASS is p95 at most %s)", map[bool]string{true: "MISS", false: "PASS"}[missed > 0], len(cases), missed, slotsEvP95Limit)
	}
	if missed > 0 {
		t.Errorf("%d of %d live cases missed the p95 bound of %s; stop and ask the maintainer (no rollup table or index is added by the harness)", missed, len(cases), slotsEvP95Limit)
	}
}
