package workersvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var errCodexMintAmbiguous = errors.New("codex capability mint outcome ambiguous")
var errClaimRecoveryStale = errors.New("claim assembly recovery lost exact claim")
var errClaimRecoveryCustody = errors.New("claim assembly custody count mismatch")
var errClaimRecoveryNoTx = errors.New("final run claim check requires a transaction")

// finishRunClaimAttempts bounds the whole-transaction retry on 55P03 (lock_not_available)
// from the classifier's NOWAIT alias/account locks. A concurrent re-login or refresh holds
// those rows for one short transaction; without a retry a successful claim would strand
// in 'claimed' until SweepClaimedNeverStarted. Past the budget the claim returns the error
// with no payload and no mutation.
const finishRunClaimAttempts = 3

// finishRunClaimRetryDelay is the pause between those attempts. A var so a test can shrink it.
var finishRunClaimRetryDelay = 75 * time.Millisecond

// A baseline failure is recoverable only after an explicit successful rollback.
// Commit errors never receive this marker, even if a subsequent read finds no row.
type codexBaselineRolledBack struct {
	cause error
	epoch int64
	hash  []byte
}

func (e *codexBaselineRolledBack) Error() string { return e.cause.Error() }
func (e *codexBaselineRolledBack) Unwrap() error { return e.cause }

type codexMintedClaimError struct {
	cause error
	epoch int64
	hash  []byte
}

func (e *codexMintedClaimError) Error() string { return e.cause.Error() }
func (e *codexMintedClaimError) Unwrap() error { return e.cause }

type claimRecoveryIdentity struct {
	workerID           uuid.UUID
	workerRegistration pgtype.Text
	recoveryCapable    bool
	// freshID is the claimed fresh resume transfer this claim took (issue #4628); uuid.Nil for every
	// other claim. While it is set, no assembly arm may write the run: each refuses the transfer.
	freshID uuid.UUID
}

// claimFinishQueries is the statement surface of finishRunClaim's exact-claim transaction.
// *store.Queries bound to the pgx transaction satisfies it.
type claimFinishQueries interface {
	RecordCodexCredentialEpoch(context.Context, store.RecordCodexCredentialEpochParams) error
	GetRunOwnedByWorkerForUpdate(ctx context.Context, arg store.GetRunOwnedByWorkerForUpdateParams) (store.Run, error)
	LockCodexAliasForShareNowait(ctx context.Context, arg store.LockCodexAliasForShareNowaitParams) (store.LockCodexAliasForShareNowaitRow, error)
	LockCodexAccountForShareNowait(ctx context.Context, arg store.LockCodexAccountForShareNowaitParams) (uuid.UUID, error)
	GetRunCodexAuthContext(ctx context.Context, id uuid.UUID) (store.GetRunCodexAuthContextRow, error)
	LockOpenCustodyHoldsForRunWorkerGeneration(ctx context.Context, arg store.LockOpenCustodyHoldsForRunWorkerGenerationParams) ([]uuid.UUID, error)
	ReleaseClaimCustodyNoAdoptedSource(ctx context.Context, arg store.ReleaseClaimCustodyNoAdoptedSourceParams) (int64, error)
	ParkRunCodexAccountUnavailable(ctx context.Context, arg store.ParkRunCodexAccountUnavailableParams) (store.Run, error)
	LockSecretEnablementForShareNowait(ctx context.Context, arg store.LockSecretEnablementForShareNowaitParams) (bool, error)
	ParkCredentialDisabledRun(ctx context.Context, arg store.ParkCredentialDisabledRunParams) (int64, error)
	ParkRunOverrideUnavailableRun(ctx context.Context, arg store.ParkRunOverrideUnavailableRunParams) (int64, error)
	InsertRunOverrideUnavailableMessage(ctx context.Context, arg store.InsertRunOverrideUnavailableMessageParams) (int32, error)
	GetUserCredentialsResetAt(ctx context.Context, id uuid.UUID) (pgtype.Timestamptz, error)
	LockUserVaultStateForKeyShareNowait(ctx context.Context, userID uuid.UUID) (store.LockUserVaultStateForKeyShareNowaitRow, error)
	ListRunEnvEffectiveKeysForRun(ctx context.Context, runID uuid.UUID) ([]store.ListRunEnvEffectiveKeysForRunRow, error)
	ListRunEnvRedactKeysForRun(ctx context.Context, runID uuid.UUID) ([]store.ListRunEnvRedactKeysForRunRow, error)
	UpsertRunEnvReceipt(ctx context.Context, arg store.UpsertRunEnvReceiptParams) error
	ParkRunEnvHistoryUnavailableRun(ctx context.Context, arg store.ParkRunEnvHistoryUnavailableRunParams) (int64, error)
	RequeueClaimAssemblyExact(ctx context.Context, arg store.RequeueClaimAssemblyExactParams) (int64, error)
	FailClaimAssemblyExact(ctx context.Context, arg store.FailClaimAssemblyExactParams) (int64, error)
}

// claimFinishTx is one open exact-claim transaction: its statements plus commit/rollback.
type claimFinishTx interface {
	claimFinishQueries
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// claimFinishBeginner is an optional Store surface (the codexStore idiom): an in-memory
// transactional fake-store implements it so unit tests drive the same fenced outcome logic.
// The production *store.Queries does not; production opens the transaction on txBeginner.
type claimFinishBeginner interface {
	BeginClaimFinish(ctx context.Context) (claimFinishTx, error)
}

// pgxClaimFinishTx binds the generated queries to one pgx transaction.
type pgxClaimFinishTx struct {
	*store.Queries
	tx pgx.Tx
}

func (t pgxClaimFinishTx) Commit(ctx context.Context) error   { return t.tx.Commit(ctx) }
func (t pgxClaimFinishTx) Rollback(ctx context.Context) error { return t.tx.Rollback(ctx) }

// beginClaimFinish opens the exact-claim transaction. With neither a pgx transaction source
// nor a transactional store there is no fenced writer, so it refuses rather than falling back.
func (s *Service) beginClaimFinish(ctx context.Context) (claimFinishTx, error) {
	if s.txBeginner != nil {
		tx, err := s.beginReadCommitted(ctx)
		if err != nil {
			return nil, err
		}
		return pgxClaimFinishTx{Queries: store.New(tx), tx: tx}, nil
	}
	if b, ok := s.q.(claimFinishBeginner); ok {
		return b.BeginClaimFinish(ctx)
	}
	return nil, errClaimRecoveryNoTx
}

// claimTestHooks are the LiveDB race seams Service.claimHooks carries (nil in production).
type claimTestHooks struct {
	// beforeAssembly runs after ClaimRun commits, before assembleClaim.
	beforeAssembly func(ctx context.Context, run store.Run)
	// afterMint runs once codexClaimSecrets' capability mint has persisted.
	afterMint func(ctx context.Context, run store.Run)
	// afterAssembly runs with assembleClaim's result, before finishRunClaim.
	afterAssembly func(ctx context.Context, run store.Run, payload *ClaimPayload, err error)
	// afterRunEnvLock runs inside finishRunClaimTx once the owner's users row is held FOR KEY SHARE
	// (PRD #4416), before the recompute: the seam that proves a writer waits behind the finish.
	afterRunEnvLock func(ctx context.Context, run store.Run)
	// afterChatAssembly runs after a successful assembleChatClaim, before finishChatClaim.
	afterChatAssembly func(ctx context.Context, run store.Run)
	// beforeFinishCommit runs inside finishRunClaimTx after the settlement's write (or, on a delivery, the
	// last read and write) and before its commit; a returned error aborts the transaction, the seam that
	// proves a failure there leaves only the step-1 claimed row.
	beforeFinishCommit func(ctx context.Context) error
	// beforeReleaseCommit runs inside releaseContendedEvalClaim after its write and before its commit
	// (issue #4900); a returned error aborts the transaction, the seam that proves a failure there leaves the
	// claimed row at the claim's generation.
	beforeReleaseCommit func(ctx context.Context) error
	// beforeClaimParkCommit runs after the claim-time forge park's writes, before its commit (issue #4689).
	beforeClaimParkCommit func(context.Context) error
	// commitAckLost makes the claim-time forge park return an error AFTER a successful commit,
	// simulating a lost acknowledgement.
	commitAckLost bool
	// intentRead runs just before the claim-time forge park reads the publication intent.
	intentRead func() error
	// sideRowWrite runs between the claim-time forge park's run update and its side-row update, on the
	// same transaction.
	sideRowWrite func(ctx context.Context, q *store.Queries) error
}

// beforeFinishCommit runs the test-only claimHooks.beforeFinishCommit seam (nil in production).
func (s *Service) beforeFinishCommit(ctx context.Context) error {
	if h := s.claimHooks; h != nil && h.beforeFinishCommit != nil {
		return h.beforeFinishCommit(ctx)
	}
	return nil
}

// This matches the kind and capability half of ClaimRun's hold CTE, using the boolean passed
// to that claim. Callers holding the run use runClaimOpenedCustody, which adds the egress clause.
func claimOpenedCustody(kind string, recoveryCapable bool) bool {
	if !recoveryCapable {
		return false
	}
	switch kind {
	case runkind.Issue, runkind.CIFix, runkind.SelfImprove, runkind.Prompt, runkind.Task, runkind.MRRework:
		return true
	default:
		return false
	}
}

// runClaimOpenedCustody is claimOpenedCustody for a concrete claimed run. It mirrors the whole
// hold CTE, including its PRD #1906 M5 clause: a profile-bound run (egress_profile_id set)
// publishes no code and never opens a hold, whatever the claiming worker advertises.
func runClaimOpenedCustody(run store.Run, recoveryCapable bool) bool {
	return !run.EgressProfileID.Valid && claimOpenedCustody(run.Kind, recoveryCapable)
}

// assembleAndFinishRunClaim is the run lane's single post-ClaimRun tail, shared by both
// Claim return paths so each outcome goes through the same exact-claim transaction.
func (s *Service) assembleAndFinishRunClaim(ctx context.Context, wkr store.Worker, run store.Run, recoveryCapable bool) (*ClaimPayload, error) {
	return s.assembleAndFinishRunClaimRef(ctx, wkr, run, recoveryCapable, nil, nil)
}

// assembleAndFinishRunClaimRef is assembleAndFinishRunClaim carrying the memory-park reference
// claimRunInTx built inside the claim transaction (issue #3639); nil attaches nothing. fresh is the
// claimed transfer row of a fresh claim (issue #4628), nil for every other claim: it adds the claim
// payload's fresh_resume object and turns every assembly refusal in finishRunClaimTx into a refusal of
// that transfer.
func (s *Service) assembleAndFinishRunClaimRef(ctx context.Context, wkr store.Worker, run store.Run, recoveryCapable bool, ref *MemoryParkReference, fresh *store.RunFreshResume) (*ClaimPayload, error) {
	if run.Kind == runkind.EvalGrade {
		return s.assembleGradeClaim(ctx, wkr, run)
	}
	if h := s.claimHooks; h != nil && h.beforeAssembly != nil {
		h.beforeAssembly(ctx, run)
	}
	payload, err := s.assembleClaim(ctx, wkr, run)
	if payload != nil {
		payload.MemoryParkReference = ref
		payload.FreshResume = freshResumePayload(fresh)
	}
	if h := s.claimHooks; h != nil && h.afterAssembly != nil {
		h.afterAssembly(ctx, run, payload, err)
	}
	identity := claimRecoveryIdentity{workerID: wkr.ID, workerRegistration: wkr.SnapshotRegisterNonce, recoveryCapable: recoveryCapable}
	if fresh != nil {
		identity.freshID = fresh.ID
	}
	return s.finishRunClaim(ctx, run, payload, err, identity)
}

// finishRunClaim checks even successful payloads against the exact mint and current
// authority. A failed assembly and a late authority refusal share one transaction, and
// no run-lane outcome reaches an unfenced writer: without a transaction it refuses.
func (s *Service) finishRunClaim(ctx context.Context, run store.Run, payload *ClaimPayload, assemblyErr error, identity claimRecoveryIdentity) (*ClaimPayload, error) {
	if errors.Is(assemblyErr, errCodexMintAmbiguous) || isTransientClaimDBError(assemblyErr) {
		return nil, assemblyErr // the write may have landed; no mutation is safe
	}
	if errors.Is(assemblyErr, errRunVanished) {
		return nil, nil
	}
	assemblyErr = claudeCheckerClaimError(run, assemblyErr)
	// errReserveHeld (PRD #3522 M3) is transient like errVaultLocked: the run returns to queued with
	// the visible reserve reason. It is deliberately NOT mapped by claudeCheckerClaimError, so a held
	// Claude checker stays queued and expires through its own cc.deadline_at path.
	transient := errors.Is(assemblyErr, store.ErrVaultSealStale) || errors.Is(assemblyErr, errVaultLocked) || errors.Is(assemblyErr, errAutoPoolEmpty) ||
		errors.Is(assemblyErr, errCustomModelCapabilityMissing) || errors.Is(assemblyErr, errPhaseModelsCapabilityMissing) || errors.Is(assemblyErr, errCrossCheckPinsCapabilityMissing) ||
		errors.Is(assemblyErr, errReserveHeld) ||
		errors.Is(assemblyErr, errRunEnvCapabilityMissing) || errors.Is(assemblyErr, errRunEnvStale) ||
		// Issue #5115 D5: a per-model effort on a worker without provider_model_effort_v1 returns the run to
		// queued for a capable worker, like the run-environment capability above.
		errors.Is(assemblyErr, errProviderEffortCapabilityMissing)
	// errCredentialDisabled is its own non-terminal classification (PRD #1732 D14): neither
	// transient nor terminal, so it must pass this early return to reach the fenced park. So is
	// errRunOverrideUnavailable (PRD #3250), which parks on its own hold.
	// PRD #4320 module 5: a provider claim refusal (revoked binding) is its own non-terminal
	// classification, like errCredentialDisabled: it parks the run for the owner
	// (except a provider judge, which finishRunClaimTx fails terminally, PRD #4322 D-G).
	_, providerRefused := isProviderClaimRefusal(assemblyErr)
	if run.Kind != runkind.EvalTrial && assemblyErr != nil && !transient && !claimAssemblyTerminal(assemblyErr) &&
		!errors.Is(assemblyErr, errCredentialDisabled) && !errors.Is(assemblyErr, errRunOverrideUnavailable) && !providerRefused &&
		!errors.Is(assemblyErr, errRunEnvHistoryUnavailable) {
		return nil, assemblyErr
	}
	for attempt := 1; ; attempt++ {
		out, settled, err := s.finishRunClaimTx(ctx, run, payload, assemblyErr, transient, identity)
		if err == nil {
			switch settled {
			case "failed":
				s.notify(run.ID, "failed")
			case "paused":
				// PRD #1732 D14: the claimed -> paused/credential_disabled park is a visible
				// transition (clients render the hold reason), published like the promoter's
				// paused -> queued.
				s.publishSwept(run.ID, "paused")
			case freshRefusedSettle:
				// Issue #4628: an assembly arm refused the fresh transfer and the run is back at its
				// held recovery_wait. That restored state is the only transition to publish; the run
				// neither failed nor paused, so neither of those goes out.
				s.publishSwept(run.ID, "recovery_wait")
			case claimForgeParkSettle:
				// Issue #4689: the claim-time forge park committed; recovery_wait is the only
				// transition to publish (no failed notify).
				s.publishSwept(run.ID, "recovery_wait")
			}
			return out, nil
		}
		var baseline *codexBaselineRolledBack
		if errors.As(err, &baseline) {
			// One fresh settlement transaction, fenced by the original exact mint.
			// A moved identity is idle; failure here is returned without further retries.
			cause := &codexMintedClaimError{
				cause: fmt.Errorf("%w: codex baseline recording failed", errCredentialUnavailable),
				epoch: baseline.epoch, hash: baseline.hash,
			}
			_, status, settleErr := s.finishRunClaimTx(ctx, run, nil, cause, false, identity)
			if settleErr != nil {
				return nil, errors.Join(err, settleErr)
			}
			switch status {
			case "failed":
				s.notify(run.ID, "failed")
			case freshRefusedSettle:
				s.publishSwept(run.ID, "recovery_wait")
			}
			return nil, err
		}
		if errors.Is(err, errClaimRecoveryNoTx) && assemblyErr != nil {
			return nil, fmt.Errorf("%w: %w", err, assemblyErr)
		}
		if !isLockNotAvailable(err) {
			return nil, err
		}
		if attempt >= finishRunClaimAttempts {
			if releasesContendedEvalClaim(run.Kind, err) {
				// Issue #4900: a held definition row must neither fail the trial nor strand it claimed
				// (ClaimRun admits an eval trial at generation 0 only); give the claim back for a reclaim.
				return s.releaseContendedEvalClaim(ctx, run, payload, assemblyErr, identity, err)
			}
			return nil, err
		}
		timer := time.NewTimer(finishRunClaimRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			// The caller gave up: report that, not the 55P03 a later attempt might have cleared.
			return nil, fmt.Errorf("finish run claim retry: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// releasesContendedEvalClaim is the whole trigger of releaseContendedEvalClaim: an eval trial whose last
// finish attempt ended on the operator definition fence's 55P03. Every other 55P03 source keeps returning
// the error with the claim in place.
func releasesContendedEvalClaim(kind string, err error) bool {
	return kind == runkind.EvalTrial && isLockNotAvailable(err) && errors.Is(err, errEvalDefinitionContended)
}

// evalClaimReleaseTimeout bounds the single, unretried release of releaseContendedEvalClaim.
const evalClaimReleaseTimeout = 5 * time.Second

// releaseContendedEvalClaim gives an undelivered eval trial claim back to the queue after finishRunClaim spent
// its attempts on the operator definition fence (issue #4900). It runs once, with no retry, on a context
// that survives the caller's cancellation. The run returns to queued at the same claim generation with its
// worker kept and the claim unreleased; the reclaim takes the next generation (which only an
// eval_trial_reclaim_v1 worker is offered). ClaimRun's affinity clause pins the queued run to that worker
// while it is live; another reclaim-capable worker can take it only once that worker's row is gone, it is
// stale and not draining, or the affinity ceiling passes. The trial row and its wall deadline are untouched.
// Every fence miss is an idle (nil, nil): another writer already moved the claim. An error before the commit
// leaves the claimed row exactly as it was; the original contention error is returned joined with it, and a
// failed COMMIT is never retried.
func (s *Service) releaseContendedEvalClaim(ctx context.Context, run store.Run, payload *ClaimPayload, assemblyErr error, identity claimRecoveryIdentity, contention error) (*ClaimPayload, error) {
	if s.txBeginner == nil {
		return nil, contention
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evalClaimReleaseTimeout)
	defer cancel()
	released, err := s.releaseContendedEvalClaimTx(ctx, run, payload, assemblyErr, identity)
	if err != nil {
		return nil, errors.Join(contention, err)
	}
	if released {
		s.publishSwept(run.ID, "queued")
	}
	return nil, nil
}

func (s *Service) releaseContendedEvalClaimTx(ctx context.Context, run store.Run, payload *ClaimPayload, assemblyErr error, identity claimRecoveryIdentity) (bool, error) {
	epoch, hash, err := claimMintIdentity(run, payload, assemblyErr)
	if err != nil {
		return false, err
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	// Worker, then the eval trial's owner, eval, usage and run locks, then the opt-in: the order the finisher
	// takes. model_providers is never touched here, so a held definition cannot block the release.
	worker, err := q.GetWorkerForUpdate(ctx, identity.workerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	l, err := lockEvalTrial(ctx, q, worker, run.ID)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrRunNotOwned) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !l.active() || l.run.Status != "claimed" || l.run.FirstStartedAt.Valid ||
		l.run.ClaimGeneration != run.ClaimGeneration || l.run.WorkerID != pgconv.UUID(identity.workerID) ||
		l.run.CodexClaimEpoch != epoch || !bytes.Equal(l.run.CodexCapHash, hash) ||
		!slices.Contains(worker.ProtocolCapabilities, capability.EvalTrialReclaimV1) {
		slog.Info("eval trial claim release skipped: claim no longer matches the exact undelivered claim", "run", run.ID,
			"generation", run.ClaimGeneration)
		return false, nil
	}
	if err := optInRunFences(ctx, q, identity.workerID, true); err != nil {
		return false, err
	}
	n, err := q.ReleaseUndeliveredEvalTrialClaim(ctx, store.ReleaseUndeliveredEvalTrialClaimParams{
		ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		ExpectedEpoch: epoch,
	})
	if err != nil {
		return false, err
	}
	if n != 1 {
		slog.Info("eval trial claim release fenced out: another writer moved the claim", "run", run.ID,
			"generation", run.ClaimGeneration)
		return false, nil
	}
	if h := s.claimHooks; h != nil && h.beforeReleaseCommit != nil {
		if err := h.beforeReleaseCommit(ctx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// claimMintIdentity is the Codex capability identity a claim's settlement is fenced to. The claim snapshot is
// the no-mint identity. A successful mint, including one followed by an assembly error, carries its actual
// persisted identity.
func claimMintIdentity(run store.Run, payload *ClaimPayload, assemblyErr error) (int64, []byte, error) {
	epoch, hash := run.CodexClaimEpoch, run.CodexCapHash
	var minted *codexMintedClaimError
	if errors.As(assemblyErr, &minted) {
		epoch, hash = minted.epoch, minted.hash
	} else if assemblyErr == nil && payload != nil && payload.Secrets.Codex != nil {
		var secret string
		var ok bool
		epoch, secret, ok = parseCodexCapability(payload.Secrets.Codex.Capability)
		if !ok {
			return 0, nil, errors.New("invalid minted claim capability")
		}
		hash = hashCodexCapability(secret)
	}
	return epoch, hash, nil
}

// isClaudeCheckerChild reports a Claude cross-check child, the one run
// shape whose claim-time credential failure decides its check instead of waiting or parking.
func isClaudeCheckerChild(run store.Run) bool {
	return run.Kind == runkind.CrossCheck && run.Harness == harnessClaude
}

// isProviderCheckerChild reports a provider-bound cross-check child (PRD #4574 M2). Like a Claude
// checker it decides its check at claim time instead of parking on a binding that may never recover.
func isProviderCheckerChild(run store.Run) bool {
	return run.Kind == runkind.CrossCheck && providerBoundRun(run)
}

// claudeCheckerClaimError maps a checker child's (Claude or provider-bound) assembly-time
// credential failure to the bare errCheckerPinUnavailable sentinel (PRD #2460, acceptance 4), so the
// lead-first path decides failed/checker_unavailable instead of the child waiting on a
// credential that may never come. errAutoPoolEmpty counts: it means "nothing pooled to
// spend", and the auto lane never spends the owner's non-pooled default (secretchoice.go
// autoChoice), so waiting for a check that has a deadline serves nothing. A provider checker
// child also maps a providerClaimRefusal (revoked or rotated binding), which would otherwise park
// it; errProviderLaneClaimRefused already wraps errCredentialUnavailable. errVaultLocked
// is NOT mapped: a locked vault is transient and a later claim may succeed. The sentinel
// carries no credential detail. The finalizer selects the stage-specific failure
// reason; the sentinel retains its legacy plan text. Other run shapes return err unchanged.
func claudeCheckerClaimError(run store.Run, err error) error {
	if err == nil || (!isClaudeCheckerChild(run) && !isProviderCheckerChild(run)) || errors.Is(err, errVaultLocked) || errors.Is(err, store.ErrVaultSealStale) {
		return err
	}
	if errors.Is(err, errCredentialUnavailable) || errors.Is(err, errCredentialDisabled) || errors.Is(err, errAutoPoolEmpty) {
		return errCheckerPinUnavailable
	}
	if _, ok := isProviderClaimRefusal(err); ok && isProviderCheckerChild(run) {
		return errCheckerPinUnavailable
	}
	return err
}

// finishRunClaimTx is one attempt of finishRunClaim's transaction. It returns the payload to
// deliver (nil for idle) and the status it committed that the caller must publish ("failed"
// for a terminal failure, "paused" for the credential_disabled park, "" otherwise), or an
// error. A commit error can be ambiguous and must never trigger settlement.
func (s *Service) finishRunClaimTx(ctx context.Context, run store.Run, payload *ClaimPayload, assemblyErr error, transient bool, identity claimRecoveryIdentity) (*ClaimPayload, string, error) {
	q, err := s.beginClaimFinish(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = q.Rollback(ctx) }()
	// Issue #5115 D5/R1, the effort-gated final-delivery fence. effortBearing is decided in memory from the
	// payload about to be delivered: a revision is immutable and lockedProviderRefusal proves the binding is
	// the locked run's frozen revision, so the payload's map is exactly what the worker would receive. Only an
	// effort-bearing delivery reads the claimant's capabilities, under a worker-row lock taken EARLY (owner,
	// then worker, then run, the order optInRunFences documents) and acted on LATE, after
	// lockedProviderRefusal. An effort-less claim takes no new statement. workerCaps is valid only when
	// haveWorkerCaps: the eval trial's and the enrolled/checkpoint run's FOR UPDATE row is reused, any other
	// effort-bearing claim takes LockWorkerForShareNoWait below.
	effortBearing := assemblyErr == nil && payload != nil && bindingNeedsProviderEffort(payload.Secrets.Provider)
	var workerCaps []string
	haveWorkerCaps := false
	var evalClaim lockedEvalTrial
	if run.Kind == runkind.EvalTrial {
		live, ok := q.(pgxClaimFinishTx)
		if !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		// Secret mutators take the owner lock before worker and run rows.
		if !providerBoundRun(run) {
			if err := store.LockSecretMutationShared(ctx, live.tx, run.UserID); err != nil {
				return nil, "", err
			}
		}
		worker, err := live.GetWorkerForUpdate(ctx, identity.workerID)
		if err != nil {
			return nil, "", err
		}
		workerCaps, haveWorkerCaps = worker.ProtocolCapabilities, true
		evalClaim, err = lockEvalTrial(ctx, live.Queries, worker, run.ID)
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrRunNotOwned) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		if !evalClaim.active() || evalClaim.run.Status != "claimed" ||
			(requiresOrganizationEvalOutputGuard(evalClaim.run) && worker.SnapshotRegisterNonce != identity.workerRegistration) {
			return nil, "", nil
		}
	}
	if len(run.CheckpointCoordinates) > 0 {
		live, ok := q.(pgxClaimFinishTx)
		if !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		fenced, lockedWorker, err := optInRunFencesRow(ctx, live, identity.workerID, false)
		if err != nil {
			return nil, "", err
		}
		if lockedWorker {
			workerCaps, haveWorkerCaps = fenced.ProtocolCapabilities, true
		}
	} else if live, ok := q.(pgxClaimFinishTx); ok {
		// A publication-enrolled run locks its worker before the run row, like a checkpoint run;
		// any other run needs only the opt-in. No re-check after the run lock: this runs inside a
		// claim of a run that is claimed, not running, and enrollment (RegisterPublicationIntent)
		// requires status running at the live generation, so an enrollment cannot appear between
		// this read and the run lock.
		enrolled, err := publicationEnrolled(ctx, live.Queries, run.ID)
		if err != nil {
			return nil, "", err
		}
		fenced, lockedWorker, err := optInRunFencesRow(ctx, live, identity.workerID, !enrolled)
		if err != nil {
			return nil, "", err
		}
		if lockedWorker {
			workerCaps, haveWorkerCaps = fenced.ProtocolCapabilities, true
		}
	}
	if effortBearing && !haveWorkerCaps {
		// No worker-row lock is held yet: take the capability read FOR SHARE NOWAIT, before the checker-lead
		// lock, the fresh predecessor's lock and the run row, so the order stays owner, worker, run. FOR SHARE
		// conflicts with RegisterWorker's UPDATE of protocol_capabilities, so a registration change cannot slip
		// between this read and the commit; 55P03 rolls back into finishRunClaim's bounded retry.
		live, ok := q.(pgxClaimFinishTx)
		if !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		caps, err := live.LockWorkerForShareNoWait(ctx, identity.workerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", nil // the worker is gone: idle, nothing delivered
		}
		if err != nil {
			return nil, "", err
		}
		workerCaps, haveWorkerCaps = caps, true
	}
	// Intrinsic pin failures and every Claude checker claim enter lead-first: the
	// locked credential re-check may decide the check. The persisted stage selects
	// the verdict lock and settlement before the child row is locked.
	var checkerLead store.Run
	var checkerStage string
	var checkerQueries *store.Queries
	if run.Kind == runkind.CrossCheck && (errors.Is(assemblyErr, errCheckerPinUnavailable) || isClaudeCheckerChild(run) || isProviderCheckerChild(run)) {
		live, ok := q.(pgxClaimFinishTx)
		if !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		checkerQueries = live.Queries
		persisted, readErr := checkerQueries.GetCrossCheckByChild(ctx, pgconv.UUID(run.ID))
		if errors.Is(readErr, pgx.ErrNoRows) {
			return nil, "", nil
		}
		if readErr != nil {
			return nil, "", readErr
		}
		checkerStage = persisted.Stage
		switch checkerStage {
		case "code":
			checkerLead, err = checkerQueries.LockCodeCrossCheckLeadForVerdict(ctx, store.LockCodeCrossCheckLeadForVerdictParams{
				ChildID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration})
		case "plan":
			checkerLead, err = checkerQueries.LockPlanCrossCheckLeadForVerdict(ctx, store.LockPlanCrossCheckLeadForVerdictParams{
				ChildID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration})
		default:
			return nil, "", ErrCrossCheckRefused
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		if checkerLead.UserID != run.UserID {
			return nil, "", nil
		}
	}
	if identity.freshID != uuid.Nil {
		// Issue #4628: a fresh claim's refusal restores the run's pre-claim tuple, which needs the
		// predecessor worker (W1) locked before the run row. NOWAIT, because this transaction may already
		// hold W2's worker row FOR UPDATE (optInRunFences takes it only for a checkpoint-coordinate or
		// publication-enrolled run; any other run holds no worker lock here): a held conflicting lock is
		// 55P03, which finishRunClaim's bounded retry handles like the alias and account locks.
		live, ok := q.(pgxClaimFinishTx)
		if !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		if err := lockFreshSavedWorkerNoWait(ctx, live.Queries, identity.freshID); err != nil {
			return nil, "", err
		}
	}
	locked, err := q.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{
		ID: run.ID, WorkerID: pgconv.UUID(identity.workerID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", nil
		}
		return nil, "", err
	}
	if locked.Status != "claimed" || locked.ClaimGeneration != run.ClaimGeneration ||
		locked.WorkerID != pgconv.UUID(identity.workerID) {
		return nil, "", nil // another transition won; idle with no mutation
	}

	epoch, hash, err := claimMintIdentity(run, payload, assemblyErr)
	if err != nil {
		return nil, "", err
	}
	if locked.CodexClaimEpoch != epoch || !bytes.Equal(locked.CodexCapHash, hash) {
		return nil, "", nil // superseded mint; never settle a newer claim's custody
	}
	if locked.Kind != runkind.EvalTrial && payload != nil && !validOrganizationEvalClaim(locked, payload) {
		return nil, "", errCredentialUnavailable
	}
	if run.Kind == runkind.EvalTrial {
		live := q.(pgxClaimFinishTx)
		expired, err := evalTrialExpired(ctx, live.tx, evalClaim.trial)
		if err != nil {
			return nil, "", err
		}
		if expired {
			return s.finishEvalClaimRefusal(ctx, live, evalClaim, evalWallExceeded, "agent_failure")
		}
		if payload != nil && (!validOrganizationEvalClaim(locked, payload) ||
			(requiresOrganizationEvalOutputGuard(locked) &&
				!workerSupportsRunProvider(evalClaim.worker, locked, locked.EgressProfileID.Valid))) {
			return s.invalidateEvalClaim(ctx, live, evalClaim, EvalConfigurationInvalidated, "credential_unavailable")
		}
		frozen, _, err := evalSettingsForClaim(ctx, live.Queries, locked)
		if errors.Is(err, ErrEvalConfigurationInvalidated) || errors.Is(assemblyErr, ErrEvalConfigurationInvalidated) ||
			(err == nil && payload != nil && !reflect.DeepEqual(frozen, payload.evalSettings)) {
			return s.invalidateEvalClaim(ctx, live, evalClaim, EvalConfigurationInvalidated, "provisioning_failed")
		}
		if err != nil {
			return nil, "", err
		}
		if !providerBoundRun(run) {
			err := checkEvalVendorClaim(ctx, live.Queries, locked)
			if errors.Is(err, errEvalVendorBindingStale) {
				return s.invalidateEvalClaim(ctx, live, evalClaim, err.Error(), "credential_unavailable")
			}
			if err != nil {
				return nil, "", err
			}
		} else if err := checkEvalProviderClaim(ctx, live.Queries, locked); err != nil {
			if errors.Is(err, ErrEvalConfigurationInvalidated) {
				return s.invalidateEvalClaim(ctx, live, evalClaim, EvalConfigurationInvalidated, "credential_unavailable")
			}
			return nil, "", err
		}

	}

	// Issue #4689: a transient forge guardrail block of an already-released claim has nothing to
	// settle (the sweeper or a report already ended this claim). Idle before any write, where the
	// terminal arm would have failed to match and rolled back.
	var forgeTransient guardrailForgeTransientError
	forgeSentinel := errors.As(assemblyErr, &forgeTransient)
	if forgeSentinel && locked.ClaimReleasedAt.Valid {
		return nil, "", nil
	}

	// A lead-lane claim whose assembly carries a run-environment snapshot takes the owner's
	// users-row lock immediately before the recompute below (see checkRunEnv's lock).
	runEnvLocked := assemblyErr == nil && payload != nil && payload.runEnv != nil
	// A cross-check child that carries the lead's redact versions takes the same lock and compares
	// the epoch they were opened at; it has no key snapshot and records no receipts.
	redactFenced := assemblyErr == nil && payload != nil && payload.runEnv == nil && payload.redactEpochSet

	holdClass := false
	var authorityErr error
	if run.Harness == harnessCodex && !providerBoundRun(locked) {
		holdClass, authorityErr, err = classifyLockedCodexClaim(ctx, q, locked)
		if err != nil {
			return nil, "", err
		}
		// A no-payload quarantine discovered during assembly still parks when
		// recovery completes before this lock, provided current authority is valid.
		if assemblyErr != nil && payload == nil && authorityErr == nil &&
			(errors.Is(assemblyErr, ErrCodexAccountQuarantined) ||
				errors.Is(assemblyErr, ErrCodexMaterialRevisionStale)) {
			holdClass = true
		}
	}
	// PRD #1732 D14: the credential this claim resolved is disabled. Either assembly said so,
	// or the in-transaction re-check below sees a disable that committed after the credential
	// was opened but before this decision. Checked AFTER the exact-claim and Codex
	// capability-identity checks above, so a stale claim is idle before it is classified.
	credDisabled := errors.Is(assemblyErr, errCredentialDisabled)
	if !credDisabled && assemblyErr == nil && payload != nil {
		if credDisabled, err = claimCredentialDisabled(ctx, q, locked, payload); err != nil {
			return nil, "", err
		}
	}
	// PRD #4320 module 5 (D9): a PROVIDER-BOUND run's claim is re-checked here, under the run lock held
	// above, against the frozen binding, dispatched on the frozen key mode (lockedProviderRefusal). A
	// per-user-key run locks its key row FOR SHARE NOWAIT (55P03 rolls back for finishRunClaim's bounded
	// retry, a missing row is stale) and its frozen URL must still be on the operator allowlist. An
	// organization-funded (operator_key) run takes the definition row FOR SHARE NOWAIT instead, then the
	// revision FOR KEY SHARE NOWAIT, and re-reads the custody row, the grant and the destination
	// (lockedOperatorRefusal); it never touches the per-user-key tables. A refusal (from assembly, or
	// found now) delivers nothing and parks the run
	// `paused` with hold_reason = the literal (a provider JUDGE is the exception: PRD #4322 D-G fails it
	// terminally, credential_unavailable, below); it never falls back to a vendor credential. Revocation
	// applies at this claim only: a claim already delivered is never re-checked.
	providerRefusal, _ := isProviderClaimRefusal(assemblyErr)
	// PRD #4540 R9 (no bypass): the final decision runs whenever the payload carries a provider binding OR
	// the locked row is bound, so a payload binding on an unbound or differently bound row, or a bound row
	// whose payload carries none, is refused as stale instead of delivered unchecked.
	if providerRefusal == nil && assemblyErr == nil && payload != nil && (providerBoundRun(locked) || payload.Secrets.Provider != nil) {
		reason, rerr := s.lockedProviderRefusal(ctx, q, locked, payload.Secrets.Provider)
		if rerr != nil {
			return nil, "", rerr
		}
		if reason != "" {
			providerRefusal = &providerClaimRefusal{Reason: reason}
			payload, assemblyErr = nil, providerRefusal
			if isProviderCheckerChild(run) {
				// PRD #4574 M2: a provider checker child never parks. The binding changed after
				// assembly: decide the check unavailable under the lead lock already held, deliver
				// nothing, and clear providerRefusal (the park arm below keys on it).
				payload, assemblyErr, providerRefusal = nil, errCheckerPinUnavailable, nil
			}
		}
	}
	// Issue #5115 D5/R1, the ACT half of the effort fence: the binding passed lockedProviderRefusal (so the
	// payload's map is the locked run's frozen revision), and the claimant's capabilities were read under the
	// worker-row lock above. A worker without provider_model_effort_v1 is refused before commit and no payload
	// is delivered, exactly the run-environment capability precedent below: a run lane requeues it as transient,
	// a fresh claim goes to refuseFreshAtAssembly, and an eval trial settles through its existing
	// finishEvalClaimRefusal, which ends the trial rather than requeuing it (the approved plan's settlement).
	if effortBearing && haveWorkerCaps && providerRefusal == nil && assemblyErr == nil && payload != nil &&
		!workerAdvertisesProviderEffort(workerCaps) {
		payload, assemblyErr, transient = nil, errProviderEffortCapabilityMissing, true
	}
	// Provider-bound judges, jobs and eval trials settle refusals without parking.
	// Its refusal (from assembly, or found by the locked re-check above) settles terminally through
	// the generic FailClaimAssemblyExact arm below, with fail_origin credential_unavailable and the
	// refusal reason as the typed failure_reason.
	if providerRefusal != nil && run.Kind == runkind.EvalTrial {
		return s.invalidateEvalClaim(ctx, q.(pgxClaimFinishTx), evalClaim, providerRefusal.Error(), "credential_unavailable")
	}
	if providerRefusal != nil && (run.Kind == runkind.Judge || run.Kind == runkind.Job) {
		assemblyErr = fmt.Errorf("%w: %w", errCredentialUnavailable, providerRefusal)
		payload, providerRefusal = nil, nil
	}
	// PRD #3989 review rework: an account reset deletes the owner's secrets in the same
	// transaction that stamps credentials_reset_at, under the run lock held here, and the FK
	// clears runs.anthropic_secret_id. Every Anthropic lane records that id before it puts a
	// token in the payload, so a payload token with a NULL recorded secret means a reset
	// committed after assembly: deliver nothing and decide as the no-credential case below.
	// Without a marker (a plain secret delete) the token is delivered as before.
	resetSeen := false
	if !credDisabled && assemblyErr == nil && payload != nil && locked.Harness != harnessCodex &&
		payload.Secrets.AnthropicOAuthToken != "" && !locked.AnthropicSecretID.Valid {
		if resetSeen, err = claimCredentialsReset(ctx, q, locked); err != nil {
			return nil, "", err
		}
		if resetSeen {
			payload = nil
			assemblyErr = claudeCheckerClaimError(run, errNoModelCredential)
		}
	}
	if credDisabled && isClaudeCheckerChild(run) {
		// The Claude checker's credential was disabled after assembly opened it: decide the
		// check unavailable under the lead lock already held and deliver no payload.
		credDisabled = false
		assemblyErr = errCheckerPinUnavailable
	}
	origin := claimAssemblyOrigin(assemblyErr)
	if credDisabled && run.Kind == runkind.Job {
		// PRD #1908 D-E: a job never parks. A disabled credential fails it closed, with the
		// origin the assembly-time credential refusals use, rather than the credential_disabled
		// park, which keeps worker_id and would leave a job nothing consumes a cancel for.
		credDisabled = false
		// Single-prefixed reason: drop the "credential disabled: " lead the assembly error
		// carries, so the stored text reads "credential unavailable: <detail>". credDisabled is
		// already cleared, so nothing after this keys on errCredentialDisabled.
		detail := errCredentialDisabled.Error()
		if assemblyErr != nil {
			detail = strings.TrimPrefix(assemblyErr.Error(), errCredentialDisabled.Error()+": ")
		}
		assemblyErr = fmt.Errorf("%w: %s", errCredentialUnavailable, detail)
		origin = "credential_unavailable"
	}
	// PRD #3989 M3: a run created before its owner's account reset that finds the owner holding no
	// Anthropic token parks on credentials_reset through the same exact-claim park as a disabled
	// credential, and the promoter releases it once a credential exists. Only errNoModelCredential
	// qualifies, never errCredentialUnavailable as a whole (forge-origin refusal, repo-owner mismatch
	// and an undecryptable token stay terminal). Job, judge and cross_check runs are unchanged and
	// keep their terminal failure (a Claude checker child was already mapped to
	// errCheckerPinUnavailable above). A user with no marker, or a run created after it, keeps
	// today's terminal failure.
	parkReason := holdCredentialDisabled
	if providerRefusal != nil {
		// Parked through the same exact-claim park as a disabled credential, with the provider reason.
		credDisabled, parkReason = true, providerRefusal.Reason
	}
	if !credDisabled && errors.Is(assemblyErr, errNoModelCredential) &&
		run.Kind != runkind.Job && run.Kind != runkind.Judge && run.Kind != runkind.CrossCheck {
		reset := resetSeen
		if !reset {
			if reset, err = claimCredentialsReset(ctx, q, locked); err != nil {
				return nil, "", err
			}
		}
		if reset {
			credDisabled, parkReason = true, holdCredentialsReset
		}
	}
	// Only credential authority faults may park, and only on a custody-holding kind: a judge
	// stays terminal. Guardrail and provisioning failures remain terminal even if an account
	// changes concurrently.
	holdClass = holdClass && (assemblyErr == nil || origin == "credential_unavailable" || transient) &&
		runClaimOpenedCustody(run, true)
	decision := assemblyErr
	// PRD #3250: an unhonorable run_override model or effort is decided like the disabled credential:
	// a distinct non-terminal park that the authority rewrite and the hold class never touch.
	var overrideErr *runOverrideUnavailableError
	overrideUnavailable := !credDisabled && errors.As(assemblyErr, &overrideErr)
	runEnvHistory := !credDisabled && !overrideUnavailable && errors.Is(assemblyErr, errRunEnvHistoryUnavailable)
	if overrideUnavailable {
		holdClass, transient = false, false
	} else if runEnvHistory {
		// PRD #4416: decided from assembly like the override park, before the lock-time
		// authority rewrite below can turn it into a terminal credential failure.
		holdClass, transient = false, false
	} else if credDisabled {
		// A distinct non-terminal outcome: never a transient requeue, never the account
		// park, and never rewritten into a failure by the authority rewrite below. The owner
		// re-enabling (or reassigning) the credential resumes it through the promoter.
		if decision == nil {
			decision = errCredentialDisabled
		}
		holdClass, transient = false, false
	} else if authorityErr != nil && origin != "provisioning_failed" && origin != "guardrail_blocked" {
		// Lock-time authority is the fresher truth. When it decides the outcome (a park it
		// classified, or a terminal refusal that overrides a success, a transient requeue or
		// an assembly-time hold), the recorded reason is the authority error that decided it.
		decision = fmt.Errorf("%w: %w", errCredentialUnavailable, authorityErr)
		origin = "credential_unavailable"
		if !holdClass {
			transient = false
		}
	}
	// PRD #4416 M2: recompute both run-environment lists under the owner's users row and compare
	// them with the assembly snapshot. Any change (create, rotation, delete, disable, enable), or
	// a non-empty set on a worker without run_env_v1 (or a user-scope variable on one without run_env_v2), returns the run to queued with nothing
	// delivered; a receipted version that went missing parks it.
	//
	// The lock is FOR KEY SHARE NOWAIT (order worker -> run -> users; an organization-funded run
	// has already taken worker -> run -> definition -> revision above, so users stays last), taken as late as possible
	// so nothing else locks after it, and held to commit: every run_env_vars writer, the account
	// reset and the user delete lock the users row FOR UPDATE (except the retired-version sweeper,
	// which never deletes a version a non-terminal run holds, and the repo-delete cascade, which
	// removes the runs with the rows; see LockUserVaultStateForKeyShareNowait), which conflicts with it, so the
	// recompute sees every committed variable write and the next one waits for the receipts. A
	// plain update of a non-key users column does not conflict. 55P03 rolls the transaction back
	// into finishRunClaim's bounded retry: the claim never waits, parks or fails on the lock.
	runEnvPark := runEnvHistory || errors.Is(decision, errRunEnvHistoryUnavailable)
	if decision == nil && (runEnvLocked || redactFenced) {
		vaultState, err := q.LockUserVaultStateForKeyShareNowait(ctx, locked.UserID)
		if err != nil {
			return nil, "", err
		}
		if h := s.claimHooks; h != nil && h.afterRunEnvLock != nil {
			h.afterRunEnvLock(ctx, run)
		}
		var envDecision error
		if runEnvLocked {
			envDecision, err = checkRunEnv(ctx, q, locked, payload.runEnv, vaultState.VaultEpoch)
			if err != nil {
				return nil, "", err
			}
		} else if payload.redactEpoch != vaultState.VaultEpoch {
			envDecision = errRunEnvStale
		}
		if envDecision != nil {
			decision, payload = envDecision, nil
			runEnvPark = errors.Is(envDecision, errRunEnvHistoryUnavailable)
			holdClass, transient = false, !runEnvPark
		}
	}
	if runEnvPark {
		holdClass, transient = false, false
	}

	// Issue #4689: a STARTED run whose claim-time guardrail read failed only transiently parks on
	// forge_unreachable instead of failing terminally. The sentinel's origin is guardrail_blocked, so
	// holdClass and transient stayed false above and the authority rewrite was skipped. A never-started
	// run, a stamped stop, a fresh transfer and the kinds that cannot park keep every existing path.
	parkEligible := forgeSentinel && identity.freshID == uuid.Nil &&
		locked.FirstStartedAt.Valid &&
		(!locked.StopKind.Valid || locked.StopKind.String == "") &&
		locked.Kind != runkind.Judge && locked.Kind != runkind.Job && locked.Kind != runkind.CrossCheck &&
		!credDisabled && !overrideUnavailable
	var livePark pgxClaimFinishTx
	var parkPlan claimForgeParkPlan
	if parkEligible {
		var ok bool
		if livePark, ok = q.(pgxClaimFinishTx); !ok {
			return nil, "", errClaimRecoveryNoTx
		}
		// The intent is read before the custody release below and under the run lock held here, so the
		// enrolled/ordinary choice and the retry boundary come from one consistent view. A fresh-row or
		// intent race between this read and the park statement matches 0 rows (ParkClaimForgeUnreachable
		// re-checks both) and returns errClaimRecoveryStale: the transaction rolls back and the claim stays
		// claimed for the sweeper, an accepted boundary.
		if h := s.claimHooks; h != nil && h.intentRead != nil {
			if err := h.intentRead(); err != nil {
				return nil, "", err
			}
		}
		parkPlan, err = s.planClaimForgePark(ctx, livePark.Queries, locked)
		if err != nil {
			return nil, "", err
		}
	}

	if decision == nil {
		if locked.Kind == runkind.Task && len(locked.CheckpointCoordinates) > 0 && payload != nil {
			live, ok := q.(pgxClaimFinishTx)
			if !ok {
				return nil, "", errClaimRecoveryNoTx
			}
			// A fresh READ COMMITTED statement after the run lock observes confirmation
			// and attempt admission together. False is evidence only at this admission.
			projection, err := live.GetClaimCheckpointRecovery(ctx, locked.ID)
			if err != nil {
				return nil, "", err
			}
			payload.CheckpointTip = textPtr(projection.CheckpointTip)
			payload.CheckpointAttestedSource = textPtr(projection.CheckpointAttestedSource)
			payload.CheckpointWriteUnresolved = &projection.CheckpointWriteUnresolved
		}
		if payload != nil && payload.ResumePhase == "awaiting_approval" {
			// Issue #4158 S1: after the final run lock and before the size check, so the field is
			// part of the measured payload. A savepoint-scoped read; never fails the claim.
			if live, ok := q.(pgxClaimFinishTx); ok {
				payload.ResumeGateRetainable = s.retainedGateRetainable(ctx, live, locked, payload, identity.workerID)
			}
		}
		if run.Kind == runkind.EvalTrial && payload != nil && payload.EvalTrial != nil && evalClaim.trial.WallDeadlineAt.Valid {
			// Issue #5142: an extend can commit between the assembly read of the trial and the run and
			// trial locks taken above, so the payload may carry the pre-extend deadline. The trial
			// row those locks returned is the live one (the writer moves it under the eval and run
			// locks): deliver that deadline, so a delivery this claim re-keys is never already
			// ahead of the deadline the worker arms from.
			payload.EvalTrial.WallDeadlineAt = evalClaim.trial.WallDeadlineAt.Time.UTC()
		}
		// Issue #3396: measure the final payload, after every projection above, so a claim
		// that would exceed the worker's read cap fails here with a clear reason instead of
		// being delivered and refused. The exact-claim identity checks above already ran
		// against this payload, so the terminal path below settles this exact mint.
		if serr := s.refuseOversizeRunClaim(payload); serr != nil {
			if !errors.Is(serr, errClaimTooLarge) {
				return nil, "", serr // a marshal error is not this classification: roll back
			}
			decision, origin = serr, "provisioning_failed"
			holdClass, transient = false, false
		} else {
			if runEnvLocked {
				// The receipts commit with the claim: a claim that fails the size check above
				// records none, because nothing was delivered.
				if err := writeRunEnvReceipts(ctx, q, locked, payload.runEnv); err != nil {
					return nil, "", err
				}
			}
			if locked.Harness == harnessCodex && payload != nil && payload.Secrets.Codex != nil {
				if err := recordCodexEpoch(ctx, q, locked); err != nil {
					if rollbackErr := q.Rollback(ctx); rollbackErr != nil {
						return nil, "", errors.Join(err, rollbackErr)
					}
					return nil, "", &codexBaselineRolledBack{cause: err, epoch: epoch, hash: hash}
				}
			}
			if run.Kind == runkind.EvalTrial {
				// Issue #5142: the claim is certain to be delivered, so the trial's pending extension
				// deliveries of an older generation move with it. Nothing is applied here.
				if err := settleEvalWallDeliveriesAtClaim(ctx, q.(pgxClaimFinishTx).Queries, evalClaim.trial.ID, locked.ClaimGeneration,
					slices.Contains(evalClaim.worker.ProtocolCapabilities, capability.EvalWallExtendV1)); err != nil {
					return nil, "", err
				}
			}
			if err := s.beforeFinishCommit(ctx); err != nil {
				return nil, "", err
			}
			if err := q.Commit(ctx); err != nil {
				return nil, "", err
			}
			return payload, "", nil
		}
	}

	if run.Kind == runkind.EvalTrial {
		if errors.Is(decision, errToolPackagesRejected) || errors.Is(decision, errCredentialUnavailable) ||
			errors.Is(decision, errCredentialDisabled) || errors.Is(decision, errRunOverrideUnavailable) ||
			errors.Is(decision, errClaimTooLarge) {
			return s.invalidateEvalClaim(ctx, q.(pgxClaimFinishTx), evalClaim, decision.Error(), origin)
		}
		return s.finishEvalClaimRefusal(ctx, q.(pgxClaimFinishTx), evalClaim, decision.Error(), origin)
	}

	expected := 0
	if runClaimOpenedCustody(run, identity.recoveryCapable) {
		expected = 1
	}
	holds, err := q.LockOpenCustodyHoldsForRunWorkerGeneration(ctx, store.LockOpenCustodyHoldsForRunWorkerGenerationParams{
		RunID: run.ID, Generation: run.ClaimGeneration, WorkerID: identity.workerID,
	})
	if err != nil {
		return nil, "", err
	}
	if len(holds) != expected {
		slog.Warn("claim custody mismatch", "run", run.ID, "expected", expected, "actual", len(holds))
		return nil, "", errClaimRecoveryCustody
	}
	if expected == 1 {
		n, err := q.ReleaseClaimCustodyNoAdoptedSource(ctx, store.ReleaseClaimCustodyNoAdoptedSourceParams{
			RunID: run.ID, Generation: run.ClaimGeneration, WorkerID: identity.workerID,
		})
		if err != nil {
			return nil, "", err
		}
		if n != 1 {
			return nil, "", errClaimRecoveryCustody
		}
	}
	var checkerEvent []byte
	var checkerSeq int32
	if checkerQueries != nil && errors.Is(decision, errCheckerPinUnavailable) {
		var cc store.CrossCheck
		var decideErr error
		if checkerStage == "code" {
			cc, decideErr = checkerQueries.DecideCodeCrossCheck(ctx, store.DecideCodeCrossCheckParams{
				ChildID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
				Outcome: "failed", ReasonClass: pgconv.TextOrNull("checker_unavailable"), Findings: []byte("[]")})
		} else {
			cc, decideErr = checkerQueries.DecidePlanCrossCheck(ctx, store.DecidePlanCrossCheckParams{
				ChildID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
				Verdict: "failed", ReasonClass: pgconv.TextOrNull("checker_unavailable"), Findings: []byte("null")})
		}
		if errors.Is(decideErr, pgx.ErrNoRows) {
			return nil, "", nil
		}
		if decideErr != nil {
			return nil, "", decideErr
		}
		var banked int64
		var bankErr error
		if checkerStage == "code" {
			banked, bankErr = checkerQueries.BankCodeCrossCheckWait(ctx, cc.ID)
		} else {
			banked, bankErr = checkerQueries.BankPlanCrossCheckWait(ctx, cc.ID)
		}
		if bankErr != nil {
			return nil, "", bankErr
		}
		if banked != 1 {
			return nil, "", ErrCrossCheckRefused
		}
		if checkerStage == "plan" {
			checkerSeq, checkerEvent, err = appendPlanCrossCheckEvent(ctx, checkerQueries, checkerLead, cc, "system")
			if err != nil {
				return nil, "", err
			}
		}
	}
	if identity.freshID != uuid.Nil {
		// Issue #4628, V1: every assembly arm below would write the run (a park, a requeue, a failure),
		// which would strand a claimed transfer or fail a run the owner can still resume from its
		// original worker. A fresh claim refuses the transfer instead, restoring the held run. The
		// custody release above already freed W2's generation hold, so no hold of the attempt is left.
		return s.refuseFreshAtAssembly(ctx, q, run, identity, freshAssemblyReason(overrideUnavailable, credDisabled, holdClass, transient, decision), expected)
	}
	var n int64
	var overrideMsg []byte
	var overrideSeq int32
	switch {
	case overrideUnavailable:
		// The same exact-claim fence as the credential park below; the feed line is written under the
		// run lock held here, so a rolled-back park leaves no message and a stale claim writes neither.
		n, err = q.ParkRunOverrideUnavailableRun(ctx, store.ParkRunOverrideUnavailableRunParams{
			ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		})
		if err == nil && n == 1 {
			var raw []byte
			if raw, err = runOverrideUnavailablePayload(overrideErr); err == nil {
				overrideMsg = raw
				overrideSeq, err = q.InsertRunOverrideUnavailableMessage(ctx, store.InsertRunOverrideUnavailableMessageParams{RunID: run.ID, Payload: raw})
			}
		}
	case runEnvPark:
		// The same exact-claim fence as the parks below; the payload was never delivered. The run
		// neither resumes nor publishes until the owner acts (hold reason
		// run_env_history_unavailable).
		n, err = q.ParkRunEnvHistoryUnavailableRun(ctx, store.ParkRunEnvHistoryUnavailableRunParams{
			ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		})
	case credDisabled:
		// Status exactly 'claimed' at this generation and worker with an unreleased claim (the
		// query's fence, which admits any hold_reason: a resumed completion_blocked annotation
		// is superseded, see ParkCredentialDisabledRun): the payload was never delivered, so no
		// running flight is parked (D3). The fence always matches the exact claim locked above,
		// so this custody release commits with the park instead of rolling back with a stale
		// park and leaking the hold.
		n, err = q.ParkCredentialDisabledRun(ctx, store.ParkCredentialDisabledRunParams{
			ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
			HoldReason: parkReason,
		})
	case holdClass:
		_, err = q.ParkRunCodexAccountUnavailable(ctx, store.ParkRunCodexAccountUnavailableParams{
			ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			err = errClaimRecoveryStale
		}
		n = 1
	case transient:
		n, err = q.RequeueClaimAssemblyExact(ctx, store.RequeueClaimAssemblyExactParams{
			PoolWait: errors.Is(decision, errAutoPoolEmpty),
			// PRD #3522 M3: persisted only for a reserve hold; NULL leaves the column as it is.
			ReserveHoldReason: pgconv.TextOrNull(reserveHeldReasonOf(decision)),
			ID:                run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		})
	case parkEligible:
		// Issue #4689. Its own commit tail: the park settles a different status than the arms above.
		return s.commitClaimForgePark(ctx, q, livePark, run, identity, forgeTransient, parkPlan, expected)
	default:
		failureReason := decision.Error()
		if checkerStage == "code" && errors.Is(decision, errCheckerPinUnavailable) {
			failureReason = "code cross-check: checker unavailable" +
				strings.TrimPrefix(failureReason, errCheckerPinUnavailable.Error())
		}
		// PRD #3989 D16: a Codex run is never parked (its PRD #1147 binding is write-once), so a run
		// created before the reset whose frozen alias the reset deleted ends terminally with a reason
		// that names the cause. Classified on the FINAL decision, which already carries the lock-time
		// authority rewrite, and on the locked row, so a reset that commits between a successful
		// assembly and this lock reads the same as one that preceded the claim. fail_origin stays
		// credential_unavailable.
		if origin == "credential_unavailable" && errors.Is(decision, ErrCodexRunNotBound) &&
			locked.Harness == harnessCodex && locked.CodexMaterialRevision.Valid && !locked.CodexSecretID.Valid {
			reset, err := claimCredentialsReset(ctx, q, locked)
			if err != nil {
				return nil, "", err
			}
			if reset {
				failureReason = codexResetFailureReason
			}
		}
		n, err = q.FailClaimAssemblyExact(ctx, store.FailClaimAssemblyExactParams{
			ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
			FailureReason: pgconv.TextOrNull(failureReason), FailOrigin: pgconv.TextOrNull(origin),
		})
	}
	if err == nil && n != 1 {
		err = errClaimRecoveryStale
	}
	if err != nil {
		return nil, "", err
	}
	if err := s.beforeFinishCommit(ctx); err != nil {
		return nil, "", err
	}
	if err := q.Commit(ctx); err != nil {
		return nil, "", err
	}
	if checkerEvent != nil && s.bcast != nil {
		s.bcast.PublishMessage(checkerLead.ID, checkerSeq, "cross_check", "", "", "", checkerEvent, s.now())
	}
	if overrideMsg != nil && s.bcast != nil {
		s.bcast.PublishMessage(run.ID, overrideSeq, runOverrideUnavailableKind, "", "", "", overrideMsg, s.now())
	}
	if expected == 1 {
		// PRD #1810 D3: the exact hold's release committed with the outcome above; if it was
		// the run's last open hold, a retained checkpoint of the run is now owed its delete.
		s.SettleRetainedCheckpoint(run.ID)
	}
	switch {
	case overrideUnavailable, credDisabled, runEnvPark:
		return nil, "paused", nil
	case !holdClass && !transient:
		return nil, "failed", nil
	}
	return nil, "", nil
}

// claimForgeParkSettle is finishRunClaimTx's settle value for the issue #4689 claim-time forge
// park: the run is now recovery_wait / forge_unreachable, so that is the only transition to publish.
const claimForgeParkSettle = "forge_parked"

// claimForgeParkPlan is the retry decision of one claim-time forge park, taken under the run lock.
type claimForgeParkPlan struct {
	enrolled   bool
	countPark  bool
	retry      pgtype.Timestamptz // NULL is the owner hold
	holdReason pgtype.Text        // side-row hold reason, enrolled runs only
	now        time.Time
}

// planClaimForgePark reads the run's active publication intent and decides the retry boundary,
// mirroring the worker-path parks. An ordinary continuation follows the pre-clone forge cap
// (forgepark.go: a finite RunForgeUnreachableMaxParks reached by forge_park_count holds for the
// owner without counting another park); an enrolled run follows the publication elapsed bound
// (parkPublicationForgeUnreachable: RunProviderParkMaxDuration from the side row's wait_started_at,
// zero disables the hold) and never counts against the pre-clone cap. Any intent read error other
// than no-rows is returned so the transaction rolls back.
func (s *Service) planClaimForgePark(ctx context.Context, q *store.Queries, locked store.Run) (claimForgeParkPlan, error) {
	intent, err := q.GetActivePublicationResume(ctx, locked.ID)
	enrolled := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return claimForgeParkPlan{}, err
	}
	now := s.now()
	plan := claimForgeParkPlan{enrolled: enrolled, now: now}
	backoff := now.Add(s.recoveryParkFallbackFor(locked.RecoveryWaitCount) + recoveryParkJitter())
	if enrolled {
		start := now
		if intent.WaitStartedAt.Valid {
			start = intent.WaitStartedAt.Time
		}
		if bound := s.p.RunProviderParkMaxDuration; bound > 0 && now.Sub(start) >= bound {
			plan.holdReason = pgconv.TextOrNull(publicationHoldRetryExhausted)
		} else {
			plan.retry = pgconv.Time(backoff)
		}
		return plan, nil
	}
	maxParks := s.p.RunForgeUnreachableMaxParks
	if maxParks != 0 && int(locked.ForgeParkCount) >= maxParks {
		return plan, nil
	}
	plan.countPark = true
	plan.retry = pgconv.Time(backoff)
	return plan, nil
}

// commitClaimForgePark writes the claim-time forge park and commits it. The run park runs first and
// any non-1 count fails before a side-row write; the enrolled side-row update follows in the same
// transaction. Every error leaves through the caller's deferred rollback with nothing published.
//
// claim_released_at stays NULL to match the worker-path forge parks. The handoff is kept because no
// flight ran. A 0-row side-row update is defensive: every side-row writer serializes on the run
// lock this transaction holds, and ParkClaimForgeUnreachable already proved the intent active.
// No forge-origin observation or cooldown is written and no custody is released beyond the
// pre-switch release.
func (s *Service) commitClaimForgePark(ctx context.Context, q claimFinishTx, live pgxClaimFinishTx, run store.Run, identity claimRecoveryIdentity, cause guardrailForgeTransientError, plan claimForgeParkPlan, expected int) (*ClaimPayload, string, error) {
	n, err := live.ParkClaimForgeUnreachable(ctx, store.ParkClaimForgeUnreachableParams{
		ID: run.ID, WorkerID: pgconv.UUID(identity.workerID), ClaimGeneration: run.ClaimGeneration,
		Publication: plan.enrolled, CountPark: plan.countPark, RetryNotBefore: plan.retry,
	})
	if err != nil {
		return nil, "", err
	}
	if n != 1 {
		return nil, "", errClaimRecoveryStale
	}
	h := s.claimHooks
	if plan.enrolled {
		if h != nil && h.sideRowWrite != nil {
			if err := h.sideRowWrite(ctx, live.Queries); err != nil {
				return nil, "", err
			}
		}
		n, err := live.MarkPublicationClaimParked(ctx, store.MarkPublicationClaimParkedParams{
			Now: pgconv.Time(plan.now), HoldReason: plan.holdReason, RunID: run.ID,
		})
		if err != nil {
			return nil, "", err
		}
		if n != 1 {
			return nil, "", errClaimRecoveryStale
		}
	}
	if h != nil && h.beforeClaimParkCommit != nil {
		if err := h.beforeClaimParkCommit(ctx); err != nil {
			return nil, "", err
		}
	}
	if err := q.Commit(ctx); err != nil {
		return nil, "", err
	}
	if h != nil && h.commitAckLost {
		return nil, "", errors.New("claim forge park commit acknowledgement lost")
	}
	slog.Info("claim parked on a transient forge guardrail read", "run", run.ID, "class", cause.class,
		"enrolled", plan.enrolled, "owner_hold", !plan.retry.Valid)
	if expected == 1 {
		s.SettleRetainedCheckpoint(run.ID)
	}
	return nil, claimForgeParkSettle, nil
}

// The hold reasons the exact-claim park writes (ParkCredentialDisabledRun, and the chat twin).
const (
	holdCredentialDisabled = "credential_disabled" //nolint:gosec // G101: a run hold-reason VOCABULARY value (the server enum), not a credential.
	holdCredentialsReset   = "credentials_reset"   //nolint:gosec // G101: a run hold-reason VOCABULARY value (the server enum), not a credential.
)

// codexResetFailureReason is the stored failure_reason of a Codex run whose frozen alias an
// account reset deleted (PRD #3989 D16).
const codexResetFailureReason = "the bound Codex login is unavailable after your account reset; start a new run"

// claimCredentialsReset reports whether the run's owner redeemed an account reset link after the
// run was created (PRD #3989). It is a plain read that takes no users row lock of its own, so it adds no
// edge to the run-then-users lock order (a lead-lane claim's finisher takes the users row FOR
// KEY SHARE NOWAIT separately, after the run lock; PRD #4416). A missing marker or user is "no".
func claimCredentialsReset(ctx context.Context, q claimFinishQueries, locked store.Run) (bool, error) {
	marker, err := q.GetUserCredentialsResetAt(ctx, locked.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return marker.Valid && locked.CreatedAt.Valid && marker.Time.After(locked.CreatedAt.Time), nil
}

// claimCredentialDisabled is finishRunClaimTx's in-transaction re-check of the credential a
// successful payload actually resolved (PRD #1732 D14): the frozen alias for a Codex run, the
// Anthropic credential assembly just recorded on the locked row for a Claude run. It runs
// under the exact-claim run lock and after classifyLockedCodexClaim's alias/account locks,
// and takes the credential row FOR SHARE NOWAIT: a concurrent disable either committed first
// (seen here, the claim parks) or waits for this decision (the claim was issued first and
// finishes, D3). A held row is 55P03, which rolls the transaction back for the bounded
// retry instead of blocking under the run lock. A missing row is not this classification, and a
// NULL recorded id returns false here: finishRunClaimTx separately treats a payload token with a
// NULL id plus a newer reset marker as an account reset (PRD #3989 review rework).
func claimCredentialDisabled(ctx context.Context, q claimFinishQueries, locked store.Run, payload *ClaimPayload) (bool, error) {
	var secretID pgtype.UUID
	switch {
	case locked.Harness == harnessCodex:
		if payload.Secrets.Codex == nil {
			return false, nil
		}
		secretID = locked.CodexSecretID
	case payload.Secrets.AnthropicOAuthToken != "":
		secretID = locked.AnthropicSecretID
	}
	if !secretID.Valid {
		return false, nil
	}
	disabled, err := q.LockSecretEnablementForShareNowait(ctx, store.LockSecretEnablementForShareNowaitParams{
		ID: uuid.UUID(secretID.Bytes), UserID: locked.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return disabled, err
}

func claimAssemblyTerminal(err error) bool { return claimAssemblyOrigin(err) != "" }

func isTransientClaimDBError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return len(pgErr.Code) >= 2 && (pgErr.Code[:2] == "08" || pgErr.Code[:2] == "40") ||
			pgErr.Code == "53300" || pgErr.Code == "57P03"
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

// isLockNotAvailable reports SQLSTATE 55P03, the NOWAIT refusal finishRunClaim retries.
func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

func claimAssemblyOrigin(err error) string {
	switch {
	case errors.Is(err, errCheckerPinUnavailable):
		return "guardrail_blocked"
	case errors.Is(err, errCredentialUnavailable):
		return "credential_unavailable"
	case errors.Is(err, errToolPackagesRejected), errors.Is(err, errClaimTooLarge):
		return "provisioning_failed"
	// ErrCrossCheckRefused is a separate sentinel grouped under the same origin; the legacy
	// mr_rework refusal arrives via errGuardrailBlockedClaim (legacyReviewClaimError).
	case errors.Is(err, errGuardrailBlockedClaim), errors.Is(err, ErrCrossCheckRefused):
		return "guardrail_blocked"
	default:
		return ""
	}
}

// Lock the alias before its account, then reread the common release predicate.
// The run row is already locked by the caller. A removed alias is terminal.
func classifyLockedCodexClaim(ctx context.Context, q claimFinishQueries, run store.Run) (bool, error, error) {
	if !run.CodexSecretID.Valid {
		return false, ErrCodexRunNotBound, nil
	}
	alias, err := q.LockCodexAliasForShareNowait(ctx, store.LockCodexAliasForShareNowaitParams{
		UserSecretID: uuid.UUID(run.CodexSecretID.Bytes), UserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrCodexRunNotBound, nil
	}
	if err != nil {
		return false, nil, err
	}
	if alias.ProviderAccountID.Valid {
		_, err = q.LockCodexAccountForShareNowait(ctx, store.LockCodexAccountForShareNowaitParams{
			ID: uuid.UUID(alias.ProviderAccountID.Bytes), UserID: run.UserID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, nil, err
		}
	}
	row, err := q.GetRunCodexAuthContext(ctx, run.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrCodexRunNotBound, nil
	}
	if err != nil {
		return false, nil, err
	}
	hold, predicateErr := classifyCodexClaimAuthority(run, row, alias.Status, alias.MaterialRevision)
	return hold, predicateErr, nil
}

func classifyCodexClaimAuthority(run store.Run, row store.GetRunCodexAuthContextRow, stateStatus string, material int64) (bool, error) {
	predicateErr := evalCodexReleasePredicate(codexReleaseInputsFromAuthRow(row))
	// A staging replacement has no linked identity yet. Once linked, require the
	// frozen identity and credential revision before treating newer material as a hold.
	relogin := run.CodexAuthMode.Valid && run.CodexAuthMode.String == codexAuthModeSubscription &&
		run.CodexAccountKey.Valid && run.CodexMaterialRevision.Valid &&
		material > run.CodexMaterialRevision.Int64 &&
		(stateStatus == "staging" || stateStatus == "failed" || stateStatus == "linked") &&
		errors.Is(predicateErr, ErrCodexMaterialRevisionStale)
	if relogin && stateStatus == "linked" {
		inputs := codexReleaseInputsFromAuthRow(row)
		relogin = codexCheckAccountTuple(inputs) == nil &&
			inputs.frozenAccountRevValid && inputs.currentCredentialRevValid &&
			inputs.frozenAccountRev == inputs.currentCredentialRev
	}
	return errors.Is(predicateErr, ErrCodexAccountQuarantined) || relogin, predicateErr
}
