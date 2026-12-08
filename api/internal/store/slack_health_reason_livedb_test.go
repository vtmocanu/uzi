package store_test

import (
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// TestGetSlackRunContextHealthReasonLiveDB pins that the Slack run-context row carries the run's
// health_reason (issue #4224): the root context label names a queued run at its own custody hold
// bound from it. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres
// (./e2e/run-store-it.sh provides one).
func TestGetSlackRunContextHealthReasonLiveDB(t *testing.T) {
	fx := newWPFixture(t)

	bound := fx.run(wpRun{status: "queued"})
	mustExec(fx.ctx, t, fx.pool,
		`UPDATE runs SET health = 'waiting_worker', health_reason = $2, health_since = now() WHERE id = $1`,
		bound, apitypes.ReasonCustodyRunHoldBound)
	row, err := fx.q.GetSlackRunContext(fx.ctx, bound)
	if err != nil {
		t.Fatalf("GetSlackRunContext: %v", err)
	}
	if row.Health != "waiting_worker" || !row.HealthReason.Valid || row.HealthReason.String != apitypes.ReasonCustodyRunHoldBound {
		t.Fatalf("health = %q, health_reason = %+v; want waiting_worker with the per-run bound reason", row.Health, row.HealthReason)
	}

	plain := fx.run(wpRun{status: "queued"})
	row, err = fx.q.GetSlackRunContext(fx.ctx, plain)
	if err != nil {
		t.Fatalf("GetSlackRunContext (no reason): %v", err)
	}
	if row.HealthReason.Valid {
		t.Fatalf("health_reason = %+v for a run with no reason, want NULL", row.HealthReason)
	}
}
