package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"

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
	pairwiseMax := maxPairwiseRuns(req)
	pairwiseDigest, err := digestJSON(struct {
		RequestDigest   string `json:"request_digest"`
		MaxPairwiseRuns int32  `json:"max_pairwise_runs"`
	}{requestDigest, pairwiseMax})
	if err != nil {
		return View{}, err
	}
	key := store.GetEvalByIdempotencyKeyParams{OwnerUserID: ownerID, IdempotencyKey: req.IdempotencyKey}
	if view, err := s.replayCreateSnapshot(ctx, key, requestDigest, pairwiseDigest); !errors.Is(err, pgx.ErrNoRows) {
		return view, err
	}
	if req.Paired && !s.pairedAdmissionEnabled {
		return s.replayThenRefuse(ctx, ownerID, key, requestDigest, pairwiseDigest, ErrPairedAdmissionDisabled)
	}
	wall, err := trialWall(req, s.trialWallMaxSeconds)
	if err != nil {
		return s.replayThenRefuse(ctx, ownerID, key, requestDigest, pairwiseDigest, err)
	}
	// An older request can replay even if the winning insert commits between
	// the optimistic lookup and the owner lock. It has no need to reach the forge.
	var observed publicationObservation
	var issueTitle, issueBody, base, issueDigest string
	if req.LeadReviewer != nil && len(req.Candidates) == 2 {
		repo, err := getOwnedRepo(ctx, s.q, ownerID, req.RepoID)
		if err != nil {
			return View{}, err
		}
		observed, err = s.observePublication(ctx, ownerID, repo.ID, req.Publish)
		if err != nil {
			return View{}, err
		}
		if observed.scope.ConnectionID != repo.ConnectionID || observed.scope.ForgeProjectID != repo.ForgeProjectID ||
			observed.scope.ForgeType != repo.ForgeType || observed.scope.BaseUrl != repo.BaseUrl {
			return View{}, ErrAdmissionChanged
		}
		var issue forge.Issue
		if req.BaseSHA == "" && observed.reason == "" {
			issue, err = s.openIssue(ctx, ownerID, repo, req.IssueIID)
			if err == nil {
				base, err = s.observeDraftTargetHead(ctx, ownerID, repo.ID, observed)
			}
		} else {
			issue, base, err = s.freezeSource(ctx, ownerID, repo, req)
		}
		if err != nil {
			return View{}, err
		}
		issueTitle, issueBody = issue.Title, issue.Description
		issueDigest, err = digestJSON([2]string{issueTitle, issueBody})
		if err != nil {
			return View{}, err
		}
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
	if view, err := s.replayCreate(ctx, tx, q, key, requestDigest, pairwiseDigest); !errors.Is(err, pgx.ErrNoRows) {
		return view, err
	}
	if req.LeadReviewer == nil {
		return View{}, fmt.Errorf("%w: new evals require lead_reviewer", ErrInvalidRequest)
	}
	if len(req.Candidates) != 2 {
		return View{}, fmt.Errorf("%w: new evals require candidates a and b", ErrInvalidRequest)
	}
	nonterminal, err := q.CountNonTerminalEvalsForOwner(ctx, ownerID)
	if err != nil {
		return View{}, err
	}
	if nonterminal >= 2 {
		return View{}, fmt.Errorf("%w: owner already has two non-terminal evals", ErrInvalidRequest)
	}
	repo, err := getOwnedRepo(ctx, q, ownerID, req.RepoID)
	if err != nil {
		return View{}, err
	}
	hasEnv, err := hasRepoEnv(ctx, tx, ownerID, repo.ID)
	if err != nil {
		return View{}, err
	}
	summary := AdmissionSummary{
		IssueDigest: issueDigest, BaseSHA: base, TrialWallSeconds: int(wall),
		SpendThresholdUSD: req.SpendThresholdUSD, HasRepoEnv: hasEnv,
		CapacityNotice: "Each trial uses an ordinary run slot at normal priority.",
		SpendNotice:    "Only metered costs from prior trials and grades count. Subscription and unreported costs are unknown. The threshold provides no hard cost ceiling.",
	}
	summary.Paired = req.Paired
	frozen := make([]store.CreateEvalCandidateParams, 0, len(req.Candidates))
	for _, candidate := range req.Candidates {
		binding, err := s.freezeCandidate(ctx, q, ownerID, candidate)
		if err != nil {
			return View{}, err
		}
		frozen = append(frozen, binding)
		candidate.Model = binding.Model
		var revision *int32
		if binding.ProviderID.Valid {
			id := uuid.UUID(binding.ProviderID.Bytes)
			candidate.ProviderID = &id
			revision = &binding.ProviderRevision.Int32
		}
		summary.Candidates = append(summary.Candidates, AdmissionCandidate{Candidate: candidate, ProviderRevision: revision})
		summary.MaxTrials += candidate.Trials
	}
	freezer, ok := s.harness.(evalSettingsFreezer)
	if !ok {
		return View{}, ErrCredentialBinding
	}
	settings, err := freezer.FreezeEvalTrialSettings(ctx, q, ownerID, repo.ID, wall, frozen)
	if err != nil {
		var missingDefault *workersvc.EvalModelDefaultRequiredError
		if errors.As(err, &missingDefault) {
			return View{}, fmt.Errorf("%w: %v; specify an explicit model or save a default for that harness", ErrModelDefaultRequired, missingDefault)
		}
		if errors.Is(err, workersvc.ErrEvalConfigurationInvalidated) {
			return View{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		return View{}, err
	}
	rawSettings, err := json.Marshal(settings)
	if err != nil {
		return View{}, err
	}
	summary.MaxIterations = &settings.MaxIterations
	summary.PlanMaxRevisions = &settings.PlanMaxRevisions
	summary.RepoDevboxOptIn = &settings.RepoDevbox
	summary.ToolPackages = settings.ToolPackages
	summary.EstimatedSpendUSD, err = estimateSpend(ctx, q, ownerID, repo.ID, settings, frozen)
	if err != nil {
		return View{}, err
	}
	summary.Publication, err = resolvePublication(ctx, q, ownerID, repo.ID, base, req.BaseSHA == "", summary.MaxTrials, observed)
	if err != nil {
		return View{}, err
	}
	grading, err := s.freezeGrading(ctx, q, ownerID, *req.LeadReviewer, req.CrossReviewer, summary.MaxTrials)
	if err != nil {
		return View{}, err
	}
	grading.MaxPairwiseRuns = pairwiseMax
	grading.AdmissionNotice += " Pairwise grading requires an M3-capable API and worker fleet. Keep older binaries out of service while pairwise drafts or evals are active."
	summary.Grading = &grading.GradingConsent
	rawGrading, err := json.Marshal(grading)
	if err != nil {
		return View{}, err
	}
	raw, err := json.Marshal(storedAdmission{
		AdmissionSummary: summary, RequestDigest: pairwiseDigest, RequestedPublication: req.Publish,
	})
	if err != nil {
		return View{}, err
	}
	row, err := q.CreateEval(ctx, store.CreateEvalParams{
		OwnerUserID: ownerID, RepoID: repo.ID, IdempotencyKey: req.IdempotencyKey,
		IssueIid: req.IssueIID, IssueTitle: issueTitle, IssueBody: issueBody,
		IssueDigest: issueDigest, BaseSha: base, MaxTrials: summary.MaxTrials, TrialWallSeconds: wall,
		SpendThresholdUsd: threshold, AdmissionSummary: raw, TrialSettings: rawSettings, Paired: req.Paired,
	})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE evals SET grade_config = $1 WHERE id = $2`, rawGrading, row.ID); err != nil {
		return View{}, err
	}
	if err := freezePublication(ctx, q, row, summary.Publication); err != nil {
		return View{}, err
	}
	for _, candidate := range frozen {
		candidate.EvalID = row.ID
		inserted, err := q.CreateEvalCandidate(ctx, candidate)
		if err != nil {
			return View{}, err
		}
		for ordinal := int32(1); ordinal <= inserted.Trials; ordinal++ {
			if _, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: inserted.ID, Ordinal: ordinal}); err != nil {
				return View{}, err
			}
		}
	}
	view, err := s.loadView(ctx, tx, row)
	if err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, err
	}
	return view, nil
}

// replayThenRefuse answers a create that admission would refuse before any forge
// call (paired admission off, trial_wall_seconds out of range). The optimistic
// replay missed, so repeat it under the owner lock Create takes: a winning
// insert may have committed in between. It never reaches the forge.
func (s *Service) replayThenRefuse(ctx context.Context, ownerID uuid.UUID, key store.GetEvalByIdempotencyKeyParams, requestDigest, pairwiseDigest string, refusal error) (View, error) {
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
	if view, err := s.replayCreate(ctx, tx, q, key, requestDigest, pairwiseDigest); !errors.Is(err, pgx.ErrNoRows) {
		return view, err
	}
	return View{}, refusal
}

type evalSettingsFreezer interface {
	FreezeEvalTrialSettings(context.Context, *store.Queries, uuid.UUID, uuid.UUID, int32, []store.CreateEvalCandidateParams) (workersvc.EvalTrialSettings, error)
}

func estimateSpend(ctx context.Context, q *store.Queries, ownerID, repoID uuid.UUID, settings workersvc.EvalTrialSettings, candidates []store.CreateEvalCandidateParams) (*float64, error) {
	var total float64
	for _, candidate := range candidates {
		effective := settings.Candidates[candidate.Label]
		value, err := q.EstimateEvalCandidateCost(ctx, store.EstimateEvalCandidateCostParams{
			OwnerUserID: ownerID, RepoID: pgconv.UUID(repoID), Harness: candidate.Harness,
			Model: pgconv.TextPtr(effective.Model), Effort: pgconv.TextOrNull(candidate.Effort),
			ProviderID: candidate.ProviderID, ProviderRevision: candidate.ProviderRevision,
		})
		if err != nil {
			return nil, err
		}
		if !value.Valid {
			return nil, nil
		}
		cost, err := value.Float64Value()
		if err != nil {
			return nil, err
		}
		total += cost.Float64 * float64(candidate.Trials)
	}
	return &total, nil
}

// replayCreateSnapshot is the optimistic replay outside any write transaction. It reads in one repeatable-read
// snapshot, as Get does, so trial deadlines and the extension ledger come from the same moment.
func (s *Service) replayCreateSnapshot(ctx context.Context, key store.GetEvalByIdempotencyKeyParams, requestDigest, pairwiseDigest string) (View, error) {
	tx, err := s.beginEvalRead(ctx)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return s.replayCreate(ctx, tx, s.q.WithTx(tx), key, requestDigest, pairwiseDigest)
}

func (s *Service) replayCreate(ctx context.Context, db store.DBTX, q *store.Queries, key store.GetEvalByIdempotencyKeyParams, requestDigest, pairwiseDigest string) (View, error) {
	row, err := q.GetEvalByIdempotencyKey(ctx, key)
	if err != nil {
		return View{}, err
	}
	var summary storedAdmission
	if err := json.Unmarshal(row.AdmissionSummary, &summary); err != nil {
		return View{}, err
	}
	if summary.Grading != nil && summary.Grading.MaxPairwiseRuns > 0 {
		requestDigest = pairwiseDigest
	}
	if summary.RequestDigest != requestDigest {
		return View{}, ErrIdempotencyConflict
	}
	return s.loadView(ctx, db, row)
}

func (s *Service) Confirm(ctx context.Context, ownerID, id uuid.UUID, revision int32, confirmGrading, confirmCrossGrading bool, confirmPairwise ...bool) (View, error) {
	if revision <= 0 {
		return View{}, ErrInvalidRequest
	}
	// Recheck the issue on the forge before taking any lock: the forge call must not run
	// inside the transaction. Only a draft at the requested revision is checked; an
	// already-confirmed eval keeps returning its existing result below.
	pre, err := s.q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: id, OwnerUserID: ownerID})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	issueChecked := false
	var observed publicationObservation
	if pre.Status == "draft" && pre.Revision == revision {
		deleting, err := holdoutDeleteRequested(ctx, s.db, id)
		if err != nil {
			return View{}, err
		}
		if deleting {
			return View{}, ErrHoldoutTeardown
		}
		repo, err := getOwnedRepo(ctx, s.q, ownerID, pre.RepoID)
		if err != nil {
			return View{}, err
		}
		if _, err := s.openIssue(ctx, ownerID, repo, pre.IssueIid); err != nil {
			return View{}, err
		}
		issueChecked = true
		var prior storedAdmission
		if err := json.Unmarshal(pre.AdmissionSummary, &prior); err != nil {
			return View{}, err
		}
		if prior.Publication != nil {
			observed, err = s.observePublication(ctx, ownerID, repo.ID, prior.RequestedPublication)
			if err != nil {
				return View{}, err
			}
			if prior.Publication.ImplicitBase && observed.reason == "" &&
				(prior.Publication.TargetRef != observed.repository.TargetRef || prior.Publication.Repository != observed.repository.Path) {
				observed.targetHead, err = s.observeDraftTargetHead(ctx, ownerID, repo.ID, observed)
				if err != nil {
					return View{}, err
				}
			}
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return View{}, err
	}
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return View{}, err
	}
	q := s.q.WithTx(tx)
	if err := store.LockSecretMutationShared(ctx, tx, ownerID); err != nil {
		return View{}, err
	}
	if err := q.LockEvalOwner(ctx, ownerID); err != nil {
		return View{}, err
	}
	if issueChecked {
		if _, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{OwnerUserID: ownerID, RepoID: pre.RepoID}); err != nil {
			return View{}, mapNotFound(err)
		}
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: ownerID})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	if row.Revision != revision {
		return View{}, ErrRevisionConflict
	}
	if row.Status == "draft" {
		if !issueChecked {
			return View{}, ErrAdmissionChanged
		}
		deleting, err := holdoutDeleteRequested(ctx, tx, id)
		if err != nil {
			return View{}, err
		}
		if deleting {
			return View{}, ErrHoldoutTeardown
		}
	}
	if err := s.checkGradingConsent(ctx, q, row, confirmGrading, confirmCrossGrading, len(confirmPairwise) > 0 && confirmPairwise[0]); err != nil {
		return View{}, err
	}
	if row.Status != "draft" {
		if !row.ConfirmedAt.Valid {
			return View{}, ErrRevisionConflict
		}
		return s.loadView(ctx, tx, row)
	}
	var admission storedAdmission
	if err := json.Unmarshal(row.AdmissionSummary, &admission); err != nil {
		return View{}, err
	}
	if _, err := getOwnedRepo(ctx, q, ownerID, row.RepoID); err != nil {
		return View{}, err
	}
	if admission.Publication != nil {
		refreshed, changed, err := refreshPublicationAdmission(ctx, tx, q, row, admission, observed)
		if err != nil {
			return View{}, err
		}
		if changed {
			view, err := s.loadView(ctx, tx, refreshed)
			if err != nil {
				return View{}, err
			}
			return view, tx.Commit(ctx)
		}
	}
	holdout, err := checkHoldoutConfirmation(ctx, tx, q, row)
	if err != nil {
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
	if !validTrialPlan(row.MaxTrials, candidates) {
		return View{}, ErrRevisionConflict
	}
	settings, err := workersvc.DecodeEvalTrialSettings(row.TrialSettings, row.MaxTrials, row.TrialWallSeconds)
	if err != nil {
		return View{}, ErrAdmissionChanged
	}
	for _, candidate := range candidates {
		if settings != nil {
			if !matchesCandidateSettings(settings, candidate) {
				return View{}, ErrAdmissionChanged
			}
			if !candidate.ProviderID.Valid {
				continue
			}
		}
		if err := s.validateFrozenCredential(ctx, q, ownerID, candidate); err != nil {
			return View{}, err
		}
	}
	if admission.Grading != nil && admission.Grading.MaxPairwiseRuns > 0 {
		// The constraint on confirmed evals also fences pre-pairwise confirm queries.
		if _, err := tx.Exec(ctx, `UPDATE evals SET grade_config = grade_config || '{"pairwise_confirmed":true}'::jsonb WHERE id=$1`, id); err != nil {
			return View{}, err
		}
	}
	if holdout.VerificationAttemptID != uuid.Nil {
		row, err = q.ConfirmEvalWithHoldout(ctx, store.ConfirmEvalWithHoldoutParams{
			ID: id, OwnerUserID: ownerID, Revision: revision,
			HoldoutVersion:               pgtype.Int4{Int32: holdout.Version, Valid: true},
			HoldoutVerificationAttemptID: pgconv.UUID(holdout.VerificationAttemptID),
		})
	} else {
		row, err = q.ConfirmEval(ctx, store.ConfirmEvalParams{ID: id, OwnerUserID: ownerID, Revision: revision})
	}
	if err != nil {
		return View{}, err
	}
	if row.MaxTrials == 1 {
		if _, err := q.CreateEvalTrial(ctx, store.CreateEvalTrialParams{CandidateID: candidates[0].ID, Ordinal: 1}); err != nil {
			return View{}, err
		}
	}
	var stopped, spendChecked bool
	if (admission.Grading != nil && admission.Grading.MaxPairwiseRuns > 0 || row.HoldoutVersion.Valid) && row.SpendThresholdUsd.Valid {
		stopped, err = s.stopGradedEvalAtSpendThreshold(ctx, tx, q, row)
		if err != nil {
			return View{}, err
		}
		spendChecked = !stopped
	}
	if !stopped {
		if err := s.advanceLocked(ctx, q, row, spendChecked); err != nil {
			return View{}, err
		}
	}
	view, err := s.getView(ctx, tx, q, ownerID, id)
	if err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, err
	}
	return view, nil
}

func validTrialPlan(maxTrials int32, candidates []store.EvalCandidate) bool {
	if maxTrials == 1 {
		return len(candidates) == 1 && candidates[0].Trials == 1
	}
	return len(candidates) == 2 && candidates[0].Label == "a" && candidates[1].Label == "b" &&
		candidates[0].Trials+candidates[1].Trials == maxTrials
}

// admitTrial attaches the run and its candidate binding in the same transaction.
func (s *Service) admitTrial(ctx context.Context, q *store.Queries, ownerID, trialID uuid.UUID, candidate store.EvalCandidate, iterations pgtype.Int4, model pgtype.Text) (store.EvalTrial, error) {
	trial, err := q.AdmitEvalTrial(ctx, store.AdmitEvalTrialParams{TrialID: trialID, OwnerUserID: ownerID, BudgetMaxIterations: iterations, EffectiveModel: model})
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
	tx, err := s.beginEvalRead(ctx)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return s.getView(ctx, tx, s.q.WithTx(tx), ownerID, id)
}

func (s *Service) beginEvalRead(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

func (s *Service) getView(ctx context.Context, db store.DBTX, q *store.Queries, ownerID, id uuid.UUID) (View, error) {
	row, err := q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: id, OwnerUserID: ownerID})
	if err != nil {
		return View{}, mapNotFound(err)
	}
	return s.loadView(ctx, db, row)
}

func (s *Service) loadView(ctx context.Context, db store.DBTX, row store.Eval) (View, error) {
	view := View{ID: row.ID, RepoID: row.RepoID, IssueIID: row.IssueIid, Revision: row.Revision, Status: row.Status, FailureReason: row.FailureReason.String}
	if row.FinishedAt.Valid {
		view.FinishedAt = &row.FinishedAt.Time
	}
	if err := json.Unmarshal(row.AdmissionSummary, &view.AdmissionSummary); err != nil {
		return View{}, fmt.Errorf("read eval admission summary: %w", err)
	}
	// The column is authoritative. The capacity sentence is response-only so the
	// stored sequential notice stays valid for any binary that reads it.
	view.AdmissionSummary.Paired = row.Paired
	if row.Paired {
		view.AdmissionSummary.CapacityNotice += " A paired round can hold two run slots at once."
	}
	if publication := view.AdmissionSummary.Publication; publication != nil {
		if !validPublicationRepoPath(publication.Repository) {
			publication.Repository = ""
		}
		if !validPublicationTargetRef(publication.TargetRef) {
			publication.TargetRef = ""
		}
		if !fullSHA.MatchString(publication.BaseSHA) {
			publication.BaseSHA = ""
		}
	}
	trials, walls, err := listTrialViews(ctx, db, row)
	if err != nil {
		return View{}, err
	}
	view.Trials = trials
	if hooks := hooksFrom(ctx); hooks != nil && hooks.afterTrialViews != nil {
		hooks.afterTrialViews(ctx)
	}
	if err := s.attachWallView(ctx, db, row, &view, walls); err != nil {
		return View{}, err
	}
	if row.ConfirmedAt.Valid && row.MaxTrials == 1 {
		if len(trials) != 1 {
			return View{}, ErrNotFound
		}
		view.TrialID = &trials[0].ID
	}
	return view, nil
}

func (s *Service) Patch(ctx context.Context, ownerID, evalID, trialID uuid.UUID) ([]byte, error) {
	const query = `SELECT t.patch FROM eval_trials t JOIN evals e ON e.id = t.eval_id
		WHERE e.owner_user_id = $1 AND e.id = $2 AND t.id = $3
		  AND t.artifact_receipt_id IS NOT NULL AND t.patch IS NOT NULL
		  AND (e.finished_at IS NULL OR e.finished_at > statement_timestamp() - interval '30 days')`
	var patch []byte
	if err := s.db.QueryRow(ctx, query, ownerID, evalID, trialID).Scan(&patch); err != nil {
		return nil, mapNotFound(err)
	}
	return patch, nil
}
