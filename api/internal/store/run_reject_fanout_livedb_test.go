package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4868: RejectRunServerSide writes the run_reject_fanouts marker in the same statement as the
// reject, and the lease, broadcast claim and DELETE are fenced on the lease token. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

func TestRejectRunServerSideMarkerLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	ts := func(d time.Duration) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Now().UTC().Truncate(time.Microsecond).Add(d), Valid: true}
	}
	reject := func(run uuid.UUID, now pgtype.Timestamptz, expected pgtype.Int8) int64 {
		t.Helper()
		n, err := fx.q.RejectRunServerSide(fx.ctx, store.RejectRunServerSideParams{
			ID: run, UserID: fx.userID, FailureReason: pgtype.Text{String: "no", Valid: true}, Now: now, ExpectedGateRevision: expected,
		})
		if err != nil {
			t.Fatalf("RejectRunServerSide: %v", err)
		}
		return n
	}
	markers := func(run uuid.UUID) int {
		t.Helper()
		var n int
		if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	lease := func(run uuid.UUID, now pgtype.Timestamptz) (store.LeaseRejectFanOutRow, error) {
		return fx.q.LeaseRejectFanOut(fx.ctx, store.LeaseRejectFanOutParams{Now: now, RunID: run, LeaseSecs: 120})
	}

	t.Run("one marker per reject, stamped with the given clock", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		now := ts(-time.Hour)
		if n := reject(run, now, pgtype.Int8{}); n != 1 {
			t.Fatalf("reject rows = %d, want 1", n)
		}
		var created time.Time
		if err := fx.pool.QueryRow(fx.ctx, `SELECT created_at FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&created); err != nil {
			t.Fatalf("no marker: %v", err)
		}
		if !created.Equal(now.Time) {
			t.Fatalf("marker created_at = %v, want %v", created, now.Time)
		}
		if got := fx.status(run); got != "failed" {
			t.Fatalf("status = %s", got)
		}
	})
	t.Run("a revision mismatch rejects nothing and writes no marker", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		if n := reject(run, ts(0), pgtype.Int8{Int64: 7, Valid: true}); n != 0 {
			t.Fatalf("reject rows = %d, want 0", n)
		}
		if markers(run) != 0 || fx.status(run) != "awaiting_approval" {
			t.Fatalf("marker rows = %d, status = %s, want none and untouched", markers(run), fx.status(run))
		}
	})
	t.Run("a terminal run rejects nothing and writes no marker", func(t *testing.T) {
		run := fx.run(wpRun{status: "completed"})
		if n := reject(run, ts(0), pgtype.Int8{}); n != 0 || markers(run) != 0 {
			t.Fatalf("reject rows = %d, markers = %d, want none", n, markers(run))
		}
	})
	t.Run("a pre-seeded marker still counts the reject and is refreshed", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO run_reject_fanouts (run_id, created_at, attempts) VALUES ($1, now() - interval '1 day', 3)`, run)
		now := ts(-time.Minute)
		if n := reject(run, now, pgtype.Int8{}); n != 1 {
			t.Fatalf("reject rows = %d, want 1 (DO UPDATE counts as an affected row)", n)
		}
		var created time.Time
		if err := fx.pool.QueryRow(fx.ctx, `SELECT created_at FROM run_reject_fanouts WHERE run_id = $1`, run).Scan(&created); err != nil || !created.Equal(now.Time) {
			t.Fatalf("marker created_at = %v (%v), want %v", created, err, now.Time)
		}
	})
	t.Run("a concurrent second lease gets no row", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		reject(run, ts(-time.Hour), pgtype.Int8{})
		now := ts(0)
		tx1, err := fx.pool.Begin(fx.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx1.Rollback(fx.ctx) }()
		row, err := store.New(tx1).LeaseRejectFanOut(fx.ctx, store.LeaseRejectFanOutParams{Now: now, RunID: run, LeaseSecs: 120})
		if err != nil || row.Token != 1 || !row.Owed {
			t.Fatalf("first lease = (%+v, %v), want token 1, owed", row, err)
		}
		second := make(chan error, 1)
		go func() {
			_, err := lease(run, now)
			second <- err
		}()
		time.Sleep(200 * time.Millisecond) // the second UPDATE waits on the first one's row lock
		if err := tx1.Commit(fx.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-second:
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("second lease = %v, want no row", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the second lease never returned")
		}
	})
	t.Run("the backoff doubles per attempt up to the cap", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		reject(run, ts(-time.Hour), pgtype.Int8{})
		t0 := ts(-3 * time.Hour)
		at := func(d time.Duration) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t0.Time.Add(d), Valid: true} }
		if row, err := lease(run, t0); err != nil || row.Token != 1 {
			t.Fatalf("lease 1 = (%+v, %v)", row, err)
		}
		if _, err := lease(run, at(119*time.Second)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("lease inside the 2 min backoff = %v, want no row", err)
		}
		if row, err := lease(run, at(121*time.Second)); err != nil || row.Token != 2 {
			t.Fatalf("lease 2 = (%+v, %v)", row, err)
		}
		if _, err := lease(run, at(121*time.Second+239*time.Second)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("lease inside the 4 min backoff = %v, want no row", err)
		}
		if row, err := lease(run, at(121*time.Second+241*time.Second)); err != nil || row.Token != 3 {
			t.Fatalf("lease 3 = (%+v, %v)", row, err)
		}
		// The exponent stops at 6: 128 minutes however many attempts.
		mustExec(fx.ctx, t, fx.pool, `UPDATE run_reject_fanouts SET attempts = 20, leased_at = $2 WHERE run_id = $1`, run, t0.Time)
		if _, err := lease(run, at(127*time.Minute)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("lease inside the capped backoff = %v, want no row", err)
		}
		if row, err := lease(run, at(129*time.Minute)); err != nil || row.Token != 21 {
			t.Fatalf("lease past the cap = (%+v, %v), want token 21", row, err)
		}
	})
	t.Run("owed follows the run's committed reject", func(t *testing.T) {
		rejected := fx.run(wpRun{status: "awaiting_approval"})
		reject(rejected, ts(-time.Hour), pgtype.Int8{})
		if row, err := lease(rejected, ts(0)); err != nil || !row.Owed {
			t.Fatalf("lease of a rejected run = (%+v, %v), want owed", row, err)
		}
		other := fx.run(wpRun{status: "awaiting_approval"})
		mustExec(fx.ctx, t, fx.pool, `INSERT INTO run_reject_fanouts (run_id, created_at) VALUES ($1, now())`, other)
		if row, err := lease(other, ts(0)); err != nil || row.Owed {
			t.Fatalf("lease of a run that was not rejected = (%+v, %v), want not owed", row, err)
		}
	})
	t.Run("the broadcast claim and the DELETE honour the token", func(t *testing.T) {
		run := fx.run(wpRun{status: "awaiting_approval"})
		reject(run, ts(-time.Hour), pgtype.Int8{})
		row, err := lease(run, ts(0))
		if err != nil {
			t.Fatal(err)
		}
		claim := func(token int32) int64 {
			t.Helper()
			n, err := fx.q.ClaimRejectFanOutBroadcast(fx.ctx, store.ClaimRejectFanOutBroadcastParams{Now: ts(0), RunID: run, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		del := func(token int32) int64 {
			t.Helper()
			n, err := fx.q.DeleteRejectFanOut(fx.ctx, store.DeleteRejectFanOutParams{RunID: run, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := claim(row.Token + 1); n != 0 {
			t.Fatalf("claim with a stale token = %d rows, want 0", n)
		}
		if n := claim(row.Token); n != 1 {
			t.Fatalf("claim with the lease token = %d rows, want 1", n)
		}
		if n := claim(row.Token); n != 0 {
			t.Fatalf("second claim = %d rows, want 0 (at most once)", n)
		}
		if n := del(row.Token + 1); n != 0 || markers(run) != 1 {
			t.Fatalf("delete with a stale token = %d rows, markers = %d, want 0 and the marker kept", n, markers(run))
		}
		if n := del(row.Token); n != 1 || markers(run) != 0 {
			t.Fatalf("delete with the lease token = %d rows, markers = %d, want 1 and none", n, markers(run))
		}
	})
	t.Run("the sweep list honours the idle window, the backoff and the order", func(t *testing.T) {
		fresh := fx.run(wpRun{status: "awaiting_approval"})
		leased := fx.run(wpRun{status: "awaiting_approval"})
		now := ts(0)
		reject(fresh, now, pgtype.Int8{})
		reject(leased, ts(-2*time.Hour), pgtype.Int8{})
		if _, err := lease(leased, ts(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		list := func(at pgtype.Timestamptz) []uuid.UUID {
			t.Helper()
			ids, err := fx.q.ListDueRejectFanOuts(fx.ctx, store.ListDueRejectFanOutsParams{Now: at, IdleSecs: 30, LeaseSecs: 120})
			if err != nil {
				t.Fatal(err)
			}
			return ids
		}
		if got := list(ts(29 * time.Second)); slices.Contains(got, fresh) || !slices.Contains(got, leased) {
			t.Fatalf("list at +29s = %v, want the leased marker only", got)
		}
		got := list(ts(31 * time.Second))
		if !slices.Contains(got, fresh) || !slices.Contains(got, leased) {
			t.Fatalf("list at +31s = %v, want both", got)
		}
		if slices.Index(got, leased) > slices.Index(got, fresh) {
			t.Fatalf("list = %v, want the leased marker (older activity) first", got)
		}
	})
}
