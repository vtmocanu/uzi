//go:build analyticsevidence

package handler

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4898 (m3): request latency of the Reliability routes through the real router and the
// production-sized pool, against the evidence seed that TestAnalyticsPlanEvidenceLiveDB
// (internal/store, build tag analyticsevidence) leaves behind with UZI_EVIDENCE_KEEP=1, extended by
// TestAnalyticsCrossCheckSeedEvidenceLiveDB. A measurement harness, not a gate: compiled only with
// -tags analyticsevidence and run only with UZI_ANALYTICS_RELIABILITY_SAMPLER_EVIDENCE=1. It does not
// seed and uses only routes, raw response bytes and SQL, so the same file measures a tree before and
// after the supporting_failures change. It fails first (before migrating or writing) unless the
// database carries the throwaway marker row and the retained seed, applies migrations
// (store.Migrate) and creates one admin user, removed at the end. Run:
//
//	cd api && UZI_ANALYTICS_RELIABILITY_SAMPLER_EVIDENCE=1 UZI_TEST_DATABASE_URL='postgres://...' \
//	  go test -tags analyticsevidence -count=1 -v -p 1 -timeout 30m \
//	  -run TestAnalyticsReliabilityRouteSamplerEvidenceLiveDB ./internal/handler
//
// Optional environment:
//
//	UZI_EVIDENCE_LOG                         absolute path, appended
//	UZI_RELIABILITY_SAMPLER_N                measured requests per workload (default 20)
//	UZI_RELIABILITY_SAMPLER_WARM             discarded warm-up requests per workload (default 3)
//
// Workloads: the owner (evid-0001@e2e, the largest owner) with window=30d and window=all, the admin
// route scoped to that owner with window=all, the admin all-users route with window=30d (live: only
// the unfiltered all-users window=all request is stored), the owner with a repo filter, and the
// kind=supporting request (the supporting-only path) as owner 30d and all, as admin all-users 30d and as
// the admin route scoped to the owner with window=all. The test fails when a request is not 200,
// when a measured request takes longer than the analytics deadline (store.AnalyticsSnapshotDeadline,
// 8 s) or when a workload has no sample. The handler clock is pinned to rsNowRFC and asserted, and
// so is the pinned instant in the first measured response of every workload (the envelope's
// generated_at and to). Each RESULT line also logs body_has_cross_check_kind, the count of measured
// bodies with a "kind":"cross_check" row: a log, not a check, because the base has no such row.
// Every result line starts with "RELIABILITY-SAMPLER".

const (
	rsNowRFC      = "2026-11-20T12:00:00Z"
	rsPrefix      = "RELIABILITY-SAMPLER "
	rsDefaultN    = 20
	rsDefaultWarm = 3
)

type rsWorkload struct{ name, path, jwt string }

// The response patterns, tolerant of JSON whitespace: the envelope's generated_at and to (both the
// request's pinned instant, present on the base too) and a supporting row of the cross_check kind
// (candidate only).
var (
	rsGeneratedAt    = regexp.MustCompile(`"generated_at"\s*:\s*"` + regexp.QuoteMeta(rsNowRFC) + `"`)
	rsTo             = regexp.MustCompile(`"to"\s*:\s*"` + regexp.QuoteMeta(rsNowRFC) + `"`)
	rsCrossCheckKind = regexp.MustCompile(`"kind"\s*:\s*"cross_check"`)
)

// rsStats returns the median (mean of the middle two for an even count), nearest-rank p95 and max.
func rsStats(in []time.Duration) (median, p95, maxD time.Duration) {
	if len(in) == 0 {
		return 0, 0, 0
	}
	s := append([]time.Duration(nil), in...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		median = s[n/2]
	} else {
		median = (s[n/2-1] + s[n/2]) / 2
	}
	rank := (95*n + 99) / 100 // ceil(0.95 n)
	return median, s[max(rank-1, 0)], s[n-1]
}

func rsEnv(name string, def int) int {
	var v int
	if _, err := fmt.Sscanf(os.Getenv(name), "%d", &v); err == nil && v >= 0 {
		return v
	}
	return def
}

func TestAnalyticsReliabilityRouteSamplerEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_ANALYTICS_RELIABILITY_SAMPLER_EVIDENCE") != "1" {
		t.Skip("UZI_ANALYTICS_RELIABILITY_SAMPLER_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	// The marker, the retained seed and its largest owner are proved before anything migrates or writes.
	seedRuns, top := pcPreflight(t, dsn)
	n, warm := rsEnv("UZI_RELIABILITY_SAMPLER_N", rsDefaultN), rsEnv("UZI_RELIABILITY_SAMPLER_WARM", rsDefaultWarm)
	if n < 1 {
		t.Fatalf("UZI_RELIABILITY_SAMPLER_N = %d: a workload needs at least one measured request", n)
	}
	h, router, pool := cliLiveDB(t)
	ctx := context.Background()
	prod, err := store.OpenPool(ctx, dsn, store.WithMaxConns(20))
	if err != nil {
		t.Fatalf("open production-sized pool: %v", err)
	}
	t.Cleanup(prod.Close)
	h.analyticsDeps = newAnalyticsDeps(prod, 0)
	h.cfg.AnalyticsSnapshotInterval = 4 * time.Hour
	now, err := time.Parse(time.RFC3339, rsNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	h.now = func() time.Time { return now }
	if got := h.now(); !got.Equal(now) || got.Format(time.RFC3339) != rsNowRFC {
		t.Fatalf("handler clock = %s, want the pinned %s", got.Format(time.RFC3339), rsNowRFC)
	}

	var logFile *os.File
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		logFile, err = os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		t.Cleanup(func() { _ = logFile.Close() })
	}
	logf := func(format string, a ...any) {
		line := rsPrefix + fmt.Sprintf(format, a...)
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
		t.Log(line)
	}

	// The supporting workloads need cross_check runs, and the repo-filtered ones a repo that has them:
	// the repo with the most of the owner's cross_check runs, ties by repo path.
	var ccTotal, ccOwner, topRuns int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM runs WHERE kind = 'cross_check'),
	    (SELECT count(*) FROM runs WHERE kind = 'cross_check' AND user_id = $1), (SELECT count(*) FROM runs WHERE user_id = $1)`, top).Scan(&ccTotal, &ccOwner, &topRuns); err != nil {
		t.Fatalf("count cross_check: %v", err)
	}
	if ccOwner == 0 {
		t.Fatalf("the retained seed carries no cross_check run of the largest owner (all owners: %d); run TestAnalyticsCrossCheckSeedEvidenceLiveDB first", ccTotal)
	}
	var repo uuid.UUID
	var repoPath string
	var repoRuns int64
	if err := pool.QueryRow(ctx, `SELECT r.repo_id, p.path_with_namespace, count(*) FROM runs r JOIN repos p ON p.id = r.repo_id
	  WHERE r.kind = 'cross_check' AND r.user_id = $1 GROUP BY r.repo_id, p.path_with_namespace
	  ORDER BY count(*) DESC, p.path_with_namespace LIMIT 1`, top).Scan(&repo, &repoPath, &repoRuns); err != nil {
		t.Fatalf("pick cross_check repo: %v", err)
	}

	admin := cliSeedUser(t, pool, true)
	t.Cleanup(func() { cliMustExec(t, pool, `DELETE FROM users WHERE id = $1`, admin) })
	ownerJWT, adminJWT := cliMintJWT(t, pool, top), cliMintJWT(t, pool, admin)
	logf("SETUP seed_runs=%d largest_owner=%s owner_runs=%d cross_check_runs=%d owner_cross_check_runs=%d repo=%s repo_path=%s repo_cross_check_runs=%d handler_clock=%s snapshot_interval=%s pool_max_conns=%d n=%d warm=%d deadline=%s",
		seedRuns, top, topRuns, ccTotal, ccOwner, repo, repoPath, repoRuns, now.Format(time.RFC3339), h.cfg.AnalyticsSnapshotInterval, prod.Config().MaxConns, n, warm, store.AnalyticsSnapshotDeadline)

	const own, adm = "/api/analytics/reliability", "/api/admin/analytics/reliability"
	u := top.String()
	workloads := []rsWorkload{
		{"owner-30d", own + "?window=30d", ownerJWT},
		{"owner-all", own + "?window=all", ownerJWT},
		{"admin-user-all", adm + "?user=" + u + "&window=all", adminJWT},
		{"admin-all-users-30d", adm + "?window=30d", adminJWT},
		{"owner-30d-repo", own + "?window=30d&repo=" + repo.String(), ownerJWT},
		{"owner-supporting-30d", own + "?kind=supporting&window=30d", ownerJWT},
		{"owner-supporting-all", own + "?kind=supporting&window=all", ownerJWT},
		{"admin-user-supporting-all", adm + "?user=" + u + "&kind=supporting&window=all", adminJWT},
		{"admin-all-users-supporting-30d", adm + "?kind=supporting&window=30d", adminJWT},
		{"owner-supporting-30d-repo", own + "?kind=supporting&window=30d&repo=" + repo.String(), ownerJWT},
	}
	do := func(w rsWorkload) (status int, body string, dur time.Duration) {
		start := time.Now()
		rec := cookieReq(t, router, http.MethodGet, w.path, w.jwt, "")
		return rec.Code, rec.Body.String(), time.Since(start)
	}
	for _, w := range workloads {
		for i := 0; i < warm; i++ {
			if status, body, _ := do(w); status != http.StatusOK {
				t.Errorf("%s warm-up %d: status %d, want 200: %.200s", w.name, i+1, status, body)
			}
		}
		var durs []time.Duration
		statuses := map[int]int{}
		var bytes, withSupporting, withSnapshot, withCrossCheck int
		var over []string
		firstChecked := false
		for i := 0; i < n; i++ {
			status, body, d := do(w)
			statuses[status]++
			if status != http.StatusOK {
				t.Errorf("%s request %d: status %d, want 200: %.200s", w.name, i+1, status, body)
				continue
			}
			// The envelope's generated_at and to are the request's pinned instant on every live
			// response, base and candidate alike: the first measured response of each workload proves the
			// handler clock reached the response, not only h.now().
			if !firstChecked {
				firstChecked = true
				if !rsGeneratedAt.MatchString(body) || !rsTo.MatchString(body) {
					t.Errorf("%s: the first measured response does not carry the pinned instant %s as generated_at and to: %.300s", w.name, rsNowRFC, body)
				}
			}
			if d > store.AnalyticsSnapshotDeadline {
				over = append(over, fmt.Sprintf("%.1fms", pcMs(d)))
				t.Errorf("%s request %d took %s, over the %s analytics deadline", w.name, i+1, d, store.AnalyticsSnapshotDeadline)
			}
			durs = append(durs, d)
			bytes = len(body)
			if strings.Contains(body, `"supporting_failures"`) {
				withSupporting++
			}
			if strings.Contains(body, `"snapshot"`) {
				withSnapshot++
			}
			// A log, not a check: the base has no cross_check supporting kind. The candidate's count is
			// compared with the sample count by the reader.
			if rsCrossCheckKind.MatchString(body) {
				withCrossCheck++
			}
		}
		keys := make([]int, 0, len(statuses))
		for k := range statuses {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%d=%d", k, statuses[k]))
		}
		med, p95, mx := rsStats(durs)
		logf("RESULT workload=%s path=%s samples=%d/%d statuses[%s] median=%.1fms p95=%.1fms max=%.1fms bytes=%d body_has_supporting_failures=%d body_has_snapshot=%d body_has_cross_check_kind=%d over_deadline=%d",
			w.name, w.path, len(durs), n, strings.Join(parts, " "), pcMs(med), pcMs(p95), pcMs(mx), bytes, withSupporting, withSnapshot, withCrossCheck, len(over))
		ms := make([]string, len(durs))
		for i, d := range durs {
			ms[i] = fmt.Sprintf("%.1f", pcMs(d))
		}
		logf("SAMPLES workload=%s ms=%s", w.name, strings.Join(ms, ","))
		if len(durs) == 0 {
			t.Errorf("%s: no 200 sample", w.name)
		}
	}
}
