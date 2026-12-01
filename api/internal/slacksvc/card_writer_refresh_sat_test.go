package slacksvc

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// W8: the sync records are bounded. When every slot holds a tainted record and one more taint must
// be remembered, the writer stops trusting any record for the life of the process (and says so
// once): a forced pass always edits, whatever later happens to the table.
func TestCardRefreshW8SaturatedSyncRecordsDisableTheShortcut(t *testing.T) {
	const overflowLog = "forced card redraws will always edit"
	r := newRefreshEnv(t, "O")
	r.steady()
	w := r.n.cards
	w.mu.Lock()
	for i := 0; i < cardMemoMax; i++ {
		w.roots[uuid.New()] = rootRecord{channel: "Dx", root: "r", ambiguous: true}
	}
	w.mu.Unlock()
	state := func() (size int, own rootRecord, haveOwn, overflow bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		own, haveOwn = w.roots[r.id]
		return len(w.roots), own, haveOwn, w.ambiguousOverflow
	}
	forcedPassEdits := func() { // every forced pass in this test is one read, one chat.update, one render
		t.Helper()
		base := r.counts()
		r.n.cards.markForced(r.id, PriorityDecision)
		r.serve(1)
		r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	}

	// An acknowledged edit finds no free slot: it is simply not stored, and it is no ambiguity.
	r.setRender("B")
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	if size, _, have, overflow := state(); size != cardMemoMax || have || overflow {
		t.Fatalf("a success with every slot tainted must not be stored: size=%d stored=%v overflow=%v", size, have, overflow)
	}
	forcedPassEdits()

	// An edit of unknown outcome finds none either: the overflow is set, and logged once however many follow.
	r.setRender("C")
	r.queue(stepLost(timeoutErr()), stepLost(timeoutErr()))
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	r.clk.advance(cardBackoffMin + time.Second)
	r.serve(1) // a second ambiguous outcome
	r.clk.advance(2 * cardBackoffMin)
	r.serve(1) // acknowledged, and still not stored
	if size, _, have, overflow := state(); size != cardMemoMax || have || !overflow {
		t.Fatalf("an unrememberable taint must set the overflow: size=%d stored=%v overflow=%v", size, have, overflow)
	}
	if got := strings.Count(r.logs.String(), overflowLog); got != 1 {
		t.Fatalf("the overflow must be logged once, got %d", got)
	}

	// A slot frees (an untainted record is evicted for the success). The record proves the render,
	// and the overflow still turns the shortcut off.
	w.mu.Lock()
	for id := range w.roots {
		w.roots[id] = rootRecord{channel: "Dy", root: "s"}
		break
	}
	w.mu.Unlock()
	r.setRender("E")
	r.clk.advance(time.Second)
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	size, own, have, overflow := state()
	if size != cardMemoMax || !have || own.syncedFP != "E" || own.ambiguous || !overflow {
		t.Fatalf("the success must evict the untainted record and keep the overflow: size=%d own=%+v stored=%v overflow=%v", size, own, have, overflow)
	}
	forcedPassEdits()

	// A replaced root starts a clean record, which does not clear the overflow either.
	r.cl.slackID = "U2"
	r.n.markCard(r.id, PriorityStatus)
	r.settle()
	r.setRender("F")
	r.clk.advance(time.Second)
	r.n.markCard(r.id, PriorityStatus)
	r.serve(1)
	if _, own, have, overflow := state(); !have || own.root != r.root() || own.syncedFP != "F" || own.ambiguous || !overflow {
		t.Fatalf("the new root's record must be clean and the overflow kept: own=%+v stored=%v overflow=%v", own, have, overflow)
	}
	forcedPassEdits()
	if got := strings.Count(r.logs.String(), overflowLog); got != 1 {
		t.Fatalf("the overflow must still be logged once, got %d", got)
	}
}
