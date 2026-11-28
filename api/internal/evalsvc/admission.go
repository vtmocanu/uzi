package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func (s *Service) Create(ctx context.Context, ownerID uuid.UUID, req CreateRequest) (View, error) {
	req, err := normalize(req)
	if err != nil {
		return View{}, err
	}
	requestDigest, err := digestJSON(req)
	if err != nil {
		return View{}, err
	}
	key := store.GetEvalByIdempotencyKeyParams{OwnerUserID: ownerID, IdempotencyKey: req.IdempotencyKey}
	if view, err := replayCreate(ctx, s.db, s.q, key, requestDigest); !errors.Is(err, pgx.ErrNoRows) {
		return view, err
	}
	repo, err := getOwnedRepo(ctx, s.q, ownerID, req.RepoID)
	if err != nil {
		return View{}, err
	}
	issue, base, err := s.freezeSource(ctx, ownerID, repo, req)
	if err != nil {
		return View{}, err
	}
	issueDigest, err := digestJSON([2]string{issue.Title, issue.Description})
	if err != nil {
		return View{}, err
	}
	threshold, err := numericThreshold(req.SpendThresholdUSD)
	if err != nil {
		return View{}, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return View{}, err
	}
	if err := store.LockSecretMutationShared(ctx, tx, ownerID); err != nil {
		return View{}, err
	}
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, ownerID); err != nil {
		return View{}, err
	}
	if view, err := replayCreate(ctx, tx, q, key, requestDigest); !errors.Is(err, pgx.ErrNoRows) {
		return view, err
	}
	nonterminal, err := q.CountNonTerminalEvalsForOwner(ctx, ownerID)
	if err != nil {
		return View{}, err
	}
	if nonterminal >= 2 {
		return View{}, fmt.Errorf("%w: owner already has two non-terminal evals", ErrInvalidRequest)
	}
	if _, err := getOwnedRepo(ctx, q, ownerID, repo.ID); err != nil {
		return View{}, err
	}
	candidate := req.Candidates[0]
	frozen, err := s.freezeCandidate(ctx, q, ownerID, candidate)
	if err != nil {
		return View{}, err
	}
	candidate.Model = frozen.Model
	if frozen.ProviderID.Valid {
		id := uuid.UUID(frozen.ProviderID.Bytes)
		candidate.ProviderID = &id
	}
	hasEnv, err := hasRepoEnv(ctx, tx, ownerID, repo.ID)
	if err != nil {
		return View{}, err
	}
	summary := AdmissionSummary{
		IssueDigest: issueDigest, BaseSHA: base, MaxTrials: 1, TrialWallSeconds: trialWallSeconds,
		SpendThresholdUSD: req.SpendThresholdUSD, Candidate: candidate, HasRepoEnv: hasEnv,
		CapacityNotice: "One trial uses an ordinary run slot at normal priority.",
		SpendNotice:    "No estimate. The spend threshold is recorded for this draft and is not enforced by single-trial admission.",
	}
	if frozen.ProviderRevision.Valid {
		summary.ProviderRevision = &frozen.ProviderRevision.Int32
	}
	raw, err := json.Marshal(storedAdmission{AdmissionSummary: summary, RequestDigest: requestDigest})
	if err != nil {
		return View{}, err
	}
	row, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: ownerID, RepoID: repo.ID, IdempotencyKey: req.IdempotencyKey,
		IssueIid: req.IssueIID, IssueTitle: issue.Title, IssueBody: issue.Description,
		IssueDigest: issueDigest, BaseSha: base, MaxTrials: 1, TrialWallSeconds: trialWallSeconds,
		SpendThresholdUsd: threshold, AdmissionSummary: raw,
	})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	frozen.EvalID = row.ID
	if _, err := q.CreateEvalCandidate(ctx, frozen); err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, err
	}
	return View{ID: row.ID, Revision: row.Revision, Status: row.Status, AdmissionSummary: summary}, nil
}

func replayCreate(ctx context.Context, db store.DBTX, q *store.Queries, key store.GetEvalByIdempotencyKeyParams, requestDigest string) (View, error) {
	row, err := q.GetEvalByIdempotencyKey(ctx, key)
	if err != nil {
		return View{}, err
	}
	var summary storedAdmission
	if err := json.Unmarshal(row.AdmissionSummary, &summary); err != nil {
		return View{}, err
	}
	if summary.RequestDigest != requestDigest {
		return View{}, ErrIdempotencyConflict
	}
	return loadView(ctx, db, row)
}

func (s *Service) Confirm(ctx context.Context, ownerID, id uuid.UUID, revision int32) (View, error) {
	if revision <= 0 {
		return View{}, ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return View{}, err
	}
	q := s.q.WithTx(tx)
	if err := store.LockSecretMutationShared(ctx, tx, ownerID); err != nil {
		return View{}, err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: ownerID})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	if row.Revision != revision {
		return View{}, ErrRevisionConflict
	}
	if row.Status != "draft" {
		if !row.ConfirmedAt.Valid {
			return View{}, ErrRevisionConflict
		}
		return loadView(ctx, tx, row)
	}
	var admission AdmissionSummary
	if err := json.Unmarshal(row.AdmissionSummary, &admission); err != nil {
		return View{}, err
	}
	if _, err := getOwnedRepo(ctx, q, ownerID, row.RepoID); err != nil {
		return View{}, err
	}
	hasEnv, err := hasRepoEnv(ctx, tx, ownerID, row.RepoID)
	if err != nil {
		return View{}, err
	}
	if hasEnv != admission.HasRepoEnv {
		return View{}, ErrAdmissionChanged
	}
	candidates, err := q.ListEvalCandidates(ctx, row.ID)
	if err != nil {
		return View{}, err
	}
	if len(candidates) != 1 || candidates[0].Trials != 1 || row.MaxTrials != 1 {
		return View{}, ErrRevisionConflict
	}
	candidate := candidates[0]
	if err := s.validateFrozenCredential(ctx, q, ownerID, candidate); err != nil {
		return View{}, err
	}
	row, err = q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: id, OwnerUserID: ownerID, Revision: revision})
	if err != nil {
		return View{}, err
	}
	trial, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidate.ID, Ordinal: 1})
	if err != nil {
		return View{}, err
	}
	trial, err = s.admitTrial(ctx, q, ownerID, trial.ID, candidate)
	if err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, err
	}
	return View{ID: row.ID, Revision: row.Revision, Status: row.Status, AdmissionSummary: admission, TrialID: &trial.ID}, nil
}

// admitTrial attaches the run and its candidate binding in the same transaction.
func (s *Service) admitTrial(ctx context.Context, q *store.Queries, ownerID, trialID uuid.UUID, candidate store.EvalCandidate) (store.EvalTrial, error) {
	trial, err := q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trialID, OwnerUserID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return store.EvalTrial{}, ErrAdmissionChanged
	}
	if err != nil {
		return store.EvalTrial{}, err
	}
	if !trial.RunID.Valid {
		return store.EvalTrial{}, errors.New("eval admission did not attach a run")
	}
	if !candidate.ProviderID.Valid {
		if s.harness == nil {
			return store.EvalTrial{}, ErrCredentialBinding
		}
		if err := s.harness.BindEvalVendorCredential(ctx, q, ownerID, uuid.UUID(trial.RunID.Bytes), candidate); err != nil {
			if errors.Is(err, workersvc.ErrNoCredentialForHarness) {
				return store.EvalTrial{}, ErrAdmissionChanged
			}
			return store.EvalTrial{}, err
		}
	}
	return trial, nil
}

func (s *Service) Get(ctx context.Context, ownerID, id uuid.UUID) (View, error) {
	row, err := s.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: id, OwnerUserID: ownerID})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	return loadView(ctx, s.db, row)
}

func loadView(ctx context.Context, db store.DBTX, row store.Eval) (View, error) {
	view := View{ID: row.ID, Revision: row.Revision, Status: row.Status}
	if err := json.Unmarshal(row.AdmissionSummary, &view.AdmissionSummary); err != nil {
		return View{}, fmt.Errorf("read eval admission summary: %w", err)
	}
	if row.ConfirmedAt.Valid {
		const query = `SELECT t.id FROM eval_trials t JOIN evals e ON e.id = t.eval_id
			WHERE e.id = $1 AND e.owner_user_id = $2 AND t.ordinal = 1`
		var trialID uuid.UUID
		if err := db.QueryRow(ctx, query, row.ID, row.OwnerUserID).Scan(&trialID); err != nil {
			return View{}, mapNotFound(err)
		}
		view.TrialID = &trialID
	}
	return view, nil
}

func (s *Service) Patch(ctx context.Context, ownerID, evalID, trialID uuid.UUID) ([]byte, error) {
	const query = `SELECT t.patch FROM eval_trials t JOIN evals e ON e.id = t.eval_id
		WHERE e.owner_user_id = $1 AND e.id = $2 AND t.id = $3
		  AND t.artifact_receipt_id IS NOT NULL AND t.patch IS NOT NULL`
	var patch []byte
	if err := s.db.QueryRow(ctx, query, ownerID, evalID, trialID).Scan(&patch); err != nil {
		return nil, mapNotFound(err)
	}
	return patch, nil
}
