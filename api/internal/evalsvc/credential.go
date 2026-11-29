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

// freezeCandidate runs under the owner's shared secret-mutation lock. The
// provider share lock keeps edits and deletion behind the draft insert.
func (s *Service) freezeCandidate(ctx context.Context, q *store.Queries, ownerID uuid.UUID, c Candidate) (store.CreateEvalCandidateParams, error) {
	frozen := store.CreateEvalCandidateParams{Label: c.Label, Harness: c.Harness, Model: c.Model, Effort: c.Effort, Trials: c.Trials}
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
	frozen.ProviderKeyMode = pgtype.Text{String: "user_key", Valid: true}
	frozen.ProviderKeySecretID = provider.KeySecretID
	frozen.ProviderKeyRev = provider.KeyEnablementRev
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
