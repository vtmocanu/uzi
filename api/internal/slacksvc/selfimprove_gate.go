package slacksvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The self_improve gate DM. A scheduled self_improve run that stops at awaiting_approval is waiting
// on a real human gate (an auto-approved run parks there only when the plan cross-check or
// coverage forces a human gate), yet the run-state path drops every
// self_improve event and the card writer excludes the kind. This file gives the owner one standalone
// DM per gate: no root, no card, no anchor, no thread, and fixed content only (never the repo, the
// run title, the plan or the checker's text, all of which derive from repo content). The owner
// decides in the web UI through the run link.
//
// It follows the decision class's delivery rules: the owner delivery checks, no notification
// preference holds it back, and inside an opted-in quiet window it is deferred as a decision row
// (gate:<run>:<revision>) and delivered later by the flush and the retry pass without an anchor.

// selfImproveGateBlocks is the DM's fixed content: a headline plus the run link, and the fallback
// text a notification or a client without blocks shows. Either carries the run URL when the base URL
// resolves.
func selfImproveGateBlocks(base string, runID uuid.UUID) ([]slack.Block, string) {
	const title = "Self-improvement run waiting for plan approval"
	text := "⏸️ *" + title + "*"
	if link := runLink(base, runID); link != "" {
		text += "\n" + link
	}
	fallback := title
	if u := runURL(base, runID); u != "" {
		fallback += " " + u
	}
	return []slack.Block{threadSectionBlock(text)}, fallback
}

// postSelfImproveGate posts the gate DM to the owner's verified DM and reports whether Slack
// accepted it. A delivered post records the gate revision in siGates, the per-process dedupe: it
// holds for this API process only, so a restart can send a gate's DM once more. The post is a
// decision-class send (classOfGate); the quiet-hours policy is applied by the callers through
// decisionDeferred.
func (n *Notifier) postSelfImproveGate(ctx context.Context, rc store.GetSlackRunContextRow) (delivered bool) {
	// Build the message first, then post through the delivery verifier, which re-resolves the
	// owner's DM immediately before the call (PRD #4845): a relink before that check sends to
	// the newly verified DM, and an owner no longer deliverable at that check gets nothing.
	base, _ := n.baseURL(ctx)
	blocks, fallback := selfImproveGateBlocks(base, rc.ID)
	res := n.verifier.sendRun(ctx, rc.UserID, Destination{}, func(channel string) error {
		_, err := n.poster.PostBlocks(ctx, channel, "", fallback, blocks)
		return err
	})
	if res.Verdict != VerdictMatch {
		return false
	}
	if res.Err != nil {
		n.logf("post self-improve gate", res.Err)
		return false
	}
	n.siGates[rc.ID] = rc.GateRevision
	return true
}

// handleSelfImproveGate is the run-state path for a self_improve run at awaiting_approval, on the
// drain goroutine. In order: the owner must be deliverable; a gate already delivered by this process
// is not sent again; a deferral row for the gate decides whether this event may act; then the quiet
// policy and finally the post.
//
// The row lookup keeps an event outside a window from racing the scheduler. A live (unconsumed) row
// belongs to attemptDecision, whose retry backoff and pacing it must not bypass, so the event does
// nothing. A consumed row (a delivered DM, or a retired one) lets a new event decide afresh. A
// lookup error holds: nothing is sent and nothing deferred. If a pending row does exist, the retry
// pass still delivers it; if there is none (the usual case outside quiet hours) the DM waits for
// another state event for this gate, and may never be sent. This is an accepted boundary, not a
// delivery guarantee.
func (n *Notifier) handleSelfImproveGate(ctx context.Context, rc store.GetSlackRunContextRow) {
	if !n.deliverable(ctx, rc.UserID) {
		return
	}
	if rev, ok := n.siGates[rc.ID]; ok && rev == rc.GateRevision {
		return
	}
	if rc.GateRevision > 0 {
		if qs, ok := n.quietStore(); ok {
			row, err := qs.GetSlackDeferredItemByKey(ctx, store.GetSlackDeferredItemByKeyParams{
				UserID: rc.UserID, ItemKey: keyGate(rc.ID, rc.GateRevision),
			})
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				n.logf("look up self-improve gate row", err)
				return
			case !row.ConsumedAt.Valid:
				return // pending: attemptDecision owns it
			}
		}
	}
	view := n.viewFor(ctx, rc.UserID)
	// A run with no allocated revision (gate_revision 0, a legacy gate published before revisions
	// were allocated) is never deferred, kept identical to handleGate: it posts at once.
	if rc.GateRevision > 0 && n.decisionDeferred(ctx, view, rc, deferItem{classOfGate, keyGate(rc.ID, rc.GateRevision), "gate"}) {
		return
	}
	n.postSelfImproveGate(ctx, rc)
}

// attemptSelfImproveGate is attemptDecision's branch for a pending self_improve gate row: the same
// readiness, stamp, pacing and failure rules, with no anchor read and no card mark. It revalidates
// the run through its Slack context, posts the standalone DM and settles the row.
//
// A delivered DM settles the row with MarkSlackDecisionStale, since MarkSlackDecisionAnchored
// requires a live anchor showing the gate and this run has none. A refused attempt (readiness, or
// the pacer made no request) gives the stamp back and records no failure. A failure is recorded
// only when ScheduledPostFailed is set, which is when PostBlocks returned an error other than a
// pacing refusal. PostBlocks registers the failure marker before client setup and the marker is set
// when it returns an error, so it covers a failure before any request as well as a lost response
// after Slack accepted the message; a retry in the second case can send the DM again.
func (n *Notifier) attemptSelfImproveGate(ctx context.Context, d decisionRef, runID uuid.UUID, channel string, view viewFn) attemptResult {
	s := n.sched
	retire := func() attemptResult {
		if _, err := s.st.MarkSlackDecisionStale(ctx, store.MarkSlackDecisionStaleParams{ID: d.id, UserID: d.user}); err != nil {
			n.logf("retire deferred self-improve gate", err)
			return attemptResult{kind: attemptStop}
		}
		return attemptResult{kind: attemptSettled}
	}

	rc, err := n.store.GetSlackRunContext(ctx, runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return retire()
	case err != nil:
		n.logf("load run context (deferred self-improve gate)", err)
		return attemptResult{kind: attemptStop}
	}
	if rc.Kind != runkind.SelfImprove || rc.Status != "awaiting_approval" || d.key != keyGate(rc.ID, rc.GateRevision) {
		return retire()
	}
	if rev, ok := n.siGates[rc.ID]; ok && rev == rc.GateRevision {
		return retire() // already delivered by this process
	}

	const need = 1
	if ready, at := s.sp.ScheduledReady(channel, PriorityDecision, need); !ready {
		return attemptResult{kind: attemptRefused, at: at}
	}
	stamp, err := s.st.SetSlackDecisionAttempted(ctx, store.SetSlackDecisionAttemptedParams{ID: d.id, UserID: d.user, Retry: d.retry})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return attemptResult{kind: attemptSettled}
	case err != nil:
		n.logf("stamp deferred self-improve gate attempt", err)
		return attemptResult{kind: attemptStop}
	}

	pctx := WithSlackPriority(WithScheduledPacing(ctx), PriorityDecision)
	// A window may have reopened since the flush chose this row: the policy defers it again and
	// the row stays pending, with no failure recorded.
	if n.decisionDeferred(pctx, view, rc, deferItem{classOfGate, d.key, "gate"}) {
		return attemptResult{kind: attemptPosted}
	}
	delivered := n.postSelfImproveGate(pctx, rc)

	if ScheduledPaceRefused(pctx) {
		if _, err := s.st.RestoreSlackDecisionAttempted(ctx, store.RestoreSlackDecisionAttemptedParams{
			Previous: stamp.PreviousAttemptedAt, ID: d.id, UserID: d.user, Stamped: stamp.AttemptedAt,
		}); err != nil {
			n.logf("restore deferred self-improve gate attempt", err)
		}
		at := n.now().Add(scheduledChannelGap)
		if ready, readyAt := s.sp.ScheduledReady(channel, PriorityDecision, need); !ready && readyAt.After(at) {
			at = readyAt
		}
		return attemptResult{kind: attemptRefused, at: at}
	}
	if delivered {
		rows, err := s.st.MarkSlackDecisionStale(ctx, store.MarkSlackDecisionStaleParams{ID: d.id, UserID: d.user})
		if err != nil {
			n.logf("settle deferred self-improve gate", err)
		} else if rows == 0 {
			n.logf("settle deferred self-improve gate", fmt.Errorf("row %s no longer pending", d.id))
		}
		return attemptResult{kind: attemptPosted}
	}
	if ScheduledPostFailed(pctx) {
		if _, err := s.st.RecordSlackDeferredFailure(ctx, []uuid.UUID{d.id}); err != nil {
			n.logf("record deferred self-improve gate failure", err)
		}
	}
	return attemptResult{kind: attemptPosted}
}
