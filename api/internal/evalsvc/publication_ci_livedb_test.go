package evalsvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type publicationCIForge struct {
	publicationForgeFixture
	runs                                              []forge.DraftCheckRun
	lists, reads                                      int
	listErr, readErr                                  error
	beforeRead                                        func(context.Context)
	beforeList                                        func(context.Context)
	expectedSHA                                       string
	requestedListRepo, requestedReadRepo, requestedPR int64
}

func (f *publicationCIForge) ListDraftCheckRuns(ctx context.Context, repo forge.DraftRepository, sha string) ([]forge.DraftCheckRun, error) {
	f.lists++
	f.requestedListRepo = repo.ID
	if f.expectedSHA != "" && sha != f.expectedSHA {
		return nil, errors.New("poll did not request the neutral SHA")
	}
	if f.beforeList != nil {
		f.beforeList(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.runs, f.listErr
}

func (f *publicationCIForge) GetDraftMergeRequest(ctx context.Context, repo forge.DraftRepository, number int64) (forge.DraftMergeRequest, error) {
	f.reads++
	f.requestedReadRepo, f.requestedPR = repo.ID, number
	if f.beforeRead != nil {
		f.beforeRead(ctx)
	}
	return f.pr, f.readErr
}

type publicationCIFixture struct {
	artifactFixture
	draft   store.EvalPublication
	code    *publicationCIForge
	runtime publicationRuntime
}

func newPublicationCIFixture(t *testing.T, draftAge time.Duration) publicationCIFixture {
	t.Helper()
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	f := newArtifactFixture(t, base, 0)
	ctx := t.Context()
	owner, id := f.worker.UserID, uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	projectID := int64(481100000000) + int64(id.ID())
	exec(`UPDATE forge_connections SET forge_type='github', base_url='https://api.github.com',
		last_verified_at=now() WHERE user_id=$1`, owner)
	exec(`UPDATE repos SET web_url='https://github.com/example/eval', forge_project_id=$2
		WHERE id=(SELECT repo_id FROM evals WHERE id=$1)`, f.evalID, projectID)
	exec(`INSERT INTO eval_publication_settings (eval_id, eval_revision, policy_revision, connection_id,
		forge_origin, forge_project_id, target_ref, expected_checks, repository_visibility)
		SELECT e.id, e.revision, 0, r.connection_id, 'https://api.github.com', r.forge_project_id,
			'refs/heads/main', '[{"app_id":7,"name":"unit"}]', 'private'
		FROM evals e JOIN repos r ON r.id=e.repo_id WHERE e.id=$1`, f.evalID)
	exec(`INSERT INTO eval_publications (
		id, eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
		forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
		tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage, repository_visibility
	)
	SELECT $2, e.id, $3, e.owner_user_id, e.repo_id, s.connection_id, e.revision, 0,
		s.forge_origin, s.forge_project_id, gen_random_uuid(), repeat('d', 64), e.base_sha,
		repeat('e', 40), $4, $4, 'refs/heads/uzi/eval/' || e.id || '/' || repeat('a', 32),
		s.target_ref, 604800, 1, 'draft_pending', 'private'
	FROM evals e JOIN eval_publication_settings s ON s.eval_id=e.id WHERE e.id=$1`, f.evalID, id, f.trialID, head)

	prCreated := time.Now().Add(-draftAge).Truncate(time.Microsecond)
	draft, err := f.q.AdvanceEvalPublicationIntent(ctx, store.AdvanceEvalPublicationIntentParams{
		ID: id, Generation: 1, NextStage: pubPublished, NextAttemptAt: publicationTime(prCreated.Add(7 * 24 * time.Hour)),
		ReviewExpiresAt: publicationTime(prCreated.Add(7 * 24 * time.Hour)),
		PrID:            positiveID(100), PrNumber: positiveID(4), PrNodeID: pgconv.TextOrNull("node"),
		PublishedBaseSha: pgconv.TextOrNull(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.SeedEvalPublicationChecks(ctx, id); err != nil {
		t.Fatal(err)
	}
	deadline := prCreated.Add(time.Hour)
	draft, err = f.q.ScheduleEvalPublicationCI(ctx, store.ScheduleEvalPublicationCIParams{
		ID: id, DeadlineAt: publicationTime(deadline),
	})
	if err != nil || !draft.CiDeadlineAt.Time.Equal(deadline) {
		t.Fatalf("schedule deadline=%v err=%v, want %v", draft.CiDeadlineAt, err, deadline)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.Background(), `UPDATE eval_publications SET ci_next_poll_at=NULL, ci_deadline_at=COALESCE(ci_deadline_at, clock_timestamp()) WHERE id=$1`, id); err != nil {
			t.Error(err)
		}
	})
	pr := forge.DraftMergeRequest{
		ID: 100, IID: 4, NodeID: "node", PublicationID: id, Draft: true, State: forge.MRStateOpened,
		SourceRepositoryID: projectID, TargetRepositoryID: projectID, SourceRef: draft.SourceRef,
		TargetRef: draft.TargetRef, HeadSHA: head, BaseSHA: base, CreatedAt: prCreated,
	}
	code := &publicationCIForge{expectedSHA: head, publicationForgeFixture: publicationForgeFixture{CodeHost: &forgetest.BaseFake{}, pr: pr}, runs: []forge.DraftCheckRun{{
		ID: 99, AppID: 7, Name: "unit", HeadSHA: head, Status: "completed", Conclusion: "success",
		PullRequests: []forge.DraftCheckPullRequest{{
			ID: 100, IID: 4, SourceRepositoryID: projectID, TargetRepositoryID: projectID,
			SourceRef: draft.SourceRef, TargetRef: draft.TargetRef, HeadSHA: head, BaseSHA: base,
		}},
	}}}
	credential := func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID != draft.ConnectionID || conn.UserID != owner {
			t.Fatalf("CI selected a different owner connection: %v / %v", conn.ID, conn.UserID)
		}
		return code, "fixture", nil
	}
	return publicationCIFixture{
		artifactFixture: f, draft: draft, code: code,
		runtime: publicationRuntime{Service: f.svc, credential: credential},
	}
}

func (f publicationCIFixture) check(t *testing.T) store.EvalTrialCheck {
	t.Helper()
	got, err := f.q.ListEvalTrialChecksForOwner(t.Context(), store.ListEvalTrialChecksForOwnerParams{
		EvalID: f.evalID, OwnerUserID: f.worker.UserID,
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("list checks len=%d err=%v", len(got), err)
	}
	return got[0]
}

func (f publicationCIFixture) currentDraft(t *testing.T) store.EvalPublication {
	t.Helper()
	row, err := f.q.LockEvalPublicationIntent(t.Context(), store.LockEvalPublicationIntentParams{
		ID: f.draft.ID, Generation: f.draft.Generation,
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestPublicationCIPicksUpAnotherReplicaWhileCleanupIsFutureLiveDB(t *testing.T) {
	first := newPublicationCIFixture(t, time.Minute)
	second := newPublicationCIFixture(t, time.Minute)
	second.exec(t, "UPDATE eval_publications SET pr_number=5 WHERE id=$1", second.draft.ID)
	second.draft = second.currentDraft(t)
	second.code.pr.IID = second.draft.PrNumber.Int64
	second.code.runs[0].PullRequests[0].IID = second.code.pr.IID
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if first.draft.ForgeProjectID == second.draft.ForgeProjectID {
		t.Fatal("fixtures must use different repositories")
	}
	due := "UPDATE eval_publications SET ci_next_poll_at=now() WHERE id=$1"
	second.exec(t, "UPDATE eval_publications SET ci_next_poll_at=ci_deadline_at WHERE id=$1", second.draft.ID)

	// Keep a forge read in flight while an independent pool makes the next
	// repository due. A tick is a handshake after the previous pass completes.
	started, release := make(chan struct{}), make(chan struct{})
	first.code.beforeRead = func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
	}
	runtime := first.runtime
	runtime.credential = func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID == second.draft.ConnectionID {
			return second.runtime.credential(conn)
		}
		return first.runtime.credential(conn)
	}
	ticks, stopped := make(chan time.Time), make(chan struct{})
	go func() {
		defer close(stopped)
		runtime.runCIOnTicks(ctx, ticks)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	tick := func() {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	writer := second.pool
	if writer == first.pool {
		t.Fatal("fixture pools must represent independent replicas")
	}
	if _, err := writer.Exec(ctx, due, second.draft.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	tick() // Picks up the committed due row without a worker sweep or cleanup.
	close(ticks)
	<-stopped // Shutdown after pass two prevents a later pass from masking a miss.
	for _, f := range []publicationCIFixture{first, second} {
		if f.code.requestedListRepo != f.draft.ForgeProjectID || f.code.requestedReadRepo != f.draft.ForgeProjectID ||
			f.code.requestedPR != f.draft.PrNumber.Int64 {
			t.Fatalf("request coordinates: listing repo=%d read repo=%d PR=%d, want repo=%d PR=%d",
				f.code.requestedListRepo, f.code.requestedReadRepo, f.code.requestedPR, f.draft.ForgeProjectID, f.draft.PrNumber.Int64)
		}
		row := f.currentDraft(t)
		if got := f.check(t); got.State != "passed" || got.ObservedPrID != f.draft.PrID ||
			row.NextAttemptAt != f.draft.NextAttemptAt || row.Stage != pubPublished || !row.Slot.Valid {
			t.Fatalf("CI did not attach evidence independently of cleanup: check=%+v row=%+v", got, row)
		}
	}
}

func TestPublicationCIRestartLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, 20*time.Minute)
	draft, code := f.draft, f.code
	ctx := t.Context()
	base := draft.PublishedBaseSha.String
	f.runtime.tickCI(ctx)
	// A second worker with the old due observation must make no forge calls.
	if err := f.runtime.pollCI(ctx, draft); err != nil {
		t.Fatal(err)
	}
	if got := f.check(t); code.lists != 1 || code.reads != 1 || got.State != "passed" || got.CheckRunID.Int64 != 99 ||
		got.ObservedPrID.Int64 != 100 || got.ObservedSourceRef.String != draft.SourceRef ||
		got.ObservedBaseSha.String != base || !got.ObservedAt.Valid {
		t.Fatalf("first poll lists=%d reads=%d check=%+v", code.lists, code.reads, got)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE eval_publications SET ci_next_poll_at=clock_timestamp() WHERE id=$1`, draft.ID); err != nil {
		t.Fatal(err)
	}
	restarted := publicationRuntime{Service: New(f.pool, nil, nil), credential: f.runtime.credential}
	code.pr.BaseSHA = strings.Repeat("c", 40)
	restarted.tickCI(ctx)
	if got := f.check(t); got.State != "no_evidence" || got.CheckRunID.Valid || got.ObservedBaseSha.String != code.pr.BaseSHA {
		t.Fatalf("drift check=%+v", got)
	}
	row := f.currentDraft(t)
	if !row.CiBaseDrift || row.CiNextPollAt.Valid || row.Stage != pubPublished || !row.Slot.Valid ||
		row.PublishedBaseSha.String != base || !row.CiDeadlineAt.Time.Equal(draft.CiDeadlineAt.Time) {
		t.Fatalf("after drift: row=%+v", row)
	}
	code.pr.BaseSHA = base
	restarted.tickCI(ctx)
	if code.lists != 2 || code.reads != 2 {
		t.Fatalf("drift scheduled another read: lists=%d reads=%d", code.lists, code.reads)
	}
}

func TestPublicationCIDeadlineAndClosureLiveDB(t *testing.T) {
	t.Run("expired before read", func(t *testing.T) {
		f := newPublicationCIFixture(t, time.Hour+time.Minute)
		f.runtime.tickCI(t.Context())
		row, check := f.currentDraft(t), f.check(t)
		if f.code.lists != 0 || f.code.reads != 0 || row.CiNextPollAt.Valid || !row.Slot.Valid ||
			check.State != "no_evidence" || check.ObservedAt.Valid {
			t.Fatalf("expired draft=%+v check=%+v lists=%d reads=%d", row, check, f.code.lists, f.code.reads)
		}
	})
	t.Run("reopened draft invalidates earlier CI", func(t *testing.T) {
		f := newPublicationCIFixture(t, time.Minute)
		ctx := t.Context()
		f.runtime.tickCI(ctx)
		passed := f.check(t)
		if passed.State != "passed" {
			t.Fatalf("initial evidence: %+v", passed)
		}
		f.code.pr.State = forge.MRStateClosed
		f.makeDue(t)
		f.runtime.tickCI(ctx)
		row, check := f.currentDraft(t), f.check(t)
		if f.code.lists != 2 || f.code.reads != 2 || !row.CiNextPollAt.Valid || !row.Slot.Valid ||
			row.Stage != pubPublished || !row.NextAttemptAt.Time.Equal(f.draft.NextAttemptAt.Time) || check != passed {
			t.Fatalf("closed draft=%+v check=%+v lists=%d reads=%d", row, check, f.code.lists, f.code.reads)
		}
		f.code.pr.State = forge.MRStateOpened
		f.code.pr.BaseSHA = strings.Repeat("c", 40)
		// Force only the CI work due from a different query client, leaving
		// the cleanup schedule in the future and using a fresh runtime.
		f.makeDue(t)
		restarted := publicationRuntime{Service: New(f.pool, nil, nil), credential: f.runtime.credential}
		restarted.tickCI(ctx)
		row, check = f.currentDraft(t), f.check(t)
		if f.code.reads != 3 || !row.CiBaseDrift || row.CiNextPollAt.Valid ||
			check.State != "no_evidence" || check.CheckRunID.Valid || check.ObservedBaseSha.String != f.code.pr.BaseSHA ||
			!row.NextAttemptAt.Time.Equal(f.draft.NextAttemptAt.Time) || !row.Slot.Valid {
			t.Fatalf("reopened draft=%+v check=%+v reads=%d", row, check, f.code.reads)
		}
	})

}

func (f publicationCIFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f publicationCIFixture) makeDue(t *testing.T) {
	t.Helper()
	f.exec(t, `UPDATE eval_publications SET ci_next_poll_at=clock_timestamp() WHERE id=$1`, f.draft.ID)
}

func TestPublicationCIRevokedDueLiveDB(t *testing.T) {
	for _, mode := range []string{"disabled repo", "cancelled settings", "revoked generation"} {
		t.Run(mode, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			ctx := t.Context()
			f.runtime.tickCI(ctx)
			before := f.check(t)
			if before.State != "passed" {
				t.Fatalf("initial evidence: %+v", before)
			}
			f.exec(t, `INSERT INTO eval_trial_checks (publication_id, app_id, check_name, state)
				VALUES ($1, 8, 'other', 'pending')`, f.draft.ID)
			f.makeDue(t)
			stale := f.currentDraft(t)
			switch mode {
			case "disabled repo":
				f.exec(t, `UPDATE repos SET enabled=false WHERE id=$1`, f.draft.RepoID)
			case "cancelled settings":
				f.exec(t, `UPDATE eval_publication_settings SET cancelled_at=clock_timestamp() WHERE eval_id=$1`, f.evalID)
			case "revoked generation":
				if err := f.q.RevokeEvalPublicationAuthority(ctx, store.RevokeEvalPublicationAuthorityParams{
					EvalID: f.evalID, OwnerUserID: f.draft.OwnerUserID,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "cancelled settings" {
				if err := f.runtime.pollCI(ctx, stale); err != nil {
					t.Fatal(err)
				}
				f.draft.Generation++
				if row := f.currentDraft(t); !row.CiNextPollAt.Valid || row.CiPollCount != stale.CiPollCount {
					t.Fatalf("stale poll modified revoked row: %+v", row)
				}
			}
			f.runtime.tickCI(ctx)
			checks, err := f.q.ListEvalPublicationChecks(ctx, f.draft.ID)
			if err != nil || len(checks) != 2 || checks[0] != before || checks[1].State != "no_evidence" ||
				checks[1].ObservedAt.Valid || f.code.lists != 1 || f.code.reads != 1 {
				t.Fatalf("revoked poll checks=%+v err=%v lists=%d reads=%d", checks, err, f.code.lists, f.code.reads)
			}
			row := f.currentDraft(t)
			if row.CiNextPollAt.Valid || row.Stage != pubPublished || row.Slot != stale.Slot {
				t.Fatalf("stopped CI changed custody or left a poll scheduled: %+v", row)
			}
		})
	}
}

func TestPublicationCITransientAndLateReadsLiveDB(t *testing.T) {
	for _, mode := range []string{"list error", "incomplete list", "PR error", "late contradiction", "late first result", "complete unattribution", "identity contradiction"} {
		t.Run(mode, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			ctx := t.Context()
			if mode != "late first result" {
				f.runtime.tickCI(ctx)
				if got := f.check(t); got.State != "passed" {
					t.Fatalf("initial evidence: %+v", got)
				}
			}
			before := f.check(t)
			prior := f.currentDraft(t)
			switch mode {
			case "list error":
				f.code.listErr = errors.New("list unavailable")
			case "incomplete list":
				f.code.runs = make([]forge.DraftCheckRun, publicationCICheckRunLimit+1)
			case "PR error":
				f.code.readErr = errors.New("PR unavailable")
			case "late contradiction", "late first result":
				clock := time.Now().Add(time.Second)
				deadline := clock.Add(time.Minute).Truncate(time.Microsecond)
				f.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2 WHERE id=$1`, f.draft.ID, deadline)
				f.runtime.ciClock = func() time.Time { return clock }
				if mode == "late contradiction" {
					f.code.pr.BaseSHA = strings.Repeat("c", 40)
				}
				f.code.beforeRead = func(ctx context.Context) {
					if readDeadline, ok := ctx.Deadline(); !ok || readDeadline.After(deadline) {
						t.Fatalf("PR read deadline %v exceeds window end %v", readDeadline, deadline)
					}
					clock = deadline
				}
			case "complete unattribution":
				f.code.runs = nil
			case "identity contradiction":
				f.code.pr.NodeID = "replacement"
				f.code.listErr = errors.New("list unavailable")
			}
			f.exec(t, `UPDATE eval_publications SET ci_next_poll_at='2000-01-01T00:00:00Z' WHERE id=$1`, f.draft.ID)
			f.runtime.tickCI(ctx)
			got, row := f.check(t), f.currentDraft(t)
			switch mode {
			case "late contradiction", "late first result":
				want := "passed"
				if mode == "late first result" {
					want = "no_evidence"
				}
				if got.State != want ||
					got.ObservedAt != before.ObservedAt || got.CheckRunID != before.CheckRunID ||
					row.CiNextPollAt.Valid || row.CiBaseDrift || row.CiLastPolledAt != prior.CiLastPolledAt ||
					f.code.reads != int(prior.CiPollCount)+1 || f.code.lists != f.code.reads {
					t.Fatalf("late poll check=%+v row=%+v lists=%d reads=%d", got, row, f.code.lists, f.code.reads)
				}
			case "complete unattribution", "identity contradiction":
				if got.State != "no_evidence" || got.CheckRunID.Valid || !got.ObservedAt.Time.After(before.ObservedAt.Time) {
					t.Fatalf("contradiction check=%+v before=%+v", got, before)
				}
			default:
				if got != before || !row.CiNextPollAt.Valid || row.CiPollCount != prior.CiPollCount+1 {
					t.Fatalf("transient read check=%+v before=%+v row=%+v", got, before, row)
				}
			}
		})
	}
}

func TestPublicationCIMixedVersionScheduleLiveDB(t *testing.T) {
	for _, age := range []time.Duration{20 * time.Minute, 2 * time.Hour} {
		t.Run(age.String(), func(t *testing.T) {
			f := newPublicationCIFixture(t, age)
			f.exec(t, `DELETE FROM eval_trial_checks WHERE publication_id=$1`, f.draft.ID)
			f.exec(t, `UPDATE eval_publications SET ci_deadline_at=NULL, ci_next_poll_at=NULL WHERE id=$1`, f.draft.ID)
			restarted := publicationRuntime{Service: New(f.pool, nil, nil), credential: f.runtime.credential}
			restarted.tickCI(t.Context())
			row := f.currentDraft(t)
			if !row.CiDeadlineAt.Time.Equal(f.draft.CiDeadlineAt.Time) {
				t.Fatalf("original deadline=%v recovered=%v", f.draft.CiDeadlineAt, row.CiDeadlineAt)
			}
			if age < time.Hour && f.code.lists == 0 {
				// The scheduling SQL may use a database time just after the
				// runtime's due snapshot. A subsequent tick owns that poll.
				restarted.tickCI(t.Context())
			}
			got := f.check(t)
			if age < time.Hour {
				if got.State != "passed" || f.code.lists != 1 {
					t.Fatalf("recovered active check=%+v lists=%d", got, f.code.lists)
				}
			} else if got.State != "no_evidence" || got.ObservedAt.Valid || f.code.lists != 0 || row.CiNextPollAt.Valid {
				t.Fatalf("recovered expired check=%+v lists=%d row=%+v", got, f.code.lists, row)
			}
			restarted.tickCI(t.Context())
			if again := f.currentDraft(t); !again.CiDeadlineAt.Time.Equal(row.CiDeadlineAt.Time) || f.code.lists > 1 {
				t.Fatalf("restart replaced schedule: %+v", again)
			}
		})
	}
}

func TestPublicationCICleanupMovedTipLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	before := f.check(t)
	if before.State != "passed" {
		t.Fatalf("initial evidence: %+v", before)
	}
	git := newPublicationGitFixture(t, f.draft, false)
	git.tip.Store(strings.Repeat("e", 40))
	f.code.url = git.url
	f.exec(t, `UPDATE eval_publications SET stage='cleanup_pending' WHERE id=$1`, f.draft.ID)
	row, _, err := f.runtime.advance(ctx, f.currentDraft(t), false)
	if err != nil || row.Stage != pubManual || row.Reason.String != "cleanup_ref_unverified" || !row.Slot.Valid ||
		f.code.reads != 1 || git.deletes.Load() != 0 {
		t.Fatalf("cleanup row=%+v err=%v PR reads=%d deletes=%d", row, err, f.code.reads, git.deletes.Load())
	}
	if got := f.check(t); got.State != "no_evidence" || got.CheckRunID.Valid || got.ObservedAt != before.ObservedAt {
		t.Fatalf("cleanup left old evidence: %+v", got)
	}
}

func TestPublicationCITimelyDriftAfterListTimeoutLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	if got := f.check(t); got.State != "passed" {
		t.Fatalf("initial evidence: %+v", got)
	}

	original := f.code.pr
	f.code.pr.BaseSHA = strings.Repeat("c", 40)
	f.code.pr.PublicationID = uuid.Nil
	f.exec(t, "UPDATE eval_publications SET ci_next_poll_at=now() WHERE id=$1", f.draft.ID)
	observed := f.currentDraft(t)
	itemCtx, cancel := context.WithTimeout(ctx, publicationCIPersistReserve+400*time.Millisecond)
	defer cancel()
	var listDeadline time.Time
	f.code.beforeList = func(ctx context.Context) {
		listDeadline, _ = ctx.Deadline()
		<-ctx.Done()
	}
	var readCompleted bool
	f.code.beforeRead = func(ctx context.Context) {
		deadline, _ := ctx.Deadline()
		itemDeadline, _ := itemCtx.Deadline()
		if listDeadline.IsZero() || !deadline.After(listDeadline) ||
			deadline.After(itemDeadline.Add(-publicationCIPersistReserve)) || ctx.Err() != nil {
			t.Fatalf("list deadline=%v read deadline=%v parent deadline=%v read err=%v", listDeadline, deadline, itemDeadline, ctx.Err())
		}
		readCompleted = true
	}
	clock := observed.CiDeadlineAt.Time.Add(-time.Second)
	f.runtime.ciClock = func() time.Time {
		now := clock
		if readCompleted {
			clock = observed.CiDeadlineAt.Time
		}
		return now
	}
	if err := f.runtime.pollCI(itemCtx, observed); err != nil {
		t.Fatal(err)
	}
	row := f.currentDraft(t)
	if got := f.check(t); !readCompleted || !row.CiBaseDrift || row.CiNextPollAt.Valid ||
		got.State != "no_evidence" || got.CheckRunID.Valid || got.ObservedBaseSha.String != f.code.pr.BaseSHA ||
		!got.ObservedAt.Time.Before(observed.CiDeadlineAt.Time) {
		t.Fatalf("lost timely drift: row=%+v check=%+v", row, got)
	}
	f.code.pr = original
	f.code.beforeList, f.code.beforeRead, f.runtime.ciClock = nil, nil, nil
	f.exec(t, "UPDATE eval_publications SET ci_next_poll_at=now() WHERE id=$1", f.draft.ID)
	f.runtime.tickCI(ctx)
	if got := f.check(t); got.State != "no_evidence" || got.CheckRunID.Valid || f.code.reads != 2 {
		t.Fatalf("restored marker and base revived evidence: %+v (reads=%d)", got, f.code.reads)
	}
}

func TestPublicationCIBusyOwnerDefersWholeBatchLiveDB(t *testing.T) {
	blocked := newPublicationCIFixture(t, time.Minute)
	free := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	blocked.exec(t, `UPDATE eval_publications SET ci_next_poll_at=NULL, ci_deadline_at=NULL WHERE id=$1`, blocked.draft.ID)
	now := time.Now().Truncate(time.Microsecond)
	blocked.exec(t, `INSERT INTO eval_publications (
		eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
		forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
		tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage,
		repository_visibility, review_expires_at, ci_deadline_at, ci_next_poll_at
	)
	SELECT p.eval_id, gen_random_uuid(), p.owner_user_id, p.repo_id, p.connection_id, p.eval_revision, p.policy_revision,
		p.forge_origin, p.forge_project_id, p.artifact_receipt_id, p.artifact_digest, p.base_sha, p.original_head_sha,
		p.tree_sha, p.neutral_sha, left(p.source_ref, -1) || n, p.target_ref, p.review_lifetime_seconds, n, 'published',
		p.repository_visibility, p.review_expires_at, $2::timestamptz + CASE n
			WHEN 2 THEN interval '44 seconds'
			WHEN 3 THEN interval '45 seconds'
			WHEN 4 THEN interval '46 seconds'
			ELSE interval '1 hour'
		END, '2000-01-01T00:00:00Z'
	FROM eval_publications p CROSS JOIN generate_series(2, 6) n WHERE p.id=$1`, blocked.draft.ID, now)
	t.Cleanup(func() {
		_, err := blocked.pool.Exec(context.Background(),
			`DELETE FROM eval_publications WHERE eval_id=$1 AND id<>$2`, blocked.evalID, blocked.draft.ID)
		if err != nil {
			t.Error(err)
		}
	})
	free.exec(t, `UPDATE eval_publications SET ci_deadline_at=clock_timestamp() + interval '2 hours' WHERE id=$1`, free.draft.ID)
	runtime := free.runtime
	runtime.ciClock = func() time.Time { return now }
	lock, err := blocked.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if err := blocked.q.WithTx(lock).LockEvalOwner(ctx, blocked.worker.UserID); err != nil {
		t.Fatal(err)
	}
	due, err := blocked.q.ListDueEvalPublicationCI(ctx, store.ListDueEvalPublicationCIParams{
		DueAt: publicationTime(time.Now()), BatchLimit: 6,
		EvidenceWindow: pgtype.Interval{Microseconds: publicationCIWindow.Microseconds(), Valid: true},
	})
	if err != nil || len(due) != 6 {
		t.Fatalf("initial due batch=%d err=%v", len(due), err)
	}
	for _, row := range due {
		if row.OwnerUserID != blocked.draft.OwnerUserID {
			t.Fatalf("free publication appears in first batch: %+v", row)
		}
	}
	ticks := make(chan time.Time)
	close(ticks)
	runtime.runCIOnTicks(ctx, ticks)
	// Deferral consumes ten seconds and must leave more than 35 seconds for a
	// subsequent full batch. The legacy row stays due for schedule recovery.
	for _, before := range due {
		after, err := blocked.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
			ID: before.ID, OwnerUserID: before.OwnerUserID,
		})
		want := before
		if before.Slot.Int32 >= 4 {
			want.CiNextPollAt = publicationTime(now.Add(10 * time.Second))
		}
		if err != nil {
			t.Fatal(err)
		}
		if after.CiNextPollAt.Valid != want.CiNextPollAt.Valid || !after.CiNextPollAt.Time.Equal(want.CiNextPollAt.Time) {
			t.Errorf("slot %d next poll after contention: got %v, want %v", before.Slot.Int32, after.CiNextPollAt, want.CiNextPollAt)
		}
		after.CiNextPollAt = want.CiNextPollAt
		if after != want {
			t.Errorf("slot %d deferral changed publication or CI evidence: %+v", before.Slot.Int32, after)
		}
	}
	if got := free.check(t); free.code.reads != 1 || got.State != "passed" || !got.ObservedAt.Valid {
		t.Fatalf("independent owner did not receive timely evidence: %+v, reads=%d", got, free.code.reads)
	}
}

func TestPublicationCIPollsPastTwoContendedBatchesLiveDB(t *testing.T) {
	ctx := t.Context()
	free := newPublicationCIFixture(t, time.Minute)
	now := time.Now().Truncate(time.Microsecond)
	free.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2 WHERE id=$1`, free.draft.ID, now.Add(15*time.Second))
	for _, due := range []time.Time{time.Unix(1, 0), time.Unix(2, 0)} {
		blocked := newPublicationCIFixture(t, time.Minute)
		blocked.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2, ci_next_poll_at=$3 WHERE id=$1`,
			blocked.draft.ID, now.Add(10*time.Second), due)
		blocked.exec(t, `INSERT INTO eval_publications (
			eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
			forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
			tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage,
			repository_visibility, review_expires_at, ci_deadline_at, ci_next_poll_at
		)
		SELECT p.eval_id, gen_random_uuid(), p.owner_user_id, p.repo_id, p.connection_id, p.eval_revision, p.policy_revision,
			p.forge_origin, p.forge_project_id, p.artifact_receipt_id, p.artifact_digest, p.base_sha, p.original_head_sha,
			p.tree_sha, p.neutral_sha, left(p.source_ref, -1) || n, p.target_ref, p.review_lifetime_seconds, n, 'published',
			p.repository_visibility, p.review_expires_at, p.ci_deadline_at, p.ci_next_poll_at
		FROM eval_publications p CROSS JOIN generate_series(2, 6) n WHERE p.id=$1`, blocked.draft.ID)
		t.Cleanup(func() {
			if _, err := blocked.pool.Exec(context.Background(),
				`DELETE FROM eval_publications WHERE eval_id=$1 AND id<>$2`, blocked.evalID, blocked.draft.ID); err != nil {
				t.Error(err)
			}
		})
		lock, err := blocked.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Rollback(ctx) }()
		if err := blocked.q.WithTx(lock).LockEvalOwner(ctx, blocked.draft.OwnerUserID); err != nil {
			t.Fatal(err)
		}
	}
	// Reconstruct the runtime on each tick to exercise restart-independent selection.
	for tick := range 3 {
		runtime := free.runtime
		runtime.ciClock = func() time.Time { return now.Add(time.Duration(tick) * publicationPoll) }
		runtime.tickCI(ctx)
	}
	if got := free.check(t); free.code.reads != 1 || got.State != "passed" {
		t.Fatalf("contended rows prevented timely CI poll: reads=%d state=%s", free.code.reads, got.State)
	}
}

func TestPublicationCIStaleDeferralLosesToReplicaLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	writer, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	q := f.q.WithTx(writer)
	if err := q.LockEvalOwner(ctx, f.draft.OwnerUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.LockEvalPublicationIntent(ctx, store.LockEvalPublicationIntentParams{
		ID: f.draft.ID, Generation: f.draft.Generation,
	}); err != nil {
		t.Fatal(err)
	}
	next := publicationTime(time.Now().Truncate(time.Microsecond).Add(time.Minute))
	if err := savePublicationCIPoll(ctx, q, f.draft, publicationCISnapshot{
		pr: f.code.pr, runs: f.code.runs, prRead: true, complete: true, observedAt: next.Time.Add(-time.Minute),
	}, next.Time.Add(-time.Minute), true); err != nil {
		t.Fatal(err)
	}
	other, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	pid := other.Conn().PgConn().PID()
	result := make(chan error, 1)
	go func() {
		result <- store.New(other).DeferEvalPublicationCI(ctx, store.DeferEvalPublicationCIParams{
			ID: f.draft.ID, Generation: f.draft.Generation, PriorDeadline: f.draft.CiDeadlineAt,
			PriorNextPoll: f.draft.CiNextPollAt, PriorPollCount: f.draft.CiPollCount, DeferredUntil: next,
		})
	}()
	defer func() {
		cancel()
		if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
			t.Logf("deferral result while releasing the connection: %v", err)
		}
	}()
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE pid=$1 AND wait_event_type='Lock' AND query LIKE '%UPDATE eval_publications%')`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-result
	result <- err
	if err != nil {
		t.Fatal(err)
	}
	row := f.currentDraft(t)
	if row.Generation != f.draft.Generation || row.CiPollCount != f.draft.CiPollCount+1 ||
		!row.CiNextPollAt.Valid || row.CiNextPollAt.Time.Equal(next.Time) || f.check(t).State != "passed" {
		t.Fatalf("stale deferral overrode the successful poll: %+v", row)
	}
}

func TestPublicationCIPollSurvivesEarlierDeferralLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	f.exec(t, `UPDATE eval_publications SET ci_next_poll_at=now(),
		ci_deadline_at=clock_timestamp() + interval '5 seconds' WHERE id=$1`, f.draft.ID)
	observed := f.currentDraft(t)
	deferred := publicationTime(observed.CiDeadlineAt.Time.Add(time.Minute))
	if err := f.q.DeferEvalPublicationCI(ctx, store.DeferEvalPublicationCIParams{
		ID: observed.ID, Generation: observed.Generation, PriorDeadline: observed.CiDeadlineAt,
		PriorNextPoll: observed.CiNextPollAt, PriorPollCount: observed.CiPollCount, DeferredUntil: deferred,
	}); err != nil {
		t.Fatal(err)
	}
	if row := f.currentDraft(t); !row.CiNextPollAt.Time.Equal(deferred.Time) {
		t.Fatalf("deferral did not reach the row: %+v", row)
	}
	f.code.pr.BaseSHA = strings.Repeat("c", 40)
	if err := f.runtime.pollCI(ctx, observed); err != nil {
		t.Fatal(err)
	}
	if row := f.currentDraft(t); !row.CiBaseDrift || row.CiNextPollAt.Valid || f.check(t).State != "no_evidence" {
		t.Fatalf("deferral displaced an already admitted observation: %+v", row)
	}
}

func TestPublicationCICloseDriverOnlyDriftLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	if check := f.check(t); check.State != "passed" || !check.CheckRunID.Valid {
		t.Fatalf("initial CI evidence: %+v", check)
	}
	f.exec(t, `UPDATE eval_publications SET stage=$2, reason=$3 WHERE id=$1`, f.draft.ID, pubCleanup, "review_ended")
	ready := f.currentDraft(t)
	git := newPublicationGitFixture(t, ready, true)
	f.code.url = git.url
	opened := f.code.pr
	f.code.closeObserved = opened
	f.code.closeObserved.CloseBaseDrift = true
	f.code.close = func(_ forge.DraftRepository, pr forge.DraftMergeRequest) error {
		if pr != opened {
			t.Fatalf("close used unexpected draft: %+v", pr)
		}
		// The ordinary readback confirms closure at the original base. Only
		// the close driver's response carries evidence of intermediate drift.
		f.code.pr.State = forge.MRStateClosed
		return errors.New("fixture close acknowledgement lost")
	}
	if err := f.runtime.process(ctx, ready); err != nil {
		t.Fatal(err)
	}
	row, err := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
		ID: ready.ID, OwnerUserID: ready.OwnerUserID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Stage != pubCleanup || row.Reason.String != "review_ended" || !row.CleanupVerified ||
		!row.CiBaseDrift || row.Slot != ready.Slot || row.Generation != ready.Generation+2 ||
		f.code.closed != 1 || git.deleteAttempts.Load() != 0 || git.tip.Load() != ready.NeutralSha {
		t.Fatalf("close did not record drift and retain custody: row=%+v closes=%d deletes=%d",
			row, f.code.closed, git.deleteAttempts.Load())
	}
	if check := f.check(t); check.State != "no_evidence" || check.CheckRunID.Valid {
		t.Fatalf("driver-only drift retained CI evidence: %+v", check)
	}
}

func TestPublicationCICloseConflictInvalidatesEvidenceLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*forge.DraftMergeRequest)
		want   string
		graded bool
	}{
		{"head moved", func(pr *forge.DraftMergeRequest) { pr.HeadSHA = strings.Repeat("c", 40) }, "no_evidence", false},
		{"owner closed draft", func(pr *forge.DraftMergeRequest) { pr.State = forge.MRStateClosed }, "passed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			ctx := t.Context()
			f.runtime.tickCI(ctx)
			if check := f.check(t); check.State != "passed" || !check.CheckRunID.Valid {
				t.Fatalf("initial CI evidence: %+v", check)
			}
			f.exec(t, `UPDATE eval_publications SET stage=$2, reason=$3 WHERE id=$1`, f.draft.ID, pubCleanup, closePending+"review_ended")
			pending := f.currentDraft(t)
			git := newPublicationGitFixture(t, pending, false)
			f.code.url = git.url
			f.code.closeObserved = f.code.pr
			tc.mutate(&f.code.closeObserved)
			f.code.close = func(forge.DraftRepository, forge.DraftMergeRequest) error {
				return errors.Join(forge.ErrDraftPreSend, forge.ErrDraftEvidence, forge.ErrDraftEvidenceConflict)
			}
			row, send, err := f.runtime.advance(ctx, pending, true)
			if err != nil || send || row.Stage != pubManual || row.Reason.String != "cleanup_draft_changed" ||
				row.Slot != pending.Slot || f.code.closed != 1 || git.deleteAttempts.Load() != 0 {
				t.Fatalf("close conflict lost custody: row=%+v send=%v closes=%d deletes=%d err=%v",
					row, send, f.code.closed, git.deleteAttempts.Load(), err)
			}
			if check := f.check(t); check.State != tc.want || check.CheckRunID.Valid != tc.graded {
				t.Fatalf("close conflict CI evidence: %+v, want %s", check, tc.want)
			}
		})
	}
}

func TestPublicationCIPrioritizesLastUsableWindowLiveDB(t *testing.T) {
	ctx := t.Context()
	urgent := newPublicationCIFixture(t, time.Minute)
	now := time.Now().Truncate(time.Microsecond)
	urgent.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2 WHERE id=$1`, urgent.draft.ID, now.Add(8*time.Second))
	credentials := map[uuid.UUID]PublicationCredential{urgent.draft.ConnectionID: urgent.runtime.credential}
	slowRows := make([]publicationCIFixture, 0, publicationCIBatchLimit)
	for range publicationCIBatchLimit {
		f := newPublicationCIFixture(t, time.Minute)
		f.exec(t, `UPDATE eval_publications SET ci_next_poll_at=$2 WHERE id=$1`, f.draft.ID, now.Add(-time.Minute))
		f.code.beforeRead = func(context.Context) { now = now.Add(2 * time.Second) }
		credentials[f.draft.ConnectionID] = f.runtime.credential
		slowRows = append(slowRows, f)
	}
	expired := newPublicationCIFixture(t, time.Minute)
	expired.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2 WHERE id=$1`, expired.draft.ID, now.Add(-time.Second))
	runtime := urgent.runtime
	runtime.ciClock = func() time.Time { return now }
	runtime.credential = func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		credential, ok := credentials[conn.ID]
		if !ok {
			t.Fatalf("unexpected forge read for %s", conn.ID)
		}
		return credential(conn)
	}
	runtime.tickCI(ctx)
	if got := urgent.check(t); urgent.code.reads != 1 || got.State != "passed" {
		t.Fatalf("urgent draft missed the evidence window: reads=%d state=%s", urgent.code.reads, got.State)
	}
	if got := expired.check(t); expired.code.reads != 0 || got.State != "no_evidence" {
		t.Fatalf("expired draft was not settled separately: reads=%d state=%s", expired.code.reads, got.State)
	}
	pending := 0
	for _, f := range slowRows {
		if f.check(t).State == "pending" && f.currentDraft(t).CiNextPollAt.Valid {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("want one ordinary draft still pending after the bounded pass, got %d", pending)
	}
}
