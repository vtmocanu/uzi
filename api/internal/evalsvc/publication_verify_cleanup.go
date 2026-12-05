package evalsvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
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
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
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
	if row.Stage == pubDraftPending || row.Stage == pubRefPending || row.Stage == pubReserved || row.Stage == pubRefCreated {
		return ErrPublicationCleanupUnverified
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
	currentRepo, err := code.ResolveDraftRepository(readCtx, row.ForgeProjectID)
	if err != nil || currentRepo.ID != row.ForgeProjectID {
		return ErrPublicationCleanupUnverified
	}
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: currentRepo.Visibility}
	var clone string
	if heldForDraftRename(row) {
		if !row.RepositoryVisibility.Valid || currentRepo.Visibility != forge.RepositoryVisibility(row.RepositoryVisibility.String) {
			return ErrPublicationCleanupUnverified
		}
		routeCtx, cancel := context.WithTimeout(readCtx, publicationReadLimit)
		clone, err = resolver.ResolveEvalGitURL(routeCtx, repo, row.ForgeOrigin)
		cancel()
	} else {
		clone, err = resolvePublicationGitURL(readCtx, resolver, repo, row.ForgeOrigin)
	}
	if err != nil || clone == "" {
		return ErrPublicationCleanupUnverified
	}
	effect := publicationEffect{row: row, code: code, repo: repo}
	proof := effect.verifyCleanupReadback(readCtx)
	if !proof.cleanupVerified && !proof.baseDrift && !proof.invalidateCI {
		return ErrPublicationCleanupUnverified
	}
	var drift bool
	if proof.cleanupVerified {
		next, err := q.AdvanceEvalPublicationIntent(ctx, store.AdvanceEvalPublicationIntentParams{
			ID: id, Generation: row.Generation, NextStage: pubReleased,
			Reason: pgconv.TextOrNull("cleanup_verified"), NextAttemptAt: publicationTime(time.Now()),
			BaseDrift: proof.baseDrift, CleanupVerified: true,
		})
		if err != nil {
			return err
		}
		drift = next.CiBaseDrift
	} else {
		drift, err = q.InvalidateEvalPublicationCI(ctx, store.InvalidateEvalPublicationCIParams{
			ID: id, Generation: row.Generation, BaseDrift: proof.baseDrift,
		})
		if err != nil {
			return err
		}
	}
	if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
		PublicationID: id, Invalidate: drift || proof.invalidateCI,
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

func heldForDraftRename(row store.EvalPublication) bool {
	return row.Stage == pubManual && row.Reason.String == draftRouteRenamed &&
		!row.PrNumber.Valid && !row.PrID.Valid && !row.PrNodeID.Valid
}

func (e publicationEffect) verifyCleanupReadback(ctx context.Context) (proof publicationResult) {
	row := e.row
	if heldForDraftRename(row) {
		reader, ok := e.code.(forge.DraftEvidenceReader)
		if !ok {
			return proof
		}
		prs, err := reader.ListMergeRequestsBySourceHeadBound(ctx, e.repo, row.SourceRef)
		if err != nil || len(prs) != 0 || ctx.Err() != nil {
			return proof
		}
		tip, exists, err := reader.ReadDraftRef(ctx, e.repo, row.SourceRef)
		proof.cleanupVerified = err == nil && ctx.Err() == nil && !exists && tip == ""
		return proof
	}
	confirmedPR := false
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
		prs, err := e.listBoundDrafts(ctx)
		if err != nil {
			return proof
		}
		// An identity-matched observation can invalidate CI without proving closure.
		for _, listed := range prs {
			proof.baseDrift = proof.baseDrift || publicationCIBaseDrift(row, listed)
			proof.invalidateCI = proof.invalidateCI || publicationCIStableIdentity(row, listed) && !e.matchesPR(listed)
		}
		if len(prs) != 1 || !e.matchesPR(prs[0]) ||
			!samePublicationPR(pr, prs[0]) || prs[0].State != forge.MRStateClosed {
			return proof
		}
		confirmedPR = true
	} else {
		prs, err := e.listBoundDrafts(ctx)
		if err != nil {
			return proof
		}
		switch {
		case len(prs) == 0 && row.CleanupVerified:
			// The automatic cleanup already proved there was no draft.
		case len(prs) == 1 && row.Stage == pubManual && row.GuardedTargetSha.Valid && lostDraftAcknowledgement(row.Reason.String):
			candidate := prs[0]
			if !e.matchesPR(candidate) || candidate.State != forge.MRStateClosed {
				return proof
			}
			pr, err := e.getDraft(ctx, candidate.IID)
			if err != nil || !e.matchesPR(pr) || !samePublicationPR(pr, candidate) || pr.State != forge.MRStateClosed {
				return proof
			}
			confirmedPR = true
		default:
			return proof
		}
	}
	reader, ok := e.code.(forge.DraftEvidenceReader)
	if !ok {
		return proof
	}
	tip, exists, err := reader.ReadDraftRef(ctx, e.repo, row.SourceRef)
	if err != nil || ctx.Err() != nil {
		return proof
	}
	proof.invalidateCI = proof.invalidateCI || exists && tip != row.NeutralSha
	proof.cleanupVerified = !exists && (confirmedPR || row.CleanupVerified)
	return proof
}

// The legacy draft_ref_unverified reason was also written before the mutation.
func lostDraftAcknowledgement(reason string) bool {
	switch reason {
	case "draft_create_unacknowledged", "draft_identity_unverified", "draft_create_ref_unverified":
		return true
	default:
		return false
	}
}
