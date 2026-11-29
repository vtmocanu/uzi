package store_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4700 M2: the UsageFolder sweeper pass against a live database. Every test skips
// without UZI_TEST_DATABASE_URL (run via ./e2e/run-store-it.sh). The database is shared with
// other tests, so assertions are always about the test's OWN runs and pass counts are bounded
// by a count taken from the database, never by a guess.

// newFolderEnv is newFoldEnv plus a clean slate: it folds every OTHER eligible run that is
// missing or stale, so the lane assertions below only ever see the test's own runs. The shared
// test database (./e2e/run-store-it.sh runs the whole store package, and others, against one
// DB) holds terminal runs from ~200 earlier test files; without this, "Pass 2 finds nothing" or
// "my stuck run is among the first 100 stale" depend on that leftover state. Folding them
// (rather than flipping their state to fresh) keeps their state rows and fold rows correct for
// the tests that read the folds later. A run that cannot be folded (its row is locked) makes no
// progress, which ends the loop; bounded by the number of rounds as well.
func newFolderEnv(t *testing.T) *foldEnv {
	t.Helper()
	ctx, pool := openAnalyticsViewsDB(t)
	return newFolderEnvOn(t, ctx, pool)
}

func newFolderEnvOn(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *foldEnv {
	t.Helper()
	e := newFoldEnvOn(t, ctx, pool)
	for round := 0; round < 10000; round++ {
		rows, err := e.pool.Query(e.ctx, `SELECT r.id FROM runs r
			WHERE r.status IN ('completed','failed','cancelled') AND r.kind <> 'chat' AND r.usage_refolded
			  AND NOT EXISTS (SELECT 1 FROM run_usage_fold_state s WHERE s.run_id = r.id AND NOT s.stale)
			ORDER BY r.id LIMIT 100`)
		if err != nil {
			t.Fatalf("list foreign candidates: %v", err)
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(ids) == 0 {
			return e
		}
		n, err := store.MaterializeRunUsageFolds(e.ctx, e.pool, ids)
		if err != nil {
			t.Fatalf("clean slate: materialize: %v", err)
		}
		if n == 0 {
			return e // nothing foldable is left (the rest is locked by someone else)
		}
	}
	return e
}

// lowRunID is a random uuid that sorts before every ordinary random one (first 4 bytes zero),
// so a stale-lane cursor starting at uuid.Nil meets it first.
func lowRunID() uuid.UUID {
	id := uuid.New()
	copy(id[:4], []byte{0, 0, 0, 0})
	return id
}

// lockRow runs sql (a SELECT ... FOR UPDATE of one row of the given run) in an open transaction
// and holds the lock until release is called. On a runs row a materializer skips the run (its
// step a0 takes FOR KEY SHARE SKIP LOCKED); on a state row it skips it in step b.
func (e *foldEnv) lockRow(t *testing.T, sql string, id uuid.UUID) (release func()) {
	t.Helper()
	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release = func() {
		if !released {
			released = true
			_ = tx.Rollback(e.ctx)
		}
	}
	t.Cleanup(release)
	var got uuid.UUID
	if err := tx.QueryRow(e.ctx, sql, id).Scan(&got); err != nil {
		t.Fatalf("lock row: %v", err)
	}
	return release
}

// staleRun is a terminal run with usage written, so its state row exists and is stale.
func (e *foldEnv) staleRun(t *testing.T) uuid.UUID {
	t.Helper()
	r := e.run(t, "completed")
	if err := e.upsert(t, e.q, r, "s1", "m1", 0, 1000); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	e.wantState(t, "staleRun", r, true, true)
	return r
}

// missingRun is a terminal run with no state row at all.
func (e *foldEnv) missingRun(t *testing.T) uuid.UUID {
	t.Helper()
	r := e.run(t, "completed")
	e.wantState(t, "missingRun", r, false, false)
	return r
}

func (e *foldEnv) isFresh(t *testing.T, run uuid.UUID) bool {
	t.Helper()
	exists, stale := e.state(t, run)
	return exists && !stale
}

func (e *foldEnv) wantFresh(t *testing.T, label string, run uuid.UUID) {
	t.Helper()
	e.wantState(t, label, run, true, false)
}

// pendingWork counts the eligible runs a Pass could still pick: missing or stale.
func (e *foldEnv) pendingWork(t *testing.T) int {
	t.Helper()
	var n int
	err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM runs r
		WHERE r.status IN ('completed','failed','cancelled') AND r.kind <> 'chat' AND r.usage_refolded
		  AND (NOT EXISTS (SELECT 1 FROM run_usage_fold_state s WHERE s.run_id = r.id)
		       OR EXISTS (SELECT 1 FROM run_usage_fold_state s WHERE s.run_id = r.id AND s.stale))`).Scan(&n)
	if err != nil {
		t.Fatalf("pending work: %v", err)
	}
	return n
}

// passBound is a generous bound on the Passes a backlog needs: each Pass folds at least one run
// of a non-empty lane, and the missing lane also spends one Pass per 2000-run window it crosses
// (a database with more eligible runs than one window takes several ticks per traversal).
func (e *foldEnv) passBound(t *testing.T) int {
	t.Helper()
	var eligible int
	err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM runs
		WHERE status IN ('completed','failed','cancelled') AND kind <> 'chat' AND usage_refolded`).Scan(&eligible)
	if err != nil {
		t.Fatalf("eligible count: %v", err)
	}
	return 2*e.pendingWork(t) + 2*(eligible/2000+2) + 5
}

// passUntil runs Pass until cond holds, at most max times, failing on a Pass error.
func passUntil(t *testing.T, f *store.UsageFolder, max int, cond func() bool) int {
	t.Helper()
	for i := 1; i <= max; i++ {
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatalf("Pass %d: %v", i, err)
		}
		if cond() {
			return i
		}
	}
	t.Fatalf("condition still false after %d passes", max)
	return 0
}

// realMaterialize is the production materializer, for options that wrap it.
func (e *foldEnv) realMaterialize(ctx context.Context, ids []uuid.UUID) (int64, error) {
	return store.MaterializeRunUsageFolds(ctx, e.pool, ids)
}

func containsID(ids []uuid.UUID, set ...uuid.UUID) bool {
	for _, id := range ids {
		for _, s := range set {
			if id == s {
				return true
			}
		}
	}
	return false
}

// A terminal write that never kicked the folder (status set in plain SQL, no Notify) is
// folded by the Pass, through the missing lane (no state yet) and the stale lane (stale).
func TestUsageFolderPassFoldsNonKickingTerminalWriteLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{})

	// Missing lane: a running run that goes terminal by direct SQL.
	direct := e.run(t, "running")
	mustExec(e.ctx, t, e.pool, `UPDATE runs SET status = 'completed' WHERE id = $1`, direct)
	// Stale lane: a terminal run whose usage was written after (or without) any fold.
	stale := e.staleRun(t)

	bound := e.passBound(t)
	passUntil(t, f, bound, func() bool { return e.isFresh(t, direct) && e.isFresh(t, stale) })
	// The exact fold row of staleRun's single upsert (model m1, 1000 input tokens; cache read,
	// cache creation and output tokens are a fifth, 1/25th and a tenth of it; cost 0.5, metered),
	// so a fold that swaps or drops a column is caught.
	if rows := e.foldRows(t, e.pool, stale); !slices.Equal(rows, []string{"m1:1000:200:40:100:0.500000:metered"}) {
		t.Fatalf("stale run fold rows = %v, want exactly [m1:1000:200:40:100:0.500000:metered]", rows)
	}
	if rows := e.foldRows(t, e.pool, direct); len(rows) != 0 {
		t.Fatalf("run without usage has fold rows %v, want none", rows)
	}
}

// A Pass never folds what is not eligible: non-terminal and chat runs stay unfolded.
func TestUsageFolderPassSkipsIneligibleRunsLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{})
	running := e.run(t, "running")
	chat := e.chatRun(t)
	ok := e.missingRun(t)

	passUntil(t, f, e.passBound(t), func() bool { return e.isFresh(t, ok) })
	e.wantState(t, "running", running, false, false)
	e.wantState(t, "chat", chat, false, false)
}

// More eligible runs than the per-tick limit: successive Passes fold all of them.
func TestUsageFolderCursorProgressAndWrapLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{LaneLimit: 2})

	var missing, stale []uuid.UUID
	for i := 0; i < 5; i++ {
		missing = append(missing, e.missingRun(t))
		stale = append(stale, e.staleRun(t))
	}
	all := func() bool {
		for _, r := range append(append([]uuid.UUID{}, missing...), stale...) {
			if !e.isFresh(t, r) {
				return false
			}
		}
		return true
	}
	// Each Pass folds up to 2 per lane, so the total backlog bounds the passes needed.
	passUntil(t, f, e.passBound(t), all)

}

// A stale run the materializer skips (its state row is held locked) must not pin the stale
// cursor: with LaneLimit 1 the other stale runs are folded within a few Passes while it is
// locked (a cursor that never advanced would reselect the lowest id forever), and once the lock
// is released the cursor wraps back to it.
func TestUsageFolderStaleCursorAdvancesPastSkippedRunLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	low := lowRunID()
	mustExec(e.ctx, t, e.pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, usage_refolded)
		 VALUES ($1, $2, $3, $4, 't', 'd', 'completed', true)`, low, e.userID, e.repoID, e.nextIID())
	if err := e.upsert(t, e.q, low, "s1", "m1", 0, 1000); err != nil {
		t.Fatal(err)
	}
	e.wantState(t, "low", low, true, true)
	others := []uuid.UUID{e.staleRun(t), e.staleRun(t), e.staleRun(t)}

	one := store.NewUsageFolder(e.pool, store.UsageFolderOptions{LaneLimit: 1})
	release := e.lockRow(t, `SELECT run_id FROM run_usage_fold_state WHERE run_id = $1 FOR UPDATE`, low)
	passUntil(t, one, e.passBound(t), func() bool {
		for _, r := range others {
			if !e.isFresh(t, r) {
				return false
			}
		}
		return true
	})
	e.wantState(t, "low while locked", low, true, true)
	release()
	passUntil(t, one, e.passBound(t), func() bool { return e.isFresh(t, low) })
}

// The missing lane likewise walks past a head-of-traversal run it cannot fold (its runs row is
// held locked, so the materializer skips it and never creates its state): the older missing runs
// are folded within a few Passes. A cursor that always reset would reselect the stuck newest run
// forever.
func TestUsageFolderMissingCursorAdvancesPastSkippedRunLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	others := []uuid.UUID{e.missingRun(t), e.missingRun(t), e.missingRun(t)}
	stuck := e.missingRun(t) // newest: the first candidate of every traversal
	one := store.NewUsageFolder(e.pool, store.UsageFolderOptions{LaneLimit: 1})
	release := e.lockRow(t, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, stuck)
	passUntil(t, one, e.passBound(t), func() bool {
		for _, r := range others {
			if !e.isFresh(t, r) {
				return false
			}
		}
		return true
	})
	e.wantState(t, "stuck while locked", stuck, false, false)
	release()
	passUntil(t, one, e.passBound(t), func() bool { return e.isFresh(t, stuck) })
}

// One lane failing or running out of budget does not stop the other, in either order.
func TestUsageFolderLaneIsolationLiveDB(t *testing.T) {
	for _, blockStale := range []bool{true, false} {
		name := "missing lane blocked"
		if blockStale {
			name = "stale lane blocked"
		}
		t.Run(name, func(t *testing.T) {
			e := newFolderEnv(t)
			var mu sync.Mutex
			var blocked []uuid.UUID
			f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
				ParentTimeout: 5 * time.Second,
				LaneTimeout:   300 * time.Millisecond,
				Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
					mu.Lock()
					hit := containsID(ids, blocked...)
					mu.Unlock()
					if hit {
						<-ctx.Done()
						return 0, ctx.Err()
					}
					return e.realMaterialize(ctx, ids)
				},
			})
			var stuck uuid.UUID
			if blockStale {
				stuck = e.staleRun(t)
			} else {
				stuck = e.missingRun(t)
			}
			mu.Lock()
			blocked = []uuid.UUID{stuck}
			mu.Unlock()

			// Several Passes: the lane order alternates, so the blocked lane runs first in some of
			// them. The other lane's runs are folded within a bounded number of Passes (a database
			// with more eligible runs than one missing-lane window needs a few ticks to cross it).
			var others []uuid.UUID
			bound := e.passBound(t)
			for i := 0; i < bound; i++ {
				if i < 2 {
					if blockStale {
						others = append(others, e.missingRun(t))
					} else {
						others = append(others, e.staleRun(t))
					}
				}
				start := time.Now()
				_, err := f.Pass(context.Background())
				if elapsed := time.Since(start); elapsed > 3*time.Second {
					t.Fatalf("Pass %d took %v with one lane blocked", i, elapsed)
				}
				if err != nil {
					t.Fatalf("Pass %d err = %v, want nil: a lane running out of budget is routine, not an error", i, err)
				}
				if i >= 1 && e.isFresh(t, others[0]) && e.isFresh(t, others[1]) {
					break
				}
				if i == bound-1 {
					t.Fatalf("the other lane's runs are still not folded after %d Passes with one lane blocked", bound)
				}
			}
			if e.isFresh(t, stuck) {
				t.Fatal("the blocked run was folded")
			}
		})
	}
}

// The parent deadline bounds the whole Pass even when the per-lane budget is larger: both
// lanes block, and Pass still returns within the parent bound.
func TestUsageFolderParentDeadlineBoundsPassLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	var entered atomic.Int32
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
		ParentTimeout: 300 * time.Millisecond,
		LaneTimeout:   20 * time.Second,
		Materialize: func(ctx context.Context, _ []uuid.UUID) (int64, error) {
			entered.Add(1)
			<-ctx.Done()
			return 0, ctx.Err()
		},
	})
	e.staleRun(t)
	e.missingRun(t)

	start := time.Now()
	_, err := f.Pass(context.Background())
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Pass took %v, want it bounded by the 300ms parent deadline", elapsed)
	}
	if err != nil {
		t.Fatalf("Pass err = %v, want nil: running out of the parent budget is routine, not an error", err)
	}
	// Without this, a Pass that returned before running any lane would satisfy both checks above.
	if entered.Load() < 1 {
		t.Fatal("Materialize was never entered: the Pass bounded nothing")
	}
}

// A run that fails on its own is retried alone, skipped for the TTL, and picked up again once
// the (injected) clock passes it; the rest of its batch still folds. A missing lane that found
// nothing backs off before looking again.
func TestUsageFolderPoisonRunSkipTTLAndBackoffLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	var mu sync.Mutex
	var poison uuid.UUID
	poisonFails := true
	poisonCalls := 0
	clock := time.Now()
	db := &recordingDB{UsageFolderDB: e.pool}
	f := store.NewUsageFolder(db, store.UsageFolderOptions{
		Now:    func() time.Time { mu.Lock(); defer mu.Unlock(); return clock },
		OnLane: db.OnLane,
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			mu.Lock()
			hit := containsID(ids, poison)
			if hit {
				poisonCalls++
			}
			fail := hit && poisonFails
			mu.Unlock()
			if fail {
				return 0, errors.New("injected poison failure")
			}
			return e.realMaterialize(ctx, ids)
		},
	})
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	calls := func() int { mu.Lock(); defer mu.Unlock(); return poisonCalls }

	poison = e.missingRun(t)
	good := e.missingRun(t)
	// Pass 1: the batch holding the poison fails, the per-run retry folds the good run.
	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 1: %v", err)
	}
	e.wantFresh(t, "good run in the failed batch", good)
	e.wantState(t, "poison", poison, false, false)
	afterFirst := calls()
	if afterFirst < 2 {
		t.Fatalf("poison calls after Pass 1 = %d, want the batch and the single retry", afterFirst)
	}

	// The poison is excluded, so a whole traversal finds nothing, which starts the missing-lane
	// backoff. The traversal crosses several windows on a database with more than 2000 eligible
	// runs, so Pass until the missing lane stops querying (a Pass that begins only the stale
	// lane's transaction).
	bound := e.passBound(t)
	backedOff := false
	for i := 0; i < bound && !backedOff; i++ {
		mark := db.beginCount()
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatalf("settling Pass %d: %v", i, err)
		}
		// A backed-off missing lane begins no transaction: only the stale lane's.
		backedOff = slices.Equal(db.lanesSince(mark), []string{"stale"})
	}
	if !backedOff {
		t.Fatalf("the missing lane never backed off in %d Passes", bound)
	}
	if calls() != afterFirst {
		t.Fatalf("poison retried inside its TTL (%d calls, want %d)", calls(), afterFirst)
	}

	// Same clock: a new missing run is not looked at while the lane backs off.
	later := e.missingRun(t)
	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass during backoff: %v", err)
	}
	e.wantState(t, "run created during backoff", later, false, false)

	// 6 minutes on: the 5 minute backoff is over (the 10 minute TTL is not).
	advance(6 * time.Minute)
	passUntil(t, f, bound, func() bool { return e.isFresh(t, later) })
	if calls() != afterFirst {
		t.Fatalf("poison retried before its TTL expired (%d calls)", calls())
	}
	e.wantState(t, "poison before TTL", poison, false, false)

	// 12 minutes: the skip expired and the poison no longer fails; a later traversal folds it.
	advance(6 * time.Minute)
	mu.Lock()
	poisonFails = false
	mu.Unlock()
	passUntil(t, f, bound, func() bool { return e.isFresh(t, poison) })
}

// Kicks and Passes share one materializer lane: they never run Materialize concurrently.
func TestUsageFolderSerialisesMaterializerCallsLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	var active, maxActive atomic.Int32
	folded := make(chan struct{}, 8)
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			n := active.Add(1)
			for {
				m := maxActive.Load()
				if n <= m || maxActive.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			defer active.Add(-1)
			return e.realMaterialize(ctx, ids)
		},
		OnFolded: func(uuid.UUID, int64, error) { folded <- struct{}{} },
	})
	a, b, c := e.missingRun(t), e.missingRun(t), e.missingRun(t)
	f.Notify(a, "completed")
	f.Notify(b, "completed")
	done := make(chan error, 1)
	go func() { _, err := f.Pass(context.Background()); done <- err }()
	if err := <-done; err != nil {
		t.Fatalf("Pass: %v", err)
	}
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := maxActive.Load(); m != 1 {
		t.Fatalf("max concurrent Materialize calls = %d, want 1", m)
	}
	for _, r := range []uuid.UUID{a, b, c} {
		e.wantFresh(t, "run after kicks and pass", r)
	}
}

// A kick folds its run on a real database through Notify, synchronised on onFolded.
func TestUsageFolderNotifyFoldsRealRunLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	got := make(chan foldCall, 1)
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
		OnFolded: func(id uuid.UUID, n int64, err error) { got <- foldCall{ids: []uuid.UUID{id}, n: n, err: err} },
	})
	r := e.missingRun(t)
	f.Notify(r, "failed")
	c := recvFold(t, got)
	if c.err != nil || c.n != 1 || c.ids[0] != r {
		t.Fatalf("onFolded = %+v, want run %s n=1", c, r)
	}
	e.wantFresh(t, "kicked run", r)
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A batch that failed because the lane deadline expired is remembered and retried run by run on
// subsequent ticks, so the run whose fold outlasts the lane budget cannot block its neighbours
// forever; that run, timing out alone, is skipped for the TTL. The retry's budget read is
// injected as a whole lane budget: the retry runs behind its lane's query and the retries queued ahead of it, so on a loaded
// host its real remaining time can fall under half a lane and the run would then be kept
// pending (not skipped) for a reason that has nothing to do with what this test checks.
func TestUsageFolderDeadlineBatchRetriedRunByRunLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	var slow uuid.UUID
	var slowCalls, slowAlone, callsAtAlone atomic.Int32
	const laneTimeout = 600 * time.Millisecond
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
		ParentTimeout: 10 * time.Second,
		LaneTimeout:   laneTimeout,
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			if containsID(ids, slow) {
				calls := slowCalls.Add(1)
				if len(ids) == 1 {
					if slowAlone.Add(1) == 1 {
						callsAtAlone.Store(calls) // the slow run's calls so far, this first solo attempt included
					}
				}
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return e.realMaterialize(ctx, ids)
		},
	})
	store.SetBudgetHookForTest(f, func(ctx context.Context, site string) time.Duration {
		if site == "retry" {
			return laneTimeout
		}
		if dl, ok := ctx.Deadline(); ok {
			return time.Until(dl)
		}
		return laneTimeout // no deadline: fullBudget never reads the hook then; a full budget either way
	})
	n1 := e.missingRun(t)
	slow = e.missingRun(t)
	n2, n3 := e.missingRun(t), e.missingRun(t)

	// A hand-written loop (not passUntil) so the pass holding the slow run's first solo attempt can
	// be checked on its own: that attempt is its last (the run is skipped for the TTL straight away,
	// not attempted again later in the same pass) and the run is in the skip list by the pass's end.
	checked := false
	allFresh := func() bool { return e.isFresh(t, n1) && e.isFresh(t, n2) && e.isFresh(t, n3) }
	for pass := 1; pass <= 6 && (!checked || !allFresh()); pass++ {
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatalf("Pass %d: %v", pass, err)
		}
		if at := callsAtAlone.Load(); at != 0 && !checked {
			checked = true
			if got := slowCalls.Load(); got != at {
				t.Fatalf("slow run called %d times by the end of the pass of its first solo attempt, want %d: it was attempted again", got, at)
			}
			if !slices.Contains(f.SkippedForTest(), slow) {
				t.Fatalf("slow run not skipped after its first solo attempt: skipped = %v", f.SkippedForTest())
			}
		}
	}
	if !checked || !allFresh() {
		t.Fatalf("after 6 passes: solo attempt seen = %t, neighbours fresh = %t", checked, allFresh())
	}
	if e.isFresh(t, slow) {
		t.Fatal("the slow run was folded")
	}
	// The deadline-failed batch was retried run by run: the slow run was attempted ALONE (and
	// timed out alone), which is what justifies skipping it, not merely leaving it unfolded.
	if slowAlone.Load() < 1 {
		t.Fatalf("the slow run was never attempted alone (%d calls in all): the batch was not retried run by run", slowCalls.Load())
	}
	// It was skipped for the TTL: further Passes do not attempt it again.
	calls := slowCalls.Load()
	for i := 0; i < 3; i++ {
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := slowCalls.Load(); got != calls {
		t.Fatalf("slow run attempted %d more times after it was skipped", got-calls)
	}
}

// A lane that has pending deadline retries AND new work attempts at most LaneLimit distinct runs
// in one Pass: the retries are charged against the same per-tick allowance as new ids.
func TestUsageFolderRetriesChargeLaneAllowanceLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	const limit = 3
	var base time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT GREATEST(now(), max(created_at)) FROM runs
		WHERE status IN ('completed','failed','cancelled') AND kind <> 'chat' AND usage_refolded
		  AND created_at < TIMESTAMPTZ '9999-12-31 00:00:00+00'`).Scan(&base); err != nil {
		t.Fatalf("find newest eligible run: %v", err)
	}
	seed := func(count int, offset int64) []uuid.UUID {
		t.Helper()
		ids := make([]uuid.UUID, count)
		for i := range ids {
			ids[i] = e.missingRun(t)
		}
		mustExec(e.ctx, t, e.pool, `UPDATE runs r SET created_at = $1::timestamptz + (x.ord + $2::bigint) * interval '1 second'
			FROM unnest($3::uuid[]) WITH ORDINALITY AS x(id, ord) WHERE r.id = x.id`, base, offset, ids)
		return ids
	}

	var attempts []uuid.UUID
	var completed uuid.UUID
	firstPass, cancelFirstPass := context.WithCancel(context.Background())
	defer cancelFirstPass()
	interruptBatch := true
	f := store.NewUsageFolder(e.pool, store.UsageFolderOptions{
		ParentTimeout: 30 * time.Second,
		LaneTimeout:   30 * time.Second,
		LaneLimit:     limit,
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			attempts = append(attempts, ids...)
			if interruptBatch {
				if len(ids) > 1 {
					return 0, errors.New("force run-by-run retry")
				}
				if completed != uuid.Nil {
					cancelFirstPass()
					return 0, ctx.Err()
				}
			}
			n, err := e.realMaterialize(ctx, ids)
			if interruptBatch && err == nil && n == 1 {
				completed = ids[0]
			}
			return n, err
		},
	})

	// A full batch advances the cursor to its oldest candidate even if the database's
	// 2,000-row window is full. Complete one retry, then interrupt with two still pending.
	old := seed(limit, 2)
	if _, err := f.Pass(firstPass); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pass 1: got %v, want context cancellation", err)
	}
	interruptBatch = false
	if len(attempts) != len(old)+2 || !containsID(old, completed) {
		t.Fatalf("Pass 1 attempted %v and completed %s, want a batch of %v and one completed retry", attempts, completed, old)
	}
	var pending []uuid.UUID
	for _, r := range old {
		if r == completed {
			e.wantFresh(t, "first retry", r)
		} else {
			if e.isFresh(t, r) {
				t.Fatalf("Pass 1 unexpectedly folded %s", r)
			}
			pending = append(pending, r)
		}
	}

	// Both new runs are just below the cursor and ahead of pre-existing runs. Pass 2
	// must spend two slots on pending retries and the last slot on the newer new run.
	fresh := seed(2, 0)
	attempts = nil
	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 2: %v", err)
	}
	if len(attempts) != limit || !containsID(attempts, pending[0]) || !containsID(attempts, pending[1]) || !containsID(attempts, fresh[1]) {
		t.Fatalf("Pass 2 attempted %v, want retries %v and newest run %s within LaneLimit=%d", attempts, pending, fresh[1], limit)
	}
	for _, r := range pending {
		e.wantFresh(t, "retried run", r)
	}
	e.wantFresh(t, "remaining allowance", fresh[1])
	if e.isFresh(t, fresh[0]) {
		t.Fatal("the lane took a second new run: retries were not charged against its allowance")
	}

	// Pass 3: the rest of the new work follows on the next tick.
	passUntil(t, f, 4, func() bool { return e.isFresh(t, fresh[0]) && e.isFresh(t, fresh[1]) })
}

// Both lanes run in a read-only transaction with a server-side statement_timeout of one lane
// budget, and lane order alternates between Passes.
type recordingDB struct {
	store.UsageFolderDB
	mu     sync.Mutex
	execs  []string
	ro     []bool
	lane   string   // the lane of the Pass in progress, set through OnLane
	lanes  []string // the lane active at each BeginTx, failed begins included
	failTx atomic.Bool
	// failOnly, when set, limits failTx to the BeginTx of that lane (guarded by mu).
	failOnly string
}

// OnLane is the UsageFolderOptions.OnLane hook of a folder built over this db.
func (d *recordingDB) OnLane(lane string) {
	d.mu.Lock()
	d.lane = lane
	d.mu.Unlock()
}

// beginCount is how many begins have been recorded; lanesSince(mark) are the lanes after it.
func (d *recordingDB) beginCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.lanes)
}

func (d *recordingDB) lanesSince(mark int) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.lanes[mark:])
}

func wantLanes(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: transactions begun by lanes %v, want %v", label, got, want)
	}
}

type recordingTx struct {
	pgx.Tx
	db *recordingDB
}

func (d *recordingDB) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	d.mu.Lock()
	d.lanes = append(d.lanes, d.lane)
	failLane := d.failOnly == "" || d.failOnly == d.lane
	d.mu.Unlock()
	if d.failTx.Load() && failLane {
		return nil, errors.New("injected begin failure")
	}
	tx, err := d.UsageFolderDB.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.ro = append(d.ro, o.AccessMode == pgx.ReadOnly)
	d.mu.Unlock()
	return &recordingTx{Tx: tx, db: d}, nil
}

func (t *recordingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.db.mu.Lock()
	t.db.execs = append(t.db.execs, sql)
	t.db.mu.Unlock()
	return t.Tx.Exec(ctx, sql, args...)
}

func TestUsageFolderLaneQueriesAreBoundedAndLanesAlternateLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	db := &recordingDB{UsageFolderDB: e.pool}
	var mu sync.Mutex
	var order []string
	// The clock jumps past the missing-lane backoff on every read, so an empty traversal never
	// suppresses the next Pass's missing query.
	var clock atomic.Int64
	f := store.NewUsageFolder(db, store.UsageFolderOptions{
		Materialize: e.realMaterialize, // only the lane transactions go through recordingDB
		LaneTimeout: 1500 * time.Millisecond,
		Now:         func() time.Time { return time.Unix(0, 0).Add(time.Duration(clock.Add(1)) * time.Hour) },
		OnLane:      func(l string) { db.OnLane(l); mu.Lock(); order = append(order, l); mu.Unlock() },
	})
	for i := 0; i < 4; i++ {
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatalf("Pass %d: %v", i, err)
		}
	}
	mu.Lock()
	gotOrder := strings.Join(order, ",")
	mu.Unlock()
	if want := "stale,missing,missing,stale,stale,missing,missing,stale"; gotOrder != want {
		t.Fatalf("lane order = %s, want %s", gotOrder, want)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	// Each lane begins exactly one transaction, so the lanes of the begins are the lane order.
	wantLanes(t, "lane queries", db.lanes, "stale", "missing", "missing", "stale", "stale", "missing", "missing", "stale")
	if len(db.ro) != 8 {
		t.Fatalf("recorded %d read-only flags, want one per begin (8)", len(db.ro))
	}
	if len(db.execs) != 8 {
		t.Fatalf("lane queries ran %d SET statements, want 8 (one per lane per Pass): %v", len(db.execs), db.execs)
	}
	for _, x := range db.execs {
		if x != "SET LOCAL statement_timeout = 1500" {
			t.Fatalf("statement bound = %q, want the 1500ms lane budget", x)
		}
	}
	for _, ro := range db.ro {
		if !ro {
			t.Fatal("a lane query ran in a read-write transaction")
		}
	}
}

// A failing lane query must not spin: the missing lane backs off MissingBackoff, and the stale
// lane keeps its cursor and simply tries again on the next tick. Real failures are returned.
func TestUsageFolderLaneQueryErrorBacksOffMissingLaneLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	db := &recordingDB{UsageFolderDB: e.pool}
	var cmu sync.Mutex
	clock := time.Now()
	f := store.NewUsageFolder(db, store.UsageFolderOptions{
		Materialize: e.realMaterialize,
		Now:         func() time.Time { cmu.Lock(); defer cmu.Unlock(); return clock },
		OnLane:      db.OnLane,
	})
	db.failTx.Store(true)
	mark := db.beginCount()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("Pass with failing lane queries returned nil, want the query error")
	}
	wantLanes(t, "the failing Pass", db.lanesSince(mark), "stale", "missing")
	// Immediately again: the missing lane is backing off, the stale lane tries once more.
	mark = db.beginCount()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("second failing Pass returned nil")
	}
	wantLanes(t, "the second Pass (the missing lane backs off)", db.lanesSince(mark), "stale")
	// After the backoff the missing lane is retried.
	cmu.Lock()
	clock = clock.Add(6 * time.Minute)
	cmu.Unlock()
	mark = db.beginCount()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("third failing Pass returned nil")
	}
	wantLanes(t, "the Pass after the backoff", db.lanesSince(mark), "stale", "missing")
	// And the folder recovers once the database does.
	db.failTx.Store(false)
	r := e.missingRun(t)
	cmu.Lock()
	clock = clock.Add(6 * time.Minute)
	cmu.Unlock()
	passUntil(t, f, 6, func() bool { return e.isFresh(t, r) })
}

// An UNCAPPED missing-lane query (nothing pending, so the lane runs its query on the whole lane
// budget) that fails with less than half a lane budget left at the lane's start says nothing
// about the query, so it must NOT start the MissingBackoff: the next Pass queries again at once.
// (A FAILED capped query never backs off (slow-query-leaves-retry-time in
// TestUsageFolderContendedRetryStillSelectsLiveDB); an empty capped traversal does (missing-no-new-run).)
// The budget is injected through the folder's budget seam, so no wall-clock time decides anything.
func TestUsageFolderLaneQueryErrorAfterRetryDoesNotBackOffLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	const laneTimeout = 30 * time.Second
	db := &recordingDB{UsageFolderDB: e.pool}
	var phase, missingReads atomic.Int32
	a := e.pinnedMissingRuns(t, 1)[0]
	f := store.NewUsageFolder(db, store.UsageFolderOptions{
		ParentTimeout: 60 * time.Second,
		LaneTimeout:   laneTimeout,
		Now:           func() time.Time { return time.Unix(1_700_000_000, 0) }, // frozen: never passes the backoff
		OnLane:        db.OnLane,
		Materialize:   e.realMaterialize,
	})
	store.SetBudgetHookForTest(f, func(_ context.Context, site string) time.Duration {
		if phase.Load() == 2 && site == "missingQuery" {
			missingReads.Add(1)
			return laneTimeout/2 - time.Millisecond // just under half a lane at the lane's start
		}
		return laneTimeout
	})

	// Pass 1: healthy. The missing lane finds and folds run a, so a whole traversal found something
	// and no backoff starts; nothing is left pending.
	phase.Store(1)
	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 1: %v", err)
	}
	e.wantFresh(t, "run a folded in Pass 1", a)
	if r := f.RetryMissingForTest(); len(r) != 0 {
		t.Fatalf("retry queue after Pass 1 = %v, want empty", r)
	}

	// Pass 2: the missing lane runs first (lanes alternate) with nothing pending, so its query is
	// uncapped; it fails with just under half a lane budget read at its start.
	phase.Store(2)
	db.failTx.Store(true)
	mark := db.beginCount()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("Pass 2 with failing lane queries returned nil, want the query error")
	}
	if got := missingReads.Load(); got != 1 {
		t.Fatalf("missing-query budget reads in Pass 2 = %d, want exactly 1", got)
	}
	// Non-vacuity: the missing lane reached its (failing) query, then the stale lane.
	wantLanes(t, "Pass 2", db.lanesSince(mark), "missing", "stale")

	// Pass 3, same frozen clock: no backoff was started, so both lanes query again.
	phase.Store(3)
	mark = db.beginCount()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("Pass 3 with failing lane queries returned nil")
	}
	wantLanes(t, "Pass 3 (a failure of an uncapped query that began with under half a lane budget must not back off)", db.lanesSince(mark), "stale", "missing")
}

// What this proves: with sequential scans disabled and the generic plan forced, the missing-lane
// query's window over runs is planned through idx_runs_usage_fold_missing (migration 00550), i.e.
// the index exists and the query's predicate implies the partial index. It does NOT prove the
// default planner picks that plan: at this fixture's scale a sequential scan is legitimately
// cheaper. The window size MUST stay a SQL literal (asserted below as text): as a parameter the
// generic plan flips to a hash anti join that seq-scans run_usage_fold_state at steady state
// (a DBA measurement on a 1M-run seed, not asserted by this test).
func TestUsageFolderMissingQueryPlanLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	const rows = 6000
	foldIIDMu.Lock()
	base := foldIIDNext
	foldIIDNext += rows + 1
	foldIIDMu.Unlock()

	tx, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // the seeded runs and the ANALYZE vanish
	if _, err := tx.Exec(e.ctx, `INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, usage_refolded, created_at)
		SELECT gen_random_uuid(), $1, $2, $3 + g, 't', 'd',
		       CASE WHEN g % 4 = 0 THEN 'running' ELSE 'completed' END, true, now() - g * interval '1 second'
		FROM generate_series(1, $4::int) g`, e.userID, e.repoID, base, rows); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mustExecTx(e.ctx, t, tx, `ANALYZE runs`)
	mustExecTx(e.ctx, t, tx, `SET LOCAL plan_cache_mode = force_generic_plan`)
	mustExecTx(e.ctx, t, tx, `SET LOCAL enable_seqscan = off`)
	// PREPARE is session state and survives the rollback on a pooled connection: use a name unique
	// to this run and deallocate it before the rollback (defers run last-in first-out).
	stmt := "fold_missing_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	mustExecTx(e.ctx, t, tx, "PREPARE "+stmt+" AS "+store.ListMissingRunUsageFoldRunsSQL)
	defer func() { _, _ = tx.Exec(context.Background(), "DEALLOCATE "+stmt) }()
	prows, err := tx.Query(e.ctx, `EXPLAIN EXECUTE `+stmt+`('9999-12-31 00:00:00+00', 'ffffffff-ffff-ffff-ffff-ffffffffffff', '{}', 100)`, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer prows.Close()
	var sb strings.Builder
	for prows.Next() {
		var line string
		if err := prows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		sb.WriteString(line + "\n")
	}
	if err := prows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := sb.String()
	if !strings.Contains(plan, "idx_runs_usage_fold_missing") {
		t.Errorf("missing-lane query does not use idx_runs_usage_fold_missing:\n%s", plan)
	}
	if regexp.MustCompile(`Seq Scan on runs(\s|$)`).MatchString(plan) {
		t.Errorf("missing-lane query scans runs sequentially:\n%s", plan)
	}
	if !strings.Contains(store.ListMissingRunUsageFoldRunsSQL, "LIMIT 2000") {
		t.Error("the window size is no longer the literal LIMIT 2000")
	}
}

// kickFixture holds the folder's materializer semaphore with a kick of a sentinel run that is
// not in the database, until release is called. The kick ignores ctx on purpose: it models a
// materializer call that is busy for longer than a lane budget.
type kickFixture struct {
	f       *store.UsageFolder
	release func()
	done    chan struct{}
	frozen  time.Time // the folder's frozen clock
}

// startKick builds a folder (LaneTimeout 30s, ParentTimeout 60s, LaneLimit 1, frozen clock),
// lets setup install hooks before any Notify, starts the kick and waits until it holds the
// semaphore. inner handles every materializer call that is not the kick.
func (e *foldEnv) startKick(t *testing.T, inner func(ctx context.Context, ids []uuid.UUID) (int64, error), setup func(f *store.UsageFolder, releaseKick func())) *kickFixture {
	t.Helper()
	return e.startKickWith(t, kickOpts{parent: 60 * time.Second, lane: 30 * time.Second, limit: 1}, inner, setup)
}

// kickOpts configures startKickWith: the folder's ParentTimeout, LaneTimeout and LaneLimit, an
// optional db to run the folder over (default: the pool) and an optional OnLane hook.
type kickOpts struct {
	parent, lane time.Duration
	limit        int32
	db           store.UsageFolderDB
	onLane       func(lane string)
}

func (e *foldEnv) startKickWith(t *testing.T, o kickOpts, inner func(ctx context.Context, ids []uuid.UUID) (int64, error), setup func(f *store.UsageFolder, releaseKick func())) *kickFixture {
	t.Helper()
	k := uuid.New()
	entered := make(chan struct{})
	kickRelease := make(chan struct{})
	var once sync.Once
	releaseKick := func() { once.Do(func() { close(kickRelease) }) }
	frozen := time.Now()
	kf := &kickFixture{release: releaseKick, done: make(chan struct{}), frozen: frozen}
	var db store.UsageFolderDB = e.pool
	if o.db != nil {
		db = o.db
	}
	kf.f = store.NewUsageFolder(db, store.UsageFolderOptions{
		ParentTimeout: o.parent,
		LaneTimeout:   o.lane,
		LaneLimit:     o.limit,
		OnLane:        o.onLane,
		Now:           func() time.Time { return frozen },
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			if len(ids) == 1 && ids[0] == k {
				close(entered)
				<-kickRelease
				return 0, nil
			}
			return inner(ctx, ids)
		},
		OnFolded: func(id uuid.UUID, _ int64, _ error) {
			if id == k {
				close(kf.done)
			}
		},
	})
	t.Cleanup(func() {
		releaseKick()
		wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := kf.f.Wait(wctx); err != nil {
			t.Errorf("folder Wait: %v", err)
		}
	})
	if setup != nil {
		setup(kf.f, releaseKick)
	}
	kf.f.Notify(k, "completed")
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the kick never reached the materializer")
	}
	return kf
}

func (kf *kickFixture) waitKickDone(t *testing.T) {
	t.Helper()
	select {
	case <-kf.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the kick never finished")
	}
}

// pinnedMissingRuns creates n missing runs whose created_at is above every eligible run's, in
// creation order (the last one returned is the newest).
func (e *foldEnv) pinnedMissingRuns(t *testing.T, n int) []uuid.UUID {
	t.Helper()
	var base time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT GREATEST(now(), max(created_at)) FROM runs
		WHERE status IN ('completed','failed','cancelled') AND kind <> 'chat' AND usage_refolded
		  AND created_at < TIMESTAMPTZ '9999-12-31 00:00:00+00'`).Scan(&base); err != nil {
		t.Fatalf("find newest eligible run: %v", err)
	}
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = e.missingRun(t)
	}
	mustExec(e.ctx, t, e.pool, `UPDATE runs r SET created_at = $1::timestamptz + x.ord * interval '1 second'
		FROM unnest($2::uuid[]) WITH ORDINALITY AS x(id, ord) WHERE r.id = x.id`, base, ids)
	return ids
}

// A single run whose fold found the materializer busy (a kick held it past the lane's end) was
// never attempted: it is queued for subsequent ticks, not skipped for the TTL, and goes first.
func TestUsageFolderBusySingleRunRetriedNextTickLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	ids := e.pinnedMissingRuns(t, 2) // Y, then X: X is the newest
	y, x := ids[0], ids[1]

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	var mu sync.Mutex
	var order []uuid.UUID
	kf := e.startKick(t, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
		mu.Lock()
		order = append(order, ids...)
		mu.Unlock()
		return e.realMaterialize(ctx, ids)
	}, func(f *store.UsageFolder, _ func()) {
		store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
			if len(ids) == 1 && ids[0] == x {
				cancel1()
			}
		})
	})

	if _, err := kf.f.Pass(ctx1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pass 1: got %v, want context cancellation", err)
	}
	if !containsID(kf.f.RetryMissingForTest(), x) {
		t.Fatalf("busy run %s is not queued for retry: %v", x, kf.f.RetryMissingForTest())
	}
	if containsID(kf.f.SkippedForTest(), x) {
		t.Fatalf("busy run %s was skipped for the TTL", x)
	}

	kf.release()
	kf.waitKickDone(t)
	mu.Lock()
	order = nil
	mu.Unlock()
	if _, err := kf.f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 2: %v", err)
	}
	mu.Lock()
	got := append([]uuid.UUID(nil), order...)
	mu.Unlock()
	if len(got) == 0 || got[0] != x {
		t.Fatalf("Pass 2 attempted %v, want %s first (y=%s)", got, x, y)
	}
	e.wantFresh(t, "retried busy run", x)
}

// A single run that acquired the materializer late, after waiting behind a kick, has less than
// half a lane budget left when it fails on the deadline: that is not its own fault, so it is
// queued for subsequent ticks instead of skipped for the TTL.
func TestUsageFolderLateMaterializerSlotNotSkippedLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	x := e.pinnedMissingRuns(t, 1)[0]
	const laneTimeout = 30 * time.Second

	type read struct {
		site     string
		value    time.Duration
		observed bool
	}
	var (
		mu           sync.Mutex
		reads        []read
		waitObserved atomic.Bool
		phase        atomic.Int32
	)
	phase.Store(1)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	kf := e.startKick(t, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
		if phase.Load() == 1 && len(ids) == 1 && ids[0] == x {
			cancel1()
			return 0, ctx.Err()
		}
		return e.realMaterialize(ctx, ids)
	}, func(f *store.UsageFolder, releaseKick func()) {
		store.SetBudgetHookForTest(f, func(_ context.Context, site string) time.Duration {
			obs := waitObserved.Load()
			v := laneTimeout
			if obs {
				v = laneTimeout/2 - time.Millisecond
			}
			mu.Lock()
			reads = append(reads, read{site, v, obs})
			mu.Unlock()
			return v
		})
		store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
			if len(ids) == 1 && ids[0] == x {
				waitObserved.Store(true)
				releaseKick()
			}
		})
	})

	if _, err := kf.f.Pass(ctx1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pass 1: got %v, want context cancellation", err)
	}
	if containsID(kf.f.SkippedForTest(), x) {
		t.Errorf("late run %s was skipped for the TTL", x)
	}
	mu.Lock()
	var fold []read
	for _, r := range reads {
		if r.site == "fold" {
			fold = append(fold, r)
		}
	}
	mu.Unlock()
	if len(fold) != 1 || !fold[0].observed || fold[0].value >= laneTimeout/2 {
		t.Errorf("fold budget reads in Pass 1 = %+v, want exactly one taken after the wait with less than half a lane", fold)
	}
	if !containsID(kf.f.RetryMissingForTest(), x) {
		t.Errorf("late run %s is not queued for retry: %v", x, kf.f.RetryMissingForTest())
	}

	kf.waitKickDone(t)
	phase.Store(2)
	if _, err := kf.f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 2: %v", err)
	}
	e.wantFresh(t, "retried late run", x)
}

// cancelOnRollbackDB cancels a context when the n-th read transaction it began ends, which is
// after that lane's query returned its rows and before the lane folds them.
type cancelOnRollbackDB struct {
	store.UsageFolderDB
	cancel   context.CancelFunc
	cancelAt int32
	rollback atomic.Int32
}

type cancelOnRollbackTx struct {
	pgx.Tx
	db *cancelOnRollbackDB
}

func (d *cancelOnRollbackDB) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.UsageFolderDB.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	return &cancelOnRollbackTx{Tx: tx, db: d}, nil
}

func (t *cancelOnRollbackTx) Rollback(ctx context.Context) error {
	err := t.Tx.Rollback(ctx)
	if t.db.rollback.Add(1) == t.db.cancelAt {
		t.db.cancel()
	}
	return err
}

// A ctx that is already done when the fold reaches the materializer must not take the free
// semaphore: the run was never attempted, so it is queued for subsequent ticks, not skipped.
func TestUsageFolderCancelledBeforeAcquireQueuesNotSkipsLiveDB(t *testing.T) {
	e := newFolderEnv(t)
	x := e.pinnedMissingRuns(t, 1)[0]

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	// Tick 1 runs the stale lane (its read transaction ends first), then the missing lane.
	db := &cancelOnRollbackDB{UsageFolderDB: e.pool, cancel: cancel1, cancelAt: 2}
	frozen := time.Now()
	var mu sync.Mutex
	var calls []uuid.UUID
	f := store.NewUsageFolder(db, store.UsageFolderOptions{
		ParentTimeout: 60 * time.Second,
		LaneTimeout:   30 * time.Second,
		LaneLimit:     1,
		Now:           func() time.Time { return frozen },
		Materialize: func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			mu.Lock()
			calls = append(calls, ids...)
			mu.Unlock()
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return e.realMaterialize(ctx, ids)
		},
	})

	if _, err := f.Pass(ctx1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pass 1: got %v, want context cancellation", err)
	}
	mu.Lock()
	if containsID(calls, x) {
		t.Errorf("the materializer was called for %s with a cancelled ctx: %v", x, calls)
	}
	mu.Unlock()
	if containsID(f.SkippedForTest(), x) {
		t.Errorf("run %s was skipped for the TTL", x)
	}
	if !containsID(f.RetryMissingForTest(), x) {
		t.Errorf("run %s is not queued for retry: %v", x, f.RetryMissingForTest())
	}

	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("Pass 2: %v", err)
	}
	e.wantFresh(t, "retried run", x)
}

// Issue #4778: a retry a busy or slow materializer keeps cutting short must not stop the lane
// from selecting fresh work. Each lane runs its fresh query first, then its pending retries, then
// folds the fresh ids (see UsageFolder.Pass), and every subtest below asserts, through the
// selected hook, that the lane's query returned the intended run IN the tick it is asserted for.

// selectedLog records the id lists each lane's fresh query returned (SetSelectedHookForTest).
type selectedLog struct {
	mu sync.Mutex
	ev []selectedEvent
}

type selectedEvent struct {
	lane string
	ids  []uuid.UUID
}

func (s *selectedLog) hook(lane string, ids []uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ev = append(s.ev, selectedEvent{lane, ids})
}

// take returns what lane's queries returned since the last take (one list per query) and clears
// the log of every lane.
func (s *selectedLog) take(lane string) [][]uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]uuid.UUID
	for _, ev := range s.ev {
		if ev.lane == lane {
			out = append(out, ev.ids)
		}
	}
	s.ev = nil
	return out
}

// laneCalls records the materializer calls (other than the kick's) by the lane that made them.
type laneCalls struct {
	mu    sync.Mutex
	lane  string
	calls []laneCall
}

type laneCall struct {
	lane string
	ids  []uuid.UUID
}

func (c *laneCalls) onLane(l string) {
	c.mu.Lock()
	c.lane = l
	c.mu.Unlock()
}

func (c *laneCalls) record(ids []uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, laneCall{c.lane, slices.Clone(ids)})
}

// take returns lane's calls since the last take and clears the log of every lane.
func (c *laneCalls) take(lane string) [][]uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out [][]uuid.UUID
	for _, call := range c.calls {
		if call.lane == lane {
			out = append(out, call.ids)
		}
	}
	c.calls = nil
	return out
}

// contendedFix is a kick fixture whose folder also records the fresh queries (sel), the
// materializer calls per lane (calls) and the lane of every transaction (db).
type contendedFix struct {
	*kickFixture
	db    *recordingDB
	sel   *selectedLog
	calls *laneCalls
}

// startContended builds the fixture of these tests: ParentTimeout 10s, LaneTimeout lane,
// LaneLimit limit, the semaphore held by a kick. inner (default: the real materializer) handles
// every call but the kick's; setup installs more hooks before the kick starts.
func (e *foldEnv) startContended(t *testing.T, limit int32, lane time.Duration, inner func(ctx context.Context, ids []uuid.UUID) (int64, error), setup func(f *store.UsageFolder, releaseKick func())) *contendedFix {
	t.Helper()
	return e.startContendedOver(t, limit, lane, nil, inner, setup)
}

// startContendedOver is startContended with the folder running over wrap(c.db) instead of c.db
// itself (nil: c.db), so a test can decorate the lane transactions.
func (e *foldEnv) startContendedOver(t *testing.T, limit int32, lane time.Duration, wrap func(rec *recordingDB) store.UsageFolderDB, inner func(ctx context.Context, ids []uuid.UUID) (int64, error), setup func(f *store.UsageFolder, releaseKick func())) *contendedFix {
	t.Helper()
	c := &contendedFix{db: &recordingDB{UsageFolderDB: e.pool}, sel: &selectedLog{}, calls: &laneCalls{}}
	if inner == nil {
		inner = e.realMaterialize
	}
	var db store.UsageFolderDB = c.db
	if wrap != nil {
		db = wrap(c.db)
	}
	c.kickFixture = e.startKickWith(t, kickOpts{
		parent: 10 * time.Second, lane: lane, limit: limit, db: db,
		onLane: func(l string) { c.db.OnLane(l); c.calls.onLane(l) },
	}, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
		c.calls.record(ids)
		return inner(ctx, ids)
	}, func(f *store.UsageFolder, releaseKick func()) {
		store.SetSelectedHookForTest(f, c.sel.hook)
		if setup != nil {
			setup(f, releaseKick)
		}
	})
	return c
}

// staleRunWithID is a stale run (terminal, usage written) with the given id.
func (e *foldEnv) staleRunWithID(t *testing.T, id uuid.UUID) {
	t.Helper()
	mustExec(e.ctx, t, e.pool,
		`INSERT INTO runs (id, user_id, repo_id, issue_iid, issue_title, issue_description, status, usage_refolded)
		 VALUES ($1, $2, $3, $4, 't', 'd', 'completed', true)`, id, e.userID, e.repoID, e.nextIID())
	if err := e.upsert(t, e.q, id, "s1", "m1", 0, 1000); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	e.wantState(t, "staleRunWithID", id, true, true)
}

// newMissingRun creates a missing run on the eligible side of f's missing-lane cursor: the query
// takes runs strictly before (created_at, id) of the cursor, so when the cursor sits on the oldest
// run a full tick took, the new run is 500ms older than it; when the traversal restarted (the
// window was short), pinnedMissingRuns is newer than every eligible run.
func (e *foldEnv) newMissingRun(t *testing.T, f *store.UsageFolder) uuid.UUID {
	t.Helper()
	c, _ := f.MissingCursorForTest()
	if c.Year() == 9999 {
		return e.pinnedMissingRuns(t, 1)[0]
	}
	r := e.missingRun(t)
	mustExec(e.ctx, t, e.pool, `UPDATE runs SET created_at = $1::timestamptz - interval '500 milliseconds' WHERE id = $2`, c, r)
	return r
}

// laneKit gives the subtests one retained run and one later run in a lane, whichever the lane.
type laneKit struct {
	e    *foldEnv
	name string // "stale" or "missing"
	r    uuid.UUID
}

// retained creates the run that the first tick will leave pending. A stale one gets a random
// zero-prefixed id (so a stale cursor from the start meets it first) whose last byte is not 0xff,
// so that newRun can derive the next id.
func (k *laneKit) retained(t *testing.T) uuid.UUID {
	t.Helper()
	if k.name == "stale" {
		for {
			if k.r = lowRunID(); k.r[15] != 0xff {
				break
			}
		}
		k.e.staleRunWithID(t, k.r)
	} else {
		k.r = k.e.pinnedMissingRuns(t, 1)[0]
	}
	return k.r
}

// newRun creates a run the lane's query meets after the retained one: a stale lane's next run_id
// (retained + 1 in the last byte, above a cursor that sits on the retained run), a missing lane's
// run on the eligible side of the cursor.
func (k *laneKit) newRun(t *testing.T, f *store.UsageFolder) uuid.UUID {
	t.Helper()
	if k.name == "stale" {
		n := k.r
		n[15]++
		k.e.staleRunWithID(t, n)
		return n
	}
	return k.e.newMissingRun(t, f)
}

func (k *laneKit) pending(f *store.UsageFolder) []uuid.UUID {
	if k.name == "stale" {
		return f.RetryStaleForTest()
	}
	return f.RetryMissingForTest()
}

func passNoErr(t *testing.T, f *store.UsageFolder, label string) {
	t.Helper()
	if _, err := f.Pass(context.Background()); err != nil {
		t.Fatalf("%s: Pass: %v", label, err)
	}
}

func wantIDs(t *testing.T, label string, got []uuid.UUID, want ...uuid.UUID) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want exactly %v", label, got, want)
	}
}

// wantSelected checks that a lane's queries since the last take were exactly one, returning want.
func wantSelected(t *testing.T, label string, got [][]uuid.UUID, want ...uuid.UUID) {
	t.Helper()
	if len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("%s: the lane's fresh queries returned %v, want exactly one returning %v", label, got, want)
	}
}

func wantNoSkips(t *testing.T, label string, f *store.UsageFolder) {
	t.Helper()
	if s := f.SkippedForTest(); len(s) != 0 {
		t.Fatalf("%s: skipped = %v, want none", label, s)
	}
}

// slowQueryDB makes the read transaction of target's lane slow once armed: its query blocks until
// its ctx is done, and its rollback sleeps up to 1.5s unless the ctx given to Rollback ends first
// (the real rollback then runs on a fresh ctx, so the pooled connection is never left in a
// transaction). It records the deadline of the Rollback ctx and when the lane started.
type slowQueryDB struct {
	store.UsageFolderDB
	target string
	armed  atomic.Bool

	mu         sync.Mutex
	lane       string
	laneStart  time.Time // when the target lane's OnLane fired last
	rollbacks  int
	rollbackDL time.Time // deadline of the ctx passed to the slow transaction's Rollback (zero: none)
}

func (d *slowQueryDB) OnLane(lane string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lane = lane
	if lane == d.target {
		d.laneStart = time.Now()
	}
}

func (d *slowQueryDB) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.UsageFolderDB.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	slow := d.armed.Load() && d.lane == d.target
	d.mu.Unlock()
	if !slow {
		return tx, nil
	}
	return &slowQueryTx{Tx: tx, db: d}, nil
}

type slowQueryTx struct {
	pgx.Tx
	db *slowQueryDB
}

func (t *slowQueryTx) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (t *slowQueryTx) Rollback(ctx context.Context) error {
	dl, _ := ctx.Deadline()
	t.db.mu.Lock()
	t.db.rollbacks++
	t.db.rollbackDL = dl
	t.db.mu.Unlock()
	select {
	case <-time.After(1500 * time.Millisecond):
	case <-ctx.Done():
	}
	bg, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return t.Tx.Rollback(bg)
}

// halfLaneQueryDB makes every lane query of target's transaction take half a lane once armed: the
// query waits delay, or fails with its ctx's error when that ends first (counted in timedOut), and
// otherwise runs for real (counted in completed). The delay is longer than a capped query phase (a
// quarter of the lane) and shorter than an uncapped one, so a capped query always times out and an
// uncapped one always completes.
type halfLaneQueryDB struct {
	store.UsageFolderDB // the recordingDB
	rec                 *recordingDB
	target              string
	delay               time.Duration
	armed               atomic.Bool
	timedOut, completed atomic.Int32
}

func (d *halfLaneQueryDB) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.UsageFolderDB.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	d.rec.mu.Lock()
	slow := d.armed.Load() && d.rec.lane == d.target
	d.rec.mu.Unlock()
	if !slow {
		return tx, nil
	}
	return &halfLaneQueryTx{Tx: tx, db: d}, nil
}

type halfLaneQueryTx struct {
	pgx.Tx
	db *halfLaneQueryDB
}

func (t *halfLaneQueryTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	select {
	case <-time.After(t.db.delay):
	case <-ctx.Done():
		t.db.timedOut.Add(1)
		return nil, ctx.Err()
	}
	rows, err := t.Tx.Query(ctx, sql, args...)
	if err == nil {
		t.db.completed.Add(1)
	}
	return rows, err
}

// waitLog records the id sets materialize found the semaphore busy for (the wait hook).
type waitLog struct {
	mu   sync.Mutex
	seen [][]uuid.UUID
}

func (w *waitLog) hook(ids []uuid.UUID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, slices.Clone(ids))
}

func (w *waitLog) take() [][]uuid.UUID {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.seen
	w.seen = nil
	return out
}

func TestUsageFolderContendedRetryStillSelectsLiveDB(t *testing.T) {
	const lane = time.Second
	// The missing-lane window includes already-folded runs. On the shared LiveDB, a
	// successful query with no candidates can still return a full window and continue
	// the traversal instead of backing off. Keep the real lane queries on a small
	// private database so unrelated rows also can't consume the capped query budget.
	ctx, pool := capPrivateDB(t)

	// A kick holds the materializer for the whole of two ticks: the retained run's retry is busy
	// in tick 2, and the lane must still select (and queue) the run that appeared after tick 1.
	for _, name := range []string{"stale", "missing"} {
		t.Run(name, func(t *testing.T) {
			e := newFolderEnvOn(t, ctx, pool)
			k := &laneKit{e: e, name: name}
			c := e.startContended(t, 3, lane, nil, nil)
			r := k.retained(t)

			passNoErr(t, c.f, "tick 1")
			wantSelected(t, "tick 1", c.sel.take(name), r)
			wantIDs(t, "pending after tick 1", k.pending(c.f), r)
			wantNoSkips(t, "tick 1", c.f)

			n := k.newRun(t, c.f)
			passNoErr(t, c.f, "tick 2")
			wantSelected(t, "tick 2", c.sel.take(name), n)
			if p := k.pending(c.f); len(p) != 2 || !containsID(p, r) || !containsID(p, n) {
				t.Fatalf("pending after tick 2 = %v, want both the retained %s and the new %s", p, r, n)
			}
			wantNoSkips(t, "tick 2", c.f)

			c.release()
			c.waitKickDone(t)
			c.calls.take(name)
			passUntil(t, c.f, e.passBound(t), func() bool { return e.isFresh(t, r) && e.isFresh(t, n) })
			// Retries go first: the lane's first materializer call is the run that has waited longest.
			calls := c.calls.take(name)
			if len(calls) == 0 || !slices.Equal(calls[0], []uuid.UUID{r}) {
				t.Fatalf("the %s lane's materializer calls = %v, want the retained run %s first", name, calls, r)
			}
		})
	}

	// The retry acquires the materializer with less than half a lane left and runs out of time:
	// not its own fault, so it stays queued, and it goes BEHIND the run selected in the same tick,
	// which then gets the lane's first materializer call on the next one.
	t.Run("late-acquire", func(t *testing.T) {
		e := newFolderEnvOn(t, ctx, pool)
		k := &laneKit{e: e, name: "missing"}
		r := k.retained(t)
		var phase atomic.Int32
		var waitObserved atomic.Bool
		phase.Store(1)
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		c := e.startContended(t, 3, lane, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			if len(ids) == 1 && ids[0] == r {
				switch phase.Load() {
				case 1:
					cancel1()
					return 0, ctx.Err()
				case 2:
					<-ctx.Done()
					return 0, ctx.Err()
				}
			}
			return e.realMaterialize(ctx, ids)
		}, func(f *store.UsageFolder, releaseKick func()) {
			store.SetBudgetHookForTest(f, func(_ context.Context, site string) time.Duration {
				if (site == "retry" && phase.Load() == 2) || (site == "fold" && waitObserved.Load() && phase.Load() == 1) {
					return lane/2 - time.Millisecond
				}
				return lane
			})
			store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
				if len(ids) == 1 && ids[0] == r && phase.Load() == 1 {
					waitObserved.Store(true)
					releaseKick()
				}
			})
		})

		// Tick 1: the retained run is cut short by a cancel just after it got the materializer.
		if _, err := c.f.Pass(ctx1); !errors.Is(err, context.Canceled) {
			t.Fatalf("tick 1: got %v, want context cancellation", err)
		}
		wantSelected(t, "tick 1", c.sel.take("missing"), r)
		wantIDs(t, "pending after tick 1", c.f.RetryMissingForTest(), r)
		wantNoSkips(t, "tick 1", c.f)
		c.waitKickDone(t)

		n := k.newRun(t, c.f)
		phase.Store(2)
		passNoErr(t, c.f, "tick 2")
		wantSelected(t, "tick 2", c.sel.take("missing"), n)
		wantIDs(t, "pending after tick 2", c.f.RetryMissingForTest(), n, r)
		wantNoSkips(t, "tick 2", c.f)

		phase.Store(3)
		c.calls.take("missing")
		passNoErr(t, c.f, "tick 3")
		calls := c.calls.take("missing")
		if len(calls) < 2 || !slices.Equal(calls[0], []uuid.UUID{n}) || !slices.Equal(calls[1], []uuid.UUID{r}) {
			t.Fatalf("tick 3 materializer calls = %v, want %s then %s", calls, n, r)
		}
		e.wantFresh(t, "new run", n)
		e.wantFresh(t, "retained run", r)
	})

	// The retry acquires the materializer with a full budget, still runs out of time (it takes the
	// whole lane): it IS the run's own fault, so it is skipped, and the run selected in the same
	// tick is queued, unattempted, for the next one.
	t.Run("acquire-runs-long", func(t *testing.T) {
		e := newFolderEnvOn(t, ctx, pool)
		k := &laneKit{e: e, name: "missing"}
		r := k.retained(t)
		var phase atomic.Int32
		phase.Store(1)
		c := e.startContended(t, 3, lane, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
			if len(ids) == 1 && ids[0] == r && phase.Load() == 2 {
				<-ctx.Done()
				time.Sleep(300 * time.Millisecond)
				return 0, ctx.Err()
			}
			return e.realMaterialize(ctx, ids)
		}, func(f *store.UsageFolder, releaseKick func()) {
			store.SetBudgetHookForTest(f, func(context.Context, string) time.Duration { return lane })
			store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
				if len(ids) == 1 && ids[0] == r && phase.Load() == 2 {
					releaseKick()
				}
			})
		})

		passNoErr(t, c.f, "tick 1")
		wantSelected(t, "tick 1", c.sel.take("missing"), r)
		wantIDs(t, "pending after tick 1", c.f.RetryMissingForTest(), r)

		n := k.newRun(t, c.f)
		phase.Store(2)
		passNoErr(t, c.f, "tick 2")
		wantSelected(t, "tick 2", c.sel.take("missing"), n)
		if !slices.Contains(c.f.SkippedForTest(), r) {
			t.Fatalf("the retained run %s was not skipped: skipped = %v", r, c.f.SkippedForTest())
		}
		wantIDs(t, "pending after tick 2", c.f.RetryMissingForTest(), n)
		passUntil(t, c.f, e.passBound(t), func() bool { return e.isFresh(t, n) })
	})

	// The lane's query is slow (it blocks until its context is done) and so is its rollback: the
	// query phase and its cleanup are bounded by a quarter of the lane, so the pending retries
	// still start with a live lane context.
	t.Run("slow-query-leaves-retry-time", func(t *testing.T) {
		e := newFolderEnvOn(t, ctx, pool)
		const slowLane = 2 * time.Second
		ids := e.pinnedMissingRuns(t, 2)
		db := &slowQueryDB{UsageFolderDB: e.pool, target: "missing"}
		pass1, cancelPass1 := context.WithCancel(context.Background())
		defer cancelPass1()
		var phase atomic.Int32
		phase.Store(1)
		type entry struct {
			ids  []uuid.UUID
			live bool
			at   time.Time
		}
		var mu sync.Mutex
		var entries []entry
		f := store.NewUsageFolder(db, store.UsageFolderOptions{
			ParentTimeout: 20 * time.Second,
			LaneTimeout:   slowLane,
			LaneLimit:     3,
			Now:           func() time.Time { return time.Unix(1_700_000_000, 0) },
			OnLane:        db.OnLane,
			Materialize: func(ctx context.Context, batch []uuid.UUID) (int64, error) {
				switch phase.Load() {
				case 1:
					if len(batch) > 1 {
						cancelPass1() // the batch is interrupted: both runs are remembered for a retry
						return 0, ctx.Err()
					}
				case 2:
					mu.Lock()
					entries = append(entries, entry{slices.Clone(batch), ctx.Err() == nil, time.Now()})
					mu.Unlock()
				}
				return e.realMaterialize(ctx, batch)
			},
		})
		if _, err := f.Pass(pass1); !errors.Is(err, context.Canceled) {
			t.Fatalf("Pass 1: got %v, want context cancellation", err)
		}
		if p := f.RetryMissingForTest(); len(p) != 2 || !containsID(p, ids...) {
			t.Fatalf("retry queue after Pass 1 = %v, want both of %v", p, ids)
		}

		// Pass 2 (the missing lane runs first): its query blocks, its rollback would sleep 1.5s.
		phase.Store(2)
		db.armed.Store(true)
		if _, err := f.Pass(context.Background()); err != nil {
			t.Fatalf("Pass 2: %v", err)
		}
		db.mu.Lock()
		rollbacks, rollbackDL, laneStart := db.rollbacks, db.rollbackDL, db.laneStart
		db.mu.Unlock()
		if rollbacks != 1 {
			t.Fatalf("slow transactions rolled back = %d, want 1: the query never ran slow", rollbacks)
		}
		// The rollback ctx ends with the query phase, a quarter of the lane after it started (the
		// slack covers the gap between the OnLane hook and the lane's context, not the lane).
		if rollbackDL.IsZero() || rollbackDL.After(laneStart.Add(slowLane/4+250*time.Millisecond)) {
			t.Fatalf("rollback ctx deadline = %v (lane started %v): not bounded by the quarter of the lane kept for the query phase", rollbackDL, laneStart)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(entries) == 0 {
			t.Fatal("Materialize was never entered in Pass 2: the retries never started")
		}
		for _, en := range entries {
			if !en.live {
				t.Fatalf("Materialize entered for %v with a dead lane context", en.ids)
			}
		}
		t.Logf("lane start to the first retry's Materialize entry: %v (diagnostic only)", entries[0].at.Sub(laneStart))
		for _, r := range ids {
			e.wantFresh(t, "retained run", r)
		}
		// The capped query failed (its quarter of the lane ended), which says nothing about the
		// query, so it must not start the backoff (the clock is frozen: any backoff would show).
		if b := f.MissingBackoffForTest(); !b.IsZero() {
			t.Fatalf("missing backoff = %v after a FAILED capped query, want none", b)
		}
	})

	// An EMPTY capped traversal still starts the missing lane's backoff, and a backed-off lane
	// still retries what is pending: the gate stops only its query.
	t.Run("missing-no-new-run", func(t *testing.T) {
		e := newFolderEnvOn(t, ctx, pool)
		k := &laneKit{e: e, name: "missing"}
		c := e.startContended(t, 3, lane, nil, nil)
		r := k.retained(t)

		passNoErr(t, c.f, "tick 1")
		wantSelected(t, "tick 1", c.sel.take("missing"), r)
		wantIDs(t, "pending after tick 1", c.f.RetryMissingForTest(), r)

		passNoErr(t, c.f, "tick 2")
		wantSelected(t, "tick 2 (the capped query succeeded with no candidates)", c.sel.take("missing"))
		backoff := c.f.MissingBackoffForTest()
		if !backoff.After(c.frozen) {
			t.Fatalf("missing backoff = %v, want it after the frozen clock %v: an empty capped traversal backs off", backoff, c.frozen)
		}
		wantIDs(t, "pending after tick 2", c.f.RetryMissingForTest(), r)

		c.release()
		c.waitKickDone(t)
		mark := c.db.beginCount()
		passNoErr(t, c.f, "tick 3")
		wantLanes(t, "tick 3 (the backed-off missing lane begins no transaction)", c.db.lanesSince(mark), "stale")
		e.wantFresh(t, "retained run", r)
		if got := c.f.MissingBackoffForTest(); !got.Equal(backoff) {
			t.Fatalf("missing backoff changed from %v to %v", backoff, got)
		}
	})

	// A failed uncapped query with a full budget starts the backoff, but the retry that was
	// pending is not held back by it.
	t.Run("missing-backoff-still-retries", func(t *testing.T) {
		e := newFolderEnvOn(t, ctx, pool)
		k := &laneKit{e: e, name: "missing"}
		var phase atomic.Int32
		phase.Store(1)
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		c := e.startContended(t, 1, lane, nil, func(f *store.UsageFolder, _ func()) {
			store.SetBudgetHookForTest(f, func(context.Context, string) time.Duration { return lane })
			store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
				if phase.Load() == 1 && len(ids) == 1 {
					cancel1()
				}
			})
		})
		x := k.retained(t)

		// Tick 1: x is selected, finds the materializer busy and stays pending.
		if _, err := c.f.Pass(ctx1); !errors.Is(err, context.Canceled) {
			t.Fatalf("tick 1: got %v, want context cancellation", err)
		}
		phase.Store(2)
		wantSelected(t, "tick 1", c.sel.take("missing"), x)
		wantIDs(t, "pending after tick 1", c.f.RetryMissingForTest(), x)

		// Tick 2 is the missing lane's retry tick (LaneLimit 1: no query); the kick still holds the
		// materializer, so x stays pending.
		mark := c.db.beginCount()
		passNoErr(t, c.f, "tick 2")
		wantLanes(t, "tick 2 (a retry tick: only the stale lane queries)", c.db.lanesSince(mark), "stale")
		wantIDs(t, "pending after tick 2", c.f.RetryMissingForTest(), x)

		// Tick 3 is its fresh tick: the query fails with a full budget, which starts the backoff.
		c.db.failTx.Store(true)
		mark = c.db.beginCount()
		if _, err := c.f.Pass(context.Background()); err == nil {
			t.Fatal("tick 3 with failing lane queries returned nil")
		}
		wantLanes(t, "tick 3 (a fresh tick: both lanes query)", c.db.lanesSince(mark), "stale", "missing")
		if !c.f.MissingBackoffForTest().After(c.frozen) {
			t.Fatalf("missing backoff = %v, want it after the frozen clock: a failed uncapped query with a full budget backs off", c.f.MissingBackoffForTest())
		}
		wantIDs(t, "pending after tick 3", c.f.RetryMissingForTest(), x)

		// Tick 4: the backoff stops the query, not the retry.
		c.db.failTx.Store(false)
		c.release()
		c.waitKickDone(t)
		mark = c.db.beginCount()
		passNoErr(t, c.f, "tick 4")
		wantLanes(t, "tick 4 (backed off: no missing transaction)", c.db.lanesSince(mark), "stale")
		e.wantFresh(t, "retained run", x)
		wantIDs(t, "pending after tick 4", c.f.RetryMissingForTest())
	})

	// A capped query that times out makes the lane's next query turn uncapped and fresh-only, so a
	// query slower than a quarter of the lane (but not than the lane) still selects new runs while
	// the retry stays queued: tick A (capped) times out and the retry is attempted, tick B
	// (uncapped) selects the new run and attempts no retry, tick C (capped again) goes to the
	// retry first. The kick holds the materializer throughout, so the retry stays queued and the
	// wait hook sees every attempt.
	for _, name := range []string{"stale", "missing"} {
		t.Run("uncapped-fresh-turn-"+name, func(t *testing.T) {
			e := newFolderEnvOn(t, ctx, pool)
			k := &laneKit{e: e, name: name}
			waits := &waitLog{}
			var probe *halfLaneQueryDB
			c := e.startContendedOver(t, 3, lane, func(rec *recordingDB) store.UsageFolderDB {
				probe = &halfLaneQueryDB{UsageFolderDB: rec, rec: rec, target: name, delay: lane / 2}
				return probe
			}, nil, func(f *store.UsageFolder, _ func()) {
				store.SetWaitHookForTest(f, waits.hook)
			})
			r := k.retained(t)

			passNoErr(t, c.f, "tick 1")
			wantSelected(t, "tick 1", c.sel.take(name), r)
			wantIDs(t, "pending after tick 1", k.pending(c.f), r)
			waits.take()

			n := k.newRun(t, c.f)
			probe.armed.Store(true)

			// Tick A (capped: a retry is pending and a query is due): the query outlasts its quarter
			// of the lane and times out; the retry is attempted and finds the materializer busy.
			passNoErr(t, c.f, "tick A")
			if got := c.sel.take(name); len(got) != 0 {
				t.Fatalf("tick A: the lane's capped query returned %v, want it to time out and select nothing", got)
			}
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 1 || done != 0 {
				t.Fatalf("tick A: armed queries timed out = %d, completed = %d, want 1 and 0", to, done)
			}
			if got := waits.take(); len(got) != 1 || !slices.Equal(got[0], []uuid.UUID{r}) {
				t.Fatalf("tick A: the materializer was awaited for %v, want exactly the retry [%s]", got, r)
			}
			wantIDs(t, "pending after tick A", k.pending(c.f), r)
			wantNoSkips(t, "tick A", c.f)

			// Tick B (uncapped, fresh-only): the same slow query now has a whole lane and completes;
			// no retry is attempted and the retry keeps its place ahead of the new run.
			passNoErr(t, c.f, "tick B")
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 1 || done != 1 {
				t.Fatalf("tick B: armed queries timed out = %d, completed = %d in all, want 1 and 1: the query was capped again", to, done)
			}
			wantSelected(t, "tick B", c.sel.take(name), n)
			for _, w := range waits.take() {
				if containsID(w, r) {
					t.Fatalf("tick B: the retained run %s was attempted (awaited the materializer in %v), want a fresh-only tick", r, w)
				}
			}
			wantIDs(t, "pending after tick B", k.pending(c.f), r, n)
			wantNoSkips(t, "tick B", c.f)

			// Tick C (capped again): the query times out and the retries go first.
			passNoErr(t, c.f, "tick C")
			if got := c.sel.take(name); len(got) != 0 {
				t.Fatalf("tick C: the lane's capped query returned %v, want it to time out and select nothing", got)
			}
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 2 || done != 1 {
				t.Fatalf("tick C: armed queries timed out = %d, completed = %d in all, want 2 and 1", to, done)
			}
			if got := waits.take(); len(got) == 0 || !slices.Equal(got[0], []uuid.UUID{r}) {
				t.Fatalf("tick C: the materializer was first awaited for %v, want the retained run [%s] first", got, r)
			}
			wantNoSkips(t, "tick C", c.f)

			probe.armed.Store(false)
			c.release()
			c.waitKickDone(t)
			passUntil(t, c.f, e.passBound(t), func() bool { return e.isFresh(t, r) && e.isFresh(t, n) })
		})
	}

	// The fresh-only turn is a single turn: when its uncapped query is slower than the whole lane
	// and times out too, the next tick is capped again and the retries go first. Only a capped
	// query's timeout may set the flag. The missing lane's failed uncapped query would start its
	// backoff, and with the frozen clock the next query would not be due, hiding the flag; the
	// budget hook makes that query start with a short budget (no backoff), so tick C queries.
	for _, name := range []string{"stale", "missing"} {
		t.Run("uncapped-fresh-turn-timeout-"+name, func(t *testing.T) {
			e := newFolderEnvOn(t, ctx, pool)
			k := &laneKit{e: e, name: name}
			waits := &waitLog{}
			var probe *halfLaneQueryDB
			var shortMissing atomic.Bool
			c := e.startContendedOver(t, 3, lane, func(rec *recordingDB) store.UsageFolderDB {
				probe = &halfLaneQueryDB{UsageFolderDB: rec, rec: rec, target: name, delay: lane / 2}
				return probe
			}, nil, func(f *store.UsageFolder, _ func()) {
				store.SetWaitHookForTest(f, waits.hook)
				store.SetBudgetHookForTest(f, func(_ context.Context, site string) time.Duration {
					if site == "missingQuery" && shortMissing.Load() {
						return 0
					}
					return lane
				})
			})
			r := k.retained(t)

			passNoErr(t, c.f, "tick 1")
			wantSelected(t, "tick 1", c.sel.take(name), r)
			wantIDs(t, "pending after tick 1", k.pending(c.f), r)
			waits.take()

			k.newRun(t, c.f)
			probe.armed.Store(true)

			// Tick A (capped): the query times out at its quarter of the lane and sets the flag.
			passNoErr(t, c.f, "tick A")
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 1 || done != 0 {
				t.Fatalf("tick A: armed queries timed out = %d, completed = %d, want 1 and 0", to, done)
			}
			waits.take()

			// Tick B (uncapped, fresh-only): the query outlasts the whole lane and times out too; the
			// retained run is not attempted.
			probe.delay = 2 * lane
			shortMissing.Store(true)
			passNoErr(t, c.f, "tick B")
			shortMissing.Store(false)
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 2 || done != 0 {
				t.Fatalf("tick B: armed queries timed out = %d, completed = %d in all, want 2 and 0", to, done)
			}
			if got := c.sel.take(name); len(got) != 0 {
				t.Fatalf("tick B: the lane's query returned %v, want it to time out and select nothing", got)
			}
			for _, w := range waits.take() {
				if containsID(w, r) {
					t.Fatalf("tick B: the retained run %s was attempted (awaited the materializer in %v), want a fresh-only tick", r, w)
				}
			}

			// Tick C must be capped again: the query times out at the quarter and the retained run is
			// the first one the materializer is awaited for.
			passNoErr(t, c.f, "tick C")
			if to, done := probe.timedOut.Load(), probe.completed.Load(); to != 3 || done != 0 {
				t.Fatalf("tick C: armed queries timed out = %d, completed = %d in all, want 3 and 0", to, done)
			}
			if got := waits.take(); len(got) == 0 || !slices.Equal(got[0], []uuid.UUID{r}) {
				t.Fatalf("tick C: the materializer was first awaited for %v, want the retained run [%s] first: the fresh-only turn was granted again", got, r)
			}
			wantNoSkips(t, "tick C", c.f)
		})
	}

	// LaneLimit 1: a lane with a pending retry alternates a retry tick (no query) and a fresh tick
	// (a query for one run, no retry), so neither starves the other.
	for _, name := range []string{"stale", "missing"} {
		t.Run("lane-limit-1-"+name, func(t *testing.T) {
			e := newFolderEnvOn(t, ctx, pool)
			k := &laneKit{e: e, name: name}
			c := e.startContended(t, 1, lane, nil, nil)
			r := k.retained(t)

			passNoErr(t, c.f, "tick 1")
			wantSelected(t, "tick 1", c.sel.take(name), r)
			wantIDs(t, "pending after tick 1", k.pending(c.f), r)

			n := k.newRun(t, c.f)
			passNoErr(t, c.f, "tick 2 (retry tick)")
			if got := c.sel.take(name); len(got) != 0 {
				t.Fatalf("tick 2 (retry tick): the lane queried (%v), want no query", got)
			}
			passNoErr(t, c.f, "tick 3 (fresh tick)")
			wantSelected(t, "tick 3 (fresh tick)", c.sel.take(name), n)
			if name == "stale" {
				// The one-run window was full, so the cursor sits on the run it returned.
				if got := c.f.StaleCursorForTest(); got != n {
					t.Fatalf("stale cursor after tick 3 = %s, want the selected run %s", got, n)
				}
			}

			// At a cap of 1 the new run may have been dropped from the full queue on tick 3; it stays
			// stale or missing in the database and is found again after the cursor wraps.
			c.release()
			c.waitKickDone(t)
			passUntil(t, c.f, e.passBound(t), func() bool { return e.isFresh(t, r) && e.isFresh(t, n) })
		})
	}
}

// A lane's real query failure joined with a retry that ran out of the lane's time must still be
// reported: the routine deadline is classed apart from it, not instead of it.
func TestUsageFolderJoinedLaneErrorKeepsQueryFailureLiveDB(t *testing.T) {
	const lane = time.Second
	e := newFolderEnv(t)
	k := &laneKit{e: e, name: "missing"}
	var phase atomic.Int32
	phase.Store(1)
	// The retained run must reach Materialize and see the lane deadline there: otherwise the error
	// assertions below also pass when the lane returns the query error without ever retrying.
	var reached, sawDeadline atomic.Bool
	c := e.startContended(t, 3, lane, func(ctx context.Context, ids []uuid.UUID) (int64, error) {
		if phase.Load() == 2 && len(ids) == 1 && ids[0] == k.r {
			reached.Store(true)
			<-ctx.Done()
			sawDeadline.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
			return 0, ctx.Err()
		}
		return e.realMaterialize(ctx, ids)
	}, func(f *store.UsageFolder, releaseKick func()) {
		store.SetWaitHookForTest(f, func(ids []uuid.UUID) {
			if phase.Load() == 2 && len(ids) == 1 && ids[0] == k.r {
				releaseKick()
			}
		})
	})
	r := k.retained(t)

	passNoErr(t, c.f, "tick 1")
	wantIDs(t, "pending after tick 1", c.f.RetryMissingForTest(), r)

	// Tick 2: the missing lane's query fails at once with a real error, then its retry gets the
	// materializer and runs the lane out of time.
	phase.Store(2)
	c.db.mu.Lock()
	c.db.failOnly = "missing"
	c.db.mu.Unlock()
	c.db.failTx.Store(true)
	_, err := c.f.Pass(context.Background())
	if !reached.Load() || !sawDeadline.Load() {
		t.Fatalf("tick 2: retained run reached Materialize = %v, saw the lane deadline there = %v, want both (Pass returned %v)", reached.Load(), sawDeadline.Load(), err)
	}
	if err == nil || !strings.Contains(err.Error(), "injected begin failure") {
		t.Fatalf("tick 2: Pass returned %v, want an error carrying the injected query failure", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("tick 2: the routine deadline was reported too: %v", err)
	}
}
