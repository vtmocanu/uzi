package evalsvc

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	publicationCIBatchLimit     = 6
	publicationCIWindow         = time.Hour
	publicationCIReadLimit      = 3 * time.Second
	publicationCIPollLimit      = 5 * time.Second
	publicationCICheckRunLimit  = 300
	publicationCIPersistReserve = 500 * time.Millisecond
	publicationCILockWait       = 150 * time.Millisecond
)

var errPublicationCIOwnerBusy = errors.New("publication CI owner lock busy")

func publicationCIDelay(attempt int32, jitter float64) time.Duration {
	// Jitter across the upper quarter of the capped exponential interval.
	ceiling := min(20*time.Second<<min(attempt, 3), 2*time.Minute)
	return ceiling - time.Duration(float64(ceiling/4)*jitter)
}

func (r publicationRuntime) runCI(ctx context.Context) {
	ticker := time.NewTicker(publicationPoll)
	defer ticker.Stop()
	r.runCIOnTicks(ctx, ticker.C)
}

func (r publicationRuntime) runCIOnTicks(ctx context.Context, ticks <-chan time.Time) {
	for ctx.Err() == nil {
		r.tickCI(ctx)
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
		}
	}
}

func (r publicationRuntime) tickCI(ctx context.Context) {
	// Keep the first pass in deadline order. If contention fills that batch,
	// give other owners a bounded turn even when busy rows must stay eligible.
	if attempted := r.pollDueCI(ctx, nil, false); len(attempted) > 0 && ctx.Err() == nil {
		r.pollDueCI(ctx, attempted, false)
	}
	// Expired drafts use a separate quota and never delay the live evidence pass.
	if ctx.Err() == nil {
		r.pollDueCI(ctx, nil, true)
	}
}

func (r publicationRuntime) pollDueCI(ctx context.Context, exclude []uuid.UUID, expired bool) []uuid.UUID {
	listCtx, cancel := context.WithTimeout(ctx, publicationPoll)
	rows, err := r.q.ListDueEvalPublicationCI(listCtx, store.ListDueEvalPublicationCIParams{
		DueAt: publicationTime(r.ciNow()), BatchLimit: publicationCIBatchLimit,
		EvidenceWindow: pgtype.Interval{Microseconds: publicationCIWindow.Microseconds(), Valid: true},
		Excluded:       exclude, SkipBusyOwners: expired || len(exclude) > 0, ExpiredOnly: expired,
	})
	cancel()
	if err != nil {
		slog.Warn("list due eval publication CI", "error", err)
		return nil
	}
	var contended bool
	for _, row := range rows {
		if ctx.Err() != nil {
			return nil
		}
		itemCtx, cancel := context.WithTimeout(ctx, publicationCIPollLimit)
		err := r.pollCI(itemCtx, row)
		cancel()
		if errors.Is(err, errPublicationCIOwnerBusy) {
			contended = true
			deferred := r.ciNow().Add(2 * publicationPoll)
			pollBudget := publicationPoll + publicationCIBatchLimit*publicationCIPollLimit
			if !row.CiDeadlineAt.Valid || !deferred.Add(pollBudget).Before(row.CiDeadlineAt.Time) {
				continue
			}
			scheduleCtx, cancel := context.WithTimeout(ctx, publicationCILockWait)
			err = r.q.DeferEvalPublicationCI(scheduleCtx, store.DeferEvalPublicationCIParams{
				ID: row.ID, Generation: row.Generation, PriorDeadline: row.CiDeadlineAt,
				PriorNextPoll: row.CiNextPollAt, PriorPollCount: row.CiPollCount,
				DeferredUntil: publicationTime(deferred),
			})
			cancel()
		}
		if err != nil {
			slog.Warn("poll eval publication CI", "publication_id", row.ID, "error", err)
		}
	}
	if !contended || len(rows) < publicationCIBatchLimit {
		return nil
	}
	attempted := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		attempted = append(attempted, row.ID)
	}
	return attempted
}

func (r publicationRuntime) ciNow() time.Time {
	if r.ciClock != nil {
		return r.ciClock()
	}
	return time.Now()
}

func (r publicationRuntime) pollCI(ctx context.Context, observed store.EvalPublication) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicationCIPersistReserve)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	q := r.q.WithTx(tx)
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", publicationCILockWait.String()); err != nil {
		return err
	}
	if err := q.LockEvalOwner(ctx, observed.OwnerUserID); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return errPublicationCIOwnerBusy
		}
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = DEFAULT"); err != nil {
		return err
	}
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{
		RepoID: observed.RepoID, OwnerUserID: observed.OwnerUserID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: observed.EvalID, OwnerUserID: observed.OwnerUserID})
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
	now := r.ciNow()
	if row.Stage != pubPublished || row.CiDeadlineAt != observed.CiDeadlineAt ||
		row.CiPollCount != observed.CiPollCount {
		return nil
	}
	if !row.CiDeadlineAt.Valid && row.ReviewExpiresAt.Valid {
		// Older publishers persisted the forge creation time plus the frozen
		// review lifetime. Recover the original CI window from those values.
		created := row.ReviewExpiresAt.Time.Add(-time.Duration(row.ReviewLifetimeSeconds) * time.Second)
		if err := q.SeedEvalPublicationChecks(ctx, row.ID); err != nil {
			return err
		}
		row, err = q.ScheduleEvalPublicationCI(ctx, store.ScheduleEvalPublicationCIParams{
			ID: row.ID, DeadlineAt: publicationTime(created.Add(publicationCIWindow)),
		})
		if err != nil {
			return err
		}
		now = r.ciNow()
	}
	// A contention-only deferral does not invalidate a poll already admitted
	// from the old due schedule. Real polls advance the count under this lock.
	due := observed.CiNextPollAt
	if !due.Valid {
		due = row.CiNextPollAt
	}
	if !row.CiNextPollAt.Valid || !row.CiDeadlineAt.Valid || !due.Valid || now.Before(due.Time) {
		return tx.Commit(ctx)
	}
	authorized, err := publicationAuthorized(ctx, q, scope, eval, row)
	if err != nil {
		return err
	}
	var snapshot publicationCISnapshot
	active := authorized && now.Before(row.CiDeadlineAt.Time) && !row.CiBaseDrift
	if active {
		conn, err := q.GetForgeConnectionForUser(ctx, store.GetForgeConnectionForUserParams{
			ID: row.ConnectionID, UserID: row.OwnerUserID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			code, _, err := r.credential(conn)
			if err == nil && code != nil {
				snapshot = r.readPublicationCI(ctx, row, code)
			}
		}
	}
	now = r.ciNow()
	if err := savePublicationCIPoll(ctx, q, row, snapshot, now, active && (snapshot.prRead || now.Before(row.CiDeadlineAt.Time))); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type publicationCISnapshot struct {
	pr         forge.DraftMergeRequest
	runs       []forge.DraftCheckRun
	prRead     bool
	observedAt time.Time
	complete   bool
}

func (r publicationRuntime) readPublicationCI(ctx context.Context, row store.EvalPublication, code forge.CodeHost) publicationCISnapshot {
	now := time.Now()
	deadline := minTime(now.Add(publicationCIReadLimit), row.CiDeadlineAt.Time)
	if parentDeadline, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, parentDeadline.Add(-publicationCIPersistReserve))
	}
	if !now.Before(deadline) {
		return publicationCISnapshot{}
	}
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	listDeadline := now.Add(deadline.Sub(now) / 2)
	listCtx, cancelList := context.WithDeadline(readCtx, listDeadline)
	repo := forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryVisibility(row.RepositoryVisibility.String)}
	runs, listErr := code.ListDraftCheckRuns(listCtx, repo, row.NeutralSha)
	complete := listErr == nil && time.Now().Before(listDeadline) && len(runs) <= publicationCICheckRunLimit
	cancelList()
	pr, readErr := code.GetDraftMergeRequest(readCtx, repo, row.PrNumber.Int64)
	readAt := r.ciNow()
	if readErr != nil || readCtx.Err() != nil || !time.Now().Before(deadline) || !readAt.Before(row.CiDeadlineAt.Time) {
		return publicationCISnapshot{}
	}
	return publicationCISnapshot{pr: pr, runs: runs, prRead: true, complete: complete, observedAt: readAt}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func publicationCIStableIdentity(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return row.ForgeProjectID > 0 && row.SourceRef != "" && row.TargetRef != "" &&
		row.NeutralSha != "" && row.PrNodeID.String != "" && pr.ID > 0 && pr.IID > 0 &&
		matchesStoredPublicationPR(row, pr) &&
		pr.SourceRepositoryID == row.ForgeProjectID && pr.TargetRepositoryID == row.ForgeProjectID
}

func publicationCIIdentity(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return publicationCIStableIdentity(row, pr) && pr.PublicationID == row.ID
}

func publicationCIBaseDrift(row store.EvalPublication, pr forge.DraftMergeRequest) bool {
	return publicationCIStableIdentity(row, pr) &&
		(publicationBaseChanged(row.PublishedBaseSha.String, pr.BaseSHA) ||
			(pr.TargetRef != "" && pr.TargetRef != row.TargetRef))
}

func savePublicationCIPoll(ctx context.Context, q *store.Queries, row store.EvalPublication, snapshot publicationCISnapshot, now time.Time, active bool) error {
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

	pr := snapshot.pr
	drift := publicationCIBaseDrift(row, pr)
	exact := publicationCIIdentity(row, pr) && pr.SourceRef == row.SourceRef && pr.TargetRef == row.TargetRef &&
		pr.HeadSHA == row.NeutralSha && row.PublishedBaseSha.Valid && row.PublishedBaseSha.String != "" &&
		pr.BaseSHA == row.PublishedBaseSha.String && pr.Draft && !pr.Merged
	closed := exact && pr.State == forge.MRStateClosed
	valid := exact && pr.State == forge.MRStateOpened && snapshot.complete
	contradicted := snapshot.prRead && (!exact || (!closed && pr.State != forge.MRStateOpened))
	if contradicted || valid {
		if err := recordPublicationCIObservations(ctx, q, row.ID, snapshot, snapshot.observedAt, valid); err != nil {
			return err
		}
	}

	if closed {
		if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{PublicationID: row.ID}); err != nil {
			return err
		}
	}
	// GitHub allows reopening. Keep monitoring the original window even after
	// a closure, without moving the draft's separate cleanup schedule.
	var next pgtype.Timestamptz
	if !drift {
		jitter := rand.Float64() // #nosec G404 -- This jitter spaces polls and protects no secret or identity.
		next = publicationTime(minTime(now.Add(publicationCIDelay(row.CiPollCount, jitter)), row.CiDeadlineAt.Time))
	}
	return q.RecordEvalPublicationCIPoll(ctx, store.RecordEvalPublicationCIPollParams{
		ID: row.ID, PolledAt: publicationTime(now), NextPollAt: next, BaseDrift: drift,
	})
}

func recordPublicationCIObservations(ctx context.Context, q *store.Queries, id uuid.UUID, snapshot publicationCISnapshot, now time.Time, valid bool) error {
	checks, err := q.ListEvalPublicationChecks(ctx, id)
	if err != nil {
		return err
	}
	pr := snapshot.pr
	for _, check := range checks {
		state, runID := "no_evidence", pgtype.Int8{}
		if valid {
			state, runID = attributePublicationCheck(pr, check, snapshot.runs)
		}
		if err := q.RecordEvalTrialCheck(ctx, store.RecordEvalTrialCheckParams{
			PublicationID: id, AppID: check.AppID, CheckName: check.CheckName,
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
	return nil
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
