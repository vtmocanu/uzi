package workersvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// credential_disabled.go is the server side of the credential_disabled park (PRD #1732 D14):
// the claim-time classification sentinel, and the automatic promoter that returns a parked run
// to queued once its exact credential requirement is enabled again. The promoter also releases
// the credentials_reset hold (PRD #3989 M3) under the same lock order, with its own requirement
// rule (credentialsResetRequirementMet).
//
// Lock order, shared by every writer that can change a parked run's requirement:
//
//  1. the per-user secret mutation advisory lock (store.LockSecretMutation), always first;
//  2. for enrolled runs, the recorded worker FOR UPDATE, then the run FOR UPDATE;
//  3. the requirement source row FOR SHARE: the recorded worker (worker binding) or the users
//     row (Judge / self-improve binding);
//  4. the credential row FOR SHARE.
//
// Enable/disable, default changes, pool opt-in, worker and Judge rebinding (SetWorkerAnthropicToken,
// SetUserJudgeBinding) and the per-run reassignment of a HELD run (SetRunCredential's
// credential_disabled branch) take (1) first, so each promotion decision is serialized against
// them. Other requirement writers do not take (1): the override of a run in any other state (a
// credentials_reset hold SetRunCredential observes is refused before any write), and
// the held-state credential switch (StampHeldCredentialSwitch / ReleaseCredentialSwitch), touch
// runs that are not parked here and never race this hold. The promotion UPDATE is additionally
// guarded on the requirement columns it evaluated, so a writer outside (1) that does reach a held
// run matches 0 rows instead of promoting on a stale requirement. The claim finisher never takes
// (1): it holds only its run row and uses NOWAIT for every further lock.

// errCredentialDisabled is the claim-assembly outcome for a run whose resolved credential is
// locally disabled (PRD #1732 D2/D14). It is neither transient (a requeue would spin) nor
// terminal: finishRunClaimTx parks the exact undelivered claim on paused/credential_disabled
// and the promoter resumes it.
var errCredentialDisabled = errors.New("credential disabled")

const (
	// credentialPromotePageSize bounds one worklist page (runs of one owner, or owners).
	credentialPromotePageSize = 100
	// credentialPromoteConcurrency bounds how many owners' requested passes run at once.
	credentialPromoteConcurrency = 4
	// credentialPromotePassTimeout bounds one requested pass for one owner.
	credentialPromotePassTimeout = 30 * time.Second
)

// credentialPromoteTestHooks are the promoter's LiveDB race seams (nil in production).
type credentialPromoteTestHooks struct {
	// beforePromote runs inside a candidate's transaction, after every lock is held and the
	// requirement evaluated as met, before the guarded promote UPDATE. A non-nil error aborts
	// that candidate as a promotion error (rolled back).
	beforePromote func(ctx context.Context, runID uuid.UUID) error
	// afterLock runs inside a candidate's transaction right after the run's locked read and before
	// the requirement is judged, so a test can commit a change (a named-grant revoke) at the point
	// where a first-snapshot read would already be stale (D25). A non-nil error aborts the candidate.
	afterLock func(ctx context.Context, runID uuid.UUID) error
}

// credentialPromoteQueue coalesces requested promoter passes per owner. Its zero value is ready
// to use. A request for an owner whose pass is already running marks it dirty, so the running
// pass loops once more instead of starting a second goroutine; distinct owners run in their own
// goroutines, at most credentialPromoteConcurrency at a time.
type credentialPromoteQueue struct {
	mu      sync.Mutex
	running map[uuid.UUID]bool
	dirty   map[uuid.UUID]bool
	sem     chan struct{}
}

// RequestCredentialDisabledPromotion asks for an immediate credential_disabled promoter pass
// over one owner's held runs (PRD #1732 D14). It never blocks: the pass runs through the
// Service's background dispatcher and is coalesced per owner. Callers invoke it only AFTER the
// transaction that changed a requirement committed, never while holding a lock. The Sweep pass
// is the restart-safe fallback when a request is lost with the process.
func (s *Service) RequestCredentialDisabledPromotion(userID uuid.UUID) {
	if s == nil || userID == uuid.Nil {
		return
	}
	p := &s.credPromote
	p.mu.Lock()
	if p.running == nil {
		p.running, p.dirty = map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
		p.sem = make(chan struct{}, credentialPromoteConcurrency)
	}
	if p.running[userID] {
		p.dirty[userID] = true
		p.mu.Unlock()
		return
	}
	p.running[userID] = true
	sem := p.sem
	p.mu.Unlock()
	s.background(func() {
		sem <- struct{}{}
		defer func() { <-sem }()
		// released is set when the loop hands the owner back under p.mu, in the SAME critical
		// section as its last dirty check, so a request that lands after that check starts a
		// fresh goroutine instead of being dropped. The deferred cleanup covers only a
		// panicking pass: it releases the owner so later requests are not swallowed into a
		// dirty flag no goroutine drains, and the panic is recovered and logged (a best-effort
		// background pass must not take the process down; Sweep retries the owner).
		released := false
		defer func() {
			if r := recover(); r != nil {
				slog.Error("credential promoter: requested pass panicked", "user", userID, "panic", r)
			}
			if !released {
				p.mu.Lock()
				delete(p.running, userID)
				delete(p.dirty, userID)
				p.mu.Unlock()
			}
		}()
		for {
			s.runCredentialPromotePass(userID)
			p.mu.Lock()
			if p.dirty[userID] {
				delete(p.dirty, userID)
				p.mu.Unlock()
				continue
			}
			delete(p.running, userID)
			released = true
			p.mu.Unlock()
			return
		}
	})
}

// runCredentialPromotePass is one bounded requested pass for one owner.
func (s *Service) runCredentialPromotePass(userID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), credentialPromotePassTimeout)
	defer cancel()
	if _, err := s.promoteCredentialDisabledRuns(ctx, userID); err != nil {
		slog.Error("credential promoter: requested pass", "user", userID, "error", err)
	}
}

// promoteAllCredentialDisabledRuns is the Sweep fallback: it pages every owner with a held run
// and runs that owner's pass. A worklist read error fails the pass; a per-owner error is logged
// and the sweep continues with the next owner. Without a transaction beginner there is no
// fenced promoter, so it promotes nothing.
func (s *Service) promoteAllCredentialDisabledRuns(ctx context.Context) (int64, error) {
	if s.txBeginner == nil {
		return 0, nil
	}
	var total int64
	var after pgtype.UUID
	for {
		users, err := s.q.ListCredentialDisabledUsers(ctx, store.ListCredentialDisabledUsersParams{
			AfterUserID: after, PageSize: credentialPromotePageSize,
		})
		if err != nil {
			return total, fmt.Errorf("list credential-disabled owners: %w", err)
		}
		for _, userID := range users {
			n, err := s.promoteCredentialDisabledRuns(ctx, userID)
			total += n
			if err != nil {
				slog.Error("credential promoter: sweep pass", "user", userID, "error", err)
			}
		}
		if len(users) < credentialPromotePageSize {
			return total, nil
		}
		after = pgtype.UUID{Bytes: users[len(users)-1], Valid: true}
	}
}

// promoteCredentialDisabledRuns pages one owner's held runs oldest first and tries each in its
// own transaction. A run that stays held (requirement still disabled) is skipped by the keyset
// cursor, so one blocked run never starves the rest. A
// candidate whose transaction errors is logged and skipped the same way; the pass carries on
// with the owner's other runs and returns the joined candidate errors with the promoted count.
// Only a worklist read error stops the pass.
func (s *Service) promoteCredentialDisabledRuns(ctx context.Context, userID uuid.UUID) (int64, error) {
	if s.txBeginner == nil {
		return 0, nil
	}
	var promoted int64
	var errs []error
	params := store.ListCredentialDisabledRunsParams{UserID: userID, PageSize: credentialPromotePageSize}
	for {
		page, err := s.q.ListCredentialDisabledRuns(ctx, params)
		if err != nil {
			errs = append(errs, fmt.Errorf("list credential-disabled runs: %w", err))
			return promoted, errors.Join(errs...)
		}
		for _, r := range page {
			status, err := s.promoteCredentialDisabledRun(ctx, userID, r.ID)
			if err != nil {
				slog.Error("credential promoter: candidate", "user", userID, "run", r.ID, "error", err)
				errs = append(errs, fmt.Errorf("promote credential-disabled run %s: %w", r.ID, err))
				continue
			}
			switch status {
			case "queued":
				promoted++
				s.publishSwept(r.ID, "queued")
			case "paused":
				// Settled into the pending pause (owner pause or wall hold): still paused, but
				// its hold changed, so clients re-render it.
				s.publishSwept(r.ID, "paused")
			}
		}
		if len(page) < credentialPromotePageSize {
			return promoted, errors.Join(errs...)
		}
		last := page[len(page)-1]
		params.AfterStatusSince, params.AfterID = last.StatusSince, pgtype.UUID{Bytes: last.ID, Valid: true}
	}
}

// promoteCredentialDisabledRun is one candidate's transaction, in the fixed lock order above.
// It returns the status the run left the hold in: "queued" when it was promoted, "paused" when
// its requirement is met but a pending pause request or a spent budget settled it into a pause
// instead (releaseCredentialDisabledHold), or "" when it stays held (or is no longer this hold).
func (s *Service) promoteCredentialDisabledRun(ctx context.Context, userID, runID uuid.UUID) (string, error) {
	// READ COMMITTED explicitly (PRD #4540 D25): the requirement reads below are plain statements and
	// must each see the committed state of that statement, not the first snapshot a repeatable-read
	// database default would pin (an organization grant revoked after the first statement).
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// (1) The user lock, before any run lock.
	if err := store.LockSecretMutation(ctx, tx, userID); err != nil {
		return "", err
	}
	q := store.New(tx)
	// (2) Lock the enrolled worker before re-reading the run under its lock.
	run, err := lockCredentialDisabledCheckpointRun(ctx, q, userID, runID, int32(s.p.RunTimeout.Seconds()))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if h := s.credPromoteHooks; h != nil && h.afterLock != nil {
		if err := h.afterLock(ctx, runID); err != nil {
			return "", err
		}
	}
	if run.Status != "paused" || !run.HoldReason.Valid ||
		(run.HoldReason.String != holdCredentialDisabled && run.HoldReason.String != holdCredentialsReset &&
			run.HoldReason.String != holdProviderDestinationNotAllowed) {
		return "", nil // no longer this hold
	}
	// (3) + (4) The requirement source and the requirement credential.
	var met bool
	switch run.HoldReason.String {
	case holdProviderDestinationNotAllowed:
		// PRD #4320 module 5: the one provider refusal with a promoter. The requirement is the run's OWN
		// frozen binding (never the owner's Anthropic default or current provider source): re-queue only
		// when its URL is allowlisted again AND the binding is otherwise intact. provider_binding_stale
		// is not in this hold set at all: it has no promoter.
		var reason string
		reason, err = s.providerHoldRefusal(ctx, q, promotionRunBinding(run))
		if err != nil {
			return "", err
		}
		if reason == holdProviderBindingStale {
			// The binding broke while parked: the destination hold's copy ("resumes automatically") is
			// false now, so the hold becomes the final provider_binding_stale, in this same transaction
			// under the run lock (never a promotion).
			n, werr := q.RewriteProviderDestinationHoldStale(ctx, store.RewriteProviderDestinationHoldStaleParams{
				ID: run.ID, UserID: run.UserID, ClaimGeneration: run.ClaimGeneration,
			})
			if werr != nil {
				return "", fmt.Errorf("rewrite provider hold stale: %w", werr)
			}
			if n != 1 {
				return "", nil
			}
			if err := tx.Commit(ctx); err != nil {
				return "", err
			}
			return "paused", nil
		}
		if reason == holdProviderNotGranted {
			// An organization grant was revoked while the run was parked on its destination: the
			// hold's "resumes automatically" copy is false now, and provider_not_granted is not in the
			// worklist, so only an explicit owner Resume re-queues it (never a promotion).
			n, werr := q.RewriteProviderDestinationHoldNotGranted(ctx, store.RewriteProviderDestinationHoldNotGrantedParams{
				ID: run.ID, UserID: run.UserID, ClaimGeneration: run.ClaimGeneration,
			})
			if werr != nil {
				return "", fmt.Errorf("rewrite provider hold not granted: %w", werr)
			}
			if n != 1 {
				return "", nil
			}
			if err := tx.Commit(ctx); err != nil {
				return "", err
			}
			return "paused", nil
		}
		met = reason == ""
	case holdCredentialsReset:
		met, err = s.credentialsResetRequirementMet(ctx, q, run)
	default:
		heartbeatCutoff := pgconv.Time(s.now().Add(-s.p.WorkerHeartbeatStale))
		met, err = credentialRequirementMet(ctx, q, run, heartbeatCutoff)
	}
	if err != nil || !met {
		return "", err
	}
	if h := s.credPromoteHooks; h != nil && h.beforePromote != nil {
		if err := h.beforePromote(ctx, runID); err != nil {
			return "", err
		}
	}
	status, err := releaseCredentialDisabledHold(ctx, q, run, int32(s.p.RunTimeout.Seconds()))
	if err != nil || status == "" {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return status, nil
}

type credentialCheckpointAdmission interface {
	GetWorkerForUpdate(context.Context, uuid.UUID) (store.Worker, error)
	OptInCheckpointCoordinates(context.Context) error
}

// lockCredentialDisabledCheckpointRun runs after the secret advisory lock. Only an
// enrolled snapshot needs the worker lock; a changed binding or enrollment under
// the run lock refuses the operation without attempting a reverse worker lock.
func lockCredentialDisabledCheckpointRun(ctx context.Context, q interface {
	GetRunByID(context.Context, uuid.UUID) (store.Run, error)
	LockCredentialDisabledRunForPromotion(context.Context, store.LockCredentialDisabledRunForPromotionParams) (store.LockCredentialDisabledRunForPromotionRow, error)
}, userID, runID uuid.UUID, globalTimeoutSeconds int32) (store.LockCredentialDisabledRunForPromotionRow, error) {
	empty := store.LockCredentialDisabledRunForPromotionRow{}
	prior, err := q.GetRunByID(ctx, runID)
	if err != nil {
		return empty, err
	}
	if prior.UserID != userID {
		return empty, pgx.ErrNoRows
	}
	// Enrollment is read before the run lock so the bound worker is locked first.
	var pubEnrolled bool
	if pr, ok := q.(publicationEnrollmentReader); ok {
		if pubEnrolled, err = publicationEnrolled(ctx, pr, runID); err != nil {
			return empty, err
		}
	}
	var admission credentialCheckpointAdmission
	var capable, pubCapable bool
	if (len(prior.CheckpointCoordinates) > 0 || pubEnrolled) && prior.WorkerID.Valid {
		var ok bool
		admission, ok = q.(credentialCheckpointAdmission)
		if !ok {
			return empty, pgx.ErrNoRows
		}
		worker, err := admission.GetWorkerForUpdate(ctx, uuid.UUID(prior.WorkerID.Bytes))
		if err != nil {
			return empty, err
		}
		if worker.UserID != userID {
			return empty, pgx.ErrNoRows
		}
		capable = len(prior.CheckpointCoordinates) > 0 && slices.Contains(worker.ProtocolCapabilities, capability.TaskCheckpointCoordinatesV1)
		pubCapable = pubEnrolled && slices.Contains(worker.ProtocolCapabilities, PublicationResumeFeature)
	}
	run, err := q.LockCredentialDisabledRunForPromotion(ctx, store.LockCredentialDisabledRunForPromotionParams{
		ID: runID, UserID: userID, GlobalTimeoutSeconds: globalTimeoutSeconds,
	})
	if err != nil {
		return empty, err
	}
	if !bytes.Equal(prior.CheckpointCoordinates, run.CheckpointCoordinates) || (len(run.CheckpointCoordinates) > 0 && prior.WorkerID != run.WorkerID) {
		return empty, pgx.ErrNoRows
	}
	// Queue-only writes preserve the released claim. Settlement reopens authority
	// and still requires the bound worker's capability and API opt-in.
	if len(run.CheckpointCoordinates) > 0 && !capable && !run.CanQueue {
		return empty, pgx.ErrNoRows
	}
	// A publication enrollment that appeared, or a binding that moved, after the unlocked read
	// is refused like a checkpoint one: the worker was not locked first.
	if pr, ok := q.(publicationEnrollmentReader); ok {
		now, err := publicationEnrolled(ctx, pr, runID)
		if err != nil {
			return empty, err
		}
		if now && (!pubEnrolled || prior.WorkerID != run.WorkerID) {
			return empty, pgx.ErrNoRows
		}
		// Same rule for the bound worker without publication_resume_v1, or none: only the
		// queue arm leaves the released claim alone; settlement would raise the guard every pass.
		if now && !pubCapable && !run.CanQueue {
			return empty, pgx.ErrNoRows
		}
	}
	if capable {
		if err := admission.OptInCheckpointCoordinates(ctx); err != nil {
			return empty, err
		}
	}
	// A publication-enrolled run needs the opt-in whether or not it is checkpoint-enrolled.
	if pr, ok := q.(interface{ OptInPublicationResume(context.Context) error }); ok {
		if err := pr.OptInPublicationResume(ctx); err != nil {
			return empty, err
		}
	}
	return run, nil
}

// credentialHoldReleaser is the statement surface that moves a locked, requirement-met held run
// out of credential_disabled. Both the promoter's transaction and a held-run reassignment use it.
type credentialHoldReleaser interface {
	PromoteCredentialDisabledRun(ctx context.Context, arg store.PromoteCredentialDisabledRunParams) (store.PromoteCredentialDisabledRunRow, error)
	SettleCredentialDisabledPause(ctx context.Context, arg store.SettleCredentialDisabledPauseParams) (store.SettleCredentialDisabledPauseRow, error)
	SettleCredentialDisabledSpentBudget(ctx context.Context, arg store.SettleCredentialDisabledSpentBudgetParams) (store.SettleCredentialDisabledSpentBudgetRow, error)
}

// releaseCredentialDisabledHold moves a held run whose requirement is met out of the hold, in
// the caller's transaction, after the caller took the user lock and the run row (run is that
// locked read, with any override the caller just wrote). It never bypasses what else stands in
// the run's way (D14):
//
//   - a pending pause request (a worker that died after CreatePauseInput or RequestWallParks is
//     requeued with the request intact, by design) is consumed into the pause it asked for:
//     an owner request into the ordinary owner pause, a wall request into budget_exhausted;
//   - a timed run with budget left is promoted to queued;
//   - a timed run whose budget is spent settles into budget_exhausted, which the owner's
//     Extend resumes, instead of staying held with nothing left to wait for.
//
// It returns the status the run left the hold in ("queued" or "paused"), or "" when every
// guarded statement matched 0 rows (the requirement columns changed under a writer outside
// the caller's locks). An error means the caller must roll back.
func releaseCredentialDisabledHold(ctx context.Context, q credentialHoldReleaser, run store.LockCredentialDisabledRunForPromotionRow, globalTimeoutSeconds int32) (string, error) {
	status, err := "paused", error(nil)
	if run.PauseRequestedAt.Valid {
		_, err = q.SettleCredentialDisabledPause(ctx, store.SettleCredentialDisabledPauseParams{
			ID: run.ID, UserID: run.UserID,
			ExpectedOverrideMode:     run.CredentialOverrideMode,
			ExpectedOverrideSecretID: run.CredentialOverrideSecretID,
			ExpectedCodexSecretID:    run.CodexSecretID,
			ExpectedWorkerID:         run.WorkerID,
		})
	} else {
		_, err = q.PromoteCredentialDisabledRun(ctx, store.PromoteCredentialDisabledRunParams{
			ID: run.ID, UserID: run.UserID,
			ExpectedOverrideMode:     run.CredentialOverrideMode,
			ExpectedOverrideSecretID: run.CredentialOverrideSecretID,
			ExpectedCodexSecretID:    run.CodexSecretID,
			ExpectedWorkerID:         run.WorkerID,
			GlobalTimeoutSeconds:     globalTimeoutSeconds,
		})
		status = "queued"
		if errors.Is(err, pgx.ErrNoRows) {
			// The promote's budget guard (or a changed requirement) refused it. A spent budget
			// settles into budget_exhausted; a changed requirement matches 0 rows here too.
			_, err = q.SettleCredentialDisabledSpentBudget(ctx, store.SettleCredentialDisabledSpentBudgetParams{
				ID: run.ID, UserID: run.UserID,
				ExpectedOverrideMode:     run.CredentialOverrideMode,
				ExpectedOverrideSecretID: run.CredentialOverrideSecretID,
				ExpectedCodexSecretID:    run.CodexSecretID,
				ExpectedWorkerID:         run.WorkerID,
				GlobalTimeoutSeconds:     globalTimeoutSeconds,
			})
			status = "paused"
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return status, nil
}

// reassignCredentialDisabledRun is `uzi run set-token` on a run held on credential_disabled
// (PRD #1732 D2/D14): it writes the owner's new override and moves the run out of the hold in
// one transaction, in the promoter's lock order (the user's secret mutation lock, then the
// enrolled worker and run rows), so it and a concurrent promotion serialize and exactly one
// moves the run. A run with
// budget left and no pending pause is queued; one with a pending pause lands in that pause, and
// one whose budget is spent in budget_exhausted, as the promoter would settle it, with the new
// override written either way. It returns the status the run left the hold in, or
// ErrCredentialSwitchRaced (nothing written) when the run is no longer held.
//
// The new credential was validated before this transaction (validateCredentialOverride reads
// outside the lock), so it is checked again here, after the run row is locked and before any
// write (lockPinnedOverrideEnabled): a disable that committed while this call waited for the
// user lock is refused with ErrCredentialDisabled and nothing is written.
func (s *Service) reassignCredentialDisabledRun(ctx context.Context, userID, runID uuid.UUID, resolved *CredentialOverride) (string, error) {
	var status string
	err := s.withSecretMutation(ctx, userID, func(q secretMutationQueries) error {
		run, err := lockCredentialDisabledCheckpointRun(ctx, q, userID, runID, int32(s.p.RunTimeout.Seconds()))
		if err != nil {
			return err // pgx.ErrNoRows: gone
		}
		if run.Status != "paused" || !run.HoldReason.Valid || run.HoldReason.String != "credential_disabled" {
			return pgx.ErrNoRows // no longer this hold
		}
		if err := lockPinnedOverrideEnabled(ctx, q, userID, resolved, ErrCredentialOverrideSecretNotFound); err != nil {
			return err
		}
		mode, secretID := pgOverrideMode(resolved), pgOverrideSecretID(resolved)
		timeout := int32(s.p.RunTimeout.Seconds())
		if !run.PauseRequestedAt.Valid {
			_, err := q.ReassignCredentialDisabledRun(ctx, store.ReassignCredentialDisabledRunParams{
				ID: runID, UserID: userID, Mode: mode, SecretID: secretID, GlobalTimeoutSeconds: timeout,
			})
			if err == nil {
				status = "queued"
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// Held, locked, no pending pause: only the spent budget refused it. Settle below.
		}
		n, err := q.SetRunCredentialOverride(ctx, store.SetRunCredentialOverrideParams{
			Mode: mode, SecretID: secretID, ID: runID, UserID: userID,
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return pgx.ErrNoRows
		}
		run.CredentialOverrideMode, run.CredentialOverrideSecretID = mode, secretID
		// The settle always matches here, so status is never "": the row is locked and held,
		// its expected columns are the ones just read and written, a pending pause meets
		// SettleCredentialDisabledPause's guards, and a refused reassignment (no pending pause)
		// was refused only by the spent-budget guard, whose negation (over NOT NULL columns) is
		// SettleCredentialDisabledSpentBudget's.
		status, err = releaseCredentialDisabledHold(ctx, q, run, timeout)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrCredentialSwitchRaced
	}
	if errors.Is(err, ErrCredentialDisabled) || errors.Is(err, ErrCredentialOverrideSecretNotFound) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("reassign credential-disabled run: %w", err)
	}
	return status, nil
}

// credentialRequirementMet re-evaluates the credential the run's NEXT claim will need, from
// the locked run row, and reports whether it is available. It mirrors the claim ladder
// (claimSecretID / judgeChoice / harness-authoritative Codex) rather than the previous claim:
//
//   - a Codex run needs its frozen alias;
//   - judge and self_improve follow the owner's Judge binding (a pin needs that credential, the
//     default mode needs an enabled default, auto needs an enabled pooled token or default, the
//     #1140 fallback); chat always needs the enabled default (it is not bindable);
//   - otherwise a per-run override decides (pinned id, default, or auto), and a nulled pin or
//     no override inherits the binding of the worker the next claim will use.
//
// An ordinary auto lane (override or worker binding) is always promoted (PRD #1732 D2): it has
// no single disabled pin to wait for. ListAutoSelectCandidates never offers a disabled token,
// so the next claim either spends an enabled pooled token or, with none, holds the run in
// pool_wait (errAutoPoolEmpty). It cannot cycle park -> promote -> park.
//
// A default requirement with no default at all (the slot's last credential was disabled, D4)
// keeps a Judge/self-improve/chat run held (D2: it parks rather than fabricating a fallback)
// while the owner still holds (disabled) tokens, while an ordinary run is promoted so its next
// claim behaves as it does today for a user with no token (D15). An owner who has since deleted
// every token has nothing left to enable, so a held default-only run is promoted too and its
// next claim fails exactly as a token-less owner's always has.
//
// The next claimant follows ClaimRun's affinity: the kept worker_id pins a queued run to its
// worker while that worker is draining or heartbeat-fresh (holds_affinity, read against
// heartbeatCutoff), and falls open to any of the owner's workers otherwise. A worker that does
// not hold affinity is therefore not the requirement source, and the run is promoted so the
// actual claimant decides with its own binding (and parks again, on its own worker, if that
// binding is disabled too).
//
// A different default never satisfies an explicit pin. A requirement that can no longer be
// resolved (no recorded worker, a deleted credential) is promoted, so the next claim decides
// with its own checks instead of the run waiting forever on something that no longer exists.
func credentialRequirementMet(ctx context.Context, q *store.Queries, run store.LockCredentialDisabledRunForPromotionRow, heartbeatCutoff pgtype.Timestamptz) (bool, error) {
	// PRD #4320 module 5: a provider-bound run has no Anthropic credential requirement: its claim never
	// reads the owner's default, worker or judge binding, so none of them can ever satisfy (or be
	// promoted on) its hold. It is never promoted through this credential ladder; the one provider hold
	// with a promoter (provider_destination_not_allowed) is decided by providerHoldRefusal.
	if providerBoundRun(promotionRunBinding(run)) {
		return false, nil
	}
	if run.Harness == harnessCodex {
		if !run.CodexSecretID.Valid {
			return true, nil
		}
		return secretEnabledForPromotion(ctx, q, run.UserID, run.CodexSecretID)
	}
	if run.Kind == runkind.Chat {
		// Chat is not bindable and takes no override: it always spends the owner default.
		return defaultEnabledForPromotion(ctx, q, run.UserID, false)
	}
	if run.Kind == runkind.Judge || run.Kind == runkind.SelfImprove {
		b, err := q.LockUserJudgeBindingForShare(ctx, run.UserID)
		if err != nil {
			return false, fmt.Errorf("lock judge binding: %w", err)
		}
		switch {
		case b.JudgeAnthropicBindMode == BindModePinned && b.JudgeAnthropicSecretID.Valid:
			return secretEnabledForPromotion(ctx, q, run.UserID, b.JudgeAnthropicSecretID)
		case b.JudgeAnthropicBindMode == BindModeAuto:
			available, err := q.HasEnabledAnthropicForJudgeAuto(ctx, run.UserID)
			if err != nil || available {
				return available, err
			}
			return noAnthropicTokenAtAll(ctx, q, run.UserID)
		default:
			return defaultEnabledForPromotion(ctx, q, run.UserID, false)
		}
	}
	if run.CredentialOverrideMode.Valid {
		switch run.CredentialOverrideMode.String {
		case BindModePinned:
			if run.CredentialOverrideSecretID.Valid {
				return secretEnabledForPromotion(ctx, q, run.UserID, run.CredentialOverrideSecretID)
			}
			// A nulled pin inherits the worker binding (D1 of PRD #1247).
		case BindModeAuto:
			return true, nil // the next claim spends an enabled pooled token or holds in pool_wait
		case BindModeDefault:
			return defaultEnabledForPromotion(ctx, q, run.UserID, true)
		}
	}
	worker := run.WorkerID
	if !worker.Valid {
		return true, nil // no affinity: any of the owner's workers may claim it
	}
	b, err := q.LockWorkerBindingForShare(ctx, store.LockWorkerBindingForShareParams{
		ID: uuid.UUID(worker.Bytes), UserID: run.UserID, HeartbeatCutoff: heartbeatCutoff,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // the worker is gone: the run falls open to any worker
	}
	if err != nil {
		return false, fmt.Errorf("lock worker binding: %w", err)
	}
	if !b.HoldsAffinity {
		return true, nil // not the next claimant: the actual claimant's binding decides
	}
	switch {
	case b.AnthropicBindMode == BindModePinned && b.AnthropicSecretID.Valid:
		return secretEnabledForPromotion(ctx, q, run.UserID, b.AnthropicSecretID)
	case b.AnthropicBindMode == BindModeAuto:
		return true, nil // the next claim spends an enabled pooled token or holds in pool_wait
	default:
		return defaultEnabledForPromotion(ctx, q, run.UserID, true)
	}
}

// credentialsResetRequirementMet is the promoter's requirement for a credentials_reset hold (PRD
// #3989 M3): the harness resolver must find an enabled credential for the run's harness. It is
// deliberately NOT credentialRequirementMet, which treats an unresolvable requirement (a NULL
// binding, a deleted credential) as met: after a reset every binding is NULL, so that rule would
// promote every held run each pass and the next claim would park it again, burning claim slots.
// Run under the user's secret mutation lock like the other requirement reads, so credential
// creation, deletion and vault unlock serialize against this decision. A credential that vanishes
// after promotion is caught by the claim-time check, which parks the run again; promotion never
// causes a terminal failure.
func (s *Service) credentialsResetRequirementMet(ctx context.Context, q *store.Queries, run store.LockCredentialDisabledRunForPromotionRow) (bool, error) {
	harness := Harness(run.Harness)
	// PRD #4320: a provider-bound run does not depend on a vendor credential, and a held run's
	// requirement is its own lineage's, never the owner's CURRENT provider source: a bound run is
	// released (its claim re-validates the frozen binding), a vendor run is resolved vendor-only.
	if providerBoundRun(promotionRunBinding(run)) {
		return true, nil
	}
	_, err := s.resolveRunHarnessMode(ctx, run.UserID, &harness, q, true)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNoCredentialForHarness) || errors.Is(err, errCredentialUnavailable):
		return false, nil
	default:
		return false, fmt.Errorf("credentials_reset requirement: %w", err)
	}
}

func secretEnabledForPromotion(ctx context.Context, q *store.Queries, userID uuid.UUID, id pgtype.UUID) (bool, error) {
	enabled, err := q.LockSecretForPromotion(ctx, store.LockSecretForPromotionParams{ID: uuid.UUID(id.Bytes), UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // deleted: the next claim reports the missing credential itself
	}
	if err != nil {
		return false, fmt.Errorf("lock requirement credential: %w", err)
	}
	return enabled, nil
}

// defaultEnabledForPromotion reports whether a default requirement is met. emptySlotMet is the
// answer when the slot has no default at all: true for an ordinary run (its next claim fails
// as a token-less user's always has, D15), false for a Judge/self-improve run (it waits for a
// default, D2).
func defaultEnabledForPromotion(ctx context.Context, q *store.Queries, userID uuid.UUID, emptySlotMet bool) (bool, error) {
	row, err := q.LockDefaultAnthropicSecretForShare(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		if emptySlotMet {
			return true, nil
		}
		return noAnthropicTokenAtAll(ctx, q, userID)
	}
	if err != nil {
		return false, fmt.Errorf("lock default credential: %w", err)
	}
	return row.Enabled, nil
}

// noAnthropicTokenAtAll reports whether the owner holds no Anthropic token, disabled or not:
// a default-only lane held with nothing left to enable is released to its next claim, which
// fails as a token-less owner's run does. Read under the user's secret mutation lock, which
// token create, delete and enablement take.
func noAnthropicTokenAtAll(ctx context.Context, q *store.Queries, userID uuid.UUID) (bool, error) {
	has, err := q.UserHasAnthropicToken(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("anthropic token presence: %w", err)
	}
	return !has, nil
}

// secretMutationQueries is the statement surface of the requirement writers that share the
// promoter's lock order: the worker rebind, the Judge opt-in and rebind, the per-run
// reassignment of a held run, and the set-token override-plus-promote of a queued or parked run.
// Both the Store and a transaction-bound *store.Queries satisfy it.
type secretMutationQueries interface {
	GetRunByID(ctx context.Context, id uuid.UUID) (store.Run, error)
	GetUserSecretCiphertextByID(ctx context.Context, arg store.GetUserSecretCiphertextByIDParams) (store.GetUserSecretCiphertextByIDRow, error)
	SetWorkerAnthropicSecret(ctx context.Context, arg store.SetWorkerAnthropicSecretParams) (store.Worker, error)
	SetUserJudgeAnthropicBinding(ctx context.Context, arg store.SetUserJudgeAnthropicBindingParams) (store.User, error)
	SetUserJudgeEnabled(ctx context.Context, arg store.SetUserJudgeEnabledParams) (store.User, error)
	LockCredentialDisabledRunForPromotion(ctx context.Context, arg store.LockCredentialDisabledRunForPromotionParams) (store.LockCredentialDisabledRunForPromotionRow, error)
	SetRunCredentialOverride(ctx context.Context, arg store.SetRunCredentialOverrideParams) (int64, error)
	ReassignCredentialDisabledRun(ctx context.Context, arg store.ReassignCredentialDisabledRunParams) (store.ReassignCredentialDisabledRunRow, error)
	StampHeldCredentialSwitch(ctx context.Context, arg store.StampHeldCredentialSwitchParams) (int64, error)
	LockRunForCredentialSwitch(ctx context.Context, arg store.LockRunForCredentialSwitchParams) (store.LockRunForCredentialSwitchRow, error)
	PromoteLimitWaitRunNow(ctx context.Context, arg store.PromoteLimitWaitRunNowParams) (int64, error)
	PromotePoolWaitRun(ctx context.Context, arg store.PromotePoolWaitRunParams) (int64, error)
	PromoteRecoveryWaitRunNow(ctx context.Context, arg store.PromoteRecoveryWaitRunNowParams) (int64, error)
	ResetProviderParkStreakForOwner(ctx context.Context, arg store.ResetProviderParkStreakForOwnerParams) (int64, error)
	secretEnablementLocker
	credentialHoldReleaser
}

// secretEnablementLocker is the share-locked enablement read lockPinnedOverrideEnabled makes.
type secretEnablementLocker interface {
	LockSecretForPromotion(ctx context.Context, arg store.LockSecretForPromotionParams) (bool, error)
}

// lockPinnedOverrideEnabled is the in-transaction D5 check of a per-run pin (PRD #1732): it
// share-locks the pinned credential's row in the caller's transaction and refuses a disabled
// one with ErrCredentialDisabled, and a missing one with missing (nil lets it through). Its
// place in the lock order depends on the caller. set-token runs it under the user's secret
// mutation lock, after the run row write or lock (user lock, run, user_secrets FOR SHARE). Run
// creation (createRun, CreatePromptRun) takes no secret mutation lock and runs it BEFORE the
// INSERT, so there is no run row yet; there the fence is the share lock alone. Either way the
// share lock conflicts with the disable's row update, so a disable that committed first is seen
// here and refuses the write, and one that commits later waits for this transaction and meets a
// stored pin (D2). A non-pinned override passes.
func lockPinnedOverrideEnabled(ctx context.Context, q secretEnablementLocker, userID uuid.UUID, o *CredentialOverride, missing error) error {
	if o == nil || o.Mode != CredentialOverrideModePinned || o.SecretID == nil {
		return nil
	}
	enabled, err := q.LockSecretForPromotion(ctx, store.LockSecretForPromotionParams{ID: *o.SecretID, UserID: userID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return missing
	case err != nil:
		return fmt.Errorf("lock override credential: %w", err)
	case !enabled:
		return ErrCredentialDisabled
	}
	return nil
}

// withSecretMutation runs fn in one transaction whose first statement is the user's secret
// mutation lock (lock-order step 1), so a requirement write and a promotion decision for the
// same owner serialize. With no transaction beginner (fake-store unit tests) it runs fn on the
// Store directly: there is then no promoter either, so there is nothing to serialize against.
func (s *Service) withSecretMutation(ctx context.Context, userID uuid.UUID, fn func(q secretMutationQueries) error) error {
	if s.txBeginner == nil {
		return fn(s.q)
	}
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSecretMutation(ctx, tx, userID); err != nil {
		return err
	}
	if err := fn(store.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
