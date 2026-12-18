package workersvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	evalWallExceeded    = "wall_exceeded"
	evalTrialFailed     = "eval_trial_failed"
	evalWorkerLost      = "worker_lost"
	evalQuestion        = "needs_human: question"
	evalApprovalBlocked = "needs_human: approval_blocked"
)

// EvalTrialSettler writes the terminal run and trial, closes the claim and
// snapshots usage in tx. The caller owns commit and holds the worker, owner,
// eval, usage and run locks in that order.
type EvalTrialSettler func(ctx context.Context, tx pgx.Tx, worker store.Worker, eval store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error

// SetEvalTrialSettler installs the shared eval settlement writer before serving.
func (s *Service) SetEvalTrialSettler(settle EvalTrialSettler) {
	s.settleEvalTrial = settle
}

func (s *Service) SetEvalMaintenance(maintain func(context.Context) error) {
	s.maintainEvals = maintain
}

type lockedEvalTrial struct {
	worker store.Worker
	eval   store.Eval
	trial  store.EvalTrial
	run    store.Run
}

func lockEvalTrial(ctx context.Context, q *store.Queries, worker store.Worker, id uuid.UUID) (lockedEvalTrial, error) {
	observed, err := q.GetEvalTrialByRun(ctx, pgconv.UUID(id))
	if err != nil {
		return lockedEvalTrial{}, err
	}
	if err := q.LockEvalOwner(ctx, worker.UserID); err != nil {
		return lockedEvalTrial{}, err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: observed.EvalID, OwnerUserID: worker.UserID})
	if err != nil {
		return lockedEvalTrial{}, err
	}
	if err := q.LockRunUsage(ctx, id); err != nil {
		return lockedEvalTrial{}, err
	}
	run, err := q.GetRunByIDForUpdate(ctx, id)
	if err != nil {
		return lockedEvalTrial{}, err
	}
	trial, err := q.LockEvalTrialByRun(ctx, pgconv.UUID(id))
	if err != nil {
		return lockedEvalTrial{}, err
	}
	if run.Kind != runkind.EvalTrial || run.UserID != worker.UserID || run.WorkerID != pgconv.UUID(worker.ID) ||
		run.RepoID != pgconv.UUID(eval.RepoID) || !run.ReportOnly || run.IssueIid.Valid ||
		run.EgressProfileID.Valid != worker.IsolatedLane || (worker.Ephemeral && worker.EphemeralRunID != pgconv.UUID(id)) ||
		trial.EvalID != eval.ID || trial.BaseSha != eval.BaseSha {
		return lockedEvalTrial{}, ErrRunNotOwned
	}
	return lockedEvalTrial{worker: worker, eval: eval, trial: trial, run: run}, nil
}

func (l lockedEvalTrial) active() bool {
	return l.eval.Status == "running" && l.trial.Status == "running" && l.run.ClaimGeneration >= 1 &&
		!l.run.ClaimReleasedAt.Valid && !l.run.StopKind.Valid &&
		(l.run.Status == "claimed" || l.run.Status == "running" || l.run.Status == "limit_wait")
}

// undeliveredRelease reports a trial whose claim the finisher released undelivered (issue #4900): queued at
// its claimed generation (worker kept, claim not released, never started), waiting for the reclaim. Only its
// wall can end it; no worker holds it, so there is no heartbeat to lose.
func (l lockedEvalTrial) undeliveredRelease() bool {
	return l.eval.Status == "running" && l.trial.Status == "running" && l.run.Status == "queued" &&
		l.run.ClaimGeneration >= 1 && !l.run.ClaimReleasedAt.Valid && !l.run.StopKind.Valid && !l.run.FirstStartedAt.Valid
}

func (s *Service) finishEvalTrial(ctx context.Context, tx pgx.Tx, l lockedEvalTrial, status, reason string) (store.Run, error) {
	if s.settleEvalTrial == nil {
		return l.run, errors.New("eval trial settlement is unavailable")
	}
	if err := s.settleEvalTrial(ctx, tx, l.worker, l.eval, l.trial, l.run, status, reason); err != nil {
		return l.run, err
	}
	return store.New(tx).GetRunByID(ctx, l.run.ID)
}

func (s *Service) invalidateEvalClaim(ctx context.Context, tx pgxClaimFinishTx, l lockedEvalTrial, reason, origin string) (*ClaimPayload, string, error) {
	if err := tx.StopEvalAdmission(ctx, store.StopEvalAdmissionParams{
		EvalID: l.eval.ID, Status: "failed",
		EvalReason: pgconv.Text(EvalConfigurationInvalidated), TrialReason: pgconv.Text(EvalConfigurationInvalidated),
	}); err != nil {
		return nil, "", err
	}
	return s.finishEvalClaimRefusal(ctx, tx, l, reason, origin)
}

func (s *Service) finishEvalClaimRefusal(ctx context.Context, tx pgxClaimFinishTx, l lockedEvalTrial, reason, origin string) (*ClaimPayload, string, error) {
	if _, err := s.finishEvalTrial(ctx, tx.tx, l, "failed", reason); err != nil {
		return nil, "", err
	}
	if origin != "" && origin != "agent_failure" {
		if _, err := tx.tx.Exec(ctx, "UPDATE runs SET fail_origin = $2 WHERE id = $1", l.run.ID, origin); err != nil {
			return nil, "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return nil, "failed", nil
}

func (s *Service) setEvalTrialState(ctx context.Context, wkr store.Worker, observed store.Run, req StateRequest) (store.Run, bool, error) {
	switch req.State {
	case "running", "failed", "awaiting_input", "awaiting_approval":
	default:
		return observed, false, fmt.Errorf("%w: unsupported eval trial report %q", ErrInvalidState, req.State)
	}
	if req.ClaimGeneration == nil || *req.ClaimGeneration <= 0 {
		return observed, false, ErrClaimGenerationRequired
	}
	if s.txBeginner == nil {
		return observed, false, errors.New("eval trial state transaction is unavailable")
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return observed, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	worker, err := q.GetWorkerForUpdate(ctx, wkr.ID)
	if err != nil {
		return observed, false, err
	}
	if worker.UserID != wkr.UserID || worker.SnapshotRegisterNonce != wkr.SnapshotRegisterNonce ||
		(req.RegisterNonce != "" && req.RegisterNonce != worker.SnapshotRegisterNonce.String) ||
		!bytes.Equal(worker.TokenHash, wkr.TokenHash) {
		return observed, false, ErrStaleClaim
	}
	l, err := lockEvalTrial(ctx, q, worker, observed.ID)
	if err != nil {
		// An orphaned trial (its eval was deleted, so the eval_trials link is gone) has nothing left
		// to report into: answer the worker as a stale claim.
		if errors.Is(err, pgx.ErrNoRows) {
			return observed, false, ErrStaleClaim
		}
		return observed, false, err
	}
	if !l.active() || l.run.ClaimGeneration != *req.ClaimGeneration {
		return l.run, false, ErrStaleClaim
	}

	expired, err := evalTrialExpired(ctx, tx, l.trial)
	if err != nil {
		return l.run, false, err
	}
	if !l.trial.WallDeadlineAt.Valid {
		return l.run, false, ErrStaleClaim
	}
	status, reason, err := evalReportOutcome(ctx, tx, l, req, expired)
	if err != nil {
		return l.run, false, err
	}
	run := l.run
	applied := true
	if status != "" {
		if err := s.terminalMessageFence(ctx, q, run.ID, run, req); err != nil {
			return run, false, err
		}
		run, err = s.finishEvalTrial(ctx, tx, l, status, reason)
	} else {
		run, applied, err = s.recordEvalRunning(ctx, q, run, worker, req)
	}
	if err != nil || !applied {
		return l.run, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return l.run, false, err
	}
	s.publishRunState(run)
	return run, true, nil
}

// evalReportOutcome is the settlement a worker's report on the locked trial asks for ("" status: none, record
// the running report). A wall report (failed, wall_exceeded) is classified by the deadline the worker stopped
// at, before and regardless of the server's clock (issue #5142); any other report on an expired trial is the
// wall the server observed. Both are decided by evalWallOutcome. A non-wall report on an unexpired trial reads
// no delivery row.
func evalReportOutcome(ctx context.Context, tx pgx.Tx, l lockedEvalTrial, req StateRequest, expired bool) (status, reason string, err error) {
	switch {
	case isEvalWallReport(req):
		return l.evalWallOutcome(ctx, tx, true, req.EvalWallStoppedAt)
	case expired:
		return l.evalWallOutcome(ctx, tx, false, nil)
	case req.State == "awaiting_input":
		return "failed", evalQuestion, nil
	case req.State == "awaiting_approval":
		return "failed", evalApprovalBlocked, nil
	case req.State == "running":
		if !l.run.AutoApprove || len(l.run.AutoApproveBlockedReasons) != 0 {
			return "failed", evalApprovalBlocked, nil
		}
		return "", "", nil
	}
	if req.FailureReason != nil {
		switch *req.FailureReason {
		case evalQuestion, evalApprovalBlocked, "artifact_capture", "unsupported_base", "eval_usage_unacknowledged":
			return "failed", *req.FailureReason, nil
		case "infra_failure: worker_lost":
			return "infra_failure", evalWorkerLost, nil
		}
	}
	return "failed", evalTrialFailed, nil
}

func (s *Service) recordEvalRunning(ctx context.Context, q *store.Queries, run store.Run, worker store.Worker, req StateRequest) (store.Run, bool, error) {
	if run.Status != "claimed" && run.Status != "running" {
		return run, false, ErrStaleClaim
	}
	if req.PlanMd != nil {
		plan, removed := stripNUL(*req.PlanMd)
		if removed != 0 && requiresOrganizationEvalOutputGuard(run) {
			return run, false, ErrInvalidState
		}
		if strings.TrimSpace(plan) == "" {
			return run, false, ErrInvalidState
		}
		rows, err := q.SetRunAutopilotPlan(ctx, store.SetRunAutopilotPlanParams{
			ID: run.ID, WorkerID: pgconv.UUID(worker.ID), PlanMd: pgconv.Text(plan),
		})
		if err != nil || rows == 0 {
			return run, false, err
		}
	}
	params, err := s.boundClaimControlService(q).runningStateParams(ctx, run, req)
	if err != nil {
		return run, false, err
	}
	params.ID = run.ID
	params.WorkerID = pgconv.UUID(worker.ID)
	params.FreshConfirmGeneration = pgconv.Int8Ptr(req.ClaimGeneration)
	params.IterationCount = req.IterationCount
	if req.SessionID != nil && requiresOrganizationEvalOutputGuard(run) {
		if _, removed := stripNUL(*req.SessionID); removed != 0 {
			return run, false, ErrInvalidState
		}
	}
	params.SessionID = stripNULParam(req.SessionID)
	params.RunMaxIterations = int32(s.p.RunMaxIterations) //nolint:gosec // RunMaxIterations is bounded by configuration.
	params.RunTimeoutSeconds = int32(s.p.RunTimeout.Seconds())
	params.MilestoneBudgetCap = milestoneBudgetCap
	params.SizeBudgetFactorL = sizeBudgetFactorL
	params.BudgetWallCeilingSeconds = budgetDurationSeconds(s.p.RunWallCeiling)
	params.InferredCapabilities, params.InferredTools, params.SizeClass = inferredRequirementParams(req)
	params.CapabilityInferenceEvidence = capabilityEvidenceParam(req)
	rows, err := q.SetRunRunning(ctx, params)
	if err != nil || rows == 0 {
		return run, false, err
	}
	current, err := q.GetRunByID(ctx, run.ID)
	return current, err == nil, err
}

func evalTrialExpired(ctx context.Context, tx pgx.Tx, trial store.EvalTrial) (bool, error) {
	var expired bool
	err := tx.QueryRow(ctx, "SELECT COALESCE(clock_timestamp() >= $1::timestamptz, false)", trial.WallDeadlineAt).Scan(&expired)
	return expired, err
}

// Registration proves the old process is gone even when its last heartbeat
// is fresh. Settle with its nonce before rotation, while holding the worker
// row and before generic recovery takes any run locks. The eval owner lock
// serializes all the owner's evals if the worker held more than one.
func (s *Service) settleEvalTrialsOnRegister(ctx context.Context, tx pgx.Tx, prior store.Worker) ([]store.Run, error) {
	if !slices.Contains(prior.ProtocolCapabilities, capability.EvalTrialV1) {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, claim_generation FROM runs WHERE worker_id = $1 AND kind = 'eval_trial'
		AND claim_generation >= 1 AND claim_released_at IS NULL AND stop_kind IS NULL
		AND status IN ('claimed', 'running', 'limit_wait') ORDER BY id`, prior.ID)
	if err != nil {
		return nil, err
	}
	held, err := pgx.CollectRows(rows, pgx.RowToStructByPos[heldEvalTrial])
	if err != nil {
		return nil, err
	}
	q := store.New(tx)
	var settled []store.Run
	for _, h := range held {
		id := h.ID
		l, err := lockEvalTrial(ctx, q, prior, id)
		if errors.Is(err, pgx.ErrNoRows) {
			// An orphaned trial (issue #4900): its eval was deleted, so there is nothing to settle into.
			run, ok, orphanErr := failOrphanedEvalTrialOnRegister(ctx, tx, q, prior, h, err)
			if orphanErr != nil {
				return nil, orphanErr
			}
			if ok {
				settled = append(settled, run)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if !l.active() {
			continue
		}
		status, reason := "infra_failure", evalWorkerLost
		expired, err := evalTrialExpired(ctx, tx, l.trial)
		if err != nil {
			return nil, err
		}
		if expired {
			if status, reason, err = l.evalWallOutcome(ctx, tx, false, nil); err != nil {
				return nil, err
			}
		}
		run, err := s.finishEvalTrial(ctx, tx, l, status, reason)
		if err != nil {
			return nil, err
		}
		settled = append(settled, run)
	}
	return settled, nil
}

type heldEvalTrial struct {
	ID         uuid.UUID
	Generation int64
}

// failOrphanedEvalTrialOnRegister ends a trial run the registering worker holds whose eval_trials link is
// gone (issue #4900), so it cannot block Register. It writes on the Register transaction's queries, never the
// pool. ok reports a run it failed. A zero-row write is skipped only when a fresh read proves the owner's
// cancel already settled the very same claim of this orphan (cancelled, stop_kind cancelled, claim released,
// no link); anything else, including the run being gone, returns lockErr so Register still refuses.
func failOrphanedEvalTrialOnRegister(ctx context.Context, tx pgx.Tx, q *store.Queries, prior store.Worker, h heldEvalTrial, lockErr error) (store.Run, bool, error) {
	rows, err := q.FailOrphanedEvalTrialRunOnRegister(ctx, store.FailOrphanedEvalTrialRunOnRegisterParams{
		ID: h.ID, UserID: prior.UserID, WorkerID: pgconv.UUID(prior.ID), ClaimGeneration: h.Generation,
		FailureReason: pgconv.Text(evalWorkerLost), FailOrigin: pgconv.Text("agent_failure"),
		ReleasedWorkerNonce: prior.SnapshotRegisterNonce,
	})
	if err != nil {
		return store.Run{}, false, err
	}
	if rows == 1 {
		run, err := q.GetRunByID(ctx, h.ID)
		return run, err == nil, err
	}
	var cancelled bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM runs r WHERE r.id = $1 AND r.worker_id = $2 AND r.user_id = $3 AND r.kind = 'eval_trial'
			AND r.claim_generation = $4 AND r.status = 'cancelled' AND r.stop_kind = 'cancelled'
			AND r.claim_released_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM eval_trials t WHERE t.run_id = r.id))`,
		h.ID, prior.ID, prior.UserID, h.Generation).Scan(&cancelled)
	if err != nil {
		return store.Run{}, false, err
	}
	if !cancelled {
		return store.Run{}, false, lockErr
	}
	return store.Run{}, false, nil
}

type evalSweepCandidate struct {
	runID    uuid.UUID
	workerID uuid.UUID
}

// sweepEvalTrials settles expired walls and stale workers. Each pass reads at
// most 64 candidates, has a ten-second budget, and gives each candidate at
// most one second under lock. A failed candidate leaves its siblings eligible.
func (s *Service) sweepEvalTrials(ctx context.Context, graceActive bool) (int64, error) {
	if s.txBeginner == nil || s.settleEvalTrial == nil {
		return 0, errors.New("eval trial sweep is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	staleAfter := pgtype.Interval{Microseconds: s.p.WorkerHeartbeatStale.Microseconds(), Valid: !graceActive}
	candidates, err := s.evalSweepCandidates(ctx, staleAfter)
	if err != nil {
		return 0, err
	}
	var count int64
	var sweepErr error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return count, errors.Join(sweepErr, err)
		}
		itemCtx, cancelItem := context.WithTimeout(ctx, time.Second)
		run, applied, err := s.sweepEvalTrial(itemCtx, candidate, staleAfter)
		cancelItem()
		if err != nil {
			sweepErr = errors.Join(sweepErr, fmt.Errorf("eval trial %s: %w", candidate.runID, err))
		}
		if applied {
			count++
			s.publishRunState(run)
		}
	}
	return count, sweepErr
}

func (s *Service) evalSweepCandidates(ctx context.Context, staleAfter pgtype.Interval) ([]evalSweepCandidate, error) {
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT r.id, w.id
		FROM eval_trials t
		JOIN evals e ON e.id = t.eval_id AND e.status = 'running'
		JOIN runs r ON r.id = t.run_id
		JOIN workers w ON w.id = r.worker_id
		WHERE t.status = 'running' AND r.kind = 'eval_trial' AND r.claim_generation >= 1
		  AND r.claim_released_at IS NULL AND r.stop_kind IS NULL
		  AND ((r.status IN ('claimed', 'running', 'limit_wait')
		        AND (t.wall_deadline_at <= statement_timestamp()
		             OR ($1::interval IS NOT NULL AND (w.last_heartbeat_at IS NULL OR w.last_heartbeat_at < statement_timestamp() - $1::interval))))
		       -- An undelivered release (issue #4900) has no flight to lose: only its wall ends it.
		       OR (r.status = 'queued' AND r.first_started_at IS NULL AND t.wall_deadline_at <= statement_timestamp()))
		ORDER BY t.wall_deadline_at NULLS LAST, r.id LIMIT 64`, staleAfter)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (evalSweepCandidate, error) {
		var c evalSweepCandidate
		err := row.Scan(&c.runID, &c.workerID)
		return c, err
	})
}

func (s *Service) sweepEvalTrial(ctx context.Context, c evalSweepCandidate, staleAfter pgtype.Interval) (store.Run, bool, error) {
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return store.Run{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	worker, err := q.GetWorkerForUpdate(ctx, c.workerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Run{}, false, nil
	}
	if err != nil {
		return store.Run{}, false, err
	}
	l, err := lockEvalTrial(ctx, q, worker, c.runID)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrRunNotOwned) {
		return store.Run{}, false, nil
	}
	released := err == nil && l.undeliveredRelease()
	if err != nil || (!l.active() && !released) {
		return l.run, false, err
	}
	var dbNow time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
		return l.run, false, err
	}
	expired := l.trial.WallDeadlineAt.Valid && !dbNow.Before(l.trial.WallDeadlineAt.Time)
	status, reason := "failed", evalWallExceeded
	switch {
	case !expired:
		if released {
			return l.run, false, nil // never the heartbeat branch: no worker holds this trial
		}
		cutoff := dbNow.Add(-time.Duration(staleAfter.Microseconds) * time.Microsecond)
		if !staleAfter.Valid || (worker.LastHeartbeatAt.Valid && !worker.LastHeartbeatAt.Time.Before(cutoff)) {
			return l.run, false, nil
		}
		status, reason = "infra_failure", evalWorkerLost
	case !released:
		// The active claim's wall, as the server observed it. An undelivered release has no active claim and no
		// acknowledgement to have been refused, so it stays wall_exceeded.
		if status, reason, err = l.evalWallOutcome(ctx, tx, false, nil); err != nil {
			return l.run, false, err
		}
	}
	run, err := s.finishEvalTrial(ctx, tx, l, status, reason)
	if err != nil {
		return l.run, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return l.run, false, err
	}
	return run, true, nil
}
