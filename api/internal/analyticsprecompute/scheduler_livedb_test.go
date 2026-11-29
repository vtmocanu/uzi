package analyticsprecompute

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4837: the scheduler's per-section failure handling against a real database. Needs
// UZI_TEST_DATABASE_URL (e2e/run-store-it.sh provides a throwaway Postgres and sweeps this package
// for the LiveDB suffix).

func schedulerLiveDBPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Two real sections: A's build fails and B publishes in the same pass; later B publishes again
// while A is still backed off. Only the section names this test owns are cleaned up.
//
// Red on the base scheduler, which folded every section's outcome into one process-wide delay:
// after A's second failure at +5m (a 10 minute delay) the whole scheduler stayed idle at +10m, so B
// was not rebuilt although it was due.
func TestSchedulerSectionFailureIsIsolatedLiveDB(t *testing.T) {
	pool := schedulerLiveDBPool(t)
	ctx := context.Background()
	names := []string{"ap-m2-live-a", "ap-m2-live-b"}
	reset := func() {
		for _, q := range []string{
			`DELETE FROM analytics_precomputed_docs WHERE section = ANY($1)`,
			`DELETE FROM analytics_precomputed_section_state WHERE section = ANY($1)`,
		} {
			if _, err := pool.Exec(ctx, q, names); err != nil {
				t.Fatalf("reset %q: %v", q, err)
			}
		}
	}
	reset()
	t.Cleanup(reset)

	const every = 10 * time.Minute
	now := time.Now().UTC().Truncate(time.Microsecond)
	t0 := now
	clock := func() time.Time { return now }
	docs := func(key string) []store.AnalyticsPrecomputedDoc {
		return []store.AnalyticsPrecomputedDoc{{Key: key, Document: []byte(`{"k":1}`)}}
	}
	aCalls := 0
	s := NewWithClock(pool, every, []Section{
		{Name: names[0], Keys: []string{"a"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			aCalls++
			return nil, errors.New("injected build failure")
		}},
		{Name: names[1], Keys: []string{"b"}, Build: func(context.Context, *store.AnalyticsSnapshot, time.Time) ([]store.AnalyticsPrecomputedDoc, error) {
			return docs("b"), nil
		}},
	}, clock)
	t.Cleanup(s.Stop)
	pass := func() {
		t.Helper()
		before := s.Checks()
		if _, err := s.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		s.Wait()
		if s.Checks() != before+1 {
			t.Fatalf("no pass was started at %v", now.Sub(t0))
		}
	}
	status := func(name string, keys []string) store.AnalyticsPrecomputeState {
		t.Helper()
		st, err := store.ReadAnalyticsPrecomputeStatus(ctx, pool, name, keys)
		if err != nil {
			t.Fatalf("status %s: %v", name, err)
		}
		return st
	}

	// t0: A fails and is recorded; B publishes in the same pass.
	pass()
	a, b := status(names[0], []string{"a"}), status(names[1], []string{"b"})
	if a.FailureCount != 1 || a.Present != 0 || b.Present != 1 || b.FailureCount != 0 || !b.OldestGeneratedAt.Equal(t0) {
		t.Fatalf("after the first pass: A %+v B %+v", a, b)
	}

	// +5m: A's 5 minute backoff has passed; it fails again (10 minute delay). B is fresh.
	now = t0.Add(5 * time.Minute)
	pass()
	if a = status(names[0], []string{"a"}); a.FailureCount != 2 || aCalls != 2 {
		t.Fatalf("A after its retry: %+v builds %d", a, aCalls)
	}

	// +10m: B is due again; A is still backed off (until +15m) and must not hold B back.
	now = t0.Add(10 * time.Minute)
	pass()
	b = status(names[1], []string{"b"})
	if !b.OldestGeneratedAt.Equal(now) {
		t.Fatalf("B was not republished while A is backed off: %+v (want generated_at %v)", b, now)
	}
	if aCalls != 2 {
		t.Fatalf("A was built %d times: it must stay skipped until its backoff ends", aCalls)
	}
}
