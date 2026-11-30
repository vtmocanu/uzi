package workersvc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// Issue #4868: a server-side plan reject whose COMMIT reply was lost leaves the run failed with its
// terminal fan-out (scope settle, failed broadcast, notify, judge) never run. These two regressions
// drive the two lost-reply shapes end to end through the public seams only (the Slack claimed write
// plus ReconcileSlackGateClaim, and the autocommit write plus Sweep), so they run against the
// pre-fix tree as well and fail there at the behavioural assertion: the scope row is still pending
// and nothing was broadcast.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// rfBcast records every published state per run.
type rfBcast struct {
	mu     sync.Mutex
	states map[uuid.UUID][]string
}

func (b *rfBcast) PublishMessage(uuid.UUID, int32, string, string, string, string, []byte, time.Time) {
}
func (b *rfBcast) PublishState(run uuid.UUID, s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = map[uuid.UUID][]string{}
	}
	b.states[run] = append(b.states[run], s)
}
func (b *rfBcast) PublishHealth(uuid.UUID, string, string, bool) {}
func (b *rfBcast) PublishInput(uuid.UUID)                        {}

// count is how many times the run was published with the status.
func (b *rfBcast) count(run uuid.UUID, status string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, s := range b.states[run] {
		if s == status {
			n++
		}
	}
	return n
}

// rfLifecycle records every Notify per run.
type rfLifecycle struct {
	mu    sync.Mutex
	calls map[uuid.UUID][]string
}

func (l *rfLifecycle) Notify(run uuid.UUID, status string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.calls == nil {
		l.calls = map[uuid.UUID][]string{}
	}
	l.calls[run] = append(l.calls[run], status)
}

func (l *rfLifecycle) count(run uuid.UUID, status string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.calls[run] {
		if s == status {
			n++
		}
	}
	return n
}

// rfFix is a gate fixture whose service runs over the fault interceptor, with the judge on and a
// skewable API clock.
type rfFix struct {
	*gateFix
	icpt *interceptDBTX
	bc   *rfBcast
	lc   *rfLifecycle
	skew atomic.Int64 // nanoseconds added to the API clock
}

func newRFFix(t *testing.T) *rfFix {
	t.Helper()
	g := newGateFix(t, 3)
	icpt := &interceptDBTX{DBTX: g.pool}
	box := newBox(t)
	params := testParams()
	params.RunGateRefusalMax = 3
	svc := New(store.New(icpt), box, params)
	svc.SetVault(vault.NewPostgres(box, g.pool))
	svc.SetTxBeginner(interceptBeginner{pool: g.pool, d: icpt})
	f := &rfFix{gateFix: g, icpt: icpt, bc: &rfBcast{}, lc: &rfLifecycle{}}
	svc.SetBroadcaster(f.bc)
	svc.SetLifecycle(f.lc)
	svc.SetSettings(fakeSettings{enabled: true})
	svc.SetClock(func() time.Time { return time.Now().Add(time.Duration(f.skew.Load())) })
	g.svc = svc
	g.exec(`UPDATE users SET judge_enabled = true WHERE id = $1`, g.userID)
	return f
}

// advance moves the API clock forward.
func (f *rfFix) advance(d time.Duration) { f.skew.Add(int64(d)) }

// seedScope gives the run a scope ceiling and a pending scope audit row.
func (f *rfFix) seedScope(run uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE runs SET scope_ceiling = 1 WHERE id = $1`, run)
	f.exec(`INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'scope', 'narrow the scope')`, run)
}

// scopeDisposition is the scope audit row's disposition, nil while pending.
func (f *rfFix) scopeDisposition(run uuid.UUID) *string {
	f.t.Helper()
	var d *string
	if err := f.pool.QueryRow(f.ctx, `SELECT disposition FROM run_user_inputs WHERE run_id = $1 AND kind = 'scope'`, run).Scan(&d); err != nil {
		f.t.Fatalf("read scope disposition: %v", err)
	}
	return d
}

func (f *rfFix) judgeCount(run uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM runs WHERE kind = 'judge' AND target_run_id = $1`, run).Scan(&n); err != nil {
		f.t.Fatalf("count judges: %v", err)
	}
	return n
}

// wantEffects asserts the run's terminal fan-out ran exactly once.
func (f *rfFix) wantEffects(t *testing.T, run uuid.UUID, label string) {
	t.Helper()
	if d := f.scopeDisposition(run); d == nil || *d != "declined" {
		t.Fatalf("%s: scope disposition = %v, want declined", label, d)
	}
	if n := f.bc.count(run, "failed"); n != 1 {
		t.Fatalf("%s: failed broadcasts = %d, want 1", label, n)
	}
	if n := f.lc.count(run, "failed"); n != 1 {
		t.Fatalf("%s: notify kicks = %d, want 1", label, n)
	}
	if n := f.judgeCount(run); n != 1 {
		t.Fatalf("%s: judge runs = %d, want 1", label, n)
	}
}

// wantNoEffects asserts nothing of the fan-out ran.
func (f *rfFix) wantNoEffects(t *testing.T, run uuid.UUID, label string) {
	t.Helper()
	if d := f.scopeDisposition(run); d != nil {
		t.Fatalf("%s: scope disposition = %q, want pending", label, *d)
	}
	if n := f.bc.count(run, "failed"); n != 0 {
		t.Fatalf("%s: failed broadcasts = %d, want 0", label, n)
	}
	if n := f.lc.count(run, "failed"); n != 0 {
		t.Fatalf("%s: notify kicks = %d, want 0", label, n)
	}
	if n := f.judgeCount(run); n != 0 {
		t.Fatalf("%s: judge runs = %d, want 0", label, n)
	}
}

func (f *rfFix) sweep(t *testing.T) SweepResult {
	t.Helper()
	res, err := f.svc.Sweep(f.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	return res
}

// A Slack reject whose COMMIT reply was lost: the writer returns ErrCommitUncertain before its
// fan-out. The reconcile that settles the claim later must replay it, once.
func TestRejectFanOutReplaysAfterSlackLostCommitLiveDB(t *testing.T) {
	f := newRFFix(t)
	f.staleWorker() // server-side reject branch
	run := f.gatedRun()
	f.seedScope(run)
	f.gcAnchor(run, "g1", "open", 1, 1)
	claim := f.gcClaim(run, "g1", 1, "reject", "open")

	// One-shot fault: the COMMIT really lands, then reports an error.
	cause := errors.New("connection reset")
	f.svc.SetTxBeginner(failingCommitBeginner{inner: interceptBeginner{pool: f.pool, d: f.icpt}, err: cause})
	_, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1)
	f.svc.SetTxBeginner(interceptBeginner{pool: f.pool, d: f.icpt}) // restored right after the submit
	if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, cause) {
		t.Fatalf("submit = %v, want ErrCommitUncertain wrapping %v", err, cause)
	}
	if r := f.row(run); r.status != "failed" {
		t.Fatalf("setup: run = %+v, want failed (the reject committed)", r)
	}
	f.wantNoEffects(t, run, "after the lost reply")

	for i := 0; i < 3; i++ { // repeated reconciles change nothing beyond the first replay
		if _, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		f.wantEffects(t, run, "after reconcile")
	}
}

// A web or CLI reject whose autocommit reply was lost: no surface retries it, so the sweep must.
func TestRejectFanOutReplaysAfterLostAutocommitReplyLiveDB(t *testing.T) {
	f := newRFFix(t)
	f.staleWorker()
	run := f.gatedRun()
	f.seedScope(run)

	// The real reject commits, then the reply is lost.
	cause := errors.New("connection reset")
	remove := f.icpt.add(&interceptFault{name: "RejectRunServerSide", after: func(context.Context, []any) error { return cause }})
	_, err := f.submit(run, "reject_plan", nil, SubmitInputOptions{})
	remove()
	if !errors.Is(err, cause) {
		t.Fatalf("submit = %v, want the lost-reply error", err)
	}
	if r := f.row(run); r.status != "failed" {
		t.Fatalf("setup: run = %+v, want failed (the reject committed)", r)
	}
	f.wantNoEffects(t, run, "after the lost reply")

	f.advance(31 * time.Second) // past the sweep's idle window, under the 45 s heartbeat-stale window
	f.sweep(t)
	f.wantEffects(t, run, "after the sweep")
	f.sweep(t)
	f.wantEffects(t, run, "after a second sweep")
}
