package workersvc

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// evalWallExtend is the test-side writer of the owner's extend, written to the migration 00617 WRITER CONTRACT
// and the shared store queries (CreateEvalWallExtension, ExtendEvalTrialWalls, BackstopEvalTrialWalls,
// CreateEvalWallExtensionDeliveries): ONE READ COMMITTED transaction that locks the eval row, then the run row of
// every running trial (id order), then each trial row, appends one ledger row, moves the locked stamped running
// trials, runs the backstop, records one pending delivery per moved trial, and commits.
//
// extendEvalWall is the "commit now" form. beginEvalWallExtend leaves the transaction open with every lock held,
// so a test can run a competing claim, sweep or acknowledgement against the held locks and commit later.
type evalWallExtend struct {
	t     *testing.T
	env   codexTestEnv
	tx    pgx.Tx
	done  bool
	Ext   store.EvalWallExtension
	Moved []store.ExtendEvalTrialWallsRow
}

// beginEvalWallExtend runs the whole writer except the commit. The caller must call commit or rollback.
func beginEvalWallExtend(t *testing.T, env codexTestEnv, evalID, ownerID uuid.UUID, seconds int32, key string) *evalWallExtend {
	t.Helper()
	ctx := env.ctx
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	x := &evalWallExtend{t: t, env: env, tx: tx}
	t.Cleanup(func() {
		if !x.done {
			_ = tx.Rollback(ctx)
		}
	})
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			x.rollback()
			t.Fatalf("extend writer %s: %v", what, err)
		}
	}
	_, err = tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED")
	must("isolation level", err)
	q := store.New(tx)

	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: ownerID})
	must("lock eval", err)
	runIDs, err := q.LockRunningEvalTrialRuns(ctx, evalID)
	must("lock runs", err)
	trialIDs := make([]uuid.UUID, 0, len(runIDs))
	for _, runID := range runIDs {
		trial, err := q.LockEvalTrialByRun(ctx, pgconv.UUID(runID))
		must("lock trial", err)
		trialIDs = append(trialIDs, trial.ID)
	}

	var total int32
	must("ledger total", tx.QueryRow(ctx, `SELECT COALESCE(sum(seconds), 0)::int FROM eval_wall_extensions WHERE eval_id = $1`, evalID).Scan(&total))
	x.Ext, err = q.CreateEvalWallExtension(ctx, store.CreateEvalWallExtensionParams{
		EvalID: evalID, Seconds: seconds, WallSecondsAfter: eval.TrialWallSeconds + total + seconds,
		IdempotencyKey: key, CreatedBy: ownerID,
	})
	must("append ledger row", err)
	x.Moved, err = q.ExtendEvalTrialWalls(ctx, store.ExtendEvalTrialWallsParams{Seconds: seconds, EvalID: evalID, LockedTrialIds: trialIDs})
	must("move deadlines", err)
	must("backstop", q.BackstopEvalTrialWalls(ctx, evalID))
	moved := make([]uuid.UUID, 0, len(x.Moved))
	for _, m := range x.Moved {
		moved = append(moved, m.ID)
	}
	must("record deliveries", q.CreateEvalWallExtensionDeliveries(ctx, store.CreateEvalWallExtensionDeliveriesParams{
		ExtensionID: x.Ext.ID, EvalID: evalID, TrialIds: moved,
	}))
	return x
}

// commit commits the held writer transaction.
func (x *evalWallExtend) commit() {
	x.t.Helper()
	x.done = true
	if err := x.tx.Commit(x.env.ctx); err != nil {
		x.t.Fatalf("commit extend: %v", err)
	}
}

// rollback abandons the held writer transaction; a second call is a no-op.
func (x *evalWallExtend) rollback() {
	if x.done {
		return
	}
	x.done = true
	_ = x.tx.Rollback(x.env.ctx)
}

// extendEvalWall is the "commit now" form.
func extendEvalWall(t *testing.T, env codexTestEnv, evalID, ownerID uuid.UUID, seconds int32, key string) *evalWallExtend {
	t.Helper()
	x := beginEvalWallExtend(t, env, evalID, ownerID, seconds, key)
	x.commit()
	return x
}
