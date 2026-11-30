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

var (
	ErrPublicationCleanupUnverified = errors.New("eval publication cleanup could not be verified")
	ErrPublicationCleanupBusy       = errors.New("eval publication cleanup verification is busy")
)

// VerifyPublicationCleanup releases custody after affirmative readback using the
// frozen owner and repository binding. It does not perform any forge writes.
func (s *Service) VerifyPublicationCleanup(ctx context.Context, owner, id uuid.UUID, credential PublicationCredential) error {
	// Refuse excess verifiers before they acquire pool connections or wait on
	// the owner fence. This gate is local to the service's connection pool.
	if !s.cleanupVerification.TryLock() {
		return ErrPublicationCleanupBusy
	}
	defer s.cleanupVerification.Unlock()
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
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRevisionConflict
	}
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
	proof := effect.verifyCleanupReadback(readCtx)
	if !proof.cleanupVerified && !proof.baseDrift && !proof.invalidateCI {
		return ErrPublicationCleanupUnverified
	}
	params := store.AdvanceEvalPublicationIntentParams{
		ID: id, Generation: row.Generation, NextStage: row.Stage, Reason: row.Reason,
		NextAttemptAt: row.NextAttemptAt, BaseDrift: proof.baseDrift,
	}
	if proof.cleanupVerified {
		params.NextStage = pubReleased
		params.Reason = pgconv.TextOrNull("cleanup_verified")
		params.NextAttemptAt = publicationTime(time.Now())
		params.CleanupVerified = true
	}
	next, err := q.AdvanceEvalPublicationIntent(ctx, params)
	if err != nil {
		return err
	}
	if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
		PublicationID: id, Invalidate: next.CiBaseDrift || proof.invalidateCI,
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if !proof.cleanupVerified {
		return ErrPublicationCleanupUnverified
	}
	return nil
}

func (e publicationEffect) verifyCleanupReadback(ctx context.Context) (proof publicationResult) {
	row := e.row
	if row.PrNumber.Valid || row.PrID.Valid || row.PrNodeID.Valid {
		if !row.PrNumber.Valid || !row.PrID.Valid || !row.PrNodeID.Valid {
			return proof
		}
		pr, err := e.getDraft(ctx, row.PrNumber.Int64)
		if err != nil || ctx.Err() != nil {
			return proof
		}
		exact := e.matchesPR(pr)
		proof.baseDrift = publicationCIBaseDrift(row, pr)
		proof.invalidateCI = publicationCIStableIdentity(row, pr) && !exact
		if !matchesStoredPublicationPR(row, pr) || !exact || pr.State != forge.MRStateClosed {
			return proof
		}
	} else {
		prs, err := e.listDrafts(ctx)
		if err != nil || len(prs) != 0 {
			return proof
		}
	}
	tip, exists, err := e.tip(ctx)
	if err != nil || ctx.Err() != nil {
		return proof
	}
	proof.invalidateCI = proof.invalidateCI || exists && tip != row.NeutralSha
	// An empty listing cannot settle a create that may still arrive.
	proof.cleanupVerified = !exists && (row.PrNumber.Valid || row.CleanupVerified)
	return proof
}
