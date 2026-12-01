package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The live run card's owner controls (PRD #4846). The card (card_blocks.go) carries a Cancel run
// button on every non-terminal card and an Extend button while the run is near its time limit
// (card_controls.go); CardActions handles their presses. A press is the Slack-authenticated
// envelope user acting on the run's card in that user's DM: the actor is re-resolved to their
// confirmed uzi user, the DM is re-verified, and the write rides the run service's locked card
// transaction (workersvc.CancelFromCard, workersvc.ExtendFromCard), which re-checks ownership, the
// anchor and the presser's link under row locks. CardActions never reads the run or the anchor
// itself and never edits the card: the refreshes it asks for are the decision-priority mark the
// service requests after COMMIT, one plain mark for a commit whose outcome is unknown, and one
// forced redraw after an Extend the run's own state refused as stale (see HandleBlockAction).

// Card action ids. A fifth disjoint namespace beside slack_link_*, slack_gate_*, slack_chat_* and
// slack_q_*: the InboundMux fans every action to every handler and exactly one acts.
const (
	ActionCardCancel = "slack_card_cancel"
	ActionCardExtend = "slack_card_extend"
)

// isCardAction reports whether an action id is one of the live run card's buttons.
func isCardAction(actionID string) bool {
	return actionID == ActionCardCancel || actionID == ActionCardExtend
}

// cardCancelReason is the stop reason a cancel from the card records.
const cardCancelReason = "cancelled from Slack"

// User-facing outcomes of a card press. The em dash is U+2014, as in the chat cancel card's lines.
const (
	cardBadValueText   = "That button can't be used. Open the run in uzi."
	cardNotYoursText   = "That run isn't yours, or it no longer exists."
	cardRetryText      = "Couldn't cancel that run right now — try again, or cancel it in uzi."
	cardNotLiveText    = "This card is no longer live. Use the newest run card in your uzi DM."
	cardUnverifiedText = "Couldn't check this card right now — try again in a moment."
	cardCancelSentText = "Cancel sent; the run stops when its worker sees it."
)

// CardExtendRetryText is what an Extend press that failed for any reason the run service does not
// name says; the adapter in main uses it for those errors too.
const CardExtendRetryText = "Couldn't extend that run right now — try again, or extend it in uzi."

// maxCardValueBytes bounds a card button's value: a longer one is refused before it is decoded.
const maxCardValueBytes = 200

// cardCancelValue is the Cancel button's value. It is untrusted on the way back (the run is
// re-resolved owner-scoped by the service), so it carries only the run id.
type cardCancelValue struct {
	RunID string `json:"run_id"`
}

// encodeCardCancelValue is the one canonical encoding of the Cancel button's value.
func encodeCardCancelValue(runID uuid.UUID) string {
	b, _ := json.Marshal(cardCancelValue{RunID: runID.String()})
	return string(b)
}

// decodeCardCancelValue strictly decodes a Cancel button value: at most maxCardValueBytes, one JSON
// object, no unknown fields, no trailing data, and the raw value must equal its own canonical
// re-encoding, which refuses a duplicate key, a key-case variant, an upper-case or otherwise
// non-canonical uuid and any whitespace. ok is false for anything else.
func decodeCardCancelValue(v string) (runID uuid.UUID, ok bool) {
	if v == "" || len(v) > maxCardValueBytes {
		return uuid.Nil, false
	}
	dec := json.NewDecoder(strings.NewReader(v))
	dec.DisallowUnknownFields()
	var x cardCancelValue
	if err := dec.Decode(&x); err != nil {
		return uuid.Nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(x.RunID)
	if err != nil || encodeCardCancelValue(id) != v {
		return uuid.Nil, false
	}
	return id, true
}

// CardFence is the card a press was made on and the Slack member who pressed it: slacksvc's own
// shape of the run service's anchor fence, so this package carries no workersvc type. main maps it
// to workersvc.CardAnchor.
type CardFence struct {
	// ChannelID and RootTS are the press's container: the channel and the message the button is on.
	ChannelID string
	RootTS    string
	// SlackUserID is the authenticated envelope user.
	SlackUserID string
	// OnCommitted is called by the service once the press's write committed, before its own state
	// fan-out reaches the card. It must not block.
	OnCommitted func()
}

// CardActionStore is the one store read CardActions makes. *store.Queries satisfies it.
type CardActionStore interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
}

// CardRefresh is the card refresh an Extend press's outcome asks for. The run service decides it
// and the adapter in main carries it across the boundary in a CardPressError, because the adapter
// turns every error into user-safe text and the text alone cannot say it.
type CardRefresh int

const (
	// CardRefreshNone: the press changes nothing about what the card should show.
	CardRefreshNone CardRefresh = iota
	// CardRefreshForced: the press was drawn against a state of the run the run no longer has (it
	// was refused after the service's in-transaction ownership and anchor checks), so the card
	// the presser sees is out of date: ask for one forced, paced redraw (RequestRefusalRefresh).
	CardRefreshForced
	// CardRefreshReconcile: the press's commit may or may not have happened; mark the card once at
	// plain decision priority so the next render shows whichever it was.
	CardRefreshReconcile
)

// CardPressError is the error an Extend press's service call returns: the user-safe text to show
// the presser and the refresh to ask for. Anything else the service returns is shown as
// CardExtendRetryText with no refresh. Only the adapter in main builds one, from the run service's
// own errors: CardRefreshForced is asked only for a refusal the service made after its
// in-transaction ownership and anchor checks.
type CardPressError struct {
	Text    string
	Refresh CardRefresh
}

func (e *CardPressError) Error() string { return e.Text }

// CardActionSubmitter is the run service slice the card's controls drive. The adapter in main
// satisfies it over *workersvc.Service; its refusals come back as user-safe messages.
type CardActionSubmitter interface {
	// CancelRunFromCard cancels the run for userID. run_id is untrusted, so the service re-resolves
	// it owner-scoped; a non-nil fence makes the write run under the anchor, the presser's link and
	// the run's locks, and calls fence.OnCommitted after COMMIT. stopping is true when the cancel
	// was handed to the run's live worker (it stops when the worker sees it) and false when it was
	// applied server-side. On refusal the error's MESSAGE is user-safe (the adapter builds it from
	// the service's sentinels and logs the raw cause).
	CancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, fence *CardFence) (stopping bool, err error)
	// ExtendRunFromCard extends the run for userID by the step snap was drawn with, only while the
	// run is still in the state snap names. run_id is untrusted, so the service re-resolves it
	// owner-scoped; fence is never nil: the write runs under the anchor, the presser's link and the
	// run's locks, and the service calls fence.OnCommitted after COMMIT. On refusal the error is a
	// *CardPressError (user-safe text and the refresh to ask for); any other error is treated as an
	// unexpected failure and shown as CardExtendRetryText.
	ExtendRunFromCard(ctx context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, fence *CardFence) error
}

// CardDMVerifier resolves where a run's owner can be reached right now. *DeliveryVerifier
// satisfies it; the fakes of the tests do too.
type CardDMVerifier interface {
	VerifiedDM(ctx context.Context, ownerID uuid.UUID) (channel, slackID string, verdict Verdict)
}

// CardActions handles the live run card's buttons. It is an InboundHandler in the InboundMux and
// acts only on slack_card_cancel and slack_card_extend. It does not draw on the shared flood
// window: the transport does, once per card press, before the press reaches the user's lane (see
// handleBlockActions).
type CardActions struct {
	store    CardActionStore
	svc      CardActionSubmitter
	poster   EphemeralPoster
	verifier CardDMVerifier
	logger   *slog.Logger

	// onDecision is told, without blocking, once a press's write committed (PRD #4845: the card
	// writer refreshes the root at decision priority). Nil = nobody listens.
	onDecision func(runID uuid.UUID)
	// onRefusalRefresh is asked, without blocking, for one forced redraw of a run's card after an
	// Extend press was refused as stale (RequestRefusalRefresh). ownerID is the presser, whom the
	// service has just proved owns the run. Nil = nobody listens.
	onRefusalRefresh func(runID, ownerID uuid.UUID)
}

// NewCardActions builds the handler. poster is the shared bot-token Slack surface.
func NewCardActions(s CardActionStore, svc CardActionSubmitter, poster EphemeralPoster, logger *slog.Logger) *CardActions {
	if logger == nil {
		logger = slog.Default()
	}
	return &CardActions{store: s, svc: svc, poster: poster, logger: logger}
}

// SetDeliveryVerifier shares the process's delivery verifier, so a press is checked against the
// DM the owner can be reached in right now. Call once at startup. Without one, every press fails
// closed (it is refused as unverifiable).
func (c *CardActions) SetDeliveryVerifier(v CardDMVerifier) { c.verifier = v }

// SetOnDecision registers the listener told after a press's write committed. Call once at startup;
// the listener must not block.
func (c *CardActions) SetOnDecision(fn func(runID uuid.UUID)) { c.onDecision = fn }

// SetOnRefusalRefresh registers the listener asked for a forced redraw of a card after an Extend
// press was refused as stale. Call once at startup; the listener must not block.
func (c *CardActions) SetOnRefusalRefresh(fn func(runID, ownerID uuid.UUID)) { c.onRefusalRefresh = fn }

var _ InboundHandler = (*CardActions)(nil)

// HandleBlockAction handles a Cancel run or Extend press. Every other action is ignored.
//
// The steps, in order, and what each refusal says:
//  1. the value must decode strictly (cardBadValueText); an Extend value is decoded by workersvc, and
//     neither the value nor the decoder's error is echoed or logged;
//  2. the envelope user must resolve to a confirmed uzi user (cardNotYoursText);
//  3. that user's verified DM must be the press's channel and the pressing Slack account
//     (cardNotLiveText, or cardUnverifiedText when it cannot be proven);
//  4. the run service writes under its own locks. It decides ownership, the anchor and the presser's
//     link again; its refusals come back as user-safe messages.
//
// Refreshes. A write that committed marks the card once, through the service's fence.OnCommitted
// (decision priority); nothing else here marks it. An Extend refused as stale or as a mode change
// (CardRefreshForced) asks once for a forced redraw as the presser and does not mark; one whose
// commit outcome is unknown (CardRefreshReconcile) marks once at the same plain priority; every other
// refusal, Cancel's included, asks for nothing.
func (c *CardActions) HandleBlockAction(ctx context.Context, a BlockAction) {
	switch a.ActionID {
	case ActionCardCancel:
		c.handleCancel(ctx, a)
	case ActionCardExtend:
		c.handleExtend(ctx, a)
	}
}

// actor resolves and verifies the presser. ok is false when the press was refused (the presser has
// been told); retryText is what a failed lookup says.
func (c *CardActions) actor(ctx context.Context, a BlockAction, slackID, retryText string) (user store.User, ok bool) {
	user, err := c.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		c.ephemeral(ctx, a, cardNotYoursText)
		return store.User{}, false
	}
	if err != nil {
		c.logf("resolve confirmed user", err)
		c.ephemeral(ctx, a, retryText)
		return store.User{}, false
	}
	if refusal := c.verifyDM(ctx, user.ID, slackID, a.ChannelID); refusal != "" {
		c.ephemeral(ctx, a, refusal)
		return store.User{}, false
	}
	return user, true
}

func (c *CardActions) handleCancel(ctx context.Context, a BlockAction) {
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return // no authenticated actor
	}
	runID, ok := decodeCardCancelValue(a.Value)
	if !ok {
		c.ephemeral(ctx, a, cardBadValueText)
		return
	}
	user, ok := c.actor(ctx, a, slackID, cardRetryText)
	if !ok {
		return
	}

	onDecision := c.onDecision
	fence := &CardFence{
		ChannelID: a.ChannelID, RootTS: a.MessageTS, SlackUserID: slackID,
		OnCommitted: func() {
			if onDecision != nil {
				onDecision(runID)
			}
		},
	}
	wctx, cancel := writeContext(ctx)
	stopping, err := c.svc.CancelRunFromCard(wctx, user.ID, runID, cardCancelReason, fence)
	cancel()
	switch {
	case err != nil:
		text := strings.TrimSpace(err.Error())
		if text == "" {
			text = cardRetryText
		}
		c.ephemeral(ctx, a, text)
	case stopping:
		c.ephemeral(ctx, a, cardCancelSentText)
	}
	// A server-side cancel says nothing here: the card's own refresh shows the cancelled run.
}

func (c *CardActions) handleExtend(ctx context.Context, a BlockAction) {
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return // no authenticated actor
	}
	runID, snap, err := workersvc.DecodeCardExtendValue(a.Value)
	if err != nil {
		c.ephemeral(ctx, a, cardBadValueText) // never echo or log the value or the decoder's error
		return
	}
	user, ok := c.actor(ctx, a, slackID, CardExtendRetryText)
	if !ok {
		return
	}

	onDecision := c.onDecision
	fence := &CardFence{
		ChannelID: a.ChannelID, RootTS: a.MessageTS, SlackUserID: slackID,
		OnCommitted: func() {
			if onDecision != nil {
				onDecision(runID)
			}
		},
	}
	wctx, cancel := writeContext(ctx)
	err = c.svc.ExtendRunFromCard(wctx, user.ID, runID, snap, fence)
	cancel()
	if err == nil {
		return // the service's OnCommitted marked the card; the refreshed card shows the new budget
	}
	text, refresh := CardExtendRetryText, CardRefreshNone
	var pe *CardPressError
	if errors.As(err, &pe) && strings.TrimSpace(pe.Text) != "" {
		text, refresh = pe.Text, pe.Refresh
	}
	switch refresh {
	case CardRefreshForced:
		// The service returns these only after its in-transaction ownership and anchor checks, so user
		// is the run's owner here.
		if c.onRefusalRefresh != nil {
			c.onRefusalRefresh(runID, user.ID)
		}
	case CardRefreshReconcile:
		if onDecision != nil {
			onDecision(runID)
		}
	}
	c.ephemeral(ctx, a, text)
}

// verifyDM proves the press came from the owner's live DM: the owner's verified DM must be the
// press's channel and the account the owner is linked to must be the pressing one. It returns the
// refusal to show, or "" when the press is on the owner's DM. A verifier that is absent or cannot
// prove it refuses (fails closed).
func (c *CardActions) verifyDM(ctx context.Context, ownerID uuid.UUID, slackID, channelID string) string {
	if c.verifier == nil {
		return cardUnverifiedText
	}
	channel, linkedSlackID, verdict := c.verifier.VerifiedDM(ctx, ownerID)
	switch verdict {
	case VerdictMatch:
		if channel == "" || channel != channelID || linkedSlackID != slackID {
			return cardNotLiveText
		}
		return ""
	case VerdictMismatch, VerdictUndeliverable:
		return cardNotLiveText
	default:
		return cardUnverifiedText
	}
}

// ephemeral tells the presser, in the channel they pressed in, something only they see. It posts
// on its own bounded write context, so a service call that ended on its deadline cannot cost the
// presser their answer.
func (c *CardActions) ephemeral(ctx context.Context, a BlockAction, text string) {
	if a.ChannelID == "" || a.SlackUserID == "" || c.poster == nil {
		return
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	if err := c.poster.PostEphemeral(wctx, a.ChannelID, a.SlackUserID, ScrubSecrets(text)); err != nil {
		c.logf("post ephemeral", err)
	}
}

func (c *CardActions) logf(what string, err error) {
	c.logger.Warn("slack card actions: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// cardActionsBlock is the live card's action row: an Extend button (primary, its label says the
// step) when extendValue is set, then a Cancel run button behind Slack's native confirm dialog when
// cancelValue is set. The Cancel label is always "Cancel run", never "Stop": uzi's stop is the
// separate finalize action. The values are the encoded ones (encodeCardCancelValue,
// workersvc.EncodeCardExtendValue).
func cardActionsBlock(cancelValue, extendValue, extendLabel string) slack.Block {
	plain := func(s string) *slack.TextBlockObject {
		return slack.NewTextBlockObject(slack.PlainTextType, s, false, false)
	}
	var elems []slack.BlockElement
	if extendValue != "" {
		extend := slack.NewButtonBlockElement(ActionCardExtend, extendValue, plain(extendLabel))
		extend.Style = slack.StylePrimary
		elems = append(elems, extend)
	}
	if cancelValue != "" {
		cancel := slack.NewButtonBlockElement(ActionCardCancel, cancelValue, plain("Cancel run"))
		cancel.Style = slack.StyleDanger
		cancel.Confirm = slack.NewConfirmationBlockObject(
			plain("Cancel this run?"),
			plain("An open PR stays open. Work not yet pushed or captured may be lost."),
			plain("Cancel run"),
			plain("Keep running"),
		).WithStyle(slack.StyleDanger)
		elems = append(elems, cancel)
	}
	return slack.NewActionBlock("card_actions", elems...)
}
