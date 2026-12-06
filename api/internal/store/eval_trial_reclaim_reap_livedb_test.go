package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4900: the hosted reaper's arm (i) also reaps a bound ephemeral worker that lacks
// eval_trial_reclaim_v1 when its run is an organization-funded eval trial still waiting for a claim, through
// both statements (the lock selects, the delete re-checks the same predicate).
func TestEvalTrialReclaimCapabilityReapLiveDB(t *testing.T) {
	seed := func(t *testing.T, operatorKey bool, caps []string) (*fleetFixture, uuid.UUID, time.Time) {
		fx := newFleetFixture(t)
		t.Cleanup(func() { mustExec(fx.ctx, t, fx.pool, "DELETE FROM users WHERE id=$1", fx.userID) })
		run := queuedEvalPlacementRun(fx)
		bindRunToProvider(fx, run, "eval-trial-"+uuid.NewString())
		if operatorKey {
			mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET model_provider_key_mode = 'operator_key' WHERE id = $1`, run)
		}
		w := seedEphemeralWorkerBound(fx, run)
		now := time.Now()
		setWorkerClock(fx, w, now, now)
		mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities = $2, last_heartbeat_at = now() WHERE id = $1`, w, caps)
		return fx, w, now
	}
	reap := func(fx *fleetFixture, now time.Time) {
		fx.t.Helper()
		if _, err := store.ReapEphemeralWorkers(fx.ctx, fx.pool, pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}, pgtype.Interval{}); err != nil {
			fx.t.Fatal(err)
		}
	}
	base := []string{"eval_trial_v1", claudeProviderCap}
	capable := []string{"eval_trial_v1", "eval_trial_reclaim_v1", claudeProviderCap}

	t.Run("a worker without the capability is reaped for an organization-funded trial, a capable one is kept", func(t *testing.T) {
		fx, w, now := seed(t, true, base)
		reap(fx, now)
		if workerExists(fx, w) {
			t.Fatal("a base worker bound to an organization-funded eval trial was not reaped")
		}
		fx, w, now = seed(t, true, capable)
		reap(fx, now)
		if !workerExists(fx, w) {
			t.Fatal("a reclaim-capable worker bound to an organization-funded eval trial was reaped")
		}
	})
	t.Run("a worker without the capability is kept for a per-user-key trial", func(t *testing.T) {
		fx, w, now := seed(t, false, base)
		reap(fx, now)
		if !workerExists(fx, w) {
			t.Fatal("a base worker bound to a per-user-key eval trial was reaped")
		}
	})
}
