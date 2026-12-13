package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type ClaimEvalGrade struct {
	Mode           string    `json:"mode"`
	Harness        string    `json:"harness"`
	WallDeadlineAt time.Time `json:"wall_deadline_at"`
	// This is a release operation capability, never an access/refresh token.
	CodexCapability string `json:"codex_capability,omitempty"`
	CodexAuthMode   string `json:"codex_auth_mode,omitempty"`
}

type gradeClaimReader interface {
	GetClaimedEvalGrade(context.Context, store.GetClaimedEvalGradeParams) (store.GetClaimedEvalGradeRow, error)
}

func readGradeClaim(ctx context.Context, q any, worker store.Worker, runID uuid.UUID) (store.GetClaimedEvalGradeRow, error) {
	reader, ok := q.(gradeClaimReader)
	if !ok || worker.IsolatedLane || !worker.SnapshotRegisterNonce.Valid {
		return store.GetClaimedEvalGradeRow{}, ErrRunNotOwned
	}
	return reader.GetClaimedEvalGrade(ctx, store.GetClaimedEvalGradeParams{
		RunID: runID, OwnerID: worker.UserID, WorkerID: pgconv.UUID(worker.ID),
		RegistrationNonce: worker.SnapshotRegisterNonce, WorkerTokenHash: worker.TokenHash,
	})
}

type gradeVendorPin struct {
	Secret     uuid.UUID `json:"vendor_secret_id"`
	Mode       string    `json:"vendor_auth_mode"`
	Enablement int64     `json:"vendor_enablement_rev"`
}

func verifyGradeVendor(ctx context.Context, q evalVendorCredentialReader, row store.GetClaimedEvalGradeRow, owner uuid.UUID, harness string, secret pgtype.UUID) error {
	var pin gradeVendorPin
	if err := json.Unmarshal(row.GradeConfig, &pin); err != nil {
		return err
	}
	if !secret.Valid || uuid.UUID(secret.Bytes) != pin.Secret {
		return ErrNoCredentialForHarness
	}
	current, err := evalVendorEnablement(ctx, q, owner, harness, pin.Secret, pin.Mode)
	if err != nil {
		return err
	}
	if current != pin.Enablement {
		return ErrNoCredentialForHarness
	}
	return nil
}

// gradeEffortBuiltin reads the per-reviewer built-in effort flag (issue #5115) off the pin GetClaimedEvalGrade
// projected for this grade's reviewer: the top-level grade_config for the lead reviewer, its cross_binding for
// the cross reviewer. The freeze writes it only for a defaulted reviewer effort whose own frozen provider
// revision maps a level, so an explicit reviewer effort, a revision without levels, a legacy pin and a pin that
// does not decode all read false. It never consults the candidate's map. A grade that ships no level has
// nothing to replace.
func gradeEffortBuiltin(gradeConfig []byte, effort pgtype.Text) bool {
	if !effort.Valid || effort.String == "" {
		return false
	}
	var pin struct {
		EffortBuiltin bool `json:"effort_builtin"`
	}
	return json.Unmarshal(gradeConfig, &pin) == nil && pin.EffortBuiltin
}

var ErrEvalGradeProviderBusy = errors.New("eval grade provider binding is busy")

// RetryEvalGradeProviderFence retries an entire fenced transaction after a
// provider lock refuses NOWAIT. The transaction must roll back before retrying.
func RetryEvalGradeProviderFence(ctx context.Context, fence func() error) error {
	for attempt := 1; ; attempt++ {
		err := fence()
		if !isLockNotAvailable(err) {
			return err
		}
		if attempt >= finishRunClaimAttempts {
			return ErrEvalGradeProviderBusy
		}
		timer := time.NewTimer(finishRunClaimRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) assembleGradeClaim(ctx context.Context, worker store.Worker, run store.Run) (*ClaimPayload, error) {
	payload, err := s.readGradePayload(ctx, worker, run)
	if err == nil {
		return payload, nil
	}
	unavailable := errors.Is(err, ErrNoCredentialForHarness) || errors.Is(err, errCredentialUnavailable) || errors.Is(err, errVaultLocked)
	if providerBoundRun(run) {
		_, refused := isProviderClaimRefusal(err)
		unavailable = unavailable || refused || errors.Is(err, ErrProviderBindingStale) ||
			errors.Is(err, ErrProviderLaneUnsupported) || errors.Is(err, ErrEvalGradeProviderBusy)
	}
	if !unavailable {
		return nil, err
	}
	if markErr := s.failUnavailableGradeClaim(ctx, worker, run); markErr != nil {
		if requiresOrganizationEvalOutputGuard(run) && errors.Is(markErr, pgx.ErrNoRows) {
			// A capability or claim change can make the exact grade ineligible
			// for immediate settlement. Its deadline reconciliation still owns it.
			return nil, nil
		}
		return nil, markErr
	}
	return nil, nil
}

// No payload was delivered. Keep the existing grade reconciler responsible for
// the usage snapshot and slot release after observing this exact claim failure.
func (s *Service) failUnavailableGradeClaim(ctx context.Context, worker store.Worker, run store.Run) error {
	if s.txBeginner == nil {
		return errClaimRecoveryNoTx
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if _, err := q.GetWorkerForUpdate(ctx, worker.ID); err != nil {
		return err
	}
	if _, err := q.GetRunByIDForUpdate(ctx, run.ID); err != nil {
		return err
	}
	if _, err := readGradeClaim(ctx, q, worker, run.ID); err != nil {
		return err
	}
	n, err := q.FailClaimAssemblyExact(ctx, store.FailClaimAssemblyExactParams{
		ID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration,
		FailureReason: pgconv.Text("reviewer_unavailable"), FailOrigin: pgconv.Text("credential_unavailable"),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return errClaimRecoveryStale
	}
	return tx.Commit(ctx)
}

func (s *Service) readGradePayload(ctx context.Context, worker store.Worker, run store.Run) (*ClaimPayload, error) {
	if !slices.Contains(worker.ProtocolCapabilities, capability.EvalGradeV1) || run.ClaimGeneration != 1 {
		return nil, ErrRunNotOwned
	}
	row, err := readGradeClaim(ctx, s.q, worker, run.ID)
	if err != nil {
		return nil, err
	}
	rc, err := s.q.GetRunClaimContext(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	botPAT, err := forgecred.Open(s.box, rc.TokenCiphertext)
	if err != nil {
		return nil, errCredentialUnavailable
	}
	// A grade claim ships the stored credential as the fetch credential, so an App
	// connection is refused here, before its key material could become one.
	if err := refuseAppForWorker(botPAT); err != nil {
		return nil, err
	}
	payload := &ClaimPayload{
		RunID: run.ID.String(), Kind: runkind.EvalGrade, Status: run.Status, ClaimGeneration: run.ClaimGeneration,
		OrganizationOutputGuardRequired: requiresOrganizationEvalOutputGuard(run),
		EvalGrade:                       &ClaimEvalGrade{Mode: row.Mode, Harness: run.Harness, WallDeadlineAt: row.DeadlineAt.Time.UTC()},
		Repo:                            ClaimRepo{ID: uuid.UUID(run.RepoID.Bytes).String(), CloneURL: rc.RepoWebUrl + ".git"},
		Secrets:                         ClaimSecrets{ForgeFetchPAT: string(botPAT), ForgeUsername: rc.BotUsername},
		Config: ClaimConfig{DefaultModel: textPtr(run.Model), DefaultEffort: textPtr(run.Effort),
			DefaultEffortBuiltin: gradeEffortBuiltin(row.GradeConfig, run.Effort)},
	}
	if providerBoundRun(run) {
		binding, err := s.gradeProviderBinding(ctx, worker, run, row)
		if err != nil {
			return nil, err
		}
		payload.Secrets.Provider = binding
	} else if err := s.bindGradeVendor(ctx, worker, run, row, payload); err != nil {
		return nil, err
	}
	if h := s.claimHooks; h != nil && h.afterAssembly != nil {
		h.afterAssembly(ctx, run, payload, nil)
	}
	switch {
	case payload.Secrets.Provider != nil:
		if err := RetryEvalGradeProviderFence(ctx, func() error {
			return s.fenceGradeProviderDelivery(ctx, worker, run, payload)
		}); err != nil {
			return nil, err
		}
	case run.Harness == harnessClaude:
		if err := s.fenceGradeClaudeDelivery(ctx, worker, run, row); err != nil {
			return nil, err
		}
	default:
		if _, err := readGradeClaim(ctx, s.q, worker, run.ID); err != nil {
			return nil, err
		}
	}
	if !validOrganizationEvalClaim(run, payload) {
		return nil, errCredentialUnavailable
	}
	return payload, nil
}

// After opening the Claude token, serialize the final credential and claim
// checks against disable and rotation. Take the mutation lock before run reads.
func (s *Service) fenceGradeClaudeDelivery(ctx context.Context, worker store.Worker, run store.Run, row store.GetClaimedEvalGradeRow) error {
	if s.txBeginner == nil {
		return errClaimRecoveryNoTx
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.LockSecretMutationShared(ctx, tx, run.UserID); err != nil {
		return err
	}
	q := store.New(tx)
	if err := verifyGradeVendor(ctx, q, row, run.UserID, run.Harness, run.CredentialOverrideSecretID); err != nil {
		if errors.Is(err, ErrNoCredentialForHarness) {
			return errCredentialUnavailable
		}
		return err
	}
	if _, err := readGradeClaim(ctx, q, worker, run.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Recheck after opening the key. Provider mutations that won the race must
// prevent delivery, and a new registration cannot inherit the old claim.
func (s *Service) fenceGradeProviderDelivery(ctx context.Context, worker store.Worker, run store.Run, payload *ClaimPayload) error {
	if s.txBeginner == nil {
		return errClaimRecoveryNoTx
	}
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	current, err := q.GetWorkerForUpdate(ctx, worker.ID)
	if err != nil {
		return err
	}
	if !slices.Contains(current.ProtocolCapabilities, capability.EvalGradeV1) || !workerSupportsRunProvider(current, run, run.EgressProfileID.Valid) {
		return ErrProviderLaneUnsupported
	}
	locked, err := q.GetRunByIDForUpdate(ctx, run.ID)
	if err != nil {
		return err
	}
	if locked.Harness != run.Harness || locked.ModelProviderID != run.ModelProviderID ||
		locked.ModelProviderRevision != run.ModelProviderRevision || locked.ModelProviderKeyMode != run.ModelProviderKeyMode ||
		locked.ModelProviderKeySecretID != run.ModelProviderKeySecretID || locked.ModelProviderKeyRev != run.ModelProviderKeyRev {
		return ErrProviderBindingStale
	}
	if !validOrganizationEvalClaim(locked, payload) {
		return errCredentialUnavailable
	}
	reason, err := s.lockedProviderRefusal(ctx, q, locked, payload.Secrets.Provider)
	if err != nil {
		return err
	}
	if reason != "" {
		return &providerClaimRefusal{Reason: reason}
	}
	// Issue #5115 D5/R1: the effort fence reuses the worker-row FOR UPDATE above (no new statement). The
	// binding passed lockedProviderRefusal, so its map is the locked run's frozen revision; a registration that
	// dropped provider_model_effort_v1 after assembly is refused before commit and settles as
	// reviewer_unavailable, no payload delivered.
	if bindingNeedsProviderEffort(payload.Secrets.Provider) && !workerAdvertisesProviderEffort(current.ProtocolCapabilities) {
		return ErrProviderLaneUnsupported
	}
	if _, err := readGradeClaim(ctx, q, worker, run.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) gradeProviderBinding(ctx context.Context, worker store.Worker, run store.Run, row store.GetClaimedEvalGradeRow) (*ClaimProviderBinding, error) {
	var pin struct {
		KeyID   *uuid.UUID `json:"provider_key_secret_id"`
		KeyRev  *int64     `json:"provider_key_rev"`
		KeyMode string     `json:"provider_key_mode"`
	}
	if err := json.Unmarshal(row.GradeConfig, &pin); err != nil {
		return nil, err
	}
	// A new pin records its mode; only a legacy per-user-key pin, frozen before the organization mode existed, has none.
	if pin.KeyMode == "" {
		pin.KeyMode = providerKeyModeUser
	}
	if pin.KeyID == nil || pin.KeyRev == nil || run.ModelProviderKeySecretID != pgconv.UUID(*pin.KeyID) ||
		!run.ModelProviderKeyRev.Valid || run.ModelProviderKeyRev.Int64 != *pin.KeyRev ||
		run.ModelProviderKeyMode.String != pin.KeyMode {
		return nil, ErrProviderBindingStale
	}
	binding, err := s.assembleProviderBinding(ctx, worker, run)
	if errors.Is(err, errProviderEffortCapabilityMissing) {
		// Issue #5115 D5: settles as reviewer_unavailable (assembleGradeClaim) like every lane refusal. A
		// requeue is not available to a grade: readGradePayload requires ClaimGeneration == 1, so a requeued
		// grade could never be claimed again.
		return nil, ErrProviderLaneUnsupported
	}
	if err != nil {
		return nil, err
	}
	endpoint, allowed := s.providerAllow(row.Endpoint)
	if !allowed || endpoint != binding.BaseURL {
		return nil, ErrProviderBindingStale
	}
	return binding, nil
}

func (s *Service) bindGradeVendor(ctx context.Context, worker store.Worker, run store.Run, row store.GetClaimedEvalGradeRow, payload *ClaimPayload) error {
	readers, ok := s.q.(evalVendorCredentialReader)
	if !ok {
		return errors.New("eval grade vendor credential reader unavailable")
	}
	switch run.Harness {
	case harnessClaude:
		if err := verifyGradeVendor(ctx, readers, row, run.UserID, run.Harness, run.CredentialOverrideSecretID); err != nil {
			return err
		}
		token, err := secretopen.OpenByIDOfKind(ctx, s.q, s.vlt, s.box, run.UserID, uuid.UUID(run.CredentialOverrideSecretID.Bytes), store.KindAnthropicToken)
		switch {
		case err == nil:
			defer clear(token)
			payload.Secrets.AnthropicOAuthToken = string(token)
		case errors.Is(err, secretopen.ErrNoSecret), errors.Is(err, secretopen.ErrUndecryptable):
			return errCredentialUnavailable
		case errors.Is(err, secretopen.ErrVaultLocked):
			return errVaultLocked
		default:
			return err
		}
	case harnessCodex:
		q, ok := s.codexStore()
		if !ok {
			return errCodexStoreUnavailable
		}
		if err := verifyGradeVendor(ctx, readers, row, run.UserID, run.Harness, run.CodexSecretID); err != nil {
			return err
		}
		plaintext, hash := mintCodexCapability()
		epoch, err := q.SetRunCodexClaimCapability(ctx, store.SetRunCodexClaimCapabilityParams{
			Hash: hash, ID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration,
		})
		if err != nil {
			return err
		}
		payload.EvalGrade.CodexCapability = formatCodexCapability(epoch, plaintext)
		payload.EvalGrade.CodexAuthMode = run.CodexAuthMode.String
	default:
		return ErrNoCredentialForHarness
	}
	return nil
}

func authorizeGradeCodexRelease(ctx context.Context, q codexAuthzStore, wkr store.Worker, runID uuid.UUID, row store.GetRunCodexAuthContextRow, scope CodexOpScope) error {
	if scope != ScopeReleaseAccessToken {
		return ErrCodexScopeNotApplicable
	}
	grade, err := readGradeClaim(ctx, q, wkr, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCodexRunNotActivelyClaimed
	}
	if err != nil {
		return err
	}
	reader, ok := q.(evalVendorCredentialReader)
	if !ok {
		return ErrCodexRunNotBound
	}
	return verifyGradeVendor(ctx, reader, grade, wkr.UserID, harnessCodex, row.CodexSecretID)
}
