//go:build analyticsevidence

package handler

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4893 (m3): the stored-build half of the PRD section 4 "Resource bounds" measurement: one
// full scheduled all-time pass over the five stored sections, which must finish within 5 minutes.
// Run it after the live harness (analytics_capacity_slots_evidence_livedb_test.go) has seeded the
// worker_capacity_samples, with the same environment:
//
//	cd api && UZI_CAPACITY_SLOTS_EVIDENCE=1 UZI_TEST_DATABASE_URL='postgres://...' \
//	  UZI_EVIDENCE_LOG=/abs/path/slots-evidence.log \
//	  go test -tags analyticsevidence -count=1 -v -p 1 -timeout 60m \
//	  -run 'TestAnalyticsCapacitySlotsStoredPassEvidenceLiveDB$' ./internal/handler
//
// SELF-CONTAINED ON PURPOSE. This file uses only helpers that exist at the base revision 2e8165c24
// (pcPreflight, pcNowRFC, cliLiveDB, analyticsprecompute.NewWithClock, store.ReadAnalyticsPrecomputeStatus)
// and nothing from the live harness file, so it can be copied verbatim into an export of that
// revision to time the same pass without this PRD. The one line to change there is the
// AllTimeSections call below: AllTimeSections(0) becomes AllTimeSections().
//
// It fails first (pcPreflight) unless the database carries the throwaway marker row, the retained
// seed and its top owner. It then migrates, deletes every stored document and the per-section state
// rows, and times ONE production scheduler pass on a fixed clock (pcNowRFC truncated to the
// microsecond, the precision the statements compare at). Every section must end with all its keys
// present, generated at that instant, and no failure recorded. Every line starts with
// "SLOTS-EVIDENCE".
//
// The table must hold the full 14,011,200 sample rows before anything is deleted, or the test fails;
// only UZI_SLOTS_EVIDENCE_SMOKE=1 lets a smaller table through, and then the verdict is SMOKE and
// never PASS.

const (
	slotsStoredPrefix = "SLOTS-EVIDENCE "

	// slotsStoredFullRows is the PRD seed the live harness plants: 500 workers x 90 days
	// (12,960,000 rows) plus 10 workers x 365 days (1,051,200 rows). The pass is only a PRD
	// measurement against exactly that table.
	slotsStoredFullRows = 14_011_200
	slotsStoredBound    = 5 * time.Minute
)

// slotsStoredCheckRows refuses a table that is not the full seed. With smokeAllowed (the explicit
// UZI_SLOTS_EVIDENCE_SMOKE=1) it accepts any table and reports the run as a smoke run instead.
func slotsStoredCheckRows(rows int64, smokeAllowed bool) (smoke bool, err error) {
	if rows == slotsStoredFullRows {
		return false, nil
	}
	if smokeAllowed {
		return true, nil
	}
	return false, fmt.Errorf("worker_capacity_samples holds %d rows, want the full seed of %d; run the live harness at scale 1 first (or set UZI_SLOTS_EVIDENCE_SMOKE=1 for a smoke run that never reports PASS)", rows, slotsStoredFullRows)
}

// slotsStoredVerdict is SMOKE for a smoke run, else MISS when the pass took longer than the bound,
// else PASS.
func slotsStoredVerdict(elapsed time.Duration, smoke bool) string {
	switch {
	case smoke:
		return "SMOKE"
	case elapsed > slotsStoredBound:
		return "MISS"
	}
	return "PASS"
}

// slotsStoredRecHandler collects slog records so the scheduler's own log lines can be re-logged.
type slotsStoredRecHandler struct {
	mu   *sync.Mutex
	recs *[]string
}

func (h slotsStoredRecHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h slotsStoredRecHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool { fmt.Fprintf(&b, " %s=%v", a.Key, a.Value); return true })
	h.mu.Lock()
	*h.recs = append(*h.recs, b.String())
	h.mu.Unlock()
	return nil
}
func (h slotsStoredRecHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h slotsStoredRecHandler) WithGroup(string) slog.Handler      { return h }

func TestAnalyticsCapacitySlotsStoredPassEvidenceLiveDB(t *testing.T) {
	if os.Getenv("UZI_CAPACITY_SLOTS_EVIDENCE") != "1" {
		t.Skip("UZI_CAPACITY_SLOTS_EVIDENCE=1 not set; this is a measurement harness, not a gate")
	}
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	seedRuns, _ := pcPreflight(t, dsn)
	_, _, _ = cliLiveDB(t)
	ctx := context.Background()
	prod, err := store.OpenPool(ctx, dsn, store.WithMaxConns(20))
	if err != nil {
		t.Fatalf("open production-sized pool: %v", err)
	}
	t.Cleanup(prod.Close)
	parsed, err := time.Parse(time.RFC3339, pcNowRFC)
	if err != nil {
		t.Fatal(err)
	}
	pinned := parsed.Truncate(time.Microsecond)

	logf := func(format string, a ...any) {
		line := slotsStoredPrefix + fmt.Sprintf(format, a...)
		t.Log(line)
	}
	if p := os.Getenv("UZI_EVIDENCE_LOG"); p != "" {
		f, ferr := os.OpenFile(filepath.Clean(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304/G703: the operator-chosen log path of a measurement harness that never runs in CI
		if ferr != nil {
			t.Fatalf("open log: %v", ferr)
		}
		t.Cleanup(func() { _ = f.Close() })
		logf = func(format string, a ...any) {
			line := slotsStoredPrefix + fmt.Sprintf(format, a...)
			_, _ = f.WriteString(line + "\n")
			t.Log(line)
		}
	}

	var samples int64
	if err := prod.QueryRow(ctx, `SELECT count(*) FROM worker_capacity_samples`).Scan(&samples); err != nil {
		t.Fatalf("count samples: %v", err)
	}
	logf("STORED-PASS SETUP seed_runs=%d worker_capacity_samples=%d clock=%s pool_max_conns=%d", seedRuns, samples, pinned.Format(time.RFC3339Nano), prod.Config().MaxConns)
	smoke, err := slotsStoredCheckRows(samples, os.Getenv("UZI_SLOTS_EVIDENCE_SMOKE") == "1")
	if err != nil {
		t.Fatal(err)
	}
	if smoke {
		logf("STORED-PASS SMOKE worker_capacity_samples=%d, not the full %d: the verdict is SMOKE and no PRD pass is claimed", samples, slotsStoredFullRows)
	}

	if _, err := prod.Exec(ctx, `DELETE FROM analytics_precomputed_docs`); err != nil {
		t.Fatalf("empty docs: %v", err)
	}
	if _, err := prod.Exec(ctx, `DELETE FROM analytics_precomputed_section_state`); err != nil {
		t.Fatalf("empty section state: %v", err)
	}
	// base revision: AllTimeSections()
	sections := AllTimeSections(0)
	variants := 0
	// The pinned clock makes the scheduler's own "duration" attribute 0, so each section's Build is
	// timed here instead (the build only, the publish is not in it).
	var timeMu sync.Mutex
	buildTimes := map[string]time.Duration{}
	for i := range sections {
		variants += len(sections[i].Keys)
		name, build := sections[i].Name, sections[i].Build
		sections[i].Build = func(ctx context.Context, s *store.AnalyticsSnapshot, at time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			start := time.Now()
			docs, err := build(ctx, s, at)
			timeMu.Lock()
			buildTimes[name] = time.Since(start)
			timeMu.Unlock()
			return docs, err
		}
	}

	var mu sync.Mutex
	var recs []string
	prev := slog.Default()
	slog.SetDefault(slog.New(slotsStoredRecHandler{mu: &mu, recs: &recs}))
	restored := false
	restore := func() {
		if !restored {
			restored = true
			slog.SetDefault(prev)
		}
	}
	defer restore()

	sch := analyticsprecompute.NewWithClock(prod, 4*time.Hour, sections, func() time.Time { return pinned })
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
		logf("STORED-PASS log %s", l)
	}

	var problems []string
	for _, sec := range sections {
		timeMu.Lock()
		logf("STORED-PASS build section=%s build_wall=%s", sec.Name, buildTimes[sec.Name].Round(time.Millisecond))
		timeMu.Unlock()
		st, err := store.ReadAnalyticsPrecomputeStatus(ctx, prod, sec.Name, sec.Keys)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: status unreadable: %v", sec.Name, err))
			continue
		}
		logf("STORED-PASS status section=%s present=%d/%d oldest_generated_at=%s failure_count=%d", sec.Name, st.Present, len(sec.Keys), st.OldestGeneratedAt.UTC().Format(time.RFC3339Nano), st.FailureCount)
		if st.Present != int64(len(sec.Keys)) {
			problems = append(problems, fmt.Sprintf("%s: %d of %d keys present", sec.Name, st.Present, len(sec.Keys)))
		}
		if !st.OldestGeneratedAt.Equal(pinned) {
			problems = append(problems, fmt.Sprintf("%s: oldest generated_at %s, want %s", sec.Name, st.OldestGeneratedAt.UTC().Format(time.RFC3339Nano), pinned.Format(time.RFC3339Nano)))
		}
		if st.FailureCount != 0 {
			problems = append(problems, fmt.Sprintf("%s: failure_count %d", sec.Name, st.FailureCount))
		}
	}

	rows, err := prod.Query(ctx, `SELECT section, count(*), COALESCE(sum(octet_length(document)), 0)::bigint, COALESCE(max(octet_length(document)), 0)::bigint
	    FROM analytics_precomputed_docs GROUP BY section ORDER BY section`)
	if err != nil {
		t.Fatalf("stored document sizes: %v", err)
	}
	for rows.Next() {
		var section string
		var n, total, largest int64
		if err := rows.Scan(&section, &n, &total, &largest); err != nil {
			rows.Close()
			t.Fatalf("scan stored document sizes: %v", err)
		}
		logf("STORED-PASS bytes section=%s documents=%d bytes_total=%d bytes_largest=%d", section, n, total, largest)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("stored document sizes: %v", err)
	}

	if len(problems) > 0 {
		logf("STORED-PASS INCOMPLETE elapsed=%s variants_total=%d problems=%s", elapsed.Round(time.Millisecond), variants, strings.Join(problems, "; "))
		t.Fatalf("the pass did not publish every section cleanly after %s: %s", elapsed, strings.Join(problems, "; "))
	}
	verdict := slotsStoredVerdict(elapsed, smoke)
	logf("STORED-PASS %s wall=%s sections=%d variants_total=%d worker_capacity_samples=%d limit=%s", verdict, elapsed.Round(time.Millisecond), len(sections), variants, samples, slotsStoredBound)
	if verdict == "MISS" {
		t.Errorf("the stored all-time pass took %s, over the 5 minute bound; stop and ask the maintainer (no rollup table or index is added by the harness)", elapsed)
	}
}
