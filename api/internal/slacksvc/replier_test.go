package slacksvc

import (
	"context"

	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeReplierStore records the replier's confirmed-user lookups, anchor lookups,
// and gate writes.
type fakeReplierStore struct {
	user      store.User
	userErr   error
	anchor    store.SlackRunMessage
	anchorErr error

	// cl, when set, owns the live anchor: both anchor reads serve its row.
	cl *fakeClaimer
	// staleByRoot, when set, is what the by-root read returns instead: a handler that read the
	// anchor before another decision claimed it (both are past their initial reads).
	staleByRoot *store.SlackRunMessage

	mu sync.Mutex

	// PRD #191 M2: chat anchor inserts.
	chatAnchors   []store.InsertSlackChatAnchorParams
	chatAnchorErr error
}

func (f *fakeReplierStore) GetConfirmedUserBySlackID(context.Context, pgtype.Text) (store.User, error) {
	return f.user, f.userErr
}
func (f *fakeReplierStore) GetSlackRunMessageByRoot(context.Context, store.GetSlackRunMessageByRootParams) (store.SlackRunMessage, error) {
	if f.staleByRoot != nil {
		return *f.staleByRoot, nil
	}
	if f.cl != nil && f.anchorErr == nil {
		return f.cl.Anchor(), nil
	}
	return f.anchor, f.anchorErr
}
func (f *fakeReplierStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	if f.cl != nil && f.anchorErr == nil {
		return f.cl.Anchor(), nil
	}
	return f.anchor, f.anchorErr
}

// wireClaims gives the replier store and the submitter one claimer over the store's anchor.
func (f *fakeReplierStore) wireClaims(sub *fakeSubmitter) *fakeClaimer {
	f.cl = newFakeClaimer(f.anchor)
	sub.cl = f.cl
	return f.cl
}
func (f *fakeReplierStore) InsertSlackChatAnchor(_ context.Context, arg store.InsertSlackChatAnchorParams) (store.SlackRunMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chatAnchors = append(f.chatAnchors, arg)
	if f.chatAnchorErr != nil {
		return store.SlackRunMessage{}, f.chatAnchorErr
	}
	return store.SlackRunMessage{RunID: arg.RunID, ChannelID: arg.ChannelID, RootTs: arg.RootTs, StatusTs: arg.StatusTs}, nil
}
func reply(text string) MessageReply {
	return MessageReply{SlackUserID: "Uauth", ChannelID: "D1", ThreadTS: "root1", MessageTS: "reply1", Text: text}
}

func anchorRow(runID uuid.UUID, gateState string) store.SlackRunMessage {
	m := store.SlackRunMessage{RunID: runID, ChannelID: "D1", RootTs: "root1"}
	if gateState != "" {
		m.GateTs = pgtype.Text{String: "gate1", Valid: true}
		m.GateState = pgtype.Text{String: gateState, Valid: true}
	}
	return m
}

func liveRun(runID, userID uuid.UUID, status string) store.Run {
	return store.Run{ID: runID, UserID: userID, Status: status}
}

// replierEnv is a Replier over one claimer: the anchor the store serves is the one the claim
// mutates, so a claim one reply makes is what the next handler reads.
type replierEnv struct {
	runID uuid.UUID
	user  store.User
	fs    *fakeReplierStore
	sub   *fakeSubmitter
	fp    *fakePoster
	cl    *fakeClaimer
	r     *Replier
}

func newReplierEnv(t *testing.T, anchor func(uuid.UUID) store.SlackRunMessage) *replierEnv {
	t.Helper()
	e := &replierEnv{runID: uuid.New(), user: store.User{ID: uuid.New()}, fp: &fakePoster{}}
	e.fs = &fakeReplierStore{user: e.user, anchor: anchor(e.runID)}
	e.sub = &fakeSubmitter{run: awaitingRun(e.runID, e.user.ID)}
	e.cl = e.fs.wireClaims(e.sub)
	e.r = NewReplier(e.fs, e.sub, e.fp, nil)
	return e
}

func (e *replierEnv) say(text string) { e.r.HandleMessage(context.Background(), reply(text)) }

func pendingAnchor(state string) func(uuid.UUID) store.SlackRunMessage {
	return func(id uuid.UUID) store.SlackRunMessage { return anchorRow(id, state) }
}

// A reply while the LEGACY gate is reject-pending IS the reasoned rejection: it claims the gate
// from reject_pending, submits the claimed reject with the reply text, settles, resolves the card
// button-free, acks, and never echoes the reason back to Slack.
func TestReplierRejectPendingSubmitsReasonedReject(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRejectPending))
	e.say("wrong approach, use pgx")

	if len(e.cl.claims) != 1 || e.cl.claims[0].Kind != GateClaimReject || strings.Join(e.cl.claims[0].Allowed, ",") != gateStateRejectPending {
		t.Fatalf("a legacy reject reply must claim a reject from {reject_pending}: %+v", e.cl.claims)
	}
	if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimReject || e.cl.submits[0].Body != "wrong approach, use pgx" ||
		e.cl.submits[0].UserID != e.user.ID || e.cl.submits[0].RunID != e.runID || e.cl.submits[0].ClaimID != e.cl.claims[0].ClaimID {
		t.Fatalf("reject-pending reply must submit the claimed reject with the reason: %+v", e.cl.submits)
	}
	assertNoLegacyGateVerdict(t, e.sub)
	if len(e.fp.updateBlocks) != 1 || len(e.fp.updateBlocks[0].actionIDs) != 0 || e.fp.updateBlocks[0].ts != "gate1" {
		t.Fatalf("gate must be edited button-free: %+v", e.fp.updateBlocks)
	}
	if strings.Contains(e.fp.updateBlocks[0].sectionText, "wrong approach") {
		t.Fatalf("the rejection reason must NOT be echoed back to Slack: %q", e.fp.updateBlocks[0].sectionText)
	}
	if a := e.cl.Anchor(); a.GateTs.Valid || a.GateClaimID.Valid {
		t.Fatalf("gate anchor must be settled: %+v", a)
	}
	if len(e.fp.reactions) != 1 || e.fp.reactions[0].ts != "reply1" || e.fp.reactions[0].emoji != ackReaction {
		t.Fatalf("accepted reply must get a ✅ ack: %+v", e.fp.reactions)
	}
}

// A reply arriving in the reject-pending window AFTER the run already left the
// gate (resolved from another surface, anchor not yet cleared by the notifier)
// must NOT submit a stale reject_plan — the run.Status guard makes it fall through
// to follow_up on a still-live run.
func TestReplierRejectPendingStaleRunFallsThroughToFollowUp(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, gateStateRejectPending)} // stale reject-pending anchor
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}                        // run already moved on
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("late rejection reason"))

	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" || sub.submitted[0].body != "late rejection reason" {
		t.Fatalf("a stale reject-pending reply on a running run must fall through to follow_up, not reject_plan: %+v", sub.submitted)
	}
	if len(fp.updateBlocks) != 0 {
		t.Fatalf("a stale reply must not resolve the gate: edits=%v", fp.updateBlocks)
	}
	if len(fp.reactions) != 1 {
		t.Fatalf("the fallen-through follow_up should still be acked: %+v", fp.reactions)
	}
}

// Same race but the run already finished: falls through to the finished ephemeral,
// still no stale reject_plan.
func TestReplierRejectPendingStaleTerminalRunIsFinished(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, gateStateRejectPending)}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "completed")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("late rejection reason"))

	if len(sub.submitted) != 0 {
		t.Fatalf("a stale reject-pending reply on a finished run must not submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "already finished") {
		t.Fatalf("stale reject-pending on a terminal run → finished ephemeral: %+v", fp.ephemerals)
	}
}

// A reply to an interactive task PARKED in awaiting_followup (PRD #517) is that follow-up:
// it submits a `follow_up` steering input (which resumes the parked run) and is acked. It
// must NOT go through the answer path (there is no clarification question) — that is the
// discriminating half from awaiting_input. Reddening mutation: remove the awaiting_followup
// arm from the reply switch → it still submits follow_up via the default, so this test
// stays green; its value is pinning that awaiting_followup routes to follow_up (an answer/
// nudge/finished disposition would fail it) rather than proving the arm's existence.
func TestReplierAwaitingFollowupSubmitsFollowUp(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "awaiting_followup")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("now add the integration test"))

	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" || sub.submitted[0].body != "now add the integration test" {
		t.Fatalf("a reply to an awaiting_followup park must submit follow_up to resume it: %+v", sub.submitted)
	}
	if len(sub.answers) != 0 {
		t.Fatalf("an awaiting_followup reply must NOT go through the answer path (no clarification question): %+v", sub.answers)
	}
	if len(fp.reactions) != 1 || fp.reactions[0].emoji != ackReaction {
		t.Fatalf("an accepted follow-up must be acked: %+v", fp.reactions)
	}
	if len(fp.ephemerals) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("an awaiting_followup reply must not ephemeral or touch the gate: eph=%v edits=%v", fp.ephemerals, fp.updateBlocks)
	}
}

// A reply on a live run with no open gate becomes a follow_up.
func TestReplierLiveRunSubmitsFollowUp(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("also update the docs"))

	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" || sub.submitted[0].body != "also update the docs" {
		t.Fatalf("a live-run reply must submit follow_up: %+v", sub.submitted)
	}
	if len(fp.reactions) != 1 {
		t.Fatalf("a follow_up must get a ✅ ack: %+v", fp.reactions)
	}
	if len(fp.ephemerals) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a live-run reply must not ephemeral or touch the gate: eph=%v edits=%v", fp.ephemerals, fp.updateBlocks)
	}
}

// With a pending steer armed for (channel, thread, user), a thread reply is submitted as
// a follow_up to the pending's TARGET run via SteerRunFromCard — NOT as a chat turn on
// the anchored chat run, and NOT as a follow_up on the anchored run. The reply is acked.
func TestReplierSteerPendingSubmitsToTarget(t *testing.T) {
	user := store.User{ID: uuid.New()}
	targetRun := uuid.New()
	// The anchor at this thread is the CHAT run (the steer card lives in the chat thread);
	// the interception must beat the chat-turn arm and route to the target instead.
	chatRun := uuid.New()
	fs := &fakeReplierStore{
		user:   user,
		anchor: store.SlackRunMessage{RunID: chatRun, ChannelID: "D1", RootTs: "root1"},
	}
	sub := &fakeSubmitter{run: store.Run{ID: chatRun, UserID: user.ID, Kind: runkind.Chat, Status: "running"}}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	steer := NewSteerPendings()
	steer.Arm("D1", "root1", targetRun, user.ID)
	r.SetSteerPending(steer)

	r.HandleMessage(context.Background(), reply("focus on the auth path"))

	if len(sub.steers) != 1 || sub.steers[0].runID != targetRun || sub.steers[0].message != "focus on the auth path" || sub.steers[0].userID != user.ID {
		t.Fatalf("the reply must steer the TARGET run: %+v", sub.steers)
	}
	if len(sub.chatTurns) != 0 {
		t.Errorf("a steer reply must NOT become a chat turn, got %+v", sub.chatTurns)
	}
	if len(sub.submitted) != 0 {
		t.Errorf("a steer reply must NOT submit a follow_up on the anchor, got %+v", sub.submitted)
	}
	if len(fp.reactions) != 1 {
		t.Fatalf("a consumed steer must get a ✅ ack: %+v", fp.reactions)
	}
	if _, ok := steer.Take("D1", "root1", user.ID); ok {
		t.Errorf("the pending must have been consumed (one-shot)")
	}
}

// A steer whose target is a chat run is refused by the service (ErrChatInputNotAllowed →
// the adapter's "issue runs" message); the replier surfaces it as an ephemeral, no ack.
func TestReplierSteerChatTargetSurfacesMessage(t *testing.T) {
	user := store.User{ID: uuid.New()}
	targetRun := uuid.New()
	fs := &fakeReplierStore{user: user, anchor: store.SlackRunMessage{RunID: uuid.New(), ChannelID: "D1", RootTs: "root1"}}
	sub := &fakeSubmitter{
		run:      store.Run{ID: targetRun, UserID: user.ID, Kind: runkind.Chat, Status: "running"},
		steerErr: errors.New("Steering applies to issue runs, not chats — reply in the chat itself to continue it."),
	}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	steer := NewSteerPendings()
	steer.Arm("D1", "root1", targetRun, user.ID)
	r.SetSteerPending(steer)

	r.HandleMessage(context.Background(), reply("do the thing"))

	if len(fp.reactions) != 0 {
		t.Errorf("a refused steer must not be acked, got %+v", fp.reactions)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(fp.ephemerals[0].text, "issue runs") {
		t.Fatalf("want the 'issue runs' message as an ephemeral, got %+v", fp.ephemerals)
	}
}

// With no live pending, a reply falls through to normal handling (a live-run follow_up on
// the anchor), untouched by the steer path.
func TestReplierNoPendingFallsThrough(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	r.SetSteerPending(NewSteerPendings()) // empty registry

	r.HandleMessage(context.Background(), reply("also update the docs"))

	if len(sub.steers) != 0 {
		t.Errorf("no pending must mean no steer submission, got %+v", sub.steers)
	}
	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" {
		t.Fatalf("the reply must fall through to a normal follow_up: %+v", sub.submitted)
	}
}

// An expired pending is not consumed — the reply falls through to normal handling.
func TestReplierExpiredPendingFallsThrough(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	now := time.Now()
	steer := NewSteerPendings()
	steer.now = func() time.Time { return now }
	steer.Arm("D1", "root1", uuid.New(), user.ID)
	now = now.Add(steerPendingTTL + time.Second) // the pending has since expired
	r.SetSteerPending(steer)

	r.HandleMessage(context.Background(), reply("late instruction"))

	if len(sub.steers) != 0 {
		t.Errorf("an expired pending must not steer, got %+v", sub.steers)
	}
	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" {
		t.Fatalf("an expired pending must fall through to a normal follow_up: %+v", sub.submitted)
	}
}

// A pending armed for a DIFFERENT user is not consumed by this user's reply — it falls
// through, and the pending stays armed for its real requester.
func TestReplierSteerWrongUserDoesNotConsume(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	steer := NewSteerPendings()
	other := uuid.New()
	steer.Arm("D1", "root1", uuid.New(), other) // armed for someone else
	r.SetSteerPending(steer)

	r.HandleMessage(context.Background(), reply("not mine to steer"))

	if len(sub.steers) != 0 {
		t.Errorf("a wrong-user reply must not steer, got %+v", sub.steers)
	}
	if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" {
		t.Fatalf("a wrong-user reply must fall through to a normal follow_up: %+v", sub.submitted)
	}
	if _, ok := steer.Take("D1", "root1", other); !ok {
		t.Errorf("the pending must remain armed for its real requester")
	}
}

// A scrub-to-empty reply does NOT consume the pending — it stays armed for the real
// instruction (PRD "an empty reply is a no-op").
func TestReplierEmptySteerReplyLeavesPendingArmed(t *testing.T) {
	user := store.User{ID: uuid.New()}
	targetRun := uuid.New()
	// No anchor at this thread, so once the empty reply skips the steer branch it resolves
	// to nothing and returns — isolating the "pending untouched" assertion.
	fs := &fakeReplierStore{user: user, anchorErr: pgx.ErrNoRows}
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)
	steer := NewSteerPendings()
	steer.Arm("D1", "root1", targetRun, user.ID)
	r.SetSteerPending(steer)

	r.HandleMessage(context.Background(), reply("   ")) // whitespace → boundReply ""

	if len(sub.steers) != 0 {
		t.Errorf("an empty reply must not steer, got %+v", sub.steers)
	}
	got, ok := steer.Take("D1", "root1", user.ID)
	if !ok || got != targetRun {
		t.Fatalf("an empty reply must leave the pending armed: got=%v ok=%v", got, ok)
	}
}

// A bare reply while the gate is OPEN (not pending) is nudged with the form-based copy and
// submits nothing: no claim, no verdict, no ack (R12).
func TestReplierOpenGateNudges(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateOpen))
	e.say("please approve")

	if len(e.sub.submitted) != 0 || len(e.cl.claims) != 0 || len(e.cl.submits) != 0 || len(e.fp.reactions) != 0 {
		t.Fatalf("a bare reply during an open gate must not claim, submit or ack: %+v %+v %v", e.sub.submitted, e.cl.claims, e.fp.reactions)
	}
	const want = "The plan gate takes Approve, Request changes, or Reject — a bare reply isn't a verdict. " +
		"Press Request changes or Reject to open a form, or open the run in uzi."
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != want {
		t.Fatalf("an open-gate reply must get the exact form-based nudge: %+v", e.fp.ephemerals)
	}
	if e.cl.Anchor().GateState.String != gateStateOpen {
		t.Fatal("a reply must never move the gate out of open")
	}
}

// A reply while the LEGACY gate is revise-pending IS the revision feedback: it claims the gate
// from revise_pending BEFORE submitting, submits the claimed revise with the reply text, acks, and
// edits the message to a neutral "Revising…". The settle clears gate_ts without resolving the
// run's gate; the next plan version re-gates.
func TestReplierRevisePendingSubmitsRevise(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	e.say("use a worker pool instead")

	if len(e.cl.claims) != 1 || e.cl.claims[0].Kind != GateClaimRevise || strings.Join(e.cl.claims[0].Allowed, ",") != gateStateRevisePending {
		t.Fatalf("a legacy revise reply must claim a revise from {revise_pending}: %+v", e.cl.claims)
	}
	if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimRevise || e.cl.submits[0].Body != "use a worker pool instead" ||
		e.cl.submits[0].UserID != e.user.ID || e.cl.submits[0].RunID != e.runID || e.cl.submits[0].ClaimID == uuid.Nil {
		t.Fatalf("revise-pending reply must submit the claimed revise with the feedback: %+v", e.cl.submits)
	}
	assertNoLegacyGateVerdict(t, e.sub)
	if a := e.cl.Anchor(); a.GateTs.Valid || a.GateState.Valid || a.GateClaimID.Valid {
		t.Fatalf("the settle must clear gate_ts and gate_state and the claim: %+v", a)
	}
	if len(e.fp.updateBlocks) != 1 || len(e.fp.updateBlocks[0].actionIDs) != 0 ||
		!strings.Contains(strings.ToLower(e.fp.updateBlocks[0].sectionText), "revising") {
		t.Fatalf("gate message must be edited to a neutral 'Revising…' state: %+v", e.fp.updateBlocks)
	}
	if strings.Contains(e.fp.updateBlocks[0].sectionText, "worker pool") {
		t.Fatalf("the feedback must NOT be echoed back to Slack: %q", e.fp.updateBlocks[0].sectionText)
	}
	if len(e.fp.reactions) != 1 {
		t.Fatalf("an accepted revise reply must get a ✅ ack: %+v", e.fp.reactions)
	}
}

// Two revise-pending replies that are both past their initial reads when the first one's write
// is in flight: exactly ONE revise is submitted, and the loser is told a decision is being sent,
// never the open-gate nudge and never a second submit (PRD #41 Decision 10c single-winner, now the
// shared claim).
func TestReplierRevisePendingSingleWinner(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	pre := e.cl.Anchor()
	e.cl.beforeSubmit = func(_ *fakeClaimer, _ GateSubmitRequest) {
		e.cl.beforeSubmit = nil
		e.fs.staleByRoot = &pre // the second reply read the anchor before the first claimed it
		defer func() { e.fs.staleByRoot = nil }()
		e.r.HandleMessage(context.Background(), MessageReply{
			SlackUserID: "Uauth", ChannelID: "D1", ThreadTS: "root1", MessageTS: "reply2", Text: "second feedback"})
	}
	e.say("first feedback")

	if len(e.cl.submits) != 1 || e.cl.submits[0].Body != "first feedback" {
		t.Fatalf("exactly one revise must be submitted (the claim winner): %+v", e.cl.submits)
	}
	if len(e.cl.claims) != 2 {
		t.Fatalf("both replies must attempt the claim: %+v", e.cl.claims)
	}
	if len(e.fp.reactions) != 1 || e.fp.reactions[0].ts != "reply1" {
		t.Fatalf("only the winning reply is acked: %+v", e.fp.reactions)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText || strings.Contains(e.fp.ephemerals[0].text, "bare reply") {
		t.Fatalf("the claim loser must be told a decision is being sent, not nudged: %+v", e.fp.ephemerals)
	}
}

// A second legacy reply AFTER the first landed finds a settled anchor (gate_ts cleared): it is a
// normal open-gate reply, so it is nudged and submits nothing.
func TestReplierRevisePendingSecondReplyAfterSettle(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	e.say("first feedback")
	e.say("second feedback")
	if len(e.cl.submits) != 1 || len(e.fp.reactions) != 1 {
		t.Fatalf("one revise only: submits=%+v acks=%+v", e.cl.submits, e.fp.reactions)
	}
}

// Hitting the server-side revision cap: the claimed write is refused with ErrReviseCapReached
// before COMMIT, the claim is restored (the legacy pending state returns), the card is edited with
// the exact cap copy only because the restore wrote, the reply is NOT acked, and the user is told
// the limit was reached (PRD #41).
func TestReplierRevisePendingCapReached(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	e.cl.submitErr = notWritten(ErrReviseCapReached)
	e.say("one more change please")

	if len(e.fp.reactions) != 0 {
		t.Fatalf("a cap-refused revise must NOT be acked: %+v", e.fp.reactions)
	}
	if a := e.cl.Anchor(); a.GateState.String != gateStateRevisePending || a.GateClaimID.Valid || e.cl.restored != 1 {
		t.Fatalf("the cap failure must restore the legacy pending state: %+v", a)
	}
	if len(e.fp.updateBlocks) != 1 || e.fp.updateBlocks[0].sectionText != "🔁 Revision limit reached — approve or reject this plan in uzi." {
		t.Fatalf("the card must carry the exact cap copy: %+v", e.fp.updateBlocks)
	}
	if len(e.fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(e.fp.ephemerals[0].text), "limit") {
		t.Fatalf("a cap-refused revise must tell the user the limit was reached: %+v", e.fp.ephemerals)
	}
}

// Legacy replies compete with the Reject-without-reason button on a reject_pending card: at most
// ONE reject is submitted, whichever order the two arrive in (R4). Both handlers are past their
// initial reads when the first one's write is in flight.
func TestReplierAndNoReasonPressAtMostOneReject(t *testing.T) {
	reasonFirst := func(t *testing.T) {
		e := newReplierEnv(t, pendingAnchor(gateStateRejectPending))
		gs := &fakeGateStore{user: e.user, cl: e.cl}
		g := NewGatekeeper(gs, e.sub, e.fp, nil)
		e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
			e.cl.beforeSubmit = nil
			g.HandleBlockAction(context.Background(), pressOn("gate1", ActionGateRejectNoReason, e.runID))
		}
		e.say("because of the schema")
		if len(e.cl.submits) != 1 || e.cl.submits[0].Body != "because of the schema" {
			t.Fatalf("exactly the reason reply must be submitted: %+v", e.cl.submits)
		}
		if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText {
			t.Fatalf("the button loser must be told a decision is being sent: %+v", e.fp.ephemerals)
		}
	}
	pressFirst := func(t *testing.T) {
		e := newReplierEnv(t, pendingAnchor(gateStateRejectPending))
		gs := &fakeGateStore{user: e.user, cl: e.cl}
		g := NewGatekeeper(gs, e.sub, e.fp, nil)
		pre := e.cl.Anchor()
		e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
			e.cl.beforeSubmit = nil
			e.fs.staleByRoot = &pre // the reply read the anchor before the button claimed it
			defer func() { e.fs.staleByRoot = nil }()
			e.say("because of the schema")
		}
		g.HandleBlockAction(context.Background(), pressOn("gate1", ActionGateRejectNoReason, e.runID))
		if len(e.cl.submits) != 1 || e.cl.submits[0].Body != "" {
			t.Fatalf("exactly the button's reject must be submitted: %+v", e.cl.submits)
		}
		if len(e.fp.reactions) != 0 || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText {
			t.Fatalf("the reply loser gets the loser text and no ack: acks=%v eph=%v", e.fp.reactions, e.fp.ephemerals)
		}
	}
	t.Run("reply claims first", reasonFirst)
	t.Run("button claims first", pressFirst)
}

// pressOn is a gate button press on the card at ts.
func pressOn(ts, actionID string, runID uuid.UUID) BlockAction {
	a := gateAction(actionID, runID)
	a.MessageTS = ts
	return a
}

// A legacy reply whose claimed write lost the race with a settle by a stale claimant makes no
// edit: the claimant whose restore does not write edits nothing.
func TestReplierStaleClaimantRestoreMakesNoEdit(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	e.cl.submitErr = notWritten(ErrReviseCapReached)
	e.cl.afterSubmit = func(c *fakeClaimer, _ GateSubmitRequest) {
		// The write was refused for the cap; before this writer got to its own restore,
		// reconciliation restored the claim and a newer claim replaced it.
		c.mutate(func(a *store.SlackRunMessage) {
			a.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		})
	}
	e.say("one more change please")
	if e.cl.restored != 0 || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a restore that did not write must edit nothing: restored=%d edits=%v", e.cl.restored, e.fp.updateBlocks)
	}
}

func TestReplierFinishedRunEphemeral(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "completed")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("thanks"))

	if len(sub.submitted) != 0 {
		t.Fatalf("a finished-run reply must not submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "already finished") {
		t.Fatalf("a finished-run reply must get an ephemeral: %+v", fp.ephemerals)
	}
}

// An unlinked author is told once, not per reply (coalesced), and nothing submits.
func TestReplierUnlinkedIsCoalesced(t *testing.T) {
	fs := &fakeReplierStore{userErr: pgx.ErrNoRows}
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("hi"))
	r.HandleMessage(context.Background(), reply("still there?"))

	if len(sub.submitted) != 0 {
		t.Fatalf("an unlinked author must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "linked") {
		t.Fatalf("an unlinked author must be told exactly once (coalesced): %+v", fp.ephemerals)
	}
}

// A confirmed author who doesn't own the anchored run (ownership-scoped GetRun
// finds nothing) is refused, nothing submitted.
func TestReplierNotOwnedIsRefused(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{runErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("approve pls"))

	if len(sub.submitted) != 0 {
		t.Fatalf("a non-owned run must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "isn't yours") {
		t.Fatalf("a non-owned run must be refused: %+v", fp.ephemerals)
	}
}

// A deactivated (but previously confirmed) user cannot reply-act on a run either:
// the guarded GetConfirmedUserBySlackID returns no row, so the reply is refused and
// nothing is submitted. Same chokepoint as the gate path; the SQL filter is pinned
// by the live-DB TestSlackConfirmedLookupSkipsDeactivatedLiveDB.
func TestReplierDeactivatedUserRefused(t *testing.T) {
	fs := &fakeReplierStore{userErr: pgx.ErrNoRows}
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply("approve"))

	if len(sub.submitted) != 0 {
		t.Fatalf("a deactivated user must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 {
		t.Fatalf("a deactivated user's reply must be refused with an ephemeral: %+v", fp.ephemerals)
	}
}

// The per-Slack-user flood limit drops events beyond the budget.
func TestReplierInboundFloodLimit(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	for i := 0; i < inboundMax; i++ {
		r.HandleMessage(context.Background(), reply("x"))
	}
	if len(sub.submitted) != inboundMax {
		t.Fatalf("the budget of %d replies should all submit, got %d", inboundMax, len(sub.submitted))
	}
	r.HandleMessage(context.Background(), reply("one too many"))
	if len(sub.submitted) != inboundMax {
		t.Fatalf("the reply beyond the budget must be dropped, got %d submits", len(sub.submitted))
	}
}

// A credential a user pastes into a reply is scrubbed before it becomes
// worker-bound input (defense in depth — it must not land in run inputs or agent
// context). The reply never goes back out to Slack.
func TestReplierScrubsSecretsFromReply(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	// A ≥16-char body is required since PRD #954 widened the GitLab scrub pattern; assembled
	// from two halves so no token-shaped literal sits in source (gitleaks' gitlab-pat rule and
	// GitHub push protection both blocked the contiguous form, 2026-09-01).
	const fakeGitLabPAT = "glpat-" + "notARealValue" + "0123456"
	r.HandleMessage(context.Background(), reply("token is "+fakeGitLabPAT+", use it"))

	if len(sub.submitted) != 1 {
		t.Fatalf("want one submit, got %d", len(sub.submitted))
	}
	if strings.Contains(sub.submitted[0].body, fakeGitLabPAT) {
		t.Fatalf("a credential in the reply must be scrubbed before the worker sees it: %q", sub.submitted[0].body)
	}
	if !strings.Contains(sub.submitted[0].body, "[redacted]") {
		t.Fatalf("scrubbed reply should carry the redaction marker: %q", sub.submitted[0].body)
	}
}

func TestReplierBoundsReplyLength(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
	sub := &fakeSubmitter{run: liveRun(runID, user.ID, "running")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), reply(strings.Repeat("a", maxReplyRunes+500)))

	if len(sub.submitted) != 1 || len([]rune(sub.submitted[0].body)) != maxReplyRunes {
		t.Fatalf("an over-long reply must be capped to %d runes, got %d", maxReplyRunes, len([]rune(sub.submitted[0].body)))
	}
}

// --- PRD #88 M3: answering a clarification question from Slack ----------------

// Slack ts values are "<epoch-seconds>.<microseconds>". These are ordered around one
// question card so the tests read as "before" / "after" rather than as digits.
const (
	questionCardTS = "1700000100.000200"
	beforeCardTS   = "1700000099.999999"
	afterCardTS    = "1700000100.000201"
	// questionCardDigest is the payload digest the fixture anchor records for its card.
	questionCardDigest = "0123456789abcdef"
)

// questionAnchor is a run's DM anchor carrying a posted question card: the question's
// identity and the ts of the message that delivered it. Both are needed — the id is
// what the answer names, the ts is what an inbound reply is ordered against.
func questionAnchor(runID uuid.UUID, questionID, questionTS string) store.SlackRunMessage {
	m := anchorRow(runID, "")
	if questionID != "" {
		m.QuestionID = pgtype.Text{String: questionID, Valid: true}
	}
	if questionTS != "" {
		m.QuestionTs = pgtype.Text{String: questionTS, Valid: true}
	}
	m.QuestionDigest = pgtype.Text{String: questionCardDigest, Valid: true}
	return m
}

func replyAt(text, ts string) MessageReply {
	m := reply(text)
	m.MessageTS = ts
	return m
}

func parkedRun(runID, userID uuid.UUID) store.Run {
	return liveRun(runID, userID, "awaiting_input")
}

// A reply that FOLLOWS the question card is the answer to that question: it submits
// through SubmitAnswers naming the id the user was actually shown, and is acked.
//
// The kind is the discriminating half — the default arm would have made this a
// follow_up, which the worker queues for an implement turn that never arrives, because
// the run is parked waiting for the answer that just became a follow-up.
func TestReplierAwaitingInputSubmitsAnswer(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), replyAt("use redis, not memcached", afterCardTS))

	if len(sub.answers) != 1 {
		t.Fatalf("a reply to a parked run must submit an answer: answers=%+v inputs=%+v", sub.answers, sub.submitted)
	}
	if len(sub.submitted) != 0 {
		t.Fatalf("it must NOT fall through to the default follow_up arm: %+v", sub.submitted)
	}
	got := sub.answers[0]
	if got.questionID != "q-9" {
		t.Fatalf("the answer must name the question the user was shown: %+v", got)
	}
	if got.text != "use redis, not memcached" || got.userID != user.ID || got.runID != runID {
		t.Fatalf("answer must carry the reply text for the resolved user + anchored run: %+v", got)
	}
	if len(fp.reactions) != 1 || fp.reactions[0].emoji != ackReaction {
		t.Fatalf("an accepted answer must be acked: %+v", fp.reactions)
	}
}

// 🔴 D-E case 1, the race identity keying exists to close. A reply written against an
// EARLIER question — recognisable only by arriving before the current card — must be
// DISCARDED. The refuted derivation ("whichever question is open now") would have
// stamped it with the live question's id server-side, and it would then have passed
// every downstream equality check precisely because the server supplied the id.
//
// The boundary is pinned rather than sampled: equal ts is also refused, since a message
// cannot follow itself, and that is what discriminates `>` from `>=`.
func TestReplierAwaitingInputOrdersReplyAgainstTheQuestionCard(t *testing.T) {
	cases := []struct {
		name     string
		replyTS  string
		accepted bool
	}{
		{"after the card answers it", afterCardTS, true},
		{"before the card is a superseded question", beforeCardTS, false},
		{"the card's own ts is not after itself", questionCardTS, false},
		{"an unparseable reply ts cannot be ordered", "not-a-ts", false},
		// ParseFloat accepts these with a NIL error, and +Inf beats every card ts — an
		// error-only guard would let them through.
		{"an infinite reply ts cannot be ordered", "Inf", false},
		{"a NaN reply ts cannot be ordered", "NaN", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), replyAt("use redis", tc.replyTS))

			if tc.accepted {
				if len(sub.answers) != 1 || len(fp.reactions) != 1 {
					t.Fatalf("want the answer submitted and acked: answers=%+v acks=%+v", sub.answers, fp.reactions)
				}
				return
			}
			if len(sub.answers) != 0 || len(sub.submitted) != 0 {
				t.Fatalf("a reply that does not follow the card must not be submitted at all: answers=%+v inputs=%+v",
					sub.answers, sub.submitted)
			}
			if len(fp.reactions) != 0 {
				t.Fatalf("a discarded reply must NOT be acked — the ✅ would claim it was recorded: %+v", fp.reactions)
			}
			if len(fp.ephemerals) != 1 {
				t.Fatalf("the user must be told their reply was not taken as the answer: %+v", fp.ephemerals)
			}
		})
	}
}

// An unparseable ts on the ANCHOR side fails closed too. Same rule, stated separately
// because it is the half a reader is likely to assume is impossible: the ordering is
// what binds an answer to a question, so an ordering that cannot be established must
// refuse rather than default to accepting.
func TestReplierAwaitingInputFailsClosedOnUnorderableCard(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", "garbage")}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

	if len(sub.answers) != 0 || len(fp.reactions) != 0 {
		t.Fatalf("an unorderable card must refuse: answers=%+v acks=%+v", sub.answers, fp.reactions)
	}
}

// No question card recorded on this thread — the post failed, or the state report
// outran the question message. There is nothing to bind the reply to, and the one
// thing this path must never do is guess.
func TestReplierAwaitingInputWithNoPostedQuestionTellsTheUser(t *testing.T) {
	for _, tc := range []struct {
		name     string
		qid, qts string
	}{
		{"nothing recorded", "", ""},
		{"id without a ts", "q-9", ""},
		{"ts without an id", "", questionCardTS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, tc.qid, tc.qts)}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

			if len(sub.answers) != 0 || len(sub.submitted) != 0 {
				t.Fatalf("no card ⇒ nothing to answer: answers=%+v inputs=%+v", sub.answers, sub.submitted)
			}
			if len(fp.ephemerals) != 1 || len(fp.reactions) != 0 {
				t.Fatalf("want one notice and no ack: eph=%+v acks=%+v", fp.ephemerals, fp.reactions)
			}
		})
	}
}

// An empty reply (a file- or emoji-only message) must not resolve the question with
// nothing — the run would continue on no information at all.
func TestReplierAwaitingInputIgnoresEmptyReply(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), replyAt("   ", afterCardTS))

	if len(sub.answers) != 0 {
		t.Fatalf("an empty reply must not be submitted as an answer: %+v", sub.answers)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(fp.ephemerals[0].text, "no text") {
		t.Fatalf("the user must be told the reply was empty: %+v", fp.ephemerals)
	}
	if len(fp.reactions) != 0 {
		t.Fatalf("nothing was accepted, so nothing is acked: %+v", fp.reactions)
	}
}

// The run can leave the question between the status read and the submit — another
// surface answered, the deadline fired, the run was cancelled. The server's sentinels
// are translated so the user gets an accurate notice and NO ✅: a checkmark for an
// answer the server rejected would be a lie, and this feature already carries one
// documented false confirmation (the mixed-fleet case) without adding a second.
func TestReplierAwaitingInputSurfacesALostRace(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"another surface answered first", ErrAnswerStale},
		{"the run stopped waiting", ErrNotAwaitingInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID), answerErr: tc.err}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

			if len(fp.ephemerals) != 1 || !strings.Contains(fp.ephemerals[0].text, "moved on") {
				t.Fatalf("a lost race must be surfaced, not dropped: %+v", fp.ephemerals)
			}
			if len(fp.reactions) != 0 {
				t.Fatalf("a rejected answer must NOT be acked: %+v", fp.reactions)
			}
		})
	}
}

// Any other submit failure still gets a notice and no ack, so a reply is never dropped
// in silence.
func TestReplierAwaitingInputSurfacesAGenericFailure(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID), answerErr: errors.New("boom")}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

	if len(fp.ephemerals) != 1 || len(fp.reactions) != 0 {
		t.Fatalf("want one notice and no ack: eph=%+v acks=%+v", fp.ephemerals, fp.reactions)
	}
}

// A credential pasted into an answer is scrubbed on the Slack path before it reaches
// the submitter, the same as every other accepted reply. (workersvc scrubs again for
// the web/CLI paths — this pins the Slack half.)
func TestReplierAwaitingInputScrubsAnswer(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
	fp := &fakePoster{}
	r := NewReplier(fs, sub, fp, nil)

	r.HandleMessage(context.Background(), replyAt("use glpat-supersecretvalue for it", afterCardTS))

	if len(sub.answers) != 1 || strings.Contains(sub.answers[0].text, "glpat-supersecretvalue") {
		t.Fatalf("a credential in an answer must be scrubbed before it leaves Slack: %+v", sub.answers)
	}
}

// revisionAnchorRow is anchorRow stamped with the PRD #1795 M5 card revision.
func revisionAnchorRow(runID uuid.UUID, gateState string, rev int64) store.SlackRunMessage {
	m := anchorRow(runID, gateState)
	m.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
	return m
}

// The revise and reasoned-reject replies carry the revision of the card they answer (PRD #1795
// M5), as the claim fence and the expected revision (fixture 5); a legacy card (NULL revision)
// sends a nil expected revision and claims at revision 0.
func TestReplierVerdictRepliesCarryCardRevision(t *testing.T) {
	cases := []struct {
		name  string
		state string
		kind  string
		rev   int64 // 0 = legacy card (NULL)
	}{
		{"revise bound", gateStateRevisePending, GateClaimRevise, 5},
		{"reject bound", gateStateRejectPending, GateClaimReject, 5},
		{"revise legacy", gateStateRevisePending, GateClaimRevise, 0},
		{"reject legacy", gateStateRejectPending, GateClaimReject, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReplierEnv(t, func(id uuid.UUID) store.SlackRunMessage {
				if tc.rev > 0 {
					return revisionAnchorRow(id, tc.state, tc.rev)
				}
				return anchorRow(id, tc.state)
			})
			e.sub.currentGateRevision = 5
			e.say("change it")

			if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != tc.kind {
				t.Fatalf("want one %s: %+v", tc.kind, e.cl.submits)
			}
			got := e.cl.submits[0].ExpectedGateRevision
			switch {
			case tc.rev == 0 && got != nil:
				t.Fatalf("a legacy card must send no expected revision, got %d", *got)
			case tc.rev > 0 && (got == nil || *got != tc.rev):
				t.Fatalf("the reply must carry the card's revision %d, got %v", tc.rev, got)
			}
			if e.cl.claims[0].GateRevision != tc.rev || e.cl.submits[0].GateRevision != tc.rev {
				t.Fatalf("the claim and the write are fenced on revision %d: %+v %+v", tc.rev, e.cl.claims, e.cl.submits)
			}
			if len(e.fp.reactions) != 1 {
				t.Fatalf("an accepted verdict reply is acked: %+v", e.fp.reactions)
			}
		})
	}
}

// A verdict reply the server refuses for a changed revision answers the superseded notice, is not
// acked and does not resolve the gate; the refused call is the only submit and the claim is kept.
func TestReplierVerdictReplyRevisionMismatchAnswersSuperseded(t *testing.T) {
	for _, state := range []string{gateStateRevisePending, gateStateRejectPending} {
		t.Run(state, func(t *testing.T) {
			e := newReplierEnv(t, func(id uuid.UUID) store.SlackRunMessage { return revisionAnchorRow(id, state, 2) })
			e.sub.currentGateRevision = 3 // the server is at revision 3; the card shows revision 2
			e.say("stale verdict")

			if len(e.cl.submits) != 1 {
				t.Fatalf("only the refused call may be submitted: %+v", e.cl.submits)
			}
			if len(e.fp.reactions) != 0 {
				t.Fatalf("a refused verdict must NOT be acked: %+v", e.fp.reactions)
			}
			if a := e.cl.Anchor(); a.GateState.String != gateStateSubmitting || e.cl.settled != 0 || e.cl.restored != 0 {
				t.Fatalf("a superseded gate keeps its claim: %+v", a)
			}
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSupersededText {
				t.Fatalf("a refused verdict must answer the superseded notice: %+v", e.fp.ephemerals)
			}
			if len(e.fp.updateBlocks) != 0 {
				t.Fatalf("a refused verdict must not edit the card (the claim is kept for reconciliation): %+v", e.fp.updateBlocks)
			}
		})
	}
}

// A reply that hit the uncertain path (the commit's outcome is unknown) keeps the claim, posts the
// uncertain notice and acks nothing; a later reply is told a decision is being sent.
func TestReplierUncertainOutcomeKeepsClaim(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRevisePending))
	e.cl.submitErr = fmt.Errorf("%w: %w", ErrGateCommitUncertain, pgx.ErrTxCommitRollback)
	e.say("feedback")
	if a := e.cl.Anchor(); a.GateState.String != gateStateSubmitting || e.cl.restored != 0 || e.cl.settled != 0 || len(e.fp.reactions) != 0 {
		t.Fatalf("an uncertain outcome keeps the claim and acks nothing: %+v acks=%v", a, e.fp.reactions)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateUncertainText {
		t.Fatalf("want the uncertain notice: %+v", e.fp.ephemerals)
	}
	e.fp.ephemerals = nil
	e.say("again")
	if len(e.cl.submits) != 1 || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText {
		t.Fatalf("a young claim blocks a second reply: submits=%d eph=%v", len(e.cl.submits), e.fp.ephemerals)
	}
}

// Issue #4479: a reply the finalizing run refuses (the worker's followup_finalize admission is
// live) is told so with an ephemeral, on both the awaiting_followup park and a live run, instead
// of only a log line.
func TestReplierFollowUpFinalizingRefusalIsEphemeral(t *testing.T) {
	for _, status := range []string{"awaiting_followup", "running"} {
		t.Run(status, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
			sub := &fakeSubmitter{run: liveRun(runID, user.ID, status), submitErr: errors.Join(errors.New("submit"), ErrFollowUpFinalizing)}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), reply("one more thing"))

			if len(fp.ephemerals) != 1 || !strings.Contains(fp.ephemerals[0].text, "That run is finishing; your follow-up was not delivered.") {
				t.Fatalf("a refused follow-up must be answered with the finishing ephemeral: %+v", fp.ephemerals)
			}
			if len(fp.reactions) != 0 {
				t.Fatalf("a refused follow-up must not be acked: %+v", fp.reactions)
			}
		})
	}
}

func TestReplierFollowUpEvalRefusalIsEphemeral(t *testing.T) {
	for _, status := range []string{"awaiting_followup", "running"} {
		t.Run(status, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: anchorRow(runID, "")}
			run := liveRun(runID, user.ID, status)
			run.Kind = runkind.EvalHoldout
			sub := &fakeSubmitter{run: run, submitErr: errors.Join(errors.New("submit"), ErrEvalInputNotAllowed)}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), reply("one more thing"))

			if len(sub.submitted) != 1 || sub.submitted[0].kind != "follow_up" {
				t.Fatalf("expected one follow-up submission, got %+v", sub.submitted)
			}
			if len(fp.ephemerals) != 1 || fp.ephemerals[0].text != EvalInputNotAllowedText {
				t.Fatalf("a refused follow-up must be answered with the eval-directed ephemeral: %+v", fp.ephemerals)
			}
			if len(fp.reactions) != 0 {
				t.Fatalf("a refused follow-up must not be acked: %+v", fp.reactions)
			}
		})
	}
}

// The answer goes through SubmitAnswers as a one-element slice in RecordOnly mode with the
// anchor's own coordinates, and an accepted answer tells the card publisher.
type fakeCardPublisher struct {
	runs []uuid.UUID
	reqs []QuestionCardRequest
}

func (f *fakeCardPublisher) PublishQuestionCard(req QuestionCardRequest) {
	f.runs = append(f.runs, req.RunID)
	f.reqs = append(f.reqs, req)
}

func TestReplierAnswerSubmitsRecordOnlyWithAnchorCoordinates(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	anchor := questionAnchor(runID, "q-9", questionCardTS)
	fs := &fakeReplierStore{user: user, anchor: anchor}
	sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
	cards := &fakeCardPublisher{}
	r := NewReplier(fs, sub, &fakePoster{}, nil)
	r.SetQuestionCardPublisher(cards)

	r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

	if len(sub.answers) != 1 {
		t.Fatalf("want one SubmitAnswers call: %+v", sub.answers)
	}
	got := sub.answers[0]
	want := AnswerOptions{ChannelID: anchor.ChannelID, RootTS: anchor.RootTs, QuestionTS: questionCardTS, QuestionID: "q-9", QuestionDigest: questionCardDigest, Mode: AnswerRecordOnly}
	if len(got.answers) != 1 || got.answers[0] != "use redis" || got.opts != want {
		t.Fatalf("answers=%q opts=%+v, want one answer and %+v", got.answers, got.opts, want)
	}
	if len(cards.runs) != 1 || cards.runs[0] != runID {
		t.Fatalf("an accepted answer must publish the question card once: %+v", cards.runs)
	}
}

func TestReplierAnswerFailureTextsAndNoCardRefresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"card replaced", ErrAnswerCardReplaced, "That question changed or its card was replaced. Answer the latest question card when it appears, or open the run in uzi."},
		{"commit uncertain", ErrAnswerUncertain, "This may not have been recorded. Check the thread before trying again."},
		{"invalid or oversize", ErrAnswerInvalid, "That answer is too long or invalid — shorten it and reply again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID), answerErr: tc.err}
			fp := &fakePoster{}
			cards := &fakeCardPublisher{}
			r := NewReplier(fs, sub, fp, nil)
			r.SetQuestionCardPublisher(cards)

			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

			if len(fp.ephemerals) != 1 || fp.ephemerals[0].text != tc.want {
				t.Fatalf("ephemerals = %+v, want %q", fp.ephemerals, tc.want)
			}
			if len(fp.reactions) != 0 || len(cards.runs) != 0 {
				t.Fatalf("a failed answer must not ack or refresh the card: acks=%+v cards=%+v", fp.reactions, cards.runs)
			}
		})
	}
}

// A card whose payload cannot be proven is refused before any submit: no digest (legacy or
// empty) and the payload-less sentinel each get their own text, and neither reaches SubmitAnswers.
func TestReplierAnswerRefusesUnprovableCardsBeforeSubmit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		digest pgtype.Text
		want   string
	}{
		{"null digest", pgtype.Text{}, "That question changed or its card was replaced. Answer the latest question card when it appears, or open the run in uzi."},
		{"empty digest", pgtype.Text{String: "", Valid: true}, "That question changed or its card was replaced. Answer the latest question card when it appears, or open the run in uzi."},
		{"sentinel", pgtype.Text{String: runquestion.NoPayloadDigest, Valid: true}, "That question was already answered here. To answer again, open the run in uzi."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			anchor := questionAnchor(runID, "q-9", questionCardTS)
			anchor.QuestionDigest = tc.digest
			fs := &fakeReplierStore{user: user, anchor: anchor}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID)}
			fp := &fakePoster{}
			r := NewReplier(fs, sub, fp, nil)

			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

			if len(sub.answers) != 0 || len(sub.submitted) != 0 || len(fp.reactions) != 0 {
				t.Fatalf("must refuse before submit: answers=%+v inputs=%+v acks=%+v", sub.answers, sub.submitted, fp.reactions)
			}
			if len(fp.ephemerals) != 1 || fp.ephemerals[0].text != tc.want {
				t.Fatalf("ephemerals = %+v, want %q", fp.ephemerals, tc.want)
			}
		})
	}
}

// The sentinel refusal links the run when a base URL resolves, and stays plain text otherwise.
func TestReplierSentinelRefusalLinksRunWhenBaseURLResolves(t *testing.T) {
	for _, tc := range []struct {
		name string
		base func(context.Context) (string, error)
		want func(runID uuid.UUID) string
	}{
		{"base url", func(context.Context) (string, error) { return "https://uzi.example.test/", nil },
			func(id uuid.UUID) string {
				return "That question was already answered here. To answer again, open the run in uzi: https://uzi.example.test/runs/" + id.String()
			}},
		{"empty base", func(context.Context) (string, error) { return "", nil },
			func(uuid.UUID) string { return answerAlreadyAnsweredText }},
		{"base error", func(context.Context) (string, error) { return "", errors.New("settings down") },
			func(uuid.UUID) string { return answerAlreadyAnsweredText }},
		{"unwired", nil, func(uuid.UUID) string { return answerAlreadyAnsweredText }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			anchor := questionAnchor(runID, "q-9", questionCardTS)
			anchor.QuestionDigest = pgtype.Text{String: runquestion.NoPayloadDigest, Valid: true}
			fp := &fakePoster{}
			r := NewReplier(&fakeReplierStore{user: user, anchor: anchor}, &fakeSubmitter{run: parkedRun(runID, user.ID)}, fp, nil)
			if tc.base != nil {
				r.SetBaseURL(tc.base)
			}

			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))

			if want := tc.want(runID); len(fp.ephemerals) != 1 || fp.ephemerals[0].text != want {
				t.Fatalf("ephemerals = %+v, want %q", fp.ephemerals, want)
			}
		})
	}
}

// The no-card refusal names the new card, and the digest checks run after the ordering and
// empty-text checks, so an out-of-order reply still gets the ordering text.
func TestReplierAnswerRefusalOrder(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}

	fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "", "")}
	fp := &fakePoster{}
	NewReplier(fs, &fakeSubmitter{run: parkedRun(runID, user.ID)}, fp, nil).HandleMessage(context.Background(), replyAt("x", afterCardTS))
	if len(fp.ephemerals) != 1 || fp.ephemerals[0].text != "That question's card isn't posted here yet. Answer the new question card when it appears, or open the run in uzi." {
		t.Fatalf("no-card text = %+v", fp.ephemerals)
	}

	anchor := questionAnchor(runID, "q-9", questionCardTS)
	anchor.QuestionDigest = pgtype.Text{}
	fs = &fakeReplierStore{user: user, anchor: anchor}
	fp = &fakePoster{}
	NewReplier(fs, &fakeSubmitter{run: parkedRun(runID, user.ID)}, fp, nil).HandleMessage(context.Background(), replyAt("x", beforeCardTS))
	if len(fp.ephemerals) != 1 || !strings.Contains(fp.ephemerals[0].text, "came before the question") {
		t.Fatalf("ordering must be checked before the digest: %+v", fp.ephemerals)
	}
}
