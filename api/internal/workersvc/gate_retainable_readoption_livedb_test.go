package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158: the readoption residuals of the retained same-gate handoff, driven through the
// production heartbeat path (FrozenReadoptRunsFromSnapshot, FrozenFailRunsMissingFromSnapshot and
// FrozenRequeueRunsMissingFromSnapshot in one transaction) with no change to that SQL. Each test
// states its pass criteria; a violation is a finding to bring back, never a reason to edit the SQL.

func newHandoffCNC(t *testing.T, maxRequeues int) *cncFixture {
	t.Helper()
	env := setupCodexLiveDB(t)
	f := newCNCFixture(t, env, maxRequeues)
	caps := append(append([]string{}, f.wkr.ProtocolCapabilities...), handoffCaps...)
	f.wkr.ProtocolCapabilities = caps
	env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.workerID, caps)
	return f
}

// gatedPresented seeds a running gated lead, publishes its gate at revision 1 and requeues it (the
// first flight died), exactly as a stopped flight leaves it.
func (f *cncFixture) gatedPresented(t *testing.T) (uuid.UUID, *uuid.UUID) {
	t.Helper()
	run := f.seedRun("running", 1)
	f.env.exec(`UPDATE runs SET worker_id = $2, plan_cross_check_gated = true, auto_approve = false, plan_source = 'agent',
	        session_id = 'sess-ra', started_at = now() - interval '1 minute', claimed_at = now() WHERE id = $1`, run, f.workerID)
	g, id := int64(1), uuid.New()
	plan, sess, caps, tools := gatePlanA, "sess-ra", []string{}, []string{}
	ms := []Milestone{{ID: "m1", Title: "First"}}
	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, StateRequest{
		State: "awaiting_approval", ClaimGeneration: &g, PlanMd: &plan, SessionID: &sess, PresentationID: &id,
		Milestones: &ms, RequiredCapabilities: &caps, RequiredTools: &tools})
	if err != nil || !res.Applied || res.GateRevision != 1 {
		t.Fatalf("publish gate = %+v, %v", res, err)
	}
	f.env.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
	return run, &id
}

func (f *cncFixture) claimPayload(t *testing.T, run uuid.UUID) *ClaimPayload {
	t.Helper()
	p, err := f.svc.Claim(f.env.ctx, f.wkr, nil)
	if err != nil || p == nil || p.RunID != run.String() {
		t.Fatalf("Claim = %+v, %v, want run %s", p, err, run)
	}
	return p
}

func (f *cncFixture) listAt(t *testing.T, run uuid.UUID, gen int64, phase string) {
	t.Helper()
	e := f.next()
	entry := ActiveRunEntry{RunID: run.String(), ClaimGeneration: gen, Phase: phase}
	if got := f.heartbeat(t, e, f.nonce, entry); got != e {
		t.Fatalf("snapshot at epoch %d listing %s@%d was not accepted (worker epoch %d)", e, phase, gen, got)
	}
}

// present sends the handoff report for the claim and ages the gate so the missing fence applies.
func (f *cncFixture) present(t *testing.T, run uuid.UUID, claim *ClaimPayload) {
	t.Helper()
	w, ok := handoffWireReport(claim)
	if !ok {
		t.Fatal("no handoff report")
	}
	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, w.request())
	if err != nil || !res.Applied || res.GateRevision != 1 {
		t.Fatalf("handoff report = %+v, %v", res, err)
	}
	f.env.exec(`UPDATE runs SET status_since = now() - interval '1 hour' WHERE id = $1`, run)
}

// noApprovalNoRunning is the pass criterion shared by every residual: nothing was approved, the run
// never reached an applied running, and the claim generation never moved backwards.
func (f *cncFixture) noApprovalNoRunning(t *testing.T, run uuid.UUID, minGen int64, what string) store.Run {
	t.Helper()
	var approved bool
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT EXISTS (SELECT 1 FROM run_user_inputs WHERE run_id = $1 AND kind = 'approve_plan' AND applied_at IS NOT NULL)`, run).Scan(&approved); err != nil || approved {
		t.Fatalf("%s: an approval was applied (%v, %v)", what, approved, err)
	}
	rc, err := f.env.q.GetRunClaimContext(f.env.ctx, run)
	if err != nil || rc.HumanPlanApproved {
		t.Fatalf("%s: human_plan_approved = %v (%v)", what, rc.HumanPlanApproved, err)
	}
	r := f.run(t, run)
	if r.ClaimGeneration < minGen {
		t.Fatalf("%s: claim generation %d below %d", what, r.ClaimGeneration, minGen)
	}
	if r.Status == "failed" {
		t.Fatalf("%s: run failed (%v / %v) with no custody evidence", what, r.FailOrigin, r.FailureReason)
	}
	return r
}

// TestRetainedHandoffC1HeartbeatReadoptLiveDB: claimed@G, requeued by the stale-worker sweep, then
// readopted to running by a heartbeat that lists the flight (FrozenReadoptRunsFromSnapshot). The
// worker's first unflagged running report is refused with the row echoing running, no approval is
// applied, and a flagged S3 report from that row is refused.
func TestRetainedHandoffC1HeartbeatReadoptLiveDB(t *testing.T) {
	f := newHandoffCNC(t, 3)
	run, _ := f.gatedPresented(t)
	claim := f.claimPayload(t, run)
	g := claim.ClaimGeneration
	f.env.exec(`UPDATE runs SET status = 'queued', stale_requeue_generation = claim_generation WHERE id = $1`, run)
	f.listAt(t, run, g, "running")
	if r := f.run(t, run); r.Status != "running" || r.ClaimGeneration != g {
		t.Fatalf("readopt: status %q gen %d, want running at %d", r.Status, r.ClaimGeneration, g)
	}
	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, StateRequest{State: "running", ClaimGeneration: &g})
	if err != nil || res.Applied || res.Run.Status != "running" {
		t.Fatalf("first running = applied %v status %q err %v, want refused echoing running", res.Applied, res.Run.Status, err)
	}
	f.noApprovalNoRunning(t, run, g, "readopt before the first report")
	w, _ := handoffWireReport(claim)
	if _, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, w.request()); !errors.Is(err, ErrRetainedHandoffRefused) {
		t.Fatalf("the handoff presentation from a readopted running row = %v, want ErrRetainedHandoffRefused", err)
	}
	// The last leg: a later applied bound approve at the current gate revision, and the running
	// report is then accepted on the readopted row with the claim untouched.
	f.approveBound(t, run, 1)
	res, err = f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, StateRequest{State: "running", ClaimGeneration: &g})
	if err != nil || !res.Applied || res.Run.Status != "running" {
		t.Fatalf("running after the bound approve = applied %v status %q err %v, want accepted", res.Applied, res.Run.Status, err)
	}
	if r := f.run(t, run); r.Status != "running" || r.ClaimGeneration != g || r.ClaimReleasedAt.Valid {
		t.Fatalf("after the accepted running: status %q gen %d released %v, want running at %d, claim kept", r.Status, r.ClaimGeneration, r.ClaimReleasedAt.Valid, g)
	}
	if rc, err := f.env.q.GetRunClaimContext(f.env.ctx, run); err != nil || !rc.HumanPlanApproved {
		t.Fatalf("human_plan_approved = %v err %v, want true after the applied approve", rc.HumanPlanApproved, err)
	}
}

// approveBound applies a bound approve at gate revision rev through the production insert.
func (f *cncFixture) approveBound(t *testing.T, run uuid.UUID, rev int64) {
	t.Helper()
	f.env.exec(`INSERT INTO run_user_inputs (run_id, kind, body, consumed_at, applied_at, disposition, gate_binding, gate_revision)
	      VALUES ($1, 'approve_plan', '{}', now(), now(), 'applied', 'bound', $2)`, run, rev)
}

// TestRunningSwitchFenceLostReplyDepartureLiveDB is scenario S2 (c) continued: the flagged running
// applied but its reply was lost, a credential switch was stamped, the exact retry is refused with
// ErrRunningSwitchPending and nothing written, and the worker then leaves the registry. The
// production heartbeat omission path decides: within budget the run is requeued with the charge, at
// the cap it parks in recovery_wait with the custody hold open.
func TestRunningSwitchFenceLostReplyDepartureLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int32
	}{{"within budget", 0}, {"at the cap", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffCNC(t, 3)
			run, _ := f.gatedPresented(t)
			claim := f.claimPayload(t, run)
			g := claim.ClaimGeneration
			f.listAt(t, run, g, "running")
			f.present(t, run, claim)
			f.approveBound(t, run, 1)
			flagged := StateRequest{State: "running", ClaimGeneration: &g, RequireNoSwitchPending: true}
			if res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, flagged); err != nil || !res.Applied {
				t.Fatalf("flagged running = %+v, %v", res, err)
			}
			if n, err := f.env.q.StampHeldCredentialSwitch(f.env.ctx, store.StampHeldCredentialSwitchParams{
				Generation: pgtype.Int8{Int64: g, Valid: true}, ID: run, UserID: f.userID, WorkerID: pgconv.UUID(f.workerID)}); err != nil || n != 1 {
				t.Fatalf("StampHeldCredentialSwitch rows=%d err=%v, want one", n, err)
			}
			if _, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, flagged); !errors.Is(err, ErrRunningSwitchPending) {
				t.Fatalf("exact retry after the stamp = %v, want ErrRunningSwitchPending", err)
			}
			f.env.exec(`UPDATE runs SET status_since = now() - interval '1 hour', requeue_count = $2 WHERE id = $1`, run, tc.count)
			holds := f.ownOpenHolds(t, run)
			f.omit(t)
			r := f.run(t, run)
			if r.FailOrigin.Valid || r.FinishedAt.Valid {
				t.Fatalf("departure failed the run: fail_origin %v finished %v", r.FailOrigin, r.FinishedAt.Valid)
			}
			if tc.count == 0 {
				if r.Status != "queued" || r.RequeueCount != 1 || r.ClaimGeneration != g {
					t.Fatalf("within budget: status %q requeue_count %d gen %d, want queued/1/%d", r.Status, r.RequeueCount, r.ClaimGeneration, g)
				}
			} else if r.Status != "recovery_wait" {
				t.Fatalf("at the cap: status %q, want recovery_wait", r.Status)
			}
			if got := f.ownOpenHolds(t, run); got == 0 || got < holds {
				t.Fatalf("custody holds %d -> %d, want the open hold kept", holds, got)
			}
		})
	}
}

// TestRetainedHandoffReadoptionResidualsLiveDB covers residuals (a)-(d).
func TestRetainedHandoffReadoptionResidualsLiveDB(t *testing.T) {
	t.Run("a: heartbeat departure requeues and charges within budget", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run, _ := f.gatedPresented(t)
		claim := f.claimPayload(t, run)
		g := claim.ClaimGeneration
		f.listAt(t, run, g, "running")
		f.present(t, run, claim)
		holds := f.ownOpenHolds(t, run)
		f.omit(t) // the stopped flight leaves the registry
		r := f.noApprovalNoRunning(t, run, g, "departure")
		if r.Status != "queued" || r.RequeueCount != 1 || r.ClaimGeneration != g {
			t.Fatalf("after departure: status %q requeue_count %d gen %d, want queued/1/%d (charged within budget)", r.Status, r.RequeueCount, r.ClaimGeneration, g)
		}
		if got := f.ownOpenHolds(t, run); got != holds || got == 0 {
			t.Fatalf("custody holds %d -> %d, want the open hold kept", holds, got)
		}
	})
	t.Run("b: the within-budget reclaim at G+1 hands off again", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run, _ := f.gatedPresented(t)
		claim := f.claimPayload(t, run)
		g := claim.ClaimGeneration
		f.listAt(t, run, g, "running")
		f.present(t, run, claim)
		f.omit(t)
		next := f.claimPayload(t, run)
		if next.ClaimGeneration != g+1 || !next.ResumeGateRetainable || next.PlanApproved || next.ResumeGateRevision != 1 {
			t.Fatalf("reclaim = gen %d retainable %v approved %v rev %d, want %d/true/false/1", next.ClaimGeneration, next.ResumeGateRetainable, next.PlanApproved, next.ResumeGateRevision, g+1)
		}
		f.present(t, run, next)
		f.noApprovalNoRunning(t, run, g+1, "reclaim")
	})
	t.Run("c: at the cap the run parks in recovery_wait with the hold open", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run, _ := f.gatedPresented(t)
		claim := f.claimPayload(t, run)
		g := claim.ClaimGeneration
		f.listAt(t, run, g, "running")
		f.present(t, run, claim)
		f.env.exec(`UPDATE runs SET requeue_count = 3 WHERE id = $1`, run)
		f.omit(t)
		r := f.noApprovalNoRunning(t, run, g, "cap")
		if r.Status != "recovery_wait" || r.FailOrigin.Valid || r.FinishedAt.Valid {
			t.Fatalf("at the cap: status %q fail_origin %v finished %v, want recovery_wait and never failed", r.Status, r.FailOrigin, r.FinishedAt.Valid)
		}
		if f.ownOpenHolds(t, run) == 0 {
			t.Fatal("the custody hold did not stay open")
		}
	})
	// d1 is the #4891 residual, pre-existing and not caused by the handoff (the control below shows
	// an ordinary first-flight gate in the same state behaves identically): an over-budget gated run
	// whose flight departs is skipped by the missing-from-snapshot requeue/fail writers (both exclude
	// an over-budget row) and by the wall-park writers (RequestWallParks / ParkRunsAtWall require
	// status='running'), so it stays awaiting_approval. The owner accepted this as #4891; this test
	// pins the safety half: never failed, no applied approval, never running, hold kept open.
	t.Run("d1: an over-budget wall never fails the run without custody evidence (#4891 residual)", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run, _ := f.gatedPresented(t)
		claim := f.claimPayload(t, run)
		g := claim.ClaimGeneration
		f.listAt(t, run, g, "running")
		f.present(t, run, claim)
		f.env.exec(`UPDATE runs SET started_at = now() - interval '48 hours' WHERE id = $1`, run)
		f.omit(t)
		f.sweep(t)
		r := f.noApprovalNoRunning(t, run, g, "over-budget wall")
		if r.Status != "awaiting_approval" || r.ClaimGeneration != g || r.ClaimReleasedAt.Valid || r.FailOrigin.Valid || r.FinishedAt.Valid {
			t.Fatalf("over-budget wall: status %q gen %d released %v fail_origin %v finished %v, want awaiting_approval at %d, unreleased, never failed (#4891)",
				r.Status, r.ClaimGeneration, r.ClaimReleasedAt.Valid, r.FailOrigin, r.FinishedAt.Valid, g)
		}
		if f.ownOpenHolds(t, run) == 0 {
			t.Fatal("the custody hold did not stay open")
		}
	})
	t.Run("d1 control: an ordinary first-flight gate behaves the same (#4891)", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run := f.seedRun("running", 1)
		f.env.exec(`UPDATE runs SET worker_id = $2, plan_cross_check_gated = true, auto_approve = false, plan_source = 'agent',
		        session_id = 'sess-ra', started_at = now() - interval '1 minute', claimed_at = now() WHERE id = $1`, run, f.workerID)
		f.listAt(t, run, 1, "running")
		g, id := int64(1), uuid.New()
		plan, sess, caps, tools := gatePlanA, "sess-ra", []string{}, []string{}
		ms := []Milestone{{ID: "m1", Title: "First"}}
		res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, run, StateRequest{
			State: "awaiting_approval", ClaimGeneration: &g, PlanMd: &plan, SessionID: &sess, PresentationID: &id,
			Milestones: &ms, RequiredCapabilities: &caps, RequiredTools: &tools})
		if err != nil || !res.Applied {
			t.Fatalf("publish gate = %+v, %v", res, err)
		}
		f.env.exec(`UPDATE runs SET status_since = now() - interval '1 hour', started_at = now() - interval '48 hours' WHERE id = $1`, run)
		f.omit(t)
		f.sweep(t)
		if r := f.run(t, run); r.Status != "awaiting_approval" || r.FailOrigin.Valid || r.ClaimReleasedAt.Valid {
			t.Fatalf("ordinary gate, over budget, departed: status %q fail_origin %v released %v, want the same #4891 state as d1",
				r.Status, r.FailOrigin, r.ClaimReleasedAt.Valid)
		}
	})
	t.Run("d2: a stale worker never fails the run without custody evidence", func(t *testing.T) {
		f := newHandoffCNC(t, 3)
		run, _ := f.gatedPresented(t)
		claim := f.claimPayload(t, run)
		g := claim.ClaimGeneration
		f.listAt(t, run, g, "running")
		f.present(t, run, claim)
		f.env.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, f.workerID)
		if _, err := f.svc.Sweep(f.env.ctx); err != nil {
			t.Fatal(err)
		}
		r := f.noApprovalNoRunning(t, run, g, "stale worker")
		if r.Status != "queued" && r.Status != "recovery_wait" && r.Status != "paused" {
			t.Fatalf("stale worker: status %q, want queued or a park", r.Status)
		}
		if f.ownOpenHolds(t, run) == 0 {
			t.Fatal("the custody hold was released")
		}
	})
}
