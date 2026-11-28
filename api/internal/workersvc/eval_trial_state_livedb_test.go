package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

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
	}{
		{name: "wall", status: "failed", reason: "wall_exceeded"},
		{name: "stale heartbeat", status: "infra_failure", reason: "worker_lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf, id := claimedEvalTrial(t, tc.name == "wall")
			if tc.name == "stale heartbeat" {
				pf.env.exec("UPDATE workers SET last_heartbeat_at = now() - interval '1 day' WHERE id = $1", pf.workerID)
			}
			pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, _ store.EvalTrial, run store.Run, status, reason string) error {
				if run.ID != id {
					return nil
				}
				if status != tc.status || reason != tc.reason {
					t.Fatalf("settlement got %s / %s for %s", status, reason, run.ID)
				}
				_, err := tx.Exec(ctx, "UPDATE runs SET status = 'failed', finished_at = now() WHERE id = $1", id)
				return err
			})
			if _, err := pf.svc.Sweep(pf.env.ctx); err != nil {
				t.Fatal(err)
			}
			if run := mustRun(t, pf.env, id); run.Status != "failed" || run.RequeueCount != 0 {
				t.Fatalf("swept trial status=%s requeues=%d", run.Status, run.RequeueCount)
			}
			if _, err := pf.svc.Sweep(pf.env.ctx); err != nil {
				t.Fatal(err)
			}
		})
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
	enableEvalClaim(pf)
	payload, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
	if err != nil || payload == nil {
		t.Fatalf("claim eval payload=%t err=%v", payload != nil, err)
	}
	if expired {
		afterWall := payload.EvalTrial.WallDeadlineAt.Add(time.Second)
		pf.svc.now = func() time.Time { return afterWall }
	}
	return pf, uuid.UUID(trial.RunID.Bytes)
}
