package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The Request-changes and Reject modals (PRD #4847 module 3). The gate card's "Request changes"
// and "Reject" buttons open them (Gatekeeper); their submissions are handled here under the
// callback ids uzi_revise and uzi_reject, and end in the shared gate decision flow
// (gate_decision.go).

const (
	// CallbackRevise and CallbackReject are the modals' callback_ids, the keys they register
	// under on the ViewRouter.
	CallbackRevise = callbackRevise
	CallbackReject = callbackReject

	viewKindGate = "gate"

	maxReviseRunes = 4000
	maxRejectRunes = 2000
	// slackInputMaxLength is the largest max_length Slack accepts on a plain_text_input: a
	// larger value makes views.open fail. The Request-changes input is capped here client-side;
	// the server-side bound (maxReviseRunes) is unchanged and still enforced on the submission.
	slackInputMaxLength = 3000
	maxGateMilestones   = 50

	blockReviseMilestone  = "milestone"
	reviseFeedbackAction  = "feedback_input"
	reviseMilestoneAction = "milestone_select"
	rejectReasonAction    = "reason_input"
)

// gateMilestone is one selectable milestone of the Request-changes modal.
type gateMilestone struct {
	prefix string // "Milestone M3: ", prepended to the feedback when chosen
	label  string // the select option's text
}

// gateModalMilestones derives the select's entries from the run's candidate milestones. The list
// is derived the same way when the modal is built and when it is submitted, so an option's value
// (its index) means the same milestone both times; model text is normalized, scrubbed and bounded.
func gateModalMilestones(run store.Run) []gateMilestone {
	var out []gateMilestone
	for _, m := range decodeMilestones(run.MilestonesCandidate) {
		out = appendGateMilestone(out, m)
		if len(out) == maxGateMilestones {
			break
		}
	}
	return out
}

func appendGateMilestone(out []gateMilestone, m apitypes.Milestone) []gateMilestone {
	id, title := inlineModelText(m.ID), inlineModelText(m.Title)
	label := strings.TrimSpace(id + " · " + title)
	switch {
	case id == "" && title == "":
		return out
	case id == "":
		label, id = title, title
	case title == "":
		label = id
	}
	return append(out, gateMilestone{prefix: "Milestone " + id + ": ", label: boundRunes(label, maxInlineRunes)})
}

// reviseModalView builds the Request-changes modal: the required feedback and, when the run has
// candidate milestones, an optional milestone select.
func reviseModalView(privateMetadata string, milestones []gateMilestone) slack.ModalViewRequest {
	var blocks []slack.Block
	input := slack.NewPlainTextInputBlockElement(nil, reviseFeedbackAction).WithMultiline(true).WithMaxLength(slackInputMaxLength)
	hint := plainText(fmt.Sprintf("The plan is revised with this and posted again for approval. Max %d characters.", slackInputMaxLength))
	blocks = append(blocks, slack.NewInputBlock(blockReviseInput, plainText("What should change?"), hint, input))
	if len(milestones) > 0 {
		opts := make([]*slack.OptionBlockObject, len(milestones))
		for i, m := range milestones {
			opts[i] = slack.NewOptionBlockObject(strconv.Itoa(i), plainText(m.label), nil)
		}
		sel := slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, plainText("Pick a milestone"), reviseMilestoneAction, opts...)
		blocks = append(blocks, slack.NewInputBlock(blockReviseMilestone, plainText("Milestone (optional)"), nil, sel).WithOptional(true))
	}
	return slack.ModalViewRequest{
		Type:            slack.VTModal,
		CallbackID:      CallbackRevise,
		Title:           plainText("Request changes"),
		Submit:          plainText("Send feedback"),
		Close:           plainText("Cancel"),
		PrivateMetadata: privateMetadata,
		Blocks:          slack.Blocks{BlockSet: blocks},
	}
}

// rejectModalView builds the Reject modal: one optional reason.
func rejectModalView(privateMetadata string) slack.ModalViewRequest {
	input := slack.NewPlainTextInputBlockElement(nil, rejectReasonAction).WithMultiline(true).WithMaxLength(maxRejectRunes)
	hint := plainText(fmt.Sprintf("Sent to the run as the reason. Leave it blank to reject without one. Max %d characters.", maxRejectRunes))
	return slack.ModalViewRequest{
		Type:       slack.VTModal,
		CallbackID: CallbackReject,
		Title:      plainText("Reject plan"),
		Submit:     plainText("Reject plan"),
		Close:      plainText("Cancel"),
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			slack.NewInputBlock(blockRejectInput, plainText("Reason (optional)"), hint, input).WithOptional(true),
		}},
		PrivateMetadata: privateMetadata,
	}
}

// gateModalMetadata is the routing hint a gate modal carries: the exact live gate card.
func gateModalMetadata(runID uuid.UUID, anchor store.SlackRunMessage) (string, error) {
	rev := anchorRevision(anchor)
	return EncodeViewMetadata(ViewMetadata{
		Kind: viewKindGate, RunID: runID.String(), ChannelID: anchor.ChannelID,
		MessageTS: anchor.GateTs.String, RootTS: anchor.RootTs, GateTS: anchor.GateTs.String, GateRevision: &rev,
	})
}

// GateModals handles the uzi_revise and uzi_reject submissions. It is a ViewHandler (registered
// on the ViewRouter under both callback ids) and a LateRefusalNotifier. The shared flood limiter
// is applied by the transport to every submission, so it is not drawn on again here.
type GateModals struct {
	store   GateStore
	svc     PlanGateSubmitter
	poster  Poster
	decider *gateDecider
	logger  *slog.Logger

	// onDecision is told, without blocking, when a submission landed a verdict (PRD #4845: the
	// card writer refreshes the root). Nil = nobody listens.
	onDecision func(runID uuid.UUID)
	// slots holds the notice of a landed verdict whose card edit did not reach Slack, until the
	// transport reports the ACK went out (AfterResponse).
	slots slotRegistry
}

// SetOnDecision registers the listener told after a submission landed a verdict. Call once at
// startup; the listener must not block.
func (m *GateModals) SetOnDecision(fn func(runID uuid.UUID)) { m.onDecision = fn }

// SetDeliveryVerifier shares the process's delivery verifier with the gate card edits. Call once
// at startup.
func (m *GateModals) SetDeliveryVerifier(v *DeliveryVerifier) {
	if v != nil {
		m.decider.verifier = v
	}
}

// NewGateModals builds the handler.
func NewGateModals(s GateStore, svc PlanGateSubmitter, poster Poster, logger *slog.Logger) *GateModals {
	if logger == nil {
		logger = slog.Default()
	}
	return &GateModals{store: s, svc: svc, poster: poster, logger: logger, decider: newGateDecider(svc, s, poster, nil, logger)}
}

var (
	_ ViewHandler         = (*GateModals)(nil)
	_ LateRefusalNotifier = (*GateModals)(nil)
	_ AfterResponder      = (*GateModals)(nil)
)

// AfterResponse implements AfterResponder: the submission's ACK went out, so a notice for a landed
// verdict whose card edit did not deliver may now be sent. It runs even when the handler panicked.
func (m *GateModals) AfterResponse(_ context.Context, v ViewSubmission, offer NoticeOffer) {
	m.slots.take(v).afterResponse(offer)
}

func (m *GateModals) logf(what string, err error) {
	m.logger.Warn("slack gate modals: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// HandleViewSubmission handles a uzi_revise or uzi_reject submission.
func (m *GateModals) HandleViewSubmission(ctx context.Context, v ViewSubmission) ViewResponse {
	switch v.CallbackID {
	case CallbackRevise:
		return m.submission(ctx, v, GateClaimRevise, blockReviseInput)
	case CallbackReject:
		return m.submission(ctx, v, GateClaimReject, blockRejectInput)
	}
	return ViewResponse{}
}

// NotifyLateRefusal implements LateRefusalNotifier: the transport calls it when this handler's
// refusal (lost) lost the race with the guard ACK, so the field error was dropped and the modal
// closed. A refusal is definite, so the submitter is told their form wasn't sent and why; the
// "may not have been recorded" text belongs to the uncertain outcomes, which close the modal
// themselves and never come here. The notice goes only to the actor bound to the submission, who
// must own the run, in the anchor's DM. ctx is fresh.
func (m *GateModals) NotifyLateRefusal(ctx context.Context, v ViewSubmission, lost ViewResponse) {
	if v.CallbackID != CallbackRevise && v.CallbackID != CallbackReject {
		return
	}
	slackID := strings.TrimSpace(v.SlackUserID)
	meta, err := DecodeViewMetadata(v.PrivateMetadata)
	if slackID == "" || err != nil {
		return
	}
	runID, err := uuid.Parse(meta.RunID)
	if err != nil {
		return
	}
	anchor, err := m.store.GetSlackRunMessage(ctx, runID)
	if err != nil {
		return
	}
	if err := postVerifiedNotice(ctx, m.store, m.svc, m.poster, slackID, uuid.Nil, runID, anchor.ChannelID, lateRefusalText(lost)); err != nil {
		m.logf("post late notice", err)
	}
}

// submission is the submission's work. field is the block id a field error attaches to.
func (m *GateModals) submission(ctx context.Context, v ViewSubmission, kind, field string) ViewResponse {
	fail := func(msg string) ViewResponse { return ViewErrors(field, msg) }
	slackID := strings.TrimSpace(v.SlackUserID)
	meta, err := DecodeViewMetadata(v.PrivateMetadata)
	runID, rerr := uuid.Parse(meta.RunID)
	if err != nil || rerr != nil || meta.Kind != viewKindGate || slackID == "" {
		return fail(gateNoLongerOpenText)
	}

	// Verify everything the client could have forged: the actor, the owner-scoped run, the DM
	// and the exact live gate card. private_metadata is a routing hint, never an authority.
	user, err := m.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(answerUnlinkedText)
	}
	if err != nil {
		m.logf("resolve confirmed user", err)
		return fail(answerTempText)
	}
	run, err := m.svc.GetRun(ctx, user.ID, runID)
	if errors.Is(err, workersvc.ErrRunNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return fail(answerNotYoursText)
	}
	if err != nil {
		m.logf("load run", err)
		return fail(answerTempText)
	}
	anchor, err := m.store.GetSlackRunMessage(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(gatePlanReplacedText)
	}
	if err != nil {
		m.logf("load anchor", err)
		return fail(answerTempText)
	}
	if run.Status != "awaiting_approval" && anchor.GateState.String == gateStateSubmitting {
		// A run that left the gate with a claim still held: recover the claim before refusing.
		m.decider.reconcile(ctx, user.ID, anchor)
	}
	dm, err := m.poster.OpenDM(ctx, slackID)
	if err != nil {
		m.logf("open dm", err)
		return fail(answerTempText)
	}
	if dm == "" || dm != anchor.ChannelID {
		return fail(answerWrongDMText)
	}
	var metaRev int64
	if meta.GateRevision != nil {
		metaRev = *meta.GateRevision
	}
	if !anchor.GateTs.Valid || anchor.GateTs.String != meta.GateTS || meta.MessageTS != meta.GateTS ||
		meta.ChannelID != anchor.ChannelID || meta.RootTS != anchor.RootTs || metaRev != anchorRevision(anchor) {
		// The card the modal was opened from is not the live gate: replaced, or already decided.
		return fail(m.decider.loserText(ctx, runID, meta.GateTS, metaRev))
	}
	if run.Status != "awaiting_approval" {
		return fail("This plan was already handled (the run is now " + run.Status + ").")
	}

	text, errs := m.gateText(v, kind, run)
	if len(errs) > 0 {
		return ViewResponse{ResponseAction: "errors", Errors: errs}
	}

	res := m.decider.decide(ctx, gateDecision{
		UserID: user.ID, Anchor: anchor, Kind: kind, Text: text, Allowed: []string{gateStateOpen},
	})
	switch res.Outcome {
	case gateLanded:
		if m.onDecision != nil {
			m.onDecision(runID)
		}
		if res.Fallback != "" {
			// The card edit did not reach Slack. The modal closes with the ACK, so the notice waits
			// for it (AfterResponse) and goes through the async worker, re-verified at send time.
			text, ownerID, channelID := res.Fallback, user.ID, anchor.ChannelID
			slot := newNoticeSlot(func(nctx context.Context) {
				if err := postVerifiedNotice(nctx, m.store, m.svc, m.poster, slackID, ownerID, runID, channelID, text); err != nil {
					m.logf("post verdict notice", err)
				}
			}, false, nil)
			m.slots.put(v, slot)
			slot.resolve(false)
		}
		return ViewResponse{}
	case gateUncertain:
		// Close the modal and tell the user, after re-verifying the actor and the DM. The work's
		// context may be dead (the commit failed on its deadline), so the notice gets its own.
		nctx, ncancel := writeContext(ctx)
		defer ncancel()
		if err := postVerifiedNotice(nctx, m.store, m.svc, m.poster, slackID, user.ID, runID, anchor.ChannelID, res.Notice); err != nil {
			m.logf("post uncertain notice", err)
		}
		return ViewResponse{}
	case gateSuperseded:
		return fail(gatePlanReplacedText)
	}
	return fail(res.Notice)
}

// gateText reads and bounds the submitted text: the per-field limits are checked in RUNES here
// (R9), before the claim, and the milestone is re-read by index from the run's own candidates.
// It returns field errors keyed by real block ids, or the text to send.
func (m *GateModals) gateText(v ViewSubmission, kind string, run store.Run) (string, map[string]string) {
	errs := map[string]string{}
	if kind == GateClaimReject {
		// The bound counts the raw submitted value: trimming first would let padding hide an
		// over-limit value.
		raw := v.Values[blockRejectInput][rejectReasonAction].Value
		if len([]rune(raw)) > maxRejectRunes {
			errs[blockRejectInput] = fmt.Sprintf("Keep this to %d characters or fewer.", maxRejectRunes)
			return "", errs
		}
		return ScrubSecrets(strings.TrimSpace(raw)), nil
	}

	rawFeedback := v.Values[blockReviseInput][reviseFeedbackAction].Value
	feedback := strings.TrimSpace(rawFeedback)
	switch {
	case len([]rune(rawFeedback)) > maxReviseRunes:
		errs[blockReviseInput] = fmt.Sprintf("Keep this to %d characters or fewer.", maxReviseRunes)
	case feedback == "":
		errs[blockReviseInput] = "Write what should change."
	}
	prefix := ""
	if sel := v.Values[blockReviseMilestone][reviseMilestoneAction].SelectedOption.Value; sel != "" {
		ms := gateModalMilestones(run)
		i, err := strconv.Atoi(sel)
		if err != nil || i < 0 || i >= len(ms) {
			errs[blockReviseMilestone] = "That milestone is no longer available. Open the form again."
		} else {
			prefix = ms[i].prefix
		}
	}
	if len(errs) > 0 {
		return "", errs
	}
	return ScrubSecrets(prefix + feedback), nil
}
