package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// provider_claim.go is PRD #4320 module 5 ("Claim binding and worker capability"): how a
// PROVIDER-BOUND run's claim is built (one `provider` object, never a vendor credential) and how a
// later claim of a bound run is refused when its frozen binding was revoked (D9: revocation applies
// at the next actual claim, never inside a held claim).

// Hold reasons of a refused provider claim. Both park the run `paused` with hold_reason set to the
// literal. provider_destination_not_allowed has a promoter arm (the URL may be allowlisted again);
// provider_binding_stale has none (the frozen key or revision changed: a new run picks up the
// current key).
const (
	holdProviderDestinationNotAllowed = "provider_destination_not_allowed"
	holdProviderBindingStale          = "provider_binding_stale"
	// holdProviderNotGranted is the hold of an organization-funded binding whose owner is no longer granted
	// the definition (PRD #4540 R10). Issue, task and chat runs park on it; a judge or job settles terminally.
	// It has no promoter arm: only an owner Resume re-queues it, and the next claim decides again.
	holdProviderNotGranted = "provider_not_granted"
	// holdProviderModelUnmapped is the typed terminal reason of a provider JUDGE or JOB claim whose
	// resolved model the frozen provider's map no longer carries (PRD #4322 D-F, M1b). It is never
	// a park reason: finishRunClaim settles a judge's or job's provider refusal as a failed run.
	holdProviderModelUnmapped = "provider_model_unmapped"
	// holdProviderHostNotAdmittedIsolated is the typed terminal reason of a provider-bound site-list JOB
	// claim whose frozen provider host is no longer an operator-listed isolated provider host on port 443
	// (PRD #4322 M3, D41). Like holdProviderModelUnmapped it is never a park reason: a job's provider
	// refusal settles as a failed run (credential_unavailable), and only a job carries an egress profile.
	holdProviderHostNotAdmittedIsolated = "provider_host_not_admitted_isolated"
)

// errProviderLaneClaimRefused is the claim-assembly refusal of a provider-bound run on a lane that
// has no provider support (an engine other than Claude or Codex, a Codex job or chat, or a profile-bound
// run that is not a Claude job; Claude and Codex judges are supported since PRD #4322 M1a and #4574 M1, a
// Claude job since M1b, and a profile-bound Claude job since M3), or on a worker lacking the lane's
// capability (claude_provider_isolated_v1 for a profile-bound job). It wraps errCredentialUnavailable,
// so finishRunClaim fails the claim terminally exactly as it does for the other refused-lane shapes
// (errIsolatedClaimRefused), never delivering anything.
var errProviderLaneClaimRefused = fmt.Errorf("%w: %w", errCredentialUnavailable, ErrProviderLaneUnsupported)

// providerClaimRefusal is the typed claim-time refusal of a provider-bound run's frozen binding.
// Reason is the hold_reason literal (holdProviderDestinationNotAllowed or holdProviderBindingStale).
// errors.Is matches the exported sentinels, so callers and tests can classify it.
type providerClaimRefusal struct {
	Reason string
	Detail string
}

func (e *providerClaimRefusal) Error() string {
	if e.Detail == "" {
		return e.Reason
	}
	return e.Reason + ": " + e.Detail
}

func (e *providerClaimRefusal) Is(target error) bool {
	switch target {
	case ErrProviderBindingStale:
		return e.Reason == holdProviderBindingStale
	case ErrProviderDestinationNotAllowed:
		return e.Reason == holdProviderDestinationNotAllowed
	case ErrProviderModelUnmapped:
		return e.Reason == holdProviderModelUnmapped
	case ErrProviderNotGranted:
		return e.Reason == holdProviderNotGranted
	case ErrProviderHostNotAdmittedIsolated:
		return e.Reason == holdProviderHostNotAdmittedIsolated
	}
	return false
}

// providerHostRefused is the PRD #4322 M3 host decision of a claim: true when the run is profile-bound (an
// isolated site-list job, the only run shape that carries an egress profile) and baseURL, the provider
// base URL the claim path holds, is not an exact operator-listed isolated provider host on port 443. A run
// without an egress profile is never refused here, so every other lane is unchanged. It is pure and
// reads nothing, so each call site places it by what it must precede.
func (s *Service) providerHostRefused(run store.Run, baseURL string) bool {
	return run.EgressProfileID.Valid && !isolatedProviderHostAdmitted(baseURL, s.p.IsolatedProviderHosts)
}

func staleProviderRefusal(detail string) *providerClaimRefusal {
	return &providerClaimRefusal{Reason: holdProviderBindingStale, Detail: detail}
}

// isProviderClaimRefusal reports whether err is (or wraps) a providerClaimRefusal.
func isProviderClaimRefusal(err error) (*providerClaimRefusal, bool) {
	var r *providerClaimRefusal
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// ClaimProviderBinding is the one `provider` object a provider-bound claim carries instead of an
// Anthropic OAuth token (PRD #4320 module 5). It is the frozen binding of the run: the provider
// revision the run was created against, the destination (BaseURL: the operator allowlist entry the
// URL matched), and the gateway key the run froze at its enablement revision. Never logged: it
// carries the usable gateway key. The worker's decoder refuses a claim carrying both this and an
// Anthropic token (m6); assertClaimSecretsExclusive is the server twin.
type ClaimProviderBinding struct {
	ProviderID string             `json:"provider_id"`
	Revision   int32              `json:"revision"`
	Engine     string             `json:"engine"`
	Protocol   string             `json:"protocol"`
	BaseURL    string             `json:"base_url"`
	AuthStyle  string             `json:"auth_style"`
	Credential string             `json:"credential"`
	ModelMap   providers.ModelMap `json:"model_map"`

	// KeyMode, CustodyID and KeyRev are the facts an ORGANIZATION-funded binding was opened under (PRD #4540
	// R9): the frozen key mode, the custody row id and its key_rev. They travel with the payload so the
	// finisher's final decision compares what was actually opened to the locked run row and the current
	// custody row. They are never serialized (the claim wire shape is unchanged) and stay zero for a
	// per-user-key binding.
	KeyMode   string    `json:"-"`
	CustodyID uuid.UUID `json:"-"`
	KeyRev    int64     `json:"-"`
}

// errClaimSecretsNotExclusive is the builder's refusal of a payload carrying a provider binding
// together with any vendor credential.
var errClaimSecretsNotExclusive = errors.New("claim payload carries a provider binding together with a vendor credential")

// assertClaimSecretsExclusive is the single exclusivity assertion every claim builder (issue run,
// chat, judge, job, cross-check) calls on the secrets it is about to deliver: a provider binding
// excludes the Anthropic token and the Codex block. A provider claim sends `provider` and an empty
// anthropic_oauth_token; a vendor claim never carries `provider`.
func assertClaimSecretsExclusive(s ClaimSecrets) error {
	if s.Provider != nil && (s.AnthropicOAuthToken != "" || s.Codex != nil) {
		return errClaimSecretsNotExclusive
	}
	return nil
}

// providerClaimReader is the read surface the claim-time binding load needs; *store.Queries
// satisfies it (the optional-interface idiom of this package, so unit fakes that do not model
// providers are not forced to implement it: a provider-bound run on such a store fails closed).
type providerClaimReader interface {
	GetModelProviderRevisionForOwner(ctx context.Context, arg store.GetModelProviderRevisionForOwnerParams) (store.GetModelProviderRevisionForOwnerRow, error)
	GetProviderBindingKeyByID(ctx context.Context, arg store.GetProviderBindingKeyByIDParams) (store.GetProviderBindingKeyByIDRow, error)
}

// providerBindingLocker is the in-transaction surface of the finisher's locked re-check: the key
// row FOR SHARE NOWAIT plus the revision read. A transaction-bound *store.Queries satisfies it.
type providerBindingLocker interface {
	LockProviderBindingKeyForShareNowait(ctx context.Context, arg store.LockProviderBindingKeyForShareNowaitParams) (store.LockProviderBindingKeyForShareNowaitRow, error)
	LockProviderBindingRevisionForKeyShareNowait(ctx context.Context, arg store.LockProviderBindingRevisionForKeyShareNowaitParams) (store.LockProviderBindingRevisionForKeyShareNowaitRow, error)
}

// providerKeyFacts are the key-row fields the binding check reads.
type providerKeyFacts struct {
	Kind          string
	ProviderID    pgtype.UUID
	Disabled      bool
	EnablementRev int64
}

// frozenProviderKeyID returns the run's frozen key secret id, or false when the binding is not the
// fully set user_key shape (an incomplete or unknown-mode binding is stale, never delivered).
func frozenProviderKeyID(run store.Run) (uuid.UUID, bool) {
	if !run.ModelProviderID.Valid || !run.ModelProviderRevision.Valid || !run.ModelProviderKeySecretID.Valid ||
		!run.ModelProviderKeyRev.Valid || !run.ModelProviderKeyMode.Valid || run.ModelProviderKeyMode.String != providerKeyModeUser {
		return uuid.Nil, false
	}
	return uuid.UUID(run.ModelProviderKeySecretID.Bytes), true
}

// providerBindingRefusal is the pure judgement of a run's frozen binding against what is committed
// now. It returns "" when the binding is intact, else the hold reason. A retired provider is NOT a
// refusal (retiring stops new selections; bound runs keep their frozen revision). Precedence: a
// broken binding (revision or key gone, key disabled, rotated or replaced) is provider_binding_stale,
// final for this run; only an intact binding whose frozen URL is no longer on the operator allowlist
// is provider_destination_not_allowed, the one refusal the promoter can undo.
func (s *Service) providerBindingRefusal(run store.Run, rev *store.GetModelProviderRevisionForOwnerRow, key *providerKeyFacts) string {
	if _, ok := frozenProviderKeyID(run); !ok || rev == nil || key == nil {
		return holdProviderBindingStale
	}
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	if key.Kind != providerKeyKind(run.Harness) || !key.ProviderID.Valid || uuid.UUID(key.ProviderID.Bytes) != pid ||
		key.Disabled || key.EnablementRev != run.ModelProviderKeyRev.Int64 {
		return holdProviderBindingStale
	}
	var models providers.ModelMap
	if rev.Engine != run.Harness || rev.Revision != run.ModelProviderRevision.Int32 ||
		uuid.UUID(rev.ProviderID) != pid || json.Unmarshal(rev.ModelMap, &models) != nil ||
		providers.ValidateProfile(run.Harness, rev.Protocol, rev.AuthStyle, models) != nil {
		return holdProviderBindingStale
	}
	if _, ok := s.providerAllow(rev.BaseUrl); !ok {
		return holdProviderDestinationNotAllowed
	}
	return ""
}

// lockedProviderRefusal is the finisher's FINAL provider decision (PRD #4540 R9) for every claim lane, run
// under the exact-claim run lock already held. binding is the provider object the payload is about to
// deliver (nil when it carries none). It runs whenever the payload carries a binding OR the locked row is
// bound, and refuses as provider_binding_stale on every shape that could bypass the frozen binding: a
// payload binding with an unbound locked row, a bound row with no payload binding, a payload binding for
// another provider or revision, and facts of another key mode. Then it dispatches on the locked row's
// frozen key mode BEFORE any lookup: user_key re-checks the personal key (lockedUserKeyRefusal, unchanged),
// operator_key re-checks the organization key under the definition-row fence (lockedOperatorRefusal).
// Unknown modes are stale. A not-provider-bound run with no payload binding returns "".
//
// PRD #4322 M3: for a profile-bound (isolated site-list) job both arms end with the isolated host decision
// (provider_host_not_admitted_isolated), after every other check and against the locked revision's base
// URL. The payload of such a job carries its binding (isolateClaimKeeping keeps it), so the shape checks
// above hold for it like for any provider job.
func (s *Service) lockedProviderRefusal(ctx context.Context, q any, locked store.Run, binding *ClaimProviderBinding) (string, error) {
	bound := providerBoundRun(locked)
	if !bound && binding == nil {
		return "", nil
	}
	if !bound || binding == nil || !locked.ModelProviderRevision.Valid ||
		binding.ProviderID != uuid.UUID(locked.ModelProviderID.Bytes).String() || binding.Revision != locked.ModelProviderRevision.Int32 {
		return holdProviderBindingStale, nil
	}
	switch frozenBindingMode(locked) {
	case providerKeyModeUser:
		if binding.KeyMode != "" || binding.CustodyID != uuid.Nil || binding.KeyRev != 0 {
			return holdProviderBindingStale, nil
		}
		return s.lockedUserKeyRefusal(ctx, q, locked)
	case providerKeyModeOperator:
		return s.lockedOperatorRefusal(ctx, q, locked, binding)
	}
	return holdProviderBindingStale, nil
}

// lockedUserKeyRefusal is the per-user-key arm of the finisher's in-transaction re-check (D9): it takes the frozen key row FOR SHARE NOWAIT (a concurrent rotation,
// disable or delete either committed first and is seen here, or waits until this claim decision
// commits; a held row is 55P03, which rolls the transaction back for the bounded retry instead of
// blocking under the run lock), then reads the frozen revision FOR KEY SHARE NOWAIT too (a blocking
// revision lock can form a lock cycle with a provider delete, which cascades the revision and key
// rows in either order: 40P01, which the finishers do not retry; NOWAIT makes it 55P03, which they do), and
// returns the refusal reason or "" when intact: stale, then destination, then (PRD #4322 M3, profile-bound
// job only) provider_host_not_admitted_isolated against the locked revision's base URL. A missing key row or
// revision is stale. A not-provider-bound run returns "".
func (s *Service) lockedUserKeyRefusal(ctx context.Context, q any, locked store.Run) (string, error) {
	if !providerBoundRun(locked) {
		return "", nil
	}
	keyID, ok := frozenProviderKeyID(locked)
	if !ok {
		return holdProviderBindingStale, nil
	}
	pl, ok := q.(providerBindingLocker)
	if !ok {
		return "", fmt.Errorf("%w: claim transaction cannot re-check the provider binding", errCredentialUnavailable)
	}
	k, err := pl.LockProviderBindingKeyForShareNowait(ctx, store.LockProviderBindingKeyForShareNowaitParams{ID: keyID, UserID: locked.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	}
	if err != nil {
		return "", err
	}
	rev, err := pl.LockProviderBindingRevisionForKeyShareNowait(ctx, store.LockProviderBindingRevisionForKeyShareNowaitParams{
		ProviderID: uuid.UUID(locked.ModelProviderID.Bytes), Revision: locked.ModelProviderRevision.Int32, OwnerUserID: locked.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	}
	if err != nil {
		return "", err
	}
	facts := providerKeyFacts{Kind: k.Kind, ProviderID: k.ProviderID, Disabled: k.DisabledAt.Valid, EnablementRev: k.EnablementRev}
	revRow := store.GetModelProviderRevisionForOwnerRow(rev)
	if reason := s.providerBindingRefusal(locked, &revRow, &facts); reason != "" {
		return reason, nil
	}
	// PRD #4322 M3 (site (c)): stale, then destination, then the isolated host, against the LOCKED revision.
	// Assembly already opened the credential by now, so a refusal here is "no payload delivered", not "no read".
	if s.providerHostRefused(locked, revRow.BaseUrl) {
		return holdProviderHostNotAdmittedIsolated, nil
	}
	return "", nil
}

// assembleProviderBinding builds the `provider` object of a provider-bound run's claim from the
// run's FROZEN binding, never the owner's current provider source (same-run continuation: the owner
// may have cleared or changed the source since). It judges the binding first (a stale or
// not-allowlisted binding is a typed *providerClaimRefusal, nothing opened), then opens the frozen
// key through the vault by id and kind (owner-scoped; a key of another kind or owner is refused),
// and loads the frozen revision. It touches no vendor credential: it never calls claimSecretID,
// openWithAutoRetry, recordRunCredential or SetRunAnthropicSecret, so runs.anthropic_secret_id and
// anthropic_rejected_at stay untouched, and the claiming worker's anthropic_bind_mode is ignored.
//
// The claiming worker must advertise its engine provider capability (checked before any read, with the
// frozen key mode: an organization-funded Codex run also needs codex_provider_operator_v1, PRD #5028 D4); a
// profile-bound job also needs claude_provider_isolated_v1 (PRD #4322 M3), and its provider host must still
// be an operator-listed isolated provider host on port 443, judged after the destination and before the open.
// A frozen model map carrying a per-model effort key additionally needs provider_model_effort_v1 (issue #5115
// D5), judged by each arm on the decoded map once it is known and before the open
// (errProviderEffortCapabilityMissing). That term lives here, not in workerSupportsProvider, because it is keyed
// on the revision's map, which only the arm has decoded; the run-row-only callers of workerSupportsProvider
// (the health count, the wake admission) cannot see it.
//
// The finisher re-checks the same binding under locks (lockedProviderRefusal) after this open: a
// rotation between the open and the delivery bumps enablement_rev, so the locked re-check refuses it
// and the possibly re-keyed payload is never delivered.
func (s *Service) assembleProviderBinding(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimProviderBinding, error) {
	// Require the complete engine protocol before any binding read or vault open.
	if !workerSupportsRunProvider(wkr, run, run.EgressProfileID.Valid) {
		return nil, errProviderLaneClaimRefused
	}
	// PRD #4540 R8: dispatch on the frozen key mode before any lookup. No arm falls back to the other
	// table or to the vendor resolver; an unknown or unset mode is stale.
	switch frozenBindingMode(run) {
	case providerKeyModeUser:
		return s.assembleUserKeyBinding(ctx, wkr, run)
	case providerKeyModeOperator:
		return s.assembleOperatorBinding(ctx, wkr, run)
	}
	return nil, staleProviderRefusal("the run's provider binding is incomplete")
}

// errProviderEffortCapabilityMissing marks a provider claim whose frozen revision's model map carries a
// per-model `effort` key (providers.ModelMap.HasEffortKey, on the decoded binding being delivered) while the
// claiming worker does not advertise provider_model_effort_v1 (issue #5115 D5): a worker without it would drop
// the key and run the model at the wrong effort. It is raised at assembly, before the key is opened, and by the
// finishers' effort-gated final-delivery fence under a worker-row lock. Each lane settles it its own existing
// way: the run lanes requeue it like errRunEnvCapabilityMissing (the SQL placement terms keep the worker out of
// the next claim), the eval grade lane maps it to ErrProviderLaneUnsupported (reviewer_unavailable; a requeued
// grade could never be claimed again), and chat requeues it in recoverClaimAssembly. Its message carries no
// secret bytes.
var errProviderEffortCapabilityMissing = errors.New("worker lacks provider_model_effort_v1 for a provider revision with a per-model effort")

// workerAdvertisesProviderEffort reports whether a worker's protocol capabilities include
// provider_model_effort_v1.
func workerAdvertisesProviderEffort(caps []string) bool {
	return slices.Contains(caps, capability.ProviderModelEffortV1)
}

// bindingNeedsProviderEffort is the in-memory effort gate of the finishers' final-delivery fence: whether the
// binding about to be delivered carries a per-model effort key. A revision is immutable and lockedProviderRefusal
// proves the binding is the locked run's frozen revision, so this is exactly what the worker would receive.
func bindingNeedsProviderEffort(b *ClaimProviderBinding) bool {
	return b != nil && b.ModelMap.HasEffortKey()
}

// assembleUserKeyBinding is the per-user-key arm of assembleProviderBinding: the frozen personal key is
// opened through the vault.
func (s *Service) assembleUserKeyBinding(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimProviderBinding, error) {
	keyID, ok := frozenProviderKeyID(run)
	if !ok {
		return nil, staleProviderRefusal("the run's provider binding is incomplete")
	}
	rd, ok := s.q.(providerClaimReader)
	if !ok {
		return nil, fmt.Errorf("%w: the store cannot read provider bindings", errCredentialUnavailable)
	}
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	rev, err := rd.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{
		ProviderID: pid, Revision: run.ModelProviderRevision.Int32, OwnerUserID: run.UserID,
	})
	var revp *store.GetModelProviderRevisionForOwnerRow
	switch {
	case err == nil:
		revp = &rev
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("provider claim: read revision: %w", err)
	}
	key, err := rd.GetProviderBindingKeyByID(ctx, store.GetProviderBindingKeyByIDParams{ID: keyID, UserID: run.UserID})
	var keyp *providerKeyFacts
	switch {
	case err == nil:
		keyp = &providerKeyFacts{Kind: key.Kind, ProviderID: key.ProviderID, Disabled: key.DisabledAt.Valid, EnablementRev: key.EnablementRev}
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("provider claim: read key: %w", err)
	}
	if reason := s.providerBindingRefusal(run, revp, keyp); reason != "" {
		return nil, &providerClaimRefusal{Reason: reason}
	}
	entry, _ := s.providerAllow(rev.BaseUrl) // allowlisted: providerBindingRefusal just proved it
	// PRD #4322 M3 (site (a)): a profile-bound job's delivered destination must still be an operator-listed
	// isolated provider host. After the metadata, identity and destination checks above and BEFORE the vault
	// open below, whose first read is the key's ciphertext: a refusal here reads and decrypts nothing.
	if s.providerHostRefused(run, entry) {
		return nil, &providerClaimRefusal{Reason: holdProviderHostNotAdmittedIsolated}
	}
	var mm providers.ModelMap
	if err := json.Unmarshal(rev.ModelMap, &mm); err != nil || providers.ValidateModelMapForEngine(run.Harness, mm) != nil {
		return nil, fmt.Errorf("%w: the bound provider revision has an invalid model map", errCredentialUnavailable)
	}
	// Issue #5115 D5: a per-model effort needs provider_model_effort_v1, judged on the decoded map being
	// delivered and BEFORE the vault open, so a refusal here reads and decrypts nothing.
	if mm.HasEffortKey() && !workerAdvertisesProviderEffort(wkr.ProtocolCapabilities) {
		return nil, errProviderEffortCapabilityMissing
	}
	plain, err := secretopen.OpenByIDOfKind(ctx, s.q, s.vlt, s.box, run.UserID, keyID, providerKeyKind(run.Harness))
	switch {
	case err == nil:
	case errors.Is(err, secretopen.ErrVaultLocked):
		return nil, errVaultLocked
	case errors.Is(err, secretopen.ErrNoSecret):
		return nil, staleProviderRefusal("the bound key no longer exists")
	case errors.Is(err, secretopen.ErrUndecryptable):
		return nil, fmt.Errorf("%w: the provider key could not be decrypted", errCredentialUnavailable)
	default:
		return nil, err
	}
	return &ClaimProviderBinding{
		ProviderID: pid.String(),
		Revision:   rev.Revision,
		Engine:     run.Harness,
		Protocol:   rev.Protocol,
		BaseURL:    entry,
		AuthStyle:  rev.AuthStyle,
		Credential: string(plain),
		ModelMap:   mm,
	}, nil
}

// frozenBindingMode returns the frozen key mode of a provider-bound run: providerKeyModeUser,
// providerKeyModeOperator, or "" for an unbound run, an unset mode or an unknown one (every caller treats
// that as stale). It reads only the mode, so the shape of the rest of the binding is judged by the arm.
func frozenBindingMode(run store.Run) string {
	if !run.ModelProviderID.Valid || !run.ModelProviderKeyMode.Valid {
		return ""
	}
	switch run.ModelProviderKeyMode.String {
	case providerKeyModeUser, providerKeyModeOperator:
		return run.ModelProviderKeyMode.String
	}
	return ""
}

// frozenOperatorKey returns the custody row id and key_rev an organization-funded run froze, or false when
// the binding is not the fully set operator_key shape on a Claude or Codex run (PRD #5028 M2: the two
// engines that take a custom provider; any other harness, and a partial shape, is stale, never delivered).
// It does not compare the run's harness with the definition's engine: operatorIdentityStale does, by
// rev.Engine against run.Harness, and judges the definition's profile for that engine.
func frozenOperatorKey(run store.Run) (uuid.UUID, int64, bool) {
	if (run.Harness != harnessClaude && run.Harness != harnessCodex) || !run.ModelProviderID.Valid || !run.ModelProviderRevision.Valid ||
		!run.ModelProviderKeySecretID.Valid || !run.ModelProviderKeyRev.Valid ||
		!run.ModelProviderKeyMode.Valid || run.ModelProviderKeyMode.String != providerKeyModeOperator {
		return uuid.Nil, 0, false
	}
	return uuid.UUID(run.ModelProviderKeySecretID.Bytes), run.ModelProviderKeyRev.Int64, true
}

// operatorClaimReader is the plain read surface of the preliminary operator decision; *store.Queries
// satisfies it. A store that does not model organization keys fails closed (the optional-interface idiom).
type operatorClaimReader interface {
	GetOperatorBindingRevision(ctx context.Context, arg store.GetOperatorBindingRevisionParams) (store.GetOperatorBindingRevisionRow, error)
	GetOperatorProviderKeyIdentity(ctx context.Context, providerID uuid.UUID) (store.GetOperatorProviderKeyIdentityRow, error)
	GetOperatorBindingGrant(ctx context.Context, arg store.GetOperatorBindingGrantParams) (bool, error)
	GetOperatorProviderKeyForClaim(ctx context.Context, arg store.GetOperatorProviderKeyForClaimParams) (store.GetOperatorProviderKeyForClaimRow, error)
}

// operatorBindingLocker is the in-transaction surface of the final operator decision: the definition row
// FOR SHARE NOWAIT, the revision twin FOR KEY SHARE NOWAIT, and the plain custody and grant reads. A
// transaction-bound *store.Queries satisfies it.
type operatorBindingLocker interface {
	LockOperatorBindingDefinitionForShareNowait(ctx context.Context, id uuid.UUID) (store.LockOperatorBindingDefinitionForShareNowaitRow, error)
	LockOperatorBindingRevisionForKeyShareNowait(ctx context.Context, arg store.LockOperatorBindingRevisionForKeyShareNowaitParams) (store.LockOperatorBindingRevisionForKeyShareNowaitRow, error)
	GetOperatorProviderKeyIdentity(ctx context.Context, providerID uuid.UUID) (store.GetOperatorProviderKeyIdentityRow, error)
	GetOperatorBindingGrant(ctx context.Context, arg store.GetOperatorBindingGrantParams) (bool, error)
}

// operatorIdentityStale is the pure identity judgement of an organization-funded binding: the frozen
// revision exists with the frozen engine and a valid profile, and the custody row is the frozen row (id and
// key_rev) and enabled. A miss, a change, a disabled key or a changed key_rev is stale. It reads no grant
// and no destination: those are separate decisions, after this one.
func operatorIdentityStale(run store.Run, rev *store.GetOperatorBindingRevisionRow, cust *store.GetOperatorProviderKeyIdentityRow) bool {
	custodyID, keyRev, ok := frozenOperatorKey(run)
	if !ok || rev == nil || cust == nil {
		return true
	}
	if cust.ID != custodyID || cust.KeyRev != keyRev || cust.DisabledAt.Valid {
		return true
	}
	var models providers.ModelMap
	return rev.Engine != run.Harness || rev.Revision != run.ModelProviderRevision.Int32 ||
		rev.ProviderID != uuid.UUID(run.ModelProviderID.Bytes) || json.Unmarshal(rev.ModelMap, &models) != nil ||
		providers.ValidateProfile(run.Harness, rev.Protocol, rev.AuthStyle, models) != nil
}

// assembleOperatorBinding is the organization-funded arm of assembleProviderBinding (PRD #4540 R8, R9). It
// reads ONLY the custody table, never user_secrets, the vault or the vendor resolver. The PRELIMINARY
// decision runs before anything is opened, in this precedence: identity (the frozen revision and custody
// row by identity, no grant term; a miss, change, disabled key or changed key_rev is stale), then the grant
// (one statement; missing is provider_not_granted), then the destination allowlist, then (PRD #4322 M3, a
// profile-bound job only) the isolated provider host. Any denial makes zero opens. Then the sealed key is read once, by the exact frozen id, provider and key_rev, and opened once.
// The opened facts travel with the payload for the finisher's final decision (lockedOperatorRefusal).
func (s *Service) assembleOperatorBinding(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimProviderBinding, error) {
	custodyID, keyRev, ok := frozenOperatorKey(run)
	if !ok {
		return nil, staleProviderRefusal("the run's organization binding is incomplete or not a Claude or Codex binding")
	}
	rd, ok := s.q.(operatorClaimReader)
	if !ok {
		return nil, fmt.Errorf("%w: the store cannot read organization provider bindings", errCredentialUnavailable)
	}
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	// 1. Identity.
	var revp *store.GetOperatorBindingRevisionRow
	rev, err := rd.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: pid, Revision: run.ModelProviderRevision.Int32})
	switch {
	case err == nil:
		revp = &rev
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("provider claim: read organization revision: %w", err)
	}
	var custp *store.GetOperatorProviderKeyIdentityRow
	cust, err := rd.GetOperatorProviderKeyIdentity(ctx, pid)
	switch {
	case err == nil:
		custp = &cust
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("provider claim: read organization key identity: %w", err)
	}
	if operatorIdentityStale(run, revp, custp) {
		return nil, staleProviderRefusal("the organization provider binding changed")
	}
	// 2. The grant, in one statement.
	if s.operatorGrantCheckHook != nil {
		s.operatorGrantCheckHook(ctx)
	}
	granted, err := rd.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: pid, UserID: run.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, staleProviderRefusal("the organization provider no longer exists")
	case err != nil:
		return nil, fmt.Errorf("provider claim: read organization grant: %w", err)
	case !granted:
		return nil, &providerClaimRefusal{Reason: holdProviderNotGranted}
	}
	// 3. The destination.
	entry, ok := s.providerAllow(rev.BaseUrl)
	if !ok {
		return nil, &providerClaimRefusal{Reason: holdProviderDestinationNotAllowed}
	}
	// PRD #4322 M3 (site (b)): after the destination refusal, and BEFORE the sealed-key read and open at
	// step 4 (GetOperatorProviderKeyForClaim returns the ciphertext): a refusal here reads and decrypts
	// nothing. The identity, grant and destination reads above are metadata only.
	if s.providerHostRefused(run, entry) {
		return nil, &providerClaimRefusal{Reason: holdProviderHostNotAdmittedIsolated}
	}
	var mm providers.ModelMap
	if err := json.Unmarshal(rev.ModelMap, &mm); err != nil || providers.ValidateModelMapForEngine(run.Harness, mm) != nil {
		return nil, fmt.Errorf("%w: the bound provider revision has an invalid model map", errCredentialUnavailable)
	}
	// Issue #5115 D5: the per-model effort capability, judged on the decoded map being delivered and before
	// the sealed-key read at step 4, so a refusal here reads and decrypts nothing.
	if mm.HasEffortKey() && !workerAdvertisesProviderEffort(wkr.ProtocolCapabilities) {
		return nil, errProviderEffortCapabilityMissing
	}
	// 4. The one open. The sink read matches the exact frozen key while it is enabled; a miss is a change.
	if s.box == nil {
		return nil, fmt.Errorf("%w: no master key is configured to open the organization key", errCredentialUnavailable)
	}
	sealed, err := rd.GetOperatorProviderKeyForClaim(ctx, store.GetOperatorProviderKeyForClaimParams{ID: custodyID, ProviderID: pid, KeyRev: keyRev})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, staleProviderRefusal("the organization key changed")
	case err != nil:
		return nil, fmt.Errorf("provider claim: read organization key: %w", err)
	}
	plain, err := operatorkey.Open(s.box, pid, sealed.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("%w: the organization key could not be decrypted", errCredentialUnavailable)
	}
	if requiresOrganizationEvalOutputGuard(run) && providers.CrossCheckKeyShape(plain) != "" {
		clear(plain)
		if run.Kind == runkind.EvalTrial {
			return nil, &providerClaimRefusal{Reason: EvalConfigurationInvalidated}
		}
		return nil, errCredentialUnavailable
	}
	credential := string(plain)
	clear(plain)
	return &ClaimProviderBinding{
		ProviderID: pid.String(),
		Revision:   rev.Revision,
		Engine:     run.Harness,
		Protocol:   rev.Protocol,
		BaseURL:    entry,
		AuthStyle:  rev.AuthStyle,
		Credential: credential,
		ModelMap:   mm,
		KeyMode:    providerKeyModeOperator,
		CustodyID:  custodyID,
		KeyRev:     keyRev,
	}, nil
}

// lockedOperatorRefusal is the organization-funded arm of the finisher's FINAL decision (PRD #4540 R9), run
// under the exact-claim run lock the finisher already holds. The payload's opened facts (mode, custody id,
// key_rev, provider, revision) must equal the locked run row's frozen binding; a payload without them is
// stale. Then the definition row is taken FOR SHARE NOWAIT: a revoke, rotation, disable or delete either
// committed first (and is seen by the plain reads below, which see a fresh snapshot per statement under
// READ COMMITTED) or waits until this decision commits. A held row is 55P03, returned for the finishers'
// bounded whole-transaction retry; no wait spans the run lock. Under the fence it keeps the revision twin
// FOR KEY SHARE NOWAIT, reads the custody row and the grant plainly, and judges in the same precedence as
// the preliminary decision: identity (stale), the grant (provider_not_granted), the destination
// (provider_destination_not_allowed), then (PRD #4322 M3, profile-bound job only) the isolated host
// (provider_host_not_admitted_isolated) against the locked revision's base URL. It returns "" when the
// binding is intact.
func (s *Service) lockedOperatorRefusal(ctx context.Context, q any, locked store.Run, b *ClaimProviderBinding) (string, error) {
	custodyID, keyRev, ok := frozenOperatorKey(locked)
	if !ok || b.KeyMode != providerKeyModeOperator || b.CustodyID == uuid.Nil || b.CustodyID != custodyID ||
		b.KeyRev != keyRev || b.Engine != locked.Harness {
		return holdProviderBindingStale, nil
	}
	pl, ok := q.(operatorBindingLocker)
	if !ok {
		return "", fmt.Errorf("%w: claim transaction cannot re-check the organization provider binding", errCredentialUnavailable)
	}
	pid := uuid.UUID(locked.ModelProviderID.Bytes)
	if _, err := pl.LockOperatorBindingDefinitionForShareNowait(ctx, pid); errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	} else if err != nil {
		return "", err
	}
	lockedRev, err := pl.LockOperatorBindingRevisionForKeyShareNowait(ctx, store.LockOperatorBindingRevisionForKeyShareNowaitParams{
		ProviderID: pid, Revision: locked.ModelProviderRevision.Int32,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	}
	if err != nil {
		return "", err
	}
	cust, err := pl.GetOperatorProviderKeyIdentity(ctx, pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	}
	if err != nil {
		return "", err
	}
	rev := store.GetOperatorBindingRevisionRow(lockedRev)
	if operatorIdentityStale(locked, &rev, &cust) {
		return holdProviderBindingStale, nil
	}
	granted, err := pl.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: pid, UserID: locked.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return holdProviderBindingStale, nil
	}
	if err != nil {
		return "", err
	}
	if !granted {
		return holdProviderNotGranted, nil
	}
	if _, ok := s.providerAllow(rev.BaseUrl); !ok {
		return holdProviderDestinationNotAllowed, nil
	}
	// PRD #4322 M3 (site (d)): the isolated host, last, against the LOCKED revision. Assembly opened the
	// credential already, so a refusal here is "no payload delivered", not "no read".
	if s.providerHostRefused(locked, rev.BaseUrl) {
		return holdProviderHostNotAdmittedIsolated, nil
	}
	return "", nil
}

// workerSupportsProvider checks only the advertised protocol for the frozen engine.
// Wake admission and claim assembly share this conjunction without reading credentials. A Claude
// judge additionally needs claude_provider_judge_v1 (PRD #4322 M1a), a Codex judge
// codex_provider_judge_v1 (PRD #4574 M1), a Codex cross-check checker codex_provider_checker_v1
// (PRD #4574 M2), a Claude cross-check checker claude_provider_checker_v1 (PRD #4322 M2; eval grading
// needs the judge capability, not the checker one), and a Claude job claude_provider_job_v1 (PRD #4322
// M1b), each mirroring the SQL claim clause. isolated is true for a profile-bound run (its row has an
// egress_profile_id): a profile-bound Claude job additionally needs claude_provider_isolated_v1 (PRD #4322
// M3), mirroring the SQL clause on r.egress_profile_id. A caller deciding for a run passes whether its row has an
// egress_profile_id; the term applies to kind job only, so a caller deciding for another kind passes false (the
// code cross-check fast-fail does, for runkind.CrossCheck, though it has a run in hand).
//
// mode is the run's frozen key mode (providerKeyModeUser, providerKeyModeOperator, or "" for a caller with
// no frozen mode). A Codex run bound to an organization-funded key (providerKeyModeOperator) additionally
// needs codex_provider_operator_v1 on every lane (PRD #5028 D4): a worker that predates the provider-key
// screening of issue #4947 must never receive an organization key. The term is Codex-only and
// mode-conditional, mirroring the SQL term inside each Codex provider arm, so a Codex user_key run and every
// Claude run keep their predicate.
func workerSupportsProvider(w store.Worker, engine, kind, mode string, isolated bool) bool {
	if kind == runkind.EvalGrade && (!slices.Contains(w.ProtocolCapabilities, capability.EvalGradeV1) ||
		!slices.Contains(w.ProtocolCapabilities, capability.EvalGradeProviderV1)) {
		return false
	}
	if organizationCodexEval(engine, kind, mode) {
		if !slices.Contains(w.ProtocolCapabilities, capability.CodexProviderOperatorEvalV1) {
			return false
		}
		if kind == runkind.EvalTrial && (!slices.Contains(w.ProtocolCapabilities, capability.EvalTrialV1) ||
			!slices.Contains(w.ProtocolCapabilities, capability.EvalTrialReclaimV1)) {
			return false
		}
	}
	switch engine {
	case harnessClaude:
		return slices.Contains(w.ProtocolCapabilities, capability.ClaudeProviderV1) &&
			((kind != runkind.Judge && kind != runkind.EvalGrade) || slices.Contains(w.ProtocolCapabilities, capability.ClaudeProviderJudgeV1)) &&
			(kind != runkind.CrossCheck || slices.Contains(w.ProtocolCapabilities, capability.ClaudeProviderCheckerV1)) &&
			(kind != runkind.Job || slices.Contains(w.ProtocolCapabilities, capability.ClaudeProviderJobV1)) &&
			(!isolated || kind != runkind.Job || slices.Contains(w.ProtocolCapabilities, capability.ClaudeProviderIsolatedV1))
	case harnessCodex:
		return slices.Contains(w.ProtocolCapabilities, capability.CodexProviderV1) &&
			slices.Contains(w.ProtocolCapabilities, capability.CodexHarnessV1) &&
			slices.Contains(w.ProtocolCapabilities, capability.CodexRuntimeV2) &&
			slices.Contains(w.ProtocolCapabilities, capability.CodexRuntimeV3) &&
			slices.Contains(w.ProtocolCapabilities, capability.CodexRuntimeV4) &&
			(kind != runkind.Judge || slices.Contains(w.ProtocolCapabilities, capability.CodexProviderJudgeV1)) &&
			((kind != runkind.CrossCheck && kind != runkind.EvalGrade) || slices.Contains(w.ProtocolCapabilities, capability.CodexProviderCheckerV1)) &&
			(mode != providerKeyModeOperator || slices.Contains(w.ProtocolCapabilities, capability.CodexProviderOperatorV1))
	default:
		return false
	}
}

func organizationCodexEval(engine, kind, mode string) bool {
	return engine == harnessCodex && mode == providerKeyModeOperator &&
		(kind == runkind.EvalTrial || kind == runkind.EvalGrade)
}

func requiresOrganizationEvalOutputGuard(run store.Run) bool {
	return run.ModelProviderKeyMode.Valid && organizationCodexEval(run.Harness, run.Kind, run.ModelProviderKeyMode.String)
}

func validOrganizationEvalClaim(run store.Run, payload *ClaimPayload) bool {
	required := requiresOrganizationEvalOutputGuard(run)
	if payload == nil || payload.OrganizationOutputGuardRequired != required {
		return false
	}
	if !required {
		return true
	}
	binding := payload.Secrets.Provider
	return payload.Kind == run.Kind && payload.RunID == run.ID.String() &&
		payload.ClaimGeneration == run.ClaimGeneration && binding != nil && binding.Engine == harnessCodex &&
		binding.KeyMode == providerKeyModeOperator
}

// workerSupportsRunProvider is workerSupportsProvider for a caller holding the run row: the engine, the
// kind and the frozen key mode come from the run, so no call site can forget to pass the mode. The mode is
// the raw column (not frozenBindingMode), the same literal the SQL terms compare, so a partial or unknown
// shape is never read as "not organization-funded" here when the SQL would read it as organization-funded.
func workerSupportsRunProvider(w store.Worker, run store.Run, isolated bool) bool {
	mode := ""
	if run.ModelProviderKeyMode.Valid {
		mode = run.ModelProviderKeyMode.String
	}
	return workerSupportsProvider(w, run.Harness, run.Kind, mode, isolated)
}

// promotionRunBinding is the run-shaped view of the frozen provider binding the promoter's locked
// read (LockCredentialDisabledRunForPromotion) carries, so the provider arms need no second read of
// the run row. Only the binding columns (plus identity) are set.
func promotionRunBinding(r store.LockCredentialDisabledRunForPromotionRow) store.Run {
	return store.Run{
		ID: r.ID, UserID: r.UserID, Harness: r.Harness,
		ModelProviderID: r.ModelProviderID, ModelProviderRevision: r.ModelProviderRevision,
		ModelProviderKeyMode: r.ModelProviderKeyMode, ModelProviderKeySecretID: r.ModelProviderKeySecretID,
		ModelProviderKeyRev: r.ModelProviderKeyRev,
	}
}

// providerHoldRefusal is the promoter's decision for a run held on provider_destination_not_allowed:
// "" when the run's own frozen binding is intact and its frozen URL is allowlisted again (re-queue),
// holdProviderDestinationNotAllowed while the URL is still off the list (stay held), and
// holdProviderBindingStale when the binding broke while parked (frozen key or revision changed: the
// caller rewrites the hold, whose "resumes automatically" copy is false then). For a user_key binding
// the decision runs under the owner's secret mutation lock (so a rotation or disable serializes against
// it); the revision read takes FOR KEY SHARE (GetModelProviderRevisionForOwner) and the key read is
// plain. The operator arm is NOT serialized against admin writers (none takes the grantee's
// LockSecretMutation): it relies on the claim finisher's final decision (lockedOperatorRefusal), so a
// revoke committed after the promoter's read re-parks at the claim. The claim re-checks under locks
// anyway. A retired provider does not block (retiring keeps bound runs). Any other hold reason never
// reaches here.
//
// An organization-funded (operator_key) binding is dispatched first and reads only the operator twins and
// custody, never user_secrets (PRD #4540 R10): identity (stale), then the grant (stale when the provider
// is gone, provider_not_granted when revoked), then the destination, in that precedence. Each read is a
// plain statement; the promoter runs READ COMMITTED so each sees committed state.
func (s *Service) providerHoldRefusal(ctx context.Context, q *store.Queries, run store.Run) (string, error) {
	if !providerBoundRun(run) {
		return holdProviderDestinationNotAllowed, nil
	}
	if frozenBindingMode(run) == providerKeyModeOperator {
		return s.operatorHoldRefusal(ctx, q, run)
	}
	keyID, ok := frozenProviderKeyID(run)
	if !ok {
		return holdProviderBindingStale, nil
	}
	var revp *store.GetModelProviderRevisionForOwnerRow
	rev, err := q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{
		ProviderID: uuid.UUID(run.ModelProviderID.Bytes), Revision: run.ModelProviderRevision.Int32, OwnerUserID: run.UserID,
	})
	switch {
	case err == nil:
		revp = &rev
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("provider requirement: read revision: %w", err)
	}
	var keyp *providerKeyFacts
	key, err := q.GetProviderBindingKeyByID(ctx, store.GetProviderBindingKeyByIDParams{ID: keyID, UserID: run.UserID})
	switch {
	case err == nil:
		keyp = &providerKeyFacts{Kind: key.Kind, ProviderID: key.ProviderID, Disabled: key.DisabledAt.Valid, EnablementRev: key.EnablementRev}
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("provider requirement: read key: %w", err)
	}
	return s.providerBindingRefusal(run, revp, keyp), nil
}

// operatorHoldRefusal is the operator_key arm of providerHoldRefusal.
func (s *Service) operatorHoldRefusal(ctx context.Context, q *store.Queries, run store.Run) (string, error) {
	// The shape fence comes before any read, as at the claim's assembly and final decision: a partial or
	// non-Claude, non-Codex or incomplete operator_key binding is stale and reads nothing.
	if _, _, ok := frozenOperatorKey(run); !ok {
		return holdProviderBindingStale, nil
	}
	pid := uuid.UUID(run.ModelProviderID.Bytes)
	var revp *store.GetOperatorBindingRevisionRow
	rev, err := q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: pid, Revision: run.ModelProviderRevision.Int32})
	switch {
	case err == nil:
		revp = &rev
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("provider requirement: read organization revision: %w", err)
	}
	var custp *store.GetOperatorProviderKeyIdentityRow
	cust, err := q.GetOperatorProviderKeyIdentity(ctx, pid)
	switch {
	case err == nil:
		custp = &cust
	case !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("provider requirement: read organization key identity: %w", err)
	}
	if operatorIdentityStale(run, revp, custp) {
		return holdProviderBindingStale, nil
	}
	granted, err := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: pid, UserID: run.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return holdProviderBindingStale, nil
	case err != nil:
		return "", fmt.Errorf("provider requirement: read organization grant: %w", err)
	case !granted:
		return holdProviderNotGranted, nil
	}
	if _, ok := s.providerAllow(rev.BaseUrl); !ok {
		return holdProviderDestinationNotAllowed, nil
	}
	return "", nil
}
