package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Issue #4800: conflict and existence checks read only the revision, and the
// live-DB teardown is bounded. Run via e2e/run-store-it.sh.

// mdDocReadTracer counts statements whose SQL is exactly the full-document read.
// Exact equality, because getModuleUserDataRevision shares its prefix.
type mdDocReadTracer struct {
	mu   sync.Mutex
	hits int
}

func (tr *mdDocReadTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if d.SQL == getModuleUserData {
		tr.mu.Lock()
		tr.hits++
		tr.mu.Unlock()
	}
	return ctx
}

func (tr *mdDocReadTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *mdDocReadTracer) reset() {
	tr.mu.Lock()
	tr.hits = 0
	tr.mu.Unlock()
}

func (tr *mdDocReadTracer) count() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.hits
}

func TestModuleUserDataWritePathsSkipDocumentReadLiveDB(t *testing.T) {
	ctx, _ := openModuleDataLiveDB(t)
	tr := &mdDocReadTracer{}
	pool := mdNewPool(t, os.Getenv("UZI_TEST_DATABASE_URL"), WithMaxConns(8), WithQueryTracer(tr))
	mdRegisterPoolClose(t, pool)
	u := mdSeedUser(ctx, t, pool)

	// Positive control: the tracer must see the document read when it happens.
	tr.reset()
	if _, _, err := GetModuleUserDataDoc(ctx, New(pool), u, "control"); err != nil {
		t.Fatal(err)
	}
	if tr.count() < 1 {
		t.Fatal("positive control: tracer did not see GetModuleUserDataDoc's document read")
	}

	// noDocRead runs f and fails when it issued a document read.
	noDocRead := func(name string, f func()) {
		t.Helper()
		tr.reset()
		f()
		if n := tr.count(); n != 0 {
			t.Errorf("%s: %d full-document reads, want 0", name, n)
		}
	}

	var r1, r2 int64
	var err error
	noDocRead("create fresh", func() { r1, err = mdCreate(ctx, pool, u, "notes", `{"v":1}`) })
	if err != nil {
		t.Fatal(err)
	}
	noDocRead("create existing", func() { _, err = mdCreate(ctx, pool, u, "notes", `{"v":2}`) })
	mdWantConflict(t, err, &r1)

	// Insert-conflict branch: another connection inserts the same module row after
	// the count, so the guarded insert returns no row. The user lock does not
	// block it: the foreign key takes only KEY SHARE on the user row.
	var raced int64
	mdHook(t, &moduleDataAfterCountHook, func() {
		moduleDataAfterCountHook.Store(nil)
		hctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if e := pool.QueryRow(hctx, `INSERT INTO module_user_data (user_id, module_id, data, revision)
			VALUES ($1, 'raced', '{}'::jsonb, nextval('module_user_data_revision_seq')) RETURNING revision`, u).Scan(&raced); e != nil {
			t.Errorf("hook insert: %v", e)
		}
	})
	noDocRead("create insert-conflict", func() { _, err = mdCreate(ctx, pool, u, "raced", `{}`) })
	if raced == 0 {
		t.Fatal("insert-conflict hook did not run")
	}
	mdWantConflict(t, err, &raced)

	noDocRead("match hit", func() { r2, err = mdMatch(ctx, pool, u, "notes", `{"v":3}`, r1) })
	if err != nil {
		t.Fatal(err)
	}
	noDocRead("match stale", func() { _, err = mdMatch(ctx, pool, u, "notes", `{"v":4}`, r1) })
	mdWantConflict(t, err, &r2)
	noDocRead("match absent", func() { _, err = mdMatch(ctx, pool, u, "absent", `{"v":4}`, r1) })
	mdWantConflict(t, err, nil)
	noDocRead("never-match", func() {
		_, err = PutModuleUserData(ctx, pool, u, "notes", []byte(`{}`), ExpectedRevision{Kind: ExpectNeverMatch})
	})
	mdWantConflict(t, err, &r2)

	noDocRead("delete stale", func() {
		err = DeleteModuleUserData(ctx, pool, u, "notes", ExpectedRevision{Kind: ExpectMatch, Value: r1})
	})
	mdWantConflict(t, err, &r2)
	noDocRead("delete absent", func() {
		err = DeleteModuleUserData(ctx, pool, u, "absent", ExpectedRevision{Kind: ExpectMatch, Value: r1})
	})
	mdWantConflict(t, err, nil)
	noDocRead("delete expect-create kind", func() {
		err = DeleteModuleUserData(ctx, pool, u, "notes", ExpectedRevision{Kind: ExpectCreate})
	})
	mdWantConflict(t, err, &r2)
	noDocRead("delete expect-never-match kind", func() {
		err = DeleteModuleUserData(ctx, pool, u, "notes", ExpectedRevision{Kind: ExpectNeverMatch})
	})
	mdWantConflict(t, err, &r2)
	noDocRead("delete hit", func() {
		err = DeleteModuleUserData(ctx, pool, u, "notes", ExpectedRevision{Kind: ExpectMatch, Value: r2})
	})
	if err != nil {
		t.Fatal(err)
	}
}

// mdRecorder captures what a helper registers on a mdCleanupReg without
// forwarding anything to the real test.
type mdRecorder struct {
	mu       sync.Mutex
	cleanups []func()
	msgs     []string
	errs     []error
}

func (r *mdRecorder) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

func (r *mdRecorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
	for _, a := range args {
		if e, ok := a.(error); ok {
			r.errs = append(r.errs, e)
		}
	}
}

func (r *mdRecorder) captured() ([]func(), []string, []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]func(){}, r.cleanups...), append([]string{}, r.msgs...), append([]error{}, r.errs...)
}

// mdRunCallback runs f in a goroutine and stores, before anything can fail,
// a channel that closes when f returns into *out, so the caller's deferred
// cleanup can always join it. It then requires f to start within 5s.
func mdRunCallback(t *testing.T, out *<-chan struct{}, f func()) {
	t.Helper()
	started := make(chan struct{})
	done := make(chan struct{})
	*out = done
	go func() {
		close(started)
		defer close(done)
		f()
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("callback goroutine did not start within 5s")
	}
}

const mdWatchdog = 30 * time.Second

func TestModuleUserDataBoundedTeardownLiveDB(t *testing.T) {
	openModuleDataLiveDB(t) // skip and migrate on the real t
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")

	// The observer is never held by any case.
	obs := mdNewPool(t, dsn, WithMaxConns(2))
	mdRegisterPoolClose(t, obs)

	// obsQueryBy runs a count query bounded by 2s and by the caller's deadline.
	obsQueryBy := func(deadline time.Time, sql string, args ...any) (int, error) {
		if d := time.Now().Add(2 * time.Second); d.Before(deadline) {
			deadline = d
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		var n int
		err := obs.QueryRow(ctx, sql, args...).Scan(&n)
		return n, err
	}
	obsQuery := func(sql string, args ...any) (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var n int
		err := obs.QueryRow(ctx, sql, args...).Scan(&n)
		return n, err
	}
	seed := func(t *testing.T) uuid.UUID {
		t.Helper()
		id := uuid.New()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := obs.Exec(ctx, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, id, "md-"+id.String()+"@e2e"); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		return id
	}
	// finalDelete deletes the seeded user on the observer and checks it is gone.
	finalDelete := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		if err := mdDeleteUserBounded(obs, id); err != nil {
			t.Errorf("final delete of seeded user: %v", err)
			return
		}
		if n, err := obsQuery(`SELECT count(*) FROM users WHERE id = $1`, id); err != nil || n != 0 {
			t.Errorf("seeded user still present (count=%d, err=%v)", n, err)
		}
	}
	waitExit := func(t *testing.T, done <-chan struct{}) {
		t.Helper()
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("callback did not exit within 5s of releasing the holder")
		}
	}

	hasPgCode := func(errs []error, code string) bool {
		for _, e := range errs {
			var pe *pgconn.PgError
			if errors.As(e, &pe) && pe.Code == code {
				return true
			}
		}
		return false
	}

	t.Run("lock-wait", func(t *testing.T) {
		casePool := mdNewPool(t, dsn, WithMaxConns(2))
		mdRegisterPoolClose(t, casePool)
		holder := mdNewPool(t, dsn, WithMaxConns(1))
		mdRegisterPoolClose(t, holder)
		id := seed(t)

		var (
			htx  pgx.Tx
			pid  int32
			done <-chan struct{}
		)
		defer func() {
			// 1. release the holder
			rollbackFailed := false
			if htx != nil {
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := htx.Rollback(rctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
					rollbackFailed = true
					t.Errorf("holder rollback: %v", err)
				}
				cancel()
			}
			// 2. a failed rollback: terminate the holder backend and check it is gone
			if rollbackFailed && pid != 0 {
				tctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, err := obs.Exec(tctx, `SELECT pg_terminate_backend($1)`, pid)
				cancel()
				if err != nil {
					t.Errorf("terminate holder backend: %v", err)
				}
				gone := false
				// One shared 5s deadline bounds every query and sleep in the poll.
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if n, err := obsQueryBy(deadline, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid); err == nil && n == 0 {
						gone = true
						break
					}
					if rem := time.Until(deadline); rem > 50*time.Millisecond {
						time.Sleep(50 * time.Millisecond)
					} else {
						break
					}
				}
				if !gone {
					t.Errorf("holder backend %d still present after terminate", pid)
				}
			}
			// 3. the callback exits
			waitExit(t, done)
			// 4. final delete
			finalDelete(t, id)
			// 5. pools close through their registered cleanups
		}()

		hctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var err error
		htx, err = holder.BeginTx(hctx, pgx.TxOptions{})
		if err != nil {
			t.Fatalf("holder begin: %v", err)
		}
		if err := htx.QueryRow(hctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("holder pid: %v", err)
		}
		var locked uuid.UUID
		if err := htx.QueryRow(hctx, `SELECT id FROM users WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&locked); err != nil {
			t.Fatalf("holder lock: %v", err)
		}

		rec := &mdRecorder{}
		mdRegisterUserDelete(rec, casePool, id)
		fns, _, _ := rec.captured()
		if len(fns) != 1 {
			t.Fatalf("want 1 recorded cleanup, got %d", len(fns))
		}
		mdRunCallback(t, &done, fns[0])
		select {
		case <-done:
		case <-time.After(mdWatchdog):
			t.Fatalf("user-delete callback did not return within %s while the row lock was held", mdWatchdog)
		}
		_, msgs, errs := rec.captured()
		if !hasPgCode(errs, "55P03") {
			t.Errorf("want a 55P03 lock_not_available error, got %v / %v", msgs, errs)
		}
		mdWaitNoAcquired(t, casePool)
	})

	t.Run("ctx-deadline", func(t *testing.T) {
		casePool := mdNewPool(t, dsn, WithMaxConns(1))
		mdRegisterPoolClose(t, casePool)
		id := seed(t)

		var (
			held *pgxpool.Conn
			done <-chan struct{}
		)
		defer func() {
			if held != nil {
				held.Release()
			}
			waitExit(t, done)
			finalDelete(t, id)
		}()

		actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		held, err = casePool.Acquire(actx)
		if err != nil {
			t.Fatalf("acquire the only conn: %v", err)
		}

		rec := &mdRecorder{}
		mdRegisterUserDelete(rec, casePool, id)
		fns, _, _ := rec.captured()
		if len(fns) != 1 {
			t.Fatalf("want 1 recorded cleanup, got %d", len(fns))
		}
		mdRunCallback(t, &done, fns[0])
		select {
		case <-done:
		case <-time.After(mdWatchdog):
			t.Fatalf("user-delete callback did not return within %s with the pool drained", mdWatchdog)
		}
		_, msgs, errs := rec.captured()
		found := false
		for _, e := range errs {
			if errors.Is(e, context.DeadlineExceeded) {
				found = true
			}
		}
		if !found {
			t.Errorf("want context.DeadlineExceeded, got %v / %v", msgs, errs)
		}
	})

	t.Run("close", func(t *testing.T) {
		casePool := mdNewPool(t, dsn, WithMaxConns(2))
		var (
			held      *pgxpool.Conn
			cbDone    <-chan struct{}
			closeDone <-chan struct{}
		)
		defer func() {
			// Release first so the abandoned pool.Close goroutine can finish.
			if held != nil {
				held.Release()
			}
			if cbDone == nil {
				// The tested close callback never started (an earlier step
				// failed): this defer owns the pool and closes it, bounded.
				fallback := make(chan struct{})
				go func() { casePool.Close(); close(fallback) }()
				select {
				case <-fallback:
				case <-time.After(5 * time.Second):
					t.Errorf("fallback pool close did not finish within 5s")
				}
				return
			}
			waitExit(t, cbDone)
			if closeDone != nil {
				select {
				case <-closeDone:
				case <-time.After(5 * time.Second):
					t.Errorf("pool.Close goroutine did not finish within 5s of releasing the conn")
				}
			}
		}()

		actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		held, err = casePool.Acquire(actx)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		rec := &mdRecorder{}
		closeDone = mdRegisterPoolClose(rec, casePool)
		fns, _, _ := rec.captured()
		if len(fns) != 1 {
			t.Fatalf("want 1 recorded cleanup, got %d", len(fns))
		}
		mdRunCallback(t, &cbDone, fns[0])
		select {
		case <-cbDone:
		case <-time.After(mdWatchdog):
			t.Fatalf("close callback did not return within %s with a conn held", mdWatchdog)
		}
		_, msgs, _ := rec.captured()
		if len(msgs) != 1 {
			t.Errorf("want one recorded close-timeout message, got %v", msgs)
		}
		select {
		case <-closeDone:
			t.Errorf("pool.Close finished while a conn was still acquired")
		default:
		}
		held.Release()
		held = nil
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Errorf("close-done channel did not close within 5s of releasing the conn")
		}
	})
}
