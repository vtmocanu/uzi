package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/leadcfg"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_source.go is PRD #4320 M4 (module 4, "Selection"): the owner's engine provider source,
// its usability rules, the typed refusals, and the run-creation helpers (freeze, inherited
// re-check, model-map check) createRunAtomic composes. The api is the destination authority: the
// allowlist is read from Params, never from the worker.

// Typed refusals. Every one is a sentinel (errors.Is) so the handler maps it to its stable reason.
var (
	// ErrProviderSourceUnusable: the owner's engine provider source is set but cannot serve a run
	// (retired, URL no longer allowlisted, key missing or disabled). Never falls back to a vendor
	// credential or to the other engine. 409 provider_source_unusable.
	ErrProviderSourceUnusable = errors.New("provider_source_unusable")
	// ErrProviderLaneUnsupported: a cross-check checker whose engine is neither Claude nor Codex
	// (checkerLaneDecision), a checker create whose lead's frozen binding changed between the read and the
	// lock (the create closure's fail-closed fence), and a job created without a transaction (jobLaneNonAtomic
	// refuses a site-list job under a selected source); a checker under a selected source for its own engine
	// is provider-bound (Codex PRD #4574 M2, Claude PRD #4322 M2, whatever the lead's binding), as are a
	// Claude judge (PRD #4322 M1a), a Codex judge (PRD #4574 M1) and a Claude job, with or without a site
	// list (M1b, and M3 for a site-list job, which ErrProviderHostNotAdmittedIsolated gates). It is also the
	// claim-time refusal of a provider-bound run on a lane or worker that cannot carry it. 409
	// provider_lane_unsupported.
	ErrProviderLaneUnsupported = errors.New("provider_lane_unsupported")
	// ErrProviderHostNotAdmittedIsolated: a provider-bound site-list job whose frozen provider host is not an
	// operator-listed isolated provider host on port 443 (PRD #4322 M3, D41). At create it is a typed 409
	// with the create rolled back; at claim time it is the terminal failure_reason of the exact claim.
	// 409 provider_host_not_admitted_isolated.
	ErrProviderHostNotAdmittedIsolated = errors.New("provider_host_not_admitted_isolated")
	// ErrProviderModelUnmapped: a model the run would use is neither a mapped alias nor a mapped
	// target of the bound provider's model map. 409 provider_model_unmapped.
	ErrProviderModelUnmapped = errors.New("provider_model_unmapped")
	// ErrProviderBindingStale: a copied (inherited) binding's key was rotated, disabled or deleted
	// since the source run froze it. 409 provider_binding_stale.
	ErrProviderBindingStale = errors.New("provider_binding_stale")
	// ErrProviderDestinationNotAllowed: a copied binding's base URL is no longer on the operator
	// allowlist. 409 provider_destination_not_allowed.
	ErrProviderDestinationNotAllowed = errors.New("provider_destination_not_allowed")
	// ErrProviderNotGranted: a bound organization-funded definition is no longer granted to the run's
	// owner (PRD #4540 R10): the claim decisions park the run, inherited creation and promotion refuse.
	// 409 provider_not_granted.
	ErrProviderNotGranted = errors.New("provider_not_granted")
	// errProviderCreateRequiresTx: a provider-sourced creation needs the atomic transaction (the
	// freeze locks and the insert must share one). Fails closed rather than inserting non-atomically.
	errProviderCreateRequiresTx = errors.New("provider-sourced run creation requires an atomic transaction (no tx beginner wired)")
	// errProviderBindingMismatch is an internal invariant failure: the inserted row's binding does
	// not equal the resolution's. It exists so an insert closure that forgets to pass the five
	// binding params (sqlc.narg: unstamped = NULL = a silent vendor run) fails closed.
	errProviderBindingMismatch = errors.New("provider binding: inserted run does not carry the resolved binding")
)

// Reasons naming why a set source is unusable (the detail of ProviderSourceUnusableError).
const (
	SourceUnusableProviderMissing = "provider_missing"
	SourceUnusableRetired         = "retired"
	SourceUnusableBaseURL         = "base_url_not_allowed"
	SourceUnusableKeyMissing      = "key_missing"
	SourceUnusableKeyDisabled     = "key_disabled"
	SourceUnusableInvalid         = "provider_invalid"
	SourceUnusableBindingChanged  = "binding_changed"
	// SourceUnusableNotGranted: the selected definition is organization-funded and the owner is not (or no
	// longer) granted it (PRD #4540 D11, D15). The resolver reads nothing else about it.
	SourceUnusableNotGranted = "not_granted"
)

// ProviderSourceUnusableError carries the nonsecret reason. errors.Is(err, ErrProviderSourceUnusable).
type ProviderSourceUnusableError struct {
	ProviderID uuid.UUID
	Reason     string
	Named      bool
}

func (e *ProviderSourceUnusableError) Error() string {
	return fmt.Sprintf("%s: %s", ErrProviderSourceUnusable.Error(), e.Reason)
}

func (e *ProviderSourceUnusableError) Is(target error) bool {
	return target == ErrProviderSourceUnusable
}

// ProviderModelUnmappedError names the offending model. errors.Is(err, ErrProviderModelUnmapped).
type ProviderModelUnmappedError struct {
	Model string
	// Source says where the model came from ("run", "user default", "template <name>").
	Source string
}

func (e *ProviderModelUnmappedError) Error() string {
	return fmt.Sprintf("%s: model %q (%s) is not mapped by the provider", ErrProviderModelUnmapped.Error(), e.Model, e.Source)
}

func (e *ProviderModelUnmappedError) Is(target error) bool { return target == ErrProviderModelUnmapped }

// providerSource is a usable engine provider source: everything a run freezes.
type providerSource struct {
	Engine      string
	ProviderID  uuid.UUID
	Revision    int32
	BaseURL     string // the matched allowlist entry, the form a run is bound to
	AuthStyle   string
	ModelMap    providers.ModelMap
	KeySecretID uuid.UUID
	KeyRev      int64
	// Operator is set for an organization-funded run source (either engine): its key is the
	// custody row (OperatorKeyID, OperatorKeyRev), KeySecretID and KeyRev stay zero, and there is no personal
	// key.
	Operator       bool
	OperatorKeyID  uuid.UUID
	OperatorKeyRev int64
}

// ProviderSourceState is the three-way answer of the source resolution.
type ProviderSourceState int

const (
	// ProviderSourceNone: the requested engine has no selected provider; the whole vendor ladder applies.
	ProviderSourceNone ProviderSourceState = iota
	// ProviderSourceUsable: set and usable.
	ProviderSourceUsable
	// ProviderSourceUnusable: set but unusable; Reason says why.
	ProviderSourceUnusable
)

// ProviderSourceResult is the owner's engine provider source: none | usable | unusable(reason).
type ProviderSourceResult struct {
	State      ProviderSourceState
	ProviderID uuid.UUID
	Reason     string
	// Source is populated when State is ProviderSourceUsable.
	Source providerSource
}

// Set reports whether the owner selected a provider (usable or not).
func (r ProviderSourceResult) Set() bool { return r.State != ProviderSourceNone }

// Err is the typed refusal for an unusable result, nil otherwise.
func (r ProviderSourceResult) Err() error {
	if r.State != ProviderSourceUnusable {
		return nil
	}
	return &ProviderSourceUnusableError{ProviderID: r.ProviderID, Reason: r.Reason}
}

// ProviderAllowFunc maps a base URL to the allowlist entry it equals exactly (config.ProviderBaseURLAllowed).
type ProviderAllowFunc func(candidate string) (entry string, ok bool)

func providerKeyKind(engine string) string {
	if engine == providers.EngineCodex {
		return store.KindOpenAICompatibleKey
	}
	return store.KindAnthropicCompatibleKey
}

type engineProviderSourceReader interface {
	GetUserProviderSource(context.Context, store.GetUserProviderSourceParams) (store.GetUserProviderSourceRow, error)
}

func ResolveProviderSource(ctx context.Context, q engineProviderSourceReader, userID uuid.UUID, engine string, allow ProviderAllowFunc) (ProviderSourceResult, error) {
	if engine != providers.EngineClaude && engine != providers.EngineCodex {
		return ProviderSourceResult{}, fmt.Errorf("unsupported provider engine %q", engine)
	}
	row, err := q.GetUserProviderSource(ctx, store.GetUserProviderSourceParams{ID: userID, Engine: engine})
	if err != nil {
		return ProviderSourceResult{}, fmt.Errorf("%s provider source: %w", engine, err)
	}
	return EvaluateProviderSource(engine, row, allow), nil
}

func EvaluateProviderSource(engine string, row store.GetUserProviderSourceRow, allow ProviderAllowFunc) ProviderSourceResult {
	return evaluateProviderSource(engine, row, allow, false)
}

func evaluateProviderSource(engine string, row store.GetUserProviderSourceRow, allow ProviderAllowFunc, keyFirst bool) ProviderSourceResult {
	if engine != providers.EngineClaude && engine != providers.EngineCodex {
		return ProviderSourceResult{State: ProviderSourceUnusable, Reason: SourceUnusableInvalid}
	}
	if !row.ProviderID.Valid {
		return ProviderSourceResult{State: ProviderSourceNone}
	}
	pid := uuid.UUID(row.ProviderID.Bytes)
	unusable := func(reason string) ProviderSourceResult {
		return ProviderSourceResult{State: ProviderSourceUnusable, ProviderID: pid, Reason: reason}
	}
	if row.NotGranted {
		// A denied organization-funded selection: the read NULLed every metadata and key column, so this is the
		// whole answer (no URL, auth style, map or key fact exists to leak).
		return unusable(SourceUnusableNotGranted)
	}
	if !row.CurrentRevision.Valid {
		return unusable(SourceUnusableProviderMissing)
	}
	if row.RetiredAt.Valid {
		return unusable(SourceUnusableRetired)
	}
	if !row.Engine.Valid || row.Engine.String != engine || !row.BaseUrl.Valid || !row.AuthStyle.Valid {
		return unusable(SourceUnusableInvalid)
	}
	entry, allowed := "", false
	if !keyFirst {
		if allow != nil {
			entry, allowed = allow(row.BaseUrl.String)
		}
		if !allowed {
			return unusable(SourceUnusableBaseURL)
		}
	}
	operator := row.CredentialMode.Valid && row.CredentialMode.String == providerKeyModeOperator
	if operator {
		if !row.OperatorKeyID.Valid || !row.OperatorKeyRev.Valid {
			return unusable(SourceUnusableKeyMissing)
		}
		if row.OperatorKeyDisabledAt.Valid {
			return unusable(SourceUnusableKeyDisabled)
		}
	} else if !row.KeySecretID.Valid || !row.KeyKind.Valid || row.KeyKind.String != providerKeyKind(engine) ||
		!row.KeyProviderID.Valid || uuid.UUID(row.KeyProviderID.Bytes) != pid || !row.KeyEnablementRev.Valid {
		return unusable(SourceUnusableKeyMissing)
	}
	if !operator && row.KeyDisabledAt.Valid {
		return unusable(SourceUnusableKeyDisabled)
	}
	if keyFirst {
		if allow != nil {
			entry, allowed = allow(row.BaseUrl.String)
		}
		if !allowed {
			return unusable(SourceUnusableBaseURL)
		}
	}
	if providers.ValidateAuthStyle(row.AuthStyle.String) != nil {
		return unusable(SourceUnusableInvalid)
	}
	var mm providers.ModelMap
	if err := json.Unmarshal(row.ModelMap, &mm); err != nil || !row.Protocol.Valid || providers.ValidateProfile(engine, row.Protocol.String, row.AuthStyle.String, mm) != nil {
		return unusable(SourceUnusableInvalid)
	}
	src := providerSource{
		Engine:     engine,
		ProviderID: pid,
		Revision:   row.CurrentRevision.Int32,
		BaseURL:    entry,
		AuthStyle:  row.AuthStyle.String,
		ModelMap:   mm,
	}
	if operator {
		src.Operator = true
		src.OperatorKeyID, src.OperatorKeyRev = uuid.UUID(row.OperatorKeyID.Bytes), row.OperatorKeyRev.Int64
	} else {
		src.KeySecretID, src.KeyRev = uuid.UUID(row.KeySecretID.Bytes), row.KeyEnablementRev.Int64
	}
	return ProviderSourceResult{State: ProviderSourceUsable, ProviderID: pid, Source: src}
}

// providerAllow is the service's allowlist matcher (Params mirrors config's operator settings).
func (s *Service) providerAllow(candidate string) (string, bool) {
	return providers.MatchAllowed(s.p.ProviderAllowedBaseURLs, candidate, s.p.ProviderAllowLoopback)
}

// bindingParams are the five binding columns an insert closure passes; the zero value is a vendor
// run (all NULL).
type bindingParams struct {
	Choice     pgtype.Text
	ProviderID pgtype.UUID
	Revision   pgtype.Int4
	KeyMode    pgtype.Text
	KeySecret  pgtype.UUID
	KeyRev     pgtype.Int8
}

const (
	providerKeyModeUser = "user_key"
	// providerKeyModeOperator is the credential mode of an organization-funded definition.
	providerKeyModeOperator = "operator_key"
)

// bindingOf is the binding a resolution freezes: all NULL without a provider source. A per-user-key
// source freezes mode user_key with its key secret id and enablement revision; an organization-funded
// source freezes mode operator_key with the custody row id (model_provider_key_secret_id, a tagged
// identity and not a foreign key) and its key_rev (PRD #4540 R8). A source whose identity does not match
// its mode (an operator source without custody identity, or a user-key source without a key id) is
// never written as the other mode: its binding is all NULL, which verifyRunBinding then refuses against
// the run row as errProviderBindingMismatch, so nothing is inserted bound to the wrong authority.
func bindingOf(res resolvedHarness) bindingParams {
	if res.ProviderSource == nil {
		return bindingParams{Choice: res.ProviderChoice}
	}
	src := res.ProviderSource
	b := bindingParams{
		Choice:     res.ProviderChoice,
		ProviderID: pgconv.UUID(src.ProviderID),
		Revision:   pgtype.Int4{Int32: src.Revision, Valid: true},
	}
	switch {
	case src.Operator && src.OperatorKeyID != uuid.Nil && src.KeySecretID == uuid.Nil:
		b.KeyMode = pgtype.Text{String: providerKeyModeOperator, Valid: true}
		b.KeySecret = pgconv.UUID(src.OperatorKeyID)
		b.KeyRev = pgtype.Int8{Int64: src.OperatorKeyRev, Valid: true}
	case !src.Operator && src.KeySecretID != uuid.Nil && src.OperatorKeyID == uuid.Nil:
		b.KeyMode = pgtype.Text{String: providerKeyModeUser, Valid: true}
		b.KeySecret = pgconv.UUID(src.KeySecretID)
		b.KeyRev = pgtype.Int8{Int64: src.KeyRev, Valid: true}
	default:
		return bindingParams{}
	}
	return b
}

// bindingOfRun is the binding columns of an existing run row, copied verbatim (inherited mode).
func bindingOfRun(r store.Run) bindingParams {
	return bindingParams{
		Choice:     r.ProviderChoice,
		ProviderID: r.ModelProviderID,
		Revision:   r.ModelProviderRevision,
		KeyMode:    r.ModelProviderKeyMode,
		KeySecret:  r.ModelProviderKeySecretID,
		KeyRev:     r.ModelProviderKeyRev,
	}
}

func (b bindingParams) equalsRun(r store.Run) bool { return b == bindingOfRun(r) }

// providerBoundRun reports whether the run carries a provider binding.
func providerBoundRun(r store.Run) bool { return r.ModelProviderID.Valid }

// freezeProviderSource re-reads and re-validates the owner's source under the freeze locks: the
// per-user secret-mutation lock (shared) first, THEN the selected definition's row share lock
// (LockSelectedProviderForFreeze), the order every edit takes (edits hold the secret lock, then the
// definition row), so the two never cycle. A source that turned unusable, ungranted or changed since
// the pre-lock read is refused or replaced by what is committed now; a denied organization-funded
// selection is ProviderSourceUnusableError with reason not_granted.
func (s *Service) freezeProviderSource(ctx context.Context, tx store.DBTX, q *store.Queries, userID uuid.UUID, engines ...Harness) (providerSource, error) {
	engine := providers.EngineClaude
	if len(engines) > 0 {
		engine = string(engines[0])
	}
	if err := store.LockSecretMutationShared(ctx, tx, userID); err != nil {
		return providerSource{}, fmt.Errorf("provider freeze: secret lock: %w", err)
	}
	pre, err := q.GetUserProviderSource(ctx, store.GetUserProviderSourceParams{ID: userID, Engine: engine})
	if err != nil {
		return providerSource{}, fmt.Errorf("provider freeze: read source: %w", err)
	}
	if !pre.ProviderID.Valid {
		// Cleared since the resolution: the owner no longer has a provider; refuse rather than
		// freeze a binding the owner just removed or silently turn this into a vendor run.
		return providerSource{}, &ProviderSourceUnusableError{Reason: SourceUnusableProviderMissing}
	}
	if s.freezeAfterReadHook != nil {
		s.freezeAfterReadHook(ctx)
	}
	// The freeze lock reads by the selection's identity with no grant term (PRD #4540 R6): a revoke that
	// committed before this statement still locks the row, and the re-read below refuses it as not_granted.
	locked, err := q.LockSelectedProviderForFreeze(ctx, store.LockSelectedProviderForFreezeParams{UserID: userID, Engine: engine})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return providerSource{}, &ProviderSourceUnusableError{ProviderID: uuid.UUID(pre.ProviderID.Bytes), Reason: SourceUnusableProviderMissing}
		}
		return providerSource{}, fmt.Errorf("provider freeze: lock provider: %w", err)
	}
	// Re-read under the lock, in a separate statement: the definition row cannot be edited, revoked or
	// retired from here to the end of the tx, and the grant and key facts read now are the committed ones
	// (a revoke the lock waited for is seen by this statement under READ COMMITTED, which createRunAtomic
	// and createChatRunBound begin explicitly).
	row, err := q.GetUserProviderSource(ctx, store.GetUserProviderSourceParams{ID: userID, Engine: engine})
	if err != nil {
		return providerSource{}, fmt.Errorf("provider freeze: re-read source: %w", err)
	}
	if !row.ProviderID.Valid || uuid.UUID(row.ProviderID.Bytes) != locked.ID {
		return providerSource{}, &ProviderSourceUnusableError{Reason: SourceUnusableProviderMissing}
	}
	res := EvaluateProviderSource(engine, row, s.providerAllow)
	if res.State != ProviderSourceUsable {
		return providerSource{}, res.Err()
	}
	return res.Source, nil
}

// inheritProviderBinding re-validates a source run's binding for an inherited successor, WITHOUT
// consulting the owner's current source. It dispatches on the frozen key mode FIRST (PRD #4540 R6, R8): a
// user_key binding takes inheritUserKeyBinding, an operator_key binding inheritOperatorBinding, and an unset
// or unknown mode is stale and reads nothing.
func (s *Service) inheritProviderBinding(ctx context.Context, tx store.DBTX, q *store.Queries, src store.Run) (providerSource, error) {
	switch frozenBindingMode(src) {
	case providerKeyModeUser:
		return s.inheritUserKeyBinding(ctx, tx, q, src)
	case providerKeyModeOperator:
		return s.inheritOperatorBinding(ctx, tx, q, src)
	}
	return providerSource{}, fmt.Errorf("%w: the run's provider binding has no usable key mode", ErrProviderBindingStale)
}

// inheritUserKeyBinding is the per-user-key arm: the revision row still exists, the key row still is the
// bound anthropic_compatible_key of that provider with the frozen enablement_rev and is enabled, and the
// revision's URL is still allowlisted. Takes the shared secret-mutation lock first, so a
// concurrent rotation either precedes it (stale) or follows the successor's commit.
func (s *Service) inheritUserKeyBinding(ctx context.Context, tx store.DBTX, q *store.Queries, src store.Run) (providerSource, error) {
	if !src.ModelProviderID.Valid || !src.ModelProviderRevision.Valid || !src.ModelProviderKeySecretID.Valid || !src.ModelProviderKeyRev.Valid {
		return providerSource{}, errProviderBindingMismatch
	}
	if err := store.LockSecretMutationShared(ctx, tx, src.UserID); err != nil {
		return providerSource{}, fmt.Errorf("provider inherit: secret lock: %w", err)
	}
	pid := uuid.UUID(src.ModelProviderID.Bytes)
	rev, err := q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{
		ProviderID: pid, Revision: src.ModelProviderRevision.Int32, OwnerUserID: src.UserID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return providerSource{}, fmt.Errorf("%w: the bound revision no longer exists", ErrProviderBindingStale)
		}
		return providerSource{}, fmt.Errorf("provider inherit: read revision: %w", err)
	}
	entry, ok := s.providerAllow(rev.BaseUrl)
	if !ok {
		return providerSource{}, ErrProviderDestinationNotAllowed
	}
	key, err := q.GetProviderBindingKeyByID(ctx, store.GetProviderBindingKeyByIDParams{ID: uuid.UUID(src.ModelProviderKeySecretID.Bytes), UserID: src.UserID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return providerSource{}, fmt.Errorf("%w: the bound key no longer exists", ErrProviderBindingStale)
		}
		return providerSource{}, fmt.Errorf("provider inherit: read key: %w", err)
	}
	if key.Kind != providerKeyKind(src.Harness) || !key.ProviderID.Valid || uuid.UUID(key.ProviderID.Bytes) != pid ||
		key.DisabledAt.Valid || key.EnablementRev != src.ModelProviderKeyRev.Int64 {
		return providerSource{}, fmt.Errorf("%w: the bound key was rotated, disabled or replaced", ErrProviderBindingStale)
	}
	var mm providers.ModelMap
	if err := json.Unmarshal(rev.ModelMap, &mm); err != nil || providers.ValidateProfile(src.Harness, rev.Protocol, rev.AuthStyle, mm) != nil {
		return providerSource{}, errProviderBindingMismatch
	}
	return providerSource{
		Engine: src.Harness, ProviderID: pid, Revision: rev.Revision, BaseURL: entry, AuthStyle: rev.AuthStyle, ModelMap: mm,
		KeySecretID: uuid.UUID(src.ModelProviderKeySecretID.Bytes), KeyRev: src.ModelProviderKeyRev.Int64,
	}, nil
}

// inheritOperatorBinding is the organization-funded arm of inheritProviderBinding (PRD #4540 R6, R8, D19).
// Lock order, the consumer-gate-first order every inherited creation takes: the per-user secret lock
// (shared), then the definition row FOR SHARE (LockOperatorBindingDefinitionForInherit, held through the
// successor insert and the commit), then plain reads. A revoke, edit or rotation that already committed is
// seen by those reads (READ COMMITTED, which createRunAtomic and continueChatBound begin explicitly) and
// one still in flight is waited for. Refusal precedence, each decision after the one before it: identity
// (the frozen revision and custody row by identity: a miss, change, disabled key or changed key_rev is
// ErrProviderBindingStale), then the grant (one statement: not granted is ErrProviderNotGranted, no
// definition is stale), then the destination allowlist (ErrProviderDestinationNotAllowed). The owner's
// current source, the per-user key tables and the sealed key are never read.
func (s *Service) inheritOperatorBinding(ctx context.Context, tx store.DBTX, q *store.Queries, src store.Run) (providerSource, error) {
	custodyID, keyRev, ok := frozenOperatorKey(src)
	if !ok {
		return providerSource{}, fmt.Errorf("%w: the run's organization binding is incomplete or not a Claude or Codex binding", ErrProviderBindingStale)
	}
	if err := store.LockSecretMutationShared(ctx, tx, src.UserID); err != nil {
		return providerSource{}, fmt.Errorf("provider inherit: secret lock: %w", err)
	}
	if s.inheritAfterSecretLockHook != nil {
		s.inheritAfterSecretLockHook(ctx)
	}
	pid := uuid.UUID(src.ModelProviderID.Bytes)
	if _, err := q.LockOperatorBindingDefinitionForInherit(ctx, pid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return providerSource{}, fmt.Errorf("%w: the organization provider no longer exists", ErrProviderBindingStale)
		}
		return providerSource{}, fmt.Errorf("provider inherit: lock organization provider: %w", err)
	}
	// 1. Identity, by the frozen revision and the custody row; no grant term.
	var revp *store.GetOperatorBindingRevisionRow
	rev, err := q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: pid, Revision: src.ModelProviderRevision.Int32})
	switch {
	case err == nil:
		revp = &rev
	case !errors.Is(err, pgx.ErrNoRows):
		return providerSource{}, fmt.Errorf("provider inherit: read organization revision: %w", err)
	}
	var custp *store.GetOperatorProviderKeyIdentityRow
	cust, err := q.GetOperatorProviderKeyIdentity(ctx, pid)
	switch {
	case err == nil:
		custp = &cust
	case !errors.Is(err, pgx.ErrNoRows):
		return providerSource{}, fmt.Errorf("provider inherit: read organization key identity: %w", err)
	}
	if operatorIdentityStale(src, revp, custp) {
		return providerSource{}, fmt.Errorf("%w: the organization provider binding changed", ErrProviderBindingStale)
	}
	// 2. The grant, in one statement.
	granted, err := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: pid, UserID: src.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return providerSource{}, fmt.Errorf("%w: the organization provider no longer exists", ErrProviderBindingStale)
	case err != nil:
		return providerSource{}, fmt.Errorf("provider inherit: read organization grant: %w", err)
	case !granted:
		return providerSource{}, ErrProviderNotGranted
	}
	// 3. The destination.
	entry, ok := s.providerAllow(revp.BaseUrl)
	if !ok {
		return providerSource{}, ErrProviderDestinationNotAllowed
	}
	var mm providers.ModelMap
	if err := json.Unmarshal(revp.ModelMap, &mm); err != nil {
		return providerSource{}, errProviderBindingMismatch
	}
	return providerSource{
		Engine: src.Harness, ProviderID: pid, Revision: revp.Revision, BaseURL: entry, AuthStyle: revp.AuthStyle, ModelMap: mm,
		Operator: true, OperatorKeyID: custodyID, OperatorKeyRev: keyRev,
	}, nil
}

// providerDefaultModelAlias is the alias an unset lead model resolves through: with no model the
// Claude CLI uses its default, which in provider mode is the SONNET slot (ANTHROPIC_DEFAULT_SONNET_MODEL),
// so a provider whose map lacks sonnet cannot serve a run that sets no model. The choice fails
// closed: an unmapped default would send the CLI's vendor model id to the gateway.
const providerDefaultModelAlias = "sonnet"

// modelMapped reports whether model resolves through the map: empty means the default alias; an
// alias must be present in the map; any other value must equal a mapped target exactly.
func modelMapped(m providers.ModelMap, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		model = providerDefaultModelAlias
	}
	for _, a := range providers.ModelAliases {
		if model == a {
			_, ok := m[a]
			return ok
		}
	}
	for _, e := range m {
		if e.Model == model {
			return true
		}
	}
	return false
}

// checkProviderModels refuses (provider_model_unmapped) a creation whose lead model, or any enabled
// agent template's own model, would not resolve through the bound map. The lead model is the one
// claim assembly resolves for a Claude run, through the same resolveLeadSettings the claim calls: a
// compatible frozen model (run override or schedule pin) wins, else the owner's Claude lane default
// (a Codex role token there, or an incompatible frozen model, is dropped exactly as at the claim),
// else the allocated lead template, then the CLI default (the sonnet alias). Templates with
// no model inherit the lead's, as do subagents whose model is overridden by the lead's.
// A template the run's agent exclusions drop is not checked. Repo-sourced agents are only known after the
// worker detects the repo roster, and models that only exist at spawn (summary, classifier, advice,
// later agent selection) are checked at their spawn (PRD module 7; worker-side, not here).
func (s *Service) checkProviderModels(ctx context.Context, q *store.Queries, run store.Run, src providerSource) error {
	_, err := s.checkProviderModelsWithTemplates(ctx, q, run, src, false)
	return err
}

func (s *Service) checkProviderModelsWithTemplates(ctx context.Context, q *store.Queries, run store.Run, src providerSource, preview bool) (bool, error) {
	needsTemplates, err := checkProviderLeadModels(ctx, q, run, src)
	if err != nil || !needsTemplates || preview {
		// The picker checks the remaining templates against all candidate maps in one statement.
		return needsTemplates, err
	}
	return false, checkProviderTemplateModels(ctx, q, run, src)
}

// checkProviderLeadModels checks the phase models and reports whether any phase
// still uses the allocated subagents' own model pins.
func checkProviderLeadModels(ctx context.Context, q *store.Queries, run store.Run, src providerSource) (bool, error) {
	if src.Engine == providers.EngineCodex {
		if providers.ValidateModelMapForEngine(src.Engine, src.ModelMap) != nil {
			return false, errProviderBindingMismatch
		}
		if run.Model.Valid && (!run.ModelSource.Valid || run.ModelSource.String == string(leadcfg.ModelSourceRunOverride) || run.ModelSource.String == string(leadcfg.ModelSourceSchedulePin)) {
			if _, ok := src.ModelMap[run.Model.String]; !ok {
				return false, &ProviderModelUnmappedError{Model: run.Model.String, Source: "run"}
			}
		}
		return false, nil // Unmapped Codex role models and unpinned lead models use the default slot.
	}

	lanes, err := q.GetUserHarnessModelDefaults(ctx, run.UserID)
	if err != nil {
		return false, fmt.Errorf("provider model check: user defaults: %w", err)
	}
	in := LeadSettingsInput{
		Harness:        HarnessClaude,
		RunModel:       run.Model,
		RunModelSource: run.ModelSource,
		LaneModel:      lanes.DefaultClaudeModel,
	}
	// PRD #3252: a lead-lane claim also ships the owner's planning model, which must map too.
	leadLane := leadcfg.LeadLane(run.Kind, run.ReviewTargetRunID.Valid, run.EgressProfileID.Valid)
	if leadLane {
		planning, perr := q.GetUserPlanningClaude(ctx, run.UserID)
		if perr != nil {
			return false, fmt.Errorf("provider model check: planning defaults: %w", perr)
		}
		in.PlanningModel, in.PlanningEffort = planning.PlanningClaudeModel, planning.PlanningClaudeEffort
	}
	settings := resolveLeadSettings(in)
	lead, leadFrom := settings.Model.String, "user default"
	if leadLane && settings.Unhonorable == nil && lead == "" {
		// The worker falls back to the first allocated lead template when the claim
		// ships no model. Use the existing lead-pin query to avoid loading prompts.
		pins, err := q.ListUserCrossCheckPins(ctx, run.UserID)
		if err != nil {
			return false, fmt.Errorf("provider model check: lead template: %w", err)
		}
		if len(pins) != 0 && pins[0].TemplateModel.Valid {
			lead, leadFrom = pins[0].TemplateModel.String, "lead template"
		}
	}
	switch settings.ModelSource {
	case leadcfg.ModelSourceRunOverride, leadcfg.ModelSourceSchedulePin:
		leadFrom = "run"
	}
	// An unhonorable run override is refused where the model is validated at create (and parks the
	// claim otherwise); it has no resolved lead to map.
	if settings.Unhonorable == nil && !modelMapped(src.ModelMap, lead) {
		name := strings.TrimSpace(lead)
		if name == "" {
			name = providerDefaultModelAlias
			leadFrom = "default model"
		}
		return false, &ProviderModelUnmappedError{Model: name, Source: leadFrom}
	}
	if plan := settings.Plan; settings.Unhonorable == nil && plan != nil && plan.Model != nil &&
		plan.ModelSource == string(leadcfg.ModelSourceUserPlanningDefault) && !modelMapped(src.ModelMap, *plan.Model) {
		return false, &ProviderModelUnmappedError{Model: *plan.Model, Source: "planning default"}
	}
	// The worker only overrides subagents when the phase has a lead model.
	// An implementation model also supplies planning's fallback when unset.
	return run.Kind != runkind.Chat && (!run.OverrideSubagentModel || lead == ""), nil
}

func checkProviderTemplateModels(ctx context.Context, q *store.Queries, run store.Run, src providerSource) error {
	tmpls, err := q.ListClaimAgentTemplates(ctx, pgconv.UUID(run.UserID))
	if err != nil {
		return fmt.Errorf("provider model check: templates: %w", err)
	}
	excluded := map[string]bool{}
	if names, derr := DecodeExclusions(run.AgentExclusions); derr == nil {
		for _, n := range names {
			excluded[n] = true
		}
	}
	for _, t := range tmpls {
		if !t.Model.Valid || strings.TrimSpace(t.Model.String) == "" || excluded[t.Name] {
			continue
		}
		if !modelMapped(src.ModelMap, t.Model.String) {
			return &ProviderModelUnmappedError{Model: strings.TrimSpace(t.Model.String), Source: "template " + t.Name}
		}
	}
	return nil
}

// inheritOrigin is the creation origin of a SUCCESSOR of sourceRunID: it carries the source run row
// so createRunAtomic copies its provider binding verbatim (or resolves a vendor successor without
// the owner's provider source). A surface that is not a live *store.Queries (a unit fake) has no
// bindings and returns the zero origin.
func (s *Service) inheritOrigin(ctx context.Context, userID, sourceRunID uuid.UUID) (harnessCreationOrigin, error) {
	if _, live := s.q.(*store.Queries); !live {
		return harnessCreationOrigin{}, nil
	}
	src, err := s.q.GetRunByID(ctx, sourceRunID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return harnessCreationOrigin{}, ErrRunNotFound
		}
		return harnessCreationOrigin{}, fmt.Errorf("load source run: %w", err)
	}
	if src.UserID != userID {
		return harnessCreationOrigin{}, ErrRunNotFound
	}
	return harnessCreationOrigin{InheritFrom: &src}, nil
}
