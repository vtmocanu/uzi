package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestPlanCrossCheckPersistentProvisioningMirrorsLiveDB(t *testing.T) {
	for _, kind := range []string{"required lead", "Codex required lead", "cross_check child", "round-2 cross_check child", "orphan cross_check child"} {
		for _, tc := range []struct {
			name      string
			protocols []string
			placed    bool
		}{
			{"released without cross-check protocol", []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}, false},
			{"cross-check without Codex runtime", []string{capability.CodexHarnessV1, capability.CrossCheckV1}, true},
			{"full protocols", []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CrossCheckV1}, true},
			{"round-aware protocols", []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4, capability.CrossCheckV1, capability.CrossCheckRoundsV1}, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				fx := newFleetFixture(t)
				optInEphemeral(fx)
				t.Cleanup(func() {
					mustExec(fx.ctx, t, fx.pool, `UPDATE users SET ephemeral_workers_enabled=false WHERE id=$1`, fx.userID)
				})
				workerID := fx.worker("persistent", capOf(1), false)
				mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, workerID, tc.protocols)
				runID := queuedRunWithCaps(fx, []string{})
				mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET status_since=now()-interval '1 hour',
					required_tools='{}' WHERE id=$1`, runID)
				switch kind {
				case "required lead":
					mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET plan_cross_check_required=true,harness='claude' WHERE id=$1`, runID)
				case "Codex required lead":
					mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET plan_cross_check_required=true,harness='codex' WHERE id=$1`, runID)
				case "cross_check child", "round-2 cross_check child", "orphan cross_check child":
					leadID := fx.queuedRun()
					mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET status='running',claim_generation=1 WHERE id=$1`, leadID)
					mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET kind='cross_check',issue_iid=NULL,target_run_id=$2,
						harness='codex',report_only=true,budget_wall_seconds=1800 WHERE id=$1`, runID, leadID)
					if kind != "orphan cross_check child" {
						round, limit, enabled := 1, 0, false
						if kind == "round-2 cross_check child" {
							round, limit, enabled = 2, 2, true
							mustExec(fx.ctx, t, fx.pool, `INSERT INTO cross_checks
                            (lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,size_class,
                             base_commit,candidate_digest,checker_harness,verdict,reason_class,decided_at,
                             deadline_at,automatic_rounds_enabled,automatic_revision_limit)
                            VALUES ($1,'plan',1,1,'plan','[]','s','base',$2,'codex','revise','revise',now(),
                                    now()+interval '5 minutes',true,2)`, leadID, []byte("placement-first"))
						}
						mustExec(fx.ctx, t, fx.pool, `INSERT INTO cross_checks
                            (lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,size_class,
                             base_commit,candidate_digest,checker_run_id,checker_harness,deadline_at,
                             automatic_rounds_enabled,automatic_revision_limit)
                            VALUES ($1,'plan',$4,1,'plan','[]','s','base',$3,$2,'codex',now()+interval '5 minutes',$5,$6)`,
							leadID, runID, []byte("placement-digest"), round, enabled, limit)
					}
				}
				placed := tc.placed && kind != "orphan cross_check child"
				if kind == "round-2 cross_check child" && tc.name != "round-aware protocols" {
					placed = false
				}
				if kind != "required lead" && tc.name == "cross-check without Codex runtime" {
					placed = false
				}
				iv := leaseInterval(leaseTwoHours)
				assertMirrors := func(busy bool) {
					t.Helper()
					gap := listedUnplaceable(fx, 1000, iv)
					sat := listedSaturation(fx, 1000, iv)
					if gap[runID] != !placed {
						t.Fatalf("busy=%v: unplaceable[%s]=%v, want %v", busy, runID, gap[runID], !placed)
					}
					if sat[runID] != (placed && busy) {
						t.Fatalf("busy=%v: saturation[%s]=%v, want %v", busy, runID, sat[runID], placed && busy)
					}
				}
				// Empty ordinary requirements cannot bypass either protocol check.
				assertMirrors(false)
				wantCount := int64(0)
				if placed {
					wantCount = 1
				}
				if got := claimableCount(fx, runID, iv); got != wantCount {
					t.Fatalf("claimable=%d, want %d", got, wantCount)
				}
				// A capable but full worker belongs to saturation; an incompatible
				// worker remains a capability gap even when its ordinary slot is full.
				fx.holdActive(workerID, 1)
				assertMirrors(true)
				var caps []string
				if err := fx.pool.QueryRow(fx.ctx, `SELECT required_capabilities FROM runs WHERE id=$1`, runID).Scan(&caps); err != nil || len(caps) != 0 {
					t.Fatalf("ordinary requirements must remain empty: caps=%v err=%v", caps, err)
				}
				var persistent bool
				if err := fx.pool.QueryRow(fx.ctx, `SELECT NOT ephemeral FROM workers WHERE id=$1`, workerID).Scan(&persistent); err != nil || !persistent {
					t.Fatalf("fixture must be persistent: persistent=%v err=%v", persistent, err)
				}
			})
		}
	}
}

func TestCodeCrossCheckExcludedFromProvisioningLiveDB(t *testing.T) {
	fx := codeCrossCheckFixture(t)
	f := fx.f
	ctx := context.Background()
	if err := insertCodeFixture(t, fx, codeFixtureHead, codeFixtureBase, "pending", nil); err != nil {
		t.Fatal(err)
	}
	mustExec(ctx, t, f.pool, `UPDATE users SET ephemeral_workers_enabled=true WHERE id=$1`, f.userID)
	mustExec(ctx, t, f.pool, `UPDATE runs SET status='running',claim_released_at=NULL WHERE id=$1`, f.runID)
	mustExec(ctx, t, f.pool, `UPDATE runs SET status_since=now()-interval '1 hour' WHERE id=$1`, fx.checkerID)
	fleet := &fleetFixture{t: t, ctx: ctx, pool: f.pool, q: f.q, userID: f.userID, repoID: f.repoID}
	for _, missingProtocol := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing-protocol=%v", missingProtocol), func(t *testing.T) {
			if missingProtocol {
				mustExec(ctx, t, f.pool, `UPDATE workers SET protocol_capabilities='{}' WHERE id=$1`, f.workerID)
			}
			iv := leaseInterval(leaseTwoHours)
			if listedUnplaceable(fleet, 1000, iv)[fx.checkerID] ||
				listedSaturation(fleet, 1000, iv)[fx.checkerID] ||
				listedIsolated(fleet, 1000)[fx.checkerID] {
				t.Fatal("CODE child must stay on its own worker without new provisioning")
			}
		})
	}
}

func TestPlanCrossCheckReleasedWorkerPlacementLiveDB(t *testing.T) {
	for _, kind := range []string{"required lead", "cross_check child", "round-2 cross_check child"} {
		t.Run(kind, func(t *testing.T) {
			fx := newFleetFixture(t)
			workerID := fx.worker("released worker", capOf(4), false)
			runID := fx.queuedRun()
			if kind == "required lead" {
				mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET plan_cross_check_required=true WHERE id=$1`, runID)
			} else {
				leadID := fx.queuedRun()
				mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET status='running',harness='claude',
     plan_cross_check_required=true,auto_approve=true,worker_id=$2,claim_generation=1,
     claim_released_at=NULL WHERE id=$1`, leadID, workerID)
				mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET kind='cross_check',issue_iid=NULL,target_run_id=$2,
     harness='codex',report_only=true,budget_wall_seconds=300,trigger_source='cross_check',
     auto_approve=true,dispatched_at=now(),priority=2 WHERE id=$1`, runID, leadID)
				round, limit, enabled := 1, 0, false
				if kind == "round-2 cross_check child" {
					round, limit, enabled = 2, 2, true
					mustExec(fx.ctx, t, fx.pool, `INSERT INTO cross_checks
     (lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,size_class,
      base_commit,candidate_digest,checker_harness,verdict,reason_class,decided_at,
      deadline_at,automatic_rounds_enabled,automatic_revision_limit)
     VALUES ($1,'plan',1,1,'plan','[]','s',repeat('a',40),$2,'codex','revise','revise',now(),
             now()+interval '5 minutes',true,2)`, leadID, []byte("first-digest"))
				}
				mustExec(fx.ctx, t, fx.pool, `INSERT INTO cross_checks
     (id,lead_run_id,checker_run_id,stage,round,lead_claim_generation,
      plan_md,milestones,size_class,base_commit,candidate_digest,checker_harness,deadline_at,
      automatic_revision_limit,automatic_rounds_enabled)
     VALUES ($1,$2,$3,'plan',$5,1,'plan','[]'::jsonb,'s',repeat('a',40),
      $4,'codex',now()+interval '5 minutes',$6,$7)`, uuid.New(), leadID, runID, []byte("test-digest"), round, limit, enabled)
			}
			// All existing Codex protocol requirements pass. Only the new capability is absent.
			releasedCaps := []string{capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexRuntimeV4}
			if kind == "round-2 cross_check child" {
				releasedCaps = append(releasedCaps, capability.CrossCheckV1)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, workerID, releasedCaps)
			countParams := store.CountOnlineWorkersClaimableForRunParams{RunID: runID,
				CrossCheckEvaluatedAt:    planCrossCheckTime(time.Now()),
				CrossCheckAffinityCutoff: planCrossCheckTime(time.Now().Add(-2 * time.Minute)),
				HeartbeatCutoff:          pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true}}
			count, err := fx.q.CountOnlineWorkersClaimableForRun(fx.ctx, countParams)
			if err != nil || count.Claimable != 0 {
				t.Fatalf("released worker placement count=%d err=%v, want 0", count.Claimable, err)
			}
			params := store.ClaimRunParams{WorkerID: pgU(workerID), UserID: fx.userID,
				CrossCheckEvaluatedAt:    countParams.CrossCheckEvaluatedAt,
				CrossCheckAffinityCutoff: countParams.CrossCheckAffinityCutoff,
				AffinityCutoff:           pgtype.Timestamptz{Time: time.Now().Add(-2 * time.Minute), Valid: true},
				HeartbeatCutoff:          countParams.HeartbeatCutoff, SpreadCutoff: pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true},
				WorkerProtocolCaps: releasedCaps, CapabilityAware: false}
			if _, err := fx.q.ClaimRun(fx.ctx, params); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("released worker claimed cross-check lane with ordinary capability matching off: %v", err)
			}
			capable := append(releasedCaps, capability.CrossCheckV1)
			if kind == "round-2 cross_check child" {
				capable = append(releasedCaps, capability.CrossCheckRoundsV1)
			}
			mustExec(fx.ctx, t, fx.pool, `UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, workerID, capable)
			count, err = fx.q.CountOnlineWorkersClaimableForRun(fx.ctx, countParams)
			if err != nil || count.Claimable != 1 {
				t.Fatalf("capable worker placement count=%d err=%v, want 1", count.Claimable, err)
			}
			params.WorkerProtocolCaps = capable
			claimed, err := fx.q.ClaimRun(fx.ctx, params)
			if err != nil || claimed.ID != runID {
				t.Fatalf("capable worker could not claim candidate: id=%s err=%v", claimed.ID, err)
			}
		})
	}
}
