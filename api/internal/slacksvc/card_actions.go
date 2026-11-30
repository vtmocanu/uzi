package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The live run card's controls (PRD #4846): the Cancel run button on the card the notifier keeps
// in the owner's DM (and, in a later milestone, Extend). CardActions is the InboundHandler for the
// slack_card_* action ids. It decides nothing about the run: it proves who pressed what, in which
// DM, then hands the press to the run service, which judges the card, the owner and the run state
// under its own locks (workersvc, PRD #4846 D16) and answers with a typed refusal or nil.
//
// CardActions never edits the card. A press that the service accepted asks the card writer for a
// forced redraw (SetOnDecision), so the card the owner sees follows the run, not the press.

// Card control action ids. Their own namespace beside slack_link_*, slack_gate_*, slack_q_* and
// slack_chat_*; both are laned (isLanedAction) so one user's presses run in order on their lane.
const (
	ActionCardCancel = "slack_card_cancel"
	ActionCardExtend = "slack_card_extend"
)

// isCardAction reports whether an action id is a card control CardActions owns.
func isCardAction(actionID string) bool {
	return actionID == ActionCardCancel || actionID == ActionCardExtend
}

// cardCancelReason is the stop reason a card Cancel records (the audit trail and the run page read it).
const cardCancelReason = "cancelled from Slack"

// User-facing copy of a card press. The "isn't yours" line is one text for every refusal that could
// reveal whether a run exists (no anchor, a foreign anchor, another DM, another Slack account), so
// a presser cannot probe for run ids.
const (
	cardNotYoursText   = "That run isn't yours, or it no longer exists."
	cardTempText       = "Couldn't check that run, try again."
	cardCancelSentText = "Cancel sent; the card updates when the run stops."
	cardFailedText     = "Couldn't do that right now. Try again, or open the run in uzi."
)

// maxCardValueBytes bounds a card button's value before it is parsed. Cancel's is 49 bytes; the
// bound leaves room for a later control's longer value and refuses anything a client padded.
const maxCardValueBytes = 200

// CardAnchor names the card message a press was made on and the Slack member who pressed it. The
// run service compares it with the stored anchor and the owner's current link under its locks.
type CardAnchor struct {
	ChannelID      string
	RootTS         string
	PresserSlackID string
}

// CardActionRefusal is a refusal the run service (through the adapter in main) wants shown to the
// presser: Msg is user-safe copy the adapter built, and Refresh says the press proved the card
// stale, so the card is redrawn. Any other error from the submitter is logged and never echoed.
type CardActionRefusal struct {
	Msg     string
	Refresh bool
}

func (e *CardActionRefusal) Error() string { return e.Msg }

// CardActionSubmitter is the run service slice the card controls drive. The adapter in main
// satisfies it over *workersvc.Service.
type CardActionSubmitter interface {
	// CancelRunFromCard cancels the run for the card's owner (userID is the confirmed owner the
	// press resolved to; runID is untrusted and re-resolved owner-scoped). reason is recorded as the
	// stop reason; anchor names the card pressed. A refusal comes back as *CardActionRefusal.
	CancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, anchor *CardAnchor) error
}

// CardActionStore is the store slice CardActions reads. *store.Queries satisfies it. It has no run
// read on purpose: the run is judged by the service, under its locks, not here.
type CardActionStore interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
	GetSlackRunMessage(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
}

// CardDMVerifier resolves where the owner can be reached right now. *DeliveryVerifier satisfies it.
type CardDMVerifier interface {
	VerifiedDM(ctx context.Context, ownerID uuid.UUID) (channel, slackID string, verdict Verdict)
}

var (
	_ InboundHandler  = (*CardActions)(nil)
	_ CardActionStore = (*store.Queries)(nil)
	_ CardDMVerifier  = (*DeliveryVerifier)(nil)
)

// CardActions handles the live run card's buttons. It is a member of the InboundMux and ignores
// every action that is not a slack_card_* id.
type CardActions struct {
	store    CardActionStore
	svc      CardActionSubmitter
	poster   Poster
	limiter  *Limiter
	verifier CardDMVerifier
	logger   *slog.Logger

	// onDecision is told, without blocking, that a press was accepted (or proved the card stale), so
	// the card writer redraws the root. Nil = nobody listens.
	onDecision func(runID uuid.UUID)
}

// NewCardActions builds the handler. limiter is the shared per-Slack-user flood window (a nil
// limiter refuses every press); verifier resolves the presser's verified DM.
func NewCardActions(s CardActionStore, svc CardActionSubmitter, poster Poster, limiter *Limiter, verifier CardDMVerifier, logger *slog.Logger) *CardActions {
	if logger == nil {
		logger = slog.Default()
	}
	return &CardActions{store: s, svc: svc, poster: poster, limiter: limiter, verifier: verifier, logger: logger}
}

// SetOnDecision registers the listener told after an accepted press. Call once at startup; the
// listener must not block (Notifier.MarkDecisionForced does not).
func (c *CardActions) SetOnDecision(fn func(runID uuid.UUID)) { c.onDecision = fn }

// HandleBlockAction handles one card control press. The actor is the Slack-authenticated envelope
// user only; the value is untrusted (a client can send anything) and names only the run.
func (c *CardActions) HandleBlockAction(ctx context.Context, a BlockAction) {
	if !isCardAction(a.ActionID) {
		return // a foreign id never draws a limiter token
	}
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return
	}
	// The shared flood limiter runs before any read; over the window the press is dropped silently.
	// A handler built without one refuses everything rather than run unthrottled.
	if c.limiter == nil || !c.limiter.Allow(slackID) {
		return
	}
	if a.ActionID != ActionCardCancel {
		// Extend has no button yet; a press can only be a stale or forged one.
		c.logger.Info("slack card actions: control not offered, dropped", "action", a.ActionID)
		return
	}
	runID, ok := decodeCardCancelValue(a.Value)
	if !ok {
		c.logf("parse card action value", errors.New("malformed value"))
		return
	}

	user, err := c.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		c.ephemeral(ctx, a.ChannelID, slackID, cardNotYoursText)
		return
	}
	if err != nil {
		c.logf("resolve confirmed user", err)
		c.ephemeral(ctx, a.ChannelID, slackID, cardTempText)
		return
	}
	anchor, err := c.store.GetSlackRunMessage(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.ephemeral(ctx, a.ChannelID, slackID, cardNotYoursText)
		return
	}
	if err != nil {
		c.logf("load anchor", err)
		c.ephemeral(ctx, a.ChannelID, slackID, cardTempText)
		return
	}

	// The channel fence: the press must come from the owner's verified DM, the DM the card lives in.
	// Whether the message is still the anchor's live card (its ts, an invalidation) is judged under
	// the service's locks, not here.
	if c.verifier == nil {
		c.logf("verify delivery", errors.New("no delivery verifier wired"))
		c.ephemeral(ctx, a.ChannelID, slackID, cardTempText)
		return
	}
	dmChannel, dmSlackID, verdict := c.verifier.VerifiedDM(ctx, user.ID)
	switch verdict {
	case VerdictMatch:
	case VerdictUndeliverable:
		c.ephemeral(ctx, a.ChannelID, slackID, cardNotYoursText)
		return
	default: // VerdictUnknown, and anything the verifier should never say: nothing is concluded
		c.ephemeral(ctx, a.ChannelID, slackID, cardTempText)
		return
	}
	if dmSlackID != a.SlackUserID || a.ChannelID == "" || a.ChannelID != anchor.ChannelID || a.ChannelID != dmChannel {
		c.ephemeral(ctx, a.ChannelID, slackID, cardNotYoursText)
		return
	}

	wctx, cancel := writeContext(ctx)
	err = c.svc.CancelRunFromCard(wctx, user.ID, runID, cardCancelReason, &CardAnchor{
		ChannelID: a.ChannelID, RootTS: a.MessageTS, PresserSlackID: slackID,
	})
	cancel()
	// wctx may be dead when the commit failed on its deadline: notices get a fresh context.
	nctx, ncancel := writeContext(ctx)
	defer ncancel()

	if err == nil {
		c.decided(runID)
		c.ephemeral(nctx, a.ChannelID, slackID, cardCancelSentText)
		c.logger.Info("slack card action", "run_id", runID.String(), "user_id", user.ID.String(), "action", a.ActionID, "outcome", "accepted")
		return
	}
	var refusal *CardActionRefusal
	if errors.As(err, &refusal) && refusal != nil && refusal.Msg != "" {
		if refusal.Refresh {
			c.decided(runID)
		}
		c.ephemeral(nctx, a.ChannelID, slackID, refusal.Msg)
		c.logger.Info("slack card action", "run_id", runID.String(), "user_id", user.ID.String(), "action", a.ActionID, "outcome", "refused", "refresh", refusal.Refresh)
		return
	}
	// An untyped error is an internal failure: logged scrubbed, never shown.
	c.logf("cancel run", err)
	c.ephemeral(nctx, a.ChannelID, slackID, cardFailedText)
}

// decided tells the listener the run's card may be stale.
func (c *CardActions) decided(runID uuid.UUID) {
	if c.onDecision != nil {
		c.onDecision(runID)
	}
}

// ephemeral posts a notice only the presser sees (fixed or adapter-built text, scrubbed).
func (c *CardActions) ephemeral(ctx context.Context, channelID, slackID, text string) {
	if channelID == "" || slackID == "" {
		return
	}
	if err := c.poster.PostEphemeral(ctx, channelID, slackID, ScrubSecrets(text)); err != nil {
		c.logf("post ephemeral", err)
	}
}

func (c *CardActions) logf(what string, err error) {
	c.logger.Warn("slack card actions: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// cardCancelValue is Cancel's button value: {"run_id":"<uuid>"} and nothing else.
type cardCancelValue struct {
	RunID string `json:"run_id"`
}

func encodeCardCancelValue(runID uuid.UUID) string {
	b, _ := json.Marshal(cardCancelValue{RunID: runID.String()})
	return string(b)
}

// decodeCardCancelValue parses Cancel's value strictly: at most maxCardValueBytes, exactly the key
// run_id (once, case-sensitive), no trailing data, and a canonical, non-nil uuid. The value is
// untrusted: Slack echoes what the card carried, but anyone with a client can send another.
func decodeCardCancelValue(v string) (uuid.UUID, bool) {
	if len(v) > maxCardValueBytes || !cardValueHasKeys(v, "run_id") {
		return uuid.Nil, false
	}
	var val cardCancelValue
	dec := json.NewDecoder(strings.NewReader(v))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&val); err != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(val.RunID)
	if err != nil || id == uuid.Nil || id.String() != val.RunID {
		return uuid.Nil, false
	}
	return id, true
}

// cardValueHasKeys reports whether v is one JSON object whose keys are exactly want: each present
// once, matched case-sensitively (encoding/json would match a struct field case-insensitively and
// keep the last duplicate), with nothing but whitespace after the closing brace.
func cardValueHasKeys(v string, want ...string) bool {
	dec := json.NewDecoder(strings.NewReader(v))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, len(want))
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok || seen[key] || !slices.Contains(want, key) {
			return false
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return len(seen) == len(want)
}
