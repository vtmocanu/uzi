package store

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Issue #4771 m1: the stored analytics documents, their invalidation triggers and the session that
// builds and publishes them. Tests share one database and run serially (no t.Parallel), so each one
// starts by emptying the docs table and cleans up only the users and repos it created.

const apSection = "ap-test-section"

type apEnv struct {
	ctx  context.Context
	pool *pgxpool.Pool
	q    *Queries
}

func apOpenEnv(t *testing.T) apEnv {
	t.Helper()
	ctx, pool, q := openRepoActivityLiveDB(t)
	raExec(ctx, t, pool, `DELETE FROM analytics_precomputed_docs`)
	raExec(ctx, t, pool, `DELETE FROM analytics_precomputed_section_state`)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM analytics_precomputed_section_state`) })
	e := apEnv{ctx: ctx, pool: pool, q: q}
	// A previous failed run may have left the lock held by a session that is still ending.
	s := e.acquire(t, 10*time.Second)
	e.closeOK(t, s)
	return e
}

func (e apEnv) counter(t *testing.T) int64 {
	t.Helper()
	n, err := e.q.ReadAnalyticsPrecomputeCounter(e.ctx)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return n
}

func (e apEnv) publications(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := e.pool.QueryRow(e.ctx, `SELECT publications FROM analytics_precomputed_state WHERE id`).Scan(&n); err != nil {
		t.Fatalf("read publications: %v", err)
	}
	return n
}

func (e apEnv) docCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM analytics_precomputed_docs`).Scan(&n); err != nil {
		t.Fatalf("count docs: %v", err)
	}
	return n
}

// acquire polls until a session opens or the wait ends.
func (e apEnv) acquire(t *testing.T, wait time.Duration) *AnalyticsPrecomputeSession {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
		if err != nil {
			t.Fatalf("open session: %v", err)
		}
		if ok {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("the precompute lock was not acquirable within %v", wait)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (e apEnv) closeOK(t *testing.T, s *AnalyticsPrecomputeSession) {
	t.Helper()
	unlocked, err := s.Close(e.ctx)
	if err != nil || !unlocked {
		t.Fatalf("Close = (%v, %v), want (true, nil)", unlocked, err)
	}
}

// open returns a session closed at test end whatever state it is in.
func (e apEnv) open(t *testing.T) *AnalyticsPrecomputeSession {
	t.Helper()
	s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
	if err != nil || !ok {
		t.Fatalf("OpenAnalyticsPrecomputeSession = (%v, %v), want acquired", ok, err)
	}
	t.Cleanup(func() { _, _ = s.Close(context.Background()) })
	return s
}

func apNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func apDocs(prefix string, keys ...string) []AnalyticsPrecomputedDoc {
	out := make([]AnalyticsPrecomputedDoc, 0, len(keys))
	for _, k := range keys {
		out = append(out, AnalyticsPrecomputedDoc{Key: k, Document: []byte(prefix + ":" + k)})
	}
	return out
}

// publish builds (reads the counter) and publishes docs on a fresh session, then closes it.
func (e apEnv) publish(t *testing.T, at time.Time, docs []AnalyticsPrecomputedDoc) int64 {
	t.Helper()
	s := e.open(t)
	var counter int64
	if err := s.RunBuild(e.ctx, func(_ context.Context, _ *AnalyticsSnapshot, c int64) error { counter = c; return nil }); err != nil {
		t.Fatalf("RunBuild: %v", err)
	}
	if err := s.Publish(e.ctx, apSection, counter, at, docs); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	e.closeOK(t, s)
	return counter
}

// assertSet requires the section to hold exactly docs, all generated at at, read in ONE statement.
func (e apEnv) assertSet(t *testing.T, label string, at time.Time, docs []AnalyticsPrecomputedDoc) {
	t.Helper()
	rows, err := e.q.ListAnalyticsPrecomputedDocs(e.ctx, apSection)
	if err != nil {
		t.Fatalf("%s: list: %v", label, err)
	}
	want := append([]AnalyticsPrecomputedDoc(nil), docs...)
	sort.Slice(want, func(i, j int) bool { return want[i].Key < want[j].Key })
	if len(rows) != len(want) {
		t.Fatalf("%s: %d docs, want %d (%v)", label, len(rows), len(want), rows)
	}
	for i, r := range rows {
		if r.VariantKey != want[i].Key || !bytes.Equal(r.Document, want[i].Document) || !r.GeneratedAt.Time.Equal(at) {
			t.Fatalf("%s: doc %d = (%q, %q, %v), want (%q, %q, %v)", label, i, r.VariantKey, r.Document, r.GeneratedAt.Time, want[i].Key, want[i].Document, at)
		}
	}
}

func apWait(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// apGo runs fn on its own goroutine and registers a cleanup that calls cancel (which must cancel
// the context fn uses, and release any hook fn blocks in) and then waits for fn to return. Cleanups
// run in reverse order, so register the cleanup of every connection, transaction or session fn uses
// before calling apGo: a test that fails mid-way then never releases a resource a worker still holds.
func apGo(t *testing.T, cancel context.CancelFunc, fn func() error) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		ch <- fn()
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			// Report the hang, but keep waiting: the cleanups after this one release what the
			// worker uses. The test binary's own timeout bounds a genuine hang.
			t.Errorf("background worker did not exit 15s after cancellation; still waiting")
			<-exited
		}
	})
	return ch
}

// waitLockWait polls until backend pid is waiting on a lock that backend blocker holds (the
// positive barrier that replaces inferring "blocked" from elapsed time), bounded at 10 seconds.
func (e apEnv) waitLockWait(t *testing.T, pid, blocker int64, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1 AND wait_event_type = 'Lock' AND $2::int = ANY(pg_blocking_pids($1::int))`, pid, blocker).Scan(&n); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s (backend %d) never waited on a lock held by backend %d", what, pid, blocker)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func apSQLState(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// seedRepo creates a user, a connection and n disabled repos, removed with the user at test end.
func (e apEnv) seedRepos(t *testing.T, n int) (user, conn uuid.UUID, repos []uuid.UUID) {
	t.Helper()
	user, conn = raSeedUserConn(e.ctx, t, e.pool, true)
	for i := 0; i < n; i++ {
		repos = append(repos, raSeedRepo(e.ctx, t, e.pool, conn, "ap/"+uuid.NewString(), false))
	}
	return user, conn, repos
}

// Mutation it must catch: split Publish into two transactions (delete+commit, then insert+commit),
// or insert before the delete is part of the same transaction. At every pause point a whole-set
// single-statement reader must see set A complete; after commit, set B complete.
func TestAnalyticsPrecomputeAtomicReplaceLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	atA, atB := apNow().Add(-time.Hour), apNow()
	setA := apDocs("A", "a", "b", "c")
	setB := apDocs("B", "b", "c", "d", "e")
	e.publish(t, atA, setA)
	e.assertSet(t, "before", atA, setA)

	s := e.open(t)
	var counter int64
	if err := s.RunBuild(e.ctx, func(_ context.Context, _ *AnalyticsSnapshot, c int64) error { counter = c; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	paused, resume := make(chan string, 16), make(chan struct{})
	pause := func(label string) {
		select {
		case paused <- label:
		case <-ctx.Done():
			return
		}
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	s.hooks.afterPublishDelete = func() { pause("delete") }
	s.hooks.afterPublishInsert = func(i int) { pause("insert") }
	done := apGo(t, cancel, func() error { return s.Publish(ctx, apSection, counter, atB, setB) })

	for i := 0; i < 1+len(setB); i++ {
		select {
		case label := <-paused:
			e.assertSet(t, "pause "+label, atA, setA)
		case err := <-done:
			t.Fatalf("publish ended before pause %d: %v", i, err)
		case <-time.After(15 * time.Second):
			t.Fatalf("pause %d never reached", i)
		}
		resume <- struct{}{}
	}
	if err := apWait(t, done, "publish"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	e.assertSet(t, "after", atB, setB)
}

// Mutation it must catch: drop the guard (publish without comparing the counter).
func TestAnalyticsPrecomputeCounterGuardLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	at := apNow()
	setA := apDocs("A", "a", "b")
	counter := e.publish(t, at, setA)
	pubs := e.publications(t)

	s := e.open(t)
	for _, stale := range []int64{counter + 1, counter - 1} {
		err := s.Publish(e.ctx, apSection, stale, apNow(), apDocs("B", "x"))
		if !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("Publish(counter %d) = %v, want ErrAnalyticsPrecomputedInvalidated", stale, err)
		}
		if !s.Idle() {
			t.Fatal("session must stay usable after a refused publish")
		}
	}
	e.assertSet(t, "unchanged", at, setA)
	if got := e.publications(t); got != pubs {
		t.Fatalf("publications = %d, want %d", got, pubs)
	}
	e.closeOK(t, s)
}

// Mutation it must catch: remove the trigger function's DELETE of the docs, the counter UPDATE (it
// must move exactly once per deleting transaction, whatever the number of rows), or the deferral
// (docs vanish before COMMIT).
func TestAnalyticsPrecomputeDeleteInvalidatesLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	repoCase := func(name string, del func(user, conn uuid.UUID, repos []uuid.UUID) error) {
		t.Run(name, func(t *testing.T) {
			user, conn, repos := e.seedRepos(t, 2)
			at := apNow()
			setA := apDocs("A", "a", "b", "c")
			e.publish(t, at, setA)
			before := e.counter(t)
			if err := del(user, conn, repos); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if n := e.docCount(t); n != 0 {
				t.Fatalf("%d docs after the delete committed, want 0", n)
			}
			if got := e.counter(t); got != before+1 {
				t.Fatalf("counter = %d, want %d (exactly one increment per deleting transaction)", got, before+1)
			}
		})
	}
	repoCase("repo via DeleteRepoForUser", func(user, _ uuid.UUID, repos []uuid.UUID) error {
		n, err := e.q.DeleteRepoForUser(e.ctx, DeleteRepoForUserParams{ID: repos[0], UserID: user})
		if err == nil && n != 1 {
			err = errors.New("repo not deleted")
		}
		return err
	})
	repoCase("connection cascading to two repos", func(user, conn uuid.UUID, _ []uuid.UUID) error {
		n, err := e.q.DeleteForgeConnectionForUser(e.ctx, DeleteForgeConnectionForUserParams{ID: conn, UserID: user})
		if err == nil && n != 1 {
			err = errors.New("connection not deleted")
		}
		return err
	})
	repoCase("user cascading to connection and repos", func(user, _ uuid.UUID, _ []uuid.UUID) error {
		_, err := e.pool.Exec(e.ctx, `DELETE FROM users WHERE id = $1`, user)
		return err
	})
	repoCase("two repos in one transaction", func(_, _ uuid.UUID, repos []uuid.UUID) error {
		_, err := e.pool.Exec(e.ctx, `DELETE FROM repos WHERE id = ANY($1)`, repos)
		return err
	})
	t.Run("user without children", func(t *testing.T) {
		user := uuid.New()
		raExec(e.ctx, t, e.pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, user, "ap-"+user.String()+"@e2e")
		e.publish(t, apNow(), apDocs("A", "a"))
		before := e.counter(t)
		raExec(e.ctx, t, e.pool, `DELETE FROM users WHERE id = $1`, user)
		if n := e.docCount(t); n != 0 || e.counter(t) != before+1 {
			t.Fatalf("docs = %d, counter = %d, want 0 and %d", n, e.counter(t), before+1)
		}
	})
	t.Run("deferred until commit", func(t *testing.T) {
		_, _, repos := e.seedRepos(t, 1)
		at := apNow()
		setA := apDocs("A", "a", "b")
		e.publish(t, at, setA)
		before := e.counter(t)
		tx, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(e.ctx, `DELETE FROM repos WHERE id = $1`, repos[0]); err != nil {
			t.Fatal(err)
		}
		var inTx int64
		if err := tx.QueryRow(e.ctx, `SELECT count(*) FROM analytics_precomputed_docs`).Scan(&inTx); err != nil || inTx != int64(len(setA)) {
			t.Fatalf("docs inside the deleting transaction = %d (%v), want %d: the trigger must be deferred", inTx, err, len(setA))
		}
		e.assertSet(t, "other session before commit", at, setA)
		if got := e.counter(t); got != before {
			t.Fatalf("counter moved to %d before commit", got)
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if e.docCount(t) != 0 || e.counter(t) != before+1 {
			t.Fatalf("after commit docs = %d, counter = %d", e.docCount(t), e.counter(t))
		}
	})
}

// Mutation it must catch: an invalidation guard keyed on a session setting (the earlier design used
// uzi.analytics_precomputed_invalidated). A caller that sets it to its own txid must not be able to
// suppress the invalidation. The once-per-transaction guard now lives on the state row, so this
// passes trivially; it stays as a regression guard against reintroducing a session-keyed guard.
func TestAnalyticsPrecomputeInvalidationIgnoresCallerSettingLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 1)
	e.publish(t, apNow(), apDocs("A", "a", "b"))
	before := e.counter(t)

	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(e.ctx, `SELECT set_config('uzi.analytics_precomputed_invalidated', txid_current()::text, true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `DELETE FROM repos WHERE id = $1`, repos[0]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.docCount(t); n != 0 {
		t.Fatalf("%d docs left after a delete whose caller preset the setting, want 0", n)
	}
	if got := e.counter(t); got != before+1 {
		t.Fatalf("counter = %d, want %d", got, before+1)
	}
}

// Mutation it must catch: the once-per-transaction guard removed (the counter then moves once per
// firing) or keyed so a rolled-back firing's marker survives its savepoint.
func TestAnalyticsPrecomputeCounterOncePerTransactionLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 4)
	e.publish(t, apNow(), apDocs("A", "a"))
	before := e.counter(t)

	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	inTx := func() int64 {
		t.Helper()
		var n int64
		if err := tx.QueryRow(e.ctx, `SELECT invalidation FROM analytics_precomputed_state WHERE id`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A rolled-back firing leaves no marker behind: the delete after the savepoint still advances.
	run(`SAVEPOINT sp`)
	run(`DELETE FROM repos WHERE id = $1`, repos[0])
	run(`SET CONSTRAINTS ALL IMMEDIATE`)
	if got := inTx(); got != before+1 {
		t.Fatalf("inside the savepoint counter = %d, want %d", got, before+1)
	}
	run(`ROLLBACK TO SAVEPOINT sp`)
	run(`SET CONSTRAINTS ALL DEFERRED`)
	if got := inTx(); got != before {
		t.Fatalf("after ROLLBACK TO SAVEPOINT counter = %d, want %d", got, before)
	}
	// Several deletes in one transaction (some firing immediately, some at commit) move it once.
	run(`DELETE FROM repos WHERE id = $1`, repos[1])
	run(`SET CONSTRAINTS ALL IMMEDIATE`)
	run(`DELETE FROM repos WHERE id = $1`, repos[2])
	run(`DELETE FROM repos WHERE id = $1`, repos[3])
	run(`SET CONSTRAINTS ALL DEFERRED`)
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.counter(t); got != before+1 {
		t.Fatalf("counter = %d, want exactly %d for one deleting transaction", got, before+1)
	}
	if n := e.docCount(t); n != 0 {
		t.Fatalf("%d docs left, want 0", n)
	}
}

// Mutation it must catch: a trigger that updates the state row once per deleted row (the per-row
// counter update whose COMMIT cost grows quadratically). The load-bearing check is that two
// thousand repos advance the counter exactly once; the time bound is only a generous sanity limit.
func TestAnalyticsPrecomputeBulkDeleteLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, conn := raSeedUserConn(e.ctx, t, e.pool, true)
	const n = 2000
	raProjectSeq++
	base := raProjectSeq
	raProjectSeq += n
	raExec(e.ctx, t, e.pool, `
		INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		SELECT gen_random_uuid(), $1, $2 + g, 'ap-bulk/' || g || '-' || gen_random_uuid()::text, 'https://forge.e2e/x', 'main', false
		FROM generate_series(1, $3::int) g`, conn, base, n)
	e.publish(t, apNow(), apDocs("A", "a"))
	before := e.counter(t)
	start := time.Now()
	tag, err := e.pool.Exec(e.ctx, `DELETE FROM repos WHERE connection_id = $1`, conn)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != n {
		t.Fatalf("deleted %d repos, want %d", tag.RowsAffected(), n)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("deleting %d repos took %v", n, d)
	}
	if got := e.counter(t); got != before+1 {
		t.Fatalf("counter = %d, want %d (one increment for the whole transaction)", got, before+1)
	}
	if c := e.docCount(t); c != 0 {
		t.Fatalf("%d docs left, want 0", c)
	}
}

// Mutation it must catch: the function without its pinned search_path. A session that creates TEMP
// tables named like the state and docs tables must not redirect the trigger's writes to them.
func TestAnalyticsPrecomputeInvalidationIgnoresTempShadowLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 1)
	e.publish(t, apNow(), apDocs("A", "a", "b"))
	before := e.counter(t)

	conn, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// The explicit DROP below removes the temp tables before the connection returns to the pool
	// (pgxpool does not reset sessions).
	defer func() {
		_, _ = conn.Exec(context.Background(), `DROP TABLE IF EXISTS pg_temp.analytics_precomputed_state, pg_temp.analytics_precomputed_docs`)
	}()
	exec(`CREATE TEMP TABLE analytics_precomputed_state (id boolean, invalidation bigint, publications bigint, failure_count int, last_failure_at timestamptz, invalidated_xact xid8)`)
	exec(`INSERT INTO pg_temp.analytics_precomputed_state VALUES (true, 0, 0, 0, NULL, NULL)`)
	exec(`CREATE TEMP TABLE analytics_precomputed_docs (section text, variant_key text, generated_at timestamptz, invalidation bigint, document bytea)`)
	exec(`BEGIN`)
	exec(`DELETE FROM repos WHERE id = $1`, repos[0])
	exec(`COMMIT`)

	if n := e.docCount(t); n != 0 {
		t.Fatalf("%d real docs left after a delete from a session shadowing the tables, want 0", n)
	}
	if got := e.counter(t); got != before+1 {
		t.Fatalf("real counter = %d, want %d", got, before+1)
	}
	var tempCounter int64
	if err := conn.QueryRow(e.ctx, `SELECT invalidation FROM pg_temp.analytics_precomputed_state`).Scan(&tempCounter); err != nil || tempCounter != 0 {
		t.Fatalf("temp shadow counter = %d (%v), want it untouched", tempCounter, err)
	}
}

// Mutation it must catch: a function body that reads a session setting, or a function left on the
// caller's search_path.
func TestAnalyticsPrecomputeFunctionCatalogShapeLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	var src string
	var config []string
	if err := e.pool.QueryRow(e.ctx, `SELECT prosrc, COALESCE(proconfig, '{}') FROM pg_proc WHERE proname = 'analytics_precomputed_invalidate' AND pronamespace = current_schema()::regnamespace`).Scan(&src, &config); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(src, "current_setting(") {
		t.Fatal("the invalidation function must not read a session setting")
	}
	found := false
	for _, c := range config {
		if strings.HasPrefix(c, "search_path=") {
			found = true
			if !strings.HasSuffix(c, "pg_temp") {
				t.Fatalf("function search_path = %q, want pg_temp last", c)
			}
		}
	}
	if !found {
		t.Fatalf("function proconfig = %v, want a pinned search_path", config)
	}
}

// Mutation it must catch: a trigger that fires for a statement that deleted nothing (a statement
// level trigger instead of FOR EACH ROW), a missing TRUNCATE trigger, or the wrong function.
func TestAnalyticsPrecomputeZeroRowAndTruncateLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	user, conn, _ := e.seedRepos(t, 0)
	at := apNow()
	setA := apDocs("A", "a", "b")
	e.publish(t, at, setA)
	before := e.counter(t)

	raExec(e.ctx, t, e.pool, `DELETE FROM repos WHERE id = $1`, uuid.New())
	raExec(e.ctx, t, e.pool, `DELETE FROM users WHERE id = $1`, uuid.New())
	if n, err := e.q.DeleteForgeConnectionForUser(e.ctx, DeleteForgeConnectionForUserParams{ID: conn, UserID: user}); err != nil || n != 1 {
		t.Fatalf("delete connection = (%d, %v)", n, err)
	}
	e.assertSet(t, "after zero-row deletes", at, setA)
	if got := e.counter(t); got != before {
		t.Fatalf("counter = %d, want unchanged %d", got, before)
	}

	// The triggers exist, call the invalidation function and have the documented shape.
	rows, err := e.pool.Query(e.ctx, `
		SELECT t.tgname, c.relname, p.proname,
		       (t.tgtype & 32) <> 0 AS truncate_trigger,
		       (t.tgtype & 1) <> 0 AS row_trigger,
		       t.tgdeferrable AND t.tginitdeferred AS deferred
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE p.proname = 'analytics_precomputed_invalidate' AND NOT t.tgisinternal`)
	if err != nil {
		t.Fatal(err)
	}
	type shape struct {
		table, fn               string
		truncate, row, deferred bool
	}
	got := map[string]shape{}
	for rows.Next() {
		var name string
		var s shape
		if err := rows.Scan(&name, &s.table, &s.fn, &s.truncate, &s.row, &s.deferred); err != nil {
			t.Fatal(err)
		}
		got[name] = s
	}
	rows.Close()
	want := map[string]shape{
		"analytics_precomputed_invalidate_users":          {"users", "analytics_precomputed_invalidate", false, true, true},
		"analytics_precomputed_invalidate_repos":          {"repos", "analytics_precomputed_invalidate", false, true, true},
		"analytics_precomputed_invalidate_users_truncate": {"users", "analytics_precomputed_invalidate", true, false, false},
		"analytics_precomputed_invalidate_repos_truncate": {"repos", "analytics_precomputed_invalidate", true, false, false},
	}
	if len(got) != len(want) {
		t.Fatalf("triggers = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("trigger %s = %+v, want %+v", k, got[k], w)
		}
	}

	// A real TRUNCATE, rolled back so no other test's rows are lost.
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(e.ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `TRUNCATE repos CASCADE`); err != nil {
		t.Fatal(err)
	}
	var docs, counter int64
	if err := tx.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM analytics_precomputed_docs), (SELECT invalidation FROM analytics_precomputed_state WHERE id)`).Scan(&docs, &counter); err != nil {
		t.Fatal(err)
	}
	if docs != 0 || counter != before+1 {
		t.Fatalf("inside TRUNCATE transaction docs = %d, counter = %d, want 0 and %d", docs, counter, before+1)
	}
	if err := tx.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.assertSet(t, "after rolled-back truncate", at, setA)
}

// Mutation it must catch: in the trigger function, DELETE the docs before the UPDATE of the state
// row (or mark the function STABLE): the DELETE then runs on a snapshot taken before a publisher's
// commit and leaves the freshly published set behind.
func TestAnalyticsPrecomputeReadCommittedInterleaveLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 1)
	e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a", "b"))

	s := e.open(t)
	var counter int64
	if err := s.RunBuild(e.ctx, func(_ context.Context, _ *AnalyticsSnapshot, c int64) error { counter = c; return nil }); err != nil {
		t.Fatal(err)
	}
	pubCtx, pubCancel := context.WithCancel(e.ctx)
	paused, resume := make(chan struct{}, 4), make(chan struct{})
	s.hooks.afterPublishInsert = func(i int) {
		if i == 0 {
			paused <- struct{}{}
			select {
			case <-resume:
			case <-pubCtx.Done():
			}
		}
	}
	pub := apGo(t, pubCancel, func() error {
		return s.Publish(pubCtx, apSection, counter, apNow(), apDocs("B", "b", "c"))
	})
	select {
	case <-paused:
	case err := <-pub:
		t.Fatalf("publish ended before its pause: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("publish never paused")
	}

	// The publisher holds the state row. The deleter commits: its deferred trigger waits on it.
	pubPID := int64(s.conn.PgConn().PID())
	dc, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dc.Release) // registered before the delete worker, so it runs after the worker exits
	var delPID int32
	if err := dc.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&delPID); err != nil {
		t.Fatal(err)
	}
	delCtx, delCancel := context.WithCancel(e.ctx)
	del := apGo(t, delCancel, func() error {
		_, err := dc.Exec(delCtx, `DELETE FROM repos WHERE id = $1`, repos[0])
		return err
	})
	e.waitLockWait(t, int64(delPID), pubPID, "the delete commit")
	select {
	case derr := <-del:
		t.Fatalf("the delete commit finished while the publisher held the state row: %v", derr)
	default:
	}
	resume <- struct{}{}
	if err := apWait(t, pub, "publish"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := apWait(t, del, "delete"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := e.docCount(t); n != 0 {
		t.Fatalf("%d docs left behind by the publisher that committed while the delete waited", n)
	}
	if got := e.counter(t); got != counter+1 {
		t.Fatalf("counter = %d, want %d", got, counter+1)
	}
}

// Mutation it must catch: a publisher that takes the state row with SELECT ... FOR UPDATE (or no
// lock) instead of the guarded UPDATE. The row version would not change, so a REPEATABLE READ
// deleter would commit and leave the published set behind.
func TestAnalyticsPrecomputeRepeatableReadInterleaveLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 1)

	d, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Rollback(context.Background()) }()
	if _, err := d.Exec(e.ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(e.ctx, `DELETE FROM repos WHERE id = $1`, repos[0]); err != nil {
		t.Fatal(err)
	}
	e.publish(t, apNow(), apDocs("A", "a", "b"))

	err = d.Commit(e.ctx)
	if apSQLState(err) != "40001" {
		t.Fatalf("deleter COMMIT = %v, want SQLSTATE 40001", err)
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM repos WHERE id = $1`, repos[0]).Scan(&n); err != nil || n != 1 {
		t.Fatalf("repo count = %d (%v), want the repo still present", n, err)
	}
	if got := e.docCount(t); got != 2 {
		t.Fatalf("docs = %d, want the published set intact", got)
	}
}

// Mutation it must catch: make the row triggers non-deferred (plain AFTER DELETE FOR EACH ROW):
// the first delete then holds the state row while waiting on a source row and the cycle closes.
func TestAnalyticsPrecomputeNoDeadlockLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 2)
	r1, r2 := repos[0], repos[1]
	e.publish(t, apNow(), apDocs("A", "a"))

	// The rollbacks are cleanups registered before the workers below, so they run after the
	// workers have been cancelled and joined (a transaction is used by one goroutine at a time).
	a, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Rollback(context.Background()) })
	b, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Rollback(context.Background()) })

	var errs []error
	var mu sync.Mutex
	note := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	var aPID, bPID int32
	if err := a.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&aPID); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&bPID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(e.ctx, `DELETE FROM repos WHERE id = $1`, r1); err != nil {
		t.Fatalf("A delete r1: %v", err)
	}
	bCtx, bCancel := context.WithCancel(e.ctx)
	bDel := apGo(t, bCancel, func() error { _, err := b.Exec(bCtx, `DELETE FROM repos WHERE id = $1`, r2); return err })
	// B's delete takes only the r2 row lock (its trigger is deferred), so it returns on its own.
	bDelErr := apWait(t, bDel, "B delete r2")
	aCtx, aCancel := context.WithCancel(e.ctx)
	aDel := apGo(t, aCancel, func() error { _, err := a.Exec(aCtx, `DELETE FROM repos WHERE id = $1`, r2); return err })
	// Barrier: A is waiting on B's r2 row lock before B commits.
	e.waitLockWait(t, int64(aPID), int64(bPID), "A delete r2")
	// B's delete must have returned before B's commit starts (a transaction is used by one
	// goroutine at a time). Without the deferral it is stuck here until the deadlock resolves.
	record := func(name string, err error) {
		if err != nil {
			note(err)
			t.Errorf("%s: %v (SQLSTATE %s)", name, err, apSQLState(err))
		}
	}
	record("B delete r2", bDelErr)
	bCommitCtx, bCommitCancel := context.WithCancel(e.ctx)
	bCommit := apGo(t, bCommitCancel, func() error { return b.Commit(bCommitCtx) })
	record("B commit", apWait(t, bCommit, "B commit"))
	record("A delete r2", apWait(t, aDel, "A delete r2"))
	if err := a.Commit(e.ctx); err != nil {
		t.Errorf("A commit: %v (SQLSTATE %s)", err, apSQLState(err))
	}
	for _, err := range errs {
		if apSQLState(err) == "40P01" {
			t.Fatalf("deadlock detected: %v", err)
		}
	}
}

// Mutation it must catch: Publish that does not compare the counter the build read. It does not
// interleave a delete between a build's counter read and its document reads, so it does not prove
// the counter and the documents share one snapshot. Two sections, one delete
// each: A's snapshot is open when the delete commits (refused, nothing stored); B's build starts
// after the delete and derives its document from ids read inside its own snapshot (published at the
// new counter, without the deleted id).
func TestAnalyticsPrecomputeBuildRaceLiveDB(t *testing.T) {
	const secA, secB = "ap-race-a", "ap-race-b"
	for _, kind := range []string{"repo", "user"} {
		t.Run(kind+" delete", func(t *testing.T) {
			e := apOpenEnv(t)
			user, _, repos := e.seedRepos(t, 2)
			e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a", "b"))

			// ids the section B document is built from, read inside B's snapshot.
			idsQuery, idsArg, deleteStmt, deleteArg := `SELECT coalesce(string_agg(id::text, ',' ORDER BY id), '') FROM repos WHERE id = ANY($1)`, any(repos), `DELETE FROM repos WHERE id = $1`, any(repos[0])
			if kind == "user" {
				idsQuery, idsArg, deleteStmt, deleteArg = `SELECT coalesce(string_agg(id::text, ',' ORDER BY id), '') FROM users WHERE id = ANY($1)`, any([]uuid.UUID{user}), `DELETE FROM users WHERE id = $1`, any(user)
			}

			s := e.open(t)
			var built int64
			err := s.RunBuild(e.ctx, func(ctx context.Context, snap *AnalyticsSnapshot, c int64) error {
				built = c
				// A delete commits from another connection while A's build snapshot is open.
				_, derr := e.pool.Exec(ctx, deleteStmt, deleteArg)
				return derr
			})
			if err != nil {
				t.Fatalf("RunBuild A: %v", err)
			}
			err = s.Publish(e.ctx, secA, built, apNow(), apDocs("B", "x", "y"))
			if !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
				t.Fatalf("Publish A = %v, want ErrAnalyticsPrecomputedInvalidated", err)
			}
			if n := e.docCount(t); n != 0 {
				t.Fatalf("%d docs after a refused publish, want 0", n)
			}
			if got := e.counter(t); got != built+1 {
				t.Fatalf("counter = %d, want %d", got, built+1)
			}

			// Section B builds after the delete committed.
			var builtB int64
			var ids string
			err = s.RunBuild(e.ctx, func(ctx context.Context, snap *AnalyticsSnapshot, c int64) error {
				builtB = c
				return snap.tx.QueryRow(ctx, idsQuery, idsArg).Scan(&ids)
			})
			if err != nil {
				t.Fatalf("RunBuild B: %v", err)
			}
			if builtB != built+1 {
				t.Fatalf("B read counter %d, want %d", builtB, built+1)
			}
			if err := s.Publish(e.ctx, secB, builtB, apNow(), []AnalyticsPrecomputedDoc{{Key: "ids", Document: []byte(ids)}}); err != nil {
				t.Fatalf("Publish B: %v", err)
			}
			rows, err := e.q.ListAnalyticsPrecomputedDocs(e.ctx, secB)
			if err != nil || len(rows) != 1 || rows[0].Invalidation != builtB {
				t.Fatalf("B set = %+v (%v), want one document published at counter %d", rows, err, builtB)
			}
			deleted := repos[0].String()
			if kind == "user" {
				deleted = user.String()
			}
			if strings.Contains(string(rows[0].Document), deleted) {
				t.Fatalf("B document %q still lists the deleted id %s", rows[0].Document, deleted)
			}
			if kind == "repo" && string(rows[0].Document) != repos[1].String() {
				t.Fatalf("B document = %q, want exactly the surviving repo %s", rows[0].Document, repos[1])
			}
			if n, err := e.q.ListAnalyticsPrecomputedDocs(e.ctx, secA); err != nil || len(n) != 0 {
				t.Fatalf("section A holds %d docs (%v), want none", len(n), err)
			}
			e.closeOK(t, s)
		})
	}
}

// Mutation it must catch: unlocking or closing nothing on an early exit, or a second opener that
// does not use pg_try_advisory_lock (it would block or report acquired).
func TestAnalyticsPrecomputeTryLockAndEarlyExitsLiveDB(t *testing.T) {
	e := apOpenEnv(t)

	t.Run("second opener is refused until the first closes", func(t *testing.T) {
		first := e.open(t)
		s2, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
		if s2 != nil || ok || err != nil {
			t.Fatalf("second open = (%v, %v, %v), want (nil, false, nil)", s2, ok, err)
		}
		e.closeOK(t, first)
		if unlocked, err := first.Close(e.ctx); unlocked || err != nil {
			t.Fatalf("second Close = (%v, %v), want (false, nil)", unlocked, err)
		}
		e.closeOK(t, e.acquire(t, 5*time.Second))
	})
	t.Run("skip without a transaction", func(t *testing.T) {
		e.closeOK(t, e.acquire(t, 5*time.Second))
	})
	t.Run("build fn error", func(t *testing.T) {
		s := e.open(t)
		boom := errors.New("boom")
		if err := s.RunBuild(e.ctx, func(context.Context, *AnalyticsSnapshot, int64) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("RunBuild = %v, want boom", err)
		}
		if !s.Idle() {
			t.Fatal("session must be idle after an fn error")
		}
		e.closeOK(t, s)
	})
	t.Run("publish error keeps the previous set", func(t *testing.T) {
		at := apNow()
		setA := apDocs("A", "a", "b")
		counter := e.publish(t, at, setA)
		s := e.open(t)
		dup := []AnalyticsPrecomputedDoc{{Key: "x", Document: []byte("1")}, {Key: "x", Document: []byte("2")}}
		err := s.Publish(e.ctx, apSection, counter, apNow(), dup)
		if err == nil || errors.Is(err, ErrAnalyticsPrecomputePublishUnresolved) || errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("Publish = %v, want a plain pre-commit error", err)
		}
		e.assertSet(t, "after failed publish", at, setA)
		e.closeOK(t, s)
	})
	t.Run("invalidated publish", func(t *testing.T) {
		s := e.open(t)
		if err := s.Publish(e.ctx, apSection, e.counter(t)+7, apNow(), apDocs("B", "x")); !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("Publish = %v", err)
		}
		e.closeOK(t, s)
	})
	t.Run("context cancelled during the build", func(t *testing.T) {
		// Opened directly, not through e.open: this subtest is the single owner of the session's
		// cleanup, so no unconditional Cleanup can race a RunBuild that outlives the join.
		s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
		if err != nil || !ok {
			t.Fatalf("OpenAnalyticsPrecomputeSession = (%v, %v), want acquired", ok, err)
		}
		pid := s.conn.PgConn().PID()
		ctx, cancel := context.WithCancel(e.ctx)
		finished := make(chan struct{})
		var buildErr error
		go func() {
			defer close(finished)
			buildErr = s.RunBuild(ctx, func(ctx context.Context, snap *AnalyticsSnapshot, _ int64) error {
				_, err := snap.tx.Exec(ctx, `SELECT pg_sleep(30)`)
				return err
			})
		}()
		join := func() bool {
			select {
			case <-finished:
				return true
			case <-time.After(10 * time.Second):
				return false
			}
		}
		// Whatever happens below, cancel and join the build before the session closes.
		defer func() {
			cancel()
			if !join() {
				t.Error("build goroutine did not finish; leaving the session open (deliberate leak) to avoid concurrent use of it")
				return
			}
			_, _ = s.Close(e.ctx)
			e.closeOK(t, e.acquire(t, 5*time.Second))
		}()

		// Cancel only once the server is really executing the sleep, so the error comes from the
		// cancellation of that statement rather than from a build that never started.
		deadline := time.Now().Add(10 * time.Second)
		for {
			var state, query string
			pollCtx, pollCancel := context.WithTimeout(e.ctx, 2*time.Second)
			err := e.pool.QueryRow(pollCtx, `SELECT coalesce(state, ''), coalesce(query, '') FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&state, &query)
			pollCancel()
			if err == nil && state == "active" && strings.Contains(query, "pg_sleep") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the build never reached pg_sleep on backend %d (state=%q query=%q err=%v)", pid, state, query, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		if !join() {
			t.Fatal("RunBuild did not return within 10s of cancellation")
		}
		t.Logf("observed RunBuild error after cancellation: %v", buildErr)
		// Relies on pgx's default DeadlineContextWatcherHandler (socket deadline, surfacing context.Canceled); a CancelRequest handler would surface SQLSTATE 57014 and change RunBuild's error contract.
		if !errors.Is(buildErr, context.Canceled) {
			t.Fatalf("RunBuild error = %v, want context.Canceled", buildErr)
		}
	})
	t.Run("fault after the try lock", func(t *testing.T) {
		boom := errors.New("injected")
		analyticsPrecomputeAfterTryLock = func() error { return boom }
		s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
		analyticsPrecomputeAfterTryLock = nil
		if s != nil || ok || !errors.Is(err, boom) {
			t.Fatalf("open = (%v, %v, %v), want the injected error", s, ok, err)
		}
		e.closeOK(t, e.acquire(t, 5*time.Second))
	})
	t.Run("rollback fault", func(t *testing.T) {
		s := e.open(t)
		counter := e.counter(t)
		boom := errors.New("rollback boom")
		s.hooks.rollbackFault = func() error { return boom }
		if err := s.RunBuild(e.ctx, func(context.Context, *AnalyticsSnapshot, int64) error { return nil }); !errors.Is(err, boom) {
			t.Fatalf("RunBuild = %v, want the rollback error returned", err)
		}
		if s.Idle() {
			t.Fatal("session must be broken after a failed rollback")
		}
		before := e.docCount(t)
		if err := s.Publish(e.ctx, apSection, counter, apNow(), apDocs("B", "x")); err == nil {
			t.Fatal("Publish on a broken session succeeded")
		}
		if e.docCount(t) != before {
			t.Fatal("a broken session published")
		}
		if unlocked, _ := s.Close(e.ctx); unlocked {
			t.Fatal("a broken session must not claim a proven unlock")
		}
		e.closeOK(t, e.acquire(t, 5*time.Second))
	})
}

// Mutation it must catch: TCP settings folded into the required statement (a refusal would then
// fail the open), or a failure of them that is treated as fatal. The hook must have run, else the
// test would not be exercising the failing TCP statement at all.
func TestAnalyticsPrecomputeTCPSettingsBestEffortLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	calls := 0
	analyticsPrecomputeTCPSettingsFault = func() error { calls++; return errors.New("injected tcp failure") }
	s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
	analyticsPrecomputeTCPSettingsFault = nil
	if err != nil || !ok {
		t.Fatalf("open with a failing TCP statement = (%v, %v), want acquired", ok, err)
	}
	t.Cleanup(func() { _, _ = s.Close(context.Background()) })
	if calls != 1 {
		t.Fatalf("the TCP settings fault hook ran %d times, want 1", calls)
	}
	var got string
	if err := s.conn.QueryRow(e.ctx, "SHOW idle_session_timeout").Scan(&got); err != nil || got != "1min" {
		t.Fatalf("required settings: idle_session_timeout = %q (%v)", got, err)
	}
	if s2, ok2, err2 := OpenAnalyticsPrecomputeSession(e.ctx, e.pool); s2 != nil || ok2 || err2 != nil {
		t.Fatalf("second open = (%v, %v, %v): the first session must hold the lock", s2, ok2, err2)
	}
	e.closeOK(t, s)
}

// Mutation it must catch: Close that unlocks (or gives up) without ending an open transaction, as
// after a panic in a RunBuild fn.
func TestAnalyticsPrecomputeCloseRollsBackOpenTxLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	s := e.open(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("fn did not panic")
			}
		}()
		_ = s.RunBuild(e.ctx, func(context.Context, *AnalyticsSnapshot, int64) error { panic("boom") })
	}()
	if s.Idle() {
		t.Fatal("session must still hold the open build transaction after the panic")
	}
	e.closeOK(t, s)
	e.closeOK(t, e.acquire(t, 5*time.Second))
}

// Mutation it must catch: session settings that are not applied (no client_connection_check_interval
// or idle timeouts), so a lost client leaves the lock held, or a lock that outlives its connection.
func TestAnalyticsPrecomputeProcessLossLiveDB(t *testing.T) {
	e := apOpenEnv(t)

	t.Run("session settings", func(t *testing.T) {
		s := e.open(t)
		for name, want := range map[string]string{
			"statement_timeout":                   "10min",
			"lock_timeout":                        "10s",
			"idle_session_timeout":                "1min",
			"idle_in_transaction_session_timeout": "1min",
			"client_connection_check_interval":    "1s",
			"tcp_keepalives_idle":                 "30",
			"tcp_keepalives_interval":             "10",
			"tcp_keepalives_count":                "3",
			"tcp_user_timeout":                    "60000",
		} {
			var got string
			if err := s.conn.QueryRow(e.ctx, "SHOW "+name).Scan(&got); err != nil || got != want {
				t.Errorf("SHOW %s = %q (%v), want %q", name, got, err, want)
			}
		}
		e.closeOK(t, s)
	})
	killSocket := func(s *AnalyticsPrecomputeSession) { _ = s.conn.PgConn().Conn().Close() }

	t.Run("idle in transaction", func(t *testing.T) {
		at := apNow()
		setA := apDocs("A", "a", "b")
		e.publish(t, at, setA)
		s := e.open(t)
		_ = s.RunBuild(e.ctx, func(context.Context, *AnalyticsSnapshot, int64) error {
			killSocket(s)
			return nil
		})
		_, _ = s.Close(e.ctx)
		e.closeOK(t, e.acquire(t, 5*time.Second))
		e.assertSet(t, "after loss", at, setA)
	})
	t.Run("during a paused publish", func(t *testing.T) {
		at := apNow()
		setA := apDocs("A", "a", "b")
		counter := e.publish(t, at, setA)
		s := e.open(t)
		s.hooks.afterPublishDelete = func() { killSocket(s) }
		err := s.Publish(e.ctx, apSection, counter, apNow(), apDocs("B", "c"))
		if err == nil {
			t.Fatal("Publish succeeded on a killed connection")
		}
		_, _ = s.Close(e.ctx)
		e.closeOK(t, e.acquire(t, 5*time.Second))
		e.assertSet(t, "after loss", at, setA)
	})
	t.Run("while a statement is active", func(t *testing.T) {
		at := apNow()
		setA := apDocs("A", "a", "b")
		e.publish(t, at, setA)
		s := e.open(t)
		faulted := false
		err := s.RunBuild(e.ctx, func(ctx context.Context, snap *AnalyticsSnapshot, _ int64) error {
			// Capture the socket now: Close clears s.conn, and the callback must never read it.
			raw := s.conn.PgConn().Conn()
			ran := make(chan struct{})
			timer := time.AfterFunc(200*time.Millisecond, func() {
				defer close(ran)
				_ = raw.Close()
			})
			_, err := snap.tx.Exec(ctx, `SELECT pg_sleep(30)`)
			if !timer.Stop() {
				<-ran // the fault fired: wait for its callback before the session is closed
				faulted = true
			}
			return err
		})
		if !faulted {
			t.Fatalf("the statement ended (%v) before the injected socket fault ran", err)
		}
		if err == nil {
			t.Fatal("RunBuild succeeded on a killed connection")
		}
		_, _ = s.Close(e.ctx)
		e.closeOK(t, e.acquire(t, 5*time.Second))
		e.assertSet(t, "after loss", at, setA)
	})
	t.Run("after commit before unlock", func(t *testing.T) {
		counter := e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a", "b"))
		s := e.open(t)
		atB := apNow()
		setB := apDocs("B", "c", "d")
		s.hooks.afterPublishCommit = func() error { killSocket(s); return nil }
		if err := s.Publish(e.ctx, apSection, counter, atB, setB); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if unlocked, _ := s.Close(e.ctx); unlocked {
			t.Fatal("Close claimed a proven unlock on a killed connection")
		}
		e.closeOK(t, e.acquire(t, 5*time.Second))
		e.assertSet(t, "after commit", atB, setB)
	})
	t.Run("lost commit acknowledgement is unresolved", func(t *testing.T) {
		counter := e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a"))
		s := e.open(t)
		atB := apNow()
		setB := apDocs("B", "c")
		s.hooks.afterPublishCommit = func() error { return errors.New("ack lost") }
		err := s.Publish(e.ctx, apSection, counter, atB, setB)
		if !errors.Is(err, ErrAnalyticsPrecomputePublishUnresolved) {
			t.Fatalf("Publish = %v, want ErrAnalyticsPrecomputePublishUnresolved", err)
		}
		if s.Idle() {
			t.Fatal("session must be closed after an unresolved publish")
		}
		e.assertSet(t, "the commit did happen", atB, setB)
		_, _ = s.Close(e.ctx)
		e.closeOK(t, e.acquire(t, 5*time.Second))
	})
}

// Mutation it must catch: a missing state row that is tolerated (the trigger's IF NOT FOUND raise
// removed, or Publish and RunBuild treating no row as counter zero).
func TestAnalyticsPrecomputeMissingStateRowLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	_, _, repos := e.seedRepos(t, 2)

	// The trigger raises, so a delete cannot commit without bumping the counter.
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(e.ctx, `DELETE FROM analytics_precomputed_state`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `DELETE FROM repos WHERE id = $1`, repos[0]); err != nil {
		t.Fatalf("deferred trigger must not fire before commit: %v", err)
	}
	if err := tx.Commit(e.ctx); err == nil {
		t.Fatal("COMMIT succeeded without a state row")
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM analytics_precomputed_state) * 10 + (SELECT count(*) FROM repos WHERE id = $1)`, repos[0]).Scan(&n); err != nil || n != 11 {
		t.Fatalf("state rows and repo = %d (%v), want both still present (11)", n, err)
	}

	// Committed absence: every state consumer errors. The row is restored with its values.
	var inval, pubs int64
	var fails int32
	var lastFail pgtype.Timestamptz
	if err := e.pool.QueryRow(e.ctx, `SELECT invalidation, publications, failure_count, last_failure_at FROM analytics_precomputed_state WHERE id`).Scan(&inval, &pubs, &fails, &lastFail); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM analytics_precomputed_state`)
		_, err := e.pool.Exec(context.Background(),
			`INSERT INTO analytics_precomputed_state (invalidation, publications, failure_count, last_failure_at) VALUES ($1, $2, $3, $4)`, inval, pubs, fails, lastFail)
		if err != nil {
			t.Errorf("restoring the state row: %v", err)
		}
	})
	raExec(e.ctx, t, e.pool, `DELETE FROM analytics_precomputed_state`)

	s := e.open(t)
	if err := s.RunBuild(e.ctx, func(context.Context, *AnalyticsSnapshot, int64) error { return nil }); err == nil {
		t.Fatal("RunBuild succeeded without a state row")
	}
	if !s.Idle() {
		t.Fatal("session must stay usable after the build error")
	}
	if err := s.Publish(e.ctx, apSection, 0, apNow(), apDocs("B", "x")); err == nil || errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
		t.Fatalf("Publish = %v, want a missing-row error", err)
	}
	if e.docCount(t) != 0 {
		t.Fatal("published without a state row")
	}
	zero, five := int64(0), int64(5)
	for name, rev := range map[string]*int64{"unfenced": nil, "revision 0": &zero, "nonzero revision": &five} {
		if rec, err := RecordAnalyticsPrecomputeFailure(e.ctx, e.pool, apSection, apNow(), rev); err == nil || rec {
			t.Fatalf("RecordAnalyticsPrecomputeFailure (%s) without a state row = (%v, %v), want an error", name, rec, err)
		}
	}
	e.closeOK(t, s)
}

// Mutation it must catch: GetAnalyticsPrecomputedDoc ignoring the variant key (or the section).
func TestAnalyticsPrecomputeKeyedReadLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	at := apNow()
	docs := []AnalyticsPrecomputedDoc{
		{Key: "k1", Document: []byte(`{"a":1}`)},
		{Key: "k2", Document: []byte{0x00, 0xff, 0x7f, 0x0a}},
		{Key: "k3", Document: []byte(`{"c":"three"}`)},
	}
	e.publish(t, at, docs)
	for _, d := range docs {
		row, err := e.q.GetAnalyticsPrecomputedDoc(e.ctx, GetAnalyticsPrecomputedDocParams{Section: apSection, VariantKey: d.Key})
		if err != nil || !bytes.Equal(row.Document, d.Document) || !row.GeneratedAt.Time.Equal(at) {
			t.Fatalf("Get %s = (%q, %v, %v), want exactly %q", d.Key, row.Document, row.GeneratedAt.Time, err, d.Document)
		}
	}
	if _, err := e.q.GetAnalyticsPrecomputedDoc(e.ctx, GetAnalyticsPrecomputedDocParams{Section: "other", VariantKey: "k1"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("Get in another section = %v, want no rows", err)
	}
	e.assertSet(t, "list", at, docs)
}

// Mutation it must catch: Publish that does not reset its section's failure status, or a status read
// that ignores the requested keys.
func TestAnalyticsPrecomputeStatusLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	at := apNow().Add(-time.Minute)
	e.publish(t, at, apDocs("A", "a", "b", "c"))

	failAt := apNow()
	e.recordFailure(t, apSection, failAt, nil)
	e.recordFailure(t, apSection, failAt, nil)
	st, err := e.q.AnalyticsPrecomputeStatus(e.ctx, AnalyticsPrecomputeStatusParams{Section: apSection, Keys: []string{"a", "c", "missing"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Present != 2 || !st.OldestGeneratedAt.Time.Equal(at) || st.FailureCount != 2 || !st.LastFailureAt.Valid || !st.LastFailureAt.Time.Equal(failAt) {
		t.Fatalf("status = %+v, want 2 present at %v and the failures recorded at %v", st, at, failAt)
	}
	e.publish(t, apNow(), apDocs("B", "a"))
	st, err = e.q.AnalyticsPrecomputeStatus(e.ctx, AnalyticsPrecomputeStatusParams{Section: apSection, Keys: []string{"a", "b"}})
	if err != nil || st.Present != 1 || st.FailureCount != 0 || st.LastFailureAt.Valid {
		t.Fatalf("status after publish = %+v (%v), want 1 present and the failures cleared", st, err)
	}
}

// Mutation it must catch: ReadAnalyticsPrecomputeStatus or the session's Status ignoring the keys or
// the section.
func TestAnalyticsPrecomputeStatusHelpersLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	at := apNow().Add(-time.Minute)
	e.publish(t, at, apDocs("A", "a", "b"))
	failAt := apNow()
	e.recordFailure(t, apSection, failAt, nil)
	want := AnalyticsPrecomputeState{Present: 1, OldestGeneratedAt: at, FailureCount: 1, LastFailureAt: failAt}
	got, err := ReadAnalyticsPrecomputeStatus(e.ctx, e.pool, apSection, []string{"a", "zzz"})
	if err != nil || got.Present != want.Present || !got.OldestGeneratedAt.Equal(at) || got.FailureCount != 1 || !got.LastFailureAt.Equal(failAt) {
		t.Fatalf("pool status = %+v (%v), want %+v", got, err, want)
	}
	s, ok, err := OpenAnalyticsPrecomputeSession(e.ctx, e.pool)
	if err != nil || !ok {
		t.Fatalf("open = (%v, %v)", ok, err)
	}
	defer func() { _, _ = s.Close(e.ctx) }()
	got, err = s.Status(e.ctx, apSection, []string{"none"})
	if err != nil || got.Present != 0 || !got.OldestGeneratedAt.IsZero() || got.FailureCount != 1 {
		t.Fatalf("session status = %+v (%v), want no keys present and the section's failure count", got, err)
	}
}

// Issue #4837: failure state is per section (migration 00565).

func (e apEnv) sectionStatus(t *testing.T, section string, keys ...string) AnalyticsPrecomputeState {
	t.Helper()
	st, err := ReadAnalyticsPrecomputeStatus(e.ctx, e.pool, section, keys)
	if err != nil {
		t.Fatalf("status of %s: %v", section, err)
	}
	return st
}

// failureRow reads the raw section row (count and revision 0 when there is none).
func (e apEnv) failureRow(t *testing.T, section string) (count int32, revision int64, exists bool) {
	t.Helper()
	err := e.pool.QueryRow(e.ctx, `SELECT failure_count, publish_revision FROM analytics_precomputed_section_state WHERE section = $1`, section).Scan(&count, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false
	}
	if err != nil {
		t.Fatalf("read failure row: %v", err)
	}
	return count, revision, true
}

// recordFailure records one failure through the exported function on the pool and requires no error.
func (e apEnv) recordFailure(t *testing.T, section string, at time.Time, rev *int64) bool {
	t.Helper()
	rec, err := RecordAnalyticsPrecomputeFailure(e.ctx, e.pool, section, at, rev)
	if err != nil {
		t.Fatalf("RecordAnalyticsPrecomputeFailure: %v", err)
	}
	return rec
}

// seedRevision inserts a section row at publish_revision rev with no failures, independent of the
// publish code under test.
func (e apEnv) seedRevision(t *testing.T, section string, rev int64) {
	t.Helper()
	raExec(e.ctx, t, e.pool, `INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at, publish_revision) VALUES ($1, 0, NULL, $2)`, section, rev)
}

// publishSection is publish for an arbitrary section.
func (e apEnv) publishSection(t *testing.T, section string, at time.Time, docs []AnalyticsPrecomputedDoc) {
	t.Helper()
	s := e.open(t)
	var counter int64
	if err := s.RunBuild(e.ctx, func(_ context.Context, _ *AnalyticsSnapshot, c int64) error { counter = c; return nil }); err != nil {
		t.Fatalf("RunBuild: %v", err)
	}
	if err := s.Publish(e.ctx, section, counter, at, docs); err != nil {
		t.Fatalf("Publish %s: %v", section, err)
	}
	e.closeOK(t, s)
}

// pausedPublish publishes on s and stops at afterPublishRevision: the transaction then holds
// every lock of the publish and has not committed. Sending nil on release lets it commit; sending
// an error aborts it with that error. The cleanup releases (aborting) a publisher a failed test left
// paused. Register e.open (the session's own cleanup) before calling this.
func (e apEnv) pausedPublish(t *testing.T, s *AnalyticsPrecomputeSession, section string, counter int64, at time.Time, docs []AnalyticsPrecomputedDoc) (pub <-chan error, release chan<- error) {
	t.Helper()
	paused, rel := make(chan struct{}, 1), make(chan error, 1)
	pubCtx, pubCancel := context.WithCancel(e.ctx)
	s.hooks.afterPublishRevision = func() error {
		paused <- struct{}{}
		select {
		case err := <-rel:
			return err
		case <-pubCtx.Done():
			return pubCtx.Err()
		}
	}
	pub = apGo(t, pubCancel, func() error { return s.Publish(pubCtx, section, counter, at, docs) })
	select {
	case <-paused:
	case err := <-pub:
		t.Fatalf("publish ended before its pause: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("publish never paused")
	}
	return pub, rel
}

func (e apEnv) counterOf(t *testing.T, s *AnalyticsPrecomputeSession) int64 {
	t.Helper()
	var counter int64
	if err := s.RunBuild(e.ctx, func(_ context.Context, _ *AnalyticsSnapshot, c int64) error { counter = c; return nil }); err != nil {
		t.Fatalf("RunBuild: %v", err)
	}
	return counter
}

// waiterConn is a pool connection with a 20 second lock_timeout, for a statement that is expected
// to wait on another transaction (the wait must end by the test, not by a hang).
func (e apEnv) waiterConn(t *testing.T) (*pgxpool.Conn, int64) {
	t.Helper()
	c, err := e.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(e.ctx, `SET lock_timeout = '20s'`); err != nil {
		c.Release()
		t.Fatal(err)
	}
	var pid int32
	if err := c.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		c.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = c.Exec(context.Background(), `RESET lock_timeout`)
		c.Release()
	})
	return c, int64(pid)
}

// Mutation it must catch: failure state kept on the shared state row, or a publish that resets every
// section's failures: a failing section would then back off (or be cleared by) another section.
func TestAnalyticsPrecomputeSectionFailureIsolationLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	const secA, secB = "ap-iso-a", "ap-iso-b"
	atA, atB := apNow().Add(-time.Minute), apNow()
	e.recordFailure(t, secA, atA, nil)
	e.recordFailure(t, secA, atA.Add(time.Second), nil)
	if a, b := e.sectionStatus(t, secA, "k"), e.sectionStatus(t, secB, "k"); a.FailureCount != 2 || !a.LastFailureAt.Equal(atA.Add(time.Second)) || b.FailureCount != 0 || !b.LastFailureAt.IsZero() {
		t.Fatalf("A = %+v, B = %+v: want A with two failures and B untouched", a, b)
	}
	e.recordFailure(t, secB, atB, nil)
	e.publishSection(t, secA, apNow(), apDocs("A", "k"))
	if a, b := e.sectionStatus(t, secA, "k"), e.sectionStatus(t, secB, "k"); a.FailureCount != 0 || !a.LastFailureAt.IsZero() || a.Present != 1 || b.FailureCount != 1 || !b.LastFailureAt.Equal(atB) {
		t.Fatalf("after publishing A: A = %+v, B = %+v: want A cleared and B's failure kept", a, b)
	}
}

func TestAnalyticsPrecomputeLegacySpendBackoffLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	var oldFailures int32
	var oldLastFailure pgtype.Timestamptz
	if err := e.pool.QueryRow(e.ctx, `SELECT failure_count, last_failure_at FROM analytics_precomputed_state WHERE id`).Scan(&oldFailures, &oldLastFailure); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := e.pool.Exec(ctx, `UPDATE analytics_precomputed_state SET failure_count = $1, last_failure_at = $2 WHERE id`, oldFailures, oldLastFailure); err != nil {
			t.Errorf("restore legacy backoff: %v", err)
		}
	})

	at := apNow().Add(-time.Minute)
	raExec(e.ctx, t, e.pool, `UPDATE analytics_precomputed_state SET failure_count = 2, last_failure_at = $1 WHERE id`, at)
	publications, invalidation := e.publications(t), e.counter(t)
	assertState := func(section string, publications int64, failures int32, last time.Time) {
		t.Helper()
		var gotPublications, gotInvalidation int64
		var gotFailures int32
		var gotLast pgtype.Timestamptz
		if err := e.pool.QueryRow(e.ctx, `SELECT publications, invalidation, failure_count, last_failure_at FROM analytics_precomputed_state WHERE id`).Scan(&gotPublications, &gotInvalidation, &gotFailures, &gotLast); err != nil {
			t.Fatal(err)
		}
		if gotPublications != publications || gotInvalidation != invalidation ||
			gotFailures != failures || gotLast.Valid != !last.IsZero() || !gotLast.Time.Equal(last) {
			t.Fatalf("after publishing %s: publications=%d invalidation=%d legacy failures=(%d, %v), want (%d, %d, %d, %v)",
				section, gotPublications, gotInvalidation, gotFailures, gotLast, publications, invalidation, failures, last)
		}
	}

	e.publishSection(t, "flow", apNow(), apDocs("Flow", "k"))
	assertState("flow", publications+1, 2, at)
	e.publishSection(t, "spend", apNow(), apDocs("Spend", "k"))
	assertState("spend", publications+2, 0, time.Time{})
}

// Mutation it must catch: a publish whose revision upsert (which resets the failures) is a separate transaction (before or after
// the set swap). It does not test the status read's own atomicity (nothing commits during the read). While the publisher is paused
// after its last statement, a single-statement reader sees the old generation with the old count; after
// COMMIT, the new generation with no failure.
func TestAnalyticsPrecomputeFailureResetVisibilityLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	atOld, atNew := apNow().Add(-time.Hour), apNow()
	oldDocs, newDocs := apDocs("A", "a", "b"), apDocs("B", "a", "b", "c")
	counter := e.publish(t, atOld, oldDocs)
	failAt := apNow().Add(-time.Minute)
	for i := 0; i < 2; i++ {
		e.recordFailure(t, apSection, failAt, nil)
	}
	revBefore := e.sectionStatus(t, apSection, "a").PublishRevision

	s := e.open(t)
	pub, release := e.pausedPublish(t, s, apSection, counter, atNew, newDocs)
	// A separate connection: one statement, old generation and old count together.
	old := e.sectionStatus(t, apSection, "a", "b", "c")
	if old.Present != 2 || !old.OldestGeneratedAt.Equal(atOld) || old.FailureCount != 2 || !old.LastFailureAt.Equal(failAt) || old.PublishRevision != revBefore {
		t.Fatalf("status before COMMIT = %+v, want the old generation (2 present at %v) with the old count 2 and revision %d", old, atOld, revBefore)
	}
	release <- nil
	if err := apWait(t, pub, "publish"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if st := e.sectionStatus(t, apSection, "a", "b", "c"); st.Present != 3 || !st.OldestGeneratedAt.Equal(atNew) || st.FailureCount != 0 || !st.LastFailureAt.IsZero() || st.PublishRevision != revBefore+1 {
		t.Fatalf("status after COMMIT = %+v, want the new generation (3 present at %v), no failure and revision %d", st, atNew, revBefore+1)
	}
}

// Mutation it must catch: a revision upsert that runs outside the publish transaction (the writer then
// would not wait on the uncommitted upsert), or a failure record that deadlocks with a publisher.
// A concurrent RecordAnalyticsPrecomputeFailure for the section waits on the publisher's uncommitted
// upsert of the row; the barrier is pg_blocking_pids, not elapsed time.
func TestAnalyticsPrecomputeFailureRecordVsPublishLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name      string
		abort     bool
		wantCount int32
		wantRev   int64
	}{
		{"publish commits: unfenced writer counts on the advanced row", false, 1, 2},
		{"publish aborts: writer adds to the old row", true, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := apOpenEnv(t)
			counter := e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a"))
			e.recordFailure(t, apSection, apNow().Add(-time.Minute), nil)
			s := e.open(t)
			pub, release := e.pausedPublish(t, s, apSection, counter, apNow(), apDocs("B", "a"))
			pubPID := int64(s.conn.PgConn().PID())

			wc, wPID := e.waiterConn(t)
			writeAt := apNow()
			wctx, wcancel := context.WithCancel(e.ctx)
			wr := apGo(t, wcancel, func() error {
				_, err := RecordAnalyticsPrecomputeFailure(wctx, wc, apSection, writeAt, nil)
				return err
			})
			e.waitLockWait(t, wPID, pubPID, "the failure writer")
			select {
			case err := <-wr:
				t.Fatalf("the failure record finished while the publisher held the row: %v", err)
			default:
			}
			abortErr := errors.New("abort the publish")
			if tc.abort {
				release <- abortErr
			} else {
				release <- nil
			}
			perr := apWait(t, pub, "publish")
			if tc.abort != (perr != nil) || (tc.abort && !errors.Is(perr, abortErr)) {
				t.Fatalf("Publish = %v, abort = %v", perr, tc.abort)
			}
			if err := apWait(t, wr, "failure record"); err != nil {
				t.Fatalf("RecordAnalyticsPrecomputeFailure: %v (SQLSTATE %s)", err, apSQLState(err))
			}
			if n, rev, ok := e.failureRow(t, apSection); !ok || n != tc.wantCount || rev != tc.wantRev {
				t.Fatalf("failure row = (%d, rev %d, %v), want count %d at revision %d", n, rev, ok, tc.wantCount, tc.wantRev)
			}
		})
	}
}

// Mutation it must catch: a publish that upserts the section row (resetting its failures) before the guard or in a separate
// transaction: after an abort at the last statement the old set AND the old failure row must remain.
func TestAnalyticsPrecomputeAbortAfterFailureResetLiveDB(t *testing.T) {
	e := apOpenEnv(t)
	at := apNow().Add(-time.Hour)
	oldDocs := apDocs("A", "a", "b")
	counter := e.publish(t, at, oldDocs)
	failAt := apNow().Add(-time.Minute)
	e.recordFailure(t, apSection, failAt, nil)
	_, revBefore, _ := e.failureRow(t, apSection)
	s := e.open(t)
	boom := errors.New("abort before COMMIT")
	s.hooks.afterPublishRevision = func() error { return boom }
	if err := s.Publish(e.ctx, apSection, counter, apNow(), apDocs("B", "x")); !errors.Is(err, boom) {
		t.Fatalf("Publish = %v, want the hook error", err)
	}
	if !s.Idle() {
		t.Fatal("session must be idle after a rolled-back publish")
	}
	e.assertSet(t, "after the aborted publish", at, oldDocs)
	if n, rev, ok := e.failureRow(t, apSection); !ok || n != 1 || rev != revBefore {
		t.Fatalf("failure row = (%d, rev %d, %v), want the old row (count 1, revision %d)", n, rev, ok, revBefore)
	}
	e.closeOK(t, s)
}

// Mutation it must catch: a publish that depends on client cleanup (rollback, Close, unlock) for its
// outcome. The publisher goroutine is blocked in the hook after its socket was closed, so none of
// that runs; the server alone must end the transaction (before COMMIT) or have committed it (after).
func TestAnalyticsPrecomputeProcessLossAtPublishEndLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name        string
		afterCommit bool
	}{
		{"before COMMIT", false},
		{"after COMMIT", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := apOpenEnv(t)
			atOld, atNew := apNow().Add(-time.Hour), apNow()
			oldDocs, newDocs := apDocs("A", "a", "b"), apDocs("B", "c")
			counter := e.publish(t, atOld, oldDocs)
			e.recordFailure(t, apSection, apNow().Add(-time.Minute), nil)
			_, revBefore, _ := e.failureRow(t, apSection)
			s := e.open(t)
			pid := int64(s.conn.PgConn().PID())
			raw := s.conn.PgConn().Conn()
			var once sync.Once
			unblock := make(chan struct{})
			release := func() { once.Do(func() { close(unblock) }) }
			reached := make(chan struct{}, 1)
			hook := func() error {
				_ = raw.Close()
				reached <- struct{}{}
				<-unblock // no rollback, Close or unlock runs until the test ends
				return errors.New("released at test end")
			}
			if tc.afterCommit {
				s.hooks.afterPublishCommit = hook
			} else {
				s.hooks.afterPublishRevision = hook
			}
			pub := apGo(t, release, func() error { return s.Publish(e.ctx, apSection, counter, atNew, newDocs) })
			select {
			case <-reached:
			case err := <-pub:
				t.Fatalf("publish ended before the hook: %v", err)
			case <-time.After(15 * time.Second):
				t.Fatal("publish never reached the hook")
			}
			// Bounded wait until the server no longer has that backend.
			deadline := time.Now().Add(15 * time.Second)
			for {
				var n int
				if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("backend %d still present 15s after its socket closed", pid)
				}
				time.Sleep(50 * time.Millisecond)
			}
			if tc.afterCommit {
				e.assertSet(t, "post-COMMIT", atNew, newDocs)
				if n, rev, ok := e.failureRow(t, apSection); !ok || n != 0 || rev != revBefore+1 {
					t.Fatalf("section row after a committed publish = (%d, rev %d, %v), want count 0 at revision %d", n, rev, ok, revBefore+1)
				}
			} else {
				e.assertSet(t, "pre-COMMIT", atOld, oldDocs)
				if n, rev, ok := e.failureRow(t, apSection); !ok || n != 1 || rev != revBefore {
					t.Fatalf("section row = (%d, rev %d, %v), want the old row intact (count 1, revision %d)", n, rev, ok, revBefore)
				}
			}
			e.closeOK(t, e.acquire(t, 10*time.Second))
		})
	}
}

// Mutation it must catch: an observer called after the rollback, called for the rollback's own
// error, called for a refusal, or one phase reported as another.
func TestAnalyticsPrecomputePhaseObservationLiveDB(t *testing.T) {
	type event struct {
		kind  string // "observe" or "rollback"
		phase string
		err   error
	}
	newRecorder := func() (*[]event, func(string, error)) {
		var evs []event
		return &evs, func(phase string, err error) { evs = append(evs, event{"observe", phase, err}) }
	}
	noFn := func(t *testing.T) func(context.Context, *AnalyticsSnapshot, int64) error {
		return func(context.Context, *AnalyticsSnapshot, int64) error { t.Error("fn must not run"); return nil }
	}
	deadline := context.DeadlineExceeded

	t.Run("begin failure", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		ctx, cancel := context.WithCancel(e.ctx)
		cancel()
		err := s.RunBuildObserved(ctx, obs, noFn(t))
		if err == nil || len(*evs) != 1 || (*evs)[0].phase != AnalyticsBuildPhaseBegin || (*evs)[0].err == nil {
			t.Fatalf("err = %v, events = %+v, want exactly one observe(begin)", err, *evs)
		}
		if s.Idle() {
			t.Fatal("a failed begin must leave the session closed")
		}
	})
	t.Run("counter failure is observed before the rollback", func(t *testing.T) {
		e := apOpenEnv(t)
		var inval, pubs int64
		var fails int32
		var lastFail pgtype.Timestamptz
		if err := e.pool.QueryRow(e.ctx, `SELECT invalidation, publications, failure_count, last_failure_at FROM analytics_precomputed_state WHERE id`).Scan(&inval, &pubs, &fails, &lastFail); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM analytics_precomputed_state`)
			if _, err := e.pool.Exec(context.Background(),
				`INSERT INTO analytics_precomputed_state (invalidation, publications, failure_count, last_failure_at) VALUES ($1, $2, $3, $4)`, inval, pubs, fails, lastFail); err != nil {
				t.Errorf("restoring the state row: %v", err)
			}
		})
		raExec(e.ctx, t, e.pool, `DELETE FROM analytics_precomputed_state`)
		s := e.open(t)
		evs, obs := newRecorder()
		s.hooks.rollbackFault = func() error { *evs = append(*evs, event{kind: "rollback"}); return deadline }
		err := s.RunBuildObserved(e.ctx, obs, noFn(t))
		if err == nil || len(*evs) != 2 || (*evs)[0].kind != "observe" || (*evs)[0].phase != AnalyticsBuildPhaseCounter || (*evs)[0].err == nil || (*evs)[1].kind != "rollback" {
			t.Fatalf("err = %v, events = %+v, want observe(counter) then the rollback", err, *evs)
		}
		if !errors.Is(err, deadline) {
			t.Fatalf("err = %v, want the rollback error joined", err)
		}
	})
	t.Run("counter read deadline is observed before the rollback", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		// Another connection holds the state table exclusively, so the counter SELECT blocks until
		// the build context's deadline fires.
		lockConn, err := e.pool.Acquire(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lockConn.Release()
		ltx, err := lockConn.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		released := false
		release := func() {
			if !released {
				released = true
				_ = ltx.Rollback(context.Background())
			}
		}
		defer release()
		if _, err := ltx.Exec(e.ctx, `LOCK TABLE analytics_precomputed_state IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		evs, obs := newRecorder()
		s.hooks.rollbackFault = func() error { *evs = append(*evs, event{kind: "rollback"}); return deadline }
		bctx, cancel := context.WithTimeout(e.ctx, time.Second)
		defer cancel()
		started := time.Now()
		err = s.RunBuildObserved(bctx, obs, noFn(t))
		elapsed := time.Since(started)
		release()
		if elapsed < 800*time.Millisecond {
			t.Fatalf("RunBuildObserved returned after %v: the counter read was not blocked until the deadline", elapsed)
		}
		if len(*evs) != 2 || (*evs)[0].kind != "observe" || (*evs)[0].phase != AnalyticsBuildPhaseCounter || (*evs)[1].kind != "rollback" {
			t.Fatalf("err = %v, events = %+v, want observe(counter) then the rollback", err, *evs)
		}
		if oe := (*evs)[0].err; !errors.Is(oe, context.DeadlineExceeded) && !errors.Is(ClassifyAnalyticsErr(oe), ErrAnalyticsTimeout) {
			t.Fatalf("observed error %v is not deadline-caused", oe)
		}
	})
	t.Run("SET LOCAL failure with the transaction open is observed before the rollback", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		s.hooks.rollbackFault = func() error { *evs = append(*evs, event{kind: "rollback"}); return deadline }
		s.hooks.extraBuildSettings = []string{"SET LOCAL jit = 'not-a-bool'"}
		err := s.RunBuildObserved(e.ctx, obs, noFn(t))
		if err == nil || len(*evs) != 2 || (*evs)[0].kind != "observe" || (*evs)[0].phase != AnalyticsBuildPhaseBegin || apSQLState((*evs)[0].err) != "22023" || errors.Is((*evs)[0].err, deadline) || (*evs)[1].kind != "rollback" {
			t.Fatalf("err = %v, events = %+v, want observe(begin, the SET LOCAL error) then the rollback", err, *evs)
		}
		if !errors.Is(err, deadline) {
			t.Fatalf("err = %v, want the rollback error joined", err)
		}
	})
	t.Run("publish failure is observed before the rollback, with the primary error", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		counter := e.counterOf(t, s)
		s.hooks.rollbackFault = func() error { *evs = append(*evs, event{kind: "rollback"}); return deadline }
		err := s.PublishObserved(e.ctx, obs, apSection, counter+7, apNow(), apDocs("A", "a"))
		if len(*evs) != 2 || (*evs)[0].kind != "observe" || (*evs)[0].phase != AnalyticsPublishPhase || !errors.Is((*evs)[0].err, ErrAnalyticsPrecomputedInvalidated) || errors.Is((*evs)[0].err, deadline) || (*evs)[1].kind != "rollback" {
			t.Fatalf("err = %v, events = %+v, want observe(publish, invalidated) then the rollback", err, *evs)
		}
		if !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) || !errors.Is(err, deadline) {
			t.Fatalf("err = %v, want the invalidation joined with the rollback error", err)
		}
	})
	t.Run("fn error then rollback timeout observes only the fn error", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		s.hooks.rollbackFault = func() error { *evs = append(*evs, event{kind: "rollback"}); return deadline }
		boom := errors.New("fn failed")
		err := s.RunBuildObserved(e.ctx, obs, func(context.Context, *AnalyticsSnapshot, int64) error { return boom })
		if !errors.Is(err, boom) || !errors.Is(err, deadline) {
			t.Fatalf("err = %v, want both the fn error and the rollback error", err)
		}
		if len(*evs) != 2 || (*evs)[0].kind != "observe" || (*evs)[0].phase != AnalyticsBuildPhaseBuild || !errors.Is((*evs)[0].err, boom) || (*evs)[1].kind != "rollback" {
			t.Fatalf("events = %+v, want observe(build, boom) then the rollback, nothing for the rollback error", *evs)
		}
	})
	t.Run("fn success then rollback failure is not observed", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		s.hooks.rollbackFault = func() error { return deadline }
		err := s.RunBuildObserved(e.ctx, obs, func(context.Context, *AnalyticsSnapshot, int64) error { return nil })
		if !errors.Is(err, deadline) || len(*evs) != 0 {
			t.Fatalf("err = %v, events = %+v, want the rollback error and no observer call", err, *evs)
		}
	})
	t.Run("plain build error and success", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		boom := errors.New("fn failed")
		if err := s.RunBuildObserved(e.ctx, obs, func(context.Context, *AnalyticsSnapshot, int64) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if err := s.RunBuildObserved(e.ctx, obs, func(context.Context, *AnalyticsSnapshot, int64) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if len(*evs) != 1 || (*evs)[0].phase != AnalyticsBuildPhaseBuild {
			t.Fatalf("events = %+v, want only the failing build observed", *evs)
		}
		e.closeOK(t, s)
	})
	t.Run("refusals are not observed", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		e.closeOK(t, s)
		evs, obs := newRecorder()
		if err := s.RunBuildObserved(e.ctx, obs, noFn(t)); err == nil {
			t.Fatal("RunBuildObserved on a closed session succeeded")
		}
		if err := s.PublishObserved(e.ctx, obs, apSection, 0, apNow(), apDocs("A", "a")); err == nil {
			t.Fatal("PublishObserved on a closed session succeeded")
		}
		if len(*evs) != 0 {
			t.Fatalf("events = %+v, want none for refusals", *evs)
		}
	})
	t.Run("publish failures are observed at their source", func(t *testing.T) {
		e := apOpenEnv(t)
		s := e.open(t)
		evs, obs := newRecorder()
		counter := e.counterOf(t, s)
		if err := s.PublishObserved(e.ctx, obs, apSection, counter, apNow(), apDocs("A", "a")); err != nil || len(*evs) != 0 {
			t.Fatalf("successful publish = %v with events %+v, want none", err, *evs)
		}
		err := s.PublishObserved(e.ctx, obs, apSection, counter+7, apNow(), apDocs("A", "a"))
		if !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) || len(*evs) != 1 || (*evs)[0].phase != AnalyticsPublishPhase || !errors.Is((*evs)[0].err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("err = %v, events = %+v, want observe(publish, invalidated)", err, *evs)
		}
		*evs = nil
		dup := []AnalyticsPrecomputedDoc{{Key: "x", Document: []byte("1")}, {Key: "x", Document: []byte("2")}}
		err = s.PublishObserved(e.ctx, obs, apSection, counter, apNow(), dup)
		isDup := func(err error) bool {
			return apSQLState(err) == "23505" && !errors.Is(err, ErrAnalyticsPrecomputePublishUnresolved)
		}
		if !isDup(err) || len(*evs) != 1 || (*evs)[0].phase != AnalyticsPublishPhase || !isDup((*evs)[0].err) {
			t.Fatalf("err = %v, events = %+v, want one observe(publish) of the resolved 23505 insert error", err, *evs)
		}
		*evs = nil
		s.hooks.afterPublishCommit = func() error { return errors.New("ack lost") }
		err = s.PublishObserved(e.ctx, obs, apSection, counter, apNow(), apDocs("A", "a"))
		if !errors.Is(err, ErrAnalyticsPrecomputePublishUnresolved) || len(*evs) != 1 || (*evs)[0].phase != AnalyticsPublishPhase || !errors.Is((*evs)[0].err, ErrAnalyticsPrecomputePublishUnresolved) {
			t.Fatalf("err = %v, events = %+v, want observe(publish, unresolved)", err, *evs)
		}
	})
}

// Deletion ordering against a publish, with a pg_blocking_pids barrier wherever one side waits.
func TestAnalyticsPrecomputeDeleteOrderingLiveDB(t *testing.T) {
	deleteOf := func(kind string, user uuid.UUID, repos []uuid.UUID, i int) (string, any) {
		if kind == "user" {
			return `DELETE FROM users WHERE id = $1`, user
		}
		return `DELETE FROM repos WHERE id = $1`, repos[i]
	}

	t.Run("A: delete committed before Publish", func(t *testing.T) {
		e := apOpenEnv(t)
		_, _, repos := e.seedRepos(t, 1)
		e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a"))
		s := e.open(t)
		counter := e.counterOf(t, s)
		raExec(e.ctx, t, e.pool, `DELETE FROM repos WHERE id = $1`, repos[0])
		if err := s.Publish(e.ctx, apSection, counter, apNow(), apDocs("B", "x")); !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("Publish = %v, want ErrAnalyticsPrecomputedInvalidated", err)
		}
		if n := e.docCount(t); n != 0 {
			t.Fatalf("%d docs stored for the refused section", n)
		}
	})

	// The deleter holds the state row with an explicit SELECT ... FOR UPDATE before its DELETE and
	// COMMIT. Its COMMIT-time trigger would take that same row lock, and holding it earlier in the
	// transaction is the only way to keep a READ COMMITTED deleter in the "holds the state row, has not
	// committed" window deterministically. The guarded UPDATE of Publish then waits on it.
	t.Run("A: guard waits on the deleter's state row lock, then is refused", func(t *testing.T) {
		e := apOpenEnv(t)
		_, _, repos := e.seedRepos(t, 1)
		e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a"))
		s := e.open(t)
		counter := e.counterOf(t, s)

		d, err := e.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Rollback(context.Background()) })
		var delPID int32
		if err := d.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&delPID); err != nil {
			t.Fatal(err)
		}
		raTxExec := func(q string, args ...any) {
			t.Helper()
			if _, err := d.Exec(e.ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		raTxExec(`SELECT 1 FROM analytics_precomputed_state WHERE id FOR UPDATE`)
		raTxExec(`DELETE FROM repos WHERE id = $1`, repos[0])

		pubCtx, pubCancel := context.WithCancel(e.ctx)
		pub := apGo(t, pubCancel, func() error {
			if _, err := s.conn.Exec(pubCtx, `SET lock_timeout = '20s'`); err != nil {
				return err
			}
			return s.Publish(pubCtx, apSection, counter, apNow(), apDocs("B", "x"))
		})
		e.waitLockWait(t, int64(s.conn.PgConn().PID()), int64(delPID), "the publisher's guard")
		if err := d.Commit(e.ctx); err != nil {
			t.Fatalf("deleter COMMIT: %v", err)
		}
		if err := apWait(t, pub, "publish"); !errors.Is(err, ErrAnalyticsPrecomputedInvalidated) {
			t.Fatalf("Publish = %v, want ErrAnalyticsPrecomputedInvalidated", err)
		}
		if n := e.docCount(t); n != 0 {
			t.Fatalf("%d docs stored for the refused section", n)
		}
	})

	type level struct {
		name    string
		iso     pgx.TxIsoLevel
		wantErr bool
	}
	for _, kind := range []string{"repo", "user"} {
		for _, lv := range []level{
			{"READ COMMITTED", pgx.ReadCommitted, false},
			{"REPEATABLE READ", pgx.RepeatableRead, true},
			{"SERIALIZABLE", pgx.Serializable, true},
		} {
			t.Run("B: "+kind+" delete committing behind a paused publish, "+lv.name, func(t *testing.T) {
				e := apOpenEnv(t)
				user, _, repos := e.seedRepos(t, 2)
				e.publish(t, apNow().Add(-time.Hour), apDocs("A", "a"))
				s := e.open(t)
				counter := e.counterOf(t, s)
				newDocs := apDocs("B", "c", "d")
				publishedAt := apNow()
				pub, release := e.pausedPublish(t, s, apSection, counter, publishedAt, newDocs)
				pubPID := int64(s.conn.PgConn().PID())

				d, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: lv.iso})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = d.Rollback(context.Background()) })
				var delPID int32
				// The first statement takes the snapshot of a REPEATABLE READ or SERIALIZABLE deleter, while the
				// publisher is still uncommitted.
				if err := d.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&delPID); err != nil {
					t.Fatal(err)
				}
				if _, err := d.Exec(e.ctx, `SET LOCAL lock_timeout = '20s'`); err != nil {
					t.Fatal(err)
				}
				stmt, arg := deleteOf(kind, user, repos, 0)
				if _, err := d.Exec(e.ctx, stmt, arg); err != nil {
					t.Fatal(err)
				}
				dctx, dcancel := context.WithCancel(e.ctx)
				del := apGo(t, dcancel, func() error { return d.Commit(dctx) })
				e.waitLockWait(t, int64(delPID), pubPID, "the deleting COMMIT")
				release <- nil
				if err := apWait(t, pub, "publish"); err != nil {
					t.Fatalf("Publish: %v", err)
				}
				derr := apWait(t, del, "deleter COMMIT")
				if lv.wantErr {
					if apSQLState(derr) != "40001" {
						t.Fatalf("deleter COMMIT = %v, want SQLSTATE 40001", derr)
					}
					e.assertSet(t, "after failed deleter COMMIT", publishedAt, newDocs)
					if got := e.counter(t); got != counter {
						t.Fatalf("counter = %d, want it unchanged at %d", got, counter)
					}
					// A retried delete (a new transaction at the isolation level that failed) clears the set.
					rd, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: lv.iso})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = rd.Rollback(context.Background()) })
					if _, err := rd.Exec(e.ctx, stmt, arg); err != nil {
						t.Fatalf("retried delete at %s: %v", lv.name, err)
					}
					if err := rd.Commit(e.ctx); err != nil {
						t.Fatalf("retried delete COMMIT at %s: %v", lv.name, err)
					}
				} else if derr != nil {
					t.Fatalf("deleter COMMIT: %v", derr)
				}
				if n := e.docCount(t); n != 0 {
					t.Fatalf("%d docs left after the delete committed behind the publish", n)
				}
				if got := e.counter(t); got != counter+1 {
					t.Fatalf("counter = %d, want %d", got, counter+1)
				}
			})
		}
	}

	t.Run("one function behind every invalidation trigger", func(t *testing.T) {
		e := apOpenEnv(t)
		rows, err := e.pool.Query(e.ctx, `SELECT tgname, tgfoid::regproc::text FROM pg_trigger WHERE tgname LIKE 'analytics_precomputed_invalidate%' AND NOT tgisinternal ORDER BY tgname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var name, fn string
			if err := rows.Scan(&name, &fn); err != nil {
				t.Fatal(err)
			}
			got[name] = fn
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"analytics_precomputed_invalidate_users", "analytics_precomputed_invalidate_repos",
			"analytics_precomputed_invalidate_users_truncate", "analytics_precomputed_invalidate_repos_truncate"} {
			if got[name] == "" || got[name] != got["analytics_precomputed_invalidate_users"] {
				t.Fatalf("trigger %s calls %q, want the same function as the users trigger (%q); all = %v", name, got[name], got["analytics_precomputed_invalidate_users"], got)
			}
		}
	})
}

// Issue #4865: the publish revision fences a failure write against a publish (or invalidation) that
// committed after the failing attempt read its status.

const apFenceOther = "ap-fence-other"

// apRecorded is the result of one fenced failure record.
type apRecorded struct {
	rec bool
	err error
}

// apOverlapPublishFirst pauses a publish of apSection holding the section row (seedRev > 0 seeds the
// row at that revision first, 0 leaves the section without a row), starts a fenced record with the
// pre-publish revision on a waiter connection, observes it blocked behind the publisher, then lets
// the publish commit. prep runs on the waiter connection before the record starts.
func apOverlapPublishFirst(t *testing.T, seedRev int64, prep func(e apEnv, wc *pgxpool.Conn)) (apEnv, apRecorded) {
	t.Helper()
	e := apOpenEnv(t)
	if seedRev > 0 {
		e.seedRevision(t, apSection, seedRev)
	}
	r := e.sectionStatus(t, apSection, "a").PublishRevision
	if r != seedRev {
		t.Fatalf("pre-publish revision = %d, want %d", r, seedRev)
	}
	s := e.open(t)
	counter := e.counterOf(t, s)
	wc, wPID := e.waiterConn(t)
	if prep != nil {
		prep(e, wc)
	}
	pub, release := e.pausedPublish(t, s, apSection, counter, apNow(), apDocs("B", "a"))
	pubPID := int64(s.conn.PgConn().PID())
	var got apRecorded
	wctx, wcancel := context.WithCancel(e.ctx)
	wr := apGo(t, wcancel, func() error {
		got.rec, got.err = RecordAnalyticsPrecomputeFailure(wctx, wc, apSection, apNow(), &r)
		return got.err
	})
	e.waitLockWait(t, wPID, pubPID, "the fenced failure writer")
	select {
	case err := <-wr:
		t.Fatalf("the failure record finished while the publisher held the row: %v", err)
	default:
	}
	release <- nil
	if err := apWait(t, pub, "publish"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	_ = apWait(t, wr, "failure record")
	return e, got
}

// Mutations it must catch: the update arm without its revision match, the zero arm's conflict update
// without its revision-0 re-check, the insert arm without its NULL-or-0 guard, a publish that deletes
// the section row instead of advancing it, a record that does not pin READ COMMITTED.
func TestAnalyticsPrecomputeFailureFenceLiveDB(t *testing.T) {
	const seeded = int64(5)
	rowIs := func(t *testing.T, e apEnv, count int32, rev int64) {
		t.Helper()
		if n, r, ok := e.failureRow(t, apSection); !ok || n != count || r != rev {
			t.Fatalf("section row = (count %d, revision %d, exists %v), want count %d at revision %d", n, r, ok, count, rev)
		}
	}
	noRow := func(t *testing.T, e apEnv) {
		t.Helper()
		if n, r, ok := e.failureRow(t, apSection); ok {
			t.Fatalf("section row = (count %d, revision %d), want it absent", n, r)
		}
	}

	t.Run("1 publish first", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		e.publish(t, apNow(), apDocs("B", "a"))
		if rec := e.recordFailure(t, apSection, apNow(), &r); rec {
			t.Fatal("a failure with a stale revision was recorded")
		}
		rowIs(t, e, 0, seeded+1)
	})
	t.Run("1b publish first at revision 0", func(t *testing.T) {
		e := apOpenEnv(t)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		if r != 0 {
			t.Fatalf("revision of a section without a row = %d, want 0", r)
		}
		e.publish(t, apNow(), apDocs("B", "a"))
		if rec := e.recordFailure(t, apSection, apNow(), &r); rec {
			t.Fatal("a failure with the pre-publish revision 0 was recorded")
		}
		rowIs(t, e, 0, 1)
	})
	t.Run("2 overlap, publish owns the row first", func(t *testing.T) {
		e, got := apOverlapPublishFirst(t, seeded, nil)
		if got.err != nil || got.rec {
			t.Fatalf("record = (%v, %v), want (false, nil)", got.rec, got.err)
		}
		rowIs(t, e, 0, seeded+1)
	})
	t.Run("2b overlap, no prior row", func(t *testing.T) {
		e, got := apOverlapPublishFirst(t, 0, nil)
		if got.err != nil || got.rec {
			t.Fatalf("record = (%v, %v), want (false, nil)", got.rec, got.err)
		}
		rowIs(t, e, 0, 1)
	})
	t.Run("2c isolation pinned", func(t *testing.T) {
		e, got := apOverlapPublishFirst(t, seeded, func(e apEnv, wc *pgxpool.Conn) {
			if _, err := wc.Exec(e.ctx, `SET default_transaction_isolation = 'repeatable read'`); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = wc.Exec(context.Background(), `RESET default_transaction_isolation`) })
			var iso string
			if err := wc.QueryRow(e.ctx, `SELECT current_setting('default_transaction_isolation')`).Scan(&iso); err != nil || iso != "repeatable read" {
				t.Fatalf("session default isolation = (%q, %v), want repeatable read", iso, err)
			}
		})
		if got.err != nil || got.rec {
			t.Fatalf("record = (%v, %v (SQLSTATE %s)), want (false, nil)", got.rec, got.err, apSQLState(got.err))
		}
		rowIs(t, e, 0, seeded+1)
	})
	t.Run("3 overlap, failure record owns the row first", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := seeded
		tx, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		var txPID int64
		if err := tx.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&txPID); err != nil {
			t.Fatal(err)
		}
		rec, err := recordAnalyticsPrecomputeFailureTx(e.ctx, tx, apSection, apNow(), &r)
		if err != nil || !rec {
			t.Fatalf("record in the open transaction = (%v, %v), want (true, nil)", rec, err)
		}
		s := e.open(t)
		counter := e.counterOf(t, s)
		pubCtx, pubCancel := context.WithCancel(e.ctx)
		pub := apGo(t, pubCancel, func() error { return s.Publish(pubCtx, apSection, counter, apNow(), apDocs("B", "a")) })
		e.waitLockWait(t, int64(s.conn.PgConn().PID()), txPID, "the publisher")
		select {
		case err := <-pub:
			t.Fatalf("the publish finished while the failure record held the row: %v", err)
		default:
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := apWait(t, pub, "publish"); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		rowIs(t, e, 0, seeded+1)
	})
	t.Run("4 publish then invalidation", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		e.publish(t, apNow(), apDocs("B", "a"))
		if e.docCount(t) == 0 {
			t.Fatal("the publish stored no documents")
		}
		before := e.counter(t)
		user, _, _ := e.seedRepos(t, 1)
		tag, err := e.pool.Exec(e.ctx, `DELETE FROM users WHERE id = $1`, user)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("user delete = (%v, %v), want exactly one row", tag, err)
		}
		if n := e.docCount(t); n != 0 {
			t.Fatalf("%d documents after the invalidating delete, want 0", n)
		}
		if got := e.counter(t); got != before+1 {
			t.Fatalf("invalidation counter = %d, want %d", got, before+1)
		}
		if rec := e.recordFailure(t, apSection, apNow(), &r); rec {
			t.Fatal("a stale failure was recorded after publish and invalidation")
		}
		rowIs(t, e, 0, seeded+1)
	})
	t.Run("4b old replica publish committed first", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		raExec(e.ctx, t, e.pool, `DELETE FROM analytics_precomputed_section_state WHERE section = $1`, apSection)
		if rec := e.recordFailure(t, apSection, apNow(), &r); rec {
			t.Fatal("a failure was recorded after an old replica's publish deleted the row")
		}
		noRow(t, e)
	})
	t.Run("4c old replica publish overlapping", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		tx, err := e.pool.BeginTx(e.ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		var txPID int64
		if err := tx.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&txPID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(e.ctx, `DELETE FROM analytics_precomputed_section_state WHERE section = $1`, apSection); err != nil {
			t.Fatal(err)
		}
		wc, wPID := e.waiterConn(t)
		var got apRecorded
		wctx, wcancel := context.WithCancel(e.ctx)
		wr := apGo(t, wcancel, func() error {
			got.rec, got.err = RecordAnalyticsPrecomputeFailure(wctx, wc, apSection, apNow(), &r)
			return got.err
		})
		e.waitLockWait(t, wPID, txPID, "the fenced failure writer")
		select {
		case err := <-wr:
			t.Fatalf("the failure record finished while the delete was uncommitted: %v", err)
		default:
		}
		if err := tx.Commit(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := apWait(t, wr, "failure record"); err != nil || got.rec {
			t.Fatalf("record = (%v, %v), want (false, nil)", got.rec, err)
		}
		noRow(t, e)
	})
	t.Run("5 another section's publish", func(t *testing.T) {
		e := apOpenEnv(t)
		e.seedRevision(t, apSection, seeded)
		r := e.sectionStatus(t, apSection, "a").PublishRevision
		e.publishSection(t, apFenceOther, apNow(), apDocs("O", "a"))
		if rec := e.recordFailure(t, apSection, apNow(), &r); !rec {
			t.Fatal("a failure was skipped although only another section published")
		}
		rowIs(t, e, 1, seeded)
	})
	t.Run("6 no intervening publish", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			seed int64
		}{{"no row yet", 0}, {"seeded revision", seeded}} {
			t.Run(tc.name, func(t *testing.T) {
				e := apOpenEnv(t)
				if tc.seed > 0 {
					e.seedRevision(t, apSection, tc.seed)
				}
				r := e.sectionStatus(t, apSection, "a").PublishRevision
				base := apNow().Add(-time.Hour)
				for want := int32(1); want <= 2; want++ {
					at := base.Add(time.Duration(want) * time.Minute)
					if rec := e.recordFailure(t, apSection, at, &r); !rec {
						t.Fatalf("failure %d was skipped with no intervening publish", want)
					}
					rowIs(t, e, want, tc.seed)
					if st := e.sectionStatus(t, apSection, "a"); st.FailureCount != want || !st.LastFailureAt.Equal(at) {
						t.Fatalf("status after failure %d = (count %d, last %v), want count %d at %v", want, st.FailureCount, st.LastFailureAt, want, at)
					}
				}
			})
		}
	})
	t.Run("7 unfenced", func(t *testing.T) {
		e := apOpenEnv(t)
		if rec := e.recordFailure(t, apSection, apNow(), nil); !rec {
			t.Fatal("an unfenced failure was skipped")
		}
		rowIs(t, e, 1, 0)
		e.publish(t, apNow(), apDocs("B", "a"))
		if rec := e.recordFailure(t, apSection, apNow(), nil); !rec {
			t.Fatal("an unfenced failure was skipped after a publish")
		}
		rowIs(t, e, 1, 1)
	})
}

// The 00568 migration: Up keeps existing rows at revision 0 and relaxes the constraints; Down (goose's
// real Down) drops the count-0 rows, restores the constraints and removes the column.
func TestAnalyticsPrecomputeSectionRevisionMigrationLiveDB(t *testing.T) {
	v := migrationVersionByName(t, "analytics_precomputed_section_revision")
	pool, dsn := codexJudgeMigrationDB(t, v-1)
	ctx := context.Background()
	failAt := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	raExec(ctx, t, pool, `INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at) VALUES ('mig-fail', 3, $1)`, failAt)

	if err := MigrateTo(ctx, dsn, v); err != nil {
		t.Fatalf("MigrateTo(%d): %v", v, err)
	}
	var count int32
	var rev int64
	var last pgtype.Timestamptz
	if err := pool.QueryRow(ctx, `SELECT failure_count, publish_revision, last_failure_at FROM analytics_precomputed_section_state WHERE section = 'mig-fail'`).Scan(&count, &rev, &last); err != nil {
		t.Fatal(err)
	}
	if count != 3 || rev != 0 || !last.Valid || !last.Time.Equal(failAt) {
		t.Fatalf("row after Up = (%d, rev %d, %v), want it unchanged at revision 0", count, rev, last)
	}
	const conName = "analytics_precomputed_section_state_failure_count_check"
	conDef := func() string {
		var def string
		if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $1 AND conrelid = 'analytics_precomputed_section_state'::regclass`, conName).Scan(&def); err != nil {
			t.Fatalf("read constraint %s: %v", conName, err)
		}
		return def
	}
	if def := conDef(); !strings.Contains(def, "failure_count >= 0") {
		t.Fatalf("constraint after Up = %q, want failure_count >= 0", def)
	}
	nullable := func() string {
		var n string
		if err := pool.QueryRow(ctx, `SELECT is_nullable FROM information_schema.columns WHERE table_name = 'analytics_precomputed_section_state' AND column_name = 'last_failure_at'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := nullable(); n != "YES" {
		t.Fatalf("last_failure_at nullable after Up = %q, want YES", n)
	}
	raExec(ctx, t, pool, `INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at, publish_revision) VALUES ('mig-zero', 0, NULL, 4)`)

	if err := MigrateDownTo(ctx, dsn, v-1); err != nil {
		t.Fatalf("MigrateDownTo(%d): %v", v-1, err)
	}
	var sections []string
	rows, err := pool.Query(ctx, `SELECT section FROM analytics_precomputed_section_state ORDER BY section`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		sections = append(sections, s)
	}
	rows.Close()
	if len(sections) != 1 || sections[0] != "mig-fail" {
		t.Fatalf("sections after Down = %v, want only mig-fail", sections)
	}
	if err := pool.QueryRow(ctx, `SELECT failure_count, last_failure_at FROM analytics_precomputed_section_state WHERE section = 'mig-fail'`).Scan(&count, &last); err != nil {
		t.Fatal(err)
	}
	if count != 3 || !last.Valid || !last.Time.Equal(failAt) {
		t.Fatalf("row after Down = (%d, %v), want it unchanged (count 3 at %v)", count, last, failAt)
	}
	if def := conDef(); !strings.Contains(def, "failure_count > 0") {
		t.Fatalf("constraint after Down = %q, want failure_count > 0", def)
	}
	if n := nullable(); n != "NO" {
		t.Fatalf("last_failure_at nullable after Down = %q, want NO", n)
	}
	for _, tc := range []struct{ q, code string }{
		{`INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at) VALUES ('mig-bad-count', 0, now())`, "23514"},
		{`INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at) VALUES ('mig-bad-null', 1, NULL)`, "23502"},
	} {
		if _, err := pool.Exec(ctx, tc.q); apSQLState(err) != tc.code {
			t.Fatalf("insert violating the restored constraint = %v (SQLSTATE %s), want %s", err, apSQLState(err), tc.code)
		}
	}
	var cols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'analytics_precomputed_section_state' AND column_name = 'publish_revision'`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("publish_revision columns after Down = (%d, %v), want 0", cols, err)
	}
}
