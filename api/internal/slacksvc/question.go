package slacksvc

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
)

// Answer-bearing limits for the card and modal text (PRD #4847 module 2). Slack caps a
// button's text and an option's text at 75 characters; the modal prompt rides a plain_text
// section. The option description is bounded at 75 as well, which is Slack's own limit for
// an option's description (a longer one makes views.open fail).
const (
	// maxInlineRunes bounds every single-line model field: button text, option text and
	// option description share Slack's 75-character limit.
	maxInlineRunes      = 75
	maxModalPromptRunes = 2000
	maxQuestionsInModal = 10
	maxModalOptions     = 10
	// maxModalBlocks is Slack's cap on the blocks of a modal view.
	maxModalBlocks       = 100
	maxModalTextRunes    = 2000
	questionActionsBlock = "slack_question_actions"
)

// normalizeModelText strips what a model-authored string must never smuggle into a card:
// every control rune except the newline, and every Unicode format (Cf) rune. It runs on each
// field BEFORE the trusted assembly, so a credential an attacker split with a zero-width
// space is joined again and the scrubber sees it whole. It is not a scrubber.
func normalizeModelText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// noQuestionText stands in for a model question that normalizes to nothing (only control or
// format runes), so no Slack text object is ever empty.
const noQuestionText = "(no question text)"

// boundRunes cuts s to at most n runes on a rune boundary.
func boundRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// inlineModelText renders one model field as a single plain line for a button, an option or a
// receipt label: normalize, collapse whitespace, scrub, then bound to maxInlineRunes. The
// order matters: the scrub runs on the whole normalized text and the bound last, so a bound
// never splits a credential into a fragment the scrubber would miss.
func inlineModelText(s string) string {
	s = strings.Join(strings.Fields(normalizeModelText(s)), " ")
	return strings.TrimSpace(boundRunes(ScrubSecrets(s), maxInlineRunes))
}

// blockModelText is inlineModelText for multi-line prose (a modal prompt): newlines survive.
func blockModelText(s string, n int) string {
	return strings.TrimSpace(boundRunes(ScrubSecrets(normalizeModelText(s)), n))
}

// normalizedLabel is an option's label with control and format runes dropped and trimmed. It
// decides emptiness (a label that is only such runes is absent everywhere) and drives DISPLAY
// only; the text sent to the run is the model's own label (see optionLabels).
func normalizedLabel(o runquestion.Option) string {
	return strings.TrimSpace(normalizeModelText(o.Label))
}

// optionLabels returns the item's non-empty options' labels in order, each the model's raw label
// after TrimSpace, so the answer sent to the run keeps characters normalization would drop for
// display (a ZWJ in an emoji sequence, a soft hyphen). "Non-empty" is decided on the normalized
// label. The index of a label in THIS list is what a button value or a modal option value
// carries; the handler re-reads the label by that index from the stored payload and never
// trusts what the client sent back.
func optionLabels(it runquestion.Item) []string {
	var out []string
	for _, o := range it.Options {
		if normalizedLabel(o) != "" {
			out = append(out, strings.TrimSpace(o.Label))
		}
	}
	return out
}

// oneClickLabels returns the labels that become one button each, or nil when the card is not
// the one-click shape: exactly one question, not multi-select, with 1 to 5 non-empty labels.
func oneClickLabels(p runquestion.Payload) []string {
	if len(p.Questions) != 1 || p.Questions[0].MultiSelect {
		return nil
	}
	labels := optionLabels(p.Questions[0])
	if len(labels) == 0 || len(labels) > maxQuestionOptionButtons {
		return nil
	}
	return labels
}

// questionButtonValue is a question button's value: a ROUTING HINT. The handler re-reads the
// label from the stored payload by Index. Digest binds the press to the payload the card was
// rendered from (questionPayloadDigest): a resumed run can re-park the SAME question id with
// different options, and an index is only meaningful against the payload it was drawn from.
type questionButtonValue struct {
	RunID      string `json:"run_id"`
	QuestionID string `json:"question_id"`
	Index      *int   `json:"index,omitempty"`
	Digest     string `json:"d,omitempty"`
}

// questionPayloadDigest is runquestion.Digest of the payload a card or modal was rendered
// from. The handler compares it with the newest stored payload in verify, and the answer
// transaction compares it again under the run lock (AnswerOptions.QuestionDigest), so an option
// index or a per-question field is never resolved against a payload the owner did not see. A
// client that forges it can only name the current payload, and the actor is owner-verified.
func questionPayloadDigest(p runquestion.Payload) string { return runquestion.Digest(p) }

// questionBody renders the questions as ONE untrusted plain-text blob, carrying no
// markup of its own. Everything in it is model-authored, so the caller escapes it
// wholesale and keeps every trusted element (the prompt, the deep link) in its own
// block — see questionThreadBlocks.
//
// Each model field is normalized (control and format runes dropped) BEFORE it is assembled
// with the trusted bullets and line breaks; the assembled blob is then scrubbed, rendered and
// truncated by the caller, in that order.
//
// Options are listed as suggestions, never as a closed set: free text is always a
// valid answer (PRD #88 Decision 1), and a thread reply is always accepted.
//
// On the one-click shape (oneClickLabels) each option is numbered from 1, in the same order and
// with the same empty-label skip as the buttons, so "2." names the second button.
func questionBody(p runquestion.Payload) string {
	numbered := oneClickLabels(p) != nil
	var b strings.Builder
	for i, q := range p.Questions {
		if i > 0 {
			b.WriteString("\n\n")
		}
		if len(p.Questions) > 1 {
			fmt.Fprintf(&b, "%d. ", i+1)
		}
		if h := strings.TrimSpace(normalizeModelText(q.Header)); h != "" {
			b.WriteString(h + "\n")
		}
		if qt := strings.TrimSpace(normalizeModelText(q.Question)); qt != "" {
			b.WriteString(qt)
		} else {
			b.WriteString(noQuestionText)
		}
		if len(q.Options) == 0 {
			continue
		}
		if q.MultiSelect {
			b.WriteString("\nSuggested answers (any that apply, or your own words):")
		} else {
			b.WriteString("\nSuggested answers (or your own words):")
		}
		n := 0
		for _, o := range q.Options {
			label := normalizedLabel(o)
			if label == "" {
				continue
			}
			n++
			if numbered {
				fmt.Fprintf(&b, "\n• %d. %s", n, label)
			} else {
				b.WriteString("\n• " + label)
			}
			if d := strings.TrimSpace(normalizeModelText(o.Description)); d != "" {
				b.WriteString(": " + d)
			}
		}
	}
	return b.String()
}

// questionActionsBlockFor builds the card's actions block: one button per option in the
// one-click case, plus "Answer…" always. Button text is the option label, normalized,
// scrubbed and bounded to 75 runes as plain_text; the value is a routing hint only.
func questionActionsBlockFor(runID uuid.UUID, p runquestion.Payload) *slack.ActionBlock {
	var elems []slack.BlockElement
	digest := questionPayloadDigest(p)
	for i, label := range oneClickLabels(p) {
		text := inlineModelText(label)
		if text == "" {
			text = fmt.Sprintf("Option %d", i+1)
		}
		idx := i
		val, _ := json.Marshal(questionButtonValue{RunID: runID.String(), QuestionID: p.QuestionID, Index: &idx, Digest: digest})
		elems = append(elems, slack.NewButtonBlockElement(fmt.Sprintf("%s%d", ActionQuestionOptionPrefix, i), string(val),
			slack.NewTextBlockObject(slack.PlainTextType, text, false, false)))
	}
	val, _ := json.Marshal(questionButtonValue{RunID: runID.String(), QuestionID: p.QuestionID, Digest: digest})
	answer := slack.NewButtonBlockElement(ActionQuestionAnswer, string(val),
		slack.NewTextBlockObject(slack.PlainTextType, "Answer…", false, false))
	answer.Style = slack.StylePrimary
	elems = append(elems, answer)
	return slack.NewActionBlock(questionActionsBlock, elems...)
}

// questionThreadBlocks renders a clarification question into the run's DM thread
// (PRD #88 M3, PRD #4847). It reuses the plan gate's pipeline verbatim (PRD #41 Decision 10,
// D-J): normalize each field → ScrubSecrets → SlackMrkdwn RENDERS the whole UNTRUSTED blob →
// truncate on a rune boundary → trusted markup appended as SEPARATE blocks.
//
// SlackMrkdwn renders the untrusted question CommonMark into real Slack mrkdwn (*bold*,
// • bullets, an https <url|label> the question itself authored) while owning its own
// &<>-escaping (PRD #292 Decision 2): it is injection-safe, neutralizing any <@Uxxx>
// mention or spoofed <https://evil|Open> link an injected question embeds. The ASSEMBLED
// message is never re-escaped — the prompt, the buttons and the deep link are their own
// blocks, outside the truncated region, so an over-long question cannot displace them.
//
// The card carries an actions block: one button per option when the question is one-click
// (see oneClickLabels), and "Answer…" (the modal) always. A threaded reply stays a valid
// answer, so the prompt says so. The notifier edits this card to its submitted or closed
// state from the database; see questionStateBlocks.
func questionThreadBlocks(runID uuid.UUID, p runquestion.Payload, base string) []slack.Block {
	var prompt string
	switch {
	case len(p.Questions) > 1:
		prompt = fmt.Sprintf("*The run needs your answer to %d questions.* Press Answer… to respond to each, or reply in this thread. One reply answers the card.",
			len(p.Questions))
	case len(oneClickLabels(p)) > 0:
		prompt = "*The run needs your answer.* Pick an option or press Answer…, or reply in this thread."
	default:
		prompt = "*The run needs your answer.* Press Answer…, or reply in this thread."
	}
	blocks := []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, prompt, false, false), nil, nil),
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType,
			truncateForSlackSection(SlackMrkdwn(ScrubSecrets(questionBody(p)))), false, false), nil, nil),
		questionActionsBlockFor(runID, p),
	}
	if u := runURL(base, runID); u != "" {
		blocks = append(blocks, slack.NewContextBlock("slack_question_link",
			slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("<%s|Answer in uzi instead>", u), false, false)))
	}
	return blocks
}

// The card's terminal copy. Only an option label is ever echoed back; free text never is.
const (
	questionClosedText    = "Question closed"
	questionSubmittedText = "Answer submitted"
)

// questionRetiredText is what a card shows after a changed same-id payload replaced it.
const questionRetiredText = "This card was refreshed. Answer the latest question card when it appears."

// questionRetiredBlocks renders the retired-card state like questionStateBlocks.
func questionRetiredBlocks() ([]slack.Block, string) {
	return []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, questionRetiredText, false, false), nil, nil)}, questionRetiredText
}

// questionStateBlocks renders the card without buttons: closed (label ignored), or submitted
// with an optional option label. The label comes from a stored receipt, which is itself an
// echo of model-authored text, so it takes the same normalize, scrub and bound as a button.
func questionStateBlocks(closed bool, label string) ([]slack.Block, string) {
	text := questionClosedText
	if !closed {
		text = questionSubmittedText
		if l := inlineModelText(label); l != "" {
			text += " · " + EscapeMrkdwn(l)
		}
	}
	return []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)}, text
}
