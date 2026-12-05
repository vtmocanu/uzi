package slacksvc

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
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

// cardEnv is a notifier over a run parked on question q-1 whose card is on screen at ts "qts".
type cardEnv struct {
	rc store.GetSlackRunContextRow
	fs *fakeNotifStore
	fp *fakePoster
	n  *Notifier
}

func newCardEnv(t *testing.T, p runquestion.Payload) *cardEnv {
	t.Helper()
	rc := baseRun("awaiting_input")
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeNotifStore{
		rc: rc, delivery: txt("U123"), question: raw,
		msg: store.SlackRunMessage{
			RunID: rc.ID, ChannelID: "D1", RootTs: "root1",
			QuestionID: txt(p.QuestionID), QuestionTs: txt("qts"), QuestionDigest: txt(runquestion.Digest(p)),
		},
		crossCheckRun: store.Run{ID: rc.ID, Status: "awaiting_input", OpenQuestionID: txt(p.QuestionID)},
	}
	fp := &fakePoster{dmChannel: "D1"}
	return &cardEnv{rc: rc, fs: fs, fp: fp, n: NewNotifier(fs, fp, fixedBase, nil)}
}

func (e *cardEnv) cardEdits() []updateBlockCall {
	var out []updateBlockCall
	for _, u := range e.fp.updateBlocks {
		if u.ts == "qts" {
			out = append(out, u)
		}
	}
	return out
}

func (e *cardEnv) publish(runID uuid.UUID) {
	e.n.PublishQuestionCard(QuestionCardRequest{RunID: runID})
	e.n.handleQuestionCardUpdate(context.Background(), <-e.n.qcardCh)
}

// A button answer: the card becomes "Answer submitted · <label>" with no buttons, and a second
// refresh edits nothing.
func TestQuestionCardShowsSubmittedWithLabel(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	e.publish(e.rc.ID)
	e.publish(e.rc.ID)

	edits := e.cardEdits()
	if len(edits) != 1 {
		t.Fatalf("one edit expected, redundant refreshes must be no-ops: %+v", edits)
	}
	if edits[0].sectionText != "Answer submitted · Both" || len(edits[0].actionIDs) != 0 {
		t.Fatalf("card = %+v", edits[0])
	}
	if len(e.fp.blocks) != 0 {
		t.Fatalf("an edit, never a new post: %+v", e.fp.blocks)
	}
}

// A modal or thread-reply answer has no label: "Answer submitted", and nothing the user wrote
// is echoed back.
func TestQuestionCardAfterThreadReplyEchoesNoFreeText(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1"}
	e.publish(e.rc.ID)

	edits := e.cardEdits()
	if len(edits) != 1 || edits[0].sectionText != "Answer submitted" || len(edits[0].actionIDs) != 0 {
		t.Fatalf("card = %+v", edits)
	}
}

// The receipt's label is itself model-authored: it takes the same scrub and escape as a button.
func TestQuestionCardSubmittedLabelIsScrubbedAndEscaped(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1",
		AnswerLabel: txt("<@U0HOSTILE> " + "ghp_" + strings.Repeat("B", 36))}
	e.publish(e.rc.ID)
	got := e.cardEdits()[0].sectionText
	if strings.Contains(got, "<@U0HOSTILE>") || strings.Contains(got, "ghp_") {
		t.Fatalf("label leaked: %q", got)
	}
}

// "Question closed" after a cancellation: the run's next state event edits the card.
func TestQuestionCardClosesWhenTheRunLeavesAwaitingInput(t *testing.T) {
	for _, status := range []string{"cancelled", "running", "queued", "failed"} {
		t.Run(status, func(t *testing.T) {
			e := newCardEnv(t, qShapes()["single"])
			e.fs.rc.Status = status
			e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: status})

			edits := e.cardEdits()
			if len(edits) != 1 || edits[0].sectionText != "Question closed" || len(edits[0].actionIDs) != 0 {
				t.Fatalf("card edits = %+v", edits)
			}
			// A second event for the same live state edits nothing more. (A terminal event
			// drops the run's memo, so a duplicate terminal event may repeat the idempotent edit.)
			e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: status})
			if len(e.cardEdits()) != 1 && !isTerminalStatus(status) {
				t.Fatalf("closed once: %+v", e.cardEdits())
			}
		})
	}
}

// Closed outranks submitted: a receipt does not keep the card on "Answer submitted" once the
// run has moved on.
func TestQuestionCardClosedOutranksSubmitted(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	e.fs.crossCheckRun.Status = "running"
	e.fs.crossCheckRun.OpenQuestionID = pgNullText()
	e.publish(e.rc.ID)
	if edits := e.cardEdits(); len(edits) != 1 || edits[0].sectionText != "Question closed" {
		t.Fatalf("card edits = %+v", edits)
	}
}

// A different question closes the old card and posts the new one.
func TestQuestionCardChangeClosesOldAndPostsNew(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	next := qShapes()["multi_select"]
	next.QuestionID = "q-2"
	raw, _ := json.Marshal(next)
	e.fs.question = raw
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})

	if edits := e.cardEdits(); len(edits) != 1 || edits[0].sectionText != "Question closed" {
		t.Fatalf("the old card must close: %+v", e.fp.updateBlocks)
	}
	if len(e.fp.blocks) != 1 || strings.Join(e.fp.blocks[0].actionIDs, ",") != "slack_q_answer" {
		t.Fatalf("the new card posts with its own buttons: %+v", e.fp.blocks)
	}
	if len(e.fs.questionSet) != 1 || e.fs.questionSet[0].QuestionID.String != "q-2" {
		t.Fatalf("anchor = %+v", e.fs.questionSet)
	}
}

// A card posted again for a question that already has a receipt reads it first.
func TestQuestionCardPostedAgainReadsReceiptFirst(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionID, e.fs.msg.QuestionTs = pgNullText(), pgNullText() // anchor swapped: no card on screen
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})

	if len(e.fs.receiptAsked) == 0 || e.fs.receiptAsked[0].QuestionID != "q-1" {
		t.Fatalf("the receipt must be read before posting: %+v", e.fs.receiptAsked)
	}
	if len(e.fp.blocks) != 1 || e.fp.blocks[0].sectionText != "Answer submitted · Both" || len(e.fp.blocks[0].actionIDs) != 0 {
		t.Fatalf("a recreated card for an answered question has no buttons: %+v", e.fp.blocks)
	}
}

// A card posted fresh (no receipt) carries the buttons; an unreadable receipt posts nothing.
func TestQuestionCardPostsButtonsWhenUnanswered(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionID, e.fs.msg.QuestionTs = pgNullText(), pgNullText()
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})
	if len(e.fp.blocks) != 1 || strings.Join(e.fp.blocks[0].actionIDs, ",") != "slack_q_option_0,slack_q_option_1,slack_q_answer" {
		t.Fatalf("card = %+v", e.fp.blocks)
	}

	e2 := newCardEnv(t, qShapes()["single"])
	e2.fs.msg.QuestionID, e2.fs.msg.QuestionTs = pgNullText(), pgNullText()
	e2.fs.receiptErr = pgx.ErrTxClosed
	e2.n.handle(context.Background(), stateEvent{runID: e2.rc.ID, status: "awaiting_input"})
	if len(e2.fp.blocks) != 0 || len(e2.fs.questionSet) != 0 {
		t.Fatalf("an unknown answer state must not post: %+v", e2.fp.blocks)
	}
}

// A requeue closes the card; the re-park of the SAME question restores it in place (same ts,
// so an answer written before the worker died is still after it).
func TestQuestionCardReparkRestoresOpenCardInPlace(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.rc.Status = "queued"
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "queued"})
	e.fs.rc.Status = "awaiting_input"
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})

	edits := e.cardEdits()
	if len(edits) != 2 || edits[0].sectionText != "Question closed" ||
		strings.Join(edits[1].actionIDs, ",") != "slack_q_option_0,slack_q_option_1,slack_q_answer" {
		t.Fatalf("edits = %+v", edits)
	}
	if len(e.fp.blocks) != 0 || len(e.fs.questionSet) != 0 {
		t.Fatalf("restored in place, never re-posted: %+v %+v", e.fp.blocks, e.fs.questionSet)
	}
}

// A restarted notifier has an empty memo and a previous process may have closed the card: a
// refresh of an open, unanswered question renders the open card once (idempotent), and a second
// refresh edits nothing more.
func TestQuestionCardRefreshWithEmptyMemoRendersOpenCardOnce(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.publish(e.rc.ID)
	e.publish(e.rc.ID)
	edits := e.cardEdits()
	if len(edits) != 1 || strings.Join(edits[0].actionIDs, ",") != "slack_q_option_0,slack_q_option_1,slack_q_answer" {
		t.Fatalf("edits = %+v", edits)
	}
}

// A previous process closed the card ("Question closed" on screen), this process restarted, and
// the run re-parks on the same question: the fresh notifier reopens the card in place.
func TestQuestionCardReopensAfterRestartOnRepark(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"]) // fresh Notifier: nothing remembered about the card
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})
	edits := e.cardEdits()
	if len(edits) != 1 || strings.Join(edits[0].actionIDs, ",") != "slack_q_option_0,slack_q_option_1,slack_q_answer" {
		t.Fatalf("a closed card must reopen with its buttons: %+v", edits)
	}
	if len(e.fp.blocks) != 0 || len(e.fs.questionSet) != 0 {
		t.Fatalf("reopened in place, never re-posted: %+v %+v", e.fp.blocks, e.fs.questionSet)
	}
}

// PublishQuestionCard is called from the answer path and must never block, even with the queue full.
func TestNotifierPublishQuestionCardNeverBlocksWhenFull(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < notifierQueue+5; i++ {
			e.n.PublishQuestionCard(QuestionCardRequest{RunID: e.rc.ID})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PublishQuestionCard blocked on a full queue")
	}
	if got := len(e.n.qcardCh); got != notifierQueue {
		t.Fatalf("queue holds %d, want it capped at %d", got, notifierQueue)
	}
}

// R10 through the notifier: a split credential in the question never reaches the posted card.
func TestQuestionCardPostedCardHasNoCredential(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	p := runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{{
		Question: "use " + token[:10] + "\u200b" + token[10:] + "?",
		Options:  []runquestion.Option{{Label: token[:8] + "\u200b" + token[8:]}},
	}}}
	e := newCardEnv(t, p)
	e.fs.msg.QuestionID, e.fs.msg.QuestionTs = pgNullText(), pgNullText()
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})
	// The notifier may post other messages; the card is the post carrying a question action block.
	var card [][]slack.Block
	for _, blks := range e.fp.blocksRaw {
		ids, _ := blockSummary(blks)
		for _, id := range ids {
			if strings.HasPrefix(id, "slack_q_") {
				card = append(card, blks)
				break
			}
		}
	}
	if len(card) != 1 {
		t.Fatalf("want exactly one posted card, got %d of %d posts", len(card), len(e.fp.blocksRaw))
	}
	const marker = "[redacted]"
	ids, section := blockSummary(card[0])
	if !strings.Contains(section, "use ") || !strings.Contains(section, "?") || !strings.Contains(section, marker) {
		t.Fatalf("card section lost its safe text or the scrub marker: %q", section)
	}
	var label string
	for _, b := range card[0] {
		ab, ok := b.(*slack.ActionBlock)
		if !ok || ab.Elements == nil {
			continue
		}
		for _, el := range ab.Elements.ElementSet {
			if btn, ok := el.(*slack.ButtonBlockElement); ok && strings.HasPrefix(btn.ActionID, "slack_q_option_") && btn.Text != nil {
				label = btn.Text.Text
			}
		}
	}
	if !strings.Contains(label, marker) {
		t.Fatalf("option button label %q (ids %v) lacks the scrub marker", label, ids)
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal the posted card: %v", err)
	}
	if strings.Contains(string(raw), "ghp_") || strings.Contains(string(raw), "AAAAAAAAAA") {
		t.Fatalf("credential leaked: %s", raw)
	}
}

func pgNullText() pgtype.Text { return pgtype.Text{} }

// buttonDigests returns the payload digest carried by every question button in blks.
func buttonDigests(t *testing.T, blks []slack.Block) []string {
	t.Helper()
	var out []string
	for _, b := range blks {
		ab, ok := b.(*slack.ActionBlock)
		if !ok {
			continue
		}
		for _, el := range ab.Elements.ElementSet {
			btn, ok := el.(*slack.ButtonBlockElement)
			if !ok || !strings.HasPrefix(btn.ActionID, "slack_q_") {
				continue
			}
			var v questionButtonValue
			if err := json.Unmarshal([]byte(btn.Value), &v); err != nil {
				t.Fatalf("button %s value: %v", btn.ActionID, err)
			}
			out = append(out, v.Digest)
		}
	}
	return out
}

// reorderedSingle is qShapes()["single"] with its options swapped: the same question id with a
// payload (and so a digest) that differs.
func reorderedSingle() runquestion.Payload {
	p := qShapes()["single"]
	opts := p.Questions[0].Options
	p.Questions[0].Options = []runquestion.Option{opts[1], opts[0]}
	return p
}

func (e *cardEnv) setPayload(t *testing.T, p runquestion.Payload) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	e.fs.question = raw
}

func (e *cardEnv) pass() {
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "awaiting_input"})
}

// A same-id re-park whose options changed retires the old card and posts a new one: the buttons of
// the new card carry the new digest, the anchor records it with the new ts, and a second pass
// does nothing more.
func TestQuestionCardRetiresAndRecardsOnSameIDReparkWithChangedPayload(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.pass()
	if len(e.fs.questionCleared) != 0 || len(e.fp.blocks) != 0 {
		t.Fatalf("setup: an identical payload changes nothing: %+v %+v", e.fs.questionCleared, e.fp.blocks)
	}

	changed := reorderedSingle()
	e.setPayload(t, changed)
	e.pass()

	if len(e.fs.questionCleared) != 1 || e.fs.questionCleared[0].QuestionTs != "qts" || e.fs.questionCleared[0].QuestionID != "q-1" {
		t.Fatalf("the recorded card must be cleared by compare-and-swap: %+v", e.fs.questionCleared)
	}
	edits := e.cardEdits()
	if last := edits[len(edits)-1]; last.sectionText != questionRetiredText || len(last.actionIDs) != 0 {
		t.Fatalf("the old card must be edited to the refreshed text without buttons: %+v", edits)
	}
	editsAfterRecard := len(edits)
	if len(e.fp.blocks) != 1 || len(e.fp.blocks[0].actionIDs) == 0 {
		t.Fatalf("exactly one new card with buttons: %+v", e.fp.blocks)
	}
	if len(e.fs.questionSet) != 1 || e.fs.questionSet[0].QuestionTs.String == "qts" ||
		e.fs.questionSet[0].QuestionDigest.String != runquestion.Digest(changed) {
		t.Fatalf("the new card's ts and the new payload's digest must be recorded: %+v", e.fs.questionSet)
	}
	digests := buttonDigests(t, e.fp.blocksRaw[0])
	if len(digests) == 0 {
		t.Fatalf("the replacement card carries no question buttons")
	}
	for _, d := range digests {
		if d != e.fs.questionSet[0].QuestionDigest.String || d != runquestion.Digest(changed) {
			t.Fatalf("button digest %q must equal the recorded digest %q and Digest(new payload)", d, e.fs.questionSet[0].QuestionDigest.String)
		}
	}

	e.pass()
	if len(e.fs.questionCleared) != 1 || len(e.fp.blocks) != 1 || len(e.cardEdits()) != editsAfterRecard {
		t.Fatalf("a second pass must do nothing: clears=%d posts=%d edits=%d", len(e.fs.questionCleared), len(e.fp.blocks), len(e.cardEdits()))
	}
}

// An identical re-park keeps the card's ts: nothing is cleared and nothing is posted.
func TestQuestionCardIdenticalReparkKeepsTheCard(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.rc.Status = "queued"
	e.n.handle(context.Background(), stateEvent{runID: e.rc.ID, status: "queued"})
	e.fs.rc.Status = "awaiting_input"
	e.pass()
	e.pass()
	if len(e.fs.questionCleared) != 0 || len(e.fp.blocks) != 0 || len(e.fs.questionSet) != 0 {
		t.Fatalf("same payload keeps the same card: %+v %+v %+v", e.fs.questionCleared, e.fp.blocks, e.fs.questionSet)
	}
	if e.fs.msg.QuestionTs.String != "qts" {
		t.Fatalf("ts must be stable: %+v", e.fs.msg)
	}
}

// The writer line: the digest recorded with a freshly posted open card is the payload's digest.
func TestQuestionCardRecordsDigestOfThePostedPayload(t *testing.T) {
	p := qShapes()["single"]
	e := newCardEnv(t, p)
	e.fs.msg.QuestionID, e.fs.msg.QuestionTs, e.fs.msg.QuestionDigest = pgNullText(), pgNullText(), pgNullText()
	e.pass()
	if len(e.fs.questionSet) != 1 || e.fs.questionSet[0].QuestionDigest.String != runquestion.Digest(p) || !e.fs.questionSet[0].QuestionDigest.Valid {
		t.Fatalf("recorded digest = %+v, want %q", e.fs.questionSet, runquestion.Digest(p))
	}
}

// A card posted as "Answer submitted" renders no payload, so it records the sentinel, and a
// changed same-id payload with a receipt posts one such card once and then settles (no loop).
func TestQuestionCardReceiptWithChangedPayloadPostsSubmittedOnce(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1", AnswerLabel: txt("Both")}
	e.setPayload(t, reorderedSingle())
	e.pass()

	if len(e.fp.blocks) != 1 || e.fp.blocks[0].sectionText != "Answer submitted · Both" || len(e.fp.blocks[0].actionIDs) != 0 {
		t.Fatalf("one submitted card: %+v", e.fp.blocks)
	}
	if len(e.fs.questionSet) != 1 || e.fs.questionSet[0].QuestionDigest.String != runquestion.NoPayloadDigest {
		t.Fatalf("a payload-less card records the sentinel: %+v", e.fs.questionSet)
	}
	e.pass()
	e.pass()
	if len(e.fp.blocks) != 1 || len(e.fs.questionCleared) != 1 {
		t.Fatalf("no loop: posts=%d clears=%d", len(e.fp.blocks), len(e.fs.questionCleared))
	}
}

// The sentinel is trusted only while its receipt exists: without one the card is retired and
// re-carded once with a hex digest.
func TestQuestionCardSentinelWithoutReceiptRecardsOnce(t *testing.T) {
	p := qShapes()["single"]
	e := newCardEnv(t, p)
	e.fs.msg.QuestionDigest = txt(runquestion.NoPayloadDigest)
	e.pass()
	e.pass()
	if len(e.fs.questionCleared) != 1 || len(e.fp.blocks) != 1 || len(e.fp.blocks[0].actionIDs) == 0 {
		t.Fatalf("one re-card with buttons: clears=%+v posts=%+v", e.fs.questionCleared, e.fp.blocks)
	}
	if got := e.fs.questionSet[0].QuestionDigest.String; got != runquestion.Digest(p) {
		t.Fatalf("recorded %q, want the hex digest", got)
	}
}

// A sentinel card whose receipt exists is trusted: nothing is cleared or posted.
func TestQuestionCardSentinelWithReceiptIsTrusted(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionDigest = txt(runquestion.NoPayloadDigest)
	e.fs.receipt = store.AnswerSubmissionReceipt{RunID: e.rc.ID, QuestionID: "q-1"}
	e.pass()
	if len(e.fs.questionCleared) != 0 || len(e.fp.blocks) != 0 {
		t.Fatalf("trusted card untouched: %+v %+v", e.fs.questionCleared, e.fp.blocks)
	}
}

// A receipt read failure on a sentinel card does nothing.
func TestQuestionCardSentinelReceiptErrorDoesNothing(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionDigest = txt(runquestion.NoPayloadDigest)
	e.fs.receiptErr = pgx.ErrTxClosed
	e.pass()
	if len(e.fs.questionCleared) != 0 || len(e.fp.blocks) != 0 {
		t.Fatalf("unknown receipt state must not clear or post: %+v %+v", e.fs.questionCleared, e.fp.blocks)
	}
}

// A legacy anchor with no digest is re-carded once.
func TestQuestionCardLegacyNullDigestRecardsOnce(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionDigest = pgNullText()
	e.pass()
	e.pass()
	if len(e.fs.questionCleared) != 1 || len(e.fp.blocks) != 1 || len(e.fs.questionSet) != 1 {
		t.Fatalf("one re-card: %+v %+v %+v", e.fs.questionCleared, e.fp.blocks, e.fs.questionSet)
	}
}

// A lost compare-and-swap (the anchor moved) posts nothing.
func TestQuestionCardClearNoRowsPostsNothing(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionDigest = pgNullText()
	lost := &clearLostStore{fakeNotifStore: e.fs}
	e.n = NewNotifier(lost, e.fp, fixedBase, nil)
	e.pass()
	if lost.clears != 1 || len(e.fp.blocks) != 0 || len(e.cardEdits()) != 0 {
		t.Fatalf("no post and no edit after ErrNoRows: %+v %+v", e.fp.blocks, e.fp.updateBlocks)
	}
}

// A compare-and-swap that fails with a DB error (not ErrNoRows) posts and edits nothing, and the
// error is logged.
func TestQuestionCardClearDBErrorPostsNothingAndLogs(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fs.msg.QuestionDigest = pgNullText()
	var buf bytes.Buffer
	failing := &clearErrStore{fakeNotifStore: e.fs}
	e.n = NewNotifier(failing, e.fp, fixedBase, slog.New(slog.NewTextHandler(&buf, nil)))
	e.pass()
	if failing.clears != 1 || len(e.fp.blocks) != 0 || len(e.cardEdits()) != 0 {
		t.Fatalf("no post and no edit after a DB error: %+v %+v", e.fp.blocks, e.fp.updateBlocks)
	}
	if !strings.Contains(buf.String(), "clear question card") {
		t.Fatalf("the error must be logged: %q", buf.String())
	}
}

// A card recorded with the old payload's digest, a changed same-id payload and no receipt: the
// card-update path must not re-render the new payload in place, and must not touch the anchor.
func TestQuestionCardUpdateNeverRerendersChangedPayloadInPlace(t *testing.T) {
	p1 := qShapes()["single"]
	e := newCardEnv(t, p1)
	e.setPayload(t, reorderedSingle())
	e.publish(e.rc.ID)
	if edits := e.cardEdits(); len(edits) != 0 {
		t.Fatalf("a changed payload must not be rendered in place: %+v", edits)
	}
	if len(e.fs.questionSet) != 0 || len(e.fs.questionCleared) != 0 || e.fs.msg.QuestionDigest.String != runquestion.Digest(p1) {
		t.Fatalf("anchor digest must be unchanged: set=%+v cleared=%+v msg=%+v", e.fs.questionSet, e.fs.questionCleared, e.fs.msg)
	}
}

// A retire edit that fails does not stop the new card.
func TestQuestionCardRetireEditFailureStillPostsNewCard(t *testing.T) {
	e := newCardEnv(t, qShapes()["single"])
	e.fp.updateErr = pgx.ErrTxClosed
	e.setPayload(t, reorderedSingle())
	e.pass()
	if len(e.cardEdits()) != 1 || len(e.fp.blocks) != 1 || len(e.fs.questionSet) != 1 {
		t.Fatalf("the new card posts anyway: edits=%+v posts=%+v set=%+v", e.fp.updateBlocks, e.fp.blocks, e.fs.questionSet)
	}
}

// staleAnchorStore reports the old card as still the live question card, so the retire edit's
// predicate refuses it (a skipped outcome with no error).
type staleAnchorStore struct{ *fakeNotifStore }

func (s *staleAnchorStore) GetSlackRunMessage(ctx context.Context, id uuid.UUID) (store.SlackRunMessage, error) {
	m, err := s.fakeNotifStore.GetSlackRunMessage(ctx, id)
	m.QuestionTs = txt("qts")
	return m, err
}

// A retire edit skipped by the live-anchor check (no error) is logged as skipped and does not stop
// the new card; a failed one is logged as failed.
func TestQuestionCardRetireEditOutcomesAreLogged(t *testing.T) {
	t.Run("skipped", func(t *testing.T) {
		e := newCardEnv(t, qShapes()["single"])
		var buf bytes.Buffer
		e.n = NewNotifier(&staleAnchorStore{e.fs}, e.fp, fixedBase, slog.New(slog.NewTextHandler(&buf, nil)))
		e.setPayload(t, reorderedSingle())
		e.pass()
		if len(e.cardEdits()) != 0 || len(e.fp.blocks) != 1 {
			t.Fatalf("the old card is left as is and the new card posts: edits=%+v posts=%+v", e.fp.updateBlocks, e.fp.blocks)
		}
		if !strings.Contains(buf.String(), "retire edit skipped (outcome 0): old card left as is") || strings.Contains(buf.String(), "retire edit failed") {
			t.Fatalf("a skipped retire edit must be logged as skipped: %q", buf.String())
		}
	})
	t.Run("failed", func(t *testing.T) {
		e := newCardEnv(t, qShapes()["single"])
		var buf bytes.Buffer
		e.n = NewNotifier(e.fs, e.fp, fixedBase, slog.New(slog.NewTextHandler(&buf, nil)))
		e.fp.updateErr = pgx.ErrTxClosed
		e.setPayload(t, reorderedSingle())
		e.pass()
		if !strings.Contains(buf.String(), "retire edit failed") {
			t.Fatalf("a failed retire edit must be logged: %q", buf.String())
		}
	})
}

// clearErrStore fails every compare-and-swap that retires a question card with a DB error.
type clearErrStore struct {
	*fakeNotifStore
	clears int
}

func (c *clearErrStore) ClearSlackRunQuestionIf(context.Context, store.ClearSlackRunQuestionIfParams) (store.SlackRunMessage, error) {
	c.clears++
	return store.SlackRunMessage{}, pgx.ErrTxClosed
}

// clearLostStore loses every compare-and-swap that retires a question card.
type clearLostStore struct {
	*fakeNotifStore
	clears int
}

func (c *clearLostStore) ClearSlackRunQuestionIf(context.Context, store.ClearSlackRunQuestionIfParams) (store.SlackRunMessage, error) {
	c.clears++
	return store.SlackRunMessage{}, pgx.ErrNoRows
}
