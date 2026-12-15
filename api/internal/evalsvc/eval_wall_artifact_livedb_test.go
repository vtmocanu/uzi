package evalsvc

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: the artifact route decides a trial's wall from the locked trial row, so it follows the deadline
// the owner's extend moved. Real time, on the database clock: the trial's first deadline D0 is about three seconds
// past the fixture's claim, the owner's extend adds six seconds, and an upload is made between D0 and D1 (accepted
// and settled) and after D1 (refused as past its wall). Run via ./e2e/run-store-it.sh.

const artifactExtendSeconds = 6

// extendArtifactWall is the owner's extend written to the migration 00617 WRITER CONTRACT through the shared store
// queries, as the workersvc test helper (evalWallExtend) does: ONE READ COMMITTED transaction that locks the eval
// row, then the run row of every running trial, then each trial row, appends one ledger row, moves the locked
// stamped running trials, runs the backstop, records one pending delivery per moved trial and commits. It returns
// the trials it moved.
func extendArtifactWall(t *testing.T, f artifactFixture, seconds int32, key string) []store.ExtendEvalTrialWallsRow {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("extend writer %s: %v", what, err)
		}
	}
	_, err = tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	must("isolation level", err)
	q := store.New(tx)
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: f.evalID, OwnerUserID: f.worker.UserID})
	must("lock eval", err)
	runIDs, err := q.LockRunningEvalTrialRuns(ctx, f.evalID)
	must("lock runs", err)
	trialIDs := make([]uuid.UUID, 0, len(runIDs))
	for _, runID := range runIDs {
		trial, err := q.LockEvalTrialByRun(ctx, pgconv.UUID(runID))
		must("lock trial", err)
		trialIDs = append(trialIDs, trial.ID)
	}
	var total int32
	must("ledger total", tx.QueryRow(ctx, `SELECT COALESCE(sum(seconds), 0)::int FROM eval_wall_extensions WHERE eval_id = $1`, f.evalID).Scan(&total))
	ext, err := q.CreateEvalWallExtension(ctx, store.CreateEvalWallExtensionParams{
		EvalID: f.evalID, Seconds: seconds, WallSecondsAfter: eval.TrialWallSeconds + total + seconds,
		IdempotencyKey: key, CreatedBy: f.worker.UserID,
	})
	must("append ledger row", err)
	moved, err := q.ExtendEvalTrialWalls(ctx, store.ExtendEvalTrialWallsParams{Seconds: seconds, EvalID: f.evalID, LockedTrialIds: trialIDs})
	must("move deadlines", err)
	must("backstop", q.BackstopEvalTrialWalls(ctx, f.evalID))
	movedIDs := make([]uuid.UUID, 0, len(moved))
	for _, m := range moved {
		movedIDs = append(movedIDs, m.ID)
	}
	must("record deliveries", q.CreateEvalWallExtensionDeliveries(ctx, store.CreateEvalWallExtensionDeliveriesParams{
		ExtensionID: ext.ID, EvalID: f.evalID, TrialIds: movedIDs,
	}))
	must("commit", tx.Commit(ctx))
	return moved
}

func TestEvalArtifactFollowsExtendedWallLiveDB(t *testing.T) {
	// extended is a trial whose first deadline D0 is about three seconds ahead, extended by six seconds, and the
	// two deadlines. The extend must land before D0, or it moves nothing and the case is void.
	extended := func(t *testing.T) (f artifactFixture, d0, d1 time.Time) {
		t.Helper()
		req := testArtifact(t)
		f = newArtifactFixture(t, req.BaseSHA, trialWallSeconds-3)
		t.Parallel()
		ctx := t.Context()
		trial, err := f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
		if err != nil || !trial.WallDeadlineAt.Valid {
			t.Fatalf("read claim-stamped trial wall: %v", err)
		}
		d0 = trial.WallDeadlineAt.Time
		// A trial the extend did not move is reported without ending the test, so a build that drops the move still
		// reaches (and fails) each upload's own outcome assertions.
		if moved := extendArtifactWall(t, f, artifactExtendSeconds, "ext-1"); len(moved) != 1 || moved[0].ID != f.trialID {
			t.Errorf("extend moved %+v, want the one running trial (the extend ran too late if D0 had passed)", moved)
		}
		d1 = d0.Add(artifactExtendSeconds * time.Second)
		trial, err = f.q.GetEvalTrialByRun(ctx, pgconv.UUID(f.runID))
		if err != nil || !trial.WallDeadlineAt.Valid || !trial.WallDeadlineAt.Time.Equal(d1) {
			t.Errorf("deadline after the extend = %v (%v), want D0 %v plus %ds = %v", trial.WallDeadlineAt.Time, err, d0, artifactExtendSeconds, d1)
		}
		return f, d0, d1
	}
	serverNow := func(t *testing.T, f artifactFixture) time.Time {
		t.Helper()
		var now time.Time
		if err := f.pool.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	waitUntil := func(t *testing.T, f artifactFixture, at time.Time) {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), `SELECT pg_sleep_until($1)`, at.Add(50*time.Millisecond)); err != nil {
			t.Fatalf("wait until %v: %v", at, err)
		}
	}

	t.Run("an upload between D0 and D1 is accepted and settles the trial", func(t *testing.T) {
		f, d0, d1 := extended(t)
		waitUntil(t, f, d0)
		before := serverNow(t, f)
		receipt, err := f.svc.IngestArtifact(t.Context(), f.worker, f.runID, testArtifact(t))
		after := serverNow(t, f)
		if before.Before(d0) || !after.Before(d1) {
			t.Fatalf("upload ran over server time [%v, %v], outside the window [%v, %v)", before, after, d0, d1)
		}
		if err != nil || receipt.ID == uuid.Nil {
			t.Fatalf("upload between D0 and D1 = %v, %v, want a receipt", receipt, err)
		}
		trial, err := f.q.GetEvalTrialByRun(t.Context(), pgconv.UUID(f.runID))
		if err != nil || trial.Status != "completed" || !trial.UsageFinalizedAt.Valid || !trial.ArtifactReceiptID.Valid {
			t.Fatalf("trial after the upload = %+v, %v, want completed with a frozen artifact", trial, err)
		}
	})

	t.Run("an upload after D1 is refused and settles nothing", func(t *testing.T) {
		f, _, d1 := extended(t)
		waitUntil(t, f, d1)
		before := serverNow(t, f)
		_, err := f.svc.IngestArtifact(t.Context(), f.worker, f.runID, testArtifact(t))
		if before.Before(d1) {
			t.Fatalf("upload began at server time %v, before D1 %v", before, d1)
		}
		if !errors.Is(err, ErrTrialDeadline) {
			t.Fatalf("upload after D1: %v, want ErrTrialDeadline", err)
		}
		trial, gotErr := f.q.GetEvalTrialByRun(t.Context(), pgconv.UUID(f.runID))
		if gotErr != nil || trial.Status != "running" || trial.ArtifactReceiptID.Valid || trial.UsageFinalizedAt.Valid {
			t.Fatalf("refused upload changed the trial: %+v, %v", trial, gotErr)
		}
	})
}
