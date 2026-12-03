package workersvc

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4951: heartbeat readoption (Service.Heartbeat -> FrozenReadoptRunsFromSnapshot) restored a
// queued human-gated plan-cross-check lead to running from a snapshot that lists it live, without
// the current bound approval SetRunRunning requires. These tests drive the production route: the
// run is reclaimed through svc.Claim, its running report is refused, a never-started sweep resets
// it to queued at the SAME generation with its worker kept, and accepted heartbeats keep listing it
// at running. Without a current approval the row must stay queued and untouched; with one it is
// readopted.

var readoptDeclinePicked = []string{
	"status", "status_since", "updated_at", "health", "health_reason", "health_since",
	"budget_paused_seconds", "requeue_count", "stale_requeue_generation", "claim_generation",
	"claim_released_at", "worker_id",
}

// seedGatedPresentedRun seeds a queued issue run at claim_generation 1 (a prior generation), as a
// human-gated lead (plan_cross_check_gated, not auto-approved) with a stored plan and a gate
// presented through PublishRunGatePresentation. It returns the run and the current gate revision.
//
// How the "no earlier custody hold" premise holds: the run is INSERTed directly at generation 1, so
// no claim ever opened a recovery_custody_holds row for generation 1. The reclaim below opens the
// generation-2 hold only, so SweepClaimedNeverStarted finds no open hold of an earlier generation
// and takes its plain uncharged reset arm, not the #3859 defer / charge / unwitnessed-park arms
// (every one of those requires an open hold with generation < claim_generation). The row is
// unpinned (worker_id NULL) like the other custody-continuation fixtures; the claim pins it.
func (f *cncFixture) seedGatedPresentedRun(t *testing.T, presentations int) (uuid.UUID, int64) {
	t.Helper()
	run := f.seedRun("queued", 1)
	f.env.exec(`UPDATE runs SET plan_cross_check_gated = true, harness = 'claude', plan_md = 'plan A',
		milestones_candidate = '[]'::jsonb, required_capabilities = '{}', required_tools = '{}', size_class = 's'
		WHERE id = $1`, run)
	var payload []byte
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT jsonb_build_object(
		'plan_md', plan_md, 'milestones', milestones_candidate,
		'required_capabilities', ARRAY(SELECT DISTINCT cap FROM unnest(required_capabilities) AS cap ORDER BY cap),
		'required_tools', ARRAY(SELECT DISTINCT tool FROM unnest(required_tools) AS tool ORDER BY tool),
		'size_class', NULLIF(size_class, '')
	) FROM runs WHERE id = $1`, run).Scan(&payload); err != nil {
		t.Fatalf("gate payload: %v", err)
	}
	var rev int64
	for range presentations {
		var err error
		rev, err = f.env.q.PublishRunGatePresentation(f.env.ctx, store.PublishRunGatePresentationParams{
			ID: run, PresentedPayload: payload, PayloadDigest: []byte("test-digest"),
		})
		if err != nil {
			t.Fatalf("PublishRunGatePresentation: %v", err)
		}
	}
	return run, rev
}

// approve records an applied, bound approve_plan input at `revision`.
func (f *cncFixture) approve(run uuid.UUID, revision int64) {
	f.env.exec(`INSERT INTO run_user_inputs (run_id, kind, body, consumed_at, applied_at, disposition, gate_binding, gate_revision)
		VALUES ($1, 'approve_plan', '{}', now(), now(), 'applied', 'bound', $2)`, run, revision)
}

type activeRow struct {
	gen        int64
	phase      string
	pending    bool
	reportedAt time.Time
}

func (f *cncFixture) activeRow(t *testing.T, run uuid.UUID) activeRow {
	t.Helper()
	var a activeRow
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT claim_generation, phase, terminal_pending, reported_at
		FROM worker_active_runs WHERE worker_id = $1 AND run_id = $2`, f.workerID, run).
		Scan(&a.gen, &a.phase, &a.pending, &a.reportedAt); err != nil {
		t.Fatalf("worker_active_runs row: %v", err)
	}
	return a
}

func (f *cncFixture) earlierOpenHolds(t *testing.T, run uuid.UUID, gen int64) int64 {
	t.Helper()
	var n int64
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM recovery_custody_holds
		WHERE run_id = $1 AND state = 'open' AND generation < $2`, run, gen).Scan(&n); err != nil {
		t.Fatalf("count earlier holds: %v", err)
	}
	return n
}

// requireNoQueuedCustodyLimit asserts what this fixture's Params say: its CustodyHoldLimit reader
// is not a transaction-rows reader, so queued-custody admission is disabled and
// ParkFrozenQueuedCustodyExhausted cannot park the run during a heartbeat.
func (f *cncFixture) requireNoQueuedCustodyLimit(t *testing.T) {
	t.Helper()
	if got := f.svc.queuedCustodyCachedLimit(f.env.ctx); got != 0 {
		t.Fatalf("queued custody cached limit = %d, want 0 (disabled)", got)
	}
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.env.ctx) }()
	limit, err := f.svc.queuedCustodyAdmission(f.env.ctx, tx, 8)
	if err != nil || limit != 0 {
		t.Fatalf("queued custody admission = %d, %v, want 0 (disabled by the fixture's Params)", limit, err)
	}
}

func TestPlanCrossCheckReadoptDeclineLiveDB(t *testing.T) {
	for _, approval := range []string{"stale_revision", "none"} {
		t.Run(approval, func(t *testing.T) {
			env := setupCodexLiveDB(t)
			f := newCNCFixture(t, env, 5)
			f.requireNoQueuedCustodyLimit(t)

			presentations := 1
			if approval == "stale_revision" {
				presentations = 2
			}
			run, rev := f.seedGatedPresentedRun(t, presentations)
			if approval == "stale_revision" {
				f.approve(run, rev-1)
			}

			// Premise, asserted by query: queued at generation 1, human-gated, not auto-approved, a
			// presented plan, the current revision with no approval bound to it, and no open hold.
			var (
				status                         string
				gen                            int64
				gated, auto, planStored        bool
				currentApprovals, openHoldsAll int64
			)
			if err := env.pool.QueryRow(env.ctx, `SELECT status, claim_generation, plan_cross_check_gated, auto_approve, plan_md IS NOT NULL,
				(SELECT count(*) FROM run_user_inputs i WHERE i.run_id = r.id AND i.kind = 'approve_plan'
				   AND i.applied_at IS NOT NULL AND i.gate_binding = 'bound' AND i.gate_revision = r.gate_revision),
				(SELECT count(*) FROM recovery_custody_holds h WHERE h.run_id = r.id AND h.state = 'open')
				FROM runs r WHERE r.id = $1`, run).Scan(&status, &gen, &gated, &auto, &planStored, &currentApprovals, &openHoldsAll); err != nil {
				t.Fatal(err)
			}
			if status != "queued" || gen != 1 || !gated || auto || !planStored || currentApprovals != 0 || openHoldsAll != 0 || rev < 1 {
				t.Fatalf("premise: status=%s gen=%d gated=%v auto=%v plan=%v current approvals=%d open holds=%d rev=%d",
					status, gen, gated, auto, planStored, currentApprovals, openHoldsAll, rev)
			}

			// Reclaim through the service: generation advances to N.
			const n = int64(2)
			f.claimRun(t, run, n)
			if got := f.run(t, run); got.Status != "claimed" || got.ClaimGeneration != n {
				t.Fatalf("after claim: status=%s gen=%d, want claimed/%d", got.Status, got.ClaimGeneration, n)
			}
			if got := f.earlierOpenHolds(t, run, n); got != 0 {
				t.Fatalf("open holds of an earlier generation = %d, want 0 (the reset must be the plain arm)", got)
			}

			// The running report is refused by SetRunRunning's cross-check clause.
			g := n
			res, err := f.svc.SetStateReportWithReconciliation(env.ctx, f.wkr, run, StateRequest{State: "running", ClaimGeneration: &g})
			if err != nil {
				t.Fatalf("running report: %v", err)
			}
			if res.Applied {
				t.Fatalf("running report applied for a gated run without a current approval")
			}
			if got := f.run(t, run); got.Status != "claimed" {
				t.Fatalf("after refused report: status=%s, want claimed", got.Status)
			}

			// An accepted heartbeat lists the flight at N/running; the row persists.
			e := f.next()
			if got := f.heartbeat(t, e, f.nonce, f.listEntry(run, n)); got != e {
				t.Fatalf("listing heartbeat at %d not accepted (worker epoch %d)", e, got)
			}
			listed := f.activeRow(t, run)
			if listed.gen != n || listed.phase != "running" || listed.pending {
				t.Fatalf("worker_active_runs = %+v, want (gen %d, running, not terminal_pending)", listed, n)
			}
			if got := f.run(t, run); got.Status != "claimed" {
				t.Fatalf("a listing heartbeat moved the claimed run to %s", got.Status)
			}

			// The sweep resets it, past the claim grace, to a plain uncharged queued row at N.
			f.backdate(run)
			sw := f.sweep(t)
			f.assertQueued(t, run, 0, "never-started sweep")
			if got := f.run(t, run); got.ClaimGeneration != n {
				t.Fatalf("claim_generation after sweep = %d, want %d", got.ClaimGeneration, n)
			}
			if sw.ClaimedReset < 1 || sw.ClaimedCharged != 0 || sw.ClaimedExhausted != 0 || sw.ClaimedUnwitnessed != 0 {
				t.Fatalf("sweep = %+v, want a plain reset (not deferred, charged, exhausted or unwitnessed)", sw)
			}
			want := f.pick(t, run, readoptDeclinePicked)

			// OWNER PIN: two consecutive accepted heartbeats, no sweep between them, each listing
			// N/running at a strictly increasing epoch. The row must stay queued and unwritten.
			// Seeded from the pre-sweep listing so every pinned heartbeat proves its own snapshot landed.
			prev := listed.reportedAt
			for i := 1; i <= 2; i++ {
				e := f.next()
				if got := f.heartbeat(t, e, f.nonce, f.listEntry(run, n)); got != e {
					t.Fatalf("pin heartbeat %d at epoch %d not accepted (worker epoch %d)", i, e, got)
				}
				a := f.activeRow(t, run)
				if a.gen != n || a.phase != "running" || a.pending {
					t.Fatalf("pin heartbeat %d: worker_active_runs = %+v, want (gen %d, running, not terminal_pending)", i, a, n)
				}
				if !a.reportedAt.After(prev) {
					t.Fatalf("pin heartbeat %d: reported_at %v did not advance past %v", i, a.reportedAt, prev)
				}
				prev = a.reportedAt
				got := f.run(t, run)
				if got.Status != "queued" || got.ClaimReleasedAt.Valid || uuid.UUID(got.WorkerID.Bytes) != f.workerID {
					t.Fatalf("pin heartbeat %d: status=%s claim_released=%v worker=%v, want queued, claim kept, worker unchanged",
						i, got.Status, got.ClaimReleasedAt.Valid, got.WorkerID)
				}
				assertPicked(t, fmt.Sprintf("pin heartbeat %d", i), want, f.pick(t, run, readoptDeclinePicked))
			}

			// Positive control on the same fixture: an applied bound approval at the CURRENT
			// revision (the presented payload is unchanged) lets the next heartbeat readopt it.
			f.approve(run, rev)
			e = f.next()
			if got := f.heartbeat(t, e, f.nonce, f.listEntry(run, n)); got != e {
				t.Fatalf("control heartbeat at %d not accepted (worker epoch %d)", e, got)
			}
			if got := f.run(t, run); got.Status != "running" || got.ClaimGeneration != n {
				t.Fatalf("control: status=%s gen=%d, want running/%d", got.Status, got.ClaimGeneration, n)
			}
		})
	}
}

// TestPlanCrossCheckReadoptRefundLiveDB is the refund control for an admitted (ungated,
// non-cross-check) row: the #4951 conjunct must not disturb readoption's requeue refund.
//   - production_charge: the charge and its provenance come from the production stale-worker
//     requeue (RequeueRunsOfStaleWorkers, as TestPublicationEnrollmentWaitingSnapshotAccountingLiveDB
//     does); the next accepted heartbeat readopts the run to running and refunds exactly that charge.
//   - floored_at_baseline: the floor arm (requeue_count already at requeue_episode_baseline) is seeded
//     by direct SQL, because no production writer leaves a refundable charge at the baseline; it pins
//     only the readoption statement's GREATEST(..., baseline) arithmetic.
func TestPlanCrossCheckReadoptRefundLiveDB(t *testing.T) {
	t.Run("production_charge", func(t *testing.T) {
		env := setupCodexLiveDB(t)
		f := newCNCFixture(t, env, 5)
		run := f.seedRun("queued", 1)
		// An earlier retry charge (1, baseline 0) distinguishes a provenance refund (2 -> 1) from a
		// reset to the baseline (2 -> 0).
		f.env.exec(`UPDATE runs SET requeue_count = 1, requeue_episode_baseline = 0 WHERE id = $1`, run)
		const n = int64(2)
		f.claimRun(t, run, n)
		g := n
		if _, err := f.svc.SetStateReportWithReconciliation(env.ctx, f.wkr, run, StateRequest{State: "running", ClaimGeneration: &g}); err != nil {
			t.Fatalf("running report: %v", err)
		}
		before := f.run(t, run)
		if before.Status != "running" || before.RequeueCount != 1 || before.RequeueEpisodeBaseline != 0 ||
			before.PlanCrossCheckGated || before.PlanCrossCheckRequired {
			t.Fatalf("premise: status=%s gated=%v required=%v, want an ungated running run",
				before.Status, before.PlanCrossCheckGated, before.PlanCrossCheckRequired)
		}
		// The worker is partitioned beyond the stale window; the production sweeper writes the
		// queued state, the charge and the matching-generation refund provenance.
		f.env.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '3 hours' WHERE id = $1`, f.workerID)
		rows, err := f.env.q.RequeueRunsOfStaleWorkers(f.env.ctx, store.RequeueRunsOfStaleWorkersParams{
			MaxRequeues: 5, Cutoff: pgconv.Time(time.Now().Add(-time.Hour)),
		})
		if err != nil {
			t.Fatalf("RequeueRunsOfStaleWorkers: %v", err)
		}
		found := false
		for _, r := range rows {
			found = found || r.ID == run
		}
		if !found {
			t.Fatal("production stale-worker requeue did not requeue the run")
		}
		charged := f.run(t, run)
		if charged.Status != "queued" || charged.ClaimGeneration != n || charged.ClaimReleasedAt.Valid ||
			charged.RequeueCount != before.RequeueCount+1 ||
			!charged.StaleRequeueGeneration.Valid || charged.StaleRequeueGeneration.Int64 != n {
			t.Fatalf("after stale requeue: status=%s gen=%d requeue_count=%d stale_gen=%v, want queued/%d/%d/%d",
				charged.Status, charged.ClaimGeneration, charged.RequeueCount, charged.StaleRequeueGeneration,
				n, before.RequeueCount+1, n)
		}
		e := f.next()
		if got := f.heartbeat(t, e, f.nonce, f.listEntry(run, n)); got != e {
			t.Fatalf("heartbeat at %d not accepted (worker epoch %d)", e, got)
		}
		got := f.run(t, run)
		if got.Status != "running" || got.RequeueCount != before.RequeueCount || got.StaleRequeueGeneration.Valid {
			t.Fatalf("after readopt: status=%s requeue_count=%d stale_gen=%v, want running/%d/NULL",
				got.Status, got.RequeueCount, got.StaleRequeueGeneration, before.RequeueCount)
		}
	})
	t.Run("floored_at_baseline", func(t *testing.T) {
		env := setupCodexLiveDB(t)
		f := newCNCFixture(t, env, 5)
		run := f.seedRun("queued", 1)
		const n = int64(2)
		f.claimRun(t, run, n)
		f.env.exec(`UPDATE runs SET status = 'queued', requeue_count = 1, requeue_episode_baseline = 1,
			stale_requeue_generation = claim_generation WHERE id = $1`, run)
		if got := f.run(t, run); got.Status != "queued" || got.ClaimGeneration != n || got.ClaimReleasedAt.Valid ||
			got.PlanCrossCheckGated || got.PlanCrossCheckRequired {
			t.Fatalf("premise: status=%s gen=%d released=%v gated=%v required=%v", got.Status, got.ClaimGeneration,
				got.ClaimReleasedAt.Valid, got.PlanCrossCheckGated, got.PlanCrossCheckRequired)
		}
		e := f.next()
		if got := f.heartbeat(t, e, f.nonce, f.listEntry(run, n)); got != e {
			t.Fatalf("heartbeat at %d not accepted (worker epoch %d)", e, got)
		}
		got := f.run(t, run)
		if got.Status != "running" || got.RequeueCount != 1 || got.RequeueEpisodeBaseline != 1 || got.StaleRequeueGeneration.Valid {
			t.Fatalf("status=%s requeue_count=%d baseline=%d stale_gen=%v, want running/1/1/NULL",
				got.Status, got.RequeueCount, got.RequeueEpisodeBaseline, got.StaleRequeueGeneration)
		}
	})
}
