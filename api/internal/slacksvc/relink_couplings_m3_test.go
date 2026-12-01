package slacksvc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 x #4847 M3: relink and gate claims serialize at the anchor. These tests drive the
// production notifier, gatekeeper, modal and question handlers over one shared anchor row (a
// liveStore with a claimer that models the claim, settle, restore and clear queries on that same
// row), so an interleaving one of them makes is what the next one reads.

// liveGateSub is a submitter whose claimer operates on e's live anchor row.
func liveGateSub(e *liveEnv) *fakeSubmitter {
	return &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID), cl: newLiveClaimer(e.ls)}
}

// postedAfter returns the gate cards and plan posts made after m.
func (e *liveEnv) postedAfter(m callMark) (plans, gates []blockCall) {
	for _, c := range e.fp.blocks[m.blocks:] {
		switch c.fallback {
		case "Plan ready for review":
			plans = append(plans, c)
		case "Plan ready for review in uzi":
			gates = append(gates, c)
		}
	}
	return plans, gates
}

// A combined relink while the run awaits approval, on the claim path: the new DM gets a fresh
// root, the plan and a gate card; a press on the old card makes no claim and submits nothing; a
// press on the new card claims, submits and settles on the new anchor, and edits only the new card.
func TestCombinedRelinkAwaitingApprovalOnTheClaimPath(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	e.n.SetGateClaimer(sub.cl)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	m := e.mark()
	e.relink("U2")
	e.state("awaiting_approval")
	row := e.assertMovedTo("D2")
	plans, gates := e.postedAfter(m)
	if len(plans) != 1 || len(gates) != 1 || plans[0].thread != row.RootTs || gates[0].thread != row.RootTs || gates[0].channel != "D2" ||
		!containsID(gates[0].actionIDs, ActionGateApprove) {
		t.Fatalf("a new plan and gate card must be posted under the new root %s: plans %+v gates %+v", row.RootTs, plans, gates)
	}
	if !row.GateTs.Valid || row.GateTs.String == old.GateTs.String || row.GateState.String != gateStateOpen || row.GateRevision.Int64 != 3 {
		t.Fatalf("the new gate must be stamped on the new anchor: %+v", row)
	}

	oldPress := gateAction(ActionGateApprove, e.rc.ID)
	oldPress.ChannelID, oldPress.MessageTS = "D1", old.GateTs.String
	g.HandleBlockAction(context.Background(), oldPress)
	if len(sub.cl.claims) != 0 || len(sub.cl.submits) != 0 {
		t.Fatalf("an old-card press must make no claim and submit nothing: %+v %+v", sub.cl.claims, sub.cl.submits)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; !strings.Contains(last.text, "superseded") {
		t.Fatalf("the old card must be refused with the superseded notice: %+v", e.fp.ephemerals)
	}

	edits := len(e.fp.updateBlocks)
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.ChannelID, press.SlackUserID, press.MessageTS = "D2", "U2", row.GateTs.String
	g.HandleBlockAction(context.Background(), press)
	if len(sub.cl.claims) != 1 || len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimApprove ||
		sub.cl.submits[0].ChannelID != "D2" || sub.cl.submits[0].RootTS != row.RootTs || sub.cl.settled != 1 {
		t.Fatalf("the new card must claim, submit and settle on the new anchor: claims %+v submits %+v", sub.cl.claims, sub.cl.submits)
	}
	if got := e.fp.updateBlocks[edits:]; len(got) != 1 || got[0].channel != "D2" || got[0].ts != row.GateTs.String || len(got[0].actionIDs) != 0 {
		t.Fatalf("only the new card is edited, button-free: %+v", got)
	}
	if e.ls.row.GateTs.Valid || e.ls.row.GateDecidedRevision.Int64 != 3 {
		t.Fatalf("the new anchor must be settled with revision 3 decided: %+v", e.ls.row)
	}
}

// questionFx is a run parked on one question with a Slack question handler over the live anchor.
type questionFx struct {
	*liveEnv
	payload runquestion.Payload
	sub     *fakeSubmitter
	qa      *QuestionActions
}

func newQuestionFx(t *testing.T) *questionFx {
	t.Helper()
	e := newLiveEnv(t, "awaiting_input")
	p := qShapes()["single"]
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	e.ls.question = raw
	e.ls.crossCheckRun = store.Run{ID: e.rc.ID, UserID: e.rc.UserID, Status: "awaiting_input", OpenQuestionID: txt(p.QuestionID)}
	sub := &fakeSubmitter{run: e.ls.crossCheckRun}
	qa := NewQuestionActions(e.ls, sub, e.fp, fixedBase, NewLimiter(), nil)
	return &questionFx{liveEnv: e, payload: p, sub: sub, qa: qa}
}

// press is the press of an option button as the card posted for the anchor carries it.
func (x *questionFx) press(t *testing.T, user, channel, ts string) {
	t.Helper()
	for _, b := range actionButtons(questionThreadBlocks(x.rc.ID, x.payload, "")) {
		if b.ActionID == "slack_q_option_1" {
			x.qa.HandleBlockAction(context.Background(), BlockAction{
				SlackUserID: user, ActionID: b.ActionID, Value: b.Value, ChannelID: channel, MessageTS: ts, TriggerID: "trig",
			})
			return
		}
	}
	t.Fatal("the question card has no option button")
}

// questionCards returns the question card posts made after m.
func (x *questionFx) questionCards(m callMark) []blockCall {
	var out []blockCall
	for _, c := range x.fp.blocks[m.blocks:] {
		if c.thread != "" && c.fallback != "Plan ready for review" && c.fallback != "Plan ready for review in uzi" {
			out = append(out, c)
		}
	}
	return out
}

// A combined relink while the run awaits input. An answered question keeps its receipt across the
// move: the replacement card renders submitted (no buttons), the receipt is read again and
// survives, and a press on it is refused as a duplicate.
func TestCombinedRelinkAwaitingInputAnsweredQuestionKeepsItsReceipt(t *testing.T) {
	x := newQuestionFx(t)
	receipt := store.AnswerSubmissionReceipt{RunID: x.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	x.ls.receipt = receipt
	x.state("awaiting_input")
	if first := x.ls.row.QuestionTs.String; first == "" {
		t.Fatalf("the question card was not recorded: %+v", x.ls.row)
	}
	asked := len(x.ls.receiptAsked)

	m := x.mark()
	x.relink("U2")
	x.state("awaiting_input")
	row := x.assertMovedTo("D2")

	cards := x.questionCards(m)
	if len(cards) != 1 || cards[0].channel != "D2" || cards[0].thread != row.RootTs || len(cards[0].actionIDs) != 0 ||
		!strings.Contains(cards[0].sectionText, "Answer submitted · Both") {
		t.Fatalf("the replacement card must render submitted under the new root: %+v", cards)
	}
	if row.QuestionID.String != "q-1" || !row.QuestionTs.Valid {
		t.Fatalf("the question must be recorded on the new anchor: %+v", row)
	}
	if x.ls.receipt != receipt || len(x.ls.receiptAsked) <= asked {
		t.Fatalf("the receipt must survive the move and be read for the new card: asked %d -> %d", asked, len(x.ls.receiptAsked))
	}

	// A press on the new card (a stale button value) is a duplicate: refused, nothing submitted.
	x.press(t, "U2", "D2", row.QuestionTs.String)
	if len(x.sub.answers) != 0 {
		t.Fatalf("a duplicate answer must not be submitted: %+v", x.sub.answers)
	}
	if last := x.fp.ephemerals[len(x.fp.ephemerals)-1]; last.text != answerAlreadyText || last.channel != "D2" {
		t.Fatalf("the duplicate must be refused as already submitted: %+v", x.fp.ephemerals)
	}
}

// An unanswered question after a relink: the old card submits nothing (the presser's DM is no
// longer the anchor's, or the card's coordinates are gone), and the new card's answer goes through
// the answer path against the new anchor's coordinates.
func TestCombinedRelinkAwaitingInputUnansweredQuestionAnswersOnTheNewCard(t *testing.T) {
	x := newQuestionFx(t)
	x.state("awaiting_input")
	old := *x.ls.row

	m := x.mark()
	x.relink("U2")
	x.state("awaiting_input")
	row := x.assertMovedTo("D2")
	cards := x.questionCards(m)
	if len(cards) != 1 || cards[0].channel != "D2" || cards[0].thread != row.RootTs || !containsID(cards[0].actionIDs, "slack_q_option_1") {
		t.Fatalf("the replacement card must be open under the new root: %+v", cards)
	}

	x.press(t, "U1", "D1", old.QuestionTs.String) // the old DM, the old card
	if last := x.fp.ephemerals[len(x.fp.ephemerals)-1]; last.text != answerWrongDMText {
		t.Fatalf("the presser's DM is no longer the anchor's: %+v", x.fp.ephemerals)
	}
	x.press(t, "U2", "D1", old.QuestionTs.String) // the new DM, the old card's coordinates
	if last := x.fp.ephemerals[len(x.fp.ephemerals)-1]; last.text != answerReplacedText {
		t.Fatalf("the old card's coordinates are no longer the anchor's: %+v", x.fp.ephemerals)
	}
	if len(x.sub.answers) != 0 {
		t.Fatalf("an old-card press must submit nothing: %+v", x.sub.answers)
	}

	x.press(t, "U2", "D2", row.QuestionTs.String)
	if len(x.sub.answers) != 1 {
		t.Fatalf("the new card must answer once: %+v", x.sub.answers)
	}
	got := x.sub.answers[0]
	if got.questionID != "q-1" || got.answers[0] != "Both" || got.opts.ChannelID != "D2" || got.opts.RootTS != row.RootTs || got.opts.QuestionTS != row.QuestionTs.String {
		t.Fatalf("the answer must carry the new anchor's coordinates: %+v", got)
	}
}

// ---- Orderings: a claim and a relink at the same anchor.

// A claim, then a relink (production ordering): an invalidated anchor counts as stale at once
// (workersvc.reconcileUnlanded), so the relink restores the unlanded claim and completes the
// replacement in the same event, carrying a fresh gate; the claimant's late write finds its claim
// gone and writes nothing. The fresh gate works.
func TestOrderingClaimThenRelinkRefusesTheStaleWriteAndRecarded(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	e.n.SetGateClaimer(sub.cl)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	var during struct{ swaps, invalidations, restored int }
	sub.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
		sub.cl.beforeSubmit = nil
		e.relink("U2")
		e.state("awaiting_approval")
		during.swaps, during.invalidations, during.restored = len(e.ls.swapped), len(e.ls.invalidated), sub.cl.restored
	}
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.MessageTS = old.GateTs.String
	m := e.mark()
	g.HandleBlockAction(context.Background(), press)

	if during.swaps != 1 || during.invalidations != 1 || during.restored != 1 {
		t.Fatalf("the unlanded claim must be restored and the replacement completed at once: %+v", during)
	}
	if len(sub.cl.landed) != 0 || sub.cl.settled != 0 {
		t.Fatalf("the late write must land nothing: landed %v settled %d", sub.cl.landed, sub.cl.settled)
	}
	row := *e.ls.row
	if row.ChannelID != "D2" || row.DeliveryInvalidatedAt.Valid || row.GateState.String != gateStateOpen || row.GateClaimID.Valid || row.GateDecidedRevision.Valid {
		t.Fatalf("the replacement must carry an open, undecided gate: %+v", row)
	}
	if _, gates := e.postedAfter(m); len(gates) != 1 || gates[0].channel != "D2" {
		t.Fatalf("the replacement must carry a fresh gate card: %+v", e.fp.blocks[m.blocks:])
	}
	press = gateAction(ActionGateApprove, e.rc.ID)
	press.ChannelID, press.SlackUserID, press.MessageTS = "D2", "U2", row.GateTs.String
	g.HandleBlockAction(context.Background(), press)
	if len(sub.cl.landed) != 1 || sub.cl.settled != 1 {
		t.Fatalf("the new card must approve: landed %v settled %d", sub.cl.landed, sub.cl.settled)
	}
}

// Fence-only variant of the claim-then-relink ordering, with an explicit held reconcile result (a
// claim the reconciler leaves alone, as for a verdict still in flight): the relink's replacement
// cannot proceed while the claim is held (the claim is reconciled first and left alone), so nothing is posted or swapped
// under it; the claim's write is then refused by the precondition on the invalidated anchor and
// the claim restored; the next event swaps and carries a fresh gate that works.
func TestOrderingHeldClaimThenRelinkFenceOnlyRefusesTheStaleWrite(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	sub.cl.reconcileResult = func(c *fakeClaimer) (GateReconcileResult, error) {
		return GateReconcileResult{Outcome: GateReconcilePending, Row: *c.cur(), ClaimKind: c.cur().GateClaimKind.String}, nil
	}
	e.n.SetGateClaimer(sub.cl)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	var during struct{ posts, swaps, invalidations int }
	sub.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
		sub.cl.beforeSubmit = nil
		m := e.mark()
		e.relink("U2")
		e.state("awaiting_approval")
		during.posts, during.swaps, during.invalidations = len(e.fp.blocks)-m.blocks, len(e.ls.swapped), len(e.ls.invalidated)
	}
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.MessageTS = old.GateTs.String
	g.HandleBlockAction(context.Background(), press)

	if during.posts != 0 || during.swaps != 0 || during.invalidations != 1 {
		t.Fatalf("a held claim must block the replacement root: %+v", during)
	}
	if len(sub.cl.landed) != 0 || sub.cl.settled != 0 || sub.cl.restored != 1 {
		t.Fatalf("the write on the invalidated anchor must write nothing and restore the claim: landed %v settled %d restored %d",
			sub.cl.landed, sub.cl.settled, sub.cl.restored)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; last.text != gatePlanReplacedText {
		t.Fatalf("the presser must be told the card was replaced: %+v", e.fp.ephemerals)
	}
	if e.ls.row.GateState.String != gateStateOpen || e.ls.row.GateClaimID.Valid || e.ls.row.GateDecidedRevision.Valid {
		t.Fatalf("the restored gate stays open and undecided: %+v", e.ls.row)
	}

	m := e.mark()
	e.state("awaiting_approval") // the next event completes the replacement
	row := *e.ls.row
	if row.ChannelID != "D2" || row.DeliveryInvalidatedAt.Valid || len(e.ls.swapped) != 1 {
		t.Fatalf("the replacement must complete on the next event: swaps %d %+v", len(e.ls.swapped), row)
	}
	if _, gates := e.postedAfter(m); len(gates) != 1 || gates[0].channel != "D2" {
		t.Fatalf("the replacement must carry a fresh gate card: %+v", e.fp.blocks[m.blocks:])
	}
	press = gateAction(ActionGateApprove, e.rc.ID)
	press.ChannelID, press.SlackUserID, press.MessageTS = "D2", "U2", row.GateTs.String
	g.HandleBlockAction(context.Background(), press)
	if len(sub.cl.landed) != 1 || sub.cl.settled != 1 {
		t.Fatalf("the new card must approve: landed %v settled %d", sub.cl.landed, sub.cl.settled)
	}
}

// A claim whose verdict committed before the relink: the relink reconciles it first, so the
// verdict is settled and its decided revision survives the swap. No actionable gate is posted for
// the decided revision, the thread work does not select it, and a later revision posts normally.
func TestOrderingCommittedClaimThenRelinkKeepsTheDecidedRevision(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	e.n.SetGateClaimer(sub.cl)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	var m callMark
	sub.cl.afterSubmit = func(*fakeClaimer, GateSubmitRequest) {
		sub.cl.afterSubmit = nil
		m = e.mark()
		e.relink("U2") // the verdict committed; the settle is still to come
		e.state("awaiting_approval")
	}
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.MessageTS = old.GateTs.String
	g.HandleBlockAction(context.Background(), press)

	row := e.assertMovedTo("D2")
	if len(sub.cl.reconciled) != 1 || len(sub.cl.landed) != 1 {
		t.Fatalf("the relink must reconcile the committed claim once: reconciled %v landed %v", sub.cl.reconciled, sub.cl.landed)
	}
	if plans, gates := e.postedAfter(m); len(plans) != 0 || len(gates) != 0 {
		t.Fatalf("no actionable gate may be posted for a decided revision: %+v %+v", plans, gates)
	}
	if row.GateTs.Valid || row.GateDecidedRevision.Int64 != 3 {
		t.Fatalf("the decided revision must survive the swap with no gate: %+v", row)
	}
	if _, edited := findUpdateBlock(e.fp.updateBlocks, old.GateTs.String); edited {
		t.Fatal("the invalidated old card must not be edited")
	}

	// Not re-selected as thread work, and the late settle of the finished claim writes nothing.
	e.n.cardThreadWork(context.Background(), e.ls.rc, *e.ls.row)
	select {
	case ev := <-e.n.ch:
		t.Fatalf("a decided revision must not be selected for thread work: %+v", ev)
	default:
	}

	// A later revision posts normally on the replacement anchor.
	m = e.mark()
	e.ls.rc.GateRevision, e.ls.planCount = 4, 2
	e.state("awaiting_approval")
	if _, gates := e.postedAfter(m); len(gates) != 1 || gates[0].channel != "D2" || e.ls.row.GateRevision.Int64 != 4 || e.ls.row.GateDecidedRevision.Int64 != 3 {
		t.Fatalf("a newer revision must be carded after the decided one: %+v / %+v", gates, e.ls.row)
	}
}

// A relink, then a claim: the relink lands between a press's anchor read and its claim; the
// claim's own fence (the old coordinates, an invalidated or replaced delivery) refuses it, and
// nothing is written.
func TestOrderingRelinkThenClaimIsRefusedByTheFence(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	sub.cl.beforeClaim = func(*fakeClaimer, GateClaimRequest) {
		sub.cl.beforeClaim = nil
		e.relink("U2")
		e.state("awaiting_approval") // the whole replacement lands first
	}
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.MessageTS = old.GateTs.String
	g.HandleBlockAction(context.Background(), press)

	row := e.assertMovedTo("D2")
	if len(sub.cl.claims) != 1 || len(sub.cl.submits) != 0 || len(sub.cl.landed) != 0 || sub.cl.settled != 0 {
		t.Fatalf("the claim must be refused and nothing written: claims %+v submits %+v", sub.cl.claims, sub.cl.submits)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; last.text != gatePlanReplacedText {
		t.Fatalf("the presser must be told the plan was replaced: %+v", e.fp.ephemerals)
	}
	if row.GateState.String != gateStateOpen || row.GateClaimID.Valid || row.GateTs.String == old.GateTs.String {
		t.Fatalf("the new card must be untouched by the refused claim: %+v", row)
	}
}

// The anchor is invalidated between the press's anchor read and its claim, and not yet swapped:
// the gate_ts and revision still match, so only the delivery_invalidated fence can refuse it.
func TestOrderingInvalidatedNotYetSwappedClaimIsRefusedByTheFence(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	sub := liveGateSub(e)
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	sub.cl.beforeClaim = func(c *fakeClaimer, _ GateClaimRequest) {
		sub.cl.beforeClaim = nil
		c.mutate(func(r *store.SlackRunMessage) {
			r.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		})
	}
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.MessageTS = old.GateTs.String
	g.HandleBlockAction(context.Background(), press)

	row := e.ls.row
	if row.GateTs.String != old.GateTs.String || anchorRevision(*row) != anchorRevision(old) {
		t.Fatalf("precondition: the gate coordinates must still match so only the fence can refuse: %+v", row)
	}
	if len(sub.cl.claims) != 1 || len(sub.cl.submits) != 0 || len(sub.cl.landed) != 0 || sub.cl.settled != 0 {
		t.Fatalf("the claim must be refused and nothing written: claims %+v submits %+v", sub.cl.claims, sub.cl.submits)
	}
	if row.GateState.String != gateStateOpen || row.GateClaimID.Valid {
		t.Fatalf("the invalidated gate must be untouched by the refused claim: %+v", row)
	}
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; last.text != gateCardReplacedText {
		t.Fatalf("the presser must be told the card was replaced: %+v", e.fp.ephemerals)
	}
}

// The press's fallback and the card text never reach a DM the owner left: a deactivated actor
// gets no async notice for a modal verdict that landed with its card edit denied.
func TestModalNoticeIsNotSentToADeactivatedActor(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.sub.currentGateRevision = 2
	e.fp.updateErr = ErrSlackBudgetDenied
	v := ViewSubmission{SlackUserID: "Uauth", CallbackID: CallbackRevise, PrivateMetadata: e.open(t), Values: reviseValues("use a pool", ""), ViewID: "V1"}
	if resp := e.m.HandleViewSubmission(context.Background(), v); !resp.isEmpty() {
		t.Fatalf("a landed verdict closes the modal: %+v", resp)
	}
	var jobs []func(context.Context)
	e.m.AfterResponse(context.Background(), v, func(job func(context.Context)) bool { jobs = append(jobs, job); return true })
	if len(jobs) != 1 {
		t.Fatalf("one notice job expected, got %d", len(jobs))
	}
	e.gs.userErr = pgx.ErrNoRows // the person was deactivated between the verdict and the notice
	jobs[0](context.Background())
	if len(e.fp.ephemerals) != 0 {
		t.Fatalf("a deactivated actor gets nothing: %+v", e.fp.ephemerals)
	}
}

// ---- onDecision: every surface that lands a decision tells the card writer.

// The Reject modal tells the card writer once when it lands; a refused submission tells nobody.
func TestRejectModalAndRefusedSubmissionOnDecision(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.sub.currentGateRevision = 2
	var decided []uuid.UUID
	e.m.SetOnDecision(func(id uuid.UUID) { decided = append(decided, id) })

	meta := e.open(t)
	if resp := e.submit(CallbackReject, meta, rejectValues("because")); !resp.isEmpty() {
		t.Fatalf("a landed reject closes the modal: %+v", resp)
	}
	if len(decided) != 1 || decided[0] != e.runID {
		t.Fatalf("a landed reject must be announced once for its run: %v", decided)
	}
	// The same modal again: refused (decided), and silent.
	wantFieldError(t, e.submit(CallbackReject, meta, rejectValues("again")), blockRejectInput, gateDecidedText)
	if len(decided) != 1 {
		t.Fatalf("a refused submission must not be announced: %v", decided)
	}
}

// The Answer modal tells the card writer once when its answer lands and publishes a refresh
// request whose slot waits for the ACK; a refused answer does neither.
func TestAnswerModalOnDecisionAndRefresh(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	var decided int
	e.qa.SetOnDecision(func(uuid.UUID) { decided++ })
	var jobs []func(context.Context)
	e.qa.SetNoticeOffer(func(job func(context.Context)) bool { jobs = append(jobs, job); return true })

	v := ViewSubmission{
		SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: e.meta(t, nil), ViewID: "V1",
		Values: vals("q0_choice", choice("1"), "q0_text", textVal("")),
	}
	if resp := e.qa.HandleViewSubmission(context.Background(), v); !resp.isEmpty() {
		t.Fatalf("a landed answer closes the modal: %+v", resp)
	}
	if decided != 1 || len(e.pub.reqs) != 1 || e.pub.reqs[0].Slot == nil {
		t.Fatalf("one decision and one refresh with a slot expected: decided %d reqs %+v", decided, e.pub.reqs)
	}
	e.pub.reqs[0].Slot.resolve(false) // the edit missed, but the modal's ACK is still to go out
	if len(jobs) != 0 {
		t.Fatalf("no notice may be sent before the ACK: %d", len(jobs))
	}
	e.qa.AfterResponse(context.Background(), v, func(job func(context.Context)) bool { jobs = append(jobs, job); return true })
	if len(jobs) != 1 {
		t.Fatalf("exactly one notice after the ACK: %d", len(jobs))
	}

	e2 := newQEnv(t, qShapes()["single"])
	var decided2 int
	e2.qa.SetOnDecision(func(uuid.UUID) { decided2++ })
	e2.sub.answerErr = ErrAnswerInvalid
	e2.submit(t, e2.meta(t, nil), vals("q0_choice", choice("1"), "q0_text", textVal("")))
	if decided2 != 0 || len(e2.pub.reqs) != 0 {
		t.Fatalf("a refused answer must announce and refresh nothing: decided %d reqs %+v", decided2, e2.pub.reqs)
	}
}

// ---- The ViewRouter forwards AfterResponse by callback id, exactly once.

func TestViewRouterForwardsAfterResponseOnceByCallbackID(t *testing.T) {
	ack := &fakeAcker{}
	revise := &afterViews{respond: func() ViewResponse { return ViewResponse{} }, ack: ack}
	other := &afterViews{respond: func() ViewResponse { return ViewResponse{} }, ack: ack}
	router := ViewRouter{callbackRevise: revise, "uzi_other": other, "uzi_plain": viewFunc(func() ViewResponse { return ViewResponse{} })}

	offer := func(func(context.Context)) bool { return true }
	router.AfterResponse(context.Background(), ViewSubmission{CallbackID: callbackRevise}, offer)
	if revise.calls() != 1 || other.calls() != 0 {
		t.Fatalf("the hook must reach exactly the routed handler once: revise %d other %d", revise.calls(), other.calls())
	}
	revise.mu.Lock()
	gotOffer := revise.offers[0]
	revise.mu.Unlock()
	if gotOffer == nil {
		t.Fatal("the offer must be forwarded")
	}
	// An unregistered callback and a handler without the capability are ignored.
	router.AfterResponse(context.Background(), ViewSubmission{CallbackID: "uzi_unknown"}, offer)
	router.AfterResponse(context.Background(), ViewSubmission{CallbackID: "uzi_plain"}, offer)
	if revise.calls() != 1 || other.calls() != 0 {
		t.Fatalf("an unrouted hook must reach nobody: revise %d other %d", revise.calls(), other.calls())
	}

	// Through the transport: the lane item calls the router's hook once, after the ACK.
	d := newDeps(t, &Interactive{Views: router})
	handleInteractive(context.Background(), ack, d, req("e1"), submitCB("U1", callbackRevise, "feedback"))
	eventually(t, "the routed hook", func() bool { return revise.calls() == 2 })
	revise.mu.Lock()
	defer revise.mu.Unlock()
	if len(revise.acksAtA) != 2 || revise.acksAtA[1] != 1 || other.calls() != 0 {
		t.Fatalf("the transport must call the hook once, after exactly 1 ACK: %+v other %d", revise.acksAtA, other.calls())
	}
}

// viewFunc is a ViewHandler with no optional capability.
type viewFunc func() ViewResponse

func (f viewFunc) HandleViewSubmission(context.Context, ViewSubmission) ViewResponse { return f() }

// ---- The question fallback after a relink.

// A question answered on the old card, then the owner relinks before the card refresh runs. With
// the question already re-rendered submitted on the replacement, the refresh counts as delivered
// and no notice goes; with the replacement not rendered yet, the notice is sent.
func TestQuestionRefreshAfterRelinkResolvesTheSlotByTheReplacement(t *testing.T) {
	run := func(t *testing.T, rerender bool) (delivered bool) {
		t.Helper()
		x := newQuestionFx(t)
		x.state("awaiting_input")
		old := *x.ls.row
		var sent int
		slot := newNoticeSlot(slotJob(), true, func(func(context.Context)) bool { sent++; return true })
		// The answer lands on the old card and its receipt exists; the owner relinks.
		x.ls.receipt = store.AnswerSubmissionReceipt{RunID: x.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
		x.relink("U2")
		if rerender {
			x.state("awaiting_input") // the replacement root and the submitted card
		} else {
			x.ls.row = &store.SlackRunMessage{RunID: x.rc.ID, ChannelID: "D2", RootTs: "new-root"} // swapped, thread work pending
		}
		x.n.handleQuestionCardUpdate(context.Background(), QuestionCardRequest{
			RunID: x.rc.ID, QuestionID: "q-1", QuestionTS: old.QuestionTs.String, Slot: slot,
		})
		return sent == 0
	}
	t.Run("rendered on the replacement", func(t *testing.T) {
		if !run(t, true) {
			t.Fatal("a replacement card showing submitted must count as delivered")
		}
	})
	t.Run("not rendered yet", func(t *testing.T) {
		if run(t, false) {
			t.Fatal("a refresh with nothing rendered must send the notice")
		}
	})
}

// PublishQuestionCard never blocks the answering handler, whatever the queue holds.
func TestPublishQuestionCardNeverBlocks(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	for len(e.n.qcardCh) < cap(e.n.qcardCh) {
		e.n.qcardCh <- QuestionCardRequest{RunID: e.rc.ID}
	}
	var sent int
	slot := newNoticeSlot(slotJob(), true, func(func(context.Context)) bool { sent++; return true })
	done := make(chan struct{})
	go func() {
		for i := 0; i < 3; i++ {
			e.n.PublishQuestionCard(QuestionCardRequest{RunID: e.rc.ID, QuestionID: "q-1", Slot: slot})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PublishQuestionCard blocked on a full queue")
	}
	if sent != 1 {
		t.Fatalf("a dropped request resolves its slot as not delivered, once: sent %d", sent)
	}
}

// ---- Recovery fences (the card writer's thread work and the drain it feeds).

// A legacy anchor with a NULL stored revision at generation 1, and a run now gated at revision 1
// at that same generation: the thread work selects it, the drain re-cards it (the prior card is
// retired), and the new card is claimable at revision 1.
func TestRecoveryNullRevisionAtTheSameGenerationIsRecarded(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	oldTs := e.row().GateTs.String
	e.row().GateRevision = pgtype.Int8{} // a card stamped before revisions existed
	e.rc().GateRevision = 1

	e.n.cardThreadWork(context.Background(), *e.rc(), *e.row())
	select {
	case ev := <-e.n.ch:
		if !ev.reconcile {
			t.Fatalf("a thread reconcile expected: %+v", ev)
		}
		e.n.handle(context.Background(), ev)
	default:
		t.Fatal("a NULL revision under revision 1 must be selected as thread work")
	}
	row := e.row()
	if !row.GateTs.Valid || row.GateTs.String == oldTs || row.GateRevision.Int64 != 1 || row.GateGeneration.Int32 != 1 || row.GateState.String != gateStateOpen {
		t.Fatalf("the gate must be re-carded at revision 1 on the same generation: %+v", row)
	}
	if edit, ok := findUpdateBlock(e.fp.updateBlocks, oldTs); !ok || len(edit.actionIDs) != 0 {
		t.Fatalf("the prior card must be retired button-free: %+v", e.fp.updateBlocks)
	}
	cl := newLiveClaimer(e.cl.liveStore)
	if _, won, err := cl.ClaimGate(context.Background(), GateClaimRequest{
		RunID: e.id, GateTS: row.GateTs.String, GateRevision: 1, ChannelID: row.ChannelID, RootTS: row.RootTs,
		Kind: GateClaimApprove, Allowed: []string{gateStateOpen}, ClaimID: uuid.New(),
	}); err != nil || !won {
		t.Fatalf("the re-carded gate must be claimable at revision 1: won=%v err=%v", won, err)
	}
}

// A stale submitting claim at the current revision, with no other change: the thread work selects
// it (a claimer is wired), and the drain reconciles it: settled when its input was written,
// restored when not.
func TestRecoveryStaleSubmittingClaimIsReconciled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		landed  bool
		state   string
		decided bool
	}{
		{"input written: settled", true, "", true},
		{"nothing written: restored", false, gateStateOpen, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "awaiting_approval")
			e.withPlan()
			e.steady("awaiting_approval")
			cl := newLiveClaimer(e.cl.liveStore)
			e.n.SetGateClaimer(cl)
			claimID := uuid.New()
			r := e.row()
			r.GateState = txt(gateStateSubmitting)
			r.GateClaimKind, r.GateClaimPriorState = txt(GateClaimApprove), txt(gateStateOpen)
			r.GateClaimID = pgtype.UUID{Bytes: claimID, Valid: true}
			r.GateClaimedAt = pgtype.Timestamptz{Time: e.clk.now().Add(-2 * gateClaimStaleAfter), Valid: true}
			if tc.landed {
				cl.landed[claimID] = "approve_plan"
			}
			gateTs := r.GateTs.String

			e.n.cardThreadWork(context.Background(), *e.rc(), *e.row())
			select {
			case ev := <-e.n.ch:
				e.n.handle(context.Background(), ev)
			default:
				t.Fatal("a stale claim must be selected as thread work")
			}
			if len(cl.reconciled) != 1 || cl.reconciled[0] != claimID {
				t.Fatalf("the stale claim must be reconciled once by its id: %v", cl.reconciled)
			}
			row := e.row()
			if row.GateState.String != tc.state || row.GateClaimID.Valid || row.GateDecidedRevision.Valid != tc.decided {
				t.Fatalf("outcome: %+v", row)
			}
			edit, edited := findUpdateBlock(e.fp.updateBlocks, gateTs)
			if tc.landed != edited || (edited && (len(edit.actionIDs) != 0 || !strings.Contains(edit.sectionText, "approved"))) {
				t.Fatalf("a settled claim edits its card to the verdict; a restored one does not: edited=%v %+v", edited, edit)
			}
		})
	}
}

// ---- Close repair: the pending close of a gate the run came back to.

// closeRepairEnv is a carded awaiting_approval run with its gate closed by a state event but the
// clear not made (the pending flag set), ready for the run to come back to awaiting_approval.
func closeRepairEnv(t *testing.T) (*writerCardEnv, string) {
	t.Helper()
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	ts := e.row().GateTs.String
	e.row().GateClosePending = true
	return e, ts
}

func (e *writerCardEnv) backToApproval() {
	e.rc().Status = "awaiting_approval"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
}

func editsAt(e *writerCardEnv, ts string) []updateBlockCall {
	var out []updateBlockCall
	for _, c := range e.fp.updateBlocks {
		if c.ts == ts {
			out = append(out, c)
		}
	}
	return out
}

// The close edit was accepted by Slack but the clear never landed, then the run returned to the
// same gate: the card is edited back to the open gate (buttons restored) and only then is the
// pending flag cleared.
func TestCloseRepairAcceptedBeforeClearThenReturn(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.cl.forceMiss = "ClearSlackRunGateIf" // the edit lands, the clear is lost
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if got := editsAt(e, gateTs); len(got) != 1 || len(got[0].actionIDs) != 0 || !e.row().GateClosePending || !e.row().GateTs.Valid {
		t.Fatalf("the close edit must have landed with the gate and flag kept: %+v %+v", got, e.row())
	}

	e.cl.forceMiss = ""
	e.backToApproval()
	got := editsAt(e, gateTs)
	if len(got) != 2 || !containsID(got[1].actionIDs, ActionGateApprove) {
		t.Fatalf("the card must be edited back to the open gate: %+v", got)
	}
	if e.row().GateClosePending || e.row().GateTs.String != gateTs || e.row().GateState.String != gateStateOpen {
		t.Fatalf("the flag is cleared and the gate stays the same open gate: %+v", e.row())
	}
}

// A transient failure of the edit back keeps the flag and the gate for a later pass.
func TestCloseRepairTransientFailureKeepsTheFlag(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return &slack.RateLimitedError{RetryAfter: time.Minute}
		}
		return nil
	}
	posts := len(e.fp.blocks)
	e.backToApproval()
	if len(editsAt(e, gateTs)) != 1 || !e.row().GateClosePending || e.row().GateTs.String != gateTs {
		t.Fatalf("a failed repair keeps the flag and the gate: %+v", e.row())
	}
	if len(e.fp.blocks) != posts {
		t.Fatalf("nothing is posted while the repair may still succeed: %+v", e.fp.blocks[posts:])
	}
}

// A permanent failure of the edit back resets the gate: a fresh gate is posted for the revision
// and is claimable; the old card's press is refused. An older decided revision neither suppresses
// the fresh gate nor is lost by the reset.
func TestCloseRepairPermanentFailureResetsAndRepostsAClaimableGate(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	e.row().GateDecidedRevision = pgtype.Int8{Int64: 2, Valid: true}
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return slack.SlackErrorResponse{Err: "message_not_found"}
		}
		return nil
	}
	m := len(e.fp.blocks)
	e.backToApproval()

	row := e.row()
	if !row.GateTs.Valid || row.GateTs.String == gateTs || row.GateClosePending || row.GateState.String != gateStateOpen || row.GateRevision.Int64 != 3 {
		t.Fatalf("a fresh open gate must replace the unrecoverable card: %+v", row)
	}
	if row.GateDecidedRevision.Int64 != 2 {
		t.Fatalf("the reset must keep the decided revision: %+v", row)
	}
	var gates int
	for _, c := range e.fp.blocks[m:] {
		if isGateCard(c) && c.thread == row.RootTs {
			gates++
		}
	}
	if gates != 1 {
		t.Fatalf("one fresh gate card must be posted: %+v", e.fp.blocks[m:])
	}

	sub := &fakeSubmitter{run: awaitingRun(e.id, e.cl.user.ID), cl: newLiveClaimer(e.cl.liveStore)}
	g := NewGatekeeper(e.cl, sub, e.fp, nil)
	old := gateAction(ActionGateApprove, e.id)
	old.MessageTS = gateTs
	g.HandleBlockAction(context.Background(), old)
	if len(sub.cl.claims) != 0 || len(sub.cl.submits) != 0 {
		t.Fatalf("a press on the replaced card must make no claim: %+v", sub.cl.claims)
	}
	fresh := gateAction(ActionGateApprove, e.id)
	fresh.MessageTS = row.GateTs.String
	g.HandleBlockAction(context.Background(), fresh)
	if len(sub.cl.submits) != 1 || sub.cl.settled != 1 {
		t.Fatalf("the fresh gate must be claimable and settle: %+v settled %d", sub.cl.submits, sub.cl.settled)
	}
}

// A gate whose revision was already decided stays closed: no edit back, only the flag is cleared,
// nothing is posted, and the thread work does not select it again.
func TestCloseRepairDecidedRevisionLeavesTheCardClosed(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	e.row().GateDecidedRevision = pgtype.Int8{Int64: 3, Valid: true}
	posts := len(e.fp.blocks)
	e.backToApproval()

	if len(editsAt(e, gateTs)) != 0 || len(e.fp.blocks) != posts {
		t.Fatalf("a decided gate must be neither re-opened nor re-posted: edits %+v posts %+v", editsAt(e, gateTs), e.fp.blocks[posts:])
	}
	if e.row().GateClosePending {
		t.Fatalf("the pending flag must be cleared: %+v", e.row())
	}
	e.n.cardThreadWork(context.Background(), *e.rc(), *e.row())
	select {
	case ev := <-e.n.ch:
		t.Fatalf("a decided gate must not be selected again: %+v", ev)
	default:
	}
}

// ---- sweepCards after a swap.

// A crash between the swap and the re-post leaves an anchor with no gate at awaiting_approval; the
// sweep's thread work has the drain post the plan and the gate on the new root. A crash between
// the invalidation and the swap is the card pass's: it replaces the root, and the move hands the
// thread work to the drain the same way.
func TestSweepCardsRepostsTheGateAfterASwap(t *testing.T) {
	t.Run("swapped anchor without a gate", func(t *testing.T) {
		e := newWriterCardEnv(t, "awaiting_approval")
		e.withPlan()
		e.steady("awaiting_approval")
		e.cl.row = &store.SlackRunMessage{ // as SwapSlackRunAnchor leaves it
			RunID: e.id, ChannelID: "D1", RootTs: "swapped-root", CardFingerprint: e.row().CardFingerprint,
			CardSeq: e.row().CardSeq, CardRenderedStatus: e.row().CardRenderedStatus,
		}
		sw := e.withSweep()
		sw.queue(e.claimRow("awaiting_approval", false, true, false))
		m := len(e.fp.blocks)
		e.sweep()
		e.settle()

		if sw.claims != 1 || !e.row().GateTs.Valid || e.row().GateRevision.Int64 != 3 {
			t.Fatalf("the sweep must have the gate re-posted on the swapped anchor: claims %d %+v", sw.claims, e.row())
		}
		var plan, gate bool
		for _, c := range e.fp.blocks[m:] {
			plan = plan || (c.fallback == "Plan ready for review" && c.thread == "swapped-root")
			gate = gate || (isGateCard(c) && c.thread == "swapped-root")
		}
		if !plan || !gate {
			t.Fatalf("plan=%v gate=%v: %+v", plan, gate, e.fp.blocks[m:])
		}
	})
	t.Run("invalidated anchor", func(t *testing.T) {
		e := newWriterCardEnv(t, "awaiting_approval")
		e.withPlan()
		e.steady("awaiting_approval")
		e.cl.row.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: e.clk.now(), Valid: true}
		sw := e.withSweep()
		sw.queue(e.claimRow("awaiting_approval", false, false, true))
		old := e.row().RootTs
		e.sweep()
		e.settle()

		row := e.row()
		if row.RootTs == old || row.DeliveryInvalidatedAt.Valid || !row.GateTs.Valid || row.GateState.String != gateStateOpen {
			t.Fatalf("the invalidated anchor must be replaced and carry a gate again: %+v", row)
		}
		var gate bool
		for _, c := range e.fp.blocks {
			gate = gate || (isGateCard(c) && c.thread == row.RootTs)
		}
		if !gate {
			t.Fatalf("a gate card must be posted under the new root: %+v", e.fp.blocks)
		}
	})
}
