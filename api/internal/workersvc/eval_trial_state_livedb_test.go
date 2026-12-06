package workersvc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalTrialWorkerStateLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, state, failure, status, reason string
		blocked                              bool
	}{
		{name: "question", state: "awaiting_input", status: "failed", reason: "needs_human: question"},
		{name: "plan block", state: "awaiting_approval", status: "failed", reason: "needs_human: approval_blocked"},
		{name: "blocked autopilot", state: "running", blocked: true, status: "failed", reason: "needs_human: approval_blocked"},
		{name: "runner question", state: "failed", failure: "needs_human: question", status: "failed", reason: "needs_human: question"},
		{name: "runner failure", state: "failed", failure: "artifact_capture", status: "failed", reason: "artifact_capture"},
		{name: "unsupported base", state: "failed", failure: "unsupported_base", status: "failed", reason: "unsupported_base"},
		{name: "unacknowledged usage", state: "failed", failure: "eval_usage_unacknowledged", status: "failed", reason: "eval_usage_unacknowledged"},
		{name: "worker shutdown", state: "failed", failure: "infra_failure: worker_lost", status: "infra_failure", reason: "worker_lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf, id := claimedEvalTrial(t, false)
			ctx := pf.env.ctx
			worker := pf.worker(t)
			generation := int64(1)
			if _, applied, err := pf.svc.SetState(ctx, worker, id, StateRequest{State: "completed", ClaimGeneration: &generation}); !errors.Is(err, ErrInvalidState) || applied {
				t.Fatalf("ordinary completion applied=%t err=%v", applied, err)
			}
			if _, applied, err := pf.svc.SetState(ctx, worker, id, StateRequest{State: "running", ClaimGeneration: &generation}); err != nil || !applied {
				t.Fatalf("initial running report applied=%t err=%v", applied, err)
			}
			if tc.blocked {
				pf.env.exec("UPDATE runs SET auto_approve_blocked_reasons = ARRAY['permission_unknown'] WHERE id = $1", id)
			}
			failedSettlement := errors.New("injected settlement failure")
			pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, w store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
				if status != tc.status || reason != tc.reason || w.ID != worker.ID || run.ID != id || uuid.UUID(trial.RunID.Bytes) != id {
					t.Fatalf("settlement got %s / %s for %s", status, reason, run.ID)
				}
				// A transaction with changes must still roll back if settlement fails.
				_, err := tx.Exec(ctx, "UPDATE runs SET failure_reason = $2 WHERE id = $1", id, reason)
				if err != nil {
					return err
				}
				return failedSettlement
			})
			req := StateRequest{State: tc.state, ClaimGeneration: &generation, FailureReason: &tc.failure}
			if _, applied, err := pf.svc.SetState(ctx, worker, id, req); !errors.Is(err, failedSettlement) || applied {
				t.Fatalf("terminal report applied=%t err=%v", applied, err)
			}
			if run := mustRun(t, pf.env, id); run.Status != "running" || run.FailureReason.Valid || run.ClaimReleasedAt.Valid {
				t.Fatalf("terminal report escaped rollback: %s / %v", run.Status, run.FailureReason)
			}
		})
	}
}

func TestEvalTrialWallAndStaleSweepLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		skew                 time.Duration
		stale                bool
	}{
		{name: "wall with slow API clock", status: "failed", reason: "wall_exceeded", skew: -48 * time.Hour},
		{name: "stale heartbeat with slow API clock", status: "infra_failure", reason: "worker_lost", skew: -48 * time.Hour, stale: true},
		{name: "healthy trial with fast API clock", skew: 48 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf, id := claimedEvalTrial(t, tc.reason == "wall_exceeded")
			heartbeatAge := "0 seconds"
			if tc.stale {
				heartbeatAge = "1 day"
			}
			pf.env.exec("UPDATE workers SET last_heartbeat_at = clock_timestamp() - $2::text::interval WHERE id = $1", pf.workerID, heartbeatAge)
			var dbNow time.Time
			if err := pf.env.pool.QueryRow(pf.env.ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
				t.Fatal(err)
			}
			pf.svc.now = func() time.Time { return dbNow.Add(tc.skew) }
			calls := 0
			pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, status, reason string) error {
				if run.ID != id {
					return nil
				}
				calls++
				if status != tc.status || reason != tc.reason {
					t.Fatalf("settlement got %s / %s for %s", status, reason, run.ID)
				}
				_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", id)
				return err
			})
			wantRunStatus, wantCalls := "claimed", 0
			if tc.status != "" {
				wantRunStatus, wantCalls = "failed", 1
			}
			for range 2 {
				if _, err := pf.svc.Sweep(pf.env.ctx); err != nil {
					t.Fatal(err)
				}
				if run := mustRun(t, pf.env, id); run.Status != wantRunStatus || run.RequeueCount != 0 || calls != wantCalls {
					t.Fatalf("swept trial status=%s requeues=%d settlement calls=%d, want %s, 0, %d", run.Status, run.RequeueCount, calls, wantRunStatus, wantCalls)
				}
			}
		})
	}
}

func TestEvalTrialSweepRechecksHeartbeatLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	ctx := pf.env.ctx
	pf.env.exec("UPDATE workers SET last_heartbeat_at = clock_timestamp() - interval '1 day' WHERE id = $1", pf.workerID)
	staleAfter := pgtype.Interval{Microseconds: time.Minute.Microseconds(), Valid: true}
	candidates, err := pf.svc.evalSweepCandidates(ctx, staleAfter)
	candidate := evalSweepCandidate{runID: id, workerID: pf.workerID}
	if err != nil || !slices.Contains(candidates, candidate) {
		t.Fatalf("stale trial missing from sweep selection: %v", err)
	}

	var heartbeat time.Time
	if err := pf.env.pool.QueryRow(ctx, "UPDATE workers SET last_heartbeat_at = clock_timestamp() WHERE id = $1 RETURNING last_heartbeat_at", pf.workerID).Scan(&heartbeat); err != nil {
		t.Fatal(err)
	}
	pf.svc.now = func() time.Time { return heartbeat.Add(48 * time.Hour) }
	pf.svc.SetEvalTrialSettler(func(context.Context, pgx.Tx, store.Worker, store.Eval, store.EvalTrial, store.Run, string, string) error {
		return errors.New("fresh trial reached settlement")
	})
	if run, applied, err := pf.svc.sweepEvalTrial(ctx, candidate, staleAfter); err != nil || applied || run.Status != "claimed" {
		t.Fatalf("after heartbeat: status=%s applied=%t err=%v", run.Status, applied, err)
	}
}

func TestEvalTrialWorkerReregisterLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	oldWorker := pf.worker(t)
	var called bool
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, worker store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, status, reason string) error {
		called = true
		if run.ID != id || status != "infra_failure" || reason != "worker_lost" || worker.SnapshotRegisterNonce != oldWorker.SnapshotRegisterNonce {
			t.Fatalf("registration settlement got %s / %s for %s", status, reason, run.ID)
		}
		_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", id)
		return err
	})
	_, nonce, err := pf.svc.Register(pf.env.ctx, oldWorker, "fixture", "", nil, nil, oldWorker.ProtocolCapabilities, nil)
	if err != nil || !called || nonce == oldWorker.SnapshotRegisterNonce.String {
		t.Fatalf("reregister called=%t rotated=%t err=%v", called, nonce != oldWorker.SnapshotRegisterNonce.String, err)
	}
	if run := mustRun(t, pf.env, id); run.Status != "failed" || run.ClaimGeneration != 1 || run.RequeueCount != 0 {
		t.Fatalf("reregister status=%s generation=%d requeues=%d", run.Status, run.ClaimGeneration, run.RequeueCount)
	}
}

// orphanBefore and orphanAfter sort before and after any random (v4) run id, so they pin the ORDER BY id
// position of an orphan relative to the linked trial.
var (
	orphanBefore1 = uuid.MustParse("00000000-0000-4000-8000-000000000001")
	orphanBefore2 = uuid.MustParse("00000000-0000-4000-8000-000000000002")
	orphanAfter1  = uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffff01")
	orphanAfter2  = uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffff02")
)

// cloneOrphanTrialRun copies the claimed trial run src into a new run row with the given id and claim
// generation. The copy has no eval_trials row, which is exactly an orphan: its eval was deleted and the
// cascade took the link while the run stayed behind.
func cloneOrphanTrialRun(t *testing.T, pf *pcFix, src, id uuid.UUID, generation int64) {
	t.Helper()
	ctx := pf.env.ctx
	tx, err := pf.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{"CREATE TEMP TABLE orphan_clone ON COMMIT DROP AS SELECT * FROM runs WHERE id = $1", []any{src}},
		{"UPDATE orphan_clone SET id = $1, claim_generation = $2", []any{id, generation}},
		{"INSERT INTO runs SELECT * FROM orphan_clone", nil},
	} {
		if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("clone orphan %s: %v", id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := pf.env.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM eval_trials WHERE run_id = $1)", id).Scan(&linked); err != nil || linked {
		t.Fatalf("orphan %s linked=%t err=%v", id, linked, err)
	}
}

func TestEvalTrialWorkerReregisterOrphanedTrialsLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	oldWorker := pf.worker(t)
	cloneOrphanTrialRun(t, pf, id, orphanBefore1, 1)
	cloneOrphanTrialRun(t, pf, id, orphanBefore2, 2)
	before := map[uuid.UUID]store.Run{orphanBefore1: mustRun(t, pf.env, orphanBefore1), orphanBefore2: mustRun(t, pf.env, orphanBefore2)}
	var calls int
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, worker store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, status, reason string) error {
		calls++
		if run.ID != id || status != "infra_failure" || reason != "worker_lost" || worker.SnapshotRegisterNonce != oldWorker.SnapshotRegisterNonce {
			t.Errorf("registration settlement got %s / %s for %s", status, reason, run.ID)
		}
		_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", id)
		return err
	})
	_, nonce, err := pf.svc.Register(pf.env.ctx, oldWorker, "fixture", "", nil, nil, oldWorker.ProtocolCapabilities, nil)
	if err != nil || nonce == oldWorker.SnapshotRegisterNonce.String {
		t.Fatalf("reregister rotated=%t err=%v", nonce != oldWorker.SnapshotRegisterNonce.String, err)
	}
	if calls != 1 {
		t.Fatalf("settler calls = %d, want 1 (the linked trial only)", calls)
	}
	if stored := pf.worker(t).SnapshotRegisterNonce.String; stored != nonce || stored == oldWorker.SnapshotRegisterNonce.String {
		t.Fatalf("stored register nonce %q, want the returned %q (old %q)", stored, nonce, oldWorker.SnapshotRegisterNonce.String)
	}
	if run := mustRun(t, pf.env, id); run.Status != "failed" {
		t.Fatalf("linked trial status = %s", run.Status)
	}
	for orphan, was := range before {
		run := mustRun(t, pf.env, orphan)
		if run.Status != "failed" || run.FailureReason.String != "worker_lost" || !run.ClaimReleasedAt.Valid ||
			run.ReleasedWorkerID != pgconv.UUID(pf.workerID) ||
			run.ReleasedWorkerNonce != oldWorker.SnapshotRegisterNonce ||
			run.ClaimGeneration != was.ClaimGeneration || run.CodexClaimEpoch != was.CodexClaimEpoch+1 || !run.FinishedAt.Valid {
			t.Errorf("orphan %s: status=%s reason=%q released=%t worker=%v nonce=%v generation=%d (was %d) epoch=%d (was %d)",
				orphan, run.Status, run.FailureReason.String, run.ClaimReleasedAt.Valid, run.ReleasedWorkerID, run.ReleasedWorkerNonce,
				run.ClaimGeneration, was.ClaimGeneration, run.CodexClaimEpoch, was.CodexClaimEpoch)
		}
	}
}

func TestEvalTrialWorkerReregisterOrphanCancelRaceLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	oldWorker := pf.worker(t)
	cloneOrphanTrialRun(t, pf, id, orphanAfter1, 1)
	var calls int
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, _, _ string) error {
		calls++
		if run.ID != id {
			t.Errorf("settlement for %s", run.ID)
		}
		// The owner cancels the orphan after Register selected it but before Register reaches it.
		if _, err := pf.svc.SubmitInput(ctx, pf.userID, orphanAfter1, "cancel", "owner stop", nil); err != nil {
			t.Errorf("owner cancel of orphan: %v", err)
		}
		_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", id)
		return err
	})
	_, nonce, err := pf.svc.Register(pf.env.ctx, oldWorker, "fixture", "", nil, nil, oldWorker.ProtocolCapabilities, nil)
	if err != nil || nonce == oldWorker.SnapshotRegisterNonce.String || calls != 1 {
		t.Fatalf("reregister rotated=%t calls=%d err=%v", nonce != oldWorker.SnapshotRegisterNonce.String, calls, err)
	}
	if stored := pf.worker(t).SnapshotRegisterNonce.String; stored != nonce || stored == oldWorker.SnapshotRegisterNonce.String {
		t.Fatalf("stored register nonce %q, want the returned %q (old %q)", stored, nonce, oldWorker.SnapshotRegisterNonce.String)
	}
	orphan := mustRun(t, pf.env, orphanAfter1)
	if orphan.Status != "cancelled" || orphan.StopKind.String != "cancelled" || orphan.StopReason.String != "owner stop" || !orphan.ClaimReleasedAt.Valid {
		t.Fatalf("orphan status=%s stop_kind=%q stop_reason=%q released=%t", orphan.Status, orphan.StopKind.String, orphan.StopReason.String, orphan.ClaimReleasedAt.Valid)
	}
	if run := mustRun(t, pf.env, id); run.Status != "failed" {
		t.Fatalf("linked trial status = %s", run.Status)
	}
}

func TestEvalTrialWorkerReregisterOrphanUnprovenZeroRowLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	oldWorker := pf.worker(t)
	cloneOrphanTrialRun(t, pf, id, orphanBefore1, 1)
	cloneOrphanTrialRun(t, pf, id, orphanAfter2, 1)
	// limit_wait is an eligible orphan status (selection and the fenced write accept claimed, running and
	// limit_wait) that the forge-origin claim-stamp trigger skips, so the generation bump below can commit
	// on a separate pool connection without needing a lock on the worker row Register holds.
	pf.env.exec("UPDATE runs SET status = 'limit_wait' WHERE id = $1", orphanAfter2)
	epoch := mustRun(t, pf.env, orphanBefore1).CodexClaimEpoch
	var calls int
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, _, _ string) error {
		calls++
		// A reclaim moves the later orphan to another generation after Register selected it. The bump commits
		// on its own pool connection, so it survives Register's rollback. The claim-stamp trigger function
		// (00392_forge_api_origin.sql, created by 00380_forge_origin_cooldown.sql) acts on a changed
		// (worker_id, claim_generation) only for claimed or running rows, and its run_forge_origins insert would
		// need FOR KEY SHARE on the worker row Register holds FOR UPDATE; the orphan is limit_wait, so no
		// insert fires. The bounded context makes a regression fail fast instead of hanging.
		bump, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := pf.env.pool.Exec(bump, "UPDATE runs SET claim_generation = 3 WHERE id = $1", orphanAfter2); err != nil {
			t.Errorf("bump generation: %v", err)
		}
		_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", run.ID)
		return err
	})
	_, _, err := pf.svc.Register(pf.env.ctx, oldWorker, "fixture", "", nil, nil, oldWorker.ProtocolCapabilities, nil)
	if calls != 1 || !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("reregister calls=%d err=%v, want one settler call and ErrNoRows", calls, err)
	}
	if now := pf.worker(t); now.SnapshotRegisterNonce != oldWorker.SnapshotRegisterNonce {
		t.Fatal("nonce rotated despite the refused registration")
	}
	if o1 := mustRun(t, pf.env, orphanBefore1); o1.Status != "claimed" || o1.ClaimReleasedAt.Valid || o1.CodexClaimEpoch != epoch {
		t.Fatalf("first orphan not rolled back: status=%s released=%t epoch=%d (was %d)", o1.Status, o1.ClaimReleasedAt.Valid, o1.CodexClaimEpoch, epoch)
	}
	if l := mustRun(t, pf.env, id); l.Status != "claimed" {
		t.Fatalf("linked trial status = %s, want claimed", l.Status)
	}
	// The refused Register rolled its own writes back; the independently committed generation bump stands and
	// the orphan is untouched by the settler.
	if o2 := mustRun(t, pf.env, orphanAfter2); o2.ClaimGeneration != 3 || o2.Status != "limit_wait" || terminalStatuses[o2.Status] {
		t.Fatalf("second orphan generation=%d status=%s", o2.ClaimGeneration, o2.Status)
	}
}

func TestFailOrphanedEvalTrialRunOnRegisterRefusesLinkedRunLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	worker := pf.worker(t)
	was := mustRun(t, pf.env, id)
	rows, err := store.New(pf.env.pool).FailOrphanedEvalTrialRunOnRegister(pf.env.ctx, store.FailOrphanedEvalTrialRunOnRegisterParams{
		ID: id, UserID: worker.UserID, WorkerID: pgtype.UUID{Bytes: worker.ID, Valid: true}, ClaimGeneration: was.ClaimGeneration,
		FailureReason: pgtype.Text{String: "worker_lost", Valid: true}, FailOrigin: pgtype.Text{String: "agent_failure", Valid: true},
		ReleasedWorkerNonce: worker.SnapshotRegisterNonce,
	})
	if err != nil || rows != 0 {
		t.Fatalf("linked run: rows=%d err=%v", rows, err)
	}
	if run := mustRun(t, pf.env, id); run.Status != was.Status || run.Status != "claimed" || run.ClaimReleasedAt.Valid || run.CodexClaimEpoch != was.CodexClaimEpoch {
		t.Fatalf("linked run changed: status=%s released=%t epoch=%d (was %d)", run.Status, run.ClaimReleasedAt.Valid, run.CodexClaimEpoch, was.CodexClaimEpoch)
	}
}

func claimedEvalTrial(t *testing.T, expired bool) (*pcFix, uuid.UUID) {
	t.Helper()
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	if expired {
		pf.env.exec("UPDATE evals SET trial_wall_seconds = 1 WHERE id = $1", trial.EvalID)
	}
	enableEvalClaim(pf)
	payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
	if err != nil || payload == nil {
		t.Fatalf("claim eval payload=%t err=%v", payload != nil, err)
	}
	if expired {
		// Wait for the immutable, claim-stamped deadline on the database clock.
		ctx, cancel := context.WithTimeout(pf.env.ctx, 5*time.Second)
		defer cancel()
		if _, err := pf.env.pool.Exec(ctx, "SELECT pg_sleep_until($1)", payload.EvalTrial.WallDeadlineAt); err != nil {
			t.Fatal(err)
		}
	}
	return pf, uuid.UUID(trial.RunID.Bytes)
}
