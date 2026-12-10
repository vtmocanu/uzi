package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The frozen key modes of an eval candidate's provider binding.
const (
	evalKeyModeUser     = "user_key"
	evalKeyModeOperator = "operator_key"
)

func candidateParams(c Candidate) store.CreateEvalCandidateParams {
	return store.CreateEvalCandidateParams{Label: c.Label, Harness: c.Harness, Model: c.Model, Effort: c.Effort, Trials: c.Trials}
}

// freezeCandidate runs under the owner's shared secret-mutation lock. The
// provider share lock keeps edits and deletion behind the draft insert.
//
// A per-user-key or owned definition is locked by LockModelProviderForShare,
// whose predicate never admits an organization-funded definition. Only when
// that lock finds no row, and only for a Claude candidate (organization-funded
// is Claude-only), does an organization-funded arm run: it takes its own
// definition lock, never the per-user one, and decides the grant after it.
func (s *Service) freezeCandidate(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c Candidate) (store.CreateEvalCandidateParams, error) {
	frozen := candidateParams(c)
	var id pgtype.UUID
	if c.ProviderID != nil {
		id = pgconv.UUID(*c.ProviderID)
	} else {
		var err error
		id, err = selectedProvider(ctx, q, ownerID, c.Harness)
		if err != nil {
			return frozen, err
		}
	}
	if !id.Valid {
		if s.harness == nil {
			return frozen, ErrCredentialBinding
		}
		binding, err := s.harness.ResolveEvalVendorCredential(ctx, q, ownerID, workersvc.Harness(c.Harness))
		if errors.Is(err, workersvc.ErrNoCredentialForHarness) || errors.Is(err, workersvc.ErrCodexPoolUnavailable) {
			return frozen, ErrCredentialUnavailable
		}
		if err != nil {
			return frozen, err
		}
		frozen.VendorSecretID = pgconv.UUID(binding.SecretID)
		frozen.VendorAuthMode = pgconv.TextOrNull(binding.AuthMode)
		frozen.VendorEnablementRev = pgtype.Int8{Int64: binding.EnablementRev, Valid: true}
		return frozen, nil
	}

	_, err := q.LockModelProviderForShare(ctx, store.LockModelProviderForShareParams{
		ID: uuid.UUID(id.Bytes), OwnerUserID: ownerID,
	})
	if errors.Is(err, pgx.ErrNoRows) && (c.Harness == providers.EngineClaude || c.Harness == providers.EngineCodex) {
		if c.ProviderID == nil {
			return s.freezeSelectedOperatorCandidate(ctx, q, ownerID, c, uuid.UUID(id.Bytes))
		}
		return s.freezeOperatorCandidate(ctx, q, ownerID, c, uuid.UUID(id.Bytes))
	}
	if err != nil {
		return frozen, mapNotFound(err)
	}
	provider, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{
		ID: uuid.UUID(id.Bytes), UserID: ownerID,
	})
	if err != nil {
		return frozen, mapNotFound(err)
	}
	if provider.Engine != c.Harness {
		return frozen, fmt.Errorf("%w: provider and candidate harness differ", ErrInvalidRequest)
	}
	if provider.RetiredAt.Valid || !provider.KeySecretID.Valid || provider.KeyDisabledAt.Valid ||
		!provider.KeyEnablementRev.Valid || provider.KeyEnablementRev.Int64 < 0 {
		return frozen, ErrCredentialUnavailable
	}
	if c.Harness == providers.EngineClaude && c.Model == "inherit" {
		frozen.Model = "sonnet"
	}
	if err := s.validateProviderProfile(c.Harness, frozen.Model, provider.Protocol, provider.AuthStyle, provider.BaseUrl, provider.ModelMap); err != nil {
		return frozen, err
	}
	frozen.ProviderID = id
	frozen.ProviderRevision = pgtype.Int4{Int32: provider.CurrentRevision, Valid: true}
	frozen.ProviderKeyMode = pgtype.Text{String: evalKeyModeUser, Valid: true}
	frozen.ProviderKeySecretID = provider.KeySecretID
	frozen.ProviderKeyRev = provider.KeyEnablementRev
	return frozen, nil
}

// freezeSelectedOperatorCandidate freezes the owner's selected source when it is an organization-funded
// definition. Like the run freeze, the lock reads by the selection's identity with no grant term, and the grant,
// key and destination facts the candidate keeps come from the separate re-read after it. Unlike the run freeze,
// which answers every unusable reason with a 409 provider_source_unusable carrying the reason, an eval reads not
// granted or missing as an unknown definition (the opaque 404) and any other unusable reason as an unavailable
// credential.
func (s *Service) freezeSelectedOperatorCandidate(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c Candidate, id uuid.UUID) (store.CreateEvalCandidateParams, error) {
	frozen := candidateParams(c)
	if _, err := q.LockSelectedProviderForFreeze(ctx, store.LockSelectedProviderForFreezeParams{UserID: ownerID, Engine: c.Harness}); err != nil {
		return frozen, mapNotFound(err)
	}
	row, err := q.GetUserProviderSource(ctx, store.GetUserProviderSourceParams{ID: ownerID, Engine: c.Harness})
	if err != nil {
		return frozen, mapNotFound(err)
	}
	checker, ok := s.harness.(EvalProviderDestinationChecker)
	if !ok {
		return frozen, ErrCredentialBinding
	}
	res := workersvc.EvaluateProviderSource(c.Harness, row, func(candidate string) (string, bool) {
		return candidate, checker.EvalProviderBaseURLAllowed(candidate)
	})
	switch res.State {
	case workersvc.ProviderSourceNone:
		return frozen, ErrNotFound
	case workersvc.ProviderSourceUnusable:
		if res.Reason == workersvc.SourceUnusableNotGranted || res.Reason == workersvc.SourceUnusableProviderMissing {
			return frozen, ErrNotFound
		}
		return frozen, ErrCredentialUnavailable
	}
	if !res.Source.Operator || res.Source.ProviderID != id {
		return frozen, ErrCredentialBinding
	}
	if c.Harness == providers.EngineClaude && c.Model == "inherit" {
		frozen.Model = "sonnet"
	}
	if err := s.validateProviderProfile(c.Harness, frozen.Model, row.Protocol.String, row.AuthStyle.String, row.BaseUrl.String, row.ModelMap); err != nil {
		return frozen, err
	}
	frozen.ProviderID = pgconv.UUID(id)
	frozen.ProviderRevision = pgtype.Int4{Int32: res.Source.Revision, Valid: true}
	frozen.ProviderKeyMode = pgtype.Text{String: evalKeyModeOperator, Valid: true}
	frozen.ProviderKeySecretID = pgconv.UUID(res.Source.OperatorKeyID)
	frozen.ProviderKeyRev = pgtype.Int8{Int64: res.Source.OperatorKeyRev, Valid: true}
	return frozen, nil
}

// freezeOperatorCandidate freezes an explicitly named organization-funded definition. The grant-aware read comes
// first and only gates: a caller who is not granted is refused as an unknown definition before the definition
// lock, so it never waits behind an administrator's in-flight edit. The definition lock then waits for any edit,
// revoke or key write to finish; its own post-wait row supplies the current revision and the retirement, and
// every other fact the freeze keeps comes from statements after it. The checks run in this order: the grant
// first (so every ungranted variant reads as an unknown definition, whatever else is wrong with it), then the
// retirement, the key's identity and enablement, and the current revision's profile. The revision is kept
// because the definition lock, held to commit, stops an edit from making it non-current before the candidate
// row that references it commits (a prune deletes only non-current, unreferenced revisions).
func (s *Service) freezeOperatorCandidate(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c Candidate, id uuid.UUID) (store.CreateEvalCandidateParams, error) {
	frozen := candidateParams(c)
	visible, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: id, UserID: ownerID})
	if err != nil {
		return frozen, mapNotFound(err)
	}
	if visible.CredentialMode.String != evalKeyModeOperator {
		return frozen, ErrNotFound
	}
	definition, err := q.LockOperatorBindingDefinitionForInherit(ctx, id)
	if err != nil {
		return frozen, mapNotFound(err)
	}
	granted, err := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: id, UserID: ownerID})
	if err != nil {
		return frozen, mapNotFound(err)
	}
	if !granted {
		return frozen, ErrNotFound
	}
	if definition.RetiredAt.Valid {
		return frozen, ErrCredentialUnavailable
	}
	key, err := q.GetOperatorProviderKeyIdentity(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return frozen, ErrCredentialUnavailable
	}
	if err != nil {
		return frozen, err
	}
	if key.DisabledAt.Valid {
		return frozen, ErrCredentialUnavailable
	}
	rev, err := q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: id, Revision: definition.CurrentRevision})
	if errors.Is(err, pgx.ErrNoRows) {
		return frozen, ErrCredentialUnavailable
	}
	if err != nil {
		return frozen, err
	}
	if rev.Engine != c.Harness {
		return frozen, fmt.Errorf("%w: provider and candidate harness differ", ErrInvalidRequest)
	}
	if c.Harness == providers.EngineClaude && c.Model == "inherit" {
		frozen.Model = "sonnet"
	}
	if err := s.validateProviderProfile(c.Harness, frozen.Model, rev.Protocol, rev.AuthStyle, rev.BaseUrl, rev.ModelMap); err != nil {
		return frozen, err
	}
	frozen.ProviderID = pgconv.UUID(id)
	frozen.ProviderRevision = pgtype.Int4{Int32: definition.CurrentRevision, Valid: true}
	frozen.ProviderKeyMode = pgtype.Text{String: evalKeyModeOperator, Valid: true}
	frozen.ProviderKeySecretID = pgconv.UUID(key.ID)
	frozen.ProviderKeyRev = pgtype.Int8{Int64: key.KeyRev, Valid: true}
	return frozen, nil
}

func selectedProvider(ctx context.Context, q *store.Queries, ownerID uuid.UUID, harness string) (pgtype.UUID, error) {
	sources, err := q.GetUserProviderLaneSources(ctx, ownerID)
	if err != nil {
		return pgtype.UUID{}, mapNotFound(err)
	}
	if harness == providers.EngineCodex {
		return sources.CodexProviderID, nil
	}
	return sources.ClaudeProviderID, nil
}

func (s *Service) validateFrozenCredential(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c store.EvalCandidate) error {
	if !c.ProviderID.Valid {
		selected, err := selectedProvider(ctx, q, ownerID, c.Harness)
		if err != nil {
			return err
		}
		if selected.Valid {
			return ErrAdmissionChanged
		}
		return nil
	}

	switch c.ProviderKeyMode.String {
	case evalKeyModeUser:
		id := uuid.UUID(c.ProviderID.Bytes)
		provider, err := q.LockModelProviderForShare(ctx, store.LockModelProviderForShareParams{ID: id, OwnerUserID: ownerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAdmissionChanged
		}
		if err != nil {
			return err
		}
		if provider.RetiredAt.Valid {
			return ErrAdmissionChanged
		}
		rev, err := q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{
			ProviderID: id, Revision: c.ProviderRevision.Int32, OwnerUserID: ownerID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAdmissionChanged
		}
		if err != nil {
			return err
		}
		if rev.Engine != c.Harness {
			return ErrAdmissionChanged
		}
		// AdmitEvalTrial checks the exact key identity and generation in its INSERT.
		return s.validateProviderProfile(c.Harness, c.Model, rev.Protocol, rev.AuthStyle, rev.BaseUrl, rev.ModelMap)
	case evalKeyModeOperator:
		return s.validateFrozenOperatorCredential(ctx, q, ownerID, c)
	default:
		return ErrAdmissionChanged
	}
}

// validateFrozenOperatorCredential re-validates a frozen organization-funded binding. AdmitEvalTrial's operator
// arm checks only the definition and the frozen revision; the custody identity, the key generation and the grant
// are decided here, under the definition FOR SHARE that is held to the end of the transaction. The lock waits for
// any in-flight revoke, edit or key write, so the plain reads after it see what that writer committed. Every fact
// that no longer matches what the draft froze is ErrAdmissionChanged; a failed query is returned as it is.
func (s *Service) validateFrozenOperatorCredential(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c store.EvalCandidate) error {
	if c.Harness != providers.EngineClaude && c.Harness != providers.EngineCodex {
		return ErrAdmissionChanged
	}
	id := uuid.UUID(c.ProviderID.Bytes)
	definition, err := q.LockOperatorBindingDefinitionForInherit(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	if err != nil {
		return err
	}
	if definition.RetiredAt.Valid {
		return ErrAdmissionChanged
	}
	granted, err := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: id, UserID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	if err != nil {
		return err
	}
	if !granted {
		return ErrAdmissionChanged
	}
	key, err := q.GetOperatorProviderKeyIdentity(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	if err != nil {
		return err
	}
	if key.DisabledAt.Valid || !c.ProviderKeySecretID.Valid || key.ID != uuid.UUID(c.ProviderKeySecretID.Bytes) ||
		!c.ProviderKeyRev.Valid || key.KeyRev != c.ProviderKeyRev.Int64 {
		return ErrAdmissionChanged
	}
	rev, err := q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{ProviderID: id, Revision: c.ProviderRevision.Int32})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	if err != nil {
		return err
	}
	if rev.Engine != c.Harness {
		return ErrAdmissionChanged
	}
	return s.validateProviderProfile(c.Harness, c.Model, rev.Protocol, rev.AuthStyle, rev.BaseUrl, rev.ModelMap)
}

func (s *Service) validateProviderProfile(harness, model, protocol, authStyle, baseURL string, rawMap []byte) error {
	allow, ok := s.harness.(EvalProviderDestinationChecker)
	if !ok {
		return ErrCredentialBinding
	}
	if !allow.EvalProviderBaseURLAllowed(baseURL) {
		return ErrCredentialUnavailable
	}
	var models providers.ModelMap
	if err := json.Unmarshal(rawMap, &models); err != nil || providers.ValidateProfile(harness, protocol, authStyle, models) != nil {
		return ErrCredentialUnavailable
	}
	if _, ok := models[model]; ok {
		return nil
	}
	if harness == providers.EngineClaude {
		for _, alias := range providers.ModelAliases {
			if model == alias {
				return fmt.Errorf("%w: model is not mapped by the provider", ErrInvalidRequest)
			}
		}
		for _, entry := range models {
			if entry.Model == model {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: model is not mapped by the provider", ErrInvalidRequest)
}
