package store_test

import "testing"

func TestEvalHoldoutOrdinaryPlacementLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	optInEphemeral(fx)
	run := fx.queuedRun()
	mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET kind='eval_holdout', issue_iid=NULL,
		required_capabilities=ARRAY['placement-test-cap'], status_since=now()-interval '1 hour' WHERE id=$1`, run)

	lease := leaseInterval(leaseTwoHours)
	if phaseListedUnplaceable(fx, lease)[run] {
		t.Fatal("holdout generated ordinary capability-gap provisioning demand")
	}
	busy := fx.jobWorker("busy", capOf(1), false, "eval_holdout_v1")
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET capabilities=ARRAY['placement-test-cap'] WHERE id=$1`, busy)
	fx.holdActive(busy, 1)
	if phaseListedSaturation(fx, lease)[run] {
		t.Fatal("holdout generated ordinary saturation provisioning demand")
	}
	idle := fx.jobWorker("idle", capOf(1), false, "eval_holdout_v1")
	mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET capabilities=ARRAY['placement-test-cap'] WHERE id=$1`, idle)
	if got := claimableRow(fx, run); got.StrictEligible != 0 || got.Claimable != 0 {
		t.Fatalf("ordinary workers counted for holdout: %+v", got)
	}
	admitted, err := fx.q.RunAdmittableForEphemeralProvision(fx.ctx, run)
	if err != nil || admitted {
		t.Fatalf("ordinary provision recheck: admitted=%v err=%v", admitted, err)
	}
}
