package evalsvc

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type trialSettlement struct {
	eval  store.Eval
	trial store.EvalTrial
	run   store.Run
}

// The caller locks the worker first. Use the first trial read only to locate the
// parent. Re-read it after locking the parent, the usage writer and the run.
func lockTrialSettlement(ctx context.Context, q *store.Queries, ownerID, runID uuid.UUID) (trialSettlement, error) {
	observed, err := q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
	if err != nil {
		return trialSettlement{}, mapNotFound(err)
	}
	if err := q.LockEvalOwner(ctx, ownerID); err != nil {
		return trialSettlement{}, err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: observed.EvalID, OwnerUserID: ownerID})
	if err != nil {
		return trialSettlement{}, mapNotFound(err)
	}
	if err := q.LockRunUsage(ctx, runID); err != nil {
		return trialSettlement{}, err
	}
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if err != nil {
		return trialSettlement{}, mapNotFound(err)
	}
	if run.Kind != runkind.EvalTrial || run.UserID != ownerID || run.RepoID != pgconv.UUID(eval.RepoID) ||
		!run.ReportOnly || run.IssueIid.Valid {
		return trialSettlement{}, ErrNotFound
	}
	trial, err := q.LockEvalTrialByRun(ctx, pgconv.UUID(runID))
	if err != nil {
		return trialSettlement{}, mapNotFound(err)
	}
	if trial.EvalID != eval.ID || trial.BaseSha != eval.BaseSha {
		return trialSettlement{}, ErrNotFound
	}
	return trialSettlement{eval: eval, trial: trial, run: run}, nil
}

// SettleWorkerTrial settles a terminal worker or sweep outcome in the caller's transaction.
// The caller has already locked the worker, owner, eval, usage boundary and run.
func (s *Service) SettleWorkerTrial(ctx context.Context, tx pgx.Tx, worker store.Worker, eval store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
	locked := trialSettlement{eval: eval, trial: trial, run: run}
	if err := locked.settle(ctx, tx, s.q.WithTx(tx), worker, status, reason, ""); err != nil {
		return err
	}
	return trimIfEvalTerminal(ctx, tx, eval.ID, eval.OwnerUserID)
}

// settle is the common transactional path for worker-owned terminal outcomes.
// Use the lifecycle queries for the run transition and close the exact claim
// before reading the existing usage fold. The caller owns fences and commit.
func (s trialSettlement) settle(ctx context.Context, tx pgx.Tx, q *store.Queries, worker store.Worker, status, reason, head string) error {
	var rows int64
	var err error
	generation := pgtype.Int8{Int64: s.run.ClaimGeneration, Valid: true}
	if status == "completed" {
		rows, err = q.SetRunCompleted(ctx, store.SetRunCompletedParams{
			ID: s.run.ID, WorkerID: pgconv.UUID(worker.ID), ReportOnly: true,
			CompletionFinalHead: pgconv.Text(head), CompletionGeneration: generation,
		})
	} else {
		rows, err = q.SetRunFailed(ctx, store.SetRunFailedParams{
			ID: s.run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: generation,
			FailureReason: pgconv.Text(reason), FailOrigin: pgconv.Text("agent_failure"),
		})
	}
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrStaleClaim
	}

	// SetRunCompleted/Failed stamp transaction time. Use the clock after the
	// locks instead, so time spent waiting to settle counts in elapsed time.
	const closeClaim = `WITH stamp AS (SELECT clock_timestamp() AS ts)
		UPDATE runs SET claim_released_at=stamp.ts, released_worker_id=$2, released_worker_nonce=$4,
		    codex_cap_hash=NULL, codex_claim_epoch=codex_claim_epoch+1,
		    finished_at=stamp.ts, status_since=stamp.ts, updated_at=stamp.ts
		FROM stamp WHERE id=$1 AND kind='eval_trial' AND worker_id=$2 AND claim_generation=$3
		    AND claim_released_at IS NULL AND status IN ('completed','failed')
		RETURNING finished_at`
	var finished pgtype.Timestamptz
	err = tx.QueryRow(ctx, closeClaim, s.run.ID, worker.ID, generation, worker.SnapshotRegisterNonce).Scan(&finished)
	if err != nil {
		return err
	}
	return s.snapshotAndFinish(ctx, tx, finished, status, reason)
}

// snapshotAndFinish is shared by terminal outcomes after the run transition
// and claim closure. The caller holds the usage advisory lock and run row lock.
func (s trialSettlement) snapshotAndFinish(ctx context.Context, tx pgx.Tx, finished pgtype.Timestamptz, status, reason string) error {
	const snapshot = `WITH usage AS (
		SELECT u.input_tokens, u.cache_read_tokens, u.cache_creation_tokens, u.output_tokens,
		    CASE WHEN u.cost_status='metered' THEN u.cost_usd END AS cost_usd,
		    COALESCE(u.cost_status,'unreported') AS cost_status
		FROM (SELECT $2::uuid AS id) target LEFT JOIN run_usage_totals u ON u.run_id=target.id
	)
	UPDATE eval_trials t SET status=$3, failure_reason=NULLIF($4,''), finished_at=r.finished_at,
	    queue_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.first_started_at-r.created_at)*1000)::bigint) END,
	    elapsed_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.finished_at-r.first_started_at)*1000)::bigint) END,
	    active_ms=CASE WHEN r.first_started_at IS NOT NULL
	        THEN GREATEST(0, (EXTRACT(EPOCH FROM r.finished_at-r.first_started_at)*1000)::bigint
	            - r.budget_paused_seconds::bigint*1000) END,
	    limit_wait_count=(SELECT count(*)::int FROM run_messages m
        WHERE m.run_id=r.id AND m.claim_generation=r.claim_generation AND m.kind='limit_wait' AND m.agent='worker'),
    usage_finalized_at=r.finished_at,
	    usage_snapshot=to_jsonb(usage), cost_status=usage.cost_status, cost_usd=usage.cost_usd
	FROM runs r CROSS JOIN usage
	WHERE t.id=$1 AND t.run_id=r.id AND r.id=$2
	    AND (r.claim_released_at IS NOT NULL OR (r.claim_generation=0 AND r.status='cancelled'))
	    AND t.status='running' AND t.usage_finalized_at IS NULL`
	tag, err := tx.Exec(ctx, snapshot, s.trial.ID, s.run.ID, status, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleClaim
	}

	// Legacy evals end when their last trial settles. Grader-bearing evals
	// retain their artifacts until grading has also settled.
	const finishEval = `UPDATE evals SET
	status = CASE WHEN grade_config IS NULL AND holdout_version IS NULL THEN 'completed' ELSE 'grading' END,
	finished_at = CASE WHEN grade_config IS NULL AND holdout_version IS NULL THEN $2::timestamptz END
	WHERE id=$1 AND status='running' AND NOT EXISTS (
	    SELECT 1 FROM eval_trials WHERE eval_id=$1
	    AND ((status = 'running' OR (status = 'not_started' AND failure_reason IS NULL)) OR (run_id IS NOT NULL AND usage_finalized_at IS NULL))
	)`
	_, err = tx.Exec(ctx, finishEval, s.eval.ID, finished)
	return err
}
