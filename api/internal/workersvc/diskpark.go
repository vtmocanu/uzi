package workersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// validateDiskParkPreventive enforces StateRequest.DiskParkPreventive's scope (PRD #1809 M5,
// D6): the flag only qualifies a 'data_volume_full' park, so a report carrying it with any
// other cause, or with no cause at all, is a protocol error (ErrInvalidState → 400) rather than
// a silently ignored field. It runs with SetState's other cause validation, before any SQL.
func validateDiskParkPreventive(req StateRequest) error {
	if req.DiskParkPreventive == nil {
		return nil
	}
	if req.RecoveryCause == nil || *req.RecoveryCause != recoveryCauseDataVolumeFull {
		return fmt.Errorf("%w: disk_park_preventive requires recovery_cause %q", ErrInvalidState, recoveryCauseDataVolumeFull)
	}
	return nil
}

// parkDataVolumeFull is SetState's data-volume-full park transaction (PRD #1809 M5, D6). A worker
// whose write to its data volume failed disk-full after a reclaim and one retry (or that stopped
// the run preventively before the volume filled) parks the run on 'recovery_wait' with the typed
// cause 'data_volume_full', or — past UZI_RUN_DISK_PARK_MAX counted parks — holds it
// with a NULL retry deadline until the owner resumes it. It returns (run, rows, err) in the
// parkForgeUnreachable shape:
//
//   - rows == 1, err == nil: an APPLIED transition (park, cap-hold, or cancel). SetState re-reads
//     the run and runs the shared post-switch fan-out. Holds are nonterminal.
//   - rows == 0, err == nil: a NO-OP the caller maps to 409 {run}: any report onto a run that is
//     no longer 'running', which covers the idempotent duplicate of an already-applied disk park
//     (status recovery_wait, cause data_volume_full — never counted twice).
//   - err == ErrStaleClaim: the report's generation is not the locked run's, or the claim was
//     released. Nothing is mutated; the returned run is the locked row, and the handler answers
//     the generic 409 {run, disposition: stale_claim}.
//
// Fencing is the forge park's: the claim generation is REQUIRED (absent is a 400, since a
// mismatch needs a value to compare), the run row is locked FOR UPDATE and the generation
// checked FIRST, then the not-running no-op, then a stamped stop, then the park-or-hold. Unlike
// the pre-clone forge park it settles NO custody hold: a disk park can land mid-run with
// committed work only this worker holds, so the generation's hold stays open and the worker keeps
// its local custody (D6, "a data_volume_full park still holds custody").
//
// A stop verdict stamped on the row (an owner cancel, a graceful stop, an auto-stop) wins over
// the park, exactly as in parkForgeUnreachable: the run ends 'cancelled' through
// CancelRunByWorker, is never parked and never failed 'data_volume_full', so neither a later
// promotion nor the cap turns a deliberate wind-down into a retry or a disk failure.
//
// A PREVENTIVE park (req.DiskParkPreventive == true) parks WITHOUT bumping disk_park_count and
// is never capped, so a run the worker keeps stopping before the volume fills cannot be held
// by it. Every finite disk park uses the ordinary recovery-wait backoff (shaped by
// recovery_wait_count and capped at RunRecoveryMaxPark), so repeated parks back off to a bounded
// ceiling rather than spinning.
func (s *Service) parkDataVolumeFull(ctx context.Context, wkr store.Worker, owned store.Run, req StateRequest, sessionID pgtype.Text) (store.Run, int64, error) {
	if req.ClaimGeneration == nil {
		return store.Run{}, 0, fmt.Errorf("%w: data_volume_full park requires claim_generation", ErrInvalidState)
	}
	if s.txBeginner == nil {
		// The park-or-hold decision reads the counter under the row lock, which needs a
		// transaction. Production always wires one; refuse (500) rather than park uncounted, so
		// the worker keeps the run and its custody and retries the report.
		return store.Run{}, 0, fmt.Errorf("data_volume_full park unavailable: no tx beginner wired for run %s", owned.ID)
	}
	counted := req.DiskParkPreventive == nil || !*req.DiskParkPreventive

	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return store.Run{}, 0, err
	}
	// A no-op after a successful Commit; on every early return it releases the FOR UPDATE lock.
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := store.New(tx)

	workerID := pgconv.UUID(wkr.ID)
	run, err := qtx.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{ID: owned.ID, WorkerID: workerID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, 0, ErrRunNotOwned
		}
		return store.Run{}, 0, err
	}

	// Precedence 1 — stale claim, nothing mutated (#1247): a reclaim moved the generation past
	// the reported one, or a switch/wall park released this claim.
	if run.ClaimGeneration != *req.ClaimGeneration || run.ClaimReleasedAt.Valid {
		return run, 0, ErrStaleClaim
	}

	// Precedence 2 — a report onto a run that is no longer 'running' is a plain no-op → 409 {run}
	// with the run's real status. This includes the idempotent duplicate of an applied disk park
	// (a lost ack: recovery_wait / data_volume_full at the same, still-unreleased generation),
	// which therefore is never counted twice; it needs no branch of its own because its answer
	// is the same no-op.
	if run.Status != "running" {
		return run, 0, nil
	}

	// Precedence 3 — a stamped stop verdict is a deliberate wind-down, not a disk park: cancel
	// the run (status 'cancelled', fail_origin NULL, not judged) rather than park or cap-hold it.
	// Mirrors parkForgeUnreachable's stamped-stop branch, including its caveat: this cancels on
	// ANY stamped stop_kind, and a mid-run report can only meet 'cancelled', 'stopped' or
	// 'auto_stopped' ('plan_rejected' is stamped at the plan gate, 'scope_capped' at completion).
	// No custody hold is settled here: the hold is left exactly as SetState's failed arm leaves
	// it when that arm routes a stamped cancel to CancelRunByWorker.
	if run.StopKind.Valid && run.StopKind.String != "" {
		n, cerr := qtx.CancelRunByWorker(ctx, store.CancelRunByWorkerParams{ID: run.ID, WorkerID: workerID})
		if cerr != nil {
			return store.Run{}, 0, cerr
		}
		if n != 1 {
			// The status='running' guard did not match under the lock; commit nothing.
			return run, 0, nil
		}
		if err := tx.Commit(ctx); err != nil {
			return store.Run{}, 0, err
		}
		return run, 1, nil
	}

	// Park-or-hold. disk_park_count is read from the LOCKED row (the value BEFORE this park); a
	// COUNTED park that would take it past the cap holds the run instead. RunDiskParkMax == 0 is
	// unlimited. A preventive park never reaches the cap branch.
	maxParks := s.p.RunDiskParkMax
	if counted && maxParks != 0 && int(run.DiskParkCount)+1 > maxParks {
		held, herr := qtx.HoldRunDataVolumeFull(ctx, store.HoldRunDataVolumeFullParams{
			SessionID: sessionID, ID: run.ID, WorkerID: workerID,
			ClaimGeneration: *req.ClaimGeneration,
		})
		if errors.Is(herr, pgx.ErrNoRows) {
			return run, 0, nil
		}
		if herr != nil {
			return store.Run{}, 0, herr
		}
		if err := tx.Commit(ctx); err != nil {
			return store.Run{}, 0, err
		}
		return held, 1, nil
	}

	retryNotBefore := s.now().Add(s.recoveryParkFallbackFor(run.RecoveryWaitCount) + recoveryParkJitter())
	parked, perr := qtx.ParkRunDataVolumeFull(ctx, store.ParkRunDataVolumeFullParams{
		ResetProviderStreak: req.ProviderProgressTurns != nil && *req.ProviderProgressTurns > 0,
		Counted:             counted,
		RetryNotBefore:      pgconv.Time(retryNotBefore),
		SessionID:           sessionID,
		ID:                  run.ID,
		WorkerID:            workerID,
		ClaimGeneration:     pgconv.Int8Ptr(req.ClaimGeneration),
	})
	if perr != nil {
		if errors.Is(perr, pgx.ErrNoRows) {
			// A guard did not match under the lock — impossible given the checks above, but
			// answer the locked row as a no-op rather than commit anything.
			return run, 0, nil
		}
		return store.Run{}, 0, perr
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, 0, err
	}
	return parked, 1, nil
}

// isOwnerNullHold identifies an owner-only recovery hold that a late worker report must not
// disturb: the data-volume-full hold (NULL retry stamp) and the Anthropic spend-limit hold
// (always NULL retry, issue #3767). It is not a finite retry park.
func isOwnerNullHold(run store.Run) bool {
	if run.Status != "recovery_wait" || !run.RecoveryWaitCause.Valid {
		return false
	}
	return isDataVolumeFullHeld(run) || run.RecoveryWaitCause.String == recoveryCauseAnthropicSpendLimit
}

// isDataVolumeFullHeld identifies an owner-only disk hold, not a finite retry park.
func isDataVolumeFullHeld(run store.Run) bool {
	return run.Status == "recovery_wait" && run.RecoveryWaitCause.Valid && run.RecoveryWaitCause.String == recoveryCauseDataVolumeFull && !run.RecoveryRetryNotBefore.Valid
}

// publicationAuthFenced is the run-row fence of a publication_forge_auth_rejected hold: the column
// equals the current claim generation. The next claim moves claim_generation past it.
func publicationAuthFenced(run store.Run) bool {
	return run.PublicationAuthHoldGeneration.Valid && run.PublicationAuthHoldGeneration.Int64 == run.ClaimGeneration
}

// interactiveTask reports whether the run is an interactive task, the only kind that parks in
// awaiting_followup.
func interactiveTask(run store.Run) bool {
	return run.Kind == runkind.Task && run.Interactive
}

// planningWallQueued reports whether the run is queued at its planning-wall marker: an owner
// Extend queued it and stamped the marker with the claim generation of the parked flight.
func planningWallQueued(run store.Run) bool {
	return run.Status == "queued" && run.PlanningWallGeneration.Valid && run.PlanningWallGeneration.Int64 == run.ClaimGeneration
}

// wallParked reports whether the run is in the worker-reported wall park (the claim is kept).
func wallParked(run store.Run) bool {
	return run.Status == "paused" && run.HoldReason.Valid && run.HoldReason.String == "budget_exhausted"
}

// stopKindEmpty reports whether no owner or system stop is stamped on the run.
func stopKindEmpty(run store.Run) bool {
	return !run.StopKind.Valid || run.StopKind.String == ""
}

// currentClaimReport reports whether the report is stamped with the run's current, unreleased
// claim generation.
func currentClaimReport(run store.Run, req StateRequest) bool {
	return req.ClaimGeneration != nil && *req.ClaimGeneration == run.ClaimGeneration && !run.ClaimReleasedAt.Valid
}

// wallParkedFollowupStale reports whether a refused awaiting_followup report is answered
// ErrStaleClaim (409 disposition stale_claim) instead of a generic refusal (issue #5233). It holds
// for the interactive flight's own late follow-up park, at its own unreleased claim generation, on
// a wall-parked row (paused budget_exhausted) or a queued-at-marker row (an owner Extend), when no
// stop is pending. A shipped worker maps stale_claim to its existing quiet stops, keeping its
// source, where a generic 409 sends it down its generic failure and custody-settling path. A row
// carrying a stop kind, a publication auth fence or any other shape keeps the generic refusal.
func wallParkedFollowupStale(run store.Run, req StateRequest) bool {
	return req.State == "awaiting_followup" &&
		currentClaimReport(run, req) &&
		interactiveTask(run) && stopKindEmpty(run) &&
		!publicationAuthFenced(run) &&
		(wallParked(run) || planningWallQueued(run))
}

// wallParkedFlightFailure reports whether a worker's ordinary failed report comes from the
// interactive flight that is wall-parked (paused budget_exhausted) or queued at its planning-wall
// marker at its own unreleased claim generation, with no stop pending (issue #5233). Such a report
// is a journal an older worker wrote after a generic follow-up refusal; ending the run on it would
// fail an owner-extended run, so SetState answers it stale_claim without writing. Any stop kind
// (an owner decision, or a system stamp such as auto_stopped) is exempt, so a stop still settles.
func wallParkedFlightFailure(run store.Run, req StateRequest) bool {
	return req.State == "failed" &&
		interactiveTask(run) &&
		currentClaimReport(run, req) &&
		stopKindEmpty(run) &&
		(planningWallQueued(run) || wallParked(run))
}

// A stamped worker cancellation still consumes the owner's stop verdict.
func ownerHoldRefusesReport(run store.Run, req StateRequest) bool {
	// Each hold's own typed report retains its required-generation validation and locked
	// lost-ACK/stale/cancel precedence, including reports onto an existing hold.
	if req.State == "recovery_wait" && req.RecoveryCause != nil &&
		(*req.RecoveryCause == recoveryCauseDataVolumeFull || *req.RecoveryCause == recoveryCauseAnthropicSpendLimit) {
		return false
	}
	// Reject a report from the parked planning flight before classifying a gate
	// presentation or charging refusal budget. The next claim advances the generation.
	if planningWallQueued(run) {
		switch req.State {
		case "awaiting_input", "awaiting_approval":
			return true
		}
		// Issue #5233: the interactive flight's stamped follow-up park is refused too. An unstamped
		// (legacy) report and every other kind keep reaching SetRunAwaitingFollowup, whose SQL
		// fence refuses the queued marker row for them.
		if req.State == "awaiting_followup" && req.ClaimGeneration != nil && interactiveTask(run) {
			return true
		}
	}
	// Issue #5233: and the same flight's follow-up park from the worker-reported wall park.
	if req.State == "awaiting_followup" && req.ClaimGeneration != nil && interactiveTask(run) && wallParked(run) {
		return true
	}
	// Issue #4838: keep the active publication auth hold and its queued state after
	// Resume until the next claim advances the generation.
	if publicationAuthFenced(run) {
		if req.State == "failed" && (run.Status == "queued" || !run.StopKind.Valid || run.StopKind.String == "") {
			return true
		}
		activeHold := run.Status == "recovery_wait" && run.RecoveryWaitCause.String == "forge_unreachable" &&
			run.RecoveryWaitPhase.String == publicationPhase && !run.RecoveryRetryNotBefore.Valid
		if activeHold || run.Status == "queued" {
			switch req.State {
			case "awaiting_input", "awaiting_followup", "awaiting_approval", "completed":
				return true
			}
		}
	}
	return isOwnerNullHold(run) && req.State != "cancelled" &&
		(req.State != "failed" || !run.StopKind.Valid || run.StopKind.String == "")
}
