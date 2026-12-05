package slacksvc

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The run-health thread seam (PRD #47): handleHealth re-renders the run root on a
// health flip and threads a cooldown-gated nudge; ensureRoot posts/edits its anchor.

// handleHealth processes one run-health event (PRD #47 M4): re-render the run's root
// (⚠ flip on a flag, back on clear) and, when the sweeper marked the event
// nudge-worthy, thread exactly one DM. Delivery is re-resolved per event
// (GetSlackDeliveryForUser), so an owner who opted out mid-run gets nothing — the
// persisted anchor is never sufficient on its own (Decision 7). Every failure path
// logs redacted and returns; a run is never affected.
func (n *Notifier) handleHealth(ctx context.Context, ev healthEvent) {
	n.handleHealthWith(ctx, ev, nil)
}

// handleHealthWith is handleHealth with the owner's view already built by the drain entry point that
// drives it (a reconcile replaying a kept nudge); nil builds one, so a health event of its own reads
// at most once and a reconcile that replays a nudge shares the read of its own pass.
func (n *Notifier) handleHealthWith(ctx context.Context, ev healthEvent, view viewFn) {
	rc, err := n.store.GetSlackRunContext(ctx, ev.runID)
	if err != nil {
		// A chat run has no repo → ErrNoRows (as in handle); chat runs are never
		// health-flagged anyway. Skip silently; only a real error is logged.
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("load run context (health)", err)
		}
		return
	}
	if isCrossCheckChild(rc) {
		return
	}
	if ev.replay && (isTerminalStatus(rc.Status) || rc.Health != ev.health || !sameEpisode(rc.HealthSince, ev.since)) {
		return // the episode the nudge was for is over: it is not posted late
	}
	if isTerminalStatus(rc.Status) {
		defer n.forgetRoot(rc.ID)
	}
	if !n.deliverable(ctx, rc.UserID) {
		return // unlinked, opted out mid-run, deactivated, unconfirmed or unproven → drop
	}
	base, _ := n.baseURL(ctx)
	// The owner's preferences and quiet window, read at most once for this event and only when
	// something needs them: a non-nudge event that moves no anchor reads nothing.
	if view == nil {
		view = n.viewFor(ctx, rc.UserID)
	}

	// Re-render the root so the ⚠️ flag reflects the current health (create it if a
	// stuck queued run never got a state DM). rootBlocks carries the flag as a
	// context element, keyed off the run context's current health.
	anchor, moved, ok := n.ensureRoot(ctx, rc, base)
	if !ok {
		return
	}
	rootRender := func() (string, []slack.Block) {
		blocks, fallback := rootBlocks(rc, base)
		return fallback, blocks
	}
	// A replacement root resets the gate and question bound to the old message, so the owner's
	// pending decision is re-posted into the new thread before anything else (handle does the same
	// on a state event). The anchor is then re-read to pick up the gate it stamped.
	if moved {
		var st step
		if anchor, st = n.redriveDecisions(ctx, rc, anchor, rootRender, base, view); st == stepStop {
			return
		}
	}

	if !ev.nudge {
		return
	}
	// Card only holds the nudge back, and a quiet window defers it (health:<run>:<flag>): the thread
	// post becomes a no-op, and a nudge that nothing was sent for is not kept for a relink (there is
	// nothing to replay). One preferences read per nudge, after every early return above.
	info := n.newInfoPost(view, rc, deferItem{classOfHealthNudge, keyHealth(rc.ID, ev.health), ev.health},
		n.holdsBackRun(view().prefs, classOfHealthNudge, rc))
	// One threaded nudge. approval_idle threads under the open gate message so the
	// Approve / Reject buttons are one scroll away (Decision 7); every other flag
	// threads under the root. The reason is server-authored; the whole message still
	// passes ScrubSecrets as a last line of defense.
	// PRD #1189 (M4): the near-timeout (`slow`) nudge names the run's wall-clock deadline
	// and, unless extending is exhausted/disabled, the exact `uzi run extend` command.
	// RunDeadline is the same server-side helper the sweep and the run page share (D9), so
	// the DM can never disagree with them; it returns nil for a run with no wall deadline,
	// which healthNudgeBlocks treats as "omit the line". The extension maximum comes from the
	// admin per-request setting (nil reader / read error → 0 → the command is omitted, the
	// safe default), narrowed to the run's remaining total-time room. Both inputs are ignored for every flag other than `slow`.
	deadline := workersvc.RunDeadline(rc.StartedAt, rc.BudgetWallSeconds, rc.BudgetPausedSeconds,
		rc.Kind, rc.Interactive, rc.Status, n.runTimeout, rc.BudgetExtensionSeconds, rc.BudgetFinalizeSeconds)
	extensionCap := 0
	if n.extensionCap != nil {
		extensionCap, _ = n.extensionCap(ctx)
	}
	maxExtend := 0
	if extensionCap > 0 {
		maxExtend = min(extensionCap, workersvc.ExtensionRoomSeconds(rc.BudgetWallSeconds,
			rc.BudgetExtensionSeconds, rc.BudgetFinalizeSeconds, n.runTimeout, n.runWallCeiling))
	}
	hblocks, hfallback := healthNudgeBlocks(ev.health, ev.reason, base, rc, deadline, maxExtend, time.Now())
	// A replacement root resets the gate, so the nudge is composed again against the new
	// anchor; one retry is the bound.
	for attempt := 0; attempt < maxAnchorPasses; attempt++ {
		sent := false
		threadTS := anchor.RootTs
		if ev.health == healthApprovalIdle && anchor.GateTs.Valid && anchor.GateTs.String != "" {
			threadTS = anchor.GateTs.String
		}
		st, perr := n.sendAnchored(ctx, rc, &anchor, rootRender, info.op(ctx, func(ch string) error {
			sent = true
			_, e := n.poster.PostBlocks(ctx, ch, threadTS, hfallback, hblocks)
			return e
		}))
		if st == stepStop && !sent && !info.skipped() {
			n.keepNudgeForRelink(ctx, ev, rc, anchor)
		}
		if st == stepMoved {
			if anchor, st = n.redriveDecisions(ctx, rc, anchor, rootRender, base, view); st == stepStop {
				return
			}
			continue
		}
		if perr != nil {
			n.logf("post health nudge", perr)
		}
		return
	}
}

// keepNudgeForRelink keeps a nudge that nothing was sent for because the owner's verified DM is no
// longer the anchor's. With the card on the drain never replaces a root, so the card writer's
// replacement hands the nudge back through replayHeldNudge. Any other reason for the stop (an
// undeliverable owner, an unproven DM) keeps nothing: that nudge is dropped as before.
func (n *Notifier) keepNudgeForRelink(ctx context.Context, ev healthEvent, rc store.GetSlackRunContextRow, anchor store.SlackRunMessage) {
	if !n.cardActive() || !ev.nudge {
		return
	}
	channel, _, verdict := n.verifier.VerifiedDM(ctx, rc.UserID)
	if verdict != VerdictMatch || n.verifier.Check(channel, anchor) != VerdictMismatch {
		return
	}
	const maxPendingNudges = 1024
	ev.since = rc.HealthSince
	n.nudgeMu.Lock()
	if n.pendingNudges == nil {
		n.pendingNudges = make(map[uuid.UUID]healthEvent)
	}
	if _, ok := n.pendingNudges[ev.runID]; !ok && len(n.pendingNudges) >= maxPendingNudges {
		for id := range n.pendingNudges { // one eviction per write; it only loses a nudge
			delete(n.pendingNudges, id)
			break
		}
	}
	n.pendingNudges[ev.runID] = ev
	n.nudgeMu.Unlock()
	// No recheck against a replacement that finished first: the writer's replacement enqueues its
	// reconcile on the same single drain this runs on, so that reconcile (and the replay it drives)
	// is handled after this event returns, whether the replacement finished before or after the
	// nudge was stored.
}

// sameEpisode reports whether two health_since stamps name one health episode.
func sameEpisode(a, b pgtype.Timestamptz) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time))
}

// holdsNudge reports whether a health nudge is held for the run.
func (n *Notifier) holdsNudge(runID uuid.UUID) bool {
	n.nudgeMu.Lock()
	defer n.nudgeMu.Unlock()
	_, ok := n.pendingNudges[runID]
	return ok
}

// replayHeldNudge re-drives the nudge kept for the run, once, from the drain after its thread was
// reconciled, on the owner's view that reconcile built (nil when it built none). A root that is
// still not the verified DM's holds it again.
func (n *Notifier) replayHeldNudge(ctx context.Context, runID uuid.UUID, view viewFn) {
	n.nudgeMu.Lock()
	ev, ok := n.pendingNudges[runID]
	delete(n.pendingNudges, runID)
	n.nudgeMu.Unlock()
	if !ok {
		return
	}
	ev.replay = true
	n.handleHealthWith(ctx, ev, view)
}

// redriveDecisions re-posts the run's pending plan gate and question against the anchor a
// replacement just installed, re-driving at most maxAnchorPasses times if the anchor moves again.
// It returns the anchor re-read from the store (the gate and question stamps are written there,
// not into the caller's copy) and stepStop when the event must end.
func (n *Notifier) redriveDecisions(ctx context.Context, rc store.GetSlackRunContextRow, anchor store.SlackRunMessage,
	render func() (string, []slack.Block), base string, view viewFn) (store.SlackRunMessage, step) {
	for pass := 0; pass < maxAnchorPasses; pass++ {
		st := n.handleGate(ctx, rc, &anchor, render, base, view)
		if st == stepOK {
			st = n.handleQuestion(ctx, rc, &anchor, render, base, view)
		}
		if st == stepStop {
			return anchor, stepStop
		}
		if fresh, err := n.store.GetSlackRunMessage(ctx, rc.ID); err == nil {
			anchor = fresh
		}
		if st == stepOK {
			return anchor, stepOK
		}
	}
	n.logger.Warn("slack notifier: anchor kept moving, leaving the rest to the next event", "run", rc.ID.String())
	return anchor, stepOK
}

// ensureRoot returns the run's DM anchor, posting the root message when none exists
// yet (a stuck queued run that never sent a state DM still reaches its owner) or
// editing the existing one to the current health-aware render. ok is false on an
// unrecoverable error; moved is true when the anchor was replaced with a fresh root. It is the health path's counterpart to handle's inline anchor
// flow (which also threads terminal outcome events, so the two are not merged).
func (n *Notifier) ensureRoot(ctx context.Context, rc store.GetSlackRunContextRow, base string) (anchor store.SlackRunMessage, moved, ok bool) {
	if n.cardActive() {
		// One writer (PRD #4845): the card writer posts, edits and replaces the root. This path
		// only needs the existing anchor to thread under; with none, the nudge is dropped.
		n.markCard(rc.ID, PriorityStatus)
		existing, err := n.store.GetSlackRunMessage(ctx, rc.ID)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				n.logf("load anchor (health)", err)
			}
			return store.SlackRunMessage{}, false, false
		}
		return existing, false, true
	}
	blocks, fallback := rootBlocks(rc, base)
	render := func() (string, []slack.Block) { return fallback, blocks }
	existing, err := n.store.GetSlackRunMessage(ctx, rc.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// A lost insert race deletes the orphan and reports !ok, so the caller threads nothing.
		saved, _, st := n.postFirstRoot(ctx, rc, fallback, blocks, " (health)")
		return saved, false, st == stepOK
	case err != nil:
		n.logf("load anchor (health)", err)
		return store.SlackRunMessage{}, false, false
	default:
		anchor = existing
		// A replacement (stepMoved) already posted the current render, and nothing has been
		// sent from the old anchor yet, so the caller continues on the new one.
		st := n.updateRoot(ctx, rc, &anchor, render)
		return anchor, st == stepMoved, st != stepStop
	}
}

// rootRender records only successfully delivered content, including its Slack identity.
// An unknown prior root must be edited: it may still contain a fault warning.
type rootRender struct {
	channel, ts, health, fallback string
	blocks                        []slack.Block
}

// forgetRoot drops a run's remembered root render. The card writer owns the root once the card is
// active and never uses rootRenders, a drain-owned map, so this is then a no-op.
func (n *Notifier) forgetRoot(runID uuid.UUID) {
	if n.cardActive() {
		return
	}
	delete(n.rootRenders, runID)
}

func (n *Notifier) rememberRoot(rc store.GetSlackRunContextRow, channel, ts, fallback string, blocks []slack.Block) {
	if n.cardActive() {
		return // the card writer's goroutine may be the caller; rootRenders is drain-owned
	}
	const maxRootRenders = 1024
	if n.rootRenders == nil {
		n.rootRenders = make(map[uuid.UUID]rootRender)
	}
	if _, exists := n.rootRenders[rc.ID]; !exists && len(n.rootRenders) >= maxRootRenders {
		// At most one eviction per write; eviction only loses an optimization.
		for id := range n.rootRenders {
			delete(n.rootRenders, id)
			break
		}
	}
	n.rootRenders[rc.ID] = rootRender{channel, ts, rc.Health, fallback, blocks}
}

func (n *Notifier) updateRoot(ctx context.Context, rc store.GetSlackRunContextRow, anchor *store.SlackRunMessage, render func() (string, []slack.Block)) step {
	if n.cardActive() {
		n.markCard(rc.ID, cardEventPrio(rc.Status)) // the card writer owns the root
		return stepOK
	}
	fallback, blocks := render()
	st, err := n.sendAnchored(ctx, rc, anchor, render, func(ch string) error {
		prior, known := n.rootRenders[rc.ID]
		cooldown := rc.Health == "waiting_account_cooldown" || prior.health == "waiting_account_cooldown"
		if known && cooldown && prior.channel == ch && prior.ts == anchor.RootTs &&
			prior.fallback == fallback && reflect.DeepEqual(prior.blocks, blocks) {
			n.rememberRoot(rc, ch, anchor.RootTs, fallback, blocks)
			return nil
		}
		if err := n.poster.UpdateBlocks(WithSlackPriority(ctx, PriorityStatus), ch, anchor.RootTs, fallback, blocks); err != nil {
			// An ambiguous failed write cannot prove what Slack currently displays.
			delete(n.rootRenders, rc.ID)
			return err
		}
		n.rememberRoot(rc, ch, anchor.RootTs, fallback, blocks)
		return nil
	})
	if err != nil {
		n.logf("update root", err)
	}
	return st
}
