package workersvc

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (f *gateFix) planningWallPark(t *testing.T, run store.Run) store.Run {
	t.Helper()
	deadline := RunDeadline(run.StartedAt, run.BudgetWallSeconds, run.BudgetPausedSeconds,
		run.Kind, run.Interactive, run.Status, f.svc.p.RunTimeout, run.BudgetExtensionSeconds, run.BudgetFinalizeSeconds)
	if deadline == nil {
		t.Fatal("wall-park setup: running report did not establish a deadline")
	}
	if !f.obWallParkAt(t, run.ID, run.ClaimGeneration, deadline.Add(time.Second)) {
		t.Fatal("wall-park setup: ReportWallPark refused the current worker after its deadline")
	}
	return f.planningWallRow(t, run.ID)
}

func (f *gateFix) planningWallRow(t *testing.T, id uuid.UUID) store.Run {
	t.Helper()
	run, err := f.svc.GetRun(f.ctx, f.userID, id)
	if err != nil {
		t.Fatalf("read planning wall row: %v", err)
	}
	return run
}

func (f *gateFix) extendPlanningWall(t *testing.T, run store.Run) {
	t.Helper()
	f.svc.SetHealthSettings(fakeHealthSettings{enabled: true, runExtensionCap: 3600})
	res, err := f.svc.SubmitInputWithOptions(f.ctx, f.userID, run.ID, "extend", "300", nil, SubmitInputOptions{})
	if err != nil || !res.Resumed {
		t.Fatalf("Extend: resumed=%t err=%v", res.Resumed, err)
	}
}

func (f *gateFix) claimPlanningWall(t *testing.T, id uuid.UUID, gen int64) *ClaimPayload {
	t.Helper()
	claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
	if err != nil || claim == nil {
		t.Fatalf("Claim generation %d: delivered=%t err=%v", gen, claim != nil, err)
	}
	if claim.RunID != id.String() || claim.ClaimGeneration != gen {
		t.Fatalf("Claim identity: run=%s generation=%d, want run=%s generation=%d", claim.RunID, claim.ClaimGeneration, id, gen)
	}
	return claim
}

func (f *gateFix) requeuePlanningWall(t *testing.T, id uuid.UUID) {
	t.Helper()
	ids, err := f.q.RequeueWorkerRuns(f.ctx, store.RequeueWorkerRunsParams{
		WorkerID: pgconv.UUID(f.wkr.ID), MaxRequeues: 5,
	})
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("restart requeue: ids=%v err=%v, want only %v", ids, err, id)
	}
}

func requirePlanningWallOffer(t *testing.T, step string, claim *ClaimPayload, session string, fresh bool) {
	t.Helper()
	var got string
	if claim.SessionID != nil {
		got = *claim.SessionID
	}
	if (claim.SessionID == nil) != (session == "") || got != session || claim.PlanningWallFresh != fresh {
		t.Fatalf("%s: claim generation %d has session=%q (present=%t) planning_wall_fresh=%t, want session=%q planning_wall_fresh=%t",
			step, claim.ClaimGeneration, got, claim.SessionID != nil, claim.PlanningWallFresh, session, fresh)
	}
}

func requirePlanningWallFixture(t *testing.T, claim *ClaimPayload) {
	t.Helper()
	raw, err := os.ReadFile("../../../fixtures/claims/planning-wall-fresh-claim.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]any
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	for name, want := range fixture {
		if name == "_comment" {
			continue
		}
		if got, present := wire[name]; !present || !reflect.DeepEqual(got, want) {
			t.Fatalf("fresh claim field %q: got %#v (present=%t), fixture wants %#v", name, got, present, want)
		}
	}
	if phase, present := wire["resume_phase"]; present {
		t.Fatalf("fresh planning claim includes resume_phase=%v, want absent", phase)
	}
}

// A mixed-version session writer can change the stored ID independently of the
// proof. Only a current generation's explicit session report can prove the pair.
func TestPlanningWallSessionProvenanceLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	initial := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, initial))
	queued := f.planningWallRow(t, id)
	if !queued.PlanningWallGeneration.Valid || queued.PlanningWallGeneration.Int64 != initial.ClaimGeneration {
		t.Fatalf("Extend marker=%v, want the parked generation %d", queued.PlanningWallGeneration, initial.ClaimGeneration)
	}

	const legacy = "planning-wall-X1"
	const replacement = "planning-wall-Y"
	f.exec(`UPDATE runs SET session_id = $2 WHERE id = $1`, id, legacy) // old API replica
	claim := f.claimPlanningWall(t, id, 2)
	t.Run("old_replica_overwrite_after_extend", func(t *testing.T) {
		requirePlanningWallOffer(t, "old replica overwrite after Extend", claim, "", true)
		requirePlanningWallFixture(t, claim)
	})

	row := f.obReport(t, id, StateRequest{State: "running", SessionID: ptr(legacy)})
	if !row.SessionID.Valid || row.SessionID.String != legacy || row.PlanningWallSessionProofGeneration.Valid || row.PlanningWallSessionProofID.Valid {
		t.Fatalf("generation-less running report: session=%v proof=(%v,%v), want stored X1 and NULL proof",
			row.SessionID, row.PlanningWallSessionProofGeneration, row.PlanningWallSessionProofID)
	}
	f.requeuePlanningWall(t, id)
	claim = f.claimPlanningWall(t, id, 3)
	t.Run("generationless_same_worker_report", func(t *testing.T) {
		requirePlanningWallOffer(t, "generation-less same-worker report", claim, "", true)
	})

	row = f.obReport(t, id, StateRequest{
		State: "running", SessionID: ptr("planning-wall-\x00Y"), ClaimGeneration: &claim.ClaimGeneration,
	})
	if !row.SessionID.Valid || row.SessionID.String != replacement ||
		!row.PlanningWallSessionProofGeneration.Valid || row.PlanningWallSessionProofGeneration.Int64 != claim.ClaimGeneration ||
		!row.PlanningWallSessionProofID.Valid || row.PlanningWallSessionProofID.String != replacement {
		t.Fatalf("current running report: session=%v proof=(%v,%v), want sanitized Y at generation %d",
			row.SessionID, row.PlanningWallSessionProofGeneration, row.PlanningWallSessionProofID, claim.ClaimGeneration)
	}
	f.requeuePlanningWall(t, id)
	requirePlanningWallOffer(t, "proven replacement", f.claimPlanningWall(t, id, 4), replacement, false)

	f.exec(`UPDATE runs SET session_id = $2 WHERE id = $1`, id, legacy) // old API replica
	f.requeuePlanningWall(t, id)
	claim = f.claimPlanningWall(t, id, 5)
	t.Run("overwrite_after_newer_proof", func(t *testing.T) {
		requirePlanningWallOffer(t, "X1 cannot borrow Y's proof", claim, "", true)
	})
}

func TestPlanningWallUnmarkedClaimLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	f.requeuePlanningWall(t, id)
	requirePlanningWallOffer(t, "unmarked restart", f.claimPlanningWall(t, id, 2), "sess-gate1795", false)
}

func TestPlanningWallApprovedBeforeResumeLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	req := gateReq(i64(1), uid())
	f.mustPublish(id, req, 1)
	f.obApprove(t, id, 1, 1)
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, running))

	claim := f.claimPlanningWall(t, id, 2)
	requirePlanningWallOffer(t, "approval applied before Extend", claim, *req.SessionID, false)
	if !claim.PlanApproved || claim.ResumePhase != "implementing" {
		t.Fatalf("approved wall resume: plan_approved=%t resume_phase=%q, want true and implementing", claim.PlanApproved, claim.ResumePhase)
	}
}

func TestPlanningWallSpendLimitFirstSaveLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, running))
	claim := f.claimPlanningWall(t, id, 2)
	requirePlanningWallOffer(t, "before spend-limit park", claim, "", true)
	f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: &claim.ClaimGeneration})

	const session = "planning-wall-spend-limit"
	parked := f.obReport(t, id, StateRequest{
		State: "recovery_wait", ClaimGeneration: &claim.ClaimGeneration,
		SessionID: ptr(session), RecoveryCause: ptr(recoveryCauseAnthropicSpendLimit),
	})
	if parked.Status != "recovery_wait" || parked.RecoveryWaitCause.String != recoveryCauseAnthropicSpendLimit {
		t.Fatalf("first-save spend-limit report: status=%q cause=%q", parked.Status, parked.RecoveryWaitCause.String)
	}
	_, err := f.q.ResumeAnthropicSpendLimitHold(f.ctx, store.ResumeAnthropicSpendLimitHoldParams{
		ID: id, UserID: f.userID, GlobalTimeoutSeconds: 7200,
	})
	if err != nil {
		t.Fatalf("resume spend-limit park: %v", err)
	}
	requirePlanningWallOffer(t, "session first saved on spend-limit park", f.claimPlanningWall(t, id, 3), session, false)
}

func TestPlanningWallRetainEchoLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.RetainedGateHandoffV1, capability.PlanningWallFreshV1)
	f.liveWorker()
	id := f.newRun("issue")
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, running))
	claim := f.claimPlanningWall(t, id, 2)
	req := gateReq(&claim.ClaimGeneration, uid())
	oldSession := req.SessionID
	req.SessionID = nil
	f.mustPublish(id, req, 1)
	f.requeuePlanningWall(t, id)

	claim = f.claimPlanningWall(t, id, 3)
	requirePlanningWallOffer(t, "published gate with withheld transcript", claim, "", true)
	if claim.ResumePhase != "awaiting_approval" || claim.ResumeGateRetainable {
		t.Fatalf("withheld gate: resume_phase=%q resume_gate_retainable=%t, want awaiting_approval and false",
			claim.ResumePhase, claim.ResumeGateRetainable)
	}

	// Simulate a delayed retained-handoff sender that still knows the withheld ID.
	staleClaim := *claim
	staleClaim.SessionID = oldSession
	result, err := f.sendReport(id, f.handoff(&staleClaim))
	if !errors.Is(err, ErrRetainedHandoffRefused) || result.Applied {
		t.Fatalf("locked retained-handoff check: applied=%t err=%v, want retained handoff refused", result.Applied, err)
	}

	req.ClaimGeneration = &claim.ClaimGeneration
	req.SessionID = oldSession
	// A legacy replica overwrites A with B. The re-presentation still echoes A.
	f.overwritePlanningWallSession(t, id, *oldSession)
	f.mustPublish(id, req, 1)
	echo := f.planningWallRow(t, id)
	f.requeuePlanningWall(t, id)
	claim = f.claimPlanningWall(t, id, 4)
	t.Run("ordinary_same_presentation_echo", func(t *testing.T) {
		requirePlanningWallOffer(t, "ordinary same-presentation echo", claim, "", true)
		requireNoPlanningWallSessionProof(t, echo)
	})

	t.Run("new_plan_publication", func(t *testing.T) {
		const session = "planning-wall-new-gate"
		fresh := gateReq(&claim.ClaimGeneration, uid())
		fresh.PlanMd = ptr("# A new plan")
		fresh.SessionID = ptr(session)
		_, applied, rev, err := f.svc.SetStateReport(f.ctx, f.wkr, id, fresh)
		if err != nil || !applied || rev != 2 {
			t.Fatalf("new publication: applied=%t revision=%d err=%v, want applied at revision 2", applied, rev, err)
		}
		requirePlanningWallSessionProof(t, f.planningWallRow(t, id), session, claim.ClaimGeneration)
		f.requeuePlanningWall(t, id)
		requirePlanningWallOffer(t, "new plan publication", f.claimPlanningWall(t, id, 5), session, false)
	})
}

func TestPlanningWallAdoptEchoLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, running))

	claim := f.claimPlanningWall(t, id, 2)
	requirePlanningWallOffer(t, "before the legacy publication", claim, "", true)
	legacy := gateReq(nil, nil)
	legacy.SessionID = nil
	f.mustPublish(id, legacy, 1)
	f.requeuePlanningWall(t, id)

	claim = f.claimPlanningWall(t, id, 3)
	requirePlanningWallOffer(t, "before adoption", claim, "", true)
	gate := f.row(id)
	if gate.revision != 1 || gate.presentation != nil || len(f.presentations(id)) != 0 {
		t.Fatalf("adoption premise: revision=%d presentation=%v, want an id-less gate at revision 1", gate.revision, gate.presentation)
	}
	adopt := gateReq(&claim.ClaimGeneration, uid())
	adopt.AdoptGateRevision = i64(1)
	f.overwritePlanningWallSession(t, id, *adopt.SessionID)
	f.mustPublish(id, adopt, 1)
	if got := f.presentations(id); len(got) != 1 || got[*adopt.PresentationID] != 1 {
		t.Fatalf("adoption ledger = %v, want the new presentation ID at revision 1", got)
	}
	echo := f.planningWallRow(t, id)
	f.requeuePlanningWall(t, id)
	requirePlanningWallOffer(t, "existing-gate adoption echo", f.claimPlanningWall(t, id, 4), "", true)
	requireNoPlanningWallSessionProof(t, echo)
}

func (f *gateFix) overwritePlanningWallSession(t *testing.T, id uuid.UUID, original string) {
	t.Helper()
	const replacement = "planning-wall-legacy-overwrite"
	before := f.planningWallRow(t, id)
	if before.SessionID.String != original || !before.SessionID.Valid {
		t.Fatalf("legacy overwrite premise: session=%v, want original %q", before.SessionID, original)
	}
	f.exec(`UPDATE runs SET session_id = $2 WHERE id = $1`, id, replacement)
	after := f.planningWallRow(t, id)
	if !after.SessionID.Valid || after.SessionID.String != replacement {
		t.Fatalf("legacy overwrite: session=%v, want %q", after.SessionID, replacement)
	}
	requireNoPlanningWallSessionProof(t, after)
}

func requireNoPlanningWallSessionProof(t *testing.T, run store.Run) {
	t.Helper()
	if run.PlanningWallSessionProofGeneration.Valid || run.PlanningWallSessionProofID.Valid {
		t.Fatalf("unexpected session proof: generation=%v session=%v", run.PlanningWallSessionProofGeneration, run.PlanningWallSessionProofID)
	}
}

func requirePlanningWallSessionProof(t *testing.T, run store.Run, session string, generation int64) {
	t.Helper()
	if !run.SessionID.Valid || run.SessionID.String != session ||
		!run.PlanningWallSessionProofGeneration.Valid || run.PlanningWallSessionProofGeneration.Int64 != generation ||
		!run.PlanningWallSessionProofID.Valid || run.PlanningWallSessionProofID.String != session {
		t.Fatalf("stored session=%v proof=(%v,%v), want session %q proven at generation %d",
			run.SessionID, run.PlanningWallSessionProofGeneration, run.PlanningWallSessionProofID, session, generation)
	}
}

func TestPlanningWallBareResumeInvalidatesProofLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	f.extendPlanningWall(t, f.planningWallPark(t, running))
	claim := f.claimPlanningWall(t, id, 2)

	const session = "planning-wall-proven-before-second-park"
	running = f.obReport(t, id, StateRequest{
		State: "running", SessionID: ptr(session), ClaimGeneration: &claim.ClaimGeneration,
	})
	parked := f.planningWallPark(t, running)
	// The report used a clock past the deadline. The resume statement still sees
	// remaining budget in the real database clock, so bare Resume is eligible.
	if _, err := f.q.ResumePausedRun(f.ctx, store.ResumePausedRunParams{
		ID: id, UserID: f.userID, GlobalTimeoutSeconds: 7200,
	}); err != nil {
		t.Fatalf("bare Resume of second wall park: %v", err)
	}
	queued := f.planningWallRow(t, id)
	if !queued.PlanningWallGeneration.Valid || queued.PlanningWallGeneration.Int64 != parked.ClaimGeneration ||
		!queued.PlanningWallSessionProofGeneration.Valid || queued.PlanningWallSessionProofGeneration.Int64 != parked.ClaimGeneration {
		t.Fatalf("second resume: marker=%v proof=%v, want both at parked generation %d",
			queued.PlanningWallGeneration, queued.PlanningWallSessionProofGeneration, parked.ClaimGeneration)
	}
	requirePlanningWallOffer(t, "second wall resume with same previously proven ID", f.claimPlanningWall(t, id, 3), "", true)
}

func newPlanningWallFenceFixture(t *testing.T, approved bool) (*gateFix, store.Run) {
	t.Helper()
	f := newGateFix(t, 3)
	f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1, capability.PlanningWallFreshV1)
	f.liveWorker()
	id := f.newRun("issue")
	if approved {
		f.mustPublish(id, gateReq(i64(1), uid()), 1)
		f.obApprove(t, id, 1, 1)
	}
	claimContext, err := f.q.GetRunClaimContext(f.ctx, id)
	if err != nil || claimContext.HumanPlanApproved != approved {
		t.Fatalf("wall-park premise: applied plan approval=%t err=%v, want %t", claimContext.HumanPlanApproved, err, approved)
	}
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	parked := f.planningWallPark(t, running)
	f.requirePlanningWallFenceRow(t, parked, "paused", 1, 0)
	return f, parked
}

// A worker-originated park keeps ownership and the unreleased generation. Extend
// clears the hold and queues that same flight, with a marker for planning only.
func (f *gateFix) requirePlanningWallFenceRow(t *testing.T, run store.Run, status string, generation, marker int64) {
	t.Helper()
	if run.Status != status || run.Harness != "claude" || run.ClaimGeneration != generation ||
		run.WorkerID != pgconv.UUID(f.wkr.ID) || run.ClaimReleasedAt.Valid {
		t.Fatalf("fence premise: status=%q harness=%q gen=%d worker=%v released=%v, want %s/claude/%d owned by %s with unreleased claim",
			run.Status, run.Harness, run.ClaimGeneration, run.WorkerID, run.ClaimReleasedAt, status, generation, f.wkr.ID)
	}
	if status == "paused" && (!run.HoldReason.Valid || run.HoldReason.String != "budget_exhausted") ||
		status == "queued" && run.HoldReason.Valid {
		t.Fatalf("fence premise: status=%q hold_reason=%v", status, run.HoldReason)
	}
	if status != "paused" && (run.PlanningWallGeneration.Valid != (marker != 0) || run.PlanningWallGeneration.Int64 != marker) {
		t.Fatalf("fence premise: planning_wall_generation=%v, want %d (0 means NULL)", run.PlanningWallGeneration, marker)
	}
}

func (f *gateFix) requirePlanningWallRowUnchanged(t *testing.T, before store.Run) {
	t.Helper()
	after := f.planningWallRow(t, before.ID)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("run row changed: status %q -> %q, session %v -> %v, updated_at %v -> %v, gate revision %d -> %d, refusals (%d,%v) -> (%d,%v)",
			before.Status, after.Status, before.SessionID, after.SessionID, before.UpdatedAt, after.UpdatedAt,
			before.GateRevision, after.GateRevision, before.GateRefusalCount, before.GateRefusalGeneration,
			after.GateRefusalCount, after.GateRefusalGeneration)
	}
}

func (f *gateFix) refusePlanningWallReport(t *testing.T, before store.Run, req StateRequest) {
	t.Helper()
	run, applied, err := f.svc.SetState(f.ctx, f.wkr, before.ID, req)
	if applied || (err != nil && !errors.Is(err, ErrStaleClaim)) || (err == nil && run.Status != before.Status) {
		t.Errorf("SetState(%s): status=%q applied=%t err=%v, want refusal on %s", req.State, run.Status, applied, err, before.Status)
	}
	f.requirePlanningWallRowUnchanged(t, before)
}

func TestPlanningWallLateReportsLiveDB(t *testing.T) {
	requests := []StateRequest{
		// A lost-ACK retry can omit require_running while still carrying the old generation.
		{State: "awaiting_input", OpenQuestionID: ptr("late-question"), SessionID: ptr("late-input-session")},
		gateReq(nil, uid()),
	}
	for _, report := range requests {
		t.Run(report.State+"_before_extend", func(t *testing.T) {
			req := report
			f, parked := newPlanningWallFenceFixture(t, false)
			req.ClaimGeneration = &parked.ClaimGeneration
			f.refusePlanningWallReport(t, parked, req)
		})
		t.Run(report.State+"_after_extend", func(t *testing.T) {
			req := report
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			queued := f.planningWallRow(t, parked.ID)
			f.requirePlanningWallFenceRow(t, queued, "queued", 1, 1)
			req.ClaimGeneration = &parked.ClaimGeneration
			f.refusePlanningWallReport(t, queued, req)
		})
		t.Run(report.State+"_newer_claim", func(t *testing.T) {
			req := report
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			claim := f.claimPlanningWall(t, parked.ID, 2)
			requirePlanningWallOffer(t, "newer claim before its report", claim, "", true)
			const session = "planning-wall-current-report"
			req.ClaimGeneration = &claim.ClaimGeneration
			req.SessionID = ptr(session)
			reported := f.obReport(t, parked.ID, req)
			if reported.Status != req.State {
				t.Fatalf("current report: status=%q, want %q", reported.Status, req.State)
			}
			requirePlanningWallSessionProof(t, f.planningWallRow(t, parked.ID), session, claim.ClaimGeneration)
		})
	}
}

func TestPlanningWallHistoricalReportLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.liveWorker()
	id := f.newRun("issue")
	historical := gateReq(i64(1), uid())
	current := gateReq(i64(1), uid())
	f.mustPublish(id, historical, 1)
	f.mustPublish(id, current, 2)
	f.requeuePlanningWall(t, id)

	claim := f.claimPlanningWall(t, id, 2)
	if claim.PlanApproved {
		t.Fatal("historical report premise: a plan was approved before the planning wall park")
	}
	running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: &claim.ClaimGeneration})
	parked := f.planningWallPark(t, running)
	f.requirePlanningWallFenceRow(t, parked, "paused", 2, 0)
	f.extendPlanningWall(t, parked)
	queued := f.planningWallRow(t, id)
	f.requirePlanningWallFenceRow(t, queued, "queued", 2, 2)
	ledger := f.presentations(id)
	if queued.GateRevision != 2 || queued.GatePresentationID != pgconv.UUID(*current.PresentationID) ||
		len(ledger) != 2 || ledger[*historical.PresentationID] != 1 || ledger[*current.PresentationID] != 2 ||
		queued.GateRefusalCount != 0 || queued.GateRefusalGeneration.Valid {
		t.Fatalf("historical report premise: current gate=(%v,%d) history=%v refusals=(%d,%v)",
			queued.GatePresentationID, queued.GateRevision, ledger, queued.GateRefusalCount, queued.GateRefusalGeneration)
	}

	// The presentation really is historical, but the wall fence must win before
	// classification can charge this generation a refusal.
	historical.ClaimGeneration = &claim.ClaimGeneration
	f.refusePlanningWallReport(t, queued, historical)
}

func TestPlanningWallDirectLateReportsLiveDB(t *testing.T) {
	const session = "planning-wall-direct-report"
	for _, tc := range []struct {
		name, status string
		write        func(*gateFix, store.Run) (int64, error)
	}{
		{"SetRunAwaitingInput", "awaiting_input", func(f *gateFix, r store.Run) (int64, error) {
			return f.q.SetRunAwaitingInput(f.ctx, store.SetRunAwaitingInputParams{
				ID: r.ID, WorkerID: pgconv.UUID(f.wkr.ID), OpenQuestionID: pgconv.TextOrNull("direct-late-question"),
				SessionID: pgconv.TextOrNull(session), SessionReportGeneration: pgconv.Int8Ptr(&r.ClaimGeneration),
			})
		}},
		{"SetRunAwaitingApproval", "awaiting_approval", func(f *gateFix, r store.Run) (int64, error) {
			gen := pgconv.Int8Ptr(&r.ClaimGeneration)
			return f.q.SetRunAwaitingApproval(f.ctx, store.SetRunAwaitingApprovalParams{
				ID: r.ID, WorkerID: pgconv.UUID(f.wkr.ID), PlanMd: pgconv.TextOrNull("# Direct report"),
				ClaimGeneration: gen, SessionID: pgconv.TextOrNull(session), SessionReportGeneration: gen,
			})
		}},
		// Issue #5233: the follow-up park writer carries the same queued-marker fence.
		{"SetRunAwaitingFollowup", "awaiting_followup", func(f *gateFix, r store.Run) (int64, error) {
			return f.q.SetRunAwaitingFollowup(f.ctx, store.SetRunAwaitingFollowupParams{
				ID: r.ID, WorkerID: pgconv.UUID(f.wkr.ID),
				SessionID: pgconv.TextOrNull(session), SessionReportGeneration: pgconv.Int8Ptr(&r.ClaimGeneration),
			})
		}},
	} {
		t.Run(tc.name+"_after_extend", func(t *testing.T) {
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			queued := f.planningWallRow(t, parked.ID)
			f.requirePlanningWallFenceRow(t, queued, "queued", 1, 1)
			if n, err := tc.write(f, queued); err != nil || n != 0 {
				t.Errorf("%s on the old flight: rows=%d err=%v, want 0 rows", tc.name, n, err)
			}
			f.requirePlanningWallRowUnchanged(t, queued)
		})
		t.Run(tc.name+"_newer_claim", func(t *testing.T) {
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			f.claimPlanningWall(t, parked.ID, 2)
			claimed := f.planningWallRow(t, parked.ID)
			f.requirePlanningWallFenceRow(t, claimed, "claimed", 2, 1)
			if n, err := tc.write(f, claimed); err != nil || n != 1 {
				t.Fatalf("%s on the new flight: rows=%d err=%v, want 1 row", tc.name, n, err)
			}
			after := f.planningWallRow(t, parked.ID)
			if after.Status != tc.status {
				t.Fatalf("%s after the new claim: status=%q, want %q", tc.name, after.Status, tc.status)
			}
			requirePlanningWallSessionProof(t, after, session, claimed.ClaimGeneration)
		})
	}
}

func TestPlanningWallReadoptLiveDB(t *testing.T) {
	for _, path := range []struct {
		name    string
		readopt func(*gateFix, *testing.T, store.Run, bool)
	}{
		{"Heartbeat", func(f *gateFix, t *testing.T, r store.Run, _ bool) {
			f.planningWallHeartbeat(t, r)
		}},
		{"FrozenReadoptRunsFromSnapshot", func(f *gateFix, t *testing.T, r store.Run, want bool) {
			f.planningWallDirectReadopt(t, r, true, want)
		}},
		{"ReadoptRunsFromSnapshot", func(f *gateFix, t *testing.T, r store.Run, want bool) {
			f.planningWallDirectReadopt(t, r, false, want)
		}},
	} {
		t.Run(path.name+"_after_extend", func(t *testing.T) {
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			queued := f.planningWallRow(t, parked.ID)
			f.requirePlanningWallFenceRow(t, queued, "queued", 1, 1)
			path.readopt(f, t, queued, false)
			f.requirePlanningWallRowUnchanged(t, queued)
		})
		t.Run(path.name+"_newer_claim", func(t *testing.T) {
			f, parked := newPlanningWallFenceFixture(t, false)
			f.extendPlanningWall(t, parked)
			claim := f.claimPlanningWall(t, parked.ID, 2)
			f.obReport(t, parked.ID, StateRequest{State: "running", ClaimGeneration: &claim.ClaimGeneration})
			f.requeuePlanningWall(t, parked.ID)
			queued := f.planningWallRow(t, parked.ID)
			f.requirePlanningWallFenceRow(t, queued, "queued", 2, 1)
			path.readopt(f, t, queued, true)
			f.requirePlanningWallFenceRow(t, f.planningWallRow(t, parked.ID), "running", 2, 1)
		})
	}
}

func (f *gateFix) planningWallHeartbeat(t *testing.T, run store.Run) {
	t.Helper()
	const epoch = int64(1)
	nonce := uuid.NewString()
	f.exec(`UPDATE workers SET snapshot_register_nonce = $2, snapshot_epoch = 0 WHERE id = $1`, f.wkr.ID, nonce)
	if _, err := f.svc.Heartbeat(f.ctx, f.wkr, nil, nil, &ActiveSnapshot{
		SnapshotEpoch: epoch, RegisterNonce: nonce,
		Active: []ActiveRunEntry{entry(run.ID, run.ClaimGeneration, "running", false)},
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	worker, err := f.q.GetWorkerByID(f.ctx, f.wkr.ID)
	if err != nil || worker.SnapshotEpoch != epoch {
		t.Fatalf("persisted heartbeat: epoch=%d err=%v, want accepted epoch %d", worker.SnapshotEpoch, err, epoch)
	}
	f.requirePlanningWallListing(t, run, epoch)
}

func (f *gateFix) requirePlanningWallListing(t *testing.T, run store.Run, epoch int64) {
	t.Helper()
	var gotGen, gotEpoch int64
	var phase string
	var pending bool
	err := f.pool.QueryRow(f.ctx, `SELECT claim_generation, snapshot_epoch, phase, terminal_pending
		FROM worker_active_runs WHERE worker_id = $1 AND run_id = $2`, f.wkr.ID, run.ID).
		Scan(&gotGen, &gotEpoch, &phase, &pending)
	if err != nil || gotGen != run.ClaimGeneration || gotEpoch != epoch || phase != "running" || pending {
		t.Fatalf("readopt listing: gen=%d epoch=%d phase=%q pending=%t err=%v, want live running/%d at epoch %d",
			gotGen, gotEpoch, phase, pending, err, run.ClaimGeneration, epoch)
	}
}

func (f *gateFix) planningWallDirectReadopt(t *testing.T, run store.Run, frozen, wantReadopt bool) {
	t.Helper()
	// Seed the live listing without Heartbeat, which would try to readopt it first.
	f.exec(`INSERT INTO worker_active_runs (worker_id, run_id, claim_generation, phase, terminal_pending, snapshot_epoch, reported_at)
		VALUES ($1, $2, $3, 'running', false, 1, now())`, f.wkr.ID, run.ID, run.ClaimGeneration)
	f.requirePlanningWallListing(t, run, 1)

	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	q := store.New(tx)
	if err := optInRunFences(f.ctx, q, f.wkr.ID, false); err != nil {
		t.Fatal(err)
	}
	wantRows := 0
	if wantReadopt {
		wantRows = 1
	}
	if frozen {
		locks, err := captureWorkerRecoveryLocks(f.ctx, q, f.wkr.ID, []validatedEntry{{runID: run.ID}})
		if err != nil {
			t.Fatal(err)
		}
		ledger, parents, err := locks.parameters()
		if err != nil {
			t.Fatal(err)
		}
		var targets []store.LockWorkerRecoveryParentsRow
		if err := json.Unmarshal(ledger, &targets); err != nil {
			t.Fatal(err)
		}
		if len(parents) != 1 || parents[0] != run.ID || len(targets) != 1 ||
			targets[0].ID != run.ID || targets[0].ClaimGeneration != run.ClaimGeneration {
			t.Fatalf("readopt lock premise: targets=%s parents=%v, want %s at generation %d", ledger, parents, run.ID, run.ClaimGeneration)
		}
		rows, err := q.FrozenReadoptRunsFromSnapshot(f.ctx, store.FrozenReadoptRunsFromSnapshotParams{
			WorkerID: f.wkr.ID, FrozenTargets: ledger, LockedParentIds: parents,
		})
		if err != nil || len(rows) != wantRows {
			t.Errorf("FrozenReadoptRunsFromSnapshot: rows=%v err=%v, want %d rows", rows, err, wantRows)
		}
	} else {
		rows, err := q.ReadoptRunsFromSnapshot(f.ctx, f.wkr.ID)
		if err != nil || len(rows) != wantRows {
			t.Errorf("ReadoptRunsFromSnapshot: rows=%v err=%v, want %d rows", rows, err, wantRows)
		}
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPlanningWallServerParkLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unanswered bool
		wantPhase  string
	}{
		{name: "stale_worker"},
		{name: "unanswered_request", unanswered: true, wantPhase: "awaiting_approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFix(t, 3)
			caps := []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1, capability.PlanningWallFreshV1}
			worker, oldNonce, err := f.svc.Register(f.ctx, f.wkr, "", "", nil, []string{capability.Docker}, caps, nil)
			if err != nil || oldNonce == "" {
				t.Fatalf("register old worker: nonce set=%t err=%v", oldNonce != "", err)
			}
			f.wkr = worker
			id := f.newRun("issue")
			gen := int64(1)
			if tc.unanswered {
				f.mustPublish(id, gateReq(i64(gen), uid()), 1)
				f.requeuePlanningWall(t, id)
				gen = f.claimPlanningWall(t, id, gen+1).ClaimGeneration
			}
			f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(gen)})
			f.exec(`UPDATE runs SET started_at = now() - interval '2 hours', budget_wall_seconds = 60 WHERE id = $1`, id)

			now := time.Now().UTC()
			cutoff := pgconv.Time(now.Add(-45 * time.Second))
			if tc.unanswered {
				f.liveWorker()
				requests, err := f.q.RequestWallParks(f.ctx, store.RequestWallParksParams{
					Now: pgconv.Time(now), GlobalTimeoutSeconds: 7200, WorkerStaleCutoff: cutoff,
				})
				if err != nil || !slices.ContainsFunc(requests, func(r store.RequestWallParksRow) bool { return r.ID == id }) {
					t.Fatalf("RequestWallParks: target %s missing from %v, err=%v", id, requests, err)
				}
				// The grace check uses database time. Age the unanswered request in place.
				f.exec(`UPDATE runs SET pause_requested_at = now() - interval '20 minutes' WHERE id = $1`, id)
			} else {
				f.exec(`UPDATE workers SET last_heartbeat_at = now() - interval '1 hour' WHERE id = $1`, worker.ID)
			}
			parked, err := f.q.ParkRunsAtWall(f.ctx, store.ParkRunsAtWallParams{
				Now: pgconv.Time(now), GlobalTimeoutSeconds: 7200, WorkerStaleCutoff: cutoff, GraceSeconds: 600,
			})
			if err != nil || !slices.ContainsFunc(parked, func(r store.ParkRunsAtWallRow) bool { return r.ID == id }) {
				t.Fatalf("ParkRunsAtWall: target %s missing from %v, err=%v", id, parked, err)
			}
			before := f.planningWallRow(t, id)
			if before.Status != "paused" || before.HoldReason.String != "budget_exhausted" ||
				!before.ClaimReleasedAt.Valid || before.ClaimGeneration != gen ||
				before.WorkerID != pgconv.UUID(worker.ID) || before.ReleasedWorkerID != before.WorkerID ||
				before.ReleasedWorkerNonce != pgconv.TextOrNull(oldNonce) ||
				before.SessionID != pgconv.TextOrNull("sess-gate1795") {
				t.Fatalf("server wall park: status=%q reason=%v gen=%d released=%v worker=%v released_pair=(%v,%v) session=%v",
					before.Status, before.HoldReason, before.ClaimGeneration, before.ClaimReleasedAt, before.WorkerID,
					before.ReleasedWorkerID, before.ReleasedWorkerNonce, before.SessionID)
			}
			reports := []StateRequest{
				{State: "awaiting_input", ClaimGeneration: i64(gen), OpenQuestionID: ptr("late-question"), SessionID: ptr("late-input-session")},
				gateReq(i64(gen), uid()),
			}
			checkReports := func(row store.Run, wantErr error) {
				t.Helper()
				for _, req := range reports {
					_, applied, rev, err := f.svc.SetStateReport(f.ctx, worker, id, req)
					if applied || rev != 0 || !errors.Is(err, wantErr) {
						t.Errorf("%s %s report: applied=%t revision=%d err=%v, want refusal with %v",
							row.Status, req.State, applied, rev, err, wantErr)
					}
					f.requirePlanningWallRowUnchanged(t, row)
				}
			}
			checkReports(before, ErrStaleClaim)

			f.extendPlanningWall(t, before)
			queued := f.planningWallRow(t, id)
			if queued.Status != "queued" || queued.WorkerID.Valid || queued.HoldReason.Valid || queued.ClaimGeneration != gen ||
				queued.ReleasedWorkerID != before.ReleasedWorkerID || queued.ReleasedWorkerNonce != before.ReleasedWorkerNonce ||
				queued.SessionID != before.SessionID || !queued.PlanningWallGeneration.Valid || queued.PlanningWallGeneration.Int64 != gen {
				t.Fatalf("server wall resume: status=%q worker=%v reason=%v gen=%d marker=%v released_pair=(%v,%v) session=%v",
					queued.Status, queued.WorkerID, queued.HoldReason, queued.ClaimGeneration, queued.PlanningWallGeneration,
					queued.ReleasedWorkerID, queued.ReleasedWorkerNonce, queued.SessionID)
			}
			checkReports(queued, ErrRunNotOwned)

			worker, newNonce, err := f.svc.Register(f.ctx, worker, "", "", nil, []string{capability.Docker}, caps, nil)
			if err != nil || newNonce == "" || newNonce == oldNonce {
				t.Fatalf("re-register worker: nonce set=%t rotated=%t err=%v", newNonce != "", newNonce != oldNonce, err)
			}
			f.wkr = worker
			claim := f.claimPlanningWall(t, id, gen+1)
			requirePlanningWallOffer(t, "server wall resume on a new registration", claim, "", true)
			if claim.ResumePhase != tc.wantPhase || claim.PlanApproved {
				t.Fatalf("server wall resume: phase=%q approved=%t, want %q and false", claim.ResumePhase, claim.PlanApproved, tc.wantPhase)
			}
			claimed := f.planningWallRow(t, id)
			if claimed.WorkerID != pgconv.UUID(worker.ID) || claimed.ClaimReleasedAt.Valid ||
				claimed.ReleasedWorkerID.Valid || claimed.ReleasedWorkerNonce.Valid {
				t.Fatalf("new registration's claim: worker=%v released=%v released_pair=(%v,%v)",
					claimed.WorkerID, claimed.ClaimReleasedAt, claimed.ReleasedWorkerID, claimed.ReleasedWorkerNonce)
			}
		})
	}
}

var planningWallResumePaths = []struct {
	name string
	run  func(*gateFix, *testing.T, store.Run)
}{
	{name: "extend", run: (*gateFix).extendPlanningWall},
	{name: "bare_resume", run: (*gateFix).resumePlanningWall},
}

func TestPlanningWallApprovalPredicateLiveDB(t *testing.T) {
	for _, resume := range planningWallResumePaths {
		t.Run(resume.name, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				auto         bool
				plan         string
				source       string
				humanBound   bool
				changedPlan  bool
				wantMarker   bool
				wantApproved bool
				wantPhase    string
			}{
				{name: "auto_approve_without_plan", auto: true, wantMarker: true, wantApproved: true},
				{name: "auto_approved_plan", auto: true, plan: gatePlanA, wantApproved: true, wantPhase: "implementing"},
				{name: "auto_approved_bom_is_nonblank", auto: true, plan: "\uFEFF", wantApproved: true, wantPhase: "implementing"},
				{name: "auto_approved_nel_is_blank", auto: true, plan: "\u0085", wantMarker: true, wantApproved: true},
				{name: "seeded_plan", plan: gatePlanA, source: "seeded", wantApproved: true, wantPhase: "implementing"},
				{name: "human_bound_cross_check_approval", plan: gatePlanA, humanBound: true, wantApproved: true, wantPhase: "implementing"},
				{name: "cross_check_approval_of_different_plan", plan: gatePlanA, humanBound: true, changedPlan: true, wantMarker: true, wantPhase: "awaiting_approval"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := newGateFix(t, 3)
					f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1, capability.CrossCheckV1, capability.CrossCheckGatedV1, capability.PlanningWallFreshV1)
					f.liveWorker()
					id := f.newRun("issue")
					req := StateRequest{State: "running", ClaimGeneration: i64(1)}
					switch {
					case tc.humanBound:
						f.exec(`UPDATE runs SET plan_cross_check_gated = true WHERE id = $1`, id)
						f.mustPublish(id, gateReq(i64(1), uid()), 1)
						f.obApprove(t, id, 1, 1)
						f.assertVerdicts(t, id, "approve_plan=bound(1)")
					case tc.source == "seeded":
						f.exec(`UPDATE runs SET plan_source = 'seeded', plan_md = $2 WHERE id = $1`, id, tc.plan)
					case tc.plan == "\u0085":
						// A current running report rejects an all-blank plan. Seed a legacy
						// persisted value so both resume statements must classify the rune.
						f.exec(`UPDATE runs SET auto_approve = true, plan_md = $2 WHERE id = $1`, id, tc.plan)
					case tc.auto:
						f.exec(`UPDATE runs SET auto_approve = true WHERE id = $1`, id)
						if tc.plan != "" {
							req.PlanMd = ptr(tc.plan)
						}
					}
					running := f.obReport(t, id, req)
					if running.PlanMd.Valid != (tc.plan != "") || running.PlanMd.String != tc.plan || running.AutoApprove != tc.auto {
						t.Fatalf("plan premise: plan=%q (present=%t) auto_approve=%t, want plan=%q auto_approve=%t",
							running.PlanMd.String, running.PlanMd.Valid, running.AutoApprove, tc.plan, tc.auto)
					}
					rc, err := f.q.GetRunClaimContext(f.ctx, id)
					if err != nil || rc.HumanPlanApproved != tc.humanBound {
						t.Fatalf("claim context: applied human approval=%t err=%v, want %t", rc.HumanPlanApproved, err, tc.humanBound)
					}
					parked := f.planningWallPark(t, running)
					if tc.changedPlan {
						// Model an old writer changing plan_md after the bound approval.
						// Both resume statements must reject the surviving approval of Plan A.
						f.exec(`UPDATE runs SET plan_md = '# Different plan' WHERE id = $1`, id)
						rc, err := f.q.GetRunClaimContext(f.ctx, id)
						if err != nil || rc.HumanPlanApproved {
							t.Fatalf("changed plan: applied human approval=%t err=%v, want false", rc.HumanPlanApproved, err)
						}
					}
					resume.run(f, t, parked)
					session, marker := "sess-gate1795", int64(0)
					if tc.wantMarker {
						session, marker = "", running.ClaimGeneration
					}
					f.requirePlanningWallFenceRow(t, f.planningWallRow(t, id), "queued", 1, marker)
					claim := f.claimPlanningWall(t, id, 2)
					requirePlanningWallOffer(t, tc.name, claim, session, tc.wantMarker)
					if claim.PlanApproved != tc.wantApproved || claim.ResumePhase != tc.wantPhase {
						t.Fatalf("claim: plan_approved=%t resume_phase=%q, want %t and %q",
							claim.PlanApproved, claim.ResumePhase, tc.wantApproved, tc.wantPhase)
					}
				})
			}
		})
	}
}

func (f *gateFix) resumePlanningWall(t *testing.T, run store.Run) {
	t.Helper()
	// planningWallPark advances the report clock without spending real DB budget.
	if _, err := f.q.ResumePausedRun(f.ctx, store.ResumePausedRunParams{
		ID: run.ID, UserID: f.userID, GlobalTimeoutSeconds: 7200,
	}); err != nil {
		t.Fatalf("ResumePausedRun: %v", err)
	}
}

func TestPlanningWallSubmittedPlanRePresentLiveDB(t *testing.T) {
	for _, resume := range planningWallResumePaths {
		t.Run(resume.name, func(t *testing.T) {
			f := newGateFix(t, 3)
			f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.RetainedGateHandoffV1, capability.PlanningWallFreshV1)
			f.liveWorker()
			id := f.newRun("issue")
			req := gateReq(i64(1), uid())
			f.mustPublish(id, req, 1)
			f.requeuePlanningWall(t, id)
			prior := f.claimPlanningWall(t, id, 2)
			running := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: &prior.ClaimGeneration})
			resume.run(f, t, f.planningWallPark(t, running))

			claim := f.claimPlanningWall(t, id, 3)
			requirePlanningWallOffer(t, "unapproved submitted plan", claim, "", true)
			if claim.PlanApproved || claim.ResumePhase != "awaiting_approval" || claim.PlanMd == nil || *claim.PlanMd != gatePlanA ||
				claim.ResumeGateRevision != 1 || claim.ResumeGatePresentationID == nil || *claim.ResumeGatePresentationID != *req.PresentationID ||
				claim.ResumeGateRetainable {
				t.Fatalf("submitted gate: approved=%t phase=%q plan_matches=%t revision=%d presentation=%v retainable=%t",
					claim.PlanApproved, claim.ResumePhase, claim.PlanMd != nil && *claim.PlanMd == gatePlanA,
					claim.ResumeGateRevision, claim.ResumeGatePresentationID, claim.ResumeGateRetainable)
			}

			req.ClaimGeneration = &claim.ClaimGeneration
			req.SessionID = claim.SessionID
			f.mustPublish(id, req, 1)
			row := f.planningWallRow(t, id)
			if row.Status != "awaiting_approval" || row.GateRevision != 1 ||
				row.GatePresentationID != pgconv.UUID(*req.PresentationID) || row.SessionID != pgconv.TextOrNull("sess-gate1795") {
				t.Fatalf("re-presented gate: status=%q revision=%d presentation=%v session=%v",
					row.Status, row.GateRevision, row.GatePresentationID, row.SessionID)
			}
			requireNoPlanningWallSessionProof(t, row)
		})
	}
}

func TestPlanningWallCodexKeepsSessionLiveDB(t *testing.T) {
	for _, resume := range planningWallResumePaths {
		t.Run(resume.name, func(t *testing.T) {
			f := newGateFix(t, 3)
			f.setCaps(codexPlanningCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1)...)
			f.liveWorker()
			id := f.newRun("issue")
			// Start at the first claim so Codex's generation-bound worker provenance is recorded.
			f.exec("UPDATE runs SET status = 'queued', worker_id = NULL, claim_generation = 0 WHERE id = $1", id)
			env := codexTestEnv{ctx: f.ctx, q: f.q, box: f.svc.box, exec: f.exec}
			key := env.seedStaticAPIKey(t, f.userID, "planning-wall-codex", codexToken("fixture-key"))
			if err := f.svc.FreezeCodexBinding(f.ctx, f.userID, id, key, codexAuthModeAPIKey); err != nil {
				t.Fatalf("freeze Codex binding: %v", err)
			}
			firstClaim := f.claimPlanningWall(t, id, 1)
			if firstClaim.Secrets.Codex == nil {
				t.Fatal("initial claim is missing the Codex binding")
			}
			const session = "codex-planning-wall-session"
			running := f.obReport(t, id, StateRequest{State: "running", SessionID: ptr(session), ClaimGeneration: i64(1)})
			resume.run(f, t, f.planningWallPark(t, running))
			row := f.planningWallRow(t, id)
			if row.Harness != "codex" || row.Status != "queued" || row.PlanningWallGeneration.Valid {
				t.Fatalf("Codex resume: harness=%q status=%q planning marker=%v, want queued Codex without a marker",
					row.Harness, row.Status, row.PlanningWallGeneration)
			}
			claim := f.claimPlanningWall(t, id, 2)
			requirePlanningWallOffer(t, "Codex planning resume", claim, session, false)
			if claim.Secrets.Codex == nil || claim.PlanApproved || claim.ResumePhase != "" {
				t.Fatalf("Codex planning resume: codex_binding=%t plan_approved=%t resume_phase=%q",
					claim.Secrets.Codex != nil, claim.PlanApproved, claim.ResumePhase)
			}
		})
	}
}

func TestPlanningWallOwnerPauseKeepsSessionLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.ParkRunV1)
	f.liveWorker()
	id := f.newRun("issue")
	f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	if _, err := f.svc.SubmitInput(f.ctx, f.userID, id, "pause", "now", nil); err != nil {
		t.Fatalf("owner pause request: %v", err)
	}
	const session = "owner-pause-session"
	parked := f.obReport(t, id, StateRequest{State: "paused", SessionID: ptr(session), ClaimGeneration: i64(1)})
	if parked.Status != "paused" || parked.HoldReason.Valid || parked.PauseMode.Valid {
		t.Fatalf("owner pause: status=%q reason=%v pause_mode=%v", parked.Status, parked.HoldReason, parked.PauseMode)
	}
	f.resumePlanningWall(t, parked)
	f.requirePlanningWallFenceRow(t, f.planningWallRow(t, id), "queued", 1, 0)
	claim := f.claimPlanningWall(t, id, 2)
	requirePlanningWallOffer(t, "owner pause resume", claim, session, false)
	if claim.ResumePhase != "" || claim.PlanApproved {
		t.Fatalf("owner pause resume: phase=%q plan_approved=%t", claim.ResumePhase, claim.PlanApproved)
	}
}

func TestPlanningWallLimitWaitKeepsSessionLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.svc.p.RunLimitMaxWaits = 3
	f.svc.p.RunLimitMaxPark = 24 * time.Hour
	f.liveWorker()
	id := f.newRun("issue")
	f.exec(`UPDATE runs SET wait_on_limit = true WHERE id = $1`, id)
	f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	const session = "limit-wait-session"
	parked := f.obReport(t, id, StateRequest{
		State: "limit_wait", SessionID: ptr(session), ClaimGeneration: i64(1),
		RateLimitType: ptr("five_hour"), LimitResetsAt: i64(time.Now().Add(time.Minute).UnixMilli()),
	})
	if parked.Status != "limit_wait" || !parked.RetryNotBefore.Valid {
		t.Fatalf("usage-limit park: status=%q retry_not_before=%v", parked.Status, parked.RetryNotBefore)
	}
	// The production promotion query takes its deadline comparison clock as a parameter.
	rows, err := f.q.PromoteLimitWaitRuns(f.ctx, pgconv.Time(parked.RetryNotBefore.Time.Add(time.Second)))
	if err != nil || !slices.ContainsFunc(rows, func(r store.PromoteLimitWaitRunsRow) bool { return r.ID == id }) {
		t.Fatalf("PromoteLimitWaitRuns: target %s missing from %v, err=%v", id, rows, err)
	}
	f.requirePlanningWallFenceRow(t, f.planningWallRow(t, id), "queued", 1, 0)
	requirePlanningWallOffer(t, "usage-limit resume", f.claimPlanningWall(t, id, 2), session, false)
}

func TestPlanningWallMemoryParkKeepsSessionLiveDB(t *testing.T) {
	f := newParkFixture(t)
	f.reserve(t, f.b)
	const session = "memory-park-session"
	held, applied, err := f.s.SetState(f.e.ctx, f.w, f.b.RunID, StateRequest{
		State: "recovery_wait", RecoveryCause: ptr(recoveryCauseWorkerMemoryPressure), SessionID: ptr(session),
		ClaimGeneration: &f.b.ClaimGeneration, RegisterNonce: f.b.RegisterNonce, MemoryEpisode: &f.b.MemoryEpisode,
	})
	if err != nil || !applied || held.Status != "recovery_wait" || held.SessionID != pgconv.TextOrNull(session) {
		t.Fatalf("memory park: applied=%t status=%q session=%v err=%v", applied, held.Status, held.SessionID, err)
	}
	f.mustSettle(t, f.receipt(t, nil, f.b.InterventionID))
	f.mustResume(t)
	if row := f.run(t); row.Status != "queued" || row.PlanningWallGeneration.Valid {
		t.Fatalf("memory resume: status=%q planning marker=%v, want queued without a marker", row.Status, row.PlanningWallGeneration)
	}
	claim := f.claim(t, f.w.ID)
	if claim == nil || claim.RunID != f.b.RunID.String() || claim.ClaimGeneration != f.b.ClaimGeneration+1 || claim.MemoryParkReference == nil {
		t.Fatalf("expected a fresh claim with a memory park reference for run %s, delivered=%t", f.b.RunID, claim != nil)
	}
	requirePlanningWallOffer(t, "settled memory resume", claim, session, false)
}

func TestPlanningWallApprovedImplementationLiveDB(t *testing.T) {
	t.Run("existing_report_after_extend", func(t *testing.T) {
		f, parked := newPlanningWallFenceFixture(t, true)
		f.extendPlanningWall(t, parked)
		queued := f.planningWallRow(t, parked.ID)
		f.requirePlanningWallFenceRow(t, queued, "queued", 1, 0)
		row := f.obReport(t, parked.ID, StateRequest{
			State: "awaiting_input", ClaimGeneration: &queued.ClaimGeneration, OpenQuestionID: ptr("implementation-question"),
		})
		if row.Status != "awaiting_input" || row.OpenQuestionID.String != "implementation-question" {
			t.Fatalf("approved implementation report: status=%q question=%v", row.Status, row.OpenQuestionID)
		}
	})
	t.Run("existing_heartbeat_readopt_after_extend", func(t *testing.T) {
		f, parked := newPlanningWallFenceFixture(t, true)
		f.extendPlanningWall(t, parked)
		queued := f.planningWallRow(t, parked.ID)
		f.requirePlanningWallFenceRow(t, queued, "queued", 1, 0)
		f.planningWallHeartbeat(t, queued)
		f.requirePlanningWallFenceRow(t, f.planningWallRow(t, parked.ID), "running", 1, 0)
	})
}

// followupWallFixture builds an interactive Claude task that was wall-parked at generation 1,
// extended, and re-claimed at generation 2 with the stored session withheld, then reports running
// at generation 2 without a session. The next report is the follow-up park under test.
func (f *gateFix) followupWallFixture(t *testing.T) (uuid.UUID, *ClaimPayload) {
	t.Helper()
	f.liveWorker()
	id := f.newRun("issue")
	// auto_approve=true and dispatched_at=now() are the production task shape (task.sql); ClaimRun
	// offers a queued task only once dispatched_at is set.
	f.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/interactive-test', interactive=true,
	        auto_approve=true, dispatched_at=now() WHERE id=$1`, id)
	initial := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(1)})
	if !initial.StartedAt.Valid {
		t.Fatal("followup wall setup: running report did not stamp started_at")
	}
	// RunDeadline is nil for an interactive run, so probe the wall park at an explicit late instant.
	late := initial.StartedAt.Time.Add(f.svc.p.RunTimeout + time.Hour)
	if !f.obWallParkAt(t, id, 1, late) {
		t.Fatal("followup wall setup: ReportWallPark refused the current worker after the deadline")
	}
	parked := f.planningWallRow(t, id)
	if parked.Status != "paused" || parked.HoldReason.String != "budget_exhausted" {
		t.Fatalf("wall park: status=%q hold=%v, want paused/budget_exhausted", parked.Status, parked.HoldReason)
	}
	f.extendPlanningWall(t, parked)
	queued := f.planningWallRow(t, id)
	if !queued.PlanningWallGeneration.Valid || queued.PlanningWallGeneration.Int64 != 1 {
		t.Fatalf("Extend marker=%v, want generation 1", queued.PlanningWallGeneration)
	}
	claim := f.claimPlanningWall(t, id, 2)
	requirePlanningWallOffer(t, "claim after extend", claim, "", true)
	f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(2)})
	return id, claim
}

// Issue #5205: an interactive Claude task's follow-up park can be the first explicit save of the
// session id at the current generation, so it must record the planning-wall proof.
func TestPlanningWallFollowupParkProofLiveDB(t *testing.T) {
	const session = "followup-park-session"
	const stored = "sess-gate1795"

	t.Run("current_generation_records_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		id, _ := f.followupWallFixture(t)
		row := f.obReport(t, id, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(2)})
		if row.Status != "awaiting_followup" || !row.SessionID.Valid || row.SessionID.String != session {
			t.Fatalf("follow-up park: status=%q session=%v, want awaiting_followup/%q", row.Status, row.SessionID, session)
		}
		requirePlanningWallSessionProof(t, row, session, 2)
		f.requeuePlanningWall(t, id)
		requirePlanningWallOffer(t, "proven follow-up session", f.claimPlanningWall(t, id, 3), session, false)
	})

	t.Run("stale_generation_refused", func(t *testing.T) {
		f := newGateFix(t, 3)
		id, _ := f.followupWallFixture(t)
		before := f.planningWallRow(t, id)
		_, applied, err := f.svc.SetState(f.ctx, f.wkr, id, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(1)})
		if applied || !errors.Is(err, ErrStaleClaim) {
			t.Fatalf("stale follow-up park: applied=%t err=%v, want ErrStaleClaim", applied, err)
		}
		f.requirePlanningWallRowUnchanged(t, before)
		after := f.planningWallRow(t, id)
		if after.Status != "running" || after.SessionID.String != stored {
			t.Fatalf("stale follow-up park: status=%q session=%v, want running/%q", after.Status, after.SessionID, stored)
		}
		requireNoPlanningWallSessionProof(t, after)
	})

	t.Run("generationless_legacy_report_no_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		id, _ := f.followupWallFixture(t)
		f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1) // no CredentialSwitchV1
		row := f.obReport(t, id, StateRequest{State: "awaiting_followup", SessionID: ptr(session)})
		if row.Status != "awaiting_followup" || !row.SessionID.Valid || row.SessionID.String != session {
			t.Fatalf("legacy follow-up park: status=%q session=%v, want awaiting_followup/%q", row.Status, row.SessionID, session)
		}
		requireNoPlanningWallSessionProof(t, row)
	})

	t.Run("current_generation_without_session_no_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		id, _ := f.followupWallFixture(t)
		row := f.obReport(t, id, StateRequest{State: "awaiting_followup", ClaimGeneration: i64(2)})
		if row.Status != "awaiting_followup" || !row.SessionID.Valid || row.SessionID.String != stored {
			t.Fatalf("sessionless follow-up park: status=%q session=%v, want awaiting_followup/%q", row.Status, row.SessionID, stored)
		}
		requireNoPlanningWallSessionProof(t, row)
	})

	// Direct store call: the proof CASE requires the report generation to exceed the planning-wall
	// marker, so a generation equal to the marker records no proof even though it is the claim's.
	t.Run("store_generation_equal_to_marker_no_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.liveWorker()
		id := f.newRun("issue")
		f.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/interactive-test', interactive=true,
		        planning_wall_generation = claim_generation WHERE id=$1`, id)
		before := f.planningWallRow(t, id)
		if !before.PlanningWallGeneration.Valid || before.PlanningWallGeneration.Int64 != before.ClaimGeneration {
			t.Fatalf("premise: marker=%v claim_generation=%d", before.PlanningWallGeneration, before.ClaimGeneration)
		}
		rows, err := f.q.SetRunAwaitingFollowup(f.ctx, store.SetRunAwaitingFollowupParams{
			ID: id, WorkerID: pgconv.UUID(f.wkr.ID),
			SessionID:               pgconv.TextOrNull(session),
			SessionReportGeneration: pgconv.Int8Ptr(&before.ClaimGeneration),
		})
		if err != nil || rows != 1 {
			t.Fatalf("SetRunAwaitingFollowup: rows=%d err=%v, want 1 row", rows, err)
		}
		after := f.planningWallRow(t, id)
		if after.Status != "awaiting_followup" || after.SessionID.String != session {
			t.Fatalf("store park: status=%q session=%v", after.Status, after.SessionID)
		}
		requireNoPlanningWallSessionProof(t, after)
	})

	// Direct store call: SetState rejects a stale report generation in Go before the query runs, so
	// this pins the `= runs.claim_generation` clause of the proof CASE on its own. The marker (1) is
	// below the claim generation (2) and the report generation (3) exceeds both, so only the equality
	// clause can refuse the proof.
	t.Run("store_generation_not_claim_generation_no_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.liveWorker()
		id := f.newRun("issue")
		f.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/interactive-test', interactive=true,
		        planning_wall_generation = 1, claim_generation = 2 WHERE id=$1`, id)
		before := f.planningWallRow(t, id)
		if !before.PlanningWallGeneration.Valid || before.PlanningWallGeneration.Int64 != 1 || before.ClaimGeneration != 2 {
			t.Fatalf("premise: marker=%v claim_generation=%d, want 1 and 2", before.PlanningWallGeneration, before.ClaimGeneration)
		}
		requireNoPlanningWallSessionProof(t, before)
		reported := before.ClaimGeneration + 1
		rows, err := f.q.SetRunAwaitingFollowup(f.ctx, store.SetRunAwaitingFollowupParams{
			ID: id, WorkerID: pgconv.UUID(f.wkr.ID),
			SessionID:               pgconv.TextOrNull(session),
			SessionReportGeneration: pgconv.Int8Ptr(&reported),
		})
		if err != nil || rows != 1 {
			t.Fatalf("SetRunAwaitingFollowup: rows=%d err=%v, want 1 row", rows, err)
		}
		after := f.planningWallRow(t, id)
		if after.Status != "awaiting_followup" || after.SessionID.String != session {
			t.Fatalf("store park: status=%q session=%v, want awaiting_followup/%q", after.Status, after.SessionID, session)
		}
		requireNoPlanningWallSessionProof(t, after)
	})

	// Direct store call: the follow-up park's own fences now keep a wall-parked flight out, but a
	// row can still carry a stale budget_exhausted hold at a non-paused status (an escaped row from
	// before the fence). The proof CASE's hold_reason condition is kept as defence in depth: the
	// write is admitted, and the escaped wall-cut session is still not proven.
	t.Run("store_escaped_wall_hold_no_proof", func(t *testing.T) {
		f := newGateFix(t, 3)
		f.liveWorker()
		id := f.newRun("issue")
		f.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/interactive-test', interactive=true,
		        status='running', hold_reason='budget_exhausted', planning_wall_generation = 1, claim_generation = 2 WHERE id=$1`, id)
		before := f.planningWallRow(t, id)
		if before.Status != "running" || before.HoldReason.String != "budget_exhausted" || before.ClaimGeneration != 2 ||
			!before.PlanningWallGeneration.Valid || before.PlanningWallGeneration.Int64 != 1 {
			t.Fatalf("premise: status=%q hold=%v marker=%v claim_generation=%d", before.Status, before.HoldReason, before.PlanningWallGeneration, before.ClaimGeneration)
		}
		rows, err := f.q.SetRunAwaitingFollowup(f.ctx, store.SetRunAwaitingFollowupParams{
			ID: id, WorkerID: pgconv.UUID(f.wkr.ID),
			SessionID:               pgconv.TextOrNull(session),
			SessionReportGeneration: pgconv.Int8Ptr(&before.ClaimGeneration),
		})
		if err != nil || rows != 1 {
			t.Fatalf("SetRunAwaitingFollowup on an escaped row: rows=%d err=%v, want 1 row", rows, err)
		}
		after := f.planningWallRow(t, id)
		if after.Status != "awaiting_followup" || after.SessionID.String != session {
			t.Fatalf("store park: status=%q session=%v", after.Status, after.SessionID)
		}
		requireNoPlanningWallSessionProof(t, after)
	})
}

// wallParkFlight wall-parks the running interactive flight at gen through the server's own
// ReportWallPark statement, probing past the wall budget the row carries (run timeout plus granted
// extension plus banked pause, with an hour of margin; RunDeadline is nil for an interactive run).
func (f *gateFix) wallParkFlight(t *testing.T, id uuid.UUID, gen int64) store.Run {
	t.Helper()
	running := f.planningWallRow(t, id)
	if !running.StartedAt.Valid {
		t.Fatal("wall park setup: the flight has no started_at")
	}
	late := running.StartedAt.Time.Add(f.svc.p.RunTimeout +
		time.Duration(running.BudgetExtensionSeconds+running.BudgetPausedSeconds)*time.Second + time.Hour)
	if !f.obWallParkAt(t, id, gen, late) {
		t.Fatalf("wall park setup: ReportWallPark refused the generation-%d flight after the deadline", gen)
	}
	parked := f.planningWallRow(t, id)
	if parked.Status != "paused" || parked.HoldReason.String != "budget_exhausted" || parked.ClaimGeneration != gen || parked.ClaimReleasedAt.Valid {
		t.Fatalf("wall park setup: status=%q hold=%v generation=%d released=%v, want paused/budget_exhausted at %d with the claim kept",
			parked.Status, parked.HoldReason, parked.ClaimGeneration, parked.ClaimReleasedAt, gen)
	}
	return parked
}

// wallFlight builds an interactive task whose generation-2 flight is wall-parked ("paused") or
// wall-parked and then extended ("queued", marker 2). It returns the row in that shape.
func (f *gateFix) wallFlight(t *testing.T, shape string) store.Run {
	t.Helper()
	id, _ := f.followupWallFixture(t)
	parked := f.wallParkFlight(t, id, 2)
	if shape == "paused" {
		return parked
	}
	f.extendPlanningWall(t, parked)
	queued := f.planningWallRow(t, id)
	f.requirePlanningWallFenceRow(t, queued, "queued", 2, 2)
	return queued
}

// Issue #5233: an interactive follow-up park from the wall-parked flight (or the same flight after
// the owner's Extend) is refused, answered stale_claim, and writes nothing. A shipped worker maps
// the answer to its quiet stop instead of failing the run.
func TestPlanningWallFollowupLateReportLiveDB(t *testing.T) {
	const session = "followup-park-session"

	// Positive control shared by the refusal subtests: the next flight's own report proves.
	nextFlight := func(t *testing.T, f *gateFix, id uuid.UUID) {
		t.Helper()
		requirePlanningWallOffer(t, "claim after the refused late report", f.claimPlanningWall(t, id, 3), "", true)
		cleared := f.obReport(t, id, StateRequest{State: "running", ClaimGeneration: i64(3)})
		if cleared.HoldReason.Valid {
			t.Fatalf("running report at generation 3 left hold_reason=%v, want NULL", cleared.HoldReason)
		}
		row := f.obReport(t, id, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(3)})
		if row.Status != "awaiting_followup" || row.SessionID.String != session {
			t.Fatalf("generation-3 follow-up park: status=%q session=%v", row.Status, row.SessionID)
		}
		requirePlanningWallSessionProof(t, f.planningWallRow(t, id), session, 3)
	}

	// A worker wall park keeps worker_id, the claim and claim_generation, so a late follow-up park
	// from the same flight at the same generation reaches the service. It is sent twice: the retry
	// must meet the same refusal, not a row that moved on.
	t.Run("wall_parked", func(t *testing.T) {
		f := newGateFix(t, 3)
		parked := f.wallFlight(t, "paused")
		requireNoPlanningWallSessionProof(t, parked)
		for _, attempt := range []string{"first", "retry"} {
			row, applied, err := f.svc.SetState(f.ctx, f.wkr, parked.ID, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(2)})
			if applied || !errors.Is(err, ErrStaleClaim) {
				t.Fatalf("%s late follow-up park: applied=%t err=%v, want ErrStaleClaim", attempt, applied, err)
			}
			if row.Status != "paused" || row.HoldReason.String != "budget_exhausted" {
				t.Fatalf("%s late follow-up park answered status=%q hold=%v, want paused/budget_exhausted", attempt, row.Status, row.HoldReason)
			}
			f.requirePlanningWallRowUnchanged(t, parked)
			requireNoPlanningWallSessionProof(t, f.planningWallRow(t, parked.ID))
		}
		f.extendPlanningWall(t, parked)
		f.requirePlanningWallFenceRow(t, f.planningWallRow(t, parked.ID), "queued", 2, 2)
		nextFlight(t, f, parked.ID)
	})

	t.Run("after_extend", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		requireNoPlanningWallSessionProof(t, queued)
		for _, attempt := range []string{"first", "retry"} {
			row, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(2)})
			if applied || !errors.Is(err, ErrStaleClaim) {
				t.Fatalf("%s late follow-up park: applied=%t err=%v, want ErrStaleClaim", attempt, applied, err)
			}
			if row.Status != "queued" || row.HoldReason.Valid {
				t.Fatalf("%s late follow-up park answered status=%q hold=%v, want queued", attempt, row.Status, row.HoldReason)
			}
			f.requirePlanningWallRowUnchanged(t, queued)
		}
		nextFlight(t, f, queued.ID)
	})

	// A stamped report with no generation never reaches the early refusal: a worker that
	// advertises credential_switch_v1 is refused for it, and a legacy worker's report meets the SQL
	// fences, which refuse both wall shapes with no write.
	t.Run("missing_generation", func(t *testing.T) {
		for _, shape := range []string{"paused", "queued"} {
			t.Run(shape+"_capability_worker", func(t *testing.T) {
				f := newGateFix(t, 3)
				before := f.wallFlight(t, shape)
				f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.CredentialSwitchV1)
				_, applied, err := f.svc.SetState(f.ctx, f.wkr, before.ID, StateRequest{State: "awaiting_followup", SessionID: ptr(session)})
				if applied || !errors.Is(err, ErrMissingClaimGeneration) {
					t.Fatalf("generation-less follow-up park from a capability worker: applied=%t err=%v, want ErrMissingClaimGeneration", applied, err)
				}
				f.requirePlanningWallRowUnchanged(t, before)
			})
			t.Run(shape+"_legacy_worker", func(t *testing.T) {
				f := newGateFix(t, 3)
				before := f.wallFlight(t, shape)
				f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1) // no CredentialSwitchV1
				_, applied, err := f.svc.SetState(f.ctx, f.wkr, before.ID, StateRequest{State: "awaiting_followup", SessionID: ptr(session)})
				if applied || err != nil {
					t.Fatalf("generation-less follow-up park from a legacy worker: applied=%t err=%v, want a refusal with a nil error", applied, err)
				}
				f.requirePlanningWallRowUnchanged(t, before)
			})
		}
	})

	// Control: a pending owner stop keeps the generic refusal (applied=false, nil error), not
	// stale_claim: the stop settles the run.
	t.Run("stopped_followup_generic", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		if _, err := f.submit(queued.ID, "stop", nil, SubmitInputOptions{}); err != nil {
			t.Fatalf("owner stop on the queued interactive flight: %v", err)
		}
		before := f.planningWallRow(t, queued.ID)
		if before.Status != "queued" || before.StopKind.String != "stopped" {
			t.Fatalf("stop premise: status=%q stop_kind=%v, want queued/stopped", before.Status, before.StopKind)
		}
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, StateRequest{State: "awaiting_followup", SessionID: ptr(session), ClaimGeneration: i64(2)})
		if applied || err != nil {
			t.Fatalf("follow-up park onto a stopped row: applied=%t err=%v, want the generic refusal (false, nil error)", applied, err)
		}
		if row.Status != "queued" {
			t.Fatalf("answered status=%q, want queued", row.Status)
		}
		f.requirePlanningWallRowUnchanged(t, before)
	})
}

// oldWorkerFailed is the failed report a shipped worker sends after the generic follow-up
// refusal: the same body journalAndSendTerminal writes, stamped with the flight's generation.
func oldWorkerFailed(gen int64, through *int64) StateRequest {
	return StateRequest{
		State:              "failed",
		ClaimGeneration:    &gen,
		FailureReason:      ptr("could not park the interactive task to await a follow-up (server reports paused)"),
		FailOrigin:         ptr("agent_failure"),
		MessagesThroughSeq: through,
	}
}

// seedWallJournal models the old worker's snapshot row for a journaled terminal outcome: a
// terminal_pending listing at the run's generation whose lease and last refresh are given in
// seconds relative to now() (a negative lease is an expired lease).
func (f *gateFix) seedWallJournal(t *testing.T, run store.Run, leaseSeconds, reportedSeconds float64) {
	t.Helper()
	f.exec(`UPDATE workers SET snapshot_register_nonce = $2, snapshot_epoch = 1 WHERE id = $1`, f.wkr.ID, "wall-journal-"+run.ID.String())
	f.exec(`INSERT INTO worker_active_runs (worker_id, run_id, claim_generation, phase, terminal_pending, terminal_pending_until, snapshot_epoch, reported_at)
	        VALUES ($1, $2, $3, 'running', true, now() + make_interval(secs => $4::float8), 1, now() + make_interval(secs => $5::float8))`,
		f.wkr.ID, run.ID, run.ClaimGeneration, leaseSeconds, reportedSeconds)
}

func (f *gateFix) wallJournalRows(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM worker_active_runs WHERE run_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// seedWallCustody opens one custody hold at the run's generation, as the claim that started the
// flight would have, and returns a reader of its row as JSON for byte-for-byte comparison.
func (f *gateFix) seedWallCustody(t *testing.T, run store.Run) func() string {
	t.Helper()
	hold := uuid.New()
	f.exec(`INSERT INTO recovery_custody_holds(id,user_id,repo_id,run_id,generation,state,original_worker_id,original_worker_identity,live_worker_id,live_run_id)
	        VALUES($1,$2,$3,$4,$5,'open',$6,'wall-journal',$6,$4)`, hold, f.userID, f.repoID, run.ID, run.ClaimGeneration, f.wkr.ID)
	read := func() string {
		var row string
		if err := f.pool.QueryRow(f.ctx, `SELECT row_to_json(h)::text FROM recovery_custody_holds h WHERE id = $1`, hold).Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	return read
}

// retireWallJournal is the old worker's next heartbeat after it settled the journal: a full
// replacement snapshot that lists nothing, which drops its worker_active_runs rows.
func (f *gateFix) retireWallJournal(t *testing.T) {
	t.Helper()
	nonce := uuid.NewString()
	f.exec(`UPDATE workers SET snapshot_register_nonce = $2, snapshot_epoch = 1 WHERE id = $1`, f.wkr.ID, nonce)
	if _, err := f.svc.Heartbeat(f.ctx, f.wkr, nil, nil, &ActiveSnapshot{SnapshotEpoch: 2, RegisterNonce: nonce, Active: nil}); err != nil {
		t.Fatalf("retirement Heartbeat: %v", err)
	}
}

// requireOldFailedRefused sends the old worker's failed report twice and requires ErrStaleClaim
// both times with the row byte-identical.
func (f *gateFix) requireOldFailedRefused(t *testing.T, before store.Run) {
	t.Helper()
	for _, attempt := range []string{"first", "replay"} {
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, before.ID, oldWorkerFailed(before.ClaimGeneration, i64(0)))
		if applied || !errors.Is(err, ErrStaleClaim) {
			t.Fatalf("%s old failed report: applied=%t err=%v status=%q, want ErrStaleClaim", attempt, applied, err, row.Status)
		}
		f.requirePlanningWallRowUnchanged(t, before)
	}
}

// Issue #5233: a journaled failed report from the interactive flight that was wall-parked (or
// extended after the park) must not fail the run. It is answered stale_claim, so the old worker
// retires its journal and the run becomes claimable at the next generation (owner criteria 1-3).
func TestPlanningWallOldWorkerFailedReportLiveDB(t *testing.T) {
	const hour = 3600.0

	t.Run("refused_paused", func(t *testing.T) {
		f := newGateFix(t, 3)
		parked := f.wallFlight(t, "paused")
		f.seedWallJournal(t, parked, hour, 0)
		custody := f.seedWallCustody(t, parked)
		held := custody()
		f.requireOldFailedRefused(t, parked)
		if custody() != held {
			t.Fatal("the refused failed report changed custody")
		}
	})

	t.Run("refused_queued_after_extend", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		f.seedWallJournal(t, queued, hour, 0)
		custody := f.seedWallCustody(t, queued)
		held := custody()
		f.requireOldFailedRefused(t, queued)
		if got := f.planningWallRow(t, queued.ID); got.Status != "queued" || !got.PlanningWallGeneration.Valid || got.PlanningWallGeneration.Int64 != 2 {
			t.Fatalf("row after the refusals: status=%q marker=%v, want queued at marker 2", got.Status, got.PlanningWallGeneration)
		}
		if custody() != held {
			t.Fatal("the refused failed report changed custody")
		}
	})

	// The worker-side limit_wait report that decides not to park fails the run through SetRunFailed
	// too; the same opt-in keeps the owner-extended interactive row queued.
	t.Run("limit_wait_no_park", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		f.exec(`UPDATE runs SET wait_on_limit = false WHERE id = $1`, queued.ID)
		before := f.planningWallRow(t, queued.ID)
		if before.WaitOnLimit {
			t.Fatal("premise: wait_on_limit must be false so the report decides not to park")
		}
		resets := time.Now().Add(2 * time.Hour).UnixMilli()
		_, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, StateRequest{
			State: "limit_wait", ClaimGeneration: i64(2), RateLimitType: ptr("seven_day"), LimitResetsAt: &resets,
		})
		if applied {
			t.Fatalf("limit_wait non-park applied (err=%v), want the interactive wall-queued row left alone", err)
		}
		f.requirePlanningWallRowUnchanged(t, before)
	})

	t.Run("legacy_nil_generation_failed", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1) // no CredentialSwitchV1: legacy
		_, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, StateRequest{
			State: "failed", FailureReason: ptr("legacy failure"), FailOrigin: ptr("agent_failure"),
		})
		if applied || err != nil {
			t.Fatalf("legacy generation-less failed: applied=%t err=%v, want a refusal with a nil error", applied, err)
		}
		f.requirePlanningWallRowUnchanged(t, queued)
	})

	// Path (a): the live old worker settles its journal (a stale_claim stop or a retirement), its
	// next full-replacement snapshot drops the row, and the run is claimable at G+1.
	for _, shape := range []string{"paused", "queued"} {
		t.Run("reclaim_after_retire_"+shape, func(t *testing.T) {
			f := newGateFix(t, 3)
			row := f.wallFlight(t, shape)
			f.seedWallJournal(t, row, hour, 0)
			custody := f.seedWallCustody(t, row)
			held := custody()
			f.requireOldFailedRefused(t, row)
			if shape == "paused" {
				f.extendPlanningWall(t, row)
			}
			// Control: the journal's lease and fresh listing keep the run unclaimable (exclusion 1).
			if claim, err := f.svc.Claim(f.ctx, f.wkr, nil); err != nil || claim != nil {
				t.Fatalf("claim before the journal is retired: delivered=%t err=%v, want no claim", claim != nil, err)
			}
			f.retireWallJournal(t)
			if n := f.wallJournalRows(t, row.ID); n != 0 {
				t.Fatalf("retirement heartbeat left %d worker_active_runs rows, want 0", n)
			}
			claim := f.claimPlanningWall(t, row.ID, 3)
			requirePlanningWallOffer(t, "claim after the old flight retired its journal", claim, "", true)
			if got := f.planningWallRow(t, row.ID); got.Status == "failed" || got.ClaimGeneration != 3 {
				t.Fatalf("row after the claim: status=%q generation=%d, want a live generation-3 claim", got.Status, got.ClaimGeneration)
			}
			if custody() != held {
				t.Fatal("the generation-2 custody hold changed across the reclaim")
			}
		})
	}

	// Path (b): the old worker is gone with its journal left. The run waits for the terminal-pending
	// lease to expire, then a live peer claims it at G+1.
	for _, shape := range []string{"paused", "queued"} {
		t.Run("reclaim_after_lease_expiry_"+shape, func(t *testing.T) {
			f := newGateFix(t, 3)
			row := f.wallFlight(t, shape)
			// An unexpired lease on a listing whose own refresh is an hour old: only the lease holds the run.
			f.seedWallJournal(t, row, hour, -hour)
			custody := f.seedWallCustody(t, row)
			held := custody()
			f.requireOldFailedRefused(t, row)
			if shape == "paused" {
				f.extendPlanningWall(t, row)
			}
			f.staleWorker()
			peer := f.planningWallFreshPeer(planningWallFreshCapableCaps(), 0)
			if claim, err := f.svc.Claim(f.ctx, peer, nil); err != nil || claim != nil {
				t.Fatalf("peer claim under an unexpired lease: delivered=%t err=%v, want no claim", claim != nil, err)
			}
			f.exec(`UPDATE worker_active_runs SET terminal_pending_until = now() - interval '1 second' WHERE run_id = $1`, row.ID)
			claim, err := f.svc.Claim(f.ctx, peer, nil)
			if err != nil || claim == nil || claim.RunID != row.ID.String() || claim.ClaimGeneration != 3 {
				t.Fatalf("peer claim after the lease expired: claim=%+v err=%v, want run %s at generation 3", claim, err, row.ID)
			}
			if n := f.wallJournalRows(t, row.ID); n != 1 {
				t.Fatalf("expired journal rows=%d, want the row left in place", n)
			}
			if custody() != held {
				t.Fatal("the generation-2 custody hold changed across the reclaim")
			}
			claimed := f.planningWallRow(t, row.ID)
			if claimed.Status == "failed" || claimed.ClaimGeneration != 3 {
				t.Fatalf("row after the peer claim: status=%q generation=%d, want a live generation-3 claim", claimed.Status, claimed.ClaimGeneration)
			}
			// A generation-2 replay from the old worker no longer owns the run.
			if _, applied, err := f.svc.SetState(f.ctx, f.wkr, row.ID, oldWorkerFailed(2, i64(0))); applied || !errors.Is(err, ErrRunNotOwned) {
				t.Fatalf("generation-2 replay from the old worker: applied=%t err=%v, want ErrRunNotOwned", applied, err)
			}
			f.requirePlanningWallRowUnchanged(t, claimed)
		})
	}

	// Controls: these pass on base and on the candidate alike.
	t.Run("owner_stop_settles", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		// The owner stamp is `stop` on the queued row after Extend (submit.go enqueues it with
		// stop_kind='stopped'); the paused wall row refuses `stop`, and stopping before the park
		// would not leave the flight in the shape under test.
		if _, err := f.submit(queued.ID, "stop", nil, SubmitInputOptions{}); err != nil {
			t.Fatalf("owner stop: %v", err)
		}
		stopped := f.planningWallRow(t, queued.ID)
		if stopped.StopKind.String != "stopped" {
			t.Fatalf("stop premise: stop_kind=%v, want stopped", stopped.StopKind)
		}
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, oldWorkerFailed(2, i64(0)))
		if errors.Is(err, ErrStaleClaim) {
			t.Fatalf("a failed report onto an owner stop was answered stale_claim: the stop must settle the run")
		}
		if err != nil || !applied || row.Status != "cancelled" {
			t.Fatalf("failed report onto an owner stop: applied=%t err=%v status=%q, want the stop to cancel the run", applied, err, row.Status)
		}
	})

	t.Run("non_interactive_queued_unchanged", func(t *testing.T) {
		f, parked := newPlanningWallFenceFixture(t, false)
		f.extendPlanningWall(t, parked)
		f.requirePlanningWallFenceRow(t, f.planningWallRow(t, parked.ID), "queued", 1, 1)
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, parked.ID, oldWorkerFailed(1, i64(0)))
		if err != nil || !applied || row.Status != "failed" {
			t.Fatalf("failed report onto a non-interactive wall-queued row: applied=%t err=%v status=%q, want the base outcome (failed)", applied, err, row.Status)
		}
		f2, parked2 := newPlanningWallFenceFixture(t, false)
		f2.extendPlanningWall(t, parked2)
		f2.exec(`UPDATE runs SET wait_on_limit = false WHERE id = $1`, parked2.ID)
		resets := time.Now().Add(2 * time.Hour).UnixMilli()
		row, applied, err = f2.svc.SetState(f2.ctx, f2.wkr, parked2.ID, StateRequest{
			State: "limit_wait", ClaimGeneration: i64(1), RateLimitType: ptr("seven_day"), LimitResetsAt: &resets,
		})
		if err != nil || !applied || row.Status != "failed" || row.FailOrigin.String != "rate_limited" {
			t.Fatalf("limit_wait non-park onto a non-interactive wall-queued row: applied=%t err=%v status=%q fail_origin=%v, want failed/rate_limited",
				applied, err, row.Status, row.FailOrigin)
		}
	})

	t.Run("non_interactive_task_queued_unchanged", func(t *testing.T) {
		f, parked := newPlanningWallFenceFixture(t, false)
		f.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/ni-test', interactive=false,
		        auto_approve=true, dispatched_at=now() WHERE id=$1`, parked.ID)
		f.extendPlanningWall(t, f.planningWallRow(t, parked.ID))
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, parked.ID, oldWorkerFailed(1, i64(0)))
		if err != nil || !applied || row.Status != "failed" {
			t.Fatalf("failed report onto a non-interactive task wall-queued row: applied=%t err=%v status=%q, want the base outcome (failed)", applied, err, row.Status)
		}
		f2, parked2 := newPlanningWallFenceFixture(t, false)
		f2.exec(`UPDATE runs SET kind='task', issue_iid=NULL, branch='uzi/ni-test', interactive=false,
		        auto_approve=true, dispatched_at=now(), wait_on_limit=false WHERE id=$1`, parked2.ID)
		f2.extendPlanningWall(t, f2.planningWallRow(t, parked2.ID))
		resets := time.Now().Add(2 * time.Hour).UnixMilli()
		row, applied, err = f2.svc.SetState(f2.ctx, f2.wkr, parked2.ID, StateRequest{
			State: "limit_wait", ClaimGeneration: i64(1), RateLimitType: ptr("seven_day"), LimitResetsAt: &resets,
		})
		if err != nil || !applied || row.Status != "failed" || row.FailOrigin.String != "rate_limited" {
			t.Fatalf("limit_wait non-park onto a non-interactive task wall-queued row: applied=%t err=%v status=%q fail_origin=%v, want failed/rate_limited",
				applied, err, row.Status, row.FailOrigin)
		}
	})

	t.Run("stamped_queued_limit_wait_unchanged", func(t *testing.T) {
		f := newGateFix(t, 3)
		queued := f.wallFlight(t, "queued")
		if _, err := f.submit(queued.ID, "stop", nil, SubmitInputOptions{}); err != nil {
			t.Fatalf("owner stop: %v", err)
		}
		f.exec(`UPDATE runs SET wait_on_limit = false WHERE id = $1`, queued.ID)
		resets := time.Now().Add(2 * time.Hour).UnixMilli()
		row, applied, err := f.svc.SetState(f.ctx, f.wkr, queued.ID, StateRequest{
			State: "limit_wait", ClaimGeneration: i64(2), RateLimitType: ptr("seven_day"), LimitResetsAt: &resets,
		})
		if err != nil || !applied || row.Status != "failed" || row.FailOrigin.String != "rate_limited" {
			t.Fatalf("limit_wait non-park onto a stopped interactive wall-queued row: applied=%t err=%v status=%q fail_origin=%v, want failed/rate_limited",
				applied, err, row.Status, row.FailOrigin)
		}
	})

	// The terminal message fence runs before the new refusal, so no transcript is discarded.
	for _, shape := range []string{"paused", "queued"} {
		t.Run("message_frontier_first_"+shape, func(t *testing.T) {
			f := newGateFix(t, 3)
			before := f.wallFlight(t, shape)
			_, applied, err := f.svc.SetState(f.ctx, f.wkr, before.ID, oldWorkerFailed(2, i64(1)))
			if applied || !errors.Is(err, ErrMessagesPending) {
				t.Fatalf("failed report with an undrained message: applied=%t err=%v, want ErrMessagesPending", applied, err)
			}
			f.requirePlanningWallRowUnchanged(t, before)
		})
	}

	t.Run("non_interactive_paused_unchanged", func(t *testing.T) {
		f, parked := newPlanningWallFenceFixture(t, false)
		_, applied, err := f.svc.SetState(f.ctx, f.wkr, parked.ID, oldWorkerFailed(1, i64(0)))
		if applied || err != nil {
			t.Fatalf("failed report onto a non-interactive wall park: applied=%t err=%v, want the base refusal (false, nil error)", applied, err)
		}
		f.requirePlanningWallRowUnchanged(t, parked)
		f.exec(`UPDATE runs SET wait_on_limit = false WHERE id = $1`, parked.ID)
		unchanged := f.planningWallRow(t, parked.ID)
		resets := time.Now().Add(2 * time.Hour).UnixMilli()
		if _, applied, _ := f.svc.SetState(f.ctx, f.wkr, parked.ID, StateRequest{
			State: "limit_wait", ClaimGeneration: i64(1), RateLimitType: ptr("seven_day"), LimitResetsAt: &resets,
		}); applied {
			t.Fatal("limit_wait non-park applied onto a wall-parked row")
		}
		f.requirePlanningWallRowUnchanged(t, unchanged)
	})
}
