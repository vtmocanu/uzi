package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Rework of PRD #4845 M3 module 4: the priority a mid-write mark leaves behind, the plan-block
// fallback on create and replace, read permits spent only on reads, the gate-close retry floor,
// a full drain queue, and an unhashable render.

// A decision pass during which telemetry marks land must leave only telemetry behind: the 20 s
// floor applies to what is left, however many passes follow.
func TestCardTelemetryMarksDuringADecisionPassKeepTheFloor(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.showDetails() // the edits are driven by now-note changes, which a compact card does not show
	e.steady("running")
	base := e.edits()
	e.src.onRead = func() { // a telemetry mark lands during every read
		e.bumpNote("mid-read")
		e.telemetry()
	}
	e.bumpNote("decision")
	e.n.markCard(e.id, PriorityDecision)
	if got := e.writer(); got != 1 || e.edits() != base+1 {
		t.Fatalf("the decision pass must be served once: served=%d edits=%d", got, e.edits()-base)
	}
	for i := 0; i < 9; i++ {
		e.clk.advance(time.Second)
		if got := e.writer(); got != 0 {
			t.Fatalf("pass %d: telemetry left by a decision pass ran inside the floor", i)
		}
	}
	if e.edits() != base+1 {
		t.Fatalf("the floor must hold: %d edits", e.edits()-base)
	}
	e.clk.advance(11 * time.Second) // 20 s after the decision write
	if got := e.writer(); got != 1 {
		t.Fatalf("the telemetry mark must be served once the floor is over: %d", got)
	}
	if e.fp.prios[len(e.fp.prios)-1] != PriorityTelemetry {
		t.Fatalf("the left-over mark must be admitted as telemetry: %v", e.fp.prios)
	}
}

func rejectPlanOnTopLevelPosts(thread string, blks []slack.Block) error {
	if thread == "" && hasPlanBlock(blks) {
		return slack.SlackErrorResponse{Err: "invalid_blocks"}
	}
	return nil
}

func TestCardCreateRetriesOnceWithPlanListAndRemembers(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.fp.postErr = rejectPlanOnTopLevelPosts
	e.steady("running")
	if len(e.fp.posted) != 2 || !hasPlanBlock(e.fp.posted[0]) || hasPlanBlock(e.fp.posted[1]) {
		t.Fatalf("the root must be posted again with the plan as a list: %d posts", len(e.fp.posted))
	}
	if !e.n.cards.noPlan.Load() {
		t.Fatal("the process memo must be set")
	}
	if len(e.cl.upserted) != 1 || !e.cl.upserted[0].CardFingerprint.Valid {
		t.Fatalf("the root must be recorded with the fingerprint of what was posted: %+v", e.cl.upserted)
	}
	base := e.edits()
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base {
		t.Fatal("the recorded fingerprint must match the list render, so an unchanged card is not edited")
	}
}

func TestCardReplaceRetriesOnceWithPlanListAndRemembers(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.fp.postErr = rejectPlanOnTopLevelPosts
	posts := len(e.fp.posted)
	e.cl.slackID = "U2" // the owner relinked: the anchor is replaced
	e.n.markCard(e.id, PriorityStatus)
	e.settle()
	got := e.fp.posted[posts:]
	if len(got) != 2 || !hasPlanBlock(got[0]) || hasPlanBlock(got[1]) {
		t.Fatalf("the replacement must be posted again with the plan as a list: %d posts", len(got))
	}
	if e.row().ChannelID != "D2" || !e.n.cards.noPlan.Load() {
		t.Fatalf("anchor not moved or memo not set: %+v", e.row())
	}
	if len(e.cl.swapped) != 1 || !e.cl.swapped[0].CardFingerprint.Valid {
		t.Fatalf("the swap must carry the fingerprint: %+v", e.cl.swapped)
	}
}

// perRunStore gives the runs of one user no deliverable DM.
type perRunStore struct {
	*cardLive
	unlinkedUser uuid.UUID
	unlinked     map[uuid.UUID]bool // run ids owned by unlinkedUser
}

func (p *perRunStore) GetSlackRunContext(ctx context.Context, id uuid.UUID) (store.GetSlackRunContextRow, error) {
	rc, err := p.cardLive.GetSlackRunContext(ctx, id)
	if p.unlinked[id] {
		rc.ID, rc.UserID = id, p.unlinkedUser
	}
	return rc, err
}

func (p *perRunStore) GetSlackDeliveryForUser(ctx context.Context, u uuid.UUID) (pgtype.Text, error) {
	if u == p.unlinkedUser {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	return p.cardLive.GetSlackDeliveryForUser(ctx, u)
}

func unlinkedEnv(t *testing.T) (*writerCardEnv, []uuid.UUID) {
	t.Helper()
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	st := &perRunStore{cardLive: e.cl, unlinkedUser: uuid.New(), unlinked: map[uuid.UUID]bool{}}
	e.n.store = st
	e.n.verifier = NewDeliveryVerifier(st, e.fp, nil)
	ids := make([]uuid.UUID, 300)
	for i := range ids {
		ids[i] = uuid.New()
		st.unlinked[ids[i]] = true
	}
	return e, ids
}

func TestCardUnlinkedTelemetryBurnsNoReadPermits(t *testing.T) {
	e, ids := unlinkedEnv(t)
	base, reads := e.edits(), e.src.reads()
	for _, id := range ids {
		e.n.markCard(id, PriorityTelemetry)
	}
	e.writer()
	if e.src.reads() != reads {
		t.Fatalf("an undeliverable owner's runs must cost no card read: %d", e.src.reads()-reads)
	}
	e.bumpNote("decision")
	e.n.markCard(e.id, PriorityDecision)
	if got := e.writer(); got != 1 || e.edits() != base+1 {
		t.Fatalf("a linked run's decision mark must be served in the same minute: served=%d edits=%d", got, e.edits()-base)
	}
}

func TestCardUnlinkedTelemetryDoesNotStarveALinkedRun(t *testing.T) {
	e, ids := unlinkedEnv(t)
	base := e.edits()
	e.clk.advance(25 * time.Second) // the linked run's floor is over
	for _, id := range ids {
		e.n.markCard(id, PriorityTelemetry)
	}
	e.bumpNote("linked")
	e.telemetry()
	e.writer()
	if e.edits() != base+1 {
		t.Fatalf("sustained unlinked telemetry must not hold back a linked run's: %d edits", e.edits()-base)
	}
}

func TestCardUndeliverableOwnerIsBackedOffUntilRelinked(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.slackID = ""
	e.publish("running")
	e.settle()
	calls := e.cl.deliveryCalls
	if calls == 0 || e.rootPosts() != 0 {
		t.Fatalf("the unlinked owner must be checked and nothing posted: calls=%d posts=%d", calls, e.rootPosts())
	}
	e.clk.advance(time.Second)
	e.telemetry()
	e.settle()
	if e.cl.deliveryCalls != calls {
		t.Fatal("an owner found undeliverable must not be re-checked inside the backoff")
	}
	e.cl.slackID = "U1"
	e.cl.user = store.User{ID: e.rc().UserID}
	e.cl.userRuns = []uuid.UUID{e.id}
	e.n.OnLinkConfirmed("U1")
	e.settle()
	if e.rootPosts() != 1 {
		t.Fatalf("a confirmed link must lift the backoff and give the run its card: %d", e.rootPosts())
	}
}

// admitNowPoster says the budget has a token right now, so only the writer's own floor paces a retry.
type admitNowPoster struct {
	*cardPoster
	clk *budgetClock
}

func (p *admitNowPoster) NextAdmission(string, Priority) time.Time { return p.clk.now() }

func TestCardGateCloseRetriesBackOffAndDouble(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	if gateTs == "" {
		t.Fatal("no gate was posted")
	}
	e.n.poster = &admitNowPoster{cardPoster: e.fp, clk: e.clk}
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return errors.New("boom")
		}
		return nil
	}
	closes := func() int {
		n := 0
		for _, c := range e.fp.updateBlocks {
			if c.fallback == "Plan gate closed" {
				n++
			}
		}
		return n
	}
	e.publish("running")
	e.settle()
	a0 := closes()
	if a0 < 1 || a0 > 2 {
		t.Fatalf("a failed close with tokens available must not be retried at line rate: %d attempts", a0)
	}
	e.clk.advance(25 * time.Second)
	e.settle()
	if closes() != a0 {
		t.Fatalf("no retry inside the 30 s floor: %d -> %d", a0, closes())
	}
	e.clk.advance(36 * time.Second) // 61 s
	e.settle()
	a1 := closes()
	if a1 <= a0 {
		t.Fatal("the close must be retried once the floor is over")
	}
	e.clk.advance(40 * time.Second)
	e.settle()
	if closes() != a1 {
		t.Fatalf("the backoff must have doubled: retried again after 40 s (%d -> %d)", a1, closes())
	}
	if !e.row().GateClosePending || !e.row().GateTs.Valid {
		t.Fatal("the gate and its pending flag must be kept until the close lands")
	}
}

func fillQueue(n *Notifier) {
	for {
		select {
		case n.ch <- stateEvent{}:
		default:
			return
		}
	}
}

func discardQueue(n *Notifier) {
	for {
		select {
		case <-n.ch:
		default:
			return
		}
	}
}

func gateInThread(e *writerCardEnv, root string) bool {
	for _, b := range e.fp.blocks {
		if b.thread == root && len(b.actionIDs) > 0 {
			return true
		}
	}
	return false
}

func TestCardFullQueueAfterRootMovedRemarksTheRun(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	e.cl.slackID = "U2"
	e.rc().Status = "awaiting_approval"
	e.n.markCard(e.id, PriorityStatus)
	fillQueue(e.n)
	e.n.cards.pass(context.Background()) // replaces the root; its state event finds the queue full
	discardQueue(e.n)
	if e.row().ChannelID != "D2" || e.row().GateTs.Valid {
		t.Fatalf("the root must have moved with the gate reset: %+v", e.row())
	}
	if _, ok := e.marks()[e.id]; !ok {
		t.Fatal("the dropped event must leave the run marked")
	}
	e.clk.advance(cardQueueRetry + time.Second)
	e.settle()
	if !gateInThread(e, e.row().RootTs) {
		t.Fatalf("a quiet run must get its gate in the new thread: %+v", e.fp.blocks)
	}
}

func TestCardFullQueueOnReconcileRemarksTheRun(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	e.rc().Status = "awaiting_approval"
	e.n.markCard(e.id, PriorityStatus)
	fillQueue(e.n)
	e.n.cards.pass(context.Background()) // edits the card; the thread check finds a missing gate
	discardQueue(e.n)
	if gateInThread(e, e.row().RootTs) {
		t.Fatal("the gate must not have been posted yet")
	}
	if _, ok := e.marks()[e.id]; !ok {
		t.Fatal("the dropped reconcile must leave the run marked")
	}
	e.clk.advance(cardQueueRetry + time.Second)
	e.settle()
	if !gateInThread(e, e.row().RootTs) {
		t.Fatalf("a quiet run must get its gate: %+v", e.fp.blocks)
	}
}

func TestCardEmptyFingerprintNeverMatchesAndIsStoredNull(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.n.cards.fingerprint = func(string, []slack.Block) string { return "" }
	e.steady("running")
	if len(e.cl.upserted) != 1 || e.cl.upserted[0].CardFingerprint.Valid {
		t.Fatalf("an empty fingerprint must be stored as NULL: %+v", e.cl.upserted)
	}
	e.row().CardFingerprint = pgtype.Text{Valid: true} // an empty one stored by an older build
	base := e.edits()
	e.n.markCard(e.id, PriorityDecision)
	e.writer()
	if e.edits() != base+1 {
		t.Fatal("an unhashable render must always be written, never treated as unchanged")
	}
	if last := e.cl.renders[len(e.cl.renders)-1]; last.CardFingerprint.Valid {
		t.Fatalf("the render record must hold NULL: %+v", last)
	}
}

// A run with no recorded write must not win every tie against runs whose last write is known.
func TestCardNeverWrittenRunDoesNotWinTiesAgainstTheOldestWrite(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.clk.advance(25 * time.Second)
	other := uuid.New() // never written
	e.n.markCard(other, PriorityTelemetry)
	e.bumpNote("old write")
	e.telemetry()
	reads := e.src.reads()
	e.n.cards.pass(context.Background())
	if e.src.reads() != reads+1 || e.src.calls[reads] != e.id {
		t.Fatalf("the run with the oldest write must be served first: %v", e.src.calls[reads:])
	}
}
