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
