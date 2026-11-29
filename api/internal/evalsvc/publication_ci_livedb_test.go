package evalsvc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type publicationCIForge struct {
	forgetest.BaseFake
	pr           forge.DraftMergeRequest
	runs         []forge.DraftCheckRun
	lists, reads int
}

func (f *publicationCIForge) ListDraftCheckRuns(_ context.Context, _ forge.DraftRepository, _ string) ([]forge.DraftCheckRun, error) {
	f.lists++
	return f.runs, nil
}

func (f *publicationCIForge) GetDraftMergeRequest(_ context.Context, _ forge.DraftRepository, _ int64) (forge.DraftMergeRequest, error) {
	f.reads++
	return f.pr, nil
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
		$4, $4, $4, 'refs/heads/uzi/eval/' || e.id || '/' || repeat('a', 32),
		s.target_ref, 604800, 1, 'draft_pending', 'private'
	FROM evals e JOIN eval_publication_settings s ON s.eval_id=e.id WHERE e.id=$1`, f.evalID, id, f.trialID, head)

	prCreated := time.Now().Add(-draftAge).Truncate(time.Microsecond)
	draft, err := f.q.AdvanceEvalPublicationIntent(ctx, store.AdvanceEvalPublicationIntentParams{
		ID: id, Generation: 1, NextStage: pubPublished, NextAttemptAt: publicationTime(prCreated.Add(7 * 24 * time.Hour)),
		PrID: positiveID(100), PrNumber: positiveID(4), PrNodeID: pgconv.TextOrNull("node"),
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
	code := &publicationCIForge{pr: forge.DraftMergeRequest{
		ID: 100, IID: 4, NodeID: "node", PublicationID: id, Draft: true, State: forge.MRStateOpened,
		SourceRepositoryID: projectID, TargetRepositoryID: projectID, SourceRef: draft.SourceRef,
		TargetRef: draft.TargetRef, HeadSHA: head, BaseSHA: base, CreatedAt: prCreated,
	}, runs: []forge.DraftCheckRun{{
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
		return code, "", nil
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
	t.Run("confirmed closed draft", func(t *testing.T) {
		f := newPublicationCIFixture(t, time.Minute)
		f.code.pr.State = forge.MRStateClosed
		f.runtime.tickCI(t.Context())
		row, check := f.currentDraft(t), f.check(t)
		if f.code.lists != 1 || f.code.reads != 1 || row.CiNextPollAt.Valid || !row.Slot.Valid ||
			row.Stage != pubPublished || row.NextAttemptAt.Time.After(time.Now()) ||
			check.State != "no_evidence" || !check.ObservedAt.Valid {
			t.Fatalf("closed draft=%+v check=%+v lists=%d reads=%d", row, check, f.code.lists, f.code.reads)
		}
	})
}
