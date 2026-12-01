package slacksvc

import (
	"errors"
	"testing"
	"time"
)

// The first root's anchor insert failing after Slack accepted the post must not strand the run:
// the writer keeps the posted coordinates, stays dirty, and binds the same root on the retry.

func (e *writerCardEnv) gatePosts() int {
	n := 0
	for _, c := range e.fp.blocks {
		if c.thread != "" && len(c.actionIDs) > 0 {
			n++
		}
	}
	return n
}

// A definite insert failure: the retry binds the memoed root (no second root post) and the gate
// is posted with no later run event.
func TestCardFirstRootInsertFailureRetryBindsTheMemoedRoot(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.cl.insertErr = errors.New("db down")
	e.publish("awaiting_approval")
	e.settle()
	if e.row() != nil || e.rootPosts() != 1 {
		t.Fatalf("first pass: want one root post and no anchor: row=%+v posts=%d", e.row(), e.rootPosts())
	}
	e.cl.insertErr = nil
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle() // no new run event
	if e.rootPosts() != 1 {
		t.Fatalf("the retry must not post a second root: %d", e.rootPosts())
	}
	if e.row() == nil || e.row().ChannelID != "D1" || e.row().RootTs != "ts1" {
		t.Fatalf("the memoed root must be the anchor: %+v", e.row())
	}
	if e.gatePosts() != 1 {
		t.Fatalf("the gate must be posted without any later run event: %+v", e.fp.blocks)
	}
	if len(e.fp.deletes) != 0 {
		t.Fatalf("nothing may be deleted: %+v", e.fp.deletes)
	}
}

// A lost insert reply (the row committed): the exact coordinates on the existing anchor count as
// success and the thread is reconciled.
func TestCardFirstRootLostInsertReplyReconcilesTheThread(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.cl.insertLostReply = true
	e.publish("awaiting_approval")
	e.drain() // the state event finds no anchor yet and is dropped: only the reconcile can post the gate
	e.writer()
	e.drain()
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if e.rootPosts() != 1 || e.row() == nil || e.row().RootTs != "ts1" {
		t.Fatalf("one root, the committed anchor: posts=%d row=%+v", e.rootPosts(), e.row())
	}
	if e.gatePosts() != 1 {
		t.Fatalf("the thread must be reconciled (gate posted once): %+v", e.fp.blocks)
	}
	if len(e.fp.deletes) != 0 {
		t.Fatalf("a committed anchor's root must not be deleted: %+v", e.fp.deletes)
	}
}

// The owner's DM changed between the failure and the retry: the memo is not bound, the old
// message is left alone (its insert outcome was unknown) and the new DM gets its own root.
func TestCardFirstRootMemoIsDroppedWhenTheDMChanged(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.insertErr = errors.New("db down")
	e.publish("running")
	e.settle()
	e.cl.insertErr = nil
	e.cl.slackID = "U2"
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if e.row() == nil || e.row().ChannelID != "D2" || e.row().RootTs == "ts1" {
		t.Fatalf("the memo must not be bound to the old DM: %+v", e.row())
	}
	if len(e.fp.deletes) != 0 {
		t.Fatalf("the old message must not be deleted on an ambiguous outcome: %+v", e.fp.deletes)
	}
}

// The run changed between the failed insert and the retry: the bound anchor carries the render the
// message was posted with, so the newer (here final) card is edited in, never stamped over the old one.
func TestCardFirstRootMemoRetryAfterTheRunChangedRefreshesTheCard(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.insertErr = errors.New("db down")
	e.publish("running")
	e.settle()
	e.cl.insertErr = nil
	e.rc().Status = "completed"
	e.n.PublishState(e.id, "completed")
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if e.rootPosts() != 1 || e.row() == nil || e.row().RootTs != "ts1" {
		t.Fatalf("the memoed root must be bound, no second root: posts=%d row=%+v", e.rootPosts(), e.row())
	}
	if e.rootEdits() < 1 {
		t.Fatalf("the stale card must be refreshed: edits=%d", e.rootEdits())
	}
	if !e.row().CardFinalAt.Valid || e.row().CardRenderedStatus.String != "completed|" {
		t.Fatalf("the refreshed card must be recorded as final: %+v", e.row())
	}
}

// A memoed root that committed and was swapped since: the memo is forgotten and the message is not
// deleted (a different anchor does not prove ours never committed).
func TestCardFirstRootMemoWithAMovedAnchorIsForgottenAndTheMessageKept(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.insertLostReply = true
	e.publish("running")
	e.drain()
	e.writer()
	if _, ok := e.n.cards.firstRootMemo(e.id); !ok {
		t.Fatal("precondition: the failed insert must leave a memo")
	}
	moved := *e.row()
	moved.RootTs = "ts-swapped" // the anchor was swapped since
	*e.cl.row = moved
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if _, ok := e.n.cards.firstRootMemo(e.id); ok {
		t.Fatal("the memo must be forgotten")
	}
	if len(e.fp.deletes) != 0 {
		t.Fatalf("the memoed message must not be deleted: %+v", e.fp.deletes)
	}
	if e.rootPosts() != 1 {
		t.Fatalf("no second root: %d", e.rootPosts())
	}
}
