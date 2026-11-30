package workersvc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4838: the run-row fence of a publication_forge_auth_rejected hold. While
// runs.publication_auth_hold_generation equals claim_generation, a late same-generation worker
// report and a same-generation readoption must not end or revive the hold, including through the
// owner's Resume (queued, same worker and generation) until the next claim moves the generation.
//
// These tests seed the held state with plain SQL and drive SetState, Heartbeat, ClaimRun and the
// store statements, never the new typed report, so they run unchanged against a tree that lacks the
// fence. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// A timer alone can release the lock before the writer reaches PostgreSQL.
// Observe a connection waiting on this transaction before testing the write predicate.
func waitForPublicationParkWriter(t *testing.T, f *fenceFixture, tx pgx.Tx, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.env.ctx, 5*time.Second)
	defer cancel()
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		err := f.env.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case <-done:
			t.Fatal("writer finished before it waited on the park transaction")
		case <-ctx.Done():
			t.Fatal("writer did not wait on the park transaction")
		case <-ticker.C:
		}
	}
}

type fenceFixture struct {
	*publicationParkFixture
	nonce string
}

func newFenceFixture(t *testing.T) *fenceFixture {
	t.Helper()
	pf := newPublicationParkFixture(t, time.Hour)
	nonce := "fence-" + uuid.NewString()
	pf.env.exec(`UPDATE workers SET snapshot_register_nonce=$2, snapshot_epoch=0, status='online', last_heartbeat_at=now() WHERE id=$1`, pf.workerID, nonce)
	return &fenceFixture{publicationParkFixture: pf, nonce: nonce}
}

// seedHold puts the running run into the owner hold the typed report produces, with the fence at
// its current generation. The side reason is one the schema accepts before and after the change.
func (f *fenceFixture) seedHold(t *testing.T) {
	t.Helper()
	f.env.exec(`UPDATE runs SET status='recovery_wait', status_since=now(), recovery_wait_count=recovery_wait_count+1,
	  recovery_wait_cause='forge_unreachable', recovery_wait_phase='publication', recovery_retry_not_before=NULL,
	  publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID)
	f.env.exec(`UPDATE run_publication_resume SET hold_reason='publication_model_required', park_total=park_total+1,
	  wait_started_at=now(), first_wait_at=now() WHERE run_id=$1 AND state='active'`, f.runID)
}

func (f *fenceFixture) resume(t *testing.T) {
	t.Helper()
	ok, err := f.svc.ResumePublicationForgeHold(f.env.ctx, f.userID, f.run(t))
	if err != nil || !ok {
		t.Fatalf("ResumePublicationForgeHold = %v, %v", ok, err)
	}
}

func (f *fenceFixture) heartbeat(t *testing.T, epoch int64, entries ...ActiveRunEntry) {
	t.Helper()
	if entries == nil {
		entries = []ActiveRunEntry{}
	}
	if _, err := f.svc.Heartbeat(f.env.ctx, hbWorker(t, f.env, f.workerID), nil, nil, &ActiveSnapshot{
		SnapshotEpoch: epoch, RegisterNonce: f.nonce, Active: entries,
	}); err != nil {
		t.Fatalf("Heartbeat epoch %d: %v", epoch, err)
	}
}

// claimRun is ClaimRun inside the transaction a real claim runs in: the worker row locked and both
// run-fence opt-ins set, which a run with an active publication intent requires to change state.
func (f *fenceFixture) claimRun(t *testing.T, params store.ClaimRunParams) (store.Run, error) {
	t.Helper()
	ctx := f.env.ctx
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if err := optInRunFences(ctx, q, f.workerID, false); err != nil {
		t.Fatal(err)
	}
	run, err := q.ClaimRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return run, nil
}

func (f *fenceFixture) fenceColumn(t *testing.T) pgtype.Int8 {
	t.Helper()
	var v pgtype.Int8
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT publication_auth_hold_generation FROM runs WHERE id=$1`, f.runID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// rowImage is the run row facts a refused report must leave untouched.
func (f *fenceFixture) rowImage(t *testing.T) string {
	t.Helper()
	var img string
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT concat_ws('|', status, claim_generation::text, coalesce(worker_id::text,''),
	  status_since::text, updated_at::text, coalesce(recovery_wait_cause,''), coalesce(recovery_wait_phase,''),
	  coalesce(claim_released_at::text,''), requeue_count::text, coalesce(fail_origin,''))
	  FROM runs WHERE id=$1`, f.runID).Scan(&img); err != nil {
		t.Fatal(err)
	}
	return img
}

func (f *fenceFixture) wantUnchanged(t *testing.T, step, want string) {
	t.Helper()
	if got := f.rowImage(t); got != want {
		t.Fatalf("%s changed the run row:\n got %s\nwant %s", step, got, want)
	}
}

func (f *fenceFixture) wantIntentAndCustody(t *testing.T) {
	t.Helper()
	if s := f.side(t); s.State != "active" {
		t.Fatalf("intent state = %s, want active", s.State)
	}
	if st, ev := f.hold(t); st != "open" || ev.Valid {
		t.Fatalf("original custody hold = %s/%v, want open", st, ev)
	}
}

func (f *fenceFixture) lateReport(t *testing.T, state string, gen *int64) (store.Run, bool, error) {
	t.Helper()
	req := StateRequest{State: state, ClaimGeneration: gen}
	if state == "failed" {
		req.FailureReason = strPtr("late flight died")
	}
	return f.svc.SetState(f.env.ctx, f.wkr, f.runID, req)
}

// A late same-generation failed report of the parking flight cannot end the hold.
func TestPublicationAuthFenceLateFailedRefusedLiveDB(t *testing.T) {
	gen1 := func() *int64 { return i64Ptr(1) }
	cases := []struct {
		name string
		gen  func() *int64
	}{
		{"stamped same-generation failed (journal replay shape)", gen1},
		{"unstamped failed", func() *int64 { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFenceFixture(t)
			f.seedHold(t)
			before := f.rowImage(t)
			run, applied, err := f.lateReport(t, "failed", tc.gen())
			if err != nil || applied || run.Status != "recovery_wait" {
				t.Fatalf("late failed = status %q applied=%v err=%v, want a refused no-op on recovery_wait", run.Status, applied, err)
			}
			f.wantUnchanged(t, "the late failed report", before)
			f.wantIntentAndCustody(t)
		})
	}

	t.Run("branch_moved supersede replay", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		before := f.rowImage(t)
		moved := true
		run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, StateRequest{
			State: "failed", ClaimGeneration: i64Ptr(1), BranchMoved: &moved, FailureReason: strPtr("branch moved"),
		})
		if err != nil || applied || run.Status != "recovery_wait" {
			t.Fatalf("branch_moved replay = %q applied=%v err=%v, want a refused no-op", run.Status, applied, err)
		}
		f.wantUnchanged(t, "the branch_moved replay", before)
	})

	t.Run("old generation is stale_claim once a newer claim exists", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.reclaim(t, 2)
		before := f.rowImage(t)
		_, applied, err := f.lateReport(t, "failed", gen1())
		if !errors.Is(err, ErrStaleClaim) || applied {
			t.Fatalf("old-generation failed = applied=%v err=%v, want ErrStaleClaim", applied, err)
		}
		f.wantUnchanged(t, "the old-generation report", before)
	})

	t.Run("a stamped cancel still ends the run", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.env.exec(`UPDATE runs SET stop_kind='cancelled', stop_reason='owner cancel' WHERE id=$1`, f.runID)
		run, applied, err := f.lateReport(t, "failed", gen1())
		if err != nil || !applied || run.Status != "cancelled" {
			t.Fatalf("stamped cancel = status %q applied=%v err=%v, want cancelled", run.Status, applied, err)
		}
	})

	t.Run("an existing publication reason without the fence behaves as before", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.env.exec(`UPDATE runs SET publication_auth_hold_generation=NULL WHERE id=$1`, f.runID)
		run, applied, err := f.lateReport(t, "failed", gen1())
		if err != nil || !applied || run.Status != "failed" {
			t.Fatalf("unfenced failed = status %q applied=%v err=%v, want failed", run.Status, applied, err)
		}
	})
}

// A failed report that skips the outer row lock (no generation) reaches the SQL statement, which
// must re-evaluate the fence under the lock a concurrent park holds: the failed report started
// while the park transaction was open must not end the hold once the park commits.
func TestPublicationAuthFenceParkVersusUnstampedFailedRaceLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A: the park write, holding the run row lock until commit.
	if _, err := tx.Exec(ctx, `UPDATE runs SET status='recovery_wait', status_since=now(), recovery_wait_count=recovery_wait_count+1,
	  recovery_wait_cause='forge_unreachable', recovery_wait_phase='publication', recovery_retry_not_before=NULL,
	  publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	var bRun store.Run
	var bApplied bool
	var bErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		bRun, bApplied, bErr = f.lateReport(t, "failed", nil)
	}()
	waitForPublicationParkWriter(t, f, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if bErr != nil || bApplied {
		t.Fatalf("raced failed = status %q applied=%v err=%v, want a refused no-op", bRun.Status, bApplied, bErr)
	}
	if r := f.run(t); r.Status != "recovery_wait" {
		t.Fatalf("status after the race = %q, want recovery_wait", r.Status)
	}
}

// The end-to-end order for an unstamped branch_moved report on a ci_fix run (a kind the failed arm
// routes to SupersedeRunByWorker): started while the park transaction is open, it must not end the
// hold once the park commits. The service's own refusal may decide this before the statement runs;
// TestPublicationAuthFenceParkVersusArmedSupersedeRaceLiveDB isolates the SQL fence.
func TestPublicationAuthFenceParkVersusUnstampedSupersedeRaceLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	f.env.exec(`UPDATE runs SET kind='ci_fix', issue_iid=NULL, pipeline_id=77, pipeline_ref='ref-fence' WHERE id=$1`, f.runID)
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE runs SET status='recovery_wait', status_since=now(), recovery_wait_count=recovery_wait_count+1,
	  recovery_wait_cause='forge_unreachable', recovery_wait_phase='publication', recovery_retry_not_before=NULL,
	  publication_auth_hold_generation=claim_generation WHERE id=$1`, f.runID); err != nil {
		t.Fatal(err)
	}
	moved := true
	var wg sync.WaitGroup
	done := make(chan struct{})
	var bRun store.Run
	var bApplied bool
	var bErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		bRun, bApplied, bErr = f.svc.SetState(ctx, f.wkr, f.runID, StateRequest{
			State: "failed", BranchMoved: &moved, FailureReason: strPtr("branch moved"),
		})
	}()
	waitForPublicationParkWriter(t, f, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if bErr != nil || bApplied {
		t.Fatalf("raced supersede = status %q applied=%v err=%v, want a refused no-op", bRun.Status, bApplied, bErr)
	}
	if r := f.run(t); r.Status != "recovery_wait" || r.StopKind.Valid {
		t.Fatalf("after the race: status %q stop_kind %+v, want recovery_wait with no stop", r.Status, r.StopKind)
	}
}

// The same race against the statement itself: the armed supersede blocks behind the park's row lock
// and, once the park commits, re-evaluates the fence against the committed row and matches nothing.
// An unarmed supersede still ends the run (the other callers pass NULL).
func TestPublicationAuthFenceParkVersusArmedSupersedeRaceLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	f.env.exec(`UPDATE runs SET kind='ci_fix', issue_iid=NULL, pipeline_id=78, pipeline_ref='ref-fence-armed' WHERE id=$1`, f.runID)
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.New(tx).ParkRunPublicationForgeUnreachable(ctx, store.ParkRunPublicationForgeUnreachableParams{
		ID: f.runID, WorkerID: pgconv.UUID(f.workerID), ClaimGeneration: 1,
		AuthHold: pgtype.Bool{Bool: true, Valid: true}, KeepHealth: pgtype.Bool{Bool: true, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	supersede := func(refuse pgtype.Bool) (int64, error) {
		return f.env.q.SupersedeRunByWorker(ctx, store.SupersedeRunByWorkerParams{
			StopReason: "branch moved", ID: f.runID, WorkerID: pgconv.UUID(f.workerID), RefusePublicationAuthHold: refuse,
		})
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	var n int64
	var berr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		n, berr = supersede(pgtype.Bool{Bool: true, Valid: true})
	}()
	waitForPublicationParkWriter(t, f, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if berr != nil || n != 0 {
		t.Fatalf("raced armed SupersedeRunByWorker = %d rows, %v, want 0", n, berr)
	}
	if r := f.run(t); r.Status != "recovery_wait" || !r.PublicationAuthHoldGeneration.Valid || r.StopKind.Valid {
		t.Fatalf("after the race: %q fence=%+v stop=%+v", r.Status, r.PublicationAuthHoldGeneration, r.StopKind)
	}
	if n, err := supersede(pgtype.Bool{}); err != nil || n != 1 {
		t.Fatalf("unarmed SupersedeRunByWorker = %d rows, %v, want 1", n, err)
	}
}

// The reverse order is today's behaviour: a failed report that commits first ends the run, and the
// park that follows finds a terminal run.
func TestPublicationAuthFenceFailedThenParkReverseOrderLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	if _, applied, err := f.lateReport(t, "failed", i64Ptr(1)); err != nil || !applied {
		t.Fatalf("failed = applied=%v err=%v", applied, err)
	}
	f.seedHoldOnTerminalIsInert(t)
}

func (f *fenceFixture) seedHoldOnTerminalIsInert(t *testing.T) {
	t.Helper()
	run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, pubParkReport(1, "git", "push"))
	if applied || run.Status != "failed" {
		t.Fatalf("park after failed = status %q applied=%v err=%v, want the failed run untouched", run.Status, applied, err)
	}
}

// The promoters, the sweeps and the fence-free statements leave a Resumed hold alone while the
// listing is fresh, and the Resume interval walks every late writer.
func TestPublicationAuthFenceResumeIntervalLiveDB(t *testing.T) {
	setup := func(t *testing.T) (*fenceFixture, string) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.resume(t)
		r := f.run(t)
		if r.Status != "queued" || r.ClaimGeneration != 1 || !r.WorkerID.Valid || r.WorkerID.Bytes != f.workerID || r.ClaimReleasedAt.Valid {
			t.Fatalf("resumed row: %+v", r)
		}
		return f, f.rowImage(t)
	}
	wid := func(f *fenceFixture) pgtype.UUID { return pgtype.UUID{Bytes: f.workerID, Valid: true} }

	t.Run("a heartbeat listing the run live at the held generation does not readopt it", func(t *testing.T) {
		f, before := setup(t)
		f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
		f.wantUnchanged(t, "the heartbeat snapshot", before)
		f.wantIntentAndCustody(t)
		if got := f.fenceColumn(t); !got.Valid || got.Int64 != 1 {
			t.Fatalf("fence column = %v, want 1", got)
		}
	})

	t.Run("both readoption statements skip the run when called directly", func(t *testing.T) {
		f, before := setup(t)
		f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
		ctx := f.env.ctx
		tx, err := f.env.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		q := store.New(tx)
		if err := optInRunFences(ctx, q, f.workerID, false); err != nil {
			t.Fatal(err)
		}
		rows, err := q.ReadoptRunsFromSnapshot(ctx, f.workerID)
		if err != nil || len(rows) != 0 {
			t.Fatalf("ReadoptRunsFromSnapshot = %d rows, %v, want 0", len(rows), err)
		}
		locks, err := captureWorkerRecoveryLocks(ctx, q, f.workerID, []validatedEntry{{runID: f.runID}})
		if err != nil {
			t.Fatal(err)
		}
		ledger, parents, err := locks.parameters()
		if err != nil {
			t.Fatal(err)
		}
		frozen, err := q.FrozenReadoptRunsFromSnapshot(ctx, store.FrozenReadoptRunsFromSnapshotParams{WorkerID: f.workerID, FrozenTargets: ledger, LockedParentIds: parents})
		if err != nil || len(frozen) != 0 {
			t.Fatalf("FrozenReadoptRunsFromSnapshot = %d rows, %v, want 0", len(frozen), err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		f.wantUnchanged(t, "the direct readoption statements", before)
	})

	t.Run("ClaimRun returns no row while the listing is fresh", func(t *testing.T) {
		f, before := setup(t)
		f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
		wkr := hbWorker(t, f.env, f.workerID)
		params := claimRunParams(wkr)
		params.WorkerProtocolCaps = wkr.ProtocolCapabilities
		if _, err := f.claimRun(t, params); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("ClaimRun err = %v, want pgx.ErrNoRows", err)
		}
		f.wantUnchanged(t, "the refused claim", before)
	})

	t.Run("late worker reports at the held generation are refused", func(t *testing.T) {
		for _, state := range []string{"awaiting_input", "awaiting_followup", "awaiting_approval", "completed", "failed"} {
			t.Run(state, func(t *testing.T) {
				f, before := setup(t)
				f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
				req := StateRequest{State: state, ClaimGeneration: i64Ptr(1)}
				if state == "awaiting_input" {
					// No require_running, the shape of a lost-ACK retry.
					req.RequireRunning = false
				}
				run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, req)
				if err != nil || applied || run.Status != "queued" {
					t.Fatalf("%s = status %q applied=%v err=%v, want a refused no-op on the queued row", state, run.Status, applied, err)
				}
				f.wantUnchanged(t, state+" report", before)
				f.wantIntentAndCustody(t)
			})
		}
	})

	t.Run("a retried typed park at the held generation is a no-op on the queued row", func(t *testing.T) {
		f, before := setup(t)
		run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, pubHoldReport(1, "publication_model_required"))
		if err != nil || applied || run.Status != "queued" {
			t.Fatalf("retried park = status %q applied=%v err=%v, want a 409-shaped no-op on queued", run.Status, applied, err)
		}
		f.wantUnchanged(t, "the retried park", before)
		if s := f.side(t); s.HoldReason.Valid {
			t.Fatalf("the retried park re-wrote the side row: %+v", s)
		}
	})

	t.Run("direct report statements match no row on the fenced queued row", func(t *testing.T) {
		f, before := setup(t)
		ctx := f.env.ctx
		q := f.env.q
		if n, err := q.SetRunAwaitingInput(ctx, store.SetRunAwaitingInputParams{OpenQuestionID: pgtype.Text{String: "q", Valid: true}, ID: f.runID, WorkerID: wid(f)}); err != nil || n != 0 {
			t.Fatalf("SetRunAwaitingInput = %d, %v, want 0", n, err)
		}
		if n, err := q.SetRunAwaitingFollowup(ctx, store.SetRunAwaitingFollowupParams{ID: f.runID, WorkerID: wid(f)}); err != nil || n != 0 {
			t.Fatalf("SetRunAwaitingFollowup = %d, %v, want 0", n, err)
		}
		if n, err := q.SetRunAwaitingApproval(ctx, store.SetRunAwaitingApprovalParams{PlanMd: pgtype.Text{String: "# p", Valid: true}, ID: f.runID, WorkerID: wid(f)}); err != nil || n != 0 {
			t.Fatalf("SetRunAwaitingApproval = %d, %v, want 0", n, err)
		}
		if n, err := q.SetRunCompleted(ctx, store.SetRunCompletedParams{ID: f.runID, WorkerID: wid(f)}); err != nil || n != 0 {
			t.Fatalf("SetRunCompleted = %d, %v, want 0", n, err)
		}
		f.wantUnchanged(t, "the direct statements", before)
	})

	t.Run("a legacy completed row is also refused", func(t *testing.T) {
		f, _ := setup(t)
		f.env.exec(`UPDATE runs SET completion_contract_version=NULL WHERE id=$1`, f.runID)
		before := f.rowImage(t)
		run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, StateRequest{State: "completed", ClaimGeneration: i64Ptr(1)})
		if err != nil || applied || run.Status != "queued" {
			t.Fatalf("legacy completed = status %q applied=%v err=%v", run.Status, applied, err)
		}
		f.wantUnchanged(t, "the legacy completed report", before)
	})

	t.Run("a snapshot omitting the run, then a fresh claim, lifts the fence", func(t *testing.T) {
		f, _ := setup(t)
		f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
		f.heartbeat(t, 2)
		wkr := hbWorker(t, f.env, f.workerID)
		params := claimRunParams(wkr)
		params.WorkerProtocolCaps = wkr.ProtocolCapabilities
		claimed, err := f.claimRun(t, params)
		if err != nil || claimed.ID != f.runID || claimed.ClaimGeneration != 2 {
			t.Fatalf("ClaimRun = %s gen %d err=%v, want %s at generation 2", claimed.ID, claimed.ClaimGeneration, err, f.runID)
		}
		before := f.rowImage(t)
		_, applied, err := f.lateReport(t, "failed", i64Ptr(1))
		if !errors.Is(err, ErrStaleClaim) || applied {
			t.Fatalf("late report at the old generation = applied=%v err=%v, want ErrStaleClaim", applied, err)
		}
		f.wantUnchanged(t, "the late old-generation report", before)
	})

	t.Run("the claimant's own request listing blocks a claim even when the persisted list has aged", func(t *testing.T) {
		f, _ := setup(t)
		f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
		f.env.exec(`UPDATE worker_active_runs SET reported_at = now() - interval '1 hour' WHERE worker_id=$1`, f.workerID)
		wkr := hbWorker(t, f.env, f.workerID)
		params := claimRunParams(wkr)
		params.WorkerProtocolCaps = wkr.ProtocolCapabilities
		params.RequestActiveIds = []uuid.UUID{f.runID}
		params.RequestActiveGens = []int64{1}
		if _, err := f.claimRun(t, params); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("ClaimRun listing the run in its request = %v, want pgx.ErrNoRows", err)
		}
		params.RequestActiveIds, params.RequestActiveGens = []uuid.UUID{}, []int64{}
		claimed, err := f.claimRun(t, params)
		if err != nil || claimed.ID != f.runID || claimed.ClaimGeneration != 2 {
			t.Fatalf("ClaimRun omitting the run = %s gen %d err=%v, want generation 2", claimed.ID, claimed.ClaimGeneration, err)
		}
	})

	t.Run("a snapshot that does not list the run leaves it queued", func(t *testing.T) {
		f, before := setup(t)
		f.heartbeat(t, 1)
		f.wantUnchanged(t, "an empty snapshot", before)
	})

	t.Run("the custodian re-hold after Resume keeps the fence for the generation", func(t *testing.T) {
		f, _ := setup(t)
		f.env.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '2 hours' WHERE id=$1`, f.workerID)
		n, err := f.svc.holdPublicationRunsWithoutCustodian(f.env.ctx, time.Now())
		if err != nil || n != 1 {
			t.Fatalf("holdPublicationRunsWithoutCustodian = %d, %v, want 1", n, err)
		}
		r := f.run(t)
		if r.Status != "recovery_wait" || r.ClaimGeneration != 1 {
			t.Fatalf("re-held row: %q gen %d", r.Status, r.ClaimGeneration)
		}
		if got := f.fenceColumn(t); !got.Valid || got.Int64 != 1 {
			t.Fatalf("fence column after the re-hold = %v, want 1", got)
		}
	})
}

// A run held with an existing publication reason and no fence is readopted from a live same-generation
// snapshot after Resume: the fence is deliberately specific to the new hold.
func TestPublicationAuthFenceDoesNotChangeOtherHoldsLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	f.seedHold(t)
	f.env.exec(`UPDATE runs SET publication_auth_hold_generation=NULL WHERE id=$1`, f.runID)
	f.resume(t)
	f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
	if r := f.run(t); r.Status != "running" {
		t.Fatalf("an unfenced Resumed hold with a live same-generation listing = %q, want readopted to running", r.Status)
	}
}
