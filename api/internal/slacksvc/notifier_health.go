package slacksvc

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	if isTerminalStatus(rc.Status) {
		defer func() { delete(n.rootRenders, rc.ID) }()
	}
	if !n.deliverable(ctx, rc.UserID) {
		return // unlinked, opted out mid-run, deactivated, unconfirmed or unproven → drop
	}
	base, _ := n.baseURL(ctx)

	// Re-render the root so the ⚠️ flag reflects the current health (create it if a
	// stuck queued run never got a state DM). rootBlocks carries the flag as a
	// context element, keyed off the run context's current health.
	anchor, ok := n.ensureRoot(ctx, rc, base)
	if !ok {
		return
	}

	if !ev.nudge {
		return
	}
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
	rootRender := func() (string, []slack.Block) {
		blocks, fallback := rootBlocks(rc, base)
		return fallback, blocks
	}
	// A replacement root resets the gate, so the nudge is composed again against the new
	// anchor; one retry is the bound.
	for attempt := 0; attempt < maxAnchorPasses; attempt++ {
		threadTS := anchor.RootTs
		if ev.health == healthApprovalIdle && anchor.GateTs.Valid && anchor.GateTs.String != "" {
			threadTS = anchor.GateTs.String
		}
		st, perr := n.sendAnchored(ctx, rc, &anchor, rootRender, func(ch string) error {
			_, e := n.poster.PostBlocks(ctx, ch, threadTS, hfallback, hblocks)
			return e
		})
		if st == stepMoved {
			continue
		}
		if perr != nil {
			n.logf("post health nudge", perr)
		}
		return
	}
}

// ensureRoot returns the run's DM anchor, posting the root message when none exists
// yet (a stuck queued run that never sent a state DM still reaches its owner) or
// editing the existing one to the current health-aware render. ok is false on an
// unrecoverable error. It is the health path's counterpart to handle's inline anchor
// flow (which also threads terminal outcome events, so the two are not merged).
func (n *Notifier) ensureRoot(ctx context.Context, rc store.GetSlackRunContextRow, base string) (store.SlackRunMessage, bool) {
	blocks, fallback := rootBlocks(rc, base)
	render := func() (string, []slack.Block) { return fallback, blocks }
	existing, err := n.store.GetSlackRunMessage(ctx, rc.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// A lost insert race deletes the orphan and reports !ok, so the caller threads nothing.
		saved, _, st := n.postFirstRoot(ctx, rc, fallback, blocks, " (health)")
		return saved, st == stepOK
	case err != nil:
		n.logf("load anchor (health)", err)
		return store.SlackRunMessage{}, false
	default:
		anchor := existing
		// A replacement (stepMoved) already posted the current render, and nothing has been
		// sent from the old anchor yet, so the caller simply continues on the new one.
		st := n.updateRoot(ctx, rc, &anchor, render)
		return anchor, st != stepStop
	}
}

// rootRender records only successfully delivered content, including its Slack identity.
// An unknown prior root must be edited: it may still contain a fault warning.
type rootRender struct {
	channel, ts, health, fallback string
	blocks                        []slack.Block
}

func (n *Notifier) rememberRoot(rc store.GetSlackRunContextRow, channel, ts, fallback string, blocks []slack.Block) {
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
	fallback, blocks := render()
	st, err := n.sendAnchored(ctx, rc, anchor, render, func(ch string) error {
		prior, known := n.rootRenders[rc.ID]
		cooldown := rc.Health == "waiting_account_cooldown" || prior.health == "waiting_account_cooldown"
		if known && cooldown && prior.channel == ch && prior.ts == anchor.RootTs &&
			prior.fallback == fallback && reflect.DeepEqual(prior.blocks, blocks) {
			n.rememberRoot(rc, ch, anchor.RootTs, fallback, blocks)
			return nil
		}
		if err := n.poster.UpdateBlocks(ctx, ch, anchor.RootTs, fallback, blocks); err != nil {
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
