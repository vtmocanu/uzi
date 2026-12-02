package slacksvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The anchor seam (PRD #4845 M2): every outbound run call goes through the delivery verifier
// against the anchor it writes to, and a verified owner whose DM is no longer the anchor's gets
// a replacement root instead of a write to the old coordinates.

// step is how a run-event stage ended.
type step int

const (
	// stepOK: carry on with the rest of the event.
	stepOK step = iota
	// stepStop: nothing more may be sent for this event (undeliverable, unproven, lost race,
	// or a replacement that did not complete). The next event re-reads the anchor.
	stepStop
	// stepMoved: the anchor was replaced and the caller's anchor rebound to the new one; the
	// rest of the event must be driven again from the stored state, because the swap reset
	// everything bound to the old message (gate, question).
	stepMoved
)

// maxAnchorPasses bounds how many times one state event is re-driven after anchor replacements.
const maxAnchorPasses = 2

// deliverable reports whether the owner has a verified DM right now, for the early exit that
// keeps an opted-out or deactivated owner's event from doing any anchor bookkeeping.
func (n *Notifier) deliverable(ctx context.Context, ownerID uuid.UUID) bool {
	_, _, v := n.verifier.VerifiedDM(ctx, ownerID)
	return v == VerdictMatch
}

// sendAnchored runs op against the run's anchor through the verifier. A Mismatch (the owner's
// verified DM is not the anchor's, or the anchor is invalidated) makes no call: it replaces the
// anchor, rebinds *anchor to the replacement and reports stepMoved. Undeliverable and Unknown
// make no call and report stepStop. op's own error is returned with stepOK for the caller to
// log, exactly as before the verifier existed.
//
// With the live card active the drain never replaces an anchor (PRD #4845 module 4, one writer):
// a Mismatch marks the run for the card writer, which replaces the root, and stops the event.
func (n *Notifier) sendAnchored(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage,
	render func() (string, []slack.Block), op func(channel string) error) (step, error) {
	return n.sendAnchoredCard(ctx, rc, anchor, render, nil, op)
}

// cardMeta is the card render bookkeeping a root post or swap records with the anchor.
type cardMeta struct {
	fingerprint string
	seq         int64
	status      string // composite `status|health`
	final       bool
	// replan re-renders the card with the plan as a list after Slack refused the plan block
	// (invalid_blocks) and returns the new fallback and blocks; it also updates fingerprint. The
	// create and replace paths retry their post once with it.
	replan func() (fallback string, blocks []slack.Block)
}

// sendAnchoredCard is sendAnchored for the card writer when meta is set: a Mismatch then replaces
// the anchor with the card render and records meta with the swap. A nil meta is a drain caller.
func (n *Notifier) sendAnchoredCard(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage,
	render func() (string, []slack.Block), meta *cardMeta, op func(channel string) error) (step, error) {
	res := n.verifier.sendRun(ctx, rc.UserID, ToAnchor(*anchor), op)
	switch res.Verdict {
	case VerdictMatch:
		return stepOK, res.Err
	case VerdictMismatch:
		if meta == nil && n.cardActive() {
			n.markCard(rc.ID, PriorityStatus)
			return stepStop, nil
		}
		moved, ok := n.replaceAnchorCard(ctx, rc, *anchor, render, meta, dmRef{res.Channel, res.SlackID})
		if !ok {
			return stepStop, nil
		}
		*anchor = moved
		return stepMoved, nil
	default:
		return stepStop, nil
	}
}

// replaceAnchorCard moves a run whose owner's verified DM is no longer its anchor's to a fresh root:
//
//  1. invalidate the old anchor (fenced to its coordinates; no row = the anchor already moved,
//     stop and let the next event re-read it);
//  2. post the new root to the verified DM;
//  3. swap the anchor to it, a compare-and-swap on the old coordinates;
//  4. tell the OnAnchorMoved listeners.
//
// meta (nil = none) is the card render meta recorded with the swap. want is the verified DM the
// caller resolved: the post goes only to that DM, so an owner who relinked since is a Mismatch (no
// post, the anchor stays invalidated for the next event).
//
// A lost swap deletes the new post (another writer owns the anchor now). Any other swap error
// keeps the post: whether the swap applied is unknown, and a delete could orphan a live root.
// A failure after step 1 leaves the anchor invalidated, which every later event reads as a
// Mismatch and retries.
func (n *Notifier) replaceAnchorCard(ctx context.Context, rc store.GetSlackRunContextRow, old store.SlackRunMessage,
	render func() (string, []slack.Block), meta *cardMeta, want dmRef) (store.SlackRunMessage, bool) {
	invalidated, err := n.store.InvalidateSlackRunDelivery(ctx, store.InvalidateSlackRunDeliveryParams{
		RunID: old.RunID, ChannelID: old.ChannelID, RootTs: old.RootTs,
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("invalidate delivery", err)
		}
		return store.SlackRunMessage{}, false
	}
	// The run's DM anchor no longer counts as live, so a Home row that links to its thread must fall
	// back to the web link now, not when the replacement root is installed (PRD #4848).
	n.markHome(old.RunID)
	// A claim holding the invalidated anchor is reconciled before anything is posted: the swap
	// refuses a submitting anchor, and a verdict that already committed must be settled (keeping
	// its decided revision), not discarded with the old root. The old card is not edited (its
	// delivery is gone); a claim that is still held, or a lookup that failed, stops here and a
	// later event retries.
	if invalidated.GateState.String == gateStateSubmitting && !n.reconcileInvalidated(ctx, invalidated) {
		return store.SlackRunMessage{}, false
	}

	fallback, blocks := render()
	res, ts := n.sendRoot(ctx, rc, want, &fallback, &blocks, meta)
	if res.Verdict != VerdictMatch {
		return store.SlackRunMessage{}, false
	}
	if res.Err != nil {
		n.logf("post replacement root", res.Err)
		return store.SlackRunMessage{}, false
	}

	swap := store.SwapSlackRunAnchorParams{
		NewChannelID: res.Channel, NewRootTs: ts,
		RunID: old.RunID, OldChannelID: old.ChannelID, OldRootTs: old.RootTs,
	}
	if meta != nil {
		swap.CardFingerprint, swap.CardSeq, swap.CardRenderedStatus, swap.CardFinalAt = meta.params(n.cards.now())
	}
	swapped, err := n.store.SwapSlackRunAnchor(ctx, swap)
	if errors.Is(err, pgx.ErrNoRows) {
		n.deleteMessage(ctx, res.Channel, ts)
		return store.SlackRunMessage{}, false
	}
	if err != nil {
		n.logf("swap anchor", err)
		return store.SlackRunMessage{}, false
	}
	n.rememberRoot(rc, res.Channel, ts, fallback, blocks)
	for _, fn := range n.anchorMoved {
		fn(old.RunID, old, swapped)
	}
	return swapped, true
}

// reconcileInvalidated reconciles the gate claim an invalidated anchor holds, without editing the
// old card, and reports whether the anchor is free of it now.
func (n *Notifier) reconcileInvalidated(ctx context.Context, anchor store.SlackRunMessage) bool {
	id, ok := claimIDOf(anchor)
	if !ok || n.claimer == nil {
		return false
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	if _, err := n.claimer.ReconcileGateClaim(wctx, anchor.RunID, id); err != nil {
		n.logf("reconcile claim on invalidated anchor", err)
		return false
	}
	fresh, err := n.store.GetSlackRunMessage(ctx, anchor.RunID)
	if err != nil {
		n.logf("re-read invalidated anchor", err)
		return false
	}
	return fresh.GateState.String != gateStateSubmitting
}

// postFirstRoot posts a run's first root to the owner's verified DM and records it (the legacy,
// card-less path: it resolves the DM itself, then expects exactly that one). recorded is
// false when the anchor write failed and saved is a synthetic anchor (today's fallback, so the
// gate and question steps can still run). A lost insert race (the run already has an anchor)
// deletes the post and reports stepStop: another writer owns the thread, so nothing more is
// posted under this orphan. what names the call site in the log line.
func (n *Notifier) postFirstRoot(ctx context.Context, rc store.GetSlackRunContextRow, fallback string, blocks []slack.Block, what string) (saved store.SlackRunMessage, recorded bool, st step) {
	channel, slackID, verdict := n.verifier.VerifiedDM(ctx, rc.UserID)
	if verdict != VerdictMatch {
		return store.SlackRunMessage{}, false, stepStop
	}
	return n.postFirstRootCard(ctx, rc, fallback, blocks, what, nil, dmRef{channel, slackID})
}

// postFirstRootCard is postFirstRoot that records the card render meta (nil = none) with the insert.
// want is the verified DM the caller resolved; a changed recipient is a Mismatch and posts nothing.
func (n *Notifier) postFirstRootCard(ctx context.Context, rc store.GetSlackRunContextRow, fallback string, blocks []slack.Block, what string, meta *cardMeta, want dmRef) (saved store.SlackRunMessage, recorded bool, st step) {
	res, ts := n.sendRoot(ctx, rc, want, &fallback, &blocks, meta)
	if res.Verdict != VerdictMatch {
		return store.SlackRunMessage{}, false, stepStop
	}
	if res.Err != nil {
		n.logf("post root"+what, res.Err)
		return store.SlackRunMessage{}, false, stepStop
	}
	insert := store.InsertSlackRunAnchorParams{RunID: rc.ID, ChannelID: res.Channel, RootTs: ts}
	if meta != nil {
		insert.CardFingerprint, insert.CardSeq, insert.CardRenderedStatus, insert.CardFinalAt = meta.params(n.cards.now())
	}
	saved, err := n.store.InsertSlackRunAnchor(ctx, insert)
	if errors.Is(err, pgx.ErrNoRows) {
		n.deleteMessage(ctx, res.Channel, ts)
		n.forgetRoot(rc.ID)
		return store.SlackRunMessage{}, false, stepStop
	}
	n.rememberRoot(rc, res.Channel, ts, fallback, blocks)
	if err != nil {
		n.logf("record anchor"+what, err)
		if meta != nil {
			// The card writer retries this run and binds the root it already posted.
			n.cards.rememberFirstRoot(rc.ID, rootMemo{channel: res.Channel, ts: ts, meta: cardMeta{fingerprint: meta.fingerprint, seq: meta.seq, status: meta.status, final: meta.final}})
		}
		return store.SlackRunMessage{RunID: rc.ID, ChannelID: res.Channel, RootTs: ts}, false, stepOK
	}
	return saved, true, stepOK
}

// sendRoot posts a top-level root to the verified DM want, through the verifier. A card post (meta
// set) that Slack refuses for its plan block (invalid_blocks) is retried once with the plan as a
// list; *fallback and *blocks then hold what was posted. The retry is its own verified send: the
// owner can relink, opt out or be deactivated while the first request is in flight, and the retry
// must not reach a DM that is no longer theirs.
func (n *Notifier) sendRoot(ctx context.Context, rc store.GetSlackRunContextRow, want dmRef,
	fallback *string, blocks *[]slack.Block, meta *cardMeta) (SendResult, string) {
	var ts string
	post := func(ch string) error {
		var err error
		ts, err = n.poster.PostBlocks(ctx, ch, "", *fallback, *blocks)
		return err
	}
	res := n.verifier.sendRun(ctx, rc.UserID, ToDM(want.channel, want.slackID), post)
	if res.Verdict == VerdictMatch && res.Err != nil && meta != nil && meta.replan != nil &&
		isInvalidBlocks(res.Err) && hasPlanBlock(*blocks) {
		*fallback, *blocks = meta.replan()
		res = n.verifier.sendRun(ctx, rc.UserID, ToDM(want.channel, want.slackID), post)
	}
	return res, ts
}

// params is the render metadata as the insert and swap queries take it.
func (m *cardMeta) params(now time.Time) (fp pgtype.Text, seq pgtype.Int8, status pgtype.Text, final pgtype.Timestamptz) {
	fp, seq, status = pgconv.TextOrNull(m.fingerprint), pgtype.Int8{Int64: m.seq, Valid: true}, pgconv.Text(m.status)
	if m.final {
		final = pgtype.Timestamptz{Time: now, Valid: true}
	}
	return fp, seq, status, final
}

// deleteMessage retires a root the notifier posted and may not keep. Best-effort and bounded by
// one call: a failure is logged and the orphan stays in the DM.
func (n *Notifier) deleteMessage(ctx context.Context, channel, ts string) {
	if err := n.poster.DeleteMessage(ctx, channel, ts); err != nil {
		n.logf("delete orphan root", err)
	}
}
