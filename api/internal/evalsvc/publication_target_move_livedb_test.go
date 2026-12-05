package evalsvc

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type publicationTargetMoveForge struct {
	*publicationCIForge
	afterCreateList func(context.Context) error
}

func (f *publicationTargetMoveForge) ListMergeRequestsBySourceHead(ctx context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	if f.pr.ID != 0 && f.afterCreateList != nil {
		return nil, f.afterCreateList(ctx)
	}
	return f.publicationForgeFixture.ListMergeRequestsBySourceHead(ctx, repo, ref)
}

func TestPublicationTargetMoveAfterFinalReadLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage string
	}{
		{"complete readback", pubPublished},
		{"readback reaches outbound cutoff", pubDraftPending},
		{"definitive readback error", pubManual},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPublicationTargetMoveAfterFinalRead(t, tc.stage)
		})
	}
}

func testPublicationTargetMoveAfterFinalRead(t *testing.T, wantStage string) {
	t.Helper()
	ctx := t.Context()
	f := newPublicationCIFixture(t, time.Minute)
	pending := commitPublicationRenameSend(t, f)
	report := func() Report {
		t.Helper()
		got, err := f.svc.Report(ctx, pending.OwnerUserID, pending.EvalID)
		if err != nil || len(got.Publications) != 1 || got.Publications[0].TrialID != pending.TrialID {
			t.Fatalf("report for publication trial: %+v, err=%v", got.Publications, err)
		}
		return got
	}
	before := report()
	git := newPublicationGitFixture(t, pending, true)
	host := &publicationTargetMoveForge{publicationCIForge: f.code}
	f.runtime.credential = publicationRenameCredential(t, pending, host)
	f.code.url = git.url

	ack := f.code.pr
	ack.BaseSHA = strings.Repeat("c", 40)
	f.code.runs[0].PullRequests[0].BaseSHA = ack.BaseSHA
	f.code.pr = forge.DraftMergeRequest{}
	f.code.create = func(repo forge.DraftRepository, in forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		if repo.ID != pending.ForgeProjectID || in.SourceRef != pending.SourceRef ||
			in.TargetRef != pending.TargetRef || in.HeadSHA != pending.NeutralSha || in.PublicationID != pending.ID {
			t.Fatalf("draft used wrong route or identity: repo=%+v input=%+v", repo, in)
		}
		if git.uploadReads.Load() != 2 || git.targetTip.Load() != pending.GuardedTargetSha.String {
			t.Fatalf("expected source read and final guarded-tip read before create: uploads=%d tip=%s", git.uploadReads.Load(), git.targetTip.Load())
		}
		git.targetTip.Store(ack.BaseSHA)
		f.code.pr = ack
		return ack, nil
	}

	itemCtx := ctx
	var readDeadline time.Time
	switch wantStage {
	case pubDraftPending:
		// Model an item whose earlier work used most of the real 60s budget.
		// The draft sender can spend 1s on outbound work, leaving 5s to settle.
		started := time.Now().Add(-(publicationOperationLimit - publicationSettlementTime - time.Second))
		var cancel context.CancelFunc
		itemCtx, cancel = context.WithDeadline(ctx, started.Add(publicationOperationLimit))
		defer cancel()
		host.afterCreateList = func(ctx context.Context) error {
			readDeadline, _ = ctx.Deadline()
			<-ctx.Done()
			return ctx.Err()
		}
	case pubManual:
		host.afterCreateList = func(context.Context) error { return forge.ErrDraftEvidence }
	}
	if _, send, err := f.runtime.advance(itemCtx, pending, true); err != nil || send {
		t.Fatalf("draft settlement after target moved: send=%v err=%v", send, err)
	}
	host.afterCreateList = nil
	row := readPublicationRename(t, f)
	assertCustody := func(row store.EvalPublication, stage string) {
		t.Helper()
		if row.Stage != stage || !row.CiBaseDrift || row.Slot != pending.Slot ||
			!matchesStoredPublicationPR(row, ack) || row.PublishedBaseSha.String != ack.BaseSHA ||
			row.CleanupVerified || git.tip.Load() != pending.NeutralSha || host.creates != 1 ||
			host.closed != 0 || git.deleteAttempts.Load() != 0 {
			t.Fatalf("target movement did not commit drift and draft custody: stage=%s drift=%v slot=%v PR=%v/%v/%v base=%v creates=%d closes=%d deletes=%d",
				row.Stage, row.CiBaseDrift, row.Slot, row.PrID, row.PrNumber, row.PrNodeID, row.PublishedBaseSha,
				host.creates, host.closed, git.deleteAttempts.Load())
		}
	}
	assertCustody(row, wantStage)
	if row.Generation != pending.Generation+1 || row.Reason.String != "publication_base_drift" {
		t.Fatalf("settled generation=%d reason=%q, want %d and publication_base_drift", row.Generation, row.Reason.String, pending.Generation+1)
	}
	if wantStage == pubDraftPending {
		deadline, _ := itemCtx.Deadline()
		if !readDeadline.Equal(deadline.Add(-publicationSettlementTime)) || itemCtx.Err() != nil {
			t.Fatalf("readback left no settlement reserve: read deadline %v, item deadline %v, item err %v",
				readDeadline, deadline, itemCtx.Err())
		}
		if got := report().Publications[0].CIOnLiveTarget; got != nil {
			t.Fatalf("pending draft showed CI evidence: %+v", got)
		}
		f.exec(t, "UPDATE eval_publications SET next_attempt_at=clock_timestamp() WHERE id=$1", row.ID)
		if err := f.runtime.process(ctx, readPublicationRename(t, f)); err != nil {
			t.Fatal(err)
		}
		row = readPublicationRename(t, f)
		assertCustody(row, pubPublished)
	}
	assertUngraded := func() {
		t.Helper()
		got := report()
		ci := got.Publications[0].CIOnLiveTarget
		if ci == nil || ci.PRID != ack.ID || ci.PRNumber != ack.IID || ci.BaselineSHA != ack.BaseSHA ||
			len(ci.Checks) != 1 || ci.Checks[0].AppID != 7 || ci.Checks[0].Name != "unit" ||
			ci.Checks[0].Status != "ungraded" || ci.Checks[0].CheckRunID != 0 {
			t.Fatalf("target drift report CI: %+v", ci)
		}
		if !reflect.DeepEqual(got.Grades, before.Grades) || !reflect.DeepEqual(got.Trials, before.Trials) {
			t.Fatal("draft CI drift changed trial outcomes or grades")
		}
	}
	assertUngraded()
	if wantStage == pubManual {
		due, err := f.q.ListDueEvalPublications(ctx, store.ListDueEvalPublicationsParams{
			DueAt: publicationTime(time.Now().Add(time.Hour)), BatchLimit: 2147483647,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range due {
			if item.ID == row.ID {
				t.Fatal("definitive readback hold was scheduled for automatic work")
			}
		}
		return
	}

	// The expected check exists at the acknowledged base, but drift is already
	// committed and must suppress its use before any later CI read.
	assertCheckSettled := func() {
		t.Helper()
		if check := f.check(t); check.State != "no_evidence" || check.CheckRunID.Valid {
			t.Fatalf("drift did not settle CI in the publication transaction: %+v", check)
		}
	}
	assertCheckSettled()
	if err := f.runtime.pollCI(ctx, row); err != nil {
		t.Fatal(err)
	}
	git.targetTip.Store(pending.GuardedTargetSha.String)
	f.code.pr.BaseSHA = pending.GuardedTargetSha.String
	f.code.runs[0].PullRequests[0].BaseSHA = f.code.pr.BaseSHA
	if err := f.runtime.pollCI(ctx, readPublicationRename(t, f)); err != nil {
		t.Fatal(err)
	}
	if f.code.lists != 0 || !readPublicationRename(t, f).CiBaseDrift {
		t.Fatalf("returning target revived CI evidence: check reads=%d", f.code.lists)
	}
	assertCheckSettled()
	assertUngraded()

	// Advance the retained draft through the existing close-first cleanup.
	cleanup, send, err := f.runtime.advance(ctx, readPublicationRename(t, f), false)
	if err != nil || send || cleanup.Stage != pubCleanup || cleanup.Slot != pending.Slot {
		t.Fatalf("schedule custody-checked cleanup: stage=%s send=%v err=%v", cleanup.Stage, send, err)
	}
	if err := f.runtime.process(ctx, cleanup); err != nil {
		t.Fatal(err)
	}
	closed := readPublicationRename(t, f)
	if closed.Stage != pubCleanup || !closed.CleanupVerified || host.closed != 1 ||
		f.code.pr.State != forge.MRStateClosed || git.deleteAttempts.Load() != 0 || git.tip.Load() != pending.NeutralSha {
		t.Fatalf("cleanup did not verify closure before delete: stage=%s verified=%v closes=%d deletes=%d",
			closed.Stage, closed.CleanupVerified, host.closed, git.deleteAttempts.Load())
	}
	if err := f.runtime.process(ctx, closed); err != nil {
		t.Fatal(err)
	}
	released := readPublicationRename(t, f)
	if released.Stage != pubReleased || released.Slot.Valid || !released.CiBaseDrift ||
		!matchesStoredPublicationPR(released, ack) || released.PublishedBaseSha.String != ack.BaseSHA ||
		host.creates != 1 || host.closed != 1 || git.deletes.Load() != 1 || git.tip.Load() != "" {
		t.Fatalf("cleanup did not release verified draft custody: stage=%s slot=%v drift=%v creates=%d closes=%d deletes=%d",
			released.Stage, released.Slot, released.CiBaseDrift, host.creates, host.closed, git.deletes.Load())
	}
}
