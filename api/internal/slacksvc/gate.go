package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Sanitize the whole bounded reason before scrubbing, then bound its display.
// Refuse oversized legacy text rather than exposing a token split at an input
// cutoff. No findings enter this sink; gateBlocks applies EscapeMrkdwn afterward.
func gateCrossCheckReason(reason string) string {
	if len(reason) > 4096 {
		return "stored reason exceeds display limit"
	}
	var b strings.Builder
	for _, r := range reason {
		if !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) {
			b.WriteRune(r)
		}
	}
	clean := strings.ReplaceAll(ScrubSecrets(b.String()), "_", " ")
	n := 0
	b.Reset()
	for _, r := range clean {
		if n == 200 {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// gatedCrossCheckLine is the one-line outcome for a gated run whose gate carries no
// reason: the shared "passed" rule (latest row approve, not historical) says passed;
// no row says not checked; a historical row says it checked an earlier plan. Fixed
// text only, never findings or responses. A lookup failure yields no line and never
// fails the notification.
func (n *Notifier) gatedCrossCheckLine(ctx context.Context, run store.Run) string {
	s, err := n.store.GetLatestPlanCrossCheckSummary(ctx, store.GetLatestPlanCrossCheckSummaryParams{LeadRunID: run.ID, UserID: run.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "not checked"
	case err != nil:
		n.logf("load gate cross-check summary", err)
		return ""
	case s.Historical:
		return "checked an earlier version of this plan"
	case s.Verdict == "approve" && s.Round > 0:
		word := "rounds"
		if s.Round == 1 {
			word = "round"
		}
		return fmt.Sprintf("passed after %d %s", s.Round, word)
	}
	return ""
}

// exhaustedCrossCheckLine is the line for a revisions_exhausted gate (issue #5146): the
// round count and the final check's error/warning/info severity counts from the latest
// summary row, only when that row is current (not historical, verdict revise, round > 0).
// Only integers derived from the findings leave this function, never finding text, files or
// lead prose. Anything else yields "" so the caller keeps "revisions exhausted"; a lookup
// failure is logged and never fails the notification.
func (n *Notifier) exhaustedCrossCheckLine(ctx context.Context, run store.Run) string {
	s, err := n.store.GetLatestPlanCrossCheckSummary(ctx, store.GetLatestPlanCrossCheckSummaryParams{LeadRunID: run.ID, UserID: run.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ""
	case err != nil:
		n.logf("load gate cross-check findings", err)
		return ""
	case s.Historical || s.Verdict != "revise" || s.Round <= 0:
		return ""
	}
	line := fmt.Sprintf("checker still requests changes after %d rounds", s.Round)
	if counts := crossCheckSeverityCounts(s.Findings); counts != "" {
		line += " (" + counts + " findings in the final check)"
	}
	return line + "; review the findings and the lead's responses in uzi"
}

// crossCheckSeverityCounts renders the non-zero counts of the known severities in stored
// findings JSON, or "" when the findings are absent, unparseable or hold none of them.
func crossCheckSeverityCounts(raw []byte) string {
	var f struct {
		Items []struct {
			Severity string `json:"severity"`
		} `json:"items"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &f) != nil {
		return ""
	}
	counts := map[string]int{}
	for _, it := range f.Items {
		counts[it.Severity]++
	}
	var parts []string
	for _, sev := range []string{"error", "warning", "info"} {
		if c := counts[sev]; c > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c, sev))
		}
	}
	return strings.Join(parts, ", ")
}

// Action IDs on the approval-gate buttons (PRD #25 M4). Distinct namespace from
// the linker's slack_link_* ids, so the InboundMux can fan every action out to
// both handlers and exactly one acts on it. Exported so tests reference them.
//
// The approve id encodes the agent SOURCE (PRD #37 M7): a CLOSED set the server
// maps to a source constant, so no client-supplied source string ever reaches the
// server (strictly stronger than the web JSON-body path). `slack_gate_approve` is
// the legacy/no-roster id and maps to "own".
const (
	ActionGateApprove     = "slack_gate_approve"      // legacy + no-roster → "own"
	ActionGateApproveRepo = "slack_gate_approve_repo" // picker → "repo"
	ActionGateApproveOwn  = "slack_gate_approve_own"  // picker → "own"
	ActionGateReject      = "slack_gate_reject"
	// ActionGateRequestChanges opens the Request-changes modal (PRD #4847 module 3), whose
	// submission claims the gate and sends the revise_plan feedback the worker runs a fresh plan
	// turn on. Sibling of Reject, but the run stays awaiting_approval and re-gates with the next
	// plan version.
	ActionGateRequestChanges = "slack_gate_request_changes"
	// ActionGateOpen is the Open-in-uzi URL button. It carries a url (Slack opens
	// it) and is a no-op for the inbound handler.
	ActionGateOpen = "slack_gate_open"
)

// ErrSelectionRejected is the gatekeeper-facing translation of workersvc's
// ErrInvalidSelection (PRD #37 M7): the agent source the button named is no longer
// valid for the run — the roster changed under it (a requeue + re-detect emptied a
// roster the button was still labelled "(8)"). It is surfaced as an ephemeral with
// the GATE LEFT OPEN so the presser can retry, never as a hard failure. The
// adapter in main translates it, keeping slacksvc free of a workersvc import.
var ErrSelectionRejected = errors.New("slack: agent selection rejected by the server")

// ErrPlanRevisionPending means pending feedback prevents approval. The gate stays
// open; the server adapter translates the service error without a workersvc import.
var ErrPlanRevisionPending = errors.New("slack: plan revision is pending")

// ErrReviseCapReached is the gate-modal-facing translation of workersvc's
// ErrReviseCapReached (PRD #41): the run already hit PLAN_MAX_REVISIONS persisted
// revisions, so a further revise_plan is refused server-side. Surfaced to the user
// as a field error on the Request-changes modal (the gate stays parked) rather than a
// silent drop. The adapter in main translates it, keeping slacksvc free of a workersvc
// import.
var ErrReviseCapReached = errors.New("slack: plan revision limit reached")

// ErrGateRevisionMismatch is the gatekeeper- and gate-modal-facing translation of workersvc's
// *GateRevisionMismatchError (PRD #1795 M5): the verdict carried the revision of the card it
// came from, and the run is no longer awaiting approval at that revision (a newer plan was
// presented, or the gate was resolved elsewhere). The server wrote nothing. Surfaced as the
// superseded notice, never as success. The adapter in main translates it, keeping slacksvc
// free of a workersvc import.
var ErrGateRevisionMismatch = errors.New("slack: plan gate revision changed")

// ErrPlanExpired is the gate buttons' and modals' translation of workersvc's ErrPlanExpired
// (issue #5068): the plan approval expired and the run was cancelled before this verdict was
// written, so nothing was written. Surfaced as the plan-expired notice, never as success. The
// adapter in main translates it, keeping slacksvc free of a workersvc import.
var ErrPlanExpired = errors.New("slack: plan approval expired")

// planExpiredText answers a click or modal submission on a gate card whose plan approval
// expired: the run was cancelled and the decision was not applied.
const planExpiredText = "The plan approval expired and the run was cancelled; your decision was not applied."

// ErrFollowUpFinalizing is the replier-facing translation of workersvc's ErrFollowUpFinalizing
// (issue #4479): the interactive run's worker is finalizing it, so the follow-up was refused and
// will not be delivered. Surfaced as an ephemeral rather than a silent drop. The adapter in main
// translates it, keeping slacksvc free of a workersvc import.
var ErrFollowUpFinalizing = errors.New("slack: run is finishing; follow-up not delivered")

// ErrEvalInputNotAllowed translates the refusal to control a run owned by an eval.
var ErrEvalInputNotAllowed = errors.New("slack: run is controlled by its eval")

// EvalInputNotAllowedText directs users to the eval that owns the run.
const EvalInputNotAllowedText = "This run is controlled by its eval. To stop it, cancel the eval in uzi."

// followUpFinalizingText answers a threaded reply the finalizing run refused.
const followUpFinalizingText = "That run is finishing; your follow-up was not delivered."

// gateSupersededText answers a click or reply on a gate card that is no longer the live gate:
// the anchor moved to a newer card, or the server refused the card's revision.
const gateSupersededText = "This gate was superseded. Scroll down to the latest plan message."

// gateRecardSupersededText retires the prior gate card when a fresh one is posted below it.
// The re-card also fires on a same-plan re-presentation (the gate revision advanced with no
// new plan), so the copy points at the new card without claiming the plan changed.
const gateRecardSupersededText = "Superseded by the gate card below."

// gateNoLongerOpenText retires a gate card whose verdict the server refused for a changed
// revision (PRD #1795 M5). The refusal cannot tell a newer plan from a run that left the gate,
// so the copy claims neither: it only says this card is closed and where to look instead.
const gateNoLongerOpenText = "This plan gate is no longer open. Check the latest message in this thread, or open the run in uzi."

// ErrAnswerStale and ErrNotAwaitingInput are the replier-facing translations of
// workersvc's ErrStaleAnswer / ErrRunNotAwaitingInput (PRD #88 M3). Both mean the run
// left the question the reply was written against, between the replier reading its
// status and the submit landing — another surface answered, the deadline fired, or the
// run was cancelled. The adapter in main translates them, keeping slacksvc free of a
// workersvc import.
//
// They exist so a lost race is SURFACED rather than dropped. That matters more here
// than at the plan gate: the Slack ✅ is already a false confirmation in the
// mixed-fleet case (it fires when the row is enqueued, not when the worker acts on
// it), so an unacked, unexplained reply would widen a gap this feature is meant to
// keep narrow.
var (
	ErrAnswerStale      = errors.New("slack: the run moved on from that question")
	ErrNotAwaitingInput = errors.New("slack: the run is no longer waiting for an answer")
)

// Answer-submission outcomes beyond stale / not-awaiting (PRD #4847 module 2), translated by
// the adapter in main from workersvc's sentinels.
var (
	// ErrAnswerInvalid is a rejected answer body (workersvc.ErrInvalidAnswer).
	ErrAnswerInvalid = errors.New("slack: the answer was rejected as invalid")
	// ErrAnswerAlreadySubmitted: a Required-mode answer found an existing receipt.
	ErrAnswerAlreadySubmitted = errors.New("slack: this question was already answered")
	// ErrAnswerUncertain: COMMIT failed, so the answer may or may not have been recorded.
	ErrAnswerUncertain = errors.New("slack: the answer may not have been recorded")
	// ErrAnswerCardReplaced: the anchor no longer names the question card the answer came from.
	ErrAnswerCardReplaced = errors.New("slack: the question card was replaced")
)

// AnswerTotalTooLongError is ErrAnswerInvalid for the one rejection whose cause the modal can
// name: the answers together exceed the per-submission limit (workersvc.AnswerTotalTooLongError).
// Total and Limit are in runes.
type AnswerTotalTooLongError struct{ Total, Limit int }

func (e *AnswerTotalTooLongError) Error() string {
	return fmt.Sprintf("%s: answers total %d runes, over the %d-rune limit", ErrAnswerInvalid.Error(), e.Total, e.Limit)
}

// Unwrap lets errors.Is(err, ErrAnswerInvalid) keep matching.
func (e *AnswerTotalTooLongError) Unwrap() error { return ErrAnswerInvalid }

// AnswerMode selects how SubmitAnswers treats an existing receipt.
type AnswerMode int

const (
	// AnswerRequired accepts only the first answer for a question.
	AnswerRequired AnswerMode = iota
	// AnswerRecordOnly records the receipt but never refuses on one (threaded replies).
	AnswerRecordOnly
)

// AnswerOptions carries what SubmitAnswers needs beyond the answer itself: the anchor
// coordinates the submit must still match once the anchor row is locked, the receipt
// mode and the receipt label.
type AnswerOptions struct {
	ChannelID  string
	RootTS     string
	QuestionTS string
	QuestionID string
	// QuestionDigest is the digest of the payload the surface was rendered from; the answer
	// transaction refuses when the anchor's recorded digest or the newest stored payload differs.
	// A threaded reply passes the anchor's recorded digest; empty skips the check and is only for
	// callers that bind no payload.
	QuestionDigest string
	Mode           AnswerMode
	Label          string
}

// maxGateAgentNames bounds how many repo agent names the gate lists (Slack's
// section text caps at 3000 chars; the roster caps at 16). Extra names collapse to
// "+N more" so the message stays scannable.
const maxGateAgentNames = 10

// gateState values recorded on slack_run_messages.gate_state.
const (
	gateStateOpen = "open"
)

// maxSlackSectionRunes bounds a Block Kit section's text to Slack's 3000-char limit
// (with headroom for the truncation ellipsis and any partial-entity slack). Applied
// to the plan-in-thread render (PRD #41 Decision 10); slicing is on a rune boundary.
const maxSlackSectionRunes = 2900

// gateBlocks builds the awaiting_approval gate message: a short prompt with NO
// plan excerpt (content minimization — the plan stays behind the deep link) plus
// the approve/reject buttons and an Open-in-uzi link button. Each interactive
// button carries the run id in its value so the inbound handler knows which run;
// the ACTOR is always the Slack-authenticated envelope user and the submit is
// ownership-checked, so a forged value can only ever act on a run the presser owns.
//
// Agent picker (PRD #37 M7): when the run detected a repo roster, the gate offers
// TWO approve buttons — "Approve · repo agents (N)" (source repo) and "Approve · my
// templates" (source own) — and lists the repo agent NAMES in the body. Each
// button's native confirm dialog states which roster it uses; the confirm IS the
// opt-in record. When no roster is detected (NULL or [] — rendered identically),
// the single legacy Approve button (source own) is shown, byte-identical to today.
// Descriptions are NEVER rendered (repo-authored free text); names are
// IsValidName-validated kebab-case and additionally mrkdwn-escaped as defense in
// depth.
func gateBlocks(runID uuid.UUID, base string, repoAgentNames []string, repoAgentFolder, requestedSource string, crossCheckReason ...string) []slack.Block {
	repoAgentFolder = slackRepoAgentFolder(repoAgentFolder)
	var section *slack.SectionBlock
	var approveElems []slack.BlockElement

	if len(repoAgentNames) > 0 {
		section = slack.NewSectionBlock(
			slack.NewTextBlockObject(slack.MarkdownType,
				"*Plan ready for review.* This repo defines its own agents in `"+repoAgentFolder+"/`. "+
					"Approve with the repo's agents, or with your own uzi templates.\n"+
					gateAgentNamesLine(repoAgentNames),
				false, false),
			nil, nil)

		repoBtn := slack.NewButtonBlockElement(ActionGateApproveRepo, runID.String(),
			slack.NewTextBlockObject(slack.PlainTextType, fmt.Sprintf("Approve · repo agents (%d)", len(repoAgentNames)), false, false))
		repoBtn.Style = slack.StylePrimary
		repoBtn.Confirm = approveConfirm("repo", len(repoAgentNames), repoAgentFolder)

		ownBtn := slack.NewButtonBlockElement(ActionGateApproveOwn, runID.String(),
			slack.NewTextBlockObject(slack.PlainTextType, "Approve · my templates", false, false))
		ownBtn.Confirm = approveConfirm("own", 0, repoAgentFolder)

		approveElems = []slack.BlockElement{repoBtn, ownBtn}
		if requestedSource == "own" {
			repoBtn.Style, ownBtn.Style = "", slack.StylePrimary
			approveElems = []slack.BlockElement{ownBtn, repoBtn}
		}
	} else {
		section = slack.NewSectionBlock(
			slack.NewTextBlockObject(slack.MarkdownType,
				"*Plan ready for review.* Approve to let the run continue, or reject to send it back. The plan is in uzi.",
				false, false),
			nil, nil)

		approve := slack.NewButtonBlockElement(ActionGateApprove, runID.String(),
			slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false))
		approve.Style = slack.StylePrimary
		approve.Confirm = slack.NewConfirmationBlockObject(
			slack.NewTextBlockObject(slack.PlainTextType, "Approve this plan?", false, false),
			slack.NewTextBlockObject(slack.PlainTextType, "The run will continue and implement the plan.", false, false),
			slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false),
			slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
		)
		approveElems = []slack.BlockElement{approve}
	}

	if len(crossCheckReason) > 0 {
		if reason := gateCrossCheckReason(crossCheckReason[0]); reason != "" {
			section.Text.Text += "\nPlan cross-check: " + EscapeMrkdwn(reason)
		}
	}

	// Request changes (PRD #41): the default-styled sibling of Reject — parks the run
	// for a revision instead of ending it. No confirm dialog on the button: it opens
	// a modal, and submitting that modal is the deliberate step; the revision is capped server-side.
	requestChanges := slack.NewButtonBlockElement(ActionGateRequestChanges, runID.String(),
		slack.NewTextBlockObject(slack.PlainTextType, "Request changes", false, false))

	reject := slack.NewButtonBlockElement(ActionGateReject, runID.String(),
		slack.NewTextBlockObject(slack.PlainTextType, "Reject", false, false))
	reject.Style = slack.StyleDanger

	elements := append(approveElems, requestChanges, reject)
	if link := runURL(base, runID); link != "" {
		open := slack.NewButtonBlockElement(ActionGateOpen, runID.String(),
			slack.NewTextBlockObject(slack.PlainTextType, "Open in uzi", false, false))
		open.URL = link
		elements = append(elements, open)
	}
	return []slack.Block{section, slack.NewActionBlock("slack_gate", elements...)}
}

// approveConfirm is the native confirm dialog for a source-scoped approve (PRD #37
// M7): the opt-in record for choosing the repo's agents (vs the user's templates).
// A repo confirm names the count; an own confirm needs none.
func approveConfirm(source string, n int, repoAgentFolder string) *slack.ConfirmationBlockObject {
	title, body := "Use your agent templates?", "The run will implement the plan using your uzi agent templates."
	if source == "repo" {
		title = "Use the repo's agents?"
		body = fmt.Sprintf(
			"The run will implement the plan using the %d agent(s) the repository defines in %s/ — not your uzi templates. "+
				"They are authored by the repo, so their review is not uzi's own.", n, slackRepoAgentFolder(repoAgentFolder))
	}
	return slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, title, false, false),
		slack.NewTextBlockObject(slack.PlainTextType, body, false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
	)
}

// slackRepoAgentFolder limits rendered paths to the two supported roster folders.
func slackRepoAgentFolder(folder string) string {
	if folder == ".codex/agents" {
		return folder
	}
	return ".claude/agents"
}

// gateAgentNamesLine renders the repo agent names as a mrkdwn line, capped at
// maxGateAgentNames with a "+N more" tail. Each name is IsValidName-validated
// kebab-case (so it cannot carry mrkdwn), and mrkdwn-escaped anyway as defense in
// depth. Descriptions are never included.
func gateAgentNamesLine(names []string) string {
	shown, extra := names, 0
	if len(shown) > maxGateAgentNames {
		extra = len(shown) - maxGateAgentNames
		shown = shown[:maxGateAgentNames]
	}
	quoted := make([]string, len(shown))
	for i, n := range shown {
		quoted[i] = "`" + EscapeMrkdwn(n) + "`"
	}
	line := "Repo agents: " + strings.Join(quoted, ", ")
	if extra > 0 {
		line += fmt.Sprintf(" +%d more", extra)
	}
	return line
}

// truncateForSlackSection bounds text to Slack's 3000-char section-block limit on a
// RUNE boundary (PRD #41 Decision 10) — a multi-byte rune is never split. Applied to
// the already-escaped plan blob before it becomes a section; the deep link is a
// SEPARATE block outside this bound, so it can never be truncated away.
func truncateForSlackSection(s string) string {
	r := []rune(s)
	if len(r) <= maxSlackSectionRunes {
		return s
	}
	kept := string(r[:maxSlackSectionRunes])
	// The rune slice may land INSIDE an emitted <https://…|label>, leaving a
	// trailing "<" with no matching ">" — an unbalanced open that re-opens Slack's
	// <url|label> grammar and the exact injection PRD #292 closes. If the last "<"
	// in the kept region has no ">" after it, drop from that "<" onward. A "<" with
	// a ">" after it is a complete token and is left intact.
	if i := strings.LastIndexByte(kept, '<'); i >= 0 && !strings.ContainsRune(kept[i:], '>') {
		kept = kept[:i]
	}
	return kept + "\n…"
}

// planThreadBlocks renders the plan into the run's DM thread at the approval gate
// (PRD #41 Decision 10 — Slack gate parity). Pipeline: ScrubSecrets (credential
// defense in depth) → SlackMrkdwn RENDERS the WHOLE blob → truncate → deep link appended
// as a SEPARATE trusted block.
//
// SlackMrkdwn renders the untrusted plan CommonMark into real Slack mrkdwn — headings
// and bold become *bold*, list items become • bullets, and an https link authored in the
// plan becomes a live <url|label> — while owning its own &<>-escaping (PRD #292 Decision
// 2). It is injection-safe: any <, >, &, a <@Uxxx> mention, or a spoofed <https://evil|Open>
// link a hostile plan embeds is escaped inert, so only markdown the plan itself authored
// renders. The plan blob carries NO trusted markup of its own; the one trusted element,
// the "full plan in uzi" deep link, is added in its own block OUTSIDE the truncated region
// so it is never split or displaced by an over-long plan.
func planThreadBlocks(runID uuid.UUID, planMD, base string) []slack.Block {
	body := truncateForSlackSection(SlackMrkdwn(ScrubSecrets(planMD)))
	blocks := []slack.Block{
		slack.NewSectionBlock(
			slack.NewTextBlockObject(slack.MarkdownType, body, false, false), nil, nil),
	}
	if u := runURL(base, runID); u != "" {
		blocks = append(blocks, slack.NewContextBlock("slack_gate_plan_link",
			slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("<%s|Open the full plan in uzi>", u), false, false)))
	}
	return blocks
}

// gateResolvedBlocks renders a resolved gate as a single section with no action
// block, so editing the gate message with it removes the Approve/Reject buttons.
// text is a fixed caller-built template; it is mrkdwn-escaped as defense in depth.
func gateResolvedBlocks(text string) []slack.Block {
	return []slack.Block{slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, EscapeMrkdwn(text), false, false), nil, nil)}
}

// isGateAction reports whether an action id belongs to the gate handler. The
// Open-in-uzi url button is deliberately excluded — it navigates, it is not a
// server action.
func isGateAction(actionID string) bool {
	switch actionID {
	case ActionGateApprove, ActionGateApproveRepo, ActionGateApproveOwn,
		ActionGateReject, ActionGateRequestChanges:
		return true
	default:
		return false
	}
}

// InboundMux fans one inbound Block Kit action out to several handlers. The
// action-id namespaces are disjoint (the linker owns slack_link_*, the gatekeeper
// owns slack_gate_*), so each action is acted on by exactly one handler while the
// others hit their default-ignore branch. Order is irrelevant.
type InboundMux []InboundHandler

// HandleBlockAction implements InboundHandler.
func (m InboundMux) HandleBlockAction(ctx context.Context, a BlockAction) {
	for _, h := range m {
		if h != nil {
			h.HandleBlockAction(ctx, a)
		}
	}
}

var _ InboundHandler = InboundMux(nil)
