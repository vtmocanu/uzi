package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 x #4847 M2: the verified edit and the exactly-once notice slot.

// countOffer is a NoticeOffer that runs nothing and counts what it was handed.
type countOffer struct {
	n    atomic.Int32
	full bool
}

func (c *countOffer) offer(func(context.Context)) bool {
	c.n.Add(1)
	return !c.full
}

func slotJob() func(context.Context) { return func(context.Context) {} }

// The notice goes out exactly once, in whichever order the card edit's outcome and the ACK arrive,
// and never when the edit was delivered.
func TestNoticeSlotSendsExactlyOnceInEitherOrder(t *testing.T) {
	t.Run("resolve before the ACK waits for it", func(t *testing.T) {
		var c countOffer
		s := newNoticeSlot(slotJob(), false, nil)
		s.resolve(false)
		if c.n.Load() != 0 {
			t.Fatal("sent before the ACK")
		}
		s.afterResponse(c.offer)
		s.afterResponse(c.offer)
		s.resolve(false)
		if got := c.n.Load(); got != 1 {
			t.Fatalf("offered %d times, want exactly 1", got)
		}
	})
	t.Run("ACK before resolve sends at resolve", func(t *testing.T) {
		var c countOffer
		s := newNoticeSlot(slotJob(), false, nil)
		s.afterResponse(c.offer)
		if c.n.Load() != 0 {
			t.Fatal("sent with nothing wanted")
		}
		s.resolve(false)
		s.resolve(false)
		s.afterResponse(c.offer)
		if got := c.n.Load(); got != 1 {
			t.Fatalf("offered %d times, want exactly 1", got)
		}
	})
	t.Run("a delivered edit sends nothing, in either order", func(t *testing.T) {
		var c countOffer
		a := newNoticeSlot(slotJob(), false, nil)
		a.resolve(true)
		a.afterResponse(c.offer)
		b := newNoticeSlot(slotJob(), true, c.offer)
		b.resolve(true)
		b.resolve(false) // a later contradicting resolve is ignored
		if got := c.n.Load(); got != 0 {
			t.Fatalf("offered %d times, want none", got)
		}
	})
	t.Run("a button or reply slot starts with its ACK done", func(t *testing.T) {
		var c countOffer
		s := newNoticeSlot(slotJob(), true, c.offer)
		s.resolve(false)
		s.resolve(false)
		if got := c.n.Load(); got != 1 {
			t.Fatalf("offered %d times, want exactly 1", got)
		}
	})
	t.Run("a full worker drops the notice once and nil slots are safe", func(t *testing.T) {
		c := countOffer{full: true}
		s := newNoticeSlot(slotJob(), true, c.offer)
		s.resolve(false)
		s.resolve(false)
		if got := c.n.Load(); got != 1 {
			t.Fatalf("offered %d times after a drop, want 1 (no retry)", got)
		}
		var nilSlot *noticeSlot
		nilSlot.resolve(false)
		nilSlot.afterResponse(c.offer)
	})
	t.Run("a registry hands a slot out once", func(t *testing.T) {
		var r slotRegistry
		v := ViewSubmission{CallbackID: "uzi_answer", ViewID: "V1"}
		s := newNoticeSlot(slotJob(), false, nil)
		r.put(v, s)
		if r.take(v) != s || r.take(v) != nil {
			t.Fatal("take must return the slot once")
		}
	})
}

type editFx struct {
	ls  *liveStore
	fp  *fakePoster
	pp  *prioPoster
	v   *DeliveryVerifier
	run store.SlackRunMessage
}

func newEditFx() *editFx {
	rc := baseRun("awaiting_approval")
	ls := &liveStore{fakeNotifStore: &fakeNotifStore{rc: rc}, slackID: "U1", user: store.User{ID: rc.UserID}}
	row := store.SlackRunMessage{
		RunID: rc.ID, ChannelID: "D1", RootTs: "root1",
		GateTs: txt("g2"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true},
		QuestionID: txt("q1"), QuestionTs: txt("qts"),
	}
	ls.row = &row
	fp := &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2"}}
	pp := &prioPoster{fakePoster: fp, prios: map[string]Priority{}}
	return &editFx{ls: ls, fp: fp, pp: pp, v: NewDeliveryVerifier(ls, fp, nil), run: row}
}

func (x *editFx) op(kind editKind) editOp {
	return editOp{Kind: kind, RunID: x.run.RunID, OwnerID: x.ls.user.ID, ChannelID: "D1", RootTS: "root1", TS: "g2",
		Fallback: "x", Blocks: gateResolvedBlocks("x"), Generation: pgtype.Int4{Int32: 1, Valid: true}, QuestionID: "q1"}
}

func (x *editFx) run1(op editOp) editResult {
	return editVerified(context.Background(), x.v, x.ls, x.pp, op)
}

// Each operation edits the target ts the OPERATION names, and only while the freshly read anchor
// still wants that edit; a violated predicate sends nothing.
func TestEditVerifiedPerOperationPredicates(t *testing.T) {
	cases := []struct {
		name    string
		kind    editKind
		ts      string
		set     func(op *editOp)
		mutate  func(r *store.SlackRunMessage)
		deliver bool
	}{
		{"after-clear: the anchor names another card", editAfterClear, "g1", nil, nil, true},
		{"after-clear: the anchor still names the card", editAfterClear, "g2", nil, nil, false},
		{"after-clear: gate cleared", editAfterClear, "g2", nil, func(r *store.SlackRunMessage) { r.GateTs = pgtype.Text{} }, true},
		{"still-open: the card is the anchor's", editStillOpen, "g2", nil, nil, true},
		{"still-open: the card is claimed", editStillOpen, "g2", nil, func(r *store.SlackRunMessage) { r.GateState = txt(gateStateSubmitting) }, false},
		{"stray: not the anchor's card", editStray, "g3", nil, nil, true},
		{"stray: it is the anchor's card", editStray, "g2", nil, nil, false},
		{"prior: the anchor names the new card", editPrior, "g1", func(op *editOp) { op.OtherTS = "g2" }, nil, true},
		{"prior: the anchor names another card", editPrior, "g1", func(op *editOp) { op.OtherTS = "g9" }, nil, false},
		{"close: pending on this gate and generation", editClose, "g2", nil, func(r *store.SlackRunMessage) { r.GateClosePending = true }, true},
		{"close: no longer pending", editClose, "g2", nil, nil, false},
		{"close: another generation", editClose, "g2", nil, func(r *store.SlackRunMessage) {
			r.GateClosePending, r.GateGeneration = true, pgtype.Int4{Int32: 2, Valid: true}
		}, false},
		{"question: the anchor names this card and id", editQuestion, "qts", nil, nil, true},
		{"question: another question id", editQuestion, "qts", nil, func(r *store.SlackRunMessage) { r.QuestionID = txt("q2") }, false},
		{"question: another card ts", editQuestion, "qts-old", nil, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newEditFx()
			if tc.mutate != nil {
				tc.mutate(x.ls.row)
			}
			op := x.op(tc.kind)
			op.TS = tc.ts
			if tc.set != nil {
				tc.set(&op)
			}
			res := x.run1(op)
			calls := len(x.fp.updateBlocks)
			if tc.deliver {
				if res.Outcome != editDelivered || calls != 1 || x.fp.updateBlocks[0].ts != tc.ts || x.fp.updateBlocks[0].channel != "D1" {
					t.Fatalf("want one delivered edit of %s in D1, got %+v with %+v", tc.ts, res, x.fp.updateBlocks)
				}
				if got := x.pp.prios[tc.ts]; got != PriorityDecision {
					t.Fatalf("priority = %v, want decision", got)
				}
				return
			}
			if res.Outcome != editSkipped || calls != 0 {
				t.Fatalf("want a skip with no call, got %+v with %+v", res, x.fp.updateBlocks)
			}
		})
	}
}

// The delivery side of the edit: an owner who moved, opted out or is unproven, an invalidated or
// moved anchor, a denied budget and a failing edit each end the way the plan says.
func TestEditVerifiedDeliveryOutcomes(t *testing.T) {
	t.Run("owner relinked to another DM", func(t *testing.T) {
		x := newEditFx()
		x.ls.slackID = "U2"
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editSkipped || res.Verdict != VerdictMismatch || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v, edits %+v", res, x.fp.updateBlocks)
		}
	})
	t.Run("owner undeliverable", func(t *testing.T) {
		x := newEditFx()
		x.ls.slackID = ""
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editSkipped || res.Verdict != VerdictUndeliverable || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("owner unproven", func(t *testing.T) {
		x := newEditFx()
		x.ls.deliveryErr = errors.New("db down")
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editSkipped || res.Verdict != VerdictUnknown || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("anchor invalidated", func(t *testing.T) {
		x := newEditFx()
		x.ls.row.DeliveryInvalidatedAt = pgtype.Timestamptz{Valid: true}
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editSkipped || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("anchor at other coordinates", func(t *testing.T) {
		x := newEditFx()
		op := x.op(editStillOpen)
		op.RootTS = "root-old"
		if res := x.run1(op); res.Outcome != editSkipped || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("budget denial is a skip carrying the denial", func(t *testing.T) {
		x := newEditFx()
		x.fp.updateErr = fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
		res := x.run1(x.op(editStillOpen))
		if res.Outcome != editSkipped || !errors.Is(res.Err, ErrSlackBudgetDenied) {
			t.Fatalf("res = %+v", res)
		}
	})
	t.Run("permanent and retryable failures", func(t *testing.T) {
		x := newEditFx()
		x.fp.updateErr = errors.New("slack: message_not_found")
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editPermanent {
			t.Fatalf("res = %+v, want permanent", res)
		}
		x.fp.updateErr = errors.New("slack: internal_error")
		if res := x.run1(x.op(editStillOpen)); res.Outcome != editRetryable {
			t.Fatalf("res = %+v, want retryable", res)
		}
	})
	t.Run("no verifier never sends", func(t *testing.T) {
		x := newEditFx()
		if res := editVerified(context.Background(), nil, x.ls, x.fp, x.op(editStillOpen)); res.Outcome != editSkipped || len(x.fp.updateBlocks) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})
}
