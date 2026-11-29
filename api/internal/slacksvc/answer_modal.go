package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The Answer modal (PRD #4847 module 2): callback_id uzi_answer. Per question i it carries a
// choice input q<i>_choice (radio buttons, or checkboxes for a multi-select question) when the
// question has 1 to 10 non-empty options, and a separate multiline text input q<i>_text. With
// more than 10 options the options are listed as text and q<i>_text is required.
// CallbackAnswer is the Answer modal's callback_id, the key it registers under on the ViewRouter.
const CallbackAnswer = "uzi_answer"

const (
	viewKindAnswer = "answer"

	answerChoiceAction = "answer_choice"
	answerTextAction   = "answer_text"
)

func choiceBlockID(i int) string { return "q" + strconv.Itoa(i) + "_choice" }
func textBlockID(i int) string   { return "q" + strconv.Itoa(i) + "_text" }

// hasChoiceBlock reports whether question it gets a choice input: 1 to 10 non-empty options.
func hasChoiceBlock(it runquestion.Item) bool {
	n := len(optionLabels(it))
	return n >= 1 && n <= maxModalOptions
}

// plainText is a plain_text object.
func plainText(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.PlainTextType, s, false, false)
}

// answerModalView builds the modal for a payload of at most maxQuestionsInModal questions.
// Every model-authored string is normalized, scrubbed and bounded, and rides plain_text.
func answerModalView(p runquestion.Payload, privateMetadata string) slack.ModalViewRequest {
	var blocks []slack.Block
	for i, it := range p.Questions {
		prompt := blockModelText(it.Question, maxModalPromptRunes)
		if prompt == "" {
			prompt = noQuestionText
		}
		if h := inlineModelText(it.Header, maxOptionLabelRunes); h != "" {
			prompt = h + "\n" + prompt
			prompt = boundRunes(prompt, maxModalPromptRunes)
		}
		if len(p.Questions) > 1 {
			prompt = boundRunes(fmt.Sprintf("%d. %s", i+1, prompt), maxModalPromptRunes)
		}
		blocks = append(blocks, slack.NewSectionBlock(plainText(prompt), nil, nil))

		labels := optionLabels(it)
		switch {
		case hasChoiceBlock(it):
			opts := make([]*slack.OptionBlockObject, 0, len(labels))
			k := 0
			for _, o := range it.Options {
				l := normalizedLabel(o)
				if l == "" {
					continue
				}
				text := inlineModelText(l, maxOptionLabelRunes)
				if text == "" {
					text = fmt.Sprintf("Option %d", k+1)
				}
				var desc *slack.TextBlockObject
				if d := inlineModelText(o.Description, maxOptionDescRunes); d != "" {
					desc = plainText(d)
				}
				opts = append(opts, slack.NewOptionBlockObject(strconv.Itoa(k), plainText(text), desc))
				k++
			}
			var el slack.BlockElement
			label := "Pick one"
			if it.MultiSelect {
				el = slack.NewCheckboxGroupsBlockElement(answerChoiceAction, opts...)
				label = "Pick any that apply"
			} else {
				el = slack.NewRadioButtonsBlockElement(answerChoiceAction, opts...)
			}
			blocks = append(blocks, slack.NewInputBlock(choiceBlockID(i), plainText(label), nil, el).WithOptional(true))
		case len(labels) > maxModalOptions:
			var b strings.Builder
			b.WriteString("Suggested answers:")
			for _, o := range it.Options {
				if l := inlineModelText(o.Label, maxOptionLabelRunes); l != "" {
					b.WriteString("\n• " + l)
				}
			}
			blocks = append(blocks, slack.NewSectionBlock(plainText(boundRunes(b.String(), maxModalPromptRunes)), nil, nil))
		}

		textLabel, optional := "Your answer", false
		if hasChoiceBlock(it) {
			textLabel, optional = "Details (optional)", true
		}
		input := slack.NewPlainTextInputBlockElement(nil, answerTextAction).WithMultiline(true).WithMaxLength(maxModalTextRunes)
		hint := plainText(fmt.Sprintf("Sent to the run as your answer. Max %d characters.", maxModalTextRunes))
		blocks = append(blocks, slack.NewInputBlock(textBlockID(i), plainText(textLabel), hint, input).WithOptional(optional))
	}
	return slack.ModalViewRequest{
		Type:            slack.VTModal,
		CallbackID:      callbackAnswer,
		Title:           plainText("Answer uzi"),
		Submit:          plainText("Send answer"),
		Close:           plainText("Cancel"),
		PrivateMetadata: privateMetadata,
		Blocks:          slack.Blocks{BlockSet: blocks},
	}
}

// firstAnswerBlock names the block a whole-form error attaches to: question 0's choice block
// when it has one, else its text block (both exist in the view the modal was built from).
func firstAnswerBlock(p runquestion.Payload) string {
	if len(p.Questions) > 0 && hasChoiceBlock(p.Questions[0]) {
		return choiceBlockID(0)
	}
	return textBlockID(0)
}

// HandleViewSubmission handles an uzi_answer submission. The transport already applied the
// shared flood limiter and runs this on the submitter's lane; the actor is the authenticated
// envelope user. private_metadata is a routing hint: every coordinate is re-checked against the
// live anchor and the run before anything is written, and the chosen labels are re-read BY
// INDEX from the stored payload.
func (q *QuestionActions) HandleViewSubmission(ctx context.Context, v ViewSubmission) ViewResponse {
	if v.CallbackID != callbackAnswer {
		return ViewResponse{}
	}
	return q.answerSubmission(ctx, v)
}

// NotifyLateRefusal implements LateRefusalNotifier: the transport calls it when this handler's
// refusal lost the race with the guard ACK (the modal already closed empty, the field error was
// dropped). The submitter is told the answer may not have been recorded, but only after the
// actor and the DM are verified again: the user must still resolve to the same confirmed user
// and their DM must still be the anchor's channel (when an anchor exists). ctx is fresh.
func (q *QuestionActions) NotifyLateRefusal(ctx context.Context, v ViewSubmission) {
	if v.CallbackID != callbackAnswer {
		return
	}
	slackID := strings.TrimSpace(v.SlackUserID)
	if slackID == "" {
		return
	}
	user, err := q.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if err != nil {
		return
	}
	ver := verified{user: user}
	if meta, merr := DecodeViewMetadata(v.PrivateMetadata); merr == nil {
		if runID, perr := uuid.Parse(meta.RunID); perr == nil {
			if anchor, aerr := q.store.GetSlackRunMessage(ctx, runID); aerr == nil {
				ver.anchor = anchor
			}
		}
	}
	q.noticeUncertain(ctx, slackID, ver)
}

// answerSubmission is the submission's work. It returns the response the transport ACKs with.
func (q *QuestionActions) answerSubmission(ctx context.Context, v ViewSubmission) ViewResponse {
	fail := func(block, msg string) ViewResponse { return ViewErrors(block, msg) }
	slackID := strings.TrimSpace(v.SlackUserID)
	meta, err := DecodeViewMetadata(v.PrivateMetadata)
	runID, rerr := uuid.Parse(meta.RunID)
	if err != nil || rerr != nil || meta.Kind != viewKindAnswer || slackID == "" {
		return fail(busyBlockID(v), answerMovedOnText)
	}
	ver, refusal := q.verify(ctx, slackID, runID, meta.QuestionID, func(anc store.SlackRunMessage) bool {
		return meta.ChannelID == anc.ChannelID && meta.MessageTS == anc.QuestionTs.String && meta.RootTS == anc.RootTs
	})
	if refusal != "" {
		return fail(busyBlockID(v), refusal)
	}
	p := ver.payload
	first := firstAnswerBlock(p)
	if len(p.Questions) > maxQuestionsInModal {
		return fail(first, answerTooManyText)
	}

	answers := make([]string, len(p.Questions))
	errs := map[string]string{}
	for i, it := range p.Questions {
		// R9: the text bound is checked in RUNES, before anything is truncated or persisted.
		text := strings.TrimSpace(v.Values[textBlockID(i)][answerTextAction].Value)
		if len([]rune(text)) > maxModalTextRunes {
			errs[textBlockID(i)] = fmt.Sprintf("Keep this under %d characters.", maxModalTextRunes)
			continue
		}
		var chosen []string
		if hasChoiceBlock(it) {
			sel, bad := selectedOptions(v.Values[choiceBlockID(i)][answerChoiceAction], it, optionLabels(it))
			if bad {
				errs[choiceBlockID(i)] = "That choice is no longer available. Open the form again."
				continue
			}
			chosen = sel
		}
		var parts []string
		if len(chosen) > 0 {
			parts = append(parts, strings.Join(chosen, "; "))
		}
		if text != "" {
			parts = append(parts, text)
		}
		if len(parts) == 0 {
			block := textBlockID(i)
			msg := "Write an answer."
			if hasChoiceBlock(it) {
				block, msg = choiceBlockID(i), "Pick an option or write an answer below."
			}
			errs[block] = msg
			continue
		}
		answers[i] = strings.Join(parts, "\n")
	}
	if len(errs) > 0 {
		return ViewResponse{ResponseAction: "errors", Errors: errs}
	}

	wctx, cancel := writeContext(ctx)
	defer cancel()
	err = q.svc.SubmitAnswers(wctx, ver.user.ID, runID, p.QuestionID, answers, AnswerOptions{
		ChannelID: ver.anchor.ChannelID, RootTS: ver.anchor.RootTs, QuestionTS: ver.anchor.QuestionTs.String,
		QuestionID: p.QuestionID, Mode: AnswerRequired,
	})
	switch {
	case err == nil:
		q.refreshCard(runID)
		return ViewResponse{}
	case errors.Is(err, ErrAnswerAlreadySubmitted):
		q.refreshCard(runID)
		return fail(first, answerAlreadyText)
	case errors.Is(err, ErrAnswerCardReplaced):
		return fail(first, answerReplacedText)
	case errors.Is(err, ErrAnswerStale), errors.Is(err, ErrNotAwaitingInput):
		return fail(first, answerMovedOnText)
	case errors.Is(err, ErrAnswerInvalid):
		return fail(first, answerInvalidText)
	case errors.Is(err, ErrAnswerUncertain):
		// Close the modal and tell the user, after re-verifying the actor and the DM.
		// wctx may be dead (the commit failed on its deadline), so the notice gets its own.
		nctx, ncancel := writeContext(ctx)
		defer ncancel()
		q.noticeUncertain(nctx, slackID, ver)
		return ViewResponse{}
	}
	q.logf("submit answer", err)
	return fail(first, answerFailedText)
}

// selectedOptions maps the submitted option values to labels re-read by index from the stored
// payload. It reports bad when a value is not an in-range index, a single-select question
// carries more than one, or an index repeats.
func selectedOptions(el slack.BlockAction, it runquestion.Item, labels []string) ([]string, bool) {
	var values []string
	if it.MultiSelect {
		for _, o := range el.SelectedOptions {
			values = append(values, o.Value)
		}
	} else if el.SelectedOption.Value != "" {
		values = append(values, el.SelectedOption.Value)
	}
	if !it.MultiSelect && len(values) > 1 {
		return nil, true
	}
	seen := map[int]bool{}
	idxs := make([]int, 0, len(values))
	for _, s := range values {
		i, err := strconv.Atoi(s)
		if err != nil || i < 0 || i >= len(labels) || seen[i] {
			return nil, true
		}
		seen[i] = true
		idxs = append(idxs, i)
	}
	sort.Ints(idxs) // option order, not click order, so the answer is stable
	out := make([]string, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, labels[i])
	}
	return out, false
}
