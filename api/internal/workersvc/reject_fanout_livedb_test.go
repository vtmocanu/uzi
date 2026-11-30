package workersvc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4868: the replay of a committed server-side reject's terminal fan-out from its
// run_reject_fanouts marker (reject_fanout.go). These tests exercise the marker lifecycle, the
// lease and its fencing, the at-most-once broadcast, the judge serialization, the hard sweep
// deadline and the lost-DELETE-reply cases against a real Postgres. Faults go through the DB-handle
// interceptor (intercept_dbtx_livedb_test.go) and the unexported test seams of reject_fanout.go.
// The two lost-reply regressions that also run on the pre-fix tree are in
// reject_fanout_replay_livedb_test.go.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

type (
	rfParkKey struct{}
	rfFailKey struct{}
)

// rfPark parks one runner at a test seam until resumed, with a guard so a missed resume fails the
// test instead of hanging it.
type rfPark struct {
	t      *testing.T
	once   sync.Once
	leased chan struct{}
	resume chan struct{}
}

func newRFPark(t *testing.T) *rfPark {
	return &rfPark{t: t, leased: make(chan struct{}), resume: make(chan struct{})}
}

func (p *rfPark) hit() {
	p.once.Do(func() { close(p.leased) })
	select {
	case <-p.resume:
	case <-time.After(5 * time.Second):
		p.t.Error("park guard fired: the runner was never resumed")
	}
}

func (p *rfPark) waitParked() {
	select {
	case <-p.leased:
	case <-time.After(5 * time.Second):
		p.t.Fatal("the runner never reached the park seam")
	}
}

// rfMarker is a run_reject_fanouts row read back.
type rfMarker struct {
	exists    bool
	attempts  int32
	leased    bool
	broadcast bool
}

func (f *rfFix) marker(run uuid.UUID) rfMarker {
	f.t.Helper()
	var m rfMarker
	var leased, broadcast *time.Time
	err := f.pool.QueryRow(f.ctx, `SELECT attempts, leased_at, broadcast_at FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&m.attempts, &leased, &broadcast)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return rfMarker{}
		}
		f.t.Fatalf("read marker: %v", err)
	}
	m.exists, m.leased, m.broadcast = true, leased != nil, broadcast != nil
	return m
}

// commitReject commits a server-side reject through the real statement (marker included) without
// running any of its fan-out.
func (f *rfFix) commitReject(run uuid.UUID) {
	f.t.Helper()
	n, err := f.q.RejectRunServerSide(f.ctx, store.RejectRunServerSideParams{
		ID: run, UserID: f.userID, FailureReason: pgconv.TextOrNull("no"), Now: pgconv.Time(f.svc.now()),
	})
	if err != nil || n != 1 {
		f.t.Fatalf("RejectRunServerSide = (%d, %v), want one rejected run", n, err)
	}
}

// seedRejected inserts a running run with a pending scope audit row and commits a server-side reject
// on it: the state a lost COMMIT reply leaves behind.
func (f *rfFix) seedRejected(withScope bool) uuid.UUID {
	f.t.Helper()
	f.staleWorker()
	run := f.newRun("issue")
	if withScope {
		f.seedScope(run)
	}
	f.commitReject(run)
	return run
}

// finishJudge turns the target's judge run terminal, as a judge that already ran.
func (f *rfFix) finishJudge(run uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE kind = 'judge' AND target_run_id = $1`, run)
}

func (f *rfFix) failScope(match func(ctx context.Context, run uuid.UUID) bool) func() {
	return f.icpt.add(&interceptFault{name: "SettleScopeInputDisposition", before: func(ctx context.Context, args []any) error {
		for _, a := range args {
			if run, ok := a.(uuid.UUID); ok && match(ctx, run) {
				return errors.New("scope settle unavailable")
			}
		}
		return nil
	}})
}

func rfAlways(context.Context, uuid.UUID) bool { return true }

// rfSettings reads the instance judge settings with an enforce-all read failure.
type rfSettings struct {
	fakeSettings
	enforceErr error
}

func (s rfSettings) JudgeEnforceAll(context.Context) (bool, error) { return false, s.enforceErr }

// A failing scope settle keeps the marker; the effects that landed (broadcast, notify, judge) never
// repeat, and the retry settles the scope and removes the marker.
func TestRejectFanOutRetryNoDuplicateWhileOwedLiveDB(t *testing.T) {
	f := newRFFix(t)
	run := f.seedRejected(true)
	remove := f.failScope(rfAlways)

	done, err := f.svc.runRejectFanOut(f.ctx, run)
	if done || err != nil {
		t.Fatalf("first pass = (%v, %v), want (false, nil)", done, err)
	}
	if m := f.marker(run); !m.exists || m.attempts != 1 || !m.leased || !m.broadcast {
		t.Fatalf("marker after the failing pass = %+v, want kept, leased once and broadcast-stamped", m)
	}
	if d := f.scopeDisposition(run); d != nil {
		t.Fatalf("scope = %q, want pending", *d)
	}
	if f.bc.count(run, "failed") != 1 || f.lc.count(run, "failed") != 1 || f.judgeCount(run) != 1 {
		t.Fatalf("first pass effects: broadcasts=%d notifies=%d judges=%d, want 1 each", f.bc.count(run, "failed"), f.lc.count(run, "failed"), f.judgeCount(run))
	}

	f.finishJudge(run)
	remove()
	f.advance(121 * time.Second)
	done, err = f.svc.runRejectFanOut(f.ctx, run)
	if !done || err != nil {
		t.Fatalf("retry = (%v, %v), want (true, nil)", done, err)
	}
	f.wantEffects(t, run, "after the retry")
	if m := f.marker(run); m.exists {
		t.Fatalf("marker = %+v, want deleted", m)
	}
}

// Retryable judge failures keep the marker; the next pass finishes. A real policy skip does not.
func TestRejectFanOutJudgeRetryableFailureKeepsMarkerLiveDB(t *testing.T) {
	f := newRFFix(t)
	enqueued := func(t *testing.T, run uuid.UUID) {
		t.Helper()
		f.advance(121 * time.Second)
		if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
			t.Fatalf("next pass = (%v, %v), want (true, nil)", done, err)
		}
		if n := f.judgeCount(run); n != 1 {
			t.Fatalf("judges after the next pass = %d, want exactly 1", n)
		}
		if m := f.marker(run); m.exists {
			t.Fatalf("marker = %+v, want deleted", m)
		}
	}
	keeps := func(t *testing.T, run uuid.UUID) {
		t.Helper()
		if done, err := f.svc.runRejectFanOut(f.ctx, run); done || err != nil {
			t.Fatalf("failing pass = (%v, %v), want (false, nil)", done, err)
		}
		if m := f.marker(run); !m.exists || m.attempts != 1 {
			t.Fatalf("marker = %+v, want kept after one lease", m)
		}
		if n := f.judgeCount(run); n != 0 {
			t.Fatalf("judges after the failing pass = %d, want 0", n)
		}
	}

	t.Run("a JudgeEnabled read failure", func(t *testing.T) {
		run := f.seedRejected(false)
		f.svc.SetSettings(fakeSettings{enabled: true, err: errors.New("settings unavailable")})
		keeps(t, run)
		f.svc.SetSettings(fakeSettings{enabled: true})
		enqueued(t, run)
	})
	t.Run("a JudgeEnforceAll failure for an owner who has not opted in", func(t *testing.T) {
		run := f.seedRejected(false)
		f.exec(`UPDATE users SET judge_enabled = false WHERE id = $1`, f.userID)
		f.svc.SetSettings(rfSettings{fakeSettings: fakeSettings{enabled: true}, enforceErr: errors.New("settings unavailable")})
		keeps(t, run)
		f.svc.SetSettings(fakeSettings{enabled: true})
		f.exec(`UPDATE users SET judge_enabled = true WHERE id = $1`, f.userID)
		enqueued(t, run)
	})
	skipCase := func(t *testing.T, fault string) {
		run := f.seedRejected(false)
		f.exec(`UPDATE users SET judge_runs_on = 'codex' WHERE id = $1`, f.userID) // no Codex credential: a credential refusal
		defer f.exec(`UPDATE users SET judge_runs_on = NULL WHERE id = $1`, f.userID)
		var inSkip atomic.Bool
		f.svc.judgeSkipBeforeLockHook = func(context.Context) { inSkip.Store(true) }
		defer func() { f.svc.judgeSkipBeforeLockHook = nil }()
		remove := f.icpt.add(&interceptFault{name: fault, before: func(context.Context, []any) error {
			if inSkip.Load() {
				return errors.New("injected skip-path failure")
			}
			return nil
		}})
		if done, err := f.svc.runRejectFanOut(f.ctx, run); done || err != nil {
			t.Fatalf("failing pass = (%v, %v), want (false, nil)", done, err)
		}
		if m := f.marker(run); !m.exists {
			t.Fatal("marker deleted although the skip write failed")
		}
		if n := judgeSkipCountFor(t, f, run); n != 0 {
			t.Fatalf("skip rows after the failing pass = %d, want 0", n)
		}
		remove()
		f.advance(121 * time.Second)
		if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
			t.Fatalf("next pass = (%v, %v), want (true, nil)", done, err)
		}
		if n := judgeSkipCountFor(t, f, run); n != 1 {
			t.Fatalf("skip rows after the next pass = %d, want exactly 1", n)
		}
		if n := f.judgeCount(run); n != 0 {
			t.Fatalf("judges = %d, want none for a refused judge", n)
		}
	}
	t.Run("a skip-path lock failure", func(t *testing.T) { skipCase(t, "LockRunForJudge") })
	t.Run("a skip-path outcome-read failure", func(t *testing.T) { skipCase(t, "JudgeOutcomeExistsForTarget") })

	t.Run("a real policy skip deletes the marker", func(t *testing.T) {
		run := f.seedRejected(false)
		f.exec(`UPDATE users SET judge_enabled = false WHERE id = $1`, f.userID)
		defer f.exec(`UPDATE users SET judge_enabled = true WHERE id = $1`, f.userID)
		if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
			t.Fatalf("pass = (%v, %v), want (true, nil)", done, err)
		}
		if m := f.marker(run); m.exists {
			t.Fatalf("marker = %+v, want deleted", m)
		}
		if n := f.judgeCount(run); n != 0 {
			t.Fatalf("judges = %d, want 0", n)
		}
	})
}

func judgeSkipCountFor(t *testing.T, f *rfFix, run uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM judge_skips WHERE target_run_id = $1`, run).Scan(&n); err != nil {
		t.Fatalf("count skips: %v", err)
	}
	return n
}

// A runner whose lease was taken over (A, token 1; B, token 2) can claim nothing, create nothing
// and delete nothing of B's: its fenced writes affect no row.
func TestRejectFanOutLeaseTakeoverLiveDB(t *testing.T) {
	f := newRFFix(t)
	run := f.seedRejected(true)

	park := newRFPark(t)
	f.svc.rejectFanOutAfterLeaseHook = func(ctx context.Context, _ uuid.UUID) {
		if p, ok := ctx.Value(rfParkKey{}).(*rfPark); ok {
			p.hit()
		}
	}
	defer func() { f.svc.rejectFanOutAfterLeaseHook = nil }()

	type result struct {
		done bool
		err  error
	}
	aDone := make(chan result, 1)
	go func() {
		done, err := f.svc.runRejectFanOut(context.WithValue(f.ctx, rfParkKey{}, park), run)
		aDone <- result{done, err}
	}()
	park.waitParked()
	if m := f.marker(run); m.attempts != 1 || !m.leased {
		t.Fatalf("marker with A parked = %+v, want token 1", m)
	}

	// B takes the lease after the backoff; its scope settle fails (on B's context only).
	f.advance(121 * time.Second)
	remove := f.failScope(func(ctx context.Context, _ uuid.UUID) bool { return ctx.Value(rfFailKey{}) != nil })
	bCtx := context.WithValue(f.ctx, rfFailKey{}, true)
	if done, err := f.svc.runRejectFanOut(bCtx, run); done || err != nil {
		t.Fatalf("B = (%v, %v), want (false, nil)", done, err)
	}
	remove()
	if m := f.marker(run); m.attempts != 2 || !m.broadcast {
		t.Fatalf("marker after B = %+v, want token 2 with the broadcast stamped", m)
	}
	f.finishJudge(run)

	close(park.resume)
	select {
	case r := <-aDone:
		if r.done || r.err != nil {
			t.Fatalf("A = (%v, %v), want (false, nil): its fenced DELETE must affect no row", r.done, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("A never finished")
	}
	if m := f.marker(run); !m.exists || m.attempts != 2 {
		t.Fatalf("marker after A = %+v, want B's marker intact", m)
	}
	if f.bc.count(run, "failed") != 1 || f.lc.count(run, "failed") != 1 || f.judgeCount(run) != 1 {
		t.Fatalf("effects: broadcasts=%d notifies=%d judges=%d, want 1 each", f.bc.count(run, "failed"), f.lc.count(run, "failed"), f.judgeCount(run))
	}

	f.advance(241 * time.Second)
	f.sweep(t)
	f.wantEffects(t, run, "after the sweep")
	if m := f.marker(run); m.exists {
		t.Fatalf("marker = %+v, want deleted by the sweep", m)
	}
}

// Two runners refuse the judge for a credential: the one that locks second must not overwrite the
// skip the first recorded.
func TestRejectFanOutSkipOverlapLiveDB(t *testing.T) {
	f := newRFFix(t)
	run := f.seedRejected(false)
	f.exec(`UPDATE users SET judge_runs_on = 'codex' WHERE id = $1`, f.userID)

	park := newRFPark(t)
	f.svc.judgeSkipBeforeLockHook = func(ctx context.Context) {
		if p, ok := ctx.Value(rfParkKey{}).(*rfPark); ok {
			p.hit()
		}
	}
	defer func() { f.svc.judgeSkipBeforeLockHook = nil }()

	aDone := make(chan error, 1)
	go func() {
		_, err := f.svc.runRejectFanOut(context.WithValue(f.ctx, rfParkKey{}, park), run)
		aDone <- err
	}()
	park.waitParked()

	f.advance(121 * time.Second)
	if done, err := f.svc.runRejectFanOut(f.ctx, run); !done || err != nil {
		t.Fatalf("B = (%v, %v), want (true, nil)", done, err)
	}
	var reason string
	var createdAt time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT reason, created_at FROM judge_skips WHERE target_run_id = $1`, run).Scan(&reason, &createdAt); err != nil {
		t.Fatalf("B recorded no skip: %v", err)
	}

	close(park.resume)
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("A = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("A never finished")
	}
	var reason2 string
	var createdAt2 time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT reason, created_at FROM judge_skips WHERE target_run_id = $1`, run).Scan(&reason2, &createdAt2); err != nil {
		t.Fatal(err)
	}
	if reason2 != reason || !createdAt2.Equal(createdAt) {
		t.Fatalf("skip after A = (%q, %v), want B's (%q, %v) unchanged", reason2, createdAt2, reason, createdAt)
	}
	if n := judgeSkipCountFor(t, f, run); n != 1 {
		t.Fatalf("skip rows = %d, want 1", n)
	}
}

// No marker, or a marker that is not owed, means no effect at all.
func TestRejectFanOutNoProofNoEffectsLiveDB(t *testing.T) {
	f := newRFFix(t)
	f.staleWorker()

	t.Run("an uncommitted reject", func(t *testing.T) {
		run := f.newRun("issue")
		f.seedScope(run)
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, err := store.New(tx).RejectRunServerSide(f.ctx, store.RejectRunServerSideParams{ID: run, UserID: f.userID, FailureReason: pgconv.TextOrNull("no"), Now: pgconv.Time(f.svc.now())})
		if err != nil || n != 1 {
			t.Fatalf("reject in tx = (%d, %v)", n, err)
		}
		if err := tx.Rollback(f.ctx); err != nil {
			t.Fatal(err)
		}
		if done, err := f.svc.runRejectFanOut(f.ctx, run); done || err != nil {
			t.Fatalf("runRejectFanOut = (%v, %v), want (false, nil)", done, err)
		}
		f.advance(31 * time.Second)
		f.sweep(t)
		f.wantNoEffects(t, run, "an uncommitted reject")
	})
	t.Run("a worker-consumed reject", func(t *testing.T) {
		run := f.newRun("issue")
		f.seedScope(run)
		n, err := f.q.SetRunFailedPlanRejected(f.ctx, store.SetRunFailedPlanRejectedParams{
			ID: run, WorkerID: pgtype.UUID{Bytes: f.wkr.ID, Valid: true}, ClaimGeneration: pgtype.Int8{Int64: 1, Valid: true},
			FailureReason: pgconv.TextOrNull("no"), FailOrigin: pgconv.TextOrNull("plan_rejected"),
		})
		if err != nil || n != 1 {
			t.Fatalf("SetRunFailedPlanRejected = (%d, %v)", n, err)
		}
		if done, err := f.svc.runRejectFanOut(f.ctx, run); done || err != nil {
			t.Fatalf("runRejectFanOut = (%v, %v), want (false, nil)", done, err)
		}
		f.advance(31 * time.Second)
		f.sweep(t)
		f.wantNoEffects(t, run, "a worker-consumed reject")
	})
	t.Run("a marker that is not owed", func(t *testing.T) {
		run := f.newRun("issue") // still running: the reject never committed
		f.seedScope(run)
		f.exec(`INSERT INTO run_reject_fanouts (run_id, created_at) VALUES ($1, now() - interval '1 hour')`, run)
		if done, err := f.svc.runRejectFanOut(f.ctx, run); done || err != nil {
			t.Fatalf("runRejectFanOut = (%v, %v), want (false, nil)", done, err)
		}
		if m := f.marker(run); m.exists {
			t.Fatalf("marker = %+v, want deleted without effects", m)
		}
		f.wantNoEffects(t, run, "a marker that is not owed")
	})
}

// A marker of any age replays: there is no age cap.
func TestRejectFanOutOldMarkerLiveDB(t *testing.T) {
	f := newRFFix(t)
	run := f.seedRejected(true)
	f.exec(`UPDATE run_reject_fanouts SET created_at = created_at - interval '3 days' WHERE run_id = $1`, run)
	if res := f.sweep(t); res.RejectFanOutsReplayed < 1 {
		t.Fatalf("RejectFanOutsReplayed = %d, want at least 1", res.RejectFanOutsReplayed)
	}
	f.wantEffects(t, run, "after the sweep")
	if m := f.marker(run); m.exists {
		t.Fatalf("marker = %+v, want deleted", m)
	}
}

// One pass leases at most 100 markers, oldest first; a marker is never re-leased before its backoff,
// so the next pass reaches the markers behind the failing ones.
func TestRejectFanOutFairnessAndBudgetLiveDB(t *testing.T) {
	f := newRFFix(t)
	f.svc.SetSettings(fakeSettings{}) // judge off: the effects are cheap
	f.svc.rejectFanOutPassBudget = 2 * time.Minute
	f.failScope(rfAlways)

	const failing = 101
	runs := make([]uuid.UUID, failing)
	for i := range runs {
		runs[i] = f.seedRejected(false)
		f.exec(`UPDATE runs SET scope_ceiling = 1 WHERE id = $1`, runs[i])
		f.exec(`UPDATE run_reject_fanouts SET created_at = now() - interval '2 hours' + make_interval(secs => $2) WHERE run_id = $1`, runs[i], float64(i))
	}
	healthy := f.seedRejected(false)
	f.exec(`UPDATE run_reject_fanouts SET created_at = now() - interval '1 hour' WHERE run_id = $1`, healthy)

	f.sweep(t)
	leased := 0
	for _, r := range runs {
		if m := f.marker(r); m.attempts == 1 {
			leased++
		}
	}
	if leased != 100 {
		t.Fatalf("markers leased by the first pass = %d, want 100", leased)
	}
	if m := f.marker(runs[failing-1]); m.attempts != 0 || m.leased {
		t.Fatalf("the 101st marker = %+v, want untouched", m)
	}
	if m := f.marker(healthy); !m.exists || m.attempts != 0 {
		t.Fatalf("the healthy marker = %+v, want untouched behind the 100", m)
	}

	f.sweep(t)
	if m := f.marker(healthy); m.exists {
		t.Fatalf("the healthy marker = %+v, want completed by the second pass", m)
	}
	for i, r := range runs {
		if m := f.marker(r); !m.exists || m.attempts != 1 {
			t.Fatalf("failing marker %d = %+v, want kept and leased exactly once (never re-leased before its backoff)", i, m)
		}
	}
}

// A real Postgres stall: an ACCESS EXCLUSIVE lock holds the list read, and the pass deadline (set
// before that read) ends it. The sweep still returns, with the context error logged, and nothing is
// leased.
func TestRejectFanOutStalledListReadLiveDB(t *testing.T) {
	f := newRFFix(t)
	run := f.seedRejected(true)
	f.exec(`UPDATE run_reject_fanouts SET created_at = now() - interval '1 hour' WHERE run_id = $1`, run)
	f.svc.rejectFanOutPassBudget = 500 * time.Millisecond

	logs := captureSlog(t)

	holder, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback(context.Background()) })
	if _, err := holder.Exec(f.ctx, `LOCK TABLE run_reject_fanouts IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res SweepResult
		err error
	}
	swept := make(chan outcome, 1)
	go func() {
		res, err := f.svc.Sweep(f.ctx)
		swept <- outcome{res, err}
	}()
	blocked := false
	deadline := time.After(5 * time.Second)
poll:
	for {
		select {
		case o := <-swept:
			if o.err != nil {
				t.Fatalf("sweep: %v", o.err)
			}
			break poll
		case <-deadline:
			t.Fatal("the sweep did not return: the pass deadline did not end the stalled list read")
		case <-time.After(10 * time.Millisecond):
			var n int
			if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%ListDueRejectFanOuts%'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			blocked = blocked || n > 0
		}
	}
	if !blocked {
		t.Fatal("pg_stat_activity never showed the list read waiting on a Lock")
	}
	out := logs.String()
	if !strings.Contains(out, "list due reject fan-outs failed") || !strings.Contains(out, "deadline exceeded") {
		t.Fatalf("log = %q, want the list failure with a context deadline error", out)
	}
	if strings.Contains(out, "55P03") || strings.Contains(out, "lock timeout") {
		t.Fatalf("log = %q, the list read ended on a lock timeout, not the pass deadline", out)
	}
	if err := holder.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if m := f.marker(run); m.attempts != 0 || m.leased {
		t.Fatalf("marker = %+v, want unleased", m)
	}
}

// An item started near the pass deadline runs under that deadline, not its own 8 s; the markers the
// pass cannot start stay unleased; and the cut item converges on a later pass.
func TestRejectFanOutItemNearDeadlineLiveDB(t *testing.T) {
	f := newRFFix(t)
	first := f.seedRejected(true)
	f.exec(`UPDATE run_reject_fanouts SET created_at = now() - interval '2 hours' WHERE run_id = $1`, first)
	second := f.seedRejected(false)
	f.exec(`UPDATE run_reject_fanouts SET created_at = now() - interval '1 hour' WHERE run_id = $1`, second)
	f.svc.rejectFanOutPassBudget = 3 * time.Second

	var mu sync.Mutex
	deadlines := map[uuid.UUID]time.Time{}
	hookAt := map[uuid.UUID]time.Time{}
	f.svc.rejectFanOutAfterLeaseHook = func(ctx context.Context, run uuid.UUID) {
		mu.Lock()
		defer mu.Unlock()
		if dl, ok := ctx.Deadline(); ok {
			deadlines[run] = dl
		}
		hookAt[run] = time.Now()
	}
	defer func() { f.svc.rejectFanOutAfterLeaseHook = nil }()

	// A second session holds the first marker's scope row, so its scope settle blocks.
	holder, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback(context.Background()) })
	if _, err := holder.Exec(f.ctx, `SELECT 1 FROM run_user_inputs WHERE run_id = $1 AND kind = 'scope' FOR UPDATE`, first); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	f.sweep(t)
	mu.Lock()
	dl, ok := deadlines[first]
	at := hookAt[first]
	_, secondStarted := hookAt[second]
	mu.Unlock()
	if !ok {
		t.Fatal("the first marker's item context carried no deadline")
	}
	if !dl.After(start) || dl.Sub(at) > 3*time.Second {
		t.Fatalf("item deadline = %v after lease at %v (sweep start %v): want the pass deadline (at most 3s after the lease), not lease+8s", dl, at, start)
	}
	if secondStarted {
		t.Fatal("the second marker was started although the pass had no time left")
	}
	if m := f.marker(first); m.attempts != 1 || !m.leased || m.broadcast {
		t.Fatalf("first marker = %+v, want leased once and not broadcast-stamped (the floor skipped the claim)", m)
	}
	if m := f.marker(second); !m.exists || m.attempts != 0 || m.leased {
		t.Fatalf("second marker = %+v, want unleased", m)
	}

	// The orphaned scope UPDATE may commit once the holder releases; wait for it to end.
	if err := holder.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		var n int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND state = 'active' AND pid <> pg_backend_pid() AND query LIKE '%SettleScopeInputDisposition%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	f.svc.rejectFanOutPassBudget = rejectFanOutPassBudget
	f.advance(121 * time.Second)
	f.sweep(t)
	f.wantEffects(t, first, "the cut item after a later pass")
	if d := f.scopeDisposition(first); d == nil || *d != "declined" {
		t.Fatalf("scope = %v, want declined", d)
	}
	if f.bc.count(second, "failed") != 1 || f.lc.count(second, "failed") != 1 {
		t.Fatalf("second marker effects: broadcasts=%d notifies=%d, want 1 each", f.bc.count(second, "failed"), f.lc.count(second, "failed"))
	}
	for _, r := range []uuid.UUID{first, second} {
		if m := f.marker(r); m.exists {
			t.Fatalf("marker of %s = %+v, want deleted", r, m)
		}
	}
}

// The marker DELETE's own transaction fails after the effects: a lost reply (committed) leaves
// nothing to replay, a rollback keeps the marker leased until its backoff and then completes with no
// duplicate effect.
func TestRejectFanOutLostDeleteReplyLiveDB(t *testing.T) {
	f := newRFFix(t)

	t.Run("committed, reply lost", func(t *testing.T) {
		run := f.seedRejected(true)
		cause := errors.New("connection reset")
		f.svc.rejectFanOutDeleteTx = failingCommitBeginner{inner: f.pool, err: cause}
		defer func() { f.svc.rejectFanOutDeleteTx = nil }()
		done, err := f.svc.runRejectFanOut(f.ctx, run)
		if done || !errors.Is(err, cause) {
			t.Fatalf("runRejectFanOut = (%v, %v), want (false, %v)", done, err, cause)
		}
		if m := f.marker(run); m.exists {
			t.Fatalf("marker = %+v, want gone: the DELETE committed", m)
		}
		f.wantEffects(t, run, "after the lost DELETE reply")
		f.advance(300 * time.Second)
		f.sweep(t)
		f.wantEffects(t, run, "after the next sweep")
	})
	t.Run("not committed", func(t *testing.T) {
		run := f.seedRejected(true)
		f.svc.rejectFanOutDeleteTx = sourceEndCommitFault{f.pool}
		done, err := f.svc.runRejectFanOut(f.ctx, run)
		if done || err == nil {
			t.Fatalf("runRejectFanOut = (%v, %v), want a DELETE failure", done, err)
		}
		if m := f.marker(run); !m.exists || m.attempts != 1 || !m.leased {
			t.Fatalf("marker = %+v, want kept and leased", m)
		}
		f.wantEffects(t, run, "after the failed DELETE")
		f.sweep(t) // before the 2 min backoff: untouched
		if m := f.marker(run); !m.exists || m.attempts != 1 {
			t.Fatalf("marker after a sweep inside the backoff = %+v, want untouched", m)
		}
		f.svc.rejectFanOutDeleteTx = nil
		f.advance(121 * time.Second)
		f.sweep(t)
		if m := f.marker(run); m.exists {
			t.Fatalf("marker = %+v, want completed once the real beginner is back", m)
		}
		f.wantEffects(t, run, "after the completing sweep")
	})
}
