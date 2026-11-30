package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M2: the delivery verifier and the anchor replacement. These tests drive the notifier
// through PublishState / PublishHealth (the real enqueue seam) and a single drain step, against
// an in-memory store that emulates the fenced queries (channel/root/invalidation fences, the
// insert-only anchor, the swap compare-and-swap), so a write that lands on the wrong coordinates
// or a lost race behaves as it would in Postgres.

type fencedWrite struct{ name, channel, root string }

// liveStore is a stateful NotifierStore + GateStore + ReplierStore over one anchor row.
type liveStore struct {
	*fakeNotifStore
	row *store.SlackRunMessage

	// slackID is the owner's current resolved Slack id ("" = no deliverable link).
	slackID       string
	deliveryErr   error
	deliveryFn    func(call int) (pgtype.Text, error)
	deliveryCalls int

	insertRace bool // another writer inserts the anchor first
	swapRace   bool // another writer swaps the anchor first
	swapErr    error
	user       store.User

	writes    []fencedWrite // every fenced write attempted, with the coordinates it carried
	forceMiss string        // a fenced write of this name matches no row
	gens      int           // SetSlackRunGateGenUnclaimed calls that landed

	gateSetIf []store.SetSlackRunGateIfParams
}

func (l *liveStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	l.deliveryCalls++
	if l.deliveryFn != nil {
		return l.deliveryFn(l.deliveryCalls)
	}
	if l.deliveryErr != nil {
		return pgtype.Text{}, l.deliveryErr
	}
	if l.slackID == "" {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	return txt(l.slackID), nil
}

func (l *liveStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	if l.row == nil {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	return *l.row, nil
}

func (l *liveStore) GetSlackRunMessageByRoot(_ context.Context, a store.GetSlackRunMessageByRootParams) (store.SlackRunMessage, error) {
	if l.row == nil || l.row.ChannelID != a.ChannelID || l.row.RootTs != a.RootTs {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	return *l.row, nil
}

func (l *liveStore) GetConfirmedUserBySlackID(context.Context, pgtype.Text) (store.User, error) {
	return l.user, nil
}

func (l *liveStore) InsertSlackChatAnchor(context.Context, store.InsertSlackChatAnchorParams) (store.SlackRunMessage, error) {
	return store.SlackRunMessage{}, errors.New("not used")
}

func (l *liveStore) InsertSlackRunAnchor(_ context.Context, a store.InsertSlackRunAnchorParams) (store.SlackRunMessage, error) {
	l.upserted = append(l.upserted, a)
	if l.insertRace {
		l.row = &store.SlackRunMessage{RunID: a.RunID, ChannelID: "D9", RootTs: "foreign"}
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	if l.insertErr != nil {
		return store.SlackRunMessage{}, l.insertErr
	}
	if l.row != nil {
		return store.SlackRunMessage{}, pgx.ErrNoRows // ON CONFLICT DO NOTHING
	}
	r := store.SlackRunMessage{RunID: a.RunID, ChannelID: a.ChannelID, RootTs: a.RootTs}
	l.row = &r
	return r, nil
}

// fenced reports whether the write's coordinates hit the live, non-invalidated anchor.
func (l *liveStore) fenced(name, channel, root string) bool {
	l.writes = append(l.writes, fencedWrite{name, channel, root})
	if l.forceMiss == name {
		return false // the anchor moved under this one write
	}
	return l.row != nil && l.row.ChannelID == channel && l.row.RootTs == root && !l.row.DeliveryInvalidatedAt.Valid
}

func (l *liveStore) InvalidateSlackRunDelivery(_ context.Context, a store.InvalidateSlackRunDeliveryParams) (store.SlackRunMessage, error) {
	l.invalidated = append(l.invalidated, a)
	if l.row == nil || l.row.ChannelID != a.ChannelID || l.row.RootTs != a.RootTs {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	if !l.row.DeliveryInvalidatedAt.Valid {
		l.row.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	}
	return *l.row, nil
}

func (l *liveStore) SwapSlackRunAnchor(_ context.Context, a store.SwapSlackRunAnchorParams) (store.SlackRunMessage, error) {
	l.swapped = append(l.swapped, a)
	if l.swapErr != nil {
		return store.SlackRunMessage{}, l.swapErr
	}
	if l.swapRace || l.row == nil || l.row.ChannelID != a.OldChannelID || l.row.RootTs != a.OldRootTs || !l.row.DeliveryInvalidatedAt.Valid {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	// Keeps what describes the run (milestones, park marker, status_ts); resets the rest.
	n := store.SlackRunMessage{
		RunID: a.RunID, ChannelID: a.NewChannelID, RootTs: a.NewRootTs,
		MilestonesNotifiedCompleted: l.row.MilestonesNotifiedCompleted, LimitPausedAt: l.row.LimitPausedAt,
		ParkKind: l.row.ParkKind, StatusTs: l.row.StatusTs,
		CardFingerprint: a.CardFingerprint, CardSeq: a.CardSeq, CardRenderedStatus: a.CardRenderedStatus, CardFinalAt: a.CardFinalAt,
	}
	l.row = &n
	return n, nil
}

func (l *liveStore) SetSlackRunGateGenUnclaimed(_ context.Context, a store.SetSlackRunGateGenUnclaimedParams) (store.SlackRunMessage, error) {
	l.gateSetGen = append(l.gateSetGen, a)
	if !l.fenced("SetSlackRunGateGenUnclaimed", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := l.row
	newer := !r.GateGeneration.Valid || r.GateGeneration.Int32 < a.GateGeneration.Int32 ||
		(r.GateGeneration.Int32 == a.GateGeneration.Int32 && r.GateRevision.Valid && a.GateRevision.Valid && a.GateRevision.Int64 > r.GateRevision.Int64)
	if !newer {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateTs, r.GateState, r.GateGeneration, r.GateRevision, r.GateClosePending = a.GateTs, a.GateState, a.GateGeneration, a.GateRevision, false
	l.gens++
	return *r, nil
}

func (l *liveStore) ClearSlackRunGateIf(_ context.Context, a store.ClearSlackRunGateIfParams) (store.SlackRunMessage, error) {
	l.gateCleared = append(l.gateCleared, a)
	if !l.fenced("ClearSlackRunGateIf", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := l.row
	if r.GateTs != a.ExpectedGateTs || r.GateGeneration != a.ExpectedGateGeneration {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateTs, r.GateState, r.GateClosePending = pgtype.Text{}, pgtype.Text{}, false
	return *r, nil
}

func (l *liveStore) ClearSlackRunGateObserved(_ context.Context, a store.ClearSlackRunGateObservedParams) (store.SlackRunMessage, error) {
	if !l.fenced("ClearSlackRunGateObserved", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := l.row
	if r.GateTs != a.GateTs || r.GateState != a.GateState || r.GateState.String == gateStateSubmitting {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateTs, r.GateState, r.GateClosePending = pgtype.Text{}, pgtype.Text{}, false
	l.gateSet = append(l.gateSet, gateClearRec{RunID: a.RunID, ChannelID: a.ChannelID, RootTs: a.RootTs})
	return *r, nil
}

func (l *liveStore) SetSlackRunGateIf(_ context.Context, a store.SetSlackRunGateIfParams) (store.SlackRunMessage, error) {
	l.gateSetIf = append(l.gateSetIf, a)
	if !l.fenced("SetSlackRunGateIf", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := l.row
	if r.GateTs != a.ExpectedGateTs || r.GateState != a.ExpectedGateState {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateTs, r.GateState = a.GateTs, a.GateState
	return *r, nil
}

func (l *liveStore) SetSlackRunQuestion(_ context.Context, a store.SetSlackRunQuestionParams) (store.SlackRunMessage, error) {
	l.questionSet = append(l.questionSet, a)
	if !l.fenced("SetSlackRunQuestion", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	l.row.QuestionID, l.row.QuestionTs = a.QuestionID, a.QuestionTs
	return *l.row, nil
}

func (l *liveStore) SetSlackRunMilestoneNotified(_ context.Context, a store.SetSlackRunMilestoneNotifiedParams) (store.SlackRunMessage, error) {
	l.milestoneSet = append(l.milestoneSet, a)
	if !l.fenced("SetSlackRunMilestoneNotified", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	l.row.MilestonesNotifiedCompleted = a.Count
	return *l.row, nil
}

func (l *liveStore) SetSlackRunLimitPause(_ context.Context, a store.SetSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	l.limitPauseSet = append(l.limitPauseSet, a)
	if !l.fenced("SetSlackRunLimitPause", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	l.row.LimitPausedAt, l.row.ParkKind = a.At, a.ParkKind
	return *l.row, nil
}

func (l *liveStore) ClearSlackRunLimitPause(_ context.Context, a store.ClearSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	l.limitPauseClr = append(l.limitPauseClr, a)
	if !l.fenced("ClearSlackRunLimitPause", a.ChannelID, a.RootTs) || !l.row.LimitPausedAt.Valid || !l.row.LimitPausedAt.Time.Equal(a.At.Time) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	l.row.LimitPausedAt = pgtype.Timestamptz{}
	return *l.row, nil
}

// liveEnv is one run, its owner (initially on Slack id U1 whose DM is D1) and a notifier.
type liveEnv struct {
	t  *testing.T
	ls *liveStore
	fp *fakePoster
	n  *Notifier
	rc store.GetSlackRunContextRow

	moved []store.SlackRunMessage // OnAnchorMoved: the replaced (old) anchors
}

func newLiveEnv(t *testing.T, status string) *liveEnv {
	t.Helper()
	rc := baseRun(status)
	fs := &fakeNotifStore{rc: rc, planCount: 1}
	ls := &liveStore{fakeNotifStore: fs, slackID: "U1", user: store.User{ID: rc.UserID}}
	fp := &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2", "U3": "D3"}}
	e := &liveEnv{t: t, ls: ls, fp: fp, n: NewNotifier(ls, fp, fixedBase, nil), rc: rc}
	e.n.OnAnchorMoved(func(_ uuid.UUID, old, _ store.SlackRunMessage) { e.moved = append(e.moved, old) })
	return e
}

// state publishes a run-state transition through PublishState and drains exactly that event.
func (e *liveEnv) state(status string) {
	e.t.Helper()
	e.ls.rc.Status = status
	e.n.PublishState(e.rc.ID, status)
	select {
	case ev := <-e.n.ch:
		e.n.handle(context.Background(), ev)
	default:
		e.t.Fatal("PublishState enqueued nothing")
	}
}

// health publishes a health event through PublishHealth and drains it.
func (e *liveEnv) health(health string, nudge bool) {
	e.t.Helper()
	e.ls.rc.Health = health
	e.n.PublishHealth(e.rc.ID, health, "the agent stopped sending updates", nudge)
	select {
	case ev := <-e.n.healthCh:
		e.n.handleHealth(context.Background(), ev)
	default:
		e.t.Fatal("PublishHealth enqueued nothing")
	}
}

func (e *liveEnv) relink(slackID string) { e.ls.slackID = slackID }

// withPlan makes the run's gate postable: a flushed plan and a gate revision.
func (e *liveEnv) withPlan() {
	e.ls.rc.PlanMd = txt("1. do the thing")
	e.ls.rc.GateRevision = 3
}

type callMark struct{ blocks, updates, posts, deletes int }

func (e *liveEnv) mark() callMark {
	return callMark{len(e.fp.blocks), len(e.fp.updateBlocks), len(e.fp.posts), len(e.fp.deletes)}
}

// assertOnlyDM fails when any Slack call made after m went to a DM other than want.
func (e *liveEnv) assertOnlyDM(m callMark, want string) {
	e.t.Helper()
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.channel != want {
			e.t.Errorf("PostBlocks to %s after relink, want only %s: %+v", c.channel, want, c)
		}
	}
	for _, c := range e.fp.updateBlocks[m.updates:] {
		if c.channel != want {
			e.t.Errorf("UpdateBlocks to %s after relink, want only %s: %+v", c.channel, want, c)
		}
	}
	for _, c := range e.fp.posts[m.posts:] {
		if c.channel != want {
			e.t.Errorf("Post to %s after relink, want only %s: %+v", c.channel, want, c)
		}
	}
}

// assertNoWriteAt fails when a fenced store write after index from carried the coordinates.
func (e *liveEnv) assertNoWriteAt(from int, channel, root string) {
	e.t.Helper()
	for _, w := range e.ls.writes[from:] {
		if w.channel == channel && w.root == root {
			e.t.Errorf("fenced write %s hit the old coordinates %s/%s", w.name, channel, root)
		}
	}
}

func (e *liveEnv) assertMovedTo(channel string) store.SlackRunMessage {
	e.t.Helper()
	row := e.ls.row
	if row == nil || row.ChannelID != channel || row.DeliveryInvalidatedAt.Valid {
		e.t.Fatalf("anchor = %+v, want a live anchor in %s", row, channel)
	}
	if len(e.ls.swapped) != 1 || len(e.ls.invalidated) != 1 {
		e.t.Fatalf("want one invalidate and one swap, got %d and %d", len(e.ls.invalidated), len(e.ls.swapped))
	}
	return *row
}

// ---- Regression: relink while the run is in each state (must fail on the pre-verifier code,
// which edited and threaded under the stored anchor whatever DM the owner was now on).

func TestRelinkWhileRunningMovesEveryWriteToTheNewDM(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	old := *e.ls.row
	if old.ChannelID != "D1" {
		t.Fatalf("first root not in D1: %+v", old)
	}
	m, w := e.mark(), len(e.ls.writes)

	e.relink("U2")
	e.state("running")

	e.assertOnlyDM(m, "D2")
	e.assertNoWriteAt(w, "D1", old.RootTs)
	row := e.assertMovedTo("D2")
	if row.RootTs == old.RootTs {
		t.Fatalf("anchor kept the old root: %+v", row)
	}
	if len(e.moved) != 1 || e.moved[0].ChannelID != "D1" || e.moved[0].RootTs != old.RootTs {
		t.Fatalf("OnAnchorMoved listeners got %+v, want the D1 anchor once", e.moved)
	}
	if got := e.ls.invalidated[0]; got.ChannelID != "D1" || got.RootTs != old.RootTs {
		t.Fatalf("invalidation not fenced to the old coordinates: %+v", got)
	}
	// The replacement root is the first call after the relink, and it is a top-level post.
	if first := e.fp.blocks[m.blocks]; first.thread != "" || !strings.Contains(first.sectionText, "Running") {
		t.Fatalf("replacement root = %+v", first)
	}
}

func TestRelinkWhileAwaitingApprovalRepostsGateInNewThreadAndRefusesOldCard(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	old := *e.ls.row
	if old.GateTs.String == "" || old.ChannelID != "D1" {
		t.Fatalf("gate not carded in D1: %+v", old)
	}
	oldGate := old.GateTs.String
	m, w := e.mark(), len(e.ls.writes)

	e.relink("U2")
	e.state("awaiting_approval") // same plan generation, same gate revision

	e.assertOnlyDM(m, "D2")
	e.assertNoWriteAt(w, "D1", old.RootTs)
	row := e.assertMovedTo("D2")
	if !row.GateTs.Valid || row.GateTs.String == oldGate || row.GateState.String != gateStateOpen {
		t.Fatalf("gate not re-stamped on the new anchor: %+v", row)
	}
	// Plan then gate card, both threaded under the NEW root.
	after := e.fp.blocks[m.blocks:]
	var plan, gate *blockCall
	for i := range after {
		switch after[i].fallback {
		case "Plan ready for review":
			plan = &after[i]
		case "Plan ready for review in uzi":
			gate = &after[i]
		}
	}
	if plan == nil || gate == nil || plan.thread != row.RootTs || gate.thread != row.RootTs || !containsID(gate.actionIDs, ActionGateApprove) {
		t.Fatalf("plan/gate not re-posted under %s: %+v", row.RootTs, after)
	}

	// An old-card press: the gate ts and DM are the OLD card's. It is refused and acts on nothing.
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	press := gateAction(ActionGateApprove, e.rc.ID)
	press.ChannelID, press.MessageTS = "D1", oldGate
	g.HandleBlockAction(context.Background(), press)
	if len(sub.approvals) != 0 || len(sub.submitted) != 0 {
		t.Fatalf("an old-card press must not approve: %+v", sub.approvals)
	}
	if len(e.fp.ephemerals) == 0 || !strings.Contains(e.fp.ephemerals[len(e.fp.ephemerals)-1].text, "superseded") {
		t.Fatalf("old-card press must be refused with the superseded notice: %+v", e.fp.ephemerals)
	}
	// Even carrying the NEW gate's ts, a press from the old DM is refused (channel check).
	press.MessageTS = row.GateTs.String
	g.HandleBlockAction(context.Background(), press)
	if len(sub.approvals) != 0 {
		t.Fatalf("a press from the old DM must not approve: %+v", sub.approvals)
	}
	// The new card works: the approve goes through the shared claim flow (PRD #4847).
	sub.cl = newFakeClaimer(*e.ls.row)
	press.ChannelID, press.SlackUserID = "D2", "U2"
	g.HandleBlockAction(context.Background(), press)
	if len(sub.cl.submits) != 1 || sub.cl.submits[0].Kind != GateClaimApprove {
		t.Fatalf("the new card must approve once: %+v", sub.cl.submits)
	}
}

func TestRelinkWhileAwaitingInputRepostsQuestionInNewThread(t *testing.T) {
	e := newLiveEnv(t, "awaiting_input")
	e.ls.question = questionJSON(t, "q-1", runquestion.Item{Header: "Store", Question: "Which store?"})
	e.state("awaiting_input")
	old := *e.ls.row
	if old.QuestionID.String != "q-1" {
		t.Fatalf("question not recorded: %+v", old)
	}
	m, w := e.mark(), len(e.ls.writes)

	e.relink("U2")
	e.state("awaiting_input")

	e.assertOnlyDM(m, "D2")
	e.assertNoWriteAt(w, "D1", old.RootTs)
	row := e.assertMovedTo("D2")
	if row.QuestionID.String != "q-1" || row.QuestionTs.String == old.QuestionTs.String {
		t.Fatalf("question not re-recorded on the new anchor: %+v", row)
	}
	var found bool
	for _, c := range e.fp.blocks[m.blocks:] {
		if c.fallback == "The run needs your answer" && c.thread == row.RootTs && c.channel == "D2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("question card not re-posted under the new root: %+v", e.fp.blocks[m.blocks:])
	}
}

// A stale Approve after a Reject whose instruction edit failed: the card still shows its
// buttons but the gate is reject-pending, so the Approve is refused with the reject instruction.
func TestStaleApproveAfterFailedRejectPendingEditIsRefusedWithInstruction(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	gateTs := e.ls.row.GateTs.String
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	e.fp.updateErr = errors.New("slack down")
	rej := gateAction(ActionGateReject, e.rc.ID)
	rej.MessageTS = gateTs
	g.HandleBlockAction(context.Background(), rej)
	if e.ls.row.GateState.String != gateStateRejectPending {
		t.Fatalf("Reject must have moved the gate to reject-pending: %+v", e.ls.row)
	}
	// The failed edit fell back to an ephemeral carrying the instruction.
	if last := e.fp.ephemerals[len(e.fp.ephemerals)-1]; !strings.Contains(last.text, gateRejectReplyText) {
		t.Fatalf("a failed instruction edit must fall back to an ephemeral: %+v", e.fp.ephemerals)
	}

	e.fp.updateErr = nil
	before := len(e.fp.ephemerals)
	app := gateAction(ActionGateApprove, e.rc.ID)
	app.MessageTS = gateTs
	g.HandleBlockAction(context.Background(), app)
	if len(sub.approvals) != 0 {
		t.Fatalf("a stale Approve on a reject-pending gate must be refused: %+v", sub.approvals)
	}
	if len(e.fp.ephemerals) != before+1 || !strings.Contains(e.fp.ephemerals[before].text, gateRejectReplyText) {
		t.Fatalf("refusal must carry the reject instruction: %+v", e.fp.ephemerals[before:])
	}
	if e.ls.row.GateState.String != gateStateRejectPending {
		t.Fatalf("the refused press must leave the gate reject-pending: %+v", e.ls.row)
	}

	// Request-changes pending refuses with its own instruction.
	e2 := newLiveEnv(t, "awaiting_approval")
	e2.withPlan()
	e2.state("awaiting_approval")
	g2 := NewGatekeeper(e2.ls, sub, e2.fp, nil)
	rc := gateAction(ActionGateRequestChanges, e2.rc.ID)
	rc.MessageTS = e2.ls.row.GateTs.String
	g2.HandleBlockAction(context.Background(), rc)
	app2 := gateAction(ActionGateApprove, e2.rc.ID)
	app2.MessageTS = rc.MessageTS
	g2.HandleBlockAction(context.Background(), app2)
	if len(sub.approvals) != 0 {
		t.Fatalf("a stale Approve on a revise-pending gate must be refused: %+v", sub.approvals)
	}
	if last := e2.fp.ephemerals[len(e2.fp.ephemerals)-1]; !strings.Contains(last.text, gateReviseReplyText) {
		t.Fatalf("refusal must carry the revise instruction: %+v", e2.fp.ephemerals)
	}
}

// ---- Behaviour.

// An owner who relinks back to the original DM while the anchor is invalidated still gets a
// replacement: the invalidated anchor is a Mismatch even on the same DM.
func TestRelinkBackToOriginalDMWhileInvalidatedReplaces(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	old := *e.ls.row

	// Relink to U2 but fail the replacement post, leaving the old anchor invalidated.
	e.relink("U2")
	e.fp.blocksErr = func(c blockCall) error {
		if c.thread == "" && c.channel == "D2" {
			return errors.New("slack down")
		}
		return nil
	}
	e.state("running")
	if !e.ls.row.DeliveryInvalidatedAt.Valid || e.ls.row.RootTs != old.RootTs {
		t.Fatalf("a failed replacement must leave the old anchor invalidated: %+v", e.ls.row)
	}

	// Back to U1 (the original D1): the invalidated anchor is in D1, yet must not be written.
	e.relink("U1")
	m, w := e.mark(), len(e.ls.writes)
	e.state("running")

	e.assertNoWriteAt(w, "D1", old.RootTs)
	for _, c := range e.fp.updateBlocks[m.updates:] {
		if c.channel == "D1" && c.ts == old.RootTs {
			t.Fatalf("the invalidated root was edited: %+v", c)
		}
	}
	row := e.ls.row
	if row.DeliveryInvalidatedAt.Valid || row.ChannelID != "D1" || row.RootTs == old.RootTs {
		t.Fatalf("want a fresh live root in D1, got %+v", row)
	}
}

// An already-invalidated row (a crash after the invalidation, or a failed earlier replacement)
// recovers, including one whose card is already final.
func TestRecoveryFromAlreadyInvalidatedRow(t *testing.T) {
	e := newLiveEnv(t, "completed")
	e.ls.row = &store.SlackRunMessage{
		RunID: e.rc.ID, ChannelID: "D1", RootTs: "stale",
		DeliveryInvalidatedAt: pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true},
		CardFinalAt:           pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true},
	}
	w := len(e.ls.writes)
	e.state("completed")

	e.assertNoWriteAt(w, "D1", "stale")
	row := e.ls.row
	if row.DeliveryInvalidatedAt.Valid || row.RootTs == "stale" || row.CardFinalAt.Valid {
		t.Fatalf("recovery must install a live root and reset the final marker: %+v", row)
	}
	// The terminal outcome is threaded under the new root.
	last := e.fp.blocks[len(e.fp.blocks)-1]
	if last.thread != row.RootTs || !strings.Contains(last.sectionText, "Completed") {
		t.Fatalf("terminal event not threaded under the new root: %+v", last)
	}
}

// A lost first-insert race deletes the orphan root and posts nothing under it, at both
// creation sites (the state path and the health path).
func TestLostInsertRaceDeletesOrphanAndPostsNoThreadMessage(t *testing.T) {
	t.Run("state", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		e.withPlan()
		e.ls.insertRace = true
		e.state("awaiting_approval")
		if len(e.fp.blocks) != 1 || e.fp.blocks[0].thread != "" {
			t.Fatalf("want exactly the orphan root, got %+v", e.fp.blocks)
		}
		if len(e.fp.deletes) != 1 || e.fp.deletes[0].channel != "D1" || e.fp.deletes[0].ts != "ts1" {
			t.Fatalf("orphan root not deleted: %+v", e.fp.deletes)
		}
		if e.ls.gens != 0 || len(e.ls.gateSetGen) != 0 {
			t.Fatalf("no synthetic-anchor gate may be stamped after a lost race: %+v", e.ls.gateSetGen)
		}
	})
	t.Run("publication park line", func(t *testing.T) {
		e := newLiveEnv(t, "recovery_wait")
		e.ls.rc.RecoveryWaitCause = txt(forgeUnreachableCause)
		e.ls.crossCheckRun = store.Run{RecoveryWaitPhase: txt(publicationPhaseWire)}
		e.ls.insertRace = true
		e.state("recovery_wait")
		if len(e.fp.blocks) != 1 || len(e.fp.deletes) != 1 {
			t.Fatalf("want the orphan root deleted and no publication line: blocks=%+v deletes=%+v", e.fp.blocks, e.fp.deletes)
		}
	})
	t.Run("health", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		e.ls.insertRace = true
		e.health("stalled", true)
		if len(e.fp.blocks) != 1 || e.fp.blocks[0].thread != "" {
			t.Fatalf("want exactly the orphan root and no nudge, got %+v", e.fp.blocks)
		}
		if len(e.fp.deletes) != 1 || e.fp.deletes[0].ts != "ts1" {
			t.Fatalf("orphan root not deleted: %+v", e.fp.deletes)
		}
	})
	t.Run("other insert error keeps the post and the synthetic anchor", func(t *testing.T) {
		e := newLiveEnv(t, "awaiting_approval")
		e.withPlan()
		e.ls.insertErr = errors.New("db down")
		e.state("awaiting_approval")
		if len(e.fp.deletes) != 0 {
			t.Fatalf("a non-race insert failure must keep the root: %+v", e.fp.deletes)
		}
		// Today's fallback: the gate step still ran against the synthetic anchor.
		if len(e.ls.gateSetGen) != 1 || e.ls.gateSetGen[0].RootTs != "ts1" {
			t.Fatalf("synthetic-anchor gate step did not run: %+v", e.ls.gateSetGen)
		}
	})
}

func TestLostSwapDeletesTheNewPostAndThreadsNothing(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	m := e.mark()
	e.relink("U2")
	e.ls.swapRace = true
	e.state("awaiting_approval")

	if len(e.fp.deletes) != 1 || e.fp.deletes[0].channel != "D2" {
		t.Fatalf("the replacement post must be deleted on a lost swap: %+v", e.fp.deletes)
	}
	if posted := e.fp.blocks[m.blocks:]; len(posted) != 1 || posted[0].thread != "" {
		t.Fatalf("only the replacement root may have been posted: %+v", posted)
	}
	if len(e.moved) != 0 {
		t.Fatalf("listeners must not fire on a lost swap: %+v", e.moved)
	}
}

func TestSwapDBErrorKeepsTheNewPost(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	e.relink("U2")
	e.ls.swapErr = errors.New("db down")
	e.state("running")
	if len(e.fp.deletes) != 0 {
		t.Fatalf("an unknown swap outcome must not delete the post: %+v", e.fp.deletes)
	}
	if len(e.moved) != 0 {
		t.Fatalf("listeners must not fire without a swap: %+v", e.moved)
	}
}

// A gate's plan post failing posts no gate card, stamps nothing, and the next event posts the
// plan and then the card.
func TestPlanPostFailureSkipsGateCardAndNextEventPostsPlanThenGate(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.fp.blocksErr = func(c blockCall) error {
		if c.fallback == "Plan ready for review" {
			return errors.New("slack down")
		}
		return nil
	}
	e.state("awaiting_approval")
	for _, c := range e.fp.blocks {
		if c.fallback == "Plan ready for review in uzi" {
			t.Fatalf("gate card posted although the plan post failed: %+v", e.fp.blocks)
		}
	}
	if len(e.ls.gateSetGen) != 0 || e.ls.row.GateTs.Valid {
		t.Fatalf("nothing may be stamped on a plan failure: %+v / %+v", e.ls.gateSetGen, e.ls.row)
	}

	e.fp.blocksErr = nil
	m := e.mark()
	e.state("awaiting_approval")
	after := e.fp.blocks[m.blocks:]
	if len(after) != 2 || after[0].fallback != "Plan ready for review" || after[1].fallback != "Plan ready for review in uzi" {
		t.Fatalf("next event must post the plan then the gate: %+v", after)
	}
	if !e.ls.row.GateTs.Valid || e.ls.row.GateGeneration.Int32 != 1 {
		t.Fatalf("gate not stamped after the retry: %+v", e.ls.row)
	}
}

// Notices: deactivation between the lookup and the post settles with no post; a transient
// failure leaves it pending.
func TestNoticeVerifiesImmediatelyBeforePost(t *testing.T) {
	ev := func() notifyEvent {
		return notifyEvent{userID: uuid.New(), title: "Run review ready", deliveryID: uuid.New()}
	}
	t.Run("deactivated between lookup and post settles", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		// Call 1 (resolve and open) sees the link; call 2 (just before the post) does not.
		e.ls.deliveryFn = func(call int) (pgtype.Text, error) {
			if call <= 1 {
				return txt("U1"), nil
			}
			return pgtype.Text{}, pgx.ErrNoRows
		}
		d := ev()
		e.n.handleNotify(context.Background(), d)
		if len(e.fp.blocks) != 0 {
			t.Fatalf("no post after deactivation: %+v", e.fp.blocks)
		}
		if len(e.ls.marked) != 1 || e.ls.marked[0] != d.deliveryID {
			t.Fatalf("the notice must settle: %+v", e.ls.marked)
		}
	})
	t.Run("transient failure stays retryable", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		e.ls.deliveryFn = func(call int) (pgtype.Text, error) {
			if call <= 1 {
				return txt("U1"), nil
			}
			return pgtype.Text{}, errors.New("db blip")
		}
		e.n.handleNotify(context.Background(), ev())
		if len(e.fp.blocks) != 0 || len(e.ls.marked) != 0 {
			t.Fatalf("a transient failure must neither post nor settle: blocks=%+v marked=%+v", e.fp.blocks, e.ls.marked)
		}
	})
	t.Run("Match posts to the verified DM", func(t *testing.T) {
		e := newLiveEnv(t, "running")
		e.relink("U2")
		d := ev()
		e.n.handleNotify(context.Background(), d)
		if len(e.fp.blocks) != 1 || e.fp.blocks[0].channel != "D2" || len(e.ls.marked) != 1 {
			t.Fatalf("notice must go to the verified DM and settle: %+v %+v", e.fp.blocks, e.ls.marked)
		}
	})
}

// Preservation (label: already green before the verifier): an owner who is opted out or
// deactivated causes no Slack call of any kind, on every path.
func TestPreservationUndeliverableOwnerMakesNoSlackCall(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.ls.slackID = ""
	e.state("awaiting_approval")
	e.health("stalled", true)
	d := notifyEvent{userID: uuid.New(), title: "x", deliveryID: uuid.New()}
	e.n.handleNotify(context.Background(), d)

	f := e.fp
	if f.openCalls != 0 || len(f.blocks)+len(f.updateBlocks)+len(f.posts)+len(f.deletes)+len(f.updates) != 0 {
		t.Fatalf("an undeliverable owner must cost no Slack call: %+v", f)
	}
	if e.ls.row != nil || len(e.ls.invalidated) != 0 {
		t.Fatalf("an undeliverable owner must create and invalidate nothing: %+v", e.ls.row)
	}
	// ErrNoRows settles the durable notice (preservation).
	if len(e.ls.marked) != 1 || e.ls.marked[0] != d.deliveryID {
		t.Fatalf("an unlinked owner's notice must settle: %+v", e.ls.marked)
	}
}

// A transiently unknown delivery target neither writes nor invalidates a live anchor.
func TestUnknownDeliveryTargetDoesNotInvalidateAnchor(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	m := e.mark()
	e.ls.deliveryErr = errors.New("db blip")
	e.state("running")
	if e.mark() != m || len(e.ls.invalidated) != 0 {
		t.Fatalf("a transient failure must make no call and invalidate nothing")
	}
	// OpenDM failing is equally transient.
	e.ls.deliveryErr = nil
	e.relink("U3")
	e.fp.openErr = errors.New("slack down")
	e.state("running")
	if e.mark() != m || len(e.ls.invalidated) != 0 {
		t.Fatalf("an OpenDM failure must make no call and invalidate nothing")
	}
}

// Health: a relink between events moves the nudge to the new thread.
func TestHealthNudgeAfterRelinkGoesToNewRoot(t *testing.T) {
	e := newLiveEnv(t, "running")
	e.state("running")
	old := *e.ls.row
	m, w := e.mark(), len(e.ls.writes)
	e.relink("U2")
	e.health("stalled", true)

	e.assertOnlyDM(m, "D2")
	e.assertNoWriteAt(w, "D1", old.RootTs)
	row := e.assertMovedTo("D2")
	last := e.fp.blocks[len(e.fp.blocks)-1]
	if last.thread != row.RootTs || last.channel != "D2" {
		t.Fatalf("nudge must thread under the new root: %+v (anchor %+v)", last, row)
	}
}

// ---- The verifier itself.

type countingDeliveryStore struct {
	text pgtype.Text
	err  error
}

func (c *countingDeliveryStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	return c.text, c.err
}

func TestVerifiedDMDistinguishesTransientFromUndeliverable(t *testing.T) {
	ctx := context.Background()
	owner := uuid.New()
	cases := []struct {
		name  string
		store *countingDeliveryStore
		open  error
		want  Verdict
	}{
		{"no row", &countingDeliveryStore{err: pgx.ErrNoRows}, nil, VerdictUndeliverable},
		{"empty id", &countingDeliveryStore{text: pgtype.Text{Valid: true}}, nil, VerdictUndeliverable},
		{"null id", &countingDeliveryStore{}, nil, VerdictUndeliverable},
		{"db error", &countingDeliveryStore{err: errors.New("db")}, nil, VerdictUnknown},
		{"open error", &countingDeliveryStore{text: txt("U1")}, errors.New("slack"), VerdictUnknown},
		{"ok", &countingDeliveryStore{text: txt("U1")}, nil, VerdictMatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := NewDeliveryVerifier(tc.store, &fakePoster{openErr: tc.open, dmChannel: "D1"}, nil)
			ch, id, got := v.VerifiedDM(ctx, owner)
			if got != tc.want {
				t.Fatalf("verdict = %v, want %v", got, tc.want)
			}
			if got == VerdictMatch && (ch != "D1" || id != "U1") {
				t.Fatalf("channel/id = %q/%q", ch, id)
			}
		})
	}
}

func TestDeliveryCacheEvictsPreviousAccountOnRelinkAndIsBounded(t *testing.T) {
	ctx := context.Background()
	st := &countingDeliveryStore{text: txt("U1")}
	fp := &fakePoster{dmChannel: "D1"}
	v := NewDeliveryVerifier(st, fp, nil)
	owner := uuid.New()

	v.VerifiedDM(ctx, owner)
	v.VerifiedDM(ctx, owner)
	if fp.openCalls != 1 {
		t.Fatalf("the DM must be cached per Slack id: %d opens", fp.openCalls)
	}
	st.text = txt("U2")
	v.VerifiedDM(ctx, owner) // relink: U1's entry is evicted
	st.text = txt("U1")
	v.VerifiedDM(ctx, owner)
	if fp.openCalls != 3 {
		t.Fatalf("the previous account's entry must be evicted on relink: %d opens", fp.openCalls)
	}

	for i := 0; i < deliveryCacheMax+200; i++ {
		st.text = txt(fmt.Sprintf("Ubulk%d", i))
		v.VerifiedDM(ctx, uuid.New())
	}
	v.mu.Lock()
	dm, owners := len(v.dm), len(v.owner)
	v.mu.Unlock()
	if dm > deliveryCacheMax || owners > deliveryCacheMax {
		t.Fatalf("cache unbounded: dm=%d owners=%d", dm, owners)
	}
}

func TestCheckIsMatchOnlyForLiveSameChannelAnchor(t *testing.T) {
	v := NewDeliveryVerifier(&countingDeliveryStore{}, &fakePoster{}, nil)
	live := store.SlackRunMessage{ChannelID: "D1"}
	dead := store.SlackRunMessage{ChannelID: "D1", DeliveryInvalidatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
	for _, tc := range []struct {
		name    string
		channel string
		a       store.SlackRunMessage
		want    Verdict
	}{
		{"same channel, live", "D1", live, VerdictMatch},
		{"other channel", "D2", live, VerdictMismatch},
		{"invalidated, same channel", "D1", dead, VerdictMismatch},
	} {
		if got := v.Check(tc.channel, tc.a); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ---- Inbound: resolve clears are bound to the pressed gate; edits fall back to an ephemeral.

// A newer gate card stamped while an Approve is in flight survives the resolve-clear.
func TestResolveClearDoesNotWipeANewerGate(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	pressedTs := e.ls.row.GateTs.String
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	sub.onSubmit = func() { // the notifier re-cards a newer plan while the approve is being submitted
		e.ls.row.GateTs = txt("newer-gate")
		e.ls.row.GateGeneration = pgtype.Int4{Int32: 2, Valid: true}
	}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	a := gateAction(ActionGateApprove, e.rc.ID)
	a.MessageTS = pressedTs
	g.HandleBlockAction(context.Background(), a)

	if e.ls.row.GateTs.String != "newer-gate" {
		t.Fatalf("the newer gate was wiped by the old gate's clear: %+v", e.ls.row)
	}
	if len(e.ls.gateCleared) != 1 || e.ls.gateCleared[0].ExpectedGateTs.String != pressedTs || e.ls.gateCleared[0].ExpectedGateGeneration.Int32 != 1 {
		t.Fatalf("clear not bound to the pressed gate and generation: %+v", e.ls.gateCleared)
	}
}

// A legacy anchor with a NULL generation clears (NULL matches NULL).
func TestResolveClearLegacyNullGeneration(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.ls.row = &store.SlackRunMessage{
		RunID: e.rc.ID, ChannelID: "D1", RootTs: "root1",
		GateTs: txt("gts"), GateState: txt(gateStateOpen),
	}
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)
	g.HandleBlockAction(context.Background(), gateAction(ActionGateApprove, e.rc.ID))

	if len(sub.approvals) != 1 || e.ls.row.GateTs.Valid {
		t.Fatalf("legacy gate must approve and clear: approvals=%+v row=%+v", sub.approvals, e.ls.row)
	}
	if e.ls.gateCleared[0].ExpectedGateGeneration.Valid {
		t.Fatalf("a NULL generation must be sent as NULL: %+v", e.ls.gateCleared[0])
	}
}

// The DB transition already happened, so a card edit that cannot be made falls back to an
// ephemeral with the same text, and the clear still runs.
func TestResolveEditFallsBackToEphemeralWhenOwnerUndeliverableOrEditFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(e *liveEnv)
	}{
		{"edit error", func(e *liveEnv) { e.fp.updateErr = errors.New("slack down") }},
		{"owner opted out", func(e *liveEnv) { e.ls.slackID = "" }},
		{"owner relinked", func(e *liveEnv) { e.relink("U2") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLiveEnv(t, "awaiting_approval")
			e.withPlan()
			e.state("awaiting_approval")
			ts := e.ls.row.GateTs.String
			tc.setup(e)
			edits := len(e.fp.updateBlocks)
			sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
			g := NewGatekeeper(e.ls, sub, e.fp, nil)
			a := gateAction(ActionGateApprove, e.rc.ID)
			a.MessageTS = ts
			g.HandleBlockAction(context.Background(), a)

			if len(sub.approvals) != 1 {
				t.Fatalf("the approval must be recorded: %+v", sub.approvals)
			}
			last := e.fp.ephemerals[len(e.fp.ephemerals)-1]
			if !strings.Contains(last.text, "Plan approved") {
				t.Fatalf("fallback ephemeral missing: %+v", e.fp.ephemerals)
			}
			if tc.name != "edit error" && len(e.fp.updateBlocks) != edits {
				t.Fatalf("no card edit may be attempted: %+v", e.fp.updateBlocks[edits:])
			}
			if len(e.ls.gateCleared) != 1 {
				t.Fatalf("the clear must run after the edit attempt: %+v", e.ls.gateCleared)
			}
		})
	}
}

// The replier ignores a thread under an invalidated anchor, like a thread under no run.
func TestReplierIgnoresInvalidatedAnchor(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.state("running")
	root := e.ls.row.RootTs
	e.ls.row.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	sub := &fakeSubmitter{run: store.Run{ID: e.rc.ID, UserID: e.rc.UserID, Status: "running"}}
	r := NewReplier(e.ls, sub, e.fp, nil)
	r.HandleMessage(context.Background(), MessageReply{SlackUserID: "U1", ChannelID: "D1", ThreadTS: root, MessageTS: "9999.1", Text: "hello"})

	if len(sub.submitted) != 0 || len(e.fp.ephemerals) != 0 || len(e.fp.reactions) != 0 {
		t.Fatalf("a reply under an invalidated anchor must be ignored: %+v %+v", sub.submitted, e.fp.ephemerals)
	}
	// Control: the same reply on a live anchor is submitted.
	e.ls.row.DeliveryInvalidatedAt = pgtype.Timestamptz{}
	r.HandleMessage(context.Background(), MessageReply{SlackUserID: "U1", ChannelID: "D1", ThreadTS: root, MessageTS: "9999.2", Text: "hello"})
	if len(sub.submitted) != 1 {
		t.Fatalf("control: live anchor must accept the reply: %+v", sub.submitted)
	}
}

// Preservation (label: already green before the verifier): of two competing Reject /
// Request-changes presses on one open gate, exactly one wins.
func TestPreservationCompetingRejectAndRequestChangesOneWinner(t *testing.T) {
	e := newLiveEnv(t, "awaiting_approval")
	e.withPlan()
	e.state("awaiting_approval")
	ts := e.ls.row.GateTs.String
	sub := &fakeSubmitter{run: awaitingRun(e.rc.ID, e.rc.UserID)}
	g := NewGatekeeper(e.ls, sub, e.fp, nil)

	rej := gateAction(ActionGateReject, e.rc.ID)
	rej.MessageTS = ts
	rc := gateAction(ActionGateRequestChanges, e.rc.ID)
	rc.MessageTS = ts
	g.HandleBlockAction(context.Background(), rej)
	g.HandleBlockAction(context.Background(), rc)

	if e.ls.row.GateState.String != gateStateRejectPending {
		t.Fatalf("the first press must win: %+v", e.ls.row)
	}
	pending := 0
	for _, c := range e.ls.gateSetIf {
		if c.GateState.String == gateStateRevisePending {
			pending++
		}
	}
	if pending != 0 {
		t.Fatalf("the loser must not have moved the gate: %+v", e.ls.gateSetIf)
	}
}
