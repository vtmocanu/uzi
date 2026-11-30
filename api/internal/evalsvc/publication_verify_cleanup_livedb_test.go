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
	f.code.cloneURL = git.url
	f.code.pr.State = forge.MRStateClosed
	f.code.pr.BaseSHA = strings.Repeat("c", 40)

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
	for _, name := range []string{"open retargeted draft", "closed draft with ref present"} {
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
			f.code.cloneURL = git.url
			if name == "open retargeted draft" {
				f.code.pr.TargetRef = "refs/heads/other"
			} else {
				f.code.pr.State = forge.MRStateClosed
			}
			f.code.pr.BaseSHA = strings.Repeat("c", 40)
			if err := f.svc.VerifyPublicationCleanup(ctx, f.draft.OwnerUserID, f.draft.ID, f.runtime.credential); !errors.Is(err, ErrPublicationCleanupUnverified) {
				t.Fatalf("verification should preserve custody: %v", err)
			}
			row, err := f.q.GetEvalPublicationForOwner(ctx, store.GetEvalPublicationForOwnerParams{
				ID: f.draft.ID, OwnerUserID: f.draft.OwnerUserID,
			})
			if err != nil || row.Stage != prior.Stage || row.Slot != prior.Slot || row.Generation != prior.Generation+1 ||
				!row.CiBaseDrift || row.CleanupVerified || row.NextAttemptAt != prior.NextAttemptAt {
				t.Fatalf("observed drift changed custody or was lost: row=%+v err=%v", row, err)
			}
			if check := f.check(t); check.State != "no_evidence" || check.CheckRunID.Valid {
				t.Fatalf("drifted draft retained its stored grade: %+v", check)
			}
			report, err := f.svc.Report(ctx, f.draft.OwnerUserID, f.evalID)
			if err != nil || len(report.Publications) != 1 || report.Publications[0].CIOnLiveTarget == nil ||
				len(report.Publications[0].CIOnLiveTarget.Checks) != 1 || report.Publications[0].CIOnLiveTarget.Checks[0].Status != "ungraded" {
				t.Fatalf("drifted draft retained its report grade: %+v err=%v", report.Publications, err)
			}
		})
	}
}

type cleanupGenerationRaceDB struct {
	*pgxpool.Pool
	beforeLock func()
}

func (db cleanupGenerationRaceDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := db.Pool.Begin(ctx)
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
