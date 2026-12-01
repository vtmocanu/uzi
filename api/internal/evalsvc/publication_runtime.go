package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	publicationPoll           = 5 * time.Second
	publicationOperationLimit = 60 * time.Second
	publicationPendingLease   = 2 * publicationOperationLimit
	publicationRetry          = time.Minute
)

// PublicationCredential opens only the owner connection selected by the locked
// repo scope. The token is used by the broker and the repo's draft driver.
type PublicationCredential func(store.ForgeConnection) (forge.CodeHost, string, error)

type publicationRuntime struct {
	*Service
	credential PublicationCredential
	ciPaths    []string
	ciClock    func() time.Time
}

// RunPublications runs separate due loops for publication effects and CI.
// Each loop bounds its work with a batch limit and per-item deadlines.
func (s *Service) RunPublications(ctx context.Context, credential PublicationCredential, ciPaths []string) {
	r := publicationRuntime{Service: s, credential: credential, ciPaths: ciPaths}
	ciDone := make(chan struct{})
	go func() {
		defer close(ciDone)
		r.runCI(ctx)
	}()
	defer func() { <-ciDone }()
	for ctx.Err() == nil {
		r.tick(ctx)
		timer := time.NewTimer(publicationPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r publicationRuntime) tick(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, publicationPoll)
	batches, err := r.q.ListDueEvalPublicationBatches(listCtx, 6)
	cancel()
	if err != nil {
		slog.Warn("list due eval publication batches", "error", err)
	}
	for _, batch := range batches {
		itemCtx, cancel := context.WithTimeout(ctx, publicationOperationLimit)
		err := r.reserve(itemCtx, batch.OwnerUserID, batch.ID)
		cancel()
		if err != nil {
			slog.Warn("reserve eval publications", "eval_id", batch.ID, "error", err)
		}
	}
	listCtx, cancel = context.WithTimeout(ctx, publicationPoll)
	rows, err := r.q.ListDueEvalPublications(listCtx, store.ListDueEvalPublicationsParams{
		DueAt: publicationTime(time.Now()), BatchLimit: 6,
	})
	cancel()
	if err != nil {
		slog.Warn("list due eval publications", "error", err)
	}
	for _, row := range rows {
		itemCtx, cancel := context.WithTimeout(ctx, publicationOperationLimit)
		err := r.process(itemCtx, row)
		cancel()
		if err != nil {
			slog.Warn("advance eval publication", "publication_id", row.ID, "error", err)
		}
	}
}

func publicationTime(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

type verifiedPublicationArtifact struct {
	TrialID uuid.UUID `json:"trial_id"`
	Digest  string    `json:"artifact_digest"`
	Neutral string    `json:"neutral_sha"`
}

func verifiedTrialArtifact(ctx context.Context, trial store.EvalTrial) (verifiedPublicationArtifact, error) {
	identity := evalartifact.NeutralName + " <" + evalartifact.NeutralEmail + "> " + evalartifact.NeutralDate + "\n"
	commit := "tree " + trial.TreeSha.String + "\nparent " + trial.BaseSha +
		"\nauthor " + identity + "committer " + identity + "\n" + evalartifact.NeutralMessage
	neutral := plumbing.ComputeHash(plumbing.CommitObject, []byte(commit)).String()
	upload := ArtifactUpload{
		BaseSHA: trial.BaseSha, HeadSHA: trial.HeadSha.String, TreeSHA: trial.TreeSha.String,
		NeutralSHA: neutral, Patch: trial.Patch, Pack: trial.NeutralPack,
	}
	_, digest, err := upload.validate(ctx)
	if err != nil {
		return verifiedPublicationArtifact{}, err
	}
	if !trial.ArtifactDigest.Valid || digest != trial.ArtifactDigest.String {
		return verifiedPublicationArtifact{}, ErrArtifactConflict
	}
	return verifiedPublicationArtifact{trial.ID, digest, neutral}, nil
}

func (r publicationRuntime) reserve(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	q := r.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	// Lock the repo and connection before the eval, as repo updates can
	// revoke publication authority and repo removal can cascade into evals.
	eval, err := q.GetEvalForOwner(ctx, store.GetEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{RepoID: eval.RepoID, OwnerUserID: owner})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	locked, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if locked.RepoID != eval.RepoID {
		return nil
	}
	settings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: id, OwnerUserID: owner})
	if errors.Is(err, pgx.ErrNoRows) || settings.CancelledAt.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	if !publicationScopeMatches(scope, settings.ConnectionID, settings.ForgeProjectID, settings.ForgeOrigin) || !scope.Enabled {
		if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	authorized, err := publicationPolicyAllows(ctx, q, locked, settings.PolicyRevision)
	if err != nil {
		return err
	}
	if !authorized {
		if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: id, OwnerUserID: owner}); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := q.LockEvalPublicationRepository(ctx, store.LockEvalPublicationRepositoryParams{EvalID: id, OwnerUserID: owner}); err != nil {
		return err
	}
	existing, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{EvalID: id, OwnerUserID: owner})
	if err != nil || len(existing) != 0 {
		return err
	}
	retryAt, reason, err := reservePublicationTrials(ctx, q, settings, owner)
	if err != nil {
		return err
	}
	if err := q.SetEvalPublicationReservationResult(ctx, store.SetEvalPublicationReservationResultParams{
		EvalID: id, EvalRevision: settings.EvalRevision, Reason: pgconv.TextOrNull(reason), RetryAt: publicationTime(retryAt),
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func reservePublicationTrials(ctx context.Context, q *store.Queries, settings store.EvalPublicationSetting, owner uuid.UUID) (time.Time, string, error) {
	// An ineligible or reserved batch needs no further polling.
	settled := time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	trials, err := q.ListReadyEvalPublicationTrials(ctx, store.ListReadyEvalPublicationTrialsParams{EvalID: settings.EvalID, OwnerUserID: owner})
	if err != nil {
		return time.Time{}, "", err
	}
	unscanned, err := q.HasUnscannedEvalPublicationTrials(ctx, settings.EvalID)
	if err != nil {
		return time.Time{}, "", err
	}
	reason := ""
	if unscanned {
		reason = "publication_scan_unverified"
	}
	if len(trials) == 0 {
		if reason == "" {
			reason = "no_publishable_trials"
		}
		return settled, reason, nil
	}
	occupied, err := q.CountOccupiedEvalPublicationSlots(ctx, store.CountOccupiedEvalPublicationSlotsParams{
		ForgeOrigin: settings.ForgeOrigin, ForgeProjectID: settings.ForgeProjectID,
	})
	if err != nil {
		return time.Time{}, "", err
	}
	if int64(len(trials))+occupied > 6 {
		return time.Now().Add(publicationRetry), "repository_capacity", nil
	}
	manifest := make([]verifiedPublicationArtifact, 0, len(trials))
	for _, trial := range trials {
		entry, err := verifiedTrialArtifact(ctx, trial)
		if err != nil {
			return settled, "artifact_invalid", ctx.Err()
		}
		manifest = append(manifest, entry)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return time.Time{}, "", err
	}
	rows, err := q.ReserveEvalPublicationBatch(ctx, store.ReserveEvalPublicationBatchParams{
		EvalID: settings.EvalID, OwnerUserID: owner, VerifiedArtifacts: raw,
	})
	if err != nil {
		return time.Time{}, "", err
	}
	if len(rows) != len(trials) {
		return time.Now().Add(publicationRetry), "artifact_changed", nil
	}
	return settled, reason, nil
}

func publicationAuthorized(ctx context.Context, q *store.Queries, scope store.GetEvalPublicationScopeRow, eval store.Eval, row store.EvalPublication) (bool, error) {
	validScope := publicationScopeMatches(scope, row.ConnectionID, row.ForgeProjectID, row.ForgeOrigin)
	authorized := !row.AuthorityRevokedAt.Valid && validScope && scope.Enabled &&
		eval.Revision == row.EvalRevision && eval.RepoID == row.RepoID && eval.ConfirmedAt.Valid && eval.Status != "cancelled"
	if authorized {
		settings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: row.EvalID, OwnerUserID: row.OwnerUserID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		authorized = !settings.CancelledAt.Valid && settings.ConnectionID == row.ConnectionID &&
			settings.PolicyRevision == row.PolicyRevision && settings.ForgeProjectID == row.ForgeProjectID &&
			settings.ForgeOrigin == row.ForgeOrigin && settings.TargetRef == row.TargetRef &&
			settings.RepositoryVisibility.Valid && settings.RepositoryVisibility == row.RepositoryVisibility
	}
	if !authorized {
		return false, nil
	}
	return publicationPolicyAllows(ctx, q, eval, row.PolicyRevision)
}

func publicationScopeMatches(scope store.GetEvalPublicationScopeRow, conn uuid.UUID, projectID int64, origin string) bool {
	return scope.ConnectionID == conn && scope.ForgeProjectID == projectID &&
		scope.ForgeOrigin == origin && scope.ForgeType == "github" && scope.Verified
}
