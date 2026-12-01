package workersvc

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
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
	if !res.started || res.claimedNow || res.published || !res.finished {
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
	r.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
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
			tx := r.rejectTx(run)
			ctx := bounded(t)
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
		r.reject(run) // a failed run, judge disabled below is irrelevant: skips are written directly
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
