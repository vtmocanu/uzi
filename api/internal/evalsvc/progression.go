package evalsvc

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

const spendThresholdReason = "spend_threshold"

// Advance admits the next round of a confirmed eval: one trial for a sequential
// eval, or every not-started trial of the lowest pending ordinal for a paired
// eval (both candidates together). A round is admitted all or none. It is safe to
// call concurrently or repeatedly, including when settlement has not finalized
// usage.
func (s *Service) Advance(ctx context.Context, ownerID, evalID uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	if err := store.LockSecretMutationShared(ctx, tx, ownerID); err != nil {
		return err
	}
	if err := q.LockEvalOwner(ctx, ownerID); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: ownerID})
	if err != nil {
		return mapNotFound(err)
	}
	if row.Status != "running" && row.Status != "grading" {
		return nil
	}
	// spendChecked is true only when the graded stop check below ran and found no
	// stop, so a paired round open does not repeat the finalized-spend query.
	spendChecked := false
	if (len(row.GradeConfig) != 0 || row.HoldoutVersion.Valid) && row.SpendThresholdUsd.Valid {
		stopped, err := s.stopGradedEvalAtSpendThreshold(ctx, tx, q, row)
		if err != nil {
			return err
		}
		spendChecked = !stopped
		if stopped {
			if err := advanceHoldoutLocked(ctx, tx, q, row, true); err != nil {
				return err
			}
			if err := trimIfEvalTerminal(ctx, tx, row.ID, row.OwnerUserID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}
	}
	// A savepoint lets a permanent refusal discard any partly prepared run
	// before marking the parent and remaining trials in the outer transaction.
	attempt, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = attempt.Rollback(ctx) }()
	nextQ := q.WithTx(attempt)
	if row.Status == "running" {
		err = s.advanceLocked(ctx, nextQ, row, spendChecked)
	}
	if err == nil {
		if err := attempt.Commit(ctx); err != nil {
			return err
		}
	} else {
		if !permanentAdmissionError(err) {
			return err
		}
		if err := attempt.Rollback(ctx); err != nil {
			return err
		}
		if err := q.StopEvalAdmission(ctx, store.StopEvalAdmissionParams{
			EvalID: row.ID, Status: "failed",
			EvalReason:  pgconv.Text(workersvc.EvalConfigurationInvalidated),
			TrialReason: pgconv.Text(workersvc.EvalConfigurationInvalidated),
		}); err != nil {
			return err
		}
	}
	if err == nil {
		if err := advanceHoldoutLocked(ctx, tx, q, row, false); err != nil {
			return err
		}
		if err := s.advanceGradeLocked(ctx, tx, q, row); err != nil {
			return err
		}
	}
	if err := trimIfEvalTerminal(ctx, tx, row.ID, row.OwnerUserID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func permanentAdmissionError(err error) bool {
	return errors.Is(err, workersvc.ErrEvalConfigurationInvalidated) ||
		errors.Is(err, ErrAdmissionChanged) || errors.Is(err, ErrCredentialUnavailable) ||
		errors.Is(err, ErrInvalidRequest) || errors.Is(err, ErrNotFound) ||
		errors.Is(err, store.ErrRepoNeverEnabled) || errors.Is(err, store.ErrRepoSourceLocked)
}

// nextAdmissionRound selects the trials to admit together. A sequential eval
// admits one trial. A paired eval admits every not-started trial of its lowest
// pending ordinal, under a gate that waits for all earlier runs to settle. The
// caller holds the eval row lock, which the paired admission query relies on.
func (s *Service) nextAdmissionRound(ctx context.Context, q *store.Queries, row store.Eval) ([]store.EvalTrial, error) {
	if row.Paired {
		return q.NextPendingEvalRound(ctx, row.ID)
	}
	trial, err := q.NextPendingEvalTrial(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []store.EvalTrial{trial}, nil
}

// advanceLocked admits the next round. spendChecked tells a paired eval that the
// caller has just run the graded spend-stop check under the same locks and it
// found no stop; sequential evals ignore it and keep their existing queries.
// Every provider-backed round member is validated before any is admitted; a
// vendor candidate's credential is bound inside admitTrial, after earlier members
// were written. The first error returns, so the caller's transaction or savepoint
// discards a partial round.
func (s *Service) advanceLocked(ctx context.Context, q *store.Queries, row store.Eval, spendChecked bool) error {
	// Select first: a permanent error must not fail an eval whose round is running.
	round, err := s.nextAdmissionRound(ctx, q, row)
	if err != nil {
		return err
	}
	if len(round) == 0 {
		return nil
	}
	settings, err := workersvc.DecodeEvalTrialSettings(row.TrialSettings, row.MaxTrials, row.TrialWallSeconds)
	if err != nil {
		return err
	}
	var iterations pgtype.Int4
	if settings != nil {
		if !row.Paired || !spendChecked {
			reached, err := q.EvalSpendThresholdReached(ctx, row.ID)
			if err != nil {
				return err
			}
			if reached {
				// Advance handles graded spend stops before reaching this path.
				// Confirm can also reach it with a zero threshold and no admitted work.
				return q.StopEvalAdmission(ctx, store.StopEvalAdmissionParams{
					EvalID: row.ID, Status: "completed", TrialReason: pgconv.Text(spendThresholdReason),
				})
			}
		}
		if err := workersvc.ValidateEvalTrialTools(ctx, q, settings); err != nil {
			return err
		}
		iterations = pgtype.Int4{Int32: settings.MaxIterations, Valid: settings.MaxIterations > 0}
	}
	if _, err := getOwnedRepo(ctx, q, row.OwnerUserID, row.RepoID); err != nil {
		return err
	}
	candidates, err := q.ListEvalCandidates(ctx, row.ID)
	if err != nil {
		return err
	}
	type admission struct {
		trial     store.EvalTrial
		candidate store.EvalCandidate
		model     pgtype.Text
	}
	admissions := make([]admission, 0, len(round))
	for _, trial := range round {
		index := slices.IndexFunc(candidates, func(c store.EvalCandidate) bool { return c.ID == trial.CandidateID })
		if index < 0 {
			return workersvc.ErrEvalConfigurationInvalidated
		}
		candidate := candidates[index]
		var model pgtype.Text
		if settings != nil {
			if !matchesCandidateSettings(settings, candidate) {
				return workersvc.ErrEvalConfigurationInvalidated
			}
			model = pgconv.TextPtr(settings.Candidates[candidate.Label].Model)
		}
		if candidate.ProviderID.Valid {
			if err := s.validateFrozenCredential(ctx, q, row.OwnerUserID, candidate); err != nil {
				return err
			}
		}
		admissions = append(admissions, admission{trial: trial, candidate: candidate, model: model})
	}
	for _, a := range admissions {
		if _, err := s.admitTrial(ctx, q, row.OwnerUserID, a.trial.ID, a.candidate, iterations, a.model); err != nil {
			return err
		}
	}
	return nil
}

func matchesCandidateSettings(settings *workersvc.EvalTrialSettings, candidate store.EvalCandidate) bool {
	pin, ok := settings.Candidates[candidate.Label]
	return ok && pin.Harness == candidate.Harness && pin.PinnedModel == candidate.Model && pin.PinnedEffort == candidate.Effort
}
