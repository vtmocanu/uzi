package store_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPMCreateOutcome pins how pmCreateOutcome decides database ownership after a
// CREATE DATABASE attempt.
func TestPMCreateOutcome(t *testing.T) {
	pg := func(unlocalized string) error {
		return &pgconn.PgError{Severity: "ERREUR", SeverityUnlocalized: unlocalized, Code: "42P04"}
	}
	exec := func(err error) error { return &pmAdminErr{Stage: pmStageExec, Err: err} }
	cases := []struct {
		name                string
		err                 error
		wantCreated, wantAm bool
	}{
		{"nil", nil, true, false},
		{"connect stage", &pmAdminErr{Stage: pmStageConnect, Err: errors.New("refused")}, false, false},
		{"marker stage", &pmAdminErr{Stage: pmStageMarker, Err: errors.New("no marker")}, false, false},
		{"exec ERROR", exec(pg("ERROR")), false, false},
		{"exec FATAL", exec(pg("FATAL")), false, true},
		{"exec PANIC", exec(pg("PANIC")), false, true},
		{"exec plain", exec(errors.New("conn reset")), false, true},
		{"exec context canceled", exec(context.Canceled), false, true},
		{"unwrapped injected error", errors.New("simulated"), false, true},
		{"unwrapped PgError ERROR", pg("ERROR"), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created, amb := pmCreateOutcome(tc.err)
			if created != tc.wantCreated || amb != tc.wantAm {
				t.Fatalf("pmCreateOutcome = (created %v, ambiguous %v), want (%v, %v)", created, amb, tc.wantCreated, tc.wantAm)
			}
		})
	}
}

// pmGuardEnv builds the smallest pmEnv the sampler and the pool config need: a throwaway output
// file, an empty pid table and a candidate. It opens no connection.
func pmGuardEnv(t *testing.T, dsn string, cand pmCand) *pmEnv {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "out.jsonl"))
	if err != nil {
		t.Fatalf("create out: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &pmEnv{t: t, out: &pmOut{f: f}, dsn: dsn, cand: cand, start: time.Now(), pids: map[uint32]*pmPID{}}
}

// TestPMWithSamplerJoinsOnGoexit proves that a runtime.Goexit in the body (what t.Fatalf does)
// cancels the sampler's read context and joins its goroutine before the caller's earlier
// defers run.
func TestPMWithSamplerJoinsOnGoexit(t *testing.T) {
	e := pmGuardEnv(t, "", pmCand{Name: "T"})
	e.curPID.Store(4242)
	e.mu.Lock()
	e.pidRec(4242)
	e.mu.Unlock()
	entered := make(chan struct{}, 1)
	var mu sync.Mutex
	var readErr error
	read := func(ctx context.Context, _ uint32) (pmMem, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		mu.Lock()
		readErr = ctx.Err()
		mu.Unlock()
		return pmMem{}, ctx.Err()
	}
	var s *pmSampler
	var cleanupRan, doneClosed bool
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer func() {
			cleanupRan = true
			select {
			case <-s.done:
				doneClosed = true
			default:
			}
		}()
		pmWithSampler(func() *pmSampler {
			s = newPMSampler(context.Background(), e, read, 5*time.Millisecond)
			return s
		}, func(*pmSampler) {
			<-entered
			runtime.Goexit()
		})
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("pmWithSampler did not cancel and join the sampler after Goexit")
	}
	if !cleanupRan {
		t.Fatal("the caller's deferred cleanup did not run")
	}
	if !doneClosed {
		t.Error("the sampler goroutine was still running when the caller's earlier defer ran")
	}
	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(readErr, context.Canceled) {
		t.Errorf("blocked read saw %v, want context.Canceled", readErr)
	}
}

// TestPMSamplerStopKeepsHealthyRead proves Stop is graceful (healthy reads never see a
// cancelled context), escalates to cancellation only after joinWait, and caches its result.
func TestPMSamplerStopKeepsHealthyRead(t *testing.T) {
	t.Run("healthy reads", func(t *testing.T) {
		e := pmGuardEnv(t, "", pmCand{Name: "T"})
		e.curPID.Store(4242)
		var calls, cancelled atomic.Int64
		read := func(ctx context.Context, _ uint32) (pmMem, error) {
			calls.Add(1)
			if ctx.Err() != nil {
				cancelled.Add(1)
			}
			return pmMem{PrivateKB: 100, AnonymousKB: 50}, nil
		}
		s := newPMSampler(context.Background(), e, read, 5*time.Millisecond)
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() < 3 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		first := s.Stop()
		if first.N == 0 {
			t.Fatalf("Stop result has no samples: %+v", first)
		}
		if first.Errors != 0 {
			t.Errorf("Stop result has %d errors (first: %s)", first.Errors, first.FirstError)
		}
		if n := cancelled.Load(); n != 0 {
			t.Errorf("%d reads saw a cancelled context before or during a graceful Stop", n)
		}
		if again := s.Stop(); again != first {
			t.Errorf("second Stop = %+v, want %+v", again, first)
		}
		if closed := s.Close(); closed != first {
			t.Errorf("Close after Stop = %+v, want %+v", closed, first)
		}
	})
	t.Run("in-flight read survives Stop", func(t *testing.T) {
		e := pmGuardEnv(t, "", pmCand{Name: "T"})
		e.curPID.Store(4242)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		var mu sync.Mutex
		var errAfterWait error
		read := func(ctx context.Context, _ uint32) (pmMem, error) {
			first := false
			once.Do(func() { first = true })
			if !first {
				return pmMem{PrivateKB: 100, AnonymousKB: 50}, nil
			}
			close(entered)
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
			mu.Lock()
			errAfterWait = ctx.Err()
			mu.Unlock()
			return pmMem{PrivateKB: 100, AnonymousKB: 50}, nil
		}
		s := newPMSampler(context.Background(), e, read, 5*time.Millisecond)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the read never started")
		}
		stopped := make(chan pmSamplerResult, 1)
		go func() { stopped <- s.Stop() }()
		stopDeadline := time.Now().Add(5 * time.Second)
		for !s.stopRequested() {
			if time.Now().After(stopDeadline) {
				close(release)
				t.Fatal("Stop never requested a stop")
			}
			time.Sleep(time.Millisecond)
		}
		close(release)
		var res pmSamplerResult
		select {
		case res = <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return after the read was released")
		}
		mu.Lock()
		got := errAfterWait
		mu.Unlock()
		if got != nil {
			t.Errorf("the in-flight read saw ctx.Err() = %v at completion, want nil (graceful Stop must not cancel first)", got)
		}
		if res.N == 0 {
			t.Errorf("the in-flight read's sample was not recorded: %+v", res)
		}
	})
	t.Run("timeout after stop request counts as error", func(t *testing.T) {
		e := pmGuardEnv(t, "", pmCand{Name: "T"})
		e.curPID.Store(4242)
		e.mu.Lock()
		e.pidRec(4242)
		e.mu.Unlock()
		entered := make(chan struct{}, 1)
		var sp atomic.Pointer[pmSampler]
		read := func(_ context.Context, _ uint32) (pmMem, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			deadline := time.Now().Add(5 * time.Second)
			var s *pmSampler
			for s == nil && time.Now().Before(deadline) {
				if s = sp.Load(); s == nil {
					time.Sleep(time.Millisecond)
				}
			}
			for s != nil && !s.stopRequested() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			// The read's own timeout fires while the sampler context is still live.
			return pmMem{}, fmt.Errorf("read: %w", context.DeadlineExceeded)
		}
		s := newPMSampler(context.Background(), e, read, 5*time.Millisecond)
		sp.Store(s)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the read never started")
		}
		res := s.Stop()
		if res.Errors != 1 || res.Dropped != 0 {
			t.Fatalf("timeout after a stop request: Errors=%d Dropped=%d, want 1 and 0 (%+v)", res.Errors, res.Dropped, res)
		}
	})
	t.Run("blocked read escalates", func(t *testing.T) {
		e := pmGuardEnv(t, "", pmCand{Name: "T"})
		e.curPID.Store(4242)
		e.mu.Lock()
		e.pidRec(4242)
		e.mu.Unlock()
		entered := make(chan struct{}, 1)
		read := func(ctx context.Context, _ uint32) (pmMem, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return pmMem{}, ctx.Err()
		}
		s := newPMSampler(context.Background(), e, read, 5*time.Millisecond)
		s.joinWait = 50 * time.Millisecond
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the read never started")
		}
		got := make(chan pmSamplerResult, 1)
		go func() { got <- s.Stop() }()
		var first pmSamplerResult
		select {
		case first = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not escalate to cancelling a blocked read")
		}
		if first.Errors != 0 {
			t.Errorf("a read cancelled by Stop counted as %d errors (first: %s)", first.Errors, first.FirstError)
		}
		if first.Dropped == 0 {
			t.Errorf("a read cancelled by Stop was not counted as dropped: %+v", first)
		}
		if again := s.Stop(); again != first {
			t.Errorf("second Stop = %+v, want %+v", again, first)
		}
		if closed := s.Close(); closed != first {
			t.Errorf("Close after Stop = %+v, want %+v", closed, first)
		}
	})
}

func TestPMRoundLoop(t *testing.T) {
	const step = 10 * time.Second
	cases := []struct {
		name       string
		minRounds  int
		recycle    bool
		maxWait    time.Duration
		pids       func(r int) int
		wantRounds int
		wantErr    string
	}{
		{"non-recycle stops at minRounds", 3, false, time.Nanosecond, func(int) int { return 1 }, 3, ""},
		{"recycle with four recycles", 2, true, time.Hour, func(r int) int { return r + 1 }, 4, ""},
		{"recycle waits for minRounds", 6, true, time.Hour, func(r int) int { return r + 1 }, 6, ""},
		{"deadline before minRounds errors", 5, true, 15 * time.Second, func(int) int { return 1 }, 2, "2 of 5"},
		{"deadline after minRounds with three recycles stops", 2, true, 15 * time.Second, func(int) int { return 4 }, 2, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cur := 0
			rounds, err := pmRoundLoop(tc.minRounds, tc.recycle, tc.maxWait,
				func() time.Duration { return time.Duration(cur) * step },
				func(r int) int {
					cur = r
					return tc.pids(r)
				})
			if rounds != tc.wantRounds {
				t.Errorf("rounds = %d, want %d", rounds, tc.wantRounds)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "rounds") {
				t.Fatalf("error = %v, want it to mention %q rounds", err, tc.wantErr)
			}
		})
	}
}

func TestPMPoolConfig(t *testing.T) {
	const base = "postgres://localhost:5432/x?sslmode=disable"
	candA := pmCand{Name: "A"}
	candB := pmCand{Name: "B128", StmtCap: 128}
	cases := []struct {
		name    string
		dsn     string
		cand    pmCand
		wantErr bool
	}{
		{"plain A", base, candA, false},
		{"plain B128", base, candB, false},
		{"exec mode", base + "&default_query_exec_mode=exec", candA, true},
		{"simple_protocol mode", base + "&default_query_exec_mode=simple_protocol", candA, true},
		{"describe_exec mode", base + "&default_query_exec_mode=describe_exec", candA, true},
		{"DSN capacity under A", base + "&statement_cache_capacity=64", candA, true},
		{"DSN capacity overridden by B128", base + "&statement_cache_capacity=64", candB, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := pmGuardEnv(t, tc.dsn, tc.cand).poolConfig()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "would not measure the statement cache") {
					t.Fatalf("poolConfig error = %v, want a would-not-measure error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("poolConfig: %v", err)
			}
			if got := cfg.ConnConfig.StatementCacheCapacity; got != tc.cand.capacity() {
				t.Errorf("capacity = %d, want %d", got, tc.cand.capacity())
			}
		})
	}
}

func TestPMCheckPlanCacheMode(t *testing.T) {
	if err := pmCheckPlanCacheMode("auto"); err != nil {
		t.Errorf("auto rejected: %v", err)
	}
	for _, m := range []string{"force_generic_plan", "force_custom_plan"} {
		if err := pmCheckPlanCacheMode(m); err == nil {
			t.Errorf("%s accepted", m)
		}
	}
}

// pmFakeRow and pmFakeQuerier script pmCheckMarker's queries without a database.
type pmFakeRow struct{ scan func(dest ...any) error }

func (r pmFakeRow) Scan(dest ...any) error { return r.scan(dest...) }

type pmFakeQuerier struct {
	t      *testing.T
	sqls   []string
	args   [][]any // the bind arguments of each query, parallel to sqls
	script []func(dest ...any) error
}

func (q *pmFakeQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	q.sqls = append(q.sqls, sql)
	q.args = append(q.args, args)
	i := len(q.sqls) - 1
	if i >= len(q.script) {
		q.t.Fatalf("unscripted query %d: %s", i+1, sql)
	}
	return pmFakeRow{scan: q.script[i]}
}

func pmScanInts(vals ...int) func(dest ...any) error {
	return func(dest ...any) error {
		for i, v := range vals {
			p, ok := dest[i].(*int)
			if !ok {
				return errors.New("unexpected scan target")
			}
			*p = v
		}
		return nil
	}
}

// TestPMCheckMarkerRunMarker: with UZI_EVIDENCE_RUN_MARKER unset only the fixed marker is read; with
// it set the run marker is read right after the fixed one and must be the table's single row.
func TestPMCheckMarkerRunMarker(t *testing.T) {
	ctx := context.Background()
	const marker = "cdr-4894-unit"
	assertOrder := func(t *testing.T, q *pmFakeQuerier, wants ...string) {
		t.Helper()
		if len(q.sqls) != len(wants) {
			t.Fatalf("ran %d queries, want %d: %q", len(q.sqls), len(wants), q.sqls)
		}
		for i, w := range wants {
			if !strings.Contains(q.sqls[i], w) {
				t.Errorf("query %d = %q, want it to contain %q", i+1, q.sqls[i], w)
			}
		}
	}
	// The run-marker query must have run exactly once and bound exactly the environment value.
	assertMarkerArg := func(t *testing.T, q *pmFakeQuerier) {
		t.Helper()
		found := 0
		for i, sql := range q.sqls {
			if !strings.Contains(sql, "uzi_test_harness.run_marker") {
				continue
			}
			found++
			if len(q.args[i]) != 1 || q.args[i][0] != marker {
				t.Errorf("run-marker query bound %#v, want exactly [%q]", q.args[i], marker)
			}
		}
		if found != 1 {
			t.Errorf("%d run-marker queries ran, want 1", found)
		}
	}
	t.Run("unset", func(t *testing.T) {
		t.Setenv(pmRunMarkerEnv, "")
		q := &pmFakeQuerier{t: t, script: []func(dest ...any) error{pmScanInts(1)}}
		if err := pmCheckMarker(ctx, q); err != nil {
			t.Fatal(err)
		}
		assertOrder(t, q, "database_marker")
	})
	t.Run("ok", func(t *testing.T) {
		t.Setenv(pmRunMarkerEnv, marker)
		q := &pmFakeQuerier{t: t, script: []func(dest ...any) error{pmScanInts(1), pmScanInts(1, 1)}}
		if err := pmCheckMarker(ctx, q); err != nil {
			t.Fatal(err)
		}
		assertOrder(t, q, "database_marker", "uzi_test_harness.run_marker")
		assertMarkerArg(t, q)
	})
	t.Run("the fixed marker comes first", func(t *testing.T) {
		t.Setenv(pmRunMarkerEnv, marker)
		q := &pmFakeQuerier{t: t, script: []func(dest ...any) error{pmScanInts(0)}}
		if err := pmCheckMarker(ctx, q); err == nil || !strings.Contains(err.Error(), "recovery-reset-v1") {
			t.Fatalf("err = %v, want the fixed-marker refusal", err)
		}
		assertOrder(t, q, "database_marker")
	})
	for _, c := range []struct {
		name   string
		script func(dest ...any) error
	}{
		{"table missing", func(...any) error { return errors.New(`relation "uzi_test_harness.run_marker" does not exist`) }},
		{"no row", pmScanInts(0, 0)},
		{"a different value", pmScanInts(1, 0)},
		{"two rows, one of them equal", pmScanInts(2, 1)},
		{"two rows, neither equal", pmScanInts(2, 0)},
	} {
		t.Run("refuses: "+c.name, func(t *testing.T) {
			t.Setenv(pmRunMarkerEnv, marker)
			q := &pmFakeQuerier{t: t, script: []func(dest ...any) error{pmScanInts(1), c.script}}
			if err := pmCheckMarker(ctx, q); err == nil || !strings.Contains(err.Error(), "run_marker") {
				t.Fatalf("err = %v, want a refusal naming run_marker", err)
			}
			assertOrder(t, q, "database_marker", "uzi_test_harness.run_marker")
			assertMarkerArg(t, q)
		})
	}
}

// TestPMCheckMarkerRealDBLiveDB runs pmCheckMarker against the real throwaway database with the
// refusal cases the fakes can only script: a run_marker holding a different value, two rows, and no
// row. Every change is made inside one transaction that is always rolled back, so the container's own
// run_marker row is back exactly as before at the end (a crash or a failed test aborts the transaction
// with the connection); pmCheckMarker takes the transaction as its querier. When the table does not
// exist (a database without the run marker) it is created inside the same transaction and rolled
// back with it. The rows are changed with DELETE and INSERT only, which take row locks and leave
// concurrent readers on the committed state.
func TestPMCheckMarkerRealDBLiveDB(t *testing.T) {
	adminDSN := os.Getenv("UZI_TEST_DATABASE_URL")
	if adminDSN == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	// The fixed marker is required of the connected database, as for every harness test.
	if err := pmCheckMarker(ctx, conn); err != nil {
		t.Fatalf("refusing to run: %v; initialise a throwaway database with e2e/test-database-marker.sql", err)
	}
	// What the table holds before and after, to prove the rollback restored it exactly.
	snapshot := func() string {
		var table *string
		if err := conn.QueryRow(ctx, `SELECT to_regclass('uzi_test_harness.run_marker')::text`).Scan(&table); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if table == nil {
			return "<no table>"
		}
		var rows []string
		r, err := conn.Query(ctx, `SELECT marker FROM uzi_test_harness.run_marker ORDER BY marker`)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		defer r.Close()
		for r.Next() {
			var m string
			if err := r.Scan(&m); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			rows = append(rows, m)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return strings.Join(rows, "|")
	}
	before := snapshot()

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	func() {
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS uzi_test_harness.run_marker (marker text PRIMARY KEY)`); err != nil {
			t.Fatalf("ensure run_marker in the transaction: %v", err)
		}
		const want = "pm-real-db-want"
		t.Setenv(pmRunMarkerEnv, want)
		for _, c := range []struct {
			name    string
			rows    []string
			refuses bool
		}{
			{"exactly the env value", []string{want}, false},
			{"no row", nil, true},
			{"a different value", []string{"pm-real-db-other"}, true},
			{"two rows, one of them equal", []string{want, "pm-real-db-other"}, true},
			{"two rows, neither equal", []string{"pm-real-db-a", "pm-real-db-b"}, true},
		} {
			if _, err := tx.Exec(ctx, `DELETE FROM uzi_test_harness.run_marker`); err != nil {
				t.Fatalf("%s: clear: %v", c.name, err)
			}
			for _, m := range c.rows {
				if _, err := tx.Exec(ctx, `INSERT INTO uzi_test_harness.run_marker (marker) VALUES ($1)`, m); err != nil {
					t.Fatalf("%s: insert: %v", c.name, err)
				}
			}
			err := pmCheckMarker(ctx, tx)
			switch {
			case c.refuses && (err == nil || !strings.Contains(err.Error(), "run_marker")):
				t.Errorf("%s: err = %v, want a refusal naming run_marker", c.name, err)
			case !c.refuses && err != nil:
				t.Errorf("%s: err = %v, want nil", c.name, err)
			}
		}
	}()
	if after := snapshot(); after != before {
		t.Fatalf("run_marker was not restored: before %q, after %q", before, after)
	}
}

func pmGuardPrefix() string {
	return "pm_" + strings.ReplaceAll(uuid.New().String(), "-", "")
}

// TestPoolMemoryHarnessDDLGuardsLiveDB proves against a real throwaway server that the harness
// DDL is marker-guarded and that clone creation and cleanup only ever touch databases the
// invocation itself created. It skips only when no database is configured.
func TestPoolMemoryHarnessDDLGuardsLiveDB(t *testing.T) {
	adminDSN := os.Getenv("UZI_TEST_DATABASE_URL")
	if adminDSN == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via ./e2e/run-store-it.sh for live-DB coverage")
	}
	ctx := context.Background()
	pmRequireThrowawayDB(ctx, t, adminDSN)

	// Both helpers report on the *testing.T they are given, so a subtest never fails its parent.
	dbExists := func(tt *testing.T, name string) bool {
		tt.Helper()
		c, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			tt.Fatalf("dbExists connect: %v", err)
		}
		defer func() { _ = c.Close(ctx) }()
		if err := pmCheckMarker(ctx, c); err != nil {
			tt.Fatalf("dbExists marker: %v", err)
		}
		var ok bool
		if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&ok); err != nil {
			tt.Fatalf("dbExists query: %v", err)
		}
		return ok
	}
	// makeDB creates a fixture database directly from template0 and registers its exact-name drop
	// on tt.
	makeDB := func(tt *testing.T, name string) {
		tt.Helper()
		if err := pmAdminExec(ctx, adminDSN, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" TEMPLATE template0"); err != nil {
			tt.Fatalf("create fixture %s: %v", name, err)
		}
		tt.Cleanup(func() {
			if err := pmDropDB(adminDSN, name); err != nil {
				tt.Errorf("drop fixture %s: %v", name, err)
			}
		})
	}

	outFile, err := os.Create(filepath.Join(t.TempDir(), "out.jsonl"))
	if err != nil {
		t.Fatalf("create out: %v", err)
	}
	defer func() { _ = outFile.Close() }()

	lab, err := newPMLab(t, &pmOut{f: outFile}, adminDSN, t.TempDir(), "default")
	if err != nil {
		t.Fatalf("new lab: %v", err)
	}
	labPrefix, tplName := lab.prefix, lab.templateName
	makeDB(t, tplName)

	t.Run("unmarked connection", func(t *testing.T) {
		p := pmGuardPrefix()
		unmarked := p + "_unmarked"
		probe := p + "_probe"
		makeDB(t, unmarked)
		probeCreated := false
		t.Cleanup(func() { // safety net: drop the probe only if this test's CREATE was acknowledged
			if !probeCreated {
				return
			}
			if err := pmDropDB(adminDSN, probe); err != nil {
				t.Errorf("drop probe %s: %v", probe, err)
			}
		})
		udsn := pmDSNForDB(t, adminDSN, unmarked)
		uc, err := pgx.Connect(ctx, udsn)
		if err != nil {
			t.Fatalf("connect unmarked: %v", err)
		}
		pre := pmCheckMarker(ctx, uc)
		_ = uc.Close(ctx)
		if pre == nil {
			t.Fatal("precondition: the unmarked database unexpectedly carries the marker")
		}
		err = pmAdminExec(ctx, udsn, "CREATE DATABASE "+pgx.Identifier{probe}.Sanitize())
		probeCreated = err == nil
		var ae *pmAdminErr
		if !errors.As(err, &ae) || ae.Stage != pmStageMarker {
			t.Fatalf("pmAdminExec on unmarked db = %v, want marker-stage pmAdminErr", err)
		}
		if dbExists(t, probe) {
			t.Fatalf("probe database %s was created despite the missing marker", probe)
		}
	})

	t.Run("distinct names", func(t *testing.T) {
		// Two invocations through the measurement's own initialization path must not share a
		// template or clone name.
		la, err := newPMLab(t, lab.out, adminDSN, t.TempDir(), "default")
		if err != nil {
			t.Fatalf("new lab: %v", err)
		}
		lb, err := newPMLab(t, lab.out, adminDSN, t.TempDir(), "default")
		if err != nil {
			t.Fatalf("new lab: %v", err)
		}
		if la.prefix == lb.prefix || la.templateName == lb.templateName {
			t.Fatalf("two invocations share a prefix or template: %q/%q vs %q/%q", la.prefix, la.templateName, lb.prefix, lb.templateName)
		}
		ca, erra := pmDBName(la.prefix, "_mem_a_r1")
		cb, errb := pmDBName(lb.prefix, "_mem_a_r1")
		if erra != nil || errb != nil || ca == cb {
			t.Fatalf("clone names %q, %q (errs %v, %v), want distinct valid names", ca, cb, erra, errb)
		}
		a := la.prefix
		if _, err := pmDBName(a, strings.Repeat("a", 40)); err == nil {
			t.Error("over-long name accepted")
		}
		if got, err := pmDBName(a, "_Mem_R1"); err != nil || got != a+"_mem_r1" {
			t.Errorf("uppercase suffix: got %q, %v", got, err)
		}
		for _, bad := range []string{"_a-b", `_a"b`, "_a b"} {
			if _, err := pmDBName(a, bad); err == nil {
				t.Errorf("suffix %q accepted", bad)
			}
		}
	})

	t.Run("plan cache mode guard", func(t *testing.T) {
		name := pmGuardPrefix() + "_plan"
		makeDB(t, name)
		dsn := pmDSNForDB(t, adminDSN, name)
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("options", "-c plan_cache_mode=force_custom_plan")
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
		acquire := func(dsn string) (*pgxpool.Conn, *pgxpool.Pool, error) {
			cfg, err := pmGuardEnv(t, dsn, pmCand{Name: "A"}).poolConfig()
			if err != nil {
				t.Fatalf("poolConfig: %v", err)
			}
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatalf("new pool: %v", err)
			}
			c, err := pool.Acquire(ctx)
			return c, pool, err
		}
		c, pool, err := acquire(u.String())
		if c != nil {
			c.Release()
		}
		pool.Close()
		var pgErr *pgconn.PgError
		if err == nil || !strings.Contains(err.Error(), "want auto") || errors.As(err, &pgErr) {
			t.Fatalf("Acquire with plan_cache_mode=force_custom_plan = %v, want the harness guard's own \"want auto\" error and not a server PgError", err)
		}
		c, pool, err = acquire(dsn)
		if err != nil {
			pool.Close()
			t.Fatalf("Acquire with the plain DSN: %v", err)
		}
		c.Release()
		pool.Close()
	})

	victim := labPrefix + "_victim"
	makeDB(t, victim)
	t.Run("collision", func(t *testing.T) {
		l := *lab
		l.t = t
		ran := false
		err := l.clone(ctx, "victim", func(string, string, *pmObserver) { ran = true })
		if err == nil {
			t.Fatal("clone over a pre-existing database returned nil")
		}
		if strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("a definite server ERROR was classified ambiguous: %v", err)
		}
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "42P04" {
			t.Fatalf("clone error = %v, want a *pgconn.PgError with code 42P04 (duplicate_database)", err)
		}
		if ran {
			t.Fatal("fn ran although the CREATE failed")
		}
	})
	if !dbExists(t, victim) {
		t.Fatalf("pre-existing database %s was dropped", victim)
	}

	foreign := "pm_" + strings.ReplaceAll(uuid.New().String(), "-", "") + "_foreign"
	makeDB(t, foreign)
	okName := labPrefix + "_ok"
	okCreated := false // set inside fn, which clone runs only after an acknowledged CREATE
	t.Cleanup(func() { // safety net: drop okName only if this test created it and it was left behind
		if !okCreated || !dbExists(t, okName) {
			return
		}
		if err := pmDropDB(adminDSN, okName); err != nil {
			t.Errorf("drop %s: %v", okName, err)
		}
	})
	t.Run("owned-only cleanup", func(t *testing.T) {
		l := *lab
		l.t = t
		ran := false
		err := l.clone(ctx, "ok", func(name, _ string, _ *pmObserver) {
			ran = true
			okCreated = true
			if name != okName {
				t.Errorf("clone name %q, want %q", name, okName)
			}
			if !dbExists(t, name) {
				t.Errorf("clone %s does not exist inside fn", name)
			}
		})
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		if !ran {
			t.Fatal("fn did not run")
		}
	})
	if dbExists(t, okName) {
		t.Errorf("owned clone %s was not dropped", okName)
	}
	for _, keep := range []string{foreign, victim} {
		if !dbExists(t, keep) {
			t.Errorf("database %s that this lab did not create was dropped", keep)
		}
	}

	ambName := labPrefix + "_amb"
	ambCreated := false // the injected exec saw the real CREATE acknowledged
	t.Cleanup(func() {
		if !ambCreated {
			return // a failed or colliding CREATE never authorizes a drop
		}
		if err := pmDropDB(adminDSN, ambName); err != nil {
			t.Errorf("drop %s: %v", ambName, err)
		}
	})
	var recorded []string
	lab2 := *lab
	lab2.exec = func(ctx context.Context, dsn, sql string) error {
		recorded = append(recorded, sql)
		err := pmAdminExec(ctx, dsn, sql)
		if err == nil && strings.HasPrefix(sql, "CREATE DATABASE") {
			ambCreated = true
			return errors.New("simulated lost acknowledgement")
		}
		return err
	}
	t.Run("ambiguous creation", func(t *testing.T) {
		lab2 := lab2
		lab2.t = t
		ran := false
		err := lab2.clone(ctx, "amb", func(string, string, *pmObserver) { ran = true })
		if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "preserved") {
			t.Fatalf("clone error = %v, want ambiguous/preserved", err)
		}
		if ran {
			t.Fatal("fn ran although creation was ambiguous")
		}
	})
	for _, s := range recorded {
		if strings.Contains(s, "DROP") {
			t.Errorf("a DROP was issued after an ambiguous CREATE: %s", s)
		}
	}
	if !dbExists(t, ambName) {
		t.Errorf("database %s was not preserved after the ambiguous CREATE", ambName)
	}
}
