package slacksvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 x #4847 M2: an accepted answer asks the notifier for a card refresh carrying its notice
// slot; a refresh the notifier could not deliver tells the person, once, through the worker.

// A button answer: the request names the card it was bound to, the slot starts with its ACK done,
// and an undelivered edit offers the notice (with the chosen label) to the worker.
func TestQuestionPressPublishesASlotThatSendsTheLabelNotice(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	var jobs []func(context.Context)
	e.qa.SetNoticeOffer(func(job func(context.Context)) bool { jobs = append(jobs, job); return true })
	decided := 0
	e.qa.SetOnDecision(func(uuid.UUID) { decided++ })
	e.press(t, "slack_q_option_1")

	if len(e.pub.reqs) != 1 || decided != 1 {
		t.Fatalf("one refresh request and one decision expected: reqs %d decided %d", len(e.pub.reqs), decided)
	}
	req := e.pub.reqs[0]
	if req.RunID != e.runID || req.QuestionID != "q-1" || req.QuestionTS != qCardTS || req.Slot == nil {
		t.Fatalf("request = %+v, want the card the answer was bound to and a slot", req)
	}
	req.Slot.resolve(true)
	if len(jobs) != 0 {
		t.Fatal("a delivered edit sends no notice")
	}
	req.Slot.resolve(false) // the first resolution stands
	if len(jobs) != 0 {
		t.Fatal("a later contradicting resolve must not send")
	}

	e2 := newQEnv(t, qShapes()["single"])
	var jobs2 []func(context.Context)
	e2.qa.SetNoticeOffer(func(job func(context.Context)) bool { jobs2 = append(jobs2, job); return true })
	e2.press(t, "slack_q_option_1")
	e2.pub.reqs[0].Slot.resolve(false)
	e2.pub.reqs[0].Slot.resolve(false)
	if len(jobs2) != 1 {
		t.Fatalf("one notice job expected, got %d", len(jobs2))
	}
	jobs2[0](context.Background())
	if len(e2.poster.ephemerals) != 1 || e2.poster.ephemerals[0].text != "Answer submitted · Both" {
		t.Fatalf("notice = %+v, want \"Answer submitted · Both\"", e2.poster.ephemerals)
	}
}

// An already-submitted press refreshes the card with no slot, so it never sends a notice.
func TestQuestionAlreadySubmittedRefreshCarriesNoSlot(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.st.receipt = &store.AnswerSubmissionReceipt{RunID: e.runID, QuestionID: "q-1"}
	e.press(t, "slack_q_option_1")
	if len(e.pub.reqs) != 1 || e.pub.reqs[0].Slot != nil || !strings.Contains(e.lastEphemeral(t), "Already submitted") {
		t.Fatalf("reqs %+v ephemerals %+v", e.pub.reqs, e.poster.ephemerals)
	}
}

// The notifier resolves the request's slot on every way out of the card refresh: delivered when the
// card was edited to submitted (or was already showing it), not delivered when the edit missed, the
// anchor is gone, the card is another question's, or the queue was full.
func TestQuestionCardRefreshResolvesTheSlot(t *testing.T) {
	cardReq := func(e *cardEnv, slot *noticeSlot) QuestionCardRequest {
		return QuestionCardRequest{RunID: e.rc.ID, QuestionID: "q-1", QuestionTS: "qts", Slot: slot}
	}
	var sent int
	offer := func(func(context.Context)) bool { sent++; return true }
	slot := func() *noticeSlot { return newNoticeSlot(slotJob(), true, offer) }
	submitted := func(e *cardEnv) {
		e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	}

	t.Run("edit delivered", func(t *testing.T) {
		sent = 0
		e := newCardEnv(t, qShapes()["single"])
		submitted(e)
		e.n.handleQuestionCardUpdate(context.Background(), cardReq(e, slot()))
		if sent != 0 || len(e.cardEdits()) != 1 {
			t.Fatalf("sent %d edits %+v, want the edit and no notice", sent, e.cardEdits())
		}
		// The memo now shows it: a second refresh edits nothing and still counts as delivered.
		e.n.handleQuestionCardUpdate(context.Background(), cardReq(e, slot()))
		if sent != 0 || len(e.cardEdits()) != 1 {
			t.Fatalf("a memo hit must count as delivered: sent %d edits %d", sent, len(e.cardEdits()))
		}
	})
	t.Run("edit missed", func(t *testing.T) {
		sent = 0
		e := newCardEnv(t, qShapes()["single"])
		submitted(e)
		e.fp.updateErr = errors.New("slack: internal_error")
		e.n.handleQuestionCardUpdate(context.Background(), cardReq(e, slot()))
		if sent != 1 {
			t.Fatalf("an undelivered edit must send the notice once, sent %d", sent)
		}
	})
	t.Run("anchor gone", func(t *testing.T) {
		sent = 0
		e := newCardEnv(t, qShapes()["single"])
		e.fs.msgErr = pgx.ErrNoRows
		e.n.handleQuestionCardUpdate(context.Background(), cardReq(e, slot()))
		if sent != 1 {
			t.Fatalf("an early return must still resolve the slot, sent %d", sent)
		}
	})
	t.Run("the card is another question's", func(t *testing.T) {
		sent = 0
		e := newCardEnv(t, qShapes()["single"])
		submitted(e)
		req := cardReq(e, slot())
		req.QuestionID = "q-other"
		e.n.handleQuestionCardUpdate(context.Background(), req)
		if sent != 1 {
			t.Fatalf("a refresh that does not show this answer must send the notice, sent %d", sent)
		}
	})
	t.Run("queue full resolves at once", func(t *testing.T) {
		sent = 0
		e := newCardEnv(t, qShapes()["single"])
		for i := 0; i < notifierQueue; i++ {
			e.n.PublishQuestionCard(QuestionCardRequest{RunID: e.rc.ID})
		}
		e.n.PublishQuestionCard(cardReq(e, slot()))
		if sent != 1 || len(e.n.qcardCh) != notifierQueue {
			t.Fatalf("sent %d queued %d, want the dropped request's notice and a full queue", sent, len(e.n.qcardCh))
		}
	})
}
