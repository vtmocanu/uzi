package evalsvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestVerifyPublicationCleanupRefusesBusyBeforeBeginningTransaction(t *testing.T) {
	// The service has no DB. Attempting to begin even a single transaction fails this test.
	service := &Service{}
	service.cleanupVerification.Lock()
	defer service.cleanupVerification.Unlock()
	if err := service.VerifyPublicationCleanup(t.Context(), uuid.New(), uuid.New(), nil); !errors.Is(err, ErrPublicationCleanupBusy) {
		t.Fatalf("busy verification: %v", err)
	}
}

type failingCleanupSettlementDB struct {
	*pgxpool.Pool
	settle func(context.Context, pgx.Tx) error
}

func (d failingCleanupSettlementDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return failingCleanupSettlementTx{Tx: tx, settle: d.settle}, nil
}

type failingCleanupSettlementTx struct {
	pgx.Tx
	settle func(context.Context, pgx.Tx) error
}

func (tx failingCleanupSettlementTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "-- name: SettleEvalPublicationChecks ") {
		return pgconn.CommandTag{}, tx.settle(ctx, tx.Tx)
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func TestVerifyPublicationCleanupSettlesDriftAtomicallyLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	before := f.check(t)
	if before.State != "passed" || !before.CheckRunID.Valid {
		t.Fatalf("initial evidence: %+v", before)
	}
	git := newPublicationGitFixture(t, f.draft, false)
	git.tip.Store("")
	f.code.url = git.url
	f.code.pr.State = forge.MRStateClosed
	listed := f.code.pr
	listed.BaseSHA = strings.Repeat("c", 40)
	f.code.boundPRs = []forge.DraftMergeRequest{listed}

	failure := errors.New("fixture settlement failure")
	observer, err := store.OpenPool(ctx, f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	q := store.New(observer)
	read := func() (store.EvalPublication, store.EvalTrialCheck) {
		t.Helper()
		row, err := q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
			ID: f.draft.ID, OwnerUserID: f.draft.OwnerUserID,
		})
		if err != nil {
			t.Fatal(err)
		}
		checks, err := q.ListEvalPublicationChecks(ctx, row.ID)
		if err != nil || len(checks) != 1 {
			t.Fatalf("checks=%+v err=%v", checks, err)
		}
		return row, checks[0]
	}
	beforeRow, _ := read()
	service := New(failingCleanupSettlementDB{Pool: f.pool, settle: func(ctx context.Context, tx pgx.Tx) error {
		var pendingRelease bool
		if err := tx.QueryRow(ctx, `SELECT stage='released' AND slot IS NULL AND
			generation=$2 AND ci_base_drift FROM eval_publications WHERE id=$1`,
			f.draft.ID, beforeRow.Generation+1).Scan(&pendingRelease); err != nil || !pendingRelease {
			t.Fatalf("settlement ran without a staged release: released=%v err=%v", pendingRelease, err)
		}
		if row, check := read(); row != beforeRow || check != before {
			t.Fatalf("other connection saw a partial release: row=%+v check=%+v", row, check)
		}
		return failure
	}}, nil, nil)
	if err := service.VerifyPublicationCleanup(ctx, f.draft.OwnerUserID, f.draft.ID, f.runtime.credential); !errors.Is(err, failure) {
		t.Fatalf("settlement did not reach the injected failure: %v", err)
	}
	if row, check := read(); row != beforeRow || check != before {
		t.Fatalf("failed settlement changed committed custody or checks: row=%+v check=%+v", row, check)
	}
	if err := f.svc.VerifyPublicationCleanup(ctx, f.draft.OwnerUserID, f.draft.ID, f.runtime.credential); err != nil {
		t.Fatal(err)
	}
	row, check := read()
	if row.Stage != pubReleased || row.Generation != beforeRow.Generation+1 || row.Slot.Valid ||
		!row.CiBaseDrift || check.State != "no_evidence" || check.CheckRunID.Valid || git.deletes.Load() != 0 {
		t.Fatalf("verified cleanup did not release and invalidate evidence: row=%+v check=%+v", row, check)
	}
	report, err := f.svc.Report(ctx, f.draft.OwnerUserID, f.evalID)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Publications) != 1 || report.Publications[0].CIOnLiveTarget == nil ||
		len(report.Publications[0].CIOnLiveTarget.Checks) != 1 || report.Publications[0].CIOnLiveTarget.Checks[0].Status != "ungraded" {
		t.Fatalf("released drifted draft retained a grade: %+v", report.Publications)
	}
}

func TestVerifyPublicationCleanupRetainsHoldAndInvalidatesDriftLiveDB(t *testing.T) {
	for _, name := range []string{"open retargeted draft", "closed draft with ref present", "listing reopens drifted draft", "listing changes draft head"} {
		t.Run(name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			ctx := t.Context()
			f.runtime.tickCI(ctx)
			if check := f.check(t); check.State != "passed" || !check.CheckRunID.Valid {
				t.Fatalf("initial evidence: %+v", check)
			}
			f.exec(t, "UPDATE eval_publications SET stage='manual_cleanup' WHERE id=$1", f.draft.ID)
			prior := f.currentDraft(t)
			git := newPublicationGitFixture(t, f.draft, false)
			f.code.url = git.url
			wantBaseDrift := true
			switch name {
			case "open retargeted draft":
				f.code.pr.TargetRef = "refs/heads/other"
				f.code.pr.BaseSHA = strings.Repeat("c", 40)
			case "closed draft with ref present":
				f.code.pr.State = forge.MRStateClosed
				f.code.pr.BaseSHA = strings.Repeat("c", 40)
			case "listing reopens drifted draft":
				f.code.pr.State = forge.MRStateClosed
				listed := f.code.pr
				listed.State = forge.MRStateOpened
				listed.BaseSHA = strings.Repeat("c", 40)
				f.code.boundPRs = []forge.DraftMergeRequest{listed}
			case "listing changes draft head":
				wantBaseDrift = false
				git.tip.Store("")
				f.code.pr.State = forge.MRStateClosed
				listed := f.code.pr
				listed.HeadSHA = strings.Repeat("c", 40)
				f.code.boundPRs = []forge.DraftMergeRequest{listed}
			}
			if err := f.svc.VerifyPublicationCleanup(ctx, f.draft.OwnerUserID, f.draft.ID, f.runtime.credential); !errors.Is(err, ErrPublicationCleanupUnverified) {
				t.Fatalf("verification should preserve custody: %v", err)
			}
			row, err := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
				ID: f.draft.ID, OwnerUserID: f.draft.OwnerUserID,
			})
			if err != nil || row.Stage != prior.Stage || row.Slot != prior.Slot || row.Generation != prior.Generation ||
				row.CiBaseDrift != wantBaseDrift || row.CleanupVerified || row.NextAttemptAt != prior.NextAttemptAt {
				t.Fatalf("observed drift changed custody or was lost: row=%+v err=%v", row, err)
			}
			if check := f.check(t); check.State != "no_evidence" || check.CheckRunID.Valid {
				t.Fatalf("contradictory draft evidence retained its stored grade: %+v", check)
			}
			report, err := f.svc.Report(ctx, f.draft.OwnerUserID, f.evalID)
			if err != nil || len(report.Publications) != 1 || report.Publications[0].CIOnLiveTarget == nil ||
				len(report.Publications[0].CIOnLiveTarget.Checks) != 1 || report.Publications[0].CIOnLiveTarget.Checks[0].Status != "ungraded" {
				t.Fatalf("contradictory draft evidence retained its report grade: %+v err=%v", report.Publications, err)
			}
		})
	}
}

type cleanupGenerationRaceDB struct {
	*pgxpool.Pool
	beforeLock func()
}

func (db cleanupGenerationRaceDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, err
	}
	return cleanupGenerationRaceTx{Tx: tx, beforeLock: db.beforeLock}, nil
}

type cleanupGenerationRaceTx struct {
	pgx.Tx
	beforeLock func()
}

func (tx cleanupGenerationRaceTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if strings.HasPrefix(query, "-- name: LockEvalPublicationIntent ") {
		tx.beforeLock()
	}
	return tx.Tx.QueryRow(ctx, query, args...)
}

func TestVerifyPublicationCleanupReportsGenerationConflictLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	service := New(cleanupGenerationRaceDB{Pool: f.pool, beforeLock: func() {
		f.exec(t, "UPDATE eval_publications SET generation=generation+1 WHERE id=$1", f.draft.ID)
	}}, nil, nil)
	if err := service.VerifyPublicationCleanup(t.Context(), f.draft.OwnerUserID, f.draft.ID, nil); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale verification generation: %v", err)
	}
	row, err := f.q.GetEvalPublicationForOwner(t.Context(), store.GetEvalPublicationForOwnerParams{
		ID: f.draft.ID, OwnerUserID: f.draft.OwnerUserID,
	})
	if err != nil || row.Generation != f.draft.Generation+1 || row.Slot != f.draft.Slot || row.Stage != f.draft.Stage {
		t.Fatalf("custody after generation conflict: row=%+v err=%v", row, err)
	}
}

func TestVerifyPublicationCleanupLostAcknowledgementLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reason string
		change              func(publicationCIFixture, *publicationGitFixture)
		release             bool
	}{
		{"unique closed draft", pubManual, "draft_create_unacknowledged", nil, true},
		{"current numeric visibility", pubManual, "draft_create_unacknowledged", func(f publicationCIFixture, _ *publicationGitFixture) {
			f.code.visibility = forge.RepositoryPublic
			f.code.route = func(repo forge.DraftRepository, origin string) error {
				if repo != (forge.DraftRepository{ID: f.draft.ForgeProjectID, Visibility: forge.RepositoryPublic}) || origin != f.draft.ForgeOrigin {
					return forge.ErrDraftEvidence
				}
				return nil
			}
		}, true},
		{"empty listing", pubManual, "draft_create_unacknowledged", func(f publicationCIFixture, _ *publicationGitFixture) {
			f.code.boundPRs = []forge.DraftMergeRequest{}
		}, false},
		{"multiple drafts", pubManual, "draft_create_unacknowledged", func(f publicationCIFixture, _ *publicationGitFixture) {
			other := f.code.pr
			other.ID++
			other.IID++
			other.NodeID = "other"
			f.code.boundPRs = []forge.DraftMergeRequest{f.code.pr, other}
		}, false},
		{"readback identity differs", pubManual, "draft_identity_unverified", func(f publicationCIFixture, _ *publicationGitFixture) {
			f.code.boundPRs = []forge.DraftMergeRequest{f.code.pr}
			f.code.pr.NodeID = "replacement"
		}, false},
		{"foreign publication marker", pubManual, "draft_create_unacknowledged", func(f publicationCIFixture, _ *publicationGitFixture) {
			f.code.pr.PublicationID = uuid.New()
		}, false},
		{"still open", pubManual, "draft_create_unacknowledged", func(f publicationCIFixture, _ *publicationGitFixture) {
			f.code.pr.State = forge.MRStateOpened
		}, false},
		{"ref still present", pubManual, "draft_create_ref_unverified", func(f publicationCIFixture, git *publicationGitFixture) {
			git.tip.Store(f.draft.NeutralSha)
		}, false},
		{"pending create", pubDraftPending, "draft_create_unacknowledged", nil, false},
		{"post-send ref read failed", pubManual, "draft_create_ref_unverified", nil, true},
		{"pre-send or legacy ref read failed", pubManual, "draft_ref_unverified", nil, false},
		{"unrelated reason", pubManual, "cleanup_ref_unverified", nil, false},
		{"unresolved ref create", pubManual, "ref_absence_unproven", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			f.exec(t, `UPDATE eval_publications SET stage=$2, reason=$3,
				guarded_target_sha=CASE WHEN $3='ref_absence_unproven' THEN NULL ELSE base_sha END,
				pr_id=NULL, pr_number=NULL, pr_node_id=NULL, published_base_sha=NULL WHERE id=$1`, f.draft.ID, tc.stage, tc.reason)
			before := f.currentDraft(t)
			git := newPublicationGitFixture(t, before, false)
			git.tip.Store("")
			f.code.url = git.url
			f.code.pr.State = forge.MRStateClosed
			if tc.change != nil {
				tc.change(f, git)
			}
			ctx := t.Context()
			err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, f.runtime.credential)
			row, readErr := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
				ID: before.ID, OwnerUserID: before.OwnerUserID,
			})
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.release {
				if err != nil || row.Stage != pubReleased || row.Slot.Valid || !row.CleanupVerified ||
					row.Generation != before.Generation+1 || row.PrID.Valid || row.PrNumber.Valid || row.PrNodeID.Valid {
					t.Fatalf("lost acknowledgement was not settled: row=%+v err=%v", row, err)
				}
			} else if !errors.Is(err, ErrPublicationCleanupUnverified) || row != before {
				t.Fatalf("unverified evidence changed custody: row=%+v err=%v", row, err)
			}
			if f.code.closed != 0 || git.deleteAttempts.Load() != 0 {
				t.Fatalf("verification wrote to forge: closes=%d deletes=%d", f.code.closed, git.deleteAttempts.Load())
			}
		})
	}
}

func TestVerifyPublicationCleanupPreservesPendingDeleteGenerationLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	ctx := t.Context()
	f.runtime.tickCI(ctx)
	beforeCheck := f.check(t)
	if beforeCheck.State != "passed" || !beforeCheck.CheckRunID.Valid {
		t.Fatalf("initial evidence: %+v", beforeCheck)
	}
	f.exec(t, `UPDATE eval_publications SET stage=$2, reason=$3, cleanup_verified=true, authority_revoked_at=clock_timestamp()
		WHERE id=$1`, f.draft.ID, pubCleanup, "review_ended")
	ready := f.currentDraft(t)
	git := newPublicationGitFixture(t, ready, true)
	git.tip.Store(ready.NeutralSha)
	f.code.url = git.url
	f.code.pr.State = forge.MRStateClosed
	before, send, err := f.runtime.advance(ctx, ready, false)
	if err != nil || !send || before.Reason.String != deletePending+"review_ended" {
		t.Fatalf("commit delete permit: row=%+v send=%v err=%v", before, send, err)
	}
	f.code.pr.BaseSHA = strings.Repeat("c", 40)

	readRow := func() store.EvalPublication {
		row, err := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
			ID: before.ID, OwnerUserID: before.OwnerUserID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	failure := errors.New("fixture settlement failure")
	service := New(failingCleanupSettlementDB{Pool: f.pool, settle: func(ctx context.Context, tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
			ID: before.ID, OwnerUserID: before.OwnerUserID,
		})
		want := before
		want.CiBaseDrift = true
		if err != nil || row != want {
			t.Fatalf("staged invalidation changed pending delete: row=%+v err=%v", row, err)
		}
		if outside, check := readRow(), f.check(t); outside != before || check != beforeCheck {
			t.Fatalf("another transaction observed staged invalidation: row=%+v check=%+v", outside, check)
		}
		if err := q.SettleEvalPublicationChecks(ctx, store.SettleEvalPublicationChecksParams{
			PublicationID: before.ID, Invalidate: true,
		}); err != nil {
			return err
		}
		return failure
	}}, nil, nil)
	if err := service.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, f.runtime.credential); !errors.Is(err, failure) {
		t.Fatalf("settlement did not reach injected failure: %v", err)
	}
	if row, check := readRow(), f.check(t); row != before || check != beforeCheck {
		t.Fatalf("failed settlement changed custody or checks: row=%+v check=%+v", row, check)
	}
	if err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, f.runtime.credential); !errors.Is(err, ErrPublicationCleanupUnverified) {
		t.Fatalf("present ref should preserve pending delete: %v", err)
	}
	want := before
	want.CiBaseDrift = true
	if row, check := readRow(), f.check(t); row != want || check.State != "no_evidence" || check.CheckRunID.Valid {
		t.Fatalf("invalidation changed pending delete or retained evidence: row=%+v check=%+v", row, check)
	}
	if f.code.closed != 0 || git.deleteAttempts.Load() != 0 || git.tip.Load() != before.NeutralSha {
		t.Fatalf("verifier changed forge state: closes=%d deletes=%d tip=%v", f.code.closed, git.deleteAttempts.Load(), git.tip.Load())
	}
	// Resume the invocation that committed the permit. A later observer cannot send.
	row, send, err := f.runtime.advance(ctx, before, true)
	if err != nil || send || row.Stage != pubReleased || row.Generation != before.Generation+1 || row.Slot.Valid ||
		f.code.closed != 0 || git.deleteAttempts.Load() != 1 || git.tip.Load() != "" {
		t.Fatalf("pending delete send: row=%+v send=%v closes=%d deletes=%d err=%v",
			row, send, f.code.closed, git.deleteAttempts.Load(), err)
	}
	replica := f.runtime
	replica.Service = New(f.pool, nil, nil)
	if stale, send, err := replica.advance(ctx, before, false); err != nil || send || stale.Stage != "" ||
		git.deleteAttempts.Load() != 1 || f.code.closed != 0 {
		t.Fatalf("stale observer changed custody: stage=%s send=%v closes=%d deletes=%d err=%v",
			stale.Stage, send, f.code.closed, git.deleteAttempts.Load(), err)
	}
	if current, check := readRow(), f.check(t); current != row || !current.CiBaseDrift ||
		!current.CleanupVerified || current.Reason.String != "review_ended" ||
		check.State != "no_evidence" || check.CheckRunID.Valid {
		t.Fatalf("resume did not preserve the invalidation: row=%+v check=%+v", current, check)
	}
}

func TestVerifyPublicationCleanupRetainsPendingAcknowledgementLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	f.exec(t, `UPDATE eval_publications SET stage=$2, guarded_target_sha=base_sha,
		reason='draft_create_unacknowledged' WHERE id=$1`, f.draft.ID, pubDraftPending)
	before := f.currentDraft(t)
	git := newPublicationGitFixture(t, before, false)
	git.tip.Store("")
	f.code.url = git.url
	f.code.pr.State = forge.MRStateClosed

	ctx := t.Context()
	err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, f.runtime.credential)
	row, readErr := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
		ID: before.ID, OwnerUserID: before.OwnerUserID,
	})
	if readErr != nil || !errors.Is(err, ErrPublicationCleanupUnverified) || row != before {
		t.Fatalf("verification displaced the pending create acknowledgement: row=%+v err=%v readErr=%v", row, err, readErr)
	}
}
