package workersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const reasonNoEvalTrialCapableWorker = "no worker that supports eval trials is online"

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
	if trial.Status != "running" || trial.BaseSha == "" || !trial.DeadlineAt.Valid {
		return nil, errors.New("eval trial claim requires an active trial with a pinned base and deadline")
	}
	return &ClaimEvalTrial{BaseSHA: trial.BaseSha, WallDeadlineAt: trial.DeadlineAt.Time.UTC()}, nil
}

// ValidateEvalCodexCredential checks the vendor credential lane for a draft.
func (s *Service) ValidateEvalCodexCredential(ctx context.Context, q *store.Queries, ownerID uuid.UUID) error {
	_, usable, err := s.resolveUsableCodexCredential(ctx, ownerID, q)
	if err == nil && !usable {
		return ErrNoCredentialForHarness
	}
	return err
}

// BindEvalCodexCredential freezes the vendor alias in the confirmation transaction.
// The caller holds the owner's shared secret-mutation lock.
func (s *Service) BindEvalCodexCredential(ctx context.Context, q *store.Queries, ownerID, runID uuid.UUID) error {
	choice, usable, err := s.resolveUsableCodexCredential(ctx, ownerID, q)
	if err != nil {
		return err
	}
	if !usable {
		return ErrNoCredentialForHarness
	}
	reason := string(choice.Select)
	if choice.Select == codexChoicePool {
		pick, err := s.selectCodexPoolAlias(ctx, q, ownerID, nil)
		if err != nil {
			return err
		}
		pick, err = s.fenceCodexPoolAlias(ctx, q, ownerID, pick)
		if err != nil {
			return err
		}
		choice.SecretID, reason = pick.AliasID, string(pick.Reason)
		if err := s.freezeCodexBinding(ctx, q, ownerID, runID, choice.SecretID, choice.AuthMode); err != nil {
			return err
		}
		if err := s.checkFrozenCodexAccount(ctx, q, ownerID, runID, pick); err != nil {
			return err
		}
	} else if err := s.freezeCodexBinding(ctx, q, ownerID, runID, choice.SecretID, choice.AuthMode); err != nil {
		return err
	}
	n, err := q.SetRunCodexSelectReason(ctx, store.SetRunCodexSelectReasonParams{Reason: reason, ID: runID, UserID: ownerID})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("record eval Codex selection: wrote %d rows, want 1", n)
	}
	return nil
}
