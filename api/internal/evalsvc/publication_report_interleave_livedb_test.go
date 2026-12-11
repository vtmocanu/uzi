package evalsvc

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// interleaveDB wraps a DB so a test can commit a competing writer in the
// window after a report transaction took its snapshot, without a production
// hook. The next transaction opened through it runs hook once, right after the
// first QueryRow of that transaction returns.
type interleaveDB struct {
	DB
	next func()
}

func (d *interleaveDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	hook := d.next
	d.next = nil
	return &interleaveTx{Tx: tx, hook: hook}, nil
}

type interleaveTx struct {
	pgx.Tx
	hook func()
}

func (tx *interleaveTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := tx.Tx.QueryRow(ctx, sql, args...)
	if tx.hook == nil {
		return row
	}
	hook := tx.hook
	tx.hook = nil
	return &interleaveRow{Row: row, hook: hook}
}

type interleaveRow struct {
	pgx.Row
	hook func()
}

func (r *interleaveRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	if err == nil {
		r.hook()
	}
	return err
}

func interleavedReport(t *testing.T, db *interleaveDB, owner, id uuid.UUID, hook func()) (Report, string) {
	t.Helper()
	db.next = hook
	return reportWire(t, New(db, nil, nil), owner, id)
}

func TestPublicationReportReservationInterleavedLiveDB(t *testing.T) {
	f := newReservationReportFixture(t)
	owner := f.worker.UserID
	db := &interleaveDB{DB: f.pool}
	ctx := t.Context()

	_, raw := reportWire(t, f.svc, owner, f.evalID)
	wantKey(t, "sequential, before reserving", raw, reservationPendingKey, true)

	// The writer applies the reservation (applying reserve()'s writes: reservePublicationTrials and SetEvalPublicationReservationResult; not its scope, policy or existing-row checks)
	// before the report starts and holds it uncommitted; the hook only commits.
	writerTx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writerTx.Rollback(ctx) }()
	q := f.q.WithTx(writerTx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: f.evalID, OwnerUserID: owner}); err != nil {
		t.Fatal(err)
	}
	settings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: f.evalID, OwnerUserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.LockEvalPublicationRepository(ctx, store.LockEvalPublicationRepositoryParams{EvalID: f.evalID, OwnerUserID: owner}); err != nil {
		t.Fatal(err)
	}
	retryAt, reason, err := reservePublicationTrials(ctx, q, settings, owner)
	if err != nil || reason != "" {
		t.Fatalf("reserve = %v, %q, %v", retryAt, reason, err)
	}
	if err := q.SetEvalPublicationReservationResult(ctx, store.SetEvalPublicationReservationResultParams{
		EvalID: f.evalID, EvalRevision: settings.EvalRevision, Reason: pgconv.TextOrNull(reason), RetryAt: publicationTime(retryAt),
	}); err != nil {
		t.Fatal(err)
	}
	if held, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{EvalID: f.evalID, OwnerUserID: owner}); err != nil || len(held) != 1 {
		t.Fatalf("held writer rows = %d, %v", len(held), err)
	}

	report, raw := interleavedReport(t, db, owner, f.evalID, func() {
		if err := writerTx.Commit(ctx); err != nil {
			t.Error(err)
		}
	})
	if len(report.Publications) != 0 {
		t.Fatalf("snapshot saw a publication committed after it started: %+v", report.Publications)
	}
	wantKey(t, "interleaved with the reservation commit", raw, reservationPendingKey, true)

	report, raw = reportWire(t, f.svc, owner, f.evalID)
	if len(report.Publications) != 1 {
		t.Fatalf("publications after commit = %d", len(report.Publications))
	}
	wantKey(t, "sequential, after reserving", raw, reservationPendingKey, false)
}

func TestPublicationReportCIInterleavedLiveDB(t *testing.T) {
	t.Run("before the deadline", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		ctx := t.Context()
		db := &interleaveDB{DB: f.pool}
		row := f.currentDraft(t)
		snapshot := f.runtime.readPublicationCI(ctx, row, f.code)
		if !snapshot.prRead || !snapshot.complete {
			t.Fatalf("snapshot = %+v", snapshot)
		}
		awaitingOf(t, f, "sequential, before the poll commit", true)
		// The writer applies the poll before the report starts and holds it
		// uncommitted; the hook only commits.
		writerTx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writerTx.Rollback(ctx) }()
		if err := savePublicationCIPoll(ctx, f.q.WithTx(writerTx), row, snapshot, time.Now(), true); err != nil {
			t.Fatal(err)
		}
		_, raw := interleavedReport(t, db, f.worker.UserID, f.evalID, func() {
			if err := writerTx.Commit(ctx); err != nil {
				t.Error(err)
			}
		})
		wantKey(t, "interleaved with the poll commit", raw, `"status":"ungraded"`, true)
		wantKey(t, "interleaved with the poll commit", raw, awaitingObservationKey, true)
		_, raw = reportWire(t, f.svc, f.worker.UserID, f.evalID)
		wantKey(t, "sequential, after the poll commit", raw, `"status":"passed"`, true)
		wantKey(t, "sequential, after the poll commit", raw, awaitingObservationKey, false)
	})

	t.Run("after the deadline, before a timely commit", func(t *testing.T) {
		f := newPublicationCIFixture(t, 5*time.Minute)
		ctx := t.Context()
		deadline := time.Now().Add(time.Second).Truncate(time.Microsecond)
		f.exec(t, `UPDATE eval_publications SET ci_deadline_at=$2 WHERE id=$1`, f.draft.ID, deadline)
		row := f.currentDraft(t)
		snapshot := f.runtime.readPublicationCI(ctx, row, f.code)
		if !snapshot.prRead || !snapshot.complete || !snapshot.observedAt.Before(deadline) || !time.Now().Before(deadline) {
			t.Fatalf("timely read was not obtained before the deadline: %+v", snapshot)
		}
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := savePublicationCIPoll(ctx, f.q.WithTx(tx), row, snapshot, time.Now(), true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(deadline.Add(100 * time.Millisecond)))
		_, raw := reportWire(t, f.svc, f.worker.UserID, f.evalID)
		if !time.Now().Before(deadline.Add(publicationCIObservationGrace)) {
			t.Fatal("the report ran after the observation grace")
		}
		wantKey(t, "past the deadline, uncommitted", raw, `"status":"ungraded"`, true)
		wantKey(t, "past the deadline, uncommitted", raw, awaitingObservationKey, true)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		_, raw = reportWire(t, f.svc, f.worker.UserID, f.evalID)
		wantKey(t, "after the commit", raw, `"status":"passed"`, true)
		wantKey(t, "after the commit", raw, awaitingObservationKey, false)
	})
}
