package workersvc

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Live-DB coverage of the server-side plan reject fan-out replay (#4868): the durable marker
// RejectRunServerSide inserts, the one-time broadcast claim, the first-judge-only enqueue and the
// marker's finish rule. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (./e2e/run-store-it.sh); a package that prints ok with PASS=0 is INVALID, not green.

// rfEvents is an ordered log shared by the lifecycle, the claim seam and the broadcaster.
type rfEvents struct {
	mu sync.Mutex
	ev []string
}

func (e *rfEvents) add(s string) {
	e.mu.Lock()
	e.ev = append(e.ev, s)
	e.mu.Unlock()
}

func (e *rfEvents) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ev...)
}

func (e *rfEvents) reset() {
	e.mu.Lock()
	e.ev = nil
	e.mu.Unlock()
}

func (e *rfEvents) count(s string) int {
	n := 0
	for _, x := range e.list() {
		if x == s {
			n++
		}
	}
	return n
}

type rfBcast struct {
	*gateBcast
	ev *rfEvents
}

func (b rfBcast) PublishState(id uuid.UUID, s string) {
	b.ev.add("publish:" + s)
	b.gateBcast.PublishState(id, s)
}

type rfLifecycle struct{ ev *rfEvents }

func (l rfLifecycle) Notify(_ uuid.UUID, status string) { l.ev.add("notify:" + status) }

// rfFlakySettings fails JudgeEnabled while left is positive.
type rfFlakySettings struct {
	fakeSettings
	left atomic.Int32
}

func (s *rfFlakySettings) JudgeEnabled(ctx context.Context) (bool, error) {
	if s.left.Add(-1) >= 0 {
		return false, errors.New("settings read failed")
	}
	return s.fakeSettings.JudgeEnabled(ctx)
}

// rfEnforceAllFails fails only the judge_enforce_all read.
type rfEnforceAllFails struct{ fakeSettings }

func (rfEnforceAllFails) JudgeEnforceAll(context.Context) (bool, error) {
	return false, errors.New("enforce_all read failed")
}

// rfArmedBeginner commits the next transaction for real and then reports an error, once armed.
type rfArmedBeginner struct {
	inner TxBeginner
	armed *atomic.Bool
}

func (b rfArmedBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return rfArmedTx{Tx: tx, armed: b.armed}, nil
}

type rfArmedTx struct {
	pgx.Tx
	armed *atomic.Bool
}

func (t rfArmedTx) Commit(ctx context.Context) error {
	if t.armed.CompareAndSwap(true, false) {
		if err := t.Tx.Commit(ctx); err != nil {
			return err
		}
		return errors.New("commit reply lost")
	}
	return t.Tx.Commit(ctx)
}

type rfFix struct {
	*gateFix
	ev *rfEvents
}

// newRfFix builds a judge-enabled fixture whose reject is applied server-side (a dead poller).
func newRfFix(t *testing.T) *rfFix {
	t.Helper()
	f := newGateFix(t, 3)
	f.staleWorker()
	ev := &rfEvents{}
	f.svc.SetSettings(fakeSettings{enabled: true})
	f.svc.SetBroadcaster(rfBcast{gateBcast: &gateBcast{}, ev: ev})
	f.svc.SetLifecycle(rfLifecycle{ev: ev})
	f.exec(`UPDATE users SET judge_enabled = true WHERE id = $1`, f.userID)
	return &rfFix{gateFix: f, ev: ev}
}

// scopeRun is a gated run carrying a pending scope directive.
func (r *rfFix) scopeRun() uuid.UUID {
	r.t.Helper()
	run := r.gatedRun()
	r.exec(`UPDATE runs SET scope_ceiling = 1 WHERE id = $1`, run)
	r.exec(`INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'scope', 'narrow it')`, run)
	return run
}

func (r *rfFix) reject(run uuid.UUID) {
	r.t.Helper()
	res, err := r.svc.SubmitInput(r.ctx, r.userID, run, "reject_plan", "no", nil)
	if err != nil || !res.ServerSide {
		r.t.Fatalf("server-side reject: %+v, %v", res, err)
	}
}

type rfMarker struct {
	present, claimed, nextInFuture bool
	attempts                       int32
}

func (r *rfFix) marker(run uuid.UUID) rfMarker {
	r.t.Helper()
	var m rfMarker
	err := r.pool.QueryRow(r.ctx, `SELECT broadcast_claimed_at IS NOT NULL, attempts, next_attempt_at > now()
	      FROM server_side_reject_fanouts WHERE run_id = $1`, run).Scan(&m.claimed, &m.attempts, &m.nextInFuture)
	if errors.Is(err, pgx.ErrNoRows) {
		return rfMarker{}
	}
	if err != nil {
		r.t.Fatal(err)
	}
	m.present = true
	return m
}

func (r *rfFix) backdate(run uuid.UUID) {
	r.t.Helper()
	r.exec(`UPDATE server_side_reject_fanouts SET next_attempt_at = now() - interval '1 second' WHERE run_id = $1`, run)
}

func (r *rfFix) judges(run uuid.UUID) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(r.ctx, `SELECT count(*) FROM runs WHERE kind = 'judge' AND target_run_id = $1`, run).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rfFix) skips(run uuid.UUID) int {
	r.t.Helper()
	var n int
	if err := r.pool.QueryRow(r.ctx, `SELECT count(*) FROM judge_skips WHERE target_run_id = $1`, run).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rfFix) scopeDisposition(run uuid.UUID) string {
	r.t.Helper()
	var d string
	if err := r.pool.QueryRow(r.ctx, `SELECT coalesce(disposition, 'pending') FROM run_user_inputs WHERE run_id = $1 AND kind = 'scope'`, run).Scan(&d); err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rfFix) replay(run uuid.UUID) rejectReplayResult {
	r.t.Helper()
	r.backdate(run)
	return r.svc.replayRejectFanOut(r.ctx, run, false)
}

// insertJudge writes a completed judge run for the target outside any service path.
func (r *rfFix) insertJudge(run uuid.UUID) {
	r.t.Helper()
	j, err := r.q.CreateJudgeRun(r.ctx, store.CreateJudgeRunParams{
		UserID: r.userID, TargetRunID: pgconv.UUID(run), IssueTitle: "t", TriggerSource: "judge", Harness: "claude",
	})
	if err != nil {
		r.t.Fatalf("insert judge: %v", err)
	}
	r.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE id = $1`, j.ID)
}

func (r *rfFix) wantEvents(want ...string) {
	r.t.Helper()
	if got := r.ev.list(); !reflect.DeepEqual(got, want) {
		r.t.Fatalf("events = %v, want %v", got, want)
	}
}

// T4: the inline reject runs notify, the claim COMMIT, one broadcast, the judge and the marker
// finish in that order; a later replay is a no-op.
func TestRejectFanOutInlineOrderLiveDB(t *testing.T) {
	r := newRfFix(t)
	r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
		n, err := r.svc.claimRejectFanOut(ctx, id)
		r.ev.add("claim-commit")
		return n, err
	}
	r.svc.judgeAfterInsertHook = func(context.Context) { r.ev.add("judge") }
	r.svc.finishRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
		r.ev.add("finish")
		return r.q.FinishRejectFanOut(ctx, id)
	}
	run := r.scopeRun()
	r.ev.reset() // drop the gate presentation's own broadcast
	r.reject(run)

	r.wantEvents("notify:failed", "claim-commit", "publish:failed", "judge", "finish")
	if got := r.row(run).status; got != "failed" {
		t.Fatalf("status = %q", got)
	}
	if got := r.scopeDisposition(run); got != "declined" {
		t.Fatalf("scope disposition = %q, want declined", got)
	}
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges = %d, want 1", n)
	}
	if m := r.marker(run); m.present {
		t.Fatalf("marker survived a clean fan-out: %+v", m)
	}
	res := r.svc.replayRejectFanOut(r.ctx, run, false)
	if res.started || res.published {
		t.Fatalf("a replay after the marker finished did work: %+v", res)
	}
	r.wantEvents("notify:failed", "claim-commit", "publish:failed", "judge", "finish")
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges after replay = %d, want 1", n)
	}
}

// T5a: the claim fails before COMMIT: nothing is broadcast and the scope stays pending, the judge
// still runs, and the next replay claims, broadcasts once and finishes.
func TestRejectFanOutClaimFailsBeforeCommitLiveDB(t *testing.T) {
	r := newRfFix(t)
	r.svc.claimRejectFanOutFn = func(context.Context, uuid.UUID) (int64, error) {
		return 0, errors.New("claim transaction failed")
	}
	run := r.scopeRun()
	r.reject(run)

	if got := r.ev.count("publish:failed"); got != 0 {
		t.Fatalf("broadcast on a failed claim: %v", r.ev.list())
	}
	if got := r.scopeDisposition(run); got != "pending" {
		t.Fatalf("scope disposition = %q, want pending", got)
	}
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges = %d, want 1", n)
	}
	if m := r.marker(run); !m.present || m.claimed {
		t.Fatalf("marker = %+v, want present and unclaimed", m)
	}

	r.svc.claimRejectFanOutFn = nil
	res := r.replay(run)
	if !res.started || !res.claimedNow || !res.published || res.judge != judgeAlreadyDecided || !res.finished {
		t.Fatalf("replay = %+v", res)
	}
	if got := r.ev.count("publish:failed"); got != 1 {
		t.Fatalf("broadcasts = %d, want 1", got)
	}
	if got := r.scopeDisposition(run); got != "declined" {
		t.Fatalf("scope disposition = %q, want declined", got)
	}
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges = %d, want 1", n)
	}
	if m := r.marker(run); m.present {
		t.Fatalf("marker = %+v, want finished", m)
	}
}

// T5b: the claim COMMITs but its reply is lost: no broadcast now, the scope is declined, and the
// next replay broadcasts nothing and finishes.
func TestRejectFanOutClaimReplyLostLiveDB(t *testing.T) {
	r := newRfFix(t)
	r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
		if _, err := r.svc.claimRejectFanOut(ctx, id); err != nil {
			return 0, err
		}
		return 0, errors.New("claim reply lost")
	}
	run := r.scopeRun()
	r.reject(run)

	if got := r.ev.count("publish:failed"); got != 0 {
		t.Fatalf("broadcast on an uncertain claim: %v", r.ev.list())
	}
	if got := r.scopeDisposition(run); got != "declined" {
		t.Fatalf("scope disposition = %q, want declined", got)
	}
	if m := r.marker(run); !m.present || !m.claimed {
		t.Fatalf("marker = %+v, want present and claimed", m)
	}
	r.svc.claimRejectFanOutFn = nil
	res := r.replay(run)
	if !res.started || res.claimedNow || res.published || res.judge != judgeAlreadyDecided || !res.finished {
		t.Fatalf("replay = %+v", res)
	}
	if got := r.ev.count("publish:failed"); got != 0 {
		t.Fatalf("a later replay broadcast a claim it did not win: %v", r.ev.list())
	}
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges = %d, want 1", n)
	}
}

// T5c: a transient judge outcome keeps the marker (claimed, pushed out) and a later attempt enqueues
// exactly one judge with no second broadcast.
func TestRejectFanOutTransientJudgeLiveDB(t *testing.T) {
	wantKept := func(t *testing.T, r *rfFix, run uuid.UUID) {
		t.Helper()
		if m := r.marker(run); !m.present || !m.claimed || m.attempts != 1 || !m.nextInFuture {
			t.Fatalf("marker after the transient attempt = %+v, want claimed, attempts 1, next attempt in the future", m)
		}
		if got := r.ev.count("publish:failed"); got != 1 {
			t.Fatalf("broadcasts = %d, want 1", got)
		}
	}
	wantSettled := func(t *testing.T, r *rfFix, run uuid.UUID) {
		t.Helper()
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want 1", n)
		}
		if got := r.ev.count("publish:failed"); got != 1 {
			t.Fatalf("broadcasts = %d, want 1", got)
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want finished", m)
		}
		if res := r.svc.replayRejectFanOut(r.ctx, run, false); res.started {
			t.Fatalf("a repeat after finish did work: %+v", res)
		}
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges after repeat = %d, want 1", n)
		}
	}

	t.Run("settings read fails once", func(t *testing.T) {
		r := newRfFix(t)
		fs := &rfFlakySettings{fakeSettings: fakeSettings{enabled: true}}
		fs.left.Store(1)
		r.svc.SetSettings(fs)
		run := r.scopeRun()
		r.reject(run)
		if got := r.scopeDisposition(run); got != "declined" {
			t.Fatalf("scope disposition = %q, want declined", got)
		}
		if n := r.judges(run); n != 0 {
			t.Fatalf("judges = %d, want 0", n)
		}
		wantKept(t, r, run)
		res := r.replay(run)
		if res.judge != judgeEnqueued || !res.finished || res.published {
			t.Fatalf("retry = %+v", res)
		}
		wantSettled(t, r, run)
	})

	t.Run("terminal consumer gate busy", func(t *testing.T) {
		r := newRfFix(t)
		r.svc.consumerGateWait = shortGateWait
		run := r.scopeRun()
		release := holdGateExclusive(r.ctx, t, r.pool, r.repoID)
		r.reject(run)
		if n := r.judges(run); n != 0 {
			t.Fatalf("judges = %d, want 0 while the gate is busy", n)
		}
		wantKept(t, r, run)
		release()
		res := r.replay(run)
		if res.judge != judgeEnqueued || !res.finished {
			t.Fatalf("retry = %+v", res)
		}
		wantSettled(t, r, run)
	})

	t.Run("judge COMMIT reply lost", func(t *testing.T) {
		r := newRfFix(t)
		armed := &atomic.Bool{}
		r.svc.SetTxBeginner(rfArmedBeginner{inner: r.pool, armed: armed})
		r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
			n, err := r.svc.claimRejectFanOut(ctx, id)
			armed.Store(true) // the judge create is the next transaction
			return n, err
		}
		run := r.scopeRun()
		r.reject(run)
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want the committed one", n)
		}
		wantKept(t, r, run)
		// The judge finished meanwhile: the retry must still see the decision, not create another.
		r.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE kind = 'judge' AND target_run_id = $1`, run)
		r.svc.claimRejectFanOutFn = nil
		res := r.replay(run)
		if res.judge != judgeAlreadyDecided || !res.finished {
			t.Fatalf("retry = %+v", res)
		}
		wantSettled(t, r, run)
	})

	t.Run("judge COMMIT reply lost, decision seen only by the in-lock check", func(t *testing.T) {
		r := newRfFix(t)
		armed := &atomic.Bool{}
		r.svc.SetTxBeginner(rfArmedBeginner{inner: r.pool, armed: armed})
		r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
			n, err := r.svc.claimRejectFanOut(ctx, id)
			armed.Store(true) // the judge create is the next transaction
			return n, err
		}
		run := r.scopeRun()
		r.reject(run)
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want the committed one", n)
		}
		wantKept(t, r, run)
		// The outer pre-check would see that judge, so take it away and let it reappear, completed, only
		// after the pre-check passed: the in-lock TargetHasJudgeRunOrSkip is then the sole guard.
		r.exec(`DELETE FROM runs WHERE kind = 'judge' AND target_run_id = $1`, run)
		r.svc.claimRejectFanOutFn = nil
		hooks := 0
		r.svc.judgeBeforeLockHook = func(context.Context) {
			hooks++
			r.insertJudge(run)
		}
		res := r.replay(run)
		if hooks != 1 || res.judge != judgeAlreadyDecided || !res.finished {
			t.Fatalf("retry = %+v (hook ran %d times)", res, hooks)
		}
		wantSettled(t, r, run)
	})

	t.Run("marker finish fails after the judge", func(t *testing.T) {
		r := newRfFix(t)
		failed := false
		r.svc.finishRejectFanOutFn = func(context.Context, uuid.UUID) (int64, error) {
			failed = true
			return 0, errors.New("finish failed")
		}
		run := r.scopeRun()
		r.reject(run)
		if !failed || r.judges(run) != 1 {
			t.Fatalf("finish seam ran=%v judges=%d", failed, r.judges(run))
		}
		wantKept(t, r, run)
		r.svc.finishRejectFanOutFn = nil
		res := r.replay(run)
		if res.judge != judgeAlreadyDecided || !res.finished {
			t.Fatalf("retry = %+v", res)
		}
		wantSettled(t, r, run)
	})
}

// T5e: a definitive judge outcome finishes the marker after the one attempt.
func TestRejectFanOutDefinitiveOutcomesLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prep       func(r *rfFix, run uuid.UUID)
		want       func(t *testing.T, r *rfFix, run uuid.UUID)
		wantJudges int
	}{
		{"judge disabled", func(r *rfFix, _ uuid.UUID) { r.svc.SetSettings(fakeSettings{enabled: false}) }, nil, 0},
		{"owner opted out", func(r *rfFix, _ uuid.UUID) {
			r.exec(`UPDATE users SET judge_enabled = false WHERE id = $1`, r.userID)
		}, nil, 0},
		{"credential refusal records a skip", func(r *rfFix, _ uuid.UUID) {
			r.exec(`DELETE FROM user_secrets WHERE user_id = $1 AND kind = 'anthropic_token'`, r.userID)
		}, func(t *testing.T, r *rfFix, run uuid.UUID) {
			if n := r.skips(run); n != 1 {
				t.Fatalf("judge_skips rows = %d, want 1", n)
			}
		}, 0},
		{"target moved repository", func(r *rfFix, run uuid.UUID) {
			other := uuid.New()
			r.exec(`INSERT INTO repos(id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
				SELECT $1, connection_id, forge_project_id+1000, path_with_namespace||'-other', web_url||'-other', default_branch, true
				FROM repos WHERE id=$2`, other, r.repoID)
			r.svc.judgeBeforeLockHook = func(context.Context) {
				r.exec(`UPDATE runs SET repo_id = $2 WHERE id = $1`, run, other)
			}
		}, nil, 0},
		{"existing judge", func(r *rfFix, run uuid.UUID) { r.insertJudge(run) }, nil, 1},
		{"opted-in owner with a failed enforce_all read still enqueues", func(r *rfFix, _ uuid.UUID) {
			r.svc.SetSettings(rfEnforceAllFails{fakeSettings{enabled: true}})
		}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRfFix(t)
			run := r.scopeRun()
			tc.prep(r, run)
			r.reject(run)
			if n := r.judges(run); n != tc.wantJudges {
				t.Fatalf("judges = %d, want %d", n, tc.wantJudges)
			}
			if m := r.marker(run); m.present {
				t.Fatalf("marker = %+v, want finished after one attempt", m)
			}
			if got := r.ev.count("publish:failed"); got != 1 {
				t.Fatalf("broadcasts = %d, want 1", got)
			}
			if tc.want != nil {
				tc.want(t, r, run)
			}
		})
	}
}

// rejectTx opens a transaction that has run RejectRunServerSide and not yet committed.
func (r *rfFix) rejectTx(run uuid.UUID) pgx.Tx {
	r.t.Helper()
	tx, err := r.pool.Begin(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	// Registered at open time, so it runs before any earlier-registered cancel or pool close: a
	// failing subtest releases the reject's locks promptly instead of leaving a claim blocked on
	// them until the package timeout.
	r.t.Cleanup(func() {
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = tx.Rollback(rctx)
	})
	rows, err := store.New(tx).RejectRunServerSide(r.ctx, store.RejectRunServerSideParams{
		ID: run, UserID: r.userID, FailureReason: pgconv.TextOrNull("no"),
	})
	if err != nil || rows != 1 {
		r.t.Fatalf("reject in tx: rows=%d err=%v", rows, err)
	}
	return tx
}

// waitForLockWaiter polls pg_stat_activity until a backend is blocked on a lock running a FOR KEY
// SHARE statement, bounded by ctx.
func (r *rfFix) waitForLockWaiter(ctx context.Context) {
	r.t.Helper()
	for {
		var n int
		if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
		  WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%FOR KEY SHARE%'
		    AND pid <> pg_backend_pid()`).Scan(&n); err != nil {
			r.t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if n > 0 {
			return
		}
		select {
		case <-ctx.Done():
			r.t.Fatal("the claim never blocked behind the open reject transaction")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type rfClaimResult struct {
	n   int64
	err error
}

// T7: commit boundaries of the marker, the claim and the first-judge-only guards.
func TestRejectFanOutCommitBoundariesLiveDB(t *testing.T) {
	bounded := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		return ctx
	}
	pending := func(r *rfFix, run uuid.UUID) bool {
		var ok bool
		if err := r.pool.QueryRow(r.ctx, `SELECT EXISTS (SELECT 1 FROM server_side_reject_fanouts WHERE run_id = $1)`, run).Scan(&ok); err != nil {
			r.t.Fatal(err)
		}
		return ok
	}

	t.Run("a non-locking read sees no marker before COMMIT", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		tx := r.rejectTx(run)
		if pending(r, run) {
			t.Fatal("an uncommitted reject's marker is visible to another connection")
		}
		if err := tx.Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		if !pending(r, run) {
			t.Fatal("the committed reject has no marker")
		}
	})

	for _, commit := range []bool{true, false} {
		name := "claim behind an open reject returns 0 after ROLLBACK"
		if commit {
			name = "claim behind an open reject returns 1 after COMMIT"
		}
		t.Run(name, func(t *testing.T) {
			r := newRfFix(t)
			run := r.scopeRun()
			ctx := bounded(t) // registered before the reject tx, so the tx rolls back first on failure
			tx := r.rejectTx(run)
			done := make(chan rfClaimResult, 1)
			go func() {
				n, err := r.svc.claimRejectFanOut(ctx, run)
				done <- rfClaimResult{n, err}
			}()
			r.waitForLockWaiter(ctx)
			select {
			case res := <-done:
				t.Fatalf("the claim returned before the reject finished: %+v", res)
			default:
			}
			want := int64(0)
			if commit {
				want = 1
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			} else if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-done:
				if res.err != nil || res.n != want {
					t.Fatalf("claim = %+v, want %d", res, want)
				}
			case <-ctx.Done():
				t.Fatal("the claim never finished")
			}
			wantScope := "pending"
			if commit {
				wantScope = "declined"
			}
			if got := r.scopeDisposition(run); got != wantScope {
				t.Fatalf("scope disposition = %q, want %q", got, wantScope)
			}
		})
	}

	t.Run("two racing claims produce one winner", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		if err := r.rejectTx(run).Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		ctx := bounded(t)
		start := make(chan struct{})
		out := make(chan rfClaimResult, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				n, err := r.svc.claimRejectFanOut(ctx, run)
				out <- rfClaimResult{n, err}
			}()
		}
		close(start)
		var sum int64
		for i := 0; i < 2; i++ {
			select {
			case res := <-out:
				if res.err != nil {
					t.Fatal(res.err)
				}
				sum += res.n
			case <-ctx.Done():
				t.Fatal("a claim never finished")
			}
		}
		if sum != 1 {
			t.Fatalf("claims won = %d, want exactly 1", sum)
		}
	})

	t.Run("a rolled-back claim leaves the marker unclaimed and the scope pending", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		if err := r.rejectTx(run).Commit(r.ctx); err != nil {
			t.Fatal(err)
		}
		tx, err := r.pool.Begin(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = tx.Rollback(rctx) // a no-op once the test rolled back; frees the row lock on a failure path
		})
		q := store.New(tx)
		if n, err := q.ClaimRejectFanOutBroadcast(r.ctx, run); err != nil || n != 1 {
			t.Fatalf("claim in tx: n=%d err=%v", n, err)
		}
		if err := tx.Rollback(r.ctx); err != nil {
			t.Fatal(err)
		}
		if m := r.marker(run); !m.present || m.claimed {
			t.Fatalf("marker = %+v, want present and unclaimed", m)
		}
		if got := r.scopeDisposition(run); got != "pending" {
			t.Fatalf("scope disposition = %q, want pending", got)
		}
	})

	t.Run("a judge completed after the outer pre-check blocks a second judge", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		hooks := 0
		r.svc.judgeBeforeLockHook = func(context.Context) {
			hooks++
			r.insertJudge(run)
		}
		r.reject(run)
		if hooks != 1 {
			t.Fatalf("hook ran %d times, want 1", hooks)
		}
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want only the racing one", n)
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want finished (already decided)", m)
		}
	})

	t.Run("a judge committed while the attempt waits for the target lock blocks a second judge", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		ctx := bounded(t)
		var holder pgx.Tx
		released := make(chan error, 1)
		hooks := 0
		// The hook runs after the outer pre-check, so the attempt reaches the lock with no judge
		// yet. A second transaction takes the target's lock there, the attempt blocks on it, and
		// the holder commits a judge, which is the only thing the in-lock read can see.
		r.svc.judgeBeforeLockHook = func(context.Context) {
			hooks++
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				r.t.Errorf("begin holder: %v", err)
				released <- err
				return
			}
			holder = tx
			t.Cleanup(func() {
				rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = tx.Rollback(rctx)
			})
			if _, err := store.New(tx).LockRunForJudge(ctx, run); err != nil {
				r.t.Errorf("holder lock: %v", err)
				released <- err
				return
			}
			go func() {
				err := func() error {
					for {
						var n int
						// A waiter on THIS target's two-int judge lock (judge.sql LockRunForJudge:
						// class 1970956916, key hashtext(run id)), not any advisory waiter in the DB.
						if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
						  WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
						    AND classid = 1970956916::oid AND objid = hashtext($1::text)::oid AND objsubid = 2`, run.String()).Scan(&n); err != nil {
							return err
						}
						if n > 0 {
							break
						}
						select {
						case <-ctx.Done():
							return errors.New("the attempt never blocked on the target lock")
						case <-time.After(20 * time.Millisecond):
						}
					}
					j, err := store.New(holder).CreateJudgeRun(ctx, store.CreateJudgeRunParams{
						UserID: r.userID, TargetRunID: pgconv.UUID(run), IssueTitle: "t", TriggerSource: "judge", Harness: "claude",
					})
					if err != nil {
						return err
					}
					// Completed, like insertJudge: an active judge could be refused by the create itself.
					if _, err := holder.Exec(ctx, `UPDATE runs SET status = 'completed', finished_at = now() WHERE id = $1`, j.ID); err != nil {
						return err
					}
					return holder.Commit(ctx)
				}()
				if err != nil {
					// Release the lock on failure, or the attempt blocks on it forever.
					rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					_ = holder.Rollback(rctx)
					cancel()
				}
				released <- err
			}()
		}
		r.reject(run)
		select {
		case err := <-released:
			if err != nil {
				t.Fatalf("holder: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("the holder never committed")
		}
		if hooks != 1 {
			t.Fatalf("hook ran %d times, want 1", hooks)
		}
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want only the one committed while the attempt waited", n)
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want finished (already decided)", m)
		}
	})

	t.Run("an existing judge stops the attempt at the outer pre-check", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		r.insertJudge(run)
		hooks := 0
		r.svc.judgeBeforeLockHook = func(context.Context) { hooks++ }
		r.reject(run)
		if hooks != 0 {
			t.Fatalf("the create ran %d times despite an existing judge", hooks)
		}
		if n := r.judges(run); n != 1 {
			t.Fatalf("judges = %d, want 1", n)
		}
	})

	t.Run("concurrent first-time skip refusals keep one row", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		r.reject(run) // the judge is enabled, so the reject created one; it is deleted below and the skips are written directly
		r.exec(`DELETE FROM runs WHERE kind = 'judge' AND target_run_id = $1`, run)
		r.exec(`DELETE FROM judge_skips WHERE target_run_id = $1`, run)
		ctx := bounded(t)
		start := make(chan struct{})
		var wg sync.WaitGroup
		reasons := []string{JudgeSkipNoUsableCredential, JudgeSkipCredentialDisabled}
		errs := make([]error, len(reasons))
		for i, reason := range reasons {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = r.svc.recordJudgeSkipMode(ctx, run, HarnessClaude, reason, true)
			}()
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("insert-once skip: %v", err)
			}
		}
		if n := r.skips(run); n != 1 {
			t.Fatalf("judge_skips rows = %d, want 1", n)
		}
		var first string
		if err := r.pool.QueryRow(ctx, `SELECT reason FROM judge_skips WHERE target_run_id = $1`, run).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if first != reasons[0] && first != reasons[1] {
			t.Fatalf("stored reason %q is neither writer's", first)
		}
		// A later writer never overwrites the first committer's values.
		if err := r.svc.recordJudgeSkipMode(ctx, run, HarnessClaude, JudgeSkipCodexPoolUnavailable, true); err != nil {
			t.Fatal(err)
		}
		var after string
		if err := r.pool.QueryRow(ctx, `SELECT reason FROM judge_skips WHERE target_run_id = $1`, run).Scan(&after); err != nil || after != first {
			t.Fatalf("reason after a later insert-once = %q (%v), want %q", after, err, first)
		}
	})

	t.Run("a recorded skip stops a later attempt even once the credential is usable", func(t *testing.T) {
		r := newRfFix(t)
		r.exec(`UPDATE user_secrets SET is_default = false WHERE user_id = $1 AND kind = 'anthropic_token'`, r.userID)
		failFinish := true
		r.svc.finishRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
			if failFinish {
				return 0, errors.New("finish failed")
			}
			return r.q.FinishRejectFanOut(ctx, id)
		}
		run := r.scopeRun()
		r.reject(run)
		if n := r.skips(run); n != 1 || r.judges(run) != 0 {
			t.Fatalf("skips = %d judges = %d, want one skip and no judge", n, r.judges(run))
		}
		if m := r.marker(run); !m.present {
			t.Fatal("the marker was finished although its finish failed")
		}
		type skipRow struct {
			harness, reason string
			at              time.Time
		}
		read := func() skipRow {
			var row skipRow
			if err := r.pool.QueryRow(r.ctx, `SELECT harness, reason, created_at FROM judge_skips WHERE target_run_id = $1`, run).Scan(&row.harness, &row.reason, &row.at); err != nil {
				t.Fatal(err)
			}
			return row
		}
		before := read()

		// The cause is gone: a fresh decision would now create a judge.
		r.exec(`UPDATE user_secrets SET is_default = true WHERE user_id = $1 AND kind = 'anthropic_token'`, r.userID)
		failFinish = false
		res := r.replay(run)
		if res.judge != judgeAlreadyDecided || !res.finished {
			t.Fatalf("retry = %+v, want already decided and finished", res)
		}
		if n := r.judges(run); n != 0 {
			t.Fatalf("judges = %d, want none: the recorded skip is the decision", n)
		}
		if after := read(); after != before || r.skips(run) != 1 {
			t.Fatalf("skip row changed: %+v -> %+v", before, after)
		}
	})

	t.Run("manual re-judge still creates a judge when one exists", func(t *testing.T) {
		r := newRfFix(t)
		r.svc.SetSettings(fakeSettings{enabled: false}) // no automatic judge on the reject
		run := r.scopeRun()
		r.reject(run)
		r.insertJudge(run)
		r.svc.SetSettings(fakeSettings{enabled: true})
		if _, err := r.svc.RerunJudge(r.ctx, r.userID, false, run); err != nil {
			t.Fatalf("RerunJudge: %v", err)
		}
		if n := r.judges(run); n != 2 {
			t.Fatalf("judges = %d, want the completed one plus the rerun", n)
		}
	})
}

// --- #4868 m2: the Slack-triggered replay, the sweeper pass and the pass's rotation ---

// rfLostRejectStore wraps the reject write: armed, it reports an error for the call. With before
// the statement is never sent (an error ahead of the write); otherwise it runs and commits first, so
// the caller loses only the reply.
type rfLostRejectStore struct {
	Store
	armed  atomic.Bool
	before bool
}

func (s *rfLostRejectStore) RejectRunServerSide(ctx context.Context, arg store.RejectRunServerSideParams) (int64, error) {
	if s.armed.CompareAndSwap(true, false) {
		if s.before {
			return 0, errors.New("error before the reject")
		}
		if _, err := s.Store.RejectRunServerSide(ctx, arg); err != nil {
			return 0, err
		}
		return 0, errors.New("reject reply lost")
	}
	return s.Store.RejectRunServerSide(ctx, arg)
}

// wireRetention makes the fixture's service able to settle a checkpoint ref and returns the number of
// forge deletes it has brokered.
func (r *rfFix) wireRetention() func() int {
	var mu sync.Mutex
	n := 0
	r.svc.SetForgeBaseURLAllowed(func(u string) bool { return strings.HasPrefix(u, "https://forge.e2e") })
	r.svc.SetBackground(func(fn func()) { fn() })
	r.svc.SetRetentionLockPool(r.pool)
	r.svc.SetDeleteCheckpointFn(func(context.Context, pushbroker.DeleteOptions) error {
		mu.Lock()
		n++
		mu.Unlock()
		return nil
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// publishedScopeRun is a scope run that has published a checkpoint, so a terminal write leaves a
// retention record behind for the replay to settle.
func (r *rfFix) publishedScopeRun() uuid.UUID {
	r.t.Helper()
	run := r.scopeRun()
	r.exec(`UPDATE runs SET checkpoint_tip = $2, checkpoint_tip_at = now() WHERE id = $1`, run, retentionTestTip)
	return run
}

// lostReplyReject rejects through a service whose reject call reports an error after the statement
// committed, so the inline fan-out never ran.
func (r *rfFix) lostReplyReject(run uuid.UUID, before bool) error {
	r.t.Helper()
	w := &rfLostRejectStore{Store: r.q, before: before}
	w.armed.Store(true)
	lost := New(w, r.svc.box, testParams())
	lost.SetTxBeginner(r.pool)
	_, err := lost.SubmitInput(r.ctx, r.userID, run, "reject_plan", "no", nil)
	return err
}

func (r *rfFix) waitScope(run uuid.UUID, want string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for r.scopeDisposition(run) != want {
		if time.Now().After(deadline) {
			r.t.Fatalf("scope disposition = %q after 10s, want %q", r.scopeDisposition(run), want)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// waitReplayWG waits for the Slack-triggered replay goroutines, bounded.
func (r *rfFix) waitReplayWG() {
	r.t.Helper()
	done := make(chan struct{})
	go func() { r.svc.rejectReplayWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		r.t.Fatal("the detached reject replay never finished")
	}
}

func (r *rfFix) status(run uuid.UUID) string {
	r.t.Helper()
	return r.row(run).status
}

// pendingMove reports whether ListPendingColumnMoves lists the run, after backdating its stamp.
func (r *rfFix) pendingMove(run uuid.UUID) bool {
	r.t.Helper()
	// The reject itself must have stamped the hand-off; the test only ages that value.
	var stamped bool
	if err := r.pool.QueryRow(r.ctx, `SELECT move_pending_since IS NOT NULL FROM runs WHERE id = $1`, run).Scan(&stamped); err != nil {
		r.t.Fatal(err)
	}
	if !stamped {
		r.t.Fatal("the reject did not write move_pending_since")
	}
	r.exec(`UPDATE runs SET move_pending_since = move_pending_since - interval '10 minutes' WHERE id = $1`, run)
	ids, err := r.q.ListPendingColumnMoves(r.ctx, store.ListPendingColumnMovesParams{
		GraceCutoff:  pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true},
		GiveupCutoff: pgtype.Timestamptz{Time: time.Now().Add(-24 * time.Hour), Valid: true},
		MaxBatch:     1000,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	for _, id := range ids {
		if id == run {
			return true
		}
	}
	return false
}

// wantFullFanOut asserts the complete effect set of one replayed reject, exactly once.
func (r *rfFix) wantFullFanOut(run uuid.UUID, deletes func() int) {
	r.t.Helper()
	if got := r.status(run); got != "failed" {
		r.t.Fatalf("status = %q", got)
	}
	if got := r.scopeDisposition(run); got != "declined" {
		r.t.Fatalf("scope disposition = %q, want declined", got)
	}
	if n := r.judges(run); n != 1 {
		r.t.Fatalf("judges = %d, want 1", n)
	}
	if n := deletes(); n != 1 {
		r.t.Fatalf("checkpoint deletes = %d, want 1 (retention dispatched)", n)
	}
	r.wantEvents("publish:failed") // one failed broadcast, no notify
	if m := r.marker(run); m.present {
		r.t.Fatalf("marker = %+v, want finished", m)
	}
	if !r.pendingMove(run) {
		r.t.Fatal("the run's pending column move is not listed for the reconcile loop")
	}
}

// slackLostCommitReject submits a claimed Slack reject whose COMMIT reports an error after the commit
// landed, so the writer's fan-out never ran. It checks that nothing of the fan-out is visible yet.
func (r *rfFix) slackLostCommitReject(run uuid.UUID) uuid.UUID {
	r.t.Helper()
	r.gcAnchor(run, "g1", "open", 1, 1)
	claim := r.gcClaim(run, "g1", 1, "reject", "open")
	r.ev.reset()
	r.svc.SetTxBeginner(failingCommitBeginner{inner: r.pool, err: errors.New("commit reply lost")})
	_, err := r.gcSubmit(run, "reject_plan", claim, "g1", 1)
	r.svc.SetTxBeginner(r.pool)
	if !errors.Is(err, ErrCommitUncertain) {
		r.t.Fatalf("lost-COMMIT submit = %v, want ErrCommitUncertain", err)
	}
	if got := r.status(run); got != "failed" {
		r.t.Fatalf("status = %q: the reject did not commit", got)
	}
	if m := r.marker(run); !m.present || m.claimed {
		r.t.Fatalf("marker = %+v, want present and unclaimed", m)
	}
	if got := r.scopeDisposition(run); got != "pending" || r.judges(run) != 0 || len(r.ev.list()) != 0 {
		r.t.Fatalf("fan-out ran before the replay: scope=%q judges=%d events=%v", got, r.judges(run), r.ev.list())
	}
	return claim
}

// T1: a Slack reject whose COMMIT reply was lost is completed by the reconciler's detached replay,
// both when the claim is still young (Pending) and when it is stale (Cleared).
func TestSlackRejectLostCommitReplayLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stale   bool
		outcome GateReconcileOutcome
	}{
		{"pending claim", false, GateReconcilePending},
		{"cleared claim", true, GateReconcileCleared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRfFix(t)
			deletes := r.wireRetention()
			run := r.publishedScopeRun()
			claim := r.slackLostCommitReject(run)
			if tc.stale {
				r.gcBackdate(run)
			}
			res, err := r.svc.ReconcileSlackGateClaim(r.ctx, run, claim)
			if err != nil || res.Outcome != tc.outcome || res.ClaimKind != "reject" {
				t.Fatalf("reconcile = %+v, %v, want %v for a reject claim", res, err, tc.outcome)
			}
			r.waitScope(run, "declined")
			r.waitReplayWG()
			r.wantFullFanOut(run, deletes)

			// A repeat reconcile and a repeat forced replay change nothing.
			if _, err := r.svc.ReconcileSlackGateClaim(r.ctx, run, claim); err != nil {
				t.Fatal(err)
			}
			r.waitReplayWG()
			if got := r.svc.replayRejectFanOutForce(r.ctx, run, false, true); got.started {
				t.Fatalf("a replay after the marker finished did work: %+v", got)
			}
			r.wantEvents("publish:failed")
			if n := r.judges(run); n != 1 || deletes() != 1 {
				t.Fatalf("judges = %d deletes = %d after repeats, want 1 and 1", n, deletes())
			}
		})
	}

	t.Run("a reconcile of a reject that never committed restores the claim and fans out nothing", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		r.gcAnchor(run, "g1", "open", 1, 1)
		claim := r.gcClaim(run, "g1", 1, "reject", "open")
		r.gcBackdate(run)
		r.ev.reset()
		res, err := r.svc.ReconcileSlackGateClaim(r.ctx, run, claim)
		if err != nil || res.Outcome != GateReconcileRestored {
			t.Fatalf("reconcile = %+v, %v", res, err)
		}
		r.waitReplayWG()
		if got := r.status(run); got == "failed" || r.judges(run) != 0 || len(r.ev.list()) != 0 {
			t.Fatalf("a reject that never committed was replayed: status=%q judges=%d events=%v", got, r.judges(run), r.ev.list())
		}
	})

	t.Run("a young reject claim that never committed reconciles to pending and its replay does nothing", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		r.gcAnchor(run, "g1", "open", 1, 1)
		claim := r.gcClaim(run, "g1", 1, "reject", "open")
		r.ev.reset()
		res, err := r.svc.ReconcileSlackGateClaim(r.ctx, run, claim)
		if err != nil || res.Outcome != GateReconcilePending {
			t.Fatalf("reconcile = %+v, %v, want pending", res, err)
		}
		r.waitReplayWG()
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want none: the reject never committed", m)
		}
		if got := r.status(run); got == "failed" || r.judges(run) != 0 || len(r.ev.list()) != 0 {
			t.Fatalf("a reject that never committed was replayed: status=%q judges=%d events=%v", got, r.judges(run), r.ev.list())
		}
	})
}

// T2 and T2r: the reject statement commits and its reply is lost, so the inline fan-out never ran;
// the sweeper pass completes it, dispatching retention itself.
func TestReplayRejectFanOutsPassCompletesLostReplyLiveDB(t *testing.T) {
	r := newRfFix(t)
	deletes := r.wireRetention()
	run := r.publishedScopeRun()
	r.ev.reset()
	if err := r.lostReplyReject(run, false); err == nil {
		t.Fatal("the wrapped reject reported success")
	}
	if got := r.status(run); got != "failed" {
		t.Fatalf("status = %q: the statement did not commit", got)
	}
	if m := r.marker(run); !m.present || m.claimed || m.attempts != 0 {
		t.Fatalf("marker = %+v, want present, unclaimed, never attempted", m)
	}
	if got := r.scopeDisposition(run); got != "pending" || r.judges(run) != 0 || deletes() != 0 || len(r.ev.list()) != 0 {
		t.Fatalf("fan-out ran without a replay: scope=%q judges=%d deletes=%d events=%v", got, r.judges(run), deletes(), r.ev.list())
	}

	r.backdate(run)
	n, err := r.svc.ReplayRejectFanOutsPass(r.ctx) // the pass itself, no Sweep
	if err != nil || n != 1 {
		t.Fatalf("pass = %d, %v, want 1 finished", n, err)
	}
	r.wantFullFanOut(run, deletes)

	if n, err := r.svc.ReplayRejectFanOutsPass(r.ctx); err != nil || n != 0 {
		t.Fatalf("second pass = %d, %v, want nothing", n, err)
	}
	r.wantEvents("publish:failed")
	if r.judges(run) != 1 || deletes() != 1 {
		t.Fatalf("judges = %d deletes = %d after the second pass, want 1 and 1", r.judges(run), deletes())
	}
}

// T3: runs the pass must leave alone.
func TestReplayRejectFanOutsPassNegativesLiveDB(t *testing.T) {
	passIdle := func(t *testing.T, r *rfFix) {
		t.Helper()
		if n, err := r.svc.ReplayRejectFanOutsPass(r.ctx); err != nil || n != 0 {
			t.Fatalf("pass = %d, %v, want 0", n, err)
		}
	}

	t.Run("an error before the reject call leaves no marker", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		r.ev.reset()
		if err := r.lostReplyReject(run, true); err == nil {
			t.Fatal("the wrapped reject reported success")
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want none", m)
		}
		passIdle(t, r)
		if got := r.status(run); got != "awaiting_approval" || len(r.ev.list()) != 0 {
			t.Fatalf("status = %q events = %v, want untouched", got, r.ev.list())
		}
	})

	t.Run("a worker-reported plan_rejected failure has no marker", func(t *testing.T) {
		r := newRfFix(t)
		r.liveWorker()
		run := r.scopeRun()
		res, err := r.svc.SubmitInput(r.ctx, r.userID, run, "reject_plan", "no", nil)
		if err != nil || res.ServerSide {
			t.Fatalf("live-poller reject = %+v, %v, want a queued verdict", res, err)
		}
		reason := "plan rejected"
		if _, applied, _, err := r.report(run, StateRequest{State: "failed", ClaimGeneration: i64(1), FailureReason: &reason}); err != nil || !applied {
			t.Fatalf("worker failed report applied=%v err=%v", applied, err)
		}
		if got := r.status(run); got != "failed" {
			t.Fatalf("status = %q", got)
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want none for a worker-reported failure", m)
		}
		before := r.ev.list()
		passIdle(t, r)
		if got := r.ev.list(); !reflect.DeepEqual(got, before) {
			t.Fatalf("the pass changed events: %v -> %v", before, got)
		}
	})

	t.Run("a marker that is not yet due is skipped", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		if err := r.lostReplyReject(run, false); err == nil {
			t.Fatal("the wrapped reject reported success")
		}
		r.ev.reset()
		passIdle(t, r)
		if m := r.marker(run); !m.present || m.claimed || m.attempts != 0 || !m.nextInFuture {
			t.Fatalf("marker = %+v, want untouched (unclaimed, attempts 0, not due)", m)
		}
		if got := r.scopeDisposition(run); got != "pending" || r.judges(run) != 0 || len(r.ev.list()) != 0 {
			t.Fatalf("a not-yet-due marker was replayed: scope=%q judges=%d events=%v", got, r.judges(run), r.ev.list())
		}
	})

	t.Run("a zero-row reject (revision mismatch) leaves no marker", func(t *testing.T) {
		r := newRfFix(t)
		run := r.scopeRun()
		// Call the generated query itself: the service refuses a mismatched revision before it ever
		// reaches RejectRunServerSide, so only a direct call proves the statement fails and marks nothing.
		var rev int64
		if err := r.pool.QueryRow(r.ctx, `SELECT gate_revision FROM runs WHERE id = $1`, run).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		rows, err := r.q.RejectRunServerSide(r.ctx, store.RejectRunServerSideParams{
			ID: run, UserID: r.userID, FailureReason: pgconv.TextOrNull("no"),
			ExpectedGateRevision: pgtype.Int8{Int64: rev + 1000, Valid: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Fatalf("a mismatched revision rejected %d rows, want 0", rows)
		}
		if m := r.marker(run); m.present {
			t.Fatalf("marker = %+v, want none", m)
		}
		if got := r.status(run); got != "awaiting_approval" {
			t.Fatalf("status = %q, want untouched", got)
		}
		passIdle(t, r)
	})
}

// T8: stalled markers cannot starve a healthy one behind them. Each attempt pushes its marker's
// next_attempt_at out before it can stall, so the oldest stalled markers rotate to the back and the
// healthy marker is reached within a few passes.
func TestReplayRejectFanOutsPassRotationLiveDB(t *testing.T) {
	oldB, oldI := rejectReplayPassBudget, rejectReplayItemTimeout
	t.Cleanup(func() { rejectReplayPassBudget, rejectReplayItemTimeout = oldB, oldI })

	for _, tc := range []struct {
		name string
		// stall wires the way the stalled runs fail; healthy runs always take the real path.
		stall func(r *rfFix, stalled map[uuid.UUID]bool)
	}{
		{"stalled claims", func(r *rfFix, stalled map[uuid.UUID]bool) {
			r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
				if stalled[id] {
					<-ctx.Done()
					return 0, ctx.Err()
				}
				return r.svc.claimRejectFanOut(ctx, id)
			}
		}},
		{"transient judge errors", func(r *rfFix, stalled map[uuid.UUID]bool) {
			var mu sync.Mutex
			var current uuid.UUID
			r.svc.rejectReplayAfterCheckHook = func(_ context.Context, id uuid.UUID) {
				mu.Lock()
				current = id
				mu.Unlock()
			}
			r.svc.SetSettings(rfRunSettings{fakeSettings: fakeSettings{enabled: true}, fail: func() bool {
				mu.Lock()
				defer mu.Unlock()
				return stalled[current]
			}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejectReplayPassBudget, rejectReplayItemTimeout = time.Second, 800*time.Millisecond
			r := newRfFix(t)
			s1, s2, h := r.scopeRun(), r.scopeRun(), r.scopeRun()
			for _, run := range []uuid.UUID{s1, s2, h} {
				if err := r.lostReplyReject(run, false); err == nil {
					t.Fatal("the wrapped reject reported success")
				}
			}
			// S1 and S2 are the oldest markers and every marker is due.
			for i, run := range []uuid.UUID{s1, s2, h} {
				r.exec(`UPDATE server_side_reject_fanouts
				        SET next_attempt_at = now() - make_interval(secs => $2), created_at = now() - make_interval(secs => $2)
				        WHERE run_id = $1`, run, float64(300-100*i))
			}
			stalled := map[uuid.UUID]bool{s1: true, s2: true}
			tc.stall(r, stalled)

			passes := 0
			for r.marker(h).present {
				passes++
				if passes > 3 {
					t.Fatalf("the healthy marker was still pending after %d passes", passes-1)
				}
				if _, err := r.svc.ReplayRejectFanOutsPass(r.ctx); err != nil {
					t.Fatal(err)
				}
				waitPassIdle(t, r.svc)
			}
			if n := r.judges(h); n != 1 {
				t.Fatalf("healthy run judges = %d, want 1", n)
			}
			for _, run := range []uuid.UUID{s1, s2} {
				m := r.marker(run)
				if !m.present || m.attempts < 1 || !m.nextInFuture {
					t.Fatalf("stalled marker = %+v, want present, attempted and pushed out", m)
				}
				if tc.name == "stalled claims" && m.claimed {
					t.Fatalf("stalled marker = %+v, want unclaimed", m)
				}
				if tc.name == "transient judge errors" && !m.claimed {
					t.Fatalf("stalled marker = %+v, want claimed (broadcast sent, judge pending)", m)
				}
			}
		})
	}
}

// T8b: the list order is next_attempt_at before created_at. Every marker is due, the stalled ones
// are the OLDER by created_at but their next attempt is later than the healthy marker's, and the pass
// budget fits one stalled attempt: the healthy marker must finish in the first pass.
func TestReplayRejectFanOutsPassOrdersByNextAttemptLiveDB(t *testing.T) {
	oldB, oldI := rejectReplayPassBudget, rejectReplayItemTimeout
	t.Cleanup(func() { rejectReplayPassBudget, rejectReplayItemTimeout = oldB, oldI })
	// The healthy marker's real claim, judge and retention get the full item timeout; one stalled
	// attempt (2.5s) plus most of a second still exhausts the budget before h under created_at order.
	rejectReplayPassBudget, rejectReplayItemTimeout = 3*time.Second, 2500*time.Millisecond

	r := newRfFix(t)
	s1, s2, h := r.scopeRun(), r.scopeRun(), r.scopeRun()
	for _, run := range []uuid.UUID{s1, s2, h} {
		if err := r.lostReplyReject(run, false); err == nil {
			t.Fatal("the wrapped reject reported success")
		}
	}
	for _, tc := range []struct {
		run         uuid.UUID
		created, at string
	}{
		{s1, "1 hour", "1 second"},
		{s2, "1 hour", "1 second"},
		{h, "1 minute", "30 seconds"},
	} {
		r.exec(`UPDATE server_side_reject_fanouts
		        SET created_at = now() - $2::interval, next_attempt_at = now() - $3::interval WHERE run_id = $1`, tc.run, tc.created, tc.at)
	}
	stalled := map[uuid.UUID]bool{s1: true, s2: true}
	r.svc.claimRejectFanOutFn = func(ctx context.Context, id uuid.UUID) (int64, error) {
		if stalled[id] {
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return r.svc.claimRejectFanOut(ctx, id)
	}
	if _, err := r.svc.ReplayRejectFanOutsPass(r.ctx); err != nil {
		t.Fatal(err)
	}
	waitPassIdle(t, r.svc)
	if m := r.marker(h); m.present {
		t.Fatalf("healthy marker = %+v, want finished in the first pass", m)
	}
	if n := r.judges(h); n != 1 {
		t.Fatalf("healthy run judges = %d, want 1", n)
	}
}

// Two full replays of one marker that both read it unclaimed race the claim and the finish: exactly
// one broadcasts, one judge exists, the scope is declined, the marker is gone, and only the replay
// whose delete removed the row reports it finished.
func TestRejectFanOutConcurrentFullReplaysLiveDB(t *testing.T) {
	r := newRfFix(t)
	run := r.scopeRun()
	if err := r.lostReplyReject(run, false); err == nil {
		t.Fatal("the wrapped reject reported success")
	}
	if m := r.marker(run); !m.present || m.claimed {
		t.Fatalf("marker = %+v, want present and unclaimed", m)
	}
	r.ev.reset()

	var arrived atomic.Int32
	bothIn := make(chan struct{})
	r.svc.rejectReplayAfterCheckHook = func(context.Context, uuid.UUID) {
		if arrived.Add(1) == 2 {
			close(bothIn)
		}
		select {
		case <-bothIn:
		case <-time.After(10 * time.Second):
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	results := make(chan rejectReplayResult, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- r.svc.replayRejectFanOutForce(ctx, run, false, true) }()
	}
	var got []rejectReplayResult
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			got = append(got, res)
		case <-ctx.Done():
			t.Fatal("a replay never finished")
		}
	}
	if arrived.Load() != 2 {
		t.Fatalf("replays that observed the marker = %d, want 2", arrived.Load())
	}
	finished, claimed := 0, 0
	for _, res := range got {
		if !res.started {
			t.Fatalf("a replay did not start: %+v", res)
		}
		// Both must reach the finish step, so the loser's 0-row delete is what is tested.
		if res.judge == judgeTransient {
			t.Fatalf("a replay took a transient judge outcome and skipped finish: %+v", res)
		}
		if res.finished {
			finished++
		}
		if res.claimedNow {
			claimed++
		}
	}
	if finished != 1 || claimed != 1 {
		t.Fatalf("finished = %d claimedNow = %d across %+v, want exactly 1 and 1", finished, claimed, got)
	}
	if n := r.ev.count("publish:failed"); n != 1 {
		t.Fatalf("failed broadcasts = %d (%v), want 1", n, r.ev.list())
	}
	if n := r.judges(run); n != 1 {
		t.Fatalf("judges = %d, want 1", n)
	}
	if got := r.scopeDisposition(run); got != "declined" {
		t.Fatalf("scope disposition = %q, want declined", got)
	}
	if m := r.marker(run); m.present {
		t.Fatalf("marker = %+v, want finished", m)
	}
}

func waitPassIdle(t *testing.T, s *Service) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.rejectReplayRunning.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the pass body never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// rfRunSettings fails JudgeEnabled while fail reports true (the run under replay).
type rfRunSettings struct {
	fakeSettings
	fail func() bool
}

func (s rfRunSettings) JudgeEnabled(ctx context.Context) (bool, error) {
	if s.fail() {
		return false, errors.New("settings read failed")
	}
	return s.fakeSettings.JudgeEnabled(ctx)
}
