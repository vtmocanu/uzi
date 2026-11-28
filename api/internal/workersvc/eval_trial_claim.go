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
