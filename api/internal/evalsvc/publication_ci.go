package evalsvc

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	publicationCIWindow        = time.Hour
	publicationCIReadLimit     = 3 * time.Second
	publicationCIPollLimit     = 5 * time.Second
	publicationCICheckRunLimit = 300
)

func publicationCIDelay(attempt int32, jitter float64) time.Duration {
	// Jitter across the upper quarter of the capped exponential interval.
	ceiling := min(20*time.Second<<min(attempt, 3), 2*time.Minute)
	return ceiling - time.Duration(float64(ceiling/4)*jitter)
}

func (r publicationRuntime) runCI(ctx context.Context) {
	ticker := time.NewTicker(publicationPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		r.tickCI(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r publicationRuntime) tickCI(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, publicationPoll)
	rows, err := r.q.ListDueEvalPublicationCI(listCtx, store.ListDueEvalPublicationCIParams{
		DueAt: publicationTime(time.Now()), BatchLimit: 6,
	})
	cancel()
	if err != nil {
		slog.Warn("list due eval publication CI", "error", err)
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		itemCtx, cancel := context.WithTimeout(ctx, publicationCIPollLimit)
		err := r.pollCI(itemCtx, row)
		cancel()
		if err != nil {
			slog.Warn("poll eval publication CI", "publication_id", row.ID, "error", err)
		}
	}
}

func (r publicationRuntime) pollCI(ctx context.Context, observed store.EvalPublication) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.q.WithTx(tx)
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{
		RepoID: observed.RepoID, OwnerUserID: observed.OwnerUserID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	row, err := q.LockEvalPublicationIntent(ctx, store.LockEvalPublicationIntentParams{ID: observed.ID, Generation: observed.Generation})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now()
	if row.Stage != pubPublished || !row.CiNextPollAt.Valid || !row.CiDeadlineAt.Valid ||
		!row.CiNextPollAt.Time.Equal(observed.CiNextPollAt.Time) || row.CiPollCount != observed.CiPollCount ||
		now.Before(row.CiNextPollAt.Time) {
		return nil
	}
	var snapshot publicationCISnapshot
	active := now.Before(row.CiDeadlineAt.Time)
	if active && !row.CiBaseDrift && publicationScopeMatches(scope, row.ConnectionID, row.ForgeProjectID, row.ForgeOrigin) {
		conn, err := q.GetForgeConnectionForUser(ctx, store.GetForgeConnectionForUserParams{
			ID: row.ConnectionID, UserID: row.OwnerUserID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			code, _, err := r.credential(conn)
			if err == nil && code != nil {
				snapshot = readPublicationCI(ctx, row, code)
			}
		}
	}
	now = time.Now()
	if err := savePublicationCIPoll(ctx, q, row, snapshot, now, active); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type publicationCISnapshot struct {
	pr       forge.DraftMergeRequest
	runs     []forge.DraftCheckRun
	complete bool
}

func readPublicationCI(ctx context.Context, row store.EvalPublication, code forge.CodeHost) publicationCISnapshot {
	deadline := time.Now().Add(publicationCIReadLimit)
	// Share one budget across listing and independent PR readback.
	ctx, cancel := context.WithDeadline(ctx, minTime(deadline, row.CiDeadlineAt.Time))
	defer cancel()
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryVisibility(row.RepositoryVisibility.String)}
	runs, listErr := code.ListDraftCheckRuns(ctx, repo, row.NeutralSha)
	pr, readErr := code.GetDraftMergeRequest(ctx, repo, row.PrNumber.Int64)
	if ctx.Err() != nil || readErr != nil {
		return publicationCISnapshot{}
	}
	return publicationCISnapshot{pr: pr, runs: runs, complete: listErr == nil && len(runs) <= publicationCICheckRunLimit}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func publicationCIIdentity(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return row.ForgeProjectID > 0 && row.SourceRef != "" && row.TargetRef != "" &&
		row.NeutralSha != "" && row.PrNodeID.String != "" && pr.ID > 0 && pr.IID > 0 &&
		matchesStoredPublicationPR(row, pr) && pr.PublicationID == row.ID &&
		pr.SourceRepositoryID == row.ForgeProjectID && pr.TargetRepositoryID == row.ForgeProjectID
}

func publicationCIBaseDrift(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return publicationCIIdentity(row, pr) &&
		(publicationBaseChanged(row.PublishedBaseSha.String, pr.BaseSHA) ||
			(pr.TargetRef != "" && pr.TargetRef != row.TargetRef))
}

func savePublicationCIPoll(ctx context.Context, q *store.Queries, row store.EvalPublication, snapshot publicationCISnapshot, now time.Time, active bool) error {
	pr := snapshot.pr
	drift := publicationCIBaseDrift(row, pr)
	exact := publicationCIIdentity(row, pr) && pr.SourceRef == row.SourceRef && pr.TargetRef == row.TargetRef &&
		pr.HeadSHA == row.NeutralSha && row.PublishedBaseSha.Valid && row.PublishedBaseSha.String != "" &&
		pr.BaseSHA == row.PublishedBaseSha.String && pr.Draft && !pr.Merged
	closed := publicationCIIdentity(row, pr) && pr.State == forge.MRStateClosed
	expired := !now.Before(row.CiDeadlineAt.Time)
	valid := !row.CiBaseDrift && !drift && exact && pr.State == forge.MRStateOpened && snapshot.complete && !expired

	if !active {
		if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
			PublicationID: row.ID, Invalidate: row.CiBaseDrift,
		}); err != nil {
			return err
		}
		return q.RecordEvalPublicationCIPoll(ctx, store.RecordEvalPublicationCIPollParams{
			ID: row.ID, PolledAt: row.CiLastPolledAt,
		})
	}
	checks, err := q.ListEvalPublicationChecks(ctx, row.ID)
	if err != nil {
		return err
	}
	for _, check := range checks {
		state, runID := "no_evidence", pgtype.Int8{}
		switch {
		case valid:
			state, runID = attributePublicationCheck(pr, check, snapshot.runs)
		case closed && exact && !row.CiBaseDrift && (check.State == "passed" || check.State == "failed"):
			state, runID = check.State, check.CheckRunID
		}
		if err := q.RecordEvalTrialCheck(ctx, store.RecordEvalTrialCheckParams{
			PublicationID: row.ID, AppID: check.AppID, CheckName: check.CheckName,
			State: state, CheckRunID: runID, ObservedAt: publicationTime(now),
			ObservedPrID: positiveID(pr.ID), ObservedPrNumber: positiveID(pr.IID),
			ObservedSourceRepositoryID: positiveID(pr.SourceRepositoryID),
			ObservedTargetRepositoryID: positiveID(pr.TargetRepositoryID),
			ObservedSourceRef:          pgconv.TextOrNull(pr.SourceRef), ObservedTargetRef: pgconv.TextOrNull(pr.TargetRef),
			ObservedHeadSha: observedCICommit(pr.HeadSHA), ObservedBaseSha: observedCICommit(pr.BaseSHA),
		}); err != nil {
			return err
		}
	}
	var next pgtype.Timestamptz
	// Continue monitoring even after a positive result so later drift can
	// invalidate it. Proven drift and exact closure end collection.
	if !expired && !closed && !drift && !row.CiBaseDrift {
		next = publicationTime(minTime(now.Add(publicationCIDelay(row.CiPollCount, rand.Float64())), row.CiDeadlineAt.Time))
	}
	return q.RecordEvalPublicationCIPoll(ctx, store.RecordEvalPublicationCIPollParams{
		ID: row.ID, PolledAt: publicationTime(now), NextPollAt: next, BaseDrift: drift, Closed: closed,
	})
}

var publicationCICommit = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func observedCICommit(sha string) pgtype.Text {
	if !publicationCICommit.MatchString(sha) {
		return pgtype.Text{}
	}
	return pgconv.TextOrNull(sha)
}

func positiveID(id int64) pgtype.Int8 {
	return pgtype.Int8{Int64: id, Valid: id > 0}
}

func attributePublicationCheck(pr forge.DraftMergeRequest, check store.EvalTrialCheck, runs []forge.DraftCheckRun) (string, pgtype.Int8) {
	if check.AppID <= 0 || check.CheckName == "" || pr.ID <= 0 || pr.IID <= 0 ||
		pr.SourceRepositoryID <= 0 || pr.TargetRepositoryID <= 0 || pr.SourceRef == "" || pr.TargetRef == "" ||
		!publicationCICommit.MatchString(pr.HeadSHA) || !publicationCICommit.MatchString(pr.BaseSHA) {
		return "no_evidence", pgtype.Int8{}
	}
	want := forge.DraftCheckPullRequest{
		ID: pr.ID, IID: pr.IID, SourceRepositoryID: pr.SourceRepositoryID, TargetRepositoryID: pr.TargetRepositoryID,
		SourceRef: pr.SourceRef, TargetRef: pr.TargetRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
	}
	var match forge.DraftCheckRun
	for _, run := range runs {
		if run.AppID != check.AppID || run.Name != check.CheckName || run.HeadSHA != pr.HeadSHA {
			continue
		}
		for _, association := range run.PullRequests {
			if association != want {
				if association.ID == pr.ID ||
					(association.TargetRepositoryID == pr.TargetRepositoryID && association.IID == pr.IID) {
					return "no_evidence", pgtype.Int8{}
				}
				continue
			}
			if match.ID != 0 || run.ID <= 0 {
				return "no_evidence", pgtype.Int8{}
			}
			match = run
		}
	}
	if match.ID == 0 {
		return "no_evidence", pgtype.Int8{}
	}
	switch match.Status {
	case "queued", "in_progress", "requested", "waiting", "pending":
		return "pending", positiveID(match.ID)
	case "completed":
		switch match.Conclusion {
		case "success":
			return "passed", positiveID(match.ID)
		case "failure", "timed_out", "action_required":
			return "failed", positiveID(match.ID)
		}
	}
	return "no_evidence", pgtype.Int8{}
}
