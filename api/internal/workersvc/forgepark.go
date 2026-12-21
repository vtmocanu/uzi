package workersvc

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// recoveryWaitCauses is the server enum for StateRequest.RecoveryCause (PRD #1392 M1, D9),
// matching migration 00232's runs_recovery_wait_cause_check. SetState validates a non-nil
// cause against this set BEFORE any state SQL, so an unknown value is a 400 rather than a
// constraint violation at the park write. NULL (an absent cause) is the LEGACY/untyped park
// and is not a member here — the empty-turn park writes NULL. 'forge_unreachable' and
// 'provider_outage' use dedicated park transactions; provider parks have their own streak
// accounting and owner hold (PRD #1733). 'empty_turn' remains reserved (D9) and, if reported,
// takes the ordinary untyped park. Issue #1766
// M2: 'vault_locked' (migration 00257) is reported by a worker whose codex refresh/release was
// answered 409 vault_locked (the owner's vault is locked); it takes the ordinary park too, but
// it is the ONE cause that park persists (recoveryCauseStored), so the surfaces can say "waiting
// for the vault to be unlocked" rather than the generic transient wording. PRD #1809 M5 (D6):
// 'data_volume_full' (migration 00261) is reported by a worker whose write to its data volume
// failed disk-full after a reclaim and one retry, or that stopped the run preventively before the
// volume filled; SetState routes it to its own park transaction (parkDataVolumeFull), which stores
// the cause and counts it toward the disk-only lifetime cap (UZI_RUN_DISK_PARK_MAX).
var recoveryWaitCauses = map[string]bool{
	recoveryCauseCodexIdleStall:                 true,
	recoveryCauseRetainedRecoveryAdoptionFailed: true,
	recoveryCauseRetainedRecoveryExhausted:      true,
	recoveryCauseWorkerMemoryPressure:           true,
	"forge_unreachable":                         true,
	"empty_turn":                                true,
	recoveryCauseProviderOutage:                 true,
	recoveryCauseVaultLocked:                    true,
	recoveryCauseDataVolumeFull:                 true,
	recoveryCauseCodexAccountUnavailable:        true,
	recoveryCauseAnthropicSpendLimit:            true,
}

// recoveryCauseVaultLocked is the issue #1766 cause for a run parked because its owner's vault
// is locked (the worker's codex refresh/release was answered 409 vault_locked).
const recoveryCauseVaultLocked = "vault_locked"

const recoveryCauseCodexIdleStall = "codex_idle_stall"

// recoveryCauseAnthropicSpendLimit is the issue #3767 cause for a run whose Anthropic API call
// was refused for a spend limit. The worker reports it (gated by the protocol feature
// recovery_cause_anthropic_spend_limit); setRecoveryWait parks it with a NULL retry, so it is an
// owner-held hold that only Resume, set-token or Cancel moves. Never promoted by the sweeper.
const recoveryCauseAnthropicSpendLimit = "anthropic_spend_limit"

// recoveryCauseDataVolumeFull is the PRD #1809 M5 (D6) cause for a run parked because its
// worker's data volume is (or was about to be) full. Historical cap failures retain
// this fail_origin for compatibility; current exhausted allowances hold for owner Resume.
const recoveryCauseDataVolumeFull = "data_volume_full"

// recoveryCauseProviderOutage is the PRD #1733 cause for a run parked because a provider error
// the harness classed as transient outlived its in-process retries. It is the wire token the
// worker reports and the token the typed park stores (already in runs_recovery_wait_cause_check
// since migration 00232); parkProviderOutage counts and bounds it.
const recoveryCauseProviderOutage = "provider_outage"

// recoveryCauseCodexAccountUnavailable is the PRD #1590 cause for a Codex run held on its
// quarantined subscription account or a same-alias re-login (D1/D2).
const recoveryCauseCodexAccountUnavailable = "codex_account_unavailable"

// serverRecoveryWaitCauses contains causes a worker cannot request.
// codex_account_unavailable is worker-requested only with CodexAccountParkV1,
// and is never written on the worker's word: the server re-derives it under lock.
// Together these sets partition runs_recovery_wait_cause_check.
var serverRecoveryWaitCauses = map[string]bool{
	"worker_requeue_exhausted":          true,
	"retained_continuation_unwitnessed": true,
}

// parkForgeUnreachable is SetState's forge pre-clone park transaction (PRD #1392 M1, D2/D3/D4).
// A transient forge failure at clone parks the run on 'recovery_wait' with a typed cause,
// settling a legacy exact-generation custody hold in the SAME locked transaction while
// retaining guarded inventory, or holds it past the forge cap, or cancels it when an owner
// cancel was stamped during the retries. Guarded custody survives each transition.
// It returns (run, rows, err):
//
//   - rows == 1, err == nil: an APPLIED transition (park, cap-hold, or cancel). The committed
//     run is returned; SetState re-reads it for shared fan-out. Only cancel is terminal.
//     The caller maps this to 200.
//   - rows == 0, err == nil: a NO-OP the caller maps to 409 {run}: the idempotent duplicate of
//     an already-applied forge park (status recovery_wait, cause forge_unreachable — never
//     double-incremented), or a stale report onto a run that is no longer 'running'.
//   - err == ErrForgeParkStaleClaim / ErrForgeParkCustodyUnsettled: a precedence refusal the
//     caller returns as a 409 {run, reason}. The returned run is the locked row (nothing
//     committed — the transaction rolled back).
//
// Precedence (strict): a claim-generation mismatch is stale_claim, checked FIRST with nothing
// mutated; then the already-parked idempotent case answers recovery_wait (no reason); then a
// current, unreleased generation whose exact-hold cardinality or legacy release step cannot
// settle rolls back as custody_unsettled. A guarded hold stays open through an applied park.
func (s *Service) parkForgeUnreachable(ctx context.Context, wkr store.Worker, owned store.Run, req StateRequest, sessionID pgtype.Text, holdReceiptOut **PublicationHoldReceipt) (store.Run, int64, error) {
	// Mapping locks are nonblocking to preserve existing deletion lock order.
	// A retry starts a completely new transaction: no park/custody/count changes
	// from a rejected attempt survive. Persistent contention stays retryable.
	const attempts = 3
	for attempt := 1; ; attempt++ {
		run, rows, err := s.parkForgeUnreachableAttempt(ctx, wkr, owned, req, sessionID, holdReceiptOut)
		if !isLockNotAvailable(err) || attempt >= attempts {
			return run, rows, err
		}
		if err := ctx.Err(); err != nil {
			return store.Run{}, 0, err
		}
	}
}

func (s *Service) parkForgeUnreachableAttempt(ctx context.Context, wkr store.Worker, owned store.Run, req StateRequest, sessionID pgtype.Text, holdReceiptOut **PublicationHoldReceipt) (store.Run, int64, error) {
	// A forge park report MUST carry the claim generation it holds — it is the #1247 fence the
	// stale_claim precedence keys on. Absent is a protocol error (400), not a stale claim: a
	// stale_claim is a generation MISMATCH, which needs a value to compare.
	if req.ClaimGeneration == nil {
		return store.Run{}, 0, fmt.Errorf("%w: forge_unreachable park requires claim_generation", ErrInvalidState)
	}

	// A publication hold report (issue #1324 D4) is a publication_resume_v1 protocol field: from a
	// worker that never negotiated it, it is a protocol error (400) before any lock is taken.
	if req.PublicationHoldReason != nil && !slices.Contains(wkr.ProtocolCapabilities, PublicationResumeFeature) {
		return store.Run{}, 0, fmt.Errorf("%w: publication_hold_reason requires the %s capability", ErrInvalidState, PublicationResumeFeature)
	}

	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return store.Run{}, 0, err
	}
	// A no-op after a successful Commit; on every early return it undoes the FOR UPDATE lock and
	// any release/transition, so a refused park never settles custody or moves state.
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := store.New(tx)

	workerID := pgconv.UUID(wkr.ID)
	// Match claimant lock order before touching a shared origin/reservation.
	if _, err := qtx.LockForgeOriginWorker(ctx, store.LockForgeOriginWorkerParams{
		WorkerID: wkr.ID, RunID: owned.ID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, 0, ErrRunNotOwned
		}
		return store.Run{}, 0, err
	}
	run, err := qtx.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{ID: owned.ID, WorkerID: workerID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The worker no longer owns the run (a cross-worker reclaim landed between the pre-tx
			// snapshot and this lock) → 404, the same as every other not-owned report.
			return store.Run{}, 0, ErrRunNotOwned
		}
		return store.Run{}, 0, err
	}

	// Precedence 1 — stale_claim (checked FIRST, nothing mutated, #1247): the report's generation
	// must equal the LOCKED run's claim_generation. A mismatch means a newer claim superseded this
	// worker's, so the park is refused with the run's real (mismatched-generation) row.
	if run.ClaimGeneration != *req.ClaimGeneration {
		return run, 0, ErrForgeParkStaleClaim
	}

	// Precedence 2 — idempotent already-parked (409 recovery_wait, no reason, NOT double-counted):
	// a duplicate of an already-applied forge park (a lost ack). The generation matched above (the
	// park preserves it), so this is the same claim re-reporting. Return the parked run as a no-op.
	if run.Status == "recovery_wait" && run.RecoveryWaitCause.Valid && run.RecoveryWaitCause.String == "forge_unreachable" {
		return run, 0, nil
	}

	// A stale report onto a run that is no longer 'running' (terminal, queued, empty-turn parked
	// with a NULL cause, …) is a plain no-op → 409 {run} with the run's real status. The park
	// writers below guard on status='running' too; this is the explicit, non-mutating branch.
	if run.Status != "running" {
		return run, 0, nil
	}

	// Precedence 3 — settle the exact-generation custody hold. Lock (FOR UPDATE) and count the
	// open holds for (run, this worker, this generation): EXACTLY ONE is required. The exact
	// release trusts the supplied generation and zero/several is an unsettleable custody state,
	// so anything but one refuses the park (rollback → 409 custody_unsettled). Holding the row
	// lock across the release stops a concurrent reconciler release from turning a verified single
	// hold into zero between the count and the release.
	//
	// Lock order note: the documented order is worker, run, side row, custody, cooldown. This
	// custody lock precedes the side-row read and write below. The run row lock taken above
	// serializes the side-row writers (they all take the run lock first); a reconciler custody
	// release does not take the run lock, but it never takes the side row either, so no writer
	// can hold the side row and wait on custody while this one holds custody and waits on the
	// side row.
	holdIDs, err := qtx.LockOpenCustodyHoldsForRunWorkerGeneration(ctx, store.LockOpenCustodyHoldsForRunWorkerGenerationParams{
		RunID:      run.ID,
		Generation: *req.ClaimGeneration,
		WorkerID:   wkr.ID,
	})
	if err != nil {
		return store.Run{}, 0, err
	}
	if len(holdIDs) != 1 {
		return run, 0, ErrForgeParkCustodyUnsettled
	}
	hold, err := qtx.GetCustodyHoldForSettle(ctx, store.GetCustodyHoldForSettleParams{HoldID: holdIDs[0], RunID: run.ID})
	if err != nil {
		return store.Run{}, 0, err
	}
	// Issue #1324 D3: a run with an active publication intent has unpublished work, so it never
	// takes the pre-clone path below. The check follows the generation and already-parked checks
	// above (so a duplicate is still a no-op) and precedes the no_adopted_source release, which
	// therefore never runs for an enrolled run; forge_park_count is not bumped either. A stamped
	// stop still cancels through the existing arm, without that release.
	intent, ierr := qtx.GetActivePublicationResume(ctx, run.ID)
	enrolled := ierr == nil
	if ierr != nil && !errors.Is(ierr, pgx.ErrNoRows) {
		return store.Run{}, 0, ierr
	}
	stopping := run.StopKind.Valid && run.StopKind.String != ""
	// A typed publication report for a run with no active intent is refused: dropping the phase
	// would take the pre-clone path below, releasing custody and counting a forge park. A stamped
	// stop still cancels through the existing arm. The transaction rolls back; nothing is mutated.
	if !enrolled && !stopping && req.RecoveryPhase != nil && *req.RecoveryPhase == publicationPhase {
		return run, 0, ErrPublicationNotEnrolled
	}
	if enrolled && !stopping {
		if err := publicationParkRefusal(wkr, req); err != nil {
			return run, 0, err
		}
		return s.parkPublicationForgeUnreachable(ctx, tx, qtx, wkr, run, intent, req, sessionID, holdReceiptOut)
	}

	// A delivered claim can have adopted local sources before reporting a forge failure.
	// Retain guarded inventory through this park; only the server's pre-delivery
	// ReleaseClaimCustodyNoAdoptedSource path supplies that final disposition.
	maxParks := s.p.RunForgeUnreachableMaxParks
	capHold := maxParks != 0 && int(run.ForgeParkCount) >= maxParks
	if !enrolled && !hold.InventoryGuarded && (!capHold || stopping) {
		released, err := qtx.ReleaseCustodyHoldExact(ctx, store.ReleaseCustodyHoldExactParams{
			RunID: run.ID, Generation: *req.ClaimGeneration, WorkerID: wkr.ID,
			ReleaseEvidence: pgconv.TextOrNull("no_adopted_source"),
		})
		if err != nil {
			return store.Run{}, 0, err
		}
		if released != 1 {
			return run, 0, ErrForgeParkCustodyUnsettled
		}
	}

	// A stop verdict may have been stamped concurrently during the clone retries (fact 4: the
	// stamp has no status guard). If one is present, this is a deliberate wind-down, not a park:
	// transition to 'cancelled' and commit. The legacy hold was released above; guarded
	// inventory remains in custody pending final disposition. An owner cancel is the realistic pre-clone verdict; a
	// graceful 'stopped' converges to 'cancelled' the same way the failed arm does
	// (CancelRunByWorker). Only a run with NO stamped verdict proceeds to park-or-hold.
	//
	// Issue #1399: the verdicts expected before the clone are an owner cancel ('cancelled') and a
	// graceful stop ('stopped'); both converge to 'cancelled' here, as in SetState's failed arm,
	// and SetState then settles a scope-directed run's audit row 'declined' off the re-read
	// status. This branch cancels on ANY stamped stop_kind, and CreateStopVerdictInput stamps
	// without a status guard, so a stamped 'plan_rejected' or 'auto_stopped' would be cancelled
	// too. If 'plan_rejected' is ever stamped pre-clone, route it to SetRunFailed with
	// fail_origin='plan_rejected', as the failed arm does, instead of cancelling it.
	if run.StopKind.Valid && run.StopKind.String != "" {
		n, cerr := qtx.CancelRunByWorker(ctx, store.CancelRunByWorkerParams{ID: run.ID, WorkerID: workerID})
		if cerr != nil {
			return store.Run{}, 0, cerr
		}
		if n != 1 {
			// The run moved out from under the lock in a way we cannot cancel; refuse safely.
			return run, 0, ErrForgeParkCustodyUnsettled
		}
		if err := tx.Commit(ctx); err != nil {
			return store.Run{}, 0, err
		}
		// PRD #1810 D3: for a non-enrolled run the exact hold's release committed above; an
		// enrolled run's stamped stop released nothing, so this only re-reads the retention record.
		s.SettleRetainedCheckpoint(run.ID)
		return run, 1, nil
	}

	// The finite allowance counts timed parks only. The next exhausted group holds
	// without releasing even legacy custody or consuming another timed allowance.
	// A stamped stop has already won above and never observes network evidence.
	if capHold {
		parked, err := qtx.HoldRunForgeUnreachable(ctx, store.HoldRunForgeUnreachableParams{
			ID: run.ID, WorkerID: workerID, ClaimGeneration: *req.ClaimGeneration,
			SessionID: sessionID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return run, 0, ErrForgeParkCustodyUnsettled
		}
		if err != nil {
			return store.Run{}, 0, err
		}
		if err := s.observeParkedForgeOrigin(ctx, qtx, parked); err != nil {
			return store.Run{}, 0, err
		}
		if err := tx.Commit(ctx); err != nil {
			return store.Run{}, 0, err
		}
		return parked, 1, nil
	}

	// Park. The retry stamp is computed EXACTLY as setRecoveryWait does — now + capped
	// exponential backoff (shaped by the LOCKED run's recovery_wait_count, the prior count) +
	// jitter — so the forge park shares the empty-turn park's promotion cadence.
	retryNotBefore := s.now().Add(s.recoveryParkFallbackFor(run.RecoveryWaitCount) + recoveryParkJitter())
	parked, perr := qtx.ParkRunForgeUnreachable(ctx, store.ParkRunForgeUnreachableParams{
		SessionReportGeneration: pgconv.Int8Ptr(req.ClaimGeneration),
		RetryNotBefore:          pgconv.Time(retryNotBefore),
		SessionID:               sessionID,
		ID:                      run.ID,
		WorkerID:                workerID,
	})
	if perr != nil {
		if errors.Is(perr, pgx.ErrNoRows) {
			// The status='running' guard did not match under the lock — impossible given the check
			// above, but refuse safely rather than commit a partial custody/park transaction.
			return run, 0, ErrForgeParkCustodyUnsettled
		}
		return store.Run{}, 0, perr
	}
	if err := s.observeParkedForgeOrigin(ctx, qtx, parked); err != nil {
		return store.Run{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, 0, err
	}
	// PRD #1810 D3: legacy custody release committed with the park; guarded custody remains
	// open. This arm leaves the run live, so it normally has no terminal retention record.
	// The post-commit settlement check re-reads any record under the run lock and respects
	// its state and open-hold guards, including the retained inventory hold.
	s.SettleRetainedCheckpoint(run.ID)
	return parked, 1, nil
}

// failForgeUnsettleable is the fail-safe for a forge_unreachable park report when no
// transaction beginner is wired (s.txBeginner == nil), so the atomic custody decision and park
// cannot run (PRD #1392 M1, D3). It MUST NOT do a blind untyped park without validating custody,
// so it takes the existing FAILED path with the coerced/default origin. The reconciler remains
// the legacy backstop; guarded custody awaits final disposition or explicit owner discard.
// In production txBeginner is always
// wired, so this is the tests/degraded-deployment path.
func (s *Service) failForgeUnsettleable(ctx context.Context, wkr store.Worker, runID uuid.UUID, harness string, req StateRequest, sessionID pgtype.Text) (int64, error) {
	failOrigin := "agent_failure"
	if o := CoerceFailOrigin(req.FailOrigin); o != nil {
		failOrigin = *o
	}
	return s.q.SetRunFailed(ctx, store.SetRunFailedParams{
		FailureReason:  limitAwareFailureReason(harness, req),
		FailOrigin:     pgconv.TextOrNull(failOrigin),
		PreservedPatch: clampWirePreservedPatch(req.PreservedPatch),
		SessionID:      sessionID,
		ID:             runID,
		WorkerID:       pgconv.UUID(wkr.ID),
		// PRD #1247 M5a-1 rework (m6): the DEGRADED (txBeginner == nil) path skips the outer FOR
		// UPDATE fence, so fence this fail per-query on the reported generation (nil-guarded by
		// Int8Ptr). A late gen-G forge-park report cannot fail a run already released or reclaimed
		// to G+1; a legacy nil-generation report still fails unconditionally.
		ClaimGeneration: pgconv.Int8Ptr(req.ClaimGeneration),
		// Issue #5233: like the failed report arm, a late report cannot end an interactive task
		// that the owner's Extend left queued at its planning-wall marker.
		RefusePlanningWallQueued: pgtype.Bool{Bool: true, Valid: true},
	})
}
