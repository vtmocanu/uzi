package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	pubReserved     = "reserved"
	pubRefPending   = "ref_pending"
	pubRefCreated   = "ref_created"
	pubDraftPending = "draft_pending"
	pubPublished    = "published"
	pubCleanup      = "cleanup_pending"
	pubManual       = "manual_cleanup"
	pubReleased     = "released"
)

type publicationResult struct {
	stage, reason   string
	next            time.Time
	pr              forge.DraftMergeRequest
	base            string
	cleanupVerified bool
	baseDrift       bool
	invalidateCI    bool
	send            bool
}

func publicationNext(stage, reason string) publicationResult {
	return publicationResult{stage: stage, reason: reason, next: time.Now()}
}

func publicationWait(stage, reason string, duration time.Duration) publicationResult {
	result := publicationNext(stage, reason)
	result.next = result.next.Add(duration)
	return result
}

func publicationPending(stage string) publicationResult {
	result := publicationWait(stage, "", publicationPendingLease)
	result.send = true
	return result
}

func (r publicationRuntime) process(ctx context.Context, row store.EvalPublication) error {
	next, send, err := r.advance(ctx, row, false)
	if err != nil || !send {
		return err
	}
	// Only this invocation can send in the pending generation it committed.
	// A subsequent observation of that generation only reconciles the effect.
	_, _, err = r.advance(ctx, next, true)
	return err
}

func (r publicationRuntime) advance(ctx context.Context, observed store.EvalPublication, send bool) (store.EvalPublication, bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return store.EvalPublication{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return store.EvalPublication{}, false, err
	}
	q := r.q.WithTx(tx)
	result, row, err := r.lockedStep(ctx, q, observed, send)
	if err != nil || result.stage == "" {
		return store.EvalPublication{}, false, err
	}
	params := store.AdvanceEvalPublicationIntentParams{
		ID: row.ID, Generation: row.Generation, NextStage: result.stage, Reason: pgconv.TextOrNull(result.reason),
		NextAttemptAt: publicationTime(result.next), CleanupVerified: result.cleanupVerified, BaseDrift: result.baseDrift,
	}
	if result.pr.ID > 0 {
		params.PrID = pgtype.Int8{Int64: result.pr.ID, Valid: true}
		params.PrNumber = pgtype.Int8{Int64: result.pr.IID, Valid: true}
		params.PrNodeID = pgconv.TextOrNull(result.pr.NodeID)
		params.PrUrl = pgconv.TextOrNull(result.pr.WebURL)
		params.ReviewExpiresAt = publicationTime(result.pr.CreatedAt.Add(time.Duration(row.ReviewLifetimeSeconds) * time.Second))
		params.PublishedBaseSha = pgconv.TextOrNull(result.base)
	}
	next, err := q.AdvanceEvalPublicationIntent(ctx, params)
	if err != nil {
		return store.EvalPublication{}, false, err
	}
	if row.Stage == pubDraftPending && result.pr.ID > 0 && (next.Stage == pubPublished || next.Stage == pubCleanup) {
		if err := q.SeedEvalPublicationChecks(ctx, next.ID); err != nil {
			return store.EvalPublication{}, false, err
		}
		next, err = q.ScheduleEvalPublicationCI(ctx, store.ScheduleEvalPublicationCIParams{
			ID:         next.ID,
			DeadlineAt: publicationTime(result.pr.CreatedAt.Add(publicationCIWindow)),
		})
		if err != nil {
			return store.EvalPublication{}, false, err
		}
	}
	if next.Stage == pubCleanup || next.Stage == pubManual || next.Stage == pubReleased || next.CiBaseDrift {
		if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
			PublicationID: next.ID, Invalidate: next.CiBaseDrift || result.invalidateCI,
		}); err != nil {
			return store.EvalPublication{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return store.EvalPublication{}, false, err
	}
	return next, result.send, nil
}

func (r publicationRuntime) lockedStep(ctx context.Context, q *store.Queries, observed store.EvalPublication, send bool) (publicationResult, store.EvalPublication, error) {
	if err := q.LockEvalOwner(ctx, observed.OwnerUserID); err != nil {
		return publicationResult{}, observed, err
	}
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{RepoID: observed.RepoID, OwnerUserID: observed.OwnerUserID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return publicationResult{}, observed, err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: observed.EvalID, OwnerUserID: observed.OwnerUserID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return publicationResult{}, observed, err
	}
	row, err := q.LockEvalPublicationIntent(ctx, store.LockEvalPublicationIntentParams{ID: observed.ID, Generation: observed.Generation})
	if errors.Is(err, pgx.ErrNoRows) {
		return publicationResult{}, observed, nil
	}
	if err != nil {
		return publicationResult{}, observed, err
	}
	validScope := publicationScopeMatches(scope, row.ConnectionID, row.ForgeProjectID, row.ForgeOrigin)
	authorized := !row.AuthorityRevokedAt.Valid && validScope && scope.Enabled &&
		eval.Revision == row.EvalRevision && eval.RepoID == row.RepoID && eval.ConfirmedAt.Valid && eval.Status != "cancelled"
	if authorized {
		settings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: row.EvalID, OwnerUserID: row.OwnerUserID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return publicationResult{}, row, err
		}
		authorized = !settings.CancelledAt.Valid && settings.ConnectionID == row.ConnectionID &&
			settings.PolicyRevision == row.PolicyRevision && settings.ForgeProjectID == row.ForgeProjectID &&
			settings.ForgeOrigin == row.ForgeOrigin && settings.TargetRef == row.TargetRef &&
			settings.RepositoryVisibility.Valid && settings.RepositoryVisibility == row.RepositoryVisibility
	}
	if authorized {
		authorized, err = publicationPolicyAllows(ctx, q, eval, row.PolicyRevision)
		if err != nil {
			return publicationResult{}, row, err
		}
	}
	if !authorized && !row.AuthorityRevokedAt.Valid {
		if err := q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{EvalID: row.EvalID, OwnerUserID: row.OwnerUserID}); err != nil {
			return publicationResult{}, row, err
		}
		// Revocation has its own generation fence. Resume on the next tick.
		row.Generation++
		return publicationWait(row.Stage, row.Reason.String, 0), row, nil
	}
	if row.Stage == pubReserved {
		if !authorized {
			return publicationNext(pubReleased, "authority_revoked"), row, nil
		}
		return publicationPending(pubRefPending), row, nil
	}
	if row.Stage == pubCleanup && row.Reason.String == "authority_revoked_before_ref" && row.AuthorityRevokedAt.Valid {
		return publicationNext(pubReleased, "authority_revoked"), row, nil
	}
	if !validScope {
		return publicationNext(pubManual, "repository_scope_changed"), row, nil
	}
	switch row.Stage {
	case pubPublished:
		return publicationNext(pubCleanup, row.Reason.String), row, nil
	case pubRefCreated:
		if !authorized {
			return publicationNext(pubCleanup, "authority_revoked"), row, nil
		}
		return publicationPending(pubDraftPending), row, nil
	}

	conn, err := q.GetForgeConnectionForUser(ctx, store.GetForgeConnectionForUserParams{
		ID: row.ConnectionID, UserID: row.OwnerUserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return publicationNext(pubManual, "credential_unavailable"), row, nil
	}
	if err != nil {
		return publicationResult{}, row, err
	}
	code, token, err := r.credential(conn)
	if err != nil || code == nil || token == "" {
		return publicationNext(pubManual, "credential_unavailable"), row, nil
	}
	resolver, ok := code.(evalGitResolver)
	if !ok {
		return publicationNext(pubManual, "draft_unavailable"), row, nil
	}
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryVisibility(row.RepositoryVisibility.String)}
	if authorized && send && (row.Stage == pubRefPending || row.Stage == pubDraftPending) {
		var admission storedAdmission
		if err := json.Unmarshal(eval.AdmissionSummary, &admission); err != nil {
			return publicationResult{}, row, err
		}
		if admission.Publication == nil || admission.Publication.Repository == "" {
			return publicationNext(pubManual, "repository_evidence_unavailable"), row, nil
		}
		repo.Path = admission.Publication.Repository
		repo.TargetRef = row.TargetRef
	}
	clone, err := resolver.ResolveEvalGitURL(ctx, repo, row.ForgeOrigin)
	if err != nil || clone == "" {
		if row.Stage == pubRefPending && send && authorized {
			return publicationNext(pubReleased, "draft_unavailable"), row, nil
		}
		return publicationNext(pubManual, "repository_evidence_unavailable"), row, nil
	}
	effect := publicationEffect{
		row: row, code: code, repo: repo,
		remote: pushbroker.ListRefsOptions{CloneURL: clone, Username: "x-access-token", PAT: token},
	}
	switch row.Stage {
	case pubRefPending:
		if send && authorized {
			result, err := effect.createRef(ctx, q, r.ciPaths)
			return result, row, err
		}
		return effect.reconcileRef(ctx), row, nil
	case pubDraftPending:
		if send && authorized {
			return effect.createDraft(ctx), row, nil
		}
		return effect.reconcileDraft(ctx, forge.DraftMergeRequest{}, !authorized), row, nil
	case pubCleanup:
		return effect.cleanup(ctx), row, nil
	default:
		return publicationResult{}, row, nil
	}
}

type evalGitResolver interface {
	ResolveEvalGitURL(context.Context, forge.DraftRepository, string) (string, error)
}

type publicationEffect struct {
	row    store.EvalPublication
	code   forge.CodeHost
	repo   forge.DraftRepository
	remote pushbroker.ListRefsOptions
}

func (e publicationEffect) tip(ctx context.Context) (string, bool, error) {
	return pushbroker.ReadEvalTip(ctx, e.remote, e.row.SourceRef)
}

func (e publicationEffect) createRef(ctx context.Context, q *store.Queries, ciPaths []string) (publicationResult, error) {
	row := e.row
	trial, err := q.GetEvalPublicationTrial(ctx, store.GetEvalPublicationTrialParams{ID: row.TrialID, EvalID: row.EvalID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return publicationResult{}, err
	}
	if !trial.ArtifactReceiptID.Valid || trial.ArtifactReceiptID.Bytes != row.ArtifactReceiptID ||
		trial.BaseSha != row.BaseSha || trial.HeadSha.String != row.OriginalHeadSha || trial.TreeSha.String != row.TreeSha {
		return publicationNext(pubReleased, "artifact_unavailable"), nil
	}
	manifest, err := verifiedTrialArtifact(ctx, trial)
	if err != nil || manifest.Digest != row.ArtifactDigest || manifest.Neutral != row.NeutralSha {
		return publicationNext(pubReleased, "artifact_invalid"), nil
	}
	if !trial.PublicationScannedAt.Valid || !trial.PublicationScanDigest.Valid || trial.PublicationScanDigest.String != row.ArtifactDigest {
		return publicationNext(pubReleased, "publication_scan_unverified"), nil
	}
	prepared, err := pushbroker.PrepareEvalCreate(ctx, pushbroker.EvalCreateOptions{
		CloneURL: e.remote.CloneURL, Username: e.remote.Username, PAT: e.remote.PAT,
		Ref: row.SourceRef, TargetBranch: strings.TrimPrefix(row.TargetRef, "refs/heads/"),
		BaseSHA: row.BaseSha, TreeSHA: row.TreeSha, NeutralSHA: row.NeutralSha,
		Patch: trial.Patch, Pack: trial.NeutralPack, CIConfigPaths: ciPaths,
	})
	switch {
	case errors.Is(err, pushbroker.ErrRefExists):
		return publicationNext(pubManual, "ref_already_present"), nil
	case errors.Is(err, pushbroker.ErrCIConfigGuard):
		return publicationNext(pubReleased, "ci_config_changed"), nil
	case err != nil:
		return publicationNext(pubReleased, "ref_prepare_failed"), nil
	}
	// Check the fresh ID/visibility binding again after the potentially long
	// pack fetch and reconstruction. The prepared request is tied to this URL.
	resolver := e.code.(evalGitResolver)
	clone, err := resolver.ResolveEvalGitURL(ctx, e.repo, row.ForgeOrigin)
	if err != nil || clone != e.remote.CloneURL {
		return publicationNext(pubReleased, "repository_evidence_unavailable"), nil
	}
	outcome, err := pushbroker.SendEvalCreate(ctx, prepared)
	switch outcome {
	case pushbroker.EvalCreateAcknowledged:
		return publicationNext(pubRefCreated, ""), nil
	case pushbroker.EvalCreateAmbiguousSameTip:
		return publicationNext(pubManual, "ref_same_tip_unacknowledged"), nil
	case pushbroker.EvalCreateForeignTip:
		return publicationNext(pubManual, "ref_foreign_tip"), nil
	case pushbroker.EvalCreateRefused:
		if errors.Is(err, pushbroker.ErrEvalTargetMoved) {
			return publicationNext(pubReleased, "ci_config_changed"), nil
		}
		return publicationNext(pubReleased, "ref_create_refused"), nil
	default:
		return publicationWait(pubRefPending, "ref_create_unacknowledged", publicationPendingLease), nil
	}
}

func (e publicationEffect) reconcileRef(ctx context.Context) publicationResult {
	tip, present, err := e.tip(ctx)
	switch {
	case err != nil:
		return publicationNext(pubManual, "ref_evidence_unavailable")
	case !present:
		// Absence cannot settle an unacknowledged create that may still arrive.
		return publicationNext(pubManual, "ref_absence_unproven")
	case tip == e.row.NeutralSha:
		return publicationNext(pubManual, "ref_same_tip_unacknowledged")
	default:
		return publicationNext(pubManual, "ref_foreign_tip")
	}
}

func (e publicationEffect) matchesPR(pr forge.DraftMergeRequest) bool {
	row := e.row
	return pr.ID > 0 && pr.IID > 0 && pr.NodeID != "" && !pr.CreatedAt.IsZero() &&
		pr.PublicationID == row.ID && pr.SourceRepositoryID == row.ForgeProjectID &&
		pr.TargetRepositoryID == row.ForgeProjectID && pr.SourceRef == row.SourceRef &&
		pr.TargetRef == row.TargetRef && pr.HeadSHA == row.NeutralSha && pr.Draft && !pr.Merged
}

func samePublicationPR(a, b forge.DraftMergeRequest) bool {
	return a.ID == b.ID && a.IID == b.IID && a.NodeID == b.NodeID
}

func matchesStoredPublicationPR(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return row.PrNumber.Valid && pr.IID == row.PrNumber.Int64 && row.PrID.Valid && pr.ID == row.PrID.Int64 &&
		row.PrNodeID.Valid && pr.NodeID == row.PrNodeID.String
}

func (e publicationEffect) createDraft(ctx context.Context) publicationResult {
	row := e.row
	tip, exists, err := e.tip(ctx)
	if err != nil || !exists || tip != row.NeutralSha {
		return publicationNext(pubManual, "draft_ref_unverified")
	}
	before, err := e.code.ListMergeRequestsBySourceHead(ctx, e.repo, row.SourceRef)
	if err != nil || len(before) != 0 {
		return publicationNext(pubManual, "draft_preexisting_or_unverified")
	}
	created, err := e.code.CreateDraftMergeRequest(ctx, e.repo, forge.DraftMergeRequestInput{
		SourceRef: row.SourceRef, TargetRef: row.TargetRef, HeadSHA: row.NeutralSha, PublicationID: row.ID,
	})
	if errors.Is(err, forge.ErrDraftRefused) {
		after, readErr := e.code.ListMergeRequestsBySourceHead(ctx, e.repo, row.SourceRef)
		if readErr == nil && len(after) == 0 {
			return publicationNext(pubCleanup, "draft_unavailable")
		}
		return publicationNext(pubManual, "draft_refusal_unverified")
	}
	if err != nil {
		created = forge.DraftMergeRequest{}
	}
	result := e.reconcileDraft(ctx, created, false)
	if result.stage != pubManual {
		return result
	}
	// Allow one delayed readback. Persist a positive create response even if
	// the immediate reads fail so the next reconciliation has its identity.
	delayed := publicationWait(pubDraftPending, result.reason, publicationPendingLease)
	delayed.baseDrift = result.baseDrift
	if e.matchesPR(created) && created.State == forge.MRStateOpened {
		delayed.pr, delayed.base = created, created.BaseSHA
	}
	return delayed
}

func (e publicationEffect) reconcileDraft(ctx context.Context, ack forge.DraftMergeRequest, revoked bool) publicationResult {
	row := e.row
	refs, err := e.code.ListMergeRequestsBySourceHead(ctx, e.repo, row.SourceRef)
	if err != nil || len(refs) != 1 || !e.matchesPR(refs[0]) {
		return publicationNext(pubManual, "draft_create_unacknowledged")
	}
	if ack.ID > 0 && (!e.matchesPR(ack) || !samePublicationPR(refs[0], ack) || ack.State != forge.MRStateOpened) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	if row.PrID.Valid && !matchesStoredPublicationPR(row, refs[0]) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	base := row.PublishedBaseSha.String
	if ack.ID > 0 {
		base = ack.BaseSHA
	}
	drift := publicationBaseChanged(base, refs[0].BaseSHA)
	pr, err := e.code.GetDraftMergeRequest(ctx, e.repo, refs[0].IID)
	if err != nil || !e.matchesPR(pr) || !samePublicationPR(pr, refs[0]) ||
		(pr.State != forge.MRStateOpened && pr.State != forge.MRStateClosed) {
		result := publicationNext(pubManual, "draft_identity_unverified")
		result.baseDrift = drift
		return result
	}
	drift = drift || publicationBaseChanged(base, pr.BaseSHA)
	tip, exists, err := e.tip(ctx)
	if err != nil || !exists || tip != row.NeutralSha {
		result := publicationNext(pubManual, "draft_ref_unverified")
		result.baseDrift = drift
		return result
	}
	result := publicationNext(pubPublished, "")
	result.pr, result.base, result.baseDrift = pr, ack.BaseSHA, drift
	result.next = pr.CreatedAt.Add(time.Duration(row.ReviewLifetimeSeconds) * time.Second)
	if revoked || pr.State == forge.MRStateClosed {
		result.stage = pubCleanup
		result.next = time.Now()
	} else if e.repo.Path != "" {
		// The driver applies only an existing label ID and rechecks draft
		// identity before mutation. Label errors do not affect custody.
		_ = e.code.AddEvaluationLabel(ctx, e.repo, pr)
	}
	return result
}

func publicationBaseChanged(createBase, observedBase string) bool {
	return createBase != "" && observedBase != "" && createBase != observedBase
}

func (e publicationEffect) cleanup(ctx context.Context) (result publicationResult) {
	var drift, invalidate bool
	defer func() {
		result.baseDrift = drift
		result.invalidateCI = invalidate
	}()
	row := e.row
	tip, exists, err := e.tip(ctx)
	if err != nil || (exists && tip != row.NeutralSha) {
		return publicationNext(pubManual, "cleanup_ref_unverified")
	}
	if row.PrNumber.Valid {
		pr, err := e.code.GetDraftMergeRequest(ctx, e.repo, row.PrNumber.Int64)
		if err == nil {
			drift = publicationCIBaseDrift(row, pr)
			invalidate = matchesStoredPublicationPR(row, pr) && !e.matchesPR(pr)
		}
		if err != nil || !e.matchesPR(pr) || !matchesStoredPublicationPR(row, pr) {
			return publicationNext(pubManual, "cleanup_draft_changed")
		}
		switch {
		case pr.State == forge.MRStateClosed:
			// Includes readback after a close whose acknowledgment was lost.
		case pr.State == forge.MRStateOpened && !row.CleanupVerified && exists:
			closed, readback, observed := e.closeDraft(ctx, pr)
			if observed {
				drift = drift || publicationCIBaseDrift(row, readback)
				invalidate = invalidate || (matchesStoredPublicationPR(row, readback) && !e.matchesPR(readback))
			}
			if !closed {
				return publicationNext(pubManual, "cleanup_close_unverified")
			}
		default:
			return publicationNext(pubManual, "cleanup_draft_changed")
		}
	} else {
		prs, err := e.code.ListMergeRequestsBySourceHead(ctx, e.repo, row.SourceRef)
		if err != nil || len(prs) != 0 {
			return publicationNext(pubManual, "cleanup_draft_absence_unverified")
		}
	}
	if !row.CleanupVerified {
		// Commit closure/absence before sending the independent CAS delete.
		result := publicationNext(pubCleanup, row.Reason.String)
		result.cleanupVerified = true
		return result
	}
	resolver := e.code.(evalGitResolver)
	clone, err := resolver.ResolveEvalGitURL(ctx, e.repo, row.ForgeOrigin)
	if err != nil || clone != e.remote.CloneURL {
		return publicationNext(pubManual, "repository_evidence_unavailable")
	}
	if err := pushbroker.DeleteEvalRef(ctx, pushbroker.DeleteOptions{
		CloneURL: clone, Username: e.remote.Username, PAT: e.remote.PAT,
		Ref: row.SourceRef, ExpectedOldTip: row.NeutralSha,
	}); err != nil {
		return publicationNext(pubManual, "cleanup_delete_unverified")
	}
	reason := row.Reason.String
	if reason == "" {
		reason = "review_ended"
	}
	return publicationNext(pubReleased, reason)
}

func (e publicationEffect) closeDraft(ctx context.Context, pr forge.DraftMergeRequest) (bool, forge.DraftMergeRequest, bool) {
	// The close may have completed even after an error. Require positive readback.
	_, _ = e.code.CloseMergeRequest(ctx, e.repo, pr)
	closed, err := e.code.GetDraftMergeRequest(ctx, e.repo, pr.IID)
	return err == nil && e.matchesPR(closed) && samePublicationPR(pr, closed) && closed.State == forge.MRStateClosed, closed, err == nil
}
