package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Base-compatible regression legs for the server-side plan reject fan-out replay (#4868). They use
// only symbols that exist without the replay (the gate fixture, the Slack claim helpers, the commit
// failure beginner, SubmitInput, ReconcileSlackGateClaim and Sweep), and reach the replay only through
// an optional-interface check, so the file compiles and runs on a tree that lacks it. There they fail
// at the scope assertion: a reject whose COMMIT reply was lost never settles its scope input.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// regScopeRun is a gated run carrying a pending scope directive, rejected server-side once the
// fixture's worker is stale.
func regScopeRun(f *gateFix) uuid.UUID {
	f.t.Helper()
	run := f.gatedRun()
	f.exec(`UPDATE runs SET scope_ceiling = 1 WHERE id = $1`, run)
	f.exec(`INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'scope', 'narrow it')`, run)
	return run
}

func regScopeDisposition(f *gateFix, run uuid.UUID) string {
	f.t.Helper()
	var d string
	if err := f.pool.QueryRow(f.ctx, `SELECT coalesce(disposition, 'pending') FROM run_user_inputs WHERE run_id = $1 AND kind = 'scope'`, run).Scan(&d); err != nil {
		f.t.Fatal(err)
	}
	return d
}

// regWantScope polls the scope input's disposition for up to 10 s.
func regWantScope(f *gateFix, run uuid.UUID, want string) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for regScopeDisposition(f, run) != want {
		if time.Now().After(deadline) {
			f.t.Fatalf("scope disposition = %q after 10s, want %q", regScopeDisposition(f, run), want)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// regLostRejectStore commits the reject statement and then reports an error for the call.
type regLostRejectStore struct{ Store }

func (s regLostRejectStore) RejectRunServerSide(ctx context.Context, arg store.RejectRunServerSideParams) (int64, error) {
	if _, err := s.Store.RejectRunServerSide(ctx, arg); err != nil {
		return 0, err
	}
	return 0, errors.New("reject reply lost")
}

func TestRegressionSlackRejectLostCommitSettlesScopeLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.staleWorker()
	run := regScopeRun(f)
	f.gcAnchor(run, "g1", "open", 1, 1)
	claim := f.gcClaim(run, "g1", 1, "reject", "open")

	f.svc.SetTxBeginner(failingCommitBeginner{inner: f.pool, err: errors.New("commit reply lost")})
	_, err := f.gcSubmit(run, "reject_plan", claim, "g1", 1)
	f.svc.SetTxBeginner(f.pool)
	if !errors.Is(err, ErrCommitUncertain) {
		t.Fatalf("lost-COMMIT submit = %v, want ErrCommitUncertain", err)
	}
	if got := f.row(run).status; got != "failed" {
		t.Fatalf("status = %q: the reject did not commit", got)
	}

	res, err := f.svc.ReconcileSlackGateClaim(f.ctx, run, claim)
	if err != nil || res.Outcome != GateReconcilePending {
		t.Fatalf("reconcile = %+v, %v, want pending", res, err)
	}
	regWantScope(f, run, "declined")
}

func TestRegressionAutocommitLostReplySettlesScopeLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.staleWorker()
	run := regScopeRun(f)

	lost := New(regLostRejectStore{Store: f.q}, f.svc.box, testParams())
	lost.SetTxBeginner(f.pool)
	if _, err := lost.SubmitInput(f.ctx, f.userID, run, "reject_plan", "no", nil); err == nil {
		t.Fatal("the wrapped reject reported success")
	}
	if got := f.row(run).status; got != "failed" {
		t.Fatalf("status = %q: the statement did not commit", got)
	}

	// Make any recovery marker due; the table does not exist without the replay.
	if _, err := f.pool.Exec(f.ctx, `UPDATE server_side_reject_fanouts SET next_attempt_at = now() - interval '1 minute' WHERE run_id = $1`, run); err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
			t.Fatal(err)
		}
	}
	if p, ok := any(f.svc).(interface {
		ReplayRejectFanOutsPass(context.Context) (int64, error)
	}); ok {
		if _, err := p.ReplayRejectFanOutsPass(f.ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		_, _ = f.svc.Sweep(f.ctx) // a sweep error is not the assertion under test
	}
	regWantScope(f, run, "declined")
}
