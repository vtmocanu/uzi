package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestEvalTrialPersistenceAutoStopLiveDB(t *testing.T) {
	pf, id := claimedEvalTrial(t, false)
	ctx := pf.env.ctx
	worker := pf.worker(t)
	generation := int64(1)
	if _, applied, err := pf.svc.SetState(ctx, worker, id, StateRequest{State: "running", ClaimGeneration: &generation}); err != nil || !applied {
		t.Fatalf("start trial: applied=%t err=%v", applied, err)
	}

	pf.svc.p.AutoStopEnabled = true
	now := pf.svc.now()
	start := now.Add(-autoStopWindow - 5*time.Second)
	for i := 0; i < autoStopStreak; i++ {
		pf.svc.persistFail.recordFailure(id, persistFailUnstorable, 0, start.Add(time.Duration(i)*500*time.Millisecond), generation)
	}
	pf.svc.persistFail.recordSuccess(uuid.New(), now.Add(-time.Second))
	calls := 0
	pf.svc.SetEvalTrialSettler(func(ctx context.Context, tx pgx.Tx, w store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
		calls++
		if w.ID != worker.ID || run.ID != id || run.StopKind.Valid || status != "failed" || reason != autoStopReason {
			return errors.New("unexpected eval persistence settlement")
		}
		n, err := store.New(tx).SetRunFailed(ctx, store.SetRunFailedParams{
			ID: id, WorkerID: pgconv.UUID(w.ID), ClaimGeneration: pgtype.Int8{Int64: generation, Valid: true},
			FailureReason: pgconv.Text(reason), FailOrigin: pgconv.Text("agent_failure"),
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("eval run failure did not apply")
		}
		if _, err := tx.Exec(ctx, "UPDATE runs SET claim_released_at = finished_at WHERE id = $1", id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE eval_trials SET status = $2, failure_reason = $3, finished_at = now(), usage_finalized_at = now(), usage_snapshot = '{}'::jsonb, cost_status = 'unreported' WHERE id = $1", trial.ID, status, reason)
		return err
	})
	if stopped := pf.svc.autoStopWedgedRuns(ctx, now); stopped != 1 || calls != 1 {
		t.Fatalf("auto-stop count=%d settlement calls=%d, want 1 each", stopped, calls)
	}
	run := mustRun(t, pf.env, id)
	trial, err := pf.env.q.GetEvalTrialByRun(ctx, pgconv.UUID(id))
	if err != nil || run.Status != "failed" || !run.ClaimReleasedAt.Valid || run.StopKind.String != stopKindAutoStopped ||
		trial.Status != "failed" || !trial.UsageFinalizedAt.Valid {
		t.Fatalf("auto-stop left run=%s stop=%q released=%t trial=%s finalized=%t err=%v",
			run.Status, run.StopKind.String, run.ClaimReleasedAt.Valid, trial.Status, trial.UsageFinalizedAt.Valid, err)
	}
	var cancels int
	if err := pf.env.pool.QueryRow(ctx, "SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind = 'cancel'", id).Scan(&cancels); err != nil || cancels != 0 {
		t.Fatalf("generic cancel inputs=%d err=%v", cancels, err)
	}
}

func TestDeleteWorkerWaitsForEvalTrialClaimLiveDB(t *testing.T) {
	pf := newPCFix(t)
	trial := admitEvalTrialForClaim(t, pf)
	ctx, cancel := context.WithTimeout(pf.env.ctx, 5*time.Second)
	defer cancel()
	claim, err := pf.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = claim.Rollback(pf.env.ctx) }()
	if _, err := store.New(claim).GetWorkerForUpdate(ctx, pf.workerID); err != nil {
		t.Fatal(err)
	}
	// Stage the assignment behind the worker lock, withhold its commit until
	// deletion reaches the worker row, then let deletion see the committed claim.
	if _, err := claim.Exec(ctx, "UPDATE runs SET worker_id = $2, status = 'claimed', claim_generation = 1 WHERE id = $1", trial.RunID, pf.workerID); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() {
		defer close(deleted)
		deleted <- pf.svc.DeleteWorker(ctx, pf.userID, pf.workerID)
	}()
	defer func() {
		cancel()
		_ = <-deleted // Join the goroutine on early failure; the main path checks its result.
	}()
	observer, err := pf.env.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Release()
	var blocker int32
	if err := claim.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	m3LockWait(t, ctx, observer.Conn(), blocker, "-- name: GetWorkerForOwnerForUpdate ")
	if err := claim.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-deleted
	if !errors.Is(err, ErrWorkerHasActiveRuns) {
		t.Fatalf("delete after concurrent claim = %v, want active-runs refusal", err)
	}
	if run := mustRun(t, pf.env, uuid.UUID(trial.RunID.Bytes)); run.WorkerID != pgconv.UUID(pf.workerID) {
		t.Fatal("delete orphaned the claimed eval trial")
	}
}

func TestEvalTrialVendorCredentialSwitchRefusedLiveDB(t *testing.T) {
	f := newApplyFx(t)
	id, op := f.run(t, "running")
	f.env.exec("UPDATE runs SET kind = 'eval_trial', issue_iid = NULL, report_only = true WHERE id = $1", id)
	if _, err := f.svc.SetRunCredential(f.env.ctx, f.o.userID, id, BindModePinned, &f.newTok); !errors.Is(err, ErrCredentialOverrideLaneNotSwitchable) {
		t.Fatalf("owner credential switch = %v, want eval lane refusal", err)
	}
	f.svc.beforeApplySecretLock = func() { t.Fatal("eval switch reached the target secret") }
	f.want(t, f.apply(t, id, f.req(op)), ApplyOutcomeFenced, "")
}
