package slacksvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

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
func (n *Notifier) sendAnchored(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage,
	render func() (string, []slack.Block), op func(channel string) error) (step, error) {
	res := n.verifier.sendRun(ctx, rc.UserID, ToAnchor(*anchor), op)
	switch res.Verdict {
	case VerdictMatch:
		return stepOK, res.Err
	case VerdictMismatch:
		moved, ok := n.replaceAnchor(ctx, rc, *anchor, render)
		if !ok {
			return stepStop, nil
		}
		*anchor = moved
		return stepMoved, nil
	default:
		return stepStop, nil
	}
}

// replaceAnchor moves a run whose owner's verified DM is no longer its anchor's to a fresh root:
//
//  1. invalidate the old anchor (fenced to its coordinates; no row = the anchor already moved,
//     stop and let the next event re-read it);
//  2. post the new root to the verified DM;
//  3. swap the anchor to it, a compare-and-swap on the old coordinates;
//  4. tell the OnAnchorMoved listeners.
//
// A lost swap deletes the new post (another writer owns the anchor now). Any other swap error
// keeps the post: whether the swap applied is unknown, and a delete could orphan a live root.
// A failure after step 1 leaves the anchor invalidated, which every later event reads as a
// Mismatch and retries.
func (n *Notifier) replaceAnchor(ctx context.Context, rc store.GetSlackRunContextRow, old store.SlackRunMessage,
	render func() (string, []slack.Block)) (store.SlackRunMessage, bool) {
	if _, err := n.store.InvalidateSlackRunDelivery(ctx, store.InvalidateSlackRunDeliveryParams{
		RunID: old.RunID, ChannelID: old.ChannelID, RootTs: old.RootTs,
	}); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("invalidate delivery", err)
		}
		return store.SlackRunMessage{}, false
	}

	fallback, blocks := render()
	var ts string
	res := n.verifier.sendRun(ctx, rc.UserID, ToVerifiedDM(), func(ch string) error {
		var err error
		ts, err = n.poster.PostBlocks(ctx, ch, "", fallback, blocks)
		return err
	})
	if res.Verdict != VerdictMatch {
		return store.SlackRunMessage{}, false
	}
	if res.Err != nil {
		n.logf("post replacement root", res.Err)
		return store.SlackRunMessage{}, false
	}

	swapped, err := n.store.SwapSlackRunAnchor(ctx, store.SwapSlackRunAnchorParams{
		NewChannelID: res.Channel, NewRootTs: ts,
		RunID: old.RunID, OldChannelID: old.ChannelID, OldRootTs: old.RootTs,
	})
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

// postFirstRoot posts a run's first root to the owner's verified DM and records it. recorded is
// false when the anchor write failed and saved is a synthetic anchor (today's fallback, so the
// gate and question steps can still run). A lost insert race (the run already has an anchor)
// deletes the post and reports stepStop: another writer owns the thread, so nothing more is
// posted under this orphan. what names the call site in the log line.
func (n *Notifier) postFirstRoot(ctx context.Context, rc store.GetSlackRunContextRow, fallback string, blocks []slack.Block, what string) (saved store.SlackRunMessage, recorded bool, st step) {
	var ts string
	res := n.verifier.sendRun(ctx, rc.UserID, ToVerifiedDM(), func(ch string) error {
		var err error
		ts, err = n.poster.PostBlocks(ctx, ch, "", fallback, blocks)
		return err
	})
	if res.Verdict != VerdictMatch {
		return store.SlackRunMessage{}, false, stepStop
	}
	if res.Err != nil {
		n.logf("post root"+what, res.Err)
		return store.SlackRunMessage{}, false, stepStop
	}
	saved, err := n.store.InsertSlackRunAnchor(ctx, store.InsertSlackRunAnchorParams{
		RunID: rc.ID, ChannelID: res.Channel, RootTs: ts,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		n.deleteMessage(ctx, res.Channel, ts)
		delete(n.rootRenders, rc.ID)
		return store.SlackRunMessage{}, false, stepStop
	}
	n.rememberRoot(rc, res.Channel, ts, fallback, blocks)
	if err != nil {
		n.logf("record anchor"+what, err)
		return store.SlackRunMessage{RunID: rc.ID, ChannelID: res.Channel, RootTs: ts}, false, stepOK
	}
	return saved, true, stepOK
}

// deleteMessage retires a root the notifier posted and may not keep. Best-effort and bounded by
// one call: a failure is logged and the orphan stays in the DM.
func (n *Notifier) deleteMessage(ctx context.Context, channel, ts string) {
	if err := n.poster.DeleteMessage(ctx, channel, ts); err != nil {
		n.logf("delete orphan root", err)
	}
}
