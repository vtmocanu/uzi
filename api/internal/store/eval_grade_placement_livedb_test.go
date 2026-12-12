package store_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
)

// These queries decide placement from the run row. The separate grading row
// is needed at claim time and is exercised by the claim fixtures.
func queuedGradeForPlacement(fx *fleetFixture) uuid.UUID {
	fx.t.Helper()
	run := fx.queuedRun()
	mustExec(fx.ctx, fx.t, fx.pool, `UPDATE runs SET kind='eval_grade', issue_iid=NULL,
		harness='claude', report_only=true, status_since=now()-interval '1 hour' WHERE id=$1`, run)
	return run
}

func TestEvalGradeOnlineCountLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	run := queuedGradeForPlacement(fx)
	fx.jobWorker("trial-only", capOf(2), false, capability.EvalTrialV1)
	check := func(want int64) {
		t.Helper()
		got := claimableRow(fx, run)
		if got.StrictEligible != want || got.Claimable != want {
			t.Fatalf("grade online count: strict=%d claimable=%d, want %d each", got.StrictEligible, got.Claimable, want)
		}
	}
	check(0)
	fx.jobWorker("grader", capOf(2), false, capability.EvalGradeV1)
	check(1) // Both workers are online and free.
}

func TestEvalGradeUnplaceableLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	optInEphemeral(fx)
	run := queuedGradeForPlacement(fx)
	fx.jobWorker("trial-only", capOf(1), false, capability.EvalTrialV1)
	lease := leaseInterval(leaseTwoHours)
	if !phaseListedUnplaceable(fx, lease)[run] {
		t.Fatal("queued grade with only a trial-capable worker should trigger gap provisioning")
	}
	fx.jobWorker("grader", capOf(1), false, capability.EvalGradeV1)
	if phaseListedUnplaceable(fx, lease)[run] {
		t.Fatal("an idle grader should satisfy placement")
	}
}

func TestEvalGradeSaturationLiveDB(t *testing.T) {
	fx := newFleetFixture(t)
	optInEphemeral(fx)
	run := queuedGradeForPlacement(fx)
	busy := fx.jobWorker("busy", capOf(1), false, capability.EvalTrialV1)
	fx.holdActive(busy, 1)
	lease := leaseInterval(leaseTwoHours)
	check := func(stage string, want bool) {
		t.Helper()
		if got := phaseListedSaturation(fx, lease)[run]; got != want {
			t.Fatalf("%s: listed for saturation=%t, want %t", stage, got, want)
		}
	}
	check("only a full trial worker", false)

	// Isolate the capable-worker EXISTS arm with no free slots in the fleet.
	gradeCaps := []string{capability.EvalTrialV1, capability.EvalGradeV1}
	mustExec(fx.ctx, t, fx.pool, "UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", busy, gradeCaps)
	check("full grader", true)

	// Isolate the free-slot NOT EXISTS arm with the full grader still online.
	idle := fx.jobWorker("idle", capOf(1), false, capability.EvalTrialV1)
	check("full grader and idle trial worker", true)
	mustExec(fx.ctx, t, fx.pool, "UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", idle, gradeCaps)
	check("full grader and idle grader", false)
}

func TestEvalGradeProviderCapacityLiveDB(t *testing.T) {
	for _, tc := range []struct {
		engine   string
		common   []string
		reviewer string
	}{
		{"claude", []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.ClaudeProviderV1}, capability.ClaudeProviderJudgeV1},
		{"codex", []string{capability.EvalGradeV1, capability.EvalGradeProviderV1, capability.CodexProviderV1, capability.CodexHarnessV1,
			capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CodexCustomModelV1}, capability.CodexProviderCheckerV1},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			fx := newFleetFixture(t)
			optInEphemeral(fx)
			run := queuedGradeForPlacement(fx)
			mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET harness=$2, model_provider_id=$3, model_provider_revision=1,
				model_provider_key_mode='user_key', model_provider_key_secret_id=$4, model_provider_key_rev=1
				WHERE id=$1`, run, tc.engine, uuid.New(), uuid.New())
			worker := fx.jobWorker("provider", capOf(1), false, tc.common...)
			lease := leaseInterval(leaseTwoHours)
			if row := claimableRow(fx, run); row.StrictEligible != 0 || row.Claimable != 0 {
				t.Fatalf("worker without reviewer protocol counted: %+v", row)
			}
			if !phaseListedUnplaceable(fx, lease)[run] {
				t.Fatal("no worker has the reviewer protocol")
			}
			fx.holdActive(worker, 1)
			if phaseListedSaturation(fx, lease)[run] {
				t.Fatal("busy worker without reviewer protocol counted for saturation")
			}
			full := append(append([]string{}, tc.common...), tc.reviewer)
			mustExec(fx.ctx, t, fx.pool, "UPDATE workers SET protocol_capabilities=$2 WHERE id=$1", worker, full)
			if !phaseListedSaturation(fx, lease)[run] {
				t.Fatal("eligible full worker did not count for saturation")
			}
			fx.jobWorker("provider-idle", capOf(1), false, full...)
			if row := claimableRow(fx, run); row.Claimable != 1 {
				t.Fatalf("eligible idle worker unavailable: %+v", row)
			}
			if phaseListedUnplaceable(fx, lease)[run] || phaseListedSaturation(fx, lease)[run] {
				t.Fatal("eligible idle worker did not satisfy provisioning")
			}
		})
	}
}
