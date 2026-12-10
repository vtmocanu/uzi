package workersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// pgOverrideMode / pgOverrideSecretID convert a *CredentialOverride (nil = inherit) to
// the two nullable override columns the Create*Run inserts and the schedule producers
// write (PRD #1247). A nil override, or an override with an empty mode, yields NULL/NULL
// — byte-identical to a pre-#1247 run.
func pgOverrideMode(o *CredentialOverride) pgtype.Text {
	if o == nil {
		return pgtype.Text{}
	}
	return pgconv.TextOrNull(o.Mode)
}

func pgOverrideSecretID(o *CredentialOverride) pgtype.UUID {
	if o == nil {
		return pgtype.UUID{}
	}
	return pgconv.UUIDPtr(o.SecretID)
}

// CredentialOverride is the per-run Anthropic credential choice (PRD #1247 M1, D1),
// threaded through the Create*Run methods and (in M4/M6) written by the switch verb and
// the schedule producers. A nil *CredentialOverride means INHERIT the worker binding —
// today's behaviour, back-compat by construction — so every M1 caller passes nil and
// behaviour is byte-identical until M2/M6 wire real user input.
//
// Mode is one of the three stored modes (pinned/auto/default), mirroring migration
// 00233's runs.credential_override_mode CHECK; SecretID is set ONLY for a pinned
// override and is the caller's own anthropic_token id. "inherit" is not a stored mode —
// it is expressed as a nil *CredentialOverride (both columns NULL).
type CredentialOverride struct {
	Mode     string
	SecretID *uuid.UUID
}

// The credential-override request modes accepted by the one validator (PRD #1247, D5).
// The first three are the stored modes; "inherit" clears both columns (a nil override).
const (
	CredentialOverrideModePinned  = BindModePinned  // "pinned"
	CredentialOverrideModeAuto    = BindModeAuto    // "auto"
	CredentialOverrideModeDefault = BindModeDefault // "default"
	CredentialOverrideModeInherit = "inherit"
)

// The typed refusals the one validator returns, which the handler layer (M2/M4/M6) maps
// to HTTP statuses. They are the D6/D9/D10 "refuse on a fact" set:
//
//   - ErrCredentialOverrideSecretNotFound → 404: a pinned override whose secret id is not
//     the caller's own user_secrets row of kind anthropic_token (foreign, deleted, or
//     wrong kind). Same shape as a foreign token id anywhere else.
//   - ErrCredentialOverrideLaneNotSwitchable → 409: a chat/judge/self_improve run (D10) —
//     their ladders would ignore an override, so a silently accepted write would
//     misreport intent.
//   - ErrCredentialOverrideHarnessUnsupported → 422: a run/schedule whose effective
//     harness is codex (D9) — the switch keeps the harness, and Codex is a separate
//     runtime; the unsupported case is an explicit error, not a silent no-op.
//   - ErrCredentialOverridePinnedNeedsSecret → 400: a pinned mode with no secret id.
//   - ErrCredentialOverrideInvalidMode → 400: a mode outside the closed set.
var (
	ErrCredentialOverrideSecretNotFound     = errors.New("credential override token not found")
	ErrCredentialOverrideLaneNotSwitchable  = errors.New("credential override lane not switchable")
	ErrCredentialOverrideHarnessUnsupported = errors.New("credential override unsupported on codex harness")
	ErrCredentialOverridePinnedNeedsSecret  = errors.New("credential override pinned mode requires a token")
	ErrCredentialOverrideInvalidMode        = errors.New("invalid credential override mode")
	// ErrCredentialOverrideProviderSource (PRD #4320 D8): the run's source is a model
	// provider, whose run uses the provider key, so a vendor credential override is refused. It
	// wraps ErrCredentialOverrideHarnessUnsupported, so every consumer that already refuses that
	// keeps refusing; the handler adds the provider wording.
	ErrCredentialOverrideProviderSource = fmt.Errorf("%w: the source is a model provider; its runs use the provider key", ErrCredentialOverrideHarnessUnsupported)
)

// refuseOverrideForProviderOwner refuses a vendor credential override when the owner selected a
// Claude provider source (usable or not): the create is a provider run or refuses outright, never
// a vendor run carrying an override. q is asserted for the source read; a surface that cannot read
// the source fails closed (an error, never nil), so an override never rides an unchecked owner.
func refuseOverrideForProviderOwner(ctx context.Context, q any, userID uuid.UUID) error {
	r, ok := q.(engineProviderSourceReader)
	if !ok {
		return errors.New("credential override: the query surface cannot read the provider source")
	}
	row, err := r.GetUserProviderSource(ctx, store.GetUserProviderSourceParams{ID: userID, Engine: "claude"})
	if err != nil {
		return fmt.Errorf("credential override: provider source: %w", err)
	}
	if row.ProviderID.Valid {
		return ErrCredentialOverrideProviderSource
	}
	return nil
}

// ErrCredentialDisabled is the D5 refusal (PRD #1732): a NEW explicit assignment named a
// credential the owner has disabled. Every explicit-assignment path returns it BEFORE its
// write, and the handlers map it to 409 with this message, which names where to fix it. The
// worker binding and the Judge opt-in plus binding read the credential under the user's secret
// mutation lock, in the transaction that writes. The per-run override at create, set-token
// (every writing arm, the reassignment of a held run included) and a schedule fire's stored pin
// are validated by a plain read, then re-read under a share lock in the writing transaction
// (lockPinnedOverrideEnabled), so a disable committing between the two is refused too.
// Schedule create/edit pins are validated by the plain read only: a disable racing that write
// leaves a stored pin, which the fire's own check turns into the credential_disabled skip.
// Stored pins are never refused retroactively: the work they drive waits on credential_disabled
// instead (D2). A schedule fire whose stored pin is disabled records the credential_disabled
// skip from the same sentinel.
var ErrCredentialDisabled = errors.New("credential is disabled; enable it in Settings")

// checkStoredOverrideEnabled is the fire-time check of a schedule's STORED pin (PRD #1732 D2):
// the columns were validated at create/edit and are written as-is, but a pin disabled since
// must not start a run on it. It returns ErrCredentialDisabled (the scheduler records the
// credential_disabled skip) for a disabled pin, and nil otherwise; a pin whose credential was
// deleted keeps today's behaviour (the FK nulled it, so it inherits).
func checkStoredOverrideEnabled(ctx context.Context, q credentialSecretMetaReader, userID uuid.UUID, o *CredentialOverride) error {
	return checkStoredOverride(ctx, q, userID, o, true)
}

func checkStoredOverride(ctx context.Context, q credentialSecretMetaReader, userID uuid.UUID, o *CredentialOverride, refuseProvider bool) error {
	if refuseProvider && o != nil {
		// PRD #4320 D8: a stored override (a schedule's) never rides a provider-sourced owner's run.
		if err := refuseOverrideForProviderOwner(ctx, q, userID); err != nil {
			return err
		}
	}
	if o == nil || o.Mode != CredentialOverrideModePinned || o.SecretID == nil {
		return nil
	}
	meta, err := q.GetUserSecretMetaByIDOfKind(ctx, store.GetUserSecretMetaByIDOfKindParams{
		ID: *o.SecretID, UserID: userID, Kind: store.KindAnthropicToken,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("stored credential override lookup: %w", err)
	case meta.Disabled:
		return ErrCredentialDisabled
	}
	return nil
}

// CheckStoredCredentialOverrideEnabled strictly checks a stored schedule override,
// preserving lookup errors so the scheduler can retry an unreadable pin.
func (s *Service) CheckStoredCredentialOverrideEnabled(ctx context.Context, userID uuid.UUID, o *CredentialOverride) error {
	return s.CheckStoredScheduleCredentialOverride(ctx, userID, o, false)
}

// CheckStoredScheduleCredentialOverride preserves lookup errors when checking a
// stored pin. Vendor-only schedules use the vendor ladder even for owners who
// selected an account-level model provider.
func (s *Service) CheckStoredScheduleCredentialOverride(ctx context.Context, userID uuid.UUID, o *CredentialOverride, vendorOnly bool) error {
	return checkStoredOverride(ctx, s.q, userID, o, !vendorOnly)
}

// ScheduleCredentialDisabled is the scheduler's read-only pre-fire check of a schedule's stored
// choices (PRD #1732 D2/D15), made before the fire touches the forge. It returns
// ErrCredentialDisabled when the stored pin o names a disabled token, ErrHarnessCredentialDisabled
// when the pinned harness explicit has credentials but none enabled, and nil otherwise. A lookup
// error, or any other harness refusal, also answers nil: the fire's own in-transaction checks
// still decide those, so this check never refuses on a fact it could not read.
func (s *Service) ScheduleCredentialDisabled(ctx context.Context, userID uuid.UUID, o *CredentialOverride, explicit *Harness) error {
	return s.ScheduleCredentialDisabledForChoice(ctx, userID, o, explicit, false)
}

// ScheduleCredentialDisabledForChoice checks for a disabled stored credential
// before fire, using vendor-only harness resolution for a vendor-only schedule.
func (s *Service) ScheduleCredentialDisabledForChoice(ctx context.Context, userID uuid.UUID, o *CredentialOverride, explicit *Harness, vendorOnly bool) error {
	if err := s.CheckStoredScheduleCredentialOverride(ctx, userID, o, vendorOnly); errors.Is(err, ErrCredentialDisabled) {
		return err
	}
	q, ok := s.harnessStore()
	if explicit == nil || !ok {
		return nil
	}
	if _, err := s.resolveRunHarnessMode(ctx, userID, explicit, q, vendorOnly); errors.Is(err, errHarnessCredentialDisabled) || errors.Is(err, errCodexPoolUnavailable) {
		return err
	}
	return nil
}

// ResolveCredentialOverride is the pool-bound exported entry to override validation
// (PRD #1247 M2). Callers with explicit queries use ResolveCredentialOverrideOn instead.
// Both delegate to the same validator. This wrapper performs
// no work of its own beyond delegating — the validation, the D9/D10 refusals and the
// column resolution all live in the one validator — and returns the same resolved
// *CredentialOverride (nil = inherit) or one of the exported typed refusals the handler
// maps to HTTP statuses (404/409/422/400). Schedule create/edit use the explicit-query
// ResolveCredentialOverrideOn wrapper (M6); run set-token
// calls validateCredentialOverride in-package, and createRun calls validateCredentialOverrideOn
// with its transaction's queries.
func (s *Service) ResolveCredentialOverride(ctx context.Context, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return s.validateCredentialOverride(ctx, userID, kind, harness, mode, secretID)
}

// ResolveCredentialOverrideOn keeps credential metadata reads on the caller's query
// surface, including a schedule edit's transaction, rather than borrowing from the pool.
func (s *Service) ResolveCredentialOverrideOn(ctx context.Context, q *store.Queries, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideOn(ctx, q, userID, kind, harness, mode, secretID)
}

// ResolveVendorScheduleCredentialOverrideOn validates a schedule override on q
// while bypassing the account provider source for a vendor-only choice.
func (s *Service) ResolveVendorScheduleCredentialOverrideOn(ctx context.Context, q *store.Queries, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideCore(ctx, q, userID, kind, harness, mode, secretID, false)
}

// validateCredentialOverride is the pool-bound entry to the validator every Anthropic override
// write runs through, validateCredentialOverrideOn (PRD #1247 M1) — at run create (which
// calls validateCredentialOverrideOn directly on its transaction, issue #1626), run approve
// --token, Claude run set-token, and schedule create/edit (the handlers wire it in M2/M4/M6; M1 provides the function and its
// tests). It answers "may this run/schedule carry this override, and what columns does
// it write?" and returns the resolved *CredentialOverride (nil = inherit ⇒ clear both
// columns) or one of the typed refusals above.
//
// kind is the run/schedule LANE, harness its effective harness (runs.harness /
// run_schedules.harness, else users.default_harness — the caller resolves it), mode the
// requested mode ("pinned"/"auto"/"default"/"inherit"), and secretID the pinned target.
//
// Check order — lane (409) → harness (422) → mode (404/400) — is deliberate: a lane that
// is fundamentally not switchable, or a harness the switch cannot serve, is refused
// before the per-mode secret lookup, so even an `inherit` on a judge lane or a codex run
// is refused rather than silently clearing (D10/D9). The 404 secret check runs only for
// a pinned request, the only mode that names a credential.
func (s *Service) validateCredentialOverride(ctx context.Context, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideOn(ctx, s.q, userID, kind, harness, mode, secretID)
}

// ResolveVendorIssueCredentialOverride validates a vendor-only issue preview's override.
func (s *Service) ResolveVendorIssueCredentialOverride(ctx context.Context, userID uuid.UUID, harness Harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideCore(ctx, s.q, userID, runkind.Issue, string(harness), mode, secretID, false)
}

// validateRunSwitchOverride is the live-switch validation of SetRunCredential: the same validator
// without the create-time provider-owner refusal (see validateCredentialOverrideCore).
func (s *Service) validateRunSwitchOverride(ctx context.Context, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideCore(ctx, s.q, userID, kind, harness, mode, secretID, false)
}

// credentialSecretMetaReader is the one read the validator makes (the pinned-mode secret
// lookup), so a caller already inside a transaction can pass its tx-bound Store.
type credentialSecretMetaReader interface {
	GetUserSecretMetaByIDOfKind(ctx context.Context, arg store.GetUserSecretMetaByIDOfKindParams) (store.GetUserSecretMetaByIDOfKindRow, error)
}

// validateCredentialOverrideOn is validateCredentialOverride with the secret lookup read
// through q rather than the pool. createRun's insert closure (issue #1626) passes its
// tx-bound Store so the pinned lookup does not take a second pool connection while the
// closure holds the run-branch advisory lock.
func validateCredentialOverrideOn(ctx context.Context, q credentialSecretMetaReader, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID) (*CredentialOverride, error) {
	return validateCredentialOverrideCore(ctx, q, userID, kind, harness, mode, secretID, true)
}

// credentialOverrideLaneRefusal is the lane half of the validator, pure over the run kind: chat,
// judge, self_improve and job runs follow their own ladders and are not switchable (D10).
func credentialOverrideLaneRefusal(kind string) error {
	switch kind {
	case runkind.Chat, runkind.Judge, runkind.SelfImprove, runkind.Job, runkind.EvalTrial, runkind.EvalHoldout:
		return fmt.Errorf("%w: %s", ErrCredentialOverrideLaneNotSwitchable, kind)
	}
	return nil
}

// validateCredentialOverrideCore is the one validator. refuseProvider (create, schedule and
// effective-settings callers) refuses every non-inherit override for an owner whose Claude source
// is a model provider (PRD #4320 D8); the live-switch caller (SetRunCredential) passes false and
// applies its own rule, because a vendor run of a provider-sourced owner may still be re-pointed
// at another vendor token (only the run's own binding and the `default` switch are refused).
func validateCredentialOverrideCore(ctx context.Context, q credentialSecretMetaReader, userID uuid.UUID, kind, harness, mode string, secretID *uuid.UUID, refuseProvider bool) (*CredentialOverride, error) {
	// D10: chat, judge and self_improve follow their own ladders and are not switchable; a job
	// (PRD #1908 D-E) resolves its credential as its owner via the worker-binding ladder, never a pin.
	if err := credentialOverrideLaneRefusal(kind); err != nil {
		return nil, err
	}
	// D9: a Codex run/schedule cannot carry an Anthropic-only override; the switch keeps
	// the harness and no cross-harness resume exists (a later PRD lifts this).
	if harness == harnessCodex {
		return nil, ErrCredentialOverrideHarnessUnsupported
	}
	if refuseProvider && mode != CredentialOverrideModeInherit {
		// PRD #4320 D8: no vendor override for a provider-sourced owner (create --token, a
		// per-run or per-schedule pin, the effective-settings preview). Inherit clears and stays legal.
		if err := refuseOverrideForProviderOwner(ctx, q, userID); err != nil {
			return nil, err
		}
	}
	switch mode {
	case CredentialOverrideModeInherit:
		// Clears both columns (D5). A nil override is exactly that: NULL mode, NULL id.
		return nil, nil
	case CredentialOverrideModeAuto:
		return &CredentialOverride{Mode: CredentialOverrideModeAuto}, nil
	case CredentialOverrideModeDefault:
		return &CredentialOverride{Mode: CredentialOverrideModeDefault}, nil
	case CredentialOverrideModePinned:
		if secretID == nil {
			return nil, ErrCredentialOverridePinnedNeedsSecret
		}
		// 404: the secret must be the caller's OWN anthropic_token. The kind-scoped
		// owner-scoped lookup returns pgx.ErrNoRows for a foreign id, a deleted id, or a
		// wrong-kind id alike — the same "unavailable" fact a foreign id produces at open.
		meta, err := q.GetUserSecretMetaByIDOfKind(ctx, store.GetUserSecretMetaByIDOfKindParams{
			ID:     *secretID,
			UserID: userID,
			Kind:   store.KindAnthropicToken,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, ErrCredentialOverrideSecretNotFound
			}
			return nil, fmt.Errorf("credential override token lookup: %w", err)
		}
		// PRD #1732 D5: a new explicit pin onto a disabled token is refused (409), never
		// stored to wait. Existing stored pins are not re-validated here.
		if meta.Disabled {
			return nil, ErrCredentialDisabled
		}
		id := *secretID
		return &CredentialOverride{Mode: CredentialOverrideModePinned, SecretID: &id}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrCredentialOverrideInvalidMode, mode)
	}
}
