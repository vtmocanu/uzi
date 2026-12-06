package workersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const reasonNoEvalTrialCapableWorker = "no worker that supports eval trials is online"

// reasonNoEvalTrialReclaimWorker names eval_trial_reclaim_v1 (issue #4900): the organization-funded trial's
// claim can be released and reclaimed, which only a worker with that capability accepts.
const reasonNoEvalTrialReclaimWorker = "no worker that supports eval trial reclaim (eval_trial_reclaim_v1) is online"

// evalTrialNeedsReclaim reports whether an eval trial's claim requires eval_trial_reclaim_v1: it is
// organization-funded (operator_key) or the claim in question is already a reclaim.
func evalTrialNeedsReclaim(keyMode pgtype.Text, reclaim bool) bool {
	return reclaim || (keyMode.Valid && keyMode.String == providerKeyModeOperator)
}

// EvalProviderBaseURLAllowed applies the same operator allowlist used at claim.
func (s *Service) EvalProviderBaseURLAllowed(baseURL string) bool {
	_, allowed := s.providerAllow(baseURL)
	return allowed
}

func (s *Service) evalTrialClaim(ctx context.Context, runID uuid.UUID) (*ClaimEvalTrial, error) {
	q, ok := s.q.(interface {
		GetEvalTrialByRun(context.Context, pgtype.UUID) (store.EvalTrial, error)
	})
	if !ok {
		return nil, errors.New("eval trial claim store unavailable")
	}
	trial, err := q.GetEvalTrialByRun(ctx, pgconv.UUID(runID))
	if err != nil {
		return nil, fmt.Errorf("read eval trial claim: %w", err)
	}
	if trial.Status != "running" || trial.BaseSha == "" || !trial.WallDeadlineAt.Valid {
		return nil, errors.New("eval trial claim requires an active trial with a pinned base and deadline")
	}
	return &ClaimEvalTrial{BaseSHA: trial.BaseSha, WallDeadlineAt: trial.WallDeadlineAt.Time.UTC()}, nil
}

const evalClaudeAuthMode = "oauth"

// EvalVendorCredential identifies the owner alias selected for an eval draft.
type EvalVendorCredential struct {
	SecretID      uuid.UUID
	AuthMode      string
	EnablementRev int64
}

// ResolveEvalVendorCredential selects a vendor alias under the owner's shared
// secret-mutation lock. The draft retains the result across all its trials.
func (s *Service) ResolveEvalVendorCredential(ctx context.Context, q *store.Queries, ownerID uuid.UUID, harness Harness) (EvalVendorCredential, error) {
	var binding EvalVendorCredential
	switch harness {
	case HarnessClaude:
		meta, err := q.GetDefaultUserSecretMeta(ctx, store.GetDefaultUserSecretMetaParams{UserID: ownerID, Kind: store.KindAnthropicToken})
		if errors.Is(err, pgx.ErrNoRows) {
			return binding, ErrNoCredentialForHarness
		}
		if err != nil {
			return binding, err
		}
		binding.SecretID, binding.AuthMode = meta.ID, evalClaudeAuthMode
	case HarnessCodex:
		mode, err := q.GetUserCodexAccountMode(ctx, ownerID)
		if err != nil {
			return binding, err
		}
		var choice codexCredentialChoice
		var usable bool
		if mode == codexAccountModeAuto {
			withinBudget, budgetErr := q.EvalCodexPoolWithinBudget(ctx, ownerID)
			if budgetErr != nil {
				return binding, budgetErr
			}
			if !withinBudget.Valid || !withinBudget.Bool {
				return binding, ErrNoCredentialForHarness
			}
			choice, usable, err = s.resolveUsableCodexCredential(ctx, ownerID, q)
		} else {
			// A concurrent mode change cannot make the default path scan a pool
			// that did not pass the draft's bounded check.
			choice, usable, err = s.resolveDefaultCodexCredential(ctx, ownerID, q)
		}
		if err != nil {
			return binding, err
		}
		if !usable {
			return binding, ErrNoCredentialForHarness
		}
		if choice.Select == codexChoicePool {
			pick, err := s.selectCodexPoolAlias(ctx, q, ownerID, nil)
			if err != nil {
				return binding, err
			}
			pick, err = s.fenceCodexPoolAlias(ctx, q, ownerID, pick)
			if err != nil {
				return binding, err
			}
			choice.SecretID = pick.AliasID
		}
		binding.SecretID, binding.AuthMode = choice.SecretID, choice.AuthMode
	default:
		return binding, ErrNoCredentialForHarness
	}
	rev, err := evalVendorEnablement(ctx, q, ownerID, string(harness), binding.SecretID, binding.AuthMode)
	binding.EnablementRev = rev
	return binding, err
}

type evalVendorCredentialReader interface {
	GetSecretEnablement(context.Context, store.GetSecretEnablementParams) (store.GetSecretEnablementRow, error)
	GetCodexCredentialState(context.Context, store.GetCodexCredentialStateParams) (store.CodexCredentialState, error)
}

func evalVendorEnablement(ctx context.Context, q evalVendorCredentialReader, ownerID uuid.UUID, harness string, id uuid.UUID, mode string) (int64, error) {
	meta, err := q.GetSecretEnablement(ctx, store.GetSecretEnablementParams{ID: id, UserID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoCredentialForHarness
	}
	if err != nil {
		return 0, err
	}
	if meta.DisabledAt.Valid {
		return 0, ErrNoCredentialForHarness
	}
	switch harness {
	case harnessClaude:
		if mode != evalClaudeAuthMode || meta.Kind != store.KindAnthropicToken {
			return 0, ErrNoCredentialForHarness
		}
	case harnessCodex:
		if codexCheckKindMode(mode, meta.Kind) != nil {
			return 0, ErrNoCredentialForHarness
		}
		state, err := q.GetCodexCredentialState(ctx, store.GetCodexCredentialStateParams{UserSecretID: id, UserID: ownerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrNoCredentialForHarness
		}
		if err != nil {
			return 0, err
		}
		if (mode == codexAuthModeSubscription && (state.Status != codexStatusLinked || !state.ProviderAccountID.Valid)) ||
			(mode == codexAuthModeAPIKey && state.Status != "static") {
			return 0, ErrNoCredentialForHarness
		}
	default:
		return 0, ErrNoCredentialForHarness
	}
	return meta.EnablementRev, nil
}

func checkEvalVendorCredential(ctx context.Context, q evalVendorCredentialReader, ownerID uuid.UUID, c store.EvalCandidate) error {
	if !c.VendorSecretID.Valid || !c.VendorAuthMode.Valid || !c.VendorEnablementRev.Valid {
		return ErrNoCredentialForHarness
	}
	rev, err := evalVendorEnablement(ctx, q, ownerID, c.Harness, uuid.UUID(c.VendorSecretID.Bytes), c.VendorAuthMode.String)
	if err != nil {
		return err
	}
	if rev != c.VendorEnablementRev.Int64 {
		return ErrNoCredentialForHarness
	}
	return nil
}

// BindEvalVendorCredential binds a newly admitted trial run under the owner's
// shared secret-mutation lock, using only the alias saved with the candidate.
func (s *Service) BindEvalVendorCredential(ctx context.Context, q *store.Queries, ownerID, runID uuid.UUID, c store.EvalCandidate) error {
	if err := checkEvalVendorCredential(ctx, q, ownerID, c); err != nil {
		return err
	}
	if c.Harness == harnessCodex {
		return s.freezeCodexBinding(ctx, q, ownerID, runID, uuid.UUID(c.VendorSecretID.Bytes), c.VendorAuthMode.String)
	}
	n, err := q.SetRunCredentialOverride(ctx, store.SetRunCredentialOverrideParams{
		ID: runID, UserID: ownerID, Mode: pgconv.TextOrNull(BindModePinned), SecretID: c.VendorSecretID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("pin eval Claude credential: wrote %d rows, want 1", n)
	}
	return nil
}

type evalVendorClaimReader interface {
	evalVendorCredentialReader
	GetEvalCandidateByRunForOwner(context.Context, store.GetEvalCandidateByRunForOwnerParams) (store.EvalCandidate, error)
}

var errEvalVendorBindingStale = fmt.Errorf("%w: eval vendor binding stale", errCredentialUnavailable)

func checkEvalVendorClaim(ctx context.Context, q evalVendorClaimReader, run store.Run) error {
	candidate, err := q.GetEvalCandidateByRunForOwner(ctx, store.GetEvalCandidateByRunForOwnerParams{
		RunID: pgconv.UUID(run.ID), OwnerUserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errEvalVendorBindingStale
	}
	if err != nil {
		return err
	}
	if candidate.ProviderID.Valid || run.Harness != candidate.Harness {
		return errEvalVendorBindingStale
	}
	if run.Harness == harnessClaude && (!run.CredentialOverrideMode.Valid || run.CredentialOverrideMode.String != BindModePinned ||
		run.CredentialOverrideSecretID != candidate.VendorSecretID) {
		return errEvalVendorBindingStale
	}
	if run.Harness == harnessCodex && (run.CodexSecretID != candidate.VendorSecretID || run.CodexAuthMode != candidate.VendorAuthMode) {
		return errEvalVendorBindingStale
	}
	err = checkEvalVendorCredential(ctx, q, run.UserID, candidate)
	if errors.Is(err, ErrNoCredentialForHarness) {
		return errEvalVendorBindingStale
	}
	if err == nil && run.Harness == harnessClaude && run.AnthropicSecretID.Valid && run.AnthropicSecretID != candidate.VendorSecretID {
		return errEvalVendorBindingStale
	}
	return err
}

// errEvalDefinitionContended marks a 55P03 from the operator definition fence of checkEvalProviderClaim,
// the one contention finishRunClaim answers with a release of the undelivered claim (issue #4900).
var errEvalDefinitionContended = errors.New("eval operator definition fence contended")

func checkEvalProviderClaim(ctx context.Context, q *store.Queries, run store.Run) error {
	c, err := q.GetEvalCandidateByRunForOwner(ctx, store.GetEvalCandidateByRunForOwnerParams{
		RunID: pgconv.UUID(run.ID), OwnerUserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEvalConfigurationInvalidated
	}
	if err != nil {
		return err
	}
	if !c.ProviderID.Valid || run.Harness != c.Harness ||
		run.ModelProviderID != c.ProviderID || run.ModelProviderRevision != c.ProviderRevision ||
		run.ModelProviderKeyMode != c.ProviderKeyMode || run.ModelProviderKeySecretID != c.ProviderKeySecretID ||
		run.ModelProviderKeyRev != c.ProviderKeyRev {
		return ErrEvalConfigurationInvalidated
	}
	providerID := uuid.UUID(c.ProviderID.Bytes)
	// The frozen key mode (equal on the run and the candidate after the compare above) picks the definition
	// fence. LockModelProviderForShare admits only the owner's own or a shared per-user-key definition, so it
	// reads an organization-funded definition as missing: the operator arm below takes its own fence.
	switch c.ProviderKeyMode.String {
	case providerKeyModeUser:
		provider, lockErr := q.LockModelProviderForShare(ctx, store.LockModelProviderForShareParams{
			ID: providerID, OwnerUserID: run.UserID,
		})
		if errors.Is(lockErr, pgx.ErrNoRows) || (lockErr == nil && provider.RetiredAt.Valid) {
			return ErrEvalConfigurationInvalidated
		}
		return lockErr
	case providerKeyModeOperator:
		// The definition row is taken FOR SHARE NOWAIT under the run lock the finisher holds. A held row
		// (an admin edit, revoke or key write in flight) is 55P03, which is returned as is and never
		// mapped to a configuration invalidation: finishRunClaim retries the whole transaction on it, and a
		// busy definition must not fail the trial.
		def, lockErr := q.LockOperatorBindingDefinitionForShareNowait(ctx, providerID)
		if errors.Is(lockErr, pgx.ErrNoRows) {
			return ErrEvalConfigurationInvalidated
		}
		if isLockNotAvailable(lockErr) {
			// Tagged so finishRunClaim can tell this fence from every other 55P03 source once its retries
			// are spent (releaseContendedEvalClaim); isLockNotAvailable still sees through the wrap.
			return fmt.Errorf("%w: %w", errEvalDefinitionContended, lockErr)
		}
		if lockErr != nil {
			return lockErr
		}
		// The grant is read after the fence, in its own statement, so a revoke either committed first and
		// is seen here, or waits for this claim decision.
		granted, grantErr := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{
			ProviderID: providerID, UserID: run.UserID,
		})
		if errors.Is(grantErr, pgx.ErrNoRows) {
			return ErrEvalConfigurationInvalidated
		}
		if grantErr != nil {
			return grantErr
		}
		// An owner who is not granted passes this check on purpose: the claim then settles with the refusal
		// of the assembly or of lockedProviderRefusal (a changed binding first, otherwise
		// provider_not_granted), so the definition's retirement is never disclosed to a recipient who lost
		// access.
		if granted && def.RetiredAt.Valid {
			return ErrEvalConfigurationInvalidated
		}
		return nil
	default:
		return ErrEvalConfigurationInvalidated
	}
}
