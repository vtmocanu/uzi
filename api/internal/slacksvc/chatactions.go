package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Action IDs on the chat cards (PRD #191 M4/M5). A THIRD disjoint namespace beside
// slack_link_* (linker) and slack_gate_* (gatekeeper): the InboundMux fans every
// action to all handlers and exactly one — here, ChatActions — acts on a slack_chat_*
// id. A chat card is NOT the Gatekeeper's job: it satisfies none of the gate's
// preconditions (awaiting_approval, gate_ts match), so it gets its own handler
// (Decision 12).
const (
	ActionChatProposalCreate  = "slack_chat_proposal_create"
	ActionChatProposalDismiss = "slack_chat_proposal_dismiss"
	// Start-run card (PRD #191 M5): Start files no forge write of its own — it starts
	// an agent run on an EXISTING issue, gated exactly as the web board button. Dismiss
	// just clears the card (a run request has no server-side record to drop).
	ActionChatRunStart   = "slack_chat_run_start"
	ActionChatRunDismiss = "slack_chat_run_dismiss"
	// Chat lifecycle buttons on the status message (PRD #191 M6): End cancels a live
	// chat; Continue mints a new chat resuming the ended one. Value = the run id.
	ActionChatEnd      = "slack_chat_end"
	ActionChatContinue = "slack_chat_continue"
	// Cancel-run card (PRD #322): a danger Cancel button that stops a live issue run via
	// SubmitInput(cancel), gated by a confirm dialog + the human press. Value = the run id.
	ActionChatRunCancel        = "slack_chat_run_cancel"
	ActionChatRunCancelDismiss = "slack_chat_run_cancel_dismiss"
	// Steer-run card (PRD #322 M4): a primary Steer button that ARMS a one-shot pending
	// steer for this chat thread; the presser's next in-thread reply is submitted as a
	// follow_up to the target issue run. Gated by a confirm dialog + the human press.
	// Value = the encoded {run_id, root_ts} (the thread root is the pending's key).
	ActionChatRunSteer        = "slack_chat_run_steer"
	ActionChatRunSteerDismiss = "slack_chat_run_steer_dismiss"
)

// isChatAction reports whether an action id is a chat-card action ChatActions owns.
func isChatAction(actionID string) bool {
	return strings.HasPrefix(actionID, "slack_chat_")
}

// CreatedIssue is the forge issue a confirmed proposal created — the subset the card
// renders. Local to slacksvc so the ChatActionSubmitter seam carries no workersvc type.
type CreatedIssue struct {
	IID    int64
	WebURL string
	Title  string
}

// Chat-action sentinels (PRD #191 M4). The adapter in main translates the workersvc
// proposal sentinels into these, so ChatActions can distinguish already-handled (edit
// the card) from not-yours (ephemeral) from a forge failure (retry), without importing
// workersvc.
var (
	ErrChatProposalGone    = errors.New("slack: proposal not found or not yours")
	ErrChatProposalHandled = errors.New("slack: proposal already resolved")
	ErrChatProposalForge   = errors.New("slack: forge rejected the issue")
	// ErrChatProposalRepoNeverEnabled: the proposal's repo has never been enabled (PRD 4173
	// D13), so nothing is filed until the user enables it.
	ErrChatProposalRepoNeverEnabled = errors.New("slack: the proposal's repo has never been enabled")
	// ErrChatProposalLinkedRepo: the proposal's repo is linked to an issue tracker, where
	// uzi does not file issues yet (PRD 4173 M4); retrying cannot succeed.
	ErrChatProposalLinkedRepo = errors.New("slack: issues cannot be filed on a repo linked to an issue tracker")
	// Lifecycle sentinels (PRD #191 M6).
	ErrChatGone        = errors.New("slack: chat not found or not yours")
	ErrChatNotEndedYet = errors.New("slack: chat is still active")
)

// ChatActionStore is the store slice ChatActions reads/writes: the confirmed-user
// resolve, and (for Continue) the anchor insert for the resumed run. *store.Queries
// satisfies it.
type ChatActionStore interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
	InsertSlackChatAnchor(ctx context.Context, arg store.InsertSlackChatAnchorParams) (store.SlackRunMessage, error)
}

// ChatActionSubmitter is the run service slice the chat cards drive (PRD #191 M4): the
// lifted composite proposal ops, ownership-scoped by userID. The adapter in main
// satisfies it over *workersvc.Service, keeping slacksvc free of a workersvc import.
type ChatActionSubmitter interface {
	// ConfirmProposalForUser files the proposed issue on the forge via the user's own
	// connection (claim-first, so a double-click files exactly one). Translated errors:
	// ErrChatProposalHandled, ErrChatProposalGone, ErrChatProposalForge.
	ConfirmProposalForUser(ctx context.Context, userID, runID, propID uuid.UUID) (CreatedIssue, error)
	// DismissProposalForUser marks a pending proposal dismissed (never touches the forge).
	DismissProposalForUser(ctx context.Context, userID, runID, propID uuid.UUID) error
	// StartRunFromCard starts an agent run on an existing issue from the start-run card
	// (PRD #191 M5), gated exactly as the web start button. It returns the created run's
	// id on success; on refusal the error's message is USER-SAFE (the adapter builds it
	// from the gate sentinels and logs the raw cause), so ChatActions can surface it.
	StartRunFromCard(ctx context.Context, userID uuid.UUID, repoPath string, issueIID int64) (uuid.UUID, error)
	// CancelRunFromCard cancels a live run from a Slack card: the chat cancel card (PRD #322,
	// here) and the live run card's Cancel run button (PRD #4846, CardActions). run_id is
	// untrusted → re-resolved server-side. The chat cancel card passes reason "" and a nil
	// fence (today's owner-only SubmitInput(cancel), unchanged) and ignores stopping; the run
	// card passes its stop reason and a fence. On refusal it returns an error whose MESSAGE is
	// user-safe (built from the run sentinels in main, mirroring StartRunFromCard), so the
	// handlers can surface it.
	CancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, fence *CardFence) (stopping bool, err error)
	// EndChat ends a live chat (PRD #191 M6). Translated: ErrChatEnded (already
	// terminal), ErrChatGone (not yours / gone).
	EndChat(ctx context.Context, userID, runID uuid.UUID) error
	// ContinueChat mints a new chat resuming a terminal one, returning the new run's id.
	// Translated: ErrChatNotEndedYet (still active), ErrChatGone.
	ContinueChat(ctx context.Context, userID, runID uuid.UUID) (uuid.UUID, error)
	// LiveChatForUser reports the user's newest non-terminal chat, if any — Continue
	// refuses when one exists (Decision 3, and it makes a double-press idempotent since
	// the first press's resumed run is live by the time the second is processed).
	LiveChatForUser(ctx context.Context, userID uuid.UUID) (store.Run, bool, error)
	// MaintenanceNotice returns the "queued by maintenance mode" notice (PRD #3454) while the
	// instance intake pause is active, else "". Read after a run is created.
	MaintenanceNotice(ctx context.Context) string
}

// ChatActions handles the chat cards' Block Kit buttons (PRD #191 M4): Create files
// the proposed issue, Dismiss drops it. Like the Gatekeeper it is an InboundHandler in
// the InboundMux and best-effort on the Slack side, but the forge write rides
// workersvc's ownership-checked, claim-first ConfirmProposalForUser — a forged value
// can only ever act on a proposal the confirmed presser owns, and a double-click files
// one issue.
type ChatActions struct {
	store   ChatActionStore
	svc     ChatActionSubmitter
	poster  Poster
	baseURL func(context.Context) (string, error)
	logger  *slog.Logger
	// chatAllow draws the Continue button from the SAME shared per-user chat spend
	// budget the opener/web-create use (PRD #191 M6): Continue mints a run and spends
	// the owner's token, so it must not bypass the guard. Nil (tests) is open.
	chatAllow func(userID uuid.UUID) bool
	// steer is the shared pending-steer registry (PRD #322 M4): pressing Steer arms a
	// one-shot pending here, keyed by the chat thread root, that the Replier consumes on
	// the next in-thread reply. Nil (tests, or a deployment that never wires it) means
	// steering is unavailable — steerRun then posts an ephemeral rather than arming a
	// pending the Replier will never see.
	steer *SteerPendings
}

// NewChatActions builds a ChatActions. poster is the shared bot-token Slack surface;
// baseURL supplies the public base URL for the "view run" deep link.
func NewChatActions(s ChatActionStore, svc ChatActionSubmitter, poster Poster, baseURL func(context.Context) (string, error), logger *slog.Logger) *ChatActions {
	if logger == nil {
		logger = slog.Default()
	}
	return &ChatActions{store: s, svc: svc, poster: poster, baseURL: baseURL, logger: logger}
}

// SetChatSpendGuard wires the per-user chat spend guard for the Continue button (PRD
// #191 M6). Pass the SAME closure the opener uses so Slack opens and continues share
// one budget.
func (c *ChatActions) SetChatSpendGuard(allow func(userID uuid.UUID) bool) { c.chatAllow = allow }

// SetSteerPending wires the shared pending-steer registry for the Steer button (PRD
// #322 M4). Pass the SAME *SteerPendings the Replier consumes, so a press here arms a
// pending the reply path takes.
func (c *ChatActions) SetSteerPending(s *SteerPendings) { c.steer = s }

// HandleBlockAction routes a chat-card press. The actor is the Slack-authenticated
// envelope user ONLY; the value blob carries (run, proposal) and is authorized through
// the ownership-scoped service, so a forged value acts on nothing the presser doesn't
// own. Non-chat actions (the linker's, the gate's) are ignored.
func (c *ChatActions) HandleBlockAction(ctx context.Context, a BlockAction) {
	if !isChatAction(a.ActionID) {
		return
	}
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return
	}
	// Only the chat-card actions ChatActions owns proceed; an unknown slack_chat_* id
	// returns before the confirmed-user DB lookup.
	switch a.ActionID {
	case ActionChatProposalCreate, ActionChatProposalDismiss, ActionChatRunStart, ActionChatRunDismiss,
		ActionChatEnd, ActionChatContinue, ActionChatRunCancel, ActionChatRunCancelDismiss,
		ActionChatRunSteer, ActionChatRunSteerDismiss:
	default:
		return
	}

	user, err := c.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		c.ephemeral(ctx, a, "This Slack account isn't linked to uzi — open uzi → Settings → Notifications to link it.")
		return
	}
	if err != nil {
		c.logf("resolve confirmed user", err)
		return
	}

	switch a.ActionID {
	case ActionChatProposalCreate, ActionChatProposalDismiss:
		runID, propID, ok := decodeChatValue(a.Value)
		if !ok {
			c.logf("parse proposal action value", errors.New("malformed value"))
			return
		}
		if a.ActionID == ActionChatProposalCreate {
			c.createProposal(ctx, a, user.ID, runID, propID)
		} else {
			c.dismissProposal(ctx, a, user.ID, runID, propID)
		}
	case ActionChatRunStart, ActionChatRunDismiss:
		repoPath, issueIID, ok := decodeRunReqValue(a.Value)
		if !ok {
			c.logf("parse run-request action value", errors.New("malformed value"))
			return
		}
		if a.ActionID == ActionChatRunStart {
			c.startRun(ctx, a, user.ID, repoPath, issueIID)
		} else {
			c.editCard(ctx, a, "Dismissed — no run was started.", "")
		}
	case ActionChatEnd, ActionChatContinue:
		runID, err := uuid.Parse(strings.TrimSpace(a.Value))
		if err != nil {
			c.logf("parse lifecycle action value", err)
			return
		}
		if a.ActionID == ActionChatEnd {
			c.endChat(ctx, a, user.ID, runID)
		} else {
			c.continueChat(ctx, a, user.ID, runID)
		}
	case ActionChatRunCancel, ActionChatRunCancelDismiss:
		runID, err := uuid.Parse(strings.TrimSpace(a.Value))
		if err != nil {
			c.logf("parse cancel action value", err)
			return
		}
		if a.ActionID == ActionChatRunCancel {
			c.cancelRun(ctx, a, user.ID, runID)
		} else {
			c.editCardLinked(ctx, a, "Dismissed — the run was not cancelled.", "", "")
		}
	case ActionChatRunSteer, ActionChatRunSteerDismiss:
		runID, rootTS, ok := decodeSteerReqValue(a.Value)
		if !ok {
			c.logf("parse steer action value", errors.New("malformed value"))
			return
		}
		if a.ActionID == ActionChatRunSteer {
			c.steerRun(ctx, a, user.ID, runID, rootTS)
		} else {
			c.editCardLinked(ctx, a, "Dismissed — the run was not steered.", "", "")
		}
	}
}

// endChat ends a live chat (PRD #191 M6). On success the run goes terminal and the
// notifier's terminal transition (M2b) edits the status to the Continue form, so this
// only needs to acknowledge; a stale click (already ended) or a foreign chat is an
// ephemeral.
func (c *ChatActions) endChat(ctx context.Context, a BlockAction, userID, runID uuid.UUID) {
	err := c.svc.EndChat(ctx, userID, runID)
	switch {
	case err == nil:
		// Do NOT edit the status message here: the terminal transition (M2b) owns
		// status_ts and swaps in the Continue button. Editing it from this goroutine too
		// would race that edit and could strip the Continue button. An ephemeral confirms
		// the click without touching the shared message.
		c.ephemeral(ctx, a, "Ending this conversation…")
	case errors.Is(err, ErrChatEnded):
		c.ephemeral(ctx, a, "This conversation has already ended.")
	case errors.Is(err, ErrChatGone):
		c.ephemeral(ctx, a, "That conversation isn't yours, or it no longer exists.")
	default:
		c.logf("end chat", err)
		c.ephemeral(ctx, a, "Couldn't end that conversation — try again, or end it in uzi.")
	}
}

// continueChat mints a fresh chat resuming a terminal one and anchors it on a NEW
// status message in the DM (a new conversation = a new thread).
//
// Exactly one run per press (PRD #191 M6 Verified): a live-chat refusal makes a
// double-press idempotent. Slack socket interactions are processed serially by one
// goroutine, so the first press's ContinueChat INSERT has committed a live resumed run
// before the second press is handled; the second then finds a live chat and refuses,
// minting nothing. That same Decision-3 refusal (one live chat at a time) bounds the
// spend a Continue chain can reach, and the spend guard meters the rate — Continue
// mints a run and spends the owner's token, so it draws from the same budget as opens.
func (c *ChatActions) continueChat(ctx context.Context, a BlockAction, userID, runID uuid.UUID) {
	if _, ok, err := c.svc.LiveChatForUser(ctx, userID); err != nil {
		c.logf("continue: check live chat", err)
		return
	} else if ok {
		c.ephemeral(ctx, a, "You already have a live chat in this DM — reply in it (or end it) before continuing another.")
		return
	}
	if c.chatAllow != nil && !c.chatAllow(userID) {
		c.ephemeral(ctx, a, "You're starting chats faster than the limit allows — give it a moment. (This budget is shared with the web Chat page.)")
		return
	}

	newRunID, err := c.svc.ContinueChat(ctx, userID, runID)
	switch {
	case err == nil:
		// Post the new conversation's status message (top-level → a new thread) and
		// anchor the resumed run on it (root_ts == status_ts, both this bot message).
		// PRD #3454: the resumed chat is a new run, so maintenance mode holds it queued.
		notice := c.svc.MaintenanceNotice(ctx)
		statusText := "💬 Continuing the conversation — reply in THIS thread to keep going."
		if notice != "" {
			statusText += "\nℹ️ " + notice
		}
		statusTS, perr := c.poster.PostBlocks(ctx, a.ChannelID, "", "uzi chat",
			chatLiveStatusBlocks(newRunID, statusText))
		if perr != nil {
			c.logf("post continued status", perr)
			msg := "Continued — find the new conversation in uzi."
			if notice != "" {
				// Ephemerals are plain mrkdwn text (the status blocks escape on their own).
				msg += " " + EscapeMrkdwn(notice)
			}
			c.ephemeral(ctx, a, msg)
			return
		}
		if _, aerr := c.store.InsertSlackChatAnchor(ctx, store.InsertSlackChatAnchorParams{
			RunID: newRunID, ChannelID: a.ChannelID, RootTs: statusTS, StatusTs: pgconv.Text(statusTS),
		}); aerr != nil {
			c.logf("anchor continued chat", aerr)
		}
		c.editCardLinked(ctx, a, "↩️ Continued in a new thread below.", "", "")
	case errors.Is(err, ErrChatNotEndedYet):
		c.ephemeral(ctx, a, "This conversation is still active — end it first, then Continue.")
	case errors.Is(err, ErrChatGone):
		c.ephemeral(ctx, a, "That conversation isn't yours, or it no longer exists.")
	default:
		c.logf("continue chat", err)
		c.ephemeral(ctx, a, "Couldn't continue that conversation — try again, or use the Chat page in uzi.")
	}
}

// startRun starts an agent run on the card's issue and edits the card to the outcome.
// The run is gated exactly as the web board button (StartRunForUser); a refusal (no
// PRD label, active run, unknown repo/issue) is surfaced with a user-safe reason and
// the card is left so the presser can fix the issue and try again.
func (c *ChatActions) startRun(ctx context.Context, a BlockAction, userID uuid.UUID, repoPath string, issueIID int64) {
	runID, err := c.svc.StartRunFromCard(ctx, userID, repoPath, issueIID)
	if err != nil {
		// The adapter built a user-safe message (and logged any internal cause).
		c.ephemeral(ctx, a, err.Error())
		return
	}
	base, _ := c.baseURL(ctx)
	started := "▶️ Run started."
	if notice := c.svc.MaintenanceNotice(ctx); notice != "" { // PRD #3454
		started += "\nℹ️ " + notice
	}
	c.editCardLinked(ctx, a, started, runURL(base, runID), "View the run")
}

// cancelRun cancels the card's target run via the owner-only SubmitInput(cancel) (no reason,
// no fence: a nil fence is today's unfenced path) and edits the card to the outcome. A
// refusal (foreign/terminal run) is surfaced with a user-safe reason from the adapter. The
// run_id is untrusted — SubmitInput re-resolves ownership + terminality, so a forged value
// cancels nothing the presser can't cancel.
func (c *ChatActions) cancelRun(ctx context.Context, a BlockAction, userID, runID uuid.UUID) {
	if _, err := c.svc.CancelRunFromCard(ctx, userID, runID, "", nil); err != nil {
		c.ephemeral(ctx, a, err.Error())
		return
	}
	base, _ := c.baseURL(ctx)
	c.editCardLinked(ctx, a, "🛑 Run cancelled.", runURL(base, runID), "View the run")
}

// steerRun arms a one-shot pending steer for this chat thread and edits the card to
// prompt the presser for their steering instruction. The write itself does not happen
// here: the presser's NEXT in-thread reply is what the Replier submits as a follow_up
// to the target run (via the ownership-scoped SubmitInput), so the run_id is re-resolved
// server-side and an injected "steer run X" can at most produce this card. rootTS is the
// chat thread root the reply will carry as thread_ts — the pending's key. When the
// registry is unwired (nil) steering is unavailable, so post an ephemeral and arm
// nothing, mirroring the nil chatAllow guard style.
func (c *ChatActions) steerRun(ctx context.Context, a BlockAction, userID, runID uuid.UUID, rootTS string) {
	if c.steer == nil {
		c.ephemeral(ctx, a, "Steering isn't available right now.")
		return
	}
	c.steer.Arm(a.ChannelID, rootTS, runID, userID)
	c.editCardLinked(ctx, a, "✍️ Reply in this thread with your steering instruction — your next reply is sent to the run.", "", "")
}

// createProposal files the proposed issue and edits the card to its outcome. A
// double-click reaches the forge once (claim-first): the winner shows the created
// issue, the loser gets the "already handled" edit. A non-owner's press files nothing
// (ErrChatProposalGone) and gets an ephemeral. A forge failure reverts the proposal to
// pending (in the service) so the presser can retry.
func (c *ChatActions) createProposal(ctx context.Context, a BlockAction, userID, runID, propID uuid.UUID) {
	issue, err := c.svc.ConfirmProposalForUser(ctx, userID, runID, propID)
	switch {
	case err == nil:
		c.editCard(ctx, a, fmt.Sprintf("✅ Filed issue #%d: %s", issue.IID, issue.Title), issue.WebURL)
	case errors.Is(err, ErrChatProposalHandled):
		c.editCard(ctx, a, "This proposal was already handled.", "")
	case errors.Is(err, ErrChatProposalGone):
		c.ephemeral(ctx, a, "That proposal isn't yours, or it no longer exists.")
	case errors.Is(err, ErrChatProposalRepoNeverEnabled):
		c.ephemeral(ctx, a, "That repo has never been enabled in uzi, so no issue was filed. Enable the repo first, then press Create again.")
	case errors.Is(err, ErrChatProposalLinkedRepo):
		c.ephemeral(ctx, a, "Issues can't be filed on a repo linked to an issue tracker yet; the proposal stays pending.")
	case errors.Is(err, ErrChatProposalForge):
		c.ephemeral(ctx, a, "Couldn't file the issue on the forge — the proposal is back to pending, so press Create again or open it in uzi.")
	default:
		c.logf("confirm proposal", err)
		c.ephemeral(ctx, a, "Couldn't file the issue right now — try again, or open it in uzi.")
	}
}

// dismissProposal drops a pending proposal and edits the card. Never touches the forge.
func (c *ChatActions) dismissProposal(ctx context.Context, a BlockAction, userID, runID, propID uuid.UUID) {
	err := c.svc.DismissProposalForUser(ctx, userID, runID, propID)
	switch {
	case err == nil:
		c.editCard(ctx, a, "🗑️ Proposal dismissed.", "")
	case errors.Is(err, ErrChatProposalHandled):
		c.editCard(ctx, a, "This proposal was already handled.", "")
	case errors.Is(err, ErrChatProposalGone):
		c.ephemeral(ctx, a, "That proposal isn't yours, or it no longer exists.")
	default:
		c.logf("dismiss proposal", err)
		c.ephemeral(ctx, a, "Couldn't dismiss that proposal — try again.")
	}
}

// editCard replaces the card's blocks with a button-free resolved state, so the
// buttons are gone (a second press hits nothing) and the outcome is visible. url +
// linkLabel add an optional trusted deep link (the created issue, or the started run).
func (c *ChatActions) editCard(ctx context.Context, a BlockAction, text, url string) {
	c.editCardLinked(ctx, a, text, url, "View the issue")
}

func (c *ChatActions) editCardLinked(ctx context.Context, a BlockAction, text, url, linkLabel string) {
	if a.ChannelID == "" || a.MessageTS == "" {
		return
	}
	// A FIXED fallback (the notification text) — never the untrusted title, which Slack
	// would process for mentions/links in the fallback field even though the card blocks
	// are inert. The visible outcome is in chatResolvedBlocks (scrubbed + escaped).
	if err := c.poster.UpdateBlocks(ctx, a.ChannelID, a.MessageTS, "Chat card updated", chatResolvedBlocks(text, url, linkLabel)); err != nil {
		c.logf("edit chat card", err)
	}
}

func (c *ChatActions) ephemeral(ctx context.Context, a BlockAction, text string) {
	if a.ChannelID == "" || a.SlackUserID == "" {
		return
	}
	if err := c.poster.PostEphemeral(ctx, a.ChannelID, a.SlackUserID, ScrubSecrets(text)); err != nil {
		c.logf("post ephemeral", err)
	}
}

func (c *ChatActions) logf(what string, err error) {
	c.logger.Warn("slack chat actions: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

var _ InboundHandler = (*ChatActions)(nil)

// -------------------------------------------------------------------------
// value encoding + card blocks
// -------------------------------------------------------------------------

// encodeChatValue packs (run, proposal) into a button value. uuids never contain a
// colon, so it is an unambiguous delimiter. The value is untrusted on the way back —
// every field is re-validated against the ownership-scoped service — so this is a
// convenience encoding, not a trust boundary.
func encodeChatValue(runID, propID uuid.UUID) string {
	return runID.String() + ":" + propID.String()
}

// decodeChatValue parses a (run, proposal) button value, reporting false for anything
// malformed.
func decodeChatValue(v string) (runID, propID uuid.UUID, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(v), ":", 2)
	if len(parts) != 2 {
		return uuid.Nil, uuid.Nil, false
	}
	r, err1 := uuid.Parse(parts[0])
	p, err2 := uuid.Parse(parts[1])
	if err1 != nil || err2 != nil {
		return uuid.Nil, uuid.Nil, false
	}
	return r, p, true
}

// proposalCardMaxLabels bounds the label chips shown on a card.
const proposalCardMaxLabels = 12

// proposalCardBlocks builds the issue-proposal card (PRD #191 M4): repo + title +
// description + labels, with Create (confirm-gated) and Dismiss buttons. Every
// model-authored field (title, description) is scrubbed and mrkdwn-escaped so an
// injected `<@mention>`, `<https://evil|link>` or credential is inert; the repo path
// and labels are escaped too.
func proposalCardBlocks(runID, propID uuid.UUID, title, description string, labels []string, repoPath string) []slack.Block {
	var b strings.Builder
	b.WriteString("*📝 Issue proposal*")
	if rp := cardField(repoPath); rp != "" {
		b.WriteString(" for `" + rp + "`")
	}
	if t := cardField(title); t != "" {
		b.WriteString("\n*" + t + "*")
	}
	if d := renderChatBody(description); d != "" {
		b.WriteString("\n" + d)
	}
	if line := proposalLabelsLine(labels); line != "" {
		b.WriteString("\n" + line)
	}
	// Bound the WHOLE assembled section, not just the description: title + repo + labels
	// ride the same 3000-char section text object, and Slack rejects the entire blocks
	// payload if it overflows (the card would then silently never post).
	section := slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, truncateForSlackSection(b.String()), false, false), nil, nil)

	val := encodeChatValue(runID, propID)
	create := slack.NewButtonBlockElement(ActionChatProposalCreate, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Create issue", false, false))
	create.Style = slack.StylePrimary
	create.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "File this issue?", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "This creates a real issue on the forge using your own connection.", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Create", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
	)
	dismiss := slack.NewButtonBlockElement(ActionChatProposalDismiss, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Dismiss", false, false))
	dismiss.Style = slack.StyleDanger

	return []slack.Block{section, slack.NewActionBlock("slack_chat_proposal", create, dismiss)}
}

// cardField renders one model-authored single-line card field (title, repo path,
// label) inert AND secret-scrubbed — the same last-line-of-defense scrub the
// description gets, so a credential-shaped string in a title can't leave the box.
func cardField(s string) string {
	return EscapeMrkdwn(ScrubSecrets(strings.TrimSpace(s)))
}

// proposalLabelsLine renders proposal labels as scrubbed+escaped `code` chips, capped.
func proposalLabelsLine(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	shown, extra := labels, 0
	if len(shown) > proposalCardMaxLabels {
		extra = len(shown) - proposalCardMaxLabels
		shown = shown[:proposalCardMaxLabels]
	}
	chips := make([]string, len(shown))
	for i, l := range shown {
		chips[i] = "`" + cardField(l) + "`"
	}
	line := "Labels: " + strings.Join(chips, " ")
	if extra > 0 {
		line += fmt.Sprintf(" +%d more", extra)
	}
	return line
}

// chatResolvedBlocks renders a resolved card: one button-free section (so a second
// press finds nothing) plus an optional trusted deep link (the created issue, or the
// started run). text is a fixed template with an untrusted title interpolated, so it is
// scrubbed as well as escaped.
func chatResolvedBlocks(text, url, linkLabel string) []slack.Block {
	blocks := []slack.Block{slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, EscapeMrkdwn(ScrubSecrets(text)), false, false), nil, nil)}
	if u := strings.TrimSpace(url); u != "" {
		blocks = append(blocks, slack.NewContextBlock("slack_chat_resolved_link",
			slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("<%s|%s>", u, linkLabel), false, false)))
	}
	return blocks
}

// -------------------------------------------------------------------------
// chat status message blocks (PRD #191 M6)
// -------------------------------------------------------------------------

// chatLiveStatusBlocks is the status message for a LIVE chat: the current status line
// plus an "End chat" button. Posted by the opener and by Continue; edited to the ended
// form on a terminal transition (M2b). text is a fixed template — escaped as defense.
func chatLiveStatusBlocks(runID uuid.UUID, text string) []slack.Block {
	end := slack.NewButtonBlockElement(ActionChatEnd, runID.String(),
		slack.NewTextBlockObject(slack.PlainTextType, "End chat", false, false))
	end.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "End this conversation?", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "The chat stops here. You can Continue it later to pick up where it left off.", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "End chat", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
	)
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, EscapeMrkdwn(text), false, false), nil, nil),
		slack.NewActionBlock("slack_chat_status", end),
	}
}

// chatEndedStatusBlocks is the status message for a TERMINAL chat: the terminal line
// plus a "Continue" button that mints a fresh chat resuming this one.
func chatEndedStatusBlocks(runID uuid.UUID, text string) []slack.Block {
	cont := slack.NewButtonBlockElement(ActionChatContinue, runID.String(),
		slack.NewTextBlockObject(slack.PlainTextType, "Continue", false, false))
	cont.Style = slack.StylePrimary
	return []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, EscapeMrkdwn(text), false, false), nil, nil),
		slack.NewActionBlock("slack_chat_status", cont),
	}
}

// runReqValue is the start-run card's button value: the human repo path + issue iid.
// JSON (not the proposal card's uuid:uuid) because repo_path contains slashes. Like
// every card value it is untrusted on the way back — StartRunFromCard re-resolves the
// path against the presser's OWN repos and re-reads the issue, so a forged value starts
// nothing the presser can't already start.
type runReqValue struct {
	RepoPath string `json:"rp"`
	IssueIID int64  `json:"iid"`
}

func encodeRunReqValue(repoPath string, issueIID int64) string {
	b, _ := json.Marshal(runReqValue{RepoPath: repoPath, IssueIID: issueIID})
	return string(b)
}

func decodeRunReqValue(v string) (repoPath string, issueIID int64, ok bool) {
	var x runReqValue
	if err := json.Unmarshal([]byte(v), &x); err != nil {
		return "", 0, false
	}
	if strings.TrimSpace(x.RepoPath) == "" || x.IssueIID <= 0 {
		return "", 0, false
	}
	return x.RepoPath, x.IssueIID, true
}

// runRequestCardBlocks builds the start-run card (PRD #191 M5): repo + issue iid +
// an agent-supplied title/note, with a confirm-gated Start button and a Dismiss. The
// note is model-authored (untrusted) → scrubbed + escaped + inert; the repo path is
// escaped. Starting a run is human-confirmed (Decision 11): a repo that says "start a
// run on #42" must not cause one.
func runRequestCardBlocks(repoPath string, issueIID int64, note string) []slack.Block {
	var b strings.Builder
	fmt.Fprintf(&b, "*▶️ Start a run?* on issue *#%d*", issueIID)
	if rp := cardField(repoPath); rp != "" {
		b.WriteString(" in `" + rp + "`")
	}
	if n := renderChatBody(note); n != "" {
		b.WriteString("\n" + n)
	}
	section := slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, truncateForSlackSection(b.String()), false, false), nil, nil)

	val := encodeRunReqValue(repoPath, issueIID)
	start := slack.NewButtonBlockElement(ActionChatRunStart, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Start run", false, false))
	start.Style = slack.StylePrimary
	start.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "Start a run on this issue?", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "A worker will pick up the issue and start working it. The issue must be a runnable (PRD) task.", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Start run", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
	)
	dismiss := slack.NewButtonBlockElement(ActionChatRunDismiss, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Dismiss", false, false))

	return []slack.Block{section, slack.NewActionBlock("slack_chat_run", start, dismiss)}
}

// cancelRequestCardBlocks builds the cancel-run card (PRD #322): a danger Cancel button
// (confirm-gated) + Dismiss. Cancelling a run is human-confirmed exactly like Start: a
// run's activity feed that says "cancel run X" must at most produce a card. The run id
// is untrusted → scrubbed + escaped + inert.
func cancelRequestCardBlocks(runID uuid.UUID) []slack.Block {
	section := slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType,
			truncateForSlackSection("*🛑 Cancel this run?*\nRun `"+cardField(runID.String())+"` will be stopped."), false, false), nil, nil)
	val := runID.String()
	cancel := slack.NewButtonBlockElement(ActionChatRunCancel, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel run", false, false))
	cancel.Style = slack.StyleDanger
	cancel.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel this run?", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "The run will stop as soon as the worker sees the cancel. This can't be undone.", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel run", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Keep running", false, false),
	)
	dismiss := slack.NewButtonBlockElement(ActionChatRunCancelDismiss, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Dismiss", false, false))
	return []slack.Block{section, slack.NewActionBlock("slack_chat_run_cancel", cancel, dismiss)}
}

// steerReqValue is the steer-run card's button value (PRD #322 M4): the untrusted target
// run id plus the chat thread ROOT ts. JSON (not the bare run id the cancel card uses)
// because the reply-side pending is keyed by the thread root — which BlockAction does
// NOT carry (it exposes only the card's own message ts) — so the builder, which has
// convo.rootTS, encodes it here. Untrusted on the way back: SubmitInput re-resolves the
// run id server-side, and root_ts only names which thread the pending is armed for.
type steerReqValue struct {
	RunID  string `json:"rid"`
	RootTS string `json:"rt"`
}

func encodeSteerReqValue(runID uuid.UUID, rootTS string) string {
	b, _ := json.Marshal(steerReqValue{RunID: runID.String(), RootTS: rootTS})
	return string(b)
}

func decodeSteerReqValue(v string) (runID uuid.UUID, rootTS string, ok bool) {
	var x steerReqValue
	if err := json.Unmarshal([]byte(v), &x); err != nil {
		return uuid.Nil, "", false
	}
	rid, err := uuid.Parse(strings.TrimSpace(x.RunID))
	if err != nil || strings.TrimSpace(x.RootTS) == "" {
		return uuid.Nil, "", false
	}
	return rid, x.RootTS, true
}

// steerRequestCardBlocks builds the steer-run card (PRD #322 M4): the target run id, the
// agent's PROPOSED steering instruction, a primary Steer button (confirm-gated) and a
// Dismiss. Steering a run is human-confirmed exactly like Start/Cancel: a run's activity
// feed that says "tell run X to …" must at most produce this card, never a follow_up.
// The proposed message is model-authored (untrusted) → scrubbed + escaped + inert; the
// run id is escaped. The pressed Steer only ARMS a pending — the instruction actually
// sent is the presser's own next reply, not this proposed text.
func steerRequestCardBlocks(runID uuid.UUID, rootTS string, proposedMessage string) []slack.Block {
	var b strings.Builder
	b.WriteString("*✍️ Steer this run?*")
	if rid := cardField(runID.String()); rid != "" {
		b.WriteString("\nRun `" + rid + "`")
	}
	if m := renderChatBody(proposedMessage); m != "" {
		b.WriteString("\n" + m)
	}
	section := slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, truncateForSlackSection(b.String()), false, false), nil, nil)

	val := encodeSteerReqValue(runID, rootTS)
	steer := slack.NewButtonBlockElement(ActionChatRunSteer, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Steer", false, false))
	steer.Style = slack.StylePrimary
	steer.Confirm = slack.NewConfirmationBlockObject(
		slack.NewTextBlockObject(slack.PlainTextType, "Steer this run?", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Your next reply in this thread is sent to the run as a follow-up instruction.", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Steer", false, false),
		slack.NewTextBlockObject(slack.PlainTextType, "Cancel", false, false),
	)
	dismiss := slack.NewButtonBlockElement(ActionChatRunSteerDismiss, val,
		slack.NewTextBlockObject(slack.PlainTextType, "Dismiss", false, false))
	return []slack.Block{section, slack.NewActionBlock("slack_chat_run_steer", steer, dismiss)}
}
