package slacksvc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// claimedAnchor is an anchor whose gate card gate-v1 is held by a claim of the given age.
func claimedAnchor(runID uuid.UUID, age time.Duration) store.SlackRunMessage {
	return store.SlackRunMessage{
		RunID: runID, ChannelID: "D1", RootTs: "ts1",
		GateTs: txt("gate-v1"), GateState: txt(gateStateSubmitting), GateGeneration: pgtype.Int4{Int32: 1, Valid: true},
		GateClaimKind: txt(GateClaimRevise), GateClaimPriorState: txt(gateStateOpen),
		GateClaimID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, GateClaimedAt: pgtype.Timestamptz{Time: time.Now().Add(-age), Valid: true},
	}
}

func regateRun() store.GetSlackRunContextRow {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan v2\nthe revised approach")
	return rc
}

// A new plan version found while the prior card is claimed: the claim is reconciled FIRST; with
// the claim restored the re-card proceeds, and the old card is edited only after the re-card
// write succeeded.
func TestNotifierRecardReconcilesClaimThenEditsOldCardAfterCAS(t *testing.T) {
	rc := regateRun()
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: claimedAnchor(rc.ID, time.Minute), planCount: 2}
	fp := &fakePoster{dmChannel: "D1"}
	cl := newFakeClaimer(fs.msg)
	cl.reconcileResult = func(*fakeClaimer) (GateReconcileResult, error) {
		fs.msg.GateState = txt(gateStateOpen) // the claim was restored
		fs.msg.GateClaimID, fs.msg.GateClaimedAt = pgtype.UUID{}, pgtype.Timestamptz{}
		return GateReconcileResult{Outcome: GateReconcileRestored, Row: fs.msg}, nil
	}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.SetGateClaimer(cl)
	casSawOldEdit := false
	fs.onGateGen = func() { _, casSawOldEdit = findUpdateBlock(fp.updateBlocks, "gate-v1") }
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(cl.reconciled) != 1 {
		t.Fatalf("a submitting anchor is reconciled now: %d", len(cl.reconciled))
	}
	if casSawOldEdit {
		t.Fatal("the old card must not be edited before the re-card write succeeded")
	}
	if len(fs.gateSetGen) != 1 || !fs.gateSetGen[0].GateTs.Valid || fs.gateSetGen[0].GateGeneration.Int32 != 2 {
		t.Fatalf("the anchor advances to the new card: %+v", fs.gateSetGen)
	}
	old, ok := findUpdateBlock(fp.updateBlocks, "gate-v1")
	if !ok || len(old.actionIDs) != 0 || !strings.Contains(strings.ToLower(old.sectionText), "superseded") {
		t.Fatalf("the old card is retired after the write: %+v", fp.updateBlocks)
	}
}

// A claim still held after reconciliation (younger than 30 s) posts nothing: the re-card write
// would be refused, so no card is posted for it to supersede.
func TestNotifierRecardSkipsWhileClaimStillHeld(t *testing.T) {
	rc := regateRun()
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: claimedAnchor(rc.ID, time.Second), planCount: 2}
	fp := &fakePoster{dmChannel: "D1"}
	cl := newFakeClaimer(fs.msg) // default reconcile: pending
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.SetGateClaimer(cl)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(cl.reconciled) != 1 {
		t.Fatalf("reconcile is attempted: %d", len(cl.reconciled))
	}
	if len(fp.blocks) != 0 || len(fs.gateSetGen) != 0 {
		t.Fatalf("nothing is posted or written while the claim holds the anchor: blocks=%v gen=%v", fp.blocks, fs.gateSetGen)
	}
	if _, ok := findUpdateBlock(fp.updateBlocks, "gate-v1"); ok {
		t.Fatal("the claimed card must not be edited")
	}
}

// The re-card write is refused (a claim took the anchor, or a newer card won): the card just
// posted is marked superseded, the old card is NOT edited, and nothing retries in this event.
func TestNotifierRecardCASFailureMarksNewCardSuperseded(t *testing.T) {
	rc := regateRun()
	msg := store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-v1"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}}
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: msg, planCount: 2, gateGenErr: pgx.ErrNoRows}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fs.gateSetGen) != 1 {
		t.Fatalf("exactly one attempt, no retry in the event: %+v", fs.gateSetGen)
	}
	if _, ok := findUpdateBlock(fp.updateBlocks, "gate-v1"); ok {
		t.Fatalf("the old card must not be edited when the write failed: %+v", fp.updateBlocks)
	}
	// Two block posts: the plan, then the new gate card (ts2 on the fake: the plan took ts1).
	if len(fp.blocks) != 2 {
		t.Fatalf("plan and gate were posted: %+v", fp.blocks)
	}
	stray, ok := findUpdateBlock(fp.updateBlocks, "ts2")
	if !ok || len(stray.actionIDs) != 0 || !strings.Contains(strings.ToLower(stray.sectionText), "superseded") {
		t.Fatalf("the new card must be marked superseded button-free: %+v", fp.updateBlocks)
	}
}

// On a successful write the new card keeps its buttons and the old card is retired.
func TestNotifierRecardEditsOldCardOnlyAfterWrite(t *testing.T) {
	rc := regateRun()
	msg := store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-v1"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}}
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: msg, planCount: 2}
	fp := &fakePoster{dmChannel: "D1"}
	saw := true
	fs.onGateGen = func() { _, saw = findUpdateBlock(fp.updateBlocks, "gate-v1") }
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if saw {
		t.Fatal("the old card was edited before the write")
	}
	if _, ok := findUpdateBlock(fp.updateBlocks, "gate-v1"); !ok {
		t.Fatalf("the old card is retired after the write: %+v", fp.updateBlocks)
	}
	if _, ok := findUpdateBlock(fp.updateBlocks, "ts2"); ok {
		t.Fatal("the new card must keep its buttons")
	}
}

// The run left the gate while a claim holds the anchor: the claim is reconciled first, and a
// settled decision closes the card by the kind that landed.
func TestNotifierCloseReconcilesSubmittingClaim(t *testing.T) {
	rc := baseRun("running")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: claimedAnchor(rc.ID, time.Minute)}
	fp := &fakePoster{dmChannel: "D1"}
	cl := newFakeClaimer(fs.msg)
	cl.reconcileResult = func(*fakeClaimer) (GateReconcileResult, error) {
		fs.msg.GateTs, fs.msg.GateState = pgtype.Text{}, pgtype.Text{}
		return GateReconcileResult{Outcome: GateReconcileSettled, Row: fs.msg, ClaimKind: GateClaimReject, InputKind: "reject_plan"}, nil
	}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.SetGateClaimer(cl)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	closed, ok := findUpdateBlock(fp.updateBlocks, "gate-v1")
	if !ok || !strings.Contains(closed.sectionText, "rejected") {
		t.Fatalf("a settled claim closes the card by the input kind: %+v", fp.updateBlocks)
	}
	if len(fs.gateSet) != 0 {
		t.Fatalf("the claim settle already cleared the anchor: %+v", fs.gateSet)
	}
}

// A claim still pending at close time is left alone: no edit, no clear.
func TestNotifierCloseLeavesYoungClaim(t *testing.T) {
	rc := baseRun("running")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: claimedAnchor(rc.ID, time.Second)}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.SetGateClaimer(newFakeClaimer(fs.msg))
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	if _, ok := findUpdateBlock(fp.updateBlocks, "gate-v1"); ok || len(fs.gateSet) != 0 {
		t.Fatalf("a pending claim is never closed over: edits=%v clears=%v", fp.updateBlocks, fs.gateSet)
	}
}

// A redundant re-broadcast reconciles an OLD stuck claim (the next state event) and leaves a
// young one to its writer.
func TestNotifierRedundantEventReconcilesStaleClaimOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want int
	}{{"young", time.Second, 0}, {"stale", time.Minute, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			rc := regateRun()
			fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: claimedAnchor(rc.ID, tc.age), planCount: 1}
			fp := &fakePoster{dmChannel: "D1"}
			cl := newFakeClaimer(fs.msg)
			n := NewNotifier(fs, fp, fixedBase, nil)
			n.SetGateClaimer(cl)
			n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(cl.reconciled) != tc.want || len(fp.blocks) != 0 {
				t.Fatalf("reconciled=%d blocks=%v, want %d reconciles and no post", len(cl.reconciled), fp.blocks, tc.want)
			}
		})
	}
}

// The SQL guard and the Go predicate agree on a legacy NULL revision: it reads as 0.
func TestGateRevisionAdvancedNormalizesLegacyRevision(t *testing.T) {
	rc := baseRun("awaiting_approval")
	anchor := store.SlackRunMessage{}
	if gateRevisionAdvanced(rc, anchor) {
		t.Fatal("revision 0 against a NULL anchor is not an advance")
	}
	rc.GateRevision = 1
	if !gateRevisionAdvanced(rc, anchor) {
		t.Fatal("the first real revision advances a legacy anchor")
	}
	anchor.GateRevision = pgtype.Int8{Int64: 1, Valid: true}
	if gateRevisionAdvanced(rc, anchor) {
		t.Fatal("the same revision is not an advance")
	}
}
