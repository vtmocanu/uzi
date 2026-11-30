package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func (e *writerCardEnv) armedWakes() int {
	w := e.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.wakes)
}

// A retryable failure of the repair edit arms the close retry wake and backs off: a second redundant
// awaiting_approval event before the wake makes no further edit.
func TestCloseRepairRetryableFailureBacksOff(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return errors.New("slack unavailable")
		}
		return nil
	}
	wakes := e.armedWakes()
	e.backToApproval()
	if len(editsAt(e, gateTs)) != 1 || !e.row().GateClosePending {
		t.Fatalf("the first repair must try once and keep the flag: edits %d row %+v", len(editsAt(e, gateTs)), e.row())
	}
	if e.armedWakes() != wakes+1 {
		t.Fatalf("the failed repair must arm one retry wake: before %d after %d", wakes, e.armedWakes())
	}
	e.backToApproval()
	e.backToApproval()
	if got := len(editsAt(e, gateTs)); got != 1 {
		t.Fatalf("redundant events during the back-off must not re-edit: %d edits", got)
	}
}

// A repair skipped because the owner's DM moved asks the card writer to replace the root.
func TestCloseRepairMismatchMarksTheCard(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	e.cl.slackID = "U2" // the owner relinked to another DM than the anchor's
	if _, ok := e.marks()[e.id]; ok {
		t.Fatalf("precondition: no mark yet: %+v", e.marks())
	}
	// The repair is called directly: the state event handler marks the card itself, which would
	// hide whether the repair did.
	anchor := *e.row()
	reset, st := e.n.repairPendingClose(context.Background(), *e.rc(), &anchor, "base")
	if reset || st != stepOK || len(editsAt(e, gateTs)) != 0 {
		t.Fatalf("no edit may go to the old DM: reset=%v step=%v edits=%+v", reset, st, editsAt(e, gateTs))
	}
	if _, ok := e.marks()[e.id]; !ok {
		t.Fatalf("a mismatch must mark the card for root replacement: %+v", e.marks())
	}
	if !e.row().GateClosePending {
		t.Fatalf("the flag stays for the later repair: %+v", e.row())
	}
}

// Without the card bookkeeping store the repair makes no edit and does not panic.
func TestCloseRepairWithoutCardStoreIsANoOp(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	anchor := *e.row()
	e.n.cardStore = nil
	reset, st := e.n.repairPendingClose(context.Background(), *e.rc(), &anchor, "base")
	if reset || st != stepOK || len(editsAt(e, gateTs)) != 0 {
		t.Fatalf("reset=%v step=%v edits=%d", reset, st, len(editsAt(e, gateTs)))
	}
}

// After a retryable repair failure the armed gate-close wake re-drives the repair once the back-off
// has passed: the edit is made again, the pending flag clears, and exactly two edits were made.
func TestCloseRepairRetryWakeRedrivesAfterTheBackoff(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	failing := true
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if failing && ts == gateTs {
			return errors.New("slack unavailable")
		}
		return nil
	}
	e.backToApproval()
	if len(editsAt(e, gateTs)) != 1 || !e.row().GateClosePending {
		t.Fatalf("the first repair must try once and keep the flag: edits %d row %+v", len(editsAt(e, gateTs)), e.row())
	}
	failing = false
	e.settle()
	if len(editsAt(e, gateTs)) != 1 || !e.row().GateClosePending {
		t.Fatalf("nothing may be re-driven before the back-off has passed: edits %d", len(editsAt(e, gateTs)))
	}
	e.clk.advance(backoffFor(1) + time.Second)
	e.settle()
	if got := len(editsAt(e, gateTs)); got != 2 {
		t.Fatalf("the wake must re-drive the repair exactly once: %d edits", got)
	}
	if e.row().GateClosePending {
		t.Fatalf("the delivered repair must clear the flag: %+v", e.row())
	}
}

// A successful repair resets the close back-off: a later failure arms the first interval again,
// not an escalated one.
func TestCloseRepairSuccessResetsTheBackoff(t *testing.T) {
	e, gateTs := closeRepairEnv(t)
	failing := true
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if failing && ts == gateTs {
			return errors.New("slack unavailable")
		}
		return nil
	}
	e.backToApproval() // first failure: one fail recorded
	failing = false
	e.clk.advance(backoffFor(1) + time.Second)
	e.settle() // the wake repairs the card and clears the flag
	if e.row().GateClosePending {
		t.Fatalf("precondition: the repair must have succeeded: %+v", e.row())
	}

	failing = true
	e.row().GateClosePending = true
	e.backToApproval()
	w := e.n.cards
	w.mu.Lock()
	st := w.gateClose[e.id]
	w.mu.Unlock()
	if st.fails != 1 || !st.retryAt.Equal(w.now().Add(backoffFor(1))) {
		t.Fatalf("a failure after a success must arm the first interval: fails %d retryAt %v now %v", st.fails, st.retryAt, w.now())
	}
}
