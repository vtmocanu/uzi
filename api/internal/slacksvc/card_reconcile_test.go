package slacksvc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M3 module 4: thread reconciliation. A missing decision and a pending gate close are
// thread work the card writer hands to the drain as a threadReconcile event after every write or
// skip, even when the card itself needs no edit.

func isGateCard(c blockCall) bool {
	for _, id := range c.actionIDs {
		if id == ActionGateApprove || id == ActionGateApproveOwn {
			return true
		}
	}
	return false
}

func TestCardFailedGatePostIsCompletedByThreadReconcile(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	gateFails := true
	e.fp.blocksErr = func(c blockCall) error {
		if gateFails && isGateCard(c) {
			return fmt.Errorf("slack: boom")
		}
		return nil
	}
	e.publish("awaiting_approval")
	e.settle()
	if e.row() == nil || e.row().GateTs.Valid {
		t.Fatalf("the gate post failed, so nothing may be stamped: %+v", e.row())
	}
	edits := e.rootEdits()

	gateFails = false
	e.n.MarkDecision(e.id) // any mark: the card is unchanged (fingerprint equal) and needs no edit
	e.settle()
	if e.rootEdits() != edits {
		t.Fatal("the card did not change, so no root edit may be made")
	}
	if !e.row().GateTs.Valid || e.row().GateGeneration.Int32 != 1 {
		t.Fatalf("the writer's thread check must have the drain re-post the gate: %+v", e.row())
	}
	gates := 0
	for _, c := range e.fp.blocks {
		if isGateCard(c) && c.fallback == "Plan ready for review in uzi" && c.thread == "ts1" {
			gates++
		}
	}
	if gates < 2 { // the failed attempt, then the delivered one
		t.Fatalf("expected the gate to be retried, saw %d attempts", gates)
	}
}

func TestCardDeniedGateCloseIsRetriedByThreadReconcile(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	if gateTs == "" {
		t.Fatal("no gate was posted")
	}
	deny := true
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if deny && ts == gateTs {
			return fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
		}
		return nil
	}
	e.publish("running")
	e.settle()
	if !e.row().GateTs.Valid || !e.row().GateClosePending {
		t.Fatalf("a denied close keeps the gate and flags it pending: %+v", e.row())
	}
	if len(e.cl.pending) == 0 || e.cl.pending[0].ExpectedGateTs.String != gateTs {
		t.Fatalf("the pending flag must be bound to the gate being closed: %+v", e.cl.pending)
	}

	deny = false
	e.clk.advance(time.Minute) // past the pacing of the retry
	e.settle()
	if e.row().GateTs.Valid || e.row().GateClosePending {
		t.Fatalf("the reconcile must complete the close and clear the pending flag: %+v", e.row())
	}
	closed := false
	for _, c := range e.fp.updateBlocks {
		if c.ts == gateTs && c.fallback == "Plan gate closed" && c.channel == "D1" {
			closed = true
		}
	}
	if !closed {
		t.Fatal("the gate card was never closed")
	}
}

func TestCardGateCloseDoesNotClearUntilTheEditLanded(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return &slack.RateLimitedError{RetryAfter: time.Minute}
		}
		return nil
	}
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if !e.row().GateTs.Valid || !e.row().GateClosePending || len(e.cl.gateCleared) != 0 {
		t.Fatalf("a 429 on the close must keep the gate for the retry: %+v", e.row())
	}
}

func TestCardPermanentCloseFailureStillClears(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return slack.SlackErrorResponse{Err: "message_not_found"}
		}
		return nil
	}
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if e.row().GateTs.Valid || e.row().GateClosePending {
		t.Fatalf("a close that can never land must not be retried forever: %+v", e.row())
	}
}

func TestCardGateCloseInboundClearMidClose(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs, gen := e.row().GateTs, e.row().GateGeneration
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs.String { // the owner's press resolved the gate while our edit was in flight
			_, _ = e.cl.ClearSlackRunGateIf(context.Background(), store.ClearSlackRunGateIfParams{
				RunID: e.id, ChannelID: e.row().ChannelID, RootTs: e.row().RootTs, ExpectedGateTs: gateTs, ExpectedGateGeneration: gen,
			})
		}
		return nil
	}
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if e.row().GateTs.Valid || e.row().GateClosePending {
		t.Fatalf("the gate must end closed: %+v", e.row())
	}
	if len(e.cl.gateCleared) != 2 {
		t.Fatalf("the inbound clear and ours (which finds nothing): %+v", e.cl.gateCleared)
	}
	e.settle()
	if len(e.cl.pending) != 1 {
		t.Fatalf("a settled gate must not be flagged again: %+v", e.cl.pending)
	}
}

func TestCardGateCloseLegacyNullGeneration(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.row().GateTs, e.row().GateState = txt("g-legacy"), txt(gateStateOpen) // GateGeneration stays NULL
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if len(e.cl.pending) != 1 || e.cl.pending[0].ExpectedGateGeneration.Valid || e.cl.pending[0].ExpectedGateTs.String != "g-legacy" {
		t.Fatalf("a legacy gate is bound by ts with a NULL generation: %+v", e.cl.pending)
	}
	if e.row().GateTs.Valid {
		t.Fatalf("the legacy gate must close and clear: %+v", e.row())
	}
}

func TestCardGateCloseRestartWithPendingSet(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	// The process restarted after a close was decided but not delivered: the gate and the flag are
	// in the database, nothing is in memory.
	e.row().GateTs, e.row().GateState, e.row().GateGeneration = txt("g-old"), txt(gateStateOpen), pgtype.Int4{Int32: 1, Valid: true}
	e.row().GateClosePending = true
	e.n.MarkDecision(e.id)
	e.settle()
	if e.row().GateTs.Valid || e.row().GateClosePending {
		t.Fatalf("the writer's thread check must find the pending close and have the drain finish it: %+v", e.row())
	}
	if _, ok := findUpdateBlock(e.fp.updateBlocks, "g-old"); !ok {
		t.Fatal("the old gate card was never closed")
	}
}

func TestCardGateCloseStopsWhenThePendingMarkMatchesNoRow(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.cl.forceMiss = "SetSlackGateClosePendingIf"
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if _, ok := findUpdateBlock(e.fp.updateBlocks, gateTs); ok {
		t.Fatal("a close for a gate that moved on must not edit anything")
	}
	if !e.row().GateTs.Valid || len(e.cl.gateCleared) != 0 {
		t.Fatalf("and must clear nothing: %+v", e.row())
	}
}

func TestCardReconcileEventRunsOnlyGateQuestionAndClose(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	e.row().GateTs, e.row().GateGeneration = pgtype.Text{}, pgtype.Int4{} // the gate card was lost
	roots, edits := e.rootPosts(), e.rootEdits()
	e.n.handle(context.Background(), stateEvent{runID: e.id, reconcile: true})
	if !e.row().GateTs.Valid {
		t.Fatal("the reconcile must re-post the missing gate")
	}
	if e.rootPosts() != roots || e.rootEdits() != edits {
		t.Fatal("a reconcile never touches the root")
	}
}

func TestCardMissingDecisionSelection(t *testing.T) {
	type tc struct {
		name   string
		status string
		count  int64
		rev    int64 // run's gate revision
		anchor store.SlackRunMessage
		qid    string
		want   bool
	}
	gate := func(gen int32, rev int64) store.SlackRunMessage {
		a := store.SlackRunMessage{GateTs: txt("g"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: gen, Valid: true}}
		if rev > 0 {
			a.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
		}
		return a
	}
	// A held claim: a decision (here a revise) is in flight on the current card.
	revising := gate(1, 1)
	revising.GateState = txt(gateStateSubmitting)
	revising.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	revising.GateClaimKind = txt(GateClaimRevise)
	revising.GateClaimPriorState = txt(gateStateOpen)
	revising.GateClaimedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	q1 := runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{questionItem()}}
	q1Digest := runquestion.Digest(q1)
	q1Raw, err := json.Marshal(q1)
	if err != nil {
		t.Fatal(err)
	}
	cases := []tc{
		{"gate current", "awaiting_approval", 1, 1, gate(1, 1), "", false},
		{"revise in flight", "awaiting_approval", 1, 1, revising, "", false},
		{"first gate plan failure", "awaiting_approval", 1, 1, store.SlackRunMessage{}, "", true},
		{"higher generation", "awaiting_approval", 2, 2, gate(1, 1), "", true},
		{"equal generation, higher revision", "awaiting_approval", 1, 3, gate(1, 2), "", true},
		{"plan not flushed yet", "awaiting_approval", 0, 1, store.SlackRunMessage{}, "", false},
		{"swap reset", "awaiting_approval", 3, 3, store.SlackRunMessage{ChannelID: "D2", RootTs: "new"}, "", true},
		{"question not posted", "awaiting_input", 1, 0, store.SlackRunMessage{}, "q-1", true},
		{"question posted", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2"), QuestionDigest: txt(q1Digest)}, "q-1", false},
		{"question posted, legacy NULL digest", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2")}, "q-1", true},
		{"question id set, no ts, no digest", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1")}, "q-1", false},
		{"question id set, no ts, empty digest", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionDigest: txt("")}, "q-1", false},
		{"question posted, empty digest", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2"), QuestionDigest: txt("")}, "q-1", true},
		{"question posted, digest differs from the payload", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2"), QuestionDigest: txt("0123456789abcdef")}, "q-1", true},
		{"question posted, payload-less sentinel", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2"), QuestionDigest: txt(runquestion.NoPayloadDigest)}, "q-1", false},
		{"new question while the old one's ts is set", "awaiting_input", 1, 0, store.SlackRunMessage{QuestionID: txt("q-1"), QuestionTs: txt("1.2"), QuestionDigest: txt(q1Digest)}, "q-2", true},
		{"question not durable yet", "awaiting_input", 1, 0, store.SlackRunMessage{}, "", false},
		{"gate left open past awaiting_approval", "running", 1, 1, gate(1, 1), "", true},
		{"running, nothing open", "running", 1, 1, store.SlackRunMessage{}, "", false},
		{"pending close", "running", 1, 1, store.SlackRunMessage{GateClosePending: true}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newWriterCardEnv(t, c.status)
			e.cl.planCount = c.count
			e.cl.question = q1Raw
			rc := *e.rc()
			rc.Status, rc.GateRevision, rc.LatestQuestionID = c.status, c.rev, c.qid
			e.n.cardThreadWork(context.Background(), rc, c.anchor)
			got := false
			select {
			case ev := <-e.n.ch:
				got = ev.reconcile && ev.runID == e.id
			default:
			}
			if got != c.want {
				t.Fatalf("reconcile enqueued = %v, want %v", got, c.want)
			}
		})
	}
}

func TestCardReconcileEnqueueIsOnePerRunAndNeverBlocks(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	for i := 0; i < 5; i++ {
		e.n.enqueueReconcile(e.id)
	}
	if len(e.n.ch) != 1 {
		t.Fatalf("one queued reconcile per run until the drain takes it, got %d", len(e.n.ch))
	}
	for len(e.n.ch) < cap(e.n.ch) { // fill the queue
		e.n.ch <- stateEvent{}
	}
	done := make(chan struct{})
	go func() {
		e.n.enqueueReconcile(newWriterCardEnv(t, "running").id)
		e.n.afterRootMoved(*e.rc())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueueing into a full drain queue blocked")
	}
}

func TestCardGateCardIsNotPostedTwiceAcrossWriterAndDrain(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.publish("awaiting_approval")
	e.settle()
	e.n.MarkDecision(e.id)
	e.n.PublishState(e.id, "awaiting_approval") // a redundant re-broadcast
	e.settle()
	gates := 0
	for _, c := range e.fp.blocks {
		if isGateCard(c) {
			gates++
		}
	}
	if gates != 1 || strings.Count(e.logs.String(), "level=ERROR") != 0 {
		t.Fatalf("exactly one gate card, got %d (logs %s)", gates, e.logs.String())
	}
}
