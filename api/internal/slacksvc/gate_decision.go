package slacksvc

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The one flow every Slack plan-gate decision runs through (PRD #4847 module 3): the Approve
// buttons, Reject without reason, the Request-changes and Reject modals and the legacy thread
// reply. They all compete for ONE claim on the anchor (GateClaimer.ClaimGate); only the winner
// writes the verdict (SubmitClaimedGate), so two handlers that are both past their initial reads
// can never produce two inputs. Each handler verifies its own actor, owner and bindings first
// and presents the result in its own surface; the claim, the write, the settle or restore and
// the card edit are here.

// gateStateSubmitting is gate_state while a claim holds the anchor.
const gateStateSubmitting = "submitting"

// gateClaimStaleAfter is how old a claim must be before a press or a state event reconciles it:
// younger than this, the winner's request may still be in flight.
const gateClaimStaleAfter = 30 * time.Second

// User-facing outcomes of a gate decision.
const (
	gatePlanReplacedText = "This plan was replaced. Open the newer one in the thread"
	// gateCardReplacedText is for a decision on a card whose delivery was invalidated (the owner's
	// Slack DM changed): the plan itself is not necessarily replaced, the card is.
	gateCardReplacedText = "This card was replaced. Use the new card in your Slack DM."
	gateSendingText      = "A decision is being sent"
	gateDecidedText      = "A decision was already sent for this plan. Wait for the revised plan."
	gateHandledText      = "Already handled"
	gateUncertainText    = "This may not have been recorded. Check the thread before trying again."

	gateApprovedText   = "✅ Plan approved — the run is continuing."
	gateRejectedText   = "❌ Plan rejected."
	gateRevisingText   = "🔁 Revising the plan with your feedback…"
	gateCapCardText    = "🔁 Revision limit reached — approve or reject this plan in uzi."
	gateCapNoticeText  = "You've hit the plan-revision limit for this run — approve or reject the current plan instead."
	gateRosterText     = "That agent choice is no longer valid for this run (the roster may have changed) — reopen the plan in uzi."
	gateRevPendingText = "Pending plan feedback must finish or be replaced by a new revision before approval. Open the run in uzi to cancel, reject, or request another revision (within the revision limit). Approval cannot resume an expired revision."
)

// gateFailedText is the notice for a decision that could not be recorded and was released.
func gateFailedText(kind string) string {
	switch kind {
	case GateClaimApprove:
		return "Couldn't record the approval — try again from uzi."
	case GateClaimReject:
		return "Couldn't record the rejection — try again from uzi."
	}
	return "Couldn't record your feedback — press Request changes again, or open the run in uzi."
}

// gateEndText is the card text of a landed verdict. kind is a claim kind (approve, revise,
// reject) or the service's input kind (approve_plan, revise_plan, reject_plan).
func gateEndText(kind string) string {
	switch strings.TrimSuffix(kind, "_plan") {
	case GateClaimApprove:
		return gateApprovedText
	case GateClaimRevise:
		return gateRevisingText
	case GateClaimReject:
		return gateRejectedText
	}
	return gateNoLongerOpenText
}

// gateOutcome is how a decision ended.
type gateOutcome int

const (
	// gateLanded: the verdict was written. The claimed card was edited when the settle wrote.
	gateLanded gateOutcome = iota
	// gateLost: another decision holds or has taken the gate. Notice says which.
	gateLost
	// gateSuperseded: the server refused the card's revision. The claim is kept.
	gateSuperseded
	// gateRefused: nothing was written and the claim was released. Notice says why.
	gateRefused
	// gateUncertain: the verdict may or may not have landed. The claim is kept for reconciliation.
	gateUncertain
	// gateFailed: the claim itself could not be taken (a store error).
	gateFailed
)

// gateResult is the outcome and the notice the handler shows for it ("" = nothing to say).
type gateResult struct {
	Outcome gateOutcome
	Notice  string
	// Fallback is, for gateLanded, the card's end text when the settle wrote but the card edit did
	// not reach Slack: the handler tells the person another way. Empty when the edit was delivered
	// or the settle did not write (whoever settled the claim owns the card's edit).
	Fallback string
}

// gateDecision is one decision request. Anchor is the anchor the caller verified: its gate_ts
// and revision are what the claim is fenced on.
type gateDecision struct {
	UserID  uuid.UUID
	Anchor  store.SlackRunMessage
	Kind    string
	Text    string // feedback or reason; empty for approve and a reason-less reject
	Source  string // agent source for approve
	Allowed []string
}

type gateAnchorReader interface {
	GetSlackRunMessage(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
	// GetSlackDeliveryForUser feeds the default delivery verifier every card edit goes through.
	GetSlackDeliveryForUser(ctx context.Context, id uuid.UUID) (pgtype.Text, error)
}

// gateDecider runs the shared flow for the handler that owns it.
type gateDecider struct {
	claimer GateClaimer
	anchors gateAnchorReader
	poster  Poster
	logger  *slog.Logger
	now     func() time.Time
	// verifier gates every card edit on the owner's current verified DM (PRD #4845).
	verifier *DeliveryVerifier
}

// newGateDecider builds the shared decision flow. A nil verifier gets a private one over anchors
// and poster; handlers share the process verifier through their SetDeliveryVerifier.
func newGateDecider(claimer GateClaimer, anchors gateAnchorReader, poster Poster, verifier *DeliveryVerifier, logger *slog.Logger) *gateDecider {
	if logger == nil {
		logger = slog.Default()
	}
	if verifier == nil && anchors != nil && poster != nil {
		verifier = NewDeliveryVerifier(anchors, poster, logger)
	}
	return &gateDecider{claimer: claimer, anchors: anchors, poster: poster, logger: logger, now: time.Now, verifier: verifier}
}

func (d *gateDecider) logf(what string, err error) {
	d.logger.Warn("slack gate decision: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// anchorRevision is the revision the anchor's card is stamped with, a NULL (legacy) card as 0:
// the same normalization the claim query applies.
func anchorRevision(anchor store.SlackRunMessage) int64 {
	if anchor.GateRevision.Valid {
		return anchor.GateRevision.Int64
	}
	return 0
}

// editCard edits the claimed card at anchor.GateTs to a button-free state through the delivery
// verifier and reports whether the edit reached Slack. kind selects the predicate on the anchor as
// it stands now (see editKind); the target ts is the operation's, never the fresh row's. It is a
// no-op, reported as not delivered, without a gate_ts.
func (d *gateDecider) editCard(ctx context.Context, ownerID uuid.UUID, kind editKind, anchor store.SlackRunMessage, claimID uuid.UUID, text string) bool {
	if !anchor.GateTs.Valid || anchor.GateTs.String == "" {
		return false
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	res := editVerified(wctx, d.verifier, d.anchors, d.poster, editOp{
		Kind: kind, RunID: anchor.RunID, OwnerID: ownerID, ChannelID: anchor.ChannelID, RootTS: anchor.RootTs,
		TS: anchor.GateTs.String, Fallback: text, Blocks: gateResolvedBlocks(text), ClaimID: claimID,
	})
	if res.Outcome != editDelivered {
		d.logger.Warn("slack gate decision: card edit not delivered (best-effort)",
			"outcome", int(res.Outcome), "verdict", int(res.Verdict))
		return false
	}
	return true
}

// claimIDOf returns the anchor's claim id, false when it holds none.
func claimIDOf(anchor store.SlackRunMessage) (uuid.UUID, bool) {
	if !anchor.GateClaimID.Valid {
		return uuid.Nil, false
	}
	return uuid.UUID(anchor.GateClaimID.Bytes), true
}

// claimIsStale reports whether the anchor holds a claim older than gateClaimStaleAfter.
func (d *gateDecider) claimIsStale(anchor store.SlackRunMessage) bool {
	if anchor.GateState.String != gateStateSubmitting || !anchor.GateClaimedAt.Valid {
		return false
	}
	_, ok := claimIDOf(anchor)
	return ok && d.now().Sub(anchor.GateClaimedAt.Time) >= gateClaimStaleAfter
}

// reconcile reconciles the anchor's claim now and edits the claimed card for the outcomes that
// changed it. A restored claim edits nothing: the card still carries its buttons.
func (d *gateDecider) reconcile(ctx context.Context, ownerID uuid.UUID, anchor store.SlackRunMessage) {
	id, ok := claimIDOf(anchor)
	if !ok || d.claimer == nil {
		return
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	res, err := d.claimer.ReconcileGateClaim(wctx, anchor.RunID, id)
	if err != nil {
		d.logf("reconcile gate claim", err)
		return
	}
	switch res.Outcome {
	case GateReconcileSettled:
		kind := res.InputKind
		if kind == "" {
			kind = res.ClaimKind
		}
		d.editCard(ctx, ownerID, editAfterClear, anchor, id, gateEndText(kind))
	case GateReconcileCleared:
		d.editCard(ctx, ownerID, editAfterClear, anchor, id, gateNoLongerOpenText)
	}
}

// decide runs the claim, the write and the settle or restore for dec.
func (d *gateDecider) decide(ctx context.Context, dec gateDecision) gateResult {
	anchor := dec.Anchor
	rev := anchorRevision(anchor)

	// A claim left behind by a crashed or timed-out writer is reconciled on the next press once
	// it is old enough that it cannot belong to a live request.
	if d.claimIsStale(anchor) {
		d.reconcile(ctx, dec.UserID, anchor)
	}

	claimID := uuid.New()
	cctx, ccancel := writeContext(ctx)
	_, won, err := d.claimer.ClaimGate(cctx, GateClaimRequest{
		RunID: anchor.RunID, GateTS: anchor.GateTs.String, GateRevision: rev,
		ChannelID: anchor.ChannelID, RootTS: anchor.RootTs,
		Kind: dec.Kind, Allowed: dec.Allowed, ClaimID: claimID,
	})
	ccancel()
	if err != nil {
		d.logf("claim gate", err)
		return gateResult{Outcome: gateFailed, Notice: gateFailedText(dec.Kind)}
	}
	if !won {
		return gateResult{Outcome: gateLost, Notice: d.loserText(ctx, anchor.RunID, anchor.GateTs.String, rev)}
	}

	sctx, scancel := writeContext(ctx)
	err = d.claimer.SubmitClaimedGate(sctx, GateSubmitRequest{
		UserID: dec.UserID, RunID: anchor.RunID, Kind: dec.Kind, Body: dec.Text, Source: dec.Source,
		ChannelID: anchor.ChannelID, RootTS: anchor.RootTs,
		GateTS: anchor.GateTs.String, GateRevision: rev, ClaimID: claimID,
		ExpectedGateRevision: anchorGateRevision(anchor),
	})
	scancel()
	switch {
	case err == nil:
		return gateResult{Outcome: gateLanded, Fallback: d.settle(ctx, dec.UserID, anchor, claimID, dec.Kind)}
	case errors.Is(err, ErrGateCommitUncertain) || !errors.Is(err, ErrGateNotWritten):
		// COMMIT failed, or the error is unclassified (a deadline, a transport error): the verdict
		// may exist. The claim stays and reconciliation decides by the claim id.
		d.logf("submit gate verdict", err)
		return gateResult{Outcome: gateUncertain, Notice: gateUncertainText}
	case errors.Is(err, ErrGateRevisionMismatch):
		// The gate is superseded, so the claim is not restored: reconciliation clears it once the
		// gate has moved on.
		return gateResult{Outcome: gateSuperseded, Notice: gateSupersededText}
	case errors.Is(err, ErrGateClaimLost):
		return gateResult{Outcome: gateRefused, Notice: gateHandledText}
	}

	// Nothing was written: release the claim.
	wrote := d.restore(ctx, anchor.RunID, claimID)
	switch {
	case errors.Is(err, ErrGateDeliveryInvalidated):
		// The card's delivery was invalidated under the claim (PRD #4845): nothing was written and
		// the claim is restored above, so the decision can be made on the replacement card.
		return gateResult{Outcome: gateRefused, Notice: gatePlanReplacedText}
	case errors.Is(err, ErrPlanExpired):
		// Issue #5068: the run was cancelled by the plan-approval expiry; the decision was not
		// applied. The claim is released above (the gate is dead; a later press reads the run as
		// cancelled), and the person is told, never shown success.
		return gateResult{Outcome: gateRefused, Notice: planExpiredText}
	case errors.Is(err, ErrReviseCapReached):
		if wrote {
			d.editCard(ctx, dec.UserID, editStillOpen, anchor, uuid.Nil, gateCapCardText)
		}
		return gateResult{Outcome: gateRefused, Notice: gateCapNoticeText}
	case errors.Is(err, ErrSelectionRejected):
		return gateResult{Outcome: gateRefused, Notice: gateRosterText}
	case errors.Is(err, ErrPlanRevisionPending):
		return gateResult{Outcome: gateRefused, Notice: gateRevPendingText}
	}
	d.logf("submit gate verdict", err)
	return gateResult{Outcome: gateRefused, Notice: gateFailedText(dec.Kind)}
}

// settle records the landed verdict and edits the claimed card, only when the settle wrote. It
// returns the card's end text when the settle wrote but the edit did not reach Slack, so the
// handler can tell the person another way ("" otherwise).
func (d *gateDecider) settle(ctx context.Context, ownerID uuid.UUID, anchor store.SlackRunMessage, claimID uuid.UUID, kind string) string {
	wctx, cancel := writeContext(ctx)
	defer cancel()
	_, wrote, err := d.claimer.SettleGateClaim(wctx, anchor.RunID, claimID)
	if err != nil {
		// The verdict landed; the claim stays and the next press or state event reconciles it.
		d.logf("settle gate claim", err)
		return ""
	}
	if !wrote {
		return ""
	}
	text := gateEndText(kind)
	if d.editCard(ctx, ownerID, editAfterClear, anchor, claimID, text) {
		return ""
	}
	return text
}

// restore releases a claim whose verdict provably did not land and reports whether it wrote.
func (d *gateDecider) restore(ctx context.Context, runID, claimID uuid.UUID) bool {
	wctx, cancel := writeContext(ctx)
	defer cancel()
	_, wrote, err := d.claimer.RestoreGateClaim(wctx, runID, claimID)
	if err != nil {
		d.logf("restore gate claim", err)
		return false
	}
	return wrote
}

// loserText says why a claim was lost, from the anchor as it stands now. The claim query is
// fenced on gate_ts, revision, state and the decided revision, so the order here is the order a
// person would ask: was the plan replaced, is a decision in flight, was one already sent.
func (d *gateDecider) loserText(ctx context.Context, runID uuid.UUID, gateTS string, rev int64) string {
	anchor, err := d.anchors.GetSlackRunMessage(ctx, runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			d.logf("re-read anchor", err)
		}
		return gateHandledText
	}
	decided := anchor.GateDecidedRevision.Valid && anchor.GateDecidedRevision.Int64 >= rev
	switch {
	case anchor.DeliveryInvalidatedAt.Valid:
		return gateCardReplacedText
	case anchor.GateTs.Valid && (anchor.GateTs.String != gateTS || anchorRevision(anchor) != rev):
		return gatePlanReplacedText
	case anchor.GateTs.Valid && anchor.GateState.String == gateStateSubmitting:
		return gateSendingText
	case anchor.GateTs.Valid && anchor.GateClosePending:
		return gateNoLongerOpenText
	case anchor.GateTs.Valid && anchor.GateState.String == gateStateRejectPending:
		return gateRejectReplyText
	case anchor.GateTs.Valid && anchor.GateState.String == gateStateRevisePending:
		return gateReviseReplyText
	case decided:
		return gateDecidedText
	}
	return gateHandledText
}

// actorStore resolves the Slack actor; every handler's store satisfies it.
type actorStore interface {
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
}

// noticePoster is the slice of the poster a verified notice needs.
type noticePoster interface {
	OpenDM(ctx context.Context, slackUserID string) (string, error)
	PostEphemeral(ctx context.Context, channelID, userID, text string) error
}

// runOwnerReader is the owner-scoped run read every handler's service satisfies.
type runOwnerReader interface {
	GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error)
}

// postVerifiedNotice posts an ephemeral to the anchor's channel, but only when the actor still
// resolves to a confirmed user (the same one as want, when want is not uuid.Nil), that user still
// owns the run, and their DM is still channelID. The notice is a message to a person: it must not
// go to a user, a run or a channel the world has moved off, and with no channel to compare it
// posts nothing. ctx should be fresh when the work's own context may be dead.
func postVerifiedNotice(ctx context.Context, st actorStore, runs runOwnerReader, poster noticePoster, slackID string, want, runID uuid.UUID, channelID, text string) error {
	if channelID == "" {
		return nil
	}
	user, err := st.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if err != nil || (want != uuid.Nil && user.ID != want) {
		return err
	}
	if _, err := runs.GetRun(ctx, user.ID, runID); err != nil {
		return err
	}
	dm, err := poster.OpenDM(ctx, slackID)
	if err != nil || dm == "" || dm != channelID {
		return err
	}
	return poster.PostEphemeral(ctx, dm, slackID, ScrubSecrets(text))
}

// lateRefusalText is the notice for a definite refusal whose field errors the closed modal
// dropped: it says the form was not sent and why, in a stable order.
func lateRefusalText(lost ViewResponse) string {
	blocks := make([]string, 0, len(lost.Errors))
	for b := range lost.Errors {
		blocks = append(blocks, b)
	}
	sort.Strings(blocks)
	msgs := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if msg := strings.TrimSpace(lost.Errors[b]); msg != "" {
			msgs = append(msgs, msg)
		}
	}
	if len(msgs) == 0 {
		return "Your form wasn't sent."
	}
	return "Your form wasn't sent: " + strings.Join(msgs, " ")
}
