package evalsvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var ErrPublicationCleanupUnverified = errors.New("eval publication cleanup could not be verified")

// VerifyPublicationCleanup releases custody after affirmative readback using the
// frozen owner and repository binding. It does not perform any forge writes.
func (s *Service) VerifyPublicationCleanup(ctx context.Context, owner, id uuid.UUID, credential PublicationCredential) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	observed, err := q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return err
	}
	if observed.Stage == pubReleased {
		return nil
	}
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{RepoID: observed.RepoID, OwnerUserID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPublicationCleanupUnverified
	}
	if err != nil {
		return err
	}
	if !publicationScopeMatches(scope, observed.ConnectionID, observed.ForgeProjectID, observed.ForgeOrigin) {
		return ErrPublicationCleanupUnverified
	}
	row, err := q.LockEvalPublicationIntent(ctx, store.LockEvalPublicationIntentParams{
		ID: id, Generation: observed.Generation,
	})
	if err != nil {
		return err
	}
	conn, err := q.GetForgeConnectionForUser(ctx, store.GetForgeConnectionForUserParams{ID: row.ConnectionID, UserID: owner})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPublicationCleanupUnverified
	}
	if err != nil {
		return err
	}
	code, token, err := credential(conn)
	resolver, ok := code.(evalGitResolver)
	if err != nil || !ok || token == "" {
		return ErrPublicationCleanupUnverified
	}
	deadline, _ := ctx.Deadline()
	readCtx, stopReads := context.WithDeadline(ctx, deadline.Add(-time.Second))
	defer stopReads()
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryVisibility(row.RepositoryVisibility.String)}
	clone, err := resolvePublicationGitURL(readCtx, resolver, repo, row.ForgeOrigin)
	if err != nil || clone == "" {
		return ErrPublicationCleanupUnverified
	}
	effect := publicationEffect{
		row: row, code: code, repo: repo,
		remote: pushbroker.ListRefsOptions{CloneURL: clone, Username: "x-access-token", PAT: token},
	}
	drift, err := effect.verifyCleanupReadback(readCtx)
	if err != nil {
		return err
	}
	next, err := q.AdvanceEvalPublicationIntent(ctx, store.AdvanceEvalPublicationIntentParams{
		ID: id, Generation: row.Generation, NextStage: pubReleased, Reason: pgconv.TextOrNull("cleanup_verified"),
		NextAttemptAt: publicationTime(time.Now()), CleanupVerified: true, BaseDrift: drift,
	})
	if err != nil {
		return err
	}
	if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
		PublicationID: id, Invalidate: next.CiBaseDrift,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (e publicationEffect) verifyCleanupReadback(ctx context.Context) (bool, error) {
	row := e.row
	var drift bool
	if row.PrNumber.Valid || row.PrID.Valid || row.PrNodeID.Valid {
		if !row.PrNumber.Valid || !row.PrID.Valid || !row.PrNodeID.Valid {
			return false, ErrPublicationCleanupUnverified
		}
		pr, err := e.getDraft(ctx, row.PrNumber.Int64)
		if err != nil || !matchesStoredPublicationPR(row, pr) || !e.matchesPR(pr) || pr.State != forge.MRStateClosed {
			return false, ErrPublicationCleanupUnverified
		}
		drift = publicationCIBaseDrift(row, pr)
	} else {
		// An empty listing cannot settle a create that may still arrive.
		prs, err := e.listDrafts(ctx)
		if err != nil || len(prs) != 0 {
			return false, ErrPublicationCleanupUnverified
		}
	}
	_, exists, err := e.tip(ctx)
	if err != nil || exists || ctx.Err() != nil {
		return false, ErrPublicationCleanupUnverified
	}
	if !row.PrNumber.Valid && !row.CleanupVerified {
		return false, ErrPublicationCleanupUnverified
	}
	return drift, nil
}
