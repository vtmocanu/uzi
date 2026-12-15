package workersvc

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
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
	requirePlanningWallOffer(t, "old replica overwrite after Extend", claim, "", true)
	requirePlanningWallFixture(t, claim)

	row := f.obReport(t, id, StateRequest{State: "running", SessionID: ptr(legacy)})
	if !row.SessionID.Valid || row.SessionID.String != legacy || row.PlanningWallSessionProofGeneration.Valid || row.PlanningWallSessionProofID.Valid {
		t.Fatalf("generation-less running report: session=%v proof=(%v,%v), want stored X1 and NULL proof",
			row.SessionID, row.PlanningWallSessionProofGeneration, row.PlanningWallSessionProofID)
	}
	f.requeuePlanningWall(t, id)
	claim = f.claimPlanningWall(t, id, 3)
	requirePlanningWallOffer(t, "generation-less same-worker report", claim, "", true)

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
	requirePlanningWallOffer(t, "X1 cannot borrow Y's proof", f.claimPlanningWall(t, id, 5), "", true)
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
	f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.RetainedGateHandoffV1)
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
	f.setCaps(capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1)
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
