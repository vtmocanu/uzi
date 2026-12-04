package slacksvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

var updateGoldens = flag.Bool("update-goldens", false, "rewrite the question card and modal golden files")

// assertGolden compares got (indented JSON) with testdata/<name>; -update-goldens rewrites it.
func assertGolden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", filepath.Base(name))
	if *updateGoldens {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: a fixed testdata golden, base name only.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the golden (rerun with -update-goldens to accept):\n%s", name, got)
	}
}

func qGoldenRun() uuid.UUID { return uuid.MustParse("11111111-2222-4333-8444-555555555555") }

func opts(labels ...string) []runquestion.Option {
	out := make([]runquestion.Option, len(labels))
	for i, l := range labels {
		out[i] = runquestion.Option{Label: l}
	}
	return out
}

func numberedOptions(n int) []runquestion.Option {
	out := make([]runquestion.Option, n)
	for i := range out {
		out[i] = runquestion.Option{Label: "Option " + strconv.Itoa(i), Description: "About " + strconv.Itoa(i)}
	}
	return out
}

// qShapes are the card and modal shapes the goldens pin.
func qShapes() map[string]runquestion.Payload {
	return map[string]runquestion.Payload{
		"single": {QuestionID: "q-1", Questions: []runquestion.Item{{
			Header: "Scope", Question: "Should retries also apply to system hooks, or only project webhooks?",
			Options: []runquestion.Option{{Label: "Project webhooks only", Description: "keep it small"}, {Label: "Both"}}}}},
		"multi_select": {QuestionID: "q-1", Questions: []runquestion.Item{{
			Question: "Which environments?", MultiSelect: true, Options: opts("dev", "stage", "prod")}}},
		"six_options": {QuestionID: "q-1", Questions: []runquestion.Item{{
			Question: "Pick one", Options: numberedOptions(6)}}},
		"twelve_options": {QuestionID: "q-1", Questions: []runquestion.Item{{
			Question: "Pick one of many", Options: numberedOptions(12)}}},
		"no_options": {QuestionID: "q-1", Questions: []runquestion.Item{{Question: "What should the table be called?"}}},
		"two_questions": {QuestionID: "q-1", Questions: []runquestion.Item{
			{Header: "Store", Question: "Which store?", Options: opts("redis", "memcached")},
			{Header: "Regions", Question: "Which regions?", MultiSelect: true, Options: opts("eu", "us", "ap")},
		}},
	}
}

func TestQuestionCardAndModalGoldens(t *testing.T) {
	for name, p := range qShapes() {
		t.Run("card_"+name, func(t *testing.T) {
			assertGolden(t, "question_card_"+name+".golden.json", questionThreadBlocks(qGoldenRun(), p, "https://uzi.example"))
		})
		t.Run("modal_"+name, func(t *testing.T) {
			assertGolden(t, "question_modal_"+name+".golden.json", answerModalView(p, `{"v":1}`))
		})
	}
	closed, _ := questionStateBlocks(true, "")
	submitted, _ := questionStateBlocks(false, "")
	labelled, _ := questionStateBlocks(false, "Both")
	assertGolden(t, "question_card_closed.golden.json", closed)
	assertGolden(t, "question_card_submitted.golden.json", submitted)
	assertGolden(t, "question_card_submitted_label.golden.json", labelled)
}

func actionButtons(blocks []slack.Block) []*slack.ButtonBlockElement {
	var out []*slack.ButtonBlockElement
	for _, b := range blocks {
		if ab, ok := b.(*slack.ActionBlock); ok {
			for _, el := range ab.Elements.ElementSet {
				if btn, ok := el.(*slack.ButtonBlockElement); ok {
					out = append(out, btn)
				}
			}
		}
	}
	return out
}

// The one-click shape is exactly: one question, not multi-select, 1 to 5 labels.
func TestQuestionCardButtonShapes(t *testing.T) {
	for _, tc := range []struct {
		shape string
		want  []string
	}{
		{"single", []string{"slack_q_option_0", "slack_q_option_1", "slack_q_answer"}},
		{"multi_select", []string{"slack_q_answer"}},
		{"six_options", []string{"slack_q_answer"}},
		{"twelve_options", []string{"slack_q_answer"}},
		{"no_options", []string{"slack_q_answer"}},
		{"two_questions", []string{"slack_q_answer"}},
	} {
		var ids []string
		for _, b := range actionButtons(questionThreadBlocks(uuid.New(), qShapes()[tc.shape], "")) {
			ids = append(ids, b.ActionID)
		}
		if strings.Join(ids, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: buttons = %v, want %v", tc.shape, ids, tc.want)
		}
	}
	// Five labels is still one-click; the sixth is not.
	five := runquestion.Payload{QuestionID: "q", Questions: []runquestion.Item{{Question: "x", Options: numberedOptions(5)}}}
	var fiveIDs []string
	for _, b := range actionButtons(questionThreadBlocks(uuid.New(), five, "")) {
		fiveIDs = append(fiveIDs, b.ActionID)
	}
	if got, want := strings.Join(fiveIDs, ","), "slack_q_option_0,slack_q_option_1,slack_q_option_2,slack_q_option_3,slack_q_option_4,slack_q_answer"; got != want {
		t.Errorf("five options: buttons = %s, want %s", got, want)
	}
	// An empty label never becomes a button.
	withEmpty := runquestion.Payload{QuestionID: "q", Questions: []runquestion.Item{{Question: "x", Options: opts("a", "  ", "b")}}}
	btns := actionButtons(questionThreadBlocks(uuid.New(), withEmpty, ""))
	if len(btns) != 3 || btns[0].Text.Text != "a" || btns[1].Text.Text != "b" || btns[1].ActionID != "slack_q_option_1" {
		t.Errorf("empty labels must be skipped, indexes dense: %+v", btns)
	}
}

// R10: a runtime-assembled credential, split by a zero-width space inside each model field,
// must appear neither split nor joined in the card body, the buttons or the modal.
func TestQuestionTextNormalizesBeforeScrub(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	split := token[:16] + "\u200b" + token[16:]
	ctrl := token[:20] + "\x07" + token[20:]
	p := runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{{
		Header: split, Question: "use " + ctrl + " now", MultiSelect: false,
		Options: []runquestion.Option{{Label: split, Description: ctrl}, {Label: "plain"}},
	}}}
	for name, v := range map[string]any{
		"card":  questionThreadBlocks(uuid.New(), p, "https://uzi.example"),
		"modal": answerModalView(p, "{}"),
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, bad := range []string{token, token[:16], "ghp_", "\u200b", "\\u200b", "\\u0007", strings.Repeat("A", 20)} {
			if strings.Contains(s, bad) {
				t.Errorf("%s leaks %q:\n%s", name, bad, s)
			}
		}
		if !strings.Contains(s, "[redacted]") {
			t.Errorf("%s: the credential must be redacted, not dropped silently:\n%s", name, s)
		}
	}
}

func TestQuestionTextBoundsButtonsAndOptions(t *testing.T) {
	long := strings.Repeat("é", 200)
	p := runquestion.Payload{QuestionID: "q", Questions: []runquestion.Item{{
		Question: strings.Repeat("q", 5000),
		Options:  []runquestion.Option{{Label: long, Description: long}},
	}}}
	if got := actionButtons(questionThreadBlocks(uuid.New(), p, ""))[0].Text.Text; utf8.RuneCountInString(got) != 75 {
		t.Errorf("button text = %d runes, want 75", utf8.RuneCountInString(got))
	}
	view := answerModalView(p, "{}")
	for _, b := range view.Blocks.BlockSet {
		switch bl := b.(type) {
		case *slack.SectionBlock:
			if n := utf8.RuneCountInString(bl.Text.Text); n > 2000 {
				t.Errorf("prompt = %d runes, want at most 2000", n)
			}
		case *slack.InputBlock:
			if r, ok := bl.Element.(*slack.RadioButtonsBlockElement); ok {
				o := r.Options[0]
				if utf8.RuneCountInString(o.Text.Text) != 75 || utf8.RuneCountInString(o.Description.Text) != 75 {
					t.Errorf("option label/description runes = %d/%d", utf8.RuneCountInString(o.Text.Text), utf8.RuneCountInString(o.Description.Text))
				}
			}
		}
	}
}

// ---- handler fakes ----

type fakeQStore struct {
	user        store.User
	userErr     error
	anchor      store.SlackRunMessage
	anchorErr   error
	receipt     *store.AnswerSubmissionReceipt
	receiptErr  error
	question    []byte
	userLookups int
}

func (f *fakeQStore) GetConfirmedUserBySlackID(context.Context, pgtype.Text) (store.User, error) {
	f.userLookups++
	return f.user, f.userErr
}
func (f *fakeQStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	return f.anchor, f.anchorErr
}
func (f *fakeQStore) GetAnswerSubmissionReceipt(context.Context, store.GetAnswerSubmissionReceiptParams) (store.AnswerSubmissionReceipt, error) {
	if f.receiptErr != nil {
		return store.AnswerSubmissionReceipt{}, f.receiptErr
	}
	if f.receipt == nil {
		return store.AnswerSubmissionReceipt{}, pgx.ErrNoRows
	}
	return *f.receipt, nil
}
func (f *fakeQStore) GetLatestRunQuestion(context.Context, uuid.UUID) ([]byte, error) {
	if f.question == nil {
		return nil, pgx.ErrNoRows
	}
	return f.question, nil
}

// coupledSubmitter models the single-shot receipt: the first accepted submit commits it and
// every later one is refused, like the transactional insert. visible controls whether the
// committed receipt also shows in the store the handlers read BEFORE they submit.
type coupledSubmitter struct {
	*fakeSubmitter
	st        *fakeQStore
	visible   bool
	committed bool
}

func (c *coupledSubmitter) SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, qid string, answers []string, opts AnswerOptions) error {
	c.answers = append(c.answers, submittedAnswer{userID: userID, runID: runID, questionID: qid, answers: answers, opts: opts})
	if c.committed {
		return ErrAnswerAlreadySubmitted
	}
	if err := c.answerErr; err != nil {
		return err
	}
	c.committed = true
	if c.visible {
		c.st.receipt = &store.AnswerSubmissionReceipt{RunID: runID, QuestionID: qid}
	}
	return nil
}

type fakeOpener struct {
	views []slack.ModalViewRequest
	acts  []BlockAction
	err   error
}

func (f *fakeOpener) OpenModal(_ context.Context, a BlockAction, v slack.ModalViewRequest) error {
	f.views = append(f.views, v)
	f.acts = append(f.acts, a)
	return f.err
}

type qEnv struct {
	runID, userID uuid.UUID
	payload       runquestion.Payload
	st            *fakeQStore
	sub           *fakeSubmitter
	poster        *fakePoster
	pub           *fakeCardPublisher
	opener        *fakeOpener
	qa            *QuestionActions
}

const (
	qCardTS = "1700000000.000100"
	qRootTS = "1700000000.000001"
)

func newQEnv(t *testing.T, p runquestion.Payload) *qEnv {
	t.Helper()
	e := &qEnv{runID: uuid.New(), userID: uuid.New(), payload: p}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	e.st = &fakeQStore{
		user: store.User{ID: e.userID},
		anchor: store.SlackRunMessage{
			RunID: e.runID, ChannelID: "D1", RootTs: qRootTS,
			QuestionID: txt(p.QuestionID), QuestionTs: txt(qCardTS),
		},
		question: raw,
	}
	e.sub = &fakeSubmitter{run: store.Run{ID: e.runID, UserID: e.userID, Status: "awaiting_input", OpenQuestionID: txt(p.QuestionID)}}
	e.poster = &fakePoster{dmChannel: "D1"}
	e.pub = &fakeCardPublisher{}
	e.opener = &fakeOpener{}
	e.qa = NewQuestionActions(e.st, e.sub, e.poster, fixedBase, NewLimiter(), nil)
	e.qa.SetModalOpener(e.opener)
	e.qa.SetQuestionCardPublisher(e.pub)
	return e
}

func (e *qEnv) button(t *testing.T, actionID string) BlockAction {
	t.Helper()
	for _, b := range actionButtons(questionThreadBlocks(e.runID, e.payload, "")) {
		if b.ActionID == actionID {
			return BlockAction{SlackUserID: "Uauth", ActionID: actionID, Value: b.Value, ChannelID: "D1", MessageTS: qCardTS, TriggerID: "trig"}
		}
	}
	t.Fatalf("card has no %s button", actionID)
	return BlockAction{}
}

func (e *qEnv) press(t *testing.T, actionID string) {
	t.Helper()
	e.qa.HandleBlockAction(context.Background(), e.button(t, actionID))
}

func (e *qEnv) lastEphemeral(t *testing.T) string {
	t.Helper()
	if len(e.poster.ephemerals) == 0 {
		t.Fatalf("no ephemeral posted")
	}
	return e.poster.ephemerals[len(e.poster.ephemerals)-1].text
}

// ---- button presses ----

// PRD example 1: pressing "Both" sends the stored label under the anchor's coordinates, in
// single-shot mode with the label recorded for the card, and refreshes the card.
func TestQuestionPressSubmitsStoredLabel(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.press(t, "slack_q_option_1")

	if len(e.sub.answers) != 1 {
		t.Fatalf("answers = %+v, want exactly one submit", e.sub.answers)
	}
	got := e.sub.answers[0]
	want := AnswerOptions{ChannelID: "D1", RootTS: qRootTS, QuestionTS: qCardTS, QuestionID: "q-1", QuestionDigest: questionPayloadDigest(e.payload), Mode: AnswerRequired, Label: "Both"}
	if got.userID != e.userID || got.runID != e.runID || got.questionID != "q-1" ||
		len(got.answers) != 1 || got.answers[0] != "Both" || got.opts != want {
		t.Fatalf("submit = %+v, want [Both] with %+v", got, want)
	}
	if len(e.pub.runs) != 1 || e.pub.runs[0] != e.runID {
		t.Fatalf("a successful press must refresh the card: %+v", e.pub.runs)
	}
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("a successful press posts no notice: %+v", e.poster.ephemerals)
	}
}

// A forged button value never chooses the answer. The value is only a routing hint: a forged
// "label" is ignored, and the label sent is the stored one at the verified index. This test
// is what fails if the index re-read is removed.
func TestQuestionPressForgedValueIsAnsweredWithStoredLabel(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	a := e.button(t, "slack_q_option_1")
	var m map[string]any
	if err := json.Unmarshal([]byte(a.Value), &m); err != nil {
		t.Fatal(err)
	}
	m["label"] = "rm -rf everything"
	m["answer"] = "FORGED"
	forged, _ := json.Marshal(m)
	a.Value = string(forged)
	e.qa.HandleBlockAction(context.Background(), a)

	if len(e.sub.answers) != 1 || len(e.sub.answers[0].answers) != 1 || e.sub.answers[0].answers[0] != "Both" {
		t.Fatalf("the stored label must be sent, never the forged one: %+v", e.sub.answers)
	}
	if e.sub.answers[0].opts.Label != "Both" {
		t.Fatalf("the receipt label must be the stored label: %+v", e.sub.answers[0].opts)
	}
}

func TestQuestionPressIndexMismatchOrOutOfRangeIsRefused(t *testing.T) {
	for name, mutate := range map[string]func(*BlockAction){
		"value index differs from the action id": func(a *BlockAction) {
			// Only the index changes; the digest stays valid so the index comparison is reached.
			a.Value = strings.Replace(a.Value, `"index":1`, `"index":0`, 1)
		},
		"index past the labels": func(a *BlockAction) {
			a.ActionID = "slack_q_option_4"
			a.Value = strings.Replace(a.Value, `"index":1`, `"index":4`, 1)
		},
		"negative index": func(a *BlockAction) { a.Value = strings.Replace(a.Value, `"index":1`, `"index":-1`, 1) },
		"no index":       func(a *BlockAction) { a.Value = strings.Replace(a.Value, `,"index":1`, ``, 1) },
		"garbage value":  func(a *BlockAction) { a.Value = "not json" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			a := e.button(t, "slack_q_option_1")
			mutate(&a)
			e.qa.HandleBlockAction(context.Background(), a)
			if len(e.sub.answers) != 0 {
				t.Fatalf("a forged index must submit nothing: %+v", e.sub.answers)
			}
			if got := e.lastEphemeral(t); got != answerMovedOnText {
				t.Fatalf("ephemeral = %q", got)
			}
		})
	}
}

// Two presses of the one-click buttons with both handlers past their receipt read: the first is
// accepted, the second reaches the submit and is refused by its single-shot insert, so exactly
// one answer is recorded and the loser reads "Already submitted".
//
// This unit test covers the error-to-notice mapping only (coupledSubmitter models the insert).
// That the answer is single-shot is enforced by workersvc, and proven against a real database
// by the m2 LiveDB test TestAnswerRacingRequiredSubmitsOneWinnerLiveDB.
func TestQuestionPressRaceYieldsOneAnswer(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	cs := &coupledSubmitter{fakeSubmitter: e.sub, st: e.st} // receipt not visible to the pre-read
	e.qa = NewQuestionActions(e.st, cs, e.poster, fixedBase, NewLimiter(), nil)
	e.qa.SetQuestionCardPublisher(e.pub)

	e.press(t, "slack_q_option_0")
	e.press(t, "slack_q_option_1")

	if len(e.sub.answers) != 2 || !cs.committed {
		t.Fatalf("both presses reach the submit in this interleaving: %+v", e.sub.answers)
	}
	if e.poster.ephemerals[len(e.poster.ephemerals)-1].text != "Already submitted" || len(e.poster.ephemerals) != 1 {
		t.Fatalf("exactly the loser is told Already submitted: %+v", e.poster.ephemerals)
	}
	if e.sub.answers[0].answers[0] != "Project webhooks only" {
		t.Fatalf("the first press wins: %+v", e.sub.answers)
	}
}

// A repeat press after the receipt is visible never reaches the submit.
func TestQuestionDuplicatePressIsAlreadySubmitted(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	cs := &coupledSubmitter{fakeSubmitter: e.sub, st: e.st, visible: true}
	e.qa = NewQuestionActions(e.st, cs, e.poster, fixedBase, NewLimiter(), nil)
	e.qa.SetQuestionCardPublisher(e.pub)

	e.press(t, "slack_q_option_0")
	e.press(t, "slack_q_option_1")

	if len(e.sub.answers) != 1 {
		t.Fatalf("the second press must not submit: %+v", e.sub.answers)
	}
	if got := e.lastEphemeral(t); got != "Already submitted" {
		t.Fatalf("ephemeral = %q", got)
	}
	if len(e.pub.runs) != 2 {
		t.Fatalf("the refused press asks for a card refresh so a stale card reads submitted: %+v", e.pub.runs)
	}
}

// A failed submit changes nothing: no card refresh, a notice, and the next press still works.
func TestQuestionFailedSubmitLeavesStateUnchanged(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = errors.New("db down")
	e.press(t, "slack_q_option_0")
	if len(e.pub.runs) != 0 {
		t.Fatalf("a failed submit must not refresh the card: %+v", e.pub.runs)
	}
	if got := e.lastEphemeral(t); got != answerFailedText {
		t.Fatalf("ephemeral = %q", got)
	}
	e.sub.answerErr = nil
	e.press(t, "slack_q_option_0")
	if len(e.pub.runs) != 1 {
		t.Fatalf("the retry must succeed: %+v", e.pub.runs)
	}
}

func TestQuestionSubmitErrorsMapToNotices(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ErrAnswerAlreadySubmitted, "Already submitted"},
		{ErrAnswerCardReplaced, "This card was replaced, answer in the newer thread."},
		{ErrAnswerStale, answerMovedOnText},
		{ErrNotAwaitingInput, answerMovedOnText},
		{ErrAnswerInvalid, answerInvalidText},
		{ErrAnswerUncertain, "This may not have been recorded. Check the thread before trying again."},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			e.sub.answerErr = tc.err
			e.press(t, "slack_q_option_0")
			if got := e.lastEphemeral(t); got != tc.want {
				t.Fatalf("ephemeral = %q, want %q", got, tc.want)
			}
			if tc.err != ErrAnswerAlreadySubmitted && len(e.pub.runs) != 0 {
				t.Fatalf("no refresh on %v: %+v", tc.err, e.pub.runs)
			}
		})
	}
}

// An uncertain outcome is announced only after the actor and the DM are verified again.
func TestQuestionUncertainNoticeReverifiesActorAndDM(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = ErrAnswerUncertain
	e.press(t, "slack_q_option_0")
	if len(e.poster.ephemerals) != 1 || e.st.userLookups != 2 {
		t.Fatalf("notice=%+v lookups=%d, want one notice after a second actor lookup", e.poster.ephemerals, e.st.userLookups)
	}
}

type flippingStore struct {
	*fakeQStore
	calls int
}

func (f *flippingStore) GetConfirmedUserBySlackID(ctx context.Context, id pgtype.Text) (store.User, error) {
	f.calls++
	u, err := f.fakeQStore.GetConfirmedUserBySlackID(ctx, id)
	if f.calls > 1 {
		u.ID = uuid.New() // re-linked to someone else while the submit was in flight
	}
	return u, err
}

func TestQuestionUncertainNoticeSuppressedWhenActorChanged(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	fs := &flippingStore{fakeQStore: e.st}
	e.qa = NewQuestionActions(fs, e.sub, e.poster, fixedBase, NewLimiter(), nil)
	e.sub.answerErr = ErrAnswerUncertain
	e.press(t, "slack_q_option_0")
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("no notice may go to a re-linked actor: %+v", e.poster.ephemerals)
	}
}

func TestQuestionPressRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*qEnv, *BlockAction)
		want  string
	}{
		{"unlinked", func(e *qEnv, _ *BlockAction) { e.st.userErr = pgx.ErrNoRows }, answerUnlinkedText},
		{"not the owner", func(e *qEnv, _ *BlockAction) { e.sub.runErr = workersvc.ErrRunNotFound }, answerNotYoursText},
		{"run lookup fails", func(e *qEnv, _ *BlockAction) { e.sub.runErr = errors.New("db down") }, answerTempText},
		{"press from another channel", func(_ *qEnv, a *BlockAction) { a.ChannelID = "D9" }, answerReplacedText},
		{"DM is not the anchor channel", func(e *qEnv, _ *BlockAction) { e.poster.dmChannel = "D2" }, answerWrongDMText},
		{"press on an older card", func(_ *qEnv, a *BlockAction) { a.MessageTS = "1699999999.000001" }, answerReplacedText},
		{"anchor moved to another question", func(e *qEnv, _ *BlockAction) { e.st.anchor.QuestionID = txt("q-0") }, answerMovedOnText},
		{"run opened another question", func(e *qEnv, _ *BlockAction) { e.sub.run.OpenQuestionID = txt("q-2") }, answerMovedOnText},
		{"stored payload is another question", func(e *qEnv, _ *BlockAction) {
			raw, _ := json.Marshal(runquestion.Payload{QuestionID: "q-2", Questions: e.payload.Questions})
			e.st.question = raw
		}, answerMovedOnText},
		{"run left awaiting_input", func(e *qEnv, _ *BlockAction) { e.sub.run.Status = "running" }, answerMovedOnText},
		{"no question stored", func(e *qEnv, _ *BlockAction) { e.st.question = nil }, answerMovedOnText},
		{"button names another question", func(_ *qEnv, a *BlockAction) { a.Value = strings.Replace(a.Value, `"q-1"`, `"q-9"`, 1) }, answerMovedOnText},
		{"receipt exists", func(e *qEnv, _ *BlockAction) { e.st.receipt = &store.AnswerSubmissionReceipt{QuestionID: "q-1"} }, "Already submitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			a := e.button(t, "slack_q_option_0")
			tc.setup(e, &a)
			e.qa.HandleBlockAction(context.Background(), a)
			if len(e.sub.answers) != 0 || len(e.opener.views) != 0 {
				t.Fatalf("a refused press must have no effect: answers=%+v views=%d", e.sub.answers, len(e.opener.views))
			}
			if got := e.lastEphemeral(t); got != tc.want {
				t.Fatalf("ephemeral = %q, want %q", got, tc.want)
			}
		})
	}
}

// Over the shared flood window a press is dropped silently: no lookup, no notice, no submit.
func TestQuestionPressOverLimitIsDroppedSilently(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	for i := 0; i < inboundMax; i++ {
		e.qa.limiter.Allow("Uauth")
	}
	e.press(t, "slack_q_option_0")
	if e.st.userLookups != 0 || len(e.poster.ephemerals) != 0 || len(e.sub.answers) != 0 {
		t.Fatalf("an over-limit press must do nothing: lookups=%d eph=%+v", e.st.userLookups, e.poster.ephemerals)
	}
}

func TestQuestionActionsIgnoreOtherActions(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.qa.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "Uauth", ActionID: ActionGateApprove, Value: e.runID.String()})
	if e.st.userLookups != 0 {
		t.Fatal("a non-question action must be ignored before any lookup")
	}
}

// ---- Answer… and the modal ----

func TestQuestionAnswerPressOpensModalBoundToTheCard(t *testing.T) {
	e := newQEnv(t, qShapes()["two_questions"])
	e.press(t, "slack_q_answer")
	if len(e.opener.views) != 1 {
		t.Fatalf("views = %d, want 1 (ephemerals %+v)", len(e.opener.views), e.poster.ephemerals)
	}
	v := e.opener.views[0]
	if v.CallbackID != "uzi_answer" || e.opener.acts[0].TriggerID != "trig" {
		t.Fatalf("callback %q trigger %q", v.CallbackID, e.opener.acts[0].TriggerID)
	}
	meta, err := DecodeViewMetadata(v.PrivateMetadata)
	want := ViewMetadata{V: 1, Kind: "answer", RunID: e.runID.String(), ChannelID: "D1", MessageTS: qCardTS, RootTS: qRootTS, QuestionID: "q-1", QuestionDigest: questionPayloadDigest(e.payload)}
	if err != nil || meta != want {
		t.Fatalf("metadata = %+v (%v), want %+v", meta, err, want)
	}
	if len(e.sub.answers) != 0 {
		t.Fatal("opening the modal submits nothing")
	}
}

func TestQuestionAnswerPressWithTooManyQuestionsPointsToUzi(t *testing.T) {
	qs := make([]runquestion.Item, 11)
	for i := range qs {
		qs[i] = runquestion.Item{Question: "q" + strconv.Itoa(i)}
	}
	e := newQEnv(t, runquestion.Payload{QuestionID: "q-1", Questions: qs})
	e.press(t, "slack_q_answer")
	if len(e.opener.views) != 0 {
		t.Fatal("no modal for more than 10 questions")
	}
	got := e.lastEphemeral(t)
	if !strings.HasPrefix(got, strings.TrimSuffix(answerTooManyText, ".")) || !strings.Contains(got, "https://uzi.example/runs/"+e.runID.String()) {
		t.Fatalf("ephemeral = %q", got)
	}
}

func blockIDs(v slack.ModalViewRequest) []string {
	var ids []string
	for _, b := range v.Blocks.BlockSet {
		if in, ok := b.(*slack.InputBlock); ok {
			ids = append(ids, in.BlockID)
		}
	}
	return ids
}

func TestAnswerModalBlockStructure(t *testing.T) {
	two := answerModalView(qShapes()["two_questions"], "{}")
	if got := strings.Join(blockIDs(two), ","); got != "q0_choice,q0_text,q1_choice,q1_text" {
		t.Fatalf("blocks = %s", got)
	}
	var kinds []string
	for _, b := range two.Blocks.BlockSet {
		if in, ok := b.(*slack.InputBlock); ok {
			switch el := in.Element.(type) {
			case *slack.RadioButtonsBlockElement:
				kinds = append(kinds, "radio")
			case *slack.CheckboxGroupsBlockElement:
				kinds = append(kinds, "checkbox")
			case *slack.PlainTextInputBlockElement:
				if !el.Multiline || el.MaxLength != 2000 || !in.Optional {
					t.Errorf("%s: multiline=%v max=%d optional=%v", in.BlockID, el.Multiline, el.MaxLength, in.Optional)
				}
				kinds = append(kinds, "text")
			}
		}
	}
	if strings.Join(kinds, ",") != "radio,text,checkbox,text" {
		t.Fatalf("elements = %v", kinds)
	}
	// More than 10 options: no choice block, the options read as text, the text is required.
	many := answerModalView(qShapes()["twelve_options"], "{}")
	if got := strings.Join(blockIDs(many), ","); got != "q0_text" {
		t.Fatalf("12 options: blocks = %s", got)
	}
	for _, b := range many.Blocks.BlockSet {
		if in, ok := b.(*slack.InputBlock); ok && in.Optional {
			t.Fatal("the text input must be required when there is no choice block")
		}
	}
	if !strings.Contains(many.Blocks.BlockSet[1].(*slack.SectionBlock).Text.Text, "Option 11") {
		t.Fatal("all 12 options must be listed as text")
	}
}

// ---- modal submissions ----

func (e *qEnv) meta(t *testing.T, mutate func(*ViewMetadata)) string {
	t.Helper()
	m := ViewMetadata{Kind: "answer", RunID: e.runID.String(), ChannelID: "D1", MessageTS: qCardTS, RootTS: qRootTS, QuestionID: e.payload.QuestionID, QuestionDigest: questionPayloadDigest(e.payload)}
	if mutate != nil {
		mutate(&m)
	}
	s, err := EncodeViewMetadata(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// radio is what Slack sends for a radio-buttons (single-select) element: only SelectedOption.
// An empty value is no selection.
func radio(v string) slack.BlockAction {
	return slack.BlockAction{SelectedOption: slack.OptionBlockObject{Value: v}}
}

// checks is what Slack sends for a checkbox-group (multi-select) element: only SelectedOptions.
func checks(v ...string) slack.BlockAction {
	ba := slack.BlockAction{}
	for _, s := range v {
		ba.SelectedOptions = append(ba.SelectedOptions, slack.OptionBlockObject{Value: s})
	}
	return ba
}

func textVal(s string) slack.BlockAction { return slack.BlockAction{Value: s} }

func (e *qEnv) submit(t *testing.T, meta string, values map[string]map[string]slack.BlockAction) ViewResponse {
	t.Helper()
	return e.qa.HandleViewSubmission(context.Background(), ViewSubmission{
		SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: meta, Values: values,
	})
}

func vals(kv ...any) map[string]map[string]slack.BlockAction {
	m := map[string]map[string]slack.BlockAction{}
	for i := 0; i+1 < len(kv); i += 2 {
		id := kv[i].(string)
		action := answerChoiceAction
		if strings.HasSuffix(id, "_text") {
			action = answerTextAction
		}
		m[id] = map[string]slack.BlockAction{action: kv[i+1].(slack.BlockAction)}
	}
	return m
}

// PRD example 2: a valid two-question submission sends two answers, index-aligned, the
// multi-select joined with "; " and the free text after the labels.
func TestAnswerModalValidSubmissionSendsIndexAlignedAnswers(t *testing.T) {
	e := newQEnv(t, qShapes()["two_questions"])
	resp := e.submit(t, e.meta(t, nil), vals(
		"q0_choice", radio("1"), "q0_text", textVal("  with TTL  "),
		"q1_choice", checks("2", "0"), "q1_text", textVal(""),
	))
	if !resp.isEmpty() {
		t.Fatalf("a valid submission closes the modal: %+v", resp)
	}
	if len(e.sub.answers) != 1 {
		t.Fatalf("submits = %+v", e.sub.answers)
	}
	got := e.sub.answers[0]
	if len(got.answers) != 2 || got.answers[0] != "memcached\nwith TTL" || got.answers[1] != "eu; ap" {
		t.Fatalf("answers = %q", got.answers)
	}
	want := AnswerOptions{ChannelID: "D1", RootTS: qRootTS, QuestionTS: qCardTS, QuestionID: "q-1", QuestionDigest: questionPayloadDigest(e.payload), Mode: AnswerRequired}
	if got.opts != want || got.questionID != "q-1" || got.userID != e.userID {
		t.Fatalf("opts = %+v", got.opts)
	}
	if len(e.pub.runs) != 1 {
		t.Fatalf("the card must be refreshed once: %+v", e.pub.runs)
	}
}

func TestAnswerModalNeitherChoiceNorTextIsAFieldErrorOnThatQuestion(t *testing.T) {
	e := newQEnv(t, qShapes()["two_questions"])
	resp := e.submit(t, e.meta(t, nil), vals(
		"q0_choice", radio("0"), "q0_text", textVal(""),
		"q1_choice", checks(), "q1_text", textVal("   "),
	))
	if resp.ResponseAction != "errors" || len(resp.Errors) != 1 || resp.Errors["q1_choice"] == "" {
		t.Fatalf("response = %+v, want one error on q1_choice", resp)
	}
	if len(e.sub.answers) != 0 {
		t.Fatal("nothing is submitted while a question is unanswered")
	}
	// A question with no options reports on its text block.
	e2 := newQEnv(t, qShapes()["no_options"])
	resp = e2.submit(t, e2.meta(t, nil), vals("q0_text", textVal("")))
	if resp.Errors["q0_text"] == "" || len(resp.Errors) != 1 {
		t.Fatalf("response = %+v", resp)
	}
}

// R9: 2001 multibyte runes exceed the bound even though the byte count is far past it and the
// aggregate body is small enough for the service; exactly 2000 is accepted.
func TestAnswerModalTextBoundIsCountedInRunes(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	over := strings.Repeat("é", 2001)
	resp := e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal(over)))
	if resp.Errors["q0_text"] == "" || len(e.sub.answers) != 0 {
		t.Fatalf("2001 runes must be a field error on q0_text with nothing submitted: %+v %+v", resp, e.sub.answers)
	}
	exact := strings.Repeat("é", 2000)
	resp = e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal(exact)))
	if !resp.isEmpty() || len(e.sub.answers) != 1 || !strings.HasSuffix(e.sub.answers[0].answers[0], exact) {
		t.Fatalf("exactly 2000 runes is accepted untruncated: %+v %+v", resp, e.sub.answers)
	}
}

// A forged option value is range-checked against the stored payload, never trusted.
func TestAnswerModalForgedOptionValuesAreFieldErrors(t *testing.T) {
	for name, c := range map[string]slack.BlockAction{
		"index past the options": radio("7"),
		"negative":               radio("-1"),
		"not a number":           radio("Both; DROP"),
	} {
		t.Run(name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			resp := e.submit(t, e.meta(t, nil), vals("q0_choice", c, "q0_text", textVal("")))
			if resp.Errors["q0_choice"] == "" || len(e.sub.answers) != 0 {
				t.Fatalf("response = %+v, submits = %+v", resp, e.sub.answers)
			}
		})
	}
	// A single-select question (radio buttons) never accepts a SelectedOptions array, even a
	// one-value one; a repeated index on a multi-select question is refused.
	const gone = "That choice is no longer available. Open the form again."
	for name, c := range map[string]slack.BlockAction{
		"two values":      checks("0", "1"),
		"one array value": checks("0"),
	} {
		t.Run("single-select array "+name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			resp := e.submit(t, e.meta(t, nil), vals("q0_choice", c, "q0_text", textVal("my answer")))
			if resp.Errors["q0_choice"] != gone || len(e.sub.answers) != 0 {
				t.Fatalf("response = %+v, submits = %+v", resp, e.sub.answers)
			}
		})
	}
	em := newQEnv(t, qShapes()["multi_select"])
	if resp := em.submit(t, em.meta(t, nil), vals("q0_choice", checks("1", "1"), "q0_text", textVal(""))); resp.Errors["q0_choice"] == "" {
		t.Fatalf("a repeated index: %+v", resp)
	}
}

func TestAnswerModalSingleSelectValidShapesSubmit(t *testing.T) {
	for name, vs := range map[string]map[string]map[string]slack.BlockAction{
		"radio and text": vals("q0_choice", radio("0"), "q0_text", textVal("because")),
		"text alone":     vals("q0_choice", radio(""), "q0_text", textVal("because")),
	} {
		t.Run(name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			resp := e.submit(t, e.meta(t, nil), vs)
			if !resp.isEmpty() || len(e.sub.answers) != 1 {
				t.Fatalf("resp = %+v, submits = %+v", resp, e.sub.answers)
			}
		})
	}
}

func TestAnswerModalTotalTooLongNamesTheLimit(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = &AnswerTotalTooLongError{Total: 40250, Limit: 40000}
	resp := e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal("because")))
	want := "Your answers come to about 40250 characters together, over the 40000-character limit for one submission. Remove about 250 characters and try again."
	if resp.ResponseAction != "errors" || len(resp.Errors) != 1 || resp.Errors["q0_choice"] != want {
		t.Fatalf("response = %+v, want q0_choice = %q", resp, want)
	}
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("no notice expected: %+v", e.poster.ephemerals)
	}
	if len(e.sub.answers) != 1 {
		t.Fatalf("service called %d times, want 1", len(e.sub.answers))
	}
}

func TestQuestionCaptionNumbersMatchOneClickButtons(t *testing.T) {
	p := runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{{
		Question: "Pick", Options: []runquestion.Option{{Label: "A"}, {Label: ""}, {Label: "B", Description: "second"}},
	}}}
	blocks := questionThreadBlocks(qGoldenRun(), p, "https://uzi.example")
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "• 1. A") || !strings.Contains(s, "• 2. B: second") {
		t.Fatalf("caption not numbered: %s", s)
	}
	// Caption N names button N: button i (0-based) carries the label captioned i+1.
	var texts []string
	for _, b := range actionButtons(blocks) {
		if strings.HasPrefix(b.ActionID, "slack_q_option_") {
			texts = append(texts, b.Text.Text)
		}
	}
	if len(texts) != 2 || texts[0] != "A" || texts[1] != "B" {
		t.Fatalf("option buttons = %q, want [A B] paired with captions 1 and 2", texts)
	}
}

func TestAnswerModalWithTooManyOptionsNeedsText(t *testing.T) {
	e := newQEnv(t, qShapes()["twelve_options"])
	resp := e.submit(t, e.meta(t, nil), vals("q0_text", textVal("")))
	if resp.Errors["q0_text"] == "" || len(e.sub.answers) != 0 {
		t.Fatalf("response = %+v", resp)
	}
	resp = e.submit(t, e.meta(t, nil), vals("q0_text", textVal("Option 9, please")))
	if !resp.isEmpty() || e.sub.answers[0].answers[0] != "Option 9, please" {
		t.Fatalf("response = %+v answers = %+v", resp, e.sub.answers)
	}
}

// Service refusals arrive in the ACK payload as field errors on the first question's block.
func TestAnswerModalServiceErrorsAreFieldErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{ErrAnswerInvalid, answerInvalidText},
		{ErrAnswerStale, answerMovedOnText},
		{ErrNotAwaitingInput, answerMovedOnText},
		{ErrAnswerAlreadySubmitted, "Already submitted"},
		{ErrAnswerCardReplaced, answerReplacedText},
		{errors.New("db down"), answerFailedText},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			e := newQEnv(t, qShapes()["two_questions"])
			e.sub.answerErr = tc.err
			resp := e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal(""), "q1_choice", checks("0"), "q1_text", textVal("")))
			if resp.ResponseAction != "errors" || resp.Errors["q0_choice"] != tc.want || len(resp.Errors) != 1 {
				t.Fatalf("response = %+v, want q0_choice = %q", resp, tc.want)
			}
		})
	}
	// The first block of a question without options is its text block.
	e := newQEnv(t, qShapes()["no_options"])
	e.sub.answerErr = ErrAnswerInvalid
	if resp := e.submit(t, e.meta(t, nil), vals("q0_text", textVal("x"))); resp.Errors["q0_text"] == "" {
		t.Fatalf("response = %+v", resp)
	}
}

func TestAnswerModalUncertainClosesAndNotifies(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = ErrAnswerUncertain
	resp := e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal("")))
	if !resp.isEmpty() {
		t.Fatalf("an uncertain submission closes the modal: %+v", resp)
	}
	if len(e.poster.ephemerals) != 1 || e.poster.ephemerals[0].text != answerUncertainText || e.poster.ephemerals[0].channel != "D1" {
		t.Fatalf("notice = %+v", e.poster.ephemerals)
	}
	if len(e.pub.runs) != 0 {
		t.Fatal("an uncertain outcome refreshes nothing")
	}
}

func TestAnswerModalMetadataAndBindingChecks(t *testing.T) {
	for name, tc := range map[string]struct {
		meta  func(*qEnv) string
		setup func(*qEnv)
		want  string
	}{
		"unparsable metadata": {meta: func(*qEnv) string { return "{nope" }, want: answerMovedOnText},
		"oversize metadata":   {meta: func(*qEnv) string { return strings.Repeat("x", 513) }, want: answerMovedOnText},
		"wrong kind":          {meta: func(e *qEnv) string { return e.meta(t, func(m *ViewMetadata) { m.Kind = "gate" }) }, want: answerMovedOnText},
		"another channel":     {meta: func(e *qEnv) string { return e.meta(t, func(m *ViewMetadata) { m.ChannelID = "D9" }) }, want: answerReplacedText},
		"another card ts":     {meta: func(e *qEnv) string { return e.meta(t, func(m *ViewMetadata) { m.MessageTS = "1.2" }) }, want: answerReplacedText},
		"another root ts":     {meta: func(e *qEnv) string { return e.meta(t, func(m *ViewMetadata) { m.RootTS = "1.2" }) }, want: answerReplacedText},
		"another question":    {meta: func(e *qEnv) string { return e.meta(t, func(m *ViewMetadata) { m.QuestionID = "q-0" }) }, want: answerMovedOnText},
		"not the owner":       {setup: func(e *qEnv) { e.sub.runErr = workersvc.ErrRunNotFound }, want: answerNotYoursText},
		"run lookup fails":    {setup: func(e *qEnv) { e.sub.runErr = errors.New("db down") }, want: answerTempText},
		"unlinked":            {setup: func(e *qEnv) { e.st.userErr = pgx.ErrNoRows }, want: answerUnlinkedText},
		"wrong DM":            {setup: func(e *qEnv) { e.poster.dmChannel = "D2" }, want: answerWrongDMText},
		"already submitted":   {setup: func(e *qEnv) { e.st.receipt = &store.AnswerSubmissionReceipt{QuestionID: "q-1"} }, want: "Already submitted"},
		"run moved on":        {setup: func(e *qEnv) { e.sub.run.OpenQuestionID = txt("q-2") }, want: answerMovedOnText},
	} {
		t.Run(name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			if tc.setup != nil {
				tc.setup(e)
			}
			meta := e.meta(t, nil)
			if tc.meta != nil {
				meta = tc.meta(e)
			}
			resp := e.submit(t, meta, vals("q0_choice", radio("0"), "q0_text", textVal("")))
			if resp.ResponseAction != "errors" || resp.Errors["q0_choice"] != tc.want {
				t.Fatalf("response = %+v, want q0_choice = %q", resp, tc.want)
			}
			if len(e.sub.answers) != 0 {
				t.Fatalf("a refused submission writes nothing: %+v", e.sub.answers)
			}
		})
	}
}

func TestAnswerModalIsRoutedByCallbackID(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	router := ViewRouter{CallbackAnswer: e.qa}
	resp := router.HandleViewSubmission(context.Background(), ViewSubmission{
		SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: e.meta(t, nil),
		Values: vals("q0_choice", radio("1"), "q0_text", textVal("")),
	})
	if !resp.isEmpty() || len(e.sub.answers) != 1 || e.sub.answers[0].answers[0] != "Both" {
		t.Fatalf("resp=%+v answers=%+v", resp, e.sub.answers)
	}
}

// The labels in a modal answer are re-read by index from the stored payload (never a label the
// client sends), and the modal's submit carries no receipt label.
func TestAnswerModalAnswersUseStoredLabelsAndNoReceiptLabel(t *testing.T) {
	e := newQEnv(t, qShapes()["multi_select"])
	forged := checks("0", "2")
	for i := range forged.SelectedOptions {
		forged.SelectedOptions[i].Text = &slack.TextBlockObject{Text: "FORGED"}
	}
	e.submit(t, e.meta(t, nil), vals("q0_choice", forged, "q0_text", textVal("")))
	if len(e.sub.answers) != 1 || e.sub.answers[0].answers[0] != "dev; prod" || e.sub.answers[0].opts.Label != "" {
		t.Fatalf("answers = %+v", e.sub.answers)
	}
}

// ---- m3 rework ----

// ctxSubmitter and ctxPoster record the contexts the handler used for the write and the notice.
type ctxSubmitter struct {
	*fakeSubmitter
	submitCtx context.Context
}

func (c *ctxSubmitter) SubmitAnswers(ctx context.Context, u, r uuid.UUID, q string, a []string, o AnswerOptions) error {
	c.submitCtx = ctx
	return c.fakeSubmitter.SubmitAnswers(ctx, u, r, q, a, o)
}

type ctxPoster struct {
	*fakePoster
	ephCtx []context.Context
}

func (c *ctxPoster) PostEphemeral(ctx context.Context, ch, u, text string) error {
	c.ephCtx = append(c.ephCtx, ctx)
	return c.fakePoster.PostEphemeral(ctx, ch, u, text)
}

// N1: the write context can be dead when the commit failed on its own deadline, so a notice
// posted after the submit must not ride it.
func TestQuestionNoticesAfterSubmitUseAFreshContext(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		for _, viaModal := range []bool{false, true} {
			if viaModal && !uncertain {
				continue // a modal's plain refusal is a field error, not a notice
			}
			t.Run("uncertain="+strconv.FormatBool(uncertain)+"/modal="+strconv.FormatBool(viaModal), func(t *testing.T) {
				e := newQEnv(t, qShapes()["single"])
				cs := &ctxSubmitter{fakeSubmitter: e.sub}
				cp := &ctxPoster{fakePoster: e.poster}
				e.qa = NewQuestionActions(e.st, cs, cp, fixedBase, NewLimiter(), nil)
				e.sub.answerErr = errors.New("db down")
				if uncertain {
					e.sub.answerErr = ErrAnswerUncertain
				}
				if viaModal {
					e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal("")))
				} else {
					e.press(t, "slack_q_option_0")
				}
				if cs.submitCtx == nil || len(cp.ephCtx) == 0 {
					t.Fatalf("submit ctx=%v notices=%d", cs.submitCtx, len(cp.ephCtx))
				}
				for _, c := range cp.ephCtx {
					if c == cs.submitCtx {
						t.Fatal("the notice reused the write context")
					}
				}
			})
		}
	}
}

// B1: lateness is decided by the transport (see TestLateRefusal* in interactive_test.go), never
// by the handler: a refusal returns its field error and posts nothing itself.
func TestAnswerModalRefusalPostsNoNoticeItself(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = ErrAnswerStale
	resp := e.qa.HandleViewSubmission(context.Background(), ViewSubmission{
		SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: e.meta(t, nil),
		ReceivedAt: time.Unix(1_000, 0), // long past its deadline on the wall clock
		Values:     vals("q0_choice", radio("0"), "q0_text", textVal("")),
	})
	if resp.ResponseAction != "errors" || len(e.poster.ephemerals) != 0 {
		t.Fatalf("resp=%+v eph=%+v", resp, e.poster.ephemerals)
	}
}

// The late notice re-verifies the actor and the DM on a fresh context.
func TestNotifyLateRefusalPostsNoticeToVerifiedDM(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.qa.NotifyLateRefusal(context.Background(), ViewSubmission{SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: e.meta(t, nil)}, ViewErrors("q0_text", "Write an answer."))
	if len(e.poster.ephemerals) != 1 || e.poster.ephemerals[0].text != "Your form wasn't sent: Write an answer." || e.poster.ephemerals[0].channel != "D1" {
		t.Fatalf("late refusal must post the notice: %+v", e.poster.ephemerals)
	}
}

func TestNotifyLateRefusalSuppressed(t *testing.T) {
	for name, setup := range map[string]func(*qEnv){
		// The actor is re-resolved from the Slack id; a user who does not own the run is refused.
		"actor re-linked, not the owner": func(e *qEnv) { e.sub.runErr = pgx.ErrNoRows },
		"no anchor":                      func(e *qEnv) { e.st.anchorErr = pgx.ErrNoRows },
		"anchor without a channel":       func(e *qEnv) { e.st.anchor.ChannelID = "" },
		"unlinked":                       func(e *qEnv) { e.st.userErr = pgx.ErrNoRows },
		"DM moved off":                   func(e *qEnv) { e.poster.dmChannel = "D2" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newQEnv(t, qShapes()["single"])
			setup(e)
			e.qa.NotifyLateRefusal(context.Background(), ViewSubmission{SlackUserID: "Uauth", CallbackID: "uzi_answer", PrivateMetadata: e.meta(t, nil)}, ViewErrors("q0_text", "Write an answer."))
			if len(e.poster.ephemerals) != 0 {
				t.Fatalf("no notice may go out: %+v", e.poster.ephemerals)
			}
		})
	}
}

// The answer sent to the run is the model's raw label (after TrimSpace); normalization decides
// emptiness and display only.
func TestSubmittedLabelIsTheRawLabel(t *testing.T) {
	zwj := "\U0001F468" + string(rune(0x200d)) + "\U0001F4BB dev" // man technologist joined by a ZWJ, then a word
	shy := "co" + string(rune(0xad)) + "operate"
	build := func(multi bool) runquestion.Payload {
		return runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{{
			Question: "Pick", MultiSelect: multi, Options: opts(string(rune(0x200b))+string(rune(0x200b)), " "+zwj+" ", shy),
		}}}
	}
	t.Run("modal", func(t *testing.T) {
		e := newQEnv(t, build(true))
		e.submit(t, e.meta(t, nil), vals("q0_choice", checks("0", "1"), "q0_text", textVal("")))
		if len(e.sub.answers) != 1 || len(e.sub.answers[0].answers) != 1 || e.sub.answers[0].answers[0] != zwj+"; "+shy {
			t.Fatalf("answers = %+v", e.sub.answers)
		}
	})
	t.Run("button", func(t *testing.T) {
		e := newQEnv(t, build(false))
		e.press(t, "slack_q_option_0")
		if len(e.sub.answers) != 1 || e.sub.answers[0].answers[0] != zwj || e.sub.answers[0].opts.Label != zwj {
			t.Fatalf("answers = %+v", e.sub.answers)
		}
	})
	t.Run("only-ZWSP label is still empty", func(t *testing.T) {
		if got := optionLabels(build(false).Questions[0]); len(got) != 2 {
			t.Fatalf("labels = %q, want the ZWSP-only option dropped", got)
		}
	})
}

// N2: a model text made only of control or format runes normalizes to nothing; no Slack text
// object may be empty (views.open and chat.postMessage reject them).
func TestQuestionTextOfOnlyFormatRunesFallsBack(t *testing.T) {
	zw := "\u200b\u200b"
	p := runquestion.Payload{QuestionID: "q-1", Questions: []runquestion.Item{{
		Header: zw, Question: zw + "\x07", Options: []runquestion.Option{{Label: zw}, {Label: "Real"}},
	}}}
	if got := optionLabels(p.Questions[0]); len(got) != 1 || got[0] != "Real" {
		t.Fatalf("a format-only label is treated as empty: %q", got)
	}
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			if typ, ok := x["type"].(string); ok && (typ == "plain_text" || typ == "mrkdwn") {
				if s, _ := x["text"].(string); strings.TrimSpace(s) == "" {
					t.Errorf("empty text object at %s: %v", path, x)
				}
			}
			for k, c := range x {
				walk(c, path+"."+k)
			}
		case []any:
			for i, c := range x {
				walk(c, path+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	for name, v := range map[string]any{
		"card":  questionThreadBlocks(uuid.New(), p, ""),
		"modal": answerModalView(p, "{}"),
	} {
		raw, _ := json.Marshal(v)
		if !strings.Contains(string(raw), noQuestionText) {
			t.Errorf("%s lacks the fallback text: %s", name, raw)
		}
		var tree any
		_ = json.Unmarshal(raw, &tree)
		walk(tree, name)
	}
	// Only the real label becomes a button and a modal option.
	if got := actionButtons(questionThreadBlocks(uuid.New(), p, "")); len(got) != 2 || got[0].Text.Text != "Real" {
		t.Errorf("buttons = %+v", got)
	}
}

// ---- same-id re-park with a changed payload (PRD #4847, CodeRabbit thread on verify) ----

// repark stores a new payload under the SAME question id, as a resumed run does, leaving the
// anchor's coordinates and the card untouched.
func (e *qEnv) repark(t *testing.T, p runquestion.Payload) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	e.st.question = raw
}

func reordered(p runquestion.Payload) runquestion.Payload {
	out := p
	out.Questions = append([]runquestion.Item(nil), p.Questions...)
	q := out.Questions[0]
	q.Options = append([]runquestion.Option(nil), q.Options...)
	for i, j := 0, len(q.Options)-1; i < j; i, j = i+1, j-1 {
		q.Options[i], q.Options[j] = q.Options[j], q.Options[i]
	}
	out.Questions[0] = q
	return out
}

func TestQuestionPressOnAReparkedReorderedPayloadIsRefused(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	press := e.button(t, "slack_q_option_0") // drawn from the payload the owner saw
	e.repark(t, reordered(e.payload))
	e.qa.HandleBlockAction(context.Background(), press)
	if len(e.sub.answers) != 0 {
		t.Fatalf("a press drawn from an older payload must not submit: %+v", e.sub.answers)
	}
	if got := e.lastEphemeral(t); got != answerMovedOnText {
		t.Fatalf("refusal = %q, want the moved-on notice", got)
	}
}

func TestQuestionPressWithoutADigestIsRefused(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	press := e.button(t, "slack_q_option_0")
	press.Value = strings.Replace(press.Value, `,"d":"`+questionPayloadDigest(e.payload)+`"`, ``, 1)
	if strings.Contains(press.Value, `"d":`) {
		t.Fatalf("fixture: digest not stripped from %s", press.Value)
	}
	e.qa.HandleBlockAction(context.Background(), press)
	if len(e.sub.answers) != 0 || e.lastEphemeral(t) != answerMovedOnText {
		t.Fatalf("a press without a digest must fail closed: %+v", e.sub.answers)
	}
}

func TestAnswerModalOnAReparkedReorderedPayloadIsRefused(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	meta := e.meta(t, nil) // the modal was rendered from the payload the owner saw
	e.repark(t, reordered(e.payload))
	resp := e.submit(t, meta, vals("q0_choice", radio("0"), "q0_text", textVal("")))
	if len(e.sub.answers) != 0 {
		t.Fatalf("a modal rendered from an older payload must not submit: %+v", e.sub.answers)
	}
	if resp.ResponseAction != "errors" || !strings.Contains(fmt.Sprint(resp.Errors), answerMovedOnText) {
		t.Fatalf("response = %+v, want the moved-on field error", resp)
	}
}

func TestAnswerModalUnchangedPayloadStillSubmitsTheShownLabel(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	meta := e.meta(t, nil)
	e.repark(t, e.payload) // re-stored, unchanged: same digest
	e.submit(t, meta, vals("q0_choice", radio("0"), "q0_text", textVal("")))
	want := optionLabels(e.payload.Questions[0])[0]
	if len(e.sub.answers) != 1 || len(e.sub.answers[0].answers) != 1 || e.sub.answers[0].answers[0] != want {
		t.Fatalf("answers = %+v, want [%q]", e.sub.answers, want)
	}
}
