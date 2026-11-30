package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Question answering from Slack (PRD #4847 module 2): the card's option and "Answer…" buttons
// (QuestionActions.HandleBlockAction) and the Answer modal's submission
// (QuestionActions.HandleViewSubmission, answer_modal.go).
//
// Both entry points run the SAME verification before any effect (verify): the Slack-
// authenticated actor is re-resolved to their confirmed uzi user, the run is read
// owner-scoped, the presser's DM is the anchor's channel, the card the press came from is the
// anchor's live question card, no receipt exists yet, and the question id the client named,
// the stored question payload, the anchor and the run's open question all agree. What is
// sent as the answer is NEVER read from the client: an option label is re-read by index from
// the stored payload.

// User-facing outcomes. The copy carries no em dash except answerMovedOnText, which is the
// replier's existing line for the same outcome.
const (
	answerUnlinkedText  = "This Slack account isn't linked to uzi. Open uzi → Settings → Notifications to link it."
	answerNotYoursText  = "That run isn't yours, or it no longer exists."
	answerReplacedText  = "This card was replaced, answer in the newer thread."
	answerAlreadyText   = "Already submitted"
	answerMovedOnText   = "The run already moved on from that question — open it in uzi to see where it is."
	answerInvalidText   = "That answer is too long or invalid, shorten it and try again."
	answerUncertainText = "This may not have been recorded. Check the thread before trying again."
	answerFailedText    = "Couldn't record your answer, try again or answer from uzi."
	answerTooManyText   = "Too many questions for Slack, answer in uzi."
	answerWrongDMText   = "That question isn't in your DM with uzi."
	answerTempText      = "Couldn't check that question, try again."
)

// QuestionStore is the slice of generated queries the question handlers read. *store.Queries
// satisfies it.
type QuestionStore interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
	GetSlackRunMessage(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
	GetAnswerSubmissionReceipt(ctx context.Context, arg store.GetAnswerSubmissionReceiptParams) (store.AnswerSubmissionReceipt, error)
	GetLatestRunQuestion(ctx context.Context, runID uuid.UUID) ([]byte, error)
}

// QuestionSubmitter is the slice of the run service the question handlers drive;
// PlanGateSubmitter's adapter in main satisfies it.
type QuestionSubmitter interface {
	GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error)
	SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts AnswerOptions) error
}

// QuestionPoster is the slice of Poster the handlers use: the DM check and the ephemerals.
type QuestionPoster interface {
	OpenDM(ctx context.Context, slackUserID string) (string, error)
	PostEphemeral(ctx context.Context, channelID, userID, text string) error
}

// ModalOpener opens a modal for a press within its trigger budget; *Interactive implements it.
type ModalOpener interface {
	OpenModal(ctx context.Context, a BlockAction, view slack.ModalViewRequest) error
}

// QuestionActions handles the question card's buttons and the Answer modal's submission. It is
// an InboundHandler (a member of the InboundMux; it ignores every action that is not a
// slack_q_* id) and a ViewHandler (registered on the ViewRouter under callback_id uzi_answer).
type QuestionActions struct {
	store   QuestionStore
	svc     QuestionSubmitter
	poster  QuestionPoster
	base    func(context.Context) (string, error)
	limiter *Limiter
	logger  *slog.Logger

	opener ModalOpener
	cards  QuestionCardPublisher

	// onDecision is told, without blocking, when an answer landed (PRD #4845: the card writer
	// refreshes the root). Nil = nobody listens.
	onDecision func(runID uuid.UUID)
	// noticeOffer hands an async notice to the process-lifetime notice worker (SetNoticeOffer).
	noticeOffer NoticeOffer
	// slots holds a modal answer's notice until the transport reports the ACK went out.
	slots slotRegistry
}

// SetOnDecision registers the listener told after an answer landed. Call once at startup; the
// listener must not block.
func (q *QuestionActions) SetOnDecision(fn func(runID uuid.UUID)) { q.onDecision = fn }

// SetNoticeOffer wires the async notice worker the answer notice is handed to. Call once at
// startup; without it a notice that is wanted is dropped with a warning.
func (q *QuestionActions) SetNoticeOffer(o NoticeOffer) { q.noticeOffer = o }

// answerSubmittedText is the notice sent when the question card's edit did not reach Slack.
func answerSubmittedText(label string) string {
	if label = strings.TrimSpace(label); label != "" {
		return "Answer submitted · " + EscapeMrkdwn(label)
	}
	return "Answer submitted"
}

// answered tells the listeners an answer landed and asks the notifier to refresh the question
// card. The slot (nil without a publisher) sends the person a notice when that edit did not reach
// Slack; ackDone says whether the surface has an ACK to wait for first (a modal) or not.
func (q *QuestionActions) answered(v verified, label string, ackDone bool, sub *ViewSubmission) {
	if q.onDecision != nil {
		q.onDecision(v.run.ID)
	}
	if q.cards == nil {
		return
	}
	slackID, ownerID, runID, channelID := v.slackID, v.user.ID, v.run.ID, v.anchor.ChannelID
	text := answerSubmittedText(label)
	slot := newNoticeSlot(func(nctx context.Context) {
		if err := postVerifiedNotice(nctx, q.store, q.svc, q.poster, slackID, ownerID, runID, channelID, text); err != nil {
			q.logf("post answer notice", err)
		}
	}, ackDone, q.noticeOffer)
	if sub != nil {
		q.slots.put(*sub, slot)
	}
	q.cards.PublishQuestionCard(QuestionCardRequest{
		RunID: runID, QuestionID: v.anchor.QuestionID.String, QuestionTS: v.anchor.QuestionTs.String, Slot: slot,
	})
}

// NewQuestionActions builds the handler. base resolves the instance's public URL for the
// deep link in the "too many questions" notice; limiter is the shared per-user flood window.
func NewQuestionActions(s QuestionStore, svc QuestionSubmitter, poster QuestionPoster, base func(context.Context) (string, error), limiter *Limiter, logger *slog.Logger) *QuestionActions {
	if logger == nil {
		logger = slog.Default()
	}
	return &QuestionActions{store: s, svc: svc, poster: poster, base: base, limiter: limiter, logger: logger}
}

// SetModalOpener wires the modal opener (the *Interactive built from the InboundMux this
// handler belongs to, so it cannot be a constructor argument). Call once at startup.
func (q *QuestionActions) SetModalOpener(o ModalOpener) { q.opener = o }

// SetQuestionCardPublisher wires the post-submit card refresh; nil disables it.
func (q *QuestionActions) SetQuestionCardPublisher(p QuestionCardPublisher) { q.cards = p }

var (
	_ InboundHandler = (*QuestionActions)(nil)
	_ ViewHandler    = (*QuestionActions)(nil)

	_ LateRefusalNotifier = (*QuestionActions)(nil)
	_ AfterResponder      = (*QuestionActions)(nil)
)

// verified is everything the verification proved, for the effect that follows it.
type verified struct {
	slackID string
	user    store.User
	run     store.Run
	anchor  store.SlackRunMessage
	payload runquestion.Payload
}

// verify runs the shared pre-effect checks (steps 2 to 6 of the flow; the flood limiter is
// step 1 and is applied by the caller). bind says whether the surface the request came from
// (a button's container, or a modal's private_metadata) names the anchor's live question card.
// It returns a non-empty refusal text when the request must not proceed.
func (q *QuestionActions) verify(ctx context.Context, slackID string, runID uuid.UUID, questionID, digest string, bind func(store.SlackRunMessage) bool) (verified, string) {
	v := verified{slackID: slackID}
	user, err := q.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, answerUnlinkedText
	}
	if err != nil {
		q.logf("resolve confirmed user", err)
		return v, answerTempText
	}
	v.user = user

	run, err := q.svc.GetRun(ctx, user.ID, runID)
	if errors.Is(err, workersvc.ErrRunNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return v, answerNotYoursText
	}
	if err != nil {
		q.logf("load run", err)
		return v, answerTempText
	}
	v.run = run

	anchor, err := q.store.GetSlackRunMessage(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, answerReplacedText
	}
	if err != nil {
		q.logf("load anchor", err)
		return v, answerTempText
	}
	v.anchor = anchor
	dm, err := q.poster.OpenDM(ctx, slackID)
	if err != nil {
		q.logf("open dm", err)
		return v, answerTempText
	}
	if dm == "" || dm != anchor.ChannelID {
		return v, answerWrongDMText
	}
	if !anchor.QuestionID.Valid || anchor.QuestionID.String == "" || !anchor.QuestionTs.Valid || !bind(anchor) {
		return v, answerReplacedText
	}

	_, err = q.store.GetAnswerSubmissionReceipt(ctx, store.GetAnswerSubmissionReceiptParams{RunID: runID, QuestionID: anchor.QuestionID.String})
	switch {
	case err == nil:
		q.refreshCard(runID) // an already-submitted refresh carries no notice slot
		return v, answerAlreadyText
	case !errors.Is(err, pgx.ErrNoRows):
		q.logf("read receipt", err)
		return v, answerTempText
	}

	raw, err := q.store.GetLatestRunQuestion(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			q.logf("load question", err)
			return v, answerTempText
		}
		return v, answerMovedOnText
	}
	p, ok := runquestion.Parse(raw)
	if !ok {
		return v, answerMovedOnText
	}
	v.payload = p
	// The four ids must agree: what the client named, the stored payload, the anchor's card
	// and the run's open question. The payload alone is not owner-checked, so it is read only
	// after GetRun succeeded and is compared with the run's own open_question_id.
	if run.Status != "awaiting_input" || !run.OpenQuestionID.Valid ||
		p.QuestionID != questionID || p.QuestionID != anchor.QuestionID.String || p.QuestionID != run.OpenQuestionID.String {
		return v, answerMovedOnText
	}
	// The surface must have been rendered from THIS payload. A same-id re-park (a resumed run)
	// can store different options under the same question id while the card keeps its
	// coordinates, so the ids above all agree. Fail closed on a missing digest: every surface
	// that carries question buttons or an Answer modal sets one.
	if digest == "" || digest != questionPayloadDigest(p) {
		return v, answerMovedOnText
	}
	return v, ""
}

// HandleBlockAction handles a question button press.
func (q *QuestionActions) HandleBlockAction(ctx context.Context, a BlockAction) {
	if !isQuestionAction(a.ActionID) {
		return
	}
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return
	}
	// The shared flood limiter runs first; over the window the press is dropped silently.
	if q.limiter != nil && !q.limiter.Allow(slackID) {
		return
	}
	var val questionButtonValue
	if err := json.Unmarshal([]byte(a.Value), &val); err != nil {
		q.ephemeral(ctx, a.ChannelID, slackID, answerMovedOnText)
		return
	}
	runID, err := uuid.Parse(val.RunID)
	if err != nil {
		q.ephemeral(ctx, a.ChannelID, slackID, answerMovedOnText)
		return
	}
	v, refusal := q.verify(ctx, slackID, runID, val.QuestionID, val.Digest, func(anc store.SlackRunMessage) bool {
		return a.ChannelID == anc.ChannelID && a.MessageTS == anc.QuestionTs.String
	})
	if refusal != "" {
		q.ephemeral(ctx, a.ChannelID, slackID, refusal)
		return
	}

	if a.ActionID == ActionQuestionAnswer {
		q.openAnswerModal(ctx, a, v)
		return
	}

	// An option button. The label is re-read BY INDEX from the stored payload: the action id's
	// index and the value's index must agree, and the index must be inside the one-click
	// labels. The label the client may have forged into the value is never used.
	idx, ierr := strconv.Atoi(strings.TrimPrefix(a.ActionID, ActionQuestionOptionPrefix))
	labels := oneClickLabels(v.payload)
	if ierr != nil || val.Index == nil || *val.Index != idx || idx < 0 || idx >= len(labels) {
		q.ephemeral(ctx, a.ChannelID, slackID, answerMovedOnText)
		return
	}
	label := labels[idx]

	wctx, cancel := writeContext(ctx)
	defer cancel()
	err = q.svc.SubmitAnswers(wctx, v.user.ID, runID, v.payload.QuestionID, []string{label}, AnswerOptions{
		ChannelID: v.anchor.ChannelID, RootTS: v.anchor.RootTs, QuestionTS: v.anchor.QuestionTs.String,
		QuestionID: v.payload.QuestionID, QuestionDigest: val.Digest, Mode: AnswerRequired, Label: label,
	})
	if err != nil {
		// wctx is dead when the commit failed on its deadline: notices get a fresh context.
		nctx, ncancel := writeContext(ctx)
		defer ncancel()
		q.reportSubmitFailure(nctx, err, slackID, v)
		return
	}
	// A button press has no ACK to wait for: the notice may go as soon as the edit is known to miss.
	q.answered(v, label, true, nil)
}

// openAnswerModal opens the Answer modal for a verified press.
func (q *QuestionActions) openAnswerModal(ctx context.Context, a BlockAction, v verified) {
	meta, err := EncodeViewMetadata(ViewMetadata{
		Kind: viewKindAnswer, RunID: v.run.ID.String(), ChannelID: v.anchor.ChannelID,
		MessageTS: v.anchor.QuestionTs.String, RootTS: v.anchor.RootTs, QuestionID: v.payload.QuestionID,
		QuestionDigest: questionPayloadDigest(v.payload),
	})
	var view slack.ModalViewRequest
	if err == nil && len(v.payload.Questions) <= maxQuestionsInModal {
		view = answerModalView(v.payload, meta)
	}
	if len(v.payload.Questions) > maxQuestionsInModal || len(view.Blocks.BlockSet) > maxModalBlocks {
		text := answerTooManyText
		if q.base != nil {
			if base, _ := q.base(ctx); base != "" {
				if u := runURL(base, v.run.ID); u != "" {
					text = strings.TrimSuffix(text, ".") + ": " + u
				}
			}
		}
		q.ephemeral(ctx, a.ChannelID, a.SlackUserID, text)
		return
	}
	if err != nil {
		q.logf("encode view metadata", err)
		q.ephemeral(ctx, a.ChannelID, a.SlackUserID, openFailedText)
		return
	}
	if q.opener == nil {
		q.logf("open answer modal", errors.New("no modal opener wired"))
		return
	}
	_ = q.opener.OpenModal(ctx, a, view)
}

// reportSubmitFailure maps a SubmitAnswers error onto an ephemeral for a button press. An
// uncertain outcome notifies only after the actor and DM are verified again.
func (q *QuestionActions) reportSubmitFailure(ctx context.Context, err error, slackID string, v verified) {
	ch := v.anchor.ChannelID
	switch {
	case errors.Is(err, ErrAnswerAlreadySubmitted):
		q.ephemeral(ctx, ch, slackID, answerAlreadyText)
		q.refreshCard(v.run.ID)
	case errors.Is(err, ErrAnswerCardReplaced):
		q.ephemeral(ctx, ch, slackID, answerReplacedText)
	case errors.Is(err, ErrAnswerStale), errors.Is(err, ErrNotAwaitingInput):
		q.ephemeral(ctx, ch, slackID, answerMovedOnText)
	case errors.Is(err, ErrAnswerInvalid):
		q.ephemeral(ctx, ch, slackID, answerInvalidText)
	case errors.Is(err, ErrAnswerUncertain):
		q.noticeUncertain(ctx, slackID, v)
	default:
		q.logf("submit answer", err)
		q.ephemeral(ctx, ch, slackID, answerFailedText)
	}
}

// noticeUncertain posts the "may not have been recorded" notice through postVerifiedNotice, so
// it goes out only when the actor still resolves to the same confirmed user, still owns the run,
// and their DM is still the anchor's channel; with no anchor channel it posts nothing. The
// notice is a message to a person, and it must not go to a channel, a run or a user the world
// has moved off. It runs on a context the caller made fresh when the work's own context may be
// dead.
func (q *QuestionActions) noticeUncertain(ctx context.Context, slackID string, v verified) {
	if err := postVerifiedNotice(ctx, q.store, q.svc, q.poster, slackID, v.user.ID, v.run.ID, v.anchor.ChannelID, answerUncertainText); err != nil {
		q.logf("post uncertain notice", err)
	}
}

// refreshCard asks for a plain question-card refresh with no notice (an already-submitted press).
func (q *QuestionActions) refreshCard(runID uuid.UUID) {
	if q.cards != nil {
		q.cards.PublishQuestionCard(QuestionCardRequest{RunID: runID})
	}
}

// ephemeral posts a notice only the presser sees (fixed text, scrubbed).
func (q *QuestionActions) ephemeral(ctx context.Context, channelID, slackID, text string) {
	if channelID == "" || slackID == "" {
		return
	}
	if err := q.poster.PostEphemeral(ctx, channelID, slackID, ScrubSecrets(text)); err != nil {
		q.logf("post ephemeral", err)
	}
}

func (q *QuestionActions) logf(what string, err error) {
	q.logger.Warn("slack question actions: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}
