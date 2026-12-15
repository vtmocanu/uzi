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
	f.mustPublish(id, req, 1)
	f.requeuePlanningWall(t, id)
	claim = f.claimPlanningWall(t, id, 4)
	requirePlanningWallOffer(t, "ordinary same-presentation echo", claim, "", true)

	const session = "planning-wall-new-gate"
	req.ClaimGeneration = &claim.ClaimGeneration
	req.SessionID = ptr(session)
	f.mustPublish(id, req, 1)
	f.requeuePlanningWall(t, id)
	requirePlanningWallOffer(t, "same presentation with a new session", f.claimPlanningWall(t, id, 5), session, false)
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
