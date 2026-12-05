package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	pubReserved               = "reserved"
	pubRefPending             = "ref_pending"
	pubRefCreated             = "ref_created"
	pubDraftPending           = "draft_pending"
	pubPublished              = "published"
	pubCleanup                = "cleanup_pending"
	pubManual                 = "manual_cleanup"
	pubReleased               = "released"
	closePending              = "cleanup_close_pending:"
	deletePending             = "cleanup_delete_pending:"
	publicationReadLimit      = 10 * time.Second
	publicationSettlementTime = 5 * time.Second
	publicationRefSendReserve = publicationReadLimit + pushbroker.MaxCreateRefDuration + time.Second
	draftRouteRenamed         = "draft_route_renamed"
)

type publicationResult struct {
	stage, reason   string
	next            time.Time
	pr              forge.DraftMergeRequest
	base            string
	guardedTarget   string
	cleanupVerified bool
	readUnresolved  bool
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

// retryPublicationRead allows three attempts with 100ms then 200ms backoff.
// The operation context bounds total time, and limit bounds each attempt.
// Callers must only pass reads or operations whose retryable errors prove no send.
func retryPublicationRead[T any](ctx context.Context, limit time.Duration, op func(context.Context) (T, error), terminal ...error) (T, error) {
	for attempt := 0; ; attempt++ {
		readCtx, cancel := context.WithTimeout(ctx, limit)
		value, err := op(readCtx)
		cancel()
		if attempt == 2 || !retryablePublicationObservation(err) {
			return value, err
		}
		for _, stop := range terminal {
			if errors.Is(err, stop) {
				return value, err
			}
		}
		timer := time.NewTimer(100 * time.Millisecond << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return value, ctx.Err()
		case <-timer.C:
		}
	}
}

func retryablePublicationObservation(err error) bool {
	if err == nil || errors.Is(err, forge.ErrDraftEvidence) || errors.Is(err, forge.ErrUnsupported) ||
		errors.Is(err, forge.ErrResponseTooLarge) || errors.Is(err, pushbroker.ErrInvalidRef) ||
		errors.Is(err, pushbroker.ErrRefAdvertisementTooLarge) || errors.Is(err, transport.ErrRepositoryNotFound) ||
		errors.Is(err, transport.ErrAuthenticationRequired) || errors.Is(err, transport.ErrAuthorizationFailed) {
		return false
	}
	var classified interface{ Class() forge.ErrorClass }
	if errors.As(err, &classified) {
		// The forge currently classifies HTTP 404 as Other.
		switch forge.Class(err) {
		case forge.ErrorClassTimeout, forge.ErrorClassNetwork, forge.ErrorClassServerError, forge.ErrorClassRateLimited:
			return true
		default:
			return false
		}
	}
	return true
}

type publicationSendFailure uint8

const (
	publicationPossiblySent publicationSendFailure = iota
	publicationPreSendTransient
	publicationPreSendDefinitive
)

func classifyPublicationSendFailure(provenPreSend bool, err error) publicationSendFailure {
	if !provenPreSend {
		return publicationPossiblySent
	}
	if retryablePublicationObservation(err) {
		return publicationPreSendTransient
	}
	return publicationPreSendDefinitive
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
		GuardedTargetSha: pgconv.TextOrNull(result.guardedTarget),
		NextAttemptAt:    publicationTime(result.next), CleanupVerified: result.cleanupVerified, BaseDrift: result.baseDrift,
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
	authorized, err := publicationAuthorized(ctx, q, scope, eval, row)
	if err != nil {
		return publicationResult{}, row, err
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
	// Leave time on the original transaction context after outbound work stops.
	refSender := authorized && send && row.Stage == pubRefPending
	draftSender := authorized && send && row.Stage == pubDraftPending
	outboundDeadline := time.Now().Add(publicationOperationLimit - publicationSettlementTime)
	if deadline, ok := ctx.Deadline(); (refSender || draftSender) && ok {
		if cutoff := deadline.Add(-publicationSettlementTime); cutoff.Before(outboundDeadline) {
			outboundDeadline = cutoff
		}
	}
	ctx, cancel := context.WithDeadline(ctx, outboundDeadline)
	defer cancel()
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryVisibility(row.RepositoryVisibility.String)}
	var consented forge.DraftRepository
	if authorized && (row.Stage == pubRefPending && send || row.Stage == pubDraftPending) {
		var admission storedAdmission
		if err := json.Unmarshal(eval.AdmissionSummary, &admission); err != nil && send {
			return publicationResult{}, row, err
		}
		if disclosure := admission.Publication; disclosure != nil && disclosure.Mode == publishDraftPR &&
			disclosure.RepoID == row.RepoID && disclosure.PolicyRevision == row.PolicyRevision &&
			disclosure.Audience == repo.Visibility && disclosure.TargetRef == row.TargetRef && disclosure.Repository != "" {
			consented = repo
			consented.Path, consented.TargetRef = disclosure.Repository, disclosure.TargetRef
		}
		if send {
			if consented.Path == "" {
				return publicationNext(pubManual, "repository_evidence_unavailable"), row, nil
			}
			repo = consented
		}
	}
	if refSender && !publicationRefBudgetAvailable(ctx, r.refNow(), 0) {
		return publicationNext(pubReleased, "ref_prepare_failed"), row, nil
	}
	clone, err := resolvePublicationGitURL(ctx, resolver, repo, row.ForgeOrigin)
	if refSender && !publicationRefBudgetAvailable(ctx, r.refNow(), 0) {
		return publicationNext(pubReleased, "ref_prepare_failed"), row, nil
	}
	if draftSender && errors.Is(err, forge.ErrDraftRouteRenamed) {
		return publicationNext(pubManual, draftRouteRenamed), row, nil
	}
	if err != nil || clone == "" {
		if retryablePublicationObservation(err) {
			stage := row.Stage
			if stage == pubCleanup {
				return publicationCleanupReadRetry(row, send), row, nil
			}
			if send && authorized && stage == pubRefPending {
				stage = pubReserved
			}
			if send && authorized && stage == pubDraftPending {
				stage = pubRefCreated
			}
			return publicationWait(stage, row.Reason.String, publicationRetry), row, nil
		}
		if row.Stage == pubRefPending && send && authorized {
			return publicationNext(pubReleased, "draft_unavailable"), row, nil
		}
		return publicationNext(pubManual, "repository_evidence_unavailable"), row, nil
	}
	effect := publicationEffect{
		row: row, code: code, repo: repo, consented: consented,
		remote: pushbroker.ListRefsOptions{CloneURL: clone, Username: "x-access-token", PAT: token},
	}
	switch row.Stage {
	case pubRefPending:
		if send && authorized {
			result, err := effect.createRef(ctx, q, r.ciPaths, r.refNow)
			return result, row, err
		}
		return effect.reconcileRef(ctx), row, nil
	case pubDraftPending:
		if send && authorized {
			return effect.createDraft(ctx), row, nil
		}
		return effect.reconcileDraft(ctx, forge.DraftMergeRequest{}, !authorized), row, nil
	case pubCleanup:
		return effect.cleanup(ctx, send), row, nil
	default:
		return publicationResult{}, row, nil
	}
}

type evalGitResolver interface {
	ResolveEvalGitURL(context.Context, forge.DraftRepository, string) (string, error)
}

type publicationEffect struct {
	row       store.EvalPublication
	code      forge.CodeHost
	repo      forge.DraftRepository
	consented forge.DraftRepository
	remote    pushbroker.ListRefsOptions
}

func (e publicationEffect) tip(ctx context.Context) (string, bool, error) {
	type refTip struct {
		sha     string
		present bool
	}
	tip, err := retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) (refTip, error) {
		sha, present, err := pushbroker.ReadEvalTip(ctx, e.remote, e.row.SourceRef)
		return refTip{sha, present}, err
	}, pushbroker.ErrInvalidRef, pushbroker.ErrRefAdvertisementTooLarge)
	return tip.sha, tip.present, err
}

func resolvePublicationGitURL(ctx context.Context, resolver evalGitResolver, repo forge.DraftRepository, origin string) (string, error) {
	return retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) (string, error) {
		return resolver.ResolveEvalGitURL(ctx, repo, origin)
	})
}

func (e publicationEffect) listDrafts(ctx context.Context, preflight bool) ([]forge.DraftMergeRequest, error) {
	return retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) ([]forge.DraftMergeRequest, error) {
		prs, err := e.code.ListMergeRequestsBySourceHead(ctx, e.repo, e.row.SourceRef)
		if preflight && errors.Is(err, forge.ErrDraftListObservedMatch) {
			// A later retry could obscure a positive pre-mutation observation.
			return nil, forge.ErrDraftEvidence
		}
		return prs, err
	})
}

func (e publicationEffect) listBoundDrafts(ctx context.Context) ([]forge.DraftMergeRequest, error) {
	reader, ok := e.code.(forge.DraftEvidenceReader)
	if !ok {
		return nil, forge.ErrUnsupported
	}
	return retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) ([]forge.DraftMergeRequest, error) {
		return reader.ListMergeRequestsBySourceHeadBound(ctx, e.repo, e.row.SourceRef)
	})
}

func (e publicationEffect) getDraft(ctx context.Context, number int64) (forge.DraftMergeRequest, error) {
	return retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) (forge.DraftMergeRequest, error) {
		return e.code.GetDraftMergeRequest(ctx, e.repo, number)
	})
}

func publicationRefBudgetAvailable(ctx context.Context, now time.Time, reserve time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || (now.Before(deadline) && deadline.Sub(now) >= reserve))
}

func preparePublicationRef(ctx context.Context, options pushbroker.EvalCreateOptions, now func() time.Time) (*pushbroker.PreparedEvalCreate, bool, error) {
	deadline, hasDeadline := ctx.Deadline()
	cutoff := deadline.Add(-publicationRefSendReserve)
	for attempt := 0; ; attempt++ {
		extended := attempt == 3
		attemptDeadline := time.Now().Add(pushbroker.MaxCreateRefDuration)
		if extended && cutoff.Before(attemptDeadline) {
			attemptDeadline = cutoff
		}
		attemptCtx, cancel := context.WithDeadline(ctx, attemptDeadline)
		if err := attemptCtx.Err(); err != nil {
			cancel()
			return nil, extended, err
		}
		prepared, err := pushbroker.PrepareEvalCreate(attemptCtx, options)
		attemptErr := attemptCtx.Err()
		cancel()
		var unavailable *pushbroker.EvalUploadUnavailableError
		if errors.As(err, &unavailable) && unavailable.RetryAfter {
			return nil, extended, err
		}
		if attemptErr != nil {
			err = publicationPreparationAttemptError(err, attemptErr)
			prepared = nil
		}
		if extended || !retryPublicationPreparation(err) {
			return prepared, extended, err
		}
		delay := 100 * time.Millisecond << attempt
		if attempt == 2 && (unavailable == nil || !hasDeadline || !now().Add(delay).Before(cutoff)) {
			return nil, false, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
}

// A deadline supersedes an incomplete read or guard walk. Preserve a
// definitive preparation result even if the attempt expired as it returned.
func publicationPreparationAttemptError(err, attemptErr error) error {
	if attemptErr != nil && !definitivePublicationPreparationError(err) {
		return attemptErr
	}
	return err
}

func definitivePublicationPreparationError(err error) bool {
	return errors.Is(err, pushbroker.ErrCIConfigPathChanged) || errors.Is(err, pushbroker.ErrRefExists) ||
		errors.Is(err, pushbroker.ErrInvalidRef) || errors.Is(err, evalartifact.ErrInvalid) ||
		errors.Is(err, evalartifact.ErrTooLarge) || errors.Is(err, pushbroker.ErrPackTooLarge)
}

func retryPublicationPreparation(err error) bool {
	if !retryablePublicationObservation(err) || errors.Is(err, context.Canceled) || definitivePublicationPreparationError(err) {
		return false
	}
	// A snapshot transport error can be inside the CI guard wrapper. Only an
	// actual guard refusal is a permanent judgment about the candidate.
	return !errors.Is(err, pushbroker.ErrCIConfigGuard) || errors.Is(err, pushbroker.ErrEvalSnapshotRead)
}

func publicationPreparationFailureReason(err error) string {
	var unavailable *pushbroker.EvalUploadUnavailableError
	switch {
	case errors.Is(err, pushbroker.ErrRefExists):
		return "ref_already_present"
	case errors.As(err, &unavailable), errors.Is(err, pushbroker.ErrEvalSnapshotRead):
		return "ref_prepare_failed"
	case errors.Is(err, pushbroker.ErrCIConfigGuard):
		return "ci_config_changed"
	default:
		return "ref_prepare_failed"
	}
}

func (e publicationEffect) createRef(ctx context.Context, q *store.Queries, ciPaths []string, now func() time.Time) (publicationResult, error) {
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
	options := pushbroker.EvalCreateOptions{
		CloneURL: e.remote.CloneURL, Username: e.remote.Username, PAT: e.remote.PAT,
		Ref: row.SourceRef, TargetBranch: strings.TrimPrefix(row.TargetRef, "refs/heads/"),
		BaseSHA: row.BaseSha, TreeSHA: row.TreeSha, NeutralSHA: row.NeutralSha,
		Patch: trial.Patch, Pack: trial.NeutralPack, CIConfigPaths: ciPaths,
	}
	prepared, extended, err := preparePublicationRef(ctx, options, now)
	if err != nil {
		return publicationNext(pubReleased, publicationPreparationFailureReason(err)), nil
	}
	// Check the fresh ID/visibility binding again after the potentially long
	// pack fetch and reconstruction. The prepared request is tied to this URL.
	resolver := e.code.(evalGitResolver)
	var clone string
	if extended {
		routeCtx, cancel := context.WithTimeout(ctx, publicationReadLimit)
		clone, err = resolver.ResolveEvalGitURL(routeCtx, e.repo, row.ForgeOrigin)
		if routeErr := routeCtx.Err(); routeErr != nil && err == nil {
			err = routeErr
		}
		cancel()
		if !publicationRefBudgetAvailable(ctx, now(), pushbroker.MaxCreateRefDuration) {
			return publicationNext(pubReleased, "ref_prepare_failed"), nil
		}
	} else {
		clone, err = resolvePublicationGitURL(ctx, resolver, e.repo, row.ForgeOrigin)
	}
	if retryablePublicationObservation(err) {
		return publicationWait(pubReserved, row.Reason.String, publicationRetry), nil
	}
	if err != nil || clone != e.remote.CloneURL {
		return publicationNext(pubReleased, "repository_evidence_unavailable"), nil
	}
	// Rebinding has finished, so only the broker's send and readback remain.
	if !publicationRefBudgetAvailable(ctx, now(), pushbroker.MaxCreateRefDuration) {
		return publicationNext(pubReleased, "ref_prepare_failed"), nil
	}
	outcome, err := pushbroker.SendEvalCreate(ctx, prepared)
	switch outcome {
	case pushbroker.EvalCreatePreSend:
		if classifyPublicationSendFailure(true, err) == publicationPreSendTransient {
			return publicationWait(pubReserved, "ref_receive_discovery_retry", publicationRetry), nil
		}
		return publicationNext(pubReleased, "ref_create_refused"), nil
	case pushbroker.EvalCreatePreexistingSameTip, pushbroker.EvalCreatePreexistingForeignTip:
		return publicationNext(pubReleased, "ref_already_present"), nil
	case pushbroker.EvalCreateAcknowledged:
		result := publicationNext(pubRefCreated, "")
		result.guardedTarget = prepared.LiveTargetTip()
		return result, nil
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
	case retryablePublicationObservation(err):
		return publicationWait(pubRefPending, e.row.Reason.String, publicationRetry)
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
	if retryablePublicationObservation(err) {
		return publicationWait(pubRefCreated, "draft_read_retry", publicationRetry)
	}
	if err != nil || !exists || tip != row.NeutralSha {
		return publicationNext(pubManual, "draft_ref_unverified")
	}
	before, err := e.listDrafts(ctx, true)
	if errors.Is(err, forge.ErrDraftRouteRenamed) {
		return publicationNext(pubManual, draftRouteRenamed)
	}
	if retryablePublicationObservation(err) {
		return publicationWait(pubRefCreated, "draft_read_retry", publicationRetry)
	}
	if err != nil || len(before) != 0 {
		return publicationNext(pubManual, "draft_preexisting_or_unverified")
	}
	tips, err := retryPublicationRead(ctx, publicationReadLimit, func(ctx context.Context) (pushbroker.EvalDraftTips, error) {
		return pushbroker.ReadEvalDraftTips(ctx, e.remote, row.SourceRef, row.TargetRef)
	})
	if retryablePublicationObservation(err) {
		return publicationWait(pubRefCreated, "draft_read_retry", publicationRetry)
	}
	if err != nil || tips.Source != row.NeutralSha {
		return publicationNext(pubManual, "draft_ref_unverified")
	}
	// The source ref was created under a guard for one target tip. Do not
	// open a draft (and trigger automation) on a different target snapshot.
	if !row.GuardedTargetSha.Valid {
		return publicationNext(pubCleanup, "draft_target_unverified")
	}
	if tips.Target != row.GuardedTargetSha.String {
		return publicationNext(pubCleanup, "draft_target_changed")
	}
	created, err := e.code.CreateDraftMergeRequest(ctx, e.repo, forge.DraftMergeRequestInput{
		SourceRef: row.SourceRef, TargetRef: row.TargetRef, HeadSHA: row.NeutralSha, PublicationID: row.ID,
	})
	if errors.Is(err, forge.ErrDraftEvidenceConflict) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	preSend := errors.Is(err, forge.ErrDraftPreSend)
	if preSend && errors.Is(err, forge.ErrDraftRouteRenamed) {
		return publicationNext(pubManual, draftRouteRenamed)
	}
	sendFailure := classifyPublicationSendFailure(preSend, err)
	if sendFailure == publicationPreSendTransient {
		return publicationWait(pubRefCreated, "draft_route_retry", publicationRetry)
	}
	if sendFailure == publicationPreSendDefinitive || errors.Is(err, forge.ErrDraftRefused) {
		after, readErr := e.listBoundDrafts(ctx)
		if retryablePublicationObservation(readErr) {
			return publicationWait(pubCleanup, "draft_unavailable", publicationRetry)
		}
		if readErr == nil && len(after) == 0 {
			return publicationNext(pubCleanup, "draft_unavailable")
		}
		return publicationNext(pubManual, "draft_refusal_unverified")
	}
	acknowledged := e.matchesPR(created) && created.State == forge.MRStateOpened
	if err != nil && !acknowledged {
		created = forge.DraftMergeRequest{}
	}
	result := e.reconcileDraft(ctx, created, false)
	if result.readUnresolved {
		delayed := publicationWait(pubDraftPending, result.reason, publicationPendingLease)
		delayed.baseDrift = result.baseDrift
		result = delayed
	}
	// A validated acknowledgement supplies custody evidence even when the
	// independent readback is incomplete or contradictory.
	if acknowledged && (result.stage == pubManual || result.stage == pubDraftPending) {
		result.pr, result.base = created, created.BaseSHA
		result.baseDrift = result.baseDrift || publicationBaseChanged(row.GuardedTargetSha.String, created.BaseSHA)
	}
	return result
}

func (e publicationEffect) reconcileDraft(ctx context.Context, ack forge.DraftMergeRequest, revoked bool) publicationResult {
	row := e.row
	if ack.ID > 0 && (!e.matchesPR(ack) || ack.State != forge.MRStateOpened) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	refs, err := e.listDrafts(ctx, false)
	if err != nil || len(refs) != 1 || !e.matchesPR(refs[0]) {
		result := publicationNext(pubManual, "draft_create_unacknowledged")
		if retryablePublicationObservation(err) {
			result = publicationWait(pubDraftPending, result.reason, publicationRetry)
			result.readUnresolved = true
		} else if err == nil && len(refs) == 0 {
			result.readUnresolved = true
		}
		return result
	}
	if ack.ID > 0 && !samePublicationPR(refs[0], ack) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	if row.PrID.Valid && !matchesStoredPublicationPR(row, refs[0]) {
		return publicationNext(pubManual, "draft_ack_conflict")
	}
	base := row.PublishedBaseSha.String
	if ack.ID > 0 {
		base = ack.BaseSHA
	}
	// The guarded tip can establish drift even when a lost acknowledgement
	// left no publish baseline. It cannot establish the base used by the create.
	comparisonBase := base
	if comparisonBase == "" {
		comparisonBase = row.GuardedTargetSha.String
	}
	drift := publicationBaseChanged(comparisonBase, refs[0].BaseSHA) ||
		publicationBaseChanged(row.GuardedTargetSha.String, base)
	pr, err := e.getDraft(ctx, refs[0].IID)
	if err != nil || !e.matchesPR(pr) || !samePublicationPR(pr, refs[0]) ||
		(pr.State != forge.MRStateOpened && pr.State != forge.MRStateClosed) {
		result := publicationNext(pubManual, "draft_identity_unverified")
		if retryablePublicationObservation(err) {
			result = publicationWait(pubDraftPending, result.reason, publicationRetry)
			result.readUnresolved = true
		}
		result.baseDrift = drift
		return result
	}
	drift = drift || publicationBaseChanged(comparisonBase, pr.BaseSHA)
	tip, exists, err := e.tip(ctx)
	if err != nil || !exists || tip != row.NeutralSha {
		result := publicationNext(pubManual, "draft_create_ref_unverified")
		if retryablePublicationObservation(err) {
			result = publicationWait(pubDraftPending, result.reason, publicationRetry)
			result.readUnresolved = true
		}
		result.baseDrift = drift
		return result
	}
	result := publicationNext(pubPublished, "")
	result.pr, result.base, result.baseDrift = pr, ack.BaseSHA, drift
	result.next = pr.CreatedAt.Add(time.Duration(row.ReviewLifetimeSeconds) * time.Second)
	if revoked || pr.State == forge.MRStateClosed {
		result.stage = pubCleanup
		result.next = time.Now()
	} else if e.consented.Path != "" {
		// Recovery proves custody by stable ID. Labeling additionally requires
		// the original consented route, revalidated under the authority fence.
		resolver := e.code.(evalGitResolver)
		clone, err := resolvePublicationGitURL(ctx, resolver, e.consented, row.ForgeOrigin)
		if err == nil && clone == e.remote.CloneURL {
			_ = e.code.AddEvaluationLabel(ctx, e.consented, pr)
		}
	}
	return result
}

func publicationBaseChanged(createBase, observedBase string) bool {
	return createBase != "" && observedBase != "" && createBase != observedBase
}

// Only the invocation holding the send generation can prove it stopped
// before mutation. Reconciliation must retain any existing attempt marker.
func publicationCleanupReadRetry(row store.EvalPublication, send bool) publicationResult {
	reason := row.Reason.String
	if send {
		reason = strings.TrimPrefix(strings.TrimPrefix(reason, closePending), deletePending)
		return publicationWait(pubCleanup, reason, publicationRetry)
	}
	if strings.HasPrefix(reason, closePending) {
		return publicationNext(pubManual, "cleanup_close_unverified")
	}
	if strings.HasPrefix(reason, deletePending) {
		return publicationNext(pubManual, "cleanup_delete_unverified")
	}
	return publicationWait(pubCleanup, reason, publicationRetry)
}

func (e publicationEffect) cleanup(ctx context.Context, send bool) (result publicationResult) {
	var drift, invalidate bool
	defer func() {
		result.baseDrift = drift
		result.invalidateCI = invalidate
	}()
	row := e.row
	priorReason, closeAttempted := strings.CutPrefix(row.Reason.String, closePending)
	tip, exists, err := e.tip(ctx)
	invalidate = err == nil && exists && tip != row.NeutralSha
	if retryablePublicationObservation(err) {
		return publicationCleanupReadRetry(row, send)
	}
	if err != nil || invalidate {
		return publicationNext(pubManual, "cleanup_ref_unverified")
	}
	if row.PrNumber.Valid {
		pr, err := e.getDraft(ctx, row.PrNumber.Int64)
		if err == nil {
			drift = publicationCIBaseDrift(row, pr)
			invalidate = matchesStoredPublicationPR(row, pr) && !e.matchesPR(pr)
		}
		if retryablePublicationObservation(err) {
			return publicationCleanupReadRetry(row, send)
		}
		if err != nil || !e.matchesPR(pr) || !matchesStoredPublicationPR(row, pr) {
			return publicationNext(pubManual, "cleanup_draft_changed")
		}
		switch {
		case pr.State == forge.MRStateClosed:
			// Includes readback after a close whose acknowledgment was lost.
		case pr.State == forge.MRStateOpened && !row.CleanupVerified && exists:
			if !closeAttempted {
				result := publicationPending(pubCleanup)
				result.reason = closePending + priorReason
				return result
			}
			if !send {
				return publicationNext(pubManual, "cleanup_close_unverified")
			}
			// The driver can lose the acknowledgment after issuing the close.
			// Once called, require positive readback before settling custody.
			observed, closeErr := e.code.CloseMergeRequest(ctx, e.repo, pr)
			drift = drift || observed.CloseBaseDrift
			if e.matchesPR(observed) && samePublicationPR(pr, observed) {
				drift = drift || publicationCIBaseDrift(row, observed)
			}
			if errors.Is(closeErr, forge.ErrDraftEvidenceConflict) {
				invalidate = invalidate || (matchesStoredPublicationPR(row, observed) && !e.matchesPR(observed))
				return publicationNext(pubManual, "cleanup_draft_changed")
			}
			if classifyPublicationSendFailure(errors.Is(closeErr, forge.ErrDraftPreSend), closeErr) == publicationPreSendTransient {
				return publicationWait(pubCleanup, priorReason, publicationRetry)
			}
			readback, err := e.getDraft(ctx, pr.IID)
			if retryablePublicationObservation(err) {
				return publicationWait(pubCleanup, row.Reason.String, publicationPendingLease)
			}
			if err != nil {
				return publicationNext(pubManual, "cleanup_close_unverified")
			}
			drift = drift || publicationCIBaseDrift(row, readback)
			invalidate = invalidate || (matchesStoredPublicationPR(row, readback) && !e.matchesPR(readback))
			if !e.matchesPR(readback) || !samePublicationPR(pr, readback) {
				return publicationNext(pubManual, "cleanup_close_unverified")
			}
			if readback.State == forge.MRStateOpened {
				return publicationWait(pubCleanup, row.Reason.String, publicationPendingLease)
			}
			if readback.State != forge.MRStateClosed {
				return publicationNext(pubManual, "cleanup_close_unverified")
			}
		default:
			return publicationNext(pubManual, "cleanup_draft_changed")
		}
	} else {
		prs, err := e.listBoundDrafts(ctx)
		if retryablePublicationObservation(err) {
			return publicationCleanupReadRetry(row, send)
		}
		if err != nil || len(prs) != 0 {
			return publicationNext(pubManual, "cleanup_draft_absence_unverified")
		}
	}
	if !row.CleanupVerified {
		// Commit closure/absence before sending the independent CAS delete.
		result := publicationNext(pubCleanup, priorReason)
		result.cleanupVerified = true
		return result
	}
	reason, pending := strings.CutPrefix(row.Reason.String, deletePending)
	if !exists {
		// PR and listing reads may have raced a ref restoration. Confirm
		// absence again before releasing custody without a CAS delete.
		tip, exists, err = e.tip(ctx)
		if retryablePublicationObservation(err) {
			return publicationCleanupReadRetry(row, send)
		}
		foreign := err == nil && exists && tip != row.NeutralSha
		invalidate = invalidate || foreign
		if err != nil || foreign {
			return publicationNext(pubManual, "cleanup_ref_unverified")
		}
	}
	if exists {
		if !pending {
			// Commit a one-shot send generation. After a lost transaction or
			// response, only a fresh read proving absence can settle it.
			result := publicationPending(pubCleanup)
			result.reason = deletePending + reason
			return result
		}
		if !send {
			return publicationNext(pubManual, "cleanup_delete_unverified")
		}
		resolver := e.code.(evalGitResolver)
		clone, err := resolvePublicationGitURL(ctx, resolver, e.repo, row.ForgeOrigin)
		if retryablePublicationObservation(err) {
			return publicationCleanupReadRetry(row, send)
		}
		if err != nil || clone != e.remote.CloneURL {
			return publicationNext(pubManual, "repository_evidence_unavailable")
		}
		options := pushbroker.DeleteOptions{
			CloneURL: clone, Username: e.remote.Username, PAT: e.remote.PAT,
			Ref: row.SourceRef, ExpectedOldTip: row.NeutralSha,
		}
		// The broker returns ErrEvalDeleteUnknown for every unresolved
		// post-send outcome. Only discovery failures can be retried here.
		_, err = retryPublicationRead(ctx, pushbroker.MaxDeleteDuration, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, pushbroker.DeleteEvalRef(ctx, options)
		}, pushbroker.ErrEvalDeleteUnknown, pushbroker.ErrEvalForeignTip, pushbroker.ErrInvalidRef)
		switch {
		case errors.Is(err, pushbroker.ErrEvalDeleteUnknown):
			return publicationWait(pubCleanup, row.Reason.String, publicationPendingLease)
		case errors.Is(err, pushbroker.ErrEvalForeignTip):
			invalidate = true
			return publicationNext(pubManual, "cleanup_ref_unverified")
		case retryablePublicationObservation(err):
			return publicationCleanupReadRetry(row, send)
		case err != nil:
			return publicationNext(pubManual, "cleanup_delete_unverified")
		}
	}
	if reason == "" {
		reason = "review_ended"
	}
	return publicationNext(pubReleased, reason)
}
